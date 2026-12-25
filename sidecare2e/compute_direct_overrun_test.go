//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the money side of a direct provider does when calls cost more than was reserved or come all at once: the
// question to the administrators and the pause, the budgets as caps, and the ledger after a broker's restart.

package sidecare2e

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const directFixtureProvider = "engy"

// Reads the network's question about the fixture provider as one of its devices sees it.
func (self *directComputeWorld) directQuestion(ctx context.Context, caller *directSettledCaller) (*sidecar.ComputeOverrunsView, *sidecar.ComputeProviderStatus) {
	self.t.Helper()
	view, err := self.client(caller.device).Overruns(ctx, "")
	if err != nil {
		self.t.Fatalf("read the network's provider questions: %v", err)
	}
	for _, status := range view.Providers {
		if status.Provider == directFixtureProvider {
			return view, status
		}
	}
	self.t.Fatalf("the view named no %s: %+v", directFixtureProvider, view)
	return nil, nil
}

// Checks one question's figures.
func requireDirectQuestion(t testing.TB, status *sidecar.ComputeProviderStatus, state string, open bool, count int64, overrun int64) {
	t.Helper()
	if status.State != state || status.Open != open || status.Count != count || status.OverrunNanoUsd != overrun {
		t.Fatalf("the provider's question reads %+v, want %s, open %t, %d overruns of %d", status, state, open, count, overrun)
	}
}

// The network pays a receipt past its reservation in full. The first one asks its administrators whether to keep the
// provider, the second pauses that provider for that network alone, and an answer lifts the pause (§44.7).
func TestComputeDirectOverrunAsksAndPauses(t *testing.T) {
	runComputeDirectSettledCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		callers := world.addSettledCallers(ctx, "direct-overrun", 2)
		laptop, desktop := callers[0], callers[1]
		bystander := world.addSettledCallers(ctx, "direct-bystander", 1)[0]
		events := make(chan string, 16)
		defer desktop.device.Sidecar().AddEventCallback(func(event sidecar.SidecarEvent) {
			if event.Kind == sidecar.SidecarEventComputeOverrun {
				events <- event.Outcome
			}
		})()
		_, status := world.directQuestion(ctx, desktop)
		requireDirectQuestion(t, status, "in_use", false, 0, 0)

		// Another model than the declared one, at twice its price and past the output it was held for.
		const substitutedCharge = 2_000 * 2_000
		turn := directFixtureTurn()
		turn.ServedModel = directFixtureOther
		turn.Usage = &computetest.FakeInferenceUsage{InputTokens: 1_000, OutputTokens: 1_000}
		world.provider.Script(turn)
		answer := callDirect(ctx, laptop.directComputeCaller, directFixtureRequest())
		requireDirectInferError(t, answer.err, sidecar.InferErrorModelRefused, sidecar.InferRefusedRuleReceipt)
		first := world.keptDirectCall(laptop.directComputeCaller, 1)
		charge := laptop.events.charge(first.OpKey)
		if charge == nil || charge.Usage.ChargeNanoUsd != substitutedCharge || charge.ServedModelId != directFixtureOther {
			t.Fatalf("the device was shown %+v, want the whole charge of the model that served", charge)
		}
		view, status := world.directQuestion(ctx, desktop)
		requireDirectQuestion(t, status, "in_use", true, 1, substitutedCharge-directFixtureReserve)
		if !view.CanAnswer || len(view.Overruns) != 1 || view.Overruns[0].ChargeId != first.OpKey ||
			view.Overruns[0].AmountNanoUsd != substitutedCharge || view.Overruns[0].OverrunNanoUsd != substitutedCharge-directFixtureReserve ||
			view.Overruns[0].CatalogId != directFixtureProvider+"-"+directFixtureOther || view.Overruns[0].DeclaredId != directFixtureProvider+"-"+directFixtureModelPart {
			t.Fatalf("the administrator was asked about %+v", view)
		}
		select {
		case provider := <-events:
			if provider != directFixtureProvider {
				t.Fatalf("the administrator's device raised a question about %q", provider)
			}
		case <-ctx.Done():
			t.Fatalf("the administrator's device raised no question: %v", ctx.Err())
		}

		// One unanswered overrun refuses nothing, and settling it again asks nothing new.
		if _, err := laptop.route.Settle(ctx, directSettleRequest(first)); err != nil {
			t.Fatalf("settle the same receipt again: %v", err)
		}
		world.provider.Script(directFixtureTurn())
		if answer := callDirect(ctx, desktop.directComputeCaller, directFixtureRequest()); answer.err != nil {
			t.Fatalf("one overrun stopped the network's next call: %v", answer.err)
		}
		_, status = world.directQuestion(ctx, desktop)
		requireDirectQuestion(t, status, "in_use", true, 1, substitutedCharge-directFixtureReserve)

		// The declared model this time, past the usage it was held for.
		const longCharge = 3_500 * 1_000
		overrun := func(caller *directSettledCaller, kept int) *sidecar.InferDirectCall {
			t.Helper()
			turn := directFixtureTurn()
			turn.Usage = &computetest.FakeInferenceUsage{InputTokens: 1_000, OutputTokens: 2_500}
			world.provider.Script(turn)
			answer := callDirect(ctx, caller.directComputeCaller, directFixtureRequest())
			if answer.err != nil || answer.usage == nil || answer.usage.ChargeNanoUsd != longCharge {
				t.Fatalf("the caller was shown %+v, want a charge of %d", answer, int64(longCharge))
			}
			return world.keptDirectCall(caller.directComputeCaller, kept)
		}
		overrun(desktop, 2)
		const overrunTotal = substitutedCharge + longCharge - 2*directFixtureReserve
		_, status = world.directQuestion(ctx, laptop)
		requireDirectQuestion(t, status, "paused", true, 2, overrunTotal)
		signed, accepted := world.signer.sign.Load(), len(world.provider.Calls())
		for _, caller := range callers {
			answer := callDirect(ctx, caller.directComputeCaller, directFixtureRequest())
			requireDirectInferError(t, answer.err, sidecar.InferErrorModelRefused, string(sidecar.ComputeModelRuleProviderPaused))
			world.heldDirect(ctx, caller.directComputeCaller, 0)
		}
		if world.signer.sign.Load() != signed || len(world.provider.Calls()) != accepted {
			t.Fatal("a paused provider was signed for or called")
		}

		// The pause is that network's alone.
		world.provider.Script(directFixtureTurn())
		if answer := callDirect(ctx, bystander.directComputeCaller, directFixtureRequest()); answer.err != nil {
			t.Fatalf("another network lost the provider too: %v", answer.err)
		}
		_, status = world.directQuestion(ctx, bystander)
		requireDirectQuestion(t, status, "in_use", false, 0, 0)

		// Only a confirmed answer to the question as it stands lifts it.
		_, status = world.directQuestion(ctx, laptop)
		keep := sidecar.ComputeProviderDecision{Provider: directFixtureProvider, Answer: "keep", Revision: status.Revision}
		if err := world.client(laptop.device).AnswerOverrun(ctx, keep, sidecar.SidecarActUnconfirmed); !errors.Is(err, sidecar.ErrComputeProviderChoice) {
			t.Fatalf("an unconfirmed answer returned %v", err)
		}
		stale := keep
		stale.Revision -= 2
		if err := world.client(laptop.device).AnswerOverrun(ctx, stale, sidecar.SidecarActConfirmed); !errors.Is(err, sidecar.ErrComputeProviderChoice) {
			t.Fatalf("an answer to an older question returned %v", err)
		}
		if err := world.client(laptop.device).AnswerOverrun(ctx, keep, sidecar.SidecarActConfirmed); err != nil {
			t.Fatalf("keep the provider: %v", err)
		}
		_, status = world.directQuestion(ctx, desktop)
		if status.State != "kept" || status.Open || status.AnsweredBy == nil || *status.AnsweredBy != laptop.device.Sidecar().Identity().SidecarId {
			t.Fatalf("the other administrator device sees %+v after the answer", status)
		}
		// A kept provider keeps serving past further overruns.
		overrun(laptop, 2)
		overrun(desktop, 3)
		_, status = world.directQuestion(ctx, laptop)
		if status.State != "kept" || status.Open || status.Count != 4 {
			t.Fatalf("two overruns after the answer left %+v", status)
		}

		// Five calls, each charged whole and once whatever the network answered, and the other network's one.
		if booked := world.bookNetworks(ctx, laptop.networkId(), bystander.networkId()); booked != 5+1 {
			t.Fatalf("%d charges were booked, want five and the other network's one", booked)
		}
		charges := world.chargesByOperation(ctx, laptop.device)
		total, past := int64(0), int64(0)
		for _, charge := range charges {
			total += charge.AmountNanoUsd
			past += charge.OverrunNanoUsd
			if charge.AbsorbedNanoUsd != 0 {
				t.Fatalf("URnetwork absorbed part of %+v", charge)
			}
		}
		const wantTotal = substitutedCharge + 3*longCharge + directFixtureCharge
		if len(charges) != 5 || total != wantTotal || past != substitutedCharge+3*longCharge-4*directFixtureReserve {
			t.Fatalf("%d charges came to %d with %d past their reservations", len(charges), total, past)
		}
		balance, err := world.client(laptop.device).Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != directFixtureFunding-wantTotal || balance.HeldNanoUsd != 0 {
			t.Fatalf("the network's balance is %+v, %v, want %d", balance, err, int64(directFixtureFunding-wantTotal))
		}
	})
}

// The agent, device and member budgets an owner writes in the network's policy each bind a burst of parallel calls on
// their own, at the shipped ledger. No reservation takes room another holds, a costlier receipt is charged past its cap
// in full, and the cap it passed refuses the next call (R2-10). A budget for the whole network written afterwards binds
// what the day spent before it.
func TestComputeBudgetsAsCapsUnderParallelCalls(t *testing.T) {
	runComputeDirectSettledCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		const agentReserves, deviceReserves, memberReserves = 2, 4, 7
		const agentsPerDevice, callsPerAgent = 3, 3
		caps := &directBudgetCaps{
			agentNanoUsd: agentReserves * directFixtureReserve, deviceNanoUsd: deviceReserves * directFixtureReserve,
			memberNanoUsd: memberReserves * directFixtureReserve,
		}
		callers := world.addSettledCallers(ctx, "direct-caps", 2)
		world.saveBudgets(ctx, callers[0], caps)
		memberId, networkId := callers[0].device.MemberId, callers[0].networkId()
		if callers[1].device.MemberId != memberId {
			t.Fatal("the member's cap needs two of the member's own devices")
		}
		agents := [2][]*directSettledAgent{}
		for index, caller := range callers {
			for range agentsPerDevice {
				agent, err := caller.newAgent(ctx)
				if err != nil {
					t.Fatal(err)
				}
				agents[index] = append(agents[index], agent)
			}
		}

		// Every agent asks for more than its cap at once, every device's agents for more than the device's, and both
		// devices for more than the member's.
		stalls := world.scriptStalled(memberReserves, &computetest.FakeInferenceUsage{InputTokens: 70, OutputTokens: 20})
		defer func() {
			for _, stall := range stalls {
				stall.Release()
			}
		}()
		const callCount = 2 * agentsPerDevice * callsPerAgent
		results := make(chan directFixtureResult, callCount)
		for _, deviceAgents := range agents {
			for _, agent := range deviceAgents {
				for range callsPerAgent {
					go func() { results <- agent.call(ctx) }()
				}
			}
		}
		world.awaitStalled(ctx, stalls)
		for range callCount - memberReserves {
			answer := finishDirectCall(t, ctx, results)
			requireDirectInferError(t, answer.err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonHeld)
		}
		if accepted := len(world.provider.Calls()); accepted != memberReserves {
			t.Fatalf("%d calls reached the provider under room for %d", accepted, memberReserves)
		}
		requireCounts := func(phase string, subjectId sidecar.Id, budget string, wantCharged int64, wantReserved int64) {
			t.Helper()
			if charged, reserved := world.budgetCount(ctx, networkId, subjectId, budget); charged != wantCharged || reserved != wantReserved {
				t.Fatalf("%s: the %s line counts %d charged and %d reserved, want %d and %d", phase, budget, charged, reserved, wantCharged, wantReserved)
			}
		}
		deviceCalls := [2]int64{}
		agentCalls := map[sidecar.Id]int64{}
		for index, caller := range callers {
			for _, agent := range agents[index] {
				_, reserved := world.budgetCount(ctx, networkId, agent.agentId, computemodel.ComputeBudgetAgent)
				count := reserved / directFixtureReserve
				if reserved%directFixtureReserve != 0 || agentReserves < count {
					t.Fatalf("an agent holds %d of its %d cap", reserved, caps.agentNanoUsd)
				}
				agentCalls[agent.agentId] = count
				deviceCalls[index] += count
			}
			if deviceReserves < deviceCalls[index] {
				t.Fatalf("device %d holds %d calls, past its cap of %d", index, deviceCalls[index], deviceReserves)
			}
			requireCounts("held", caller.device.Sidecar().Identity().SidecarId, computemodel.ComputeBudgetSubject, 0, deviceCalls[index]*directFixtureReserve)
		}
		requireCounts("held", memberId, computemodel.ComputeBudgetMember, 0, memberReserves*directFixtureReserve)
		world.heldDirect(ctx, callers[0].directComputeCaller, memberReserves*directFixtureHold)

		for _, stall := range stalls {
			stall.Release()
		}
		for range memberReserves {
			answer := finishDirectCall(t, ctx, results)
			if answer.err != nil || answer.usage == nil || answer.usage.ChargeNanoUsd != directFixtureCharge {
				t.Fatalf("an admitted call ended as %+v", answer)
			}
		}
		charged := int64(memberReserves * directFixtureCharge)
		requireCounts("settled", memberId, computemodel.ComputeBudgetMember, charged, 0)
		for index, caller := range callers {
			requireCounts("settled", caller.device.Sidecar().Identity().SidecarId, computemodel.ComputeBudgetSubject, deviceCalls[index]*directFixtureCharge, 0)
			for _, agent := range agents[index] {
				requireCounts("settled", agent.agentId, computemodel.ComputeBudgetAgent, agentCalls[agent.agentId]*directFixtureCharge, 0)
			}
		}

		// One receipt larger than an agent's whole cap.
		const costlyCharge = 6_500 * 1_000
		costly := func(agent *directSettledAgent) {
			t.Helper()
			turn := directFixtureTurn()
			turn.Usage = &computetest.FakeInferenceUsage{InputTokens: 1_000, OutputTokens: 5_500}
			world.provider.Script(turn)
			if answer := agent.call(ctx); answer.err != nil || answer.usage == nil || answer.usage.ChargeNanoUsd != costlyCharge {
				t.Fatalf("the caller was shown %+v, want its whole charge of %d", answer, int64(costlyCharge))
			}
			charged += costlyCharge
			requireCounts("overrun", memberId, computemodel.ComputeBudgetMember, charged, 0)
		}
		refused := func(agent *directSettledAgent) {
			t.Helper()
			accepted := len(world.provider.Calls())
			answer := agent.call(ctx)
			requireDirectInferError(t, answer.err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonBudget)
			if len(world.provider.Calls()) != accepted {
				t.Fatal("a call past its cap reached the provider")
			}
		}
		admitted := func(agent *directSettledAgent) {
			t.Helper()
			world.provider.Script(directFixtureTurn())
			if answer := agent.call(ctx); answer.err != nil {
				t.Fatalf("a call with room in each of its caps was refused: %v", answer.err)
			}
			charged += directFixtureCharge
		}

		// The agent's own cap, its device's other agents unaffected.
		costly(agents[0][0])
		refused(agents[0][0])
		admitted(agents[0][1])
		// The person keeps the provider, so the overruns below meet the caps and no pause.
		_, status := world.directQuestion(ctx, callers[0])
		requireDirectQuestion(t, status, "in_use", true, 1, costlyCharge-directFixtureReserve)
		if err := world.client(callers[0].device).AnswerOverrun(ctx, sidecar.ComputeProviderDecision{
			Provider: directFixtureProvider, Answer: "keep", Revision: status.Revision,
		}, sidecar.SidecarActConfirmed); err != nil {
			t.Fatal(err)
		}
		// The device's cap, which stops the agent that never spent too, the member's other device unaffected.
		costly(agents[0][1])
		refused(agents[0][2])
		admitted(agents[1][0])
		// The member's cap, which stops the other device with its own cap far from spent.
		costly(agents[1][1])
		refused(agents[1][2])
		deviceCharged, _ := world.budgetCount(ctx, networkId, callers[1].device.Sidecar().Identity().SidecarId, computemodel.ComputeBudgetSubject)
		if caps.deviceNanoUsd-deviceCharged < directFixtureReserve || charged <= caps.memberNanoUsd-directFixtureHold {
			t.Fatalf("the member's cap was not the one that refused: device %d of %d, member %d of %d", deviceCharged, caps.deviceNanoUsd, charged, caps.memberNanoUsd)
		}

		// The owner lifts those three and gives the whole network what it has spent already, so the device and the
		// agent that spent nothing are refused too, until the owner makes room for one more call.
		world.saveBudgets(ctx, callers[0], &directBudgetCaps{
			agentNanoUsd: directFixtureFunding, deviceNanoUsd: directFixtureFunding, networkNanoUsd: charged,
		})
		requireCounts("the network's", networkId, computemodel.ComputeBudgetNetwork, charged, 0)
		refused(agents[0][2])
		refused(agents[1][2])
		world.saveBudgets(ctx, callers[0], &directBudgetCaps{
			agentNanoUsd: directFixtureFunding, deviceNanoUsd: directFixtureFunding, networkNanoUsd: charged + directFixtureReserve,
		})
		admitted(agents[1][2])
		requireCounts("the network's", networkId, computemodel.ComputeBudgetNetwork, charged, 0)

		const settledCount = memberReserves + 6
		world.book(ctx, networkId, settledCount)
		charges := world.chargesByOperation(ctx, callers[0].device)
		total := int64(0)
		for _, charge := range charges {
			total += charge.AmountNanoUsd
			want := max(charge.AmountNanoUsd-directFixtureReserve, 0)
			if charge.OverrunNanoUsd != want || charge.AbsorbedNanoUsd != 0 || charge.AgentId == nil {
				t.Fatalf("a charge does not show what ran past its reservation: %+v", charge)
			}
		}
		if len(charges) != settledCount || total != charged {
			t.Fatalf("%d charges came to %d, want %d of %d", len(charges), total, settledCount, charged)
		}
		balance, err := world.client(callers[1].device).Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != directFixtureFunding-charged || balance.HeldNanoUsd != 0 {
			t.Fatalf("the balance is %+v, %v, want %d with nothing held", balance, err, directFixtureFunding-charged)
		}
	})
}

// Three networks' devices have calls at the provider when the broker stops. Their answers still arrive. The devices'
// keepers and the minute job then settle the same calls at once, beside new ones, on the broker that replaced it, and
// every network's ledger is the one an uninterrupted run leaves.
func TestComputeDirectConcurrencyWithARestart(t *testing.T) {
	runComputeDirectSettledCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		const networkCount, devicesPerNetwork = 3, 2
		networks := make([][]*directSettledCaller, 0, networkCount)
		callers := []*directSettledCaller{}
		for _, name := range []string{"restart-one", "restart-two", "restart-three"} {
			network := world.addSettledCallers(ctx, name, devicesPerNetwork)
			networks = append(networks, network)
			callers = append(callers, network...)
		}
		all := func(phase string, run func(caller *directSettledCaller) error) {
			t.Helper()
			steps := make([]func() error, 0, len(callers))
			for _, caller := range callers {
				steps = append(steps, func() error { return run(caller) })
			}
			if err := runComputeBurst(steps...); err != nil {
				world.FailProgress(t, phase, err, nil)
			}
		}
		served := func(caller *directSettledCaller) error {
			if answer := callDirect(ctx, caller.directComputeCaller, directFixtureRequest()); answer.err != nil || answer.text != directFixtureAnswer {
				return errors.Join(errors.New("a call did not reach its answer"), answer.err)
			}
			return nil
		}
		stalls := world.scriptStalled(len(callers), &computetest.FakeInferenceUsage{InputTokens: 70, OutputTokens: 20})
		defer func() {
			for _, stall := range stalls {
				stall.Release()
			}
		}()
		inFlight := make(chan error, len(callers))
		for _, caller := range callers {
			go func() { inFlight <- served(caller) }()
		}
		world.awaitStalled(ctx, stalls)

		if err := world.Stop(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}
		accepted := len(world.provider.Calls())
		all("ask while the broker is down", func(caller *directSettledCaller) error {
			if answer := callDirect(ctx, caller.directComputeCaller, directFixtureRequest()); answer.err == nil {
				return errors.New("a call was served with no broker to hold it")
			}
			return nil
		})
		if len(world.provider.Calls()) != accepted {
			t.Fatal("a call reached the provider with no broker to authorize it")
		}
		for _, stall := range stalls {
			stall.Release()
		}
		for range callers {
			select {
			case err := <-inFlight:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		lost := map[*directSettledCaller]*sidecar.InferDirectCall{}
		for _, caller := range callers {
			call := world.keptDirectCall(caller.directComputeCaller, 1)
			if caller.events.charge(call.OpKey) != nil || len(caller.events.keeper.Kept()) != 1 {
				t.Fatal("a call settled with the broker down")
			}
			lost[caller] = call
			world.heldDirect(ctx, caller.directComputeCaller, devicesPerNetwork*directFixtureHold)
		}

		if err := world.Start(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}
		world.awaitBroker(ctx)
		for _, caller := range callers {
			world.awaitCaller(ctx, caller.device)
			if err := caller.retry.AwaitTimers(ctx, 1); err != nil {
				t.Fatal(err)
			}
			world.provider.Script(directFixtureTurn())
		}
		job := world.settleJobAhead(world.settings.Broker.DirectProviderWindow + time.Minute)
		steps := []func() error{}
		for range networkCount {
			steps = append(steps, func() error { return job.Run(ctx) })
		}
		for _, caller := range callers {
			steps = append(steps, func() error { return served(caller) }, func() error {
				caller.retry.Advance(caller.device.Settings.Infer.DirectSettleRetryInterval)
				return nil
			})
		}
		if err := runComputeBurst(steps...); err != nil {
			world.FailProgress(t, "settle and call at once on the replacing broker", err, nil)
		}
		for _, caller := range callers {
			// Whichever of the two settled it first, the device hears so and forgets the call.
			if err := caller.events.keeper.AwaitKept(ctx, 0); err != nil {
				t.Fatalf("a device still keeps %d calls: %v", len(caller.events.keeper.Kept()), err)
			}
			calls, _ := caller.keeps.snapshot()
			for _, call := range calls {
				if hash, err := world.flightHash(ctx, call.Nonce); err != nil || len(hash) != 0 {
					t.Fatalf("the broker still holds a settled call's body hash: %v", err)
				}
			}
			if len(calls) != 2 || calls[0].OpKey != lost[caller].OpKey {
				t.Fatalf("a device kept %d calls, want the interrupted one and the next", len(calls))
			}
		}
		// Every repeat below meets a settled row.
		if err := job.Run(ctx); err != nil {
			t.Fatal(err)
		}
		all("settle the interrupted calls again", func(caller *directSettledCaller) error {
			_, err := caller.route.Settle(ctx, directSettleRequest(lost[caller]))
			return err
		})

		// The booking job's pass over every shard takes each network's calls, and a second finds none.
		const callCount = 2 * devicesPerNetwork
		networkIds := make([]sidecar.Id, 0, networkCount)
		for _, network := range networks {
			networkIds = append(networkIds, network[0].networkId())
		}
		if booked := world.bookNetworks(ctx, networkIds...); booked != networkCount*callCount {
			t.Fatalf("%d charges were booked, want %d", booked, networkCount*callCount)
		}
		if booked := world.bookNetworks(ctx, networkIds...); booked != 0 {
			t.Fatalf("a second pass booked %d charges again", booked)
		}
		for _, network := range networks {
			charges := world.chargesByOperation(ctx, network[0].device)
			if len(charges) != callCount {
				t.Fatalf("a network was charged for %d calls, want %d", len(charges), callCount)
			}
			for _, caller := range network {
				calls, _ := caller.keeps.snapshot()
				for _, call := range calls {
					charge := charges[call.OpKey]
					if charge == nil || charge.AmountNanoUsd != directFixtureCharge || charge.SubjectRef != call.RequestId ||
						charge.SidecarId != caller.device.Sidecar().Identity().SidecarId || charge.OverrunNanoUsd != 0 {
						t.Fatalf("a device's call was charged as %+v", charge)
					}
				}
			}
			balance, err := world.client(network[1].device).Balance(ctx)
			if err != nil || balance.BalanceNanoUsd != directFixtureFunding-callCount*directFixtureCharge || balance.HeldNanoUsd != 0 {
				t.Fatalf("a network's balance is %+v, %v", balance, err)
			}
			rows, err := computemodel.ComputeDirectMismatchesOf(world.env, ctx, network[0].networkId())
			if err != nil || len(rows) != 0 {
				t.Fatalf("the restart left %d mismatches: %v", len(rows), err)
			}
		}
		if calls := len(world.provider.Calls()); calls != 2*len(callers) {
			t.Fatalf("the provider served %d calls, want %d", calls, 2*len(callers))
		}
	})
}
