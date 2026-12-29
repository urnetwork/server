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
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A code that descends from an API key is refused once the key is removed (§7.4),
// and the login it mints carries the key's id, so removing the key ends the login
// too (session.ByJwt.ApiKeyId). DeleteApiKey deletes the key's codes in its own
// transaction; these reads refuse a code whose key went any other way, and they
// hold up against that delete in either order: a redemption that locks the code
// first commits a login the delete then ends, and one that comes second finds no
// code. A binary that does not link MG0 has no api_key_id to read.
//
// A code of a limited sign-in (auth_code.limited, MG0 too) logs in with a limited
// one (session/limited_sign_in.go). A binary that does not link MG0 makes no such
// code (AuthCodeCreate).
//
// A code logs in as the person who made it, in its network: a personal
// network's owner, or in a team the person's live membership, no JIT pending
// one, whose member_id the login names, since a person's own account is the
// person's in a team as in a personal network (QD-1716), the first Owner of a
// network converted into a team in place among them. A binary that does not
// link MG6 has no members, and a code logs in as its network's owner alone.
func authCodeLoginSession(args *AuthCodeLoginArgs, clientSession *session.ClientSession) (response *AuthCodeLoginResult, returnErr error) {
	apiKeyColumn := "NULL::uuid"
	limitedColumn, teamSsoColumn := "NULL::bool", "NULL::bool"
	liveApiKeySql := ""
	memberColumn := "NULL::uuid"
	memberJoin := ""
	memberHeld := "false"
	if server.SidecarMg6Linked() {
		memberColumn = "m.member_id"
		memberJoin = ` LEFT JOIN network_member m ON m.network_id=n.network_id AND m.user_id=u.user_id AND NOT m.pending`
		memberHeld = "m.member_id IS NOT NULL"
	}
	if server.SidecarMg0Linked() {
		apiKeyColumn = "c.api_key_id"
		limitedColumn, teamSsoColumn = "c.limited", "c.team_sso"
		liveApiKeySql = ` AND (c.api_key_id IS NULL OR EXISTS (SELECT 1 FROM account_api_key k WHERE k.api_key_id=c.api_key_id AND k.network_id=c.network_id))`
	}
	// who a refusal reads as the code's maker, as the login does
	maker := &authCodeMakerSql{
		join:       memberJoin,
		held:       memberHeld,
		liveApiKey: liveApiKeySql,
	}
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
			var apiKeyId *server.Id
			var memberId *server.Id
			var limited, teamSso *bool
			found := false
			refusal := ""
			now := server.NowUtc()
			server.Db(ctx, func(conn server.PgConn) {
				err := conn.QueryRow(ctx, `SELECT c.network_id,c.user_id,c.create_time,c.end_time,c.principal,n.network_name,`+apiKeyColumn+`,`+limitedColumn+`,`+teamSsoColumn+`,CASE WHEN n.admin_user_id=u.user_id THEN NULL::uuid ELSE `+memberColumn+` END FROM auth_code c JOIN network n ON n.network_id=c.network_id JOIN network_user u ON u.user_id=c.user_id`+memberJoin+` WHERE (n.admin_user_id=u.user_id OR `+memberHeld+`) AND c.auth_code=$1 AND c.active AND c.remaining_uses>0 AND $2<c.end_time AND u.credential_change_time<=c.create_time`+liveApiKeySql, args.AuthCode, now).Scan(&networkId, &userId, &lineage, &end, &principal, &name, &apiKeyId, &limited, &teamSso, &memberId)
				if errors.Is(err, pgx.ErrNoRows) {
					refusal = authCodeRefusal(ctx, conn, args.AuthCode, codeHash, now, maker)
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
			credential.ApiKeyId = apiKeyId
			credential.Limited = limited != nil && *limited
			credential.TeamSso = teamSso != nil && *teamSso
			// a team's code logs in as its maker's membership
			credential.MemberId = memberId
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
			server.Raise(session.RefuseOutsideTeamIdpInTx(ctx, tx, credential))
			var codeId server.Id
			var origin *server.Id
			var uses int
			now := server.NowUtc()
			err := tx.QueryRow(ctx, `SELECT c.auth_code_id,c.origin_session_id,c.remaining_uses FROM auth_code c WHERE c.auth_code=$1 AND c.network_id=$2 AND c.active AND $3<c.end_time AND c.remaining_uses>0`+liveApiKeySql+` FOR UPDATE`, args.AuthCode, networkId, now).Scan(&codeId, &origin, &uses)
			if errors.Is(err, pgx.ErrNoRows) {
				// prepared earlier, and expired, used or revoked since
				result = &AuthCodeLoginResult{Error: &AuthCodeLoginError{Message: authCodeRefusal(ctx, tx, args.AuthCode, codeHash, now, maker)}}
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

// The SQL of who may log in with a code, as authCodeLoginSession builds it: a
// team's live member besides the network's owner (MG6), and a code an API key
// made only while the key is live (MG0). Each is empty, or false for held, in
// a binary that does not link its group.
type authCodeMakerSql struct {
	// joins network_member m to n and u
	join string
	// the condition that u holds the network as a member
	held string
	// a condition " AND (...)" that the code's API key, if any, is live
	liveApiKey string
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
//   - its row revoked, with no use left or inactive, the account's sign-in
//     changed after it was made (sign-out and password reset do both), or
//     the API key that made it revoked: replaced;
//   - no row, and a consumed redemption of it: used (the last use deletes
//     the row, and a redemption is kept a day past the code's end);
//   - otherwise never made, or reaped since: invalid.
//
// A code is read as the login reads its maker (maker): the network's owner,
// or a team's live member.
func authCodeRefusal(ctx context.Context, conn authCodeRowQuerier, authCode string, codeHash string, now time.Time, maker *authCodeMakerSql) string {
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
		`SELECT $2 < c.end_time, c.active AND 0 < c.remaining_uses AND u.credential_change_time <= c.create_time`+maker.liveApiKey+` FROM auth_code c JOIN network n ON n.network_id = c.network_id JOIN network_user u ON u.user_id = c.user_id`+maker.join+` WHERE (n.admin_user_id = u.user_id OR `+maker.held+`) AND c.auth_code = $1`,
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
