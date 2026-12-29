//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What BOT-7 runs on: Dana's laptop and phone, her repo of 400 files, and the two models that answer her agents, one
// the harness bench measured weak and a strong one of the laptop's own. The weak model is the laptop's too, or a TEE
// model the signed policy names weak and her credit pays for. Each model answers from a script that first checks what the
// Harness sent it.
package sidecare2e

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot7Weak = "bot7-weak"
	userBot7Docs = "bot7-docs"
	userBot7Day  = "2026-12-14"
	// The job's 230 calls stay under it, on the laptop's own model as on the paid one.
	userBot7Window = 128 * 1024
	// A weak model of the laptop's whose window a thousand turns do not fill.
	userBot7Loop       = "bot7-loop"
	userBot7LoopWindow = 512 * 1024
	// how many turns the looping agent works between two edits of its context
	userBot7LoopTrim = 50
	// A weak model of the laptop's whose window one long message fills.
	userBot7Ledger       = "bot7-ledger"
	userBot7LedgerWindow = 64 * 1024
	// The person's credit, and the budget she gives the paid run, to the cent.
	userBot7Funding   = 5_000_000_000
	userBot7RunBudget = 200_000_000
	// Every call's input after the first, but its last tokens, is read from the seller's cache.
	userBot7CachedTokens = 5888
	userBot7InputTokens  = 6000
	userBot7OutputTokens = 40
)

// One turn of a script: what the model must have read by then, and what it answers.
type userBot7Step struct {
	// The call whose result is the newest the model read. Empty where a message of Dana's or the Harness's is.
	after string
	// What the messages since the model's last answer hold.
	reads []string
	check func(request *sidecar.InferRequest) error
	// Runs before the answer.
	act    func()
	text   string
	calls  []*computetest.ScriptedToolCall
	output uint64
}

// One agent's model.
type userBot7Script struct {
	t    testing.TB
	name string
	// Whether its agent's harness is a strong one, whose prompts are capped at 100 turns.
	strong bool
	// Whether its agent is a weak one that spends credit under no run budget. The run's budget is what lifts a weak
	// run's cap to 1,000 turns (Q-HARN-32), so without one it keeps a strong run's.
	unbudgeted bool
	// The model's window, zero for the world's weak model's.
	window uint64

	stateLock sync.Mutex
	steps     []*userBot7Step
	// makes each step past the last, nil for none
	tail  func(index int) *userBot7Step
	taken int
	first *sidecar.InferRequest
	last  *sidecar.InferRequest
	// what each answer used, and which answers called tools
	usages    []*sidecar.InferUsage
	toolTurns []int
	// the last tool result of each request that brought one, as the model read it
	results []string
}

// Adds what the model answers next.
func (self *userBot7Script) then(steps ...*userBot7Step) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.steps = append(self.steps, steps...)
}

// The results, usages and tool turns so far.
func (self *userBot7Script) read() ([]string, []*sidecar.InferUsage, []int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.results), slices.Clone(self.usages), slices.Clone(self.toolTurns)
}

// The first and the newest request the model had.
func (self *userBot7Script) requests() (first, last *sidecar.InferRequest) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.first, self.last
}

// Fails where the model was not asked for every step.
func (self *userBot7Script) requireDone() {
	self.t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.t.Failed() {
		self.t.FailNow()
	}
	if self.taken < len(self.steps) {
		self.t.Fatalf("%s was asked %d times, and its script holds %d", self.name, self.taken, len(self.steps))
	}
}

// The messages since the model's last answer: the newest tool result, by its call, and all their texts.
func userBot7Newest(request *sidecar.InferRequest) (callId, result, all string) {
	for _, message := range slices.Backward(request.Messages) {
		if message.Role == sidecar.InferRoleAssistant {
			break
		}
		all = message.Text() + "\n" + all
		if callId == "" && message.Role == sidecar.InferRoleTool {
			callId, result = message.ToolCallId, message.Text()
		}
	}
	return callId, result, all
}

// Answers a call from the next step, which acts once the script's state is free. A request the step does not expect fails
// the test and ends the run.
func (self *userBot7Script) answer(request *sidecar.InferRequest) (*userBot7Step, *sidecar.InferUsage) {
	step, usage := self.take(request)
	if step.act != nil {
		step.act()
	}
	return step, usage
}

// The step that answers request, and what its answer costs.
func (self *userBot7Script) take(request *sidecar.InferRequest) (*userBot7Step, *sidecar.InferUsage) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	index := self.taken
	self.taken += 1
	if self.first == nil {
		self.first = request
	}
	self.last = request
	callId, result, all := userBot7Newest(request)
	if callId != "" {
		self.results = append(self.results, result)
	}
	var step *userBot7Step
	switch {
	case index < len(self.steps):
		step = self.steps[index]
	case self.tail != nil:
		step = self.tail(index)
	}
	err := func() error {
		if step == nil {
			return errors.New("its script is over")
		}
		if step.after != callId {
			return fmt.Errorf("the newest result is of %q, not of %q", callId, step.after)
		}
		for _, text := range step.reads {
			if !strings.Contains(all, text) {
				return fmt.Errorf("it did not read %q", text)
			}
		}
		if step.check != nil {
			return step.check(request)
		}
		return nil
	}()
	if err != nil {
		self.t.Errorf("%s, call %d: %v, having read\n%s", self.name, index+1, err, all[:min(len(all), 3000)])
		step = &userBot7Step{text: "The script stopped."}
		self.steps, self.tail = nil, nil
	}
	usage := &sidecar.InferUsage{InputTokens: userBot7InputTokens + 8*uint64(len(self.usages)), CachedTokens: userBot7CachedTokens, OutputTokens: userBot7OutputTokens}
	if len(self.usages) == 0 {
		usage.CachedTokens = 0
	}
	if step.output != 0 {
		usage.OutputTokens = step.output
	}
	if 0 < len(step.calls) {
		self.toolTurns = append(self.toolTurns, len(self.usages))
	}
	self.usages = append(self.usages, usage)
	return step, usage
}

// Dana's world, and what answers for each model.
type userBot7Dana struct {
	*userToolWorld
	closing *caseClose
	// Nil where the weak model is the laptop's own.
	tee *teeComputeWorld
	// The weak model, as the catalog names it.
	model string
	clock *sidecartest.FakeClock
	// Where the laptop keeps the signed policy.
	policyStore *sidecar.ComputePolicyStore
	policyGate  *sidecar.ComputePolicyGate
	// Each write of the status of one of the desk's agents.
	statusWrites chan error
	// The network's price of an output token, zero for the cache world's.
	outputNanoUsd uint64

	stateLock sync.Mutex
	scripts   map[string]*userBot7Script
	// the paid models' requests as they left the Harness, until a machine opens each
	sent []*userBot7Sent
	// the requests to summarize a context, and the seller's answers
	summaryCount int
	usages       []*sidecar.InferUsage
}

// One request to a paid model, as the catalog names it.
type userBot7Sent struct {
	model   string
	request *sidecar.InferRequest
}

func (self *userBot7Dana) paid() bool { return self.tee != nil }

// Makes script answer model from now on.
func (self *userBot7Dana) script(t testing.TB, model, name string) *userBot7Script {
	script := &userBot7Script{t: t, name: name}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.scripts[model] = script
	return script
}

const (
	// What the Harness asks of a model whose context it compacts, in a copy of the agent's own request, tools and all.
	userBot7Summarize = "Summarize the conversation above for your own later use"
	userBot7Compacted = "Dana's ledger lists the workshop's visitors."
)

// How many compactions asked for a summary so far.
func (self *userBot7Dana) summaries() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.summaryCount
}

// Answers one call of model.
func (self *userBot7Dana) answer(t testing.TB, model string, request *sidecar.InferRequest) (*userBot7Step, *sidecar.InferUsage) {
	usage := &sidecar.InferUsage{InputTokens: 500, OutputTokens: 20}
	last := request.Messages[len(request.Messages)-1].Text()
	if slices.ContainsFunc(request.Messages, func(message *sidecar.InferMessage) bool {
		return message.Role == sidecar.InferRoleSystem && strings.HasPrefix(message.Text(), "Independently judge the delivery.")
	}) {
		return &userBot7Step{text: `{"pass":true,"severity":"none","reasons":[],"criteria":["The page is updated."]}`}, usage
	}
	if strings.HasPrefix(last, "Grade the result.") {
		return &userBot7Step{text: `[{"criterion":"the page names the new call","met":true,"evidence":"docs/orbit.md"}]`}, usage
	}
	if strings.Contains(last, userBot7Summarize) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.summaryCount += 1
		return &userBot7Step{text: userBot7Compacted}, usage
	}
	self.stateLock.Lock()
	script := self.scripts[model]
	self.stateLock.Unlock()
	if script == nil {
		t.Errorf("a call to %s, which no agent runs on", model)
		return &userBot7Step{text: "No script."}, usage
	}
	return script.answer(request)
}

// The laptop's own models.
type userBot7Engine struct {
	*userToolModel
	t    testing.TB
	dana *userBot7Dana
	// a turn is scripted for the call that takes it
	callLock sync.Mutex
}

// See sidecar.InferLocalEngine.
func (self *userBot7Engine) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	step, usage := self.dana.answer(self.t, call.Name, call.Request)
	turn := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: call.Name}, ToolCalls: step.calls, Usage: usage}
	if step.text != "" {
		turn.Text = []string{step.text}
	}
	self.callLock.Lock()
	defer self.callLock.Unlock()
	if err := self.Script(turn); err != nil {
		return err
	}
	return self.userToolModel.Generate(ctx, call, emit)
}

// Stands in front of the laptop's TEE path and keeps each request as the Harness made it.
type userBot7Front struct {
	next sidecar.InferRemotePath
	dana *userBot7Dana
}

// See sidecar.InferRemotePath.
func (self *userBot7Front) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	func() {
		self.dana.stateLock.Lock()
		defer self.dana.stateLock.Unlock()
		self.dana.sent = append(self.dana.sent, &userBot7Sent{model: call.Name, request: call.Request})
	}()
	return self.next.Infer(ctx, call, emit)
}

// Keeps an answer waiting at the seller for each call, written once its machine opened the request.
func (self *userBot7Dana) arm(t testing.TB) error {
	turn := &computetest.FakeTeeTurn{Usage: &computetest.FakeInferenceUsage{}}
	turn.OnOpen = func([]byte) {
		if err := self.arm(t); err != nil {
			t.Errorf("keep the seller's next answer: %v", err)
		}
		sent := func() *userBot7Sent {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if len(self.sent) == 0 {
				return nil
			}
			sent := self.sent[0]
			self.sent = self.sent[1:]
			return sent
		}()
		if sent == nil {
			t.Error("the seller opened a call the laptop did not send")
			return
		}
		step, usage := self.answer(t, sent.model, sent.request)
		turn.Text = step.text
		for _, call := range step.calls {
			turn.ToolCalls = append(turn.ToolCalls, &computetest.FakeTeeToolCall{Id: call.Id, Name: call.Name, Arguments: call.Arguments})
		}
		turn.Usage.InputTokens, turn.Usage.CachedInputTokens, turn.Usage.OutputTokens = usage.InputTokens, usage.CachedTokens, usage.OutputTokens
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.usages = append(self.usages, usage)
	}
	return self.tee.chutes.Script(turn)
}

// What usages cost at the network's prices.
func (self *userBot7Dana) cost(usages []*sidecar.InferUsage) uint64 {
	total := uint64(0)
	if !self.paid() {
		return total
	}
	output := cmp.Or(self.outputNanoUsd, uint64(cacheTeeOutputNanoUsd))
	for _, usage := range usages {
		total += (usage.InputTokens-usage.CachedTokens)*cacheTeeInputNanoUsd + usage.CachedTokens*cacheTeeCachedNanoUsd + usage.OutputTokens*output
	}
	return total
}

// The TEE world whose signed policy says of its model what policyModel writes.
func userBot7TeeSettings(policyModel func(row *sidecar.ComputePolicyModel)) *teeComputeWorldSettings {
	settings := (&cacheTeeArgs{lifetime: time.Hour, policyModel: policyModel}).settings()
	// the script says what each call read from the cache
	settings.Cache = nil
	settings.CatalogModel = func(row *protocol.InferCatalogModel) {
		row.Tools = true
		row.InputNanoUsdPerMillion, row.CachedInputNanoUsdPerMillion = cacheTeeInputNanoUsd*1_000_000, cacheTeeCachedNanoUsd*1_000_000
		row.OutputNanoUsdPerMillion = cacheTeeOutputNanoUsd * 1_000_000
	}
	// a person works through these calls in a day, and each reads its evidence through a tunnel
	settings.Direct = &directComputeExtension{settings: func(engine *computeservice.ComputeEngineSettings) {
		tunnel := computeservice.DefaultComputeTunnelSettings()
		if engine.Tunnel != nil {
			*tunnel = *engine.Tunnel
		}
		tunnel.OpenMaxCount = 6000
		engine.Tunnel = tunnel
	}}
	return settings
}

// What the world is made with.
type userBot7Args struct {
	// The network's name.
	name    string
	closing *caseClose
	// The TEE seller of the paid models, nil where the weak model is the laptop's own.
	tee *teeComputeWorldSettings
	// Its price of an output token where the seller's settings change it, and the person's credit; zero keeps this world's.
	outputNanoUsd  uint64
	fundingNanoUsd int64
	// Changes a computer's settings after the world's own, and gives the laptop's daemon more methods; nil does neither.
	configure func(name string, device *sidecar.SidecarSettings)
	methods   func(device *sidecart3.T3Device) []*sidecar.DaemonMethod
	// The directory each computer's store stands in, under its name, as an app's stands on its disk; "" keeps it in memory.
	stores string
}

// Runs a journey of Dana's in its world.
func runUserBot7(t *testing.T, args *userBot7Args, run func(ctx context.Context, t testing.TB, dana *userBot7Dana)) {
	t.Helper()
	closing, paid := args.closing, args.tee != nil
	dana := &userBot7Dana{closing: closing, model: userParDeskModelName(userBot7Weak), scripts: map[string]*userBot7Script{}, statusWrites: make(chan error, 1),
		outputNanoUsd: args.outputNanoUsd}
	weak := userParDeskModel(userBot7Weak, sidecar.HarnessStrengthWeak)
	weak.ContextWindow = userBot7Window
	loop := userParDeskModel(userBot7Loop, sidecar.HarnessStrengthWeak)
	loop.ContextWindow = userBot7LoopWindow
	ledger := userParDeskModel(userBot7Ledger, sidecar.HarnessStrengthWeak)
	ledger.ContextWindow = userBot7LedgerWindow
	models := []*sidecar.InferManifestModel{weak, loop, ledger, userParDeskModel(userBot7Docs, sidecar.HarnessStrengthStrong)}
	settings := defaultUserToolWorldSettings()
	settings.Name, settings.Timeout, settings.Models = args.name, 9*time.Minute, models
	settings.ConfigureWorld = func(world *WorldSettings) {
		closing.join(world)
		if args.stores != "" {
			world.T3.Sidecar.StoreBackendForDevice = func(name string) (sidecar.SidecarStoreBackend, error) {
				directory := filepath.Join(args.stores, name)
				if err := os.MkdirAll(directory, 0o700); err != nil {
					return nil, err
				}
				return sidecar.NewSidecarOsBackend(directory)
			}
		}
	}
	settings.DeskMethods = func(device *sidecart3.T3Device) []*sidecar.DaemonMethod {
		methods := sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: t.Context()})
		if args.methods != nil {
			methods = append(methods, args.methods(device)...)
		}
		return methods
	}
	skill := sidecar.DefaultSkillSettings()
	dana.clock = sidecartest.NewFakeClock(time.Now().UTC().Add(-sidecar.AgentSummaryInterval(skill.SummaryMinutes, skill)))
	settings.ConfigureComputer = func(name string, device *sidecar.SidecarSettings) {
		if dana.paid() {
			dana.tee.configureDirectDevice(name, device)
		}
		if args.configure != nil {
			args.configure(name, device)
		}
		device.Skill = skill
		sidecar.UseAgentStatusWriterForTest(t, skill, dana.clock, func(_ sidecar.AgentName, err error) {
			select {
			case dana.statusWrites <- err:
			default:
			}
		})
	}
	if paid {
		dana.model = teeWorldModel
		settings.StartCompute = func(ctx context.Context, t testing.TB, world *computeLedgerWorld, public *userPublicNet) {
			if err := world.Start(worldBlockComputeLedger); err != nil {
				t.Fatalf("start compute: %v", err)
			}
			dana.tee = newTeeComputeWorld(t, ctx, world, args.tee)
		}
	}
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		dana.userToolWorld = world
		// each page a run opens takes a window or two
		world.public.expectWindowEnds(closing, 8)
		desk := world.desk
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
		if err != nil {
			t.Fatal(err)
		}
		desk.model = &userToolModel{ScriptedModel: model, runs: desk.model.runs}
		if paid {
			dana.joinPaid(ctx, t, cmp.Or(args.fundingNanoUsd, int64(userBot7Funding)))
		}
		if err := desk.core.SetInferLocalEngine(&userBot7Engine{userToolModel: desk.model, t: t, dana: dana}); err != nil {
			t.Fatal(err)
		}
		run(ctx, t, dana)
	})
}

// Funds Dana's network and gives her laptop the signed policy, the catalog and the path to the seller's machines.
func (self *userBot7Dana) joinPaid(ctx context.Context, t testing.TB, funding int64) {
	t.Helper()
	t.Cleanup(func() {
		if t.Failed() {
			self.tee.logCalls()
		}
	})
	networkId, laptop := self.network.NetworkId, self.network.Owner()
	self.tee.ledger.allowNetwork(networkId)
	self.paidLot(ctx, networkId, funding)
	if _, err := self.SaveAclPolicy(ctx, self.network, laptop, self.tee.teeSettings.AclPolicy); err != nil {
		t.Fatalf("save the Owner's compute policy: %v", err)
	}
	install := self.tee.extension.caller
	self.tee.extension.caller = func(args *sidecar.EnrolledDirectInferTestArgs) {
		install(args)
		self.policyStore, self.policyGate = args.PolicyStore, args.Policy
		args.Tee.Front = func(next sidecar.InferRemotePath) sidecar.InferRemotePath {
			return &userBot7Front{next: next, dana: self}
		}
	}
	attachUserFlPolicy(t, ctx, self.tee, nil, userFlDevicesOf(t, laptop)...)
	for range cacheTeeTurnCount {
		if err := self.arm(t); err != nil {
			t.Fatal(err)
		}
	}
}

// Makes Dana's repo in the app and pushes files to it from her laptop, answering the repo and its remote. An agent
// clones it, so its workspace holds what ur find answers from: the names index hears of a clone, and of no file another
// program puts there.
func (self *userBot7Dana) pushRepo(ctx context.Context, t testing.TB, files map[string]string) (*sdk.Id, string) {
	t.Helper()
	appId := userStoreCreateRepo(ctx, t, self.network, self.phone.app.GetEvs(), "orbit")
	userStoreCatchUp(ctx, t, self.phone)
	repoId := userDayRepoId(t, appId)
	awaitWorldRepoKeys(t, ctx, self.World, self.network, repoId)
	remote := "ur://" + self.network.NetworkId.String() + "/id:" + repoId.String()
	dir := t.TempDir()
	fileSystem, release, err := sidecar.NewGitOsFileSystem(dir, sidecar.NewGitCapBudget(64*1024*1024, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	laptop := self.desk.core
	git := func(args ...string) {
		t.Helper()
		result := sidecar.GitRun(ctx, &sidecar.GitRunArgs{FileSystem: fileSystem, Dir: "orbit", Args: args,
			Committer: &sidecar.GitCommitter{ClientId: laptop.Identity().ClientId, Name: "Dana"},
			Connect: func(context.Context, *sidecar.GitRemoteUrl) (*sidecar.GitEvsArgs, error) {
				return &sidecar.GitEvsArgs{Evs: laptop.EvsClient()}, nil
			}})
		if result.ExitCode != 0 {
			t.Fatalf("git %s: exit %d\n%s%s", args[0], result.ExitCode, result.Stdout, result.Stderr)
		}
	}
	git("init", remote)
	for path, text := range files {
		if err := errors.Join(os.MkdirAll(filepath.Join(dir, filepath.Dir(path)), 0o700), os.WriteFile(filepath.Join(dir, path), []byte(text), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-A")
	git("commit", "-m", "Add the orbit client")
	git("push", "-u", "origin", "main")
	return appId, remote
}

// Opens an agent in the app, and answers it with its private folder.
func (self *userBot7Dana) open(t testing.TB, spec map[string]any) (sidecar.HarnessAgent, string) {
	t.Helper()
	encoded, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	id := ""
	folder := self.openedFolder(t, func() {
		if id, err = self.desk.view.NewAgent(string(encoded)); err != nil {
			t.Fatalf("open %v in the app: %v", spec["name"], err)
		}
	})
	return userBotFileAgent(t, self.desk.core, id), folder
}

// The private folder of the one agent open starts.
func (self *userBot7Dana) openedFolder(t testing.TB, open func()) string {
	t.Helper()
	workspaces := self.desk.harness.WorkspaceParentForTest()
	folders := func() map[string]bool {
		entries, err := agentFolders(workspaces)
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, entry := range entries {
			names[entry.Name()] = true
		}
		return names
	}
	before := folders()
	open()
	opened := []string{}
	for name := range folders() {
		if !before[name] {
			opened = append(opened, name)
		}
	}
	if len(opened) != 1 {
		t.Fatalf("the agent opened %d folders", len(opened))
	}
	return filepath.Join(workspaces, opened[0])
}

// What the app showed of agent from event from until its run settled with stop. Where the run's budget ends it, Dana
// leaves the question of what to do next.
func (self *userBot7Dana) settled(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent, from int, stop string) []*sidecar.HarnessEvent {
	t.Helper()
	// the longest prompt takes a thousand turns
	ctx, cancel := context.WithTimeout(ctx, 7*time.Minute)
	defer cancel()
	id, shown, asked := agent.Id().String(), []*sidecar.HarnessEvent{}, ""
	for {
		event := self.desk.events.await(ctx, t, agent.Name()+" to settle", &from, func(event *sidecar.HarnessEvent) bool { return event.Agent == id })
		shown = append(shown, event)
		switch event.Type {
		case sidecar.HarnessEventUiRequest:
			request := event.UiRequest()
			if request == nil || !strings.Contains(request.Title, " failed: ") {
				continue
			}
			if stop != sidecar.HarnessStopError || !strings.Contains(request.Title, string(sidecar.InferErrorInsufficientQuota)) ||
				!slices.Contains(request.Options, sidecar.HarnessFailureRaiseBudget) {
				t.Fatalf("%s stopped at %q: %s, %v", agent.Name(), request.Title, request.Message, request.Options)
			}
			asked = request.Message
			if err := self.desk.view.RespondUi(request.Id, `{"cancelled":true}`); err != nil {
				t.Fatalf("leave the question of the run's budget: %v", err)
			}
		case sidecar.HarnessEventAgentSettled:
			var ended, reason string
			if event.Decode("errorMessage", &reason); !event.Decode("stopReason", &ended) || ended != stop || (stop == sidecar.HarnessStopError) != (asked != "") {
				t.Fatalf("%s settled with %q (%s) and the question %q, want %q", agent.Name(), ended, reason, asked, stop)
			}
			if err := agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
			if t.Failed() {
				t.FailNow()
			}
			return shown
		}
	}
}

// Dana's prompt in the app, and all the app showed until the run settled.
func (self *userBot7Dana) prompt(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent, text string, stop string) []*sidecar.HarnessEvent {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, agent.Name()+" to be idle", func(context.Context) (bool, error) { return !agent.Running(), nil })
	from := self.desk.events.count()
	if err := self.desk.view.Prompt(agent.Id().String(), text); err != nil {
		t.Fatalf("prompt %s: %v", agent.Name(), err)
	}
	return self.settled(ctx, t, agent, from, stop)
}

// The meter the app draws from the event of a prompt's turn, whose text the model alone reads.
func userBot7ShownMeter(turn int, turnCap int) string {
	return fmt.Sprintf(`"promptTurn":%d,"turnCap":%d,`, turn, turnCap)
}

// The one line a turn of a prompt capped at turnCap ends with: counters and nothing the agent should do.
func userBot7MeterPattern(turnCap string, stallLimit int) *regexp.Regexp {
	return regexp.MustCompile(`^\[sidecar\] turn [0-9,]+ of ` + turnCap + ` \| context \S+ of \S+ \| in \S+ \(cached \S+, \d+%\) out \S+` +
		` \| (?:local, no charge|(?:<\$0\.01|\$\d+\.\d\d) \| budget left (?:<\$0\.01|\$\d+\.\d\d) \((?:run|day|month)\))` +
		fmt.Sprintf(` \| [^|]+(?: \| no progress \d+ of %d)?(?: \| waits [^|]+)? \| parallel \d+\.\d$`, stallLimit))
}

var (
	userBot7WeakMeter   = userBot7MeterPattern("1,000", 30)
	userBot7StrongMeter = userBot7MeterPattern("100", 10)
	// a weak run's own limit of turns without progress, under a strong run's cap
	userBot7UnbudgetedMeter = userBot7MeterPattern("100", 30)
)

// Holds the meters the app showed to what the model read at each turn's end and to what the calls used, from the turn
// at from on, and answers the count of meters so far. A run its budget or its cap ends has no request after its last turn.
func (self *userBot7Dana) checkMeters(t testing.TB, script *userBot7Script, events []*sidecar.HarnessEvent, from int, budget uint64) int {
	t.Helper()
	results, usages, toolTurns := script.read()
	window := uint64(userBot7Window)
	if script.window != 0 {
		window = script.window
	}
	pattern, turnCap := userBot7WeakMeter, 1000
	switch {
	case script.strong:
		pattern, turnCap = userBot7StrongMeter, 100
	case script.unbudgeted:
		pattern, turnCap = userBot7UnbudgetedMeter, 100
	}
	index := from
	for _, event := range events {
		meter := event.TurnMeter()
		if meter == nil {
			continue
		}
		if len(toolTurns) <= index {
			t.Fatalf("%s's app showed a meter past the %d turns that called tools", script.name, len(toolTurns))
		}
		text, call := meter.Text(), toolTurns[index]
		if !pattern.MatchString(text) {
			t.Fatalf("turn %d ends with %q", index+1, text)
		}
		if index < len(results) && (!strings.HasSuffix(results[index], "\n"+text) || strings.Count(results[index], "[sidecar] turn ") != 1) {
			t.Fatalf("the model read %q at the end of turn %d, and the app showed %q", results[index], index+1, text)
		}
		in, cached, out := uint64(0), uint64(0), uint64(0)
		for _, usage := range usages[:call+1] {
			in, cached, out = in+usage.InputTokens, cached+usage.CachedTokens, out+usage.OutputTokens
		}
		spent := self.cost(usages[:call+1])
		if meter.TurnCap != turnCap || meter.ContextTokens == nil || *meter.ContextTokens != usages[call].InputTokens || meter.ContextWindow != window ||
			meter.RunInputTokens != in || meter.RunCachedTokens != cached || meter.RunOutputTokens != out || meter.RunNanoUsd != spent {
			t.Fatalf("the meter of turn %d is %+v, and its calls used %d in, %d cached and %d out for %d nano-USD", index+1, meter, in, cached, out, spent)
		}
		switch {
		case !self.paid():
			if meter.BudgetLeft != nil || !strings.Contains(text, " | local, no charge | ") {
				t.Fatalf("a call of the laptop's own model shows %q", text)
			}
		case budget != 0:
			if meter.BudgetLeft == nil || meter.BudgetLeft.Period != "run" || meter.BudgetLeft.NanoUsd != budget-min(budget, spent) {
				t.Fatalf("turn %d has spent %d of %d nano-USD, and the meter leaves %+v", index+1, spent, budget, meter.BudgetLeft)
			}
		}
		index += 1
	}
	if index != len(toolTurns) {
		t.Fatalf("the app showed %d meters of %s's %d turns that called tools", index, script.name, len(toolTurns))
	}
	return index
}

// One entry of a run's signed session, as another device reads it.
type userBot7Entry struct {
	node  *sidecar.SessionReadNode
	entry *sidecar.HarnessPiEntry
}

// A run's signed session as reader's device reads it now, nil where it has not reached it.
func readUserBot7Session(ctx context.Context, reader *sidecar.SessionReader, vaultId, runId sidecar.Id) ([]*userBot7Entry, error) {
	view, err := reader.Open(ctx, vaultId, runId)
	if err != nil {
		if errors.Is(err, sidecar.ErrSessionRunUnknown) || errors.Is(err, sidecar.ErrGkmKeyMissing) || churnLoadTransient(err) != "" {
			return nil, nil
		}
		return nil, err
	}
	entries := []*userBot7Entry{}
	for _, node := range view.Nodes {
		if node.Body == nil {
			continue
		}
		if node.Invalid != nil {
			return nil, node.Invalid
		}
		if len(node.Body.GetSameAs()) != 0 {
			continue
		}
		item, err := sidecar.SessionItemRestore(node.Body.GetItem(), node.Body.GetParts(), node.PartBytes)
		if err != nil {
			return nil, err
		}
		entry := &sidecar.HarnessPiEntry{}
		if err := json.Unmarshal(item, entry); err != nil {
			return nil, err
		}
		entries = append(entries, &userBot7Entry{node: node, entry: entry})
	}
	return entries, nil
}

// The strength each of a session's model_change entries names.
func userBot7Strengths(entries []*userBot7Entry) []string {
	strengths := []string{}
	for _, each := range entries {
		if each.entry.Type() != sidecar.HarnessPiEntryModelChange {
			continue
		}
		var strength string
		json.Unmarshal(each.entry.Field("harnessStrength"), &strength)
		strengths = append(strengths, strength)
	}
	return strengths
}

// What a device of the person's that reads a run's signed session shows of it: the strength it started at, each message
// and the line each turn ended with.
func userBot7Transcript(entries []*userBot7Entry) string {
	lines := []string{"harness: " + strings.Join(userBot7Strengths(entries), ", ")}
	for _, each := range entries {
		message := each.entry.Message()
		if message == nil {
			continue
		}
		lines = append(lines, message.Text())
		if meter := message.TurnMeter(); meter != nil {
			lines = append(lines, meter.Text())
		}
	}
	return strings.Join(lines, "\n")
}
