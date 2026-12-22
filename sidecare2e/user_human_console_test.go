//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Private input at Dana's laptop: its daemon lists what waits, and ur harness opens the takeover that answers it
// (DESIGN-UI CN11, T42; DESIGN-COMPUTE 37.15). The daemon here is the product's own on her laptop's Sidecar, with the
// methods ur daemon serves, and the console is the ur a person installs, in a terminal of its own.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userHumanLaptopName = "dana-laptop"
	userHumanPhoneName  = "dana-phone"
	// how the takeover's last line reads while Submit has the keys
	userHumanSubmitHint = "Enter Submit · ↓ Cancel · Esc return"
	// and while Cancel has them
	userHumanCancelHint = "Enter Cancel · ↑ Submit · Esc return"
)

// userHumanDesk is Dana's laptop with ur daemon on it, her touch as its presence check, and a Harness of its own.
type userHumanDesk struct {
	dana    *userHumanWorld
	core    *sidecar.Sidecar
	cli     *userGatewayCli
	harness *sidecar.Harness
	model   *computetest.ScriptedModel
	touch   *sidecartest.FixturePresenceProvider
	agents  []*userHumanAgent
}

// Opens it, once for a case: names both devices, registers her touch and starts the daemon over executable, which is ur.
func (self *userHumanWorld) openDesk(ctx context.Context, t testing.TB, executable string) *userHumanDesk {
	t.Helper()
	core := self.owner.Sidecar()
	laptopId := core.Identity().SidecarId
	self.nameDevices(ctx, t, map[sidecar.Id]string{laptopId: userHumanLaptopName, self.phone.app.Core().Identity().SidecarId: userHumanPhoneName})
	touch := sidecartest.NewFixturePresenceProvider("dana's laptop", bridge.KeyAlg_KEY_ALG_WEBAUTHN_ES256)
	registered := func() int { return len(self.owner.Follower().Client().State().LiveKeys(laptopId)) }
	before := registered()
	// a pending registration is signed, and the laptop uses the key only once its own copy of the log holds it
	if _, err := core.RegisterPresenceKey(ctx, touch, sidecar.SidecarActConfirmed, nil); err != nil && !errors.Is(err, sidecar.ErrSidecarActPending) {
		t.Fatalf("register Dana's touch on her laptop: %v", err)
	}
	userRecoveryWait(ctx, t, "Dana's touch on her laptop", func() (bool, error) { return before < registered(), nil })

	cli := newUserHumanCli(ctx, t, executable, self)
	cli.daemon.SetPresenceProvider(touch)
	self.owner.SetHumanInputs(sidecar.NewDaemonHumanInputs(&sidecar.DaemonHumanInputsArgs{Provider: cli.daemon.PresenceProvider}))
	for _, method := range slices.Concat(
		sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}), userPlanMethods(ctx), cli.daemon.HarnessMethods(),
		sidecar.ProgramDaemonMethods(cli.daemon), sidecar.ProgramScheduleDaemonMethods(cli.daemon),
		sidecar.DaemonHumanInputMethods(userHumanUnderHarness(core)),
	) {
		if err := cli.daemon.RegisterMethod(method); err != nil {
			t.Fatalf("serve %s: %v", method.Name, err)
		}
	}
	model, err := computetest.NewScriptedModel(nil)
	if err != nil {
		t.Fatal(err)
	}
	harness := userBot4Harness(t, core, model)
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	return &userHumanDesk{dana: self, core: core, cli: cli, harness: harness, model: model, touch: touch}
}

// Has the laptop's model play turns next, after the plan, and hears what its Harness tells its views from now on. The
// run begins at start, nil for one asked by the words the first turn matches.
func (self *userHumanDesk) script(t testing.TB, start *computetest.ScriptedMatch, turns []*computetest.ScriptedTurn) *userHumanAgent {
	t.Helper()
	opened := &userHumanAgent{model: self.model, before: len(self.model.Calls()), changed: make(chan struct{}, 1)}
	planned := userHumanPlanned(t, fmt.Sprintf("laptop-plan-%d", len(self.agents)), turns)
	if start != nil {
		planned[0].Match = start
	}
	if err := self.model.Script(planned...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.harness.Subscribe(func(event *sidecar.HarnessEvent) {
		if line, err := json.Marshal(event); err == nil {
			opened.hear(string(line))
		}
	}))
	self.agents = append(self.agents, opened)
	return opened
}

// Opens an agent on the laptop that plays turns and may use service_call.
func (self *userHumanDesk) newAgent(ctx context.Context, t testing.TB, name string, turns []*computetest.ScriptedTurn) *userHumanAgent {
	t.Helper()
	opened := self.script(t, nil, turns)
	agent, err := self.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: computetest.ScriptedModelDefaultName,
		Tools: []string{sidecar.AgentToolWorkPlan, "service_call"}})
	if err != nil {
		t.Fatalf("open %s on the laptop: %v", name, err)
	}
	opened.agent, opened.agentId = agent, agent.Id().String()
	return opened
}

// Opens a window with ur harness in it on the agent of that name, its environment the laptop's with env.
func (self *userHumanDesk) window(ctx context.Context, t testing.TB, name string, env ...string) *userPar12Console {
	t.Helper()
	command := self.cli.command(ctx, self.cli.executable, "harness", "--agent", name, "--model", computetest.ScriptedModelDefaultName)
	command.Env = slices.Concat(command.Env, env)
	return openUserPar12Console(ctx, t, name, command)
}

// Chooses the one private input that waits, asker's for label, from the window's Needs you.
func (self *userHumanDesk) choose(ctx context.Context, t testing.TB, window *userPar12Console, asker, label string) {
	t.Helper()
	window.await(ctx, t, "one private input under Needs you, the keys still the prompt's", func(screen *userPar12Screen) bool {
		return screen.prompt() == "> " && screen.holds("[Needs you 1]")
	})
	window.open(ctx, t, "Needs you")
	row := fmt.Sprintf("› Private input · %q · for your agent %q", label, asker)
	window.await(ctx, t, "the private input's row", func(screen *userPar12Screen) bool { return screen.holds(row) })
	window.press(t, userPar12Enter)
}

// Opens the takeover of asker's request for label, whose field is empty.
func (self *userHumanDesk) takeover(ctx context.Context, t testing.TB, window *userPar12Console, asker, label string) {
	t.Helper()
	self.choose(ctx, t, window, asker, label)
	window.await(ctx, t, "the takeover with who asks and where the value goes", func(screen *userPar12Screen) bool {
		return screen.prompt() == "> " && screen.holds(fmt.Sprintf("Your agent %q", asker)) && screen.holds(fmt.Sprintf("asks for %q", label)) &&
			screen.holds(fmt.Sprintf("Destination %q", "https://"+userHumanRegistryHost+":443")) && screen.holds(userHumanSubmitHint)
	})
}

// Types value into the open takeover, which shows a mark for each character of it.
func userHumanTyped(ctx context.Context, t testing.TB, window *userPar12Console, value string) {
	t.Helper()
	window.press(t, value)
	masked := "> " + strings.Repeat("•", len([]rune(value)))
	window.await(ctx, t, "the masked value", func(screen *userPar12Screen) bool { return screen.prompt() == masked })
}

// What the newest Coverage of runId counts of the person's private values and inputs, as reader's copy of the vault
// holds it. No Coverage entry of the run holds a text of private.
func userHumanCounts(ctx context.Context, t testing.TB, writer *sidecar.SidecarRecord, reader *sidecar.RecordReader, vaultId, runId sidecar.Id, private ...string) *protocol.PrivateCounts {
	t.Helper()
	userBot4Flush(ctx, t, writer)
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("read the run's Coverage: %v", err)
	}
	var newest *protocol.Coverage
	newestSeq := uint64(0)
	for _, entry := range reader.Entries(vaultId) {
		header := entry.Header.Header
		if entry.Kind() != sidecar.RecordKindCoverage || !slices.Equal(header.GetRunId(), runId.Bytes()) {
			continue
		}
		body := &protocol.Coverage{}
		if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || proto.Unmarshal(entry.Body, body) != nil {
			t.Fatal("a Coverage entry of the run's does not read")
		}
		for _, value := range private {
			if strings.Contains(string(entry.Body), value) {
				t.Fatalf("a Coverage entry holds %q", value)
			}
		}
		if newestSeq < header.GetSeq() {
			newest, newestSeq = body, header.GetSeq()
		}
	}
	if newest == nil {
		t.Fatal("the run has no Coverage")
	}
	return newest.GetPrivate()
}

// Requires that the run counts asked private inputs, of them answered and declined, and no value in a log.
func requireUserHumanCounts(t testing.TB, counts *protocol.PrivateCounts, asked, answered, declined uint64) {
	t.Helper()
	if counts.GetInputsAsked() != asked || counts.GetInputsAnswered() != answered || counts.GetInputsDeclined() != declined || counts.GetValuesInLogs() != 0 {
		t.Fatalf("the run's Coverage counts %v, want %d private inputs asked, %d answered, %d declined and no value in a log", counts, asked, answered, declined)
	}
}

// A script that asks for one private value in a call to path, waits, and ends with after once it reads how the call
// ended.
func userHumanAsking(t testing.TB, prompt, callId, path, standIn, after string) []*computetest.ScriptedTurn {
	t.Helper()
	return []*computetest.ScriptedTurn{
		userHumanToolTurn(&computetest.ScriptedMatch{UserText: prompt}, callId, "service_call", userHumanCall(t, "POST", path, map[string]string{"password": standIn})),
		userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: callId}, "I wait for Dana."),
		userHumanTextTurn(&computetest.ScriptedMatch{UserText: "Your call " + callId}, after),
	}
}

// HUMAN-3's Also, in the console. Escape leaves the call parked and its request in Needs you, however often Sam opens it,
// and drops what he had typed; only Cancel declines, and then that call alone. The agent asks once more, he cancels
// again, and its third ask is refused with no request for him and the run still going.
func TestE2eUserHuman3ConsoleEscape(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-3")
	t.Cleanup(func() { stock.report(t) })
	executable := buildUserGatewayUr(t)
	runUserHuman(t, func(ctx context.Context, t testing.TB, sam *userHumanWorld) {
		const name, label = "build-helper", "Registry"
		typed := sam.privacy.CanaryText("a password Sam took back")
		login := userHumanCall(t, "POST", "/v1/login", map[string]string{"password": "⟦ask:password:" + label + "⟧"})
		desk := sam.openDesk(ctx, t, executable)
		agent := desk.newAgent(ctx, t, name, []*computetest.ScriptedTurn{
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Push my image"}, "login-1", "service_call", login),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "login-1"}, "I wait for Sam."),
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Your call login-1"}, "login-2", "service_call", login),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "login-2"}, "I asked once more."),
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Your call login-2"}, "login-3", "service_call", login),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "login-3"}, "Sam declined the login."),
		})
		window := desk.window(ctx, t, name)
		window.enter(ctx, t, "Push my image.")
		agent.awaitParked(ctx, t, "login-1", "K-100")
		agent.awaitCalls(ctx, t, 2)
		stock.outageOf(ctx, t, sam.world, desk.core, sam.vaultId, func() {
			for range 2 {
				// the takeover opens with an empty field each time
				desk.takeover(ctx, t, window, name, label)
				userHumanTyped(ctx, t, window, typed)
				window.escape(ctx, t)
				window.await(ctx, t, "the prompt with the request still under Needs you", func(screen *userPar12Screen) bool {
					return screen.prompt() == "> " && screen.holds("[Needs you 1]") && !screen.holds(userHumanSubmitHint)
				})
				if len(agent.parked(t, "login-1")) != 1 || len(agent.humanInputs(t, "login-1")) != 1 {
					t.Fatalf("Escape ended the call: %+v", agent.parked(t, "login-1"))
				}
			}
		})

		for index, callId := range []string{"login-1", "login-2"} {
			desk.takeover(ctx, t, window, name, label)
			window.press(t, userPar12Down)
			window.await(ctx, t, "Cancel in focus", func(screen *userPar12Screen) bool { return screen.holds(userHumanCancelHint) })
			window.press(t, userPar12Enter)
			if outcome := agent.awaitResumed(ctx, t, callId); outcome != sidecar.HarnessParkedDenied {
				t.Fatalf("the call %s Sam canceled ended %q", callId, outcome)
			}
			calls := agent.awaitCalls(ctx, t, 2*index+4)
			if told := userHumanTold(t, calls, callId); !strings.Contains(told, "declined") {
				t.Fatalf("the canceled call told the agent %s", told)
			}
			agent.requireHumanInput(t, callId, sidecar.HarnessHumanInputDeclined, "")
		}
		if told := userHumanTold(t, agent.calls(), "login-3"); !strings.Contains(told, "declined twice") || len(agent.parked(t, "login-3")) != 0 ||
			len(agent.humanInputs(t, "login-3")) != 0 {
			t.Fatalf("the third ask told the agent %s and waited %d times", told, len(agent.parked(t, "login-3")))
		}
		window.await(ctx, t, "the run's end with nothing under Needs you", func(screen *userPar12Screen) bool {
			return screen.prompt() == "> " && screen.holds("Sam declined the login.") && !screen.holds("[Needs you")
		})
		window.leave(ctx, t)
		if sam.registry.total() != 0 || desk.touch.AssertCount() != 0 || desk.model.Remaining() != 0 {
			t.Fatalf("a declined call sent %d requests after %d touches, with %d turns left", sam.registry.total(), desk.touch.AssertCount(), desk.model.Remaining())
		}
		sam.privacy.Add(sidecartest.PrivacyClassMcp, "the laptop's console", []byte(window.sentWhole()))
		sam.captureAgent(t, agent)
		requireUserHumanCounts(t, userHumanCounts(ctx, t, sam.reader, sam.reader.Reader(), sam.vaultId, userHumanRunId(agent), typed, label), 2, 0, 2)
		stock.pass()
	})
}

// HUMAN-7 at the laptop and over SSH. A stand-in there counts in the console's Needs you and takes no key of Dana's;
// its takeover says who asks and where the value goes, Escape leaves the call waiting with nothing sent, and Submit
// fills the call only after her touch, which a refused one shows. Over SSH the console opens no field, offers neither
// Submit nor Cancel and names the laptop, where Cancel then ends that call alone. No console paints a value, and each
// run counts what it asked.
func TestE2eUserHuman7Console(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-7")
	t.Cleanup(func() { stock.report(t) })
	executable := buildUserGatewayUr(t)
	runUserHuman(t, func(ctx context.Context, t testing.TB, dana *userHumanWorld) {
		password := dana.privacy.CanaryText("registry password")
		desk := dana.openDesk(ctx, t, executable)
		dialog := dana.openDialog(t)
		const builder, pusher = "build-helper", "push-helper"
		helper := desk.newAgent(ctx, t, builder, userHumanAsking(t, "Log in to my registry", "login", "/v1/login", "⟦ask:password:Registry⟧", "The registry took the login."))
		window := desk.window(ctx, t, builder)
		window.enter(ctx, t, "Log in to my registry.")
		helper.awaitParked(ctx, t, "login", "K-100")
		helper.awaitCalls(ctx, t, 2)

		// Escape leaves the call where it is, with nothing sent and nothing asked of her finger
		desk.takeover(ctx, t, window, builder, "Registry")
		userHumanTyped(ctx, t, window, password)
		window.escape(ctx, t)
		waiting := func(t testing.TB, agent *userHumanAgent, callId string, touches int) {
			t.Helper()
			if len(agent.parked(t, callId)) != 1 || dana.registry.total() != 0 || desk.touch.AssertCount() != touches {
				t.Fatalf("%s went on without Dana: %d requests, %d touches", callId, dana.registry.total(), desk.touch.AssertCount())
			}
		}
		waiting(t, helper, "login", 0)

		// Submit without her presence sends nothing either, and she may try again
		stock.outageOf(ctx, t, dana.world, desk.core, dana.vaultId, func() {
			desk.touch.Refuse(errors.New("the finger was not Dana's"))
			desk.takeover(ctx, t, window, builder, "Registry")
			userHumanTyped(ctx, t, window, password)
			window.press(t, userPar12Enter)
			window.redactAwaitSent(ctx, t, "Presence was not verified. Open Needs you to try again.")
			waiting(t, helper, "login", 1)
		})
		desk.touch.Refuse(nil)
		desk.takeover(ctx, t, window, builder, "Registry")
		userHumanTyped(ctx, t, window, password)
		window.press(t, userPar12Enter)
		if outcome := helper.awaitResumed(ctx, t, "login"); outcome != sidecar.HarnessParkedRan {
			t.Fatalf("the call Dana answered ended %q", outcome)
		}
		dana.registry.requireLast(t, "login", 1, password)
		if touches := desk.touch.AssertCount(); touches != 2 {
			t.Fatalf("two Submits asked for Dana's touch %d times", touches)
		}
		window.await(ctx, t, "the answered run and an empty Needs you", func(screen *userPar12Screen) bool {
			return screen.prompt() == "> " && screen.holds("The registry took the login.") && !screen.holds("[Needs you")
		})
		helper.awaitCalls(ctx, t, 3)
		laptopId := desk.core.Identity().SidecarId
		if typed := helper.requireHumanInput(t, "login", sidecar.HarnessHumanInputAnswered, sidecar.HarnessHumanFilledTyped); typed.DeviceId != laptopId {
			t.Fatalf("the run was told another device than Dana's laptop answered: %+v", typed)
		}

		// another agent asks while Dana reaches the laptop over SSH
		pushing := desk.newAgent(ctx, t, pusher, userHumanAsking(t, "Push my image", "push", "/v1/push", "⟦ask:token:Push token⟧", "Dana declined the push."))
		if err := pushing.agent.Prompt(ctx, "Push my image.", nil); err != nil {
			t.Fatal(err)
		}
		pushing.awaitParked(ctx, t, "push", "K-100")
		pushing.awaitCalls(ctx, t, 2)
		remote := desk.window(ctx, t, pusher, "SSH_CONNECTION=203.0.113.5 50514 198.51.100.7 22")
		desk.choose(ctx, t, remote, pusher, "Push token")
		remote.await(ctx, t, "the device that can answer", func(screen *userPar12Screen) bool {
			return screen.holds("Presence required. Open Needs you on "+userHumanLaptopName+".") && screen.prompt() == "> " && !screen.holds(userHumanSubmitHint)
		})
		if strings.Contains(remote.sentWhole(), userHumanSubmitHint) {
			t.Fatal("the console over SSH opened a field")
		}
		remote.leave(ctx, t)
		if len(pushing.parked(t, "push")) != 1 || dana.registry.total() != 1 || desk.touch.AssertCount() != 2 {
			t.Fatal("the console over SSH moved the call")
		}

		// at the laptop itself Cancel ends that call alone, whichever run its window is on
		desk.takeover(ctx, t, window, pusher, "Push token")
		window.press(t, userPar12Down)
		window.await(ctx, t, "Cancel in focus", func(screen *userPar12Screen) bool { return screen.holds(userHumanCancelHint) })
		window.press(t, userPar12Enter)
		if outcome := pushing.awaitResumed(ctx, t, "push"); outcome != sidecar.HarnessParkedDenied {
			t.Fatalf("the canceled call ended %q", outcome)
		}
		calls := pushing.awaitCalls(ctx, t, 3)
		if told := userHumanTold(t, calls, "push"); !strings.Contains(told, "declined") {
			t.Fatalf("the canceled call told the agent %s", told)
		}
		pushing.requireHumanInput(t, "push", sidecar.HarnessHumanInputDeclined, "")
		window.leave(ctx, t)
		if desk.model.Remaining() != 0 || dana.registry.total() != 1 || desk.touch.AssertCount() != 2 {
			t.Fatalf("the canceled call sent %d requests after %d touches", dana.registry.total(), desk.touch.AssertCount())
		}
		dialog.requireNone(t)

		// what the windows were ever sent holds no value, and each run counts what it asked
		for name, screen := range map[string]*userPar12Console{"the laptop's console": window, "the console over SSH": remote} {
			dana.privacy.Add(sidecartest.PrivacyClassMcp, name, []byte(screen.sentWhole()))
			if strings.Contains(screen.sentWhole(), password) {
				t.Errorf("%s painted the password", name)
			}
		}
		for _, run := range []struct {
			agent              *userHumanAgent
			answered, declined uint64
		}{{agent: helper, answered: 1}, {agent: pushing, declined: 1}} {
			dana.captureAgent(t, run.agent)
			counts := userHumanCounts(ctx, t, dana.reader, dana.reader.Reader(), dana.vaultId, userHumanRunId(run.agent), password, "Registry", "Push token", userHumanRegistryHost)
			requireUserHumanCounts(t, counts, 1, run.answered, run.declined)
			card, err := desk.harness.RunCard(ctx, run.agent.agent.Id(), userHumanRunId(run.agent))
			if err != nil {
				t.Fatal(err)
			}
			if card.Private == nil || !proto.Equal(card.Private.Coverage(), counts) {
				t.Fatalf("the run's card counts %+v, and its Coverage %v", card.Private, counts)
			}
			run.agent.agent.Close()
		}
		stock.pass()
	})
}

// Keeps a program of one agent that is told task, and has the laptop's daemon run it once, a minute or two from now.
// Dana approves the schedule on her phone.
func (self *userHumanDesk) schedule(ctx context.Context, t testing.TB, name, task string) {
	t.Helper()
	if _, err := self.dana.world.InstallApprovalGate(ctx, self.dana.owner); err != nil {
		t.Fatal(err)
	}
	remove, err := self.cli.daemon.HostLocalProgramSchedules(self.core.Identity().NetworkId)
	if err != nil {
		t.Fatalf("host the laptop's schedules: %v", err)
	}
	t.Cleanup(remove)
	app := openUserCache9App(t, self.cli)
	store, err := self.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	programId, tools := sidecar.NewId(), []string{sidecar.AgentToolWorkPlan, "service_call"}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Source: sidecar.RecordSourceApprover, Confirmed: true, Program: &sidecar.Program{
		Id: programId, Kind: sidecar.ProgramKindPrompt, Name: name, Description: "Pushes the night's image", Entry: name, Trusted: true,
		Agents: []sidecar.ProgramAgent{{Role: "Pusher", Spec: sidecar.HarnessAgentSpec{
			Name: name, Profile: sidecar.HarnessProfileLocal, Model: computetest.ScriptedModelDefaultName, Instructions: task, Tools: tools,
			// no independent review (§49.10), which IREV's cases read, and one answer to each of the script's calls
			Reviewer: &sidecar.HarnessReviewer{Model: "auto"}, Hedge: sidecar.HarnessHedgeOff,
		}}},
	}}); err != nil {
		t.Fatalf("keep %s: %v", name, err)
	}
	userBot4Flush(ctx, t, self.dana.reader)

	draft, err := json.Marshal(&sidecar.ProgramPageScheduleRequest{
		Trigger: "once " + time.Now().UTC().Add(2*time.Minute).Format("2006-01-02 15:04"), Zone: "UTC",
		Runner: self.core.Identity().SidecarId.String(), RunnerName: userHumanLaptopName, Tools: tools,
		RunBudgetNanoUsd: 1_000_000_000, MonthBudgetNanoUsd: 10_000_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	review := readUserBotAgentsJson[sidecar.ProgramPageScheduleReview](t, func() (string, error) {
		return app.Programs().ReviewSchedule(programId.String(), string(draft))
	})
	file := func(want string) *sidecar.ProgramPageScheduleFiled {
		t.Helper()
		filed := readUserBotAgentsJson[sidecar.ProgramPageScheduleFiled](t, func() (string, error) { return app.Programs().Schedule(review.ReviewId) })
		if filed.State != want {
			t.Fatalf("the schedule of %s is %s, want %s", name, filed.State, want)
		}
		return filed
	}
	pending := file(sidecar.ProgramPageStatePending)
	if pending.ApprovalId == nil {
		t.Fatalf("the schedule of %s waits on no approval", name)
	}
	userBot4Flush(ctx, t, self.dana.reader)
	approvals := self.dana.phone.app.GetApprovals()
	awaitUserRecordApprovalItem(ctx, t, approvals, *pending.ApprovalId)
	approvalId, err := sdk.ParseId(pending.ApprovalId.String())
	if err != nil {
		t.Fatal(err)
	}
	s12SdkResult(ctx, t, "approve the schedule on Dana's phone", func(callback sdk.SidecarResultCallback) {
		approvals.Decide(approvalId, sdk.SidecarDecisionApprove, callback)
	})
	userRecoveryWait(ctx, t, "the approved schedule on the laptop", func() (bool, error) {
		filed := readUserBotAgentsJson[sidecar.ProgramPageScheduleFiled](t, func() (string, error) { return app.Programs().Schedule(review.ReviewId) })
		return filed.State == sidecar.ProgramPageStateFiled, nil
	})
}

// HUMAN-9 with the schedule on Dana's laptop, whose daemon hosts it. Nobody is at the laptop when the run meets its
// stand-in: the call waits under K-100 with the run at rest and nothing sent. The console she opens later shows it
// under Needs you, whatever that window's own agent is, and her answer fills the scheduled run's one push.
func TestE2eUserHuman9Schedule(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-9")
	t.Cleanup(func() { stock.report(t) })
	executable := buildUserGatewayUr(t)
	runUserHuman(t, func(ctx context.Context, t testing.TB, dana *userHumanWorld) {
		const name, task = "nightly-push", "Push tonight's image"
		password := dana.privacy.CanaryText("registry password")
		desk := dana.openDesk(ctx, t, executable)
		run := desk.script(t, &computetest.ScriptedMatch{AfterUserText: prog1Start}, userHumanAsking(t, task, "push", "/v1/push", "⟦ask:password:Registry⟧", "The push is done."))
		desk.schedule(ctx, t, name, task+".")

		// the hour comes with no window open
		bound, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		for run.agent == nil {
			agents := desk.harness.Agents()
			if index := slices.IndexFunc(agents, func(agent sidecar.HarnessAgent) bool { return agent.Name() == name }); 0 <= index {
				run.agent, run.agentId = agents[index], agents[index].Id().String()
				break
			}
			select {
			case <-run.changed:
			case <-bound.Done():
				t.Fatalf("the schedule never ran: %v\n%s", bound.Err(), strings.Join(run.events(), "\n"))
			}
		}
		run.awaitParked(ctx, t, "push", "K-100")
		run.awaitCalls(ctx, t, 2)
		stock.outageOf(ctx, t, dana.world, desk.core, dana.vaultId, func() {
			if len(run.parked(t, "push")) != 1 || dana.registry.total() != 0 || desk.touch.AssertCount() != 0 {
				t.Fatalf("the scheduled run went on without Dana: %d requests", dana.registry.total())
			}
		})

		// Dana opens a console on another agent in the morning
		window := desk.window(ctx, t, "morning")
		desk.takeover(ctx, t, window, name, "Registry")
		userHumanTyped(ctx, t, window, password)
		window.press(t, userPar12Enter)
		if outcome := run.awaitResumed(ctx, t, "push"); outcome != sidecar.HarnessParkedRan {
			t.Fatalf("the scheduled call Dana answered ended %q", outcome)
		}
		dana.registry.requireLast(t, "push", 1, password)
		run.awaitCalls(ctx, t, 3)
		run.requireHumanInput(t, "push", sidecar.HarnessHumanInputAnswered, sidecar.HarnessHumanFilledTyped)
		window.await(ctx, t, "an empty Needs you", func(screen *userPar12Screen) bool { return screen.prompt() == "> " && !screen.holds("[Needs you") })
		window.leave(ctx, t)
		dana.privacy.Add(sidecartest.PrivacyClassMcp, "the laptop's console", []byte(window.sentWhole()))
		if touches := desk.touch.AssertCount(); touches != 1 || desk.model.Remaining() != 0 {
			t.Fatalf("the scheduled push took %d touches and left %d turns", touches, desk.model.Remaining())
		}
		dana.captureAgent(t, run)
		requireUserHumanCounts(t, userHumanCounts(ctx, t, dana.reader, dana.reader.Reader(), dana.vaultId, userHumanRunId(run), password, "Registry"), 1, 1, 0)
		stock.pass()
	})
}
