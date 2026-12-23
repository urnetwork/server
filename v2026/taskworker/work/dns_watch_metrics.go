package work

// What the last DNS watch run found (dns_watch.go), as gauges.
//
// The run is claimed by whichever taskworker is free, so a process that ran it
// an hour ago still holds that hour-old view. The gauges are therefore
// exported by a collector that reports an observation only while it is
// younger than the run's ObservationTtl, as the extender dns tick's are
// (extender_dns_metrics.go): a rule's `max` over instances reads only fresh
// views, and a watch that stops running leaves no gauge at all, which is what
// DnsWatchStopped alerts on.
//
// Every (domain, record_type, source) a run checked is exported, zeros
// included, so a mismatch is a change of a series that exists. The labels are
// bounded: the watched domains, the record types and the sources are fixed in
// code, about 250 series. Registered with the default prometheus registry,
// which `server.StartStatsPusher` pushes to mimir automatically.

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	dnsWatchMismatchesDesc = prometheus.NewDesc(
		"urnetwork_taskworker_dns_watch_mismatches",
		"Checks of a domain's records of one type, from one source, that have differed from the expected records for the sustained number of consecutive runs",
		[]string{"domain", "record_type", "source"}, nil,
	)
	dnsWatchUnobservedDesc = prometheus.NewDesc(
		"urnetwork_taskworker_dns_watch_unobserved",
		"Checks of a domain's records of one type, from one source, that the last run could not judge: the source did not answer, or the lb's addresses were unreadable",
		[]string{"domain", "record_type", "source"}, nil,
	)
	dnsWatchRunTimestampDesc = prometheus.NewDesc(
		"urnetwork_taskworker_dns_watch_run_timestamp_seconds",
		"When the last DNS watch run finished, unix seconds",
		nil, nil,
	)
)

// One series of a run's observation.
type dnsWatchSeriesKey struct {
	domain     string
	recordType string
	source     string
}

// What one run found.
type dnsWatchObservation struct {
	observedAt time.Time
	ttl        time.Duration
	// every series the run checked, each mismatch and unobserved count
	// starting at zero
	mismatches map[dnsWatchSeriesKey]int
	unobserved map[dnsWatchSeriesKey]int
}

func newDnsWatchObservation(ttl time.Duration) *dnsWatchObservation {
	return &dnsWatchObservation{
		ttl:        ttl,
		mismatches: map[dnsWatchSeriesKey]int{},
		unobserved: map[dnsWatchSeriesKey]int{},
	}
}

// Notes a series the run checked.
func (self *dnsWatchObservation) add(key dnsWatchSeriesKey) {
	if _, ok := self.mismatches[key]; !ok {
		self.mismatches[key] = 0
	}
	if _, ok := self.unobserved[key]; !ok {
		self.unobserved[key] = 0
	}
}

type dnsWatchCollector struct {
	stateLock   sync.Mutex
	observation *dnsWatchObservation
	nowForTest  func() time.Time
}

var dnsWatchObservations = &dnsWatchCollector{}

func init() {
	prometheus.MustRegister(dnsWatchObservations)
}

func (self *dnsWatchCollector) now() time.Time {
	if self.nowForTest != nil {
		return self.nowForTest()
	}
	return time.Now()
}

// Replaces the exported observation with a run's.
func observeDnsWatch(observation *dnsWatchObservation) {
	dnsWatchObservations.stateLock.Lock()
	defer dnsWatchObservations.stateLock.Unlock()
	observation.observedAt = dnsWatchObservations.now()
	dnsWatchObservations.observation = observation
}

func (self *dnsWatchCollector) Describe(descs chan<- *prometheus.Desc) {
	descs <- dnsWatchMismatchesDesc
	descs <- dnsWatchUnobservedDesc
	descs <- dnsWatchRunTimestampDesc
}

func (self *dnsWatchCollector) Collect(metrics chan<- prometheus.Metric) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	observation := self.observation
	if observation == nil || observation.ttl <= self.now().Sub(observation.observedAt) {
		return
	}
	for key, count := range observation.mismatches {
		metrics <- prometheus.MustNewConstMetric(dnsWatchMismatchesDesc, prometheus.GaugeValue, float64(count), key.domain, key.recordType, key.source)
	}
	for key, count := range observation.unobserved {
		metrics <- prometheus.MustNewConstMetric(dnsWatchUnobservedDesc, prometheus.GaugeValue, float64(count), key.domain, key.recordType, key.source)
	}
	metrics <- prometheus.MustNewConstMetric(dnsWatchRunTimestampDesc, prometheus.GaugeValue, float64(observation.observedAt.UnixMilli())/1000)
}
