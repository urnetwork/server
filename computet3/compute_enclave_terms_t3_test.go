//go:build sidecar_pending

// What an incarnation's charges are made by, stored with its row (computeservice's enclave_terms.go), the meter a
// taskworker runs over it (enclave_meter_run.go) and the rooms' upkeep (enclave_upkeep.go), on the private PostgreSQL
// and Redis.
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

// The fixture over the stored attribution, as a deployment runs it.
func newComputeT3EnclaveStoredTerms(t3 *computeT3, credit int64) *computeT3Enclave {
	t3.t.Helper()
	fixture := newComputeT3Enclave(t3, credit)
	accounting, err := computeservice.NewEnclaveFirstIntervalAccounting(t3.env, fixture.settings, fixture.store.Attribution)
	if err != nil {
		t3.t.Fatal(err)
	}
	fixture.accounting = accounting
	fixture.orchestrator = fixture.newOrchestrator(computeT3LaterClock{})
	return fixture
}

func (self *computeT3Enclave) terms() *computeservice.EnclaveTerms {
	return &computeservice.EnclaveTerms{MemberId: self.memberId, CatalogVersion: 11, PriceRead: 1_800_000_000_000,
		CostPerHourNanoUsd: 30_000, ChipId: "t3-chip"}
}

// The terms commit with the row, every charge names them whatever a replay says, and an incarnation without them is
// neither held for nor started.
func TestComputeEnclaveTermsOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3EnclaveStoredTerms(t3, 20_000)
		request := fixture.launch()
		request.Terms = fixture.terms()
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
		replayed.Terms = fixture.terms()
		replayed.Terms.CatalogVersion, replayed.Terms.PriceRead = 12, 1_800_000_100_000
		if _, err := fixture.orchestrator.Create(t3.ctx, &replayed); err != nil {
			t3.t.Fatalf("a replay after a newer catalog: %v", err)
		}
		stored, err := fixture.store.Terms(t3.ctx, ref)
		if err != nil || stored == nil || *stored != *fixture.terms() {
			t3.t.Fatalf("stored terms: %+v, %v", stored, err)
		}
		source, err := fixture.store.Attribution(t3.ctx, ref, created.CreatedTime)
		if err != nil || *source.MemberId != fixture.memberId || *source.CatalogVersion != 11 || *source.PriceRead != 1_800_000_000_000 ||
			source.SidecarId != request.SidecarId || source.CatalogId != computeT3EnclaveShapeId ||
			source.Provider != int16(computeservice.ComputeProviderCodeCathedral) {
			t3.t.Fatalf("attribution: %+v, %v", source, err)
		}
		if _, err := fixture.store.Attribution(t3.ctx, ref, created.CreatedTime.Add(time.Second)); err == nil {
			t3.t.Fatal("another request's time was charged")
		}

		bare := fixture.launch()
		if row, err := fixture.orchestrator.Create(t3.ctx, bare); err == nil {
			t3.t.Fatalf("a room without terms: %+v", row)
		}
		if terms, err := fixture.store.Terms(t3.ctx, computeT3EnclaveRef(bare)); err != nil || terms != nil {
			t3.t.Fatalf("terms nobody gave: %+v, %v", terms, err)
		}
		if creates, _ := fixture.provider.counts(); creates != 1 {
			t3.t.Fatalf("%d rooms made", creates)
		}
		invalid := fixture.launch()
		invalid.Terms = fixture.terms()
		invalid.Terms.CostPerHourNanoUsd = 0
		if _, err := fixture.orchestrator.Create(t3.ctx, invalid); !errors.Is(err, computeservice.ErrEnclaveInvalid) {
			t3.t.Fatalf("terms with no cost: %v", err)
		}
	})
}

// The pass a taskworker installs bills a running room at its own row's price and cost, and calls no provider.
func TestComputeEnclaveMeterRunOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3EnclaveStoredTerms(t3, 1_000_000)
		request := fixture.launch()
		request.Terms = fixture.terms()
		ref := fixture.launchWalletRequest(request)
		run, err := computeservice.NewEnclaveMeterRun(&computeservice.EnclaveMeterRunArgs{Env: t3.env, Redis: t3.redis, Ledger: fixture.settings})
		if err != nil {
			t3.t.Fatal(err)
		}
		creates, deletes := fixture.provider.counts()
		for range 2 {
			if err := run(t3.ctx); err != nil {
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

// One pass marks a room its provider lost, takes away a start past its timeout, leaves a healthy one alone, and goes on
// past a room another block holds.
func TestComputeEnclaveUpkeepOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture := newComputeT3EnclaveStoredTerms(t3, 100_000)
		create := func() (computeservice.EnclaveIncarnation, *computeservice.EnclaveRecord) {
			request := fixture.launch()
			// three rooms at once, one more than a network without a plan may have
			request.Terms, request.Tier = fixture.terms(), "pro"
			row, err := fixture.orchestrator.Create(t3.ctx, request)
			if err != nil {
				t3.t.Fatal(err)
			}
			return row.Ref, row
		}
		healthy, _ := create()
		lost, lostRow := create()
		held, _ := create()
		if err := fixture.provider.DeleteVm(t3.ctx, lostRow.VmId); err != nil {
			t3.t.Fatal(err)
		}
		key := computeservice.ComputeEnclaveRedisKey(held.EnclaveId) + ":lease"
		if ok, err := t3.redis.SetIfAbsent(t3.ctx, key, []byte("another block"), fixture.enclaveSettings.LeaseLifetime); err != nil || !ok {
			t3.t.Fatalf("plant a lease: %v", err)
		}
		if err := fixture.orchestrator.Upkeep(t3.ctx); err != nil {
			t3.t.Fatalf("upkeep: %v", err)
		}
		state := func(ref computeservice.EnclaveIncarnation) *computeservice.EnclaveRecord {
			row, err := fixture.store.Read(t3.ctx, ref)
			if err != nil {
				t3.t.Fatal(err)
			}
			return row
		}
		if row := state(healthy); row.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING || row.VmGone {
			t3.t.Fatalf("the healthy room: %+v", row)
		}
		if row := state(lost); row.State != protocol.EnclaveState_ENCLAVE_STATE_FAILED || !row.VmGone ||
			row.StateCause != computeservice.EnclaveCauseProviderLost {
			t3.t.Fatalf("the lost room: %+v", row)
		}
		if row := state(held); row.State != protocol.EnclaveState_ENCLAVE_STATE_CREATING {
			t3.t.Fatalf("a room another block holds: %+v", row)
		}
		if deleted, err := t3.redis.CompareAndDelete(t3.ctx, key, []byte("another block")); err != nil || !deleted {
			t3.t.Fatal(err)
		}

		// a start nobody finished, seen long past every state's timeout, is taken away with its hold
		later := fixture.newOrchestrator(computeT3LaterClock{offset: 24 * time.Hour})
		if err := later.Upkeep(t3.ctx); err != nil {
			t3.t.Fatalf("the later pass: %v", err)
		}
		for _, ref := range []computeservice.EnclaveIncarnation{healthy, held} {
			if row := state(ref); row.State != protocol.EnclaveState_ENCLAVE_STATE_FAILED || !row.VmGone {
				t3.t.Fatalf("an expired start: %+v", row)
			}
		}
		if projection := fixture.read(); projection.HoldsNanoUsd != 0 {
			t3.t.Fatalf("holds after every start ended: %+v", projection)
		}
		_, deletes := fixture.provider.counts()
		if err := later.Upkeep(t3.ctx); err != nil {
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
		living := newComputeT3EnclaveStoredTerms(t3, 1_000_000)
		fixture := newComputeT3EnclaveStoredTerms(t3, 1_000_000)
		// both networks' rooms are on one provider, as in a deployment
		fixture.provider = living.provider
		fixture.orchestrator = fixture.newOrchestrator(sidecar.RealClock{})
		living.orchestrator = living.newOrchestrator(sidecar.RealClock{})
		launch := func(network *computeT3Enclave) computeservice.EnclaveIncarnation {
			request := network.launch()
			request.Terms = network.terms()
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
		if err := living.orchestrator.Upkeep(t3.ctx); err != nil {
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
		if err := living.orchestrator.Upkeep(t3.ctx); err != nil {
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
