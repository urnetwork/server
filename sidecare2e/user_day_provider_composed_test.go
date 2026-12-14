//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The DAY-4 Team's provider failure shares the existing World, enrolled Owner devices and fault schedule.
package sidecare2e

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Retains the authenticated attempt and ledger witnesses across the existing service outages.
type userDay4ProviderFault struct {
	world               *directComputeWorld
	owner, observer     *directComputeCaller
	ledger              *sidecar.ComputeClient
	networkId, memberId sidecar.Id
	controlNetworkId    sidecar.Id
	controlBalance      *computeledger.ComputeBalanceState
	lot                 *computemodel.ComputeLot
	providerBudget      int64
	faultAt             time.Time
	failed, recovered   *sidecar.InferDirectCall
}

// Prepares the real Owner vault and broker clients before either storage service stops.
func prepareUserDay4Provider(ctx context.Context, world *directComputeWorld, team *WorldTeam, controlNetworkId sidecar.Id) *userDay4ProviderFault {
	t := world.t
	t.Helper()
	networkId := sidecar.Id(team.NetworkId)
	devices := team.Owner.Devices()
	if len(devices) != 2 || controlNetworkId == (sidecar.Id{}) || controlNetworkId == networkId {
		t.Fatal("the provider fixture needs the Team's two existing Owner devices and another person's personal account")
	}
	for _, device := range devices {
		if device.Sidecar().Identity().NetworkId != networkId || device.MemberId != team.Owner.MemberId {
			t.Fatal("the provider caller is outside the existing Team Owner membership")
		}
		if _, err := device.EvsClient(); err != nil {
			t.Fatal(err)
		}
	}
	vaultId, err := createWorldMemberVault(ctx, team.WorldNetwork)
	if err != nil {
		t.Fatalf("create the existing Team Owner's private disclosure vault: %v", err)
	}
	awaitWorldRepoKeys(t, ctx, world.World, team.WorldNetwork, vaultId)
	world.ledger.allowNetwork(networkId)
	self := &userDay4ProviderFault{
		world: world, networkId: networkId, memberId: team.Owner.MemberId, controlNetworkId: controlNetworkId,
		owner: world.attachDirectCaller(ctx, devices[0]), observer: world.attachDirectCaller(ctx, devices[1]),
		ledger: world.client(devices[1]), providerBudget: world.provider.Balance(world.signer.key.Hotkey()),
	}
	for _, device := range devices {
		world.awaitApiProjection(ctx, device)
	}
	world.confirmDirect(ctx, self.owner)
	world.confirmDirect(ctx, self.observer)
	self.checkBalance(ctx, "before credit", 0, 0)
	empty := callDirect(ctx, self.owner, directFixtureRequest())
	requireDirectInferError(t, empty.err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonBalance)
	if world.signer.sign.Load() != 0 || len(world.provider.Calls()) != 0 || len(world.provider.Refusals()) != 0 {
		t.Fatal("the empty Team balance reached the private provider")
	}
	self.checkBalance(ctx, "after its empty-balance refusal", 0, 0)
	self.lot = world.paidLot(ctx, networkId, directFixtureHold)
	self.checkBalance(ctx, "after one worst-case credit", directFixtureHold, 0)
	world.paidLot(ctx, controlNetworkId, directFixtureReserve)
	control, err := computeledger.ComputeBalanceOf(world.env, ctx, world.computeLedgerWorld.settings, controlNetworkId)
	if err != nil || control == nil || control.BalanceNanoUsd != directFixtureReserve || control.HeldNanoUsd != 0 {
		t.Fatalf("read the other Owner's initial credit on the shared ledger: %+v, %v", control, err)
	}
	self.controlBalance = control
	return self
}

// Reads the native balance view from the independently enrolled Owner device.
func (self *userDay4ProviderFault) checkBalance(ctx context.Context, phase string, total, held int64) {
	t := self.world.t
	t.Helper()
	view, err := self.ledger.Balance(ctx)
	if err != nil || view == nil || view.BalanceNanoUsd != total || view.HeldNanoUsd != held || view.AvailableNanoUsd != total-held {
		t.Fatalf("the Team's compute balance %s = %+v (%v), want total %d, held %d and available %d", phase, view, err, total, held, total-held)
	}
}

// Refreshes the broker-clock observation through its real authenticated catalog route after a schedule step.
func (self *userDay4ProviderFault) refreshBrokerTime(ctx context.Context, caller *directComputeCaller) {
	t := self.world.t
	t.Helper()
	answer := &protocol.InferCatalogAnswer{}
	if err := caller.Broker.Get(ctx, "/v1/catalog", answer, caller.device.Settings.Infer.RemoteCatalogMaxByteCount); err != nil || answer.GetVersion() != 1 {
		t.Fatalf("read the private broker's live catalog at this phase: %v", err)
	}
}

// Holds one authorized provider request at the shared outage boundary.
func (self *userDay4ProviderFault) begin(ctx context.Context) (fail, stop func()) {
	world, t := self.world, self.world.t
	t.Helper()
	self.faultAt = world.clock.schedule.Now()
	self.refreshBrokerTime(ctx, self.owner)
	self.refreshBrokerTime(ctx, self.observer)
	// Let both existing storage blocks drain while the private response is held.
	faultCtx, cancel := context.WithTimeout(ctx, 2*world.Settings().StopTimeout+15*time.Second)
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
		result <- callDirect(faultCtx, self.owner, directFixtureRequest())
	}()
	stop = sync.OnceFunc(func() {
		releaseProvider()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the provider attempt did not exit after cancellation")
		}
	})
	ready := false
	defer func() {
		if !ready {
			stop()
		}
	}()
	select {
	case <-accepted:
	case early := <-result:
		t.Fatalf("the ordinary provider call ended before the shared fault: %v", early.err)
	case <-faultCtx.Done():
		t.Fatalf("wait for the provider to accept the Team request: %v", faultCtx.Err())
	}
	self.checkBalance(faultCtx, "while the provider attempt is pending", directFixtureHold, directFixtureHold)
	held := callDirect(faultCtx, self.observer, directFixtureRequest())
	requireDirectInferError(t, held.err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonHeld)
	if calls := world.provider.Calls(); len(calls) != 1 || calls[0].State != computetest.FakeInferenceCallInProgress || len(world.provider.Refusals()) != 0 {
		t.Fatal("the held-funds refusal reached the provider or the accepted request ended before the cut")
	}
	ready = true
	return func() {
		defer stop()
		if world.clock.schedule.Now() != self.faultAt {
			t.Fatal("the provider response did not occur at the shared fault phase")
		}
		releaseProvider()
		failure := finishDirectCall(t, faultCtx, result)
		refusal := requireDirectInferError(t, failure.err, sidecar.InferErrorCapacity, "")
		if failure.text != "" || failure.usage != nil || !strings.Contains(refusal.Message, strconv.Itoa(http.StatusServiceUnavailable)) {
			t.Fatal("the accepted provider call did not produce the ordinary 503 capacity error")
		}
		self.failed = world.keptDirectCall(self.owner, 1)
		calls := world.provider.Calls()
		if len(calls) != 1 || calls[0].Nonce != self.failed.Nonce || !bytes.Equal(calls[0].BodySha256, self.failed.BodySha256) ||
			calls[0].State != computetest.FakeInferenceCallFailed || calls[0].DeltaCount != 0 || calls[0].ChargeMicro != 0 ||
			len(calls[0].Receipts) != 0 || self.failed.Complete || len(self.failed.Receipt) != 0 ||
			world.provider.Balance(world.signer.key.Hotkey()) != self.providerBudget {
			t.Fatal("the 503 disagreed with the established Team request or recorded usage")
		}
		self.checkFailedHold(faultCtx)
	}, stop
}

// The failure keeps its exact uncharged service hold until the recovery handoff.
func (self *userDay4ProviderFault) checkFailedHold(ctx context.Context) {
	world, t := self.world, self.world.t
	t.Helper()
	op, err := computemodel.ComputeOpGet(world.env, ctx, self.networkId, self.failed.OpKey)
	if err != nil || op == nil || op.State != computemodel.ComputeOpStateOpen || op.Outcome != nil || op.NetworkId != self.networkId ||
		op.SidecarId != self.owner.device.Sidecar().Identity().SidecarId || op.MemberId == nil || *op.MemberId != self.memberId ||
		op.SubjectRef != self.failed.RequestId || op.HoldNanoUsd != directFixtureHold {
		t.Fatalf("the failed provider request did not keep its exact Team hold: %+v, %v", op, err)
	}
	self.checkBalance(ctx, "after the provider's 503", directFixtureHold, directFixtureHold)
}

// Verifies the real signed usage outcome after the broker window, then drives the fixture's missing pending handoff.
func (self *userDay4ProviderFault) recover(ctx context.Context) {
	world, t := self.world, self.world.t
	t.Helper()
	self.checkFailedHold(ctx)
	window := world.settings.Broker.DirectProviderWindow
	if world.clock.schedule.Now().Sub(self.faultAt) < window || world.clock.Now().Before(time.Unix(0, self.failed.Nonce).Add(window)) {
		t.Fatal("the shared recovery phase did not reach the stock provider retry window")
	}
	digest, err := world.flightHash(ctx, self.failed.Nonce)
	if err != nil || !bytes.Equal(digest, self.failed.BodySha256) {
		t.Fatalf("the pending authorization did not retain the expected digest: %v", err)
	}
	usage, err := world.directAdapter(ctx).DirectUsage(ctx, []byte(strconv.FormatInt(self.failed.Nonce, 10)), digest)
	if err != nil || usage == nil || usage.State != computeservice.ComputeUsageUnknown {
		t.Fatalf("signed provider usage did not resolve the failed call as unknown: %+v, %v", usage, err)
	}
	// The stock broker retry releases an unknown operation after this window. The direct fixture supplies that
	// handoff separately so the next device action can proceed as a fresh ordinary inference call.
	released, err := world.ledger.Release(ctx, self.networkId, self.failed.OpKey)
	if err != nil || released != computeledger.ComputeReleaseReleased {
		t.Fatalf("release the failed Team hold: %s, %v", released, err)
	}
	if err := world.dropFlightHash(ctx, self.failed.Nonce); err != nil {
		t.Fatal(err)
	}
	if retained, err := world.flightHash(ctx, self.failed.Nonce); err != nil || len(retained) != 0 {
		t.Fatalf("the released operation kept its temporary digest: %v", err)
	}
	op, err := computemodel.ComputeOpGet(world.env, ctx, self.networkId, self.failed.OpKey)
	if err != nil || op == nil || op.State != computemodel.ComputeOpStateVoid || op.SubjectRef != self.failed.RequestId || op.Outcome != nil {
		t.Fatalf("the exact failed operation was not void without a charge: %+v, %v", op, err)
	}
	self.checkBalance(ctx, "after the failed hold was released", directFixtureHold, 0)
	world.book(ctx, self.networkId, 0)
	self.refreshBrokerTime(ctx, self.owner)
	world.provider.Script(directFixtureTurn())
	answer := callDirect(ctx, self.owner, directFixtureRequest())
	if answer.err != nil || answer.text != directFixtureAnswer || answer.usage == nil || answer.usage.InputTokens != 70 || answer.usage.OutputTokens != 20 {
		t.Fatalf("the restored provider did not answer the Team's fresh request: %+v", answer)
	}
	self.recovered = world.keptDirectCall(self.owner, 2)
	if self.recovered.OpKey == self.failed.OpKey || self.recovered.RequestId == self.failed.RequestId ||
		!self.recovered.Complete || len(self.recovered.Receipt) == 0 {
		t.Fatal("the restored call did not produce its own signed receipt")
	}
	checkUserDirectCharge(t, ctx, world, self.owner, self.recovered)
}

// At the end of the same Team hour, verifies the only debit across the provider and both accounts.
func (self *userDay4ProviderFault) reconcile(ctx context.Context) {
	world, t := self.world, self.world.t
	t.Helper()
	const remaining = directFixtureHold - directFixtureCharge
	self.checkBalance(ctx, "at the end of the shared hour", remaining, 0)
	charges, err := self.ledger.Charges(ctx, "")
	if err != nil || charges == nil || len(charges.Charges) != 1 || charges.NextCursor != "" {
		t.Fatalf("the Team observer did not read one booked compute charge: %+v, %v", charges, err)
	}
	charge := charges.Charges[0].Charge
	if charge.ChargeId != self.recovered.OpKey || charge.SubjectRef != self.recovered.RequestId ||
		charge.SidecarId != self.owner.device.Sidecar().Identity().SidecarId || charge.MemberId == nil || *charge.MemberId != self.memberId ||
		charge.AmountNanoUsd != directFixtureCharge || charge.AbsorbedNanoUsd != 0 {
		t.Fatal("the sole Team charge does not name the recovered Owner call and exact debit")
	}
	statement, err := self.ledger.Statement(ctx, self.lot.CreateTime.UTC().Format("2006-01"))
	if err != nil || statement == nil || len(statement.Lots) != 1 || statement.Lots[0].LotId != self.lot.LotId ||
		statement.Lots[0].AmountNanoUsd != directFixtureHold || statement.Lots[0].RemainingNanoUsd != remaining {
		t.Fatalf("the Team's original paid lot did not reconcile: %+v, %v", statement, err)
	}
	projection, err := computemodel.ComputeProjectionRead(world.env, ctx, self.networkId)
	if err != nil || projection == nil || !projection.Present || projection.Marked || projection.SettledNanoUsd != remaining ||
		projection.UnsettledNanoUsd != 0 || projection.HoldsNanoUsd != 0 {
		t.Fatalf("the Team's Redis compute projection did not reconcile: %+v, %v", projection, err)
	}
	control, err := computeledger.ComputeBalanceOf(world.env, ctx, world.computeLedgerWorld.settings, self.controlNetworkId)
	if err != nil || control == nil || control.Version != self.controlBalance.Version || control.BalanceNanoUsd != self.controlBalance.BalanceNanoUsd ||
		control.AvailableNanoUsd != self.controlBalance.AvailableNanoUsd || control.HeldNanoUsd != 0 {
		t.Fatalf("the other Owner's credit changed during the Team's outage: %+v, %v", control, err)
	}
	calls := world.provider.Calls()
	if len(calls) != 2 || len(world.provider.Refusals()) != 0 || calls[1].State != computetest.FakeInferenceCallFinished ||
		calls[1].Nonce != self.recovered.Nonce || !bytes.Equal(calls[1].BodySha256, self.recovered.BodySha256) || len(calls[1].Receipts) != 1 ||
		calls[0].ChargeMicro != 0 || calls[1].ChargeMicro != directFixtureCharge/1000 ||
		world.provider.Balance(world.signer.key.Hotkey()) != self.providerBudget-directFixtureCharge/1000 {
		t.Fatal("the private provider did not debit only the recovered Team call")
	}
	t.Logf("DAY-4 reconciled the Team provider outage to one debit of %d nano-USD with zero held. The other Owner retained its credit.", directFixtureCharge)
}
