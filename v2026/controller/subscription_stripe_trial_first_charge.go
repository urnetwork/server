package controller

// A free trial's first charge declined for good is canceled at once (owner,
// 2026-12-05), instead of being retried by Smart Retries up to 9 times over
// about two weeks.
//
// When a Stripe trial ends, Stripe charges its card off-session. Of the 281
// trial first charges that failed in the week to 2026-12-05, 254 were retried
// after a decline that no retry can turn around (card_not_supported, a lost
// or restricted card, an invalid account), and Radar's CVC rule blocked 239
// retries of cards whose CVC check had failed when they were saved. None of
// them recovered; each retry costs a Radar screening fee and counts as a
// retry on the card networks.
//
// So invoice.payment_failed reads the failed attempt of a trial's first
// charge (stripeTrialFirstChargeEnd): the latest payment intent of the
// invoice, its last payment error, and its latest charge's outcome. Permanent
// is
//
//   - a decline code (or error code) in stripePermanentDeclineReasons;
//   - a Radar block (the charge's outcome type blocked), whatever its rule;
//   - a failed CVC check (incorrect_cvc, or the charge's cvc_check fail).
//
// Then the subscription is canceled at once, with the reason in its
// cancellation comment, which the Stripe dashboard and support's tools show.
// Canceling stops Stripe's collection of the open invoice (its auto_advance
// is turned off), and customer.subscription.deleted follows as for any
// cancel: its webhook ends the trial's window at once
// (subscription_stripe_deleted.go). The failure is recorded in the dunning's ledger
// resolved as permanent_decline: no payment-failed notice is owed, and the
// in-app past-due notice does not show, since there is no subscription left
// to pay. Any other decline (insufficient funds, a generic decline, try again
// later) and a payment that waits on 3D Secure keep the retries and the
// notices as before.
//
// Only the webhook cancels (stripeHandleInvoicePaymentFailed). The hourly
// dunning sweep and the backfill read the same invoices but never cancel: a
// subscription already retrying when this shipped is canceled at its next
// failed retry, whose webhook decides.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stripe/stripe-go/v82"
	"github.com/stripe/stripe-go/v82/subscription"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The decline and error codes that end a trial's first charge for good: the
// card can never pay it (owner, 2026-12-05). Stripe's own codes, a fact of its
// api.
var stripePermanentDeclineReasons = map[string]bool{
	string(stripe.DeclineCodeCardNotSupported):      true,
	string(stripe.DeclineCodeTransactionNotAllowed): true,
	string(stripe.DeclineCodeLostCard):              true,
	string(stripe.DeclineCodeStolenCard):            true,
	string(stripe.DeclineCodePickupCard):            true,
	string(stripe.DeclineCodeRestrictedCard):        true,
	string(stripe.DeclineCodeInvalidAccount):        true,
	string(stripe.DeclineCodeFraudulent):            true,
}

// The reasons beside a decline code that end a trial's first charge (the
// reason label).
const (
	// Radar blocked the charge
	stripePermanentDeclineRadarBlock = "radar_block"
	// the card's CVC check failed
	stripePermanentDeclineCvcFail = "cvc_fail"
)

// The charge outcome type of a Radar block.
const stripeChargeOutcomeBlocked = "blocked"

// Trial first charges canceled for a permanent decline, by reason.
var stripeTrialFirstChargeCancelsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "subscription",
	Name:      "stripe_trial_first_charge_cancels_total",
	Help:      "Stripe trials whose first charge was declined for good and whose subscription was canceled at once instead of retried, by reason (a permanent decline code: card_not_supported, transaction_not_allowed, lost_card, stolen_card, pickup_card, restricted_card, invalid_account, fraudulent; radar_block; cvc_fail)",
}, []string{"reason"})

// Registers the metric, every series from the start so the first cancel is
// an increase.
func init() {
	prometheus.MustRegister(stripeTrialFirstChargeCancelsTotal)
	for reason := range stripePermanentDeclineReasons {
		stripeTrialFirstChargeCancelsTotal.WithLabelValues(reason)
	}
	stripeTrialFirstChargeCancelsTotal.WithLabelValues(stripePermanentDeclineRadarBlock)
	stripeTrialFirstChargeCancelsTotal.WithLabelValues(stripePermanentDeclineCvcFail)
}

// The latest failed attempt to pay an invoice, as its payment intent and that
// intent's latest charge tell it.
type stripeFailedPaymentAttempt struct {
	// the last payment error's code and decline code
	Code        string
	DeclineCode string
	// the latest charge's outcome type (blocked for a Radar block) and reason
	OutcomeType   string
	OutcomeReason string
	// the latest charge's CVC check, else the card's when it was saved
	CvcCheck string
}

// Why the attempt ends the first charge for good, "" when it does not.
func (self *stripeFailedPaymentAttempt) permanentReason() string {
	switch {
	case self.OutcomeType == stripeChargeOutcomeBlocked:
		return stripePermanentDeclineRadarBlock
	case stripePermanentDeclineReasons[self.DeclineCode]:
		return self.DeclineCode
	case stripePermanentDeclineReasons[self.Code]:
		return self.Code
	case self.CvcCheck == string(stripe.PaymentMethodCardChecksCVCCheckFail),
		self.Code == string(stripe.ErrorCodeIncorrectCVC),
		self.DeclineCode == string(stripe.DeclineCodeIncorrectCVC),
		self.Code == string(stripe.ErrorCodeInvalidCVC),
		self.DeclineCode == string(stripe.DeclineCodeInvalidCVC):
		return stripePermanentDeclineCvcFail
	}
	return ""
}

// A payment intent as the invoice's payments carry it, or as read on its own.
type stripeFailedPaymentIntent struct {
	Id               string `json:"id"`
	LastPaymentError *struct {
		Code          string          `json:"code"`
		DeclineCode   string          `json:"decline_code"`
		Charge        json.RawMessage `json:"charge"`
		PaymentMethod *struct {
			Card *struct {
				Checks *struct {
					CvcCheck string `json:"cvc_check"`
				} `json:"checks"`
			} `json:"card"`
		} `json:"payment_method"`
	} `json:"last_payment_error"`
	LatestCharge json.RawMessage `json:"latest_charge"`
}

// A charge's outcome and CVC check.
type stripeFailedPaymentCharge struct {
	Id      string `json:"id"`
	Outcome *struct {
		Type   string `json:"type"`
		Reason string `json:"reason"`
	} `json:"outcome"`
	PaymentMethodDetails *struct {
		Card *struct {
			Checks *struct {
				CvcCheck string `json:"cvc_check"`
			} `json:"checks"`
		} `json:"card"`
	} `json:"payment_method_details"`
}

// stripeReadFailedPaymentAttempt reads the latest failed attempt to pay the
// invoice: its open payment's payment intent (the invoice's payments, pinned
// to the version that lists them, stripePinnedVersionHeader) and that
// intent's latest charge. nil when Stripe refuses the payments or the payment
// intent for good, or names no attempt: the attempt is not judged, and the
// retries go on. A charge Stripe refuses for good leaves the payment error
// alone to judge by. An error when a read failed otherwise; the webhook is
// delivered again.
func stripeReadFailedPaymentAttempt(ctx context.Context, invoiceId string, settings *stripeDunningSettings) (*stripeFailedPaymentAttempt, error) {
	get := func(path string, query url.Values, out any) error {
		readCtx, cancel := context.WithTimeout(ctx, settings.StripeReadTimeout)
		defer cancel()
		target := fmt.Sprintf("%s%s", stripeApiBaseUrl, path)
		if len(query) != 0 {
			target += "?" + query.Encode()
		}
		read, err := server.HttpGetRequireStatusOk[json.RawMessage](
			readCtx,
			target,
			stripePinnedVersionHeader,
			server.ResponseJsonObject[json.RawMessage],
		)
		if err != nil {
			return err
		}
		return json.Unmarshal(read, out)
	}
	refused := func(what string, err error) (*stripeFailedPaymentAttempt, error) {
		if stripeReadRefused(err) {
			glog.Warningf("[stripe]dunning: invoice %s: %s could not be read, so its decline is not judged: %s\n", invoiceId, what, err)
			return nil, nil
		}
		return nil, fmt.Errorf("invoice %s %s: %w", invoiceId, what, err)
	}

	var payments stripeDunningInvoicePaymentList
	query := url.Values{
		"invoice":  []string{invoiceId},
		"limit":    []string{"100"},
		"expand[]": []string{"data.payment.payment_intent"},
	}
	if err := get("/v1/invoice_payments", query, &payments); err != nil {
		if !stripeReadRefused(err) {
			return refused("payments", err)
		}
		// read once more without the expansion
		query.Del("expand[]")
		payments = stripeDunningInvoicePaymentList{}
		if err := get("/v1/invoice_payments", query, &payments); err != nil {
			return refused("payments", err)
		}
	}
	var paymentIntentRaw json.RawMessage
	for _, payment := range payments.Data {
		if payment == nil || payment.Payment == nil || payment.Payment.Type != "payment_intent" {
			continue
		}
		if paymentIntentRaw == nil || payment.Status == "open" {
			paymentIntentRaw = payment.Payment.PaymentIntent
		}
		if payment.Status == "open" {
			break
		}
	}
	if paymentIntentRaw == nil {
		return nil, nil
	}

	var paymentIntent stripeFailedPaymentIntent
	if err := json.Unmarshal(paymentIntentRaw, &paymentIntent); err != nil || paymentIntent.Id == "" {
		// not expanded: read the payment intent itself
		paymentIntentId := stripeIdFromRaw(paymentIntentRaw)
		if paymentIntentId == "" {
			return nil, nil
		}
		paymentIntent = stripeFailedPaymentIntent{}
		if err := get("/v1/payment_intents/"+url.PathEscape(paymentIntentId), nil, &paymentIntent); err != nil {
			return refused("payment intent "+paymentIntentId, err)
		}
	}
	attempt := &stripeFailedPaymentAttempt{}
	chargeRaw := paymentIntent.LatestCharge
	if lastError := paymentIntent.LastPaymentError; lastError != nil {
		attempt.Code = lastError.Code
		attempt.DeclineCode = lastError.DeclineCode
		if card := lastError.PaymentMethod; card != nil && card.Card != nil && card.Card.Checks != nil {
			attempt.CvcCheck = card.Card.Checks.CvcCheck
		}
		if stripeIdFromRaw(chargeRaw) == "" {
			chargeRaw = lastError.Charge
		}
	}

	var charge stripeFailedPaymentCharge
	if err := json.Unmarshal(chargeRaw, &charge); err != nil || charge.Outcome == nil {
		charge = stripeFailedPaymentCharge{}
		if chargeId := stripeIdFromRaw(chargeRaw); chargeId != "" {
			if err := get("/v1/charges/"+url.PathEscape(chargeId), nil, &charge); err != nil {
				if !stripeReadRefused(err) {
					return nil, fmt.Errorf("invoice %s charge %s: %w", invoiceId, chargeId, err)
				}
				// judged on the payment error alone
				glog.Warningf("[stripe]dunning: invoice %s: charge %s could not be read, so a Radar block is not seen: %s\n", invoiceId, chargeId, err)
				charge = stripeFailedPaymentCharge{}
			}
		}
	}
	if charge.Outcome != nil {
		attempt.OutcomeType = charge.Outcome.Type
		attempt.OutcomeReason = charge.Outcome.Reason
	}
	if details := charge.PaymentMethodDetails; details != nil && details.Card != nil && details.Card.Checks != nil && details.Card.Checks.CvcCheck != "" {
		attempt.CvcCheck = details.Card.Checks.CvcCheck
	}
	return attempt, nil
}

// stripeDunningCancelPermanentDecline cancels the subscription whose trial's
// first charge (invoice) was declined for good, and records the failure
// resolved as permanent_decline, with its unsent notices withdrawn. It
// answers the reason, or "" when the decline is not permanent (or not
// readable): the retries and the notices go on as before. An error when
// Stripe or the database failed; the webhook is delivered again, and the
// cancel's idempotency key keeps it one cancel.
func stripeDunningCancelPermanentDecline(
	ctx context.Context,
	invoice *stripeDunningInvoice,
	sub *stripeDunningSubscription,
	failure *model.StripeInvoicePaymentFailure,
	now time.Time,
	settings *stripeDunningSettings,
) (string, error) {
	attempt, err := stripeReadFailedPaymentAttempt(ctx, invoice.Id, settings)
	if err != nil {
		return "", err
	}
	if attempt == nil {
		return "", nil
	}
	reason := attempt.permanentReason()
	if reason == "" {
		return "", nil
	}

	cancelCtx, cancel := context.WithTimeout(ctx, settings.StripeReadTimeout)
	defer cancel()
	stripe.Key = stripeApiToken()
	params := &stripe.SubscriptionCancelParams{
		CancellationDetails: &stripe.SubscriptionCancelCancellationDetailsParams{
			Comment: stripe.String(fmt.Sprintf(
				"URnetwork: the free trial's first charge (invoice %s) was declined for good (%s), so the subscription is canceled instead of retried",
				invoice.Id, stripeFailedPaymentAttemptText(attempt, reason),
			)),
		},
	}
	params.Context = cancelCtx
	params.IdempotencyKey = stripe.String("trial-first-charge-permanent-decline-" + sub.Id)
	if _, err := subscription.Cancel(sub.Id, params); err != nil {
		return "", fmt.Errorf("cancel subscription %s for the permanent decline of invoice %s: %w", sub.Id, invoice.Id, err)
	}

	server.Tx(ctx, func(tx server.PgTx) {
		model.RecordStripeInvoicePaymentFailureInTx(ctx, tx, failure, now)
		model.ResolveStripeInvoicePaymentFailureInTx(ctx, tx, invoice.Id, model.StripeInvoicePaymentFailureResolvePermanentDecline, now)
		stripeWithdrawPaymentFailedNoticesInTx(ctx, tx, invoice.Id, model.StripeInvoicePaymentFailureResolvePermanentDecline, now)
	}, server.TxReadCommitted)

	stripeTrialFirstChargeCancelsTotal.WithLabelValues(reason).Inc()
	glog.Infof(
		"[stripe]dunning: the trial first charge of subscription %s (invoice %s, network %s, attempt %d) was declined for good (%s); the subscription is canceled instead of retried\n",
		sub.Id, invoice.Id, failure.NetworkId, invoice.AttemptCount, stripeFailedPaymentAttemptText(attempt, reason),
	)
	return reason, nil
}

// The reason with what Stripe said about the attempt: Radar's rule or reason
// for a block, the decline code for a failed CVC check.
func stripeFailedPaymentAttemptText(attempt *stripeFailedPaymentAttempt, reason string) string {
	switch reason {
	case stripePermanentDeclineRadarBlock:
		if attempt.OutcomeReason != "" {
			return reason + ": " + attempt.OutcomeReason
		}
	case stripePermanentDeclineCvcFail:
		if code := stripeDeclineReason(stripe.ErrorCode(attempt.Code), stripe.DeclineCode(attempt.DeclineCode)); code != "" {
			return reason + ": " + code
		}
	}
	return reason
}
