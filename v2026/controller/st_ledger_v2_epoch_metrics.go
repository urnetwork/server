package controller

// st_ledger_v2_epoch_metrics.go — the settlement v2 commit window's metrics:
// whether the latest ended epoch's window is open with no root yet, the epoch
// step attempts cut by their bound, the windows that closed with no root, and
// how far the usage precompute is behind (incident 2026-11-27: epoch 7's
// window closed with no root, and its two timeouts were logged at Info only),
// and the problems its reads have with their stored checkpoints.
// Epochs, times and counts only; no client, coldkey or address in a label.
// The alert rules on them are in warp grafana/alerting/st-ledger-v2.yml.

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/model"
)

var (
	stLedgerV2CommitWindowOpen = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "commit_window_open_timestamp_seconds",
		Help: "When the commit window of the latest ended epoch opened (end(e), estimated from the head), while the window is open and no root is committed or concluded for the epoch; 0 otherwise. Set by each sync turn that plans the v2 driver's steps; commit_window_sample_timestamp_seconds dates it.",
	})
	stLedgerV2CommitWindowClose = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "commit_window_close_timestamp_seconds",
		Help: "When that open commit window closes (end(e) + window, estimated from the head); 0 when commit_window_open_timestamp_seconds is 0.",
	})
	stLedgerV2CommitWindowSample = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "commit_window_sample_timestamp_seconds",
		Help: "When this process last set the commit window gauges; each process keeps its own last sync turn's values, so readers take the newest sample.",
	})
	stLedgerV2StepTimeouts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "step_timeouts_total",
		Help: "v2 driver step attempts cut by their own time bound, by kind (epoch, finalize, answer, record). An epoch step's next attempt resumes its build from the usage checkpoints.",
	}, []string{"kind"})
	stLedgerV2MissedCommitWindows = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "missed_commit_windows_total",
		Help: "Commit windows that closed with no root for their epoch, as this process saw them: an epoch step concluding its epoch missed, or a sync turn finding a window closed with no root and no step's conclusion, each epoch once per process.",
	})
	stLedgerV2UsageCheckpointLag = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "usage_checkpoint_lag_seconds",
		Help: "How far the usage checkpoint of an epoch a root will read is behind what the precompute may read (the last slice past the precompute lag, or an ended epoch's end), as this process's last precompute of the epoch_state (running, ended, or recovery_source: a recovery's source epoch until its rows are recorded ahead) left it.",
	}, []string{"epoch_state"})
	stLedgerV2PrecomputePauses = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "usage_precompute_pauses_total",
		Help: "Usage precompute reads stopped after a slice slower than its limit (PrecomputeSlowSlice, PrecomputeSlowOldSlice) or an old one that found the database saturated, by epoch_state (running, ended, recovery_source); each chain then waits PrecomputeSlowDelay, its totals saved.",
	}, []string{"epoch_state"})
	stLedgerV2UsageCheckpointProblems = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "usage_checkpoint_problems_total",
		Help: "Problems epoch usage reads had with their stored checkpoints, by problem: missing (none stored for an epoch that should have some, so it is read from its start), refused (some stored, none usable, read from its start), passed_over (one not usable, resumed from an older one), store_unreadable (the store could not be read, so the epoch is not read and its step tries again).",
	}, []string{"problem"})
	stLedgerV2UsageCheckpointProblemTime = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "usage_checkpoint_problem_timestamp_seconds",
		Help: "When this process last counted each problem of usage_checkpoint_problems_total, 0 while it has not: one counted before the process's first scrape is no increase of the count.",
	}, []string{"problem"})
	stLedgerV2UsageCheckpointSample = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "usage_checkpoint_sample_timestamp_seconds",
		Help: "When this process's last precompute of the epoch_state (running, ended, recovery_source) set usage_checkpoint_lag_seconds.",
	}, []string{"epoch_state"})
)

func init() {
	prometheus.MustRegister(stLedgerV2CommitWindowOpen, stLedgerV2CommitWindowClose, stLedgerV2CommitWindowSample,
		stLedgerV2StepTimeouts, stLedgerV2MissedCommitWindows, stLedgerV2UsageCheckpointLag, stLedgerV2UsageCheckpointSample, stLedgerV2PrecomputePauses, stLedgerV2UsageCheckpointProblems, stLedgerV2UsageCheckpointProblemTime)
	// every kind starts at 0, so the first timeout is an increase
	for _, kind := range []string{StLedgerV2StepEpoch, StLedgerV2StepFinalize, StLedgerV2StepAnswer, StLedgerV2StepRecord} {
		stLedgerV2StepTimeouts.WithLabelValues(kind)
	}
	for _, state := range []string{"running", "ended", "recovery_source"} {
		stLedgerV2PrecomputePauses.WithLabelValues(state)
	}
	for _, problem := range []string{model.StEpochUsageCheckpointMissing, model.StEpochUsageCheckpointRefused, model.StEpochUsageCheckpointPassedOver, model.StEpochUsageCheckpointStoreUnreadable} {
		stLedgerV2UsageCheckpointProblems.WithLabelValues(problem)
		stLedgerV2UsageCheckpointProblemTime.WithLabelValues(problem)
	}
}

// Records the latest ended epoch's commit window as a sync turn saw it: open
// from opened to closes with no root yet, or neither (zero times).
func stLedgerV2CommitWindowMetrics(opened time.Time, closes time.Time, now time.Time) {
	stLedgerV2CommitWindowOpen.Set(stLedgerV2Timestamp(opened))
	stLedgerV2CommitWindowClose.Set(stLedgerV2Timestamp(closes))
	stLedgerV2CommitWindowSample.Set(stLedgerV2Timestamp(now))
}

// Records how far a precompute of the epoch_state left its checkpoint behind.
func stLedgerV2UsageCheckpointMetrics(epochState string, lag time.Duration, now time.Time) {
	stLedgerV2UsageCheckpointLag.WithLabelValues(epochState).Set(lag.Seconds())
	stLedgerV2UsageCheckpointSample.WithLabelValues(epochState).Set(stLedgerV2Timestamp(now))
}

// Unix seconds, and 0 for the zero time.
func stLedgerV2Timestamp(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.UnixNano()) / float64(time.Second)
}
