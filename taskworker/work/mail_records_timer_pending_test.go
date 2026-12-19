//go:build sidecar_pending

// Exercise a nondefault mail DNS worker timeout in the real pending task row.
package work

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// A custom worker budget must reach the scheduled task and leave the default unchanged.
func TestMailDnsWorkerUsesItsConfiguredTimeout(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		client := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer client.Cancel()
		settings := model.DefaultMailDnsSettings()
		settings.WorkerTimeout = 113 * time.Second
		name := task.NewTaskTargetWithPost(MailRecords, MailRecordsPost).TargetFunctionName()
		server.Tx(ctx, func(tx server.PgTx) {
			scheduleMailRecords(client, tx, nil, server.NowUtc(), settings)
			var seconds int
			server.Raise(tx.QueryRow(ctx, "SELECT run_max_time_seconds FROM pending_task WHERE function_name=$1 AND run_once_key=$2", name, task.RunOnce("mail_records").String()).Scan(&seconds))
			if seconds != 113 || model.DefaultMailDnsSettings().WorkerTimeout != 15*time.Minute {
				t.Fatalf("wrong worker timeout %d", seconds)
			}
		})
	})
}
