//go:build sidecar_pending

package model

// Entry 23's storage charge on the hosted store's side (DESIGN-SECOND-PASS.md §48.11, Q-TIER-22, Q-TIER-23;
// tier-storage-charge), under -tags sidecar_pending through .stack/server-test.sh, since network_quota_state is MG2's
// and compute_tier and compute_account MG-C1's: the hourly sample names each network whose hosted storage is on
// credits and holds bytes, page by page in network order; and a suspended compute account makes such a network's
// hosted store read-only through the over-limit list's storage map, whatever enforce_sidecar_limits says, until a
// top-up lifts the suspension. No plan includes storage here, so every byte is paid from the credit; what a plan
// includes is network_storage_included_test.go's.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// A network's quota state holding storedByteCount, written as the nightly count writes it, with no limit read.
func testingStorageChargeStored(ctx context.Context, networkId server.Id, storedByteCount int64) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_quota_state (network_id, stored_byte_count, storage_over)
				VALUES ($1, $2, false)
				ON CONFLICT (network_id) DO UPDATE SET stored_byte_count = EXCLUDED.stored_byte_count
			`,
			networkId,
			storedByteCount,
		))
	})
}

// A network's compute tier in state, its period this month.
func testingStorageChargeTier(ctx context.Context, networkId server.Id, state sidecarmodel.ComputeTierState) {
	now := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $5)
			`,
			networkId,
			int16(sidecarmodel.ComputeTierLevelMini),
			int16(sidecarmodel.ComputeMarketStripe),
			"sub_synthetic_"+networkId.String(),
			now,
			now.Add(30*24*time.Hour),
			int16(state),
		))
	})
}

// A network's compute account in state.
func testingStorageChargeAccount(ctx context.Context, networkId server.Id, state sidecarmodel.ComputeAccountState) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO compute_account (network_id, settled_nano_usd, state, negative_floor_nano_usd, version, update_time)
				VALUES ($1, 0, $2, 0, 1, now())
				ON CONFLICT (network_id) DO UPDATE SET state = EXCLUDED.state, version = compute_account.version + 1
			`,
			networkId,
			int16(state),
		))
	})
}

// The settled balance of a network's compute account.
func testingStorageChargeSettled(ctx context.Context, networkId server.Id, settledNanoUsd int64) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE compute_account SET settled_nano_usd = $2, version = version + 1 WHERE network_id = $1`,
			networkId,
			settledNanoUsd,
		))
	})
}

// The sample names every network on a compute tier and holding hosted bytes, with its stored count, in network order a
// page at a time: a tier in any state, its ended one's kept copies too (§48.11's "A fall from a paid plan", Q-TIER-36);
// a network on no tier, Pro's among them, or holding nothing is left out.
func TestNetworkStorageChargeSampleNamesTheNetworksOnCredits(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Cleanup(Testing_SetNetworkStorageIncluded(0, 0))
		want := map[server.Id]int64{}
		for state, storedByteCount := range map[sidecarmodel.ComputeTierState]int64{
			sidecarmodel.ComputeTierStateActive: 120_000_000_000,
			sidecarmodel.ComputeTierStateRetry:  1,
			sidecarmodel.ComputeTierStateEnding: 50_000_000_000,
		} {
			networkId := server.NewId()
			testingStorageChargeTier(ctx, networkId, state)
			testingStorageChargeStored(ctx, networkId, storedByteCount)
			want[networkId] = storedByteCount
		}
		ended := server.NewId()
		testingStorageChargeTier(ctx, ended, sidecarmodel.ComputeTierStateEnded)
		testingStorageChargeStored(ctx, ended, 70_000_000_000)
		want[ended] = 70_000_000_000
		// Pro keeps no hosted quota (tier-storage-plan-rules): bytes it held before entry 23 are not on credits
		pro := server.NewId()
		testingStorageChargeStored(ctx, pro, 300_000_000_000)
		empty := server.NewId()
		testingStorageChargeTier(ctx, empty, sidecarmodel.ComputeTierStateActive)
		testingStorageChargeStored(ctx, empty, 0)

		got := map[server.Id]int64{}
		var after *server.Id
		pages := 0
		for {
			page, err := NetworkStorageChargeSampleNetworks(ctx, after, 2)
			connect.AssertEqual(t, err, nil)
			pages += 1
			for _, sample := range page {
				if after != nil && sample.NetworkId.Cmp(*after) <= 0 {
					t.Fatalf("the sample is out of network order at %s", sample.NetworkId)
				}
				networkId := sample.NetworkId
				after = &networkId
				got[sample.NetworkId] = sample.StoredByteCount
			}
			if len(page) < 2 {
				break
			}
		}
		connect.AssertEqual(t, pages, 3)
		connect.AssertEqual(t, got, want)
		_, err := NetworkStorageChargeSampleNetworks(ctx, nil, 0)
		connect.AssertEqual(t, err != nil, true)
	})
}

// A suspended compute account makes its network's hosted store read-only: the storage map names it, at the limit and
// lifted by a payment, while limits ship dark too, and so it names copies kept after a fall from the compute plan, which
// no 90-day or 30-day keep holds (Q-TIER-22's path at suspension; TIER-25); a suspended network on no tier, or with
// nothing hosted, is not named; and the account's top-up out of suspension takes it off the list.
func TestSuspendedComputeAccountMakesTheHostedStoreReadOnly(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Cleanup(Testing_SetNetworkStorageIncluded(0, 0))
		suspended := server.NewId()
		testingStorageChargeTier(ctx, suspended, sidecarmodel.ComputeTierStateActive)
		testingStorageChargeStored(ctx, suspended, 120_000_000_000)
		testingStorageChargeAccount(ctx, suspended, sidecarmodel.ComputeAccountStateSuspended)
		noTier := server.NewId()
		testingStorageChargeStored(ctx, noTier, 120_000_000_000)
		testingStorageChargeAccount(ctx, noTier, sidecarmodel.ComputeAccountStateSuspended)
		nothingHosted := server.NewId()
		testingStorageChargeTier(ctx, nothingHosted, sidecarmodel.ComputeTierStateActive)
		testingStorageChargeStored(ctx, nothingHosted, 0)
		testingStorageChargeAccount(ctx, nothingHosted, sidecarmodel.ComputeAccountStateSuspended)
		kept := server.NewId()
		testingStorageChargeTier(ctx, kept, sidecarmodel.ComputeTierStateEnded)
		testingStorageChargeStored(ctx, kept, 40_000_000_000)
		testingStorageChargeAccount(ctx, kept, sidecarmodel.ComputeAccountStateSuspended)
		inGrace := server.NewId()
		testingStorageChargeTier(ctx, inGrace, sidecarmodel.ComputeTierStateActive)
		testingStorageChargeStored(ctx, inGrace, 120_000_000_000)
		testingStorageChargeAccount(ctx, inGrace, sidecarmodel.ComputeAccountStateGrace)
		// its credit pays for what it stores, 5.92 credits for 120 GB
		testingStorageChargeSettled(ctx, inGrace, 10_000_000_000)

		for _, enforced := range []bool{false, true} {
			restore := Testing_SetEnforceSidecarLimits(enforced)
			overLimit := testingOverLimit(t, ctx)
			restore()
			refusal := overLimit.StorageNetworkIdRefusals[connect.Id(suspended)]
			if refusal == nil {
				t.Fatalf("enforced %t: the suspended network's store is writable", enforced)
			}
			connect.AssertEqual(t, *refusal, sidecar.QuotaRefusal{LimitKey: "storage", Limit: 120_000_000_000, Used: 120_000_000_000, Upgrade: true})
			keptRefusal := overLimit.StorageNetworkIdRefusals[connect.Id(kept)]
			if keptRefusal == nil {
				t.Fatalf("enforced %t: the kept copies of a suspended account are writable", enforced)
			}
			connect.AssertEqual(t, *keptRefusal, sidecar.QuotaRefusal{LimitKey: "storage", Limit: 40_000_000_000, Used: 40_000_000_000, Upgrade: true})
			for _, networkId := range []server.Id{noTier, nothingHosted, inGrace} {
				_, ok := overLimit.StorageNetworkIdRefusals[connect.Id(networkId)]
				connect.AssertEqual(t, ok, false)
			}
			// read-only, not spent: reads, exports and deletes still pass at evs
			_, spent := overLimit.SpentNetworkIdRefusals[connect.Id(suspended)]
			connect.AssertEqual(t, spent, false)
		}

		// a top-up lifts the suspension, and the store is writable again; nothing was deleted
		testingStorageChargeAccount(ctx, suspended, sidecarmodel.ComputeAccountStateActive)
		testingStorageChargeSettled(ctx, suspended, 10_000_000_000)
		overLimit := testingOverLimit(t, ctx)
		_, ok := overLimit.StorageNetworkIdRefusals[connect.Id(suspended)]
		connect.AssertEqual(t, ok, false)
		connect.AssertEqual(t, testingNetworkQuotaState(t, ctx, suspended).StoredByteCount, int64(120_000_000_000))
		_, ok = overLimit.StorageNetworkIdRefusals[connect.Id(kept)]
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, testingNetworkQuotaState(t, ctx, kept).StoredByteCount, int64(40_000_000_000))
	})
}
