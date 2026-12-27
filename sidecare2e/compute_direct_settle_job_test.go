//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// compute_direct_settle as taskworker installs it, where its three lookup
// states (TestComputeDirectLookupStates) and a day of failing lookups
// (TestComputeDirectPendingWhileTheLookupFails) leave off: beside the broker,
// and in a process that was given nothing to ask the provider with.

package sidecare2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
)

// Sends the caller's kept call to the broker's settle route, as its device does.
func settleDirectAtBroker(ctx context.Context, caller *directComputeCaller, call *sidecar.InferDirectCall) (*protocol.InferSettleAnswer, error) {
	answer := &protocol.InferSettleAnswer{}
	err := caller.Broker.Post(ctx, "/v1/infer/settle", directSettleRequest(call), answer, caller.device.Settings.Infer.DirectSettleAnswerMaxByteCount)
	return answer, err
}

// The job and the broker both read the call finished before either charges it.
// Its person pays once, and the device hears the one charge.
func TestComputeDirectJobAndBrokerSettleOnce(t *testing.T) {
	runComputeDirectSettledCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		caller := world.addCallers(ctx, "direct-both", 1)[0]
		world.confirmDirect(ctx, caller)
		world.provider.Script(directFixtureTurn())
		if answer := callDirect(ctx, caller, directFixtureRequest()); answer.err != nil {
			t.Fatal(answer.err)
		}
		call := world.keptDirectCall(caller, 1)
		world.awaitProviderEnd(ctx, call.Nonce)
		world.heldDirect(ctx, caller, directFixtureHold)

		// Neither goes on to the ledger before both have the provider's answer.
		key := sidecar.EvsKeyId(call.OpKey)
		arrived := make(chan struct{}, 2)
		together := make(chan struct{})
		go func() {
			for range 2 {
				select {
				case <-arrived:
				case <-ctx.Done():
					return
				}
			}
			close(together)
		}()
		sidecar.SetTestHooks(&sidecar.TestHooks{Barrier: func(name, at string) {
			if name != computeservice.BarrierComputeDirectSettleBefore || at != key {
				return
			}
			select {
			case arrived <- struct{}{}:
			case <-ctx.Done():
			}
			select {
			case <-together:
			case <-ctx.Done():
			}
		}})
		defer sidecar.SetTestHooks(nil)
		job := world.settleJobAhead(world.settings.Broker.DirectProviderWindow)
		answer := &protocol.InferSettleAnswer{}
		err := runComputeBurst(func() error { return job.Run(ctx) }, func() error {
			var err error
			answer, err = settleDirectAtBroker(ctx, caller, call)
			return err
		})
		sidecar.SetTestHooks(nil)
		if err != nil {
			t.Fatalf("settle one call from both sides: %v", err)
		}
		select {
		case <-together:
		default:
			t.Fatal("the job and the broker never held the call at once")
		}
		if answer.GetState() != protocol.InferSettleState_INFER_SETTLE_STATE_SETTLED || answer.GetChargeNanoUsd() != directFixtureCharge {
			t.Fatalf("the broker told the device %+v, want the one charge of %d", answer, directFixtureCharge)
		}

		// Both meet the settled call again, before its charge is booked and after, and add nothing.
		if err := job.Run(ctx); err != nil {
			t.Fatal(err)
		}
		if answer, err := settleDirectAtBroker(ctx, caller, call); err != nil || answer.GetChargeNanoUsd() != directFixtureCharge {
			t.Fatalf("the repeated settlement answered %+v, %v", answer, err)
		}
		world.checkDirectSettlement(ctx, caller, call, directFixtureCharge, 0, 1)
		if err := job.Run(ctx); err != nil {
			t.Fatal(err)
		}
		if answer, err := settleDirectAtBroker(ctx, caller, call); err != nil || answer.GetState() != protocol.InferSettleState_INFER_SETTLE_STATE_SETTLED || answer.GetChargeNanoUsd() != 0 {
			t.Fatalf("a settlement past the booked charge answered %+v, %v, want settled with nothing more", answer, err)
		}
		world.book(ctx, caller.device.Sidecar().Identity().NetworkId, 0)
		balance, err := world.client(caller.device).Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != directFixtureFunding-directFixtureCharge || balance.HeldNanoUsd != 0 {
			t.Fatalf("after one call the person's balance is %+v, %v", balance, err)
		}
	})
}

// A taskworker given no signer cannot ask the provider about a call whose
// receipt was lost. Each run says so. The person is charged nothing, new calls
// are signed as before, and the hold goes back when the call's day ends.
func TestComputeDirectJobWithoutASigner(t *testing.T) {
	runComputeDirectSettledCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		callers := world.addCallers(ctx, "direct-unasked", 2)
		lost, other := callers[0], world.attachSettledCaller(ctx, callers[1])
		world.confirmDirect(ctx, lost)
		world.confirmDirect(ctx, other.directComputeCaller)
		networkId := other.networkId()
		broker := world.settings.Broker
		run := func(at time.Time) error {
			return world.settleRun(world.taskworkerEnv(at.Sub(world.computeLedgerWorld.clock.Now())), nil, world.serviceLog.Logger("taskworker")).Run(ctx)
		}

		world.provider.Script(directFixtureTurn())
		if answer := callDirect(ctx, lost, directFixtureRequest()); answer.err != nil {
			t.Fatal(answer.err)
		}
		call := world.keptDirectCall(lost, 1)
		world.awaitProviderEnd(ctx, call.Nonce)
		nonceTime := time.Unix(0, call.Nonce)
		// Past its window, then past its hash, which leaves it to be found by nonce alone.
		for _, age := range []time.Duration{broker.DirectProviderWindow + broker.DirectUnknownGrace, broker.DirectHashTtl} {
			if err := run(nonceTime.Add(age)); err == nil || !strings.Contains(err.Error(), "engy") {
				t.Fatalf("a run %v after the call, which nothing here can ask about, answered %v", age, err)
			}
			world.requireDirectOp(ctx, networkId, call.OpKey, computemodel.ComputeOpStateOpen)
			world.heldDirect(ctx, lost, directFixtureHold)
		}

		// The provider failed nothing, so the network's next call is signed, served and charged.
		world.provider.Script(directFixtureTurn())
		if answer := callDirect(ctx, other.directComputeCaller, directFixtureRequest()); answer.err != nil {
			t.Fatalf("a call beside the one nobody could ask about: %v", answer.err)
		}
		if err := other.events.keeper.AwaitKept(ctx, 0); err != nil {
			t.Fatal(err)
		}
		world.checkPendingSettlement(ctx, other.directComputeCaller, world.keptDirectCall(other.directComputeCaller, 1), directFixtureHold)

		world.redis.followsClock.Store(true)
		expiry := nonceTime.Add(broker.DirectPendingMaxAge - broker.DirectSettleRetryAfter)
		world.computeLedgerWorld.clock.AdvanceTo(expiry.Add(-time.Nanosecond))
		if err := run(expiry.Add(-time.Nanosecond)); err == nil {
			t.Fatal("a call still held was not said")
		}
		world.requireDirectOp(ctx, networkId, call.OpKey, computemodel.ComputeOpStateOpen)
		world.computeLedgerWorld.clock.AdvanceTo(expiry)
		if err := run(expiry); err == nil {
			t.Fatal("a provider nothing here can ask was not said")
		}
		world.requireDirectOp(ctx, networkId, call.OpKey, computemodel.ComputeOpStateVoid)
		world.heldDirect(ctx, lost, 0)
		world.book(ctx, networkId, 0)
		balance, err := world.client(lost.device).Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != directFixtureFunding-directFixtureCharge {
			t.Fatalf("the call nobody could ask about was charged: %+v, %v", balance, err)
		}
	})
}
