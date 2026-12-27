package model

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// What a card payment that went back whole leaves of its plan (owner decision 1627; controller
// stripe_refund_cancel.go cancels the subscription at Stripe once it leaves nothing).

// Whether the reversal of the invoice's payment, which its clawback has just ended at now, ended the
// network's Pro by card: the invoice's paid period still ran, rather than its grace, and no other card
// payment of the network's reaches past now. A second subscription's, or that of a later period, keeps
// the plan. A Pro of another market doesn't, since this subscription isn't what renews it.
func StripeProEndedByReversalInTx(ctx context.Context, tx server.PgTx, networkId server.Id, invoiceId string, now time.Time) (ended bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM subscription_renewal reversed
				WHERE
					reversed.network_id = $1 AND
					reversed.subscription_type = $2 AND
					reversed.market = $3 AND
					reversed.transaction_id = $4 AND
					(reversed.paid_end_time IS NULL OR $5 < reversed.paid_end_time) AND
					NOT EXISTS (
						SELECT 1
						FROM subscription_renewal other
						WHERE
							other.network_id = reversed.network_id AND
							other.subscription_type = reversed.subscription_type AND
							other.market = reversed.market AND
							other.transaction_id IS DISTINCT FROM reversed.transaction_id AND
							$5 < other.end_time AND
							-- a row from before paid_end_time: an earlier one is taken to be in its grace
							CASE
								WHEN other.paid_end_time IS NULL THEN reversed.start_time <= other.start_time
								ELSE $5 < other.paid_end_time
							END
					)
			)
		`,
		networkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketStripe,
		invoiceId,
		now.UTC(),
	).Scan(&ended))
	return
}

// Whether the network's card plan, whose last invoice this is, ended by a payment that went back: the
// invoice's own, or that of the period after it, since an earlier window's grace can outlast a period that
// was cut. One that was won since doesn't count.
func CardPaymentTakenBack(ctx context.Context, networkId server.Id, invoiceId string) (takenBack bool) {
	if invoiceId == "" {
		return false
	}
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM subscription_renewal latest
					INNER JOIN payment_reconciliation_event event ON
						event.network_id = latest.network_id AND
						event.store = latest.market
					INNER JOIN subscription_renewal reversed ON
						reversed.network_id = latest.network_id AND
						reversed.market = latest.market AND
						reversed.transaction_id = event.details::jsonb ->> 'invoice'
					WHERE
						latest.network_id = $1 AND
						latest.transaction_id = $2 AND
						latest.market = $3 AND
						latest.subscription_type IN ($4, $5) AND
						event.action IN ($6, $7) AND
						NOT event.dry_run AND
						event.details::jsonb ->> 'ended' = 'true' AND
						reversed.subscription_type IN ($4, $5) AND
						latest.start_time <= reversed.start_time AND
						LEAST(COALESCE(latest.paid_end_time, latest.end_time), latest.end_time) <= reversed.end_time + interval '2 days' AND
						NOT EXISTS (SELECT 1 FROM stripe_refund won WHERE won.refund_id = $8 || event.evidence)
				)
			`,
			networkId,
			invoiceId,
			SubscriptionMarketStripe,
			SubscriptionTypeSupporter,
			SubscriptionTypeTeam,
			PaymentReconcileActionRefunded,
			PaymentReconcileActionDisputed,
			StripeRefundLedgerDisputeWonPrefix,
		).Scan(&takenBack))
	})
	return
}

// Whether the server canceled the subscription because a payment of it went back. Stripe says of that what
// it says of the customer's own cancellation, and the plan can outlast it: to the end of a period that was
// paid before the cancellation, or of one that a won dispute gave back.
func StripeSubscriptionCanceledForReversal(ctx context.Context, subscriptionId string) (canceled bool) {
	if subscriptionId == "" {
		return false
	}
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM payment_reconciliation_event
					WHERE store = $1 AND action = $2 AND evidence = $3 AND NOT dry_run
				)
			`,
			SubscriptionMarketStripe,
			PaymentReconcileActionSubscriptionCanceled,
			subscriptionId,
		).Scan(&canceled))
	})
	return
}

// Whether a won dispute gave the network back what the invoice paid for. Stripe goes on marking the charge
// disputed, so only this tells that its money stayed. Reuse the caller's PostgreSQL session; nil selects
// the outer acquisition boundary.
func StripePaymentWonBackInConn(connOwner server.PgConn, ctx context.Context, networkId server.Id, invoiceId string) (wonBack bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM payment_reconciliation_event
					WHERE
						store = $1 AND
						action = $2 AND
						network_id = $3 AND
						NOT dry_run AND
						details::jsonb ->> 'invoice' = $4 AND
						details::jsonb ->> 'restored' = 'true'
				)
			`,
			SubscriptionMarketStripe,
			PaymentReconcileActionDisputeWon,
			networkId,
			invoiceId,
		).Scan(&wonBack))
	})
	return
}
