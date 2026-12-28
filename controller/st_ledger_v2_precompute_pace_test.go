package controller

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The default pace: a fresh hour slice over a minute pauses the precompute, as
// on 2026-11-30, when Main read them three to ten times slower. An old one is
// read from disk and may take longer than that on a healthy Main, so it pauses
// the precompute past three minutes, or at any length while the database is
// saturated: with every old slice paused for 15 minutes, a read that lost its
// checkpoints late in the epoch could not catch up before the epoch's end.
func TestStLedgerV2PrecomputePaceOfOldSlices(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	previousNow, previousSaturation := stLedgerV2EpochReadNow, stLedgerV2DbSaturation
	stLedgerV2EpochReadNow = func() time.Time { return now }
	t.Cleanup(func() { stLedgerV2EpochReadNow, stLedgerV2DbSaturation = previousNow, previousSaturation })
	oldAsFresh := DefaultStLedgerV2EpochReadSettings()
	oldAsFresh.PrecomputeSlowOldSlice = 0
	never := DefaultStLedgerV2EpochReadSettings()
	never.PrecomputeSlowSlice = 0
	unread := errors.New("no session")
	for _, c := range []struct {
		name       string
		settings   *StLedgerV2EpochReadSettings
		ended      time.Duration
		elapsed    time.Duration
		saturation string
		err        error
		samples    int
		pauses     bool
	}{
		{"a healthy fresh slice", nil, time.Hour, 45 * time.Second, "loaded", nil, 0, false},
		{"a slow fresh slice", nil, time.Hour, 61 * time.Second, "", nil, 0, true},
		{"a slow slice of the batch before", nil, 12 * time.Hour, 90 * time.Second, "", nil, 0, true},
		{"an old slice from disk", nil, 14 * time.Hour, 90 * time.Second, "", nil, 1, false},
		{"an old slice from the epoch's start", nil, 160 * time.Hour, 170 * time.Second, "", nil, 1, false},
		{"an old slice of a struggling Main", nil, 160 * time.Hour, 181 * time.Second, "", nil, 0, true},
		{"an old slice while Main is loaded", nil, 160 * time.Hour, 90 * time.Second, "loaded", nil, 1, true},
		{"a quick old slice while Main is loaded", nil, 160 * time.Hour, 30 * time.Second, "loaded", nil, 1, true},
		{"an old slice whose load cannot be read", nil, 160 * time.Hour, 90 * time.Second, "", unread, 1, true},
		{"an old slice without a limit of its own", oldAsFresh, 160 * time.Hour, 90 * time.Second, "", nil, 0, true},
		{"no pauses", never, 160 * time.Hour, time.Hour, "loaded", nil, 0, false},
	} {
		samples := 0
		stLedgerV2DbSaturation = func(context.Context) (string, error) {
			samples++
			return c.saturation, c.err
		}
		settings := c.settings
		if settings == nil {
			settings = DefaultStLedgerV2EpochReadSettings()
		}
		err := stLedgerV2PrecomputePace(t.Context(), 11, settings)(now.Add(-c.ended-time.Hour), c.elapsed, 7_000_000)
		if errors.Is(err, errStLedgerV2PrecomputeSlow) != c.pauses || samples != c.samples {
			t.Errorf("%s of %s: %v after %d load samples, want a pause %v after %d", c.name, c.elapsed, err, samples, c.pauses, c.samples)
		}
	}

	// the run's own bound is no pause: the chain goes on at once
	ctx, cancel := context.WithCancel(t.Context())
	stLedgerV2DbSaturation = func(context.Context) (string, error) {
		cancel()
		return "", ctx.Err()
	}
	if err := stLedgerV2PrecomputePace(ctx, 11, DefaultStLedgerV2EpochReadSettings())(now.Add(-161*time.Hour), 90*time.Second, 1); err != nil {
		t.Errorf("a run that ended while the load was read: %v", err)
	}
}
