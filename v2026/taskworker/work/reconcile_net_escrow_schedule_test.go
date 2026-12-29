package work

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The next run starts 15 minutes after this one started, however short this
// run was, and at once after one that took longer; a run whose start is
// unknown counts as starting at its post. Scheduling 5 minutes after the end
// fails this.
func TestReconcileNetEscrowNextRunStartsFifteenMinutesAfterThisRunStarted(t *testing.T) {
	settings := model.DefaultNetEscrowReconcileSettings()
	if settings.RunStartInterval != 15*time.Minute {
		t.Fatalf("runs start at most every %s, want 15 minutes", settings.RunStartInterval)
	}
	start := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	cases := []struct {
		result ReconcileNetEscrowResult
		now    time.Time
		want   time.Time
	}{
		// a pass of a minute: 14 minutes after it ended
		{result: ReconcileNetEscrowResult{StartTime: start}, now: start.Add(time.Minute), want: start.Add(15 * time.Minute)},
		// a full pass of 10 minutes, as before the horizon
		{result: ReconcileNetEscrowResult{StartTime: start}, now: start.Add(10 * time.Minute), want: start.Add(15 * time.Minute)},
		// a pass longer than the interval is followed at once
		{result: ReconcileNetEscrowResult{StartTime: start}, now: start.Add(20 * time.Minute), want: start.Add(15 * time.Minute)},
		{result: ReconcileNetEscrowResult{}, now: start.Add(time.Minute), want: start.Add(16 * time.Minute)},
	}
	for i, c := range cases {
		if got := reconcileNetEscrowNextRunAt(&c.result, c.now, settings); !got.Equal(c.want) {
			t.Fatalf("case %d: the next run starts at %s, want %s", i, got, c.want)
		}
	}
}

// Post schedules the next run 15 minutes after this run started, with this
// run's horizon, and a taskworker scheduling the task again at startup moves
// neither.
func TestReconcileNetEscrowPostStartsTheNextRunAtMostEvery15Minutes(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()
		key := task.RunOnce("reconcile_net_escrow").String()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE run_once_key = $1`, key))
		})
		// a short run that started a minute ago; the database keeps times to
		// the microsecond
		start := server.NowUtc().Add(-time.Minute).Truncate(time.Microsecond)
		horizon := &model.NetEscrowReconcileHorizon{
			FullPassStartTime: start,
			EndedBeforeTime:   start.Add(-24 * time.Hour),
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(ReconcileNetEscrowPost(&ReconcileNetEscrowArgs{}, &ReconcileNetEscrowResult{Horizon: horizon, StartTime: start}, owner, tx))
		})
		read := func() (ReconcileNetEscrowArgs, time.Time) {
			var argsJson string
			var runAt time.Time
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT args_json, run_at FROM pending_task WHERE run_once_key = $1`, key).Scan(&argsJson, &runAt))
			})
			var args ReconcileNetEscrowArgs
			server.Raise(json.Unmarshal([]byte(argsJson), &args))
			return args, runAt
		}
		want := start.Add(15 * time.Minute)
		args, runAt := read()
		if !runAt.Equal(want) || args.Horizon == nil || !args.Horizon.EndedBeforeTime.Equal(horizon.EndedBeforeTime) || !args.Horizon.FullPassStartTime.Equal(start) {
			t.Fatalf("the next run is at %s with %+v, want %s with %+v", runAt, args.Horizon, want, horizon)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			ScheduleReconcileNetEscrow(owner, tx)
		})
		args, runAt = read()
		if !runAt.Equal(want) || args.Horizon == nil || !args.Horizon.EndedBeforeTime.Equal(horizon.EndedBeforeTime) {
			t.Fatalf("after a startup schedule the next run is at %s with %+v, want %s with %+v", runAt, args.Horizon, want, horizon)
		}
	})
}
