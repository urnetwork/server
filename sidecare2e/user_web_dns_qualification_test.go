//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// WEB-6 full phases cut the owned DNS API while the private authoritative edge stays up.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const (
	userWeb6DeploymentRecords = "deployment-records"
	userWeb6ApprovedSet       = "approved-set"
	userWeb6ApprovedDelete    = "approved-delete"
)

type userWeb6Qualification struct {
	seed       uint64
	checkpoint string
	faults     int
}

// A direct replay keeps the original DNS and approval scenarios.
func readUserWeb6Qualification(t *testing.T) *userWeb6Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("WEB-6 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	qualification := &userWeb6Qualification{seed: seed}
	if chaos == "1" {
		checkpoints := [...]string{userWeb6DeploymentRecords, userWeb6ApprovedSet, userWeb6ApprovedDelete}
		qualification.checkpoint = checkpoints[seed%uint64(len(checkpoints))]
	}
	return qualification
}

func (self *userWeb6Qualification) at(checkpoint string) bool {
	return self != nil && self.checkpoint == checkpoint
}

func (self *userWeb6Qualification) report(t *testing.T, completed int) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	chaos := self.checkpoint != ""
	wantFaults := 0
	if chaos {
		wantFaults = 1
	}
	if completed != 2 || self.faults != wantFaults {
		t.Fatalf("WEB-6 completed %d subtests and verified %d extra DNS API outages (want 2 and %d)", completed, self.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"WEB-6","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(self.seed, 10), chaos, self.faults)
}

type userWeb6DnsWitness struct {
	after        uint64
	serial       uint64
	records      []dns.RR
	deniedName   string
	decisions    userWeb6PhoneDecisions
	duringOutage func()
}

// Verifies the same authoritative RRsets while the DNS API is stopped and after its return. The edge journal
// client must receive HTTP 503 in between two successful authenticated reads of the same rows.
func (self *userWeb6Qualification) recover(t testing.TB, ctx context.Context, world *World, keys *dnsCertsZoneKeys, settings *WorldDnsSettings, witness userWeb6DnsWitness) {
	t.Helper()
	if self.faults != 0 {
		t.Fatal("WEB-6 already verified the seed's DNS API outage")
	}
	feedSettings, err := world.dnsSettings()
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Transport: world.T3().Api().Transport(),
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	feed, err := dnsservice.NewDnsFeedHttp(world.T3().Api().ServiceOrigin("dns"), world.credentials.dnsBearer, client, feedSettings)
	if err != nil {
		t.Fatal(err)
	}
	readJournal := func() ([]byte, int) {
		t.Helper()
		readCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
		defer cancel()
		answer, err := feed.Journal(readCtx, keys.root, witness.after)
		if err != nil {
			t.Fatalf("read the owned DNS journal: %v", err)
		}
		if answer == nil || answer.Root != keys.root || answer.Serial != witness.serial || answer.Reload || len(answer.Rows) == 0 ||
			answer.Rows[0].Serial != witness.after+1 || answer.Rows[len(answer.Rows)-1].Serial != witness.serial {
			t.Fatalf("the owned journal did not hold the complete %s sequence from %d to %d", self.checkpoint, witness.after+1, witness.serial)
		}
		data, err := json.Marshal(answer.Rows)
		if err != nil {
			t.Fatalf("encode the authenticated journal rows: %v", err)
		}
		return data, len(answer.Rows)
	}
	readSignedDns := func(activeKeys *dnsCertsZoneKeys) {
		t.Helper()
		serial := userWebDnsAwaitSerial(t, ctx, world, activeKeys, witness.serial, witness.serial, settings)
		if serial != witness.serial {
			t.Fatalf("the signed SOA serial changed at the %s checkpoint from %d to %d", self.checkpoint, witness.serial, serial)
		}
		userWebDnsReadRecords(t, ctx, world, activeKeys, witness.records, settings)
		if witness.deniedName != "" {
			userWebDnsCheckDenial(t, ctx, world, activeKeys, witness.deniedName, settings)
		}
	}

	readSignedDns(keys)
	beforeRows, rowCount := readJournal()
	beforeDecisions := witness.decisions.read(t, ctx)
	runs := make(map[*worldBlock]int, len(world.blocks))
	for _, block := range world.blocks {
		runs[block] = block.RunCount()
	}
	dnsBlock := world.Block(WorldBlockDns)
	if err := world.Stop(WorldBlockDns); err != nil {
		t.Fatalf("stop the owned DNS API: %v", err)
	}
	offlineCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
	answer, offlineErr := feed.Journal(offlineCtx, keys.root, witness.after)
	cancel()
	wantError := fmt.Sprintf("%s: %s answered %d", dnsservice.ErrDnsFeedRefused, dnsservice.DnsJournalPath, http.StatusServiceUnavailable)
	if answer != nil || !errors.Is(offlineErr, dnsservice.ErrDnsFeedRefused) || offlineErr.Error() != wantError {
		t.Fatalf("the journal while the owned API was stopped returned an answer=%t, error=%v", answer != nil, offlineErr)
	}
	readSignedDns(keys)
	t.Logf("WEB-6 DNS API offline checkpoint=%s journal_http=503 edge_serial=%d", self.checkpoint, witness.serial)
	if witness.duringOutage != nil {
		witness.duringOutage()
	}

	if err := world.Start(WorldBlockDns); err != nil {
		t.Fatalf("start the owned DNS API on its original stores: %v", err)
	}
	for block, before := range runs {
		if block == dnsBlock {
			before++
		}
		if after := block.RunCount(); after != before {
			t.Fatalf("%s has %d runs after the DNS API outage, want %d", block.Name(), after, before)
		}
	}
	afterRows, _ := readJournal()
	if !bytes.Equal(afterRows, beforeRows) {
		t.Fatal("the authorized journal read changed after the DNS API returned")
	}
	afterKeys, err := newDnsCertsZoneKeys(ctx, world, settings)
	if err != nil {
		t.Fatalf("read and verify the DNSKEY set against the pinned trust anchor: %v", err)
	}
	if afterKeys.root != keys.root || !maps.EqualFunc(afterKeys.keys, keys.keys, func(a, b *dns.DNSKEY) bool {
		return a.String() == b.String()
	}) {
		t.Fatal("the verified authoritative DNSKEY set changed during the DNS API outage")
	}
	readSignedDns(afterKeys)
	if !slices.EqualFunc(witness.decisions.read(t, ctx), beforeDecisions, bytes.Equal) {
		t.Fatal("the signed phone decisions changed after the DNS API returned")
	}
	self.faults++
	t.Logf("WEB-6 DNS API recovered checkpoint=%s journal_serial=%d journal_rows=%d journal_sha256=%x authoritative_dnssec=verified signed_phone_decisions=%d other_block_runs=unchanged",
		self.checkpoint, witness.serial, rowCount, sha256.Sum256(beforeRows), len(beforeDecisions))
}

type userWeb6PhoneDecisions struct {
	record   *sidecar.SidecarRecord
	follower *sidecar.SidecarConfigFollower
	phoneId  sidecar.Id
	memberId sidecar.Id
	ids      []sidecar.Id
}

// Syncs the authorized requester replica, verifies the original decisions with the enrolled phone's key,
// and preserves the exact signed body and signature in the encoded envelopes.
func (self userWeb6PhoneDecisions) read(t testing.TB, ctx context.Context) [][]byte {
	t.Helper()
	if len(self.ids) == 0 {
		return nil
	}
	state := self.follower.VerifiedState()
	if state == nil {
		t.Fatal("the requester has no verified phone configuration")
	}
	key := state.IdentityKey(self.phoneId)
	if len(key) == 0 {
		t.Fatal("the requester has no verified identity key for Dana's phone")
	}
	approvals := self.record.Approvals()
	decisions := make([][]byte, 0, len(self.ids))
	for _, id := range self.ids {
		stored, err := approvals.Decision(ctx, id)
		if err != nil {
			t.Fatalf("read the signed approval from the requester's member record: %v", err)
		}
		decision := stored.Decision
		if !bytes.Equal(decision.GetApprovalId(), id.Bytes()) || !bytes.Equal(decision.GetApproverMemberId(), self.memberId.Bytes()) ||
			decision.GetDecision() != uint32(protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE) || decision.GetUses() != 1 ||
			decision.GetChannel() != uint32(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE) {
			t.Fatal("the member record did not return the matching single-use phone approval")
		}
		if err := stored.Verify(bridge.SignedKeyAlgEd25519, key); err != nil {
			t.Fatalf("verify the recorded decision under Dana's enrolled phone key: %v", err)
		}
		envelope, err := proto.MarshalOptions{Deterministic: true}.Marshal(stored.Signed)
		if err != nil {
			t.Fatalf("encode the signed approval envelope: %v", err)
		}
		decisions = append(decisions, envelope)
	}
	return decisions
}

// Matches the shipped DNS-only uncertainty response. Other retryable errors carry different guarantees.
func userWeb6DeleteUncertain(result *mcpclient.CallToolResult, err error) bool {
	code, retryable, ok := mcp.McpErrorCode(err)
	var wire *jsonrpc.Error
	return result == nil && ok && code == mcp.McpCodeFailed && retryable && errors.As(err, &wire) &&
		wire.Message == "the write may have landed: call again with the same arguments, which writes nothing twice"
}

// Uses the original MCP session and exact approved call. Only a typed uncertain response warrants another presentation.
func userWeb6ReplayDelete(ctx context.Context, session *mcpclient.ClientSession, call *mcpclient.CallToolParams, settings *WorldDnsSettings, checkReservation func()) (*mcpclient.CallToolResult, error, int) {
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	uncertainResponses := 0
	for {
		result, err := session.CallTool(ctx, call)
		if !userWeb6DeleteUncertain(result, err) {
			return result, err, uncertainResponses
		}
		uncertainResponses++
		checkReservation()
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("reconcile the approved dns_delete after %d uncertain responses: %w", uncertainResponses, ctx.Err()), uncertainResponses
		case <-time.After(settings.RetryInterval):
		}
	}
}

func userWeb6DeleteActionId(t testing.TB, inbox *sidecar.ApprovalInbox, approvalId sidecar.Id, state sidecar.ApprovalStatusState, usedCount int) [sha256.Size]byte {
	t.Helper()
	status, err := inbox.Status(approvalId)
	if err != nil || status == nil || status.ApprovalId != approvalId || status.State != state ||
		status.Uses != 1 || status.UsedCount != usedCount || len(status.ActionId) != sha256.Size ||
		!slices.Equal(status.Channels, []protocol.ApprovalChannel{protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE}) {
		t.Fatalf("requester's delete approval = %+v (%v), want %s with %d reserved", status, err, state, usedCount)
	}
	return [sha256.Size]byte(status.ActionId)
}

// Independently counts the owned DNS store's committed uses and verifies the original action's key.
func userWeb6RequireDeleteSpend(t testing.TB, ctx context.Context, networkId server.Id, approvalId sidecar.Id, effectKey [sha256.Size]byte, wantCount int) {
	t.Helper()
	var total, matching int
	var readErr error
	server.Db(ctx, func(conn server.PgConn) {
		readErr = conn.QueryRow(ctx, `
			SELECT count(*), count(*) FILTER (
				WHERE use_index = 0 AND effect_key = $3 AND state = 'done' AND result IS NOT NULL
			)
			FROM approval_use WHERE network_id = $1 AND approval_id = $2
		`, networkId, server.Id(approvalId), effectKey[:]).Scan(&total, &matching)
	})
	if readErr != nil || total != wantCount || matching != wantCount {
		t.Fatalf("delete approval's DNS store has %d uses and %d matching committed results (%v), want %d each", total, matching, readErr, wantCount)
	}
}
