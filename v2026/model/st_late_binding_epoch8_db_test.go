// Epoch 8's usage read cut at the SN25 validator release that carries the
// epoch 8 late-binding window (GetStEpochAmendedUsageSplitInSlices), on a real
// database: the epoch's totals are exactly those of the read in one snapshot,
// and beside them each client's usage of the contracts that closed before the
// cut, read once, in one snapshot or in slices. The window's provider pool
// credit (controller st_late_binding_epoch8.go) gives a window device that
// usage, and none after the cut.
package model

import (
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The three-hour slice fixture cut at 1h30m, after its whole-read second
// hour, with a contract closed exactly at the cut, which counts after it. The
// totals are the one-snapshot read's, and the usage before the cut is the read
// of [start, cut), read in one snapshot per side or in hour slices that stop
// at the cut. A cut at the start leaves nothing before it, a cut at the end
// all of it. Before the amendment the epoch is read by the reader before it,
// with the usage before the cut read again. A cut outside the window refuses.
func TestStExtenderDbAmendedUsageSplitAtTheValidatorRelease(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newStAmendedSliceFixture(t)
		amendment := StExtenderAmendment{FirstEpoch: 8}
		cut := f.start.Add(90 * time.Minute)
		atCut := ContractParticipant{ClientId: contractPayoutTestId(40), NetworkId: contractPayoutTestId(140)}
		netA := contractPayoutTestId(101)
		addStAmendedDbContract(t, ctx, stAmendedDbContract{closeTime: cut, sourceId: contractPayoutTestId(1), sourceNetworkId: netA, destinationId: atCut.ClientId, destinationNetworkId: atCut.NetworkId, originIsSource: stAmendedDbBool(true), payerNetworkId: &netA, snapshot: stAmendedDbSnapshot(t, 33, atCut)})

		usages, pool, err := GetStEpochAmendedUsageAtEpoch(ctx, 8, f.start, f.end, amendment, f.measurement)
		if err != nil {
			t.Fatal(err)
		}
		wantBefore, _, err := GetStEpochAmendedUsageAtEpoch(ctx, 8, f.start, cut, amendment, f.measurement)
		if err != nil {
			t.Fatal(err)
		}
		same := func(a, b *StProviderUsage) bool { return *a == *b }
		if got := stAmendedDbUsages(usages); got[atCut.ClientId] == 0 || len(wantBefore) == 0 || len(wantBefore) == len(usages) {
			t.Fatalf("the fixture does not straddle the cut: %d usages, %d before", len(usages), len(wantBefore))
		}

		starts := stAmendedSliceStarts(t)
		for _, c := range []struct {
			slicing StEpochUsageSlices
			starts  []time.Time
		}{
			{StEpochUsageSlices{}, nil},
			{StEpochUsageSlices{Span: time.Hour, Attempts: 1}, []time.Time{f.start, f.start.Add(time.Hour), cut, cut.Add(time.Hour)}},
			// a root's build: through checkpoints, the slices on the hour grid
			// with the one the cut falls in cut at it
			{StEpochUsageSlices{Span: time.Hour, Attempts: 1, Checkpoints: &StEpochUsageCheckpoints{Store: newStEpochUsageMemoryStore(), Scope: "test"}}, []time.Time{f.start, f.start.Add(time.Hour), cut, f.start.Add(2 * time.Hour)}},
		} {
			*starts = nil
			got, before, gotPool, err := GetStEpochAmendedUsageSplitInSlices(ctx, 8, f.start, f.end, cut, amendment, f.measurement, c.slicing)
			if err != nil {
				t.Fatal(err)
			}
			if !stAmendedSameRead(usages, pool, got, gotPool) {
				t.Fatalf("span %s: totals %+v %+v, want %+v %+v", c.slicing.Span, got, gotPool, usages, pool)
			}
			if !slices.EqualFunc(before, wantBefore, same) {
				t.Fatalf("span %s: before the cut %+v, want %+v", c.slicing.Span, before, wantBefore)
			}
			if _, found := stAmendedDbUsages(before)[atCut.ClientId]; found {
				t.Fatalf("span %s: the contract closed at the cut counts before it", c.slicing.Span)
			}
			if !slices.EqualFunc(*starts, c.starts, time.Time.Equal) {
				t.Fatalf("span %s: slices from %v, want %v", c.slicing.Span, *starts, c.starts)
			}
		}

		if _, before, _, err := GetStEpochAmendedUsageSplitInSlices(ctx, 8, f.start, f.end, f.start, amendment, f.measurement, StEpochUsageSlices{}); err != nil || len(before) != 0 {
			t.Fatalf("a cut at the start: %d before, %v", len(before), err)
		}
		if _, before, _, err := GetStEpochAmendedUsageSplitInSlices(ctx, 8, f.start, f.end, f.end, amendment, f.measurement, StEpochUsageSlices{}); err != nil || !slices.EqualFunc(before, usages, same) {
			t.Fatalf("a cut at the end: %d before, %v", len(before), err)
		}

		legacyWhole, err := GetStEpochProviderUsageAtEpoch(ctx, 8, f.start, f.end)
		if err != nil {
			t.Fatal(err)
		}
		legacyBefore, err := GetStEpochProviderUsageAtEpoch(ctx, 8, f.start, cut)
		if err != nil {
			t.Fatal(err)
		}
		legacy, before, legacyPool, err := GetStEpochAmendedUsageSplitInSlices(ctx, 8, f.start, f.end, cut, StExtenderAmendment{}, nil, StEpochUsageSlices{})
		if err != nil || legacyPool != nil || !slices.EqualFunc(legacy, legacyWhole, same) || !slices.EqualFunc(before, legacyBefore, same) {
			t.Fatalf("before the amendment: %v, pool %+v", err, legacyPool)
		}
		// through checkpoints too, in slices
		legacy, before, legacyPool, err = GetStEpochAmendedUsageSplitInSlices(ctx, 8, f.start, f.end, cut, StExtenderAmendment{}, nil, StEpochUsageSlices{Span: time.Hour, Attempts: 1, Checkpoints: &StEpochUsageCheckpoints{Store: newStEpochUsageMemoryStore(), Scope: "test"}})
		if err != nil || legacyPool != nil || !slices.EqualFunc(legacy, legacyWhole, same) || !slices.EqualFunc(before, legacyBefore, same) {
			t.Fatalf("before the amendment, through checkpoints: %v, pool %+v", err, legacyPool)
		}

		for _, outside := range []time.Time{f.start.Add(-time.Second), f.end.Add(time.Second)} {
			if _, _, _, err := GetStEpochAmendedUsageSplitInSlices(ctx, 8, f.start, f.end, outside, amendment, f.measurement, StEpochUsageSlices{}); err == nil {
				t.Fatalf("a cut at %s outside the window is accepted", outside)
			}
		}
	})
}
