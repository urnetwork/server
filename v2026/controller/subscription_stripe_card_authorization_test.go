package controller

// Hermetic tests (no database) of the trial card authorization
// (subscription_stripe_card_authorization.go): what the bank's answers decide,
// that an approved card's hold is released and the bank sees one hold per
// card, that a card the bank declines refuses a Checkout trial (before this
// check such a card started its trial and failed its first charge 14 days
// later), and that the hold's release is never handled as a refund. Stripe
// is the fake api of subscription_stripe_card_check_fake_test.go.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stripe/stripe-go/v82"
	"github.com/stripe/stripe-go/v82/subscription"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// What each kind of error from Stripe decides: a card error declines unless
// the bank could not judge the card now; anything else judges nothing.
func TestStripeCardAuthorizationForError(t *testing.T) {
	cardError := func(code stripe.ErrorCode, declineCode stripe.DeclineCode) error {
		return &stripe.Error{Type: stripe.ErrorTypeCard, Code: code, DeclineCode: declineCode}
	}
	cases := []struct {
		err        error
		wantResult string
		wantReason string
	}{
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeInsufficientFunds), stripeCardAuthorizationDeclined, "insufficient_funds"},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeDoNotHonor), stripeCardAuthorizationDeclined, "do_not_honor"},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeGenericDecline), stripeCardAuthorizationDeclined, "generic_decline"},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeFraudulent), stripeCardAuthorizationDeclined, "fraudulent"},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeCurrencyNotSupported), stripeCardAuthorizationDeclined, "currency_not_supported"},
		{cardError(stripe.ErrorCodeExpiredCard, ""), stripeCardAuthorizationDeclined, "expired_card"},
		{cardError(stripe.ErrorCodeCardDeclined, ""), stripeCardAuthorizationDeclined, "card_declined"},
		{cardError(stripe.ErrorCodeAuthenticationRequired, ""), stripeCardAuthorizationUnverified, "authentication_required"},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeAuthenticationRequired), stripeCardAuthorizationUnverified, "authentication_required"},
		{cardError(stripe.ErrorCodeProcessingError, ""), stripeCardAuthorizationUnverified, "processing_error"},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeTryAgainLater), stripeCardAuthorizationUnverified, "try_again_later"},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeIssuerNotAvailable), stripeCardAuthorizationUnverified, "issuer_not_available"},
		{&stripe.Error{Type: stripe.ErrorTypeAPI}, stripeCardAuthorizationUnverified, "api_error"},
		{&stripe.Error{Type: stripe.ErrorTypeInvalidRequest, Code: stripe.ErrorCodeParameterInvalidEmpty}, stripeCardAuthorizationUnverified, "parameter_invalid_empty"},
		{errors.New("dial tcp: connection refused"), stripeCardAuthorizationUnverified, "error"},
	}
	for _, c := range cases {
		got := stripeCardAuthorizationForError(c.err)
		if got.Result != c.wantResult || got.Reason != c.wantReason {
			t.Errorf("%v: got %+v, want %s (%s)", c.err, got, c.wantResult, c.wantReason)
		}
	}
}

// A trial subscription of a network on the fake, with its card answering
// cvcCheck, read back as stripe-go reads it.
func stripeCardAuthorizationTrial(t testing.TB, fake *stripeCardCheckFake, name string, metadata map[string]string, cvcCheck string) *stripe.Subscription {
	t.Helper()
	now := server.NowUtc()
	trialEnd := now.Add(StripeSubscriptionTrialDays * 24 * time.Hour)
	fake.addCard("pm_"+name, "cus_"+name, cvcCheck)
	fake.addSubscription("sub_"+name, "cus_"+name, server.NewId(), "trialing", metadata, "pm_"+name, "in_"+name, now.Add(-time.Minute), trialEnd)
	fake.addInvoice("in_"+name, "sub_"+name, 0, now.Add(-time.Minute), trialEnd)
	params := &stripe.SubscriptionParams{}
	params.AddExpand("default_payment_method")
	sub, err := subscription.Get("sub_"+name, params)
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

// An approved card: one authorization of US$1.00, manual capture, off
// session, on the subscription's customer and card, released at once.
func TestStripeAuthorizeTrialCardApprovedIsReleased(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	sub := stripeCardAuthorizationTrial(t, fake, "approved", map[string]string{"plan": "yearly"}, "pass")

	got := stripeAuthorizeTrialCard(sub, sub.DefaultPaymentMethod, defaultStripeTrialCardAuthorizationSettings())
	if got.Result != stripeCardAuthorizationPassed {
		t.Fatalf("result = %+v, want passed", got)
	}
	forms, released := fake.authorizations()
	if len(forms) != 1 {
		t.Fatalf("authorizations = %v, want one", forms)
	}
	for _, want := range []string{
		"amount=100",
		"currency=usd",
		"capture_method=manual",
		"confirm=true",
		"off_session=true",
		"customer=cus_approved",
		"payment_method=pm_approved",
		"payment_method_types[0]=card",
		"metadata[purpose]=trial_card_check",
		"metadata[subscription_id]=sub_approved",
	} {
		if !strings.Contains("&"+forms[0]+"&", "&"+want+"&") {
			t.Errorf("authorization %q lacks %s", forms[0], want)
		}
	}
	if !slices.Equal(released, []string{"pi_pm_approved_1"}) {
		t.Fatalf("released = %v, want the authorization", released)
	}
}

// Every pass that judges the same card gets Stripe's first answer: the bank
// sees one hold, and a replayed pass is still a pass.
func TestStripeAuthorizeTrialCardOneHoldPerCard(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	sub := stripeCardAuthorizationTrial(t, fake, "twice", map[string]string{"plan": "yearly"}, "pass")
	settings := defaultStripeTrialCardAuthorizationSettings()
	for i := 0; i < 3; i += 1 {
		if got := stripeAuthorizeTrialCard(sub, sub.DefaultPaymentMethod, settings); got.Result != stripeCardAuthorizationPassed {
			t.Fatalf("pass %d: result = %+v, want passed", i, got)
		}
	}
	forms, released := fake.authorizations()
	if len(forms) != 1 || len(released) != 1 {
		t.Fatalf("authorizations %v, released %v: want one hold, released once", forms, released)
	}
	if got := fake.requestCount("POST /v1/payment_intents"); got != 6 {
		// three creates (two replayed) and three cancels (two refused as
		// released before)
		t.Fatalf("payment intent requests = %d, want 6", got)
	}
}

// The bank's answers: a decline refuses, the answers that judge nothing are
// unverified, and nothing is asked for a card Stripe cannot authorize this
// way.
func TestStripeAuthorizeTrialCardBankAnswers(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	settings := defaultStripeTrialCardAuthorizationSettings()
	cases := []struct {
		answer     string
		wantResult string
		wantReason string
	}{
		{"insufficient_funds", stripeCardAuthorizationDeclined, "insufficient_funds"},
		{"do_not_honor", stripeCardAuthorizationDeclined, "do_not_honor"},
		{"try_again_later", stripeCardAuthorizationUnverified, "try_again_later"},
		{"authentication_required", stripeCardAuthorizationUnverified, "authentication_required"},
		{"processing_error", stripeCardAuthorizationUnverified, "processing_error"},
		{"api_error", stripeCardAuthorizationUnverified, "api_error"},
	}
	for _, c := range cases {
		sub := stripeCardAuthorizationTrial(t, fake, "answer_"+c.answer, map[string]string{"plan": "yearly"}, "pass")
		fake.answerAuthorization("pm_answer_"+c.answer, c.answer)
		got := stripeAuthorizeTrialCard(sub, sub.DefaultPaymentMethod, settings)
		if got.Result != c.wantResult || got.Reason != c.wantReason {
			t.Errorf("%s: got %+v, want %s (%s)", c.answer, got, c.wantResult, c.wantReason)
		}
	}
	if _, released := fake.authorizations(); len(released) != 0 {
		t.Fatalf("released %v: nothing was approved", released)
	}

	// nothing to ask: not a card, no customer, authorization off
	before := fake.requestCount("POST /v1/payment_intents")
	link := &stripe.PaymentMethod{ID: "pm_link", Type: stripe.PaymentMethodTypeLink}
	sub := &stripe.Subscription{ID: "sub_link", Customer: &stripe.Customer{ID: "cus_link"}, Metadata: map[string]string{}}
	if got := stripeAuthorizeTrialCard(sub, link, settings); got.Result != stripeCardAuthorizationSkipped {
		t.Errorf("link: %+v, want skipped", got)
	}
	card := &stripe.PaymentMethod{ID: "pm_orphan", Type: stripe.PaymentMethodTypeCard}
	if got := stripeAuthorizeTrialCard(&stripe.Subscription{ID: "sub_orphan", Metadata: map[string]string{}}, card, settings); got.Result != stripeCardAuthorizationUnverified {
		t.Errorf("no customer: %+v, want unverified", got)
	}
	off := defaultStripeTrialCardAuthorizationSettings()
	off.Amount = 0
	if got := stripeAuthorizeTrialCard(sub, card, off); got.Result != stripeCardAuthorizationUnverified {
		t.Errorf("off: %+v, want unverified", got)
	}
	if after := fake.requestCount("POST /v1/payment_intents"); after != before {
		t.Fatalf("%d authorizations asked for cards that need none", after-before)
	}
}

// The root cause: a Checkout trial whose card passed its CVC check started
// even when the card's bank would decline it, and its first charge failed at
// the trial's end. Now the bank is asked first: a declined card refuses the
// trial (stamped declined, the card unset and detached, the subscription
// canceled, the report's card_declined), an approved or unjudged card starts
// it, and a dry run asks nothing.
func TestStripeInvoiceTrialCardGateRefusesADeclinedCard(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	now := server.NowUtc()
	notCredited := func() bool { return false }
	checkout := map[string]string{"plan": "yearly"}
	gate := func(sub *stripe.Subscription, dryRun bool) (stripeTrialCardDecision, error) {
		t.Helper()
		invoice := &StripeEventInvoiceObject{Id: "in_" + strings.TrimPrefix(sub.ID, "sub_"), Total: 0, BillingReason: stripeInvoiceBillingReasonSubscriptionCreate}
		return stripeInvoiceTrialCardGate(sub, invoice, now, dryRun, notCredited)
	}
	authorizations := func(result string) float64 {
		return testutil.ToFloat64(stripeCardAuthorizationsTotal.WithLabelValues(stripeCardCheckFlowCheckout, result))
	}
	declinedBefore := authorizations(stripeCardAuthorizationDeclined)
	passedBefore := authorizations(stripeCardAuthorizationPassed)
	unverifiedBefore := authorizations(stripeCardAuthorizationUnverified)

	// a dry run asks the bank nothing, and credits
	dry := stripeCardAuthorizationTrial(t, fake, "dry", checkout, "pass")
	fake.answerAuthorization("pm_dry", "insufficient_funds")
	if decision, err := gate(dry, true); err != nil || decision != stripeTrialCardCredit {
		t.Fatalf("dry run: decision %d, err %v", decision, err)
	}
	if forms, _ := fake.authorizations(); len(forms) != 0 {
		t.Fatalf("a dry run authorized %v", forms)
	}

	// the bank declines the card: refused
	declined := stripeCardAuthorizationTrial(t, fake, "declined", checkout, "pass")
	fake.answerAuthorization("pm_declined", "insufficient_funds")
	decision, err := gate(declined, false)
	if err != nil || decision != stripeTrialCardRefused {
		t.Fatalf("declined card: decision %d, err %v, want refused", decision, err)
	}
	updates, detached, canceled := fake.writes()
	if len(updates) != 1 || !strings.HasPrefix(updates[0], "sub_declined ") ||
		!strings.Contains(updates[0], "metadata[card_check]=declined") ||
		!strings.Contains(updates[0], "default_payment_method=") {
		t.Fatalf("updates = %v, want the declined stamp with the card unset", updates)
	}
	if !slices.Equal(detached, []string{"pm_declined"}) || !slices.Equal(canceled, []string{"sub_declined"}) {
		t.Fatalf("detached %v, canceled %v", detached, canceled)
	}
	if fake.metadata("sub_declined")["card_check"] != "declined" || fake.status("sub_declined") != "canceled" {
		t.Fatalf("declined subscription at stripe: %v %s", fake.metadata("sub_declined"), fake.status("sub_declined"))
	}
	// the report's answer names the decline
	refusal := stripeCardCheckRefusalError(declined.Metadata[stripeMetadataCardCheck])
	if refusal.Code != "card_declined" || refusal.Message != purchaseCardDeclinedMessage {
		t.Fatalf("refusal = %+v, want card_declined", refusal)
	}
	if got := authorizations(stripeCardAuthorizationDeclined) - declinedBefore; got != 1 {
		t.Fatalf("declined authorizations counted %v, want 1", got)
	}

	// read again: the stamp refuses with nothing more asked or written
	again, err := stripeSubscriptionForInvoice(context.Background(), "in_declined")
	if err != nil {
		t.Fatal(err)
	}
	if decision, err := gate(again, false); err != nil || decision != stripeTrialCardRefused {
		t.Fatalf("declined again: decision %d, err %v", decision, err)
	}
	if forms, _ := fake.authorizations(); len(forms) != 1 {
		t.Fatalf("the stamped trial was authorized again: %v", forms)
	}

	// an approved card starts the trial, its hold released
	approved := stripeCardAuthorizationTrial(t, fake, "approved", checkout, "pass")
	if decision, err := gate(approved, false); err != nil || decision != stripeTrialCardCredit {
		t.Fatalf("approved card: decision %d, err %v, want credit", decision, err)
	}
	if _, released := fake.authorizations(); !slices.Equal(released, []string{"pi_pm_approved_2"}) {
		t.Fatalf("released = %v, want the approved card's hold", released)
	}
	if got := authorizations(stripeCardAuthorizationPassed) - passedBefore; got != 1 {
		t.Fatalf("passed authorizations counted %v, want 1", got)
	}

	// a card the bank could not judge starts the trial
	unjudged := stripeCardAuthorizationTrial(t, fake, "unjudged", checkout, "unavailable")
	fake.answerAuthorization("pm_unjudged", "authentication_required")
	if decision, err := gate(unjudged, false); err != nil || decision != stripeTrialCardCredit {
		t.Fatalf("unjudged card: decision %d, err %v, want credit", decision, err)
	}
	if got := authorizations(stripeCardAuthorizationUnverified) - unverifiedBefore; got != 1 {
		t.Fatalf("unverified authorizations counted %v, want 1", got)
	}

	// a card whose CVC check failed is refused for that, never authorized
	cvc := stripeCardAuthorizationTrial(t, fake, "cvcfail", checkout, "fail")
	if decision, err := gate(cvc, false); err != nil || decision != stripeTrialCardRefused {
		t.Fatalf("cvc card: decision %d, err %v", decision, err)
	}
	if fake.metadata("sub_cvcfail")["card_check"] != "cvc_failed" {
		t.Fatalf("cvc card stamp = %v", fake.metadata("sub_cvcfail"))
	}
	if forms, _ := fake.authorizations(); len(forms) != 3 {
		t.Fatalf("authorizations = %v, want the declined, approved and unjudged cards only", forms)
	}
	if _, detachedNow, canceledNow := fake.writes(); len(detachedNow) != 2 || len(canceledNow) != 2 {
		t.Fatalf("only the declined and cvc cards are detached and canceled: %v %v", detachedNow, canceledNow)
	}
}

// A sheet refused for a declined card never blocks a new purchase, like one
// refused for its CVC check.
func TestStripeDeclinedSheetNeverBlocksANewPurchase(t *testing.T) {
	sub := &stripe.Subscription{
		Status:               stripe.SubscriptionStatusTrialing,
		Metadata:             map[string]string{"payment_sheet": "pending", "card_check": "declined"},
		DefaultPaymentMethod: &stripe.PaymentMethod{ID: "pm_card"},
	}
	if stripeSubscriptionBlocksNewPurchase(sub) {
		t.Fatalf("a declined sheet blocks a new purchase")
	}
	if !stripeCardCheckRefused(sub) {
		t.Fatalf("the declined stamp is not a refusal")
	}
}

// The release of a trial's authorization reaches the webhook as a refund of a
// charge that was never captured: no money moved, so nothing is clawed back,
// and no refund is looked up or recorded for the operator.
func TestStripeChargeNeverCapturedIsNoRefund(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	clientSession := session.Testing_CreateClientSession(context.Background(), nil)
	captured := false
	released := &StripeEventChargeObject{
		Id:             "ch_released",
		PaymentIntent:  "pi_released",
		Amount:         100,
		AmountRefunded: 100,
		Captured:       &captured,
	}
	if _, err := stripeHandleChargeRefunded(released, clientSession); err != nil {
		t.Fatalf("charge.refunded of a released authorization: %v", err)
	}
	if got := fake.requestCount("GET /v1/refunds"); got != 0 {
		t.Fatalf("the refunds of a released authorization were listed %d times", got)
	}
	if got := fake.requestCount("GET /v1/checkout/sessions"); got != 0 {
		t.Fatalf("a released authorization was looked up as a purchase %d times", got)
	}

	// a charge that says nothing about its capture is a payment as before
	if (&StripeEventChargeObject{Id: "ch_paid"}).neverCaptured() {
		t.Fatalf("a charge with no capture field was taken for an authorization")
	}
	capturedTrue := true
	if (&StripeEventChargeObject{Id: "ch_captured", Captured: &capturedTrue}).neverCaptured() {
		t.Fatalf("a captured charge was taken for an authorization")
	}
}
