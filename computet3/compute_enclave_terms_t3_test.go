//go:build sidecar_pending

// What an incarnation's charges are made by, stored with its row (computeservice's enclave_charge_terms.go), the meter a
// taskworker runs over it (enclave_meter_work.go) and the review of the rooms no request will finish (enclave_review.go),
// on the private PostgreSQL and Redis.
package computet3

import (
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
)

func (self *computeT3Enclave) terms() *computeservice.EnclaveChargeTerms {
	return &computeservice.EnclaveChargeTerms{MemberId: self.memberId, CatalogVersion: 11, PriceRead: 1_800_000_000_000,
		CostPerHourNanoUsd: computeT3EnclaveCostPerHourNanoUsd}
}

// One round of the broker's own passes over the rooms.
func (self *computeT3Enclave) upkeep(orchestrator *computeservice.EnclaveOrchestrator) error {
	return errors.Join(orchestrator.ReconcileBalanceStops(self.t3.ctx), orchestrator.ReviewRooms(self.t3.ctx))
}

// The terms commit with the row, every charge names them whatever a replay says, and an incarnation without them is
// neither held for nor started.
func TestComputeEnclaveTermsOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture, charges := newComputeT3ChargedEnclave(t3, 20_000)
		request := fixture.launch()
		request.Charge = fixture.terms()
		ref := computeT3EnclaveRef(request)
		created, err := fixture.orchestrator.Create(t3.ctx, request)
		if err != nil || created == nil || created.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING {
			t3.t.Fatalf("create: %+v, %v", created, err)
		}
		hold := fixture.firstInterval(created)
		if hold == nil || hold.MemberId == nil || *hold.MemberId != fixture.memberId || hold.CatalogVersion == nil || *hold.CatalogVersion != 11 {
			t3.t.Fatalf("the first hold's terms: %+v", hold)
		}
		replayed := *request
		replayed.Charge = fixture.terms()
		replayed.Charge.CatalogVersion, replayed.Charge.PriceRead, replayed.Charge.CostPerHourNanoUsd = 12, 1_800_000_100_000, 31_000
		if _, err := fixture.orchestrator.Create(t3.ctx, &replayed); err != nil {
			t3.t.Fatalf("a replay after a newer catalog: %v", err)
		}
		source, err := charges.Attribution(t3.ctx, ref, created.CreatedTime)
		if err != nil || *source.MemberId != fixture.memberId || *source.CatalogVersion != 11 || *source.PriceRead != 1_800_000_000_000 ||
			source.SidecarId != request.SidecarId || source.CatalogId != computeT3EnclaveShapeId ||
			source.Provider != int16(computeservice.ComputeProviderCodeCathedral) {
			t3.t.Fatalf("attribution: %+v, %v", source, err)
		}
		if price, cost, err := charges.PinnedRates(t3.ctx, source, created.CreatedTime); err != nil ||
			price != computeT3EnclavePricePerHourNanoUsd || cost != computeT3EnclaveCostPerHourNanoUsd {
			t3.t.Fatalf("stored rates: %d, %d, %v", price, cost, err)
		}
		if _, err := charges.Attribution(t3.ctx, ref, created.CreatedTime.Add(time.Second)); !errors.Is(err, computeservice.ErrEnclaveConflict) {
			t3.t.Fatalf("another request's time was charged: %v", err)
		}

		bare := fixture.launch()
		if row, err := fixture.orchestrator.Create(t3.ctx, bare); err == nil {
			t3.t.Fatalf("a room without terms: %+v", row)
		}
		row, err := fixture.store.Read(t3.ctx, computeT3EnclaveRef(bare))
		if err != nil {
			t3.t.Fatal(err)
		}
		if source, err := charges.Attribution(t3.ctx, row.Ref, row.CreatedTime); !errors.Is(err, computeservice.ErrEnclaveConflict) {
			t3.t.Fatalf("terms nobody gave: %+v, %v", source, err)
		}
		if creates, _ := fixture.provider.counts(); creates != 1 {
			t3.t.Fatalf("%d rooms made", creates)
		}
		invalid := fixture.launch()
		invalid.Charge = fixture.terms()
		invalid.Charge.CostPerHourNanoUsd = 0
		if _, err := fixture.orchestrator.Create(t3.ctx, invalid); !errors.Is(err, computeservice.ErrEnclaveInvalid) {
			t3.t.Fatalf("terms with no cost: %v", err)
		}
	})
}

// The pass a taskworker installs bills a running room at its own row's price and cost, and calls no provider.
func TestComputeEnclaveMeterRunOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture, _ := newComputeT3ChargedEnclave(t3, 1_000_000)
		request := fixture.launch()
		request.Charge = fixture.terms()
		ref := fixture.launchWalletRequest(request)
		creates, deletes := fixture.provider.counts()
		for range 2 {
			if err := computeservice.RunComputeEnclaveMeter(t3.ctx, t3.env, fixture.settings); err != nil {
				t3.t.Fatalf("the meter's pass: %v", err)
			}
		}
		if nowCreates, nowDeletes := fixture.provider.counts(); nowCreates != creates || nowDeletes != deletes {
			t3.t.Fatal("the meter reached the provider")
		}
		record, err := fixture.store.Read(t3.ctx, ref)
		if err != nil {
			t3.t.Fatal(err)
		}
		op := fixture.firstInterval(record)
		if op == nil || op.State != model.ComputeOpStateOpen || op.CatalogVersion == nil || *op.CatalogVersion != 11 {
			t3.t.Fatalf("the running interval: %+v", op)
		}
	})
}

// One pass marks a running room its provider lost, leaves a healthy start alone, and goes on past a room another block
// holds; a later one takes away a start past its timeout.
func TestComputeEnclaveUpkeepOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture, _ := newComputeT3ChargedEnclave(t3, 100_000)
		launch := func() *computeservice.EnclaveLaunchRequest {
			request := fixture.launch()
			// three rooms at once, one more than a network without a plan may have
			request.Charge, request.Tier = fixture.terms(), "pro"
			return request
		}
		state := func(ref computeservice.EnclaveIncarnation) *computeservice.EnclaveRecord {
			t3.t.Helper()
			row, err := fixture.store.Read(t3.ctx, ref)
			if err != nil {
				t3.t.Fatal(err)
			}
			return row
		}
		start, err := fixture.orchestrator.Create(t3.ctx, launch())
		if err != nil {
			t3.t.Fatal(err)
		}
		healthy, lost, held := start.Ref, fixture.launchWalletRequest(launch()), fixture.launchWalletRequest(launch())
		for _, ref := range []computeservice.EnclaveIncarnation{lost, held} {
			if err := fixture.provider.DeleteVm(t3.ctx, state(ref).VmId); err != nil {
				t3.t.Fatal(err)
			}
		}
		key := computeservice.ComputeEnclaveRedisKey(held.EnclaveId) + ":lease"
		if ok, err := t3.redis.SetIfAbsent(t3.ctx, key, []byte("another block"), fixture.enclaveSettings.LeaseLifetime); err != nil || !ok {
			t3.t.Fatalf("plant a lease: %v", err)
		}
		if err := fixture.upkeep(fixture.orchestrator); err != nil {
			t3.t.Fatalf("upkeep: %v", err)
		}
		if row := state(healthy); row.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING || row.VmGone {
			t3.t.Fatalf("the healthy room: %+v", row)
		}
		if row := state(lost); row.State != protocol.EnclaveState_ENCLAVE_STATE_FAILED || !row.VmGone ||
			row.StateCause != computeservice.EnclaveCauseProviderLost {
			t3.t.Fatalf("the lost room: %+v", row)
		}
		if row := state(held); row.State != protocol.EnclaveState_ENCLAVE_STATE_RUNNING {
			t3.t.Fatalf("a room another block holds: %+v", row)
		}
		if deleted, err := t3.redis.CompareAndDelete(t3.ctx, key, []byte("another block")); err != nil || !deleted {
			t3.t.Fatal(err)
		}

		// a start nobody finished, seen long past every state's timeout, is taken away with its hold; what a room ran for
		// stays held until the meter has charged it
		holds := fixture.read().HoldsNanoUsd
		later := fixture.newOrchestrator(computeT3LaterClock{offset: 24 * time.Hour})
		if err := fixture.upkeep(later); err != nil {
			t3.t.Fatalf("the later pass: %v", err)
		}
		for _, ref := range []computeservice.EnclaveIncarnation{healthy, held} {
			if row := state(ref); row.State != protocol.EnclaveState_ENCLAVE_STATE_FAILED || !row.VmGone {
				t3.t.Fatalf("after the later pass: %+v", row)
			}
		}
		if hold := fixture.firstInterval(start); hold == nil || hold.State != model.ComputeOpStateVoid {
			t3.t.Fatalf("the expired start's hold: %+v", hold)
		}
		if projection := fixture.read(); projection.HoldsNanoUsd != holds-computeT3EnclavePricePerHourNanoUsd/6 {
			t3.t.Fatalf("holds after the start ended: %+v, %d before", projection, holds)
		}
		_, deletes := fixture.provider.counts()
		if err := fixture.upkeep(later); err != nil {
			t3.t.Fatal(err)
		}
		if _, again := fixture.provider.counts(); again != deletes {
			t3.t.Fatal("a settled room was deleted again")
		}
	})
}

// A deleted network's cloud computers end with it, the running one and the stopped one, though no meter ran: after one
// pass both rooms are gone, both enclaves are removed, and their rows go 90 days later. Another network's stay.
func TestComputeEnclaveUpkeepRemovesADeletedNetworksOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		living, _ := newComputeT3ChargedEnclave(t3, 1_000_000)
		fixture, _ := newComputeT3ChargedEnclave(t3, 1_000_000)
		// both networks' rooms are on one provider, as in a deployment
		fixture.provider = living.provider
		fixture.orchestrator = fixture.newOrchestrator(sidecar.RealClock{})
		living.orchestrator = living.newOrchestrator(sidecar.RealClock{})
		launch := func(network *computeT3Enclave) computeservice.EnclaveIncarnation {
			request := network.launch()
			request.Charge = network.terms()
			return network.launchWalletRequest(request)
		}
		kept, keptStopped := launch(living), launch(living)
		running, stopped := launch(fixture), launch(fixture)
		for network, ref := range map[*computeT3Enclave]computeservice.EnclaveIncarnation{living: keptStopped, fixture: stopped} {
			if row, err := network.orchestrator.Stop(t3.ctx, ref); err != nil || row.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED {
				t3.t.Fatalf("stop: %+v, %v", row, err)
			}
		}
		read := func(ref computeservice.EnclaveIncarnation) *computeservice.EnclaveRecord {
			row, err := fixture.store.Read(t3.ctx, ref)
			if err != nil {
				t3.t.Fatal(err)
			}
			return row
		}
		if err := living.upkeep(living.orchestrator); err != nil {
			t3.t.Fatalf("a pass before the deletion: %v", err)
		}
		for _, ref := range []computeservice.EnclaveIncarnation{kept, keptStopped, running, stopped} {
			if row := read(ref); !row.RemovedTime.IsZero() {
				t3.t.Fatalf("a living network's enclave was removed: %+v", row)
			}
		}

		if closed, err := controller.ComputeCloseNetwork(t3.env, t3.ctx, fixture.settings, fixture.networkId, nil); err != nil || !closed.ClosedNow {
			t3.t.Fatalf("the closure: %+v, %v", closed, err)
		}
		if err := living.upkeep(living.orchestrator); err != nil {
			t3.t.Fatalf("the pass after the deletion: %v", err)
		}
		for _, ref := range []computeservice.EnclaveIncarnation{running, stopped} {
			row := read(ref)
			if row.State != protocol.EnclaveState_ENCLAVE_STATE_DELETED || !row.VmGone || row.RemovedTime.IsZero() {
				t3.t.Fatalf("a deleted network's enclave: %+v", row)
			}
			if vm, err := living.provider.VmStatus(t3.ctx, row.VmId); err != nil || vm.State != computeservice.ComputeVmDeleted {
				t3.t.Fatalf("its room at the provider: %+v, %v", vm, err)
			}
		}
		if row := read(kept); row.State != protocol.EnclaveState_ENCLAVE_STATE_RUNNING || row.VmGone {
			t3.t.Fatalf("another network's running enclave: %+v", row)
		}
		if row := read(keptStopped); row.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED || !row.RemovedTime.IsZero() {
			t3.t.Fatalf("another network's stopped enclave: %+v", row)
		}

		// the rows, their events with them, go once their retention has passed, and nobody else's do
		later := living.newOrchestrator(computeT3LaterClock{offset: living.enclaveSettings.RemovedRetention + time.Hour})
		if _, err := later.SweepRemoved(t3.ctx); err != nil {
			t3.t.Fatal(err)
		}
		for _, table := range []string{"compute_enclave", "compute_enclave_event"} {
			for ref, want := range map[computeservice.EnclaveIncarnation]bool{running: false, stopped: false, kept: true, keptStopped: true} {
				if rows := t3.queryInt(`SELECT count(*) FROM `+table+` WHERE enclave_id = $1`, ref.EnclaveId); (0 < rows) != want {
					t3.t.Fatalf("%s holds %d rows of an enclave, wanted some: %t", table, rows, want)
				}
			}
		}
	})
}
