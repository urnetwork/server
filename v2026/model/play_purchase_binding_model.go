package model

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// Google Play purchase bindings. A purchase started in the app's billing flow
// carries the network as its obfuscatedExternalAccountId. A purchase made
// outside that flow (a Play Store promo code redemption, a purchase from the
// Play Store listing or subscriptions center) carries no account identifiers,
// so nothing in it names a network. The verify endpoint binds such a purchase
// token to the network whose signed-in app reports it: through the issued,
// unredeemed welcome offer when the purchase used it, and otherwise as a
// signed-in report (owner 2026-12-08, "Yes, bind via signed-in app";
// controller/play_purchase_binding_controller.go). Later tokens of the same
// subscription (Google's linkedPurchaseToken chain: re-signup,
// upgrade/downgrade, plan conversion) resolve to the same network through
// this table, keyed by token and carrying the chain's root token. A binding is
// never changed.

// PlayPurchaseBindingSignedInReport is the offer of a binding made for a
// purchase that did not use the welcome offer, from the report of the
// network's signed-in app.
const PlayPurchaseBindingSignedInReport = "signed_in_report"

// GetPlayPurchaseCreditedNetworkIdsInTx are the networks holding a balance of
// the purchase token: every Play credit and hold, data plans included, writes
// its balance with the token (an index probe on transfer_balance_purchase_token).
func GetPlayPurchaseCreditedNetworkIdsInTx(tx server.PgTx, ctx context.Context, purchaseToken string) []server.Id {
	networkIds := []server.Id{}
	result, err := tx.Query(
		ctx,
		`
			SELECT DISTINCT network_id
			FROM transfer_balance
			WHERE purchase_token = $1
		`,
		purchaseToken,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var networkId server.Id
			server.Raise(result.Scan(&networkId))
			networkIds = append(networkIds, networkId)
		}
	})
	return networkIds
}

// GetPlayPurchaseBinding is the network a purchase token is bound to, if any,
// and the root token of its chain.
func GetPlayPurchaseBinding(ctx context.Context, purchaseToken string) (networkId server.Id, rootPurchaseToken string, ok bool) {
	return GetPlayPurchaseBindingInConn(nil, ctx, purchaseToken)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetPlayPurchaseBindingInConn(connOwner server.PgConn, ctx context.Context, purchaseToken string) (networkId server.Id, rootPurchaseToken string, ok bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		err := conn.QueryRow(
			ctx,
			`
				SELECT network_id, root_purchase_token
				FROM play_purchase_binding
				WHERE purchase_token = $1
			`,
			purchaseToken,
		).Scan(&networkId, &rootPurchaseToken)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		server.Raise(err)
		ok = true
	})
	return
}

func GetPlayPurchaseBindingInTx(tx server.PgTx, ctx context.Context, purchaseToken string) (networkId server.Id, rootPurchaseToken string, ok bool) {
	err := tx.QueryRow(
		ctx,
		`
			SELECT network_id, root_purchase_token
			FROM play_purchase_binding
			WHERE purchase_token = $1
		`,
		purchaseToken,
	).Scan(&networkId, &rootPurchaseToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	server.Raise(err)
	ok = true
	return
}

// BindPlayPurchaseInTx records the binding. Returns false when the token is
// already bound (to any network); the existing binding is never changed.
func BindPlayPurchaseInTx(
	tx server.PgTx,
	ctx context.Context,
	purchaseToken string,
	rootPurchaseToken string,
	networkId server.Id,
	offer string,
) bool {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO play_purchase_binding (
				purchase_token,
				root_purchase_token,
				network_id,
				offer,
				bound_at
			)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (purchase_token) DO NOTHING
		`,
		purchaseToken,
		rootPurchaseToken,
		networkId,
		offer,
		server.NowUtc(),
	))
	return tag.RowsAffected() == 1
}

// ResolvePlayPurchaseBinding is the network an unlinked purchase token
// resolves to: its own binding, else the binding of the token Google names as
// its linkedPurchaseToken. With inherit, a token resolved through its linked
// token is bound too (same network, same root), so the next link of the chain
// resolves even when this one is never reported by the app. Google supplies
// linkedPurchaseToken from our authenticated subscriptionsv2 read, so the
// inheritance is not a guess.
func ResolvePlayPurchaseBinding(
	ctx context.Context,
	purchaseToken string,
	linkedPurchaseToken string,
	inherit bool,
) (networkId server.Id, ok bool) {
	return ResolvePlayPurchaseBindingInConn(nil, ctx, purchaseToken, linkedPurchaseToken, inherit)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func ResolvePlayPurchaseBindingInConn(connOwner server.PgConn,
	ctx context.Context,
	purchaseToken string,
	linkedPurchaseToken string,
	inherit bool,
) (networkId server.Id, ok bool) {
	if networkId, _, ok = GetPlayPurchaseBindingInConn(connOwner, ctx, purchaseToken); ok {
		return
	}
	if linkedPurchaseToken == "" || linkedPurchaseToken == purchaseToken {
		return
	}
	linkedNetworkId, rootPurchaseToken, linkedOk := GetPlayPurchaseBindingInConn(connOwner, ctx, linkedPurchaseToken)
	if !linkedOk {
		return
	}
	if !inherit {
		return linkedNetworkId, true
	}
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		BindPlayPurchaseInTx(tx, ctx, purchaseToken, rootPurchaseToken, linkedNetworkId, "")
		// a concurrent inherit may have won; either way the row is now the answer
		networkId, _, ok = GetPlayPurchaseBindingInTx(tx, ctx, purchaseToken)
	})
	return
}

// PlayPurchaseBindingResubscribe marks a binding made for a Play Store
// re-subscription through the expired subscription's account identifiers
// (controller playOutOfAppNetworkIdInConn).
const PlayPurchaseBindingResubscribe = "resubscribe"

// BindPlayResubscriptionInConn binds a re-subscription's token to the network
// the expired subscription named, unless the token is bound already, and
// returns the network the token is bound to: an existing binding is the
// answer and never changes.
func BindPlayResubscriptionInConn(connOwner server.PgConn, ctx context.Context, purchaseToken string, networkId server.Id) (boundNetworkId server.Id, ok bool) {
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		BindPlayPurchaseInTx(tx, ctx, purchaseToken, purchaseToken, networkId, PlayPurchaseBindingResubscribe)
		boundNetworkId, _, ok = GetPlayPurchaseBindingInTx(tx, ctx, purchaseToken)
	})
	return
}
