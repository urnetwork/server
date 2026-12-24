package monitor

import (
	"testing"
	"time"
)

// A probed location is deleted 7 days after its probe (owner 2026-12-12), so
// the coverage counts an eligible provider whose location is 8 days old as
// unlocated, as it is once the hourly egress sweep has run: in the
// no-location lane, and never a stale location past its deadline. Before, the
// sweep kept a location 28 days, and the coverage counted it a stale location
// a day past its deadline, which paged as a missed deadline. A location 6 days
// old is still a stale location within its deadline.
func TestEgressCoverageCountsALocationPastItsSevenDaysAsNone(t *testing.T) {
	clock := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name       string
		observedAt time.Time
		// no_location_due, stale_location_due, stale_location_expired_due
		want [3]string
	}{
		{name: "8 days old", observedAt: clock.Add(-8 * 24 * time.Hour), want: [3]string{"1", "0", "0"}},
		{name: "6 days old", observedAt: clock.Add(-6 * 24 * time.Hour), want: [3]string{"0", "1", "0"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, row := egressClockFixtureAt(t, clock, egressClockTimes{
				observedAt: test.observedAt,
				// tried 7 hours ago, past the attempt backoff, and measured an
				// hour ago, so its health is fresh
				attemptAt:  clock.Add(-7 * time.Hour),
				measuredAt: clock.Add(-time.Hour),
			}, nil)
			if got := [3]string{row[2], row[3], row[5]}; got != test.want {
				t.Fatalf("no_location_due, stale_location_due, stale_location_expired_due = %v, want %v", got, test.want)
			}
		})
	}
}
