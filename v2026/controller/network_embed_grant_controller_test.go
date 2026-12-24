package controller

// The Embed monthly grant sweep as the taskworker runs it: a month is keyed by
// its start (network_embed_grant.cycle_start_time), so neither a replay of the
// sweep after a lost handback nor a distinct run grants it a second time, and
// the sweep schedules its successor at the next hour or the next month's
// start.

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

func TestRefreshEmbedTransferBalancesGrantsEachMonthOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-embed-grant", server.NewId())
		startTime := server.NowUtc()
		// a term around now, so whatever month the runs fall in is in it
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_embed_grant (
						network_id,
						monthly_byte_count,
						start_time,
						end_time,
						create_time,
						update_time
					)
					VALUES ($1, $2, $3, $4, $3, $3)
				`,
				networkId,
				model.ByteCount(700),
				startTime.Add(-time.Hour),
				startTime.AddDate(0, 3, 0),
			))
		})
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()

		target := task.NewTaskTargetWithPost(RefreshEmbedTransferBalances, RefreshEmbedTransferBalancesPost)
		settings := task.DefaultTaskWorkerSettings()
		settings.ClaimRegisteredTargetsOnly = true
		worker := task.NewTaskWorker(ctx, settings)
		defer worker.Close()
		worker.AddTargets(target)

		// the months the runs can touch: one, or two when a month starts
		// during the test
		monthsTouched := func() int {
			startMonth, _ := model.EmbedGrantMonth(startTime)
			endMonth, _ := model.EmbedGrantMonth(server.NowUtc())
			if startMonth.Equal(endMonth) {
				return 1
			}
			return 2
		}
		verify := func() {
			server.Db(ctx, func(conn server.PgConn) {
				var rows int
				var total int64
				var conferring bool
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT count(*), COALESCE(sum(start_balance_byte_count), 0), COALESCE(bool_or(pro OR paid), false)
					FROM transfer_balance WHERE network_id = $1 AND grant_kind = $2`,
					networkId,
					model.GrantKindEmbed,
				).Scan(&rows, &total, &conferring))
				if rows < 1 || monthsTouched() < rows || total != int64(rows)*700 || conferring {
					t.Errorf("embed sweep duplicated or lost grants: rows=%d bytes=%d, pro or paid %t", rows, total, conferring)
				}
			})
		}

		id := task.ScheduleTask(RefreshEmbedTransferBalances, &RefreshEmbedTransferBalancesArgs{}, owner, task.RunAt(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)))
		if _, _, err := target.RunSpecific(ctx, task.GetTasks(ctx, id)[id]); err != nil {
			t.Fatal("first embed sweep failed", err)
		}
		verify()
		// the same row again, as after a lost handback
		finished, retried, posts, err := worker.EvalTasks(1)
		if err != nil || len(finished) != 1 || finished[0] != id || len(retried)+len(posts) != 0 {
			t.Fatal("embed sweep replay failed to complete", finished, retried, posts, err)
		}
		verify()
		server.Db(ctx, func(conn server.PgConn) {
			var pending int
			var runAt time.Time
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT count(*), COALESCE(max(run_at), '2000-01-01') FROM pending_task WHERE function_name = $1`,
				target.TargetFunctionName(),
			).Scan(&pending, &runAt))
			// scheduled by the post, at the next hour or the next month's
			// start after it
			if pending != 1 || !startTime.Before(runAt) || model.NextNetworkEmbedGrantSweepTime(server.NowUtc()).Before(runAt) {
				t.Fatal("embed sweep replay lost its successor", pending, runAt)
			}
		})
		// a distinct run in the same month grants nothing more
		newId := task.ScheduleTask(RefreshEmbedTransferBalances, &RefreshEmbedTransferBalancesArgs{}, owner, task.RunAt(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)))
		if _, _, err := target.RunSpecific(ctx, task.GetTasks(ctx, newId)[newId]); err != nil {
			t.Fatal("distinct embed sweep failed", err)
		}
		verify()
	})
}
