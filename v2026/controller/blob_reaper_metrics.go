package controller

// What the upload reaper (blob_reaper.go) leaves under each prefix, as gauges,
// and what its runs did, as counters.
//
// The gauges come from a collector that reports a prefix's observation only
// while it is younger than its ttl, as the DNS and CT watches' do: a process
// that ran the reaper hours ago exports nothing, and a reaper that stops
// listing leaves no gauge at all, which is what BlobReaperStopped alerts on. A
// run whose listing failed keeps the prefix's last observation, which then
// ages out. BlobReaperOverdue reads the oldest object's age against the
// retention, both exported here.
//
// The labels are bounded: the prefixes and outcomes are fixed in code.
// Registered with the default prometheus registry, which
// `server.StartStatsPusher` pushes to mimir automatically.

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	blobReapOldestObjectAgeDesc = prometheus.NewDesc(
		"urnetwork_blob_reaper_oldest_object_age_seconds",
		"Age, by its write time, of the oldest object the upload reaper's last run left under the prefix (logs, crash), at that run; 0 when it left none",
		[]string{"prefix"}, nil,
	)
	blobReapRetentionDesc = prometheus.NewDesc(
		"urnetwork_blob_reaper_retention_seconds",
		"How long the upload reaper keeps an object under the prefix, by its write time",
		[]string{"prefix"}, nil,
	)
	blobReapObjectsDesc = prometheus.NewDesc(
		"urnetwork_blob_reaper_objects",
		"Objects the upload reaper's last run left under the prefix, of those it listed",
		[]string{"prefix"}, nil,
	)
	blobReapRunTimestampDesc = prometheus.NewDesc(
		"urnetwork_blob_reaper_run_timestamp_seconds",
		"When the upload reaper last listed the prefix without a listing error, unix seconds",
		[]string{"prefix"}, nil,
	)
)

var blobReapDeletedObjectsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_blob_reaper_deleted_objects_total",
	Help: "Objects the upload reaper removed because they were past their prefix's retention, by prefix (logs, crash)",
}, []string{"prefix"})

var blobReapRunsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_blob_reaper_runs_total",
	Help: "Upload reaper runs by prefix and outcome: complete (listed to the end, nothing past the retention left), incomplete (a bound or a failed removal left objects past it) or failed (the listing failed)",
}, []string{"prefix", "outcome"})

// What one run left under one prefix.
type blobReapObservation struct {
	observedAt      time.Time
	ttl             time.Duration
	retention       time.Duration
	objects         int
	oldestObjectAge time.Duration
}

type blobReapCollector struct {
	stateLock    sync.Mutex
	observations map[string]*blobReapObservation
	nowForTest   func() time.Time
}

var blobReapObservations = &blobReapCollector{observations: map[string]*blobReapObservation{}}

func init() {
	prometheus.MustRegister(blobReapObservations, blobReapDeletedObjectsCounter, blobReapRunsCounter)
	// every series exists from the start, so a first removal or failure is an
	// increase from zero rather than a series that appears at one
	for _, prefix := range blobReapPrefixes() {
		blobReapDeletedObjectsCounter.WithLabelValues(prefix)
		for _, outcome := range blobReapOutcomes() {
			blobReapRunsCounter.WithLabelValues(prefix, outcome)
		}
	}
}

func (self *blobReapCollector) now() time.Time {
	if self.nowForTest != nil {
		return self.nowForTest()
	}
	return time.Now()
}

// Replaces the prefix's observation with what the run left at now, unless its
// listing failed.
func observeBlobReap(result *BlobReapResult, now time.Time, ttl time.Duration) {
	if result.Outcome == BlobReapOutcomeFailed {
		return
	}
	observation := &blobReapObservation{
		ttl:             ttl,
		retention:       result.Retention,
		objects:         result.Remaining,
		oldestObjectAge: result.OldestRemainingAge(now),
	}
	blobReapObservations.stateLock.Lock()
	defer blobReapObservations.stateLock.Unlock()
	observation.observedAt = blobReapObservations.now()
	blobReapObservations.observations[result.Prefix] = observation
}

func (self *blobReapCollector) Describe(descs chan<- *prometheus.Desc) {
	descs <- blobReapOldestObjectAgeDesc
	descs <- blobReapRetentionDesc
	descs <- blobReapObjectsDesc
	descs <- blobReapRunTimestampDesc
}

func (self *blobReapCollector) Collect(metrics chan<- prometheus.Metric) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	now := self.now()
	for prefix, observation := range self.observations {
		if observation.ttl <= now.Sub(observation.observedAt) {
			continue
		}
		metrics <- prometheus.MustNewConstMetric(blobReapOldestObjectAgeDesc, prometheus.GaugeValue, observation.oldestObjectAge.Seconds(), prefix)
		metrics <- prometheus.MustNewConstMetric(blobReapRetentionDesc, prometheus.GaugeValue, observation.retention.Seconds(), prefix)
		metrics <- prometheus.MustNewConstMetric(blobReapObjectsDesc, prometheus.GaugeValue, float64(observation.objects), prefix)
		metrics <- prometheus.MustNewConstMetric(blobReapRunTimestampDesc, prometheus.GaugeValue, float64(observation.observedAt.UnixMilli())/1000, prefix)
	}
}
