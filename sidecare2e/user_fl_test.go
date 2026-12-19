//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FL uses isolated member vaults and recorded peers. The CLI points at a
// fixture instance. No tool, credential or task goes to an external harness.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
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
		running := inbox.Reader.Sidecar()
		app := net6SdkApp(t, ctx, running, sidecar.DaemonInferMethods(nil))
		session, runs, runId, closeSession := userEnc3Mcp(ctx, t, inbox.Reader, "claude")
		defer closeSession()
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
			userFlBlockedTool(t, ctx, session, "mail_read", message, remedy, body)
			userFlBlockedTool(t, ctx, session, "evs_read", map[string]any{"repo": vaultId.String(), "path": "private.txt"}, remedy, "private.txt")
			userFlBlockedTool(t, ctx, session, "search", map[string]any{"query": "private rehearsal"}, remedy, "private rehearsal")
		}
		denied()
		revoke := bindUserFlGateway(t, ctx, running, runs, runId)
		checkUserEnc3Mailbox(ctx, t, session, inbox.MailboxId, subject, body, other)
		checkUserEnc3BuildReport(ctx, t, world, session, inbox.Network, other)
		revoke()
		denied()
		if err := app.Models().SetSettings(`{"tee_only":false}`); err != nil {
			t.Fatal(err)
		}
		checkUserEnc3Mailbox(ctx, t, session, inbox.MailboxId, subject, body, other)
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
