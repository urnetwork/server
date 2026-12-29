//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-11's laptop runs in a process of its own, so it can be killed as a
// person's machine is: its app, its daemon's socket and its Harness go at once,
// with nothing flushed. The case in the parent drives it as the desktop app and
// `ur` do, over that socket, and stands between the laptop alone and the store.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
)

const (
	userPar11LaptopEnv = "UR_SIDECAR_PAR11_LAPTOP_OF"
	userPar11Instance  = "par11"
	userPar11Stall     = "the store goes away"
	// how long the slowed store takes over each answer
	userPar11StoreDelay = 10 * time.Second
)

// One of Dana's long tasks: a plan and then a card a turn, each
// asked for once the call before has its result.
type userPar11Task struct {
	name   string
	prompt string
	turns  int
	// The turn whose answer waits until the case has cut the store off, zero for
	// none.
	stallAt int
}

var (
	userPar11FirstTask  = userPar11Task{name: "chapter", prompt: "Take notes on each chapter of the field guide.", turns: 23, stallAt: 4}
	userPar11SecondTask = userPar11Task{name: "index", prompt: "Write the index, a card for each letter.", turns: 20}
)

// The id of the task's tool call in one turn.
func (self *userPar11Task) callId(turn int) string {
	return fmt.Sprintf("%s-%02d", self.name, turn)
}

// The id of the task's plan.
func (self *userPar11Task) planId() string {
	return self.name + "-plan"
}

// Every call of the task, in order.
func (self *userPar11Task) callIds() []string {
	callIds := []string{self.planId()}
	for turn := 1; turn <= self.turns; turn += 1 {
		callIds = append(callIds, self.callId(turn))
	}
	return callIds
}

// What the turn's file says.
func (self *userPar11Task) card(turn int) string {
	return fmt.Sprintf("Card %d of the field guide's %s.", turn, self.name)
}

// What the model says once the task is done.
func (self *userPar11Task) answer() string {
	return "The " + self.name + " cards are all written."
}

// The task as the model works through it. Every call writes a file of the run's
// own workspace, which no store holds.
func (self *userPar11Task) script(t testing.TB, model *userParModel, stall *computetest.ScriptedStall) {
	t.Helper()
	turn := func(number int) *computetest.ScriptedTurn {
		if number > self.turns {
			return userParText(self.answer())
		}
		next := userParCalls(fmt.Sprintf("Card %d next. ", number), &computetest.ScriptedToolCall{Id: self.callId(number), Name: "write",
			Arguments: string(userProgramJson(t, map[string]any{"path": self.callId(number) + ".md",
				"content": self.card(number) + "\n"}))})
		if number == self.stallAt {
			next.Stall = stall
		}
		return next
	}
	model.onWork(t, self.planId(), self.prompt, turn(1))
	for number := 1; number <= self.turns; number += 1 {
		model.onResult(self.callId(number), func(string) *computetest.ScriptedTurn { return turn(number + 1) })
	}
}

// What the laptop's process is started with: its enrolled state, its keychain
// file and where its daemon listens.
type userPar11Input struct {
	ApiUrl        string
	PlatformUrl   string
	StateDir      string
	KeyPath       string
	Directory     string
	Home          string
	WorkDirectory string
	LaptopId      sidecar.Id
	// the store is on another device of the network, reached the way every device is
	StoreAtHome bool
	// it starts out of the store's reach
	Away bool
}

// One line of what the laptop tells the case, beside its socket: that it is up,
// that a scripted answer stands at its stall, and every event of its Harness in
// the order it was emitted.
type userPar11Line struct {
	Ready   bool                  `json:"ready,omitempty"`
	Stalled bool                  `json:"stalled,omitempty"`
	Event   *sidecar.HarnessEvent `json:"event,omitempty"`
	// when the laptop had the event
	At time.Time `json:"at,omitzero"`
}

// The laptop's platform keychain: each secret is on the disk
// before its store answers, as a keychain's is, so a kill loses none.
type userPar11Keys struct {
	s12SdkKeyStore
	path string
}

// The app's keys as the file at path has them.
func openUserPar11Keys(path string) (*userPar11Keys, error) {
	keys := &userPar11Keys{path: path}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return keys, json.Unmarshal(data, &keys.values)
}

// Replaces the file whole, so that a killed process leaves the old one or the new one.
func writeUserPar11Keys(path string, values map[string]string) error {
	data, err := json.Marshal(values)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".new", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// Writes the keys to the file.
func (self *userPar11Keys) keep() int32 {
	self.mu.Lock()
	defer self.mu.Unlock()
	if writeUserPar11Keys(self.path, self.values) != nil {
		return sdk.SidecarKeyStoreFailed
	}
	return sdk.SidecarKeyStoreOk
}

// The value is on disk before the answer.
func (self *userPar11Keys) PutSecret(name, value string) int32 {
	self.s12SdkKeyStore.PutSecret(name, value)
	return self.keep()
}

// The change is on disk before the answer.
func (self *userPar11Keys) DeleteSecret(name string) int32 {
	self.s12SdkKeyStore.DeleteSecret(name)
	return self.keep()
}

// The laptop itself, in its own process until it is killed or its standard input
// closes.
func runUserPar11Laptop(t *testing.T) {
	control := bufio.NewReader(os.Stdin)
	first, err := control.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read what the laptop starts with: %v", err)
	}
	input := &userPar11Input{}
	if err := json.Unmarshal(first, input); err != nil {
		t.Fatal(err)
	}
	// what it tries again and why, which the case shows only where it ends early
	if err := flag.Set("v", "1"); err != nil {
		t.Fatalf("raise the laptop's log level: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	feed := os.NewFile(3, "laptop-feed")
	var feedLock sync.Mutex
	tell := func(line *userPar11Line) {
		data, err := json.Marshal(line)
		if err != nil {
			t.Errorf("tell the case: %v", err)
			return
		}
		feedLock.Lock()
		defer feedLock.Unlock()
		// nobody reads any more once the case is over
		feed.Write(append(data, '\n'))
	}

	model := newUserParModel(t, sidecar.RealClock{})
	stall := computetest.NewScriptedStall(1)
	defer stall.Release()
	userPar11FirstTask.script(t, model, stall)
	userPar11SecondTask.script(t, model, nil)
	sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	sdk.SetExtenderNetworkClientEnabled(false)
	dial := connect.DefaultClientStrategySettings()
	dial.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(ctx, input.ApiUrl, input.PlatformUrl, dial)
	defer space.Close()
	settings := sdk.DefaultSidecarSettings()
	settings.HostClass = sdk.SidecarHostClassDesktop
	settings.StateDir = input.StateDir
	settings.Components.Add(sdk.SidecarComponentEvs)
	if input.StoreAtHome {
		// the store of another device is reached over the network's sockets
		settings.Components.Add(sdk.SidecarComponentSockets)
	}
	keys, err := openUserPar11Keys(input.KeyPath)
	if err != nil {
		t.Fatal(err)
	}
	app, err := sdk.NewSidecarLocal(space, keys, nil, settings)
	if err != nil {
		t.Fatalf("open the laptop's app: %v", err)
	}
	hearCaseApp(t, app)
	defer app.Close()
	startCtx, stop := context.WithTimeout(ctx, 60*time.Second)
	defer stop()
	defer func() {
		if startCtx.Err() == nil || !t.Failed() {
			return
		}
		// the case shows this process's output beside its own failure
		if core := app.Core(); core != nil && core.ConfigFollower() != nil {
			t.Logf("the laptop's signed policy is at %+v", core.ConfigFollower().Status())
		}
		pprof.Lookup("goroutine").WriteTo(os.Stderr, 1)
	}()
	state := sidecar.SidecarStateOnline
	if input.StoreAtHome && input.Away {
		state = sidecar.SidecarStateOffline
		// an app is offline from its first moment, so the state alone does not say that it is up
		s12SdkResult(startCtx, t, "unlock the restarted laptop", func(callback sdk.SidecarResultCallback) { app.Unlock("", callback) })
		if err := s5Wait(startCtx, func() error {
			if core := app.Core(); core == nil || core.ConfigFollower() == nil {
				return errors.New("the restarted laptop follows no signed policy yet")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	userBot4AwaitReopenedAs(startCtx, t, app, input.LaptopId, state)
	core := app.Core()
	if input.StoreAtHome && !input.Away {
		// the person starts work once the app shows the store reached
		if err := s5Wait(startCtx, func() error {
			if status := core.StorageStatus(); !status.HolderReachable {
				return fmt.Errorf("the app shows its store as %+v", status)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := core.SetInferLocalEngine(model); err != nil {
		t.Fatal(err)
	}
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(input.WorkDirectory))
	defer harness.Subscribe(func(event *sidecar.HarnessEvent) { tell(&userPar11Line{Event: event, At: time.Now()}) })()

	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: userPar11Instance, Home: input.Home, StateDirectory: filepath.Join(input.Home, "state"), Version: sidecar.Version,
		SocketPath: filepath.Join(input.Directory, "ur", userPar11Instance+".sock"), Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	defer func() {
		daemon.Close()
		<-done
	}()
	if err := daemon.AddSidecar(core.Identity().NetworkId, core); err != nil {
		t.Fatal(err)
	}
	for _, method := range daemon.HarnessMethods() {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	go func() {
		select {
		case <-stall.Reached():
			tell(&userPar11Line{Stalled: true})
		case <-ctx.Done():
		}
	}()
	tell(&userPar11Line{Ready: true})
	// a line lets the stalled answer go on, and the end of the input the laptop
	for {
		if _, err := control.ReadBytes('\n'); err != nil {
			return
		}
		stall.Release()
	}
}

// One run of the laptop's process, as the case holds it.
type userPar11Laptop struct {
	command *exec.Cmd
	control io.WriteCloser
	output  *bytes.Buffer
	desk    *sdk.Sidecar
	view    *sdk.SidecarHarness

	stateLock sync.Mutex
	changed   chan struct{}
	ready     bool
	stalled   bool
	ended     bool
	events    []*sidecar.HarnessEvent
	// when the laptop had each event
	times []time.Time
}

// Starts the laptop and its desktop app over its daemon's socket.
func startUserPar11Laptop(ctx context.Context, t testing.TB, input *userPar11Input) *userPar11Laptop {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	self := &userPar11Laptop{output: &bytes.Buffer{}, changed: make(chan struct{})}
	self.command = exec.CommandContext(ctx, executable, "-test.run=^TestE2eUserPar11$", "-test.timeout=10m")
	self.command.Env = append(os.Environ(), userPar11LaptopEnv+"="+strconv.Itoa(os.Getpid()))
	self.command.ExtraFiles = []*os.File{writer}
	self.command.Stdout, self.command.Stderr = self.output, self.output
	if self.control, err = self.command.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := self.command.Start(); err != nil {
		t.Fatalf("start the laptop: %v", err)
	}
	writer.Close()
	go self.read(reader)
	if _, err := self.control.Write(append(userProgramJson(t, input), '\n')); err != nil {
		t.Fatal(err)
	}
	self.await(ctx, t, "the laptop to be up", func() bool { return self.ready })
	desktop := sdk.DefaultSidecarSettings()
	desktop.Instance = userPar11Instance
	if self.desk, err = sdk.NewSidecarRemote(nil, desktop); err != nil {
		t.Fatal(err)
	}
	if self.view, err = self.desk.NewHarness(`{}`); err != nil {
		t.Fatal(err)
	}
	return self
}

// Takes the laptop's lines until its process ends, a last one cut short by a
// kill left out.
func (self *userPar11Laptop) read(reader *os.File) {
	defer reader.Close()
	lines := bufio.NewReader(reader)
	for {
		data, err := lines.ReadBytes('\n')
		line := &userPar11Line{}
		whole := err == nil && json.Unmarshal(data, line) == nil
		self.stateLock.Lock()
		if whole {
			self.ready, self.stalled = self.ready || line.Ready, self.stalled || line.Stalled
			if line.Event != nil {
				self.events = append(self.events, line.Event)
				self.times = append(self.times, line.At)
			}
		}
		self.ended = err != nil
		close(self.changed)
		self.changed = make(chan struct{})
		self.stateLock.Unlock()
		if err != nil {
			return
		}
	}
}

// Waits until met holds over what the laptop has told, met called under the lock.
func (self *userPar11Laptop) await(ctx context.Context, t testing.TB, what string, met func() bool) {
	t.Helper()
	for {
		self.stateLock.Lock()
		held, ended, changed := met(), self.ended, self.changed
		self.stateLock.Unlock()
		if held {
			return
		}
		if ended {
			self.command.Wait()
			t.Fatalf("the laptop ended before %s:\n%s", what, self.output)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("%s: %v", what, ctx.Err())
		}
	}
}

// The events of one agent so far.
func (self *userPar11Laptop) of(agentId string) []*sidecar.HarnessEvent {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	events := []*sidecar.HarnessEvent{}
	for _, event := range self.events {
		if event.Agent == agentId {
			events = append(events, event)
		}
	}
	return events
}

// Opens an agent from the desktop app, and answers it and its run.
func (self *userPar11Laptop) newAgent(t testing.TB, name string, tools []string) (string, sidecar.Id) {
	t.Helper()
	agentId, err := self.view.NewAgent(string(userProgramJson(t, map[string]any{"name": name, "model": computetest.ScriptedModelDefaultName, "tools": tools})))
	if err != nil {
		t.Fatalf("open %s on the laptop: %v", name, err)
	}
	agents := userBot4Decode[[]struct {
		Agent string     `json:"agent"`
		Run   sidecar.Id `json:"run"`
	}](t, self.view.Agents)
	for _, agent := range *agents {
		if agent.Agent == agentId {
			return agentId, agent.Run
		}
	}
	t.Fatalf("the laptop does not list %s", name)
	return "", sidecar.Id{}
}

// Waits for the agent's run to go idle and answers its events.
func (self *userPar11Laptop) finished(ctx context.Context, t testing.TB, agentId string) []*sidecar.HarnessEvent {
	t.Helper()
	self.await(ctx, t, "the end of "+agentId+"'s task", func() bool {
		return slices.ContainsFunc(self.events, func(event *sidecar.HarnessEvent) bool {
			return event.Agent == agentId && event.Type == sidecar.HarnessEventAgentEnd
		})
	})
	return self.of(agentId)
}

// The agent's longest pause between two of its events, each of a second or more
// shown, and how long such pauses held its model requests in all. A running
// prompt samples its hosts on a timer, which is no sign that it goes on.
func (self *userPar11Laptop) pace(t testing.TB, agentId string) (longest, held time.Duration) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	pauses := []string{}
	var first, last time.Time
	before := ""
	for i, event := range self.events {
		if event.Agent != agentId || event.Type == sidecar.HarnessEventHosts {
			continue
		}
		at, what := self.times[i], string(event.Type)
		if wait := event.Wait(); wait != nil {
			what = fmt.Sprintf("%s %s %s", what, wait.Row, wait.Cause)
		}
		if first.IsZero() {
			first, last = at, at
		}
		pause := at.Sub(last)
		if time.Second <= pause {
			pauses = append(pauses, fmt.Sprintf("%v at %v from %s to %s", pause, last.Sub(first), before, what))
			if event.Type == sidecar.HarnessEventMessageStart {
				held += pause
			}
		}
		longest = max(longest, pause)
		last, before = at, what
	}
	t.Logf("%s took %v, its longest pause %v, its requests held %v: %q", agentId, last.Sub(first), longest, held, pauses)
	return longest, held
}

// No turn of the agent's task waited for a store that is away or slow. The one
// time a run gives such a store is ConfigReadWaitTimeout, for a fresh read of the
// person's settings, once and never once a turn; at its end it gives it
// RunSyncTimeout and MemoryKeepTimeout.
func (self *userPar11Laptop) checkPace(t testing.TB, agentId string) {
	t.Helper()
	longest, held := self.pace(t, agentId)
	if limit := sidecar.DefaultModelsKeySettings().ConfigReadWaitTimeout + time.Second; limit < held {
		t.Errorf("the task's model requests were held %v with its store away or slow, more than one read of the settings may take", held)
	}
	if userPar11StoreDelay/2 <= longest {
		t.Errorf("the task stood still for %v with its store away or slow", longest)
	}
}

// Lets the stalled answer go on.
func (self *userPar11Laptop) release(t testing.TB) {
	t.Helper()
	if _, err := self.control.Write([]byte("release\n")); err != nil {
		t.Fatal(err)
	}
}

// Kills the laptop where it stands: no signal it can handle, no flush.
func (self *userPar11Laptop) kill(t testing.TB) {
	t.Helper()
	self.desk.Close()
	if err := self.command.Process.Kill(); err != nil {
		t.Fatalf("kill the laptop: %v", err)
	}
	var exit *exec.ExitError
	if err := self.command.Wait(); !errors.As(err, &exit) || exit.Exited() {
		t.Fatalf("the laptop ended on its own and was not killed: %v\n%s", err, self.output)
	}
}

// Shows what the laptop's process wrote, which ends it if it still runs.
func (self *userPar11Laptop) explain(t testing.TB) {
	t.Helper()
	// both fail for one that has ended already
	self.command.Process.Kill()
	self.command.Wait()
	t.Logf("the laptop wrote:\n%s", self.output)
}

// Closes the laptop as its person quits it.
func (self *userPar11Laptop) close(t testing.TB) {
	t.Helper()
	self.desk.Close()
	self.control.Close()
	if err := self.command.Wait(); err != nil {
		t.Errorf("close the laptop: %v\n%s", err, self.output)
	}
}

// What cuts the laptop's process alone off from the store, or slows each answer
// the store gives it. set answers how much it refused and slowed since the last.
type userPar11Cut interface {
	set(cut bool, delay time.Duration) (refused, slowed int)
}

// One person's devices and store as PAR-11 needs them: a laptop
// enrolled and ready to run in a process of its own, and a phone that reads.
type userPar11Rig struct {
	world    *World
	vaultId  sidecar.Id
	laptopId sidecar.Id
	input    *userPar11Input
	phone    *userSdkPhone
	record   *sidecar.SidecarRecord
	link     userPar11Cut
	// how long what waits on the laptop may take to land once it reaches the store
	// again
	landing time.Duration
	// looks for texts of the run wherever a service could read them
	checkPrivate func(t testing.TB, private []string)
}

// Takes both devices, admitted and holding the vault's key, and closes the
// laptop's app for its process to open.
func newUserPar11Rig(ctx context.Context, t testing.TB, world *World, laptop, phone *userSdkPhone, vaultId sidecar.Id) *userPar11Rig {
	t.Helper()
	rig := &userPar11Rig{world: world, vaultId: vaultId, laptopId: laptop.app.Core().Identity().SidecarId, phone: phone,
		record: userBot4Record(t, phone.app.Core()), landing: 30 * time.Second}
	if err := rig.record.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	rig.input = handOverUserPar11Laptop(ctx, t, laptop, rig.laptopId)
	return rig
}

// Stands between one device and the store's front: every other
// device's requests pass untouched. A cut device has no route to the store and
// hears nothing, which alone has the person's own session go on without its
// claim: any answer, a front's 503 too, stops the turn (DESIGN-COMPUTE 7.10,
// owner decision 1142).
type userPar11Link struct {
	store    http.Handler
	deviceId sidecar.Id

	stateLock sync.Mutex
	cut       bool
	// where the cut is of one repo alone, that repo's place in a request's path
	cutRepo  string
	delay    time.Duration
	restored chan struct{}
	refused  int
	slowed   int
	// what the device was last answered, for a case that fails
	answers []string
}

// Puts the link in front of the running EVS block. What reaches the block and
// leaves it still goes into privacy.
func newUserPar11Link(t testing.TB, world *World, deviceId sidecar.Id, privacy *sidecartest.PrivacyCapture) *userPar11Link {
	t.Helper()
	block := world.Block(WorldBlockEvs)
	link := &userPar11Link{store: privacy.WrapHandler("evs", &worldLb{block: block}), deviceId: deviceId, restored: make(chan struct{})}
	api := world.T3().Api()
	_, err := api.AddFault(sidecart3.T3ApiFault{Service: block.service, Match: link.cutsOff, Unreachable: true})
	if err := errors.Join(err, api.ServeService(block.service, nil), api.ServeService(block.service, link)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			link.stateLock.Lock()
			defer link.stateLock.Unlock()
			t.Logf("the store last answered the device:\n%s", strings.Join(link.answers, "\n"))
		}
	})
	return link
}

// Notes an answer's status and, of a refusal, its first bytes.
type userPar11Answer struct {
	http.ResponseWriter
	status  int
	refusal []byte
}

// Keeps the status.
func (self *userPar11Answer) WriteHeader(status int) {
	self.status = status
	self.ResponseWriter.WriteHeader(status)
}

// Keeps the start of a refusal's text.
func (self *userPar11Answer) Write(data []byte) (int, error) {
	if self.status == 0 {
		self.status = http.StatusOK
	}
	if room := 80 - len(self.refusal); http.StatusBadRequest <= self.status && 0 < room {
		self.refusal = append(self.refusal, data[:min(room, len(data))]...)
	}
	return self.ResponseWriter.Write(data)
}

// A streamed answer goes on as it comes.
func (self *userPar11Answer) Flush() {
	http.NewResponseController(self.ResponseWriter).Flush()
}

// Keeps the last forty answers, for a failure's words.
func (self *userPar11Link) note(r *http.Request, answer *userPar11Answer) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.answers = append(self.answers, fmt.Sprintf("%s %s %s %d %q", time.Now().UTC().Format("15:04:05.000"), r.Method, r.URL.Path, answer.status, answer.refusal))
	if extra := len(self.answers) - 40; 0 < extra {
		self.answers = slices.Delete(self.answers, 0, extra)
	}
}

// Whose request it is, by the sidecar its service token was minted for.
func userPar11Device(request *http.Request) string {
	parts := strings.Split(strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	claims := &struct {
		SidecarId string `json:"ur_sidecar_id"`
	}{}
	if json.Unmarshal(payload, claims) != nil {
		return ""
	}
	return claims.SidecarId
}

// Whether the cut device sends request, which then reaches nothing. It counts each one.
func (self *userPar11Link) cutsOff(request *http.Request) bool {
	if userPar11Device(request) != self.deviceId.String() {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.cut || self.cutRepo != "" {
		return false
	}
	self.refused += 1
	return true
}

// See http.Handler.
func (self *userPar11Link) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if userPar11Device(r) != self.deviceId.String() {
		self.store.ServeHTTP(w, r)
		return
	}
	answer := &userPar11Answer{ResponseWriter: w}
	defer self.note(r, answer)
	w = answer
	self.stateLock.Lock()
	cut, delay, restored := self.cut && self.cutRepo != "" && strings.Contains(r.URL.Path, self.cutRepo), self.delay, self.restored
	if cut {
		self.refused += 1
	} else if 0 < delay {
		self.slowed += 1
	}
	self.stateLock.Unlock()
	switch {
	case cut:
		// what a front with nothing behind it answers
		http.Error(w, "no upstream", http.StatusServiceUnavailable)
	case 0 < delay:
		self.store.ServeHTTP(&userPar11SlowAnswer{ResponseWriter: w, wait: func() {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-restored:
			case <-r.Context().Done():
			}
		}}, r)
	default:
		self.store.ServeHTTP(w, r)
	}
}

// Sets how the device finds the store from now on, and answers how many of its
// requests were refused and slowed since the last change.
func (self *userPar11Link) set(cut bool, delay time.Duration) (refused, slowed int) {
	return self.change(cut, "", delay)
}

// Has the store refuse the device one repo from now on, and answer for its others.
func (self *userPar11Link) refuse(repoId sidecar.Id) {
	self.change(true, "/repos/"+hex.EncodeToString(repoId[:])+"/", 0)
}

// Sets what the link does from now on, and answers what it did until then.
func (self *userPar11Link) change(cut bool, cutRepo string, delay time.Duration) (refused, slowed int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	refused, slowed = self.refused, self.slowed
	self.refused, self.slowed, self.cut, self.cutRepo, self.delay = 0, 0, cut, cutRepo, delay
	close(self.restored)
	self.restored = make(chan struct{})
	return refused, slowed
}

// Holds an answer's first byte back.
type userPar11SlowAnswer struct {
	http.ResponseWriter
	wait func()
	once sync.Once
}

// Waits the link's delay before the answer begins.
func (self *userPar11SlowAnswer) WriteHeader(status int) {
	self.once.Do(self.wait)
	self.ResponseWriter.WriteHeader(status)
}

// Waits the link's delay before the answer begins.
func (self *userPar11SlowAnswer) Write(data []byte) (int, error) {
	self.once.Do(self.wait)
	return self.ResponseWriter.Write(data)
}

// The proxy flushes through the wrapper.
func (self *userPar11SlowAnswer) Flush() {
	self.once.Do(self.wait)
	http.NewResponseController(self.ResponseWriter).Flush()
}

// What a run did as its own device told it: every call once and in order, each
// request made with no wait on the store.
func checkUserPar11Turns(t testing.TB, task *userPar11Task, events []*sidecar.HarnessEvent) {
	t.Helper()
	ended := []string{}
	for _, event := range events {
		if event.Type == sidecar.HarnessEventToolExecutionEnd {
			var callId string
			event.Decode("toolCallId", &callId)
			ended = append(ended, callId)
			if failed := false; event.Decode("isError", &failed) && failed {
				t.Errorf("%s failed: %s", callId, event.Field("result"))
			}
		}
		if wait := event.Wait(); wait != nil && wait.Cause == sidecar.HarnessWaitStore {
			t.Errorf("a turn waited on the store: %+v", wait)
		}
	}
	if !slices.Equal(ended, task.callIds()) {
		t.Fatalf("the run ended its calls as %v, want %v", ended, task.callIds())
	}
}

// What another device reads of a run.
type userPar11Reading struct {
	view *sidecar.SessionRunView
	// the results it shows, by call, in the record's order
	callIds []string
	// the entries at its end whose headers have landed and whose bodies have not
	waiting int
}

// Reads the run on the phone. Whatever has landed is whole: its nodes follow
// each other in the writer's stream, each on the one it names, each once. Only
// the last of them may still wait for their bodies.
func readUserPar11Run(ctx context.Context, t testing.TB, rig *userPar11Rig, runId sidecar.Id) *userPar11Reading {
	t.Helper()
	view, err := rig.record.SessionReader().Open(ctx, rig.vaultId, runId)
	if errors.Is(err, sidecar.ErrSessionRunUnknown) || err != nil && ctx.Err() != nil {
		// nothing of it has landed yet, or the wait that reads it is over and says so itself
		return &userPar11Reading{view: &sidecar.SessionRunView{LogId: rig.vaultId, RunId: runId}}
	}
	if err != nil {
		t.Fatalf("read the run on the phone: %v", err)
	}
	reading := &userPar11Reading{view: view}
	nodes := map[string]bool{string(make([]byte, len(sidecar.Id{}))): true, "": true}
	seqs := map[uint64]bool{}
	for i, node := range view.Nodes {
		if seqs[node.Seq] || 0 < i && node.Seq < view.Nodes[i-1].Seq {
			t.Fatalf("node %d of the run stands at %d, out of its order", i+1, node.Seq)
		}
		if node.State == sidecar.RecordEntryWithheld && node.Invalid == nil && node.Body == nil && node.WriterSidecarId == rig.laptopId {
			// a push may carry an entry's verified header and leave its body to a later one (§24.5)
			seqs[node.Seq] = true
			reading.waiting += 1
			continue
		}
		if node.Invalid != nil || node.Body == nil || node.WriterSidecarId != rig.laptopId || node.State != sidecar.RecordEntryLive {
			t.Fatalf("node %d of the run does not verify on the phone: %+v", i+1, node)
		}
		if 0 < reading.waiting {
			t.Fatalf("node %d of the run is whole on the phone and %d before it are not: a gap in the middle", i+1, reading.waiting)
		}
		if nodes[string(node.Body.GetNodeId())] {
			t.Fatalf("node %d of the run is there twice", i+1)
		}
		if len(node.Body.GetParentRunId()) == 0 && !nodes[string(node.Body.GetParentNodeId())] {
			t.Fatalf("node %d of the run follows one the phone cannot see: a gap in the middle", i+1)
		}
		nodes[string(node.Body.GetNodeId())], seqs[node.Seq] = true, true
		entry := &sidecar.HarnessPiEntry{}
		if json.Unmarshal(node.Body.GetItem(), entry) != nil {
			continue
		}
		if message := entry.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleToolResult {
			reading.callIds = append(reading.callIds, message.ToolCallId())
		}
	}
	return reading
}

// The phone's reading is the task's calls in their order as far as it goes.
func (self *userPar11Reading) checkPrefix(t testing.TB, task *userPar11Task) {
	t.Helper()
	callIds := task.callIds()
	if len(callIds) < len(self.callIds) || !slices.Equal(self.callIds, callIds[:len(self.callIds)]) {
		t.Fatalf("the phone shows the calls %v of the run %v", self.callIds, callIds)
	}
}

// Waits until the phone shows the whole run, then checks every entry it holds
// and that each call's context rebuilds to the hash recorded before it was sent.
func awaitUserPar11Run(ctx context.Context, t testing.TB, rig *userPar11Rig, runId sidecar.Id, task *userPar11Task) *userPar11Reading {
	t.Helper()
	callIds := task.callIds()
	var reading *userPar11Reading
	awaitPassiveVaultWithinT3(t, ctx, rig.landing, "the whole run on the phone", func(ctx context.Context) (bool, error) {
		reading = readUserPar11Run(ctx, t, rig, runId)
		reading.checkPrefix(t, task)
		return reading.waiting == 0 && len(reading.callIds) == len(callIds) && len(reading.view.Calls) == len(callIds)+1, nil
	})
	_, calls := userBot4Rebuild(ctx, t, rig.record, rig.vaultId, runId, rig.laptopId, computetest.ScriptedModelDefaultName, len(callIds)+1)
	if len(calls) != len(callIds)+1 {
		t.Fatalf("the run has %d model calls, want %d", len(calls), len(callIds)+1)
	}
	for turn, callId := range callIds {
		messages := calls[turn+1].Request.Messages
		// the Harness may add a note of its own after the result
		last := len(messages) - 1
		for 0 < last && messages[last].ToolCallId == "" {
			t.Logf("model call %d ends with a note: %.200q", turn+2, messages[last].Text())
			last -= 1
		}
		if messages[last].ToolCallId != callId {
			t.Errorf("model call %d answers %q, want the result of %s", turn+2, messages[last].ToolCallId, callId)
		}
	}
	return reading
}

// The laptop's keychain as its enrolled app left it, on the disk for its process.
func handOverUserPar11Laptop(ctx context.Context, t testing.TB, laptop *userSdkPhone, laptopId sidecar.Id) *userPar11Input {
	t.Helper()
	if err := laptop.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("close the enrolled laptop before its own process opens it: %v", err)
	}
	laptop.app = nil
	directory, err := os.MkdirTemp("", "ur-par11-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	input := &userPar11Input{
		ApiUrl: laptop.space.GetConfiguredApiUrl(), PlatformUrl: laptop.space.GetConfiguredPlatformUrl(), StateDir: laptop.settings.StateDir,
		KeyPath: filepath.Join(directory, "keychain.json"), Directory: directory, Home: filepath.Join(directory, "home"),
		WorkDirectory: filepath.Join(directory, "work"), LaptopId: laptopId,
	}
	for _, path := range []string{filepath.Join(directory, "ur"), filepath.Join(input.Home, "state"), input.WorkDirectory} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	laptop.keyStore.mu.Lock()
	values := maps.Clone(laptop.keyStore.values)
	laptop.keyStore.mu.Unlock()
	if err := writeUserPar11Keys(input.KeyPath, values); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", directory)
	return input
}
