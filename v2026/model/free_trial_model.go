package model

// Whether an account had its free trial (owner, 2026-12-22: each account gets one,
// whatever card is used). The store windows of its Pro say so, for every store.

import (
	"context"

	"github.com/urnetwork/server/v2026"
)

// The stores that sell a plan with a free trial.
var freeTrialMarkets = []string{SubscriptionMarketApple, SubscriptionMarketGoogle, SubscriptionMarketStripe}

// NetworkHadFreeTrial is whether a free trial of the network's started, at any
// store, running or over.
func NetworkHadFreeTrial(ctx context.Context, networkId server.Id) bool {
	return freeTrialStarted(queryTrialRenewalRows(
		ctx,
		`
				WHERE
					renewal.network_id = $2 AND
					renewal.subscription_type = 'supporter' AND
					renewal.market = ANY($3::text[])
		`,
		networkId,
		freeTrialMarkets,
	))
}

// freeTrialStarted is whether the windows of one network hold a free trial. A window
// that was cut short says nothing: a refund cuts a paid period, and the refusal of a
// card cuts a trial that did not start. Nor does a Play window without its paid end,
// which may have been cut. Nor, on purpose, does the rest of a plan that moved here from
// an account that is gone: it records no revenue, and a trial in it was that account's.
// An account is not refused a trial on a guess.
func freeTrialStarted(rows []*TrialRenewalRow) bool {
	whole := []*TrialRenewalRow{}
	for _, row := range rows {
		if row == nil || row.PaidEndTime != nil && row.EndTime.Before(*row.PaidEndTime) {
			continue
		}
		if row.Market == SubscriptionMarketGoogle && row.PaidEndTime == nil {
			continue
		}
		whole = append(whole, row)
	}
	return 0 < len(ClassifyTrialWindows(whole))
}
