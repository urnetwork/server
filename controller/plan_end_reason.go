package controller

// Why the plan that kept a network's files ended, as its market says when it is asked (owner decision 1504): 30 days
// after an end that the person chose, 90 after any other, a compute plan's as much as Pro's or a Team's. A compute plan
// that was set to end does not say by whom: we close one in Play ourselves, and a store stops one whose new price
// nobody accepted. So its market is asked for its own subscription, by the handle that its compute_tier row keeps.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// How close to each other two plans of a network may end for both to have to be the person's choice.
const planEndTogether = 2 * 24 * time.Hour

// The Stripe read of one subscription. Replaceable by tests.
var planEndStripeSubscriptionFunc = stripeReadCustomerSubscription

// Why the last plan that kept the network's files ended. Where a compute plan and a Pro or Team of the network's own
// ended within two days, the answer is the person's cancellation only where both were. unknown where the market has not
// said; an error where it could not be asked.
func ReadNetworkPlanEndReason(ctx context.Context, networkId server.Id) (MarketEndReason, error) {
	computePlan := model.GetNetworkEndedComputePlan(ctx, networkId)
	if computePlan == nil {
		return ReadNetworkFallEndReason(ctx, networkId)
	}
	// the Pro that came with the compute plan ended with it, and says nothing itself
	renewal := model.GetNetworkOwnFallSubscriptionRenewal(ctx, networkId)
	if renewal != nil && computePlan.EndTime.Add(planEndTogether).Before(renewal.EndTime) {
		return readRenewalEndReason(ctx, networkId, renewal)
	}
	reason, err := readComputePlanEndReason(ctx, computePlan)
	if err != nil || reason != MarketEndReasonCustomerCancel || renewal == nil || renewal.EndTime.Add(planEndTogether).Before(computePlan.EndTime) {
		return reason, err
	}
	return readRenewalEndReason(ctx, networkId, renewal)
}

// ReadNetworkPlanEndReason as the passes' dependency.
func ReadNetworkPlanEndReasonString(ctx context.Context, networkId server.Id) (string, error) {
	reason, err := ReadNetworkPlanEndReason(ctx, networkId)
	return string(reason), err
}

func readComputePlanEndReason(ctx context.Context, plan *model.NetworkEndedComputePlan) (MarketEndReason, error) {
	if plan.MarketRef == "" {
		return MarketEndReasonUnknown, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, subscriptionStoreLookupTimeout)
	defer cancel()
	var state *subscriptionStoreState
	var err error
	switch plan.Market {
	case sidecarmodel.ComputeMarketStripe:
		var sub *stripeCustomerSubscription
		if sub, err = planEndStripeSubscriptionFunc(lookupCtx, plan.MarketRef); err == nil {
			state = stripeSubscriptionState(sub)
		}
	case sidecarmodel.ComputeMarketAppStore:
		if downgradeGraceStoreLookups.apple == nil {
			return MarketEndReasonUnknown, errors.New("no App Store lookup")
		}
		state, err = downgradeGraceStoreLookups.apple(lookupCtx, plan.MarketRef)
	case sidecarmodel.ComputeMarketGooglePlay:
		if downgradeGraceStoreLookups.google == nil {
			return MarketEndReasonUnknown, errors.New("no Play lookup")
		}
		state, err = downgradeGraceStoreLookups.google(lookupCtx, plan.MarketRef)
	default:
		return MarketEndReasonUnknown, nil
	}
	if err != nil {
		return MarketEndReasonUnknown, err
	}
	if state == nil {
		return MarketEndReasonUnknown, errors.New("the store did not answer")
	}
	if state.EndReason == "" {
		return MarketEndReasonUnknown, nil
	}
	return state.EndReason, nil
}

// One subscription as Stripe has it now, ended ones too.
func stripeReadCustomerSubscription(ctx context.Context, subscriptionId string) (*stripeCustomerSubscription, error) {
	sub, err := server.HttpGetRequireStatusOk[*stripeCustomerSubscription](
		ctx,
		fmt.Sprintf("%s/v1/subscriptions/%s", stripeApiBaseUrl, url.PathEscape(subscriptionId)),
		stripeAuthHeader,
		server.ResponseJsonObject[*stripeCustomerSubscription],
	)
	if err != nil {
		return nil, fmt.Errorf("subscription %s: %w", subscriptionId, err)
	}
	if sub == nil || sub.Id != subscriptionId {
		return nil, fmt.Errorf("subscription %s: Stripe returned another", subscriptionId)
	}
	return sub, nil
}
