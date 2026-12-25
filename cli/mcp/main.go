package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/mcp"
	"github.com/urnetwork/server/sidecarhost"
)

var (
	host = flag.String("host", "0.0.0.0", "host to listen on")
	port = flag.Int("port", 80, "port number to listen on")
	p    = flag.Int("p", 80, "port number to listen on (short form)")
)

func main() {
	// Address and identifier scrubbing for everything this process writes to
	// stdout and stderr, installed before anything can log. A failure here is
	// fatal: the process says why and refuses to start, so nothing is logged
	// unscrubbed (owner 2026-12-08). Every way out of main flushes it first, so
	// the last lines written, a failure's report included, are not lost: the
	// deferred Flush for a return or a panic, and logs.Exit for an exit. See
	// server.ScrubCommandLogs.
	logs := server.ScrubCommandLogs()
	defer logs.Flush()

	// the flag package's own exit on a bad flag or -h would lose what it
	// wrote: it reports and the process exits as ExitOnError does, flushed
	flag.CommandLine.Init(os.Args[0], flag.ContinueOnError)
	if err := flag.CommandLine.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			logs.Exit(0)
		}
		logs.Exit(2)
	}
	// the PgBouncer instances directly on the blocks the rollout lists, nginx's
	// single port on the rest (server db_pgbouncer_path_rollout.go)
	server.SetServicePgBouncerPath("mcp")
	// one 256 MiB free-list allowance for the message pools, a ceiling the
	// free lists grow to only as buffers come back to them, instead of the
	// library's 2 MiB (server.ServiceMessagePoolByteCount)
	server.ResizeServiceMessagePools(server.ServiceMessagePoolByteCount)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGQUIT, syscall.SIGTERM)
	defer stop()
	// the process's Env, operator's global one (QD-1027), set before anything
	// serves: over the smallest ServiceHost mcp's own services fill, the db,
	// Redis, metrics, the service token authenticator, sidecar.yml's gates
	// and task scheduling, every other service refusing
	if _, err := core.SetProcessEnv("mcp", sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{Postgres: true})); err != nil {
		panic(err)
	}
	if err := mcp.Run(ctx, mcp.RunOptions{Port: *port}); err != nil {
		panic(err)
	}
}
