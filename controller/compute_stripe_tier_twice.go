package controller

// A network that paid for two compute plans on Stripe all the same (owner decision 1601). One page is open at a time
// (compute_stripe_tier_first.go), so this takes a payment and an event that cross, or a lock that was lost.
//
// Both payments' credit is the network's, each once, and the two do not both renew: the later one is the plan, its next
// bill moved past the other's paid days, and the other's renewal is turned off at its period's end by Stripe's own call,
// tried again until it is done (sidecar/controller/compute_other_plan.go, compute_plan_stores.go). Whether the second
// payment is given back is for support to decide, so it goes on their list (model/payment_paid_twice_model.go).
//
// A plan bought to replace another on purpose is no such payment: its subscription names the one it replaces.

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/stripe/stripe-go/v85"

	sidecarcontroller "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Puts each second payment for a compute plan of the network's on support's list, once. An error leaves the event that
// asked to Stripe's redelivery.
func (self *ComputeServerStripe) tierPaidTwice(ctx context.Context, networkIdText string) error {
	networkId, err := server.ParseId(networkIdText)
	if err != nil {
		// the event's own handler has said that it names no network of ours
		return nil
	}
	subscriptionIds, err := sidecarcontroller.ComputeStripePlans(self.deps.Env(), ctx, networkId)
	if err != nil || len(subscriptionIds) < 2 {
		return err
	}
	client, err := self.client()
	if err != nil {
		return err
	}
	plans := []*stripe.Subscription{}
	for _, subscriptionId := range subscriptionIds {
		plan, err := client.V1Subscriptions.Retrieve(ctx, subscriptionId, nil)
		if computeStripeGone(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("compute stripe: the tier's subscription %s: %w", subscriptionId, err)
		}
		if plan.Status == stripe.SubscriptionStatusIncomplete || plan.Status == stripe.SubscriptionStatusIncompleteExpired {
			// never paid
			continue
		}
		plans = append(plans, plan)
	}
	for _, twice := range computeStripePaidTwice(plans) {
		paidTwice := &model.PaidTwice{
			NetworkId: networkId, Plan: model.PaidTwicePlanCompute, SubscriptionId: twice.second.ID, FirstSubscriptionId: twice.first.ID,
		}
		if twice.second.LatestInvoice != nil {
			paidTwice.InvoiceId = twice.second.LatestInvoice.ID
		}
		if err := model.AddPaidTwice(ctx, paidTwice); err != nil {
			return fmt.Errorf("compute stripe: list the second plan %s: %w", twice.second.ID, err)
		}
	}
	return nil
}

type computeStripeTwice struct {
	first  *stripe.Subscription
	second *stripe.Subscription
}

// Each of plans that began while an earlier one ran and was not bought to take its place, with that earlier one.
func computeStripePaidTwice(plans []*stripe.Subscription) []computeStripeTwice {
	plans = slices.Clone(plans)
	slices.SortFunc(plans, func(a *stripe.Subscription, b *stripe.Subscription) int {
		return cmp.Or(cmp.Compare(a.Created, b.Created), strings.Compare(a.ID, b.ID))
	})
	replaces := map[string]string{}
	for _, plan := range plans {
		replaces[plan.ID] = plan.Metadata[computeStripeMetadataTierReplaces]
	}
	// the plan that later replaced, that one's, and so on
	replaced := func(later string, earlier string) bool {
		for id, step := replaces[later], 0; id != "" && step < len(plans); id, step = replaces[id], step+1 {
			if id == earlier {
				return true
			}
		}
		return false
	}
	twice := []computeStripeTwice{}
	for i, second := range plans {
		for _, first := range plans[:i] {
			if (first.EndedAt == 0 || second.Created < first.EndedAt) && !replaced(second.ID, first.ID) {
				twice = append(twice, computeStripeTwice{first: first, second: second})
				break
			}
		}
	}
	return twice
}
