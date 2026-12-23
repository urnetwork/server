package controller

// The epoch step gauges and the deposit attempt classes (st_epoch_step_metrics.go):
// what an alert reads to tell a late or blocked deposit from one that concluded.

import (
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026/model"
)

func stEpochStepRow(status string, reason string) *model.StPublish {
	return &model.StPublish{Kind: model.StPublishKindDeposit, Status: status, Error: &reason}
}

// The deposit is due from the epoch's start until a row concludes it, and blocked only
// while its newest deposit row is a blocked attempt's.
func TestStEpochStepDepositMetrics(t *testing.T) {
	start := time.Date(2026, 12, 11, 18, 35, 48, 0, time.UTC)
	now := start.Add(3 * 24 * time.Hour)
	blocked := stDepositBlocked(9, "no root was committed for epoch 9 in its root window")
	cases := []struct {
		name      string
		concluded bool
		rows      []*model.StPublish
		due       time.Time
		blocked   float64
	}{
		{"no rows yet", false, nil, start, 0},
		{"blocked", false, []*model.StPublish{stEpochStepRow(model.StPublishStatusFailed, blocked.Reason)}, start, 1},
		{"a later failure", false, []*model.StPublish{stEpochStepRow(model.StPublishStatusFailed, blocked.Reason), stEpochStepRow(model.StPublishStatusFailed, "push transferStake: execution reverted")}, start, 0},
		{"another row kind after it", false, []*model.StPublish{stEpochStepRow(model.StPublishStatusFailed, blocked.Reason), {Kind: model.StPublishKindV2Close, Status: model.StPublishStatusConfirmed}}, start, 1},
		{"concluded at zero price", true, []*model.StPublish{stEpochStepRow(model.StPublishStatusFailed, blocked.Reason), stEpochStepRow(model.StPublishStatusSkipped, "price is zero: no demand deposit is required for epoch 10")}, time.Time{}, 0},
	}
	for _, c := range cases {
		StEpochStepDepositMetrics(10, start, c.concluded, c.rows, now)
		if got := testutil.ToFloat64(stEpochStepDue.WithLabelValues(StEpochStepDeposit)); got != stLedgerV2Timestamp(c.due) {
			t.Fatalf("%s: due %v, want %v", c.name, got, stLedgerV2Timestamp(c.due))
		}
		if got := testutil.ToFloat64(stEpochStepBlocked.WithLabelValues(StEpochStepDeposit)); got != c.blocked {
			t.Fatalf("%s: blocked %v, want %v", c.name, got, c.blocked)
		}
		if got := testutil.ToFloat64(stEpochStepEpoch.WithLabelValues(StEpochStepDeposit)); got != 10 {
			t.Fatalf("%s: epoch %v", c.name, got)
		}
		if got := testutil.ToFloat64(stEpochStepSample); got != stLedgerV2Timestamp(now) {
			t.Fatalf("%s: sample %v", c.name, got)
		}
	}
}

// Every attempt has one class, and a blocked one is told from every other failure.
func TestStDepositOutcomeClass(t *testing.T) {
	cases := []struct {
		outcome *StPublishOutcome
		err     error
		class   string
	}{
		{nil, errors.New("st: not configured"), StDepositOutcomeError},
		{&StPublishOutcome{Status: model.StPublishStatusConfirmed, TxHash: "0x01"}, nil, StDepositOutcomeConfirmed},
		{&StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: "price is zero: none"}, nil, StDepositOutcomeSkipped},
		{&StPublishOutcome{Status: model.StPublishStatusRefused, Reason: "below the minimum"}, nil, StDepositOutcomeRefused},
		{stDepositBlocked(9, "no root was committed for epoch 9 in its root window"), nil, StDepositOutcomeBlocked},
		{stDepositSoon("epoch 9 usage statement is not recorded yet"), nil, StDepositOutcomeFailed},
		{&StPublishOutcome{Status: model.StPublishStatusFailed, Reason: "push transferStake: execution reverted", Retry: true}, nil, StDepositOutcomeFailed},
	}
	for _, c := range cases {
		if got := stDepositOutcomeClass(c.outcome, c.err); got != c.class {
			t.Fatalf("%+v, %v: class %s, want %s", c.outcome, c.err, got, c.class)
		}
	}
	// a reason that only mentions the word is not blocked, nor is a row that concluded
	if StDepositBlocked(&StPublishOutcome{Status: model.StPublishStatusFailed, Reason: "the deposit is blocked: no"}) {
		t.Fatal("a reason that is not prefixed is taken for blocked")
	}
	if StDepositBlocked(&StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: stDepositBlockedPrefix + "x"}) {
		t.Fatal("a skipped outcome is taken for blocked")
	}
	// the blocked reason fits st_publish.error
	if reason := stDepositBlocked(9, "no root was committed for epoch 9 in its root window").Reason; stPublishReason(reason) != reason {
		t.Fatalf("the blocked reason is cut: %q", reason)
	}
}
