//go:build sidecar_pending

package computet3

// What a plan stores with us without credit (server's model/network_storage_included.go; owner decision 1341) through
// the hour's charge, its booking and the retention reserve, on the private stack's PostgreSQL and Redis: only what lies
// above the amount is charged and set aside, a network at it has its reserve back, and one with no credit at all is
// refused nothing until it stores more.

import (
	"testing"
	"time"

	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	servermodel "github.com/urnetwork/server/model"
)

func TestComputeStorageIncludedIsNeitherChargedNorReserved(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		const included = 10 * computeT3Gb
		t.Cleanup(servermodel.Testing_SetNetworkStorageIncluded(included, 256<<20))
		dana := newComputeT3Ledger(t3)
		dana.credit(model.ComputeLotKindPurchase, computeT3Usd(5), time.Now().Add(-72*time.Hour), nil)
		dana.rebuildFromLedger()
		dana.hosted(included, model.ComputeTierStateActive)
		settings := dana.settings
		clocked := newComputeT3Clocked(t3, time.Now().UTC())
		run := func() *controller.ComputeStorageChargeResult {
			t.Helper()
			result, err := controller.ComputeStorageCharge(clocked.env, t3.ctx, settings, computeT3StorageSampler{})
			if err != nil {
				t.Fatal(err)
			}
			return result
		}

		// the amount itself: no charge, no reserve
		if result := run(); result.SampledCount != 0 || result.WrittenCount != 0 {
			t.Fatalf("at the amount: %+v", result)
		}
		if count := t3.queryInt(`SELECT count(*) FROM compute_reserve WHERE network_id = $1`, dana.networkId); count != 0 {
			t.Errorf("%d reserves at the amount", count)
		}

		// 2 GB more: those alone are charged and set aside
		dana.stored(included + 2*computeT3Gb)
		result := run()
		if hour := controller.ComputeStorageHourNanoUsd(settings, 2*computeT3Gb); result.SampledCount != 1 || result.WrittenCount != 1 || result.AmountNanoUsd != hour {
			t.Fatalf("2 GB above: %+v, want %d", result, hour)
		}
		if booked := dana.book(); booked.BookedCount != 1 {
			t.Fatalf("the booking: %+v", booked)
		}
		settled := computeT3Usd(5) - result.AmountNanoUsd
		if account := dana.account(); account.SettledNanoUsd != settled {
			t.Errorf("settled %d, want %d", account.SettledNanoUsd, settled)
		}
		target := settings.StorageRetentionTargetNanoUsd(2 * computeT3Gb)
		if reserve := dana.storageReserve(); reserve.AmountNanoUsd != target || reserve.HeldBytes == nil || *reserve.HeldBytes != 2*computeT3Gb {
			t.Errorf("the reserve: %+v, want %d for 2 GB", reserve, target)
		}

		// back at the amount: the next run returns the reserve, and charges nothing more
		dana.stored(included)
		clocked.clock.Advance(time.Hour)
		if result := run(); result.SampledCount != 0 || result.WrittenCount != 0 || result.ReleasedCount != 1 || result.ReturnedNanoUsd != target {
			t.Errorf("back at the amount: %+v, want %d returned", result, target)
		}
		if balance := dana.balance(); balance.BalanceNanoUsd != settled {
			t.Errorf("the balance %d, want %d", balance.BalanceNanoUsd, settled)
		}

		// no credit and no account at all, as a new plan has none
		sam := newComputeT3Ledger(t3)
		for _, c := range []struct {
			stored  int64
			refused bool
		}{{1, false}, {included, false}, {included + 1, true}} {
			if c.stored == 1 {
				sam.hosted(c.stored, model.ComputeTierStateActive)
			} else {
				sam.stored(c.stored)
			}
			if _, _, _, _, found := sam.storageRefusal(); found != c.refused {
				t.Errorf("%d bytes without credit: refused %t, want %t", c.stored, found, c.refused)
			}
		}
	})
}
