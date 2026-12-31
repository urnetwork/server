//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-15: what a pause does to a run's cached head. Dana's agents run on a model that keeps a head for five minutes,
// or for an hour at a higher write price, and stop for her, for a build and for her approval. They run on her laptop's own
// Harness, with a stand-in for the agents' container that runs their commands here, and those that ask for her approval on
// her phone's. Her app opens and drives them. The case moves one clock, which the provider's cache, the broker, the router
// and each Harness all read, and holds each pause to what the provider received and billed: a longer lifetime where the
// run's own gaps pay for it, a renewal where the build's own estimate or the policy's prior does, and otherwise one
// rewrite. A model inside verified hardware, whose cache takes neither, is asked for neither.
package sidecare2e

import (
	"bytes"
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
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	cache15Bash = "bash"
	// The shared instructions every agent of Dana's reads, which only she may change.
	cache15Path = "AGENTS.md"
	cache15Text = "# Running order\nScene two opens in the north hall.\n"
	// Her standing instructions, past the smallest head a wait is worth holding for.
	cache15HeadTokens = 7_000
	// How the Harness's own message of an ended job opens. It comes beside the answer job_wait gave.
	cache15Notice = "Job result"
	// The prior every pause of these runs starts from: a person answers within 8 minutes nine times in ten.
	cache15PriorReturns = 9
	cache15PriorCount   = 10
	// With reads at 0.1 of the input's price and writes at 1.25, the most renewals that cost less than a rewrite.
	cache15PingBound = 11
	// When a renewal of an unknown wait goes out, ahead of the head's end.
	cache15PingAfter = 270 * time.Second
	// What the agent's plan says of the 25-minute build, a minute more than it takes, and when each of the five renewals
	// that keep the head so long goes out: as few as leave no gap of the head's life, evenly.
	cache15BuildEstimate = 26
	cache15BuildEvery    = cache15BuildEstimate * time.Minute / 6
	// What the calls around a wait may take on the wire.
	cache15Slack = 25 * time.Second
	// How the clock moves over a wait nobody renews. A renewal timed there shows in the clock's own count of them,
	// whether or not a step this long let it go out before the head's end.
	cache15Step = 4 * time.Minute
	// How many of an agent's last events a failure shows.
	cache15ToldCount = 24
)

// A build of the agents': a command that prints one line once the case ends it.
type cache15Build struct {
	path string
	file *os.File
}

// A new build. The pipe is open both ways, so neither side ever waits for the other to open it.
func newCache15Build(t testing.TB, name string) *cache15Build {
	t.Helper()
	build := &cache15Build{path: filepath.Join(t.TempDir(), name)}
	if err := syscall.Mkfifo(build.path, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(build.path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	build.file = file
	return build
}

// Ends the build's output, which the run waits for.
func (self *cache15Build) finish(t testing.TB) {
	t.Helper()
	if _, err := self.file.WriteString("The programme built.\n"); err != nil {
		t.Fatal(err)
	}
}

// One message of a request, as the scripted model reads it.
type cache15Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// What a prompt cache reads of a request, in the order it is cached.
type cache15Request struct {
	System   json.RawMessage  `json:"system"`
	Tools    json.RawMessage  `json:"tools"`
	Messages []cache15Message `json:"messages"`
}

var (
	cache15JobPattern     = regexp.MustCompile(`"job":"([^"]+)"`)
	cache15BuildPattern   = regexp.MustCompile(`Start the (\d+)-minute build with head -n 1 (/[\w/.-]+)`)
	cache15PublishPattern = regexp.MustCompile(`Publish the running order in ([0-9a-f-]{36})`)
)

// The model of every agent here, and the answers it was asked to take its time over.
type cache15Model struct {
	t testing.TB
	// Each slow answer's hold, in the order asked.
	slow chan *computetest.ScriptedStall
}

// What a Chat Completions request says since the model's last answer, as a Messages request carries it: one message of
// the user's, a tool's answer a block of it like the words beside it.
func cache15ChatMessage(body []byte) *cache15Message {
	request := &cache11ChatBody{}
	if json.Unmarshal(body, request) != nil || len(request.Messages) == 0 {
		return nil
	}
	blocks := []map[string]any{}
	for at := len(request.Messages) - 1; 0 <= at && request.Messages[at].Role != "assistant" && request.Messages[at].Role != "system"; at-- {
		message := request.Messages[at]
		if message.Role == "tool" {
			blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": message.ToolCallId, "content": message.Content})
			continue
		}
		parts, text := []map[string]any{}, ""
		if json.Unmarshal(message.Content, &text) == nil {
			parts = append(parts, map[string]any{"type": "text", "text": text})
		} else if json.Unmarshal(message.Content, &parts) != nil {
			return nil
		}
		slices.Reverse(parts)
		blocks = append(blocks, parts...)
	}
	slices.Reverse(blocks)
	content, err := json.Marshal(blocks)
	if err != nil {
		return nil
	}
	return &cache15Message{Role: "user", Content: content}
}

// What the model says next. A request the case has no answer for fails it by name: the provider would refuse the call, and
// the run would only end early.
func (self *cache15Model) respond(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
	turn, said := self.next(call)
	if turn == nil {
		self.t.Errorf("the model has no answer for %.900q", said)
	}
	return turn
}

// What a Messages request says since the model's last answer, as one message of the user's. The Harness may put a word of
// its own, such as how the run's time stands, in a message behind the one that matters.
func cache15Since(messages []cache15Message) *cache15Message {
	from := len(messages)
	for 0 < from && messages[from-1].Role != "assistant" {
		from--
	}
	blocks := []json.RawMessage{}
	for _, message := range messages[from:] {
		parts, text := []json.RawMessage{}, ""
		if json.Unmarshal(message.Content, &parts) == nil {
			blocks = append(blocks, parts...)
			continue
		}
		if json.Unmarshal(message.Content, &text) != nil {
			return nil
		}
		block, err := json.Marshal(map[string]any{"type": "text", "text": text})
		if err != nil {
			return nil
		}
		blocks = append(blocks, block)
	}
	content, err := json.Marshal(blocks)
	if err != nil || len(blocks) == 0 {
		return nil
	}
	return &cache15Message{Role: "user", Content: content}
}

// The answer by what the request says since the last one alone, and what that is.
func (self *cache15Model) next(call *computetest.FakeInferenceCall) (*computetest.FakeInferenceTurn, string) {
	message := (*cache15Message)(nil)
	if call.Api == sidecar.InferApiChatCompletions {
		message = cache15ChatMessage(call.Body)
	} else if request := (&cache15Request{}); json.Unmarshal(call.Body, request) == nil {
		message = cache15Since(request.Messages)
	}
	blocks := []*cache11Content{}
	if message == nil || json.Unmarshal(message.Content, &blocks) != nil {
		return nil, string(call.Body)
	}
	said := string(message.Content)
	answer := func(text string) *computetest.FakeInferenceTurn {
		return &computetest.FakeInferenceTurn{Deltas: []string{text}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 8}}
	}
	use := func(id, name, args string) *computetest.FakeInferenceTurn {
		return &computetest.FakeInferenceTurn{Deltas: []string{"One moment."}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 24},
			ToolCalls: []*computetest.ScriptedToolCall{{Id: id, Name: name, Arguments: args}}}
	}
	// a strong agent plans before the first thing it changes or starts (section 35.6)
	planned := func(goal string, steps string, turn *computetest.FakeInferenceTurn) *computetest.FakeInferenceTurn {
		plan := &computetest.ScriptedToolCall{Id: "toolu_plan_1", Name: sidecar.AgentToolWorkPlan, Arguments: fmt.Sprintf(
			`{"goal":%q,"done":"It is there.","first_pass":[%q],"deadline":"Dana set none","steps":[%s]}`, goal, goal, steps)}
		turn.ToolCalls = append([]*computetest.ScriptedToolCall{plan}, turn.ToolCalls...)
		return turn
	}
	for _, block := range blocks {
		if block.Type != "tool_result" {
			continue
		}
		result := strings.ReplaceAll(string(block.Content), `\"`, `"`)
		switch name, minutes, _ := strings.Cut(strings.TrimPrefix(block.ToolUseId, "toolu_"), "_"); name {
		case "plan":
			continue
		case "build":
			job := cache15JobPattern.FindStringSubmatch(result)
			if job == nil {
				return nil, said
			}
			if minutes != "25" {
				// longer than any wait may take: the turn ends, and the build's end starts the next
				return answer("The build runs, and I go on once it ends."), said
			}
			// as long as the release lets one wait last
			turn := use("toolu_wait_"+minutes, sidecar.HarnessToolJobWait,
				fmt.Sprintf(`{"ids":[%q],"mode":"all","timeout_ms":%d}`, job[1], (30*time.Minute).Milliseconds()))
			// the answer that starts the wait takes a while, which the head's life runs through
			turn.Stall = self.stall()
			return turn, said
		case "wait":
			if !strings.Contains(result, "The programme built.") {
				return nil, said
			}
			return answer("The programme is ready."), said
		case "publish":
			return answer("I asked for your approval, and will go on once you decide."), said
		}
		return nil, said
	}
	if build := cache15BuildPattern.FindStringSubmatch(said); build != nil {
		estimate := build[1]
		if estimate == "25" {
			estimate = fmt.Sprint(cache15BuildEstimate)
		}
		return planned("Build the programme", fmt.Sprintf(`{"id":"build","title":"Build the programme","state":"doing","estimate":%s}`, estimate),
			use("toolu_build_"+build[1], cache15Bash, fmt.Sprintf(`{"command":"head -n 1 %s","timeout_s":14400,"background":true}`, build[2]))), said
	}
	if publish := cache15PublishPattern.FindStringSubmatch(said); publish != nil {
		return planned("Publish the running order", `{"id":"publish","title":"Publish it","state":"doing"}`,
			use("toolu_publish_1", sidecar.HarnessToolEvsWrite, fmt.Sprintf(`{"repo":%q,"path":%q,"content":%q,"base_version":0}`, publish[1], cache15Path, cache15Text))), said
	}
	switch {
	case len(blocks) == 1 && blocks[0].Text == ".":
		return &computetest.FakeInferenceTurn{Deltas: []string{"."}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 1}}, said
	case strings.Contains(said, "Your call toolu_publish_1"):
		return answer("The running order is published."), said
	case strings.Contains(said, "Think it through"):
		turn := answer("I have thought about it.")
		turn.Stall = self.stall()
		return turn, said
	case strings.Contains(said, "Note scene"), strings.Contains(said, cache15Notice):
		return answer("Noted."), said
	}
	return nil, said
}

// Holds the model's next answer until the case releases it.
func (self *cache15Model) stall() *computetest.ScriptedStall {
	stall := computetest.NewScriptedStall(0)
	self.slow <- stall
	return stall
}

// One agent and how each of its runs ended: the Harness's reason, and what its model's last failed answer said.
type cache15Agent struct {
	sidecar.HarnessAgent
	stops chan string

	stateLock sync.Mutex
	// The last events of its jobs, waits and runs, each with its time on the case's clock, for a failure's log.
	told []string
}

// Keeps event for a failure's log.
func (self *cache15Agent) keep(at time.Time, event *sidecar.HarnessEvent) {
	encoded, err := event.Json()
	if err != nil {
		encoded = []byte(err.Error())
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.told = append(self.told[max(0, len(self.told)-cache15ToldCount+1):], fmt.Sprintf("%s %.500s", at.Format(time.TimeOnly), encoded))
}

// What the agent last told, one event a line.
func (self *cache15Agent) last() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return strings.Join(self.told, "\n")
}

// A run that ended with no error reads as this.
const cache15Ended = sidecar.HarnessStopEnded + ": "

// Dana's app on her device's own Harness, which waits on the case's clock, and the calls her agents made.
type cache15Case struct {
	t       testing.TB
	world   *cacheStackWorld
	stock   *cacheStackRun
	clock   *cacheStackClock
	model   *cache15Model
	dana    *directComputeCaller
	record  *sidecar.SidecarRecord
	gate    *sidecar.ApprovalGate
	harness *sidecar.Harness
	view    *sdk.SidecarHarness
	// Whether agents on this device have a container to run commands in. Her phone has none, and its app starts its own.
	commands bool
	// Whether Dana's "Longer cache where it pays" is Off, as CACHE-16 makes these runs again: no request then buys a
	// longer lifetime and no wait is renewed, so each head that lapsed is written once more.
	off bool
}

// CACHE-15 on the stock runner: each pause of Dana's agents, held to what the provider received and billed.
func runUserCache15(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readCacheStackRun(t, "CACHE-15")
	closing := stock.close(t)
	executable := buildUserGatewayUr(t)
	container := &cache13Container{directory: makeCache13Workspace(t), home: t.TempDir()}
	settings := defaultCacheStackSettings()
	settings.Tee = true
	settings.Priors = []sidecar.ComputePolicyCachePrior{{TaskType: string(sidecar.PickerBuild), Observations: cache15PriorCount, WaitReturns: cache15PriorReturns}}
	settings.PolicyLifetime = 48 * time.Hour
	// a call that never comes is told here, while the run can still say so
	settings.StepTimeout = 6 * time.Minute
	settings.HarnessClock = true
	settings.Device = func(_ *cacheStackWorld, device *sidecar.SidecarSettings) {
		// a copy, since her devices start from the same settings
		harness := *device.Harness
		device.Harness = &harness
		// the clock moves by minutes at once, and an open run's session would lapse as on a device left asleep
		harness.SessionClaimDuration, harness.SessionClaimMaxDuration, harness.SessionClaimRenewAfter = 24*time.Hour, 24*time.Hour, 12*time.Hour
		harness.RetryCount = 1
		device.ModelsKey.InstructionsMaxByteCount, device.ModelsKey.ConfigMaxByteCount = 1024*1024, 2*1024*1024
	}
	settings.Laptop = func(device *sidecar.SidecarSettings) {
		if err := device.Harness.SetContainerForTest(container); err != nil {
			t.Error(err)
		}
	}
	model := &cache15Model{t: t, slow: make(chan *computetest.ScriptedStall, 1)}
	runCacheStackCase(t, settings, model.respond, func(ctx context.Context, world *cacheStackWorld) {
		defer func() {
			if world.t.Failed() {
				container.log(world.t)
			}
		}()
		callers, records := world.addDana(ctx, "dana-cache-pauses", 2)
		fixture := newCache15Case(ctx, world, stock, model, executable, callers, records)
		phone := fixture.onPhone(ctx, callers[1], records[1])
		for device, view := range map[string]*sdk.SidecarHarness{cache21DeskLaptop: fixture.view, cacheStackPhone: phone.view} {
			listener := view.AddListener(&cacheStackScreen{device: device})
			defer listener.Close()
		}
		fixture.checkTee(ctx)
		phone.checkApprovals(ctx, callers[0], records[0])
		fixture.checkBuilds(ctx)
		fixture.checkGaps(ctx)
		networkId := fixture.dana.device.Sidecar().Identity().NetworkId
		calls := world.provider.Calls()
		world.settles.await(world.t, ctx, len(calls))
		world.book(ctx, networkId, world.callCount())
		world.heldDirect(ctx, fixture.dana, 0)
		checkCacheStackMoney(world.t, ctx, world.client(fixture.dana.device), settings, world.usages())
		// a renewal says nothing of a run, so only the calls that do are in the record, on whichever device made them
		said := world.callCount()
		for _, call := range calls {
			if call.MaxTokens == 1 {
				said--
			}
		}
		if err := flushCaseRecord(ctx, records[0]); err != nil {
			world.t.Fatalf("publish the laptop's record: %v", err)
		}
		showCacheStackRecord(world.t, ctx, records[1], records[0], said)
		showCacheStackRecord(world.t, ctx, records[0], records[1], said)
		needles := map[string]string{"her standing instructions": "Dana's rehearsal handbook", "a prompt": "Note scene", "the running order": "Scene two opens in the north hall"}
		world.checkDirectLog(needles)
		plantUserCache(closing, closing.currentCapture(), needles, nil)
		closing.Screens().Says(cache21DeskLaptop, cache21DeskView, "The programme is ready.", "I have thought about it.")
		closing.Screens().Says(cacheStackPhone, cache21DeskView, "The running order is published.")
		closing.Screens().Says(cacheStackOther, cacheStackRecorded, needles["a prompt"], needles["the running order"])
		stock.completed = true
		closing.finish(ctx, world.t)
	})
}

func newCache15Case(ctx context.Context, world *cacheStackWorld, stock *cacheStackRun, model *cache15Model, executable string,
	callers []*directComputeCaller, records []*sidecar.SidecarRecord) *cache15Case {
	t := world.t
	t.Helper()
	dana := callers[0]
	running := dana.device.Sidecar()
	userDirectDisclosureView(t, ctx, running, 2, 0)
	if err := dana.acknowledge(ctx); err != nil {
		t.Fatal(err)
	}
	gate, err := world.InstallApprovalGate(ctx, dana.device)
	if err != nil {
		t.Fatal(err)
	}
	harness, err := running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	fixture := &cache15Case{t: t, world: world, stock: stock, clock: world.harnessClock, model: model, dana: dana, record: records[0], gate: gate,
		harness: harness, view: openCacheStackHarness(t, ctx, executable, running, dana.Router), commands: true}
	turnOffCacheReviews(t, fixture.view)
	writeCacheStanding(t, fixture.view, cache15HeadTokens)
	return fixture
}

// The case on Dana's phone, whose app has a Harness of its own, once it reads what she chose on her laptop. An approved
// write reads its file's version again before it runs, which an agent in a container does through the view of the enclave
// it runs in. The laptop's container is a stand-in with no enclave, so nothing it approves there could run, and the agents
// that write a shared file are the phone's.
func (self *cache15Case) onPhone(ctx context.Context, caller *directComputeCaller, record *sidecar.SidecarRecord) *cache15Case {
	t := self.t
	t.Helper()
	phone := *self
	running := caller.device.Sidecar()
	if err := errors.Join(caller.policyDevice.Fetcher.Fetch(ctx), caller.InstallOnDevice()); err != nil {
		t.Fatalf("give Dana's phone the policy and the models: %v", err)
	}
	var err error
	if phone.gate, err = self.world.InstallApprovalGate(ctx, caller.device); err != nil {
		t.Fatal(err)
	}
	if phone.harness, err = running.Harness(); err != nil {
		t.Fatal(err)
	}
	settings, err := json.Marshal(map[string]any{"workspace_directory": t.TempDir(), "mobile": true})
	if err != nil {
		t.Fatal(err)
	}
	if phone.view, err = sdk.NewSidecarOverCoreForTest(t, running).NewHarness(string(settings)); err != nil {
		t.Fatalf("open the app on Dana's phone: %v", err)
	}
	phone.dana, phone.record, phone.commands = caller, record, false
	chosen := func(device *sidecar.Sidecar) (string, bool, error) {
		standing, err := device.HarnessInstructions(ctx)
		if err != nil {
			return "", false, err
		}
		reviewers, err := device.HarnessReviewers(ctx)
		if err != nil {
			return "", false, err
		}
		return standing.Text, reviewers.Default.On, nil
	}
	standing, reviewed, err := chosen(self.dana.device.Sidecar())
	if err != nil || reviewed {
		t.Fatalf("Dana's laptop has independent review on %t: %v", reviewed, err)
	}
	userRecoveryWait(ctx, t, "Dana's phone to read what she chose on her laptop", func() (bool, error) {
		text, on, err := chosen(running)
		if err != nil || on || text != standing {
			return false, err
		}
		list, err := running.ComputeDisclosures(ctx, "en")
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(list.Disclosures, func(disclosure *sidecar.ComputeDisclosureView) bool {
			return disclosure.Id == directFixtureDisclosure && disclosure.Covered
		}), nil
	})
	return &phone
}

// A new agent of Dana's, whose tasks are ones the policy has a prior for. Its waits have no history of their own.
func (self *cache15Case) agent(ctx context.Context, name string) *cache15Agent {
	self.t.Helper()
	return self.agentOn(ctx, name, cacheStackMarkedModel, sidecar.PickerBuild)
}

// Dana's phone starts an agent in its app. On her laptop the device starts it and the app opens it by name: an agent the
// app starts through the daemon has no commands, which run only in a container's agents.
func (self *cache15Case) agentOn(ctx context.Context, name string, model string, task sidecar.PickerTask) *cache15Agent {
	self.t.Helper()
	agent := sidecar.HarnessAgent(nil)
	if self.commands {
		started, err := self.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Task: string(task), Model: model,
			// a slow answer would have the call sent again elsewhere (K-5)
			Hedge: sidecar.HarnessHedgeOff,
			Tools: []string{cache15Bash, sidecar.HarnessToolJobWait, sidecar.AgentToolWorkPlan}})
		if err != nil {
			self.t.Fatalf("start %s: %v", name, err)
		}
		if id, err := self.view.NewAgent(fmt.Sprintf(`{"name":%q}`, name)); err != nil || id != started.Id().String() {
			self.t.Fatalf("the app did not open %s: %q, %v", name, id, err)
		}
		agent = started
	} else {
		spec, err := json.Marshal(map[string]any{"name": name, "task": string(task), "model": model, "hedge": sidecar.HarnessHedgeOff,
			"tools": []string{sidecar.HarnessToolEvsWrite, sidecar.AgentToolWorkPlan}})
		if err != nil {
			self.t.Fatal(err)
		}
		started, err := self.view.NewAgent(string(spec))
		if err != nil {
			self.t.Fatalf("start %s in the phone's app: %v", name, err)
		}
		id, err := sidecar.ParseId(started)
		if err != nil {
			self.t.Fatal(err)
		}
		running, ok := self.harness.Agent(id)
		if !ok {
			self.t.Fatalf("the phone's Harness runs no %s", name)
		}
		agent = running
	}
	opened := &cache15Agent{HarnessAgent: agent, stops: make(chan string, 16)}
	// one agent's events come one at a time
	failure := ""
	agent.Subscribe(func(event *sidecar.HarnessEvent) {
		switch event.Type {
		case sidecar.HarnessEventJobStart, sidecar.HarnessEventJobEnd, sidecar.HarnessEventWait, sidecar.HarnessEventDeadline,
			sidecar.HarnessEventAgentStart, sidecar.HarnessEventAgentEnd, sidecar.HarnessEventAgentSettled, sidecar.HarnessEventAgentExited:
			opened.keep(self.clock.Now(), event)
		}
		if event.Type != sidecar.HarnessEventMessageEnd && event.Type != sidecar.HarnessEventAgentSettled {
			return
		}
		read := struct {
			StopReason string `json:"stopReason"`
			Message    struct {
				ErrorMessage string `json:"errorMessage"`
			} `json:"message"`
		}{}
		if encoded, err := event.Json(); err != nil || json.Unmarshal(encoded, &read) != nil {
			failure = "an event that does not read"
		}
		if event.Type == sidecar.HarnessEventAgentSettled {
			opened.stops <- read.StopReason + ": " + failure
			failure = ""
		} else if read.Message.ErrorMessage != "" {
			failure = read.Message.ErrorMessage
		}
	})
	return opened
}

// The provider's calls once count have been settled, and no more.
func (self *cache15Case) calls(ctx context.Context, count int) []*computetest.FakeInferenceCall {
	self.t.Helper()
	self.world.settles.await(self.t, ctx, count)
	calls := self.world.provider.Calls()
	if len(calls) != count || len(self.world.provider.Refusals()) != 0 {
		self.t.Fatalf("the provider took %d calls and refused %d, want %d and none", len(calls), len(self.world.provider.Refusals()), count)
	}
	return calls
}

// Holds the model's next slow answer for duration.
func (self *cache15Case) takeTime(ctx context.Context, agent *cache15Agent, duration time.Duration) {
	self.t.Helper()
	select {
	case reason := <-agent.stops:
		self.t.Fatalf("%s stopped with %s before its slow answer", agent.Name(), reason)
	case stall := <-self.model.slow:
		waitUserBot5Stall(ctx, self.t, stall, "the slow answer")
		self.clock.Advance(duration)
		stall.Release()
	case <-ctx.Done():
		self.t.Fatalf("no slow answer began: %v", ctx.Err())
	}
}

// Lets count renewals go out, each every after the request before it, and answers them.
func (self *cache15Case) renewals(ctx context.Context, name string, count int, every time.Duration) []*computetest.FakeInferenceCall {
	t := self.t
	t.Helper()
	calls := self.world.provider.Calls()
	head := calls[len(calls)-1]
	pings := []*computetest.FakeInferenceCall{}
	for index := range count {
		before := calls[len(calls)-1]
		due := before.Started.Add(every)
		at := self.clock.await(t, ctx, due.Add(-cache15Slack), due.Add(cache15Slack), fmt.Sprintf("%s's renewal %d", name, index+1))
		self.clock.AdvanceTo(at)
		calls = self.calls(ctx, len(calls)+1)
		ping := calls[len(calls)-1]
		if gap := ping.Started.Sub(before.Started); gap < every-cache15Slack || self.world.settings.Lifetime <= gap {
			t.Fatalf("%s's renewal %d started %s after the request before it, want near %s", name, index+1, gap, every)
		}
		checkCache15Ping(t, fmt.Sprintf("%s's renewal %d", name, index+1), ping, head)
		pings = append(pings, ping)
	}
	return pings
}

// With the switch Off a wait's series is timed as ever, ends at its first look and sends nothing. Moves the clock to that
// look, every after the last request and before the head's end, and has the broker answer Dana's device once more: a
// renewal sent there would have had its authorization by then, and none has.
func (self *cache15Case) offLook(ctx context.Context, name string, every time.Duration) {
	t := self.t
	t.Helper()
	calls := self.world.provider.Calls()
	due := calls[len(calls)-1].Started.Add(every)
	self.clock.AdvanceTo(self.clock.await(t, ctx, due.Add(-cache15Slack), due.Add(cache15Slack), name+"'s first look"))
	if _, err := self.world.client(self.dana.device).Balance(ctx); err != nil {
		t.Fatalf("read the balance as %s waits: %v", name, err)
	}
	requireUserDirectCalls(t, self.world.directComputeWorld, len(calls))
}

// Moves the clock to at in steps, each shorter than the time between two renewals.
func (self *cache15Case) stepTo(at time.Time) {
	for at.After(self.clock.Now()) {
		self.clock.Advance(min(cache15Step, at.Sub(self.clock.Now())))
	}
}

// A renewal is the smallest request that reads the head: the head's own bytes and one full stop, with nothing of the
// conversation, for one token.
func checkCache15Ping(t testing.TB, name string, ping, head *computetest.FakeInferenceCall) {
	t.Helper()
	sent, want := &cache15Request{}, &cache15Request{}
	if err := errors.Join(json.Unmarshal(ping.Body, sent), json.Unmarshal(head.Body, want)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sent.System, want.System) || !bytes.Equal(sent.Tools, want.Tools) {
		t.Fatalf("%s sent another head than its run's", name)
	}
	if ping.MaxTokens != 1 || len(sent.Messages) != 1 || sent.Messages[0].Role != "user" || !bytes.Contains(sent.Messages[0].Content, []byte(`"."`)) {
		t.Fatalf("%s asked for %d tokens with %d messages", name, ping.MaxTokens, len(sent.Messages))
	}
	if ping.Usage.CachedInputTokens == 0 || ping.Usage.CacheLongWriteTokens != 0 || ping.Usage.CachedInputTokens*10 < ping.Usage.InputTokens*9 {
		t.Fatalf("%s did not read the head: %+v", name, ping.Usage)
	}
}

// What the provider billed for calls, in micro-USD.
func cache15Billed(calls []*computetest.FakeInferenceCall) int64 {
	sum := int64(0)
	for _, call := range calls {
		sum += call.ChargeMicro
	}
	return sum
}

// What writing a head again costs past reading it, in micro-USD.
func (self *cache15Case) rewrite(tokens uint64) int64 {
	return int64(tokens) * (self.world.settings.WritePrice - self.world.settings.ReadPrice) / 1_000_000
}

// Whether call asked the provider to keep its head for an hour.
func cache15Long(t testing.TB, call *computetest.FakeInferenceCall) bool {
	t.Helper()
	request := &cache15Request{}
	if err := json.Unmarshal(call.Body, request); err != nil {
		t.Fatal(err)
	}
	long := bytes.Contains(request.System, []byte(`"ttl":"1h"`))
	if bytes.Contains(call.Body, []byte(`"ttl":"1h"`)) != long || long != (call.Usage.CacheLongWriteTokens > 0 || long && call.Usage.CachedInputTokens > 0) {
		t.Fatalf("an hour's marker is off the head, or the provider kept no head for it: %+v", call.Usage)
	}
	return long
}

// Dana prompts agent from her app.
func (self *cache15Case) prompt(agent *cache15Agent, text string) {
	self.t.Helper()
	if err := self.view.Prompt(agent.Id().String(), text); err != nil {
		self.t.Fatalf("prompt %s from the app: %v", agent.Name(), err)
	}
}

// Dana's prompt that starts build, which takes minutes.
func cache15BuildPrompt(build *cache15Build, minutes int) string {
	return fmt.Sprintf("Start the %d-minute build with head -n 1 %s and go on once it is done.", minutes, build.path)
}

// Closes the agent in the app.
func (self *cache15Case) close(agent *cache15Agent) {
	self.t.Helper()
	if err := self.view.Close(agent.Id().String()); err != nil {
		self.t.Fatalf("close %s in the app: %v", agent.Name(), err)
	}
}

// Waits for agent's run to end as a finished one does.
func (self *cache15Case) idle(ctx context.Context, agent *cache15Agent) {
	self.t.Helper()
	select {
	case reason := <-agent.stops:
		if reason != cache15Ended {
			self.t.Fatalf("%s stopped with %s", agent.Name(), reason)
		}
	case <-ctx.Done():
		self.t.Fatalf("%s never settled: %v; it is %s on the case's clock, and the agent last told:\n%s", agent.Name(), ctx.Err(),
			self.clock.Now().Format(time.TimeOnly), agent.last())
	}
	if err := agent.WaitForIdle(ctx); err != nil {
		self.t.Fatal(err)
	}
}

// A run inside verified hardware waits 25 minutes on a build and is left for 11 to 38 minutes twice. Its instances keep
// a prefix as long as they choose and take no word on it, so nothing goes out while it waits and no request asks for a
// lifetime.
func (self *cache15Case) checkTee(ctx context.Context) {
	t, chutes := self.t, self.world.tee.chutes
	t.Helper()
	const minutes = 25
	count := 5
	agent, build := self.agentOn(ctx, "sealed-build", teeWorldModel, sidecar.PickerBuild), newCache15Build(t, "sealed-build")
	waits, renewals := cache15Waits(agent), self.clock.renewals()
	started := self.clock.Now()
	self.prompt(agent, cache15BuildPrompt(build, minutes))
	self.takeTime(ctx, agent, time.Minute)
	select {
	case <-waits:
	case <-ctx.Done():
		t.Fatalf("the run inside verified hardware never waited on its build: %v", ctx.Err())
	}
	self.stepTo(started.Add(minutes*time.Minute - 2*cache15Slack))
	if len(chutes.Calls()) != 2 {
		t.Fatalf("inside verified hardware the wait made %d calls, want only the 2 before it", len(chutes.Calls()))
	}
	self.clock.AdvanceTo(started.Add(minutes * time.Minute))
	build.finish(t)
	self.idle(ctx, agent)
	if resumed := chutes.Calls(); len(resumed) < 3 || !bytes.Contains(resumed[2].Body, []byte(cache15Notice)) {
		// the build's notice came once that call had gone, and starts one more
		self.idle(ctx, agent)
		count++
	}
	for index, gap := range []time.Duration{11 * time.Minute, 38 * time.Minute} {
		self.clock.Advance(gap)
		self.prompt(agent, fmt.Sprintf("Note scene %d.", index+1))
		self.idle(ctx, agent)
	}
	// each wait ended its series before the run went on, so the count is whole
	if timed := self.clock.renewals() - renewals; timed != 0 {
		t.Fatalf("inside verified hardware %d renewals were timed, want none", timed)
	}
	calls := chutes.Calls()
	if len(calls) != count || len(self.world.provider.Calls()) != 0 {
		t.Fatalf("the run inside verified hardware made %d calls, want %d", len(calls), count)
	}
	for index, call := range calls {
		if call.Err != nil {
			t.Fatalf("call %d inside verified hardware: %v", index+1, call.Err)
		}
		for _, word := range []string{"cache_control", "ephemeral", `"ttl"`, "breakpoint", "prompt_cache", "retention"} {
			if bytes.Contains(call.Body, []byte(word)) {
				t.Fatalf("call %d inside verified hardware asks its cache for %q", index+1, word)
			}
		}
	}
	self.close(agent)
}

// The start of each wait agent shows on a tool call.
func cache15Waits(agent *cache15Agent) <-chan *sidecar.HarnessWaitRecord {
	waits := make(chan *sidecar.HarnessWaitRecord, 64)
	agent.Subscribe(func(event *sidecar.HarnessEvent) {
		record := &sidecar.HarnessWaitRecord{}
		if event.Type == sidecar.HarnessEventWait && event.Decode("wait", record) && record.Row == "K-24" && record.Phase == sidecar.HarnessWaitPhaseStart {
			waits <- record
		}
	})
	return waits
}

// An agent asks to publish and its run ends with the call parked. Dana is away with no history of such waits, so the
// head is renewed by the policy's prior: at most eleven times, and one rewrite once she comes back an hour later; and
// where she answers in six, one renewal and no rewrite.
func (self *cache15Case) checkApprovals(ctx context.Context, second *directComputeCaller, secondRecord *sidecar.SidecarRecord) {
	t := self.t
	t.Helper()
	approver, err := second.device.Sidecar().ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	approver = approver.ForHost(sidecar.ApprovalHostAppLocal)
	for _, scenario := range []struct {
		name  string
		after time.Duration
		pings int
	}{
		{name: "dana-away", after: time.Hour, pings: cache15PingBound},
		{name: "dana-near", after: 6 * time.Minute, pings: 1},
	} {
		if self.off {
			scenario.pings = 0
		}
		count, renewals := len(self.world.provider.Calls()), self.clock.renewals()
		// a shared repo of its own, whose agents' instructions only a person may change
		repo, err := self.dana.device.Sidecar().EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_GENERAL, Confirmed: true})
		if err != nil {
			t.Fatal(err)
		}
		agent := self.agent(ctx, scenario.name)
		self.prompt(agent, fmt.Sprintf("Publish the running order in %s, for every agent of ours to read.", repo.RepoId()))
		self.idle(ctx, agent)
		asked := self.calls(ctx, count+2)
		parked := self.harness.ParkedCalls(agent.Run().Id())
		if len(parked) != 1 || parked[0].ToolName != sidecar.HarnessToolEvsWrite || parked[0].ApprovalId == (sidecar.Id{}) {
			t.Fatalf("%s's call was not parked for Dana: %+v", scenario.name, parked)
		}
		if time.Hour <= scenario.after {
			self.untimed(agent)
		}
		waited := asked[len(asked)-1].Started
		pings := self.renewals(ctx, scenario.name, scenario.pings, cache15PingAfter)
		if scenario.pings == cache15PingBound {
			// a twelfth would cost more than writing the head again, so the series ends at its next look
			last := pings[len(pings)-1].Started.Add(cache15PingAfter)
			self.clock.AdvanceTo(self.clock.await(t, ctx, last.Add(-cache15Slack), last.Add(cache15Slack), "the series' last look"))
			if billed, rewrite := cache15Billed(pings), self.rewrite(pings[0].Usage.CachedInputTokens); rewrite <= billed {
				t.Fatalf("eleven renewals cost %d micro-USD, a rewrite %d", billed, rewrite)
			}
			self.stepTo(waited.Add(scenario.after))
			self.calls(ctx, len(asked)+len(pings))
		}
		if self.off {
			self.offLook(ctx, scenario.name, cache15PingAfter)
			self.stepTo(waited.Add(scenario.after))
			if timed := self.clock.renewals() - renewals; timed != 1 {
				t.Fatalf("%s: with the switch Off its series timed %d looks, want its first alone", scenario.name, timed)
			}
		}
		self.clock.AdvanceTo(waited.Add(scenario.after))
		self.approve(ctx, approver, secondRecord, parked[0].ApprovalId)
		count = len(asked) + len(pings) + 1
		self.idle(ctx, agent)
		resumed := self.calls(ctx, count)[count-1]
		if !bytes.Contains(resumed.Body, []byte("Your call toolu_publish_1")) || !bytes.Contains(resumed.Body, []byte("it was approved and ran")) {
			_, told, _ := strings.Cut(string(resumed.Body), "Your call toolu_publish_1")
			t.Fatalf("%s went on without what Dana approved: its call waited from %s to %s at most, came back at %s and was told %.600q", scenario.name,
				parked[0].ParkedAt, parked[0].Expires, resumed.Started, told)
		}
		if written, _, err := userProgramRead(ctx, repo, cache15Path); err != nil || string(written) != cache15Text {
			t.Fatalf("the shared instructions Dana approved read %q, %v", written, err)
		}
		if missed := resumed.Usage.CachedInputTokens == 0; missed != (self.off || scenario.pings == cache15PingBound) {
			t.Fatalf("%s's call after the approval read %d tokens from the cache after %d renewals", scenario.name, resumed.Usage.CachedInputTokens, scenario.pings)
		}
		if parked := self.harness.ParkedCalls(agent.Run().Id()); len(parked) != 0 {
			t.Fatalf("%s still waits on %d calls after Dana's decision", scenario.name, len(parked))
		}
		self.close(agent)
	}
}

// Dana gives agent's run no deadline in her app, as the run's card offers. A run has an hour from her prompt where she
// says nothing, and goes no further once that has passed (section 35.9), so one whose wait is longer needs her word.
func (self *cache15Case) untimed(agent *cache15Agent) {
	t := self.t
	t.Helper()
	shown, changed := self.deadline(agent), &sidecar.HarnessDeadline{}
	if due := shown.Due.Sub(shown.Requested); due != time.Hour || shown.Source != sidecar.HarnessDeadlineDefault {
		t.Fatalf("%s's run has %s by %q, want an hour by default", agent.Name(), due, shown.Source)
	}
	change, err := json.Marshal(sidecar.HarnessDeadlineChange{Revision: shown.Revision, Remove: true})
	if err != nil {
		t.Fatal(err)
	}
	if read, err := self.view.ChangeDeadline(agent.Id().String(), agent.Run().Id().String(), string(change)); err != nil || json.Unmarshal([]byte(read), changed) != nil {
		t.Fatalf("Dana gives %s no deadline: %s, %v", agent.Name(), read, err)
	}
	if !changed.Due.IsZero() || changed.Source != sidecar.HarnessDeadlineNone {
		t.Fatalf("%s's run still ends %s by %q", agent.Name(), changed.Due, changed.Source)
	}
}

// The deadline of agent's run as Dana's app shows it.
func (self *cache15Case) deadline(agent *cache15Agent) *sidecar.HarnessDeadline {
	self.t.Helper()
	shown := &sidecar.HarnessDeadline{}
	if read, err := self.view.Deadline(agent.Id().String()); err != nil || json.Unmarshal([]byte(read), shown) != nil {
		self.t.Fatalf("read %s's deadline in the app: %s, %v", agent.Name(), read, err)
	}
	return shown
}

// Dana approves the request on her other device, once it shows it.
func (self *cache15Case) approve(ctx context.Context, approver *sidecar.ApprovalApprover, record *sidecar.SidecarRecord, approvalId sidecar.Id) {
	t := self.t
	t.Helper()
	if err := flushCaseRecord(ctx, self.record); err != nil {
		t.Fatal(err)
	}
	requestSha256 := ""
	if err := s5Wait(ctx, func() error {
		items, err := approver.Pending(ctx)
		if err != nil {
			return err
		}
		for _, item := range items {
			if item.ApprovalId == approvalId && item.Channel == protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE && item.Render != nil && item.Render.Whole() {
				requestSha256 = item.RequestSha256
				return nil
			}
		}
		return errors.New("the request has not reached Dana's other device")
	}); err != nil {
		t.Fatal(err)
	}
	if err := approver.Decide(ctx, approvalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: requestSha256}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("Dana approves on her other device: %v", err)
	}
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	if err := self.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
}

// Two steps that wait on a build, whose length their plans say. The 25-minute one holds its agent in job_wait, and its
// head is held by five renewals that cost less than the rewrite they save. No wait holds an agent for 3 hours, so that
// run ends its turn, and its head is left to lapse and written once more when the build's end takes the run up again.
// The policy has no prior for these agents' task, so nothing but the estimate can buy a renewal.
func (self *cache15Case) checkBuilds(ctx context.Context) {
	t := self.t
	t.Helper()
	for _, scenario := range []struct {
		minutes int
		pings   int
	}{{minutes: 25, pings: 5}, {minutes: 180}} {
		// three hours pay for no renewal, so nothing is timed; a wait that would pay is timed whatever the switch says
		held, timed := scenario.pings > 0, scenario.pings
		if self.off {
			scenario.pings, timed = 0, min(1, timed)
		}
		name := fmt.Sprintf("the %d-minute build", scenario.minutes)
		count := len(self.world.provider.Calls())
		agent, build := self.agentOn(ctx, fmt.Sprintf("build-%d", scenario.minutes), cacheStackMarkedModel, sidecar.PickerOps), newCache15Build(t, fmt.Sprintf("build-%d", scenario.minutes))
		waits, renewals := cache15Waits(agent), self.clock.renewals()
		started := self.clock.Now()
		self.prompt(agent, cache15BuildPrompt(build, scenario.minutes))
		if held {
			// the answer that begins the wait takes a minute, so a renewal timed from its end would come too late
			self.takeTime(ctx, agent, time.Minute)
			select {
			case <-waits:
			case <-ctx.Done():
				t.Fatalf("%s: the agent never waited on it: %v", name, ctx.Err())
			}
		} else {
			self.idle(ctx, agent)
			// its plan's estimate gave the run longer than an hour, which Dana's app shows (section 35.10)
			estimated := time.Duration(scenario.minutes) * time.Minute
			if shown := self.deadline(agent); shown.Source != sidecar.HarnessDeadlineProposal || !shown.Due.After(started.Add(estimated)) {
				t.Fatalf("%s: its run is due %s after her prompt by %q, want past its estimate by %q", name,
					shown.Due.Sub(shown.Requested), shown.Source, sidecar.HarnessDeadlineProposal)
			}
		}
		asked := self.calls(ctx, count+2)
		if self.stock.chaos && scenario.pings > 0 {
			before := int(self.stock.seed % uint64(scenario.pings))
			self.renewals(ctx, name, before, cache15BuildEvery)
			cutCacheBroker(ctx, self.world.directComputeWorld, self.world.callCount, self.dana, fmt.Sprintf("renewal %d of %s", before+1, name))
			self.stock.faults++
			self.renewals(ctx, name, scenario.pings-before, cache15BuildEvery)
		} else {
			self.renewals(ctx, name, scenario.pings, cache15BuildEvery)
		}
		if self.off && held {
			self.offLook(ctx, name, cache15BuildEvery)
		}
		self.stepTo(started.Add(time.Duration(scenario.minutes) * time.Minute))
		build.finish(t)
		count = len(asked) + scenario.pings + 1
		self.idle(ctx, agent)
		self.world.settles.await(t, ctx, count)
		after := count - 1
		if !bytes.Contains(self.world.provider.Calls()[after].Body, []byte(cache15Notice)) {
			// the build's notice came once that call had gone, and starts one more
			count++
			self.idle(ctx, agent)
		}
		// a wait of unknown length would look once more past its last renewal
		if got := self.clock.renewals() - renewals; got != timed {
			t.Fatalf("%s: its series timed %d looks, want %d", name, got, timed)
		}
		calls := self.calls(ctx, count)
		resumed, pings := calls[after], calls[len(asked):after]
		if !bytes.Contains(resumed.Body, []byte("The programme built.")) {
			t.Fatalf("%s: the agent went on without its result", name)
		}
		if scenario.pings > 0 {
			rewrite := self.rewrite(pings[0].Usage.CachedInputTokens)
			if billed := cache15Billed(pings); rewrite <= billed || resumed.Usage.CachedInputTokens < pings[0].Usage.CachedInputTokens {
				t.Errorf("%s: %d renewals cost %d micro-USD against a rewrite's %d, and the next call read %+v", name, len(pings), billed, rewrite, resumed.Usage)
			}
		} else if resumed.Usage.CachedInputTokens != 0 || resumed.Usage.CacheWriteTokens == 0 || resumed.Usage.CacheLongWriteTokens != 0 {
			t.Errorf("%s: the call after it was not one plain rewrite: %+v", name, resumed.Usage)
		}
		// The run's own gaps decide (section 50.9), a renewal none of them. It has none past the lifetime until the wait
		// ends. The request that ends 25 minutes then buys the hour, as a run left that long does, and three hours are
		// a gap no lifetime spans.
		for index, call := range calls[len(asked)-2:] {
			ended := after <= len(asked)-2+index
			if want := ended && scenario.minutes < 60 && !self.off; cache15Long(t, call) != want {
				t.Errorf("%s: request %d of its run asked for an hour %t, want %t", name, index+1, !want, want)
			}
		}
		self.close(agent)
	}
}

// Three runs Dana comes back to: after 10 to 40 minutes each time, always within 5, and within 5 of an answer that took
// a while, so that its requests start more than 5 minutes apart. The first and the last keep their head for an hour from
// the second request on, and every later request reads it.
func (self *cache15Case) checkGaps(ctx context.Context) {
	t := self.t
	t.Helper()
	varied := time.Duration(self.stock.seed%9) * time.Minute
	for _, scenario := range []struct {
		name   string
		prompt string
		answer time.Duration
		gaps   []time.Duration
		long   bool
	}{
		{name: "long-gaps", prompt: "Note scene %d.", gaps: []time.Duration{11*time.Minute + varied, 38*time.Minute - varied, 21 * time.Minute}, long: true},
		{name: "short-gaps", prompt: "Note scene %d.", gaps: []time.Duration{2 * time.Minute, 4 * time.Minute, 3 * time.Minute}},
		{name: "slow-answers", prompt: "Think it through, then note scene %d.", answer: 2 * time.Minute,
			gaps: []time.Duration{6 * time.Minute, 6 * time.Minute, 6 * time.Minute}, long: true},
	} {
		first := len(self.world.provider.Calls())
		agent := self.agent(ctx, scenario.name)
		for index := range len(scenario.gaps) + 1 {
			if index > 0 {
				self.clock.AdvanceTo(self.world.provider.Calls()[first+index-1].Started.Add(scenario.gaps[index-1]))
			}
			self.prompt(agent, fmt.Sprintf(scenario.prompt, index+1))
			if scenario.answer > 0 {
				self.takeTime(ctx, agent, scenario.answer)
			}
			self.idle(ctx, agent)
			call := self.calls(ctx, first+index+1)[first+index]
			if want := scenario.long && index > 0 && !self.off; cache15Long(t, call) != want {
				t.Errorf("%s: request %d asked for an hour %t, want %t", scenario.name, index+1, !want, want)
			}
			// the head is written cold, and once more for the hour; a run that never waits past the lifetime writes it once,
			// and with the switch Off one that does writes it at every request
			warm := index > 0
			if scenario.long {
				warm = index > 1 && !self.off
			}
			if read := call.Usage.CachedInputTokens > 0; read != warm {
				t.Errorf("%s: request %d read %d tokens from the cache", scenario.name, index+1, call.Usage.CachedInputTokens)
			}
		}
		self.close(agent)
	}
}
