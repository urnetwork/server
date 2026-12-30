package model

// Reads of the stripe_refund ledger, the idempotency ledger of Stripe refunds
// and disputes (controller stripeHandleRefund): one row per refund or dispute
// id that was processed, with the outcome the processing stamped on it.

import (
	"context"
	"time"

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

// The ledger key of a gift order's lost dispute is this prefix and the
// dispute id (controller stripeHandleGiftDisputeClosed).
const StripeRefundLedgerDisputeLostPrefix = "lost/"

// A dispute whose clawback the stripe_refund ledger holds: its funds were
// withdrawn and it took back what its charge bought (the ledger action
// disputed: a subscription's window, a data pack's codes and balances, a gift
// order's unredeemed codes).
type StripeDisputeClawback struct {
	DisputeId string
	ChargeId  string
	// when the clawback was processed
	ProcessTime time.Time
}

// ListStripeDisputeClawbacksAwaitingCloseInConn lists the disputes whose
// clawback the ledger holds, processed at or after since, whose close nothing
// has recorded yet: no won close (the won/ key, which a won close writes once
// whatever it restores), no gift order's lost close (the lost/ key), and no
// dispute_closed record (a close that gives nothing back, which the payment
// reconciliation's won-dispute pass records once). At most limit, the oldest
// clawback first; more is true when others are left. The hourly reconciliation
// reads each one's status from Stripe (controller
// payment_reconcile_stripe_dispute_won.go). The ledger holds a row per refund
// or dispute ever processed, so the read is small.
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func ListStripeDisputeClawbacksAwaitingCloseInConn(connOwner server.PgConn,
	ctx context.Context,
	since time.Time,
	limit int,
) (clawbacks []*StripeDisputeClawback, more bool) {
	if limit <= 0 {
		return nil, false
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT ledger.refund_id, ledger.charge_id, ledger.process_time
			FROM stripe_refund ledger
			WHERE ledger.action = $1
			  AND $2 <= ledger.process_time
			  AND NOT EXISTS (
				SELECT 1 FROM stripe_refund closed
				WHERE closed.refund_id = $3 || ledger.refund_id
				   OR closed.refund_id = $4 || ledger.refund_id
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM payment_reconciliation_event event
				WHERE event.store = $5
				  AND event.action = $6
				  AND event.evidence = ledger.refund_id
				  AND NOT event.dry_run
				  AND $2 <= event.event_time
			  )
			ORDER BY ledger.process_time, ledger.refund_id
			LIMIT $7
			`,
			PaymentReconcileActionDisputed,
			since,
			StripeRefundLedgerDisputeWonPrefix,
			StripeRefundLedgerDisputeLostPrefix,
			SubscriptionMarketStripe,
			PaymentReconcileActionDisputeClosed,
			limit+1,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				clawback := &StripeDisputeClawback{}
				server.Raise(result.Scan(&clawback.DisputeId, &clawback.ChargeId, &clawback.ProcessTime))
				clawbacks = append(clawbacks, clawback)
			}
		})
	})
	if limit < len(clawbacks) {
		clawbacks = clawbacks[:limit]
		more = true
	}
	return
}

// Whether the ledger holds the won close of the dispute (the won/ key), in the
// caller's transaction: a won close was processed, whatever it restored. The
// caller holds the dispute's lock (LockStripeDisputeInTx), so a close still in
// flight has committed or not begun.
func StripeDisputeWonInTx(tx server.PgTx, ctx context.Context, disputeId string) (won bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM stripe_refund WHERE refund_id = $1)`,
		StripeRefundLedgerDisputeWonPrefix+disputeId,
	).Scan(&won))
	return
}

// LockStripeDisputeInTx serializes the processing of one Stripe dispute, in
// the caller's ReadCommitted transaction until it ends: its clawback
// (controller stripeHandleRefundInConn, from a funds webhook or the refund
// leg's dispute listing) and its close (charge.dispute.closed, or the payment
// reconciliation's won-dispute pass). It is a purchase lock, as a Play
// purchase's credit and end paths take one (LockPlaySubscriptionPurchaseInTx).
// Each of the two reads the other's ledger rows and events after it: a close
// that comes while the clawback is in flight waits for it and gives back what
// it took, and a clawback that comes while a won close is in flight waits and
// finds it, so it takes nothing (StripeDisputeWonInTx). Before, neither saw
// the other's uncommitted rows: the close found nothing to give back and
// recorded the dispute won, the clawback committed after it, and the won
// close's ledger key kept the window or the codes cut for good.
//
// It is the transaction's first lock, before any network's payment lock
// (LockPaymentNetworkInTx) the clawback or the restore takes, since a data
// pack's or a gift order's dispute reaches networks read in the transaction.
// Nothing takes it after a network's lock, so it never waits in a cycle.
func LockStripeDisputeInTx(tx server.PgTx, ctx context.Context, disputeId string) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		StripeDisputeLockKey(disputeId),
	))
}

// The advisory lock key of a dispute (LockStripeDisputeInTx).
func StripeDisputeLockKey(disputeId string) string {
	return "stripe-dispute:" + disputeId
}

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

// Whether the ledger holds every one of the refund or dispute ids of compute
// credit, in the caller's transaction: they were all processed. false for
// none. A row that says that its charge matched nothing doesn't count: the
// handlers of plans wrote it, who know no compute credit, as of a payment
// that went back before its credit was written.
func StripeReversalsKnownInTx(tx server.PgTx, ctx context.Context, reversalIds []string) (known bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`
		SELECT 0 < cardinality($1::text[]) AND NOT EXISTS (
			SELECT 1 FROM unnest($1::text[]) reversal(id)
			WHERE NOT EXISTS (
				SELECT 1 FROM stripe_refund
				WHERE refund_id = reversal.id AND action IS DISTINCT FROM $2
			)
		)
		`,
		reversalIds,
		PaymentReconcileActionRefundUnmatched,
	).Scan(&known))
	return
}

// Records in the caller's transaction that a refund or dispute of compute
// credit was processed, or a won close under its won/ key, and whether it is
// new to the ledger, or was there as one that matched nothing. The row names
// no network: what reads the ledger by network looks for a plan's refund,
// which this is not.
func AddComputeStripeReversalInTx(tx server.PgTx, ctx context.Context, reversalId string, chargeId string, action string) (added bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO stripe_refund (refund_id, charge_id, action)
		VALUES ($1, $2, $3)
		ON CONFLICT (refund_id) DO UPDATE SET action = EXCLUDED.action
		WHERE stripe_refund.action = $4
		`,
		reversalId,
		chargeId,
		action,
		PaymentReconcileActionRefundUnmatched,
	))
	return tag.RowsAffected() != 0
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
// gave the money back. It reads every refund of the invoice that committed
// before the read.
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
