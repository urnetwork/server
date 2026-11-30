// server/cli/dnssigner (DNS-808 T4; §12.6's keys, §19.4's dns row, §19.5's W12, §19.11's dnssigner class; owner
// decision 809): each edge host's dns signer, one host-pinned warp service a host, dnssigner-<host>, which
// build/all/run.sh imports this one image under. It is the one process on its host that holds the current ZSK:
// dnshost.RunSigner serves dnsservice's signer on the unix socket dns.yml's signer.socket names, in warp's run mount,
// and signs what its host's connect blocks ask, in-root RRsets alone, at signatures_per_second for answers and
// signer.check_per_second for self-checks, so a flaw in connect, which parses untrusted transport traffic, yields
// signatures while it lasts but never the key.
//
// A block run by sidecarhost.Run with GET /status on port 80, {vault: no, config: yes, site: no, run: yes} and user
// 65532 (warp/services/sidecar-blocks/dnssigner.yml). Its one secret file, the ZSK, warp mounts from the signer-only
// home outside the vault tree into -secret_dir. It holds no Redis or Postgres handle at all. A dns.yml that does
// not load, a ZSK file that is missing or refused, or a socket it cannot take leaves it serving /status not ready, so
// a deploy reverts while the old signer keeps its socket.
package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/dnshost"
	"github.com/urnetwork/server/sidecarhost"
)

// The process's name, as core's grants and the block's log name it.
const signerProcess = "dnssigner"

var (
	port      = flag.Int("port", 80, "the block's status port")
	secretDir = flag.String("secret_dir", sidecarhost.ScopedVaultHome, "where the block's secret_files mount: the current ZSK")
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
	if flag.CommandLine.NArg() != 0 {
		glog.Errorf("[dnssigner]takes flags alone\n")
		logs.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGQUIT, syscall.SIGTERM)
	defer stop()

	dnsSettings, err := dnshost.LoadHostDnsSettings()
	if err != nil {
		glog.Errorf("[dnssigner]dns.yml: %v\n", err)
	}
	setProcessEnv(ctx)
	if err := dnshost.RunSigner(ctx, signerHostSettings(dnsSettings, err, *secretDir), nil, &dnshost.HostPorts{Status: *port}); err != nil {
		panic(err)
	}
}

// The signer block's settings: dns.yml, which a load that failed leaves out, so the block serves not ready, and the
// directory its secret_files mount in, where it reads the ZSK.
func signerHostSettings(dnsSettings *dnsservice.DnsSettings, dnsErr error, secretDirectory string) *dnshost.HostSettings {
	if dnsErr != nil {
		dnsSettings = nil
	}
	return &dnshost.HostSettings{
		Dns:             dnsSettings,
		SecretDirectory: secretDirectory,
	}
}

// Sets the process's Env, operator's global one (QD-1027), before the block serves, over the smallest ServiceHost:
// the signer's, with no Redis or Postgres handle at all, so its Env refuses both. dnshost.RunSigner builds the
// engine's own host the same way.
func setProcessEnv(ctx context.Context) {
	host := sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{})
	host.Redis = nil
	if _, err := core.SetProcessEnv(signerProcess, host); err != nil {
		panic(err)
	}
}
