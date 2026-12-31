//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The desk a TOOL case works at: one enrolled computer of Dana's, whose
// terminal and desktop app reach it through one daemon as they do on a
// person's computer. Behind the daemon stand the computer's stock Harness with
// its built-in tools, its local inference router over a scripted model, its
// signed record and the approval gate the desktop daemon installs. Dana's
// phone, a device of its own, decides what the computer asks.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const userToolDeskInstance = "tool-desk"

// The longest one turn takes to settle or park, under a loaded machine.
const userToolTurnTimeout = 2 * time.Minute

// The person's desk: a device with its record, its approvals, its daemon and ur at a terminal.
type userToolDesk struct {
	*userToolStation
	device *sidecart3.T3Device
	record *sidecar.SidecarRecord
	gate   *sidecar.ApprovalGate
	daemon *sidecar.Daemon
	cli    *userGatewayCli
	// where its agents have their folders
	workspaces string
	// For the shared close of a case in the TOOL world: what a command printed, what the phone showed of a request, and
	// each request the person decided there. Nil where the case makes none.
	printed func(text string)
	carded  func(text string)
	decided func(approvalId sidecar.Id)
}

// Where agents run for a person: a device's stock Harness over a scripted
// model, and the app that shows it.
type userToolStation struct {
	t       testing.TB
	core    *sidecar.Sidecar
	harness *sidecar.Harness
	model   *userToolModel
	app     *sdk.Sidecar
	view    *sdk.SidecarHarness
	events  *userToolEvents
	// the last turn that settled, nil before one
	last *userToolAnswered
	// what the person replies to a question a run asks them, by its title, as the app sends it
	replies map[string]string
	// the device's newest log lines, oldest first, nil where no world keeps them
	deviceLog func() []string
}

// An agent and what it last answered.
type userToolAnswered struct {
	agent  sidecar.HarnessAgent
	answer string
}

// The Harness of core with its built-in tools and a local model to script, one of models where any is given.
func newUserToolStation(t testing.TB, core *sidecar.Sidecar, models ...*sidecar.InferManifestModel) *userToolStation {
	t.Helper()
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
	if err != nil {
		t.Fatal(err)
	}
	runs, err := core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	self := &userToolStation{t: t, core: core, events: newUserToolEvents(), model: &userToolModel{ScriptedModel: model, runs: runs}}
	if err := core.SetInferLocalEngine(self.model); err != nil {
		t.Fatal(err)
	}
	if self.harness, err = core.Harness(); err != nil {
		t.Fatal(err)
	}
	return self
}

// Opens the app's view of the agents and reads its events.
func (self *userToolStation) show(app *sdk.Sidecar) {
	self.t.Helper()
	view, err := app.NewHarness(`{}`)
	if err != nil {
		self.t.Fatal(err)
	}
	self.app, self.view = app, view
	subscription := view.AddListener(self.events)
	self.t.Cleanup(subscription.Close)
}

// Opens a phone's or a tablet's own Harness, in its app's process.
func openUserToolHandheld(t testing.TB, app *sdk.Sidecar) *userToolStation {
	t.Helper()
	self := newUserToolStation(t, app.Core())
	self.show(app)
	return self
}

// Starts an agent in a handheld's app, with tools.
func (self *userToolStation) openAgent(name string, tools ...string) sidecar.HarnessAgent {
	self.t.Helper()
	spec, err := json.Marshal(map[string]any{"name": name, "model": computetest.ScriptedModelDefaultName, "tools": tools})
	if err != nil {
		self.t.Fatal(err)
	}
	opened, err := self.view.NewAgent(string(spec))
	if err != nil {
		self.t.Fatalf("start %s in the app: %v", name, err)
	}
	for _, agent := range self.harness.Agents() {
		if agent.Id().String() == opened {
			self.t.Cleanup(func() { agent.Close() })
			return agent
		}
	}
	self.t.Fatalf("the app's %s runs nowhere", name)
	return nil
}

// The stock terminal of the run, or one built for it.
func userToolDeskExecutable(t *testing.T) string {
	t.Helper()
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		return buildUserGatewayUr(t)
	}
	if !filepath.IsAbs(executable) {
		t.Fatal("UR_START3_CLI must be an absolute path")
	}
	return executable
}

// Opens device's desk. The device can already open its member's vault. A
// method in methods stands beside the ones every desk answers.
func openUserToolDesk(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device, executable string,
	methods ...*sidecar.DaemonMethod) *userToolDesk {
	t.Helper()
	return openUserToolDeskIn(ctx, t, world, device, executable, "", methods...)
}

// openUserToolDesk with the agents' folders in workspaces, "" for a new one of the desk's own: a device that starts
// again has them where they were.
func openUserToolDeskIn(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device, executable, workspaces string,
	methods ...*sidecar.DaemonMethod) *userToolDesk {
	t.Helper()
	dir, err := os.MkdirTemp("", "ur-desk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if workspaces == "" {
		workspaces = filepath.Join(dir, "work")
		if err := os.Mkdir(workspaces, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	core := device.Sidecar()
	self := &userToolDesk{device: device, workspaces: workspaces, record: prepareUserBotFileRecord(ctx, t, core)}
	self.userToolStation = newUserToolStation(t, core)
	// at once: from here on the Harness takes up the device's open runs, each in the folder it had
	self.harness.SetHost(userBotFileWorkspace(workspaces))
	self.deviceLog = func() []string { return world.SidecarLogLines(device.Name) }
	if self.gate, err = world.InstallApprovalGate(ctx, device); err != nil {
		t.Fatal(err)
	}

	home, stateRoot := filepath.Join(dir, "home"), filepath.Join(dir, "state")
	state := filepath.Join(stateRoot, "ur", userToolDeskInstance)
	for _, path := range []string{home, state} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	self.daemon, err = sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: userToolDeskInstance, Home: home, StateDirectory: state, Version: sidecar.Version,
		SocketPath: filepath.Join(dir, "ur", userToolDeskInstance+".sock"),
		Local:      sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- self.daemon.Run() }()
	t.Cleanup(func() {
		self.daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the desk's daemon: %v", err)
		}
	})
	identity := core.Identity()
	if err := self.daemon.AddSidecar(identity.NetworkId, core); err != nil {
		t.Fatal(err)
	}
	status := &sidecar.DaemonMethod{Name: "status", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
		status := core.Status()
		return map[string]any{"networks": []map[string]any{{
			"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
			"state": status.State, "reason": status.Reason, "generation": status.Generation,
		}}}, nil
	}}
	for _, method := range slices.Concat(
		[]*sidecar.DaemonMethod{status, sidecar.DaemonEventsMethod(self.daemon.Events())},
		// over the daemon's own networks, as ur daemon registers them: without them no caller passes for the person
		self.daemon.HarnessMethods(), sidecar.DaemonFetchMethods(nil), sidecar.DaemonWebSearchMethods(nil),
		sidecar.DaemonComputeMethods(nil), sidecar.DaemonComputeTermsMethods(nil), sidecar.DaemonComputeDisclosureMethods(nil),
		// ur threads and the console of ur harness count what waits for the person's yes, and say so where they can't
		sidecar.DaemonApprovalsAppMethods(),
		methods,
	) {
		if err := self.daemon.RegisterMethod(method); err != nil {
			t.Fatalf("answer %s at the desk: %v", method.Name, err)
		}
	}
	self.cli = &userGatewayCli{executable: executable, home: home, instance: userToolDeskInstance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + dir, "XDG_STATE_HOME=" + stateRoot, "XDG_CONFIG_HOME=" + filepath.Join(dir, "config"),
		"UR_INSTANCE=" + userToolDeskInstance, "PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}

	// a sandboxed app finds the daemon's socket in its own directory, under its own name
	if err := os.Symlink(filepath.Join("ur", userToolDeskInstance+".sock"),
		filepath.Join(dir, sidecar.DaemonAppGroupSocketName(userToolDeskInstance))); err != nil {
		t.Fatal(err)
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance, settings.DaemonSocketDir = userToolDeskInstance, dir
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	self.show(app)
	return self
}

// How the Harness opens the summary an agent writes of its own turns with context_edit, which taints no run.
const userToolOwnSummary = sidecar.HarnessUntrustedBegin + " (from agent context summary)\n"

// A device's local model: a script, which first reads the calling run's file
// as it stands on disk, so untrusted text that reached a model before its
// run's durable taint is seen whichever tool brought it.
type userToolModel struct {
	*computetest.ScriptedModel
	runs *sidecar.RunStore
	// What the case has the Harness quote of its own untainted runs, by the label between the markers: a plan it grades, or
	// the memory a run left. Quoting it taints no run.
	own []string
	// How many calls the case cuts by stopping the agent that made them.
	stopped int

	stateLock sync.Mutex
	untainted []string
	// The turns that wait for the results of the calls before them, by the last one's id (user_tool_jobs_test.go).
	following map[string]*computetest.ScriptedTurn
	// How many messages each run began with, none but for one that continues another. Such a run is tainted for what those
	// hold as inherited, from its start, and for anything it reads later under that text's own reason.
	carried map[sidecar.Id]int
}

// See sidecar.InferLocalEngine.
func (self *userToolModel) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	self.noteEarly(call)
	if err := self.scriptFollowing(call); err != nil {
		return err
	}
	return self.ScriptedModel.Generate(ctx, call, emit)
}

// Keeps for check what call reads that its run's file does not say.
func (self *userToolModel) noteEarly(call *sidecar.InferCall) {
	if early := self.readsEarly(call); early != "" {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.untainted = append(self.untainted, early)
	}
}

// What call reads that its run's file does not say, empty for nothing.
func (self *userToolModel) readsEarly(call *sidecar.InferCall) string {
	if call == nil || call.Request == nil {
		return ""
	}
	carried := 0
	if call.Request.RunId != nil {
		carried = self.carriedCount(call.Request)
	}
	for index, message := range call.Request.Messages {
		if message == nil {
			continue
		}
		// an agent's summary of its own finished turns stands between the markers too, and brings nothing from outside
		text := strings.ReplaceAll(message.Text(), userToolOwnSummary, "")
		for _, label := range self.own {
			text = strings.ReplaceAll(text, sidecar.HarnessUntrustedBegin+" (from "+label+")\n", "")
		}
		_, fenced, found := strings.Cut(text, sidecar.HarnessUntrustedBegin)
		if !found {
			continue
		}
		sender, _, _ := strings.Cut(fenced, "\n")
		if call.Request.RunId == nil {
			return "untrusted text" + sender + " in a call with no run"
		}
		run, err := self.runs.Get(*call.Request.RunId)
		// a command in an enclave's container taints its run as the container's
		// before it starts, and its output adds no second reason
		if err != nil || run == nil || !run.Tainted ||
			!slices.Contains(run.TaintReasons, sidecar.RunTaintUntrustedData) && !slices.Contains(run.TaintReasons, sidecar.RunTaintEnclaveContainer) {
			if err == nil && run != nil && run.Tainted && slices.Contains(run.TaintReasons, sidecar.RunTaintInherited) && index < carried {
				continue
			}
			return "untrusted text" + sender + " before the taint of run " + call.Request.RunId.String()
		}
		return ""
	}
	return ""
}

// How many messages a run began with: those of its first call up to the last answer in it, which an earlier run gave.
func (self *userToolModel) carriedCount(request *sidecar.InferRequest) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count, found := self.carried[*request.RunId]
	if !found {
		for index, message := range request.Messages {
			if message != nil && message.Role == sidecar.InferRoleAssistant {
				count = index + 1
			}
		}
		if self.carried == nil {
			self.carried = map[sidecar.Id]int{}
		}
		self.carried[*request.RunId] = count
	}
	return count
}

// The last call no scripted turn answered, with what that call read last.
func (self *userToolModel) lastRefusal() string {
	calls := self.Calls()
	for index := len(calls) - 1; 0 <= index; index -= 1 {
		if calls[index].Err == nil {
			continue
		}
		read := ""
		if request := calls[index].Request; request != nil && 0 < len(request.Messages) {
			last := request.Messages[len(request.Messages)-1]
			read = fmt.Sprintf("%s %s %q", last.Role, last.ToolCallId, last.Text())
		}
		return fmt.Sprintf("model call %d of %d: %v, having read %s", index+1, len(calls), calls[index].Err, read)
	}
	return "every model call was answered"
}

// Fails where a script is unfinished, a call found no turn, or untrusted text
// came before its run's taint.
func (self *userToolModel) check(t testing.TB) {
	t.Helper()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if len(self.untainted) != 0 {
			t.Fatalf("the model read %v", self.untainted)
		}
	}()
	if remaining := self.Remaining(); remaining != 0 {
		t.Fatalf("%d scripted turns were never asked for", remaining)
	}
	stopped := 0
	for index, call := range self.Calls() {
		if stopped < self.stopped && errors.Is(call.Err, context.Canceled) {
			stopped++
		} else if call.Err != nil {
			t.Fatalf("model call %d of %d failed: %v", index+1, len(self.Calls()), call.Err)
		}
	}
	if stopped != self.stopped {
		t.Fatalf("%d model calls were cut, want %d", stopped, self.stopped)
	}
}

// Starts an agent of the desk with tools and opens it in the desktop app.
func (self *userToolDesk) newAgent(ctx context.Context, name string, tools ...string) sidecar.HarnessAgent {
	self.t.Helper()
	return self.startAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: computetest.ScriptedModelDefaultName, Tools: tools})
}

// Starts the agent spec describes and opens it in the desktop app.
func (self *userToolDesk) startAgent(ctx context.Context, spec *sidecar.HarnessAgentSpec) sidecar.HarnessAgent {
	self.t.Helper()
	agent, err := self.harness.NewAgent(ctx, spec)
	if err != nil {
		self.t.Fatalf("start %s: %v", spec.Name, err)
	}
	self.t.Cleanup(func() { agent.Close() })
	if id, err := self.view.NewAgent(`{"name":"` + spec.Name + `"}`); err != nil || id != agent.Id().String() {
		self.t.Fatalf("the desktop app did not open the running %s: %v", spec.Name, err)
	}
	return agent
}

// The model's next turns, each answering the call its match names.
func (self *userToolStation) script(turns ...*computetest.ScriptedTurn) {
	self.t.Helper()
	if err := self.model.Script(turns...); err != nil {
		self.t.Fatal(err)
	}
}

// The turns of a prompt that changes something. A strong model files what it understood before its first write
// (DESIGN-COMPUTE §35.6, QD-2024), so the agent's first turn does.
func userToolPlanned(t testing.TB, turns ...*computetest.ScriptedTurn) []*computetest.ScriptedTurn {
	t.Helper()
	first := turns[0]
	id := "plan-" + first.ToolCalls[0].Id
	goal := []rune(first.Match.UserText)
	goal = goal[:min(len(goal), sidecar.DefaultAgentWorkSettings().TitleCharCount)]
	plan := &computetest.ScriptedTurn{Match: first.Match, ToolCalls: []*computetest.ScriptedToolCall{userParPlan(t, id, string(goal))}}
	first.Match = &computetest.ScriptedMatch{ToolCallId: id, ToolResultText: "Work plan updated."}
	return append([]*computetest.ScriptedTurn{plan}, turns...)
}

// Sends the person's prompt in the app and reads the turn it starts.
func (self *userToolStation) prompt(ctx context.Context, agent sidecar.HarnessAgent, text string) *userToolTurn {
	self.t.Helper()
	return self.awaitTurn(ctx, agent, self.send(ctx, agent, text))
}

// Sends the person's prompt in the app. It answers where its turn's events begin.
func (self *userToolStation) send(ctx context.Context, agent sidecar.HarnessAgent, text string) int {
	self.t.Helper()
	// The app shows a turn settled before the run has closed its record, and an
	// agent takes its next prompt once it is idle.
	awaitPassiveVaultT3(self.t, ctx, agent.Name()+" to be idle", func(context.Context) (bool, error) { return !agent.Running(), nil })
	from := self.events.count()
	if err := self.view.Prompt(agent.Id().String(), text); err != nil {
		self.t.Fatalf("prompt %s: %v%s", agent.Name(), err, self.harnessLog())
	}
	return from
}

// What the device's log last said of its agents, for a failure's text: a run that ended by itself says why only there.
func (self *userToolStation) harnessLog() string {
	if self.deviceLog == nil {
		return ""
	}
	const lineCount = 20
	lines := slices.DeleteFunc(self.deviceLog(), func(line string) bool { return !strings.Contains(line, "[harness]") })
	if len(lines) == 0 {
		return "\nthe device's log says nothing of its agents"
	}
	return "\nthe device's log of its agents:\n  " + strings.Join(lines[max(0, len(lines)-lineCount):], "\n  ")
}

// Runs one terminal command to its end and returns what it printed.
func (self *userToolDesk) run(ctx context.Context, args ...string) (string, string, error) {
	command := self.cli.command(ctx, self.cli.executable, args...)
	var output, errorOutput bytes.Buffer
	command.Stdout, command.Stderr = &output, &errorOutput
	err := command.Run()
	casePrinted(command, output.String()+errorOutput.String())
	if self.printed != nil {
		// a terminal shows what was typed, too
		self.printed("$ ur " + strings.Join(args, " ") + "\n" + output.String() + errorOutput.String())
	}
	return output.String(), errorOutput.String(), err
}

// Runs one terminal command that must succeed.
func (self *userToolDesk) mustRun(ctx context.Context, args ...string) string {
	self.t.Helper()
	output, errorOutput, err := self.run(ctx, args...)
	if err != nil {
		self.t.Fatalf("ur %s: %v\n%s%s", strings.Join(args, " "), err, output, errorOutput)
	}
	return output
}

// What the person saw of one turn, from their prompt or a woken agent to its
// settling.
type userToolTurn struct {
	// by the call's id
	calls  map[string]*userToolCall
	order  []string
	parked []*sidecar.HarnessParkedCall
	ended  []*sidecar.HarnessParkedCall
	// the questions the person replied to
	asked  []*sidecar.HarnessUiRequest
	answer string
	stop   string
	detail string
	// the count of events read, where the next turn starts
	next int
}

// One tool call as the app showed it.
type userToolCall struct {
	name    string
	text    string
	failed  bool
	details json.RawMessage
}

// The turn's call of id, which must be there.
func (self *userToolTurn) call(t testing.TB, id string) *userToolCall {
	t.Helper()
	call := self.calls[id]
	if call == nil {
		t.Fatalf("the turn showed no result for %s, only %v (it ended %q %s)", id, self.order, self.stop, self.detail)
	}
	return call
}

// Reads agent's events from index from until it settles.
func (self *userToolStation) awaitTurn(ctx context.Context, agent sidecar.HarnessAgent, from int) *userToolTurn {
	self.t.Helper()
	return self.readTurn(ctx, agent, from, sidecar.HarnessStopEnded, nil)
}

// Reads the events match picks, nil for every agent's, from index from until one settles with stop.
func (self *userToolStation) readTurn(ctx context.Context, agent sidecar.HarnessAgent, from int, stop string, match func(*sidecar.HarnessEvent) bool) *userToolTurn {
	self.t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userToolTurnTimeout)
	defer cancel()
	turn := &userToolTurn{calls: map[string]*userToolCall{}, next: from}
	for {
		event := self.events.await(ctx, self.t, "the turn of "+agent.Name()+" to settle", &turn.next, match)
		switch event.Type {
		case sidecar.HarnessEventToolExecutionEnd:
			var id string
			var shown struct {
				Content []*sidecar.HarnessPiBlock
				Details json.RawMessage
			}
			call := &userToolCall{}
			if !event.Decode("toolCallId", &id) || !event.Decode("toolName", &call.name) || !event.Decode("isError", &call.failed) ||
				!event.Decode("result", &shown) {
				self.t.Fatal("the app showed a tool result it could not read")
			}
			for _, block := range shown.Content {
				if block != nil && block.Type() == sidecar.HarnessPiBlockText {
					call.text += block.Text()
				}
			}
			call.details = shown.Details
			turn.calls[id] = call
			turn.order = append(turn.order, id)
		case sidecar.HarnessEventUiRequest:
			// a model that failed asks the person what to do next, and no script answers that
			request := event.UiRequest()
			if request != nil && request.Method == sidecar.HarnessUiSelect && strings.Contains(request.Title, " failed: ") {
				self.t.Fatalf("the turn of %s stopped at %q: %s\n%s", agent.Name(), request.Title, request.Message, self.model.lastRefusal())
			}
			if request != nil && self.replies[request.Title] != "" {
				turn.asked = append(turn.asked, request)
				if err := self.view.RespondUi(request.Id, self.replies[request.Title]); err != nil {
					self.t.Fatalf("reply to %q: %v", request.Title, err)
				}
			}
		case sidecar.HarnessEventCallParked:
			turn.parked = append(turn.parked, self.parkedCall(event))
		case sidecar.HarnessEventCallResumed:
			turn.ended = append(turn.ended, self.parkedCall(event))
		case sidecar.HarnessEventMessageEnd:
			if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && message.Text() != "" {
				turn.answer = message.Text()
			}
		case sidecar.HarnessEventAgentSettled:
			event.Decode("stopReason", &turn.stop)
			event.Decode("errorMessage", &turn.detail)
			if turn.stop != stop {
				self.t.Fatalf("the turn of %s ended with %q (%s) after %v, want %q", agent.Name(), turn.stop, turn.detail, turn.order, stop)
			}
			self.last = &userToolAnswered{agent: agent, answer: turn.answer}
			return turn
		}
	}
}

// The last message an agent's model read here.
func (self *userToolStation) lastRead() string {
	self.t.Helper()
	calls := self.model.Calls()
	if len(calls) == 0 || len(calls[len(calls)-1].Request.Messages) == 0 {
		self.t.Fatal("no model has read a message")
	}
	messages := calls[len(calls)-1].Request.Messages
	return messages[len(messages)-1].Text()
}

// The call that an event shows as waiting for its person.
func (self *userToolStation) parkedCall(event *sidecar.HarnessEvent) *sidecar.HarnessParkedCall {
	self.t.Helper()
	call := event.ParkedCall()
	if call == nil {
		self.t.Fatal("the app showed a parked call it could not read")
	}
	return call
}

// What an agent asked, as the phone opened it from the signed record.
type userToolAsked struct {
	request *protocol.ApprovalRequest
	action  *protocol.CanonicalAction
}

// Opens on the phone what the desk's run asked: the request as the phone shows
// it, and as it stands signed in the record.
func (self *userToolDesk) openOnPhone(ctx context.Context, phone *sdk.Sidecar, phoneRecord *sidecar.SidecarRecord,
	approvalId, runId sidecar.Id) (*sdk.SidecarApprovalItem, *sidecar.StoredApprovalRequest) {
	self.t.Helper()
	if err := flushCaseRecord(ctx, self.record); err != nil {
		self.t.Fatalf("publish the desk's request: %v", err)
	}
	shown := awaitUserRecordApprovalItem(ctx, self.t, phone.GetApprovals(), approvalId)
	if self.carded != nil {
		self.carded(shown.Text)
	}
	pending, err := phoneRecord.Approvals().Pending(ctx)
	if err != nil {
		self.t.Fatal(err)
	}
	for _, row := range pending {
		if row.Request != nil && row.Request.ApprovalId() == approvalId && row.Refused == nil && bytes.Equal(row.Request.Request.GetRunId(), runId.Bytes()) {
			return shown, row.Request
		}
	}
	self.t.Fatal("the phone did not open the signed request it showed")
	return nil, nil
}

// Decides on the phone what the desk's agent asked, from the request the phone
// shows, and returns the turn the agent took once told. check reads the item
// before Dana decides.
func (self *userToolDesk) decideOnPhone(ctx context.Context, agent sidecar.HarnessAgent, phone *sdk.Sidecar, phoneRecord *sidecar.SidecarRecord,
	parked *sidecar.HarnessParkedCall, verdict string, check func(*sdk.SidecarApprovalItem, *userToolAsked)) *userToolTurn {
	self.t.Helper()
	shown, request := self.openOnPhone(ctx, phone, phoneRecord, parked.ApprovalId, parked.RunId)
	check(shown, &userToolAsked{request: request.Request, action: request.Action.Action})
	from := self.events.count()
	approveUserRecordAction(ctx, self.t, phone.GetApprovals(), phoneRecord, self.record, self.gate, parked.ApprovalId, verdict,
		phone.Core().Identity().SidecarId, request)
	if self.decided != nil {
		self.decided(parked.ApprovalId)
	}
	turn := self.awaitTurn(ctx, agent, from)
	if len(turn.ended) != 1 || turn.ended[0].Id != parked.Id {
		self.t.Fatalf("the decided call did not end once: %+v", turn.ended)
	}
	return turn
}

// Every event the desktop app read of the desk's Harness, in order. Safe for
// concurrent use.
type userToolEvents struct {
	monitor *connect.Monitor

	stateLock sync.Mutex
	events    []*sidecar.HarnessEvent
	lines     []string
}

// A log of events that has heard none yet.
func newUserToolEvents() *userToolEvents {
	return &userToolEvents{monitor: connect.NewMonitor()}
}

// See sdk.SidecarHarnessListener.
func (self *userToolEvents) OnEvent(line string) {
	event := &sidecar.HarnessEvent{}
	if err := json.Unmarshal([]byte(line), event); err != nil {
		return
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.events = append(self.events, event)
		self.lines = append(self.lines, line)
	}()
	self.monitor.NotifyAll()
}

// How many events were heard.
func (self *userToolEvents) count() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.events)
}

// The next event at or past next that match takes, every one where match is
// nil, with next moved past it.
func (self *userToolEvents) await(ctx context.Context, t testing.TB, what string, next *int, match func(*sidecar.HarnessEvent) bool) *sidecar.HarnessEvent {
	t.Helper()
	for {
		notify := self.monitor.NotifyChannel()
		event := func() *sidecar.HarnessEvent {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			for *next < len(self.events) {
				event := self.events[*next]
				*next += 1
				if match == nil || match(event) {
					return event
				}
			}
			return nil
		}()
		if event != nil {
			return event
		}
		select {
		case <-notify:
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v, after the app showed\n%s", what, ctx.Err(), self.last(12, 600))
			return nil
		}
	}
}

// The last eventCount events the app showed, each cut to byteCount. The hosts' load, which comes every few seconds of
// a run that waits, would hide what the run waits for.
func (self *userToolEvents) last(eventCount int, byteCount int) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	hosts := `{"type":"` + string(sidecar.HarnessEventHosts) + `"`
	lines := []string{}
	for _, line := range self.lines {
		if !strings.HasPrefix(line, hosts) {
			lines = append(lines, line[:min(len(line), byteCount)])
		}
	}
	lines = lines[max(0, len(lines)-eventCount):]
	return strings.Join(lines, "\n")
}

// Everything the app showed, for a scan.
func (self *userToolEvents) shown() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return strings.Join(self.lines, "\n")
}

// One call of a tool as the model writes it.
func userToolScriptedCall(t testing.TB, id string, name string, args any) *computetest.ScriptedToolCall {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedToolCall{Id: id, Name: name, Arguments: string(encoded)}
}
