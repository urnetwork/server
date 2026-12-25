package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/urnetwork/server/v2026"
)

// Two invocations can end in the same bare retry-wait deadline even though
// different parts of the last store call accounted for the late return.
func TestCompetitionWorkerFenceReportsAttemptPhasesAtRetryWait(t *testing.T) {
	for _, test := range []struct {
		name                             string
		afterDeadline, rollback, release time.Duration
	}{
		{"late_statement", 1500 * time.Millisecond, 80 * time.Millisecond, 20 * time.Millisecond},
		{"late_cleanup", 100 * time.Millisecond, 900 * time.Millisecond, 600 * time.Millisecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, observation := ObserveCompetitionWorkerFailure(t.Context())
				settings := defaultCompetitionSupervisorWorkerFenceSettings()
				ticks := make(chan time.Time)
				settings.tickForTest = ticks
				wait, waits := settings.Retry.LockRetry.Wait, 0
				settings.Retry.LockRetry.Wait = func(ctx context.Context, delay time.Duration) error {
					waits++
					if waits == 1 {
						return wait(ctx, delay)
					}
					// Deterministically select the existing wait timeout branch.
					<-ctx.Done()
					return ctx.Err()
				}
				started := time.Now()
				runEntered, canceled, releaseRun := make(chan struct{}), make(chan struct{}), make(chan struct{})
				done := make(chan error, 1)
				calls := 0
				go func() {
					done <- runCompetitionSupervisorWorkerFenced(ctx, started.Add(time.Minute), settings, func(attempt context.Context) (time.Time, error) {
						calls++
						facts := attempt.Value(competitionWorkerFenceStoreAttemptKey{}).(*CompetitionWorkerFenceStoreAttempt)
						var timing server.DbTiming
						if calls == 1 {
							begin := time.Now()
							<-attempt.Done()
							timing.Phases[server.DbTimingAcquire].Duration = time.Since(begin)
							proof := competitionSupervisorAcquireFailure(fmt.Errorf("synthetic-private-pool-reply: %w", attempt.Err()))
							proof.transaction.AcquireAttempts = 1
							facts.recordDatabase(proof.phase, timing, 0, 0, proof.readPrefix, proof.transaction)
							return time.Time{}, proof
						}
						proof := competitionSupervisorReadLockFailure()
						proof.step = competitionSupervisorWorkerFenceRead
						// Simulate separately gated checkout, BEGIN, statement, and
						// cleanup with the same monotonic clock as the retry owner.
						const acquireTime, beginTime = 100 * time.Millisecond, 100 * time.Millisecond
						time.Sleep(acquireTime)
						timing.Phases[server.DbTimingAcquire].Duration = acquireTime
						time.Sleep(beginTime)
						timing.Phases[server.DbTimingBegin].Duration = beginTime
						read := newCompetitionSupervisorRenewObservation()
						read.step = proof.step
						var statementTime time.Duration
						read.workerFenceStatementTiming = &statementTime
						tx := read.observeReadPrefix(competitionHeartbeatDiagnosticTx{
							queryRow: func(context.Context, string, ...any) pgx.Row {
								time.Sleep(40 * time.Millisecond)
								return competitionHeartbeatDiagnosticRow(func(...any) error {
									<-attempt.Done()
									time.Sleep(test.afterDeadline)
									return attempt.Err()
								})
							},
						}, true)
						if err := tx.QueryRow(attempt, competitionSupervisorReadPrefixStatements(true)[0].sql).Scan(); err != context.DeadlineExceeded {
							return time.Time{}, err
						}
						proof.readPrefix = read.readPrefix
						time.Sleep(test.rollback)
						timing.Phases[server.DbTimingRollback].Duration = test.rollback
						time.Sleep(test.release)
						proof.transaction.LastRelease.PoolReturned = true
						facts.recordDatabase(proof.phase, timing, statementTime, test.release, proof.readPrefix, proof.transaction)
						return time.Time{}, proof
					}, func(work context.Context) error {
						close(runEntered)
						<-work.Done()
						close(canceled)
						<-releaseRun
						return work.Err()
					})
				}()
				<-runEntered
				ticks <- started
				<-canceled
				synctest.Wait()
				beforeJoin := observation.workerFenceOwner != nil
				close(releaseRun)
				err := <-done
				if beforeJoin || err != context.DeadlineExceeded || ctx.Err() != nil || calls != 2 || waits != 2 ||
					time.Since(started) != settings.Retry.Timeout {
					t.Fatalf("observing changed the owner outcome: prejoin=%v error=%v calls=%d waits=%d time=%v", beforeJoin, err, calls, waits, time.Since(started))
				}
				lines, marshalErr := MarshalCompetitionWorkerFailureReportLinesObserved(err, observation)
				if marshalErr != nil || len(lines) != 2 {
					t.Fatalf("missing rich and fallback reports: %v %d", marshalErr, len(lines))
				}
				if bytes.Contains(lines[0], []byte("store_attempts")) || bytes.Contains(lines[1], []byte("synthetic-private")) {
					t.Fatal("new fields or private database text escaped the wrong report")
				}
				report, decodeErr := DecodeCompetitionWorkerFailureReport(lines[1])
				if decodeErr != nil || report.WorkerFenceOwner == nil || report.DatabasePhase != server.DbOperationUnknown {
					t.Fatalf("wrong outer failure report: %+v %v", report, decodeErr)
				}
				owner := report.WorkerFenceOwner
				if owner.Boundary != uint8(competitionHeartbeatOwnerWaitError) || len(owner.StoreAttempts) != 2 || owner.TotalAtReturn.State != "deadline" ||
					owner.ParentAtReturn.State != "live" || owner.ConfirmedLeaseExpiryUnixNs != started.Add(time.Minute).UnixNano() {
					t.Fatalf("wrong owner: %+v", owner)
				}
				first, second := owner.StoreAttempts[0], owner.StoreAttempts[1]
				if first.Outcome != uint8(competitionHeartbeatStoreFailed) || first.DatabasePhase != server.DbOperationAcquire ||
					first.AcquireNs != uint64(settings.Retry.AttemptTimeout) || first.AcquireSucceeded != 0 || first.StatementsEntered != 0 || first.RollbackNs != 0 || first.ReleaseNs != 0 {
					t.Fatalf("first attempt was overwritten or fabricated: %+v", first)
				}
				wantStatementTime := settings.Retry.AttemptTimeout + test.afterDeadline - 200*time.Millisecond
				if second.Outcome != uint8(competitionHeartbeatStoreFailed) || second.DatabasePhase != server.DbOperationCallback || second.AcquireSucceeded != 1 ||
					second.StatementNs != uint64(wantStatementTime) || second.StatementsEntered != 1 || second.StatementsReturned != 1 || second.StatementsSucceeded != 0 ||
					second.RollbackNs != uint64(test.rollback) || second.ReleaseNs != uint64(test.release) || second.RollbackAcknowledged != 1 ||
					second.ReleaseDisposition != server.DbTxReleaseIdle || !second.PoolReturned || second.CleanupComplete {
					t.Fatalf("second attempt confused statement time with cleanup: %+v", second)
				}
				fallback, fallbackErr := DecodeCompetitionWorkerFailureReport(lines[0])
				owner.StoreAttempts = nil
				if fallbackErr != nil || fallback.WorkerFenceOwner == nil || len(fallback.WorkerFenceOwner.StoreAttempts) != 0 ||
					fallback.WorkerFenceOwner.Boundary != owner.Boundary || fallback.WorkerFenceOwner.AttemptAtReturn != owner.AttemptAtReturn {
					t.Fatalf("old decoder fallback changed the selected failure: %+v %v", fallback, fallbackErr)
				}
				copy := observation.workerFenceSnapshot(err)
				copy.StoreAttempts[0].DatabasePhase = 255
				if observation.workerFenceSnapshot(err).StoreAttempts[0].DatabasePhase != server.DbOperationAcquire {
					t.Fatal("returned attempt history aliases the stored record")
				}
				checkCompetitionWorkerFenceAttemptSchema(t, lines[1])
			})
		})
	}
}

func checkCompetitionWorkerFenceAttemptSchema(t *testing.T, content []byte) {
	t.Helper()
	for _, invalid := range []struct {
		key   string
		value any
	}{
		{"database_phase", 255}, {"acquire_ns", -1}, {"release_disposition", 255}, {"outcome", 0},
		{"statements_succeeded", 100}, {"raw_query", "synthetic-private"},
	} {
		var document map[string]json.RawMessage
		var owner map[string]json.RawMessage
		var attempts []map[string]json.RawMessage
		if json.Unmarshal(content, &document) != nil || json.Unmarshal(document["worker_fence_owner"], &owner) != nil || json.Unmarshal(owner["store_attempts"], &attempts) != nil {
			t.Fatal("could not construct schema controls")
		}
		attempts[1][invalid.key], _ = json.Marshal(invalid.value)
		owner["store_attempts"], _ = json.Marshal(attempts)
		document["worker_fence_owner"], _ = json.Marshal(owner)
		mutated, _ := json.Marshal(document)
		if _, err := DecodeCompetitionWorkerFailureReport(mutated); err == nil || strings.Contains(err.Error(), "synthetic-private") {
			t.Fatalf("invalid %q escaped or was accepted: %v", invalid.key, err)
		}
	}
}
