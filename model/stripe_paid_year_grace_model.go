package model

// A card year credited before the manual-payment grace ran 30 days
// (legacyRenewalGrace) ends a day after its paid period and records no paid end.
// When its renewal fails, the window gets the end and the paid end that a credit
// writes now (controller/subscription_stripe_grace.go), so that Pro stays on
// while the renewal can still be paid. Every reader and every end path then
// treats the two alike.

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// The length of the shortest paid year (legacyPlanDurationSpans).
const stripePaidYearMinDuration = 363 * 24 * time.Hour

// ExtendStripePaidYearGraceInTx moves the end of the network's card year that was
// paid through paidEndTime to graceEndTime, and adds the Pro marker of the moved
// window: no revenue, no data and no cycle. The year's activation balance keeps
// its own end, and its data ends there.
//
// The year is found by its end, a day after paidEndTime, which the caller has
// from the failed renewal: its period starts where the year ended. So a repeated
// event finds nothing more to move, one that comes after the window ran out
// brings Pro back for the rest of the grace, and a window that a refund, a
// dispute or a cancel cut stays cut.
//
// extended is false when nothing moved: the period before the failed renewal was
// a month, a trial or a window that carries its grace already, the grace is over,
// the network was removed, or a manual renewal (days added by hand) runs from the
// window's end through graceEndTime. Those days stay as they are: an end path
// finds a window's marker by its end, which the two would share.
//
// The caller's transaction is ReadCommitted, and the caller refreshes the Pro
// cache once it commits.
func ExtendStripePaidYearGraceInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	paidEndTime time.Time,
	graceEndTime time.Time,
	now time.Time,
) (extended bool) {
	if !now.Before(graceEndTime) {
		return false
	}
	if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
		// the network was removed
		return false
	}
	startTimes := []time.Time{}
	result, err := tx.Query(
		ctx,
		`
			/* stripe-paid-year-grace */
			UPDATE subscription_renewal AS renewal
			SET
				end_time = $5,
				paid_end_time = $4
			WHERE
				renewal.network_id = $1 AND
				renewal.subscription_type = $2 AND
				renewal.market = $3 AND
				renewal.end_time = $6 AND
				renewal.start_time <= $7 AND
				renewal.paid_end_time IS NULL AND
				0 < renewal.net_revenue_nano_cents AND
				NOT EXISTS (
					SELECT 1
					FROM subscription_renewal AS added
					WHERE
						added.network_id = renewal.network_id AND
						added.subscription_type = renewal.subscription_type AND
						added.market = $8 AND
						added.start_time <= renewal.end_time AND
						$5 <= added.end_time
				)
			RETURNING renewal.start_time
		`,
		networkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketStripe,
		paidEndTime,
		graceEndTime,
		paidEndTime.Add(legacyRenewalStoreGrace),
		paidEndTime.Add(-stripePaidYearMinDuration),
		SubscriptionMarketManual,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var startTime time.Time
			server.Raise(result.Scan(&startTime))
			startTimes = append(startTimes, startTime)
		}
	})
	for _, startTime := range startTimes {
		AddTransferBalanceInTx(ctx, tx, &TransferBalance{
			NetworkId: networkId,
			StartTime: startTime,
			EndTime:   graceEndTime,
			Pro:       true,
		})
	}
	return 0 < len(startTimes)
}
