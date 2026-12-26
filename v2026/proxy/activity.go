package proxy

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// prewarmedDevicesGauge is the devices pre-warmed at startup from the
// activity set (PROXYDRAIN1.md §3.3)
var prewarmedDevicesGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "prewarmed_devices",
		Help:      "Devices pre-warmed at startup from the recent-activity set",
	},
)

// devicesActiveGauge is the installed devices with client activity inside the
// activity window, which is what "active proxy devices" means on the proxy
// dashboard: a device that exists but has moved nothing recently is live,
// not active. Refreshed on the activity flush cadence.
var devicesActiveGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "devices_active",
		Help:      "Installed proxy devices with client activity inside the activity window",
	},
)

func init() {
	prometheus.MustRegister(prewarmedDevicesGauge)
	prometheus.MustRegister(devicesActiveGauge)
}

// StartActivityFlusher periodically records this instance's recently active
// proxy ids into the per-(host, block) activity set (PROXYDRAIN1.md §3.3),
// so a replacement instance can pre-warm them during a deploy. It also keeps
// the devices-live gauge current. Runs until ctx is done.
func StartActivityFlusher(
	ctx context.Context,
	proxyDeviceManager *ProxyDeviceManager,
	settings *ProxySettings,
) {
	if settings.ActivityFlushTimeout <= 0 {
		return
	}
	proxyHost := server.RequireHost()
	block := server.RequireBlock()
	updateProxyDeviceMemoryGauges(proxyDeviceManager.DeviceMemoryUsage())
	// nothing has been active yet; a zero is truer than an absent series
	devicesActiveGauge.Set(0)

	go server.HandleError(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(settings.ActivityFlushTimeout):
			}

			updateProxyDeviceMemoryGauges(proxyDeviceManager.DeviceMemoryUsage())

			// activity within one flush interval plus margin: every device
			// active since the previous flush is (re)recorded
			window := 2 * settings.ActivityFlushTimeout
			proxyIds := proxyDeviceManager.ActiveProxyIds(window)
			devicesActiveGauge.Set(float64(len(proxyIds)))
			if len(proxyIds) == 0 {
				continue
			}
			server.HandleError(func() {
				model.TouchProxyClientActivity(ctx, proxyHost, block, server.NowUtc(), proxyIds...)
			})
		}
	})
}

// Prewarm opens devices for the proxy clients recorded active on this
// (host, block) within `PrewarmActivityWindow` — the clients the drained
// instance was serving — with bounded concurrency and per-worker jitter, and
// waits for each device's egress window (PROXYDRAIN1.md §3.3). By the time
// the deploy's conntrack flush moves the pinned wg clients over, their first
// packet hits a warm device instead of paying the cold start.
//
// Returns the number of devices that reached ready. Bounded overall by
// `PrewarmTimeout`; failures are logged and skipped (the lazy open path
// remains the fallback for anything not pre-warmed).
func Prewarm(
	ctx context.Context,
	proxyDeviceManager *ProxyDeviceManager,
	settings *ProxySettings,
) int {
	if !settings.EnablePrewarm {
		return 0
	}
	proxyHost := server.RequireHost()
	block := server.RequireBlock()

	prewarmCtx, prewarmCancel := context.WithTimeout(ctx, settings.PrewarmTimeout)
	defer prewarmCancel()

	proxyIds := model.GetActiveProxyClients(
		prewarmCtx,
		proxyHost,
		block,
		settings.PrewarmActivityWindow,
		server.NowUtc(),
	)
	if len(proxyIds) == 0 {
		glog.Infof("[proxy]prewarm: no recently active proxy clients\n")
		return 0
	}
	glog.Infof("[proxy]prewarm: %d recently active proxy clients\n", len(proxyIds))

	next := make(chan server.Id)
	go server.HandleError(func() {
		defer close(next)
		for _, proxyId := range proxyIds {
			select {
			case <-prewarmCtx.Done():
				return
			case next <- proxyId:
			}
		}
	})

	readyCount := atomic.Int64{}
	wg := sync.WaitGroup{}
	concurrency := max(1, settings.PrewarmConcurrency)
	for range concurrency {
		wg.Add(1)
		go server.HandleError(func() {
			defer wg.Done()
			for proxyId := range next {
				// jitter spreads the platform dials so the herd does not
				// synchronize on the db/api
				select {
				case <-prewarmCtx.Done():
					return
				case <-time.After(time.Duration(rand.Int64N(int64(100 * time.Millisecond)))):
				}
				pd, err := proxyDeviceManager.openProxyDeviceInPlan(proxyDeviceCaller{path: proxyDevicePathActivity}, proxyId)
				if errors.Is(err, errHostedProxyProRequired) {
					// recently used, and refused now: nothing to warm
					continue
				}
				if err != nil {
					glog.Infof("[proxy][%s]prewarm open err=%s\n", proxyId, err)
					continue
				}
				if pd.WaitForReady(prewarmCtx, settings.PrewarmReadyTimeout) {
					readyCount.Add(1)
					prewarmedDevicesGauge.Set(float64(readyCount.Load()))
					if glog.V(1) {
						glog.Infof("[proxy][%s]prewarm ready\n", proxyId)
					}
				} else {
					glog.Infof("[proxy][%s]prewarm not ready within %s\n", proxyId, settings.PrewarmReadyTimeout)
				}
			}
		})
	}
	wg.Wait()

	glog.Infof("[proxy]prewarm: %d/%d devices ready\n", readyCount.Load(), len(proxyIds))
	return int(readyCount.Load())
}
