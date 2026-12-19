package work

// What the site watch's state holds after its last run (site_watch.go), as
// gauges, and what its checks came to, as a counter.
//
// The state rides in the task's arguments, so each run exports all of it:
// every target's last check (whether it passed, its status, its latency and
// its time), its last success and its certificate's expiry. The gauges come
// from a collector that reports an observation only while it is younger than
// ObservationTtl, as the CT and SES watches' do (ct_watch_metrics.go): a
// process that ran the watch long ago exports nothing, and a watch that stops
// running leaves no gauge at all, which is what SiteWatchStopped alerts on.
// Several processes export at once while their observations are young; the
// newest carries the largest check and success times, so a rule's `max` of
// each reads the newest state.
//
// The certificate's days to expiry are counted at each collection from the
// expiry the state holds, so they fall as time passes between runs. A target
// that never presented a certificate exports none, never a zero.
//
// The labels are bounded: the targets and the outcomes are fixed in code.
// Registered with the default prometheus registry, which
// `server.StartStatsPusher` pushes to mimir automatically.

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/sitewatch"
)

var (
	siteWatchUpDesc = prometheus.NewDesc(
		"urnetwork_taskworker_site_watch_up",
		"Whether the target's last check passed: its URL answered its status, without a redirect, within the request timeout, and the apt InRelease a signed release file (1) or not (0)",
		[]string{"target"}, nil,
	)
	siteWatchStatusCodeDesc = prometheus.NewDesc(
		"urnetwork_taskworker_site_watch_status_code",
		"The HTTP status the target's URL answered at its last check, 0 when nothing answered (a timeout, a TLS failure or a network failure)",
		[]string{"target"}, nil,
	)
	siteWatchLatencyDesc = prometheus.NewDesc(
		"urnetwork_taskworker_site_watch_latency_seconds",
		"How long the target's last check took, from the request to the end of the body, or to the failure",
		[]string{"target"}, nil,
	)
	siteWatchCertificateExpiryDesc = prometheus.NewDesc(
		"urnetwork_taskworker_site_watch_certificate_expiry_days",
		"Days until the leaf certificate the target last presented expires, verified or not; negative once it has expired",
		[]string{"target"}, nil,
	)
	siteWatchCheckTimestampDesc = prometheus.NewDesc(
		"urnetwork_taskworker_site_watch_check_timestamp_seconds",
		"When the target was last checked, unix seconds",
		[]string{"target"}, nil,
	)
	siteWatchSuccessTimestampDesc = prometheus.NewDesc(
		"urnetwork_taskworker_site_watch_success_timestamp_seconds",
		"When a check of the target last passed, unix seconds; before its first pass, when the watch began checking it",
		[]string{"target"}, nil,
	)
	siteWatchRunTimestampDesc = prometheus.NewDesc(
		"urnetwork_taskworker_site_watch_run_timestamp_seconds",
		"When the last site watch run finished, unix seconds",
		nil, nil,
	)
)

var siteWatchChecksCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "taskworker",
	Name:      "site_watch_checks_total",
	Help:      "Checks of each target by the site watch, by outcome: ok, status (another status answered), body (the apt InRelease is not a signed release file), timeout, tls or network",
}, []string{"target", "outcome"})

// One target's last check, success and certificate.
type siteWatchTargetObservation struct {
	up         bool
	statusCode int
	latency    time.Duration
	checkTime  time.Time
	// the last success, or when the watch began checking the target
	successTime time.Time
	// zero while the target never presented a certificate
	certificateNotAfter time.Time
}

// What one run's state holds.
type siteWatchObservation struct {
	observedAt time.Time
	ttl        time.Duration
	// keyed by the target's name
	targets map[string]*siteWatchTargetObservation
}

type siteWatchCollector struct {
	stateLock   sync.Mutex
	observation *siteWatchObservation
	nowForTest  func() time.Time
}

var siteWatchObservations = &siteWatchCollector{}

func init() {
	prometheus.MustRegister(siteWatchObservations, siteWatchChecksCounter)
	// every target's outcomes exist from the start, so a first failure is an
	// increase from zero rather than a series that appears at one
	for _, target := range sitewatch.DefaultTargets() {
		for _, outcome := range sitewatch.Outcomes() {
			siteWatchChecksCounter.WithLabelValues(target.Name, outcome)
		}
	}
}

func (self *siteWatchCollector) now() time.Time {
	if self.nowForTest != nil {
		return self.nowForTest()
	}
	return time.Now()
}

// Replaces the exported observation with a run's state for the targets it
// checked.
func observeSiteWatch(targets []*sitewatch.Target, state *SiteWatchArgs, ttl time.Duration) {
	observation := &siteWatchObservation{
		ttl:     ttl,
		targets: map[string]*siteWatchTargetObservation{},
	}
	for _, target := range targets {
		targetState := state.Targets[target.Name]
		if targetState == nil {
			continue
		}
		targetObservation := &siteWatchTargetObservation{
			up:                  targetState.Outcome == sitewatch.OutcomeOk,
			statusCode:          targetState.StatusCode,
			latency:             targetState.Latency,
			checkTime:           targetState.CheckedAt,
			successTime:         targetState.SucceededAt,
			certificateNotAfter: targetState.CertificateNotAfter,
		}
		if targetObservation.successTime.IsZero() {
			targetObservation.successTime = targetState.WatchedSince
		}
		observation.targets[target.Name] = targetObservation
	}
	siteWatchObservations.stateLock.Lock()
	defer siteWatchObservations.stateLock.Unlock()
	observation.observedAt = siteWatchObservations.now()
	siteWatchObservations.observation = observation
}

func (self *siteWatchCollector) Describe(descs chan<- *prometheus.Desc) {
	descs <- siteWatchUpDesc
	descs <- siteWatchStatusCodeDesc
	descs <- siteWatchLatencyDesc
	descs <- siteWatchCertificateExpiryDesc
	descs <- siteWatchCheckTimestampDesc
	descs <- siteWatchSuccessTimestampDesc
	descs <- siteWatchRunTimestampDesc
}

func (self *siteWatchCollector) Collect(metrics chan<- prometheus.Metric) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	now := self.now()
	observation := self.observation
	if observation == nil || observation.ttl <= now.Sub(observation.observedAt) {
		return
	}
	unixSeconds := func(t time.Time) float64 {
		return float64(t.UnixMilli()) / 1000
	}
	for name, target := range observation.targets {
		up := 0.0
		if target.up {
			up = 1
		}
		metrics <- prometheus.MustNewConstMetric(siteWatchUpDesc, prometheus.GaugeValue, up, name)
		metrics <- prometheus.MustNewConstMetric(siteWatchStatusCodeDesc, prometheus.GaugeValue, float64(target.statusCode), name)
		metrics <- prometheus.MustNewConstMetric(siteWatchLatencyDesc, prometheus.GaugeValue, target.latency.Seconds(), name)
		if !target.certificateNotAfter.IsZero() {
			days := target.certificateNotAfter.Sub(now).Hours() / 24
			metrics <- prometheus.MustNewConstMetric(siteWatchCertificateExpiryDesc, prometheus.GaugeValue, days, name)
		}
		if !target.checkTime.IsZero() {
			metrics <- prometheus.MustNewConstMetric(siteWatchCheckTimestampDesc, prometheus.GaugeValue, unixSeconds(target.checkTime), name)
		}
		if !target.successTime.IsZero() {
			metrics <- prometheus.MustNewConstMetric(siteWatchSuccessTimestampDesc, prometheus.GaugeValue, unixSeconds(target.successTime), name)
		}
	}
	metrics <- prometheus.MustNewConstMetric(siteWatchRunTimestampDesc, prometheus.GaugeValue, unixSeconds(observation.observedAt))
}
