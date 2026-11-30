// server/cli/searchsigner (CSRV-M13-01; D-CSRV-1, DESIGN-COMPUTE §14.2's Search signer row, §21.5, CA-93): the search
// payer key's engine, internal, one warp block on each of the signer's own hosts, run by searchsignerhost.RunHost
// through sidecarhost.Run, with GET /status on port 80 and the signer's API on an mTLS port of its own that only the
// compute block's client certificate reaches. It has no expose alias and no public route, {vault: no, config: yes,
// site: no} and user 65532. Its secret_files are its own and none of the compute block's: its own Postgres role
// (pg-searchsigner.yml), its own Redis instance (redis-searchsigner.yml), the keys, the listener's credentials, the
// Base sources, the float's credentials and grafana-push-searchsigner.yml (warp's sidecar-blocks/searchsigner.yml).
// Signing stays off unless config's searchsigner.yml turns it on (D-CPHASE-9).
package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/searchsignerhost"
	"github.com/urnetwork/server/sidecarhost"
)

var port = flag.Int("port", 80, "the block's status port")
var signerPort = flag.Int("signer_port", 9443, "the port the signer's mTLS API listens on, which the compute block's client reaches")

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

	// the process's Env, operator's global one (QD-1027), set before the block serves: its own Redis instance
	// (redis-searchsigner.yml) and metrics, and the db the searchsigner process is granted, its own database
	// (pg-searchsigner.yml); none of the platform's services, so every other one refuses
	if _, err := core.SetProcessEnv("searchsigner", &sidecar.ServiceHost{Redis: sidecarhost.NewRedis(nil), Metrics: sidecarhost.NewMetrics()}); err != nil {
		panic(err)
	}
	// the signer's egress for its sanctions lists and its funder, the block's own client
	settings := searchsignerhost.DefaultHostSettings()
	if err := searchsignerhost.RunHost(ctx, settings, &searchsignerhost.HostDeps{Egress: searchsignerhost.NewHostEgress(settings)}, *port, *signerPort); err != nil {
		panic(err)
	}
}
