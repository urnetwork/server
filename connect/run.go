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
	"github.com/urnetwork/server/internal/loopbackpprof"
	"github.com/urnetwork/server/model"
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
	// Serves pprof on a loopback port for the run (internal/loopbackpprof),
	// unless CONNECT_PPROF turns it off. The connect command sets it; a process
	// composing several runners and the tests leave it off.
	LoopbackPprof bool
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
	// The connect service delivers to its own residents in process on every
	// block (LocalTransportDefault); the Redis control can turn blocks off.
	// An exchange another program embeds keeps the ceiling off.
	settings.EnableLocalTransport = true
	// The same for forwards to its own residents, under the control's
	// `localForward` (LocalForwardDefault).
	settings.EnableLocalForward = true
	// The connect service recycles the stuck providers the api reports
	// (client_recycle.go) on every block, with no runtime control; alt's
	// exchange keeps the ceiling off.
	settings.EnableStuckProviderRecycle = true
	// The formats of the records it writes: typed, unless connect.yml sets
	// one back to gob (CPUOPT7.md §12, exchange_record_format.go).
	settings.ExchangeRecordFormatSettings = *exchangeRecordFormatSettingsFromConfig()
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

func runWithDependencies(
	ctx context.Context,
	options RunOptions,
	readiness func(context.Context) error,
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
	// the lb_alt front (LBALT-IMPL.md §2.8): its route file and every
	// certificate load before /status first answers, and a failure fails the
	// start. Without WARP_LBALT_ROUTE_FILE it is nil and nothing changes.
	publicFront, frontErr := newFrontServerFromEnv()
	if frontErr != nil {
		return fmt.Errorf("load the lb_alt front: %w", frontErr)
	}
	ConfigureMessagePools()
	settings := exchangeSettingsForRun(options)
	// counts the process's runtime timer changes by site and horizon
	// (timer_census.go, CPUOPT7 §11) for its whole life, as the pprof
	// listener below profiles it, when the settings give a sample period.
	// The default leaves it off (CPUOPT20).
	stopTimerCensus, timerCensusErr := startTimerCensus(&settings.TimerCensus)
	if timerCensusErr != nil {
		// Optional diagnostics must not gate serving.
		glog.Errorf("[connect]timer census unavailable (%s); continuing primary startup\n", timerCensusErr)
	} else {
		defer stopTimerCensus()
	}
	if options.LoopbackPprof {
		// up before readiness, so a stuck start can be profiled, and closed
		// last, after the drain
		pprofSettings := loopbackpprof.DefaultSettings()
		pprofSettings.StartTimerCensus = func() (func() string, error) {
			return startTimerCensusReport(&settings.TimerCensus)
		}
		pprofListener, err := loopbackpprof.NewFromEnv(loopbackpprof.Connect, pprofSettings, prometheus.DefaultRegisterer)
		if err != nil {
			// Optional diagnostics must not gate serving.
			glog.Errorf("[connect]loopback pprof unavailable (%s); continuing primary startup\n", err)
		}
		defer pprofListener.Close()
	}

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Startup has no established sessions to drain. Cancel dependency reads
	// and construction immediately if the caller or a sibling has stopped.
	stopStartup := context.AfterFunc(ctx, cancel)
	defer stopStartup()
	routes := []*router.Route{}
	statusHandler := frontStatusHandler(publicFront, options.WarpStatus)
	var exchange *Exchange
	if err := readiness(runCtx); err != nil {
		glog.Infof("[connect]not ready (%s)\n", err)
	} else {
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
		// the keys of the contracts' user side, held until the drain is over
		go server.HandleError(func() { model.RunContractUserKeys(runCtx) })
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
		// the platform's post-quantum signer: this host's server key, read in
		// the background, which the front and the QUIC listeners sign each
		// asking connection's exporter with (platform_auth.go)
		connectRouter.connectHandler.setPlatformAuthSigner(newPlatformAuthSignerFromEnv(runCtx))
		statusHandler = func(w http.ResponseWriter, r *http.Request) {
			connectRouter.statusWithWarpStatus(w, r, options.WarpStatus, publicFront)
		}
		routes = append(routes, newConnectRoutes(connectRouter.Connect)...)
		privateProfile, privateProfileErr := startPrivateHeapProfile(runCtx, options.PrivateHeapProfileTarget, exchange, connectRouter.connectHandler)
		if privateProfileErr != nil {
			// Optional diagnostics must not gate serving or expose private paths.
			glog.Errorf("[connect]optional private heap diagnostics unavailable; continuing primary startup\n")
		}
		defer privateProfile.Close()
		server.Warmup(connectWarmupTargets()...)
		if publicFront != nil {
			// every public socket is bound before the private listener below
			// first answers /status
			if err := publicFront.startWithRouter(runCtx, connectRouter); err != nil {
				return fmt.Errorf("start the lb_alt front: %w", err)
			}
			defer publicFront.close()
		}
		// Only admitted candidates publish a process-identity metrics cohort.
		flushStats = startStatsPusher(runCtx)
	}
	routes = append([]*router.Route{router.NewRoute("GET", "/status", statusHandler)}, routes...)
	stopStartup()

	draining := make(chan struct{})
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		select {
		case <-ctx.Done():
			// D12's order, with the front draining alongside the exchange
			// while its transports can still send (front_drain.go)
			drainConnect(options.WarpStatus, publicFront, func() {
				if exchange != nil {
					timeout := exchange.settings.DrainAllTimeout
					if publicFront != nil {
						if frontTimeout := publicFront.settings.drainDeadlineTimeout(); 0 < frontTimeout {
							timeout = min(timeout, frontTimeout)
						}
					}
					exchange.drainFor(timeout)
				}
			}, cancel)
		case <-draining:
		}
	}()
	defer func() {
		close(draining)
		<-drainDone
	}()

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
