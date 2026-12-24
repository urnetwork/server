//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The laptop DUE-6 to DUE-10 run on: a stock daemon over an enrolled device,
// the desktop SDK and the terminal in front of it, and a clock the test moves
// while a scripted model call is in flight.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Real time with the test's moves added.
type due6Calendar struct {
	sidecar.RealClock
	offset atomic.Int64
}

func (self *due6Calendar) Now() time.Time {
	return time.Now().Add(time.Duration(self.offset.Load()))
}

func (self *due6Calendar) advanceTo(at time.Time) {
	self.offset.Store(int64(time.Until(at)))
}

// A device calendar that follows real time between the test's moves. A wait
// for an absolute time ends when either reaches it, so a job's cutoff fires at
// the run's deadline without the test waiting for it.
type due6Clock struct {
	due6Calendar
	stateLock sync.Mutex
	waits     map[*due6Wait]time.Time
}

type due6Wait struct {
	call func()
	stop func() bool
}

func newDue6Clock() *due6Clock {
	return &due6Clock{waits: map[*due6Wait]time.Time{}}
}

// See sidecar.ClockAt.
func (self *due6Clock) AfterAt(at time.Time) <-chan time.Time {
	fired := make(chan time.Time, 1)
	self.AfterFuncAt(at, func() { fired <- self.Now() })
	return fired
}

// See sidecar.ClockAt.
func (self *due6Clock) AfterFuncAt(at time.Time, call func()) func() bool {
	wait := &due6Wait{call: call}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.waits[wait] = at
	wait.stop = self.AfterFunc(at.Sub(self.Now()), func() {
		if self.take(wait) {
			call()
		}
	})
	return func() bool {
		if !self.take(wait) {
			return false
		}
		wait.stop()
		return true
	}
}

// Whether this caller is the one to end the wait.
func (self *due6Clock) take(wait *due6Wait) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	_, pending := self.waits[wait]
	delete(self.waits, wait)
	return pending
}

// Moves the calendar forward, ending each wait it passes in time order.
func (self *due6Clock) moveTo(at time.Time) {
	self.advanceTo(at)
	self.stateLock.Lock()
	due := []*due6Wait{}
	for wait, limit := range self.waits {
		if !limit.After(at) {
			due = append(due, wait)
		}
	}
	slices.SortFunc(due, func(a, b *due6Wait) int { return self.waits[a].Compare(self.waits[b]) })
	self.stateLock.Unlock()
	for _, wait := range due {
		if self.take(wait) {
			wait.stop()
			wait.call()
		}
	}
}

// One enrolled laptop. The person reads and steers it from the desktop SDK and
// from the ur CLI, both of them clients of its daemon's socket.
type due6Desk struct {
	settings *due6Settings
	world    *World
	space    *sdk.NetworkSpace
	network  *WorldNetwork
	owner    *sidecart3.T3Device
	core     *sidecar.Sidecar
	record   *sidecar.SidecarRecord
	harness  *sidecar.Harness
	vaultId  sidecar.Id
	clock    *due6Clock
	// The time the first run is asked for.
	start time.Time
	model *computetest.ScriptedModel
	// How many answers the case has scripted.
	scripted int
	// The person's store, which can hold a repo's reads.
	hold *due6Hold
	// Nil where nothing the laptop does waits for the person.
	gate     *sidecar.ApprovalGate
	daemon   *sidecar.Daemon
	app      *sdk.Sidecar
	view     *sdk.SidecarHarness
	terminal *userGatewayCli
	// The folder each agent's workspace is made in.
	folder string
	// Nil where the case has no phone.
	phone   *due6Phone
	privacy *due6Privacy
}

// What a case's laptop has.
type due6Settings struct {
	Models []*sidecar.InferManifestModel
	// The wall time in the person's zone at which the first run is asked for.
	Hour   int
	Minute int
	// How long the fixture has to open before that time.
	Lead time.Duration
	// The longest the laptop's clock moves in a case.
	Calendar time.Duration
	// The time a whole case has.
	StepTimeout time.Duration
	// The time a held read has to reach the store, and to be given up.
	HoldTimeout time.Duration
	// How often the phone asks whether the laptop answers.
	ProbeInterval time.Duration
	// Whether the person's phone is enrolled beside the laptop and reaches it.
	Phone bool
	// Whether the laptop's outward calls wait for the person's approval.
	Approvals bool
	// Whether Api may wake the person's phone.
	Wake bool
	// The case's shared close (INTEGRATION.md 10.3), which hears the world from its start and ends the case once run
	// and the desk's own checks are done. Nil for a case that makes none.
	Close *caseClose
}

func defaultDue6Settings(models ...*sidecar.InferManifestModel) *due6Settings {
	return &due6Settings{Models: models, Hour: 15, Lead: 10 * time.Minute, Calendar: 24 * time.Hour, StepTimeout: 8 * time.Minute, HoldTimeout: time.Minute,
		ProbeInterval: 200 * time.Millisecond}
}

// Puts the person in a zone where it is about to be the case's hour, so each
// time a surface shows is the one the case names. A zone's offset is in whole
// minutes, as a time on the wire writes it. Returns that hour's instant.
func (self *due6Settings) enterZone(t *testing.T) time.Time {
	t.Helper()
	start := time.Now().Add(self.Lead).Truncate(time.Minute)
	utc := start.UTC()
	const halfDay = 12 * 60
	offset := self.Hour*60 + self.Minute - utc.Hour()*60 - utc.Minute()
	offset = (offset+3*halfDay)%(2*halfDay) - halfDay
	previous := time.Local
	time.Local = time.FixedZone("Dana", offset*60)
	t.Cleanup(func() { time.Local = previous })
	return start
}

// Writes the person's zone as a TZif file, which the ur processes read from TZ.
func due6ZoneFile(t testing.TB) string {
	t.Helper()
	name, offset := time.Now().Zone()
	data := []byte("TZif\x00" + strings.Repeat("\x00", 15))
	// no transitions, one zone type, and the bytes of its name
	for _, count := range []uint32{0, 0, 0, 0, 1, uint32(len(name) + 1)} {
		data = binary.BigEndian.AppendUint32(data, count)
	}
	data = binary.BigEndian.AppendUint32(data, uint32(int32(offset)))
	data = append(append(append(data, 0, 0), name...), 0)
	path := filepath.Join(t.TempDir(), "zone")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Opens the laptop on settings and runs the scenario against it. The run ends
// with the checks every case makes.
func withDue6Desk(t *testing.T, settings *due6Settings, run func(testing.TB, context.Context, *due6Desk)) {
	t.Helper()
	requireUserSdkFixture(t)
	executable := os.Getenv("UR_START3_CLI")
	if !filepath.IsAbs(executable) {
		t.Skip("requires the matching stock ur binary in UR_START3_CLI")
	}
	start := settings.enterZone(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: settings.Models})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		clock := newDue6Clock()
		world, space := newUserSdkWorld(t, func(options *WorldSettings) {
			if settings.Wake {
				options.SidecarYamlLines = append(options.SidecarYamlLines, "  wake: {enabled: true}")
			}
			if settings.Close != nil {
				settings.Close.join(options)
			}
		})
		defer world.Close()
		defer space.Close()
		hold := &due6Hold{wait: settings.HoldTimeout, repoReads: map[string]*due6HeldRead{}}
		privacy := newDue6Privacy(t, world, hold)
		ctx, cancel := world.StepContext(t.Context(), settings.StepTimeout)
		defer cancel()
		adjust := func(core *sidecar.SidecarSettings) {
			core.Attest.FetchBaseUrls = nil
			if core.Harness == nil {
				core.Harness = sidecar.DefaultHarnessSettings()
			}
			// the runs and their schedules alone move: the services hold a device's proofs and writes to their own time
			core.Harness.SetClockForTest(clock)
			core.Program.SetScheduleClockForTest(clock)
			// an awake laptop renews its claim on a run every half minute, which a jump of the runs' clock leaves no time for
			core.Harness.SessionClaimDuration, core.Harness.SessionClaimMaxDuration = settings.Calendar, settings.Calendar
			// a phone asks its laptop once a minute whether it answers, and an ask that a moving configuration discarded counts
			core.Ssh.RemoteHarnessProbeInterval = settings.ProbeInterval
		}
		network, err := world.AddNetwork(ctx, "dana-deadline", 1, func(_ string, core *sidecar.SidecarSettings) { adjust(core) })
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, 4*time.Hour); err != nil {
			t.Fatalf("enable the private hosted record vault: %v", err)
		}
		owner := network.Owner()
		var phone *userSdkPhone
		if settings.Phone {
			phone = openDue6Phone(ctx, t, space, network, adjust)
			defer phone.close(t)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		core := owner.Sidecar()
		desk := &due6Desk{settings: settings, world: world, space: space, network: network, owner: owner, core: core, vaultId: vaultId,
			clock: clock, start: start, model: model, folder: t.TempDir(), privacy: privacy, hold: hold}
		defer hold.releaseAll()
		desk.record = prepareUserBotFileRecord(ctx, t, core)
		if err := core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		if desk.harness, err = core.Harness(); err != nil {
			t.Fatal(err)
		}
		desk.harness.SetHost(userBotFileWorkspace(desk.folder))
		if settings.Approvals {
			// no policy document: only the implicit one lets a person's phone attach to their laptop (QD-1417)
			if desk.gate, err = world.InstallApprovalGate(ctx, owner); err != nil {
				t.Fatal(err)
			}
		}
		desk.startDaemon(ctx, t, executable)
		if phone != nil {
			desk.phone = desk.reachFrom(ctx, t, phone)
		}
		run(t, ctx, desk)
		if left := model.Remaining(); left != 0 {
			t.Errorf("the case left %d of its scripted answers unused", left)
		}
		privacy.check(t, world)
		if settings.Close != nil {
			settings.Close.finish(ctx, t)
		}
	})
}

// What a chaos run adds to a case: evs's answer to one of the first pushes of what the desk's runs write to the vault is
// lost, where the case then reads the clock, the steers and the deliveries of each. The func it returns ends it.
func (self *due6Desk) losePush(t testing.TB, stock *userVariantRun) (over func()) {
	t.Helper()
	return stock.Disturb(t, self.world, 0, 1, userLostPush(1+int(stock.Seed%3), self.vaultId))
}

// Serves the shipped Harness methods on a private socket and opens both of the
// person's clients on it.
func (self *due6Desk) startDaemon(ctx context.Context, t testing.TB, executable string) {
	t.Helper()
	// a Unix socket's path is short, so it cannot live under the test's own directory
	home, err := os.MkdirTemp("/tmp", "ur-due6-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(home); err != nil {
			t.Error(err)
		}
	})
	const instance = "due"
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: home, StateDirectory: filepath.Join(home, "state", "ur", instance), Version: sidecar.Version,
		SocketPath: filepath.Join(home, "ur", instance+".sock"), Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	self.daemon = daemon
	if err := daemon.AddSidecar(self.core.Identity().NetworkId, self.core); err != nil {
		daemon.Close()
		t.Fatal(err)
	}
	for _, method := range daemon.HarnessMethods() {
		if err := daemon.RegisterMethod(method); err != nil {
			daemon.Close()
			t.Fatal(err)
		}
	}
	finished := make(chan error, 1)
	go func() { finished <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-finished; err != nil {
			t.Errorf("close the laptop's daemon: %v", err)
		}
	})
	t.Setenv("XDG_RUNTIME_DIR", home)
	self.terminal = &userGatewayCli{executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + home, "XDG_STATE_HOME=" + filepath.Join(home, "state"),
		"XDG_CONFIG_HOME=" + home, "UR_INSTANCE=" + instance, "TERM=dumb", "TZ=" + due6ZoneFile(t),
	}}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = instance
	if self.app, err = sdk.NewSidecarRemote(nil, settings); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.app.Close)
	if self.view, err = self.app.NewHarness("{}"); err != nil {
		t.Fatal(err)
	}
}

// Runs one ur command on a controlling terminal and returns what it showed. A
// command that asks reads answer once its prompt is on the screen.
func (self *due6Desk) ur(ctx context.Context, t testing.TB, answer string, args ...string) (output string) {
	t.Helper()
	defer func() { thrShowed(thrCloseLaptop, thrCloseTerminal, "$ ur "+strings.Join(args, " ")+"\n"+output) }()
	command := self.terminal.command(ctx, self.terminal.executable, args...)
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatalf("open a terminal for ur %v: %v", args, err)
	}
	defer terminal.Close()
	var shown bytes.Buffer
	var chunk [4096]byte
	for {
		n, err := terminal.Read(chunk[:])
		shown.Write(chunk[:n])
		if answer != "" && strings.Contains(shown.String(), "?") {
			if _, err := io.WriteString(terminal, answer+"\n"); err != nil {
				t.Fatal(err)
			}
			answer = ""
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, syscall.EIO) {
				t.Fatalf("read ur %v: %v", args, err)
			}
			// a command that refuses says so on the terminal, which the case reads
			var exited *exec.ExitError
			if err := command.Wait(); err != nil && !errors.As(err, &exited) {
				t.Fatalf("wait for ur %v: %v", args, err)
			}
			return strings.ReplaceAll(shown.String(), "\r\n", "\n")
		}
	}
}

// One agent's run as the desktop app sees it, and the model calls it makes.
type due6Run struct {
	desk    *due6Desk
	agentId string
	name    string
	// The canonical name of the model that answers it.
	model string
	// The agent as its own Harness holds it.
	agent sidecar.HarnessAgent
	// The agent's own folder on the laptop.
	workspace string
	requested time.Time
	// How the person sends a request, and reads the run's clock.
	prompt   func(text string) error
	deadline func() (*sidecar.HarnessDeadline, error)

	stateLock sync.Mutex
	events    []*sidecar.HarnessEvent
	changed   chan struct{}
}

// Opens a named agent from the desktop SDK and listens to it.
func (self *due6Desk) agent(t testing.TB, name, model string) *due6Run {
	t.Helper()
	return self.agentOf(t, map[string]any{"name": name, "model": model})
}

// Opens the agent the person's settings describe.
func (self *due6Desk) agentOf(t testing.TB, settings map[string]any) *due6Run {
	t.Helper()
	name, model := settings["name"].(string), settings["model"].(string)
	spec, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	before := self.folders(t)
	id, err := self.view.NewAgent(string(spec))
	if err != nil {
		t.Fatalf("open %s on the laptop: %v", name, err)
	}
	made := slices.DeleteFunc(self.folders(t), func(folder string) bool { return slices.Contains(before, folder) })
	if len(made) != 1 {
		t.Fatalf("%s opened %d workspaces", name, len(made))
	}
	run := self.watch(t, id, name)
	run.model, run.agent, run.workspace = model, userBotFileAgent(t, self.core, id), made[0]
	run.prompt = func(text string) error { return self.view.Prompt(id, text) }
	run.deadline = func() (*sidecar.HarnessDeadline, error) {
		raw, err := self.view.Deadline(id)
		if err != nil {
			return nil, err
		}
		clock := &sidecar.HarnessDeadline{}
		return clock, json.Unmarshal([]byte(raw), clock)
	}
	return run
}

// Listens to one agent of the laptop from the desktop SDK, whoever started it.
func (self *due6Desk) watch(t testing.TB, id, name string) *due6Run {
	t.Helper()
	run := &due6Run{desk: self, agentId: id, name: name, changed: make(chan struct{})}
	listener := self.view.AddListener(userModelHarnessListener(func(line string) {
		event := &sidecar.HarnessEvent{}
		if json.Unmarshal([]byte(line), event) == nil && event.Agent == id {
			run.observe(event)
		}
	}))
	t.Cleanup(listener.Close)
	return run
}

// The agents' folders on the laptop so far.
func (self *due6Desk) folders(t testing.TB) []string {
	t.Helper()
	entries, err := os.ReadDir(self.folder)
	if err != nil {
		t.Fatal(err)
	}
	folders := []string{}
	for _, entry := range entries {
		folders = append(folders, filepath.Join(self.folder, entry.Name()))
	}
	return folders
}

// Puts a file in the agent's folder before it starts, as the person's own.
func (self *due6Run) seed(t testing.TB, name, content string) {
	t.Helper()
	path := filepath.Join(self.workspace, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The file the person finds in the agent's folder, "" where there is none.
func (self *due6Run) file(t testing.TB, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(self.workspace, filepath.FromSlash(name)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(data)
}

// Keeps one event of the run and wakes what waits for it.
func (self *due6Run) observe(event *sidecar.HarnessEvent) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.events = append(self.events, event)
	close(self.changed)
	self.changed = make(chan struct{})
}

// The run's events of kind so far, in order.
func (self *due6Run) seen(kind sidecar.HarnessEventType) []*sidecar.HarnessEvent {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	found := []*sidecar.HarnessEvent{}
	for _, event := range self.events {
		if event.Type == kind {
			found = append(found, event)
		}
	}
	return found
}

// Waits until the app has shown count events of kind.
func (self *due6Run) await(ctx context.Context, t testing.TB, kind sidecar.HarnessEventType, count int) []*sidecar.HarnessEvent {
	t.Helper()
	for {
		self.stateLock.Lock()
		changed := self.changed
		self.stateLock.Unlock()
		if found := self.seen(kind); len(found) >= count {
			return found
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the app never showed %d %s events (%d so far): %v\n%s", count, kind, len(self.seen(kind)), ctx.Err(), self.trace())
		}
	}
}

// One model call of a run. The clock moves to at while the call is in flight,
// so the calls it answers with run at that time, and act is what the person
// does meanwhile.
type due6Turn struct {
	at time.Duration
	// What wakes the settled agent for this call, nil where it still works.
	wake func()
	act  func()
	// The clock's words on the request's newest meter line, exactly.
	clock string
	sees  []string
	lacks []string
	text  string
	calls []*computetest.ScriptedToolCall
}

// One scripted answer, held from its request until the case lets it go.
type due6Answer struct {
	desk  *due6Desk
	index int
	stall *computetest.ScriptedStall
}

// Scripts what model answers its next request with.
func (self *due6Desk) script(t testing.TB, model string, turn *due6Turn) *due6Answer {
	t.Helper()
	answer := &due6Answer{desk: self, index: self.scripted, stall: computetest.NewScriptedStall(0)}
	scripted := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model}, ToolCalls: turn.calls, Stall: answer.stall,
		Usage: &sidecar.InferUsage{InputTokens: 100, OutputTokens: 10}}
	if turn.text != "" {
		scripted.Text = []string{turn.text}
	}
	if err := self.model.Script(scripted); err != nil {
		t.Fatal(err)
	}
	self.scripted++
	return answer
}

// Waits until model holds the answer's request.
func (self *due6Answer) reached(ctx context.Context, t testing.TB, what string) {
	t.Helper()
	select {
	case <-self.stall.Reached():
	case <-ctx.Done():
		t.Fatalf("%s never asked its model: %v", what, ctx.Err())
	}
}

// Everything the answer's request carried after the model's last answer.
func (self *due6Answer) news(t testing.TB) string {
	t.Helper()
	for _, call := range self.desk.model.Calls() {
		if call.Turn == self.index {
			return due6News(call.Request)
		}
	}
	t.Fatalf("no request took the scripted answer %d", self.index+1)
	return ""
}

// Sends the prompt and plays the model's turns in order. Each request's news is
// held against the turn it opens.
func (self *due6Run) play(ctx context.Context, t testing.TB, prompt string, turns []*due6Turn) []string {
	t.Helper()
	settled := len(self.seen(sidecar.HarnessEventAgentSettled))
	answers := make([]*due6Answer, len(turns))
	for i, turn := range turns {
		answers[i] = self.desk.script(t, self.model, turn)
		defer answers[i].stall.Release()
	}
	if self.desk.clock.Now().Before(self.desk.start) {
		self.desk.clock.moveTo(self.desk.start)
	}
	if err := self.prompt(prompt); err != nil {
		t.Fatal(err)
	}
	finished := false
	defer func() {
		// a turn that ends the test leaves its run to read
		if t.Failed() && !finished {
			t.Log(self.trace())
		}
	}()
	news := []string{}
	for i, turn := range turns {
		if turn.wake != nil {
			settled++
			self.await(ctx, t, sidecar.HarnessEventAgentSettled, settled)
			turn.wake()
		}
		self.awaitCall(ctx, t, answers[i].stall, i, settled)
		if i == 0 {
			self.requested = self.clock(t).Requested
		}
		text := answers[i].news(t)
		news = append(news, text)
		if clock := due6ClockText(text); turn.clock != "" && clock != turn.clock {
			t.Errorf("%s's model call %d read the clock %q, not %q", self.name, i+1, clock, turn.clock)
		}
		for _, want := range turn.sees {
			if !strings.Contains(text, want) {
				t.Errorf("%s's model call %d did not read %q", self.name, i+1, want)
			}
		}
		clocked := due6WaitsText.ReplaceAllString(text, "")
		for _, never := range turn.lacks {
			if strings.Contains(clocked, never) {
				t.Errorf("%s's model call %d read %q", self.name, i+1, never)
			}
		}
		if turn.at != 0 {
			self.desk.clock.moveTo(self.requested.Add(turn.at))
		}
		if turn.act != nil {
			turn.act()
		}
		answers[i].stall.Release()
	}
	self.await(ctx, t, sidecar.HarnessEventAgentSettled, settled+1)
	if t.Failed() {
		t.Log(self.trace())
	}
	finished = true
	return news
}

// Waits until the model holds the turn at index, or fails once the run settles without asking for it.
func (self *due6Run) awaitCall(ctx context.Context, t testing.TB, stall *computetest.ScriptedStall, index, settled int) {
	t.Helper()
	for {
		self.stateLock.Lock()
		changed := self.changed
		self.stateLock.Unlock()
		if len(self.seen(sidecar.HarnessEventAgentSettled)) > settled {
			t.Fatalf("the run settled before model call %d", index+1)
		}
		select {
		case <-stall.Reached():
			return
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the run never made model call %d: %v", index+1, ctx.Err())
		}
	}
}

// The run's clock as the app reads it.
func (self *due6Run) clock(t testing.TB) *sidecar.HarnessDeadline {
	t.Helper()
	clock, err := self.deadline()
	if err != nil {
		t.Fatalf("read %s's deadline: %v", self.name, err)
	}
	return clock
}

// Waits until the app's list of agents shows the run at work, its line beginning with words.
func (self *due6Run) awaitBusy(ctx context.Context, t testing.TB, words string) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, self.name+" at work with "+words, func(context.Context) (bool, error) {
		raw, err := self.desk.view.Agents()
		if err != nil {
			return false, err
		}
		rows := []struct {
			Agent    string                      `json:"agent"`
			Activity *sidecar.HarnessRunActivity `json:"run_activity"`
		}{}
		if err := json.Unmarshal([]byte(raw), &rows); err != nil {
			return false, err
		}
		for _, row := range rows {
			if row.Agent == self.agentId && row.Activity != nil && row.Activity.Activity != nil && row.Activity.Deadline != nil {
				return row.Activity.Activity.Busy == sidecar.AgentStateWorking && strings.HasPrefix(row.Activity.Deadline.CardLine(self.desk.clock.Now()), words), nil
			}
		}
		return false, nil
	})
}

// The run's private card as the person opens it.
func (self *due6Run) card(t testing.TB) *sidecar.HarnessRunCard {
	t.Helper()
	raw, err := self.desk.view.RunCard(self.agentId)
	if err != nil {
		t.Fatalf("read %s's card: %v", self.name, err)
	}
	card := &sidecar.HarnessRunCard{}
	if err := json.Unmarshal([]byte(raw), card); err != nil {
		t.Fatal(err)
	}
	thrShowed(thrCloseLaptop, dueCardView, strings.Join(card.Lines(), "\n"))
	return card
}

// Closes the agent as the app does when the person is through with it. What the desktop app showed of the run is kept
// for the case's close.
func (self *due6Run) close(t testing.TB) {
	t.Helper()
	text := &strings.Builder{}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, event := range self.events {
			data, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			text.Write(data)
			text.WriteByte('\n')
		}
	}()
	thrShowed(thrCloseLaptop, thrCloseRuns, text.String())
	if err := self.desk.view.Close(self.agentId); err != nil {
		t.Fatalf("close %s: %v", self.name, err)
	}
}

// Everything a request carries after the model's last answer.
func due6News(request *sidecar.InferRequest) string {
	start := 0
	for i, message := range request.Messages {
		if message.Role == sidecar.InferRoleAssistant {
			start = i + 1
		}
	}
	texts := []string{}
	for _, message := range request.Messages[start:] {
		texts = append(texts, message.Text())
	}
	return strings.Join(texts, "\n")
}

// The Harness's own meter line, the charge on a local model, then the clock.
var due6MeterLine = regexp.MustCompile(`(?m)^\[sidecar\] turn [^|]* \| context [^|]* \| in [^|]* \| local, no charge \| ([^|\n]*[^|\n ])`)

// How long a run waited so far and for what, a measure on the meter line (34.12) that may be as long as a time the Harness
// keeps to itself.
var due6WaitsText = regexp.MustCompile(` \| waits [^|\n]*`)

// The newest meter line's clock, or "" where the request carries no meter.
func due6ClockText(news string) string {
	lines := due6MeterLine.FindAllStringSubmatch(news, -1)
	if len(lines) == 0 {
		return ""
	}
	return lines[len(lines)-1][1]
}

// The run's meter lines, the ends of its calls and its stop, for a failure to read.
func (self *due6Run) trace() string {
	lines := []string{}
	for i, call := range self.desk.model.Calls() {
		news := due6News(call.Request)
		if len(news) > 1500 {
			news = news[:700] + "\n...\n" + news[len(news)-700:]
		}
		lines = append(lines, fmt.Sprintf("--- model call %d (%s, turn %d, %v)\n%s", i+1, call.Name, call.Turn, call.Err, news))
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	kinds := []string{}
	for _, event := range self.events {
		if event.Type != sidecar.HarnessEventMessageUpdate {
			kinds = append(kinds, string(event.Type))
		}
		if event.Type == sidecar.HarnessEventToolExecutionEnd {
			result := string(event.Field("result"))
			lines = append(lines, "ended: "+string(event.Field("toolCallId"))+" "+result[:min(len(result), 300)])
		}
		if event.Type == sidecar.HarnessEventAgentSettled {
			lines = append(lines, "settled: "+string(event.Field("stopReason"))+" "+string(event.Field("errorMessage")))
		}
	}
	return strings.Join(append(lines, "events: "+strings.Join(kinds, " ")), "\n")
}

// The scheduled leg a DUE test of this file reports, nil outside the scheduled runner.
type due6Qualification struct {
	name string
	seed uint64
}

// Reads the runner's leg, which for these cases is the default stack.
func readDue6Qualification(t testing.TB, name string) *due6Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	if !legSet && !variantSet {
		return nil
	}
	seedText := os.Getenv("SIDECAR_E2E_SEED")
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s runs as the default stack variant with a canonical decimal seed", name)
	}
	return &due6Qualification{name: name, seed: seed}
}

// Prints the leg's line for the scheduled report once every assertion held.
func (self *due6Qualification) report(t *testing.T) {
	t.Helper()
	if self == nil || t.Failed() || t.Skipped() {
		return
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":false,"faults":0}`,
		self.name, strconv.FormatUint(self.seed, 10))
}
