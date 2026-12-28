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

	"github.com/urnetwork/connect"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	servermodel "github.com/urnetwork/server/model"
	"github.com/urnetwork/server/quotahost"
)

// server's hourly sample, as taskworker installs it.
type computeT3StorageSampler struct{}

// Read the same page of network totals the worker passes to the broker.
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

// Has no plan include storage, so every byte is paid from the credit: what these tests count. What a plan includes is
// compute_storage_included_t3_test.go's.
func (self *computeT3) noStorageIncluded() {
	self.t.Helper()
	self.t.Cleanup(servermodel.Testing_SetNetworkStorageIncluded(0, 0))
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
		t3.noStorageIncluded()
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
		// Settle both networks in one shard, independent of the ids the fixture minted.
		settings.SettleShardCount = 1
		clocked := newComputeT3Clocked(t3, time.Now().UTC())
		amount := controller.ComputeStorageHourNanoUsd(settings, 120_000_000_000)
		if amount != 8_219_179 {
			t.Fatalf("120 GB's hour: %d nano-USD", amount)
		}
		keptAmount := controller.ComputeStorageHourNanoUsd(settings, 70_000_000_000)

		result, err := controller.ComputeStorageCharge(clocked.env, t3.ctx, settings, computeT3StorageSampler{})
		if err != nil {
			t.Fatal(err)
		}
		if result.SampledCount != 2 || result.WrittenCount != 2 || result.AmountNanoUsd != amount+keptAmount {
			t.Fatalf("the first run: %+v", result)
		}
		// a second run in the hour meets the hour's row and charges nothing more
		again, err := controller.ComputeStorageCharge(clocked.env, t3.ctx, settings, computeT3StorageSampler{})
		if err != nil {
			t.Fatal(err)
		}
		if again.SampledCount != 2 || again.WrittenCount != 0 || !again.HourStart.Equal(result.HourStart) {
			t.Fatalf("the second run: %+v", again)
		}
		if booked := dana.book(); booked.AppliedCount != 2 || booked.BookedCount != 2 || booked.NetworkCount != 2 {
			t.Fatalf("the active and ended tiers' bookings: %+v", booked)
		}
		if booked := dana.book(); booked.AppliedCount != 0 || booked.BookedCount != 0 || booked.NetworkCount != 0 {
			t.Fatalf("the repeated settlement: %+v", booked)
		}
		if settled := kept.account().SettledNanoUsd; settled != computeT3Usd(5)-keptAmount {
			t.Errorf("the kept copies' network settled %d after the hour", settled)
		}
		keptTarget := settings.StorageRetentionTargetNanoUsd(70_000_000_000)
		if reserve := kept.storageReserve(); reserve.AmountNanoUsd != keptTarget || reserve.HeldBytes == nil || *reserve.HeldBytes != 70_000_000_000 {
			t.Errorf("the kept copies' reserve: %+v", reserve)
		}
		if settled := noTier.account().SettledNanoUsd; settled != computeT3Usd(5) {
			t.Errorf("a network on no tier settled %d after the hour", settled)
		}
		if count := t3.queryInt(`SELECT count(*) FROM compute_charge WHERE network_id = $1`, noTier.networkId); count != 0 {
			t.Errorf("a network on no tier had %d charges", count)
		}
		if count := t3.queryInt(`SELECT count(*) FROM compute_reserve WHERE network_id = $1`, noTier.networkId); count != 0 {
			t.Errorf("a network on no tier had %d reserves", count)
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

// Expiry leaves retention funded, but with no free credit a store kept after a fall is read-only.
// A purchase restores writes through the same quota gate without moving the copies.
func TestComputeStorageCreditExpirySuspendsKeptCopies(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		t3.noStorageIncluded()
		computeT3RenewRegister()
		ledger := newComputeT3Ledger(t3)
		networkId := connect.Id(ledger.networkId)
		start := computeT3Midday(time.Now().UTC().AddDate(-1, 0, -2))
		clocked := newComputeT3Clocked(t3, start)
		t3.env = clocked.env
		ledger.settings = clocked.settings
		clocked.termsAt(start.AddDate(-1, 0, 0))
		clocked.purchase(ledger.networkId, computeT3Usd(10), nil)
		expiry := clocked.settings.CreditExpireTimeAfter(start)
		clocked.clock.AdvanceTo(expiry.Add(-time.Hour))
		ledger.rebuildFromLedger()
		stored := 100 * computeT3Gb
		ledger.hosted(stored, model.ComputeTierStateEnded)
		result, err := controller.ComputeStorageCharge(clocked.env, t3.ctx, clocked.settings, computeT3StorageSampler{})
		if err != nil || result.WrittenCount != 1 || ledger.book().BookedCount != 1 {
			t.Fatalf("hourly sample before expiry: %+v, %v", result, err)
		}
		reserved := clocked.settings.StorageRetentionTargetNanoUsd(stored)
		if held := ledger.storageReserve().AmountNanoUsd; held != reserved {
			t.Fatalf("reserved %d, want %d", held, reserved)
		}

		quota, err := quotahost.NewLocalQuota(t3.ctx, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer quota.Drain(t3.ctx)
		settings := evsservice.DefaultQuotaGateSettings()
		settings.OverLimitEveryCheck = true
		gate, err := evsservice.NewQuotaGate(t3.ctx, &sidecar.ServiceHost{Quota: quota}, settings)
		if err != nil {
			t.Fatal(err)
		}
		defer gate.Close()
		payload := &evsservice.QuotaPush{NetworkId: networkId, NewSegmentCount: 1}
		clocked.clock.AdvanceTo(expiry.Add(-time.Second))
		if result := clocked.expireCredits(); result.NetworkCount != 0 || gate.CheckPush(payload) != nil || quota.Ready() != nil {
			t.Fatalf("kept copies before expiry: %+v", result)
		}
		available := ledger.balance().BalanceNanoUsd
		clocked.clock.Advance(time.Second)
		if result := clocked.expireCredits(); result.NetworkCount != 1 || result.LapsedNanoUsd != available || available <= 0 {
			t.Fatalf("lapse of %d available: %+v", available, result)
		}
		if account := ledger.account(); account.State != model.ComputeAccountStateSuspended || account.SettledNanoUsd != reserved {
			t.Fatalf("account after lapse: %+v", account)
		}
		if balance := ledger.balance(); balance.BalanceNanoUsd != 0 || balance.StorageReserve == nil ||
			!balance.StorageReserve.Funded || balance.StorageReserve.AmountNanoUsd != reserved {
			t.Fatalf("retention after lapse: %+v", balance)
		}
		want := sidecar.QuotaRefusal{LimitKey: "storage", Limit: stored, Used: stored, Upgrade: true}
		for _, refusal := range []*sidecar.QuotaRefusal{gate.CheckPush(payload), gate.CheckUpload(networkId, false, false)} {
			if refusal == nil || *refusal != want {
				t.Fatalf("payload at suspension: %+v, want %+v", refusal, want)
			}
		}
		if pace, refusal := gate.CheckRead(networkId, networkId); pace != nil || refusal != nil {
			t.Fatal("suspension restricted a read of the network's own copies")
		}
		for _, flag := range []protocol.EvsPushFlag{protocol.EvsPushFlag_EVS_PUSH_DELETE, protocol.EvsPushFlag_EVS_PUSH_ERASE} {
			if refusal := gate.CheckPush(&evsservice.QuotaPush{NetworkId: networkId, Flags: uint32(flag)}); refusal != nil {
				t.Fatalf("maintenance %v at suspension: %+v", flag, refusal)
			}
		}
		if stale, _ := quota.OverLimitStale(); stale {
			t.Fatal("quota reads during suspension went stale")
		}
		clocked.purchase(ledger.networkId, computeT3Usd(5), nil)
		if !ledger.account().State.CanPay() || gate.CheckPush(payload) != nil || gate.CheckUpload(networkId, false, false) != nil {
			t.Fatal("the purchase did not restore writes")
		}
		if bytes := t3.queryInt(`SELECT stored_byte_count FROM network_quota_state WHERE network_id = $1`, ledger.networkId); bytes != stored {
			t.Fatalf("kept bytes after top-up: %d, want %d", bytes, stored)
		}
	})
}
