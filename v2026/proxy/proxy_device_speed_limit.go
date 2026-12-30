package proxy

// The speed test runs of a process's hosted devices (sdk
// DeviceLocalSettings.SpeedCheckGate).
//
// A run asks every provider of the device's window for a download through its
// own tunnel, then removes the slow ones: the Optimize control of the web app,
// which also starts a run by itself for a new window while its page is open. In
// an app that costs one person's device. Here every device of the process
// shares the host's processor, memory and uplink, so the process takes few runs
// at a time and few in a row of one proxy. A run over a limit is refused at
// once and changes nothing: the device keeps its window. The sdk tells a person
// who tapped so, and for a run that started by itself it asks again every 10 to
// 15 s, up to 2 minutes. So a refusal takes no place and leaves no time.
//
// The sdk releases a run it was given once, when the whole run has ended.

import (
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

type SpeedRunSettings struct {
	// The runs at a time over every device of the manager. Nonpositive is
	// unbounded.
	Concurrency int
	// The runs of one proxy that may start within ProxyInterval, over its
	// device's replacements too. Either nonpositive is unbounded.
	ProxyRunCount int
	ProxyInterval time.Duration
}

// One run at a time in a process, so what a run needs of the processor and the
// memory comes once, whoever asks. A host runs several blocks, each a process of
// its own with this bound, so the host's bound is one for each block. A run tests
// one provider at a time, at most 4 MiB each, so a process has at most one test
// download at once. Three runs of a proxy in three minutes: a person who taps
// right after a new window's own run, and once more, gets each run, while a
// client that asks in a loop gets one a minute.
func DefaultSpeedRunSettings() SpeedRunSettings {
	return SpeedRunSettings{
		Concurrency:   1,
		ProxyRunCount: 3,
		ProxyInterval: 3 * time.Minute,
	}
}

// The outcomes a run is counted by.
const (
	speedRunStarted     = "started"
	speedRunProxyLimit  = "proxy_limit"
	speedRunProcessBusy = "process_busy"
)

var speedRunCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_proxy_speed_runs_total",
	Help: "Speed test runs hosted devices asked for, by whether the process took them",
}, []string{"outcome"})

var speedRunGauge = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "urnetwork_proxy_speed_runs",
	Help: "Speed test runs of hosted devices in progress",
})

func init() {
	prometheus.MustRegister(speedRunCounter, speedRunGauge)
	for _, outcome := range []string{speedRunStarted, speedRunProxyLimit, speedRunProcessBusy} {
		speedRunCounter.WithLabelValues(outcome)
	}
}

// One manager's runs.
type speedRuns struct {
	settings SpeedRunSettings

	stateLock sync.Mutex
	runCount  int
	// When each proxy's runs of the last ProxyInterval started, in order.
	startTimes map[server.Id][]time.Time
}

func newSpeedRuns(settings SpeedRunSettings) *speedRuns {
	return &speedRuns{
		settings:   settings,
		startTimes: map[server.Id][]time.Time{},
	}
}

// Takes a run of the proxy's device, or refuses it. The release of a taken run
// may be called more than once; a refused run has none.
func (self *speedRuns) start(proxyId server.Id, now time.Time) (func(), bool) {
	outcome := self.tryStart(proxyId, now)
	speedRunCounter.WithLabelValues(outcome).Inc()
	if outcome != speedRunStarted {
		return nil, false
	}
	speedRunGauge.Inc()
	return sync.OnceFunc(func() {
		self.stateLock.Lock()
		self.runCount -= 1
		self.stateLock.Unlock()
		speedRunGauge.Dec()
	}), true
}

func (self *speedRuns) tryStart(proxyId server.Id, now time.Time) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	// only starts leave a time, so the map holds the few runs of one interval
	for startedProxyId, startTimes := range self.startTimes {
		startTimes = slices.DeleteFunc(startTimes, func(startTime time.Time) bool {
			return self.settings.ProxyInterval <= now.Sub(startTime)
		})
		if len(startTimes) == 0 {
			delete(self.startTimes, startedProxyId)
		} else {
			self.startTimes[startedProxyId] = startTimes
		}
	}
	proxyBounded := 0 < self.settings.ProxyRunCount && 0 < self.settings.ProxyInterval
	if proxyBounded && self.settings.ProxyRunCount <= len(self.startTimes[proxyId]) {
		return speedRunProxyLimit
	}
	if 0 < self.settings.Concurrency && self.settings.Concurrency <= self.runCount {
		return speedRunProcessBusy
	}
	self.runCount += 1
	if proxyBounded {
		self.startTimes[proxyId] = append(self.startTimes[proxyId], now)
	}
	return speedRunStarted
}

// The gate of one proxy's devices.
func (self *speedRuns) gate(proxyId server.Id) func() (func(), bool) {
	return func() (func(), bool) {
		return self.start(proxyId, server.NowUtc())
	}
}
