package controller

// A paid web checkout is credited before the next card purchase, and closes the ones
// left open beside it.
//
// A finished Checkout session is a subscription at Stripe before it is
// anything here: its invoice.paid webhook can be late, and a network that
// bought through web checkout has no stripe_customer row that leads to it. In
// that window a person who still saw Free, or bought again on another device, was
// sold a second card plan beside the one they had just paid for.
//
// So a network's Pro checkouts are remembered for as long as one can be paid,
// and before a new card subscription Stripe is asked about each. One it
// completed is credited there and then, through the client report's own code
// (verifyStripeCheckoutSession), and the purchase meets the plan it gave.
//
// Nothing here refuses a purchase (the owner, 2026-12-22: a payment is never
// blocked). A checkout nobody has paid, or whose payment Stripe is still taking, is
// no plan yet. If it is paid as well, both are credited, one after the other.
//
// Once a card plan is credited, the network's checkouts that nobody finished are
// closed (stripeCloseProCheckouts). The yearly plan has two ways in, its free trial
// and paying at once (skip_trial), so a person who tried the one, went back and paid
// in the other has a page left that would start a second plan.

import (
	"context"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The most of a network's Pro checkouts asked about before a purchase, which is
// also the most card purchases a network starts in an hour, and how long the
// asking may go on before the rest are left out.
const (
	stripeProCheckoutLimit   = 10
	stripeProCheckoutTimeout = 5 * time.Second
)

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

// Calls visit with each of the network's remembered Pro checkouts, within the limit
// and the time above. None when Redis does not answer.
func stripeEachProCheckout(ctx context.Context, networkId server.Id, visit func(checkoutSessionId string)) {
	holds := stripeCardHolds
	var checkoutSessionIds []string
	server.HandleError(func() {
		readCtx, cancel := context.WithTimeout(ctx, holds.settings.RedisTimeout)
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
		visit(checkoutSessionId)
	}
}

// Credits the network's Pro checkouts that are paid and not credited yet. A Redis
// or Stripe error leaves them to their webhooks.
func stripeCreditPaidProCheckouts(clientSession *session.ClientSession) {
	networkId := clientSession.ByJwt.NetworkId
	stripeEachProCheckout(clientSession.Ctx, networkId, func(checkoutSessionId string) {
		result, err := verifyStripeCheckoutSession(checkoutSessionId, clientSession, defaultStripeVerifySettings())
		if err != nil {
			glog.Infof("[stripe]could not read the pro checkout %s of network %s: %s\n", checkoutSessionId, networkId, err)
			return
		}
		if result.Status == VerifyPurchaseStatusCredited {
			glog.Infof("[stripe]the pro checkout %s of network %s was paid and is credited now\n", checkoutSessionId, networkId)
		}
	})
}

// Closes the network's Pro checkouts that were open when a card plan was credited at
// creditTime. One that was finished stays as it is, and so does one made since: the
// customer started it knowing of the plan. A checkout that can't be closed is credited
// if it is paid, as before.
func stripeCloseProCheckouts(ctx context.Context, networkId server.Id, creditTime time.Time) {
	stripeEachProCheckout(ctx, networkId, func(checkoutSessionId string) {
		params := &stripe.CheckoutSessionParams{}
		params.Context = ctx
		checkoutSession, err := stripeClient().CheckoutSessions.Get(checkoutSessionId, params)
		if err != nil {
			glog.Infof("[stripe]could not read the pro checkout %s of network %s: %s\n", checkoutSessionId, networkId, err)
			return
		}
		if checkoutSession.Status != stripe.CheckoutSessionStatusOpen || creditTime.Unix() < checkoutSession.Created {
			return
		}
		if err := stripeCheckoutCyclingExpire(ctx, checkoutSessionId); err != nil {
			glog.Infof("[stripe]could not close the pro checkout %s of network %s: %s\n", checkoutSessionId, networkId, err)
			return
		}
		glog.Infof("[stripe]closed the pro checkout %s of network %s, which bought a card plan in another\n", checkoutSessionId, networkId)
	})
}
