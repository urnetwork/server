package model

import (
	"testing"
	"time"
)

// Pure: the task's next run starts at once while it left hours it could roll,
// and otherwise when the next hour falls due or after the repair interval,
// whichever is first. A backfill held back waits like a run with nothing left.
func TestNextProviderTransferRollupRunAt(t *testing.T) {
	settings := DefaultProviderTransferRollupSettings()
	at := func(hour int, minute int) time.Time {
		return time.Date(2026, 12, 10, hour, minute, 0, 0, time.UTC)
	}
	for _, test := range []struct {
		now    time.Time
		result *ProviderTransferRollupResult
		want   time.Time
	}{
		{at(10, 25), &ProviderTransferRollupResult{RemainingHours: 3}, at(10, 25)},
		{at(10, 25), &ProviderTransferRollupResult{}, at(10, 30)},
		{at(11, 18), &ProviderTransferRollupResult{}, at(11, 20)},
		{at(11, 18), &ProviderTransferRollupResult{RemainingHours: 2, BackfillHeld: true}, at(11, 20)},
		{at(11, 20), &ProviderTransferRollupResult{}, at(11, 25)},
	} {
		if got := NextProviderTransferRollupRunAt(test.now, test.result, settings); !got.Equal(test.want) {
			t.Errorf("after a run at %s with %+v: next at %s, want %s", test.now.Format(time.TimeOnly), test.result, got.Format(time.TimeOnly), test.want.Format(time.TimeOnly))
		}
	}
}

// Pure: an hour is due RollDelay after it ends, past the 15 minutes at which
// PostgreSQL ends an application transaction, and its byte count is the
// hour's place in its UTC day.
func TestProviderTransferHourDueAndSlot(t *testing.T) {
	settings := DefaultProviderTransferRollupSettings()
	if settings.RollDelay <= 15*time.Minute {
		t.Fatalf("roll delay %v is not past the 15-minute transaction bound", settings.RollDelay)
	}
	for _, test := range []struct {
		now     time.Time
		dueHour time.Time
	}{
		{time.Date(2026, 12, 10, 10, 19, 59, 0, time.UTC), time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)},
		{time.Date(2026, 12, 10, 10, 20, 0, 0, time.UTC), time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)},
		{time.Date(2026, 12, 10, 0, 5, 0, 0, time.UTC), time.Date(2026, 12, 9, 23, 0, 0, 0, time.UTC)},
	} {
		if got := providerTransferDueHourEnd(test.now, settings); !got.Equal(test.dueHour) {
			t.Errorf("at %s the newest due hour ends %s, want %s", test.now.Format(time.RFC3339), got.Format(time.RFC3339), test.dueHour.Format(time.RFC3339))
		}
	}
	for hour, slot := range map[int]int{0: 1, 13: 14, 23: 24} {
		if got := providerTransferHourSlot(time.Date(2026, 12, 10, hour, 0, 0, 0, time.UTC)); got != slot {
			t.Errorf("hour %d has slot %d, want %d", hour, got, slot)
		}
	}
	// a day's window may end an hour behind the newest due hour
	if settings.BackfillDepth < 25*time.Hour {
		t.Errorf("a backfill of %v does not cover a day's window ending an hour behind the newest due hour", settings.BackfillDepth)
	}
}

// The windows the provider list's callers send: GET /stats/providers' day and
// POST /stats/providers-last-n's, by default and as the explicit day.
func providerTransferRollupCallerWindows() []time.Duration {
	return []time.Duration{defaultStatsWindow, resolveStatsWindow(0, 0), resolveStatsWindow(24, 0)}
}

// The first UTC day row a window of the list reads at now when the newest
// rolled hour is as old as the read accepts: the window ends at the first
// hour end at most MaxFrontierAge before now.
func providerTransferOldestWindowDay(now time.Time, window time.Duration, settings *ProviderTransferRollupSettings) time.Time {
	oldestEnd := now.Add(-settings.MaxFrontierAge)
	frontier := providerTransferHourStart(oldestEnd)
	if frontier.Before(oldestEnd) {
		frontier = frontier.Add(time.Hour)
	}
	return startOfUtcDay(frontier.Add(-window))
}

// Pure: the root cause of the rollup's disk cost (2026-12-13). It kept nine
// days of day rows, near 29 million a day on Main, for seven-day windows no
// caller sends. The callers' windows are whole hours of at most MaxWindow, so
// they read the rollup. At every minute of a UTC day the retention, at that
// minute and through the hour after it (a read in flight, a run's clock ahead
// of the api's), keeps the first day row of the longest window the list
// accepts. And it keeps no more than one day before the first day row the
// callers' windows read.
func TestProviderTransferRetentionKeepsTheCallersDayAndNoMore(t *testing.T) {
	settings := DefaultProviderTransferRollupSettings()
	callerWindow := time.Duration(0)
	for _, window := range providerTransferRollupCallerWindows() {
		if window < time.Hour || window%time.Hour != 0 || settings.MaxWindow < window {
			t.Fatalf("the callers' %v window is not read from the rollup, whose longest window is %v", window, settings.MaxWindow)
		}
		callerWindow = max(callerWindow, window)
	}
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	for minute := range 24 * 60 {
		now := day.Add(time.Duration(minute) * time.Minute)
		readDay := providerTransferOldestWindowDay(now, settings.MaxWindow, settings)
		for _, at := range []time.Time{now, now.Add(30 * time.Minute), now.Add(time.Hour)} {
			if cutoff := providerTransferRetentionCutoff(at, settings); readDay.Before(cutoff) {
				t.Fatalf("at %s the retention removes day rows before %s, which a window the list accepts at %s reads from %s",
					at.Format(time.RFC3339), cutoff.Format(time.DateOnly), now.Format(time.RFC3339), readDay.Format(time.DateOnly))
			}
		}
		callerDay := providerTransferOldestWindowDay(now, callerWindow, settings)
		if cutoff := providerTransferRetentionCutoff(now, settings); cutoff.Before(callerDay.Add(-24 * time.Hour)) {
			t.Fatalf("at %s the retention keeps day rows from %s, more than a day before %s, the first the callers' %v window reads",
				now.Format(time.RFC3339), cutoff.Format(time.DateOnly), callerDay.Format(time.DateOnly), callerWindow)
		}
	}
}
