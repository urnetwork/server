package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	gossipserver "github.com/urnetwork/server/gossip"
	"github.com/urnetwork/server/sidecarhost"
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

	usage := `BringYour extender gossip server.

Usage:
  gossip [--port=<port>]
  gossip -h | --help
  gossip --version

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
	// 8 processors and GOGC 400 under an 8 GiB soft limit, unless the service's
	// environment names its own (gossip/runtime_settings.go)
	gossipserver.ApplyRuntimeSettings()
	// the PgBouncer instances directly on the blocks the rollout lists, nginx's
	// single port on the rest (server db_pgbouncer_path_rollout.go)
	server.SetServicePgBouncerPath("gossip")
	// one 256 MiB free-list allowance for the message pools, a ceiling the
	// free lists grow to only as buffers come back to them, instead of the
	// library's 2 MiB (server.ServiceMessagePoolByteCount)
	server.ResizeServiceMessagePools(server.ServiceMessagePoolByteCount)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGQUIT, syscall.SIGTERM)
	defer stop()
	// the process's Env, operator's global one (QD-1027), set before anything
	// serves: over the smallest ServiceHost gossip's own services fill, the
	// db, Redis, metrics, the service token authenticator, sidecar.yml's
	// gates and task scheduling, every other service refusing
	if _, err := core.SetProcessEnv("gossip", sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{Postgres: true})); err != nil {
		panic(err)
	}
	if err := gossipserver.Run(ctx, gossipserver.RunOptions{Port: port}); err != nil {
		panic(err)
	}
}
