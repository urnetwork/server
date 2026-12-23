package work

// What the CT watch's state holds after its last run (ct_watch.go), as gauges,
// and what its questions came to, as a counter.
//
// The state rides in the task's arguments, so each run exports all of it: every
// domain's kept findings by reason and the time it was last read, not only the
// domain it asked about. The gauges come from a collector that reports an
// observation only while it is younger than ObservationTtl, as the DNS
// watch's do (dns_watch_metrics.go): a process that ran the watch hours ago
// exports nothing, and a watch that stops running leaves no gauge at all,
// which is what CtWatchStopped alerts on.
//
// The labels are bounded: the watched domains and the reasons are fixed in
// code. Registered with the default prometheus registry, which
// `server.StartStatsPusher` pushes to mimir automatically.

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/ctwatch"
)

var (
	ctWatchUnexpectedCertificatesDesc = prometheus.NewDesc(
		"urnetwork_taskworker_ct_watch_unexpected_certificates",
		"Unexpired certificates in CT for a watched domain whose issuer the domain does not use (reason issuer) or that certify a name of the domain their issuer may not (reason name), until they expire or the code accepts them",
		[]string{"domain", "reason"}, nil,
	)
	ctWatchReadTimestampDesc = prometheus.NewDesc(
		"urnetwork_taskworker_ct_watch_read_timestamp_seconds",
		"When a question about the domain was last answered, unix seconds; before its first answer, when the watch began reading it",
		[]string{"domain"}, nil,
	)
	ctWatchRunTimestampDesc = prometheus.NewDesc(
		"urnetwork_taskworker_ct_watch_run_timestamp_seconds",
		"When the last CT watch run finished, unix seconds",
		nil, nil,
	)
)

var ctWatchQuestionsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "taskworker",
	Name:      "ct_watch_questions_total",
	Help:      "Questions the CT watch asked Cert Spotter, by outcome: read (a page of issuances), caught_up (an empty page), rate_limited or failed",
}, []string{"outcome"})

// One domain's kept findings by reason.
type ctWatchFindingsKey struct {
	domain string
	reason string
}

// What one run's state holds.
type ctWatchObservation struct {
	observedAt time.Time
	ttl        time.Duration
	findings   map[ctWatchFindingsKey]int
	readTimes  map[string]time.Time
}

type ctWatchCollector struct {
	stateLock   sync.Mutex
	observation *ctWatchObservation
	nowForTest  func() time.Time
}

var ctWatchObservations = &ctWatchCollector{}

func init() {
	prometheus.MustRegister(ctWatchObservations, ctWatchQuestionsCounter)
	// every outcome exists from the start, so a first failure is an increase
	// from zero rather than a series that appears at one
	for _, outcome := range ctWatchQuestionOutcomes() {
		ctWatchQuestionsCounter.WithLabelValues(outcome)
	}
}

func (self *ctWatchCollector) now() time.Time {
	if self.nowForTest != nil {
		return self.nowForTest()
	}
	return time.Now()
}

// Replaces the exported observation with a run's state: every domain's
// findings by reason, zeros included, and its read time.
func observeCtWatch(domains []*ctwatch.Domain, state *CtWatchArgs, ttl time.Duration) {
	observation := &ctWatchObservation{
		ttl:       ttl,
		findings:  map[ctWatchFindingsKey]int{},
		readTimes: map[string]time.Time{},
	}
	for _, domain := range domains {
		for _, reason := range ctwatch.Reasons() {
			observation.findings[ctWatchFindingsKey{domain: domain.Name, reason: reason}] = 0
		}
		domainState := state.Domains[domain.Name]
		if domainState == nil {
			continue
		}
		for _, finding := range domainState.Findings {
			observation.findings[ctWatchFindingsKey{domain: domain.Name, reason: finding.Reason}] += 1
		}
		readTime := domainState.ReadAt
		if readTime.IsZero() {
			readTime = domainState.WatchedSince
		}
		if !readTime.IsZero() {
			observation.readTimes[domain.Name] = readTime
		}
	}
	ctWatchObservations.stateLock.Lock()
	defer ctWatchObservations.stateLock.Unlock()
	observation.observedAt = ctWatchObservations.now()
	ctWatchObservations.observation = observation
}

func (self *ctWatchCollector) Describe(descs chan<- *prometheus.Desc) {
	descs <- ctWatchUnexpectedCertificatesDesc
	descs <- ctWatchReadTimestampDesc
	descs <- ctWatchRunTimestampDesc
}

func (self *ctWatchCollector) Collect(metrics chan<- prometheus.Metric) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	observation := self.observation
	if observation == nil || observation.ttl <= self.now().Sub(observation.observedAt) {
		return
	}
	for key, count := range observation.findings {
		metrics <- prometheus.MustNewConstMetric(ctWatchUnexpectedCertificatesDesc, prometheus.GaugeValue, float64(count), key.domain, key.reason)
	}
	for domain, readTime := range observation.readTimes {
		metrics <- prometheus.MustNewConstMetric(ctWatchReadTimestampDesc, prometheus.GaugeValue, float64(readTime.UnixMilli())/1000, domain)
	}
	metrics <- prometheus.MustNewConstMetric(ctWatchRunTimestampDesc, prometheus.GaugeValue, float64(observation.observedAt.UnixMilli())/1000)
}
