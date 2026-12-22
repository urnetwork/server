package controller

// A plan paid once with a coin, beside a plan that renews.
//
// A coin plan bought while a card, App Store, Google Play or Gamma plan renews
// was paid for twice: both ran over the same days. So a coin plan is refused
// while another plan renews (oneTimePlanRefusal), before an address or an
// amount is given out: a new invoice (CreateCryptoPaymentIntent), the older
// USDC quote (CreateSolanaPaymentIntent) and a new quote of an invoice
// (CryptoPaymentRequote). The card checkout answers the same way
// (stripeNewSubscriptionRefusal), with the same code.
//
// It asks whether the plan RENEWS, not whether one runs. Nothing charges the
// network again, and a coin plan is allowed, beside:
//
//   - a plan or a free trial canceled for the end of its period
//   - a plan whose renewal failed and is being retried: the payment failed
//     notice offers to pay with crypto (PaymentPastDue)
//   - a plan its store has no subscription for
//   - a plan paid with Gamma whose automatic renewal is off
//   - a coin plan, a gift year, a manual grant, an agent's x402 month
//
// A free trial that isn't canceled renews: its first charge comes when it ends
// (oneTimePlanTrialRenews).
//
// A payment that arrives anyway, for an amount given out before the other plan
// began, is credited. Its term starts where the Pro the network has paid for
// ends (model.PaidProCoverEndInTx), so no day is paid for twice.

import (
	"context"
	"errors"
	"net/http"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The messages of a refusal, by the plan that renews: each says where to cancel
// it. A canceled plan runs to the end of its period.
const (
	oneTimePlanCardRenewsMessage       = "Your Pro plan renews by itself on your card, so no new payment was made. To pay with crypto instead, cancel that plan first, then try again. You keep Pro until its current period ends."
	oneTimePlanCardTrialMessage        = "Your free trial becomes a paid plan by itself when it ends, so no new payment was made. To pay with crypto instead, cancel the trial first, then try again."
	oneTimePlanAppStoreRenewsMessage   = "Your Pro plan from the App Store renews by itself, so no new payment was made. To pay with crypto instead, cancel it in your App Store subscriptions first, then try again. You keep Pro until its current period ends."
	oneTimePlanGooglePlayRenewsMessage = "Your Pro plan from Google Play renews by itself, so no new payment was made. To pay with crypto instead, cancel it in your Google Play subscriptions first, then try again. You keep Pro until its current period ends."
)

// shown when the store of a running plan can't be asked: the plan may be
// canceled already, so it doesn't say that it renews
const oneTimePlanUnknownMessage = "We couldn't check whether your Pro plan renews by itself, so no new payment was made. Please try again in a few minutes."

// shown when the only thing in the way is the plan paid with Gamma
const oneTimePlanGammaRenewsMessage = "Your Pro plan paid with Gamma renews from your Gamma deposit, so no new payment was made. To pay another way instead, turn its renewal off with POST /pay/gamma/settings and auto_renew false (see " + gammaManageUrl + "), then try again."

// oneTimePlanTrialRenews is whether a free trial that isn't canceled stops a
// plan paid once, in every store: the store charges for the plan when the trial
// ends, for days the other plan pays for too. This is the one place that
// decides it.
const oneTimePlanTrialRenews = true

// oneTimePlanRefused is why a plan paid once is not sold now: the error code and
// message of the answer.
type oneTimePlanRefused struct {
	Code    string
	Message string
}

func oneTimePlanRenews(message string) *oneTimePlanRefused {
	return &oneTimePlanRefused{Code: PurchaseErrorCodeAlreadySubscribed, Message: message}
}

// oneTimePlanRefusal is why the network can't buy a plan paid once now, or nil
// when it may: another plan of it renews (already_subscribed), or the store of
// its running plan can't be asked (start_failed). A store that can't be asked
// about a network no window covers stops nothing.
func oneTimePlanRefusal(ctx context.Context, networkId server.Id) *oneTimePlanRefused {
	stripeCovers := false
	gammaRenews := false
	unknown := false
	seen := map[model.SubscriptionMarket]bool{}
	for _, renewal := range model.GetActiveSubscriptionRenewals(ctx, networkId, model.SubscriptionTypeSupporter) {
		if seen[renewal.Market] {
			// a store's window that ends last comes first
			continue
		}
		seen[renewal.Market] = true
		switch renewal.Market {
		case model.SubscriptionMarketApple, model.SubscriptionMarketGoogle:
			renews, err := appStorePlanRenews(ctx, renewal)
			if err != nil {
				glog.Infof("[cryptopay]could not read whether the %s plan of network %s renews: %v\n", renewal.Market, networkId, err)
				unknown = true
			} else if renews && renewal.Market == model.SubscriptionMarketApple {
				return oneTimePlanRenews(oneTimePlanAppStoreRenewsMessage)
			} else if renews {
				return oneTimePlanRenews(oneTimePlanGooglePlayRenewsMessage)
			}
		case model.SubscriptionMarketStripe:
			stripeCovers = true
		case model.SubscriptionMarketGamma:
			gammaRenews = gammaAccountRenews(model.GetGammaAccount(ctx, networkId))
		}
	}
	sub, unanswered := stripeRenewingSubscription(ctx, networkId)
	if sub != nil && sub.Status == "trialing" {
		return oneTimePlanRenews(oneTimePlanCardTrialMessage)
	} else if sub != nil {
		return oneTimePlanRenews(oneTimePlanCardRenewsMessage)
	}
	if gammaRenews {
		return oneTimePlanRenews(oneTimePlanGammaRenewsMessage)
	}
	if unknown || stripeCovers && unanswered {
		return &oneTimePlanRefused{Code: PurchaseErrorCodeStartFailed, Message: oneTimePlanUnknownMessage}
	}
	return nil
}

// Whether the App Store or Google Play subscription of a running window renews,
// from the store. An App Store transaction Apple doesn't know renews nothing.
func appStorePlanRenews(ctx context.Context, renewal *model.ActiveSubscriptionRenewal) (bool, error) {
	state, err := lookupSubscriptionStoreState(ctx, renewal.Market, renewal, "", &subscriptionStoreLookups)
	if renewal.Market == model.SubscriptionMarketApple && appleTransactionIdNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if state == nil {
		return false, errors.New("the store named no state")
	}
	if state.Retrying || state.Trial != nil && !oneTimePlanTrialRenews {
		return false, nil
	}
	return state.AutoRenew == nil || *state.AutoRenew, nil
}

// The Stripe subscription of the network that renews, nil for none: one of its
// customer's, which covers a payment made before its webhook landed, or the one
// behind its last Stripe window, since a web checkout makes a customer of its
// own. Asks Stripe only when the network has either. unanswered: a read failed,
// so none found doesn't mean none renews.
func stripeRenewingSubscription(ctx context.Context, networkId server.Id) (renewing *stripeCustomerSubscription, unanswered bool) {
	if paymentPastDueForNetwork(ctx, networkId, stripeDunningNow(), stripeDunningSettingsFunc()) != nil {
		// the payment failed notice offers to pay with crypto
		return nil, false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, subscriptionStoreLookupTimeout)
	defer cancel()

	if customerId := model.GetStripeCustomerIdForNetwork(ctx, networkId); customerId != "" {
		subs, err := stripeListCustomerSubscriptions(lookupCtx, customerId)
		if err != nil {
			glog.Infof("[cryptopay]could not list the Stripe subscriptions of network %s: %s\n", networkId, err)
			unanswered = true
		}
		for _, sub := range subs {
			if stripeSubscriptionRenews(sub) {
				return sub, false
			}
		}
	}
	renewal := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeSupporter, model.SubscriptionMarketStripe)
	if renewal != nil && renewal.TransactionId != "" {
		sub, err := stripeSubscriptionFromInvoice(lookupCtx, renewal.TransactionId)
		if stripeInvoiceBillsNoSubscription(err) {
			// paid once, or gone at Stripe: nothing to charge again
			return nil, unanswered
		}
		if err != nil {
			glog.Infof("[cryptopay]could not read the last Stripe window's subscription of network %s: %s\n", networkId, err)
			return nil, true
		}
		if stripeSubscriptionRenews(sub) {
			return sub, false
		}
	}
	return nil, unanswered
}

// Whether the error of stripeSubscriptionFromInvoice is Stripe's answer that no
// subscription stands behind the invoice, and not a failed read.
func stripeInvoiceBillsNoSubscription(err error) bool {
	var statusErr *server.HttpStatusError
	return errors.Is(err, errStripeInvoiceNoSubscription) ||
		errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound
}

// Whether Stripe charges the subscription again at the end of its period: live,
// not canceled for that end, and not failing. A payment sheet the customer
// left, or one whose card was refused, never charges
// (stripeSubscriptionBlocksNewPurchase).
func stripeSubscriptionRenews(sub *stripeCustomerSubscription) bool {
	switch sub.Status {
	case "active":
	case "trialing":
		if !oneTimePlanTrialRenews {
			return false
		}
	default:
		return false
	}
	if sub.CancelAtPeriodEnd {
		return false
	}
	if periodEnd := sub.periodEnd(); sub.CancelAt != 0 && periodEnd != nil && sub.CancelAt <= periodEnd.Unix() {
		// canceled for a date, within the period already paid for
		return false
	}
	if sub.Metadata[stripeMetadataPaymentSheet] == stripePaymentSheetPending &&
		(stripeIdFromRaw(sub.DefaultPaymentMethod) == "" || stripeCardCheckRefusedStamp(sub.Metadata[stripeMetadataCardCheck])) {
		return false
	}
	return true
}
