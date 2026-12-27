// Reconcile a metered line without consuming the Team's own invoice event.
package controller

import (
	"context"
	"encoding/json"
	"time"

	"github.com/stripe/stripe-go/v85"
	"github.com/urnetwork/server"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
)

// Only the current subscription's own meter item and customer count.
// The other lines may include the Team base, seats and transfer.
func computePaygoInvoiceLine(invoice *stripe.Invoice, row *sidecarmodel.ComputePaygoBilling, priceId string, kind string) (*sidecarmodel.ComputePaygoInvoice, error) {
	if invoice.Lines == nil || invoice.Customer == nil || invoice.Customer.ID != row.CustomerId || invoice.ID == "" {
		return nil, sidecarmodel.ErrComputePaygoInvoice
	}
	var result *sidecarmodel.ComputePaygoInvoice
	for _, line := range invoice.Lines.Data {
		if line == nil || line.Parent == nil || line.Parent.SubscriptionItemDetails == nil {
			continue
		}
		details := line.Parent.SubscriptionItemDetails
		if details.SubscriptionItem != row.ItemId || details.Proration || line.Quantity == 0 {
			continue
		}
		if result != nil || details.Subscription != "" && details.Subscription != row.StripeSub || line.Period == nil || line.Period.Start >= line.Period.End ||
			line.Quantity < 0 || line.Pricing == nil || line.Pricing.PriceDetails == nil || line.Pricing.PriceDetails.Price == nil || line.Pricing.PriceDetails.Price.ID != priceId {
			return nil, sidecarmodel.ErrComputePaygoInvoice
		}
		result = &sidecarmodel.ComputePaygoInvoice{NetworkId: row.NetworkId, InvoiceId: invoice.ID, StripeSub: row.StripeSub, ItemId: row.ItemId,
			Start: time.Unix(line.Period.Start, 0).UTC(), End: time.Unix(line.Period.End, 0).UTC(), Blocks: line.Quantity,
			Paid: kind == "invoice.paid", Final: kind == "invoice.voided" || kind == "invoice.marked_uncollectible"}
	}
	if result == nil && invoice.Lines.HasMore {
		return nil, sidecarmodel.ErrComputePaygoInvoice
	}
	return result, nil
}

// A setup activates only after the signed completed event. A zero-usage
// subscription invoice establishes no payment history. A failed attempt
// pauses purchases until Stripe reports payment or a final loss.
func (self *ComputeServerStripe) paygoWebhook(ctx context.Context, event *StripeWebhookArgs, object *computeStripeEventObject) (bool, error) {
	switch event.Type {
	case "checkout.session.completed":
		if !computeStripeMarked(object.Metadata) || object.Metadata[computeStripePaygo] != "1" {
			return false, nil
		}
		if !self.deps.Active() {
			return true, sidecarcontroller.ErrComputePaygoUnavailable
		}
		session := &stripe.CheckoutSession{}
		if err := json.Unmarshal(event.Data.Object, session); err != nil {
			return true, err
		}
		return true, self.paygoSetupFinished(ctx, session, event.Created)
	case "customer.subscription.deleted":
		personal := computeStripeMarked(object.Metadata) && object.Metadata[computeStripePaygo] == "1"
		team := stripeTeamMarked(object.Metadata)
		if !personal && !team || !self.deps.Active() {
			return personal, nil
		}
		key := computeStripeMetadataNetwork
		if team {
			key = stripeMetadataNetworkId
		}
		networkId, err := server.ParseId(object.Metadata[key])
		if err != nil {
			return personal, err
		}
		return personal, sidecarcontroller.ComputePaygoEnded(self.deps.Env(), ctx, self.deps.Ledger, networkId, object.Id)
	case "invoice.paid", "invoice.payment_failed", "invoice.payment_action_required", "invoice.voided", "invoice.marked_uncollectible":
	default:
		return false, nil
	}
	invoice := &stripe.Invoice{}
	if err := json.Unmarshal(event.Data.Object, invoice); err != nil || invoice.Parent == nil || invoice.Parent.SubscriptionDetails == nil {
		return false, nil
	}
	parent := invoice.Parent.SubscriptionDetails
	personal := computeStripeMarked(parent.Metadata) && parent.Metadata[computeStripePaygo] == "1"
	team := stripeTeamMarked(parent.Metadata)
	if !personal && !team || !self.deps.Active() {
		return personal, nil
	}
	key := computeStripeMetadataNetwork
	if team {
		key = stripeMetadataNetworkId
	}
	networkId, err := server.ParseId(parent.Metadata[key])
	if err != nil {
		return personal, err
	}
	row, err := sidecarcontroller.ComputePaygoRead(self.deps.Env(), ctx, networkId)
	if err != nil {
		return personal, err
	}
	if row == nil || row.Team != team || parent.Subscription == nil || parent.Subscription.ID != row.StripeSub {
		return personal, nil
	}
	config, err := self.paygoConfig()
	if err != nil {
		return personal, err
	}
	priceId := config.Paygo.PriceId
	if team {
		priceId = config.Paygo.TeamPriceId
	}
	item, err := computePaygoInvoiceLine(invoice, row, priceId, event.Type)
	if err != nil || item == nil {
		return personal, err
	}
	// One that waits for the payer to confirm it with their bank is unpaid as a
	// failed one is, and Stripe may send no failed attempt for it.
	unpaid := event.Type == "invoice.payment_failed" || event.Type == "invoice.payment_action_required"
	// The normal API mount already installs the notifier. A standalone
	// webhook must also have its billing outbox before binding a failure.
	if personal && unpaid && sidecarcontroller.ComputeRegisteredNotifier() == nil {
		InstallComputeNotices()
	}
	return personal, sidecarcontroller.ComputePaygoApplyInvoice(self.deps.Env(), ctx, self.deps.Ledger, item)
}
