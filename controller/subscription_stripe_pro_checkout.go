package controller

// No second Pro purchase beside a web checkout that is paid and not credited
// yet.
//
// A finished Checkout session is a subscription at Stripe before it is
// anything here: its invoice.paid webhook can be late, and a network that
// bought through web checkout has no stripe_customer row that leads to it. In
// that window stripeNewSubscriptionRefusal found nothing to refuse, so a person
// who still saw Free, or bought again on another device, was billed twice.
//
// So a network's Pro checkouts are remembered for as long as one can be paid,
// and before a new card subscription Stripe is asked about each. One it
// completed is credited there and then, through the client report's own code
// (verifyStripeCheckoutSession), and the purchase is refused.
//
// An open checkout, which nobody has paid, refuses nothing and is left open: two
// tabs that are both paid still make two subscriptions.

import (
	"context"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The most of a network's Pro checkouts asked about before a purchase, which is
// also the most card purchases a network starts in an hour, and how long the
// asking may go on before the rest are left out.
const (
	stripeProCheckoutLimit   = 10
	stripeProCheckoutTimeout = 5 * time.Second
)

// What a new card subscription is refused with while Stripe is still taking the
// payment of the last one.
const stripePaymentProcessingMessage = "A payment for this account is still being processed, so no new payment was made. Try again in a few minutes."

// The origin key of a network's Pro checkouts (stripeCardHoldStore): the
// session ids, each kept for OriginRetention.
func stripeCardOriginProCheckoutsKey(networkId server.Id) string {
	return "pro-checkouts:" + networkId.String()
}

// Remembers a Pro checkout made for the network. Best effort: one that cannot
// be recorded is logged, and is then credited by its webhook alone.
func stripeRecordProCheckout(ctx context.Context, networkId server.Id, checkoutSessionId string) {
	holds := stripeCardHolds
	server.HandleError(func() {
		recordCtx, cancel := context.WithTimeout(ctx, holds.settings.RedisTimeout)
		defer cancel()
		server.Raise(holds.store.addOrigin(
			recordCtx,
			stripeCardOriginProCheckoutsKey(networkId),
			[]string{checkoutSessionId},
			holds.settings.OriginRetention,
		))
	}, func(err error) {
		glog.Warningf("[stripe]the pro checkout %s of network %s could not be recorded: %s\n", checkoutSessionId, networkId, err)
	})
}

// Credits the network's Pro checkouts that are paid and not credited yet, and
// returns what a new subscription beside them is refused with, "" for none. A
// checkout that was already credited refuses nothing here: its recorded renewal
// does, while it runs. A Redis or Stripe error does not block the purchase.
func stripeProCheckoutRefusal(clientSession *session.ClientSession) (refusal string) {
	networkId := clientSession.ByJwt.NetworkId
	holds := stripeCardHolds
	var checkoutSessionIds []string
	server.HandleError(func() {
		readCtx, cancel := context.WithTimeout(clientSession.Ctx, holds.settings.RedisTimeout)
		defer cancel()
		var err error
		checkoutSessionIds, err = holds.store.origin(readCtx, stripeCardOriginProCheckoutsKey(networkId))
		server.Raise(err)
	}, func(err error) {
		glog.Warningf("[stripe]the pro checkouts of network %s could not be read: %s\n", networkId, err)
	})

	startTime := time.Now()
	for i, checkoutSessionId := range checkoutSessionIds {
		if stripeProCheckoutLimit <= i || stripeProCheckoutTimeout <= time.Since(startTime) {
			glog.Infof("[stripe]%d pro checkouts of network %s were not asked about\n", len(checkoutSessionIds)-i, networkId)
			break
		}
		result, err := verifyStripeCheckoutSession(checkoutSessionId, clientSession, defaultStripeVerifySettings())
		if err != nil {
			glog.Infof("[stripe]could not read the pro checkout %s of network %s: %s\n", checkoutSessionId, networkId, err)
			continue
		}
		switch result.Status {
		case VerifyPurchaseStatusCredited:
			glog.Infof("[stripe]the pro checkout %s of network %s was paid and is credited now\n", checkoutSessionId, networkId)
			return stripeAlreadySubscribedMessage
		case VerifyPurchaseStatusPending:
			if !result.checkoutOpen {
				// another of them may be credited
				refusal = stripePaymentProcessingMessage
			}
		}
	}
	return refusal
}
