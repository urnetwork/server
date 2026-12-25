package model

// §15.9's burned labels in DNS (DESIGN-THIRD-PASS.md entry 5, part G; owner decision 32; RFC 7505): the write behind
// POST /mail/burned. A deleted Burner address must bounce with every device of its network off, so its label gets a null
// MX of its own, <blabel>.<net>.<root> MX 0 ., which answers before the wildcard's MX does, and a sender bounces at once.
//
//   - A device signs the labels (sidecar.VerifyMailBurned) and §8 lets it write the network's burner records
//     (MailBurnedGate). Of a network whose log is at home §8 passes any device, so a tagged or temporary client is
//     refused by its own row too, wherever the log is: no agent's device burns that the server can tell from a person's.
//     Whose label it is stands in a sealed mailcfg record, so nothing here can check it.
//   - The network's devices check it instead: one of the member's whose address it is, or an Owner's, takes back a burn
//     that mailcfg doesn't hold (sidecar.MailClient.TakeBackUnburnedLabels), with the same statement saying so. The
//     record goes and the label answers what * does. Whoever may burn may take back, since whose it is can't be told
//     here either: at worst a deleted address is refused by the network's devices alone again.
//   - network_dns_burned_label remembers which device had each label refused, when, and when that was taken back. A
//     device whose burn was taken back can't burn the label again, so no two devices go back and forth over one.
//   - The body holds labels of a burner's shape alone, ^[a-z]+-[0-9]{4}$, and the record is made here, so the route
//     writes no other name, type or value.
//   - The row's kind is system: free of dns_entries (§12.7), never a person's to change, and no admin event. The
//     statement is not kept or logged, and no log names a label (I-13).
//   - It stays for good: mail turned off and on again, a downgrade and a device's removal leave it.
//   - Pace: at most LabelsPerWindowMaxCount new burns a network in LabelsWindow, taken back or not. A statement past it
//     is published as far as there is room, the rest left to the device's next call, and one with no room answers 429
//     with how long to wait. LabelsMaxCount bounds the burns kept for a network, so also what its zone carries.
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
	// The most burns kept for a network. A burned label past it still refuses mail while a device is on.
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
	ClientId  server.Id
}

// Publishes the null MX of the statement's labels, or takes it back, as the file header says, and answers those DNS
// refuses mail at once it commits, those it did before among them, and those whose burn was taken back.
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
	if allowed {
		taggedOrEphemeral, err := ClientTaggedOrEphemeral(ctx, caller.ClientId)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrMailBurnedUnavailable, err)
		}
		allowed = !taggedOrEphemeral
	}
	if !allowed {
		return nil, &MailBurnedError{Status: http.StatusForbidden, Code: MailBurnedCodeRefused, Message: "The device may not delete the network's addresses."}
	}
	root = dnsLabelRoot(root)
	var result *sidecar.MailBurnedResult
	err = dnsCatchRefusal(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			var err error
			result, err = publishMailBurnedInTx(ctx, tx, caller, statement, root, now, settings)
			if err != nil {
				panic(dnsWriteRefusal{err: err})
			}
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
) (*sidecar.MailBurnedResult, error) {
	identityPublicKey := getActiveSidecarIdentityKeyInTx(ctx, tx, caller.NetworkId, caller.SidecarId)
	if identityPublicKey == nil {
		return nil, &MailBurnedError{Status: http.StatusForbidden, Code: MailBurnedCodeNoSidecar, Message: "The caller is no sidecar of the network."}
	}
	labels, takenBack, err := sidecar.VerifyMailBurned(statement, identityPublicKey, sidecar.Id(caller.NetworkId), sidecar.Id(caller.SidecarId))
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
	if takenBack {
		return takeBackMailBurnedInTx(ctx, tx, caller, labels, held, root, apex, now)
	}
	burns := getMailBurnsInTx(ctx, tx, caller, labels, now.Add(-settings.LabelsWindow))
	room := min(settings.LabelsPerWindowMaxCount-burns.windowCount, settings.LabelsMaxCount-burns.count)

	result := &sidecar.MailBurnedResult{Published: []string{}}
	burned := []string{}
	args := &DnsWriteArgs{Root: root, NetworkId: caller.NetworkId}
	for _, label := range labels {
		if !held[label] {
			if burns.takenBack[label] {
				result.TakenBack = append(result.TakenBack, label)
				continue
			}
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
			burned = append(burned, label)
		}
		result.Published = append(result.Published, label)
	}
	if len(result.Published) == 0 && len(result.TakenBack) == 0 {
		if settings.LabelsMaxCount <= burns.count {
			return nil, &MailBurnedError{Status: http.StatusConflict, Code: MailBurnedCodeFull, Message: "The network's zone holds no more deleted addresses."}
		}
		return nil, &MailBurnedError{
			Status:     http.StatusTooManyRequests,
			Code:       MailBurnedCodePace,
			Message:    "Too many addresses were deleted in a short time.",
			RetryAfter: max(burns.windowOldestTime.Add(settings.LabelsWindow).Sub(now), time.Second),
		}
	}
	if len(args.Upserts) == 0 {
		return result, nil
	}
	if _, err := DnsWriteInTx(ctx, tx, args); err != nil && !errors.Is(err, dnsservice.ErrDnsWriteEmpty) {
		return nil, err
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_dns_burned_label (network_id, label, sidecar_id, burn_time)
			SELECT $1, label, $3, $4 FROM unnest($2::text[]) AS burned(label)
			ON CONFLICT (network_id, label, sidecar_id) DO UPDATE SET burn_time = $4
		`,
		caller.NetworkId,
		burned,
		caller.SidecarId,
		now,
	))
	return result, nil
}

// Takes back the null MX of labels, and remembers of each device that burned one that it did so wrongly. A label DNS
// doesn't refuse, or no longer, is answered as taken back too.
func takeBackMailBurnedInTx(
	ctx context.Context,
	tx server.PgTx,
	caller *MailBurnedCaller,
	labels []string,
	held map[string]bool,
	root string,
	apex string,
	now time.Time,
) (*sidecar.MailBurnedResult, error) {
	result := &sidecar.MailBurnedResult{Published: []string{}, TakenBack: labels}
	args := &DnsWriteArgs{Root: root, NetworkId: caller.NetworkId}
	for _, label := range labels {
		if held[label] {
			args.Deletes = append(args.Deletes, dnsservice.DnsRecordKey{Owner: label + "." + apex, Type: dns.TypeMX})
		}
	}
	if len(args.Deletes) == 0 {
		return result, nil
	}
	if _, err := DnsWriteInTx(ctx, tx, args); err != nil && !errors.Is(err, dnsservice.ErrDnsWriteEmpty) {
		return nil, err
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_dns_burned_label SET taken_back_time = $3
			WHERE network_id = $1 AND label = ANY($2) AND taken_back_time IS NULL
		`,
		caller.NetworkId,
		labels,
		now,
	))
	return result, nil
}

// What network_dns_burned_label says before a burn.
type mailBurns struct {
	// The burns kept, and those of the window with the oldest one's time.
	count            int
	windowCount      int
	windowOldestTime time.Time
	// Of the labels asked for, those the caller burned before and had taken back.
	takenBack map[string]bool
}

func getMailBurnsInTx(ctx context.Context, tx server.PgTx, caller *MailBurnedCaller, labels []string, windowStart time.Time) *mailBurns {
	burns := &mailBurns{takenBack: map[string]bool{}}
	var windowOldestTime *time.Time
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT count(*), count(*) FILTER (WHERE $2 < burn_time), min(burn_time) FILTER (WHERE $2 < burn_time)
			FROM network_dns_burned_label
			WHERE network_id = $1
		`,
		caller.NetworkId,
		windowStart,
	).Scan(&burns.count, &burns.windowCount, &windowOldestTime))
	if windowOldestTime != nil {
		burns.windowOldestTime = *windowOldestTime
	}
	result, err := tx.Query(
		ctx,
		`
			SELECT label FROM network_dns_burned_label
			WHERE network_id = $1 AND label = ANY($2) AND sidecar_id = $3 AND taken_back_time IS NOT NULL
		`,
		caller.NetworkId,
		labels,
		caller.SidecarId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var label string
			server.Raise(result.Scan(&label))
			burns.takenBack[label] = true
		}
	})
	return burns
}

// The burned labels the zone serves. A row a suspension withholds is not served, so it is none.
func getMailBurnedLabelsInTx(ctx context.Context, tx server.PgTx, root string, networkId server.Id, apex string) map[string]bool {
	labels := map[string]bool{}
	result, err := tx.Query(
		ctx,
		`
			SELECT owner, rdata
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
			server.Raise(result.Scan(&owner, &rdata))
			label, ok := strings.CutSuffix(owner, "."+apex)
			if ok && sidecar.IsWordNumberDnsLabel(label) && slices.Equal(rdata, []string{dnsNullMx}) {
				labels[label] = true
			}
		}
	})
	return labels
}
