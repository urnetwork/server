package controller

// st_ledger_v2_zero_demand_test.go — a zero-demand or zero-capture epoch on the
// driver's fake chain (sn EPOCH-CLOSE-AUTONOMY.md A3).
//
// The defect: when no epoch since the latest finalized root was funded (every
// one captured zero), the epoch step concludes the commit skipped, "the total
// does not exceed the finalized total", and the epoch has no root and so no
// usage statement, exactly as after a missed window. The sync turn's
// missed-window check counted any skip as committed, so neither the
// v2_missed_commit_window alert nor urnetwork_st_ledger_v2_missed_commit_
// windows_total (the StLedgerV2CommitWindowMissed page) saw it, while the next
// priced deposit waited and then blocked. The same holds for an epoch that does
// not allocate (no eligible usage).

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A commit skipped with no root is a missed window once its window closes:
// alerted with the skip's reason and counted once per process, for a total
// that did not grow and for an epoch that does not allocate. A skip that
// leaves the epoch covered (a root already committed for it) is not.
func TestStLedgerV2SkippedCommitWithNoRootIsAMissedWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2Fixture(t)
		key := f.cfg.DeploymentKey()
		headTime := time.Date(2026, 12, 25, 19, 0, 0, 0, time.UTC)
		sync := func(epoch uint64) {
			t.Helper()
			model.SetStChainCheckpoint(f.ctx, key, model.StChainCheckpoint{NextBlock: f.chain.head + 1})
			if _, err := StLedgerV2Sync(f.ctx, &StEpochState{Epoch: epoch, HeadBlock: f.chain.head, HeadBlockTime: headTime}); err != nil {
				t.Fatal(err)
			}
		}
		missed := testutil.ToFloat64(stLedgerV2MissedCommitWindows)
		a := ledgerV2Coldkey(1)
		// the missed-window alerts raised; the fake chain mirrors no funding, so
		// every closed window also says v2_missed_close
		windowAlerts := func() []string {
			out := []string{}
			for _, alert := range *f.alerts {
				if strings.HasPrefix(alert, StLedgerV2AlertMissedCommitWindow) {
					out = append(out, alert)
				}
			}
			return out
		}

		// epoch 5 captured nothing: the commit is skipped at the window's start
		f.chain.head = f.chain.end(5) + 10
		requireLedgerV2Outcome(t, f.run(StLedgerV2StepEpoch, 5, 0, 0), model.StPublishStatusSkipped, false, "the total 0 does not exceed the finalized total 0")
		// inside the window nothing is alerted yet
		sync(6)
		if len(*f.alerts) != 0 {
			t.Fatalf("alerts inside the window: %v", *f.alerts)
		}
		// the window closes with no root: one alert, one count, however many turns
		f.chain.head = f.chain.end(5) + f.chain.window + 1
		sync(6)
		sync(6)
		if got := testutil.ToFloat64(stLedgerV2MissedCommitWindows) - missed; got != 1 {
			t.Fatalf("a skipped commit with no root counted %v times, want once", got)
		}
		if got := windowAlerts(); !reflect.DeepEqual(got, []string{StLedgerV2AlertMissedCommitWindow + " epoch 5"}) {
			t.Fatalf("missed-window alerts %v", got)
		}

		// epoch 6 is funded but has no eligible usage: it does not allocate
		f.chain.emission[6] = 1_000
		f.chain.head = f.chain.end(6) + 10
		requireLedgerV2Outcome(t, f.run(StLedgerV2StepEpoch, 6, 0, 0), model.StPublishStatusSkipped, false, ErrStLedgerV2NoRoot.Error())
		f.chain.head = f.chain.end(6) + f.chain.window + 1
		sync(7)
		if got := testutil.ToFloat64(stLedgerV2MissedCommitWindows) - missed; got != 2 {
			t.Fatalf("an epoch that does not allocate counted %v, want 2 in all", got)
		}

		// epoch 7 allocates and commits: its confirmed commit covers it, whether
		// the mirror has applied the commit or not, and so does a later skip of
		// its step that says the root is already committed
		f.chain.emission[7] = 2_000
		f.builder.earners[7] = [][32]byte{a}
		f.chain.head = f.chain.end(7) + 10
		requireLedgerV2Outcome(t, f.run(StLedgerV2StepEpoch, 7, 0, 0), model.StPublishStatusConfirmed, false, "")
		*f.alerts = nil
		f.chain.head = f.chain.end(7) + f.chain.window + 1
		sync(8)
		stLedgerV2Alerted.Clear()
		stLedgerV2Conclude(f.ctx, f.cfg, 7, model.StPublishKindV2Commit, model.StPublishStatusSkipped, "a root for epoch %d is already committed", 7)
		sync(8)
		if got := windowAlerts(); len(got) != 0 {
			t.Fatalf("a covered epoch alerted: %v", got)
		}
		if got := testutil.ToFloat64(stLedgerV2MissedCommitWindows) - missed; got != 2 {
			t.Fatalf("a covered epoch counted: %v", got)
		}
	})
}

// The skips that leave an epoch covered, as the epoch step words them, and the
// ones that leave it with no root.
func TestStLedgerV2SkipCovered(t *testing.T) {
	row := func(reason string) *model.StPublish {
		return &model.StPublish{Kind: model.StPublishKindV2Commit, Status: model.StPublishStatusSkipped, Error: &reason}
	}
	for reason, want := range map[string]bool{
		"a root for epoch 12 is already committed":            true,
		"epoch 3 is not a v2 epoch of pool 1":                 true,
		"the total 0 does not exceed the finalized total 0":   false,
		"the total 10 does not exceed the finalized total 10": false,
		ErrStLedgerV2NoRoot.Error() + ": epoch 12":            false,
		"": false,
	} {
		if got := stLedgerV2SkipCovered(row(reason)); got != want {
			t.Errorf("%q: covered %t, want %t", reason, got, want)
		}
	}
	if stLedgerV2SkipCovered(nil) || stLedgerV2SkipCovered(&model.StPublish{}) {
		t.Fatal("no row covers")
	}
}
