//go:build sidecar_pending

package computet3

// Entry 23's storage retention reserve on the private stack's PostgreSQL and Redis (DESIGN-SECOND-PASS.md §48.11's "The
// retention reserve", §48.17's compute_reserve kind 2, D-TIER-28 to D-TIER-33; TIER-23 to TIER-27;
// tier-storage-retention-reserve): compute_settle's booking of each storage hour draws the network's reserve and resets
// it to the held bytes × 0.05 a GB-month × 720 ÷ 730, the difference moving from or to the balance; the projection,
// the balance route and the states leave it out; an unfunded reserve puts the network on evs's over-limit list with
// the compute balance's refusal, which a purchase lifts at the next reread; a network the hourly sample no longer names has its
// reserve returned; and a balance spent to nothing pays its storage hours from the reserve, never going below zero.

import (
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	servermodel "github.com/urnetwork/server/model"
)

const computeT3Gb = int64(1_000_000_000)

// The network's storage hour at hour for bytes, written as compute_storage writes it and booked.
func (self *computeT3Ledger) storageHour(hour time.Time, bytes int64) {
	self.t3.t.Helper()
	answer, err := controller.ComputeWriteStorageHour(self.t3.env, self.t3.ctx, self.settings, &controller.ComputeStorageHourRequest{
		NetworkId: self.networkId, StoredByteCount: bytes, At: hour,
	})
	if err != nil || !answer.Written {
		self.t3.t.Fatalf("the storage hour at %v: %+v, %v", hour, answer, err)
	}
	if booked := self.book(); booked.BookedCount != 1 {
		self.t3.t.Fatalf("the storage hour's booking: %+v", booked)
	}
}

// The network's storage reserve.
func (self *computeT3Ledger) storageReserve() *model.ComputeReserve {
	self.t3.t.Helper()
	var reserve *model.ComputeReserve
	err := self.t3.db.Tx(self.t3.ctx, func(tx operator.DbTx) error {
		var err error
		reserve, err = model.ComputeStorageReserveInTx(self.t3.env, self.t3.ctx, tx, self.networkId)
		return err
	})
	if err != nil || reserve == nil {
		self.t3.t.Fatalf("the storage reserve: %+v, %v", reserve, err)
	}
	return reserve
}

// The network's balance as the route answers it.
func (self *computeT3Ledger) balance() *controller.ComputeBalanceState {
	self.t3.t.Helper()
	balance, err := controller.ComputeBalanceOf(self.t3.env, self.t3.ctx, self.settings, self.networkId)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return balance
}

// The over-limit list's storage refusal of the network, nil where it names none.
func (self *computeT3Ledger) storageRefusal() (limitKey string, limit int64, used int64, upgrade bool, found bool) {
	self.t3.t.Helper()
	overLimit, err := servermodel.GetQuotaOverLimit(self.t3.ctx)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	for networkId, refusal := range overLimit.StorageNetworkIdRefusals {
		if server.Id(networkId) == self.networkId {
			return refusal.LimitKey, refusal.Limit, refusal.Used, refusal.Upgrade, true
		}
	}
	return "", 0, 0, false, false
}

// Hours that ended, from the earliest: the storage hours a test books in order.
func computeT3StorageHours(count int) []time.Time {
	start := time.Now().UTC().Truncate(time.Hour).Add(-time.Duration(count+1) * time.Hour)
	hours := []time.Time{}
	for i := 0; i < count; i += 1 {
		hours = append(hours, start.Add(time.Duration(i)*time.Hour))
	}
	return hours
}

// Each hour the reserve holds the held bytes' 30 days: 4.93 credits for 100 GB, set aside from the balance at the first
// hour and left out of available, the projection and the balance the states read; the next hour's charge draws it and
// the recompute refills it; 40 GB more sets 1.97 credits more aside; 30 GB gone returns 1.48 to the balance (TIER-23,
// TIER-24).
func TestComputeStorageReserveHoldsTheRetentionHourly(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		dana := newComputeT3Ledger(t3)
		dana.credit(model.ComputeLotKindPurchase, computeT3Usd(20), time.Now().Add(-72*time.Hour), nil)
		dana.rebuildFromLedger()
		settings := dana.settings
		hours := computeT3StorageHours(4)
		target := func(bytes int64) int64 { return settings.StorageRetentionTargetNanoUsd(bytes) }
		hour := func(bytes int64) int64 { return controller.ComputeStorageHourNanoUsd(settings, bytes) }

		// 1. the first hour sets the reserve aside; the hour itself drew the purchase
		dana.storageHour(hours[0], 100*computeT3Gb)
		reserve := dana.storageReserve()
		if reserve.AmountNanoUsd != target(100*computeT3Gb) || reserve.AmountNanoUsd != 4_931_506_850 || *reserve.TargetNanoUsd != reserve.AmountNanoUsd ||
			*reserve.HeldBytes != 100*computeT3Gb || reserve.DrawnNanoUsd != 0 || reserve.Source != model.ComputeReserveSourceHourlyRecompute ||
			reserve.EnclaveId != nil || reserve.PeriodEnd != nil || reserve.EndTime != nil {
			t.Fatalf("the first hour's reserve: %+v", reserve)
		}
		settled := computeT3Usd(20) - hour(100*computeT3Gb)
		if account := dana.account(); account.SettledNanoUsd != settled {
			t.Errorf("settled %d, want %d: the reserve is set aside, not spent", account.SettledNanoUsd, settled)
		}
		balance := dana.balance()
		if balance.BalanceNanoUsd != settled-reserve.AmountNanoUsd || balance.AvailableNanoUsd != balance.BalanceNanoUsd ||
			balance.StorageReserve == nil || balance.StorageReserve.AmountNanoUsd != reserve.AmountNanoUsd || !balance.StorageReserve.Funded ||
			balance.StorageReserve.HeldBytes != 100*computeT3Gb {
			t.Errorf("the balance route: %+v, %+v", balance, balance.StorageReserve)
		}
		if projection := dana.read(); projection.SettledNanoUsd != settled-reserve.AmountNanoUsd {
			t.Errorf("the projection's settled %d, want %d", projection.SettledNanoUsd, settled-reserve.AmountNanoUsd)
		}

		// 2. the next hour draws the reserve, and the recompute refills it from the balance
		dana.storageHour(hours[1], 100*computeT3Gb)
		reserve = dana.storageReserve()
		settled -= hour(100 * computeT3Gb)
		if reserve.AmountNanoUsd != target(100*computeT3Gb) || reserve.DrawnNanoUsd != hour(100*computeT3Gb) || reserve.ReturnedNanoUsd != nil {
			t.Errorf("the second hour's reserve: %+v", reserve)
		}
		if balance := dana.balance(); balance.BalanceNanoUsd != settled-target(100*computeT3Gb) {
			t.Errorf("after the second hour the balance is %d, want %d", balance.BalanceNanoUsd, settled-target(100*computeT3Gb))
		}
		// the hour's lots paid all of it: nothing absorbed, nothing owed
		hourKey, _, err := controller.ComputeOpKeyForStorageHour(settings, dana.networkId, hours[1])
		if err != nil {
			t.Fatal(err)
		}
		if drawn := t3.queryInt(`SELECT coalesce(sum(amount_nano_usd), 0)::bigint FROM compute_charge_lot WHERE charge_id = $1`, hourKey); drawn != hour(100*computeT3Gb) {
			t.Errorf("the second hour's lots drew %d", drawn)
		}
		if absorbed := t3.queryInt(`SELECT coalesce(sum(absorbed_nano_usd), 0)::bigint FROM compute_charge WHERE network_id = $1`, dana.networkId); absorbed != 0 {
			t.Errorf("absorbed %d", absorbed)
		}

		// 3. 40 GB more
		dana.storageHour(hours[2], 140*computeT3Gb)
		reserve = dana.storageReserve()
		settled -= hour(140 * computeT3Gb)
		if reserve.AmountNanoUsd != target(140*computeT3Gb) || reserve.AmountNanoUsd/10_000_000 != 690 {
			t.Errorf("140 GB's reserve: %+v", reserve)
		}
		if balance := dana.balance(); balance.BalanceNanoUsd != settled-target(140*computeT3Gb) {
			t.Errorf("after 40 GB more the balance is %d", balance.BalanceNanoUsd)
		}

		// 4. 30 GB gone returns 1.48 credits
		dana.storageHour(hours[3], 110*computeT3Gb)
		reserve = dana.storageReserve()
		settled -= hour(110 * computeT3Gb)
		returned := target(140*computeT3Gb) - hour(110*computeT3Gb) - target(110*computeT3Gb)
		if reserve.AmountNanoUsd != target(110*computeT3Gb) || reserve.ReturnedNanoUsd == nil || *reserve.ReturnedNanoUsd != returned {
			t.Errorf("110 GB's reserve: %+v, want %d returned", reserve, returned)
		}
		if balance := dana.balance(); balance.BalanceNanoUsd != settled-target(110*computeT3Gb) {
			t.Errorf("after 30 GB gone the balance is %d", balance.BalanceNanoUsd)
		}
		if projection := dana.read(); projection.SettledNanoUsd != settled-target(110*computeT3Gb) {
			t.Errorf("the projection's settled %d", projection.SettledNanoUsd)
		}
		// one storage reserve for the network, however many hours
		if count := t3.queryInt(`SELECT count(*) FROM compute_reserve WHERE network_id = $1`, dana.networkId); count != 1 {
			t.Errorf("%d reserves", count)
		}
		if _, _, _, _, found := dana.storageRefusal(); found {
			t.Error("a funded reserve put the network on the over-limit list")
		}
	})
}

// A balance that can't fund the reserve's growth leaves it as it was and puts the network on evs's over-limit list
// with the compute balance's refusal, before the hour that finds it unfunded as after it; a purchase takes it off the
// list at once, and funds the reserve at the next hour (TIER-27).
func TestComputeStorageReserveUnfundedJoinsTheOverLimitList(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		t3.noStorageIncluded()
		dana := newComputeT3Ledger(t3)
		dana.credit(model.ComputeLotKindPurchase, computeT3Usd(2), time.Now().Add(-72*time.Hour), nil)
		dana.rebuildFromLedger()
		dana.hosted(30*computeT3Gb, model.ComputeTierStateActive)
		settings := dana.settings
		hours := computeT3StorageHours(3)

		dana.storageHour(hours[0], 30*computeT3Gb)
		if reserve := dana.storageReserve(); reserve.AmountNanoUsd != settings.StorageRetentionTargetNanoUsd(30*computeT3Gb) {
			t.Fatalf("30 GB's reserve: %+v", reserve)
		}
		// her agents spend the balance down to about 0.40
		spend := dana.balance().BalanceNanoUsd - computeT3Usd(0.40)
		dana.settledRow(model.ComputeChargeKindInference, spend, time.Now().Add(-time.Minute).Truncate(time.Minute))
		if booked := dana.book(); booked.BookedCount != 1 {
			t.Fatalf("the calls' booking: %+v", booked)
		}
		if _, _, _, _, found := dana.storageRefusal(); found {
			t.Error("a funded reserve put the network on the over-limit list")
		}

		// 30 GB more is past what her balance funds, and no hour has counted it yet
		dana.stored(60 * computeT3Gb)
		if limitKey, limit, used, upgrade, found := dana.storageRefusal(); !found || limitKey != servermodel.QuotaLimitKeyComputeBalance ||
			limit != settings.StorageRetentionTargetNanoUsd(60*computeT3Gb) || used != dana.storageReserve().AmountNanoUsd || !upgrade {
			t.Errorf("before the hour: %v %q %d %d %v", found, limitKey, limit, used, upgrade)
		}
		dana.storageHour(hours[1], 60*computeT3Gb)
		reserve := dana.storageReserve()
		// the reserve keeps what it has: the balance pays the hour, and nothing toward the growth
		held, hour := settings.StorageRetentionTargetNanoUsd(30*computeT3Gb), controller.ComputeStorageHourNanoUsd(settings, 60*computeT3Gb)
		if reserve.AmountNanoUsd != held || *reserve.TargetNanoUsd != settings.StorageRetentionTargetNanoUsd(60*computeT3Gb) {
			t.Fatalf("the unfunded reserve: %+v, want %d held", reserve, held)
		}
		balance := dana.balance()
		if balance.StorageReserve == nil || balance.StorageReserve.Funded || balance.BalanceNanoUsd != computeT3Usd(0.40)-hour {
			t.Errorf("the balance route: %+v, %+v", balance, balance.StorageReserve)
		}
		limitKey, limit, used, upgrade, found := dana.storageRefusal()
		if !found || limitKey != servermodel.QuotaLimitKeyComputeBalance || limit != *reserve.TargetNanoUsd || used != reserve.AmountNanoUsd || !upgrade {
			t.Errorf("the over-limit list: %v %q %d %d %v", found, limitKey, limit, used, upgrade)
		}

		// a $5 purchase lifts the refusal at the next reread, and funds the reserve at the next hour
		dana.credit(model.ComputeLotKindPurchase, computeT3Usd(5), time.Now(), nil)
		if _, _, _, _, found := dana.storageRefusal(); found {
			t.Error("the purchase left the network on the over-limit list")
		}
		dana.storageHour(hours[2], 60*computeT3Gb)
		if reserve := dana.storageReserve(); reserve.AmountNanoUsd != settings.StorageRetentionTargetNanoUsd(60*computeT3Gb) {
			t.Errorf("after the purchase: %+v", reserve)
		}
		if _, _, _, _, found := dana.storageRefusal(); found {
			t.Error("the funded network stayed on the over-limit list")
		}
	})
}

// A balance spent to nothing pays each storage hour from the reserve: the balance stays at zero, never below, every
// hour's lots pay it, and the network is on the over-limit list; once the store no longer holds bytes and leaves the
// sample, the run returns what is left to the balance (TIER-25, TIER-26).
func TestComputeStorageReservePaysTheHoursThenReturnsTheRest(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		t3.noStorageIncluded()
		acme := newComputeT3Ledger(t3)
		acme.credit(model.ComputeLotKindSubscription, computeT3Usd(15), time.Now().Add(-72*time.Hour), nil)
		acme.rebuildFromLedger()
		acme.hosted(200*computeT3Gb, model.ComputeTierStateActive)
		settings := acme.settings
		hours := computeT3StorageHours(3)

		acme.storageHour(hours[0], 200*computeT3Gb)
		// spends the balance to nothing
		acme.settledRow(model.ComputeChargeKindInference, acme.balance().BalanceNanoUsd, time.Now().Add(-time.Minute).Truncate(time.Minute))
		acme.book()
		if balance := acme.balance(); balance.BalanceNanoUsd != 0 {
			t.Fatalf("the balance spent: %d", balance.BalanceNanoUsd)
		}
		reserved := acme.storageReserve().AmountNanoUsd
		hour := controller.ComputeStorageHourNanoUsd(settings, 200*computeT3Gb)
		for i, at := range hours[1:3] {
			acme.storageHour(at, 200*computeT3Gb)
			reserve := acme.storageReserve()
			if reserve.AmountNanoUsd != reserved-int64(i+1)*hour {
				t.Errorf("hour %d: the reserve holds %d", i, reserve.AmountNanoUsd)
			}
			if balance := acme.balance(); balance.BalanceNanoUsd != 0 {
				t.Errorf("hour %d: the balance is %d", i, balance.BalanceNanoUsd)
			}
			if _, _, _, _, found := acme.storageRefusal(); !found {
				t.Errorf("hour %d: not on the over-limit list", i)
			}
		}
		if owed := t3.queryInt(`SELECT count(*) FROM compute_lot WHERE network_id = $1 AND remaining_nano_usd < 0`, acme.networkId); owed != 0 {
			t.Errorf("%d lots below zero", owed)
		}
		if settled := acme.account().SettledNanoUsd; settled != acme.storageReserve().AmountNanoUsd {
			t.Errorf("settled %d, the reserve %d: the lots pay every hour", settled, acme.storageReserve().AmountNanoUsd)
		}

		// the store deleted: the sample no longer names the network, and the run returns the rest
		t3.mustExec(`UPDATE network_quota_state SET stored_byte_count = 0 WHERE network_id = $1`, acme.networkId)
		left := acme.storageReserve().AmountNanoUsd
		result, err := controller.ComputeStorageCharge(t3.env, t3.ctx, settings, computeT3StorageSampler{})
		if err != nil {
			t.Fatal(err)
		}
		if result.SampledCount != 0 || result.ReleasedCount != 1 || result.ReturnedNanoUsd != left {
			t.Errorf("the run: %+v, want %d returned", result, left)
		}
		reserve := acme.storageReserve()
		if reserve.AmountNanoUsd != 0 || *reserve.TargetNanoUsd != 0 || *reserve.HeldBytes != 0 || reserve.ReturnedNanoUsd == nil || *reserve.ReturnedNanoUsd != left {
			t.Errorf("the released reserve: %+v", reserve)
		}
		if balance := acme.balance(); balance.BalanceNanoUsd != left || !balance.StorageReserve.Funded {
			t.Errorf("after the release: %+v", balance)
		}
		if projection := acme.read(); projection.SettledNanoUsd != left {
			t.Errorf("the projection's settled %d after the release", projection.SettledNanoUsd)
		}
		if _, _, _, _, found := acme.storageRefusal(); found {
			t.Error("a released network stayed on the over-limit list")
		}
		// a second run finds nothing more to release
		again, err := controller.ComputeStorageCharge(t3.env, t3.ctx, settings, computeT3StorageSampler{})
		if err != nil || again.ReleasedCount != 0 {
			t.Errorf("a second run: %+v, %v", again, err)
		}
	})
}

// The hour that spends the balance to nothing takes its shortfall from the reserve, so the reserve ends within the last
// hour before the deletion: that hour is charged what is left, the next one nothing, and the balance never goes below
// zero (TIER-25).
func TestComputeStorageHourOfASuspendedStoreChargesNoMoreThanItHolds(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		acme := newComputeT3Ledger(t3)
		settings := acme.settings
		settings.StorageRetentionTime = 2 * settings.StorageChargeInterval
		bytes := 200 * computeT3Gb
		hour := controller.ComputeStorageHourNanoUsd(settings, bytes)
		acme.credit(model.ComputeLotKindSubscription, computeT3Usd(15), time.Now().Add(-72*time.Hour), nil)
		acme.rebuildFromLedger()
		acme.hosted(bytes, model.ComputeTierStateActive)
		hours := computeT3StorageHours(5)

		acme.storageHour(hours[0], bytes)
		// leaves the balance a third of the next hour
		acme.settledRow(model.ComputeChargeKindInference, acme.balance().BalanceNanoUsd-hour/3, time.Now().Add(-time.Minute).Truncate(time.Minute))
		acme.book()
		held := acme.storageReserve().AmountNanoUsd + hour/3
		check := func(at int, charged int64) {
			t.Helper()
			held -= charged
			if reserve, balance := acme.storageReserve(), acme.balance(); reserve.AmountNanoUsd != held || balance.BalanceNanoUsd != 0 {
				t.Fatalf("hour %d: the reserve holds %d and the balance %d, want %d and 0", at, reserve.AmountNanoUsd, balance.BalanceNanoUsd, held)
			}
		}
		acme.storageHour(hours[1], bytes)
		check(1, hour)
		if change, err := controller.ComputeSuspendEvaluate(t3.env, t3.ctx, settings, acme.networkId); err != nil || change.To != model.ComputeAccountStateSuspended {
			t.Fatalf("the spent account: %+v, %v", change, err)
		}
		acme.storageHour(hours[2], bytes)
		check(2, hour)
		if held <= 0 || hour <= held {
			t.Fatalf("the reserve holds %d before the last hour of %d", held, hour)
		}
		acme.storageHour(hours[3], bytes)
		check(3, held)
		answer, err := controller.ComputeWriteStorageHour(t3.env, t3.ctx, settings, &controller.ComputeStorageHourRequest{
			NetworkId: acme.networkId, StoredByteCount: bytes, At: hours[4],
		})
		if err != nil || answer.Written {
			t.Errorf("an hour with nothing left to pay it: %+v, %v", answer, err)
		}
		if owed := t3.queryInt(`SELECT count(*) FROM compute_lot WHERE network_id = $1 AND remaining_nano_usd < 0`, acme.networkId); owed != 0 {
			t.Errorf("%d lots below zero", owed)
		}
		if absorbed := t3.queryInt(`SELECT coalesce(sum(absorbed_nano_usd), 0)::bigint FROM compute_charge WHERE network_id = $1`, acme.networkId); absorbed != 0 {
			t.Errorf("absorbed %d", absorbed)
		}
	})
}
