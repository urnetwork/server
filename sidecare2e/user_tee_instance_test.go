//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-1 and TEE-2: which of a seller's machines a run goes to. A run keeps one instance, the faster of two its device
// drew at random, through an idle gap and for every call, and moves to its second and then to a fresh pair only for
// cause; and over many runs no machine, however fast it answers, serves more than about 2 in N of them.
//
// The person's app, the command line and the seller's own records say where each call went. A run's second instance is
// sent nothing until it is needed, so what a pair holds is read from the device (sidecar.InferTeePairsForTest).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The name the person's Codex has her grant under.
	userTeeCodex = "dana-codex"
	// What the shared close calls the terminal her Codex runs in.
	userTeeCodexShown = "her Codex"
	// How many of her Codex runs are at work at once at most, under the gateway's own limit.
	userTeeCodexCount = 16
)

// How far a count of runs may pass count·share before a uniform draw is refused: five standard deviations.
func userTeeShareMax(count int, share float64) int {
	return int(math.Ceil(float64(count)*share + 5*math.Sqrt(float64(count)*share*(1-share))))
}

// How many calls each instance opened, of calls.
func userTeeCallCounts(calls []*computetest.FakeTeeCall) map[string]int {
	counts := map[string]int{}
	for _, call := range calls {
		counts[call.InstanceId] += 1
	}
	return counts
}

// How many calls the seller refused with status.
func (self *userTeeWorld) refusalCount(status int) int {
	count := 0
	for _, refusal := range self.seller.service.Refusals() {
		if refusal.Status == status {
			count += 1
		}
	}
	return count
}

// Whether every script was taken and no call found none: the app made the calls the case names and no other, and
// canceledCount of them were broken off before an answer. One the app gives up, as it does a hedge's loser, isn't: the
// broker reads it on (owner decision 1283). The seller refused none but for a machine's room, and goneCount for a machine
// it had taken down.
func (self *userTeeWorld) requireScriptSpent(canceledCount int) {
	self.t.Helper()
	if remaining := self.seller.service.Remaining(); remaining != 0 {
		self.t.Fatalf("%d scripted answers were never asked for", remaining)
	}
	canceled := 0
	for _, refusal := range self.seller.service.Refusals() {
		if errors.Is(refusal.Err, context.Canceled) {
			canceled += 1
		} else if refusal.Status != http.StatusTooManyRequests && refusal.Status != http.StatusNotFound {
			self.t.Fatalf("the seller refused a call: %d %s, %v", refusal.Status, refusal.Reason, refusal.Err)
		}
	}
	if canceled != canceledCount {
		self.t.Fatalf("%d calls were broken off at the seller, wanted %d", canceled, canceledCount)
	}
	if gone := self.refusalCount(http.StatusNotFound); gone != self.goneCount {
		self.t.Fatalf("%d calls went to a machine the seller had taken down, wanted %d", gone, self.goneCount)
	}
}

// The time the device measured to each instance's first token in its shortest prompts' band.
func (self *userTeePerson) firstTokens() map[string]time.Duration {
	self.world.t.Helper()
	samples, err := sidecar.InferTeeFirstTokensForTest(self.running)
	if err != nil {
		self.world.t.Fatal(err)
	}
	firstTokens := map[string]time.Duration{}
	for _, sample := range samples {
		if sample.Band == 0 {
			firstTokens[sample.Target.InstanceId] = sample.Latency
		}
	}
	return firstTokens
}

// The pair a run holds, which must be two machines.
func (self *userTeeAgent) requirePair() *sidecar.InferTeePairForTest {
	self.person.world.t.Helper()
	pair, ok := self.person.pair(self.runId)
	if !ok || pair.First.InstanceId == "" || pair.Second.InstanceId == "" || pair.First.InstanceId == pair.Second.InstanceId || pair.First.Chip == pair.Second.Chip {
		self.person.world.t.Fatalf("%s's run keeps no two machines: %+v", self.agent.Name(), pair)
	}
	return pair
}

// The choice between a pair is the device's own: the kept instance is the one whose first token it measured sooner
// before the run's first call.
func requireUserTeeFasterKept(t testing.TB, pair *sidecar.InferTeePairForTest, before map[string]time.Duration) {
	t.Helper()
	first, firstOk := before[pair.First.InstanceId]
	second, secondOk := before[pair.Second.InstanceId]
	if !firstOk || !secondOk || second < first {
		t.Fatalf("the run keeps %s (%s) over %s (%s)", pair.First.InstanceId, first, pair.Second.InstanceId, second)
	}
}

// Every message of turn was served by the seller's machine instanceId, on evidence the device passed itself.
func requireUserTeeServedBy(t testing.TB, turn *userTeeTurn, instanceId string) {
	t.Helper()
	if turn.failure != "" || len(turn.attestations) == 0 {
		t.Fatalf("the prompt was not answered: %q, %d attestations", turn.failure, len(turn.attestations))
	}
	for _, attestation := range turn.attestations {
		if attestation.InstanceId != instanceId || attestation.Provider != userTeeSlug || attestation.VerifiedMillis <= 0 ||
			len(attestation.EvidenceSha256) == 0 || len(attestation.KeySha256) == 0 {
			t.Fatalf("a message's badge names %q, wanted %q: %v", attestation.InstanceId, instanceId, attestation)
		}
	}
}

// See INTEGRATION.md, TEE-1.
func TestE2eUserTee1(t *testing.T) { runUserTee1(t, false) }

// The same on streamed answers, as a release's seller gives them (userTeeWorldArgs.Streams).
func TestE2eUserTee1Stream(t *testing.T) { runUserTee1(t, true) }

func runUserTee1(t *testing.T, streams bool) {
	t.Helper()
	const slowFirstToken = 300 * time.Millisecond
	machines := userTeeMachines(10)
	for index, machine := range machines {
		machine.LoadHintMilli = 990
		if index < 2 {
			machine.FirstToken = slowFirstToken
		}
	}
	// the seller says this one is idle and every other full
	favored := machines[5]
	favored.LoadHintMilli = 1
	runUserTeeCase(t, 1, &userTeeWorldArgs{Instances: machines, CacheLifetime: 24 * time.Hour, FirstTokenP95: time.Millisecond, Streams: streams, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, userTeeRecorded)
		closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: line 01 stands.", "Maple canary: line 15 stands.", "The second answers.",
			"The second takes it.", "A third machine takes it.", "The lines are right.", "The next machine takes it.")
	}}, func(ctx context.Context, world *userTeeWorld) {
		dana := world.addPerson(ctx, "user-tee-1-dana")
		service := world.seller.service

		// Dana's earlier runs, short ones of her Codex. A machine she has no time for counts as the policy's figure, which
		// stands low here, so her device comes to try all ten.
		gateway := dana.openGateway(ctx)
		defer gateway.close()
		earlier := &userTeeRuns{person: dana, gateway: gateway, atOnce: userTeeCodexCount}
		earlier.reset()
		favoredCount := 0
		draw := func() (*sidecar.InferTeePairForTest, map[string]time.Duration) {
			before := dana.firstTokens()
			earlier.codex(ctx, 1)
			pair := earlier.pairs[len(earlier.pairs)-1]
			if pair.First.InstanceId == favored.Id || pair.Second.InstanceId == favored.Id {
				favoredCount += 1
			}
			return pair, before
		}
		for len(dana.firstTokens()) < len(machines) {
			if earlier.runCount == 200 {
				world.t.Fatalf("after %d runs the device has times for %v alone", earlier.runCount, dana.firstTokens())
			}
			draw()
		}
		for _, machine := range machines[:2] {
			if latency := dana.firstTokens()[machine.Id]; latency < slowFirstToken {
				world.t.Fatalf("the device measured %v to the first token of %s, which takes %v", latency, machine.Id, slowFirstToken)
			}
		}
		world.publishPolicy(func(policy *sidecar.ComputePolicy) {
			p95 := (5 * time.Second).Milliseconds()
			policy.Provider(service.Slug()).Models[0].HarnessSettings.FirstTokenP95.Off = sidecar.InferFirstTokenTimes{
				Under8K: p95, Under32K: p95, Through128K: p95, Over128K: p95,
			}
		})
		dana.fetchPolicy(ctx)
		for range 40 {
			pair, before := draw()
			requireUserTeeFasterKept(world.t, pair, before)
		}
		if limit := userTeeShareMax(earlier.runCount, 0.2); limit < favoredCount {
			world.t.Fatalf("the machine the seller called idle was drawn in %d of %d runs, wanted at most %d", favoredCount, earlier.runCount, limit)
		}
		if served, kept := userTeeCallCounts(service.Calls()), earlier.keptCounts(); !maps.Equal(served, kept) {
			world.t.Fatalf("the seller served %v, and the runs kept %v", served, kept)
		}
		world.reached(fmt.Sprintf("%d earlier runs", earlier.runCount))

		// Step 1: her run's first call reads the seller's list and evidence itself, through the broker's tunnel.
		before, reads, lists := dana.firstTokens(), len(service.EvidenceReads()), len(service.ListReads())
		tunnels := world.ingress.count(http.MethodGet, "/v1/tunnel")
		base := len(service.Calls())
		agent := dana.newAgent("order-book", userTeeModel, sidecar.HarnessHedgeOn)
		agent.writeFile("notes.txt", "Cedar canary: the order book opens on Monday.\n")
		ask := func(number int, text string) *userTeeTurn {
			world.scriptTurn(&computetest.FakeTeeTurn{ToolCalls: []*computetest.FakeTeeToolCall{{Id: fmt.Sprintf("call-read-%02d", number), Name: "read", Arguments: `{"path":"notes.txt"}`}}})
			world.script(fmt.Sprintf("Maple canary: line %02d stands.", number))
			return agent.prompt(ctx, text)
		}
		head := "Juniper canary. " + strings.Repeat("The order book lists parts, counts and dates for the workshop. ", 180)
		turns := []*userTeeTurn{ask(1, head+"Check the first line against the notes.")}
		pair := agent.requirePair()
		requireUserTeeFasterKept(world.t, pair, before)
		if len(service.EvidenceReads()) <= reads || len(service.ListReads()) <= lists || world.ingress.count(http.MethodGet, "/v1/tunnel") <= tunnels {
			world.t.Fatalf("the run began without reading the seller's list and evidence itself: %d evidence reads, %d lists, %d tunnels",
				len(service.EvidenceReads())-reads, len(service.ListReads())-lists, world.ingress.count(http.MethodGet, "/v1/tunnel")-tunnels)
		}

		// Step 2: thirty calls, two for each prompt, all on the kept instance and warm from the second on.
		for number := 2; number <= 15; number += 1 {
			turns = append(turns, ask(number, fmt.Sprintf("Check line %02d against the notes.", number)))
		}
		calls := service.Calls()[base:]
		if len(calls) != 30 {
			world.t.Fatalf("the run made %d calls, wanted 30", len(calls))
		}
		for index, call := range calls {
			if call.InstanceId != pair.First.InstanceId || call.Err != nil {
				world.t.Fatalf("call %d went to %s, not the kept %s: %v", index+1, call.InstanceId, pair.First.InstanceId, call.Err)
			}
			if 0 < index && call.Usage.CachedInputTokens*10 < call.Usage.InputTokens*9 {
				world.t.Fatalf("call %d read %d of its %d input tokens from the cache", index+1, call.Usage.CachedInputTokens, call.Usage.InputTokens)
			}
		}
		shown := []int64{}
		for _, turn := range turns {
			requireUserTeeServedBy(world.t, turn, pair.First.InstanceId)
			for _, usage := range turn.usages {
				cached := int64(0)
				usage.Decode("cachedTokens", &cached)
				shown = append(shown, cached)
			}
		}
		if len(shown) != len(calls) {
			world.t.Fatalf("the app showed the usage of %d calls, wanted %d", len(shown), len(calls))
		}
		for index, call := range calls {
			if shown[index] != int64(call.Usage.CachedInputTokens) {
				world.t.Fatalf("the app showed %d cached tokens for call %d, the seller reported %d", shown[index], index+1, call.Usage.CachedInputTokens)
			}
		}
		if kept := agent.requirePair(); *kept != *pair {
			world.t.Fatalf("the run's pair changed with no cause: %+v, then %+v", pair, kept)
		}
		world.reached("thirty calls")
		world.cutAt(ctx, 0, 3, dana)

		// Step 3: the kept instance sends no first token, so past the model's 95th percentile, which passes in real time, the
		// second is asked too.
		first, second := service.Instance(pair.First.InstanceId), service.Instance(pair.Second.InstanceId)
		base = len(service.Calls())
		stall := computetest.NewScriptedStall(0)
		defer stall.Release()
		world.scriptTurn(&computetest.FakeTeeTurn{Text: "Too late.", Stall: stall})
		world.script("The second answers.")
		after := agent.send("Is the book ready?")
		select {
		case <-stall.Reached():
		case <-ctx.Done():
			world.t.Fatal("the kept instance never opened the call")
		}
		turn := agent.await(ctx, after)
		requireUserTeeServedBy(world.t, turn, second.Id())
		calls = service.Calls()[base:]
		if len(calls) != 2 || calls[0].InstanceId != first.Id() || calls[1].InstanceId != second.Id() || turn.answer != "The second answers." {
			world.t.Fatalf("the hedge went to %v, wanted %s and then %s; the answer was %q", userTeeCallCounts(calls), first.Id(), second.Id(), turn.answer)
		}
		if kept := agent.requirePair(); *kept != *pair {
			world.t.Fatalf("a hedge changed the run's pair: %+v, then %+v", pair, kept)
		}
		// Her app gave up the call at the kept instance, but a call that was sent costs what is made of it, so the broker
		// still waits for its answer (owner decision 1283). The answer comes now: no record holds it, and she pays for it.
		stall.Release()
		awaitPassiveVaultT3(world.t, ctx, "the answer to the call her app gave up", func(context.Context) (bool, error) {
			return service.Calls()[base].Usage != nil, nil
		})
		world.givenUp = append(world.givenUp, calls[0].InvocationId)

		// The kept instance is full: the call moves to the second, which the run then keeps.
		refusals := world.refusalCount(http.StatusTooManyRequests)
		base = len(service.Calls())
		first.SetCapacity(-1)
		world.script("The second takes it.")
		requireUserTeeServedBy(world.t, agent.prompt(ctx, "And the last line?"), second.Id())
		if moved, ok := dana.pair(agent.runId); !ok || moved.First != pair.Second || world.refusalCount(http.StatusTooManyRequests) != refusals+1 || len(service.Calls()) != base+1 {
			world.t.Fatalf("one refusal did not move the run to its second: %+v after %d refusals", moved, world.refusalCount(http.StatusTooManyRequests)-refusals)
		}
		// Full there too: a fresh pair.
		second.SetCapacity(-1)
		world.script("A third machine takes it.")
		turn = agent.prompt(ctx, "Close the book.")
		fresh, ok := dana.pair(agent.runId)
		if !ok || fresh.First.InstanceId == first.Id() || fresh.First.InstanceId == second.Id() || fresh.Second.InstanceId == second.Id() {
			world.t.Fatalf("a refusal by both drew no fresh pair: %+v", fresh)
		}
		requireUserTeeServedBy(world.t, turn, fresh.First.InstanceId)
		first.SetCapacity(0)
		second.SetCapacity(0)
		world.reached("the hedge and the refusals")
		world.cutAt(ctx, 1, 3, dana)

		// Step 4: twenty-five idle minutes. The pass has lapsed and is taken again; the instance and its cache are kept.
		world.script("Still here.")
		warm := agent.prompt(ctx, "Reopen the book.")
		requireUserTeeServedBy(world.t, warm, fresh.First.InstanceId)
		dana.modelCalls(ctx)
		reads, base = len(service.EvidenceReads()), len(service.Calls())
		world.seller.clock.Advance(25 * time.Minute)
		world.cutAt(ctx, 2, 3, dana)
		world.script("Still here.")
		idle := agent.prompt(ctx, "Anything new since?")
		requireUserTeeServedBy(world.t, idle, fresh.First.InstanceId)
		calls = service.Calls()[base:]
		if len(calls) != 1 || calls[0].Usage.CachedInputTokens*10 < calls[0].Usage.InputTokens*9 {
			world.t.Fatalf("the call after the idle gap found no warm prefix: %d calls, %+v", len(calls), calls[0].Usage)
		}
		if kept, ok := dana.pair(agent.runId); !ok || *kept != *fresh {
			world.t.Fatalf("an idle gap changed the run's pair: %+v, then %+v", fresh, kept)
		}
		if gap := idle.attestations[0].VerifiedMillis - warm.attestations[0].VerifiedMillis; len(service.EvidenceReads()) <= reads || gap < (25*time.Minute).Milliseconds() {
			world.t.Fatal("the kept instance's lapsed pass was not checked again")
		}
		world.reached("the idle gap")

		// The kept machine restarts under another key. Its pass lapses, so her device checks it again and finds that it is not
		// the one the run was kept on: the run takes a pair as the machines stand now, and nothing is sealed to the old key.
		former := fresh.First.KeySha256
		if err := service.Instance(fresh.First.InstanceId).RotateKey(); err != nil {
			world.t.Fatal(err)
		}
		world.seller.clock.Advance(11 * time.Minute)
		world.script("Open again.")
		restarted := agent.prompt(ctx, "Is it open after the restart?")
		rekeyed, ok := dana.pair(agent.runId)
		if !ok || rekeyed.First.KeySha256 == former || rekeyed.Second.KeySha256 == former {
			world.t.Fatalf("the run still keeps a machine under the key it gave up: %+v", rekeyed)
		}
		requireUserTeeServedBy(world.t, restarted, rekeyed.First.InstanceId)
		if served := restarted.attestations[0].GetKeySha256(); !bytes.Equal(served, rekeyed.First.KeySha256[:]) {
			world.t.Fatalf("the message names key %x, the run keeps %x", served, rekeyed.First.KeySha256)
		}
		world.reached("the changed key")

		checkUserTeeOtherRuns(ctx, world, dana, agent)
		world.reached("her other runs")
		checkUserTeeGateway(ctx, world, dana, gateway)
		world.reached("the gateway")

		// The seller takes the kept machine down while her device holds the nonces it fetched for the next call. The seller
		// answers that call that the machine is gone, and the same call goes on with a fresh pair: she is asked nothing.
		world.script("One more line.")
		agent.prompt(ctx, "And one more line?")
		awaitPassiveVaultT3(world.t, ctx, "the next call's admission", func(context.Context) (bool, error) {
			return sidecar.InferTeeAheadForTest(dana.running, agent.runId)
		})
		down, ok := dana.pair(agent.runId)
		if !ok {
			world.t.Fatal("the run keeps no pair")
		}
		service.Instance(down.First.InstanceId).Withdraw()
		world.goneCount += 1
		base = len(service.Calls())
		world.script("The next machine takes it.")
		turn = agent.prompt(ctx, "Close the last line.")
		replaced, ok := dana.pair(agent.runId)
		if !ok || replaced.First.InstanceId == down.First.InstanceId || replaced.Second.InstanceId == down.First.InstanceId {
			world.t.Fatalf("the run keeps %+v after the seller took down %s", replaced, down.First.InstanceId)
		}
		requireUserTeeServedBy(world.t, turn, replaced.First.InstanceId)
		if gone := world.refusalCount(http.StatusNotFound); gone != world.goneCount || len(service.Calls()) != base+1 {
			world.t.Fatalf("the seller answered %d calls that a machine is gone and served %d", gone, len(service.Calls())-base)
		}
		world.reached("the machine taken down")
		world.requireScriptSpent(0)

		runInstances := map[string]bool{}
		for _, call := range world.requireServedRecorded(ctx, dana) {
			if call.runId == agent.runId {
				runInstances[call.body.GetAttestation().GetInstanceId()] = true
			}
		}
		if kept := (map[string]bool{first.Id(): true, second.Id(): true, fresh.First.InstanceId: true, rekeyed.First.InstanceId: true,
			replaced.First.InstanceId: true}); !maps.Equal(runInstances, kept) {
			world.t.Fatalf("the record names machines %v for the run, which kept %v", runInstances, kept)
		}
		// the broker's recovery comes round to the refused calls
		world.clock.Advance(time.Hour)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEE-1 prompt": "Juniper canary", "TEE-1 answer": "Maple canary", "TEE-1 file": "Cedar canary"})
		world.reached("the record, the ledger and the captures")
	})
}

// The other devices of people read between them every call the seller answered, but those an app had given up, each naming
// the machine that served it. The answer is the calls as they read them.
func (self *userTeeWorld) requireServedRecorded(ctx context.Context, people ...*userTeePerson) []*userTeeModelCall {
	t, service := self.t, self.seller.service
	t.Helper()
	served, recorded := map[string]int{}, map[string]int{}
	for _, call := range service.Calls() {
		if call.Usage != nil && !slices.Contains(self.givenUp, call.InvocationId) {
			served[call.InstanceId] += 1
		}
	}
	calls := []*userTeeModelCall{}
	for _, person := range people {
		calls = append(calls, person.modelCalls(ctx)...)
	}
	for _, call := range calls {
		recorded[call.body.GetAttestation().GetInstanceId()] += 1
		if call.body.GetRoute() != sidecar.RecordModelCallRouteTee || call.body.GetProvider() != service.Slug() {
			t.Fatalf("a recorded call is on route %q at %q", call.body.GetRoute(), call.body.GetProvider())
		}
	}
	if !maps.Equal(served, recorded) {
		states := []string{}
		for _, person := range people {
			states = append(states, person.recordState())
		}
		t.Fatalf("the record holds calls on %v, the seller served %v: %s", recorded, served, strings.Join(states, "; "))
	}
	return calls
}

// Dana's second agent draws a pair of its own. A child her agent launches on the same model reads the head its parent
// wrote, so it keeps its parent's instance (D-CACHE-8, §6.6.1) and holds no pair of its own.
func checkUserTeeOtherRuns(ctx context.Context, world *userTeeWorld, dana *userTeePerson, agent *userTeeAgent) {
	world.t.Helper()
	service := world.seller.service
	kept, _ := dana.pair(agent.runId)
	other := dana.newAgent("stock-list", userTeeModel, sidecar.HarnessHedgeOff)
	for range 3 {
		world.script("Counted.")
		requireUserTeeServedBy(world.t, other.prompt(ctx, "Count the stock."), other.requirePair().First.InstanceId)
	}
	if still, ok := dana.pair(agent.runId); !ok || *still != *kept {
		world.t.Fatalf("another agent's run changed this one's pair: %+v, then %+v", kept, still)
	}

	harness, err := dana.running.Harness()
	if err != nil {
		world.t.Fatal(err)
	}
	dana.turnReviewsOff()
	base := len(service.Calls())
	world.scriptPlan("The lines are checked")
	world.scriptTool(sidecar.HarnessToolAgentLaunch, map[string]any{"name": "line-check", "model": userTeeModel, "instructions": "Check the lines again.", "hedge": "off"})
	// The parent's next call and the child's first open in either order. The child's answer is held until its parent
	// settled, so it always wakes the parent for one call more.
	ask := "Have the lines checked."
	settled := make(chan struct{})
	for range 2 {
		world.scriptTurn(&computetest.FakeTeeTurn{Text: "Checked.", OnOpen: func(body []byte) {
			if !strings.Contains(string(body), ask) {
				select {
				case <-settled:
				case <-ctx.Done():
				}
			}
		}})
	}
	world.script("The lines are right.")
	after := agent.send(ask)
	launched := agent.await(ctx, after)
	close(settled)
	requireUserTeeServedBy(world.t, launched, kept.First.InstanceId)
	children := slices.DeleteFunc(harness.Agents(), func(child sidecar.HarnessAgent) bool { return child.Name() != "line-check" })
	if len(children) != 1 {
		world.t.Fatalf("the agent launched %d children, wanted one; its tools answered %q", len(children), launched.toolAnswers())
	}
	child := &userTeeAgent{person: dana, id: children[0].Id().String(), runId: children[0].Run().Id(), agent: children[0]}
	checked := child.await(ctx, 0)
	requireUserTeeServedBy(world.t, checked, kept.First.InstanceId)
	if checked.answer != "Checked." {
		world.t.Fatalf("the child answered %q", checked.answer)
	}
	woken := agent.await(ctx, after+len(launched.events))
	requireUserTeeServedBy(world.t, woken, kept.First.InstanceId)
	calls := service.Calls()[base:]
	if len(calls) != 5 || userTeeCallCounts(calls)[kept.First.InstanceId] != 5 || woken.answer != "The lines are right." {
		world.t.Fatalf("the parent's and its child's calls went to %v, wanted 5 on %s; the answer was %q", userTeeCallCounts(calls), kept.First.InstanceId, woken.answer)
	}
	if _, ok := dana.pair(child.runId); ok {
		world.t.Fatal("the child holds a pair of its own")
	}
}

// The gateway on a person's laptop, where other harnesses send their model calls.
type userTeeGateway struct {
	world     *userTeeWorld
	server    *sidecar.GatewayServer
	fronts    *sidecar.GatewayFronts
	processes *sidecartest.FakeProcessTable
	client    *http.Client
	callCount atomic.Int64
}

// Serves the gateway on the person's laptop, with a standing grant for her Codex, until close.
func (self *userTeePerson) openGateway(ctx context.Context) *userTeeGateway {
	t := self.world.t
	t.Helper()
	router, err := self.running.InferRouter()
	if err != nil {
		t.Fatal(err)
	}
	clock := self.world.seller.clock
	processes := sidecartest.NewFakeProcessTable(clock)
	mcpSettings := mcp.NewMcpServerSettings(self.device.Settings, sidecar.Version)
	mcpSettings.Processes = processes
	ports := sidecar.DefaultGatewaySettings()
	ports.PortFirst, ports.PortLast = 51000, 59000
	server := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{StateDirectory: t.TempDir(), Settings: ports, Clock: clock, Processes: processes})
	hosts := &gatewaySessionNetwork{Sidecar: self.running, router: router}
	server.SetHosts(hosts)
	server.SetRunBinder(mcp.NewMcpServer(nil, mcpSettings).Binder().GatewayRunBinder())
	fronts := server.MountFronts(&sidecar.GatewayFrontsArgs{Recorder: sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts, Clock: clock})})
	// the grant and a first token bound to a Codex process, which starts the listener
	mintGatewaySession(t, ctx, server, processes, userTeeCodex)
	return &userTeeGateway{world: self.world, server: server, fronts: fronts, processes: processes,
		client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: userTeeCodexCount}}}
}

// Closes the gateway, its fronts and their connections.
func (self *userTeeGateway) close() {
	self.client.CloseIdleConnections()
	self.fronts.Close()
	self.server.Close()
}

// A Codex process the person starts, which asks for its token through ur as her Codex is set up to: the token is that
// process's run handle. exit ends the process.
func (self *userTeeGateway) codex(ctx context.Context) (token string, exit func()) {
	self.world.t.Helper()
	process := self.processes.Spawn(1, "codex")
	command := self.processes.Spawn(process.Identity.Pid, "ur")
	minted, err := self.server.MintToken(ctx, &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl, PeerPid: int64(command.Identity.Pid)},
		&sidecar.GatewayTokenParams{Harness: "codex", Agent: userTeeCodex})
	if err != nil || !minted.Bound {
		self.world.t.Fatalf("a Codex process has no run handle: %+v, %v", minted, err)
	}
	self.processes.Exit(command.Identity.Pid)
	return minted.Token, func() { self.processes.Exit(process.Identity.Pid) }
}

// Sends one call under token with a question of its own after head: the gateway's status and answer. session is the
// caller's session id, empty for one that names none.
func (self *userTeeGateway) call(ctx context.Context, token string, head string, session string) (int, string, error) {
	number := self.callCount.Add(1)
	body, err := json.Marshal(map[string]any{
		"model": userTeeModel, "store": false, "instructions": head,
		"input": []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": fmt.Sprintf("Question %d.", number)}}}},
	})
	if err != nil {
		return 0, "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+net.JoinHostPort("127.0.0.1", strconv.Itoa(self.server.Status().Port))+"/v1/responses", strings.NewReader(string(body)))
	if err != nil {
		return 0, "", err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Idempotency-Key", fmt.Sprintf("user-tee-%d", number))
	if session != "" {
		request.Header.Set("Session-Id", session)
	}
	response, err := self.client.Do(request)
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	return response.StatusCode, string(answer), err
}

// Dana's Codex through the gateway on her laptop. Bound to its process, its calls keep the instance of the run they are
// recorded in. A caller with no run handle and no session keeps one by the hash of its head, unless the head is too
// short for the seller to cache: then each call draws.
func checkUserTeeGateway(ctx context.Context, world *userTeeWorld, dana *userTeePerson, gateway *userTeeGateway) {
	world.t.Helper()
	service := world.seller.service

	// Sends count calls under token, each with its own question under the same head: the instances that served them.
	send := func(token string, head string, session string, count int) []string {
		world.t.Helper()
		base := len(service.Calls())
		for range count {
			world.script("Willow canary.")
			if status, answer, err := gateway.call(ctx, token, head, session); err != nil || status != http.StatusOK || !strings.Contains(answer, "Willow canary.") {
				world.t.Fatalf("the gateway's answer: %d %s, %v", status, answer, err)
			}
		}
		served := []string{}
		for _, call := range service.Calls()[base:] {
			served = append(served, call.InstanceId)
		}
		if len(served) != count {
			world.t.Fatalf("%d gateway calls reached the seller %d times", count, len(served))
		}
		return served
	}
	long := strings.Repeat("Keep every part number as it is written in the workshop's list. ", 100)
	kept := func(what string, served []string, before []*sidecar.InferTeePairForTest) {
		world.t.Helper()
		if len(slices.Compact(slices.Clone(served))) != 1 {
			world.t.Fatalf("%s was served by %v, wanted one instance", what, served)
		}
		added := slices.DeleteFunc(dana.pairs(), func(pair *sidecar.InferTeePairForTest) bool {
			return slices.ContainsFunc(before, func(held *sidecar.InferTeePairForTest) bool {
				return held.RunId == pair.RunId && held.Conversation == pair.Conversation
			})
		})
		if len(added) != 1 || added[0].First.InstanceId != served[0] {
			world.t.Fatalf("%s keeps %d new pairs, wanted one on %s", what, len(added), served[0])
		}
	}
	bound, exit := gateway.codex(ctx)
	before := dana.pairs()
	kept("Codex under its run handle", send(bound, long, "dana-codex-session", 4), before)
	exit()

	process := gateway.processes.Spawn(1, "other-tool")
	plain, err := gateway.server.MintToken(ctx, &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl, PeerPid: int64(process.Identity.Pid)},
		&sidecar.GatewayTokenParams{Harness: "codex", Agent: userTeeCodex})
	if err != nil || plain.Bound {
		world.t.Fatalf("a token outside a harness: %+v, %v", plain, err)
	}
	before = dana.pairs()
	kept("a caller with no handle or session", send(plain.Token, long, "", 4), before)

	before = dana.pairs()
	short := send(plain.Token, "Answer briefly.", "", 24)
	if len(dana.pairs()) != len(before) {
		world.t.Fatal("a head under the seller's minimum kept a pair")
	}
	slices.Sort(short)
	if len(slices.Compact(short)) < 2 {
		world.t.Fatalf("24 calls with a head under the seller's minimum all went to %s", short[0])
	}
}

// A world of machines where the one named fast always answers first. A machine her device has no time for counts as the
// policy's figure, which stands low here, so she comes to try them all. The runs overlap, so each machine takes its own
// time. record says where the case reads her record, and says what her app must have shown.
func userTeeFastWorldArgs(machines []*computetest.FakeTeeInstanceArgs, fast *computetest.FakeTeeInstanceArgs, record string, says ...string) *userTeeWorldArgs {
	for _, machine := range machines {
		if machine != fast {
			machine.FirstToken = 200 * time.Millisecond
		}
	}
	return &userTeeWorldArgs{Instances: machines, FirstTokenP95: time.Millisecond, FirstTokenWaits: true, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, record)
		closing.Screens().Says(userTeeLaptop, userTeeView, says...)
	}}
}

// See INTEGRATION.md, TEE-2.
func TestE2eUserTee2(t *testing.T) {
	machines := userTeeMachines(10)
	fast := machines[3]
	// Step 3's refusal, which her app and ur each show.
	const narrow = "prepare covers 4 of 10 instances, fewer than the required 5"
	args := userTeeFastWorldArgs(machines, fast, "the case reads the narrowed run's refusal (requireTeepRefusalsRecorded), and TestE2eUserTee2ThreeMachines the calls of 300 runs such as these (requireServedRecorded)",
		"Done.", string(sidecar.InferErrorTeeUnverified), narrow)
	declare := args.Close
	args.Close = func(closing *caseClose) {
		declare(closing)
		closing.settings.DropTraffic = true
		closing.leaveOut("the traffic of 2,000 runs is more than the container's 9 GB of memory hold; TestE2eUserTee2ThreeMachines scans that of 300 runs such as these", sidecartest.CaseCheckPrivacy)
	}
	runUserTeeCase(t, 2, args, func(ctx context.Context, world *userTeeWorld) {
		dana := world.addPerson(ctx, "user-tee-2-dana")
		gateway := dana.openGateway(ctx)
		defer gateway.close()
		runs := &userTeeRuns{person: dana, gateway: gateway, atOnce: userTeeCodexCount}

		// Step 3, which needs none of the runs: a broker that has keys for four of the ten machines listed.
		world.ingress.setNarrow(func(answer *protocol.InferPrepareAnswer) { answer.Instances = answer.Instances[:4] })
		narrowed := dana.newAgent("narrowed", userTeeModel, sidecar.HarnessHedgeOff)
		narrowed.requireRefused(ctx, "Run this errand.", sidecar.InferErrorTeeUnverified, narrow)
		if _, ok := dana.pair(narrowed.runId); ok {
			world.t.Fatal("a narrowed prepare left the run a pair")
		}
		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorTeeUnverified, narrow)
		dana.requireTeepRefusalsRecorded(ctx, narrowed.runId)
		world.ingress.setNarrow(nil)
		world.reached("the narrowed prepare")
		world.cutAt(ctx, 0, 2, dana)

		// Steps 1 and 2.
		runs.reset()
		runs.agents(ctx, 10)
		runs.codex(ctx, 990)
		world.cutAt(ctx, 1, 2, dana)
		runs.codex(ctx, 1000)
		runs.requireShares(fast.Id, 2000, 10)
		world.reached("2,000 runs")

		world.requireScriptSpent(0)
		world.requireLedger(ctx, directFixtureFunding, dana)
	})
}

// TEE-2's Also: of three machines none is drawn for more than two thirds of the runs, each recorded where it ran. One of
// them is listed twice, under two names, and is one machine still: no run draws it twice, which one pair in six of the
// four listed would.
func TestE2eUserTee2ThreeMachines(t *testing.T) {
	machines := userTeeMachines(4)
	fast, twin, alias := machines[0], machines[2], machines[3]
	twin.Platform, alias.Platform = "one-board", "one-board"
	runUserTeeCase(t, 2, userTeeFastWorldArgs(machines, fast, userTeeRecorded, "Done."), func(ctx context.Context, world *userTeeWorld) {
		dana := world.addPerson(ctx, "user-tee-2-dana")
		gateway := dana.openGateway(ctx)
		defer gateway.close()
		// few at once: the first reach a broker that has served nothing yet, and wait there for the account's one row
		runs := &userTeeRuns{person: dana, gateway: gateway, atOnce: 4}
		runs.reset()
		runs.agents(ctx, 10)
		runs.codex(ctx, 90)
		world.cutAt(ctx, 0, 1, dana)
		runs.codex(ctx, 200)
		runs.requireShares(fast.Id, 300, 3)
		world.reached("300 runs on three machines")

		world.requireScriptSpent(0)
		if calls := world.requireServedRecorded(ctx, dana); len(calls) != 300 {
			world.t.Fatalf("the record holds %d calls, wanted one of each of the 300 runs", len(calls))
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
	})
}

// Short runs on the seller's model and what they drew, by machine: how many runs each was drawn for and how many it
// served.
type userTeeRuns struct {
	person  *userTeePerson
	gateway *userTeeGateway
	// how many Codex runs are at work at once, at most userTeeCodexCount
	atOnce int
	// what each Codex run is asked and answered where the close looks at her Codex, which then shows both; a plain errand
	// where errand is empty
	errand   string
	answer   string
	runCount int
	// the seller's calls before the runs counted
	base int
	// the runs seen, those before the last reset too
	seen map[sidecar.Id]bool
	// each run's pair since the last reset
	pairs []*sidecar.InferTeePairForTest
}

// Counts from here.
func (self *userTeeRuns) reset() {
	if self.seen == nil {
		self.seen = map[sidecar.Id]bool{}
	}
	self.base, self.pairs = len(self.person.world.seller.service.Calls()), nil
}

// Count agents the person starts in the app, one after another, each given one errand.
func (self *userTeeRuns) agents(ctx context.Context, count int) {
	t := self.person.world.t
	t.Helper()
	for range count {
		self.runCount += 1
		agent := self.person.newAgent(fmt.Sprintf("errand-%04d", self.runCount), userTeeModel, sidecar.HarnessHedgeOff)
		self.person.world.script("Done.")
		turn := agent.prompt(ctx, "Run this errand.")
		requireUserTeeServedBy(t, turn, agent.requirePair().First.InstanceId)
		if err := self.person.view.Close(agent.id); err != nil {
			t.Fatal(err)
		}
	}
	self.collect(count)
}

// Count short runs of the person's Codex, started one after another with up to atOnce at work, each a process of its
// own that asks once through the gateway.
func (self *userTeeRuns) codex(ctx context.Context, count int) {
	t := self.person.world.t
	t.Helper()
	errand, answered := "Run one errand.", "Done."
	if self.errand != "" {
		errand, answered = self.errand, self.answer
	}
	for done := 0; done < count; {
		// read before the device forgets the pairs of the runs used longest ago
		batch := min(count-done, 500)
		slots := make(chan struct{}, self.atOnce)
		failures := make(chan error, batch)
		for range batch {
			slots <- struct{}{}
			self.runCount += 1
			self.person.world.script(answered)
			token, exit := self.gateway.codex(ctx)
			go func() {
				defer func() { <-slots }()
				defer exit()
				status, answer, err := self.gateway.call(ctx, token, errand, "")
				if err != nil || status != http.StatusOK || !strings.Contains(answer, answered) {
					failures <- fmt.Errorf("the gateway's answer: %d %s, %v", status, answer, err)
					return
				}
				if self.errand != "" {
					showUserTee(userTeeLaptop, userTeeCodexShown, errand+"\n"+answer)
				}
			}()
		}
		for range cap(slots) {
			slots <- struct{}{}
		}
		if len(failures) != 0 {
			t.Fatalf("%d of %d Codex runs failed: %v", len(failures), batch, <-failures)
		}
		self.collect(batch)
		done += batch
	}
}

// How many runs since the last reset keep each machine.
func (self *userTeeRuns) keptCounts() map[string]int {
	kept := map[string]int{}
	for _, pair := range self.pairs {
		kept[pair.First.InstanceId] += 1
	}
	return kept
}

// Takes the pairs of the count runs made since the last collect.
func (self *userTeeRuns) collect(count int) {
	t := self.person.world.t
	t.Helper()
	found := 0
	for _, pair := range self.person.pairs() {
		if self.seen[pair.RunId] {
			continue
		}
		self.seen[pair.RunId] = true
		self.pairs = append(self.pairs, pair)
		found += 1
		if pair.First.Chip == pair.Second.Chip || pair.First.InstanceId == pair.Second.InstanceId || pair.Second.InstanceId == "" {
			t.Fatalf("a run drew one machine twice: %+v", pair)
		}
	}
	if found != count {
		t.Fatalf("%d runs drew %d pairs", count, found)
	}
}

// Requires that count runs on boardCount machines were spread: none drawn for more than about 2 in boardCount of them,
// so none served more, though the machine named fast wins the pairs it is in.
func (self *userTeeRuns) requireShares(fast string, count int, boardCount int) {
	t := self.person.world.t
	t.Helper()
	if len(self.pairs) != count {
		t.Fatalf("the counts hold %d runs, wanted %d", len(self.pairs), count)
	}
	drawn, served, kept := map[[32]byte]int{}, map[[32]byte]int{}, self.keptCounts()
	var fastChip [32]byte
	for _, pair := range self.pairs {
		served[pair.First.Chip] += 1
		for _, target := range []sidecar.InferTeeTargetForTest{pair.First, pair.Second} {
			drawn[target.Chip] += 1
			if target.InstanceId == fast {
				fastChip = target.Chip
			}
		}
	}
	if calls := userTeeCallCounts(self.person.world.seller.service.Calls()[self.base:]); !maps.Equal(calls, kept) {
		t.Fatalf("the seller served %v, and the runs kept %v", calls, kept)
	}
	if len(drawn) != boardCount {
		t.Fatalf("the runs drew %d machines, wanted all %d", len(drawn), boardCount)
	}
	limit := userTeeShareMax(count, 2/float64(boardCount))
	for chip, drawnCount := range drawn {
		if limit < drawnCount {
			t.Fatalf("one machine was drawn for %d of %d runs and served %d, wanted at most %d", drawnCount, count, served[chip], limit)
		}
	}
	// it wins the pairs it is in, so what holds it back is the draw and not its speed
	if served[fastChip]*2 < drawn[fastChip] {
		t.Fatalf("the machine that always answers first served %d of the %d runs it was drawn for", served[fastChip], drawn[fastChip])
	}
	t.Logf("of %d runs on %d machines the one that always answers first served %d, wanted at most %d", count, boardCount, served[fastChip], limit)
}

// TEE-2's holders: no pair on two machines of one named custodian.
func TestE2eUserTee2NamedCustodians(t *testing.T) {
	t.Skip("not run: no device names the custodian of a seller's machine yet, only of a person's own cloud enclave (TEE-12). AttestVerifier's custody verifier is nil in every build (DESIGN-COMPUTE §19 holds attest-m15-02, " +
		"ctest-m15-01 and infer-m15-02), so every machine's holder is anonymous and no pair can be refused for sharing one")
}
