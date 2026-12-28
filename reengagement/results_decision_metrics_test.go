// SPDX-License-Identifier: MPL-2.0

package reengagement

import (
	"testing"
	"time"
)

// reactivation_14d (reengage_never_1) and trial_to_paid_35d (reengage_trial_1)
// follow the other windows: open at the step, closed at their end, counting
// nothing before they close. trial_to_paid_35d reads the paid period starts,
// never PaidStarts: a store trial window carries a placeholder revenue and is
// one of PaidStarts, and a Google Play charge begins at the trial's end, not
// at its window's start.
func TestComputeEpisodeOutcomesDecisionMetrics(t *testing.T) {
	step := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	d := func(days float64) time.Time { return step.Add(time.Duration(days * 24 * float64(time.Hour))) }
	// a connection day as connect.day keeps it: the day's start
	day := func(days int) time.Time {
		return step.Truncate(24 * time.Hour).Add(time.Duration(days) * 24 * time.Hour)
	}
	matured := d(36)
	for _, c := range []struct {
		name        string
		connect     []time.Time
		paid        []time.Time
		paidPeriods []time.Time
		now         time.Time
		react14     bool
		trialToPaid bool
	}{
		{name: "nothing", now: matured},
		{name: "a connection on the day 14 days after", connect: []time.Time{day(14)}, now: matured, react14: true},
		{name: "a connection on day 15", connect: []time.Time{day(15)}, now: matured},
		{name: "a connection the day before the step", connect: []time.Time{day(-1)}, now: matured},
		{name: "a connection on the step's day", connect: []time.Time{day(0)}, now: matured, react14: true},
		{name: "a day-3 connection before 14 days closed", connect: []time.Time{day(3)}, now: d(14).Add(-time.Second)},
		{name: "a paid period exactly 35 days after", paidPeriods: []time.Time{d(35)}, now: matured, trialToPaid: true},
		{name: "a paid period just past 35 days", paidPeriods: []time.Time{d(35).Add(time.Second)}, now: matured},
		{name: "a paid period at the step itself", paidPeriods: []time.Time{step}, now: matured},
		{name: "a day-12 paid period before 35 days closed", paidPeriods: []time.Time{d(12)}, now: d(35).Add(-time.Second)},
		// a store trial's extra window is a PaidStart but no paid period
		{name: "a placeholder window only", paid: []time.Time{d(2)}, now: matured},
	} {
		got := ComputeEpisodeOutcomes(EpisodeFacts{FirstStepAt: step, ConnectDays: c.connect, PaidStarts: c.paid, PaidPeriodStarts: c.paidPeriods}, DefaultResultsSettings(), c.now)
		if got.Reactivation14d != c.react14 || got.TrialToPaid35d != c.trialToPaid {
			t.Errorf("%s: reactivation_14d %t trial_to_paid_35d %t, want %t %t", c.name, got.Reactivation14d, got.TrialToPaid35d, c.react14, c.trialToPaid)
		}
	}
}
