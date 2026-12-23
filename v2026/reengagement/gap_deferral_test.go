// SPDX-License-Identifier: MPL-2.0

package reengagement

import (
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/onboarding"
)

// claimLatency is how long after its run_at the scheduler runs a step: the
// claim waits for the second after run_at (pending_task.available_block).
const claimLatency = 2 * time.Second

// runDeferredStep runs a step on a fake clock as ReengagementStep, its post
// and the scheduler do. The step first runs at firstRun. While GapDeferral
// finds the gap after lastSend still running, the run is a deferral: the post
// schedules the step at the moment GapDeferral gives, with the count of
// deferrals in a row, and the scheduler runs it claimLatency after that
// moment (after the deferring run, for a moment not ahead of it). It returns
// the moments of the deferred runs, and the scheduled moment of the run that
// went ahead.
func runDeferredStep(lastSend time.Time, zone onboarding.SendZone, s Schedule, firstRun time.Time) (deferredRuns []time.Time, scheduled time.Time, err error) {
	scheduled = firstRun
	now := firstRun
	for {
		at, deferred := GapDeferral(&lastSend, len(deferredRuns), zone, s, now)
		if !deferred {
			return deferredRuns, scheduled, nil
		}
		deferredRuns = append(deferredRuns, now)
		if 5000 <= len(deferredRuns) {
			return deferredRuns, scheduled, fmt.Errorf("still deferring at %s", now)
		}
		scheduled = at
		if at.Before(now) {
			at = now
		}
		now = at.Add(claimLatency)
	}
}

// firstOpenMinute is, by brute force, the first moment from `from` on when
// the window is open in loc (both edges count, as in onboarding.SendAt's
// clamp): `from` itself, else the first whole minute after it.
func firstOpenMinute(from time.Time, loc *time.Location, w onboarding.SendWindow) time.Time {
	open := func(t time.Time) bool {
		local := t.In(loc)
		minutes := local.Hour()*60 + local.Minute()
		return w.StartHour*60+w.StartMinute <= minutes && minutes <= w.EndHour*60+w.EndMinute
	}
	if open(from) {
		return from
	}
	t := from.Truncate(time.Minute).Add(time.Minute)
	for !open(t) {
		t = t.Add(time.Minute)
	}
	return t
}

func loadZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("%s: %s", name, err)
	}
	return loc
}

// A step the one-email-a-week rule defers runs again once, and then goes
// ahead: at the send hour on the day the gap after the last campaign email
// ends, or at the gap's end when that is later (inside the reader's send
// window, else at the window's next opening). The deferral went to that send
// hour alone. It has already passed when the gap ends later in the day, so
// the step ran again every minute until the gap ended: up to about 1,600
// deferred runs a day, against 0 to 16 sends.
func TestGapDeferralRunsAgainOnceWhenTheGapEnds(t *testing.T) {
	s := DefaultSchedule
	tokyo := loadZone(t, "Asia/Tokyo")
	berlin := loadZone(t, "Europe/Berlin")
	newYork := loadZone(t, "America/New_York")
	us, ok := onboarding.CountrySendZone("US")
	if !ok {
		t.Fatal("no zone for US")
	}
	if w := us.Window(onboarding.SendWindow{StartHour: 9, EndHour: 20}); w.StartHour != 15 || w.EndHour != 20 {
		t.Fatalf("the US window is %+v, the cases below assume 15:00-20:00 New York time", w)
	}
	at := func(loc *time.Location, day, hour, minute, second int) time.Time {
		return time.Date(2026, 11, day, hour, minute, second, 0, loc)
	}
	for _, c := range []struct {
		name     string
		zone     onboarding.SendZone
		lastSend time.Time
		firstRun time.Time
		want     time.Time
	}{
		{
			// the scan runs at 02:30 UTC, past 10:00 in Tokyo, so R1 went at
			// 11:31; R2 runs a week later at 10:00 and waits until 11:31
			name:     "R2 after an R1 the scan placed late",
			zone:     onboarding.ZoneSendZone(tokyo),
			lastSend: at(tokyo, 20, 11, 31, 20),
			firstRun: at(tokyo, 27, 10, 0, 2),
			want:     at(tokyo, 27, 11, 31, 20),
		},
		{
			name:     "the gap ends in the afternoon",
			zone:     onboarding.ZoneSendZone(berlin),
			lastSend: at(berlin, 20, 15, 0, 0),
			firstRun: at(berlin, 27, 10, 0, 2),
			want:     at(berlin, 27, 15, 0, 0),
		},
		{
			// the window closes at 20:00: the next morning, never at night
			name:     "the gap ends at night",
			zone:     onboarding.ZoneSendZone(berlin),
			lastSend: at(berlin, 20, 20, 30, 0),
			firstRun: at(berlin, 27, 10, 0, 2),
			want:     at(berlin, 28, 9, 0, 0),
		},
		{
			// another campaign email went two days after the one a week ago
			name:     "the gap ends days later",
			zone:     onboarding.ZoneSendZone(berlin),
			lastSend: at(berlin, 22, 15, 0, 0),
			firstRun: at(berlin, 27, 10, 0, 2),
			want:     at(berlin, 29, 15, 0, 0),
		},
		{
			// a reader known only by country: the window is 15:00-20:00 in
			// New York so that it is daytime in every US zone, and the step
			// waits for the next day's opening there, not 09:00
			name:     "the gap ends after the window a country leaves",
			zone:     us,
			lastSend: at(newYork, 20, 20, 30, 0),
			firstRun: at(newYork, 27, 15, 0, 2),
			want:     at(newYork, 28, 15, 0, 0),
		},
		{
			// R1 and R2 both at 10:00, R2's run seconds before the gap ends:
			// a minute on, as before
			name:     "the gap ends seconds after the run",
			zone:     onboarding.ZoneSendZone(berlin),
			lastSend: at(berlin, 20, 10, 0, 20),
			firstRun: at(berlin, 27, 10, 0, 2),
			want:     at(berlin, 27, 10, 1, 2),
		},
		{
			// the gap ends before that day's send hour: the send hour, as
			// before
			name:     "the gap ends before the send hour",
			zone:     onboarding.ZoneSendZone(berlin),
			lastSend: at(berlin, 20, 7, 30, 0),
			firstRun: at(berlin, 26, 10, 0, 2),
			want:     at(berlin, 27, 10, 0, 0),
		},
	} {
		deferredRuns, scheduled, err := runDeferredStep(c.lastSend, c.zone, s, c.firstRun)
		if err != nil {
			t.Errorf("%s: %s", c.name, err)
			continue
		}
		if len(deferredRuns) != 1 || !scheduled.Equal(c.want) {
			t.Errorf("%s: deferred %d times, then went ahead at %s; want once, then at %s",
				c.name, len(deferredRuns), scheduled.In(c.zone.Loc()), c.want.In(c.zone.Loc()))
		}
	}
}

// Wherever the gap ends, in every kind of send zone and across the October
// and November daylight saving changes, a deferred step runs again exactly
// once: at the first moment the window is open from the latest of the send
// hour on the day the gap ends, the gap's end, and a minute after the run
// that deferred it.
func TestGapDeferralRunsAgainOnceAnywhere(t *testing.T) {
	s := DefaultSchedule
	window, err := onboarding.ParseSendWindow(s.SendWindow)
	if err != nil {
		t.Fatal(err)
	}
	us, ok := onboarding.CountrySendZone("US")
	if !ok {
		t.Fatal("no zone for US")
	}
	zones := []struct {
		name string
		zone onboarding.SendZone
	}{
		{"UTC", onboarding.ZoneSendZone(time.UTC)},
		{"Asia/Tokyo", onboarding.ZoneSendZone(loadZone(t, "Asia/Tokyo"))},
		{"Asia/Kathmandu", onboarding.ZoneSendZone(loadZone(t, "Asia/Kathmandu"))},
		{"Europe/Berlin", onboarding.ZoneSendZone(loadZone(t, "Europe/Berlin"))},
		{"America/New_York", onboarding.ZoneSendZone(loadZone(t, "America/New_York"))},
		{"Australia/Sydney", onboarding.ZoneSendZone(loadZone(t, "Australia/Sydney"))},
		{"US", us},
		{"a frame", onboarding.ActivitySendZone(time.Date(2026, 10, 3, 1, 0, 0, 0, time.UTC), 15, 0)},
	}
	// how long before the gap's end the deferring run is
	leads := []time.Duration{20 * time.Second, 10 * time.Minute, 3 * time.Hour, 27 * time.Hour, 6 * 24 * time.Hour}
	gap := time.Duration(s.MinGapDays) * 24 * time.Hour
	failures, placements, mostDeferrals := 0, 0, 0
	for _, z := range zones {
		name, zone := z.name, z.zone
		w := zone.Window(window)
		// last sends 18-25 October 2026: the gaps end from 25 October to
		// 1 November, across Europe's change (25 October) and the US one
		// (1 November)
		for lastSend := time.Date(2026, 10, 18, 0, 0, 0, 0, time.UTC); lastSend.Before(time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC)); lastSend = lastSend.Add(37 * time.Minute) {
			earliest := lastSend.Add(gap)
			for _, lead := range leads {
				firstRun := earliest.Add(-lead)
				from := SendAtZone(earliest, 0, zone, s, firstRun)
				for _, bound := range []time.Time{earliest, firstRun.Add(time.Minute)} {
					if from.Before(bound) {
						from = bound
					}
				}
				want := firstOpenMinute(from, zone.Loc(), w)
				deferredRuns, scheduled, err := runDeferredStep(lastSend, zone, s, firstRun)
				placements++
				mostDeferrals = max(mostDeferrals, len(deferredRuns))
				if err == nil && len(deferredRuns) == 1 && scheduled.Equal(want) {
					continue
				}
				failures++
				if failures <= 5 {
					t.Errorf("%s: gap ends %s, run at %s: deferred %d times, then went ahead at %s (%v); want once, then at %s",
						name, earliest.In(zone.Loc()), firstRun.In(zone.Loc()), len(deferredRuns), scheduled.In(zone.Loc()), err, want.In(zone.Loc()))
				}
			}
		}
	}
	if 0 < failures {
		t.Errorf("%d of %d placements failed; the most deferrals in a row: %d", failures, placements, mostDeferrals)
	}
}

// A step that keeps finding the gap running backs off: it runs again no
// sooner than a minute after the run that deferred it, doubling with each
// deferral in a row, up to a day. A last send stamped ahead of the clock
// holds a step for one gap at most, not until that stamp's gap ends.
func TestGapDeferralBacksOffAndCaps(t *testing.T) {
	for n, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute} {
		if got := DeferBackoff(n); got != want {
			t.Errorf("backoff after %d deferrals: %s, want %s", n, got, want)
		}
	}
	if got := DeferBackoff(10); got != 1024*time.Minute {
		t.Errorf("backoff after 10 deferrals: %s, want %s", got, 1024*time.Minute)
	}
	for _, n := range []int{11, 64, 1 << 30} {
		if got := DeferBackoff(n); got != DeferRetryMax {
			t.Errorf("backoff after %d deferrals: %s, want the cap %s", n, got, DeferRetryMax)
		}
	}
	if got := DeferBackoff(-1); got != DeferRetryMin {
		t.Errorf("backoff for a negative count: %s, want %s", got, DeferRetryMin)
	}

	s := DefaultSchedule
	gap := time.Duration(s.MinGapDays) * 24 * time.Hour
	window, err := onboarding.ParseSendWindow(s.SendWindow)
	if err != nil {
		t.Fatal(err)
	}
	utc := onboarding.ZoneSendZone(time.UTC)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	// the gap ends a second on, and every run finds it still running
	last := now.Add(-gap + time.Second)
	for n := 0; n <= 12; n++ {
		at, deferred := GapDeferral(&last, n, utc, s, now)
		if want := firstOpenMinute(now.Add(DeferBackoff(n)), time.UTC, window); !deferred || !at.Equal(want) {
			t.Errorf("after %d deferrals: again at %s (deferred %t), want %s", n, at, deferred, want)
		}
	}
	// a last send stamped 30 days ahead: one gap on (12:00, in the window)
	future := now.Add(30 * 24 * time.Hour)
	if at, deferred := GapDeferral(&future, 0, utc, s, now); !deferred || !at.Equal(now.Add(gap)) {
		t.Errorf("a send stamped ahead holds the step until %s (deferred %t), want %s", at, deferred, now.Add(gap))
	}
	// no campaign email yet, or a gap that has just ended: no deferral
	if at, deferred := GapDeferral(nil, 0, utc, s, now); deferred {
		t.Errorf("no last send deferred the step to %s", at)
	}
	over := now.Add(-gap)
	if at, deferred := GapDeferral(&over, 0, utc, s, now); deferred {
		t.Errorf("a gap that just ended deferred the step to %s", at)
	}
}
