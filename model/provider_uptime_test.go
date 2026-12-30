package model

import (
	"maps"
	"testing"
	"time"
)

// The live connection that started hoursAgo before now.
func uptimeTestConnection(now time.Time, hoursAgo float64) *connectionInterval {
	return &connectionInterval{
		connectTime: now.Add(-time.Duration(hoursAgo * float64(time.Hour))),
		connected:   true,
	}
}

// The connection that was up from fromHoursAgo to toHoursAgo before now.
func uptimeTestClosedConnection(now time.Time, fromHoursAgo float64, toHoursAgo float64) *connectionInterval {
	interval := uptimeTestConnection(now, fromHoursAgo)
	disconnectTime := now.Add(-time.Duration(toHoursAgo * float64(time.Hour)))
	interval.disconnectTime = &disconnectTime
	return interval
}

// A moment in which a provider has several connections is counted once, in the
// total, in its hour and in its day.
func TestProviderUptimeCountsOverlappingConnectionsOnce(t *testing.T) {
	now := time.Date(2026, 3, 10, 6, 0, 0, 0, time.UTC)
	windowStart := now.Add(-24 * time.Hour)

	tests := []struct {
		name      string
		intervals []*connectionInterval
		hours     float64
		dayHours  map[string]float64
	}{
		{
			name: "three connections through the whole window",
			intervals: []*connectionInterval{
				uptimeTestConnection(now, 30),
				uptimeTestConnection(now, 24),
				uptimeTestConnection(now, 48),
			},
			hours:    24,
			dayHours: map[string]float64{"2026-03-09": 18, "2026-03-10": 6},
		},
		{
			name: "a second connection inside the first",
			intervals: []*connectionInterval{
				uptimeTestConnection(now, 10),
				uptimeTestClosedConnection(now, 8, 7),
			},
			hours:    10,
			dayHours: map[string]float64{"2026-03-09": 4, "2026-03-10": 6},
		},
		{
			name: "a connection that takes over before the first ends, listed first",
			intervals: []*connectionInterval{
				uptimeTestConnection(now, 3),
				uptimeTestClosedConnection(now, 5, 2),
			},
			hours:    5,
			dayHours: map[string]float64{"2026-03-10": 5},
		},
		{
			name: "a connection that starts as the first ends",
			intervals: []*connectionInterval{
				uptimeTestClosedConnection(now, 4, 2),
				uptimeTestConnection(now, 2),
			},
			hours:    4,
			dayHours: map[string]float64{"2026-03-10": 4},
		},
		{
			name: "a gap between two connections stays a gap",
			intervals: []*connectionInterval{
				uptimeTestClosedConnection(now, 5, 4),
				uptimeTestConnection(now, 1),
			},
			hours:    2,
			dayHours: map[string]float64{"2026-03-10": 2},
		},
		{
			name: "a connection that never came up counts nothing",
			intervals: []*connectionInterval{
				{connectTime: now.Add(-5 * time.Hour)},
				uptimeTestConnection(now, 1),
			},
			hours:    1,
			dayHours: map[string]float64{"2026-03-10": 1},
		},
		{
			name:      "no connection",
			intervals: nil,
			hours:     0,
			dayHours:  map[string]float64{},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if hours := uptimeHours(test.intervals, windowStart, now); hours != test.hours {
				t.Errorf("uptime = %v hours, want %v", hours, test.hours)
			}

			minutes := float64(0)
			for hour, hourMinutes := range uptimeByHour(test.intervals, windowStart, now) {
				if 60 < hourMinutes {
					t.Errorf("hour %s has %v minutes up", hour, hourMinutes)
				}
				minutes += hourMinutes
			}
			if minutes != 60*test.hours {
				t.Errorf("the hours hold %v minutes, want %v", minutes, 60*test.hours)
			}

			dayHours := map[string]float64{}
			addUptimeHoursPerDay(dayHours, test.intervals, windowStart, now)
			if !maps.Equal(dayHours, test.dayHours) {
				t.Errorf("the days hold %v, want %v", dayHours, test.dayHours)
			}
		})
	}
}

// The network's day adds the uptime of its providers: only the connections of
// one provider are one uptime.
func TestProviderUptimePerDayAddsEachProvider(t *testing.T) {
	now := time.Date(2026, 3, 10, 6, 0, 0, 0, time.UTC)
	windowStart := now.Add(-24 * time.Hour)

	dayHours := map[string]float64{}
	for range 2 {
		addUptimeHoursPerDay(dayHours, []*connectionInterval{
			uptimeTestConnection(now, 4),
			uptimeTestConnection(now, 3),
		}, windowStart, now)
	}
	if want := (map[string]float64{"2026-03-10": 8}); !maps.Equal(dayHours, want) {
		t.Errorf("the days hold %v, want %v", dayHours, want)
	}
}
