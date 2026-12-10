package model

// Reads of the stripe_refund ledger, the idempotency ledger of Stripe refunds
// and disputes (controller stripeHandleRefund): one row per refund or dispute
// id that was processed, with the outcome the processing stamped on it.

import (
	"context"

	"github.com/urnetwork/server"
)

// The reason a refund or dispute of a subscription invoice's charge is
// refund_unmatched when the stripe_invoice ledger did not hold the invoice:
// nothing was credited yet, so nothing was clawed back.
const StripeRefundReasonInvoiceNotCredited = "invoice_not_credited"

// The ledger key of a won dispute is this prefix and the dispute id
// (controller stripeHandleDisputeClosed): the dispute id alone keys its
// clawback.
const StripeRefundLedgerDisputeWonPrefix = "won/"

// GetStripeRefundLedgerActionInConn is the outcome the ledger recorded for a
// refund or dispute id (refunded, disputed, refund_unmatched, a gift
// outcome, or "" for a row with none stamped). ok is false when the ledger
// has no row for it: nothing processed it yet.
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetStripeRefundLedgerActionInConn(connOwner server.PgConn,
	ctx context.Context,
	refundId string,
) (action string, ok bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT COALESCE(action, '') FROM stripe_refund
			WHERE refund_id = $1
			`,
			refundId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&action))
				ok = true
			}
		})
	})
	return
}

// A refund or a dispute that took a Stripe invoice's payment back before the
// invoice was credited.
type StripeInvoiceReversal struct {
	// the refund or dispute id: its stripe_refund ledger key
	ReversalId string
	ChargeId   string
}

// GetStripeInvoiceReversalInTx reads, in the caller's transaction, a refund or
// a dispute the stripe_refund ledger processed against the invoice while the
// invoice was not credited (refund_unmatched, invoice_not_credited) and that
// took its payment back: a refund that left none of the charge paid (not
// partial), or a dispute that withdrew the funds (an inquiry is never
// processed) and was not won since. The ledger row's event carries the
// invoice and whether the refund was partial. nil when there is none: a
// partial refund keeps what the charge bought paid for, and a won dispute
// gave the money back. Under LockStripeInvoiceInTx it reads every refund of
// the invoice that committed before the lock was taken.
func GetStripeInvoiceReversalInTx(
	tx server.PgTx,
	ctx context.Context,
	invoiceId string,
) *StripeInvoiceReversal {
	return getStripeInvoiceReversal(ctx, tx, invoiceId)
}

// GetStripeInvoiceReversalInConn is GetStripeInvoiceReversalInTx on a
// connection.
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetStripeInvoiceReversalInConn(connOwner server.PgConn,
	ctx context.Context,
	invoiceId string,
) (reversal *StripeInvoiceReversal) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		reversal = getStripeInvoiceReversal(ctx, conn, invoiceId)
	})
	return
}

// The first reversal of the invoice (GetStripeInvoiceReversalInTx), on a
// connection or in a transaction. The unmatched refunds of the stripe store
// are few, so the index on (store, action, event_time) bounds the read.
func getStripeInvoiceReversal(
	ctx context.Context,
	conn server.PgCanQuery,
	invoiceId string,
) (reversal *StripeInvoiceReversal) {
	if invoiceId == "" {
		return nil
	}
	result, err := conn.Query(
		ctx,
		`
		SELECT ledger.refund_id, ledger.charge_id
		FROM payment_reconciliation_event event
		INNER JOIN stripe_refund ledger ON ledger.refund_id = event.evidence
		WHERE event.store = $1
		  AND event.action = $2
		  AND NOT event.dry_run
		  AND event.details::jsonb ->> 'reason' = $3
		  AND event.details::jsonb ->> 'invoice' = $4
		  AND COALESCE(event.details::jsonb ->> 'partial', '') <> 'true'
		  AND NOT EXISTS (
			SELECT 1 FROM stripe_refund won
			WHERE won.refund_id = $5 || ledger.refund_id
		  )
		ORDER BY event.event_time ASC, event.event_id ASC
		LIMIT 1
		`,
		SubscriptionMarketStripe,
		PaymentReconcileActionRefundUnmatched,
		StripeRefundReasonInvoiceNotCredited,
		invoiceId,
		StripeRefundLedgerDisputeWonPrefix,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			reversal = &StripeInvoiceReversal{}
			server.Raise(result.Scan(&reversal.ReversalId, &reversal.ChargeId))
		}
	})
	return
}
