package sidecarhost

// ServiceHost.Tasks on server/task. Scheduling and runs need Postgres, so these run on the private test
// store through .stack/server-test.sh.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/task"
)

// A worker that claims only sidecar jobs, as taskworker's would beside its own.
func newSidecarTaskWorker(ctx context.Context, tasks *Tasks) *task.TaskWorker {
	settings := task.DefaultTaskWorkerSettings()
	settings.ClaimRegisteredTargetsOnly = true
	worker := task.NewTaskWorker(ctx, settings)
	worker.AddTargets(tasks.Target())
	return worker
}

// The sidecar jobs pending under one job name.
func pendingSidecarJobs(ctx context.Context, name string) []*task.Task {
	pending := []*task.Task{}
	for _, claimed := range task.GetTasks(ctx, task.ListPendingTasks(ctx)...) {
		if strings.Contains(claimed.RunOnceKey, `"`+name+`"`) {
			pending = append(pending, claimed)
		}
	}
	return pending
}

// Two schedules of one key run once, with the first request's args, at the sooner time.
func TestTasksTwoSchedulesOfOneKeyRunOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		tasks := NewTasks(nil)
		var stateLock sync.Mutex
		runArgs := []string{}
		tasks.Register("sidecarhost-test-job", func(ctx context.Context, args []byte) error {
			stateLock.Lock()
			defer stateLock.Unlock()
			runArgs = append(runArgs, string(args))
			return nil
		})
		worker := newSidecarTaskWorker(ctx, tasks)
		defer worker.Close()

		// the claim admits a run a whole second after its run_at, so both ask two seconds back
		runAt := server.NowUtc().Add(-2 * time.Second)
		for _, args := range []string{"first", "second"} {
			if err := tasks.Schedule(ctx, &sidecar.TaskRequest{
				Name:    "sidecarhost-test-job",
				OnceKey: "repo-1",
				Args:    []byte(args),
				RunAt:   runAt,
			}); err != nil {
				tb.Fatal(err)
			}
		}
		if pending := pendingSidecarJobs(ctx, "sidecarhost-test-job"); len(pending) != 1 {
			tb.Fatalf("pending %d, want one", len(pending))
		}
		finished, retried, postRetried, err := worker.EvalTasks(4)
		if err != nil || len(finished) != 1 || len(retried)+len(postRetried) != 0 {
			tb.Fatalf("ran %v/%v/%v, %v", finished, retried, postRetried, err)
		}
		if finished, _, _, err := worker.EvalTasks(4); err != nil || len(finished) != 0 {
			tb.Fatalf("a second run: %v, %v", finished, err)
		}
		stateLock.Lock()
		defer stateLock.Unlock()
		if len(runArgs) != 1 || runArgs[0] != "first" {
			tb.Fatalf("runs %q", runArgs)
		}
	})
}

// One OnceKey in two jobs is two requests, and each job runs its own function.
func TestTasksOnceKeysAreAJobsOwn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		tasks := NewTasks(nil)
		var stateLock sync.Mutex
		ran := map[string]int{}
		for _, name := range []string{"sidecarhost-test-a", "sidecarhost-test-b"} {
			tasks.Register(name, func(ctx context.Context, args []byte) error {
				stateLock.Lock()
				defer stateLock.Unlock()
				ran[name] += 1
				return nil
			})
			if err := tasks.Schedule(ctx, &sidecar.TaskRequest{Name: name, OnceKey: "shared", RunAt: server.NowUtc().Add(-2 * time.Second)}); err != nil {
				tb.Fatal(err)
			}
		}
		worker := newSidecarTaskWorker(ctx, tasks)
		defer worker.Close()
		finished, _, _, err := worker.EvalTasks(4)
		if err != nil || len(finished) != 2 {
			tb.Fatalf("ran %v, %v", finished, err)
		}
		stateLock.Lock()
		defer stateLock.Unlock()
		if ran["sidecarhost-test-a"] != 1 || ran["sidecarhost-test-b"] != 1 {
			tb.Fatalf("ran %v", ran)
		}
	})
}

// A run's error reruns it on server/task's backoff, and a job no function is bound to in the claiming
// process is rescheduled, never dropped.
func TestTasksFailedRunsAreRescheduled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		tasks := NewTasks(nil)
		tasks.Register("sidecarhost-test-failing", func(ctx context.Context, args []byte) error {
			return errors.New("not yet")
		})
		worker := newSidecarTaskWorker(ctx, tasks)
		defer worker.Close()
		for _, name := range []string{"sidecarhost-test-failing", "sidecarhost-test-unbound"} {
			if err := tasks.Schedule(ctx, &sidecar.TaskRequest{Name: name, OnceKey: "k", RunAt: server.NowUtc().Add(-2 * time.Second)}); err != nil {
				tb.Fatal(err)
			}
		}
		finished, retried, _, err := worker.EvalTasks(4)
		if err != nil || len(finished) != 0 || len(retried) != 2 {
			tb.Fatalf("finished %v, retried %v, %v", finished, retried, err)
		}
		for _, name := range []string{"sidecarhost-test-failing", "sidecarhost-test-unbound"} {
			if pending := pendingSidecarJobs(ctx, name); len(pending) != 1 {
				tb.Fatalf("%s: pending %d after a failed run", name, len(pending))
			}
		}
	})
}

// A request needs a job name and a once key, and a name binds one function.
func TestTasksRefuseCallerBugs(t *testing.T) {
	tasks := NewTasks(nil)
	ctx := t.Context()
	for _, request := range []*sidecar.TaskRequest{
		nil,
		{OnceKey: "k"},
		{Name: "job"},
		{Name: "job", OnceKey: "k", MaxTime: -time.Second},
	} {
		if err := tasks.Schedule(ctx, request); err == nil {
			t.Errorf("%+v was scheduled", request)
		}
	}
	tasks.Register("job", func(ctx context.Context, args []byte) error { return nil })
	if message := metricsPanic(func() {
		tasks.Register("job", func(ctx context.Context, args []byte) error { return nil })
	}); message == "" {
		t.Error("a second function for one job was taken")
	}
	if message := metricsPanic(func() { tasks.Register("", func(ctx context.Context, args []byte) error { return nil }) }); message == "" {
		t.Error("a job with no name was taken")
	}
	if message := metricsPanic(func() { tasks.Register("nothing", nil) }); message == "" {
		t.Error("a job with no function was taken")
	}
}

// Every sidecar job is one function to server/task, named for RunSidecarTask.
func TestTasksTargetIsRunSidecarTask(t *testing.T) {
	name := NewTasks(nil).Target().TargetFunctionName()
	if !strings.HasSuffix(name, "/sidecarhost.RunSidecarTask") {
		t.Fatalf("target %q", name)
	}
}

// A failed callback cannot advance its cursor. On success a concurrent wake can advance
// the due time, but cannot substitute another payload for the completed batch's cursor.
func TestTasksContinuationSurvivesInterruptionAndWake(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		tasks := NewTasks(nil)
		worker := newSidecarTaskWorker(ctx, tasks)
		defer worker.Close()
		const name = "sidecarhost-test-continuation"
		first := &sidecar.TaskRequest{Name: name, OnceKey: "test", Args: []byte("first"), RunAt: server.NowUtc().Add(-2 * time.Second)}
		next := *first
		next.Args = []byte("next")
		next.RunAt = server.NowUtc().Truncate(time.Second).Add(time.Hour)
		wake := *first
		wake.Args = []byte("other")
		wake.RunAt = next.RunAt.Add(-time.Minute)
		attempt := 0
		tasks.Register(name, func(ctx context.Context, args []byte) error {
			attempt += 1
			if string(args) != "first" {
				return errors.New("lost original arguments")
			}
			if err := ScheduleContinuation(ctx, tasks, &next); err != nil {
				return err
			}
			if attempt == 1 {
				return errors.New("interrupted before handback")
			}
			if err := ScheduleContinuation(ctx, tasks, &next); err == nil {
				return errors.New("accepted a second continuation")
			}
			next.Args[0] = 'x'
			return tasks.Schedule(ctx, &wake)
		})
		for i := range 2 {
			if err := tasks.Schedule(ctx, first); err != nil {
				tb.Fatal(err)
			}
			finished, retried, posts, err := worker.EvalTasks(1)
			if err != nil || len(finished) != i || len(retried) != 1-i || len(posts) != 0 {
				tb.Fatalf("attempt %d returned %v/%v/%v, %v", i, finished, retried, posts, err)
			}
			pending := pendingSidecarJobs(ctx, name)
			if len(pending) != 1 {
				tb.Fatalf("attempt %d left %d owners", i, len(pending))
			}
			var args SidecarTaskArgs
			if err := json.Unmarshal([]byte(pending[0].ArgsJson), &args); err != nil {
				tb.Fatal(err)
			}
			if i == 0 && (pending[0].TaskId != retried[0] || string(args.Args) != "first") {
				tb.Fatal("the failed run replaced its original cursor")
			}
			// Only the finished attempt's private lease delays an immediate second claim.
			if i == 0 && !task.ReleaseTask(ctx, retried[0]) {
				tb.Fatal("the failed run lost its lease row")
			}
			if i == 1 && (pending[0].TaskId == finished[0] || string(args.Args) != "next" || !pending[0].RunAt.Equal(wake.RunAt)) {
				tb.Fatalf("the next cursor was %q at %v", args.Args, pending[0].RunAt)
			}
		}
	})
}

// What an operator's command reads before it queues more: one job's requests in the queue with their own once keys, args
// and times, another job's left out, though its once key names the first. A request queued in a transaction is there
// exactly when that commits.
func TestTasksPendingRequestsAndScheduleInTx(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		tasks := NewTasks(nil)
		runAt := server.NowUtc().Truncate(time.Second).Add(time.Hour)
		request := func(name string, onceKey string) *sidecar.TaskRequest {
			return &sidecar.TaskRequest{Name: name, OnceKey: onceKey, Args: []byte("args of " + onceKey), RunAt: runAt}
		}
		const name = "sidecarhost.test_pending"
		startTime := time.Now().Add(-time.Second)
		for _, scheduled := range []*sidecar.TaskRequest{request(name, "one"), request(name, "one"), request(name+"_other", "two"), request("other", name)} {
			if err := tasks.Schedule(ctx, scheduled); err != nil {
				tb.Fatal(err)
			}
		}
		server.Tx(ctx, func(tx server.PgTx) {
			if err := ScheduleInTx(ctx, tx, request(name, "three")); err != nil {
				tb.Fatal(err)
			}
			if err := ScheduleInTx(ctx, tx, &sidecar.TaskRequest{Name: name}); err == nil {
				tb.Fatal("a request with no once key was queued")
			}
		})
		if rolledBack := server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.Raise(ScheduleInTx(ctx, tx, request(name, "four")))
				panic(errors.New("test: the change is taken back"))
			})
		}); rolledBack == nil {
			tb.Fatal("the transaction was not taken back")
		}
		pending, err := tasks.PendingRequests(ctx, name)
		if err != nil {
			tb.Fatal(err)
		}
		found := map[string]bool{}
		for _, got := range pending {
			found[got.OnceKey] = true
			if got.Name != name || string(got.Args) != "args of "+got.OnceKey || !got.RunAt.Equal(runAt) {
				tb.Fatalf("read %+v", got)
			}
		}
		if len(pending) != 2 || !found["one"] || !found["three"] {
			tb.Fatalf("read %v, want one and three", found)
		}
		// with how long each waits, which a run that fails and moves its time does not change
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE pending_task SET run_at = $1, reschedule_error = 'x', reschedule_error_count = 3 WHERE run_once_key LIKE '%"one"]'`, runAt.Add(48*time.Hour)))
		})
		waiting, err := tasks.Pending(ctx, name)
		if err != nil || len(waiting) != 2 {
			tb.Fatalf("read %v, %v", waiting, err)
		}
		for _, got := range waiting {
			wantErrorCount := 0
			if got.Request.OnceKey == "one" {
				wantErrorCount = 3
			}
			if got.ErrorCount != wantErrorCount || got.QueueTime.Before(startTime) || time.Now().Before(got.QueueTime) {
				tb.Fatalf("read %+v of %s", got, got.Request.OnceKey)
			}
		}
		if pending, err := tasks.PendingRequests(ctx, "sidecarhost.test_none"); err != nil || len(pending) != 0 {
			tb.Fatalf("read %v, %v", pending, err)
		}
	})
}
