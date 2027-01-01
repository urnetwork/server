//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What WEB-6's close reads: the RRsets people wrote, the changes an agent made, the approvals behind them in Dana's
// vault, and the bytes the networks drew.

package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/miekg/dns"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The effect kind the close reads from the zone's journal: what an agent's tool changed.
const web6AgentEffect = "agent's change"

// The key of an agent's count-th change by tool, so that a change which landed twice reads as one more than Dana approved.
func web6AgentChange(tool string, count int) string {
	return fmt.Sprintf("%s %d", tool, count)
}

// Lets the DNS API check the bearers of the edge, of the certs worker and of the monitor, and api's certs routes the
// service token a device's order carries.
func web6ExpectCredentials(t testing.TB, world *World) {
	t.Helper()
	for kind, source := range map[string]string{"dns_internal_credential": WorldBlockDns + " request head", "service_token": "api request head"} {
		if err := world.T3().Net().Capture().ExpectCredential(kind, sidecartest.PrivacyClassHandler, source); err != nil {
			t.Fatal(err)
		}
	}
}

// Saves policy as the network's with a private note its Owner leaves above it, and reads both back on the Owner's
// device: the policy is sealed in the network's config, so the note is a canary no server may hold.
func web6SavePolicy(ctx context.Context, world *World, closing *caseClose, network *WorldNetwork, policy string) error {
	note := world.T3().Net().Capture().CanaryText("a note in a network's policy")
	source := "// " + note + "\n" + policy
	pin, err := world.SaveAclPolicy(ctx, network, network.Owner(), source)
	if err != nil {
		return err
	}
	if err := network.Sync(ctx, pin.GetVersion()); err != nil {
		return err
	}
	follower := network.Owner().Follower()
	base := follower.Client().State().Base()
	head, err := follower.Heads().ReadConfigHead(ctx, base.GetConfigVersion(), base.GetConfigHeadSha256())
	if err != nil {
		return err
	}
	kept, err := head.ReadFile(sidecar.ConfigHeadPolicyPath)
	if err != nil {
		return err
	}
	if string(kept) != source {
		return fmt.Errorf("the Owner's device reads another policy than it saved, of %d bytes", len(kept))
	}
	closing.Screens().Showed(network.Name+"'s desktop", "policy", string(kept))
	return nil
}

// The zone as the console of credential's network lists it, and the body it came in. credential is a whole
// Authorization header.
func web6ConsoleZone(ctx context.Context, world *World, credential string) (*sidecar.NetworkDns, string, error) {
	status, raw, err := world.T3().Api().Call(ctx, http.MethodGet, sidecar.NetworkDnsPath, credential, nil)
	if err != nil || status != http.StatusOK {
		return nil, "", fmt.Errorf("read the zone: HTTP %d, %v", status, err)
	}
	zone := &sidecar.NetworkDns{}
	if err := json.Unmarshal(raw, zone); err != nil {
		return nil, "", err
	}
	return zone, string(raw), nil
}

// Every RRset a person wrote in the zones of credentials' networks, as their consoles list them.
func web6WrittenRecords(ctx context.Context, world *World, credentials ...string) ([]string, error) {
	written := []string{}
	for _, credential := range credentials {
		zone, _, err := web6ConsoleZone(ctx, world, credential)
		if err != nil {
			return nil, err
		}
		for _, set := range zone.RecordSets {
			if set.Kind == string(dnsservice.DnsRecordKindUser) {
				written = append(written, web6RecordKey(set.Name, set.Type))
			}
		}
	}
	return written, nil
}

// The name and the type a record is counted under.
func web6RecordKey(name string, recordType string) string {
	return dns.CanonicalName(name) + " " + recordType
}

// What each network drew: its visitors at least leastTls bytes through the TLS edge, or nothing there at 0, and its own
// devices what a relay and the store carried for them.
func web6Ledger(closing *caseClose, leastTls int64, networks ...*WorldNetwork) {
	accounts := []*sidecart3.T3Network{}
	for _, network := range networks {
		accounts = append(accounts, network.T3Network)
	}
	ledger := closing.transferLedger(accounts...)
	for _, network := range networks {
		ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+network.Name, network.Name, closing.settings.RelayMostByteCount)
		ledger.DrawsAtMost(sidecar.QuotaMeterEvs+" "+network.Name, network.Name, closing.settings.RelayMostByteCount)
		if 0 < leastTls {
			ledger.DrawsAtLeast(sidecar.QuotaMeterTls+" "+network.Name, network.Name, leastTls)
		} else {
			ledger.MovesNothing(sidecar.QuotaMeterTls+" "+network.Name, network.Name)
		}
	}
}

// The outcomes of an approval's use, as its record entry says them (DESIGN.md 16.6).
const (
	web6UseDone      = 1
	web6UseUncertain = 3
	// ends the key of a use whose outcome nobody could tell
	web6Unanswered = " unanswered"
)

// The approvals an agent asked Dana for, as her vault holds them.
type web6Vault struct {
	record   *sidecar.SidecarRecord
	vaultId  sidecar.Id
	follower *sidecar.SidecarConfigFollower
	// the device whose agent asks and spends, and the phone Dana decides on
	requesterId sidecar.Id
	phoneId     sidecar.Id
	// the name each request must say
	name string
	// the tool each approval was asked by
	tools map[sidecar.Id]string
}

// Reads every entry of the vault, in the order they were pushed: each is an approval's, and says which tool's.
func (self *web6Vault) entries(ctx context.Context) ([]*sidecartest.CaseRecordEntry, error) {
	if err := flushCaseRecord(ctx, self.record); err != nil {
		return nil, err
	}
	reader := self.record.Reader()
	if err := reader.Sync(ctx, self.vaultId); err != nil {
		return nil, err
	}
	stored := slices.Clone(reader.Entries(self.vaultId))
	slices.SortStableFunc(stored, func(a, b *sidecar.RecordReadEntry) int { return cmp.Compare(a.PushTimeMillis, b.PushTimeMillis) })
	requests := map[sidecar.Id]*sidecar.StoredApprovalRequest{}
	entries := []*sidecartest.CaseRecordEntry{}
	for _, each := range stored {
		approvalId, verify, err := self.read(each, requests)
		if err != nil {
			return nil, fmt.Errorf("the vault's %s: %w", each.Kind(), err)
		}
		key := self.tools[approvalId]
		if key == "" {
			key = approvalId.String()
		}
		if use := (&protocol.ApprovalUseBody{}); each.Kind() == sidecar.RecordKindApprovalUse &&
			proto.Unmarshal(each.Body, use) == nil && use.GetState() == web6UseUncertain {
			key += web6Unanswered
		}
		entries = append(entries, &sidecartest.CaseRecordEntry{Kind: each.Kind().String(), Key: key, Verify: func(ctx context.Context) error {
			if each.State != sidecar.RecordEntryLive || each.BodyInvalid || each.PushTimeMillis <= 0 {
				return errors.New("it is not a live entry of a push")
			}
			return verify()
		}})
	}
	return entries, nil
}

// The approval an entry is of and what proves it, the request before its answers. An entry of another kind has neither.
func (self *web6Vault) read(entry *sidecar.RecordReadEntry, requests map[sidecar.Id]*sidecar.StoredApprovalRequest) (sidecar.Id, func() error, error) {
	switch entry.Kind() {
	case sidecar.RecordKindApproval:
		request, err := sidecar.ParseStoredApprovalRequest(entry.Body)
		if err != nil {
			return sidecar.Id{}, nil, err
		}
		requests[request.ApprovalId()] = request
		return request.ApprovalId(), func() error {
			if !bytes.Equal(request.Request.GetRequesterSidecarId(), self.requesterId.Bytes()) {
				return errors.New("another device asked")
			}
			if !bytes.Contains(request.Request.GetCanonicalAction(), []byte(self.name)) {
				return fmt.Errorf("it does not name %s", self.name)
			}
			return nil
		}, nil
	case sidecar.RecordKindApprovalDecision:
		decision, err := sidecar.ParseStoredApprovalDecision(entry.Body)
		if err != nil {
			return sidecar.Id{}, nil, err
		}
		approvalId, err := sidecar.IdFromBytes(decision.Decision.GetApprovalId())
		if err != nil {
			return sidecar.Id{}, nil, err
		}
		request := requests[approvalId]
		return approvalId, func() error {
			if request == nil || !decision.Binds(request) {
				return errors.New("it answers no request before it")
			}
			if decision.Decision.GetDecision() != uint32(protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE) || decision.Decision.GetUses() != 1 ||
				decision.Decision.GetChannel() != uint32(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE) {
				return errors.New("it is no yes for one use from a device")
			}
			state := self.follower.VerifiedState()
			if state == nil || len(state.IdentityKey(self.phoneId)) == 0 {
				return errors.New("the network admits no key of Dana's phone")
			}
			return decision.Verify(bridge.SignedKeyAlgDouble, state.IdentityKey(self.phoneId))
		}, nil
	case sidecar.RecordKindApprovalUse:
		use := &protocol.ApprovalUseBody{}
		if err := proto.Unmarshal(entry.Body, use); err != nil {
			return sidecar.Id{}, nil, err
		}
		approvalId, err := sidecar.IdFromBytes(use.GetApprovalId())
		if err != nil {
			return sidecar.Id{}, nil, err
		}
		request := requests[approvalId]
		return approvalId, func() error {
			if request == nil {
				return errors.New("it spends no request before it")
			}
			payload := request.Action.PayloadSha256()
			effectKey := sidecar.ApprovalEffectKey(approvalId, request.Action.ActionId(approvalId))
			if use.GetUseIndex() != 0 || use.GetState() != web6UseDone && use.GetState() != web6UseUncertain || !bytes.Equal(use.GetPayloadSha256(), payload[:]) ||
				!bytes.Equal(use.GetEffectKey(), effectKey[:]) {
				return fmt.Errorf("it is not the one use of what Dana approved: use %d in state %d", use.GetUseIndex(), use.GetState())
			}
			return nil
		}, nil
	}
	return sidecar.Id{}, func() error { return errors.New("it is no part of an approval") }, nil
}

// Each change of the RRset of recordType a person's zone holds at name, in the journal of root after serial, by the tool
// that makes it and which of that tool's changes it is.
func web6AgentChanges(ctx context.Context, root string, after uint64, name string, recordType uint16) ([]string, error) {
	rows, err := dnsCertsJournal(ctx, root, after, defaultDnsCertsSettings().JournalPageCount)
	if err != nil {
		return nil, err
	}
	changes, toolCounts := []string{}, map[string]int{}
	changed := func(tool string) {
		toolCounts[tool] += 1
		changes = append(changes, web6AgentChange(tool, toolCounts[tool]))
	}
	for _, row := range rows {
		for _, set := range row.Upserts {
			if set.Owner == name && set.Type == recordType && set.Kind == dnsservice.DnsRecordKindUser {
				changed("dns_set")
			}
		}
		for _, key := range row.Deletes {
			if key.Owner == name && key.Type == recordType {
				changed("dns_delete")
			}
		}
	}
	return changes, nil
}
