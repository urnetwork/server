package model

// NetworkHasPaidStripeRenewal against the database: a Stripe window that took
// money makes a failing payment a renewal's; a $0 trial window, or money on
// another store, leaves it the trial's first charge. Needs the test database
// (server.DefaultTestEnv).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

func TestNetworkHasPaidStripeRenewal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		add := func(networkId server.Id, market SubscriptionMarket, netRevenue NanoCents, transactionId string) {
			t.Helper()
			paidEnd := now.Add(14 * 24 * time.Hour)
			if err := AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   SubscriptionTypeSupporter,
				StartTime:          now,
				EndTime:            paidEnd.Add(24 * time.Hour),
				NetRevenue:         netRevenue,
				SubscriptionMarket: market,
				TransactionId:      transactionId,
				PaidEndTime:        &paidEnd,
			}); err != nil {
				t.Fatal(err)
			}
		}

		// a renewal is only stored for a network that exists
		network := func(name string) server.Id {
			networkId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, name, server.NewId())
			return networkId
		}

		trialOnly := network("synthetic-trial-only")
		add(trialOnly, SubscriptionMarketStripe, 0, "in_trial_"+trialOnly.String())
		connect.AssertEqual(t, NetworkHasPaidStripeRenewal(ctx, trialOnly), false)

		paidElsewhere := network("synthetic-paid-elsewhere")
		add(paidElsewhere, SubscriptionMarketApple, UsdToNanoCents(3.5), "apple_"+paidElsewhere.String())
		connect.AssertEqual(t, NetworkHasPaidStripeRenewal(ctx, paidElsewhere), false)

		paid := network("synthetic-paid-stripe")
		add(paid, SubscriptionMarketStripe, 0, "in_trial_"+paid.String())
		add(paid, SubscriptionMarketStripe, UsdToNanoCents(28), "in_paid_"+paid.String())
		connect.AssertEqual(t, NetworkHasPaidStripeRenewal(ctx, paid), true)

		connect.AssertEqual(t, NetworkHasPaidStripeRenewal(ctx, server.NewId()), false)
	})
}
