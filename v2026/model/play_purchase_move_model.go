package model

// The Google Play purchases that moved to another account, and how one moves. A
// purchase names the network it was bought for in its account identifiers for its
// whole life, or a binding names it (play_purchase_binding_model.go), and neither
// ever changes. A purchase whose account is gone moves to the account its owner
// restores it from (controller/play_purchase_move_controller.go), as an App Store
// subscription does (apple_subscription_move_model.go). play_purchase_move keeps
// that, keyed by the purchase token: everything that asks which network a purchase
// belongs to follows it.
//
// A Play purchase is credited once per period by what its rows say, and those stay
// with the account it left. So the move also keeps how far the purchase is credited
// (credited_expiry_time): the credit gate opens nothing up to there on the account
// the purchase moved to, and measures the next charge from there.

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// ErrPlayPurchaseMoved is a credit for a network that a purchase moved away from
// while the credit was on its way. Its retry resolves the network again.
var ErrPlayPurchaseMoved = errors.New("the Play purchase moved to another account")

// The window of an account that is gone did not end, so it cannot move.
var errPlayWindowNotReleased = errors.New("the Play window could not be ended on the account it is on")

// A Google Play purchase's move.
type PlayPurchaseMove struct {
	StorePurchaseMove
	// the store's expiry through which the purchase counted as credited when it
	// moved, whether or not a window was still open; nil when it was never credited
	CreditedExpiryTime *time.Time
}

type playPurchaseMoveQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func getPlayPurchaseMove(query playPurchaseMoveQuerier, ctx context.Context, purchaseToken string) *PlayPurchaseMove {
	if purchaseToken == "" {
		return nil
	}
	move := &PlayPurchaseMove{}
	err := query.QueryRow(
		ctx,
		`
			SELECT from_network_id, to_network_id, credited_expiry_time
			FROM play_purchase_move
			WHERE purchase_token = $1
		`,
		purchaseToken,
	).Scan(&move.FromNetworkId, &move.ToNetworkId, &move.CreditedExpiryTime)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	server.Raise(err)
	return move
}

// The purchase's move, or nil when it never moved.
func GetPlayPurchaseMoveInTx(tx server.PgTx, ctx context.Context, purchaseToken string) *PlayPurchaseMove {
	return getPlayPurchaseMove(tx, ctx, purchaseToken)
}

// The network a purchase is credited to: the network it moved to, and otherwise
// namedNetworkId, the network that it, or a poll or a row of it, names.
//
// A plan change or a new sign-up continues a subscription under a new token, which
// Google names the old one with (earlierPurchaseTokens). The new purchase goes where
// the old one went when it names the account the old one left, or one that no longer
// exists; one bought on another account is that account's, and one that was credited
// where it names moves by its own restore. With inherit the new token gets a move of
// its own, so that the token after it is followed too.
func FollowPlayPurchaseMoveInConn(
	connOwner server.PgConn,
	ctx context.Context,
	purchaseToken string,
	earlierPurchaseTokens []string,
	namedNetworkId server.Id,
	inherit bool,
) (networkId server.Id) {
	networkId = namedNetworkId
	coversNamed := func(conn server.PgConn, move *PlayPurchaseMove) bool {
		if move.FromNetworkId == namedNetworkId {
			return true
		}
		exists := false
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM network WHERE network_id = $1)`,
			namedNetworkId,
		).Scan(&exists))
		return !exists
	}
	inherited := false
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		networkId = namedNetworkId
		inherited = false
		if move := getPlayPurchaseMove(conn, ctx, purchaseToken); move != nil {
			networkId = move.ToNetworkId
			return
		}
		for _, earlierPurchaseToken := range earlierPurchaseTokens {
			if earlierPurchaseToken == "" || earlierPurchaseToken == purchaseToken {
				continue
			}
			if move := getPlayPurchaseMove(conn, ctx, earlierPurchaseToken); move != nil && coversNamed(conn, move) {
				if getPlayPurchaseCredit(conn, ctx, purchaseToken, server.NowUtc()) == nil {
					networkId = move.ToNetworkId
					inherited = true
				}
				return
			}
		}
	})
	if !inherited || !inherit {
		return
	}
	toNetworkId := networkId
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		networkId = toNetworkId
		if err := LockPlaySubscriptionPurchaseInTx(tx, ctx, toNetworkId, purchaseToken); err != nil {
			// the account is deleted too: there is none to keep a move for
			return
		}
		if getPlayPurchaseCredit(tx, ctx, purchaseToken, server.NowUtc()) != nil {
			// credited where it names while this one waited for the lock
			networkId = namedNetworkId
			return
		}
		// a move that got there first is the answer
		MovePlayPurchaseInTx(tx, ctx, purchaseToken, namedNetworkId, toNetworkId, nil, nil, server.NowUtc())
		if move := getPlayPurchaseMove(tx, ctx, purchaseToken); move != nil {
			networkId = move.ToNetworkId
		}
	}, server.TxReadCommitted)
	return
}

// The networks that hold the purchase, among networkIds, which have a window of it: the
// network it moved to alone, and all of them when it never moved.
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func PlayPurchaseHolderNetworkIdsInConn(connOwner server.PgConn, ctx context.Context, purchaseToken string, networkIds []server.Id) (holderNetworkIds []server.Id) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		holderNetworkIds = networkIds
		if move := getPlayPurchaseMove(conn, ctx, purchaseToken); move != nil {
			holderNetworkIds = []server.Id{}
			if slices.Contains(networkIds, move.ToNetworkId) {
				holderNetworkIds = append(holderNetworkIds, move.ToNetworkId)
			}
		}
	})
	return
}

// Records the move of the purchase that names fromNetworkId to toNetworkId, credited
// through creditedExpiryTime. With replaceToNetworkId nil the purchase must not have
// moved before; otherwise it must still be held by replaceToNetworkId, the network an
// earlier move gave it to. moved is false when another move got there first.
func MovePlayPurchaseInTx(
	tx server.PgTx,
	ctx context.Context,
	purchaseToken string,
	fromNetworkId server.Id,
	toNetworkId server.Id,
	replaceToNetworkId *server.Id,
	creditedExpiryTime *time.Time,
	moveTime time.Time,
) (moved bool) {
	if creditedExpiryTime != nil {
		utc := creditedExpiryTime.UTC()
		creditedExpiryTime = &utc
	}
	if replaceToNetworkId == nil {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO play_purchase_move (
					purchase_token,
					from_network_id,
					to_network_id,
					credited_expiry_time,
					move_time
				)
				VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (purchase_token) DO NOTHING
			`,
			purchaseToken,
			fromNetworkId,
			toNetworkId,
			creditedExpiryTime,
			moveTime.UTC(),
		))
		return tag.RowsAffected() == 1
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE play_purchase_move
			SET
				from_network_id = $2,
				to_network_id = $3,
				credited_expiry_time = $4,
				move_time = $5
			WHERE purchase_token = $1
			  AND to_network_id = $6
		`,
		purchaseToken,
		fromNetworkId,
		toNetworkId,
		creditedExpiryTime,
		moveTime.UTC(),
		*replaceToNetworkId,
	))
	return tag.RowsAffected() == 1
}

// The latest credited period of a UR Pro purchase, on whichever network it is.
type PlayPurchaseCredit struct {
	NetworkId server.Id
	// the store's expiry the period was credited through
	ExpiryTime time.Time
	// the row does not say so itself: it is from before a renewal kept its paid
	// end, and it has ended. An end cut short looks like one that ran out, so
	// ExpiryTime is only the least it can have been.
	Uncertain bool
}

// The purchase's latest credited period, or nil when it was never credited. A hold
// records neither revenue nor a paid end, and is none. An ended row counts: a refund
// ends the window, and the payment stays credited.
func GetPlayPurchaseCreditInTx(tx server.PgTx, ctx context.Context, purchaseToken string, now time.Time) *PlayPurchaseCredit {
	return getPlayPurchaseCredit(tx, ctx, purchaseToken, now)
}

func getPlayPurchaseCredit(query playPurchaseMoveQuerier, ctx context.Context, purchaseToken string, now time.Time) *PlayPurchaseCredit {
	if purchaseToken == "" {
		return nil
	}
	credit := &PlayPurchaseCredit{}
	err := query.QueryRow(
		ctx,
		`
			/* play-purchase-credit */
			SELECT
				network_id,
				COALESCE(paid_end_time, end_time - $4::interval) AS expiry_time,
				paid_end_time IS NULL AND end_time <= $5
			FROM subscription_renewal
			WHERE
				subscription_type = $1 AND
				market = $2 AND
				purchase_token = $3 AND
				(0 < net_revenue_nano_cents OR paid_end_time IS NOT NULL)
			ORDER BY expiry_time DESC, end_time DESC
			LIMIT 1
		`,
		SubscriptionTypeSupporter,
		SubscriptionMarketGoogle,
		purchaseToken,
		playCreditGraceInterval(),
		now.UTC(),
	).Scan(&credit.NetworkId, &credit.ExpiryTime, &credit.Uncertain)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	server.Raise(err)
	credit.ExpiryTime = credit.ExpiryTime.UTC()
	return credit
}

// The open windows of a UR Pro purchase on networkIds, the latest end first.
type playPurchaseWindow struct {
	networkId server.Id
	endTime   time.Time
	// nil for a hold, which pays for no period
	paidEndTime *time.Time
	// somebody paid for it (proRenewalRow.paidFor): not a free trial's
	paid bool
}

func getOpenPlayPurchaseWindowsInTx(
	tx server.PgTx,
	ctx context.Context,
	networkIds []server.Id,
	purchaseToken string,
	now time.Time,
) (windows []*playPurchaseWindow) {
	result, err := tx.Query(
		ctx,
		`
			/* play-purchase-open-windows */
			SELECT
				network_id,
				end_time,
				CASE
					WHEN 0 < net_revenue_nano_cents OR paid_end_time IS NOT NULL
					THEN COALESCE(paid_end_time, end_time - $5::interval)
				END,
				start_time,
				net_revenue_nano_cents,
				COALESCE(transaction_id, '')
			FROM subscription_renewal
			WHERE
				network_id = ANY($1) AND
				subscription_type = $2 AND
				market = $3 AND
				purchase_token = $4 AND
				$6 < end_time
			ORDER BY end_time DESC
		`,
		networkIds,
		SubscriptionTypeSupporter,
		SubscriptionMarketGoogle,
		purchaseToken,
		playCreditGraceInterval(),
		now.UTC(),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			window := &playPurchaseWindow{}
			row := proRenewalRow{market: SubscriptionMarketGoogle}
			server.Raise(result.Scan(
				&window.networkId,
				&window.endTime,
				&window.paidEndTime,
				&row.startTime,
				&row.netRevenue,
				&row.transactionId,
			))
			row.endTime, row.paidEndTime = window.endTime, window.paidEndTime
			window.paid = window.paidEndTime != nil && row.paidFor()
			windows = append(windows, window)
		}
	})
	return
}

// Whether the network holds a window that the UR Pro purchase paid for and that has
// not ended at now.
func HasOpenPlayPurchaseWindowInTx(tx server.PgTx, ctx context.Context, networkId server.Id, purchaseToken string, now time.Time) bool {
	return slices.ContainsFunc(
		getOpenPlayPurchaseWindowsInTx(tx, ctx, []server.Id{networkId}, purchaseToken, now),
		func(window *playPurchaseWindow) bool {
			return window.paidEndTime != nil
		},
	)
}

// Gives toNetworkId the rest of a UR Pro purchase's window that is open on accounts
// that are gone, as RehomeAppleTransactionEntitlementInTx does for the App Store: the
// purchase's windows on fromNetworkIds end now, with the Pro cycle they carried and a
// hold beside them, and toNetworkId gets the latest paid one from now to its end, a
// zero-byte Pro marker over it and the Pro grant of its cycle. Nothing is paid twice:
// the renewal and the marker record no revenue. Its paid end tells the renewal from a
// hold, so the overlap gate counts it as the credit it is. The days of a charged period
// that the network had paid for in another way are added after everything it has paid
// for, as a credit adds them (GiveBackStoreOverlapInTx). A hold is not moved; the
// credit gate, which the caller runs next, writes it again when Play still holds the
// purchase. A goodwill marker that keeps the window goes with it
// (movePaymentGoodwillsInTx), and a window that did not end raises.
//
// refundedExpiryTime is the end of the purchase's current period when its payment went
// back, nil when it did not. A window of that period that is still open ends where it
// is and gives nothing on. A goodwill marker keeps it, and it moves.
//
// The caller holds the purchase's lock (LockPlaySubscriptionPurchaseInTx), has
// checked that toNetworkId holds no window of the purchase, and refreshes the Pro
// cache after the commit. The tx must be ReadCommitted and use OptNoRetry. It returns
// the networks a window was taken from. One whose window ended with its refund gave
// nothing and is not among them.
func RehomePlayPurchaseEntitlementInTx(
	tx server.PgTx,
	ctx context.Context,
	purchaseToken string,
	fromNetworkIds []server.Id,
	toNetworkId server.Id,
	refundedExpiryTime *time.Time,
	now time.Time,
) (releasedNetworkIds []server.Id) {
	windows := getOpenPlayPurchaseWindowsInTx(tx, ctx, fromNetworkIds, purchaseToken, now)
	goodwills := map[server.Id][]*PaymentGoodwill{}
	holderNetworkIds := []server.Id{}
	for _, window := range windows {
		if !slices.Contains(holderNetworkIds, window.networkId) {
			holderNetworkIds = append(holderNetworkIds, window.networkId)
			goodwills[window.networkId] = GetPlayPaymentGoodwillsInTx(tx, ctx, &window.networkId, purchaseToken)
		}
	}
	refunded := func(window *playPurchaseWindow) bool {
		return refundedExpiryTime != nil &&
			window.paidEndTime != nil &&
			!window.paidEndTime.Before(*refundedExpiryTime) &&
			!slices.ContainsFunc(goodwills[window.networkId], func(goodwill *PaymentGoodwill) bool {
				return now.Before(goodwill.Until)
			})
	}
	var paidWindow *playPurchaseWindow
	refundedNetworkIds := []server.Id{}
	for _, window := range windows {
		switch {
		case refunded(window):
			refundedNetworkIds = append(refundedNetworkIds, window.networkId)
		case window.paidEndTime == nil && slices.Contains(refundedNetworkIds, window.networkId):
			// a hold beside the refunded period goes with it
		default:
			if !slices.Contains(releasedNetworkIds, window.networkId) {
				releasedNetworkIds = append(releasedNetworkIds, window.networkId)
			}
			if paidWindow == nil && window.paidEndTime != nil {
				paidWindow = window
			}
		}
	}
	for _, networkId := range holderNetworkIds {
		movePaymentGoodwillsInTx(
			tx,
			ctx,
			goodwills[networkId],
			toNetworkId,
			"",
			now,
		)
		// the window opens on toNetworkId only because it ended here
		if ended := endReconciledEntitlementInTx(tx, ctx, &networkId, SubscriptionMarketGoogle, nil, purchaseToken, now); !slices.Contains(ended, networkId) {
			server.Raise(errPlayWindowNotReleased)
		}
	}
	if paidWindow == nil {
		return releasedNetworkIds
	}
	rest := &SubscriptionRenewal{
		NetworkId:          toNetworkId,
		SubscriptionType:   SubscriptionTypeSupporter,
		StartTime:          now.UTC(),
		EndTime:            paidWindow.endTime,
		NetRevenue:         0,
		SubscriptionMarket: SubscriptionMarketGoogle,
		PurchaseToken:      purchaseToken,
		PaidEndTime:        paidWindow.paidEndTime,
	}
	if paidWindow.paid {
		rest.TransactionId = playPaidRestTransactionId
	}
	server.Raise(AddSubscriptionRenewalInTx(tx, ctx, rest))
	if paidWindow.paid {
		GiveBackStoreOverlapInTx(tx, ctx, toNetworkId, SubscriptionMarketGoogle, now, *paidWindow.paidEndTime, now)
	}
	AddTransferBalanceInTx(ctx, tx, &TransferBalance{
		NetworkId:             toNetworkId,
		StartTime:             now.UTC(),
		EndTime:               paidWindow.endTime,
		StartBalanceByteCount: 0,
		NetRevenue:            0,
		SubsidyNetRevenue:     0,
		BalanceByteCount:      0,
		PurchaseToken:         purchaseToken,
		Pro:                   true,
	})
	GrantProCycleInTx(tx, ctx, toNetworkId)
	return releasedNetworkIds
}
