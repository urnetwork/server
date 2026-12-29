package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A Team's card payment that went back (owner decision 1603): what stripeHandleRefundInConn and
// stripeRestoreWonDisputeInConn read of it before their transactions. model/team_card_refund_model.go
// says what ends and what comes back.
//
//	refund in full, chargeback   what the payment paid for ends at once: the period, or the seats added
//	                             inside it, and the compute credit the invoice billed
//	partial refund, inquiry      nothing ends
//	chargeback won               what it took comes back, to the end of the time paid for. Compute
//	                             credit waits for a person's review, as every won compute dispute does
//	before the invoice's credit  nothing is credited (stripeCreditTeamInvoicePaidInTx)
//
// When the period's payment goes back, or nothing of the plan is left, its subscription is canceled at
// Stripe, as Pro's is (stripe_refund_cancel.go): seats added by a payment of their own stay to the
// period's end. While it goes on, its next paid invoice starts a period with all its seats.

// The Team payment of the invoice, whose reversal is about to be handled, with its subscription and its
// seats, nil for any other invoice. The seats are brought to what Stripe bills first, since added ones
// come with an event of their own (stripeSyncTeamSeatsInConn). An error means that Stripe or the
// database could not be read, and nothing was ended.
func stripeReversedTeamPaymentInConn(connOwner server.PgConn, clientSession *session.ClientSession, reversalId string, invoiceId string) (*model.TeamCardPayment, error) {
	if !server.SidecarMg6Linked() {
		return nil, nil
	}
	ctx := clientSession.Ctx
	payment := model.GetTeamCardPaymentInConn(connOwner, ctx, invoiceId)
	if payment == nil {
		return nil, nil
	}
	now := stripeDunningNow().UTC()
	if _, processed := model.GetStripeRefundLedgerActionInConn(connOwner, ctx, reversalId); processed || !now.Before(payment.EndTime) {
		// nothing is left to end, so nothing is read
		return payment, nil
	}
	credit, err := stripeResolveInvoiceCredit(invoiceId, clientSession)
	if err != nil {
		return nil, err
	}
	if credit == nil || credit.team == nil || credit.networkId != payment.NetworkId {
		return nil, fmt.Errorf("team invoice %s names another payment than was credited", invoiceId)
	}
	payment.SubscriptionRef = credit.subscriptionId
	switch {
	case payment.Added:
		payment.SeatCount = credit.team.addedSeatCount
	case credit.team.seats != nil:
		payment.SeatCount = credit.team.seats.seatCount
	}
	sub, err := stripeDunningFetchSubscription(ctx, credit.subscriptionId, stripeDunningSettingsFunc())
	if err != nil {
		return nil, err
	}
	if !stripeTeamMarked(sub.Metadata) || sub.Metadata[stripeMetadataNetworkId] != payment.NetworkId.String() {
		return nil, fmt.Errorf("team invoice %s: its subscription does not name its network", invoiceId)
	}
	if _, err := stripeSyncTeamSeatsInConn(connOwner, ctx, payment.NetworkId, sub, nil, now); err != nil {
		return nil, err
	}
	return payment, nil
}

// Ends in the clawback's transaction what the invoice's Team payment paid for, and keeps in details what
// that was. team is false for an invoice that is no Team's.
func stripeEndTeamPaymentInTx(ctx context.Context, tx server.PgTx, invoiceId string, payment *model.TeamCardPayment, details map[string]any) (team bool, endedNetworkIds []server.Id) {
	if !server.SidecarMg6Linked() || model.GetTeamCardPaymentWithQuery(ctx, tx, invoiceId) == nil {
		return false, nil
	}
	if payment == nil {
		// credited since it was read: the next delivery reads it
		server.Raise(fmt.Errorf("team invoice %s was credited while its payment went back", invoiceId))
	}
	end, err := model.EndTeamCardPaymentInTx(ctx, tx, payment, stripeDunningNow())
	if err != nil && !errors.Is(err, model.ErrPaymentNetworkNotFound) {
		server.Raise(err)
	}
	details["ended"] = end != nil
	if end == nil {
		return true, nil
	}
	details["team"] = end
	if end.Cancels {
		scheduleCancelRefundedStripeSubscriptionInTx(ctx, tx, payment.NetworkId, invoiceId, nil)
	}
	return true, []server.Id{payment.NetworkId}
}

// Whether the invoice billed blocks of compute credit to the network, read from the ledger's table in
// this same database. Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func stripeInvoiceBilledComputeInConn(connOwner server.PgConn, ctx context.Context, networkId server.Id, invoiceId string) (billed bool) {
	if !server.SidecarMgC1Linked() || invoiceId == "" {
		return false
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM compute_paygo_usage WHERE network_id = $1 AND invoice_id = $2)`,
			networkId,
			invoiceId,
		).Scan(&billed))
	})
	return
}

// The invoice that the payment intent paid, "" for none. Charges name theirs only before API version
// 2025-03-31; since then an invoice lists its payments, and this read is pinned to such a version
// (stripePinnedVersionHeader).
func stripeInvoiceIdForPaymentIntent(ctx context.Context, paymentIntentId string) (string, error) {
	query := url.Values{
		"payment[type]":           []string{"payment_intent"},
		"payment[payment_intent]": []string{paymentIntentId},
		"limit":                   []string{"1"},
	}
	readCtx, cancel := context.WithTimeout(ctx, stripeDunningSettingsFunc().StripeReadTimeout)
	defer cancel()
	type invoicePaymentList struct {
		Data []*struct {
			Invoice json.RawMessage `json:"invoice"`
		} `json:"data"`
	}
	list, err := server.HttpGetRequireStatusOk[*invoicePaymentList](
		readCtx,
		fmt.Sprintf("%s/v1/invoice_payments?%s", stripeApiBaseUrl, query.Encode()),
		stripePinnedVersionHeader,
		server.ResponseJsonObject[*invoicePaymentList],
	)
	if err != nil {
		if stripeReadRefused(err) {
			glog.Warningf("[sub]payment intent %s: the invoice it paid could not be read, so it reads as none: %s\n", paymentIntentId, err)
			return "", nil
		}
		return "", fmt.Errorf("failed to fetch the invoice of payment intent %s: %w", paymentIntentId, err)
	}
	if list != nil {
		for _, payment := range list.Data {
			if payment != nil {
				if invoiceId := stripeIdFromRaw(payment.Invoice); invoiceId != "" {
					return invoiceId, nil
				}
			}
		}
	}
	return "", nil
}

// ----- the reconciliation -----

// A reversal of a payment that bought compute credit, found by the reconciliation. The compute ledger
// takes connections of its own, which the run's pinned session may not, so it is handled once the run has
// released its lock; the ledger of reversals has it only then, so a run that stops before finds it again.
type stripeComputeReversal struct {
	networkId server.Id
	charge    *StripeEventChargeObject
	invoiceId string

	reversalId string
	action     string
	amount     int
	details    map[string]any

	// a person's own compute credit, nil for a Team's invoice (reconcileStripeComputeOwn)
	own *computeStripeReversal
}

// Handles the reversals a run left, through the webhook's gate. One that fails, or panics, leaves the
// others to go on, and is read again by the next run.
func stripeComputeReversalSettle(clientSession *session.ClientSession, runId server.Id, reversals []*stripeComputeReversal) {
	for _, reversal := range reversals {
		var endedNetworkIds []server.Id
		var err error
		server.HandleError(func() {
			if reversal.own != nil {
				var outcome computeStripeReversalOutcome
				if outcome, err = computeStripeProcess().reverseOnce(clientSession.Ctx, reversal.own); outcome.reversed {
					endedNetworkIds = []server.Id{reversal.networkId}
				}
				return
			}
			_, endedNetworkIds, err = stripeHandleRefundInConn(
				nil,
				clientSession,
				reversal.reversalId,
				reversal.charge.Id,
				reversal.invoiceId,
				reversal.charge.PaymentIntent,
				reversal.action,
				"reconcile",
				reversal.amount,
				false,
			)
		}, func(panicked error) {
			err = panicked
		})
		event := &model.PaymentReconciliationEvent{
			RunId: runId, Store: model.SubscriptionMarketStripe, NetworkId: &reversal.networkId, Action: model.PaymentReconcileActionEnded,
			Evidence: reversal.reversalId, Details: reversal.details,
		}
		if err != nil {
			// the evidence names a customer's purchase, so it goes to the audit row and never to the log
			glog.Errorf("[reconcile]stripe: a payment that went back was not settled: %s\n", err)
			event.Action = model.PaymentReconcileActionError
			event.Details["error"] = fmt.Sprint(err)
		} else if len(endedNetworkIds) == 0 {
			continue
		}
		if err := model.AddPaymentReconciliationEvent(clientSession.Ctx, event); err != nil {
			glog.Errorf("[reconcile]stripe: could not record a payment's %s event: %s\n", event.Action, err)
		}
	}
}
