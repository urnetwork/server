//go:build sidecar_pending

package model

// storage-tiers-server (§20.7's downgrade row and grace; D-QUOTA-13; owner decision 816): Community's hosted storage is
// never over, whatever count it shows; a fall to Community's grace is on the over-limit list whatever
// enforce_sidecar_limits says, with a lapse's mail room under the paid limit it fell from; paying lifts it; QuotaLimits
// carries the kind and end; the grace pass's writers write once, compare-and-set and clear. Under -tags sidecar_pending
// through .stack/server-test.sh, since network_quota_state is MG2's.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

const testGraceDay = 24 * time.Hour

// Snapshots read afresh each call, so a test sees each write and each balance at once.
func testingGraceSettings(t testing.TB) {
	t.Helper()
	settings := DefaultNetworkDowngradeGraceSettings()
	settings.SnapshotTtl = 0
	t.Cleanup(Testing_SetNetworkDowngradeGraceSettings(settings))
	// a grace is only for a network whose hosted log the person moved home (network_log_hosted.go)
	logSettings := *GetNetworkLogLocalSettings()
	logSettings.MoveHome = true
	t.Cleanup(Testing_SetNetworkLogLocalSettings(&logSettings))
	// and only once its own store has proven that it holds everything (network_storage_home.go), here since before the move
	t.Cleanup(testingStorageHome(time.Time{}, true, nil))
}

// Has every network's storage read as home since homeTime, as not home, or not read, until the restore.
func testingStorageHome(homeTime time.Time, home bool, err error) func() {
	return Testing_SetNetworkStorageHome(func(context.Context, server.Id) (time.Time, bool, error) {
		return homeTime, home, err
	})
}

// Has the network's hosted log moved home a year ago, before every fall of these tests.
func testingLogMoved(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		Testing_SetNetworkLogMovedInTx(ctx, tx, networkId, server.NowUtc().AddDate(-1, 0, 0))
	})
}

// Starts the network's grace ending at end, of kind ("" leaves it unknown).
func testingStartGrace(t testing.TB, ctx context.Context, networkId server.Id, kind string, end time.Time) {
	t.Helper()
	testingLogMoved(t, ctx, networkId)
	server.Tx(ctx, func(tx server.PgTx) {
		connect.AssertEqual(t, StartNetworkDowngradeGraceInTx(ctx, tx, networkId, end), true)
		if kind != "" {
			set, err := SetNetworkDowngradeGraceKindInTx(ctx, tx, networkId, kind)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, set, true)
		}
	})
}

// FS-131's "neither api's stored-byte count nor evs's over-limit list ever names the network": a Community network's
// count above any limit sets no storage_over through the nightly count, the deltas, the reconcile or the downgrade
// job, with the switch on or off.
func TestCommunityStorageNeverOverLimit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{"storage": 1000})()
		for _, enforced := range []bool{true, false} {
			restore := Testing_SetEnforceSidecarLimits(enforced)
			networkId := testingSidecarLimitNetwork(t, ctx)
			connect.AssertEqual(t, NetworkTierOfFresh(ctx, networkId), NetworkTierFree)
			connect.AssertEqual(t, NetworkStorageLimitByteCount(ctx, networkId), int64(proSidecarLimitNone))

			// the nightly count
			connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, 5000), nil)
			connect.AssertEqual(t, testingNetworkQuotaState(t, ctx, networkId).StorageOver, false)
			// a delta
			testingApplyStoredByteDelta(t, ctx, networkId, 2000)
			connect.AssertEqual(t, *testingNetworkQuotaState(t, ctx, networkId), NetworkQuotaState{NetworkId: networkId, StoredByteCount: 7000})
			// a row set as an older build would have left it: the reconcile and the downgrade job correct it
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_quota_state SET storage_over = true WHERE network_id = $1`, networkId))
			})
			_, err := ReconcileSidecarCounters(ctx, server.NowUtc(), nil, 100)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, testingNetworkQuotaState(t, ctx, networkId).StorageOver, false)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_quota_state SET storage_over = true WHERE network_id = $1`, networkId))
			})
			_, err = applyNetworkDowngrade(ctx, networkId, server.NowUtc(), DefaultNetworkDowngradeSettings())
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, testingNetworkQuotaState(t, ctx, networkId).StorageOver, false)

			overLimit := testingOverLimit(t, ctx)
			_, listed := overLimit.StorageNetworkIdRefusals[connect.Id(networkId)]
			connect.AssertEqual(t, listed, false)
			_, graced := overLimit.GraceNetworks[connect.Id(networkId)]
			connect.AssertEqual(t, graced, false)
			// outside a grace, its limits carry no grace
			limits := NetworkQuotaLimits(ctx, networkId)
			connect.AssertEqual(t, limits.GraceKind, "")
			connect.AssertEqual(t, limits.GraceEndTime == nil, true)
			restore()
		}
	})
}

// A network in its grace is on the list whatever enforce_sidecar_limits says, with {storage, 0, count, upgrade}.
func TestQuotaOverLimitGraceWhateverTheSwitch(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId := testingSidecarLimitNetwork(t, ctx)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, 4096), nil)
		end := server.NowUtc().Add(60 * testGraceDay).Truncate(time.Microsecond)
		testingStartGrace(t, ctx, networkId, NetworkDowngradeGraceKindChosen, end)
		for _, enforced := range []bool{false, true} {
			restore := Testing_SetEnforceSidecarLimits(enforced)
			grace := testingOverLimit(t, ctx).GraceNetworks[connect.Id(networkId)]
			restore()
			if grace == nil {
				t.Fatalf("enforced %t: not listed", enforced)
			}
			connect.AssertEqual(t, grace.Kind, NetworkDowngradeGraceKindChosen)
			connect.AssertEqual(t, grace.EndTime.Equal(end), true)
			connect.AssertEqual(t, *grace.Refusal, sidecar.QuotaRefusal{LimitKey: "storage", Limit: 0, Used: 4096, Upgrade: true})
			// a chosen downgrade takes no mail
			connect.AssertEqual(t, *grace.MailRefusal, *grace.Refusal)
		}
	})
}

// A lapse's mail deposits land while the hosted count is under the paid limit it fell from, and are refused past it:
// Pro's `storage`, and Team's storage_overage_max where the overage is priced, its `storage` where not. A kind not
// known yet reads as a lapse.
func TestQuotaOverLimitGraceLapseMailRoom(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		t.Cleanup(testingSetTeamProConfig())
		t.Cleanup(Testing_SetEscrowDrawOrder(true))
		defer Testing_SetSidecarLimits(NetworkTierPro, map[string]int64{"storage": 2000})()
		defer Testing_SetSidecarLimits(NetworkTierTeam, map[string]int64{"storage": 5000})()
		team := &Pro().Team
		overageMax, overagePrice := team.StorageOverageMax, team.overageStorageGibMonthUsd
		t.Cleanup(func() { team.StorageOverageMax, team.overageStorageGibMonthUsd = overageMax, overagePrice })
		team.StorageOverageMax = 9000
		now := server.NowUtc()
		end := now.Add(80 * testGraceDay).Truncate(time.Microsecond)

		// Pro, lapsed an hour ago, its kind not known yet
		pro := testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, pro, now.Add(-time.Hour).AddDate(0, -1, 0), now.Add(-time.Hour))
		connect.AssertEqual(t, NetworkTierOfFresh(ctx, pro), NetworkTierFree)
		testingStartGrace(t, ctx, pro, "", end)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, pro, 1999), nil)
		grace := testingOverLimit(t, ctx).GraceNetworks[connect.Id(pro)]
		connect.AssertEqual(t, grace.Kind, "")
		connect.AssertEqual(t, grace.MailRefusal == nil, true)
		connect.AssertEqual(t, *grace.Refusal, sidecar.QuotaRefusal{LimitKey: "storage", Limit: 0, Used: 1999, Upgrade: true})
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, pro, 2000), nil)
		grace = testingOverLimit(t, ctx).GraceNetworks[connect.Id(pro)]
		connect.AssertEqual(t, *grace.MailRefusal, sidecar.QuotaRefusal{LimitKey: "storage", Limit: 2000, Used: 2000, Upgrade: true})
		paid, err := GetNetworkDowngradeGrace(ctx, pro)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, paid.FromTier, NetworkTierPro)
		connect.AssertEqual(t, paid.PaidStorageLimitByteCount, int64(2000))

		// Team, lapsed, a lapse's kind set, its storage home: what is left here goes as every network's does, so its
		// grace is listed (owner decision 1585), and a binary without the compute ledger gives it the same mail room
		teamNetwork := testingSidecarLimitNetwork(t, ctx)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, teamNetwork))
		})
		testingAddTeamGrant(t, ctx, teamNetwork, now.Add(-ProGrantGrace).Add(-time.Hour).AddDate(0, -1, 0), now.Add(-ProGrantGrace).Add(-time.Hour))
		connect.AssertEqual(t, NetworkTierOfFresh(ctx, teamNetwork), NetworkTierFree)
		testingStartGrace(t, ctx, teamNetwork, NetworkDowngradeGraceKindLapse, end)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, teamNetwork, 6000), nil)
		listed := testingOverLimit(t, ctx).GraceNetworks[connect.Id(teamNetwork)]
		if listed == nil {
			t.Fatal("a fallen Team whose storage is home is not listed")
		}
		connect.AssertEqual(t, listed.Kind, NetworkDowngradeGraceKindLapse)
		connect.AssertEqual(t, *listed.Refusal, sidecar.QuotaRefusal{LimitKey: "storage", Limit: 0, Used: 6000, Upgrade: true})
		for _, planRules := range []bool{true, false} {
			t.Cleanup(Testing_SetNetworkStoragePlanRules(planRules))
			for _, c := range []struct {
				price    float64
				limit    int64
				mailRoom bool
			}{
				// unpriced: Team's `storage`, 5000, under which 6000 is not
				{price: 0, limit: 5000, mailRoom: false},
				// priced: storage_overage_max, 9000
				{price: 0.05, limit: 9000, mailRoom: true},
			} {
				team.overageStorageGibMonthUsd = c.price
				grace := testingOverLimit(t, ctx).GraceNetworks[connect.Id(teamNetwork)]
				if grace == nil {
					t.Fatalf("plan rules %t, price %v: not listed", planRules, c.price)
				}
				connect.AssertEqual(t, grace.Kind, NetworkDowngradeGraceKindLapse)
				connect.AssertEqual(t, grace.MailRefusal == nil, c.mailRoom)
				if !c.mailRoom {
					connect.AssertEqual(t, *grace.MailRefusal, sidecar.QuotaRefusal{LimitKey: "storage", Limit: c.limit, Used: 6000, Upgrade: true})
				}
				teamGrace, err := GetNetworkDowngradeGrace(ctx, teamNetwork)
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, teamGrace.FromTier, NetworkTierTeam)
				connect.AssertEqual(t, teamGrace.PaidStorageLimitByteCount, c.limit)
			}
		}
	})
}

// Paying lifts the grace from the list within the tier cache, and the payment's own transaction clears its columns
// (owner decision of 2026-12-08), where they once stood until the grace pass cleared them.
func TestQuotaOverLimitGraceLiftedByRenewal(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		now := server.NowUtc()
		networkId := testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Hour).AddDate(0, -1, 0), now.Add(-time.Hour))
		connect.AssertEqual(t, NetworkTierOfFresh(ctx, networkId), NetworkTierFree)
		testingStartGrace(t, ctx, networkId, NetworkDowngradeGraceKindLapse, now.Add(89*testGraceDay))
		_, listed := testingOverLimit(t, ctx).GraceNetworks[connect.Id(networkId)]
		connect.AssertEqual(t, listed, true)

		testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Minute), now.Add(30*testGraceDay))
		connect.AssertEqual(t, NetworkTierOfFresh(ctx, networkId), NetworkTierPro)
		grace, err := GetNetworkDowngradeGrace(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, grace == nil, true)
		_, listed = testingOverLimit(t, ctx).GraceNetworks[connect.Id(networkId)]
		connect.AssertEqual(t, listed, false)
		// a Pro network's limits carry no grace either
		limits := NetworkQuotaLimits(ctx, networkId)
		connect.AssertEqual(t, limits.GraceKind, "")
		connect.AssertEqual(t, limits.GraceEndTime == nil, true)
	})
}

// QuotaLimits carries a Community network's grace kind (a lapse while unknown) and end, and its hosted count, from the
// snapshot: no Postgres read inside SnapshotTtl. The writers write once, move by compare-and-set and clear.
func TestNetworkQuotaLimitsGraceFields(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId := testingSidecarLimitNetwork(t, ctx)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, 777), nil)
		testingLogMoved(t, ctx, networkId)
		end := server.NowUtc().Add(90 * testGraceDay).Truncate(time.Microsecond)

		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, StartNetworkDowngradeGraceInTx(ctx, tx, networkId, end), true)
			// a rerun keeps the first end
			connect.AssertEqual(t, StartNetworkDowngradeGraceInTx(ctx, tx, networkId, end.Add(testGraceDay)), false)
		})
		asked := time.Now().Truncate(time.Millisecond)
		limits, counted := NetworkQuotaLimitsCounted(ctx, networkId)
		connect.AssertEqual(t, limits.GraceKind, NetworkDowngradeGraceKindLapse)
		connect.AssertEqual(t, limits.GraceEndTime.Equal(end), true)
		connect.AssertEqual(t, limits.StoredByteCount, int64(777))
		// the count says when it was read (QD-1240)
		if counted == nil || counted.Before(asked) || counted.After(time.Now()) {
			t.Fatalf("a count read after %s says it was at %v", asked, counted)
		}

		chosenEnd := end.Add(-60 * testGraceDay)
		server.Tx(ctx, func(tx server.PgTx) {
			set, err := SetNetworkDowngradeGraceKindInTx(ctx, tx, networkId, NetworkDowngradeGraceKindChosen)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, set, true)
			// the kind is set once
			set, err = SetNetworkDowngradeGraceKindInTx(ctx, tx, networkId, NetworkDowngradeGraceKindLapse)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, set, false)
			_, err = SetNetworkDowngradeGraceKindInTx(ctx, tx, networkId, "paid")
			connect.AssertEqual(t, err, ErrNetworkDowngradeGraceKind)
			// a compare-and-set on the old end
			connect.AssertEqual(t, MoveNetworkDowngradeGraceEndInTx(ctx, tx, networkId, end.Add(time.Second), chosenEnd), false)
			connect.AssertEqual(t, MoveNetworkDowngradeGraceEndInTx(ctx, tx, networkId, end, chosenEnd), true)
		})
		limits = NetworkQuotaLimits(ctx, networkId)
		connect.AssertEqual(t, limits.GraceKind, NetworkDowngradeGraceKindChosen)
		connect.AssertEqual(t, limits.GraceEndTime.Equal(chosenEnd), true)

		// inside SnapshotTtl the snapshot answers with no read: a write behind its back does not show
		warm := DefaultNetworkDowngradeGraceSettings()
		warm.SnapshotTtl = time.Hour
		restore := Testing_SetNetworkDowngradeGraceSettings(warm)
		connect.AssertEqual(t, NetworkDowngradeGraceOf(ctx, networkId).Kind, NetworkDowngradeGraceKindChosen)
		_, first := NetworkQuotaLimitsCounted(ctx, networkId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_quota_state SET grace_kind = 'lapse' WHERE network_id = $1`, networkId))
		})
		connect.AssertEqual(t, NetworkDowngradeGraceOf(ctx, networkId).Kind, NetworkDowngradeGraceKindChosen)
		// and the count keeps the time of its one read
		_, again := NetworkQuotaLimitsCounted(ctx, networkId)
		connect.AssertEqual(t, again.Equal(*first), true)
		restore()

		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, ClearNetworkDowngradeGraceInTx(ctx, tx, networkId), true)
			connect.AssertEqual(t, ClearNetworkDowngradeGraceInTx(ctx, tx, networkId), false)
		})
		limits = NetworkQuotaLimits(ctx, networkId)
		connect.AssertEqual(t, limits.GraceKind, "")
		connect.AssertEqual(t, limits.GraceEndTime == nil, true)
		grace, err := GetNetworkDowngradeGrace(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, grace == nil, true)
	})
}
