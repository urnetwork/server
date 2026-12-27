package model

// The Google Play orders the store voided (a refund, a chargeback, a
// revocation) that the payment reconciliation recorded (controller
// payment_reconcile_play_voided.go). A voided order is recorded once, as a
// refunded event of store google whose evidence is the order id (the GPA.…
// id on the customer's receipt), with the purchase token in its details. The
// record is what keeps the Play credit gate from crediting the window that
// order paid for again: Play can keep a refunded subscription active, and a
// window the reconciliation ended is no longer in the purchase's credit
// history, so without it the next poll credited the window afresh.
//
// A voided order ends what it paid for in the transaction that records it,
// under the purchase's lock: a UR Pro window (EndVoidedPlayPurchaseInConn),
// or a data plan's data window (EndVoidedPlayDataPlanInConn; owner,
// 2026-12-10: "End it now").

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/urnetwork/server"
)

// Whether any of the order ids was recorded voided (the file header). Reads
// only real (non-dry-run) records. A row is a record, no row is none: the read
// never depends on a row coming back, so a transaction that answers this read
// with no rows (the in-memory ledger of the sales notice tests) reads "not
// voided" rather than failing the credit.
func PlayOrderVoidedInTx(tx server.PgTx, ctx context.Context, orderIds []string) (voided bool) {
	if len(orderIds) == 0 {
		return false
	}
	result, err := tx.Query(
		ctx,
		`
		SELECT 1 FROM payment_reconciliation_event
		WHERE store = $1
		  AND action = $2
		  AND evidence = ANY($3::varchar[])
		  AND NOT dry_run
		LIMIT 1
		`,
		SubscriptionMarketGoogle,
		PaymentReconcileActionRefunded,
		orderIds,
	)
	server.WithPgResult(result, err, func() {
		voided = result.Next()
	})
	return
}

// Whether the order id was recorded voided (the file header).
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func PlayOrderVoidedInConn(connOwner server.PgConn, ctx context.Context, orderId string) (voided bool) {
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		voided = PlayOrderVoidedInTx(tx, ctx, []string{orderId})
	})
	return
}

// The networks holding a Google Play supporter window the purchase token
// bought, on a network that still exists, whatever the window's end, and
// whether any of them has a window open at now.
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetPlayPurchaseTokenNetworkIdsInConn(connOwner server.PgConn,
	ctx context.Context,
	purchaseToken string,
	now time.Time,
) (networkIds []server.Id, open bool) {
	networkIds = []server.Id{}
	if purchaseToken == "" {
		return
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT renewal.network_id, bool_or($4 < renewal.end_time AND renewal.start_time <= $4)
			FROM subscription_renewal renewal
			INNER JOIN network ON network.network_id = renewal.network_id
			WHERE renewal.market = $1
			  AND renewal.subscription_type = $2
			  AND renewal.purchase_token = $3
			GROUP BY renewal.network_id
			ORDER BY renewal.network_id
			`,
			SubscriptionMarketGoogle,
			SubscriptionTypeSupporter,
			purchaseToken,
			now,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				var networkOpen bool
				server.Raise(result.Scan(&networkId, &networkOpen))
				networkIds = append(networkIds, networkId)
				open = open || networkOpen
			}
		})
	})
	return
}

// Whether the transfer balance `alias` is a data window of the Google Play
// data plan purchase $1: a balance with the token, no Pro, data bytes and no
// net revenue (its revenue is subsidy revenue). GetActivePlayDataPlansInConn
// names the shape; a purchase token with a supporter renewal is UR Pro, whose
// windows the supporter end owns.
func playDataPlanBalanceSql(alias string) string {
	return fmt.Sprintf(
		`%[1]s.purchase_token = $1 AND NOT %[1]s.pro AND 0 < %[1]s.start_balance_byte_count AND %[1]s.net_revenue_nano_cents = 0`,
		alias,
	)
}

// The networks holding a Google Play data plan window the purchase token
// bought (playDataPlanBalanceSql), on a network that still exists, whatever
// the window's end, and whether any of them has a window open at now. For a
// token with no supporter window (GetPlayPurchaseTokenNetworkIdsInConn).
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetPlayDataPlanNetworkIdsInConn(connOwner server.PgConn,
	ctx context.Context,
	purchaseToken string,
	now time.Time,
) (networkIds []server.Id, open bool) {
	networkIds = []server.Id{}
	if purchaseToken == "" {
		return
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT balance.network_id, bool_or(balance.start_time <= $2 AND $2 < balance.end_time)
			FROM transfer_balance balance
			INNER JOIN network ON network.network_id = balance.network_id
			WHERE `+playDataPlanBalanceSql("balance")+`
			GROUP BY balance.network_id
			ORDER BY balance.network_id
			`,
			purchaseToken,
			now,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				var networkOpen bool
				server.Raise(result.Scan(&networkId, &networkOpen))
				networkIds = append(networkIds, networkId)
				open = open || networkOpen
			}
		})
	})
	return
}

// EndVoidedPlayDataPlanInConn ends, at now, the network's open data windows
// of the Google Play data plan purchase (playDataPlanBalanceSql), and records
// the voided order (voidEvent, as EndVoidedPlayPurchaseInConn records it), in
// one transaction under the purchase's lock, so the credit gate, which takes
// the same lock and reads the record, never credits the ended window again,
// and a credit that won the lock first is ended with the rest. A data window
// is a balance with data, so it ends under the transfer-balance ownership
// every writer of a balance takes (tryTransferBalanceOwnershipInTx, as the
// end core takes it): a busy balance aborts the transaction, record included,
// and the next delivery or pass decides the order again. ended is false when
// no data window was open; the record is written either way.
// ErrPaymentNetworkNotFound for a deleted network, which writes nothing.
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func EndVoidedPlayDataPlanInConn(connOwner server.PgConn,
	ctx context.Context,
	networkId server.Id,
	purchaseToken string,
	voidEvent *PaymentReconciliationEvent,
	now time.Time,
) (ended bool, err error) {
	if purchaseToken == "" || voidEvent == nil || voidEvent.Evidence == "" {
		// an empty scope must never mean "every purchase on the network"
		return false, nil
	}
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		ended = false
		err = nil
		if err = LockPlaySubscriptionPurchaseInTx(tx, ctx, networkId, purchaseToken); err != nil {
			return
		}
		if !PlayOrderVoidedInTx(tx, ctx, []string{voidEvent.Evidence}) {
			server.Raise(AddPaymentReconciliationEventInTx(tx, ctx, voidEvent))
		}

		balanceIds := []server.Id{}
		result, queryErr := tx.Query(
			ctx,
			`
			SELECT balance.balance_id
			FROM transfer_balance balance
			WHERE `+playDataPlanBalanceSql("balance")+`
			  AND balance.network_id = $2
			  AND $3 < balance.end_time
			ORDER BY balance.balance_id
			`,
			purchaseToken,
			networkId,
			now,
		)
		server.WithPgResult(result, queryErr, func() {
			for result.Next() {
				var balanceId server.Id
				server.Raise(result.Scan(&balanceId))
				balanceIds = append(balanceIds, balanceId)
			}
		})
		if len(balanceIds) == 0 {
			return
		}
		admitted, ownershipErr := tryTransferBalanceOwnershipInTx(ctx, tx, balanceIds)
		server.Raise(ownershipErr)
		if !admitted {
			server.Raise(errTransferBalanceOwnershipBusy)
		}
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE transfer_balance balance
			SET end_time = $3
			WHERE `+playDataPlanBalanceSql("balance")+`
			  AND balance.network_id = $2
			  AND $3 < balance.end_time
			  AND balance.balance_id = ANY($4::uuid[])
			`,
			purchaseToken,
			networkId,
			now,
			balanceIds,
		))
		ended = 0 < tag.RowsAffected()
	}, server.TxReadCommitted, server.OptNoRetry())
	return
}

// EndVoidedPlayPurchaseInConn ends the network's open Google Play supporter
// windows the purchase token bought, and the Pro balances they granted, and
// records the voided order (voidEvent, a refunded event of store google whose
// evidence is the order id, written once per order), in one transaction under
// the purchase's lock: the credit gate takes the same lock and reads the
// record (PlayOrderVoidedInTx), so it never credits the ended window again,
// and a credit that won the lock first is ended with the rest. The end is the
// network-and-token-scoped end of the scheduled poll
// (EndReconciledEntitlementForNetworkPurchaseTokenInConn): the network's other
// purchases, make-goods and markets keep their windows. ended is false when no
// window was open; the record is written either way. A purchase a goodwill
// marker keeps (payment_goodwill_model.go) ends nothing, and its record says
// so (ended false, goodwill true). ErrPaymentNetworkNotFound for a deleted
// network, which writes nothing.
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func EndVoidedPlayPurchaseInConn(connOwner server.PgConn,
	ctx context.Context,
	networkId server.Id,
	purchaseToken string,
	voidEvent *PaymentReconciliationEvent,
	now time.Time,
) (ended bool, err error) {
	if purchaseToken == "" || voidEvent == nil || voidEvent.Evidence == "" {
		// an empty scope must never mean "every purchase on the network"
		return false, nil
	}
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		ended = false
		err = nil
		if err = LockPlaySubscriptionPurchaseInTx(tx, ctx, networkId, purchaseToken); err != nil {
			return
		}
		if move := GetPlayPurchaseMoveInTx(tx, ctx, purchaseToken); move != nil && move.ToNetworkId != networkId {
			// it moved while this end waited for the lock, with its window
			err = ErrPlayPurchaseMoved
			return
		}
		if !PlayOrderVoidedInTx(tx, ctx, []string{voidEvent.Evidence}) {
			event := voidEvent
			if paymentGoodwillKeepsPurchaseInTx(tx, ctx, SubscriptionMarketGoogle, &networkId, purchaseToken, now) {
				// the end below keeps the windows: the record says so, in a copy,
				// since the caller's details are shared with its other records
				keptEvent := *voidEvent
				keptEvent.Details = maps.Clone(voidEvent.Details)
				if keptEvent.Details == nil {
					keptEvent.Details = map[string]any{}
				}
				keptEvent.Details["ended"] = false
				keptEvent.Details["goodwill"] = true
				event = &keptEvent
			}
			server.Raise(AddPaymentReconciliationEventInTx(tx, ctx, event))
		}
		if !paymentGoodwillKeepsPurchaseInTx(tx, ctx, SubscriptionMarketGoogle, &networkId, purchaseToken, now) {
			setProPaymentReturnedInTx(tx, ctx, networkId, SubscriptionMarketGoogle, purchaseToken, true)
		}
		ended = 0 < len(endReconciledEntitlementInTx(
			tx,
			ctx,
			&networkId,
			SubscriptionMarketGoogle,
			nil,
			purchaseToken,
			now,
		))
		// a poll can have ended the window before the order was listed
		ended = settleTeamProDaysInTx(tx, ctx, networkId, now) || ended
	}, server.TxReadCommitted, server.OptNoRetry())

	if err == nil && ended {
		UpdateProNetworkInConn(connOwner, ctx, networkId)
	}
	return
}
