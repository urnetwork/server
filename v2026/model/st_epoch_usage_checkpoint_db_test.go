// The checkpointed epoch usage read (GetStEpochUsageCheckpointed,
// AdvanceStEpochUsageCheckpoint) on a real database: the totals, and the usage
// before a split, are exactly those of the read in one snapshot, whether the
// read runs whole, resumes after a failed slice, or finishes what a precompute
// read ahead; and a checkpoint of other inputs is never resumed. Each test runs
// on the test environment's fresh database, with every migration applied.
//
// The defect (settlement v2, 2026-11-27): a root's build read each covered
// epoch in one snapshot at its commit window's start, and an attempt cut by
// the step's bound started again from nothing, so a long epoch never finished
// inside the window.
package model

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Records the start of each slice attempt a read makes, for the test's life,
// and fails the attempts fail names once they are read.
func stUsageCheckpointSlices(t testing.TB, fail func(sliceStart time.Time, attempt int) error) *[]time.Time {
	t.Helper()
	starts := &[]time.Time{}
	t.Cleanup(Testing_SetStEpochUsageSliceHook(func(sliceStart time.Time, attempt int, read bool) error {
		if !read {
			*starts = append(*starts, sliceStart)
			return nil
		}
		if fail != nil {
			return fail(sliceStart, attempt)
		}
		return nil
	}))
	return starts
}

func stUsageSameUsages(a []*StProviderUsage, b []*StProviderUsage) bool {
	return slices.EqualFunc(a, b, func(x, y *StProviderUsage) bool { return *x == *y })
}

// Epoch 8 under the amendment and epoch 7 before it, each read through
// checkpoints in hour slices, have exactly the totals of their read in one
// snapshot, through GetStEpochUsageCheckpointed and through the sliced read
// the build calls; the plain epoch has no pool. Each read saves its progress.
func TestStEpochUsageDbCheckpointedHasTheTotalsOfOneSnapshot(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newStAmendedSliceFixture(t)
		amendment := StExtenderAmendment{FirstEpoch: 8}

		usages, pool, err := GetStEpochAmendedUsageAtEpoch(ctx, 8, f.start, f.end, amendment, f.measurement)
		if err != nil {
			t.Fatal(err)
		}
		store := newStEpochUsageMemoryStore()
		slicing := StEpochUsageSlices{Span: time.Hour, Attempts: 1, Checkpoints: &StEpochUsageCheckpoints{Store: store, Scope: "test"}}
		starts := stUsageCheckpointSlices(t, nil)
		read, err := GetStEpochUsageCheckpointed(ctx, &StEpochUsageSpec{Epoch: 8, StartTime: f.start, Amendment: amendment, MeasurementNetworkIds: f.measurement}, f.end, slicing)
		if err != nil {
			t.Fatal(err)
		}
		if !stAmendedSameRead(usages, pool, read.Usages, read.Pool) {
			t.Fatalf("checkpointed %+v %+v, want %+v %+v", read.Usages, read.Pool, usages, pool)
		}
		if want := []time.Time{f.start, f.start.Add(time.Hour), f.start.Add(2 * time.Hour)}; !slices.EqualFunc(*starts, want, time.Time.Equal) || read.Slices != 3 || !read.ResumedFrom.Equal(f.start) {
			t.Fatalf("slices from %v (%d read), resumed from %s", *starts, read.Slices, read.ResumedFrom)
		}
		if saved := store.throughs(); len(saved) == 0 || !saved[len(saved)-1].Equal(f.end) {
			t.Fatalf("checkpoints saved through %v, want the last through %s", saved, f.end)
		}
		// a second read finds the whole epoch in its checkpoint and reads nothing
		*starts = nil
		again, err := GetStEpochUsageCheckpointed(ctx, &StEpochUsageSpec{Epoch: 8, StartTime: f.start, Amendment: amendment, MeasurementNetworkIds: f.measurement}, f.end, slicing)
		if err != nil || len(*starts) != 0 || again.Slices != 0 || !stAmendedSameRead(usages, pool, again.Usages, again.Pool) {
			t.Fatalf("the read again: %v, %d slices", err, len(*starts))
		}

		// epoch 7, which the amendment does not cover, read as
		// GetStEpochProviderUsageAtEpoch reads it, with no pool
		plain, err := GetStEpochProviderUsageAtEpoch(ctx, 7, f.start, f.end)
		if err != nil {
			t.Fatal(err)
		}
		*starts = nil
		plainRead, plainPool, err := GetStEpochAmendedUsageInSlices(ctx, 7, f.start, f.end, amendment, f.measurement, slicing)
		if err != nil {
			t.Fatal(err)
		}
		if !stUsageSameUsages(plain, plainRead) || plainPool != nil || len(*starts) != 3 {
			t.Fatalf("plain: %+v (pool %+v, %d slices), want %+v", plainRead, plainPool, len(*starts), plain)
		}
		// the plain read counts the pooled shares as provider usage
		if stUsageSameUsages(plainRead, usages) {
			t.Fatal("the plain read has the amended read's usages")
		}
	})
}

// A read whose second slice fails stops with its first hour saved; the next
// read resumes there, reads only the hours after it, and has the totals of the
// read in one snapshot: nothing is read twice or lost.
func TestStEpochUsageDbCheckpointedResumesAfterAFailedSlice(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newStAmendedSliceFixture(t)
		for _, c := range []struct {
			name      string
			epoch     uint64
			amendment StExtenderAmendment
		}{
			{"amended", 8, StExtenderAmendment{FirstEpoch: 8}},
			{"plain", 7, StExtenderAmendment{FirstEpoch: 8}},
		} {
			usages, pool, err := GetStEpochAmendedUsageAtEpoch(ctx, c.epoch, f.start, f.end, c.amendment, f.measurement)
			if err != nil {
				t.Fatal(err)
			}
			store := newStEpochUsageMemoryStore()
			slicing := StEpochUsageSlices{Span: time.Hour, Attempts: 1, Checkpoints: &StEpochUsageCheckpoints{Store: store, Scope: "test"}}
			spec := &StEpochUsageSpec{Epoch: c.epoch, StartTime: f.start, Amendment: c.amendment, MeasurementNetworkIds: f.measurement}
			failure := errors.New("the slice's connection was lost")
			failing := true
			starts := stUsageCheckpointSlices(t, func(sliceStart time.Time, attempt int) error {
				if failing && sliceStart.Equal(f.start.Add(time.Hour)) {
					return failure
				}
				return nil
			})
			if _, err := GetStEpochUsageCheckpointed(ctx, spec, f.end, slicing); !errors.Is(err, failure) {
				t.Fatalf("%s: the failed read: %v", c.name, err)
			}
			if saved := store.throughs(); len(saved) != 1 || !saved[0].Equal(f.start.Add(time.Hour)) {
				t.Fatalf("%s: saved through %v, want the first hour", c.name, saved)
			}
			failing, *starts = false, nil
			read, err := GetStEpochUsageCheckpointed(ctx, spec, f.end, slicing)
			if err != nil {
				t.Fatal(err)
			}
			if want := []time.Time{f.start.Add(time.Hour), f.start.Add(2 * time.Hour)}; !slices.EqualFunc(*starts, want, time.Time.Equal) || !read.ResumedFrom.Equal(f.start.Add(time.Hour)) {
				t.Fatalf("%s: resumed from %s with slices %v, want %v", c.name, read.ResumedFrom, *starts, want)
			}
			if !stUsageSameUsages(usages, read.Usages) || (pool == nil) != (read.Pool == nil) || (pool != nil && !stAmendedSameRead(usages, pool, read.Usages, read.Pool)) {
				t.Fatalf("%s: resumed %+v %+v, want %+v %+v", c.name, read.Usages, read.Pool, usages, pool)
			}
		}
	})
}

// A precompute reads ahead to the last slice boundary its limit allows while
// the epoch's end is unknown; the build then reads only the slices after it,
// to the totals of the read in one snapshot. Once the epoch's end is known
// and the limit has passed it, the precompute reads to the end and is done.
func TestStEpochUsageDbPrecomputeLeavesTheBuildTheRest(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newStAmendedSliceFixture(t)
		amendment := StExtenderAmendment{FirstEpoch: 8}
		usages, pool, err := GetStEpochAmendedUsageAtEpoch(ctx, 8, f.start, f.end, amendment, f.measurement)
		if err != nil {
			t.Fatal(err)
		}
		store := newStEpochUsageMemoryStore()
		slicing := StEpochUsageSlices{Span: time.Hour, Attempts: 1, Checkpoints: &StEpochUsageCheckpoints{Store: store, Scope: "test"}}
		spec := &StEpochUsageSpec{Epoch: 8, StartTime: f.start, Amendment: amendment, MeasurementNetworkIds: f.measurement}
		starts := stUsageCheckpointSlices(t, nil)
		through, done, err := AdvanceStEpochUsageCheckpoint(ctx, spec, nil, f.start.Add(2*time.Hour+30*time.Minute), slicing)
		if err != nil || done || !through.Equal(f.start.Add(2*time.Hour)) {
			t.Fatalf("precompute: through %s, done %v: %v", through, done, err)
		}
		if want := []time.Time{f.start, f.start.Add(time.Hour)}; !slices.EqualFunc(*starts, want, time.Time.Equal) {
			t.Fatalf("precompute slices %v, want %v", *starts, want)
		}
		if listed, start, ok, err := StEpochUsageCheckpointThrough(ctx, spec, slicing); err != nil || !ok || !listed.Equal(through) || !start.Equal(f.start) {
			t.Fatalf("listed checkpoint %s from %s (%v): %v", listed, start, ok, err)
		}
		*starts = nil
		read, err := GetStEpochUsageCheckpointed(ctx, spec, f.end, slicing)
		if err != nil {
			t.Fatal(err)
		}
		if want := []time.Time{f.start.Add(2 * time.Hour)}; !slices.EqualFunc(*starts, want, time.Time.Equal) || read.Slices != 1 {
			t.Fatalf("the build read slices %v, want only %v", *starts, want)
		}
		if !stAmendedSameRead(usages, pool, read.Usages, read.Pool) {
			t.Fatalf("after the precompute %+v %+v, want %+v %+v", read.Usages, read.Pool, usages, pool)
		}

		// an ended epoch: the precompute reads to its end, past the grid
		store2 := newStEpochUsageMemoryStore()
		slicing2 := StEpochUsageSlices{Span: time.Hour, Attempts: 1, Checkpoints: &StEpochUsageCheckpoints{Store: store2, Scope: "test"}}
		end := f.end.Add(-30 * time.Minute)
		through, done, err = AdvanceStEpochUsageCheckpoint(ctx, spec, &end, end.Add(time.Hour), slicing2)
		if err != nil || !done || !through.Equal(end) {
			t.Fatalf("ended precompute: through %s, done %v: %v", through, done, err)
		}
		short, shortPool, err := GetStEpochAmendedUsageAtEpoch(ctx, 8, f.start, end, amendment, f.measurement)
		if err != nil {
			t.Fatal(err)
		}
		*starts = nil
		read, err = GetStEpochUsageCheckpointed(ctx, spec, end, slicing2)
		if err != nil || len(*starts) != 0 || !stAmendedSameRead(short, shortPool, read.Usages, read.Pool) {
			t.Fatalf("after an ended precompute: %v, slices %v", err, *starts)
		}
	})
}

// A checkpoint is resumed only by a read of the same inputs: one saved under
// other measurement networks, or another span, is left alone, and the read
// starts from nothing to the totals of its own inputs' read in one snapshot.
func TestStEpochUsageDbCheckpointOfOtherInputsIsNotResumed(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newStAmendedSliceFixture(t)
		amendment := StExtenderAmendment{FirstEpoch: 8}
		store := newStEpochUsageMemoryStore()
		slicing := StEpochUsageSlices{Span: time.Hour, Attempts: 1, Checkpoints: &StEpochUsageCheckpoints{Store: store, Scope: "test"}}
		if _, _, err := AdvanceStEpochUsageCheckpoint(ctx, &StEpochUsageSpec{Epoch: 8, StartTime: f.start, Amendment: amendment, MeasurementNetworkIds: map[server.Id]bool{}}, nil, f.start.Add(2*time.Hour), slicing); err != nil {
			t.Fatal(err)
		}
		usages, pool, err := GetStEpochAmendedUsageAtEpoch(ctx, 8, f.start, f.end, amendment, f.measurement)
		if err != nil {
			t.Fatal(err)
		}
		starts := stUsageCheckpointSlices(t, nil)
		read, err := GetStEpochUsageCheckpointed(ctx, &StEpochUsageSpec{Epoch: 8, StartTime: f.start, Amendment: amendment, MeasurementNetworkIds: f.measurement}, f.end, slicing)
		if err != nil {
			t.Fatal(err)
		}
		if len(*starts) != 3 || !read.ResumedFrom.Equal(f.start) || !stAmendedSameRead(usages, pool, read.Usages, read.Pool) {
			t.Fatalf("other measurement networks: resumed from %s, slices %v", read.ResumedFrom, *starts)
		}
		// the measurement networks matter: the read without them differs
		unmeasured, unmeasuredPool, err := GetStEpochAmendedUsageAtEpoch(ctx, 8, f.start, f.end, amendment, map[server.Id]bool{})
		if err != nil || stAmendedSameRead(usages, pool, unmeasured, unmeasuredPool) {
			t.Fatalf("the fixture's measurement network changes nothing: %v", err)
		}
		*starts = nil
		halfHour := slicing
		halfHour.Span = 30 * time.Minute
		read, err = GetStEpochUsageCheckpointed(ctx, &StEpochUsageSpec{Epoch: 8, StartTime: f.start, Amendment: amendment, MeasurementNetworkIds: f.measurement}, f.end, halfHour)
		if err != nil || len(*starts) != 6 || !stAmendedSameRead(usages, pool, read.Usages, read.Pool) {
			t.Fatalf("another span: %v, slices %v", err, *starts)
		}
	})
}

// With a split, the read cuts the slice it falls in, and its usage before the
// split is exactly the read of [start, split) in one snapshot, also when the
// read resumes from a checkpoint short of the split or past it.
func TestStEpochUsageDbCheckpointedKeepsTheUsageBeforeItsSplit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newStAmendedSliceFixture(t)
		amendment := StExtenderAmendment{FirstEpoch: 8}
		split := f.start.Add(90 * time.Minute)
		for _, c := range []struct {
			name  string
			epoch uint64
		}{{"amended", 8}, {"plain", 7}} {
			usages, pool, err := GetStEpochAmendedUsageAtEpoch(ctx, c.epoch, f.start, f.end, amendment, f.measurement)
			if err != nil {
				t.Fatal(err)
			}
			before, _, err := GetStEpochAmendedUsageAtEpoch(ctx, c.epoch, f.start, split, amendment, f.measurement)
			if err != nil {
				t.Fatal(err)
			}
			if stUsageSameUsages(usages, before) {
				t.Fatalf("%s: the fixture has no usage after the split", c.name)
			}
			spec := &StEpochUsageSpec{Epoch: c.epoch, StartTime: f.start, Amendment: amendment, MeasurementNetworkIds: f.measurement, Split: &split}
			for _, resume := range []time.Duration{0, time.Hour, 2 * time.Hour} {
				store := newStEpochUsageMemoryStore()
				slicing := StEpochUsageSlices{Span: time.Hour, Attempts: 1, Checkpoints: &StEpochUsageCheckpoints{Store: store, Scope: "test"}}
				if 0 < resume {
					if _, _, err := AdvanceStEpochUsageCheckpoint(ctx, spec, nil, f.start.Add(resume), slicing); err != nil {
						t.Fatal(err)
					}
				}
				starts := stUsageCheckpointSlices(t, nil)
				read, err := GetStEpochUsageCheckpointed(ctx, spec, f.end, slicing)
				if err != nil {
					t.Fatal(err)
				}
				if !stUsageSameUsages(usages, read.Usages) || (pool != nil && !stAmendedSameRead(usages, pool, read.Usages, read.Pool)) {
					t.Fatalf("%s resumed at %s: totals %+v, want %+v", c.name, resume, read.Usages, usages)
				}
				if !stUsageSameUsages(before, read.Before) {
					t.Fatalf("%s resumed at %s: before %+v, want %+v", c.name, resume, read.Before, before)
				}
				// the slice the split falls in is cut at it
				all := []time.Time{f.start, f.start.Add(time.Hour), split, f.start.Add(2 * time.Hour)}
				want := []time.Time{}
				for _, start := range all {
					if !start.Before(f.start.Add(resume)) {
						want = append(want, start)
					}
				}
				if !slices.EqualFunc(*starts, want, time.Time.Equal) {
					t.Fatalf("%s resumed at %s: slices %v, want %v", c.name, resume, *starts, want)
				}
			}
		}
	})
}

// A read bounded by SaveThrough saves its totals only through the last slice
// that ended by the bound, the slices a close time can no longer be stamped
// in; it reads on to the end all the same, and the next read reads again what
// it did not save, to the same totals.
func TestStEpochUsageDbCheckpointSavesOnlyFinalSlices(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newStAmendedSliceFixture(t)
		amendment := StExtenderAmendment{FirstEpoch: 8}
		usages, pool, err := GetStEpochAmendedUsageAtEpoch(ctx, 8, f.start, f.end, amendment, f.measurement)
		if err != nil {
			t.Fatal(err)
		}
		store := newStEpochUsageMemoryStore()
		spec := &StEpochUsageSpec{Epoch: 8, StartTime: f.start, Amendment: amendment, MeasurementNetworkIds: f.measurement}
		bounded := StEpochUsageSlices{Span: time.Hour, Attempts: 1, Checkpoints: &StEpochUsageCheckpoints{Store: store, Scope: "test", SaveEvery: time.Hour, SaveThrough: f.start.Add(90 * time.Minute)}}
		read, err := GetStEpochUsageCheckpointed(ctx, spec, f.end, bounded)
		if err != nil || read.Slices != 3 || !stAmendedSameRead(usages, pool, read.Usages, read.Pool) {
			t.Fatalf("the bounded read: %v, %d slices", err, read.Slices)
		}
		// saved once, before passing the bound, though its saves are an hour apart
		if saved := store.throughs(); len(saved) != 1 || !saved[0].Equal(f.start.Add(time.Hour)) {
			t.Fatalf("saved through %v, want only the first hour", saved)
		}
		starts := stUsageCheckpointSlices(t, nil)
		again, err := GetStEpochUsageCheckpointed(ctx, spec, f.end, bounded)
		if err != nil || !again.ResumedFrom.Equal(f.start.Add(time.Hour)) || len(*starts) != 2 || !stAmendedSameRead(usages, pool, again.Usages, again.Pool) {
			t.Fatalf("the next read: %v, resumed from %s, slices %v", err, again.ResumedFrom, *starts)
		}
	})
}

// A paced read stops after the slice its pace refuses, with the totals through
// that slice saved; the next read resumes after it, reads only the rest, and
// has the totals of the read in one snapshot. The last slice, after which
// nothing is left to read, is never paced.
func TestStEpochUsageDbPaceStopsTheReadWithItsTotalsSaved(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newStAmendedSliceFixture(t)
		amendment := StExtenderAmendment{FirstEpoch: 8}
		usages, pool, err := GetStEpochAmendedUsageAtEpoch(ctx, 8, f.start, f.end, amendment, f.measurement)
		if err != nil {
			t.Fatal(err)
		}
		store := newStEpochUsageMemoryStore()
		slow := errors.New("Main is slow")
		paced := []time.Time{}
		slicing := StEpochUsageSlices{Span: time.Hour, Attempts: 1, Checkpoints: &StEpochUsageCheckpoints{Store: store, Scope: "test"},
			Pace: func(sliceStart time.Time, elapsed time.Duration, rows int) error {
				paced = append(paced, sliceStart)
				if elapsed < 0 || rows < 0 {
					return errors.New("the pace was given a negative time or row count")
				}
				if sliceStart.Equal(f.start) {
					return slow
				}
				return nil
			}}
		spec := &StEpochUsageSpec{Epoch: 8, StartTime: f.start, Amendment: amendment, MeasurementNetworkIds: f.measurement}
		end := f.end
		if _, _, err := AdvanceStEpochUsageCheckpoint(ctx, spec, &end, end.Add(time.Hour), slicing); !errors.Is(err, slow) {
			t.Fatalf("the paced read: %v", err)
		}
		if saved := store.throughs(); len(saved) != 1 || !saved[0].Equal(f.start.Add(time.Hour)) {
			t.Fatalf("saved through %v, want the first hour", saved)
		}
		starts := stUsageCheckpointSlices(t, nil)
		paced = nil
		through, done, err := AdvanceStEpochUsageCheckpoint(ctx, spec, &end, end.Add(time.Hour), slicing)
		if err != nil || !done || !through.Equal(end) {
			t.Fatalf("the read after the pause: through %s, done %v: %v", through, done, err)
		}
		if want := []time.Time{f.start.Add(time.Hour), f.start.Add(2 * time.Hour)}; !slices.EqualFunc(*starts, want, time.Time.Equal) {
			t.Fatalf("the read after the pause read slices %v, want %v", *starts, want)
		}
		if want := []time.Time{f.start.Add(time.Hour)}; !slices.EqualFunc(paced, want, time.Time.Equal) {
			t.Fatalf("paced after slices %v, want %v", paced, want)
		}
		read, err := GetStEpochUsageCheckpointed(ctx, spec, end, StEpochUsageSlices{Span: time.Hour, Attempts: 1, Checkpoints: &StEpochUsageCheckpoints{Store: store, Scope: "test"}})
		if err != nil || read.Slices != 0 || !stAmendedSameRead(usages, pool, read.Usages, read.Pool) {
			t.Fatalf("the paced reads' totals %+v %+v (%v), want %+v %+v", read.Usages, read.Pool, err, usages, pool)
		}
	})
}
