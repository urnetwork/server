//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-16: Dana's "Longer cache where it pays", on Auto and then Off. She reads the switch in the app and in
// `ur harness`, her agents make the same runs under each choice, and what the provider received is read byte for byte.
// Three of the runs would buy something and are made under both: one whose calls come twelve minutes apart, on a model
// that sells a 5-minute and an hour's cache; one on an OpenAI model before GPT-5.6, which caches on its own and takes a
// retention; and a wait of 23 minutes for Dana's answer. Under Auto each buys what it should, which is what makes Off's
// nothing mean something. CACHE-15's own runs, whose Auto half that case holds, then repeat under Off: its builds of 25
// minutes and three hours, its approvals and its gaps.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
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
	cache16Slack = 25 * time.Second
	// How long Dana takes to answer a question.
	cache16Wait     = 23 * time.Minute
	cache16Question = "Which arrangement should the rehearsal use?"
	cache16Answered = "The rehearsal uses the second arrangement."
)

// The world of the case: the cache stack's, and Dana's app, terminal and agents on her laptop.
type cache16World struct {
	*cacheStackWorld
	dana   *directComputeCaller
	phone  *directComputeCaller
	record *sidecar.SidecarRecord
	// the phone's, on which she approves
	phoneRecord *sidecar.SidecarRecord
	desk        *cacheDesk
	view        *sdk.SidecarHarness
	screen      *cacheTeeScreen
	harness     *sidecar.Harness
	gate        *sidecar.ApprovalGate
	// one in every message Dana sends, which no server may see
	canary string
	// what CACHE-15's agents are answered, once their runs repeat
	model     *cache15Model
	repeating atomic.Bool
	// how many calls the runs read so far made
	readCount int
}

// The calls one choice's runs made, in order.
type cache16Runs struct {
	gaps   []*computetest.FakeInferenceCall
	openAi []*computetest.FakeInferenceCall
	wait   []*computetest.FakeInferenceCall
}

// The stack world's changes, with a Responses model that caches on its own, as OpenAI's do before GPT-5.6, and agents
// that wait for an answer instead of going on without it. CACHE-15's agents have their own model's answers.
func (self *cache16World) extend(t testing.TB, clock *directFixtureClock) *directComputeExtension {
	t.Helper()
	extension := self.cacheStackWorld.extend(t, clock, func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
		if self.repeating.Load() {
			return self.model.respond(call)
		}
		return cache16Answer(call)
	})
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
		// a copy, since her devices start from the same settings
		harness := *settings.Harness
		settings.Harness = &harness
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
		return &computetest.FakeInferenceTurn{Usage: &computetest.FakeInferenceUsage{OutputTokens: 40}, ToolCalls: []*computetest.ScriptedToolCall{{
			Id: "toolu_arrangement", Name: sidecar.HarnessToolAskPerson, Arguments: cacheQuestionArguments(cache16Question),
		}}}
	}
	return &computetest.FakeInferenceTurn{Deltas: []string{cache16Answered}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 12}}
}

// Enrolls Dana's laptop and phone, and starts her daemon, app and terminal on the laptop.
func (self *cache16World) enroll(ctx context.Context, executable string) {
	t := self.t
	t.Helper()
	callers, records := self.addDana(ctx, "dana-cache-longer", 2)
	self.dana, self.phone, self.record, self.phoneRecord = callers[0], callers[1], records[0], records[1]
	// an agent asks a person only from a turn its signed record already holds
	if err := records[0].PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	running := self.dana.device.Sidecar()
	var err error
	if self.gate, err = self.InstallApprovalGate(ctx, self.dana.device); err != nil {
		t.Fatal(err)
	}
	if self.harness, err = running.Harness(); err != nil {
		t.Fatal(err)
	}
	self.harness.SetHost(userBotFileWorkspace(t.TempDir()))
	self.canary = self.T3().Net().Capture().CanaryText("a cache-longer message")
	self.serviceLog.Forbid("a cache-longer message", []byte(self.canary))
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
	// a line of the line view: on a pipe without --plain it would be a prompt
	command := self.desk.cli.command(ctx, self.desk.cli.executable, "harness", "--plain", "--agent=cache-switch")
	command.Stdin = strings.NewReader("/cache-longer\n")
	output, err := runUserCliWithoutTty(command)
	switched := "Longer cache where it pays is " + mode + ". " + cache16Line
	if err != nil || !strings.Contains(string(output), switched) {
		t.Fatalf("ur harness shows the switch as %q, want %q: %v", output, mode, err)
	}
	screens := caseCloseRunning.Load().Screens()
	screens.Showed(cache21DeskLaptop, cacheRunSettings, state.CacheLongerLine)
	screens.Says(cache21DeskLaptop, cacheRunSettings, cache16Line)
	screens.Showed(cache21DeskLaptop, cacheRunTerminal, string(output))
	screens.Says(cache21DeskLaptop, cacheRunTerminal, switched)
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
	before, renewals := len(self.provider.Calls()), self.harnessClock.renewals()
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
	if timed := self.harnessClock.renewals() - renewals; len(calls) != count || timed != 0 {
		t.Fatalf("%s made %d calls for %d messages, and timed %d renewals while nothing of its waited", name, len(calls), count, timed)
	}
	self.checkRecord(ctx, agent, count)
	self.readCount += count
	return calls
}

// Dana's phone opens agent's run from her vault: every entry of it verifies, and it holds count model calls, none of
// them a renewal, which carries nothing of the run.
func (self *cache16World) checkRecord(ctx context.Context, agent sidecar.HarnessAgent, count int) {
	t := self.t
	t.Helper()
	userBot4Flush(ctx, t, self.record)
	view, err := userBot4Record(t, self.phone.device.Sidecar()).SessionReader().Open(ctx, self.dana.vaultId, agent.Run().Id())
	if err != nil {
		t.Fatalf("open %s's run on Dana's phone: %v", agent.Name(), err)
	}
	for _, node := range view.Nodes {
		if node.Invalid != nil || node.State != sidecar.RecordEntryLive {
			t.Fatalf("an entry of %s's signed run does not verify: %v", agent.Name(), node.Invalid)
		}
	}
	if len(view.Calls) != count || len(view.Nodes) == 0 {
		t.Fatalf("%s's signed run holds %d model calls in %d entries, want %d", agent.Name(), len(view.Calls), len(view.Nodes), count)
	}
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
	before, renewals := len(self.provider.Calls()), clock.renewals()
	agent := self.openAgent(ctx, name, cacheStackMarkedModel)
	if err := self.view.Prompt(agent.Id().String(), "Settle this first: "+cache16Question+" "+self.canary); err != nil {
		t.Fatalf("send from the app: %v", err)
	}
	card := self.question(ctx, agent)
	calls := self.awaitCalls(ctx, before+1)
	answered := calls[before].Started.Add(cache16Wait)
	look := func(what string) time.Time {
		t.Helper()
		due := calls[len(calls)-1].Started.Add(cache16PingGap)
		return clock.await(t, ctx, due.Add(-cache16Slack), due.Add(cache16Slack), name+"'s "+what)
	}
	want, looks := before+2, 1
	if renewed {
		for ping := range cache16PingCount {
			clock.AdvanceTo(look(fmt.Sprintf("renewal %d", ping+1)))
			calls = self.awaitCalls(ctx, before+2+ping)
		}
		// timed past the last renewal, and ended by Dana's answer before it comes
		look("next look")
		want, looks = want+cache16PingCount, cache16PingCount+1
	} else {
		// The one look finds the switch Off. A renewal it sent would have had its authorization by the time the broker
		// has answered the app something else, and one more look timed would show in the count.
		clock.AdvanceTo(look("first look"))
		if _, err := self.client(self.dana.device).Balance(ctx); err != nil {
			t.Fatal(err)
		}
		requireUserDirectCalls(t, self.directComputeWorld, before+1)
		for answered.After(clock.Now()) {
			clock.Advance(min(cache15Step, answered.Sub(clock.Now())))
		}
	}
	clock.AdvanceTo(answered)
	answerCacheQuestion(t, self.view, agent, card)
	self.awaitSettled(ctx, agent)
	if timed := clock.renewals() - renewals; timed != looks {
		t.Fatalf("%s's wait timed %d looks at its head, want %d", name, timed, looks)
	}
	calls = self.awaitCalls(ctx, want)[before:]
	self.checkRecord(ctx, agent, 2)
	self.readCount += len(calls)
	return calls
}

// CACHE-15's runs again, now that the switch is Off: each buys nothing longer, sends no renewal and writes a head that
// lapsed once more.
func (self *cache16World) repeatOff(ctx context.Context, seed uint64) {
	t := self.t
	t.Helper()
	before := len(self.provider.Calls())
	self.repeating.Store(true)
	turnOffCacheReviews(t, self.view)
	fixture := &cache15Case{t: t, world: self.cacheStackWorld, stock: &cacheStackRun{name: "CACHE-16", seed: seed}, clock: self.harnessClock, model: self.model,
		dana: self.dana, record: self.record, gate: self.gate, harness: self.harness, view: self.view, commands: true, off: true}
	fixture.checkBuilds(ctx)
	// her phone reads the switch she turned on her laptop
	fixture.onPhone(ctx, self.phone, self.phoneRecord).checkApprovals(ctx, self.dana, self.record)
	fixture.checkGaps(ctx)
	calls := self.provider.Calls()[before:]
	for index, call := range calls {
		if longer, ping := cache16Bought(t, call); longer || ping || call.Usage.CacheLongWriteTokens != 0 {
			t.Fatalf("Off, call %d of CACHE-15's runs bought a longer lifetime %t, renewal %t: %+v", index+1, longer, ping, call.Usage)
		}
	}
	self.readCount += len(calls)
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
	if len(calls) != self.readCount {
		t.Fatalf("the provider took %d calls, and the runs made %d", len(calls), self.readCount)
	}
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

// CACHE-16: the same runs under Auto and then Off, and what the provider received under each.
func TestE2eUserCache16(t *testing.T) {
	qualification := cacheQualificationFor(t, "CACHE-16")
	closing := qualification.close(t, &cacheRunChecks{
		once:   "the case holds the provider's calls to its runs', one for one, renewals among them (awaitCalls, checkCharges)",
		money:  "the case holds each charge and the balance to the provider's usage at the listed prices, to the nano-USD (checkCharges)",
		record: "Dana's phone verifies each run's signed entries and counts its calls (checkRecord)",
	})
	executable := cache21DeskUr(t)
	settings := defaultCacheStackSettings()
	settings.HarnessClock, settings.PolicyLifetime = true, 48*time.Hour
	settings.Priors = []sidecar.ComputePolicyCachePrior{{TaskType: cache16Task, Observations: 10, WaitReturns: 9}}
	e2eTestEnv().Run(t, func(t testing.TB) {
		// where the commands of CACHE-15's agents run
		container := &cache13Container{directory: makeCache13Workspace(t), home: t.TempDir()}
		settings.Laptop = func(device *sidecar.SidecarSettings) {
			if err := device.Harness.SetContainerForTest(container); err != nil {
				t.Error(err)
			}
		}
		ledgerWorld := newComputeLedgerWorld(t)
		defer ledgerWorld.Close()
		ctx, cancel := ledgerWorld.StepContext(t.Context(), settings.StepTimeout)
		defer cancel()
		clock := &directFixtureClock{}
		world := &cache16World{
			model:  &cache15Model{t: t, slow: make(chan *computetest.ScriptedStall, 1)},
			screen: &cacheTeeScreen{settled: make(chan struct{}, 64)},
			cacheStackWorld: &cacheStackWorld{
				settings: settings, settles: &cacheStackSettles{count: sidecar.NewMonitorValue(0)}, harnessClock: newCacheStackClock(clock),
			},
		}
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
		world.repeatOff(ctx, qualification.seed)
		world.checkCharges(ctx)
		if refusals := world.provider.Refusals(); len(refusals) != 0 {
			t.Fatalf("the provider refused %d calls: %+v", len(refusals), refusals[0])
		}
		world.checkDirectLog(map[string]string{"the question": cache16Question, "the answer": cache16Answered, "a message": "Rehearsal note",
			"the running order": "Scene two opens in the north hall"})
		closing.Screens().Says(cache21DeskLaptop, cache21DeskView, cache16Question, cache16Answered)
		closing.finish(ctx, t)
	})
}
