package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The award's row under its run-once key, with the columns its claim and its
// finishing transaction read.
type awardOperatorBlockPointsPendingRow struct {
	taskId            server.Id
	runAt             time.Time
	fromBlock         int64
	runOnceGeneration int64
	runOnceWakeAt     *time.Time
	claimGeneration   int64
	maxTimeSeconds    int
}

func readAwardOperatorBlockPointsPending(t testing.TB, ctx context.Context) []awardOperatorBlockPointsPendingRow {
	t.Helper()
	rows := []awardOperatorBlockPointsPendingRow{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					task_id,
					run_at,
					args_json,
					run_once_generation,
					run_once_wake_at,
					claim_generation,
					run_max_time_seconds
				FROM pending_task
				WHERE run_once_key = $1
			`,
			task.RunOnce(awardOperatorBlockPointsKey).String(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var row awardOperatorBlockPointsPendingRow
				var argsJson string
				server.Raise(result.Scan(
					&row.taskId,
					&row.runAt,
					&argsJson,
					&row.runOnceGeneration,
					&row.runOnceWakeAt,
					&row.claimGeneration,
					&row.maxTimeSeconds,
				))
				var args AwardOperatorBlockPointsArgs
				server.Raise(json.Unmarshal([]byte(argsJson), &args))
				row.fromBlock = args.FromBlock
				rows = append(rows, row)
			}
		})
	})
	return rows
}

func requireOneAwardOperatorBlockPointsPending(t testing.TB, ctx context.Context) awardOperatorBlockPointsPendingRow {
	t.Helper()
	rows := readAwardOperatorBlockPointsPending(t, ctx)
	if len(rows) != 1 {
		t.Fatalf("%d award tasks are pending, want 1", len(rows))
	}
	return rows[0]
}

// Seeds the award in a transaction of its own, as the taskworker's startup
// schedule does, and returns the clock readings on either side of it.
func seedAwardOperatorBlockPoints(ctx context.Context, clientSession *session.ClientSession) (before time.Time, after time.Time) {
	before = server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		ScheduleAwardOperatorBlockPoints(clientSession, tx)
	})
	after = server.NowUtc()
	return
}

// The root cause of the award that started after every taskworker roll
// (2026-11-29): the startup seed scheduled the award under its run-once key at
// the start plus operatorBlockPointsStartupDelay, and a run-once schedule
// merges into the pending row by the task package's rule that the earliest
// requested time wins (run_at = LEAST(pending, requested)). The next daily
// run, due at 12:00 UTC 24,957 s after the start, was due 15 minutes after it
// instead, so every roll started the award's hour of reads, and the next roll
// waited for it. A seed starts only a chain that has no task: the pending run
// keeps its time and its arguments, and the seed records no wake on it.
func TestAwardOperatorBlockPointsStartupSeedKeepsLaterRun(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()

		// the next daily run as the last run's post left it
		due := server.NowUtc().Add(24957 * time.Second)
		const fromBlock = int64(7)
		server.Tx(ctx, func(tx server.PgTx) {
			scheduleAwardOperatorBlockPoints(clientSession, tx, &AwardOperatorBlockPointsArgs{FromBlock: fromBlock}, due)
		})
		pending := requireOneAwardOperatorBlockPointsPending(t, ctx)

		seedAwardOperatorBlockPoints(ctx, clientSession)

		seeded := requireOneAwardOperatorBlockPointsPending(t, ctx)
		if !seeded.runAt.Equal(due) {
			t.Fatalf("the startup seed moved the pending award from %s to %s, %s earlier", due, seeded.runAt, due.Sub(seeded.runAt))
		}
		if seeded.taskId != pending.taskId || seeded.fromBlock != fromBlock {
			t.Fatalf("the startup seed replaced the pending award: task %s from block %d, want task %s from block %d", seeded.taskId, seeded.fromBlock, pending.taskId, fromBlock)
		}
		if seeded.runOnceGeneration != pending.runOnceGeneration || seeded.runOnceWakeAt != nil {
			t.Fatalf("the startup seed recorded a wake on the pending award: generation %d to %d, wake at %v", pending.runOnceGeneration, seeded.runOnceGeneration, seeded.runOnceWakeAt)
		}
	})
}

// The same merge while an award runs: the seed advanced the run-once generation
// and recorded a wake at the start plus 15 minutes. The finishing transaction
// schedules a successor at the recorded wake when the generation moved after
// its claim (task finishTaskOwnerInTx), and the successor merges with the next
// daily run that the run's own post schedules, earliest first, so the award ran
// again as soon as it finished. The seed leaves a run in flight alone.
func TestAwardOperatorBlockPointsStartupSeedKeepsRunInFlight(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()

		// a daily run that a worker claimed a minute ago, leased as a claim
		// leases it
		claimTime := server.NowUtc().Add(-time.Minute)
		const fromBlock = int64(7)
		server.Tx(ctx, func(tx server.PgTx) {
			scheduleAwardOperatorBlockPoints(clientSession, tx, &AwardOperatorBlockPointsArgs{FromBlock: fromBlock}, claimTime)
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE pending_task
					SET
						claim_time = $2,
						release_time = $3,
						run_once_wake_at = NULL,
						claim_generation = claim_generation + 1
					WHERE run_once_key = $1
				`,
				task.RunOnce(awardOperatorBlockPointsKey).String(),
				claimTime,
				claimTime.Add(task.TaskLeaseTimeout),
			))
			if tag.RowsAffected() != 1 {
				t.Fatalf("leased %d award tasks, want 1", tag.RowsAffected())
			}
		})
		claimed := requireOneAwardOperatorBlockPointsPending(t, ctx)

		seedAwardOperatorBlockPoints(ctx, clientSession)

		seeded := requireOneAwardOperatorBlockPointsPending(t, ctx)
		if seeded.runOnceGeneration != claimed.runOnceGeneration || seeded.runOnceWakeAt != nil {
			t.Fatalf("the startup seed queued a successor behind the award in flight: generation %d to %d, wake at %v", claimed.runOnceGeneration, seeded.runOnceGeneration, seeded.runOnceWakeAt)
		}
		if seeded.taskId != claimed.taskId || seeded.claimGeneration != claimed.claimGeneration ||
			!seeded.runAt.Equal(claimTime) || seeded.fromBlock != fromBlock {
			t.Fatal("the startup seed changed the award in flight")
		}
	})
}

// What the seed is for (operatorBlockPointsStartupDelay): a deploy picks up a
// missed run promptly. A chain with no task starts 15 minutes after the start,
// from the block open then. A run past due keeps its time, so the next claim
// runs it, and keeps its arguments. A pending run takes this binary's maximum
// run time, as the run-once merge gave it before, and never a shorter one.
func TestAwardOperatorBlockPointsStartupSeedStartsMissedRun(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		maxTimeSeconds := int(operatorBlockPointsMaxTime / time.Second)

		// no task: the seed starts the chain
		before, after := seedAwardOperatorBlockPoints(ctx, clientSession)
		started := requireOneAwardOperatorBlockPointsPending(t, ctx)
		if started.runAt.Before(before.Add(operatorBlockPointsStartupDelay)) || after.Add(operatorBlockPointsStartupDelay).Before(started.runAt) {
			t.Fatalf("the seed started the award at %s, want between %s and %s", started.runAt, before.Add(operatorBlockPointsStartupDelay), after.Add(operatorBlockPointsStartupDelay))
		}
		if started.fromBlock < int64(model.SubnetBlockNumber(before)) || int64(model.SubnetBlockNumber(after)) < started.fromBlock {
			t.Fatalf("the seed started the award from block %d, want the block open at the start", started.fromBlock)
		}
		if started.maxTimeSeconds != maxTimeSeconds {
			t.Fatalf("the seed started the award with a maximum run time of %d s, want %d s", started.maxTimeSeconds, maxTimeSeconds)
		}

		// a run past due that an earlier binary scheduled with a shorter
		// maximum run time
		missed := before.Add(-time.Hour)
		const fromBlock = int64(7)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE run_once_key = $1`, task.RunOnce(awardOperatorBlockPointsKey).String()))
			task.ScheduleTaskInTx(
				tx,
				AwardOperatorBlockPoints,
				&AwardOperatorBlockPointsArgs{FromBlock: fromBlock},
				clientSession,
				task.RunOnce(awardOperatorBlockPointsKey),
				task.RunAt(missed),
				task.MaxTime(time.Hour),
			)
		})
		pending := requireOneAwardOperatorBlockPointsPending(t, ctx)

		seedAwardOperatorBlockPoints(ctx, clientSession)

		seeded := requireOneAwardOperatorBlockPointsPending(t, ctx)
		if !seeded.runAt.Equal(missed) || seeded.taskId != pending.taskId || seeded.fromBlock != fromBlock {
			t.Fatalf("the seed changed the missed run: task %s at %s from block %d, want task %s at %s from block %d", seeded.taskId, seeded.runAt, seeded.fromBlock, pending.taskId, missed, fromBlock)
		}
		if seeded.maxTimeSeconds != maxTimeSeconds {
			t.Fatalf("the missed run's maximum run time is %d s, want this binary's %d s", seeded.maxTimeSeconds, maxTimeSeconds)
		}

		// a longer maximum run time stays
		longer := maxTimeSeconds + 3600
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE pending_task SET run_max_time_seconds = $2 WHERE run_once_key = $1`, task.RunOnce(awardOperatorBlockPointsKey).String(), longer))
		})
		seedAwardOperatorBlockPoints(ctx, clientSession)
		if kept := requireOneAwardOperatorBlockPointsPending(t, ctx); kept.maxTimeSeconds != longer || !kept.runAt.Equal(missed) {
			t.Fatalf("the seed shortened the pending run's maximum run time to %d s or moved it to %s", kept.maxTimeSeconds, kept.runAt)
		}
	})
}
