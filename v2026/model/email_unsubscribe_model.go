package model

// One-click unsubscribe records (server email_unsubscribe_schema.go): an
// address that stopped a stream of account email whose opt-out has no other
// home. The product updates stream keeps its own state (account_preferences,
// product_updates_email) and does not use this table.
//
// The address is stored only as the SHA-256 of its normalized form
// (NormalUserAuth), and a send checks its recipient by the same digest, so the
// table names no one. An opt-out is kept when the account is deleted: the
// address asked never to get the stream again. The account that signs in with
// the address can take it back from Settings (controller
// epoch_earnings_email_setting.go), which removes the row.

import (
	"context"
	"crypto/sha256"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The digest an address is stored and checked by: SHA-256 of its normalized
// form, so "Ana@Example.com " and "ana@example.com" are one address.
func EmailUnsubscribeUserAuthHash(userAuth string) []byte {
	normalUserAuth, _ := NormalUserAuth(userAuth)
	if normalUserAuth == "" {
		normalUserAuth = userAuth
	}
	sum := sha256.Sum256([]byte(normalUserAuth))
	return sum[:]
}

// Records that the address stopped the stream. The first time stays: a
// repeated unsubscribe changes nothing. Returns whether this call recorded it.
func AddEmailUnsubscribe(ctx context.Context, userAuth string, stream string, unsubscribeTime time.Time) (added bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		added = AddEmailUnsubscribeInTx(tx, ctx, userAuth, stream, unsubscribeTime)
	})
	return
}

// AddEmailUnsubscribe in the caller's transaction.
func AddEmailUnsubscribeInTx(tx server.PgTx, ctx context.Context, userAuth string, stream string, unsubscribeTime time.Time) (added bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO email_unsubscribe (user_auth_hash, stream, unsubscribe_time)
			VALUES ($1, $2, $3)
			ON CONFLICT (user_auth_hash, stream) DO NOTHING
		`,
		EmailUnsubscribeUserAuthHash(userAuth),
		stream,
		unsubscribeTime.UTC(),
	))
	return tag.RowsAffected() == 1
}

// Takes back the address's opt-out of the stream, so the stream goes to the
// address again. Returns whether there was one to remove.
func RemoveEmailUnsubscribe(ctx context.Context, userAuth string, stream string) (removed bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		removed = RemoveEmailUnsubscribeInTx(tx, ctx, userAuth, stream)
	})
	return
}

// RemoveEmailUnsubscribe in the caller's transaction.
func RemoveEmailUnsubscribeInTx(tx server.PgTx, ctx context.Context, userAuth string, stream string) (removed bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			DELETE FROM email_unsubscribe
			WHERE user_auth_hash = $1 AND stream = $2
		`,
		EmailUnsubscribeUserAuthHash(userAuth),
		stream,
	))
	return tag.RowsAffected() == 1
}

// Whether the address stopped the stream.
func HasEmailUnsubscribe(ctx context.Context, userAuth string, stream string) (unsubscribed bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT 1
				FROM email_unsubscribe
				WHERE user_auth_hash = $1 AND stream = $2
			`,
			EmailUnsubscribeUserAuthHash(userAuth),
			stream,
		)
		server.WithPgResult(result, err, func() {
			unsubscribed = result.Next()
		})
	})
	return
}

// The admin user of the network and its login, the address an unsubscribable
// email of the network goes to. ok is false when the network does not exist;
// userAuth is empty for an admin with no email or phone login.
func GetNetworkAdminUserIdAndUserAuth(ctx context.Context, networkId server.Id) (userId server.Id, userAuth string, ok bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network.admin_user_id, network_user.user_auth
				FROM network
				LEFT JOIN network_user ON network_user.user_id = network.admin_user_id
				WHERE network.network_id = $1
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var adminUserAuth *string
				server.Raise(result.Scan(&userId, &adminUserAuth))
				if adminUserAuth != nil {
					userAuth = *adminUserAuth
				}
				ok = true
			}
		})
	})
	return
}
