package taskworker

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
	"github.com/urnetwork/server/v2026/taskworker/work"
)

// The production worker registers the site watch (CLOUDFLARE.md G14's
// outside probe, in the xops repo); the subnet operator's workload, which
// serves none of our sites, does not.
func TestSiteWatchIsRegistered(t *testing.T) {
	functionName := task.NewTaskTarget(work.SiteWatch).TargetFunctionName()
	for _, c := range []struct {
		profile WorkloadProfile
		want    bool
	}{
		{profile: WorkloadProfileProduction, want: true},
		{profile: WorkloadProfileSubnetOperator, want: false},
	} {
		worker, err := InitTaskWorkerForProfile(context.Background(), nil, c.profile)
		if err != nil {
			t.Fatal(err)
		}
		if worker.HasTarget(functionName) != c.want {
			t.Errorf("profile %q registers %s: %t, want %t", c.profile, functionName, !c.want, c.want)
		}
		worker.Close()
	}
}

// Startup schedules the watch one cadence out. A restart keeps the pending
// run's time and its arguments, the checks, successes and certificate
// expiries the watch carries from run to run.
func TestSiteWatchIsScheduledAtStartup(t *testing.T) {
	t.Setenv("WARP_DOMAIN", "site-watch.example")
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		controller.SetStConfig(&controller.StConfig{Enabled: false})
		defer controller.SetStConfig(nil)

		functionName := task.NewTaskTarget(work.SiteWatch).TargetFunctionName()
		readSchedule := func() (count int, runAt *time.Time, argsJson string) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT count(*), max(run_at), coalesce(max(args_json::text), '') FROM pending_task WHERE function_name = $1`,
					functionName,
				).Scan(&count, &runAt, &argsJson))
			})
			return
		}

		cadence := work.DefaultSiteWatchSettings().Cadence
		beforeInit := server.NowUtc()
		if err := InitTasksForProfile(ctx, WorkloadProfileProduction); err != nil {
			t.Fatal(err)
		}
		afterInit := server.NowUtc()
		count, runAt, _ := readSchedule()
		if count != 1 || runAt == nil || runAt.Before(beforeInit.Add(cadence)) || afterInit.Add(cadence).Before(*runAt) {
			t.Fatalf("startup scheduled %d runs of %s at %v, want one %s after %s", count, functionName, runAt, cadence, beforeInit)
		}

		// the pending run carries state, as a post schedules it
		succeededAt := time.Date(2026, 12, 9, 11, 50, 0, 0, time.UTC)
		notAfter := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE function_name = $1`, functionName))
			clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
			defer clientSession.Cancel()
			task.ScheduleTaskInTx(tx, work.SiteWatch, &work.SiteWatchArgs{
				Targets: map[string]*work.SiteWatchTargetState{
					"www.example": {
						CheckedAt:           succeededAt.Add(5 * time.Minute),
						Outcome:             "status",
						StatusCode:          503,
						SucceededAt:         succeededAt,
						WatchedSince:        succeededAt.Add(-time.Hour),
						CertificateNotAfter: notAfter,
					},
				},
			}, clientSession, task.RunOnce("site_watch"), task.RunAt(server.NowUtc().Add(time.Minute)))
		})
		_, pendingRunAt, _ := readSchedule()
		if err := InitTasksForProfile(ctx, WorkloadProfileProduction); err != nil {
			t.Fatal(err)
		}
		restartCount, restartRunAt, argsJson := readSchedule()
		var args work.SiteWatchArgs
		if err := json.Unmarshal([]byte(argsJson), &args); err != nil {
			t.Fatal(err)
		}
		state := args.Targets["www.example"]
		if restartCount != 1 || restartRunAt == nil || pendingRunAt == nil || !restartRunAt.Equal(*pendingRunAt) ||
			state == nil || !state.SucceededAt.Equal(succeededAt) || state.StatusCode != 503 || !state.CertificateNotAfter.Equal(notAfter) {
			t.Fatalf("a restart left %d site watch runs at %v with %s", restartCount, restartRunAt, argsJson)
		}
	})
}
