package model

import (
	"testing"
	"time"
)

// A share of a paid period's revenue is whole nano cents, to the nearest, and the whole period's is
// all of it. The first amounts are those that a float64 left a nano cent low.
func TestPaidRevenueShareIsTheNearestNanoCent(t *testing.T) {
	const day = 24 * time.Hour
	for _, test := range []struct {
		netRevenue NanoCents
		length     time.Duration
		paidLength time.Duration
		want       NanoCents
	}{
		// a first period that runs from the payment to midnight
		{161_000_000, 30_288 * time.Second, 30_288 * time.Second, 161_000_000},
		{161_000_000, 119_195 * time.Second, 119_195 * time.Second, 161_000_000},
		{3_500_000_000_000, 365 * day, 365 * day, 3_500_000_000_000},
		{7_000_000_000_000, 365 * day, 365 * day, 7_000_000_000_000},
		// the month after a year or a month that was paid
		{161_000_000, 31 * day, 365 * day, 13_673_973},
		{9_800_000_000_000, 28 * day, 30 * day, 9_146_666_666_667},
		{9_800_000_000_000, 31 * day, 30 * day, 10_126_666_666_667},
		// the product is past an int64's end
		{9_000_000_000_000_000_000, 365 * day, 365 * day, 9_000_000_000_000_000_000},
		// a half goes up
		{1, 1, 2, 1},
		{1, 1, 3, 0},
		// no revenue, and no period
		{0, day, day, 0},
		{-161_000_000, day, day, 0},
		{161_000_000, 0, day, 0},
		{161_000_000, day, 0, 0},
	} {
		if share := paidRevenueShare(test.netRevenue, test.length, test.paidLength); share != test.want {
			t.Errorf("%d over %s of %s: %d, want %d", test.netRevenue, test.length, test.paidLength, share, test.want)
		}
	}
}

// The cycles of a paid Pro period add up to its revenue, and a cycle that is the whole period has all of it. The first
// amount is the App Store's month at 4.99 USD less its fee, which a float64 left a nano cent low.
func TestProCyclesAddUpToThePeriodsRevenue(t *testing.T) {
	for _, test := range []struct {
		netRevenue NanoCents
		start      string
		end        string
		cycleCount int
	}{
		{3_992_000_000, "2026-11-05T00:00:00Z", "2026-12-05T00:00:00Z", 1},
		{3_992_000_000, "2026-06-10T07:30:00Z", "2026-07-10T07:30:00Z", 1},
		{28_000_000_000, "2026-03-15T08:00:00Z", "2027-03-15T08:00:00Z", 12},
		{161_000_000, "2026-01-31T10:30:00Z", "2027-01-31T10:30:00Z", 12},
		{7, "2027-08-31T00:00:00Z", "2028-08-31T00:00:00Z", 12},
	} {
		periods := []ProPaidPeriod{{StartTime: cycleTime(test.start), EndTime: cycleTime(test.end), NetRevenue: test.netRevenue}}
		sum, cycleCount := NanoCents(0), 0
		for head, now := (time.Time{}), periods[0].StartTime; ; {
			cycle, ok := NextProCycle(periods, head, now)
			if !ok {
				break
			}
			sum += proCycleSubsidyNetRevenue(periods, cycle)
			cycleCount += 1
			head, now = cycle.EndTime, cycle.EndTime.Add(time.Minute)
		}
		if sum != test.netRevenue || cycleCount != test.cycleCount {
			t.Errorf("%d from %s to %s: %d cycles add up to %d", test.netRevenue, test.start, test.end, cycleCount, sum)
		}
	}

	// a cycle over parts of two markets' periods has each one's part, and none of a period beside it
	periods := []ProPaidPeriod{
		{StartTime: cycleTime("2026-11-01T00:00:00Z"), EndTime: cycleTime("2026-11-11T00:00:00Z"), NetRevenue: 1_000},
		{StartTime: cycleTime("2026-11-06T00:00:00Z"), EndTime: cycleTime("2026-11-26T00:00:00Z"), NetRevenue: 4_000},
		{StartTime: cycleTime("2026-12-06T00:00:00Z"), EndTime: cycleTime("2026-12-26T00:00:00Z"), NetRevenue: 9_000},
		{StartTime: cycleTime("2026-11-06T00:00:00Z"), EndTime: cycleTime("2026-11-26T00:00:00Z"), NetRevenue: -4_000},
	}
	cycle := ProCycle{StartTime: cycleTime("2026-11-06T00:00:00Z"), EndTime: cycleTime("2026-12-06T00:00:00Z")}
	if got := proCycleSubsidyNetRevenue(periods, cycle); got != 4_500 {
		t.Errorf("a cycle over parts of two periods has %d, want 4500", got)
	}

	// a refund cut the App Store's month short, so the cycle from the refund on has the Stripe months' parts alone
	paidEnd, refundedAt := cycleTime("2026-12-01T00:00:00Z"), cycleTime("2026-11-20T00:00:00Z")
	stripeEnd, stripeNextEnd := cycleTime("2026-12-05T00:00:00Z"), cycleTime("2027-01-05T00:00:00Z")
	periods = proPaidPeriods([]proRenewalRow{
		{startTime: cycleTime("2026-11-01T00:00:00Z"), endTime: refundedAt, paidEndTime: &paidEnd, market: SubscriptionMarketApple, netRevenue: 3_992_000_000},
		{startTime: cycleTime("2026-11-05T00:00:00Z"), endTime: stripeEnd, paidEndTime: &stripeEnd, market: SubscriptionMarketStripe, netRevenue: 3_500_000_000},
		{startTime: stripeEnd, endTime: stripeNextEnd, paidEndTime: &stripeNextEnd, market: SubscriptionMarketStripe, netRevenue: 3_500_000_000},
	})
	cycle = ProCycle{StartTime: refundedAt, EndTime: cycleTime("2026-12-20T00:00:00Z")}
	if got, want := proCycleSubsidyNetRevenue(periods, cycle), NanoCents(1_750_000_000+1_693_548_387); got != want {
		t.Errorf("a cycle after a refund has %d, want %d", got, want)
	}
}

// The months of a paid period add up to its revenue, each within a nano cent of its own share.
func TestTeamSeatMonthsAddUpToThePeriodsRevenue(t *testing.T) {
	for _, netRevenue := range []NanoCents{1, 7, 161_000_000, 3_500_000_000_000, 7_000_000_000_001} {
		for _, start := range []time.Time{
			time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2027, 8, 31, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 12, 30, 15, 35, 12, 345, time.UTC),
		} {
			for _, seat := range []*TeamSeat{
				{YearTerm: true, PeriodStartTime: start, PeriodEndTime: start.AddDate(1, 0, 0)},
				{PeriodStartTime: start, PeriodEndTime: start.AddDate(0, 0, 30)},
				{PeriodStartTime: start, PeriodEndTime: start.Add(30_288 * time.Second)},
			} {
				paidLength := seat.PeriodEndTime.Sub(seat.PeriodStartTime)
				sum, monthCount := NanoCents(0), 0
				for at := seat.PeriodStartTime; at.Before(seat.PeriodEndTime); monthCount += 1 {
					monthStart, monthEnd, ok := teamSeatMonth(seat, at)
					if !ok || !monthStart.Equal(at) {
						t.Fatalf("the month at %s of %+v: %s, %t", at, seat, monthStart, ok)
					}
					month := teamSeatMonthRevenue(seat, netRevenue, monthStart, monthEnd)
					if near := paidRevenueShare(netRevenue, monthEnd.Sub(monthStart), paidLength); month < near-1 || near+1 < month || month < 0 {
						t.Errorf("%d over %s, the month from %s: %d, its own share is %d", netRevenue, paidLength, monthStart, month, near)
					}
					sum += month
					at = monthEnd
				}
				if sum != netRevenue || seat.YearTerm && monthCount != 12 || !seat.YearTerm && monthCount != 1 {
					t.Errorf("%d over %s: %d months add up to %d", netRevenue, paidLength, monthCount, sum)
				}
			}
		}
	}
}
