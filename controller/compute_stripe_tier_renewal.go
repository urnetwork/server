// A compute tier's subscription on Stripe, changed from its next renewal (sidecar's controller/compute_tier_renewal.go):
// its one item takes the new tier's price with no proration, so nothing is invoiced and the billing date stays. Stripe
// makes a renewal's invoice from the price the item has when the month ends, as a draft, and charges it about an hour
// later (docs.stripe.com/billing/subscriptions/change-price, docs.stripe.com/billing/invoices/subscription). A change
// within that hour leaves the draft as it is and holds from the renewal after it, which the item's own period says.
//
// The metadata says which tier the month under way was paid at. A later change of today is charged from there, and never
// from a price that waits for its renewal and that nobody paid.

package controller

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/stripe/stripe-go/v85"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
)

var _ sidecarcontroller.ComputeStripeTierRenewal = (*ComputeServerStripe)(nil)

// See sidecarcontroller.ComputeStripeTierRenewal. The caller holds the network's lock (ComputeTierLock); what it read
// there is held to what Stripe has now before anything is changed.
func (self *ComputeServerStripe) TierAtRenewal(ctx context.Context, request *sidecarcontroller.ComputeStripeTierRenewalRequest) (*sidecarcontroller.ComputeStripeTierRenewalAnswer, error) {
	product, ok := self.tierProduct(request.Tier)
	if !ok || product.ProductId != request.ProductId || product.PriceNanoUsd != request.PriceNanoUsd || request.PriceNanoUsd%computeStripeNanoUsdPerCent != 0 {
		return nil, fmt.Errorf("%w: a tier is sold at its one price, to the cent", sidecarcontroller.ErrComputeCheckoutArgs)
	}
	config, err := self.deps.Config()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", sidecarcontroller.ErrComputeStripeUnavailable, err)
	}
	client, err := self.client()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", sidecarcontroller.ErrComputeStripeUnavailable, err)
	}
	subscription, err := client.V1Subscriptions.Retrieve(ctx, request.SubscriptionId, nil)
	if computeStripeGone(err) {
		return &sidecarcontroller.ComputeStripeTierRenewalAnswer{Moved: true}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("compute stripe: the tier's subscription %s: %w", request.SubscriptionId, err)
	}
	item := computeStripeTierItem(subscription, request.NetworkId)
	if item == nil {
		return nil, fmt.Errorf("compute stripe: %s is no tier subscription of %s", request.SubscriptionId, request.NetworkId)
	}
	if subscription.Metadata[computeStripeMetadataMember] != request.MemberId.String() {
		return &sidecarcontroller.ComputeStripeTierRenewalAnswer{Payer: true}, nil
	}
	switch subscription.Status {
	case stripe.SubscriptionStatusActive, stripe.SubscriptionStatusTrialing, stripe.SubscriptionStatusPastDue:
	default:
		return &sidecarcontroller.ComputeStripeTierRenewalAnswer{Moved: true}, nil
	}
	from, ok := sidecar.ParseComputeTier(subscription.Metadata[computeStripeMetadataTier])
	if !ok {
		return nil, fmt.Errorf("compute stripe: %s names no tier", subscription.ID)
	}
	ends := subscription.CancelAtPeriodEnd || subscription.CancelAt != 0
	if !ends && from == request.Tier && subscription.Metadata[computeStripeMetadataTierStep] == "" {
		// changed before, its answer or its record lost: the caller records it now
		return &sidecarcontroller.ComputeStripeTierRenewalAnswer{StartTime: computeStripeRenewalTime(item)}, nil
	}
	if ends != (request.RenewsTier == 0) || !ends && from != request.RenewsTier {
		return &sidecarcontroller.ComputeStripeTierRenewalAnswer{Moved: true}, nil
	}
	if err := self.tierTodayEnds(ctx, request.NetworkId, subscription); err != nil {
		return nil, err
	}
	changeId := server.NewId()
	update := func(paid sidecar.ComputeTier, item *stripe.SubscriptionItem, step string) (*stripe.Subscription, error) {
		params := computeStripeTierRenewalParams(config, request, subscription, item, from, paid)
		params.SetIdempotencyKey("compute-tier-renewal-" + subscription.ID + "-" + changeId.String() + step)
		return client.V1Subscriptions.Update(ctx, subscription.ID, params)
	}
	updated, err := update(computeStripeTierPaidOf(subscription, item, from), item, "")
	if err != nil {
		return nil, fmt.Errorf("compute stripe: the change of %s from its next renewal: %w", subscription.ID, err)
	}
	now := computeStripeTierItem(updated, request.NetworkId)
	if now == nil {
		return nil, fmt.Errorf("compute stripe: %s, changed from its next renewal, answered no tier", subscription.ID)
	}
	if item.CurrentPeriodEnd < now.CurrentPeriodEnd {
		// a month began between the two calls: at the price before this change, which the metadata must say of it
		if _, err := update(from, now, "-renewed"); err != nil {
			// the change is made, and a later change of today would be charged from the plan the metadata names
			glog.Errorf("[compute]stripe: what %s's new month was paid at is not written: %v\n", subscription.ID, err)
		}
	}
	return &sidecarcontroller.ComputeStripeTierRenewalAnswer{StartTime: computeStripeRenewalTime(now)}, nil
}

// Ends the last change of today of subscription, networkId's, which is kept so that a repeat of it is the same one to Stripe
// (updateTier): the change about to be made undoes it, and the same change of today asked for after that is another one.
// Under the first one's key Stripe would answer it from the kept answer and change nothing. An error, and nothing may be
// changed, where that can't be made sure of, and while the change of today may still run at Stripe, its answer lost: what
// the month is paid at is not known until it is over.
func (self *ComputeServerStripe) tierTodayEnds(ctx context.Context, networkId server.Id, subscription *stripe.Subscription) error {
	redis, err := self.deps.Env().Redis()
	if err != nil {
		return fmt.Errorf("compute stripe: the last change of %s: %w", subscription.ID, err)
	}
	attempt, err := sidecarmodel.ComputeTierAttemptStanding(ctx, redis, networkId)
	if err != nil {
		return fmt.Errorf("compute stripe: the last change of %s: %w", subscription.ID, err)
	}
	if attempt == nil || attempt.SubscriptionId != subscription.ID {
		return nil
	}
	now, err := self.now()
	if err != nil {
		return err
	}
	made := subscription.Metadata[computeStripeMetadataTierChange] == strconv.FormatInt(attempt.TimeMs, 10) && subscription.Metadata[computeStripeMetadataTierStep] == ""
	if !made && now.Sub(time.UnixMilli(attempt.TimeMs)) < self.deps.Ledger.TierChangeLockTime {
		return fmt.Errorf("compute stripe: a move of %s to %s may still be under way", subscription.ID, attempt.To)
	}
	if err := sidecarmodel.ComputeTierAttemptEnd(ctx, redis, networkId, attempt); err != nil {
		return fmt.Errorf("compute stripe: the last change of %s: %w", subscription.ID, err)
	}
	return nil
}

// The one item of networkId's tier subscription, nil where subscription is none of it.
func computeStripeTierItem(subscription *stripe.Subscription, networkId server.Id) *stripe.SubscriptionItem {
	if subscription == nil || !computeStripeMarked(subscription.Metadata) || subscription.Metadata[computeStripeMetadataRenewal] != computeStripeRenewTier ||
		subscription.Metadata[computeStripeMetadataNetwork] != networkId.String() || subscription.Items == nil || len(subscription.Items.Data) != 1 {
		return nil
	}
	item := subscription.Items.Data[0]
	if item == nil || item.ID == "" || item.CurrentPeriodStart <= 0 || item.CurrentPeriodEnd <= item.CurrentPeriodStart {
		return nil
	}
	return item
}

func computeStripeRenewalTime(item *stripe.SubscriptionItem) time.Time {
	return time.Unix(item.CurrentPeriodEnd, 0).UTC()
}

// The tier that the month under way was paid at: what the metadata says of this month, else the one it renews as.
func computeStripeTierPaidOf(subscription *stripe.Subscription, item *stripe.SubscriptionItem, renews sidecar.ComputeTier) sidecar.ComputeTier {
	if subscription.Metadata[computeStripeMetadataTierPaidEnd] == strconv.FormatInt(item.CurrentPeriodEnd, 10) {
		if paid, ok := sidecar.ParseComputeTier(subscription.Metadata[computeStripeMetadataTierPaid]); ok {
			return paid
		}
	}
	return renews
}

// The update that has subscription renew as request's tier: its price with no proration, so nothing is charged, and an
// end it was set to taken back. from is the tier it renewed as, paid the one that item's month was paid at.
func computeStripeTierRenewalParams(config *ComputeStripeConfig, request *sidecarcontroller.ComputeStripeTierRenewalRequest, subscription *stripe.Subscription, item *stripe.SubscriptionItem, from sidecar.ComputeTier, paid sidecar.ComputeTier) *stripe.SubscriptionUpdateParams {
	metadata := computeStripeTierMetadata(&sidecarcontroller.ComputeStripeTierRequest{NetworkId: request.NetworkId, MemberId: request.MemberId, Tier: request.Tier})
	metadata[computeStripeMetadataTierFrom] = from.String()
	metadata[computeStripeMetadataTierChange] = strconv.FormatInt(server.NowUtc().UnixMilli(), 10)
	metadata[computeStripeMetadataTierPaid] = paid.String()
	metadata[computeStripeMetadataTierPaidStart] = strconv.FormatInt(item.CurrentPeriodStart, 10)
	metadata[computeStripeMetadataTierPaidEnd] = strconv.FormatInt(item.CurrentPeriodEnd, 10)
	metadata[computeStripeMetadataTierStep] = ""
	params := &stripe.SubscriptionUpdateParams{
		Items: []*stripe.SubscriptionUpdateItemParams{{
			ID: stripe.String(item.ID),
			PriceData: &stripe.SubscriptionUpdateItemPriceDataParams{
				Currency:    stripe.String(computeStripeCurrency),
				Product:     stripe.String(config.ProductId),
				UnitAmount:  stripe.Int64(request.PriceNanoUsd / computeStripeNanoUsdPerCent),
				TaxBehavior: stripe.String(computeStripeTaxExclusive),
				Recurring: &stripe.SubscriptionUpdateItemPriceDataRecurringParams{
					Interval: stripe.String(computeStripeIntervalMonth),
				},
			},
		}},
		ProrationBehavior: stripe.String(computeStripeProrationNone),
		PaymentBehavior:   stripe.String(computeStripePaymentBehaviorError),
		Metadata:          metadata,
	}
	switch {
	case subscription.CancelAtPeriodEnd:
		params.CancelAtPeriodEnd = stripe.Bool(false)
	case subscription.CancelAt != 0:
		params.AddUnsetField(stripe.SubscriptionUpdateParamsUnsetFieldCancelAt)
	}
	return params
}

// What a tier subscription of networkId renews as where its month under way was paid at another, and from when; false
// for none. Its own event records it by this where the answer of the change, or its record, was lost.
func computeStripeTierWaits(subscription *stripe.Subscription, networkId server.Id) (renews sidecar.ComputeTier, start time.Time, ok bool) {
	item := computeStripeTierItem(subscription, networkId)
	if item == nil || subscription.CancelAtPeriodEnd || subscription.CancelAt != 0 || subscription.Metadata[computeStripeMetadataTierStep] != "" {
		return 0, time.Time{}, false
	}
	renews, ok = sidecar.ParseComputeTier(subscription.Metadata[computeStripeMetadataTier])
	if !ok || computeStripeTierPaidOf(subscription, item, renews) == renews {
		return 0, time.Time{}, false
	}
	return renews, computeStripeRenewalTime(item), true
}

// Records, for a tier's subscription as Stripe holds it, the plan that waits for its next renewal; nothing where none
// does.
func (self *ComputeServerStripe) tierWaitsRecord(ctx context.Context, subscription *stripe.Subscription) error {
	networkId, err := server.ParseId(subscription.Metadata[computeStripeMetadataNetwork])
	if err != nil {
		return nil
	}
	renews, start, ok := computeStripeTierWaits(subscription, networkId)
	if !ok {
		return nil
	}
	return sidecarcontroller.ComputeTierRenewalRecord(self.deps.Env(), ctx, self.deps.Ledger, networkId, subscription.ID, renews, start)
}
