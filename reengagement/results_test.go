// SPDX-License-Identifier: MPL-2.0

package reengagement

import (
	"testing"
	"time"
)

// Each window is open at the first step and closed at its end: an event at the
// step itself is not "after" it, one exactly at the end counts, and a window
// that has not closed at rollup time counts nothing. A connection day (the
// day's start, as connect.day keeps it) counts when any of the day falls in a
// window: the step's own day counts, and so does the day a window ends on.
func TestComputeEpisodeOutcomesWindows(t *testing.T) {
	step := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	d := func(days float64) time.Time { return step.Add(time.Duration(days * 24 * float64(time.Hour))) }
	day := func(days int) time.Time {
		return step.Truncate(24 * time.Hour).Add(time.Duration(days) * 24 * time.Hour)
	}
	matured := d(91)

	for _, c := range []struct {
		name    string
		connect []time.Time
		paid    []time.Time
		want    EpisodeOutcomes
	}{
		{"nothing after the step", nil, nil, EpisodeOutcomes{}},
		{"a connection the day before the step", []time.Time{day(-1)}, nil, EpisodeOutcomes{}},
		{"a connection on the step's day", []time.Time{day(0)}, nil,
			EpisodeOutcomes{Reactivation7d: true, Reactivation14d: true, Reactivation30d: true, Reactivation90d: true}},
		{"a connection on the day 7 days after", []time.Time{day(7)}, nil,
			EpisodeOutcomes{Reactivation7d: true, Reactivation14d: true, Reactivation30d: true, Reactivation90d: true}},
		{"a connection on the day 8 days after", []time.Time{day(8)}, nil,
			EpisodeOutcomes{Reactivation14d: true, Reactivation30d: true, Reactivation90d: true}},
		{"a connection on the day 30 days after", []time.Time{day(30)}, nil,
			EpisodeOutcomes{Reactivation30d: true, Reactivation90d: true}},
		{"a connection on day 31", []time.Time{day(31)}, nil, EpisodeOutcomes{Reactivation90d: true}},
		{"a connection on day 59", []time.Time{day(59)}, nil, EpisodeOutcomes{Reactivation90d: true}},
		{"a connection on day 60, whose end is past 60 days", []time.Time{day(60)}, nil, EpisodeOutcomes{Retention90d: true, Reactivation90d: true}},
		{"a connection on the day 90 days after", []time.Time{day(90)}, nil, EpisodeOutcomes{Retention90d: true, Reactivation90d: true}},
		{"a connection on day 91", []time.Time{day(91)}, nil, EpisodeOutcomes{}},
		{"a paid window at the step itself", nil, []time.Time{step}, EpisodeOutcomes{}},
		{"a paid window 30 days after", nil, []time.Time{d(30)}, EpisodeOutcomes{ProRestart30d: true}},
		{"a paid window past 30 days", nil, []time.Time{d(30).Add(time.Second)}, EpisodeOutcomes{}},
	} {
		// every stream's episode is measured on its 90 days
		c.want.Measured = MeasureReactivation90d
		got := ComputeEpisodeOutcomes(EpisodeFacts{FirstStepAt: step, ConnectDays: c.connect, PaidStarts: c.paid}, DefaultResultsSettings(), matured)
		if got != c.want {
			t.Errorf("%s: outcomes = %+v, want %+v", c.name, got, c.want)
		}
	}
}

// The windows close one by one; the episode's own events never wait.
func TestComputeEpisodeOutcomesMaturity(t *testing.T) {
	step := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	d := func(days float64) time.Time { return step.Add(time.Duration(days * 24 * float64(time.Hour))) }
	f := EpisodeFacts{
		FirstStepAt:    step,
		Sent:           true,
		Delivered:      true,
		LandingClicked: true,
		Answered:       true,
		Kept:           true,
		Unsubscribed:   true,
		Complained:     true,
		Bounced:        true,
		ConnectDays:    []time.Time{d(2), d(75)},
		PaidStarts:     []time.Time{d(10)},
	}
	always := EpisodeOutcomes{
		Sent: true, Delivered: true, LandingClicked: true, ReasonAnswered: true, Kept: true,
		Unsubscribe: true, Complaint: true, HardBounce: true,
		Measured: MeasureReactivation90d,
	}
	for _, c := range []struct {
		now  time.Time
		want func(EpisodeOutcomes) EpisodeOutcomes
	}{
		{step, func(o EpisodeOutcomes) EpisodeOutcomes { return o }},
		{d(7).Add(-time.Second), func(o EpisodeOutcomes) EpisodeOutcomes { return o }},
		{d(7), func(o EpisodeOutcomes) EpisodeOutcomes { o.Reactivation7d = true; return o }},
		{d(14), func(o EpisodeOutcomes) EpisodeOutcomes { o.Reactivation7d, o.Reactivation14d = true, true; return o }},
		{d(30), func(o EpisodeOutcomes) EpisodeOutcomes {
			o.Reactivation7d, o.Reactivation14d, o.Reactivation30d, o.ProRestart30d = true, true, true, true
			return o
		}},
		{d(90).Add(-time.Second), func(o EpisodeOutcomes) EpisodeOutcomes {
			o.Reactivation7d, o.Reactivation14d, o.Reactivation30d, o.ProRestart30d = true, true, true, true
			return o
		}},
		{d(90), func(o EpisodeOutcomes) EpisodeOutcomes {
			o.Reactivation7d, o.Reactivation14d, o.Reactivation30d, o.ProRestart30d, o.Retention90d = true, true, true, true, true
			o.Reactivation90d = true
			return o
		}},
	} {
		want := c.want(always)
		if got := ComputeEpisodeOutcomes(f, DefaultResultsSettings(), c.now); got != want {
			t.Errorf("at %s: outcomes = %+v, want %+v", c.now.Sub(step), got, want)
		}
	}

	// the holdout's first step was virtual; it is reported as such
	if !ComputeEpisodeOutcomes(EpisodeFacts{FirstStepAt: step, Virtual: true}, DefaultResultsSettings(), d(1)).Virtual {
		t.Fatalf("a virtual first step lost its arm")
	}
}

// The model loads facts within the horizons, which cover every window whatever
// its length. The windows are the lengths their measures' names say.
func TestResultsHorizonsCoverTheWindows(t *testing.T) {
	day := 24 * time.Hour
	s := DefaultResultsSettings()
	for name, window := range map[string][2]time.Duration{
		"reactivation_7d":       {s.Reactivation7d, 7 * day},
		"reactivation_14d":      {s.Reactivation14d, 14 * day},
		"reactivation_30d":      {s.Reactivation30d, 30 * day},
		"reactivation_90d":      {s.Reactivation90d, 90 * day},
		"pro_restart_30d":       {s.ProRestart30d, 30 * day},
		"trial_to_paid_35d":     {s.TrialToPaid35d, 35 * day},
		"teams_21d":             {s.Teams21d, 21 * day},
		"cli_two_devices_21d":   {s.CliTwoDevices21d, 21 * day},
		"teammates_invited_21d": {s.TeammatesInvited21d, 21 * day},
	} {
		if window[0] != window[1] {
			t.Errorf("%s is %s", name, window[0])
		}
	}
	if s.Retention90dFrom != 60*day || s.Retention90dTo != 90*day {
		t.Errorf("retention_90d covers days 61 through 90, not %s to %s", s.Retention90dFrom, s.Retention90dTo)
	}
	if s.CliDevices != 2 {
		t.Errorf("cli_two_devices_21d counts %d devices", s.CliDevices)
	}
	if s.ConnectHorizon() != 90*day || s.PaidHorizon() != 35*day || s.TeamHorizon() != 21*day {
		t.Errorf("horizons %s, %s, %s", s.ConnectHorizon(), s.PaidHorizon(), s.TeamHorizon())
	}
	// a longer window moves its horizon with it
	s.Reactivation90d, s.ProRestart30d, s.TeammatesInvited21d = 100*day, 50*day, 40*day
	if s.ConnectHorizon() != 100*day || s.PaidHorizon() != 50*day || s.TeamHorizon() != 40*day {
		t.Errorf("widened horizons %s, %s, %s", s.ConnectHorizon(), s.PaidHorizon(), s.TeamHorizon())
	}
	// each call is its own copy
	if DefaultResultsSettings().Reactivation90d != 90*day {
		t.Error("the defaults share state")
	}
}

func TestFirstStepStream(t *testing.T) {
	for step, want := range map[string]string{
		StepR1: StreamLapsed,
		StepR2: StreamLapsed,
		StepN1: StreamNeverActivated,
		StepF1: StreamFix,
		StepW1: StreamWinback,
		StepT1: StreamTrial,
		// the outbound campaigns' first steps
		StepTeamLaunch:     StreamOutbound,
		StepRelaunchBurner: StreamOutbound,
		// a step that opens no episode
		StepR3:          "",
		StepTeamFollow:  "",
		StepRelaunchBot: "",
		"":              "",
		"e1":            "",
	} {
		if got := FirstStepStream(step); got != want {
			t.Errorf("FirstStepStream(%q) = %q, want %q", step, got, want)
		}
	}
}

func TestResultsCursorRoundTrip(t *testing.T) {
	key := ResultsKey{CohortDay: "2026-10-01", Experiment: "reengage_lapsed_1", Variant: "holdout", Stream: StreamLapsed, Platform: "android", Tier: "standard"}
	got, err := DecodeResultsCursor(EncodeResultsCursor(key))
	if err != nil || got != key {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
	// the episodes no experiment covered have an empty experiment and variant
	empty := ResultsKey{CohortDay: "2026-10-01", Stream: StreamWinback, Platform: "web", Tier: "unknown"}
	if got, err := DecodeResultsCursor(EncodeResultsCursor(empty)); err != nil || got != empty {
		t.Fatalf("round trip without an experiment = %+v, %v", got, err)
	}
	if k, err := DecodeResultsCursor(""); err != nil || k != (ResultsKey{}) {
		t.Fatalf("empty cursor = %+v, %v", k, err)
	}
	for _, bad := range []string{
		"!!!",
		"e30",         // {}
		"bm90IGpzb24", // not json
		EncodeResultsCursor(ResultsKey{CohortDay: "2026-13-01"}),
		EncodeResultsCursor(ResultsKey{CohortDay: "yesterday", Experiment: "x"}),
	} {
		if _, err := DecodeResultsCursor(bad); err == nil {
			t.Fatalf("accepted cursor %q", bad)
		}
	}
	// ordering follows the tuple, the empty experiment first
	if !key.Less(ResultsKey{CohortDay: "2026-10-02"}) || key.Less(key) {
		t.Fatalf("Less is not the tuple order")
	}
	if !empty.Less(key) {
		t.Fatalf("Less does not put the empty experiment first")
	}
	a := ResultsKey{CohortDay: "2026-10-01", Experiment: "e", Variant: "v", Stream: StreamFix, Platform: "ios", Tier: "regional"}
	for _, b := range []ResultsKey{
		{CohortDay: "2026-10-01", Experiment: "e", Variant: "v", Stream: StreamLapsed, Platform: "android", Tier: ""},
		{CohortDay: "2026-10-01", Experiment: "e", Variant: "v", Stream: StreamFix, Platform: "linux", Tier: ""},
		{CohortDay: "2026-10-01", Experiment: "e", Variant: "v", Stream: StreamFix, Platform: "ios", Tier: "standard"},
	} {
		if !a.Less(b) || b.Less(a) {
			t.Fatalf("Less(%+v, %+v) is not the tuple order", a, b)
		}
	}
}

func TestNextResultsRollupAt(t *testing.T) {
	for _, c := range []struct {
		now  time.Time
		want time.Time
	}{
		{time.Date(2026, 10, 1, 2, 30, 0, 0, time.UTC), time.Date(2026, 10, 1, 2, 45, 0, 0, time.UTC)},
		{time.Date(2026, 10, 1, 2, 45, 0, 0, time.UTC), time.Date(2026, 10, 2, 2, 45, 0, 0, time.UTC)},
		{time.Date(2026, 10, 1, 23, 59, 0, 0, time.UTC), time.Date(2026, 10, 2, 2, 45, 0, 0, time.UTC)},
		// another zone's clock is read as UTC: 18:00 PDT is 01:00 UTC the next day
		{time.Date(2026, 10, 1, 18, 0, 0, 0, time.FixedZone("PDT", -7*3600)), time.Date(2026, 10, 2, 2, 45, 0, 0, time.UTC)},
	} {
		if got := NextResultsRollupAt(c.now, DefaultResultsSettings()); !got.Equal(c.want) {
			t.Errorf("NextResultsRollupAt(%s) = %s, want %s", c.now, got, c.want)
		}
	}
}
