package proxy

// A device whose window is known to hold no exit refuses its dials at once.
//
// A CONNECT or SOCKS dial waits for its device's window to hold an exit
// (WaitForRoute), within its budget, so a window still forming or refilling
// after it lost its exits does not drop the dial's SYNs. A window that holds
// none for hours makes every dial wait out the whole budget instead: on
// 2026-12-06 one hosted device on edge-4 held about 1.6k CONNECTs at a time,
// 48.5 a second, each answered 504 after 30 s. The window keeps refilling
// underneath whatever its dials do (an open is activity, which wakes it), so
// nothing is gained by holding them.
//
// So the device watches its window for its life (proxyDeviceRouteWatch), and
// a dial through a window known to hold no exit is refused at once: an HTTP
// CONNECT is answered 503, a SOCKS request network unreachable. The window is
// known to hold none when
//   - it latched failed: it held no exit past both of its outcome deadlines
//     (sdk WindowStatus.Failed), which a provider that joins later clears; or
//   - it has held no exit for ProxySettings.ProxyDeviceUnroutableHold since it
//     last held one, or since the device opened when it never has.
//
// A window still forming, or refilling after a loss shorter than the hold,
// keeps the wait. The first exit ends the refusals at once.

import (
	"fmt"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/sdk/v2026"
)

// The values of the `reason` label: why a device's window is known to hold
// no exit.
const (
	// the window latched failed (sdk WindowStatus.Failed)
	proxyUnroutableWindowFailed = "window_failed"
	// the window has held no exit for the unroutable hold
	proxyUnroutableNoExit = "no_exit"
)

var proxyConnectUnroutableRefusals = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "connect_unroutable_refusals_total",
		Help:      "CONNECT and SOCKS dials refused at once because their device's window is known to hold no exit, by protocol and why it is known: window_failed (the window latched failed after its outcome deadlines) or no_exit (no exit for the unroutable hold)",
	},
	[]string{"protocol", "reason"},
)

func init() {
	prometheus.MustRegister(proxyConnectUnroutableRefusals)
	for _, protocol := range []string{"http", "socks"} {
		for _, reason := range []string{proxyUnroutableWindowFailed, proxyUnroutableNoExit} {
			proxyConnectUnroutableRefusals.WithLabelValues(protocol, reason)
		}
	}
}

// errProxyDeviceUnroutable: the device's window is known to hold no exit. It
// wraps ENETUNREACH, so the SOCKS library answers the request "network
// unreachable".
var errProxyDeviceUnroutable = fmt.Errorf("Proxy device has no exit: %w", syscall.ENETUNREACH)

// Counts one dial refused for its device's window.
func countProxyConnectUnroutable(protocol string, reason string) {
	proxyConnectUnroutableRefusals.WithLabelValues(boundedProxyProtocol(protocol), reason).Inc()
}

// Why a dial through the device now is refused at once, or "" when it may
// wait for an exit. A device whose window the manager never began to watch
// (one it did not build) is never refused. Nonpositive hold refuses nothing.
func (self *ProxyDevice) unroutableReason(hold time.Duration) string {
	if hold <= 0 {
		return ""
	}
	return self.route.unroutableReason(self.proxyDeviceState(), hold, time.Now())
}

// Follows, for a device's life, whether its window can carry a new flow
// (windowRoutable) and since when it has not. The status callback takes only
// stateLock and does no other work, so it never holds up the window's other
// listeners. Safe for concurrent use.
type proxyDeviceRouteWatch struct {
	stateLock sync.Mutex
	// set once the watch begins; a watch that never began judges nothing
	started bool
	// set once the device closes; the watch then judges nothing and holds no
	// listener
	closed bool
	sub    sdk.Sub
	// whether the window held an exit at its latest status
	routable bool
	// when the window last stopped holding an exit, or when the watch began
	// for a window that has held none since
	unroutableSince time.Time
	// the window's failed latch at its latest status
	failed bool
}

// Begins the watch. It subscribes before it reads the status, as
// waitForProxyDeviceWindow does, so a change between the two is still seen.
// A nil source begins nothing.
func (self *proxyDeviceRouteWatch) watch(source proxyDeviceWindowStatusSource) {
	if source == nil {
		return
	}
	start := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.started || self.closed {
			return false
		}
		self.started = true
		self.unroutableSince = time.Now()
		return true
	}()
	if !start {
		return
	}
	sub := source.AddWindowStatusChangeListener(self)
	retained := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closed {
			return false
		}
		self.sub = sub
		return true
	}()
	if !retained {
		sub.Close()
		return
	}
	self.observe(source.GetWindowStatus(), time.Now())
}

// conforms to `sdk.WindowStatusChangeListener`
func (self *proxyDeviceRouteWatch) WindowStatusChanged(windowStatus *sdk.WindowStatus) {
	self.observe(windowStatus, time.Now())
}

// Records a status of the window, read at now.
func (self *proxyDeviceRouteWatch) observe(windowStatus *sdk.WindowStatus, now time.Time) {
	routable := windowRoutable(windowStatus)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.started || self.closed {
		return
	}
	if self.routable && !routable {
		self.unroutableSince = now
	}
	self.routable = routable
	self.failed = windowStatus != nil && windowStatus.Failed
}

// Why a dial at now is refused at once for the window of source, or "". A
// window the watch saw hold an exit takes no status read: the common case
// costs the lock. Otherwise the current status is read and recorded first,
// so a change whose callback has not arrived yet is judged as it is now.
func (self *proxyDeviceRouteWatch) unroutableReason(source proxyDeviceWindowStatusSource, hold time.Duration, now time.Time) string {
	if source == nil {
		return ""
	}
	watched := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.started && !self.closed && !self.routable
	}()
	if !watched {
		return ""
	}
	self.observe(source.GetWindowStatus(), now)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch {
	case !self.started || self.closed || self.routable:
		return ""
	case self.failed:
		return proxyUnroutableWindowFailed
	case hold <= now.Sub(self.unroutableSince):
		return proxyUnroutableNoExit
	default:
		return ""
	}
}

// Ends the watch and removes its listener. The status callbacks run from a
// snapshot of the listeners, so removing it is safe from within one.
func (self *proxyDeviceRouteWatch) close() {
	sub := func() sdk.Sub {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.closed = true
		sub := self.sub
		self.sub = nil
		return sub
	}()
	if sub != nil {
		sub.Close()
	}
}
