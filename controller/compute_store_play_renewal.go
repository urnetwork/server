package controller

// Another compute plan from the next renewal at Google Play (sidecar's controller/compute_tier_renewal.go), as
// subscriptionsv2 holds it. The app asks Play for it with ReplacementMode.DEFERRED, which charges nothing
// (developer.android.com/google/play/billing/subscriptions, "Handle deferred replacement"):
//
//	at once       a new purchase token, linked to the old one, which is over. It has two line items: the plan in force,
//	              its expiry the end of the month that was paid for, with deferredItemReplacement naming the next plan;
//	              and the next plan, with no expiry
//	at renewal    the same token: the next plan has an expiry and an order of its own, at its whole price, and the plan
//	              before it is an item that expired
//	taken back    by the plan in force itself with WITHOUT_PRORATION, which keeps the billing date: one more token,
//	              linked again, with that plan alone
//
// So a token can stand for a month that was paid under the one before it. That month is credited by the order that paid
// it and by no other, and only the renewal credits the next plan's month, whole.

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/sidecar"
)

// The plan that takes an item's place when the subscription renews.
type PlayDeferredItemReplacement struct {
	ProductId string `json:"productId"`
}

const (
	// How much short of a calendar month Play may end a month that was paid whole.
	computePlayWholeMonthShortMax = time.Minute
	// How many tokens back the one that paid a month is looked for: each change within one month makes one.
	computePlayPaidTokenMaxCount = 16
)

// Puts the item in force first, which every reader takes: the one that another plan is to replace, else the one that
// expires last. An item with no expiry isn't owned until the renewal.
func (self *computePlaySubscription) inForceFirst() {
	if len(self.LineItems) < 2 {
		return
	}
	expiry := func(item *PlaySubscriptionPurchaseLineItem) time.Time {
		if item == nil || item.ExpiryTime == "" {
			return time.Time{}
		}
		at, err := time.Parse(time.RFC3339, item.ExpiryTime)
		if err != nil {
			return time.Time{}
		}
		return at
	}
	self.LineItems = slices.Clone(self.LineItems)
	slices.SortStableFunc(self.LineItems, func(a *PlaySubscriptionPurchaseLineItem, b *PlaySubscriptionPurchaseLineItem) int {
		aWaits, bWaits := a != nil && a.DeferredItemReplacement != nil, b != nil && b.DeferredItemReplacement != nil
		switch {
		case aWaits && !bWaits:
			return -1
		case bWaits && !aWaits:
			return 1
		}
		return expiry(b).Compare(expiry(a))
	})
}

// Whether the item in force began at a renewal that replaced another plan, which Play lists after it as expired: its
// month is a whole one, whatever the token before this one held.
func (self *computePlaySubscription) replacedAtRenewal() bool {
	return 1 < len(self.LineItems) && self.LineItems[0] != nil && self.LineItems[0].DeferredItemReplacement == nil &&
		self.LineItems[1] != nil && self.LineItems[1].ExpiryTime != ""
}

// The plan that sub renews as: product, the one in force, unless another waits for the renewal.
func (self *ComputePlayStore) renewsAs(sub *computePlaySubscription, product *sidecar.ComputeStoreProduct) *sidecar.ComputeStoreProduct {
	next := ""
	for _, item := range sub.LineItems {
		switch {
		case item == nil:
		case item.DeferredItemReplacement != nil:
			next = item.DeferredItemReplacement.ProductId
		case item.ExpiryTime == "" && next == "":
			// not owned until the renewal
			next = item.ProductId
		}
	}
	if waits, ok := sidecar.ComputeStoreProductOf(self.deps.products, next); ok && waits.Monthly {
		return waits
	}
	return product
}

// The purchase that paid for the month sub is in: sub itself, or, where sub only carries on the month of the token
// before it (see the file header), that one with sub's own end. Its order credits the month.
func (self *ComputePlayStore) paidBy(ctx context.Context, sub *computePlaySubscription) (*computePlaySubscription, error) {
	paid := sub
	for count := 0; count < computePlayPaidTokenMaxCount; count += 1 {
		if paid.LinkedPurchaseToken == "" || len(paid.LineItems) == 0 || paid.LineItems[0] == nil {
			return paid, nil
		}
		item := paid.LineItems[0]
		if item.DeferredItemReplacement == nil && !computePlayWithinMonth(paid) {
			// a month of its own, or a renewal's
			return paid, nil
		}
		old, err := self.subscription(ctx, paid.LinkedPurchaseToken)
		if computePlayGone(err) {
			return paid, nil
		}
		if err != nil {
			return nil, err
		}
		if len(old.LineItems) == 0 || old.LineItems[0] == nil || old.LineItems[0].ProductId != item.ProductId {
			// another plan, whose rest of the month was charged for
			return paid, nil
		}
		carried, before := *old, *old.LineItems[0]
		// Play may say of a token that is over that it expired when it was replaced
		before.ExpiryTime, before.DeferredItemReplacement = item.ExpiryTime, nil
		carried.LineItems = []*PlaySubscriptionPurchaseLineItem{&before}
		paid = &carried
	}
	return paid, nil
}

// Whether sub ends less than a month after it began, so that it kept the billing date of the token before it.
func computePlayWithinMonth(sub *computePlaySubscription) bool {
	start, err := time.Parse(time.RFC3339, sub.StartTime)
	if err != nil {
		return false
	}
	end, err := sub.LineItems[0].ParseExpiryTime()
	if err != nil {
		return false
	}
	return end.Before(computePlayMonthAfter(start).Add(-computePlayWholeMonthShortMax))
}

// A month after start, the day kept inside the month it falls in, as a store bills: from January 31 to February 28.
func computePlayMonthAfter(start time.Time) time.Time {
	start = start.UTC()
	next := start.AddDate(0, 1, 0)
	if next.Day() != start.Day() {
		next = next.AddDate(0, 0, -next.Day())
	}
	return next
}
