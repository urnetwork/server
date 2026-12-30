package model

// network_user.user_auth is the email or phone an account was created with.
// The account signs in through its rows (network_user_auth_password,
// network_user_auth_sso, ...), so the column names a sign-in only while
//   - a row of the account has the address;
//   - or the sign-in it was created with never got a row. An account like that
//     has no row at all, or auth_type still names what it was created with:
//     'password' for an email or phone, or an SSO provider it has no row of.
//     Every removal sets auth_type to a sign-in that has a row, 'email' or
//     'phone' for one with a password, and none is ever set to 'password'.
//     A removal of another sign-in keeps the auth_type of such an account
//     (accountUserAuthUnstoredInTx).
//
// Any other account removed the sign-in, and the column holds nothing for it
// (userAuthHold.removed). A removal moves or clears the column
// (releaseAccountUserAuthInTx).
//
// A user without a network has no account to sign in to: its column holds
// nothing either, and is cleared when an account claims the address
// (releaseUserAuthHoldInTx) or makes it its own. A member of a team has an
// account without administering a network, as has the person whose network
// became a team in place (userHasAccountSql).

import (
	"context"

	"github.com/urnetwork/server"
)

// The SQL saying whether the user userSql names has an account: it administers
// a network, or is a member of a team, also one that waits for approval
// (network_member_auth_model.go). userSql is a SQL expression of the user's id.
// A binary that does not link MG6 has no members.
func userHasAccountSql(userSql string) string {
	administers := `EXISTS (SELECT 1 FROM network WHERE network.admin_user_id = ` + userSql + `)`
	if !server.SidecarMg6Linked() {
		return administers
	}
	return `(` + administers + ` OR EXISTS (SELECT 1 FROM network_member WHERE network_member.user_id = ` + userSql + `))`
}

// The SQL saying whether network_user.user_auth of the row network_user names a
// sign-in of the account.
func accountUserAuthSignsInSql() string {
	return userHasAccountSql("network_user.user_id") + accountUserAuthNamesSignInSql
}

const accountUserAuthNamesSignInSql = ` AND
	(
		EXISTS (
			SELECT 1 FROM network_user_auth_password
			WHERE
				network_user_auth_password.user_id = network_user.user_id AND
				network_user_auth_password.user_auth = network_user.user_auth
		) OR
		EXISTS (
			SELECT 1 FROM network_user_auth_sso
			WHERE
				network_user_auth_sso.user_id = network_user.user_id AND
				network_user_auth_sso.user_auth = network_user.user_auth
		) OR
		network_user.auth_type = 'password' OR
		(
			network_user.auth_type IN ('apple', 'google', 'microsoft', 'x') AND
			NOT EXISTS (
				SELECT 1 FROM network_user_auth_sso
				WHERE
					network_user_auth_sso.user_id = network_user.user_id AND
					network_user_auth_sso.auth_type = network_user.auth_type
			)
		) OR
		NOT (
			EXISTS (SELECT 1 FROM network_user_auth_password WHERE user_id = network_user.user_id) OR
			EXISTS (SELECT 1 FROM network_user_auth_sso WHERE user_id = network_user.user_id) OR
			EXISTS (SELECT 1 FROM network_user_auth_wallet WHERE user_id = network_user.user_id) OR
			EXISTS (SELECT 1 FROM network_user_auth_seedphrase WHERE user_id = network_user.user_id)
		)
	)
`

// The accounts created with userAuth, a normalized email or phone, that still
// have it as a sign-in.
func accountsCreatedWithUserAuth(ctx context.Context, query server.PgCanQuery, userAuth string) []legacyNetworkUser {
	legacyUsers := []legacyNetworkUser{}
	result, err := query.Query(
		ctx,
		`
			SELECT
				network_user.user_id,
				network_user.auth_type
			FROM network_user
			WHERE
				network_user.user_auth = $1 AND
		`+accountUserAuthSignsInSql(),
		userAuth,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var legacyUser legacyNetworkUser
			server.Raise(result.Scan(
				&legacyUser.UserId,
				&legacyUser.AuthType,
			))
			legacyUsers = append(legacyUsers, legacyUser)
		}
	})
	return legacyUsers
}

// Whether the account signs in with its own address and no row has that
// address: the sign-in it was created with never got one.
func accountUserAuthUnstoredInTx(ctx context.Context, tx server.PgTx, userId server.Id) bool {
	var unstored bool
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT
				network_user.user_auth IS NOT NULL AND
				NOT EXISTS (
					SELECT 1 FROM network_user_auth_password
					WHERE user_id = $1 AND user_auth = network_user.user_auth
				) AND
				NOT EXISTS (
					SELECT 1 FROM network_user_auth_sso
					WHERE user_id = $1 AND user_auth = network_user.user_auth
				) AND
		`+accountUserAuthSignsInSql()+`
			FROM network_user
			WHERE network_user.user_id = $1
		`,
		userId,
	).Scan(&unstored))
	return unstored
}

// Settles what the column alone holds, in the caller's transaction that locked
// the account's rows: an address no row has any more is one the account
// removed, and a user without a network has no account.
func settleAccountUserAuthHoldInTx(ctx context.Context, tx server.PgTx, hold *userAuthHold) {
	if !hold.legacy || hold.passwordRow || hold.sso {
		return
	}
	var signsIn bool
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT `+accountUserAuthSignsInSql()+` FROM network_user WHERE network_user.user_id = $1`,
		hold.userId,
	).Scan(&signsIn))
	if !signsIn {
		hold.legacy = false
		hold.removed = true
	}
}

// The account removed the sign-in with removedUserAuth, in the caller's
// transaction, after its row was deleted. When no other row has the address,
// the account's own address becomes another it proved, an email first, or
// none, and its copies of the removed sign-in's password and token end with it.
// An address another account's column still names is passed over: the column
// is unique. A user without a network gives it up.
func releaseAccountUserAuthInTx(ctx context.Context, tx server.PgTx, userId server.Id, removedUserAuth string) {
	// the column can keep a phone in an older form than its row
	var accountUserAuth *string
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT user_auth FROM network_user WHERE user_id = $1`,
		userId,
	).Scan(&accountUserAuth))
	if accountUserAuth == nil {
		return
	}
	if normalUserAuth, _ := NormalUserAuth(*accountUserAuth); normalUserAuth != removedUserAuth && *accountUserAuth != removedUserAuth {
		return
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_user
			SET
				user_auth = NULL,
				password_hash = NULL,
				password_salt = NULL,
				auth_jwt = NULL
			WHERE
				user_id <> $1 AND
				user_auth IN (
					SELECT user_auth FROM network_user_auth_password WHERE user_id = $1 AND verified
					UNION ALL
					SELECT user_auth FROM network_user_auth_sso WHERE user_id = $1
				) AND
				NOT `+userHasAccountSql("network_user.user_id")+`
		`,
		userId,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_user
			SET
				user_auth = (
					SELECT proven.user_auth
					FROM (
						SELECT
							user_auth,
							CASE WHEN auth_type = 'email' THEN 0 ELSE 2 END AS source,
							create_time
						FROM network_user_auth_password
						WHERE user_id = $1 AND verified

						UNION ALL

						SELECT user_auth, 1 AS source, create_time
						FROM network_user_auth_sso
						WHERE user_id = $1
					) AS proven
					WHERE NOT EXISTS (
						SELECT 1 FROM network_user AS other
						WHERE other.user_auth = proven.user_auth AND other.user_id <> $1
					)
					ORDER BY proven.source, proven.create_time DESC, proven.user_auth
					LIMIT 1
				),
				password_hash = NULL,
				password_salt = NULL,
				auth_jwt = NULL
			WHERE
				user_id = $1 AND
				NOT EXISTS (
					SELECT 1 FROM network_user_auth_password
					WHERE user_id = $1 AND user_auth = $2
				) AND
				NOT EXISTS (
					SELECT 1 FROM network_user_auth_sso
					WHERE user_id = $1 AND user_auth = $2
				)
		`,
		userId,
		removedUserAuth,
	))
}

// Ends the codes sent to the user's addresses, in the caller's transaction.
// They keep no address (auth_code_resend.go). A code is stored by its user, so
// one sent to an address the account keeps ends too, and is asked for again.
func endUserAuthCodesInTx(ctx context.Context, tx server.PgTx, userId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`UPDATE user_auth_reset SET used = true, user_auth_hash = NULL WHERE user_id = $1 AND NOT used`,
		userId,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`UPDATE user_auth_verify SET used = true WHERE user_id = $1 AND NOT used`,
		userId,
	))
}
