//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

// Dana independently opens the exact successful tool call and its file
// effect from the phone while the external session is still running.
func TestE2eUserBot6(t *testing.T) {
	stock := readUserBot6StockRun(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	testUserBotHarness(t, true, stock)
}

// TestE2eUserBot6HostedRecorded covers the external session recording part of
// BOT-6. Claude completes a locally allowed shell call, and Codex closes with
// its shell request still pending. Dana opens both signed records on her phone.
func TestE2eUserBot6HostedRecorded(t *testing.T) {
	testUserBotHarness(t, false, nil)
}

func testUserBotHarness(t *testing.T, verifyEffect bool, stock *userBot6StockRun) {
	t.Helper()
	requireUserSdkFixture(t)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	shellPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires a POSIX shell")
	}
	var executable string
	if verifyEffect {
		executable = os.Getenv("UR_START3_CLI")
	}
	if executable == "" {
		executable = buildUserGatewayUr(t)
	} else if !filepath.IsAbs(executable) {
		t.Fatal("UR_START3_CLI must be an absolute path")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		privacy := world.T3().Net().Capture()
		authorization := sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, world, privacy, authorization)
		canary := func(label string) string {
			value := privacy.CanaryText(label)
			authorization.Forbid(label, []byte(value))
			return value
		}
		network, err := world.AddNetwork(ctx, "dana-harness", 1, nil)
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
			t.Fatal(err)
		}
		phoneRecord, err := phone.app.Core().Record()
		if err != nil {
			t.Fatal(err)
		}
		reader := phoneRecord.Reader()
		writerId := laptop.Sidecar().Identity().SidecarId

		const policyPath, before, after = "retry-policy.txt", "retry=0\n", "retry=2\n"
		const shell = `printf 'retry=2\n' > retry-policy.txt && printf 'retry policy updated\n'`
		harness := newUserRecordHarness(ctx, t, executable, "", gitPath, laptop)
		privacy.Forbid("Claude's telemetry token", []byte(harness.telemetryToken))
		authorization.Forbid("Claude's telemetry token", []byte(harness.telemetryToken))
		for _, scenario := range []userBotHarnessScenario{
			{harness: userRecordHarnessName, model: "claude-opus-5-5", provider: "anthropic", tool: "Bash", reportedMicroUsd: 120, allow: true},
			{harness: "codex", model: "codex-recorded-model", provider: "openai", tool: "shell"},
		} {
			harness.project = newUserRestoreWorktree(ctx, t, gitPath, map[string]string{policyPath: before})
			var baseCommit string
			if verifyEffect && scenario.allow {
				cmd := harness.cli.command(ctx, gitPath, "rev-parse", "--verify", "HEAD")
				cmd.Dir = harness.project
				output, err := cmd.Output()
				if err != nil || len(bytes.TrimSpace(output)) == 0 {
					t.Fatalf("read the initial worktree commit: %v", err)
				}
				baseCommit = strings.TrimSpace(string(output))
			}
			sessionId := "dana-flaky-test-" + scenario.harness
			prompt := "Fix the flaky retry test. " + canary(sessionId+" prompt")
			scenario.install(ctx, t, harness)
			harness.writeTranscript(t, sessionId, "I will check the retry policy before changing it.")
			scenario.hook(ctx, t, harness, sessionId, "SessionStart", map[string]any{"source": "startup", "model": scenario.model})
			scenario.hook(ctx, t, harness, sessionId, "UserPromptSubmit", map[string]any{"prompt": prompt})
			run := harness.run(ctx, t, sessionId)
			if run.Harness != scenario.harness || run.CoverageMillis != 0 || run.Tainted {
				t.Fatalf("%s did not open a fresh run: harness %s, gaps %v", scenario.harness, run.Harness, run.Gaps)
			}
			requestId := "bot6-model-" + sessionId
			scenario.reportModel(ctx, t, harness, sessionId, requestId)

			var command any = shell
			if scenario.harness == "codex" {
				command = []string{"sh", "-c", shell}
			}
			toolInput := map[string]any{"command": command}
			toolId := sessionId + "-shell"
			tool := map[string]any{"tool_name": scenario.tool, "tool_use_id": toolId, "tool_input": toolInput}
			permission := map[string]any{"tool_name": scenario.tool, "tool_input": toolInput}
			if scenario.harness == "codex" {
				permission["tool_use_id"] = toolId
			}
			scenario.hook(ctx, t, harness, sessionId, "PermissionRequest", permission)
			userRestoreCheckFile(t, harness.project, policyPath, before)
			pending := readUserBotHarnessEvidence(ctx, t, writer, reader, vaultId, writerId, run.RunId)
			scenario.checkPending(t, pending, toolInput, sessionId, requestId, prompt)
			if pending.result != nil || pending.coverage != nil || pending.reason != "" {
				t.Fatalf("%s wrote a tool result or closed the run while its permission was pending", scenario.harness)
			}
			effect := &userBotHarnessEffect{
				runId: run.RunId, sessionId: sessionId, toolId: toolId, toolName: scenario.tool, toolInput: toolInput,
				baseCommit: baseCommit, path: policyPath, before: before, after: after,
			}
			latest := pending
			if verifyEffect {
				checkUserBotHarnessNoEffect(t, pending)
			}
			if scenario.allow && stock.at(userBot6ClaudePending) {
				stock.checkRead(ctx, t, world, phone.app.Core().EvsClient(), vaultId, writerId, pending, sidecar.RecordKindPermission)
			}

			result := "The session closed while waiting for permission on the laptop."
			reason := "exit"
			if scenario.allow {
				// The scripted vendor yields its own local permission decision.
				scenario.hook(ctx, t, harness, sessionId, "PreToolUse", tool)
				cmd := harness.cli.command(ctx, shellPath, "-c", shell)
				cmd.Dir = harness.project
				output, err := cmd.CombinedOutput()
				if err != nil || string(output) != "retry policy updated\n" {
					t.Fatalf("run the locally allowed shell call: %v", err)
				}
				tool["tool_response"] = string(output)
				scenario.hook(ctx, t, harness, sessionId, "PostToolUse", tool)
				userRestoreCheckFile(t, harness.project, policyPath, after)
				if verifyEffect {
					effect.output = string(output)
					latest = readUserBotHarnessEvidence(ctx, t, writer, reader, vaultId, writerId, run.RunId)
					checkUserBotHarnessPrefix(t, pending, latest)
					if latest.coverage != nil || latest.reason != "" {
						t.Fatal("the successful tool did not remain in the already-open session")
					}
					checkUserBotHarnessEffect(t, latest, effect)
					t.Log("the phone verified the live session's exact tool result and linked shell-attributed file bytes")
					if stock.at(userBot6ClaudeLiveResult) {
						stock.checkRead(ctx, t, world, phone.app.Core().EvsClient(), vaultId, writerId, latest,
							sidecar.RecordKindToolCall, sidecar.RecordKindChange, sidecar.RecordKindBlob)
					}
				}
				result, reason = "I updated the retry policy.", "prompt_input_exit"
			}
			result += " " + canary(sessionId+" result")
			appendUserBotHarnessTranscript(t, harness.transcriptPath(sessionId), result)
			scenario.hook(ctx, t, harness, sessionId, "SessionEnd", map[string]any{"reason": reason})
			if !scenario.allow {
				userRestoreCheckFile(t, harness.project, policyPath, before)
			}
			closed := readUserBotHarnessEvidence(ctx, t, writer, reader, vaultId, writerId, run.RunId)
			scenario.checkPending(t, closed, toolInput, sessionId, requestId, prompt)
			if closed.coverage == nil || closed.coverage.GetHarness() != scenario.harness ||
				!slices.Contains(closed.coverage.GetSources(), sidecar.RecordCoverageSourceHooks) ||
				!slices.Contains(closed.coverage.GetSources(), sidecar.RecordCoverageSourceTranscript) ||
				(scenario.harness == userRecordHarnessName) != slices.Contains(closed.coverage.GetSources(), sidecar.RecordCoverageSourceTelemetry) ||
				closed.reason != reason || !bytes.Contains(closed.transcript, []byte(result)) {
				t.Fatalf("%s's signed closure is missing its coverage, reason or transcript", scenario.harness)
			}
			if scenario.allow && (closed.result == nil || closed.result.GetToolUseId() != toolId ||
				!bytes.Contains(closed.result.GetOutput(), []byte("retry policy updated"))) || !scenario.allow && closed.result != nil {
				t.Fatalf("%s's signed tool result disagrees with the local permission outcome", scenario.harness)
			}
			if verifyEffect {
				checkUserBotHarnessPrefix(t, latest, closed)
				if scenario.allow {
					checkUserBotHarnessEffect(t, closed, effect)
				} else {
					checkUserBotHarnessNoEffect(t, closed)
					t.Log("the phone verified the waiting session closed without a tool result or file change")
					if stock.at(userBot6CodexClosedPending) {
						stock.checkRead(ctx, t, world, phone.app.Core().EvsClient(), vaultId, writerId, closed,
							sidecar.RecordKindPermission, sidecar.RecordKindCoverage)
					}
				}
			}
			t.Logf("%s: verified a named external model, pending shell permission, and closure on the phone", scenario.harness)
		}

		stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, capture := range []*sidecartest.PrivacyCapture{privacy, authorization} {
			for _, finding := range capture.Scan() {
				t.Errorf("the privacy scan found %s in %s as %s", finding.Needle, finding.Class, finding.Form)
			}
		}
		objects, keys, rows := stores.Counts()
		if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 || authorization.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
			t.Fatalf("scan hosted capture: %d objects, %d Redis keys, %d rows, errors %v", objects, keys, rows, stores.Errors())
		}
		t.Logf("scanned %d hosted objects, %d Redis keys and %d Postgres rows", objects, keys, rows)
		if stock != nil {
			stock.finish(t, world)
		}
	})
}

const (
	userBot6ClaudePending      = "Claude waiting for shell permission"
	userBot6ClaudeLiveResult   = "Claude live shell result and linked file bytes"
	userBot6CodexClosedPending = "Codex closed with shell permission still pending"
)

type userBot6StockRun struct {
	seed       string
	checkpoint string
	chaos      bool
	read       bool
	faults     int
	completed  bool
}

func readUserBot6StockRun(t testing.TB) *userBot6StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "recorded-harnesses" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("BOT-6 requires the recorded-harnesses stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	checkpoints := [...]string{userBot6ClaudePending, userBot6ClaudeLiveResult, userBot6CodexClosedPending}
	return &userBot6StockRun{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

func (stock *userBot6StockRun) at(checkpoint string) bool {
	return stock != nil && stock.checkpoint == checkpoint
}

// The phone takes fresh reads of the same signed files it verified through its
// Record reader, using the existing enrolled EVS client and writer stream.
func (stock *userBot6StockRun) checkRead(ctx context.Context, t testing.TB, world *World, client *sidecar.EvsClient,
	vaultId, writerId sidecar.Id, evidence *userBotHarnessEvidence, kinds ...sidecar.RecordKind) {
	t.Helper()
	block := world.Block(WorldBlockEvs)
	if stock.read || client == nil || block == nil || block.RunCount() != 1 {
		t.Fatal("BOT-6 requires the enrolled phone and one selected checkpoint on the original private EVS run")
	}
	repo := client.Repo(vaultId)
	type signedFile struct {
		args sidecar.EvsReadArgs
		info *sidecar.EvsFileInfo
		body []byte
	}
	files := make([]signedFile, 0, len(kinds))
	for _, kind := range kinds {
		index := slices.IndexFunc(evidence.entries, func(entry *sidecar.RecordReadEntry) bool { return entry.Kind() == kind })
		if index < 0 {
			t.Fatalf("the phone did not verify a signed %s at %s", kind, stock.checkpoint)
		}
		entry := evidence.entries[index]
		source := entry.Copies[0]
		if source.StreamSidecarId != writerId || source.Path == "" || source.Version == 0 {
			t.Fatalf("the phone did not verify the original writer stream for %s", kind)
		}
		args := sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(writerId), Path: source.Path, Fresh: true}
		var body bytes.Buffer
		info, err := repo.ReadHead(ctx, &args, &body)
		if err != nil || info == nil || info.Path != source.Path || info.CommitVersion != source.Version ||
			info.Version == 0 || info.RefId == (sidecar.Id{}) || info.PushId == (sidecar.Id{}) || info.SignerSidecarId != writerId {
			t.Fatalf("the phone could not read the original signed EVS file for %s: %v", kind, err)
		}
		var header bridge.Signed
		if err := proto.Unmarshal(entry.SignedBytes, &header); err != nil {
			t.Fatalf("decode the phone's verified %s signature: %v", kind, err)
		}
		var stored protocol.RecordEntry
		if err := proto.Unmarshal(body.Bytes(), &stored); err != nil || len(header.GetSignature()) == 0 ||
			!proto.Equal(stored.GetHeader(), &header) || sidecar.RecordLeafHash(stored.GetHeader().GetBody()) != entry.Leaf ||
			len(stored.GetSealedBody()) == 0 {
			t.Fatalf("the phone did not read the same signed %s record and its sealed body: %v", kind, err)
		}
		args.Version = info.Version
		files = append(files, signedFile{args: args, info: info, body: body.Bytes()})
	}
	if !stock.chaos {
		stock.read = true
		t.Logf("BOT-6 phone verified the original signed records at %s", stock.checkpoint)
		return
	}

	read := func(file signedFile) (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := repo.ReadVersion(window, &file.args, &body)
		return info, body.Bytes(), err
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the private EVS block at %s: %v", stock.checkpoint, err)
	}
	info, body, err := read(files[0])
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(body) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the phone did not observe a retryable EVS 503 with zero record bytes at %s: %v", stock.checkpoint, err)
	}
	if _, available := block.Status(); available || block.RunCount() != 1 {
		t.Fatal("the private EVS block did not stay stopped through the phone's read")
	}
	t.Logf("BOT-6 phone observed a retryable EVS 503 with zero record bytes at %s", stock.checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the private EVS block on its existing stores: %v", err)
	}
	if block.RunCount() != 2 {
		t.Fatal("the private EVS block did not start exactly one new run")
	}
	for _, file := range files {
		info, body, err := read(file)
		before := file.info
		if err != nil || info == nil || info.Path != before.Path || info.RefId != before.RefId || info.Version != before.Version ||
			info.CommitVersion != before.CommitVersion || info.PushId != before.PushId || info.SignerSidecarId != before.SignerSidecarId ||
			info.GitOid != before.GitOid || !bytes.Equal(body, file.body) {
			t.Fatalf("the phone did not recover the same signed %s record after EVS restarted at %s: %v", file.args.Path, stock.checkpoint, err)
		}
	}
	stock.read = true
	stock.faults++
	t.Logf("BOT-6 phone recovered the same signed records at %s", stock.checkpoint)
}

func (stock *userBot6StockRun) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if stock.chaos {
		wantFaults = 1
	}
	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if !stock.read || stock.faults != wantFaults || evs == nil || evs.RunCount() != 1+wantFaults || gkm == nil || gkm.RunCount() != 1 {
		t.Fatalf("BOT-6 selected read completed=%t, verified EVS outages=%d, wanted %d and the original GKM run", stock.read, stock.faults, wantFaults)
	}
	stock.completed = true
}

func (stock *userBot6StockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !stock.completed {
		t.Fatal("BOT-6 did not complete both recorded harness journeys")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"BOT-6","leg":"stack","variant":"recorded-harnesses","seed":%q,"chaos":%t,"faults":%d}`,
		stock.seed, stock.chaos, stock.faults)
}

// appendUserBotHarnessTranscript preserves the transcript offset held by the ingester.
func appendUserBotHarnessTranscript(t testing.TB, path, result string) {
	t.Helper()
	transcript, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	err = json.NewEncoder(transcript).Encode(map[string]any{"type": "assistant", "message": map[string]string{"role": "assistant", "content": result}})
	closeErr := transcript.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("append the vendor's transcript result: write %v, close %v", err, closeErr)
	}
}

// userBotHarnessScenario supplies the reported fields of one installed vendor.
type userBotHarnessScenario struct {
	harness          string
	model            string
	provider         string
	tool             string
	reportedMicroUsd uint64
	allow            bool
}

// install keeps the person's model settings and loads the installed hook argv.
func (self userBotHarnessScenario) install(ctx context.Context, t testing.TB, harness *userRecordHarness) {
	t.Helper()
	if self.harness == userRecordHarnessName {
		harness.install(ctx, t)
		return
	}
	const personal = "model = \"personal-codex-model\"\n"
	directory := filepath.Join(harness.cli.home, ".codex")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(directory, "config.toml")
	if err := os.WriteFile(configPath, []byte(personal), 0o600); err != nil {
		t.Fatal(err)
	}
	harness.cli.confirm(t, ctx, "write these changes", "install-harness", self.harness, "--agent=dana-retry-codex")
	config, err := os.ReadFile(configPath)
	if err != nil || !bytes.HasPrefix(config, []byte(personal)) ||
		!bytes.Contains(config, []byte("[mcp_servers.ur]\n")) ||
		!bytes.Contains(config, []byte(`approval_mode = "prompt"`)) {
		t.Fatalf("Codex install lost personal settings or the MCP prompt rule: %v", err)
	}
	var hooks struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	data, err := os.ReadFile(filepath.Join(directory, "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &hooks); err != nil {
		t.Fatalf("decode installed Codex hooks: %v", err)
	}
	harness.config.hookCommands = map[string]string{}
	for event, groups := range hooks.Hooks {
		if len(groups) == 1 && len(groups[0].Hooks) == 1 {
			harness.config.hookCommands[event] = groups[0].Hooks[0].Command
		}
	}
}

// hook runs the installed command with one scripted vendor event on stdin.
func (self userBotHarnessScenario) hook(ctx context.Context, t testing.TB, harness *userRecordHarness, sessionId, event string, fields map[string]any) {
	t.Helper()
	if self.harness == userRecordHarnessName {
		harness.hook(ctx, t, sessionId, event, fields)
		return
	}
	argv := strings.Fields(harness.config.hookCommands[event])
	if !slices.Equal(argv, []string{harness.cli.executable, "hook", self.harness, "--instance", harness.cli.instance}) {
		t.Fatalf("%s does not name its installed command: %s", self.harness, event)
	}
	payload := map[string]any{"session_id": sessionId, "cwd": harness.project, "hook_event_name": event,
		"transcript_path": harness.transcriptPath(sessionId), "permission_mode": "default"}
	for name, value := range fields {
		payload[name] = value
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	cmd := harness.cli.command(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Stdin = harness.project, bytes.NewReader(data)
	if output, err := cmd.CombinedOutput(); err != nil || len(output) != 0 {
		t.Fatalf("%s's %s hook did not finish silently: %v (%d output bytes)", self.harness, event, err, len(output))
	}
}

// reportModel uses the vendor's existing usage source for the named session.
func (self userBotHarnessScenario) reportModel(ctx context.Context, t testing.TB, harness *userRecordHarness, sessionId, requestId string) {
	t.Helper()
	if self.harness == "codex" {
		self.hook(ctx, t, harness, sessionId, "PostModelRequest", map[string]any{
			"model": self.model, "provider": self.provider, "request_id": requestId, "duration_ms": 19,
			"usage": map[string]any{"input_tokens": 13, "output_tokens": 8},
		})
		return
	}
	body := fmt.Sprintf(`{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":%q}}]},`+
		`"scopeLogs":[{"logRecords":[{"attributes":[{"key":"event.name","value":{"stringValue":"api_request"}},`+
		`{"key":"session.id","value":{"stringValue":%q}},{"key":"model","value":{"stringValue":%q}},`+
		`{"key":"gen_ai.provider.name","value":{"stringValue":%q}},{"key":"request_id","value":{"stringValue":%q}},`+
		`{"key":"input_tokens","value":{"intValue":"13"}},{"key":"output_tokens","value":{"intValue":"8"}},`+
		`{"key":"cost_usd","value":{"doubleValue":%f}}]}]}]}]}`,
		self.harness, sessionId, self.model, self.provider, requestId, float64(self.reportedMicroUsd)/1_000_000)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, harness.telemetry.URL+"/v1/logs", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+harness.telemetryToken)
	request.Header.Set("Content-Type", "application/json")
	response, err := harness.telemetry.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	io.Copy(io.Discard, response.Body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("Claude's model report returned HTTP %d", response.StatusCode)
	}
}

// userBotHarnessEvidence describes the verified entries for one session.
type userBotHarnessEvidence struct {
	entries    []*sidecar.RecordReadEntry
	contexts   []*protocol.ContextBody
	model      *protocol.ModelCallBody
	permission *protocol.PermissionBody
	result     *protocol.ToolCallBody
	coverage   *protocol.Coverage
	reason     string
	transcript []byte
}

// readUserBotHarnessEvidence flushes the laptop and reads only the phone's copy.
func readUserBotHarnessEvidence(ctx context.Context, t testing.TB, writer *sidecar.SidecarRecord, reader *sidecar.RecordReader,
	vaultId, writerId, runId sidecar.Id) *userBotHarnessEvidence {
	t.Helper()
	if err := writer.Flush(ctx); err != nil {
		t.Fatalf("flush the laptop's external session evidence: %v", err)
	}
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("read the external session on the phone: %v", err)
	}
	evidence := &userBotHarnessEvidence{}
	for _, entry := range reader.Entries(vaultId) {
		header := entry.Header.Header
		if !bytes.Equal(header.GetRunId(), runId.Bytes()) {
			continue
		}
		if entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 || entry.BodyInvalid || len(entry.Copies) != 1 ||
			entry.Copies[0].StreamSidecarId != writerId || !bytes.Equal(header.GetWriterSidecarId(), writerId.Bytes()) {
			t.Fatalf("the phone could not verify %s from Dana's laptop", entry.Kind())
		}
		evidence.entries = append(evidence.entries, entry)
		decode := func(body proto.Message) {
			t.Helper()
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatalf("read signed %s: %v", entry.Kind(), err)
			}
		}
		switch entry.Kind() {
		case sidecar.RecordKindContext:
			body := &protocol.ContextBody{}
			decode(body)
			evidence.contexts = append(evidence.contexts, body)
		case sidecar.RecordKindModelCall:
			if evidence.model != nil || sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceHook {
				t.Fatal("the external model call has duplicate or incorrect attribution")
			}
			evidence.model = &protocol.ModelCallBody{}
			decode(evidence.model)
		case sidecar.RecordKindPermission:
			if evidence.permission != nil || sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceHook {
				t.Fatal("the external permission has duplicate or incorrect attribution")
			}
			evidence.permission = &protocol.PermissionBody{}
			decode(evidence.permission)
		case sidecar.RecordKindToolCall:
			if evidence.result != nil {
				t.Fatal("the external shell call was recorded more than once")
			}
			evidence.result = &protocol.ToolCallBody{}
			decode(evidence.result)
		case sidecar.RecordKindCoverage:
			evidence.coverage = &protocol.Coverage{}
			decode(evidence.coverage)
		case sidecar.RecordKindHookEvent:
			body := &protocol.HookEventBody{}
			decode(body)
			if body.GetEvent() == "SessionEnd" {
				var payload struct {
					Reason string `json:"reason"`
				}
				if err := json.Unmarshal(body.GetPayload(), &payload); err != nil {
					t.Fatalf("read the external session end: %v", err)
				}
				evidence.reason = payload.Reason
			}
		case sidecar.RecordKindTranscript:
			body := &protocol.TranscriptBody{}
			decode(body)
			evidence.transcript = append(evidence.transcript, body.GetLines()...)
		}
	}
	return evidence
}

type userBotHarnessEffect struct {
	runId                       sidecar.Id
	sessionId, toolId, toolName string
	toolInput                   map[string]any
	output, baseCommit, path    string
	before, after               string
}

// The signed waiting snapshot contains no local execution or brokered cost.
func checkUserBotHarnessNoEffect(t testing.TB, evidence *userBotHarnessEvidence) {
	t.Helper()
	for _, entry := range evidence.entries {
		switch entry.Kind() {
		case sidecar.RecordKindToolCall, sidecar.RecordKindChange, sidecar.RecordKindBlob, sidecar.RecordKindCost:
			t.Fatalf("the waiting external tool had a signed %s entry", entry.Kind())
		}
	}
}

// The phone keeps the same signed entries and committed bodies at each cut.
func checkUserBotHarnessPrefix(t testing.TB, earlier, later *userBotHarnessEvidence) {
	t.Helper()
	for _, before := range earlier.entries {
		idx := slices.IndexFunc(later.entries, func(after *sidecar.RecordReadEntry) bool { return after.EntryId == before.EntryId })
		if idx < 0 || !bytes.Equal(later.entries[idx].SignedBytes, before.SignedBytes) || !bytes.Equal(later.entries[idx].Body, before.Body) {
			t.Fatal("the phone lost or changed an earlier signed session entry")
		}
	}
}

// Reopens the tool action from the same laptop run and the observer's exact
// worktree delta. Sequence is taken from the verified writer stream.
func checkUserBotHarnessEffect(t testing.TB, evidence *userBotHarnessEvidence, expected *userBotHarnessEffect) {
	t.Helper()
	args, err := json.Marshal(expected.toolInput)
	if err != nil {
		t.Fatal(err)
	}
	args, err = sidecar.CanonicalJson(args)
	if err != nil {
		t.Fatal(err)
	}
	argsSha256 := sha256.Sum256(args)
	actionId, err := sidecar.RecordToolActionId(expected.runId, expected.toolId)
	if err != nil {
		t.Fatal(err)
	}
	var permissionSeq, preToolSeq, toolSeq, changeSeq, blobSeq uint64
	change := &protocol.ChangeBody{}
	blob := &protocol.BlobBody{}
	var blobId sidecar.Id
	for _, entry := range evidence.entries {
		header := entry.Header.Header
		seq, source := header.GetSeq(), sidecar.RecordSource(header.GetSource())
		switch entry.Kind() {
		case sidecar.RecordKindPermission:
			permissionSeq = seq
		case sidecar.RecordKindHookEvent:
			hook := &protocol.HookEventBody{}
			if err := proto.Unmarshal(entry.Body, hook); err != nil {
				t.Fatalf("read the signed external hook: %v", err)
			}
			if hook.GetEvent() != "PreToolUse" {
				continue
			}
			var payload struct {
				SessionId string `json:"session_id"`
				ToolId    string `json:"tool_use_id"`
				ToolName  string `json:"tool_name"`
			}
			if err := json.Unmarshal(hook.GetPayload(), &payload); err != nil || preToolSeq != 0 || source != sidecar.RecordSourceHook ||
				payload.SessionId != expected.sessionId || payload.ToolId != expected.toolId || payload.ToolName != expected.toolName ||
				!bytes.Equal(hook.GetArgumentsSha256(), argsSha256[:]) {
				t.Fatalf("the signed tool start did not match the waiting request: %v", err)
			}
			preToolSeq = seq
		case sidecar.RecordKindToolCall:
			if toolSeq != 0 || source != sidecar.RecordSourceHook || !bytes.Equal(header.GetActionId(), actionId[:]) {
				t.Fatal("the signed tool result lost its unique run and tool action ID")
			}
			toolSeq = seq
		case sidecar.RecordKindChange:
			if err := proto.Unmarshal(entry.Body, change); err != nil || changeSeq != 0 || source != sidecar.RecordSourceObserved {
				t.Fatalf("read one observed signed worktree change: %v", err)
			}
			changeSeq = seq
		case sidecar.RecordKindBlob:
			if err := proto.Unmarshal(entry.Body, blob); err != nil || blobSeq != 0 || source != sidecar.RecordSourceObserved {
				t.Fatalf("read one observed signed file body: %v", err)
			}
			blobSeq, blobId = seq, entry.EntryId
		case sidecar.RecordKindCost:
			t.Fatal("the external tool and model produced a brokered cost entry")
		}
	}
	if permissionSeq == 0 || permissionSeq >= preToolSeq || preToolSeq >= toolSeq || toolSeq >= blobSeq || blobSeq >= changeSeq {
		t.Fatal("the signed permission, start, tool result, file bytes and observed change are incomplete or out of order")
	}
	result := evidence.result
	if result == nil || result.GetToolName() != expected.toolName || result.GetToolUseId() != expected.toolId || result.GetToolClass() != 1 || result.GetTruncated() {
		t.Fatal("the phone did not verify the exact successful shell call")
	}
	input, err := sidecar.CanonicalJson(result.GetInput())
	if err != nil || !bytes.Equal(input, args) {
		t.Fatalf("the signed tool input differed from the waiting request: %v", err)
	}
	var output string
	if err := json.Unmarshal(result.GetOutput(), &output); err != nil || output != expected.output {
		t.Fatalf("the signed tool output differed from the local process: %v", err)
	}
	if change.GetBaseCommit() != expected.baseCommit || len(change.GetCommits()) != 0 || change.GetPathCount() != 1 || len(change.GetPaths()) != 1 ||
		change.GetShellCount() != 1 || change.GetEditCount() != 0 || change.GetForeignCount() != 0 {
		t.Fatal("the signed delta did not contain one shell-attributed file change against the original commit")
	}
	beforeSha256, afterSha256 := sha256.Sum256([]byte(expected.before)), sha256.Sum256([]byte(expected.after))
	path := change.GetPaths()[0]
	if path.GetPath() != expected.path || path.GetAttribution() != uint32(mcp.RestoreAttributionShell) ||
		!bytes.Equal(path.GetBeforeSha256(), beforeSha256[:]) || !bytes.Equal(path.GetAfterSha256(), afterSha256[:]) ||
		!bytes.Equal(path.GetBlobEntryId(), blobId[:]) || blob.GetPath() != expected.path || blob.GetRedacted() ||
		blob.GetSize() != uint64(len(expected.after)) || !bytes.Equal(blob.GetSha256(), afterSha256[:]) || string(blob.GetContent()) != expected.after {
		t.Fatal("the signed change and linked file body did not match the worktree's before and after bytes")
	}
}

// checkPending checks the exact external request and the signed, unbrokered usage.
func (self userBotHarnessScenario) checkPending(t testing.TB, evidence *userBotHarnessEvidence, toolInput map[string]any, sessionId, requestId, prompt string) {
	t.Helper()
	data, err := json.Marshal(toolInput)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := sidecar.CanonicalJson(data)
	if err != nil {
		t.Fatal(err)
	}
	arguments := sha256.Sum256(canonical)
	// PermissionBody uses 1 for asked, 0 for no decider and 1 for shell.
	permission := evidence.permission
	if permission == nil || permission.GetDecision() != 1 || permission.GetDecidedBy() != 0 || permission.GetToolClass() != 1 ||
		permission.GetPermissionMode() != "default" || permission.GetToolName() != self.tool || !bytes.Equal(permission.GetArgumentsSha256(), arguments[:]) {
		t.Fatalf("%s's phone record does not match the pending shell permission", self.harness)
	}
	model := evidence.model
	if model == nil || model.GetModel() != self.model || model.GetProvider() != self.provider || model.GetRequestId() != requestId ||
		model.GetInputTokens() != 13 || model.GetOutputTokens() != 8 || model.GetRoute() != "" || model.GetCatalogVersion() != 0 ||
		model.GetReportedMicroUsd() != self.reportedMicroUsd {
		t.Fatalf("%s's phone record does not match the external model usage", self.harness)
	}
	if !slices.ContainsFunc(evidence.contexts, func(body *protocol.ContextBody) bool {
		return body.GetHarness() == self.harness && body.GetModel() == self.model &&
			slices.Contains(body.GetSessionIds(), sessionId) && slices.Contains(body.GetPrompts(), prompt)
	}) {
		t.Fatalf("%s's phone record did not bind the prompt to the named session and model", self.harness)
	}
}
