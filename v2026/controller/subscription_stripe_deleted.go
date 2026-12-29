package controller

// customer.subscription.deleted ends at once the open windows of the deleted
// subscription that no payment paid for: its free trial's window, or a period
// whose invoice was discounted to nothing. Before, the webhook ended nothing
// and left those windows to the hourly reconciler (reconcileStripe), whose
// open-renewal check had stopped reaching them; 23 trials canceled through
// the API on 2026-12-05 kept Pro, with windows running to their trial's end
// plus a day.
//
//	the subscription's invoice took no payment, its window open -> end now,
//	    with an ended event (store stripe, leg subscription_deleted, reason
//	    trial_canceled_unpaid or period_canceled_unpaid)
//	the invoice took payment                                    -> nothing:
//	    a cancel gives no money back, so the window keeps the period it paid
//	    for, and the hourly reconciler ends it once the period is over
//	    (stripeCancelLeavesPaidPeriod); a refund or a dispute ends it through
//	    its own webhook
//
// It is the reconciler's rule for a subscription that is over, applied as
// Stripe reports it: an end touches only the windows of the subscription's
// own invoices, on whichever network holds them, so a network's other
// subscriptions keep theirs. Which invoices are the subscription's, and what
// each took, is read from Stripe (one listing), and only when the network the
// subscription names holds an open Stripe window. The end is idempotent: a
// redelivery finds nothing open and writes nothing. A failure answers the
// webhook with an error, so Stripe delivers it again; the hourly reconciler
// ends the window too.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The details' leg of the ended event the webhook writes.
const stripeSubscriptionDeletedLegName = "subscription_deleted"

// The ended event's reason: a free trial's window, or another period that no
// payment paid for (an invoice discounted to nothing).
const (
	stripeSubscriptionDeletedReasonTrial  = "trial_canceled_unpaid"
	stripeSubscriptionDeletedReasonPeriod = "period_canceled_unpaid"
)

// The customer.subscription.deleted payload's fields the end reads.
type stripeDeletedSubscriptionObject struct {
	Id                  string            `json:"id"`
	Status              string            `json:"status"`
	TrialEnd            int64             `json:"trial_end"`
	Metadata            map[string]string `json:"metadata"`
	CancellationDetails *struct {
		Reason string `json:"reason"`
	} `json:"cancellation_details"`
}

// One invoice of a subscription's listing: what it took, and the subscription
// it names, in either API shape.
type stripeSubscriptionInvoice struct {
	Id         string `json:"id"`
	Status     string `json:"status"`
	AmountPaid int64  `json:"amount_paid"`
	stripeInvoiceSubscriptionRef
}

type stripeSubscriptionInvoiceList struct {
	Data    []*stripeSubscriptionInvoice `json:"data"`
	HasMore bool                         `json:"has_more"`
}

// stripeSubscriptionUnpaidInvoiceIds is the ids of the subscription's invoices that
// took no payment (stripeInvoiceTookPayment).
func stripeSubscriptionUnpaidInvoiceIds(clientSession *session.ClientSession, subscriptionId string) ([]string, error) {
	invoices, err := stripeListSubscriptionInvoices(clientSession.Ctx, subscriptionId)
	if err != nil {
		return nil, err
	}
	invoiceIds := []string{}
	for _, invoice := range invoices {
		if !stripeInvoiceTookPayment(invoice.Status, invoice.AmountPaid) && !slices.Contains(invoiceIds, invoice.Id) {
			invoiceIds = append(invoiceIds, invoice.Id)
		}
	}
	return invoiceIds, nil
}

// stripeListSubscriptionInvoices lists the subscription's invoices from Stripe
// (GET /v1/invoices?subscription=, every page). An invoice that names another
// subscription is not the subscription's.
func stripeListSubscriptionInvoices(ctx context.Context, subscriptionId string) ([]*stripeSubscriptionInvoice, error) {
	invoices := []*stripeSubscriptionInvoice{}
	startingAfter := ""
	for {
		listUrl := fmt.Sprintf(
			"%s/v1/invoices?%s",
			stripeApiBaseUrl,
			url.Values{
				"subscription": []string{subscriptionId},
				"limit":        []string{"100"},
			}.Encode(),
		)
		if startingAfter != "" {
			listUrl = fmt.Sprintf("%s&starting_after=%s", listUrl, url.QueryEscape(startingAfter))
		}
		invoiceList, err := server.HttpGetRequireStatusOk[*stripeSubscriptionInvoiceList](
			ctx,
			listUrl,
			stripeAuthHeader,
			server.ResponseJsonObject[*stripeSubscriptionInvoiceList],
		)
		if err != nil {
			return nil, fmt.Errorf("list the invoices of subscription %s: %w", subscriptionId, err)
		}
		for _, invoice := range invoiceList.Data {
			if invoice == nil || invoice.Id == "" || invoice.subscriptionId() != subscriptionId {
				continue
			}
			invoices = append(invoices, invoice)
		}
		if !invoiceList.HasMore || len(invoiceList.Data) == 0 {
			return invoices, nil
		}
		last := invoiceList.Data[len(invoiceList.Data)-1]
		if last == nil || last.Id == "" || last.Id == startingAfter {
			return nil, fmt.Errorf("list the invoices of subscription %s: the listing does not page", subscriptionId)
		}
		startingAfter = last.Id
	}
}

// stripeEndDeletedSubscriptionUnpaidWindows ends the open windows of a deleted
// subscription that no payment paid for (see the header). A payload that is
// not one of our subscriptions, or not over, ends nothing. An error means
// nothing was ended: the webhook answers it, and Stripe delivers it again.
func stripeEndDeletedSubscriptionUnpaidWindows(object json.RawMessage, clientSession *session.ClientSession) error {
	ctx := clientSession.Ctx
	var sub stripeDeletedSubscriptionObject
	if err := json.Unmarshal(object, &sub); err != nil {
		glog.Warningf("[stripe]could not parse deleted subscription: %s\n", err)
		return nil
	}
	if sub.Id == "" || !stripeSubscriptionOver(sub.Status) {
		return nil
	}
	networkId, err := server.ParseId(sub.Metadata[stripeMetadataNetworkId])
	if err != nil {
		// another product's subscription in the account
		return nil
	}
	now := server.NowUtc()
	if !model.NetworkHasOpenSubscriptionRenewal(ctx, networkId, model.SubscriptionMarketStripe, now) {
		return nil
	}

	invoiceIds, err := stripeSubscriptionUnpaidInvoiceIds(clientSession, sub.Id)
	if err != nil {
		return err
	}
	if len(invoiceIds) == 0 {
		return nil
	}

	reason := stripeSubscriptionDeletedReasonPeriod
	if 0 < sub.TrialEnd && stripePaidAheadInvoice(sub.Metadata, sub.TrialEnd) == "" {
		reason = stripeSubscriptionDeletedReasonTrial
	}
	details := map[string]any{
		"leg":                 stripeSubscriptionDeletedLegName,
		"reason":              reason,
		"subscription_status": sub.Status,
		"took_payment":        false,
		"transaction_ids":     invoiceIds,
	}
	if sub.CancellationDetails != nil && sub.CancellationDetails.Reason != "" {
		details["cancellation_reason"] = sub.CancellationDetails.Reason
	}

	endedNetworkIds := []server.Id{}
	var endErr error
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			endedNetworkIds = model.EndReconciledEntitlementForTransactionsInTx(
				tx,
				ctx,
				model.SubscriptionMarketStripe,
				invoiceIds,
				now,
			)
			for _, endedNetworkId := range endedNetworkIds {
				// part of the end: a failed write rolls the end back, and the
				// redelivery ends and records it again
				server.Raise(model.AddPaymentReconciliationEventInTx(tx, ctx, &model.PaymentReconciliationEvent{
					RunId:     server.NewId(),
					Store:     model.SubscriptionMarketStripe,
					NetworkId: &endedNetworkId,
					Action:    model.PaymentReconcileActionEnded,
					Evidence:  sub.Id,
					Details:   details,
				}))
			}
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		endErr = err
	})
	if endErr != nil {
		return fmt.Errorf("end the unpaid windows of deleted subscription %s: %w", sub.Id, endErr)
	}
	for _, endedNetworkId := range endedNetworkIds {
		// the downgrade is visible now rather than after ProCacheTtl
		model.UpdateProNetwork(ctx, endedNetworkId)
		glog.Infof(
			"[stripe]subscription %s deleted (%s): ended its windows no payment paid for on network %s (%s)\n",
			sub.Id, sub.Status, endedNetworkId, reason,
		)
	}
	return nil
}
