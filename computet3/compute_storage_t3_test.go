//go:build sidecar_pending

package computet3

// Entry 23's storage charge on the private stack's PostgreSQL and Redis (DESIGN-SECOND-PASS.md §48.11, D-TIER-25,
// Q-TIER-23, §9.6's kind 7 row; tier-storage-charge): compute_storage's run over server's hourly sample of the hosted
// store writes the hour that ended last for each network whose hosted storage is on credits, once however often it
// runs, at its logical stored bytes × 0.05 ÷ 730 credits a GB; compute_settle books it on the balance with no budget,
// to the network's own line, and the spend view holds it as its own kind 7 line.

import (
	"context"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	servermodel "github.com/urnetwork/server/model"
)

// server's hourly sample, as taskworker installs it.
type computeT3StorageSampler struct{}

func (computeT3StorageSampler) StorageSample(ctx context.Context, after *operator.Id, limit int) ([]*controller.ComputeStorageSample, error) {
	var serverAfter *server.Id
	if after != nil {
		id := server.Id(*after)
		serverAfter = &id
	}
	page, err := servermodel.NetworkStorageChargeSampleNetworks(ctx, serverAfter, limit)
	if err != nil {
		return nil, err
	}
	samples := []*controller.ComputeStorageSample{}
	for _, sample := range page {
		samples = append(samples, &controller.ComputeStorageSample{NetworkId: operator.Id(sample.NetworkId), StoredByteCount: sample.StoredByteCount})
	}
	return samples, nil
}

// The network's hosted bytes as network_quota_state holds them, on no compute tier.
func (self *computeT3Ledger) stored(storedByteCount int64) {
	self.t3.t.Helper()
	self.t3.mustExec(`
		INSERT INTO network_quota_state (network_id, stored_byte_count, storage_over)
		VALUES ($1, $2, false)
		ON CONFLICT (network_id) DO UPDATE SET stored_byte_count = EXCLUDED.stored_byte_count
	`, self.networkId, storedByteCount)
}

// The network's hosted bytes as network_quota_state holds them, and its compute tier in state.
func (self *computeT3Ledger) hosted(storedByteCount int64, tierState model.ComputeTierState) {
	self.t3.t.Helper()
	self.stored(storedByteCount)
	now := time.Now().UTC()
	self.t3.mustExec(`
		INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $5)
	`, self.networkId, int16(model.ComputeTierLevelMini), int16(model.ComputeMarketStripe), "sub_synthetic_"+self.networkId.String(),
		now, now.AddDate(0, 1, 0), int16(tierState))
}

// The hour that ended last is charged once to each network whose hosted storage is on credits, at its stored bytes,
// on the balance and to the network's own line: a compute plan's, and the copies kept after its tier ended, which no
// 90-day or 30-day keep holds (§48.11's "A fall from a paid plan", Q-TIER-36; tier-storage-plan-rules); a network on
// no tier, Pro's included storage before entry 23 among them, is not; the spend view holds a Storage line, kind 7,
// whose one member row is the network's own.
func TestComputeStorageChargesTheHostedStoreHourly(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		dana := newComputeT3Ledger(t3)
		dana.credit(model.ComputeLotKindPurchase, computeT3Usd(5), time.Now().Add(-72*time.Hour), nil)
		dana.hosted(120_000_000_000, model.ComputeTierStateActive)
		kept := newComputeT3Ledger(t3)
		kept.credit(model.ComputeLotKindPurchase, computeT3Usd(5), time.Now().Add(-72*time.Hour), nil)
		kept.hosted(70_000_000_000, model.ComputeTierStateEnded)
		noTier := newComputeT3Ledger(t3)
		noTier.credit(model.ComputeLotKindPurchase, computeT3Usd(5), time.Now().Add(-72*time.Hour), nil)
		noTier.stored(300_000_000_000)
		settings := dana.settings
		amount := controller.ComputeStorageHourNanoUsd(settings, 120_000_000_000)
		if amount != 8_219_179 {
			t.Fatalf("120 GB's hour: %d nano-USD", amount)
		}
		keptAmount := controller.ComputeStorageHourNanoUsd(settings, 70_000_000_000)

		result, err := controller.ComputeStorageCharge(t3.env, t3.ctx, settings, computeT3StorageSampler{})
		if err != nil {
			t.Fatal(err)
		}
		if result.SampledCount != 2 || result.WrittenCount != 2 || result.AmountNanoUsd != amount+keptAmount {
			t.Fatalf("the first run: %+v", result)
		}
		// a second run in the hour meets the hour's row and charges nothing more
		again, err := controller.ComputeStorageCharge(t3.env, t3.ctx, settings, computeT3StorageSampler{})
		if err != nil {
			t.Fatal(err)
		}
		if again.SampledCount != 2 || again.WrittenCount != 0 || !again.HourStart.Equal(result.HourStart) {
			t.Fatalf("the second run: %+v", again)
		}
		if booked := dana.book(); booked.BookedCount != 1 {
			t.Fatalf("the booking: %+v", booked)
		}
		if booked := kept.book(); booked.BookedCount != 1 {
			t.Fatalf("the copies kept after the tier ended: %+v", booked)
		}
		if settled := kept.account().SettledNanoUsd; settled != computeT3Usd(5)-keptAmount {
			t.Errorf("the kept copies' network settled %d after the hour", settled)
		}
		if booked := noTier.book(); booked.BookedCount != 0 {
			t.Fatalf("a network on no tier was charged: %+v", booked)
		}

		kind := int16(model.ComputeChargeKindStorage)
		hourKey, hourStart, err := controller.ComputeOpKeyForStorageHour(settings, dana.networkId, result.HourStart)
		if err != nil {
			t.Fatal(err)
		}
		if charged := t3.queryInt(`SELECT amount_nano_usd FROM compute_charge WHERE charge_id = $1 AND kind = $2`, hourKey, kind); charged != amount {
			t.Errorf("the hour's charge: %d", charged)
		}
		if stored := t3.queryInt(`SELECT (units->>'stored_bytes')::bigint FROM compute_charge WHERE charge_id = $1`, hourKey); stored != 120_000_000_000 {
			t.Errorf("the hour's stored bytes: %d", stored)
		}
		if ownLine := t3.queryInt(`
			SELECT count(*) FROM compute_charge
			WHERE charge_id = $1 AND subject_ref = network_id AND sidecar_id = '00000000-0000-0000-0000-000000000000'::uuid AND
				member_id IS NULL AND agent_id IS NULL AND enclave_id IS NULL AND catalog_id IS NULL AND provider = 0 AND
				start_time = $2 AND end_time = $3
		`, hourKey, hourStart, hourStart.Add(time.Hour)); ownLine != 1 {
			t.Errorf("the hour's charge is not on the network's own line, timed to its hour")
		}
		// the balance paid it, drawn from the purchase; no budget line moved
		if remaining := t3.queryInt(`SELECT remaining_nano_usd FROM compute_lot WHERE network_id = $1`, dana.networkId); remaining != computeT3Usd(5)-amount {
			t.Errorf("the purchase holds %d after the hour", remaining)
		}
		if settled := dana.account().SettledNanoUsd; settled != computeT3Usd(5)-amount {
			t.Errorf("settled %d after the hour", settled)
		}
		if days := t3.queryInt(`SELECT count(*) FROM compute_charge_day WHERE network_id = $1 AND kind = $2 AND member_id IS NULL`, dana.networkId, kind); days != 1 {
			t.Errorf("%d day rows for the hour", days)
		}
		if total := t3.queryInt(`SELECT amount_nano_usd FROM compute_charge_total WHERE network_id = $1 AND kind = $2`, dana.networkId, kind); total != amount {
			t.Errorf("the lifetime total: %d", total)
		}

		// the spend view's Storage line, by member the network's own row
		err = t3.db.Tx(t3.ctx, func(tx operator.DbTx) error {
			totals, err := model.ComputeSpendTotalsInTx(t3.env, t3.ctx, tx, dana.networkId, nil, model.ComputeSpendByMember)
			if err != nil {
				return err
			}
			found := false
			for _, total := range totals {
				if total.Kind != model.ComputeChargeKindStorage {
					continue
				}
				found = true
				if total.Sums.AmountNanoUsd != amount || total.Sums.Count != 1 || total.MemberId != nil {
					t.Errorf("the Storage line: %+v", total)
				}
			}
			if !found {
				t.Errorf("no Storage line in %+v", totals)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}
