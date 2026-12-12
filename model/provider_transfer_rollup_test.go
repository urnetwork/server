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
	if settings.Retention < settings.MaxWindow+settings.MaxFrontierAge+24*time.Hour {
		t.Errorf("retention %v does not keep the longest window read from the rollup", settings.Retention)
	}
}
