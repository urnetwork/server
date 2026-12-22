//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-9's last Also: a provider that takes a tool's definition deferred. The agent is on a cheap model in a weak harness,
// which declares a few tools up front, and loads one more with tools_load. On a model that speaks Messages the load keeps
// the cached prefix, as the run's meter shows; on one that speaks Responses, which this build sends no deferral, the tool
// list goes again once. CACHE-16's world runs it: its two models, app, broker and ledger.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The tool the agent loads, which a weak harness doesn't declare up front.
	userBot9LoadTool   = "harness_runs"
	userBot9LoadPrompt = "How large are my runs?"
	userBot9LoadAnswer = "Your runs are small."
	userBot9LoadCall   = "toolu_load"
	userBot9RunsCall   = "toolu_runs"
	userBot9LoadBreak  = "planned break (tool_load)"
)

// The calls of one agent: a greeting, the load, the loaded tool's call, its answer, and a last message.
const (
	userBot9Greeted = iota
	userBot9Loading
	userBot9Loaded
	userBot9Answered
	userBot9Thanked
	userBot9LoadCalls
)

// The model's answers: it loads the tool for Sam's question, calls it, and then answers.
func userBot9LoadReply(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
	turn := &computetest.FakeInferenceTurn{Usage: &computetest.FakeInferenceUsage{OutputTokens: 20}}
	use := func(id string, name string, arguments string) *computetest.FakeInferenceTurn {
		turn.ToolCalls = []*computetest.ScriptedToolCall{{Id: id, Name: name, Arguments: arguments}}
		return turn
	}
	switch {
	case bytes.Contains(call.Body, []byte(userBot9RunsCall)):
		turn.Deltas = []string{userBot9LoadAnswer}
	case bytes.Contains(call.Body, []byte(userBot9LoadCall)):
		return use(userBot9RunsCall, userBot9LoadTool, `{}`)
	case bytes.Contains(call.Body, []byte(userBot9LoadPrompt)):
		return use(userBot9LoadCall, "tools_load", `{"names":["`+userBot9LoadTool+`"]}`)
	default:
		turn.Deltas = []string{"Good morning."}
	}
	return turn
}

// One run of the case in the app, and what the provider was sent for it.
func (self *cache16World) loadUserBot9(ctx context.Context, name string, model string) (sidecar.HarnessAgent, []*computetest.FakeInferenceCall) {
	t := self.t
	t.Helper()
	before := len(self.provider.Calls())
	agent := self.openAgent(ctx, name, model)
	if held := sidecar.HarnessAgentStrength(agent); held != sidecar.HarnessStrengthWeak {
		t.Fatalf("%s runs in the %s harness", name, held)
	}
	for _, text := range []string{"Good morning.", userBot9LoadPrompt, "Thank you."} {
		if err := self.view.Prompt(agent.Id().String(), text+" "+self.canary); err != nil {
			t.Fatalf("send from the app: %v", err)
		}
		self.awaitSettled(ctx, agent)
	}
	calls := self.provider.Calls()[before:]
	if len(calls) != userBot9LoadCalls {
		t.Fatalf("%s made %d calls, want %d", name, len(calls), userBot9LoadCalls)
	}
	self.readCount += len(calls)
	return agent, calls
}

// The meter the app shows of agent's run adds up what the provider served from its cache, call by call, and each call's
// label is want's, none but where a call is named there.
func (self *cache16World) checkUserBot9Meter(agent sidecar.HarnessAgent, calls []*computetest.FakeInferenceCall, want map[int]string) {
	t := self.t
	t.Helper()
	shown, inputSum, cachedSum := 0, uint64(0), uint64(0)
	metered := false
	for _, event := range self.screen.of(sidecar.HarnessEventUsage) {
		var input, cached uint64
		event.Decode("inputTokens", &input)
		event.Decode("cachedTokens", &cached)
		if event.Agent != agent.Id().String() {
			continue
		}
		if shown == len(calls) && 0 < input {
			t.Fatalf("the app showed the usage of a call of %s's that its provider never took", agent.Name())
		}
		// an event with no usage only settles the meter
		if 0 < input {
			call, label := calls[shown], ""
			if miss := event.CacheMiss(); miss != nil {
				label = miss.Text()
			}
			if input != call.Usage.InputTokens || cached != call.Usage.CachedInputTokens {
				t.Errorf("the app shows %d of %d tokens cached in call %d, the provider served %+v", cached, input, shown+1, call.Usage)
			}
			if label != want[shown] {
				t.Errorf("%s's call %d is labeled %q, want %q", agent.Name(), shown+1, label, want[shown])
			}
			shown++
			inputSum, cachedSum = inputSum+call.Usage.InputTokens, cachedSum+call.Usage.CachedInputTokens
		}
		if meter := event.TurnMeter(); meter != nil {
			if meter.RunInputTokens != inputSum || meter.RunCachedTokens != cachedSum {
				t.Errorf("after call %d the meter reads %q, the provider served %d of %d tokens from its cache", shown, meter.Text(), cachedSum, inputSum)
			}
			metered = metered || userBot9Loaded < shown
			t.Logf("%s's meter after call %d: %s", agent.Name(), shown, meter.Text())
		}
	}
	if shown != len(calls) || !metered {
		t.Fatalf("the app showed the usage of %d of %s's %d calls, and the meter after the load %t", shown, agent.Name(), len(calls), metered)
	}
}

// The loaded tool ran for agent, as the app shows it.
func (self *cache16World) checkUserBot9Ran(agent sidecar.HarnessAgent) {
	self.t.Helper()
	for _, event := range self.screen.of(sidecar.HarnessEventToolExecutionEnd) {
		id, failed := "", true
		event.Decode("toolCallId", &id)
		event.Decode("isError", &failed)
		if event.Agent != agent.Id().String() || id != userBot9RunsCall {
			continue
		}
		if failed {
			self.t.Fatalf("%s's loaded tool failed: %s", agent.Name(), event.Field("result"))
		}
		return
	}
	self.t.Fatalf("the app showed no call of %s's loaded tool", agent.Name())
}

// On Messages the loaded tool's definition is deferred at the end of the list, the load's result refers to it, no other
// byte moves, and so each call reads all the call before it sent from the cache.
func checkUserBot9Deferral(t testing.TB, calls []*computetest.FakeInferenceCall) {
	t.Helper()
	type listedTool struct {
		Name         string `json:"name"`
		DeferLoading bool   `json:"defer_loading"`
	}
	var tools []json.RawMessage
	system := ""
	for index, call := range calls {
		body := &cache11MessagesBody{}
		listed := []json.RawMessage{}
		if err := json.Unmarshal(call.Body, body); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(body.Tools, &listed); err != nil {
			t.Fatal(err)
		}
		if index == 0 {
			tools, system = listed, cache11Contents(t, body.System)[0].Text
		}
		if head := cache11Contents(t, body.System); len(head) != 1 || head[0].Text != system {
			t.Fatalf("call %d has another system text than the first", index+1)
		}
		loaded := userBot9Loaded <= index
		if len(listed) != len(tools)+map[bool]int{true: 1}[loaded] {
			t.Fatalf("call %d lists %d tools, the first %d", index+1, len(listed), len(tools))
		}
		for at, raw := range listed {
			tool := &listedTool{}
			if err := json.Unmarshal(raw, tool); err != nil {
				t.Fatal(err)
			}
			if at < len(tools) {
				if !bytes.Equal(raw, tools[at]) || tool.DeferLoading || tool.Name == userBot9LoadTool {
					t.Fatalf("call %d lists %.300s, the first call %.300s", index+1, raw, tools[at])
				}
			} else if tool.Name != userBot9LoadTool || !tool.DeferLoading {
				t.Fatalf("the load listed %.300s", raw)
			}
		}
		if references := bytes.Count(call.Body, []byte(`"tool_reference"`)); references != map[bool]int{true: 1}[loaded] {
			t.Fatalf("call %d refers to %d tools", index+1, references)
		}
		if index == 0 {
			continue
		}
		if sent := calls[index-1].Usage.InputTokens; call.Usage.CachedInputTokens < sent {
			t.Errorf("call %d read %d tokens from the cache, and the call before it had sent %d", index+1, call.Usage.CachedInputTokens, sent)
		}
	}

	// the load's result, as the call after it carries it
	body := &cache11MessagesBody{}
	if err := json.Unmarshal(calls[userBot9Loaded].Body, body); err != nil {
		t.Fatal(err)
	}
	last := body.Messages[len(body.Messages)-1]
	blocks := []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		ToolUseId string          `json:"tool_use_id"`
		Content   json.RawMessage `json:"content"`
	}{}
	if err := json.Unmarshal(last.Content, &blocks); err != nil {
		t.Fatal(err)
	}
	// the result holds the reference alone, and its words and the run's meter line follow it
	if last.Role != "user" || len(blocks) != 3 || blocks[0].Type != "tool_result" || blocks[0].ToolUseId != userBot9LoadCall ||
		string(blocks[0].Content) != `[{"tool_name":"`+userBot9LoadTool+`","type":"tool_reference"}]` ||
		blocks[1].Type != "text" || !strings.Contains(blocks[1].Text, "Loaded "+userBot9LoadTool) ||
		blocks[2].Type != "text" || !strings.HasPrefix(blocks[2].Text, "\n[sidecar] turn ") {
		t.Fatalf("the load came back to the model as %.900s", last.Content)
	}
}

// Without deferral the load sends the list again, the tool declared like any other, and that one call reads less than the
// call before it sent.
func checkUserBot9Listed(t testing.TB, calls []*computetest.FakeInferenceCall) {
	t.Helper()
	for index, call := range calls {
		body := struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}{}
		if err := json.Unmarshal(call.Body, &body); err != nil {
			t.Fatal(err)
		}
		declared := false
		for _, tool := range body.Tools {
			declared = declared || tool.Name == userBot9LoadTool
		}
		if declared != (userBot9Loaded <= index) || bytes.Contains(call.Body, []byte("defer_loading")) || bytes.Contains(call.Body, []byte("tool_reference")) {
			t.Fatalf("call %d declares the tool %t, or defers one", index+1, declared)
		}
	}
	if read, sent := calls[userBot9Loaded].Usage.CachedInputTokens, calls[userBot9Loading].Usage.InputTokens; sent*9/10 <= read {
		t.Fatalf("the load without deferral still read %d of %d tokens", read, sent)
	}
}

// The run's signed session, read on Dana's phone: the calls it made, each rebuilding to its signed request, which
// declares the loaded tool from the load on and says nothing of a deferral, and the loaded tool's own result.
func (self *cache16World) checkUserBot9LoadRecord(ctx context.Context, agent sidecar.HarnessAgent) {
	t := self.t
	t.Helper()
	record, err := self.dana.device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	userBot4Flush(ctx, t, record)
	phone, err := self.phone.device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := phone.Reader().Sync(ctx, self.dana.vaultId); err != nil {
		t.Fatalf("sync the record on the phone: %v", err)
	}
	view, err := phone.SessionReader().Open(ctx, self.dana.vaultId, agent.Run().Id())
	if err != nil || len(view.Calls) != userBot9LoadCalls {
		t.Fatalf("the phone holds %d calls of %s: %v", len(view.Calls), agent.Name(), err)
	}
	for index, call := range view.Calls {
		rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: view, Call: call})
		if err != nil || rebuilt.Check != sidecar.SessionCheckVerified || rebuilt.Request == nil {
			t.Fatalf("recorded call %d does not rebuild: %+v, %v", index+1, rebuilt, err)
		}
		request, err := json.Marshal(rebuilt.Request)
		if err != nil {
			t.Fatal(err)
		}
		declared, ran := false, false
		for _, tool := range rebuilt.Request.Tools {
			declared = declared || tool.Name == userBot9LoadTool
		}
		for _, message := range rebuilt.Request.Messages {
			ran = ran || message.ToolCallId == userBot9RunsCall
		}
		if declared != (userBot9Loaded <= index) || ran != (userBot9Answered <= index) ||
			bytes.Contains(request, []byte("defer_loading")) || bytes.Contains(request, []byte("tool_reference")) {
			t.Fatalf("recorded call %d declares the tool %t, holds its result %t, or names the deferral", index+1, declared, ran)
		}
	}
}

// Also: on a provider with deferred tool definitions, tools_load keeps the cached prefix, as the meter's cached tokens
// show.
func TestE2eUserBot9DeferredTools(t *testing.T) {
	qualification := cacheQualificationFor(t, "BOT-9")
	closing := qualification.close(t, &cacheRunChecks{
		once:   "the case holds the provider's calls to its runs', one for one (loadUserBot9, checkCharges)",
		money:  "the case holds each charge and the balance to the provider's usage at the listed prices, to the nano-USD (checkCharges)",
		record: "Dana's phone opens both signed runs and rebuilds each call (checkUserBot9LoadRecord)",
	})
	executable := cache21DeskUr(t)
	settings := defaultCacheStackSettings()
	settings.HarnessClock, settings.PolicyLifetime, settings.DeferredOutsidePrefix = true, 48*time.Hour, true
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledgerWorld := newComputeLedgerWorld(t)
		defer ledgerWorld.Close()
		ctx, cancel := ledgerWorld.StepContext(t.Context(), settings.StepTimeout)
		defer cancel()
		clock := &directFixtureClock{}
		world := &cache16World{screen: &cacheTeeScreen{settled: make(chan struct{}, 64)}, cacheStackWorld: &cacheStackWorld{
			settings: settings, settles: &cacheStackSettles{count: sidecar.NewMonitorValue(0)}, harnessClock: newCacheStackClock(clock),
		}}
		extension := world.extend(t, clock)
		provider, policy := extension.provider, extension.policy
		extension.provider = func(args *computetest.FakeInferenceProviderArgs) {
			provider(args)
			args.Respond = userBot9LoadReply
		}
		extension.policy = func(signed *sidecar.ComputePolicy) {
			policy(signed)
			for _, provider := range signed.Direct.Providers {
				for _, model := range provider.Models {
					// measured weak, and typed tools with it, so that the agent loads a tool where ur would do
					model.HarnessStrength, model.Measured = sidecar.HarnessStrengthWeak, true
					model.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-14", TypedTools: sidecar.HarnessSwitchOn}
				}
			}
		}
		world.directComputeWorld = newExtendedDirectComputeWorld(t, ctx, ledgerWorld, clock, extension)
		world.enroll(ctx, executable)

		deferred, calls := world.loadUserBot9(ctx, "sizes-deferred", cacheStackMarkedModel)
		checkUserBot9Deferral(t, calls)
		world.checkUserBot9Meter(deferred, calls, nil)

		switch qualification.fault(2) {
		case 0:
			cutCacheBroker(ctx, world.directComputeWorld, world.callCount, world.dana, "the second agent")
			qualification.recovered()
		case 1:
			if err := world.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			qualification.recovered()
		}

		listed, calls := world.loadUserBot9(ctx, "sizes-listed", cacheStackBreakpointModel)
		checkUserBot9Listed(t, calls)
		world.checkUserBot9Meter(listed, calls, map[int]string{userBot9Loaded: userBot9LoadBreak})

		for _, agent := range []sidecar.HarnessAgent{deferred, listed} {
			world.checkUserBot9Ran(agent)
			world.checkUserBot9LoadRecord(ctx, agent)
		}
		world.checkCharges(ctx)
		if refusals := world.provider.Refusals(); len(refusals) != 0 {
			t.Fatalf("the provider refused %d calls: %+v", len(refusals), refusals[0])
		}
		world.checkDirectLog(map[string]string{"the question": userBot9LoadPrompt, "the answer": userBot9LoadAnswer})
		closing.Screens().Says(cache21DeskLaptop, cache21DeskView, userBot9LoadPrompt, userBot9LoadAnswer)
		closing.finish(ctx, t)
	})
}
