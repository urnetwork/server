package controller

// The D-QUOTA-18 seam (storage-grace-pass; DESIGN.md §20.7; QD-1680): why a network's paid tier ended, as its market
// says, which the downgrade grace pass maps to the grace's kind (model.DowngradeGraceSettings.ChosenEndReasons, by
// default {customer_cancel}: a fall is a chosen downgrade only on the customer's own cancellation, every other end a
// lapse). The reason is read from the newest supporter or team renewal's market:
//
//	Stripe     cancel_at_period_end, or cancellation_details.reason cancellation_requested: customer_cancel;
//	           payment_failed; payment_disputed; one whose card payment went back: payment_reversed, whoever canceled
//	           it then, the server itself included (owner decisions 1603 and 1627)
//	App Store  expirationIntent 1 customer_cancel, 2 billing_retry_exhausted, 3 price_increase_declined,
//	           4 product_unavailable, 5 unknown
//	Play       canceledStateContext's userInitiatedCancellation customer_cancel, systemInitiatedCancellation
//	           billing_retry_exhausted, developerInitiatedCancellation developer_cancel, replacementCancellation unknown
//	one-time   a payment that never renews (USDC, the coins, gifts, codes): one_time_ended
//
// A market that has not said, or cannot be asked, answers unknown, which the pass reads again until its KindReadMax,
// then takes as a lapse.

import (
	"context"
	"errors"
	"strings"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// D-QUOTA-18's end reasons.
type MarketEndReason string

const (
	MarketEndReasonCustomerCancel        MarketEndReason = model.DowngradeGraceEndReasonCustomerCancel
	MarketEndReasonPaymentFailed         MarketEndReason = model.DowngradeGraceEndReasonPaymentFailed
	MarketEndReasonPaymentDisputed       MarketEndReason = "payment_disputed"
	MarketEndReasonPaymentReversed       MarketEndReason = "payment_reversed"
	MarketEndReasonBillingRetryExhausted MarketEndReason = model.DowngradeGraceEndReasonBillingRetryExhausted
	MarketEndReasonPriceIncreaseDeclined MarketEndReason = "price_increase_declined"
	MarketEndReasonOneTimeEnded          MarketEndReason = "one_time_ended"
	MarketEndReasonProductUnavailable    MarketEndReason = "product_unavailable"
	MarketEndReasonDeveloperCancel       MarketEndReason = "developer_cancel"
	MarketEndReasonUnknown               MarketEndReason = model.DowngradeGraceEndReasonUnknown
)

// Stripe's reason: the customer's cancel at the period's end, or a cancel someone asked for, is the customer's; Stripe's
// own cancels name the payment.
func stripeMarketEndReason(cancelAtPeriodEnd bool, cancellationReason string) MarketEndReason {
	switch cancellationReason {
	case stripeCancellationReasonRequested:
		return MarketEndReasonCustomerCancel
	case stripeCancellationReasonPaymentFailed:
		return MarketEndReasonPaymentFailed
	case "payment_disputed":
		return MarketEndReasonPaymentDisputed
	}
	if cancelAtPeriodEnd {
		return MarketEndReasonCustomerCancel
	}
	return MarketEndReasonUnknown
}

// The App Store's expirationIntent.
func appleMarketEndReason(expirationIntent int) MarketEndReason {
	switch expirationIntent {
	case 1:
		return MarketEndReasonCustomerCancel
	case 2:
		return MarketEndReasonBillingRetryExhausted
	case 3:
		return MarketEndReasonPriceIncreaseDeclined
	case 4:
		return MarketEndReasonProductUnavailable
	default:
		return MarketEndReasonUnknown
	}
}

// Play's canceledStateContext.
func playMarketEndReason(context *PlayCanceledStateContext) MarketEndReason {
	switch {
	case context == nil:
		return MarketEndReasonUnknown
	case context.UserInitiatedCancellation != nil:
		return MarketEndReasonCustomerCancel
	case context.SystemInitiatedCancellation != nil:
		return MarketEndReasonBillingRetryExhausted
	case context.DeveloperInitiatedCancellation != nil:
		return MarketEndReasonDeveloperCancel
	default:
		return MarketEndReasonUnknown
	}
}

// The markets whose payments buy one window and never renew.
func marketIsOneTime(market string) bool {
	switch market {
	case model.SubscriptionMarketStripe, model.SubscriptionMarketApple, model.SubscriptionMarketGoogle, model.SubscriptionMarketGamma:
		return false
	case "", model.SubscriptionMarketManual:
		// a grant by hand says nothing of why it ended
		return false
	default:
		return true
	}
}

// The store lookups ReadNetworkFallEndReason asks. Replaceable by tests.
var downgradeGraceStoreLookups = &subscriptionStoreLookups

// Why the network's paid tier ended, as its newest renewal's market says. unknown where the market has not said; an
// error where it could not be asked.
func ReadNetworkFallEndReason(ctx context.Context, networkId server.Id) (MarketEndReason, error) {
	return readRenewalEndReason(ctx, networkId, model.GetNetworkFallSubscriptionRenewal(ctx, networkId))
}

// Why the plan of one of the network's renewals ended, as its market says.
func readRenewalEndReason(ctx context.Context, networkId server.Id, renewal *model.ActiveSubscriptionRenewal) (MarketEndReason, error) {
	if renewal == nil {
		return MarketEndReasonUnknown, nil
	}
	market := strings.ToLower(strings.TrimSpace(string(renewal.Market)))
	if marketIsOneTime(market) {
		return MarketEndReasonOneTimeEnded, nil
	}
	switch market {
	case model.SubscriptionMarketStripe, model.SubscriptionMarketApple, model.SubscriptionMarketGoogle:
	default:
		return MarketEndReasonUnknown, nil
	}
	stripeCustomerId := ""
	if market == model.SubscriptionMarketStripe {
		if model.CardPaymentTakenBack(ctx, networkId, renewal.TransactionId) {
			// the refund ended the plan, and the cancellation that Stripe names came with it
			return MarketEndReasonPaymentReversed, nil
		}
		stripeCustomerId = model.GetStripeCustomerIdForNetwork(ctx, networkId)
	}
	state, err := lookupSubscriptionStoreState(ctx, market, renewal, stripeCustomerId, downgradeGraceStoreLookups)
	if err != nil {
		return MarketEndReasonUnknown, err
	}
	if state == nil {
		return MarketEndReasonUnknown, errors.New("the store did not answer")
	}
	if state.EndReason == "" {
		return MarketEndReasonUnknown, nil
	}
	if market == model.SubscriptionMarketStripe && state.EndReason == MarketEndReasonCustomerCancel &&
		model.StripeSubscriptionCanceledForReversal(ctx, state.StoreSubscriptionId) {
		return MarketEndReasonPaymentReversed, nil
	}
	return state.EndReason, nil
}

// ReadNetworkFallEndReason as the grace pass's dependency (model.DowngradeGraceDeps.ReadEndReason).
func ReadNetworkFallEndReasonString(ctx context.Context, networkId server.Id) (string, error) {
	reason, err := ReadNetworkFallEndReason(ctx, networkId)
	return string(reason), err
}
