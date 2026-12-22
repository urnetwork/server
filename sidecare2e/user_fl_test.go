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

const (
	userFl1TeeOnly   = "after Dana turned TEE only on"
	userFl1Lifted    = "after Dana turned TEE only off"
	userFlTurnItOff  = "turn TEE only off in Models"
	userFlClaudeName = "Opus 5.5 · Claude Code · " + userFlProject + " on "
)

// Dana's Claude Code and Codex sessions take tasks from her phone. With TEE
// only on they leave her picker, and neither her terminal, her app's composer
// nor her own agent can reach them. With it off again one task starts after
// its disclosure, and a second one asks for no disclosure.
func TestE2eUserFl1(t *testing.T) {
	qualification := readUserFlQualification(t, "FL-1", []string{"hosted"}, userFl1TeeOnly, userFl1Lifted)
	closing := newUserFlRunClose(t, "FL-1")
	runUserFlStack(t, closing, func(t testing.TB, ctx context.Context, stack *userFlStack) {
		phone, laptop := stack.phone, stack.laptop
		capture := stack.world.T3().Net().Capture()
		refusedTask := userFlFixText + " " + capture.CanaryText(userFlRefusedKind)
		startedTask := userFlFixText + " " + capture.CanaryText("a started task")
		note := "The flaky test still waits for you " + capture.CanaryText("an agent's note")
		claude := laptop.open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
		codex := laptop.open(t, ctx, userFlCodex, userFlCodexSession, "codex")
		offers := phone.awaitOffers(t, ctx, userFlClaudeSession, userFlCodexSession)
		held := userFlOfferOf(t, offers, userFlClaudeSession)
		if held.Disclosure == nil || !strings.Contains(strings.Join(strings.Fields(held.Disclosure.Text), " "), userFlTeeOnlyNotice) {
			t.Fatalf("Claude Code's disclosure does not say what TEE only keeps from it: %+v", held.Disclosure)
		}
		claudeName := userFlClaudeName + laptop.device.Name
		open := userFlHarnessRows(phone.picker(t, false))
		if reason, listed := open[claudeName]; len(open) != 2 || !listed || reason != "" {
			t.Fatalf("the picker's sessions before TEE only are %v", open)
		}

		// 1. Beside the picker.
		phone.teeOnly(t, true)
		vaultId, path := userFlModelsFile(t, ctx, phone.device)
		qualification.at(t, ctx, stack.store, userFl1TeeOnly, phone.device, vaultId, path)
		listed := phone.picker(t, false)
		if rows := userFlHarnessRows(listed); len(rows) != 0 {
			t.Fatalf("TEE only left sessions in the picker: %v", rows)
		}
		localId := ""
		for _, row := range listed.Rows {
			if row.Disabled != "" {
				t.Fatalf("the picker lists %q, which the phone refuses: %s", row.Name, row.Disabled)
			}
			if row.Local {
				localId = row.Id
			}
		}
		shown := userFlHarnessRows(phone.picker(t, true))
		if len(shown) != 2 || shown[claudeName] != userFlTeeOnlyText {
			t.Fatalf("Show all has the sessions %v", shown)
		}
		for name, reason := range shown {
			if reason != userFlTeeOnlyText {
				t.Fatalf("Show all greys %q with %q", name, reason)
			}
		}

		// 2. Her phone's terminal.
		checkUserFlRunRefused(t, closing, phone.cli.converse(ctx, nil, userFlRunArgs("opus 5.5", refusedTask)...), userFlTeeOnlyText, userFlTurnItOff)

		// Also: the composer's pill still holds the session she had picked.
		request, err := json.Marshal(map[string]any{"offer": held.Id, "task": refusedTask, "when_busy": "queue",
			"disclosure": map[string]any{"id": held.Disclosure.Id, "version": held.Disclosure.Version}})
		if err != nil {
			t.Fatal(err)
		}
		answer, err := phone.app.HarnessRuns().Start(string(request))
		if err == nil || answer != "" || !strings.Contains(err.Error(), "model_refused") || !strings.Contains(err.Error(), userFlTeeOnlyText) ||
			!strings.Contains(err.Error(), userFlTurnItOff) || strings.Contains(err.Error(), refusedTask) {
			t.Fatalf("the composer did not say why it cannot send: %q, %v", answer, err)
		}
		if localId == "" {
			t.Fatal("the composer has no local model to offer instead")
		}
		if err := phone.app.Models().SetPick(string(sidecar.PickerChat), localId, false); err != nil {
			t.Fatalf("choose the phone's own model in the composer: %v", err)
		}
		if picked := phone.picker(t, false); picked.Pick != localId {
			t.Fatalf("the composer's pick is %q, want %q", picked.Pick, localId)
		}

		// 3. Her agent, whose run goes on without the harness.
		arguments := func(value any) string {
			data, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		const asked = "Have Claude Code fix the flaky test, and tell me where it stands."
		// an agent says what it understood before it acts (DESIGN-COMPUTE 33.6)
		plan := map[string]any{"goal": asked, "done": "Dana knows where the test stands", "first_pass": []string{asked}, "deadline": "during this run"}
		ends := stack.askAgent(t, ctx, asked,
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: asked}, ToolCalls: []*computetest.ScriptedToolCall{{
				Id: "plan", Name: sidecar.AgentToolWorkPlan, Arguments: arguments(plan)}}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "plan", ToolResultText: "Work plan updated."}, ToolCalls: []*computetest.ScriptedToolCall{{
				Id: "delegate", Name: "harness_run", Arguments: arguments(&sidecar.AttachedTaskInput{Model: "opus 5.5", Effort: "max", Task: refusedTask})}}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "delegate", ToolResultText: "model_refused"}, ToolCalls: []*computetest.ScriptedToolCall{{
				Id: "tell", Name: sidecar.AgentToolSend, Arguments: arguments(&sidecar.AgentSendToolArgs{To: "me", Subject: "The flaky test", Body: note})}}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "tell"}, Text: []string{"I told you where it stands."}})
		checkUserFlAgentRun(t, ctx, phone.device, ends, note)

		// Nothing of it left the phone, and the sessions' next turns are their own.
		if cards := phone.cards(t); len(cards) != 0 {
			t.Fatalf("a refused task opened %d runs", len(cards))
		}
		for _, device := range stack.member.devices {
			if count := userFlRunThreads(t, ctx, device); count != 0 {
				t.Fatalf("%s reads %d threads of refused tasks", device.Name, count)
			}
		}
		for _, session := range []*userFlSession{claude, codex} {
			session.prompt(t, "Look at the build output.")
			if handed := session.finish(t); handed != "" || strings.Contains(session.transcript(t), userFlFixText) {
				t.Fatalf("%s received a task under TEE only: %q", session.binary, handed)
			}
		}
		stack.member.checkOrigins(t, ctx)
		requireUserFlBrokerIdle(t, stack.world)

		// 4. Off again, from the terminal.
		phone.cli.setModels(t, ctx, "--tee-only=off")
		qualification.at(t, ctx, stack.store, userFl1Lifted, phone.device, vaultId, path)
		phone.awaitOffers(t, ctx, userFlClaudeSession, userFlCodexSession)
		send := userFlAnswer{question: "Send a task to ", reply: "y"}
		first := phone.runInSession(t, ctx, claude, "opus 5.5", startedTask,
			userFlAnswer{question: "harness:claude  v" + strconv.FormatUint(uint64(held.Disclosure.Version), 10), reply: "y"}, send)
		second := phone.runInSession(t, ctx, claude, "opus 5.5", "check the test once more", send)
		if first.Device != laptop.device.Name || first.Session != userFlClaudeSession || first.Harness != held.Harness || first.Id == second.Id {
			t.Fatalf("the phone's card names another session: %+v", first)
		}
		if strings.Contains(claude.transcript(t), refusedTask) || strings.Contains(codex.transcript(t), userFlFixText) {
			t.Fatal("a session holds a task it was never sent")
		}
		stack.member.checkOrigins(t, ctx, first.Id, second.Id)
		requireUserFlBrokerIdle(t, stack.world)
		closing.Effects().Did(userFlRunEffect, first.Id)
		closing.Effects().Did(userFlRunEffect, second.Id)
		claude.close(t)
		codex.close(t)
		claude.show(t, closing, startedTask)
		closing.Screens().Showed("phone", "her agent's note", note)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// Checks the agent's calls after its plan: harness_run refused with the cause
// and the way out, and its note to Dana sent after it.
func checkUserFlAgentRun(t testing.TB, ctx context.Context, device *userFlDevice, ends map[string]*sidecar.HarnessEvent, note string) {
	t.Helper()
	delegate, tell := ends["delegate"], ends["tell"]
	if len(ends) != 3 || ends["plan"] == nil || delegate == nil || tell == nil {
		t.Fatalf("the agent ended %d tool calls", len(ends))
	}
	var refused, failed bool
	refusal := string(delegate.Field("result"))
	if !delegate.Decode("isError", &refused) || !refused || !strings.Contains(refusal, "model_refused") ||
		!strings.Contains(refusal, userFlTeeOnlyText) || !strings.Contains(refusal, userFlTurnItOff) {
		t.Fatalf("the agent's harness_run was not refused with its cause: %s", refusal)
	}
	var sent struct {
		Details sidecar.AgentSendToolResult `json:"details"`
	}
	if !tell.Decode("isError", &failed) || failed || !tell.Decode("result", &sent) {
		t.Fatalf("the agent's note did not leave: %s", tell.Field("result"))
	}
	repoId, err := sidecar.ParseId(sent.Details.Repo)
	if err != nil {
		t.Fatal(err)
	}
	threadId, err := sidecar.ParseAgentThreadId(sent.Details.Thread)
	if err != nil {
		t.Fatal(err)
	}
	client, err := device.Sidecar().AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	thread, err := client.Thread(ctx, repoId, threadId)
	if err != nil || len(thread.Messages) != 1 || thread.Messages[0].Message.Body != note {
		t.Fatalf("Dana does not have her agent's note: %v", err)
	}
}

const (
	userFl2Floor     = "after Ana set the floor to AP"
	userFl2Providers = "after Ana allowed Claude Code alone"
	userFlNoCodex    = "Your team doesn't allow Codex"
	userFlCodexModel = "harness/codex/gpt-5.5-codex"
)

// Ana's floor and provider list decide which of Bob's own sessions take a task,
// on the phone he asks from and again in the laptop's daemon, which a release
// before the asking check still has to pass.
func TestE2eUserFl2(t *testing.T) {
	qualification := readUserFlQualification(t, "FL-2", []string{"hosted"}, userFl2Floor, userFl2Providers)
	closing := newUserFlRunClose(t, "FL-2")
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	openUserFlHarnessPaths(t)
	texts := userFlHarnessDisclosures(t)
	runUserFlWorld(t, closing, texts, nil, func(ctx context.Context, t testing.TB, world *teeComputeWorld) {
		team := newUserFlTeam(t, ctx, world, executable)
		devices := team.join(t, ctx, world, "bob", "bob-phone", "bob-laptop", "bob-old-laptop")
		bob := setUpUserFlMember(t, ctx, world, nil, devices...)
		bob.closeRuns(closing)
		phone, laptop, old := newUserFlPhone(t, ctx, executable, devices[0]), newUserFlLaptop(t, ctx, executable, devices[1], nil), devices[2]
		laptop.install(t, ctx, userFlClaude)
		laptop.install(t, ctx, userFlCodex)
		claude := laptop.open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
		codex := laptop.open(t, ctx, userFlCodex, userFlCodexSession, "codex")
		phone.awaitOffers(t, ctx, userFlClaudeSession, userFlCodexSession)
		tagged, err := team.AddTagged(ctx, team.ana.t3, "ci", 1)
		if err != nil {
			t.Fatalf("add the tagged CI runner: %v", err)
		}
		runner := newUserModelPolicyCli(t, ctx, executable, tagged[0].Sidecar(), userFlPersonMethods()...)
		checkRunner := func() {
			t.Helper()
			ended := runner.converse(ctx, nil, userFlRunArgs("opus 5.5", userFlFixText)...)
			if ended.err == nil || !strings.Contains(ended.output, "not_own_device") || strings.Contains(ended.output, "[y/N]") {
				t.Fatalf("the CI runner's task was not refused as another device's: %v\n%s", ended.err, ended.output)
			}
		}
		capture := world.T3().Net().Capture()
		startedTask := userFlFixText + " " + capture.CanaryText("a started task")
		refusedTask := userFlFixText + " " + capture.CanaryText(userFlRefusedKind)
		// The daemon's own check, past an asking device that has none.
		daemonRefuses := func(session *userFlSession, why string) {
			t.Helper()
			session.prompt(t, "Look at the build output.")
			run := sidecar.SendAttachedBeforeModelCheckForTest(ctx, t, old.Sidecar(), session.binary, refusedTask)
			closing.Effects().Refused(userFlRunEffect, run)
			card := phone.await(t, ctx, run, "failed")
			if !strings.Contains(card.Reason, "model_refused") || !strings.Contains(card.Reason, why) {
				t.Fatalf("the session's daemon refused with %q, want %q", card.Reason, why)
			}
			checkUserFlRefusedThread(t, ctx, old, run, why)
			if handed := session.finish(t); handed != "" {
				t.Fatalf("%s received a refused task: %q", session.binary, handed)
			}
		}
		rows := func(want map[string]string) {
			t.Helper()
			open := map[string]string{}
			for name, reason := range want {
				if reason == "" {
					open[name] = ""
				}
			}
			if got := userFlHarnessRows(phone.picker(t, true)); !maps.Equal(got, want) {
				t.Fatalf("Show all has the sessions %v, want %v", got, want)
			}
			if got := userFlHarnessRows(phone.picker(t, false)); !maps.Equal(got, open) {
				t.Fatalf("the picker has the sessions %v, want %v", got, open)
			}
		}
		names := map[string]string{}
		for name := range userFlHarnessRows(phone.picker(t, true)) {
			if name == userFlClaudeName+laptop.device.Name {
				names[userFlClaude] = name
			} else {
				names[userFlCodex] = name
			}
		}
		if len(names) != 2 {
			t.Fatalf("the phone names the sessions %v", names)
		}
		vaultId, path := bob.vaultId, sidecar.MemberHarnessConfigPath
		store := &userPlanHostedStore{world: world.World}
		phone.teeOnly(t, false)

		// 1. A floor of AP.
		team.push(t, ctx, "AP", []string{"*"}, devices...)
		qualification.at(t, ctx, store, userFl2Floor, phone.device, vaultId, path)
		rows(map[string]string{names[userFlClaude]: userFlFloorText, names[userFlCodex]: userFlFloorText})
		checkUserFlRunRefused(t, closing, phone.cli.converse(ctx, nil, userFlRunArgs("opus 5.5", refusedTask)...), userFlFloorText, "Choose one of those models")
		if cards := phone.cards(t); len(cards) != 0 {
			t.Fatalf("a refused task opened %d runs", len(cards))
		}
		checkRunner()

		// 2. Claude Code is on the list and Codex is not.
		team.push(t, ctx, "none", []string{"chutes", "harness:claude"}, devices...)
		qualification.at(t, ctx, store, userFl2Providers, phone.device, vaultId, path)
		rows(map[string]string{names[userFlClaude]: "", names[userFlCodex]: userFlNoCodex})
		disclosure := userFlAnswer{question: "harness:claude  v", reply: "y"}
		send := userFlAnswer{question: "Send a task to ", reply: "y"}
		first := phone.runInSession(t, ctx, claude, "opus 5.5", startedTask, disclosure, send)
		checkUserFlRunRefused(t, closing, phone.cli.converse(ctx, nil, userFlRunArgs(userFlCodexModel, refusedTask)...), userFlNoCodex, "Choose an allowed provider")
		daemonRefuses(codex, userFlNoCodex)

		// Bob's own TEE only is the stricter of the two, on both sides.
		phone.teeOnly(t, true)
		checkUserFlRunRefused(t, closing, phone.cli.converse(ctx, nil, userFlRunArgs("opus 5.5", refusedTask)...), userFlTeeOnlyText, userFlTurnItOff)
		daemonRefuses(claude, userFlTeeOnlyText)
		phone.teeOnly(t, false)

		// 3. The floor again, against the laptop that does not check.
		team.push(t, ctx, "AP", []string{"chutes", "harness:claude"}, devices...)
		daemonRefuses(claude, userFlFloorText)

		// Also: every provider, and the CI runner under no floor at all.
		team.push(t, ctx, "none", []string{"*"}, devices...)
		rows(map[string]string{names[userFlClaude]: "", names[userFlCodex]: ""})
		second := phone.runInSession(t, ctx, codex, userFlCodexModel, "check the test once more",
			userFlAnswer{question: "harness:codex  v", reply: "y"}, send)
		third := phone.runInSession(t, ctx, claude, "opus 5.5", "check it in Claude Code too", send)
		checkRunner()
		for _, session := range []*userFlSession{claude, codex} {
			if strings.Contains(session.transcript(t), refusedTask) {
				t.Fatalf("%s holds a refused task", session.binary)
			}
		}
		bob.checkOrigins(t, ctx, first.Id, second.Id, third.Id)
		requireUserFlBrokerIdle(t, world)
		for _, run := range []userFlCard{first, second, third} {
			closing.Effects().Did(userFlRunEffect, run.Id)
		}
		claude.close(t)
		codex.close(t)
		claude.show(t, closing, startedTask)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

const (
	userFl3Waiting = "after Dana turned TEE only on with a task waiting"
	userFl3Lifted  = "after Dana turned TEE only off again"
)

// A task that waits on a busy session is checked again when the session frees:
// TEE only turned on meanwhile refuses it, and the phone's card says so.
func TestE2eUserFl3(t *testing.T) {
	qualification := readUserFlQualification(t, "FL-3", []string{"hosted"}, userFl3Waiting, userFl3Lifted)
	closing := newUserFlRunClose(t, "FL-3")
	runUserFlStack(t, closing, func(t testing.TB, ctx context.Context, stack *userFlStack) {
		phone, laptop := stack.phone, stack.laptop
		capture := stack.world.T3().Net().Capture()
		waitingTask := userFlFixText + " " + capture.CanaryText(userFlRefusedKind)
		startedTask := userFlFixText + " " + capture.CanaryText("a started task")
		claude := laptop.open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
		claude.prompt(t, "Look at the build output.")

		// 1. The task waits on the busy session.
		offer := phone.awaitBusy(t, ctx, userFlClaudeSession)
		waiting := phone.start(t, offer, waitingTask)
		card := phone.awaitQueued(t, ctx, waiting)
		if card.Device != laptop.device.Name || card.Project != userFlProject || card.Position != 1 ||
			card.Reason != "starts when that session next finishes a turn" {
			t.Fatalf("the waiting task's card reads %+v", card)
		}

		// 2. TEE only goes on while it waits.
		phone.teeOnly(t, true)
		vaultId, path := userFlModelsFile(t, ctx, phone.device)
		qualification.at(t, ctx, stack.store, userFl3Waiting, phone.device, vaultId, path)

		// 3. The turn ends, and the session is handed nothing.
		if handed := claude.finish(t); handed != "" {
			t.Fatalf("the session received the waiting task: %q", handed)
		}
		card = phone.await(t, ctx, waiting, "failed")
		if !strings.Contains(card.Reason, "model_refused") || !strings.Contains(card.Reason, userFlTeeOnlyText) || !strings.Contains(card.Reason, userFlTurnItOff) {
			t.Fatalf("the refused task's card reads %+v", card)
		}
		checkUserFlRefusedThread(t, ctx, phone.device, waiting, userFlTeeOnlyText, "queued")
		stack.member.checkOrigins(t, ctx)

		// Also: off again, a new task starts and the refused one stays refused.
		phone.teeOnly(t, false)
		qualification.at(t, ctx, stack.store, userFl3Lifted, phone.device, vaultId, path)
		claude.prompt(t, "Look at the build output again.")
		offer = phone.awaitBusy(t, ctx, userFlClaudeSession)
		started := phone.start(t, offer, startedTask)
		phone.followInSession(t, ctx, claude, started, startedTask)
		phone.await(t, ctx, waiting, "failed")
		if strings.Contains(claude.transcript(t), waitingTask) {
			t.Fatal("the session received the refused task")
		}
		stack.member.checkOrigins(t, ctx, started)
		requireUserFlBrokerIdle(t, stack.world)
		closing.Effects().Did(userFlRunEffect, started)
		closing.Effects().Refused(userFlRunEffect, waiting)
		claude.close(t)
		claude.show(t, closing, startedTask)
		closing.Screens().Showed("phone", "the waiting task's card", card.Reason)
		closing.Screens().SaysError("phone", "the waiting task's card", userFlTeeOnlyText, userFlTurnItOff)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

const (
	userFl4Refused = "after Dana turned TEE only on"
	userFl4Gateway = "after her session through the gateway read her file"
)

// Under TEE only ur's read tools give a Claude Code session on Dana's own plan
// nothing, and one started with `ur claude` everything, since only its model
// calls go through the gateway to a model in a TEE.
func TestE2eUserFl4(t *testing.T) {
	qualification := readUserFlQualification(t, "FL-4", []string{"hosted", "store"}, userFl4Refused, userFl4Gateway)
	closing := newUserFlToolClose(t, "FL-4")
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	texts := userFlHarnessDisclosures(t)
	if qualification.onStore() {
		runUserFl4Store(t, closing, executable, texts, qualification)
		return
	}
	runUserFlWorld(t, closing, texts, configureUserFlGatewayWorld, func(ctx context.Context, t testing.TB, world *teeComputeWorld) {
		capture := world.T3().Net().Capture()
		content := newUserFl4Content(capture)
		network := world.addNetwork(ctx, "dana", 2, world.configureDirectDevice)
		smoke := defaultWorldSmokeSettings()
		smoke.Mail.Subject, smoke.Mail.Body = userFl4Subject, content.mail
		if err := worldAgeNetwork(ctx, network.NetworkId, smoke.Mail.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), string(userFl4Policy(t, smoke.Mail.AclGrants))); err != nil {
			t.Fatal(err)
		}
		mailbox := worldSmokeMailInbound(t, world.World, smoke, network)
		rehearsal, err := world.AwaitMailMessage(ctx, mailbox.Reader, mailbox.Mail, smoke.Mail.Subject, nil, smoke.Mail.Mail)
		if err != nil {
			t.Fatal(err)
		}
		code := deliverUserFlMail(t, ctx, world.World, mailbox, userFl4CodeSubject, content.codeMail)
		place := &userFlPlace{world: world, store: &userPlanHostedStore{world: world.World}, networkId: sidecar.Id(network.NetworkId),
			member: setUpUserFlMember(t, ctx, world, nil, userFlDevicesOf(t, network.Clients...)...),
			share: func(t testing.TB, ctx context.Context) sidecar.Id {
				t.Helper()
				repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
				if err != nil {
					t.Fatal(err)
				}
				awaitWorldRepoKeys(t, ctx, world.World, network, repoId)
				return repoId
			},
			closing: closing,
		}
		runUserFl4(t, ctx, executable, qualification, place, content,
			newUserFlMail(t, rehearsal.Read.RepoId, rehearsal.Entry.Entry, mcp.McpTrustUntrusted),
			newUserFlMail(t, code.Read.RepoId, code.Entry.Entry, mcp.McpTrustUntrusted))
	})
}

const (
	userFl4Subject     = "Rehearsal time"
	userFl4CodeSubject = "Your sign-in code"
)

// What Dana keeps: her file, and the two messages in her mailbox.
type userFl4Content struct {
	file     string
	mail     string
	code     string
	codeMail string
}

func newUserFl4Content(capture *sidecartest.PrivacyCapture) *userFl4Content {
	const code = "482913"
	return &userFl4Content{
		file: "Harpsichord rehearsal in the east hall " + capture.CanaryText("a file's text"),
		mail: "The private rehearsal room is room 614. " + capture.CanaryText("a message's text"),
		code: code, codeMail: "Your sign-in code is " + code + ".",
	}
}

// Dana's policy: her mail as the grants give it, and every provider, since
// TEE only is her own setting here.
func userFl4Policy(t testing.TB, grants []string) []byte {
	t.Helper()
	rows := []json.RawMessage{}
	for _, grant := range grants {
		rows = append(rows, json.RawMessage(grant))
	}
	return userFlPolicy(t, map[string]any{"providers": []string{"*"}}, map[string]any{"grants": rows})
}

func runUserFl4(t testing.TB, ctx context.Context, executable string, qualification *userFlQualification, place *userFlPlace, content *userFl4Content,
	message, signIn *userFlMail) {
	t.Helper()
	world, member := place.world, place.member
	place.fund(t, ctx)
	document := place.newDocument(t, ctx, content.file)

	laptop := newUserFlLaptop(t, ctx, executable, member.devices[0], member.infers[0].Router)
	for _, tier := range []string{"opus", "sonnet", "haiku"} {
		laptop.cli.setModels(t, ctx, userFlTierArgs(userFlClaude, tier)...)
	}
	laptop.install(t, ctx, userFlClaude, "--gateway")
	laptop.cli.setModels(t, ctx, "--tee-only=on")
	vaultId, path := userFlModelsFile(t, ctx, laptop.device)
	qualification.at(t, ctx, place.store, userFl4Refused, laptop.device, vaultId, path)

	// 1. A session on her own plan.
	own := laptop.open(t, ctx, userFlClaude, "dana-own-plan", "claude")
	own.prompt(t, "Where is the rehearsal?")
	refused := func() {
		t.Helper()
		for _, call := range []*userFlToolCall{document.read, message.read, document.search} {
			own.toolRefused(t, call, userFlTeeOnlyText, userFlGatewayRemedy, content.file, content.mail)
		}
	}
	refused()
	place.checkWrite(t, ctx, own)
	laptop.vendor.checkBlind(t, own.asks, content.file, content.mail)

	// 2. ur status names it with the fix.
	laptop.checkStatus(t, ctx, place.closing, userFlClaude, userFlTeeOnlyText, userFlGatewayRemedy, 1, content.file, content.mail)

	// 3. The same calls from a session started with ur claude.
	const gatewayCalls = 7
	scriptUserFlTeeCalls(t, world, gatewayCalls)
	vendorCalls := laptop.vendor.count()
	gateway := laptop.open(t, ctx, userFlClaude, "dana-gateway", "ur", "claude")
	if reply := gateway.prompt(t, "Where is the rehearsal?"); reply.Answer != userFlTeeAnswer {
		t.Fatalf("the gateway session's model answered %q", reply.Answer)
	}
	document.check(t, gateway)
	if text := message.text(t, gateway); text != content.mail {
		t.Fatalf("the gateway session read another message: %q", text)
	}
	qualification.at(t, ctx, place.store, userFl4Gateway, laptop.device, vaultId, path)

	// Also: a sign-in code stays withheld until Dana allows it.
	if text := signIn.text(t, gateway); strings.Contains(text, content.code) || !strings.HasPrefix(text, "a sign-in code from ") || !strings.HasSuffix(text, "(withheld)") {
		t.Fatalf("the sign-in code was not withheld: %q", text)
	}
	if userFlTeeSaw(world, content.code) {
		t.Fatal("the TEE model was given a withheld sign-in code")
	}
	laptop.cli.setModels(t, ctx, "--sign-in-mail=allow")
	if text := signIn.text(t, gateway); !strings.Contains(text, content.code) {
		t.Fatalf("the sign-in code is withheld after Dana allowed it: %q", text)
	}
	laptop.cli.setModels(t, ctx, "--sign-in-mail=withhold")
	if text := signIn.text(t, gateway); strings.Contains(text, content.code) {
		t.Fatal("the sign-in code is given after Dana withheld it again")
	}
	place.checkTeeCalls(t, ctx, gateway, content.file, content.mail, content.code)
	if calls := laptop.vendor.count(); calls != vendorCalls {
		t.Fatalf("the gateway session sent the vendor's API %d requests", calls-vendorCalls)
	}

	// The gateway's session lends the other one nothing.
	laptop.checkStatus(t, ctx, place.closing, userFlClaude, userFlTeeOnlyText, userFlGatewayRemedy, 1, content.file, content.mail)
	refused()
	laptop.vendor.checkBlind(t, own.asks, content.file, content.mail, content.code)

	// Also: TEE only off gives the first session the tools at its next call.
	laptop.cli.setModels(t, ctx, "--tee-only=off")
	document.check(t, own)
	if text := message.text(t, own); text != content.mail {
		t.Fatalf("the own-plan session read another message: %q", text)
	}
	laptop.checkStatus(t, ctx, place.closing, userFlClaude, userFlTeeOnlyText, userFlGatewayRemedy, 0)
	if laptop.vendor.count() != own.asks || !laptop.vendor.saw(0, content.file) || !laptop.vendor.saw(0, content.mail) {
		t.Fatal("the vendor's API never saw what the lifted rule gives its session")
	}
	own.close(t)
	gateway.close(t)
	member.checkSessions(t, ctx, 0, 1, gateway.asks, own, gateway)
	own.show(t, place.closing, content.file, content.mail)
	gateway.show(t, place.closing, content.file, content.mail)
	place.closing.finish(ctx, t)
	qualification.complete()
}

const (
	userFl5Floor   = "after Ana set the floor to AP"
	userFl5Gateway = "after Bob's session through the gateway read the report"
)

// Ana's floor holds the team's files back from Bob's Codex on his own ChatGPT
// plan, whatever his own setting, and gives them to the same Codex once its
// model calls go through the gateway. A Community network has one member (a
// Team tier invites another), so on the store Ana's own Codex meets her floor.
func TestE2eUserFl5(t *testing.T) {
	qualification := readUserFlQualification(t, "FL-5", []string{"hosted", "store"}, userFl5Floor, userFl5Gateway)
	closing := newUserFlToolClose(t, "FL-5")
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	texts := userFlHarnessDisclosures(t)
	if qualification.onStore() {
		runUserFl5Store(t, closing, executable, texts, qualification)
		return
	}
	runUserFlWorld(t, closing, texts, configureUserFlGatewayWorld, func(ctx context.Context, t testing.TB, world *teeComputeWorld) {
		capture := world.T3().Net().Capture()
		team := newUserFlTeam(t, ctx, world, executable)
		devices := team.join(t, ctx, world, "bob", "bob-laptop", "bob-phone")
		place := &userFlPlace{world: world, store: &userPlanHostedStore{world: world.World}, networkId: sidecar.Id(team.NetworkId),
			member: setUpUserFlMember(t, ctx, world, nil, devices...),
			share: func(t testing.TB, ctx context.Context) sidecar.Id {
				t.Helper()
				repo, err := team.CreateRepo(ctx, team.ana.t3, protocol.RepoKind_REPO_KIND_GENERAL)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := team.Grant(ctx, team.ana.t3, repo.RepoId(), devices[0].MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
					t.Fatal(err)
				}
				awaitUserFlKeys(t, ctx, append([]*userFlDevice{team.ana}, devices...), repo.RepoId())
				return repo.RepoId()
			},
			closing: closing,
		}
		runUserFl5(t, ctx, executable, qualification, place, capture, team.ana, func(floor string) {
			t.Helper()
			team.push(t, ctx, floor, []string{"*"}, devices...)
		})
	})
}

// owner writes the report and push saves the network's floor.
func runUserFl5(t testing.TB, ctx context.Context, executable string, qualification *userFlQualification, place *userFlPlace,
	capture *sidecartest.PrivacyCapture, owner *userFlDevice, push func(floor string)) {
	t.Helper()
	world, member := place.world, place.member
	report := "The quarterly plan moves to the north office " + capture.CanaryText("a team file's text")
	const reportPath = "reports/plan.txt"
	place.fund(t, ctx)
	repoId := place.share(t, ctx)
	if _, err := owner.Sidecar().EvsClient().Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: reportPath, Content: strings.NewReader(report), Size: int64(len(report))}); err != nil {
		t.Fatal(err)
	}
	call := &userFlToolCall{name: "evs_read", args: map[string]any{"repo": repoId.String(), "path": reportPath}}
	read := func(session *userFlSession) {
		t.Helper()
		var answer struct{ Data struct{ Content string } }
		session.toolAnswer(t, call, &answer)
		if answer.Data.Content != report {
			t.Fatalf("Codex read %q, want Ana's report", answer.Data.Content)
		}
	}

	laptop := newUserFlLaptop(t, ctx, executable, member.devices[0], member.infers[0].Router)
	laptop.cli.setModels(t, ctx, userFlTierArgs(userFlCodex, "model")...)
	laptop.cli.setModels(t, ctx, "--tee-only=off")
	laptop.install(t, ctx, userFlCodex, "--gateway")
	vaultId, path := member.vaultId, sidecar.MemberHarnessConfigPath

	// 1. Codex on the person's own plan, under Ana's floor.
	push("AP")
	qualification.at(t, ctx, place.store, userFl5Floor, laptop.device, vaultId, path)
	const remedy = "codex --profile ur"
	own := laptop.open(t, ctx, userFlCodex, "own-plan", "codex")
	own.prompt(t, "What does the plan say?")
	own.toolRefused(t, call, userFlFloorText, remedy, report)
	laptop.checkStatus(t, ctx, place.closing, userFlCodex, userFlFloorText, remedy, 1, report)
	laptop.vendor.checkBlind(t, own.asks, report)

	// 2. The same read through the gateway.
	scriptUserFlTeeCalls(t, world, 2)
	gateway := laptop.open(t, ctx, userFlCodex, "gateway", "codex", "--profile", "ur")
	if reply := gateway.prompt(t, "What does the plan say?"); reply.Answer != userFlTeeAnswer {
		t.Fatalf("the gateway session's model answered %q", reply.Answer)
	}
	read(gateway)
	qualification.at(t, ctx, place.store, userFl5Gateway, laptop.device, vaultId, path)
	place.checkTeeCalls(t, ctx, gateway, report)
	own.toolRefused(t, call, userFlFloorText, remedy, report)
	laptop.vendor.checkBlind(t, own.asks, report)

	// Also: no floor, and the own plan's session reads again.
	push("none")
	read(own)
	laptop.checkStatus(t, ctx, place.closing, userFlCodex, userFlFloorText, remedy, 0)
	if laptop.vendor.count() != own.asks || !laptop.vendor.saw(0, report) {
		t.Fatal("the vendor's API never saw what the lifted floor gives its session")
	}
	own.close(t)
	gateway.close(t)
	member.checkSessions(t, ctx, 0, 1, gateway.asks, own, gateway)
	own.show(t, place.closing, report)
	gateway.show(t, place.closing, report)
	place.closing.finish(ctx, t)
	qualification.complete()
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
	// Her policy lets the classifier decide, so under the floor nothing but the floor stops it.
	if _, err := world.SaveAclPolicy(ctx, network, laptop, `{"evidenceDefault":["device"],"compute":{"approvals":{"auto":true}}}`); err != nil {
		t.Fatal(err)
	}
	route := &userFlSupportRoute{summary: userFlPersonReads, version: 1}
	policy := newUserFlSupportPolicy(t, "user-fl-personal", route)
	dana := openUserFlSupporter(t, ctx, world, policy, laptop, phone)
	const composed = "The build status needs a correction."

	dana.requireRefused(t, ctx, dana.laptop, "before Dana accepted the notice", sidecar.SupportRefusalDisclosureRequired)
	dana.acknowledge(t, ctx, userFlPersonReads)
	dana.compose(t, ctx, composed)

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
	tainted := dana.taintedRun(t, ctx)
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
		return dana.service.Message(fromPhone.ClientRef) != nil
	})
	dana.delivered++

	dana.agent = "reviewer"
	setUserFlTeeOnly(t, ctx, dana, true)
	// Support's answer to the first approved message is lost after it landed,
	// so the laptop sends it again and it must not land twice.
	lost := dana.service.Party().AddFault(sidecartest.OutsidePartyFaultArgs{Kind: sidecartest.OutsidePartyFaultLoseAnswer, Method: http.MethodPost, Count: 1})
	went := []*userFlSupportAsk{dana.answer(t, ctx, repeated, sdk.SidecarDecisionApprove, harness.send)}
	awaitUserHelp(t, ctx, "the message whose answer was lost to be sent again", func() bool {
		_ = sidecar.PassRecordedSupportFloorForTest(dana.laptop.client)
		return 2 <= dana.service.AttemptCount(went[0].ref)
	})
	if lost.ActedCount() != 1 {
		t.Fatalf("support lost %d answers, want 1", lost.ActedCount())
	}
	dana.requireDelivered(t, "after support's answer was lost")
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
	dana.compose(t, ctx, composed)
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
	// was for other readers, so the message stays. It binds the exact signed
	// notice and route (QD-2129). After another route the message needs a new
	// draft, even once the first is back. A revised notice only leaves the yes
	// without its proof, so the same signed notice lets that message go, once.
	dana.agent = "planner"
	changes := []struct {
		why     string
		route   userFlSupportRoute
		refusal sidecar.SupportRefusal
		resumes bool
	}{
		{why: "a route that adds a company its notice does not name", route: userFlSupportRoute{summary: userFlPersonReads, company: userFlTriager, version: 1}},
		{why: "a notice revised in place", route: userFlSupportRoute{summary: "A person on URnetwork's support team reads this message.", version: 1, revision: 1}, resumes: true},
		{why: "a new notice Dana has not accepted", route: userFlSupportRoute{summary: userFlTriageReads, company: userFlTriager, version: 2}, refusal: sidecar.SupportRefusalDisclosureRequired},
	}
	if schedule.pick(2) == 1 {
		changes[0], changes[1] = changes[1], changes[0]
	}
	for i, change := range changes {
		ask := dana.ask(t, ctx, fmt.Sprintf("The recorded workspace opened, check %d.", i+1), dana.inRun())
		dana.decide(t, ctx, ask, sdk.SidecarDecisionApprove)
		policy.publish(t, &change.route)
		dana.requireDelivered(t, change.why)
		if dana.service.AttemptCount(ask.ref) != 0 {
			t.Fatalf("%s: the approved message was still offered to support", change.why)
		}
		dana.requireRefused(t, ctx, dana.laptop, change.why, change.refusal)
		if i < len(changes)-1 {
			policy.publish(t, route)
		}
		if change.resumes {
			dana.awaitDelivery(t, ctx, ask.ref, ask.text, sidecar.SupportTierReleased, sidecar.SupportApprovedPerson)
			went = append(went, ask)
		} else {
			dana.requireDelivered(t, change.why+", then the readers after it")
			stayed = append(stayed, ask)
		}
	}
	// Dana accepts the new notice, and the evidence is still the old notice's.
	if answer := userHelpPersonSend(t, dana.phone.app, composed); answer.Refusal != sidecar.SupportRefusalDisclosureRequired {
		t.Fatalf("the composer sent under a notice Dana has not accepted: %+v", answer)
	}
	dana.acknowledge(t, ctx, userFlTriageReads)
	dana.requireRefused(t, ctx, dana.laptop, "with evidence of the earlier notice", "")
	dana.compose(t, ctx, composed)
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
	if _, err := team.SaveAclPolicy(ctx, owner[0], `{"evidenceDefault":["device"],"compute":{"approvals":{"auto":true}}}`); err != nil {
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
		member.compose(t, ctx, "The build status needs a correction.")
		const first = "The first step completed."
		result, err := member.send(t, ctx, member.laptop, first)
		if err != nil || result.ApprovalId != nil {
			t.Fatalf("a clean message without a Team floor: %+v, %v", result, err)
		}
		member.awaitDelivery(t, ctx, result.ClientRef, first, sidecar.SupportTierAgent, sidecar.SupportApprovedNone)
	}

	if _, err := team.SaveAclPolicy(ctx, owner[0], `{"evidenceDefault":["device"],"compute":{"approvals":{"auto":true},"assurance_floor":"AP","providers":["*"]}}`); err != nil {
		t.Fatal(err)
	}
	asks := []*userFlSupportAsk{}
	for _, member := range members {
		member.awaitRule(t, ctx, sidecar.ComputeModelRuleFloor)
		asks = append(asks, member.ask(t, ctx, "The progress bar was hidden after a restart.", member.inRun(member.taintedRun(t, ctx))))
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
