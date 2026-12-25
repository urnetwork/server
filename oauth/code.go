package oauth

// Authorization codes and refresh tokens.
//
// Both are opaque random values stored only as a hash: the raw value exists in
// the response to the client and nowhere else, so a database read cannot
// recover a usable credential.
//
// Codes are single use. A second redemption is not merely refused -- under
// oauth 2.1 it means the code leaked, so the redemption is recorded and the
// replay is detectable. Refresh tokens rotate for the same reason: each use
// issues a successor in the same family and retires its predecessor, and
// presenting a retired token revokes the entire family. A code used twice
// revokes the family its exchange issued in the same way, once the second use
// proves what the first proved. An exact resend of the request that redeemed a
// code or rotated a token, made briefly after it from its network, is answered
// with that request's answer instead (code_replay.go, refresh_replay.go).

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

var (
	ErrInvalidCode         = errors.New("invalid authorization code")
	ErrInvalidRefreshToken = errors.New("invalid refresh token")
	ErrPkceFailed          = errors.New("pkce verification failed")
)

const (
	PkceMethodS256 = "S256"
	// oauth 2.1 removes `plain`; only S256 is accepted
)

// A minted authorization code, and everything the token exchange must check
// it against.
type AuthorizationCode struct {
	ClientId            string
	UserId              server.Id
	NetworkId           server.Id
	RedirectUri         string
	CodeChallenge       string
	CodeChallengeMethod string
	Resource            string
	Scopes              []string
	Nonce               string
	Principal           string
	Roles               []string
	AuthTime            time.Time
	// An edge login's signing-in client (api-11), which its ID token names as
	// ur_client_id; nil for a sign-in that held none and for every other code.
	// Stored only where the binary links MG5 (server.SidecarMg5Linked), which
	// every edge origin needs.
	UrClientId *server.Id
	// An accept-charge edge login's signed charge grant (charge_grant.go), ""
	// for every other code. Stored only as charge_grant_seal, encrypted under
	// the code itself, from the mint until the redemption (api-11), and only
	// where the binary links MG5.
	ChargeGrant string
	// When the code was minted. Edge sign-ins use the database clock under the site's consent lock.
	CreateTime time.Time
}

// Mints a single use authorization code and returns the raw value, which is
// the only place it exists in the clear.
func CreateAuthorizationCode(ctx context.Context, code *AuthorizationCode) (string, error) {
	codeStr, err := newAuthorizationCode(code)
	if err != nil {
		return "", err
	}

	server.Tx(ctx, func(tx server.PgTx) {
		insertAuthorizationCodeInTx(ctx, tx, codeStr, code)
	})

	return codeStr, nil
}

// Checks a code before it is minted, and draws its raw value.
func newAuthorizationCode(code *AuthorizationCode) (string, error) {
	// a code without a challenge is minted only for a confidential client
	// (grant.go), and redeemed only by one that authenticates (code.go)
	if code.CodeChallenge == "" {
		if code.CodeChallengeMethod != "" {
			return "", fmt.Errorf("code_challenge_method without code_challenge")
		}
	} else if code.CodeChallengeMethod != PkceMethodS256 {
		return "", fmt.Errorf("unsupported code_challenge_method %q", code.CodeChallengeMethod)
	}
	if code.Resource == "" {
		return "", fmt.Errorf("resource is required")
	}
	return newOpaqueToken()
}

func insertAuthorizationCodeInTx(ctx context.Context, tx server.PgTx, codeStr string, code *AuthorizationCode) {
	rolesJson, err := json.Marshal(code.Roles)
	server.Raise(err)

	now := code.CreateTime
	if now.IsZero() {
		now = server.NowUtc()
	}

	server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO oauth_authorization_code (
			code_hash,
			client_id,
			user_id,
			network_id,
			redirect_uri,
			code_challenge,
			code_challenge_method,
			resource,
			scope,
			nonce,
			principal,
			roles_json,
			auth_time,
			create_time,
			expire_time
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		`,
		tokenHash(codeStr),
		code.ClientId,
		code.UserId,
		code.NetworkId,
		code.RedirectUri,
		code.CodeChallenge,
		code.CodeChallengeMethod,
		code.Resource,
		FormatScope(code.Scopes),
		code.Nonce,
		code.Principal,
		string(rolesJson),
		code.AuthTime,
		now,
		now.Add(DefaultGrantTokenSettings().AuthorizationCodeDuration),
	))

	// an edge login's signing-in client and sealed charge grant, in the columns
	// MG5 adds
	if (code.UrClientId != nil || code.ChargeGrant != "") && server.SidecarMg5Linked() {
		var chargeGrantSeal []byte
		if code.ChargeGrant != "" {
			chargeGrantSeal, err = sealChargeGrant(codeStr, code.ChargeGrant)
			server.Raise(err)
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE oauth_authorization_code
			SET
				ur_client_id = $2,
				charge_grant_seal = $3
			WHERE code_hash = $1
			`,
			tokenHash(codeStr),
			code.UrClientId,
			chargeGrantSeal,
		))
	}
}

// Redeems a code, verifying the pkce verifier, the redirect uri, the client,
// and the resource. The redemption and all checks happen in one transaction so
// two concurrent exchanges cannot both succeed.
func RedeemAuthorizationCode(
	ctx context.Context,
	codeStr string,
	clientId string,
	redirectUri string,
	codeVerifier string,
	// empty matches the resource the code was minted for
	resource string,
	// the client proved a secret; only then may a code without a pkce
	// challenge be redeemed
	clientAuthenticated bool,
) (code *AuthorizationCode, returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		code, _, returnErr = redeemAuthorizationCodeInTx(
			ctx,
			tx,
			codeStr,
			clientId,
			redirectUri,
			codeVerifier,
			resource,
			clientAuthenticated,
			nil,
		)
	})
	return
}

// A redeemed code presented again by a request that would have redeemed it:
// the same client, redirect uri and resource, with the verifier of the code's
// pkce challenge (or the client's authentication, for a code minted without
// one), while the account's credentials are still those the code was
// approved under. Such a presentation proves what the redeeming request
// proved, so it is either an exact resend of that request, which is answered
// with its answer, or a second use of the code, which revokes what the code
// issued (code_replay.go).
type codeRedemption struct {
	RedeemTime time.Time
	// minted with a pkce challenge, which the presentation's verifier matched
	Challenged bool
	// the family of the refresh token the redeeming exchange issued; nil when
	// it issued none, or a release before the column redeemed the code
	RefreshFamilyId *server.Id
}

// Redeems a code in the caller's transaction, as RedeemAuthorizationCode
// does. `issue`, when set, runs once the code has passed every check and
// before it is marked redeemed, and returns the family of the refresh token
// it issued, nil for none, which the code records: an error from it redeems
// nothing, and what it writes in the transaction commits with the redemption
// or not at all.
//
// A code already redeemed is refused. When the presentation would have
// redeemed it, the refusal comes with the redemption, which the caller
// answers an exact resend from, or revokes the family of.
func redeemAuthorizationCodeInTx(
	ctx context.Context,
	tx server.PgTx,
	codeStr string,
	clientId string,
	redirectUri string,
	codeVerifier string,
	resource string,
	clientAuthenticated bool,
	issue func(code *AuthorizationCode) (refreshFamilyId *server.Id, err error),
) (code *AuthorizationCode, redemption *codeRedemption, returnErr error) {
	codeHash := tokenHash(codeStr)
	// a binary that does not link MG5 has neither of its columns to read
	mg5Columns := "NULL::uuid, NULL::bytea"
	clearChargeGrantSeal := ""
	if server.SidecarMg5Linked() {
		mg5Columns = "ur_client_id, charge_grant_seal"
		// the seal goes with the redemption that opens it
		clearChargeGrantSeal = ", charge_grant_seal = NULL"
	}

	var (
		storedClientId    string
		userId            server.Id
		networkId         server.Id
		storedRedirectUri string
		codeChallenge     string
		challengeMethod   string
		storedResource    string
		scope             string
		nonce             *string
		principal         *string
		rolesJson         *string
		authTime          time.Time
		createTime        time.Time
		expireTime        time.Time
		redeemTime        *time.Time
		refreshFamilyId   *server.Id
		urClientId        *server.Id
		chargeGrantSeal   []byte
	)

	result, err := tx.Query(
		ctx,
		`
		SELECT
			client_id,
			user_id,
			network_id,
			redirect_uri,
			code_challenge,
			code_challenge_method,
			resource,
			scope,
			nonce,
			principal,
			roles_json,
			auth_time,
			create_time,
			expire_time,
			redeem_time,
			refresh_family_id,
			`+mg5Columns+`
		FROM oauth_authorization_code
		WHERE code_hash = $1
		FOR UPDATE
		`,
		codeHash,
	)

	found := false
	server.WithPgResult(result, err, func() {
		if result.Next() {
			found = true
			server.Raise(result.Scan(
				&storedClientId,
				&userId,
				&networkId,
				&storedRedirectUri,
				&codeChallenge,
				&challengeMethod,
				&storedResource,
				&scope,
				&nonce,
				&principal,
				&rolesJson,
				&authTime,
				&createTime,
				&expireTime,
				&redeemTime,
				&refreshFamilyId,
				&urClientId,
				&chargeGrantSeal,
			))
		}
	})

	if !found {
		return nil, nil, ErrInvalidCode
	}

	// what the presentation must match to redeem the code, its expiry aside;
	// checked of a redeemed code too
	presentationErr := func() error {
		if storedClientId != clientId {
			return fmt.Errorf("%w: client mismatch", ErrInvalidCode)
		}
		if storedRedirectUri != redirectUri {
			return fmt.Errorf("%w: redirect_uri mismatch", ErrInvalidCode)
		}
		// the resource the token is minted for must be the one consent was
		// given for, or the audience binding means nothing
		if resource != "" && storedResource != resource {
			return fmt.Errorf("%w: resource mismatch", ErrInvalidCode)
		}
		if codeChallenge == "" {
			// minted only for a confidential client (grant.go), so it is
			// redeemed only by one that authenticated
			if !clientAuthenticated {
				return ErrPkceFailed
			}
		} else if !verifyPkce(codeChallenge, codeVerifier) {
			return ErrPkceFailed
		}
		// a credential rotation after the approval (a password reset, a
		// sign-out-all) ends it
		if !credentialCurrentInTx(ctx, tx, userId, authTime) {
			return fmt.Errorf("%w: the account's credentials changed after the approval", ErrInvalidCode)
		}
		return nil
	}

	if redeemTime != nil {
		// oauth 2.1: a replayed code means it leaked, and nothing is issued.
		// Only a presentation that would have redeemed the code can be an
		// exact resend of the redeeming request, whose answer it may be given
		// again, or a second use, which revokes what the code issued; any
		// other presentation proves nothing and changes nothing.
		if presentationErr() == nil {
			redemption = &codeRedemption{
				RedeemTime:      *redeemTime,
				Challenged:      codeChallenge != "",
				RefreshFamilyId: refreshFamilyId,
			}
		}
		return nil, redemption, fmt.Errorf("%w: already redeemed", ErrInvalidCode)
	}
	if server.NowUtc().After(expireTime) {
		return nil, nil, fmt.Errorf("%w: expired", ErrInvalidCode)
	}
	if err := presentationErr(); err != nil {
		return nil, nil, err
	}

	roles := []string{}
	if rolesJson != nil {
		json.Unmarshal([]byte(*rolesJson), &roles)
	}

	// "" for a code that carries none, or whose seal it does not open
	chargeGrant := ""
	if 0 < len(chargeGrantSeal) {
		chargeGrant, _ = openChargeGrant(codeStr, chargeGrantSeal)
	}

	code = &AuthorizationCode{
		ClientId:            storedClientId,
		UserId:              userId,
		NetworkId:           networkId,
		RedirectUri:         storedRedirectUri,
		CodeChallenge:       codeChallenge,
		CodeChallengeMethod: challengeMethod,
		Resource:            storedResource,
		Scopes:              ParseScope(scope),
		AuthTime:            authTime,
		UrClientId:          urClientId,
		ChargeGrant:         chargeGrant,
		CreateTime:          createTime,
	}
	if nonce != nil {
		code.Nonce = *nonce
	}
	if principal != nil {
		code.Principal = *principal
	}
	code.Roles = roles

	var issuedRefreshFamilyId *server.Id
	if issue != nil {
		var err error
		issuedRefreshFamilyId, err = issue(code)
		if err != nil {
			return nil, nil, err
		}
	}

	server.RaisePgResult(tx.Exec(
		ctx,
		`
		UPDATE oauth_authorization_code
		SET
			redeem_time = $2,
			refresh_family_id = $3`+clearChargeGrantSeal+`
		WHERE code_hash = $1
		`,
		codeHash,
		server.NowUtc(),
		issuedRefreshFamilyId,
	))

	return code, nil, nil
}

// The grant a refresh token carries forward.
type RefreshToken struct {
	FamilyId  server.Id
	ClientId  string
	UserId    server.Id
	NetworkId server.Id
	Resource  string
	Scopes    []string
	Principal string
	Roles     []string
	AuthTime  time.Time
}

// Issues a refresh token in a new family. Used at code exchange.
func CreateRefreshToken(ctx context.Context, refreshToken *RefreshToken) (string, error) {
	refreshToken.FamilyId = server.NewId()
	return insertRefreshToken(ctx, refreshToken)
}

// Issues a refresh token in a new family, in the caller's transaction, as
// CreateRefreshToken does.
func createRefreshTokenInTx(ctx context.Context, tx server.PgTx, refreshToken *RefreshToken) (string, error) {
	refreshToken.FamilyId = server.NewId()
	return insertRefreshTokenInTx(ctx, tx, refreshToken)
}

// Rotates a refresh token: verifies the presented one, retires it, and issues
// a successor in the same family.
//
// Presenting an already-rotated or revoked token revokes the whole family.
// That is the reuse detection oauth 2.1 requires for public clients: a token
// that has already been exchanged should never be seen again, so seeing it
// means either the client or an attacker has a copy, and neither should keep
// working.
//
// `requestedScopes` narrows the grant, and is validated INSIDE the transaction
// before the token is marked rotated. Checking it afterwards would consume the
// token on a request that then fails, leaving the caller holding a dead token
// and tripping reuse detection on its next honest attempt.
//
// The successor is written in the transaction that marks the token rotated,
// so a rotation commits with its successor or not at all: a request that ends
// before the commit leaves the token usable.
func RotateRefreshToken(
	ctx context.Context,
	tokenStr string,
	clientId string,
	requestedScopes []string,
) (refreshToken *RefreshToken, nextTokenStr string, returnErr error) {
	return rotateRefreshToken(ctx, tokenStr, clientId, requestedScopes, nil, nil)
}

// Rotates as RotateRefreshToken does, and asks replayRotation, when set, about
// a rotated token its own client presents again before the family is revoked:
// true answers errRefreshTokenReplayed and keeps the family, for an exact
// resend of the request that rotated it (refresh_replay.go). It is asked
// outside the transaction, which holds the token's row only while it is read.
//
// `issue`, when set, runs in the rotation's transaction once the token has
// passed every check, before anything is written, with the grant the
// successor carries: an error from it rotates nothing and leaves the token
// usable, and what it reads in the transaction is read under the token's row
// lock. Refresh signs the rotation's tokens there, so a rotation commits with
// its whole answer.
func rotateRefreshToken(
	ctx context.Context,
	tokenStr string,
	clientId string,
	requestedScopes []string,
	replayRotation func(familyId server.Id, rotateTime time.Time) bool,
	issue func(tx server.PgTx, grant *RefreshToken) error,
) (refreshToken *RefreshToken, nextTokenStr string, returnErr error) {
	tokenHashValue := tokenHash(tokenStr)

	var (
		familyId     server.Id
		reuseFamily  bool
		revokeFamily bool
		// the rotation of a token its own client presented again, which
		// replayRotation is asked about
		replayRotateTime *time.Time
	)

	server.Tx(ctx, func(tx server.PgTx) {
		// Tx may rerun the callback
		refreshToken, nextTokenStr, returnErr = nil, "", nil
		reuseFamily, revokeFamily, replayRotateTime = false, false, nil

		var (
			storedClientId string
			userId         server.Id
			networkId      server.Id
			resource       string
			scope          string
			principal      *string
			rolesJson      *string
			authTime       time.Time
			expireTime     time.Time
			rotateTime     *time.Time
			revokeTime     *time.Time
		)

		result, err := tx.Query(
			ctx,
			`
			SELECT
				family_id,
				client_id,
				user_id,
				network_id,
				resource,
				scope,
				principal,
				roles_json,
				auth_time,
				expire_time,
				rotate_time,
				revoke_time
			FROM oauth_refresh_token
			WHERE token_hash = $1
			FOR UPDATE
			`,
			tokenHashValue,
		)

		found := false
		server.WithPgResult(result, err, func() {
			if result.Next() {
				found = true
				server.Raise(result.Scan(
					&familyId,
					&storedClientId,
					&userId,
					&networkId,
					&resource,
					&scope,
					&principal,
					&rolesJson,
					&authTime,
					&expireTime,
					&rotateTime,
					&revokeTime,
				))
			}
		})

		if !found {
			returnErr = ErrInvalidRefreshToken
			return
		}

		if rotateTime != nil || revokeTime != nil {
			// reuse of a retired token: treat the family as compromised,
			// unless it is an exact resend of the request that rotated it
			if rotateTime != nil && revokeTime == nil && storedClientId == clientId {
				replayRotateTime = rotateTime
			}
			reuseFamily = true
			returnErr = fmt.Errorf("%w: reused", ErrInvalidRefreshToken)
			return
		}
		if server.NowUtc().After(expireTime) {
			returnErr = fmt.Errorf("%w: expired", ErrInvalidRefreshToken)
			return
		}
		if storedClientId != clientId {
			returnErr = fmt.Errorf("%w: client mismatch", ErrInvalidRefreshToken)
			return
		}
		// A credential rotation after the approval (a password reset, a
		// sign-out-all) ends the grant. The rotation revokes the family
		// (RevokeUserGrantsInTx); this also refuses a successor that a
		// refresh running across the rotation wrote after it.
		if !credentialCurrentInTx(ctx, tx, userId, authTime) {
			revokeFamily = true
			returnErr = fmt.Errorf("%w: the account's credentials changed after the approval", ErrInvalidRefreshToken)
			return
		}
		// The approver may still connect an application to the network: a
		// member that was removed, or whose role no longer allows it, and a
		// network that is gone keep no application. The removal ends them in
		// its own transaction (model's endNetworkMemberApplicationsInTx); this
		// is for every path that does not.
		if !model.OauthApproverStandsInTx(ctx, tx, networkId, userId) {
			revokeFamily = true
			returnErr = fmt.Errorf("%w: the approver may no longer connect an application to the network", ErrInvalidRefreshToken)
			return
		}

		grantedScopes := ParseScope(scope)
		// a refresh may narrow the grant, never widen it. Checked before the
		// update so a rejected request leaves the token usable: consuming it
		// here would leave an honest client holding a dead token, and its next
		// attempt would look like reuse and revoke the family
		if 0 < len(requestedScopes) {
			// each scope once, however often the request names it
			narrowedScopes := []string{}
			for _, requested := range requestedScopes {
				if !HasScope(grantedScopes, requested) {
					returnErr = fmt.Errorf("%w: scope exceeds the grant", ErrInvalidRefreshToken)
					return
				}
				if !HasScope(narrowedScopes, requested) {
					narrowedScopes = append(narrowedScopes, requested)
				}
			}
			grantedScopes = narrowedScopes
		}
		scope = FormatScope(grantedScopes)

		roles := []string{}
		if rolesJson != nil {
			json.Unmarshal([]byte(*rolesJson), &roles)
		}

		grant := &RefreshToken{
			FamilyId:  familyId,
			ClientId:  storedClientId,
			UserId:    userId,
			NetworkId: networkId,
			Resource:  resource,
			Scopes:    ParseScope(scope),
			AuthTime:  authTime,
			Roles:     roles,
		}
		if principal != nil {
			grant.Principal = *principal
		}

		if issue != nil {
			if err := issue(tx, grant); err != nil {
				returnErr = err
				return
			}
		}

		// the successor slides the window forward from now, and is written
		// with the rotation: the token is never retired without it
		successorStr, err := insertRefreshTokenInTx(ctx, tx, grant)
		if err != nil {
			returnErr = err
			return
		}

		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE oauth_refresh_token
			SET rotate_time = $2
			WHERE token_hash = $1
			`,
			tokenHashValue,
			server.NowUtc(),
		))

		refreshToken = grant
		nextTokenStr = successorStr
	})

	if reuseFamily && replayRotateTime != nil && replayRotation != nil && replayRotation(familyId, *replayRotateTime) {
		return nil, "", errRefreshTokenReplayed
	}
	if reuseFamily || revokeFamily {
		// outside the transaction above, which is rolling back its own row
		RevokeRefreshTokenFamily(ctx, familyId)
		return nil, "", returnErr
	}
	if returnErr != nil {
		return nil, "", returnErr
	}

	return refreshToken, nextTokenStr, nil
}

// Draws and stores a refresh token of the family, in a transaction of its own,
// and returns its raw value.
func insertRefreshToken(ctx context.Context, refreshToken *RefreshToken) (tokenStr string, returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		tokenStr, returnErr = insertRefreshTokenInTx(ctx, tx, refreshToken)
	})
	return
}

// As insertRefreshToken, in the caller's transaction. An error writes nothing.
func insertRefreshTokenInTx(ctx context.Context, tx server.PgTx, refreshToken *RefreshToken) (string, error) {
	tokenStr, err := newOpaqueToken()
	if err != nil {
		return "", err
	}

	rolesJson, err := json.Marshal(refreshToken.Roles)
	if err != nil {
		return "", err
	}

	now := server.NowUtc()

	server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO oauth_refresh_token (
			token_hash,
			family_id,
			client_id,
			user_id,
			network_id,
			resource,
			scope,
			principal,
			roles_json,
			auth_time,
			create_time,
			expire_time
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		`,
		tokenHash(tokenStr),
		refreshToken.FamilyId,
		refreshToken.ClientId,
		refreshToken.UserId,
		refreshToken.NetworkId,
		refreshToken.Resource,
		FormatScope(refreshToken.Scopes),
		refreshToken.Principal,
		string(rolesJson),
		refreshToken.AuthTime,
		now,
		now.Add(DefaultGrantTokenSettings().RefreshTokenDuration),
	))

	return tokenStr, nil
}

// Revokes every token in a family. Used on reuse detection and on an explicit
// disconnect.
func RevokeRefreshTokenFamily(ctx context.Context, familyId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE oauth_refresh_token
			SET revoke_time = $2
			WHERE family_id = $1 AND revoke_time IS NULL
			`,
			familyId,
			server.NowUtc(),
		))
	})
}

// Revokes a single refresh token by value, per rfc 7009. Revoking one token of
// a family retires the family: the client is telling us this grant is done.
func RevokeRefreshToken(ctx context.Context, tokenStr string) {
	var familyId server.Id
	found := false

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT family_id
			FROM oauth_refresh_token
			WHERE token_hash = $1
			`,
			tokenHash(tokenStr),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				found = true
				server.Raise(result.Scan(&familyId))
			}
		})
	})

	if found {
		RevokeRefreshTokenFamily(ctx, familyId)
	}
}

// Removes codes and refresh tokens that have expired, returning how many of
// each. Redeemed and rotated rows are kept until expiry so replay stays
// detectable; after that they carry no information.
//
// The counts are returned rather than logged here so the caller decides what
// to report -- and so a reaper that silently does nothing is distinguishable
// from one that is not running.
func ReapOauthTokens(ctx context.Context) (codeCount int64, refreshTokenCount int64) {
	server.Tx(ctx, func(tx server.PgTx) {
		now := server.NowUtc()

		codeTag := server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM oauth_authorization_code WHERE expire_time < $1`,
			now,
		))
		codeCount = codeTag.RowsAffected()

		refreshTokenTag := server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM oauth_refresh_token WHERE expire_time < $1`,
			now,
		))
		refreshTokenCount = refreshTokenTag.RowsAffected()
	})
	return
}

// rfc 7636: BASE64URL(SHA256(ASCII(code_verifier))) == code_challenge.
// Compared in constant time; the challenge is not a secret but the comparison
// is cheap and the habit is worth keeping.
func verifyPkce(codeChallenge string, codeVerifier string) bool {
	if codeVerifier == "" {
		return false
	}
	sum := sha256.Sum256([]byte(codeVerifier))
	expected := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(expected), []byte(codeChallenge)) == 1
}

// 256 bits of entropy, url safe.
func newOpaqueToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func tokenHash(tokenStr string) []byte {
	sum := sha256.Sum256([]byte(tokenStr))
	return sum[:]
}
