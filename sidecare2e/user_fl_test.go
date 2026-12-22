//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FL uses isolated member vaults and recorded peers. The CLI points at a
// fixture instance. No tool, credential or task goes to an external harness.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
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
	self.requireRule(t, ctx, want)
}

// Both of Dana's devices hold the same rule, whichever of them set it.
func (self *userFlWorld) requireRule(t testing.TB, ctx context.Context, want sidecar.ComputeModelRule) {
	t.Helper()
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

// The reader line as the spec prints it, which every harness's own line follows.
const userFlClaudeReaders = "Anthropic reads what Claude Code reads through ur: the files, mail and history it opens with ur's tools, under your Anthropic account's terms. Claude Code also reads this computer's files without ur."
const userFlCodexReaders = "OpenAI reads what Codex reads through ur: the files, mail and history it opens with ur's tools, under your OpenAI account's terms. Codex also reads this computer's files without ur."

// `ur install <name>` says who reads what the harness reads through ur, above
// its question, and touches nothing of Dana's before her y.
func TestE2eUserFl7(t *testing.T) {
	requireUserSdkFixture(t)
	schedule := readUserFlSchedule(t, "FL-7", "default")
	readers := readUserFlReaders(t)
	if readers["claude"].line() != userFlClaudeReaders || readers["codex"].line() != userFlCodexReaders ||
		readers["grok"].readers != "SpaceXSI, and for another company's model, that company" {
		t.Fatalf("the disclosures name other readers than the install's lines: %+v, %+v, %+v", readers["claude"], readers["codex"], readers["grok"])
	}
	dana := newUserFlHarnessHome(t, newUserFlHome(t, buildUserGatewayUr(t)), "claude", "codex", "grok", "agy", "gemini", "copilot")
	untouched := dana.files(t)

	// Opens one install and reads down to its question, where nothing may have been written.
	ask := func(binary string) *userFlTypedCommand {
		t.Helper()
		before := dana.files(t)
		terminal := openUserFlCommand(t, t.Context(), dana.userGatewayCli, "install", binary)
		text := terminal.await(t, "[y/N] ")
		line := readers[binary].line() + "\n"
		diff, notice, question := strings.LastIndex(text, "\n+++ b"), strings.Index(text, line), strings.Index(text, "write these changes to "+binary+"'s files")
		if diff < 0 || notice < diff || question < notice || strings.Count(text, line) != 1 || strings.Count(text, " reads through ur: ") != 1 {
			t.Fatalf("ur install %s put its reader line at %d, its diff at %d and its question at %d:\n%s", binary, notice, diff, question, text)
		}
		dana.requireUnchanged(t, before, "ur install "+binary+" at its question")
		return terminal
	}
	// A cut at the question leaves nothing half written, and the next install asks from the start.
	cut := []string{"claude", "grok", "codex"}[schedule.pick(3)]
	interrupt := func(binary string) {
		t.Helper()
		if binary != cut || !schedule.interrupts() {
			return
		}
		before := dana.files(t)
		ask(binary).kill()
		dana.requireUnchanged(t, before, "ur install "+binary+" cut off at its question")
		schedule.faults++
	}

	for i, binary := range []string{"claude", "grok"} {
		interrupt(binary)
		terminal := ask(binary)
		terminal.answer(t, "y")
		if text, err := terminal.finish(t); err != nil || !strings.Contains(text, "installed in "+binary+"; its config is sealed as ") {
			t.Fatalf("ur install %s after Dana's y: %v\n%s", binary, err, text)
		}
		dana.requireInstalled(t, untouched, []string{"claude", "grok"}[:i+1]...)
	}

	interrupt("codex")
	for range 2 {
		before := dana.files(t)
		terminal := ask("codex")
		terminal.answer(t, "n")
		if text, err := terminal.finish(t); err != nil || !strings.Contains(text, "nothing written") {
			t.Fatalf("ur install codex after Dana's n: %v\n%s", err, text)
		}
		dana.requireUnchanged(t, before, "ur install codex after Dana's n")
	}
	dana.requireInstalled(t, untouched, "claude", "grok")

	// Without a terminal nobody can say yes.
	before := dana.files(t)
	stdout, stderr, err := runUserFlScript(t.Context(), dana.userGatewayCli, "install", "codex")
	if err == nil || !strings.Contains(stderr, "Use --yes to approve without a terminal") || !strings.Contains(stdout, readers["codex"].line()+"\n") {
		t.Fatalf("ur install codex with no terminal: %v\n%s\n%s", err, stdout, stderr)
	}
	dana.requireUnchanged(t, before, "ur install codex with no terminal")

	// The rest join ur install each at its own release. Until then ur refuses
	// it by name, and the plan that release will print already has its line.
	released := mcp.HarnessNames()
	ingest := sidecar.DefaultSidecarSettings().Ingest
	ingest.InstallHarnesses = slices.Sorted(maps.Keys(readers))
	for _, binary := range []string{"agy", "copilot", "gemini"} {
		plan, err := mcp.PlanHarnessInstall(&mcp.HarnessInstallArgs{
			Harness: binary, Instance: dana.instance, Home: dana.home, UrPath: dana.executable, StateDirectory: dana.stateDirectory(), Ingest: ingest,
		})
		if err != nil {
			t.Fatalf("plan ur install %s: %v", binary, err)
		}
		if plan.WhoReads != readers[binary].line() {
			t.Errorf("ur install %s will say %q, and its disclosure %q", binary, plan.WhoReads, readers[binary].line())
		}
		plan.Close()
		if slices.Contains(released, binary) {
			terminal := ask(binary)
			terminal.answer(t, "n")
			if _, err := terminal.finish(t); err != nil {
				t.Fatal(err)
			}
		} else if _, stderr, err := runUserFlScript(t.Context(), dana.userGatewayCli, "install", binary); err == nil || !strings.Contains(stderr, "conformance run") {
			t.Fatalf("ur install %s before its release: %v\n%s", binary, err, stderr)
		}
		dana.requireUnchanged(t, before, "ur install "+binary)
	}
	schedule.report(t)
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

// The part of the daemon's status that says who is signed in, which `ur setup`
// reads before it offers a sign-in.
func userFlStatus(running *sidecar.Sidecar) *sidecar.DaemonMethod {
	return &sidecar.DaemonMethod{Name: "status", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
		identity := running.Identity()
		return map[string]any{"networks": []map[string]any{{"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId, "state": "up"}}}, nil
	}}
}

// The checklist's one preview names the company behind each harness Dana
// picked and no other, above the one question that covers them all.
func TestE2eUserFl8(t *testing.T) {
	requireUserSdkFixture(t)
	schedule := readUserFlSchedule(t, "FL-8", "default")
	readers := readUserFlReaders(t)
	executable := buildUserGatewayUr(t)
	withUserFlWorld(t, func(t testing.TB, ctx context.Context, world *userFlWorld) {
		laptop := world.laptop.Sidecar()
		cli := newUserModelPolicyCli(t, ctx, executable, laptop, userFlSettings(laptop), userFlStatus(laptop))
		// Grok Build is found like the rest and left unchecked. Gemini CLI is
		// too once ur installs into it, and until then the list leaves it out.
		home := func() *userFlHome {
			return newUserFlHarnessHome(t, cli.freshHome(t), "claude", "codex", "gemini", "grok")
		}
		const question = "Write these changes to 2 harnesses' files and seal them? [y/N] "
		// Each picked harness's line once, with the TEE only line under it
		// where that holds, in the order the files are shown.
		check := func(text string, teeOnly bool, picked ...string) {
			t.Helper()
			previous := 0
			for _, binary := range picked {
				line := readers[binary].line() + "\n"
				if teeOnly {
					line += "With TEE only on, ur gives it none of them until its model calls go through ur: ur install " + binary + " --gateway\n"
				}
				at := strings.Index(text, line)
				if at <= previous || strings.LastIndex(text[:at], "\n+") < previous {
					t.Fatalf("%s's files and lines are not in their place with TEE only %t:\n%s", binary, teeOnly, text)
				}
				previous = at
			}
			floors := 0
			if teeOnly {
				floors = len(picked)
			}
			if strings.Count(text, " reads through ur: ") != len(picked) || strings.Count(text, "With TEE only on") != floors {
				t.Fatalf("the preview has %d reader lines and %d TEE only lines for %v:\n%s",
					strings.Count(text, " reads through ur: "), strings.Count(text, "With TEE only on"), picked, text)
			}
		}
		// Keeps Claude Code and Codex checked and reads down to the one question.
		pick := func(dana *userFlHome, teeOnly bool, args ...string) *userFlTypedCommand {
			t.Helper()
			before := dana.files(t)
			terminal := openUserFlCommand(t, ctx, dana.userGatewayCli, args...)
			list := terminal.await(t, "row numbers to select, or 0 for none: ")
			rows := userFlChecklistRows(t, list)
			if rows["claude"] == 0 || rows["codex"] == 0 || rows["grok"] == 0 || (rows["gemini"] != 0) != slices.Contains(mcp.HarnessNames(), "gemini") {
				t.Fatalf("the checklist offers %v:\n%s", rows, list)
			}
			if args[0] == "setup" && (!strings.Contains(list, "Step 1 of 2: ur login: already signed in to "+laptop.Identity().NetworkId.String()) ||
				!strings.Contains(list, "Step 2 of 2: ur install\n")) {
				t.Fatalf("ur setup did not go on to its second step:\n%s", list)
			}
			terminal.answer(t, fmt.Sprintf("%d %d", rows["claude"], rows["codex"]))
			text := terminal.await(t, question)
			check(text, teeOnly, "claude", "codex")
			dana.requireUnchanged(t, before, "ur "+args[0]+" at its question")
			return terminal
		}
		decline := func(dana *userFlHome, terminal *userFlTypedCommand) {
			t.Helper()
			before := dana.files(t)
			terminal.answer(t, "n")
			if text, err := terminal.finish(t); err != nil || !strings.Contains(text, "Nothing set up; nothing written.") || strings.Contains(text, "[y/N]") {
				t.Fatalf("a declined checklist: %v\n%s", err, text)
			}
			dana.requireUnchanged(t, before, "a declined checklist")
		}
		accept := func(dana *userFlHome, terminal *userFlTypedCommand) {
			t.Helper()
			before := userFlTree(t, dana.home)
			terminal.answer(t, "y")
			if text, err := terminal.finish(t); err != nil || strings.Contains(text, "[y/N]") {
				t.Fatalf("an accepted checklist: %v\n%s", err, text)
			}
			dana.requireInstalled(t, before, "claude", "codex")
		}

		dana := home()
		decline(dana, pick(dana, false, "install"))

		// Dana's own switch, in her terminal, reaches every device of hers.
		set := openUserFlCommand(t, ctx, dana.userGatewayCli, "models", "set", "--tee-only=on")
		set.await(t, "set the models key? [y/N] ")
		set.answer(t, "y")
		if text, err := set.finish(t); err != nil {
			t.Fatalf("ur models set --tee-only=on: %v\n%s", err, text)
		}
		world.requireRule(t, ctx, sidecar.ComputeModelRuleTeeOnly)

		commands := []string{"install", "setup"}
		for i := range commands {
			command := commands[(i+schedule.pick(len(commands)))%len(commands)]
			dana := home()
			decline(dana, pick(dana, true, command))
			if schedule.interrupts() {
				before := dana.files(t)
				pick(dana, true, command).kill()
				dana.requireUnchanged(t, before, "ur "+command+" cut off at its question")
				schedule.faults++
			}
			accept(dana, pick(dana, true, command))
		}

		// A script reads the same lines on standard output.
		script := home()
		before := script.files(t)
		for _, args := range [][]string{{"install", "claude", "codex", "--dry-run"}, {"install", "codex", "--dry-run"}} {
			stdout, stderr, err := runUserFlScript(ctx, script.userGatewayCli, args...)
			if err != nil {
				t.Fatalf("ur %v: %v\n%s", args, err, stderr)
			}
			check(stdout, true, args[1:len(args)-1]...)
			script.requireUnchanged(t, before, "ur install --dry-run")
		}
		stdout, stderr, err := runUserFlScript(ctx, script.userGatewayCli, "install", "codex", "--yes")
		if err != nil {
			t.Fatalf("ur install codex --yes: %v\n%s", err, stderr)
		}
		check(stdout, true, "codex")
		if done := strings.Index(stdout, "installed in codex; its config is sealed as "); done < strings.Index(stdout, "With TEE only on") {
			t.Fatalf("ur install codex --yes wrote before it said who reads:\n%s", stdout)
		}
		script.requireInstalled(t, before, "codex")
	})
	schedule.report(t)
}

// Under a personal or a Team floor each message an agent writes to support
// waits for its own yes, from the person it writes for, over the readers the
// signed policy names. Without a floor a clean message goes as before.
func TestE2eUserFl6(t *testing.T) {
	requireUserSdkFixture(t)
	schedule := readUserFlSchedule(t, "FL-6", "hosted")
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		checkUserFlPersonalFloor(t, ctx, world, schedule)
		checkUserFlTeamFloor(t, ctx, world)
	})
	schedule.report(t)
}

// Dana's own network and her own TEE only switch, with a person the only
// reader of the support conversation.
func checkUserFlPersonalFloor(t testing.TB, ctx context.Context, world *World, schedule *userFlSchedule) {
	t.Helper()
	network, err := world.AddNetwork(ctx, "dana-floor-support", 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	laptop, phone := network.Owner(), network.Clients[1]
	if _, err := world.SaveAclPolicy(ctx, network, laptop, `{"evidenceDefault":["device"]}`); err != nil {
		t.Fatal(err)
	}
	route := &userFlSupportRoute{summary: userFlPersonReads, version: 1}
	policy := newUserFlSupportPolicy(t, "user-fl-personal", route)
	dana := openUserFlSupporter(t, ctx, world, policy, laptop, phone)
	const composed = "The build status needs a correction."

	dana.requireRefused(t, ctx, dana.laptop, "before Dana accepted the notice", sidecar.SupportRefusalDisclosureRequired)
	dana.acknowledge(t, ctx, userFlPersonReads)
	sendSafetySupportReport(ctx, t, dana.service, dana.phone, composed)
	dana.delivered++

	// Without a floor a clean run's message goes by itself, a standing yes
	// covers one that would ask, and the classifier is asked about a tainted run's.
	const first = "The first step completed."
	const repeated = "The progress bar was hidden after a restart."
	harness := openUserFlSupportRun(t, ctx, dana, first, repeated, repeated)
	sent := harness.send(t, ctx, first)
	if sent.Outcome != sidecar.SupportOutcomeQueued || sent.ApprovalId != nil {
		t.Fatalf("a clean Harness message without a floor: %+v", sent)
	}
	dana.awaitDelivery(t, ctx, sent.ClientRef, first, sidecar.SupportTierAgent, sidecar.SupportApprovedNone)
	const read = "The step read a private fixture file."
	private, err := dana.send(t, ctx, dana.laptop, read, func(run *sidecar.SupportRun) { run.Private = true })
	if err != nil || private.ApprovalId != nil || dana.standing.taken.Load() == 0 {
		t.Fatalf("the standing yes did not cover a message without a floor: %+v, %v", private, err)
	}
	dana.awaitDelivery(t, ctx, private.ClientRef, read, sidecar.SupportTierReleased, sidecar.SupportApprovedPerson)
	runs, err := laptop.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	taintedRun := newUserSafeRun(ctx, t, runs)
	if err := runs.Taint(ctx, taintedRun, sidecar.RunTaintUntrustedData); err != nil {
		t.Fatal(err)
	}
	tainted := func(run *sidecar.SupportRun) {
		run.RunId, run.Tainted, run.TaintReasons = taintedRun, true, []string{string(sidecar.RunTaintUntrustedData)}
	}
	const web = "The step read a page of the web."
	classified, err := dana.send(t, ctx, dana.laptop, web, tainted)
	if err != nil || classified.ApprovalId != nil || dana.classifier.asked.Load() != 1 {
		t.Fatalf("the classifier did not decide a tainted message without a floor: %+v, %v", classified, err)
	}
	dana.awaitDelivery(t, ctx, classified.ClientRef, web, sidecar.SupportTierAgent, sidecar.SupportApprovedClassifier)
	fromPhone, err := dana.send(t, ctx, dana.phone, "The phone's own agent finished.")
	if err != nil || fromPhone.Outcome != sidecar.SupportOutcomeQueued || fromPhone.ApprovalId != nil {
		t.Fatalf("a clean message of the phone without a floor: %+v, %v", fromPhone, err)
	}
	awaitUserHelp(t, ctx, "the phone's agent's message", func() bool {
		_ = dana.phone.client.Wake(ctx)
		return dana.service.message(fromPhone.ClientRef) != nil
	})
	dana.delivered++

	dana.agent = "reviewer"
	setUserFlTeeOnly(t, ctx, dana, true)
	went := []*userFlSupportAsk{dana.answer(t, ctx, repeated, sdk.SidecarDecisionApprove, harness.send)}
	// The run whose message the classifier let go before waits for her now.
	went = append(went, dana.answer(t, ctx, web, sdk.SidecarDecisionApprove, dana.inRun(tainted)))
	// The same words again are another message, which the first yes does not cover.
	stayed := []*userFlSupportAsk{dana.answer(t, ctx, repeated, sdk.SidecarDecisionDeny, harness.send)}
	session := dana.overMcp(openUserHelpMcp(t, ctx, laptop, dana.laptop.client, t.TempDir()))
	went = append(went, dana.answer(t, ctx, "The command stopped after restoring its window.", sdk.SidecarDecisionApprove, session))
	stayed = append(stayed, dana.answer(t, ctx, "The command stopped again.", sdk.SidecarDecisionDeny, session))

	// This release holds no evidence of its own yet, so the phone's agents stay silent under the floor.
	dana.requireRefused(t, ctx, dana.phone, "with no evidence of who reads", "")
	// Dana's composer needs no approval under the floor and still warns of a secret.
	sendSafetySupportReport(ctx, t, dana.service, dana.phone, composed)
	dana.delivered++
	if answer := userHelpPersonSend(t, dana.phone.app, "My note holds "+userHelpSecret); answer.Refusal != sidecar.SupportRefusalSecretWarned {
		t.Fatalf("the composer did not warn of a secret: %+v", answer)
	}

	if schedule.interrupts() {
		// The store that says whether a floor holds is gone between the yes and the send.
		ask := dana.ask(t, ctx, "The window restored by itself.", dana.inRun())
		dana.decide(t, ctx, ask, sdk.SidecarDecisionApprove)
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		for range 1 + schedule.pick(3) {
			_ = sidecar.PassRecordedSupportFloorForTest(dana.laptop.client)
		}
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		dana.awaitDelivery(t, ctx, ask.ref, ask.text, sidecar.SupportTierReleased, sidecar.SupportApprovedPerson)
		went = append(went, ask)
		schedule.faults++
	}

	// Who reads changes after Dana's yes and before the message goes. Her yes
	// was for other readers, so the message stays, even once they are back.
	dana.agent = "planner"
	changes := []struct {
		why     string
		route   userFlSupportRoute
		refusal sidecar.SupportRefusal
	}{
		{why: "a route that adds a company its notice does not name", route: userFlSupportRoute{summary: userFlPersonReads, company: userFlTriager, version: 1}},
		{why: "a notice revised in place", route: userFlSupportRoute{summary: "A person on URnetwork's support team reads this message.", version: 1, revision: 1}},
		{why: "a new notice Dana has not accepted", route: userFlSupportRoute{summary: userFlTriageReads, company: userFlTriager, version: 2}, refusal: sidecar.SupportRefusalDisclosureRequired},
	}
	if schedule.pick(2) == 1 {
		changes[0], changes[1] = changes[1], changes[0]
	}
	for i, change := range changes {
		ask := dana.ask(t, ctx, fmt.Sprintf("The recorded workspace opened, check %d.", i+1), dana.inRun())
		dana.decide(t, ctx, ask, sdk.SidecarDecisionApprove)
		stayed = append(stayed, ask)
		policy.publish(t, &change.route)
		dana.requireDelivered(t, change.why)
		dana.requireRefused(t, ctx, dana.laptop, change.why, change.refusal)
		if i < len(changes)-1 {
			policy.publish(t, route)
			dana.requireDelivered(t, change.why+", then the first readers again")
		}
	}
	// Dana accepts the new notice, and the evidence is still the old notice's.
	if answer := userHelpPersonSend(t, dana.phone.app, composed); answer.Refusal != sidecar.SupportRefusalDisclosureRequired {
		t.Fatalf("the composer sent under a notice Dana has not accepted: %+v", answer)
	}
	dana.acknowledge(t, ctx, userFlTriageReads)
	dana.requireRefused(t, ctx, dana.laptop, "with evidence of the earlier notice", "")
	sendSafetySupportReport(ctx, t, dana.service, dana.phone, composed)
	dana.delivered++
	dana.requireDelivered(t, "under the new notice")
	dana.requireRecorded(t, ctx, went, stayed)
}

// A Team's floor over every member's agents, with a company's model reading
// beside the person. Dana owns the Team and Omar is a member.
func checkUserFlTeamFloor(t testing.TB, ctx context.Context, world *World) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = "floor-support"
	settings.Tags = nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	owner := team.Owner.Devices()
	person, err := world.NewPerson(ctx, "omar-floor")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, owner[0], person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, owner[0], member); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddMemberDevices(ctx, member, invite, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.SaveAclPolicy(ctx, owner[0], `{"evidenceDefault":["device"]}`); err != nil {
		t.Fatal(err)
	}
	policy := newUserFlSupportPolicy(t, "user-fl-team", &userFlSupportRoute{summary: userFlTriageReads, company: userFlTriager, version: 1})
	// The signed list names the company. The notice says only that a model's provider reads.
	line, err := policy.store.SupportLine()
	if err != nil || len(line.Subprocessors) != 1 || line.Subprocessors[0].Name != userFlTriager {
		t.Fatalf("the signed route does not name the company that reads: %+v, %v", line, err)
	}
	dana := openUserFlSupporter(t, ctx, world, policy, owner[0], owner[1])
	omar := openUserFlSupporter(t, ctx, world, policy, devices[0], devices[1])
	members := []*userFlSupporter{dana, omar}
	for _, member := range members {
		member.acknowledge(t, ctx, userFlTriageReads)
		sendSafetySupportReport(ctx, t, member.service, member.phone, "The build status needs a correction.")
		member.delivered++
		const first = "The first step completed."
		result, err := member.send(t, ctx, member.laptop, first)
		if err != nil || result.ApprovalId != nil {
			t.Fatalf("a clean message without a Team floor: %+v, %v", result, err)
		}
		member.awaitDelivery(t, ctx, result.ClientRef, first, sidecar.SupportTierAgent, sidecar.SupportApprovedNone)
	}

	if _, err := team.SaveAclPolicy(ctx, owner[0], `{"evidenceDefault":["device"],"compute":{"assurance_floor":"AP","providers":["*"]}}`); err != nil {
		t.Fatal(err)
	}
	asks := []*userFlSupportAsk{}
	for _, member := range members {
		member.awaitRule(t, ctx, sidecar.ComputeModelRuleFloor)
		asks = append(asks, member.ask(t, ctx, "The progress bar was hidden after a restart.", member.inRun()))
	}
	// Dana's yes is for her own agent. Owning the Team gives her no view of Omar's message.
	pending, err := dana.phoneRecord.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range pending {
		if row.Request != nil && row.Request.ApprovalId() == asks[1].id {
			t.Fatal("the Team's Owner was shown a member's message to support")
		}
	}
	dana.decide(t, ctx, asks[0], sdk.SidecarDecisionApprove)
	dana.awaitDelivery(t, ctx, asks[0].ref, asks[0].text, sidecar.SupportTierReleased, sidecar.SupportApprovedPerson)
	omar.requireDelivered(t, "after Dana's yes to her own agent")
	omar.decide(t, ctx, asks[1], sdk.SidecarDecisionDeny)
	omar.requireDelivered(t, "after Omar declined")
	next := omar.answer(t, ctx, "The progress bar is back.", sdk.SidecarDecisionApprove, omar.inRun())
	declined := dana.answer(t, ctx, "The progress bar is back.", sdk.SidecarDecisionDeny, dana.inRun())
	dana.requireRecorded(t, ctx, asks[:1], []*userFlSupportAsk{declined})
	omar.requireRecorded(t, ctx, []*userFlSupportAsk{next}, asks[1:])
}

// Render only in the private frontend namespace. Use independent Node
// processes so no Vite module or browser state can cross between the two runs.
func TestE2eUserFl10(t *testing.T) {
	schedule := readUserFlSchedule(t, "FL-10", "node", "headless")
	frontend := site1Input(t, "UR_SITE1_FRONTEND_ROOT")
	chromium := site1Input(t, "SIDECAR_CHROMIUM")
	site1Private(t)
	script := site1Read(t, filepath.Join("testdata", "fl", "readers.mjs"))
	for mode, rows := range map[string]int{"dark": 5, "preview": 7} {
		checkUserFlReaderTables(t, frontend, chromium, script, mode, rows)
	}
	schedule.report(t)
}

// Serves the site to a headless browser and reads both pages' tables: dark as
// the release holds them, preview as they stand once the hold is lifted.
func checkUserFlReaderTables(t *testing.T, frontend, chromium string, script []byte, mode string, rows int) {
	t.Helper()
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
	if err != nil || !bytes.Contains(data, fmt.Appendf(nil, "FL-10 %s bot=1 security=6 rows=%d\n", mode, rows)) {
		t.Fatalf("the private site did not verify the %s reader tables: %v\n%s", mode, err, data)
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

// The first task to a harness shows its lab's text whole, though the install
// named the company, and only Dana's own yes to that text covers it. Every
// text of a route whose reader is a lab says which setting keeps work out of
// the lab's training, or that the lab doesn't say.
func TestE2eUserFl9(t *testing.T) {
	requireUserSdkFixture(t)
	schedule := readUserFlSchedule(t, "FL-9", "hosted")
	checkUserFlTrainingPages(t)
	disclosures := readSafetySettingsDisclosureFixture(t)
	readers := readUserFlReaders(t)
	executable := buildUserGatewayUr(t)
	// What each text says of the lab's setting, where it is and how it starts.
	facts := map[string][]string{
		"harness:claude":  {"while \"Help Improve our AI models\" is on, under Settings › Privacy, and keeps them up to 5 years"},
		"harness:codex":   {"while \"Improve the model for everyone\" is on, under ChatGPT's Settings › Data controls, as it is by default on Free, Plus and Pro"},
		"harness:grok":    {"\"Improve the model\", under Settings › Data Controls, its default not stated", "doesn't say where Grok Build's choice is"},
		"harness:agy":     {"Unless you turn off Enable Telemetry, under Antigravity's Settings › Account", "Google doesn't say whether it starts on"},
		"harness:gemini":  {"On Gemini Code Assist Standard or Enterprise, or a paid API key, Google doesn't train", "a free API key's are used to improve Google's products, and people may read them"},
		"harness:copilot": {"unless \"Allow GitHub to use my data for AI model training\" is set to Disabled, in your Copilot settings"},
		"plan:chatgpt":    {"while \"Improve the model for everyone\" is on, under Settings › Data controls, as it is by default", "doesn't say whether that covers apps that use your plan"},
		"plan:grok":       {"\"Improve the model\", under Settings › Data Controls", "doesn't say whether that starts on"},
	}
	if _, err := sidecar.ParseComputeDisclosureId("plan:google", sidecar.DefaultComputeDisclosureSettings()); err == nil {
		facts["plan:google"] = []string{"Unless you turn off Enable Telemetry in Antigravity's settings", "staff and contractors may read them"}
	}
	runSafetyDisclosureWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		network, _ := addSafetyDisclosurePair(ctx, t, world, "dana-training")
		core := network.Owner().Sidecar()
		// The laptop has run Dana's agents before, so her member holds the repo
		// their sessions are offered from.
		if registration, err := userBotAgentsClient(t, network.Owner()).RegisterMe(ctx, nil); err != nil || registration == nil {
			t.Fatalf("register Dana's first agent: %v", err)
		}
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
		cli := newUserModelPolicyCli(t, ctx, executable, core, append(methods, userFlRecordedOffers(), userFlSettings(core))...)
		dana := newUserFlHarnessHome(t, cli, "claude", "codex")

		// Both of Dana's surfaces list the same state of the same text.
		listed := func(id string, state string) {
			t.Helper()
			view := safetyRouteView(t, app, id)
			stdout, stderr, err := runUserFlScript(ctx, cli, "disclosures")
			if err != nil {
				t.Fatalf("ur disclosures: %v\n%s", err, stderr)
			}
			lines := strings.Split(stdout, "\n")
			at := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, id+"  ") })
			if at < 0 || !strings.HasPrefix(lines[at], fmt.Sprintf("%s  version %d  ", id, view.Version)) || !strings.HasSuffix(lines[at], "  "+state) ||
				lines[at+1] != "    "+view.Summary {
				t.Fatalf("ur disclosures does not list %s version %d as %q over its summary:\n%s", id, view.Version, state, stdout)
			}
		}
		labs := map[string]bool{}
		for _, entry := range disclosures {
			if !strings.HasPrefix(entry.Id, "harness:") && !strings.HasPrefix(entry.Id, "plan:") {
				continue
			}
			words, known := facts[entry.Id]
			if !known {
				t.Errorf("%s is read by a lab and no training fact of it is checked", entry.Id)
				continue
			}
			labs[entry.Id] = true
			shown := safetyRouteView(t, app, entry.Id)
			if !shown.Asks || shown.Covered || shown.Acknowledged != 0 || shown.Version != entry.Version || shown.Label != sidecar.ComputeLabelNone {
				t.Fatalf("%s was already acknowledged or mislabeled", entry.Id)
			}
			text := strings.Join(shown.Exposed, "\n")
			if binary, harness := strings.CutPrefix(entry.Id, "harness:"); harness &&
				!strings.Contains(text, readers[binary].harness+" also reads your files, mail and history through ur's tools whenever it asks for them") {
				t.Errorf("%s lost what the harness reads through ur", entry.Id)
			}
			for _, word := range words {
				if !strings.Contains(text, word) {
					t.Errorf("%s omitted %s", entry.Id, word)
				}
			}
			listed(entry.Id, "not acknowledged")
		}
		if len(labs) != len(facts) {
			t.Fatalf("the policy has the texts of %v alone", slices.Sorted(maps.Keys(labs)))
		}

		// Reads down to the question under the whole text, which nothing before it answered.
		const accept = "Accept this disclosure for your account? [y/N] "
		ask := func(binary string) (*userFlTypedCommand, *sidecar.ComputeDisclosureView) {
			t.Helper()
			view := safetyRouteView(t, app, "harness:"+binary)
			terminal := openUserFlCommand(t, ctx, cli, "run", "--model=harness/"+binary+"/recorded", "review this recorded task")
			text := terminal.await(t, accept)
			if view.Covered || !strings.Contains(text, view.TerminalText()) || strings.Contains(text, "Send a task to") {
				t.Fatalf("the first task to %s did not ask under its whole text:\n%s", binary, text)
			}
			return terminal, view
		}
		unanswered := func(view *sidecar.ComputeDisclosureView) {
			t.Helper()
			if after := safetyRouteView(t, app, view.Id); after.Acknowledged != view.Acknowledged || after.Covered {
				t.Fatalf("%s was acknowledged without Dana's yes", view.Id)
			}
		}
		decline := func(binary string) {
			t.Helper()
			terminal, view := ask(binary)
			terminal.answer(t, "n")
			if text, err := terminal.finish(t); err == nil || !strings.Contains(text, "disclosure_required") || strings.Contains(text, "Send a task to") {
				t.Fatalf("ur run after a declined text: %v\n%s", err, text)
			}
			unanswered(view)
		}
		// Once a text is accepted, the next task goes straight to its own question.
		covered := func(binary string) {
			t.Helper()
			terminal := openUserFlCommand(t, ctx, cli, "run", "--model=harness/"+binary+"/recorded", "review this recorded task")
			if text := terminal.await(t, "[y/N] "); !strings.Contains(text, "Send a task to ") || strings.Contains(text, "Accept this disclosure") {
				t.Fatalf("an accepted text was asked again before a task to %s:\n%s", binary, text)
			}
			terminal.answer(t, "n")
			if text, err := terminal.finish(t); err == nil || !strings.Contains(text, "the request was canceled") {
				t.Fatalf("a task Dana did not send: %v\n%s", err, text)
			}
		}

		before := userFlTree(t, dana.home)
		binaries := []string{"claude", "codex"}
		for i, binary := range binaries {
			install := openUserFlCommand(t, ctx, cli, "install", binary)
			if text := install.await(t, "[y/N] "); !strings.Contains(text, readers[binary].line()+"\n") {
				t.Fatalf("ur install %s left out its reader line:\n%s", binary, text)
			}
			install.answer(t, "y")
			if text, err := install.finish(t); err != nil {
				t.Fatalf("ur install %s: %v\n%s", binary, err, text)
			}
			dana.requireInstalled(t, before, binaries[:i+1]...)
			listed("harness:"+binary, "not acknowledged")
		}
		if schedule.interrupts() {
			terminal, view := ask(binaries[schedule.pick(len(binaries))])
			terminal.kill()
			unanswered(view)
			schedule.faults++
		}
		for _, binary := range binaries {
			decline(binary)
		}

		// Dana accepts one text in her terminal and the other in the app.
		terminal := openUserFlCommand(t, ctx, cli, "disclosures", "ack", "harness:claude")
		claude := safetyRouteView(t, app, "harness:claude")
		if text := terminal.await(t, "or anything else for Not now: "); !strings.Contains(text, claude.TerminalText()) {
			t.Fatalf("ur disclosures ack did not show the whole text:\n%s", text)
		}
		terminal.answer(t, "I understand")
		if text, err := terminal.finish(t); err != nil || !strings.Contains(text, fmt.Sprintf("acknowledged harness:claude version %d\n", claude.Version)) {
			t.Fatalf("ur disclosures ack harness:claude: %v\n%s", err, text)
		}
		codex := safetyRouteView(t, app, "harness:codex")
		if codex.Covered {
			t.Fatal("accepting Claude Code's text covered Codex's")
		}
		if err := app.AckDisclosure("harness:codex"); err != nil {
			t.Fatal(err)
		}
		for _, binary := range binaries {
			if view := safetyRouteView(t, app, "harness:"+binary); view.Acknowledged != view.Version || !view.Covered {
				t.Fatalf("Dana's yes to harness:%s was not kept: %+v", binary, view)
			}
			listed("harness:"+binary, "acknowledged")
			covered(binary)
		}

		// OpenAI's default changes: a new version, no grace, asked again before Dana's next task to Codex.
		const now = "which starts off in this private fixture"
		revised := slices.Clone(disclosures)
		for i, entry := range revised {
			if entry.Id != "harness:codex" {
				continue
			}
			notice := *entry
			notice.Version = codex.Version + 1
			notice.GraceDays = 0
			notice.SinceMs = world.clock.Now().UnixMilli()
			notice.Locales = slices.Clone(entry.Locales)
			text := *notice.Locales[0]
			text.Exposed = slices.Clone(text.Exposed)
			for j, fact := range text.Exposed {
				text.Exposed[j] = strings.ReplaceAll(fact, "as it is by default on Free, Plus and Pro", now)
			}
			notice.Locales[0] = &text
			revised[i] = &notice
		}
		publish(3, revised)
		changed := safetyRouteView(t, app, "harness:codex")
		if changed.Covered || changed.GraceDays != 0 || changed.Version != codex.Version+1 || !strings.Contains(changed.TerminalText(), now) {
			t.Fatal("the new default did not require immediate review")
		}
		decline("codex")
		covered("claude")
		requireUserDirectCalls(t, world, 0)
	})
	schedule.report(t)
}
