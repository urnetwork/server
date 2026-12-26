package controller

// st_ledger_v2_checkpoint_loss_db_test.go — what the epoch usage reads do when
// their stored checkpoints are gone, damaged or cannot be read
// (st_ledger_v2_epoch_read.go, model/st_epoch_usage_checkpoint.go).
//
// The defect (found by reading, 2026-12-22): each of the three started the read
// from the epoch's start, with one Info line. On Main that read can outlast the
// commit window, and then the root is missed: with the newest checkpoint
// damaged or the store away, although the epoch's checkpoints were still
// stored; with all of them gone, unnoticed until the next batch, hours later.
//
// And two more (COREREVIEW, 2026-12-22): with its newest two checkpoints
// unreadable an epoch was not read at all, though older ones were stored; and a
// damaged one was never replaced, so a read ahead that paused after each slow
// slice read the same slice every time.

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The ledger object store with checkpoints that cannot be listed or got, as
// told; every other object is served.
type ledgerV2CheckpointOutage struct {
	server.BlobStore
	// the listings and gets that still fail; negative fails for ever
	failLists int
	failGets  int
	// the checkpoints that can never be got while the store answers
	bad map[string]bool
}

var errLedgerV2TestStoreAway = errors.New("the object store does not answer")

func (self *ledgerV2CheckpointOutage) List(ctx context.Context, keyPrefix string) ([]server.BlobObject, error) {
	if self.failLists != 0 && strings.Contains(keyPrefix, "/usage-checkpoint/") {
		self.failLists--
		return nil, errLedgerV2TestStoreAway
	}
	return self.BlobStore.List(ctx, keyPrefix)
}

func (self *ledgerV2CheckpointOutage) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if self.bad[key] {
		return nil, errLedgerV2TestStoreAway
	}
	if self.failGets != 0 && strings.Contains(key, "/usage-checkpoint/") {
		self.failGets--
		return nil, errLedgerV2TestStoreAway
	}
	return self.BlobStore.Get(ctx, key)
}

// Epoch 2 of the builder fixture, 20 minutes, read ahead in two-minute slices,
// six minutes at a time, a minute after they end; every slice is a checkpoint.
type ledgerV2CheckpointLoss struct {
	*ledgerV2BuildFixture
	input     func() *StLedgerV2BuildInput
	reference *StLedgerV2Build
	v2        *fakeLedgerV2Chain
	now       time.Time
	// the start of each slice read
	starts []time.Time
	// each alert's name and subject
	alerts []string
}

func newLedgerV2CheckpointLoss(t testing.TB) *ledgerV2CheckpointLoss {
	t.Helper()
	self := &ledgerV2CheckpointLoss{ledgerV2BuildFixture: newLedgerV2BuildFixture(t)}
	self.input = ledgerV2TwoEpochsOfUsage(self.ledgerV2BuildFixture)
	self.reference = ledgerV2OneSnapshotBuild(t, self.ledgerV2BuildFixture, self.input)
	withLedgerV2EpochReadSettings(t, &StLedgerV2EpochReadSettings{ReadSliceSpan: 2 * time.Minute, ReadSliceAttempts: 3, ReadSliceRetryDelay: time.Millisecond,
		PrecomputeLag: time.Minute, PrecomputeBatch: 6 * time.Minute, PrecomputeRunTime: time.Hour, PrecomputeEndedEpochs: 2, PrecomputeIdleDelay: time.Minute})
	// epoch 1's commit window is open through block 320, so its root's build
	// reads it and the precompute reads epoch 2 alone
	self.v2 = newFakeLedgerV2Chain(&[]string{})
	self.v2.firstEpoch, self.v2.epochBlocks, self.v2.window = 1, 100, 120
	SetStLedgerV2Client(self.v2)
	resetLedgerV2Caches()
	previousNow, previousSink := stLedgerV2EpochReadNow, stLedgerV2AlertSink
	stLedgerV2EpochReadNow = func() time.Time { return self.now }
	stLedgerV2AlertSink = func(name string, subject string, message string) { self.alerts = append(self.alerts, name+" "+subject) }
	stLedgerV2Alerted.Clear()
	t.Cleanup(func() {
		SetStLedgerV2Client(nil)
		resetLedgerV2Caches()
		stLedgerV2EpochReadNow, stLedgerV2AlertSink = previousNow, previousSink
		stLedgerV2Alerted.Clear()
	})
	t.Cleanup(model.Testing_SetStEpochUsageSliceHook(func(sliceStart time.Time, attempt int, read bool) error {
		if !read {
			self.starts = append(self.starts, sliceStart)
		}
		return nil
	}))
	return self
}

// Epoch 2's minutes read since the last call, by each slice's start.
func (self *ledgerV2CheckpointLoss) minutes() []int {
	start := ledgerV2BuildAuthority(2).StartTime
	minutes := []int{}
	for _, at := range self.starts {
		if !at.Before(start) {
			minutes = append(minutes, int(at.Sub(start)/time.Minute))
		}
	}
	self.starts = nil
	return minutes
}

// Runs the running epoch 2's precompute at a head block (12 s each).
func (self *ledgerV2CheckpointLoss) precompute(head uint64) *StPublishOutcome {
	self.now = ledgerV2BuildTime(head)
	*self.chain.state = StEpochState{Epoch: 2, EpochStartBlock: 200, TEpochBlocks: 100, HeadBlock: head, HeadBlockTime: self.now}
	return stLedgerV2RunPrecompute(self.ctx, self.cfg, self.chain, self.v2, 2)
}

// Runs the root's build in epoch 2's commit window.
func (self *ledgerV2CheckpointLoss) build() (*StLedgerV2Build, error) {
	self.now = ledgerV2BuildTime(305)
	*self.chain.state = StEpochState{Epoch: 3, EpochStartBlock: 300, TEpochBlocks: 100, HeadBlock: 305, HeadBlockTime: self.now}
	return stLedgerV2Builder{}.Build(self.ctx, self.input())
}

// The alerts for epoch 2 since the last call. Epoch 1 is never read ahead here,
// so its build reads it from its start.
func (self *ledgerV2CheckpointLoss) epochAlerts() []string {
	alerts := []string{}
	for _, alert := range self.alerts {
		if strings.HasSuffix(alert, " epoch 2") {
			alerts = append(alerts, alert)
		}
	}
	self.alerts = nil
	return alerts
}

// The precompute looks for its newest checkpoint at least every
// PrecomputeIdleDelay, not only once its next batch is due, so checkpoints that
// are gone are read again within that.
func TestStLedgerV2PrecomputeLooksForItsCheckpointBetweenBatches(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2CheckpointLoss(t)
		// eight minutes into the epoch its first six are read; the next batch
		// is due in five minutes, and the chain looks again in one
		outcome := f.precompute(240)
		if minutes := f.minutes(); !slices.Equal(minutes, []int{0, 2, 4}) || !outcome.Retry {
			t.Fatalf("the first batch read minutes %v: %+v", minutes, outcome)
		}
		if wait := time.Until(outcome.RetryAt); 2*time.Minute < wait {
			t.Fatalf("the chain looks for its checkpoint again in %s: %+v", wait, outcome)
		}
		outcome = f.precompute(245)
		if minutes := f.minutes(); len(minutes) != 0 || !outcome.Retry || !strings.Contains(outcome.Reason, "next look from") {
			t.Fatalf("with its checkpoint in place the look read minutes %v: %+v", minutes, outcome)
		}
		// gone before the next batch is due: the look reads them again
		SetStLedgerV2ObjectStore(server.NewLocalBlobStore(t.TempDir(), "test"))
		f.precompute(250)
		if minutes := f.minutes(); !slices.Equal(minutes, []int{0, 2, 4, 6}) {
			t.Fatalf("after the loss the look read minutes %v", minutes)
		}
	})
}

// An epoch read from its start again, because its checkpoints are gone, raises
// an alert that names it; its first read, which finds none, does not. The read
// ahead then leaves the build only the rest, to the build in one snapshot.
func TestStLedgerV2UsageReadFromTheStartRaisesAnAlert(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2CheckpointLoss(t)
		f.precompute(240)
		f.minutes()
		if alerts := f.epochAlerts(); len(alerts) != 0 {
			t.Fatalf("alerts %v for the epoch's first read", alerts)
		}
		SetStLedgerV2ObjectStore(server.NewLocalBlobStore(t.TempDir(), "test"))
		f.precompute(275)
		if minutes := f.minutes(); !slices.Equal(minutes, []int{0, 2, 4, 6, 8, 10, 12}) {
			t.Fatalf("after the loss minutes %v were read", minutes)
		}
		if alerts := f.epochAlerts(); !slices.Equal(alerts, []string{"v2_usage_read_from_start epoch 2"}) {
			t.Fatalf("alerts %v after every checkpoint was lost", alerts)
		}
		build, err := f.build()
		if err != nil || !ledgerV2SameBuild(build, f.reference) {
			t.Fatalf("the build after the loss differs from the build in one snapshot: %v", err)
		}
		if minutes := f.minutes(); !slices.Equal(minutes, []int{14, 16, 18}) {
			t.Fatalf("the build read minutes %v", minutes)
		}
	})
}

// A build whose newest checkpoints are damaged resumes from the newest intact
// one, to the build in one snapshot. Only with none left does it read the epoch
// from its start, and then it raises an alert.
func TestStLedgerV2DamagedCheckpointIsPassedOver(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2CheckpointLoss(t)
		store := server.NewLocalBlobStore(t.TempDir(), "test")
		SetStLedgerV2ObjectStore(store)
		f.precompute(240)
		f.precompute(275)
		if minutes := f.minutes(); !slices.Equal(minutes, []int{0, 2, 4, 6, 8, 10, 12}) {
			t.Fatalf("read ahead minutes %v", minutes)
		}
		// damages every checkpoint that ends after a minute of the epoch
		damaged := filepath.Join(t.TempDir(), "damaged")
		if err := os.WriteFile(damaged, []byte("not a checkpoint"), 0o600); err != nil {
			t.Fatal(err)
		}
		damage := func(after int) int {
			objects, err := store.List(f.ctx, store.Prefix()+"/st/v2/usage-checkpoint/2/")
			if err != nil {
				t.Fatal(err)
			}
			slices.SortFunc(objects, func(a, b server.BlobObject) int { return strings.Compare(a.Key, b.Key) })
			// one checkpoint every two minutes
			for _, object := range objects[min(after/2, len(objects)):] {
				if err := store.Put(f.ctx, object.Key, damaged, "application/octet-stream"); err != nil {
					t.Fatal(err)
				}
			}
			return len(objects)
		}
		if stored := damage(10); stored != 7 {
			t.Fatalf("%d checkpoints stored, want one for each slice", stored)
		}
		build, err := f.build()
		if err != nil || !ledgerV2SameBuild(build, f.reference) {
			t.Fatalf("the build past a damaged checkpoint differs from the build in one snapshot: %v", err)
		}
		if minutes := f.minutes(); !slices.Equal(minutes, []int{10, 12, 14, 16, 18}) {
			t.Fatalf("with the checkpoints after minute 10 damaged, the build read minutes %v", minutes)
		}
		if alerts := f.epochAlerts(); len(alerts) != 0 {
			t.Fatalf("alerts %v for a read that resumed", alerts)
		}

		damage(0)
		if build, err = f.build(); err != nil || !ledgerV2SameBuild(build, f.reference) {
			t.Fatalf("the build with no usable checkpoint differs from the build in one snapshot: %v", err)
		}
		if minutes := f.minutes(); len(minutes) != 10 || minutes[0] != 0 {
			t.Fatalf("with every checkpoint damaged, the build read minutes %v", minutes)
		}
		if alerts := f.epochAlerts(); !slices.Equal(alerts, []string{"v2_usage_read_from_start epoch 2"}) {
			t.Fatalf("alerts %v with every checkpoint damaged", alerts)
		}
	})
}

// A checkpoint store that cannot be read is never taken for an empty one: the
// build fails without reading the epoch, and its next attempt resumes. A
// failure or two in a row are only retried.
func TestStLedgerV2UnreadableCheckpointStoreIsNotAnEmptyOne(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2CheckpointLoss(t)
		store := server.NewLocalBlobStore(t.TempDir(), "test")
		SetStLedgerV2ObjectStore(store)
		f.precompute(240)
		f.precompute(275)
		f.minutes()

		for _, away := range []*ledgerV2CheckpointOutage{{BlobStore: store, failLists: -1}, {BlobStore: store, failGets: -1}} {
			SetStLedgerV2ObjectStore(away)
			if build, err := f.build(); build != nil || !errors.Is(err, errLedgerV2TestStoreAway) {
				t.Fatalf("the build with its store away (lists %d, gets %d): %v", away.failLists, away.failGets, err)
			}
			if minutes := f.minutes(); len(minutes) != 0 {
				t.Fatalf("with the store away (lists %d, gets %d) the build read minutes %v", away.failLists, away.failGets, minutes)
			}
		}
		if alerts := f.epochAlerts(); len(alerts) != 0 {
			t.Fatalf("alerts %v for reads that did not start", alerts)
		}

		// the store answers again after two failures of each
		SetStLedgerV2ObjectStore(&ledgerV2CheckpointOutage{BlobStore: store, failLists: 2, failGets: 2})
		build, err := f.build()
		if err != nil || !ledgerV2SameBuild(build, f.reference) {
			t.Fatalf("the build once the store answers differs from the build in one snapshot: %v", err)
		}
		if minutes := f.minutes(); !slices.Equal(minutes, []int{14, 16, 18}) {
			t.Fatalf("once the store answers the build read minutes %v", minutes)
		}
	})
}

// Epoch 2's stored checkpoints, oldest first.
func (self *ledgerV2CheckpointLoss) stored(store server.BlobStore) []string {
	self.t.Helper()
	objects, err := store.List(self.ctx, store.Prefix()+"/st/v2/usage-checkpoint/2/")
	if err != nil {
		self.t.Fatal(err)
	}
	keys := []string{}
	for _, object := range objects {
		keys = append(keys, object.Key)
	}
	slices.Sort(keys)
	return keys
}

func (self *ledgerV2CheckpointLoss) copyObject(from server.BlobStore, to server.BlobStore, key string) {
	self.t.Helper()
	object, err := from.Get(self.ctx, key)
	if err != nil {
		self.t.Fatal(err)
	}
	defer object.Close()
	data, err := io.ReadAll(object)
	if err != nil {
		self.t.Fatal(err)
	}
	path := filepath.Join(self.t.TempDir(), "object")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		self.t.Fatal(err)
	}
	if err := to.Put(self.ctx, key, path, "application/octet-stream"); err != nil {
		self.t.Fatal(err)
	}
}

// Checkpoints that cannot be got while the store answers are passed over like
// damaged ones: the build resumes from the newest it can get, to the build in
// one snapshot, and only with none left does it read the epoch from its start.
func TestStLedgerV2UnreadableCheckpointsDoNotStopTheBuild(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2CheckpointLoss(t)
		saved := server.NewLocalBlobStore(t.TempDir(), "test")
		SetStLedgerV2ObjectStore(saved)
		f.precompute(240)
		f.precompute(275)
		f.minutes()
		stored := f.stored(saved)
		if len(stored) != 7 {
			t.Fatalf("%d checkpoints stored, want one for each slice", len(stored))
		}
		for _, c := range []struct {
			bad     []string
			minutes []int
			alerts  []string
		}{
			{stored[:7], []int{0, 2, 4, 6, 8, 10, 12, 14, 16, 18}, []string{"v2_usage_read_from_start epoch 2"}},
			{stored[5:], []int{10, 12, 14, 16, 18}, []string{}},
		} {
			f.epochAlerts()
			// a copy for each case: the build saves the rest too
			store := server.NewLocalBlobStore(t.TempDir(), "test")
			for _, key := range stored {
				f.copyObject(saved, store, key)
			}
			away := &ledgerV2CheckpointOutage{BlobStore: store, bad: map[string]bool{}}
			for _, key := range c.bad {
				away.bad[key] = true
			}
			SetStLedgerV2ObjectStore(away)
			build, err := f.build()
			if err != nil || !ledgerV2SameBuild(build, f.reference) {
				t.Fatalf("with %d checkpoints unreadable the build differs from the build in one snapshot: %v", len(c.bad), err)
			}
			if minutes := f.minutes(); !slices.Equal(minutes, c.minutes) {
				t.Fatalf("with %d checkpoints unreadable the build read minutes %v, want %v", len(c.bad), minutes, c.minutes)
			}
			if alerts := f.epochAlerts(); !slices.Equal(alerts, c.alerts) {
				t.Fatalf("with %d checkpoints unreadable: alerts %v, want %v", len(c.bad), alerts, c.alerts)
			}
			if after := f.stored(store); len(after) != 10 {
				t.Fatalf("with %d checkpoints unreadable %d are stored after the build, want one for each slice", len(c.bad), len(after))
			}
		}
	})
}

// A read ahead that pauses after each slow slice saves a damaged checkpoint
// again once it has read that far, so it goes on from there.
func TestStLedgerV2PrecomputeReplacesADamagedCheckpoint(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2CheckpointLoss(t)
		store := server.NewLocalBlobStore(t.TempDir(), "test")
		SetStLedgerV2ObjectStore(store)
		// every slice is slow: each run reads one
		settings := *stLedgerV2EpochReadSettings()
		settings.PrecomputeSlowSlice, settings.PrecomputeSlowDelay = time.Nanosecond, time.Minute
		withLedgerV2EpochReadSettings(t, &settings)
		for i, head := range []uint64{240, 275} {
			f.precompute(head)
			if minutes := f.minutes(); !slices.Equal(minutes, []int{2 * i}) {
				t.Fatalf("run %d read minutes %v", i, minutes)
			}
		}
		damaged := filepath.Join(t.TempDir(), "damaged")
		if err := os.WriteFile(damaged, []byte("not a checkpoint"), 0o600); err != nil {
			t.Fatal(err)
		}
		stored := f.stored(store)
		if err := store.Put(f.ctx, stored[len(stored)-1], damaged, "application/octet-stream"); err != nil {
			t.Fatal(err)
		}
		for _, want := range []int{2, 4, 6} {
			f.precompute(275)
			if minutes := f.minutes(); !slices.Equal(minutes, []int{want}) {
				t.Fatalf("after the damage a run read minutes %v, want %d", minutes, want)
			}
		}
	})
}
