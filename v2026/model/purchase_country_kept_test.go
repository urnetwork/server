package model

// A purchase keeps no country (owner, 2026-12-10: "Rule outcomes only", for
// purchases on 2026-12-11): the Stripe card's billing country and the country
// a store sold a subscription row in are recorded as what they resolve to.
// Before, stripe_customer.billing_country and subscription_renewal.country
// kept them. Needs the test database (server.DefaultTestEnv).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

func TestPurchasesKeepNoCountry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "purchasecountry", server.NewId())

		connect.AssertEqual(t, CreateStripeCustomerForNetwork(ctx, networkId, "cus_purchasecountry"), nil)
		connect.AssertEqual(t, SetStripeCustomerBillingCountry(ctx, "cus_purchasecountry", "JP"), true)

		start := server.NowUtc().Add(-60 * 24 * time.Hour).Truncate(time.Second)
		connect.AssertEqual(t, AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   SubscriptionTypeSupporter,
			StartTime:          start,
			EndTime:            start.Add(30 * 24 * time.Hour),
			SubscriptionMarket: SubscriptionMarketApple,
			TransactionId:      "apple-purchasecountry",
		}), nil)
		playEnd := start.Add(60 * 24 * time.Hour)
		connect.AssertEqual(t, AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   SubscriptionTypeSupporter,
			StartTime:          start.Add(30 * 24 * time.Hour),
			EndTime:            playEnd,
			SubscriptionMarket: SubscriptionMarketGoogle,
			PurchaseToken:      "token-purchasecountry",
		}), nil)
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, SetSubscriptionRenewalCountryByTransactionInTx(tx, ctx, networkId, SubscriptionMarketApple, "apple-purchasecountry", "KOR"), int64(1))
			connect.AssertEqual(t, SetSubscriptionRenewalCountryByPurchaseTokenInTx(tx, ctx, networkId, SubscriptionMarketGoogle, "token-purchasecountry", playEnd, "BR"), int64(1))
		})

		var billingCountries, storeCountries int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT count(*) FROM stripe_customer WHERE network_id = $1 AND billing_country IS NOT NULL`,
				networkId,
			).Scan(&billingCountries))
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT count(*) FROM subscription_renewal WHERE network_id = $1 AND country IS NOT NULL`,
				networkId,
			).Scan(&storeCountries))
		})
		connect.AssertEqual(t, billingCountries, 0)
		connect.AssertEqual(t, storeCountries, 0)
	})
}
