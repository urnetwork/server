package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Which windows say that an account had its free trial: one that ran, runs or was
// paid for afterwards, at any store. None that was cut short, that was paid for, or
// that cannot be told from a refund.
func TestFreeTrialStarted(t *testing.T) {
	day := 24 * time.Hour
	networkId := server.NewId()
	start := trialTestStart
	stripeTrial := func() *TrialRenewalRow {
		return &TrialRenewalRow{
			NetworkId:     networkId,
			Market:        SubscriptionMarketStripe,
			TransactionId: "in_synthetic_trial",
			StartTime:     start,
			EndTime:       start.Add(44 * day),
			PaidEndTime:   trialTestTime(start.Add(14 * day)),
		}
	}
	stripeYear := func() *TrialRenewalRow {
		return &TrialRenewalRow{
			NetworkId:     networkId,
			Market:        SubscriptionMarketStripe,
			TransactionId: "in_synthetic_year",
			StartTime:     start.Add(14 * day),
			EndTime:       start.Add(410 * day),
			PaidEndTime:   trialTestTime(start.Add(380 * day)),
			NetRevenue:    38_000_000_000,
		}
	}
	playTrial := func() *TrialRenewalRow {
		return &TrialRenewalRow{
			NetworkId:     networkId,
			Market:        SubscriptionMarketGoogle,
			PurchaseToken: "synthetic-play",
			StartTime:     start,
			EndTime:       start.Add(15 * day),
			PaidEndTime:   trialTestTime(start.Add(14 * day)),
			NetRevenue:    1_000_000,
		}
	}
	playMonth := func() *TrialRenewalRow {
		row := playTrial()
		row.EndTime, row.PaidEndTime, row.NetRevenue = start.Add(32*day), trialTestTime(start.Add(31*day)), 4_250_000_000
		return row
	}
	cut := func(row *TrialRenewalRow) *TrialRenewalRow {
		row.EndTime = start.Add(10 * day)
		return row
	}
	appleYear := appleTrialTestRow(networkId, start)
	appleYear.PriceMilliunits, appleYear.EndTime = trialTestPrice(39_990), start.Add(366*day)
	appleCut := cut(appleTrialTestRow(networkId, start))
	appleCut.PaidEndTime = trialTestTime(start.Add(14 * day))
	playUnknown := playTrial()
	playUnknown.PaidEndTime = nil
	reconciled := stripeTrial()
	reconciled.ReconcileCredited = true
	// the rest of a plan that moved here from an account that is gone records no
	// revenue, and is as short as a trial when the period was nearly over
	appleMoved := appleTrialTestRow(networkId, start)
	appleMoved.PriceMilliunits, appleMoved.NetRevenue = trialTestPrice(4_990), 0
	appleTrialMoved := appleTrialTestRow(networkId, start)
	appleTrialMoved.NetRevenue = 0
	playMoved := playTrial()
	playMoved.NetRevenue = 0

	for name, entry := range map[string]struct {
		rows []*TrialRenewalRow
		want bool
	}{
		"nothing":                              {nil, false},
		"a Stripe trial":                       {[]*TrialRenewalRow{stripeTrial()}, true},
		"a Stripe trial, paid since":           {[]*TrialRenewalRow{stripeTrial(), stripeYear()}, true},
		"an App Store trial":                   {[]*TrialRenewalRow{appleTrialTestRow(networkId, start)}, true},
		"a Play trial":                         {[]*TrialRenewalRow{playTrial()}, true},
		"a trial after a paid plan":            {[]*TrialRenewalRow{appleYear, playTrial()}, true},
		"a year paid at Stripe":                {[]*TrialRenewalRow{stripeYear()}, false},
		"a year paid at the App Store":         {[]*TrialRenewalRow{appleYear}, false},
		"a month paid at Play":                 {[]*TrialRenewalRow{playMonth()}, false},
		"a month at Play, paid back":           {[]*TrialRenewalRow{cut(playMonth())}, false},
		"a Stripe trial whose card was not it": {[]*TrialRenewalRow{cut(stripeTrial())}, false},
		"an App Store trial that was revoked":  {[]*TrialRenewalRow{appleCut}, false},
		"a Play window that may have been cut": {[]*TrialRenewalRow{playUnknown}, false},
		"a payment sheet that was left":        {[]*TrialRenewalRow{reconciled}, false},
		"the rest of a moved App Store month":  {[]*TrialRenewalRow{appleMoved}, false},
		"the rest of a moved App Store trial":  {[]*TrialRenewalRow{appleTrialMoved}, false},
		"the rest of a moved Play period":      {[]*TrialRenewalRow{playMoved}, false},
	} {
		if got := freeTrialStarted(entry.rows); got != entry.want {
			t.Errorf("%s: a free trial started = %t, want %t", name, got, entry.want)
		}
	}
}
