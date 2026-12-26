package controller

// st_ledger_v2_epoch_read_db_test.go — a root's build reads its epochs' usage
// in checkpointed slices, ahead in the precompute and resumed after a cut
// attempt (st_ledger_v2_epoch_read.go), with the real database, builder and
// object store, on a step clock of the test's own.
//
// The defect (settlement v2, 2026-11-27): epoch 7's build read the epoch in one
// snapshot once its commit window opened. The read ran past the epoch step's
// two-hour bound twice, each attempt starting again from nothing, and the
// four-hour window closed with no root. The next root also pays epoch 7, so
// it reads two epochs in one window.

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The test's step clock. A usage statement costs the close time it reads,
// times rate: the epoch's usage, read whole, costs its whole length. An
// attempt whose clock would pass its bound is cut there, as the step's time
// bound cuts the task.
type ledgerV2StepClock struct {
	now      time.Duration
	deadline time.Duration
	rate     int64
}

func (self *ledgerV2StepClock) charge(epoch uint64, windowStart time.Time, windowEnd time.Time) error {
	cost := time.Duration(int64(windowEnd.Sub(windowStart)) * self.rate)
	if self.deadline < self.now+cost {
		self.now = self.deadline
		return context.DeadlineExceeded
	}
	self.now += cost
	return nil
}

// mainnet's commit window: 1,200 blocks of 12 s
const ledgerV2TestCommitWindow = 4 * time.Hour

// the epoch step's retry delay (taskworker stLedgerV2StepRetryDelay)
const ledgerV2TestStepRetryDelay = time.Minute

// Runs the epoch step's build of input as the task layer runs its attempts
// inside the commit window: each bounded by bound on the clock, the next
// starting a minute after an attempt is cut. It returns the build and the
// attempts it took, or nil when the window closed first.
func runLedgerV2BuildInWindow(t testing.TB, f *ledgerV2BuildFixture, input func() *StLedgerV2BuildInput, clock *ledgerV2StepClock, bound time.Duration) (*StLedgerV2Build, int) {
	t.Helper()
	clock.now = 0
	for attempt := 1; clock.now < ledgerV2TestCommitWindow; attempt++ {
		clock.deadline = clock.now + bound
		build, err := stLedgerV2Builder{}.Build(f.ctx, input())
		if err == nil {
			if ledgerV2TestCommitWindow < clock.now {
				return nil, attempt
			}
			return build, attempt
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		clock.now += ledgerV2TestStepRetryDelay
	}
	return nil, 0
}

// Uses settings for the test's life.
func withLedgerV2EpochReadSettings(t testing.TB, settings *StLedgerV2EpochReadSettings) {
	t.Helper()
	previous := stLedgerV2EpochReadSettings
	stLedgerV2EpochReadSettings = func() *StLedgerV2EpochReadSettings { return settings }
	t.Cleanup(func() { stLedgerV2EpochReadSettings = previous })
}

// Epochs 1 and 2 of the builder fixture (20 minutes each), each with a
// contract every two minutes and one in its last microsecond.
func ledgerV2TwoEpochsOfUsage(f *ledgerV2BuildFixture) func() *StLedgerV2BuildInput {
	p := f.providers()
	for _, epoch := range []uint64{1, 2} {
		authority := ledgerV2BuildAuthority(epoch)
		for at := authority.StartTime; at.Before(authority.EndTime); at = at.Add(2 * time.Minute) {
			f.contract(at, ledgerV2BuildUsage{p.own, p.networks[0], 10}, ledgerV2BuildUsage{p.network, p.networks[1], 3})
		}
		f.contract(authority.EndTime.Add(-time.Microsecond), ledgerV2BuildUsage{p.delegated, p.networks[2], 7})
	}
	return func() *StLedgerV2BuildInput {
		return &StLedgerV2BuildInput{NoId: 1, Epoch: 2, Epochs: []*StLedgerV2CoveredEpoch{ledgerV2Covered(1, 1_000_000, nil), ledgerV2Covered(2, 1_000_000, nil)}}
	}
}

// The root's build as it read before this fix: each epoch in one snapshot.
func ledgerV2OneSnapshotBuild(t testing.TB, f *ledgerV2BuildFixture, input func() *StLedgerV2BuildInput) *StLedgerV2Build {
	t.Helper()
	previous := stLedgerV2EpochReadSettings
	stLedgerV2EpochReadSettings = func() *StLedgerV2EpochReadSettings { return &StLedgerV2EpochReadSettings{} }
	defer func() { stLedgerV2EpochReadSettings = previous }()
	build, err := stLedgerV2Builder{}.Build(f.ctx, input())
	if err != nil {
		t.Fatal(err)
	}
	return build
}

func ledgerV2SameBuild(a *StLedgerV2Build, b *StLedgerV2Build) bool {
	if !bytes.Equal(a.Header, b.Header) || len(a.Epochs) != len(b.Epochs) || !reflect.DeepEqual(a.Accounts, b.Accounts) {
		return false
	}
	for i := range a.Epochs {
		if !slices.Equal(a.Epochs[i].ProviderChunks, b.Epochs[i].ProviderChunks) {
			return false
		}
	}
	return true
}

// A root covers two epochs whose usage reads take 80 minutes each on the
// step's clock, so both together outlast one attempt's bound, under the
// incident's two-hour bound and under this release's 80 minutes. Before this
// fix every attempt read both epochs from the start, each was cut, and the
// commit window closed with no root (the 2026-11-27 miss). Now each attempt
// keeps its slices as checkpoints and the next resumes from them: the build
// finishes inside the window, and it is byte for byte the build that reads
// each epoch in one snapshot.
func TestStLedgerV2EpochBuildResumesInsideItsCommitWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2BuildFixture(t)
		input := ledgerV2TwoEpochsOfUsage(f)
		reference := ledgerV2OneSnapshotBuild(t, f, input)

		// five-minute slices, each read once: 20 minutes of the step's
		// clock a slice, 80 an epoch
		withLedgerV2EpochReadSettings(t, &StLedgerV2EpochReadSettings{ReadSliceSpan: 5 * time.Minute, ReadSliceAttempts: 1})
		// the window opens at epoch 2's end; nothing it reads closes later
		previousNow := stLedgerV2EpochReadNow
		stLedgerV2EpochReadNow = func() time.Time { return ledgerV2BuildAuthority(2).EndTime }
		t.Cleanup(func() { stLedgerV2EpochReadNow = previousNow })
		clock := &ledgerV2StepClock{rate: 4}
		t.Cleanup(model.Testing_SetStEpochUsageWindowHook(clock.charge))
		for _, bound := range []time.Duration{2 * time.Hour, 80 * time.Minute} {
			// checkpoints of this run only
			SetStLedgerV2ObjectStore(server.NewLocalBlobStore(t.TempDir(), "test"))
			build, attempts := runLedgerV2BuildInWindow(t, f, input, clock, bound)
			if build == nil {
				t.Fatalf("with a %s bound the commit window closed with no root after %d attempts", bound, attempts)
			}
			if attempts < 2 {
				t.Fatalf("with a %s bound the build fit one attempt: the test reads too little", bound)
			}
			if !ledgerV2SameBuild(build, reference) {
				t.Fatalf("with a %s bound the resumed build differs from the build in one snapshot", bound)
			}
		}
	})
}

// The precompute reads a root's epochs ahead: an ended epoch whose window
// closed with no root, through its end, and the running epoch to its last
// slice a lag past, a batch at a time. While the next window is open it leaves
// the ended epochs to the build, which then reads only the running epoch's
// slices since, to the build in one snapshot.
func TestStLedgerV2PrecomputeLeavesTheBuildTheLastSlices(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2BuildFixture(t)
		input := ledgerV2TwoEpochsOfUsage(f)
		reference := ledgerV2OneSnapshotBuild(t, f, input)

		withLedgerV2EpochReadSettings(t, &StLedgerV2EpochReadSettings{ReadSliceSpan: 5 * time.Minute, ReadSliceAttempts: 1,
			PrecomputeLag: 5 * time.Minute, PrecomputeBatch: 10 * time.Minute, PrecomputeRunTime: time.Hour, PrecomputeEndedEpochs: 2, PrecomputeIdleDelay: time.Hour})
		// the pool, registered from epoch 1; with 100-block epochs and a
		// 120-block window, epoch 1's window closes at block 220 and epoch
		// 2's at block 320
		v2 := newFakeLedgerV2Chain(&[]string{})
		v2.firstEpoch, v2.epochBlocks, v2.window = 1, 100, 120
		SetStLedgerV2Client(v2)
		resetLedgerV2Caches()
		t.Cleanup(func() {
			SetStLedgerV2Client(nil)
			resetLedgerV2Caches()
		})
		var now time.Time
		previousNow := stLedgerV2EpochReadNow
		stLedgerV2EpochReadNow = func() time.Time { return now }
		t.Cleanup(func() { stLedgerV2EpochReadNow = previousNow })
		starts := []time.Time{}
		t.Cleanup(model.Testing_SetStEpochUsageSliceHook(func(sliceStart time.Time, attempt int, read bool) error {
			if !read {
				starts = append(starts, sliceStart)
			}
			return nil
		}))
		at := func(epoch uint64, head uint64) {
			now = ledgerV2BuildTime(head)
			*f.chain.state = StEpochState{Epoch: epoch, EpochStartBlock: 100 * epoch, TEpochBlocks: 100, HeadBlock: head, HeadBlockTime: now}
		}
		precompute := func() map[uint64]*StPublishOutcome {
			steps, err := StLedgerV2PrecomputeSync(f.ctx, f.chain.state)
			if err != nil {
				t.Fatal(err)
			}
			outcomes := map[uint64]*StPublishOutcome{}
			for _, step := range steps {
				if step.Kind != StLedgerV2UsageStepPrecompute {
					t.Fatalf("step %+v", step)
				}
				outcomes[step.Epoch] = stLedgerV2RunPrecompute(f.ctx, f.cfg, f.chain, v2, step.Epoch)
			}
			return outcomes
		}
		two := ledgerV2BuildAuthority(2)

		// 18 minutes into epoch 2, after epoch 1's window closed with no root
		at(2, 290)
		outcomes := precompute()
		if len(outcomes) != 2 || outcomes[1] == nil || outcomes[2] == nil {
			t.Fatalf("precompute steps %v", outcomes)
		}
		// read whole, its chain stays pending, looking again in an hour
		if outcome := outcomes[1]; outcome.Status != model.StPublishStatusConfirmed || !outcome.Retry || !outcome.RetryAt.After(server.NowUtc().Add(50*time.Minute)) {
			t.Fatalf("epoch 1 precompute %+v", outcome)
		}
		// epoch 2 to the last slice 5 minutes past: 10 minutes of it
		if outcome := outcomes[2]; !outcome.Retry || outcome.Status != model.StPublishStatusSkipped {
			t.Fatalf("epoch 2 precompute %+v", outcome)
		}
		if len(starts) != 6 || !starts[4].Equal(two.StartTime) || !starts[5].Equal(two.StartTime.Add(5*time.Minute)) {
			t.Fatalf("precompute slices %v", starts)
		}
		// a minute later nothing new is due: each chain waits, and reads nothing
		starts = nil
		at(2, 295)
		if outcomes := precompute(); !outcomes[1].Retry || !outcomes[2].Retry || len(starts) != 0 {
			t.Fatalf("the precompute again %+v %+v, slices %v", outcomes[1], outcomes[2], starts)
		}

		// epoch 2 has ended and its commit window is open: the precompute
		// reads only epoch 3, and the build reads epoch 2's last two slices
		at(3, 301)
		starts = nil
		if outcomes := precompute(); len(outcomes) != 1 || outcomes[3] == nil {
			t.Fatalf("precompute steps in the window %v", outcomes)
		}
		starts = nil
		build, err := stLedgerV2Builder{}.Build(f.ctx, input())
		if err != nil {
			t.Fatal(err)
		}
		if want := []time.Time{two.StartTime.Add(10 * time.Minute), two.StartTime.Add(15 * time.Minute)}; !slices.EqualFunc(starts, want, time.Time.Equal) {
			t.Fatalf("the build read slices %v, want %v", starts, want)
		}
		if !ledgerV2SameBuild(build, reference) {
			t.Fatal("the build after the precompute differs from the build in one snapshot")
		}
	})
}

// A rebuild request (StLedgerV2RebuildEpoch) reads its epoch again from v1's
// inputs, never resuming what the first build saved: a contract written into
// the window after the first build (a test's write only) is in the rebuilt
// rows. Without the request, a second read of the same window resumes the
// checkpoint and reads no slice.
func TestStLedgerV2RebuildReadsTheEpochAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2BuildFixture(t)
		chain := newFakeLedgerV2Chain(&[]string{})
		SetStLedgerV2Client(chain)
		t.Cleanup(func() { SetStLedgerV2Client(nil) })
		withLedgerV2EpochReadSettings(t, &StLedgerV2EpochReadSettings{ReadSliceSpan: 5 * time.Minute, ReadSliceAttempts: 1})
		previousNow := stLedgerV2EpochReadNow
		stLedgerV2EpochReadNow = func() time.Time { return ledgerV2BuildAuthority(3).EndTime }
		t.Cleanup(func() { stLedgerV2EpochReadNow = previousNow })
		slicesRead := 0
		t.Cleanup(model.Testing_SetStEpochUsageSliceHook(func(sliceStart time.Time, attempt int, read bool) error {
			if !read {
				slicesRead++
			}
			return nil
		}))
		p := f.providers()
		one := ledgerV2BuildAuthority(1)
		f.contract(one.StartTime, ledgerV2BuildUsage{p.own, p.networks[0], 100})
		input := func(funding uint64) *StLedgerV2BuildInput {
			return &StLedgerV2BuildInput{NoId: 1, Epoch: 1, Epochs: []*StLedgerV2CoveredEpoch{ledgerV2Covered(1, funding, nil)}}
		}
		build, err := stLedgerV2Builder{}.Build(f.ctx, input(10))
		if err != nil || slicesRead != 4 {
			t.Fatalf("the first build: %v, %d slices", err, slicesRead)
		}
		f.publish(input(10), build, 0)

		f.contract(one.StartTime.Add(time.Second), ledgerV2BuildUsage{p.network, p.networks[1], 300})
		slicesRead = 0
		if _, err := (stLedgerV2Builder{}).Build(f.ctx, input(8)); err != nil || slicesRead != 0 {
			t.Fatalf("a second read without a request: %v, %d slices", err, slicesRead)
		}
		if err := StLedgerV2RebuildEpoch(f.ctx, 1, "rebuilder@example"); err != nil {
			t.Fatal(err)
		}
		slicesRead = 0
		rebuilt, err := stLedgerV2Builder{}.Build(f.ctx, input(8))
		if err != nil || slicesRead != 4 {
			t.Fatalf("the rebuild: %v, %d slices", err, slicesRead)
		}
		if !reflect.DeepEqual(rebuilt.Accounts, ledgerV2SortedAccounts(ledgerV2Account(p.ownKey, 2), ledgerV2Account(p.networkKey, 6))) {
			t.Fatalf("rebuilt accounts %v", rebuilt.Accounts)
		}
	})
}
