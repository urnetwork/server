//go:build sidecar_pending

// The daily rollup owns the last three rows of a deleted account. Use an isolated database and the worker's clock
// to cross the daily retention boundary without changing the passage of time in the other ledger tests.
package computet3

import (
	"testing"
	"time"

	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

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
		t3.mustExec(`INSERT INTO abuse_legal_hold (network_id, case_id, part, place_time)
			VALUES ($1, $2, 0, $3)`, heldId, server.NewId(), day)

		first := rollup.pass(nil)
		if len(first.Mismatches) != 0 || first.PrunedRowCount != 0 {
			t.Fatalf("at the limit: %+v", first)
		}
		for _, networkId := range []server.Id{deletedId, heldId, closedId} {
			rollup.checkClosedAccount(networkId, 1, 1)
		}

		rollup.clock.Advance(24 * time.Hour)
		next := rollup.pass(nil)
		rollup.checkClosedAccount(deletedId, 0, 0)
		rollup.checkClosedAccount(heldId, 1, 1)
		rollup.checkClosedAccount(closedId, 1, 0)
		if len(next.Mismatches) != 0 || next.PrunedRowCount != 2 {
			t.Errorf("past the limit: %+v", next)
		}
		if again := rollup.pass(nil); len(again.Mismatches) != 0 || again.PrunedRowCount != 0 {
			t.Errorf("repeat pass: %+v", again)
		}
	})
}
