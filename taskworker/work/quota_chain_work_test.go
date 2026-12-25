//go:build sidecar_pending

package work

// The quota and billing chains' hand-over (DESIGN.md 20.6, 20.7, 20.9 and 20.14): each chain is one pending row that
// every run replaces with the next, so a run that schedules nothing, or that starts again at the first network, ends
// the pass for good: networks stay spent after they paid, a day's usage never reaches the bill, a downgrade never
// applies. Under -tags sidecar_pending, since the chains wait for MG2, MG5 and MG6.

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A run that stopped short hands its cursor to one that runs at once, and a run that reached the end leaves the next
// pass of the chain, from the start, at its time.
func TestQuotaChainsRunOnFromTheirCursor(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientSession := session.NewLocalClientSession(ctx, "", nil)
		defer clientSession.Cancel()
		networkId := server.NewId()
		usageDay := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)

		atOnce := func(now time.Time) time.Time {
			return now
		}
		after := func(interval time.Duration) func(time.Time) time.Time {
			return func(now time.Time) time.Time {
				return now.Add(interval)
			}
		}
		daily := func(offset time.Duration) func(time.Time) time.Time {
			return func(now time.Time) time.Time {
				return nextUtcDayOffset(now, offset)
			}
		}
		same := func(args any) func(time.Time) any {
			return func(time.Time) any {
				return args
			}
		}
		usageSettings := DefaultQuotaUsageWorkSettings()
		meterSettings := DefaultStripeMeterWorkSettings()

		for _, step := range []struct {
			name       string
			runOnceKey string
			post       func(tx server.PgTx) error
			// when the next run is due for a run that ended at now, and its args for the time it is due
			wantRunAt func(now time.Time) time.Time
			wantArgs  func(runAt time.Time) any
		}{
			{
				name:       "spent pass, stopped short",
				runOnceKey: "quota_spent_pass",
				post: func(tx server.PgTx) error {
					return QuotaSpentPassPost(&QuotaSpentPassArgs{}, &QuotaSpentPassResult{
						ClearSpentNetworksResult: model.ClearSpentNetworksResult{LastNetworkId: &networkId},
					}, clientSession, tx)
				},
				wantRunAt: atOnce,
				wantArgs:  same(&QuotaSpentPassArgs{AfterNetworkId: &networkId}),
			},
			{
				name:       "spent pass, ended",
				runOnceKey: "quota_spent_pass",
				post: func(tx server.PgTx) error {
					return QuotaSpentPassPost(&QuotaSpentPassArgs{AfterNetworkId: &networkId}, &QuotaSpentPassResult{}, clientSession, tx)
				},
				wantRunAt: after(model.DefaultNetworkQuotaStateSettings().SpentPassInterval),
				wantArgs:  same(&QuotaSpentPassArgs{}),
			},
			{
				name:       "usage rollup, stopped short",
				runOnceKey: "quota_rollup_service_usage",
				post: func(tx server.PgTx) error {
					return RollupServiceUsagePost(&RollupServiceUsageArgs{UsageDay: usageDay}, &RollupServiceUsageResult{
						RollupServiceUsageResult: model.RollupServiceUsageResult{LastNetworkId: &networkId},
					}, clientSession, tx)
				},
				wantRunAt: atOnce,
				wantArgs:  same(&RollupServiceUsageArgs{UsageDay: usageDay, AfterNetworkId: &networkId}),
			},
			{
				// every network's stored bytes are written, so the same day's Teams follow
				name:       "usage rollup, the Teams next",
				runOnceKey: "quota_rollup_service_usage",
				post: func(tx server.PgTx) error {
					return RollupServiceUsagePost(&RollupServiceUsageArgs{UsageDay: usageDay, AfterNetworkId: &networkId}, &RollupServiceUsageResult{}, clientSession, tx)
				},
				wantRunAt: atOnce,
				wantArgs:  same(&RollupServiceUsageArgs{UsageDay: usageDay, Team: true}),
			},
			{
				name:       "Team rollup, stopped short",
				runOnceKey: "quota_rollup_service_usage",
				post: func(tx server.PgTx) error {
					return RollupServiceUsagePost(&RollupServiceUsageArgs{UsageDay: usageDay, Team: true}, &RollupServiceUsageResult{
						RollupServiceUsageResult: model.RollupServiceUsageResult{LastNetworkId: &networkId},
					}, clientSession, tx)
				},
				wantRunAt: atOnce,
				wantArgs:  same(&RollupServiceUsageArgs{UsageDay: usageDay, AfterNetworkId: &networkId, Team: true}),
			},
			{
				// the day the next run closes is the one before it, so no day is skipped or rolled up as it runs
				name:       "Team rollup, ended",
				runOnceKey: "quota_rollup_service_usage",
				post: func(tx server.PgTx) error {
					return RollupServiceUsagePost(&RollupServiceUsageArgs{UsageDay: usageDay, Team: true}, &RollupServiceUsageResult{}, clientSession, tx)
				},
				wantRunAt: daily(usageSettings.RollupDelay),
				wantArgs: func(runAt time.Time) any {
					return &RollupServiceUsageArgs{UsageDay: time.Date(runAt.Year(), runAt.Month(), runAt.Day()-1, 0, 0, 0, 0, time.UTC)}
				},
			},
			{
				name:       "nightly count, stopped short",
				runOnceKey: "quota_reconcile_sidecar_counters",
				post: func(tx server.PgTx) error {
					return ReconcileSidecarCountersPost(&ReconcileSidecarCountersArgs{}, &ReconcileSidecarCountersResult{
						ReconcileSidecarCountersResult: model.ReconcileSidecarCountersResult{LastNetworkId: &networkId},
					}, clientSession, tx)
				},
				wantRunAt: atOnce,
				wantArgs:  same(&ReconcileSidecarCountersArgs{AfterNetworkId: &networkId}),
			},
			{
				name:       "nightly count, ended",
				runOnceKey: "quota_reconcile_sidecar_counters",
				post: func(tx server.PgTx) error {
					return ReconcileSidecarCountersPost(&ReconcileSidecarCountersArgs{AfterNetworkId: &networkId}, &ReconcileSidecarCountersResult{}, clientSession, tx)
				},
				wantRunAt: daily(usageSettings.ReconcileOffset),
				wantArgs:  same(&ReconcileSidecarCountersArgs{}),
			},
			{
				name:       "usage retention, a full page",
				runOnceKey: "quota_remove_expired_service_usage",
				post: func(tx server.PgTx) error {
					return RemoveExpiredServiceUsagePost(&RemoveExpiredServiceUsageArgs{}, &RemoveExpiredServiceUsageResult{
						RemoveExpiredServiceUsageResult: model.RemoveExpiredServiceUsageResult{More: true},
					}, clientSession, tx)
				},
				wantRunAt: atOnce,
				wantArgs:  same(&RemoveExpiredServiceUsageArgs{}),
			},
			{
				name:       "usage retention, ended",
				runOnceKey: "quota_remove_expired_service_usage",
				post: func(tx server.PgTx) error {
					return RemoveExpiredServiceUsagePost(&RemoveExpiredServiceUsageArgs{}, &RemoveExpiredServiceUsageResult{}, clientSession, tx)
				},
				wantRunAt: after(usageSettings.RetentionInterval),
				wantArgs:  same(&RemoveExpiredServiceUsageArgs{}),
			},
			{
				name:       "meter sender, rows still due",
				runOnceKey: "stripe_meter_report",
				post: func(tx server.PgTx) error {
					return ReportStripeMetersPost(&ReportStripeMetersArgs{}, &ReportStripeMetersResult{
						ReportStripeMetersResult: controller.ReportStripeMetersResult{More: true},
					}, clientSession, tx)
				},
				wantRunAt: atOnce,
				wantArgs:  same(&ReportStripeMetersArgs{}),
			},
			{
				name:       "meter sender, ended",
				runOnceKey: "stripe_meter_report",
				post: func(tx server.PgTx) error {
					return ReportStripeMetersPost(&ReportStripeMetersArgs{}, &ReportStripeMetersResult{}, clientSession, tx)
				},
				wantRunAt: after(meterSettings.ReportInterval),
				wantArgs:  same(&ReportStripeMetersArgs{}),
			},
			{
				name:       "meter audit, stopped short",
				runOnceKey: "stripe_meter_audit",
				post: func(tx server.PgTx) error {
					return AuditStripeMetersPost(&AuditStripeMetersArgs{}, &AuditStripeMetersResult{
						AuditStripeMetersResult: controller.AuditStripeMetersResult{LastNetworkId: &networkId},
					}, clientSession, tx)
				},
				wantRunAt: atOnce,
				wantArgs:  same(&AuditStripeMetersArgs{AfterNetworkId: &networkId}),
			},
			{
				name:       "meter audit, ended",
				runOnceKey: "stripe_meter_audit",
				post: func(tx server.PgTx) error {
					return AuditStripeMetersPost(&AuditStripeMetersArgs{AfterNetworkId: &networkId}, &AuditStripeMetersResult{}, clientSession, tx)
				},
				wantRunAt: daily(meterSettings.AuditOffset),
				wantArgs:  same(&AuditStripeMetersArgs{}),
			},
			{
				name:       "downgrades, stopped short",
				runOnceKey: "quota_apply_network_downgrades",
				post: func(tx server.PgTx) error {
					return ApplyNetworkDowngradesPost(&ApplyNetworkDowngradesArgs{}, &ApplyNetworkDowngradesResult{
						ApplyNetworkDowngradesResult: model.ApplyNetworkDowngradesResult{LastNetworkId: &networkId},
					}, clientSession, tx)
				},
				wantRunAt: atOnce,
				wantArgs:  same(&ApplyNetworkDowngradesArgs{AfterNetworkId: &networkId}),
			},
			{
				name:       "downgrades, ended",
				runOnceKey: "quota_apply_network_downgrades",
				post: func(tx server.PgTx) error {
					return ApplyNetworkDowngradesPost(&ApplyNetworkDowngradesArgs{AfterNetworkId: &networkId}, &ApplyNetworkDowngradesResult{}, clientSession, tx)
				},
				wantRunAt: daily(DefaultNetworkDowngradeWorkSettings().Offset),
				wantArgs:  same(&ApplyNetworkDowngradesArgs{}),
			},
			{
				name:       "downgrade graces, stopped short",
				runOnceKey: DowngradeGracePassRunOnceKey,
				post: func(tx server.PgTx) error {
					return DowngradeGracePassPost(&DowngradeGracePassArgs{}, &DowngradeGracePassResult{
						DowngradeGracePassResult: model.DowngradeGracePassResult{LastNetworkId: &networkId},
					}, clientSession, tx)
				},
				wantRunAt: atOnce,
				wantArgs:  same(&DowngradeGracePassArgs{AfterNetworkId: &networkId}),
			},
			{
				name:       "downgrade graces, ended",
				runOnceKey: DowngradeGracePassRunOnceKey,
				post: func(tx server.PgTx) error {
					return DowngradeGracePassPost(&DowngradeGracePassArgs{AfterNetworkId: &networkId}, &DowngradeGracePassResult{}, clientSession, tx)
				},
				wantRunAt: after(DefaultDowngradeGracePassWorkSettings().PassInterval),
				wantArgs:  same(&DowngradeGracePassArgs{}),
			},
		} {
			// the run's own row leaves in the transaction that schedules the next, so its key is free
			pendingKey := `["` + step.runOnceKey + `"]`
			before := server.NowUtc()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE run_once_key = $1`, pendingKey))
				server.Raise(step.post(tx))
			})
			ended := server.NowUtc()

			var argsJson []byte
			var runAt time.Time
			found := false
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx, `SELECT args_json, run_at FROM pending_task WHERE run_once_key = $1`, pendingKey)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						server.Raise(result.Scan(&argsJson, &runAt))
						found = true
					}
				})
			})
			if !found {
				t.Errorf("%s: no next run is scheduled, so the chain has ended", step.name)
				continue
			}
			runAt = runAt.UTC()
			if earliest, latest := step.wantRunAt(before), step.wantRunAt(ended); runAt.Before(earliest) || runAt.After(latest) {
				t.Errorf("%s: the next run is due at %s, not from %s to %s", step.name, runAt, earliest, latest)
			}
			if got, want := quotaChainArgs(t, argsJson), quotaChainArgs(t, step.wantArgs(runAt)); got != want {
				t.Errorf("%s: the next run takes %s, not %s", step.name, got, want)
			}
		}
	})
}

// Args as one line of JSON with sorted keys, from the value or from the JSON a row holds.
func quotaChainArgs(t testing.TB, args any) string {
	t.Helper()
	argsJson, ok := args.([]byte)
	if !ok {
		var err error
		if argsJson, err = json.Marshal(args); err != nil {
			t.Fatal(err)
		}
	}
	fields := map[string]any{}
	if err := json.Unmarshal(argsJson, &fields); err != nil {
		t.Fatalf("args %q: %s", argsJson, err)
	}
	sorted, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(sorted)
}
