//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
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
}

// Sends Dana's next message gap after the last answer and answers the one call it made, holding the call to the
// admissions it may take: its own where the nonces fetched ahead ran out in the gap or there are none, none where
// they live, and one after its answer for the call after it.
func (self *cache17Run) call(ctx context.Context, gap time.Duration, first bool) *computetest.FakeTeeCall {
	t := self.t
	t.Helper()
	self.clock.Advance(gap)
	before, _ := self.wire.counts()
	self.prompt(ctx, self.text(fmt.Sprintf("message %d", self.promptCount+1), cache17MessageByteCount))
	self.awaitAhead(ctx)
	after, sends := self.wire.counts()
	calls := self.chutes.Calls()
	if len(calls) != self.promptCount || len(sends) != self.promptCount || len(self.cache.Records()) != self.promptCount {
		t.Fatalf("message %d made %d calls at the seller and %d at the broker", self.promptCount, len(calls), len(sends))
	}
	own := 0
	if first || self.chutes.Settings().NonceLifetime <= gap {
		own = 1
	}
	sent := sends[len(sends)-1]
	if sent.prepares != before.prepares+own || sent.evidence != before.evidence+own {
		t.Fatalf("message %d, %s after the last, began %d prepares and %d evidence reads before its call, want %d of each",
			self.promptCount, gap, sent.prepares-before.prepares, sent.evidence-before.evidence, own)
	}
	if after.prepares != sent.prepares+1 || after.evidence != sent.evidence+1 {
		t.Fatalf("after its answer, message %d's call began %d prepares and %d evidence reads for the next, want one of each",
			self.promptCount, after.prepares-sent.prepares, after.evidence-sent.evidence)
	}
	return calls[len(calls)-1]
}

// Holds the newest call to instanceId, the seller to what that instance keeps of the call before it, and the app to
// what the seller served.
func (self *cache17Run) checkKept(call *computetest.FakeTeeCall, instanceId string, warm bool) {
	t := self.t
	t.Helper()
	records := self.cache.Records()
	record := records[len(records)-1]
	if call.InstanceId != instanceId || record.Key.Instance != instanceId {
		t.Fatalf("message %d went to %s, not the kept %s", self.promptCount, call.InstanceId, instanceId)
	}
	want := int64(0)
	if warm {
		previous := records[len(records)-2]
		if !bytes.HasPrefix(record.Prefix, previous.Prefix) {
			t.Fatalf("message %d's request does not extend the one before it", self.promptCount)
		}
		if want = cacheTeeServed(len(previous.Prefix)); want == 0 {
			t.Fatalf("the prefix of message %d is too short to cache", self.promptCount)
		}
	}
	if record.Usage.ReadTokenCount != want || int64(call.Usage.CachedInputTokens) != want {
		t.Fatalf("message %d read %d tokens from its instance's cache, want %d", self.promptCount, record.Usage.ReadTokenCount, want)
	}
	usages := self.screen.of(sidecar.HarnessEventUsage)
	if len(usages) != self.promptCount {
		t.Fatalf("the app showed %d usages for %d messages", len(usages), self.promptCount)
	}
	var input, cached uint64
	shown := usages[len(usages)-1]
	if !shown.Decode("inputTokens", &input) || !shown.Decode("cachedTokens", &cached) ||
		input != call.Usage.InputTokens || cached != call.Usage.CachedInputTokens {
		t.Fatalf("the app showed %d tokens, %d cached, for message %d; the seller served %+v", input, cached, self.promptCount, call.Usage)
	}
	// An instance the run moved to holds nothing of it: the one call the app calls a provider's miss.
	miss := shown.CacheMiss()
	if moved := !warm && 1 < self.promptCount; moved != (miss != nil) || moved && miss.Kind != sidecar.InferCacheMissProvider {
		t.Fatalf("the app labeled message %d's cache %+v", self.promptCount, miss)
	}
}

// CACHE-17: a TEE run's calls stay on the instance its first call took, through gaps and a long wait, so its cache
// serves everything but the tail; a failed check and a delisting each move it once; and each answer is followed by
// the next call's nonces. A new run takes the faster of two instances drawn at random (§6.6.1), then keeps it.
func TestE2eUserCache17(t *testing.T) {
	qualification := cacheQualificationFor(t, "CACHE-17")
	executable := buildUserGatewayUr(t)
	runCacheTeeCase(t, executable, &cacheTeeArgs{
		// The instances keep each prefix until load evicts it, which nothing here does.
		agent: "dana-ledger", lifetime: 30 * 24 * time.Hour,
		policyModel: func(row *sidecar.ComputePolicyModel) {
			p95 := cache17FirstTokenP95.Milliseconds()
			row.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-01", FirstTokenP95: sidecar.InferEffortTimings{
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

		// Step 1. Ten calls 90 seconds apart, a 25-minute wait for Dana, five more; then two inside the nonces' life.
		kept := self.call(ctx, 0, true)
		self.checkKept(kept, kept.InstanceId, false)
		gaps := slices.Repeat([]time.Duration{cache17Gap}, 9)
		gaps = append(append(gaps, cache17Wait), slices.Repeat([]time.Duration{cache17Gap}, 4)...)
		for index, gap := range append(gaps, cache17QuickGap, cache17QuickGap) {
			if fault == 0 && index == 4 || fault == 1 && gap == cache17Wait {
				restart()
			}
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
		t.Logf("%d calls: the first run kept %s through the wait, then moved to %s and %s", self.promptCount,
			kept.InstanceId, second.InstanceId, third.InstanceId)
	})
	qualification.report(t)
}
