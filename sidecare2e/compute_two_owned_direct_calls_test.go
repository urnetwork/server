//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

func TestComputeTwoOwnedDirectCallsSettleSeparately(t *testing.T) {
	runComputeDirectSettledCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		callers := world.addSettledCallers(ctx, "two-owned-direct-calls", 2)
		first := callers[0].device.Sidecar().Identity()
		second := callers[1].device.Sidecar().Identity()
		if first.NetworkId != second.NetworkId || first.SidecarId == second.SidecarId {
			t.Fatal("expected two enrolled devices on one funded network")
		}
		view := world.client(callers[0].device)
		phases := func(debit, held int64, count int) {
			t.Helper()
			balance, err := view.Balance(ctx)
			if err != nil || balance == nil || balance.BalanceNanoUsd != directFixtureFunding-debit || balance.HeldNanoUsd != held {
				t.Fatalf("wrong balance for %d completed charges, debit %d, held %d: %v", count, debit, held, err)
			}
			charges, err := view.Charges(ctx, "")
			if err != nil || len(charges.Charges) != count {
				t.Fatalf("the spend view did not show exactly %d charges: %v", count, err)
			}
		}

		samples := [2]struct {
			answer        string
			input, output uint64
		}{
			{"The garden label says tulip.", 70, 20},
			{"The garden label says daisy.", 80, 30},
		}
		callCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		var pending sync.WaitGroup
		defer func() {
			cancel()
			pending.Wait()
		}()
		var stalls [2]*computetest.ScriptedStall
		var results [2]chan directFixtureResult
		type openHold struct{ key, request sidecar.Id }
		var holds [2]openHold
		for i, caller := range callers {
			stall := computetest.NewScriptedStall(1)
			stalls[i] = stall
			defer stall.Release()
			sample := samples[i]
			turn := directFixtureTurn()
			turn.Stall = stall
			turn.Deltas = []string{sample.answer}
			turn.Usage = &computetest.FakeInferenceUsage{InputTokens: sample.input, OutputTokens: sample.output}
			world.provider.Script(turn)
			results[i] = make(chan directFixtureResult, 1)
			pending.Add(1)
			go func(out chan<- directFixtureResult, caller *directComputeCaller) {
				defer pending.Done()
				out <- callDirect(callCtx, caller, directFixtureRequest())
			}(results[i], caller.directComputeCaller)
			select {
			case <-stall.Reached():
			case got := <-results[i]:
				t.Fatalf("device %d finished before the provider held it: %v", i, got.err)
			case <-callCtx.Done():
				t.Fatalf("device %d did not reach the private provider: %v", i, callCtx.Err())
			}

			device := caller.device.Sidecar().Identity().SidecarId
			world.ledger.stateLock.Lock()
			for key, hold := range world.ledger.holds {
				if hold.SidecarId == device && hold.NetworkId == first.NetworkId && hold.HoldNanoUsd == directFixtureHold {
					holds[i] = openHold{key, hold.RequestId}
				}
			}
			world.ledger.stateLock.Unlock()
			if holds[i].key == (sidecar.Id{}) || holds[i].request == (sidecar.Id{}) {
				t.Fatalf("device %d did not have an exact admitted hold", i)
			}
		}
		if holds[0].key == holds[1].key || holds[0].request == holds[1].request {
			t.Fatal("the two live requests shared an operation or request ID")
		}
		checkOpen := func(i int) {
			t.Helper()
			hold := holds[i]
			op, err := computemodel.ComputeOpGet(world.env, callCtx, first.NetworkId, hold.key)
			if err != nil || op == nil || op.State != computemodel.ComputeOpStateOpen || op.Outcome != nil ||
				op.SubjectRef != hold.request || op.SidecarId != callers[i].device.Sidecar().Identity().SidecarId || op.HoldNanoUsd != directFixtureHold {
				t.Fatalf("device %d did not retain its exact unsettled operation: %v", i, err)
			}
		}
		checkOpen(0)
		checkOpen(1)
		phases(0, 2*directFixtureHold, 0)

		var debit int64
		var bookedAmounts [2]int64
		for i, caller := range callers {
			stalls[i].Release()
			answer := finishDirectCall(t, callCtx, results[i])
			sample := samples[i]
			if answer.err != nil || answer.text != sample.answer || answer.usage == nil ||
				answer.usage.InputTokens != sample.input || answer.usage.OutputTokens != sample.output {
				t.Fatalf("device %d did not receive its exact answer and usage: %v", i, answer.err)
			}
			call := world.keptDirectCall(caller.directComputeCaller, 1)
			if call.RequestId != holds[i].request || call.OpKey != holds[i].key || !call.Complete || len(call.Receipt) == 0 {
				t.Fatalf("device %d did not retain the signed receipt for its held operation", i)
			}
			charge := int64(sample.input+sample.output) * 1000
			world.requireSettledCharge(caller, call, uint64(charge), directFixtureModelPart)
			op, err := computemodel.ComputeOpGet(world.env, ctx, first.NetworkId, holds[i].key)
			if err != nil || op.State != computemodel.ComputeOpStateSettled || op.Outcome == nil ||
				op.Outcome.Units.InputTokens != int64(sample.input) || op.Outcome.Units.OutputTokens != int64(sample.output) {
				t.Fatalf("device %d did not settle with its exact signed usage: %+v, %v", i, op, err)
			}
			bookedAmounts[i] = charge
			debit += charge
			world.book(ctx, first.NetworkId, 1)
			phases(debit, int64(1-i)*directFixtureHold, i+1)
			charges, err := view.Charges(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			for j, hold := range holds[:i+1] {
				matches := 0
				for _, row := range charges.Charges {
					if row.Charge.ChargeId != hold.key {
						continue
					}
					matches++
					if row.Charge.SubjectRef != hold.request ||
						row.Charge.SidecarId != callers[j].device.Sidecar().Identity().SidecarId ||
						row.Charge.AmountNanoUsd != bookedAmounts[j] || row.Charge.AbsorbedNanoUsd != 0 {
						t.Fatalf("device %d did not retain its own exact booked debit after settlement %d", j, i)
					}
				}
				if matches != 1 {
					t.Fatalf("device %d's charge appeared %d times after settlement %d", j, matches, i)
				}
			}
			if i == 0 {
				checkOpen(1)
			}
		}
		t.Log("Two owned local-provider calls overlapped and settled as two separate device-attributed charges with zero held.")
	})
}
