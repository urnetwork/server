// server/cli/dns (DNS-M5-18; §12.6, §19.4): the dns engine's API blocks on dns.bringyour.com, a block run by
// sidecarhost.Run with GET /status on port 80, {vault: no, config: yes, site: no} and user 65532. The zone's edge
// role no longer runs here: since owner decision 808 dnsedge runs in every connect block on every edge
// (server/connect/dnsedge.go), signing through each edge host's signer, server/cli/dnssigner (owner decision 809),
// and the dnsedge image and --role edge are gone (QD-1458's fourth answer). dnshost.RunHost's edge role stays as the
// in-process harness server/local and server/sidecare2e run. --role takes api alone, as the block's Dockerfile
// passes it. The API reads the core API projection at -api_url, whose default is the $UR_API_URL dns.yml's fragment
// gives a deployed block (sidecarhost.ServiceUrlFlag).
package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/dnshost"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

var (
	role      = flag.String("role", dnshost.HostRoleApi, "api, the one role this binary runs")
	port      = flag.Int("port", 80, "the block's status port, which also serves the API's routes")
	secretDir = flag.String("secret_dir", sidecarhost.ScopedVaultHome, "where the block's secret_files mount")
	apiUrl    = sidecarhost.NewServiceUrlFlag(flag.CommandLine, "api_url", sidecarhost.ApiUrlEnvName, "the core API projection origin")
)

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
	if err := checkRole(*role); err != nil {
		glog.Errorf("[dns]%v\n", err)
		logs.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGQUIT, syscall.SIGTERM)
	defer stop()

	settings, err := dnshost.LoadHostDnsSettings()
	if err != nil {
		// a dns.yml that cannot be served from never serves (dnsservice.LoadDnsSettings)
		glog.Errorf("[dns]dns.yml: %v\n", err)
		logs.Exit(1)
	}
	hostSettings := &dnshost.HostSettings{
		Dns:             settings,
		SecretDirectory: *secretDir,
		ApiUrl:          apiUrl.Url(),
	}
	setProcessEnv(ctx)
	// which networks keep their log themselves, which a reclaimed label's zone reads
	// (model/network_log_rule_follow.go)
	defer model.FollowNetworkOwnStorageRule(ctx, nil)()
	// the API releases each root's DNSKEY windows from its secret_files; a root with no window file
	// feeds no edge a window, so none of them is ready
	if err := dnshost.RunHost(ctx, dnshost.HostRoleApi, hostSettings, nil, &dnshost.HostPorts{Status: *port}); err != nil {
		panic(err)
	}
}

// The binary runs the API role alone: the edge role is dnsedge in connect's blocks (owner decision 808), so --role
// edge, which the retired dnsedge image passed, is refused with where the role went.
func checkRole(role string) error {
	switch role {
	case dnshost.HostRoleApi:
		return nil
	case dnshost.HostRoleEdge:
		return errors.New("--role edge is retired: dnsedge runs in connect's blocks (owner decision 808), signing through server/cli/dnssigner")
	}
	return errors.New("--role must be api")
}

// Sets the process's Env, operator's global one (QD-1027), before the block serves, over the smallest
// ServiceHost the API's services fill, as dnshost builds the API's own: the block dns, with Postgres, Redis,
// metrics, the service token authenticator, sidecar.yml's gates and task scheduling. What the engine's own host
// builds inside dnshost, the API's abuse gate among it, is not in it and refuses.
func setProcessEnv(ctx context.Context) {
	host := sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{Postgres: true})
	if _, err := core.SetProcessEnv("dns", host); err != nil {
		panic(err)
	}
}
