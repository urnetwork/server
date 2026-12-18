// The long-running worker and its early-return host probes retain signal
// ownership until evaluator process groups have been canceled and joined.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/sidecarhost"
)

// Dispatches exact-generation probes before starting ordinary worker services.
func main() {
	// Address and identifier scrubbing for everything this process writes to
	// stdout and stderr, installed before anything can log (server
	// ScrubCommandLogs): its lines reach the host journal and Loki, and must
	// not carry an unhashed identifier (owner 2026-12-08). Every way out of
	// main flushes it first: the deferred Flush for a return or a panic, and
	// logs.Exit for an exit.
	logs := server.ScrubCommandLogs()
	defer logs.Flush()

	usage := `Secure one-epoch sim-latency competition evaluator worker.

The process exits successfully after admission closes and the FIFO drains.
Legacy production significant candidates remain embargoed until the operator's
honesty-review harness finalizes the epoch; the external controller promotes
an approved winner (or records no winner) and starts the next epoch.
Explicit v2 rounds seal/elect provisional rewards independently of integrity
review; a fenced supervisor separately selects reviewed source and advances.
Staging automatically finalizes with its highest-ranked placeable candidate
passing every gate, or no winner. It never pauses for honesty review or
promotes source.

Usage:
  competitionworker [--worker_id=<id>] [--baseline-preparation-config=<path> --baseline-preparation-sha256=<sha>] [--future-baseline-preparation-config=<path> --future-baseline-preparation-sha256=<sha>] [--distributed-config=<path> --distributed-sha256=<sha>]
  competitionworker --check [--worker_id=<id>] [--baseline-preparation-config=<path> --baseline-preparation-sha256=<sha>] [--future-baseline-preparation-config=<path> --future-baseline-preparation-sha256=<sha>] [--distributed-config=<path> --distributed-sha256=<sha>]
  competitionworker --supervisor-request [--worker_id=<id>] [--baseline-preparation-config=<path> --baseline-preparation-sha256=<sha>] [--future-baseline-preparation-config=<path> --future-baseline-preparation-sha256=<sha>] [--distributed-config=<path> --distributed-sha256=<sha>]
  competitionworker --record-admission-exception --distributed-config=<path> --distributed-sha256=<sha>
  competitionworker --source-readiness=<generation> [--worker_id=<id>] [--baseline-preparation-config=<path> --baseline-preparation-sha256=<sha>] [--future-baseline-preparation-config=<path> --future-baseline-preparation-sha256=<sha>] [--distributed-config=<path> --distributed-sha256=<sha>] [--readiness-host-config=<path> --readiness-host-sha256=<sha>]
  competitionworker -h | --help
  competitionworker --version

Options:
  -h --help          Show this screen.
  --version          Show version.
  --check            Verify the host and database without claiming work.
  --supervisor-request  Read strict fenced v2 round identity from stdin; never select another round.
  --record-admission-exception  Read a bounded approval, retained receipt and live operator lease from stdin; never claim work.
  --source-readiness=<generation>  Probe and acknowledge this exact installed v2 source generation.
  --readiness-host-config=<path>  Root-owned host qualification configuration for the readiness probe.
  --readiness-host-sha256=<sha>  Exact SHA-256 of that qualification configuration.
  --baseline-preparation-config=<path>  Root-pinned full-R9 preparation role; does not change API or submission budget.
  --baseline-preparation-sha256=<sha>  Exact immutable preparation configuration SHA-256.
  --future-baseline-preparation-config=<path>  Separately pinned future-policy role; inactive for current rounds.
  --future-baseline-preparation-sha256=<sha>  Exact immutable future preparation configuration SHA-256.
  --distributed-config=<path>  Root-pinned coordinator-only SSH/agent role; inactive for frozen epoch one.
  --distributed-sha256=<sha>  Exact immutable distributed coordinator configuration SHA-256.
  --worker_id=<id>   Stable evaluator identity; defaults to hostname.`

	opts, err := (&docopt.Parser{HelpHandler: logs.DocoptHelp}).ParseArgs(usage, os.Args[1:], server.RequireVersion())
	if err != nil {
		panic(err)
	}
	workerId, _ := opts.String("--worker_id")
	if workerId == "" {
		workerId, err = os.Hostname()
		if err != nil {
			panic(err)
		}
	}
	settings, err := controller.LoadSettings()
	if err != nil {
		panic(err)
	}
	baselineConfig, _ := opts.String("--baseline-preparation-config")
	baselineDigest, _ := opts.String("--baseline-preparation-sha256")
	if (baselineConfig == "") != (baselineDigest == "") {
		panic("baseline preparation requires both the config path and its exact SHA-256")
	}
	if baselineConfig != "" {
		if err := controller.ConfigureCompetitionRoundBaselinePreparation(settings, baselineConfig, baselineDigest); err != nil {
			panic(err)
		}
	}
	futureBaselineConfig, _ := opts.String("--future-baseline-preparation-config")
	futureBaselineDigest, _ := opts.String("--future-baseline-preparation-sha256")
	if (futureBaselineConfig == "") != (futureBaselineDigest == "") {
		panic("future baseline preparation requires both the config path and its exact SHA-256")
	}
	if futureBaselineConfig != "" {
		if settings.FutureEpochPolicy == nil {
			panic("future baseline preparation requires an explicitly approved future epoch policy")
		}
		if err := controller.ConfigureCompetitionFutureRoundBaselinePreparation(settings, futureBaselineConfig, futureBaselineDigest); err != nil {
			panic(err)
		}
	}
	distributedConfig, _ := opts.String("--distributed-config")
	distributedDigest, _ := opts.String("--distributed-sha256")
	if (distributedConfig == "") != (distributedDigest == "") {
		panic("distributed evaluation requires the coordinator role and its exact SHA-256")
	}
	if distributedConfig != "" {
		if err := controller.ConfigureCompetitionDistributedCoordinator(settings, distributedConfig, distributedDigest); err != nil {
			panic(err)
		}
	}
	recordAdmission, _ := opts.Bool("--record-admission-exception")
	if recordAdmission {
		if server.RequireEnv() != "main" {
			panic("recording executor admission requires the main environment")
		}
		if err := runWorkerProbe(func(ctx context.Context) error {
			return controller.RecordCompetitionExecutorAdmissionRequest(ctx, settings, os.Stdin)
		}); err != nil {
			panic(err)
		}
		return
	}
	supervised, _ := opts.Bool("--supervisor-request")
	readinessGeneration, _ := opts.String("--source-readiness")
	if readinessGeneration != "" {
		generation, err := strconv.ParseInt(readinessGeneration, 10, 64)
		if err != nil || generation < 1 || server.RequireEnv() != "main" {
			panic("source readiness requires an exact positive generation and main environment")
		}
		hostConfig, _ := opts.String("--readiness-host-config")
		hostDigest, _ := opts.String("--readiness-host-sha256")
		if (hostConfig == "") != (hostDigest == "") {
			panic("readiness host requires both the config path and its exact SHA-256")
		}
		if hostConfig != "" {
			if err := controller.ConfigureCompetitionReadinessHost(settings, hostConfig, hostDigest); err != nil {
				panic(err)
			}
		}
		if err := runWorkerProbe(func(ctx context.Context) error {
			return controller.AcknowledgeCompetitionSourceWorker(ctx, settings, generation, workerId)
		}); err != nil {
			panic(err)
		}
		return
	}
	var supervisorRequest *controller.CompetitionSupervisorWorkerRequest
	if supervised {
		if server.RequireEnv() != "main" {
			panic("supervised competition worker requires the main environment")
		}
		supervisorRequest, err = controller.DecodeCompetitionSupervisorWorkerRequest(os.Stdin)
		if err != nil {
			panic(err)
		}
	}
	check, _ := opts.Bool("--check")
	if check {
		worker, err := controller.NewWorker(settings, controller.PostgresStore{}, controller.CommandEvaluator{}, workerId)
		if err != nil {
			panic(err)
		}
		if err := runWorkerProbe(worker.Preflight); err != nil {
			panic(fmt.Errorf("competition worker preflight: %w", err))
		}
		return
	}
	quit := server.NewEventWithContext(context.Background())
	closeSignals := quit.SetOnSignals(syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGINT)
	defer closeSignals()
	// the process's Env, operator's global one (QD-1027), set before the
	// worker runs and never for a probe: over the smallest ServiceHost the
	// worker's own services fill, the db, Redis, metrics, the service token
	// authenticator, sidecar.yml's gates and task scheduling, every other
	// service refusing
	if _, err := core.SetProcessEnv("competitionworker", sidecarhost.NewServiceHost(quit.Ctx, &sidecarhost.ServiceHostOptions{Postgres: true})); err != nil {
		panic(err)
	}
	controller.StartRunnerHeartbeat(quit.Ctx)
	controller.StartMetrics(quit.Ctx)
	flushStats := server.StartStatsPusher(quit.Ctx)
	defer flushStats()
	var failureObservation *controller.CompetitionWorkerFailureObservation
	if supervised {
		var workerCtx context.Context
		workerCtx, failureObservation = controller.ObserveCompetitionWorkerFailure(quit.Ctx)
		err = controller.RunCompetitionSupervisorWorker(workerCtx, settings, *supervisorRequest, workerId)
	} else {
		var worker *controller.Worker
		worker, err = controller.NewWorker(settings, controller.PostgresStore{}, controller.CommandEvaluator{}, workerId)
		if err == nil {
			err = worker.Run(quit.Ctx)
		}
	}
	finishCompetitionWorkerObserved(err, supervised, os.Stderr, failureObservation)
}

// Supervised failure drains the joined worker before emitting only finite
// diagnostics. Panic retains the existing exit code and deferred owner cleanup.
func finishCompetitionWorker(err error, supervised bool, diagnostics io.Writer) {
	finishCompetitionWorkerObserved(err, supervised, diagnostics, nil)
}

// Optional owner facts come from this joined supervised invocation only.
// Healthy/canceled behavior and the exact existing panic text stay unchanged.
func finishCompetitionWorkerObserved(err error, supervised bool, diagnostics io.Writer, observation *controller.CompetitionWorkerFailureObservation) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	if supervised {
		if lines, reportErr := controller.MarshalCompetitionWorkerFailureReportLinesObserved(err, observation); reportErr == nil {
			for _, line := range lines {
				fmt.Fprintln(diagnostics, string(line))
			}
		}
		panic("competition worker failed; bounded diagnostics emitted")
	}
	panic(fmt.Errorf("competition worker: %w", err))
}

// A probe owns its cancellation through synchronous cleanup. Exiting directly
// on a signal would orphan the self-check's separate evaluator process group.
func runWorkerProbe(probe func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return probe(ctx)
}
