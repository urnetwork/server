package model

// The Pro a network has paid for already, read by a credit that adds more of
// it, so that no day is paid for twice.
//
//   - A term paid with a coin or with gamma starts where the network's paid
//     Pro ends (PaidProCoverEndInTx), not at its payment. Before, a coin year
//     paid while a card plan ran started at once, and the days the two shared
//     were paid for twice. When the cover ends early, the hourly
//     RebaseQueuedGiftYears moves the waiting term up, as it does a gift year.
//   - A card subscription that starts while another one bills the network is
//     credited, and its credit records it for an operator
//     (OtherBillingProMarketInTx).
//
// Both read under the network's cycle grant lock, which every credit takes
// (GrantProCycleInTx): of two credits at once, the second reads the first's.

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
)

// PaidProCoverEndInTx is when the Pro the network has paid for at `now` ends:
// the latest paid end of its supporter renewals in every market, never before
// `now`. A renewal counts when it carries revenue or is a gift year, as for a
// gift's own queue (giftPaidCoverSql): a free trial, a free grant and a billing
// hold pay for no day, and delay nothing. Its grace doesn't count, since it
// pays for no day either, and the cycles are cut from paid periods. A term that
// waits for its start counts, so a second waits for the first.
//
// The caller's transaction is ReadCommitted; in any other it is `now`.
func PaidProCoverEndInTx(tx server.PgTx, ctx context.Context, networkId server.Id, now time.Time) time.Time {
	end := now
	if !isReadCommittedInTx(tx, ctx) {
		return end
	}
	lockProGrantCycleInTx(tx, ctx, networkId)
	for _, row := range readProRenewalRowsInTx(tx, ctx, networkId, now) {
		if row.netRevenue <= 0 && row.market != SubscriptionMarketGift {
			continue
		}
		if paidEndTime, paid := row.paidEnd(); paid && end.Before(paidEndTime) {
			end = paidEndTime
		}
	}
	return end
}

// The markets that bill a network again by themselves.
var recurringProMarkets = []SubscriptionMarket{
	SubscriptionMarketApple,
	SubscriptionMarketGamma,
	SubscriptionMarketGoogle,
	SubscriptionMarketStripe,
}

// OtherBillingProMarketInTx is the market of a recurring subscription, other
// than the one whose credit is `transactionId` in `market`, that covers the
// network at `now`, "" when none does. A window counts to its paid end, a
// trial's included, and a billing hold to its end; a plan paid with Gamma
// counts while it renews. Terms paid once, gift years and manual grants bill
// nobody, and don't count. The credit's own market comes first.
//
// The caller's transaction is ReadCommitted; in any other it is "".
func OtherBillingProMarketInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	transactionId string,
	now time.Time,
) (otherMarket SubscriptionMarket) {
	if !isReadCommittedInTx(tx, ctx) {
		return ""
	}
	lockProGrantCycleInTx(tx, ctx, networkId)
	err := tx.QueryRow(
		ctx,
		`
			SELECT renewal.market
			FROM subscription_renewal renewal
			WHERE
				renewal.network_id = $1 AND
				renewal.subscription_type = $2 AND
				renewal.market = ANY($3) AND
				NOT (renewal.market = $4 AND COALESCE(renewal.transaction_id, '') = $5) AND
				renewal.start_time <= $6 AND
				$6 < `+proRenewalOpenEndSql("renewal")+` AND
				(
					renewal.market <> $7 OR
					EXISTS (
						SELECT 1
						FROM gamma_account
						WHERE
							gamma_account.network_id = renewal.network_id AND
							gamma_account.auto_renew AND
							COALESCE(gamma_account.renew_plan, '') <> ''
					)
				)
			ORDER BY renewal.market = $4 DESC, renewal.market
			LIMIT 1
		`,
		networkId,
		SubscriptionTypeSupporter,
		recurringProMarkets,
		market,
		transactionId,
		now,
		SubscriptionMarketGamma,
	).Scan(&otherMarket)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	server.Raise(err)
	return otherMarket
}

// The markets whose terms can wait for the network's paid Pro to end: gift
// years, and terms paid with a coin or with gamma.
var queuedProMarkets = slices.Concat([]string{SubscriptionMarketGift, SubscriptionMarketGamma}, SubscriptionOneTimeCryptoMarkets)
