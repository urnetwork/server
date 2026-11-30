package dnshost

// The host's signer as a block (owner decision 809; §19.4's dns row, §19.5's W12): dnssigner, one host-pinned warp
// service a host, the one process there that holds the current ZSK. It serves dnsservice.DnsSignerService on
// dns.yml's signer.socket in warp's run mount, which only the signer and connect mount, and signs what its host's
// connect blocks ask, in-root RRsets alone, at signatures_per_second for answers and signer.check_per_second for
// self-checks. It holds no Redis or Postgres handle at all. Ready once its key is loaded and its socket bound:
// a ZSK file that is missing or refused, or a socket that cannot be taken, leaves it serving /status not ready,
// so a deploy reverts while the old signer keeps its socket.

import (
	"context"
	"fmt"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server/sidecarhost"
)

// The signer block's service, as urnetwork_<svc>_* and its log name it.
const hostSignerService = "dnssigner"

// The signer (see the file header) on host, whose Redis is never read: the ZSK from deps.Zsk or the secret
// directory's HostZskFileName, served on deps.SignerListener or settings' signer.socket. Returns the engine, or a
// not-ready one and why when the key or the socket cannot be had.
func NewSignerHost(ctx context.Context, host *sidecar.ServiceHost, settings *HostSettings, deps *HostDeps) (sidecar.Engine, error) {
	if deps == nil {
		deps = &HostDeps{}
	}
	if settings == nil || settings.Dns == nil {
		return notReadyEngine{}, fmt.Errorf("dnssigner: no dns.yml")
	}
	if deps.SignerListener == nil && settings.Dns.Signer.Socket == "" {
		return notReadyEngine{}, fmt.Errorf("dnssigner: dns.yml names no signer.socket")
	}
	zsk := deps.Zsk
	if zsk == nil {
		zskData, err := readHostSecret(settings, HostZskFileName)
		if err != nil {
			return notReadyEngine{}, fmt.Errorf("dnssigner: zsk: %w", err)
		}
		if zsk, err = dnsservice.LoadZsk(zskData); err != nil {
			return notReadyEngine{}, fmt.Errorf("dnssigner: zsk: %w", err)
		}
	}
	service, err := dnsservice.NewDnsSignerService(ctx, host, settings.Dns, &dnsservice.DnsSignerServiceDeps{
		Zsk:      zsk,
		Listener: deps.SignerListener,
	})
	if err != nil {
		if deps.SignerListener != nil {
			deps.SignerListener.Close()
		}
		return notReadyEngine{}, fmt.Errorf("dnssigner: %w", err)
	}
	return service, nil
}

// Runs the signer as a block until ctx ends, through sidecarhost.Run (§19.4): GET /status on its status port,
// ready only once the key is loaded and the socket bound, with no Redis or Postgres handle at all. A signer
// that cannot start logs why and serves /status not ready. Returns early only for options no block could run.
func RunSigner(ctx context.Context, settings *HostSettings, deps *HostDeps, ports *HostPorts) error {
	return runSigner(ctx, settings, deps, ports, sidecarhost.Run)
}

// RunSigner over run, which a test replaces.
func runSigner(ctx context.Context, settings *HostSettings, deps *HostDeps, ports *HostPorts, run func(context.Context, *sidecarhost.RunOptions) error) error {
	if deps == nil {
		deps = &HostDeps{}
	}
	if ports == nil {
		ports = &HostPorts{}
	}
	var runSettings *sidecarhost.RunSettings
	if settings != nil {
		runSettings = settings.Run
	}
	host := sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{ServiceTokens: deps.ServiceTokens})
	// a signer holds no Redis or Postgres handle at all
	host.Redis = nil
	engine, err := NewSignerHost(ctx, host, settings, deps)
	if err != nil {
		glog.Errorf("[dnssigner]not ready: %v\n", err)
	}
	return run(ctx, &sidecarhost.RunOptions{
		Service:        hostSignerService,
		StatusPort:     ports.Status,
		StatusListener: deps.StatusListener,
		Settings:       runSettings,
		Engine:         engine,
	})
}
