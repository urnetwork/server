package controller

// A Team's first plan on Stripe: at most one page to pay is open for the network, whichever device or member asked for
// it (owner decision 1601).
//
//	the same term and seats, in the same kind of page   the page that is open, answered again. The Team pays, so another
//	                                                    member of it is given the same one
//	anything else                                       the open page is closed at Stripe first, and a new one opens only
//	                                                    once Stripe says that it is closed. A page inside ur.io and one
//	                                                    of Stripe's own can't stand for each other
//	a page just paid                                    already_subscribed: nothing is sold, whatever was asked for
//	an open page of another plan of the network's       checkout_unavailable, as before: it isn't the Team's to close
//	Stripe does not say                                 start_failed, and nothing opens
//
// The look and the opening are one turn of the network's (payment_page_lock.go), in startTeamCheckout.

import (
	"context"
	"fmt"

	"github.com/stripe/stripe-go/v85"
	stripeclient "github.com/stripe/stripe-go/v85/client"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The page of the Team's to answer again, nil where a new one may open in the place of previousId, its newest page so
// far, "" for none; or why none may (see the file header). proCredit is the Pro subscription the Team credits, whose own
// page is no reason to refuse.
func stripeTeamOnePage(ctx context.Context, stripeApi *stripeclient.API, customerId string, networkId server.Id, offer *stripeTeamOffer, proCredit string, uiMode string, redirectNever bool) (page *stripe.CheckoutSession, previousId string, refusal *TeamCheckoutError) {
	startFailed := &TeamCheckoutError{Code: PurchaseErrorCodeStartFailed, Message: purchaseStartFailedMessage}
	alreadySubscribed := &TeamCheckoutError{Code: PurchaseErrorCodeAlreadySubscribed, Message: teamCheckoutAlreadySubscribedMessage}
	sessions, err := stripeTeamSessions(ctx, stripeApi, customerId, networkId)
	if err != nil {
		glog.Errorf("[stripe][team]checkout: could not list the pages of network %s: %s\n", networkId, err)
		return nil, "", startFailed
	}
	open := []*stripe.CheckoutSession{}
	for _, session := range sessions {
		if previousId == "" && stripeTeamMarked(session.Metadata) {
			previousId = session.ID
		}
		switch session.Status {
		case stripe.CheckoutSessionStatusExpired:
		case stripe.CheckoutSessionStatusOpen:
			open = append(open, session)
		case stripe.CheckoutSessionStatusComplete:
			if proCredit != "" && session.Subscription != nil && session.Subscription.ID == proCredit {
				continue
			}
			if session.Subscription == nil || !stripeSubscriptionTerminal(string(session.Subscription.Status)) {
				return nil, "", alreadySubscribed
			}
		default:
			glog.Errorf("[stripe][team]checkout: page %s of network %s is %q\n", session.ID, networkId, session.Status)
			return nil, "", startFailed
		}
	}
	for _, session := range open {
		if !stripeTeamMarked(session.Metadata) {
			return nil, "", &TeamCheckoutError{Code: PurchaseErrorCodeCheckoutUnavailable, Message: teamCheckoutOtherPageOpenMessage}
		}
	}
	// a page paid longer ago may be missing its first paid invoice's event
	subscribed, err := stripeTeamSubscribedUnheard(ctx, networkId)
	if err != nil {
		glog.Errorf("[stripe][team]checkout: could not find the subscriptions of network %s: %s\n", networkId, err)
		return nil, "", startFailed
	}
	if subscribed {
		return nil, "", alreadySubscribed
	}
	for _, session := range open {
		if page == nil && stripeTeamSamePage(session, offer, uiMode, redirectNever) {
			page = session
			continue
		}
		paid, err := stripeTeamPageClose(ctx, stripeApi, session.ID)
		if err != nil {
			glog.Errorf("[stripe][team]checkout: page %s of network %s may still be open: %s\n", session.ID, networkId, err)
			return nil, "", startFailed
		}
		if paid {
			return nil, "", alreadySubscribed
		}
	}
	return page, previousId, nil
}

// The network's subscription pages, the newest first: those of the time a page stays open, whichever customer Stripe made
// them for, and all that were customerId's, the network's customer.
func stripeTeamSessions(ctx context.Context, stripeApi *stripeclient.API, customerId string, networkId server.Id) ([]*stripe.CheckoutSession, error) {
	sessionIds := map[string]bool{}
	list := func(params *stripe.CheckoutSessionListParams) ([]*stripe.CheckoutSession, error) {
		params.Context = ctx
		params.AddExpand("data.subscription")
		listed := []*stripe.CheckoutSession{}
		iterator := stripeApi.CheckoutSessions.List(params)
		for iterator.Next() {
			session := iterator.CheckoutSession()
			if session.Mode == stripe.CheckoutSessionModeSubscription && session.ClientReferenceID == networkId.String() {
				listed = append(listed, session)
			}
		}
		return listed, iterator.Err()
	}
	own, err := list(&stripe.CheckoutSessionListParams{Customer: stripe.String(customerId)})
	if err != nil {
		return nil, err
	}
	sessions, err := list(&stripe.CheckoutSessionListParams{CreatedRange: &stripe.RangeQueryParams{
		GreaterThanOrEqual: teamCheckoutNow().Add(-teamCheckoutSettingsFunc().SessionTimeout).Unix(),
	}})
	if err != nil {
		return nil, err
	}
	for _, session := range sessions {
		sessionIds[session.ID] = true
	}
	for _, session := range own {
		if !sessionIds[session.ID] {
			sessions = append(sessions, session)
		}
	}
	return sessions, nil
}

// Whether Stripe bills a Team subscription for the network that nothing here has heard of. The search's index can lag,
// so each it finds is read again by its id.
func stripeTeamSubscribedUnheard(ctx context.Context, networkId server.Id) (bool, error) {
	found, err := stripeSearchNetworkSubscriptions(ctx, networkId)
	if err != nil {
		return false, err
	}
	for _, candidate := range found {
		if !stripeTeamMarked(candidate.Metadata) || stripeSubscriptionTerminal(candidate.Status) {
			continue
		}
		subscription, err := stripeDunningFetchSubscription(ctx, candidate.Id, stripeDunningSettingsFunc())
		if err != nil {
			return false, err
		}
		if !stripeTeamMarked(subscription.Metadata) || subscription.Metadata[stripeMetadataNetworkId] != networkId.String() {
			return false, fmt.Errorf("subscription %s does not name the network's team", candidate.Id)
		}
		if !stripeSubscriptionTerminal(subscription.Status) {
			return true, nil
		}
	}
	return false, nil
}

// Whether an open page sells the offer, in the kind of page that was asked for.
func stripeTeamSamePage(session *stripe.CheckoutSession, offer *stripeTeamOffer, uiMode string, redirectNever bool) bool {
	return !stripeTeamSessionOtherOffer(session, offer) && stripeCheckoutSessionUiMode(session) == uiMode &&
		(session.RedirectOnCompletion == stripe.CheckoutSessionRedirectOnCompletionNever) == redirectNever
}

// Closes an open page for good. No error means that nobody can pay it any more: Stripe closed it, now or before, or,
// where paid says so, took its payment first. Stripe refuses to close a page that is over and does not say which it is,
// and an answer can be lost, so what Stripe then holds decides.
func stripeTeamPageClose(ctx context.Context, stripeApi *stripeclient.API, sessionId string) (paid bool, returnErr error) {
	expire := &stripe.CheckoutSessionExpireParams{}
	expire.Context = ctx
	session, closeErr := stripeApi.CheckoutSessions.Expire(sessionId, expire)
	if closeErr != nil {
		read := &stripe.CheckoutSessionParams{}
		read.Context = ctx
		var err error
		session, err = stripeApi.CheckoutSessions.Get(sessionId, read)
		if err != nil {
			return false, closeErr
		}
	}
	switch session.Status {
	case stripe.CheckoutSessionStatusExpired:
		return false, nil
	case stripe.CheckoutSessionStatusComplete:
		return true, nil
	}
	return false, fmt.Errorf("the page is %q, not closed: %w", session.Status, closeErr)
}
