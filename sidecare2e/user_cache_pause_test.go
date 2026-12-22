//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-15: what a pause does to a run's cached head. Dana's agents run on a model that keeps a head for five minutes,
// or for an hour at a higher write price, and stop for her, for a build and for her approval. The case moves one clock,
// which the provider's cache, the broker, the router and the Harness all read, and holds each pause to what the provider
// received and billed: a longer lifetime where the run's own gaps pay for it, a renewal where the policy's prior does,
// and otherwise one rewrite. A model inside verified hardware, whose cache takes neither, is asked for neither.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	cache15BuildTool   = "fixture_build"
	cache15PublishTool = "fixture_publish"
	cache15Path        = "AGENTS.md"
	// How the Harness's own message of an ended job opens. It comes beside the answer job_wait gave.
	cache15Notice = "Job result"
	// The prior every pause of these runs starts from: a person answers within 8 minutes nine times in ten.
	cache15PriorReturns = 9
	cache15PriorCount   = 10
	// With reads at 0.1 of the input's price and writes at 1.25, the most renewals that cost less than a rewrite.
	cache15PingBound = 11
	// How far ahead of the head's end a renewal of an unknown wait goes out.
	cache15PingAfter = 270 * time.Second
	// What the calls around a wait may take on the wire.
	cache15Slack = 25 * time.Second
	// How the clock moves over a wait nobody renews. A renewal timed there shows in the clock's own count of them,
	// whether or not a step this long let it go out before the head's end.
	cache15Step = 4 * time.Minute
)

// A skill's text of about 7,000 tokens, past the smallest head a wait is worth holding for.
type cache15Skill struct{ computeTeeFixtureSkill }

func (self cache15Skill) Text(_ sidecar.HarnessProfile) (string, error) {
	return "Keep Dana's rehearsal notes in order.\n" + strings.Repeat("Name the scene, the hall and the hour of each rehearsal before anything else. ", 360), nil
}

// A build that takes as long as its call says, by the case's clock.
type cache15Build struct{ clock *cacheStackClock }

func (self *cache15Build) Name() string { return cache15BuildTool }
func (self *cache15Build) Description() string {
	return "Builds the programme. It takes as long as it is asked to."
}
func (self *cache15Build) Schema() []byte {
	return []byte(`{"type":"object","properties":{"minutes":{"type":"integer","minimum":1}},"required":["minutes"],"additionalProperties":false}`)
}
func (self *cache15Build) Mode() string { return sidecar.HarnessToolParallel }
func (self *cache15Build) Tier() string { return sidecar.HarnessToolTierRead }

func (self *cache15Build) Execute(ctx context.Context, _ string, args []byte, _ func(*sidecar.HarnessToolUpdate)) (*sidecar.HarnessToolResult, error) {
	var in struct {
		Minutes int `json:"minutes"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.Minutes < 1 {
		return nil, errors.New("the build needs its minutes")
	}
	select {
	case <-self.clock.After(time.Duration(in.Minutes) * time.Minute):
		return &sidecar.HarnessToolResult{Text: "The programme built.", Trust: sidecar.HarnessToolTrusted}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Writes the shared instructions every agent of Dana's reads, which only she may approve.
type cache15Publish struct{ repo *sidecar.EvsRepo }

func (self *cache15Publish) Name() string { return cache15PublishTool }
func (self *cache15Publish) Description() string {
	return "Publishes the running order to the shared instructions."
}
func (self *cache15Publish) Schema() []byte {
	return []byte(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`)
}
func (self *cache15Publish) Mode() string { return sidecar.HarnessToolSequential }
func (self *cache15Publish) Tier() string { return sidecar.HarnessToolTierOutward }

func (self *cache15Publish) Outward(ctx context.Context, call *sidecar.HarnessCall, args []byte) (*sidecar.HarnessAuthorizeRequest, error) {
	var in struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	base := uint64(0)
	if info, err := self.repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: cache15Path, Fresh: true, MaxByteCount: 1 << 16}, &bytes.Buffer{}); err == nil {
		base = info.Version
	} else if !errors.Is(err, sidecar.ErrEvsPathAbsent) {
		return nil, err
	}
	content := []byte(in.Text)
	digest := sha256.Sum256(content)
	action, err := sidecar.NewCanonicalAction(&protocol.CanonicalAction{
		Kind: uint32(sidecar.SidecarActionAgentConfigWrite), RepoId: self.repo.RepoId().Bytes(), Path: cache15Path, BaseVersion: base, ContentSha256: digest[:],
	})
	if err != nil {
		return nil, err
	}
	agentId := call.AgentId()
	return &sidecar.HarnessAuthorizeRequest{
		Kind: sidecar.SidecarActionAgentConfigWrite, Action: action, PolicyRisk: sidecar.SidecarRiskNormal, AgentAskedRisk: sidecar.SidecarRiskNormal,
		Effect: &sidecar.EvsWriteEffect{Repo: self.repo, Path: cache15Path, BaseVersion: base, Content: bytes.NewReader(content),
			AgentLabel: call.AgentName(), AgentId: &agentId, Tainted: call.Run().Tainted()},
	}, nil
}

func (self *cache15Publish) Execute(ctx context.Context, _ string, _ []byte, _ func(*sidecar.HarnessToolUpdate)) (*sidecar.HarnessToolResult, error) {
	call, ok := sidecar.HarnessCallFromContext(ctx)
	if !ok || call.Outcome() == nil || call.Outcome().State != sidecar.ApprovalOutcomeDone {
		return nil, errors.New("the running order was not published")
	}
	return &sidecar.HarnessToolResult{Text: "The running order is in the shared instructions.", Trust: sidecar.HarnessToolTrusted}, nil
}

// The installed gate's approvals, as the Harness of a device reads them.
type cache15Approvals struct {
	gate   *sidecar.ApprovalGate
	record *sidecar.SidecarRecord
}

func (self *cache15Approvals) AddUpdateCallback(callback sidecar.ApprovalUpdateFunction) func() {
	return self.gate.Inbox().AddUpdateCallback(callback)
}

func (self *cache15Approvals) Status(approvalId sidecar.Id) (*sidecar.ApprovalStatus, error) {
	return self.gate.Inbox().Status(approvalId)
}

func (self *cache15Approvals) Render(approvalId sidecar.Id) (*sidecar.ApprovalRender, error) {
	items, err := self.record.Approvals().Pending(context.Background())
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if item.Request != nil && item.Request.ApprovalId() == approvalId {
			return sidecar.RenderApprovalRequest(item.Request), nil
		}
	}
	return nil, sidecar.ErrApprovalUnknown
}

// One message of a request, as the scripted model reads it.
type cache15Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type cache15Request struct {
	System   json.RawMessage  `json:"system"`
	Tools    json.RawMessage  `json:"tools"`
	Messages []cache15Message `json:"messages"`
}

var (
	cache15JobPattern    = regexp.MustCompile(`"job":"([^"]+)"`)
	cache15MinutePattern = regexp.MustCompile(`Start the (\d+)-minute build`)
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
	for _, block := range blocks {
		if block.Type != "tool_result" {
			continue
		}
		result := strings.ReplaceAll(string(block.Content), `\"`, `"`)
		switch name, minutes, _ := strings.Cut(strings.TrimPrefix(block.ToolUseId, "toolu_"), "_"); name {
		case "build":
			job := cache15JobPattern.FindStringSubmatch(result)
			if job == nil {
				return nil, said
			}
			var count int
			fmt.Sscanf(minutes, "%d", &count)
			turn := use("toolu_wait_"+minutes, sidecar.HarnessToolJobWait,
				fmt.Sprintf(`{"ids":[%q],"mode":"all","timeout_ms":%d}`, job[1], (time.Duration(count+5)*time.Minute).Milliseconds()))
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
	if minutes := cache15MinutePattern.FindStringSubmatch(said); minutes != nil {
		return use("toolu_build_"+minutes[1], cache15BuildTool, fmt.Sprintf(`{"minutes":%s,"background":true}`, minutes[1])), said
	}
	switch {
	case len(blocks) == 1 && blocks[0].Text == ".":
		return &computetest.FakeInferenceTurn{Deltas: []string{"."}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 1}}, said
	case strings.Contains(said, "Your call toolu_publish_1"):
		return answer("The running order is published."), said
	case strings.Contains(said, "Publish the running order"):
		return use("toolu_publish_1", cache15PublishTool, `{"text":"# Running order\nScene two opens in the north hall.\n"}`), said
	case strings.Contains(said, "Think it through"):
		turn := answer("I have thought about it.")
		turn.Stall = self.stall()
		return turn, said
	case strings.Contains(said, "Note scene"), strings.Contains(said, cache15Notice):
		return answer("Noted."), said
	}
	return nil, said
}

func (self *cache15Model) stall() *computetest.ScriptedStall {
	stall := computetest.NewScriptedStall(0)
	self.slow <- stall
	return stall
}

// One agent and how each of its runs ended: the Harness's reason, and what its model's last failed answer said.
type cache15Agent struct {
	sidecar.HarnessAgent
	stops chan string
}

// A run that ended with no error reads as this.
const cache15Ended = sidecar.HarnessStopEnded + ": "

// Dana's Harness on the case's clock, and the calls her agents made.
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
	// Whether Dana's "Longer cache where it pays" is Off, as CACHE-16 makes these runs again: no request then buys a
	// longer lifetime and no wait is renewed, so each head that lapsed is written once more.
	off bool
}

func runUserCache15(t *testing.T) {
	stock := readCacheStackRun(t, "CACHE-15")
	settings := defaultCacheStackSettings()
	settings.Tee = true
	settings.Priors = []sidecar.ComputePolicyCachePrior{{TaskType: string(sidecar.PickerBuild), Observations: cache15PriorCount, WaitReturns: cache15PriorReturns}}
	settings.PolicyLifetime = 48 * time.Hour
	// a call that never comes is told here, while the run can still say so
	settings.StepTimeout = 6 * time.Minute
	model := &cache15Model{t: t, slow: make(chan *computetest.ScriptedStall, 1)}
	runCacheStackCase(t, settings, model.respond, func(ctx context.Context, world *cacheStackWorld) {
		callers, records := world.addDana(ctx, "dana-cache-pauses", 2)
		fixture := newCache15Case(ctx, world, stock, model, callers, records)
		fixture.checkTee(ctx)
		fixture.checkApprovals(ctx, callers[1], records[1])
		fixture.checkBuilds(ctx)
		fixture.checkGaps(ctx)
		networkId := fixture.dana.device.Sidecar().Identity().NetworkId
		calls := world.provider.Calls()
		world.settles.await(world.t, ctx, len(calls))
		world.book(ctx, networkId, world.callCount())
		world.heldDirect(ctx, fixture.dana, 0)
		world.checkDirectLog(map[string]string{"the skill's text": "Name the scene, the hall and the hour", "a prompt": "Note scene", "the running order": "Scene two opens in the north hall"})
		stock.completed = true
	})
	stock.report(t)
}

func newCache15Case(ctx context.Context, world *cacheStackWorld, stock *cacheStackRun, model *cache15Model,
	callers []*directComputeCaller, records []*sidecar.SidecarRecord) *cache15Case {
	t := world.t
	t.Helper()
	userDirectDisclosureView(t, ctx, callers[0].device.Sidecar(), 2, 0)
	if err := callers[0].acknowledge(ctx); err != nil {
		t.Fatal(err)
	}
	return newCache15Harness(ctx, world, stock, model, callers[0], records[0])
}

// Dana's Harness on the case's clock, whose agents have the build and the publishing beside job_wait. She has
// acknowledged the provider's disclosure already.
func newCache15Harness(ctx context.Context, world *cacheStackWorld, stock *cacheStackRun, model *cache15Model,
	dana *directComputeCaller, record *sidecar.SidecarRecord) *cache15Case {
	t, running := world.t, dana.device.Sidecar()
	t.Helper()
	gate, err := world.InstallApprovalGate(ctx, dana.device)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := running.EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_GENERAL, Confirmed: true})
	if err != nil {
		t.Fatal(err)
	}
	fixture := &cache15Case{t: t, world: world, stock: stock, clock: world.harnessClock, model: model, dana: dana, record: record, gate: gate}
	journal, err := running.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	native, err := running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	_, jobWait, ok := native.Tools().Tool(sidecar.HarnessToolJobWait, sidecar.HarnessProfileLocal)
	if !ok {
		t.Fatal("the device's Harness offers no job_wait")
	}
	tools := map[string]*sidecar.HarnessToolSpec{sidecar.HarnessToolJobWait: jobWait}
	for _, tool := range []sidecar.HarnessTool{&cache15Build{clock: fixture.clock}, &cache15Publish{repo: repo}} {
		tools[tool.Name()] = &sidecar.HarnessToolSpec{Name: tool.Name(), Profiles: []sidecar.HarnessProfile{sidecar.HarnessProfileLocal},
			New: func(*sidecar.Harness) (sidecar.HarnessTool, error) { return tool, nil }}
	}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{
		Journal: journal, Writer: record.Writer(), Runs: runs, Version: sidecar.Version, Catalog: dana.Router.Catalog,
	})
	settings := sidecar.DefaultHarnessSettings()
	settings.RetryCount = 0
	// one job_wait may span the three-hour build
	settings.AgentWaitMaxTimeout = 4 * time.Hour
	fixture.harness, err = sidecar.NewHarness(&sidecar.HarnessArgs{
		Settings: settings, Clock: fixture.clock, Router: dana.Router, Journal: sources.Journal, Observer: sources.Observer, Runs: runs,
		Gate: running, Approvals: &cache15Approvals{gate: gate, record: record}, Acks: dana.Acks, WorkspaceParent: t.TempDir(),
		Skill: cache15Skill{}, Tools: tools,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fixture.harness.Close)
	sources.Bind(fixture.harness)
	return fixture
}

// A new agent of Dana's, whose tasks are builds. Its waits have no history of their own.
func (self *cache15Case) agent(ctx context.Context, name string) *cache15Agent {
	self.t.Helper()
	return self.agentOn(ctx, name, cacheStackMarkedModel)
}

func (self *cache15Case) agentOn(ctx context.Context, name string, model string) *cache15Agent {
	self.t.Helper()
	agent, err := self.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
		Name: name, Task: string(sidecar.PickerBuild), Model: model, Tools: []string{cache15BuildTool, cache15PublishTool, sidecar.HarnessToolJobWait},
	})
	if err != nil {
		self.t.Fatal(err)
	}
	opened := &cache15Agent{HarnessAgent: agent, stops: make(chan string, 16)}
	// one agent's events come one at a time
	failure := ""
	agent.Subscribe(func(event *sidecar.HarnessEvent) {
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

// Lets count renewals go out, each at its time after the request before it, and answers them.
func (self *cache15Case) renewals(ctx context.Context, name string, count int) []*computetest.FakeInferenceCall {
	t := self.t
	t.Helper()
	calls := self.world.provider.Calls()
	head := calls[len(calls)-1]
	pings := []*computetest.FakeInferenceCall{}
	for index := range count {
		before := calls[len(calls)-1]
		due := before.Started.Add(cache15PingAfter)
		at := self.clock.await(t, ctx, due.Add(-cache15Slack), due.Add(cache15Slack), fmt.Sprintf("%s's renewal %d", name, index+1))
		self.clock.AdvanceTo(at)
		calls = self.calls(ctx, len(calls)+1)
		ping := calls[len(calls)-1]
		if gap := ping.Started.Sub(before.Started); gap < cache15PingAfter-cache15Slack || self.world.settings.Lifetime <= gap {
			t.Fatalf("%s's renewal %d started %s after the request before it, want near %s", name, index+1, gap, cache15PingAfter)
		}
		checkCache15Ping(t, fmt.Sprintf("%s's renewal %d", name, index+1), ping, head)
		pings = append(pings, ping)
	}
	return pings
}

// With the switch Off a wait's series is timed as ever, ends at its first look and sends nothing. Moves the clock to that
// look, which comes before the head's end, and has the broker answer Dana's device once more: a renewal sent there
// would have had its authorization by then, and none has.
func (self *cache15Case) offLook(ctx context.Context, name string) {
	t := self.t
	t.Helper()
	calls := self.world.provider.Calls()
	due := calls[len(calls)-1].Started.Add(cache15PingAfter)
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

func (self *cache15Case) prompt(ctx context.Context, agent sidecar.HarnessAgent, text string) {
	self.t.Helper()
	promptUserDirectHarness(self.t, ctx, agent, text)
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
		self.t.Fatalf("%s never settled: %v", agent.Name(), ctx.Err())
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
	agent := self.agentOn(ctx, "sealed-build", teeWorldModel)
	waits, renewals := cache15Waits(agent), self.clock.renewals()
	started := self.clock.Now()
	self.prompt(ctx, agent, fmt.Sprintf("Start the %d-minute build and wait for it.", minutes))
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
	self.clock.AdvanceTo(started.Add(minutes*time.Minute + 2*cache15Slack))
	self.idle(ctx, agent)
	if resumed := chutes.Calls(); len(resumed) < 3 || !bytes.Contains(resumed[2].Body, []byte(cache15Notice)) {
		// the build's notice came once that call had gone, and starts one more
		self.idle(ctx, agent)
		count++
	}
	for index, gap := range []time.Duration{11 * time.Minute, 38 * time.Minute} {
		self.clock.Advance(gap)
		self.prompt(ctx, agent, fmt.Sprintf("Note scene %d.", index+1))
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
	agent.Close()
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
		agent := self.agent(ctx, scenario.name)
		self.prompt(ctx, agent, "Publish the running order to everyone's shared instructions.")
		self.idle(ctx, agent)
		asked := self.calls(ctx, count+2)
		parked := self.harness.ParkedCalls(agent.Run().Id())
		if len(parked) != 1 || parked[0].ToolName != cache15PublishTool || parked[0].ApprovalId == (sidecar.Id{}) {
			t.Fatalf("%s's call was not parked for Dana: %+v", scenario.name, parked)
		}
		if time.Hour <= scenario.after {
			self.untimed(ctx, agent)
		}
		waited := asked[len(asked)-1].Started
		pings := self.renewals(ctx, scenario.name, scenario.pings)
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
			self.offLook(ctx, scenario.name)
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
			t.Fatalf("%s went on without what Dana approved", scenario.name)
		}
		if missed := resumed.Usage.CachedInputTokens == 0; missed != (self.off || scenario.pings == cache15PingBound) {
			t.Fatalf("%s's call after the approval read %d tokens from the cache after %d renewals", scenario.name, resumed.Usage.CachedInputTokens, scenario.pings)
		}
		if parked := self.harness.ParkedCalls(agent.Run().Id()); len(parked) != 0 {
			t.Fatalf("%s still waits on %d calls after Dana's decision", scenario.name, len(parked))
		}
		agent.Close()
	}
}

// Dana gives agent's run no deadline, as her card for it offers. A run has an hour from her prompt where she says nothing,
// and goes no further once that has passed (section 35.9), so one whose wait is longer needs her word.
func (self *cache15Case) untimed(ctx context.Context, agent *cache15Agent) {
	t := self.t
	t.Helper()
	shown, err := self.harness.Deadline(agent.Id(), agent.Run().Id())
	if err != nil {
		t.Fatal(err)
	}
	if due := shown.Due.Sub(shown.Requested); due != time.Hour || shown.Source != sidecar.HarnessDeadlineDefault {
		t.Fatalf("%s's run has %s by %q, want an hour by default", agent.Name(), due, shown.Source)
	}
	changed, err := self.harness.ChangeDeadline(ctx, agent.Id(), agent.Run().Id(), sidecar.HarnessDeadlineChange{Revision: shown.Revision, Remove: true})
	if err != nil {
		t.Fatalf("Dana gives %s no deadline: %v", agent.Name(), err)
	}
	if !changed.Due.IsZero() || changed.Source != sidecar.HarnessDeadlineNone {
		t.Fatalf("%s's run still ends %s by %q", agent.Name(), changed.Due, changed.Source)
	}
}

// Dana approves the request on her other device, once it shows it.
func (self *cache15Case) approve(ctx context.Context, approver *sidecar.ApprovalApprover, record *sidecar.SidecarRecord, approvalId sidecar.Id) {
	t := self.t
	t.Helper()
	if err := self.record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s5Wait(ctx, func() error {
		items, err := approver.Pending(ctx)
		if err != nil {
			return err
		}
		for _, item := range items {
			if item.ApprovalId == approvalId && item.Channel == protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE && item.Render != nil && item.Render.Whole() {
				return nil
			}
		}
		return errors.New("the request has not reached Dana's other device")
	}); err != nil {
		t.Fatal(err)
	}
	if err := approver.Decide(ctx, approvalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("Dana approves on her other device: %v", err)
	}
	if err := record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := self.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
}

// Two steps that wait on a build: the head of the 25-minute one is held by five renewals that cost less than the
// rewrite they save, and the 3-hour one's is left to lapse and written once more.
func (self *cache15Case) checkBuilds(ctx context.Context) {
	t := self.t
	t.Helper()
	for _, scenario := range []struct {
		minutes int
		pings   int
	}{{minutes: 25, pings: 5}, {minutes: 180}} {
		// three hours pay for no renewal, so nothing is timed; a wait that would pay is timed whatever the switch says
		pays := 0 < scenario.pings
		if self.off {
			scenario.pings = 0
		}
		name := fmt.Sprintf("the %d-minute build", scenario.minutes)
		count := len(self.world.provider.Calls())
		agent := self.agent(ctx, fmt.Sprintf("build-%d", scenario.minutes))
		waits, renewals := cache15Waits(agent), self.clock.renewals()
		started := self.clock.Now()
		self.prompt(ctx, agent, fmt.Sprintf("Start the %d-minute build and wait for it.", scenario.minutes))
		// the answer that begins the wait takes a minute, so a renewal timed from its end would come too late
		self.takeTime(ctx, agent, time.Minute)
		select {
		case <-waits:
		case <-ctx.Done():
			t.Fatalf("%s: the agent never waited on it: %v", name, ctx.Err())
		}
		asked := self.calls(ctx, count+2)
		if self.stock.chaos && scenario.pings > 0 {
			before := int(self.stock.seed % uint64(scenario.pings))
			self.renewals(ctx, name, before)
			cutCacheBroker(ctx, self.world.directComputeWorld, self.world.callCount, self.dana, fmt.Sprintf("renewal %d of %s", before+1, name))
			self.stock.faults++
			self.renewals(ctx, name, scenario.pings-before)
		} else {
			self.renewals(ctx, name, scenario.pings)
		}
		timed := scenario.pings
		if self.off && pays {
			self.offLook(ctx, name)
			timed = 1
		} else if pays {
			// the series looks once more past its last renewal, which the build's end comes before
			made := self.world.provider.Calls()
			next := made[len(made)-1].Started.Add(cache15PingAfter)
			self.clock.await(t, ctx, next.Add(-cache15Slack), next.Add(cache15Slack), name+"'s next look")
			timed++
		}
		if time.Hour <= time.Duration(scenario.minutes)*time.Minute {
			self.untimed(ctx, agent)
		}
		self.stepTo(started.Add(time.Duration(scenario.minutes)*time.Minute + 2*cache15Slack))
		count = len(asked) + scenario.pings + 1
		self.idle(ctx, agent)
		self.world.settles.await(t, ctx, count)
		after := count - 1
		if !bytes.Contains(self.world.provider.Calls()[after].Body, []byte(cache15Notice)) {
			// the build's notice came once that call had gone, and starts one more
			count++
			self.idle(ctx, agent)
		}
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
		agent.Close()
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
			self.prompt(ctx, agent, fmt.Sprintf(scenario.prompt, index+1))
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
		agent.Close()
	}
}
