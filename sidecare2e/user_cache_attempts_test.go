//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-13: calls that go together over a shared head warm it once, then fan out. Dana's agents run on a model inside
// verified hardware, where each instance keeps its own cache. The device's own Harness runs them in the enclave
// profile, its commands in this machine's /workspace, so three attempts at a task are three real checkouts and the
// judge reads three real diffs. The long head is Dana's own standing instructions, which every agent of hers carries.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	cache13Workspace = "/workspace"
	cache13File      = "running-order.txt"
	cache13PlanCall  = "call_plan"
	cache13WaitRow   = "K-140"
	cache13WaitOn    = "the first token for this shared prefix"
	// The specification's head, and the one of each other step: below and past the shortest worth a wait.
	cache13LongTokens   = 57_000
	cache13MiddleTokens = 16_000
	// How long the instance takes over an uncached head of 60,000 tokens, and what it reads a second.
	cache13Prefill     = 15 * time.Second
	cache13TokenSecond = 4_000
	// The measured 95th percentile of the middle head's band, under the longest wait, and of the long head's, past it.
	cache13MiddleP95 = 12 * time.Second
	cache13LongP95   = 45 * time.Second
	cache13WaitMax   = 30 * time.Second
	// An instance that sends nothing for this long.
	cache13Silence = 40 * time.Second
	// What a call takes on the wire, its admission included.
	cache13Slack = 8 * time.Second
	// The longest one step may take. A step that stands still is told while the world around it still runs.
	cache13StepTimeout = 100 * time.Second
	// how long Dana's laptop holds a run it has claimed, past every step of the case's clock
	cache13Claim = time.Hour
)

// The agents' container over one folder of this machine, which is its /workspace: the test's user can mount nothing, so
// each command is started with the folder's own path where it names the container's. The commands are real ones, each in
// a session of its own.
type cache13Container struct {
	directory string
	// The home of the container's own user, whose folder on this machine the test's user may not read.
	home string

	stateLock sync.Mutex
	// Each command and how it ended, for a failure's log.
	ran []string
}

var _ sidecar.HarnessContainer = (*cache13Container)(nil)

// The container holds a repository, which the Harness looks for where there is a plan.
func (self *cache13Container) Plan() *sidecar.EnclaveContainerPlan { return nil }

// Runs the command on this computer, with the container's workspace at the case's own folder.
func (self *cache13Container) Exec(_ context.Context, spec *sidecar.EnclaveContainerExec) (sidecar.EnclaveContainerProcess, error) {
	argv := slices.Clone(spec.Argv)
	for index := range argv {
		argv[index] = strings.ReplaceAll(argv[index], cache13Workspace, self.directory)
	}
	command := exec.Command(argv[0], argv[1:]...)
	command.Dir, command.Stdin, command.Stdout, command.Stderr = strings.ReplaceAll(spec.Dir, cache13Workspace, self.directory), spec.Stdin, spec.Stdout, spec.Stderr
	if command.Dir == "" {
		command.Dir = "/"
	}
	command.Env = append([]string{"PATH=" + os.Getenv("PATH")}, spec.Env...)
	command.Env = append(command.Env, "HOME="+self.home)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		self.note(spec, err.Error())
		return nil, err
	}
	return &cache13Process{command: command, ended: func(state string) { self.note(spec, state) }}, nil
}

// Notes how a command ended, for a failure's message.
func (self *cache13Container) note(spec *sidecar.EnclaveContainerExec, ended string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.ran = append(self.ran, fmt.Sprintf("%s: in %q %.300q", ended, spec.Dir, spec.Argv[len(spec.Argv)-1]))
}

// Writes what the agents ran to a failed test's log.
func (self *cache13Container) log(t testing.TB) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, line := range self.ran {
		t.Logf("the agents' container: %s", line)
	}
}

// A command under way, which tells how it ended.
type cache13Process struct {
	command *exec.Cmd
	ended   func(state string)
}

func (self *cache13Process) Pid() int { return self.command.Process.Pid }

// The exit code. A command that a signal ended has none, and is an error.
func (self *cache13Process) Wait() (int, error) {
	err := self.command.Wait()
	self.ended(fmt.Sprint(self.command.ProcessState))
	if state := self.command.ProcessState; state != nil && state.Exited() {
		return state.ExitCode(), nil
	}
	return 0, err
}

func (self *cache13Process) Signal(signal os.Signal) error {
	return syscall.Kill(-self.Pid(), signal.(syscall.Signal))
}
func (self *cache13Process) Terminate() error { return self.Signal(syscall.SIGTERM) }
func (self *cache13Process) Kill() error      { return self.Signal(syscall.SIGKILL) }

// One request as the instance opened it.
type cache13Request struct {
	Messages []struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCallId string          `json:"tool_call_id"`
	} `json:"messages"`
	Tools []json.RawMessage `json:"tools"`
}

// The text of the message at index, counted from the end where negative.
func (self *cache13Request) text(index int) string {
	if index < 0 {
		index += len(self.Messages)
	}
	text := ""
	if json.Unmarshal(self.Messages[index].Content, &text) == nil {
		return text
	}
	parts := []struct {
		Text string `json:"text"`
	}{}
	json.Unmarshal(self.Messages[index].Content, &parts)
	for _, part := range parts {
		text += part.Text
	}
	return text
}

// What was said since the model's last answer, and the id of the tool call it answers first beside the agent's plan, or
// none. An agent's answer may come as a message of its own behind the results.
func (self *cache13Request) since() (string, string) {
	from := len(self.Messages)
	for 0 < from && self.Messages[from-1].Role != "assistant" && self.Messages[from-1].Role != "system" {
		from--
	}
	texts, answers := []string{}, ""
	for index := from; index < len(self.Messages); index++ {
		texts = append(texts, self.text(index))
		if id := self.Messages[index].ToolCallId; answers == "" && id != cache13PlanCall {
			answers = id
		}
	}
	return strings.Join(texts, "\n"), answers
}

// What a request is of the case.
type cache13Kind string

const (
	cache13Attempt     cache13Kind = "an attempt's first call"
	cache13AttemptDone cache13Kind = "an attempt's last call"
	cache13Judge       cache13Kind = "the judge's call"
	cache13Result      cache13Kind = "the agent's result"
	cache13Launch      cache13Kind = "the agent's launch"
	cache13Launched    cache13Kind = "the agent's wait"
	cache13Child       cache13Kind = "a child's call"
	cache13Counted     cache13Kind = "the agent's count"
)

// One opened request, when it came by the case's clock, and what holds its answer.
type cache13Open struct {
	kind    cache13Kind
	at      time.Time
	body    []byte
	request *cache13Request
	stall   *computetest.ScriptedStall
}

var (
	cache13DiffPattern = regexp.MustCompile(`(?s)attempt (\d+)`)
	// Each attempt's own running order. The judge wants the one that names the hall and the hour.
	cache13Orders = []string{"Scene two, hall not decided yet.", "Scene two opens in the north hall at 19:30.", "Scene two."}
)

// The model of every agent here. It answers by the request alone, and holds the first call of a fan-out until the case
// releases it.
type cache13Model struct {
	t     testing.TB
	clock *cacheStackClock
	model string

	stateLock sync.Mutex
	opened    []*cache13Open
	holdNext  bool
	changed   *sidecar.MonitorValue[int]
}

// What the model says to one opened request, or nil where the case has no answer for it.
func (self *cache13Model) respond(asked *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
	request := &cache13Request{}
	if err := json.Unmarshal(asked.Body, request); err != nil || len(request.Messages) < 2 {
		return nil
	}
	turn := &computetest.FakeInferenceTurn{Usage: &computetest.FakeInferenceUsage{OutputTokens: 24}}
	opened := &cache13Open{at: self.clock.Now(), body: asked.Body, request: request}
	said, answers := request.since()
	call := func(id string, name string, args any) *computetest.ScriptedToolCall {
		encoded, err := json.Marshal(args)
		if err != nil {
			self.t.Error(err)
		}
		return &computetest.ScriptedToolCall{Id: id, Name: name, Arguments: string(encoded)}
	}
	// a strong agent plans before the first thing it changes or starts (section 35.6)
	plan := func(goal string) *computetest.ScriptedToolCall {
		return call(cache13PlanCall, sidecar.AgentToolWorkPlan, map[string]any{
			"goal": goal, "done": "The check passes.", "first_pass": []string{goal}, "deadline": "Within the hour",
		})
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch {
	case strings.HasPrefix(answers, "call_write_"):
		opened.kind, turn.Deltas = cache13AttemptDone, []string{"The running order is written in this checkout."}
	case strings.HasPrefix(answers, "call_child_"):
		opened.kind = cache13Launched
		turn.ToolCalls = []*computetest.ScriptedToolCall{call("call_wait_1", sidecar.HarnessToolAgentWait, map[string]any{
			"agents": self.children(request), "mode": "all",
		})}
	case strings.HasPrefix(answers, "call_wait_"):
		opened.kind, turn.Deltas = cache13Counted, []string{"Both halls are counted."}
	case strings.Contains(said, "Choose the best of these passing diffs"):
		opened.kind, turn.Deltas = cache13Judge, []string{cache13Verdict(said)}
	case strings.Contains(said, "passed the configured check"):
		opened.kind, turn.Deltas = cache13Result, []string{"The running order names the north hall at 19:30."}
	case strings.Contains(said, "Work only in the current isolated checkout"):
		opened.kind = cache13Attempt
		index := self.countWithLock(cache13Attempt)
		turn.ToolCalls = []*computetest.ScriptedToolCall{plan("Write the running order"), call(fmt.Sprintf("call_write_%d", index), "bash", map[string]any{
			"command": fmt.Sprintf("printf '%%s\\n' '%s' > %s", cache13Orders[index%len(cache13Orders)], cache13File),
		})}
	case strings.Contains(said, "Count the chairs in"):
		opened.kind, turn.Deltas = cache13Child, []string{"Forty chairs."}
	case strings.Contains(said, "Ask two helpers"):
		opened.kind = cache13Launch
		turn.ToolCalls = []*computetest.ScriptedToolCall{plan("Count the chairs of both halls")}
		for index, hall := range []string{"north", "south"} {
			turn.ToolCalls = append(turn.ToolCalls, call(fmt.Sprintf("call_child_%d", index+1), sidecar.HarnessToolAgentLaunch, map[string]any{
				"name": cache13ChildName(request, hall), "model": self.model, "tools": []string{"bash"},
				"instructions": fmt.Sprintf("Count the chairs in the %s hall.", hall),
				// a silent instance would have the call sent again elsewhere at the same bound (K-5), whose answer would
				// end the other child's wait first
				"hedge": sidecar.HarnessHedgeOff,
			}))
		}
	default:
		self.t.Errorf("the case has no answer for %.600q", said)
		self.changed.Update(func(count int) int { return count + 1 })
		return nil
	}
	if self.holdNext && (opened.kind == cache13Attempt || opened.kind == cache13Child) {
		self.holdNext = false
		opened.stall = computetest.NewScriptedStall(0)
		turn.Stall = opened.stall
	}
	self.opened = append(self.opened, opened)
	self.changed.Update(func(count int) int { return count + 1 })
	return turn
}

var cache13LaunchPattern = regexp.MustCompile(`Ask two helpers called ([a-z]+)`)

// A child's name, of the ones the agent's task gave them.
func cache13ChildName(request *cache13Request, hall string) string {
	for index := range request.Messages {
		if match := cache13LaunchPattern.FindStringSubmatch(request.text(index)); match != nil {
			return match[1] + "-" + hall
		}
	}
	return hall
}

func (self *cache13Model) children(request *cache13Request) []string {
	return []string{cache13ChildName(request, "north"), cache13ChildName(request, "south")}
}

// The number of the diff that names the hall and the hour, or none where no diff does.
func cache13Verdict(prompt string) string {
	at := strings.Index(prompt, "at 19:30")
	if at < 0 {
		return "none"
	}
	verdict := "none"
	for _, match := range cache13DiffPattern.FindAllStringSubmatchIndex(prompt[:at], -1) {
		verdict = prompt[match[2]:match[3]]
	}
	return verdict
}

// How many calls of a kind the model has open or had. The caller holds stateLock.
func (self *cache13Model) countWithLock(kind cache13Kind) int {
	count := 0
	for _, opened := range self.opened {
		if opened.kind == kind {
			count++
		}
	}
	return count
}

// Every opened request of kind from the from-th request on, in the order they came.
func (self *cache13Model) of(kind cache13Kind, from int) []*cache13Open {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.DeleteFunc(slices.Clone(self.opened[from:]), func(opened *cache13Open) bool { return opened.kind != kind })
}

// How many requests have been opened, with the first of the next fan-out to be held.
func (self *cache13Model) hold() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.holdNext = true
	return len(self.opened)
}

// Waits for count requests of kind from the from-th on.
func (self *cache13Model) await(ctx context.Context, kind cache13Kind, from int, count int) []*cache13Open {
	self.t.Helper()
	for {
		_, changed := self.changed.Get()
		if opened := self.of(kind, from); count <= len(opened) {
			return opened
		}
		if self.t.Failed() {
			self.t.Fatalf("the instances opened %d of %d of %s before the case failed", len(self.of(kind, from)), count, kind)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			self.t.Fatalf("the instances opened %d of %d of %s: %v", len(self.of(kind, from)), count, kind, ctx.Err())
		}
	}
}

// What Dana's app shows of the agents she has open.
type cache13Screen struct {
	// the name of each agent hers start
	spawned chan string

	stateLock sync.Mutex
	waits     []*sidecar.HarnessWaitRecord
	settled   map[string]int
	// Each event but a piece of an answer or a host's sample, for a failure's log.
	shown   []string
	changed *sidecar.MonitorValue[int]
}

// See sdk.SidecarHarnessListener.
func (self *cache13Screen) OnEvent(line string) {
	event := &sidecar.HarnessEvent{}
	if json.Unmarshal([]byte(line), event) != nil {
		return
	}
	caseCloseRunning.Load().Screens().Showed(cache21DeskLaptop, cache21DeskView, line)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if event.Type != sidecar.HarnessEventMessageUpdate && event.Type != sidecar.HarnessEventHosts {
			self.shown = append(self.shown, fmt.Sprintf("%.500s", line))
		}
		switch event.Type {
		case sidecar.HarnessEventWait:
			record := &sidecar.HarnessWaitRecord{}
			if event.Decode("wait", record) && record.Row == cache13WaitRow {
				self.waits = append(self.waits, record)
			}
		case sidecar.HarnessEventAgentSettled:
			self.settled[event.Agent]++
		case sidecar.HarnessEventAgentSpawned:
			name := ""
			event.Decode("name", &name)
			self.spawned <- name
		}
	}()
	self.changed.Update(func(count int) int { return count + 1 })
}

// The waits for a shared head shown from the from-th on, at phase.
func (self *cache13Screen) of(phase string, from int) []*sidecar.HarnessWaitRecord {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.DeleteFunc(slices.Clone(self.waits[from:]), func(record *sidecar.HarnessWaitRecord) bool { return record.Phase != phase })
}

// How many of the agents shown have ended a run.
func (self *cache13Screen) ended() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.settled)
}

// How many waits the screen has shown.
func (self *cache13Screen) count() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.waits)
}

// Waits for done to hold of what the screen shows.
func (self *cache13Screen) await(t testing.TB, ctx context.Context, what string, done func() bool) {
	t.Helper()
	for {
		_, changed := self.changed.Get()
		if done() {
			return
		}
		if t.Failed() {
			t.Fatalf("Dana's app did not show %s before the case failed", what)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("Dana's app did not show %s: %v", what, ctx.Err())
		}
	}
}

// Dana's desk: her device's Harness, her app on it, and the model behind both.
type cache13Case struct {
	t     testing.TB
	world *teeComputeWorld
	clock *cacheStackClock
	model *cache13Model
	// the folder that is the agents' /workspace
	workspace string
	caller    *directComputeCaller
	harness   *sidecar.Harness
	view      *sdk.SidecarHarness
	screen    *cache13Screen
	// her laptop's record, and her other device's
	record  *sidecar.SidecarRecord
	witness *sidecar.SidecarRecord
	// the calls charged so far
	booked int
}

// CACHE-13 on the stock runner: an agent's attempts side by side, each on the prompt they share.
func runUserCache13(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readCacheStackRun(t, "CACHE-13")
	closing := stock.close(t)
	executable := buildUserGatewayUr(t)
	base := &directFixtureClock{}
	clock := newCacheStackClock(base)
	workspace := makeCache13Workspace(t)
	container := &cache13Container{directory: workspace, home: t.TempDir()}
	settings := cache13WorldSettings(t, base, clock, container)
	runTeeComputeCase(t, settings, func(ctx context.Context, world *teeComputeWorld) {
		fixture := newCache13Case(ctx, world, clock, executable, workspace)
		defer func() {
			if world.t.Failed() {
				container.log(world.t)
				fixture.log()
			}
		}()
		writeCacheStanding(world.t, fixture.view, cache13LongTokens)
		fixture.step(ctx, fixture.checkAttempts)
		if stock.chaos {
			cutCacheBroker(ctx, world.directComputeWorld, func() int { return len(world.chutes.Calls()) }, fixture.caller, "the children's calls")
			stock.faults++
		}
		writeCacheStanding(world.t, fixture.view, 0)
		fixture.step(ctx, fixture.checkShortHead)
		writeCacheStanding(world.t, fixture.view, cache13MiddleTokens)
		fixture.step(ctx, func(ctx context.Context) { fixture.checkSlowInstance(ctx, "stage", cache13MiddleP95) })
		writeCacheStanding(world.t, fixture.view, cache13LongTokens)
		fixture.step(ctx, func(ctx context.Context) { fixture.checkSlowInstance(ctx, "foyer", cache13WaitMax) })
		fixture.checkNothingLeft(ctx, closing)
		stock.completed = true
		closing.finish(ctx, world.t)
	})
}

// The provider keeps prefixes on each instance, and the signed policy measured the model's attempts and first tokens.
func cache13WorldSettings(t testing.TB, base *directFixtureClock, clock *cacheStackClock, container *cache13Container) *teeComputeWorldSettings {
	t.Helper()
	settings := defaultTeeComputeWorldSettings()
	settings.Clock = base
	settings.ContextWindow, settings.MaxOutput = 131_072, 2_048
	settings.AccountMicroUsd, settings.FundingNanoUsd = 100_000_000, 50_000_000_000
	settings.Timeout = 5 * time.Minute
	settings.withInstanceCache()
	settings.PolicyModel = func(row *sidecar.ComputePolicyModel) {
		row.HarnessStrength, row.Measured, row.MeasuredOn = sidecar.HarnessStrengthStrong, true, "2026-12-01"
		row.Amplifiers.ParallelAttempts = 3
		row.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-01", FirstTokenP95: sidecar.InferEffortTimings{
			Off: sidecar.InferFirstTokenTimes{Under32K: cache13MiddleP95.Milliseconds(), Through128K: cache13LongP95.Milliseconds()},
		}}
	}
	settings.Direct = &directComputeExtension{device: func(device *sidecar.SidecarSettings) {
		device.Harness.SetClockForTest(clock)
		if err := device.Harness.SetContainerForTest(container); err != nil {
			t.Fatal(err)
		}
		// the clock passes a renewal's whole time limit in one step, and a run whose claim is not renewed ends at once (QD-2094)
		device.Harness.SessionClaimDuration, device.Harness.SessionClaimMaxDuration = cache13Claim, cache13Claim
		device.Harness.SessionClaimRenewAfter = cache13Claim / 2
		// the 60,000-token head is her standing instructions, which the config file holds
		device.ModelsKey.InstructionsMaxByteCount, device.ModelsKey.ConfigMaxByteCount = 1024*1024, 2*1024*1024
	}}
	return settings
}

// Opens Dana's device with the Harness in the container, her app on it, and a second device that reads the record as
// its witness.
func newCache13Case(ctx context.Context, world *teeComputeWorld, clock *cacheStackClock, executable string, workspace string) *cache13Case {
	t := world.t
	t.Helper()
	callers := world.addTeeCallers(ctx, "dana-fan-out", 2)
	caller := callers[0]
	record, _ := world.bindRecords(callers)
	witness, err := callers[1].device.Sidecar().Record()
	if err := errors.Join(err, record.PrepareDirectWrites(ctx), caller.InstallOnDevice()); err != nil {
		t.Fatal(err)
	}
	running := caller.device.Sidecar()
	harness, err := running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	// one count of both, so a wait on the app also hears of a request the case has no answer for
	changed := sidecar.NewMonitorValue(0)
	fixture := &cache13Case{t: t, world: world, clock: clock, workspace: workspace, caller: caller, harness: harness, record: record, witness: witness,
		model:  &cache13Model{t: t, clock: clock, model: teeWorldModel, changed: changed},
		screen: &cache13Screen{spawned: make(chan string, 64), settled: map[string]int{}, changed: changed}}
	answerTeeCalls(t, world.chutes, fixture.model.respond)
	fixture.view = openCacheStackHarness(t, ctx, executable, running, caller.Router)
	listener := fixture.view.AddListener(fixture.screen)
	t.Cleanup(listener.Close)
	// a reviewer's calls would come on top of the step whose input the case counts
	turnOffCacheReviews(t, fixture.view)
	return fixture
}

// Runs one step under a bound of its own, so that one that stands still names what it waited for.
func (self *cache13Case) step(ctx context.Context, check func(ctx context.Context)) {
	self.t.Helper()
	bounded, cancel := context.WithTimeout(ctx, cache13StepTimeout)
	defer cancel()
	check(bounded)
}

// Writes to a failed test's log what the model was asked and what Dana's app showed last.
func (self *cache13Case) log() {
	func() {
		self.model.stateLock.Lock()
		defer self.model.stateLock.Unlock()
		for _, opened := range self.model.opened {
			said, _ := opened.request.since()
			self.t.Logf("%s asked: %s, since the answer before %.900q", opened.at.Format(time.TimeOnly), opened.kind, said[max(0, len(said)-900):])
		}
	}()
	func() {
		self.screen.stateLock.Lock()
		defer self.screen.stateLock.Unlock()
		for _, line := range self.screen.shown[max(0, len(self.screen.shown)-80):] {
			self.t.Logf("Dana's app: %s", line)
		}
	}()
}

// A folder with a clean checkout and the check the attempts are held to, by its physical path.
func makeCache13Workspace(t testing.TB) string {
	t.Helper()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "check.sh"), []byte("grep -q 'Scene two' "+cache13File+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "check.sh"}, {"-c", "user.name=Dana", "-c", "user.email=dana@rehearsal.example", "commit", "-q", "-m", "Check the running order"}} {
		command := exec.Command("git", args...)
		command.Dir = directory
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	return directory
}

// A new agent of Dana's, open in her app.
func (self *cache13Case) agent(ctx context.Context, name string) sidecar.HarnessAgent {
	self.t.Helper()
	agent, err := self.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
		Name: name, Model: teeWorldModel, Test: "sh ./check.sh", Tools: []string{"bash", sidecar.AgentToolWorkPlan, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait},
		Budget: &sidecar.HarnessBudget{Id: sidecar.NewId(), RunNanoUsd: 5_000_000_000},
	})
	if err != nil {
		self.t.Fatal(err)
	}
	if id, err := self.view.NewAgent(fmt.Sprintf(`{"name":%q}`, name)); err != nil || id != agent.Id().String() {
		self.t.Fatalf("the app did not open %s: %q, %v", name, id, err)
	}
	return agent
}

// The names of the count agents Dana's agent starts next, as her app shows them.
func (self *cache13Case) children(ctx context.Context, count int) []string {
	self.t.Helper()
	names := []string{}
	for range count {
		select {
		case name := <-self.screen.spawned:
			names = append(names, name)
		case <-ctx.Done():
			self.t.Fatalf("the app shows %d of the %d agents Dana's agent started: %v", len(names), count, ctx.Err())
		}
	}
	return names
}

// Opens the count agents Dana's agent starts next in her app, which shows each from its start.
func (self *cache13Case) openChildren(ctx context.Context, count int) {
	self.t.Helper()
	for _, name := range self.children(ctx, count) {
		if _, err := self.view.NewAgent(fmt.Sprintf(`{"name":%q}`, name)); err != nil {
			self.t.Fatalf("open %q in the app: %v", name, err)
		}
	}
}

// Waits for agent's run to end on Dana's screen, then for the agent.
func (self *cache13Case) settle(ctx context.Context, agent sidecar.HarnessAgent) {
	self.t.Helper()
	id := agent.Id().String()
	self.screen.await(self.t, ctx, agent.Name()+"'s answer", func() bool {
		self.screen.stateLock.Lock()
		defer self.screen.stateLock.Unlock()
		return 0 < self.screen.settled[id]
	})
	if err := agent.WaitForIdle(ctx); err != nil {
		self.t.Fatal(err)
	}
}

// The provider's own account of an opened request, once it was answered.
func (self *cache13Case) call(opened *cache13Open) *computetest.FakeTeeCall {
	self.t.Helper()
	for _, call := range self.world.chutes.Calls() {
		if bytes.Equal(call.Body, opened.body) {
			if call.Err != nil || call.Usage == nil {
				self.t.Fatalf("%s was not answered: %v", opened.kind, call.Err)
			}
			return call
		}
	}
	self.t.Fatalf("the provider holds no call of %s", opened.kind)
	return nil
}

// Every wait shown is the shared head's, by its cause.
func (self *cache13Case) checkWaits(name string, records []*sidecar.HarnessWaitRecord) {
	self.t.Helper()
	for _, record := range records {
		if record.Cause != sidecar.HarnessWaitDevice || record.On != cache13WaitOn || record.Holds != sidecar.HarnessWaitHoldsCall ||
			record.RunId == (sidecar.Id{}) || record.Deadline.IsZero() {
			self.t.Fatalf("%s shows the wait as %+v", name, record)
		}
	}
}

// Three attempts over the long head, then the judge.
func (self *cache13Case) checkAttempts(ctx context.Context) {
	t := self.t
	t.Helper()
	agent := self.agent(ctx, "running-order")
	from, shown := self.model.hold(), self.screen.count()
	if err := self.view.Prompt(agent.Id().String(), "Write the running order of scene two into "+cache13File+"."); err != nil {
		t.Fatal(err)
	}
	first := self.model.await(ctx, cache13Attempt, from, 1)[0]
	waitUserBot5Stall(ctx, t, first.stall, "the first attempt")
	self.openChildren(ctx, 3)
	self.screen.await(t, ctx, "the two waiting attempts", func() bool { return 2 <= len(self.screen.of(sidecar.HarnessWaitPhaseStart, shown)) })
	started := self.screen.of(sidecar.HarnessWaitPhaseStart, shown)
	self.checkWaits("Dana's app", started)
	if len(started) != 2 || started[0].RunId == started[1].RunId {
		t.Fatalf("%d attempts wait for the first, want the other two", len(started))
	}
	self.clock.Advance(cache13Prefill)
	if count := len(self.model.of(cache13Attempt, from)); count != 1 {
		t.Fatalf("%d attempts reached the provider before the first one's first token", count)
	}
	token := self.clock.Now()
	first.stall.Release()
	self.settle(ctx, agent)

	attempts := self.model.of(cache13Attempt, from)
	if len(attempts) != 3 || len(self.model.of(cache13AttemptDone, from)) != 3 {
		t.Fatalf("%d attempts were made, want 3", len(attempts))
	}
	self.checkWarmed(ctx, attempts, token)
	for _, ended := range self.screen.of(sidecar.HarnessWaitPhaseEnd, shown)[:2] {
		if ended.Ended != sidecar.HarnessWaitDone || time.Duration(ended.DurationMs)*time.Millisecond < cache13Prefill {
			t.Fatalf("a waiting attempt's wait ended %q after %d ms", ended.Ended, ended.DurationMs)
		}
	}
	judges := self.model.of(cache13Judge, from)
	if len(judges) != 1 {
		t.Fatalf("the judge was asked %d times, want once", len(judges))
	}
	for _, order := range cache13Orders {
		if !strings.Contains(judges[0].request.text(-1), "+"+order+"\n") {
			t.Fatalf("the judge did not read the attempt %q", order)
		}
	}
	if written, err := os.ReadFile(filepath.Join(self.workspace, cache13File)); err != nil || string(written) != cache13Orders[1]+"\n" {
		t.Fatalf("the workspace holds %q, %v, want the attempt the judge chose", written, err)
	}
}

// The other attempts went on the first one's token, to its instance, and read the head it wrote.
func (self *cache13Case) checkWarmed(ctx context.Context, attempts []*cache13Open, token time.Time) {
	t := self.t
	t.Helper()
	warm := self.call(attempts[0])
	head := warm.Usage.InputTokens
	if warm.Usage.CachedInputTokens != 0 || head < 58_500 || 62_500 < head {
		t.Fatalf("the first attempt read %d cached of %d tokens, want a cold head of about 60,000", warm.Usage.CachedInputTokens, head)
	}
	self.book(ctx)
	worth, cold := self.inputWorth(ctx, warm), float64(3*head)
	for index, attempt := range attempts[1:] {
		call := self.call(attempt)
		if attempt.at.Before(token) || call.InstanceId != warm.InstanceId {
			t.Fatalf("attempt %d went %s after the first token, to instance %s and not %s", index+2, attempt.at.Sub(token), call.InstanceId, warm.InstanceId)
		}
		fresh := call.Usage.InputTokens - call.Usage.CachedInputTokens
		if call.Usage.CachedInputTokens < head*95/100 {
			t.Fatalf("attempt %d read %d cached of %d tokens, want the head from the first one's cache", index+2, call.Usage.CachedInputTokens, call.Usage.InputTokens)
		}
		soon := attempt.at.Sub(token) + time.Duration(fresh)*time.Second/cache13TokenSecond
		if cache13Slack < soon {
			t.Fatalf("attempt %d's first token comes %s after the first one's", index+2, soon)
		}
		worth += self.inputWorth(ctx, call)
	}
	if worth < 70_000 || 76_000 < worth || cold < 175_000 {
		t.Fatalf("the step's input was charged as %.0f tokens of %.0f sent, want about 72,000 of 180,000", worth, cold)
	}
	t.Logf("three attempts sent %.0f tokens of input and were charged for %.0f", cold, worth)
}

// Two children over the short head go at once: the second is served while the first still waits for its answer.
func (self *cache13Case) checkShortHead(ctx context.Context) {
	t := self.t
	t.Helper()
	agent := self.agent(ctx, "short-count")
	from := self.model.hold()
	if err := self.view.Prompt(agent.Id().String(), "Ask two helpers called short to count the chairs."); err != nil {
		t.Fatal(err)
	}
	children := self.model.await(ctx, cache13Child, from, 2)
	waitUserBot5Stall(ctx, t, children[0].stall, "the first child")
	self.children(ctx, 2)
	children[0].stall.Release()
	self.settle(ctx, agent)
	for index, child := range children {
		// the whole request bounds its head
		if tokens := self.call(child).Usage.InputTokens; tokens < 1_000 || 3_000 < tokens {
			t.Fatalf("child %d sent %d tokens, want a head of about 2,000", index+1, tokens)
		}
	}
}

// Two children on an instance that sends nothing for 40 seconds: the second waits for the bound and no longer, then
// goes, and has its answer while the first still has none. What it reads from the cache is its parent's head, whose
// tools a child names in its parent's order for that (Q-CACHE-4).
func (self *cache13Case) checkSlowInstance(ctx context.Context, name string, bound time.Duration) {
	t := self.t
	t.Helper()
	agent := self.agent(ctx, name+"-count")
	from, shown, ended := self.model.hold(), self.screen.count(), self.screen.ended()
	if err := self.view.Prompt(agent.Id().String(), "Ask two helpers called "+name+" to count the chairs."); err != nil {
		t.Fatal(err)
	}
	first := self.model.await(ctx, cache13Child, from, 1)[0]
	waitUserBot5Stall(ctx, t, first.stall, "the slow instance")
	self.openChildren(ctx, 2)
	self.screen.await(t, ctx, "the waiting child", func() bool { return 0 < len(self.screen.of(sidecar.HarnessWaitPhaseStart, shown)) })
	started := self.screen.of(sidecar.HarnessWaitPhaseStart, shown)
	self.checkWaits(name, started)
	deadline := started[0].Deadline
	if limit := deadline.Sub(first.at); len(started) != 1 || bound < limit || limit < bound-cache13Slack {
		t.Fatalf("%d children wait, until %s after the first call, want one until %s", len(started), limit, bound)
	}
	// the app is told of the wait just before the wait sets its timer
	for {
		held, set := self.clock.between(deadline, deadline)
		if 0 < len(held) {
			break
		}
		select {
		case <-set:
		case <-ctx.Done():
			t.Fatalf("the waiting child set no timer for its bound: %v", ctx.Err())
		}
	}
	self.clock.AdvanceTo(deadline.Add(-time.Second))
	if held, _ := self.clock.between(deadline, deadline); len(held) != 1 || len(self.model.of(cache13Child, from)) != 1 {
		t.Fatalf("%s before its bound the child waits on %d timers with %d calls sent", deadline.Sub(self.clock.Now()), len(held), len(self.model.of(cache13Child, from)))
	}
	self.clock.AdvanceTo(deadline)
	second := self.model.await(ctx, cache13Child, from, 2)[1]
	if late := second.at.Sub(deadline); late < 0 || cache13Slack < late {
		t.Fatalf("the waiting child went %s after its bound", late)
	}
	self.screen.await(t, ctx, "the late child's answer", func() bool { return ended < self.screen.ended() })
	if count := self.screen.ended() - ended; count != 1 {
		t.Fatalf("%d agents have ended while the instance is silent, want the late child alone", count)
	}
	self.clock.AdvanceTo(first.at.Add(cache13Silence))
	first.stall.Release()
	self.settle(ctx, agent)
	if calls := self.model.of(cache13Child, from); len(calls) != 2 {
		t.Errorf("two children made %d calls", len(calls))
	}
	if waits := self.screen.of(sidecar.HarnessWaitPhaseEnd, shown); len(waits) != 1 || waits[0].Ended != sidecar.HarnessWaitDeadline {
		t.Errorf("the app shows %d ended waits, want one that met its bound", len(waits))
	}
}

// Books each call the provider served since the last book, one charge for each.
func (self *cache13Case) book(ctx context.Context) {
	self.t.Helper()
	calls := len(self.world.chutes.Calls())
	self.world.book(ctx, self.caller.device.Sidecar().Identity().NetworkId, calls-self.booked)
	self.booked = calls
}

// The part of call's charge that is its input, in tokens at the full price.
func (self *cache13Case) inputWorth(ctx context.Context, call *computetest.FakeTeeCall) float64 {
	t := self.t
	t.Helper()
	charge := func() int64 {
		charges, err := self.world.client(self.caller.device).Charges(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range charges.Charges {
			record, err := self.world.chutes.Records().ByRequestId(row.Charge.ChargeId.Bytes())
			if err == nil && record.ProviderRequestId == call.InvocationId {
				return row.Charge.AmountNanoUsd
			}
		}
		t.Fatalf("Dana sees no charge for the provider's call %s", call.InvocationId)
		return 0
	}()
	input := charge - int64(call.Usage.OutputTokens)*self.world.teeSettings.OutputMicroUsdPerMillion/1000
	return float64(input) * 1000 / float64(self.world.teeSettings.InputMicroUsdPerMillion)
}

// Every call is charged once at the listed prices, nothing stays held, no checkout is left, Dana's other device reads
// every call, and neither the broker's log nor what crossed it holds a word of the case.
func (self *cache13Case) checkNothingLeft(ctx context.Context, closing *caseClose) {
	t, world := self.t, self.world
	t.Helper()
	calls := world.chutes.Calls()
	self.book(ctx)
	world.heldDirect(ctx, self.caller, 0)
	prices := &cacheStackSettings{
		InputPrice: world.teeSettings.InputMicroUsdPerMillion, ReadPrice: world.teeSettings.CachedInputMicroUsdPerMillion,
		OutputPrice: world.teeSettings.OutputMicroUsdPerMillion, FundingNanoUsd: world.teeSettings.FundingNanoUsd,
	}
	checkCacheStackMoney(t, ctx, world.client(self.caller.device), prices, cacheTeeUsages(t, world))
	showCacheStackRecord(t, ctx, self.record, self.witness, len(calls))
	if left, err := filepath.Glob("/tmp/ur-attempt-*"); err != nil || len(left) != 0 {
		t.Errorf("the attempts left %v, %v", left, err)
	}
	private := map[string]string{"the handbook": "Dana's rehearsal handbook", "an attempt": cache13Orders[1], "a child's task": "Count the chairs in"}
	plantUserCache(closing, closing.currentCapture(), private, nil)
	closing.Screens().Says(cache21DeskLaptop, cache21DeskView, "The running order names the north hall at 19:30.", "Both halls are counted.")
	closing.Screens().Says(cacheStackOther, cacheStackRecorded, private["an attempt"], private["a child's task"])
	for name, text := range private {
		world.serviceLog.Forbid(name, []byte(text))
		for _, call := range calls {
			if bytes.Contains(call.Envelope, []byte(text)) || bytes.Contains(call.Sent, []byte(text)) {
				t.Errorf("%s crossed the broker in the clear", name)
			}
		}
	}
	if findings := world.serviceLog.Scan(); len(findings) != 0 {
		t.Errorf("the broker's log holds a call's content: %v", findings)
	}
	if len(world.chutes.PlainRequests()) != 0 || len(world.provider.Calls()) != 0 {
		t.Error("a call left the verified path")
	}
}
