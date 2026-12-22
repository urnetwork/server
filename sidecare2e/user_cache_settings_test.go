//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-16: Dana's "Longer cache where it pays", on Auto and then Off. She reads the switch in the app and in
// `ur harness`, her agents make the same runs under each choice, and what the provider received is read byte for byte.
// The runs are CACHE-15's that would buy something: one whose calls come twelve minutes apart, on a model that sells a
// 5-minute and an hour's cache; one on an OpenAI model before GPT-5.6, which caches on its own and takes a retention;
// and a wait of 23 minutes for Dana's answer. Under Auto each buys what it should, which is what makes Off's nothing
// mean something.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	cache16Line = "Keeps a cached prompt at a provider up to an hour where that saves money. OpenAI may keep it up to 24 hours in GPU-local storage and Gemini up to 12 hours on SSD on their own; Off asks them for the shortest."
	// The type of work the signed policy has a prior for: a person answers nine times in ten before the next expiry.
	cache16Task = string(sidecar.PickerBuild)
	// A renewal goes out this long after the request before it began, a tenth of the 5 minutes before it lapses.
	cache16PingGap   = 270 * time.Second
	cache16PingCount = 5
	// What the calls around a wait may take on the wire.
	cache16Slack    = 25 * time.Second
	cache16Question = "Which arrangement should the rehearsal use?"
	cache16Answered = "The rehearsal uses the second arrangement."
)

// The world of the case: the cache stack's, and Dana's app, terminal and agents on her laptop.
type cache16World struct {
	*cacheStackWorld
	dana    *directComputeCaller
	phone   *directComputeCaller
	desk    *cacheDesk
	view    *sdk.SidecarHarness
	screen  *cacheTeeScreen
	harness *sidecar.Harness
	// one in every message Dana sends, which no server may see
	canary string
}

// The calls one choice's runs made, in order.
type cache16Runs struct {
	gaps   []*computetest.FakeInferenceCall
	openAi []*computetest.FakeInferenceCall
	wait   []*computetest.FakeInferenceCall
}

// The stack world's changes, with a Responses model that caches on its own, as OpenAI's do before GPT-5.6, and agents
// that wait for an answer instead of going on without it.
func (self *cache16World) extend(t testing.TB, clock *directFixtureClock) *directComputeExtension {
	t.Helper()
	extension := self.cacheStackWorld.extend(t, clock, cache16Answer)
	automatic, err := computetest.NewFakePrefixCache(computetest.DefaultFakePrefixCacheSettings(computetest.FakePrefixCacheResponses), clock)
	if err != nil {
		t.Fatal(err)
	}
	provider, catalog, device := extension.provider, extension.catalog, extension.device
	extension.provider = func(args *computetest.FakeInferenceProviderArgs) {
		provider(args)
		args.Caches[sidecar.InferApiResponses] = automatic
	}
	extension.device = func(settings *sidecar.SidecarSettings) {
		device(settings)
		settings.Harness.AskAndContinue = false
		// An open run renews its session's lease every 30 seconds of the harness's clock, which the case moves by minutes
		// at a time: the lease outlasts the case instead of lapsing in one move, as it would on a device left asleep.
		settings.Harness.SessionClaimDuration, settings.Harness.SessionClaimMaxDuration = 24*time.Hour, 24*time.Hour
		settings.Harness.SessionClaimRenewAfter = 12 * time.Hour
	}
	extension.catalog = func(model *protocol.InferCatalogModel) {
		catalog(model)
		if model.Model == cacheStackBreakpointPart {
			model.Cache.Mode = protocol.InferCatalogCacheMode_INFER_CATALOG_CACHE_MODE_AUTOMATIC
			// neither lifetime costs a write more than its input
			model.Cache.Lifetimes = []*protocol.InferCatalogCacheLifetime{
				{Seconds: int64(self.cacheStackWorld.settings.Lifetime.Seconds())}, {Seconds: int64((24 * time.Hour).Seconds())},
			}
		}
	}
	return extension
}

// The provider's answers: a renewal's one token, the waiting run's question, and one line for anything else.
func cache16Answer(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
	switch {
	case call.MaxTokens == 1:
		return &computetest.FakeInferenceTurn{Deltas: []string{"."}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 1}}
	case bytes.Contains(call.Body, []byte(cache16Question)) && !bytes.Contains(call.Body, []byte(`"tool_result"`)):
		arguments, _ := json.Marshal(map[string]any{"questions": []map[string]any{{
			"question": cache16Question, "header": "Arrangement", "options": []map[string]string{
				{"label": "First", "description": "The arrangement of the first rehearsal."},
				{"label": "Second", "description": "The arrangement of the second rehearsal."},
			},
		}}})
		return &computetest.FakeInferenceTurn{Usage: &computetest.FakeInferenceUsage{OutputTokens: 40}, ToolCalls: []*computetest.ScriptedToolCall{{
			Id: "toolu_arrangement", Name: sidecar.HarnessToolAskPerson, Arguments: string(arguments),
		}}}
	}
	return &computetest.FakeInferenceTurn{Deltas: []string{cache16Answered}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 12}}
}

// Enrolls Dana's laptop and phone, and starts her daemon, app and terminal on the laptop.
func (self *cache16World) enroll(ctx context.Context, executable string) {
	t := self.t
	t.Helper()
	callers, records := self.addDana(ctx, "dana-cache-longer", 2)
	self.dana, self.phone = callers[0], callers[1]
	// an agent asks a person only from a turn its signed record already holds
	if err := records[0].PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	running := self.dana.device.Sidecar()
	var err error
	if self.harness, err = running.Harness(); err != nil {
		t.Fatal(err)
	}
	self.harness.SetHost(userBotFileWorkspace(t.TempDir()))
	self.canary = self.serviceLog.CanaryText("a cache-longer message")
	self.T3().Net().Capture().Forbid("a cache-longer message", []byte(self.canary))
	methods := sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx})
	self.desk = newCacheDesk(t, ctx, executable, running, append(methods, sidecar.DaemonComputeDisclosureMethods(nil)...)...)
	if self.view, err = self.desk.app.NewHarness("{}"); err != nil {
		t.Fatal(err)
	}
	listener := self.view.AddListener(self.screen)
	t.Cleanup(listener.Close)
	notice := userDirectDisclosureView(t, ctx, running, 2, 0)
	if output, err := answerUserCliPrompt(t, self.desk.cli.command(ctx, self.desk.cli.executable, "disclosures", "ack", directFixtureDisclosure),
		strings.TrimSpace(notice.TerminalText()), `type "I understand"`, sidecar.HarnessDisclosureAcknowledgment,
		func() { requireUserDirectCalls(t, self.directComputeWorld, 0) }); err != nil {
		t.Fatalf("acknowledge the provider's disclosure: %q, %v", output, err)
	}
	// the agent whose terminal Dana types the switch's command in
	if _, err := self.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "cache-switch", Model: cacheStackMarkedModel}); err != nil {
		t.Fatal(err)
	}
}

// The switch as the app and the terminal both show it, and as the phone reads it from the member's signed config.
func (self *cache16World) checkChoice(ctx context.Context, mode string) {
	t := self.t
	t.Helper()
	raw, err := self.desk.app.Models().Settings()
	if err != nil {
		t.Fatal(err)
	}
	state := &sidecar.InferModelsSettings{}
	if err := json.Unmarshal([]byte(raw), state); err != nil || state.Unreadable || state.CacheLonger != mode || state.CacheLongerLine != cache16Line {
		t.Fatalf("the app shows the switch as %q with the line %q, want %q: %v", state.CacheLonger, state.CacheLongerLine, mode, err)
	}
	command := self.desk.cli.command(ctx, self.desk.cli.executable, "harness", "--agent=cache-switch")
	command.Stdin = strings.NewReader("/cache-longer\n")
	output, err := runUserCliWithoutTty(command)
	if err != nil || !strings.Contains(string(output), "Longer cache where it pays is "+mode+". "+cache16Line) {
		t.Fatalf("ur harness shows the switch as %q, want %q: %v", output, mode, err)
	}
	// a phone that cannot read the choice takes Off, so what it read is checked too
	userRecoveryWait(ctx, t, "Dana's phone to read "+mode, func() (bool, error) {
		phone := self.phone.device.Sidecar()
		store, err := phone.MemberHarnessConfig()
		if err != nil {
			return false, err
		}
		config, err := store.Read(ctx)
		if err != nil {
			return false, nil
		}
		raw, set := config.Key("harness", "cache_longer")
		return phone.HarnessCacheLonger(ctx) == mode && set == (mode == sidecar.HarnessCacheLongerOff) && (!set || string(raw) == `"off"`), nil
	})
}

// Dana's switch to Off in the app, after two edits the app must refuse, signed by her laptop.
func (self *cache16World) turnOff(ctx context.Context) {
	t := self.t
	t.Helper()
	models := self.desk.app.Models()
	for _, change := range []string{`{"cache_longer":"yes"}`, `{"cache_longer":"off","tee_only":false}`} {
		if err := models.SetSettings(change); err == nil {
			t.Fatalf("the app took %s", change)
		}
	}
	if err := models.SetSettings(`{"cache_longer":"off"}`); err != nil {
		t.Fatal(err)
	}
	running := self.dana.device.Sidecar()
	store, err := running.MemberHarnessConfig()
	if err != nil {
		t.Fatal(err)
	}
	config, err := store.Read(ctx)
	if err != nil || config == nil || config.Source != sidecar.MemberHarnessConfigSourceFile || config.WriterSidecarId != running.Identity().SidecarId {
		t.Fatalf("Dana's choice is not in her signed config: %+v, %v", config, err)
	}
	if raw, found := config.Key("harness", "cache_longer"); !found || string(raw) != `"off"` {
		t.Fatalf("harness.cache_longer reads %s", raw)
	}
}

// An agent whose task is to build, open in the app.
func (self *cache16World) openAgent(ctx context.Context, name string, model string) sidecar.HarnessAgent {
	t := self.t
	t.Helper()
	agent, err := self.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: model, Task: cache16Task})
	if err != nil {
		t.Fatal(err)
	}
	if id, err := self.view.NewAgent(fmt.Sprintf(`{"name":%q}`, name)); err != nil || id != agent.Id().String() {
		t.Fatalf("the app opened %q for %s: %v", id, name, err)
	}
	return agent
}

// Waits for the app to show agent's run settled, and for the agent to be ready for the next message.
func (self *cache16World) awaitSettled(ctx context.Context, agent sidecar.HarnessAgent) {
	self.t.Helper()
	select {
	case <-self.screen.settled:
	case <-ctx.Done():
		self.FailProgress(self.t, "wait for the app to show "+agent.Name()+" settled", ctx.Err(), nil)
	}
	self.screen.checkAnswered(self.t, len(self.screen.of(sidecar.HarnessEventAgentSettled)))
	if err := agent.WaitForIdle(ctx); err != nil {
		self.t.Fatal(err)
	}
}

// One run in the app: a message, another a minute later, then the rest twelve minutes apart, each from an earlier
// call's start.
func (self *cache16World) appRun(ctx context.Context, name string, model string, count int) []*computetest.FakeInferenceCall {
	t := self.t
	t.Helper()
	before := len(self.provider.Calls())
	agent := self.openAgent(ctx, name, model)
	for step := range count {
		switch step {
		case 0:
		case 1:
			self.harnessClock.Advance(time.Minute)
		default:
			self.harnessClock.Advance(12 * time.Minute)
		}
		if err := self.view.Prompt(agent.Id().String(), fmt.Sprintf("Rehearsal note %d for %s: %s.", step+1, name, self.canary)); err != nil {
			t.Fatalf("send from the app: %v", err)
		}
		self.awaitSettled(ctx, agent)
	}
	calls := self.provider.Calls()[before:]
	if len(calls) != count {
		t.Fatalf("%s made %d calls for %d messages", name, len(calls), count)
	}
	return calls
}

// Waits for the broker to have settled count calls: the provider's calls by then, which must be no more.
func (self *cache16World) awaitCalls(ctx context.Context, count int) []*computetest.FakeInferenceCall {
	self.t.Helper()
	self.settles.await(self.t, ctx, count)
	calls := self.provider.Calls()
	if len(calls) != count {
		self.t.Fatalf("the provider took %d calls, want %d", len(calls), count)
	}
	return calls
}

// The one question agent waits on, as the app shows it.
func (self *cache16World) question(ctx context.Context, agent sidecar.HarnessAgent) *sidecar.HarnessQuestionRequest {
	t := self.t
	t.Helper()
	cards := []*sidecar.HarnessQuestionRequest{}
	settled := len(self.screen.of(sidecar.HarnessEventAgentSettled))
	userRecoveryWait(ctx, t, "the app to show the agent's question", func() (bool, error) {
		if settled < len(self.screen.of(sidecar.HarnessEventAgentSettled)) {
			for _, event := range self.screen.of(sidecar.HarnessEventToolExecutionEnd) {
				var result json.RawMessage
				event.Decode("result", &result)
				t.Logf("a tool answered %.600s", result)
			}
			t.Fatalf("%s went on without asking Dana", agent.Name())
		}
		raw, err := self.view.PendingQuestions(agent.Id().String(), agent.Run().Id().String())
		if err != nil {
			return false, err
		}
		cards = []*sidecar.HarnessQuestionRequest{}
		return raw != "" && json.Unmarshal([]byte(raw), &cards) == nil && len(cards) == 1, nil
	})
	if !cards[0].Attended || cards[0].Working || len(cards[0].Questions) != 1 || cards[0].Questions[0].Question != cache16Question {
		t.Fatalf("the app shows %+v", cards[0])
	}
	return cards[0]
}

// A run that asks Dana and waits 23 minutes for her to answer in the app. A renewal's timer is set whatever the choice,
// which is read as it fires; with renewals bought, each is answered before the next is timed.
func (self *cache16World) waitRun(ctx context.Context, name string, renewed bool) []*computetest.FakeInferenceCall {
	t, clock := self.t, self.harnessClock
	t.Helper()
	before := len(self.provider.Calls())
	agent := self.openAgent(ctx, name, cacheStackMarkedModel)
	if err := self.view.Prompt(agent.Id().String(), "Settle this first: "+cache16Question+" "+self.canary); err != nil {
		t.Fatalf("send from the app: %v", err)
	}
	card := self.question(ctx, agent)
	calls := self.awaitCalls(ctx, before+1)
	asked := calls[before].Started
	for ping := range cache16PingCount {
		if ping == 0 || renewed {
			due := calls[len(calls)-1].Started.Add(cache16PingGap)
			clock.AdvanceTo(clock.await(t, ctx, due.Add(-cache16Slack), due.Add(cache16Slack), fmt.Sprintf("%s's renewal %d", name, ping+1)))
		} else {
			clock.Advance(cache16PingGap)
		}
		if renewed {
			calls = self.awaitCalls(ctx, before+2+ping)
		}
	}
	clock.AdvanceTo(asked.Add(23 * time.Minute))
	answer, err := json.Marshal(&sidecar.HarnessQuestionResponse{Id: card.Id, Answers: []sidecar.HarnessQuestionAnswer{{Question: 0, Choices: []int{1}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := self.view.RespondQuestion(agent.Id().String(), agent.Run().Id().String(), string(answer)); err != nil {
		t.Fatalf("answer in the app: %v", err)
	}
	self.awaitSettled(ctx, agent)
	want := before + 2
	if renewed {
		want += cache16PingCount
	}
	return self.awaitCalls(ctx, want)[before:]
}

// Every run of the case under one choice.
func (self *cache16World) runs(ctx context.Context, mode string) *cache16Runs {
	return &cache16Runs{
		gaps:   self.appRun(ctx, "gaps-"+mode, cacheStackMarkedModel, 4),
		openAi: self.appRun(ctx, "openai-"+mode, cacheStackBreakpointModel, 4),
		wait:   self.waitRun(ctx, "wait-"+mode, mode == sidecar.HarnessCacheLongerAuto),
	}
}

// Whether a request bought more than the shortest lifetime, and whether it is a renewal.
func cache16Bought(t testing.TB, call *computetest.FakeInferenceCall) (longer bool, ping bool) {
	t.Helper()
	if call.State != computetest.FakeInferenceCallFinished || call.Usage == nil {
		t.Fatalf("the provider ended a call as %s", call.State)
	}
	body := struct {
		Retention  *string         `json:"prompt_cache_retention"`
		ToolChoice json.RawMessage `json:"tool_choice"`
	}{}
	if err := json.Unmarshal(call.Body, &body); err != nil {
		t.Fatal(err)
	}
	switch call.Api {
	case sidecar.InferApiMessages:
		longer = bytes.Contains(call.Body, []byte(`"ttl"`))
		if longer != (0 < call.Usage.CacheLongWriteTokens) && call.Usage.CachedInputTokens == 0 {
			t.Fatalf("a call marked for an hour %t wrote %+v", longer, call.Usage)
		}
		if body.Retention != nil {
			t.Fatal("a Messages request carries a retention")
		}
	case sidecar.InferApiResponses:
		if body.Retention == nil || *body.Retention != "in_memory" && *body.Retention != "24h" {
			t.Fatalf("a request to an OpenAI model before GPT-5.6 states no retention: %.300s", call.Body)
		}
		longer = *body.Retention == "24h"
	default:
		t.Fatalf("a call went to %s", call.Api)
	}
	return longer, call.MaxTokens == 1
}

// Under Auto the calls after a long gap ask for the longer lifetime, and a wait is renewed until Dana answers.
func checkCache16Auto(t testing.TB, runs *cache16Runs) {
	t.Helper()
	for _, run := range [][]*computetest.FakeInferenceCall{runs.gaps, runs.openAi} {
		for index, call := range run {
			if longer, ping := cache16Bought(t, call); longer != (index >= 2) || ping {
				t.Fatalf("call %d on %s bought a longer lifetime %t, renewal %t", index+1, call.DeclaredModel, longer, ping)
			}
		}
	}
	// the hour bought at the third call is what the fourth reads, twelve minutes later
	if runs.gaps[2].Usage.CacheLongWriteTokens == 0 || runs.gaps[3].Usage.CachedInputTokens < runs.gaps[2].Usage.CacheLongWriteTokens {
		t.Fatalf("the hour's lifetime wrote %+v and gave back %+v", runs.gaps[2].Usage, runs.gaps[3].Usage)
	}
	last := len(runs.wait) - 1
	for index, call := range runs.wait {
		longer, ping := cache16Bought(t, call)
		// the run's one gap, the wait of 23 minutes, pays for an hour from the call after it on
		if longer != (index == last) || ping != (0 < index && index < last) {
			t.Fatalf("the waiting run's call %d bought a longer lifetime %t, renewal %t", index+1, longer, ping)
		}
		// a renewal is the head and one word after it, which is all it can write
		if ping && (call.Usage.CachedInputTokens < 1024 || call.Usage.InputTokens-call.Usage.CachedInputTokens > 128 || bytes.Contains(call.Body, []byte(cache16Question))) {
			t.Fatalf("renewal %d used %+v, or carried the conversation", index, call.Usage)
		}
	}
	if runs.wait[last].Usage.CachedInputTokens == 0 {
		t.Fatalf("the renewed prefix was not read after the wait: %+v", runs.wait[last].Usage)
	}
}

// Off, nothing longer is bought and nothing is sent while a run waits, so each long gap is a miss written again.
func checkCache16Off(t testing.TB, runs *cache16Runs) {
	t.Helper()
	for _, run := range [][]*computetest.FakeInferenceCall{runs.gaps, runs.openAi, runs.wait} {
		for index, call := range run {
			if longer, ping := cache16Bought(t, call); longer || ping || call.Usage.CacheLongWriteTokens != 0 {
				t.Fatalf("Off, call %d on %s bought a longer lifetime %t, renewal %t: %+v", index+1, call.DeclaredModel, longer, ping, call.Usage)
			}
		}
	}
	for name, call := range map[string]*computetest.FakeInferenceCall{"third": runs.gaps[2], "fourth": runs.gaps[3], "answered": runs.wait[1]} {
		if call.Usage.CachedInputTokens != 0 || call.Usage.CacheWriteTokens == 0 {
			t.Fatalf("Off, the %s call found a cache kept past its 5 minutes: %+v", name, call.Usage)
		}
	}
}

// Each call is one charge at the listed prices, a longer write at its own, and the balance holds the rest.
func (self *cache16World) checkCharges(ctx context.Context) {
	t := self.t
	t.Helper()
	calls := self.provider.Calls()
	self.settles.await(t, ctx, len(calls))
	requireUserDirectCalls(t, self.directComputeWorld, len(calls))
	prices := self.cacheStackWorld.settings
	want, spent := []int64{}, int64(0)
	for _, call := range calls {
		usage := call.Usage
		longWrite := prices.LongWritePrice
		write := prices.WritePrice
		if call.Api == sidecar.InferApiResponses {
			write, longWrite = prices.InputPrice, prices.InputPrice
		}
		fresh := usage.InputTokens - usage.CachedInputTokens - usage.CacheWriteTokens - usage.CacheLongWriteTokens
		amount := (int64(fresh)*prices.InputPrice + int64(usage.CachedInputTokens)*prices.ReadPrice + int64(usage.CacheWriteTokens)*write +
			int64(usage.CacheLongWriteTokens)*longWrite + int64(usage.OutputTokens)*prices.OutputPrice) / 1000
		want = append(want, amount)
		spent += amount
	}
	self.book(ctx, self.dana.device.Sidecar().Identity().NetworkId, len(calls))
	client := self.client(self.dana.device)
	got, charged := []int64{}, map[sidecar.Id]bool{}
	for cursor := ""; ; {
		page, err := client.Charges(ctx, cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range page.Charges {
			if charged[row.Charge.ChargeId] || row.Charge.Kind != sidecar.ComputeChargeKindInference {
				t.Fatalf("an unexpected charge: %+v", row.Charge)
			}
			charged[row.Charge.ChargeId] = true
			got = append(got, row.Charge.AmountNanoUsd)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("the network paid %v for %v", got, want)
	}
	balance, err := client.Balance(ctx)
	if err != nil || balance.BalanceNanoUsd != prices.FundingNanoUsd-spent || balance.HeldNanoUsd != 0 {
		t.Fatalf("the balance after %d spent: %+v, %v", spent, balance, err)
	}
}

func TestE2eUserCache16(t *testing.T) {
	qualification := cacheQualificationFor(t, "CACHE-16")
	executable := buildUserGatewayUr(t)
	settings := defaultCacheStackSettings()
	settings.HarnessClock, settings.PolicyLifetime = true, 48*time.Hour
	settings.Priors = []sidecar.ComputePolicyCachePrior{{TaskType: cache16Task, Observations: 10, WaitReturns: 9}}
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledgerWorld := newComputeLedgerWorld(t)
		defer ledgerWorld.Close()
		ctx, cancel := ledgerWorld.StepContext(t.Context(), settings.StepTimeout)
		defer cancel()
		clock := &directFixtureClock{}
		world := &cache16World{screen: &cacheTeeScreen{settled: make(chan struct{}, 64)}, cacheStackWorld: &cacheStackWorld{
			settings: settings, settles: &cacheStackSettles{count: sidecar.NewMonitorValue(0)}, harnessClock: newCacheStackClock(clock),
		}}
		world.directComputeWorld = newExtendedDirectComputeWorld(t, ctx, ledgerWorld, clock, world.extend(t, clock))
		world.enroll(ctx, executable)

		world.checkChoice(ctx, sidecar.HarnessCacheLongerAuto)
		checkCache16Auto(t, world.runs(ctx, sidecar.HarnessCacheLongerAuto))

		fault := qualification.fault(2)
		if fault == 0 {
			cutCacheBroker(ctx, world.directComputeWorld, world.callCount, world.dana, "Dana's choice")
			qualification.recovered()
		}
		world.turnOff(ctx)
		if fault == 1 {
			// the vault that carries the choice to the phone goes away as it is made
			if err := world.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			qualification.recovered()
		}
		world.checkChoice(ctx, sidecar.HarnessCacheLongerOff)
		checkCache16Off(t, world.runs(ctx, sidecar.HarnessCacheLongerOff))
		world.checkCharges(ctx)
		if refusals := world.provider.Refusals(); len(refusals) != 0 {
			t.Fatalf("the provider refused %d calls: %+v", len(refusals), refusals[0])
		}
		stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if findings := world.T3().Net().Capture().Scan(); len(findings) != 0 {
			t.Fatalf("a server holds Dana's message: %+v", findings[0])
		}
		if objects, keys, rows := stores.Counts(); objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
			t.Fatalf("the scan read %d objects, %d keys and %d rows, errors %v", objects, keys, rows, stores.Errors())
		}
		world.checkDirectLog(map[string]string{"the question": cache16Question, "the answer": cache16Answered, "a message": "Rehearsal note"})
	})
	qualification.report(t)
}
