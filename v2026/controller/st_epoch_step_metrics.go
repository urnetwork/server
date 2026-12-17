package controller

// st_epoch_step_metrics.go — whether an epoch's steps are late, blocked or failing,
// for alerts. On 2026-12-11 epoch 9's root missed its commit window, so epoch 9 has no
// usage statement and epoch 10's priced deposit can never be sized: its task tried
// every minute for three days, logging at Info, writing no publish row and raising
// nothing, while validators gave the pool no weight. Epoch 8's deposit waited the same
// way from 2026-11-27 until a signed zero price ended it, and epoch 7's, short of USDC,
// failed for a week with nothing alerted.
//
// The sync turn sets the step gauges for the current epoch. Each process keeps its own
// last turn's values and sample_timestamp_seconds dates them, so a rule reads the
// newest turn, as for the v2 commit window gauges (st_ledger_v2_epoch_metrics.go). The
// counters add up across processes. Epochs, times, step names, kinds and outcome
// classes only: no address, amount or reason text in a label.

import (
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/model"
)

// StEpochStepDeposit is the demand deposit of the current epoch.
const StEpochStepDeposit = "deposit"

// The classes of a deposit attempt's outcome (urnetwork_st_deposit_attempts_total).
const (
	StDepositOutcomeConfirmed = "confirmed"
	StDepositOutcomeSkipped   = "skipped"
	StDepositOutcomeRefused   = "refused"
	StDepositOutcomeBlocked   = "blocked"
	StDepositOutcomeFailed    = "failed"
	StDepositOutcomeError     = "error"
)

var (
	stEpochStepDue = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_epoch_step", Name: "due_timestamp_seconds",
		Help: "When the step became due in the epoch urnetwork_st_epoch_step_epoch names, while it has not concluded; 0 once it has. deposit: the epoch's start (estimated from the head) until a deposit row is confirmed, skipped or refused. Set by each sync turn; urnetwork_st_epoch_step_sample_timestamp_seconds dates it.",
	}, []string{"step"})
	stEpochStepBlocked = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_epoch_step", Name: "blocked",
		Help: "1 while the step cannot conclude in its epoch without the operator, else 0. deposit: its price needs the source epoch's usage statement, which can never be built (no root was committed in the source epoch's root window), so validators give the pool no weight in the epoch whatever is deposited; a signed price that makes the epoch zero-price ends it.",
	}, []string{"step"})
	stEpochStepEpoch = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_epoch_step", Name: "epoch",
		Help: "The epoch the step's due and blocked gauges describe.",
	}, []string{"step"})
	stEpochStepSample = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_epoch_step", Name: "sample_timestamp_seconds",
		Help: "When this process's sync turn last set the step gauges; each process keeps its own last turn's values, so readers take the newest sample.",
	})
	stDepositAttempts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "st_deposit", Name: "attempts_total",
		Help: "Demand deposit attempts by outcome: confirmed (landed), skipped (nothing owed: zero price, already deposited or a passed epoch), refused (can never land this epoch), blocked (cannot be priced this epoch; see urnetwork_st_epoch_step_blocked), failed (waiting for its source totals or price, or a read, conversion or send failed; it retries), error (the attempt could not run).",
	}, []string{"outcome"})
	stLedgerV2StepFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "step_failures_total",
		Help: "v2 driver step attempts that failed and retry, by kind (epoch, finalize, answer, record): an error, or a failed outcome such as a read or build that did not complete. An epoch step failing inside its commit window puts the window at risk (incident 2026-12-11: epoch 9's commit failed 53 times, logged at Info, and its window closed).",
	}, []string{"kind"})
)

func init() {
	prometheus.MustRegister(stEpochStepDue, stEpochStepBlocked, stEpochStepEpoch, stEpochStepSample, stDepositAttempts, stLedgerV2StepFailures)
	// every series starts at 0, so the first blocked attempt or failure is an increase
	for _, outcome := range []string{StDepositOutcomeConfirmed, StDepositOutcomeSkipped, StDepositOutcomeRefused, StDepositOutcomeBlocked, StDepositOutcomeFailed, StDepositOutcomeError} {
		stDepositAttempts.WithLabelValues(outcome)
	}
	for _, kind := range []string{StLedgerV2StepEpoch, StLedgerV2StepFinalize, StLedgerV2StepAnswer, StLedgerV2StepRecord} {
		stLedgerV2StepFailures.WithLabelValues(kind)
	}
}

// stDepositOutcomeClass is an attempt's class for urnetwork_st_deposit_attempts_total.
func stDepositOutcomeClass(outcome *StPublishOutcome, err error) string {
	switch {
	case err != nil || outcome == nil:
		return StDepositOutcomeError
	case StDepositBlocked(outcome):
		return StDepositOutcomeBlocked
	}
	switch outcome.Status {
	case model.StPublishStatusConfirmed:
		return StDepositOutcomeConfirmed
	case model.StPublishStatusSkipped:
		return StDepositOutcomeSkipped
	case model.StPublishStatusRefused:
		return StDepositOutcomeRefused
	}
	return StDepositOutcomeFailed
}

// stDepositRowsBlocked reports whether the newest deposit row of an epoch's rows, in
// their create order, is a blocked attempt's.
func stDepositRowsBlocked(publishes []*model.StPublish) bool {
	var newest *model.StPublish
	for _, publish := range publishes {
		if publish.Kind == model.StPublishKindDeposit {
			newest = publish
		}
	}
	return newest != nil && newest.Status == model.StPublishStatusFailed && newest.Error != nil && strings.HasPrefix(*newest.Error, stDepositBlockedPrefix)
}

// StEpochStepDepositMetrics records the current epoch's deposit as a sync turn found
// its rows: due from the epoch's start until it concludes, and blocked while its newest
// row is a blocked attempt's.
func StEpochStepDepositMetrics(epoch uint64, start time.Time, concluded bool, publishes []*model.StPublish, now time.Time) {
	due, blocked := start, 0.0
	if concluded {
		due = time.Time{}
	} else if stDepositRowsBlocked(publishes) {
		blocked = 1
	}
	stEpochStepEpoch.WithLabelValues(StEpochStepDeposit).Set(float64(epoch))
	stEpochStepDue.WithLabelValues(StEpochStepDeposit).Set(stLedgerV2Timestamp(due))
	stEpochStepBlocked.WithLabelValues(StEpochStepDeposit).Set(blocked)
	stEpochStepSample.Set(stLedgerV2Timestamp(now))
}

// StLedgerV2StepFailed counts a v2 driver step attempt that failed and retries
// (urnetwork_st_ledger_v2_step_failures_total).
func StLedgerV2StepFailed(kind string) {
	stLedgerV2StepFailures.WithLabelValues(kind).Inc()
}
