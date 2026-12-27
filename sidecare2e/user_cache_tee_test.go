//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-17 (INTEGRATION.md): a private run's calls stay on one instance and its cache, and what moves them to another.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	cache17MessageByteCount = 2400
	cache17AnswerByteCount  = 400
	// Dana's gap between two messages, past the seller's nonces, and one inside them.
	cache17Gap      = 90 * time.Second
	cache17QuickGap = 10 * time.Second
	cache17Wait     = 25 * time.Minute
	// The question the agent asks her before the wait.
	cache17QuestionByteCount = 160
	// The first-token time signed for the model, which an instance this device has not measured is taken to have, and how
	// long the slow one of the two left takes.
	cache17FirstTokenP95  = 2 * time.Second
	cache17SlowFirstToken = 4 * time.Second
	// The runs started once the slow one is measured.
	cache17NextRunCount = 8
)

// The case's calls, held to the kept instance and its cache as they are made.
type cache17Run struct {
	*cacheTeeWorld
	// the calls the runs have made so far: one a message, and one for the answer to a question
	callCount int
	// the call whose question waits for Dana, nil when none does; its tokens are shown once she answers
	asked *computetest.FakeTeeCall
}

// Sends Dana's next message gap after the last answer, and answers the one call it made (next).
func (self *cache17Run) call(ctx context.Context, gap time.Duration, first bool) *computetest.FakeTeeCall {
	self.t.Helper()
	return self.next(ctx, gap, first, func() {
		self.prompt(ctx, self.text(fmt.Sprintf("message %d", self.promptCount+1), cache17MessageByteCount))
	})
}

// Has act make the next call gap after the last answer, and answers that call, holding it to the admissions it may
// take: its own where the nonces fetched ahead ran out in the gap or there are none, none where they live, and one
// after its answer for the call after it.
func (self *cache17Run) next(ctx context.Context, gap time.Duration, first bool, act func()) *computetest.FakeTeeCall {
	t := self.t
	t.Helper()
	self.clock.Advance(gap)
	before, _ := self.wire.counts()
	self.callCount++
	act()
	self.awaitAhead(ctx)
	after, sends := self.wire.counts()
	calls := self.chutes.Calls()
	if len(calls) != self.callCount || len(sends) != self.callCount || len(self.cache.Records()) != self.callCount {
		t.Fatalf("call %d left %d calls at the seller and %d at the broker", self.callCount, len(calls), len(sends))
	}
	own := 0
	if first || self.chutes.Settings().NonceLifetime <= gap {
		own = 1
	}
	sent := sends[len(sends)-1]
	if sent.prepares != before.prepares+own || sent.evidence != before.evidence+own {
		t.Fatalf("call %d, %s after the last, began %d prepares and %d evidence reads before it, want %d of each",
			self.callCount, gap, sent.prepares-before.prepares, sent.evidence-before.evidence, own)
	}
	if after.prepares != sent.prepares+1 || after.evidence != sent.evidence+1 {
		t.Fatalf("after its answer, call %d began %d prepares and %d evidence reads for the next, want one of each",
			self.callCount, after.prepares-sent.prepares, after.evidence-sent.evidence)
	}
	return calls[len(calls)-1]
}

// Sends Dana's next message, which her agent answers with a question for her, and answers the card her app then shows.
func (self *cache17Run) ask(ctx context.Context) *sidecar.HarnessQuestionRequest {
	t := self.t
	t.Helper()
	question, answer := self.text("question", cache17QuestionByteCount), self.answer
	self.answer = func(_ *cacheTeeRequest, turn *computetest.FakeTeeTurn) {
		turn.ToolCalls = []*computetest.FakeTeeToolCall{{Id: "ask-dana", Name: sidecar.HarnessToolAskPerson, Arguments: cacheQuestionArguments(question)}}
		turn.Usage.OutputTokens = 40
	}
	defer func() { self.answer = answer }()
	settled := len(self.screen.of(sidecar.HarnessEventAgentSettled))
	self.promptCount++
	if err := self.view.Prompt(self.agent.Id().String(), self.text(fmt.Sprintf("message %d", self.promptCount), cache17MessageByteCount)); err != nil {
		t.Fatalf("send from the app: %v", err)
	}
	cards := []*sidecar.HarnessQuestionRequest{}
	userRecoveryWait(ctx, t, "the app to show the agent's question", func() (bool, error) {
		if settled < len(self.screen.of(sidecar.HarnessEventAgentSettled)) {
			t.Fatal("the agent went on without asking Dana")
		}
		raw, err := self.view.PendingQuestions(self.agent.Id().String(), self.agent.Run().Id().String())
		if err != nil {
			return false, err
		}
		cards = []*sidecar.HarnessQuestionRequest{}
		return raw != "" && json.Unmarshal([]byte(raw), &cards) == nil && len(cards) == 1, nil
	})
	if !cards[0].Attended || cards[0].Working || len(cards[0].Questions) != 1 || cards[0].Questions[0].Question != question {
		t.Fatalf("the app shows %+v", cards[0])
	}
	return cards[0]
}

// Holds the newest call to instanceId, the seller to what that instance keeps of the call before it, and the app to
// what the seller served.
func (self *cache17Run) checkKept(call *computetest.FakeTeeCall, instanceId string, warm bool) {
	t := self.t
	t.Helper()
	records := self.cache.Records()
	record := records[len(records)-1]
	if call.InstanceId != instanceId || record.Key.Instance != instanceId {
		t.Fatalf("call %d went to %s, not the kept %s", self.callCount, call.InstanceId, instanceId)
	}
	want := int64(0)
	if warm {
		previous := records[len(records)-2]
		if !bytes.HasPrefix(record.Prefix, previous.Prefix) {
			t.Fatalf("call %d's request does not extend the one before it", self.callCount)
		}
		if want = cacheTeeServed(len(previous.Prefix)); want == 0 {
			t.Fatalf("the prefix of call %d is too short to cache", self.callCount)
		}
	}
	if record.Usage.ReadTokenCount != want || int64(call.Usage.CachedInputTokens) != want {
		t.Fatalf("call %d read %d tokens from its instance's cache, want %d", self.callCount, record.Usage.ReadTokenCount, want)
	}
	if self.asked == call {
		// a turn shows its tokens when its tools have ended, which Dana's answer ends
		self.checkShownCount(self.callCount - 1)
		return
	}
	self.checkShownCount(self.callCount)
	if self.asked != nil {
		self.checkShown(self.asked, self.callCount-1, false)
		self.asked = nil
	}
	// An instance the run moved to holds nothing of it: the one call the app calls a provider's miss.
	self.checkShown(call, self.callCount, !warm && 1 < self.callCount)
}

// Holds the app to have shown count calls' tokens so far.
func (self *cache17Run) checkShownCount(count int) {
	t := self.t
	t.Helper()
	if usages := self.screen.of(sidecar.HarnessEventUsage); len(usages) != count {
		t.Fatalf("the app showed %d usages after %d calls, want %d", len(usages), self.callCount, count)
	}
}

// Holds what the app showed of the numbered call to what the seller served, and to a provider's miss only where missed.
func (self *cache17Run) checkShown(call *computetest.FakeTeeCall, number int, missed bool) {
	t := self.t
	t.Helper()
	var input, cached uint64
	shown := self.screen.of(sidecar.HarnessEventUsage)[number-1]
	if !shown.Decode("inputTokens", &input) || !shown.Decode("cachedTokens", &cached) ||
		input != call.Usage.InputTokens || cached != call.Usage.CachedInputTokens {
		t.Fatalf("the app showed %d tokens, %d cached, for call %d; the seller served %+v", input, cached, number, call.Usage)
	}
	miss := shown.CacheMiss()
	if missed != (miss != nil) || missed && miss.Kind != sidecar.InferCacheMissProvider {
		t.Fatalf("the app labeled call %d's cache %+v", number, miss)
	}
}

// CACHE-17: a TEE run's calls stay on the instance its first call took, through gaps and a long wait, so its cache
// serves everything but the tail; a failed check and a delisting each move it once; and each answer is followed by
// the next call's nonces. A new run takes the faster of two instances drawn at random (§6.6.1), then keeps it.
func TestE2eUserCache17(t *testing.T) {
	qualification := cacheQualificationFor(t, "CACHE-17")
	closing := qualification.close(t, &cacheRunChecks{
		once:   "the case holds the seller's calls to the broker's, the admissions and the app's usages, one for one (cache17Run.next, checkKept)",
		money:  "the case holds one charge for each call the seller served and the balance to their sum, to the nano-USD (checkLedger)",
		record: "Dana's phone verifies every signed call of the first run, rebuilds its request and matches its usage (checkRunRecord)",
	})
	executable := cache21DeskUr(t)
	runCacheTeeCase(t, executable, &cacheTeeArgs{
		// The instances keep each prefix until load evicts it, which nothing here does.
		agent: "dana-ledger", lifetime: 30 * 24 * time.Hour,
		policyModel: func(row *sidecar.ComputePolicyModel) {
			p95 := cache17FirstTokenP95.Milliseconds()
			// the bench found this model does better waiting for a person's answer than going on without it
			row.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-01", AskAndContinue: sidecar.HarnessSwitchOff, FirstTokenP95: sidecar.InferEffortTimings{
				Off: sidecar.InferFirstTokenTimes{Under8K: p95, Under32K: p95, Through128K: p95, Over128K: p95},
			}}
		},
	}, func(ctx context.Context, world *cacheTeeWorld) {
		t := world.t
		self := &cache17Run{cacheTeeWorld: world}
		self.answer = func(_ *cacheTeeRequest, turn *computetest.FakeTeeTurn) {
			turn.Text, turn.Usage.OutputTokens = self.text("answer", cache17AnswerByteCount), cache17AnswerByteCount/4
		}
		fault := qualification.fault(3)
		restart := func() {
			t.Helper()
			self.restartBroker(ctx)
			qualification.recovered()
		}

		// Step 1. Ten calls 90 seconds apart, the last of them asking Dana something; she answers in the app 25 minutes
		// later, and five more calls follow, her answer's first. Then two inside the nonces' life.
		kept := self.call(ctx, 0, true)
		self.checkKept(kept, kept.InstanceId, false)
		for index := range 8 {
			if fault == 0 && index == 4 {
				restart()
			}
			self.checkKept(self.call(ctx, cache17Gap, false), kept.InstanceId, true)
		}
		var card *sidecar.HarnessQuestionRequest
		self.asked = self.next(ctx, cache17Gap, false, func() { card = self.ask(ctx) })
		self.checkKept(self.asked, kept.InstanceId, true)
		if fault == 1 {
			// while the run waits for her
			restart()
		}
		self.checkKept(self.next(ctx, cache17Wait, false, func() {
			answerCacheQuestion(t, self.view, self.agent, card)
			self.awaitSettled(ctx)
		}), kept.InstanceId, true)
		for _, gap := range append(slices.Repeat([]time.Duration{cache17Gap}, 4), cache17QuickGap, cache17QuickGap) {
			self.checkKept(self.call(ctx, gap, false), kept.InstanceId, true)
		}

		// Step 2. The kept instance's evidence stops verifying; the nonces already fetched stand on evidence that did.
		if instances := self.chutes.Instances(teeWorldModelId); len(instances) != 4 {
			t.Fatalf("the seller lists %d instances", len(instances))
		}
		if err := self.chutes.Instance(kept.InstanceId).SetFaults(&computetest.FakeTeeInstanceFaults{
			Wrapper: []computetest.FakeInstanceFault{computetest.FakeInstanceFaultSignature},
		}); err != nil {
			t.Fatal(err)
		}
		second := self.call(ctx, cache17Gap, false)
		if second.InstanceId == kept.InstanceId {
			t.Fatal("the run stayed on an instance whose evidence no longer verifies")
		}
		self.checkKept(second, second.InstanceId, false)
		if fault == 2 {
			restart()
		}
		for _, gap := range []time.Duration{cache17Gap, cache17QuickGap, cache17Gap} {
			self.checkKept(self.call(ctx, gap, false), second.InstanceId, true)
		}
		// Later the second leaves the seller's list.
		self.chutes.Instance(second.InstanceId).Withdraw()
		third := self.call(ctx, cache17Gap, false)
		if third.InstanceId == kept.InstanceId || third.InstanceId == second.InstanceId {
			t.Fatalf("the run went on at %s after it failed its check or left the list", third.InstanceId)
		}
		self.checkKept(third, third.InstanceId, false)
		for _, gap := range []time.Duration{cache17Gap, cache17QuickGap} {
			self.checkKept(self.call(ctx, gap, false), third.InstanceId, true)
		}

		self.checkRunRecord(ctx, self.served(), nil)

		// Step 3. Each new run draws both instances left. This device has measured neither on a prompt as short as a new
		// run's, so the first starts on either, and finds it slower than the signed figure the other still goes by.
		slow := ""
		self.answer = func(_ *cacheTeeRequest, turn *computetest.FakeTeeTurn) {
			turn.Text, turn.Usage.OutputTokens = self.text("answer", cache17AnswerByteCount), cache17AnswerByteCount/4
			calls := self.chutes.Calls()
			instanceId := calls[len(calls)-1].InstanceId
			if slow == "" {
				slow = instanceId
			}
			if instanceId == slow {
				self.clock.Advance(cache17SlowFirstToken)
			}
		}
		start := func(run int) string {
			t.Helper()
			self.openAgent(ctx, fmt.Sprintf("dana-ledger-%d", run))
			// a gap between them, as a device opens at most 20 evidence tunnels a minute (§5.7)
			instanceId := self.call(ctx, cache17QuickGap, true).InstanceId
			if instanceId == kept.InstanceId || instanceId == second.InstanceId {
				t.Fatalf("a new run started at %s, which failed its check or left the list", instanceId)
			}
			return instanceId
		}
		started := start(0)
		slowRun := self.agent
		for run := range cache17NextRunCount {
			if instanceId := start(run + 1); instanceId == started {
				t.Fatalf("new run %d started on the slower of the two instances it drew", run+1)
			}
		}
		// A run keeps the instance it started on, though a new one would not take it.
		self.agent = slowRun
		if call := self.call(ctx, cache17Gap, false); call.InstanceId != started {
			t.Fatalf("a run started on %s went on at %s", started, call.InstanceId)
		}

		if refusals := self.chutes.Refusals(); len(refusals) != 0 {
			t.Fatalf("the seller refused %d requests", len(refusals))
		}
		if self.chutes.FaultCount(string(computetest.FakeInstanceFaultSignature)) == 0 {
			t.Fatal("no evidence read met the failed signature")
		}
		self.checkLedger(ctx)
		self.checkPrivacy()
		t.Logf("%d calls: the first run kept %s through the wait, then moved to %s and %s", self.callCount,
			kept.InstanceId, second.InstanceId, third.InstanceId)
		closing.Screens().Says(cache21DeskLaptop, cache21DeskView, card.Questions[0].Question)
		closing.finish(ctx, t)
	})
}
