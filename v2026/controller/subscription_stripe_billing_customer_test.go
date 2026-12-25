package controller

// Root-cause tests of the network whose Stripe subscription bills a customer
// other than the one the server recorded for it. A Stripe Checkout makes a
// customer of its own, so a network whose payment sheet was abandoned before
// it checked out keeps that abandoned customer in stripe_customer, holding
// only a canceled subscription, while its trial bills the Checkout's
// customer. Manage Subscription took the recorded customer's first
// subscription whatever its status (Auto-renew off, the abandoned period's
// end), cancel refused with "No Stripe subscription is billing this network",
// and the billing portal opened the abandoned customer, where card changes
// never reached the trial. Hermetic: the fake Stripe of
// subscription_details_test.go. The composed walk through the routes is in
// subscription_stripe_billing_customer_db_test.go.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A network's split: the abandoned payment sheet's customer (recorded) with
// its canceled subscription, and the Checkout's customer with the trial its
// renewal was credited for, through invoice in_synthetic_trial.
func addStripeSplitCustomerNetwork(env *stripeSubscriptionTestEnv, now time.Time) {
	env.addSubscription("cus_synthetic_abandoned", "sub_synthetic_abandoned", "canceled", false, now.Add(12*24*time.Hour), "year")
	env.addSubscription("cus_synthetic_checkout", "sub_synthetic_trial", "trialing", false, now.Add(13*24*time.Hour), "year")
	env.invoiceSubscription["in_synthetic_trial"] = "sub_synthetic_trial"
}

func TestStripeFindSubscriptionTakesTheInvoicesTrialOverAnAbandonedCustomer(t *testing.T) {
	env := newStripeSubscriptionTestEnv(t)
	now := server.NowUtc()
	addStripeSplitCustomerNetwork(env, now)

	sub, err := stripeFindSubscription(context.Background(), "cus_synthetic_abandoned", "in_synthetic_trial")
	if err != nil {
		t.Fatal(err)
	}
	if sub.Id != "sub_synthetic_trial" {
		t.Fatalf("found %s (%s), want the trial the network's renewal billed", sub.Id, sub.Status)
	}
	if customerId := stripeIdFromRaw(sub.Customer); customerId != "cus_synthetic_checkout" {
		t.Fatalf("the trial's customer is %q, want the Checkout's", customerId)
	}

	// nothing bills: the subscription the network was credited for, not the
	// recorded customer's abandoned one
	env.subscriptions["sub_synthetic_trial"]["status"] = "canceled"
	sub, err = stripeFindSubscription(context.Background(), "cus_synthetic_abandoned", "in_synthetic_trial")
	if err != nil || sub.Id != "sub_synthetic_trial" {
		t.Fatalf("with nothing billing, found %v %v, want the credited subscription", sub, err)
	}
	// no invoice to ask: the recorded customer's own, ended or not
	sub, err = stripeFindSubscription(context.Background(), "cus_synthetic_abandoned", "")
	if err != nil || sub.Id != "sub_synthetic_abandoned" {
		t.Fatalf("with no invoice, found %v %v, want the customer's own", sub, err)
	}
}

func TestSubscriptionDetailsShowTheTrialAnAbandonedCustomerDoesNotHold(t *testing.T) {
	env := newStripeSubscriptionTestEnv(t)
	now := server.NowUtc()
	addStripeSplitCustomerNetwork(env, now)

	renewal := subscriptionTestRenewal(model.SubscriptionMarketStripe, now.Add(-2*24*time.Hour), now.Add(14*24*time.Hour), "in_synthetic_trial", "")
	result := buildSubscriptionDetails(
		context.Background(),
		[]*model.ActiveSubscriptionRenewal{renewal},
		renewal,
		"cus_synthetic_abandoned",
		&subscriptionStoreLookupSet{stripe: stripeLookupSubscriptionState},
	)
	if len(result.Subscriptions) != 1 {
		t.Fatalf("expected the stripe entry, got %+v", result.Subscriptions)
	}
	detail := result.Subscriptions[0]
	if detail.AutoRenew == nil || !*detail.AutoRenew || detail.CancelAtPeriodEnd {
		t.Fatalf("the trial renews, got auto_renew %v cancel_at_period_end %t", detail.AutoRenew, detail.CancelAtPeriodEnd)
	}
	if want := now.Add(13 * 24 * time.Hour).Truncate(time.Second); !detail.EndTime.Equal(want) {
		t.Fatalf("end %v, want the trial's period end %v", detail.EndTime, want)
	}
}

func TestStripeNetworkBillingCustomerIdOpensTheCustomerBillingTheTrial(t *testing.T) {
	env := newStripeSubscriptionTestEnv(t)
	now := server.NowUtc()
	addStripeSplitCustomerNetwork(env, now)
	settings := defaultStripeDunningSettings()
	ctx := context.Background()

	customerId, err := stripeNetworkBillingCustomerId(ctx, "cus_synthetic_abandoned", "in_synthetic_trial", settings)
	if err != nil || customerId != "cus_synthetic_checkout" {
		t.Fatalf("portal customer %q %v, want the customer billing the trial", customerId, err)
	}
}

// The single-customer cases keep their customer, and Stripe's silence keeps
// the recorded one.
func TestStripeNetworkBillingCustomerIdKeepsTheRecordedCustomer(t *testing.T) {
	env := newStripeSubscriptionTestEnv(t)
	now := server.NowUtc()
	addStripeSplitCustomerNetwork(env, now)
	env.addSubscription("cus_synthetic_sheet", "sub_synthetic_sheet", "active", false, now.Add(300*24*time.Hour), "year")
	env.invoiceSubscription["in_synthetic_sheet"] = "sub_synthetic_sheet"
	settings := defaultStripeDunningSettings()
	ctx := context.Background()

	for _, c := range []struct {
		customerId string
		invoiceId  string
		want       string
	}{
		// a payment sheet network: one customer, recorded, billed
		{"cus_synthetic_sheet", "in_synthetic_sheet", "cus_synthetic_sheet"},
		// recorded, never credited
		{"cus_synthetic_sheet", "", "cus_synthetic_sheet"},
		// a Checkout network: no stripe_customer row
		{"", "in_synthetic_trial", "cus_synthetic_checkout"},
		// the recorded customer bills: it stays, whatever an older invoice names
		{"cus_synthetic_sheet", "in_synthetic_trial", "cus_synthetic_sheet"},
		// Stripe does not know the invoice: the recorded customer
		{"cus_synthetic_abandoned", "in_synthetic_unknown", "cus_synthetic_abandoned"},
		// nothing recorded
		{"", "", ""},
	} {
		customerId, err := stripeNetworkBillingCustomerId(ctx, c.customerId, c.invoiceId, settings)
		if err != nil || customerId != c.want {
			t.Errorf("customer %q invoice %q: %q %v, want %q", c.customerId, c.invoiceId, customerId, err, c.want)
		}
	}
}

// Only the network's recorded customers come back: an invoice whose
// subscription names a customer other than the invoice's is refused, and the
// portal keeps the recorded customer.
func TestStripeNetworkBillingCustomerIdNeverOpensACustomerTheInvoiceDoesNotName(t *testing.T) {
	env := newStripeSubscriptionTestEnv(t)
	now := server.NowUtc()
	addStripeSplitCustomerNetwork(env, now)
	env.invoiceCustomer["in_synthetic_trial"] = "cus_synthetic_unrelated"
	ctx := context.Background()

	if sub, err := stripeSubscriptionFromInvoice(ctx, "in_synthetic_trial"); err == nil {
		t.Fatalf("an invoice and a subscription naming different customers resolved to %s", sub.Id)
	}
	customerId, err := stripeNetworkBillingCustomerId(ctx, "cus_synthetic_abandoned", "in_synthetic_trial", defaultStripeDunningSettings())
	if err != nil || customerId != "cus_synthetic_abandoned" {
		t.Fatalf("portal customer %q %v, want the recorded customer", customerId, err)
	}
}
