package controller

import (
	"encoding/json"
	"testing"

	"github.com/urnetwork/server/model"
)

// storage-grace-pass's D-QUOTA-18 seam: each market's end reason, and its kind under QD-1680's default
// ChosenEndReasons {customer_cancel}. Pure.

func TestDowngradeGraceKindFromEachMarket(t *testing.T) {
	settings := model.DefaultDowngradeGraceSettings()
	present := json.RawMessage(`{}`)
	cases := []struct {
		name   string
		reason MarketEndReason
		kind   string
	}{
		// Stripe, both reasons: cancel_at_period_end and cancellation_details.reason
		{"stripe cancel_at_period_end", stripeMarketEndReason(true, ""), model.NetworkDowngradeGraceKindChosen},
		{"stripe cancellation_requested", stripeMarketEndReason(false, "cancellation_requested"), model.NetworkDowngradeGraceKindChosen},
		{"stripe payment_failed", stripeMarketEndReason(false, "payment_failed"), model.NetworkDowngradeGraceKindLapse},
		{"stripe payment_disputed", stripeMarketEndReason(false, "payment_disputed"), model.NetworkDowngradeGraceKindLapse},
		{"stripe payment_failed after a cancel at the period's end", stripeMarketEndReason(true, "payment_failed"), model.NetworkDowngradeGraceKindLapse},
		// Apple's expirationIntent 1 to 5
		{"apple 1", appleMarketEndReason(1), model.NetworkDowngradeGraceKindChosen},
		{"apple 2", appleMarketEndReason(2), model.NetworkDowngradeGraceKindLapse},
		{"apple 3", appleMarketEndReason(3), model.NetworkDowngradeGraceKindLapse},
		{"apple 4", appleMarketEndReason(4), model.NetworkDowngradeGraceKindLapse},
		{"apple 5", appleMarketEndReason(5), ""},
		// Play's user, system and developer cancellations
		{"play user", playMarketEndReason(&PlayCanceledStateContext{UserInitiatedCancellation: present}), model.NetworkDowngradeGraceKindChosen},
		{"play system", playMarketEndReason(&PlayCanceledStateContext{SystemInitiatedCancellation: present}), model.NetworkDowngradeGraceKindLapse},
		{"play developer", playMarketEndReason(&PlayCanceledStateContext{DeveloperInitiatedCancellation: present}), model.NetworkDowngradeGraceKindLapse},
		{"play replacement", playMarketEndReason(&PlayCanceledStateContext{ReplacementCancellation: present}), ""},
		{"play none", playMarketEndReason(nil), ""},
		// one-time and unknown
		{"one-time", MarketEndReasonOneTimeEnded, model.NetworkDowngradeGraceKindLapse},
		{"unknown", MarketEndReasonUnknown, ""},
	}
	want := map[string]MarketEndReason{
		"stripe cancel_at_period_end":   MarketEndReasonCustomerCancel,
		"stripe cancellation_requested": MarketEndReasonCustomerCancel,
		"stripe payment_failed":         MarketEndReasonPaymentFailed,
		"stripe payment_disputed":       MarketEndReasonPaymentDisputed,
		"apple 1":                       MarketEndReasonCustomerCancel,
		"apple 2":                       MarketEndReasonBillingRetryExhausted,
		"apple 3":                       MarketEndReasonPriceIncreaseDeclined,
		"apple 4":                       MarketEndReasonProductUnavailable,
		"apple 5":                       MarketEndReasonUnknown,
		"play user":                     MarketEndReasonCustomerCancel,
		"play system":                   MarketEndReasonBillingRetryExhausted,
		"play developer":                MarketEndReasonDeveloperCancel,
	}
	for _, c := range cases {
		if reason, ok := want[c.name]; ok && reason != c.reason {
			t.Errorf("%s: reason %s, want %s", c.name, c.reason, reason)
		}
		kind, known := model.DowngradeGraceKindOfEndReason(settings, string(c.reason))
		if kind != c.kind || known != (c.kind != "") {
			t.Errorf("%s (%s): kind %q known %t, want %q", c.name, c.reason, kind, known, c.kind)
		}
	}
	// the markets that never renew
	for _, market := range []string{model.SubscriptionMarketSolana, model.SubscriptionMarketMonero, model.SubscriptionMarketGift} {
		if !marketIsOneTime(market) {
			t.Errorf("%s reads as renewing", market)
		}
	}
	for _, market := range []string{model.SubscriptionMarketStripe, model.SubscriptionMarketApple, model.SubscriptionMarketGoogle, model.SubscriptionMarketManual, ""} {
		if marketIsOneTime(market) {
			t.Errorf("%s reads as one-time", market)
		}
	}
}

// The raw store answers carry the reason through the details' mappers.
func TestDowngradeGraceKindFromStoreStates(t *testing.T) {
	sub := &stripeCustomerSubscription{Id: "sub_synthetic", Status: "canceled"}
	sub.CancellationDetails.Reason = "cancellation_requested"
	if reason := stripeSubscriptionState(sub).EndReason; reason != MarketEndReasonCustomerCancel {
		t.Errorf("stripe: %s", reason)
	}
	play := &PlaySubscription{}
	if err := json.Unmarshal([]byte(`{"subscriptionState":"SUBSCRIPTION_STATE_EXPIRED","canceledStateContext":{"systemInitiatedCancellation":{}}}`), play); err != nil {
		t.Fatal(err)
	}
	if reason := playSubscriptionState(play).EndReason; reason != MarketEndReasonBillingRetryExhausted {
		t.Errorf("play: %s", reason)
	}
}

// Until the market says, the reason is unknown, which reads as no kind, so the pass keeps the lapse's end; an empty
// ChosenEndReasons makes every fall a lapse.
func TestDowngradeGraceUnknownReadsAsLapse(t *testing.T) {
	settings := model.DefaultDowngradeGraceSettings()
	for _, reason := range []string{"", string(MarketEndReasonUnknown)} {
		if kind, known := model.DowngradeGraceKindOfEndReason(settings, reason); known || kind != "" {
			t.Errorf("%q: kind %q known %t", reason, kind, known)
		}
	}
	settings.ChosenEndReasons = nil
	if kind, _ := model.DowngradeGraceKindOfEndReason(settings, string(MarketEndReasonCustomerCancel)); kind != model.NetworkDowngradeGraceKindLapse {
		t.Errorf("an empty chosen set reads customer_cancel as %s", kind)
	}
	grace := &model.NetworkDowngradeGrace{}
	if grace.EffectiveKind() != model.NetworkDowngradeGraceKindLapse {
		t.Errorf("an unknown kind reads %s", grace.EffectiveKind())
	}
}
