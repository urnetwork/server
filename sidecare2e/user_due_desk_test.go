//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The DUE cases at Dana's laptop: the daemon that holds her agents, the desktop
// app on that daemon and a terminal with the real ur. Her phone is a second
// signed device that reads only what the laptop publishes.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Every event an app's listener was given, in order.
type dueDeskEvents struct {
	stateLock sync.Mutex
	events    []sidecar.HarnessEvent
	changed   chan struct{}
	err       error
	// How long a wait for one event may last.
	timeout time.Duration
}

func newDueDeskEvents(timeout time.Duration) *dueDeskEvents {
	return &dueDeskEvents{changed: make(chan struct{}), timeout: timeout}
}

// What the app showed of it all.
func (self *dueDeskEvents) shown() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	events := []*sidecar.HarnessEvent{}
	for i := range self.events {
		events = append(events, &self.events[i])
	}
	return dueShownLines(events)
}

// The last events before a wait failed, short enough to read.
func dueEventTail(events []sidecar.HarnessEvent) string {
	lines := []string{}
	// each sample of the hosts is an event of every agent, and would be all there is to read
	told := slices.DeleteFunc(slices.Clone(events), func(event sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventHosts })
	for _, event := range told[max(0, len(told)-12):] {
		line, err := json.Marshal(event)
		if err != nil {
			line = []byte(err.Error())
		}
		lines = append(lines, string(line[:min(len(line), 700)]))
	}
	return fmt.Sprintf("%d events, ending\n%s", len(events), strings.Join(lines, "\n"))
}

// See sdk.SidecarHarnessListener.
func (self *dueDeskEvents) OnEvent(line string) {
	var event sidecar.HarnessEvent
	err := json.Unmarshal([]byte(line), &event)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if err != nil {
		self.err = err
	} else {
		self.events = append(self.events, event)
	}
	close(self.changed)
	self.changed = make(chan struct{})
}

// The events so far, and what closes at the next one.
func (self *dueDeskEvents) read(t testing.TB) ([]sidecar.HarnessEvent, <-chan struct{}) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.err != nil {
		t.Fatal(self.err)
	}
	return self.events[:len(self.events):len(self.events)], self.changed
}

// Waits for the first event that satisfies found.
func (self *dueDeskEvents) await(ctx context.Context, t testing.TB, what string, found func(*sidecar.HarnessEvent) bool) *sidecar.HarnessEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.timeout)
	defer cancel()
	next := 0
	for {
		events, changed := self.read(t)
		for ; next < len(events); next++ {
			if found(&events[next]) {
				return &events[next]
			}
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v, after %s", what, ctx.Err(), dueEventTail(events))
		}
	}
}

// Dana at her laptop.
type dueDesk struct {
	*dueStack
	harness      *sidecar.Harness
	agents       *sidecar.AgentsClient
	agentsRepoId sidecar.Id
	daemon       *sidecar.Daemon
	app          *sdk.Sidecar
	view         *sdk.SidecarHarness
	events       *dueDeskEvents
	terminal     *userGatewayCli
	// where each agent has a folder of its own, which its children may share
	workspace string
	refusals  *dueStatusRefusals
}

// The status writes of Dana's devices that failed, for a failure's message.
type dueStatusRefusals struct {
	stateLock sync.Mutex
	lines     []string
}

func (self *dueStatusRefusals) note(name sidecar.AgentName, err error) {
	if err == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lines = append(self.lines, fmt.Sprintf("%s %s: %v", time.Now().Format(time.TimeOnly), name, err))
}

func (self *dueStatusRefusals) list() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.lines)
}

// The one drive of the world's file store, which wears nothing.
type dueDrive struct{}

func (dueDrive) ReadDriveCounters(context.Context, string) (*evsservice.DriveCounterReading, error) {
	return &evsservice.DriveCounterReading{Drives: []*evsservice.DriveCounter{{DriveId: "dana-due"}}}, nil
}

// Runs the loops that allot evs its writes, as taskworker does in production. A repo of a world without them takes 255
// pushes and then none, since the fold that makes room is never funded.
func (self *dueStack) fundWrites(ctx context.Context, t testing.TB) {
	t.Helper()
	self.fundWritesOf(ctx, t, nil)
}

// fundWrites for a store with the drives of a small cluster, where a case writes more in a burst than one drive's writes
// pay for.
func (self *dueStack) fundClusterWrites(ctx context.Context, t testing.TB) {
	t.Helper()
	const driveCount = 16
	allotment := evsservice.DefaultBudgetLoopSettings()
	allotment.Budget.DriveByteCount *= driveCount
	self.fundWritesOf(ctx, t, allotment)
}

// fundWrites with the loops' settings, nil for production's own.
func (self *dueStack) fundWritesOf(ctx context.Context, t testing.TB, settings *evsservice.BudgetLoopSettings) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	var loops sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		loops.Wait()
	})
	host := self.world.T3().Host()
	for _, clusterId := range host.Blobs.MetadataClusterIds() {
		loop, err := evsservice.NewBudgetLoop(host, clusterId, dueDrive{}, nil, settings)
		if err != nil {
			t.Fatal(err)
		}
		loops.Go(func() { loop.Run(ctx) })
	}
}

// Runs a case at Dana's laptop.
func withDueDesk(t *testing.T, options *dueOptions, run func(testing.TB, context.Context, *dueDesk)) {
	t.Helper()
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		t.Skip("requires the real ur in UR_START3_CLI")
	}
	// her phone shows a change of an agent's state within a second or two
	configure, refusals := options.Configure, &dueStatusRefusals{}
	options.Configure = func(core *sidecar.SidecarSettings) {
		skill := *core.Skill
		core.Skill = &skill
		core.Skill.StatusMinInterval = time.Second
		sidecar.UseAgentStatusWriterForTest(t, core.Skill, sidecar.RealClock{}, refusals.note)
		if core.Harness == nil {
			core.Harness = sidecar.DefaultHarnessSettings()
		}
		// a laptop that is awake renews its claim on a run every half minute, which a jump of the runs' clock leaves no time for
		core.Harness.SessionClaimDuration, core.Harness.SessionClaimMaxDuration = 48*time.Hour, 48*time.Hour
		// renewed after a third of its term, as shipped
		core.Harness.SessionClaimRenewAfter = 16 * time.Hour
		// nor for the calls that keep what it measured of a model from growing old
		core.Harness.Hosts.PeakHistory = 48 * time.Hour
		if configure != nil {
			configure(core)
		}
	}
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		stack.fundWrites(ctx, t)
		if options.Mail != nil {
			options.Mail(t, ctx, stack)
		}
		desk := stack.openDesk(ctx, t, executable)
		desk.refusals = refusals
		// the independent reviewer that programs and launched agents have unless their person says otherwise is IREV's to
		// test (§49.10). Its calls would take the answers scripted for the agents here
		if shown := desk.urYes(ctx, t, "harness", "reviewer", "none"); !strings.Contains(shown, "Turn off independent review for unattended runs?") {
			t.Fatalf("ur harness reviewer none asked\n%s", shown)
		}
		if chosen, err := desk.laptop.Sidecar().HarnessReviewers(ctx); err != nil || chosen.Default.On {
			t.Fatalf("independent review stayed on: %+v, %v", chosen, err)
		}
		run(t, ctx, desk)
		stack.wantPlayed(t)
	})
}

// Fails where an agent asked its model for more than the case expects, or for less.
func (self *dueStack) wantPlayed(t testing.TB) {
	t.Helper()
	for i, call := range self.model.Calls() {
		if call.Turn < 0 {
			t.Errorf("call %d, to %s, had no answer in the script: %v\n%s", i+1, call.Name, call.Err, dueTail(call.Request))
		}
	}
	if left := self.model.Remaining(); left != 0 {
		t.Errorf("%d scripted answers were never asked for", left)
	}
}

// Starts the laptop's daemon, the app on it and the terminal beside it.
func (self *dueStack) openDesk(ctx context.Context, t testing.TB, executable string) *dueDesk {
	t.Helper()
	core := self.laptop.Sidecar()
	desk := &dueDesk{dueStack: self, agents: userBotAgentsClient(t, self.laptop), events: newDueDeskEvents(self.settings.TerminalTimeout), workspace: t.TempDir()}
	registration, err := desk.agents.RegisterMe(ctx, nil)
	if err != nil || registration == nil {
		t.Fatalf("register the laptop's agents: %v", err)
	}
	desk.agentsRepoId = registration.AgentsRepoId
	awaitWorldRepoKeys(t, ctx, self.world, self.network, registration.AgentsRepoId)
	if _, err := self.phone.Core().ConfigFollower().Client().WaitFor(ctx, self.laptop.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("follow the agents repo on the phone: %v", err)
	}
	if _, err := core.AgentStatus(); err != nil {
		t.Fatalf("open the laptop's status writer: %v", err)
	}
	if desk.harness, err = core.Harness(); err != nil {
		t.Fatal(err)
	}
	desk.harness.SetHost(userModelTerminalWorkspace(desk.workspace))

	home := t.TempDir()
	desk.daemon, err = sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{Instance: self.settings.Instance, Home: home, StateDirectory: home,
		Version: sidecar.Version, SocketPath: filepath.Join(home, "ur", self.settings.Instance+".sock"), Local: sidecar.DefaultSidecarSettings().LocalSettings})
	if err != nil {
		t.Fatal(err)
	}
	if err := desk.daemon.AddSidecar(core.Identity().NetworkId, core); err != nil {
		t.Fatal(err)
	}
	methods := append(desk.daemon.HarnessMethods(), sidecar.ProgramDaemonMethods(desk.daemon)...)
	for _, method := range append(methods, sidecar.ProgramScheduleDaemonMethods(desk.daemon)...) {
		if err := desk.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- desk.daemon.Run() }()
	t.Cleanup(func() {
		desk.daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the laptop's daemon: %v", err)
		}
	})
	t.Setenv("XDG_RUNTIME_DIR", home)
	desk.terminal = &userGatewayCli{executable: executable, home: home, instance: self.settings.Instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + home, "XDG_STATE_HOME=" + filepath.Join(home, "state"), "XDG_CONFIG_HOME=" + home,
		"UR_INSTANCE=" + self.settings.Instance, "TERM=dumb", "TZ=" + self.zonePath,
	}}

	settings := sdk.DefaultSidecarSettings()
	settings.Instance = self.settings.Instance
	if desk.app, err = sdk.NewSidecarRemote(nil, settings); err != nil {
		t.Fatalf("open the laptop's app: %v", err)
	}
	t.Cleanup(desk.app.Close)
	if desk.view, err = desk.app.NewHarness("{}"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(desk.view.AddListener(desk.events).Close)
	self.keeps(due26Laptop, due26RunView, desk.events.shown)
	return desk
}

// One agent's part in a desk's test. The agent alone runs on its model, so its
// answers and its requests are counted apart from every other agent's.
type dueRole struct {
	stack *dueStack
	model string
	count int
}

// The answers model gives from here on.
func (self *dueStack) role(model string) *dueRole {
	return &dueRole{stack: self, model: model, count: len(self.calls(model))}
}

// What the Harness asks an agent's own model to do with a delivery whose task, in the person's words, names a file the
// agent read or wrote, or asks for a report (§31.9).
const dueGrading = "Grade the result. Take the person's words first"

// Whether a request is that one, which no turn of the agent's conversation answers.
func dueGrades(request *sidecar.InferRequest) bool {
	if len(request.Messages) == 0 {
		return false
	}
	last := request.Messages[len(request.Messages)-1]
	return last.Role == sidecar.InferRoleUser && strings.Contains(last.Text(), dueGrading)
}

// Scripts a model's grade of one delivery, before it: every criterion met, each with a quote of the result, or of the
// source where facts are graded.
func dueGrade(t testing.TB, scripts *computetest.ScriptedModel, model, result, source string) {
	t.Helper()
	rows := []map[string]any{}
	for _, category := range []string{"delivery", "shape", "faithfulness", "consistency", "usability", "finish"} {
		quote := result
		if category == "faithfulness" {
			quote = source
		}
		rows = append(rows, map[string]any{"category": category, "criterion": "It does what was asked", "met": true, "evidence": quote})
	}
	grade, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if err := scripts.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: dueGrading},
		Text: []string{string(grade)}, Usage: &sidecar.InferUsage{InputTokens: 90, OutputTokens: 12}}); err != nil {
		t.Fatal(err)
	}
}

// The requests of a model's agents, oldest first.
func (self *dueStack) calls(model string) []*sidecar.InferRequest {
	requests := []*sidecar.InferRequest{}
	for _, call := range self.model.Calls() {
		if call.Name == model && !dueGrades(call.Request) {
			requests = append(requests, call.Request)
		}
	}
	return requests
}

// The end of each model's last request and each agent's open waits, for a failure's message.
func (self *dueStack) tails() string {
	last := map[string]*sidecar.InferRequest{}
	for _, call := range self.model.Calls() {
		last[call.Name] = call.Request
	}
	var text strings.Builder
	for _, name := range slices.Sorted(maps.Keys(last)) {
		tail := dueTail(last[name])
		fmt.Fprintf(&text, "%s heard\n%s\n", name, tail[max(0, len(tail)-2000):])
	}
	for _, call := range self.model.Calls() {
		if call.Turn < 0 && len(call.Request.Messages) != 0 {
			asked := call.Request.Messages[len(call.Request.Messages)-1].Text()
			fmt.Fprintf(&text, "%s had no answer in the script for\n%s\n", call.Name, asked[:min(len(asked), 500)])
		}
	}
	harness, err := self.laptop.Sidecar().Harness()
	if err != nil {
		return text.String()
	}
	for _, agent := range harness.Agents() {
		activity, err := harness.WorkActivity(agent.Id(), agent.Run().Id())
		fmt.Fprintf(&text, "%s is %s, %q, waiting on %+v, %v\n", agent.Name(), activity.Busy, activity.Activity, activity.Waits, err)
	}
	return text.String()
}

// The request a taken answer answers.
func (self *dueStack) heard(t testing.TB, turn *dueTurn) *sidecar.InferRequest {
	t.Helper()
	call := self.model.Took(turn.scripted)
	if call == nil {
		t.Fatalf("no request took the scripted answer %d", turn.index+1)
	}
	return call.Request
}

// Waits until an agent has nothing left to do, which with every answer given takes moments.
func (self *dueStack) idle(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) {
	t.Helper()
	window, cancel := context.WithTimeout(ctx, 2*self.settings.TerminalTimeout)
	defer cancel()
	if err := agent.WaitForIdle(window); err != nil {
		t.Fatalf("wait for %s: %v\n%s", agent.Name(), err, self.tails())
	}
}

// Adds the role's next answer, held until the test releases it.
func (self *dueRole) turn(t testing.TB, text string, calls ...*computetest.ScriptedToolCall) *dueTurn {
	t.Helper()
	turn := &dueTurn{index: self.count, stall: computetest.NewScriptedStall(0)}
	self.count++
	scripted := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: self.model}, ToolCalls: calls, Stall: turn.stall,
		Usage: &sidecar.InferUsage{InputTokens: 90, OutputTokens: 12}}
	if text != "" {
		scripted.Text = []string{text}
	}
	turn.scripted = scripted
	if err := self.stack.model.Script(scripted); err != nil {
		t.Fatal(err)
	}
	return turn
}

// Waits until the role's model holds this turn's request and returns that request.
func (self *dueRole) request(ctx context.Context, t testing.TB, turn *dueTurn) *sidecar.InferRequest {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.stack.settings.TerminalTimeout)
	defer cancel()
	select {
	case <-turn.stall.Reached():
		return self.stack.heard(t, turn)
	case <-ctx.Done():
		t.Fatalf("%s never took request %d (%d taken): %v\n%s", self.model, turn.index+1, len(self.stack.calls(self.model)), ctx.Err(), self.stack.tails())
		return nil
	}
}

// Fails unless the request's meter counts a window of this many minutes from start, and goes on with rest. The count is
// at most the time gone by, of which an outage takes a minute.
func (self *dueDesk) wantCount(t testing.TB, request *sidecar.InferRequest, start time.Time, window int, rest string) {
	t.Helper()
	meter, spent := dueMeter(t, request), int(self.clock.Now().Sub(start)/time.Minute)
	for minute := range spent + 1 {
		if strings.Contains(meter, fmt.Sprintf("| %d of %d min%s", minute, window, rest)) {
			return
		}
	}
	t.Fatalf("%d minutes into its %d the agent reads %q", spent, window, meter)
}

// Runs ur at the laptop's terminal and returns what it printed.
func (self *dueDesk) ur(ctx context.Context, t testing.TB, args ...string) string {
	t.Helper()
	window, cancel := context.WithTimeout(ctx, self.settings.TerminalTimeout)
	defer cancel()
	shown := dueTyped(window, t, self.terminal, args...)
	self.keepsText(due26Laptop, due26TerminalView, shown)
	return shown
}

// Runs ur in a terminal of its own and returns what it printed.
func dueTyped(ctx context.Context, t testing.TB, cli *userGatewayCli, args ...string) string {
	t.Helper()
	command := cli.command(ctx, cli.executable, args...)
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatalf("open a terminal for ur %v: %v", args, err)
	}
	defer terminal.Close()
	output, readErr := io.ReadAll(terminal)
	text := strings.ReplaceAll(string(output), "\r\n", "\n")
	// a Linux terminal ends with EIO once its last process has gone
	if err := command.Wait(); err != nil || readErr != nil && !errors.Is(readErr, syscall.EIO) {
		t.Fatalf("ur %v: %v, %v\n%s", args, err, readErr, text)
	}
	return text
}

// The laptop agent registered as name, opened in the app where it is not yet.
func (self *dueDesk) agent(t testing.TB, name, model string) (string, sidecar.HarnessAgent) {
	t.Helper()
	return self.paired(t, name, model, "")
}

// The same with a mentor beside it.
func (self *dueDesk) paired(t testing.TB, name, model, mentor string) (string, sidecar.HarnessAgent) {
	t.Helper()
	fields := map[string]string{"name": name, "model": model}
	if mentor != "" {
		fields["mentor"] = mentor
	}
	spec, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	id, err := self.view.NewAgent(string(spec))
	if err != nil {
		t.Fatalf("open %s in the laptop's app: %v", name, err)
	}
	parsed, err := sidecar.ParseId(id)
	if err != nil {
		t.Fatal(err)
	}
	agent, ok := self.harness.Agent(parsed)
	if !ok || agent.Name() != name {
		t.Fatalf("the app opened another agent than %s", name)
	}
	return id, agent
}

// Has the laptop run these models once each. It has then seen what a call to
// one takes, and lets calls to several run side by side.
func (self *dueDesk) knows(ctx context.Context, t testing.TB, models ...string) {
	t.Helper()
	for i, model := range models {
		id, agent := self.agent(t, fmt.Sprintf("greeting-%d", i+1), model)
		role := self.role(model)
		turn := role.turn(t, "Hello.")
		if err := self.view.Prompt(id, "Say hello."); err != nil {
			t.Fatal(err)
		}
		role.request(ctx, t, turn)
		turn.stall.Release()
		self.idle(ctx, t, agent)
		agent.Close()
	}
}

// Puts a file of Dana's in the folder of the laptop's only agent.
func (self *dueDesk) put(t testing.TB, path, text string) {
	t.Helper()
	folders, err := os.ReadDir(self.workspace)
	if err != nil || len(folders) != 1 {
		t.Fatalf("the laptop's agents have %d folders: %v", len(folders), err)
	}
	path = filepath.Join(self.workspace, folders[0].Name(), filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// What the file at path reads in each agent's folder that has one.
func (self *dueDesk) files(t testing.TB, path string) []string {
	t.Helper()
	folders, err := os.ReadDir(self.workspace)
	if err != nil {
		t.Fatal(err)
	}
	texts := []string{}
	for _, folder := range folders {
		data, err := os.ReadFile(filepath.Join(self.workspace, folder.Name(), filepath.FromSlash(path)))
		if err == nil {
			texts = append(texts, string(data))
		} else if !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	return texts
}

// Fails unless an agent's folder on the laptop holds this file with exactly text.
func (self *dueDesk) workspaceHolds(t testing.TB, path, text string) {
	t.Helper()
	if texts := self.files(t, path); !slices.Contains(texts, text) {
		t.Fatalf("the agents' folders hold %s as %q\n%s", path, texts, self.tails())
	}
}

// The private run card of an agent as the laptop's app shows it.
func (self *dueDesk) card(t testing.TB, id string) sidecar.HarnessRunCard {
	t.Helper()
	raw, err := self.view.RunCard(id)
	if err != nil {
		t.Fatalf("read a run card at the laptop: %v", err)
	}
	var card sidecar.HarnessRunCard
	if err := json.Unmarshal([]byte(raw), &card); err != nil {
		t.Fatal(err)
	}
	self.keepsText(due26Laptop, dueCardView, strings.Join(card.Lines(), "\n"))
	return card
}

// The deadlines a run's signed record keeps, oldest first, read back once the
// laptop has published them.
func (self *dueDesk) recordedDeadlines(ctx context.Context, t testing.TB, run sidecar.Id) []sidecar.HarnessDeadline {
	t.Helper()
	if err := self.laptopRecord.Flush(ctx); err != nil {
		t.Fatalf("publish the laptop's record: %v", err)
	}
	return dueRecordedDeadlines(ctx, t, self.laptopRecord, run)
}

// The same from any published record.
func dueRecordedDeadlines(ctx context.Context, t testing.TB, writer *sidecar.SidecarRecord, run sidecar.Id) []sidecar.HarnessDeadline {
	t.Helper()
	_, entries := userProgramPi(ctx, t, writer, run)
	readings := []sidecar.HarnessDeadline{}
	for _, entry := range entries {
		data, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		var custom struct {
			CustomType string                  `json:"customType"`
			Data       sidecar.HarnessDeadline `json:"data"`
		}
		if json.Unmarshal(data, &custom) == nil && custom.CustomType == dueRecordedDeadline {
			readings = append(readings, custom.Data)
		}
	}
	return readings
}

// The kind of a deadline's entry in a run's record.
const dueRecordedDeadline = "ur_deadline"

// Where the runner asked for faults, evs goes away here and comes back on its
// stores, with the agents still at work.
func (self *dueDesk) interruptStore(t testing.TB) {
	t.Helper()
	if self.qualification == nil || !self.qualification.chaos {
		return
	}
	block := self.world.Block(WorldBlockEvs)
	runs := block.RunCount()
	if err := self.world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop evs: %v", err)
	}
	if err := self.world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("start evs again: %v", err)
	}
	if block.RunCount() != runs+1 {
		t.Fatal("evs did not restart exactly once")
	}
	self.qualification.faults++
}

// A strong local model of a DUE case, measured only where it has settings.
func dueNamedModel(name string, settings *sidecar.HarnessModelSettings) (*sidecar.InferManifestModel, string) {
	model := computetest.ScriptedManifestModel(name)
	model.Family = "synthetic-" + name
	// room for the whole tool set, which a model of a small window does without (§7.4)
	model.ContextWindow = 256 * 1024
	if settings != nil {
		model.HarnessStrength, model.Measured = sidecar.HarnessStrengthStrong, true
		model.MeasuredOn = settings.MeasuredOn
		// a manifest refuses a row that decides nothing beside its date
		if *settings != (sidecar.HarnessModelSettings{MeasuredOn: settings.MeasuredOn}) {
			model.HarnessSettings = settings
		}
	}
	return model, fmt.Sprintf("local-%s-off", name)
}

// Fails unless a clock reads this due time to the millisecond.
func dueWantDue(t testing.TB, what string, reading sidecar.HarnessDeadline, due time.Time, source string) {
	t.Helper()
	if difference := reading.Due.Sub(due).Abs(); difference >= time.Millisecond || reading.Source != source {
		t.Fatalf("%s is due %s from %q, want %s from %q", what, reading.Due.Local().Format(time.TimeOnly), reading.Source,
			due.Local().Format(time.TimeOnly), source)
	}
}
