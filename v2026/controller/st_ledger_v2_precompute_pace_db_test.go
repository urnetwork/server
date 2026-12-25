package controller

// st_ledger_v2_precompute_pace_db_test.go — the usage precompute yields to a
// struggling Main (st_ledger_v2_epoch_read.go, PrecomputeSlowSlice): a slice
// whose read takes over the limit stops the precompute after it, its totals
// saved, and the chain reads again after PrecomputeSlowDelay from where it
// stopped. A root's build never pauses.

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// On 2026-11-30 14:49-15:04Z Main ran 3 to 10 times slower (six concurrent
// autovacuums). A precompute slice read that slowly pauses the precompute for
// PrecomputeSlowDelay; the next attempt reads only the slices after the pause,
// and the build reads the epoch it left whole, slow slices and all.
func TestStLedgerV2PrecomputePausesWhileMainIsSlow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2BuildFixture(t)
		input := ledgerV2TwoEpochsOfUsage(f)
		reference := ledgerV2OneSnapshotBuild(t, f, input)
		withLedgerV2EpochReadSettings(t, &StLedgerV2EpochReadSettings{ReadSliceSpan: 5 * time.Minute, ReadSliceAttempts: 1,
			PrecomputeLag: 5 * time.Minute, PrecomputeBatch: 10 * time.Minute, PrecomputeRunTime: time.Hour, PrecomputeEndedEpochs: 2, PrecomputeIdleDelay: time.Hour,
			PrecomputeSlowSlice: 500 * time.Millisecond, PrecomputeSlowDelay: 15 * time.Minute})
		v2 := newFakeLedgerV2Chain(&[]string{})
		v2.firstEpoch, v2.epochBlocks, v2.window = 1, 100, 120
		SetStLedgerV2Client(v2)
		resetLedgerV2Caches()
		t.Cleanup(func() {
			SetStLedgerV2Client(nil)
			resetLedgerV2Caches()
		})
		now := ledgerV2BuildTime(290)
		previousNow := stLedgerV2EpochReadNow
		stLedgerV2EpochReadNow = func() time.Time { return now }
		t.Cleanup(func() { stLedgerV2EpochReadNow = previousNow })
		*f.chain.state = StEpochState{Epoch: 2, EpochStartBlock: 200, TEpochBlocks: 100, HeadBlock: 290, HeadBlockTime: now}
		one := ledgerV2BuildAuthority(1)
		// Main is slow for epoch 1's second slice
		slow := map[time.Time]bool{one.StartTime.Add(5 * time.Minute): true}
		read := []time.Time{}
		t.Cleanup(model.Testing_SetStEpochUsageWindowHook(func(epoch uint64, windowStart time.Time, windowEnd time.Time) error {
			if slow[windowStart] {
				time.Sleep(time.Second)
			}
			read = append(read, windowStart)
			return nil
		}))

		pauses := testutil.ToFloat64(stLedgerV2PrecomputePauses.WithLabelValues("ended"))
		outcome := stLedgerV2RunPrecompute(f.ctx, f.cfg, f.chain, v2, 1)
		if outcome.Status != model.StPublishStatusSkipped || !outcome.Retry || !strings.Contains(outcome.Reason, "paused") ||
			outcome.RetryAt.Before(server.NowUtc().Add(14*time.Minute)) || outcome.RetryAt.After(server.NowUtc().Add(16*time.Minute)) {
			t.Fatalf("the precompute over a slow slice: %+v", outcome)
		}
		if len(read) != 2 || testutil.ToFloat64(stLedgerV2PrecomputePauses.WithLabelValues("ended")) != pauses+1 {
			t.Fatalf("paused after slices %v, pauses counted %v", read, testutil.ToFloat64(stLedgerV2PrecomputePauses.WithLabelValues("ended"))-pauses)
		}

		// Main is well again: the chain reads the rest of the epoch
		slow, read = map[time.Time]bool{}, nil
		outcome = stLedgerV2RunPrecompute(f.ctx, f.cfg, f.chain, v2, 1)
		if outcome.Status != model.StPublishStatusConfirmed || len(read) != 2 || !read[0].Equal(one.StartTime.Add(10*time.Minute)) {
			t.Fatalf("the precompute after the pause: %+v, slices %v", outcome, read)
		}

		// the build never pauses: epoch 2's every slice is slow, and it reads them all
		two := ledgerV2BuildAuthority(2)
		for at := two.StartTime; at.Before(two.EndTime); at = at.Add(5 * time.Minute) {
			slow[at] = true
		}
		now = ledgerV2BuildTime(305)
		*f.chain.state = StEpochState{Epoch: 3, EpochStartBlock: 300, TEpochBlocks: 100, HeadBlock: 305, HeadBlockTime: now}
		build, err := stLedgerV2Builder{}.Build(f.ctx, input())
		if err != nil {
			t.Fatal(err)
		}
		if !ledgerV2SameBuild(build, reference) {
			t.Fatal("the build after a paused precompute differs from the build in one snapshot")
		}
	})
}
