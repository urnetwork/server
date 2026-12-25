//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-10: Dana's agent marks what a provider needs marked. Each request is read back from the bytes the seller
// received (user_cache_forms_test.go).
package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The turns of each run before its compaction, after which Dana asks for the rest.
	userCache10FirstTurns = 14
	userCache10Turns      = 30
	// The turn that reads userCache10LongReads files at once, more blocks than a marker looks back.
	userCache10LongTurn  = 20
	userCache10LongReads = 25
	// The turns the seller takes up late, past the short lifetime of what the turn before wrote and inside the long one.
	userCache10SlowFirst = 2
	userCache10SlowLast  = 4
	userCache10Task      = "Read every part of the fixture tide log and tell me its total."
	userCache10Rest      = "Read the rest of the parts the same way and give me the final total."
	userCache10Summary   = "SUMMARY-OF-THE-TIDE-LOG: parts 1 to 13 are read and their total stands at 13."
	userCache10Classify  = "Classify this page as safe or unsafe. Answer with one word."
	userCache10Page      = "A made-up page about the fixture harbour's opening hours."
	// Why no screen shows it.
	userCache10PageUnshown = "the classifier reads the page for the device and answers with a word"
)

// What a call to the seller was for.
type userCache10Kind int

const (
	userCache10Turn userCache10Kind = iota
	userCache10Compaction
	userCache10Review
	userCache10Classifier
)

// Reads a call's purpose from its bytes.
func userCache10KindOf(body []byte) userCache10Kind {
	switch {
	case bytes.Contains(body, []byte(userCache10Classify)):
		return userCache10Classifier
	case userCacheIsReview(body):
		return userCache10Review
	case bytes.Contains(body, []byte("Summarize the conversation above for your own later use:")):
		return userCache10Compaction
	}
	return userCache10Turn
}

// The seller's side of the runs: what each model answers at each of its run's turns, and the pauses between them.
type userCache10Script struct {
	models map[string]*userCacheFormsModel
	// Moves the provider's, broker's and router's time on.
	advance func(time.Duration)

	stateLock sync.Mutex
	turns     map[string]int
}

// What a model answers at this turn of its run. The checks beside a run, by what they ask, take none of its turns.
func (self *userCache10Script) respond(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
	answer := &computetest.FakeInferenceTurn{Usage: &computetest.FakeInferenceUsage{OutputTokens: 16}}
	switch userCache10KindOf(call.Body) {
	case userCache10Classifier:
		answer.Deltas = []string{"safe"}
		return answer
	case userCache10Review:
		answer.Deltas = []string{irevPass}
		return answer
	case userCache10Compaction:
		answer.Deltas = []string{userCache10Summary}
		return answer
	}
	turn := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.turns[call.DeclaredModel] += 1
		return self.turns[call.DeclaredModel]
	}()
	if turn == userCache10FirstTurns || turn == userCache10Turns {
		answer.Deltas = []string{fmt.Sprintf("The total after turn %d is %d.", turn, turn)}
		return answer
	}
	parts := []int{turn}
	if turn == userCache10LongTurn {
		parts = nil
		for part := range userCache10LongReads {
			parts = append(parts, 100+part)
		}
	}
	for _, part := range parts {
		answer.ToolCalls = append(answer.ToolCalls, &computetest.ScriptedToolCall{
			Id: fmt.Sprintf("read-%d", part), Name: "read", Arguments: fmt.Sprintf(`{"path":%q}`, userCache10Part(part)),
		})
	}
	if userCache10SlowFirst <= turn && turn <= userCache10SlowLast {
		// buying the longer lifetime pays from the next call on
		self.advance(self.models[call.DeclaredModel].lifetime() + 5*time.Minute)
	}
	return answer
}

// The file of a part of the log.
func userCache10Part(part int) string {
	return fmt.Sprintf("part-%03d.txt", part)
}

// Dana's agent runs 30 turns on each of four models, one that takes Messages' markers, one that takes Responses'
// breakpoints, one that caches by itself and one whose writes cost no more than input; each run is compacted once and
// adds 25 tool results in one turn. Every delivery is checked by a model of another maker, and a page is classified on
// each.
func TestE2eUserCache10(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readUserCacheStockRun(t, "CACHE-10")
	closing := newUserCacheClose(t, stock)
	messages := &userCacheFormsModel{id: "fixture-messages", family: "synthetic-m", api: sidecar.InferApiMessages,
		cache: userCacheFormsMarked(map[time.Duration]int64{5 * time.Minute: 125, time.Hour: 200})}
	responses := &userCacheFormsModel{id: "fixture-responses", family: "synthetic-r", api: sidecar.InferApiResponses,
		cache: userCacheFormsMarked(map[time.Duration]int64{30 * time.Minute: 125, 12 * time.Hour: 250})}
	chat := &userCacheFormsModel{id: "fixture-chat", family: "synthetic-c", api: sidecar.InferApiChatCompletions, cache: userCacheFormsAutomatic()}
	kimi := &userCacheFormsModel{id: "kimi-fixture", family: "synthetic-k", api: sidecar.InferApiMessages,
		cache: userCacheFormsMarked(map[time.Duration]int64{5 * time.Minute: 100})}
	models := []*userCacheFormsModel{messages, responses, chat, kimi}
	reviewers := map[*userCacheFormsModel]*userCacheFormsModel{messages: responses, responses: messages, chat: kimi, kimi: chat}

	script := &userCache10Script{models: map[string]*userCacheFormsModel{}, turns: map[string]int{}}
	files := map[string]string{}
	for _, model := range models {
		script.models[model.id] = model
	}
	for part := range 200 {
		files[userCache10Part(part)] = fmt.Sprintf("The fixture tide log, part %d: high water at pier %d.\n", part, part%7)
	}
	runUserCacheFormsCase(t, newUserCacheFormsSeller(models, script.respond), time.Time{}, func(ctx context.Context, world *userCacheFormsWorld) {
		t := world.t
		script.advance = world.clock.Advance
		dana := newUserCacheFormsDevice(t, ctx, world, "dana-cache-markers")
		for index, model := range models {
			name := "dana-" + model.id
			dana.reviewBy(t, name, reviewers[model])
			agent := dana.newAgent(t, name, model, nil, files)
			for _, prompt := range []string{userCache10Task, userCache10Rest} {
				if prompt == userCache10Rest {
					stock.at(uint64(index), uint64(len(models)), func() { world.cut(ctx, name+"'s compaction", dana) })
					if err := dana.view.Compact(agent.Id().String(), ""); err != nil {
						t.Fatalf("compact %s: %v", name, err)
					}
				}
				if reason, verdicts := dana.deliver(t, ctx, agent, prompt); reason != sidecar.HarnessStopEnded || !slices.Equal(verdicts, []bool{true}) {
					t.Fatalf("%s's delivery ended as %q with the verdicts %v", name, reason, verdicts)
				}
			}
			agent.Close()
			classifyUserCache10(t, ctx, dana, model)
		}

		calls := map[string]map[userCache10Kind][]*computetest.FakeInferenceCall{}
		for _, model := range models {
			calls[model.id] = map[userCache10Kind][]*computetest.FakeInferenceCall{}
		}
		for _, call := range world.provider.Calls() {
			if call.State != computetest.FakeInferenceCallFinished {
				t.Fatalf("a call to %s ended as %s", call.DeclaredModel, call.State)
			}
			kinds := calls[call.DeclaredModel]
			kind := userCache10KindOf(call.Body)
			kinds[kind] = append(kinds[kind], call)
		}
		if refused := world.provider.Refusals(); len(refused) != 0 {
			t.Fatalf("the seller refused %d requests, the first %+v", len(refused), refused[0])
		}
		total := 0
		for _, model := range models {
			kinds := calls[model.id]
			if len(kinds[userCache10Turn]) != userCache10Turns || len(kinds[userCache10Compaction]) != 1 ||
				len(kinds[userCache10Review]) != 2 || len(kinds[userCache10Classifier]) != 1 {
				t.Fatalf("%s answered %d turns, %d summaries, %d reviews and %d classifications", model.id, len(kinds[userCache10Turn]),
					len(kinds[userCache10Compaction]), len(kinds[userCache10Review]), len(kinds[userCache10Classifier]))
			}
			for _, made := range kinds {
				total += len(made)
			}
			if model.api == sidecar.InferApiChatCompletions {
				for _, made := range kinds {
					for _, call := range made {
						requireUserCache10Plain(t, model, call)
					}
				}
				continue
			}
			checkUserCache10Run(t, model, kinds[userCache10Turn], kinds[userCache10Compaction][0], world.provider.CacheOf(model.api).Records())
			for _, call := range append(kinds[userCache10Review], kinds[userCache10Classifier]...) {
				checkUserCache10OneShot(t, model, call)
			}
		}
		made := world.provider.Calls()
		if len(made) != total {
			t.Fatalf("the seller answered %d calls and %d are of the runs", len(made), total)
		}
		world.checkCharges(ctx, map[*userCacheFormsDevice][]*computetest.FakeInferenceCall{dana: made})
		// each run's turns and its summary; a review is in its verdict, and a classifier is no run's
		dana.requireRecord(t, ctx, len(models)*(userCache10Turns+1))
		closing.Screens().Says(userTeeLaptop, userTeeView, userCache10Summary, fmt.Sprintf("The total after turn %d is %d.", userCache10Turns, userCache10Turns))
		world.requirePrivate(closing, map[string]string{"a task": userCache10Task, "a page": userCache10Page, "an answer": "The total after turn", "a summary": "SUMMARY-OF-THE-TIDE-LOG"},
			map[string]string{"a page": userCache10PageUnshown})
		closing.finish(ctx, t)
		stock.finish(t)
	})
}

// The turns of a run whose every pause outlasts the short lifetime of its cache.
const userCache10PausedTurns = 5

// CACHE-10's writes at the longer lifetime, charged as the seller bills them (DESIGN-COMPUTE §50.9). Dana's agents, one
// on Messages and one on Responses, come back to their seller past the short lifetime after every turn, so a head kept
// longer would save money on either. On Messages, whose usage counts each lifetime's writes, it is. On Responses, whose
// usage gives one count for all of them, nobody could tell the broker what it cost, so no request asks for its 12 hours.
// Both are charged to the nano-USD what the seller bills.
func TestE2eUserCache10LongerWrites(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readUserCacheStockRun(t, "CACHE-10")
	closing := newUserCacheClose(t, stock)
	messages := &userCacheFormsModel{id: "fixture-messages", family: "synthetic-m", api: sidecar.InferApiMessages,
		cache: userCacheFormsMarked(map[time.Duration]int64{5 * time.Minute: 125, time.Hour: 200})}
	responses := &userCacheFormsModel{id: "fixture-responses", family: "synthetic-r", api: sidecar.InferApiResponses,
		cache: userCacheFormsMarked(map[time.Duration]int64{30 * time.Minute: 125, 12 * time.Hour: 250})}
	models := []*userCacheFormsModel{messages, responses}
	reviewers := map[*userCacheFormsModel]*userCacheFormsModel{messages: responses, responses: messages}

	files := map[string]string{}
	for part := range userCache10PausedTurns {
		files[userCache10Part(part+1)] = fmt.Sprintf("The fixture tide log, part %d: high water at pier %d.\n", part+1, part%7)
	}
	last := fmt.Sprintf("The total after turn %d is %d.", userCache10PausedTurns, userCache10PausedTurns)
	var advance func(time.Duration)
	var stateLock sync.Mutex
	turns := map[string]int{}
	respond := func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
		answer := &computetest.FakeInferenceTurn{Usage: &computetest.FakeInferenceUsage{OutputTokens: 16}}
		if userCache10KindOf(call.Body) == userCache10Review {
			answer.Deltas = []string{irevPass}
			return answer
		}
		turn := func() int {
			stateLock.Lock()
			defer stateLock.Unlock()
			turns[call.DeclaredModel] += 1
			return turns[call.DeclaredModel]
		}()
		// time moves before the seller's cache looks a request up, so every turn is late, the last one too
		for _, model := range models {
			if model.id == call.DeclaredModel {
				advance(model.lifetime() + 5*time.Minute)
			}
		}
		if turn == userCache10PausedTurns {
			answer.Deltas = []string{last}
			return answer
		}
		answer.ToolCalls = []*computetest.ScriptedToolCall{{
			Id: fmt.Sprintf("read-%d", turn), Name: "read", Arguments: fmt.Sprintf(`{"path":%q}`, userCache10Part(turn)),
		}}
		return answer
	}
	runUserCacheFormsCase(t, newUserCacheFormsSeller(models, respond), time.Time{}, func(ctx context.Context, world *userCacheFormsWorld) {
		t := world.t
		advance = world.clock.Advance
		dana := newUserCacheFormsDevice(t, ctx, world, "dana-cache-longer-writes")
		for index, model := range models {
			name := "dana-" + model.id
			dana.reviewBy(t, name, reviewers[model])
			agent := dana.newAgent(t, name, model, nil, files)
			stock.at(uint64(index), uint64(len(models)), func() { world.cut(ctx, name+"'s delivery", dana) })
			if reason, verdicts := dana.deliver(t, ctx, agent, userCache10Task); reason != sidecar.HarnessStopEnded || !slices.Equal(verdicts, []bool{true}) {
				t.Fatalf("%s's delivery ended as %q with the verdicts %v", name, reason, verdicts)
			}
			agent.Close()
		}

		made := world.provider.Calls()
		if refused := world.provider.Refusals(); len(refused) != 0 {
			t.Fatalf("the seller refused %d requests, the first %+v", len(refused), refused[0])
		}
		for _, model := range models {
			run, longHeads, longTokens := []*computetest.FakeInferenceCall{}, 0, uint64(0)
			for _, call := range made {
				if call.DeclaredModel == model.id && userCache10KindOf(call.Body) == userCache10Turn {
					run = append(run, call)
				}
			}
			if len(run) != userCache10PausedTurns {
				t.Fatalf("%s answered %d turns, want %d", model.id, len(run), userCache10PausedTurns)
			}
			for index, call := range run {
				request := readUserCacheFormsRequest(t, model.api, call.Body)
				requireUserCache10Mode(t, model, request)
				if model.lifetime() < request.marks[request.head] {
					longHeads += 1
				}
				longTokens += call.Usage.CacheLongWriteTokens
				for at, lifetime := range request.marks {
					if at != request.head && lifetime != model.lifetime() || !model.keepsLonger() && lifetime != model.lifetime() {
						t.Fatalf("%s's turn %d keeps block %d for %s", model.id, index+1, at, lifetime)
					}
				}
				// past the short lifetime only a head kept longer is still there
				if read := call.Usage.CachedInputTokens; !model.keepsLonger() && read != 0 {
					t.Fatalf("%s's turn %d read %d tokens past the lifetime of what the one before wrote", model.id, index+1, read)
				}
			}
			if model.keepsLonger() != (0 < longHeads) || model.keepsLonger() != (0 < longTokens) {
				t.Fatalf("%s's head took the longer lifetime %d times and wrote %d tokens at it", model.id, longHeads, longTokens)
			}
		}
		world.checkCharges(ctx, map[*userCacheFormsDevice][]*computetest.FakeInferenceCall{dana: made})
		dana.requireRecord(t, ctx, len(models)*userCache10PausedTurns)
		closing.Screens().Says(userTeeLaptop, userTeeView, last)
		world.requirePrivate(closing, map[string]string{"a task": userCache10Task, "an answer": "The total after turn"}, nil)
		closing.finish(ctx, t)
		stock.finish(t)
	})
}

// Classifies a page on model through the device's router, as §27's classifier ends the one conversation it has.
func classifyUserCache10(t testing.TB, ctx context.Context, dana *userCacheFormsDevice, model *userCacheFormsModel) {
	t.Helper()
	request := &sidecar.InferRequest{Model: model.name(), ToolChoice: "none", Messages: []*sidecar.InferMessage{
		{Role: sidecar.InferRoleSystem, Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: userCache10Classify}}},
		{Role: sidecar.InferRoleUser, Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: userCache10Page}}},
	}}
	request.SetCacheOneShot(true)
	events, err := dana.Router.Infer(ctx, request)
	if err != nil {
		t.Fatalf("classify a page on %s: %v", model.id, err)
	}
	text := ""
	for event := range events {
		switch event.Kind {
		case sidecar.InferEventText:
			text += event.Text
		case sidecar.InferEventError:
			t.Fatalf("classify a page on %s: %v", model.id, event.Error)
		}
	}
	if text != "safe" {
		t.Fatalf("%s classified the page as %q", model.id, text)
	}
}

// Requires call to carry no marker, breakpoint or cache option at all: its provider matches prefixes by itself.
func requireUserCache10Plain(t testing.TB, model *userCacheFormsModel, call *computetest.FakeInferenceCall) {
	t.Helper()
	for _, member := range []string{"cache_control", "prompt_cache_breakpoint", "prompt_cache_options"} {
		if bytes.Contains(call.Body, []byte(`"`+member+`":`)) {
			t.Fatalf("a request to %s carries %s", model.id, member)
		}
	}
}

// Requires a request to a marked model to be in the provider's explicit mode where it has one, with no instructions,
// which no breakpoint may sit in.
func requireUserCache10Mode(t testing.TB, model *userCacheFormsModel, request *userCacheFormsRequest) {
	t.Helper()
	if _, given := request.members["instructions"]; given {
		t.Fatalf("a request to %s has instructions", model.id)
	}
	options, explicit := request.members["prompt_cache_options"]
	if explicit != (model.api == sidecar.InferApiResponses) || explicit && !strings.Contains(string(options), `"mode":"explicit"`) {
		t.Fatalf("a request to %s has the cache options %s", model.id, options)
	}
}

// Requires each of a run's requests to be marked at the end of its head, after the summary once there is one, at its
// tail, and at the request before's tail where a turn added more blocks than a marker looks back; the lifetimes fall
// along them, and the seller's cache serves what the request before wrote.
func checkUserCache10Run(t testing.TB, model *userCacheFormsModel, turns []*computetest.FakeInferenceCall, compaction *computetest.FakeInferenceCall, records []*computetest.FakePrefixCacheRecord) {
	t.Helper()
	defer func() {
		if t.Failed() {
			traceUserCache10Run(t, model, turns, records)
		}
	}()
	var before *userCacheFormsRequest
	longHeads, fourth := 0, 0
	for i, call := range turns {
		turn := i + 1
		request := readUserCacheFormsRequest(t, model.api, call.Body)
		requireUserCache10Mode(t, model, request)
		if turn == userCache10FirstTurns+1 {
			// the summary took the place of what the request before held
			before = nil
		}
		want := []int{request.head}
		if userCache10FirstTurns < turn {
			summary := slices.IndexFunc(request.blocks, func(block string) bool { return strings.Contains(block, userCache10Summary) })
			if summary <= request.head {
				t.Fatalf("%s's turn %d holds no summary after its head", model.id, turn)
			}
			want = append(want, summary)
		}
		tail := len(request.blocks) - 1
		if before != nil {
			if !slices.Equal(request.blocks[:len(before.blocks)], before.blocks) {
				t.Fatalf("%s's turn %d does not start with the one before it", model.id, turn)
			}
			if prior := len(before.blocks) - 1; 20 <= tail-prior {
				want = append(want, prior)
				fourth += 1
				if turn != userCache10LongTurn+1 {
					t.Fatalf("%s's turn %d added %d blocks", model.id, turn, tail-prior)
				}
			}
		}
		want = append(want, tail)
		marked := request.marked()
		if !slices.Equal(marked, want) || 4 < len(marked) {
			t.Fatalf("%s's turn %d is marked at the blocks %v of %d, want %v", model.id, turn, marked, len(request.blocks), want)
		}
		for at := 1; at < len(marked); at += 1 {
			if request.marks[marked[at-1]] < request.marks[marked[at]] {
				t.Fatalf("%s's turn %d has a marker of %s before one of %s", model.id, turn, request.marks[marked[at-1]], request.marks[marked[at]])
			}
		}
		if request.marks[tail] != model.lifetime() {
			t.Fatalf("%s's turn %d keeps its tail for %s", model.id, turn, request.marks[tail])
		}
		if model.lifetime() < request.marks[request.head] {
			longHeads += 1
		}
		if before != nil {
			read, wrote := call.Usage.CachedInputTokens, turns[i-1].Usage.InputTokens
			slow := userCache10SlowFirst <= turn && turn <= userCache10SlowLast
			if !slow && read < wrote {
				t.Fatalf("%s's turn %d read %d tokens of the %d the one before wrote", model.id, turn, read, wrote)
			}
			// a turn past the short lifetime finds the head where the one before bought it the longer, and nothing else
			if kept := before.marks[before.head]; slow && (0 < read) != (model.lifetime() < kept) || slow && wrote <= read {
				t.Fatalf("%s's turn %d, taken up late, read %d tokens of the %d the one before wrote with its head kept %s", model.id, turn, read, wrote, kept)
			}
		}
		before = request
	}
	if fourth != 1 {
		t.Fatalf("%s marked a previous tail %d times, want once", model.id, fourth)
	}
	if model.keepsLonger() != (0 < longHeads) {
		t.Fatalf("%s's head took the longer lifetime %d times", model.id, longHeads)
	}
	// the summary's own call forks the run's last request, so it reads it, and marks the same places
	last := readUserCacheFormsRequest(t, model.api, turns[userCache10FirstTurns-1].Body)
	fork := readUserCacheFormsRequest(t, model.api, compaction.Body)
	requireUserCache10Mode(t, model, fork)
	if !slices.Equal(fork.blocks[:len(last.blocks)], last.blocks) || !slices.Equal(fork.marked(), []int{fork.head, len(fork.blocks) - 1}) {
		t.Fatalf("%s's summary call is marked at %v of %d blocks, after a request of %d", model.id, fork.marked(), len(fork.blocks), len(last.blocks))
	}
}

// Logs what the seller's cache saw of a run's first turns: when each came, what it read and wrote, its markers, and how
// much of the request before it starts with.
func traceUserCache10Run(t testing.TB, model *userCacheFormsModel, turns []*computetest.FakeInferenceCall, records []*computetest.FakePrefixCacheRecord) {
	t.Helper()
	var before *computetest.FakePrefixCacheRecord
	for index, call := range turns {
		at := slices.IndexFunc(records, func(record *computetest.FakePrefixCacheRecord) bool { return bytes.Equal(record.Body, call.Body) })
		if at < 0 {
			t.Logf("%s's turn %d is not in the cache's records", model.id, index+1)
			continue
		}
		record, same := records[at], 0
		if before != nil {
			for same < min(len(before.Prefix), len(record.Prefix)) && before.Prefix[same] == record.Prefix[same] {
				same++
			}
			t.Logf("%s after the turn before, the same for %d of its %d bytes", record.At.Sub(before.At), same, len(before.Prefix))
		}
		request := readUserCacheFormsRequest(t, model.api, call.Body)
		t.Logf("%s's turn %d: %+v, %d blocks, the head's last %d, marked %v", model.id, index+1, *record.Usage, len(request.blocks), request.head, request.marks)
		before = record
	}
}

// Requires a call that ends its conversation to write nothing where a write costs more than input, and to be marked at
// its head and tail where it doesn't.
func checkUserCache10OneShot(t testing.TB, model *userCacheFormsModel, call *computetest.FakeInferenceCall) {
	t.Helper()
	request := readUserCacheFormsRequest(t, model.api, call.Body)
	requireUserCache10Mode(t, model, request)
	want := []int{}
	if model.cache.Lifetimes[0].WriteNanoUsdPerMillion <= userCacheFormsInputNanoUsd {
		want = []int{request.head, len(request.blocks) - 1}
	}
	if !slices.Equal(request.marked(), want) {
		t.Fatalf("a one-shot call to %s is marked at the blocks %v, want %v", model.id, request.marked(), want)
	}
	if len(want) == 0 && (call.Usage.CacheWriteTokens != 0 || call.Usage.CacheLongWriteTokens != 0) {
		t.Fatalf("a one-shot call to %s wrote %d and %d tokens to its cache", model.id, call.Usage.CacheWriteTokens, call.Usage.CacheLongWriteTokens)
	}
}

// Gemini 4 charges for writes from 2027-01-12 and lets a request opt out. Dana's agent runs on it and is checked by it,
// and a page is classified on it, an hour before that day and an hour into it: from then the one-shot calls opt out,
// and the agent's own never do.
func TestE2eUserCache10Gemini(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readUserCacheStockRun(t, "CACHE-10")
	closing := newUserCacheClose(t, stock)
	gemini := &userCacheFormsModel{id: "gemini-4-fixture", family: "synthetic-g", api: sidecar.InferApiChatCompletions, cache: userCacheFormsAutomatic()}
	other := &userCacheFormsModel{id: "fixture-chat", family: "synthetic-c", api: sidecar.InferApiChatCompletions, cache: userCacheFormsAutomatic()}
	models := []*userCacheFormsModel{gemini, other}
	respond := func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
		texts := map[userCache10Kind]string{userCache10Turn: "The total is 42.", userCache10Review: irevPass, userCache10Classifier: "safe"}
		return &computetest.FakeInferenceTurn{Deltas: []string{texts[userCache10KindOf(call.Body)]}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 8}}
	}
	charged := time.Date(2027, time.January, 12, 0, 0, 0, 0, time.UTC)
	runUserCacheFormsCase(t, newUserCacheFormsSeller(models, respond), charged.Add(-time.Hour), func(ctx context.Context, world *userCacheFormsWorld) {
		t := world.t
		dana := newUserCacheFormsDevice(t, ctx, world, "dana-cache-gemini")
		agents := map[*userCacheFormsModel]sidecar.HarnessAgent{}
		for model, reviewer := range map[*userCacheFormsModel]*userCacheFormsModel{gemini: other, other: gemini} {
			dana.reviewBy(t, "dana-"+model.id, reviewer)
			agents[model] = dana.newAgent(t, "dana-"+model.id, model, nil, nil)
		}
		seen := 0
		for _, optsOut := range []bool{false, true} {
			if optsOut {
				world.clock.Advance(charged.Add(time.Hour).Sub(world.clock.Now()))
			}
			for index, model := range models {
				checkpoint := index
				if optsOut {
					checkpoint += len(models)
				}
				stock.at(uint64(checkpoint), 2*uint64(len(models)), func() { world.cut(ctx, model.id+"'s delivery", dana) })
				if reason, verdicts := dana.deliver(t, ctx, agents[model], userCache10Task); reason != sidecar.HarnessStopEnded || !slices.Equal(verdicts, []bool{true}) {
					t.Fatalf("%s's delivery ended as %q with the verdicts %v", model.id, reason, verdicts)
				}
				classifyUserCache10(t, ctx, dana, model)
			}
			calls := world.provider.Calls()
			kinds := map[string]map[userCache10Kind]int{gemini.id: {}, other.id: {}}
			for _, call := range calls[seen:] {
				kind := userCache10KindOf(call.Body)
				kinds[call.DeclaredModel][kind] += 1
				want := optsOut && call.DeclaredModel == gemini.id && kind != userCache10Turn
				if off := bytes.Contains(call.Body, []byte(`"cache_control":{"mode":"off"}`)); off != want || !off && bytes.Contains(call.Body, []byte(`"cache_control":`)) {
					t.Fatalf("a call to %s at %s opts out of the cache's writes: %t, want %t", call.DeclaredModel, call.Started, off, want)
				}
			}
			for model, made := range kinds {
				if made[userCache10Turn] != 1 || made[userCache10Review] != 1 || made[userCache10Classifier] != 1 {
					t.Fatalf("%s answered %v", model, made)
				}
			}
			seen = len(calls)
		}
		world.checkCharges(ctx, map[*userCacheFormsDevice][]*computetest.FakeInferenceCall{dana: world.provider.Calls()})
		// a turn of each agent's on each day
		dana.requireRecord(t, ctx, 2*len(models))
		closing.Screens().Says(userTeeLaptop, userTeeView, "The total is 42.")
		for _, agent := range agents {
			agent.Close()
		}
		world.requirePrivate(closing, map[string]string{"a task": userCache10Task, "a page": userCache10Page, "an answer": "The total is 42."},
			map[string]string{"a page": userCache10PageUnshown})
		closing.finish(ctx, t)
		stock.finish(t)
	})
}
