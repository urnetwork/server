package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/platformauth"
	"github.com/urnetwork/server/v2026/taskworker"
)

func main() {
	// Address and identifier scrubbing for everything this process writes to
	// stdout and stderr, installed before anything can log. A failure here is
	// fatal: the process says why and refuses to start, so nothing is logged
	// unscrubbed (owner 2026-12-08). Every way out of main flushes it first, so
	// the last lines written, a failure's report included, are not lost: the
	// deferred Flush for a return or a panic, logs.Exit for an exit, and
	// logs.DocoptHelp for docopt's own. See server.ScrubCommandLogs.
	logs := server.ScrubCommandLogs()
	defer logs.Flush()

	usage := `BringYour task worker.

Usage:
  taskworker [--port=<port>] [--count=<count>] [--batch_size=<batch_size>]
  taskworker init-tasks
  taskworker platform-auth-issue [--root=<root>] [--manual]
  taskworker -h | --help
  taskworker --version

Options:
  -h --help     Show this screen.
  --version     Show version.
  -p --port=<port>  Listen port [default: 80].
  -n --count=<count>  Number of worker processes [default: 8].
  -b --batch_size=<batch_size>  Batch size [default: 4].
  --root=<root>  The platform-auth root file [default: /srv/warp/secrets/platform_auth_root.yml].
  --manual  Issue now, outside the daily schedule (the watch alerts on it).`

	opts, err := (&docopt.Parser{HelpHandler: logs.DocoptHelp}).ParseArgs(usage, os.Args[1:], server.RequireVersion())
	if err != nil {
		panic(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGQUIT, syscall.SIGTERM)
	defer stop()
	initTasks, err := opts.Bool("init-tasks")
	if err != nil {
		panic(err)
	}
	if initTasks {
		taskworker.InitTasks(ctx)
		return
	}
	// the issuing job of the fronts' post-quantum server keys: one run, by a
	// daily timer on one host with the root mounted for it alone
	// (platformauth, connect PLATFORM-AUTH.md)
	if platformAuthIssue, _ := opts.Bool("platform-auth-issue"); platformAuthIssue {
		root, err := opts.String("--root")
		if err != nil {
			panic(err)
		}
		manual, _ := opts.Bool("--manual")
		server.SetServicePgBouncerPath("taskworker")
		if err := platformauth.RunIssue(ctx, root, manual); err != nil {
			panic(err)
		}
		return
	}
	port, err := opts.Int("--port")
	if err != nil {
		panic(err)
	}
	count, err := opts.Int("--count")
	if err != nil {
		panic(err)
	}
	batchSize, err := opts.Int("--batch_size")
	if err != nil {
		panic(err)
	}
	// GOGC 400 under an 8 GiB soft memory limit, before the process builds its
	// working set (server CPUOPT21.md do now 3, taskworker/runtime_settings.go)
	taskworker.ApplyRuntimeSettings()
	// 128 MiB of checked client-key records instead of the model's 32 MiB
	// (server CPUOPT21.md do now 6)
	model.ResizeStClientKeyRecordCache(model.ServiceStClientKeyRecordCacheMaxByteCount)
	// the PgBouncer instances directly on the blocks the rollout lists, nginx's
	// single port on the rest (server db_pgbouncer_path_rollout.go); init-tasks,
	// which returns above, keeps the single port
	server.SetServicePgBouncerPath("taskworker")
	// one 256 MiB free-list allowance for the message pools, a ceiling the
	// free lists grow to only as buffers come back to them, instead of the
	// library's 2 MiB (server.ServiceMessagePoolByteCount)
	server.ResizeServiceMessagePools(server.ServiceMessagePoolByteCount)
	// the loopback pprof listener, off with TASKWORKER_PPROF=0
	// (internal/loopbackpprof)
	if err := taskworker.Run(ctx, taskworker.RunOptions{Port: port, Count: count, BatchSize: batchSize, LoopbackPprof: true}); err != nil {
		panic(err)
	}
}
