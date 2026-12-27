package proxy

// How each process's failed dials spread over the networks that pay for them,
// as counts only.
//
// The admissions metric (admission_outcome.go) counts requests, so one
// customer whose destinations do not answer lowers the success rate as a
// fault of the proxies does. On 2026-12-22 the CONNECT timeouts rose sixfold
// with no fault found, and no metric told one payer's trouble from
// everyone's.
//
// Each window's requests are counted per payer in memory. At the window's end
// they are added to two counters, the payer with the most failed dials
// (largest) and all the others, and the payers with a failed dial are counted.
// Then the window's payers are forgotten. No payer, proxy or destination is in
// a label or a log.
//
// The success rate of the others leaves the largest payer out whole, its
// admitted requests too, so it keeps the scale of the rate of all requests
// and a fault that reaches every payer lowers both alike. It is read beside
// the rate of all requests and the largest payer's share, never alone:
//   - each process leaves out its own largest payer, so the rate of the others
//     is a little high even when no payer stands out
//   - one payer is left out, not a second one in the same trouble
//   - a fault of the proxies that reaches a single payer is left out with it

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// Long enough that a payer's failures gather, and that a CONNECT's 30 s budget
// is a small part of it.
const proxyDialPayersWindow = 5 * time.Minute

// The most payers one window counts apart, for each protocol. A later payer's
// requests count among the others.
const proxyDialPayersMaxEntries = 4096

// The admission outcomes a success rate is made of. The other outcomes are the
// client's own: it left, or its request was refused at once.
var dialPayerOutcomes = [...]string{"admitted", "timeout", "dial_failed"}

// The protocols whose series exist from the start, at zero.
var dialPayerProtocols = [...]string{"http", "socks"}

// dialPayerCounts holds requests by outcome, in the order of
// dialPayerOutcomes.
type dialPayerCounts [len(dialPayerOutcomes)]uint64

func (self *dialPayerCounts) failed() uint64 {
	return self[1] + self[2]
}

// Whether the payer is larger than other: more failed dials, then more
// admitted requests, then more timeouts. Two payers that tie on all three
// count alike, so the published counts never depend on the map's order.
func (self *dialPayerCounts) largerThan(other *dialPayerCounts) bool {
	if self.failed() != other.failed() {
		return other.failed() < self.failed()
	}
	if self[0] != other[0] {
		return other[0] < self[0]
	}
	return other[1] < self[1]
}

// protocolDialPayers is one protocol's open window.
type protocolDialPayers struct {
	all         dialPayerCounts
	payerCounts map[server.Id]*dialPayerCounts
}

// proxyDialPayers counts each window's requests by payer and publishes them
// without one. A window is closed by the first request or metrics read after
// its end, so it needs no goroutine. Windows start at the same clock times in
// every process, and a process loses its open window when it ends.
type proxyDialPayers struct {
	requests      *prometheus.CounterVec
	failingPayers *prometheus.GaugeVec
	window        time.Duration
	maxEntries    int
	now           func() time.Time

	// guards the fields below, and is held while a closed window is published
	stateLock          sync.Mutex
	windowIndex        int64
	protocolDialPayers map[string]*protocolDialPayers
}

// Constructs one independently registerable family. now is the clock its
// windows follow.
func newProxyDialPayers(registerer prometheus.Registerer, now func() time.Time) *proxyDialPayers {
	dialPayers := &proxyDialPayers{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "payer_requests_total",
			Help: "Proxy requests that were admitted or whose dial failed, added at the end of each 5-minute window: the requests of the one paying network with the most failed dials in the process (payers largest) and of all the others (payers others). No network is named.",
		}, []string{"protocol", "payers", "outcome"}),
		failingPayers: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "failing_payers",
			Help: "Paying networks with at least one failed dial in the process's last completed 5-minute window.",
		}, []string{"protocol"}),
		window:             proxyDialPayersWindow,
		maxEntries:         proxyDialPayersMaxEntries,
		now:                now,
		protocolDialPayers: map[string]*protocolDialPayers{},
	}
	dialPayers.windowIndex = dialPayers.windowIndexAt(now())
	for _, protocol := range dialPayerProtocols {
		dialPayers.protocolDialPayers[protocol] = &protocolDialPayers{payerCounts: map[server.Id]*dialPayerCounts{}}
		for _, outcome := range dialPayerOutcomes {
			dialPayers.requests.WithLabelValues(protocol, "largest", outcome)
			dialPayers.requests.WithLabelValues(protocol, "others", outcome)
		}
	}
	registerer.MustRegister(dialPayers)
	return dialPayers
}

var defaultProxyDialPayers = newProxyDialPayers(prometheus.DefaultRegisterer, time.Now)

func (self *proxyDialPayers) windowIndexAt(t time.Time) int64 {
	return t.UnixNano() / int64(self.window)
}

// Describe implements prometheus.Collector.
func (self *proxyDialPayers) Describe(descriptions chan<- *prometheus.Desc) {
	self.requests.Describe(descriptions)
	self.failingPayers.Describe(descriptions)
}

// Collect implements prometheus.Collector, closing a window that has ended.
func (self *proxyDialPayers) Collect(metrics chan<- prometheus.Metric) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.closeEndedWindowWithLock()
	}()
	self.requests.Collect(metrics)
	self.failingPayers.Collect(metrics)
}

// Counts one request's outcome for its payer. An outcome that is no part of a
// success rate counts nothing. A nil payer, a request whose device never
// opened, counts among the others.
func (self *proxyDialPayers) record(protocol string, payer *server.Id, outcome string) {
	outcomeIndex := dialPayerOutcomeIndex(outcome)
	if outcomeIndex < 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.closeEndedWindowWithLock()
	dialPayers, ok := self.protocolDialPayers[protocol]
	if !ok {
		return
	}
	dialPayers.all[outcomeIndex] += 1
	if payer == nil {
		return
	}
	counts, ok := dialPayers.payerCounts[*payer]
	if !ok {
		if self.maxEntries <= len(dialPayers.payerCounts) {
			return
		}
		counts = &dialPayerCounts{}
		dialPayers.payerCounts[*payer] = counts
	}
	counts[outcomeIndex] += 1
}

// Publishes the open window and forgets its payers, once its end has passed.
// Whole windows without a request or a read in between leave no failing payer.
func (self *proxyDialPayers) closeEndedWindowWithLock() {
	windowIndex := self.windowIndexAt(self.now())
	if windowIndex == self.windowIndex {
		return
	}
	lastCompleted := windowIndex == self.windowIndex+1
	self.windowIndex = windowIndex
	for protocol, dialPayers := range self.protocolDialPayers {
		failingPayers := 0
		largest := &dialPayerCounts{}
		for _, counts := range dialPayers.payerCounts {
			if counts.failed() == 0 {
				continue
			}
			failingPayers += 1
			if counts.largerThan(largest) {
				largest = counts
			}
		}
		for i, outcome := range dialPayerOutcomes {
			self.requests.WithLabelValues(protocol, "largest", outcome).Add(float64(largest[i]))
			self.requests.WithLabelValues(protocol, "others", outcome).Add(float64(dialPayers.all[i] - largest[i]))
		}
		if !lastCompleted {
			failingPayers = 0
		}
		self.failingPayers.WithLabelValues(protocol).Set(float64(failingPayers))
		dialPayers.all = dialPayerCounts{}
		dialPayers.payerCounts = map[server.Id]*dialPayerCounts{}
	}
}

// The outcome's place in dialPayerOutcomes, or -1.
func dialPayerOutcomeIndex(outcome string) int {
	for i, dialPayerOutcome := range dialPayerOutcomes {
		if dialPayerOutcome == outcome {
			return i
		}
	}
	return -1
}

// Counts one request's outcome for the network that pays for the proxy. In
// process only: the network is the installed device's.
func (self *ProxyDeviceManager) recordDialPayer(protocol string, proxyId server.Id, outcome string) {
	self.dialPayers.record(protocol, self.proxyPayer(proxyId), outcome)
}

// The network of the proxy's installed device, or nil.
func (self *ProxyDeviceManager) proxyPayer(proxyId server.Id) *server.Id {
	self.stateLock.RLock()
	pdState, ok := self.proxyDevices[proxyId]
	self.stateLock.RUnlock()
	if !ok {
		return nil
	}
	pdState.StateLock.Lock()
	defer pdState.StateLock.Unlock()
	if pdState.ProxyDevice == nil {
		return nil
	}
	return pdState.ProxyDevice.networkId
}
