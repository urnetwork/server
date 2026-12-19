// Compare the same compute queue with ordinary processing and with a recovery hold.
package taskworker

// Compute recovery (QD-2005). Drive the real sidecar queue, including a continuation publishing its
// successor under its own once key. Retry the held callback without replacing the pending args or task.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/task"
)

// The continuation must advance when normal processing is enabled.
func TestComputeContinuationAdvancesOnTheQueue(t *testing.T) {
	testComputeRecoveryQueue(t, false)
}

// A restore hold must leave queued work available for recovery.
func TestComputeRestoreHoldPreservesQueuedWork(t *testing.T) {
	testComputeRecoveryQueue(t, true)
}

// A held startup cannot publish a task. The initial daily deadline can pass during recovery.
// Keep that obligation due on release instead of waiting for tomorrow's UTC minute.
func TestComputeRestoreHoldDefersStartup(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithTimeout(tb.Context(), 30*time.Second)
		defer cancel()
		defer server.Testing_PushSidecarConfig("sidecar: [")()
		start := time.Date(2026, 11, 26, 1, 59, 59, 0, time.UTC)
		clock := sidecartest.NewFakeClock(start)
		jobs := newComputeJobRuntime(nil)
		tasks := newTestComputeJobTasks()
		jobs.settings.Ledger.SettleShardCount = 0
		jobs.tasks = tasks
		jobs.clock = clock
		jobs.linked = func(group string) bool { return group == work.ComputeJobGroupLedger }
		jobs.register()
		var lifetime sync.WaitGroup
		defer func() {
			cancel()
			lifetime.Wait()
		}()
		jobs.start(ctx, &lifetime)
		recheck := func(config string) func() {
			tb.Helper()
			if count := len(tasks.queued()); count != 0 {
				tb.Fatalf("queued %d jobs during startup without authority", count)
			}
			if err := clock.AwaitTimers(ctx, 1); err != nil {
				tb.Fatal(err)
			}
			pop := server.Testing_RereadSidecarConfig(config)
			clock.Advance(time.Minute)
			return pop
		}
		defer recheck("sidecar: {restore_hold: true}")()
		defer recheck("sidecar: {restore_hold: false}")()
		lifetime.Wait()
		if err := ctx.Err(); err != nil {
			tb.Fatal(err)
		}
		want := map[string]bool{}
		for _, job := range work.ComputeJobDesign(jobs.settings) {
			if jobs.linked(job.Group) && (job.Cadence == work.ComputeJobCadenceDaily || job.Cadence == work.ComputeJobCadenceEvery) {
				want[work.ComputeJobTaskName(job.Name)] = true
			}
		}
		for _, request := range tasks.queued() {
			if !want[request.Name] || request.OnceKey != request.Name || request.RunAt.After(clock.Now()) {
				tb.Fatalf("unexpected, duplicate or delayed startup job %+v", request)
			}
			delete(want, request.Name)
		}
		if len(want) != 0 {
			tb.Fatalf("release lost chains %v", want)
		}
	})
}

// A callback can wait after queue admission. Flip the host answer at dispatch and check again
// immediately before invoking its externally visible work. Exercise the queued-only and daily paths.
func TestComputeRestoreHoldAtDispatch(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		defer server.Testing_PushSidecarConfig("sidecar: {restore_hold: false}")()
		jobs := newComputeJobRuntime(nil)
		tasks := newTestComputeJobTasks()
		jobs.tasks = tasks
		jobs.linked = func(group string) bool { return true }
		jobs.register()
		for _, name := range []string{work.ComputeJobModelMirror, work.ComputeJobRollupDay} {
			var pop func()
			ran := false
			jobs.job = func(name string) *work.Job {
				pop = server.Testing_RereadSidecarConfig("sidecar: {restore_hold: true}")
				return &work.Job{Name: name, Run: func(ctx context.Context, args []byte) ([]byte, error) {
					ran = true
					return nil, nil
				}}
			}
			run := tasks.function(work.ComputeJobTaskName(name))
			err := run(tb.Context(), nil)
			if pop == nil {
				tb.Fatalf("no dispatch of %s", name)
			}
			pop()
			if err == nil || ran {
				tb.Fatalf("held %s ran %t, error %v", name, ran, err)
			}
		}
	})
}

// Use a future clock for the next scheduled runs. Only a deliberate wake of one key makes it due.
func testComputeRecoveryQueue(t *testing.T, withHold bool) {
	t.Helper()
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		defer server.Testing_PushSidecarConfig("sidecar: {restore_hold: false}")()
		start := server.NowUtc().Truncate(time.Second).Add(24 * time.Hour)
		jobs := newComputeJobRuntime(nil)
		registry := sidecarhost.NewTasks(nil)
		jobs.tasks = registry
		jobs.clock = sidecartest.NewFakeClock(start)
		jobs.linked = func(group string) bool { return group == work.ComputeJobGroupLedger }
		var runs []string
		jobs.job = func(name string) *work.Job {
			if name != work.ComputeJobRollupDay {
				return nil
			}
			return &work.Job{Name: name, Run: func(ctx context.Context, args []byte) ([]byte, error) {
				runs = append(runs, string(args))
				switch string(args) {
				case "":
					return []byte("cursor-1"), nil
				case "cursor-1":
					return []byte("cursor-2"), errors.New("stopped after the second batch")
				}
				return nil, nil
			}}
		}
		jobs.register()
		settings := task.DefaultTaskWorkerSettings()
		settings.ClaimRegisteredTargetsOnly = true
		worker := task.NewTaskWorker(ctx, settings)
		defer worker.Close()
		worker.AddTargets(registry.Target())
		name := work.ComputeJobTaskName(work.ComputeJobRollupDay)
		continuation := name + ".continue"
		wake := func(key string) {
			tb.Helper()
			if err := registry.Schedule(ctx, &sidecar.TaskRequest{
				Name: name, OnceKey: key, RunAt: server.NowUtc().Add(-2 * time.Second),
			}); err != nil {
				tb.Fatal(err)
			}
		}
		pending := func(key string) *task.Task {
			tb.Helper()
			for _, queued := range task.GetTasks(ctx, task.ListPendingTasks(ctx)...) {
				if queued.RunOnceKey == task.RunOnce("sidecar", name, key).String() {
					return queued
				}
			}
			return nil
		}
		check := func(key string, cursor string) *task.Task {
			tb.Helper()
			queued := pending(key)
			if queued == nil {
				tb.Fatalf("no pending %s", key)
			}
			var args sidecarhost.SidecarTaskArgs
			if err := json.Unmarshal([]byte(queued.ArgsJson), &args); err != nil || args.Name != name || string(args.Args) != cursor {
				tb.Fatalf("%s retained %s, want %q (%v)", key, queued.ArgsJson, cursor, err)
			}
			return queued
		}
		run := func(key string, cursor string) {
			tb.Helper()
			if withHold {
				before := check(key, cursor)
				pop := server.Testing_RereadSidecarConfig("sidecar: {restore_hold: true}")
				defer pop()
				for range 2 {
					wake(key)
					count := len(runs)
					finished, retry, posts, err := worker.EvalTasks(1)
					if err != nil || len(finished)+len(posts) != 0 || len(retry) != 1 || retry[0] != before.TaskId || count != len(runs) {
						tb.Fatalf("held %s ran %q, finished %v retry %v posts %v (%v)", key, runs, finished, retry, posts, err)
					}
					if next := check(key, cursor); next.TaskId != before.TaskId || next.RescheduleError != errComputeJobRecovery.Error() {
						tb.Fatalf("held %s lost its pending owner or recovery reason", key)
					}
					// EvalTasks has finished the callback. Clear only this private test owner's
					// lease timestamp so the next wake need not wait for the next claim second.
					if !task.ReleaseTask(ctx, before.TaskId) {
						tb.Fatalf("held %s lost its lease row", key)
					}
				}
				defer server.Testing_RereadSidecarConfig("sidecar: {restore_hold: false}")()
			}
			wake(key)
			finished, retry, posts, err := worker.EvalTasks(1)
			if err != nil || len(finished) != 1 || len(retry)+len(posts) != 0 {
				tb.Fatalf("resuming %s finished %v retry %v posts %v (%v)", key, finished, retry, posts, err)
			}
		}
		wake(name)
		run(name, "")
		chain := check(name, "")
		if !chain.RunAt.Equal(computeJobNextDaily(start, 2*time.Hour)) {
			tb.Fatalf("next rollup scheduled at %v", chain.RunAt)
		}
		if first := check(continuation, "cursor-1"); !first.RunAt.Equal(start) {
			tb.Fatalf("first continuation due at %v", first.RunAt)
		}
		run(continuation, "cursor-1")
		if next := check(continuation, "cursor-2"); !next.RunAt.Equal(start.Add(jobs.settings.ContinueRetryAfter)) {
			tb.Fatalf("second continuation due at %v", next.RunAt)
		}
		run(continuation, "cursor-2")
		if !slices.Equal(runs, []string{"", "cursor-1", "cursor-2"}) || pending(continuation) != nil {
			tb.Fatalf("wrong runs or unfinished continuation after %q", runs)
		}
		if next := check(name, ""); next.TaskId != chain.TaskId || !next.RunAt.Equal(chain.RunAt) {
			tb.Fatal("a continuation replaced or moved the next day's job")
		}
	})
}

// The settlement loop must check again after every interval, through a bad refresh and an
// independent quarantine. Neither a second global clear nor elapsed time authorizes booking.
func TestComputeSettlePausesForRecovery(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithTimeout(tb.Context(), 30*time.Second)
		defer cancel()
		defer server.Testing_PushSidecarConfig("sidecar: {restore_hold: false}")()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		var booked atomic.Int32
		jobs := newComputeJobRuntime(nil)
		jobs.clock = clock
		jobs.job = func(name string) *work.Job {
			return &work.Job{Name: name, Run: func(ctx context.Context, args []byte) ([]byte, error) {
				booked.Add(1)
				return nil, nil
			}}
		}
		interval := jobs.settings.Ledger.SettleInterval
		var lifetime sync.WaitGroup
		lifetime.Go(func() {
			jobs.loop(ctx, &work.ComputeJob{Name: work.ComputeJobSettle, Interval: interval}, work.ComputeSettleJobArgs(0))
		})
		defer func() {
			cancel()
			lifetime.Wait()
		}()
		check := func(want int32) {
			tb.Helper()
			if err := clock.AwaitTimers(ctx, 1); err != nil {
				tb.Fatal(err)
			}
			if got := booked.Load(); got != want {
				tb.Fatalf("booked %d batches, want %d", got, want)
			}
		}
		check(1)
		defer server.Testing_RereadSidecarConfig("sidecar: {restore_hold: true}")()
		clock.Advance(interval)
		check(1)
		defer server.Testing_RereadSidecarConfig("sidecar: [")()
		clock.Advance(interval)
		check(1)
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `DO $$ BEGIN EXECUTE format(
				'COMMENT ON DATABASE %I IS %L', current_database(), 'sidecar-restore incident=local-test quarantine=compute'
			); END $$`))
		})
		defer server.Testing_RereadSidecarConfig("sidecar: {restore_hold: false}")()
		for range 2 {
			clock.Advance(interval)
			check(1)
		}
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `DO $$ BEGIN EXECUTE format(
				'COMMENT ON DATABASE %I IS %L', current_database(), 'sidecar-restore incident=local-test quarantine=none'
			); END $$`))
		})
		clock.Advance(interval)
		check(2)
	})
}
