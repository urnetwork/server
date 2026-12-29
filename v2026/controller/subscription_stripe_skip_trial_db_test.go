package controller

// Paying for the year at once, without its free trial (skip_trial; owner,
// 2026-12-23), at the two ways to buy by card, against the test database and the
// synthetic Stripe of winback_offer_stripe_test.go. Needs server.DefaultTestEnv.

import (
	"context"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// What a request says about the trial, or about which ways to pay it offers.
var skipTrialTestParams = []string{
	"trial_period_days",
	"trial_settings",
	"wallet_options",
	"payment_method_types",
	"excluded_payment_method_types",
	"payment_method_configuration",
	"payment_method_collection",
}

func skipTrialTestNamed(form url.Values) []string {
	named := []string{}
	for key := range form {
		for _, param := range skipTrialTestParams {
			if strings.Contains(key, param) {
				named = append(named, key)
			}
		}
	}
	slices.Sort(named)
	return named
}

func skipTrialTestSheet(t testing.TB, clientSession *session.ClientSession, plan string, skipTrial bool) *StripePaymentSheetResult {
	t.Helper()
	result, err := StripePaymentSheet(&StripePaymentSheetArgs{Plan: plan, SkipTrial: skipTrial}, clientSession)
	connect.AssertEqual(t, err, nil)
	if result.Error != nil {
		t.Fatalf("the payment sheet for %s was refused: %+v", plan, result.Error)
	}
	return result
}

func skipTrialTestCheckout(t testing.TB, clientSession *session.ClientSession, itemId string, skipTrial bool) *StripeCreateCheckoutSessionResult {
	t.Helper()
	result, err := StripeCreateCheckoutSession(&StripeCreateCheckoutSessionArgs{
		ItemId:               itemId,
		UiMode:               StripeUiModeEmbedded,
		RedirectOnCompletion: "never",
		SkipTrial:            skipTrial,
	}, clientSession)
	connect.AssertEqual(t, err, nil)
	if result.Error != nil {
		t.Fatalf("checkout for %s was refused: %+v", itemId, result.Error)
	}
	return result
}

// With skip_trial both ways to buy charge the year at once and name no way to pay, so
// Stripe offers all it has, Link too: a trial's requests less the trial, and nothing
// else changes. Without it the trial starts as before the field. The account keeps its
// trial, and a monthly plan, which has none, is the same either way.
func TestStripeYearIsPaidAtOnceWhenItsTrialIsSkipped(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		stripeEnv := installWinbackStripeTestEnv(t)
		networkId, clientSession := cardPlanTestNetwork(t, ctx, "skiptrial")
		requireTrialKept := func() {
			t.Helper()
			prices, err := StripePrices("", clientSession)
			connect.AssertEqual(t, err, nil)
			if prices.YearlyTrialDays != StripeSubscriptionTrialDays || prices.YearlyTrialUsed || !prices.YearlySkipTrial {
				t.Fatalf("the prices say %+v, want the trial and the way around it", prices)
			}
			connect.AssertEqual(t, model.NetworkHadFreeTrial(ctx, networkId), false)
		}
		requireTrialKept()

		trialSheet := skipTrialTestSheet(t, clientSession, model.PlanYearly, false)
		connect.AssertEqual(t, trialSheet.IntentType, "setup")
		connect.AssertEqual(t, trialSheet.TrialDays, StripeSubscriptionTrialDays)
		trialSheetForm := maps.Clone(stripeEnv.lastSubscriptionForm())
		connect.AssertEqual(t, skipTrialTestNamed(trialSheetForm), []string{"trial_period_days", "trial_settings[end_behavior][missing_payment_method]"})
		connect.AssertEqual(t, len(stripeEnv.setupIntentForms), 1)

		paidSheet := skipTrialTestSheet(t, clientSession, model.PlanYearly, true)
		if paidSheet.IntentType != "payment" || paidSheet.PaymentIntentClientSecret == "" || paidSheet.SetupIntentClientSecret != "" || paidSheet.TrialDays != 0 || paidSheet.TrialEndAt != nil {
			t.Fatalf("the sheet without the trial is %+v", paidSheet)
		}
		connect.AssertEqual(t, paidSheet.AmountFirstPeriodUsd, trialSheet.AmountFirstPeriodUsd)
		connect.AssertEqual(t, paidSheet.RegularPeriodUsd, trialSheet.RegularPeriodUsd)
		for _, key := range skipTrialTestNamed(trialSheetForm) {
			trialSheetForm.Del(key)
		}
		connect.AssertEqual(t, stripeEnv.lastSubscriptionForm(), trialSheetForm)
		// nothing is left out of it afterwards either
		connect.AssertEqual(t, len(stripeEnv.setupIntentForms), 1)
		requireTrialKept()

		skipTrialTestCheckout(t, clientSession, StripeItemProYearly, false)
		trialCheckoutForm := maps.Clone(stripeEnv.lastCheckoutForm())
		connect.AssertEqual(t, skipTrialTestNamed(trialCheckoutForm), []string{"subscription_data[trial_period_days]", "wallet_options[link][display]"})
		skipTrialTestCheckout(t, clientSession, StripeItemProYearly, true)
		for _, key := range skipTrialTestNamed(trialCheckoutForm) {
			trialCheckoutForm.Del(key)
		}
		connect.AssertEqual(t, stripeEnv.lastCheckoutForm(), trialCheckoutForm)
		requireTrialKept()

		for _, skipTrial := range []bool{false, true} {
			sheet := skipTrialTestSheet(t, clientSession, model.PlanMonthly, skipTrial)
			connect.AssertEqual(t, sheet.IntentType, "payment")
			connect.AssertEqual(t, skipTrialTestNamed(stripeEnv.lastSubscriptionForm()), []string{})
			skipTrialTestCheckout(t, clientSession, StripeItemProMonthly, skipTrial)
			connect.AssertEqual(t, skipTrialTestNamed(stripeEnv.lastCheckoutForm()), []string{})
		}
		connect.AssertEqual(t, len(stripeEnv.unexpected), 0)
	})
}

// A person asks for the sheet with the trial, goes back and pays at once, or the other
// way around: the sheet they left can't be paid anymore, so only the last one charges.
func TestStripeSheetOfTheOtherChoiceIsReplaced(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		installWinbackTestEnv(t)
		stripeEnv := installWinbackStripeTestEnv(t)
		stripeEnv.listsSubscriptions = true
		_, clientSession := cardPlanTestNetwork(t, context.Background(), "skiptrialsheets")
		left := []string{}
		for i, skipTrial := range []bool{false, true, false, true} {
			sheet := skipTrialTestSheet(t, clientSession, model.PlanYearly, skipTrial)
			if slices.Contains(left, sheet.SubscriptionId) {
				t.Fatalf("sheet %d is one that was left: %s", i, sheet.SubscriptionId)
			}
			if !slices.Equal(stripeEnv.canceledSubscriptionIds, left) {
				t.Fatalf("after sheet %d the sheets that can't be paid anymore are %v, want %v", i, stripeEnv.canceledSubscriptionIds, left)
			}
			left = append(left, sheet.SubscriptionId)
		}
	})
}

// "Pay another way" always leads to a page where the person can pay: after a trial
// refused for its card, for its account or for not being a card, with a yes whose
// payment was declined, and while the question is still open. The year is charged at
// once, and no way to pay is left out.
func TestStripeYearIsSoldAfterARefusedTrial(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		stripeEnv := installWinbackStripeTestEnv(t)
		stripeEnv.listsSubscriptions = true
		for _, stamp := range stripeTrialAskingStamps {
			networkId, clientSession := cardPlanTestNetwork(t, ctx, "skiptrialrefused")
			customerId := "cus_" + networkId.String()
			refusedId := "sub_refused_" + networkId.String()
			stripeEnv.stateLock.Lock()
			stripeEnv.subscriptions = append(stripeEnv.subscriptions,
				map[string]any{"id": refusedId, "object": "subscription", "customer": customerId, "status": "canceled", "metadata": map[string]any{
					stripeMetadataNetworkId: networkId.String(), stripeMetadataPlan: model.PlanYearly, stripeMetadataCardCheck: stamp,
				}},
				map[string]any{"id": "sub_declined_" + networkId.String(), "object": "subscription", "customer": customerId, "status": "canceled", "metadata": map[string]any{
					stripeMetadataNetworkId: networkId.String(), stripeMetadataPlan: model.PlanYearly, stripeMetadataRefusedTrial: refusedId,
				}},
			)
			stripeEnv.stateLock.Unlock()
			if stamp != stripeCardCheckNoCard {
				connect.AssertEqual(t, stripeTrialQuestionNotes.set(ctx, networkId, refusedId, stripeTrialQuestionTime), nil)
			}
			sheet := skipTrialTestSheet(t, clientSession, model.PlanYearly, true)
			connect.AssertEqual(t, sheet.IntentType, "payment")
			connect.AssertEqual(t, skipTrialTestNamed(stripeEnv.lastSubscriptionForm()), []string{})
			checkout := skipTrialTestCheckout(t, clientSession, StripeItemProYearly, true)
			if checkout.ClientSecret == "" {
				t.Fatalf("%s: checkout has no page: %+v", stamp, checkout)
			}
			connect.AssertEqual(t, skipTrialTestNamed(stripeEnv.lastCheckoutForm()), []string{})
		}
	})
}

// The page a person left open can't start a second plan once a card plan is credited:
// they started Checkout with the trial, went back and paid at once in another. The one
// that was paid stays, and so does one made after the payment. A later check closes
// nothing.
func TestStripePageLeftOpenIsClosedOnceAPlanIsPaid(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		stripeEnv := installWinbackStripeTestEnv(t)
		networkId, clientSession := cardPlanTestNetwork(t, ctx, "skiptrialpages")
		otherNetworkId, otherSession := cardPlanTestNetwork(t, ctx, "skiptrialother")
		left := skipTrialTestCheckout(t, clientSession, StripeItemProYearly, false)
		paid := skipTrialTestCheckout(t, clientSession, StripeItemProYearly, true)
		others := skipTrialTestCheckout(t, otherSession, StripeItemProYearly, false)
		stripeEnv.setCheckoutStatus(paid.SessionId, "complete")
		creditTime := server.NowUtc()
		since := skipTrialTestCheckout(t, clientSession, StripeItemProYearly, true)
		stripeEnv.stateLock.Lock()
		stripeEnv.checkoutSessions[since.SessionId]["created"] = creditTime.Add(time.Minute).Unix()
		stripeEnv.stateLock.Unlock()

		check := func(networkId server.Id, creditTime time.Time, boughtStore string, readStores ...string) {
			t.Helper()
			_, err := TurnOffRenewalsBesidePlan(&TurnOffRenewalsBesidePlanArgs{
				TurnOffOtherRenewalsArgs: TurnOffOtherRenewalsArgs{NetworkId: networkId, CreditTime: creditTime, ReadStores: readStores},
				BoughtStore:              boughtStore,
			}, clientSession)
			connect.AssertEqual(t, err, nil)
		}
		// a later check, and a plan that is no card plan
		check(networkId, creditTime, model.SubscriptionMarketStripe, model.SubscriptionMarketStripe)
		check(networkId, creditTime, model.SubscriptionMarketGamma)
		connect.AssertEqual(t, len(stripeEnv.expiredCheckoutSessionIds), 0)
		for range 2 {
			check(networkId, creditTime, model.SubscriptionMarketStripe)
			connect.AssertEqual(t, stripeEnv.expiredCheckoutSessionIds, []string{left.SessionId})
		}
		check(otherNetworkId, creditTime.Add(-time.Hour), model.SubscriptionMarketStripe)
		connect.AssertEqual(t, stripeEnv.expiredCheckoutSessionIds, []string{left.SessionId})
		stripeEnv.stateLock.Lock()
		connect.AssertEqual(t, stripeEnv.checkoutSessions[others.SessionId]["status"], "open")
		stripeEnv.stateLock.Unlock()
	})
}

// The synthetic Stripe refuses what Stripe does: a parameter that its list for the
// request doesn't have, at any depth. Before, it took everything, and the tests passed
// with a request that Stripe refused.
func TestSyntheticStripeKnowsStripesParameters(t *testing.T) {
	for key, want := range map[string]bool{
		"mode":                                   true,
		"line_items[0][price]":                   true,
		"subscription_data[trial_period_days]":   true,
		"subscription_data[metadata][plan]":      true,
		"wallet_options[link][display]":          true,
		"metadata[network_id]":                   true,
		"expand[0]":                              true,
		"skip_trial":                             false,
		"trial_period_days":                      false,
		"line_items[0][prize]":                   false,
		"wallet_options[klarna][display]":        false,
		"subscription_data[trial_period][days]":  false,
		"subscription_data[metadata][plan][too]": false,
	} {
		if got := stripeTestParamKnown(reflect.TypeOf(&stripe.CheckoutSessionParams{}), key); got != want {
			t.Errorf("Checkout knows %s: %t, want %t", key, got, want)
		}
	}
	for key, want := range map[string]bool{
		"trial_period_days": true,
		"trial_settings[end_behavior][missing_payment_method]": true,
		"payment_settings[save_default_payment_method]":        true,
		"wallet_options[link][display]":                        false,
	} {
		if got := stripeTestParamKnown(reflect.TypeOf(&stripe.SubscriptionParams{}), key); got != want {
			t.Errorf("a subscription knows %s: %t, want %t", key, got, want)
		}
	}
}
