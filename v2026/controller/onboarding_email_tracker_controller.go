package controller

import (
	"fmt"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

const (
	onboardingEmailTrackerSyncInterval = 15 * time.Minute
	onboardingEmailTrackerTaskKey      = "onboarding_email_tracker_sync"
)

var onboardingEmailTrackerNetworks = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "onboarding",
	Name:      "email_tracker_networks",
	Help:      "Distinct networks in the rolling 28-day onboarding email send cohort, by bounded flow step and outcome.",
}, []string{"step", "outcome"})

var onboardingEmailTrackerSnapshotTimestamp = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "onboarding",
	Name:      "email_tracker_snapshot_timestamp_seconds",
	Help:      "Unix time when this Taskworker completed its onboarding email tracker snapshot; dashboards must select one fresh process snapshot.",
})

func init() {
	prometheus.MustRegister(
		onboardingEmailTrackerNetworks,
		onboardingEmailTrackerSnapshotTimestamp,
	)
}

type OnboardingEmailTrackerSyncArgs struct {
	// Optional inclusive send-day bounds. The recurring task uses the rolling
	// 28-day window ending today.
	From time.Time `json:"from,omitempty"`
	To   time.Time `json:"to,omitempty"`
}

type OnboardingEmailTrackerSyncResult struct {
	From             time.Time `json:"from"`
	To               time.Time `json:"to"`
	Rows             int64     `json:"rows"`
	DurationSeconds  float64   `json:"duration_seconds"`
	SnapshotUnixTime int64     `json:"snapshot_unix_time"`
}

func ScheduleOnboardingEmailTrackerSync(clientSession *session.ClientSession, tx server.PgTx, at time.Time) {
	task.ScheduleTaskInTx(
		tx,
		OnboardingEmailTrackerSync,
		&OnboardingEmailTrackerSyncArgs{},
		clientSession,
		task.RunOnce(onboardingEmailTrackerTaskKey),
		task.RunAt(at),
		task.MaxTime(10*time.Minute),
	)
}

func onboardingEmailTrackerWindow(now time.Time, from time.Time, to time.Time) (time.Time, time.Time, error) {
	if to.IsZero() {
		to = onboarding.CohortDay(now)
	}
	if from.IsZero() {
		from = onboarding.CohortDay(to).Add(-time.Duration(onboarding.EmailTrackerRebuildDays-1) * 24 * time.Hour)
	}
	from = onboarding.CohortDay(from)
	to = onboarding.CohortDay(to)
	if to.Before(from) {
		return time.Time{}, time.Time{}, fmt.Errorf("onboarding email tracker window is empty")
	}
	return from, to, nil
}

func onboardingEmailTrackerMetricWindow(now time.Time) (time.Time, time.Time) {
	to := onboarding.CohortDay(now)
	from := to.Add(-time.Duration(onboarding.EmailTrackerWindowDays-1) * 24 * time.Hour)
	return from, to
}

var onboardingEmailTrackerGaugeLock sync.Mutex

func setOnboardingEmailTrackerGauges(totals map[string]*model.OnboardingEmailTrackerTotals, refreshedAt time.Time) {
	onboardingEmailTrackerGaugeLock.Lock()
	defer onboardingEmailTrackerGaugeLock.Unlock()
	onboardingEmailTrackerNetworks.Reset()
	for _, step := range onboarding.FlowSteps() {
		values := totals[step]
		if values == nil {
			values = &model.OnboardingEmailTrackerTotals{Step: step}
		}
		byOutcome := values.Outcomes()
		for _, outcome := range onboarding.EmailTrackerOutcomes() {
			onboardingEmailTrackerNetworks.WithLabelValues(step, outcome).Set(float64(byOutcome[outcome]))
		}
	}
	onboardingEmailTrackerSnapshotTimestamp.Set(float64(refreshedAt.Unix()))
}

// OnboardingEmailTrackerSync refreshes the durable daily rows and replaces the
// executing taskworker's complete Prometheus snapshot.
func OnboardingEmailTrackerSync(args *OnboardingEmailTrackerSyncArgs, clientSession *session.ClientSession) (*OnboardingEmailTrackerSyncResult, error) {
	startedAt := server.NowUtc()
	if args == nil {
		args = &OnboardingEmailTrackerSyncArgs{}
	}
	from, to, err := onboardingEmailTrackerWindow(startedAt, args.From, args.To)
	if err != nil {
		return nil, err
	}
	rows, err := model.RebuildOnboardingEmailTracker(clientSession.Ctx, from, to, startedAt)
	if err != nil {
		return nil, err
	}
	// The exported projection is always the same rolling window, even when an
	// operator invokes a historical rebuild with explicit bounds.
	metricFrom, metricTo := onboardingEmailTrackerMetricWindow(startedAt)
	totals := model.SumOnboardingEmailTracker(clientSession.Ctx, metricFrom, metricTo)
	completedAt := server.NowUtc()
	setOnboardingEmailTrackerGauges(totals, completedAt)
	return &OnboardingEmailTrackerSyncResult{
		From: from, To: to, Rows: rows,
		DurationSeconds:  completedAt.Sub(startedAt).Seconds(),
		SnapshotUnixTime: completedAt.Unix(),
	}, nil
}

func OnboardingEmailTrackerSyncPost(
	args *OnboardingEmailTrackerSyncArgs,
	result *OnboardingEmailTrackerSyncResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleOnboardingEmailTrackerSync(clientSession, tx, server.NowUtc().Add(onboardingEmailTrackerSyncInterval))
	return nil
}
