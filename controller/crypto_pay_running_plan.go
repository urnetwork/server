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
//   - a plan canceled for the end of its period
//   - a plan whose renewal failed and is being retried: the payment failed
//     notice offers to pay with crypto (PaymentPastDue)
//   - a plan its store has no subscription for
//   - a plan paid with Gamma whose automatic renewal is off
//   - a coin plan, a gift year, a manual grant, an agent's x402 month
//
// A free trial may buy too, canceled or not (owner, 2026-12-22): the coin plan
// starts at its payment, since a trial pays for no day.
//
// A payment that arrives anyway, for an amount given out before the other plan
// began, is credited. Its term starts where the Pro the network has paid for
// ends (model.PaidProCoverEndInTx), so no day is paid for twice.

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The message of a refusal, whoever sold the plan that renews. A canceled plan
// runs to the end of its period.
const oneTimePlanRenewsMessage = "Your Pro plan renews by itself, so no new payment was made. To pay with crypto instead, cancel that plan first, then try again. You keep Pro until its current period ends."

// oneTimePlanRefused is why a plan paid once is not sold now: the error code and
// message of the answer.
type oneTimePlanRefused struct {
	Code    string
	Message string
}

// oneTimePlanRefusal is why the network can't buy a plan paid once now, or nil
// when it may: another paid plan of it renews (already_subscribed), or the store
// of its paid plan can't be asked, so nothing says it renews (start_failed). A
// store that can't be asked about a trial, or about a network no window covers,
// stops nothing.
func oneTimePlanRefusal(ctx context.Context, networkId server.Id) *oneTimePlanRefused {
	renews := &oneTimePlanRefused{Code: PurchaseErrorCodeAlreadySubscribed, Message: oneTimePlanRenewsMessage}
	stripePays := false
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
			storeRenews, err := appStorePlanRenews(ctx, renewal)
			if err != nil {
				glog.Infof("[cryptopay]could not read whether the %s plan of network %s renews: %v\n", renewal.Market, networkId, err)
				unknown = unknown || 0 < renewal.NetRevenue
			} else if storeRenews {
				return renews
			}
		case model.SubscriptionMarketStripe:
			stripePays = 0 < renewal.NetRevenue
		case model.SubscriptionMarketGamma:
			if gammaAccountRenews(model.GetGammaAccount(ctx, networkId)) {
				return renews
			}
		}
	}
	stripeRenews, unanswered := stripePlanRenews(ctx, networkId)
	if stripeRenews {
		return renews
	}
	if unknown || stripePays && unanswered {
		return &oneTimePlanRefused{Code: PurchaseErrorCodeStartFailed, Message: purchaseStartFailedMessage}
	}
	return nil
}

// Whether the App Store or Google Play subscription of a running window renews,
// from the store. A free trial doesn't count, and an App Store transaction Apple
// doesn't know renews nothing.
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
	if state.Retrying || state.Trial != nil {
		return false, nil
	}
	return state.AutoRenew == nil || *state.AutoRenew, nil
}

// Whether a paid Stripe subscription of the network renews: one of its
// customer's, which covers a payment made before its webhook landed, or the one
// behind its last Stripe window, since a web checkout makes a customer of its
// own. Asks Stripe only when the network has either. unanswered: a read failed,
// so none found doesn't mean none renews.
func stripePlanRenews(ctx context.Context, networkId server.Id) (renews bool, unanswered bool) {
	if paymentPastDueForNetwork(ctx, networkId, stripeDunningNow(), stripeDunningSettingsFunc()) != nil {
		// the payment failed notice offers to pay with crypto
		return false, false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, subscriptionStoreLookupTimeout)
	defer cancel()

	if customerId := model.GetStripeCustomerIdForNetwork(ctx, networkId); customerId != "" {
		subs, err := stripeListCustomerSubscriptions(lookupCtx, customerId)
		if err != nil {
			glog.Infof("[cryptopay]could not list the Stripe subscriptions of network %s: %s\n", networkId, err)
			unanswered = true
		}
		if slices.ContainsFunc(subs, stripeSubscriptionRenews) {
			return true, false
		}
	}
	renewal := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeSupporter, model.SubscriptionMarketStripe)
	if renewal != nil && renewal.TransactionId != "" {
		sub, err := stripeSubscriptionFromInvoice(lookupCtx, renewal.TransactionId)
		if stripeInvoiceBillsNoSubscription(err) {
			// paid once, or gone at Stripe: nothing to charge again
			return false, unanswered
		}
		if err != nil {
			glog.Infof("[cryptopay]could not read the last Stripe window's subscription of network %s: %s\n", networkId, err)
			return false, true
		}
		if stripeSubscriptionRenews(sub) {
			return true, false
		}
	}
	return false, unanswered
}

// Whether the error of stripeSubscriptionFromInvoice is Stripe's answer that no
// subscription stands behind the invoice, and not a failed read.
func stripeInvoiceBillsNoSubscription(err error) bool {
	var statusErr *server.HttpStatusError
	return errors.Is(err, errStripeInvoiceNoSubscription) ||
		errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound
}

// Whether Stripe charges the paid subscription again at the end of its period:
// live, not canceled for that end, not failing, and not a free trial.
func stripeSubscriptionRenews(sub *stripeCustomerSubscription) bool {
	if sub.Status != "active" || sub.CancelAtPeriodEnd {
		return false
	}
	// canceled for a date, within the period already paid for
	periodEnd := sub.periodEnd()
	return sub.CancelAt == 0 || periodEnd == nil || periodEnd.Unix() < sub.CancelAt
}
