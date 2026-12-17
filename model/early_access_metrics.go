// Count committed changes only. The only labels are configured program and
// the small closed sets of admission paths and previous membership states.
package model

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/server"
)

var earlyAccessWaiting = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "urnetwork", Subsystem: "early_access", Name: "waiting",
	Help: "Waitlist size at the last committed change or daily run.",
}, []string{"program"})

var earlyAccessObserved = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "urnetwork", Subsystem: "early_access", Name: "observed_seconds",
	Help: "Unix timestamp of the last waitlist size observation.",
}, []string{"program"})

var earlyAccessRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork", Subsystem: "early_access", Name: "requests_total",
	Help: "New waitlist requests, excluding retries.",
}, []string{"program"})

var earlyAccessLeaves = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork", Subsystem: "early_access", Name: "leaves_total",
	Help: "Departures from the waitlist or beta.",
}, []string{"program", "from"})

var earlyAccessAdmissions = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork", Subsystem: "early_access", Name: "admissions_total",
	Help: "Admissions by path, excluding dry-run draws and reruns.",
}, []string{"program", "path"})

var earlyAccessDays = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Namespace: "urnetwork", Subsystem: "early_access", Name: "wait_days",
	Help:    "Elapsed days from request to admission among people who requested access.",
	Buckets: []float64{1, 2, 3, 7, 14, 28, 60, 90, 180, 365},
}, []string{"program", "path"})

// Include per-process counters in the service's normal metrics output.
func init() {
	prometheus.MustRegister(earlyAccessWaiting, earlyAccessObserved, earlyAccessRequests, earlyAccessLeaves, earlyAccessAdmissions, earlyAccessDays)
}

// After a write, failed observation must never turn a successful action into
// a failure. Bound the read independently of caller cancellation.
func updateEarlyAccessWaiting(ctx context.Context, program string) {
	earlyAccessWaitingCache.invalidate(program)
	earlyAccessPauseCache.invalidate(program)
	if waiting, ok := GetEarlyAccessWaiting(ctx, program, server.NowUtc()); ok {
		earlyAccessWaiting.WithLabelValues(program).Set(float64(waiting))
		earlyAccessObserved.WithLabelValues(program).SetToCurrentTime()
	}
}

// Skip latency for hand admissions with no waitlist request.
func recordEarlyAccessAdmission(access *NetworkEarlyAccess) {
	earlyAccessAdmissions.WithLabelValues(access.Program, access.AdmitPath).Inc()
	if access.RequestTime != nil {
		elapsed := max(time.Duration(0), access.AdmitTime.Sub(*access.RequestTime))
		earlyAccessDays.WithLabelValues(access.Program, access.AdmitPath).Observe(elapsed.Hours() / 24)
	}
}
