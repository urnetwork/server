package controller

// A network's first compute plan on Stripe (DESIGN-COMPUTE §48.6; owner decision 1601): at most one page to pay is open
// for the network, whatever tier it sells and whichever device or member asked for it.
//
//	the same tier, price and member   the page that is open, answered again
//	anything else                     the open page is closed at Stripe first, and a new one opens only once Stripe says
//	                                  that it is closed. Another member's request closes it too: the page names who
//	                                  pays, and only that member changes the plan later
//	a page just paid                  the answer says so (JustPaid) and nothing is sold or changed, whatever tier was
//	                                  asked for: nobody asked to change a plan that they did not know of
//	Stripe does not say               an error, and nothing opens
//
// The whole is one turn of the network's (payment_page_lock.go), beside the core's own lock in Redis, which Redis may
// lose.

import (
	"context"
	"fmt"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
)

// Answers request, which names no plan of the network's on Stripe (see the file header).
func (self *ComputeServerStripe) tierFirst(ctx context.Context, client *stripe.Client, config *ComputeStripeConfig, request *sidecarcontroller.ComputeStripeTierRequest, product *sidecar.ComputeStoreProduct) (answer *sidecarcontroller.ComputeStripeTierAnswer, returnErr error) {
	err := paymentPageAlone(ctx, paymentPageComputePlan, request.NetworkId, func() {
		answer, returnErr = self.tierFirstAlone(ctx, client, config, request, product)
	})
	if err != nil {
		return nil, fmt.Errorf("compute stripe: the network's first plan: %w", err)
	}
	return
}

func (self *ComputeServerStripe) tierFirstAlone(ctx context.Context, client *stripe.Client, config *ComputeStripeConfig, request *sidecarcontroller.ComputeStripeTierRequest, product *sidecar.ComputeStoreProduct) (*sidecarcontroller.ComputeStripeTierAnswer, error) {
	redis, err := self.deps.Env().Redis()
	if err != nil {
		return nil, fmt.Errorf("compute stripe: the tier's last change: %w", err)
	}
	open, held, justPaid, err := self.tierHeld(ctx, client, redis, request.NetworkId)
	if err != nil {
		return nil, err
	}
	pro := (*stripe.Subscription)(nil)
	if held == nil {
		pro, held, err = self.proToMove(ctx, client, request)
		if err != nil {
			return nil, err
		}
	}
	if held == nil && pro == nil {
		return self.tierPage(ctx, client, config, request, open)
	}
	closedPaid, err := self.tierSessionsClose(ctx, client, open)
	if err != nil {
		return nil, err
	}
	if justPaid || closedPaid {
		return &sidecarcontroller.ComputeStripeTierAnswer{JustPaid: true}, nil
	}
	if held != nil {
		return self.tierChange(ctx, client, config, request, held, product)
	}
	return self.updateTier(ctx, client, config, request, pro, computeStripeFromPro, nil, product)
}

// Whether one of pages took the payment for the plan that is to replace subscriptionId, which the ledger has not heard of:
// another page would sell that plan a second time.
func (self *ComputeServerStripe) tierReplacedPaid(ctx context.Context, client *stripe.Client, networkId server.Id, subscriptionId string, pages []*computeStripeTierPage) (bool, error) {
	for _, page := range pages {
		session := page.session
		if session.Status != stripe.CheckoutSessionStatusComplete || session.Subscription == nil || session.Metadata[computeStripeMetadataTierReplaces] != subscriptionId {
			continue
		}
		bought, err := client.V1Subscriptions.Retrieve(ctx, session.Subscription.ID, nil)
		if err != nil {
			return false, fmt.Errorf("compute stripe: the tier's subscription %s: %w", session.Subscription.ID, err)
		}
		if computeStripeTierRuns(bought, networkId) {
			return true, nil
		}
	}
	return false, nil
}

// Closes each page of open before anything is changed or opened in its place, so no page of another device takes a
// second payment. paid says that one was paid before it could be closed: its plan is the network's.
func (self *ComputeServerStripe) tierSessionsClose(ctx context.Context, client *stripe.Client, open []*computeStripeTierPage) (paid bool, returnErr error) {
	for _, page := range open {
		pagePaid, err := computeStripePageClose(ctx, client, page.session.ID)
		if err != nil {
			return false, err
		}
		paid = paid || pagePaid
	}
	return
}

// Closes a Checkout session for good. No error means that nobody can pay it any more: Stripe closed it, now or before,
// or, where paid says so, took its payment first. Stripe refuses to close a page that is over and does not say which it
// is, and an answer can be lost, so what Stripe then holds decides.
func computeStripePageClose(ctx context.Context, client *stripe.Client, sessionId string) (paid bool, returnErr error) {
	session, closeErr := client.V1CheckoutSessions.Expire(ctx, sessionId, nil)
	if closeErr != nil {
		var err error
		session, err = client.V1CheckoutSessions.Retrieve(ctx, sessionId, nil)
		if err != nil {
			return false, fmt.Errorf("compute stripe: close the tier's checkout session %s: %w", sessionId, closeErr)
		}
	}
	switch session.Status {
	case stripe.CheckoutSessionStatusExpired:
		return false, nil
	case stripe.CheckoutSessionStatusComplete:
		return true, nil
	}
	return false, fmt.Errorf("compute stripe: the tier's checkout session %s is %q, not closed: %w", sessionId, session.Status, closeErr)
}
