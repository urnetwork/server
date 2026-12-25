//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-18 (INTEGRATION.md): what a compaction's summary reads from the cache of the agent's own instance.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The working budget past which the run compacts, and what each message and its answer append: 3,000 tokens, nearly
	// all of them the agent's, as a summary keeps its person's own words (§33.9). A summary is 2,500 tokens, inside the
	// 2,000 to 3,000 that §50.4's 60% and 83% are worked out for.
	cache18WorkingBudget     = 32_000
	cache18MessageByteCount  = 120
	cache18AnswerByteCount   = 11_880
	cache18SummaryByteCount  = 10_000
	cache18AfterCompactCount = 20
	// The run compacts within this many messages, or never does.
	cache18MessageMaxCount = 60
	// How a compaction's instruction opens (§7.4), and what it adds once the summaries so far pass a quarter of the
	// working budget, so that this one takes their place (§50.4 rule 7).
	cacheTeeInstruction      = "Summarize the conversation above for your own later use"
	cacheTeeMergeInstruction = "Fold the summaries above into this one"
)

// The signed row of a cheap open model, which such a working budget is for (§31.8). One measured weak starts with a small
// set of tools and loads the others as it needs them: a head of about 8,000 tokens, which §50.4's 60% and 83% are worked
// out for. The whole set's is nearly twice that, and moves with every tool the product gains.
func cache18Model(row *sidecar.ComputePolicyModel) {
	row.Amplifiers.WorkingBudget = cache18WorkingBudget
	row.HarnessStrength, row.Measured = sidecar.HarnessStrengthWeak, true
	row.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-14", TypedTools: sidecar.HarnessSwitchOn}
}

// Whether request asks for a compaction's summary: the instruction is its last message.
func (self *cacheTeeRequest) summary() bool {
	return strings.HasPrefix(self.text(-1), cacheTeeInstruction)
}

// One call the seller served, with the request its instance opened and what the cache made of it.
type cacheTeeServedCall struct {
	call    *computetest.FakeTeeCall
	request *cacheTeeRequest
	prefix  []byte
}

// Every call the seller has served so far, in the order its instances' caches saw them.
func (self *cacheTeeWorld) served() []*cacheTeeServedCall {
	t := self.t
	t.Helper()
	calls := self.chutes.Calls()
	served := []*cacheTeeServedCall{}
	for _, record := range self.cache.Records() {
		for _, call := range calls {
			if bytes.Equal(call.Body, record.Body) {
				request, err := readCacheTeeRequest(call.Body)
				if err != nil {
					t.Fatal(err)
				}
				served = append(served, &cacheTeeServedCall{call: call, request: request, prefix: record.Prefix})
			}
		}
	}
	return served
}

// Waits until every call that reached the seller has its answer, a summary running beside the agent's own among them.
func (self *cacheTeeWorld) awaitAnswered(ctx context.Context) {
	t := self.t
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for slices.ContainsFunc(self.chutes.Calls(), func(call *computetest.FakeTeeCall) bool { return call.Ended.IsZero() }) {
		select {
		case <-tick.C:
		case <-ctx.Done():
			self.FailProgress(t, "wait for the seller's answers", ctx.Err(), nil)
		}
	}
	if served, calls := len(self.served()), len(self.chutes.Calls()); served != calls {
		t.Fatalf("the caches saw %d of the %d calls", served, calls)
	}
}

// Waits until the seller has answered a summary call for each compaction the app says has begun. Dana's next message then
// comes after it, so the agent's newest call before a fork is the one it forks.
func (self *cacheTeeWorld) awaitSummaries(ctx context.Context) {
	t := self.t
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		answered := 0
		for _, call := range self.chutes.Calls() {
			if !call.Ended.IsZero() && bytes.Contains(call.Body, []byte(cacheTeeInstruction)) {
				answered++
			}
		}
		if len(self.screen.of(sidecar.HarnessEventCompactionStart)) == answered {
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			self.FailProgress(t, "wait for the seller's summary", ctx.Err(), nil)
		}
	}
}

// Answers a call as the agent's model would: a summary for a compaction, else a line to Dana.
func (self *cacheTeeWorld) answerRun(answerByteCount int, summaryByteCount int) func(*cacheTeeRequest, *computetest.FakeTeeTurn) {
	return func(request *cacheTeeRequest, turn *computetest.FakeTeeTurn) {
		label, byteCount := "answer", answerByteCount
		if request.summary() {
			label, byteCount = "summary", summaryByteCount
		}
		turn.Text, turn.Usage.OutputTokens = self.text(label, byteCount), uint64(byteCount/4)
	}
}

// The compactions the app was shown so far.
func (self *cacheTeeWorld) compactions() []*sidecar.HarnessCompactionResult {
	t := self.t
	t.Helper()
	results := []*sidecar.HarnessCompactionResult{}
	for _, event := range self.screen.of(sidecar.HarnessEventCompactionEnd) {
		result := &struct {
			Summary              string `json:"summary"`
			TokensBefore         int64  `json:"tokensBefore"`
			EstimatedTokensAfter int64  `json:"estimatedTokensAfter"`
		}{}
		if !event.Decode("result", result) {
			t.Fatalf("the app was shown a compaction that failed: %+v", event)
		}
		results = append(results, &sidecar.HarnessCompactionResult{Summary: result.Summary, TokensBefore: result.TokensBefore,
			EstimatedTokensAfter: result.EstimatedTokensAfter})
	}
	return results
}

// The shares of the settled run's input that the seller served from its cache: as it was, and with each summary a call
// of its own, which reads the same context and writes it cold (§50.4). Settled runs from the first summary to the last,
// whole rounds of filling the budget and compacting it. The agent's calls read the same either way, since a summary's
// request adds nothing to the agent's prefix that a later call sends.
func cacheSettledShares(served []*cacheTeeServedCall) (forked float64, separate float64) {
	first, last := -1, -1
	for index, call := range served {
		if call.request.summary() {
			if first < 0 {
				first = index
			}
			last = index
		}
	}
	if first < 0 || first == last {
		return 0, 0
	}
	input, cached, summaries := uint64(0), uint64(0), uint64(0)
	for _, call := range served[first:last] {
		input += call.call.Usage.InputTokens
		cached += call.call.Usage.CachedInputTokens
		if call.request.summary() {
			summaries += call.call.Usage.CachedInputTokens
		}
	}
	return float64(cached) / float64(input), float64(cached-summaries) / float64(input)
}

// CACHE-18: a compaction's summary is a fork of the agent's own request on the agent's instance, so all of it but the
// instruction is served from the cache; each summary follows the head and the earlier summaries, which stay cached.
func TestE2eUserCache18(t *testing.T) {
	qualification := cacheQualificationFor(t, "CACHE-18")
	closing := qualification.close(t, &cacheRunChecks{
		once:   "the case holds the run's calls to the seller's and its signed record's, one for one (checkRunRecord)",
		money:  "the case holds one charge for each call the seller served and the balance to their sum, to the nano-USD (checkLedger)",
		record: "Dana's phone verifies every signed call of the run, summaries included, and rebuilds its request (checkRunRecord)",
	})
	closing.settings.Privacy.UnshownKindReasons["cache summary"] = "a run that ends beside a summary call never puts that summary in place; the case holds each one it did to what the app showed (checkSummaryPlaces)"
	executable := cache21DeskUr(t)
	runCacheTeeCase(t, executable, &cacheTeeArgs{
		agent: "dana-archive", lifetime: 30 * 24 * time.Hour,
		policyModel: cache18Model,
	}, func(ctx context.Context, self *cacheTeeWorld) {
		t := self.t
		self.answer = self.answerRun(cache18AnswerByteCount, cache18SummaryByteCount)
		// The seed's fault falls before the first compaction, right after it, or among the calls that follow.
		fault, restartAt := qualification.fault(3), -1
		if fault == 0 {
			restartAt = 2
		}
		message := func() {
			t.Helper()
			if self.promptCount == restartAt {
				self.restartBroker(ctx)
				qualification.recovered()
			}
			if self.promptCount == cache18MessageMaxCount {
				t.Fatalf("the run compacted %d times in %d messages", len(self.compactions()), self.promptCount)
			}
			self.clock.Advance(cacheTeeMessageGap)
			self.prompt(ctx, self.text(fmt.Sprintf("message %d", self.promptCount+1), cache18MessageByteCount))
			self.awaitSummaries(ctx)
		}

		// Step 1. The run passes its threshold and compacts; step 2. it goes on for 20 calls more and compacts again.
		for len(self.compactions()) == 0 {
			message()
		}
		first := self.promptCount
		if 0 < fault {
			restartAt = first + 7*(fault-1)
		}
		for self.promptCount < first+cache18AfterCompactCount {
			message()
		}
		for count := len(self.compactions()); count < 2 || len(self.compactions()) == count; {
			message()
		}
		// One more reads what the last compaction left.
		message()
		self.awaitAnswered(ctx)

		compactions := self.compactions()
		served := self.served()
		summaries := self.checkForks(served)
		merges := self.checkSummaryPlaces(served, compactions)
		run := self.cache.HitRate()
		settled, separate := cacheSettledShares(served)
		if run <= 0.80 || settled <= 0.80 {
			t.Errorf("the seller served %.1f%% of the run's input from its cache, %.1f%% once settled, want above 80%%", 100*run, 100*settled)
		}
		if separate < 0.50 || 0.70 < separate {
			t.Errorf("with separate summaries the seller would serve %.1f%%, want near 60%%", 100*separate)
		}
		self.checkRunRecord(ctx, served, compactions)
		self.checkLedger(ctx)
		self.checkPrivacy()
		t.Logf("%d messages, %d compactions from %d summary calls, %d of them merged: the cache served %.1f%% of the input, %.1f%% once settled, %.1f%% with separate summaries",
			self.promptCount, len(compactions), summaries, merges, 100*run, 100*settled, 100*separate)
		for _, compaction := range compactions {
			closing.Screens().Says(cache21DeskLaptop, cache21DeskView, cacheTeeSummaryTitle(compaction))
		}
		closing.finish(ctx, t)
	})
}

// What the app shows of a compaction's summary that names it apart from every other: its first line's start.
func cacheTeeSummaryTitle(compaction *sidecar.HarnessCompactionResult) string {
	title, _, _ := strings.Cut(compaction.Summary, " ledger holds")
	return title
}

// Every call took one instance, and each summary call is the agent's last request before it, byte for byte, with the
// instruction as one more message, of which the seller served all but that message from its cache.
func (self *cacheTeeWorld) checkForks(served []*cacheTeeServedCall) (summaries int) {
	t := self.t
	t.Helper()
	for index, fork := range served {
		if fork.call.InstanceId != served[0].call.InstanceId {
			t.Fatalf("call %d left the agent's instance for %s", index+1, fork.call.InstanceId)
		}
		if !fork.request.summary() {
			continue
		}
		summaries++
		if index == 0 || served[index-1].request.summary() {
			t.Fatalf("call %d asks for a summary with no call of the agent's before it", index+1)
		}
		sibling, last := served[index-1], fork.request.messages[len(fork.request.messages)-1]
		if !bytes.Equal(sibling.request.with(last), fork.request.body) {
			t.Fatalf("call %d asks for a summary of a request other than the agent's last", index+1)
		}
		if !bytes.HasPrefix(fork.prefix, sibling.prefix) {
			t.Fatalf("call %d's prompt does not extend the agent's", index+1)
		}
		if want := cacheTeeServed(len(sibling.prefix)); want == 0 || int64(fork.call.Usage.CachedInputTokens) != want {
			t.Fatalf("summary call %d read %d tokens from the cache, want the agent's whole request, %d", index+1, fork.call.Usage.CachedInputTokens, want)
		}
		fresh := fork.call.Usage.InputTokens - fork.call.Usage.CachedInputTokens
		if limit := uint64(len(fork.prefix)-len(sibling.prefix))/4 + cacheTeeStep + 1; limit < fresh {
			t.Fatalf("summary call %d computed %d tokens, want only its instruction, at most %d", index+1, fresh, limit)
		}
	}
	return summaries
}

// Each compaction's summary stands after the head and every earlier one, and the call after it reads the head and the
// earlier summaries from the cache. Once those pass a quarter of the working budget, the next summary is asked to fold
// them in and stands alone after the head (§50.4 rule 7). Answers how many did.
func (self *cacheTeeWorld) checkSummaryPlaces(served []*cacheTeeServedCall, compactions []*sidecar.HarnessCompactionResult) (merges int) {
	t := self.t
	t.Helper()
	run, forks := []*cacheTeeServedCall{}, []*cacheTeeServedCall{}
	for _, call := range served {
		if call.request.summary() {
			forks = append(forks, call)
		} else {
			run = append(run, call)
		}
	}
	if len(forks) < len(compactions) {
		t.Fatalf("%d summary calls made %d compactions", len(forks), len(compactions))
	}
	// the summaries that stand before the next one
	earlier := 0
	for index, compaction := range compactions {
		// The app is shown the summary as the model wrote it.
		title := cacheTeeSummaryTitle(compaction)
		var before, after *cacheTeeServedCall
		place := 0
		for next, call := range run {
			at := 1
			for at < len(call.request.messages) && !strings.Contains(call.request.text(at), title) {
				at++
			}
			if at < len(call.request.messages) {
				if next == 0 {
					t.Fatalf("summary %d stands in the run's first call", index+1)
				}
				before, after, place = run[next-1], call, at
				break
			}
		}
		if after == nil {
			t.Fatalf("no call carries summary %d", index+1)
		}
		summaryTokens := 0
		for _, message := range before.request.messages[1 : 1+earlier] {
			summaryTokens += len(message) / 4
		}
		merged := cache18WorkingBudget/4 < summaryTokens
		if asked := strings.Contains(forks[index].request.text(-1), cacheTeeMergeInstruction); asked != merged {
			t.Fatalf("summary %d was asked to take the place of %d earlier ones of %d tokens %t, want %t", index+1, earlier, summaryTokens, asked, merged)
		}
		if merged {
			merges, earlier = merges+1, 0
		}
		if place != 1+earlier {
			t.Fatalf("summary %d is message %d of its call, want it right after the head and %d earlier summaries", index+1, place+1, earlier)
		}
		// Everything before the new summary is the call before's, byte for byte.
		kept := 0
		for message := range 1 + earlier {
			if !bytes.Equal(before.request.messages[message], after.request.messages[message]) {
				t.Fatalf("message %d before summary %d changed at its compaction", message+1, index+1)
			}
			kept += len(after.request.messages[message])
		}
		if !bytes.Equal(before.request.tools, after.request.tools) {
			t.Fatalf("the tools changed at compaction %d", index+1)
		}
		kept += len(bytes.Trim(after.request.tools, "[]"))
		want := cacheTeeServed(kept)
		if got := int64(after.call.Usage.CachedInputTokens); got == 0 || got+cacheTeeStep < want {
			t.Fatalf("the call after compaction %d read %d tokens from the cache, want the head and %d earlier summaries, %d",
				index+1, got, earlier, want)
		}
		earlier++
	}
	return merges
}

// Dana's other device reads the run through EVS: every call of it, compactions included, with what the seller served.
func (self *cacheTeeWorld) checkRunRecord(ctx context.Context, served []*cacheTeeServedCall, compactions []*sidecar.HarnessCompactionResult) *sidecar.SessionRunView {
	t := self.t
	t.Helper()
	view := self.openRecord(ctx)
	if len(view.Calls) != len(served) {
		t.Fatalf("the signed run holds %d model calls of %d", len(view.Calls), len(served))
	}
	want, got := map[string]int{}, map[string]int{}
	for index, call := range view.Calls {
		body := call.Body
		if body == nil || call.WriterSidecarId != self.device.Sidecar().Identity().SidecarId || body.GetModel() != teeWorldModel ||
			body.GetRoute() != sidecar.RecordModelCallRouteTee {
			t.Fatalf("model call %d of the signed run is not the device's TEE call", index+1)
		}
		// The record rebuilds the request each call sent, a summary's from the turns it replaced (§24.4).
		rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: view, Call: call})
		if err != nil {
			t.Fatalf("rebuild model call %d of the signed run: %v", index+1, err)
		}
		if rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact {
			t.Fatalf("model call %d of the signed run rebuilds as %s, exact %t: %s", index+1, rebuilt.Check, rebuilt.Exact, rebuilt.Fault)
		}
		got[fmt.Sprintf("%d in, %d out", body.GetInputTokens(), body.GetOutputTokens())]++
		usage := served[index].call.Usage
		want[fmt.Sprintf("%d in, %d out", usage.InputTokens, usage.OutputTokens)]++
	}
	for usage, count := range want {
		if got[usage] != count {
			t.Fatalf("the signed run holds %d calls of %s, the seller served %d", got[usage], usage, count)
		}
	}
	text := &bytes.Buffer{}
	for _, node := range view.Nodes {
		if node.Invalid != nil || node.State != sidecar.RecordEntryLive {
			t.Fatalf("an entry of the signed run does not verify: %v", node.Invalid)
		}
		if node.Body != nil {
			text.Write(node.Body.GetItem())
		}
	}
	for index, compaction := range compactions {
		if !bytes.Contains(text.Bytes(), []byte(cacheTeeSummaryTitle(compaction))) {
			t.Fatalf("the signed run holds no summary %d", index+1)
		}
	}
	return view
}

// The run as Dana's other device opens it from EVS.
func (self *cacheTeeWorld) openRecord(ctx context.Context) *sidecar.SessionRunView {
	t := self.t
	t.Helper()
	userBot4Flush(ctx, t, self.record)
	view, err := userBot4Record(t, self.phone.Sidecar()).SessionReader().Open(ctx, self.vaultId, self.agent.Run().Id())
	if err != nil {
		t.Fatalf("open the run on Dana's other device: %v", err)
	}
	return view
}
