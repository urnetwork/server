package model

// Reads of the stripe_refund ledger, the idempotency ledger of Stripe refunds
// and disputes (controller stripeHandleRefund): one row per refund or dispute
// id that was processed, with the outcome the processing stamped on it.

import (
	"context"

	"github.com/urnetwork/server"
)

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
