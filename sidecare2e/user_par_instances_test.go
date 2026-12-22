//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A model with more than one place to answer: Chutes runs one in three TEE machines, each with room for one call at a
// time, beside engy's model and the alternate Dana names for it. PAR-6's children spread over them, and PAR-9's refused
// call moves to another machine of its model before any alternate.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The TEE model at a second provider, which the policy lists under the same label.
const parTeeSecondModel = "ptest-" + teeWorldModelPart + "-off"

// The sellers and the TEE providers beside them.
type parInstances struct {
	*parSellers
	tee *teeComputeWorld
}

// Runs the case over the sellers and Chutes' three machines.
func withParInstances(t *testing.T, closing *caseClose, timeout time.Duration, run func(t testing.TB, ctx context.Context, instances *parInstances)) {
	t.Helper()
	var tee *teeComputeWorld
	withParRemote(t, closing, timeout, func(ctx context.Context, ledger *computeLedgerWorld, engine *parEngine) *parRemote {
		settings := defaultTeeComputeWorldSettings()
		for _, instance := range settings.Instances {
			instance.Capacity = 1
		}
		settings.ContextWindow, settings.MaxOutput = parSellerWindow, parSellerOutput
		settings.CatalogModel = func(row *protocol.InferCatalogModel) { row.Tools = true }
		settings.SecondListed, settings.Direct = true, parSellerExtension(ledger.t, engine)
		settings.FundingNanoUsd = parSellerFunding
		tee = newTeeComputeWorld(ledger.t, ctx, ledger, settings)
		return &parRemote{compute: tee.directComputeWorld, caller: tee.addTeeCallers(ctx, "dana-instances", 1)[0]}
	}, func(t testing.TB, ctx context.Context, remote *parRemote) {
		run(t, ctx, &parInstances{parSellers: remote.sellers(), tee: tee})
	})
}

// One answer of a TEE machine.
func parTeeTurn(answer string) *computetest.FakeTeeTurn {
	return &computetest.FakeTeeTurn{Text: answer, Usage: &computetest.FakeInferenceUsage{InputTokens: 1000, OutputTokens: 200}}
}

// What Chutes' answered calls cost, in nano-USD, and that nothing of the case was refused but for room, went outside
// the TEE or could be read on its way.
func (self *parInstances) teeCharges(t testing.TB) []int64 {
	t.Helper()
	charges := []int64{}
	for _, call := range self.tee.chutes.Calls() {
		if call.Err != nil || call.Usage == nil {
			t.Fatalf("a call at Chutes' machine %s ended %v", call.InstanceId, call.Err)
		}
		settings := self.tee.teeSettings
		charges = append(charges, (int64(call.Usage.InputTokens)*settings.InputMicroUsdPerMillion+
			int64(call.Usage.OutputTokens)*settings.OutputMicroUsdPerMillion)/1000)
	}
	for _, refusal := range self.tee.chutes.Refusals() {
		if refusal.Status != http.StatusTooManyRequests || !errors.Is(refusal.Err, computetest.ErrFakeTeeCapacity) {
			t.Fatalf("Chutes refused a request for another cause than room: %+v", refusal)
		}
	}
	if len(self.tee.second.Calls()) != 0 || len(self.tee.second.PlainRequests()) != 0 || len(self.tee.chutes.PlainRequests()) != 0 {
		t.Fatal("a TEE model's request went to the other provider, or outside its machines")
	}
	return charges
}

// The machines whose verified keys sealed a run's calls, in order, as the signed run names them.
func (self *parInstances) attested(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) []string {
	t.Helper()
	view, err := self.laptopRecord.SessionReader().Open(ctx, self.vaultId, agent.Run().Id())
	if err != nil {
		t.Fatalf("open %s's signed run: %v", agent.Name(), err)
	}
	named := []string{}
	for i, call := range view.Calls {
		if call.Body == nil || call.Body.GetModel() != teeWorldModel || call.Body.GetRoute() != sidecar.RecordModelCallRouteTee ||
			call.Body.GetAttestation().GetProvider() != self.tee.chutes.Slug() {
			t.Fatalf("%s's call %d has no attestation of a machine of Chutes: %v", agent.Name(), i+1, call.Body)
		}
		named = append(named, call.Body.GetAttestation().GetInstanceId())
	}
	return named
}

// PAR-6's spread: children launched together on a remote model each get a place of their own, on the model's other
// machines, or at the provider Dana named where the first has no room, with no wait before any of them.
func parChildrenSpread(ctx context.Context, t testing.TB, instances *parInstances, run *parStockRun) {
	t.Helper()
	instances.acknowledge(ctx, t, directFixtureDisclosure)
	instances.acknowledge(ctx, t, "inference:saygm")
	instances.setModels(ctx, t, parSaygmModel, "--alternate="+parEngyModel+"="+parSaygmModel)

	const sealedCount, openCount = 3, 4
	ask, before := instances.canary("PAR-6 spread prompt"), instances.counts()
	names, answers := []string{}, []string{}
	launches := []*computetest.ScriptedToolCall{}
	launch := func(name, model string) {
		names = append(names, name)
		answers = append(answers, instances.canary("PAR-6 "+name+" answer"))
		launches = append(launches, parCall(t, "launch-"+name, sidecar.HarnessToolAgentLaunch, map[string]any{"name": name, "model": model,
			"instructions": instances.canary("PAR-6 " + name + " task"), "tools": []string{"read"}, "hedge": "off"}))
	}
	for i := range sealedCount {
		launch(fmt.Sprintf("sealed-%d", i+1), teeWorldModel)
	}
	for i := range openCount {
		launch(fmt.Sprintf("open-%d", i+1), parEngyModel)
	}
	// the children of one model are alike, so any of them may take any of its answers
	sealedHolds, openHolds := []*computetest.ScriptedStall{}, []*computetest.ScriptedStall{}
	for _, answer := range answers[:sealedCount] {
		turn, hold := parTeeTurn(answer), computetest.NewScriptedStall(0)
		turn.Stall = hold
		defer hold.Release()
		sealedHolds = append(sealedHolds, hold)
		if err := instances.tee.chutes.Script(turn); err != nil {
			t.Fatal(err)
		}
	}
	open := answers[sealedCount:]
	for i, answer := range open {
		turn, hold := parSellerHeld(parSellerTurn(answer, 200))
		defer hold.Release()
		openHolds = append(openHolds, hold)
		if i < openCount/2 {
			instances.engy.Script(turn)
		} else {
			instances.saygm.Script(turn)
		}
	}
	instances.engy.Script(parSellerBusy(), parSellerBusy())
	lead := instances.engine.script(t, ask, parPlans(t, "Have every part checked"), parCalls(launches...),
		parCalls(parCall(t, "wait-parts", sidecar.HarnessToolAgentWait, map[string]any{"agents": names, "mode": "all"})),
		parSays("All seven parts are in."))
	agent := instances.newAgent(t, "spreader")
	if err := instances.view.Prompt(agent.Id().String(), "Have every part checked. "+ask); err != nil {
		t.Fatal(err)
	}

	for i, hold := range slices.Concat(sealedHolds, openHolds) {
		awaitParStall(ctx, t, hold, fmt.Sprintf("call %d of the children", i+1))
	}
	// all seven are at work at once now, each at a place that took it
	at := map[string]bool{}
	for _, call := range instances.tee.chutes.Calls() {
		at[call.InstanceId] = true
	}
	if calls := len(instances.tee.chutes.Calls()); calls != sealedCount || len(at) != sealedCount {
		t.Fatalf("Chutes took %d calls at %d machines, want one at each of %d", calls, len(at), sealedCount)
	}
	instances.checkCalls(t, "four children beside each other", before, openCount, openCount/2)
	run.checkpoint(ctx, t, instances.parStack, func() {
		for _, hold := range slices.Concat(sealedHolds, openHolds) {
			hold.Release()
		}
		instances.events.await(ctx, t, "the lead's answer after its children", agent.Id(), 1, parSaid("All seven parts are in."))
	})
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}

	settled, working := parWaitResult(t, parLastRequest(t, lead), "wait-parts")
	arrived := map[string]string{}
	for _, answer := range settled {
		arrived[answer.Name] = answer.Message
	}
	got := []string{}
	for _, name := range names {
		got = append(got, arrived[name])
	}
	if len(settled) != len(names) || len(working) != 0 || !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(answers))) {
		t.Fatalf("the lead read %d answers with %d children at work, want each child's once", len(settled), len(working))
	}
	userBot4Flush(ctx, t, instances.laptopRecord)
	machines, moved := map[string]bool{}, 0
	for i, name := range names {
		child := instances.child(t, name)
		if retries := instances.retries(child); len(retries) != 0 {
			t.Fatalf("%s waited %v ms before its call found a place", name, retries)
		}
		moves := parMoved("SayGM answered: engy was busy")
		if slices.Contains(open[openCount/2:], arrived[name]) {
			instances.events.await(ctx, t, "the note that SayGM answered "+name, child.Id(), 1, moves)
		}
		notes := instances.events.of(child.Id(), moves)
		if i < sealedCount {
			named := instances.attested(ctx, t, child)
			if len(named) != 1 || machines[named[0]] || !at[named[0]] || len(notes) != 0 {
				t.Fatalf("%s's signed run names the machines %v", name, named)
			}
			machines[named[0]] = true
			continue
		}
		model := parEngyModel
		if slices.Contains(open[openCount/2:], arrived[name]) {
			model = parSaygmModel
			moved++
		}
		if (len(notes) == 1) != (model == parSaygmModel) {
			t.Fatalf("%s shows %d notes of a move, and %s answered it", name, len(notes), model)
		}
		parSellerRecord(ctx, t, instances.parSellers, child, []string{model})
	}
	if moved != openCount/2 {
		t.Fatalf("%d children were answered by the alternate, want %d", moved, openCount/2)
	}
	parSellerLedger(ctx, t, instances.parSellers, instances.teeCharges(t)...)
}

// PAR-9's first place to move: a machine with no room gives way to another machine of the same model at once, though
// Dana named an alternate, and the run goes on there.
func parInstanceFirst(ctx context.Context, t testing.TB, instances *parInstances, run *parStockRun) {
	t.Helper()
	instances.setModels(ctx, t, parTeeSecondModel, "--alternate="+teeWorldModel+"="+parTeeSecondModel)
	agent := instances.openOn(t, "vault-room", teeWorldModel, `,"tools":["read"]`)
	private := []string{}
	ask := func(label string) {
		t.Helper()
		prompt, answer := instances.canary("PAR-9 "+label+" prompt"), instances.canary("PAR-9 "+label+" answer")
		private = append(private, prompt, answer)
		if err := instances.tee.chutes.Script(parTeeTurn(answer)); err != nil {
			t.Fatal(err)
		}
		instances.prompt(t, agent, prompt)
		instances.answered(ctx, t, agent, answer, teeWorldModel)
	}
	ask("first sealed")
	first := instances.tee.chutes.Calls()[0].InstanceId
	instances.tee.chutes.Instance(first).SetCapacity(-1)
	run.checkpoint(ctx, t, instances.parStack, func() { ask("moved sealed") })
	calls := instances.tee.chutes.Calls()
	if len(calls) != 2 || calls[1].InstanceId == first || len(instances.tee.chutes.Refusals()) != 1 {
		t.Fatalf("the refused call left %d answers and %d refusals at Chutes, want another machine's answer after one refusal",
			len(calls), len(instances.tee.chutes.Refusals()))
	}
	if retries := instances.retries(agent); len(retries) != 0 {
		t.Fatalf("the refused call waited %v ms first", retries)
	}
	if moves := instances.events.of(agent.Id(), func(event *sidecar.HarnessEvent) bool {
		note := ""
		return event.Decode("providerMove", &note)
	}); len(moves) != 0 {
		t.Fatal("the run noted another provider, though its own answered")
	}
	for _, call := range calls {
		for _, text := range private {
			if bytes.Contains(call.Envelope, []byte(text)) || bytes.Contains(call.Sent, []byte(text)) {
				t.Fatal("the broker could read a sealed call")
			}
		}
	}
	userBot4Flush(ctx, t, instances.laptopRecord)
	if named := instances.attested(ctx, t, agent); !slices.Equal(named, []string{first, calls[1].InstanceId}) {
		t.Fatalf("the signed run names the machines %v, want %v", named, []string{first, calls[1].InstanceId})
	}
	parSellerLedger(ctx, t, instances.parSellers, instances.teeCharges(t)...)
}
