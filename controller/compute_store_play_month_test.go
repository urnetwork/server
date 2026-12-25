package controller

// What a Play replacement's first period says of its month (DESIGN-COMPUTE §48.6; TIER-2): a whole month paid from its
// start, which Play may end seconds short of the calendar's, or the rest of the month of the plan it replaced, whose
// billing date it keeps, at the ends of months as in their middle.

import (
	"testing"
	"time"
)

func TestComputePlayMonthPaidWholeOrTheRestOfOne(t *testing.T) {
	at := func(text string) time.Time {
		moment, err := time.Parse(time.RFC3339, text)
		if err != nil {
			t.Fatal(err)
		}
		return moment
	}
	drift := DefaultComputePlayStoreSettings().MonthDriftMax
	for _, c := range []struct {
		name     string
		oldStart string
		start    string
		end      string
		// when the month the replacement is the rest of began, "" for a month of its own
		monthStart string
	}{
		{"a month from the 31st, which ends on the 28th", "2027-01-10T12:00:00Z", "2027-01-31T12:00:00Z", "2027-02-28T12:00:00Z", ""},
		{"a month from the 30th, to the last of a leap February", "2028-01-10T12:00:00Z", "2028-01-30T12:00:00Z", "2028-02-29T12:00:00Z", ""},
		{"a month Play ends two seconds short", "2027-05-01T08:00:00Z", "2027-05-20T12:00:00Z", "2027-06-20T11:59:58Z", ""},
		{"a month with what was left of the old one added", "2027-05-01T08:00:00Z", "2027-05-20T12:00:00Z", "2027-07-01T08:00:00Z", ""},
		{"the billing date kept", "2027-05-05T12:00:00Z", "2027-05-20T08:00:00Z", "2027-06-05T12:00:00Z", "2027-05-05T12:00:00Z"},
		{"kept over a new year, after renewals", "2026-10-20T12:00:00Z", "2027-01-05T08:00:00Z", "2027-01-20T12:00:00Z", "2026-12-20T12:00:00Z"},
		{"kept to the 28th by a plan of the 31st", "2027-01-31T12:00:00Z", "2027-02-10T08:00:00Z", "2027-02-28T12:00:00Z", "2027-01-31T12:00:00Z"},
		{"kept to the 31st, changed on the 2nd", "2027-01-31T12:00:00Z", "2027-03-02T08:00:00Z", "2027-03-31T12:00:00Z", "2027-02-28T12:00:00Z"},
		{"kept, changed within the minute it was bought", "2027-05-05T12:00:00Z", "2027-05-05T12:00:40Z", "2027-06-05T12:00:00Z", "2027-05-05T12:00:00Z"},
		{"the same, which Play ends two seconds short", "2027-05-05T12:00:00Z", "2027-05-05T12:00:40Z", "2027-06-05T11:59:58Z", "2027-05-05T12:00:00Z"},
		{"kept by a plan that kept it itself", "2027-05-15T08:00:00Z", "2027-05-25T08:00:00Z", "2027-06-05T12:00:00Z", "2027-05-05T12:00:00Z"},
	} {
		monthStart, kept := computePlayKeptMonth(at(c.oldStart), at(c.start), at(c.end), drift)
		if kept != (c.monthStart != "") || kept && !monthStart.Equal(at(c.monthStart)) {
			t.Errorf("%s: the billing date is kept %t, the month from %s, want from %q", c.name, kept, monthStart.Format(time.RFC3339), c.monthStart)
		}
	}
	// a renewed month of a plan of the 31st begins where the one before ended
	start, end, err := computePlayPaidPeriod(&computePlaySubscription{PlaySubscription: PlaySubscription{
		StartTime: "2027-01-31T12:00:00Z", LineItems: []*PlaySubscriptionPurchaseLineItem{{ExpiryTime: "2027-03-31T12:00:00Z"}},
	}})
	if err != nil || !start.Equal(at("2027-02-28T12:00:00Z")) || !end.Equal(at("2027-03-31T12:00:00Z")) {
		t.Errorf("the month to March 31 is %s to %s, %v", start, end, err)
	}
}
