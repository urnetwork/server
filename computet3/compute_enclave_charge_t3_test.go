//go:build sidecar_pending

package computet3

// What an incarnation is charged under, kept on its own row, and the taskworker's meter that books from it alone
// (DESIGN-COMPUTE §9.6, §11.6, §14.5), on the private PostgreSQL and Redis. Only the provider is synthetic.

import (
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
)

// What the seller charges for the fixture's machine, under its approved price.
const computeT3EnclaveCostPerHourNanoUsd = int64(30_000)

// The fixture with each charge read from the rows, as a deployment's broker reads it.
func newComputeT3ChargedEnclave(t3 *computeT3, credit int64) (*computeT3Enclave, *computeservice.EnclaveChargeRows) {
	t3.t.Helper()
	fixture := newComputeT3Enclave(t3, credit)
	charges, err := computeservice.NewEnclaveChargeRows(t3.env)
	if err != nil {
		t3.t.Fatal(err)
	}
	fixture.accounting, err = computeservice.NewEnclaveFirstIntervalAccounting(t3.env, fixture.settings, charges.Attribution)
	if err != nil {
		t3.t.Fatal(err)
	}
	fixture.orchestrator = fixture.newOrchestrator(sidecar.RealClock{})
	return fixture, charges
}

// The running enclaves' cost at each seller, as the treasury's forecast reads it.
func (self *computeT3Enclave) requireProviderRates(label string, want map[computeservice.ComputeProviderId]int64) {
	self.t3.t.Helper()
	rates, err := computeservice.EnclaveProviderRates{}.ProviderHourlyNanoUsd(self.t3.env, self.t3.ctx)
	if err != nil || !maps.Equal(rates, want) {
		self.t3.t.Fatalf("%s: the enclaves' rates are %v, %v, want %v", label, rates, err, want)
	}
}

// The terms of a launch are its row's from the offer on: the first hold names them, a later read answers the same, no
// other network, time or source reads them, and the taskworker's meter books the run at the approved price and the
// seller's, once, with no provider to call.
func TestComputeEnclaveChargeTermsAndTheWorkersMeterOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture, charges := newComputeT3ChargedEnclave(t3, 100_000)
		ctx := t3.ctx
		request := fixture.launch()
		month := false
		request.ReserveMonth = &month
		fixture.approveLaunch(request)
		request.Charge = &computeservice.EnclaveChargeTerms{
			MemberId: fixture.memberId, CatalogVersion: 5, PriceRead: 1_700_000_000_000, CostPerHourNanoUsd: computeT3EnclaveCostPerHourNanoUsd,
		}
		created, err := fixture.orchestrator.Create(ctx, request)
		if err != nil {
			t3.t.Fatal(err)
		}
		fixture.requireProviderRates("a room not running yet", map[computeservice.ComputeProviderId]int64{})
		fixture.readyWalletRoom(request, created, err)
		ref := created.Ref
		// at the seller's price, not the approved one, for the hours it runs
		fixture.requireProviderRates("a running room", map[computeservice.ComputeProviderId]int64{created.Provider: computeT3EnclaveCostPerHourNanoUsd})
		hold := fixture.firstInterval(created)
		if hold == nil || hold.MemberId == nil || *hold.MemberId != fixture.memberId || hold.CatalogVersion == nil || *hold.CatalogVersion != 5 ||
			hold.PriceRead == nil || *hold.PriceRead != 1_700_000_000_000 {
			t3.t.Fatalf("the first hold's source: %+v", hold)
		}

		window, err := fixture.store.ReadRunWindow(ctx, ref)
		if err != nil || window == nil || window.RunningFrom.IsZero() {
			t3.t.Fatalf("the running window: %+v, %v", window, err)
		}
		source, err := charges.Attribution(ctx, ref, window.CreatedTime)
		if err != nil {
			t3.t.Fatal(err)
		}
		if price, cost, err := charges.PinnedRates(ctx, source, window.CreatedTime); err != nil ||
			price != computeT3EnclavePricePerHourNanoUsd || cost != computeT3EnclaveCostPerHourNanoUsd {
			t3.t.Fatalf("the pinned rates: %d, %d, %v", price, cost, err)
		}
		elsewhere := ref
		elsewhere.NetworkId = server.NewId()
		if _, err := charges.Attribution(ctx, elsewhere, window.CreatedTime); !errors.Is(err, computeservice.ErrEnclaveNotFound) {
			t3.t.Fatalf("another network read the terms: %v", err)
		}
		if _, err := charges.Attribution(ctx, ref, window.CreatedTime.Add(time.Second)); !errors.Is(err, computeservice.ErrEnclaveConflict) {
			t3.t.Fatalf("another request's terms: %v", err)
		}
		other := source
		version := *source.CatalogVersion + 1
		other.CatalogVersion = &version
		if _, _, err := charges.PinnedRates(ctx, other, window.CreatedTime); !errors.Is(err, computeservice.ErrEnclaveConflict) {
			t3.t.Fatalf("another catalog's rates: %v", err)
		}

		// the worker looks once the running slot has ended, and again, and books it once
		settings := fixture.settings
		key, start, err := controller.ComputeOpKeyForInterval(settings, ref.EnclaveId, int64(ref.Incarnation), window.RunningFrom)
		if err != nil {
			t3.t.Fatal(err)
		}
		end := start.Add(settings.EnclaveInterval)
		clock, err := t3.env.Clock()
		if err != nil {
			t3.t.Fatal(err)
		}
		worker := &computeT3TransferClockEnv{Env: t3.env, clock: &computeT3TransferClock{Clock: clock, now: end.Add(time.Second)}}
		for range 2 {
			if err := computeservice.RunComputeEnclaveMeter(ctx, worker, settings); err != nil {
				t3.t.Fatalf("the worker's pass: %v", err)
			}
		}
		op := fixture.op(key)
		if op == nil || op.State == model.ComputeOpStateOpen || op.Outcome == nil || op.Outcome.Units.Seconds <= 0 {
			t3.t.Fatalf("the ended interval: %+v", op)
		}
		seconds := op.Outcome.Units.Seconds
		if ran := end.Sub(window.RunningFrom); seconds < int64(ran/time.Second) || int64(ran/time.Second)+1 < seconds {
			t3.t.Fatalf("%d seconds booked of a run of %s", seconds, ran)
		}
		// each price an hour is a whole number of nano-USD a second
		if op.Outcome.AmountNanoUsd != seconds*computeT3EnclavePricePerHourNanoUsd/3600 {
			t3.t.Fatalf("the interval's charge: %+v", op.Outcome)
		}
		if cost := seconds * computeT3EnclaveCostPerHourNanoUsd / 3600; op.Outcome.CostNanoUsd < cost || cost+1 < op.Outcome.CostNanoUsd {
			t3.t.Fatalf("the interval's cost: %+v, want %d", op.Outcome, cost)
		}
		if creates, deletes := fixture.provider.counts(); creates != 1 || deletes != 0 {
			t3.t.Fatalf("the meter reached the provider: %d creates, %d deletes", creates, deletes)
		}
		if _, err := fixture.orchestrator.Stop(ctx, ref); err != nil {
			t3.t.Fatal(err)
		}
		fixture.requireProviderRates("a stopped room", map[computeservice.ComputeProviderId]int64{})
	})
}

// A launch that names no terms keeps none, so nothing is held for it, no room is made and no rate is read: a row an
// earlier build accepted never borrows today's price.
func TestComputeEnclaveWithoutChargeTermsHoldsNothingOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		fixture, charges := newComputeT3ChargedEnclave(t3, 100_000)
		request := fixture.launch()
		if created, err := fixture.orchestrator.Create(t3.ctx, request); err == nil {
			t3.t.Fatalf("a launch with no terms was held for: %+v", created)
		}
		if creates, _ := fixture.provider.counts(); creates != 0 || fixture.read().HoldsNanoUsd != 0 {
			t3.t.Fatalf("a launch with no terms made %d rooms and holds %d", creates, fixture.read().HoldsNanoUsd)
		}
		row, err := fixture.store.Read(t3.ctx, computeT3EnclaveRef(request))
		if err != nil || row == nil || row.State == protocol.EnclaveState_ENCLAVE_STATE_RUNNING {
			t3.t.Fatalf("the refused launch's row: %+v, %v", row, err)
		}
		if _, err := charges.Attribution(t3.ctx, row.Ref, row.CreatedTime); !errors.Is(err, computeservice.ErrEnclaveConflict) {
			t3.t.Fatalf("a row with no terms named a source: %v", err)
		}
	})
}
