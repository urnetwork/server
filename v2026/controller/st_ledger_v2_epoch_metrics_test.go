package controller

// st_ledger_v2_epoch_metrics_test.go — the commit window's metrics and alerts
// (st_ledger_v2_epoch_metrics.go) on the driver's fake chain: the open window
// with no root, the window closed with no root, and the step's timeouts.
//
// The defect (settlement v2, 2026-11-27): epoch 7's commit window closed with
// no root while its build's two timeouts were logged at Info only; the only
// signal was one log line per process. The alert rules on these metrics are in
// warp grafana/alerting/st-ledger-v2.yml.

import (
	"reflect"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// While the latest ended epoch's commit window is open with no root, each sync
// turn publishes when it opened and when it closes; a root concluded for it
// zeroes them. A window that closes with no root is alerted, at Error, and
// counted once per process, whether a sync turn or the epoch step's
// conclusion sees it first.
func TestStLedgerV2CommitWindowMetrics(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2Fixture(t)
		key := f.cfg.DeploymentKey()
		headTime := time.Date(2026, 12, 4, 19, 0, 0, 0, time.UTC)
		sync := func(epoch uint64) {
			t.Helper()
			if _, err := StLedgerV2Sync(f.ctx, &StEpochState{Epoch: epoch, HeadBlock: f.chain.head, HeadBlockTime: headTime}); err != nil {
				t.Fatal(err)
			}
		}
		gauges := func() [3]float64 {
			return [3]float64{testutil.ToFloat64(stLedgerV2CommitWindowOpen), testutil.ToFloat64(stLedgerV2CommitWindowClose), testutil.ToFloat64(stLedgerV2CommitWindowSample)}
		}

		// before epoch 5's end nothing is open
		f.chain.head = f.chain.end(5) - 1
		sync(5)
		if got := gauges(); got[0] != 0 || got[1] != 0 || got[2] == 0 {
			t.Fatalf("before the window: %v", got)
		}
		// 150 blocks into epoch 5's window, with no root
		f.chain.head = f.chain.end(5) + 150
		sync(6)
		opened, closes := headTime.Add(-150*12*time.Second), headTime.Add((1_200-150)*12*time.Second)
		if got := gauges(); got[0] != stLedgerV2Timestamp(opened) || got[1] != stLedgerV2Timestamp(closes) || got[2] == 0 {
			t.Fatalf("an open window with no root: %v, want %s and %s", got, opened, closes)
		}
		// a root is committed for it: the window is no longer at risk
		stLedgerV2Conclude(f.ctx, f.cfg, 5, model.StPublishKindV2Commit, model.StPublishStatusConfirmed, "committed")
		sync(6)
		if got := gauges(); got[0] != 0 || got[1] != 0 {
			t.Fatalf("a committed window: %v", got)
		}

		// epoch 6's window closes with no root: one alert and one count, however
		// many turns and steps see it
		missed := testutil.ToFloat64(stLedgerV2MissedCommitWindows)
		f.chain.head = f.chain.end(6) + f.chain.window + 1
		model.SetStChainCheckpoint(f.ctx, key, model.StChainCheckpoint{NextBlock: f.chain.head + 1})
		sync(7)
		sync(7)
		stLedgerV2MissedCommit(f.ctx, f.cfg, 6, f.chain.end(6)+f.chain.window)
		if got := testutil.ToFloat64(stLedgerV2MissedCommitWindows) - missed; got != 1 {
			t.Fatalf("missed windows counted %v times, want once", got)
		}
		if !reflect.DeepEqual(*f.alerts, []string{StLedgerV2AlertMissedClose + " epoch 6", StLedgerV2AlertMissedCommitWindow + " epoch 6"}) {
			t.Fatalf("alerts %v", *f.alerts)
		}
		// a restarted process logs the concluded miss again at Error, and counts
		// nothing: a deploy after a known miss pages no one again
		*f.alerts = nil
		stLedgerV2Alerted.Clear()
		sync(7)
		if got := testutil.ToFloat64(stLedgerV2MissedCommitWindows) - missed; got != 1 || !reflect.DeepEqual(*f.alerts, []string{StLedgerV2AlertMissedClose + " epoch 6", StLedgerV2AlertMissedCommitWindow + " epoch 6"}) {
			t.Fatalf("after a restart: counted %v, alerts %v", got, *f.alerts)
		}
		// the epoch step's conclusion counts an epoch no turn saw
		stLedgerV2MissedCommit(f.ctx, f.cfg, 7, f.chain.end(7)+f.chain.window)
		if got := testutil.ToFloat64(stLedgerV2MissedCommitWindows) - missed; got != 2 {
			t.Fatalf("missed windows counted %v, want 2", got)
		}
	})
}

// Every step kind's timeout count starts at 0, so the first timeout is an
// increase the alert sees, and each timeout counts once by its kind.
func TestStLedgerV2StepTimedOutCounts(t *testing.T) {
	for _, kind := range []string{StLedgerV2StepEpoch, StLedgerV2StepFinalize, StLedgerV2StepAnswer, StLedgerV2StepRecord} {
		if _, err := stLedgerV2StepTimeouts.GetMetricWithLabelValues(kind); err != nil {
			t.Fatal(err)
		}
	}
	before := testutil.ToFloat64(stLedgerV2StepTimeouts.WithLabelValues(StLedgerV2StepEpoch))
	finalize := testutil.ToFloat64(stLedgerV2StepTimeouts.WithLabelValues(StLedgerV2StepFinalize))
	StLedgerV2StepTimedOut(StLedgerV2StepEpoch, 8, 1, 80*time.Minute)
	if got := testutil.ToFloat64(stLedgerV2StepTimeouts.WithLabelValues(StLedgerV2StepEpoch)) - before; got != 1 {
		t.Fatalf("epoch timeouts counted %v, want 1", got)
	}
	if got := testutil.ToFloat64(stLedgerV2StepTimeouts.WithLabelValues(StLedgerV2StepFinalize)); got != finalize {
		t.Fatalf("an epoch timeout counted as a finalize one")
	}
}
