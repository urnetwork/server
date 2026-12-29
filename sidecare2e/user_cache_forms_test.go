//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-21 and CACHE-22: what a run sends a provider that caches prefixes, read as the bytes that provider received.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The salt's own line, which opens the head so no other run's request shares its prefix.
var cache21DeskSaltLine = regexp.MustCompile(`^\[ur:[0-9a-f]{64}\]\n`)

const (
	userCache22Prompts = 6
)

// Dana's runs on models reached through Responses, whose providers bill instructions uncached: once on her ChatGPT plan
// and once on a priced seller. Each run's head is a developer message, the same bytes on every call, and from the second
// call on the provider reads it from its cache, so no charge holds it uncached again.
func TestE2eUserCache22(t *testing.T) {
	stock := readCache21DeskStock(t, "CACHE-22")
	closing := newCache21DeskClose(t, "CACHE-22", cache21DeskSellerMoney)
	requireUserSdkFixture(t)
	executable := cache21DeskUr(t)
	priced := &cache21DeskModel{part: "cache-responses", api: sidecar.InferApiResponses, efforts: []string{"low", "high"},
		inputPrice: 1_000_000, readPrice: 100_000, outputPrice: 5_000_000}
	runCache21DeskSellerCase(t, []*cache21DeskModel{priced}, nil, func(ctx context.Context, world *cache21DeskSeller) {
		t := world.t
		plan := newCache21DeskPlan(t, world.directComputeWorld)
		desk, caller := world.desk(ctx, executable, "dana-responses")
		plan.connect(ctx, t, caller)
		shown := uint64(0)
		for i, route := range []*cache21DeskRoute{plan.route(), world.route(priced)} {
			charged, runId := runUserCache22Route(ctx, t, desk, route, fmt.Sprintf("dana-notes-%d", i+1))
			if i == 0 && charged != 0 {
				t.Fatalf("the plan's calls were charged %d", charged)
			}
			shown += charged
			stock.at(ctx, desk, runId, uint64(i), 2)
		}
		plan.checkAnswered(t)
		world.checkCharges(ctx, caller, shown)
		closing.Screens().Says(cache21DeskLaptop, cache21DeskView, "Note 1 is saved.", "Note 6 is saved.")
		closing.finish(ctx, t)
		stock.finish(t)
	})
}

// Twelve calls of one run on route. Answers what the app showed them to cost, and the run.
func runUserCache22Route(ctx context.Context, t testing.TB, desk *cache21Desk, route *cache21DeskRoute, name string) (uint64, sidecar.Id) {
	t.Helper()
	canary := desk.world.T3().Net().Capture().CanaryText("CACHE-22 " + name)
	agent := desk.agent(&sidecar.HarnessAgentSpec{Name: name, Model: route.low, Tools: []string{"read", "write", sidecar.AgentToolWorkPlan}})
	cached, charges := uint64(0), []uint64{}
	for i := range userCache22Prompts {
		path, answer := fmt.Sprintf("note-%d.txt", i+1), fmt.Sprintf("Note %d is saved.", i+1)
		prompt := fmt.Sprintf("Save note %d.", i+1)
		if err := route.script(
			&cache21DeskAnswer{part: route.part, last: prompt, calls: cache21DeskPlanned(t, fmt.Sprint(i+1), "Save the note",
				cache21DeskCall(t, fmt.Sprintf("call-write-%d", i+1), "write", map[string]string{"path": path, "content": fmt.Sprintf("Note %d. %s", i+1, canary)}))},
			&cache21DeskAnswer{part: route.part, last: fmt.Sprintf("call-write-%d", i+1), text: answer},
		); err != nil {
			t.Fatal(err)
		}
		turn := desk.prompt(ctx, agent, prompt)
		if shown, misses := turn.answer(agent), turn.misses(agent); shown != answer || len(misses) != 0 {
			t.Fatalf("%s showed %q for prompt %d, its calls reading as %v", name, shown, i+1, misses)
		}
		turn.worked(t, agent)
		for _, event := range turn.of(agent, sidecar.HarnessEventUsage) {
			var read, charge uint64
			if !event.Decode("cachedTokens", &read) || !event.Decode("chargeNanoUsd", &charge) {
				t.Fatal("a call's usage names no cached tokens or no charge")
			}
			cached, charges = cached+read, append(charges, charge)
		}
	}
	requests := cache21DeskRequests(t, route.cache.Records())
	if len(requests) != 2*userCache22Prompts || len(charges) != len(requests) || route.remaining() != 0 {
		t.Fatalf("%s made %d calls and showed %d, wanted %d", name, len(requests), len(charges), 2*userCache22Prompts)
	}
	if reads := checkCache21DeskResponsesHead(t, route.cache, requests); cached != uint64(reads) {
		t.Fatalf("the app showed %d cached tokens for %s, the provider read %d", cached, name, reads)
	}
	// A priced call after the first costs less than its head alone would uncached.
	charged := uint64(0)
	for i, charge := range charges {
		charged += charge
		if head := uint64(requests[i].headTokens(route.cache)*route.inputPrice) / 1000; 0 < i && 0 < route.inputPrice && (charge == 0 || head <= charge) {
			t.Fatalf("call %d of %s was charged %d nano-USD, its head uncached is %d", i+1, name, charge, head)
		}
	}
	desk.recordedRun(ctx, agent.Run().Id(), route.recorded, len(requests))
	desk.close(agent)
	return charged, agent.Run().Id()
}

// Each request opens with the one developer message holding the head, and from the second on the provider reads
// everything the request before it held. Answers the tokens read.
func checkCache21DeskResponsesHead(t testing.TB, cache *computetest.FakePrefixCache, requests []*cache21DeskRequest) int64 {
	t.Helper()
	settings, total := cache.Settings(), int64(0)
	head := requests[0].input[0]
	for i, request := range requests {
		if instructions, ok := request.members["instructions"]; ok {
			t.Fatalf("request %d carries instructions of %d bytes", i+1, len(instructions))
		}
		role, text := request.head(t)
		if role != "developer" || !cache21DeskSaltLine.MatchString(text) || !bytes.Equal(request.input[0], head) {
			t.Fatalf("request %d opens with a %s message that is not the head behind its salt", i+1, role)
		}
		for _, item := range request.input[1:] {
			if bytes.Contains(item, []byte(`"role":"developer"`)) || bytes.Contains(item, []byte(`"role":"system"`)) {
				t.Fatalf("request %d holds a second head", i+1)
			}
		}
		usage := request.record.Usage
		if usage.UncachedInstructionTokenCount != 0 {
			t.Fatalf("request %d paid for %d uncached instruction tokens", i+1, usage.UncachedInstructionTokenCount)
		}
		total += usage.ReadTokenCount
		uncached := usage.InputTokenCount - usage.ReadTokenCount
		if i == 0 {
			if usage.ReadTokenCount != 0 {
				t.Fatal("the run's first call read another run's cache")
			}
			continue
		}
		before := requests[i-1].record.Prefix
		if !bytes.HasPrefix(request.record.Prefix, before) {
			t.Fatalf("request %d does not extend the %d bytes of the request before it", i+1, len(before))
		}
		// a provider caches whole tokens, so the last one a prefix only begins is not read
		whole := int64(len(before)) / int64(settings.TokenByteCount)
		headTokens := request.headTokens(cache)
		if usage.ReadTokenCount < whole-whole%settings.StepTokenCount ||
			usage.ReadTokenCount < headTokens-headTokens%settings.StepTokenCount || headTokens <= uncached {
			t.Fatalf("request %d read %d tokens of a prefix of %d behind a head of %d and paid full price for %d", i+1, usage.ReadTokenCount, whole, headTokens, uncached)
		}
	}
	return total
}

const (
	userCache21Plan        = "plan.txt"
	userCache21Helper      = "Count the lines of the plan."
	userCache21EffortBreak = "planned break (setting_change)"
)

// The members of a request that belong to its conversation, or that carry a value of their own on every call.
var userCache21Moving = []string{"input", "messages", "user", "metadata", "tool_choice"}

// Dana's runs on Messages, on Responses and on Chat Completions each start with their effort and tools and keep them,
// and send no other setting a provider counts in the prefix. Mid-run she raises the effort and a helper is held to one of the tools: on Messages and Responses both are said
// after everything already sent, so no byte the provider has cached moves, and on Chat Completions the effort is a break
// the run planned and names. On her ChatGPT plan the effort is the request's own setting too.
func TestE2eUserCache21(t *testing.T) {
	stock := readCache21DeskStock(t, "CACHE-21")
	closing := newCache21DeskClose(t, "CACHE-21", cache21DeskSellerMoney)
	requireUserSdkFixture(t)
	executable := cache21DeskUr(t)
	model := func(part string, api sidecar.InferApiForm) *cache21DeskModel {
		return &cache21DeskModel{part: part, api: api, efforts: []string{"low", "high"}, inputPrice: 1_000_000, readPrice: 100_000,
			writePrice: map[sidecar.InferApiForm]int64{sidecar.InferApiMessages: 1_250_000}[api], outputPrice: 5_000_000}
	}
	models := []*cache21DeskModel{model("cache-messages", sidecar.InferApiMessages), model("cache-responses", sidecar.InferApiResponses),
		model("cache-chat", sidecar.InferApiChatCompletions)}
	runCache21DeskSellerCase(t, models, nil, func(ctx context.Context, world *cache21DeskSeller) {
		t := world.t
		plan := newCache21DeskPlan(t, world.directComputeWorld)
		desk, caller := world.desk(ctx, executable, "dana-settings")
		plan.connect(ctx, t, caller)
		routes := []*cache21DeskRoute{plan.route()}
		for _, model := range models {
			routes = append(routes, world.route(model))
		}
		shown := uint64(0)
		for i, route := range routes {
			charged, runId := runUserCache21Route(ctx, t, desk, route, fmt.Sprintf("dana-planner-%d", i+1))
			shown += charged
			stock.at(ctx, desk, runId, uint64(i), uint64(len(routes)))
		}
		plan.checkAnswered(t)
		world.checkCharges(ctx, caller, shown)
		closing.Screens().Says(cache21DeskLaptop, cache21DeskView, "The plan is saved.", "Both readings agree.", "Monday is certain.")
		closing.finish(ctx, t)
		stock.finish(t)
	})
}

// One run on route. Answers what the app showed it cost, and its id.
func runUserCache21Route(ctx context.Context, t testing.TB, desk *cache21Desk, route *cache21DeskRoute, name string) (uint64, sidecar.Id) {
	t.Helper()
	// no company names an item for a change of effort on a person's plan, so there it is the next request's own setting
	inBand := route.api != sidecar.InferApiChatCompletions && !route.personal
	canary := desk.world.T3().Net().Capture().CanaryText("CACHE-21 " + name)
	agent := desk.agent(&sidecar.HarnessAgentSpec{Name: name, Model: route.low,
		Tools: []string{"read", "write", sidecar.AgentToolWorkPlan, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait}})
	shown := uint64(0)
	prompt := func(text, answer string, misses []string, answers ...*cache21DeskAnswer) *cache21DeskTurn {
		t.Helper()
		if err := route.script(append(answers, &cache21DeskAnswer{part: route.part, text: answer})...); err != nil {
			t.Fatal(err)
		}
		turn := desk.prompt(ctx, agent, text)
		if turn.answer(agent) != answer || route.remaining() != 0 {
			t.Fatalf("%s: %q was answered %q with %d answers left after\n%s", route.api, text, turn.answer(agent), route.remaining(), turn.results())
		}
		if labels := turn.misses(agent); fmt.Sprint(labels) != fmt.Sprint(misses) {
			t.Fatalf("%s: the calls after %q read as %v, wanted %v", route.api, text, labels, misses)
		}
		turn.worked(t, agent)
		shown += turn.charge(t)
		return turn
	}
	first := len(route.cache.Records())
	prompt("Save the plan.", "The plan is saved.", []string{}, &cache21DeskAnswer{part: route.part, last: "Save the plan.",
		calls: cache21DeskPlanned(t, "save", "Save the plan", cache21DeskCall(t, "call-save", "write",
			map[string]string{"path": userCache21Plan, "content": "Monday: rehearsal.\n" + canary + "\n"}))})
	// The model builds one input map in two key orders.
	reading := func(id, arguments string) []*computetest.ScriptedToolCall {
		return []*computetest.ScriptedToolCall{{Id: id, Name: "read", Arguments: fmt.Sprintf(arguments, userCache21Plan)}}
	}
	prompt("Read the plan back, twice.", "Both readings agree.", []string{},
		&cache21DeskAnswer{part: route.part, last: "Read the plan back, twice.", calls: reading("call-first", `{"limit": 2, "path": %q}`)},
		&cache21DeskAnswer{part: route.part, last: "call-first", calls: reading("call-second", `{"path": %q, "limit": 2}`)})
	calls, raised := 7, 5
	if !route.personal {
		calls, raised = 10, 8
		// A helper on the same model may only read. It tries to write all the same.
		helped := prompt("Have a helper count the lines.", "The plan has two lines.", []string{},
			&cache21DeskAnswer{part: route.part, last: "Have a helper count the lines.", calls: cache21DeskPlanned(t, "launch", "Have a helper count the lines",
				cache21DeskCall(t, "call-launch", sidecar.HarnessToolAgentLaunch, map[string]any{
					"name": name + "-helper", "model": route.low, "instructions": userCache21Helper, "tools": []string{"read"},
				}))},
			&cache21DeskAnswer{part: route.part, last: "call-launch", calls: []*computetest.ScriptedToolCall{
				cache21DeskCall(t, "call-wait", sidecar.HarnessToolAgentWait, map[string]string{"agent": name + "-helper"})}},
			&cache21DeskAnswer{part: route.part, last: userCache21Helper, calls: []*computetest.ScriptedToolCall{
				cache21DeskCall(t, "call-overwrite", "write", map[string]string{"path": userCache21Plan, "content": "Nothing."})}},
			&cache21DeskAnswer{part: route.part, last: "call-overwrite", text: "Two lines."},
			cache21DeskReview())
		refused := 0
		for _, event := range helped.events {
			var failed bool
			if event.Type == sidecar.HarnessEventToolExecutionEnd && event.Agent != agent.Id().String() && event.Decode("isError", &failed) && failed {
				refused += 1
			}
		}
		if refused != 1 {
			t.Fatalf("%s: %d of the helper's one write were refused", route.api, refused)
		}
	}
	// Dana raises the effort for the rest of the run.
	if err := desk.view.SetModel(agent.Id().String(), route.high); err != nil {
		t.Fatalf("%s: raise the effort: %v", route.api, err)
	}
	after := []string{}
	if !inBand && !route.personal {
		// a plan's calls have no price that a cache lowers, and no label
		after = append(after, userCache21EffortBreak)
	}
	prompt("Now think it over.", "The plan holds.", after)
	prompt("Is Monday certain?", "Monday is certain.", []string{})

	own, helper := []*cache21DeskRequest{}, []*cache21DeskRequest{}
	for _, request := range cache21DeskRequests(t, route.cache.Records()[first:]) {
		switch {
		case userCacheIsReview(request.record.Body):
			// a call of its own, with no head of the run's
		case bytes.Contains(request.record.Body, []byte("Save the plan.")):
			own = append(own, request)
		default:
			helper = append(helper, request)
		}
	}
	if helped := map[bool]int{false: 2}[route.personal]; len(own) != calls || len(helper) != helped {
		t.Fatalf("%s: Dana's run made %d calls and its helper %d", route.api, len(own), len(helper))
	}
	for i, request := range append(append([]*cache21DeskRequest{}, own...), helper...) {
		if held := request.unsent(t); 0 < len(held) {
			t.Fatalf("%s: request %d of the run and its helper sends the settings %v, which no run chooses", route.api, i+1, held)
		}
	}
	settings := route.cache.Settings()
	for i, request := range own {
		// Every setting is the first request's, the effort of Chat Completions apart.
		fixed, wanted := request.fixed(), own[0].fixed()
		if !inBand {
			setting, effort := "reasoning_effort", map[bool]string{false: `"low"`, true: `"high"`}[raised <= i]
			if route.api == sidecar.InferApiResponses {
				setting, effort = "reasoning", `{"effort":`+effort+`}`
			}
			if string(fixed[setting]) != effort {
				t.Fatalf("%s: request %d asks the effort %s, wanted %s", route.api, i+1, fixed[setting], effort)
			}
			delete(fixed, setting)
			delete(wanted, setting)
		}
		if !reflect.DeepEqual(fixed, wanted) || !bytes.Equal(request.members["tool_choice"], own[0].members["tool_choice"]) {
			t.Fatalf("%s: request %d changed a setting of the run: %s, wanted %s", route.api, i+1, fixed, wanted)
		}
		changes := 0
		for _, item := range request.input {
			if text, ok := route.effortChange(t, item); ok {
				changes += 1
				if !strings.Contains(text, "high") {
					t.Fatalf("%s: request %d changes the effort to %q", route.api, i+1, text)
				}
			}
		}
		if want := map[bool]int{true: 1}[inBand && raised <= i]; changes != want {
			t.Fatalf("%s: request %d holds %d changes of effort, wanted %d", route.api, i+1, changes, want)
		}
		if i == 0 {
			continue
		}
		// Everything the request before it held leads this one, and is read from the cache.
		before := own[i-1].record.Prefix
		whole := int64(len(before)) / int64(settings.TokenByteCount)
		if !bytes.HasPrefix(request.record.Prefix, before) || request.record.Usage.ReadTokenCount < whole-whole%settings.StepTokenCount {
			t.Fatalf("%s: request %d read %d tokens of the %d before it", route.api, i+1, request.record.Usage.ReadTokenCount, whole)
		}
	}
	if !route.personal {
		checkUserCache21Helper(t, route, own[0], helper[0])
	}
	// Both readings' input maps went back as the same bytes.
	readings := own[len(own)-1].arguments(t)
	if one := readings["call-first"]; one == "" || one != readings["call-second"] {
		t.Fatalf("%s: one input map went back as %q and %q", route.api, one, readings["call-second"])
	}
	// Her other device holds the run's calls and the helper's, each as it was sent. A review's call is in neither.
	helpers := desk.helperRuns(agent)
	if len(helpers)*2 != len(helper) {
		t.Fatalf("%s: %d helpers made %d calls", route.api, len(helpers), len(helper))
	}
	desk.recordedRun(ctx, agent.Run().Id(), route.recorded, len(own))
	for _, runId := range helpers {
		desk.recordedRun(ctx, runId, route.recorded, 2)
	}
	desk.close(agent)
	return shown, agent.Run().Id()
}

// The helper is held to its one tool. Where the tools lead the prefix it lists all of the run's, so its head is the run's
// own and read from the cache, and on Responses allowed_tools names the one it may call.
func checkUserCache21Helper(t testing.TB, route *cache21DeskRoute, own, helper *cache21DeskRequest) {
	t.Helper()
	fixed, wanted := helper.fixed(), own.fixed()
	if route.api == sidecar.InferApiChatCompletions {
		tools := []json.RawMessage{}
		if err := json.Unmarshal(fixed["tools"], &tools); err != nil || len(tools) != 1 || !bytes.Contains(wanted["tools"], tools[0]) {
			t.Fatalf("%s: the helper lists %d tools: %v", route.api, len(tools), err)
		}
		delete(fixed, "tools")
		delete(wanted, "tools")
	}
	if !reflect.DeepEqual(fixed, wanted) {
		t.Fatalf("%s: the helper's settings are %s, wanted the run's %s", route.api, fixed, wanted)
	}
	// Messages' system text is one of its settings, the others' the first message.
	if route.api != sidecar.InferApiMessages && !bytes.Equal(helper.input[0], own.input[0]) {
		t.Fatalf("%s: the helper's head is not the run's", route.api)
	}
	step := route.cache.Settings().StepTokenCount
	if head := helper.headTokens(route.cache); helper.record.Usage.ReadTokenCount < head-head%step {
		t.Fatalf("%s: the helper read %d tokens of the run's head of %d", route.api, helper.record.Usage.ReadTokenCount, head)
	}
	if route.api != sidecar.InferApiResponses {
		return
	}
	var choice struct {
		Type  string `json:"type"`
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(helper.members["tool_choice"], &choice); err != nil || choice.Type != "allowed_tools" || len(choice.Tools) != 1 || choice.Tools[0].Name != "read" {
		t.Fatalf("%s: the helper's tools were narrowed as %s", route.api, helper.members["tool_choice"])
	}
}
