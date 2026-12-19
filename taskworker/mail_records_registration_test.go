// Check the mail records worker registration and startup schedule on both sides of the migration marker.
package taskworker_test

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/task"
	"github.com/urnetwork/server/taskworker"
	"github.com/urnetwork/server/taskworker/work"
)

// Only the production workload can pick up the recurring DNS check. A restart may not duplicate it.
func TestMailDnsWorkerRegistration(t *testing.T) {
	ctx := context.Background()
	name := task.NewTaskTargetWithPost(work.MailRecords, work.MailRecordsPost).TargetFunctionName()
	for _, profile := range []taskworker.WorkloadProfile{taskworker.WorkloadProfileProduction, taskworker.WorkloadProfileSubnetOperator} {
		worker, err := taskworker.InitTaskWorkerForProfile(ctx, nil, profile)
		if err != nil {
			t.Fatal(err)
		}
		registered := worker.HasTarget(name)
		worker.Close()
		if registered != (profile == taskworker.WorkloadProfileProduction) {
			t.Fatalf("profile %q has mail records target %v", profile, registered)
		}
	}

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		controller.SetStConfig(&controller.StConfig{Enabled: false})
		defer controller.SetStConfig(nil)
		var wantCount, wantSeconds int
		if server.SidecarMailDnsLinked() {
			wantCount = 1
			wantSeconds = int(model.DefaultMailDnsSettings().WorkerTimeout / time.Second)
		}
		for range 2 {
			taskworker.InitTaskScheduleForTest(ctx)
			var count, seconds int
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `
					SELECT COUNT(*), COALESCE(MAX(run_max_time_seconds), 0)
					FROM pending_task
					WHERE function_name = $1 AND run_once_key = $2
				`, name, task.RunOnce("mail_records").String()).Scan(&count, &seconds))
			})
			if count != wantCount || seconds != wantSeconds {
				t.Fatalf("mail records startup scheduled %d tasks for %ds, want %d for %ds", count, seconds, wantCount, wantSeconds)
			}
		}
	})
}
