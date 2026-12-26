package taskworker

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/task"
	"github.com/urnetwork/server/v2026/taskworker/work"
)

// The production worker registers the upload retention (feedback log rows and
// files, crash reports); the subnet operator's workload, which serves neither,
// does not.
func TestRemoveExpiredUploadsIsRegistered(t *testing.T) {
	functionName := task.NewTaskTarget(work.RemoveExpiredUploads).TargetFunctionName()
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

// Startup schedules the upload retention one cadence out, once.
func TestRemoveExpiredUploadsIsScheduledAtStartup(t *testing.T) {
	t.Setenv("WARP_DOMAIN", "upload-retention.example")
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		controller.SetStConfig(&controller.StConfig{Enabled: false})
		defer controller.SetStConfig(nil)

		functionName := task.NewTaskTarget(work.RemoveExpiredUploads).TargetFunctionName()
		beforeInit := server.NowUtc()
		if err := InitTasksForProfile(ctx, WorkloadProfileProduction); err != nil {
			t.Fatal(err)
		}
		afterInit := server.NowUtc()
		var count int
		var runAt *time.Time
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT count(*), max(run_at) FROM pending_task WHERE function_name = $1`,
				functionName,
			).Scan(&count, &runAt))
		})
		cadence := work.DefaultRemoveExpiredUploadsSettings().Cadence
		if count != 1 || runAt == nil || runAt.Before(beforeInit.Add(cadence).Add(-time.Second)) || afterInit.Add(cadence).Before(*runAt) {
			t.Fatalf("startup scheduled %d runs of %s at %v, want one %s after %s", count, functionName, runAt, cadence, beforeInit)
		}
	})
}
