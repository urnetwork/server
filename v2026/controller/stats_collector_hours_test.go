package controller

import (
	"testing"
	"time"
)

// The closed hour walk that feeds the per-extender counters: each hour once,
// only once it has settled, and never further back than the catch-up bound.

func TestStatsClosedHourWaitsForTheSettle(t *testing.T) {
	settings := defaultStatsExtenderCounterSettings()
	hour := time.Date(2026, 9, 18, 14, 0, 0, 0, time.UTC)

	// just after the turn, the hour that ended has not settled
	if closed := settings.closedHour(hour.Add(10 * time.Second)); !closed.Equal(hour.Add(-2 * time.Hour)) {
		t.Fatalf("closed hour just after the turn = %s", closed)
	}
	// once settled, it has
	if closed := settings.closedHour(hour.Add(settings.HourSettleTimeout)); !closed.Equal(hour.Add(-time.Hour)) {
		t.Fatalf("closed hour after the settle = %s", closed)
	}
	// and a non-utc clock reads the same
	local := hour.Add(settings.HourSettleTimeout).In(time.FixedZone("x", 3*3600))
	if closed := settings.closedHour(local); !closed.Equal(hour.Add(-time.Hour)) {
		t.Fatalf("closed hour in another zone = %s", closed)
	}
}

// An hour is named by its start, as CountExtenderContractsByHour and
// CountExtenderPingsByHour name the hour they count. So a closed hour's end,
// an hour after its name, is a settle or more before now, whatever the time of
// the hour, and the hour after it is not closed yet. Until 2026-12-03 the
// closed hour was the one now is in, and an hour was counted minutes after it
// began and never again.
func TestStatsClosedHourHasEnded(t *testing.T) {
	settings := defaultStatsExtenderCounterSettings()
	start := time.Date(2026, 9, 18, 14, 0, 0, 0, time.UTC)
	for now := start; now.Before(start.Add(3 * time.Hour)); now = now.Add(20 * time.Second) {
		closed := settings.closedHour(now)
		if end := closed.Add(time.Hour); now.Sub(end) < settings.HourSettleTimeout {
			t.Fatalf("at %s the closed hour %s ended at %s", now, closed, end)
		}
		if end := closed.Add(2 * time.Hour); settings.HourSettleTimeout <= now.Sub(end) {
			t.Fatalf("at %s the closed hour is %s, and a later one has settled", now, closed)
		}
		for _, hour := range settings.closedHoursSince(start.Add(-4*time.Hour), now) {
			if end := hour.Add(time.Hour); now.Sub(end) < settings.HourSettleTimeout {
				t.Fatalf("at %s the walk lists hour %s, which ended at %s", now, hour, end)
			}
		}
	}
}

func TestStatsClosedHoursSinceListsEachHourOnce(t *testing.T) {
	settings := defaultStatsExtenderCounterSettings()
	// the newest closed hour at now
	hour := time.Date(2026, 9, 18, 13, 0, 0, 0, time.UTC)
	now := hour.Add(time.Hour + 5*time.Minute)

	// nothing new since the closed hour itself
	if hours := settings.closedHoursSince(hour, now); len(hours) != 0 {
		t.Fatalf("hours since the closed hour = %v", hours)
	}
	// three hours behind: the three that closed, oldest first
	hours := settings.closedHoursSince(hour.Add(-3*time.Hour), now)
	if len(hours) != 3 {
		t.Fatalf("hours = %v, expected three", hours)
	}
	for i, expected := range []time.Time{hour.Add(-2 * time.Hour), hour.Add(-time.Hour), hour} {
		if !hours[i].Equal(expected) {
			t.Fatalf("hours[%d] = %s, expected %s", i, hours[i], expected)
		}
	}
	// a week behind is bounded to the catch-up
	hours = settings.closedHoursSince(hour.Add(-7*24*time.Hour), now)
	if len(hours) != int(settings.MaxCatchup/time.Hour) {
		t.Fatalf("a week behind walked %d hours, expected %d", len(hours), settings.MaxCatchup/time.Hour)
	}
	if !hours[len(hours)-1].Equal(hour) {
		t.Fatalf("the bounded walk ends at %s, expected %s", hours[len(hours)-1], hour)
	}
	// the cursor pattern: seed at the closed hour, then walk what closes
	cursor := settings.closedHour(now)
	if hours := settings.closedHoursSince(cursor, now.Add(2*time.Hour)); len(hours) != 2 {
		t.Fatalf("after seeding, two hours later walked %v", hours)
	}
}
