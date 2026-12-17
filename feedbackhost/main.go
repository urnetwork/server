// server/feedbackhost (SUP-M13-07; QD-1690, DESIGN-SECOND-PASS entry 28 item 16): the feedback service,
// server/feedback, in a process of its own that warp deploys as a service of its own, built dark. GET /status and the
// service's routes share the block's port, served through sidecarhost.Run, whose readiness waits for MG-F1 at the
// schema head. It holds server's Postgres pool for MG-F1 alone, Redis for the source counter, the read counter and the
// stream lease, and the support topic's hint writer, which wakes the apps as mail's does (§28.9). Its feedback tokens
// verify under the mounted svc- set (oauth-jwks-svc.json), as every block's do.
//
// Not built here, each the owner's (item 16): the block's warp file, its host, DNS and image, the bucket ops names for
// attachments (until then every attachment answers 503, the messages kept), and the process's grants in
// core.ProcessGrants, which this main sets no Env from since nothing it runs reads one.
package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/feedback"
)

var port = flag.Int("port", 80, "the block's status port, which also serves the feedback routes")

func main() {
	// before anything can log (server.ScrubCommandLogs)
	logs := server.ScrubCommandLogs()
	defer logs.Flush()

	flag.CommandLine.Init(os.Args[0], flag.ContinueOnError)
	if err := flag.CommandLine.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			logs.Exit(0)
		}
		logs.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGQUIT, syscall.SIGTERM)
	defer stop()

	if err := runHost(ctx, feedback.DefaultFeedbackSettings(), &hostDeps{}, *port); err != nil {
		panic(err)
	}
}
