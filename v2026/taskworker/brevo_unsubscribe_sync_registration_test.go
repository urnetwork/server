package taskworker

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/task"
)

// The production worker registers the daily pass over the unsubscribes Brevo
// keeps, and its startup schedules one a delay out. The fleet has one pass
// pending however many workers start.
func TestBrevoUnsubscribeSyncIsScheduledAtStartup(t *testing.T) {
	t.Setenv("WARP_DOMAIN", "brevo-unsubscribe-sync.example")
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		controller.SetStConfig(&controller.StConfig{Enabled: false})
		defer controller.SetStConfig(nil)
		worker := InitTaskWorker(ctx)
		defer worker.Close()
		functionName := task.NewTaskTarget(controller.BrevoUnsubscribeSync).TargetFunctionName()
		if !worker.HasTarget(functionName) {
			t.Fatalf("the production worker does not register %s", functionName)
		}
		readSchedule := func() (count int, runAt *time.Time) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT count(*), max(run_at) FROM pending_task WHERE function_name = $1`,
					functionName,
				).Scan(&count, &runAt))
			})
			return
		}

		delay := controller.DefaultBrevoUnsubscribeSyncSettings().StartDelay
		beforeInit := server.NowUtc()
		if err := InitTasksForProfile(ctx, WorkloadProfileProduction); err != nil {
			t.Fatal(err)
		}
		afterInit := server.NowUtc()
		count, runAt := readSchedule()
		if count != 1 || runAt == nil || runAt.Before(beforeInit.Add(delay)) || afterInit.Add(delay).Before(*runAt) {
			t.Fatalf("startup scheduled %d passes at %v, want one %s after %s", count, runAt, delay, beforeInit)
		}
		if err := InitTasksForProfile(ctx, WorkloadProfileProduction); err != nil {
			t.Fatal(err)
		}
		if restartCount, restartRunAt := readSchedule(); restartCount != 1 || restartRunAt == nil || !restartRunAt.Equal(*runAt) {
			t.Fatalf("a second worker's start left %d passes at %v, want the one at %s", restartCount, restartRunAt, *runAt)
		}
	})
}
