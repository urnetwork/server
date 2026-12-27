//go:build sidecar_pending

// QD-2225 and QD-2226. Only the provider is synthetic. Run against
// the primary's lifecycle rows, first holds, reserves, events and leases.
package computet3

import (
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
)

// Start a real first interval through the granted primary and the fixture's
// hosted room, and confirm the role-specific readiness before charging.
func (self *computeT3Enclave) launchWalletRoom(indexer bool, reserve bool) computeservice.EnclaveIncarnation {
	self.t3.t.Helper()
	request := self.launch()
	if indexer {
		request.Role = protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER
		request.Spec = self.launchSpec(computeT3EnclaveRef(request), request.SidecarId, request.Role)
	}
	request.ReserveMonth = &reserve
	self.approveLaunch(request)
	return self.launchWalletRequest(request)
}

// See launchWalletRoom, for a request already approved.
func (self *computeT3Enclave) launchWalletRequest(request *computeservice.EnclaveLaunchRequest) computeservice.EnclaveIncarnation {
	t3 := self.t3
	t3.t.Helper()
	ref := computeT3EnclaveRef(request)
	created, err := self.orchestrator.Create(t3.ctx, request)
	self.readyWalletRoom(request, created, err)
	return ref
}

// Stop ref's room and start it again as its device does, with no new approval and so no new choice of a month.
func (self *computeT3Enclave) restartWalletRoom(ref computeservice.EnclaveIncarnation) computeservice.EnclaveIncarnation {
	t3 := self.t3
	t3.t.Helper()
	stopped, err := self.orchestrator.Stop(t3.ctx, ref)
	if err != nil || stopped == nil || stopped.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED {
		t3.t.Fatalf("wallet stop: %+v, %v", stopped, err)
	}
	ref.Incarnation++
	request := &computeservice.EnclaveLaunchRequest{
		NetworkId: ref.NetworkId, SidecarId: self.sidecarId, Role: stopped.Role, PricePerHourNanoUsd: stopped.PricePerHourNanoUsd,
		Shape: &computeservice.ComputeProviderShape{ShapeId: computeT3EnclaveShapeId, Label: sidecar.ComputeLabelNone},
		Spec:  self.launchSpec(ref, self.sidecarId, stopped.Role),
	}
	created, err := self.orchestrator.Start(t3.ctx, request)
	self.readyWalletRoom(request, created, err)
	return ref
}

// Bring the room a create or a start answered with to running, its first interval held at its price.
func (self *computeT3Enclave) readyWalletRoom(request *computeservice.EnclaveLaunchRequest, created *computeservice.EnclaveRecord, err error) {
	t3 := self.t3
	t3.t.Helper()
	if err != nil || created == nil || created.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING {
		t3.t.Fatalf("wallet launch: %v", err)
	}
	ref, indexer := created.Ref, request.Role == protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER
	for _, state := range []protocol.EnclaveState{
		protocol.EnclaveState_ENCLAVE_STATE_ATTESTING, protocol.EnclaveState_ENCLAVE_STATE_PROVISIONED, protocol.EnclaveState_ENCLAVE_STATE_JOINING,
	} {
		if _, err := self.orchestrator.Transition(t3.ctx, ref, state); err != nil {
			t3.t.Fatal(err)
		}
	}
	row, err := self.orchestrator.Ready(t3.ctx, &computeservice.ComputeCaller{
		NetworkId: self.networkId, SidecarId: request.SidecarId, MemberId: self.memberId, Consented: true,
	}, computeservice.EnclaveReadinessReport{Ref: ref, Role: request.Role, BootstrapSha256: created.BootstrapSha256,
		Health:          sidecar.EnclaveReadiness{HarnessServing: !indexer, CardsTakenOver: !indexer, MailReceiverUp: indexer, SearchUp: indexer},
		HostKeyVerified: !indexer,
	})
	if err != nil || row == nil || row.State != protocol.EnclaveState_ENCLAVE_STATE_RUNNING {
		t3.t.Fatalf("wallet readiness: %v", err)
	}
	if hold, err := self.orchestrator.TransferFirstInterval(t3.ctx, ref); err != nil || hold == nil || hold.HoldNanoUsd != request.PricePerHourNanoUsd/6 {
		t3.t.Fatalf("wallet first interval: %+v, %v", hold, err)
	}
}

// Replayed or delayed cuts may shorten the hold. A later credit cannot
// give back unheld seconds. Fenced cleanup is restart-safe.
func TestComputeEnclaveBalanceCutOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3Enclave(t3, 100_000)
		ref := fixture.launchWalletRoom(false, false)
		ctx := t3.ctx
		window, err := fixture.store.ReadRunWindow(ctx, ref)
		if err != nil || window == nil {
			t3.t.Fatal("missing running window")
		}
		other := ref
		other.NetworkId = sidecar.NewId()
		if _, err := fixture.store.BalanceStopTime(ctx, other); !errors.Is(err, computeservice.ErrEnclaveNotFound) {
			t3.t.Fatal("a second network could observe the cutoff")
		}
		if err := fixture.store.ScheduleBalanceStop(ctx, other, window.RunningFrom); !errors.Is(err, computeservice.ErrEnclaveNotFound) {
			t3.t.Fatal("a second network could schedule the cutoff")
		}
		if err := fixture.store.ScheduleBalanceStop(ctx, ref, window.RunningFrom.Add(-time.Microsecond)); !errors.Is(err, computeservice.ErrEnclaveConflict) {
			t3.t.Fatal("accepted a cutoff before readiness")
		}
		cut := window.RunningFrom.Add(3 * time.Minute)
		for _, at := range []time.Time{cut.Add(time.Minute), cut.Add(500 * time.Nanosecond), cut.Add(2 * time.Minute)} {
			if err := fixture.store.ScheduleBalanceStop(ctx, ref, at); err != nil {
				t3.t.Fatal(err)
			}
		}
		fixture.credit(model.ComputeLotKindPurchase, 100_000, fixture.redisNow(), nil)
		if err := fixture.orchestrator.ReconcileBalanceStops(ctx); err != nil {
			t3.t.Fatal(err)
		}
		if _, deletes := fixture.provider.counts(); deletes != 0 {
			t3.t.Fatal("early stop")
		}
		for range 2 {
			next := fixture.newOrchestrator(computeT3LaterClock{offset: 4 * time.Minute})
			if err := next.ReconcileBalanceStops(ctx); err != nil {
				t3.t.Fatal(err)
			}
		}
		if _, deletes := fixture.provider.counts(); deletes != 1 {
			t3.t.Fatalf("provider delete count %d", deletes)
		}
		expect := func(eligible int64) {
			t3.t.Helper()
			if when, err := fixture.store.BalanceStopTime(ctx, ref); err != nil || !when.Equal(cut) {
				t3.t.Fatal("lost the original shortest cutoff")
			}
			if got := t3.queryInt(`SELECT count(*) FROM compute_enclave WHERE enclave_id=$1 AND vm_gone AND balance_restart`, ref.EnclaveId); got != eligible {
				t3.t.Fatalf("restart eligibility %d, want %d", got, eligible)
			}
		}
		expect(1)
		if _, err := fixture.orchestrator.Stop(ctx, ref); err != nil {
			t3.t.Fatal(err)
		}
		if err := fixture.store.ScheduleBalanceStop(ctx, ref, cut.Add(time.Minute)); err != nil {
			t3.t.Fatal(err)
		}
		expect(0)
	})
}

// Either an agents' month or an indexer month keeps its room running.
// A committed suspension applies only to the uncovered room.
func TestComputeEnclaveBalanceSuspensionOnT3(t *testing.T) {
	for _, indexer := range []bool{false, true} {
		runComputeT3(t, func(t3 *computeT3) {
			fixture := newComputeT3Enclave(t3, 100_000_000)
			free := fixture.launchWalletRoom(false, false)
			funded := fixture.launchWalletRoom(indexer, true)
			wallet := computeservice.NewEnclaveWallet(fixture.settings)
			ctx := t3.ctx
			rates, err := wallet.Rates(t3.env, ctx, fixture.networkId)
			if err != nil || rates.HourlyNanoUsd != 2*computeT3EnclavePricePerHourNanoUsd ||
				len(rates.StoppableEnclaveIds) != 1 || rates.StoppableEnclaveIds[0] != free.EnclaveId {
				t3.t.Fatalf("wrong at-risk rooms: %v", err)
			}
			if indexer && (rates.IndexerDaysLeft == nil || *rates.IndexerDaysLeft < 30) {
				t3.t.Fatal("missing month plus indexer grace")
			}
			suspend := func() {
				if err := wallet.Suspended(t3.env, ctx, fixture.networkId); err != nil {
					t3.t.Fatal(err)
				}
				if err := fixture.orchestrator.ReconcileBalanceStops(ctx); err != nil {
					t3.t.Fatal(err)
				}
			}
			suspend()
			if _, deletes := fixture.provider.counts(); deletes != 0 {
				t3.t.Fatal("a stale suspension stopped a funded wallet")
			}
			t3.mustExec(`UPDATE compute_account SET state=$2,state_time=now(),version=version+1 WHERE network_id=$1`, fixture.networkId, int16(model.ComputeAccountStateSuspended))
			suspend()
			suspend()
			if _, deletes := fixture.provider.counts(); deletes != 1 {
				t3.t.Fatal("expected just one stop")
			}
			if stopped, err := fixture.store.Read(ctx, free); err != nil || !stopped.VmGone || stopped.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED {
				t3.t.Fatal("uncovered room still running")
			}
			if kept, err := fixture.store.Read(ctx, funded); err != nil || kept.VmGone || kept.State != protocol.EnclaveState_ENCLAVE_STATE_RUNNING {
				t3.t.Fatal("the reserved month failed to protect its room")
			}
			if when, err := fixture.store.BalanceStopTime(ctx, funded); err != nil || !when.IsZero() {
				t3.t.Fatal("reserved room was scheduled to stop")
			}
		})
	}
}
