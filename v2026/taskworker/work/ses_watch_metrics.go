package work

// What the SES watch's state holds after its last run (ses_watch.go), as
// gauges, and what its reads came to, as a counter.
//
// The state rides in the task's arguments, so each run exports all of it: the
// latest datapoint read of each rate and its time, and the last success. The
// gauges come from a collector that reports an observation only while it is
// younger than ObservationTtl, as the CT watch's do (ct_watch_metrics.go): a
// process that ran the watch hours ago exports nothing, and a watch that stops
// running leaves no gauge at all, which is what SesWatchStopped alerts on. A
// rate never read is not exported, never exported as zero.
//
// The only label is the rate, fixed in code. Registered with the default
// prometheus registry, which `server.StartStatsPusher` pushes to mimir
// automatically.

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/seswatch"
)

// The rate label's values.
const (
	sesWatchRateBounce    = "bounce"
	sesWatchRateComplaint = "complaint"
)

var (
	sesWatchBounceRateDesc = prometheus.NewDesc(
		"urnetwork_taskworker_ses_watch_bounce_rate",
		"The SES account's bounce rate, a fraction, from the latest datapoint the watch read from CloudWatch (AWS/SES Reputation.BounceRate); AWS reviews an account at 0.05",
		nil, nil,
	)
	sesWatchComplaintRateDesc = prometheus.NewDesc(
		"urnetwork_taskworker_ses_watch_complaint_rate",
		"The SES account's complaint rate, a fraction, from the latest datapoint the watch read from CloudWatch (AWS/SES Reputation.ComplaintRate); AWS reviews an account at 0.001",
		nil, nil,
	)
	sesWatchDatapointTimestampDesc = prometheus.NewDesc(
		"urnetwork_taskworker_ses_watch_datapoint_timestamp_seconds",
		"The time of the latest datapoint of each rate the watch read, the start of its CloudWatch period, unix seconds",
		[]string{"rate"}, nil,
	)
	sesWatchSuccessTimestampDesc = prometheus.NewDesc(
		"urnetwork_taskworker_ses_watch_success_timestamp_seconds",
		"When a run last read a datapoint of each rate from CloudWatch, unix seconds; before the first success, when the watch began",
		nil, nil,
	)
	sesWatchRunTimestampDesc = prometheus.NewDesc(
		"urnetwork_taskworker_ses_watch_run_timestamp_seconds",
		"When the last SES watch run finished, unix seconds",
		nil, nil,
	)
)

var sesWatchReadsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "taskworker",
	Name:      "ses_watch_reads_total",
	Help:      "CloudWatch reads of the SES watch, by outcome: read (a datapoint of each rate), no_data (no datapoint of one rate or both in the lookback) or failed",
}, []string{"outcome"})

// What one run's state holds.
type sesWatchObservation struct {
	observedAt time.Time
	ttl        time.Duration
	// nil while the rate was never read
	bounce      *seswatch.Datapoint
	complaint   *seswatch.Datapoint
	successTime time.Time
}

type sesWatchCollector struct {
	stateLock   sync.Mutex
	observation *sesWatchObservation
	nowForTest  func() time.Time
}

var sesWatchObservations = &sesWatchCollector{}

func init() {
	prometheus.MustRegister(sesWatchObservations, sesWatchReadsCounter)
	// every outcome exists from the start, so a first failure is an increase
	// from zero rather than a series that appears at one
	for _, outcome := range sesWatchReadOutcomes() {
		sesWatchReadsCounter.WithLabelValues(outcome)
	}
}

func (self *sesWatchCollector) now() time.Time {
	if self.nowForTest != nil {
		return self.nowForTest()
	}
	return time.Now()
}

// Replaces the exported observation with a run's state, copied.
func observeSesWatch(state *SesWatchArgs, ttl time.Duration) {
	copyDatapoint := func(datapoint *seswatch.Datapoint) *seswatch.Datapoint {
		if datapoint == nil {
			return nil
		}
		datapointCopy := *datapoint
		return &datapointCopy
	}
	observation := &sesWatchObservation{
		ttl:         ttl,
		bounce:      copyDatapoint(state.Bounce),
		complaint:   copyDatapoint(state.Complaint),
		successTime: state.SucceededAt,
	}
	if observation.successTime.IsZero() {
		observation.successTime = state.WatchedSince
	}
	sesWatchObservations.stateLock.Lock()
	defer sesWatchObservations.stateLock.Unlock()
	observation.observedAt = sesWatchObservations.now()
	sesWatchObservations.observation = observation
}

func (self *sesWatchCollector) Describe(descs chan<- *prometheus.Desc) {
	descs <- sesWatchBounceRateDesc
	descs <- sesWatchComplaintRateDesc
	descs <- sesWatchDatapointTimestampDesc
	descs <- sesWatchSuccessTimestampDesc
	descs <- sesWatchRunTimestampDesc
}

func (self *sesWatchCollector) Collect(metrics chan<- prometheus.Metric) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	observation := self.observation
	if observation == nil || observation.ttl <= self.now().Sub(observation.observedAt) {
		return
	}
	unixSeconds := func(t time.Time) float64 {
		return float64(t.UnixMilli()) / 1000
	}
	if observation.bounce != nil {
		metrics <- prometheus.MustNewConstMetric(sesWatchBounceRateDesc, prometheus.GaugeValue, observation.bounce.Value)
		metrics <- prometheus.MustNewConstMetric(sesWatchDatapointTimestampDesc, prometheus.GaugeValue, unixSeconds(observation.bounce.Time), sesWatchRateBounce)
	}
	if observation.complaint != nil {
		metrics <- prometheus.MustNewConstMetric(sesWatchComplaintRateDesc, prometheus.GaugeValue, observation.complaint.Value)
		metrics <- prometheus.MustNewConstMetric(sesWatchDatapointTimestampDesc, prometheus.GaugeValue, unixSeconds(observation.complaint.Time), sesWatchRateComplaint)
	}
	if !observation.successTime.IsZero() {
		metrics <- prometheus.MustNewConstMetric(sesWatchSuccessTimestampDesc, prometheus.GaugeValue, unixSeconds(observation.successTime))
	}
	metrics <- prometheus.MustNewConstMetric(sesWatchRunTimestampDesc, prometheus.GaugeValue, unixSeconds(observation.observedAt))
}
