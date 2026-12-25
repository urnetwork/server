package work

import (
	"testing"
	"time"
)

// A run's own length does not stretch the cadence. A run about as long as the
// interval, or one without a start, as a worker of another version may leave,
// still gives the other tasks a gap before the next.
func TestUpdateClientLocationsNextRunAtKeepsTheCadence(t *testing.T) {
	settings := DefaultUpdateClientLocationsSettings()
	startTime := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		startTime time.Time
		now       time.Time
		want      time.Time
	}{
		{startTime: startTime, now: startTime.Add(time.Second), want: startTime.Add(time.Minute)},
		{startTime: startTime, now: startTime.Add(55 * time.Second), want: startTime.Add(time.Minute)},
		{startTime: startTime, now: startTime.Add(58 * time.Second), want: startTime.Add(63 * time.Second)},
		{startTime: startTime, now: startTime.Add(2 * time.Minute), want: startTime.Add(125 * time.Second)},
		{startTime: time.Time{}, now: startTime, want: startTime.Add(5 * time.Second)},
	} {
		if got := updateClientLocationsNextRunAt(c.startTime, c.now, settings); !got.Equal(c.want) {
			t.Errorf("after a run from %s to %s: next at %s, want %s", c.startTime, c.now, got, c.want)
		}
	}
}
