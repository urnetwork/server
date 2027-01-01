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
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

// TestE2eUserBot6HostedRecorded covers the external session recording part of
// BOT-6. Claude completes a locally allowed shell call, and Codex closes with
// its shell request still pending. Dana opens both signed records on her phone.
func TestE2eUserBot6HostedRecorded(t *testing.T) {
	const afterClaude, afterCodex = "after Claude's session closed", "after Codex's session closed"
	schedule := readUserBotSchedule(t, "BOT-6", []string{"recorded-harnesses"}, []string{afterClaude, afterCodex})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "BOT-6", nil)
	closing.leaveOut("the case reads each session's one call, its one result and the one file it changed (checkUserBotHarnessEffect)", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case reads each session's signed entries on the phone, entry by entry, as each step ends (readUserBotHarnessEvidence)", sidecartest.CaseCheckRecord)
	requireUserSdkFixture(t)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	shellPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires a POSIX shell")
	}
	executable := buildUserGatewayUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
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
			closing.Plant(closing.currentCapture(), label, value)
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
		// ur holds each hook to its own bound and says when the daemon missed it, which fails the hook here; how fast this
		// host starts ur is REC-1's to time
		harness.startAllowance = userRecordHarnessStart
		privacy.Forbid("Claude's telemetry token", []byte(harness.telemetryToken))
		authorization.Forbid("Claude's telemetry token", []byte(harness.telemetryToken))
		for _, scenario := range []userBotHarnessScenario{
			{harness: userRecordHarnessName, model: "claude-opus-5-5", provider: "anthropic", tool: "Bash", reportedMicroUsd: 120, allow: true},
			{harness: "codex", model: "codex-recorded-model", provider: "openai", tool: "shell"},
		} {
			harness.project = newUserRestoreWorktree(ctx, t, gitPath, map[string]string{policyPath: before})
			var baseCommit string
			if scenario.allow {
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
			checkUserBotHarnessNoEffect(t, pending)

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
				effect.output = string(output)
				latest = readUserBotHarnessEvidence(ctx, t, writer, reader, vaultId, writerId, run.RunId)
				checkUserBotHarnessPrefix(t, pending, latest)
				if latest.coverage != nil || latest.reason != "" {
					t.Fatal("the successful tool did not remain in the already-open session")
				}
				checkUserBotHarnessEffect(t, latest, effect)
				t.Log("the phone verified the live session's exact tool result and linked shell-attributed file bytes")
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
			checkUserBotHarnessPrefix(t, latest, closed)
			if scenario.allow {
				checkUserBotHarnessEffect(t, closed, effect)
			} else {
				checkUserBotHarnessNoEffect(t, closed)
				t.Log("the phone verified the waiting session closed without a tool result or file change")
			}
			phoneView := &strings.Builder{}
			for _, entry := range closed.entries {
				fmt.Fprintf(phoneView, "%s\n%s\n", entry.Kind(), entry.Body)
			}
			showUserBotOutput(closing, "phone", "the record of "+sessionId, phoneView.String(), prompt, result)
			t.Logf("%s: verified a named external model, pending shell permission, and closure on the phone", scenario.harness)
			checkpoint := afterCodex
			if scenario.allow {
				checkpoint = afterClaude
			}
			schedule.at(ctx, t, world, checkpoint, func(ctx context.Context) (string, error) {
				if err := reader.Sync(ctx, vaultId); err != nil {
					return "", err
				}
				read := []string{}
				for _, entry := range reader.Entries(vaultId) {
					if bytes.Equal(entry.Header.Header.GetRunId(), run.RunId.Bytes()) {
						read = append(read, entry.EntryId.String())
					}
				}
				return strings.Join(read, " "), nil
			})
		}
		schedule.finish(t)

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
		closing.transferLedger(network.T3Network).DrawsAtLeast(sidecar.QuotaMeterEvs+" "+network.Name, network.Name, 1)
		closing.finish(ctx, t)
		t.Logf("scanned %d hosted objects, %d Redis keys and %d Postgres rows", objects, keys, rows)
	})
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
	harness.cli.confirm(t, ctx, "write these changes", "install", self.harness, "--agent=dana-retry-codex")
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
	output, err := cmd.CombinedOutput()
	if err == nil && event == "SessionStart" && userRecordSessionContext(output, fields["source"]) {
		return
	}
	if err != nil || len(output) != 0 {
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
	if err := flushCaseRecord(ctx, writer); err != nil {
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
