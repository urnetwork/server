//go:build sidecar_pending

// tier-storage-plan-rules: who stores where under entry 23 (DESIGN-SECOND-PASS.md §48.11's "Who stores where", "What
// changes for Team" and the retention reserve's "Where it applies" and "A fall from a paid plan"; D-TIER-11, D-TIER-33;
// Q-TIER-31, Q-TIER-32, Q-TIER-36; DESIGN §20.4, §20.7 and §20.9 through entry 23's Appendix D item 50). Pro gets no
// hosted quota and its devices read local; a compute plan's and a Team's store is hosted, bounded by the balance and
// not by a plan limit, Team's pool or its 2 TiB; and the copies a network keeps after a fall from a compute plan or a
// Team, a lapse or a chosen downgrade alike, start no 90-day or 30-day timer, stay in the hourly sample that charges
// and reserves them, and leave no grace on the over-limit list or in QuotaLimits. A fall from Pro alone still takes
// §20.7's grace, since those bytes were Pro's included storage. Under -tags sidecar_pending through
// .stack/server-test.sh, since network_quota_state is MG2's, Team's grants MG6's and compute_tier MG-C1's.

package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// The hosted bytes each test's network keeps. No plan includes any here (testingNoStorageIncluded), so that a sample
// names whoever is on credits; what a plan includes is network_storage_included_test.go's.
const testStoragePlanHostedByteCount = int64(4096)

func testingNoStorageIncluded(t testing.TB) {
	t.Helper()
	t.Cleanup(Testing_SetNetworkStorageIncluded(0, 0))
}

// Writes the network's compute_tier row in state, as a tier's checkout and renewals keep it.
func testingStoragePlanComputeTier(t testing.TB, ctx context.Context, networkId server.Id, state sidecarmodel.ComputeTierState) {
	t.Helper()
	now := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $5)
				ON CONFLICT (network_id) DO UPDATE SET state = EXCLUDED.state, update_time = EXCLUDED.update_time
			`,
			networkId,
			int16(sidecarmodel.ComputeTierLevelMini),
			int16(sidecarmodel.ComputeMarketStripe),
			"sub_plan_rules_"+networkId.String(),
			now.AddDate(0, -1, 0),
			now.AddDate(0, 0, 1),
			int16(state),
		))
	})
	networkDowngradeGraceSnapshotLocal.forget(networkId)
}

// Whether the hourly sample that charges and reserves hosted storage names the network, and with what bytes.
func testingStoragePlanSampled(t testing.TB, ctx context.Context, networkId server.Id) (int64, bool) {
	t.Helper()
	var after *server.Id
	for {
		samples, err := NetworkStorageChargeSampleNetworks(ctx, after, 100)
		connect.AssertEqual(t, err, nil)
		for _, sample := range samples {
			if sample.NetworkId == networkId {
				return sample.StoredByteCount, true
			}
		}
		if len(samples) < 100 {
			return 0, false
		}
		last := samples[len(samples)-1].NetworkId
		after = &last
	}
}

// The network's plan, QuotaLimits' `storage`, the hosted limit and its grace columns, read fresh.
func testingStoragePlanRead(t testing.TB, ctx context.Context, networkId server.Id) (*NetworkStoragePlan, int64, int64) {
	t.Helper()
	networkDowngradeGraceSnapshotLocal.forget(networkId)
	plan := GetNetworkStoragePlan(ctx, networkId)
	connect.AssertEqual(t, plan.PlanRules, true)
	limits := NetworkQuotaLimits(ctx, networkId)
	storage, ok := limits.Limits[quotaStorageLimitKey]
	connect.AssertEqual(t, ok, true)
	return plan, storage, NetworkStorageLimitByteCount(ctx, networkId)
}

// Pro keeps its store local: no hosted quota in QuotaLimits, a hosted limit of 0 that hosted bytes are over, and
// nothing charged; Community answers `storage` 0 too and keeps its none.
func TestStoragePlanProGetsNoHostedQuota(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		now := server.NowUtc()

		pro := testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, pro, now.Add(-time.Hour), now.Add(30*24*time.Hour))
		connect.AssertEqual(t, NetworkTierOfFresh(ctx, pro), NetworkTierPro)
		plan, storage, limit := testingStoragePlanRead(t, ctx, pro)
		connect.AssertEqual(t, *plan, NetworkStoragePlan{Tier: NetworkTierPro, PlanRules: true})
		connect.AssertEqual(t, storage, int64(0))
		connect.AssertEqual(t, limit, int64(0))
		// so no device of it offers to move what it has to our servers (DESIGN-UI ST13)
		connect.AssertEqual(t, NetworkStorageOffered(ctx, pro), false)
		// Pro's hosted bytes from before the change are over its 0 and charged nothing
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, pro, testStoragePlanHostedByteCount), nil)
		state, err := GetNetworkQuotaState(ctx, pro)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, state.StorageOver, true)
		_, sampled := testingStoragePlanSampled(t, ctx, pro)
		connect.AssertEqual(t, sampled, false)

		community := testingSidecarLimitNetwork(t, ctx)
		plan, storage, limit = testingStoragePlanRead(t, ctx, community)
		connect.AssertEqual(t, *plan, NetworkStoragePlan{Tier: NetworkTierFree, PlanRules: true})
		connect.AssertEqual(t, storage, int64(0))
		connect.AssertEqual(t, limit, proSidecarLimitNone)

		// before entry 23, as a binary without the compute ledger keeps it, Pro's hosted limit was its own
		restore := Testing_SetNetworkStoragePlanRules(false)
		networkDowngradeGraceSnapshotLocal.forget(pro)
		connect.AssertEqual(t, NetworkStorageLimitByteCount(ctx, pro), Pro().TierFor(NetworkTierPro).Sidecar.Limit(quotaStorageLimitKey))
		connect.AssertEqual(t, NetworkQuotaLimits(ctx, pro).Limits[quotaStorageLimitKey], Pro().TierFor(NetworkTierPro).Sidecar.Limit(quotaStorageLimitKey))
		restore()
	})
}

// A compute plan's network, named pro, and a Team keep the hosted store: QuotaLimits answers `storage` none, the hosted
// limit is none past the Team's old 2 TiB, and the sample charges each; a row for `storage` still binds.
func TestStoragePlanComputePlanAndTeamKeepTheHostedStore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingTeamGraceSetup(t, ctx)
		testingNoStorageIncluded(t)
		t.Cleanup(Testing_SetNetworkStoragePlanRules(true))
		now := server.NowUtc()

		mini := testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, mini, now.Add(-time.Hour), now.Add(30*24*time.Hour))
		testingStoragePlanComputeTier(t, ctx, mini, sidecarmodel.ComputeTierStateActive)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, mini, testStoragePlanHostedByteCount), nil)
		plan, storage, limit := testingStoragePlanRead(t, ctx, mini)
		connect.AssertEqual(t, *plan, NetworkStoragePlan{Tier: NetworkTierPro, Hosted: true, OnCredits: true, PlanRules: true})
		connect.AssertEqual(t, storage, proSidecarLimitNone)
		connect.AssertEqual(t, limit, proSidecarLimitNone)
		bytes, sampled := testingStoragePlanSampled(t, ctx, mini)
		connect.AssertEqual(t, sampled, true)
		connect.AssertEqual(t, bytes, testStoragePlanHostedByteCount)
		// a tier ending at its period's end, or in its billing retry, keeps the store hosted
		for _, state := range []sidecarmodel.ComputeTierState{sidecarmodel.ComputeTierStateRetry, sidecarmodel.ComputeTierStateEnding} {
			testingStoragePlanComputeTier(t, ctx, mini, state)
			plan, _, _ = testingStoragePlanRead(t, ctx, mini)
			connect.AssertEqual(t, plan.Hosted, true)
		}
		// a row binds a compute plan's store, as it bound any hosted store
		connect.AssertEqual(t, SetNetworkSidecarLimit(ctx, mini, quotaStorageLimitKey, 1000, "tier-storage-plan-rules test"), nil)
		_, storage, limit = testingStoragePlanRead(t, ctx, mini)
		connect.AssertEqual(t, storage, int64(1000))
		connect.AssertEqual(t, limit, int64(1000))

		owner := newKeyNoticePerson(t, ctx, newKeyNoticeEmail("plan-rules-team-owner"))
		team := newKeyNoticeTeam(t, ctx, owner)
		start, periodEnd := testingTeamPeriod()
		testingAddTeamGrant(t, ctx, team.networkId, start, periodEnd)
		connect.AssertEqual(t, NetworkTierOfFresh(ctx, team.networkId), NetworkTierTeam)
		// past the pool and its 2 TiB: the balance is the bound, not a plan limit (§48.11's "What changes for Team")
		pastTheOldBound := int64(3) << 40
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, team.networkId, pastTheOldBound), nil)
		plan, storage, limit = testingStoragePlanRead(t, ctx, team.networkId)
		connect.AssertEqual(t, *plan, NetworkStoragePlan{Tier: NetworkTierTeam, Hosted: true, OnCredits: true, PlanRules: true})
		connect.AssertEqual(t, storage, proSidecarLimitNone)
		connect.AssertEqual(t, limit, proSidecarLimitNone)
		state, err := GetNetworkQuotaState(ctx, team.networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, state.StorageOver, false)
		bytes, sampled = testingStoragePlanSampled(t, ctx, team.networkId)
		connect.AssertEqual(t, sampled, true)
		connect.AssertEqual(t, bytes, pastTheOldBound)
	})
}

// A network that fell from a compute plan: while its own store has not proven that it holds everything, no grace starts
// however long its log is home, and its copies stay charged on its credit (§48.11, Q-TIER-36). Once it has, no plan it
// once had keeps what is left (owner decision 1585).
func TestStoragePlanAFallFromAComputePlanKeepsItsCopyUntilItIsHome(t *testing.T) {
	for _, reason := range []string{DowngradeGraceEndReasonUnknown, DowngradeGraceEndReasonCustomerCancel} {
		server.DefaultTestEnv().Run(t, func(t testing.TB) {
			ctx := t.Context()
			testingGraceSettings(t)
			testingNoStorageIncluded(t)
			networkId, downgradeTime := testingFallenNetwork(t, ctx)
			testingStoragePlanComputeTier(t, ctx, networkId, sidecarmodel.ComputeTierStateEnded)
			restore := testingStorageHome(time.Time{}, false, nil)
			plan, storage, limit := testingStoragePlanRead(t, ctx, networkId)
			connect.AssertEqual(t, *plan, NetworkStoragePlan{Tier: NetworkTierFree, OnCredits: true, PlanRules: true})
			// local: its devices move the kept copies down with the wizard while the balance pays for them
			connect.AssertEqual(t, storage, int64(0))
			connect.AssertEqual(t, limit, proSidecarLimitNone)

			detected, err := StartFallenNetworkDowngradeGraces(ctx, server.NowUtc(), DefaultDowngradeGraceSettings())
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, detected.StartedCount, 0)
			deps := &testingGraceDeps{reason: reason, mode: server.SidecarDowngradeGraceOn}
			for _, at := range []time.Time{server.NowUtc(), downgradeTime.Add(25 * time.Hour), downgradeTime.Add(31 * testGraceDay), downgradeTime.Add(91 * testGraceDay)} {
				step := testingGraceStep(ctx, at, networkId, deps)
				connect.AssertEqual(t, step.started, 0)
				connect.AssertEqual(t, step.queued, 0)
				connect.AssertEqual(t, step.warned, 0)
			}
			row := testingGraceRow(t, ctx, networkId)
			connect.AssertEqual(t, row.endTime == nil, true)
			connect.AssertEqual(t, row.kind, "")
			connect.AssertEqual(t, len(deps.deletes), 0)
			_, listed := testingOverLimit(t, ctx).GraceNetworks[connect.Id(networkId)]
			connect.AssertEqual(t, listed, false)
			limits := NetworkQuotaLimits(ctx, networkId)
			connect.AssertEqual(t, limits.GraceKind, "")
			connect.AssertEqual(t, limits.GraceEndTime == nil, true)
			bytes, sampled := testingStoragePlanSampled(t, ctx, networkId)
			connect.AssertEqual(t, sampled, true)
			connect.AssertEqual(t, bytes, testStoragePlanHostedByteCount)

			// a grace written before the rule, or by a writer that raced it, is cleared at the next pass
			server.Tx(ctx, func(tx server.PgTx) {
				StartNetworkDowngradeGraceInTx(ctx, tx, networkId, downgradeTime.Add(90*testGraceDay))
			})
			networkDowngradeGraceSnapshotLocal.forget(networkId)
			step := testingGraceStep(ctx, server.NowUtc(), networkId, deps)
			connect.AssertEqual(t, step.cleared, 1)
			connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).endTime == nil, true)
			// and the deletion is never due for it
			due, err := CheckDowngradeGraceDeleteDue(ctx, networkId, downgradeTime, downgradeTime.Add(100*testGraceDay), nil)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, due == nil, true)

			restore()
			testingGraceToItsEnd(t, ctx, networkId, server.NowUtc(), deps)
		})
	}
}

// A Team that lapses to Community keeps its hosted copies charged and reserved, with no 90-day grace (Q-TIER-36), until
// its own store has proven that it holds everything. Then what is left goes as every network's does (owner decision 1585).
func TestStoragePlanAFallenTeamKeepsItsCopyUntilItIsHome(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingTeamGraceSetup(t, ctx)
		testingNoStorageIncluded(t)
		t.Cleanup(Testing_SetNetworkStoragePlanRules(true))
		restore := testingStorageHome(time.Time{}, false, nil)
		owner := newKeyNoticePerson(t, ctx, newKeyNoticeEmail("plan-rules-fallen-owner"))
		team := newKeyNoticeTeam(t, ctx, owner)
		downgradeTime := testingFallenTeam(t, ctx, team.networkId)
		plan, storage, limit := testingStoragePlanRead(t, ctx, team.networkId)
		connect.AssertEqual(t, *plan, NetworkStoragePlan{Tier: NetworkTierFree, OnCredits: true, PlanRules: true})
		connect.AssertEqual(t, storage, int64(0))
		connect.AssertEqual(t, limit, proSidecarLimitNone)

		detected, err := StartFallenNetworkDowngradeGraces(ctx, server.NowUtc(), DefaultDowngradeGraceSettings())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, detected.StartedCount, 0)
		deps := &testingGraceDeps{reason: testTeamGraceEndReasonPaymentFailed, mode: server.SidecarDowngradeGraceOn}
		for _, at := range []time.Time{server.NowUtc(), downgradeTime.Add(60 * testGraceDay), downgradeTime.Add(91 * testGraceDay)} {
			step := testingGraceStep(ctx, at, team.networkId, deps)
			connect.AssertEqual(t, step.started+step.warned+step.queued, 0)
		}
		connect.AssertEqual(t, testingGraceRow(t, ctx, team.networkId).endTime == nil, true)
		connect.AssertEqual(t, modelOutboxMessageCount(ctx, team.networkId, StorageGraceWarningTemplateName), 0)
		connect.AssertEqual(t, len(deps.deletes), 0)
		bytes, sampled := testingStoragePlanSampled(t, ctx, team.networkId)
		connect.AssertEqual(t, sampled, true)
		connect.AssertEqual(t, bytes, testTeamGraceHostedByteCount)

		restore()
		testingGraceToItsEnd(t, ctx, team.networkId, server.NowUtc(), deps)
	})
}

// A fall from Pro alone, whose hosted bytes no credits paid, still takes §20.7's grace: a lapse's 90 days.
func TestStoragePlanAFallFromProStillTakesItsGrace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId, downgradeTime := testingFallenNetwork(t, ctx)
		plan, _, _ := testingStoragePlanRead(t, ctx, networkId)
		connect.AssertEqual(t, plan.OnCredits, false)
		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceOn}
		step := testingGraceStep(ctx, server.NowUtc(), networkId, deps)
		connect.AssertEqual(t, step.started, 1)
		row := testingGraceRow(t, ctx, networkId)
		connect.AssertEqual(t, row.endTime != nil && row.endTime.Equal(downgradeTime.Add(90*testGraceDay)), true)
		_, sampled := testingStoragePlanSampled(t, ctx, networkId)
		connect.AssertEqual(t, sampled, false)
	})
}

// The Pro change window starts on the first pass, survives Pro renewal and a late warning, and protects the
// hosted log from any stale deletion until all three warnings have had their lead.
func TestStoragePlanProChangeUsesTheFirstPassForDeletion(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		start := server.NowUtc().Truncate(time.Millisecond)
		networkId := testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, networkId, start.Add(-time.Hour), start.Add(30*testGraceDay))
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, testStoragePlanHostedByteCount), nil)
		deps := &testingGraceDeps{mode: server.SidecarDowngradeGraceOn}
		connect.AssertEqual(t, testingGraceCandidates(ctx)[networkId], false)
		testingGraceHostedLog(t, ctx, networkId)
		connect.AssertEqual(t, testingGraceCandidates(ctx)[networkId], true)
		result, err := RunDowngradeGracePass(ctx, start, nil, nil, deps.deps())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.StartedCount, 1)
		connect.AssertEqual(t, deps.reads, 0)
		end := start.Add(90 * testGraceDay)
		limits := NetworkQuotaLimits(ctx, networkId)
		if limits.GraceEndTime == nil || !limits.GraceEndTime.Equal(end) || limits.GraceKind != NetworkDowngradeGraceKindChange {
			t.Fatalf("Pro migration window missing from limits %+v", limits)
		}
		if grace := getQuotaOverLimitGraces(ctx)[networkId]; grace == nil || grace.MailRefusal == nil {
			t.Fatal("Pro migration allowed hosted writes")
		}
		// a new file is refused as one that a hosted plan would take, also where pro.yml gives no tier hosted storage
		func() {
			defer Testing_SetSidecarLimits(NetworkTierTeam, map[string]int64{quotaStorageLimitKey: 0})()
			connect.AssertEqual(t, *networkStorageRefusal(ctx, networkId, testStoragePlanHostedByteCount),
				sidecar.QuotaRefusal{LimitKey: quotaStorageLimitKey, Used: testStoragePlanHostedByteCount, Upgrade: true})
		}()
		testingAddProSubscriptionBalance(ctx, networkId, start.Add(-time.Minute), start.Add(120*testGraceDay))
		connect.AssertEqual(t, testingGraceStep(ctx, start.Add(testGraceDay), networkId, deps).started, 0)
		late := testingGraceStep(ctx, end.Add(-28*testGraceDay), networkId, deps)
		connect.AssertEqual(t, late.warned, 1)
		connect.AssertEqual(t, late.moved, 1)
		end = end.Add(2 * testGraceDay)
		for _, lead := range []int{7, 1} {
			at := end.Add(-time.Duration(lead) * testGraceDay)
			connect.AssertEqual(t, testingGraceStep(ctx, at, networkId, deps).warned, 1)
			connect.AssertEqual(t, testingGraceStep(ctx, at, networkId, deps).warned, 0)
		}
		connect.AssertEqual(t, testingGraceStep(ctx, end, networkId, deps).queued, 1)
		due, err := CheckDowngradeGraceDeleteDue(ctx, networkId, start.Add(time.Hour), end, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, due == nil, true)
		due, err = CheckDowngradeGraceDeleteDue(ctx, networkId, start, end, nil)
		if err != nil || due == nil || due.DeletionId != DowngradeGraceDeletionId(networkId, start) {
			t.Fatalf("wrong Pro deletion key at the moved end %+v, %v", due, err)
		}
		listed, _, err := ListDowngradeGraceDeleteDue(ctx, end, nil, 10, nil)
		if err != nil || len(listed) != 1 || listed[0].DeletionId != due.DeletionId {
			t.Fatalf("Pro deletion missing from the worker's due page: %+v, %v", listed, err)
		}
		finished, err := FinishDowngradeGraceDelete(ctx, networkId, start, due.HeadVersion(), end, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, finished, true)
		ended, err := DowngradeGraceDeleteEnded(ctx, networkId, start)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, true)
	})
}

// Taking a compute plan clears the window, and a queued deletion can no longer run. A count of nothing neither keeps the
// window from starting nor ends it: the files are home by then, and the log and what hangs on it are still here.
func TestStoragePlanProChangeEndsOnAComputePlanAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		// the plan includes what is stored, which nothing but credit would pay for else (owner decision 1341)
		t.Cleanup(Testing_SetNetworkStorageIncluded(testStorageIncludedPro, testStorageIncludedNoPlan))
		defer Testing_SetEnforceSidecarLimits(true)()
		start := server.NowUtc().Truncate(time.Millisecond)
		deps := &testingGraceDeps{mode: server.SidecarDowngradeGraceOn}
		for _, takesPlan := range []bool{false, true} {
			networkId := testingSidecarLimitNetwork(t, ctx)
			testingAddProSubscriptionBalance(ctx, networkId, start.Add(-time.Hour), start.Add(30*testGraceDay))
			testingGraceHostedLog(t, ctx, networkId)
			if takesPlan {
				connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, testStoragePlanHostedByteCount), nil)
			}
			connect.AssertEqual(t, testingGraceStep(ctx, start, networkId, deps).started, 1)
			end := start.Add(90 * testGraceDay)
			for _, lead := range []int{30, 7, 1} {
				connect.AssertEqual(t, testingGraceStep(ctx, end.Add(-time.Duration(lead)*testGraceDay), networkId, deps).warned, 1)
			}
			if takesPlan {
				// its count is over Pro's limit of no hosted bytes, and the plan takes it off the list before the next count
				refusal := testingOverLimit(t, ctx).StorageNetworkIdRefusals[connect.Id(networkId)]
				connect.AssertEqual(t, *refusal, sidecar.QuotaRefusal{LimitKey: quotaStorageLimitKey, Used: testStoragePlanHostedByteCount, Upgrade: true})
				testingStoragePlanComputeTier(t, ctx, networkId, sidecarmodel.ComputeTierStateActive)
				connect.AssertEqual(t, testingNetworkQuotaState(t, ctx, networkId).StorageOver, true)
				_, listed := testingOverLimit(t, ctx).StorageNetworkIdRefusals[connect.Id(networkId)]
				connect.AssertEqual(t, listed, false)
			} else {
				connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, 0), nil)
			}
			due, err := CheckDowngradeGraceDeleteDue(ctx, networkId, start, end, nil)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, due == nil, takesPlan)
			step := testingGraceStep(ctx, end, networkId, deps)
			if !takesPlan {
				connect.AssertEqual(t, step.queued, 1)
				continue
			}
			connect.AssertEqual(t, step.cleared, 1)
			connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).endTime == nil, true)
		}
	})
}
