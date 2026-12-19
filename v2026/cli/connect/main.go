package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	connectserver "github.com/urnetwork/server/v2026/connect"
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
	// no verbose level outside local development: a debug raise would log
	// destinations and session pairs (server.RefuseTrafficVerbosity)
	logs.RefuseTrafficVerbosity()

	usage := `BringYour connect server.

Usage:
  connect [--port=<port>] [--memory-owner-ledger] [--private-heap-profile-target=<target>]
  connect -h | --help
  connect --version

Options:
  -h --help     Show this screen.
  --version     Show version.
  -p --port=<port>  Listen port [default: 80].
  --memory-owner-ledger  Enable fixed resident transfer-owner metrics.
  --private-heap-profile-target=<target>  Root-only host/block, disabled, or optional startup Config [default: config].`

	opts, err := (&docopt.Parser{HelpHandler: logs.DocoptHelp}).ParseArgs(usage, os.Args[1:], server.RequireVersion())
	if err != nil {
		panic(err)
	}
	port, err := opts.Int("--port")
	if err != nil {
		panic(err)
	}
	memoryOwnerLedger, err := opts.Bool("--memory-owner-ledger")
	if err != nil {
		panic(err)
	}
	privateHeapTarget, err := opts.String("--private-heap-profile-target")
	if err != nil {
		panic(err)
	}
	if privateHeapTarget == "config" {
		privateHeapTarget = ""
	}
	// the PgBouncer instances directly on the blocks the rollout lists, nginx's
	// single port on the rest (server db_pgbouncer_path_rollout.go)
	server.SetServicePgBouncerPath("connect")
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGQUIT, syscall.SIGTERM)
	defer stop()
	// the loopback pprof listener, off with CONNECT_PPROF=0 (connect/pprof_listener.go)
	if err := connectserver.Run(ctx, connectserver.RunOptions{Port: port, MemoryOwnerLedger: memoryOwnerLedger, PrivateHeapProfileTarget: privateHeapTarget, LoopbackPprof: true}); err != nil {
		panic(err)
	}
}
