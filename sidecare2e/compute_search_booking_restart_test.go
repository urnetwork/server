//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_ledger_diagnostics

package sidecare2e

import (
	"context"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/work"
)

// An enrolled device buys a pack through Checkout and signed fixture Stripe
// events. At the search ledger adapter, a fixture report settles an admitted
// attempt. The interrupted booking leaves Redis in place across a compute host
// restart. Device balance and statement reads then agree with admission.
func TestE2eComputeSearchBookingAfterBrokerRestart(t *testing.T) {
	runComputeStripeTest(t, func(ctx context.Context, world *computeStripeFixture) {
		t := world.t
		const fee = int64(12_000_000)
		pack := &sidecar.ComputeCheckoutArgs{Credits: 25}
		paid := pack.Credits * computeCredit
		// Both purchases and the charge belong to one statement month, even
		// when the test starts just before a UTC day boundary.
		world.clock.AdvanceTo(world.clock.Now().UTC().Truncate(time.Minute).Add(time.Minute))
		search := computeservice.NewComputeSearchLedger(world.env, world.settings)
		for _, scenario := range []struct {
			name        string
			interrupted bool
		}{
			{name: "search-clean"},
			{name: "search-interrupted", interrupted: true},
		} {
			buyer := world.buyer(ctx, scenario.name)
			device := buyer.Owner()
			client := world.client(device)
			networkId := sidecar.Id(buyer.NetworkId)
			computeledger.RegisterComputeSpendableService(scenario.name, computeStripeBuyer{networkId: networkId})
			intent, purchased := world.purchase(ctx, client, pack)
			world.checkCharge(intent, paid, 0)

			requestId := sidecar.NewId()
			opKey, minute, err := computeledger.ComputeOpKeyForSearch(world.settings, networkId, requestId, 1, world.clock.Now())
			if err != nil {
				t.Fatal(err)
			}
			hold, err := search.Hold(ctx, &computeservice.ComputeSearchHoldRequest{
				NetworkId: networkId, RequestId: requestId, Attempt: 1, OpKey: opKey, Minute: minute,
				SidecarId: device.Sidecar().Identity().SidecarId, MemberId: &device.MemberId, CatalogVersion: 3, Provider: computeservice.ComputeProviderCodeParallel, HoldNanoUsd: fee,
			})
			if err != nil || hold == nil || !hold.Admitted || hold.OpKey != opKey {
				t.Fatalf("%s search admission: %+v, %v", scenario.name, hold, err)
			}
			report := &computeservice.ComputeSearchSettleRequest{
				NetworkId: networkId, OpKey: opKey,
				Outcome: &computemodel.ComputeOpOutcome{
					AmountNanoUsd: fee, CostNanoUsd: 10_000_000, Units: computemodel.ComputeUnits{Searches: 1},
					EndTime: minute, SettleTime: minute,
				},
			}
			if state, err := search.Settle(ctx, report); err != nil || state != computeledger.ComputeSettleSettled {
				t.Fatalf("%s search settlement: %s, %v", scenario.name, state, err)
			}
			shard := computemodel.ComputeOpShard(world.settings, networkId)
			if scenario.interrupted {
				world.stopSearchBookingAfterCommit(ctx, shard)
				op, err := computemodel.ComputeOpGet(world.env, ctx, networkId, opKey)
				if err != nil || op == nil || op.State != computemodel.ComputeOpStateApplied {
					t.Fatalf("booking did not commit the search before the interruption: %+v, %v", op, err)
				}
				world.checkSearchBookingProjection(ctx, "at commit", networkId, paid, fee, paid-fee)
				if err := world.Restart(worldBlockCompute); err != nil {
					t.Fatalf("restart compute host: %v", err)
				}
			}
			if err := work.ComputeSettleTask(ctx, world.settings, shard); err != nil {
				t.Fatalf("%s run booking task: %v", scenario.name, err)
			}
			world.checkSearchBookingProjection(ctx, scenario.name+" after booking", networkId, paid-fee, 0, paid-fee)
			if state, err := search.Settle(ctx, report); err != nil || state != computeledger.ComputeSettleRepeat {
				t.Fatalf("%s replay search report: %s, %v", scenario.name, state, err)
			}

			// The next ordinary purchase refreshes the admission projection's
			// settled amount. An old unsettled charge would reduce it twice.
			world.clock.Advance(time.Second)
			nextIntent, credited := world.purchase(ctx, client, pack)
			world.checkCharge(nextIntent, paid, 0)
			world.checkSearchBookingProjection(ctx, scenario.name+" after next purchase", networkId, 2*paid-fee, 0, 2*paid-fee)
			balance, err := client.Balance(ctx)
			if err != nil || balance == nil {
				t.Fatalf("%s device balance: %+v, %v", scenario.name, balance, err)
			}
			if balance.AvailableNanoUsd != 2*paid-fee || balance.BalanceNanoUsd != 2*paid-fee || balance.HeldNanoUsd != 0 {
				t.Errorf("%s device balance: available=%d balance=%d held=%d, want %d %d 0",
					scenario.name, balance.AvailableNanoUsd, balance.BalanceNanoUsd, balance.HeldNanoUsd, 2*paid-fee, 2*paid-fee)
			}

			statement, err := client.Statement(ctx, minute.Format("2006-01"))
			if err != nil || statement == nil || len(statement.Rows) != 1 || len(statement.Lots) != 2 {
				t.Fatalf("%s device statement: %+v, %v", scenario.name, statement, err)
			}
			row := statement.Rows[0].Row
			if row == nil || row.Kind != sidecar.ComputeChargeKindWebSearch || row.AmountNanoUsd != fee ||
				row.Count != 1 || row.Units.Searches != 1 || row.Day != minute.Format(time.DateOnly) {
				t.Errorf("%s statement charge: %+v", scenario.name, row)
			}
			remaining := make(map[sidecar.Id]int64)
			for _, lot := range statement.Lots {
				remaining[lot.LotId] = lot.RemainingNanoUsd
			}
			if remaining[purchased.LotId] != paid-fee || remaining[credited.LotId] != paid {
				t.Errorf("%s statement lot amounts %v, want %d and %d", scenario.name, remaining, paid-fee, paid)
			}
			t.Logf("%s buyer read available=%d, original lot=%d, new lot=%d",
				scenario.name, balance.AvailableNanoUsd, remaining[purchased.LotId], remaining[credited.LotId])
		}
	})
}

func (self *computeStripeFixture) checkSearchBookingProjection(ctx context.Context, stage string, networkId sidecar.Id, settled, unsettled, available int64) {
	self.t.Helper()
	projection, err := computemodel.ComputeProjectionRead(self.env, ctx, networkId)
	if err != nil || projection == nil || !projection.Present || projection.Marked ||
		projection.SettledNanoUsd != settled || projection.UnsettledNanoUsd != unsettled ||
		projection.HoldsNanoUsd != 0 || projection.AvailableNanoUsd() != available {
		self.t.Errorf("%s projection: %+v, %v, want settled=%d unsettled=%d available=%d and zero holds",
			stage, projection, err, settled, unsettled, available)
	}
}

func (self *computeStripeFixture) stopSearchBookingAfterCommit(ctx context.Context, shard int16) {
	self.t.Helper()
	key := "shard:" + strconv.Itoa(int(shard))
	cut := make(chan struct{})
	ended := make(chan struct{})
	returned := make(chan error, 1)
	sidecar.SetTestHooks(&sidecar.TestHooks{Barrier: func(name, at string) {
		if name == "compute_book.commit.after" && at == key {
			close(cut)
			runtime.Goexit()
		}
	}})
	defer sidecar.SetTestHooks(nil)
	go func() {
		defer close(ended)
		returned <- work.ComputeSettleTask(ctx, self.settings, shard)
	}()
	select {
	case <-ended:
	case <-ctx.Done():
		<-ended
		self.t.Fatalf("wait for booking to stop: %v", ctx.Err())
	}
	select {
	case err := <-returned:
		self.t.Fatalf("booking returned ahead of its post-commit interruption: %v", err)
	case <-cut:
	default:
		self.t.Fatal("the booking task did not reach its post-commit interruption")
	}
}
