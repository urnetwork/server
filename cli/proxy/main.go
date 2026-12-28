package main

import (
	"context"
	"net"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/edgeplacement"
	"github.com/urnetwork/server/internal/loopbackpprof"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/proxy"
	"github.com/urnetwork/server/sidecarhost"
)

// this value is set via the linker, e.g.
// -ldflags "-X main.Version=$WARP_VERSION-$WARP_VERSION_CODE"
var Version string

const proxyMessagePoolByteCount connect.ByteCount = 8 << 30

func proxyWarmupTargets() []server.WarmupTarget {
	// Proxy does not query the API's search/location features or perform IP
	// geolocation. The underlying Once values remain available if a future
	// Proxy call path explicitly needs one.
	return nil
}

// resizeProxyMessagePools applies one total free-list budget across every
// message size class. ResizeMessagePools' historical one-argument form gives
// the supplied byte count to the packet classes and to each large-object
// class, so passing 8 GiB once permits roughly 24 GiB process-wide.
func resizeProxyMessagePools() {
	packetByteCount := proxyMessagePoolByteCount / 3
	connect.ResizeMessagePools(
		packetByteCount,
		proxyMessagePoolByteCount-packetByteCount,
	)
}

// Keeps the proxy process's platform control traffic on IPv4. Family policy
// is process-wide and evaluated at dial time, so it belongs at the binary
// boundary rather than on one manager-owned NetworkSpace.
func configureProxyControlFamily() {
	connect.SetControlIpFamilyPolicy(connect.IpFamilyForce4)
}

// Couples the identity-restoration hold to the deployment handoff feature.
// A plain manager used by tests remains immediately restorable; production
// releases this hold through wg.CompleteDeploymentHandoff. Every hosted window
// dials the edge `platformPlacement` chooses, the devices' dials of the api
// name try `dialPreference` first, and the devices of a client removed through
// the api close on its removal (CLIENTCLOSE.md section 5).
func newProxyDeviceManagerSettings(
	settings *proxy.ProxySettings,
	platformPlacement connect.PlatformPlacement,
	dialPreference connect.DialPreference,
) *proxy.ProxyDeviceManagerSettings {
	managerSettings := proxy.DefaultProxyDeviceManagerSettings()
	managerSettings.HoldWindowIdentityRestore = settings.EnableWgHandoff
	managerSettings.PlatformPlacement = platformPlacement
	managerSettings.DialPreference = dialPreference
	managerSettings.ClientRemoved = proxy.DefaultClientRemovedSettings()
	return managerSettings
}

// The process's placement prefers the host it runs on (edgeplacement local.go):
// a hosted window's connection to its own edge never leaves the host. The
// devices are pinned to h1, which the local preference requires. A proxy on a
// host that is no edge has nothing to prefer and places as before.
// The process's loopback pprof listener (internal/loopbackpprof), publishing
// its port in the registry the stats push gathers; nil when PROXY_PPROF=0
// turns it off or it cannot bind, which never stops the proxy from serving.
func startProxyLoopbackPprof() *loopbackpprof.Listener {
	pprofListener, err := loopbackpprof.NewFromEnv(loopbackpprof.Proxy, loopbackpprof.DefaultSettings(), prometheus.DefaultRegisterer)
	if err != nil {
		// Optional diagnostics must not gate serving.
		glog.Errorf("[proxy]loopback pprof unavailable (%s); continuing primary startup\n", err)
	}
	return pprofListener
}

func newProxyEdgePlacementSettings(localHost string) *edgeplacement.EdgePlacementSettings {
	placementSettings := edgeplacement.DefaultEdgePlacementSettings()
	placementSettings.LocalHost = localHost
	return placementSettings
}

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

	usage := `BringYour proxy server.

Usage:
  proxy [--port=<port>]
  proxy -h | --help
  proxy --version

Options:
  -h --help     Show this screen.
  --version     Show version.
  -p --port=<port>  Listen port [default: 80].`

	opts, err := (&docopt.Parser{HelpHandler: logs.DocoptHelp}).ParseArgs(usage, os.Args[1:], server.RequireVersion())
	if err != nil {
		panic(err)
	}

	// the host's own Go memory limit when the vault names one
	// (proxy_sizing.yml), before the process builds its working set; other
	// hosts keep the service's GOMEMLIMIT
	proxy.ApplyHostGoMemoryLimit()
	// GOGC 300 where that limit is at least 16 GiB (the lb edges), the
	// runtime's elsewhere (the proxy hosts); the limit stays the guard
	proxy.ApplyHostGcPercent()
	// the api's 256 MiB score page cache at that same limit, the model's 64
	// MiB elsewhere
	proxy.ApplyHostScorePageCache()

	// the PgBouncer instances directly on the blocks the rollout lists, nginx's
	// single port on the rest (server db_pgbouncer_path_rollout.go)
	server.SetServicePgBouncerPath("proxy")

	// the loopback pprof listener, off with PROXY_PPROF=0: up before
	// readiness, so a stuck start can be profiled, and serving until the
	// process exits
	pprofListener := startProxyLoopbackPprof()
	defer pprofListener.Close()

	settings := proxy.DefaultProxySettings()
	configureProxyControlFamily()

	// Use up to 8 GiB across all message-pool classes per instance.
	resizeProxyMessagePools()

	quitEvent := server.NewEventWithContext(context.Background())
	defer quitEvent.Set()

	closeFn := quitEvent.SetOnSignals(syscall.SIGQUIT, syscall.SIGTERM)
	defer closeFn()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// the process's Env, operator's global one (QD-1027), set before anything
	// serves: over the smallest ServiceHost proxy's own services fill, the
	// db, Redis, metrics, the service token authenticator, sidecar.yml's
	// gates and task scheduling, every other service refusing
	if _, err := core.SetProcessEnv("proxy", sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{Postgres: true})); err != nil {
		panic(err)
	}

	// readiness gates /status (PROXYDRAIN1.md §3.1): warpctl's new-container
	// health poll gets a 503 until the initial proxy client sync has been
	// applied, so the DNAT flip cannot beat the wg peer restore
	readiness := proxy.NewReadiness()

	// the drain coordinator runs the graceful shutdown on SIGTERM
	// (PROXYDRAIN1.md §3.2); ingress targets are registered below
	drainCoordinator := proxy.NewDrainCoordinator(readiness, settings)

	// drain on sigterm, then cancel: established socks/http tunnels and the
	// (conntrack-pinned) wg flows are served through the drain grace, and the
	// process exits the moment the drain completes rather than idling toward
	// the `docker stop -t` ceiling
	go server.HandleError(func() {
		defer cancel()
		select {
		case <-ctx.Done():
		case <-quitEvent.Ctx.Done():
			drainCoordinator.Drain(ctx)
		}
	})

	// hosted devices discover providers in this process (localclient), and
	// each answer counts toward the providers' appearance histograms. Closed
	// after the device manager, so the final write sees every device's answers.
	providerAppearances := model.NewProviderAppearances(ctx, model.DefaultProviderAppearanceSettings())
	defer providerAppearances.Close()

	// each SOCKS sign-in and WireGuard handshake of a proxy is noted for the
	// apps' Pro features notice, and written in the background at most once
	// per proxy, feature and hour (model ProxyFeatureUses). Closed after the
	// device manager, so the final write sees every listener's notes.
	proxyFeatureUses := model.NewProxyFeatureUses(ctx, model.DefaultProxyFeatureUseSettings())
	defer proxyFeatureUses.Close()

	// hosted windows dial this process's own edge while the platform's load
	// model allows it, else the edge the model chooses, not the one DNS caches
	// hand this host (connect/MOVE.md §13). Closed after the device manager,
	// so no window is left to ask it.
	edgePlacement := edgeplacement.NewEdgePlacement(ctx, newProxyEdgePlacementSettings(server.RequireHost()))
	defer edgePlacement.Close()

	proxyDeviceManagerSettings := newProxyDeviceManagerSettings(settings, edgePlacement, edgePlacement)
	proxyDeviceManagerSettings.FeatureUses = proxyFeatureUses
	proxyDeviceManager := proxy.NewProxyDeviceManager(model.WithProviderAppearances(ctx, providerAppearances), proxyDeviceManagerSettings)
	defer func() {
		_ = proxyDeviceManager.CloseAndWait(context.Background())
	}()

	// the https proxy and proxy api keep TLS 1.2 for now
	transportTls, err := server.NewTransportTlsFromConfig(server.DefaultProxyTransportTlsSettings())
	if err != nil {
		panic(err)
	}

	port, _ := opts.Int("--port")

	// Explicitly select no eager features. Importing model registers the API's
	// SearchLocal indexes, but Proxy does not query them; warming those targets
	// expands the full search tables into millions of alias/histogram objects.
	server.Warmup(proxyWarmupTargets()...)

	flushStats := server.StartStatsPusher(ctx)

	socks5Server := proxy.NewSocks5Server(
		ctx,
		cancel,
		proxyDeviceManager,
		transportTls,
		settings,
	)
	drainCoordinator.AddTarget(socks5Server)

	httpServer := proxy.NewHttpServer(
		ctx,
		cancel,
		proxyDeviceManager,
		transportTls,
		settings,
	)
	drainCoordinator.AddTarget(httpServer)

	// the wg server is NOT a drain target: its conntrack-pinned clients
	// cannot migrate until this process exits and warpctl flushes their
	// entries, so it serves until the final teardown (PROXYDRAIN1.md §3.2)
	wg := proxy.NewWgServer(
		ctx,
		cancel,
		proxyDeviceManager,
		settings,
	)
	proxy.StartIngressMetrics(socks5Server, httpServer)
	// Advertise this replacement generation before readiness. The old
	// instance tags its drain-end export for this generation, and the
	// post-readiness sequence below waits for it (the drain-complete
	// beacon) before pre-warming.
	wg.PrepareWgHandoff(ctx)
	// at drain end, export the active wg peers' endpoints so the replacement
	// instance can re-establish their sessions from the server side
	// (PROXYDRAIN1.md §3.4)
	drainCoordinator.AddBeforeExit(wg.ExportWgHandoff)
	// then end the contract compensations still deferred; their tokens stay
	// pending for recovery, as at any exit, and none runs into the teardown
	drainCoordinator.AddBeforeExit(model.QuiesceRedisContractCompensations)
	// and write the SOCKS and WireGuard uses noted during the drain
	drainCoordinator.AddBeforeExit(proxyFeatureUses.Flush)

	// the OpenVPN bridge, beside the wg server and, like it, no drain target:
	// at drain end it tells its clients to reconnect, and their new sockets
	// reach the replacement. Nil on a block without the port or a vault
	// without openvpn.yml.
	ovpn := proxy.NewOpenVpnServer(ctx, proxyDeviceManager, settings)
	if ovpn != nil {
		drainCoordinator.AddBeforeExit(ovpn.CloseForExit)
	}

	warmup := func(proxyClient *model.ProxyClient) error {
		if ovpn != nil {
			_ = ovpn.AddProxyClients(proxyClient)
		}
		return wg.AddProxyClients(proxyClient)
	}

	proxy.NewApiServer(
		ctx,
		cancel,
		proxyDeviceManager,
		transportTls,
		warmup,
		proxy.InternalApiPort,
		settings,
	)

	// the device rpc endpoint (a DeviceRemote such as a browser connects here
	// directly with the device's signed proxy id to control the hosted device)
	// is served on GET /device-rpc by the proxy api TLS listener (NewApiServer).

	// flush this instance's recently active proxy ids so a replacement
	// instance can pre-warm them during a deploy (PROXYDRAIN1.md §3.3)
	proxy.StartActivityFlusher(ctx, proxyDeviceManager, settings)

	// Each ingress must be subscribed before the first change cursor advances.
	watches := []proxy.ProxyClientWatch{wg.WatchProxyClients}
	if ovpn != nil {
		watches = append(watches, ovpn.WatchProxyClients)
	}
	notif := proxy.NewProxyClientNotification(ctx, settings, watches...)
	// flip readiness once the initial sync has been applied (wg peers
	// restored); until then /status returns 503 and warpctl will not flip
	// traffic to this instance. Readiness is gated on the sync ONLY — the
	// handoff/pre-warm sequence below never holds up the flip.
	go server.HandleError(func() {
		select {
		case <-ctx.Done():
			return
		case <-notif.InitialSyncDone():
			glog.Infof("[proxy]initial proxy client sync applied; ready\n")
			readiness.SetInitialSyncDone()
		}
		// from here this instance takes the block's new sessions, until it is
		// told to stop: the api may give the block's new WireGuard configs a
		// shared secret
		go server.HandleError(func() {
			wg.AnnounceSecretCapability(quitEvent.Ctx)
		})
		// and the api may place OpenVPN proxies here
		if ovpn != nil {
			go server.HandleError(func() {
				ovpn.AnnounceCapability(quitEvent.Ctx)
			})
		}
		// Consume the drained instance's endpoint handoff and re-establish
		// its wg sessions from the server side (PROXYDRAIN1.md §3.4).
		// ApplyWgHandoff blocks until the old instance's generation-tagged
		// export appears — written at drain END, so it doubles as the old
		// instance's drain-complete beacon (an empty peer set is the
		// completion marker on no-peer deploys) — or until the poll budget
		// expires (the old-instance-crashed fallback). Only then does the
		// pre-warm run. Sequencing the pre-warm AFTER the handoff outcome,
		// instead of racing the old instance's drain grace, keeps the reused
		// persisted window identities from running live in BOTH containers
		// during the grace, where the old side's live-ctx window eviction
		// could api-remove the exact identity this side is using
		// (REVIEW2-UPDATE1 §4.4). The accepted trade: the pre-warmed set
		// turns warm at old-drain-end rather than at flip. Customer-driven
		// lazy device opens are not blocked, but their identity restoration
		// is held: they form fresh windows during the overlap and publish that
		// snapshot when the gate opens. Wg endpoint seeding lands before the
		// pre-warmed devices establish, in the order the packets will flow.
		// The combined boundary isolates a handoff failure, always releases
		// identity restoration, and only then runs pre-warm.
		wg.CompleteDeploymentHandoff(ctx)
	})
	listenIpv4, _, listenPort := server.RequireListenIpPort(port)

	glog.Infof(
		"Listen %s:%d, api (:%d), socks5 (:%d), http (:%d), https (:%d)",
		listenIpv4,
		listenPort,
		proxy.InternalApiPort,
		proxy.InternalSocksPort,
		proxy.InternalHttpPort,
		proxy.InternalHttpsPort,
	)

	reusePort := false

	httpServerOptions := server.HttpServerOptions{
		ReadTimeout:     15 * time.Second,
		WriteTimeout:    30 * time.Second,
		IdleTimeout:     5 * time.Minute,
		ShutdownTimeout: 30 * time.Second,
	}

	err = server.HttpListenAndServeWithReusePort(
		ctx,
		net.JoinHostPort(listenIpv4, strconv.Itoa(listenPort)),
		proxy.NewStatusHandler(ctx, readiness),
		reusePort,
		httpServerOptions,
	)
	if err != nil {
		panic(err)
	}

	select {
	case <-ctx.Done():
	}
	flushStats()

	if drainCoordinator.Drained() {
		// a graceful drained shutdown; exit promptly and cleanly so `docker
		// stop` returns immediately instead of waiting toward its -t ceiling
		logs.Exit(0)
	}
	logs.Exit(1)
}
