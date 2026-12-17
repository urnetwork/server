// Test the UTC scheduling boundary and fail-closed path without a wall clock.
package controller

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// A delayed task from yesterday cannot make up a missed day.
func TestEarlyAccessAdmitSchedule(t *testing.T) {
	config, err := model.ParseEarlyAccessConfig([]byte(`programs:
  sidecar: {mode: dry_run, run_at_utc: "15:00"}
  later: {mode: dry_run, run_at_utc: "18:00"}`), model.DefaultEarlyAccessSettings())
	if err != nil {
		t.Fatal(err)
	}
	defer model.Testing_SetEarlyAccessConfig(config)()
	at := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	if !nextEarlyAccessAdmitAt(at.Add(-time.Second)).Equal(at) ||
		!nextEarlyAccessAdmitAt(at).Equal(at.Add(3*time.Hour)) ||
		!nextEarlyAccessAdmitAt(at.Add(3*time.Hour)).Equal(at.AddDate(0, 0, 1)) {
		t.Fatal("wrong next UTC run")
	}
	result, err := earlyAccessAdmitAt(&EarlyAccessAdmitArgs{At: at}, nil, at.AddDate(0, 0, 1))
	if err != nil || len(result.Runs) != 0 {
		t.Fatalf("missed day result %+v, %v", result, err)
	}
	defer model.Testing_SetEarlyAccessConfig(&model.EarlyAccessConfig{})()
	if !nextEarlyAccessAdmitAt(at).IsZero() {
		t.Fatal("absent config scheduled work")
	}
}

// The real task queue contains one scheduled job even after two startup
// passes. Running its stored arguments records exactly one dry-run row.
func TestEarlyAccessDailyWorkerScheduleAndRun(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		cfg, err := model.ParseEarlyAccessConfig([]byte("programs:\n  sidecar: {mode: dry_run, run_at_utc: \"15:00\", daily_admit: 25, max_members: 90}\n"), model.DefaultEarlyAccessSettings())
		if err != nil {
			t.Fatal(err)
		}
		defer model.Testing_SetEarlyAccessConfig(cfg)()
		client := session.Testing_CreateClientSession(ctx, nil)
		at := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
		var raw []byte
		var scheduled time.Time
		server.Tx(ctx, func(tx server.PgTx) {
			for range 2 {
				ScheduleEarlyAccessAdmit(client, tx, at.Add(-time.Hour))
			}
			server.Raise(tx.QueryRow(ctx, "SELECT args_json,run_at FROM pending_task WHERE run_once_key=$1", task.RunOnce("early_access_admit").String()).Scan(&raw, &scheduled))
		})
		var args EarlyAccessAdmitArgs
		if err := json.Unmarshal(raw, &args); err != nil || !scheduled.Equal(at) || !args.At.Equal(at) {
			t.Fatalf("scheduled %s %s, %v", raw, scheduled, err)
		}
		result, err := earlyAccessAdmitAt(&args, client, at)
		if err != nil || len(result.Runs) != 1 || result.Runs[0].Mode != model.EarlyAccessModeDryRun || result.Runs[0].Finished {
			t.Fatalf("run %+v %v", result, err)
		}
		repeated, err := earlyAccessAdmitAt(&args, client, at)
		if err != nil || len(repeated.Runs) != 1 || !repeated.Runs[0].Finished {
			t.Fatalf("repeat %+v %v", repeated, err)
		}
	})
}
