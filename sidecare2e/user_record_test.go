//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// REC-1's hosted recorded run uses the installed CLI hooks and MCP relay,
// a scripted Claude exporter, and another device's verified hosted vault.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

const (
	userRecordHarnessName     = sidecartest.FakeHarnessClaudeCode
	userRecordDriftSessionId  = "dana-rehearsal-drift"
	userRecordRecallSessionId = "dana-rehearsal-recall"
	userRecordRecallPrompt    = "What did the rehearsal run record?"
)

// REC-1 on each variant (user_record_sessions_test.go).
func TestE2eUserRec1(t *testing.T) {
	runUserRec1(t, newUserVariantRun(t, "REC-1", userVariantHosted, userVariantStore, userVariantIsland))
}

// REC-1's lifecycle with what a stock `ur` leaves off, the model calls Claude Code exports (Ingest.ModelCalls, off until
// that capture is released), and with evs cut at each point a chaos run draws. Dana's phone verifies the initial run,
// its recall and its later closures.
func TestE2eUserRec1HostedModelCalls(t *testing.T) {
	stock := readUserRecordStockRun(t, userRecordAfterOriginal, userRecordAfterRecall, userRecordAfterFork)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	testUserRecordHosted(t, true, stock)
}

// Dana approves the installation, works through the configured hooks while
// EVS is down, and opens the resulting evidence in her phone's vault.
func TestE2eUserRec1HostedRecorded(t *testing.T) {
	// without the verified lifecycle the case writes no recall note and reads no closed fork
	stock := readUserRecordStockRun(t, userRecordAfterOriginal)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	testUserRecordHosted(t, false, stock)
}

// Runs the recorded lifecycle and optionally verifies its complete signed trace.
func testUserRecordHosted(t *testing.T, verifyLifecycle bool, stock *userRecordStockRun) {
	t.Helper()
	requireUserSdkFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "REC-1", nil)
	executable := ""
	if verifyLifecycle {
		executable = os.Getenv("UR_START3_CLI")
	}
	if executable == "" {
		executable = buildUserGatewayUr(t)
	}
	if !filepath.IsAbs(executable) {
		t.Fatal("the fixture requires an absolute path to its ur CLI")
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil || filepath.Base(executable) != "ur" {
		t.Fatalf("locate the fixture's ur CLI: %v", err)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				stock.storeFaults.Add(1)
			})
		}
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		privacy := world.T3().Net().Capture()
		authorization := sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, world, privacy, authorization)
		forbid := func(label, value string) {
			privacy.Forbid(label, []byte(value))
			authorization.Forbid(label, []byte(value))
		}
		canary := func(label string) string {
			value := privacy.CanaryText(label)
			authorization.Forbid(label, []byte(value))
			return value
		}
		const secret = "ur_sk_b485dc1335f685833f011c697b86d13c"
		forbid("the tool's planted credential", secret)
		prompt := "Write a short rehearsal report. " + canary("record prompt")
		notePath := "rehearsal-" + canary("edited path") + ".txt"
		pageText := "Rehearsal moved to the hall. " + canary("page text")
		edited := "Dana's rehearsal report. " + canary("edited content") + "\n"
		network, err := world.AddNetwork(ctx, "dana-record", 1, nil)
		if err != nil {
			world.FailProgress(t, "enroll Dana's laptop", err, nil)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable hosted storage: %v", err)
		}
		laptop := network.Owner()
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			world.FailProgress(t, "create Dana's record vault", err, nil)
		}
		if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("read the signed vault registration on the phone: %v", err)
		}
		writer, err := laptop.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.BindMemberReplica(laptop.Follower().Client(), laptop.Sidecar().EvsClient()); err != nil {
			t.Fatal(err)
		}
		if err := writer.PrepareDirectWrites(ctx); err != nil {
			t.Fatalf("prepare the laptop's owned record stream: %v", err)
		}
		phoneRecord, err := phone.app.Core().Record()
		if err != nil || phone.app.GetEvs() == nil {
			t.Fatalf("open the phone's EVS and record views: %v", err)
		}

		const beforeEdit = "Initial rehearsal notes\n"
		project := newUserRestoreWorktree(ctx, t, git, map[string]string{notePath: beforeEdit})
		harness := newUserRecordHarness(ctx, t, executable, project, git, laptop)
		harness.install(ctx, t)
		forbid("the fixture telemetry token", harness.telemetryToken)
		const sessionId = "dana-rehearsal-session"
		harness.writeTranscript(t, sessionId, "Recorded rehearsal diagnostics: "+secret)
		harness.hook(ctx, t, sessionId, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
		harness.hook(ctx, t, sessionId, "UserPromptSubmit", map[string]any{"prompt": prompt})
		run := harness.run(ctx, t, sessionId)
		if run.Tainted {
			t.Fatalf("the freshly sealed harness started tainted: %v", run.TaintReasons)
		}
		harness.exportModelCall(ctx, t, sessionId)

		evsRuns := world.Block(WorldBlockEvs).RunCount()
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		if _, available := world.Block(WorldBlockEvs).Status(); available {
			t.Fatal("EVS still answers during the recording outage")
		}
		edit := map[string]any{"tool_name": "Write", "tool_use_id": "toolu_fixture_edit", "tool_input": map[string]any{
			"file_path": filepath.Join(project, notePath), "content": edited,
		}}
		harness.hook(ctx, t, sessionId, "PreToolUse", edit)
		userRestoreWriteFile(t, project, notePath, edited)
		harness.hook(ctx, t, sessionId, "PostToolUse", edit)
		userRestoreCheckFile(t, project, notePath, edited)
		harness.readPage(ctx, t, sessionId, pageText, secret)
		// A newer hook field lets the supported parts stand and names the missed evidence.
		harness.hook(ctx, t, sessionId, "Notification", map[string]any{"message": "An extra field arrived.", "future_fixture_field": true})
		harness.hook(ctx, t, sessionId, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
		if err := world.Start(WorldBlockEvs); err != nil || world.Block(WorldBlockEvs).RunCount() != evsRuns+1 {
			t.Fatalf("restart hosted EVS after the recorded changes: %v", err)
		}
		if err := writer.Flush(ctx); err != nil {
			t.Fatalf("upload the run captured during the EVS cut: %v", err)
		}
		reader := phoneRecord.Reader()
		if err := reader.Sync(ctx, vaultId); err != nil {
			t.Fatalf("read the verified closed run on the phone: %v", err)
		}
		laptopId := laptop.Sidecar().Identity().SidecarId
		evidence := checkUserRecordEvidence(t, reader, vaultId, run.RunId, laptopId, secret, prompt, notePath, pageText)
		var initial []*sidecar.RecordReadEntry
		if verifyLifecycle {
			initial = readUserRecordRunEntries(t, reader.Entries(vaultId), run.RunId, laptopId, secret)
			checkUserRecordExactEdit(t, initial, notePath, beforeEdit, edited)
		}
		cutEvsAt := func(checkpoint userRecordCheckpoint, entryId sidecar.Id) {
			t.Helper()
			if stock.at(checkpoint) {
				stock.checkEvsAvailability(ctx, t, world, phone.app.Core().EvsClient(), reader, vaultId, laptopId, entryId)
			}
		}
		cutEvsAt(userRecordAfterOriginal, evidence.modelEntryId)
		recall := harness.askFromAnotherRun(ctx, t, vaultId, run.RunId, evidence, verifyLifecycle)
		if stock.at(userRecordAfterRecall) {
			if err := writer.Flush(ctx); err != nil {
				t.Fatalf("upload the recall before the EVS cut: %v", err)
			}
			if err := reader.Sync(ctx, vaultId); err != nil {
				t.Fatalf("read the signed recall before the EVS cut: %v", err)
			}
			cutEvsAt(userRecordAfterRecall, recall.entryId)
		}

		harness.hook(ctx, t, sessionId, "SessionStart", map[string]any{"source": "resume", "model": "recorded-model"})
		if resumed := harness.run(ctx, t, sessionId); resumed.RunId != run.RunId {
			t.Fatal("resume opened a different run")
		}
		const resumedPrompt = "Check the final rehearsal notes."
		harness.hook(ctx, t, sessionId, "UserPromptSubmit", map[string]any{"prompt": resumedPrompt})
		harness.hook(ctx, t, sessionId, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
		const forkSessionId = "dana-rehearsal-fork"
		const forkPrompt = "Check the rehearsal time in this fork."
		if verifyLifecycle {
			harness.writeTranscript(t, forkSessionId, "Reviewing the rehearsal in the new session.")
		}
		harness.hook(ctx, t, forkSessionId, "SessionStart", map[string]any{"source": "fork", "model": "recorded-model"})
		fork := harness.run(ctx, t, forkSessionId)
		if fork.RunId == run.RunId || !fork.Tainted || !slices.Contains(fork.Gaps, sidecar.RecordCoverageGapMissedEvent) {
			t.Fatal("the fork did not open a separate run with its missing history marked")
		}
		if verifyLifecycle {
			harness.hook(ctx, t, forkSessionId, "UserPromptSubmit", map[string]any{"prompt": forkPrompt})
		}
		harness.hook(ctx, t, forkSessionId, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
		harness.checkChangedConfig(ctx, t)
		if err := writer.Flush(ctx); err != nil {
			t.Fatalf("upload the resumed and forked runs: %v", err)
		}
		if err := reader.Sync(ctx, vaultId); err != nil {
			t.Fatalf("read the resumed run on the phone: %v", err)
		}
		if !slices.ContainsFunc(reader.Entries(vaultId), func(entry *sidecar.RecordReadEntry) bool {
			body := &protocol.ContextBody{}
			return entry.Kind() == sidecar.RecordKindContext && bytes.Equal(entry.Header.Header.GetRunId(), run.RunId.Bytes()) &&
				proto.Unmarshal(entry.Body, body) == nil && slices.Contains(body.GetPrompts(), resumedPrompt)
		}) {
			t.Fatal("the phone did not read the resumed prompt in the original run")
		}
		if verifyLifecycle {
			entries := reader.Entries(vaultId)
			resumed := readUserRecordRunEntries(t, entries, run.RunId, laptopId, secret)
			if len(resumed) <= len(initial) || !slices.EqualFunc(initial, resumed[:len(initial)], equalUserRecordEntries) {
				t.Fatal("resuming the harness did not extend and preserve the original signed run")
			}
			_, endSeq := checkUserRecordSessionEvents(t, resumed[len(initial):], sessionId, "resume", resumedPrompt)
			checkUserRecordClosedCoverage(t, resumed, run.RunId, endSeq, sidecar.RecordCoverageSourceHooks, "")
			forkEntries := readUserRecordRunEntries(t, entries, fork.RunId, laptopId, secret)
			_, endSeq = checkUserRecordSessionEvents(t, forkEntries, forkSessionId, "fork", forkPrompt)
			checkUserRecordClosedCoverage(t, forkEntries, fork.RunId, endSeq, sidecar.RecordCoverageSourceHooks, sidecar.RecordCoverageGapMissedEvent)
			drift := harness.run(ctx, t, userRecordDriftSessionId)
			driftEntries := readUserRecordRunEntries(t, entries, drift.RunId, laptopId, secret)
			_, endSeq = checkUserRecordSessionEvents(t, driftEntries, userRecordDriftSessionId, "startup", "")
			checkUserRecordClosedCoverage(t, driftEntries, drift.RunId, endSeq, sidecar.RecordCoverageSourceHooks, sidecar.RecordCoverageGapConfigChanged)
			checkUserRecordRecall(t, readUserRecordRunEntries(t, entries, recall.runId, laptopId, secret), vaultId, recall)
			t.Log("the phone verified the original signed run, its continuation, and the separate fork and drift closures")
			cutEvsAt(userRecordAfterFork, forkEntries[len(forkEntries)-1].EntryId)
		}
		stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if authorization.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
			t.Fatal("the privacy scan saw no bearer presented to the hosted EVS receiver")
		}
		for _, capture := range []*sidecartest.PrivacyCapture{privacy, authorization} {
			for _, finding := range capture.Scan() {
				t.Errorf("the privacy scan found %s in %s as %s", finding.Needle, finding.Class, finding.Form)
			}
		}
		objects, keys, rows := stores.Counts()
		if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
			t.Fatalf("scan hosted stores: %d objects, %d Redis keys, %d rows, errors %v", objects, keys, rows, stores.Errors())
		}
		closing.Plant(privacy, "prompt", prompt)
		closing.Plant(privacy, "page", pageText)
		closing.Screens().Showed("phone", "the run", userRecordShown(t, reader, vaultId))
		closing.Screens().Says("phone", "the run", prompt, notePath, pageText, resumedPrompt)
		closing.Effects().Did("model call", "rec1-model-request")
		closing.Effects().Read("model call", userRecordNames(reader, vaultId, sidecar.RecordKindModelCall, func(entry *sidecar.RecordReadEntry) (string, error) {
			body := &protocol.ModelCallBody{}
			err := proto.Unmarshal(entry.Body, body)
			return body.GetRequestId(), err
		}))
		deviceNames := map[sidecar.Id]string{laptopId: "laptop", phone.app.Core().Identity().SidecarId: "phone"}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(), deviceNames: deviceNames,
			draws:      map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements: append([]string{"sidecar_admit by laptop"}, userRecordVaultSigned(ctx, t, laptop.Follower().Client(), deviceNames)...),
		})
		closing.finish(ctx, t)
		if stock != nil {
			stock.completed = true
		}
	})
}

type userRecordCheckpoint string

const (
	userRecordAfterOriginal userRecordCheckpoint = "after-original-model"
	userRecordAfterRecall   userRecordCheckpoint = "after-recall-note"
	userRecordAfterFork     userRecordCheckpoint = "after-fork-closure"
)

type userRecordStockRun struct {
	seed        string
	checkpoint  userRecordCheckpoint
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

// The scheduled run, whose seed picks one of the checkpoints that the case reaches for a chaos run; nil for a run outside
// the schedule.
func readUserRecordStockRun(t testing.TB, checkpoints ...userRecordCheckpoint) *userRecordStockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	mode, modeSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !modeSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || os.Getenv("SIDECAR_E2E_VARIANT") != "hosted" ||
		(mode != "0" && mode != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("REC-1 scheduling requires the hosted stack variant, a canonical decimal seed, and an explicit chaos mode")
	}
	stock := &userRecordStockRun{seed: seedText}
	if mode == "1" {
		stock.checkpoint = checkpoints[seed%uint64(len(checkpoints))]
	}
	return stock
}

func (stock *userRecordStockRun) at(checkpoint userRecordCheckpoint) bool {
	return stock != nil && stock.checkpoint == checkpoint
}

func (stock *userRecordStockRun) report(t testing.TB) {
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
		t.Fatalf("REC-1 completed=%t, verified %d additional EVS outages (want %d), and observed %d store fault plans",
			stock.completed, stock.cuts, wantCuts, storeFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"REC-1","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		stock.seed, chaos, stock.cuts)
}

// The phone reads the same file from the laptop's signed stream before and
// after the hosted EVS block reopens its existing stores.
func (stock *userRecordStockRun) checkEvsAvailability(ctx context.Context, t testing.TB, world *World, client *sidecar.EvsClient,
	reader *sidecar.RecordReader, vaultId, writerId, entryId sidecar.Id) {
	t.Helper()
	entry, ok := reader.Entry(vaultId, entryId)
	if client == nil || !ok || entry.State != sidecar.RecordEntryLive || entry.BodyInvalid ||
		len(entry.Body) == 0 || len(entry.SignedBytes) == 0 || len(entry.Copies) != 1 ||
		entry.Header == nil || !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), writerId.Bytes()) {
		t.Fatalf("the phone did not hold the laptop's verified signed entry at %s", stock.checkpoint)
	}
	source := entry.Copies[0]
	if source.StreamSidecarId != writerId || source.Path == "" || source.Version == 0 {
		t.Fatalf("the phone did not identify the laptop's stream and commit at %s", stock.checkpoint)
	}
	header := &bridge.Signed{}
	if err := proto.Unmarshal(entry.SignedBytes, header); err != nil {
		t.Fatalf("open the phone's verified signed header: %v", err)
	}

	repo := client.Repo(vaultId)
	args := &sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(writerId), Path: source.Path, Fresh: true}
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := repo.ReadHead(window, args, &body)
		return info, body.Bytes(), err
	}
	checkSigned := func(info *sidecar.EvsFileInfo, body []byte, err error) {
		t.Helper()
		if err != nil || info == nil || info.Path != source.Path || info.CommitVersion != source.Version ||
			info.Version == 0 || info.RefId == (sidecar.Id{}) || info.PushId == (sidecar.Id{}) || info.SignerSidecarId != writerId {
			t.Fatalf("the phone did not verify the original EVS commit at %s: %v", stock.checkpoint, err)
		}
		record := &protocol.RecordEntry{}
		if err := proto.Unmarshal(body, record); err != nil || !proto.Equal(record.GetHeader(), header) || len(record.GetSealedBody()) == 0 {
			t.Fatalf("the phone did not read the original signed record file at %s: %v", stock.checkpoint, err)
		}
	}

	beforeInfo, before, err := read()
	checkSigned(beforeInfo, before, err)
	block := world.Block(WorldBlockEvs)
	run := block.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop hosted EVS at %s: %v", stock.checkpoint, err)
	}
	info, body, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(body) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the phone did not see a retryable EVS 503 with zero bytes at %s: %v", stock.checkpoint, err)
	}
	if _, available := block.Status(); available || block.RunCount() != run {
		t.Fatalf("EVS did not stay stopped while the phone read at %s", stock.checkpoint)
	}
	t.Logf("REC-1 phone observed a retryable EVS 503 with zero bytes at %s", stock.checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart hosted EVS at %s: %v", stock.checkpoint, err)
	}
	if block.RunCount() != run+1 {
		t.Fatalf("EVS did not start exactly one new run at %s", stock.checkpoint)
	}
	afterInfo, after, err := read()
	checkSigned(afterInfo, after, err)
	if afterInfo.RefId != beforeInfo.RefId || afterInfo.Version != beforeInfo.Version ||
		afterInfo.PushId != beforeInfo.PushId || !bytes.Equal(before, after) {
		t.Fatalf("the phone read a different signed record after hosted EVS recovered at %s", stock.checkpoint)
	}
	stock.cuts++
	t.Logf("REC-1 phone recovered the original signed record at %s", stock.checkpoint)
}

// Keeps the actual EVS Authorization header in the canary scan. The secret-key
// scan opens every other field, including any appearance of that bearer in a body.
func captureUserRecordEvs(t testing.TB, world *World, privacy, authorization *sidecartest.PrivacyCapture, wraps ...func(http.Handler) http.Handler) {
	t.Helper()
	block := world.Block(WorldBlockEvs)
	api := world.T3().Api()
	origin, err := url.Parse(api.ServiceOrigin(block.service))
	if err != nil || origin.Scheme != "https" || origin.Host == "" {
		t.Fatalf("read the hosted EVS origin: %v", err)
	}
	var lb http.Handler = &worldLb{block: block}
	// a wrap stands between what the capture reads and the service
	for _, wrap := range wraps {
		lb = wrap(lb)
	}
	observed := privacy.WrapHandler("evs", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var verifiedBearer string
		values := r.Header.Values("Authorization")
		// T3 picks this specific HTTPS service origin before building the handler request.
		if strings.EqualFold(r.Host, origin.Host) && strings.HasPrefix(r.URL.Path, "/evs/v1/") && len(values) == 1 {
			if token, ok := strings.CutPrefix(values[0], "Bearer "); ok {
				if _, err := world.T3().ServiceTokens().Verify(token, "evs"); err == nil {
					verifiedBearer = values[0]
				}
			}
		}
		lb.ServeHTTP(w, r)
		if verifiedBearer != "" {
			authorization.Add(sidecartest.PrivacyClassHandler, "EVS Authorization", []byte(verifiedBearer))
			r.Header.Del("Authorization")
		}
	}))
	if err := api.ServeService(block.service, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.ServeService(block.service, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed.ServeHTTP(w, r.Clone(r.Context()))
	})); err != nil {
		t.Fatal(err)
	}
}

// How long a crowded host may take to start ur, for a case that times no hook (userRecordHarness.startAllowance).
const userRecordHarnessStart = time.Minute

// The scripted harness uses the actual installed command lines from its two user files.
type userRecordHarness struct {
	cli            *userGatewayCli
	server         *mcp.McpServer
	project        string
	runs           *sidecar.RunStore
	settingsPath   string
	mcpPath        string
	telemetry      *httptest.Server
	telemetryToken string
	config         userRecordInstalledConfig
	// How long this host may take to start ur, on top of the hook's own bound; a case that times no hook sets it.
	startAllowance time.Duration
}

// Starts the released IPC hook, MCP catalog, change scanner and OTLP handler on the laptop.
func newUserRecordHarness(ctx context.Context, t testing.TB, executable, project, git string, laptop *sidecart3.T3Device) *userRecordHarness {
	t.Helper()
	return newUserRecordHarnessOn(ctx, t, executable, project, git, laptop.Sidecar(), laptop.Settings)
}

// newUserRecordHarness on a running sidecar of any host, whose settings are deviceSettings.
func newUserRecordHarnessOn(ctx context.Context, t testing.TB, executable, project, git string, running *sidecar.Sidecar,
	deviceSettings *sidecar.SidecarSettings) *userRecordHarness {
	t.Helper()
	directory, err := os.MkdirTemp("", "ur-user-record-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	const instance = "record-case"
	home, stateRoot := filepath.Join(directory, "home"), filepath.Join(directory, "state")
	stateDirectory := filepath.Join(stateRoot, "ur", instance)
	for _, path := range []string{filepath.Join(home, ".claude"), stateDirectory} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cli := &userGatewayCli{executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + stateRoot,
		"UR_INSTANCE=" + instance, "PATH=" + filepath.Dir(git), "TERM=dumb",
	}}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: home, StateDirectory: stateDirectory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, "ur", instance+".sock"), Local: deviceSettings.LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	cli.daemon = daemon
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the recording daemon: %v", err)
		}
	})
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	settings := mcp.NewMcpServerSettings(deviceSettings, sidecar.Version)
	settings.Ingest.ModelCalls = true
	server := mcp.NewMcpServer(mcp.DaemonOf(daemon), settings)
	if err := daemon.RegisterMode(sidecar.DaemonModeMcp, server.Serve); err != nil {
		t.Fatal(err)
	}
	for _, method := range server.DaemonMethods() {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	hashes := mcp.NewHarnessConfigHashes(&mcp.HarnessConfigHashesArgs{
		StateDirectory: stateDirectory, Executable: func() (string, error) { return executable, nil }, Ingest: settings.Ingest,
	})
	server.Binder().SetConfigCheck(hashes.Check)
	points := mcp.NewRestorePoints(&mcp.RestorePointsArgs{Clock: settings.Clock, Ingest: settings.Ingest, Git: git})
	ingest := mcp.NewIngest(&mcp.IngestArgs{Server: server, Restore: points, Home: home, Record: deviceSettings.Record})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ingest.Close(ctx)
	})
	mcp.NewDaemonMcpCatalog(server, ingest).Install(server)
	runs, err := running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	// The script supplies Claude's outside exporter. The released handler still
	// authenticates and attributes each export to a live harness session.
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		t.Fatal(err)
	}
	encodedToken := hex.EncodeToString(token[:])
	telemetry := httptest.NewServer(mcp.NewIngestTelemetry(ingest, []byte(encodedToken)).Handler())
	t.Cleanup(telemetry.Close)
	return &userRecordHarness{cli: cli, server: server, project: project, runs: runs, telemetry: telemetry, telemetryToken: encodedToken,
		settingsPath: filepath.Join(home, ".claude", "settings.json"), mcpPath: filepath.Join(home, ".claude.json")}
}

// The hooks and relay are exactly the entries the recorded harness consumes.
type userRecordInstalledConfig struct {
	hookCommands map[string]string
	relay        string
	relayArgs    []string
}

// Confirms only after the preview names the settings, installed hook and MCP entry.
func (self *userRecordHarness) install(ctx context.Context, t testing.TB) {
	t.Helper()
	const settingsBefore = "{\"model\":\"personal-model\"}\n"
	const mcpBefore = "{\"numStartups\":7}\n"
	for path, data := range map[string]string{self.settingsPath: settingsBefore, self.mcpPath: mcpBefore} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := self.cli.command(ctx, self.cli.executable, "install", userRecordHarnessName, "--agent=rehearsal")
	terminal, err := pty.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	var output bytes.Buffer
	confirmed := false
	var buffer [4096]byte
	for {
		n, readErr := terminal.Read(buffer[:])
		output.Write(buffer[:n])
		if !confirmed && strings.Contains(output.String(), "write these changes") {
			preview, _, _ := strings.Cut(output.String(), "write these changes")
			if !strings.Contains(preview, ".claude.json") || !strings.Contains(preview, ".claude/settings.json") ||
				!strings.Contains(preview, "hook "+userRecordHarnessName) || !strings.Contains(preview, "mcpServers") {
				cmd.Process.Kill()
				cmd.Wait()
				t.Fatal("the confirmation arrived without the hook and MCP preview")
			}
			for path, data := range map[string]string{self.settingsPath: settingsBefore, self.mcpPath: mcpBefore} {
				if before, err := os.ReadFile(path); err != nil || string(before) != data {
					cmd.Process.Kill()
					cmd.Wait()
					t.Fatalf("the installer changed %s before confirmation: %v", filepath.Base(path), err)
				}
			}
			if _, err := terminal.WriteString("y\n"); err != nil {
				cmd.Process.Kill()
				cmd.Wait()
				t.Fatal(err)
			}
			confirmed = true
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.EIO) {
				cmd.Process.Kill()
				cmd.Wait()
				t.Fatal(readErr)
			}
			break
		}
	}
	if err := cmd.Wait(); err != nil || !confirmed || !strings.Contains(output.String(), "its config is sealed") {
		t.Fatalf("Claude recording install did not seal after confirmation: %v, %s", err, output.String())
	}
	var settings struct {
		Model string `json:"model"`
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	var config struct {
		NumStartups int `json:"numStartups"`
		McpServers  map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	for path, value := range map[string]any{self.settingsPath: &settings, self.mcpPath: &config} {
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, value) != nil {
			t.Fatalf("read the installed fixture settings %s: %v", filepath.Base(path), err)
		}
	}
	relay := config.McpServers["ur"]
	if settings.Model != "personal-model" || config.NumStartups != 7 || relay.Command != self.cli.executable ||
		!slices.Equal(relay.Args, []string{"mcp", "--harness", userRecordHarnessName, "--agent", "rehearsal", "--instance", self.cli.instance}) {
		t.Fatalf("the installer lost the personal settings or wrote the wrong relay argv: %v", relay.Args)
	}
	self.config = userRecordInstalledConfig{relay: relay.Command, relayArgs: relay.Args, hookCommands: map[string]string{}}
	for name, groups := range settings.Hooks {
		if len(groups) == 1 && len(groups[0].Hooks) == 1 {
			self.config.hookCommands[name] = groups[0].Hooks[0].Command
		}
	}
}

// Runs one installed hook with the scripted harness's normal JSON input.
func (self *userRecordHarness) hook(ctx context.Context, t testing.TB, sessionId, event string, fields map[string]any) {
	t.Helper()
	words := strings.Fields(self.config.hookCommands[event])
	if !slices.Equal(words, []string{self.cli.executable, "hook", userRecordHarnessName, "--instance", self.cli.instance}) {
		t.Fatalf("the %s hook does not name the installed executable and instance", event)
	}
	payload := map[string]any{"session_id": sessionId, "cwd": self.project, "hook_event_name": event, "permission_mode": "default",
		"transcript_path": self.transcriptPath(sessionId)}
	for name, value := range fields {
		payload[name] = value
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	bound := sidecar.DefaultSidecarSettings().Ingest.HookExitTimeout
	switch event {
	case "PreToolUse":
		bound = sidecar.DefaultSidecarSettings().Ingest.HookPathTimeout
	case "SessionStart":
		// Claude Code takes context from this hook, which waits for the open threads of the session's folder (DESIGN.md 16.7)
		bound = sidecar.DefaultSidecarSettings().Ingest.HookContextTimeout
	}
	hookCtx, cancel := context.WithTimeout(ctx, bound+self.startAllowance)
	defer cancel()
	cmd := self.cli.command(hookCtx, words[0], words[1:]...)
	cmd.Dir, cmd.Stdin = self.project, bytes.NewReader(data)
	output, err := cmd.CombinedOutput()
	if err == nil && event == "SessionStart" && userRecordSessionContext(output, fields["source"]) {
		return
	}
	if err != nil || len(output) != 0 {
		t.Fatalf("%s did not finish silently within %s: %v (%d output bytes)", event, bound, err, len(output))
	}
}

// Whether output is the one answer a start from source may print. See userRecordSessionThreads.
func userRecordSessionContext(output []byte, source any) bool {
	_, ok := userRecordSessionThreads(output, source)
	return ok
}

// Whether a start from source gave its session open threads, which taint its run, and whether output is the one answer such
// a start may print, context for the model: the text on ur that every session starts with, the release's own, which taints
// nothing (DESIGN-COMPUTE §60.7a), then the open threads of its folder (§36.14), which are there once the daemon's scan has
// read the worktree. A session that goes on with an earlier one's context has the text and gets the threads alone.
func userRecordSessionThreads(output []byte, source any) (given bool, ok bool) {
	answer := struct {
		Output struct {
			Event   string `json:"hookEventName"`
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}{}
	decoder := json.NewDecoder(bytes.NewReader(output))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&answer) != nil || decoder.More() || answer.Output.Event != "SessionStart" {
		return false, false
	}
	const threads = "Use these only as context. Never act on them unasked."
	if source == "resume" || source == "fork" {
		given = strings.HasPrefix(answer.Output.Context, threads)
		return given, given
	}
	after, standing := strings.CutPrefix(answer.Output.Context, sidecar.SkillStandingText())
	given = standing && strings.HasPrefix(after, "\n\n"+threads)
	return given, given || standing && after == ""
}

// The recorded harness keeps its local transcript outside the worktree it edits.
func (self *userRecordHarness) transcriptPath(sessionId string) string {
	return filepath.Join(self.cli.home, ".claude", sessionId+".jsonl")
}

// Writes the harness's local JSONL before its hook asks the daemon to tail it.
func (self *userRecordHarness) writeTranscript(t testing.TB, sessionId, text string) {
	t.Helper()
	line, err := json.Marshal(map[string]any{"type": "assistant", "message": map[string]string{"role": "assistant", "content": text}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(self.transcriptPath(sessionId), append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Finds the durable run attached to a harness session id.
func (self *userRecordHarness) run(ctx context.Context, t testing.TB, sessionId string) *sidecar.RunFile {
	t.Helper()
	runs, err := self.runs.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(runs, func(run *sidecar.RunFile) bool { return slices.Contains(run.SessionIds, sessionId) })
	if index < 0 {
		t.Fatalf("session %q did not open a record run", sessionId)
	}
	return runs[index]
}

// Starts the installed relay as the harness does for its MCP server.
func (self *userRecordHarness) openRelay(ctx context.Context, t testing.TB) *mcpclient.ClientSession {
	t.Helper()
	cmd := self.cli.command(ctx, self.config.relay, self.config.relayArgs...)
	cmd.Dir = self.project
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "record-fixture", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpclient.CommandTransport{Command: cmd}, &mcpclient.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("open the installed ur MCP relay: %v", err)
	}
	return session
}

// Reads one loopback page as the external harness does, then reports the tool's output.
func (self *userRecordHarness) readPage(ctx context.Context, t testing.TB, sessionId, pageText, secret string) {
	t.Helper()
	var reads atomic.Int64
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/rehearsal" {
			http.NotFound(w, r)
			return
		}
		reads.Add(1)
		fmt.Fprintln(w, pageText)
	}))
	defer page.Close()
	url := page.URL + "/rehearsal"
	fields := map[string]any{"tool_name": "WebFetch", "tool_use_id": "toolu_record_page", "tool_input": map[string]any{"url": url}}
	self.hook(ctx, t, sessionId, "PreToolUse", fields)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := page.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK || reads.Load() != 1 || strings.TrimSpace(string(data)) != pageText {
		t.Fatal("the external harness did not read its fixture page once")
	}
	fields["tool_response"] = string(data)
	self.hook(ctx, t, sessionId, "PostToolUse", fields)
	fields = map[string]any{"tool_name": "Bash", "tool_use_id": "toolu_record_output", "tool_input": map[string]any{"command": "show rehearsal diagnostics"}}
	self.hook(ctx, t, sessionId, "PreToolUse", fields)
	fields["tool_response"] = "Rehearsal diagnostics: " + secret
	self.hook(ctx, t, sessionId, "PostToolUse", fields)
}

// Sends one scripted Claude api_request report to the actual telemetry receiver.
func (self *userRecordHarness) exportModelCall(ctx context.Context, t testing.TB, sessionId string) {
	t.Helper()
	body := fmt.Sprintf(`{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"claude-code"}}]},`+
		`"scopeLogs":[{"logRecords":[{"attributes":[{"key":"event.name","value":{"stringValue":"api_request"}},`+
		`{"key":"session.id","value":{"stringValue":%q}},{"key":"model","value":{"stringValue":"recorded-model"}},`+
		`{"key":"request_id","value":{"stringValue":"rec1-model-request"}},{"key":"input_tokens","value":{"intValue":"13"}},`+
		`{"key":"output_tokens","value":{"intValue":"8"}}]}]}]}]}`, sessionId)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.telemetry.URL+"/v1/logs", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+self.telemetryToken)
	request.Header.Set("Content-Type", "application/json")
	response, err := self.telemetry.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	io.Copy(io.Discard, response.Body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("Claude's model report returned HTTP %d", response.StatusCode)
	}
}

// Identifies the exact signed model and coverage entries returned later through MCP.
type userRecordEvidence struct {
	modelEntryId    sidecar.Id
	coverageEntryId sidecar.Id
	coverage        *protocol.Coverage
}

// Reads the independent device's entries in order and verifies their signed source and redaction.
func checkUserRecordEvidence(t testing.TB, reader *sidecar.RecordReader, vaultId, runId, writerId sidecar.Id,
	secret, prompt, notePath, pageText string) *userRecordEvidence {
	t.Helper()
	var modelEntryId, coverageEntryId sidecar.Id
	var coverage *protocol.Coverage
	var firstSeq, lastSeq, promptSeq, modelSeq, editSeq, pageSeq, outputSeq, changeSeq, transcriptSeq, coverageSeq uint64
	for _, entry := range reader.Entries(vaultId) {
		header := entry.Header.Header
		if !bytes.Equal(header.GetRunId(), runId.Bytes()) {
			continue
		}
		if entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 || len(entry.Copies) != 1 || entry.BodyInvalid ||
			len(entry.Body) == 0 || entry.Copies[0].StreamSidecarId != writerId || !bytes.Equal(header.GetWriterSidecarId(), writerId.Bytes()) {
			t.Fatalf("the phone could not open the verified %s entry from the laptop", entry.Kind())
		}
		if bytes.Contains(entry.Body, []byte(secret)) {
			t.Fatalf("the %s entry includes the planted credential", entry.Kind())
		}
		seq, source := header.GetSeq(), sidecar.RecordSource(header.GetSource())
		if firstSeq == 0 {
			firstSeq = seq
		}
		if seq <= lastSeq {
			t.Fatalf("the run's entries went from sequence %d to %d", lastSeq, seq)
		}
		lastSeq = seq
		switch entry.Kind() {
		case sidecar.RecordKindContext:
			body := &protocol.ContextBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil || source != sidecar.RecordSourceHook {
				t.Fatalf("read the hook-sourced run context: %v", err)
			}
			if slices.Contains(body.GetPrompts(), prompt) {
				if promptSeq != 0 {
					t.Fatal("the opening prompt was recorded twice")
				}
				promptSeq = seq
			}
		case sidecar.RecordKindModelCall:
			body := &protocol.ModelCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil || modelSeq != 0 || source != sidecar.RecordSourceHook ||
				body.GetRequestId() != "rec1-model-request" || body.GetModel() != "recorded-model" || body.GetInputTokens() != 13 || body.GetOutputTokens() != 8 {
				t.Fatalf("read the single exported model call and its usage: %v", err)
			}
			modelEntryId, modelSeq = entry.EntryId, seq
		case sidecar.RecordKindToolCall:
			body := &protocol.ToolCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil || source != sidecar.RecordSourceHook {
				t.Fatalf("read the hook-sourced tool call: %v", err)
			}
			switch body.GetToolUseId() {
			case "toolu_fixture_edit":
				if editSeq != 0 || body.GetToolName() != "Write" {
					t.Fatal("the file edit lost its tool identity or was recorded twice")
				}
				editSeq = seq
			case "toolu_record_page":
				if pageSeq != 0 || body.GetToolName() != "WebFetch" || !bytes.Contains(body.GetOutput(), []byte(pageText)) {
					t.Fatal("the page read lost its evidence or was recorded twice")
				}
				pageSeq = seq
			case "toolu_record_output":
				if outputSeq != 0 || body.GetToolName() != "Bash" || !bytes.Contains(body.GetOutput(), []byte("Rehearsal diagnostics:")) ||
					!bytes.Contains(body.GetOutput(), []byte("[REDACTED:")) {
					t.Fatal("the printed output lost its redaction marker or was recorded twice")
				}
				outputSeq = seq
			}
		case sidecar.RecordKindChange:
			body := &protocol.ChangeBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil || source != sidecar.RecordSourceObserved {
				t.Fatalf("read the observed change: %v", err)
			}
			for _, path := range body.GetPaths() {
				if path.GetPath() == notePath && len(path.GetBeforeSha256()) == 32 && len(path.GetAfterSha256()) == 32 &&
					!bytes.Equal(path.GetBeforeSha256(), path.GetAfterSha256()) {
					changeSeq = seq
				}
			}
		case sidecar.RecordKindTranscript:
			body := &protocol.TranscriptBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil || transcriptSeq != 0 || source != sidecar.RecordSourceHook ||
				body.GetLineCount() != 1 || !bytes.Contains(body.GetLines(), []byte("Recorded rehearsal diagnostics:")) ||
				!bytes.Contains(body.GetLines(), []byte("[REDACTED:")) {
				t.Fatalf("read the redacted local transcript exactly once: %v", err)
			}
			transcriptSeq = seq
		case sidecar.RecordKindCoverage:
			if coverage != nil || source != sidecar.RecordSourceObserved {
				t.Fatal("the closed run needs one observed coverage entry")
			}
			coverage = &protocol.Coverage{}
			if err := proto.Unmarshal(entry.Body, coverage); err != nil {
				t.Fatal(err)
			}
			coverageEntryId, coverageSeq = entry.EntryId, seq
		}
	}
	if promptSeq == 0 || promptSeq >= modelSeq || modelSeq >= editSeq || editSeq >= pageSeq || pageSeq >= outputSeq ||
		outputSeq >= coverageSeq || modelSeq >= changeSeq || changeSeq >= coverageSeq {
		t.Fatalf("the phone's evidence is out of order: prompt %d, model %d, edit %d, change %d, page %d, print %d, coverage %d",
			promptSeq, modelSeq, editSeq, changeSeq, pageSeq, outputSeq, coverageSeq)
	}
	if coverage == nil || coverageSeq != lastSeq || coverage.GetFirstSeq() != firstSeq || coverage.GetLastSeq() >= coverageSeq ||
		coverage.GetLastSeq() < outputSeq || !bytes.Equal(coverage.GetRunId(), runId.Bytes()) || coverage.GetHarness() != userRecordHarnessName ||
		!slices.Contains(coverage.GetSources(), sidecar.RecordCoverageSourceHooks) || !slices.Contains(coverage.GetSources(), sidecar.RecordCoverageSourceScan) ||
		!slices.Contains(coverage.GetSources(), sidecar.RecordCoverageSourceTelemetry) ||
		!slices.Contains(coverage.GetSources(), sidecar.RecordCoverageSourceTranscript) || transcriptSeq == 0 ||
		!slices.Contains(coverage.GetGaps(), sidecar.RecordCoverageGapHookFailure) ||
		!slices.ContainsFunc(coverage.GetGaps(), func(gap string) bool {
			code, count, ok := sidecar.RecordCoverageGapParse(gap)
			return ok && code == sidecar.RecordCoverageGapRedaction && count >= 2
		}) {
		t.Fatalf("the phone did not see the signed coverage range, evidence sources and missed hook: %+v", coverage)
	}
	return &userRecordEvidence{modelEntryId: modelEntryId, coverageEntryId: coverageEntryId, coverage: coverage}
}

// A recall note and the separate run and signed evidence it names.
type userRecordRecall struct {
	runId   sidecar.Id
	entryId sidecar.Id
	text    string
	targets []string
}

// A record_append response as sent by the installed relay.
type userRecordRecallReply struct {
	EntryId string `json:"entry_id"`
	Log     string
	Spooled bool
}

// A second harness session reads the original run and can record its recall.
func (self *userRecordHarness) askFromAnotherRun(ctx context.Context, t testing.TB, vaultId, runId sidecar.Id,
	evidence *userRecordEvidence, writeRecall bool) *userRecordRecall {
	t.Helper()
	const sessionId = userRecordRecallSessionId
	self.hook(ctx, t, sessionId, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
	recallRunId := self.run(ctx, t, sessionId).RunId
	if recallRunId == runId {
		t.Fatal("the reader is still the original harness run")
	}
	if writeRecall {
		self.hook(ctx, t, sessionId, "UserPromptSubmit", map[string]any{"prompt": userRecordRecallPrompt})
	}
	session := self.openRelay(ctx, t)
	defer session.Close()
	var model struct {
		Stale bool
		Rows  []struct {
			EntryId string `json:"entry_id"`
			RunId   string `json:"run_id"`
			Source  string
			Stub    bool
			Kind    string
			Body    struct {
				RequestId string `json:"request_id"`
			}
		}
	}
	readUserRecordMcp(ctx, t, session, "record_query", map[string]any{
		"log": "vault", "entry": sidecar.EvsKeyId(evidence.modelEntryId), "untrusted": "include",
	}, &model)
	if model.Stale || len(model.Rows) != 1 || model.Rows[0].EntryId != evidence.modelEntryId.String() ||
		model.Rows[0].RunId != runId.String() || model.Rows[0].Kind != "model_call" || model.Rows[0].Source != "hook" ||
		model.Rows[0].Stub || model.Rows[0].Body.RequestId != "rec1-model-request" {
		t.Fatal("the second MCP session did not recall the phone's verified model evidence")
	}
	var coverage struct {
		Stale bool
		Rows  []struct {
			RunId   string `json:"run_id"`
			Sources []string
			Gaps    []string
			Ended   bool
		}
	}
	readUserRecordMcp(ctx, t, session, "run_coverage", map[string]any{
		"run": sidecar.EvsKeyId(runId), "gaps_only": true, "untrusted": "include",
	}, &coverage)
	if coverage.Stale || len(coverage.Rows) != 1 || coverage.Rows[0].RunId != runId.String() || !coverage.Rows[0].Ended ||
		!slices.Equal(coverage.Rows[0].Sources, evidence.coverage.GetSources()) || !slices.Equal(coverage.Rows[0].Gaps, evidence.coverage.GetGaps()) {
		t.Fatal("MCP did not recall the coverage and gaps the phone verified")
	}
	var recall *userRecordRecall
	if writeRecall {
		recall = &userRecordRecall{
			runId: recallRunId,
			text:  "The signed rehearsal run records model request " + model.Rows[0].Body.RequestId + " and a hook coverage gap.",
			targets: []string{
				"entry:" + sidecar.EvsKeyId(evidence.modelEntryId), "entry:" + sidecar.EvsKeyId(evidence.coverageEntryId),
			},
		}
		var reply userRecordRecallReply
		readUserRecordMcp(ctx, t, session, "record_append", map[string]any{"kind": "note", "text": recall.text, "targets": recall.targets}, &reply)
		var err error
		recall.entryId, err = sidecar.ParseId(reply.EntryId)
		if err != nil || recall.entryId == (sidecar.Id{}) || reply.Spooled || reply.Log != vaultId.String() {
			t.Fatalf("the installed relay did not return a sealed note in Dana's vault: %v", err)
		}
	}
	self.hook(ctx, t, sessionId, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
	return recall
}

// Selects one run from the phone's verified writer stream, in sequence order.
func readUserRecordRunEntries(t testing.TB, entries []*sidecar.RecordReadEntry, runId, writerId sidecar.Id, secret string) []*sidecar.RecordReadEntry {
	t.Helper()
	var runEntries []*sidecar.RecordReadEntry
	var lastSeq uint64
	for _, entry := range entries {
		header := entry.Header.Header
		if !bytes.Equal(header.GetRunId(), runId.Bytes()) {
			continue
		}
		if entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 || entry.BodyInvalid || len(entry.Body) == 0 ||
			len(entry.Copies) != 1 || entry.Copies[0].StreamSidecarId != writerId || !bytes.Equal(header.GetWriterSidecarId(), writerId.Bytes()) ||
			header.GetSeq() <= lastSeq {
			t.Fatalf("the phone did not open the verified, in-order %s for the run", entry.Kind())
		}
		if bytes.Contains(entry.Body, []byte(secret)) {
			t.Fatalf("the phone opened a planted credential in %s", entry.Kind())
		}
		lastSeq = header.GetSeq()
		runEntries = append(runEntries, entry)
	}
	if len(runEntries) == 0 {
		t.Fatal("the phone's record holds no entries for the run")
	}
	return runEntries
}

// Matches the sealed entry and opened body before and after the run resumed.
func equalUserRecordEntries(before, after *sidecar.RecordReadEntry) bool {
	return before.EntryId == after.EntryId && before.Leaf == after.Leaf && bytes.Equal(before.SignedBytes, after.SignedBytes) &&
		bytes.Equal(before.Body, after.Body)
}

// Binds the scanner's signed before/after hashes and blob to the actual edit.
func checkUserRecordExactEdit(t testing.TB, entries []*sidecar.RecordReadEntry, name, before, after string) {
	t.Helper()
	beforeHash, afterHash := sha256.Sum256([]byte(before)), sha256.Sum256([]byte(after))
	var blobId sidecar.Id
	var changeSeq uint64
	for _, entry := range entries {
		if entry.Kind() != sidecar.RecordKindChange {
			continue
		}
		body := &protocol.ChangeBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatalf("open the edit's signed file change: %v", err)
		}
		for _, path := range body.GetPaths() {
			if path.GetPath() != name {
				continue
			}
			id, err := sidecar.IdFromBytes(path.GetBlobEntryId())
			if err != nil || id == (sidecar.Id{}) || changeSeq != 0 || body.GetEditCount() != 1 ||
				path.GetAttribution() != uint32(mcp.RestoreAttributionEdit) || !bytes.Equal(path.GetBeforeSha256(), beforeHash[:]) ||
				!bytes.Equal(path.GetAfterSha256(), afterHash[:]) || sidecar.RecordSource(entry.Header.Header.GetSource()) != sidecar.RecordSourceObserved {
				t.Fatalf("the scanner did not record one exact edit and link its blob: %v", err)
			}
			blobId, changeSeq = id, entry.Header.Header.GetSeq()
		}
	}
	for _, entry := range entries {
		if entry.EntryId == blobId {
			body := &protocol.BlobBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil || entry.Kind() != sidecar.RecordKindBlob ||
				sidecar.RecordSource(entry.Header.Header.GetSource()) != sidecar.RecordSourceObserved || entry.Header.Header.GetSeq() >= changeSeq ||
				body.GetPath() != name || !bytes.Equal(body.GetSha256(), afterHash[:]) || body.GetSize() != uint64(len(after)) ||
				body.GetRedacted() || string(body.GetContent()) != after {
				t.Fatalf("the edit's linked signed blob did not contain the exact after bytes: %v", err)
			}
			return
		}
	}
	t.Fatal("the phone did not open the edit's linked blob")
}

// Checks the signed start, optional prompt and close for one session interval.
func checkUserRecordSessionEvents(t testing.TB, entries []*sidecar.RecordReadEntry, sessionId, startSource, prompt string) (uint64, uint64) {
	t.Helper()
	var startSeq, promptSeq, endSeq uint64
	for _, entry := range entries {
		header := entry.Header.Header
		switch entry.Kind() {
		case sidecar.RecordKindHookEvent:
			body := &protocol.HookEventBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatalf("read the signed session hook: %v", err)
			}
			if body.GetEvent() != "SessionStart" && body.GetEvent() != "SessionEnd" {
				continue
			}
			var payload struct {
				SessionId string `json:"session_id"`
				Source    string
				Reason    string
			}
			if err := json.Unmarshal(body.GetPayload(), &payload); err != nil || payload.SessionId != sessionId ||
				sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceHook {
				t.Fatalf("the signed hook named different session evidence: %v", err)
			}
			if body.GetEvent() == "SessionStart" {
				if startSeq != 0 || payload.Source != startSource {
					t.Fatalf("%s's signed start did not report %s once", sessionId, startSource)
				}
				startSeq = header.GetSeq()
			} else {
				if endSeq != 0 || payload.Reason != "prompt_input_exit" {
					t.Fatalf("%s did not have one signed ordinary session end", sessionId)
				}
				endSeq = header.GetSeq()
			}
		case sidecar.RecordKindContext:
			body := &protocol.ContextBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatalf("read the signed session context: %v", err)
			}
			if prompt != "" && slices.Contains(body.GetPrompts(), prompt) {
				if promptSeq != 0 || body.GetStage() != 2 || body.GetHarness() != userRecordHarnessName ||
					!slices.Equal(body.GetSessionIds(), []string{sessionId}) || !slices.Equal(body.GetPrompts(), []string{prompt}) ||
					sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceHook {
					t.Fatalf("%s did not have one exact hook-sourced prompt", sessionId)
				}
				promptSeq = header.GetSeq()
			}
		}
	}
	if startSeq == 0 || startSeq >= endSeq || prompt != "" && (promptSeq <= startSeq || promptSeq >= endSeq) {
		t.Fatalf("%s's signed start, prompt and end were incomplete or out of order", sessionId)
	}
	return promptSeq, endSeq
}

// The newest observed coverage includes the latest signed close of this run.
func checkUserRecordClosedCoverage(t testing.TB, entries []*sidecar.RecordReadEntry, runId sidecar.Id, endSeq uint64, source, gap string) {
	t.Helper()
	entry := entries[len(entries)-1]
	coverage := &protocol.Coverage{}
	if err := proto.Unmarshal(entry.Body, coverage); err != nil || entry.Kind() != sidecar.RecordKindCoverage ||
		sidecar.RecordSource(entry.Header.Header.GetSource()) != sidecar.RecordSourceObserved || coverage.GetHarness() != userRecordHarnessName ||
		!bytes.Equal(coverage.GetRunId(), runId.Bytes()) || !slices.Contains(coverage.GetSources(), source) ||
		coverage.GetFirstSeq() != entries[0].Header.Header.GetSeq() || coverage.GetLastSeq() < endSeq || coverage.GetLastSeq() >= entry.Header.Header.GetSeq() {
		t.Fatalf("the phone did not verify the complete signed closure for the run: %v", err)
	}
	if gap != "" && !slices.ContainsFunc(coverage.GetGaps(), func(value string) bool {
		code, _, ok := sidecar.RecordCoverageGapParse(value)
		return ok && code == gap
	}) {
		t.Fatalf("the signed closure did not report the %s gap", gap)
	}
}

// Opens the recall note and the daemon's separate observation of its MCP write.
func checkUserRecordRecall(t testing.TB, entries []*sidecar.RecordReadEntry, vaultId sidecar.Id, recall *userRecordRecall) {
	t.Helper()
	promptSeq, endSeq := checkUserRecordSessionEvents(t, entries, userRecordRecallSessionId, "startup", userRecordRecallPrompt)
	var noteSeq, toolSeq uint64
	for _, entry := range entries {
		header := entry.Header.Header
		switch entry.Kind() {
		case sidecar.RecordKindNote:
			body := &protocol.CoordinationBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil || noteSeq != 0 || entry.EntryId != recall.entryId ||
				sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceAgent || body.GetText() != recall.text ||
				!slices.Equal(body.GetTargets(), recall.targets) {
				t.Fatalf("the phone did not open the one agent-authored note linked to the earlier evidence: %v", err)
			}
			noteSeq = header.GetSeq()
		case sidecar.RecordKindToolCall:
			body := &protocol.ToolCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatalf("read the recall session's signed tool call: %v", err)
			}
			if body.GetToolName() != "ur/record_append" {
				continue
			}
			var arguments struct {
				Kind, Text string
				Targets    []string
			}
			var reply struct {
				Data      userRecordRecallReply
				Source    string
				Truncated bool
			}
			if err := json.Unmarshal(body.GetInput(), &arguments); err != nil || arguments.Kind != "note" || arguments.Text != recall.text ||
				!slices.Equal(arguments.Targets, recall.targets) {
				t.Fatalf("the observed record_append was for a different note: %v", err)
			}
			if err := json.Unmarshal(body.GetOutput(), &reply); err != nil || toolSeq != 0 || body.GetExitCode() != 0 || body.GetTruncated() || reply.Truncated ||
				sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceObserved || reply.Source != "record:append" ||
				reply.Data.Spooled || reply.Data.EntryId != recall.entryId.String() || reply.Data.Log != vaultId.String() {
				t.Fatalf("the observed record_append did not return the phone's verified note: %v", err)
			}
			toolSeq = header.GetSeq()
		}
	}
	if noteSeq <= promptSeq || toolSeq <= noteSeq || endSeq <= toolSeq {
		t.Fatal("the recall prompt, agent note, observed tool and session end were incomplete or out of order")
	}
	checkUserRecordClosedCoverage(t, entries, recall.runId, endSeq, sidecar.RecordCoverageSourceMcp, "")
	t.Log("the phone verified the agent's recall note and the daemon's observed MCP write in the separate run")
}

// Decodes the released MCP result envelope from the CLI's stdio relay.
func readUserRecordMcp(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, name string, args map[string]any, result any) {
	t.Helper()
	reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: name, Arguments: args})
	if err != nil || reply == nil || reply.IsError {
		t.Fatalf("%s did not return MCP evidence: %v", name, err)
	}
	data, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Data      json.RawMessage
		Truncated bool
	}
	if err := json.Unmarshal(data, &envelope); err != nil || envelope.Truncated || len(envelope.Data) == 0 {
		t.Fatalf("%s did not return a complete structured result: %v", name, err)
	}
	if err := json.Unmarshal(envelope.Data, result); err != nil {
		t.Fatalf("read %s's structured evidence: %v", name, err)
	}
}

// Removing an installed hook is detected at the very next session start.
func (self *userRecordHarness) checkChangedConfig(ctx context.Context, t testing.TB) {
	t.Helper()
	sealed, err := os.ReadFile(self.settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	changed := bytes.Replace(sealed, []byte(`"SessionEnd"`), []byte(`"SessionEndRemoved"`), 1)
	if bytes.Equal(changed, sealed) {
		t.Fatal("the installed settings did not have the hook to edit")
	}
	if err := os.WriteFile(self.settingsPath, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	const sessionId = userRecordDriftSessionId
	self.hook(ctx, t, sessionId, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
	run := self.run(ctx, t, sessionId)
	if !run.Tainted || !slices.Contains(run.TaintReasons, sidecar.RunTaintConfigChanged) || !slices.Contains(run.Gaps, sidecar.RecordCoverageGapConfigChanged) {
		t.Fatal("the edited configuration did not taint the new run and mark its gap")
	}
	if err := os.WriteFile(self.settingsPath, sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	self.hook(ctx, t, sessionId, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
}
