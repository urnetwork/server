package model

// Storage for the hourly payment reconciliation's paged legs
// (controller/payment_reconcile_budget.go): the checkpoint each paged leg
// leaves at the end of a run, and the renewal pages the renewal legs walk in a
// stable order. A paged leg whose work is larger than its per-run API budget
// continues from its checkpoint at the next run instead of starting again at
// the same place, so no store object waits behind others for good.
//
// A checkpoint is a payment_reconciliation_event row (action checkpoint,
// evidence the leg's name, details the leg's cursor and counts), so it needs no
// table of its own and is read back like the other bounded retries of the
// reconciler. Only real runs write one and only they are read: a dry run
// starts from the real checkpoint and leaves it as it is. A run writes one
// only when it leaves work for the next or ends the work a run left: a leg that
// completes its pass or cycle in every run writes none.
//
// Also the check the customer.subscription.deleted webhook makes before it
// asks Stripe which windows to end (NetworkHasOpenSubscriptionRenewal).

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A paged leg's progress at the end of a run: where its next run continues,
// with the leg's counts for the operator. Evidence is the leg's name; written
// by a real run that leaves work for the next, or ends the work a run left.
const PaymentReconcileActionCheckpoint = "checkpoint"

// GetPaymentReconcileCheckpointInConn reads the details of the store leg's
// latest real checkpoint, as written. ok = false when the leg has none. Reuse
// the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetPaymentReconcileCheckpointInConn(connOwner server.PgConn,
	ctx context.Context,
	store string,
	leg string,
) (detailsJson string, ok bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT COALESCE(details, '')
			FROM payment_reconciliation_event
			WHERE store = $1
			  AND action = $2
			  AND evidence = $3
			  AND NOT dry_run
			ORDER BY event_time DESC
			LIMIT 1
			`,
			store,
			PaymentReconcileActionCheckpoint,
			leg,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&detailsJson))
				ok = true
			}
		})
	})
	return
}

// The Stripe renewal leg's position in its cycle: the last (network, invoice)
// pair it examined. The zero value is the start of a cycle.
type ReconcileStripeRenewalCursor struct {
	NetworkId     server.Id
	TransactionId string
}

func (self ReconcileStripeRenewalCursor) IsStart() bool {
	return self.TransactionId == ""
}

// GetReconcileStripeRenewalPageInConn reads the open Stripe supporter windows
// (end after now) of networks that still exist, one per (network, invoice)
// pair after the cursor: the pair's latest window, as the reconciler examines
// it. Pairs come in (network, invoice) order, which no repair changes, so a
// cycle reaches each open pair once, and a pair that opens behind the cursor
// waits for the next cycle. Bounded by limit. Reuse the caller's PostgreSQL
// session; nil selects the outer acquisition boundary.
func GetReconcileStripeRenewalPageInConn(connOwner server.PgConn,
	ctx context.Context,
	now time.Time,
	after ReconcileStripeRenewalCursor,
	limit int,
) []*ReconcileSubscriptionRenewal {
	renewals := []*ReconcileSubscriptionRenewal{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT DISTINCT ON (renewal.network_id, renewal.transaction_id)
			       renewal.network_id, renewal.start_time, renewal.end_time,
			       COALESCE(renewal.purchase_token, ''), renewal.transaction_id,
			       renewal.paid_end_time
			FROM subscription_renewal renewal
			INNER JOIN network ON network.network_id = renewal.network_id
			WHERE renewal.market = $1
			  AND renewal.subscription_type = $2
			  AND renewal.end_time > $3
			  AND renewal.transaction_id IS NOT NULL
			  AND renewal.transaction_id <> ''
			  AND (NOT $4 OR (renewal.network_id, renewal.transaction_id) > ($5::uuid, $6::varchar))
			ORDER BY renewal.network_id, renewal.transaction_id, renewal.end_time DESC, renewal.start_time DESC
			LIMIT $7
			`,
			SubscriptionMarketStripe,
			SubscriptionTypeSupporter,
			now,
			!after.IsStart(),
			after.NetworkId,
			after.TransactionId,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				renewal := &ReconcileSubscriptionRenewal{}
				server.Raise(result.Scan(
					&renewal.NetworkId,
					&renewal.StartTime,
					&renewal.EndTime,
					&renewal.PurchaseToken,
					&renewal.TransactionId,
					&renewal.PaidEndTime,
				))
				renewals = append(renewals, renewal)
			}
		})
	})
	return renewals
}

// CountReconcileStripeRenewalsAfterInConn counts the open (network, invoice)
// pairs GetReconcileStripeRenewalPageInConn would still serve after the cursor:
// the rest of the cycle. Reuse the caller's PostgreSQL session; nil selects the
// outer acquisition boundary.
func CountReconcileStripeRenewalsAfterInConn(connOwner server.PgConn,
	ctx context.Context,
	now time.Time,
	after ReconcileStripeRenewalCursor,
) (count int) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT count(*) FROM (
				SELECT DISTINCT renewal.network_id, renewal.transaction_id
				FROM subscription_renewal renewal
				INNER JOIN network ON network.network_id = renewal.network_id
				WHERE renewal.market = $1
				  AND renewal.subscription_type = $2
				  AND renewal.end_time > $3
				  AND renewal.transaction_id IS NOT NULL
				  AND renewal.transaction_id <> ''
				  AND (NOT $4 OR (renewal.network_id, renewal.transaction_id) > ($5::uuid, $6::varchar))
			) pairs
			`,
			SubscriptionMarketStripe,
			SubscriptionTypeSupporter,
			now,
			!after.IsStart(),
			after.NetworkId,
			after.TransactionId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&count))
			}
		})
	})
	return
}

// GetReconcilePlayRenewalPageInConn reads the Google Play supporter purchases
// with a window that ended after minEndTime, on networks that still exist, one
// per purchase token after afterPurchaseToken ("" is the start of a cycle):
// the token's latest window, as the reconciler examines it. Tokens come in
// order, so a cycle reaches each one once. Bounded by limit. Reuse the
// caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetReconcilePlayRenewalPageInConn(connOwner server.PgConn,
	ctx context.Context,
	minEndTime time.Time,
	afterPurchaseToken string,
	limit int,
) []*ReconcileSubscriptionRenewal {
	renewals := []*ReconcileSubscriptionRenewal{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT DISTINCT ON (renewal.purchase_token)
			       renewal.network_id, renewal.start_time, renewal.end_time,
			       renewal.purchase_token, COALESCE(renewal.transaction_id, ''),
			       renewal.paid_end_time
			FROM subscription_renewal renewal
			INNER JOIN network ON network.network_id = renewal.network_id
			WHERE renewal.market = $1
			  AND renewal.subscription_type = $2
			  AND renewal.end_time > $3
			  AND renewal.purchase_token IS NOT NULL
			  AND renewal.purchase_token > $4
			ORDER BY renewal.purchase_token, renewal.end_time DESC, renewal.start_time DESC
			LIMIT $5
			`,
			SubscriptionMarketGoogle,
			SubscriptionTypeSupporter,
			minEndTime,
			afterPurchaseToken,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				renewal := &ReconcileSubscriptionRenewal{}
				server.Raise(result.Scan(
					&renewal.NetworkId,
					&renewal.StartTime,
					&renewal.EndTime,
					&renewal.PurchaseToken,
					&renewal.TransactionId,
					&renewal.PaidEndTime,
				))
				renewals = append(renewals, renewal)
			}
		})
	})
	return renewals
}

// CountReconcilePlayRenewalsAfterInConn counts the purchase tokens
// GetReconcilePlayRenewalPageInConn would still serve after afterPurchaseToken:
// the rest of the cycle. Reuse the caller's PostgreSQL session; nil selects the
// outer acquisition boundary.
func CountReconcilePlayRenewalsAfterInConn(connOwner server.PgConn,
	ctx context.Context,
	minEndTime time.Time,
	afterPurchaseToken string,
) (count int) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT count(DISTINCT renewal.purchase_token)
			FROM subscription_renewal renewal
			INNER JOIN network ON network.network_id = renewal.network_id
			WHERE renewal.market = $1
			  AND renewal.subscription_type = $2
			  AND renewal.end_time > $3
			  AND renewal.purchase_token IS NOT NULL
			  AND renewal.purchase_token > $4
			`,
			SubscriptionMarketGoogle,
			SubscriptionTypeSupporter,
			minEndTime,
			afterPurchaseToken,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&count))
			}
		})
	})
	return
}

// NetworkHasOpenSubscriptionRenewal reports whether the network holds a
// supporter window in the market that is open at now: the cheap check before
// a webhook asks the store which of its windows to end.
func NetworkHasOpenSubscriptionRenewal(
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	now time.Time,
) (open bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT EXISTS (
				SELECT 1
				FROM subscription_renewal
				WHERE network_id = $1
				  AND subscription_type = $2
				  AND market = $3
				  AND end_time > $4
			)
			`,
			networkId,
			SubscriptionTypeSupporter,
			market,
			now,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&open))
			}
		})
	})
	return
}
