package model

import (
	"testing"
	"time"
)

// A share of a paid period's revenue is whole nano cents, to the nearest, and the whole period's is
// all of it. The first amounts are those that a float64 left a nano cent low.
func TestTeamRevenueShareIsTheNearestNanoCent(t *testing.T) {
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
		if share := teamRevenueShare(test.netRevenue, test.length, test.paidLength); share != test.want {
			t.Errorf("%d over %s of %s: %d, want %d", test.netRevenue, test.length, test.paidLength, share, test.want)
		}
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
					if near := teamRevenueShare(netRevenue, monthEnd.Sub(monthStart), paidLength); month < near-1 || near+1 < month || month < 0 {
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
