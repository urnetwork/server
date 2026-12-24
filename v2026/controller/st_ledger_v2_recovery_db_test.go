package controller

// st_ledger_v2_recovery_db_test.go — a root's recovery components
// (st_ledger_v2_recovery.go) with the real database, builder and object
// store: the plan follows the pool's mirrored SurplusAssigned events as the
// validator's does, the source epoch's rows are recorded once and every later
// build reads them, the precompute records them ahead of the window, and the
// window's build of epochs 7 and 8 with epoch 3's recovery fits the commit
// window, ahead or cold.

import (
	"bytes"
	"context"
	"errors"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/urfoundation/sn/v2026/ledger"
	"github.com/urfoundation/sn/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The input of the root of epoch 8 with the covered epochs' recorded rows, as
// the driver reads it once they are recorded.
func (self *ledgerV2RecoveryFixture) recordedRootOfEpoch8() *StLedgerV2BuildInput {
	input := self.rootOfEpoch8()
	records := model.GetStLedgerV2EpochRows(self.ctx, self.cfg.DeploymentKey(), self.cfg.NoId, 7, 8)
	for _, covered := range input.Epochs {
		covered.Rows = records[covered.Epoch]
		if covered.Rows == nil {
			self.t.Fatalf("epoch %d has no recorded rows", covered.Epoch)
		}
	}
	return input
}

func ledgerV2RefStrings(refs []ledger.Ref) []string {
	out := make([]string, len(refs))
	for i, ref := range refs {
		out[i] = ref.String()
	}
	return out
}

// The first build records epoch 3's rows with the root it publishes, and
// retains epoch 3's wallets as v1 retains them. Every later build reads the
// record: after epoch 3's usage changes (a test's write only), the root is
// byte for byte the same and publishes no source chunk again; so is the
// finalized root's record, which reads recorded rows only. Different rows
// for epoch 3 are refused, and a build that may read recorded rows only
// refuses when there are none.
func TestStLedgerV2RecoveryRowsAreRecordedOnceAndReused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2RecoveryFixture(t)
		f.assign(1, 8, ledgerV2RecoverySurplus, 9_640_000, 0)
		f.snapshot(8, 9_650_500)
		input := f.rootOfEpoch8()
		build, err := stLedgerV2Builder{}.Build(f.ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		if len(build.Recoveries) != 1 || build.Recoveries[0].Epoch != 3 {
			t.Fatalf("the build's new source rows %+v", build.Recoveries)
		}
		if record, err := stLedgerV2ReadRecoveryRecord(f.ctx, f.cfg, 3); err != nil || record != nil {
			t.Fatalf("epoch 3 recorded before the publish: %+v %v", record, err)
		}
		root := f.publish(input, build, 0)
		sourceChunks := ledgerV2RefStrings(f.header(root).Epochs[1].Recovery[0].Providers)
		record, err := stLedgerV2ReadRecoveryRecord(f.ctx, f.cfg, 3)
		if err != nil || record == nil || !slices.Equal(record.ProviderChunks, sourceChunks) || !slices.Equal(build.Recoveries[0].ProviderChunks, sourceChunks) {
			t.Fatalf("epoch 3's record %+v (%v), the header lists %v", record, err, sourceChunks)
		}
		if modes, want := f.resolutionModes(3), map[server.Id]string{f.p.own: protocol.EarningWalletModeProvider, f.p.network: protocol.EarningWalletModeNetwork, f.p.delegated: protocol.EarningWalletModeHotkey, f.p.head: protocol.EarningWalletModeProvider}; !reflect.DeepEqual(modes, want) {
			t.Fatalf("epoch 3's retained wallets %v, want %v", modes, want)
		}
		// the record is kept for good: no checkpoint rule reaches it
		if store, err := stLedgerV2Store(); err != nil || strings.HasPrefix(stLedgerV2RecoveryRecordKey(store, f.cfg, 3), path.Join(store.Prefix(), "st", "v2", "usage-checkpoint")+"/") {
			t.Fatalf("epoch 3's record lies under the checkpoints' retention (%v)", err)
		}
		// the record is apart from the covered epochs' rows
		if rows := model.GetStLedgerV2EpochRows(f.ctx, f.cfg.DeploymentKey(), f.cfg.NoId, 1, 6); len(rows) != 0 {
			t.Fatalf("epoch rows recorded below the covered epochs: %v", rows)
		}

		f.contract(ledgerV2BuildAuthority(3).StartTime.Add(2*time.Minute), ledgerV2BuildUsage{f.p.shared, f.p.networks[4], 1_000})
		for _, recordedOnly := range []bool{false, true} {
			again := f.recordedRootOfEpoch8()
			again.RecordedRowsOnly = recordedOnly
			rebuilt, err := stLedgerV2Builder{}.Build(f.ctx, again)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(rebuilt.Header, build.Header) || len(rebuilt.Recoveries) != 0 || !reflect.DeepEqual(rebuilt.Accounts, build.Accounts) {
				t.Fatalf("recorded rows only %t: the rebuilt root differs", recordedOnly)
			}
			for _, chunk := range rebuilt.Chunks {
				if slices.Contains(sourceChunks, ledger.RefOf(chunk).String()) {
					t.Fatalf("recorded rows only %t: the rebuild publishes a source chunk again", recordedOnly)
				}
			}
		}

		if err := stLedgerV2WriteRecoveryRecord(f.ctx, f.cfg, 3, []string{"sha256:" + strings.Repeat("00", 32)}); !errors.Is(err, ErrStLedgerV2RecoveryRowsFixed) {
			t.Fatalf("different rows for epoch 3: %v", err)
		}
		if err := stLedgerV2WriteRecoveryRecord(f.ctx, f.cfg, 3, sourceChunks); err != nil {
			t.Fatalf("the same rows for epoch 3: %v", err)
		}

		SetStLedgerV2ObjectStore(server.NewLocalBlobStore(t.TempDir(), "test"))
		fresh := f.rootOfEpoch8()
		fresh.RecordedRowsOnly = true
		if _, err := (stLedgerV2Builder{}).Build(f.ctx, fresh); !errors.Is(err, ErrStLedgerV2RecoveryRowsUnrecorded) {
			t.Fatalf("a recorded-rows-only build without a record: %v", err)
		}
	})
}

// The surplus assigned to an epoch is final once the epoch's funding
// snapshot is mirrored: until then the build waits, and is retried.
func TestStLedgerV2RecoveryWaitsForTheMirroredFundingSnapshot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2RecoveryFixture(t)
		f.assign(1, 8, ledgerV2RecoverySurplus, 9_640_000, 0)
		if _, err := (stLedgerV2Builder{}).Build(f.ctx, f.rootOfEpoch8()); err == nil || !strings.Contains(err.Error(), "funding snapshot is not mirrored") {
			t.Fatalf("a build before epoch 8's snapshot is mirrored: %v", err)
		}
		f.snapshot(8, 9_650_500)
		build, err := stLedgerV2Builder{}.Build(f.ctx, f.rootOfEpoch8())
		if err != nil || len(build.Recoveries) != 1 {
			t.Fatalf("the build once the snapshot is mirrored: %v", err)
		}
	})
}

// The plan is ledger.PlanRecovery over the pool's own assignments from the
// schedule's first block, as the validator's: another pool's, one before
// that block and one past the schedule's last epoch place nothing. Without
// an assignment through epoch 8 nothing is placed, and the validator, which
// then calls for no recovery, approves a root without one. A short
// assignment places what it holds, and the rest places the remainder.
func TestStLedgerV2RecoveryPlanFollowsThePoolsAssignments(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2RecoveryFixture(t)
		f.snapshot(8, 9_650_500)
		plan := func(want map[uint64]uint256.Int) map[uint64][]ledger.Recovery {
			t.Helper()
			got, err := stLedgerV2RecoveryPlan(f.ctx, f.cfg, 7, 6, 8)
			if err != nil {
				t.Fatal(err)
			}
			if validator := ledger.PlanRecovery(f.schedule, want, 7, 6, 8); !reflect.DeepEqual(got, validator) {
				t.Fatalf("the builder plans %+v, the validator %+v", got, validator)
			}
			return got
		}
		if got := plan(map[uint64]uint256.Int{}); got != nil {
			t.Fatalf("a plan without assignments: %+v", got)
		}
		input := f.rootOfEpoch8()
		build, err := stLedgerV2Builder{}.Build(f.ctx, input)
		if err != nil || len(build.Recoveries) != 0 {
			t.Fatalf("a root without assignments: %v, %+v", err, build.Recoveries)
		}
		root := f.publish(input, build, 0)
		if result := f.auditRecovering(input, root, nil); result.Check != ledger.CheckNone || result.Action() != ledger.ActionApprove {
			t.Fatalf("the validator refuses a root without assignments: %s: %v", result.Check, result.Err)
		}

		f.assign(2, 8, ledgerV2RecoverySurplus, 9_640_000, 0)
		f.assign(1, 8, ledgerV2RecoverySurplus, 9_000_000, 0)
		f.assign(1, 9, ledgerV2RecoverySurplus, 9_700_000, 0)
		surplus, err := stLedgerV2SurplusAssigned(f.ctx, f.cfg, f.schedule)
		nine := surplus[9]
		if err != nil || len(surplus) != 1 || nine.Uint64() != ledgerV2RecoverySurplus {
			t.Fatalf("pool 1's surplus from block %d: %v %v", f.schedule.FromBlock, surplus, err)
		}
		if got := plan(map[uint64]uint256.Int{9: *uint256.NewInt(ledgerV2RecoverySurplus)}); got != nil {
			t.Fatalf("a plan with assignments elsewhere: %+v", got)
		}
		f.assign(1, 8, 1_000_000_000_000, 9_641_000, 0)
		if got := plan(map[uint64]uint256.Int{8: *uint256.NewInt(1_000_000_000_000), 9: *uint256.NewInt(ledgerV2RecoverySurplus)}); !reflect.DeepEqual(got, map[uint64][]ledger.Recovery{8: {{Epoch: 3, Amount: 1_000_000_000_000}}}) {
			t.Fatalf("a short assignment's plan: %+v", got)
		}
		f.assign(1, 8, 4_000_000_000_000, 9_641_000, 1)
		if got := plan(map[uint64]uint256.Int{8: *uint256.NewInt(5_000_000_000_000), 9: *uint256.NewInt(ledgerV2RecoverySurplus)}); !reflect.DeepEqual(got, map[uint64][]ledger.Recovery{8: {{Epoch: 3, Amount: ledgerV2RecoveryAmount}}}) {
			t.Fatalf("two assignments' plan: %+v", got)
		}
	})
}

// An operator top-up (sn STSettlement2TopUp.topUp) is mirrored as an
// OperatorTopUp beside vault2's SurplusAssigned of the same amount. It is the
// operator's own alpha, ordinary funding: the plan places the recovery only
// in the owner's assignments, as the validator's does (ledger.RecoverySurplus),
// and a top-up above its epoch's assigned surplus stops the build.
func TestStLedgerV2RecoveryPlanKeepsOperatorTopUpsOrdinary(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2RecoveryFixture(t)
		f.snapshot(8, 9_650_500)
		plan := func(want map[uint64]uint256.Int) map[uint64][]ledger.Recovery {
			t.Helper()
			got, err := stLedgerV2RecoveryPlan(f.ctx, f.cfg, 7, 6, 8)
			if err != nil {
				t.Fatal(err)
			}
			if validator := ledger.PlanRecovery(f.schedule, want, 7, 6, 8); !reflect.DeepEqual(got, validator) {
				t.Fatalf("the builder plans %+v, the validator %+v", got, validator)
			}
			return got
		}
		// A top-up of epoch 7 alone places nothing, however large.
		f.assign(1, 7, ledgerV2RecoverySurplus, 9_620_000, 1)
		f.topUp(1, 7, ledgerV2RecoverySurplus, 9_620_000, 2)
		if got := plan(map[uint64]uint256.Int{}); got != nil {
			t.Fatalf("a plan with a top-up only: %+v", got)
		}
		// The owner's assignment to epoch 8 places it there, past the earlier
		// top-up that would otherwise have taken it.
		f.assign(1, 8, ledgerV2RecoverySurplus, 9_641_000, 0)
		if got := plan(map[uint64]uint256.Int{8: *uint256.NewInt(ledgerV2RecoverySurplus)}); !reflect.DeepEqual(got, map[uint64][]ledger.Recovery{8: {{Epoch: 3, Amount: ledgerV2RecoveryAmount}}}) {
			t.Fatalf("the plan beside a top-up: %+v", got)
		}
		surplus, err := stLedgerV2RecoverySurplus(f.ctx, f.cfg, f.schedule)
		eight := surplus[8]
		if err != nil || len(surplus) != 1 || eight.Uint64() != ledgerV2RecoverySurplus {
			t.Fatalf("the recovery surplus %v: %v", surplus, err)
		}
		// Another pool's top-up is not this pool's.
		f.topUp(2, 8, 1, 9_642_000, 0)
		if _, err := stLedgerV2RecoveryPlan(f.ctx, f.cfg, 7, 6, 8); err != nil {
			t.Fatalf("another pool's top-up: %v", err)
		}
		// A top-up above what vault2 assigned to its epoch is a broken mirror.
		f.topUp(1, 8, ledgerV2RecoverySurplus+1, 9_643_000, 0)
		if _, err := stLedgerV2RecoveryPlan(f.ctx, f.cfg, 7, 6, 8); !errors.Is(err, ledger.ErrRecoveryTopUp) {
			t.Fatalf("top-ups above the assigned surplus: %v", err)
		}
	})
}

// The test's step clock for the recovery build: a slice read costs its close
// time times num/den, which makes one of the fixture's 20-minute epochs cost
// 48 minutes, about what a 7-day epoch's hour slices cost on Main (15 to 20 s
// each, StLedgerV2EpochReadSettings). It records which epochs are read.
type ledgerV2RecoveryStepClock struct {
	now      time.Duration
	deadline time.Duration
	num, den int64
	read     map[uint64]int
}

func (self *ledgerV2RecoveryStepClock) charge(epoch uint64, windowStart time.Time, windowEnd time.Time) error {
	cost := time.Duration(int64(windowEnd.Sub(windowStart)) * self.num / self.den)
	if self.deadline < self.now+cost {
		self.now = self.deadline
		return context.DeadlineExceeded
	}
	self.now += cost
	self.read[epoch]++
	return nil
}

// The usage of three epochs: a contract every two minutes through epochs 3, 7
// and 8.
func (self *ledgerV2RecoveryFixture) usageThrough378() {
	for _, epoch := range []uint64{3, 7, 8} {
		authority := ledgerV2BuildAuthority(epoch)
		for at := authority.StartTime.Add(30 * time.Second); at.Before(authority.EndTime); at = at.Add(2 * time.Minute) {
			self.contract(at, ledgerV2BuildUsage{self.p.own, self.p.networks[0], 10}, ledgerV2BuildUsage{self.p.network, self.p.networks[1], 3})
		}
	}
}

// Runs the epoch step's build of the root of epoch 8 as the task layer runs
// its attempts inside the four-hour commit window, each bounded by bound on
// the clock. It returns the build, the attempts and the clock at the end, or
// nil when the window closed first.
func (self *ledgerV2RecoveryFixture) buildInWindow(clock *ledgerV2RecoveryStepClock, bound time.Duration) (*StLedgerV2Build, int) {
	self.t.Helper()
	clock.now = 0
	for attempt := 1; clock.now < ledgerV2TestCommitWindow; attempt++ {
		clock.deadline = clock.now + bound
		build, err := stLedgerV2Builder{}.Build(self.ctx, self.rootOfEpoch8())
		if err == nil {
			if ledgerV2TestCommitWindow < clock.now {
				return nil, attempt
			}
			return build, attempt
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			self.t.Fatal(err)
		}
		clock.now += ledgerV2TestStepRetryDelay
	}
	return nil, 0
}

// The precompute records epoch 3's rows during epoch 8, once it has read the
// epoch to the end of its checkpoints, as it reads epoch 7 whole and epoch 8
// to its last batch; then it plans epoch 3 no more. When epoch 8's window
// opens, the root of epoch 8 over epochs 7 and 8 with epoch 3's recovery
// reads only epoch 8's last slices, nothing of epochs 3 and 7, in one
// attempt and within a fifth of the window. Cold, with nothing read ahead,
// the same root reads all three epochs, about two and a half hours on the
// step's clock, and still finishes inside the window, resumed across
// attempts of the epoch step's 80-minute bound, with an hour to spare. Both
// are the same root.
func TestStLedgerV2RecoveryRowsRecordedAheadAndTheBuildFitsItsWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2RecoveryFixture(t)
		f.usageThrough378()
		withLedgerV2EpochReadSettings(t, &StLedgerV2EpochReadSettings{ReadSliceSpan: 5 * time.Minute, ReadSliceAttempts: 1,
			PrecomputeLag: 5 * time.Minute, PrecomputeBatch: 10 * time.Minute, PrecomputeRunTime: time.Hour, PrecomputeEndedEpochs: 2, PrecomputeIdleDelay: time.Hour})
		// the pool from epoch 7, with 100-block epochs and a 50-block window
		v2 := newFakeLedgerV2Chain(&[]string{})
		v2.firstEpoch, v2.epochBlocks, v2.window = 7, 100, 50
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
		clock := &ledgerV2RecoveryStepClock{num: 12, den: 5, deadline: 1000 * time.Hour, read: map[uint64]int{}}
		t.Cleanup(model.Testing_SetStEpochUsageWindowHook(clock.charge))
		at := func(epoch uint64, head uint64) {
			now = ledgerV2BuildTime(head)
			*f.chain.state = StEpochState{Epoch: epoch, EpochStartBlock: 100 * epoch, TEpochBlocks: 100, HeadBlock: head, HeadBlockTime: now}
		}
		// each planned chain until it waits or ends
		precompute := func() map[uint64]*StPublishOutcome {
			t.Helper()
			steps, err := StLedgerV2PrecomputeSync(f.ctx, f.chain.state)
			if err != nil {
				t.Fatal(err)
			}
			outcomes := map[uint64]*StPublishOutcome{}
			for _, step := range steps {
				for range 5 {
					outcome := stLedgerV2RunPrecompute(f.ctx, f.cfg, f.chain, v2, step.Epoch)
					outcomes[step.Epoch] = outcome
					if !outcome.Retry || outcome.RetryAt.After(server.NowUtc().Add(time.Minute)) {
						break
					}
				}
			}
			return outcomes
		}

		// the owner's assignment lands during epoch 8, 16 minutes in
		f.assign(1, 8, ledgerV2RecoverySurplus, 9_640_000, 0)
		at(8, 880)
		outcomes := precompute()
		if len(outcomes) != 3 || outcomes[3] == nil || outcomes[7] == nil || outcomes[8] == nil {
			t.Fatalf("precompute steps %v", outcomes)
		}
		if outcome := outcomes[3]; outcome.Status != model.StPublishStatusConfirmed || outcome.Retry || !strings.Contains(outcome.Reason, "recorded") {
			t.Fatalf("epoch 3 precompute %+v", outcome)
		}
		record, err := stLedgerV2ReadRecoveryRecord(f.ctx, f.cfg, 3)
		if err != nil || record == nil || len(record.ProviderChunks) == 0 {
			t.Fatalf("epoch 3's record %+v %v", record, err)
		}
		if modes := f.resolutionModes(3); len(modes) == 0 {
			t.Fatal("epoch 3's wallets are not retained")
		}
		if outcomes := precompute(); outcomes[3] != nil {
			t.Fatalf("epoch 3 planned again once recorded: %+v", outcomes[3])
		}

		// epoch 8 has ended, its funding is snapshotted and its window is open
		at(9, 905)
		f.snapshot(8, 9_650_500)
		clock.read = map[uint64]int{}
		ahead, attempts := f.buildInWindow(clock, 80*time.Minute)
		t.Logf("read ahead: %d attempt, %s of the %s window, slices read by epoch %v", attempts, clock.now, ledgerV2TestCommitWindow, clock.read)
		if ahead == nil || attempts != 1 || ledgerV2TestCommitWindow/5 < clock.now {
			t.Fatalf("read ahead, the build took %d attempts and %s of the window", attempts, clock.now)
		}
		if clock.read[3] != 0 || clock.read[7] != 0 || clock.read[8] == 0 || 2 < clock.read[8] {
			t.Fatalf("read ahead, the build read slices %v", clock.read)
		}
		if len(ahead.Recoveries) != 0 {
			t.Fatalf("read ahead, the build built epoch 3's rows again: %+v", ahead.Recoveries)
		}

		// cold: no checkpoint, no record
		SetStLedgerV2ObjectStore(server.NewLocalBlobStore(t.TempDir(), "test"))
		clock.read = map[uint64]int{}
		cold, attempts := f.buildInWindow(clock, 80*time.Minute)
		t.Logf("cold: %d attempts, %s of the %s window, slices read by epoch %v", attempts, clock.now, ledgerV2TestCommitWindow, clock.read)
		if cold == nil || attempts < 2 || ledgerV2TestCommitWindow-time.Hour < clock.now {
			t.Fatalf("cold, the build took %d attempts and %s of the window", attempts, clock.now)
		}
		if clock.read[3] != 4 || clock.read[7] != 4 || clock.read[8] != 4 {
			t.Fatalf("cold, the build read slices %v", clock.read)
		}
		if !ledgerV2SameBuild(cold, ahead) {
			t.Fatal("the cold build differs from the build read ahead")
		}
	})
}

// With the object store reporting a missing key at the first read, as MinIO's
// GetObject does, the sync plans epoch 3's recovery precompute, ahead of
// epochs 7 and 8, while its rows are not recorded; the chain records them, and
// the next turn plans epoch 3 no more.
func TestStLedgerV2PrecomputeSyncPlansTheRecoveryBehindLazyNotFound(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2RecoveryFixture(t)
		withLedgerV2EpochReadSettings(t, &StLedgerV2EpochReadSettings{ReadSliceSpan: 5 * time.Minute, ReadSliceAttempts: 1,
			PrecomputeLag: 5 * time.Minute, PrecomputeBatch: 10 * time.Minute, PrecomputeRunTime: time.Hour, PrecomputeEndedEpochs: 2, PrecomputeIdleDelay: time.Hour})
		// the pool from epoch 7, with 100-block epochs and a 50-block window
		v2 := newFakeLedgerV2Chain(&[]string{})
		v2.firstEpoch, v2.epochBlocks, v2.window = 7, 100, 50
		SetStLedgerV2Client(v2)
		resetLedgerV2Caches()
		t.Cleanup(func() {
			SetStLedgerV2Client(nil)
			resetLedgerV2Caches()
		})
		store, err := stLedgerV2Store()
		if err != nil {
			t.Fatal(err)
		}
		SetStLedgerV2ObjectStore(&lazyReadBlobStore{BlobStore: store})
		// epoch 8, 80 blocks in, after the owner's assignment
		now := ledgerV2BuildTime(880)
		previousNow := stLedgerV2EpochReadNow
		stLedgerV2EpochReadNow = func() time.Time { return now }
		t.Cleanup(func() { stLedgerV2EpochReadNow = previousNow })
		*f.chain.state = StEpochState{Epoch: 8, EpochStartBlock: 800, TEpochBlocks: 100, HeadBlock: 880, HeadBlockTime: now}
		f.assign(1, 8, ledgerV2RecoverySurplus, 9_640_000, 0)

		planned := func() []uint64 {
			t.Helper()
			steps, err := StLedgerV2PrecomputeSync(f.ctx, f.chain.state)
			if err != nil {
				t.Fatalf("the precompute sync: %v", err)
			}
			epochs := []uint64{}
			for _, step := range steps {
				epochs = append(epochs, step.Epoch)
			}
			return epochs
		}
		if epochs := planned(); !slices.Equal(epochs, []uint64{3, 7, 8}) {
			t.Fatalf("the precompute sync planned epochs %v, want 3, 7 and 8", epochs)
		}
		var outcome *StPublishOutcome
		for range 5 {
			outcome = stLedgerV2RunPrecompute(f.ctx, f.cfg, f.chain, v2, 3)
			if !outcome.Retry || outcome.RetryAt.After(server.NowUtc().Add(time.Minute)) {
				break
			}
		}
		if outcome.Status != model.StPublishStatusConfirmed || outcome.Retry || !strings.Contains(outcome.Reason, "recorded") {
			t.Fatalf("epoch 3 precompute %+v", outcome)
		}
		if record, err := stLedgerV2ReadRecoveryRecord(f.ctx, f.cfg, 3); err != nil || record == nil || len(record.ProviderChunks) == 0 {
			t.Fatalf("epoch 3's record %+v: %v", record, err)
		}
		if epochs := planned(); slices.Contains(epochs, 3) {
			t.Fatalf("epoch 3 planned again once recorded: %v", epochs)
		}
	})
}
