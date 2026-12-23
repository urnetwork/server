package controller

// The payment sheet's trial tier against the database
// (subscription_stripe_trial_tier.go): a regional card locks the regional
// price at the attach; a new address leaves it; a new card from a
// standard-tier country moves it, and when the trial reminder went out before
// the move, the customer is sent the new price. Stripe is the fake api of
// subscription_stripe_card_check_fake_test.go. Needs the test database and
// redis (server.DefaultTestEnv).

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func TestStripeTrialTierPaymentSheetLockAndNewCard(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		priceTierTestTiers(t)
		stripeTrialTierTestPrices(t)
		fake := newStripeCardCheckFake(t)

		network := newStripeCardCheckDbNetwork(t, ctx, "trialtiersheet")
		addStripeCardCheckTrial(fake, network, "tiersheet", true, "pass")
		fake.setCardCountry("pm_tiersheet", "IN")
		fake.setSubscriptionItem("sub_tiersheet", "si_tiersheet", "price_regional_yearly", 400, "usd")
		fake.setSubscriptionField("sub_tiersheet", "metadata", map[string]any{
			"network_id":    network.networkId.String(),
			"plan":          "yearly",
			"price_tier":    priceTierTestRegional,
			"payment_sheet": "pending",
		})

		// the attach: a regional card locks the regional price
		deliverStripeCardCheckEvent(t, ctx, "setup_intent.succeeded", stripeCardCheckSetupIntent(network.customerId, "pm_tiersheet"))
		metadata := fake.metadata("sub_tiersheet")
		connect.AssertEqual(t, metadata["payment_sheet"], "attached")
		connect.AssertEqual(t, metadata["price_tier_lock"], "pm_tiersheet")
		connect.AssertEqual(t, metadata["price_tier"], priceTierTestRegional)

		// a new address in a standard-tier country: no move
		deliverStripeCardCheckEvent(t, ctx, "customer.updated", map[string]any{
			"id":      network.customerId,
			"object":  "customer",
			"address": map[string]any{"country": "GB"},
		})
		connect.AssertEqual(t, fake.metadata("sub_tiersheet")["price_tier"], priceTierTestRegional)
		updates, _, _ := fake.writes()
		for _, update := range updates {
			if strings.Contains(update, "items[0][price]") {
				t.Fatalf("a new address moved the locked trial: %v", updates)
			}
		}

		// the reminder went out; then a new card from a standard-tier country
		sent := server.NowUtc()
		previousReminder := stripeTrialEndingReminderFunc
		stripeTrialEndingReminderFunc = func(ctx context.Context, networkId server.Id, subscriptionId string) *model.AccountMessage {
			return &model.AccountMessage{SentTime: &sent}
		}
		t.Cleanup(func() { stripeTrialEndingReminderFunc = previousReminder })
		fake.addCard("pm_tiersheetnew", network.customerId, "pass")
		fake.setCardCountry("pm_tiersheetnew", "US")
		fake.setSubscriptionField("sub_tiersheet", "default_payment_method", "pm_tiersheetnew")
		deliverStripeCardCheckEvent(t, ctx, "payment_method.attached", map[string]any{
			"id":       "pm_tiersheetnew",
			"object":   "payment_method",
			"customer": network.customerId,
			"card":     map[string]any{"country": "US"},
		})
		metadata = fake.metadata("sub_tiersheet")
		connect.AssertEqual(t, metadata["price_tier"], model.PriceTierStandard)
		connect.AssertEqual(t, metadata["price_tier_lock"], "pm_tiersheetnew")
		notice := model.GetAccountMessageByKey(
			ctx,
			(&TrialPriceChangedTemplate{}).Name(),
			stripeTrialPriceChangedKey(network.networkId, "sub_tiersheet", "pm_tiersheetnew"),
		)
		if notice == nil {
			t.Fatalf("the new price was not told")
		}
	})
}
