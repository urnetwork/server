package model

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/urnetwork/server"
)

// The unused time of a Pro plan that a Team takes over (DESIGN.md 20.5's Becoming Team, 20.9; owner
// decision 922), for the markets that don't do it themselves: Stripe ends its own Pro subscription
// and prorates it (controller/team_checkout_controller.go), a store that sells both plans prorates
// its own, and everything else is counted here and credited on Stripe
// (controller/team_pro_credit.go).
//
// Only what somebody paid is credited: a trial, a gift, a grant of ours and a compute tier's Pro
// have nothing to give back. Never more than the list price of the time that is left.

// Audited once a purchase: the credit a Team got for it.
const PaymentReconcileActionTeamProCredited = "team_pro_credited"

// One purchase of Pro whose paid period runs.
type TeamProPurchase struct {
	Market SubscriptionMarket
	// how the end of its Pro names it: a transaction, or Play's purchase token
	TransactionId string
	PurchaseToken string
	StartTime     time.Time
	EndTime       time.Time
	Year          bool
	// what the customer paid for the period
	PaidNanoCents NanoCents
}

// What is left of the purchase at now, in cents, rounded to the nearest: the share of the period
// that is left of what was paid.
func (self *TeamProPurchase) UnusedCents(now time.Time) int64 {
	period := self.EndTime.Sub(self.StartTime)
	left := min(self.EndTime.Sub(now), period)
	if left <= 0 || period <= 0 {
		return 0
	}
	return int64(NanoCentsToUsd(self.PaidNanoCents)*100*float64(left)/float64(period) + 0.5)
}

// The markets counted here. Stripe's own Pro is credited by its proration, and x402's months, too
// short to matter, end by themselves.
var teamProCreditMarkets = []SubscriptionMarket{
	SubscriptionMarketApple,
	SubscriptionMarketGoogle,
	SubscriptionMarketSolana,
	SubscriptionMarketMonero,
	SubscriptionMarketZcash,
	SubscriptionMarketBittensor,
	SubscriptionMarketBitcoin,
	SubscriptionMarketEthereum,
	SubscriptionMarketGamma,
}

// A period longer than this was bought by the year.
const teamProCreditYearMin = 45 * 24 * time.Hour

// The network's purchases of Pro that run at now and have something to give back, oldest first.
func GetTeamProPurchases(ctx context.Context, networkId server.Id, now time.Time) (purchases []*TeamProPurchase) {
	return GetTeamProPurchasesInConn(nil, ctx, networkId, now)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetTeamProPurchasesInConn(connOwner server.PgConn, ctx context.Context, networkId server.Id, now time.Time) (purchases []*TeamProPurchase) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		purchases = teamProPurchasesWithQuery(ctx, conn, networkId, now.UTC())
	})
	return
}

func teamProPurchasesWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time) (purchases []*TeamProPurchase) {
	config := Pro()
	result, err := query.Query(
		ctx,
		`
			SELECT
				renewal.market,
				COALESCE(renewal.transaction_id, ''),
				COALESCE(renewal.purchase_token, ''),
				CASE
					-- Play's row starts with the subscription: its paid period starts where the one before ended
					WHEN renewal.market = 'google' THEN GREATEST(renewal.start_time, COALESCE((
						SELECT MAX(before.paid_end_time)
						FROM subscription_renewal AS before
						WHERE
							before.network_id = renewal.network_id AND
							before.subscription_type = renewal.subscription_type AND
							before.market = renewal.market AND
							before.purchase_token = renewal.purchase_token AND
							before.paid_end_time < renewal.paid_end_time
					), renewal.start_time))
					ELSE renewal.start_time
				END,
				LEAST(renewal.paid_end_time, renewal.end_time),
				renewal.net_revenue_nano_cents,
				ledger.price_milliunits,
				COALESCE(ledger.currency, ''),
				COALESCE(renewal.price_tier, ''),
				`+reengagementTrialWindowSql("renewal", "ledger")+`
			FROM subscription_renewal AS renewal
			LEFT JOIN apple_subscription_transaction AS ledger ON
				renewal.market = 'apple' AND
				ledger.transaction_id = renewal.transaction_id
			WHERE
				renewal.network_id = $1 AND
				renewal.subscription_type = $2 AND
				renewal.market = ANY($3::text[]) AND
				renewal.start_time <= $4 AND
				$4 < renewal.end_time AND
				$4 < renewal.paid_end_time
			ORDER BY renewal.start_time, renewal.market, renewal.transaction_id
		`,
		networkId,
		SubscriptionTypeSupporter,
		teamProCreditMarkets,
		now,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			purchase := &TeamProPurchase{}
			var netRevenue NanoCents
			var ledgerMilliunits *int64
			var ledgerCurrency string
			var tierName string
			var trial bool
			server.Raise(result.Scan(
				&purchase.Market,
				&purchase.TransactionId,
				&purchase.PurchaseToken,
				&purchase.StartTime,
				&purchase.EndTime,
				&netRevenue,
				&ledgerMilliunits,
				&ledgerCurrency,
				&tierName,
				&trial,
			))
			purchase.StartTime, purchase.EndTime = purchase.StartTime.UTC(), purchase.EndTime.UTC()
			purchase.Year = teamProCreditYearMin < purchase.EndTime.Sub(purchase.StartTime)
			if trial || netRevenue <= 0 || ledgerMilliunits != nil && *ledgerMilliunits <= 0 || purchase.TransactionId == "" && purchase.PurchaseToken == "" {
				continue
			}
			listPrice := teamProListPrice(config, tierName, purchase.Year)
			switch {
			case purchase.Market == SubscriptionMarketApple && ledgerMilliunits != nil && ledgerCurrency == "USD":
				purchase.PaidNanoCents = UsdToNanoCents(float64(*ledgerMilliunits) / 1000)
			case purchase.Market == SubscriptionMarketApple || purchase.Market == SubscriptionMarketGoogle:
				// the row holds what the store left of the price, or, for a price in another currency,
				// only that something was paid
				purchase.PaidNanoCents = listPrice
			default:
				purchase.PaidNanoCents = netRevenue
			}
			purchase.PaidNanoCents = min(purchase.PaidNanoCents, listPrice)
			if 0 < purchase.PaidNanoCents {
				purchases = append(purchases, purchase)
			}
		}
	})
	return
}

// Pro's price for the term in the price tier the purchase was made in, the default one's where the
// purchase names none.
func teamProListPrice(config *ProConfig, tierName string, year bool) NanoCents {
	plan := PlanMonthly
	if year {
		plan = PlanYearly
	}
	tier := config.PriceTierByName(tierName)
	if tier == nil {
		tier = config.DefaultPriceTier()
	}
	if tier == nil {
		return 0
	}
	return UsdToNanoCents(tier.PriceUsd(plan))
}

// Ends the credited purchase's Pro at now and writes the credit down, together. false when that
// Pro is over already. The tier is refreshed after the commit. connOwner is the caller's
// PostgreSQL session; nil selects the outer acquisition boundary.
func EndTeamProPurchaseInConn(connOwner server.PgConn, ctx context.Context, networkId server.Id, purchase *TeamProPurchase, details map[string]any, now time.Time) (ended bool, returnErr error) {
	if purchase.TransactionId == "" && purchase.PurchaseToken == "" {
		return false, errors.New("a Pro purchase that nothing names")
	}
	evidence := purchase.TransactionId
	if evidence == "" {
		evidence = purchase.PurchaseToken
	}
	if r := server.HandleError(func() {
		server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
			transactionIds, purchaseToken := []string{purchase.TransactionId}, ""
			if purchase.Market == SubscriptionMarketGoogle && purchase.PurchaseToken != "" {
				transactionIds, purchaseToken = nil, purchase.PurchaseToken
			}
			ended = slices.Contains(endReconciledEntitlementInTx(tx, ctx, &networkId, purchase.Market, transactionIds, purchaseToken, now.UTC()), networkId)
			AddPaymentReconciliationEventOnceInTx(tx, ctx, &PaymentReconciliationEvent{
				RunId:     server.NewId(),
				Store:     string(purchase.Market),
				NetworkId: &networkId,
				Action:    PaymentReconcileActionTeamProCredited,
				Evidence:  evidence,
				Details:   details,
			})
		}, server.TxReadCommitted, server.OptNoRetry())
	}); r != nil {
		return false, errors.New("the Pro a team took over was not ended")
	}
	if ended {
		UpdateProNetworkInConn(connOwner, ctx, networkId)
	}
	return
}
