package model

// §15.9's burned labels in DNS (DESIGN-THIRD-PASS.md entry 5, part G; owner decision 32; RFC 7505): the write behind
// POST /mail/burned. A deleted Burner address must bounce with every device of its network off, so its label gets a null
// MX of its own, <blabel>.<net>.<root> MX 0 ., which answers before the wildcard's MX does, and a sender bounces at once.
//
//   - A device signs the labels (sidecar.VerifyMailBurned) and §8 lets it write the network's burner records
//     (MailBurnedGate); of a network whose log is at home, any of its devices passes. Whose label it is stands in a
//     sealed mailcfg record, so nothing here can check it.
//   - The body holds labels of a burner's shape alone, ^[a-z]+-[0-9]{4}$, and the record is made here, so the route
//     writes no other name, type or value.
//   - The row's kind is system: free of dns_entries (§12.7), never a person's to change, and no admin event, so nothing
//     kept says which device or member burned it. The statement is not kept or logged, and no log names a label (I-13).
//   - It stays for good: mail turned off and on again, a downgrade and a device's removal leave it, and no route takes
//     it back. One written by mistake is an operator's to delete.
//   - Pace: at most LabelsPerWindowMaxCount new labels a network in LabelsWindow, counted by the rows' own create_time.
//     A statement past it is published as far as there is room, the rest left to the device's next call, and one with no
//     room answers 429 with how long to wait. LabelsMaxCount bounds what one zone carries.
//
// A zone answers a name it doesn't hold without naming its neighbours (§12.6), so the labels can't be listed from
// outside. One journal write per call, through §12.6's path.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// Tunables of the burned labels' writes.
type MailBurnedSettings struct {
	// The most labels a network publishes newly in LabelsWindow.
	LabelsPerWindowMaxCount int
	LabelsWindow            time.Duration
	// The most burned labels one zone holds. A burned label past it still refuses mail while a device is on.
	LabelsMaxCount int
}

func DefaultMailBurnedSettings() *MailBurnedSettings {
	return &MailBurnedSettings{
		LabelsPerWindowMaxCount: 128,
		LabelsWindow:            time.Hour,
		LabelsMaxCount:          4096,
	}
}

// The refusals' codes.
const (
	MailBurnedCodeStatement = "mail_burned_statement"
	MailBurnedCodeNoSidecar = "mail_burned_no_sidecar"
	MailBurnedCodeRefused   = "mail_burned_refused"
	MailBurnedCodePace      = "mail_burned_pace"
	MailBurnedCodeFull      = "mail_burned_full"
)

// A refusal the route answers with its status and code.
type MailBurnedError struct {
	Status     int
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (self *MailBurnedError) Error() string {
	return fmt.Sprintf("%d %s", self.Status, self.Message)
}

// The body RaiseHttpError answers a 4xx with.
func (self *MailBurnedError) HttpErrorResultBody() any {
	return &struct {
		Error        string `json:"error"`
		Code         string `json:"code"`
		RetryAfterMs int64  `json:"retry_after_ms,omitempty"`
	}{Error: self.Message, Code: self.Code, RetryAfterMs: self.RetryAfter.Milliseconds()}
}

// Retry-After's seconds, zero for none.
func (self *MailBurnedError) RetryAfterSeconds() int {
	return int((self.RetryAfter + time.Second - 1) / time.Second)
}

// What the route can't answer now: its groups unlinked, no dns root, or its §8 check not installed or not answering.
var ErrMailBurnedUnavailable = errors.New("mail burned labels unavailable")

// §8's check on who burns (sidecar.AclGateView.MayBurnMailAddress), through api's one gate cache (C-09).
type MailBurnedGate interface {
	MayBurnMailAddress(ctx context.Context, networkId server.Id, sidecarId server.Id, now time.Time) (bool, error)
}

// Who calls POST /mail/burned: a sidecar of the network through its current client.
type MailBurnedCaller struct {
	NetworkId server.Id
	SidecarId server.Id
}

// Publishes the null MX of the statement's labels, as the file header says, and answers those DNS refuses mail at once
// it commits, those it did before among them.
func PublishMailBurned(
	ctx context.Context,
	caller *MailBurnedCaller,
	statement []byte,
	gate MailBurnedGate,
	root string,
	now time.Time,
	settings *MailBurnedSettings,
) (*sidecar.MailBurnedResult, error) {
	if !server.SidecarMg1Linked() || !server.SidecarMg2Linked() || !server.SidecarMg5Linked() || root == "" {
		return nil, fmt.Errorf("%w: burned labels need MG1, MG2, MG5 and a dns root", ErrMailBurnedUnavailable)
	}
	if gate == nil {
		return nil, fmt.Errorf("%w: no §8 check is installed", ErrMailBurnedUnavailable)
	}
	allowed, err := gate.MayBurnMailAddress(ctx, caller.NetworkId, caller.SidecarId, now)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMailBurnedUnavailable, err)
	}
	if !allowed {
		return nil, &MailBurnedError{Status: http.StatusForbidden, Code: MailBurnedCodeRefused, Message: "The device may not delete the network's addresses."}
	}
	root = dnsLabelRoot(root)
	result := &sidecar.MailBurnedResult{}
	err = dnsCatchRefusal(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			published, err := publishMailBurnedInTx(ctx, tx, caller, statement, root, now, settings)
			if err != nil {
				panic(dnsWriteRefusal{err: err})
			}
			result.Published = published
		}, server.TxReadCommitted)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func publishMailBurnedInTx(
	ctx context.Context,
	tx server.PgTx,
	caller *MailBurnedCaller,
	statement []byte,
	root string,
	now time.Time,
	settings *MailBurnedSettings,
) ([]string, error) {
	identityPublicKey := getActiveSidecarIdentityKeyInTx(ctx, tx, caller.NetworkId, caller.SidecarId)
	if identityPublicKey == nil {
		return nil, &MailBurnedError{Status: http.StatusForbidden, Code: MailBurnedCodeNoSidecar, Message: "The caller is no sidecar of the network."}
	}
	labels, err := sidecar.VerifyMailBurned(statement, identityPublicKey, sidecar.Id(caller.NetworkId), sidecar.Id(caller.SidecarId))
	if err != nil {
		return nil, &MailBurnedError{Status: http.StatusBadRequest, Code: MailBurnedCodeStatement, Message: "The statement is not this device's, or names no deleted address's label."}
	}
	lockDnsLabelInTx(ctx, tx, caller.NetworkId)
	networkLabel := getNetworkLabelInTx(ctx, tx, caller.NetworkId, root)
	if networkLabel == "" {
		// a network with no zone ever had no address to delete
		return nil, &MailBurnedError{Status: http.StatusBadRequest, Code: MailBurnedCodeStatement, Message: "The network has no mail addresses."}
	}
	apex := networkLabel + "." + root
	lockDnsZoneInTx(ctx, tx, root, caller.NetworkId)

	held := getMailBurnedLabelsInTx(ctx, tx, root, caller.NetworkId, apex)
	windowStart := now.Add(-settings.LabelsWindow)
	windowCount := 0
	oldestTime := now
	for _, createTime := range held {
		if windowStart.Before(createTime) {
			windowCount += 1
			if createTime.Before(oldestTime) {
				oldestTime = createTime
			}
		}
	}
	room := min(settings.LabelsPerWindowMaxCount-windowCount, settings.LabelsMaxCount-len(held))

	published := []string{}
	args := &DnsWriteArgs{Root: root, NetworkId: caller.NetworkId}
	for _, label := range labels {
		if _, ok := held[label]; !ok {
			if room <= len(args.Upserts) {
				continue
			}
			args.Upserts = append(args.Upserts, dnsservice.DnsRecordSet{
				Owner: label + "." + apex,
				Type:  dns.TypeMX,
				Ttl:   dnsZoneTtl().Mx,
				Kind:  dnsservice.DnsRecordKindSystem,
				Rdata: []string{dnsNullMx},
			})
		}
		published = append(published, label)
	}
	if len(published) == 0 {
		if settings.LabelsMaxCount <= len(held) {
			return nil, &MailBurnedError{Status: http.StatusConflict, Code: MailBurnedCodeFull, Message: "The network's zone holds no more deleted addresses."}
		}
		return nil, &MailBurnedError{
			Status:     http.StatusTooManyRequests,
			Code:       MailBurnedCodePace,
			Message:    "Too many addresses were deleted in a short time.",
			RetryAfter: max(oldestTime.Add(settings.LabelsWindow).Sub(now), time.Second),
		}
	}
	if len(args.Upserts) == 0 {
		return published, nil
	}
	if _, err := DnsWriteInTx(ctx, tx, args); err != nil && !errors.Is(err, dnsservice.ErrDnsWriteEmpty) {
		return nil, err
	}
	return published, nil
}

// When each burned label the zone serves was published, by label. A row a suspension withholds is not served, so it is
// none.
func getMailBurnedLabelsInTx(ctx context.Context, tx server.PgTx, root string, networkId server.Id, apex string) map[string]time.Time {
	createTimes := map[string]time.Time{}
	result, err := tx.Query(
		ctx,
		`
			SELECT owner, rdata, create_time
			FROM network_dns_record
			WHERE network_id = $1 AND root = $2 AND rrtype = $3 AND kind = $4 AND withheld_time IS NULL
		`,
		networkId,
		root,
		int32(dns.TypeMX),
		string(dnsservice.DnsRecordKindSystem),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var owner string
			var rdata []string
			var createTime time.Time
			server.Raise(result.Scan(&owner, &rdata, &createTime))
			label, ok := strings.CutSuffix(owner, "."+apex)
			if ok && sidecar.IsWordNumberDnsLabel(label) && slices.Equal(rdata, []string{dnsNullMx}) {
				createTimes[label] = createTime
			}
		}
	})
	return createTimes
}
