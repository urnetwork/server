package model

// A guest account that nobody can reach. A guest has no password, Google, Apple,
// wallet or seed phrase sign-in: the device it was made on is its one way in. Once
// that device is signed out or its app is removed, no one can open the account
// again, and an App Store subscription bought on it is paid for nothing. A restore
// may take the subscription from such an account
// (controller/apple_subscription_move_controller.go), as from a deleted one.
//
// "Nobody can reach" means that no sign-in is on record. The record is not complete,
// so every restore also needs the store's proof of that same purchase. Each move is
// counted (urnetwork_subscription_purchase_moves_total).

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// UnreachableGuestIdleTime is how long a guest account must have gone unused before
// it counts as unreachable. The measure is network_client.auth_time, the last
// sign-in or connect of each of its clients, over the clients that have been signed
// out as well. 30 days is what those rows can prove: a client's row stays
// NetworkClientReapAfterDeactivate after it is signed out, so any use within that
// time is still there to be read, and an older one may not be. It is also the time
// after which the idle cleanup signs an unused device out
// (TopLevelClientIdleExpiration).
//
// A sign-in that made no client, as on ur.io, leaves no such row. Its live session,
// which lasts until 90 days after its last refresh, keeps the account reachable
// however long ago it was used.
const UnreachableGuestIdleTime = 30 * 24 * time.Hour

// Why a guest can still be reached, the first that holds, or nothing.
// $1 is the network, $2 its admin user, $3 now and $4 the start of the idle time.
// An email or phone counts before it is confirmed: its owner may still confirm it.
const guestReachSql = `
	SELECT CASE
		WHEN
			EXISTS (SELECT 1 FROM network_user_auth_password WHERE user_id = $2) OR
			EXISTS (SELECT 1 FROM network_user_auth_sso WHERE user_id = $2) OR
			EXISTS (SELECT 1 FROM network_user_auth_wallet WHERE user_id = $2) OR
			EXISTS (SELECT 1 FROM network_user_auth_seedphrase WHERE user_id = $2)
		THEN 'it has a sign-in'
		WHEN EXISTS (
			SELECT 1 FROM network WHERE admin_user_id = $2 AND network_id <> $1
		) THEN 'its user has another account'
		WHEN EXISTS (
			SELECT 1 FROM account_api_key
			LEFT JOIN account_api_key_policy ON
				account_api_key_policy.api_key_id = account_api_key.api_key_id
			WHERE
				account_api_key.network_id = $1 AND
				account_api_key_policy.revoke_time IS NULL AND
				(account_api_key_policy.expire_time IS NULL OR $3 < account_api_key_policy.expire_time)
		) THEN 'it has an API key'
		WHEN EXISTS (
			SELECT 1 FROM oauth_refresh_token
			WHERE user_id = $2 AND revoke_time IS NULL AND $3 < expire_time
		) THEN 'an application is signed in to it'
		WHEN EXISTS (
			SELECT 1 FROM auth_code
			WHERE active AND network_id = $1 AND $3 < end_time
		) THEN 'it has a sign-in code'
		WHEN EXISTS (
			SELECT 1 FROM oauth_authorization_code
			WHERE network_id = $1 AND redeem_time IS NULL AND $3 < expire_time
		) THEN 'an application is signing in to it'
		WHEN EXISTS (
			SELECT 1 FROM network_client
			WHERE network_id = $1 AND active = true
		) THEN 'a device is signed in to it'
		WHEN EXISTS (
			SELECT 1 FROM network_client
			WHERE network_id = $1 AND $4 < auth_time
		) THEN 'it was used lately'
		WHEN EXISTS (
			SELECT 1 FROM network_client
			INNER JOIN network_client_connection ON
				network_client_connection.client_id = network_client.client_id AND
				network_client_connection.connected = true
			WHERE network_client.network_id = $1
		) THEN 'a device is connected'
		ELSE ''
	END
`

// LockUnreachableGuestInTx decides whether networkId is a guest account that nobody
// can reach, and keeps it so until the transaction ends. reach is empty when nobody
// can, and otherwise says why someone can. It is ErrPaymentNetworkNotFound for a
// network that does not exist, and the session store's error when that cannot be
// read: an account is never called unreachable on a missing answer.
//
// The locks hold off every new session, client, sign-in code and sign-in method. The
// exclusive session lifecycle lock, which the first three take shared, is taken
// first, as an account removal takes it. The user's row is locked FOR UPDATE, which
// every added sign-in waits for (lockSignInUserInTx). The transaction must be
// ReadCommitted, so that what is read after a lock includes what committed while it
// waited, and it must not hold the network's row already, or it could deadlock with a
// removal. An account that never was a guest is answered before any lock.
func LockUnreachableGuestInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	now time.Time,
) (reach string, returnErr error) {
	const notGuest = "it is not a guest account"

	var authType string
	err := tx.QueryRow(
		ctx,
		`
			SELECT COALESCE(network_user.auth_type, '')
			FROM network
			LEFT JOIN network_user ON network_user.user_id = network.admin_user_id
			WHERE network.network_id = $1
		`,
		networkId,
	).Scan(&authType)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrPaymentNetworkNotFound
	}
	server.Raise(err)
	if authType != AuthTypeGuest {
		return notGuest, nil
	}

	server.Raise(session.LockSessionLifecycle(ctx, tx, networkId, true))

	var userId server.Id
	var createTime time.Time
	err = tx.QueryRow(
		ctx,
		`SELECT admin_user_id, create_time FROM network WHERE network_id = $1 FOR KEY SHARE`,
		networkId,
	).Scan(&userId, &createTime)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrPaymentNetworkNotFound
	}
	server.Raise(err)

	// the row's own columns are the sign-in of an account made before each sign-in
	// had a table of its own
	guest := false
	err = tx.QueryRow(
		ctx,
		`
			SELECT
				auth_type = $2 AND
				user_auth IS NULL AND
				password_hash IS NULL AND
				auth_jwt IS NULL AND
				wallet_address IS NULL
			FROM network_user
			WHERE user_id = $1
			FOR UPDATE
		`,
		userId,
		AuthTypeGuest,
	).Scan(&guest)
	if errors.Is(err, pgx.ErrNoRows) {
		return notGuest, nil
	}
	server.Raise(err)
	if !guest {
		return notGuest, nil
	}

	idleStart := now.Add(-UnreachableGuestIdleTime)
	if idleStart.Before(createTime) {
		return "it is new", nil
	}
	server.Raise(tx.QueryRow(
		ctx,
		guestReachSql,
		networkId,
		userId,
		now.UTC(),
		idleStart.UTC(),
	).Scan(&reach))
	if reach != "" {
		return reach, nil
	}

	sessions, err := session.LiveNetworkSessions(ctx, networkId, now)
	if err != nil {
		return "", err
	}
	if 0 < len(sessions) {
		return "it has a live session", nil
	}
	return "", nil
}

// lockSignInUserInTx makes an added sign-in and a decision that the account has none
// (LockUnreachableGuestInTx) take turns on the user's row. Every function that adds a
// sign-in method calls it after its insert, where a wallet's add writes the same row:
// the decision then either waits and reads the new sign-in, or was made before the
// sign-in could commit. A user made in the same transaction has nothing to wait for.
func lockSignInUserInTx(ctx context.Context, tx server.PgTx, userId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT 1 FROM network_user WHERE user_id = $1 FOR NO KEY UPDATE`,
		userId,
	))
}
