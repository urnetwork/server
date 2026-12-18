//go:build sidecar_pending

// The daily rollup owns the last three rows of a deleted account. Use an isolated database and the worker's clock
// to cross the daily retention boundary without changing the passage of time in the other ledger tests.
package computet3

import (
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	servermodel "github.com/urnetwork/server/model"
)

// A late webhook cannot recreate a deleted account after the sweep. A replay still gets the original lot.
func TestComputeCreditAfterAccountPrune(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		now := time.Date(2031, time.March, 12, 2, 0, 0, 0, time.UTC)
		clocked := newComputeT3Clocked(t3, now)
		networkId := server.NewId()
		original := clocked.purchase(networkId, computeT3Usd(5), nil)
		t3.mustExec("INSERT INTO deleted_network (network_id, delete_time, source) VALUES ($1, $2, 'account')", networkId, now)
		t3.mustExec("DELETE FROM compute_account WHERE network_id = $1", networkId)
		replay := clocked.credit(&controller.ComputeCreditRequest{
			NetworkId: networkId, Kind: model.ComputeLotKindPurchase, Market: model.ComputeMarketStripe,
			MarketRef: original.Lot.MarketRef, AmountNanoUsd: computeT3Usd(5),
		})
		if replay.Credited || replay.Lot.LotId != original.Lot.LotId {
			t.Errorf("replay after prune: %+v", replay)
		}
		_, err := controller.ComputeCreditLot(clocked.env, t3.ctx, clocked.settings, &controller.ComputeCreditRequest{
			NetworkId: networkId, Kind: model.ComputeLotKindPurchase, Market: model.ComputeMarketStripe,
			MarketRef: "pi_test_" + server.NewId().String(), AmountNanoUsd: computeT3Usd(5),
		})
		if !errors.Is(err, controller.ErrComputeAccountClosed) {
			t.Errorf("fresh credit after prune: %v", err)
		}
		if t3.queryInt("SELECT count(*) FROM compute_account WHERE network_id = $1", networkId) != 0 ||
			t3.queryInt("SELECT count(*) FROM compute_lot WHERE network_id = $1", networkId) != 1 {
			t.Error("a late webhook recreated the account or credited a new lot")
		}
		// The financial row outlives the account. A chargeback can reverse it but cannot reopen spending.
		reversal := clocked.reverse(model.ComputeMarketStripe, original.Lot.MarketRef, true)
		if !reversal.Reversed || reversal.Account.State != model.ComputeAccountStateClosed {
			t.Errorf("chargeback after prune: %+v", reversal)
		}
		rollup := newComputeT3Rollup(t3, now)
		rollup.pass(nil)
		rollup.checkClosedAccount(networkId, 0, 0)
	})
}

// A settlement arriving after a sweep can recreate a ledger to balance the charge, but never an active one.
func TestComputeBookingAfterAccountPrune(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ledger := newComputeT3Ledger(t3)
		now := time.Now().UTC()
		t3.mustExec("INSERT INTO deleted_network (network_id, delete_time, source) VALUES ($1, $2, 'account')", ledger.networkId, now)
		ledger.settledRow(model.ComputeChargeKindInference, computeT3Usd(1), now.Add(-time.Minute))
		if booked := ledger.book(); booked.BookedCount != 1 || ledger.account().State != model.ComputeAccountStateClosed {
			t.Fatalf("booking after prune left the account in %s, booked %d", ledger.account().State, booked.BookedCount)
		}
		rollup := newComputeT3Rollup(t3, now.AddDate(0, 0, 401))
		if result := rollup.pass(nil); result.PrunedRowCount != 1 || len(result.Mismatches) != 0 {
			t.Fatalf("late booking failed reconciliation: %+v", result)
		}
		rollup.checkClosedAccount(ledger.networkId, 0, 0)
	})
}

// One old day, one already pruned day and a matching lifetime total. Closure and deletion are distinct events.
func (self *computeT3Rollup) closedAccount(day time.Time, deleted bool) server.Id {
	t3 := self.t3
	t3.t.Helper()
	networkId := server.NewId()
	kind := int16(model.ComputeChargeKindInference)
	t3.mustExec(`
		INSERT INTO compute_account (network_id, state, negative_floor_nano_usd, version, update_time)
		VALUES ($1, $2, 0, 1, $3)
	`, networkId, int16(model.ComputeAccountStateClosed), day)
	t3.mustExec(`
		INSERT INTO compute_charge_day (network_id, day, kind, sidecar_id, provider, input_tokens, output_tokens,
			cached_tokens, seconds, egress_bytes, searches, amount_nano_usd, refunded_nano_usd, count)
		VALUES ($1, $2::date, $3, $4, 1, 10, 20, 0, 0, 0, 0, 2000, 0, 1)
	`, networkId, day.Format(time.DateOnly), kind, server.NewId())
	t3.mustExec(`
		INSERT INTO compute_charge_total (network_id, kind, provider, input_tokens, output_tokens, cached_tokens,
			seconds, egress_bytes, searches, amount_nano_usd, refunded_nano_usd, count)
		VALUES ($1, $2, 1, 15, 30, 0, 0, 0, 0, 3000, 0, 2)
	`, networkId, kind)
	t3.mustExec(`
		INSERT INTO compute_charge_pruned (network_id, kind, amount_nano_usd, count)
		VALUES ($1, $2, 1000, 1)
	`, networkId, kind)
	if deleted {
		t3.mustExec(`INSERT INTO deleted_network (network_id, delete_time, source) VALUES ($1, $2, 'account')`, networkId, day)
	}
	return networkId
}

// Check each table separately so a missing account cannot hide orphaned totals.
func (self *computeT3Rollup) checkClosedAccount(networkId server.Id, accountCount int64, dayCount int64) {
	t3 := self.t3
	t3.t.Helper()
	for _, table := range []string{"compute_account", "compute_charge_total", "compute_charge_pruned", "compute_charge_day"} {
		want := accountCount
		if table == "compute_charge_day" {
			want = dayCount
		}
		if got := t3.queryInt("SELECT count(*) FROM "+table+" WHERE network_id = $1", networkId); got != want {
			t3.t.Errorf("%s for %s has %d rows, want %d", table, networkId, got, want)
		}
	}
}

// The last daily row stays at age 400 days. The next pass removes it and its deleted network's account.
// A merely closed account has no deletion record. A live preservation hold keeps even the daily row.
func TestComputeRollupDeletedAccountBoundary(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		day := time.Date(2030, time.January, 7, 2, 0, 0, 0, time.UTC)
		rollup := newComputeT3Rollup(t3, day.AddDate(0, 0, 400))
		deletedId := rollup.closedAccount(day, true)
		heldId := rollup.closedAccount(day, true)
		closedId := rollup.closedAccount(day, false)
		activeId := rollup.closedAccount(day, true)
		t3.mustExec("UPDATE compute_account SET state = $2 WHERE network_id = $1", activeId, int16(model.ComputeAccountStateActive))
		t3.mustExec(`INSERT INTO abuse_legal_hold (network_id, case_id, part, place_time)
			VALUES ($1, $2, 0, $3)`, heldId, server.NewId(), day)
		// An unpublished placement part is never a live hold.
		t3.mustExec(`INSERT INTO abuse_legal_hold (network_id, case_id, part, place_time)
			VALUES ($1, $2, 1, $3)`, deletedId, server.NewId(), day)

		first := rollup.pass(nil)
		if len(first.Mismatches) != 0 || first.PrunedRowCount != 0 {
			t.Fatalf("at the limit: %+v", first)
		}
		for _, networkId := range []server.Id{deletedId, heldId, closedId, activeId} {
			rollup.checkClosedAccount(networkId, 1, 1)
		}

		rollup.clock.Advance(24 * time.Hour)
		next := rollup.pass(nil)
		rollup.checkClosedAccount(deletedId, 0, 0)
		rollup.checkClosedAccount(heldId, 1, 1)
		rollup.checkClosedAccount(closedId, 1, 0)
		rollup.checkClosedAccount(activeId, 1, 0)
		if len(next.Mismatches) != 0 || next.PrunedRowCount != 3 {
			t.Errorf("past the limit: %+v", next)
		}
		if again := rollup.pass(nil); len(again.Mismatches) != 0 || again.PrunedRowCount != 0 {
			t.Errorf("repeat pass: %+v", again)
		}
		expiry := rollup.clock.Now().Add(time.Second)
		t3.mustExec("UPDATE abuse_legal_hold SET expire_time = $2 WHERE network_id = $1", heldId, expiry)
		rollup.pass(nil)
		rollup.checkClosedAccount(heldId, 1, 1)
		rollup.clock.Advance(time.Second)
		if expired := rollup.pass(nil); expired.PrunedRowCount != 1 || len(expired.Mismatches) != 0 {
			t.Errorf("at expiry: %+v", expired)
		}
		rollup.checkClosedAccount(heldId, 0, 0)
	})
}

// Exercise closure and deletion with two admitted calls. Neither an open operation nor one waiting for booking
// can lose the account. A failure retiring the last sums rolls back the entire page, including the last day's move.
func TestComputeRollupDeletedAccountActivity(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ledger := newComputeT3Ledger(t3)
		networkId := ledger.networkId
		servermodel.Testing_CreateNetwork(t3.ctx, networkId, "synthetic-ledger-"+networkId.String()[24:], server.NewId())
		ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(20), time.Now().UTC().AddDate(-2, 0, 0), nil)
		ledger.rebuildFromLedger()
		call := ledger.admit(computeT3Usd(1))
		release := ledger.admit(computeT3Usd(1))
		now := model.ComputeUtcDay(ledger.op(call.OpKey).StartTime).Add(2 * time.Hour)
		ledger.settledRow(model.ComputeChargeKindInference, computeT3Usd(1), now.AddDate(0, 0, -402))
		ledger.settledRow(model.ComputeChargeKindInference, computeT3Usd(2), now.AddDate(0, 0, -401))
		if booked := ledger.book(); booked.BookedCount != 2 {
			t.Fatalf("initial bookings: %+v", booked)
		}
		rollup := newComputeT3Rollup(t3, now.AddDate(0, 0, -1))
		if first := rollup.pass(nil); first.PrunedRowCount != 1 || len(first.Mismatches) != 0 {
			t.Fatalf("initial reconciliation: %+v", first)
		}
		closed, err := controller.ComputeCloseNetwork(t3.env, t3.ctx, ledger.settings, networkId, nil)
		if err != nil || !closed.ClosedNow {
			t.Fatalf("closure: %+v, %v", closed, err)
		}
		if removed, _ := servermodel.RemoveNetwork(t3.ctx, networkId, nil); !removed {
			t.Fatal("the closed network was not deleted")
		}
		rollup.checkClosedAccount(networkId, 1, 1)
		_, err = controller.ComputeCreditLot(t3.env, t3.ctx, ledger.settings, &controller.ComputeCreditRequest{
			NetworkId: networkId, Kind: model.ComputeLotKindPurchase, Market: model.ComputeMarketStripe,
			MarketRef: "pi_test_" + server.NewId().String(), AmountNanoUsd: computeT3Usd(5),
		})
		if !errors.Is(err, controller.ErrComputeAccountClosed) {
			t.Fatalf("credit after deletion: %v", err)
		}
		rollup.clock.Advance(24 * time.Hour)
		if open := rollup.pass(nil); open.PrunedRowCount != 1 || len(open.Mismatches) != 0 {
			t.Fatalf("open calls: %+v", open)
		}
		rollup.checkClosedAccount(networkId, 1, 0)
		if ledger.release(release.OpKey) != controller.ComputeReleaseReleased ||
			ledger.settleCall(call.OpKey, computeT3Usd(0.5)).State != controller.ComputeSettleSettled {
			t.Fatal("the prior calls could not finish")
		}
		rollup.pass(nil)
		rollup.checkClosedAccount(networkId, 1, 0)
		if booked := ledger.book(); booked.BookedCount != 1 || ledger.account().State != model.ComputeAccountStateClosed {
			t.Fatalf("late booking: %+v", booked)
		}
		if result := rollup.pass(nil); len(result.Mismatches) != 0 ||
			t3.queryInt("SELECT amount_nano_usd FROM compute_charge_total WHERE network_id = $1", networkId) != computeT3Usd(3.5) {
			t.Fatal("the late charge did not reconcile against the retained sums")
		}
		rollup.checkClosedAccount(networkId, 1, 1)

		rollup.clock.Advance(401 * 24 * time.Hour)
		t3.mustExec(`CREATE FUNCTION stop_retirement() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'interrupt retirement' USING ERRCODE = 'P0001'; END $$`)
		t3.mustExec(`CREATE TRIGGER stop_retirement AFTER DELETE ON compute_charge_pruned
			FOR EACH ROW EXECUTE FUNCTION stop_retirement()`)
		failed, err := controller.ComputeRollupDay(rollup.env, t3.ctx, rollup.settings, nil)
		if !computeT3SqlState(err, "P0001") || failed.Cursor.After != nil || failed.PrunedRowCount != 0 || failed.NetworkCount != 0 {
			t.Fatalf("interrupted page: %+v, %v", failed, err)
		}
		rollup.checkClosedAccount(networkId, 1, 1)
		t3.mustExec("DROP TRIGGER stop_retirement ON compute_charge_pruned")
		if retry := rollup.pass(failed.Cursor); retry.PrunedRowCount != 1 || len(retry.Mismatches) != 0 {
			t.Fatalf("retried page: %+v", retry)
		}
		rollup.checkClosedAccount(networkId, 0, 0)
	})
}
