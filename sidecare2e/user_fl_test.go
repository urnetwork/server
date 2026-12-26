//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FL uses isolated member vaults and recorded peers. The CLI points at a
// fixture instance. No tool, credential or task goes to an external harness.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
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
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance"
)

// Both devices have a current key to the same private vault and to the
// registered agent's inbox. The phone performs all personal preference edits.
type userFlWorld struct {
	phone   *sidecart3.T3Device
	laptop  *sidecart3.T3Device
	app     *sdk.Sidecar
	peer    *sidecar.RecordedFloorSession
	vaultId sidecar.Id
}

// The test client is a person on the private control socket, never an
// ancestor of an installed agent. MCP uses a separate, untrusted connection.
func userFlRunMethods() []*sidecar.DaemonMethod {
	return sidecar.DaemonRunsMethods(&sidecar.DaemonAgentsBackends{
		UnderHarness: func(context.Context, *sidecar.DaemonCall) bool { return false },
	})
}

func withUserFlWorld(t *testing.T, run func(testing.TB, context.Context, *userFlWorld)) {
	t.Helper()
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 600
		settings.ProSidecarLimits["config_bases_per_min"] = 600
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-floor", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		phone, laptop := network.Owner(), network.Clients[1]
		person := userBotAgentsClient(t, phone)
		host := userBotAgentsClient(t, laptop)
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		me, err := person.RegisterMe(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, me.AgentsRepoId, me.InboxRepoId)
		registration, err := host.Register(ctx, &sidecar.AgentRegisterArgs{Name: "floor-review", Harness: "claude", Model: "claude-opus-5-5"})
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, registration.InboxRepoId)
		peer, err := sidecar.NewRecordedFloorSessionForTest(phone.Sidecar(), laptop.Sidecar(), registration)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := peer.Close(ctx); err != nil {
				t.Errorf("withdraw the private recording: %v", err)
			}
		}()
		methods := append(sidecar.DaemonInferMethods(nil), userFlRunMethods()...)
		app := net6SdkApp(t, ctx, phone.Sidecar(), methods)
		run(t, ctx, &userFlWorld{phone: phone, laptop: laptop, app: app, peer: peer, vaultId: vaultId})
	})
}

// Read the signed change at both devices before interpreting any of their replies.
func (self *userFlWorld) teeOnly(t testing.TB, ctx context.Context, on bool) {
	t.Helper()
	change, err := json.Marshal(sidecar.InferModelsChange{TeeOnly: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err := self.app.Models().SetSettings(string(change)); err != nil {
		t.Fatal(err)
	}
	var want sidecar.ComputeModelRule
	if on {
		want = sidecar.ComputeModelRuleTeeOnly
	}
	for _, device := range []*sidecart3.T3Device{self.phone, self.laptop} {
		running := device.Sidecar()
		got, err := running.McpModelFloor(ctx, running.Identity().NetworkId)
		if err != nil || got != want {
			t.Fatalf("%s read rule %q, want %q: %v", device.Name, got, want, err)
		}
	}
}

// A denial must come from the selected policy. A missing session, a stale
// handle or a generic error cannot satisfy the assertion.
func userFlRefusal(t testing.TB, err error, rule sidecar.ComputeModelRule, why string) {
	t.Helper()
	var refusal *sidecar.ComputeModelRefusedError
	if !errors.As(err, &refusal) || refusal.Rule != rule || !strings.Contains(err.Error(), "model_refused") || !strings.Contains(err.Error(), why) {
		t.Fatalf("expected a %s refusal naming %q, got %v", rule, why, err)
	}
}

// The app and the real CLI refuse before matching or opening a task. A
// recorded offer remains explainable in Show all and cannot become a pick.
func TestE2eUserFl1(t *testing.T) {
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	withUserFlWorld(t, func(t testing.TB, ctx context.Context, world *userFlWorld) {
		cli := newUserModelPolicyCli(t, ctx, executable, world.phone.Sidecar(), userFlRunMethods()...)
		world.teeOnly(t, ctx, true)
		hidden, err := world.peer.Picker(ctx, false)
		if err != nil || len(hidden.Rows) != 0 {
			t.Fatalf("blocked session appeared in the picker: %v", err)
		}
		shown, err := world.peer.Picker(ctx, true)
		if err != nil || len(shown.Rows) != 1 || shown.Rows[0].Disabled != "TEE only is on" || !strings.Contains(shown.Rows[0].Name, "Opus 5.5") {
			t.Fatalf("Show all lost the policy reason: %v", err)
		}
		runs := world.app.HarnessRuns()
		before, err := runs.List()
		if err != nil || before != "[]" {
			t.Fatalf("unexpected initial runs %q: %v", before, err)
		}
		const canary = "private task 61942"
		relay, _, _, closeRelay := userEnc3Mcp(ctx, t, world.phone, "claude")
		defer closeRelay()
		userFlBlockedTool(t, ctx, relay, "harness_run", map[string]any{"model": "harness/claude/claude-opus-5-5", "task": canary, "effort": "max"}, "TEE only", canary)
		for _, model := range []string{"harness/claude/claude-opus-5-5", "harness/codex/recorded", "opus 5.5"} {
			raw, err := json.Marshal(&sidecar.AttachedTaskInput{Model: model, Task: canary, Effort: "max"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = world.phone.Sidecar().AttachedRunAsPerson(ctx, "runs.start", raw)
			userFlRefusal(t, err, sidecar.ComputeModelRuleTeeOnly, "TEE only")
			result, err := runs.Start(string(raw))
			if err == nil || result != "" || !strings.Contains(err.Error(), "model_refused") || strings.Contains(err.Error(), canary) {
				t.Fatalf("SDK task was not safely refused: %v", err)
			}
		}
		output, err := cli.command(ctx, executable, "run", "--model=opus 5.5", "--effort=max", canary).CombinedOutput()
		if err == nil || !strings.Contains(string(output), "TEE only") || !strings.Contains(string(output), "model_refused") || strings.Contains(string(output), canary) {
			t.Fatalf("terminal task refusal: %q, %v", output, err)
		}
		after, err := runs.List()
		if err != nil || after != before {
			t.Fatalf("a blocked attempt changed run history: %v", err)
		}
		world.teeOnly(t, ctx, false)
		offered, err := world.peer.Picker(ctx, false)
		if err != nil || len(offered.Rows) != 1 || offered.Rows[0].Disabled != "" || !offered.Rows[0].WholeTask || offered.Rows[0].Worker.Attached.Disclosure.Acknowledged {
			t.Fatalf("the task did not return to separate review: %v", err)
		}
	})
}

// An administrative policy is read from the member's actually installed
// head. Policy checks apply even when the requested session no longer exists.
func TestE2eUserFl2(t *testing.T) {
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		team, ana, member := newUserModelPolicyTeam(t, ctx, world)
		running := member.Sidecar()
		search := func(model string) error {
			data, err := json.Marshal(map[string]string{"model": model})
			if err != nil {
				t.Fatal(err)
			}
			_, err = running.AttachedRunAsPerson(ctx, "runs.offers", data)
			return err
		}
		const claude = "harness/claude/claude-opus-5-5"
		const codex = "harness/codex/recorded"
		saveUserModelPolicy(t, ctx, team, ana, sidecar.ComputeLabelAp, "*")
		userFlRefusal(t, search(claude), sidecar.ComputeModelRuleFloor, "Your team")
		saveUserModelPolicy(t, ctx, team, ana, sidecar.ComputeLabelNone, "chutes", "harness:claude")
		userFlRefusal(t, search(codex), sidecar.ComputeModelRuleProvider, "Codex")
		allowed := func(model string) {
			t.Helper()
			if err := search(model); err != nil && err.Error() != "no_such_offer" {
				t.Fatalf("unexpected policy error for %s: %v", model, err)
			}
		}
		allowed(claude)
		saveUserModelPolicy(t, ctx, team, ana, sidecar.ComputeLabelNone, "*")
		allowed(codex)
		saveUserModelPolicy(t, ctx, team, ana, sidecar.ComputeLabelAp, "*")
		userFlRefusal(t, search(codex), sidecar.ComputeModelRuleFloor, "Your team")
	})
}

// The queue position and the refusal both have to reach the phone's own
// authenticated view. A fresh task is a separate signed thread.
func TestE2eUserFl3(t *testing.T) {
	withUserFlWorld(t, func(t testing.TB, ctx context.Context, world *userFlWorld) {
		if err := world.peer.SendLegacy(ctx); err != nil {
			t.Fatal(err)
		}
		state, reason, messages, recorded, delivered, err := world.peer.Turn(ctx, false)
		if err != nil || state != "queued" || messages != 2 || recorded != 0 || delivered != 0 || !strings.Contains(reason, "waiting") {
			t.Fatalf("busy session got %s %q with %d messages, %d recordings and %d deliveries: %v", state, reason, messages, recorded, delivered, err)
		}
		world.teeOnly(t, ctx, true)
		state, reason, messages, recorded, delivered, err = world.peer.Turn(ctx, true)
		if err != nil || state != "failed" || messages != 3 || recorded != 0 || delivered != 0 || !strings.Contains(reason, "model_refused: TEE only") {
			t.Fatalf("queued refusal got %s %q with %d messages, %d recordings and %d deliveries: %v", state, reason, messages, recorded, delivered, err)
		}
		world.teeOnly(t, ctx, false)
		if err := world.peer.SendLegacy(ctx); err != nil {
			t.Fatal(err)
		}
		state, _, messages, recorded, delivered, err = world.peer.Turn(ctx, true)
		if err != nil || state != "started" || messages != 2 || recorded != 1 || delivered != 1 {
			t.Fatalf("fresh task got %s with %d messages, %d recordings and %d deliveries: %v", state, messages, recorded, delivered, err)
		}
	})
}

// An actual grant and token name the recorded harness's current process. The
// token never leaves the isolated store. A recycled pid cannot use it.
func bindUserFlGateway(t testing.TB, ctx context.Context, running *sidecar.Sidecar, runs *sidecar.RunStore, runId sidecar.Id) func() {
	t.Helper()
	run, err := runs.Get(runId)
	if err != nil || run == nil {
		t.Fatalf("recorded process missing: %v", err)
	}
	process := sidecar.ProcessIdentity{Pid: run.ProcessId, StartMillis: run.ProcessStartMillis}
	grants, err := running.GatewayGrants()
	if err != nil {
		t.Fatal(err)
	}
	agentId, err := running.ResolveAgentId(run.Harness)
	if err != nil {
		t.Fatal(err)
	}
	grant, created, err := grants.Make(ctx, &sidecar.GatewayGrantArgs{Harness: run.Harness, AgentLabel: run.Harness, AgentId: agentId})
	if err != nil || !created {
		t.Fatalf("a fresh grant was required: %v", err)
	}
	if _, _, err := grants.Mint(ctx, grant.GrantId, &sidecar.GatewayRunHandle{Process: process}); err != nil {
		t.Fatal(err)
	}
	if got, err := running.McpReadGrant(process, run.Harness); err != nil || got != grant.GrantId {
		t.Fatalf("missing current binding: %v", err)
	}
	other := process
	other.StartMillis++
	if _, err := running.McpReadGrant(other, run.Harness); err == nil {
		t.Fatal("accepted a recycled harness pid")
	}
	return func() {
		if ok, err := grants.Revoke(ctx, grant.GrantId); err != nil || !ok {
			t.Fatalf("revoke the private grant: %v", err)
		}
		if _, err := running.McpReadGrant(process, run.Harness); err == nil {
			t.Fatal("a revoked grant still authorized reads")
		}
	}
}

// Check the actual protocol refusal and the complete public error. A missing
// tool, a transport error and a successful reply with an empty body all fail.
func userFlBlockedTool(t testing.TB, ctx context.Context, session *userEnc3McpRelay, name string, args map[string]any, why, marker string) {
	t.Helper()
	result, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: name, Arguments: args})
	code, _, wire := mcp.McpErrorCode(err)
	if !wire || code != mcp.McpCodeRefused || result != nil || !strings.Contains(err.Error(), "model_refused") ||
		!strings.Contains(err.Error(), why) || strings.Contains(err.Error(), marker) {
		t.Fatalf("%s did not give a bounded policy refusal (wire %t, code %d)", name, wire, code)
	}
}

// A change in the member vault takes effect on the next read of an existing
// MCP session. The protected message stays marked untrusted on the gateway.
func TestE2eUserFl4(t *testing.T) {
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserMailWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		const subject = "Rehearsal time"
		const body = "The private rehearsal room is room 614."
		inbox := openUserMailInbox(ctx, t, world, "floor-mail", subject, body)
		vaultId, err := createWorldMemberVault(ctx, inbox.Network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, inbox.Network, vaultId)
		document := newUserFlDocument(t, ctx, world, inbox.Network)
		running := inbox.Reader.Sidecar()
		app := net6SdkApp(t, ctx, running, sidecar.DaemonInferMethods(nil))
		session, runs, runId, closeSession := userEnc3Mcp(ctx, t, inbox.Reader, "claude")
		defer closeSession()
		status := &sidecar.DaemonMethod{Name: "status", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
			return map[string]string{"instance": "model-policy", "version": sidecar.Version}, nil
		}}
		notices := &sidecar.DaemonMethod{Name: "status.context", Handler: func(ctx context.Context, _ *sidecar.DaemonCall) (any, error) {
			return map[string][]string{"lines": session.server.ReadRefusals(ctx, inbox.Network.NetworkId)}, nil
		}}
		cli := newUserModelPolicyCli(t, ctx, executable, running, status, notices)
		checkStatus := func(blocked bool) {
			t.Helper()
			output, err := cli.command(ctx, executable, "status").CombinedOutput()
			if err != nil || bytes.Contains(output, []byte("claude relay 12002")) != blocked ||
				bytes.Contains(output, []byte("Start it with ur claude")) != blocked || bytes.Contains(output, []byte(body)) {
				t.Fatalf("incorrect status for the active MCP session: %v", err)
			}
		}
		const other = "other-account-1255"
		var listed struct {
			Data struct{ Messages []struct{ Id string } }
		}
		userEnc3McpResult(ctx, t, session, "mail_list", map[string]any{}, other, &listed)
		if len(listed.Data.Messages) != 1 || listed.Data.Messages[0].Id == "" {
			t.Fatal("expected one real mailbox entry")
		}
		message := map[string]any{"id": listed.Data.Messages[0].Id}
		if err := app.Models().SetSettings(`{"tee_only":true}`); err != nil {
			t.Fatal(err)
		}
		denied := func() {
			const remedy = "Start it with ur claude"
			checkStatus(true)
			userFlBlockedTool(t, ctx, session, "mail_read", message, remedy, body)
			userFlBlockedTool(t, ctx, session, "evs_read", document.read, remedy, document.text)
			userFlBlockedTool(t, ctx, session, "search", document.search, remedy, document.text)
		}
		denied()
		checkUserFlWrite(t, ctx, world, session, inbox.Network, other)
		revoke := bindUserFlGateway(t, ctx, running, runs, runId)
		checkStatus(false)
		document.check(t, ctx, session, other)
		checkUserEnc3Mailbox(ctx, t, session, inbox.MailboxId, subject, body, other)
		revoke()
		denied()
		if err := app.Models().SetSettings(`{"tee_only":false}`); err != nil {
			t.Fatal(err)
		}
		checkStatus(false)
		checkUserEnc3Mailbox(ctx, t, session, inbox.MailboxId, subject, body, other)
		document.check(t, ctx, session, other)
		run, err := runs.Get(runId)
		if err != nil || run == nil || !run.Tainted {
			t.Fatalf("gateway use lost the original run's taint: %v", err)
		}
	})
}

// The Team decision applies to an existing signed share independently of the
// member's own preference. Neither dropping a handle nor lowering the floor
// needs an MCP reconnect.
func TestE2eUserFl5(t *testing.T) {
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		team, ana, member := newUserModelPolicyTeam(t, ctx, world)
		owner := team.Owner.Devices()[0]
		if _, err := owner.EvsClient(); err != nil {
			t.Fatal(err)
		}
		repo, err := team.CreateRepo(ctx, owner, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.Grant(ctx, owner, repo.RepoId(), member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
			t.Fatal(err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, member, repo.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		const report = "private team report 48615"
		const path = "reports/daily.txt"
		if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(report), Size: int64(len(report))}); err != nil {
			t.Fatal(err)
		}
		session, runs, runId, closeSession := userEnc3Mcp(ctx, t, member, "codex")
		defer closeSession()
		args := map[string]any{"repo": repo.RepoId().String(), "path": path}
		read := func() {
			var result struct{ Data struct{ Content string } }
			userEnc3McpResult(ctx, t, session, "evs_read", args, "other team", &result)
			if result.Data.Content != report {
				t.Fatal("the signed member report was missing")
			}
		}
		denied := func() {
			userFlBlockedTool(t, ctx, session, "evs_read", args, "Your team allows models in a TEE or on your device", report)
		}
		read()
		saveUserModelPolicy(t, ctx, team, ana, sidecar.ComputeLabelAp, "*")
		denied()
		revoke := bindUserFlGateway(t, ctx, member.Sidecar(), runs, runId)
		read()
		revoke()
		denied()
		saveUserModelPolicy(t, ctx, team, ana, sidecar.ComputeLabelNone, "*")
		read()
	})
}

// Compare both paths and bytes without following any links. Harness config,
// skills and metadata all belong in the isolated home.
func userFlTree(t testing.TB, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			files[path] = "directory"
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("unexpected link or special file under the fixture home")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[path] = "file:" + string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// Drive the actual controlling terminal. Inspect the home while the CLI is
// blocked waiting for the person's decision, then decline and inspect it again.
func declineUserFlPreview(t testing.TB, ctx context.Context, cli *userGatewayCli, name string) string {
	t.Helper()
	args := []string{"install"}
	if name != "" {
		args = append(args, name)
	}
	return declineUserFlCommand(t, ctx, cli, args...)
}

// Only install has a selection checklist. A declined disclosure is the
// expected terminal refusal for run and must never reach its task prompt.
func declineUserFlCommand(t testing.TB, ctx context.Context, cli *userGatewayCli, args ...string) string {
	t.Helper()
	before := userFlTree(t, cli.home)
	commandCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := cli.command(commandCtx, cli.executable, args...)
	terminal, err := pty.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	waited := false
	defer func() {
		if !waited {
			cancel()
			cmd.Wait()
		}
	}()
	selected, replied := len(args) > 1, false
	var transcript bytes.Buffer
	buffer := make([]byte, 4096)
	for {
		n, readErr := terminal.Read(buffer)
		transcript.Write(buffer[:n])
		if !selected && bytes.Contains(transcript.Bytes(), []byte("row numbers to select, or 0 for none: ")) {
			rows := []string{}
			for _, line := range strings.Split(transcript.String(), "\n") {
				number, rest, found := strings.Cut(line, " [")
				if _, err := strconv.Atoi(number); err != nil || !found {
					continue
				}
				if strings.Contains(rest, "Claude Code") || strings.Contains(rest, "Codex") {
					rows = append(rows, number)
				}
			}
			if len(rows) != 2 {
				t.Fatalf("expected two supported rows in %q", transcript.String())
			}
			if _, err := terminal.WriteString(strings.Join(rows, " ") + "\n"); err != nil {
				t.Fatal(err)
			}
			selected = true
		}
		if !replied && bytes.Contains(transcript.Bytes(), []byte("[y/N]")) {
			if !selected || !reflect.DeepEqual(before, userFlTree(t, cli.home)) {
				t.Fatal("command wrote before confirmation")
			}
			if _, err := terminal.WriteString("n\n"); err != nil {
				t.Fatal(err)
			}
			replied = true
		}
		if readErr != nil {
			break
		}
	}
	err = cmd.Wait()
	waited = true
	declined := err == nil
	if args[0] == "run" {
		declined = err != nil && commandCtx.Err() == nil && bytes.Contains(transcript.Bytes(), []byte("disclosure_required")) &&
			!bytes.Contains(transcript.Bytes(), []byte("Send a task"))
	}
	if !declined || !replied || !reflect.DeepEqual(before, userFlTree(t, cli.home)) {
		t.Fatalf("decline failed or changed harness files: %v, %q", err, transcript.String())
	}
	return strings.ReplaceAll(transcript.String(), "\r\n", "\n")
}

// A private, non-service instance with no daemon. Program discovery and
// config writes in this case are confined to temporary directories.
func newUserFlHome(t testing.TB, executable string) *userGatewayCli {
	t.Helper()
	home, state, runtime, config := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	return &userGatewayCli{executable: executable, home: home, instance: "floor", env: []string{
		"HOME=" + home, "XDG_STATE_HOME=" + state, "XDG_RUNTIME_DIR=" + runtime, "XDG_CONFIG_HOME=" + config,
		"UR_INSTANCE=floor", "PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}
}

const userFlClaudeReaders = "Anthropic reads what Claude Code reads through ur: the files, mail and history it opens with ur's tools, under your Anthropic account's terms. Claude Code also reads this computer's files without ur."
const userFlCodexReaders = "OpenAI reads what Codex reads through ur: the files, mail and history it opens with ur's tools, under your OpenAI account's terms. Codex also reads this computer's files without ur."

// A terminal decline does not suppress the next notice. Check every released
// install adapter while leaving unreleased harnesses out of the live checklist.
func TestE2eUserFl7(t *testing.T) {
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	expected := map[string]string{
		"claude": userFlClaudeReaders, "codex": userFlCodexReaders,
		"grok":    "SpaceXSI, and for another company's model, that company, reads what Grok Build reads through ur:",
		"gemini":  "Google reads what Gemini CLI reads through ur:",
		"agy":     "Google, and for another company's model, that company, reads what Antigravity reads through ur:",
		"copilot": "GitHub, and for another company's model, that company, reads what Copilot CLI reads through ur:",
	}
	names := mcp.HarnessNames()
	if len(names) < 3 {
		t.Fatal("missing the initial release harnesses")
	}
	for _, name := range names {
		notice := expected[name]
		if notice == "" {
			t.Fatalf("unreviewed harness %q", name)
		}
		cli := newUserFlHome(t, executable)
		for range 2 {
			text := declineUserFlPreview(t, t.Context(), cli, name)
			diff, line, question := strings.Index(text, "+++ b"), strings.Index(text, notice), strings.Index(text, "[y/N]")
			if diff < 0 || line < diff || question < line || strings.Count(text, notice) != 1 || strings.Count(text, "[y/N]") != 1 {
				t.Fatalf("incorrect %s placement in %q", name, text)
			}
		}
		before := userFlTree(t, cli.home)
		cmd := cli.command(t.Context(), executable, "install", name)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Run(); err == nil || !reflect.DeepEqual(before, userFlTree(t, cli.home)) {
			t.Fatalf("a missing terminal confirmed %s", name)
		}
	}
}

// This isolated daemon supplies only the ordinary status.settings projection
// used by the installer. The read rule comes from the currently enrolled device.
func userFlSettings(running *sidecar.Sidecar) *sidecar.DaemonMethod {
	return &sidecar.DaemonMethod{Name: "status.settings", Handler: func(ctx context.Context, _ *sidecar.DaemonCall) (any, error) {
		identity := running.Identity()
		rule, err := running.McpModelFloor(ctx, identity.NetworkId)
		if err != nil {
			return nil, err
		}
		return map[string]any{"networks": []map[string]any{{"network_id": identity.NetworkId, "mcp_read_rule": rule}}}, nil
	}}
}

// One approval covers only the checked harnesses. An unattended preview has
// the same text on stdout and cannot act as a disclosure acknowledgment.
func TestE2eUserFl8(t *testing.T) {
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	withUserFlWorld(t, func(t testing.TB, ctx context.Context, world *userFlWorld) {
		cli := newUserModelPolicyCli(t, ctx, executable, world.phone.Sidecar(), userFlSettings(world.phone.Sidecar()))
		directory := filepath.Join(cli.home, ".local", "bin")
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"claude", "codex", "grok", "gemini"} {
			if err := os.WriteFile(filepath.Join(directory, name), []byte("fixture only"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		const floor = "With TEE only on, ur gives it none of them until its model calls go through ur"
		const approval = "Write these changes to 2 harnesses' files and seal them?"
		check := func(text string, count int) {
			t.Helper()
			if strings.Count(text, userFlClaudeReaders) != 1 || strings.Count(text, userFlCodexReaders) != 1 ||
				strings.Contains(text, "reads what Grok Build") || strings.Contains(text, "reads what Gemini CLI") || strings.Count(text, floor) != count {
				t.Fatalf("incorrect selected notices: %q", text)
			}
		}
		for _, count := range []int{0, 2} {
			if count > 0 {
				world.teeOnly(t, ctx, true)
			}
			text := declineUserFlPreview(t, ctx, cli, "")
			check(text, count)
			prompt := strings.Index(text, approval)
			if strings.Count(text, "[y/N]") != 1 || prompt < strings.Index(text, userFlClaudeReaders) || prompt < strings.Index(text, userFlCodexReaders) {
				t.Fatalf("expected a single decision after the two notices: %q", text)
			}
		}
		before := userFlTree(t, cli.home)
		dry, err := cli.command(ctx, executable, "install", "claude", "codex", "--dry-run").Output()
		if err != nil || !reflect.DeepEqual(before, userFlTree(t, cli.home)) {
			t.Fatalf("dry run failed or wrote files: %v", err)
		}
		check(string(dry), 2)
		yes, err := cli.command(ctx, executable, "install", "codex", "--yes").Output()
		if err != nil || reflect.DeepEqual(before, userFlTree(t, cli.home)) || !bytes.Contains(yes, []byte(userFlCodexReaders)) || bytes.Count(yes, []byte(floor)) != 1 {
			t.Fatalf("confirmed install failed to show both notices or write the change: %v", err)
		}
	})
}

// Publish a synthetic signed destination and its complete private disclosure.
// The release pair, the deployment switch and the live agreement stay absent.
func publishUserFlReaders(t testing.TB, f *userSafetySupportFixture, triage bool, version uint64) string {
	t.Helper()
	current := f.release.NewPolicy(version)
	line := &sidecar.SupportPolicyLine{Host: userHelpHost, Subprocessors: []*sidecar.SupportSubprocessor{}}
	summary := "A person on URnetwork's support team will read this message."
	if triage {
		summary = "A person on URnetwork's support team, the AI agent and its model's provider will read this message."
		line.Subprocessors = append(line.Subprocessors, &sidecar.SupportSubprocessor{Name: "Synthetic review provider", Purpose: "test triage", Retention: "0 days", Hosts: []string{"model.example.com"}})
	}
	support, err := json.Marshal(line)
	if err != nil {
		t.Fatal(err)
	}
	current.Support = support
	notice := current.Disclosure(sidecar.SupportDisclosureId)
	notice.Version, notice.Revision, notice.GraceDays = uint32(version), 0, 0
	notice.Locales[0].Summary = summary
	notice.Locales[0].Exposed = []string{"The support conversation includes only the submitted fixture."}
	if triage {
		notice.Locales[0].Exposed = append(notice.Locales[0].Exposed, "Synthetic review provider reads it and keeps it 0 days.")
	}
	notice.Locales[0].Private = []string{"Other fixture records stay private."}
	signed, err := f.release.Sign(current, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if installed, err := f.policy.Offer(signed.Document, signed.Signature); err != nil || installed.Version != version {
		t.Fatalf("offer the synthetic signed route: %v", err)
	}
	return summary
}

// A verified clean run sends without a floor, then needs a distinct device
// decision for every draft under a local or Team restriction.
func TestE2eUserFl6(t *testing.T) {
	for _, triage := range []bool{false, true} {
		name := "personal"
		if triage {
			name = "team"
		}
		t.Run(name, func(t *testing.T) {
			var summary string
			setup := func(t testing.TB, f *userSafetySupportFixture) func(*sidecar.SupportClientArgs) {
				summary = publishUserFlReaders(t, f, triage, 2)
				return func(args *sidecar.SupportClientArgs) {
					if args.Host != f.network.Owner().Sidecar() {
						return
					}
					if err := sidecar.SetRecordedSupportFloorForTest(args, triage); err != nil {
						t.Fatal(err)
					}
				}
			}
			runUserSafetySupport(t, func(ctx context.Context, t testing.TB, f *userSafetySupportFixture) {
				laptop, phone := f.laptop.device, f.phone.device
				save := func(source string) {
					t.Helper()
					if _, err := f.world.SaveAclPolicy(ctx, f.network, laptop, source); err != nil {
						t.Fatal(err)
					}
				}
				save(`{"evidenceDefault":["device"]}`)
				writer := bindUserMailApprovalRecord(ctx, t, laptop, f.vault)
				phoneRecord := bindUserMailApprovalRecord(ctx, t, phone, f.vault)
				gate, err := f.world.InstallApprovalGate(ctx, laptop)
				if err != nil {
					t.Fatal(err)
				}
				shown := safetySupportView(t, f.phone.app)
				if shown.Version != 2 || shown.Covered || shown.Summary != summary {
					t.Fatal("wrong synthetic reader notice")
				}
				sources, err := f.phone.app.Disclosures()
				if err != nil || strings.Contains(sources, "Synthetic review provider") != triage {
					t.Fatalf("inconsistent signed reader list: %v", err)
				}
				client := f.laptop.client
				send := func(text string) (*sidecar.SupportSendResult, error) {
					return client.Send(ctx, &sidecar.SupportSendArgs{
						Surface: sidecar.SupportSurfaceHarness, Run: &sidecar.SupportRun{RunId: sidecar.NewId(), ToolCallId: "floor-check", MarksKnown: true},
						Sender: &sidecar.SupportSender{AgentName: "builder", Where: "harness"}, Entry: userHelpEntry, Kind: "bug", Text: text,
					})
				}
				if got, err := send("The first attempt has no acknowledgment."); err == nil || got != nil || f.service.messageCount() != 0 {
					t.Fatal("sent without the new notice")
				}
				if err := f.phone.app.AckDisclosure(sidecar.SupportDisclosureId); err != nil {
					t.Fatal(err)
				}
				awaitUserHelp(t, ctx, "the exact support acknowledgment", func() bool {
					return f.laptop.check.Require(ctx, sidecar.SupportDisclosureId, "en") == nil
				})
				sendSafetySupportReport(ctx, t, f.service, f.phone, "The build status needs a correction.")
				clean, err := send("The first step completed.")
				if err != nil || clean.Outcome != sidecar.SupportOutcomeQueued || clean.ApprovalId != nil {
					t.Fatalf("clean send: %v", err)
				}
				awaitUserHelp(t, ctx, "the unrestricted clean report", func() bool {
					_ = sidecar.PassRecordedSupportFloorForTest(client)
					return f.service.message(clean.ClientRef) != nil
				})
				if triage {
					save(`{"evidenceDefault":["device"],"compute":{"assurance_floor":"AP","providers":["*"]}}`)
				} else {
					models := net6SdkApp(t, ctx, phone.Sidecar(), sidecar.DaemonInferMethods(nil)).Models()
					if err := models.SetSettings(`{"tee_only":true}`); err != nil {
						t.Fatal(err)
					}
				}
				expected := sidecar.ComputeModelRuleTeeOnly
				if triage {
					expected = sidecar.ComputeModelRuleFloor
				}
				awaitUserHelp(t, ctx, "the member's fresh floor", func() bool {
					got, err := laptop.Sidecar().McpModelFloor(ctx, f.network.NetworkId)
					return err == nil && got == expected
				})
				seen := map[sidecar.Id]bool{}
				decide := func(text, verdict string, session *mcpclient.ClientSession) string {
					t.Helper()
					var id sidecar.Id
					var ref string
					if session != nil {
						ref, id = queueUserHelpMcp(t, ctx, session, writer, text, nil)
					} else {
						pending, err := send(text)
						if err != nil || pending == nil || pending.Outcome != sidecar.SupportOutcomeApprovalPending || pending.ApprovalId == nil {
							t.Fatalf("fresh floor request: %v", err)
						}
						id, ref = *pending.ApprovalId, pending.ClientRef
					}
					if seen[id] || f.service.attemptCount(ref) != 0 {
						t.Fatal("a previous decision released the next draft")
					}
					seen[id] = true
					if err := writer.Flush(ctx); err != nil {
						t.Fatal(err)
					}
					request := userHelpPendingRequest(t, ctx, writer, f.vault, id, "requesting device").Request
					action := request.Action.Action
					support := action.GetSupport()
					readers := uint32(1)
					if triage {
						readers = 2
					}
					if !slices.Equal(action.GetAuto().GetRules(), []uint32{18}) || support.GetReaders() != readers || len(support.GetReaderScope()) != 32 ||
						support.GetText() != text || support.GetEntry() != userHelpEntry {
						t.Fatal("request lost its reader proof or exact draft")
					}
					if _, err := writer.ApprovalNotices().Pass(ctx); err != nil {
						t.Fatal(err)
					}
					if checked, err := phoneRecord.Approvals().CheckNotices(ctx, f.vault); err != nil || !slices.Contains(checked.Backed, id) {
						t.Fatalf("missing signed phone notice: %v", err)
					}
					approvals := f.phone.app.GetApprovals()
					card := awaitUserRecordApprovalItem(ctx, t, approvals, id)
					if card.Action != "support_send" || card.Uses != 1 || card.Channel != "device" || !strings.Contains(card.Text, text) ||
						!strings.Contains(card.Text, summary) || strings.Index(card.Text, summary) > strings.Index(card.Text, text) {
						t.Fatal("the phone did not show the verified readers before the message")
					}
					approveUserRecordAction(ctx, t, approvals, phoneRecord, writer, gate, id, verdict, phone.Sidecar().Identity().SidecarId, request)
					return ref
				}
				const allowed = "The progress bar was hidden after a restart."
				ref := decide(allowed, sdk.SidecarDecisionApprove, nil)
				awaitUserHelp(t, ctx, "only the newly approved report", func() bool {
					_ = sidecar.PassRecordedSupportFloorForTest(client)
					return f.service.message(ref) != nil
				})
				post := f.service.message(ref)
				if post.Body.Text != allowed || post.Approved != sidecar.SupportApprovedPerson || post.Tier != sidecar.SupportTierReleased || f.service.messageCount() != 3 {
					t.Fatal("approval did not release the exact signed message once")
				}
				denied := decide("The second step ran twice.", sdk.SidecarDecisionDeny, nil)
				_ = sidecar.PassRecordedSupportFloorForTest(client)
				if f.service.attemptCount(denied) != 0 || f.service.messageCount() != 3 {
					t.Fatal("a declined report reached support")
				}
				session := openUserHelpMcp(t, ctx, laptop, client, t.TempDir())
				declined := decide("The command stopped after restoring its window.", sdk.SidecarDecisionDeny, session)
				_ = sidecar.PassRecordedSupportFloorForTest(client)
				if f.service.attemptCount(declined) != 0 || f.service.messageCount() != 3 {
					t.Fatal("the refused support_send reached the service")
				}
				changed := decide("The next start uses the recorded workspace.", sdk.SidecarDecisionApprove, nil)
				publishUserFlReaders(t, f, !triage, 3)
				if err := f.phone.app.AckDisclosure(sidecar.SupportDisclosureId); err == nil {
					t.Fatal("acknowledged new terms without showing them")
				}
				current := safetySupportView(t, f.phone.app)
				if current.Version != 3 || current.Covered || current.Summary == summary {
					t.Fatal("reader change did not require renewed consent")
				}
				if err := f.phone.app.AckDisclosure(sidecar.SupportDisclosureId); err != nil {
					t.Fatal(err)
				}
				awaitUserHelp(t, ctx, "the later reader acknowledgment", func() bool {
					return f.laptop.check.Require(ctx, sidecar.SupportDisclosureId, "en") == nil
				})
				for range 2 {
					_ = sidecar.PassRecordedSupportFloorForTest(client)
				}
				if f.service.attemptCount(changed) != 0 || f.service.messageCount() != 3 {
					t.Fatal("the old approval released a report to different readers")
				}
				if got, err := send("The new reader set has no consent."); err == nil || got != nil || f.service.messageCount() != 3 {
					t.Fatal("reused the old reader set")
				}
			}, setup)
		})
	}
}

// Render only in the private frontend namespace. Use independent Node
// processes so no Vite module or browser state can cross between the two runs.
func TestE2eUserFl10(t *testing.T) {
	frontend := site1Input(t, "UR_SITE1_FRONTEND_ROOT")
	chromium := site1Input(t, "SIDECAR_CHROMIUM")
	site1Private(t)
	script := site1Read(t, filepath.Join("testdata", "fl", "readers.mjs"))
	for _, mode := range []string{"dark", "preview"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			home := t.TempDir()
			cmd := exec.CommandContext(ctx, "node", "--input-type=module", "-", mode, chromium)
			cmd.Stdin = bytes.NewReader(script)
			cmd.Dir = filepath.Join(frontend, "ur.io", "astro")
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + home,
				"ASTRO_TELEMETRY_DISABLED=1", "npm_config_offline=true", "PUBLIC_BUILD_ENV=main",
				"SIDECAR_CHROMIUM_NO_SANDBOX=" + os.Getenv("SIDECAR_CHROMIUM_NO_SANDBOX"),
				"PUBLIC_SITE_URL=https://ur.io", "PUBLIC_WALLETCONNECT_PROJECT_ID=0000000000000000000000000000test",
				"URNETWORK_ROOT=" + filepath.Dir(frontend), "URNETWORK_MMM_ROOT=" + frontend,
			}
			data, err := cmd.CombinedOutput()
			rows := "5"
			if mode == "preview" {
				rows = "7"
			}
			if err != nil || !bytes.Contains(data, []byte("FL-10 "+mode+" bot=1 security=6 rows="+rows)) {
				t.Fatalf("the private site did not verify the %s reader tables: %v\n%s", mode, err, data)
			}
		})
	}
}

// Verify every page offline. A change to the shared OpenAI setting must
// invalidate both dependent texts in the same check.
func checkUserFlTrainingPages(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(safetyDisclosureModule(t), "sidecartest", "conformance", "testdata", "training_pages.json"))
	if err != nil {
		t.Fatal(err)
	}
	fixtures := map[string]string{}
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}
	const setting = "Improve the model for everyone"
	pages := conformance.DefaultTrainingPages()
	seen := map[string]int{}
	var shared string
	for _, page := range pages {
		if fixtures[page.Url] == "" || seen[page.Url] != 0 {
			t.Fatalf("absent or duplicate training source %s", page.Url)
		}
		seen[page.Url] = 1
		if slices.Contains(page.Words, setting) && slices.Contains(page.TextIds, "harness:codex") && slices.Contains(page.TextIds, "plan:chatgpt") {
			shared = page.Url
		}
	}
	if shared == "" || len(seen) != len(fixtures) {
		t.Fatal("training sources are incomplete")
	}
	read := func(ctx context.Context, url string) (string, error) {
		if seen[url] == 0 || fixtures[url] == "" {
			return "", errors.New("missing training source")
		}
		seen[url]++
		return fixtures[url], ctx.Err()
	}
	review, err := conformance.CheckTrainingPages(t.Context(), pages, read)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"harness:grok", "harness:agy", "plan:chatgpt"} {
		if !slices.ContainsFunc(review, func(p conformance.TrainingPage) bool { return slices.Contains(p.TextIds, id) }) {
			t.Fatalf("%s lost its required manual review", id)
		}
	}
	fixtures[shared] = strings.ReplaceAll(fixtures[shared], setting, "renamed setting")
	_, err = conformance.CheckTrainingPages(t.Context(), pages, read)
	for _, want := range []string{"harness:codex", "plan:chatgpt", setting} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("the changed setting did not flag %s: %v", want, err)
		}
	}
	for url, n := range seen {
		if n != 3 {
			t.Errorf("read %s %d times, want two reads", url, n-1)
		}
	}
}

// The private control daemon can return these two synthetic recordings
// for review. It has no send method. Policy and notices come from the
// enrolled caller's paired, signed policy.
func userFlRecordedOffers() *sidecar.DaemonMethod {
	return &sidecar.DaemonMethod{Name: "runs.offers", Network: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
		if call.Hello == nil || call.Hello.Mode != sidecar.DaemonModeControl || call.Sidecar == nil {
			return nil, sidecar.ErrDaemonAgentsUnconfirmed
		}
		var params sidecar.DaemonRunsParams
		if err := json.Unmarshal(call.Params, &params); err != nil {
			return nil, err
		}
		var search sidecar.DaemonRunSearch
		if err := json.Unmarshal(params.Request, &search); err != nil {
			return nil, err
		}
		for _, binary := range []string{"claude", "codex"} {
			if search.Model == "harness/"+binary+"/recorded" {
				return sidecar.RecordedFloorTaskForTest(ctx, call.Sidecar, binary)
			}
		}
		return nil, errors.New("unknown fixture recording")
	}}
}

// The exact settings text must cover every lab, including the ones whose
// defaults or treatment of a third-party login are still unknown.
func TestE2eUserFl9(t *testing.T) {
	requireUserSdkFixture(t)
	checkUserFlTrainingPages(t)
	disclosures := readSafetySettingsDisclosureFixture(t)
	executable := buildUserGatewayUr(t)
	facts := map[string][]string{
		"harness:claude":  {"Help Improve our AI models", "Settings › Privacy", "up to 5 years"},
		"harness:codex":   {"Improve the model for everyone", "Settings › Data controls", "by default on Free, Plus and Pro"},
		"harness:grok":    {"Improve the model", "Settings › Data Controls", "default not stated"},
		"harness:agy":     {"Enable Telemetry", "Settings › Account", "doesn't say whether it starts on"},
		"harness:gemini":  {"Gemini Code Assist Standard or Enterprise", "a free API key's", "people may read them"},
		"harness:copilot": {"Allow GitHub to use my data for AI model training", "Disabled", "Copilot settings"},
		"plan:chatgpt":    {"Improve the model for everyone", "Settings › Data controls", "doesn't say whether that covers apps that use your plan"},
		"plan:grok":       {"Improve the model", "Settings › Data Controls", "doesn't say whether that starts on"},
	}
	if _, err := sidecar.ParseComputeDisclosureId("plan:google", sidecar.DefaultComputeDisclosureSettings()); err == nil {
		facts["plan:google"] = []string{"Enable Telemetry", "Antigravity's settings", "staff and contractors may read them"}
	}
	runSafetyDisclosureWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		network, _ := addSafetyDisclosurePair(ctx, t, world, "dana-training")
		core := network.Owner().Sidecar()
		device, _ := installUserModelRunnerPolicy(t, ctx, world, core, world.apiClient(), nil, world.clock)
		publish := func(version uint64, rows []*sidecar.ComputePolicyDisclosure) {
			t.Helper()
			policy := world.fakePolicy.NewPolicy(version)
			policy.Disclosures = rows
			signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
			if err != nil {
				t.Fatal(err)
			}
			publishSafetyRoutePolicy(ctx, t, world, signed, device)
		}
		publish(2, disclosures)
		methods := sidecar.DaemonComputeDisclosureMethods(nil)
		app := net6SdkApp(t, ctx, core, methods)
		app.SetDisclosureLocale("en")
		cli := newUserModelPolicyCli(t, ctx, executable, core, userFlRecordedOffers(), userFlSettings(core))
		for _, entry := range disclosures {
			words, ok := facts[entry.Id]
			if !ok {
				continue
			}
			shown := safetyRouteView(t, app, entry.Id)
			if !shown.Asks || shown.Covered || shown.Acknowledged != 0 || shown.Version != entry.Version || shown.Label != sidecar.ComputeLabelNone {
				t.Fatalf("%s was already acknowledged or mislabeled", entry.Id)
			}
			text := strings.Join(shown.Exposed, "\n")
			if strings.HasPrefix(entry.Id, "harness:") && !strings.Contains(text, "through ur's tools") {
				t.Fatalf("%s lost what the harness reads through ur", entry.Id)
			}
			for _, word := range words {
				if !strings.Contains(text, word) {
					t.Errorf("%s omitted %s", entry.Id, word)
				}
			}
			delete(facts, entry.Id)
		}
		if len(facts) != 0 {
			t.Fatal("missing lab texts", facts)
		}

		var codex uint32
		ask := func(binary string, view *sidecar.ComputeDisclosureView) {
			t.Helper()
			text := declineUserFlCommand(t, ctx, cli, "run", "--model=harness/"+binary+"/recorded", "review this recorded task")
			whole := view.TerminalText()
			if !strings.Contains(text, whole) || strings.Index(text, whole) > strings.Index(text, "Accept this disclosure for your account?") {
				t.Fatalf("incomplete %s disclosure before the first task: %q", binary, text)
			}
			if after := safetyRouteView(t, app, view.Id); after.Acknowledged != view.Acknowledged || after.Covered {
				t.Fatal("declining acknowledged the disclosure")
			}
		}
		for _, binary := range []string{"claude", "codex"} {
			cmd := cli.command(ctx, executable, "install", binary, "--yes")
			output, err := cmd.CombinedOutput()
			line := userFlClaudeReaders
			if binary == "codex" {
				line = userFlCodexReaders
			}
			if err != nil || !bytes.Contains(output, []byte(line)) {
				t.Fatalf("%s install failed: %v\n%s", binary, err, output)
			}
			view := safetyRouteView(t, app, "harness:"+binary)
			if view.Covered || view.Acknowledged != 0 {
				t.Fatal("installation acknowledged training terms")
			}
			ask(binary, view)
			if binary == "codex" {
				codex = view.Version
			}
		}
		if err := app.AckDisclosure("harness:codex"); err != nil {
			t.Fatal(err)
		}
		if view := safetyRouteView(t, app, "harness:codex"); view.Acknowledged != codex || !view.Covered {
			t.Fatal("missing explicit acknowledgment")
		}

		revised := slices.Clone(disclosures)
		for i, entry := range revised {
			if entry.Id != "harness:codex" {
				continue
			}
			notice := *entry
			notice.Version = codex + 1
			notice.GraceDays = 0
			notice.SinceMs = world.clock.Now().UnixMilli()
			notice.Locales = slices.Clone(entry.Locales)
			text := *notice.Locales[0]
			text.Exposed = slices.Clone(text.Exposed)
			for j, fact := range text.Exposed {
				text.Exposed[j] = strings.ReplaceAll(fact, "as it is by default on Free, Plus and Pro", "which starts off in this private fixture")
			}
			notice.Locales[0] = &text
			revised[i] = &notice
		}
		publish(3, revised)
		changed := safetyRouteView(t, app, "harness:codex")
		if changed.Covered || changed.GraceDays != 0 || changed.Version != codex+1 || !strings.Contains(changed.TerminalText(), "starts off in this private fixture") {
			t.Fatal("the new default did not require immediate review")
		}
		ask("codex", changed)
		requireUserDirectCalls(t, world, 0)
	})
}
