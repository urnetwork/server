//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FL uses isolated member vaults and recorded peers. The CLI points at a
// fixture instance. No tool, credential or task goes to an external harness.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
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
	runUserFlStack(t, func(t testing.TB, ctx context.Context, stack *userFlStack) {
		phone, laptop := stack.phone, stack.laptop
		capture := stack.world.T3().Net().Capture()
		refusedTask := userFlFixText + " " + capture.CanaryText("a refused task")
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
		qualification.at(t, ctx, stack.world.World, userFl1TeeOnly, phone.device, vaultId, path)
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
		checkUserFlRunRefused(t, phone.cli.converse(ctx, nil, userFlRunArgs("opus 5.5", refusedTask)...), userFlTeeOnlyText, userFlTurnItOff)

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
		ends := stack.askAgent(t, ctx, "Have Claude Code fix the flaky test, and tell me where it stands.",
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: "Have Claude Code fix"}, ToolCalls: []*computetest.ScriptedToolCall{{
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
		requireUserDirectCalls(t, stack.world, 0)

		// 4. Off again, from the terminal.
		phone.cli.setModels(t, ctx, "--tee-only=off")
		qualification.at(t, ctx, stack.world.World, userFl1Lifted, phone.device, vaultId, path)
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
		requireUserDirectCalls(t, stack.world, 0)
		checkUserFlPrivacy(t, stack.world.World, capture)
		qualification.complete()
	})
}

// Checks the agent's two calls: harness_run refused with the cause and the way
// out, and its note to Dana sent after it.
func checkUserFlAgentRun(t testing.TB, ctx context.Context, device *sidecart3.T3Device, ends map[string]*sidecar.HarnessEvent, note string) {
	t.Helper()
	delegate, tell := ends["delegate"], ends["tell"]
	if len(ends) != 2 || delegate == nil || tell == nil {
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
	thread, err := userBotAgentsClient(t, device).Thread(ctx, repoId, threadId)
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
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	openUserFlHarnessPaths(t)
	texts := userFlHarnessDisclosures(t)
	runSafetyDisclosureWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		publishUserFlTeeModel(t, ctx, world)
		team := newUserFlTeam(t, ctx, world, executable)
		devices := team.join(t, ctx, world, "bob", "bob-phone", "bob-laptop", "bob-old-laptop")
		bob := setUpUserFlMember(t, ctx, world, texts, newUserFlTeePath(t), devices...)
		phone, laptop, old := newUserFlPhone(t, ctx, executable, devices[0]), newUserFlLaptop(t, ctx, executable, devices[1], nil), devices[2]
		laptop.install(t, ctx, userFlClaude)
		laptop.install(t, ctx, userFlCodex)
		claude := laptop.open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
		codex := laptop.open(t, ctx, userFlCodex, userFlCodexSession, "codex")
		phone.awaitOffers(t, ctx, userFlClaudeSession, userFlCodexSession)
		tagged, err := team.AddTagged(ctx, team.ana, "ci", 1)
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
		refusedTask := userFlFixText + " " + capture.CanaryText("a refused task")
		// The daemon's own check, past an asking device that has none.
		daemonRefuses := func(session *userFlSession, why string) {
			t.Helper()
			session.prompt(t, "Look at the build output.")
			run := sidecar.SendAttachedBeforeModelCheckForTest(ctx, t, old.Sidecar(), session.binary, refusedTask)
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
		phone.teeOnly(t, false)

		// 1. A floor of AP.
		team.push(t, ctx, "AP", []string{"*"}, devices...)
		qualification.at(t, ctx, world.World, userFl2Floor, phone.device, vaultId, path)
		rows(map[string]string{names[userFlClaude]: userFlFloorText, names[userFlCodex]: userFlFloorText})
		checkUserFlRunRefused(t, phone.cli.converse(ctx, nil, userFlRunArgs("opus 5.5", refusedTask)...), userFlFloorText, "Choose one of those models")
		if cards := phone.cards(t); len(cards) != 0 {
			t.Fatalf("a refused task opened %d runs", len(cards))
		}
		checkRunner()

		// 2. Claude Code is on the list and Codex is not.
		team.push(t, ctx, "none", []string{"chutes", "harness:claude"}, devices...)
		qualification.at(t, ctx, world.World, userFl2Providers, phone.device, vaultId, path)
		rows(map[string]string{names[userFlClaude]: "", names[userFlCodex]: userFlNoCodex})
		disclosure := userFlAnswer{question: "harness:claude  v", reply: "y"}
		send := userFlAnswer{question: "Send a task to ", reply: "y"}
		first := phone.runInSession(t, ctx, claude, "opus 5.5", startedTask, disclosure, send)
		checkUserFlRunRefused(t, phone.cli.converse(ctx, nil, userFlRunArgs(userFlCodexModel, refusedTask)...), userFlNoCodex, "Choose an allowed provider")
		daemonRefuses(codex, userFlNoCodex)

		// Bob's own TEE only is the stricter of the two, on both sides.
		phone.teeOnly(t, true)
		checkUserFlRunRefused(t, phone.cli.converse(ctx, nil, userFlRunArgs("opus 5.5", refusedTask)...), userFlTeeOnlyText, userFlTurnItOff)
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
		requireUserDirectCalls(t, world, 0)
		checkUserFlPrivacy(t, world.World, capture)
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
	runUserFlStack(t, func(t testing.TB, ctx context.Context, stack *userFlStack) {
		phone, laptop := stack.phone, stack.laptop
		capture := stack.world.T3().Net().Capture()
		waitingTask := userFlFixText + " " + capture.CanaryText("a waiting task")
		startedTask := userFlFixText + " " + capture.CanaryText("a started task")
		claude := laptop.open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
		claude.prompt(t, "Look at the build output.")

		// 1. The task waits on the busy session.
		offer := userFlOfferOf(t, phone.awaitOffers(t, ctx, userFlClaudeSession), userFlClaudeSession)
		waiting := phone.start(t, offer, waitingTask)
		card := phone.await(t, ctx, waiting, "queued")
		if card.Device != laptop.device.Name || card.Project != userFlProject || card.Position != 1 ||
			card.Reason != "starts when that session next finishes a turn" {
			t.Fatalf("the waiting task's card reads %+v", card)
		}

		// 2. TEE only goes on while it waits.
		phone.teeOnly(t, true)
		vaultId, path := userFlModelsFile(t, ctx, phone.device)
		qualification.at(t, ctx, stack.world.World, userFl3Waiting, phone.device, vaultId, path)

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
		qualification.at(t, ctx, stack.world.World, userFl3Lifted, phone.device, vaultId, path)
		claude.prompt(t, "Look at the build output again.")
		offer = userFlOfferOf(t, phone.awaitOffers(t, ctx, userFlClaudeSession), userFlClaudeSession)
		started := phone.start(t, offer, startedTask)
		phone.followInSession(t, ctx, claude, started, startedTask)
		phone.await(t, ctx, waiting, "failed")
		if strings.Contains(claude.transcript(t), waitingTask) {
			t.Fatal("the session received the refused task")
		}
		stack.member.checkOrigins(t, ctx, started)
		requireUserDirectCalls(t, stack.world, 0)
		checkUserFlPrivacy(t, stack.world.World, capture)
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
	skipUserFlStoreVariant(t, "FL-4")
	qualification := readUserFlQualification(t, "FL-4", []string{"hosted"}, userFl4Refused, userFl4Gateway)
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	texts := userFlHarnessDisclosures(t)
	runUserFlGatewayWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		publishUserFlTeeModel(t, ctx, world)
		capture := world.T3().Net().Capture()
		fileText := "Harpsichord rehearsal in the east hall " + capture.CanaryText("a file's text")
		mailText := "The private rehearsal room is room 614. " + capture.CanaryText("a message's text")
		const code = "482913"
		network := world.addNetwork(ctx, "dana", 2, world.configureDirectDevice)
		smoke := defaultWorldSmokeSettings()
		smoke.Mail.Subject, smoke.Mail.Body = "Rehearsal time", mailText
		if err := worldAgeNetwork(ctx, network.NetworkId, smoke.Mail.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), worldAclPolicy(smoke.Mail.AclGrants...)); err != nil {
			t.Fatal(err)
		}
		mailbox := worldSmokeMailInbound(t, world.World, smoke, network)
		rehearsal, err := world.AwaitMailMessage(ctx, mailbox.Reader, mailbox.Mail, smoke.Mail.Subject, nil, smoke.Mail.Mail)
		if err != nil {
			t.Fatal(err)
		}
		message := newUserFlMail(t, rehearsal)
		signIn := newUserFlMail(t, deliverUserFlMail(t, ctx, world.World, mailbox, "Your sign-in code", "Your sign-in code is "+code+"."))
		tee := newUserFlTeePath(t)
		member := setUpUserFlMember(t, ctx, world, texts, tee, network.Clients...)
		world.ledger.allowNetwork(sidecar.Id(network.NetworkId))
		document := newUserFlDocument(t, ctx, world.World, network, fileText)

		laptop := newUserFlLaptop(t, ctx, executable, network.Owner(), member.infers[0].Router)
		for _, tier := range []string{"opus", "sonnet", "haiku"} {
			laptop.cli.setModels(t, ctx, userFlTierArgs(userFlClaude, tier)...)
		}
		laptop.install(t, ctx, userFlClaude, "--gateway")
		laptop.cli.setModels(t, ctx, "--tee-only=on")
		vaultId, path := userFlModelsFile(t, ctx, laptop.device)
		qualification.at(t, ctx, world.World, userFl4Refused, laptop.device, vaultId, path)

		// 1. A session on her own plan.
		own := laptop.open(t, ctx, userFlClaude, "dana-own-plan", "claude")
		own.prompt(t, "Where is the rehearsal?")
		refused := func() {
			t.Helper()
			for _, call := range []*userFlToolCall{document.read, message.read, document.search} {
				own.toolRefused(t, call, userFlTeeOnlyText, userFlGatewayRemedy, fileText, mailText)
			}
		}
		refused()
		checkUserFlWrite(t, ctx, world.World, own, network)
		laptop.vendor.checkBlind(t, own.asks, fileText, mailText)

		// 2. ur status names it with the fix.
		laptop.checkStatus(t, ctx, userFlClaude, userFlTeeOnlyText, userFlGatewayRemedy, 1, fileText, mailText)

		// 3. The same calls from a session started with ur claude.
		const gatewayCalls = 7
		if err := tee.model.Script(userFlTeeTurns(gatewayCalls)...); err != nil {
			t.Fatal(err)
		}
		vendorCalls := laptop.vendor.count()
		gateway := laptop.open(t, ctx, userFlClaude, "dana-gateway", "ur", "claude")
		if reply := gateway.prompt(t, "Where is the rehearsal?"); reply.Answer != userFlTeeAnswer {
			t.Fatalf("the gateway session's model answered %q", reply.Answer)
		}
		document.check(t, gateway)
		if text := message.text(t, gateway); text != mailText {
			t.Fatalf("the gateway session read another message: %q", text)
		}
		qualification.at(t, ctx, world.World, userFl4Gateway, laptop.device, vaultId, path)

		// Also: a sign-in code stays withheld until Dana allows it.
		if text := signIn.text(t, gateway); strings.Contains(text, code) || !strings.HasPrefix(text, "a sign-in code from ") || !strings.HasSuffix(text, "(withheld)") {
			t.Fatalf("the sign-in code was not withheld: %q", text)
		}
		if tee.model.Saw([]byte(code)) {
			t.Fatal("the TEE model was given a withheld sign-in code")
		}
		laptop.cli.setModels(t, ctx, "--sign-in-mail=allow")
		if text := signIn.text(t, gateway); !strings.Contains(text, code) {
			t.Fatalf("the sign-in code is withheld after Dana allowed it: %q", text)
		}
		laptop.cli.setModels(t, ctx, "--sign-in-mail=withhold")
		if text := signIn.text(t, gateway); strings.Contains(text, code) {
			t.Fatal("the sign-in code is given after Dana withheld it again")
		}
		tee.checkSession(t, gateway, fileText, mailText, code)
		if calls := laptop.vendor.count(); calls != vendorCalls {
			t.Fatalf("the gateway session sent the vendor's API %d requests", calls-vendorCalls)
		}

		// The gateway's session lends the other one nothing.
		laptop.checkStatus(t, ctx, userFlClaude, userFlTeeOnlyText, userFlGatewayRemedy, 1, fileText, mailText)
		refused()
		laptop.vendor.checkBlind(t, own.asks, fileText, mailText, code)

		// Also: TEE only off gives the first session the tools at its next call.
		laptop.cli.setModels(t, ctx, "--tee-only=off")
		document.check(t, own)
		if text := message.text(t, own); text != mailText {
			t.Fatalf("the own-plan session read another message: %q", text)
		}
		laptop.checkStatus(t, ctx, userFlClaude, userFlTeeOnlyText, userFlGatewayRemedy, 0)
		if laptop.vendor.count() != own.asks || !laptop.vendor.saw(0, fileText) || !laptop.vendor.saw(0, mailText) {
			t.Fatal("the vendor's API never saw what the lifted rule gives its session")
		}
		own.close(t)
		gateway.close(t)
		member.checkSessions(t, ctx, 0, 1, gateway.asks, own, gateway)
		requireUserDirectCalls(t, world, 0)
		checkUserFlPrivacy(t, world.World, capture)
		qualification.complete()
	})
}

const (
	userFl5Floor   = "after Ana set the floor to AP"
	userFl5Gateway = "after Bob's session through the gateway read the report"
)

// Ana's floor holds the team's files back from Bob's Codex on his own ChatGPT
// plan, whatever his own setting, and gives them to the same Codex once its
// model calls go through the gateway.
func TestE2eUserFl5(t *testing.T) {
	skipUserFlStoreVariant(t, "FL-5")
	qualification := readUserFlQualification(t, "FL-5", []string{"hosted"}, userFl5Floor, userFl5Gateway)
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	texts := userFlHarnessDisclosures(t)
	runUserFlGatewayWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		publishUserFlTeeModel(t, ctx, world)
		capture := world.T3().Net().Capture()
		report := "The quarterly plan moves to the north office " + capture.CanaryText("a team file's text")
		const reportPath = "reports/plan.txt"
		team := newUserFlTeam(t, ctx, world, executable)
		devices := team.join(t, ctx, world, "bob", "bob-laptop", "bob-phone")
		tee := newUserFlTeePath(t)
		bob := setUpUserFlMember(t, ctx, world, texts, tee, devices...)
		world.ledger.allowNetwork(sidecar.Id(team.NetworkId))
		if _, err := team.ana.EvsClient(); err != nil {
			t.Fatal(err)
		}
		repo, err := team.CreateRepo(ctx, team.ana, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.Grant(ctx, team.ana, repo.RepoId(), devices[0].MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
			t.Fatal(err)
		}
		awaitUserFlKeys(t, ctx, append([]*sidecart3.T3Device{team.ana}, devices...), repo.RepoId())
		if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: reportPath, Content: strings.NewReader(report), Size: int64(len(report))}); err != nil {
			t.Fatal(err)
		}
		call := &userFlToolCall{name: "evs_read", args: map[string]any{"repo": repo.RepoId().String(), "path": reportPath}}
		read := func(session *userFlSession) {
			t.Helper()
			var answer struct{ Data struct{ Content string } }
			session.toolAnswer(t, call, &answer)
			if answer.Data.Content != report {
				t.Fatalf("Codex read %q, want Ana's report", answer.Data.Content)
			}
		}

		laptop := newUserFlLaptop(t, ctx, executable, devices[0], bob.infers[0].Router)
		laptop.cli.setModels(t, ctx, userFlTierArgs(userFlCodex, "model")...)
		laptop.cli.setModels(t, ctx, "--tee-only=off")
		laptop.install(t, ctx, userFlCodex, "--gateway")
		vaultId, path := bob.vaultId, sidecar.MemberHarnessConfigPath

		// 1. Codex on his own plan, under Ana's floor.
		team.push(t, ctx, "AP", []string{"*"}, devices...)
		qualification.at(t, ctx, world.World, userFl5Floor, laptop.device, vaultId, path)
		const remedy = "codex --profile ur"
		own := laptop.open(t, ctx, userFlCodex, "bob-own-plan", "codex")
		own.prompt(t, "What does the plan say?")
		own.toolRefused(t, call, userFlFloorText, remedy, report)
		laptop.checkStatus(t, ctx, userFlCodex, userFlFloorText, remedy, 1, report)
		laptop.vendor.checkBlind(t, own.asks, report)

		// 2. The same read through the gateway.
		if err := tee.model.Script(userFlTeeTurns(2)...); err != nil {
			t.Fatal(err)
		}
		gateway := laptop.open(t, ctx, userFlCodex, "bob-gateway", "codex", "--profile", "ur")
		if reply := gateway.prompt(t, "What does the plan say?"); reply.Answer != userFlTeeAnswer {
			t.Fatalf("the gateway session's model answered %q", reply.Answer)
		}
		read(gateway)
		qualification.at(t, ctx, world.World, userFl5Gateway, laptop.device, vaultId, path)
		tee.checkSession(t, gateway, report)
		own.toolRefused(t, call, userFlFloorText, remedy, report)
		laptop.vendor.checkBlind(t, own.asks, report)

		// Also: no floor, and his own plan's session reads again.
		team.push(t, ctx, "none", []string{"*"}, devices...)
		read(own)
		laptop.checkStatus(t, ctx, userFlCodex, userFlFloorText, remedy, 0)
		if laptop.vendor.count() != own.asks || !laptop.vendor.saw(0, report) {
			t.Fatal("the vendor's API never saw what the lifted floor gives its session")
		}
		own.close(t)
		gateway.close(t)
		bob.checkSessions(t, ctx, 0, 1, gateway.asks, own, gateway)
		requireUserDirectCalls(t, world, 0)
		checkUserFlPrivacy(t, world.World, capture)
		qualification.complete()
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
		line.Subprocessors = append(line.Subprocessors, &sidecar.SupportSubprocessor{Name: "Synthetic review provider", Purpose: "test triage", Retention: "none"})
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
