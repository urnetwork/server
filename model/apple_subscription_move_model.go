package model

// App Store subscriptions moved from an account that is gone (owner 2026-11-17,
// "Restore moves it."; support inbox 2489). An App Store purchase names the
// network it was bought for in its appAccountToken, for the life of the
// subscription. When that account is deleted, or is a guest that nobody can
// reach (LockUnreachableGuestInTx), Apple keeps billing a customer who renews
// or re-enables the subscription, its renewals name a network the customer
// cannot open, and a restore from the account the customer signs in to now was
// refused as another account's purchase. A verified restore of an active
// subscription of such an account now moves it to the restoring account
// (controller/apple_subscription_move_controller.go): this table records the
// move, keyed by the subscription's original transaction id, and the
// notification webhook and the reconciler resolve a renewal that names the
// account it moved from to the account it moved to. A move is never made away
// from an account that can be reached. from_network_id is the network the
// purchases name, and it stays so when the subscription moves again; each
// move's subscription_moved event names the account it took the subscription
// from. The row is kept when either account is deleted.

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
)

// An App Store subscription's move.
type AppleSubscriptionMove struct {
	// the network its purchases name
	FromNetworkId server.Id
	// the network that holds it
	ToNetworkId server.Id
}

// The App Store subscription's move, or nil when it never moved.
func GetAppleSubscriptionMoveInTx(
	tx server.PgTx,
	ctx context.Context,
	originalTransactionId string,
) *AppleSubscriptionMove {
	move := &AppleSubscriptionMove{}
	err := tx.QueryRow(
		ctx,
		`
			SELECT from_network_id, to_network_id
			FROM apple_subscription_move
			WHERE original_transaction_id = $1
		`,
		originalTransactionId,
	).Scan(&move.FromNetworkId, &move.ToNetworkId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	server.Raise(err)
	return move
}

// The network a purchase of the subscription is credited to when its
// appAccountToken names tokenNetworkId: the network the subscription moved to,
// when it moved from tokenNetworkId, or when tokenNetworkId no longer exists.
// ok is false when the subscription never moved, or when its token names another
// network that exists: a customer who subscribes again keeps the original
// transaction id, and that purchase is the network's it names, whatever moved
// before.
func GetAppleSubscriptionMoveTargetInConn(
	connOwner server.PgConn,
	ctx context.Context,
	originalTransactionId string,
	tokenNetworkId server.Id,
) (toNetworkId server.Id, ok bool) {
	if originalTransactionId == "" {
		return
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT move.to_network_id
				FROM apple_subscription_move move
				WHERE move.original_transaction_id = $1
				  AND (
					move.from_network_id = $2
					OR NOT EXISTS (
						SELECT 1
						FROM network
						WHERE network.network_id = $2
					)
				  )
			`,
			originalTransactionId,
			tokenNetworkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&toNetworkId))
				ok = true
			}
		})
	})
	return
}

// Records the move of the subscription whose purchases name fromNetworkId to
// toNetworkId, made by the restore of transactionId. With replaceToNetworkId nil
// the subscription must not have moved before; otherwise it must still be held
// by replaceToNetworkId, the network an earlier move gave it to. moved is false
// when another move got there first: the caller reads the move again.
func MoveAppleSubscriptionInTx(
	tx server.PgTx,
	ctx context.Context,
	originalTransactionId string,
	transactionId string,
	fromNetworkId server.Id,
	toNetworkId server.Id,
	replaceToNetworkId *server.Id,
	moveTime time.Time,
) (moved bool) {
	if replaceToNetworkId == nil {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO apple_subscription_move (
					original_transaction_id,
					from_network_id,
					to_network_id,
					transaction_id,
					move_time
				)
				VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (original_transaction_id) DO NOTHING
			`,
			originalTransactionId,
			fromNetworkId,
			toNetworkId,
			transactionId,
			moveTime.UTC(),
		))
		return tag.RowsAffected() == 1
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE apple_subscription_move
			SET
				from_network_id = $2,
				to_network_id = $3,
				transaction_id = $4,
				move_time = $5
			WHERE original_transaction_id = $1
			  AND to_network_id = $6
		`,
		originalTransactionId,
		fromNetworkId,
		toNetworkId,
		transactionId,
		moveTime.UTC(),
		*replaceToNetworkId,
	))
	return tag.RowsAffected() == 1
}

// The network the apple_subscription_transaction ledger credited the
// transaction to, read in the caller's transaction.
func GetAppleTransactionNetworkIdInTx(
	tx server.PgTx,
	ctx context.Context,
	transactionId string,
) (networkId server.Id, ok bool) {
	err := tx.QueryRow(
		ctx,
		`
			SELECT network_id
			FROM apple_subscription_transaction
			WHERE transaction_id = $1
		`,
		transactionId,
	).Scan(&networkId)
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	server.Raise(err)
	ok = true
	return
}

// An App Store window, as its subscription_renewal row names it.
type AppleTransactionWindow struct {
	NetworkId server.Id
	// the row's transaction id: the transaction's own, or the app transaction id
	// the handler from before the ledger wrote
	TransactionId string
}

// The windows of networkIds that an App Store transaction paid for and that have
// not ended at now: the transaction's own, and one the notification handler from
// before the apple_subscription_transaction ledger credited, which is known by
// its end alone (HasPreLedgerAppleRenewalInTx). windowEndTime is the
// transaction's expiry and its grace.
func GetOpenAppleTransactionWindowsInTx(
	tx server.PgTx,
	ctx context.Context,
	networkIds []server.Id,
	transactionId string,
	windowEndTime time.Time,
	now time.Time,
) []*AppleTransactionWindow {
	windows := []*AppleTransactionWindow{}
	result, err := tx.Query(
		ctx,
		`
			SELECT DISTINCT
				renewal.network_id,
				renewal.transaction_id
			FROM subscription_renewal renewal
			WHERE
				renewal.network_id = ANY($1) AND
				renewal.subscription_type = $2 AND
				renewal.market = $3 AND
				renewal.transaction_id IS NOT NULL AND
				$4 < renewal.end_time AND
				(
					renewal.transaction_id = $5 OR
					$6 < renewal.end_time AND
					renewal.end_time <= $7 AND
					NOT EXISTS (
						SELECT 1
						FROM apple_subscription_transaction ledger
						WHERE ledger.transaction_id = renewal.transaction_id
					)
				)
			ORDER BY renewal.network_id, renewal.transaction_id
		`,
		networkIds,
		SubscriptionTypeSupporter,
		SubscriptionMarketApple,
		now.UTC(),
		transactionId,
		windowEndTime.Add(-1*time.Second).UTC(),
		windowEndTime.UTC(),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			window := &AppleTransactionWindow{}
			server.Raise(result.Scan(&window.NetworkId, &window.TransactionId))
			windows = append(windows, window)
		}
	})
	return windows
}

// A verified App Store transaction, for the move of the window it paid for.
type AppleTransactionPurchase struct {
	TransactionId   string
	ProductId       string
	PriceMilliunits int64
	Currency        string
	// somebody paid for it: neither a free trial nor a test purchase
	Paid        bool
	PaidEndTime time.Time
	// PaidEndTime and its grace
	EndTime time.Time
}

// The window of an account that is gone did not end, so it cannot move.
var errAppleWindowNotReleased = errors.New("the App Store window could not be ended on the account it is on")

// Gives toNetworkId the rest of a paid App Store window that is open on accounts
// that are gone: the windows of fromNetworkIds that the transaction paid for end
// now (endReconciledEntitlementInTx, with the Pro cycle they carried), and
// toNetworkId gets the transaction's renewal from now to the window's end, a
// zero-byte Pro marker over the same window and the Pro grant of its cycle.
// Nothing is paid twice: the renewal and the marker record no revenue, which the
// original credit recorded, and the ledger row stays as the history of that
// credit. A credit from before the ledger gets its row here, naming the account
// it went to, so the transaction cannot be credited again. A goodwill marker that
// keeps the window goes with it (movePaymentGoodwillsInTx). A window that did not
// end raises, and nothing moves. The caller has checked
// that toNetworkId exists and holds no window of the transaction, and refreshes
// the Pro cache after the commit. The tx must be ReadCommitted (the cycle grant)
// and use OptNoRetry (an ownership refusal aborts it). It returns the networks a
// window was taken from: none when no window is open, as after a refund, and then
// it writes nothing.
func RehomeAppleTransactionEntitlementInTx(
	tx server.PgTx,
	ctx context.Context,
	purchase *AppleTransactionPurchase,
	fromNetworkIds []server.Id,
	toNetworkId server.Id,
	now time.Time,
) (releasedNetworkIds []server.Id) {
	transactionIds := map[server.Id][]string{}
	for _, window := range GetOpenAppleTransactionWindowsInTx(tx, ctx, fromNetworkIds, purchase.TransactionId, purchase.EndTime, now) {
		if _, ok := transactionIds[window.NetworkId]; !ok {
			releasedNetworkIds = append(releasedNetworkIds, window.NetworkId)
		}
		transactionIds[window.NetworkId] = append(transactionIds[window.NetworkId], window.TransactionId)
	}
	if len(releasedNetworkIds) == 0 || !now.Before(purchase.EndTime) {
		return nil
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO apple_subscription_transaction (
				transaction_id,
				notification_uuid,
				network_id,
				product_id,
				price_milliunits,
				currency
			)
			VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''))
			ON CONFLICT DO NOTHING
		`,
		purchase.TransactionId,
		// there is no notification: the column only points at a provenance
		server.NewId(),
		releasedNetworkIds[0],
		purchase.ProductId,
		purchase.PriceMilliunits,
		purchase.Currency,
	))
	for _, networkId := range releasedNetworkIds {
		movePaymentGoodwillsInTx(
			tx,
			ctx,
			GetPaymentGoodwillsInTx(tx, ctx, SubscriptionMarketApple, &networkId, transactionIds[networkId]),
			toNetworkId,
			purchase.TransactionId,
			now,
		)
		// the window opens on toNetworkId only because it ended here
		if ended := endReconciledEntitlementInTx(tx, ctx, &networkId, SubscriptionMarketApple, transactionIds[networkId], "", now); !slices.Contains(ended, networkId) {
			server.Raise(errAppleWindowNotReleased)
		}
	}
	OpenAppleTransactionRestInTx(tx, ctx, purchase, toNetworkId, now)
	return releasedNetworkIds
}

// Opens the rest of a paid App Store window on the network: the transaction's
// renewal from now to the window's end, a zero-byte Pro marker over the same window
// and the Pro grant of its cycle. Neither records revenue: the credit that opened the
// window first did. The days of the rest that the network had paid for in another way
// are added after everything it has paid for, as a credit adds them
// (GiveBackStoreOverlapInTx). The caller has written the transaction's ledger row and
// refreshes the Pro cache after the commit. The tx must be ReadCommitted (the cycle
// grant).
func OpenAppleTransactionRestInTx(
	tx server.PgTx,
	ctx context.Context,
	purchase *AppleTransactionPurchase,
	networkId server.Id,
	now time.Time,
) {
	paidEnd := purchase.PaidEndTime.UTC()
	server.Raise(AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   SubscriptionTypeSupporter,
		StartTime:          now.UTC(),
		EndTime:            purchase.EndTime.UTC(),
		NetRevenue:         0,
		SubscriptionMarket: SubscriptionMarketApple,
		TransactionId:      purchase.TransactionId,
		PaidEndTime:        &paidEnd,
	}))
	if purchase.Paid {
		GiveBackStoreOverlapInTx(tx, ctx, networkId, SubscriptionMarketApple, now, paidEnd, now)
	}
	AddTransferBalanceInTx(ctx, tx, &TransferBalance{
		NetworkId:             networkId,
		StartTime:             now.UTC(),
		EndTime:               purchase.EndTime.UTC(),
		StartBalanceByteCount: 0,
		NetRevenue:            0,
		SubsidyNetRevenue:     0,
		BalanceByteCount:      0,
		Pro:                   true,
	})
	GrantProCycleInTx(tx, ctx, networkId)
}
