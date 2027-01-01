//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The devices, terminal and models that PAR-6 to PAR-10 share: Dana's laptop runs the native daemon and Harness on a
// hosted network, her desktop app and the real ur command reach that daemon, and her phone is an SDK device of its own
// that reads the signed record and answers the laptop's questions.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What one case asks of the shared fixture.
type parStackSettings struct {
	// The time the whole case may take.
	Timeout time.Duration
	// The local models beside the default scripted one; nil serves parModel alone.
	Models []*sidecar.InferManifestModel
	// Changes the laptop's core settings before it enrolls.
	Laptop func(settings *sidecar.SidecarSettings)
	// Changes the world's settings, as a case's shared close does to join it.
	ConfigureWorld []func(*WorldSettings)
	// Takes the vault the log names as Dana's, whichever device made it. Her phone makes one by itself where it finds none
	// (record_approval_app.go), at the moment the fixture makes hers, and her devices write to the first in the log. Off,
	// the fixture's own is taken.
	FirstVault bool
}

// A private text of the case, by the label it was planted under.
type parPlanted struct{ label, text string }

// The time a case takes here is that of enrollment and signed writes, so four minutes stays well inside 10.3's ten.
func defaultParStackSettings() *parStackSettings {
	return &parStackSettings{Timeout: 4 * time.Minute, Models: []*sidecar.InferManifestModel{parModel("par", 200*1024)}}
}

// A scripted local model whose window holds a whole profile's tools.
func parModel(name string, window int64) *sidecar.InferManifestModel {
	model := computetest.ScriptedManifestModel(name)
	model.ContextWindow = window
	return model
}

// The canonical name of the shared model at its one effort.
const parModelName = "local-par-off"

// One case's devices and surfaces.
type parStack struct {
	world   *World
	network *WorldNetwork
	laptop  *sidecart3.T3Device
	phone   *userSdkPhone
	vaultId sidecar.Id
	// the directory the laptop's agents work in
	workspace string

	engine   *parEngine
	git      *userStoreGitDevice
	terminal *userGatewayCli
	// the desktop app over the laptop's daemon, and its Harness view
	desktop *sdk.Sidecar
	view    *sdk.SidecarHarness
	events  *parEvents

	laptopRecord *sidecar.SidecarRecord
	phoneRecord  *sidecar.SidecarRecord

	// what the laptop's daemon serves beside the methods every case has
	methods []*sidecar.DaemonMethod
	// holds the laptop's requests of one repo where a case needs a call to stay at work
	gate *parEvsGate

	privacy       *sidecartest.PrivacyCapture
	authorization *sidecartest.PrivacyCapture
	// every private text of the case, in the order it was planted
	planted []*parPlanted
}

// Runs one case on its own world, with the qualification's fault schedule where one was asked for.
func withParStack(t *testing.T, settings *parStackSettings, run func(t testing.TB, ctx context.Context, stack *parStack)) {
	t.Helper()
	requireUserSdkFixture(t)
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	executable, binDir := parExecutable(t)
	if settings == nil {
		settings = defaultParStackSettings()
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		engine := newParEngine(t, settings.Models)
		sidecar.UseInferReleaseManifestForTest(t, engine.device.Manifest())
		world, space := newUserSdkWorld(t, settings.ConfigureWorld...)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.Timeout)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana", 1, func(_ string, core *sidecar.SidecarSettings) {
			core.UserRoot = userStoreLabelRoot
			core.Attest.FetchBaseUrls = nil
			parHoldRuns(core)
			if settings.Laptop != nil {
				settings.Laptop(core)
			}
		})
		if err != nil {
			world.FailProgress(t, "open Dana's network", err, nil)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("prepare Dana's hosted plan: %v", err)
		}
		laptop := network.Owner()
		root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
		phone := openUserSdkPhoneWithApp(ctx, t, space, root, openParPhoneApp, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		makeVault := createWorldMemberVault
		if settings.FirstVault {
			makeVault = parFirstVault
		}
		vaultId, err := makeVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		stack := &parStack{world: world, network: network, laptop: laptop, phone: phone, vaultId: vaultId, engine: engine, gate: &parEvsGate{},
			privacy: world.T3().Net().Capture(), authorization: sidecartest.NewPrivacyCapture()}
		captureUserRecordEvs(t, world, stack.privacy, stack.authorization, stack.gate.wrap)
		if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("follow the signed member vault on the phone: %v", err)
		}
		stack.phoneRecord = prepareUserBotFileRecord(ctx, t, phone.app.Core())
		stack.laptopRecord = prepareUserBotFileRecord(ctx, t, laptop.Sidecar())
		if err := laptop.Sidecar().SetInferLocalEngine(engine); err != nil {
			t.Fatal(err)
		}
		stack.workspace = t.TempDir()
		stack.harness(t).SetHost(userBotFileWorkspace(stack.workspace))
		stack.workspace = stack.harness(t).WorkspaceParentForTest()
		stack.openDesktop(ctx, t, gitBinary, executable, binDir)
		defer stack.reportRuns(t)
		stack.turnReviewOff(ctx, t)
		run(t, ctx, stack)
	})
}

// The vault of the network's owner: the first in the log, whichever of their devices filed it. The laptop files one where
// none stands, and takes its own away again, unwritten, where the phone's came first, as RecordVault.Ensure does.
func parFirstVault(ctx context.Context, network *WorldNetwork) (sidecar.Id, error) {
	owner := network.Owner()
	client := owner.Follower().Client()
	named := func() (sidecar.Id, bool) { return sidecar.NewRecordAuthView(client.State()).Vault(owner.MemberId) }
	if vaultId, ok := named(); ok {
		return vaultId, nil
	}
	made, err := createWorldMemberVault(ctx, network)
	if err != nil {
		return sidecar.Id{}, err
	}
	// a state that holds this one holds every one before it
	if err := client.CatchUp(ctx); err != nil {
		return sidecar.Id{}, err
	}
	vaultId, ok := named()
	if !ok {
		return sidecar.Id{}, fmt.Errorf("the log names no vault of the owner after %s was made", made)
	}
	if vaultId != made {
		if err := owner.Sidecar().EvsClient().Repo(made).Delete(ctx, true); err != nil {
			return sidecar.Id{}, fmt.Errorf("take the later vault away: %w", err)
		}
	}
	return vaultId, nil
}

// The ur command under test and a directory of its own on the PATH, with git's remote helper beside it.
func parExecutable(t *testing.T) (executable, binDir string) {
	t.Helper()
	executable = os.Getenv("UR_START3_CLI")
	if executable == "" {
		executable = buildUserGatewayUr(t)
	} else {
		if !filepath.IsAbs(executable) {
			t.Fatal("the supplied ur CLI path must be absolute")
		}
		link := filepath.Join(t.TempDir(), "ur")
		if err := os.Symlink(executable, link); err != nil {
			t.Fatal(err)
		}
		executable = link
	}
	binDir = filepath.Dir(executable)
	if err := os.Symlink(executable, filepath.Join(binDir, "git-remote-ur")); err != nil {
		t.Fatal(err)
	}
	return executable, binDir
}

// Starts the laptop's daemon with the methods the terminal and the desktop app call, and opens the app's view.
func (self *parStack) openDesktop(ctx context.Context, t testing.TB, gitBinary, executable, binDir string) {
	t.Helper()
	self.git = newUserStoreGitDevice(ctx, t, self.laptop, gitBinary, binDir)
	methods := append(self.git.daemon.HarnessMethods(), sidecar.DaemonAgentsMethods(&sidecar.DaemonAgentsBackends{
		UnderHarness: func(ctx context.Context, call *sidecar.DaemonCall) bool {
			return call.Hello == nil || call.Hello.PeerPid <= 0 || call.Sidecar == nil || call.Sidecar.HarnessAncestor(ctx, int(call.Hello.PeerPid))
		},
	})...)
	methods = append(methods, sidecar.ProgramDaemonMethods(self.git.daemon)...)
	methods = append(methods, sidecar.DaemonGitMethods(&sidecar.DaemonGitBackends{
		Network: func(call *sidecar.DaemonCall, name string) (sidecar.DaemonGitNetwork, error) {
			networkId, err := self.git.daemon.ResolveNetwork(call.Hello, name)
			if err != nil {
				return nil, err
			}
			hosted, ok := self.git.daemon.SidecarForNetwork(networkId)
			if !ok || hosted == nil {
				return nil, fmt.Errorf("network %s is not hosted by this daemon", networkId)
			}
			return hosted, nil
		},
	})...)
	for _, method := range append(methods, self.methods...) {
		if err := self.git.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	home := filepath.Dir(self.git.cloneDir)
	t.Setenv("XDG_RUNTIME_DIR", home)
	self.terminal = &userGatewayCli{executable: executable, home: home, instance: "store",
		env: append(slices.Clone(self.git.environment), "HOME="+home, "TERM=dumb")}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = self.terminal.instance
	desktop, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(desktop.Close)
	view, err := desktop.NewHarness(`{}`)
	if err != nil {
		t.Fatal(err)
	}
	self.desktop, self.view = desktop, view
	self.events = watchParEvents(t, view)
	t.Cleanup(func() {
		if t.Failed() {
			self.engine.report(t)
			self.events.report(t)
		}
	})
}

// Dana's choice that no reviewer reads what a launched child delivers. By default one does, in another call of the model
// the child runs on, and that belongs to the IREV cases.
func (self *parStack) turnReviewOff(ctx context.Context, t testing.TB) {
	t.Helper()
	self.answerTerminal(ctx, t, "Turn off independent review for unattended runs?", "harness", "reviewer", "none", "--default")
}

// The same choice for one program, whose runs follow the program's own.
func (self *parStack) turnProgramReviewOff(ctx context.Context, t testing.TB, programId string) {
	t.Helper()
	// a program whose newest version is still to be published takes no other
	userBot4Flush(ctx, t, self.laptopRecord)
	self.answerTerminal(ctx, t, "Turn off independent review for program", "harness", "reviewer", "none", "--program="+programId)
	userBot4Flush(ctx, t, self.laptopRecord)
}

// Dana's yes to the question a command asks.
func (self *parStack) answerTerminal(ctx context.Context, t testing.TB, question string, args ...string) {
	t.Helper()
	terminal := self.openTerminal(ctx, t, args...)
	terminal.await(ctx, t, question)
	terminal.send(t, "y")
	terminal.finish(ctx, t)
}

// Where a case failed, what each run the laptop still has waits for and the record of it, which the app does not show for
// an agent it did not open. The texts are synthetic.
func (self *parStack) reportRuns(t testing.TB) {
	if !t.Failed() {
		return
	}
	t.Helper()
	harness, err := self.laptop.Sidecar().Harness()
	if err != nil {
		t.Logf("the laptop's Harness: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := flushCaseRecord(ctx, self.laptopRecord); err != nil {
		t.Logf("flush the laptop's record: %v", err)
	}
	for _, agent := range harness.Agents() {
		if agent.Run() == nil {
			continue
		}
		t.Logf("%s, at work %t:", agent.Name(), agent.Running())
		for _, record := range harness.RunWaits(agent.Run().Id()).Open {
			t.Logf("  waits: %s on %s, %s", record.Row, record.On, record.Cause)
		}
		view, err := self.laptopRecord.SessionReader().Open(ctx, self.vaultId, agent.Run().Id())
		if err != nil {
			t.Logf("  its record: %v", err)
			continue
		}
		for _, node := range view.Nodes[max(0, len(view.Nodes)-8):] {
			if node.Body != nil {
				t.Logf("  record: %.600s", node.Body.GetItem())
			}
		}
	}
}

// Opens an agent of the laptop's Harness from the desktop app, as Dana does.
func (self *parStack) newAgent(t testing.TB, name string) sidecar.HarnessAgent {
	t.Helper()
	agentId, err := self.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q}`, name, parModelName))
	if err != nil {
		t.Fatalf("open %s in the desktop app: %v", name, err)
	}
	return userBotFileAgent(t, self.laptop.Sidecar(), agentId)
}

// The laptop's native Harness.
func (self *parStack) harness(t testing.TB) *sidecar.Harness {
	t.Helper()
	harness, err := self.laptop.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	return harness
}

// The open agent of the laptop's Harness registered under name.
func (self *parStack) child(t testing.TB, name string) sidecar.HarnessAgent {
	t.Helper()
	agent := self.open(t, name)
	if agent == nil {
		t.Fatalf("the laptop's Harness has no agent named %s", name)
	}
	return agent
}

// The same agent, or nil where none is open under name.
func (self *parStack) open(t testing.TB, name string) sidecar.HarnessAgent {
	t.Helper()
	for _, agent := range self.harness(t).Agents() {
		if agent.Name() == name {
			return agent
		}
	}
	return nil
}

// One local engine whose calls each agent answers from a script of its own, so children at work at once take their
// turns in their own order whatever the schedule. An agent is known by its marker, which its prompt holds.
type parEngine struct {
	models []*sidecar.InferManifestModel
	device *computetest.ScriptedModel

	stateLock     sync.Mutex
	markerScripts map[string]*computetest.ScriptedModel
	// how many of an agent's last turns may stay unplayed
	markerSpares map[string]int
	unknown      []string
	// what a call's context held of another agent's prompt
	mixed []string
}

var _ sidecar.InferLocalEngine = (*parEngine)(nil)

// An engine that serves models from a script, with room for scripts of their own by marker.
func newParEngine(t testing.TB, models []*sidecar.InferManifestModel) *parEngine {
	t.Helper()
	device, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
	if err != nil {
		t.Fatal(err)
	}
	return &parEngine{models: models, device: device, markerScripts: map[string]*computetest.ScriptedModel{}, markerSpares: map[string]int{}}
}

// Adds turns to the script of the agent whose prompt holds marker.
func (self *parEngine) script(t testing.TB, marker string, turns ...*computetest.ScriptedTurn) *computetest.ScriptedModel {
	t.Helper()
	self.stateLock.Lock()
	model := self.markerScripts[marker]
	self.stateLock.Unlock()
	if model == nil {
		var err error
		model, err = computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: self.models})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := model.Script(turns...); err != nil {
		t.Fatalf("script %s: %v", marker, err)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.markerScripts[marker] = model
	return model
}

// Adds count turns an agent may take or leave: messages that reach it together share one request, and those that come
// apart each have their own.
func (self *parEngine) spare(t testing.TB, marker string, count int) {
	t.Helper()
	turns := []*computetest.ScriptedTurn{}
	for range count {
		turns = append(turns, parSays("Noted."))
	}
	self.script(t, marker, turns...)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.markerSpares[marker] += count
}

// The device the engine reports, the scripted one.
func (self *parEngine) Capabilities(ctx context.Context) (*sidecar.InferDeviceCapabilities, error) {
	return self.device.Capabilities(ctx)
}

// Plays the call's own agent's next turn; a call of no scripted agent is refused and kept for the final check.
func (self *parEngine) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	text := parPersonText(call.Request)
	self.stateLock.Lock()
	marker, others := self.markersWithLock(call.Request)
	model := self.markerScripts[marker]
	if parAsksSummary(call.Request) {
		model = self.markerScripts[parSummaryOf(marker)]
	}
	if model == nil {
		self.unknown = append(self.unknown, text)
	}
	for _, other := range others {
		at := strings.Index(text, other)
		self.mixed = append(self.mixed, fmt.Sprintf("the context of %s holds the prompt of %s: %q", marker, other, text[max(0, at-300):min(len(text), at+300)]))
	}
	self.stateLock.Unlock()
	if model == nil {
		return &sidecar.InferError{Code: sidecar.InferErrorEngineFailed, Message: "no scripted agent made this call"}
	}
	return model.Generate(ctx, call, emit)
}

// The marker of the agent whose request this is, which opens or ends its prompt, and every other agent's its context holds.
func (self *parEngine) markersWithLock(request *sidecar.InferRequest) (own string, others []string) {
	if request == nil {
		return "", nil
	}
	for _, message := range request.Messages {
		if message == nil || message.Role != sidecar.InferRoleUser {
			continue
		}
		text := strings.TrimSpace(message.Text())
		if strings.Contains(text, sidecar.HarnessUntrustedBegin+" (from memory)") {
			// what an earlier run verified comes with that run's prompt, which opens nothing here (§33.7)
			continue
		}
		for marker := range self.markerScripts {
			if !strings.Contains(text, marker) || marker == own || slices.Contains(others, marker) {
				continue
			}
			if own == "" && (strings.HasPrefix(text, marker) || strings.HasSuffix(text, marker)) {
				own = marker
			} else {
				others = append(others, marker)
			}
		}
	}
	if own == "" && 0 < len(others) {
		own, others = others[0], others[1:]
	}
	return own, others
}

// Every scripted turn but the spare ones was played, no agent called unscripted and none was sent another's prompt.
func (self *parEngine) check(t testing.TB) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, text := range self.mixed {
		t.Error(text)
	}
	for _, text := range self.unknown {
		t.Errorf("an unscripted agent called the model: %.200q", text)
	}
	for marker, model := range self.markerScripts {
		if remaining := model.Remaining(); self.markerSpares[marker] < remaining {
			t.Errorf("%s left %d scripted turns, at most %d of them spare", marker, remaining, self.markerSpares[marker])
		}
		for index, call := range model.Calls() {
			if call.Turn < 0 {
				t.Errorf("%s call %d took no scripted turn: %v", marker, index+1, call.Err)
			}
		}
	}
}

// What each scripted agent asked for and has left, for a failed case's log.
func (self *parEngine) report(t testing.TB) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for marker, model := range self.markerScripts {
		t.Logf("%s made %d requests and has %d scripted turns left", marker, len(model.Calls()), model.Remaining())
	}
	for _, text := range self.unknown {
		t.Logf("an unscripted agent called the model: %.200q", text)
	}
	for _, text := range self.mixed {
		t.Log(text)
	}
}

// The script that answers the summary calls of marker's agent, which hold the agent's own prompt.
func parSummaryOf(marker string) string {
	return "the summary of " + marker
}

// Whether a request asks for a summary of the agent's context rather than its next turn.
func parAsksSummary(request *sidecar.InferRequest) bool {
	if request == nil || len(request.Messages) == 0 {
		return false
	}
	last := request.Messages[len(request.Messages)-1]
	return last != nil && strings.Contains(last.Text(), "Summarize the conversation above for your own later use")
}

// The text a request carries as the person's: the prompts, among them an agent's marker, and what reached the agent
// between turns.
func parPersonText(request *sidecar.InferRequest) string {
	if request == nil {
		return ""
	}
	texts := []string{}
	for _, message := range request.Messages {
		if message != nil && message.Role == sidecar.InferRoleUser {
			texts = append(texts, message.Text())
		}
	}
	return strings.Join(texts, "\n")
}

// One scripted tool call.
func parCall(t testing.TB, id, name string, args any) *computetest.ScriptedToolCall {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedToolCall{Id: id, Name: name, Arguments: string(encoded)}
}

// A turn that calls tools.
func parCalls(calls ...*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{ToolCalls: calls}
}

// The turn that writes down what a prompt asks for. In a strong harness it comes before a prompt's first change,
// whichever tools a lead leaves its child (§33.6, QD-2024).
func parPlans(t testing.TB, goal string) *computetest.ScriptedTurn {
	t.Helper()
	id := "plan-" + strings.ToLower(strings.ReplaceAll(goal, " ", "-"))
	steps := []any{map[string]any{"id": "work", "title": goal, "state": "doing"}}
	return parCalls(parCall(t, id, sidecar.AgentToolWorkPlan, map[string]any{"goal": goal, "done": "The task is done.",
		"first_pass": []string{"work"}, "deadline": "in an hour", "steps": steps}))
}

// A turn that answers with text.
func parSays(text string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Text: []string{text}}
}

// A turn held until the test releases it.
func parHeld(turn *computetest.ScriptedTurn) (*computetest.ScriptedTurn, *computetest.ScriptedStall) {
	stall := computetest.NewScriptedStall(0)
	turn.Stall = stall
	return turn, stall
}

// Waits for a scripted turn to be in flight at the model.
func awaitParStall(ctx context.Context, t testing.TB, stall *computetest.ScriptedStall, label string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	select {
	case <-stall.Reached():
	case <-ctx.Done():
		t.Fatalf("%s did not reach the model: %v", label, ctx.Err())
	}
}

// Every event the desktop app showed, in the order it showed them.
type parEvents struct {
	stateLock sync.Mutex
	events    []*sidecar.HarnessEvent
	changed   chan struct{}
}

// Keeps every event the view is told.
func watchParEvents(t testing.TB, view *sdk.SidecarHarness) *parEvents {
	t.Helper()
	events := &parEvents{changed: make(chan struct{})}
	subscription := view.AddListener(userBotFileListener(func(line string) {
		event := &sidecar.HarnessEvent{}
		if err := json.Unmarshal([]byte(line), event); err != nil {
			return
		}
		events.stateLock.Lock()
		defer events.stateLock.Unlock()
		events.events = append(events.events, event)
		close(events.changed)
		events.changed = make(chan struct{})
	}))
	t.Cleanup(subscription.Close)
	return events
}

// The events of one agent that pass, oldest first.
func (self *parEvents) of(agentId sidecar.Id, pass func(event *sidecar.HarnessEvent) bool) []*sidecar.HarnessEvent {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.ofWithLock(agentId, pass)
}

// The agent's events that pass. The caller holds the state lock.
func (self *parEvents) ofWithLock(agentId sidecar.Id, pass func(event *sidecar.HarnessEvent) bool) []*sidecar.HarnessEvent {
	found := []*sidecar.HarnessEvent{}
	for _, event := range self.events {
		if event.Agent == agentId.String() && pass(event) {
			found = append(found, event)
		}
	}
	return found
}

// The last events of a failed case, by agent.
func (self *parEvents) report(t testing.TB) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, event := range self.events[max(0, len(self.events)-60):] {
		encoded, _ := event.Json()
		t.Logf("event %.300s", encoded)
	}
}

// Waits until count events of agentId pass.
func (self *parEvents) await(ctx context.Context, t testing.TB, label string, agentId sidecar.Id, count int, pass func(event *sidecar.HarnessEvent) bool) []*sidecar.HarnessEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		self.stateLock.Lock()
		found, changed := self.ofWithLock(agentId, pass), self.changed
		self.stateLock.Unlock()
		if count <= len(found) {
			return found
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the desktop app showed %d of %d events of %s: %v", len(found), count, label, ctx.Err())
		}
	}
}
