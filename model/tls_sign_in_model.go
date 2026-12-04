package model

// §13.7's remembered sign-ins at the TLS edge (owner decision 811; the owner's answer to
// tls-signin-plan-remembered-sign-ins, QD-1507; §2.8 tls-5): one network_tls_sign_in row a visitor's user and published
// origin, which the issuer's edge login reads to ask consent only the first time and again when a sign-in asks more,
// and which Account › Connected apps lists (GET /oauth/charge-grants, tls-signin-charge-api's).
//
//	row        the user, the network the sign-in named, the origin as its client_id writes it, the client that signed
//	           in (nil where the sign-in held none, tls-signin-plan-client-claim), the first and last sign-in, and
//	           whether the last consented to accept_charge
//	written    by each redemption of an edge login's code whose consent applied (UpsertTlsSignIn): the first keeps
//	           its first_time, every later one moves last_time, the network, the client and accept_charge
//	forgotten  by its visitor (RemoveTlsSignIn, the revoke by origin), or 90 days past its last sign-in
//	           (RemoveExpiredTlsSignIns, which the daily retention pass runs; a network a live §21.9 hold names keeps
//	           its rows)
//
// The row names a published host, never a visitor's address (I-13). The invited audience's read of a visitor's
// verified emails is here too (GetTlsVisitorVerifiedEmails): nothing stores, logs or returns them past the issuer's
// comparison. Nothing here reads or writes unless the binary links MG5 (server.SidecarMg5Linked): a binary without
// it remembers nothing, so every consent is asked.

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// Tunables of the remembered sign-ins (QD-702).
type TlsSignInSettings struct {
	// How long a row is kept past its last sign-in: tls-5's 90 days (the plan's SignInRetention). Positive.
	Retention time.Duration
	// Rows one retention transaction deletes, and how long one retention run lasts before it leaves the rest to its
	// next run, as tls-3's daily counts are swept.
	RetentionBatchSize int
	RetentionRunBudget time.Duration
}

// tls-5's lifetime and the retention's batches. A fresh value each call.
func DefaultTlsSignInSettings() *TlsSignInSettings {
	return &TlsSignInSettings{
		Retention:          90 * 24 * time.Hour,
		RetentionBatchSize: 10000,
		RetentionRunBudget: 30 * time.Second,
	}
}

// One remembered sign-in: a visitor's user at a published origin.
type TlsSignIn struct {
	UserId server.Id
	// the network the sign-in named: the visitor's own under accounts and invited, the origin's under members
	NetworkId server.Id
	// https://<host>, with :<port> where the port is not 443, as the endpoint's client_id writes it
	Origin string
	// the client that signed in, nil where the sign-in held none
	ClientId *server.Id
	// the first and the last sign-in
	FirstTime time.Time
	LastTime  time.Time
	// whether the last sign-in consented to accept_charge
	AcceptCharge bool
}

// The visitor's remembered sign-in at origin, nil where none is remembered or the binary does not link MG5.
func GetTlsSignIn(ctx context.Context, userId server.Id, origin string) (signIn *TlsSignIn) {
	if !server.SidecarMg5Linked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		signIn = GetTlsSignInWithQuery(ctx, conn, userId, origin)
	})
	return
}

// Reads remembered consent on the caller's connection or transaction.
func GetTlsSignInWithQuery(ctx context.Context, query server.PgCanQuery, userId server.Id, origin string) (signIn *TlsSignIn) {
	if !server.SidecarMg5Linked() {
		return nil
	}
	result, err := query.Query(ctx,
		`SELECT network_id, ur_client_id, first_time, last_time, accept_charge
		FROM network_tls_sign_in
		WHERE user_id = $1 AND origin = $2`,
		userId, origin,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			signIn = &TlsSignIn{UserId: userId, Origin: origin}
			server.Raise(result.Scan(&signIn.NetworkId, &signIn.ClientId, &signIn.FirstTime, &signIn.LastTime, &signIn.AcceptCharge))
		}
	})
	return
}

// Orders authorization, redemption and revocation for a visitor and site, including their first sign-in and when
// the visitor changes networks. Callers use read committed and take this lock before reading or writing consent.
// The database clock, read after acquisition, orders writes across API instances.
func LockTlsSignInInTx(ctx context.Context, tx server.PgTx, userId server.Id, origin string) time.Time {
	var now time.Time
	server.Raise(tx.QueryRow(ctx,
		`SELECT clock_timestamp() AT TIME ZONE 'UTC' FROM pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"tls-sign-in:"+userId.String()+":"+origin,
	).Scan(&now))
	return now.UTC()
}

// Every sign-in the user's network remembers for the user, the newest first: what Account › Connected apps lists.
// Empty where the binary does not link MG5.
func ListTlsSignIns(ctx context.Context, userId server.Id, networkId server.Id) []*TlsSignIn {
	signIns := []*TlsSignIn{}
	if !server.SidecarMg5Linked() {
		return signIns
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT origin, ur_client_id, first_time, last_time, accept_charge
				FROM network_tls_sign_in
				WHERE user_id = $1 AND network_id = $2
				ORDER BY last_time DESC, origin
			`,
			userId,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				signIn := &TlsSignIn{UserId: userId, NetworkId: networkId}
				server.Raise(result.Scan(
					&signIn.Origin,
					&signIn.ClientId,
					&signIn.FirstTime,
					&signIn.LastTime,
					&signIn.AcceptCharge,
				))
				signIns = append(signIns, signIn)
			}
		})
	})
	return signIns
}

// Remembers a sign-in at signIn.LastTime: a new row takes it as its first sign-in too, and an existing row keeps its
// first sign-in and takes the rest. A binary that does not link MG5 remembers nothing.
func UpsertTlsSignIn(ctx context.Context, signIn *TlsSignIn) {
	if !server.SidecarMg5Linked() {
		return
	}
	server.Tx(ctx, func(tx server.PgTx) {
		LockTlsSignInInTx(ctx, tx, signIn.UserId, signIn.Origin)
		UpsertTlsSignInInTx(ctx, tx, signIn)
	}, server.TxReadCommitted)
}

// Writes remembered consent with the redemption that uses it. The caller holds the visitor's site lock.
func UpsertTlsSignInInTx(ctx context.Context, tx server.PgTx, signIn *TlsSignIn) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_tls_sign_in (
				user_id,
				network_id,
				origin,
				ur_client_id,
				first_time,
				last_time,
				accept_charge
			)
			VALUES ($1, $2, $3, $4, $5, $5, $6)
			ON CONFLICT (user_id, origin) DO UPDATE
			SET
				network_id = EXCLUDED.network_id,
				ur_client_id = EXCLUDED.ur_client_id,
				last_time = GREATEST(network_tls_sign_in.last_time, EXCLUDED.last_time),
				accept_charge = EXCLUDED.accept_charge
		`,
		signIn.UserId,
		signIn.NetworkId,
		signIn.Origin,
		signIn.ClientId,
		signIn.LastTime.UTC(),
		signIn.AcceptCharge,
	))
}

// Forgets the visitor's sign-in at origin, so the next asks consent again; false where none was remembered.
func RemoveTlsSignIn(ctx context.Context, userId server.Id, origin string) (removed bool) {
	if !server.SidecarMg5Linked() {
		return false
	}
	server.Tx(ctx, func(tx server.PgTx) {
		LockTlsSignInInTx(ctx, tx, userId, origin)
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM network_tls_sign_in WHERE user_id = $1 AND origin = $2`,
			userId,
			origin,
		))
		removed = 0 < tag.RowsAffected()
	}, server.TxReadCommitted)
	return
}

// The retention's batch: rows whose last sign-in is before $1, oldest first, skipping a network that holds a live
// §21.9 hold.
const removeExpiredTlsSignInsSql = `
	DELETE FROM network_tls_sign_in
	WHERE (user_id, origin) IN (
		SELECT sign_in.user_id, sign_in.origin
		FROM network_tls_sign_in sign_in
		WHERE
			sign_in.last_time < $1 AND
			NOT EXISTS (
				SELECT 1
				FROM abuse_legal_hold hold
				WHERE
					hold.network_id = sign_in.network_id AND
					hold.part = 0 AND
					(hold.expire_time IS NULL OR $2 < hold.expire_time)
			)
		ORDER BY sign_in.last_time
		LIMIT $3
		FOR UPDATE SKIP LOCKED
	)
`

// Deletes the remembered sign-ins Retention past their last sign-in, oldest first, in batches. Returns how many went
// and whether the run left some for the next. The daily retention pass runs it (tls-signin-charge-api wires it there).
func RemoveExpiredTlsSignIns(ctx context.Context, now time.Time) (removedCount int64, more bool) {
	return RemoveExpiredTlsSignInsWithSettings(ctx, now, DefaultTlsSignInSettings())
}

// RemoveExpiredTlsSignIns under settings.
func RemoveExpiredTlsSignInsWithSettings(ctx context.Context, now time.Time, settings *TlsSignInSettings) (removedCount int64, more bool) {
	if !server.SidecarMg5Linked() {
		return 0, false
	}
	cutoff := now.UTC().Add(-settings.Retention)
	return removeRetentionBatches(
		ctx,
		RetentionTableTlsSignIn,
		settings.RetentionBatchSize,
		time.Now().Add(settings.RetentionRunBudget),
		func(tx server.PgTx) int64 {
			tag := server.RaisePgResult(tx.Exec(ctx, removeExpiredTlsSignInsSql, cutoff, now.UTC(), settings.RetentionBatchSize))
			return tag.RowsAffected()
		},
	)
}

// The user's verified emails, normalized, each once: what the invited audience hashes against an endpoint's invite
// list (TlsInviteHash; the owner's answer to tls-signin-plan-invite-identity, QD-1503). An email counts as verified
// where the account holds it by a proof, as a claim's hold reads it (auth_user_auth_claim.go's proven): a verified
// email sign-in, an Apple, Google or Microsoft sign-in with the email, or the email an account created by one of those
// holds. An unverified sign-in, a phone and a wallet name none. The emails never leave the caller's comparison.
func GetTlsVisitorVerifiedEmails(ctx context.Context, userId server.Id) []string {
	userAuths := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT user_auth
				FROM network_user_auth_password
				WHERE user_id = $1 AND auth_type = $2 AND verified
				UNION
				SELECT user_auth
				FROM network_user_auth_sso
				WHERE user_id = $1
				UNION
				SELECT user_auth
				FROM network_user
				WHERE user_id = $1 AND user_auth IS NOT NULL AND auth_type IN ($3, $4, $5)
			`,
			userId,
			string(UserAuthTypeEmail),
			string(AuthTypeApple),
			string(AuthTypeGoogle),
			string(AuthTypeMicrosoft),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var userAuth string
				server.Raise(result.Scan(&userAuth))
				userAuths = append(userAuths, userAuth)
			}
		})
	})
	emails := []string{}
	seen := map[string]bool{}
	for _, userAuth := range userAuths {
		email, userAuthType := NormalUserAuth(userAuth)
		if userAuthType != UserAuthTypeEmail || email == "" || seen[email] {
			continue
		}
		seen[email] = true
		emails = append(emails, email)
	}
	return emails
}
