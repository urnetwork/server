package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/api"
	"github.com/urnetwork/server/v2026/model"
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

	usage := `BringYour API server.

Usage:
  api [--port=<port>]
  api -h | --help
  api --version

Options:
  -h --help     Show this screen.
  --version     Show version.
  -p --port=<port>  Listen port [default: 80].`

	opts, err := (&docopt.Parser{HelpHandler: logs.DocoptHelp}).ParseArgs(usage, os.Args[1:], server.RequireVersion())
	if err != nil {
		panic(err)
	}
	port, err := opts.Int("--port")
	if err != nil {
		panic(err)
	}
	// GOGC 400 under a 10 GiB soft memory limit, before the process builds
	// its working set (server CPUOPT20.md api 1, api/runtime_settings.go)
	api.ApplyRuntimeSettings()
	// the PgBouncer instances directly on the blocks the rollout lists, nginx's
	// single port on the rest (server db_pgbouncer_path_rollout.go)
	server.SetServicePgBouncerPath("api")
	// one 256 MiB free-list allowance for the message pools, a ceiling the
	// free lists grow to only as buffers come back to them, instead of the
	// library's 2 MiB (server.ServiceMessagePoolByteCount)
	server.ResizeServiceMessagePools(server.ServiceMessagePoolByteCount)
	// 256 MiB of decoded score pages instead of the model's 64 MiB (server
	// CPUOPT21.md do now 4)
	model.ResizeClientScorePageCache(model.ServiceClientScorePageCacheMaxBytes)
	// 128 MiB of checked client-key records instead of the model's 32 MiB
	// (server CPUOPT21.md do now 6)
	model.ResizeStClientKeyRecordCache(model.ServiceStClientKeyRecordCacheMaxByteCount)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGQUIT, syscall.SIGTERM)
	defer stop()
	// the loopback pprof listener, off with API_PPROF=0 (internal/loopbackpprof)
	if err := api.Run(ctx, api.RunOptions{Port: port, LoopbackPprof: true}); err != nil {
		panic(err)
	}
}
