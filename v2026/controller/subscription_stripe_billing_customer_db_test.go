package controller

// The network whose trial bills a customer other than the one the server
// recorded for it (an abandoned payment sheet, then a Checkout), through the
// routes' entry points for the caller's own session: Manage Subscription,
// cancel and the billing portal. See
// subscription_stripe_billing_customer_test.go. Needs the test database and
// redis (server.DefaultTestEnv); the Stripe API is the fake from
// subscription_details_test.go.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

func TestStripeSplitCustomerNetworkManagesTheTrialItIsBilledFor(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		env := newStripeSubscriptionTestEnv(t)
		addStripeSplitCustomerNetwork(env, now)

		newNetwork := func(name string) (server.Id, *session.ClientSession) {
			networkId := server.NewId()
			userId := server.NewId()
			clientId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, userId)
			return networkId, session.Testing_CreateClientSession(ctx, &session.ByJwt{
				NetworkId: networkId,
				ClientId:  &clientId,
				UserId:    userId,
			})
		}

		// the split network: the abandoned sheet's customer recorded, the
		// trial's window credited from the Checkout customer's invoice
		splitNetworkId, splitSession := newNetwork("splitcustomer")
		if err := model.CreateStripeCustomer("cus_synthetic_abandoned", splitSession); err != nil {
			t.Fatal(err)
		}
		if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          splitNetworkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          now.Add(-2 * 24 * time.Hour),
			EndTime:            now.Add(14 * 24 * time.Hour),
			NetRevenue:         model.UsdToNanoCents(0),
			SubscriptionMarket: model.SubscriptionMarketStripe,
			TransactionId:      "in_synthetic_trial",
		}); err != nil {
			t.Fatal(err)
		}

		// another network with its own recorded customer and nothing credited
		_, otherSession := newNetwork("splitother")
		if err := model.CreateStripeCustomer("cus_synthetic_other", otherSession); err != nil {
			t.Fatal(err)
		}

		details, err := SubscriptionDetails(splitSession)
		if err != nil {
			t.Fatal(err)
		}
		if len(details.Subscriptions) != 1 || details.Subscriptions[0].Store != model.SubscriptionMarketStripe {
			t.Fatalf("expected the stripe entry: %+v", details.Subscriptions)
		}
		detail := details.Subscriptions[0]
		if detail.AutoRenew == nil || !*detail.AutoRenew || !detail.CanCancel || !details.HasStripeCustomer {
			t.Fatalf("the trial renews and can be cancelled here: %+v", detail)
		}

		portal, err := StripeCreateCustomerPortal(&StripeCreateCustomerPortalArgs{}, splitSession)
		if err != nil || portal.Error != nil {
			t.Fatalf("portal: %+v %v", portal, err)
		}
		if portal.Url != "https://billing.stripe.example/p/session/cus_synthetic_checkout" {
			t.Fatalf("the portal opened %q, want the customer billing the trial", portal.Url)
		}

		cancelResult, err := SubscriptionCancel(&SubscriptionCancelArgs{Store: model.SubscriptionMarketStripe}, splitSession)
		if err != nil || cancelResult.Error != nil {
			t.Fatalf("cancel: %+v %v", cancelResult, err)
		}
		if len(env.updates) != 1 || env.updates[0] != "true" || env.subscriptions["sub_synthetic_trial"]["cancel_at_period_end"] != true {
			t.Fatalf("expected the trial's cancel_at_period_end set, got updates %v", env.updates)
		}
		if env.subscriptions["sub_synthetic_abandoned"]["cancel_at_period_end"] != false {
			t.Fatal("the abandoned subscription must not be touched")
		}

		// the other network reaches only its own customer
		portal, err = StripeCreateCustomerPortal(&StripeCreateCustomerPortalArgs{}, otherSession)
		if err != nil || portal.Error != nil || portal.Url != "https://billing.stripe.example/p/session/cus_synthetic_other" {
			t.Fatalf("other network's portal: %+v %v", portal, err)
		}
		if len(env.portalCustomers) != 2 || env.portalCustomers[0] != "cus_synthetic_checkout" || env.portalCustomers[1] != "cus_synthetic_other" {
			t.Fatalf("portal sessions were made for %v", env.portalCustomers)
		}
	})
}
