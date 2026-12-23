// Database-backed checks of who goes on with a day of the free grant that
// stopped: the daily run itself, the check half an hour into the day, and
// `bringyourctl refresh-transfer-balances` (model/free_grant_day_model.go).
package controller

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The check runs half an hour into the day, strictly after now.
func TestNextCheckFreeTransferBalancesTime(t *testing.T) {
	check := time.Date(2026, 12, 23, 0, 30, 0, 0, time.UTC)
	for _, c := range []struct {
		now  time.Time
		want time.Time
	}{
		{now: check.Add(-30 * time.Minute), want: check},
		{now: check.Add(-time.Nanosecond), want: check},
		{now: check, want: check.AddDate(0, 0, 1)},
		{now: check.Add(23 * time.Hour), want: check.AddDate(0, 0, 1)},
	} {
		if got := nextCheckFreeTransferBalancesTime(c.now); !got.Equal(c.want) {
			t.Errorf("the check after %s is at %s, want %s", c.now, got, c.want)
		}
	}
}

// The network's free grants, of every day.
func freeGrantDayTestCount(ctx context.Context, networkIds []server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM transfer_balance WHERE network_id = ANY($1) AND grant_kind = $2`,
			networkIds,
			model.GrantKindFree,
		).Scan(&count))
	})
	return
}

// Leaves today half granted: the first network done, the cursor on it, and no
// grant for the rest.
func freeGrantDayTestStop(ctx context.Context, networkIds []server.Id) {
	startTime, _ := model.FreeGrantWindow(server.NowUtc())
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE transfer_balance_grant_progress
				SET pass = 1, cursor_network_id = $2, scanned_count = 1, granted_count = 1, complete_time = NULL
				WHERE start_time = $1
			`,
			startTime,
			networkIds[0],
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM transfer_balance WHERE start_time = $1 AND network_id = ANY($2)`,
			startTime,
			networkIds[1:],
		))
	})
}

func freeGrantDayTestEnv(t *testing.T, run func(t testing.TB, clientSession *session.ClientSession, networkIds []server.Id)) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		config := model.Pro()
		previousConfig := *config
		defer func() { *config = previousConfig }()
		config.Free.Data, config.Free.DataPeriod = 100, 24*time.Hour
		config.ReferralBonus, config.ReferredBonus, config.MaxReferrals = 200, 300, 10

		networkIds := []server.Id{}
		for range 3 {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "freeday-"+networkId.String(), server.NewId())
			networkIds = append(networkIds, networkId)
		}
		clientSession := session.NewLocalClientSession(ctx, "", nil)
		defer clientSession.Cancel()
		run(t, clientSession, networkIds)
	})
}

// A day whose run ended early is finished by the check. While the daily run is
// due, running or waiting for a retry, the check adds nothing and looks again
// soon: a worker of an earlier release may hold the whole day in an uncommitted
// transaction. A finished run's row, for the next day, does not stop it.
func TestCheckFreeTransferBalancesFinishesAStoppedDay(t *testing.T) {
	freeGrantDayTestEnv(t, func(t testing.TB, clientSession *session.ClientSession, networkIds []server.Id) {
		ctx := clientSession.Ctx
		RefreshFreeTransferBalancesIfIdle(clientSession)
		freeGrantDayTestStop(ctx, networkIds)
		connect.AssertEqual(t, freeGrantDayTestCount(ctx, networkIds), 1)

		startTime, _ := model.FreeGrantWindow(server.NowUtc())
		check := func() *CheckFreeTransferBalancesResult {
			result, err := CheckFreeTransferBalances(&CheckFreeTransferBalancesArgs{}, clientSession)
			connect.AssertEqual(t, err, nil)
			return result
		}
		// when the check that its Post scheduled is due
		nextCheck := func(result *CheckFreeTransferBalancesResult) (runAt time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				connect.AssertEqual(t, CheckFreeTransferBalancesPost(&CheckFreeTransferBalancesArgs{}, result, clientSession, tx), nil)
				server.Raise(tx.QueryRow(
					ctx,
					`DELETE FROM pending_task WHERE run_once_key = $1 RETURNING run_at`,
					task.RunOnce("check_free_transfer_balances").String(),
				).Scan(&runAt))
			})
			return
		}
		scheduleRun := func(runAt time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`DELETE FROM pending_task WHERE run_once_key = $1`,
					refreshFreeTransferBalancesRunOnce().String(),
				))
				task.ScheduleTaskInTx(
					tx,
					RefreshFreeTransferBalances,
					&RefreshFreeTransferBalancesArgs{},
					clientSession,
					refreshFreeTransferBalancesRunOnce(),
					task.RunAt(runAt),
				)
			})
		}

		// due since the day's start, and waiting for a retry later in the day
		for _, runAt := range []time.Time{startTime, startTime.Add(24*time.Hour - time.Second)} {
			scheduleRun(runAt)
			result := check()
			connect.AssertEqual(t, result.Done, false)
			connect.AssertEqual(t, freeGrantDayTestCount(ctx, networkIds), 1)
			connect.AssertEqual(t, nextCheck(result).Before(server.NowUtc().Add(10*time.Minute)), true)
		}

		scheduleRun(startTime.AddDate(0, 0, 1))
		result := check()
		connect.AssertEqual(t, result.Done, true)
		connect.AssertEqual(t, freeGrantDayTestCount(ctx, networkIds), 3)
		connect.AssertEqual(t, nextCheck(result), nextCheckFreeTransferBalancesTime(server.NowUtc()))
		connect.AssertEqual(t, check().Done, true)
		connect.AssertEqual(t, freeGrantDayTestCount(ctx, networkIds), 3)
	})
}

// A day no run has begun, because the run's chain was lost, is granted by the
// check.
func TestCheckFreeTransferBalancesGrantsADayNoRunBegan(t *testing.T) {
	freeGrantDayTestEnv(t, func(t testing.TB, clientSession *session.ClientSession, networkIds []server.Id) {
		result, err := CheckFreeTransferBalances(&CheckFreeTransferBalancesArgs{}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Done, true)
		connect.AssertEqual(t, freeGrantDayTestCount(clientSession.Ctx, networkIds), 3)
	})
}

// `bringyourctl refresh-transfer-balances` goes on with a stopped day and repairs a
// complete one. It gave every network a second day on each call.
func TestRefreshFreeTransferBalancesIfIdleNeverGrantsTwice(t *testing.T) {
	freeGrantDayTestEnv(t, func(t testing.TB, clientSession *session.ClientSession, networkIds []server.Id) {
		ctx := clientSession.Ctx
		for range 2 {
			connect.AssertEqual(t, RefreshFreeTransferBalancesIfIdle(clientSession).Complete(), true)
			connect.AssertEqual(t, freeGrantDayTestCount(ctx, networkIds), 3)
		}
		freeGrantDayTestStop(ctx, networkIds)
		connect.AssertEqual(t, RefreshFreeTransferBalancesIfIdle(clientSession).GrantedCount, int64(3))
		connect.AssertEqual(t, freeGrantDayTestCount(ctx, networkIds), 3)

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM transfer_balance WHERE network_id = $1`, networkIds[0]))
		})
		connect.AssertEqual(t, RefreshFreeTransferBalancesIfIdle(clientSession).RepairedCount, int64(1))
		connect.AssertEqual(t, freeGrantDayTestCount(ctx, networkIds), 3)

		// after the network's sign-up or first refresh, too
		connect.AssertEqual(t, AddRefreshTransferBalance(ctx, networkIds[0]), nil)
		connect.AssertEqual(t, freeGrantDayTestCount(ctx, networkIds), 3)
	})
}

// The same command gives the referral grant only when no run is scheduled and the
// last recorded grant ran out. It gave a second period on each call.
func TestRefreshReferralTransferBalancesOnlyWhenLapsed(t *testing.T) {
	freeGrantDayTestEnv(t, func(t testing.TB, clientSession *session.ClientSession, networkIds []server.Id) {
		ctx := clientSession.Ctx
		code := model.CreateNetworkReferralCode(ctx, networkIds[0])
		connect.AssertNotEqual(t, model.CreateNetworkReferral(ctx, networkIds[1], code.ReferralCode), nil)
		// a link made under the referral terms pays once its referee uses the app
		model.Testing_QualifyReferralReferee(ctx, networkIds[1], server.NowUtc())
		grants := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT COUNT(*) FROM transfer_balance WHERE grant_kind = $1`,
					model.GrantKindReferral,
				).Scan(&count))
			})
			return
		}

		server.Tx(ctx, func(tx server.PgTx) {
			ScheduleRefreshReferralTransferBalances(clientSession, tx)
		})
		connect.AssertEqual(t, RefreshReferralTransferBalancesIfLapsed(clientSession), false)
		connect.AssertEqual(t, grants(), 0)

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`DELETE FROM pending_task WHERE run_once_key = $1`,
				refreshReferralTransferBalancesRunOnce().String(),
			))
		})
		connect.AssertEqual(t, RefreshReferralTransferBalancesIfLapsed(clientSession), true)
		connect.AssertEqual(t, grants(), 2)
		connect.AssertEqual(t, RefreshReferralTransferBalancesIfLapsed(clientSession), false)
		connect.AssertEqual(t, grants(), 2)
	})
}
