//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Dana's own hosts, for DUE-16 to DUE-24. Every device is enrolled in the
// hosted world and runs its real Harness, daemon, record and SSH attach
// endpoint. Four things are stand-ins: each machine's counters (dueHost), the
// model's words (ScriptedModel), the time the Harness reads, and the bridge
// that carries a verified flow between two devices, here a loopback socket.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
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
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How often the shared Harness clock catches up with real time.
const dueClockTick = 20 * time.Millisecond

// How long a device holds a run it opened, longer than any test's day.
const dueClaimTerm = 48 * time.Hour

// The devices one test opens, in order. The first bootstraps the network.
type dueHostWorldSettings struct {
	Name    string
	Hosts   []*dueHostSettings
	Timeout time.Duration
	// Each host's scripted model's window in tokens, zero for its default.
	ContextWindow int64
	// The models each host serves beside its default one.
	Models []*sidecar.InferManifestModel
	// Whether the network keeps its agents repo, which an agent launched on
	// another host is checked against.
	Agents bool
	// Whether each host's record runs as its daemon runs it, so that what a run journals leaves for evs while the run
	// works. Without it nothing leaves until the case flushes the host's record.
	RunRecords bool
	// Adjusts one host's Sidecar before it starts.
	Configure func(host string, settings *sidecar.SidecarSettings)
	// The shared close the case ends with (newDueCaseClose, finish), nil for
	// one that looks through its world itself.
	Closing *caseClose
}

// The laptop alone, with the spec's five minutes for one leg.
func defaultDueHostWorldSettings(name string) *dueHostWorldSettings {
	return &dueHostWorldSettings{Name: name, Hosts: []*dueHostSettings{defaultDueHostSettings("laptop")}, Timeout: 5 * time.Minute}
}

// One of Dana's hosts.
type dueHostDevice struct {
	name    string
	device  *sidecart3.T3Device
	host    *dueHost
	model   *computetest.ScriptedModel
	harness *sidecar.Harness
	record  *sidecar.SidecarRecord
	// The parent of its agents' workspaces.
	workspaces string
	links      *dueHostLinks
}

// The hosted world, Dana's network in it, and her hosts.
type dueHostWorld struct {
	settings *dueHostWorldSettings
	world    *World
	space    *sdk.NetworkSpace
	network  *WorldNetwork
	vaultId  sidecar.Id
	// Zero unless the settings ask for it.
	agentsRepoId sidecar.Id
	clock        *sidecartest.FakeClock
	started      time.Time
	hosts        map[string]*dueHostDevice
	privacy      *sidecartest.PrivacyCapture
	links        *dueHostLinks
}

// Opens the world, runs the test and closes everything it opened.
func runDueHostWorld(t *testing.T, settings *dueHostWorldSettings, run func(testing.TB, context.Context, *dueHostWorld)) {
	t.Helper()
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		models := map[string]*computetest.ScriptedModel{}
		for _, host := range settings.Hosts {
			served := []*sidecar.InferManifestModel{computetest.ScriptedManifestModel(computetest.ScriptedModelDefault)}
			for _, model := range settings.Models {
				copied := *model
				served = append(served, &copied)
			}
			if settings.ContextWindow > 0 {
				for _, model := range served {
					model.ContextWindow = settings.ContextWindow
				}
			}
			model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: served})
			if err != nil {
				t.Fatal(err)
			}
			models[host.Name] = model
		}
		sidecar.UseInferReleaseManifestForTest(t, models[settings.Hosts[0].Name].Manifest())
		configure := []func(*WorldSettings){}
		if settings.Closing != nil {
			configure = append(configure, settings.Closing.join)
		}
		world, space := newUserSdkWorld(t, configure...)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.Timeout)
		defer cancel()
		self := &dueHostWorld{
			settings: settings, world: world, space: space, hosts: map[string]*dueHostDevice{},
			privacy: world.T3().Net().Capture(), links: newDueHostLinks(),
		}
		self.started = time.Now().UTC().Truncate(time.Second)
		self.clock = sidecartest.NewFakeClock(self.started)
		stop := self.runClock()
		defer stop()
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("how the last links between Dana's devices ended:\n%s", self.links.trail())
			}
		})

		hosts := map[string]*dueHost{}
		names := map[string]string{}
		for i, host := range settings.Hosts {
			hosts[host.Name] = newDueHost(host)
			names[fmt.Sprintf("%s-%d", settings.Name, i)] = host.Name
		}
		network, err := world.AddNetwork(ctx, settings.Name, len(settings.Hosts), func(name string, sidecarSettings *sidecar.SidecarSettings) {
			sidecarSettings.Attest.FetchBaseUrls = nil
			if sidecarSettings.Harness == nil {
				sidecarSettings.Harness = sidecar.DefaultHarnessSettings()
			}
			sidecarSettings.Harness.SetClockForTest(self.clock)
			// A device that is awake renews its claim on a run every half
			// minute. A jump of its clock leaves no time for that.
			sidecarSettings.Harness.SessionClaimDuration, sidecarSettings.Harness.SessionClaimMaxDuration = dueClaimTerm, dueClaimTerm
			sidecarSettings.Harness.SessionClaimRenewAfter = dueClaimTerm / 2
			hosts[names[name]].install(sidecarSettings)
			if settings.Configure != nil {
				settings.Configure(names[name], sidecarSettings)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		self.network = network
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable Dana's hosted vault: %v", err)
		}
		if self.vaultId, err = createWorldMemberVault(ctx, network); err != nil {
			t.Fatal(err)
		}
		repoIds := []sidecar.Id{self.vaultId}
		if settings.Agents {
			registration, err := userBotAgentsClient(t, network.Owner()).RegisterMe(ctx, nil)
			if err != nil || registration == nil {
				t.Fatalf("prepare Dana's agents repo: %v", err)
			}
			self.agentsRepoId = registration.AgentsRepoId
			repoIds = append(repoIds, self.agentsRepoId)
		}
		awaitWorldRepoKeys(t, ctx, world, network, repoIds...)
		for i, host := range settings.Hosts {
			self.hosts[host.Name] = self.openHost(ctx, t, host.Name, fmt.Sprintf("%s-%d", settings.Name, i), network.Clients[i], hosts[host.Name], models[host.Name])
		}
		run(t, ctx, self)
	})
}

// The close of INTEGRATION.md 10.3 for a case whose agents work on Dana's own
// models, made before anything else of the case. It leaves out what checkRecord
// reads.
func newDueCaseClose(t *testing.T, caseId string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, caseId, nil)
	closing.leaveOut("the case holds each call its models took to one call of its run, and each turn it scripted was asked for once (checkRecord)", sidecartest.CaseCheckOnce)
	closing.leaveOut("the hosts' own models cost nothing: each signed call is held to a charge of zero (checkRecord)", sidecartest.CaseCheckMoney)
	closing.leaveOut("another of Dana's devices rebuilds each run from its signed record, call by call (checkRecord)", sidecartest.CaseCheckRecord)
	return closing
}

// Words of Dana's that only her own devices may hold, and one of them must show.
func (self *dueHostWorld) private(name string) string { return self.privacy.CanaryText(name) }

// The case's last step, while Dana's devices are still open.
func (self *dueHostWorld) finish(ctx context.Context, t testing.TB) {
	t.Helper()
	self.settings.Closing.finish(ctx, t)
}

// Hand the close all this surface showed of Dana's agents, which must say each
// of words.
func (self *dueHostView) says(t testing.TB, closing *caseClose, words ...string) {
	t.Helper()
	const shown = "agents"
	self.stateLock.Lock()
	events := slices.Clone(self.events)
	self.stateLock.Unlock()
	text := &strings.Builder{}
	encoder := json.NewEncoder(text)
	encoder.SetEscapeHTML(false)
	for _, event := range events {
		// A message's parts come again in the whole one.
		if event.Type == sidecar.HarnessEventMessageUpdate {
			continue
		}
		if err := encoder.Encode(event); err != nil {
			t.Fatal(err)
		}
	}
	closing.Screens().Showed(self.name, shown, text.String())
	closing.Screens().Says(self.name, shown, words...)
}

// Keep the Harness's clock moving at the real pace between the test's jumps,
// so a wait on it behaves as on a person's machine.
func (self *dueHostWorld) runClock() func() {
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(dueClockTick)
		defer ticker.Stop()
		last := time.Now()
		for {
			select {
			case <-ticker.C:
				now := time.Now()
				self.clock.Advance(now.Sub(last))
				last = now
			case <-done:
				return
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

// Move the Harness's clock on to minute, counted from the world's start or
// from at. It never moves back.
func (self *dueHostWorld) minute(at time.Time, minute int) {
	self.clock.AdvanceTo(at.Add(time.Duration(minute) * time.Minute))
}

// The device's real Harness over its enrolled Sidecar, vault and model.
func (self *dueHostWorld) openHost(ctx context.Context, t testing.TB, name, logName string, device *sidecart3.T3Device,
	host *dueHost, model *computetest.ScriptedModel) *dueHostDevice {
	t.Helper()
	core := device.Sidecar()
	opened := &dueHostDevice{name: name, device: device, host: host, model: model, workspaces: t.TempDir(), links: self.links}
	opened.record = prepareUserBotFileRecord(ctx, t, core)
	if self.settings.RunRecords {
		if _, err := core.AddComponent(sidecar.NewRecordComponent(opened.record)); err != nil {
			t.Fatalf("run the %s's record: %v", name, err)
		}
	}
	if self.settings.Agents {
		userBotAgentsClient(t, device)
		if _, err := core.AgentStatus(); err != nil {
			t.Fatalf("open the %s's agent status: %v", name, err)
		}
	}
	if err := core.SetInferLocalEngine(model); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the last model calls on the %s:\n%s", name, dueModelTrail(model))
			t.Logf("the last log lines of the %s:\n%s", name, dueLogTrail(self.world.SidecarLogLines(logName)))
		}
	})
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(opened.workspaces))
	opened.workspaces = harness.WorkspaceParentForTest()
	opened.harness = harness
	return opened
}

// The device's id.
func (self *dueHostDevice) id() sidecar.Id { return self.device.Sidecar().Identity().SidecarId }

// The agent the person's surface opened on this host.
func (self *dueHostDevice) agent(t testing.TB, agentId string) sidecar.HarnessAgent {
	t.Helper()
	return userBotFileAgent(t, self.device.Sidecar(), agentId)
}

// Dana's desktop app and her terminal, both over the host's one daemon.
type dueHostDesk struct {
	app *sdk.Sidecar
	cli *userGatewayCli
	// The host's daemon, for a case that serves more from it.
	daemon *sidecar.Daemon
	// Whose computer it is, and its own unlock with them at it.
	memberId sidecar.Id
	unlock   *userDeskUnlock
	// The host's network, and the socket its daemon listens on.
	networkId sidecar.Id
	socket    string
}

// The person at a computer whose daemon asks for its unlock before the first link to another device (DESIGN-COMPUTE 7.10).
// They give it to any such link and to nothing else, for a case that asks afterwards which device they gave it for: a
// teammate's goes by its whole id, which userDeskUnlock's person does not wait for.
type dueHostPerson struct {
	stateLock sync.Mutex
	// the devices they gave it for, by name, in order
	devices []string
}

// Answers the prompt.
func (self *dueHostPerson) Unlock(ctx context.Context, prompt *sidecar.PersonUnlockPrompt) error {
	if prompt.Purpose != sidecar.PersonUnlockDeviceLink || prompt.Device == "" {
		return &sidecar.PersonUnlockRefusal{Reason: sidecar.PersonUnlockFailed}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.devices = append(self.devices, prompt.Device)
	return nil
}

// The devices the person gave their unlock for.
func (self *dueHostPerson) linked() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.devices)
}

// Start the daemon `ur daemon` runs for this device, then open both surfaces.
func (self *dueHostDevice) openDesk(ctx context.Context, t testing.TB, instance string) *dueHostDesk {
	t.Helper()
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		t.Skip("requires the built ur CLI in UR_START3_CLI")
	}
	directory, err := os.MkdirTemp("", "due-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	state := filepath.Join(directory, "state", "ur", instance)
	for _, path := range []string{state, filepath.Join(directory, "ur")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	socket := filepath.Join(directory, "ur", instance+".sock")
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: directory, StateDirectory: state, Version: sidecar.Version,
		SocketPath: socket, Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	core := self.device.Sidecar()
	memberId, ok := core.OwnMemberId()
	if !ok {
		t.Fatalf("the %s is nobody's yet", self.name)
	}
	unlock := &userDeskUnlock{}
	daemon.SetPersonUnlock(unlock)
	t.Cleanup(func() {
		if unasked := unlock.unasked(); len(unasked) != 0 {
			t.Errorf("the %s asked its person to unlock it for what they had not done: %q", self.name, unasked)
		}
	})
	if err := daemon.AddSidecar(core.Identity().NetworkId, core); err != nil {
		t.Fatal(err)
	}
	for _, method := range daemon.HarnessMethods() {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the %s daemon: %v", self.name, err)
		}
	})
	t.Setenv("XDG_RUNTIME_DIR", directory)
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = instance
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return &dueHostDesk{app: app, daemon: daemon, memberId: memberId, unlock: unlock, networkId: core.Identity().NetworkId, socket: socket, cli: &userGatewayCli{executable: executable, home: directory, instance: instance, env: []string{
		"HOME=" + directory, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + filepath.Join(directory, "state"),
		"XDG_CONFIG_HOME=" + directory, "UR_INSTANCE=" + instance, "TERM=dumb",
	}}}
}

// Attach a terminal of the computer to the run host shows, as ur harness
// attach does over the daemon, and leave it open until the test ends: an app on
// a computer joins a device's sessions, and a terminal attaches to them. Dana
// unlocks the computer for it. The answer is the agent it attached to.
func (self *dueHostDesk) attach(ctx context.Context, t testing.TB, host *dueHostDevice, agent sidecar.HarnessAgent) string {
	t.Helper()
	client, err := sidecar.DialDaemon(ctx, self.socket, &sidecar.DaemonHello{
		UrLocal: 1, Version: sidecar.Version, Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()), Cwd: filepath.Dir(self.socket),
	})
	if err != nil {
		t.Fatalf("open a terminal for the %s: %v", host.name, err)
	}
	t.Cleanup(func() { client.Close() })
	body, err := json.Marshal(map[string]string{"session": agent.Run().Id().String()})
	if err != nil {
		t.Fatal(err)
	}
	defer self.unlock.opens(host.id())()
	reply := &sidecar.HarnessRemoteReply{}
	if err := client.Call(ctx, sidecar.HarnessDaemonMethodRemote, &sidecar.HarnessRemoteParams{
		Network: self.networkId.String(), Harness: "device:" + host.id().String(), Operation: "attach", Body: body,
	}, true, reply); err != nil {
		t.Fatalf("attach a terminal to the %s: %v", host.name, err)
	}
	return reply.Agent
}

// Run ur in a terminal and answer yes to prompt, or to nothing where prompt
// is empty. The answer is what the terminal showed.
func (self *dueHostDesk) terminal(ctx context.Context, t testing.TB, prompt string, args ...string) string {
	t.Helper()
	command := self.cli.command(ctx, self.cli.executable, args...)
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatalf("open a terminal for ur %v: %v", args, err)
	}
	defer terminal.Close()
	var shown bytes.Buffer
	answered := prompt == ""
	buffer := make([]byte, 4096)
	for {
		n, readErr := terminal.Read(buffer)
		shown.Write(buffer[:n])
		if !answered && strings.Contains(shown.String(), prompt) {
			if _, err := terminal.WriteString("y\n"); err != nil {
				command.Process.Kill()
				command.Wait()
				t.Fatalf("answer ur %v: %v", args, err)
			}
			answered = true
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.EIO) {
				command.Process.Kill()
				command.Wait()
				t.Fatalf("read ur %v: %v", args, readErr)
			}
			break
		}
	}
	if err := command.Wait(); err != nil || !answered {
		t.Fatalf("ur %v ended without its confirmation or failed: %v\n%s", args, err, shown.String())
	}
	return strings.ReplaceAll(shown.String(), "\r\n", "\n")
}

// Turn off the independent review of launched agents' answers, as their person
// does. It is on unless she says otherwise, IREV's cases cover it (§49.10), and
// its calls would take the answers scripted for the agents.
func (self *dueHostDesk) skipReview(ctx context.Context, t testing.TB) {
	t.Helper()
	self.terminal(ctx, t, "Turn off independent review for unattended runs?", "harness", "reviewer", "none", "--default")
}

// One surface's Harness view and every event it was delivered, in order.
type dueHostView struct {
	name string
	view *sdk.SidecarHarness
	// The device's own signed replica of the vault, where it holds one.
	record *sidecar.SidecarRecord
	// The computer the app is attached to, nil for an app that is its own device.
	desk *dueHostDesk

	stateLock sync.Mutex
	events    []*sidecar.HarnessEvent
	invalid   error
	changed   chan struct{}
}

// newDueHostView for the app of a computer.
func newDueDeskView(t testing.TB, name string, desk *dueHostDesk) *dueHostView {
	t.Helper()
	view := newDueHostView(t, name, desk.app)
	view.desk = desk
	return view
}

// Open the app's Harness and listen before anything runs.
func newDueHostView(t testing.TB, name string, app *sdk.Sidecar) *dueHostView {
	t.Helper()
	view, err := app.NewHarness("{}")
	if err != nil {
		t.Fatalf("open the Harness on the %s: %v", name, err)
	}
	self := &dueHostView{name: name, view: view, changed: make(chan struct{})}
	subscription := view.AddListener(userBotFileListener(self.take))
	t.Cleanup(subscription.Close)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the last events on the %s:\n%s", name, self.trail())
		}
	})
	return self
}

// The last events this surface showed, one line each, for a failure to say
// where its agents stopped. Text deltas and meter reports are left out.
func (self *dueHostView) trail() string {
	const count, width = 40, 400
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var lines []string
	for i := len(self.events) - 1; 0 <= i && len(lines) < count; i-- {
		event := self.events[i]
		if event.Type == sidecar.HarnessEventMessageUpdate || event.Type == sidecar.HarnessEventHosts {
			continue
		}
		data, err := json.Marshal(event)
		if err != nil {
			data = []byte(string(event.Type) + ": " + err.Error())
		}
		lines = append(lines, string(data[:min(len(data), width)]))
	}
	slices.Reverse(lines)
	return strings.Join(lines, "\n")
}

// The last lines a host logged of its own work, which say why it refused
// another device. The transport's own lines are left out.
func dueLogTrail(lines []string) string {
	const count, width = 60, 400
	var kept []string
	for _, line := range lines {
		text := strings.TrimSpace(line)
		if text == "" || strings.HasPrefix(text, "[r]") || strings.HasPrefix(text, "[cr]") || strings.HasPrefix(text, "[sm]") || strings.HasPrefix(text, "[s]") {
			continue
		}
		kept = append(kept, text[:min(len(text), width)])
	}
	return strings.Join(kept[max(0, len(kept)-count):], "\n")
}

// The last calls a host's model took, one line each: the turn it answered with,
// or why it had none, and the end of the last message it was shown.
func dueModelTrail(model *computetest.ScriptedModel) string {
	const count, width = 12, 400
	calls := model.Calls()
	var lines []string
	for i := max(0, len(calls)-count); i < len(calls); i++ {
		role, text := "", ""
		if messages := calls[i].Request.Messages; len(messages) > 0 && messages[len(messages)-1] != nil {
			last := messages[len(messages)-1]
			role, text = string(last.Role), last.Text()
		}
		lines = append(lines, fmt.Sprintf("call %d took turn %d (%v), last message from %s: %q", i, calls[i].Turn, calls[i].Err, role, text[max(0, len(text)-width):]))
	}
	return strings.Join(append(lines, fmt.Sprintf("%d calls, %d turns left", len(calls), model.Remaining())), "\n")
}

// Keep one delivered event and wake whoever waits.
func (self *dueHostView) take(line string) {
	event := &sidecar.HarnessEvent{}
	err := json.Unmarshal([]byte(line), event)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if err != nil {
		self.invalid = errors.Join(self.invalid, err)
	} else {
		self.events = append(self.events, event)
	}
	close(self.changed)
	self.changed = make(chan struct{})
}

// Every event so far of one type.
func (self *dueHostView) eventsOf(kind sidecar.HarnessEventType) []*sidecar.HarnessEvent {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.eventsOfWithLock(kind)
}

// See eventsOf.
func (self *dueHostView) eventsOfWithLock(kind sidecar.HarnessEventType) []*sidecar.HarnessEvent {
	var events []*sidecar.HarnessEvent
	for _, event := range self.events {
		if event.Type == kind {
			events = append(events, event)
		}
	}
	return events
}

// Wait until this surface showed count events of kind, and return them all.
func (self *dueHostView) await(ctx context.Context, t testing.TB, kind sidecar.HarnessEventType, count int) []*sidecar.HarnessEvent {
	t.Helper()
	return self.awaitWhere(ctx, t, fmt.Sprintf("%d %s events", count, kind), func(event *sidecar.HarnessEvent) bool { return event.Type == kind }, count)
}

// Wait until count of this surface's events match, and return the matches.
func (self *dueHostView) awaitWhere(ctx context.Context, t testing.TB, what string, match func(*sidecar.HarnessEvent) bool, count int) []*sidecar.HarnessEvent {
	t.Helper()
	for {
		self.stateLock.Lock()
		var events []*sidecar.HarnessEvent
		types := map[sidecar.HarnessEventType]int{}
		for _, event := range self.events {
			types[event.Type]++
			if match(event) {
				events = append(events, event)
			}
		}
		invalid, changed := self.invalid, self.changed
		self.stateLock.Unlock()
		if invalid != nil {
			t.Fatalf("the %s received an unreadable event: %v", self.name, invalid)
		}
		if len(events) >= count {
			return events
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the %s never showed %s, it has %d and received %v: %v", self.name, what, len(events), types, ctx.Err())
		}
	}
}

// The run card this surface shows.
func (self *dueHostView) card(t testing.TB, agentId string) *sidecar.HarnessRunCard {
	t.Helper()
	text, err := self.view.RunCard(agentId)
	if err != nil {
		t.Fatalf("open the run card on the %s: %v", self.name, err)
	}
	card := &sidecar.HarnessRunCard{}
	if err := json.Unmarshal([]byte(text), card); err != nil {
		t.Fatal(err)
	}
	return card
}

// Register the device's attach key as its person does, from the shown preview.
func (self *dueHostView) registerKey(t testing.TB) {
	t.Helper()
	text, err := self.view.PreviewRemoteKey()
	if err != nil {
		t.Fatalf("preview the %s's attach key: %v", self.name, err)
	}
	var key sidecar.HarnessRemoteKeyPreview
	if err := json.Unmarshal([]byte(text), &key); err != nil {
		t.Fatal(err)
	}
	if err := self.view.RegisterRemoteKey(key.Reference, true); err != nil {
		t.Fatalf("register the %s's attach key: %v", self.name, err)
	}
}

// Have the Harness keep and recall no finished tasks, as their person does in
// the app's Settings. A run that recalled one is marked private, and a private
// run's steps stay on their host whatever the other hosts have free. One word
// in common with an earlier prompt is enough to recall it.
func (self *dueHostView) forgetTasks(t testing.TB) {
	t.Helper()
	text, err := self.view.Memory()
	if err != nil {
		t.Fatalf("read what the %s's Harness remembers: %v", self.name, err)
	}
	var memory sidecar.HarnessMemory
	if err := json.Unmarshal([]byte(text), &memory); err != nil {
		t.Fatal(err)
	}
	if memory.Disabled {
		return
	}
	off := true
	edit, err := json.Marshal(&sidecar.HarnessMemoryEdit{Vault: memory.Vault, Version: memory.Version, Disable: &off})
	if err != nil {
		t.Fatal(err)
	}
	if text, err = self.view.EditMemory(string(edit), true); err != nil {
		t.Fatalf("turn off what the %s's Harness remembers: %v", self.name, err)
	}
	if err := json.Unmarshal([]byte(text), &memory); err != nil || !memory.Disabled {
		t.Fatalf("the %s's Harness still remembers tasks: %s, %v", self.name, text, err)
	}
}

// The person's private links between her devices. One address per device,
// reached only by a dial that names its own caller, as the bridge's flow does.
type dueHostLinks struct {
	stateLock sync.Mutex
	endpoints map[sidecar.Id]*dueHostEndpoint
	bytes     int64
	// How the last links ended, for a failed case.
	endings []string
}

// Keep why a device ended a link another one dialed.
func (self *dueHostLinks) note(device, caller sidecar.Id, err error) {
	const kept = 20
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.endings = append(self.endings, fmt.Sprintf("%s from %s: %v", device, caller, err))
	self.endings = self.endings[max(0, len(self.endings)-kept):]
}

// How the last links ended, one line each.
func (self *dueHostLinks) trail() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return strings.Join(self.endings, "\n")
}

// One device's served address.
type dueHostEndpoint struct {
	core   *sidecar.Sidecar
	asleep bool
	conns  map[net.Conn]bool
	served *sidecar.SshDeviceEndpoint
	// Closed by the one dial a test asked to have refused.
	refused chan struct{}
}

// One accepted connection and the device at its other end.
type dueHostConn struct {
	net.Conn
	links     *dueHostLinks
	networkId sidecar.Id
	caller    sidecar.Id
}

// Count what crosses, so a test can tell that a link carried its samples.
func (self *dueHostConn) Write(data []byte) (int, error) {
	n, err := self.Conn.Write(data)
	func() {
		self.links.stateLock.Lock()
		defer self.links.stateLock.Unlock()
		self.links.bytes += int64(n)
	}()
	return n, err
}

var errDueHostUnreachable = errors.New("the scripted device does not answer")

// No device is reachable until it is joined.
func newDueHostLinks() *dueHostLinks {
	return &dueHostLinks{endpoints: map[sidecar.Id]*dueHostEndpoint{}}
}

// Make core reachable by Dana's other devices, and let it dial them. Dana
// registered its key, as she does on each device before she links it, and
// every device joined so far knows all their keys.
func (self *dueHostLinks) join(t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	joined := func() []*sidecar.Sidecar {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		var joined []*sidecar.Sidecar
		for _, endpoint := range self.endpoints {
			joined = append(joined, endpoint.core)
		}
		return joined
	}
	// A key isn't registered under a configuration that moves meanwhile, so
	// this device first follows what the ones before it changed.
	version := uint64(0)
	for _, device := range joined() {
		version = max(version, device.ConfigFollower().Client().Pin().GetVersion())
	}
	if _, err := core.ConfigFollower().Client().WaitFor(t.Context(), version); err != nil {
		t.Fatalf("follow the keys Dana registered before: %v", err)
	}
	keys, err := core.SshDeviceKeys()
	if err != nil {
		t.Fatal(err)
	}
	if err := keys.Register(t.Context(), sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("register a device's attach key: %v", err)
	}
	identity := core.Identity()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.endpoints[identity.SidecarId] = &dueHostEndpoint{core: core, conns: map[net.Conn]bool{}}
	}()
	version = core.ConfigFollower().Client().Pin().GetVersion()
	for _, device := range joined() {
		if _, err := device.ConfigFollower().Client().WaitFor(t.Context(), version); err != nil {
			t.Fatalf("follow Dana's registered keys: %v", err)
		}
	}
	// A phone's app binds its own dial, over a tunnel this world doesn't have.
	core.UseDeviceSshDialForTest(t, self.dialFrom(identity.SidecarId))
}

// A sleeping device drops its connections and takes no new one. The answer is
// how many it dropped.
func (self *dueHostLinks) sleep(device sidecar.Id, asleep bool) int {
	conns := func() []net.Conn {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		endpoint := self.endpoints[device]
		endpoint.asleep = asleep
		if !asleep {
			return nil
		}
		conns := slices.Collect(maps.Keys(endpoint.conns))
		clear(endpoint.conns)
		return conns
	}()
	for _, conn := range conns {
		conn.Close()
	}
	return len(conns)
}

// Refuse the next dial to device, and close the returned channel once it was.
func (self *dueHostLinks) refuse(device sidecar.Id) <-chan struct{} {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	refused := make(chan struct{})
	self.endpoints[device].refused = refused
	return refused
}

// The receiving device takes the caller from the connection it was handed.
func (self *dueHostLinks) flow(ctx context.Context, conn net.Conn) (sidecar.Id, sidecar.AclSubject, error) {
	bound, ok := conn.(*dueHostConn)
	if !ok || ctx.Err() != nil {
		return sidecar.Id{}, sidecar.AclSubject{}, errDueHostUnreachable
	}
	return bound.networkId, sidecar.AclSidecarSubject(bound.caller), nil
}

// The endpoint a connected device serves, opened on its first connection.
func (self *dueHostLinks) endpoint(device sidecar.Id) (*dueHostEndpoint, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	endpoint := self.endpoints[device]
	if endpoint == nil || endpoint.asleep {
		return nil, errDueHostUnreachable
	}
	if endpoint.refused != nil {
		close(endpoint.refused)
		endpoint.refused = nil
		return nil, errDueHostUnreachable
	}
	if endpoint.served == nil {
		served, err := endpoint.core.NewSshDeviceEndpoint(self.flow)
		if err != nil {
			return nil, err
		}
		endpoint.served = served
	}
	return endpoint, nil
}

// One caller's dial. Both ends live in this process.
func (self *dueHostLinks) dialFrom(caller sidecar.Id) sidecar.SshDeviceDial {
	return func(ctx context.Context, networkId sidecar.Id, device sidecar.Id) (net.Conn, error) {
		endpoint, err := self.endpoint(device)
		if err != nil {
			return nil, err
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		defer listener.Close()
		client, err := (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
		if err != nil {
			return nil, err
		}
		server, err := listener.Accept()
		if err != nil {
			client.Close()
			return nil, err
		}
		bound := &dueHostConn{Conn: server, links: self, networkId: networkId, caller: caller}
		self.stateLock.Lock()
		if endpoint.asleep {
			self.stateLock.Unlock()
			client.Close()
			server.Close()
			return nil, errDueHostUnreachable
		}
		endpoint.conns[server] = true
		self.stateLock.Unlock()
		go func() {
			defer func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				delete(endpoint.conns, server)
			}()
			if err := endpoint.served.Serve(context.WithoutCancel(ctx), bound); err != nil {
				self.note(device, caller, err)
			}
		}()
		return client, nil
	}
}

// Dana's phone, admitted to her network, with its attach key registered and
// its private links open.
func (self *dueHostWorld) openPhone(ctx context.Context, t testing.TB) (*userSdkPhone, *dueHostView) {
	t.Helper()
	phone := openUserSdkPhone(ctx, t, self.space, self.network.NetworkId, self.network.OwnerUserId, sdk.SidecarComponentEvs)
	t.Cleanup(func() { phone.close(t) })
	owner := self.network.Owner()
	userFindAdmitPhone(ctx, t, owner, phone.app)
	core := phone.app.Core()
	if _, err := core.ConfigFollower().Client().WaitFor(ctx, owner.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("follow Dana's signed network on her phone: %v", err)
	}
	// The laptop hands an admitted phone the vault's key a moment later.
	awaitPassiveVaultT3(t, ctx, "the key of Dana's vault on her phone", func(context.Context) (bool, error) {
		return core.GkmRepoKeyHeld(self.vaultId), nil
	})
	view := newDueHostView(t, "phone", phone.app)
	view.record = prepareUserBotFileRecord(ctx, t, core)
	view.registerKey(t)
	self.links.join(t, core)
	return phone, view
}

// Attach the phone, or a computer's terminal, to the run the host shows, and
// watch it. A computer's app watches what it manages.
func (self *dueHostView) attach(ctx context.Context, t testing.TB, host *dueHostDevice, agent sidecar.HarnessAgent) {
	t.Helper()
	if self.desk != nil {
		if attached := self.desk.attach(ctx, t, host, agent); attached != agent.Id().String() {
			t.Fatalf("the %s attached to agent %s, want %s", self.name, attached, agent.Id())
		}
		return
	}
	name := "device:" + host.id().String()
	attached, err := self.view.Attach(name, agent.Run().Id().String())
	if err != nil {
		t.Fatalf("attach the %s to the %s: %v", self.name, host.name, err)
	}
	if attached != agent.Id().String() {
		t.Fatalf("the %s attached to agent %s, want %s", self.name, attached, agent.Id())
	}
	if err := self.view.Watch(name, "{}"); err != nil {
		t.Fatalf("watch the %s from the %s: %v", host.name, self.name, err)
	}
}

// Open the private control link to one of Dana's other hosts and show here
// everything its agents do. An app on a computer opens it in Dana's name, and
// the first time she unlocks the computer for it.
func (self *dueHostView) manage(t testing.TB, host *dueHostDevice) string {
	t.Helper()
	name := "device:" + host.id().String()
	open := func() error { return self.view.Manage(name) }
	if self.desk != nil {
		open = func() error { return self.view.ManageForMember(self.desk.memberId.String(), name) }
		defer self.desk.unlock.opens(host.id())()
	}
	if err := open(); err != nil {
		t.Fatalf("manage the %s from the %s: %v", host.name, self.name, err)
	}
	if err := self.view.Watch(name, `{"level":"all"}`); err != nil {
		t.Fatalf("watch the %s from the %s: %v", host.name, self.name, err)
	}
	return name
}

// Wait until count calls of the run have been shown waiting for resource on
// host, each by a wait event of row K-97 with cause host.
func (self *dueHostView) awaitHostWaits(ctx context.Context, t testing.TB, host *dueHostDevice, resource string, after, count int) {
	t.Helper()
	on := "host " + host.id().String() + ": " + resource
	self.awaitWhere(ctx, t, fmt.Sprintf("%d waits for %s", after+count, on), func(event *sidecar.HarnessEvent) bool {
		return dueHostWait(event, on)
	}, after+count)
}

// How many waits for resource on host this surface has shown so far.
func (self *dueHostView) hostWaits(host *dueHostDevice, resource string) int {
	on := "host " + host.id().String() + ": " + resource
	count := 0
	for _, event := range self.eventsOf(sidecar.HarnessEventWait) {
		if dueHostWait(event, on) {
			count++
		}
	}
	return count
}

// The start of one capacity wait that names on.
func dueHostWait(event *sidecar.HarnessEvent, on string) bool {
	record := event.Wait()
	return record != nil && record.Phase == sidecar.HarnessWaitPhaseStart && record.Row == "K-97" &&
		record.Cause == sidecar.HarnessWaitHost && record.On == on
}

// Move the Harness's clock past one sampling interval, and wait until host
// was read at the new time and the read changed its Harness.
func (self *dueHostWorld) sample(ctx context.Context, t testing.TB, host *dueHostDevice) {
	t.Helper()
	// The second read proves that the first was handed on.
	for range 2 {
		count := host.host.measureCount()
		self.clock.Advance(sidecar.DefaultHarnessSettings().Hosts.SampleInterval)
		host.host.awaitMeasure(ctx, t, count)
	}
}

// Launch an agent on a host this surface manages and prompt it, as its person
// does: the launch only makes the agent, and the prompt starts its work. A host
// says only that it refused, so a failure adds what the host itself met.
func (self *dueHostView) launch(ctx context.Context, t testing.TB, host *dueHostDevice, name, prompt string, tools ...string) string {
	t.Helper()
	return self.launchModel(ctx, t, host, computetest.ScriptedModelDefaultName, name, prompt, tools...)
}

// The same with the model the agent runs on.
func (self *dueHostView) launchModel(ctx context.Context, t testing.TB, host *dueHostDevice, model, name, prompt string, tools ...string) string {
	t.Helper()
	spec := map[string]any{"name": name, "model": model, "instructions": "You work for Dana."}
	if len(tools) != 0 {
		spec["tools"] = tools
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	agentId, err := self.view.Launch("device:"+host.id().String(), string(encoded))
	if err != nil {
		local := &sidecar.HarnessAgentSpec{}
		if invalid := json.Unmarshal(encoded, local); invalid != nil {
			t.Fatal(invalid)
		}
		_, reason := host.harness.NewAgent(ctx, local)
		t.Fatalf("launch %s on the %s: %v; the same agent started on it answers: %v", name, host.name, err, reason)
	}
	if err := self.view.Prompt(agentId, prompt); err != nil {
		t.Fatalf("prompt %s on the %s: %v", name, host.name, err)
	}
	return agentId
}
