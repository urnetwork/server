// SPDX-License-Identifier: MPL-2.0

package onboarding

import (
	"testing"
	"time"
)

// pro_start_d1_14d is email_sequence_2's pre-registered decision metric
// (factury research/email-sequence-2-preregistration-2026-11-30.md): the
// network's first own Pro (FirstProAt) in [cohort+24h, cohort+14d). The edges:
// a first Pro at 23h59m or at exactly 14 days never counts, one at exactly 24h
// or 13d23h59m does; a purchase.completed event alone never counts (it does
// for pro_start_14d); and the column reads only once 14 days have passed.
func TestComputeOutcomesProStartD1To14d(t *testing.T) {
	cohort := time.Date(2026, 11, 20, 15, 30, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time {
		t := cohort.Add(d)
		return &t
	}
	matured := cohort.Add(14 * 24 * time.Hour)
	for _, test := range []struct {
		name       string
		firstPro   *time.Time
		completed  *time.Time
		now        time.Time
		want       bool
		wantPro14d bool
	}{
		{name: "no Pro", now: matured},
		{name: "first Pro in the first day", firstPro: at(23*time.Hour + 59*time.Minute), now: matured, wantPro14d: true},
		{name: "first Pro at exactly 24 h", firstPro: at(24 * time.Hour), now: matured, want: true, wantPro14d: true},
		{name: "first Pro on day 13", firstPro: at(14*24*time.Hour - time.Minute), now: matured, want: true, wantPro14d: true},
		{name: "first Pro at exactly 14 days", firstPro: at(14 * 24 * time.Hour), now: matured},
		{name: "first Pro before the cohort", firstPro: at(-time.Hour), now: matured},
		{name: "a purchase.completed alone", completed: at(3 * 24 * time.Hour), now: matured, wantPro14d: true},
		{name: "a day-3 Pro one minute before maturity", firstPro: at(3 * 24 * time.Hour), now: matured.Add(-time.Minute)},
		{name: "a day-3 Pro at maturity", firstPro: at(3 * 24 * time.Hour), now: matured, want: true, wantPro14d: true},
	} {
		f := cohortFacts(cohort)
		f.FirstProAt = test.firstPro
		if test.completed != nil {
			f.FirstEventAt[EventPurchaseCompleted] = *test.completed
		}
		o := ComputeOutcomes(f, test.now)
		if o.ProStartD1To14d != test.want {
			t.Errorf("%s: pro_start_d1_14d = %t, want %t", test.name, o.ProStartD1To14d, test.want)
		}
		if o.ProStart14d != test.wantPro14d {
			t.Errorf("%s: pro_start_14d = %t, want %t", test.name, o.ProStart14d, test.wantPro14d)
		}
	}
}

// connect_d7_21d is offer_never_connected_1's primary metric: a connection day
// (or connect.first) in [cohort+7d, cohort+21d), comparing whole UTC days as
// retention does, read once 21 days have passed.
func TestComputeOutcomesConnectD7To21d(t *testing.T) {
	// a cohort at midnight UTC makes the whole-day edges exact
	cohort := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	day := func(d int) time.Time { return cohort.Add(time.Duration(d) * 24 * time.Hour).Add(13 * time.Hour) }
	matured := cohort.Add(21 * 24 * time.Hour)
	for _, test := range []struct {
		name  string
		days  []time.Time
		first *time.Time
		now   time.Time
		want  bool
	}{
		{name: "never connected", now: matured},
		{name: "connected on day 6 only", days: []time.Time{day(6)}, now: matured},
		{name: "connected on day 7", days: []time.Time{day(7)}, now: matured, want: true},
		{name: "connected on day 20", days: []time.Time{day(20)}, now: matured, want: true},
		{name: "connected on day 21 only", days: []time.Time{day(21)}, now: matured.Add(48 * time.Hour)},
		{name: "connect.first on day 10", first: func() *time.Time { t := day(10); return &t }(), now: matured, want: true},
		{name: "connect.first on day 2", first: func() *time.Time { t := day(2); return &t }(), now: matured},
		{name: "day 9 before maturity", days: []time.Time{day(9)}, now: matured.Add(-time.Minute)},
	} {
		f := cohortFacts(cohort)
		f.ConnectionDays = test.days
		if test.first != nil {
			f.FirstEventAt[EventConnectFirst] = *test.first
		}
		if got := ComputeOutcomes(f, test.now).ConnectD7To21d; got != test.want {
			t.Errorf("%s: connect_d7_21d = %t, want %t", test.name, got, test.want)
		}
	}
}
