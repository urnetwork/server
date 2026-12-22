//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// REC-6's hosted recording journey uses the shipped Claude and Codex adapters.
// The four absent adapters have separate native scripted reference runs.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

const (
	userRecordHarnessesConfigPath = "AGENTS.md"
	userRecordHarnessProcessEnv   = "UR_REC6_HARNESS_PROCESS_FIXTURE"
	userRecordNativeCallCount     = 2
	userRec6OrdinaryTimeout       = 5 * time.Minute
	userRec6EvsReadTimeout        = 20 * time.Second
)

// Dana repairs the installed integrations and the phone reconstructs the native reference calls.
func TestE2eUserRec6(t *testing.T) {
	stock := readUserRec6Schedule(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	testUserRecordHarnessJourney(t, true, stock)
}

// Dana installs both shipped vendor adapters at each scope and verifies their signed approvals.
func TestE2eUserRec6HostedHarnesses(t *testing.T) {
	testUserRecordHarnessJourney(t, false, nil)
}

// Runs the ordinary recorded sessions and optionally checks installation recovery and exact native replay.
func testUserRecordHarnessJourney(t *testing.T, verifyRecovery bool, stock *userRec6StockRun) {
	t.Helper()
	requireUserSdkFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		executable = buildUserGatewayUr(t)
	}
	if !filepath.IsAbs(executable) {
		t.Fatal("the fixture CLI must have an absolute path")
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil || filepath.Base(executable) != "ur" {
		t.Fatalf("locate the actual ur used by the installer: %v", err)
	}
	testDeadline, _ := t.Deadline()
	e2eTestEnv().Run(t, func(t testing.TB) {
		engine, err := computetest.NewScriptedModel(nil)
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, engine.Manifest())
		world, space := newUserSdkWorld(t)
		cleanupReserve := world.Settings().StopTimeout
		timing := newUserRec6Timing(world.caseDeadline, testDeadline, cleanupReserve)
		defer func() {
			start := time.Now()
			world.Close()
			closedAt := time.Now()
			if closedAt.After(timing.caseDeadline) {
				t.Error("the REC-6 world finished cleanup after the case deadline")
			}
			t.Logf("REC-6 private world cleanup completed in %d ms", closedAt.Sub(start).Milliseconds())
		}()
		defer space.Close()
		lifetime, cancelLifetime := context.WithDeadline(t.Context(), timing.caseDeadline)
		defer cancelLifetime()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				stock.storeFaults.Add(1)
			})
		}
		ctx, finishOrdinary := timing.beginOrdinary(lifetime)
		defer func() { finishOrdinary() }()
		pauseOrdinary := func() (context.Context, func()) {
			if err := ctx.Err(); err != nil {
				t.Fatalf("the recorded run exhausted its ordinary budget before the scheduled outage: %v", err)
			}
			finishOrdinary()
			outage, cancel := context.WithDeadline(lifetime, timing.workUntil)
			return outage, func() {
				cancel()
				ctx, finishOrdinary = timing.beginOrdinary(lifetime)
			}
		}
		network := userStoreNetwork(ctx, t, world, 1)
		laptop := network.Owner()
		if _, err := world.SaveAclPolicy(ctx, network, laptop, `{"evidenceDefault":["device"],"grants":[]}`); err != nil {
			t.Fatalf("set Dana's device approval policy: %v", err)
		}
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		boundRepo := userStoreCreateRepo(ctx, t, network, phone.app.GetEvs(), "recording-notes")
		repoId, err := sidecar.ParseId(boundRepo.String())
		if err != nil {
			t.Fatal(err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, repoId, vaultId)
		if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("verify Dana's shared repo and vault on the phone: %v", err)
		}
		core := laptop.Sidecar()
		laptopId := core.Identity().SidecarId
		evs, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		writer, err := core.Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.BindMemberReplica(laptop.Follower().Client(), evs); err != nil {
			t.Fatal(err)
		}
		if err := writer.PrepareDirectWrites(ctx); err != nil {
			t.Fatal(err)
		}
		phoneRecord, err := phone.app.Core().Record()
		if err != nil {
			t.Fatal(err)
		}
		checkRecordedTool := func(checkpoint string, entry *sidecar.RecordReadEntry) {
			if stock != nil && stock.checkpoint == checkpoint {
				stock.checkTool(ctx, t, world, phone.app.Core().EvsClient(), vaultId, laptopId, entry, pauseOrdinary)
			}
		}
		gate, err := world.InstallApprovalGate(ctx, laptop)
		if err != nil {
			t.Fatal(err)
		}
		const referencePath = "rehearsal.txt"
		const referenceText = "Rehearsal starts at noon.\n"
		if _, err := evs.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: referencePath, Content: strings.NewReader(referenceText), Size: int64(len(referenceText))}); err != nil {
			t.Fatalf("seed the approved reference file: %v", err)
		}
		contents := "# Rehearsal notes\n"
		if _, err := evs.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: userRecordHarnessesConfigPath, Content: strings.NewReader(contents), Size: int64(len(contents))}); err != nil {
			t.Fatalf("seed Dana's approved instruction file: %v", err)
		}

		var installed []*userRecordHarnessInstall
		for _, adapter := range []string{"claude", "codex"} {
			for _, project := range []bool{false, true} {
				fixture := installUserRecordHarness(ctx, lifetime, t, executable, git, laptop, adapter, project)
				installed = append(installed, fixture)
				const prompt = "Update the shared rehearsal instructions."
				run := fixture.open(ctx, t, "clean", prompt, verifyRecovery)
				defer run.end()
				written := fixture.approve(ctx, t, phone.app, phoneRecord, writer, gate, boundRepo, repoId, run, contents, laptopId)
				contents = fixture.contents()
				run.end()
				observedTool := checkUserRecordHarnessEntries(ctx, t, writer, phoneRecord, vaultId, laptopId, run.file.RunId,
					adapter, "ur/evs_write", prompt, false, &written)
				t.Logf("%s: verified scoped install, SDK approval and signed hosted record", fixture.label)
				checkRecordedTool(fixture.label+"-approved", observedTool)
			}
		}

		// The native reference uses ordinary tools after the missing vendor
		// adapter is explicitly refused. Each scripted run has its own identity.
		for _, binary := range []string{"grok", "agy", "gemini", "copilot"} {
			verifyUserRecordHarnessMissing(ctx, t, executable, binary)
			verifyUserRecordHarnessNative(ctx, t, core, engine, writer, phoneRecord, vaultId, repoId, binary, referencePath, referenceText, verifyRecovery)
		}
		for _, fixture := range installed {
			const prompt = "Check the installed rehearsal skill."
			original, err := os.ReadFile(fixture.skillPath)
			if err != nil {
				t.Fatal(err)
			}
			changed := append(slices.Clone(original), []byte("\nAn isolated fixture changed this skill.\n")...)
			if err := os.WriteFile(fixture.skillPath, changed, 0o600); err != nil {
				t.Fatal(err)
			}
			drift := fixture.open(ctx, t, "drift", prompt, verifyRecovery)
			defer drift.end()
			if !drift.file.Tainted || !slices.Contains(drift.file.TaintReasons, sidecar.RunTaintConfigChanged) {
				t.Fatalf("%s: the changed installed skill did not taint the next run: %v", fixture.label, drift.file.TaintReasons)
			}
			if verifyRecovery && slices.Contains(drift.file.TaintReasons, sidecar.RunTaintInherited) {
				t.Fatalf("%s: the drift fixture inherited taint from a different session: %v", fixture.label, drift.file.TaintReasons)
			}
			if !verifyRecovery {
				if err := os.WriteFile(fixture.skillPath, original, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			drift.end()
			checkUserRecordHarnessEntries(ctx, t, writer, phoneRecord, vaultId, laptopId, drift.file.RunId, fixture.adapter, "", prompt, true, nil)
			if verifyRecovery {
				fixture.repairSkill(ctx, t, original)
				const recoveredPrompt = "Update the rehearsal instructions after repairing this harness installation."
				recovered := fixture.open(ctx, t, "repaired", recoveredPrompt, true)
				defer recovered.end()
				if recovered.file.RunId == drift.file.RunId || recovered.file.ProcessId == drift.file.ProcessId &&
					recovered.file.ProcessStartMillis == drift.file.ProcessStartMillis {
					t.Fatalf("%s: the repaired session reused the run or harness process with recorded drift", fixture.label)
				}
				written := fixture.approve(ctx, t, phone.app, phoneRecord, writer, gate, boundRepo, repoId, recovered, contents, laptopId)
				contents = fixture.contents()
				recovered.end()
				observedTool := checkUserRecordHarnessEntries(ctx, t, writer, phoneRecord, vaultId, laptopId, recovered.file.RunId,
					fixture.adapter, "ur/evs_write", recoveredPrompt, false, &written)
				old, err := fixture.harness.runs.Get(drift.file.RunId)
				if err != nil {
					t.Fatalf("%s: read the original drifted run after repair: %v", fixture.label, err)
				}
				if !old.Tainted || !slices.Contains(old.TaintReasons, sidecar.RunTaintConfigChanged) ||
					old.ProcessId != drift.file.ProcessId || old.ProcessStartMillis != drift.file.ProcessStartMillis {
					t.Fatalf("%s: repairing the installation lost the original run's config taint: %v", fixture.label, old.TaintReasons)
				}
				t.Logf("%s: the installer restored the sealed config and a distinct clean process completed a signed phone-approved edit", fixture.label)
				checkRecordedTool(fixture.label+"-repaired", observedTool)
			}
			fixture.checkUninstall(ctx, t)
		}
		finishedAt := time.Now()
		deadline, _ := ctx.Deadline()
		if err := ctx.Err(); err != nil || !finishedAt.Before(deadline) {
			t.Fatalf("REC-6 ran past its ordinary work budget or cleanup cutoff: %v", err)
		}
		t.Logf("REC-6 finished ordinary work with %d ms left before the case deadline and reserved %d ms for cleanup",
			timing.caseDeadline.Sub(finishedAt).Milliseconds(), cleanupReserve.Milliseconds())
		if stock != nil {
			stock.completed = true
		}
	})
}

// Bounds ordinary work separately from the fixture's scheduled EVS interruption.
type userRec6Timing struct {
	caseDeadline      time.Time
	workUntil         time.Time
	ordinaryRemaining time.Duration
}

// Uses the earlier existing deadline and reserves a world stop window for cleanup.
func newUserRec6Timing(worldDeadline, testDeadline time.Time, cleanupReserve time.Duration) userRec6Timing {
	caseDeadline := worldDeadline
	if !testDeadline.IsZero() && testDeadline.Before(caseDeadline) {
		caseDeadline = testDeadline
	}
	return userRec6Timing{
		caseDeadline:      caseDeadline,
		workUntil:         caseDeadline.Add(-cleanupReserve),
		ordinaryRemaining: userRec6OrdinaryTimeout,
	}
}

// A new ordinary phase receives only the time the earlier phases left.
func (self *userRec6Timing) ordinaryDeadline(now time.Time) time.Time {
	deadline := now.Add(self.ordinaryRemaining)
	if self.workUntil.Before(deadline) {
		return self.workUntil
	}
	return deadline
}

// Charges the elapsed ordinary phase before entering the outage or cleanup.
func (self *userRec6Timing) finishOrdinary(startedAt, finishedAt time.Time) {
	elapsed := max(0, finishedAt.Sub(startedAt))
	self.ordinaryRemaining = max(0, self.ordinaryRemaining-elapsed)
}

// Gives commands an ordinary phase context while daemons hold their case context.
func (self *userRec6Timing) beginOrdinary(lifetime context.Context) (context.Context, func()) {
	startedAt := time.Now()
	ctx, cancel := context.WithDeadline(lifetime, self.ordinaryDeadline(startedAt))
	return ctx, sync.OnceFunc(func() {
		cancel()
		self.finishOrdinary(startedAt, time.Now())
	})
}

// Reserves an operation's whole wait when the world helper has no caller context.
func userRec6WaitFits(now, deadline time.Time, bound time.Duration) bool {
	return !now.Add(bound).After(deadline)
}

// Replays the slow phase's scheduling arithmetic with fixed times and no services.
func TestUserRec6TimingReservesCleanupAcrossEvsStop(t *testing.T) {
	start := time.Unix(100, 0)
	// World starts after the Go test clock, and ordinary work starts after world creation.
	testDeadline := start.Add(10 * time.Minute)
	worldDeadline := testDeadline.Add(time.Second)
	ordinaryStart := start.Add(4 * time.Second)
	hosts := defaultE2eHostsSettings()
	cleanupReserve := DefaultWorldSettings().StopTimeout
	timing := newUserRec6Timing(worldDeadline, testDeadline, cleanupReserve)
	if !timing.caseDeadline.Equal(testDeadline) || timing.caseDeadline.Sub(timing.workUntil) != cleanupReserve {
		t.Fatal("REC-6 did not preserve the earlier stock deadline and the configured cleanup reserve")
	}
	// In V3 seed 208, the old deadline fell after the outage but before the second repair finished.
	oldDeadline := ordinaryStart.Add(userRec6OrdinaryTimeout)
	cut := start.Add(226 * time.Second)
	resumed := start.Add(291 * time.Second)
	timing.finishOrdinary(ordinaryStart, cut)
	if !timing.ordinaryDeadline(resumed).Equal(oldDeadline.Add(resumed.Sub(cut))) {
		t.Fatal("the EVS outage consumed the remaining ordinary work or reset that budget")
	}
	if !userRec6WaitFits(cut, timing.workUntil, cleanupReserve) ||
		!userRec6WaitFits(cut.Add(cleanupReserve), timing.workUntil, hosts.StatusTimeout) ||
		userRec6WaitFits(timing.workUntil.Add(-hosts.StatusTimeout).Add(time.Nanosecond), timing.workUntil, hosts.StatusTimeout) {
		t.Fatal("an EVS stop or readiness wait crossed the cleanup cutoff")
	}
	nearCleanup := timing.workUntil.Add(-time.Second)
	if !timing.ordinaryDeadline(nearCleanup).Equal(timing.workUntil) {
		t.Fatal("resumed ordinary work could use the cleanup reserve")
	}
	earlierWorld := newUserRec6Timing(testDeadline, worldDeadline, cleanupReserve)
	if !earlierWorld.caseDeadline.Equal(testDeadline) {
		t.Fatal("REC-6 ignored an earlier World deadline")
	}
}

// Tracks the scheduled read through one extra EVS outage in each full phase.
type userRec6StockRun struct {
	seed        string
	checkpoint  string
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

// Uses the stock recorded leg and keeps direct fixture execution available.
func readUserRec6Schedule(t testing.TB) *userRec6StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "recorded" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("REC-6 requires the recorded stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	stock := &userRec6StockRun{seed: seedText}
	if chaos == "1" {
		checkpoints := [...]string{"codex-project-approved", "codex-project-repaired", "claude-user-approved"}
		stock.checkpoint = checkpoints[seed%uint64(len(checkpoints))]
	}
	return stock
}

// Reports only a completed ordinary journey with its verified outage count.
func (self *userRec6StockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	chaos := self.checkpoint != ""
	wantCuts := 0
	if chaos {
		wantCuts = 1
	}
	if storeFaults := self.storeFaults.Load(); !self.completed || self.cuts != wantCuts || storeFaults != 0 {
		t.Fatalf("REC-6 completed=%t, verified %d EVS outages (want %d), and observed %d store fault plans",
			self.completed, self.cuts, wantCuts, storeFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"REC-6","leg":"stack","variant":"recorded","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, chaos, self.cuts)
}

// Reads the phone's verified written result from the same signed EVS version around a fixture outage.
func (self *userRec6StockRun) checkTool(ctx context.Context, t testing.TB, world *World, client *sidecar.EvsClient,
	vaultId, writerId sidecar.Id, entry *sidecar.RecordReadEntry, pauseOrdinary func() (context.Context, func())) {
	t.Helper()
	if client == nil || entry == nil || len(entry.Copies) != 1 {
		t.Fatal("the enrolled phone did not verify a signed tool output matching the approved push and version")
	}
	source := entry.Copies[0]
	if source == nil || source.Path == "" || source.Version == 0 || source.StreamSidecarId != writerId {
		t.Fatal("the phone has no verified EVS stream, path and commit for the selected tool record")
	}
	var signed bridge.Signed
	if err := proto.Unmarshal(entry.SignedBytes, &signed); err != nil || len(signed.GetSignature()) == 0 {
		t.Fatalf("open the tool record's verified signed header: %v", err)
	}
	repo := client.Repo(vaultId)
	args := &sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(writerId), Path: source.Path, Fresh: true}
	var originalBytes bytes.Buffer
	baseline, err := repo.ReadHead(ctx, args, &originalBytes)
	if err != nil || baseline == nil || baseline.Path != source.Path || baseline.Version == 0 ||
		baseline.CommitVersion != source.Version || baseline.RefId == (sidecar.Id{}) ||
		baseline.PushId == (sidecar.Id{}) || baseline.SignerSidecarId != writerId {
		t.Fatalf("read the original signed EVS file for the tool record: %v", err)
	}
	var original protocol.RecordEntry
	if err := proto.Unmarshal(originalBytes.Bytes(), &original); err != nil || !proto.Equal(original.GetHeader(), &signed) ||
		sidecar.RecordLeafHash(original.GetHeader().GetBody()) != entry.Leaf {
		t.Fatalf("the EVS file did not match the verified tool record's signature and leaf: %v", err)
	}
	outage, resume := pauseOrdinary()
	defer resume()
	cleanupCutoff, _ := outage.Deadline()
	checkWait := func(operation string, bound time.Duration) {
		t.Helper()
		if err := outage.Err(); err != nil || !userRec6WaitFits(time.Now(), cleanupCutoff, bound) {
			t.Fatalf("the fixture cannot wait for EVS to %s before its cleanup cutoff: %v", operation, err)
		}
	}
	args.Version = baseline.Version
	readVersion := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(outage, userRec6EvsReadTimeout)
		defer cancel()
		var contents bytes.Buffer
		info, err := repo.ReadVersion(window, args, &contents)
		return info, contents.Bytes(), err
	}
	evs := world.Block(WorldBlockEvs)
	runs := evs.RunCount()
	checkWait("stop", world.Settings().StopTimeout)
	drainStarted := time.Now()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the fixture's hosted EVS before the phone reads the tool record: %v", err)
	}
	t.Logf("REC-6 scheduled EVS drain completed in %d ms", time.Since(drainStarted).Milliseconds())
	info, contents, err := readVersion()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(contents) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the fresh tool record read did not return a retryable EVS 503 with zero bytes: %v", err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != runs {
		t.Fatal("EVS did not stay stopped through the enrolled phone's read")
	}
	checkWait("be ready again", world.HostsSettings().StatusTimeout)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the fixture's hosted EVS on its original stores: %v", err)
	}
	if evs.RunCount() != runs+1 {
		t.Fatal("the fixture's hosted EVS did not restart exactly once")
	}
	info, contents, err = readVersion()
	if err != nil || info == nil || info.Path != baseline.Path || info.RefId != baseline.RefId ||
		info.Version != baseline.Version || info.CommitVersion != baseline.CommitVersion || info.PushId != baseline.PushId ||
		info.SignerSidecarId != writerId || info.GitOid != baseline.GitOid || !bytes.Equal(contents, originalBytes.Bytes()) {
		t.Fatalf("the fresh read after EVS recovered did not verify the original signed tool record: %v", err)
	}
	self.cuts++
	t.Logf("REC-6 observed EVS 503 with zero bytes at %s and the phone recovered the original signed tool record after restart", self.checkpoint)
}

// A real installation in a separate home and project, with its hook and relay argv.
type userRecordHarnessInstall struct {
	harness      *userRecordHarness
	adapter      string
	label        string
	skillPath    string
	installArgs  []string
	configSha256 string
}

// The test's view of the installed command hook and the Claude ask rules.
type userRecordHarnessHookConfig struct {
	Hooks map[string][]struct {
		Matcher string `json:"matcher"`
		Hooks   []struct {
			Command string `json:"command"`
			Timeout int    `json:"timeout"`
		} `json:"hooks"`
	} `json:"hooks"`
	Permissions struct {
		Ask []string `json:"ask"`
	} `json:"permissions"`
}

// Installs through the actual CLI and checks the planner's precise file footprint.
func installUserRecordHarness(ctx, lifetime context.Context, t testing.TB, executable, git string, laptop *sidecart3.T3Device,
	adapter string, project bool) *userRecordHarnessInstall {
	t.Helper()
	scope := "user"
	if project {
		scope = "project"
	}
	label := adapter + "-" + scope
	directory := newUserRestoreWorktree(ctx, t, git, map[string]string{"personal.txt": "Dana's separate project notes.\n"})
	harness := newUserRecordHarness(lifetime, t, executable, directory, git, laptop)
	root := harness.cli.home
	installArgs := &mcp.HarnessInstallArgs{
		Harness: adapter, Agent: label, Instance: harness.cli.instance, Home: harness.cli.home, UrPath: executable,
		StateDirectory: filepath.Join(filepath.Dir(harness.cli.home), "state", "ur", harness.cli.instance),
		Ingest:         sidecar.DefaultSidecarSettings().Ingest,
	}
	installArgs.SetSkills(sidecar.DefaultSidecarSettings())
	args := []string{"install", adapter, "--agent=" + label}
	if project {
		root = directory
		installArgs.ProjectDirectory = directory
		args = append(args, "--project")
	}
	hookPath, relayPath, skillDirectory := userRecordHarnessPaths(adapter, root, project)
	if err := os.MkdirAll(skillDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	const personal = "dana-personal-model"
	if adapter == "claude" {
		userRestoreWriteFile(t, filepath.Dir(hookPath), filepath.Base(hookPath), `{"model":"`+personal+`"}`+"\n")
		userRestoreWriteFile(t, filepath.Dir(relayPath), filepath.Base(relayPath), `{"mcpServers":{"personal":{"type":"stdio","command":"/usr/bin/false"}}}`+"\n")
	} else {
		userRestoreWriteFile(t, filepath.Dir(relayPath), filepath.Base(relayPath), "model = \""+personal+"\"\n\n[mcp_servers.personal]\ncommand = \"/usr/bin/false\"\n")
	}
	before := snapshotUserRecordHarnessFiles(t, harness)
	plan, err := mcp.PlanHarnessInstall(installArgs)
	if err != nil {
		t.Fatalf("plan %s install: %v", label, err)
	}
	if !maps.Equal(before, snapshotUserRecordHarnessFiles(t, harness)) {
		t.Fatalf("%s changed a file before the install was confirmed", label)
	}
	want := maps.Clone(before)
	for _, file := range plan.Files {
		want[file.Path] = userRecordHarnessFile{mode: file.Mode, bytes: string(file.After)}
	}
	// The project cwd selects the shipped --project plan.
	cli := *harness.cli
	cli.home = directory
	cli.confirm(t, ctx, "write these changes", args...)
	if !maps.Equal(want, snapshotUserRecordHarnessFiles(t, harness)) {
		t.Fatalf("%s did not apply exactly the planned project and home edits", label)
	}
	if !strings.Contains(want[relayPath].bytes, "/usr/bin/false") || adapter == "claude" &&
		!strings.Contains(want[hookPath].bytes, personal) || adapter == "codex" && !strings.Contains(want[relayPath].bytes, personal) {
		t.Fatalf("%s discarded Dana's existing settings", label)
	}
	seals, unreadable, err := mcp.ReadHarnessSeals(installArgs.StateDirectory, installArgs.Ingest.HarnessConfigByteCount)
	if err != nil || unreadable != 0 || len(seals) != 1 {
		t.Fatalf("%s did not leave a single readable config seal: %v", label, err)
	}
	cmd := cli.command(ctx, executable, args...)
	output, err := runUserCliWithoutTty(cmd)
	if err != nil || !bytes.Contains(output, []byte("nothing to change")) || !maps.Equal(want, snapshotUserRecordHarnessFiles(t, harness)) {
		t.Fatalf("%s did not preserve its config on reinstallation: %v", label, err)
	}

	var hooks userRecordHarnessHookConfig
	if err := json.Unmarshal([]byte(want[hookPath].bytes), &hooks); err != nil {
		t.Fatalf("decode the installed %s hooks: %v", label, err)
	}
	argv := []string{"mcp", "--harness", adapter, "--agent", label, "--instance", harness.cli.instance}
	harness.config = userRecordInstalledConfig{relay: executable, relayArgs: argv, hookCommands: map[string]string{}}
	checkUserRecordHarnessRelay(t, adapter, label, executable, argv, want[relayPath].bytes, hooks.Permissions.Ask)
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "PermissionRequest", "PreToolUse", "PostToolUse", "SessionEnd"} {
		groups := hooks.Hooks[event]
		if len(groups) != 1 || len(groups[0].Hooks) != 1 || (event == "PermissionRequest" && (groups[0].Matcher != "*" || groups[0].Hooks[0].Timeout <= 0)) {
			t.Fatalf("%s has no complete %s command hook", label, event)
		}
		harness.config.hookCommands[event] = groups[0].Hooks[0].Command
	}
	skillPath := filepath.Join(skillDirectory, "skills", sidecar.SkillName, "SKILL.md")
	wantedSkill, err := sidecar.SkillTextForSet(sidecar.SkillProfileInstalled, sidecar.SkillSet(sidecar.DefaultSidecarSettings()))
	if err != nil || want[skillPath].bytes != wantedSkill {
		t.Fatalf("%s installed a different published skill: %v", label, err)
	}
	if _, err := os.Stat(filepath.Join(skillDirectory, "skills", sidecar.SupportSkillName, "SKILL.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s installed a skill for the disabled support surface: %v", label, err)
	}
	return &userRecordHarnessInstall{harness: harness, adapter: adapter, label: label, skillPath: skillPath,
		installArgs: args, configSha256: seals[0].ConfigSha256}
}

// The shipped file locations under a project or the person's home.
func userRecordHarnessPaths(adapter, root string, project bool) (hooks, relay, skillDirectory string) {
	if adapter == "codex" {
		skillDirectory = filepath.Join(root, ".codex")
		return filepath.Join(skillDirectory, "hooks.json"), filepath.Join(skillDirectory, "config.toml"), skillDirectory
	}
	skillDirectory = filepath.Join(root, ".claude")
	relay = filepath.Join(root, ".claude.json")
	if project {
		relay = filepath.Join(root, ".mcp.json")
	}
	return filepath.Join(skillDirectory, "settings.json"), relay, skillDirectory
}

// Verifies the written argv and every fixed outward ask rule.
func checkUserRecordHarnessRelay(t testing.TB, adapter, label, executable string, argv []string, config string, ask []string) {
	t.Helper()
	if adapter == "claude" {
		var file struct {
			Servers map[string]struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(config), &file); err != nil || file.Servers["ur"].Command != executable || !slices.Equal(file.Servers["ur"].Args, argv) {
			t.Fatalf("%s installed the wrong MCP command: %v", label, err)
		}
		for _, tool := range mcp.McpOutwardToolNames() {
			if !slices.Contains(ask, "mcp__ur__"+tool) {
				t.Fatalf("%s omitted the ask rule for %s", label, tool)
			}
		}
		return
	}
	quoted := make([]string, 0, len(argv))
	for _, arg := range argv {
		quoted = append(quoted, fmt.Sprintf("%q", arg))
	}
	server := fmt.Sprintf("[mcp_servers.ur]\ncommand = %q\nargs = [%s]", executable, strings.Join(quoted, ", "))
	if !strings.Contains(config, server) {
		t.Fatalf("%s installed the wrong MCP command", label)
	}
	for _, tool := range mcp.McpOutwardToolNames() {
		if !strings.Contains(config, "[mcp_servers.ur.tools."+tool+"]\napproval_mode = \"prompt\"") {
			t.Fatalf("%s omitted the prompt rule for %s", label, tool)
		}
	}
}

// File mode and contents in the isolated home or project.
type userRecordHarnessFile struct {
	mode  fs.FileMode
	bytes string
}

// Captures the complete visible install footprint, including unrelated files.
func snapshotUserRecordHarnessFiles(t testing.TB, harness *userRecordHarness) map[string]userRecordHarnessFile {
	t.Helper()
	files := map[string]userRecordHarnessFile{}
	for _, root := range []string{harness.cli.home, harness.project} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			data, err := os.ReadFile(path)
			if err == nil {
				files[path] = userRecordHarnessFile{mode: info.Mode().Perm(), bytes: string(data)}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// Drives the configured hook at the recognized event boundary.
func (self *userRecordHarnessInstall) hook(ctx context.Context, t testing.TB, variant, event string, fields map[string]any) {
	t.Helper()
	userBotHarnessScenario{harness: self.adapter}.hook(ctx, t, self.harness, self.label+"-"+variant, event, fields)
}

// A scripted run with its signed-record identity and optional child relay.
type userRecordHarnessRun struct {
	file    *sidecar.RunFile
	session *mcpclient.ClientSession
	end     func()
}

// Records the vendor's startup and Dana's prompt.
func (self *userRecordHarnessInstall) open(ctx context.Context, t testing.TB, variant, prompt string, separateProcess bool) *userRecordHarnessRun {
	t.Helper()
	sessionId := self.label + "-" + variant
	self.harness.writeTranscript(t, sessionId, "Recorded rehearsal fixture.")
	if separateProcess {
		return self.openProcess(ctx, t, sessionId, prompt)
	}
	self.hook(ctx, t, variant, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
	self.hook(ctx, t, variant, "UserPromptSubmit", map[string]any{"prompt": prompt})
	return &userRecordHarnessRun{file: self.harness.run(ctx, t, sessionId), end: sync.OnceFunc(func() {
		self.hook(ctx, t, variant, "SessionEnd", map[string]any{"reason": "exit"})
	})}
}

// Passes the sealed install's commands and synthetic events to a fresh local child.
type userRecordHarnessProcessArgs struct {
	ParentPid int
	HookArgv  []string
	RelayArgv []string
	Events    []json.RawMessage
}

// Starts and ends each session under its own process, as a fresh vendor launch does.
func (self *userRecordHarnessInstall) openProcess(ctx context.Context, t testing.TB, sessionId, prompt string) *userRecordHarnessRun {
	t.Helper()
	harness := self.harness
	args := userRecordHarnessProcessArgs{
		ParentPid: os.Getpid(),
		HookArgv:  []string{harness.cli.executable, "hook", self.adapter, "--instance", harness.cli.instance},
		RelayArgv: append([]string{harness.config.relay}, harness.config.relayArgs...),
	}
	for _, payload := range []map[string]any{
		{"hook_event_name": "SessionStart", "source": "startup", "model": "recorded-model"},
		{"hook_event_name": "UserPromptSubmit", "prompt": prompt},
		{"hook_event_name": "SessionEnd", "reason": "exit"},
	} {
		event := payload["hook_event_name"].(string)
		if !slices.Equal(strings.Fields(harness.config.hookCommands[event]), args.HookArgv) {
			t.Fatalf("%s does not name its installed %s command", self.label, event)
		}
		payload["session_id"], payload["cwd"] = sessionId, harness.project
		payload["transcript_path"], payload["permission_mode"] = harness.transcriptPath(sessionId), "default"
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		args.Events = append(args.Events, data)
	}
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	fixtureBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := harness.cli.command(ctx, fixtureBinary, "-test.run=^TestUserRecordHarnessProcess$")
	cmd.Dir = harness.project
	cmd.Env = append(slices.Clone(cmd.Env), userRecordHarnessProcessEnv+"="+string(data))
	cmd.Stderr = os.Stderr
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "record-fixture", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpclient.CommandTransport{Command: cmd}, &mcpclient.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("%s: start the installed hooks and relay: %v", sessionId, err)
	}
	end := sync.OnceFunc(func() {
		if err := session.Close(); err != nil || cmd.ProcessState == nil || !cmd.ProcessState.Success() {
			t.Errorf("%s: close the installed session: %v (process: %v)", sessionId, err, cmd.ProcessState)
		}
	})
	ready := false
	defer func() {
		if !ready {
			end()
		}
	}()
	file := harness.run(ctx, t, sessionId)
	process, err := sidecar.SystemProcessTable().Process(cmd.Process.Pid)
	if err != nil || process == nil || process.ParentPid != os.Getpid() || file.ProcessId != process.Identity.Pid ||
		file.ProcessStartMillis != process.Identity.StartMillis {
		t.Fatalf("%s: the run did not bind to its own native harness process: %v", sessionId, err)
	}
	ready = true
	return &userRecordHarnessRun{file: file, session: session, end: end}
}

// Parents the installed hooks and relay, with stdout reserved for MCP.
func TestUserRecordHarnessProcess(t *testing.T) {
	data := os.Getenv(userRecordHarnessProcessEnv)
	if data == "" {
		t.Skip("subprocess of the hosted REC-6 fixture")
	}
	var args userRecordHarnessProcessArgs
	if err := json.Unmarshal([]byte(data), &args); err != nil || args.ParentPid != os.Getppid() || len(args.Events) != 3 ||
		len(args.HookArgv) != 5 || len(args.RelayArgv) != 6 || !filepath.IsAbs(args.HookArgv[0]) ||
		filepath.Base(args.HookArgv[0]) != "ur" || args.HookArgv[1] != "hook" ||
		args.RelayArgv[0] != args.HookArgv[0] || args.RelayArgv[1] != "mcp" {
		fmt.Fprintln(os.Stderr, "invalid arguments for the REC-6 harness process")
		os.Exit(1)
	}
	for i, phase := range []string{"SessionStart", "UserPromptSubmit", "SessionEnd"} {
		if i == 2 {
			relay := exec.CommandContext(t.Context(), args.RelayArgv[0], args.RelayArgv[1:]...)
			relay.Stdin, relay.Stdout = os.Stdin, os.Stdout
			if err := relay.Run(); err != nil {
				fmt.Fprintln(os.Stderr, "installed MCP relay:", err)
				os.Exit(1)
			}
		}
		hook := exec.CommandContext(t.Context(), args.HookArgv[0], args.HookArgv[1:]...)
		hook.Stdin = bytes.NewReader(args.Events[i])
		if output, err := hook.CombinedOutput(); err != nil || len(output) != 0 {
			fmt.Fprintf(os.Stderr, "installed %s hook: %v (%d output bytes)\n", phase, err, len(output))
			os.Exit(1)
		}
	}
	os.Exit(0)
}

// Restores the changed bundled skill via the installer and checks the rest of the visible footprint.
func (self *userRecordHarnessInstall) repairSkill(ctx context.Context, t testing.TB, original []byte) {
	t.Helper()
	files := snapshotUserRecordHarnessFiles(t, self.harness)
	skill, ok := files[self.skillPath]
	if !ok || skill.bytes == string(original) {
		t.Fatalf("%s had no installed skill drift for the CLI to repair", self.label)
	}
	files[self.skillPath] = userRecordHarnessFile{mode: skill.mode, bytes: string(original)}
	cli := *self.harness.cli
	cli.home = self.harness.project
	cli.confirm(t, ctx, "write these changes", self.installArgs...)
	if !maps.Equal(files, snapshotUserRecordHarnessFiles(t, self.harness)) {
		t.Fatalf("%s's reinstall did not restore just its exact bundled skill", self.label)
	}
	settings := sidecar.DefaultSidecarSettings().Ingest
	stateDirectory := filepath.Join(filepath.Dir(self.harness.cli.home), "state", "ur", cli.instance)
	hashes := mcp.NewHarnessConfigHashes(&mcp.HarnessConfigHashesArgs{
		StateDirectory: stateDirectory, Executable: func() (string, error) { return cli.executable, nil }, Ingest: settings,
	})
	if changed, err := hashes.Check(ctx, self.adapter, self.harness.project); err != nil || changed {
		t.Fatalf("%s: the stock config check still sees drift after reinstall: changed=%t: %v", self.label, changed, err)
	}
	if hash, err := hashes.ConfigSha256(self.adapter, self.harness.project); err != nil || fmt.Sprintf("%x", hash) != self.configSha256 {
		t.Fatalf("%s: reinstall did not restore the original seal digest: %v", self.label, err)
	}
	t.Logf("%s: reinstall restored the installed files and the original config seal digest", self.label)
}

// The exact innocuous change Dana approves for this installation.
func (self *userRecordHarnessInstall) contents() string {
	return "# Rehearsal notes\n\nThe " + self.label + " session checked the schedule.\n"
}

// The MCP reply reports a pending one-use approval or the exact committed push.
type userRecordHarnessWriteReply struct {
	Status     string `json:"status"`
	ApprovalId string `json:"approval_id"`
	PushId     string `json:"push_id"`
	Version    uint64 `json:"version"`
}

// One shared repo as listed by the installed MCP client.
type userRecordHarnessRepo struct {
	Id    string `json:"repo_id"`
	Write bool   `json:"write"`
}

// Uses the installed relay and the second device's signed approval for one exact write.
func (self *userRecordHarnessInstall) approve(ctx context.Context, t testing.TB, phone *sdk.Sidecar, phoneRecord, writer *sidecar.SidecarRecord,
	gate *sidecar.ApprovalGate, boundRepo *sdk.Id, repoId sidecar.Id, fixtureRun *userRecordHarnessRun, before string, laptopId sidecar.Id) userRecordHarnessWriteReply {
	t.Helper()
	runId := fixtureRun.file.RunId
	run, err := self.harness.runs.Get(runId)
	if err != nil || run == nil {
		t.Fatalf("%s: read the new run with its sealed installation: %v", self.label, err)
	}
	if run.Tainted {
		t.Fatalf("%v did not start clean with its sealed installation: reasons=%v gaps=%v", run.SessionIds, run.TaintReasons, run.Gaps)
	}
	session := fixtureRun.session
	if session == nil {
		session = openUserRecordGitMcp(ctx, t, self.harness)
		defer session.Close()
	}
	var repos struct {
		Repos []userRecordHarnessRepo `json:"repos"`
	}
	readUserRecordMcp(ctx, t, session, "evs_repos", map[string]any{}, &repos)
	if !slices.ContainsFunc(repos.Repos, func(repo userRecordHarnessRepo) bool { return repo.Id == repoId.String() && repo.Write }) {
		t.Fatalf("%s did not see Dana's granted repo through its installed relay", self.label)
	}
	head := userFindRead(ctx, t, phone.GetEvs(), boundRepo, userRecordHarnessesConfigPath, 0)
	if head.Version <= 0 || string(head.Data) != before {
		t.Fatalf("%s opened a different initial instruction file", self.label)
	}
	content := self.contents()
	args := map[string]any{"repo": repoId.String(), "path": userRecordHarnessesConfigPath, "base_version": head.Version, "content": content}
	var pending userRecordHarnessWriteReply
	readUserRecordMcp(ctx, t, session, "evs_write", args, &pending)
	approvalId, err := sidecar.ParseId(pending.ApprovalId)
	if err != nil || pending.Status != "approval_pending" || pending.PushId != "" {
		t.Fatalf("%s did not hold the instruction edit for a device decision: %v", self.label, err)
	}
	if err := writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ApprovalNotices().Pass(ctx); err != nil {
		t.Fatalf("publish the signed %s approval notice: %v", self.label, err)
	}
	if unchanged := userFindRead(ctx, t, phone.GetEvs(), boundRepo, userRecordHarnessesConfigPath, 0); unchanged.Version != head.Version || string(unchanged.Data) != before {
		t.Fatalf("%s changed the shared instructions before approval", self.label)
	}
	approvals := phone.GetApprovals()
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
	if shown.Kind != sdk.SidecarApprovalKindRequest || shown.Action != "agent_config_write" || shown.Channel != "device" ||
		shown.Uses != 1 || !strings.Contains(shown.Text, userRecordHarnessesConfigPath) {
		t.Fatalf("%s's phone did not present the one-use instruction edit", self.label)
	}
	rows, err := phoneRecord.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(rows, func(row *sidecar.RecordPendingApproval) bool {
		return row != nil && row.Request != nil && row.Request.ApprovalId() == approvalId
	})
	if index < 0 || rows[index].Refused != nil || rows[index].WriterSidecarId != laptopId {
		t.Fatalf("%s's independent phone did not verify the requester's signed instruction edit", self.label)
	}
	request := rows[index].Request
	action := request.Action.Action
	digest := sha256.Sum256([]byte(content))
	if action.GetKind() != uint32(sidecar.SidecarActionAgentConfigWrite) || !bytes.Equal(action.GetRepoId(), repoId.Bytes()) ||
		action.GetPath() != userRecordHarnessesConfigPath || action.GetBaseVersion() != uint64(head.Version) ||
		!bytes.Equal(action.GetContentSha256(), digest[:]) || !bytes.Equal(request.Request.GetRunId(), runId.Bytes()) {
		t.Fatalf("%s's signed approval request did not bind the exact repo, draft, base and run", self.label)
	}
	approveUserRecordAction(ctx, t, approvals, phoneRecord, writer, gate, approvalId, sdk.SidecarDecisionApprove, phone.Core().Identity().SidecarId, request)
	t.Logf("%s: verified the pending edit and Dana's exact signed phone decision", self.label)
	var applied userRecordHarnessWriteReply
	readUserRecordMcp(ctx, t, session, "evs_write", args, &applied)
	if applied.Status != "written" || applied.PushId == "" || applied.Version != uint64(head.Version)+1 {
		t.Fatalf("%s did not apply exactly the approved edit: %+v", self.label, applied)
	}
	var repeated userRecordHarnessWriteReply
	readUserRecordMcp(ctx, t, session, "evs_write", args, &repeated)
	if repeated != applied {
		t.Fatalf("%s did not return the same push and version when retrying the signed action", self.label)
	}
	updated := userStoreAwaitPathVersion(ctx, t, phone.GetEvs(), boundRepo, userRecordHarnessesConfigPath, int64(applied.Version))
	if updated.Version != int64(applied.Version) || updated.SignerSidecarId == nil || updated.SignerSidecarId.String() != laptopId.String() || string(updated.Data) != content {
		t.Fatalf("%s's phone did not read the exact signed effect", self.label)
	}
	status, err := gate.Inbox().Status(approvalId)
	if err != nil || status == nil || status.UsedCount != 1 {
		t.Fatalf("%s's approval did not spend exactly one use: %v", self.label, err)
	}
	return applied
}

// Makes the unsupported vendor install observable without creating imitation config files.
func verifyUserRecordHarnessMissing(ctx context.Context, t testing.TB, executable, binary string) {
	t.Helper()
	if slices.Contains(mcp.HarnessNames(), binary) {
		t.Logf("%s now has an installer. This case still uses its independent native reference", binary)
		return
	}
	home, project := t.TempDir(), t.TempDir()
	userRestoreWriteFile(t, home, "personal.txt", "Dana's untouched home file.\n")
	userRestoreWriteFile(t, project, "project.txt", "Dana's untouched project file.\n")
	cli := &userGatewayCli{executable: executable, home: project, instance: "rec6-unsupported", env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + t.TempDir(), "XDG_STATE_HOME=" + t.TempDir(), "UR_INSTANCE=rec6-unsupported", "TERM=dumb",
	}}
	fixture := &userRecordHarness{cli: &userGatewayCli{home: home}, project: project}
	before := snapshotUserRecordHarnessFiles(t, fixture)
	for _, suffix := range [][]string{nil, {"--project"}} {
		cmd := cli.command(ctx, executable, append([]string{"install-harness", binary}, suffix...)...)
		output, err := runUserCliWithoutTty(cmd)
		if err == nil || !bytes.Contains(output, []byte(mcp.ErrHarnessUnknown.Error())) || !maps.Equal(before, snapshotUserRecordHarnessFiles(t, fixture)) {
			t.Fatalf("%s did not refuse the missing adapter without touching either scope: %v", binary, err)
		}
	}
}

// Exercises the common native Harness and signed journal with an explicitly
// labelled synthetic script for an external vendor whose adapter is absent.
func verifyUserRecordHarnessNative(ctx context.Context, t testing.TB, core *sidecar.Sidecar, engine *computetest.ScriptedModel,
	writer, phone *sidecar.SidecarRecord, vaultId, repoId sidecar.Id, label, path, content string, verifyReplay bool) {
	t.Helper()
	prompt := "Read the approved rehearsal note for the " + label + " reference run."
	const answer = "I read the approved rehearsal note."
	const tool = sidecar.HarnessToolEvsRead
	const readId = "reference-read"
	steps := []userBotFileStep{{id: readId, name: tool, args: map[string]any{"repo": repoId.String(), "path": path}, result: strings.TrimSpace(content)}}
	callStart := 0
	if verifyReplay {
		callStart = len(engine.Calls())
	}
	if err := engine.Script(userBotFileTurns(t, prompt, answer, steps)...); err != nil {
		t.Fatal(err)
	}
	if err := core.SetInferLocalEngine(engine); err != nil {
		t.Fatal(err)
	}
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
		Name: "rec6-" + label, Model: computetest.ScriptedModelDefaultName, Tools: []string{tool},
	})
	if err != nil {
		t.Fatalf("open the %s native reference: %v", label, err)
	}
	defer agent.Close()
	if err := agent.Prompt(ctx, prompt, nil); err != nil {
		t.Fatalf("prompt the %s native reference: %v", label, err)
	}
	if err := agent.WaitForIdle(ctx); err != nil || engine.Remaining() != 0 {
		t.Fatalf("finish the %s synthetic tool and model loop: %v", label, err)
	}
	writerId, runId := core.Identity().SidecarId, agent.Run().Id()
	checkUserRecordHarnessEntries(ctx, t, writer, phone, vaultId, writerId, runId, "", tool, prompt, false, nil)
	if verifyReplay {
		captured := engine.Calls()[callStart:]
		checkUserRecordNativeReplay(ctx, t, phone, captured, vaultId, writerId, runId, agent.Id(), repoId, path, content, prompt, answer, readId)
	}
	t.Logf("%s: verified a signed native reference run with a local scripted engine", label)
}

// Compares the phone's signed reconstruction to the requests the local model actually received.
func checkUserRecordNativeReplay(ctx context.Context, t testing.TB, phone *sidecar.SidecarRecord, captured []*computetest.ScriptedCall,
	vaultId, writerId, runId, agentId, repoId sidecar.Id, path, content, prompt, answer, readId string) {
	t.Helper()
	view, rebuilt := userBot4Rebuild(ctx, t, phone, vaultId, runId, writerId, computetest.ScriptedModelDefaultName, userRecordNativeCallCount)
	if len(rebuilt) != userRecordNativeCallCount || len(captured) != userRecordNativeCallCount {
		t.Fatalf("the phone rebuilt %d calls and the scripted model received %d, want %d", len(rebuilt), len(captured), userRecordNativeCallCount)
	}
	skill, err := sidecar.SkillText(sidecar.SkillProfileLocal)
	if err != nil || strings.TrimSpace(skill) == "" {
		t.Fatalf("resolve the release's native skill for the reconstructed requests: %v", err)
	}
	outputs := make([]*sidecar.HarnessPiMessage, len(rebuilt))
	for i, call := range rebuilt {
		observed := captured[i]
		if observed == nil || observed.Err != nil || observed.Request == nil || observed.Request.RunId == nil ||
			*observed.Request.RunId != runId || observed.Request.AgentId == nil || *observed.Request.AgentId != agentId {
			t.Fatalf("local model call %d did not finish for the selected run and agent", i+1)
		}
		digest, err := sidecar.SessionRequestSha256Of(observed.Request)
		if err != nil || digest != call.RequestSha256 {
			t.Fatalf("the phone's signed context for call %d differed from the request the local model received: %v", i+1, err)
		}
		messages := call.Request.Messages
		if len(messages) < 2 || messages[0].Role != sidecar.InferRoleSystem || !strings.Contains(messages[0].Text(), strings.TrimSpace(skill)) ||
			messages[1].Role != sidecar.InferRoleUser || messages[1].Text() != prompt {
			t.Fatalf("reconstructed call %d lost the bundled skill or the person's prompt", i+1)
		}
		callContext := view.Calls[i].Body.GetContext()
		ids := callContext.GetOutputNodeIds()
		if len(ids) != 1 {
			t.Fatalf("call %d did not link one signed assistant output", i+1)
		}
		id, err := sidecar.IdFromBytes(ids[0])
		if err != nil {
			t.Fatalf("read call %d's signed output node ID: %v", i+1, err)
		}
		node, ok := view.Node(id)
		if !ok || node.Body == nil || node.Invalid != nil || node.State != sidecar.RecordEntryLive || node.WriterSidecarId != writerId ||
			!bytes.Equal(node.Body.GetParentNodeId(), callContext.GetInputNodeId()) {
			t.Fatalf("call %d's signed output did not follow its input node", i+1)
		}
		var item sidecar.HarnessPiEntry
		if err := json.Unmarshal(node.Body.GetItem(), &item); err != nil {
			t.Fatalf("read call %d's signed assistant output: %v", i+1, err)
		}
		outputs[i] = item.Message()
		if outputs[i] == nil || outputs[i].Role() != sidecar.HarnessPiRoleAssistant {
			t.Fatalf("call %d's signed output was not an assistant message", i+1)
		}
	}
	toolCalls := outputs[0].ToolCalls()
	if len(toolCalls) != 1 || toolCalls[0].Id != readId || toolCalls[0].Name != sidecar.HarnessToolEvsRead {
		t.Fatal("the first signed assistant output did not request the ordinary EVS read once")
	}
	var target struct{ Repo, Path string }
	if err := json.Unmarshal(toolCalls[0].Arguments, &target); err != nil || target.Repo != repoId.String() || target.Path != path {
		t.Fatalf("the first signed assistant output did not name the approved fixture file: %v", err)
	}
	first, second := rebuilt[0].Request.Messages, rebuilt[1].Request.Messages
	if len(first) != 2 || len(second) != 4 || second[2].Role != sidecar.InferRoleAssistant || second[3].Role != sidecar.InferRoleTool ||
		second[3].ToolCallId != readId || !strings.Contains(second[3].Text(), strings.TrimSpace(content)) {
		t.Fatal("the reconstructed next turn did not carry the selected tool result after its call")
	}
	if outputs[1].Text() != answer || len(outputs[1].ToolCalls()) != 0 {
		t.Fatal("the phone did not verify the scripted assistant's final answer")
	}
	t.Log("the phone rebuilt the exact two local model requests and verified their linked tool call and final answer")
}

// Waits for both local model replies to be attached to their signed entries on the enrolled phone.
func awaitUserRecordNativeOutputs(ctx context.Context, t testing.TB, phone *sidecar.SidecarRecord, vaultId, writerId, runId sidecar.Id) {
	t.Helper()
	reader, session := phone.Reader(), phone.SessionReader()
	runIdBytes := runId.Bytes()
	var outputs []*sidecar.RecordReadEntry
	attempts := 0
	awaitPassiveVaultT3(t, ctx, "the native run's two signed model replies on the phone", func(step context.Context) (bool, error) {
		attempts++
		view, err := session.Open(step, vaultId, runId)
		if errors.Is(err, sidecar.ErrSessionRunUnknown) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		waitingForBodies := false
		for _, node := range view.Nodes {
			if node.Invalid != nil || node.WriterSidecarId != writerId {
				return false, fmt.Errorf("the phone saw an invalid native session node in state %s: %v", node.State, node.Invalid)
			}
			switch node.State {
			case sidecar.RecordEntryDeferred, sidecar.RecordEntryWithheld:
				waitingForBodies = true
			case sidecar.RecordEntryLive:
				if node.Body == nil {
					return false, errors.New("the phone saw a live native session node without a valid body")
				}
			default:
				return false, fmt.Errorf("the phone saw a native session node in terminal state %s", node.State)
			}
		}
		for _, blob := range view.Blobs {
			switch blob.State {
			case sidecar.RecordEntryDeferred, sidecar.RecordEntryWithheld:
				waitingForBodies = true
			case sidecar.RecordEntryLive:
				if blob.Body == nil {
					return false, errors.New("the phone saw a live native session blob without a valid body")
				}
			default:
				return false, fmt.Errorf("the phone saw a native session blob in terminal state %s", blob.State)
			}
		}
		if len(view.Calls) > userRecordNativeCallCount {
			return false, fmt.Errorf("the phone saw %d native model calls, want %d", len(view.Calls), userRecordNativeCallCount)
		}
		if len(view.Calls) < userRecordNativeCallCount || waitingForBodies {
			return false, nil
		}
		outputs = outputs[:0]
		for _, call := range view.Calls {
			if call.WriterSidecarId != writerId || call.Body == nil || call.Body.GetModel() != computetest.ScriptedModelDefaultName ||
				call.Body.GetRoute() != sidecar.RecordModelCallRouteLocal {
				return false, errors.New("the phone saw an invalid local model call")
			}
			outputIds := call.Body.GetContext().GetOutputNodeIds()
			if len(outputIds) != 1 {
				return false, errors.New("a signed native model call did not link one output")
			}
			outputId, err := sidecar.IdFromBytes(outputIds[0])
			if err != nil {
				return false, err
			}
			node, ok := view.Node(outputId)
			if !ok {
				return false, nil
			}
			entry, ok := reader.Entry(vaultId, node.EntryId)
			if !ok || entry.Header == nil || entry.Header.Header == nil || entry.Kind() != sidecar.RecordKindSessionEntry ||
				!entry.BodyApart || entry.State != sidecar.RecordEntryLive ||
				entry.BodyInvalid || len(entry.Body) == 0 || len(entry.SignedBytes) == 0 || len(entry.Copies) != 1 ||
				entry.Copies[0] == nil || entry.Copies[0].StreamSidecarId != writerId || entry.Copies[0].BodyVersion == 0 ||
				entry.Copies[0].BodyPath == "" || !bytes.Equal(entry.Header.Header.GetRunId(), runIdBytes) {
				return false, errors.New("the phone did not hold the linked output's verified signed entry and attached body")
			}
			outputs = append(outputs, entry)
		}
		return true, nil
	})
	// The same run-scoped fetch has no new work once these signed bodies are live.
	fetched, err := reader.FetchBodies(ctx, vaultId, func(entry *sidecar.RecordReadEntry) bool {
		return bytes.Equal(entry.Header.Header.GetRunId(), runIdBytes)
	})
	if err != nil || fetched != 0 {
		t.Fatalf("repeat the native output fetch after those bodies are live: fetched %d: %v", fetched, err)
	}
	for _, original := range outputs {
		entry, ok := reader.Entry(vaultId, original.EntryId)
		if !ok || entry.State != sidecar.RecordEntryLive || entry.BodyInvalid ||
			!bytes.Equal(entry.SignedBytes, original.SignedBytes) || !bytes.Equal(entry.Body, original.Body) {
			t.Fatal("the repeated fetch changed the phone's verified native output")
		}
	}
	t.Logf("the phone verified two signed native outputs after %d read attempts and a repeat fetched no new bodies", attempts)
}

// Checks the run's signed sources and finds the verified output of the requested write.
func checkUserRecordHarnessEntries(ctx context.Context, t testing.TB, writer, phone *sidecar.SidecarRecord,
	vaultId, writerId, runId sidecar.Id, adapter, tool, prompt string, changed bool, written *userRecordHarnessWriteReply) *sidecar.RecordReadEntry {
	t.Helper()
	if err := writer.Flush(ctx); err != nil {
		t.Fatalf("flush the recorded harness: %v", err)
	}
	runIdBytes := runId.Bytes()
	harnessName := adapter
	reader := phone.Reader()
	if harnessName == "" {
		harnessName = sidecar.HarnessRunHarnessName
		awaitUserRecordNativeOutputs(ctx, t, phone, vaultId, writerId, runId)
	} else if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("read the signed run on the phone: %v", err)
	}
	var contextSeen, coverageSeen, toolSeen, sessionSeen bool
	var observedTool *sidecar.RecordReadEntry
	for _, entry := range reader.Entries(vaultId) {
		header := entry.Header.Header
		if !bytes.Equal(header.GetRunId(), runIdBytes) {
			continue
		}
		if entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 || entry.BodyInvalid || len(entry.Copies) != 1 ||
			entry.Copies[0].StreamSidecarId != writerId || !bytes.Equal(header.GetWriterSidecarId(), writerId.Bytes()) {
			t.Fatalf("read the verified %s from the other device: state=%s invalid=%t copies=%d", entry.Kind(), entry.State, entry.BodyInvalid, len(entry.Copies))
		}
		switch entry.Kind() {
		case sidecar.RecordKindSessionEntry:
			sessionSeen = sessionSeen || entry.BodyApart && len(entry.Body) != 0
		case sidecar.RecordKindContext:
			body := &protocol.ContextBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			contextSeen = contextSeen || body.GetHarness() == harnessName &&
				(slices.Contains(body.GetPrompts(), prompt) || adapter == "" && body.GetTitle() == prompt)
		case sidecar.RecordKindToolCall:
			body := &protocol.ToolCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			if body.GetToolName() == tool && body.GetExitCode() == 0 && sidecar.RecordSource(header.GetSource()) == sidecar.RecordSourceObserved {
				toolSeen = true
				if written != nil && observedTool == nil && !body.GetTruncated() {
					var reply struct {
						Data      userRecordHarnessWriteReply
						Truncated bool
					}
					if err := json.Unmarshal(body.GetOutput(), &reply); err == nil && !reply.Truncated && reply.Data == *written {
						observedTool = entry
					}
				}
			}
		case sidecar.RecordKindCoverage:
			body := &protocol.Coverage{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			configGap := slices.ContainsFunc(body.GetGaps(), func(gap string) bool {
				code, _, valid := sidecar.RecordCoverageGapParse(gap)
				return valid && code == sidecar.RecordCoverageGapConfigChanged
			})
			coverageSeen = coverageSeen || body.GetHarness() == adapter && slices.Contains(body.GetSources(), sidecar.RecordCoverageSourceHooks) &&
				(tool == "" || slices.Contains(body.GetSources(), sidecar.RecordCoverageSourceMcp)) && configGap == changed
		}
	}
	if !contextSeen || tool != "" && !toolSeen || adapter != "" && !coverageSeen || adapter == "" && !sessionSeen {
		t.Fatalf("the phone read context=%t tool=%t coverage=%t session=%t for harness %q, changed=%t", contextSeen, toolSeen, coverageSeen, sessionSeen, adapter, changed)
	}
	return observedTool
}

// Checks a recording-only installation is left byte-for-byte as it stood when
// the current gateway uninstall command refuses it.
func (self *userRecordHarnessInstall) checkUninstall(ctx context.Context, t testing.TB) {
	t.Helper()
	before := snapshotUserRecordHarnessFiles(t, self.harness)
	cmd := self.harness.cli.command(ctx, self.harness.cli.executable, "uninstall-harness", self.adapter)
	if _, err := runUserCliWithoutTty(cmd); err == nil || !maps.Equal(before, snapshotUserRecordHarnessFiles(t, self.harness)) {
		t.Fatalf("%s uninstall did not preserve the recorded installation after refusing", self.label)
	}
}
