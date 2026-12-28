// Reconcile a metered line without consuming the Team's own invoice event.
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v85"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
)

// Only the current subscription's own meter item and customer count.
// The other lines may include the Team base, seats and transfer. A setup
// from before the current one keeps no item id, so its line is the one of
// the meter's price.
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
		itemId := row.ItemId
		if itemId == "" && computePaygoLinePrice(line) == priceId {
			itemId = details.SubscriptionItem
		}
		if itemId == "" || details.SubscriptionItem != itemId || details.Proration || line.Quantity == 0 {
			continue
		}
		if result != nil || details.Subscription != "" && details.Subscription != row.StripeSub || line.Period == nil || line.Period.Start >= line.Period.End ||
			line.Quantity < 0 || computePaygoLinePrice(line) != priceId {
			return nil, sidecarmodel.ErrComputePaygoInvoice
		}
		result = &sidecarmodel.ComputePaygoInvoice{NetworkId: row.NetworkId, InvoiceId: invoice.ID, StripeSub: row.StripeSub, ItemId: itemId, Team: row.Team,
			Start: time.Unix(line.Period.Start, 0).UTC(), End: time.Unix(line.Period.End, 0).UTC(), Blocks: line.Quantity,
			Paid: kind == "invoice.paid", Final: kind == "invoice.voided" || kind == "invoice.marked_uncollectible"}
	}
	if result == nil && invoice.Lines.HasMore {
		return nil, sidecarmodel.ErrComputePaygoInvoice
	}
	return result, nil
}

// The price an invoice line bills, "" for a line that names none.
func computePaygoLinePrice(line *stripe.InvoiceLineItem) string {
	if line.Pricing == nil || line.Pricing.PriceDetails == nil || line.Pricing.PriceDetails.Price == nil {
		return ""
	}
	return line.Pricing.PriceDetails.Price.ID
}

// The answer for a metered subscription's event where compute is not active in this process, which can neither bind an
// invoice's blocks nor turn the meter off. A person's own waits for a process that can, as the rest of compute's money
// does; a Team's goes on to the handlers of its base and seats.
func computePaygoInactive(personal bool) (bool, error) {
	if personal {
		return true, errComputeStripeInactive
	}
	return false, nil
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
		if !personal && !team {
			return false, nil
		}
		if !self.deps.Active() {
			return computePaygoInactive(personal)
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
	if !personal && !team {
		return false, nil
	}
	if !self.deps.Active() {
		return computePaygoInactive(personal)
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
	if row == nil || parent.Subscription == nil {
		return personal, nil
	}
	if row.Team != team || parent.Subscription.ID != row.StripeSub {
		// a network that became a Team, or stopped being one, still owes the blocks its former subscription bills
		row, err = sidecarcontroller.ComputePaygoFormer(self.deps.Env(), ctx, networkId, parent.Subscription.ID, team)
		if err != nil || row == nil {
			return personal, err
		}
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
	if err := sidecarcontroller.ComputePaygoApplyInvoice(self.deps.Env(), ctx, self.deps.Ledger, item); err != nil || !item.Paid {
		return personal, err
	}
	return personal, self.paygoWentBackBefore(ctx, invoice.ID)
}

// Reverses the blocks of a paid invoice whose payment went back before the invoice's own event bound them, or credited
// them again after a write-off: the refund's and the dispute's events found none (§9.11, §9.12). An invoice that the
// customer's credit paid took nothing that could go back.
func (self *ComputeServerStripe) paygoWentBackBefore(ctx context.Context, invoiceId string) error {
	client, err := self.client()
	if err != nil {
		return err
	}
	intentId, err := self.invoiceIntent(ctx, client, invoiceId)
	if err != nil || intentId == "" {
		return err
	}
	return self.wentBackBefore(ctx, client, intentId, func(kind string, object *computeStripeEventObject) error {
		_, err := self.paygoReversed(ctx, kind, object, intentId)
		return err
	})
}

// Reverses the blocks that a credited Team invoice billed once its payment went back whole, for the paths that paygoReversed
// does not see: refund.created, and what the reconciliation found. A block reversed already stays so. A reversal handled
// before, a dispute won since and a refund the compute ledger made itself reverse nothing.
func (self *ComputeServerStripe) invoiceReversed(ctx context.Context, reversalId string, invoiceId string, chargeId string, chargeback bool) error {
	networkId, credited := model.GetStripeInvoiceNetworkIdInConn(nil, ctx, invoiceId)
	if !credited || !stripeInvoiceBilledComputeInConn(nil, ctx, networkId, invoiceId) || !self.deps.Active() {
		return nil
	}
	for _, handledId := range []string{reversalId, model.StripeRefundLedgerDisputeWonPrefix + reversalId} {
		if _, handled := model.GetStripeRefundLedgerActionInConn(nil, ctx, handledId); handled {
			return nil
		}
	}
	if !chargeback {
		client, err := self.client()
		if err != nil {
			return err
		}
		if byLedger, err := self.refundsByLedger(ctx, client, chargeId); err != nil || byLedger {
			return err
		}
	}
	_, err := sidecarcontroller.ComputePaygoReverseInvoice(self.deps.Env(), ctx, self.deps.Ledger, networkId, invoiceId, chargeback)
	return err
}

// A dispute was won whose chargeback reversed blocks: a person reviews them.
func (self *ComputeServerStripe) disputeWon() {
	if self.deps.Active() {
		sidecarcontroller.ComputeRaiseAlarm(self.deps.Env(), ComputeAlarmPurchaseDisputeWon)
	}
}

// A dispute that takes funds, or a full refund the ledger did not make, on the payment of an invoice that billed blocks:
// each is reversed, a chargeback suspending the network's compute (§9.11). A person's own metered invoice is handled
// here; a Team's goes on to the handlers of its base and seats.
func (self *ComputeServerStripe) paygoReversed(ctx context.Context, kind string, object *computeStripeEventObject, intentId string) (bool, error) {
	chargeback := kind == "charge.dispute.created" || kind == "charge.dispute.funds_withdrawn"
	if intentId == "" || !self.deps.Active() || !chargeback && kind != "charge.refunded" ||
		chargeback && strings.HasPrefix(object.Status, stripeDisputeStatusInquiryPrefix) {
		return false, nil
	}
	env := self.deps.Env()
	invoiced, err := sidecarcontroller.ComputePaygoInvoiced(env, ctx)
	if err != nil || !invoiced {
		return false, err
	}
	client, err := self.client()
	if err != nil {
		return false, err
	}
	params := &stripe.InvoicePaymentListParams{Payment: &stripe.InvoicePaymentListPaymentParams{
		Type: stripe.String("payment_intent"), PaymentIntent: stripe.String(intentId),
	}}
	params.AddExpand("data.invoice")
	for payment, err := range client.V1InvoicePayments.List(ctx, params).All(ctx) {
		if err != nil {
			return false, fmt.Errorf("compute stripe: the invoice that %s paid: %w", intentId, err)
		}
		invoice := payment.Invoice
		if invoice == nil || invoice.ID == "" || invoice.Parent == nil || invoice.Parent.SubscriptionDetails == nil {
			continue
		}
		metadata := invoice.Parent.SubscriptionDetails.Metadata
		personal := computeStripeMarked(metadata) && metadata[computeStripePaygo] == "1"
		key := computeStripeMetadataNetwork
		if !personal {
			if !stripeTeamMarked(metadata) {
				continue
			}
			key = stripeMetadataNetworkId
		}
		networkId, err := server.ParseId(metadata[key])
		if err != nil {
			return personal, err
		}
		if !chargeback {
			byLedger, err := self.refundsByLedger(ctx, client, object.Id)
			if err != nil || byLedger {
				return personal, err
			}
			if object.Amount <= 0 || object.AmountRefunded < object.Amount {
				if personal {
					// in part, outside the ledger: a person settles which block it was with an adjustment
					sidecarcontroller.ComputeRaiseAlarm(env, ComputeAlarmPurchaseRefundPartial)
				}
				return personal, nil
			}
		}
		_, err = sidecarcontroller.ComputePaygoReverseInvoice(env, ctx, self.deps.Ledger, networkId, invoice.ID, chargeback)
		return personal, err
	}
	return false, nil
}
