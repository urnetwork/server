// The payment of compute credit that goes back: a refund outside the ledger, or a bank's chargeback, against the credit
// it bought (DESIGN-COMPUTE §9.11, §9.12). A pack, a top-up and a plan's month are the lot of their PaymentIntent; pay
// as you go is the blocks its invoice billed, each with the credit that stood in for one written off before. All of them
// ask one ledger, the stripe_refund rows that Pro's refunds and disputes keep, by the refund's or dispute's own id:
//
//	first time            the lots reversed and the row written, in one transaction
//	again                 nothing, whatever stands by then, so a credit given back after a dispute was won stays
//	after a won close     nothing: the money is ours again. The two take the dispute's lock, so neither misses the other
//	before the credit     what stands is reversed and no row is written, so that the payment's own event, which asks
//	                      what went back once its credit stands (wentBackBefore), and the reconciliation ask again. A
//	                      row that the handlers of plans wrote meanwhile, as matching nothing, isn't taken for done
//
// A plan's month goes back with the Pro that it brought (endTierPro).
//
// A Team's invoice also bought seats, so its row is written by the handler of those (stripeHandleRefundInConn), after its
// blocks. Everything else is a person's own, and written here. The reconciliation finds a refund or a dispute whose event
// never came (reconcileStripeComputeOwn), and reverses it once its run has released its connection, since the compute
// ledger takes its own. A dispute won asks for a person's review once, whoever finds it.

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/stripe/stripe-go/v85"

	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/model"
)

// The reason of a won dispute's event where its credit waits for a person's review.
const stripeDisputeReasonComputeReview = "compute_review"

// A refund, or a dispute that withdrew the funds, of a payment that bought compute credit.
type computeStripeReversal struct {
	// what the ledger of refunds and disputes knows it by: the dispute's id, or the ids of the charge's refunds
	ids        []string
	chargeId   string
	chargeback bool
	// the payment whose lot it reverses, "" for pay as you go
	intentId string
	// the pay-as-you-go invoice and the network whose blocks it billed, "" for a payment with a lot of its own
	invoiceId string
	networkId server.Id
	// the ledger's own refund, which took its credit back when it was made
	byLedger bool
	// a refund that left part of the charge paid: a person settles what the credit keeps
	partial bool
	// a Team's, whose row the handler of its seats writes
	team bool
}

// What reverseOnce did.
type computeStripeReversalOutcome struct {
	// a lot that stood was reversed
	reversed bool
	// the ledger of refunds and disputes has it since this call
	recorded bool
}

// Reverses what the payment of reversal bought, once (see the file header).
func (self *ComputeServerStripe) reverseOnce(ctx context.Context, reversal *computeStripeReversal) (outcome computeStripeReversalOutcome, returnErr error) {
	if !server.SidecarMgC1Linked() {
		return outcome, errComputeStripeInactive
	}
	if len(reversal.ids) == 0 || slices.Contains(reversal.ids, "") || reversal.chargeback && len(reversal.ids) != 1 {
		return outcome, errors.New("compute stripe: a reversal names its refunds or its dispute")
	}
	now, err := self.now()
	if err != nil {
		return outcome, err
	}
	finish := func() {}
	// the whole payment is gone, and no close has given it back
	wentBack := false
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			outcome, finish = computeStripeReversalOutcome{}, func() {}
			won := false
			if reversal.chargeback {
				model.LockStripeDisputeInTx(tx, ctx, reversal.ids[0])
				won = model.StripeDisputeWonInTx(tx, ctx, reversal.ids[0])
			}
			wentBack = !won && !reversal.byLedger && !reversal.partial
			if model.StripeReversalsKnownInTx(tx, ctx, reversal.ids) {
				return
			}
			settled := true
			if wentBack {
				outcome.reversed, settled, finish = self.reverseInTx(tx, ctx, reversal, now)
			}
			if reversal.team || !settled {
				return
			}
			action := model.PaymentReconcileActionRefunded
			if reversal.chargeback {
				action = model.PaymentReconcileActionDisputed
			}
			for _, id := range reversal.ids {
				if model.AddComputeStripeReversalInTx(tx, ctx, id, reversal.chargeId, action) {
					outcome.recorded = true
				}
			}
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(failed error) {
		returnErr = fmt.Errorf("compute stripe: the reversal of %s: %w", reversal.chargeId, failed)
	})
	if returnErr != nil {
		return computeStripeReversalOutcome{}, returnErr
	}
	finish()
	if outcome.recorded && reversal.partial && !reversal.byLedger {
		sidecarcontroller.ComputeRaiseAlarm(self.deps.Env(), ComputeAlarmPurchaseRefundPartial)
	}
	if wentBack && reversal.intentId != "" {
		// asked at a repeat too, whose first may have failed here
		returnErr = self.endTierPro(ctx, reversal.intentId)
	}
	return outcome, returnErr
}

// Ends the Pro of the period that intentId paid for, where that is a plan's month, as a store's refund does
// (compute_tier_pro.go; server/PRO-GRANT-CYCLE.md). An upgrade's invoice brought no Pro of its own, so its reversal
// leaves the month's. Done once, however often told.
func (self *ComputeServerStripe) endTierPro(ctx context.Context, intentId string) error {
	lot, err := self.lotOf(ctx, intentId)
	if err != nil || lot == nil || lot.Kind != sidecarmodel.ComputeLotKindSubscription {
		return err
	}
	client, err := self.client()
	if err != nil {
		return err
	}
	invoiceIds := []string{}
	params := &stripe.InvoicePaymentListParams{Payment: &stripe.InvoicePaymentListPaymentParams{
		Type: stripe.String("payment_intent"), PaymentIntent: stripe.String(intentId),
	}}
	for payment, err := range client.V1InvoicePayments.List(ctx, params).All(ctx) {
		if err != nil {
			return fmt.Errorf("compute stripe: the invoice that %s paid: %w", intentId, err)
		}
		if payment.Invoice != nil && payment.Invoice.ID != "" {
			invoiceIds = append(invoiceIds, payment.Invoice.ID)
		}
	}
	_, err = ComputeTierEndPro(ctx, invoiceIds...)
	return err
}

// Reverses the lots of reversal's payment in tx. settled is false while its credit is not written whole. Raises its errors.
func (self *ComputeServerStripe) reverseInTx(tx server.PgTx, ctx context.Context, reversal *computeStripeReversal, now time.Time) (reversed bool, settled bool, finish func()) {
	env := self.deps.Env()
	if reversal.invoiceId != "" {
		answer, finish, err := sidecarcontroller.ComputePaygoReverseInvoiceInTx(env, ctx, core.DbTxOf(tx), self.deps.Ledger, reversal.networkId, reversal.invoiceId, reversal.chargeback, now)
		server.Raise(err)
		return answer.Reversed, answer.Settled, finish
	}
	answer, finish, err := sidecarcontroller.ComputeReverseLotInTx(env, ctx, core.DbTxOf(tx), self.deps.Ledger, &sidecarcontroller.ComputeReverseRequest{
		Market: sidecarmodel.ComputeMarketStripe, MarketRef: reversal.intentId, Chargeback: reversal.chargeback,
	}, now)
	server.Raise(err)
	return answer.Reversed, answer.Lot != nil, finish
}

// The refunds of a charge.
type computeStripeRefunds struct {
	// what the ledger of refunds and disputes knows them by
	ids []string
	// what they gave back, or will
	cents int64
	// each of them is one the compute ledger made itself: its metadata names compute_refund
	byLedger bool
}

// The refunds of chargeId as Stripe lists them now. A charge it lists none for is known by its own id.
func (self *ComputeServerStripe) refundsOf(ctx context.Context, client *stripe.Client, chargeId string) (*computeStripeRefunds, error) {
	params := &stripe.RefundListParams{Charge: stripe.String(chargeId)}
	params.Limit = stripe.Int64(self.settings.RefundListMaxCount)
	refunds := &computeStripeRefunds{byLedger: true}
	for refund, err := range client.V1Refunds.List(ctx, params).All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("compute stripe: the refunds of %s: %w", chargeId, err)
		}
		refunds.ids = append(refunds.ids, refund.ID)
		refunds.byLedger = refunds.byLedger && refund.Metadata[ComputeStripeMetadataRefund] != ""
		if !stripeRefundReturnedNothing(string(refund.Status)) {
			refunds.cents += refund.Amount
		}
		if self.settings.RefundListMaxCount <= int64(len(refunds.ids)) {
			break
		}
	}
	if len(refunds.ids) == 0 {
		return &computeStripeRefunds{ids: []string{"charge/" + chargeId}}, nil
	}
	return refunds, nil
}

// charge.refunded of charge, on the payment that reversal names: its refunds told, and reversed once. An event can come
// after a later refund of the same charge, so what went back is the larger of what it says and what Stripe lists.
func (self *ComputeServerStripe) refundedOnce(ctx context.Context, client *stripe.Client, charge *computeStripeEventObject, reversal *computeStripeReversal) error {
	refunds, err := self.refundsOf(ctx, client, charge.Id)
	if err != nil {
		return err
	}
	reversal.ids, reversal.chargeId, reversal.byLedger = refunds.ids, charge.Id, refunds.byLedger
	reversal.partial = charge.Amount <= 0 || max(charge.AmountRefunded, refunds.cents) < charge.Amount
	_, err = self.reverseOnce(ctx, reversal)
	return err
}

// A dispute of a person's own compute credit closed won, by its event: a person reviews what it took, and gives it back.
func (self *ComputeServerStripe) disputeWonOnce(ctx context.Context, disputeId string, chargeId string) (returnErr error) {
	server.HandleError(func() {
		self.disputeWonInConn(nil, ctx, disputeId, chargeId, stripeDisputeWonWebhookAudit)
	}, func(failed error) {
		returnErr = fmt.Errorf("compute stripe: the won dispute %s: %w", disputeId, failed)
	})
	return returnErr
}

// Records once that a dispute of a person's own compute credit was won, which no later event of it reverses, and alarms
// for the review. handled is false where the ledger had it. Reuse the caller's PostgreSQL session; nil selects the outer
// acquisition boundary. Raises its errors.
func (self *ComputeServerStripe) disputeWonInConn(connOwner server.PgConn, ctx context.Context, disputeId string, chargeId string, audit stripeDisputeWonAudit) (handled bool) {
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		model.LockStripeDisputeInTx(tx, ctx, disputeId)
		handled = model.AddComputeStripeReversalInTx(tx, ctx, model.StripeRefundLedgerDisputeWonPrefix+disputeId, chargeId, model.PaymentReconcileActionDisputeWon)
		if !handled {
			return
		}
		runId := audit.runId
		if runId == (server.Id{}) {
			runId = server.NewId()
		}
		server.Raise(model.AddPaymentReconciliationEventInTx(tx, ctx, &model.PaymentReconciliationEvent{
			RunId: runId, Store: model.SubscriptionMarketStripe, Action: model.PaymentReconcileActionDisputeWon, Evidence: disputeId,
			Details: map[string]any{"charge": chargeId, "source": audit.source, "restored": false, "reason": stripeDisputeReasonComputeReview},
		}))
	}, server.TxReadCommitted, server.OptNoRetry())
	if handled {
		countStripeDisputeWon(audit.source, false)
		self.disputeWon()
	}
	return handled
}

// The network whose own compute credit a payment bought, by the lot of its PaymentIntent, or by the pay-as-you-go invoice
// it paid, "" for one not known, where no plan was credited for that. Read from the ledger's tables in this same
// database. Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func computeStripeOwnNetworkInConn(connOwner server.PgConn, ctx context.Context, intentId string, invoiceId string) (networkId server.Id, own bool) {
	if !server.SidecarMgC1Linked() {
		return
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id FROM compute_lot WHERE market = $1 AND market_ref = $2 AND $2 <> ''
				UNION ALL
				SELECT network_id FROM compute_paygo_usage WHERE invoice_id = $3 AND $3 <> ''
					AND NOT EXISTS (SELECT 1 FROM stripe_invoice WHERE stripe_invoice.invoice_id = $3)
				LIMIT 1
			`,
			int16(sidecarmodel.ComputeMarketStripe),
			intentId,
			invoiceId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId))
				own = true
			}
		})
	})
	return
}

// Whether a card ever bought compute credit here, without which no charge can have paid for any. Reuse the caller's
// PostgreSQL session; nil selects the outer acquisition boundary.
func computeStripeSoldInConn(connOwner server.PgConn, ctx context.Context) (sold bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM compute_lot WHERE market = $1)`,
			int16(sidecarmodel.ComputeMarketStripe),
		).Scan(&sold))
	})
	return
}

// ----- the reconciliation -----

// Takes a refund or a dispute of a person's own compute credit out of the refund leg, whose gate knows plans and data
// packs alone and would record it as matching nothing, for good. It is settled once the run is over
// (stripeComputeReversalSettle). One whose credit isn't written yet is left alone, and read again by the next run, since
// the credit can still come. taken false leaves the charge to the gate; done false is a budget that ran out before
// anything was acted on.
func (self *paymentReconcileRun) reconcileStripeComputeOwn(charge *StripeEventChargeObject, found *stripeComputeReversal) (taken bool, done bool) {
	store := model.SubscriptionMarketStripe
	ctx := self.clientSession.Ctx
	if !server.SidecarMgC1Linked() || charge.PaymentIntent == "" {
		return false, true
	}
	networkId, own := computeStripeOwnNetworkInConn(self.connOwner, ctx, charge.PaymentIntent, "")
	if own {
		found.own.intentId = charge.PaymentIntent
	} else if computeStripeMarked(charge.Metadata) {
		if !found.own.byLedger {
			return true, true
		}
		found.own.intentId = charge.PaymentIntent
	} else {
		if !computeStripeSoldInConn(self.connOwner, ctx) {
			return false, true
		}
		if !self.spend(store) {
			return true, false
		}
		invoice, err := paymentReconcileStoreCall(self, store, func() (*computeStripePaidInvoice, error) {
			return computeStripeProcess().invoicePaidBy(ctx, charge.PaymentIntent)
		})
		if err != nil {
			self.record(
				store,
				model.PaymentReconcileActionError,
				nil,
				found.reversalId,
				map[string]any{"error": err.Error(), "leg": paymentReconcileLegRefunds, "charge": charge.Id},
			)
			return true, true
		}
		if invoice == nil || invoice.team {
			return false, true
		}
		if !invoice.paygo {
			// a plan's month whose credit isn't written yet
			return true, true
		}
		networkId = invoice.networkId
		found.own.invoiceId, found.own.networkId = invoice.id, invoice.networkId
	}
	found.networkId = networkId
	if self.dryRun {
		if !found.own.byLedger && !found.own.partial {
			self.record(store, model.PaymentReconcileActionWouldEnd, &networkId, found.reversalId, found.details)
		}
		return true, true
	}
	self.stripeCompute = append(self.stripeCompute, found)
	return true, true
}
