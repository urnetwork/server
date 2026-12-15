//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The hosted WEB-4 qualifier interrupts its own EVS block during an
// authenticated read of the existing listener approval. The worker streams,
// approval path, and app request keep the ordinary scenario's assertions.
package sidecare2e

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"google.golang.org/protobuf/proto"
)

const (
	web4StockPending  = "after the approving device read the pending listener request"
	web4StockDecision = "after the requester verified the signed listen decision"
	web4StockRemoved  = "after the approved listener served its request and was removed"
)

// Carries one selected read and the additional outage count for this run.
type web4StockRun struct {
	seed       string
	checkpoint string
	chaos      bool
	read       bool
	faults     int
	completed  bool
}

// A normal exact run has no scheduled settings. The stock runner explicitly
// selects the hosted leg, one decimal seed, and whether it will add an outage.
func readUserWeb4StockRun(t testing.TB) *web4StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("WEB-4 requires the hosted stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	checkpoints := [...]string{web4StockPending, web4StockDecision, web4StockRemoved}
	return &web4StockRun{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// Only the selected checkpoint performs a fresh read.
func (self *web4StockRun) at(checkpoint string) bool {
	return self != nil && self.checkpoint == checkpoint
}

// Selects the entry for the exact decision and signature the requester has
// already verified through its normal approval reader.
func (self *web4StockRun) checkDecision(ctx context.Context, t testing.TB, world *World, reader *sidecart3.T3Device,
	record *sidecar.SidecarRecord, vaultId, approverId sidecar.Id, decision *sidecar.StoredApprovalDecision) {
	t.Helper()
	var selected *sidecar.RecordReadEntry
	for _, entry := range record.Reader().Entries(vaultId) {
		if entry.Kind() != sidecar.RecordKindApprovalDecision || entry.State != sidecar.RecordEntryLive || entry.BodyInvalid ||
			!bytes.Equal(entry.Header.Header.GetWriterSidecarId(), approverId.Bytes()) {
			continue
		}
		stored, err := sidecar.ParseStoredApprovalDecision(entry.Body)
		if err != nil {
			t.Fatalf("read the approval decision in the requester vault: %v", err)
		}
		if !bytes.Equal(stored.Bytes, decision.Bytes) || !proto.Equal(stored.Signed, decision.Signed) {
			continue
		}
		if selected != nil {
			t.Fatal("the requester found the same signed decision in more than one record entry")
		}
		selected = entry
	}
	self.checkRead(ctx, t, world, reader, vaultId, approverId, selected)
}

// The authorized device reads the existing signed approval file by version.
// Over the outage it receives no metadata or bytes. After one restart it
// verifies the identical file and EVS push on the same private stores.
func (self *web4StockRun) checkRead(ctx context.Context, t testing.TB, world *World, reader *sidecart3.T3Device,
	vaultId, writerId sidecar.Id, entry *sidecar.RecordReadEntry) {
	t.Helper()
	evs := world.Block(WorldBlockEvs)
	if self.read || evs == nil || evs.RunCount() != 1 || entry == nil || entry.LogId != vaultId || entry.Header == nil ||
		entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || len(entry.Body) == 0 || len(entry.SignedBytes) == 0 ||
		len(entry.Copies) != 1 || !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), writerId.Bytes()) ||
		reader.Sidecar().Identity().SidecarId == writerId {
		t.Fatalf("WEB-4 needs a separate authorized reader and a live signed approval record %s", self.checkpoint)
	}
	streamCopy := entry.Copies[0]
	if streamCopy == nil || streamCopy.StreamSidecarId != writerId || streamCopy.Path == "" || streamCopy.Version == 0 {
		t.Fatal("the reader did not find the original approval writer's stream copy")
	}
	client, err := reader.EvsClient()
	if err != nil || client == nil {
		t.Fatalf("open the enrolled reader's EVS client: %v", err)
	}
	repo := client.Repo(vaultId)
	args := sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(writerId), Path: streamCopy.Path, Fresh: true}
	var before bytes.Buffer
	info, err := repo.ReadHead(ctx, &args, &before)
	if err != nil || info == nil || info.Path != streamCopy.Path || info.Version == 0 || info.CommitVersion != streamCopy.Version ||
		info.RefId == (sidecar.Id{}) || info.PushId == (sidecar.Id{}) || info.SignerSidecarId != writerId {
		t.Fatalf("the reader could not verify the approval's original EVS push %s: %v", self.checkpoint, err)
	}
	var signed bridge.Signed
	if err := proto.Unmarshal(entry.SignedBytes, &signed); err != nil {
		t.Fatalf("decode the independently verified approval signature: %v", err)
	}
	var stored protocol.RecordEntry
	if err := proto.Unmarshal(before.Bytes(), &stored); err != nil || !proto.Equal(stored.GetHeader(), &signed) ||
		len(signed.GetSignature()) == 0 || sidecar.RecordLeafHash(stored.GetHeader().GetBody()) != entry.Leaf || len(stored.GetSealedBody()) == 0 {
		t.Fatalf("the fresh EVS read did not contain the independently verified signed approval and its sealed body: %v", err)
	}
	if !self.chaos {
		self.read = true
		t.Logf("WEB-4 enrolled device verified the original signed approval record %s", self.checkpoint)
		return
	}

	args.Version = info.Version
	readVersion := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		signedInfo, err := repo.ReadVersion(window, &args, &body)
		return signedInfo, body.Bytes(), err
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the fixture's EVS block %s: %v", self.checkpoint, err)
	}
	missing, body, err := readVersion()
	refusal, ok := sidecar.EvsErrorOf(err)
	if missing != nil || len(body) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the enrolled reader did not observe a retryable EVS 503 with zero approval bytes %s: %v", self.checkpoint, err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != 1 {
		t.Fatal("the fixture's EVS block did not stay stopped through the enrolled device's read")
	}
	t.Logf("WEB-4 enrolled device observed a retryable EVS 503 with zero approval bytes %s", self.checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the fixture's EVS block on its existing stores: %v", err)
	}
	if evs.RunCount() != 2 {
		t.Fatal("the fixture's EVS block did not start exactly one new run")
	}
	after, body, err := readVersion()
	if err != nil || after == nil || after.Path != info.Path || after.RefId != info.RefId || after.Version != info.Version ||
		after.CommitVersion != info.CommitVersion || after.PushId != info.PushId || after.SignerSidecarId != info.SignerSidecarId ||
		after.GitOid != info.GitOid || !bytes.Equal(body, before.Bytes()) {
		t.Fatalf("the enrolled reader did not recover the same signed approval record %s: %v", self.checkpoint, err)
	}
	self.read = true
	self.faults++
	t.Logf("WEB-4 enrolled device recovered the same signed approval record %s", self.checkpoint)
}

// Checks the shared socket and key services kept their original lifetime.
func (self *web4StockRun) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	if !self.read || self.faults != wantFaults || world.Block(WorldBlockEvs).RunCount() != 1+wantFaults ||
		world.Block(WorldBlockGkm).RunCount() != 1 || world.Block(WorldBlockSockets).RunCount() != 1 {
		t.Fatalf("WEB-4 selected read completed=%t, verified EVS outages=%d, wanted %d with the original GKM and sockets runs", self.read, self.faults, wantFaults)
	}
	self.completed = true
}

// Reports qualification only after the complete unskipped worker and approval
// journey has finished, including test cleanup.
func (self *web4StockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("WEB-4 did not finish its worker drain and authorized listener journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"WEB-4","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}
