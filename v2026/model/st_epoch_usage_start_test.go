// Where a checkpointed epoch usage read starts (findStEpochUsageStart), over a
// store in memory whose reads fail as each case says.
//
// The defect (found by reading, 2026-12-22): a store that could not be read, or
// a newest checkpoint that was damaged, started the read from the epoch's
// start, on every attempt, though older checkpoints were stored. That read
// takes longer than a commit window on Main. And (COREREVIEW, 2026-12-22): two
// checkpoints that could not be got kept the epoch from being read at all,
// though the store answered and older ones were stored.
package model

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"
)

// A checkpoint store whose listings and reads fail as told.
type stEpochUsageFailingStore struct {
	*stEpochUsageMemoryStore
	// the listings, and the reads of each checkpoint, that still fail;
	// negative fails for ever
	failLists int
	failReads map[time.Time]int
	// checkpoints listed but gone when read
	gone map[time.Time]bool
	// checkpoints whose reads never return
	hang map[time.Time]bool
}

var errStEpochUsageTestStore = errors.New("the store does not answer")

func (self *stEpochUsageFailingStore) Throughs(ctx context.Context, key string) ([]time.Time, error) {
	if self.failLists != 0 {
		self.failLists--
		return nil, errStEpochUsageTestStore
	}
	return self.stEpochUsageMemoryStore.Throughs(ctx, key)
}

func (self *stEpochUsageFailingStore) Read(ctx context.Context, key string, through time.Time) ([]byte, bool, error) {
	if self.failReads[through] != 0 {
		self.failReads[through]--
		return nil, false, errStEpochUsageTestStore
	}
	if self.hang[through] {
		<-ctx.Done()
		return nil, false, ctx.Err()
	}
	if self.gone[through] {
		return nil, false, nil
	}
	return self.stEpochUsageMemoryStore.Read(ctx, key, through)
}

// Checkpoints through hours 1, 2 and 3 are stored. A read starts at the newest
// it can use, and at the epoch's start only when the store was read and holds
// none it can use; a store that cannot be read is an error. Each problem is
// reported once, and the newer ones it could not use are named, to be saved
// again.
func TestStEpochUsageStartIsNeverAnUnreadableStore(t *testing.T) {
	const key = "8/f"
	origin := stEpochUsageTestCheckpoint(t).earningStart
	hour := func(n int) time.Time { return origin.Add(time.Duration(n) * time.Hour) }
	newReader := func() *stEpochAmendedUsage { return newStEpochAmendedUsage(8, StExtenderAmendment{FirstEpoch: 8}, nil) }
	encoded := func(through time.Time) []byte {
		checkpoint := stEpochUsageTestCheckpoint(t)
		checkpoint.through, checkpoint.hasBefore, checkpoint.before = through, false, nil
		data, err := encodeStEpochUsageCheckpoint(checkpoint)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	for _, c := range []struct {
		name string
		// the bytes stored instead of the checkpoint through an hour
		stored  map[int][]byte
		none    bool
		lists   int
		reads   map[int]int
		gone    []int
		want    int
		wantErr bool
		// the hours of the checkpoints to save again
		passed  []int
		reports []string
	}{
		{name: "the newest", want: 3},
		{name: "none stored", none: true, want: 0, reports: []string{StEpochUsageCheckpointMissing}},
		{name: "the newest is damaged", stored: map[int][]byte{3: []byte("damaged")}, want: 2, passed: []int{3}, reports: []string{StEpochUsageCheckpointPassedOver}},
		{name: "the newest is cut short", stored: map[int][]byte{3: encoded(hour(3))[:40]}, want: 2, passed: []int{3}, reports: []string{StEpochUsageCheckpointPassedOver}},
		{name: "the newest holds another end", stored: map[int][]byte{3: encoded(hour(1))}, want: 2, passed: []int{3}, reports: []string{StEpochUsageCheckpointPassedOver}},
		{name: "all are damaged", stored: map[int][]byte{1: nil, 2: []byte("x"), 3: []byte("y")}, want: 0, passed: []int{3, 2, 1},
			reports: []string{StEpochUsageCheckpointPassedOver, StEpochUsageCheckpointPassedOver, StEpochUsageCheckpointPassedOver, StEpochUsageCheckpointRefused}},
		{name: "the newest is gone since the listing", gone: []int{3}, want: 2},
		{name: "all are gone since the listing", gone: []int{1, 2, 3}, want: 0, reports: []string{StEpochUsageCheckpointMissing}},
		{name: "the listing fails twice", lists: 2, want: 3},
		{name: "the listing keeps failing", lists: -1, wantErr: true, reports: []string{StEpochUsageCheckpointStoreUnreadable}},
		{name: "the newest reads on the third attempt", reads: map[int]int{3: 2}, want: 3},
		{name: "the newest cannot be read", reads: map[int]int{3: -1}, want: 2, passed: []int{3}, reports: []string{StEpochUsageCheckpointPassedOver}},
		{name: "the newest two cannot be read", reads: map[int]int{3: -1, 2: -1}, want: 1, passed: []int{3, 2}, reports: []string{StEpochUsageCheckpointPassedOver, StEpochUsageCheckpointPassedOver}},
		{name: "the newest two read when tried once more", reads: map[int]int{3: 3, 2: 3}, want: 3},
		{name: "one cannot be read and the rest are damaged", stored: map[int][]byte{1: []byte("x"), 2: []byte("y")}, reads: map[int]int{3: -1}, want: 0, passed: []int{3, 2, 1},
			reports: []string{StEpochUsageCheckpointPassedOver, StEpochUsageCheckpointPassedOver, StEpochUsageCheckpointPassedOver, StEpochUsageCheckpointRefused}},
		{name: "none of them can be read", reads: map[int]int{3: -1, 2: -1, 1: -1}, want: 0, passed: []int{3, 2, 1},
			reports: []string{StEpochUsageCheckpointPassedOver, StEpochUsageCheckpointPassedOver, StEpochUsageCheckpointPassedOver, StEpochUsageCheckpointRefused}},
		// hour 0 is no checkpoint's: only a store that is away fails to say so
		{name: "the store is away after its listing", reads: map[int]int{3: -1, 2: -1, 1: -1, 0: -1}, wantErr: true, reports: []string{StEpochUsageCheckpointStoreUnreadable}},
		{name: "the store is away and one is damaged", stored: map[int][]byte{3: []byte("x")}, reads: map[int]int{2: -1, 1: -1, 0: -1}, wantErr: true,
			reports: []string{StEpochUsageCheckpointPassedOver, StEpochUsageCheckpointStoreUnreadable}},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := &stEpochUsageFailingStore{stEpochUsageMemoryStore: newStEpochUsageMemoryStore(), failLists: c.lists, failReads: map[time.Time]int{}, gone: map[time.Time]bool{}}
			for n := 1; n <= 3 && !c.none; n++ {
				data, replaced := c.stored[n]
				if !replaced {
					data = encoded(hour(n))
				}
				if err := store.Put(t.Context(), key, hour(n), data, false); err != nil {
					t.Fatal(err)
				}
			}
			for n, failures := range c.reads {
				store.failReads[hour(n)] = failures
			}
			for _, n := range c.gone {
				store.gone[hour(n)] = true
			}
			reports := []string{}
			slicing := StEpochUsageSlices{Span: time.Hour, Attempts: 3, RetryDelay: time.Microsecond, Checkpoints: &StEpochUsageCheckpoints{Store: store,
				Report: func(problem *StEpochUsageCheckpointProblem) {
					if problem.Epoch != 8 || !problem.EarningStart.Equal(origin) {
						t.Errorf("reported for epoch %d from %s", problem.Epoch, problem.EarningStart)
					}
					reports = append(reports, problem.Kind)
				}}}
			blank := &stEpochUsageCheckpoint{fingerprint: "f", epoch: 8, earningStart: origin, span: time.Hour, through: origin, usage: newReader()}
			start, passedOver, err := findStEpochUsageStart(t.Context(), key, blank, newReader, nil, nil, slicing)
			if c.wantErr {
				if start != nil || !errors.Is(err, ErrStEpochUsageCheckpointStore) {
					t.Fatalf("started at %+v (%v), want the store's error", start, err)
				}
			} else if err != nil || !start.through.Equal(hour(c.want)) || (start == blank) != (c.want == 0) {
				t.Fatalf("started at %+v (%v), want hour %d", start, err, c.want)
			}
			if !c.wantErr {
				passed := map[int64]bool{}
				for _, n := range c.passed {
					passed[hour(n).UnixNano()] = true
				}
				if !maps.Equal(passedOver, passed) {
					t.Fatalf("passed over %v, want hours %v", passedOver, c.passed)
				}
			}
			if !slices.Equal(reports, c.reports) {
				t.Fatalf("reported %v, want %v", reports, c.reports)
			}
		})
	}

	// a read whose own time ends says so, and blames no store
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	store := &stEpochUsageFailingStore{stEpochUsageMemoryStore: newStEpochUsageMemoryStore(), failLists: -1}
	slicing := StEpochUsageSlices{Span: time.Hour, Attempts: 3, Checkpoints: &StEpochUsageCheckpoints{Store: store,
		Report: func(problem *StEpochUsageCheckpointProblem) { t.Errorf("reported %s for an ended read", problem.Kind) }}}
	blank := &stEpochUsageCheckpoint{fingerprint: "f", epoch: 8, earningStart: origin, span: time.Hour, through: origin, usage: newReader()}
	if _, _, err := findStEpochUsageStart(ctx, key, blank, newReader, nil, nil, slicing); !errors.Is(err, context.Canceled) || errors.Is(err, ErrStEpochUsageCheckpointStore) {
		t.Fatalf("an ended read: %v", err)
	}
}

// Checkpoints whose reads hang are tried for a bounded time: past it the epoch
// is read from its start, and those not tried again stay as they are.
func TestStEpochUsageStartDoesNotWaitOnEveryHangingCheckpoint(t *testing.T) {
	previousRead, previousOlder := stEpochUsageCheckpointReadTimeout, stEpochUsageCheckpointOlderTimeout
	stEpochUsageCheckpointReadTimeout, stEpochUsageCheckpointOlderTimeout = 20*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() {
		stEpochUsageCheckpointReadTimeout, stEpochUsageCheckpointOlderTimeout = previousRead, previousOlder
	})
	const key, stored = "8/f", 100
	origin := stEpochUsageTestCheckpoint(t).earningStart
	store := &stEpochUsageFailingStore{stEpochUsageMemoryStore: newStEpochUsageMemoryStore(), hang: map[time.Time]bool{}}
	for n := 1; n <= stored; n++ {
		through := origin.Add(time.Duration(n) * time.Hour)
		store.hang[through] = true
		if err := store.Put(t.Context(), key, through, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	newReader := func() *stEpochAmendedUsage { return newStEpochAmendedUsage(8, StExtenderAmendment{FirstEpoch: 8}, nil) }
	last := ""
	slicing := StEpochUsageSlices{Span: time.Hour, Attempts: 1, Checkpoints: &StEpochUsageCheckpoints{Store: store,
		Report: func(problem *StEpochUsageCheckpointProblem) { last = problem.Kind }}}
	blank := &stEpochUsageCheckpoint{fingerprint: "f", epoch: 8, earningStart: origin, span: time.Hour, through: origin, usage: newReader()}
	start, passedOver, err := findStEpochUsageStart(t.Context(), key, blank, newReader, nil, nil, slicing)
	if err != nil || start != blank || last != StEpochUsageCheckpointRefused {
		t.Fatalf("started at %+v (%v), last reported %q", start, err, last)
	}
	// two at first, then as many as fit: at most three reads of 20 ms begin in 50 ms
	if len(passedOver) < 1 || 3 < len(passedOver) {
		t.Fatalf("%d of %d hanging checkpoints were tried again", len(passedOver), stored)
	}
}
