package connect

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	connectcore "github.com/urnetwork/connect"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/router"
)

type RunOptions struct {
	Port                 int
	TLSDefaultHostName   string
	DirectH3LoopbackMode bool
	// Startup-only, opt-in accounting for resident SDK transfer owners.
	MemoryOwnerLedger bool
	// Optional exact host/block diagnostic scope. Empty reads the optional
	// startup Config resource; "disabled" explicitly installs no socket.
	PrivateHeapProfileTarget string
	// Optional owners for a process composing multiple service runners.
	WarpStatus       *router.WarpStatusState
	StartStatsPusher func(context.Context) func()
}

func connectWarmupTargets() []server.WarmupTarget {
	// Connect derives expected latency and verification metadata from client
	// addresses, but it does not serve API network/location search endpoints.
	return []server.WarmupTarget{server.WarmupTargetIPDatabase}
}

func (self RunOptions) Validate() error {
	if self.Port < 1 || self.Port > 65_535 {
		return fmt.Errorf("connect port %d is outside [1,65535]", self.Port)
	}
	if self.TLSDefaultHostName != strings.TrimSpace(self.TLSDefaultHostName) || strings.ContainsAny(self.TLSDefaultHostName, "/\\\x00") {
		return errors.New("connect TLS default hostname is invalid")
	}
	if self.DirectH3LoopbackMode {
		ip := net.ParseIP(self.TLSDefaultHostName)
		if ip == nil || ip.To4() == nil || !ip.IsLoopback() {
			return errors.New("direct H3 loopback mode requires an IPv4 loopback TLS default hostname")
		}
	}
	return nil
}

func exchangeSettingsForRun(options RunOptions) *ExchangeSettings {
	settings := DefaultExchangeSettings()
	// The connect service allows in-process delivery to its own residents,
	// which the Redis control then chooses by block (LocalTransportDefault
	// keeps it off until it does). alt's embedded exchange keeps the ceiling
	// off.
	settings.EnableLocalTransport = true
	// The same for forwards to its own residents, under the control's
	// `localForward` (LocalForwardDefault keeps them off until it names a
	// block).
	settings.EnableLocalForward = true
	// The same for recycles of the stuck providers the api reports
	// (client_recycle.go): StuckProviderRecycleDefault keeps them off until
	// the control names a block, and alt's exchange keeps the ceiling off.
	settings.EnableStuckProviderRecycle = true
	// §6.8's resident publishers, behind sidecar.yml's push switch as it reads
	// now: only then does the exchange subscribe every client's {scp_<C>}n,
	// since every keyspace notification on every master is matched against
	// every pattern. A switch turned on applies at the next start; one turned
	// off stops new publishers at the file's reread (sidecar_publisher.go).
	settings.EnableSidecarPush = server.CurrentSidecarConfig().Push()
	if options.MemoryOwnerLedger {
		settings.MemoryOwnerLedger = &connectcore.TransferMemoryOwnerLedger{}
		settings.payloadOwnerLedger = &residentPayloadLedger{}
	}
	if privateHeapProfileTargetsThisInstance(options.PrivateHeapProfileTarget) {
		settings.SDKPayloadOwnerLedger = &connectcore.TransferPayloadOwnerLedger{}
	}
	settings.ConnectHandlerSettings.TransportTlsSettings.DefaultHostName = options.TLSDefaultHostName
	if options.DirectH3LoopbackMode {
		// Production ingress supplies Proxy Protocol on every new UDP flow. The
		// simulator owns its exact loopback listeners and dials them directly,
		// so retaining that wrapper would discard every QUIC Initial before TLS.
		settings.ConnectHandlerSettings.EnableProxyProtocol = false
	}
	return settings
}

// Keeps the simulator-only bypass confined to a socket the same host owns.
// An ordinary production listener may still bind any configured address.
func validateRunListenIPv4(options RunOptions, listenIPv4 string) error {
	if !options.DirectH3LoopbackMode {
		return nil
	}
	ip := net.ParseIP(listenIPv4)
	if ip == nil || ip.To4() == nil || !ip.IsLoopback() {
		return fmt.Errorf("direct H3 loopback mode cannot bind %q", listenIPv4)
	}
	return nil
}

// Run serves the production connect module until ctx is canceled. The CLI and
// simulator use the same exchange, router, readiness latch, and drain path.
func Run(ctx context.Context, options RunOptions) error {
	startStatsPusher := options.StartStatsPusher
	if startStatsPusher == nil {
		startStatsPusher = server.StartStatsPusher
	}
	readiness := func(ctx context.Context) error {
		err := router.CheckStartupReadiness(ctx)
		if err != nil {
			options.WarpStatus.SetNotReady(err)
		} else {
			options.WarpStatus.SetReady()
		}
		return err
	}
	return runWithDependencies(ctx, options, readiness, startStatsPusher, server.HttpListenAndServeWithReusePort)
}

// Run's body over its dependencies, which a test replaces, with the process's dnsedge (dnsedge.go).
func runWithDependencies(
	ctx context.Context,
	options RunOptions,
	readiness func(context.Context) error,
	startStatsPusher func(context.Context) func(),
	listenAndServe func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error,
) error {
	return runWithDnsEdge(ctx, options, readiness, startConnectDnsEdge, startStatsPusher, listenAndServe)
}

// runWithDependencies with startDnsEdge, which builds dnsedge for the exchange's handler settings once connect is
// ready (dnsedge.go): nil while sidecar.yml's switch is off, and an error, which refuses connect's start, for a
// dnsedge that cannot start.
func runWithDnsEdge(
	ctx context.Context,
	options RunOptions,
	readiness func(context.Context) error,
	startDnsEdge func(context.Context, *ConnectHandlerSettings) (*connectDnsEdge, error),
	startStatsPusher func(context.Context) func(),
	listenAndServe func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error,
) error {
	if ctx == nil {
		return errors.New("connect run context is nil")
	}
	if err := options.Validate(); err != nil {
		return err
	}
	privateHeapTarget, privateHeapTargetErr := privateHeapProfileStartupTarget(options.PrivateHeapProfileTarget)
	if privateHeapTargetErr != nil {
		// A missing or invalid optional diagnostic must not gate serving.
		glog.Errorf("[connect]optional private heap configuration unavailable; continuing primary startup\n")
	}
	options.PrivateHeapProfileTarget = privateHeapTarget
	listenIPv4, _, listenPort := server.RequireListenIpPort(options.Port)
	if err := validateRunListenIPv4(options, listenIPv4); err != nil {
		return err
	}
	ConfigureMessagePools()

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Startup has no established sessions to drain. Cancel dependency reads
	// and construction immediately if the caller or a sibling has stopped.
	stopStartup := context.AfterFunc(ctx, cancel)
	defer stopStartup()
	routes := []*router.Route{}
	statusHandler := options.WarpStatus.Handler
	var exchange *Exchange
	// §12.6's edge role (owner decision 808), built before the exchange so its dns listeners hand dnsedge the
	// zone's queries from their first datagram; connect's readiness never waits on it serving
	var dnsEdge *connectDnsEdge
	var settings *ExchangeSettings
	startErr := readiness(runCtx)
	if startErr == nil {
		settings = exchangeSettingsForRun(options)
		dnsEdge, startErr = startDnsEdge(runCtx, &settings.ConnectHandlerSettings)
		if startErr != nil {
			// a dnsedge that cannot start refuses the block's start, so a deploy reverts (§12.6)
			options.WarpStatus.SetNotReady(startErr)
		}
	}
	if startErr != nil {
		glog.Infof("[connect]not ready (%s)\n", startErr)
	} else {
		if dnsEdge != nil {
			// closed last, after the exchange's listeners have stopped handing it queries
			defer dnsEdge.Close()
			settings.ConnectHandlerSettings.DnsOtherHandler = dnsEdge.DnsOtherHandler
		}
		unregisterOwnerMetrics, err := registerTransferMemoryOwnerMetrics(prometheus.DefaultRegisterer, settings.MemoryOwnerLedger)
		if err != nil {
			return fmt.Errorf("register Connect transfer owner metrics: %w", err)
		}
		defer unregisterOwnerMetrics()
		unregisterPayloadMetrics, err := registerResidentPayloadMetrics(prometheus.DefaultRegisterer, settings.payloadOwnerLedger)
		if err != nil {
			return fmt.Errorf("register Connect resident payload metrics: %w", err)
		}
		defer unregisterPayloadMetrics()
		// Preserve the last acknowledged counters after listener/drain and
		// exchange shutdown, before removing process-owned collectors.
		flushStats := func() {}
		defer func() {
			if flushStats != nil {
				flushStats()
			}
		}()
		exchange = NewExchangeFromEnv(runCtx, settings)
		defer exchange.Close()
		// the connect service's exchange takes part in the fleet's placement
		// (MOVE.md §5.4, §5.5); alt's embedded exchange does not
		stopMover := StartExchangeMover(runCtx, exchange)
		defer stopMover()
		connectRouter, err := newConnectRouterFromExchange(runCtx, cancel, exchange)
		if err != nil {
			return fmt.Errorf("initialize Connect ingress: %w", err)
		}
		statusHandler = connectStatusWithDnsEdge(dnsEdge, func(w http.ResponseWriter, r *http.Request) {
			connectRouter.statusWithWarpStatus(w, r, options.WarpStatus)
		})
		routes = append(routes, router.NewRoute("GET", "/", connectRouter.Connect))
		privateProfile, privateProfileErr := startPrivateHeapProfile(runCtx, options.PrivateHeapProfileTarget, exchange, connectRouter.connectHandler)
		if privateProfileErr != nil {
			// Optional diagnostics must not gate serving or expose private paths.
			glog.Errorf("[connect]optional private heap diagnostics unavailable; continuing primary startup\n")
		}
		defer privateProfile.Close()
		server.Warmup(connectWarmupTargets()...)
		// Only admitted candidates publish a process-identity metrics cohort.
		flushStats = startStatsPusher(runCtx)
	}
	routes = append([]*router.Route{router.NewRoute("GET", "/status", statusHandler)}, routes...)
	stopStartup()

	draining := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			options.WarpStatus.SetDrainingIfReady()
			if exchange != nil {
				exchange.Drain()
			}
			// the zone answers until the exchange has drained
			if dnsEdge != nil {
				dnsEdge.Drain()
			}
			cancel()
		case <-draining:
		}
	}()
	defer close(draining)

	go server.HandleError(func() {
		for {
			select {
			case <-runCtx.Done():
				return
			case <-time.After(30 * time.Second):
			}
			if glog.V(1) {
				glog.Infof("[connect]goroutines=%d/%d\n", runtime.NumGoroutine(), runtime.GOMAXPROCS(0))
			}
		}
	})

	glog.Infof("[connect]serving %s %s on *:%d\n", server.RequireEnv(), server.RequireVersion(), options.Port)
	err := listenAndServe(
		runCtx,
		net.JoinHostPort(listenIPv4, strconv.Itoa(listenPort)),
		router.NewRouter(runCtx, routes),
		false,
		server.HttpServerOptions{
			// This shared listener also serves /status without protocol
			// heartbeats, so retain its default kernel keepalive backstop.
			ReadTimeout:     15 * time.Second,
			WriteTimeout:    30 * time.Second,
			IdleTimeout:     5 * time.Minute,
			ShutdownTimeout: 30 * time.Second,
		},
	)
	if err != nil && runCtx.Err() == nil {
		return err
	}
	glog.Infof("[connect]close\n")
	return nil
}
