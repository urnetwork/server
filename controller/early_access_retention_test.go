// The real task queue receives only a wake-up for the controlled release.
// Run only in the isolated server test environment.
package controller

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// Enqueue once per release, carry the exact authority binding, and wake
// immediately on overdue restart. Neither a fixture nor a task grants access.
func TestEarlyAccessRetentionSchedule(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		client := session.Testing_CreateClientSession(ctx, nil)
		defer client.Cancel()
		const fixture = "programs:\n  sidecar: {mode: off, run_at_utc: \"15:00\", final_readout_utc: \"2026-01-15T03:04:05Z\"}\n"
		config, err := model.ParseEarlyAccessConfig([]byte(fixture), model.DefaultEarlyAccessSettings())
		if err != nil {
			t.Fatal(err)
		}
		defer model.Testing_SetEarlyAccessConfig(config)()
		readout := time.Date(2026, 1, 15, 3, 4, 5, 0, time.UTC)
		due := readout.Add(model.DefaultEarlyAccessSettings().ReadoutRetention)
		restored := due.Add(time.Hour)
		server.Tx(ctx, func(tx server.PgTx) {
			ScheduleEarlyAccessRetention(client, tx)
			scheduleEarlyAccessRetention(client, tx, nil, readout)
			var count int
			server.Raise(tx.QueryRow(ctx, "SELECT count(*) FROM pending_task WHERE function_name=$1", task.NewTaskTarget(EarlyAccessRetention).TargetFunctionName()).Scan(&count))
			if count != 0 {
				t.Fatal("a fixture or missing approval scheduled a deletion")
			}
			for _, test := range []struct {
				digest string
				now    time.Time
				want   time.Time
			}{
				{digest: config.Program(model.EarlyAccessProgramSidecar).Digest(), now: readout, want: due},
				{digest: strings.Repeat("a", 64), now: restored, want: restored},
			} {
				wake := &model.EarlyAccessReadout{Program: model.EarlyAccessProgramSidecar, ConfigDigest: test.digest, Readout: readout, Due: due}
				for range 2 {
					scheduleEarlyAccessRetention(client, tx, wake, test.now)
				}
				var raw []byte
				var at time.Time
				key := task.RunOnce("early_access_retention", wake.Program, test.digest).String()
				server.Raise(tx.QueryRow(ctx, "SELECT args_json, run_at FROM pending_task WHERE run_once_key=$1", key).Scan(&raw, &at))
				var received model.EarlyAccessReadout
				if err := json.Unmarshal(raw, &received); err != nil || received != *wake || !at.Equal(test.want) {
					t.Fatal("wrong retained task", received, at, err)
				}
				if result, err := EarlyAccessRetention(&received, client); err != nil || result == nil || result.Completed {
					t.Fatal("the task authorized itself", result, err)
				}
			}
			server.Raise(tx.QueryRow(ctx, "SELECT count(*) FROM pending_task WHERE function_name=$1", task.NewTaskTarget(EarlyAccessRetention).TargetFunctionName()).Scan(&count))
			if count != 2 {
				t.Fatal("expected two independent release wake-ups", count)
			}
		})
	})
}
