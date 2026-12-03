package controller

// The trial card authorization (owner, 2026-11-30: "Card check + Radar").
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
// (subscription_stripe_card_check.go), after the CVC check passed:
//
//   - approved: the authorization is canceled and the trial starts as before.
//   - declined by the bank, or blocked by Radar: the trial is refused like a
//     card whose CVC check failed (stripeRefuseTrialCard), stamped
//     card_check=declined: no Pro, the card is detached so it is never
//     charged, a Checkout trial is canceled, and the purchase report answers
//     card_declined.
//   - anything else is unverified, and the trial starts as before: the bank
//     asks for authentication (the customer is not there to give it, and the
//     trial's SetupIntent already asked when the bank wanted it), a processing
//     error or a "try again later", Stripe unreachable or refusing the
//     request. A check that cannot judge a card never refuses it.
//
// The authorization's idempotency key is the subscription's and the card's:
// every pass that judges the same card before the trial is credited (the
// webhooks, the purchase report, the abandoned-sheet sweep, the hourly
// reconcile) gets Stripe's first answer for 24 hours, and the bank sees one
// hold. A dry run authorizes nothing. Only a card payment method is
// authorized; another kind (Link) is skipped as before.
//
// A released authorization reaches the webhook as charge.refunded on a charge
// that was never captured: no money moved, so the refund handlers leave it
// alone (stripeChargeNeverCaptured). A declined one reaches it as
// charge.failed, which counts toward its owner's card failures like any failed
// card check (subscription_stripe_card_failures.go).
//
// The card networks expect a merchant to verify an account with a $0 request,
// which only the SetupIntent can make; a small authorization released at once
// is the way to be sure the bank answers. Some banks show the hold as pending
// for a few days.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stripe/stripe-go/v82"
	"github.com/stripe/stripe-go/v82/paymentintent"

	"github.com/urnetwork/glog/v2026"
)

// Subscription metadata: the trial's card was declined by its bank when the
// server authorized it (beside stripeCardCheckCvcFailed).
const stripeCardCheckDeclined = "declined"

// What the purchase report answers a trial refused for a declined card with,
// beside PurchaseErrorCodeCardDeclined.
const purchaseCardDeclinedMessage = "Your card was declined when we checked it with your bank, so the free trial didn't start. Try another card."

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
	// it could not judge the card: the trial starts as before
	stripeCardAuthorizationUnverified = "unverified"
	// not a card (Link): nothing to authorize
	stripeCardAuthorizationSkipped = "skipped"
)

var stripeCardAuthorizationResults = []string{
	stripeCardAuthorizationPassed,
	stripeCardAuthorizationDeclined,
	stripeCardAuthorizationUnverified,
	stripeCardAuthorizationSkipped,
}

// Trial card authorizations judged, by flow and result. A pass that Stripe
// answers from the idempotency key is counted again.
var stripeCardAuthorizationsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "subscription",
	Name:      "stripe_card_check_authorizations_total",
	Help:      "Stripe trial cards authorized with their bank before the trial starts, by flow (payment_sheet, checkout) and result (passed: approved and released; declined: refused, no trial; unverified: could not judge, the trial starts; skipped: not a card)",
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
	// minimum charge (US$0.50). Non-positive authorizes nothing: every card
	// is unverified.
	Amount int64
	// The currency of Amount, the currency the trial is charged in.
	Currency string
	// Bounds the authorization and its release together.
	Timeout time.Duration
}

// A new instance on every call.
func defaultStripeTrialCardAuthorizationSettings() *stripeTrialCardAuthorizationSettings {
	return &stripeTrialCardAuthorizationSettings{
		Amount:   100,
		Currency: string(stripe.CurrencyUSD),
		Timeout:  20 * time.Second,
	}
}

// The settings the card check reads. Replaceable only by tests.
var stripeTrialCardAuthorizationSettingsFunc = defaultStripeTrialCardAuthorizationSettings

// What one trial card authorization found.
type stripeCardAuthorization struct {
	// one of the stripeCardAuthorization* results
	Result string
	// Stripe's decline code, or its error code, for a declined or unverified
	// card; "" otherwise
	Reason string
}

// The idempotency key of the authorization of a card for a subscription's
// trial.
func stripeTrialCardAuthorizationKey(subscriptionId string, paymentMethodId string) string {
	return fmt.Sprintf("trial-card-authorization-%s-%s", subscriptionId, paymentMethodId)
}

// stripeTrialCardDeclined authorizes the card a trial of flow starts on
// (stripeAuthorizeTrialCard), counts and logs what the bank answered, and
// reports whether it declined: only then is the trial refused. stripe.Key
// must be set.
func stripeTrialCardDeclined(sub *stripe.Subscription, card *stripe.PaymentMethod, flow string) bool {
	authorization := stripeAuthorizeTrialCard(sub, card, stripeTrialCardAuthorizationSettingsFunc())
	stripeCardAuthorizationsTotal.WithLabelValues(flow, authorization.Result).Inc()
	switch authorization.Result {
	case stripeCardAuthorizationDeclined:
		glog.Infof(
			"[stripe]card check: the bank declined the %s trial card of subscription %s for network %s (%s)\n",
			flow, sub.ID, sub.Metadata[stripeMetadataNetworkId], authorization.Reason,
		)
		return true
	case stripeCardAuthorizationUnverified:
		glog.Infof(
			"[stripe]card check: the %s trial card of subscription %s for network %s could not be authorized (%s); the trial starts\n",
			flow, sub.ID, sub.Metadata[stripeMetadataNetworkId], authorization.Reason,
		)
	}
	return false
}

// stripeAuthorizeTrialCard authorizes Amount on the card the subscription's
// trial starts on, and releases it at once (see the file comment). The card
// is a card payment method of the subscription's customer. stripe.Key must be
// set.
func stripeAuthorizeTrialCard(
	sub *stripe.Subscription,
	card *stripe.PaymentMethod,
	settings *stripeTrialCardAuthorizationSettings,
) *stripeCardAuthorization {
	if card == nil || card.Type != stripe.PaymentMethodTypeCard {
		return &stripeCardAuthorization{Result: stripeCardAuthorizationSkipped}
	}
	if settings.Amount <= 0 {
		return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: "disabled"}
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

	params := &stripe.PaymentIntentParams{
		Amount:             stripe.Int64(settings.Amount),
		Currency:           stripe.String(settings.Currency),
		Customer:           stripe.String(customerId),
		PaymentMethod:      stripe.String(card.ID),
		PaymentMethodTypes: []*string{stripe.String(string(stripe.PaymentMethodTypeCard))},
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
	params.IdempotencyKey = stripe.String(stripeTrialCardAuthorizationKey(sub.ID, card.ID))
	intent, err := paymentintent.New(params)
	if err != nil {
		return stripeCardAuthorizationForError(err)
	}

	switch intent.Status {
	case stripe.PaymentIntentStatusRequiresCapture:
		stripeReleaseTrialCardAuthorization(ctx, sub.ID, intent.ID)
		return &stripeCardAuthorization{Result: stripeCardAuthorizationPassed}
	case stripe.PaymentIntentStatusCanceled:
		// a replay of a pass whose authorization was released since
		return &stripeCardAuthorization{Result: stripeCardAuthorizationPassed}
	case stripe.PaymentIntentStatusRequiresPaymentMethod:
		// a decline Stripe answered as the intent rather than an error
		reason := ""
		if intent.LastPaymentError != nil {
			reason = stripeDeclineReason(intent.LastPaymentError.Code, intent.LastPaymentError.DeclineCode)
		}
		if stripeDeclineUnverified(reason) {
			return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: reason}
		}
		return &stripeCardAuthorization{Result: stripeCardAuthorizationDeclined, Reason: reason}
	default:
		// requires_action (an off-session intent errors instead), processing,
		// or a status this server does not know: release what can be
		// released, and judge nothing
		stripeReleaseTrialCardAuthorization(ctx, sub.ID, intent.ID)
		return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: string(intent.Status)}
	}
}

// stripeReleaseTrialCardAuthorization cancels the authorization, which
// releases its hold. Best effort: an authorization never captured lapses by
// itself within days, and the card's result stands either way.
func stripeReleaseTrialCardAuthorization(ctx context.Context, subscriptionId string, paymentIntentId string) {
	params := &stripe.PaymentIntentCancelParams{
		CancellationReason: stripe.String(stripePaymentIntentCancelAbandoned),
	}
	params.Context = ctx
	if _, err := paymentintent.Cancel(paymentIntentId, params); err != nil {
		var stripeErr *stripe.Error
		if errors.As(err, &stripeErr) && stripeErr.Code == stripe.ErrorCodePaymentIntentUnexpectedState {
			// released before (a replayed pass)
			return
		}
		glog.Warningf("[stripe]card check: could not release the authorization %s of subscription %s: %s\n", paymentIntentId, subscriptionId, err)
	}
}

// The decline code of a card error, else its error code.
func stripeDeclineReason(code stripe.ErrorCode, declineCode stripe.DeclineCode) string {
	if declineCode != "" {
		return string(declineCode)
	}
	return string(code)
}

// The decline and error codes that say the bank could not judge the card now,
// rather than that it refuses it: the trial starts as before.
var stripeUnverifiedDeclineReasons = map[string]bool{
	string(stripe.ErrorCodeAuthenticationRequired):       true,
	string(stripe.ErrorCodeProcessingError):              true,
	string(stripe.DeclineCodeTryAgainLater):              true,
	string(stripe.DeclineCodeIssuerNotAvailable):         true,
	string(stripe.DeclineCodeReenterTransaction):         true,
	string(stripe.DeclineCodeApproveWithID):              true,
	string(stripe.DeclineCodeDuplicateTransaction):       true,
	string(stripe.DeclineCodeOfflinePINRequired):         true,
	string(stripe.DeclineCodeOnlineOrOfflinePINRequired): true,
}

// Whether a decline reason says the card could not be judged now.
func stripeDeclineUnverified(reason string) bool {
	return stripeUnverifiedDeclineReasons[reason]
}

// The authorization's result for an error from Stripe: a card error declines
// unless its reason is one the bank gives when it cannot judge the card; any
// other error (Stripe unreachable, a request it refused, a rate limit) is
// unverified.
func stripeCardAuthorizationForError(err error) *stripeCardAuthorization {
	var stripeErr *stripe.Error
	if !errors.As(err, &stripeErr) {
		return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: "error"}
	}
	reason := stripeDeclineReason(stripeErr.Code, stripeErr.DeclineCode)
	if stripeErr.Type != stripe.ErrorTypeCard {
		if reason == "" {
			reason = string(stripeErr.Type)
		}
		return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: reason}
	}
	if stripeDeclineUnverified(reason) {
		return &stripeCardAuthorization{Result: stripeCardAuthorizationUnverified, Reason: reason}
	}
	return &stripeCardAuthorization{Result: stripeCardAuthorizationDeclined, Reason: reason}
}
