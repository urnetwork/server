//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-13: the console `ur harness` opens. Sam, a Member of acme, types into the real ur in a pseudo-terminal, one key at
// a time, at his desk (user_par_team_test.go) with an agent on a scripted model. He wrote three prompts on his phone
// before, in its own Harness, and Ben, an Admin, wrote one on his device. PAR-12's window reads the screen
// (user_par_console_test.go), and each key is known to have been taken by what the screen shows next.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot13Model = "laptop"

	userBot13Up     = "\x1b[A"
	userBot13Clear  = "\x03"
	userBot13Search = "\x12"

	userBot13Guide = "Get more from your AI"
	// Ben's prompt, which shares a word with two of Sam's
	userBot13Bens = "Book the black van for my trip."
	userBot13Day  = "Book a van for the market."

	// what acme calls Sam's other devices
	userBot13Phone  = "sam-phone"
	userBot13Tablet = "sam-tablet"
)

// The welcome's rows from top to bottom, each as its row begins: what ur does for an agent, then how to work with it (CO-257).
var userBot13Welcome = []string{userBot13Guide,
	"  Mentor ", "  Focus on delivery ", "  Mix and match models ", "  Coordinate across harnesses ", "  Private tools, built in ",
	"Say what you want done, and your agent picks the tools",
	"  Just ask ", "  Your yes comes first ", "  Your files ", "  Your own commands ", "  Tools and help "}

// Sam's side of the case.
type userBot13Sam struct {
	desk *userParDesk
	// what he wrote on his phone, the oldest first
	earlier []string
	events  *userPar12Events
	// the session ur harness opened, and its window
	agent   *userParAgent
	console *userPar12Console
	// what he sent from the laptop, and what he typed there and did not send
	sent      []string
	abandoned []string
}

// Sam's three prompts, in the Harness of his phone.
func (self *userBot13Sam) writeOnPhone(ctx context.Context, t testing.TB) {
	t.Helper()
	phone, record, model := self.desk.team.phone.app, self.desk.team.answers, userParDeskModelName(userBot13Model)
	awaitUserBotRecordWriter(ctx, t, record)
	if err := phone.Core().SetInferLocalEngine(self.desk.model); err != nil {
		t.Fatalf("give the phone its model: %v", err)
	}
	view := userBot4PhoneView(t, phone)
	view.SetForeground(true)
	id, err := view.NewAgent(string(userProgramJson(t, map[string]any{"name": "sam-phone", "model": model})))
	if err != nil {
		t.Fatalf("open an agent on the phone: %v", err)
	}
	agent := userBotFileAgent(t, phone.Core(), id)
	for _, prompt := range self.earlier {
		self.desk.script(t, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: prompt}, Text: []string{"Noted on the phone."}})
		if err := view.Prompt(id, prompt); err != nil {
			t.Fatalf("prompt %q on the phone: %v", prompt, err)
		}
		userBot4Idle(ctx, t, agent)
	}
	if err := view.Close(id); err != nil {
		t.Fatalf("close the phone's agent: %v", err)
	}
	userBot4Flush(ctx, t, record)
}

// Ben's prompt, on his own device and in his own vault.
func (self *userBot13Sam) writeAsBen(ctx context.Context, t testing.TB) {
	t.Helper()
	ben, model := self.desk.team.admin, userParDeskModelName(userBot13Model)
	vaultId := makeUserDayTeamVault(ctx, t, ben, self.desk.team.ben.MemberId)
	if _, err := worldKeysAwaitGeneration(ctx, ben, vaultId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("give Ben's device his vault: %v", err)
	}
	record := prepareUserBotFileRecord(ctx, t, ben.Sidecar())
	if err := ben.Sidecar().SetInferLocalEngine(self.desk.model); err != nil {
		t.Fatalf("give Ben his model: %v", err)
	}
	harness, err := ben.Sidecar().Harness()
	if err != nil {
		t.Fatalf("open Ben's Harness: %v", err)
	}
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "ben-trip", Model: model})
	if err != nil {
		t.Fatalf("open Ben's agent: %v", err)
	}
	defer agent.Close()
	self.desk.script(t, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: userBot13Bens}, Text: []string{"Booked."}})
	userBot4Prompt(ctx, t, agent, userBot13Bens)
	userBot4Flush(ctx, t, record)
}

// Has the laptop's daemon serve what ur calls beside the Harness: the models, the agents, the approvals and MCP. Then
// Sam picks his model for chats.
func (self *userBot13Sam) serve(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop := self.desk.laptop
	daemon := laptop.git.daemon
	methods := slices.Concat(sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}),
		userPresenceApprovalMethods(laptop.core, func() sidecar.SidecarPresenceCheck { return daemon.PresencePrompt(laptop.core) }),
		sidecar.DaemonAgentsMethods(&sidecar.DaemonAgentsBackends{UnderHarness: func(ctx context.Context, call *sidecar.DaemonCall) bool {
			return call.Hello == nil || call.Hello.PeerPid <= 0 || call.Sidecar == nil || call.Sidecar.HarnessAncestor(ctx, int(call.Hello.PeerPid))
		}}))
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	server := mcp.NewMcpServer(mcp.DaemonOf(daemon), mcp.NewMcpServerSettings(laptop.device.Settings, sidecar.Version))
	if err := daemon.RegisterMode(sidecar.DaemonModeMcp, server.Serve); err != nil {
		t.Fatal(err)
	}
	if err := laptop.app.Models().SetPick(string(sidecar.PickerChat), userParDeskModelName(userBot13Model), false); err != nil {
		t.Fatalf("pick the model for chats: %v", err)
	}
}

// Types ur harness, and answers the screen once its prompt reads as prompt names.
func (self *userBot13Sam) open(ctx context.Context, t testing.TB, prompt string) *userPar12Screen {
	t.Helper()
	cli := self.desk.laptop.cli
	self.console = startUserPar12Console(t, cli.command(ctx, cli.executable, "harness"), "ur harness")
	return self.console.await(ctx, t, "Sam's session", func(screen *userPar12Screen) bool {
		return screen.prompt() == "> "+prompt && screen.holds("[Session]")
	})
}

// Sends what Sam types in his session.
func (self *userBot13Sam) send(ctx context.Context, t testing.TB, prompt string) {
	t.Helper()
	self.console.enter(ctx, t, prompt)
	self.sent = append(self.sent, prompt)
}

// Types half a prompt, which Sam then clears.
func (self *userBot13Sam) clear(ctx context.Context, t testing.TB, draft string) {
	t.Helper()
	self.console.write(ctx, t, draft)
	self.abandoned = append(self.abandoned, draft)
	self.console.press(t, userBot13Clear)
	self.awaitPrompt(ctx, t, "")
}

// Waits until the prompt holds draft and nothing else has the keyboard.
func (self *userBot13Sam) awaitPrompt(ctx context.Context, t testing.TB, draft string) *userPar12Screen {
	t.Helper()
	return self.console.await(ctx, t, "the prompt with "+draft, func(screen *userPar12Screen) bool {
		return screen.prompt() == "> "+draft && screen.focused() == "" && !screen.holds("Prompt history") && !screen.holds("Search prompts · ")
	})
}

// Waits until the takeover titled title lists exactly rows, with selected the one in focus.
func (self *userBot13Sam) awaitListed(ctx context.Context, t testing.TB, title string, rows []string, selected int) {
	t.Helper()
	want := []string{title}
	for index, row := range rows {
		marker := "  "
		if index == selected {
			marker = "› "
		}
		want = append(want, marker+row)
	}
	listed := self.console.await(ctx, t, fmt.Sprintf("%q", want), func(screen *userPar12Screen) bool {
		above := []string{}
		for _, row := range slices.Sorted(maps.Keys(screen.rows)) {
			if row < screen.cursor {
				above = append(above, screen.rows[row])
			}
		}
		return slices.Equal(above, want)
	})
	self.desk.closing.Screens().Showed("laptop", title, listed.String())
}

// Where the last row that holds text is, or 0.
func userBot13Row(screen *userPar12Screen, text string) int {
	last := 0
	for row, shown := range screen.rows {
		if strings.Contains(shown, text) {
			last = max(last, row)
		}
	}
	return last
}

// Step 1. ur harness opens on Sam's session with the welcome over the prompt and the pills under it, and his prompts from
// the phone are there to walk and to search.
func (self *userBot13Sam) testHistory(ctx context.Context, t testing.TB) {
	t.Helper()
	const draft = "Draft th"
	laptop := self.desk.laptop
	laptop.harness.SetHost(userBotFileWorkspace(t.TempDir()))
	screen := self.open(ctx, t, "")
	above := 0
	for _, text := range userBot13Welcome {
		row := userBot13Row(screen, text)
		if row <= above || screen.cursor <= row {
			t.Fatalf("the welcome does not show %q in its place over the prompt\n%s", text, screen)
		}
		above = row
	}
	for _, pill := range []string{"[Session]", "[Model]", "[Harness]", "[Agents]"} {
		if userBot13Row(screen, pill) <= screen.cursor {
			t.Fatalf("the pill %s is not under the prompt\n%s", pill, screen)
		}
	}
	agents := laptop.harness.Agents()
	if len(agents) != 1 || agents[0].Running() || !screen.holds(agents[0].Name()) {
		t.Fatalf("ur harness opened %d sessions\n%s", len(agents), screen)
	}
	self.agent = &userParAgent{HarnessAgent: agents[0], machine: laptop, id: agents[0].Id().String(), model: userParDeskModelName(userBot13Model)}
	self.console.agent = agents[0].Name()

	newest := slices.Clone(self.earlier)
	slices.Reverse(newest)
	self.console.write(ctx, t, draft)
	self.abandoned = append(self.abandoned, draft)
	self.console.press(t, userBot13Up)
	self.awaitListed(ctx, t, "Prompt history", newest, 0)
	self.console.press(t, userBot13Up)
	self.awaitListed(ctx, t, "Prompt history", newest, 1)
	self.console.press(t, userPar12Down)
	self.awaitListed(ctx, t, "Prompt history", newest, 0)
	self.console.press(t, userBot13Up)
	self.awaitListed(ctx, t, "Prompt history", newest, 1)
	self.console.press(t, userPar12Escape)
	self.awaitPrompt(ctx, t, draft)
	// Down leaves the newest prompt for the draft too
	self.console.press(t, userBot13Up)
	self.awaitListed(ctx, t, "Prompt history", newest, 0)
	self.console.press(t, userPar12Down)
	self.awaitPrompt(ctx, t, draft)

	// Ben's prompt holds the word too, and is not Sam's to see
	self.console.press(t, userBot13Search)
	self.console.await(ctx, t, "the search", func(screen *userPar12Screen) bool { return screen.holds("Search prompts · ") })
	self.console.press(t, "van")
	vans := slices.DeleteFunc(slices.Clone(newest), func(prompt string) bool { return !strings.Contains(prompt, "van") })
	self.awaitListed(ctx, t, "Search prompts · van", vans, 0)
	self.console.press(t, userPar12Enter)
	self.awaitPrompt(ctx, t, vans[0])
	self.console.press(t, userBot13Clear)
	self.awaitPrompt(ctx, t, "")
	if self.agent.Running() || len(self.desk.model.Calls()) != len(self.earlier)+1 {
		t.Fatal("looking through his prompts sent one")
	}
}

// The run Sam left alone still works: it did not end, and the model still writes the answer stall holds.
func (self *userBot13Sam) checkWorking(t testing.TB, mark int, after string) {
	t.Helper()
	self.events.stateLock.Lock()
	defer self.events.stateLock.Unlock()
	ended := slices.ContainsFunc(self.events.events[mark:], func(event *sidecar.HarnessEvent) bool {
		return event.Agent == self.agent.id && (event.Type == sidecar.HarnessEventAgentEnd || event.Type == sidecar.HarnessEventAgentSettled)
	})
	if ended || !self.agent.Running() {
		t.Fatalf("%s ended the run", after)
	}
}

// Has Sam send a prompt whose answer the model holds until the stall is let go.
func (self *userBot13Sam) sendLong(ctx context.Context, t testing.TB, prompt string, answer ...string) (*computetest.ScriptedStall, int) {
	t.Helper()
	userProgramIdle(ctx, t, self.agent)
	self.console.await(ctx, t, "nothing to stop", func(screen *userPar12Screen) bool { return !screen.holds("[Stop]") })
	stall, mark := computetest.NewScriptedStall(0), self.events.mark()
	self.desk.script(t, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: self.agent.model, UserText: prompt}, Text: answer, Stall: stall})
	self.send(ctx, t, prompt)
	waitUserBot5Stall(ctx, t, stall, "the answer to "+prompt)
	self.console.await(ctx, t, "Stop among the pills", func(screen *userPar12Screen) bool { return screen.holds("[Stop]") })
	return stall, mark
}

// Step 2. While a long task runs, Escape, Ctrl-C, Down, the model picker and the agents leave it alone.
func (self *userBot13Sam) testKeys(ctx context.Context, t testing.TB) (*computetest.ScriptedStall, int) {
	t.Helper()
	console := self.console
	stall, mark := self.sendLong(ctx, t, "Sort every stall by street.", "The stalls are sorted.")
	console.escape(ctx, t)
	self.awaitPrompt(ctx, t, "")
	self.checkWorking(t, mark, "Escape at an empty prompt")
	console.press(t, userBot13Clear)
	self.clear(ctx, t, "x")
	self.checkWorking(t, mark, "Ctrl-C at an empty prompt")

	console.press(t, userPar12Down)
	console.await(ctx, t, "a pill in focus", func(screen *userPar12Screen) bool { return screen.focused() != "" && screen.holds("[Stop]") })
	console.press(t, userPar12Escape)
	self.awaitPrompt(ctx, t, "")
	for _, pill := range []struct {
		name, title string
		// what its first row holds beside the title
		holds string
	}{{name: "Model", title: "For  ‹ Chat ›", holds: userBot13Model}, {name: "Agents", title: "Agents", holds: ""}} {
		console.open(ctx, t, pill.name)
		screen := console.awaitFrame(ctx, t, pill.name+" over the screen", func(screen *userPar12Screen) bool {
			return screen.cursor != 0 && strings.HasPrefix(screen.rows[1], pill.title) && screen.holds(pill.holds)
		})
		if screen.holds(userBot13Guide) {
			t.Fatalf("%s does not take over the screen\n%s", pill.name, screen)
		}
		console.press(t, userPar12Escape)
		self.awaitPrompt(ctx, t, "")
	}
	self.checkWorking(t, mark, "opening the model picker and the agents")
	return stall, mark
}

// Step 3. Ctrl-C clears half a prompt and the run goes on, and Down, Stop and Enter end it. Ctrl-D leaves the next run at
// work in the daemon, and ur comes back to it with the draft.
func (self *userBot13Sam) testLeave(ctx context.Context, t testing.TB, mark int) {
	t.Helper()
	const draft = "Then thank Mo"
	self.clear(ctx, t, "Thank the")
	self.checkWorking(t, mark, "Ctrl-C with half a prompt")
	self.console.stop(ctx, t)
	if !self.events.settled(ctx, t, mark, self.agent.id) {
		t.Fatal("Stop did not end the run as stopped")
	}

	answer := "The rents are listed.\n"
	hostile := "Mo \x1b[35;5msaid\x1b]0;owned\x07 yes\x1b[2;2H.\n"
	stall, mark := self.sendLong(ctx, t, self.desk.canary("List the rents"), answer, hostile)
	defer stall.Release()
	self.console.write(ctx, t, draft)
	self.abandoned = append(self.abandoned, draft)
	name := self.console.agent
	self.console.leave(ctx, t)
	self.checkWorking(t, mark, "Ctrl-D")
	screen := self.open(ctx, t, draft)
	self.console.agent = name
	if !screen.holds("1 agent still working") || !screen.holds(name) || !screen.holds("[Stop]") || len(self.desk.laptop.harness.Agents()) != 1 {
		t.Fatalf("ur did not come back to the session at work\n%s", screen)
	}
	stall.Release()
	screen = self.console.await(ctx, t, "the answer of the run Sam left", func(screen *userPar12Screen) bool {
		return screen.holds(strings.TrimSpace(answer)) && screen.holds("yes") && !screen.holds("[Stop]")
	})
	if self.events.settled(ctx, t, mark, self.agent.id) {
		t.Fatal("the run Sam left ended as stopped")
	}
	painted := self.console.painted()
	for _, control := range []string{"\x1b[35;5m", "\x1b]", "\x07", "\x1b[2;2H"} {
		if strings.Contains(painted, control) {
			t.Errorf("the model's text reached the terminal with %q", control)
		}
	}
	self.console.press(t, userBot13Clear)
	self.awaitPrompt(ctx, t, "")
}

// Also. The agent's question waits under Needs you, and the arrows and Enter answer it. /guide shows the welcome again.
func (self *userBot13Sam) testQuestion(ctx context.Context, t testing.TB) {
	t.Helper()
	const waiting, booked = "I book it once you say.", "Saturday it is."
	console := self.console
	question := &userParQuestion{header: "Day", text: "Which day?", choices: []string{"Friday", "Saturday"}}
	self.desk.script(t, self.agent.prompted(userBot13Day, question.call(t, "ask-day")),
		self.agent.after("ask-day", &computetest.ScriptedTurn{Text: []string{waiting}}),
		self.agent.told(question.answered(1), &computetest.ScriptedTurn{Text: []string{booked}}))
	asked := func(screen *userPar12Screen) bool {
		return strings.Contains(screen.rows[1], question.text) && strings.HasPrefix(screen.rows[2], "› Friday") && strings.HasPrefix(screen.rows[3], "  Saturday")
	}
	self.send(ctx, t, userBot13Day)
	console.await(ctx, t, "the question", asked)
	console.press(t, userPar12Escape)
	// an answer that comes before the run's next request goes into that one, and the run never says what it waits for
	console.await(ctx, t, "the question under Needs you", func(screen *userPar12Screen) bool {
		return screen.prompt() == "> " && screen.holds("[Needs you 1]") && screen.holds(waiting)
	})
	console.open(ctx, t, "Needs you")
	console.await(ctx, t, "the question again", asked)
	console.press(t, userPar12Down)
	console.await(ctx, t, "the second choice in focus", func(screen *userPar12Screen) bool { return strings.HasPrefix(screen.rows[3], "› Saturday") })
	console.press(t, userPar12Enter)
	console.await(ctx, t, "the run to go on with the answer", func(screen *userPar12Screen) bool {
		return screen.prompt() == "> " && screen.holds(booked) && !screen.holds("[Needs you")
	})
	userProgramIdle(ctx, t, self.agent)

	console.enter(ctx, t, "/guide")
	console.await(ctx, t, "the welcome again", func(screen *userPar12Screen) bool {
		above := userBot13Row(screen, booked)
		for _, text := range userBot13Welcome {
			row := userBot13Row(screen, text)
			if row <= above {
				return false
			}
			above = row
		}
		return true
	})
}

// Names Sam's devices, as acme's Owner does in Clients, and gives his laptop a presence key.
func (self *userBot13Sam) prepareApprovals(ctx context.Context, t testing.TB) {
	t.Helper()
	desk := self.desk
	phone := desk.team.phone.app.Core()
	table := &protocol.ConfigNameTable{Names: []*protocol.ConfigName{
		{SidecarId: desk.laptop.core.Identity().SidecarId.Bytes(), Name: "sam-laptop"},
		{SidecarId: phone.Identity().SidecarId.Bytes(), Name: userBot13Phone},
		{SidecarId: desk.witness.Sidecar().Identity().SidecarId.Bytes(), Name: userBot13Tablet},
	}}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(table)
	if err != nil {
		t.Fatal(err)
	}
	owner := desk.team.team.Owner.Devices()[0]
	pin, err := saveWorldBase(ctx, desk.world.settings.RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		return owner.Follower().Client().ConfirmedWriter().SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadNamesPath, encoded)
		})
	})
	if err != nil {
		t.Fatalf("name Sam's devices: %v", err)
	}
	self.follow(ctx, t, pin)
	touch := sidecartest.NewFixturePresenceProvider("sam's laptop", bridge.KeyAlg_KEY_ALG_WEBAUTHN_ES256)
	if _, err := desk.laptop.core.RegisterPresenceKey(ctx, touch, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("register Sam's touch on his laptop: %v", err)
	}
	desk.laptop.git.daemon.SetPresenceProvider(touch)
}

// Waits until Sam's devices follow acme's configuration to pin.
func (self *userBot13Sam) follow(ctx context.Context, t testing.TB, pin *bridge.AuthPin) {
	t.Helper()
	for _, follower := range []*sidecar.SidecarConfigFollower{self.desk.laptop.device.Follower(), self.desk.witness.Follower(), self.desk.team.phone.app.Core().ConfigFollower()} {
		if _, err := follower.Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatalf("follow acme's configuration: %v", err)
		}
	}
}

// Whether the takeover shows the action on path, and under it exactly rows, the answers among them.
func userBot13Asks(path string, rows ...string) func(screen *userPar12Screen) bool {
	return func(screen *userPar12Screen) bool {
		shown := slices.Sorted(maps.Keys(screen.rows))
		if !strings.HasPrefix(screen.rows[1], "Approval · ") || !screen.holds(path) {
			return false
		}
		from := slices.IndexFunc(shown, func(row int) bool { return strings.TrimPrefix(screen.rows[row], "  ") == rows[0] })
		if from < 0 {
			return false
		}
		below := []string{}
		for _, row := range shown[from:] {
			// the takeover ends above the prompt; the cursor stands on the pill below it
			if screen.rows[row] == "> " {
				return slices.Equal(below, rows)
			}
			below = append(below, strings.TrimPrefix(screen.rows[row], "  "))
		}
		return false
	}
}

// Also. `ur harness` opens an agent by its name. Its write to acme's rules waits for Sam. acme counts an approval from
// another of his devices alone, so the console offers no Approve and names them, and the pill goes once he has answered
// on his phone. Then acme counts his touch on the laptop too, and he approves the next write in the console.
func (self *userBot13Sam) testApproval(ctx context.Context, t testing.TB) {
	t.Helper()
	const name, path = "sam-rules", "AGENTS.md"
	const signs = "This device made the request, so your presence key signs the answer."
	desk := self.desk
	repoId := desk.team.repo(ctx, t, desk, map[string]string{path: "Keep the pages short.\n"})
	desk.laptop.harness.SetHost(userBotFileWorkspace(t.TempDir()))
	cli := desk.laptop.cli
	console := startUserPar12Console(t, cli.command(ctx, cli.executable, "harness", "--agent", name, "--model", self.agent.model), name)
	console.await(ctx, t, "a new session", func(screen *userPar12Screen) bool {
		return screen.prompt() == "> " && screen.holds("[Session]") && screen.holds(name)
	})
	agents := slices.DeleteFunc(desk.laptop.harness.Agents(), func(agent sidecar.HarnessAgent) bool { return agent.Name() != name })
	if len(agents) != 1 {
		t.Fatalf("ur harness opened %d agents of that name", len(agents))
	}
	agent := &userParAgent{HarnessAgent: agents[0], machine: desk.laptop, id: agents[0].Id().String(), model: self.agent.model}
	defer agent.Close()
	// Sends what the laptop signed, as its daemon's record loop does, which the desk doesn't run.
	send := func() {
		t.Helper()
		if err := flushCaseRecord(ctx, desk.laptop.writer); err != nil {
			t.Fatalf("send the laptop's record: %v", err)
		}
	}

	// Has the agent write text over the rules and answers its parked call, with the console on the approval.
	ask := func(callId, prompt, text, done string, shown func(screen *userPar12Screen) bool) *sidecar.HarnessParkedCall {
		desk.planned(t, agent.prompted(prompt, userParEvsWrite(callId, repoId, path, text, desk.versions(ctx, t, repoId, path)[path])),
			agent.after(callId, &computetest.ScriptedTurn{Text: []string{"It waits on your approval."}}),
			agent.told("it was approved and ran", &computetest.ScriptedTurn{Text: []string{done}}))
		console.enter(ctx, t, prompt)
		// an approval counts in the pill and leaves the keys to the prompt
		waiting := func(screen *userPar12Screen) bool { return screen.prompt() == "> " && screen.holds("[Needs you 1]") }
		console.await(ctx, t, "the approval under Needs you", waiting)
		// Sam is quicker than the request: the run's event is here before the log the daemon lists from holds it. The
		// approval he opened reads it again and shows his answers.
		console.open(ctx, t, "Needs you")
		console.await(ctx, t, "the approval ahead of its request", func(screen *userPar12Screen) bool {
			return strings.HasPrefix(screen.rows[1], "Approval · ") && screen.holds("Decide it on another of your devices")
		})
		send()
		console.await(ctx, t, "the action and where Sam may answer it", shown)
		console.press(t, userPar12Escape)
		console.await(ctx, t, "the approval still under Needs you", waiting)
		var parked *sidecar.HarnessParkedCall
		awaitPassiveVaultT3(t, ctx, "the write parked on its approval", func(context.Context) (bool, error) {
			for _, call := range desk.laptop.harness.ParkedCalls(agent.Run().Id()) {
				if call.CallId == callId && call.ApprovalId != (sidecar.Id{}) {
					parked = call
				}
			}
			return parked != nil, nil
		})
		if file := desk.read(ctx, t, repoId, path); file.body == text {
			t.Fatal("the rule was written before Sam approved it")
		}
		return parked
	}
	written := func(text, done string) {
		console.await(ctx, t, "the approved run's answer", func(screen *userPar12Screen) bool { return screen.holds(done) && !screen.holds("[Needs you") })
		userProgramIdle(ctx, t, agent)
		if file := desk.read(ctx, t, repoId, path); file.body != text {
			t.Fatalf("the approved write left %q", file.body)
		}
		desk.closing.Screens().Showed("second device", path, text)
	}

	rule, done := "Keep the pages short.\n"+desk.canary("Have Ben review each page")+"\n", "The rule is in."
	parked := ask("rule", "Add the review rule to acme's rules.", rule, done, userBot13Asks(path, signs,
		"The network's rules count no approval of this from this device. Approve it on "+userBot13Phone+", "+userBot13Tablet+".", "› Deny"))
	desk.team.decide(ctx, t, desk, parked, sdk.SidecarDecisionApprove)
	written(rule, done)

	owner := desk.team.team.Owner.Devices()[0]
	pin, err := desk.team.team.SaveAclPolicy(ctx, owner, `{"evidenceDefault":["device","presence"]}`)
	if err != nil {
		t.Fatalf("have acme's approvals answered by a touch too: %v", err)
	}
	self.follow(ctx, t, pin)
	rule, done = rule+desk.canary("Keep the photos small")+"\n", "Both rules are in."
	parked = ask("photos", "Add the photo rule too.", rule, done, userBot13Asks(path, signs, "Also waiting on "+userBot13Phone+", "+userBot13Tablet+".", "› Deny", "Approve"))
	console.open(ctx, t, "Needs you")
	console.await(ctx, t, "Deny in focus", func(screen *userPar12Screen) bool { return screen.holds("› Deny") })
	console.press(t, userPar12Down)
	console.await(ctx, t, "Approve in focus", func(screen *userPar12Screen) bool { return screen.holds("› Approve") })
	console.press(t, userPar12Enter)
	var signed *sidecar.StoredApprovalDecision
	awaitPassiveVaultT3(t, ctx, "the answer Sam gave in the console", func(ctx context.Context) (bool, error) {
		send()
		var err error
		if signed, err = desk.laptop.writer.Approvals().Decision(ctx, parked.ApprovalId); errors.Is(err, sidecar.ErrRecordApprovalPending) {
			return false, nil
		}
		return err == nil, err
	})
	if err := desk.team.gate.Inbox().Poll(ctx); err != nil {
		t.Fatalf("have the laptop read Sam's answer: %v", err)
	}
	written(rule, done)
	if protocol.ApprovalChannel(signed.Decision.GetChannel()) != protocol.ApprovalChannel_APPROVAL_CHANNEL_PRESENCE ||
		!bytes.Equal(signed.Signed.GetSignerId(), desk.laptop.core.Identity().SidecarId.Bytes()) {
		t.Fatalf("the console's approval was not signed with Sam's touch on the laptop: %+v", signed)
	}
	console.leave(ctx, t)
}

// Also. ur alone prints its help, in a terminal and without one, ur mcp on a pipe speaks MCP, and ur harness --plain writes
// lines (CO-257).
func (self *userBot13Sam) testOtherWays(ctx context.Context, t testing.TB) {
	t.Helper()
	cli := self.desk.laptop.cli
	piped := cli.command(ctx, cli.executable, "mcp")
	requests, err := piped.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	replies, err := piped.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := piped.Start(); err != nil {
		t.Fatalf("run ur mcp on a pipe: %v", err)
	}
	initialize := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "pipe", "version": "1"},
	}}
	if _, err := requests.Write(append(userProgramJson(t, initialize), '\n')); err != nil {
		t.Fatalf("write to ur mcp on a pipe: %v", err)
	}
	line, readErr := bufio.NewReader(replies).ReadBytes('\n')
	requests.Close()
	// how it ends once its client is gone is its client's concern
	piped.Wait()
	var reply struct {
		Result struct {
			ServerInfo struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(line, &reply); err != nil || reply.Result.ServerInfo.Name != "ur" {
		t.Fatalf("ur mcp on a pipe answered %q: %v, %v", line, readErr, err)
	}

	self.desk.laptop.harness.SetHost(userBotFileWorkspace(t.TempDir()))
	plain := startUserPar12Console(t, cli.command(ctx, cli.executable, "harness", "--plain"), "ur harness --plain")
	plain.awaitFrame(ctx, t, "the line renderer's first line", func(*userPar12Screen) bool {
		return strings.Contains(plain.painted(), "Type to prompt; /help lists the commands.")
	})
	plain.leave(ctx, t)
	if output := plain.painted(); strings.Contains(output, userPar12Clear) || strings.Contains(output, "[Session]") {
		t.Fatalf("ur harness --plain took over the screen: %q", output)
	}
	help, err := cli.command(ctx, cli.executable, "--help").CombinedOutput()
	if err != nil || !strings.Contains(string(help), "\nUsage:\n  ur [--instance=<name>] <command> [<argument>...]\n") || !strings.Contains(string(help), "\n  harness ") {
		t.Fatalf("ur --help answered %v and %q", err, help)
	}
	sessions := len(self.desk.laptop.harness.Agents())
	if alone, err := cli.command(ctx, cli.executable).CombinedOutput(); err != nil || string(alone) != string(help) {
		t.Fatalf("ur alone with no terminal answered %v and %q, not its help", err, alone)
	}
	// nobody leaves it: it prints the page and ends
	if alone := cli.converse(ctx, nil); alone.err != nil || alone.output != string(help) {
		t.Fatalf("ur alone in a terminal answered %v and %q, not its help", alone.err, alone.output)
	}
	if opened := len(self.desk.laptop.harness.Agents()); opened != sessions {
		t.Fatalf("ur alone left %d sessions open, and %d were", opened, sessions)
	}
}

// The signed record holds each prompt Sam sent once and none he took back, and no file of the laptop's home holds any.
func (self *userBot13Sam) checkKept(ctx context.Context, t testing.TB) {
	t.Helper()
	desk := self.desk
	userBot4Flush(ctx, t, desk.laptop.writer)
	view, err := desk.reader.SessionReader().Open(ctx, desk.vaultId, self.agent.Run().Id())
	if err != nil {
		t.Fatalf("open Sam's session on his other device: %v", err)
	}
	told := desk.recorded(ctx, t, self.agent.Run().Id(), view).told
	desk.closing.Screens().Showed("second device", "Sam's session", strings.Join(told, "\n"))
	for _, prompt := range self.sent {
		if count := len(slices.DeleteFunc(slices.Clone(told), func(text string) bool { return text != prompt })); count != 1 {
			t.Errorf("the record holds %q %d times", prompt, count)
		}
	}
	for _, draft := range self.abandoned {
		if slices.Contains(told, draft) {
			t.Errorf("the record holds the draft %q", draft)
		}
	}

	typed := slices.Concat(self.earlier, self.sent, self.abandoned)
	fileCount := 0
	err = filepath.WalkDir(desk.laptop.cli.home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		fileCount++
		for _, prompt := range typed {
			// a single letter is no prompt to look for
			if 3 < len(prompt) && bytes.Contains(data, []byte(prompt)) {
				t.Errorf("%s holds the prompt %q", path, prompt)
			}
		}
		return nil
	})
	if err != nil || fileCount == 0 {
		t.Fatalf("read %d files of the laptop's home: %v", fileCount, err)
	}
}

// BOT-13's three steps with its Holds and Also lines.
func TestE2eUserBot13(t *testing.T) {
	closing := newUserParDeskClose(t, "BOT-13", "default", &userParDeskReads{
		Once: "the model's script holds each turn to one request, and a turn left over fails the desk (withUserParDesk); the signed record " +
			"holds each prompt Sam sent once (userBot13Sam.checkKept)",
		Money:  "the model runs on Sam's own devices and the world has no broker, so nothing can be charged",
		Record: "Sam's other device opens his signed session (userBot13Sam.checkKept), and the console's approval is read back with its channel and signer",
		Screen: "each step waits for the console's own rows and names those that must show (userBot13Sam.awaitListed, userBot13Asks)",
	})
	args := &userParDeskArgs{Who: "sam", Close: closing, Team: true, Models: []*sidecar.InferManifestModel{userParDeskModel(userBot13Model, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "BOT-13", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		sam := &userBot13Sam{desk: desk, events: newUserPar12Events(), earlier: []string{
			"Which stalls still owe rent?", desk.canary("Price the blue van for"), "Ask Mo which van is free on Friday.",
		}}
		defer desk.laptop.harness.Subscribe(sam.events.take)()
		sam.writeOnPhone(ctx, t)
		sam.writeAsBen(ctx, t)
		desk.outage(ctx, t, desk.vaultId, userBot5VaultPath)
		sam.serve(ctx, t)

		sam.testHistory(ctx, t)
		stall, mark := sam.testKeys(ctx, t)
		defer stall.Release()
		sam.testLeave(ctx, t, mark)
		sam.testQuestion(ctx, t)
		sam.prepareApprovals(ctx, t)
		sam.testApproval(ctx, t)
		sam.testOtherWays(ctx, t)
		sam.console.leave(ctx, t)
		sam.checkKept(ctx, t)
	})
}
