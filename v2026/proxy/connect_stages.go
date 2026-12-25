package proxy

// Where a warm CONNECT's setup time goes. connect_setup_seconds
// (setup_metrics.go) gives one time from the request to the destination's
// first byte, so a slow p90 does not say which part of it is slow. Here the
// same time is divided into stages that follow each other without a gap, so a
// setup's stages add up to its setup time:
//
//   - open: the caller and plan checks and the device's open. An http
//     CONNECT begins with its dial budget, so its earlier dial attempts and
//     the waits between them count here too;
//   - exit_wait: the wait for the window to hold an exit (WaitForRoute);
//   - lookup: the destination's name lookup through the tunnel, up to the
//     first tcp attempt. An address or a cached name takes next to none;
//   - connect: from the first tcp attempt to the connection. The tunnel sees
//     one time for the choice of an exit, the way to its provider, the
//     provider's own connect to the destination and the way back, with the
//     retries of a lost first packet, because the provider sends nothing
//     before its connect ends;
//   - client: from the connection to the client's first bytes: the proxy's
//     answer on its way to the client, and the client's bytes on their way
//     back. A destination that speaks first ends it at its own first byte;
//   - first_byte: from the client's first bytes to the destination's first
//     byte: one round trip through the exit, and the destination's answer
//     time. Compare connect with it: what connect takes beyond one round trip
//     is lost first packets and slow provider connects.
//
// Stage percentiles do not add up. For the slow end, the seconds of each stage
// over the setups of at least proxyConnectSlowSetup are counted too: a stage's
// share of them says what the slowest setups wait on.
//
// Only a CONNECT that found its device open is divided; a device's own opening
// has its metrics in setup_metrics.go. The labels are the protocol and the
// stage, never a proxy, client, network, destination or country: 12 label sets
// per process.

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
)

// A setup this long counts as slow. The p90 of warm http CONNECTs on Main was
// 1.9 to 2.4 s in December 2026.
const proxyConnectSlowSetup = 2 * time.Second

// The stages, in the order a CONNECT passes them.
const (
	proxyConnectStageOpen = iota
	proxyConnectStageExitWait
	proxyConnectStageLookup
	proxyConnectStageConnect
	proxyConnectStageClient
	proxyConnectStageFirstByte
	proxyConnectStageCount
)

// The values of the `stage` label.
var proxyConnectStageNames = [proxyConnectStageCount]string{
	"open", "exit_wait", "lookup", "connect", "client", "first_byte",
}

var proxyConnectStageSeconds = prometheus.NewHistogramVec(
	prometheus.HistogramOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "connect_stage_seconds",
		Help:      "The stages of each warm CONNECT's setup, which add up to its connect_setup_seconds, by protocol and stage (open, exit_wait, lookup, connect, client, first_byte)",
		Buckets:   proxySetupBuckets,
	},
	[]string{"protocol", "stage"},
)

var proxyConnectSlowStageSeconds = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "connect_slow_stage_seconds_total",
		Help:      "Seconds of each stage in the warm CONNECTs whose setup took 2 s or more, by protocol and stage",
	},
	[]string{"protocol", "stage"},
)

var proxyConnectSlowSetups = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "connect_slow_setups_total",
		Help:      "Warm CONNECTs whose setup took 2 s or more, by protocol",
	},
	[]string{"protocol"},
)

func init() {
	prometheus.MustRegister(
		proxyConnectStageSeconds,
		proxyConnectSlowStageSeconds,
		proxyConnectSlowSetups,
	)
}

// One CONNECT's way through its stages. The dial callback marks the end of
// each stage it passes; the tunnel reports its first tcp attempt and the relay
// the client's first bytes, each from its own goroutine. A mark is the
// nanoseconds since the start, zero until it is set, and is set once: a second
// dial attempt or address does not move the first one's.
type proxyConnectStages struct {
	start time.Time
	// the end of each stage; the last one ends with the setup
	endNanos [proxyConnectStageFirstByte]atomic.Int64
}

func newProxyConnectStages(connectStart time.Time) *proxyConnectStages {
	return &proxyConnectStages{start: connectStart}
}

// Marks the end of a stage, the first time it is reached.
func (self *proxyConnectStages) end(stage int) {
	endNanos := &self.endNanos[stage]
	if endNanos.Load() == 0 {
		endNanos.CompareAndSwap(0, max(1, int64(time.Since(self.start))))
	}
}

// Whether the dial has begun a tcp attempt, so its lookup is over.
func (self *proxyConnectStages) connecting() bool {
	return self.endNanos[proxyConnectStageLookup].Load() != 0
}

// The context of the tun dial, on which the tunnel reports the first tcp
// attempt: the end of the lookup.
func (self *proxyConnectStages) dialContext(ctx context.Context) context.Context {
	return connect.WithTunDialObserver(ctx, func(event connect.TunDialEvent) {
		if event == connect.TunDialTcpStarted {
			self.end(proxyConnectStageLookup)
		}
	})
}

// Divides a setup that took setup into its stages. A stage without a mark, or
// with one before the stage it follows, took no time: what passed belongs to
// the next one that has a mark.
func (self *proxyConnectStages) divide(setup time.Duration) [proxyConnectStageCount]time.Duration {
	stageTimes := [proxyConnectStageCount]time.Duration{}
	previous := time.Duration(0)
	for stage := range self.endNanos {
		end := min(time.Duration(self.endNanos[stage].Load()), setup)
		if previous < end {
			stageTimes[stage] = end - previous
			previous = end
		}
	}
	// a destination that spoke before the client: all of its wait is the
	// client stage's, and no round trip follows
	if self.endNanos[proxyConnectStageClient].Load() == 0 {
		stageTimes[proxyConnectStageClient] = max(0, setup-previous)
	} else {
		stageTimes[proxyConnectStageFirstByte] = max(0, setup-previous)
	}
	return stageTimes
}

// Observes the stages of a warm CONNECT whose destination's first byte came
// after setup.
func (self *proxyConnectStages) observe(protocol string, setup time.Duration) {
	slow := proxyConnectSlowSetup <= setup
	if slow {
		proxyConnectSlowSetups.WithLabelValues(protocol).Inc()
	}
	for stage, stageTime := range self.divide(setup) {
		stageName := proxyConnectStageNames[stage]
		proxyConnectStageSeconds.WithLabelValues(protocol, stageName).Observe(stageTime.Seconds())
		if slow {
			proxyConnectSlowStageSeconds.WithLabelValues(protocol, stageName).Add(stageTime.Seconds())
		}
	}
}
