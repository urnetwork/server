package taskworker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/internal/loopbackpprof"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/task"
)

var readyGauge = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "taskworker",
	Name:      "ready",
	Help:      "1 when the readiness latch passed and workers are claiming tasks",
})

var drainInflightGauge = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "taskworker",
	Name:      "drain_inflight",
	Help:      "tasks in flight when the drain started",
})

var drainSecondsGauge = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "taskworker",
	Name:      "drain_seconds",
	Help:      "how long the drain took",
})

var drainCanceledGauge = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "taskworker",
	Name:      "drain_canceled",
	Help:      "task executions canceled by the drain and rescheduled with their claims released",
})

func init() {
	prometheus.MustRegister(readyGauge, drainInflightGauge, drainSecondsGauge, drainCanceledGauge)
}

// Ends the contract compensations the process's tasks deferred, as the proxy
// does before exit: their tokens stay pending for recovery. A test observes the
// call through this seam.
var quiesceContractCompensations = model.QuiesceRedisContractCompensations

const contractCompensationQuiesceTimeout = 5 * time.Second

type RunOptions struct {
	Port            int
	Count           int
	BatchSize       int
	WorkloadProfile WorkloadProfile
	// Optional owners for a process composing multiple service runners.
	WarpStatus       *router.WarpStatusState
	StartStatsPusher func(context.Context) func()
	// Serves pprof on a loopback port for the run (internal/loopbackpprof),
	// unless TASKWORKER_PPROF turns it off. The taskworker command sets it; a
	// process composing several services leaves it off.
	LoopbackPprof bool
}

func (self RunOptions) Validate() error {
	if self.Port < 1 || self.Port > 65_535 {
		return fmt.Errorf("taskworker port %d is outside [1,65535]", self.Port)
	}
	if self.Count < 1 || self.Count > 1_024 {
		return fmt.Errorf("taskworker count %d is outside [1,1024]", self.Count)
	}
	if self.BatchSize < 1 || self.BatchSize > 1_024 {
		return fmt.Errorf("taskworker batch size %d is outside [1,1024]", self.BatchSize)
	}
	return self.WorkloadProfile.Validate()
}

// Run serves the production taskworker module until ctx is canceled. It keeps
// the command and integration harness on the same readiness, claim, and final
// handback implementation.
func Run(ctx context.Context, options RunOptions) error {
	startStatsPusher := options.StartStatsPusher
	if startStatsPusher == nil {
		startStatsPusher = server.StartStatsPusher
	}
	return runWithDependencies(
		ctx,
		options,
		router.CheckStartupReadiness,
		startStatsPusher,
		server.HttpListenAndServeWithReusePort,
		startTaskworkerRuntime,
	)
}

// taskworkerRuntime is the lifecycle surface needed after startup. Tests use
// it to prove terminal metrics flush ordering without opening a database.
type taskworkerRuntime interface {
	InflightCount() int
	DrainCanceledCount() int
	Drain()
	WaitFinalHandback() bool
}

// The runtime startTaskworkerRuntime starts: its worker, and the lifetime
// observers and execution loops beside it, each of which returns after the
// lifetime context ends.
type taskworkerRuntimeOwner struct {
	*task.TaskWorker
	lifetime sync.WaitGroup
}

// Wait joins the goroutines the runtime started. They return only after its
// lifetime context ends, so a caller cancels that first. A test joins them
// before it restores what they read.
func (self *taskworkerRuntimeOwner) Wait() {
	self.lifetime.Wait()
}

// startTaskworkerRuntime initializes the registered tasks, queue collector,
// and execution loops after readiness has admitted this process.
func startTaskworkerRuntime(admission context.Context, ctx context.Context, cancel context.CancelFunc, options RunOptions) (runtime taskworkerRuntime, returnErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if err, ok := recovered.(error); ok {
				returnErr = fmt.Errorf("taskworker initialization: %w", err)
			} else {
				returnErr = fmt.Errorf("taskworker initialization: %v", recovered)
			}
		}
	}()
	if err := admission.Err(); err != nil {
		return nil, err
	}
	// Initialization only rearms the existing idempotent RunOnce identities.
	// Keep its reads/transactions cancelable before starting lifetime workers.
	if err := initTaskScheduleForProfile(admission, options.WorkloadProfile); err != nil {
		return nil, err
	}
	if err := admission.Err(); err != nil {
		return nil, err
	}
	settings := task.DefaultTaskWorkerSettings()
	settings.BatchSize = options.BatchSize
	settings.FairClaimFunctions = true
	worker, err := InitTaskWorkerForProfile(ctx, settings, options.WorkloadProfile)
	if err != nil {
		return nil, err
	}
	// Once constructed, the original worker belongs to the drain owner even
	// if later observer startup fails. It must never become another attempt.
	owner := &taskworkerRuntimeOwner{TaskWorker: worker}
	runtime = owner
	// Retired-row cleanup is not admission work. It runs on the lifetime in
	// its own bounded transactions, so it cannot hold the run-once rows that
	// sibling candidates and live workers need, nor delay readiness.
	if options.WorkloadProfile == WorkloadProfileProduction {
		owner.lifetime.Go(func() { server.HandleError(func() { reapRetiredTasks(ctx) }) })
		// a chain a stale taskworker or maintenance ended returns
		owner.lifetime.Go(func() { server.HandleError(func() { ensureProviderBandwidthProbeChain(ctx) }) })
	}
	// Retention is a best-effort lifetime observer. Its local reaper must not
	// inherit the finite scheduling attempt, and storage I/O cannot gate work.
	owner.lifetime.Go(func() { server.HandleError(func() { controller.ApplyBlobRetention(ctx) }) })
	// §19.6's write-budget loops, one per file cluster vault names, each holding its cluster's Redis lease
	// (evs_budget_loop.go). Without the vault file none starts.
	startEvsBudgetLoops(ctx, &owner.lifetime)
	// evs's jobs, bound in the sidecar registry the production worker claims
	// from and run on the process's evs host (evs_jobs.go)
	if options.WorkloadProfile == WorkloadProfileProduction {
		startEvsJobs(ctx, &owner.lifetime)
		// DESIGN-COMPUTE §14.5's compute jobs, sidecar/work's, bound in the same registry, compute_settle's loops on
		// the lifetime, each only where the binary links its group (compute_jobs.go)
		startComputeJobs(ctx, &owner.lifetime)
		// gkm's reconciler, on the evs host startEvsJobs just built (gkm_reconciler.go)
		startGkmReconciler(ctx, &owner.lifetime)
		// the drop jobs' {evsd_} hints, on the same host's Redis subscriber (evs_drop.go)
		startEvsDropHints(ctx, &owner.lifetime)
		// §19.4's push sender, a loop and not a job, once vault holds the vendors' keys (wake_sender.go)
		startWakeSender(ctx, &owner.lifetime)
		// the extender directory signer of the records and revocations the works
		// sign (G8, connect PLATFORM-AUTH.md §12); none without WARP_HOST
		controller.StartTaskworkerPlatformSigners(ctx)
	}
	statsCollected := controller.StartStatsCollector(ctx)
	queueMetricsDone := task.StartQueueMetrics(ctx)
	owner.lifetime.Go(func() {
		<-statsCollected
		<-queueMetricsDone
	})
	for range options.Count {
		owner.lifetime.Go(func() {
			server.HandleError(func() {
				defer cancel()
				for {
					server.HandleError(worker.Run)
					select {
					case <-ctx.Done():
						return
					case <-time.After(time.Second):
					}
				}
			})
		})
	}
	return owner, nil
}

func runWithDependencies(
	ctx context.Context,
	options RunOptions,
	readiness func(context.Context) error,
	startStatsPusher func(context.Context) func(),
	listenAndServe func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error,
	startRuntime func(context.Context, context.Context, context.CancelFunc, RunOptions) (taskworkerRuntime, error),
) error {
	return runWithDependenciesAndDrainLogger(ctx, options, readiness, startStatsPusher, listenAndServe, startRuntime, glog.Infof)
}

func runWithDependenciesAndDrainLogger(
	ctx context.Context,
	options RunOptions,
	readiness func(context.Context) error,
	startStatsPusher func(context.Context) func(),
	listenAndServe func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error,
	startRuntime func(context.Context, context.Context, context.CancelFunc, RunOptions) (taskworkerRuntime, error),
	drainLogf func(string, ...any),
) error {
	return runWithStartupWait(ctx, options, readiness, startStatsPusher, listenAndServe, startRuntime, drainLogf, waitTaskworkerStartup)
}

// Startup owns bounded dependency reads while the closed status remains
// available. The same drain path joins startup before using its runtime.
func runWithStartupWait(
	ctx context.Context,
	options RunOptions,
	readiness func(context.Context) error,
	startStatsPusher func(context.Context) func(),
	listenAndServe func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error,
	startRuntime func(context.Context, context.Context, context.CancelFunc, RunOptions) (taskworkerRuntime, error),
	drainLogf func(string, ...any),
	startupWait func(context.Context, time.Duration) error,
) error {
	if ctx == nil {
		return errors.New("taskworker run context is nil")
	}
	if err := options.Validate(); err != nil {
		return err
	}
	if options.LoopbackPprof {
		// up before readiness, so a stuck start can be profiled, and closed
		// last, after the drain and the final handback
		pprofListener, err := loopbackpprof.NewFromEnv(loopbackpprof.Taskworker, loopbackpprof.DefaultSettings(), prometheus.DefaultRegisterer)
		if err != nil {
			// Optional diagnostics must not gate serving.
			glog.Errorf("[taskworker]loopback pprof unavailable (%s); continuing primary startup\n", err)
		}
		defer pprofListener.Close()
	}
	// Journald/stdout backpressure must never delay drain, cancellation, or
	// final metric handback. This logger is deliberately best effort at exit.
	logDrainAsync := func(format string, args ...any) {
		if drainLogf != nil {
			go drainLogf(format, args...)
		}
	}
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	glog.Infof("[taskworker]starting %s %s %d task workers with batch size %d\n", server.RequireEnv(), server.RequireVersion(), options.Count, options.BatchSize)

	admission, cancelAdmission := context.WithCancel(ctx)
	defer cancelAdmission()
	readyGauge.Set(0)
	options.WarpStatus.SetNotReady(errors.New("startup dependency checks pending"))
	var startup taskworkerStartupResult
	startupDone := make(chan struct{})
	go func() {
		defer close(startupDone)
		startup = startTaskworkerAfterReadiness(admission, runCtx, cancel, options, readiness, startStatsPusher, startRuntime, startupWait)
	}()
	shutdown := make(chan struct{})
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		select {
		case <-ctx.Done():
		case <-shutdown:
		}
		cancelAdmission()
		<-startupDone
		options.WarpStatus.SetDrainingIfReady()
		readyGauge.Set(0)
		if worker := startup.worker; worker != nil {
			drainStart := time.Now()
			inflight := worker.InflightCount()
			drainInflightGauge.Set(float64(inflight))
			logDrainAsync("[taskworker]drain start with %d in flight\n", inflight)
			worker.Drain()
			if !worker.WaitFinalHandback() {
				logDrainAsync("[taskworker]final handback grace ended with %d tasks still running; claims remain leased\n", worker.InflightCount())
			}
			drainSecondsGauge.Set(time.Since(drainStart).Seconds())
			drainCanceledGauge.Set(float64(worker.DrainCanceledCount()))
			// The drained tasks defer no more compensations, and the final
			// metrics push below carries the outcomes of those this ends. A
			// task still running past the handback grace may defer one more,
			// which ends with the process, as at any exit.
			func() {
				quiesced, stop := context.WithTimeout(context.Background(), contractCompensationQuiesceTimeout)
				defer stop()
				quiesceContractCompensations(quiesced)
			}()
		}
		cancel()
	}()

	glog.Infof("[taskworker]serving %s %s on *:%d\n", server.RequireEnv(), server.RequireVersion(), options.Port)
	listenIPv4, _, listenPort := server.RequireListenIpPort(options.Port)
	err := listenAndServe(
		runCtx,
		net.JoinHostPort(listenIPv4, strconv.Itoa(listenPort)),
		router.NewRouter(runCtx, []*router.Route{router.NewRoute("GET", "/status", options.WarpStatus.Handler)}),
		false,
		server.HttpServerOptions{
			ReadTimeout:     15 * time.Second,
			WriteTimeout:    30 * time.Second,
			IdleTimeout:     5 * time.Minute,
			ShutdownTimeout: 30 * time.Second,
		},
	)
	unavailable := err != nil && runCtx.Err() == nil && ctx.Err() == nil
	close(shutdown)
	<-drained
	if err != nil {
		logDrainAsync("[taskworker]status server shutdown error (%s)\n", err)
	}
	// Drain and final claim handback have completed before runCtx is canceled.
	// Push once more so those terminal execution, queue, and drain samples are
	// not lost with the process.
	if startup.flushStats != nil {
		startup.flushStats()
	}
	logDrainAsync("[taskworker]close\n")
	if unavailable {
		return err
	}
	if startup.worker != nil && startup.err != nil {
		return startup.err
	}
	return nil
}
