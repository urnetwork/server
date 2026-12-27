package controller

// What Stripe holds of a compute tier before this server has recorded it (DESIGN-COMPUTE §48.6): the tier a network was
// moved to from Pro, or bought at a Checkout, whose answer was lost and whose webhook has not come. Asked again then,
// nothing here names a subscription, and a new Checkout would be a second payment of one plan. So a request that
// replaces no subscription first asks Stripe, in this order:
//
//	the last Checkout     the network's session as recorded when it was opened (sidecar/model's ComputeTierSession), read
//	                      by its id: paid, its subscription; open, answered again or closed before anything takes its
//	                      place. The record goes with its Redis, and a page left open is still paid an hour later, so
//	                      with none recorded the sessions are those Stripe lists for the network's customers over the
//	                      time a record is kept
//	the last change       the subscription the network's last change names (ComputeTierAttempt), read by its id
//	a search              every subscription whose metadata names the network, each read again by its id, since the index
//	                      a search reads can lag a change by a minute. The two records above cover that minute, and the
//	                      search covers what they no longer hold. One the index still gives as the network's Pro, moved
//	                      within that minute, is the tier too (proToMove)
//
// A subscription counts as the network's tier while it is active, in a trial or in its billing retry; one cancelled or
// never paid is none.

import (
	"context"
	"fmt"

	"github.com/stripe/stripe-go/v85"

	operator "github.com/urnetwork/operator-core"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// A network's Checkout of a tier: what was recorded of it, or its session says, and the session as Stripe holds it.
type computeStripeTierPage struct {
	record  *sidecarmodel.ComputeTierSession
	session *stripe.CheckoutSession
}

// Whether subscription is a compute tier of networkId that runs.
func computeStripeTierRuns(subscription *stripe.Subscription, networkId server.Id) bool {
	if subscription == nil || subscription.ID == "" || !computeStripeMarked(subscription.Metadata) ||
		subscription.Metadata[computeStripeMetadataRenewal] != computeStripeRenewTier ||
		subscription.Metadata[computeStripeMetadataNetwork] != networkId.String() {
		return false
	}
	switch subscription.Status {
	case stripe.SubscriptionStatusActive, stripe.SubscriptionStatusTrialing, stripe.SubscriptionStatusPastDue, stripe.SubscriptionStatusUnpaid:
		return true
	}
	return false
}

// networkId's Checkout sessions of a tier, whatever became of them: the one recorded, or, with none recorded, those of
// its customers at Stripe over the time a record is kept (see the file header).
func (self *ComputeServerStripe) tierSessions(ctx context.Context, client *stripe.Client, redis operator.Redis, networkId server.Id) ([]*computeStripeTierPage, error) {
	record, err := sidecarmodel.ComputeTierSessionGet(ctx, redis, networkId)
	if err != nil {
		return nil, err
	}
	if record != nil {
		session, err := client.V1CheckoutSessions.Retrieve(ctx, record.SessionId, nil)
		if computeStripeGone(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("compute stripe: the tier's checkout session %s: %w", record.SessionId, err)
		}
		return []*computeStripeTierPage{{record: record, session: session}}, nil
	}
	now, err := self.now()
	if err != nil {
		return nil, err
	}
	since := now.Add(-self.settings.CheckoutExpireTime - self.settings.TierChangeRepeatTime).Unix()
	sessions := []*computeStripeTierPage{}
	search := &stripe.CustomerSearchParams{}
	search.Query = fmt.Sprintf("metadata['%s']:'%s'", computeStripeMetadataNetwork, networkId)
	for customer, err := range client.V1Customers.Search(ctx, search).All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("compute stripe: the network's customers: %w", err)
		}
		if customer.Metadata[computeStripeMetadataNetwork] != networkId.String() || customer.Deleted {
			continue
		}
		list := &stripe.CheckoutSessionListParams{
			Customer: stripe.String(customer.ID), CreatedRange: &stripe.RangeQueryParams{GreaterThanOrEqual: since},
		}
		for session, err := range client.V1CheckoutSessions.List(ctx, list).All(ctx) {
			if err != nil {
				return nil, fmt.Errorf("compute stripe: the checkout sessions of %s: %w", customer.ID, err)
			}
			memberId, err := server.ParseId(session.Metadata[computeStripeMetadataMember])
			if err != nil || !computeStripeMarked(session.Metadata) || session.Metadata[computeStripeMetadataRenewal] != computeStripeRenewTier ||
				session.Metadata[computeStripeMetadataNetwork] != networkId.String() {
				continue
			}
			sessions = append(sessions, &computeStripeTierPage{session: session, record: &sidecarmodel.ComputeTierSession{
				SessionId: session.ID, MemberId: memberId, Tier: session.Metadata[computeStripeMetadataTier],
				PriceNanoUsd: session.AmountSubtotal * computeStripeNanoUsdPerCent,
			}})
		}
	}
	return sessions, nil
}

// networkId's Checkout sessions of a tier still open, and its tier's subscription as Stripe holds it now, nil for none
// (see the file header). justPaid says that the subscription was bought at one of those sessions.
func (self *ComputeServerStripe) tierHeld(ctx context.Context, client *stripe.Client, redis operator.Redis, networkId server.Id) (open []*computeStripeTierPage, held *stripe.Subscription, justPaid bool, returnErr error) {
	// the subscription subscriptionId names, nil where it is no tier of the network that runs
	read := func(subscriptionId string) (*stripe.Subscription, error) {
		subscription, err := client.V1Subscriptions.Retrieve(ctx, subscriptionId, nil)
		if computeStripeGone(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("compute stripe: the tier's subscription %s: %w", subscriptionId, err)
		}
		if !computeStripeTierRuns(subscription, networkId) {
			return nil, nil
		}
		return subscription, nil
	}
	sessions, err := self.tierSessions(ctx, client, redis, networkId)
	if err != nil {
		return nil, nil, false, err
	}
	for _, session := range sessions {
		switch {
		case session.session.Status == stripe.CheckoutSessionStatusOpen:
			open = append(open, session)
		case held == nil && session.session.Status == stripe.CheckoutSessionStatusComplete && session.session.Subscription != nil:
			held, err = read(session.session.Subscription.ID)
			if err != nil {
				return nil, nil, false, err
			}
		}
	}
	if held != nil {
		return open, held, true, nil
	}
	attempt, err := sidecarmodel.ComputeTierAttemptStanding(ctx, redis, networkId)
	if err != nil {
		return nil, nil, false, err
	}
	if attempt != nil {
		held, err := read(attempt.SubscriptionId)
		if err != nil || held != nil {
			return open, held, false, err
		}
	}
	params := &stripe.SubscriptionSearchParams{}
	params.Query = fmt.Sprintf("metadata['%s']:'%s'", computeStripeMetadataNetwork, networkId)
	for found, err := range client.V1Subscriptions.Search(ctx, params).All(ctx) {
		if err != nil {
			return nil, nil, false, fmt.Errorf("compute stripe: find the network's tier: %w", err)
		}
		if !computeStripeTierRuns(found, networkId) {
			continue
		}
		held, err := read(found.ID)
		if err != nil || held != nil {
			return open, held, false, err
		}
	}
	return open, nil, false, nil
}

// Whether open sells what request asks, to the member who opened it, with time left to pay it.
func (self *ComputeServerStripe) tierSessionAgain(open *computeStripeTierPage, request *sidecarcontroller.ComputeStripeTierRequest) bool {
	now, err := self.now()
	return err == nil && open.record.MemberId == request.MemberId && open.record.Tier == request.Tier.String() && open.record.PriceNanoUsd == request.PriceNanoUsd &&
		open.session.URL != "" && now.Add(self.settings.CheckoutReuseTime).Unix() <= open.session.ExpiresAt
}
