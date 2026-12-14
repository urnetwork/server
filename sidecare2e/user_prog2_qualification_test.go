//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"google.golang.org/protobuf/proto"
)

const (
	prog2StockNotified = "after the phone opened the private digest from its vault notification"
	prog2StockPending  = "after the phone verified the outgoing digest's pending approval"
	prog2StockDenied   = "after the phone signed the denial of the outgoing digest"
)

// Counts the observed EVS interruption at the seed's selected checkpoint.
type userProg2StockRun struct {
	seed       string
	checkpoint string
	chaos      bool
	verified   bool
	faults     int
	completed  bool
}

// Direct runs keep the ordinary journey. The default stock leg explicitly
// supplies a decimal checkpoint seed and whether it adds the outage.
func readUserProg2StockRun(t testing.TB) *userProg2StockRun {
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
		t.Fatal("PROG-2 requires the default stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	checkpoints := [...]string{prog2StockNotified, prog2StockPending, prog2StockDenied}
	return &userProg2StockRun{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// Only the selected point in the ordinary journey reads the digest again.
func (self *userProg2StockRun) at(checkpoint string) bool {
	return self != nil && self.checkpoint == checkpoint
}

// The enrolled phone uses its own authorized EVS client to read the existing
// digest's pinned file. Full stops the owned EVS block for one fresh read and
// then verifies the same signed file, its original writer and its sealed bytes.
func (self *userProg2StockRun) checkDigest(ctx context.Context, t testing.TB, world *World, data *userProg2Data,
	note *sidecar.RecordReadEntry, runId sidecar.Id) {
	t.Helper()
	phone := data.phone.app.Core()
	runnerId := data.runner.Sidecar().Identity().SidecarId
	phoneId := phone.Identity().SidecarId
	client := phone.EvsClient()
	evs := world.Block(WorldBlockEvs)
	if self.verified || evs == nil || evs.RunCount() != 1 || client == nil || phoneId == (sidecar.Id{}) || phoneId == runnerId ||
		note.LogId != data.vaultId || note.State != sidecar.RecordEntryLive || note.BodyInvalid || !note.Flagged || len(note.SignedBytes) == 0 ||
		len(note.Copies) != 1 || !bytes.Equal(note.Header.Header.GetWriterSidecarId(), runnerId.Bytes()) ||
		!bytes.Equal(note.Header.Header.GetRunId(), runId.Bytes()) {
		t.Fatalf("PROG-2 needs the independently verified private digest on the original phone %s", self.checkpoint)
	}
	streamCopy := note.Copies[0]
	if streamCopy == nil || streamCopy.StreamSidecarId != runnerId || streamCopy.Path == "" || streamCopy.Version == 0 {
		t.Fatal("the exact digest did not have its original writer's vault stream copy")
	}
	repo := client.Repo(data.vaultId)
	args := sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(runnerId), Path: streamCopy.Path, Fresh: true}
	var original bytes.Buffer
	head, err := repo.ReadHead(ctx, &args, &original)
	if err != nil || head == nil || head.Path != args.Path || head.Version == 0 || head.CommitVersion != streamCopy.Version ||
		head.RefId == (sidecar.Id{}) || head.PushId == (sidecar.Id{}) || head.SignerSidecarId != runnerId {
		t.Fatalf("the phone could not open the digest's original verified EVS push %s: %v", self.checkpoint, err)
	}
	var signed bridge.Signed
	if err := proto.Unmarshal(note.SignedBytes, &signed); err != nil {
		t.Fatalf("open the phone-verified digest signature: %v", err)
	}
	var stored protocol.RecordEntry
	if err := proto.Unmarshal(original.Bytes(), &stored); err != nil || !proto.Equal(stored.GetHeader(), &signed) ||
		len(signed.GetSignature()) == 0 || sidecar.RecordLeafHash(stored.GetHeader().GetBody()) != note.Leaf || len(stored.GetSealedBody()) == 0 {
		t.Fatalf("the phone's fresh EVS read did not contain the verified signed digest and its sealed body: %v", err)
	}

	args.Version = head.Version
	readVersion := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := repo.ReadVersion(window, &args, &body)
		return info, body.Bytes(), err
	}
	sameFile := func(info *sidecar.EvsFileInfo, body []byte) bool {
		return info != nil && info.Path == head.Path && info.RefId == head.RefId && info.Version == head.Version &&
			info.CommitVersion == head.CommitVersion && info.PushId == head.PushId && info.SignerSidecarId == head.SignerSidecarId &&
			info.GitOid == head.GitOid && bytes.Equal(body, original.Bytes())
	}
	if info, body, err := readVersion(); err != nil || !sameFile(info, body) {
		t.Fatalf("the phone could not verify the exact pinned digest version %s: %v", self.checkpoint, err)
	}
	t.Logf("PROG-2 the enrolled phone verified the original signed digest version %s", self.checkpoint)
	if self.chaos {
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop the fixture's EVS block %s: %v", self.checkpoint, err)
		}
		info, body, err := readVersion()
		refusal, ok := sidecar.EvsErrorOf(err)
		if info != nil || len(body) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
			t.Fatalf("the phone did not observe retryable EVS 503 with zero digest bytes %s: %v", self.checkpoint, err)
		}
		if _, up := evs.Status(); up || evs.RunCount() != 1 {
			t.Fatal("the fixture's EVS block did not stay stopped through the phone's read")
		}
		t.Logf("PROG-2 the enrolled phone observed retryable EVS 503 with zero digest bytes %s", self.checkpoint)
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("restart the fixture's EVS block on its existing stores: %v", err)
		}
		if evs.RunCount() != 2 {
			t.Fatal("the fixture's EVS block did not start exactly one new run")
		}
		if info, body, err := readVersion(); err != nil || !sameFile(info, body) {
			t.Fatalf("the phone did not recover the same signed digest version %s: %v", self.checkpoint, err)
		}
		read := verifyUserProg2Note(ctx, t, data.phoneRecord.Reader(), data.vaultId, runId, runnerId)
		if read.EntryId != note.EntryId || read.Leaf != note.Leaf || !bytes.Equal(read.SignedBytes, note.SignedBytes) ||
			!bytes.Equal(read.Body, note.Body) {
			t.Fatal("the recovered vault read did not keep the original verified private digest")
		}
		self.faults++
		t.Logf("PROG-2 the enrolled phone recovered the same signed digest version %s", self.checkpoint)
	}
	self.verified = true
}

// Requires the selected read and a single isolated EVS restart on a full run.
func (self *userProg2StockRun) finish(t testing.TB, world *World) {
	t.Helper()
	want := 0
	if self.chaos {
		want = 1
	}
	if !self.verified || self.faults != want || world.Block(WorldBlockEvs).RunCount() != 1+want {
		t.Fatalf("PROG-2 selected digest read verified=%t with %d EVS outages, want verified with %d", self.verified, self.faults, want)
	}
	for _, name := range []string{WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge} {
		if block := world.Block(name); block == nil || block.RunCount() != 1 {
			t.Fatalf("the PROG-2 fixture did not keep its original %s run", name)
		}
	}
	self.completed = true
}

// Records qualification after the completed private journey and teardown.
func (self *userProg2StockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("PROG-2 did not finish its digest and phone approval journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"PROG-2","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}
