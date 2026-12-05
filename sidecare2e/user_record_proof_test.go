//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

// REC-5 follows an actual Git commit through signed hosted records and runs
// the shipped offline verifier with the auditor's separate key and selection.
func TestE2eUserRec5(t *testing.T) {
	stock := readUserRec5Schedule(t)
	binary := os.Getenv("UR_REC5_CLI")
	if binary == "" {
		if stock != nil {
			t.Fatal("the scheduled case requires the fixture's pinned native ur executable in UR_REC5_CLI")
		}
		t.Skip("set UR_REC5_CLI to the fixture's native ur executable")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("UR_REC5_CLI must be an absolute path")
	}
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	runUserVaultDisclosureAndErasure(t, binary, stock)
}

type userRec5Checkpoint string

const (
	userRec5AfterVaultOpening userRec5Checkpoint = "after-vault-opening"
	userRec5AfterGitProof     userRec5Checkpoint = "after-git-proof"
	userRec5AfterErasure      userRec5Checkpoint = "after-signed-erasure"
)

type userRec5StockRun struct {
	seed        string
	checkpoint  userRec5Checkpoint
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

func readUserRec5Schedule(t testing.TB) *userRec5StockRun {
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
		t.Fatal("REC-5 scheduling requires the hosted stack variant, a canonical decimal seed, and an explicit chaos mode")
	}
	stock := &userRec5StockRun{seed: seedText}
	if chaos == "1" {
		checkpoints := [...]userRec5Checkpoint{userRec5AfterGitProof, userRec5AfterErasure, userRec5AfterVaultOpening}
		stock.checkpoint = checkpoints[seed%uint64(len(checkpoints))]
	}
	return stock
}

func (stock *userRec5StockRun) watch(world *World) {
	world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
		stock.storeFaults.Add(1)
	})
}

func (stock *userRec5StockRun) at(checkpoint userRec5Checkpoint) bool {
	return stock != nil && stock.checkpoint == checkpoint
}

func (stock *userRec5StockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	chaos := stock.checkpoint != ""
	wantCuts := 0
	if chaos {
		wantCuts = 1
	}
	if storeFaults := stock.storeFaults.Load(); !stock.completed || stock.cuts != wantCuts || storeFaults != 0 {
		t.Fatalf("REC-5 completed=%t, verified %d EVS outages (want %d), and observed %d store fault plans",
			stock.completed, stock.cuts, wantCuts, storeFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"REC-5","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		stock.seed, chaos, stock.cuts)
}

// The independently enrolled phone verifies the expected record and reads its
// exact EVS file version across a stop and restart on the same stores.
func (stock *userRec5StockRun) checkRecord(ctx context.Context, t testing.TB, world *World, reader *sidecar.RecordReader,
	client *sidecar.EvsClient, writer *sidecar.SidecarIdentity, logId, entryId sidecar.Id, kind sidecar.RecordKind, want proto.Message) {
	t.Helper()
	if client == nil {
		t.Fatal("the phone's EVS client is unavailable")
	}
	if err := reader.Sync(ctx, logId); err != nil {
		t.Fatalf("sync the selected record on the phone at %s: %v", stock.checkpoint, err)
	}
	entry, ok := reader.Entry(logId, entryId)
	if !ok || entry.Header == nil || entry.Kind() != kind || entry.State != sidecar.RecordEntryLive ||
		entry.BodyInvalid || len(entry.Copies) != 1 || !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), writer.SidecarId.Bytes()) {
		t.Fatalf("the phone did not verify the selected signed %s at %s", kind, stock.checkpoint)
	}
	body := want.ProtoReflect().New().Interface()
	if err := proto.Unmarshal(entry.Body, body); err != nil || !proto.Equal(body, want) {
		t.Fatalf("the selected signed %s did not have the expected body at %s: %v", kind, stock.checkpoint, err)
	}
	source := entry.Copies[0]
	if source == nil || source.StreamSidecarId != writer.SidecarId || source.Path == "" || source.Version == 0 {
		t.Fatalf("the phone did not identify the selected record's stream, path and commit at %s", stock.checkpoint)
	}
	header := &bridge.Signed{}
	if err := proto.Unmarshal(entry.SignedBytes, header); err != nil {
		t.Fatalf("parse the selected %s signature: %v", kind, err)
	}
	if err := bridge.VerifySigned(header, sidecar.RecordEntryPurpose, bridge.SignedType_SIGNED_RECORD_HEADER,
		bridge.SignedKeyAlgEd25519, writer.IdentityPublicKey); err != nil {
		t.Fatalf("verify the selected %s with the separately pinned writer key: %v", kind, err)
	}
	repo := client.Repo(logId)
	var original bytes.Buffer
	baseline, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{
		RefName: sidecar.RecordStreamRefName(writer.SidecarId), Path: source.Path, Fresh: true,
	}, &original)
	if err != nil || baseline == nil || baseline.Path != source.Path || baseline.Version == 0 ||
		baseline.CommitVersion != source.Version || baseline.RefId == (sidecar.Id{}) ||
		baseline.PushId == (sidecar.Id{}) || baseline.GitOid == (sidecar.EvsGitOid{}) ||
		baseline.SignerSidecarId != writer.SidecarId {
		t.Fatalf("read the original signed EVS file at %s: %v", stock.checkpoint, err)
	}
	var file protocol.RecordEntry
	if err := proto.Unmarshal(original.Bytes(), &file); err != nil || !proto.Equal(file.GetHeader(), header) ||
		sidecar.RecordLeafHash(header.GetBody()) != entry.Leaf || len(file.GetSealedBody()) == 0 {
		t.Fatalf("the EVS file did not carry the phone's verified signed %s: %v", kind, err)
	}
	args := &sidecar.EvsReadArgs{RefId: &baseline.RefId, Path: source.Path, Version: baseline.Version, Fresh: true}
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var contents bytes.Buffer
		info, err := repo.ReadVersion(window, args, &contents)
		return info, contents.Bytes(), err
	}

	block := world.Block(WorldBlockEvs)
	runs := block.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the fixture's hosted EVS at %s: %v", stock.checkpoint, err)
	}
	info, contents, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(contents) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the phone did not see retryable EVS 503 with zero bytes at %s: %v", stock.checkpoint, err)
	}
	if _, available := block.Status(); available || block.RunCount() != runs {
		t.Fatalf("EVS did not stay stopped through the phone's read at %s", stock.checkpoint)
	}
	t.Logf("REC-5 phone observed retryable EVS 503 with zero bytes at %s", stock.checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the fixture's hosted EVS on the original stores at %s: %v", stock.checkpoint, err)
	}
	if block.RunCount() != runs+1 {
		t.Fatalf("the fixture's hosted EVS did not restart exactly once at %s", stock.checkpoint)
	}
	info, contents, err = read()
	if err != nil || info == nil || info.Path != baseline.Path || info.RefId != baseline.RefId ||
		info.Version != baseline.Version || info.CommitVersion != baseline.CommitVersion || info.PushId != baseline.PushId ||
		info.SignerSidecarId != writer.SidecarId || info.GitOid != baseline.GitOid || !bytes.Equal(contents, original.Bytes()) {
		t.Fatalf("the phone did not recover the same signed %s on a fresh EVS read at %s: %v", kind, stock.checkpoint, err)
	}
	stock.cuts++
	t.Logf("REC-5 phone recovered the exact signed %s after EVS restart at %s", kind, stock.checkpoint)
}

// Creates and checks the exact two Git blobs named by the hosted ChangeBody.
func userRec5GitChange(t testing.TB, ctx context.Context, path string, before string, after string) (string, []string) {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		command := exec.CommandContext(ctx, gitPath, args...)
		command.Dir = repo
		command.Env = []string{
			"HOME=" + repo, "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Ben Fixture", "GIT_AUTHOR_EMAIL=ben@example.invalid",
			"GIT_COMMITTER_NAME=Ben Fixture", "GIT_COMMITTER_EMAIL=ben@example.invalid",
		}
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("fixture Git %s: %v: %s", args[0], err, output)
		}
		return string(output)
	}
	git("init", "--quiet", "--template=", "--object-format=sha1")
	target := filepath.Join(repo, path)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	commit := func(content string, message string) string {
		t.Helper()
		if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "--", path)
		git("commit", "--quiet", "-m", message)
		return strings.TrimSpace(git("rev-parse", "HEAD"))
	}
	baseCommit := commit(before, "Start with the old limit")
	reviewedCommit := commit(after, "Fix the limit")
	if strings.TrimSpace(git("rev-parse", reviewedCommit+"^")) != baseCommit ||
		git("show", baseCommit+":"+path) != before || git("show", reviewedCommit+":"+path) != after {
		t.Fatal("Git did not store the exact base and reviewed file contents")
	}
	return baseCommit, []string{reviewedCommit}
}

// Appends a signed review to the member's vault and verifies the author
// opening against the identity key pinned separately by the auditor.
func openUserRec5Review(t testing.TB, ctx context.Context, record *sidecar.SidecarRecord, vaultId sidecar.Id, runId sidecar.Id, writer *sidecar.SidecarIdentity, commit string) *sidecar.RecordDisclosed {
	t.Helper()
	const reviewed = 1
	review := &protocol.AttestationBody{Statement: reviewed, Commits: []string{commit}, Note: "Reviewed the fixture limit fix"}
	refs, err := record.Writer().Append(&sidecar.RecordDraft{
		Kind: sidecar.RecordKindAttestation, Source: sidecar.RecordSourceApprover, RunId: &runId, Body: review,
	})
	if err != nil || len(refs) != 1 || refs[0].LogId != vaultId {
		t.Fatalf("file the signed review to the member vault: %v", err)
	}
	if err := record.Land(ctx, refs); err != nil {
		t.Fatalf("land the signed review: %v", err)
	}
	proof, err := record.Disclosure().Open(ctx, &sidecar.RecordOpenArgs{
		EntryIds: []sidecar.Id{refs[0].EntryId}, Recipient: "audit.example",
		Purpose: "Verify the reviewed Git commit", Confirmed: true,
	})
	if err != nil || proof == nil || proof.ReceiptsOnly {
		t.Fatalf("open the hosted review: %v", err)
	}
	packet, err := sidecar.ParseRecordDisclosurePacket(proof.Packet)
	if err != nil || len(packet.GetEntries()) != 1 {
		t.Fatalf("parse the review opening: %v", err)
	}
	entry := packet.Entries[0].GetOpening()
	opened, err := sidecar.VerifyRecordOpening(entry)
	if err != nil {
		t.Fatal(err)
	}
	signed := &bridge.Signed{}
	if err := proto.Unmarshal(entry.GetHeader(), signed); err != nil {
		t.Fatal(err)
	}
	if err := bridge.VerifySigned(signed, sidecar.RecordEntryPurpose, bridge.SignedType_SIGNED_RECORD_HEADER,
		bridge.SignedKeyAlgEd25519, writer.IdentityPublicKey); err != nil {
		t.Fatalf("the auditor could not verify the pinned reviewer's signature: %v", err)
	}
	header := opened.Header.Header
	body := &protocol.AttestationBody{}
	if err := proto.Unmarshal(opened.Body, body); err != nil || !proto.Equal(body, review) ||
		header.GetKind() != uint32(sidecar.RecordKindAttestation) ||
		!bytes.Equal(header.GetEntryId(), refs[0].EntryId.Bytes()) ||
		!bytes.Equal(header.GetLogId(), vaultId.Bytes()) ||
		!bytes.Equal(header.GetRunId(), runId.Bytes()) ||
		!bytes.Equal(header.GetWriterSidecarId(), writer.SidecarId.Bytes()) {
		t.Fatalf("the signed vault opening did not bind the reviewed commit, run and writer: %v", err)
	}
	return proof
}

// Pins both the team log key and the complete intended selection independently.
type userRec5Auditor struct {
	binary    string
	directory string
	logKey    string
	logId     sidecar.Id
	writerId  sidecar.Id
	entryIds  []sidecar.Id
}

// Runs the stock CLI with a packet and a pinned key, without a daemon socket or account.
func (self *userRec5Auditor) verify(t testing.TB, ctx context.Context, name string, packet []byte) (*sidecar.RecordVerifyReport, int) {
	t.Helper()
	path := filepath.Join(self.directory, name+".proof")
	if err := os.WriteFile(path, packet, 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, self.binary, "record", "verify", path, "--log-key="+self.logKey, "--format=json")
	command.Dir = self.directory
	command.Env = []string{
		"HOME=" + self.directory, "XDG_CONFIG_HOME=" + self.directory,
		"XDG_RUNTIME_DIR=" + self.directory, "PATH=/usr/bin:/bin",
	}
	output, err := command.Output()
	exit := 0
	if err != nil {
		var status *exec.ExitError
		if !errors.As(err, &status) || ctx.Err() != nil {
			t.Fatalf("invoke the offline auditor: %v", err)
		}
		exit = status.ExitCode()
	}
	report := &sidecar.RecordVerifyReport{}
	if err := json.Unmarshal(output, report); err != nil {
		t.Fatalf("decode auditor response for %s (exit %d): %v", name, exit, err)
	}
	return report, exit
}

// The verifier authenticates supplied rows. An auditor must pin the expected
// selection out of band to detect deletion or reordering of intact rows.
func (self *userRec5Auditor) selects(report *sidecar.RecordVerifyReport) bool {
	if !report.Ok || report.LogId != self.logId || len(report.Entries) != len(self.entryIds) {
		return false
	}
	for index, entry := range report.Entries {
		if entry.EntryId != self.entryIds[index] || entry.WriterSidecarId != self.writerId ||
			(index > 0 && report.Entries[index-1].LeafIndex >= entry.LeafIndex) {
			return false
		}
	}
	return true
}

// Requires the successful proof or the expected cryptographic refusal.
func (self *userRec5Auditor) require(t testing.TB, ctx context.Context, name string, packet []byte, contextOpened bool, exit int) {
	t.Helper()
	report, gotExit := self.verify(t, ctx, name, packet)
	if gotExit != exit {
		t.Fatalf("%s verifier exit %d, want %d", name, gotExit, exit)
	}
	if exit == 0 {
		if !self.selects(report) || report.Entries[0].Opened != contextOpened || !report.Entries[1].Opened {
			t.Fatalf("%s did not verify the selected entries and expected openings", name)
		}
	} else if report.Ok || len(report.Entries) != len(self.entryIds) || report.Entries[0].Body ||
		!report.Entries[0].Header || !report.Entries[0].Inclusion {
		t.Fatalf("%s did not specifically refuse the altered body commitment", name)
	}
}

// Links the signed team change to Git and tests tampered, omitted and
// reordered proof material on the same account-free verifier.
func checkUserRec5Proofs(t testing.TB, ctx context.Context, auditor *userRec5Auditor, redacted *sidecar.RecordDisclosed, withContent *sidecar.RecordDisclosed, change *protocol.ChangeBody) *protocol.ChangeBody {
	t.Helper()
	auditor.require(t, ctx, "without-private-opening", redacted.Packet, true, 0)
	auditor.require(t, ctx, "with-private-opening", withContent.Packet, true, 0)
	packet, err := sidecar.ParseRecordDisclosurePacket(redacted.Packet)
	if err != nil {
		t.Fatal(err)
	}
	observed := &protocol.ChangeBody{}
	if err := proto.Unmarshal(packet.Entries[1].GetOpening().GetBody(), observed); err != nil ||
		observed.GetBaseCommit() != change.GetBaseCommit() || !slices.Equal(observed.GetCommits(), change.GetCommits()) ||
		len(observed.GetPaths()) != 1 || observed.GetPaths()[0].GetPath() != "" ||
		!bytes.Equal(observed.GetPaths()[0].GetBeforeSha256(), change.GetPaths()[0].GetBeforeSha256()) ||
		!bytes.Equal(observed.GetPaths()[0].GetAfterSha256(), change.GetPaths()[0].GetAfterSha256()) {
		t.Fatalf("the proved change did not bind the reviewed Git commits and private path digests: %v", err)
	}
	marshal := func(packet *protocol.DisclosurePacket) []byte {
		t.Helper()
		wire, err := proto.Marshal(packet)
		if err != nil {
			t.Fatal(err)
		}
		return wire
	}
	tampered := proto.CloneOf(packet)
	tampered.Entries[0].Opening.Body[0] ^= 1
	auditor.require(t, ctx, "changed", marshal(tampered), true, 1)
	omitted := proto.CloneOf(packet)
	omitted.Entries = omitted.Entries[1:]
	reordered := proto.CloneOf(packet)
	slices.Reverse(reordered.Entries)
	for _, fixture := range []struct {
		name   string
		packet *protocol.DisclosurePacket
	}{{"missing", omitted}, {"reordered", reordered}} {
		report, _ := auditor.verify(t, ctx, fixture.name, marshal(fixture.packet))
		if auditor.selects(report) {
			t.Fatalf("the auditor accepted the %s packet's selection", fixture.name)
		}
	}
	return observed
}
