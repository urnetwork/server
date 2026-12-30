package controller

// Root-cause tests (no database) of the trial card authorization
// (subscription_stripe_card_authorization.go), written against what the card
// check had before it, so they fail on the code without it:
//
//   - a Checkout trial whose card passed its CVC check started even when the
//     card's bank would decline it: its first charge then failed at the
//     trial's end, after the customer had left. Now the bank is asked first,
//     and the trial is refused.
//   - releasing the authorization reaches the webhook as charge.refunded on a
//     charge that was never captured. Handled as a refund, it would look up
//     the charge's refunds and purchase and record an unmatched refund for an
//     operator on every trial. No money moved, so nothing is done.
//
// Stripe is the fake api of subscription_stripe_card_check_fake_test.go.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

func TestStripeTrialCardTheBankDeclinesIsNotCredited(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	ctx := context.Background()
	now := server.NowUtc()
	trialEnd := now.Add(StripeSubscriptionTrialDays * 24 * time.Hour)
	networkId := server.NewId()
	fake.addCard("pm_bankdeclines", "cus_bankdeclines", "pass")
	fake.addSubscription("sub_bankdeclines", "cus_bankdeclines", networkId, "trialing", map[string]string{"plan": "yearly"}, "pm_bankdeclines", "in_bankdeclines", now.Add(-time.Minute), trialEnd)
	fake.addInvoice("in_bankdeclines", "sub_bankdeclines", 0, now.Add(-time.Minute), trialEnd)
	fake.answerAuthorization("pm_bankdeclines", "insufficient_funds")

	sub, err := stripeSubscriptionForInvoice(ctx, "in_bankdeclines")
	if err != nil || sub == nil {
		t.Fatalf("subscription = %v, err = %v", sub, err)
	}
	invoice := &StripeEventInvoiceObject{Id: "in_bankdeclines", Total: 0, BillingReason: stripeInvoiceBillingReasonSubscriptionCreate}
	decision, err := stripeInvoiceTrialCardGate(sub, invoice, now, false, func() bool { return false })
	if err != nil || decision != stripeTrialCardRefused {
		t.Fatalf("a trial card its bank declines: decision %d, err %v, want refused", decision, err)
	}
	if fake.metadata("sub_bankdeclines")["card_check"] != "declined" || fake.status("sub_bankdeclines") != "canceled" || fake.defaultPaymentMethod("sub_bankdeclines") != "" {
		t.Fatalf("declined trial at stripe: %v %s %q", fake.metadata("sub_bankdeclines"), fake.status("sub_bankdeclines"), fake.defaultPaymentMethod("sub_bankdeclines"))
	}
}

func TestStripeReleasedAuthorizationIsNotARefund(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	var charge StripeEventChargeObject
	payload := `{"id":"ch_released","object":"charge","payment_intent":"pi_released","amount":100,"amount_refunded":100,"captured":false,"refunded":true}`
	if err := json.Unmarshal([]byte(payload), &charge); err != nil {
		t.Fatal(err)
	}
	if _, err := stripeHandleChargeRefunded(&charge, session.Testing_CreateClientSession(context.Background(), nil)); err != nil {
		t.Fatalf("charge.refunded of a released authorization: %v", err)
	}
	if got := fake.requestCount("GET /v1/refunds"); got != 0 {
		t.Fatalf("the refunds of a released authorization were listed %d times", got)
	}
}
