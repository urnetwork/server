package task

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

type removedTargetArgs struct{}
type removedTargetResult struct{}

func removedTargetTask(args *removedTargetArgs, clientSession *session.ClientSession) (*removedTargetResult, error) {
	return &removedTargetResult{}, nil
}

func survivorTargetTask(args *removedTargetArgs, clientSession *session.ClientSession) (*removedTargetResult, error) {
	return &removedTargetResult{}, nil
}

// TestRemovePendingTasksForFunction covers the reaper for targets deleted
// from the codebase (wired into taskworker InitTasks): rows for the named
// function are removed — claimed or not — and rows for other functions are
// untouched. Without the reaper such rows error with ErrTargetNotFound and
// reschedule on the clamped skew backoff forever.
func TestRemovePendingTasksForFunction(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()

		var removedName string
		var survivorTaskId server.Id
		server.Tx(ctx, func(tx server.PgTx) {
			removedTaskId := ScheduleTaskInTx(tx, removedTargetTask, &removedTargetArgs{}, clientSession)
			survivorTaskId = ScheduleTaskInTx(tx, survivorTargetTask, &removedTargetArgs{}, clientSession)

			result, err := tx.Query(ctx,
				`SELECT function_name FROM pending_task WHERE task_id = $1`,
				removedTaskId,
			)
			server.WithPgResult(result, err, func() {
				connect.AssertEqual(t, result.Next(), true)
				server.Raise(result.Scan(&removedName))
			})
		})
		connect.AssertNotEqual(t, removedName, "")

		var removedCount int64
		server.Tx(ctx, func(tx server.PgTx) {
			removedCount = RemovePendingTasksForFunctionInTx(ctx, tx, removedName)
		})
		connect.AssertEqual(t, removedCount, int64(1))

		countByTaskId := func(taskId server.Id) (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx,
					`SELECT COUNT(*) FROM pending_task WHERE task_id = $1`,
					taskId,
				)
				server.WithPgResult(result, err, func() {
					connect.AssertEqual(t, result.Next(), true)
					server.Raise(result.Scan(&count))
				})
			})
			return
		}

		var removedRemaining int
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx,
				`SELECT COUNT(*) FROM pending_task WHERE function_name = $1`,
				removedName,
			)
			server.WithPgResult(result, err, func() {
				connect.AssertEqual(t, result.Next(), true)
				server.Raise(result.Scan(&removedRemaining))
			})
		})
		connect.AssertEqual(t, removedRemaining, 0)
		connect.AssertEqual(t, countByTaskId(survivorTaskId), 1)

		// idempotent on an already-clean table
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, RemovePendingTasksForFunctionInTx(ctx, tx, removedName), int64(0))
		})
	})
}

type retiredChainArgs struct{}
type retiredChainResult struct{}

// A pass sends on started, then waits for release.
var retiredChainStarted chan struct{}
var retiredChainRelease chan struct{}

func retiredChainPass(args *retiredChainArgs, clientSession *session.ClientSession) (*retiredChainResult, error) {
	retiredChainStarted <- struct{}{}
	select {
	case <-retiredChainRelease:
		return &retiredChainResult{}, nil
	case <-clientSession.Ctx.Done():
		return nil, clientSession.Ctx.Err()
	}
}

func retiredChainPassPost(args *retiredChainArgs, result *retiredChainResult, clientSession *session.ClientSession, tx server.PgTx) error {
	scheduleRetiredChainInTx(clientSession, tx)
	return nil
}

func scheduleRetiredChainInTx(clientSession *session.ClientSession, tx server.PgTx) server.Id {
	return ScheduleTaskInTx(tx, retiredChainPass, &retiredChainArgs{}, clientSession,
		RunOnce("retired_chain"), RunAt(server.NowUtc().Add(-time.Hour)), MaxTime(2*time.Minute))
}

// A deploy retires a chain while an older worker still runs one of its passes.
// The reap takes the row of the running pass, so that worker's completion finds
// no owner: it writes nothing and its post does not bring the chain back.
func TestRetiredChainDoesNotReturnFromARunningPass(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		retiredChainStarted = make(chan struct{}, 1)
		retiredChainRelease = make(chan struct{}, 1)

		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		olderWorker := NewTaskWorkerWithDefaults(ctx)
		defer olderWorker.Close()
		target := NewTaskTargetWithPost(retiredChainPass, retiredChainPassPost)
		olderWorker.AddTargets(target)

		chainTaskIds := func() (taskIds []server.Id) {
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx,
					`SELECT task_id FROM pending_task WHERE function_name = $1`,
					target.TargetFunctionName(),
				)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var taskId server.Id
						server.Raise(result.Scan(&taskId))
						taskIds = append(taskIds, taskId)
					}
				})
			})
			return
		}

		var firstTaskId server.Id
		server.Tx(ctx, func(tx server.PgTx) {
			firstTaskId = scheduleRetiredChainInTx(clientSession, tx)
		})

		// without the reap a pass schedules the next one
		retiredChainRelease <- struct{}{}
		finishedTaskIds, rescheduledTaskIds, postRescheduledTaskIds, err := olderWorker.EvalTasks(1)
		<-retiredChainStarted
		if err != nil || len(finishedTaskIds) != 1 || finishedTaskIds[0] != firstTaskId || len(rescheduledTaskIds)+len(postRescheduledTaskIds) != 0 {
			t.Fatalf("the first pass: finished %v, rescheduled %v and %v, %v", finishedTaskIds, rescheduledTaskIds, postRescheduledTaskIds, err)
		}
		successorIds := chainTaskIds()
		if len(successorIds) != 1 || successorIds[0] == firstTaskId {
			t.Fatalf("after the first pass the chain has the rows %v, want one successor", successorIds)
		}

		evaluated := make(chan any, 1)
		go func() {
			evaluated <- server.HandleError(func() { olderWorker.EvalTasks(1) })
		}()
		select {
		case <-retiredChainStarted:
		case failure := <-evaluated:
			t.Fatalf("the second pass did not start: %v", failure)
		case <-time.After(time.Minute):
			t.Fatal("the second pass did not start in a minute")
		}

		var removedCount int64
		server.Tx(ctx, func(tx server.PgTx) {
			removedCount = RemovePendingTasksForFunctionInTx(ctx, tx, target.TargetFunctionName())
		}, server.TxReadCommitted)
		connect.AssertEqual(t, removedCount, int64(1))

		retiredChainRelease <- struct{}{}
		failure := <-evaluated
		if cause, _ := failure.(error); !errors.Is(cause, errTaskClaimOwnership) {
			t.Fatalf("the running pass ended with %v, want %v", failure, errTaskClaimOwnership)
		}
		if taskIds := chainTaskIds(); len(taskIds) != 0 {
			t.Fatalf("the chain came back with the rows %v", taskIds)
		}
		if finished := GetFinishedTasks(ctx, successorIds...); len(finished) != 0 {
			t.Fatal("the running pass was recorded as finished without its row")
		}
	})
}
