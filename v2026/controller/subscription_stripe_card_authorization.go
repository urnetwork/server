package controller

// The trial card authorization (owner, 2026-11-30: "Card check + Radar"; and
// 2026-12-05: no Pro trial unless the check actually succeeds).
//
// A Stripe trial (the yearly plan's 14 days, through the payment sheet or
// Checkout) saves its card with a $0 SetupIntent, and nothing is charged until
// the trial ends, off-session, after the customer has left. Stripe checks a
// card with its bank when a SetupIntent saves it, but not always: "The
// SetupIntent verifies that the card information your customer is using is
// valid on the network. However, automatic verification isn't always
// performed" (Stripe, Set up future card payments). Stripe skips the bank's
// check to slow card testing, or to save cost when its model expects the card
// to be valid, and no parameter forces it; a PaymentIntent cannot be $0. Of
// the Stripe trials that ended in November, about half failed their first
// charge.
//
// So before a trial starts, the server asks the bank itself: an authorization
// of Amount on the card, capture_method manual and off_session (the card was
// saved for that use), canceled at once, so the hold is released and nothing
// is ever charged. It runs where the trial card check runs
// (subscription_stripe_card_check.go), after the CVC check passed. Only an
// approval starts the trial:
//
//   - approved: the authorization is canceled and the trial starts.
//   - declined by the bank, or blocked by Radar: the trial is refused like a
//     card whose CVC check failed (stripeRefuseTrialCard), stamped
//     card_check=declined: no Pro, the card is detached so it is never
//     charged, a Checkout trial is canceled, and the purchase report answers
//     card_declined.
//   - the bank could not judge the card (a processing error, "try again
//     later"), or Stripe failed the request (a 5xx): a retryable check, never
//     a pass. The check asks again, up to MaxAttempts authorizations, each
//     under its own idempotency key, since Stripe replays a key's first answer
//     for 24 hours. A card no attempt could judge is refused, stamped
//     card_check=unverified. Before 2026-12-05 such a card started its trial:
//     17 trials on cards answered processing_error in the three days after the
//     check went live, all of whose first charges then failed.
//   - the bank asked for authentication (the customer is not there to give it,
//     and the trial's SetupIntent already asked when the bank wanted it), or
//     Stripe refused the request as invalid: refused, stamped unverified, with
//     no retry, which would get the same answer.
//   - another pass is authorizing the same card now (Stripe answers
//     idempotency_key_in_use while the first request is in flight), Stripe
//     rate limits the request, or no answer comes back: the same
//     authorization is asked again, so this pass gets the first one's answer.
//     When none comes within Timeout, nothing is decided: the pass leaves the
//     trial uncredited and is tried again (a webhook's redelivery, the app's
//     report, the sweep, the reconcile). Before 2026-12-05 such a pass took the
//     card as unverified and started the trial while the first pass refused
//     it: 6 trials were credited in the same second their card was refused.
//
// The first attempt's idempotency key is the subscription's and the card's,
// and each retry's adds its number: every pass that judges the same card
// before the trial is credited (the webhooks, the purchase report, the
// abandoned-sheet sweep, the hourly reconcile) follows the same answers, so
// they all decide alike and the bank sees each hold once. A dry run
// authorizes nothing.
//
// Only a card is authorized (stripeTrialMethodIsCard), and only a card starts a
// trial (owner, 2026-12-22: a free trial needs a card): another kind of payment
// method (Link as its own kind, a bank account, Amazon Pay, Cash App) is refused
// before anything is asked, and its customer is asked whether to subscribe now
// (subscription_stripe_trial_question.go). A card in Link is a card. Until
// 2026-12-17 a trial saved with Link started with no
// check at all, against the owner's rule that only an approval starts a trial:
// after the check went live, Link became the way around it (123 of the 518
// trials running on 2026-12-17 were Link trials, none of them checked), and
// Link trials' first charges failed four times in five (99 of 121 yearly first
// charges in the 30 days to 2026-12-17).
//
// The release cancels the authorization's payment intent, which is not a
// refund: the charge stays uncaptured (captured false) with amount_refunded 0,
// so the charge alone can't tell a released hold from one still held, and the
// payment intent's status can (canceled, or requires_capture). Every approved
// trial card check since the check went live shows it so. No money moved
// either way; should a charge.refunded ever come for a charge never captured,
// the refund handlers leave it alone
// (StripeEventChargeObject.neverCaptured). A declined authorization reaches
// the webhook as charge.failed, which counts toward its owner's card failures
// like any failed card check (subscription_stripe_card_failures.go).
//
// The card networks expect a merchant to verify an account with a $0 request,
// which only the SetupIntent can make; a small authorization released at once
// is the way to be sure the bank answers. Some banks show the hold as pending
// for a few days.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog/v2026"
)

// Subscription metadata: the trial's card was declined by its bank, or blocked
// by Radar, when the server authorized it (beside stripeCardCheckCvcFailed).
const stripeCardCheckDeclined = "declined"

// Subscription metadata: no authorization of the trial's card could be judged
// (beside stripeCardCheckCvcFailed).
const stripeCardCheckUnverified = "unverified"

// What the purchase report answers a trial refused for a declined card with,
// beside PurchaseErrorCodeCardDeclined.
const purchaseCardDeclinedMessage = "Your card was declined when we checked it with your bank, so the free trial didn't start. Try another card."

// What the purchase report answers a trial refused for a card no
// authorization could judge with, beside PurchaseErrorCodeCardDeclined.
const purchaseCardUnverifiedMessage = "We couldn't verify your card with your bank, so the free trial didn't start. Try again in a few minutes, or use another card."

// PaymentIntent metadata: what the authorization is for.
const (
	stripeMetadataPurpose        = "purpose"
	stripePurposeTrialCardCheck  = "trial_card_check"
	stripeMetadataSubscriptionId = "subscription_id"
)

// The authorization's description, which the Stripe dashboard shows.
const stripeTrialCardCheckDescription = "URnetwork Pro free trial card check (released at once, never charged)"

// The cancellation reason of a released authorization.
const stripePaymentIntentCancelAbandoned = "abandoned"

// The results of a trial card authorization (the result label).
const (
	// the bank approved it; the hold was released
	stripeCardAuthorizationPassed = "passed"
	// the bank declined it, or Radar blocked it: the trial is refused
	stripeCardAuthorizationDeclined = "declined"
	// no attempt could judge the card: the trial is refused
	stripeCardAuthorizationUnverified = "unverified"
	// no answer within the check's time, another pass's in flight or none:
	// nothing is decided, and the pass is tried again
	stripeCardAuthorizationBusy = "busy"
	// not a card, or the check is off: nothing to authorize
	stripeCardAuthorizationSkipped = "skipped"
)

// The brand Stripe gives a bank account in Link, which comes as a payment method of
// type card with made-up card details
// (docs.stripe.com/payments/link/link-payment-integrations).
const stripeLinkBankAccountBrand = "link"

// stripeTrialMethodIsCard reports whether the payment method is a card, typed in or
// kept in a wallet: what a trial needs, and what the trial card check authorizes with
// its bank.
func stripeTrialMethodIsCard(paymentMethod *stripe.PaymentMethod) bool {
	return paymentMethod != nil && paymentMethod.Type == stripe.PaymentMethodTypeCard &&
		(paymentMethod.Card == nil || paymentMethod.Card.Brand != stripeLinkBankAccountBrand)
}

var stripeCardAuthorizationResults = []string{
	stripeCardAuthorizationPassed,
	stripeCardAuthorizationDeclined,
	stripeCardAuthorizationUnverified,
	stripeCardAuthorizationBusy,
	stripeCardAuthorizationSkipped,
}

// Trial card authorizations judged, by flow and result. A pass that Stripe
// answers from the idempotency key is counted again.
var stripeCardAuthorizationsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "subscription",
	Name:      "stripe_card_check_authorizations_total",
	Help:      "Stripe trial cards authorized with their bank before the trial starts, by flow (payment_sheet, checkout) and result (passed: approved and released, the trial starts; declined: refused by the bank or Radar, no trial; unverified: no attempt could judge the card, no trial; busy: no answer within the check's time, nothing decided and the pass is tried again; skipped: the check is off)",
}, []string{"flow", "result"})

// Registers the metric, every series from the start so the first of each is
// an increase.
func init() {
	prometheus.MustRegister(stripeCardAuthorizationsTotal)
	for _, flow := range []string{stripeCardCheckFlowPaymentSheet, stripeCardCheckFlowCheckout} {
		for _, result := range stripeCardAuthorizationResults {
			stripeCardAuthorizationsTotal.WithLabelValues(flow, result)
		}
	}
}

// The authorization's tunables.
type stripeTrialCardAuthorizationSettings struct {
	// The amount authorized, in Currency's minor units. 100 (US$1.00): the
	// smallest amount banks commonly show as a card check, and above Stripe's
	// minimum charge (US$0.50). Non-positive turns the check off: nothing is
	// authorized, and a trial starts on its CVC check alone.
	Amount int64
	// The currency of Amount, the currency the trial is charged in.
	Currency string
	// Bounds the authorizations: every attempt and the waits between them.
	// 20 seconds keeps a webhook within Stripe's wait. The release has its own
	// time, ReleaseTimeout.
	Timeout time.Duration
	// The most authorizations one check makes of a card the bank could not
	// judge (a processing error, "try again later") or that Stripe failed (a
	// 5xx). 3 (owner, 2026-12-05: a processing error is a retryable check,
	// never a pass): a passing glitch clears within the check, and a card
	// that keeps answering so is refused. Below 1 is 1.
	MaxAttempts int
	// The wait before the next attempt, before asking again for an
	// authorization another pass holds in flight, and before the release's
	// retry. 2 seconds: a bank's passing error clears in seconds, and the
	// check stays within Timeout.
	RetryDelay time.Duration
	// Bounds the release of an approved authorization: its cancel, the wait
	// before the one retry and the retry. Its own time rather than what is
	// left of Timeout, so an approval that comes back as Timeout runs out is
	// still released. 5 seconds: a cancel answers in well under one, which
	// leaves room for the retry after RetryDelay. It adds to Timeout only when
	// an approval comes back near its end or Stripe is slow to cancel.
	ReleaseTimeout time.Duration
}

// A new instance on every call.
func defaultStripeTrialCardAuthorizationSettings() *stripeTrialCardAuthorizationSettings {
	return &stripeTrialCardAuthorizationSettings{
		Amount:         100,
		Currency:       string(stripe.CurrencyUSD),
		Timeout:        20 * time.Second,
		MaxAttempts:    3,
		RetryDelay:     2 * time.Second,
		ReleaseTimeout: 5 * time.Second,
	}
}

// The settings the card check reads. Replaceable only by tests.
var stripeTrialCardAuthorizationSettingsFunc = defaultStripeTrialCardAuthorizationSettings

// What one trial card authorization found.
type stripeCardAuthorization struct {
	// one of the stripeCardAuthorization* results
	Result string
	// Stripe's decline code, or its error code, for a card that did not pass;
	// "" otherwise
	Reason string
}

// What the check does after one attempt.
type stripeCardAuthorizationNext int

const (
	// the attempt decided the card
	stripeCardAuthorizationNextDone stripeCardAuthorizationNext = iota
	// ask again under the next attempt's key: the bank could not judge the
	// card, or Stripe failed the request and keeps that answer for the key
	stripeCardAuthorizationNextAttempt
	// ask again under the same key: its answer is in flight for another pass,
	// or never came back, or Stripe kept nothing for it (a rate limit)
	stripeCardAuthorizationNextSameKey
)

// The idempotency key of the authorization of a card for a subscription's
// trial, attempt 0 first.
func stripeTrialCardAuthorizationKey(subscriptionId string, paymentMethodId string, attempt int) string {
	if attempt <= 0 {
		return fmt.Sprintf("trial-card-authorization-%s-%s", subscriptionId, paymentMethodId)
	}
	return fmt.Sprintf("trial-card-authorization-%s-%s-retry-%d", subscriptionId, paymentMethodId, attempt)
}

// The idempotency key of the release (the cancel) of a trial card
// authorization's payment intent, attempt 0 first. Stripe replays a key's
// first answer for 24 hours, a server error included, so the retry has its
// own key; a replayed pass's release gets the first release's answer.
func stripeTrialCardReleaseKey(paymentIntentId string, attempt int) string {
	if attempt <= 0 {
		return fmt.Sprintf("trial-card-release-%s", paymentIntentId)
	}
	return fmt.Sprintf("trial-card-release-%s-retry-%d", paymentIntentId, attempt)
}

// errStripeTrialCardBusy is the check that decided nothing: no attempt was
// answered within its time.
var errStripeTrialCardBusy = errors.New("the trial card's authorization was not answered in time")

// stripeTrialCardRefusal judges the card a trial of flow starts on: whether it or
// its account had a free trial before, whether it is a card
// (subscription_stripe_trial_rule.go), then its bank's answer
// (stripeAuthorizeTrialCard). It counts and logs what it found, and answers why the
// trial is refused: "" when the card passed, else the card_check stamp of the refusal
// (stripeCardCheckTrialUsed, stripeCardCheckAccountTrialUsed, stripeCardCheckNoCard,
// stripeCardCheckDeclined, stripeCardCheckUnverified). An error when the check
// decided nothing: the caller credits nothing now and tries again.
func stripeTrialCardRefusal(sub *stripe.Subscription, card *stripe.PaymentMethod, flow string) (string, error) {
	rule := newStripeTrialRule(sub, card, flow)
	if stamp := rule.usedBefore(); stamp != "" {
		return stamp, nil
	}
	if stamp := rule.needsCard(card); stamp != "" {
		return stamp, nil
	}
	authorization := stripeAuthorizeTrialCard(sub, card, stripeTrialCardAuthorizationSettingsFunc())
	stripeCardAuthorizationsTotal.WithLabelValues(flow, authorization.Result).Inc()
	switch authorization.Result {
	case stripeCardAuthorizationDeclined:
		glog.Infof(
			"[stripe]card check: the bank declined the %s trial card of subscription %s for network %s (%s)\n",
			flow, sub.ID, sub.Metadata[stripeMetadataNetworkId], authorization.Reason,
		)
		return stripeCardCheckDeclined, nil
	case stripeCardAuthorizationUnverified:
		glog.Infof(
			"[stripe]card check: no authorization could judge the %s trial card of subscription %s for network %s (%s); no trial\n",
			flow, sub.ID, sub.Metadata[stripeMetadataNetworkId], authorization.Reason,
		)
		return stripeCardCheckUnverified, nil
	case stripeCardAuthorizationBusy:
		glog.Infof(
			"[stripe]card check: the authorization of the %s trial card of subscription %s for network %s was not answered in time (%s); decided later\n",
			flow, sub.ID, sub.Metadata[stripeMetadataNetworkId], authorization.Reason,
		)
		return "", fmt.Errorf("subscription %s: %w (%s)", sub.ID, errStripeTrialCardBusy, authorization.Reason)
	case stripeCardAuthorizationPassed:
		if stamp := rule.claim(); stamp != "" {
			return stamp, nil
		}
	}
	return "", nil
}

// stripeAuthorizeTrialCard authorizes Amount on the card the subscription's
// trial starts on, and releases it at once, asking again while the bank or
// Stripe cannot answer (see the file comment). The card is a payment method of the
// subscription's customer (stripeTrialMethodIsCard).
func stripeAuthorizeTrialCard(
	sub *stripe.Subscription,
	card *stripe.PaymentMethod,
	settings *stripeTrialCardAuthorizationSettings,
) *stripeCardAuthorization {
	if !stripeTrialMethodIsCard(card) {
		return &stripeCardAuthorization{Result: stripeCardAuthorizationSkipped}
	}
	if settings.Amount <= 0 {
		return &stripeCardAuthorization{Result: stripeCardAuthorizationSkipped, Reason: "disabled"}
	}
	customerId := ""
	if sub.Customer != nil {
		customerId = sub.Customer.ID
	}
	if customerId == "" && card.Customer != nil {
		customerId = card.Customer.ID
	}
	if customerId == "" {
		// a saved card is charged through its customer
		return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: "no_customer"}
	}

	ctx, cancel := context.WithTimeout(context.Background(), settings.Timeout)
	defer cancel()

	maxAttempts := max(1, settings.MaxAttempts)
	attempt := 0
	for {
		authorization, next := stripeAuthorizeTrialCardAttempt(ctx, sub, card, customerId, settings, attempt)
		switch next {
		case stripeCardAuthorizationNextDone:
			return authorization
		case stripeCardAuthorizationNextAttempt:
			attempt += 1
			if maxAttempts <= attempt {
				// every attempt left the card unjudged: never a pass
				return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: authorization.Reason}
			}
		}
		select {
		case <-ctx.Done():
			if next == stripeCardAuthorizationNextAttempt {
				return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: authorization.Reason}
			}
			return &stripeCardAuthorization{Result: stripeCardAuthorizationBusy, Reason: authorization.Reason}
		case <-time.After(settings.RetryDelay):
		}
	}
}

// One authorization of the card, under the attempt's idempotency key: what it
// found, and what the check does next.
func stripeAuthorizeTrialCardAttempt(
	ctx context.Context,
	sub *stripe.Subscription,
	card *stripe.PaymentMethod,
	customerId string,
	settings *stripeTrialCardAuthorizationSettings,
	attempt int,
) (*stripeCardAuthorization, stripeCardAuthorizationNext) {
	params := &stripe.PaymentIntentParams{
		Amount:             stripe.Int64(settings.Amount),
		Currency:           stripe.String(settings.Currency),
		Customer:           stripe.String(customerId),
		PaymentMethod:      stripe.String(card.ID),
		PaymentMethodTypes: []*string{stripe.String(string(card.Type))},
		CaptureMethod:      stripe.String(string(stripe.PaymentIntentCaptureMethodManual)),
		Confirm:            stripe.Bool(true),
		OffSession:         stripe.Bool(true),
		Description:        stripe.String(stripeTrialCardCheckDescription),
		Metadata: map[string]string{
			stripeMetadataPurpose:        stripePurposeTrialCardCheck,
			stripeMetadataSubscriptionId: sub.ID,
			stripeMetadataNetworkId:      sub.Metadata[stripeMetadataNetworkId],
		},
	}
	params.Context = ctx
	params.IdempotencyKey = stripe.String(stripeTrialCardAuthorizationKey(sub.ID, card.ID, attempt))
	intent, err := stripeClient().PaymentIntents.New(params)
	if err != nil {
		return stripeCardAuthorizationForError(err)
	}

	switch intent.Status {
	case stripe.PaymentIntentStatusRequiresCapture:
		stripeReleaseTrialCardAuthorization(sub.ID, intent.ID, settings)
		return &stripeCardAuthorization{Result: stripeCardAuthorizationPassed}, stripeCardAuthorizationNextDone
	case stripe.PaymentIntentStatusCanceled:
		// a replay of a pass whose authorization was released since
		return &stripeCardAuthorization{Result: stripeCardAuthorizationPassed}, stripeCardAuthorizationNextDone
	case stripe.PaymentIntentStatusRequiresPaymentMethod:
		// a decline Stripe answered as the intent rather than an error
		reason := ""
		if intent.LastPaymentError != nil {
			reason = stripeDeclineReason(intent.LastPaymentError.Code, intent.LastPaymentError.DeclineCode)
		}
		return stripeCardAuthorizationForDecline(reason)
	default:
		// requires_action (an off-session intent errors instead), processing,
		// or a status this server does not know: release what can be
		// released, and pass nothing
		stripeReleaseTrialCardAuthorization(sub.ID, intent.ID, settings)
		return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: string(intent.Status)}, stripeCardAuthorizationNextDone
	}
}

// The most cancels one release sends: the first and one retry.
const stripeTrialCardReleaseAttempts = 2

// stripeReleaseTrialCardAuthorization cancels the authorization, which
// releases its hold. It runs on its own time (ReleaseTimeout), not what is
// left of the check's, and a cancel that fails is sent once more, under its
// own idempotency key. Best effort: an authorization never captured lapses by
// itself within days, and the card's result stands either way.
func stripeReleaseTrialCardAuthorization(subscriptionId string, paymentIntentId string, settings *stripeTrialCardAuthorizationSettings) {
	ctx, cancel := context.WithTimeout(context.Background(), settings.ReleaseTimeout)
	defer cancel()

	var err error
	for attempt := 0; attempt < stripeTrialCardReleaseAttempts; attempt += 1 {
		if 0 < attempt {
			select {
			case <-ctx.Done():
			case <-time.After(settings.RetryDelay):
			}
			if ctx.Err() != nil {
				break
			}
		}
		params := &stripe.PaymentIntentCancelParams{
			CancellationReason: stripe.String(stripePaymentIntentCancelAbandoned),
		}
		params.Context = ctx
		params.IdempotencyKey = stripe.String(stripeTrialCardReleaseKey(paymentIntentId, attempt))
		if _, err = stripeClient().PaymentIntents.Cancel(paymentIntentId, params); err == nil {
			return
		}
		var stripeErr *stripe.Error
		if errors.As(err, &stripeErr) && stripeErr.Code == stripe.ErrorCodePaymentIntentUnexpectedState {
			// released before (a replayed pass)
			return
		}
	}
	glog.Warningf("[stripe]card check: could not release the authorization %s of subscription %s: %s\n", paymentIntentId, subscriptionId, err)
}

// The decline code of a card error, else its error code.
func stripeDeclineReason(code stripe.ErrorCode, declineCode stripe.DeclineCode) string {
	if declineCode != "" {
		return string(declineCode)
	}
	return string(code)
}

// The decline and error codes that say the bank could not judge the card now,
// rather than that it refuses it: asked again under a new key. Stripe's own
// codes, a fact of its api.
var stripeRetryableDeclineReasons = map[string]bool{
	string(stripe.ErrorCodeProcessingError):        true,
	string(stripe.DeclineCodeTryAgainLater):        true,
	string(stripe.DeclineCodeIssuerNotAvailable):   true,
	string(stripe.DeclineCodeReenterTransaction):   true,
	string(stripe.DeclineCodeDuplicateTransaction): true,
}

// The decline and error codes that say the bank wants the cardholder, who is
// not there for an off-session authorization: unverified, with no retry.
var stripeUnverifiedDeclineReasons = map[string]bool{
	string(stripe.ErrorCodeAuthenticationRequired):       true,
	string(stripe.DeclineCodeApproveWithID):              true,
	string(stripe.DeclineCodeOfflinePINRequired):         true,
	string(stripe.DeclineCodeOnlineOrOfflinePINRequired): true,
}

// The authorization's result for a decline reason, and what the check does
// next.
func stripeCardAuthorizationForDecline(reason string) (*stripeCardAuthorization, stripeCardAuthorizationNext) {
	switch {
	case stripeRetryableDeclineReasons[reason]:
		return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: reason}, stripeCardAuthorizationNextAttempt
	case stripeUnverifiedDeclineReasons[reason]:
		return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: reason}, stripeCardAuthorizationNextDone
	}
	return &stripeCardAuthorization{Result: stripeCardAuthorizationDeclined, Reason: reason}, stripeCardAuthorizationNextDone
}

// The authorization's result for an error from Stripe, and what the check
// does next: a card error by its decline reason; a request in flight for
// another pass, a rate limit or no answer at all, the same key again (Stripe
// keeps no answer for those, or the one it keeps comes back); a server error,
// which Stripe keeps as the key's answer, the next key; any other refusal of
// the request, unverified.
func stripeCardAuthorizationForError(err error) (*stripeCardAuthorization, stripeCardAuthorizationNext) {
	var stripeErr *stripe.Error
	if !errors.As(err, &stripeErr) {
		// the request got no answer: its key may hold one now
		return &stripeCardAuthorization{Result: stripeCardAuthorizationBusy, Reason: "error"}, stripeCardAuthorizationNextSameKey
	}
	reason := stripeDeclineReason(stripeErr.Code, stripeErr.DeclineCode)
	if stripeErr.Type == stripe.ErrorTypeCard {
		return stripeCardAuthorizationForDecline(reason)
	}
	if reason == "" {
		reason = string(stripeErr.Type)
	}
	switch {
	case stripeErr.Code == stripe.ErrorCodeIdempotencyKeyInUse,
		stripeErr.HTTPStatusCode == http.StatusConflict,
		stripeErr.HTTPStatusCode == http.StatusTooManyRequests:
		return &stripeCardAuthorization{Result: stripeCardAuthorizationBusy, Reason: reason}, stripeCardAuthorizationNextSameKey
	case stripeErr.Type == stripe.ErrorTypeAPI, http.StatusInternalServerError <= stripeErr.HTTPStatusCode:
		return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: reason}, stripeCardAuthorizationNextAttempt
	}
	return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: reason}, stripeCardAuthorizationNextDone
}
