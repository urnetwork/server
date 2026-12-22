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
//   - a plan paid with Gamma whose automatic renewal is off
//   - a coin plan, a gift year, a manual grant, an agent's x402 month
//
// A payment that arrives anyway, for an amount given out before the other plan
// began, is credited. Its term starts where the Pro the network has paid for
// ends (model.PaidProCoverEndInTx), so no day is paid for twice.

import (
	"context"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// shown when a card, App Store or Google Play plan renews
const oneTimePlanRenewsMessage = "Your Pro plan already renews by itself, so no new payment was made. To pay with crypto instead, turn its renewal off, then try again."

// shown when the only thing in the way is the plan paid with Gamma
const oneTimePlanGammaRenewsMessage = "Your Pro plan paid with Gamma renews from your Gamma deposit, so no new payment was made. To pay another way instead, turn its renewal off with POST /pay/gamma/settings and auto_renew false (see " + gammaManageUrl + "), then try again."

// oneTimePlanRefusal is the message a plan paid once is refused with while
// another plan of the network renews, or "" when it may be bought. A store that
// can't be asked counts as renewing while its window covers the network, and as
// nothing otherwise.
func oneTimePlanRefusal(ctx context.Context, networkId server.Id) string {
	stripeCovers := false
	gammaRenews := false
	seen := map[model.SubscriptionMarket]bool{}
	for _, renewal := range model.GetActiveSubscriptionRenewals(ctx, networkId, model.SubscriptionTypeSupporter) {
		if seen[renewal.Market] {
			// a store's window that ends last comes first
			continue
		}
		seen[renewal.Market] = true
		switch renewal.Market {
		case model.SubscriptionMarketApple, model.SubscriptionMarketGoogle:
			if appStorePlanRenews(ctx, networkId, renewal) {
				return oneTimePlanRenewsMessage
			}
		case model.SubscriptionMarketStripe:
			stripeCovers = true
		case model.SubscriptionMarketGamma:
			gammaRenews = gammaAccountRenews(model.GetGammaAccount(ctx, networkId))
		}
	}
	if stripePlanRenews(ctx, networkId, stripeCovers) {
		return oneTimePlanRenewsMessage
	}
	if gammaRenews {
		return oneTimePlanGammaRenewsMessage
	}
	return ""
}

// Whether the App Store or Google Play subscription of a running window renews,
// from the store. True when the store can't say.
func appStorePlanRenews(ctx context.Context, networkId server.Id, renewal *model.ActiveSubscriptionRenewal) bool {
	state, err := lookupSubscriptionStoreState(ctx, renewal.Market, renewal, "", &subscriptionStoreLookups)
	if err != nil || state == nil {
		glog.Infof("[cryptopay]could not read whether the %s plan of network %s renews: %v\n", renewal.Market, networkId, err)
		return true
	}
	if state.Retrying {
		return false
	}
	return state.AutoRenew == nil || *state.AutoRenew
}

// Whether a Stripe subscription of the network renews: one of its customer's,
// which covers a payment made before its webhook landed, or the one behind its
// last Stripe window, since a web checkout makes a customer of its own. Asks
// Stripe only when the network has either. covers: a Stripe window covers the
// network now, so a Stripe that can't say counts as renewing.
func stripePlanRenews(ctx context.Context, networkId server.Id, covers bool) bool {
	if paymentPastDueForNetwork(ctx, networkId, stripeDunningNow(), stripeDunningSettingsFunc()) != nil {
		// the payment failed notice offers to pay with crypto
		return false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, subscriptionStoreLookupTimeout)
	defer cancel()

	answered := false
	unanswered := false
	if customerId := model.GetStripeCustomerIdForNetwork(ctx, networkId); customerId != "" {
		subs, err := stripeListCustomerSubscriptions(lookupCtx, customerId)
		if err != nil {
			glog.Infof("[cryptopay]could not list the Stripe subscriptions of network %s: %s\n", networkId, err)
			unanswered = true
		} else {
			answered = true
		}
		for _, sub := range subs {
			if stripeSubscriptionRenews(sub) {
				return true
			}
		}
	}
	renewal := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeSupporter, model.SubscriptionMarketStripe)
	if renewal != nil && renewal.TransactionId != "" {
		sub, err := stripeSubscriptionFromInvoice(lookupCtx, renewal.TransactionId)
		if err != nil {
			glog.Infof("[cryptopay]could not read the last Stripe window's subscription of network %s: %s\n", networkId, err)
			unanswered = true
		} else if stripeSubscriptionRenews(sub) {
			return true
		} else {
			answered = true
		}
	}
	return covers && (unanswered || !answered)
}

// Whether Stripe charges the subscription again at the end of its period: live,
// not canceled for that end, and not failing. A payment sheet the customer
// left, or one whose card was refused, never charges
// (stripeSubscriptionBlocksNewPurchase).
func stripeSubscriptionRenews(sub *stripeCustomerSubscription) bool {
	switch sub.Status {
	case "active", "trialing":
	default:
		return false
	}
	if sub.CancelAtPeriodEnd {
		return false
	}
	if sub.Metadata[stripeMetadataPaymentSheet] == stripePaymentSheetPending &&
		(stripeIdFromRaw(sub.DefaultPaymentMethod) == "" || stripeCardCheckRefusedStamp(sub.Metadata[stripeMetadataCardCheck])) {
		return false
	}
	return true
}
