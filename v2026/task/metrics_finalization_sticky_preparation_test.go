package task

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/urnetwork/server/v2026"
)

// A connection-class Post failure quarantines the borrowed session. Its next
// finalization fails preparation without another admission or Post call.
func TestTaskFinalizationStickySessionReportsPreparationWithoutAnotherAdmission(t *testing.T) {
	runOnceGenerationEnv(t, func(t testing.TB, ctx context.Context) {
		worker, guard, owner, ids, _, results := runOnceGenerationClaimResults(t, ctx, false)
		defer worker.Close()
		defer guard.release()
		defer owner.Cancel()
		worker.AddTargets(&finalizationPhaseOwnedTarget{Target: NewTaskTarget(runOnceGenerationWork)})
		result := results[0]
		name := worker.metricName(result.task.FunctionName)
		const postCause = "postgres_connection"
		post := taskFinalizationPhaseErrorsTotal.WithLabelValues(name, "transactional_post", postCause)
		preparation := taskFinalizationPhaseErrorsTotal.WithLabelValues(name, "preparation", "other")
		admission := taskFinalizationPhaseErrorsTotal.WithLabelValues(name, "admission", "other")
		acquire := taskFinalizationPhaseErrorsTotal.WithLabelValues(name, "ownership_acquire", "other")
		connectionAttempts := taskFinalizationErrorsTotal.WithLabelValues(name, postCause)
		otherAttempts := taskFinalizationErrorsTotal.WithLabelValues(name, "other")
		beforePost, beforePreparation := testutil.ToFloat64(post), testutil.ToFloat64(preparation)
		beforeAdmission, beforeAcquire := testutil.ToFloat64(admission), testutil.ToFloat64(acquire)
		beforeConnection, beforeOther := testutil.ToFloat64(connectionAttempts), testutil.ToFloat64(otherAttempts)
		admissionAttempts := func() float64 {
			total := float64(0)
			for _, stage := range []string{"unknown", "precheck", "probe", "cleanup", "acknowledged_busy_wait"} {
				for _, cause := range []string{"other", "deadline", postCause} {
					total += testutil.ToFloat64(taskFinalizationAdmissionErrorsTotal.WithLabelValues(name, stage, cause))
				}
			}
			return total
		}
		beforeAdmissionAttempts := admissionAttempts()
		pending := GetTasks(ctx, ids...)[ids[0]]
		if pending == nil || pending.TaskId != ids[0] {
			t.Fatal("sticky preparation fixture lost its exact claimed task")
		}
		before := server.RaisePgResult(json.Marshal(pending))
		postCalls := 0
		postFailure := &pgconn.PgError{Code: pgerrcode.ConnectionFailure, Message: "synthetic borrowed Post connection failure"}
		result.runPost = func(server.PgTx) ([]server.PostFunction, error) {
			postCalls++
			panic(postFailure)
		}
		failure := server.HandleError(func() { worker.finalizeTaskWithGuard(result, guard) })
		uncertain := guard.completionSessionError()
		if failure != postFailure || uncertain == nil || taskExecutionErrorCause(uncertain) != "other" ||
			postCalls != 1 || ctx.Err() != nil || guard.conn.Conn().IsClosed() || guard.conn.Conn().PgConn().TxStatus() != 'I' ||
			testutil.ToFloat64(post) != beforePost+1 || testutil.ToFloat64(preparation) != beforePreparation ||
			testutil.ToFloat64(connectionAttempts) != beforeConnection+1 || testutil.ToFloat64(otherAttempts) != beforeOther {
			t.Fatal("initial Post failure lost its connection event, source classifier, rollback or quarantine", failure, uncertain)
		}
		checkExecution := func(wantFree bool) {
			server.Db(ctx, func(probe server.PgConn) {
				var free bool
				server.Raise(probe.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, taskAdvisoryLockKey(ids[0])).Scan(&free))
				if free {
					server.RaisePgResult(probe.Exec(ctx, `SELECT pg_advisory_unlock($1)`, taskAdvisoryLockKey(ids[0])))
				}
				if free != wantFree {
					t.Fatal("sticky preparation changed execution custody before the caller's join")
				}
			}, server.OptNoRetry())
		}
		checkExecution(false)
		refused := server.HandleError(func() { worker.finalizeTaskWithGuard(result, guard) })
		after := server.RaisePgResult(json.Marshal(GetTasks(ctx, ids...)[ids[0]]))
		if refused != uncertain || guard.completionSessionError() != uncertain || postCalls != 1 ||
			testutil.ToFloat64(preparation) != beforePreparation+1 || testutil.ToFloat64(otherAttempts) != beforeOther+1 ||
			testutil.ToFloat64(post) != beforePost+1 || testutil.ToFloat64(connectionAttempts) != beforeConnection+1 ||
			testutil.ToFloat64(admission) != beforeAdmission || testutil.ToFloat64(acquire) != beforeAcquire ||
			!bytes.Equal(before, after) || len(GetFinishedTasks(ctx, ids...)) != 0 || admissionAttempts() != beforeAdmissionAttempts {
			t.Fatal("later full finalizer lost its separate preparation event or repeated durable work", refused)
		}
		checkExecution(false)
		// The body has returned and neither finalizer committed; ordinary caller
		// cleanup now owns the whole execution session and its retained locks.
		guard.release()
		checkExecution(true)
	})
}
