package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/internal/loopbackpprof"
	"github.com/urnetwork/server/internal/privateprovidercapture"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/stats"
)

var readyGauge = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "api",
	Name:      "ready",
	Help:      "1 when the migration-aware pg+redis startup gate passed and the instance is not draining",
})

var reservedUploadStartupFailedGauge = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "api",
	Name:      "reserved_upload_startup_failed",
	Help:      "1 while the configured reserved validator upload admission has not started on this process; it retries, reserved uploads are answered 503 until it starts, and every other route serves",
})

func init() {
	prometheus.MustRegister(readyGauge)
	prometheus.MustRegister(reservedUploadStartupFailedGauge)
}

// Ends the contract compensations the process's routes deferred, as the proxy
// does before exit: their tokens stay pending for recovery. A test observes the
// call through this seam.
var quiesceContractCompensations = model.QuiesceRedisContractCompensations

const contractCompensationQuiesceTimeout = 5 * time.Second

// Waits, within a bound, for the names that the network name checks compare
// with. A test observes the call through this seam.
var waitForNetworkNames = model.WaitForNetworkNames

// Starts what the process keeps in memory and runs beside its routes, once it is
// ready to; it waits for no load. A test replaces it through this seam.
var startApiBackground = func(processCtx context.Context) *stats.Stats {
	server.Warmup(apiWarmupTargets()...)
	// the key-history and extender directory signers (G6, G8, connect
	// PLATFORM-AUTH.md §11, §12); none without WARP_HOST
	controller.StartApiPlatformSigners(processCtx)
	statsHandle := stats.Enable(processCtx, nil)
	if _, err := statsHandle.StartUpload(nil); err != nil {
		glog.Infof("[api]stats upload init err=%s\n", err)
	}
	oauth.NewReaperWithDefaults(processCtx)
	return statsHandle
}

type RunOptions struct {
	Port int
	// Optional owners for a process composing multiple service runners.
	WarpStatus       *router.WarpStatusState
	StartStatsPusher func(context.Context) func()
	// Serves pprof on a loopback port for the run (internal/loopbackpprof),
	// unless API_PPROF turns it off. The api command sets it; a process
	// composing several services leaves it off.
	LoopbackPprof bool
}

// The lb streams the request body of a `streamable_paths` route through at
// the client's pace and marks it (router.RequestBufferingHeader); this
// replaces the ReadTimeout and WriteTimeout below for that request. The
// idle window outlasts the lb's client_body_timeout (15s) so the lb, not
// the service, is what cuts a stalled client; the response timeout is the
// WriteTimeout, restarted once the body is in hand instead of at the
// headers. Every other route keeps the server timeouts: the lb hands it a
// whole body at lan speed.
var apiStreamingBody = router.StreamingBody{
	IdleTimeout:     30 * time.Second,
	ResponseTimeout: 30 * time.Second,
	DrainTimeout:    5 * time.Second,
}

func apiWarmupTargets() []server.WarmupTarget {
	// API serves the complete model/controller surface, including every search
	// and location feature currently registered by the server. Keep this list
	// explicit: a new target must not become resident merely because it exists.
	return []server.WarmupTarget{
		server.WarmupTargetIPDatabase,
		server.WarmupTargetNetworkNameSearch,
		server.WarmupTargetLocationSearch,
		server.WarmupTargetCountryLocations,
		server.WarmupTargetLocationDirectory,
	}
}

func activateAfterReadiness(
	ctx context.Context,
	readiness func(context.Context) error,
	activate func(),
) error {
	if err := readiness(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	activate()
	return nil
}

func (self RunOptions) Validate() error {
	if self.Port < 1 || self.Port > 65_535 {
		return fmt.Errorf("api port %d is outside [1,65535]", self.Port)
	}
	return nil
}

// Run serves the production API module until ctx is canceled. Production
// commands and integration harnesses share this runner so route construction,
// readiness, warmup, metrics, and drain behavior cannot diverge.
func Run(ctx context.Context, options RunOptions) error {
	controller.InstallComputeEnclaveWallet()
	controller.InstallComputeAbuseHoldRooms()
	// the model files config holds are checked beside the start, not before it: until its check ends a file answers 503
	server.ConfigComputeModelStore().Check()
	// the skill library too comes beside the start
	skillPackOrigin.Read(0)
	startStatsPusher := options.StartStatsPusher
	if startStatsPusher == nil {
		startStatsPusher = server.StartStatsPusher
	}
	return runWithDependencies(ctx, options, ReadinessCheck, startStatsPusher, server.HttpListenAndServeWithReusePort)
}

// The command and tests exercise the same startup and drain wiring. Only the
// external readiness, metrics transport, and HTTP listener are replaceable.
func runWithDependencies(
	ctx context.Context,
	options RunOptions,
	readiness func(context.Context) error,
	startStatsPusher func(context.Context) func(),
	listenAndServe func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error,
) error {
	if ctx == nil {
		return errors.New("api run context is nil")
	}
	if err := options.Validate(); err != nil {
		return err
	}
	if options.LoopbackPprof {
		// up before readiness, so a stuck start can be profiled, and closed
		// last, after the drain
		pprofListener, err := loopbackpprof.NewFromEnv(loopbackpprof.Api, loopbackpprof.DefaultSettings(), prometheus.DefaultRegisterer)
		if err != nil {
			// Optional diagnostics must not gate serving.
			glog.Errorf("[api]loopback pprof unavailable (%s); continuing primary startup\n", err)
		}
		defer pprofListener.Close()
	}

	processCtx, processCancel := context.WithCancel(context.Background())
	defer processCancel()
	serveCtx, serveCancel := context.WithCancel(processCtx)
	defer serveCancel()

	draining := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			options.WarpStatus.SetDrainingIfReady()
			readyGauge.Set(0)
			serveCancel()
		case <-draining:
		}
	}()
	defer close(draining)

	go server.HandleError(func() {
		for {
			select {
			case <-processCtx.Done():
				return
			case <-time.After(30 * time.Second):
			}
			if glog.V(1) {
				glog.Infof("[api]goroutines=%d/%d\n", runtime.NumGoroutine(), runtime.GOMAXPROCS(0))
			}
		}
	})

	var statsHandle *stats.Stats
	admitted := false
	flushStats := func() {}
	if err := activateAfterReadiness(ctx, readiness, func() {
		statsHandle = startApiBackground(processCtx)
		// A process that serves before its names are loaded cannot answer a name
		// check (model/network_name_load.go), so the process it replaces serves
		// until then. Past the bound it serves without them, and only the name
		// checks wait.
		startTime := time.Now()
		if waitForNetworkNames(ctx) {
			glog.Infof("[api]network names loaded, the start waited %s\n", time.Since(startTime).Round(time.Millisecond))
		} else {
			glog.Infof("[api]network names not loaded after %s\n", time.Since(startTime).Round(time.Millisecond))
		}
	}); err != nil {
		glog.Infof("[api]not ready (%s)\n", err)
		options.WarpStatus.SetNotReady(err)
		readyGauge.Set(0)
	} else if ctx.Err() == nil {
		admitted = true
		options.WarpStatus.SetReady()
		readyGauge.Set(1)
		// Rejected candidates keep /status and logs, but must not allocate a
		// fresh process cohort in the remote metrics store on every retry.
		flushStats = startStatsPusher(processCtx)
		if ctx.Err() != nil {
			options.WarpStatus.SetDrainingIfReady()
			readyGauge.Set(0)
		}
	} else {
		options.WarpStatus.SetDrainingIfReady()
		readyGauge.Set(0)
	}
	if statsHandle != nil {
		defer statsHandle.Close()
	}
	// This bounded cache is separate from mutable JWT account authentication.
	// It owns its real refresh loop before the route is exposed; HTTP drain
	// completes before the deferred close joins leases and closes RPC clients.
	var apiRouter *router.Router
	closeApiRouter := func() {}
	var err error
	if admitted {
		apiRouter, closeApiRouter, err = newApiRouter(processCtx, ctx)
		if err != nil {
			return err
		}
	} else {
		apiRouter = router.NewRouter(processCtx, routesWithReservedAttemptUpload(nil, routeOwners{}))
	}
	defer closeApiRouter()
	apiRouter.SetStreamingBody(apiStreamingBody)
	var handler http.Handler = apiRouter
	if options.WarpStatus != nil {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/status" {
				options.WarpStatus.Handler(w, r)
				return
			}
			apiRouter.ServeHTTP(w, r)
		})
	}
	// The private owner starts unarmed and accepts only a root-authenticated
	// local request naming this exact process. Failure leaves selection intact.
	if admitted {
		env, _ := server.Env()
		host, _ := server.Host()
		block, _ := server.Block()
		capture, captureErr := privateprovidercapture.Start(processCtx, env, host, block)
		if captureErr != nil {
			glog.Infof("[api]private provider capture unavailable\n")
		} else if capture != nil {
			defer capture.Close()
			handler = capture.Recorder.Wrap(handler)
		}
	}

	glog.Infof("[api]serving %s %s on *:%d\n", server.RequireEnv(), server.RequireVersion(), options.Port)
	listenIPv4, _, listenPort := server.RequireListenIpPort(options.Port)
	err = listenAndServe(
		serveCtx,
		net.JoinHostPort(listenIPv4, strconv.Itoa(listenPort)),
		handler,
		false,
		server.HttpServerOptions{
			ReadTimeout:           15 * time.Second,
			WriteTimeout:          30 * time.Second,
			IdleTimeout:           5 * time.Minute,
			ShutdownTimeout:       60 * time.Second,
			KeepaliveDrainTimeout: 10 * time.Second,
		},
	)
	var drainCut *server.HttpDrainCutError
	if err != nil && !errors.As(err, &drainCut) {
		return err
	}
	// The drained routes defer no more compensations, and the final metrics
	// push below carries the outcomes of those this ends.
	func() {
		quiesced, stop := context.WithTimeout(context.Background(), contractCompensationQuiesceTimeout)
		defer stop()
		quiesceContractCompensations(quiesced)
	}()
	apiRouter.FlushStats()
	flushStats()
	glog.Infof("[api]close\n")
	return nil
}

// NewRouter builds the complete api route table together with the close that
// joins the request-time caches it owns. The alt service mounts the same
// router on http3, so route construction and cache ownership cannot diverge
// between the two fronts.
//
// routeCtx owns the router and its stats. uploadCtx owns the reserved
// validator staging cache, whose refresh loop stops when a drain begins while
// the routes stay served until the close joins its leases.
//
// The stuck provider reports keep their code ceiling off here, as alt needs;
// the api service's own router turns them on (newApiRouter).
func NewRouter(routeCtx context.Context, uploadCtx context.Context) (*router.Router, func(), error) {
	return newRouterWithStuckProviderSignals(routeCtx, uploadCtx, controller.DefaultStuckProviderSignalSettings())
}

// The api service's router: NewRouter with stuck provider reports on
// (controller/connect_control_stuck_provider.go).
func newApiRouter(routeCtx context.Context, uploadCtx context.Context) (*router.Router, func(), error) {
	return newRouterWithStuckProviderSignals(routeCtx, uploadCtx, apiStuckProviderSignalSettings())
}

// The api service's stuck provider reports: the code defaults with the
// ceiling on, so every api process reports.
func apiStuckProviderSignalSettings() *controller.StuckProviderSignalSettings {
	settings := controller.DefaultStuckProviderSignalSettings()
	settings.EnableStuckProviderSignal = true
	return settings
}

func newRouterWithStuckProviderSignals(
	routeCtx context.Context,
	uploadCtx context.Context,
	stuckProviderSettings *controller.StuckProviderSignalSettings,
) (*router.Router, func(), error) {
	// The settlement v2 ledger routes read committed trees through the builder.
	controller.InstallStLedgerBuilder()
	reservedUpload := startReservedAttemptUpload(uploadCtx, controller.NewStReservedAttemptUpload)
	notifications := model.NewContractOriginNotifications(routeCtx, model.DefaultContractOriginNotificationSettings())
	// FindProviders2 answers served here count toward each provider's
	// appearance histogram; the close writes what the drain left
	appearances := model.NewProviderAppearances(routeCtx, model.DefaultProviderAppearanceSettings())
	// nil while the ceiling is off
	stuckProviders := controller.NewStuckProviderSignals(routeCtx, stuckProviderSettings)
	// FindProviders2 answers served here carry the platform's override of the
	// apps' strict window handover, as the Redis control last set it
	windowStrictHandover := controller.NewWindowStrictHandoverControl(routeCtx, controller.DefaultWindowStrictHandoverControlSettings())
	owners := routeOwners{
		notifications:        notifications,
		appearances:          appearances,
		stuckProviders:       stuckProviders,
		windowStrictHandover: windowStrictHandover,
	}
	return router.NewRouter(routeCtx, routesWithReservedAttemptUpload(reservedUpload, owners)),
		func() {
			notifications.Close()
			appearances.Close()
			stuckProviders.Close()
			windowStrictHandover.Close()
			reservedUpload.Close()
		},
		nil
}
