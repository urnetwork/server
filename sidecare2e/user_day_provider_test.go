//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DAY-4's separate direct-inference fault. Two enrolled devices observe the real ledger before, during and after
// a private provider outage. The direct fixture supplies the pending settlement handoff.
package sidecare2e

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A zero-balance refusal, one failed provider call and a successful retry leave exactly one settled charge.
func TestE2eUserDay4ProviderBalanceRecovery(t *testing.T) {
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatal("the provider recovery fixture requires a network namespace with only loopback up")
	}
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		callers := world.addCallersWithFunding(ctx, "day4-inference", 2, 0)
		caller, observer := callers[0], callers[1]
		world.confirmDirect(ctx, caller)
		world.confirmDirect(ctx, observer)
		networkId := caller.device.Sidecar().Identity().NetworkId
		ledger := world.client(observer.device)
		hotkey := world.signer.key.Hotkey()
		providerBefore := world.provider.Balance(hotkey)
		checkBalance := func(phase string, total, held int64) {
			t.Helper()
			view, err := ledger.Balance(ctx)
			if err != nil || view == nil || view.BalanceNanoUsd != total || view.HeldNanoUsd != held || view.AvailableNanoUsd != total-held {
				t.Fatalf("%s balance = %+v (%v), want total %d, held %d and available %d", phase, view, err, total, held, total-held)
			}
		}
		checkBalance("before credit", 0, 0)
		empty := callDirect(ctx, caller, directFixtureRequest())
		requireDirectInferError(t, empty.err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonBalance)
		if world.signer.sign.Load() != 0 || len(world.provider.Calls()) != 0 || len(world.provider.Refusals()) != 0 {
			t.Fatal("the empty account reached the provider")
		}
		checkBalance("after the empty-account refusal", 0, 0)
		lot := world.paidLot(ctx, networkId, directFixtureHold)
		checkBalance("after credit", directFixtureHold, 0)

		faultCtx, cancelFault := context.WithTimeout(ctx, 30*time.Second)
		accepted, release := make(chan struct{}), make(chan struct{})
		releaseProvider := sync.OnceFunc(func() { close(release) })
		world.provider.Script(&computetest.FakeInferenceTurn{
			ErrorStatus: http.StatusServiceUnavailable,
			OnAccept: func(_ string, _ []byte) {
				close(accepted)
				select {
				case <-release:
				case <-faultCtx.Done():
				}
			},
		})
		result := make(chan directFixtureResult, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			result <- callDirect(faultCtx, caller, directFixtureRequest())
		}()
		defer func() {
			releaseProvider()
			cancelFault()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("the cancelled provider attempt did not return")
			}
		}()
		select {
		case <-accepted:
		case early := <-result:
			t.Fatalf("the provider attempt ended before its acceptance barrier: %v", early.err)
		case <-faultCtx.Done():
			t.Fatalf("wait for the provider to accept the signed request: %v", faultCtx.Err())
		}
		if calls := world.provider.Calls(); len(calls) != 1 || calls[0].State != computetest.FakeInferenceCallInProgress {
			t.Fatal("the fixture did not hold exactly one authorized provider request")
		}
		checkBalance("while the provider request is held", directFixtureHold, directFixtureHold)
		held := callDirect(faultCtx, observer, directFixtureRequest())
		requireDirectInferError(t, held.err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonHeld)
		if len(world.provider.Calls()) != 1 || len(world.provider.Refusals()) != 0 {
			t.Fatal("the all-held account sent another request to the provider")
		}
		releaseProvider()
		failure := finishDirectCall(t, faultCtx, result)
		refusal := requireDirectInferError(t, failure.err, sidecar.InferErrorCapacity, "")
		if failure.text != "" || failure.usage != nil || !strings.Contains(refusal.Message, strconv.Itoa(http.StatusServiceUnavailable)) {
			t.Fatal("the provider's 503 did not terminate the call with a typed capacity refusal and no answer")
		}
		failed := world.keptDirectCall(caller, 1)
		usage, err := world.directUsage(ctx, failed)
		if err != nil || usage == nil || usage.State != computeservice.ComputeUsageUnknown || failed.Complete || len(failed.Receipt) != 0 {
			t.Fatalf("the failed provider call returned settlement evidence: %+v, %v", usage, err)
		}
		calls := world.provider.Calls()
		if len(calls) != 1 || calls[0].State != computetest.FakeInferenceCallFailed || calls[0].Nonce != failed.Nonce ||
			!bytes.Equal(calls[0].BodySha256, failed.BodySha256) || calls[0].DeltaCount != 0 || calls[0].ChargeMicro != 0 || len(calls[0].Receipts) != 0 ||
			world.provider.Balance(hotkey) != providerBefore {
			t.Fatal("the provider recorded a different failure or debited the failed call")
		}
		open, err := computemodel.ComputeOpGet(world.env, ctx, networkId, failed.OpKey)
		if err != nil || open == nil || open.State != computemodel.ComputeOpStateOpen || open.Outcome != nil ||
			open.SubjectRef != failed.RequestId || open.HoldNanoUsd != directFixtureHold || open.SidecarId != caller.device.Sidecar().Identity().SidecarId {
			t.Fatalf("the failed request did not retain its exact hold: %+v, %v", open, err)
		}
		checkBalance("after provider failure", directFixtureHold, directFixtureHold)
		retireUserDirectCall(t, ctx, world, failed)
		void, err := computemodel.ComputeOpGet(world.env, ctx, networkId, failed.OpKey)
		if err != nil || void == nil || void.State != computemodel.ComputeOpStateVoid || void.Outcome != nil || void.SubjectRef != failed.RequestId {
			t.Fatalf("the pending-settlement fixture did not void the failed hold: %+v, %v", void, err)
		}
		if digest, err := world.flightHash(ctx, failed.Nonce); err != nil || len(digest) != 0 {
			t.Fatalf("the released call kept its temporary authorization digest: %v", err)
		}
		checkBalance("after releasing the failed hold", directFixtureHold, 0)
		world.book(ctx, networkId, 0)

		world.provider.Script(directFixtureTurn())
		retry := callDirect(ctx, caller, directFixtureRequest())
		if retry.err != nil || retry.text != directFixtureAnswer || retry.usage == nil || retry.usage.InputTokens != 70 || retry.usage.OutputTokens != 20 {
			t.Fatalf("the restored provider did not answer the authorized retry: %+v", retry)
		}
		succeeded := world.keptDirectCall(caller, 2)
		if succeeded.OpKey == failed.OpKey || succeeded.RequestId == failed.RequestId || !succeeded.Complete || len(succeeded.Receipt) == 0 {
			t.Fatal("the restored call did not produce a distinct authorized operation and signed receipt")
		}
		checkUserDirectCharge(t, ctx, world, caller, succeeded)
		calls = world.provider.Calls()
		if len(calls) != 2 || calls[1].State != computetest.FakeInferenceCallFinished || calls[1].Nonce != succeeded.Nonce ||
			!bytes.Equal(calls[1].BodySha256, succeeded.BodySha256) || len(calls[1].Receipts) != 1 ||
			calls[1].ChargeMicro != directFixtureCharge/1000 || world.provider.Balance(hotkey) != providerBefore-directFixtureCharge/1000 ||
			len(world.provider.Refusals()) != 0 {
			t.Fatal("the provider did not record exactly one debit for the recovered call")
		}
		const remaining = directFixtureHold - directFixtureCharge
		checkBalance("after booking the recovered call", remaining, 0)
		projection, err := computemodel.ComputeProjectionRead(world.env, ctx, networkId)
		if err != nil || projection == nil || !projection.Present || projection.Marked || projection.SettledNanoUsd != remaining ||
			projection.HoldsNanoUsd != 0 || projection.UnsettledNanoUsd != 0 {
			t.Fatalf("the final admission projection did not reconcile: %+v, %v", projection, err)
		}
		charges, err := ledger.Charges(ctx, "")
		if err != nil || charges == nil || len(charges.Charges) != 1 || charges.NextCursor != "" ||
			charges.Charges[0].Charge.ChargeId != succeeded.OpKey || charges.Charges[0].Charge.AmountNanoUsd != directFixtureCharge {
			t.Fatalf("the observer did not read exactly the recovered call's booked charge: %+v, %v", charges, err)
		}
		statement, err := ledger.Statement(ctx, lot.CreateTime.UTC().Format("2006-01"))
		if err != nil || statement == nil || len(statement.Lots) != 1 || statement.Lots[0].LotId != lot.LotId ||
			statement.Lots[0].AmountNanoUsd != directFixtureHold || statement.Lots[0].RemainingNanoUsd != remaining {
			t.Fatalf("the observer's statement did not reconcile the lot and its debit: %+v, %v", statement, err)
		}
		t.Logf("The zero balance and live hold refused new work. The provider's 503 left no debit, and the recovered signed call booked %d nano-USD with zero held.", directFixtureCharge)
	})
}
