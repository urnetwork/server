package controller

// Root-cause tests against the database of the trial abuse and card testing
// defenses (owner, 2026-12-05), through the real webhook and report entry
// points with the fake Stripe of subscription_stripe_card_check_fake_test.go
// and subscription_stripe_payment_failed_db_test.go. Each fails on the code
// before them:
//
//   - a trial card check answered processing_error took the card as
//     unverified and started the trial; now it is asked again, and refused
//     when no attempt judged the card.
//   - a pass that met another pass's authorization in flight took the card as
//     unverified, attached the sheet and credited the trial in the same
//     second the other pass refused the card, and a credited trial whose card
//     was refused kept its window; now the waiting pass gets the first pass's
//     answer, and a refused card's credit ends with the trial.
//   - a Checkout session took card after card; now a Radar block or the third
//     declined card expires it, and its customer, email and network cool down
//     with a clear wait.
//   - a trial's first charge declined for good was retried up to 9 times; now
//     it is canceled at once with why, while a soft decline keeps the
//     retries.
//
// Needs the test database and redis (server.DefaultTestEnv).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Fails unless the report answered the refusal of a card its bank declined or
// no authorization could judge.
func requireStripeTrialAbuseCardDeclined(t testing.TB, name string, result *VerifyStorePurchaseResult, err error) {
	t.Helper()
	if err != nil || result == nil || result.Status != VerifyPurchaseStatusInvalid || result.Error == nil || result.Error.Code != PurchaseErrorCodeCardDeclined {
		t.Fatalf("%s: result = %+v, err %v, want invalid with card_declined", name, result, err)
	}
}

// Fails unless the report answered the wait of a checkout closed for card
// cycling.
func requireStripeTrialAbuseTryLater(t testing.TB, name string, result *VerifyStorePurchaseResult, err error) {
	t.Helper()
	if err != nil || result == nil || result.Status != VerifyPurchaseStatusInvalid || result.Error == nil ||
		result.Error.Code != PurchaseErrorCodeTooManyAttempts || !strings.Contains(result.Error.Message, "try again in") {
		t.Fatalf("%s: result = %+v, err %v, want invalid with too_many_attempts and the wait", name, result, err)
	}
}

// A trial card check that answers processing_error on every attempt starts
// no trial, on the payment sheet or through Checkout: it is asked again under
// new keys, then refused as unverified, and the report answers card_declined.
// A processing error that clears on the retry starts the trial. Before the
// fix the first processing_error started the trial: 17 such trials in three
// days, all on cards whose first charge then failed.
func TestStripeTrialProcessingErrorGrantsNoTrial(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		installStripeTrialAbuseTestSettings(t)
		fake := newStripeCardCheckFake(t)

		// the payment sheet
		sheet := newStripeCardCheckDbNetwork(t, ctx, "abuseprocsheet")
		addStripeCardCheckTrial(fake, sheet, "procsheet", true, "pass")
		fake.answerAuthorization("pm_procsheet", "processing_error")
		deliverStripeCardCheckEvent(t, ctx, "invoice.paid", stripeCardCheckInvoicePaid("in_procsheet", sheet.customerId))
		deliverStripeCardCheckEvent(t, ctx, "setup_intent.succeeded", stripeCardCheckSetupIntent(sheet.customerId, "pm_procsheet"))
		ledgerRows, renewalRows := stripeVerifyDbCounts(t, ctx, sheet.networkId, "in_procsheet")
		if ledgerRows != 0 || renewalRows != 0 || model.IsProNetworkFresh(ctx, sheet.networkId) {
			t.Fatalf("processing_error sheet: ledger %d, renewals %d, pro %t; want no trial", ledgerRows, renewalRows, model.IsProNetworkFresh(ctx, sheet.networkId))
		}
		if metadata := fake.metadata("sub_procsheet"); metadata["card_check"] != "unverified" || metadata["payment_sheet"] != "pending" {
			t.Fatalf("processing_error sheet at stripe: %v", metadata)
		}
		if fake.defaultPaymentMethod("sub_procsheet") != "" {
			t.Fatalf("the unverified card stays the sheet's")
		}
		if forms, released := fake.authorizations(); len(forms) != 3 || len(released) != 0 {
			t.Fatalf("authorizations %d, released %v: want the three attempts, none approved", len(forms), released)
		}
		result, err := VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SubscriptionId: "sub_procsheet"}, sheet.clientSession)
		requireStripeTrialAbuseCardDeclined(t, "processing_error sheet report", result, err)

		// Checkout
		checkout := newStripeCardCheckDbNetwork(t, ctx, "abuseproccheckout")
		addStripeCardCheckTrial(fake, checkout, "proccheckout", false, "pass")
		fake.addCheckout("cs_test_proccheckout", checkout.networkId, "sub_proccheckout", "in_proccheckout", checkout.customerId)
		fake.answerAuthorization("pm_proccheckout", "processing_error")
		deliverStripeCardCheckEvent(t, ctx, "invoice.paid", stripeCardCheckInvoicePaid("in_proccheckout", checkout.customerId))
		ledgerRows, _ = stripeVerifyDbCounts(t, ctx, checkout.networkId, "in_proccheckout")
		if ledgerRows != 0 || model.IsProNetworkFresh(ctx, checkout.networkId) {
			t.Fatalf("processing_error checkout: ledger %d, pro %t; want no trial", ledgerRows, model.IsProNetworkFresh(ctx, checkout.networkId))
		}
		if fake.status("sub_proccheckout") != "canceled" || fake.metadata("sub_proccheckout")["card_check"] != "unverified" {
			t.Fatalf("processing_error checkout at stripe: %s %v", fake.status("sub_proccheckout"), fake.metadata("sub_proccheckout"))
		}
		result, err = VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SessionId: "cs_test_proccheckout"}, checkout.clientSession)
		requireStripeTrialAbuseCardDeclined(t, "processing_error checkout report", result, err)

		// a processing error that clears on the check's retry starts the trial
		cleared := newStripeCardCheckDbNetwork(t, ctx, "abuseproccleared")
		addStripeCardCheckTrial(fake, cleared, "proccleared", true, "pass")
		fake.answerAuthorizations("pm_proccleared", "processing_error", "")
		deliverStripeCardCheckEvent(t, ctx, "invoice.paid", stripeCardCheckInvoicePaid("in_proccleared", cleared.customerId))
		deliverStripeCardCheckEvent(t, ctx, "setup_intent.succeeded", stripeCardCheckSetupIntent(cleared.customerId, "pm_proccleared"))
		ledgerRows, _ = stripeVerifyDbCounts(t, ctx, cleared.networkId, "in_proccleared")
		if ledgerRows != 1 || !model.IsProNetworkFresh(ctx, cleared.networkId) || fake.metadata("sub_proccleared")["payment_sheet"] != "attached" {
			t.Fatalf("a processing error that clears: ledger %d, pro %t, %v; want the trial", ledgerRows, model.IsProNetworkFresh(ctx, cleared.networkId), fake.metadata("sub_proccleared"))
		}
	})
}

// Two passes judge one sheet's card at once: the setup_intent.succeeded
// webhook's authorization is in flight when the app's report asks for the
// same one, and is answered idempotency_key_in_use. Before the fix the report
// took the card as unverified, attached the sheet and credited its trial,
// while the webhook refused the card a moment later: a trial credited on a
// card Radar blocked (6 such trials in three days). Now the report asks again
// until the webhook's answer is in, both refuse, and nothing is credited.
func TestStripeTrialRefusalRacingACreditGrantsNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		installStripeTrialAbuseTestSettings(t)
		fake := newStripeCardCheckFake(t)

		network := newStripeCardCheckDbNetwork(t, ctx, "abuserace")
		addStripeCardCheckTrial(fake, network, "race", true, "pass")
		fake.answerAuthorization("pm_race", "fraudulent")
		// the trial invoice is paid when the subscription is made: held
		deliverStripeCardCheckEvent(t, ctx, "invoice.paid", stripeCardCheckInvoicePaid("in_race", network.customerId))

		// the webhook's authorization stays in flight until the report was
		// answered idempotency_key_in_use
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
		webhookErrs := make(chan error, 1)
		go func() {
			raw, err := json.Marshal(stripeCardCheckSetupIntent(network.customerId, "pm_race"))
			if err != nil {
				webhookErrs <- err
				return
			}
			_, err = StripeWebhook(&StripeWebhookArgs{
				Id:   "evt_" + server.NewId().String(),
				Type: "setup_intent.succeeded",
				Data: &StripeEventData{Object: raw},
			}, session.Testing_CreateClientSession(ctx, nil))
			webhookErrs <- err
		}()
		<-inFlight
		result, reportErr := VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SubscriptionId: "sub_race"}, network.clientSession)
		if err := <-webhookErrs; err != nil {
			t.Fatalf("setup_intent.succeeded: %v", err)
		}
		if fake.keyConflicts() < 1 {
			t.Fatalf("the report never met the webhook's authorization in flight")
		}

		ledgerRows, renewalRows := stripeVerifyDbCounts(t, ctx, network.networkId, "in_race")
		if ledgerRows != 0 || renewalRows != 0 || model.IsProNetworkFresh(ctx, network.networkId) {
			t.Fatalf("a refused card's trial: ledger %d, renewals %d, pro %t; want nothing credited", ledgerRows, renewalRows, model.IsProNetworkFresh(ctx, network.networkId))
		}
		if metadata := fake.metadata("sub_race"); metadata["card_check"] != "declined" || metadata["payment_sheet"] != "pending" {
			t.Fatalf("the raced sheet at stripe: %v, want refused and never attached", metadata)
		}
		if forms, _ := fake.authorizations(); len(forms) != 1 {
			t.Fatalf("authorizations %d: the bank sees one", len(forms))
		}
		requireStripeTrialAbuseCardDeclined(t, "the report that raced the webhook", result, reportErr)
	})
}

// A trial left credited although its card was refused, as 6 trials stood on
// 2026-12-05 (stamped declined on a sheet already attached, its trial
// credited): the next pass over its invoice ends the window and cancels the
// trial, and the report answers the refusal. Before the fix the window ran
// its 15 days.
func TestStripeTrialCreditStampedRefusedEnds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		fake := newStripeCardCheckFake(t)

		network := newStripeCardCheckDbNetwork(t, ctx, "abusestamped")
		now := server.NowUtc()
		trialEnd := now.Add(StripeSubscriptionTrialDays * 24 * time.Hour)
		fake.addCard("pm_stamped", network.customerId, "pass")
		fake.addSubscription("sub_stamped", network.customerId, network.networkId, "trialing", map[string]string{
			"plan":          "yearly",
			"payment_sheet": "attached",
			"card_check":    "declined",
		}, "", "in_stamped", now.Add(-time.Minute), trialEnd)
		fake.addInvoice("in_stamped", "sub_stamped", 0, now.Add(-time.Minute), trialEnd)
		// credited as the racing pass credited it
		if _, err := stripeHandleInvoicePaid(&StripeEventInvoiceObject{Id: "in_stamped"}, session.Testing_CreateClientSession(ctx, nil)); err != nil {
			t.Fatal(err)
		}
		if !model.IsProNetworkFresh(ctx, network.networkId) {
			t.Fatalf("the setup credited no trial")
		}

		// Stripe delivers the invoice again
		deliverStripeCardCheckEvent(t, ctx, "invoice.paid", stripeCardCheckInvoicePaid("in_stamped", network.customerId))
		if model.IsProNetworkFresh(ctx, network.networkId) {
			t.Fatalf("a refused card's credited trial kept Pro")
		}
		if fake.status("sub_stamped") != "canceled" {
			t.Fatalf("a refused card's trial left %s, want canceled", fake.status("sub_stamped"))
		}
		if end := stripeCardCheckWindowEnd(t, ctx, network.networkId, "in_stamped"); end == nil || server.NowUtc().Before(*end) {
			t.Fatalf("the window ends %v, want ended", end)
		}
		result, err := VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SubscriptionId: "sub_stamped"}, network.clientSession)
		requireStripeTrialAbuseCardDeclined(t, "the ended trial's report", result, err)
	})
}

// A card declined in a Checkout session, as charge.failed delivers it: the
// session's Checkout-made customer, the session's payment intent (a payment
// session's), the card by its fingerprint, and the outcome (issuer_declined,
// or blocked for a Radar block).
func deliverStripeCheckoutDecline(t testing.TB, ctx context.Context, fake *stripeCardCheckFake, eventId string, customerId string, paymentIntentId string, card string, outcomeType string, reason string) {
	t.Helper()
	var customer any
	if customerId != "" {
		customer = customerId
	}
	charge := map[string]any{
		"id":             "ch_" + eventId,
		"object":         "charge",
		"status":         "failed",
		"customer":       customer,
		"payment_intent": paymentIntentId,
		"failure_code":   "card_declined",
		"outcome":        map[string]any{"type": outcomeType, "reason": reason},
		"payment_method": "pm_" + card,
		"payment_method_details": map[string]any{
			"type": "card",
			"card": map[string]any{"fingerprint": "fp_" + card},
		},
	}
	fake.addEvent(eventId, "charge.failed", charge)
	raw, err := json.Marshal(charge)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StripeWebhook(&StripeWebhookArgs{
		Id:   eventId,
		Type: "charge.failed",
		Data: &StripeEventData{Object: raw},
	}, session.Testing_CreateClientSession(ctx, nil)); err != nil {
		t.Fatalf("charge.failed %s: %v", eventId, err)
	}
}

// Whether the subject is held now, and for how long.
func stripeTrialAbuseHeld(t testing.TB, ctx context.Context, subject string) time.Duration {
	t.Helper()
	held, remaining, err := stripeCardHolds.store.longestHold(ctx, []string{subject})
	if err != nil {
		t.Fatal(err)
	}
	if held == "" {
		return 0
	}
	return remaining
}

// Cards cycled through one Checkout session (the monthly plan, its customer
// one Checkout made): the first and second declined cards leave it open, the
// same card tried again and a redelivered event count once, and the third
// card expires the session through Stripe. Its customer and the network that
// started it then wait 24 hours: the report answers too_many_attempts with
// the wait, a new purchase of the network is refused so, and another session
// with the same email is closed at its first declined card. Before the fix
// the session took every card until it expired by itself.
func TestStripeCheckoutSessionClosesOnTheThirdDeclinedCard(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newStripeCardCheckFake(t)
		network := newStripeCardCheckDbNetwork(t, ctx, "cyclingthird")
		const sessionId = "cs_test_cyclingthird"
		const customerId = "cus_cyclingthirdcheckout"
		fake.addOpenCheckout(sessionId, "subscription", network.networkId, customerId, "cycler-third@example.com", "")
		// the origin its purchase start records
		if err := stripeCardHolds.store.addOrigin(ctx, stripeCardOriginSessionKey(sessionId), []string{stripeCardHoldNetworkSubject(network.networkId)}, time.Hour); err != nil {
			t.Fatal(err)
		}

		deliverStripeCheckoutDecline(t, ctx, fake, "evt_cyclingthird_1", customerId, "pi_cyclingthird", "one", "issuer_declined", "insufficient_funds")
		// the same card again, and the same event delivered again
		deliverStripeCheckoutDecline(t, ctx, fake, "evt_cyclingthird_1b", customerId, "pi_cyclingthird", "one", "issuer_declined", "insufficient_funds")
		deliverStripeCheckoutDecline(t, ctx, fake, "evt_cyclingthird_1", customerId, "pi_cyclingthird", "one", "issuer_declined", "insufficient_funds")
		deliverStripeCheckoutDecline(t, ctx, fake, "evt_cyclingthird_2", customerId, "pi_cyclingthird", "two", "issuer_declined", "do_not_honor")
		if expired := fake.expired(); len(expired) != 0 {
			t.Fatalf("expired %v after two declined cards, want the session open", expired)
		}
		result, err := VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SessionId: sessionId}, network.clientSession)
		requireVerifyStatus(t, "the open session's report", result, err, VerifyPurchaseStatusPending)

		deliverStripeCheckoutDecline(t, ctx, fake, "evt_cyclingthird_3", customerId, "pi_cyclingthird", "three", "issuer_declined", "generic_decline")
		if expired := fake.expired(); len(expired) != 1 || expired[0] != sessionId {
			t.Fatalf("expired %v after the third declined card, want the session", expired)
		}
		for _, subject := range []string{"session:" + sessionId, "customer:" + customerId, stripeCardHoldNetworkSubject(network.networkId)} {
			if remaining := stripeTrialAbuseHeld(t, ctx, subject); remaining < 23*time.Hour {
				t.Fatalf("%s held for %v, want the day's cool-down", subject, remaining)
			}
		}

		// the app's report says to try again later
		result, err = VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SessionId: sessionId}, network.clientSession)
		requireStripeTrialAbuseTryLater(t, "the closed session's report", result, err)
		// and a new card purchase of the network waits too
		sheet, err := StripePaymentSheet(&StripePaymentSheetArgs{Plan: "monthly"}, network.clientSession)
		if err != nil || sheet == nil || sheet.Error == nil || sheet.Error.Code != PurchaseErrorCodeTooManyAttempts {
			t.Fatalf("a new purchase during the cool-down: %+v, err %v, want too_many_attempts", sheet, err)
		}

		// the same email in another session: closed at its first declined card
		other := newStripeCardCheckDbNetwork(t, ctx, "cyclingthirdother")
		fake.addOpenCheckout("cs_test_cyclingthirdother", "subscription", other.networkId, "cus_cyclingthirdother", " Cycler-Third@Example.com", "")
		deliverStripeCheckoutDecline(t, ctx, fake, "evt_cyclingthird_other", "cus_cyclingthirdother", "pi_cyclingthirdother", "four", "issuer_declined", "insufficient_funds")
		if expired := fake.expired(); len(expired) != 2 || expired[1] != "cs_test_cyclingthirdother" {
			t.Fatalf("expired %v, want the cooling email's session closed at its first declined card", expired)
		}
	})
}

// Stripe answers no event for a while: the card declined then is not counted at
// once, and it counts at the next declined card. Two different cards leave the
// session open, and the third closes it.
func TestStripeCheckoutSessionClosesOnTheThirdDeclinedCardAfterAnOutage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newStripeCardCheckFake(t)
		network := newStripeCardCheckDbNetwork(t, ctx, "cyclingoutage")
		const sessionId, customerId = "cs_test_cyclingoutage", "cus_cyclingoutagecheckout"
		fake.addOpenCheckout(sessionId, "subscription", network.networkId, customerId, "cycler-outage@example.com", "")
		decline := func(eventId string, card string) {
			deliverStripeCheckoutDecline(t, ctx, fake, eventId, customerId, "pi_cyclingoutage", card, "issuer_declined", "insufficient_funds")
		}
		requireOpen := func(name string) {
			t.Helper()
			if expired := fake.expired(); len(expired) != 0 {
				t.Fatalf("%s: expired %v, want the session open", name, expired)
			}
		}

		decline("evt_cyclingoutage_1", "one")
		fake.failRoute("GET /v1/events/evt_*", http.StatusInternalServerError)
		decline("evt_cyclingoutage_2", "two")
		requireOpen("the outage")
		if reads := fake.requestCount("GET /v1/events/evt_cyclingoutage_1"); reads != defaultStripeCheckoutCyclingSettings().CardReadAttempts {
			t.Fatalf("%d reads of the first card's event, want each attempt", reads)
		}
		fake.failRoute("GET /v1/events/evt_*", 0)
		decline("evt_cyclingoutage_1b", "one")
		requireOpen("two different cards after the outage")
		decline("evt_cyclingoutage_3", "three")
		if expired := fake.expired(); len(expired) != 1 || expired[0] != sessionId {
			t.Fatalf("expired %v after the third different card, want the session", expired)
		}
	})
}

// A card Radar blocks in a data pack's Checkout session (a payment session,
// found by its payment intent, with no customer) expires the session at once,
// and its report answers the wait. Before the fix the session took the next
// card.
func TestStripeCheckoutSessionClosesOnARadarBlock(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newStripeCardCheckFake(t)
		network := newStripeCardCheckDbNetwork(t, ctx, "cyclingradar")
		const sessionId = "cs_test_cyclingradar"
		fake.addOpenCheckout(sessionId, "payment", network.networkId, "", "radar-blocked@example.com", "pi_cyclingradar")

		deliverStripeCheckoutDecline(t, ctx, fake, "evt_cyclingradar_1", "", "pi_cyclingradar", "radar", "blocked", "highest_risk_level")
		if expired := fake.expired(); len(expired) != 1 || expired[0] != sessionId {
			t.Fatalf("expired %v after a Radar block, want the session", expired)
		}
		if remaining := stripeTrialAbuseHeld(t, ctx, "session:"+sessionId); remaining < 23*time.Hour {
			t.Fatalf("the session held for %v, want the day's cool-down", remaining)
		}
		result, err := VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SessionId: sessionId}, network.clientSession)
		requireStripeTrialAbuseTryLater(t, "the blocked session's report", result, err)
	})
}

// The payment-failed and trial notices sent so far to email.
func stripeTrialAbuseNotices(ctx context.Context, sender *outboxTestSender, email string) int {
	deliverAccountMessagesAt(ctx, sender, server.NowUtc().Add(time.Minute))
	count := 0
	for _, send := range sender.sent() {
		if send.userAuth != email {
			continue
		}
		switch send.template.Name() {
		case stripePaymentFailedTestTemplateName, (&TrialPaymentFailedTemplate{}).Name():
			count += 1
		}
	}
	return count
}

// A free trial's first charge declined for good, by a permanent decline code,
// a Radar block or a failed CVC check: invoice.payment_failed cancels the
// subscription at once with the reason in its cancellation comment, records
// the failure resolved as permanent_decline, and owes no notice. Before the
// fix Stripe retried it up to 9 times over two weeks.
func TestStripeTrialFirstChargePermanentDeclineCancels(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		sender := newOutboxTestSender()
		for i, c := range []struct {
			code          string
			declineCode   string
			outcomeType   string
			outcomeReason string
			wantReason    string
		}{
			{"card_declined", "lost_card", "issuer_declined", "lost_card", "lost_card"},
			{"card_declined", "card_not_supported", "issuer_declined", "card_not_supported", "card_not_supported"},
			{"card_declined", "transaction_not_allowed", "issuer_declined", "transaction_not_allowed", "transaction_not_allowed"},
			{"card_declined", "restricted_card", "issuer_declined", "restricted_card", "restricted_card"},
			{"card_declined", "fraudulent", "issuer_declined", "fraudulent", "fraudulent"},
			{"card_declined", "", "blocked", "rule", "radar_block"},
			{"incorrect_cvc", "", "issuer_declined", "incorrect_cvc", "cvc_fail"},
		} {
			email := fmt.Sprintf("permanent-decline-%d@synthetic.example", i)
			networkId, clientSession := newStripePaymentFailedTestNetwork(t, ctx, fmt.Sprintf("permanentdecline%d", i), email)
			subscriptionId := fmt.Sprintf("sub_synthetic_permanent_%d", i)
			invoiceId := fmt.Sprintf("in_synthetic_permanent_%d", i)
			customerId := fmt.Sprintf("cus_synthetic_permanent_%d", i)
			trialEnd := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
			next := trialEnd.Add(2 * 24 * time.Hour)
			env.setSubscription(subscriptionId, customerId, &networkId, "past_due")
			env.setTrialEnd(subscriptionId, trialEnd)
			env.setInvoice(invoiceId, subscriptionId, customerId, "open", 1, trialEnd, &next, 4000)
			env.setInvoicePaymentDecline(invoiceId, c.code, c.declineCode, c.outcomeType, c.outcomeReason)

			deliverStripePaymentFailedTestEvent(t, clientSession, invoiceId)

			canceled := false
			for _, cancel := range env.canceled() {
				if cancel.Get("subscription") != subscriptionId {
					continue
				}
				canceled = true
				if comment := cancel.Get("cancellation_details[comment]"); !strings.Contains(comment, c.wantReason) || !strings.Contains(comment, invoiceId) {
					t.Fatalf("%s: the cancellation comment %q does not say why", c.wantReason, comment)
				}
			}
			if !canceled {
				t.Fatalf("%s: the trial's first charge was left to its retries, want the subscription canceled", c.wantReason)
			}
			failure := model.GetStripeInvoicePaymentFailure(ctx, invoiceId)
			if failure == nil || failure.ResolveTime == nil || failure.ResolveReason != "permanent_decline" {
				t.Fatalf("%s: the failure on record %+v, want resolved permanent_decline", c.wantReason, failure)
			}
			if notices := stripeTrialAbuseNotices(ctx, sender, email); notices != 0 {
				t.Fatalf("%s: %d notices for a subscription that is gone, want none", c.wantReason, notices)
			}
		}
	})
}

// A soft decline of a trial's first charge (insufficient funds) keeps today's
// retries: the subscription is not canceled, the failure stays open, and the
// first notice is owed.
func TestStripeTrialFirstChargeSoftDeclineKeepsRetries(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		const email = "soft-decline@synthetic.example"
		networkId, clientSession := newStripePaymentFailedTestNetwork(t, ctx, "softdecline", email)
		trialEnd := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
		next := trialEnd.Add(2 * 24 * time.Hour)
		env.setSubscription("sub_synthetic_soft", "cus_synthetic_soft", &networkId, "past_due")
		env.setTrialEnd("sub_synthetic_soft", trialEnd)
		env.setInvoice("in_synthetic_soft", "sub_synthetic_soft", "cus_synthetic_soft", "open", 1, trialEnd, &next, 4000)
		env.setInvoicePaymentDecline("in_synthetic_soft", "card_declined", "insufficient_funds", "issuer_declined", "insufficient_funds")

		deliverStripePaymentFailedTestEvent(t, clientSession, "in_synthetic_soft")

		if canceled := env.canceled(); len(canceled) != 0 {
			t.Fatalf("a soft decline canceled %v, want the retries kept", canceled)
		}
		failure := model.GetStripeInvoicePaymentFailure(ctx, "in_synthetic_soft")
		if failure == nil || failure.ResolveTime != nil || failure.FirstNoticeTime == nil {
			t.Fatalf("the failure on record %+v, want open with its first notice owed", failure)
		}
		if notices := stripeTrialAbuseNotices(ctx, newOutboxTestSender(), email); notices != 1 {
			t.Fatalf("%d notices, want the first", notices)
		}
	})
}
