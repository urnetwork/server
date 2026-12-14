//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The scheduled full phase verifies the phone's original signed budget
// decision and the requester's wallet through one private EVS outage.
package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"google.golang.org/protobuf/proto"
)

const (
	userPay4StockPrefix    = "PAY-4 stock "
	userPay4AgentCap       = "the agent cap and the in-flight reservation refusal were verified"
	userPay4PhoneApproval  = "the separate phone approved the raise while the original agent still hit its cap"
	userPay4RaiseReplay    = "the lost-reply raise replay kept one durable agent-only budget raise"
	userPay4CappedReceipts = "the two capped receipts, the device and member lines and zero holds were verified"
	userPay4Outage         = "the enrolled requester observed a retryable EVS 503 with zero approval bytes"
	userPay4Recovered      = "the same requester recovered the signed phone decision and unchanged ledger"
)

// Selects the checkpoint from the stock runner's decimal seed.
type userPay4StockRun struct {
	seed       string
	chaos      bool
	checkpoint string
	faults     int
}

// The test reaches its provider through the existing synthetic transport.
func readUserPay4Stock(t *testing.T) *userPay4StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("PAY-4 scheduling requires the default stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{userPay4PhoneApproval, userPay4RaiseReplay, userPay4CappedReceipts}
	return &userPay4StockRun{seed: seedText, chaos: chaos == "1", checkpoint: checkpoints[seed%uint64(len(checkpoints))]}
}

// The isolated child witnesses the existing assertions and its one added outage.
func (self *userPay4StockRun) note(t testing.TB, message string) {
	t.Helper()
	if self != nil {
		t.Log(userPay4StockPrefix + message)
	}
}

// The settled charges and optional durable raise already checked by PAY-4.
type userPay4LedgerPoint struct {
	charges   int
	raise     *computemodel.ComputeBudgetRaise
	reference []byte
}

// Fresh reads use the same admitted laptop and the original phone's forward-only
// vault stream. The added fault concerns EVS, while the compute ledger remains readable.
func (self *userPay4StockRun) recover(ctx context.Context, t testing.TB, world *computeLedgerWorld,
	approval *computeBudgetApproval, approvalId sidecar.Id, checkpoint string, point userPay4LedgerPoint,
) {
	t.Helper()
	if self == nil || !self.chaos || self.checkpoint != checkpoint {
		return
	}
	evs, gkm, broker := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm), world.Block(worldBlockComputeLedger)
	if self.faults != 0 || evs.RunCount() != 1 || gkm.RunCount() != 1 {
		t.Fatal("PAY-4 requires the original private EVS and key-service runs")
	}
	brokerRuns := broker.RunCount()
	reader := approval.requester.Sidecar()
	identity := reader.Identity()
	writerId := approval.approver.Sidecar().Identity().SidecarId
	client, err := approval.requester.EvsClient()
	if err != nil || client == nil || identity == nil || identity.SidecarId == writerId || !reader.Admitted() {
		t.Fatalf("PAY-4 needs an independent admitted reader for the phone's decision: %v", err)
	}
	record := approval.records[0]
	vaultId, err := record.SessionReader().VaultId()
	if err != nil || vaultId == (sidecar.Id{}) {
		t.Fatalf("read the requester's authorized member vault: %v", err)
	}
	decision, err := record.Approvals().Decision(ctx, approvalId)
	if err != nil || decision == nil || !bytes.Equal(decision.Decision.GetApprovalId(), approvalId.Bytes()) ||
		!bytes.Equal(decision.Signed.GetSignerId(), writerId.Bytes()) ||
		protocol.ApprovalChannel(decision.Decision.GetChannel()) != protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE ||
		protocol.ApprovalVerdict(decision.Decision.GetDecision()) != protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE ||
		decision.Decision.GetUses() != 1 {
		t.Fatalf("the requester did not verify the other device's exact one-use budget decision: %v", err)
	}
	entries, _ := record.Reader().EntriesOfKinds(vaultId, 0, sidecar.RecordKindApprovalDecision)
	var entry *sidecar.RecordReadEntry
	parsedCount, sameIdCount := 0, 0
	for _, candidate := range entries {
		if candidate.State != sidecar.RecordEntryLive || candidate.BodyInvalid {
			continue
		}
		// A record stores the Signed envelope. The verified decision's Bytes are its inner body.
		parsed, err := sidecar.ParseStoredApprovalDecision(candidate.Body)
		if err != nil {
			continue
		}
		parsedCount++
		if !bytes.Equal(parsed.Decision.GetApprovalId(), approvalId.Bytes()) {
			continue
		}
		sameIdCount++
		if !proto.Equal(parsed.Signed, decision.Signed) || !bytes.Equal(parsed.Bytes, decision.Bytes) {
			continue
		}
		if entry != nil {
			t.Fatal("the signed budget decision appeared in more than one record")
		}
		entry = candidate
	}
	if entry == nil {
		t.Fatalf("no signed record matched the verified budget decision among %d entries (%d parsed, %d with the same approval ID)",
			len(entries), parsedCount, sameIdCount)
	}
	if entry.LogId != vaultId || entry.Header == nil || len(entry.SignedBytes) == 0 ||
		!bytes.Equal(entry.Header.Header.GetWriterSidecarId(), writerId.Bytes()) || len(entry.Copies) != 1 {
		t.Fatal("the matching approval record did not retain its original signed header and phone stream copy")
	}
	streamCopy := entry.Copies[0]
	if streamCopy == nil || streamCopy.StreamSidecarId != writerId || streamCopy.Path == "" || streamCopy.Version == 0 {
		t.Fatal("the signed decision did not include its original phone stream revision")
	}
	repo := client.Repo(vaultId)
	args := &sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(writerId), Path: streamCopy.Path, Fresh: true}
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		t.Helper()
		current := reader.Identity()
		active, err := approval.requester.EvsClient()
		if err != nil || approval.requester.Sidecar() != reader || active != client || !reader.Admitted() ||
			current == nil || current.SidecarId != identity.SidecarId || current.ClientId != identity.ClientId ||
			current.Generation != identity.Generation {
			t.Fatalf("the same admitted PAY-4 requester must read all three times: %v", err)
		}
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		open := repo.ReadHead
		if args.Version != 0 {
			open = repo.ReadVersion
		}
		info, err := open(window, args, &body)
		return info, body.Bytes(), err
	}
	before, body, err := read()
	if err != nil || before == nil || before.Path != streamCopy.Path || before.Version == 0 || before.CommitVersion != streamCopy.Version ||
		before.RefId == (sidecar.Id{}) || before.PushId == (sidecar.Id{}) || before.SignerSidecarId != writerId {
		t.Fatalf("the requester did not freshly verify the original signed decision push: %v", err)
	}
	var signed bridge.Signed
	if err := proto.Unmarshal(entry.SignedBytes, &signed); err != nil {
		t.Fatalf("decode the independently verified signature: %v", err)
	}
	var stored protocol.RecordEntry
	if err := proto.Unmarshal(body, &stored); err != nil || !proto.Equal(stored.GetHeader(), &signed) ||
		len(signed.GetSignature()) == 0 || sidecar.RecordLeafHash(signed.GetBody()) != entry.Leaf || len(stored.GetSealedBody()) == 0 {
		t.Fatalf("the EVS revision did not contain the verified signed decision and sealed body: %v", err)
	}
	args.RefId = &before.RefId
	args.Version = before.Version

	beforeBalance := point.check(ctx, t, world, approval, approvalId)
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the private PAY-4 EVS block: %v", err)
	}
	missing, down, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if missing != nil || len(down) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the requester did not observe a retryable EVS 503 with zero approval bytes: %v", err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != 1 || gkm.RunCount() != 1 || broker.RunCount() != brokerRuns {
		t.Fatal("the PAY-4 fault must stop only the owned EVS block")
	}
	self.note(t, userPay4Outage)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart PAY-4 EVS on the same private stores: %v", err)
	}
	if evs.RunCount() != 2 || gkm.RunCount() != 1 || broker.RunCount() != brokerRuns {
		t.Fatal("the private PAY-4 EVS block did not start exactly one replacement")
	}
	after, recovered, err := read()
	if err != nil || after == nil || after.Path != before.Path || after.RefId != before.RefId || after.Version != before.Version ||
		after.CommitVersion != before.CommitVersion || after.PushId != before.PushId || after.SignerSidecarId != before.SignerSidecarId ||
		after.ClientId != before.ClientId || !bytes.Equal(recovered, body) {
		t.Fatalf("the same requester did not recover the phone's original signed decision: %v", err)
	}
	afterBalance := point.check(ctx, t, world, approval, approvalId)
	if afterBalance.Version != beforeBalance.Version || afterBalance.State != beforeBalance.State ||
		afterBalance.BalanceNanoUsd != beforeBalance.BalanceNanoUsd {
		t.Fatal("the PAY-4 wallet changed during the EVS outage")
	}
	self.faults++
	self.note(t, userPay4Recovered)
}

// The separate compute API and native requester ledger retain the completed work.
func (point userPay4LedgerPoint) check(ctx context.Context, t testing.TB, world *computeLedgerWorld,
	approval *computeBudgetApproval, id sidecar.Id,
) *sidecar.ComputeBalance {
	t.Helper()
	wantState, used := sidecar.ApprovalStatusApproved, 0
	if point.raise != nil {
		wantState, used = sidecar.ApprovalStatusSpent, 1
	}
	status, err := approval.gate.Inbox().Status(id)
	if err != nil || status == nil || status.ApprovalId != id || status.State != wantState ||
		status.Uses != 1 || status.UsedCount != used ||
		!slices.Equal(status.Channels, []protocol.ApprovalChannel{protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE}) {
		t.Fatalf("the requester did not retain the signed budget use at %s: %+v (%v)", wantState, status, err)
	}
	requireComputeBudgetRaiseCount(ctx, t, world.env, approval.networkId, used)
	if point.raise != nil {
		row := requireComputeBudgetRaiseResult(ctx, t, world.env, point.reference, *point.raise)
		requireComputePrivacyBudgetCap(ctx, t, world.env, computemodel.ComputeBudgetKey(row.NetworkId, row.SubjectId), row)
	}
	balance, err := world.client(approval.requester).Balance(ctx)
	want := directFixtureFunding - int64(point.charges)*directFixtureReserve
	if err != nil || balance == nil || balance.AvailableNanoUsd != want || balance.HeldNanoUsd != 0 {
		t.Fatalf("the requester did not retain the capped wallet debit and zero holds: %+v (%v)", balance, err)
	}
	return balance
}

// Nightly adds no outages and full adds exactly one.
func (self *userPay4StockRun) finish(t testing.TB, world *computeLedgerWorld) {
	t.Helper()
	if self == nil {
		return
	}
	want := 0
	if self.chaos {
		want = 1
	}
	if self.faults != want || world.Block(WorldBlockEvs).RunCount() != 1+want {
		t.Fatalf("PAY-4 verified %d private EVS outages, want %d", self.faults, want)
	}
	self.note(t, fmt.Sprintf("completed with %d verified outages", self.faults))
}

// The actual stock test process checks the isolated child's exact witness and
// emits the qualification. Unrelated child logs stay in the child.
func (self *userPay4StockRun) report(t *testing.T, output []byte) {
	t.Helper()
	if self == nil {
		return
	}
	witness := []string{}
	for _, line := range strings.Split(string(output), "\n") {
		_, message, marked := strings.Cut(line, userPay4StockPrefix)
		if marked {
			witness = append(witness, strings.TrimSpace(message))
		}
	}
	want := []string{}
	for _, phase := range []string{userPay4AgentCap, userPay4PhoneApproval, userPay4RaiseReplay, userPay4CappedReceipts} {
		want = append(want, phase)
		if self.chaos && phase == self.checkpoint {
			want = append(want, userPay4Outage, userPay4Recovered)
		}
	}
	faults := 0
	if self.chaos {
		faults = 1
	}
	want = append(want, fmt.Sprintf("completed with %d verified outages", faults))
	if !slices.Equal(witness, want) {
		t.Fatalf("the isolated PAY-4 child's witness was %q, want %q", witness, want)
	}
	for _, message := range witness {
		self.note(t, message)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"PAY-4","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, faults)
}
