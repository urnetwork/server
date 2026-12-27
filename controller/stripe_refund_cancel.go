package controller

// A card payment that goes back whole ends what it paid for at once, a Team's as much as Pro's. The subscription would go
// on at Stripe and charge the full price at the next period, so the server cancels it, too (owner decisions 1627, 1629,
// 1631).
//
//	refund in full, chargeback     canceled now, when the subscription's own whole payment went back: Pro's
//	                               (model.StripeProPaymentReversedInTx), or a Team's (TeamCardPaymentEnd.Cancels)
//	a part, an inquiry             nothing
//	a period that is over          nothing: the one that runs was paid for
//	a second Pro subscription's    that one alone: the other was paid for, and goes on
//	a plan changed since           nothing: a later payment of the same subscription stands
//	seats that Stripe sold beside  canceled as a plan is: they are a subscription of their own, and the store's plan
//	  a store's plan               goes on
//	a Team's period, while seats   canceled: those seats stay to the end of the period they were paid for
//	  added by a payment of their
//	  own stand
//	seats added to a card plan     nothing: the plan was paid for, and goes on
//	chargeback won since           stays canceled: the paid time comes back and doesn't renew. Who wants the plan again
//	                               buys it again
//
// The clawback schedules CancelRefundedStripeSubscription in its own transaction, so a failed call and a restart only
// delay it: the worker runs a task that returns an error again. The event subscription_canceled keeps whose cancellation
// it was, since Stripe says of ours what it says of the customer's own (model.StripeSubscriptionCanceledForReversal).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

type CancelRefundedStripeSubscriptionArgs struct {
	NetworkId server.Id `json:"network_id"`
	// the invoice whose payment went back
	InvoiceId string `json:"invoice_id"`
	// the network's other payments that stood then. A later one of the same subscription pays for the plan
	StandingInvoiceIds []string `json:"standing_invoice_ids,omitempty"`
}

type CancelRefundedStripeSubscriptionResult struct{}

// Runs in the clawback's transaction.
func scheduleCancelRefundedStripeSubscriptionInTx(ctx context.Context, tx server.PgTx, networkId server.Id, invoiceId string, standingInvoiceIds []string) {
	task.ScheduleTaskInTx(
		tx,
		CancelRefundedStripeSubscription,
		&CancelRefundedStripeSubscriptionArgs{NetworkId: networkId, InvoiceId: invoiceId, StandingInvoiceIds: standingInvoiceIds},
		session.NewLocalClientSession(ctx, "0.0.0.0:0", nil),
		task.RunOnce("cancel_refunded_stripe_subscription", invoiceId),
		task.RunAt(server.NowUtc()),
		task.MaxTime(5*time.Minute),
	)
}

// CancelRefundedStripeSubscription cancels the subscription that the invoice billed, and no other. Safe to run again: one
// that is canceled is done.
func CancelRefundedStripeSubscription(args *CancelRefundedStripeSubscriptionArgs, clientSession *session.ClientSession) (*CancelRefundedStripeSubscriptionResult, error) {
	ctx := clientSession.Ctx
	settings := stripeDunningSettingsFunc()
	result := &CancelRefundedStripeSubscriptionResult{}

	billedBy := func(invoiceId string) (*stripeCustomerSubscription, error) {
		readCtx, cancel := context.WithTimeout(ctx, settings.StripeReadTimeout)
		defer cancel()
		sub, err := stripeSubscriptionFromInvoice(readCtx, invoiceId)
		if errors.Is(err, errStripeInvoiceNoSubscription) {
			return nil, nil
		}
		return sub, err
	}
	sub, err := billedBy(args.InvoiceId)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return result, nil
	}
	for _, invoiceId := range args.StandingInvoiceIds {
		standing, err := billedBy(invoiceId)
		if err != nil {
			return nil, err
		}
		if standing != nil && standing.Id == sub.Id {
			return result, nil
		}
	}
	event := &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     model.SubscriptionMarketStripe,
		NetworkId: &args.NetworkId,
		Action:    model.PaymentReconcileActionSubscriptionCanceled,
		Evidence:  sub.Id,
		Details:   map[string]any{"invoice": args.InvoiceId},
	}
	if named := sub.Metadata[stripeMetadataNetworkId]; named != "" && named != args.NetworkId.String() {
		// moved to another network since: that one's plan isn't ended here, and trying again changes nothing
		glog.Errorf("[stripe]a refunded subscription names another network than its invoice credited, and goes on\n")
		event.Action = model.PaymentReconcileActionError
		event.Details["error"] = "the subscription of a payment that went back names another network and was not canceled"
	} else if !stripeSubscriptionTerminal(sub.Status) {
		cancelCtx, cancel := context.WithTimeout(ctx, settings.StripeReadTimeout)
		defer cancel()
		if _, err := stripeCancelSubscriptionNow(cancelCtx, sub.Id); err != nil {
			return nil, err
		}
		glog.Infof("[stripe]network %s's subscription %s was canceled: its payment went back\n", args.NetworkId, sub.Id)
	}
	if _, err := model.AddPaymentReconciliationEventOnce(ctx, event); err != nil {
		return nil, fmt.Errorf("the cancellation of subscription %s was not recorded: %w", sub.Id, err)
	}
	clearSubscriptionDetailsCached(ctx, args.NetworkId)
	return result, nil
}

func CancelRefundedStripeSubscriptionPost(
	args *CancelRefundedStripeSubscriptionArgs,
	result *CancelRefundedStripeSubscriptionResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	return nil
}
