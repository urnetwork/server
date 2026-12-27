// Auth-code redemption commits one immutable session and one use per request ID.
package model

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

func authCodeLoginSession(args *AuthCodeLoginArgs, clientSession *session.ClientSession) (response *AuthCodeLoginResult, returnErr error) {
	return server.HandleError2(func() (*AuthCodeLoginResult, error) {
		ctx := clientSession.Ctx
		hash := sha256.Sum256([]byte(args.AuthCode))
		codeHash := hex.EncodeToString(hash[:])
		requestId := server.NewId()
		if args.RequestId != nil {
			requestId = *args.RequestId
			if requestId == (server.Id{}) {
				return nil, &session.SessionError{Code: "invalid_request", Status: 400}
			}
		}
		var networkId server.Id
		var encoded []byte
		var status string
		var saved []byte
		var fingerprint string
		var credential *session.ByJwt
		// Reads what this request id redeemed so far. Answered when that decides
		// the request: another code's id is refused, and a redemption that
		// committed gives the session it minted.
		readRedemption := func() (result *AuthCodeLoginResult, answered bool, returnErr error) {
			server.Db(ctx, func(conn server.PgConn) {
				err := conn.QueryRow(ctx, `SELECT network_id,credential,status,result,fingerprint FROM auth_code_redemption WHERE request_id=$1`, requestId).Scan(&networkId, &encoded, &status, &saved, &fingerprint)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					server.Raise(err)
				}
			})
			if fingerprint != "" && fingerprint != codeHash {
				return nil, true, &session.SessionError{Code: "request_id_conflict", Status: 409}
			}
			if len(encoded) > 0 {
				credential = &session.ByJwt{}
				server.Raise(json.Unmarshal(encoded, credential))
			}
			if status != "consumed" {
				return nil, false, nil
			}
			if err := session.ValidateByJwtState(ctx, credential, false); err != nil {
				return nil, true, err
			}
			result = &AuthCodeLoginResult{}
			server.Raise(json.Unmarshal(saved, result))
			clientSession.WithByJwt(credential).ObserveAuthenticatedUse()
			return result, true, nil
		}
		if result, answered, err := readRedemption(); answered {
			return result, err
		}
		if credential == nil {
			var userId server.Id
			var name, principal string
			var lineage, end time.Time
			found := false
			refusal := ""
			now := server.NowUtc()
			server.Db(ctx, func(conn server.PgConn) {
				err := conn.QueryRow(ctx, `SELECT c.network_id,c.user_id,c.create_time,c.end_time,c.principal,n.network_name FROM auth_code c JOIN network n ON n.network_id=c.network_id JOIN network_user u ON u.user_id=c.user_id AND n.admin_user_id=u.user_id WHERE c.auth_code=$1 AND c.active AND c.remaining_uses>0 AND $2<c.end_time AND u.credential_change_time<=c.create_time`, args.AuthCode, now).Scan(&networkId, &userId, &lineage, &end, &principal, &name)
				if errors.Is(err, pgx.ErrNoRows) {
					refusal = authCodeRefusal(ctx, conn, args.AuthCode, codeHash, now)
					return
				}
				server.Raise(err)
				found = true
			})
			if !found {
				// A copy of this request can redeem the code between the two reads.
				// The last use takes the code and records the redemption in one
				// commit, so a code taken that way has its redemption by now.
				if result, answered, err := readRedemption(); answered {
					return result, err
				}
				return &AuthCodeLoginResult{Error: &AuthCodeLoginError{Message: refusal}}, nil
			}
			credential = session.NewByJwtWithCreateTime(networkId, userId, name, lineage, false, IsProFresh(ctx, &networkId))
			credential.Principal = principal
			session.PrepareSessionMint(credential, true)
			server.Tx(ctx, func(tx server.PgTx) {
				server.Raise(session.LockSessionLifecycle(ctx, tx, networkId, false))
				rows, err := tx.Query(ctx, `SELECT r.role FROM auth_code_role r JOIN auth_code c ON c.auth_code_id=r.auth_code_id WHERE c.auth_code=$1 ORDER BY r.role`, args.AuthCode)
				credential.Roles = nil
				server.WithPgResult(rows, err, func() {
					for rows.Next() {
						var role string
						server.Raise(rows.Scan(&role))
						credential.Roles = append(credential.Roles, role)
					}
				})
				encoded, err = json.Marshal(credential)
				server.Raise(err)
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO auth_code_redemption(code_sha256,request_id,network_id,fingerprint,credential,status,retain_until) VALUES($1,$2,$3,$1,$4,'prepared',$5) ON CONFLICT(request_id) DO NOTHING`, codeHash, requestId, networkId, encoded, end.Add(24*time.Hour)))
			}, server.TxReadCommitted)
		}
		var result *AuthCodeLoginResult
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(session.LockSessionLifecycle(ctx, tx, networkId, false))
			server.Raise(tx.QueryRow(ctx, `SELECT credential,status,result,fingerprint FROM auth_code_redemption WHERE request_id=$1 FOR UPDATE`, requestId).Scan(&encoded, &status, &saved, &fingerprint))
			// A competing payload may win preparation after the initial read.
			// Refuse it before interpreting another account's saved credential.
			if fingerprint != codeHash {
				server.Raise(&session.SessionError{Code: "request_id_conflict", Status: 409})
			}
			server.Raise(json.Unmarshal(encoded, credential))
			server.Raise(session.ValidateByJwtStateInTx(ctx, tx, credential, false))
			if status == "consumed" {
				result = &AuthCodeLoginResult{}
				server.Raise(json.Unmarshal(saved, result))
				return
			}
			var codeId server.Id
			var origin *server.Id
			var uses int
			now := server.NowUtc()
			err := tx.QueryRow(ctx, `SELECT auth_code_id,origin_session_id,remaining_uses FROM auth_code WHERE auth_code=$1 AND network_id=$2 AND active AND $3<end_time AND remaining_uses>0 FOR UPDATE`, args.AuthCode, networkId, now).Scan(&codeId, &origin, &uses)
			if errors.Is(err, pgx.ErrNoRows) {
				// prepared earlier, and expired, used or revoked since
				result = &AuthCodeLoginResult{Error: &AuthCodeLoginError{Message: authCodeRefusal(ctx, tx, args.AuthCode, codeHash, now)}}
				return
			}
			server.Raise(err)
			signed, err := session.RegisterAndSignInTx(ctx, tx, credential, "auth_code", origin, true)
			server.Raise(err)
			if uses > 1 {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE auth_code SET remaining_uses=remaining_uses-1 WHERE auth_code_id=$1`, codeId))
			} else {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM auth_code_role WHERE auth_code_id=$1`, codeId))
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM auth_code WHERE auth_code_id=$1`, codeId))
			}
			result = &AuthCodeLoginResult{ByJwt: signed}
			saved, err = json.Marshal(result)
			server.Raise(err)
			server.RaisePgResult(tx.Exec(ctx, `UPDATE auth_code_redemption SET status='consumed',result=$3 WHERE code_sha256=$1 AND request_id=$2`, codeHash, requestId, saved))
		}, server.TxReadCommitted)
		if result != nil && result.Error == nil {
			clientSession.WithByJwt(credential).ObserveAuthenticatedUse()
		}
		return result, nil
	}, func(err error) (*AuthCodeLoginResult, error) { return nil, err })
}

// The QueryRow of a pooled connection or of a transaction.
type authCodeRowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// authCodeRefusal is what a code that redeems nothing is answered with: why,
// as far as the code's own records tell. One "Invalid auth code." for every
// case left a holder who pasted part of the code unable to tell what to do
// (the usage review of 2026-12-07). The code is its holder's unguessable
// secret, so its state is no other account's data. In order:
//   - not the shape AuthCodeCreate mints (cut short, its padding lost, a
//     character outside its alphabet): incomplete;
//   - its row past its end time: expired;
//   - its row revoked, with no use left or inactive, or the account's
//     sign-in changed after it was made (sign-out and password reset do
//     both): replaced;
//   - no row, and a consumed redemption of it: used (the last use deletes
//     the row, and a redemption is kept a day past the code's end);
//   - otherwise never made, or reaped since: invalid.
func authCodeRefusal(ctx context.Context, conn authCodeRowQuerier, authCode string, codeHash string, now time.Time) string {
	// the shape AuthCodeCreate mints: the URL-safe base64 of authCodeByteCount
	// bytes, its padding included
	if len(authCode) != base64.URLEncoding.EncodedLen(authCodeByteCount) {
		return authCodeIncompleteMessage
	}
	if decoded, err := base64.URLEncoding.DecodeString(authCode); err != nil || len(decoded) != authCodeByteCount {
		return authCodeIncompleteMessage
	}
	var unexpired, redeemable bool
	err := conn.QueryRow(
		ctx,
		`SELECT $2 < c.end_time, c.active AND 0 < c.remaining_uses AND u.credential_change_time <= c.create_time FROM auth_code c JOIN network n ON n.network_id = c.network_id JOIN network_user u ON u.user_id = c.user_id AND n.admin_user_id = u.user_id WHERE c.auth_code = $1`,
		authCode,
		now,
	).Scan(&unexpired, &redeemable)
	if err == nil {
		switch {
		case !unexpired:
			return authCodeExpiredMessage
		case !redeemable:
			return authCodeReplacedMessage
		}
		// redeemable as of this read: whatever refused it is gone
		return authCodeInvalidMessage
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		server.Raise(err)
	}
	used := false
	server.Raise(conn.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM auth_code_redemption WHERE code_sha256 = $1 AND status = 'consumed')`,
		codeHash,
	).Scan(&used))
	if used {
		return authCodeUsedMessage
	}
	return authCodeInvalidMessage
}
