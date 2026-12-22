//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	cache19CallCount        = 30
	cache19MessageByteCount = 120
	cache19AnswerByteCount  = 4280
	cache19SummaryByteCount = 1200
	// The seller keeps a prefix this long after the call that wrote it.
	cache19Lifetime = 10 * time.Minute
	// The messages before which each miss is made, the compaction coming after them all, at the run's threshold.
	cache19HeadMessage  = 5
	cache19LoadMessage  = 9
	cache19EvictMessage = 13
	cache19LapseMessage = 17
	// The tool the agent loads, which is outside the small set its first requests declare.
	cache19Tool = "harness_runs"
)

// The labels' words, none of which a URnetwork server may be sent or store.
var cache19Words = []string{
	"cache_miss", "cacheMiss", string(sidecar.InferCacheMissPlannedBreak), string(sidecar.InferCacheMissUnplannedChange),
	string(sidecar.InferCacheMissProvider),
}

// A fault in front of the device's TEE path: the next call goes out with one byte of its system text changed, which no
// setting, tool or edit of the run asked for.
type cache19Path struct {
	next   sidecar.InferRemotePath
	change atomic.Bool
}

// See sidecar.InferRemotePath.
func (self *cache19Path) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	if !self.change.CompareAndSwap(true, false) {
		return self.next.Infer(ctx, call, emit)
	}
	changed, request, message := *call, *call.Request, *call.Request.Messages[0]
	part := *message.Parts[0]
	part.Text = "#" + part.Text[1:]
	message.Parts = append([]*sidecar.InferPart{&part}, message.Parts[1:]...)
	request.Messages = append([]*sidecar.InferMessage{&message}, call.Request.Messages[1:]...)
	changed.Request = &request
	return self.next.Infer(ctx, &changed, emit)
}

// One label as the usage event and the signed record both carry it.
func cache19Label(miss *sidecar.InferCacheMiss) string {
	if miss == nil {
		return ""
	}
	return fmt.Sprintf("%s: %d shared, %d cached, %d missed", miss.Text(), miss.SharedTokens, miss.CachedTokens, miss.MissedTokens)
}

// CACHE-19: the device labels each miss of a run's cache by its cause, a planned break by its type, an unplanned change
// or a provider's miss; the labels stay in the run's own record and on its usage, and reach no server and no charge.
func TestE2eUserCache19(t *testing.T) {
	qualification := cacheQualificationFor(t, "CACHE-19")
	closing := qualification.close(t, &cacheRunChecks{
		once:   "the case holds the app's usages and labels to the seller's calls and to the signed run's, one for one",
		money:  "the case holds one charge for each call the seller served and the balance to their sum, to the nano-USD (checkLedger)",
		record: "Dana's phone verifies the run's signed entries and reads the same labels from them (openRecord)",
	})
	closing.settings.Privacy.UnshownKindReasons["cache summary"] = "a run that ends beside a summary call never puts that summary in place; the case finds the one it did in the app and in the next call"
	executable := cache21DeskUr(t)
	path := &cache19Path{}
	runCacheTeeCase(t, executable, &cacheTeeArgs{
		agent: "dana-inventory", lifetime: cache19Lifetime,
		// A model measured weak starts with a small set of tools and loads the others as it needs them.
		policyModel: func(row *sidecar.ComputePolicyModel) {
			row.Amplifiers.WorkingBudget = cache18WorkingBudget
			row.HarnessStrength, row.Measured = sidecar.HarnessStrengthWeak, true
			row.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-14", TypedTools: sidecar.HarnessSwitchOn}
		},
		path: func(next sidecar.InferRemotePath) sidecar.InferRemotePath {
			path.next = next
			return path
		},
	}, func(ctx context.Context, self *cacheTeeWorld) {
		t := self.t
		for _, word := range cache19Words {
			self.serviceLog.Forbid("a cache label's "+word, []byte(word))
			self.T3().Net().Capture().Forbid("a cache label's "+word, []byte(word))
		}
		var load atomic.Bool
		answer := self.answerRun(cache19AnswerByteCount, cache19SummaryByteCount)
		self.answer = func(request *cacheTeeRequest, turn *computetest.FakeTeeTurn) {
			if !request.summary() && load.CompareAndSwap(true, false) {
				turn.ToolCalls = []*computetest.FakeTeeToolCall{{
					Id: "load-" + cache19Tool, Name: "tools_load", Arguments: fmt.Sprintf(`{"names":[%q]}`, cache19Tool),
				}}
				turn.Usage.OutputTokens = 20
				return
			}
			answer(request, turn)
		}

		// The run's own calls so far, its summaries left out.
		run := func() []*cacheTeeServedCall {
			calls := []*cacheTeeServedCall{}
			for _, call := range self.served() {
				if !call.request.summary() {
					calls = append(calls, call)
				}
			}
			return calls
		}
		want := map[int]string{}
		fault := qualification.fault(3)
		terminal := ""
		calls := 0
		for calls < cache19CallCount {
			switch message := self.promptCount + 1; message {
			case 3:
				if fault == 0 {
					self.restartBroker(ctx)
					qualification.recovered()
				}
			case cache19HeadMessage:
				path.change.Store(true)
				// The next call sends the head as it was, which changes it again against the last request.
				want[calls], want[calls+1] = "unplanned change", "unplanned change"
			case cache19LoadMessage:
				load.Store(true)
				want[calls+1] = "planned break (tool_load)"
			case cache19LoadMessage + 2:
				if fault == 1 {
					self.restartBroker(ctx)
					qualification.recovered()
				}
			case cache19EvictMessage:
				self.cache.EvictAll()
				want[calls] = "provider miss"
			case cache19EvictMessage + 2:
				if fault == 2 {
					// The run's record waits on the device while EVS is away.
					if err := self.Restart(WorldBlockEvs); err != nil {
						t.Fatal(err)
					}
					qualification.recovered()
				}
			case cache19LapseMessage:
				self.clock.Advance(cache19Lifetime + time.Minute)
				want[calls] = "provider miss"
			}
			self.clock.Advance(cacheTeeMessageGap)
			text := self.text(fmt.Sprintf("message %d", self.promptCount+1), cache19MessageByteCount)
			if self.promptCount+1 == cache19EvictMessage {
				terminal = self.terminalPrompt(ctx, text)
			} else {
				self.prompt(ctx, text)
			}
			calls = len(run())
		}
		if calls != cache19CallCount || path.change.Load() || load.Load() {
			t.Fatalf("the run made %d calls, want %d", calls, cache19CallCount)
		}
		self.awaitAnswered(ctx)
		compactions := self.compactions()
		if len(compactions) != 1 {
			t.Fatalf("the run compacted %d times", len(compactions))
		}
		served := run()
		title := cacheTeeSummaryTitle(compactions[0])
		compacted := slices.IndexFunc(served, func(call *cacheTeeServedCall) bool { return strings.Contains(call.request.text(1), title) })
		if compacted < 0 || want[compacted] != "" {
			t.Fatalf("the compaction took effect at call %d", compacted+1)
		}
		want[compacted] = "planned break (compaction)"

		// The app's usages, one for each of the run's calls, show the labels, and what the seller served.
		usages := self.screen.of(sidecar.HarnessEventUsage)
		labels := []string{}
		for index, call := range served {
			at := slices.IndexFunc(usages, func(event *sidecar.HarnessEvent) bool {
				var input uint64
				return event.Decode("inputTokens", &input) && input == call.call.Usage.InputTokens
			})
			if at < 0 {
				t.Fatalf("the app showed no usage for call %d", index+1)
			}
			miss := usages[at].CacheMiss()
			got := ""
			if miss != nil {
				got = miss.Text()
				if miss.CachedTokens != call.call.Usage.CachedInputTokens || miss.MissedTokens == 0 {
					t.Errorf("call %d's label counts %s; the seller served %d", index+1, cache19Label(miss), call.call.Usage.CachedInputTokens)
				}
				labels = append(labels, cache19Label(miss))
			}
			if got != want[index] {
				t.Errorf("call %d is labeled %q, want %q", index+1, got, want[index])
			}
			usages = usages[at+1:]
		}
		if len(labels) != len(want) {
			t.Fatalf("the app showed %d labels, want %d: %v", len(labels), len(want), labels)
		}
		if !strings.Contains(terminal, "cache miss: provider miss, ") || !strings.Contains(terminal, " tokens not read from the cache") {
			t.Errorf("ur harness did not show the provider's miss:\n%s", terminal)
		}
		if loaded := served[cache19Call(want, "planned break (tool_load)")]; !strings.Contains(string(loaded.request.tools), `"`+cache19Tool+`"`) ||
			strings.Contains(string(served[0].request.tools), `"`+cache19Tool+`"`) {
			t.Error("the tool load did not change the tools the seller was sent")
		}

		// The run's record holds the same labels, in its assistant messages, on the device and on Dana's other one. The
		// compaction's branch copies the turns it keeps (§7.4), each the same message again and no new call.
		recorded, seen := []string{}, map[string]bool{}
		for _, node := range self.openRecord(ctx).Nodes {
			if node.Body == nil || node.Invalid != nil || node.State != sidecar.RecordEntryLive {
				t.Fatalf("an entry of the signed run is away or does not verify: %v", node.Invalid)
			}
			entry := &struct {
				Message json.RawMessage `json:"message"`
			}{}
			message := &struct {
				SidecarUsage struct {
					Call *sidecar.InferUsage `json:"call"`
				} `json:"sidecarUsage"`
			}{}
			if json.Unmarshal(node.Body.GetItem(), entry) != nil || json.Unmarshal(entry.Message, message) != nil || seen[string(entry.Message)] {
				continue
			}
			seen[string(entry.Message)] = true
			if message.SidecarUsage.Call != nil && message.SidecarUsage.Call.CacheMiss != nil {
				recorded = append(recorded, cache19Label(message.SidecarUsage.Call.CacheMiss))
			}
		}
		if !slices.Equal(recorded, labels) {
			t.Errorf("the run's record holds the labels %v, the app showed %v", recorded, labels)
		}

		self.checkCache19Charges(ctx)
		self.checkPrivacy()
		t.Logf("%d calls labeled %v", calls, labels)
		closing.Screens().Says(cache21DeskLaptop, cache21DeskView, title)
		closing.Screens().Says(cache21DeskLaptop, cacheRunTerminal, "cache miss: provider miss, ")
		closing.finish(ctx, t)
	})
}

// The call whose label is text.
func cache19Call(labels map[int]string, text string) int {
	for index, label := range labels {
		if label == text {
			return index
		}
	}
	return 0
}

// The charges are those of any run: one for each call the seller served, all with the same fields, none for a label,
// and neither has the table one.
func (self *cacheTeeWorld) checkCache19Charges(ctx context.Context) {
	t := self.t
	t.Helper()
	var fields []string
	for _, row := range self.checkLedger(ctx) {
		encoded, err := json.Marshal(row.Charge)
		if err != nil {
			t.Fatal(err)
		}
		members := map[string]json.RawMessage{}
		if err := json.Unmarshal(encoded, &members); err != nil {
			t.Fatal(err)
		}
		names := slices.Sorted(maps.Keys(members))
		if fields == nil {
			fields = names
		}
		if !slices.Equal(fields, names) {
			t.Fatalf("two charges of the run have the fields %v and %v", fields, names)
		}
	}
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Db(ctx, func(conn operator.DbConn) error {
		rows, err := conn.Query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_name = 'compute_charge'`)
		if err != nil {
			return err
		}
		defer rows.Close()
		count := 0
		for ; rows.Next(); count++ {
			column := ""
			if err := rows.Scan(&column); err != nil {
				return err
			}
			fields = append(fields, column)
		}
		if count == 0 {
			t.Fatal("the ledger has no charge table")
		}
		return rows.Err()
	}, operator.DbReadOnly); err != nil {
		t.Fatal(err)
	}
	for _, field := range fields {
		for _, word := range []string{"miss", "label", "break", "unplanned"} {
			if strings.Contains(field, word) {
				t.Errorf("a charge carries %s", field)
			}
		}
	}
}
