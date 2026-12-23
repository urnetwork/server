package controller

// Hermetic tests (no database) of the trial card authorization
// (subscription_stripe_card_authorization.go): what the bank's answers decide,
// that only an approval passes (owner, 2026-12-05), that an answer that
// judges nothing is asked again under a new key and refuses the trial when no
// attempt judged the card, that an approved card's hold is released and the
// bank sees one hold per attempt, that a card the bank declines refuses a
// Checkout trial (before this check such a card started its trial and failed
// its first charge 14 days later), and that the hold's release is never
// handled as a refund. Stripe is the fake api of
// subscription_stripe_card_check_fake_test.go.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// What each kind of error from Stripe decides, and what the check does next:
// a card error declines unless the bank could not judge the card now (asked
// again under a new key) or wants the cardholder (unverified); a request in
// flight, rate limited or unanswered is asked again under the same key; a
// server error under the next key; anything else is unverified.
func TestStripeCardAuthorizationForError(t *testing.T) {
	cardError := func(code stripe.ErrorCode, declineCode stripe.DeclineCode) error {
		return &stripe.Error{Type: stripe.ErrorTypeCard, Code: code, DeclineCode: declineCode, HTTPStatusCode: http.StatusPaymentRequired}
	}
	cases := []struct {
		err        error
		wantResult string
		wantReason string
		wantNext   stripeCardAuthorizationNext
	}{
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeInsufficientFunds), stripeCardAuthorizationDeclined, "insufficient_funds", stripeCardAuthorizationNextDone},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeDoNotHonor), stripeCardAuthorizationDeclined, "do_not_honor", stripeCardAuthorizationNextDone},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeGenericDecline), stripeCardAuthorizationDeclined, "generic_decline", stripeCardAuthorizationNextDone},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeFraudulent), stripeCardAuthorizationDeclined, "fraudulent", stripeCardAuthorizationNextDone},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeCurrencyNotSupported), stripeCardAuthorizationDeclined, "currency_not_supported", stripeCardAuthorizationNextDone},
		{cardError(stripe.ErrorCodeExpiredCard, ""), stripeCardAuthorizationDeclined, "expired_card", stripeCardAuthorizationNextDone},
		{cardError(stripe.ErrorCodeCardDeclined, ""), stripeCardAuthorizationDeclined, "card_declined", stripeCardAuthorizationNextDone},
		{cardError(stripe.ErrorCodeAuthenticationRequired, ""), stripeCardAuthorizationUnverified, "authentication_required", stripeCardAuthorizationNextDone},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeAuthenticationRequired), stripeCardAuthorizationUnverified, "authentication_required", stripeCardAuthorizationNextDone},
		{cardError(stripe.ErrorCodeProcessingError, ""), stripeCardAuthorizationUnverified, "processing_error", stripeCardAuthorizationNextAttempt},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeTryAgainLater), stripeCardAuthorizationUnverified, "try_again_later", stripeCardAuthorizationNextAttempt},
		{cardError(stripe.ErrorCodeCardDeclined, stripe.DeclineCodeIssuerNotAvailable), stripeCardAuthorizationUnverified, "issuer_not_available", stripeCardAuthorizationNextAttempt},
		{&stripe.Error{Type: stripe.ErrorTypeAPI, HTTPStatusCode: http.StatusInternalServerError}, stripeCardAuthorizationUnverified, "api_error", stripeCardAuthorizationNextAttempt},
		{&stripe.Error{Type: stripe.ErrorTypeInvalidRequest, Code: stripe.ErrorCodeParameterInvalidEmpty, HTTPStatusCode: http.StatusBadRequest}, stripeCardAuthorizationUnverified, "parameter_invalid_empty", stripeCardAuthorizationNextDone},
		{&stripe.Error{Type: stripe.ErrorTypeIdempotency, Code: stripe.ErrorCodeIdempotencyKeyInUse, HTTPStatusCode: http.StatusConflict}, stripeCardAuthorizationBusy, "idempotency_key_in_use", stripeCardAuthorizationNextSameKey},
		{&stripe.Error{Type: stripe.ErrorTypeInvalidRequest, Code: stripe.ErrorCodeRateLimit, HTTPStatusCode: http.StatusTooManyRequests}, stripeCardAuthorizationBusy, "rate_limit", stripeCardAuthorizationNextSameKey},
		{errors.New("dial tcp: connection refused"), stripeCardAuthorizationBusy, "error", stripeCardAuthorizationNextSameKey},
	}
	for _, c := range cases {
		got, next := stripeCardAuthorizationForError(c.err)
		if got.Result != c.wantResult || got.Reason != c.wantReason || next != c.wantNext {
			t.Errorf("%v: got %+v next %d, want %s (%s) next %d", c.err, got, next, c.wantResult, c.wantReason, c.wantNext)
		}
	}
}

// Each attempt of one check has a key of its own; the first is the key every
// pass used before retries existed, so passes that judge the same card follow
// the same answers.
func TestStripeTrialCardAuthorizationKeys(t *testing.T) {
	if got := stripeTrialCardAuthorizationKey("sub_a", "pm_b", 0); got != "trial-card-authorization-sub_a-pm_b" {
		t.Fatalf("first key %q", got)
	}
	if got := stripeTrialCardAuthorizationKey("sub_a", "pm_b", 2); got != "trial-card-authorization-sub_a-pm_b-retry-2" {
		t.Fatalf("retry key %q", got)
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
	sub, err := stripeClient().Subscriptions.Get("sub_"+name, params)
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
		// three creates (two replayed) and three cancels (the two later ones
		// find the hold released)
		t.Fatalf("payment intent requests = %d, want 6", got)
	}
}

// A release Stripe fails (a 500) is asked once more, under its own
// idempotency key, since Stripe replays a key's first answer, a server error
// included: the hold is released. Before, the failure was only logged, and
// the US$1 stayed held on the card until the authorization lapsed at the
// bank, days later.
func TestStripeAuthorizeTrialCardReleaseRetriesAFailedCancel(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	sub := stripeCardAuthorizationTrial(t, fake, "flaky", map[string]string{"plan": "yearly"}, "pass")
	fake.failIntentCancels(1)
	settings := defaultStripeTrialCardAuthorizationSettings()
	settings.RetryDelay = 0

	if got := stripeAuthorizeTrialCard(sub, sub.DefaultPaymentMethod, settings); got.Result != stripeCardAuthorizationPassed {
		t.Fatalf("result = %+v, want passed", got)
	}
	forms, released := fake.authorizations()
	if len(forms) != 1 {
		t.Fatalf("authorizations = %v, want one hold", forms)
	}
	if !slices.Equal(released, []string{"pi_pm_flaky_1"}) {
		t.Fatalf("released = %v, want the hold released after the failed cancel", released)
	}
	keys := fake.cancelKeys()
	if len(keys) != 2 || keys[0] == "" || keys[1] == "" || keys[0] == keys[1] {
		t.Fatalf("cancel idempotency keys = %q, want the failed cancel and its retry, each under its own key", keys)
	}
}

// The bank's answers: a decline refuses; an answer that judges nothing is
// asked again under a new key, up to MaxAttempts authorizations, and is
// unverified when none judged the card; an answer that wants the cardholder
// is unverified at once; and nothing is asked for a card Stripe cannot
// authorize this way, or with the check off.
func TestStripeAuthorizeTrialCardBankAnswers(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	settings := defaultStripeTrialCardAuthorizationSettings()
	settings.RetryDelay = 0
	cases := []struct {
		answer             string
		wantResult         string
		wantReason         string
		wantAuthorizations int
	}{
		{"insufficient_funds", stripeCardAuthorizationDeclined, "insufficient_funds", 1},
		{"do_not_honor", stripeCardAuthorizationDeclined, "do_not_honor", 1},
		{"try_again_later", stripeCardAuthorizationUnverified, "try_again_later", 3},
		{"authentication_required", stripeCardAuthorizationUnverified, "authentication_required", 1},
		{"processing_error", stripeCardAuthorizationUnverified, "processing_error", 3},
		{"api_error", stripeCardAuthorizationUnverified, "api_error", 3},
	}
	for _, c := range cases {
		sub := stripeCardAuthorizationTrial(t, fake, "answer_"+c.answer, map[string]string{"plan": "yearly"}, "pass")
		fake.answerAuthorization("pm_answer_"+c.answer, c.answer)
		formsBefore, _ := fake.authorizations()
		got := stripeAuthorizeTrialCard(sub, sub.DefaultPaymentMethod, settings)
		if got.Result != c.wantResult || got.Reason != c.wantReason {
			t.Errorf("%s: got %+v, want %s (%s)", c.answer, got, c.wantResult, c.wantReason)
		}
		formsAfter, _ := fake.authorizations()
		if made := len(formsAfter) - len(formsBefore); made != c.wantAuthorizations {
			t.Errorf("%s: %d authorizations, want %d", c.answer, made, c.wantAuthorizations)
		}
	}
	if _, released := fake.authorizations(); len(released) != 0 {
		t.Fatalf("released %v: nothing was approved", released)
	}

	// a processing error that clears on the retry passes, the retry's hold
	// released
	cleared := stripeCardAuthorizationTrial(t, fake, "cleared", map[string]string{"plan": "yearly"}, "pass")
	fake.answerAuthorizations("pm_cleared", "processing_error", "")
	if got := stripeAuthorizeTrialCard(cleared, cleared.DefaultPaymentMethod, settings); got.Result != stripeCardAuthorizationPassed {
		t.Fatalf("a processing error that clears: %+v, want passed", got)
	}
	if _, released := fake.authorizations(); len(released) != 1 {
		t.Fatalf("released %v: want the retry's hold", released)
	}

	// nothing to ask: neither a card nor Link, no customer, authorization off
	before := fake.requestCount("POST /v1/payment_intents")
	sub := &stripe.Subscription{ID: "sub_synthetic_debit", Customer: &stripe.Customer{ID: "cus_synthetic_debit"}, Metadata: map[string]string{}}
	for _, kind := range []stripe.PaymentMethodType{stripe.PaymentMethodTypeUSBankAccount, stripe.PaymentMethodTypeAmazonPay, stripe.PaymentMethodTypeCashApp} {
		other := &stripe.PaymentMethod{ID: "pm_synthetic_" + string(kind), Type: kind}
		if got := stripeAuthorizeTrialCard(sub, other, settings); got.Result != stripeCardAuthorizationSkipped {
			t.Errorf("%s: %+v, want skipped", kind, got)
		}
	}
	card := &stripe.PaymentMethod{ID: "pm_orphan", Type: stripe.PaymentMethodTypeCard}
	if got := stripeAuthorizeTrialCard(&stripe.Subscription{ID: "sub_orphan", Metadata: map[string]string{}}, card, settings); got.Result != stripeCardAuthorizationUnverified {
		t.Errorf("no customer: %+v, want unverified", got)
	}
	off := defaultStripeTrialCardAuthorizationSettings()
	off.Amount = 0
	if got := stripeAuthorizeTrialCard(sub, card, off); got.Result != stripeCardAuthorizationSkipped {
		t.Errorf("off: %+v, want skipped", got)
	}
	if after := fake.requestCount("POST /v1/payment_intents"); after != before {
		t.Fatalf("%d authorizations asked for cards that need none", after-before)
	}
}

// An authorization another pass holds in flight is asked for again under the
// same key until its answer comes back: the waiting pass gets the first
// pass's answer, and the bank sees one hold. With no answer within the
// check's time, nothing is decided.
func TestStripeAuthorizeTrialCardWaitsForTheAnswerInFlight(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	sub := stripeCardAuthorizationTrial(t, fake, "inflight", map[string]string{"plan": "yearly"}, "pass")
	fake.answerAuthorization("pm_inflight", "insufficient_funds")
	settings := defaultStripeTrialCardAuthorizationSettings()
	settings.RetryDelay = time.Millisecond

	// the first pass's authorization stays in flight until the second pass
	// was answered idempotency_key_in_use
	inFlight := make(chan struct{})
	conflicted := make(chan struct{})
	var holdOnce sync.Once
	var conflictOnce sync.Once
	fake.onKeyConflict = func() {
		conflictOnce.Do(func() { close(conflicted) })
	}
	fake.holdAuthorization = func(idempotencyKey string) {
		holdOnce.Do(func() {
			close(inFlight)
			select {
			case <-conflicted:
			case <-time.After(10 * time.Second):
			}
		})
	}
	firstResult := make(chan *stripeCardAuthorization, 1)
	go func() {
		firstResult <- stripeAuthorizeTrialCard(sub, sub.DefaultPaymentMethod, settings)
	}()
	<-inFlight
	second := stripeAuthorizeTrialCard(sub, sub.DefaultPaymentMethod, settings)
	if second.Result != stripeCardAuthorizationDeclined || second.Reason != "insufficient_funds" {
		t.Fatalf("the waiting pass: %+v, want the first pass's decline", second)
	}
	if got := <-firstResult; got.Result != stripeCardAuthorizationDeclined {
		t.Fatalf("the first pass: %+v, want declined", got)
	}
	if forms, _ := fake.authorizations(); len(forms) != 1 {
		t.Fatalf("authorizations %v: the bank sees one", forms)
	}
	if fake.keyConflicts() < 1 {
		t.Fatalf("the second pass never met the first in flight")
	}

	// an authorization that never comes back within the check decides nothing
	stuck := stripeCardAuthorizationTrial(t, fake, "stuck", map[string]string{"plan": "yearly"}, "pass")
	stuckInFlight := make(chan struct{})
	release := make(chan struct{})
	var stuckOnce sync.Once
	fake.holdAuthorization = func(idempotencyKey string) {
		if strings.Contains(idempotencyKey, "pm_stuck") {
			stuckOnce.Do(func() {
				close(stuckInFlight)
				<-release
			})
		}
	}
	stuckDone := make(chan struct{})
	go func() {
		defer close(stuckDone)
		stripeAuthorizeTrialCard(stuck, stuck.DefaultPaymentMethod, settings)
	}()
	defer func() {
		// its answer comes back before the test ends: it releases the hold at
		// this test's fake, not the next one's
		close(release)
		<-stuckDone
	}()
	<-stuckInFlight
	short := defaultStripeTrialCardAuthorizationSettings()
	short.RetryDelay = time.Millisecond
	short.Timeout = 50 * time.Millisecond
	if got := stripeAuthorizeTrialCard(stuck, stuck.DefaultPaymentMethod, short); got.Result != stripeCardAuthorizationBusy {
		t.Fatalf("no answer in time: %+v, want busy", got)
	}
}

// The root cause: a Checkout trial whose card passed its CVC check started
// even when the card's bank would decline it, and its first charge failed at
// the trial's end. Now the bank is asked first: a declined card refuses the
// trial (stamped declined, the card unset and detached, the subscription
// canceled, the report's card_declined), so does a card the bank could not
// judge (stamped unverified), only an approved card starts it, and a dry run
// asks nothing.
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

	// a card the bank could not judge is refused too, stamped unverified
	unjudged := stripeCardAuthorizationTrial(t, fake, "unjudged", checkout, "unavailable")
	fake.answerAuthorization("pm_unjudged", "authentication_required")
	if decision, err := gate(unjudged, false); err != nil || decision != stripeTrialCardRefused {
		t.Fatalf("unjudged card: decision %d, err %v, want refused", decision, err)
	}
	if fake.metadata("sub_unjudged")["card_check"] != "unverified" || fake.status("sub_unjudged") != "canceled" {
		t.Fatalf("unjudged subscription at stripe: %v %s", fake.metadata("sub_unjudged"), fake.status("sub_unjudged"))
	}
	if refusal := stripeCardCheckRefusalError(unjudged.Metadata[stripeMetadataCardCheck]); refusal.Code != "card_declined" || refusal.Message != purchaseCardUnverifiedMessage {
		t.Fatalf("unjudged refusal = %+v", refusal)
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
	if _, detachedNow, canceledNow := fake.writes(); len(detachedNow) != 3 || len(canceledNow) != 3 {
		t.Fatalf("only the declined, unjudged and cvc cards are detached and canceled: %v %v", detachedNow, canceledNow)
	}
}

// A trial subscription of a network on the fake whose payment method is of
// another kind than a card (link, us_bank_account, ...), read back as
// stripe-go reads it.
func stripeCardAuthorizationTrialPaying(t testing.TB, fake *stripeCardCheckFake, name string, metadata map[string]string, paymentMethodType string) *stripe.Subscription {
	t.Helper()
	now := server.NowUtc()
	trialEnd := now.Add(StripeSubscriptionTrialDays * 24 * time.Hour)
	fake.addPaymentMethod("pm_"+name, "cus_"+name, paymentMethodType)
	fake.addSubscription("sub_"+name, "cus_"+name, server.NewId(), "trialing", metadata, "pm_"+name, "in_"+name, now.Add(-time.Minute), trialEnd)
	fake.addInvoice("in_"+name, "sub_"+name, 0, now.Add(-time.Minute), trialEnd)
	params := &stripe.SubscriptionParams{}
	params.AddExpand("default_payment_method")
	sub, err := stripeClient().Subscriptions.Get("sub_"+name, params)
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

// The root cause: a Checkout trial saved with Link started with no check at
// all, since only a card was authorized, and after the check went live Link
// became the way around it: about a quarter of the trials started since were
// Link trials, and four in five of Link trials' first charges failed. Now Link
// is authorized as a card is (payment_method_types link, manual capture, off
// session): a Link its bank declines refuses the trial (stamped declined, the
// payment method unset and detached, the subscription canceled), and only an
// approved Link starts it, its hold released. A bank debit is still not
// asked.
func TestStripeInvoiceTrialCardGateRefusesADeclinedLink(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	now := server.NowUtc()
	notCredited := func() bool { return false }
	checkout := map[string]string{"plan": "yearly"}
	gate := func(sub *stripe.Subscription) (stripeTrialCardDecision, error) {
		t.Helper()
		invoice := &StripeEventInvoiceObject{Id: "in_" + strings.TrimPrefix(sub.ID, "sub_"), Total: 0, BillingReason: stripeInvoiceBillingReasonSubscriptionCreate}
		return stripeInvoiceTrialCardGate(sub, invoice, now, false, notCredited)
	}
	declinedBefore := testutil.ToFloat64(stripeCardAuthorizationsTotal.WithLabelValues(stripeCardCheckFlowCheckout, stripeCardAuthorizationDeclined))

	// the bank behind the Link declines the hold: refused
	declined := stripeCardAuthorizationTrialPaying(t, fake, "link_declined", checkout, "link")
	fake.answerAuthorization("pm_link_declined", "insufficient_funds")
	decision, err := gate(declined)
	if err != nil || decision != stripeTrialCardRefused {
		t.Fatalf("declined link: decision %d, err %v, want refused", decision, err)
	}
	forms, _ := fake.authorizations()
	if len(forms) != 1 {
		t.Fatalf("authorizations = %v, want the link's one", forms)
	}
	for _, want := range []string{
		"amount=100",
		"capture_method=manual",
		"confirm=true",
		"off_session=true",
		"customer=cus_link_declined",
		"payment_method=pm_link_declined",
		"payment_method_types[0]=link",
		"metadata[purpose]=trial_card_check",
	} {
		if !strings.Contains("&"+forms[0]+"&", "&"+want+"&") {
			t.Errorf("authorization %q lacks %s", forms[0], want)
		}
	}
	if fake.metadata("sub_link_declined")["card_check"] != "declined" || fake.status("sub_link_declined") != "canceled" {
		t.Fatalf("declined link at stripe: %v %s", fake.metadata("sub_link_declined"), fake.status("sub_link_declined"))
	}
	if _, detached, _ := fake.writes(); !slices.Equal(detached, []string{"pm_link_declined"}) {
		t.Fatalf("detached %v, want the declined link", detached)
	}
	if got := testutil.ToFloat64(stripeCardAuthorizationsTotal.WithLabelValues(stripeCardCheckFlowCheckout, stripeCardAuthorizationDeclined)) - declinedBefore; got != 1 {
		t.Fatalf("declined authorizations counted %v, want 1", got)
	}

	// an approved Link starts the trial, its hold released
	approved := stripeCardAuthorizationTrialPaying(t, fake, "link_approved", checkout, "link")
	if decision, err := gate(approved); err != nil || decision != stripeTrialCardCredit {
		t.Fatalf("approved link: decision %d, err %v, want credit", decision, err)
	}
	if _, released := fake.authorizations(); !slices.Equal(released, []string{"pi_pm_link_approved_2"}) {
		t.Fatalf("released = %v, want the approved link's hold", released)
	}

	// a bank debit is not asked, and credits as before
	debit := stripeCardAuthorizationTrialPaying(t, fake, "synthetic_debit", checkout, "us_bank_account")
	if decision, err := gate(debit); err != nil || decision != stripeTrialCardCredit {
		t.Fatalf("bank debit: decision %d, err %v, want credit", decision, err)
	}
	if forms, _ := fake.authorizations(); len(forms) != 2 {
		t.Fatalf("authorizations = %v, want the two links only", forms)
	}
}

// A stamped trial is never credited, whatever its sheet says: a sheet
// attached by a pass that raced the refusal is refused and canceled, and one
// whose invoice was credited all the same is revoked. A pending sheet's
// refusal waits for a new card, canceling nothing.
func TestStripeInvoiceTrialCardGateStampWinsOverAttachAndCredit(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	now := server.NowUtc()
	gate := func(sub *stripe.Subscription, credited bool) (stripeTrialCardDecision, error) {
		t.Helper()
		invoice := &StripeEventInvoiceObject{Id: "in_" + strings.TrimPrefix(sub.ID, "sub_"), Total: 0, BillingReason: stripeInvoiceBillingReasonSubscriptionCreate}
		return stripeInvoiceTrialCardGate(sub, invoice, now, false, func() bool { return credited })
	}

	attached := stripeCardAuthorizationTrial(t, fake, "stampattached", map[string]string{"plan": "yearly", "payment_sheet": "attached", "card_check": "declined"}, "pass")
	if decision, err := gate(attached, false); err != nil || decision != stripeTrialCardRefused {
		t.Fatalf("attached and stamped: decision %d, err %v, want refused", decision, err)
	}
	if fake.status("sub_stampattached") != "canceled" {
		t.Fatalf("attached and stamped: %s, want canceled", fake.status("sub_stampattached"))
	}

	credited := stripeCardAuthorizationTrial(t, fake, "stampcredited", map[string]string{"plan": "yearly", "payment_sheet": "attached", "card_check": "unverified"}, "pass")
	if decision, err := gate(credited, true); err != nil || decision != stripeTrialCardRevoked {
		t.Fatalf("credited and stamped: decision %d, err %v, want revoked", decision, err)
	}
	if fake.status("sub_stampcredited") != "canceled" {
		t.Fatalf("credited and stamped: %s, want canceled", fake.status("sub_stampcredited"))
	}

	pending := stripeCardAuthorizationTrial(t, fake, "stamppending", map[string]string{"plan": "yearly", "payment_sheet": "pending", "card_check": "declined"}, "pass")
	if decision, err := gate(pending, false); err != nil || decision != stripeTrialCardRefused {
		t.Fatalf("pending and stamped: decision %d, err %v, want refused", decision, err)
	}
	if fake.status("sub_stamppending") != "trialing" {
		t.Fatalf("pending and stamped: %s, want left for a new card", fake.status("sub_stamppending"))
	}
	if forms, _ := fake.authorizations(); len(forms) != 0 {
		t.Fatalf("a stamped trial was authorized: %v", forms)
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
	sub.Metadata["card_check"] = "unverified"
	if stripeSubscriptionBlocksNewPurchase(sub) || !stripeCardCheckRefused(sub) {
		t.Fatalf("the unverified stamp is not a refusal that frees a new purchase")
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
