//go:build sidecar_pending

package computet3

// Entries 23 and 25 of DESIGN-SECOND-PASS.md in MG-C1 on the private stack's PostgreSQL (tier-ledger-schema-1216):
// §48.17's compute_tier, compute_reserve and compute_paygo and the keys they rest on, one storage retention reserve a
// network by compute_reserve_storage; the rollups' cache_write_tokens (§50.11), zero for a row written without it,
// carried from a kind 1 charge's units through compute_settle's booking into its day and lifetime rows, the spend view
// and the statement, and re-derived by compute_rollup_day, a hand edit caught; and a pay-as-you-go block drawn after
// every other lot, by a charge and by an overrun (§48.9, §48.11).

import (
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// A kind 1 row of units and amount written settled straight to compute_op, starting at start, as the broker's settle
// writes a call's outcome.
func (self *computeT3Ledger) settledInference(amount int64, start time.Time, units model.ComputeUnits) server.Id {
	self.t3.t.Helper()
	opKey := server.NewId()
	agentId := self.agentId
	catalogId := self.catalogId
	op := &model.ComputeOp{
		OpKey: opKey, NetworkId: self.networkId, State: model.ComputeOpStateSettled, Kind: model.ComputeChargeKindInference,
		SubjectRef: server.NewId(), SidecarId: self.sidecarId, AgentId: &agentId, CatalogId: &catalogId, Provider: self.providerId,
		StartTime: start, HoldNanoUsd: amount, ReserveNanoUsd: amount,
		Outcome: &model.ComputeOpOutcome{Units: units, AmountNanoUsd: amount, CostNanoUsd: amount * 5 / 6, EndTime: start, SettleTime: start},
	}
	if inserted, _, err := model.ComputeOpInsertSettled(self.t3.env, self.t3.ctx, self.settings, op); err != nil || !inserted {
		self.t3.t.Fatalf("the settled row: %v, %v", inserted, err)
	}
	return opKey
}

// §48.17's keys: one tier and one pay as you go a network; a reserve by its own id, one enclave's month a period by
// UNIQUE (enclave_id, period_start), and one storage retention reserve a network by the partial index, which an
// enclave's months never meet; the rollups' cache_write_tokens zero for a row written without it.
func TestComputeTierLedgerKeysRefuse(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		settings := model.DefaultComputeLedgerSettings()
		networkId, otherNetworkId := server.NewId(), server.NewId()
		now := time.Now().UTC().Truncate(time.Second)

		// a tier a network: its store's original transaction, its period to the next renewal
		tier := func(networkId server.Id) error {
			return t3.exec(`
				INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $5)
			`, networkId, int16(model.ComputeTierLevelPro), int16(model.ComputeMarketAppStore), "synthetic-original-"+networkId.String(),
				now, now.AddDate(0, 1, 0), int16(model.ComputeTierStateActive))
		}
		if err := tier(networkId); err != nil {
			t.Fatal(err)
		}
		if err := tier(networkId); !computeT3SqlState(err, "23505") {
			t.Errorf("a second tier for one network: %v", err)
		}
		if err := tier(otherNetworkId); err != nil {
			t.Errorf("another network's tier: %v", err)
		}

		// pay as you go a network, at §48.9's defaults
		paygo := func(networkId server.Id) error {
			return t3.exec(`
				INSERT INTO compute_paygo (network_id, stripe_sub, threshold_nano_usd, bill_at_nano_usd, cap_nano_usd, period_start,
					period_blocks_nano_usd, first_paid, state, update_time)
				VALUES ($1, $2, $3, $4, $5, $6, 0, false, $7, $6)
			`, networkId, "sub_synthetic_"+networkId.String(), settings.PaygoThresholdNanoUsd, settings.PaygoBillAtNanoUsd,
				settings.PaygoCapNanoUsd, now, int16(model.ComputePaygoStateOn))
		}
		if err := paygo(networkId); err != nil {
			t.Fatal(err)
		}
		if err := paygo(networkId); !computeT3SqlState(err, "23505") {
			t.Errorf("a second pay as you go for one network: %v", err)
		}

		// a reserve of kind for network: an enclave's month names its enclave and its period's end; storage retention
		// names neither, and holds its target and held bytes
		reserve := func(kind model.ComputeReserveKind, networkId server.Id, enclaveId any, periodStart time.Time) error {
			var periodEnd any
			var target, held any
			amount := int64(4_320_000_000)
			source := model.ComputeReserveSourcePerson
			if kind == model.ComputeReserveKindEnclaveMonth {
				periodEnd = periodStart.Add(settings.MonthReserveTime)
			} else {
				heldBytes := int64(100_000_000_000)
				amount = settings.StorageRetentionTargetNanoUsd(heldBytes)
				target, held, source = amount, heldBytes, model.ComputeReserveSourceHourlyRecompute
			}
			return t3.exec(`
				INSERT INTO compute_reserve (reserve_id, kind, enclave_id, period_start, network_id, period_end, amount_nano_usd,
					target_nano_usd, held_bytes, drawn_nano_usd, source, renew)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 0, $10, true)
			`, server.NewId(), int16(kind), enclaveId, periodStart, networkId, periodEnd, amount, target, held, int16(source))
		}
		enclaveId, otherEnclaveId := server.NewId(), server.NewId()
		if err := reserve(model.ComputeReserveKindEnclaveMonth, networkId, enclaveId, now); err != nil {
			t.Fatal(err)
		}
		if err := reserve(model.ComputeReserveKindEnclaveMonth, networkId, enclaveId, now); !computeT3SqlState(err, "23505") {
			t.Errorf("a second month of one enclave's one period: %v", err)
		}
		// its next period, and another enclave's month of the same network, stand beside it
		if err := reserve(model.ComputeReserveKindEnclaveMonth, networkId, enclaveId, now.Add(settings.MonthReserveTime)); err != nil {
			t.Errorf("the enclave's next month: %v", err)
		}
		if err := reserve(model.ComputeReserveKindEnclaveMonth, networkId, otherEnclaveId, now); err != nil {
			t.Errorf("another enclave's month: %v", err)
		}
		// one storage retention reserve a network, whatever its period_start; another network's stands
		if err := reserve(model.ComputeReserveKindStorageRetention, networkId, nil, now); err != nil {
			t.Fatal(err)
		}
		if err := reserve(model.ComputeReserveKindStorageRetention, networkId, nil, now.Add(time.Hour)); !computeT3SqlState(err, "23505") {
			t.Errorf("a second storage retention reserve for one network: %v", err)
		}
		if err := reserve(model.ComputeReserveKindStorageRetention, otherNetworkId, nil, now); err != nil {
			t.Errorf("another network's storage retention reserve: %v", err)
		}
		if count := t3.queryInt(`SELECT count(*) FROM compute_reserve WHERE network_id = $1`, networkId); count != 4 {
			t.Errorf("the network holds %d reserves, not three months and its storage", count)
		}
		// the storage row's target: 4.93 credits for 100 GB (§48.11)
		if target := t3.queryInt(`SELECT target_nano_usd FROM compute_reserve WHERE network_id = $1 AND kind = $2`, networkId,
			int16(model.ComputeReserveKindStorageRetention)); target != 4_931_506_850 {
			t.Errorf("the storage reserve's target is %d", target)
		}
		// a NOT NULL column refuses its NULL: a reserve with no amount drawn
		err := t3.exec(`
			INSERT INTO compute_reserve (reserve_id, kind, period_start, network_id, amount_nano_usd, source, renew)
			VALUES ($1, $2, $3, $4, 0, $5, false)
		`, server.NewId(), int16(model.ComputeReserveKindEnclaveMonth), now, otherNetworkId, int16(model.ComputeReserveSourcePerson))
		if !computeT3SqlState(err, "23502") {
			t.Errorf("a reserve with no drawn amount: %v", err)
		}

		// the rollups' cache writes read zero on a row written without them, as every row booked before the step does
		day := model.ComputeUtcDay(now)
		t3.mustExec(`
			INSERT INTO compute_charge_day (network_id, day, kind, sidecar_id, provider, input_tokens, output_tokens,
				cached_tokens, seconds, egress_bytes, searches, amount_nano_usd, refunded_nano_usd, count)
			VALUES ($1, $2::date, $3, $4, 1, 10, 1, 0, 0, 0, 0, 5, 0, 1)
		`, networkId, day.Format(time.DateOnly), int16(model.ComputeChargeKindInference), server.NewId())
		t3.mustExec(`
			INSERT INTO compute_charge_total (network_id, kind, provider, input_tokens, output_tokens, cached_tokens, seconds,
				egress_bytes, searches, amount_nano_usd, refunded_nano_usd, count)
			VALUES ($1, $2, 1, 10, 1, 0, 0, 0, 0, 5, 0, 1)
		`, networkId, int16(model.ComputeChargeKindInference))
		for _, table := range []string{"compute_charge_day", "compute_charge_total"} {
			if writes := t3.queryInt(`SELECT cache_write_tokens FROM `+table+` WHERE network_id = $1`, networkId); writes != 0 {
				t.Errorf("%s's row written without cache writes reads %d", table, writes)
			}
		}
	})
}

// A kind 1 charge's cache writes, every lifetime and the longer one's part, are booked: the charge's units keep both,
// its day and lifetime rows add every write to cache_write_tokens, the spend view and the statement read them, and
// compute_rollup_day re-derives the same, so a hand edit of the column is a day and a total difference.
func TestComputeBookingCarriesCacheWrites(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ledger := newComputeT3Ledger(t3)
		now := time.Now().UTC()
		yesterday := model.ComputeUtcDay(now).AddDate(0, 0, -1)
		ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(20), now.Add(-72*time.Hour), nil)
		first := ledger.settledInference(computeT3Usd(0.40), yesterday.Add(12*time.Hour),
			model.ComputeUnits{InputTokens: 1200, OutputTokens: 300, CachedTokens: 900, CacheWriteTokens: 300, CacheWriteLongTokens: 100})
		ledger.settledInference(computeT3Usd(0.25), yesterday.Add(12*time.Hour+time.Minute),
			model.ComputeUnits{InputTokens: 800, OutputTokens: 100, CacheWriteTokens: 50})
		// today's call, the open day, which no pass re-derives
		ledger.settledInference(computeT3Usd(0.10), now.Add(-time.Minute), model.ComputeUnits{InputTokens: 100, OutputTokens: 10, CacheWriteTokens: 7})
		if result := ledger.book(); result.BookedCount != 3 {
			t.Fatalf("the booking: %+v", result)
		}
		kind := int16(model.ComputeChargeKindInference)

		// the charge keeps the lifetimes apart; the rollups every write
		if long := t3.queryInt(`SELECT (units->>'cache_write_long_tokens')::bigint FROM compute_charge WHERE charge_id = $1`, first); long != 100 {
			t.Errorf("the charge's long-lived writes: %d", long)
		}
		if writes := t3.queryInt(`SELECT (units->>'cache_write_tokens')::bigint FROM compute_charge WHERE charge_id = $1`, first); writes != 300 {
			t.Errorf("the charge's writes: %d", writes)
		}
		if writes := t3.queryInt(`SELECT cache_write_tokens FROM compute_charge_day WHERE network_id = $1 AND kind = $2 AND day = $3::date`,
			ledger.networkId, kind, yesterday.Format(time.DateOnly)); writes != 350 {
			t.Errorf("yesterday's day row holds %d cache writes, not 350", writes)
		}
		if writes := t3.queryInt(`SELECT cache_write_tokens FROM compute_charge_total WHERE network_id = $1 AND kind = $2`, ledger.networkId, kind); writes != 357 {
			t.Errorf("the lifetime total holds %d cache writes, not 357", writes)
		}

		// the spend view's total and the statement's days read them
		err := t3.db.Tx(t3.ctx, func(tx operator.DbTx) error {
			totals, err := model.ComputeSpendTotalsInTx(t3.env, t3.ctx, tx, ledger.networkId, nil, model.ComputeSpendByNone)
			if err != nil {
				return err
			}
			if len(totals) != 1 || totals[0].Sums.Units.CacheWriteTokens != 357 || totals[0].Sums.Units.CachedTokens != 900 {
				t.Errorf("the spend view's totals: %+v", totals)
			}
			days, err := model.ComputeStatementDaysInTx(t3.env, t3.ctx, tx, ledger.networkId, nil, yesterday, 100)
			if err != nil {
				return err
			}
			statementWrites := int64(0)
			for _, day := range days {
				if day.Day.Equal(yesterday) {
					statementWrites += day.Units.CacheWriteTokens
				}
			}
			if statementWrites != 350 {
				t.Errorf("the statement's yesterday holds %d cache writes", statementWrites)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		// compute_rollup_day re-derives the closed day as booked, then catches a hand edit of its cache writes
		rollup := newComputeT3Rollup(t3, now)
		if result := rollup.pass(nil); len(result.Mismatches) != 0 {
			t.Fatalf("the booked rows differ: %+v", result.Mismatches)
		}
		t3.mustExec(`UPDATE compute_charge_day SET cache_write_tokens = cache_write_tokens + 1 WHERE network_id = $1 AND kind = $2 AND day = $3::date`,
			ledger.networkId, kind, yesterday.Format(time.DateOnly))
		result := rollup.pass(nil)
		if days := computeT3Mismatches(result, controller.ComputeRollupCheckDay); len(days) != 1 || days[0].Kind != model.ComputeChargeKindInference {
			t.Errorf("the edited cache writes as a day difference: %+v", days)
		}
		if totals := computeT3Mismatches(result, controller.ComputeRollupCheckTotal); len(totals) != 1 {
			t.Errorf("the edited cache writes as a total difference: %+v", totals)
		}
	})
}

// A pay-as-you-go block, credit before its invoice is paid, is drawn after every other lot whatever its age: a charge
// takes the subscription grant, then the purchase, then the adjustment, then the block; and the lots an overrun may
// draw arrive in the same order, a lot left out where asked.
func TestComputePaygoBlockDrawnLast(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ledger := newComputeT3Ledger(t3)
		now := time.Now().UTC()
		blockId := ledger.credit(model.ComputeLotKindPaygoBlock, computeT3Usd(5), now.Add(-4*time.Hour), nil)
		adjustmentId := ledger.credit(model.ComputeLotKindAdjustment, computeT3Usd(1), now.Add(-3*time.Hour), nil)
		purchaseId := ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(2), now.Add(-2*time.Hour), nil)
		grantId := ledger.credit(model.ComputeLotKindSubscription, computeT3Usd(1), now.Add(-time.Hour), nil)

		lotIds := func(lots []*model.ComputeLot) []server.Id {
			ids := []server.Id{}
			for _, lot := range lots {
				ids = append(ids, lot.LotId)
			}
			return ids
		}
		equal := func(a []server.Id, b []server.Id) bool {
			if len(a) != len(b) {
				return false
			}
			for i := range a {
				if a[i] != b[i] {
					return false
				}
			}
			return true
		}
		err := t3.db.Tx(t3.ctx, func(tx operator.DbTx) error {
			drawn, err := model.ComputeLotsForDrawInTx(t3.env, t3.ctx, tx, ledger.networkId, now)
			if err != nil {
				return err
			}
			if want := []server.Id{grantId, purchaseId, adjustmentId, blockId}; !equal(lotIds(drawn), want) {
				t.Errorf("a charge draws %v, want %v", lotIds(drawn), want)
			}
			overrun, err := model.ComputeOverrunLotsInTx(t3.env, t3.ctx, tx, ledger.networkId, nil)
			if err != nil {
				return err
			}
			if want := []server.Id{grantId, purchaseId, adjustmentId, blockId}; !equal(lotIds(overrun), want) {
				t.Errorf("an overrun draws %v, want %v", lotIds(overrun), want)
			}
			excluded := purchaseId
			overrun, err = model.ComputeOverrunLotsInTx(t3.env, t3.ctx, tx, ledger.networkId, &excluded)
			if err != nil {
				return err
			}
			if want := []server.Id{grantId, adjustmentId, blockId}; !equal(lotIds(overrun), want) {
				t.Errorf("an overrun past the purchase draws %v, want %v", lotIds(overrun), want)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		// a $4.50 call takes the grant's $1, the purchase's $2, the adjustment's $1 and the block's $0.50, in that order
		opKey := ledger.settledInference(computeT3Usd(4.50), now.Add(-time.Minute), model.ComputeUnits{InputTokens: 1200, OutputTokens: 300})
		if result := ledger.book(); result.BookedCount != 1 {
			t.Fatalf("the booking: %+v", result)
		}
		for index, want := range []struct {
			lotId  server.Id
			amount int64
		}{{grantId, computeT3Usd(1)}, {purchaseId, computeT3Usd(2)}, {adjustmentId, computeT3Usd(1)}, {blockId, computeT3Usd(0.50)}} {
			if amount := t3.queryInt(`SELECT amount_nano_usd FROM compute_charge_lot WHERE charge_id = $1 AND lot_id = $2`, opKey, want.lotId); amount != want.amount {
				t.Errorf("draw %d took %d, want %d", index, amount, want.amount)
			}
			if drawIndex := t3.queryInt(`SELECT draw_index FROM compute_charge_lot WHERE charge_id = $1 AND lot_id = $2`, opKey, want.lotId); drawIndex != int64(index) {
				t.Errorf("the lot of draw %d is drawn at %d", index, drawIndex)
			}
		}
		if remaining := t3.queryInt(`SELECT remaining_nano_usd FROM compute_lot WHERE lot_id = $1`, blockId); remaining != computeT3Usd(4.50) {
			t.Errorf("the block keeps %d", remaining)
		}
	})
}
