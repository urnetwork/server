package controller

// Which plans of the network a new card plan is sold beside, by both card paths
// (the payment sheet and web Checkout). Against the test database and a fake
// Stripe API.

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// cardPlanTestNetwork is a signed-in network with a Stripe customer on file.
func cardPlanTestNetwork(t testing.TB, ctx context.Context, name string) (server.Id, *session.ClientSession) {
	networkId := server.NewId()
	userId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name+"-"+networkId.String(), userId)
	connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, networkId, "cus_"+networkId.String()), nil)
	return networkId, session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
}

// gammaCardTestNetwork is cardPlanTestNetwork with a yearly plan paid with Gamma,
// recorded as the credit records it: the gamma renewal and the account row,
// automatic renewal on.
func gammaCardTestNetwork(t testing.TB, ctx context.Context, name string) (server.Id, *session.ClientSession) {
	networkId, clientSession := cardPlanTestNetwork(t, ctx, name)

	now := server.NowUtc()
	start := now.Add(-24 * time.Hour)
	connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          start,
		EndTime:            start.Add(SubscriptionYearDuration + manualPaymentGracePeriod),
		NetRevenue:         model.UsdToNanoCents(40),
		SubscriptionMarket: model.SubscriptionMarketGamma,
		TransactionId:      server.NewId().String(),
	}), nil)
	server.Tx(ctx, func(tx server.PgTx) {
		model.RecordGammaAccountPaymentInTx(tx, ctx, networkId, gammaTestColdkey, model.SolanaPlanYearly, model.PriceTierStandard, now)
	})
	account := model.GetGammaAccount(ctx, networkId)
	connect.AssertEqual(t, account.AutoRenew, true)
	return networkId, clientSession
}

func gammaCardTestSheet(t testing.TB, clientSession *session.ClientSession) *StripePaymentSheetResult {
	result, err := StripePaymentSheet(&StripePaymentSheetArgs{Plan: model.PlanYearly, StorefrontCountry: "US"}, clientSession)
	connect.AssertEqual(t, err, nil)
	return result
}

func gammaCardTestCheckout(t testing.TB, clientSession *session.ClientSession) *StripeCreateCheckoutSessionResult {
	return gammaCardTestCheckoutOf(t, clientSession, StripeItemProMonthly)
}

func gammaCardTestCheckoutOf(t testing.TB, clientSession *session.ClientSession, itemId string) *StripeCreateCheckoutSessionResult {
	result, err := StripeCreateCheckoutSession(&StripeCreateCheckoutSessionArgs{
		ItemId:               itemId,
		StorefrontCountry:    "US",
		UiMode:               StripeUiModeEmbedded,
		RedirectOnCompletion: "never",
	}, clientSession)
	connect.AssertEqual(t, err, nil)
	return result
}

// A card plan is sold beside any plan that isn't a card plan, renewing or not,
// by the payment sheet and by web Checkout, at the usual price: the customer pays
// as always (owner, 2026-12-22), and at once. Beside paid days a yearly plan has
// no free trial, which would run at the same time as them and give nothing; the
// prices say so before the purchase. Before, a store's plan and a renewing Gamma
// plan refused it.
func TestCardPlanIsSoldBesideAnyOtherPlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		stripeEnv := installWinbackStripeTestEnv(t)
		now := server.NowUtc()

		for i, market := range []string{
			"",
			model.SubscriptionMarketGamma,
			model.SubscriptionMarketApple,
			model.SubscriptionMarketGoogle,
			model.SubscriptionMarketSolana,
			model.SubscriptionMarketGift,
			model.SubscriptionMarketManual,
		} {
			var clientSession *session.ClientSession
			if market == model.SubscriptionMarketGamma {
				_, clientSession = gammaCardTestNetwork(t, ctx, "cardbesidegamma")
			} else {
				var networkId server.Id
				networkId, clientSession = cardPlanTestNetwork(t, ctx, "cardbeside")
				if market != "" {
					runningPlanWindow(t, ctx, networkId, market, now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour), manualPaymentGracePeriod, model.UsdToNanoCents(5))
				}
			}

			sheet := gammaCardTestSheet(t, clientSession)
			if sheet.Error != nil {
				t.Fatalf("the payment sheet beside %q was refused: %+v (unexpected stripe calls %v)", market, sheet.Error, stripeEnv.unexpected)
			}
			checkout := gammaCardTestCheckout(t, clientSession)
			if checkout.Error != nil {
				t.Fatalf("checkout beside %q was refused: %+v (unexpected stripe calls %v)", market, checkout.Error, stripeEnv.unexpected)
			}
			connect.AssertEqual(t, len(stripeEnv.subscriptionForms), i+1)
			trialDays := StripeSubscriptionTrialDays
			if market != "" {
				trialDays = 0
			}
			prices, err := StripePrices("US", clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, prices.Error, (*OnboardingError)(nil))
			connect.AssertEqual(t, prices.YearlyTrialDays, trialDays)
			connect.AssertEqual(t, sheet.TrialDays, trialDays)
			trialForm := ""
			if 0 < trialDays {
				trialForm = strconv.Itoa(trialDays)
			}
			connect.AssertEqual(t, stripeEnv.lastSubscriptionForm().Get("trial_period_days"), trialForm)
			// otherwise the same purchase as with no other plan, by a network with
			// its own Stripe customer
			for name, values := range stripeEnv.subscriptionForms[0] {
				if name != "customer" && !strings.HasPrefix(name, "metadata[") && !strings.HasPrefix(name, "trial_") && !slices.Equal(stripeEnv.lastSubscriptionForm()[name], values) {
					t.Fatalf("beside %q the sheet's %s is %v, want %v", market, name, stripeEnv.lastSubscriptionForm()[name], values)
				}
			}
			connect.AssertEqual(t, stripeEnv.lastCheckoutForm().Get("line_items[0][price]"), "price_standard_monthly")
			connect.AssertEqual(t, stripeEnv.lastCheckoutForm().Get("subscription_data[trial_end]"), "")
			connect.AssertEqual(t, stripeEnv.lastCheckoutForm().Get("subscription_data[trial_period_days]"), "")

			if i < 2 {
				// the yearly plan by Checkout, for two of them: an address's card
				// purchases have a daily limit
				yearly := gammaCardTestCheckoutOf(t, clientSession, StripeItemProYearly)
				if yearly.Error != nil {
					t.Fatalf("the yearly checkout beside %q was refused: %+v (unexpected stripe calls %v)", market, yearly.Error, stripeEnv.unexpected)
				}
				connect.AssertEqual(t, stripeEnv.lastCheckoutForm().Get("line_items[0][price]"), "price_standard_yearly")
				connect.AssertEqual(t, stripeEnv.lastCheckoutForm().Get("subscription_data[trial_period_days]"), trialForm)
			}
		}
		connect.AssertEqual(t, len(stripeEnv.checkoutForms), 9)
	})
}

// A second tap still charges nothing twice: a card plan refuses another one,
// running or waiting for its start, also beside another store's plan.
func TestCardPlanIsRefusedBesideACardPlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		stripeEnv := installWinbackStripeTestEnv(t)
		now := server.NowUtc()
		day := 24 * time.Hour
		paid := model.UsdToNanoCents(5)

		for name, windows := range map[string]func(networkId server.Id){
			"running": func(networkId server.Id) {
				runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketStripe, now.Add(-day), now.Add(29*day), manualPaymentGracePeriod, paid)
			},
			"waiting beside an App Store plan": func(networkId server.Id) {
				runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketApple, now.Add(-day), now.Add(20*day), 0, paid)
				runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketStripe, now.Add(20*day), now.Add(50*day), manualPaymentGracePeriod, paid)
			},
		} {
			networkId, clientSession := cardPlanTestNetwork(t, ctx, "cardbesidecard")
			windows(networkId)
			sheet := gammaCardTestSheet(t, clientSession)
			if sheet.Error == nil || sheet.Error.Code != PurchaseErrorCodeAlreadySubscribed || sheet.Error.Message != stripeAlreadySubscribedMessage {
				t.Fatalf("the payment sheet beside a card plan, %s: %+v", name, sheet.Error)
			}
			checkout := gammaCardTestCheckout(t, clientSession)
			if checkout.Error == nil || checkout.Error.Code != PurchaseErrorCodeAlreadySubscribed || checkout.Error.Message != stripeAlreadySubscribedMessage {
				t.Fatalf("checkout beside a card plan, %s: %+v", name, checkout.Error)
			}
		}
		connect.AssertEqual(t, len(stripeEnv.subscriptionForms), 0)
		connect.AssertEqual(t, len(stripeEnv.checkoutForms), 0)
	})
}
