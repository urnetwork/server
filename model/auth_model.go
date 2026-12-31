package model

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"

	// "strconv"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"time"

	// "github.com/urnetwork/glog"

	"encoding/hex"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"

	"github.com/solana-foundation/solana-go/v2"
	"github.com/urnetwork/connect/protocol"
	// "github.com/urnetwork/server/ulid"
)

type AuthType = string

const (
	AuthTypePassword   AuthType = "password"
	AuthTypeApple      AuthType = "apple"
	AuthTypeGoogle     AuthType = "google"
	AuthTypeMicrosoft  AuthType = "microsoft"
	AuthTypeX          AuthType = "x" // the api's own token for an X account (session/x_jwt.go)
	AuthTypeBringYour  AuthType = "bringyour"
	AuthTypeGuest      AuthType = "guest"
	AuthTypeSolana     AuthType = "solana"
	AuthTypeBittensor  AuthType = "bittensor"
	AuthTypeSeedphrase AuthType = "seedphrase"
)

type WalletAuthArgs struct {
	PublicKey  string `json:"wallet_address,omitempty"`
	Signature  string `json:"wallet_signature,omitempty"`
	Message    string `json:"wallet_message,omitempty"`
	Blockchain string `json:"blockchain,omitempty"`
	// DoublePublicKey and DoubleSignature are the wallet's double key and its
	// signature over the same challenge (wallet_auth_double_key.go), base64.
	// A wallet's network-create or add registers the key with the wallet, and
	// from then on every use of that wallet needs both. They come together or
	// not at all.
	DoublePublicKey string `json:"double_public_key,omitempty"`
	DoubleSignature string `json:"double_signature,omitempty"`
	// Nonce is the legacy wallet-login nonce (see AuthWalletNonceCreate).
	// DEPRECATED and inert: nothing on the server reads it. Replay is
	// prevented instead by the server-issued single-use challenge that
	// Message must carry verbatim (UseWalletAuthChallenge). The field is
	// kept only so a client that still sends it keeps deserializing; new
	// clients must not send it.
	Nonce string `json:"wallet_nonce,omitempty"`
}

type AuthLoginArgs struct {
	UserAuth    *string         `json:"user_auth,omitempty"`
	AuthJwtType *string         `json:"auth_jwt_type,omitempty"`
	AuthJwt     *string         `json:"auth_jwt,omitempty"`
	WalletAuth  *WalletAuthArgs `json:"wallet_auth,omitempty"`
	Seedphrase  *string         `json:"seedphrase,omitempty"`
	// the random secret of the sign-in that AuthJwt comes from, the same with
	// every request that carries the token (sign_in_token_use.go). Optional.
	SignInSecret *string `json:"sign_in_secret,omitempty"`
	// return a coded refusal (`AuthLoginResultError.Code`) in the result
	// `error` with a 200, instead of the HTTP 401 older clients expect
	ResultErrors bool `json:"result_errors,omitempty"`
	// TimeZone is the device's or browser's IANA zone and Locales its
	// languages, most preferred first (BCP 47): the campaign emails are
	// placed in the reader's day and written in their language from them
	// (controller/mail_context.go). Optional; kept only as the network's
	// latest values, never with the request.
	TimeZone string   `json:"time_zone,omitempty"`
	Locales  []string `json:"locales,omitempty"`
}

type AuthLoginResult struct {
	UserName    *string                 `json:"user_name,omitempty"`
	UserAuth    *string                 `json:"user_auth,omitempty"`
	WalletAuth  *WalletAuthArgs         `json:"wallet_auth,omitempty"`
	AuthAllowed *[]string               `json:"auth_allowed,omitempty"`
	Error       *AuthLoginResultError   `json:"error,omitempty"`
	Network     *AuthLoginResultNetwork `json:"network,omitempty"`
	// a new account signing in with X: the network name its sign-up starts
	// with, the X handle's free name (network_name_x.go)
	NetworkName *string `json:"network_name,omitempty"`
}

// MarshalJSON dual-emits the deprecated `wallet_login` alias alongside the spec
// field `wallet_auth` during the rename migration (be lenient in what we send).
func (r AuthLoginResult) MarshalJSON() ([]byte, error) {
	type alias AuthLoginResult
	b, err := json.Marshal(alias(r))
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if v, ok := m["wallet_auth"]; ok {
		m["wallet_login"] = v
	}
	return json.Marshal(m)
}

type AuthLoginResultError struct {
	SuggestedUserAuth *string `json:"suggested_user_auth,omitempty"`
	// `WalletAuthErrorCodeSignatureMismatch` for a wallet signature that does
	// not verify for its address, "" for every other refusal. Added after
	// `Message`; older clients ignore it.
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

type AuthLoginResultNetwork struct {
	ByJwt string `json:"by_jwt"`
}

type SsoAuthType = string

const (
	SsoAuthTypeApple     SsoAuthType = "apple"
	SsoAuthTypeGoogle    SsoAuthType = "google"
	SsoAuthTypeMicrosoft SsoAuthType = "microsoft"
	SsoAuthTypeX         SsoAuthType = "x"
)

func AuthLogin(
	login AuthLoginArgs,
	clientSession *session.ClientSession,
) (*AuthLoginResult, error) {
	userAuth, _ := NormalUserAuthV1(login.UserAuth)

	userAuthAttemptId, allow := UserAuthAttempt(userAuth, clientSession)
	if !allow {
		return nil, userAuthAttemptId.refusal(userAuth)
	}

	if login.UserAuth != nil {

		return loginUserAuth(
			userAuth,
			clientSession.Ctx,
		)

	} else if login.AuthJwt != nil && login.AuthJwtType != nil {

		/**
		 * SSO login
		 * ===========
		 * Users can have multiple SSO auths associated with their account (apple, google, etc.)
		 *
		 * If a user only has email/phone auth, then attempts login with SSO, we allow it.
		 * We check the user auths match and associate the new SSO auth
		 *
		 * If a user has a different SSO auth (ie google in our DB and tries login with apple)
		 * we allow the login and associate the new SSO auth
		 */

		if message := ssoAuthOffMessage(AuthType(*login.AuthJwtType)); message != "" {
			return &AuthLoginResult{Error: &AuthLoginResultError{Message: message}}, nil
		}

		authJwt, expired := parseSsoAuthJwt("login", *login.AuthJwt, AuthType(*login.AuthJwtType))

		if expired {
			return &AuthLoginResult{Error: &AuthLoginResultError{Message: appleSignInExpiredMessage}}, nil
		}
		if authJwt == nil {
			return ssoAuthJwtRejectedLoginResult(), nil
		}

		tokenUse := newSignInTokenUse(signInTokenUseLogin, authJwt, login.SignInSecret, signInRequestKey(clientSession))
		if err := presentSignInToken(clientSession.Ctx, tokenUse); err != nil {
			return signInTokenRefusedLogin(authJwt.AuthType, err)
		}

		return handleLoginParsedAuthJwt(
			&HandleLoginParsedAuthJwtArgs{
				AuthJwt: *authJwt,
				// AuthJwtType:       SsoAuthType(*login.AuthJwtType),
				AuthJwtStr:        *login.AuthJwt,
				UserAuthAttemptId: userAuthAttemptId,
				tokenUse:          tokenUse,
			},
			clientSession.Ctx,
		)
	} else if login.WalletAuth != nil {

		result, err := handleLoginWallet(
			login.WalletAuth,
			clientSession.Ctx,
		)
		// Only wallet logins that resolve to an existing user (a JWT-bearing
		// result) count as a successful attempt -- a "new wallet user"
		// result still requires registration, matching how the SSO branch
		// above only marks success once it returns a Network result.
		if err == nil && result != nil && result.Network != nil {
			SetUserAuthAttemptSuccess(clientSession.Ctx, userAuthAttemptId, true)
		}
		return result, err
	} else if login.Seedphrase != nil && *login.Seedphrase != "" {
		result, err := LoginWithSeedphrase(clientSession.Ctx, *login.Seedphrase)
		if err != nil {
			if errors.Is(err, session.ErrAuthUnavailable) || errors.Is(err, session.ErrSessionStoreUnavailable) ||
				session.IsTeamSsoRequired(err) {
				return nil, err
			}
			return &AuthLoginResult{
				Error: &AuthLoginResultError{
					Message: err.Error(),
				},
			}, nil
		}
		SetUserAuthAttemptSuccess(clientSession.Ctx, userAuthAttemptId, true)
		return &AuthLoginResult{
			Network: &AuthLoginResultNetwork{
				ByJwt: result.ByJwt,
			},
		}, nil
	}

	return &AuthLoginResult{
		Error: &AuthLoginResultError{
			Message: "Invalid login credentials.",
		},
	}, nil
}

/**
 * Login attempt for email/phone + password
 */
func loginUserAuth(
	userAuth *string,
	ctx context.Context,
) (*AuthLoginResult, error) {
	if userAuth == nil {
		result := &AuthLoginResult{
			Error: &AuthLoginResultError{
				Message: "Invalid email or phone number.",
			},
		}
		return result, nil
	}

	var authType *string

	// check if exists in network_user_auth_password
	// check if exists in network_user_auth_sso

	// check for email/phone user auths
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT auth_type FROM network_user_auth_password WHERE user_auth = $1
			`,
			userAuth,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&authType))
			}
		})
	})

	/**
	 * user exists in network_user_auth_password
	 * forward them along to login with password
	 */
	if authType != nil {

		glog.V(1).Infof("login auth type is %s", *authType)

		isUserAuth := false
		if UserAuthType(*authType) == UserAuthTypeEmail || UserAuthType(*authType) == UserAuthTypePhone {
			isUserAuth = true
		}

		authAllowed := []string{*authType}

		if isUserAuth {
			/**
			 * We can remove this check once UIs are updated
			 * This auth type changed from "password" to "email" or "phone"
			 */
			authAllowed = append(authAllowed, "password")
		}

		result := &AuthLoginResult{
			UserAuth:    userAuth,
			AuthAllowed: &authAllowed,
		}
		return result, nil
	}

	/**
	 * check for sso user auths
	 */
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT auth_type FROM network_user_auth_sso WHERE user_auth = $1
			`,
			userAuth,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&authType))
			}
		})
	})

	if authType == nil {
		/**
		 * new user, neither password nor sso auth exists
		 */

		result := &AuthLoginResult{
			UserAuth: userAuth,
		}
		return result, nil
	} else {
		/**
		 * existing user, sso auth exists
		 */

		result := &AuthLoginResult{
			UserAuth:    userAuth,
			AuthAllowed: &[]string{*authType},
		}
		return result, nil
	}
}

// ssoAuthJwtRejectedMessage is returned when a provider (google, apple) id
// token fails verification. It is distinct from the generic credentials error
// so a failed SSO sign in can be told apart from a bad request.
const ssoAuthJwtRejectedMessage = "Could not verify your sign in. Please try again."

func ssoAuthJwtRejectedLoginResult() *AuthLoginResult {
	return &AuthLoginResult{
		Error: &AuthLoginResultError{
			Message: ssoAuthJwtRejectedMessage,
		},
	}
}

// The answer to an Apple id token presented more than an hour after its issue
// (session.AppleJwtSettings), which a person meets who stays longer at the step
// that names a new network. Every app and ur.io show the message.
const appleSignInExpiredMessage = "Your sign-in with Apple has expired. Please sign in with Apple again."

// The `error.code` of that refusal on network create and add-auth, where the
// person is past the sign-in and is led back to it. Login has no code for it:
// a coded refusal there is an HTTP 401 for a client that reads no codes
// (controller.authLogin), and the person is at the sign-in already.
const SignInErrorCodeExpired = "sign_in_expired"

// signInTokenExpired says whether ParseAuthJwt refused a genuine token because it
// is past its use.
func signInTokenExpired(err error) bool {
	return errors.Is(err, session.ErrAppleTokenTooOld)
}

// signInTokenRefusedLogin answers a sign-in whose token was used up, or comes
// without its secret, with the words that lead to a new sign-in: every app and
// ur.io show them at this step. After the token made an account the answer is an
// HTTP 401 instead. The clients ask so whether a sign-up that lost its answer
// made the account, and read every HTTP error as "it may have, sign in", but
// ur.io in use reads an error in the result as its sign-up's own refusal and says
// that the network name is taken.
func signInTokenRefusedLogin(provider AuthType, err error) (*AuthLoginResult, error) {
	var refused *signInTokenRefusedError
	if !errors.As(err, &refused) {
		return nil, err
	}
	message := signInAgainMessage(provider)
	if refused.usedFor == signInTokenUseCreate {
		return nil, fmt.Errorf("401 %s", message)
	}
	return &AuthLoginResult{Error: &AuthLoginResultError{Message: message}}, nil
}

// parseSsoAuthJwt verifies a provider id token and logs why it was rejected.
// The token and its claims (email, name) are never logged: the verification
// errors are fixed reason strings (issuer, audience, expiry, signature, ...).
// expired is a genuine token past its use (signInTokenExpired).
func parseSsoAuthJwt(op string, authJwt string, authJwtType AuthType) (parsed *AuthJwt, expired bool) {
	parsed, err := ParseAuthJwt(authJwt, authJwtType)
	if err != nil {
		glog.Infof("[auth]%s sso jwt rejected (type=%q): %q\n", op, authJwtType, err.Error())
		return nil, signInTokenExpired(err)
	}
	return parsed, false
}

type HandleLoginParsedAuthJwtArgs struct {
	AuthJwt           AuthJwt
	AuthJwtStr        string
	UserAuthAttemptId UserAuthAttemptId
	// the use of the token, which the session uses up; nil for an identity that
	// came as no token
	tokenUse *signInTokenUse
}

// parsedAuthJwtLoginStore is the account storage an SSO login reads and
// writes. Replaceable by tests; production uses the database.
type sessionSignInKindKey struct{}

type parsedAuthJwtLoginStore struct {
	ssoAuthsByUserAuth func(ctx context.Context, userAuth string) ([]NetworkUserSsoAuth, error)
	// the provider's sign-in rows that keep the subject (auth_sso_subject.go)
	ssoAuthsByProviderSub func(ctx context.Context, authType SsoAuthType, providerSub string) ([]NetworkUserSsoAuth, error)
	// keeps the subject on the account's row for the provider and email that
	// has none, and answers the row's subject after (nil: the row is gone)
	recordSsoProviderSub func(ctx context.Context, userId server.Id, authType SsoAuthType, userAuth string, providerSub string) *string
	// the network_user_auth_password row for the user auth, if any
	passwordAuthByUserAuth func(ctx context.Context, userAuth string) (userId *server.Id, verified bool, found bool)
	// the legacy network_user rows (user id and auth type) whose user_auth is
	// the normalized user auth
	legacyUsersByUserAuth func(ctx context.Context, normalUserAuth string) ([]legacyNetworkUser, error)
	// the network the user administers, if any
	adminNetwork              func(ctx context.Context, userId server.Id) (networkId server.Id, networkName string, found bool)
	addSsoAuth                func(args *AddSsoAuthArgs, ctx context.Context) error
	setUserAuthAttemptSuccess func(ctx context.Context, userAuthAttemptId UserAuthAttemptId)
	// signs in, and uses up the token in the session's own transaction. A token
	// that another request used up raises its refusal.
	signByJwt func(ctx context.Context, networkId server.Id, userId server.Id, networkName string, tokenUse *signInTokenUse) string
	// the network name a new X account's sign-up starts with
	suggestXNetworkName func(ctx context.Context, handle string) string
}

var parsedAuthJwtLoginDb = parsedAuthJwtLoginStore{
	ssoAuthsByUserAuth:    getSsoAuthsByUserAuth,
	ssoAuthsByProviderSub: getSsoAuthsByProviderSub,
	recordSsoProviderSub:  recordSsoProviderSub,
	passwordAuthByUserAuth: func(ctx context.Context, userAuth string) (userId *server.Id, verified bool, found bool) {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT
						user_id,
						verified
					FROM network_user_auth_password
					WHERE user_auth = $1
				`,
				userAuth,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(
						&userId,
						&verified,
					))
					found = true
				}
			})
		})
		return
	},
	legacyUsersByUserAuth: func(ctx context.Context, normalUserAuth string) ([]legacyNetworkUser, error) {
		var legacyUsers []legacyNetworkUser
		server.Db(ctx, func(conn server.PgConn) {
			legacyUsers = accountsCreatedWithUserAuth(ctx, conn, normalUserAuth)
		})
		return legacyUsers, nil
	},
	adminNetwork: func(ctx context.Context, userId server.Id) (networkId server.Id, networkName string, found bool) {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT
						network.network_id,
						network.network_name
					FROM network_user
					INNER JOIN network ON network.network_id = `+NetworkOfOwnSignInSql("network_user.user_id")+`
					WHERE user_id = $1
				`,
				userId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(
						&networkId,
						&networkName,
					))
					found = true
				}
			})
		})
		return
	},
	addSsoAuth:          addSsoAuth,
	suggestXNetworkName: suggestXNetworkName,
	setUserAuthAttemptSuccess: func(ctx context.Context, userAuthAttemptId UserAuthAttemptId) {
		SetUserAuthAttemptSuccess(ctx, userAuthAttemptId, true)
	},
	signByJwt: func(ctx context.Context, networkId server.Id, userId server.Id, networkName string, tokenUse *signInTokenUse) string {
		isGuestMode := false
		isPro := IsProFresh(
			ctx,
			&networkId,
		)
		credential := session.NewByJwt(
			networkId,
			userId,
			networkName,
			isGuestMode,
			isPro,
		)
		kind, _ := ctx.Value(sessionSignInKindKey{}).(string)
		if kind != "apple" && kind != "google" && kind != "microsoft" && kind != "x" {
			kind = "sso"
		}
		signed, err := session.MintNetworkSessionWith(ctx, credential, kind, func(tx server.PgTx) error {
			if err := tokenUse.takeInTx(ctx, tx); err != nil {
				return err
			}
			tokenUse.useInTx(ctx, tx)
			return nil
		})
		var refused *signInTokenRefusedError
		if err == nil || errors.As(err, &refused) {
			tokenUse.count()
		}
		server.Raise(err)
		return signed
	},
}

// legacyNetworkUser is the sign-in identity kept on the network_user row
// itself, from before sign-ins moved to the network_user_auth_* tables.
type legacyNetworkUser struct {
	UserId   server.Id
	AuthType string
}

// legacyAppleSsoUserId finds an account created with Apple sign-in whose
// Apple sign-in row was never migrated to network_user_auth_sso (the
// migration skips stored tokens it cannot parse). It matches exactly as the
// legacy login did: the normalized verified token email equals
// network_user.user_auth AND the account's auth type is apple. An account
// created with a password or another provider never matches on the email
// alone.
func legacyAppleSsoUserId(
	ctx context.Context,
	authJwt AuthJwt,
	store *parsedAuthJwtLoginStore,
) (*server.Id, error) {
	if authJwt.AuthType != AuthTypeApple {
		return nil, nil
	}
	normalUserAuth, _ := NormalUserAuth(authJwt.UserAuth)
	if normalUserAuth == "" {
		return nil, nil
	}
	legacyUsers, err := store.legacyUsersByUserAuth(ctx, normalUserAuth)
	if err != nil {
		return nil, err
	}
	for _, legacyUser := range legacyUsers {
		if AuthType(legacyUser.AuthType) == AuthTypeApple {
			userId := legacyUser.UserId
			return &userId, nil
		}
	}
	return nil, nil
}

func handleLoginParsedAuthJwt(
	args *HandleLoginParsedAuthJwtArgs,
	ctx context.Context,
) (result *AuthLoginResult, returnErr error) {
	// the sign-in's mint raises a refusal (409 session_limit_reached, ...);
	// it is the route's answer, not a 500
	defer recoverSessionRefusal(&result, &returnErr)
	return handleLoginParsedAuthJwtWithStore(args, ctx, &parsedAuthJwtLoginDb)
}

func handleLoginParsedAuthJwtWithStore(
	args *HandleLoginParsedAuthJwtArgs,
	ctx context.Context,
	store *parsedAuthJwtLoginStore,
) (*AuthLoginResult, error) {

	var authJwt = args.AuthJwt

	var userId *server.Id

	// the account already has a sign-in with the token's provider and email
	matchingSso := false
	legacySsoExists := false

	// sign-in rows are stored under the normalized user auth (trimmed,
	// lowercase), while the provider's token email may differ in case or spacing.
	// An email that does not normalize matches no row; never look up the empty
	// user auth.
	normalUserAuth, _ := NormalUserAuth(authJwt.UserAuth)

	/**
	 * an Apple or Google sign-in with the email: the account with the token's
	 * own provider first, else the account with another provider's
	 */
	var ssoAuths []NetworkUserSsoAuth
	if normalUserAuth != "" {
		var err error
		ssoAuths, err = store.ssoAuthsByUserAuth(ctx, normalUserAuth)
		if err != nil {
			return nil, fmt.Errorf("failed to get SSO auths: %w", err)
		}
	}

	/**
	 * The provider's stable id of the account (auth_sso_subject.go). The row
	 * of the token's provider and email that keeps another subject refuses
	 * the sign-in: the provider gave the email to another of its accounts. A
	 * row from before subjects were kept records this one, then signs in.
	 */
	subject := ssoProviderSub(authJwt.Subject)
	for _, ssoAuth := range ssoAuths {
		if ssoAuth.UserId != nil && ssoAuth.AuthType == authJwt.AuthType {
			providerSub := ssoAuth.ProviderSub
			if providerSub == nil && subject != "" {
				providerSub = store.recordSsoProviderSub(ctx, *ssoAuth.UserId, ssoAuth.AuthType, normalUserAuth, subject)
			}
			if providerSub != nil && *providerSub != subject {
				logSsoSubjectRefused(authJwt.AuthType, *ssoAuth.UserId, "the sign-in for the email keeps another subject")
				return ssoSubjectRefusedLoginResult(), nil
			}
			userId = ssoAuth.UserId
			matchingSso = true
			break
		}
	}

	/**
	 * No row of the token's provider has the email: the provider's row that
	 * keeps the token's subject is the account, whose email changed at the
	 * provider. A subject kept by several accounts is no match.
	 */
	if userId == nil && subject != "" {
		subjectSsoAuths, err := store.ssoAuthsByProviderSub(ctx, authJwt.AuthType, subject)
		if err != nil {
			return nil, fmt.Errorf("failed to get SSO auths by subject: %w", err)
		}
		if subjectUserId := ssoSubjectUserId(subjectSsoAuths); subjectUserId != nil {
			userId = subjectUserId
			matchingSso = true
		}
	}

	if userId == nil {
		for _, ssoAuth := range ssoAuths {
			if ssoAuth.UserId != nil {
				userId = ssoAuth.UserId
				break
			}
		}
	}

	/**
	 * An email or phone sign-in its owner verified: the provider's proof of the
	 * same email joins that account. An unverified one is only a claim, which
	 * anyone can make with someone else's email, so the proof never joins it:
	 * the sign-in goes on as a new user, and creating its network releases the
	 * claim (claimUserAuthInTx). Joining it put the provider's owner in the
	 * claimant's account, and linked the provider there.
	 */
	if userId == nil && normalUserAuth != "" {
		if id, verified, found := store.passwordAuthByUserAuth(ctx, normalUserAuth); found && verified && id != nil {
			userId = id
		}
	}

	if userId == nil {
		/**
		 * no sso or verified password row: an Apple account whose sign-in row
		 * was never migrated still logs in, and its sso row is backfilled below
		 */
		legacyUserId, err := legacyAppleSsoUserId(ctx, authJwt, store)
		if err != nil {
			return nil, fmt.Errorf("failed to get legacy SSO user: %w", err)
		}
		if legacyUserId != nil {
			legacySsoExists = true
			userId = legacyUserId
		}
	}

	if userId == nil {

		// new user - direct to create network
		result := &AuthLoginResult{
			UserName: &authJwt.UserName,
		}
		// a new X account's network is named after its handle
		if authJwt.AuthType == AuthTypeX && authJwt.XUsername != "" && store.suggestXNetworkName != nil {
			networkName := store.suggestXNetworkName(ctx, authJwt.XUsername)
			result.NetworkName = &networkName
		}
		return result, nil
	}

	networkId, networkName, networkFound := store.adminNetwork(ctx, *userId)

	if !networkFound {

		/**
		 * This scenario should not happen
		 * If a user has a child network_user auth added, the parent network_user row should always exist
		 */
		return nil, fmt.Errorf("network not found for user %s", *userId)
	}

	store.setUserAuthAttemptSuccess(ctx, args.UserAuthAttemptId)

	// The session first: a sign-in the session cap refuses (409
	// session_limit_reached) links no provider and sends no notice of one.
	// The link came first and committed while the response said refused
	// (session1118 C).
	var signed string
	var refusal *session.SessionError
	var tokenRefusal *signInTokenRefusedError
	var refusalErr error
	var signErr error
	server.HandleError(func() {
		signed = store.signByJwt(context.WithValue(ctx, sessionSignInKindKey{}, string(args.AuthJwt.AuthType)), networkId, *userId, networkName, args.tokenUse)
	}, func(err error) {
		if errors.As(err, &tokenRefusal) {
			return
		}
		if !errors.As(err, &refusal) {
			// raised again below: a rescue contains what its handler raises
			signErr = err
			return
		}
		// the session cap's, or a team's that takes its IdP alone: the answer,
		// not a failure of the route
		refusalErr = err
	})
	if tokenRefusal != nil {
		// a request beside this one used the token up
		return signInTokenRefusedLogin(authJwt.AuthType, tokenRefusal)
	}
	if refusalErr != nil {
		return nil, refusalErr
	}
	if signErr != nil {
		// nobody was signed in, as while the session store does not answer:
		// no provider is linked, and the route answers the failure
		server.Raise(signErr)
	}

	if !matchingSso {

		/**
		 * User is logging in with an SSO that does not exist
		 * but user has a different SSO
		 * add the new SSO auth
		 * (for a legacy Apple account this backfills its sso row)
		 * A link the store refuses does not stop the sign-in, as before.
		 */
		store.addSsoAuth(
			&AddSsoAuthArgs{
				ParsedAuthJwt: args.AuthJwt,
				AuthJwt:       args.AuthJwtStr,
				AuthJwtType:   args.AuthJwt.AuthType,
				UserId:        *userId,
				// linking a new provider to the account is a sign-in method
				// added; a legacy Apple account's backfill adds no new way in
				Notify: !legacySsoExists,
				// the provider verified the email of this token
				Proven: true,
			},
			ctx,
		)
	}

	// successful login
	result := &AuthLoginResult{
		Network: &AuthLoginResultNetwork{
			ByJwt: signed,
		},
	}
	return result, nil
}

func handleLoginWallet(
	walletAuth *WalletAuthArgs,
	ctx context.Context,
) (result *AuthLoginResult, returnErr error) {
	/**
	 * Handle wallet login by validating the server-issued challenge.
	 * UseWalletAuthChallenge verifies the signature, checks the timestamp,
	 * and marks the challenge as used atomically.
	 */
	useResult, err := UseWalletAuthChallenge(&UseWalletAuthChallengeArgs{
		Blockchain:      walletAuth.Blockchain,
		PublicKey:       walletAuth.PublicKey,
		Message:         walletAuth.Message,
		Signature:       walletAuth.Signature,
		DoublePublicKey: walletAuth.DoublePublicKey,
		DoubleSignature: walletAuth.DoubleSignature,
	}, ctx)
	if err != nil {
		returnErr = err
		return
	}
	if useResult.SignatureMismatch {
		// coded, so the apps can say the wallet signed with another account;
		// the controller answers older clients with the 401 they expect
		result = &AuthLoginResult{
			Error: &AuthLoginResultError{
				Code:    WalletAuthErrorCodeSignatureMismatch,
				Message: walletAuthSignatureMismatchMessage,
			},
		}
		return
	}
	if !useResult.Valid {
		msg := "401 invalid wallet challenge"
		if useResult.Error != nil {
			msg = useResult.Error.Message
		}
		returnErr = errors.New(msg)
		return
	}

	walletAuths, err := getWalletAuthsByAddress(
		ctx,
		walletAuth.PublicKey,
	)

	if err != nil {
		returnErr = fmt.Errorf("failed to get wallet auths: %w", err)
		return
	}

	// Keep only the bindings for the chain the caller actually proved a key
	// on. getWalletAuthsByAddress matches the address alone, so without this
	// a second row for the same address (reachable today, because the column
	// has held non-canonical values such as the legacy lowercase 'solana'
	// written by MigrateNetworkUserChildAuths) makes the account selection
	// below depend on Postgres row order. Comparing parsed blockchains
	// rather than the raw strings is what lets a legacy 'solana' row keep
	// resolving for a caller presenting 'SOL' -- a byte-exact or even
	// case-insensitive compare would silently stop resolving those accounts.
	walletAuths = filterWalletAuthsByBlockchain(walletAuths, walletAuth.Blockchain)

	if len(walletAuths) <= 0 {

		/**
		 * New wallet user
		 */
		return &AuthLoginResult{
			WalletAuth: walletAuth,
		}, nil
	}

	userId := walletAuths[0].UserId

	if userId == nil {
		returnErr = errors.New("user ID not found for wallet auth")
		return
	}

	// the challenge's use held the request to the wallet's rows as they were
	// then; a sign-up that committed since may have registered a double key,
	// so the row that signs in is asked again
	if err := checkWalletDoubleKey(walletAuths[0].DoublePublicKey, useResult.DoublePublicKey); err != nil {
		returnErr = err
		return
	}

	/**
	 * Check if the user exists associated with this public key
	 */
	found := false
	var networkId server.Id
	var networkName string
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					network.network_id,
					network.network_name
				FROM network_user
				INNER JOIN network ON network.network_id = `+NetworkOfOwnSignInSql("network_user.user_id")+`
				WHERE user_id = $1
			`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(
					&networkId,
					&networkName,
				))
				found = true
			}
		})
	})

	if found {

		pro := IsProFresh(
			ctx,
			&networkId,
		)

		byJwt := session.NewByJwt(
			networkId,
			*userId,
			networkName,
			false,
			pro,
		)
		signed, mintErr := session.MintNetworkSession(ctx, byJwt, "wallet")
		if mintErr != nil {
			return nil, mintErr
		}
		result = &AuthLoginResult{
			Network: &AuthLoginResultNetwork{
				ByJwt: signed,
			},
		}
		return
	} else {
		/**
		 * New wallet user
		 */
		result = &AuthLoginResult{
			WalletAuth: walletAuth,
		}
		return
	}
}

// ErrWalletSignatureEncoding marks a signature the server could not decode
// at all -- bad hex or base64, the wrong length, or bytes that are not a well
// formed curve signature -- as distinct from one that decoded cleanly and
// simply did not verify. Wallet-auth callers map it to
// `400 invalid signature encoding` and every other verifier error to
// `401 invalid signature`, so malformed client input can never escape as a
// 500 carrying raw internal error text (router/handler_utils.go turns any
// unprefixed error into exactly that).
var ErrWalletSignatureEncoding = errors.New("invalid signature encoding")

func VerifySignature(blockchain string, publicKey string, message string, signature string) (bool, error) {

	if blockchain == "" || strings.EqualFold(blockchain, "solana") || strings.EqualFold(blockchain, "sol") {
		return VerifySolanaSignature(publicKey, message, signature)
	}

	if strings.EqualFold(blockchain, "ethereum") || strings.EqualFold(blockchain, "eth") || strings.EqualFold(blockchain, "matic") || strings.EqualFold(blockchain, "polygon") || strings.EqualFold(blockchain, "poly") {
		return VerifyEthereumSignature(publicKey, message, signature)
	}

	if strings.EqualFold(blockchain, "tao") || strings.EqualFold(blockchain, "bittensor") {
		return VerifyBittensorSignature(publicKey, message, signature)
	}

	return false, fmt.Errorf("unsupported blockchain: %s", blockchain)

}

/**
 * Verify Ethereum wallet signature
 * =================================
 * publicKey: the wallet address
 * message:  the signature as a hex string (with or without 0x)
 * signature: the signature in hex format
 */
func VerifyEthereumSignature(publicKey string, message string, signature string) (bool, error) {
	// Ethereum prefixes messages before signing
	// https://eips.ethereum.org/EIPS/eip-191
	prefix := fmt.Sprintf("\x19Ethereum Signed Message:\n%d", len(message))
	msg := []byte(prefix + message)
	msgHash := crypto.Keccak256Hash(msg)

	// Decode signature – accept hex (with or without 0x) and base64/base64url
	// (some mobile clients such as DGEN1 encode the signature with
	// base64.RawURLEncoding rather than hex)
	sig := decodeSignatureBytes(signature)
	if len(sig) != 65 {
		return false, fmt.Errorf("signature must decode to 65 bytes")
	}
	// Ethereum uses v = 27 or 28, Go expects 0 or 1
	if sig[64] >= 27 {
		sig[64] -= 27
	}
	// the recovery code is 0 to 3
	if 3 < sig[64] {
		return false, fmt.Errorf("signature recovery code is out of range")
	}

	pubKey, err := crypto.SigToPub(msgHash.Bytes(), sig)
	if err != nil {
		return false, err
	}
	recoveredAddr := crypto.PubkeyToAddress(*pubKey)
	// Use case-insensitive comparison: crypto.PubkeyToAddress returns an EIP-55
	// checksummed (mixed-case) address, but some clients send all-lowercase.
	return strings.EqualFold(recoveredAddr.Hex(), publicKey), nil
}

// decodeSignatureBytes accepts a complete 65-byte hex, standard-base64 or
// raw-base64url encoding. Partial hex prefixes must not hide a valid base64
// signature, and malformed trailing input must never be silently discarded.
func decodeSignatureBytes(s string) []byte {
	hexValue := strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	if b, err := hex.DecodeString(hexValue); err == nil && len(b) == 65 {
		return b
	}
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawURLEncoding} {
		if b, err := encoding.DecodeString(s); err == nil && len(b) == 65 {
			return b
		}
	}
	return nil
}

/**
 * Verify a Solana wallet signature
 */
func VerifySolanaSignature(publicKeyStr string, message string, signatureStr string) (bool, error) {
	// Parse the public key from string
	publicKey, err := solana.PublicKeyFromBase58(publicKeyStr)
	if err != nil {
		return false, fmt.Errorf("invalid public key: %v", err)
	}

	// Parse the signature from string
	signatureBytes, err := base64.StdEncoding.DecodeString(signatureStr)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrWalletSignatureEncoding, err)
	}
	// solana.Signature is a fixed [64]byte, so a short signature would be
	// silently zero padded and a long one truncated. Reject instead, so the
	// length contract matches the Bittensor verifier's.
	if len(signatureBytes) != 64 {
		return false, fmt.Errorf("%w: signature must be 64 bytes", ErrWalletSignatureEncoding)
	}

	// Verify the signature against the message and public key. A small-order
	// or non-canonical key, whose private key no one holds, never verifies
	// (connect/protocol/ed25519_public_key.go).
	return protocol.VerifyEd25519(publicKey[:], []byte(message), signatureBytes), nil
}

type AuthLoginWithPasswordArgs struct {
	UserAuth         string `json:"user_auth"`
	Password         string `json:"password"`
	VerifyOtpNumeric bool   `json:"verify_otp_numeric,omitempty"`
	// TimeZone is the device's or browser's IANA zone and Locales its
	// languages, most preferred first (BCP 47): the campaign emails are
	// placed in the reader's day and written in their language from them
	// (controller/mail_context.go). Optional; kept only as the network's
	// latest values, never with the request.
	TimeZone string   `json:"time_zone,omitempty"`
	Locales  []string `json:"locales,omitempty"`
}

type AuthLoginWithPasswordResult struct {
	VerificationRequired *AuthLoginWithPasswordResultVerification `json:"verification_required,omitempty"`
	Network              *AuthLoginWithPasswordResultNetwork      `json:"network,omitempty"`
	Error                *AuthLoginWithPasswordResultError        `json:"error,omitempty"`
}

type AuthLoginWithPasswordResultVerification struct {
	UserAuth string `json:"user_auth"`
	// set when no code was sent for this verification (rate limited or the
	// send failed). Clients that predate the field ignore it.
	SendError *AuthVerifySendError `json:"send_error,omitempty"`
	// the user whose password this sign-in proved, for the code it sends
	// (AuthVerifyCreateCodeArgs.PasswordUserId). Never sent to the client.
	PasswordUserId *server.Id `json:"-"`
}

type AuthLoginWithPasswordResultNetwork struct {
	ByJwt       *string `json:"by_jwt,omitempty"`
	NetworkName *string `json:"name,omitempty"`
}

type AuthLoginWithPasswordResultError struct {
	Message string `json:"message"`
}

func AuthLoginWithPassword(
	loginWithPassword AuthLoginWithPasswordArgs,
	clientSession *session.ClientSession,
) (*AuthLoginWithPasswordResult, error) {
	userAuth, _ := NormalUserAuthV1(&loginWithPassword.UserAuth)

	if userAuth == nil {
		result := &AuthLoginWithPasswordResult{
			Error: &AuthLoginWithPasswordResultError{
				Message: "Invalid user auth.",
			},
		}
		return result, nil
	}

	userAuthAttemptId, allow := UserAuthAttempt(userAuth, clientSession)
	if !allow {
		return nil, userAuthAttemptId.refusal(userAuth)
	}

	var userId *server.Id
	var passwordHash []byte
	var passwordSalt []byte
	var userVerified bool
	var networkId server.Id
	var networkName string

	server.Db(clientSession.Ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			clientSession.Ctx,
			`
				SELECT
					network_user_auth_password.user_id,
					network_user_auth_password.password_hash,
					network_user_auth_password.password_salt,
					network_user_auth_password.verified,
					network.network_id,
					network.network_name
				FROM network_user_auth_password
				INNER JOIN network ON network.network_id = `+NetworkOfOwnSignInSql("network_user_auth_password.user_id")+`
				WHERE user_auth = $1
			`,
			userAuth,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(
					&userId,
					&passwordHash,
					&passwordSalt,
					&userVerified,
					&networkId,
					&networkName,
				))
			}
		})
	})

	if userId == nil {
		glog.Infof("[auth]password sign-in refused: no account with a password has that address\n")
		// Authentication failure is an ordinary API result, not a server error.
		// Use the same response as a wrong password so callers cannot enumerate
		// accounts and a clean acceptance fixture does not surface as HTTP 500.
		return &AuthLoginWithPasswordResult{
			Error: &AuthLoginWithPasswordResultError{
				Message: "Invalid user or password.",
			},
		}, nil
	}

	// server.Logger().Printf("Comparing password hashes\n")
	testAuthPolicy := testAuthPolicyForUserAuth(userAuth)
	loginPasswordHash := computePasswordHashV1([]byte(loginWithPassword.Password), passwordSalt)
	passwordMatches := bytes.Equal(passwordHash, loginPasswordHash)
	if !passwordMatches && testAuthPolicy.AllowPasswordRepair && subtle.ConstantTimeCompare(
		[]byte(loginWithPassword.Password),
		[]byte(testAuthPolicy.ConfiguredPassword),
	) == 1 {
		// This is intentionally narrower than password reset: it applies only to
		// the exact fixed phone fixture and requires its vault-held password. Keep
		// the existing salt and replace the derived hash atomically.
		server.Db(clientSession.Ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(
				clientSession.Ctx,
				`
					UPDATE network_user_auth_password
					SET password_hash = $1, verified = true
					WHERE user_id = $2 AND user_auth = $3
				`,
				loginPasswordHash,
				userId,
				userAuth,
			))
		}, server.OptReadWrite())
		passwordMatches = true
		userVerified = true
	}
	if passwordMatches {
		// A configured acceptance identity must never get stranded behind a code
		// prompt. This also repairs an unverified fixture left by a run against an
		// older server, but only after its password has been proven.
		if !userVerified && testAuthPolicy.BypassVerification {
			server.Db(clientSession.Ctx, func(conn server.PgConn) {
				server.RaisePgResult(conn.Exec(
					clientSession.Ctx,
					`
						UPDATE network_user_auth_password
						SET verified = true
						WHERE user_id = $1 AND user_auth = $2
					`,
					userId,
					userAuth,
				))
			}, server.OptReadWrite())
			userVerified = true
		}

		if userVerified {
			SetUserAuthAttemptSuccess(clientSession.Ctx, userAuthAttemptId, true)

			isGuestMode := false

			pro := IsProFresh(
				clientSession.Ctx,
				&networkId,
			)

			// success
			byJwt := session.NewByJwt(
				networkId,
				*userId,
				networkName,
				isGuestMode,
				pro,
			)

			signedByJwt, mintErr := session.MintNetworkSession(clientSession.Ctx, byJwt, "password")
			if mintErr != nil {
				return nil, mintErr
			}
			clientSession.WithByJwt(byJwt).ObserveAuthenticatedUse()
			result := &AuthLoginWithPasswordResult{
				Network: &AuthLoginWithPasswordResultNetwork{
					ByJwt: &signedByJwt,
				},
			}
			return result, nil
		} else {
			result := &AuthLoginWithPasswordResult{
				VerificationRequired: &AuthLoginWithPasswordResultVerification{
					UserAuth:       *userAuth,
					PasswordUserId: userId,
				},
				Network: &AuthLoginWithPasswordResultNetwork{
					NetworkName: &networkName,
				},
			}
			return result, nil
		}
	}

	glog.Infof("[auth]password sign-in refused: another password\n")
	result := &AuthLoginWithPasswordResult{
		Error: &AuthLoginWithPasswordResultError{
			Message: "Invalid user or password.",
		},
	}

	return result, nil
}

type AuthVerifyArgs struct {
	UserAuth   string `json:"user_auth"`
	VerifyCode string `json:"verify_code"`
	// TimeZone is the device's or browser's IANA zone and Locales its
	// languages, most preferred first (BCP 47): the campaign emails are
	// placed in the reader's day and written in their language from them
	// (controller/mail_context.go). Optional; kept only as the network's
	// latest values, never with the request.
	TimeZone string   `json:"time_zone,omitempty"`
	Locales  []string `json:"locales,omitempty"`
	// Password is the one the person chose at the sign-up this code completes,
	// sent again by an app that still holds it (auth_verify_password.go).
	// Optional, and never needed on the network the sign-up was made on. A wrong
	// one is answered as none is.
	Password string `json:"password,omitempty"`
}

type AuthVerifyResult struct {
	Network *AuthVerifyResultNetwork `json:"network,omitempty"`
	Error   *AuthVerifyResultError   `json:"error,omitempty"`
	// PasswordRetired is set when the verification ended the password the
	// account was signed up with, so the app can say that a new one has to be
	// set before the next password sign-in.
	PasswordRetired bool `json:"password_retired,omitempty"`
	// NewAccount is set when this verification completed the sign-up of an
	// account created with an email or phone, as opposed to verifying a
	// sign-in added later to an existing account. Only a new account gets the
	// welcome email and onboarding enrollment. Never sent to the client.
	NewAccount bool `json:"-"`
}

type AuthVerifyResultNetwork struct {
	ByJwt string `json:"by_jwt"`
}

type AuthVerifyResultError struct {
	Message string `json:"message"`
}

func AuthVerify(
	verify AuthVerifyArgs,
	clientSession *session.ClientSession,
) (verifyResult *AuthVerifyResult, returnErr error) {
	// the session's refusal raised in the verification's transaction (409
	// session_limit_reached, ...) is the route's answer, not a 500
	defer recoverSessionRefusal(&verifyResult, &returnErr)
	userAuth, _ := NormalUserAuthV1(&verify.UserAuth)

	if userAuth == nil {
		result := &AuthVerifyResult{
			Error: &AuthVerifyResultError{
				Message: "Invalid user auth.",
			},
		}
		return result, nil
	}

	userAuthAttemptId, allow := userAuthCodeTryAttempt(userAuth, clientSession)
	if !allow {
		return nil, userAuthAttemptId.refusal(userAuth)
	}

	normalVerifyCode := strings.ToLower(strings.TrimSpace(verify.VerifyCode))

	// The tries a code, the address and the caller get
	// (auth_verify_code_limit.go). An address locked out by wrong codes, or a
	// caller that has spent its wrong tries, is refused before any code is
	// read.
	tryLimits := newVerifyCodeTryLimits(clientSession, *userAuth)
	if err := tryLimits.admit(); err != nil {
		return nil, err
	}

	var userId server.Id
	var networkId server.Id
	var networkName string
	// the address's sign-in was unverified when read. Its verification can
	// rotate the account's credentials, which takes the network's session
	// lifecycle lock exclusively, as a password reset does.
	pending := false
	// The live codes of the address's holder. A new code ends the ones sent
	// before it, so there is normally one. The guess is compared with them
	// here (tryGuess), once each has counted the try.
	liveCodes := []liveVerifyCode{}

	server.Db(clientSession.Ctx, func(conn server.PgConn) {
		liveCodes = []liveVerifyCode{}
		authUserId := findUserIdByUserAuth(
			&pgUserAuthUserIdLookup{ctx: clientSession.Ctx, conn: conn},
			*userAuth,
		)
		if authUserId == nil {
			return
		}
		userId = *authUserId
		result, err := conn.Query(
			clientSession.Ctx,
			`
				SELECT
					user_auth_verify.user_auth_verify_id,
					user_auth_verify.verify_code,
					network.network_id,
					network.network_name,
					EXISTS (
						SELECT 1 FROM network_user_auth_password
						WHERE
							network_user_auth_password.user_id = user_auth_verify.user_id AND
							network_user_auth_password.user_auth = $3 AND
							NOT network_user_auth_password.verified
					)
				FROM user_auth_verify
				INNER JOIN network ON network.network_id = `+NetworkOfOwnSignInSql("user_auth_verify.user_id")+`
				WHERE
					user_auth_verify.user_id = $2 AND
					user_auth_verify.used = false AND
					now() - INTERVAL '1 seconds' * $1 <= user_auth_verify.verify_time
				ORDER BY user_auth_verify.verify_time DESC, user_auth_verify.user_auth_verify_id
			`,
			int(DefaultUserAuthCodeSettings().VerifyCodeTimeout/time.Second),
			*authUserId,
			*userAuth,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var liveCode liveVerifyCode
				server.Raise(result.Scan(
					&liveCode.userAuthVerifyId,
					&liveCode.verifyCode,
					&networkId,
					&networkName,
					&pending,
				))
				liveCodes = append(liveCodes, liveCode)
			}
		})
	})

	invalidCode := func() (*AuthVerifyResult, error) {
		return &AuthVerifyResult{
			Error: &AuthVerifyResultError{
				Message: "Invalid code.",
			},
		}, nil
	}

	// the guess takes a try of each live code: a code past its tries is not
	// compared, and one whose last try this was is killed
	match, spentMessage := tryLimits.tryGuess(userId, liveCodes, normalVerifyCode)
	if match == nil {
		if spentMessage != "" {
			return &AuthVerifyResult{
				Error: &AuthVerifyResultError{
					Message: spentMessage,
				},
			}, nil
		}
		return invalidCode()
	}
	userAuthVerifyId := &match.userAuthVerifyId

	// the code was right, so its own tries are given back at once; every other
	// attempt of the account is once the code is used up (below)
	giveBackUserAuthCodeAttempts(userAuth, clientSession)

	clientKey := verifyCodeClientKey(clientSession)
	signUpPassword := signUpPasswordProof{}
	if pending && signUpPasswordDecides(verify.Password, *match, userId, normalVerifyCode, *userAuth, clientKey) {
		var err error
		signUpPassword, err = proveSignUpPassword(clientSession, userId, *userAuth, verify.Password)
		if err != nil {
			return nil, err
		}
	}

	isPro := IsProFresh(
		clientSession.Ctx,
		&networkId,
	)

	// A signed-in caller that verifies a sign-in method of its own network
	// (an email or phone added in Account) keeps its session: the verify
	// renews the caller's session. It started another session, which no app
	// installs: an unused "Verification code" sign-in listed for 90 days,
	// counted toward the session cap and refused there (session1118 C). Any
	// other caller starts a session, as before. Both credentials are
	// allocated outside the retryable transaction.
	// The code is a sign-in of its own, so the renewal is a full one also when
	// the caller presents a limited sign-in (session/limited_sign_in.go). One
	// that is limited by its first time, which a renewal keeps, starts a session
	// instead.
	presented := presentedNetworkCredential(clientSession, networkId, userId)
	var renewal *session.ByJwt
	if presented != nil {
		renewal = presented.Renew()
		renewal.Limited = false
		if renewal.LimitedSignIn() {
			presented, renewal = nil, nil
		}
	}
	if presented != nil {
		renewal.NetworkName = networkName
		renewal.GuestMode = false
		renewal.Pro = isPro
		// a legacy caller's first renewal is uncounted (Flag 4)
		session.PrepareRenewalSessionMint(renewal)
	}
	fresh := session.NewByJwt(
		networkId,
		userId,
		networkName,
		false,
		isPro,
	)
	session.PrepareSessionMint(fresh, true)
	// a credential of the account, network or client token, that shows the
	// caller controls it (auth_verify_claim.go)
	signedInCredential := presentedAccountCredential(clientSession, networkId, userId)
	operationId := server.NewId()

	newAccount := false
	invalid := false
	outcome := authVerifySignIn
	var signed string
	var signedCredential *session.ByJwt
	verifyInTx := func(tx server.PgTx) {
		// a rerun starts over
		newAccount = false
		invalid = false
		outcome = authVerifySignIn
		signed = ""
		signedCredential = nil

		// The verification commits with the session it returns: a session
		// the cap refuses (409 session_limit_reached) leaves the code unused
		// and the sign-in method unverified, so the same code works once a
		// session is signed out. It committed first, and the retry answered
		// "Invalid code." (session1118 C). The lifecycle lock comes first, as
		// in every mint, before the rows a credential rotation also writes.
		server.Raise(session.LockSessionLifecycle(clientSession.Ctx, tx, networkId, pending))

		if !verifyCodeUnusedInTx(clientSession.Ctx, tx, *userAuthVerifyId) {
			// another verification used the code first
			invalid = true
			return
		}

		// What the code proves (auth_verify_code_binding.go), and what the
		// caller does to the address (auth_verify_claim.go): a code proves
		// the address it was sent to, never the account that holds it.
		hold, otherUserAuths, accountProven := authVerifyHoldInTx(clientSession.Ctx, tx, userId, *userAuth)
		binding, issuedAfterPassword := classifyVerifyCode(
			*userAuthVerifyId,
			userId,
			normalVerifyCode,
			*userAuth,
			otherUserAuths,
			clientKey,
		)
		proof := authVerifyProof{
			passwordElsewhere: issuedAfterPassword,
		}
		switch binding {
		case verifyCodeBoundElsewhere:
			// a code sent to another of the account's addresses
			invalid = true
			return
		case verifyCodeUnbound:
			// A code a server sent before codes were bound, at most
			// UserAuthCodeSettings.VerifyCodeTimeout ago. It proves an address
			// only for an account that has no other, and it keeps that
			// sign-in's behavior.
			if 0 < len(otherUserAuths) {
				invalid = true
				return
			}
			proof.password = true
		case verifyCodeBoundAddressPassword:
			proof.password = true
		}
		if signUpPassword.proves(hold) {
			proof.password = true
		}
		proof.signedIn = authVerifySignedInTx(clientSession.Ctx, tx, signedInCredential)

		outcome = decideAuthVerify(hold, accountProven, proof)
		switch outcome {
		case authVerifyNotHeld:
			invalid = true
			return
		case authVerifyRefuse:
			return
		case authVerifyRelease:
			releaseUserAuthHoldInTx(clientSession.Ctx, tx, *userAuth, hold)
			useVerifyCodeInTx(clientSession.Ctx, tx, *userAuthVerifyId)
			return
		case authVerifyTakeOver:
			if !pending {
				// the address was verified when read, so the lifecycle lock is
				// shared; the caller verifies again
				invalid = true
				return
			}
			cutoff := takeOverAccountInTx(clientSession.Ctx, tx, networkId, userId, *userAuth, operationId)
			// the verifier's session starts at the cutoff, so the rotation
			// spares it
			fresh.CreateTime = server.CodecTime(cutoff)
		}

		// classify before marking this sign-in verified
		newAccount = isNewAccountVerification(
			&pgAuthVerifyAccountLookup{ctx: clientSession.Ctx, conn: tx},
			userId,
		)

		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
				UPDATE network_user_auth_password
				SET verified = true
				WHERE user_id = $1 AND user_auth = $2
			`,
			userId,
			userAuth,
		))
		switch outcome {
		case authVerifyVerifyRetiringPassword, authVerifyTakeOver:
			// a password set before the address was verified, by whoever
			// signed up, stops working unless this client proved it
			retirePasswordInTx(clientSession.Ctx, tx, userId, *userAuth)
		}

		useVerifyCodeInTx(clientSession.Ctx, tx, *userAuthVerifyId)

		if newAccount {
			// the welcome commits with the verification that completes the
			// sign-up
			addNetworkWelcomeInTx(clientSession.Ctx, tx, networkId, userId, *userAuth)
		}

		signed, signedCredential = signAuthVerifyInTx(clientSession.Ctx, tx, presented, renewal, fresh)
	}
	refusal := withTeamSignInRefusal(func() {
		server.Tx(clientSession.Ctx, verifyInTx, server.TxReadCommitted)
	}, func(refusal error) error {
		if outcome == authVerifyTakeOver {
			// the account changes hands with a sign-in alone
			return nil
		}
		return offerTeamRepairForCode(clientSession.Ctx, fresh, *userAuthVerifyId, refusal)
	})
	if refusal != nil {
		return nil, refusal
	}

	if invalid {
		return invalidCode()
	}
	if outcome != authVerifyRefuse {
		// The code is used up: what the account's attempts of every kind spent
		// is given back, as after a sign-in. A code that stays live gives back
		// its own tries alone, or each right entry of it would buy more
		// passwords.
		setUserAuthAttemptSuccessCommitted(clientSession.Ctx, userAuthAttemptId)
	}
	switch outcome {
	case authVerifyRelease:
		return &AuthVerifyResult{
			Error: &AuthVerifyResultError{
				Message: AuthVerifyReleasedMessage,
			},
		}, nil
	case authVerifyRefuse:
		return &AuthVerifyResult{
			Error: &AuthVerifyResultError{
				Message: AuthVerifySignInAgainMessage,
			},
		}, nil
	}

	// the address proved itself: its strikes and any lockout end
	tryLimits.address.clearCommitted(clientSession.Ctx)

	if server.SidecarMg5Linked() {
		// IsProFresh above read the network before this verification committed, and what it cached would keep the
		// network unverified for NetworkVerifiedSettings.CacheTtl
		refreshCommittedNetworkVerified(clientSession.Ctx, networkId)
	}

	clientSession.WithByJwt(signedCredential).ObserveAuthenticatedUse()
	result := &AuthVerifyResult{
		Network: &AuthVerifyResultNetwork{
			ByJwt: signed,
		},
		PasswordRetired: outcome == authVerifyTakeOver || outcome == authVerifyVerifyRetiringPassword,
		NewAccount:      newAccount,
	}
	return result, nil
}

// The verify's session, in the verification's transaction under the network's
// lifecycle lock: the presented credential's session renewed while it is
// still live, else a new session (the "verify" sign-in). A refusal raises, and
// the transaction rolls back with it.
func signAuthVerifyInTx(ctx context.Context, tx server.PgTx, presented *session.ByJwt, renewal *session.ByJwt, fresh *session.ByJwt) (string, *session.ByJwt) {
	if presented != nil {
		err := session.ValidateByJwtStateInTx(ctx, tx, presented, false)
		if err == nil {
			signed, err := session.RegisterAndSignInTx(ctx, tx, renewal, session.MintKindLegacy, nil, false)
			server.Raise(err)
			return signed, renewal
		}
		if errors.Is(err, session.ErrAuthUnavailable) {
			server.Raise(err)
		}
		// the caller's session has ended (revoked, rotated, expired): a new
		// session, as for a signed-out caller
	}
	server.Raise(session.ValidateByJwtStateInTx(ctx, tx, fresh, false))
	server.Raise(session.RefuseOutsideTeamIdpInTx(ctx, tx, fresh))
	signed, err := session.RegisterAndSignInTx(ctx, tx, fresh, "verify", nil, false)
	server.Raise(err)
	return signed, fresh
}

// The caller's own network credential on a route that serves signed-out
// callers: the request's signed network token (not an API key, not a client
// or lag guest token) for networkId and userId, or nil. Its signature and
// audience are checked here; its state in the caller's transaction
// (session.ValidateByJwtStateInTx).
func presentedNetworkCredential(clientSession *session.ClientSession, networkId server.Id, userId server.Id) *session.ByJwt {
	token, ok := strings.CutPrefix(http.Header(clientSession.Header).Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return nil
	}
	presented, err := session.ParseByJwtForAudience(clientSession.Ctx, token, session.ByJwtAudienceApi)
	if err != nil || presented.NetworkId != networkId || presented.UserId != userId || presented.ClientId != nil || presented.LagGuest {
		return nil
	}
	return presented
}

// authVerifyAccountLookup reads what decides whether a verification completes
// a new account's sign-up.
type authVerifyAccountLookup interface {
	// createAuthType is network_user.auth_type, the sign-in the account was
	// created with ("password" for an email or phone sign-up).
	createAuthType(userId server.Id) AuthType
	// hasVerifiedPasswordAuth reports whether any email or phone sign-in of
	// the user is already verified.
	hasVerifiedPasswordAuth(userId server.Id) bool
}

// isNewAccountVerification reports whether a verification, read before it
// marks its sign-in verified, is the one that completes an email or phone
// sign-up. That is the case only for an account created with an email or
// phone that has no verified email or phone sign-in yet. A network created
// with Apple, Google, a wallet, a seed phrase or as a guest that later adds an
// email or phone is an existing account, as is an account verifying a second
// email or phone, or re-verifying one.
func isNewAccountVerification(lookup authVerifyAccountLookup, userId server.Id) bool {
	if lookup.createAuthType(userId) != AuthTypePassword {
		return false
	}
	return !lookup.hasVerifiedPasswordAuth(userId)
}

type pgAuthVerifyAccountLookup struct {
	ctx  context.Context
	conn server.PgCanQuery
}

func (self *pgAuthVerifyAccountLookup) createAuthType(userId server.Id) (authType AuthType) {
	// the row lock serializes concurrent verifications of one account, so at
	// most one of them sees the account as new
	result, err := self.conn.Query(
		self.ctx,
		`SELECT auth_type FROM network_user WHERE user_id = $1 FOR UPDATE`,
		userId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var value *string
			server.Raise(result.Scan(&value))
			if value != nil {
				authType = *value
			}
		}
	})
	return
}

func (self *pgAuthVerifyAccountLookup) hasVerifiedPasswordAuth(userId server.Id) (verified bool) {
	result, err := self.conn.Query(
		self.ctx,
		`
			SELECT EXISTS (
				SELECT 1 FROM network_user_auth_password
				WHERE user_id = $1 AND verified = true
			)
		`,
		userId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&verified))
		}
	})
	return
}

// userAuthUserIdLookup reads the two places an email or phone sign-in can
// name its user.
type userAuthUserIdLookup interface {
	// passwordAuthUserId reads network_user_auth_password, where every email
	// and phone sign-in lives, including ones added later with AddAuth.
	passwordAuthUserId(userAuth string) *server.Id
	// legacyUserAuthUserId reads network_user.user_auth, which only holds the
	// identity the account was created with, of accounts that still have it as
	// a sign-in (auth_account_user_auth.go).
	legacyUserAuthUserId(userAuth string) *server.Id
}

// findUserIdByUserAuth resolves the user that signs in with an email or phone
// for verification and reset codes. The sign-in table is authoritative; the
// legacy column is a fallback for accounts whose only identity is that column.
// Looking only at network_user.user_auth meant an added sign-in could log in
// with its password but never got a verification or reset code.
func findUserIdByUserAuth(lookup userAuthUserIdLookup, userAuth string) *server.Id {
	if userId := lookup.passwordAuthUserId(userAuth); userId != nil {
		return userId
	}
	return lookup.legacyUserAuthUserId(userAuth)
}

type pgUserAuthUserIdLookup struct {
	ctx  context.Context
	conn server.PgCanQuery
}

func (self *pgUserAuthUserIdLookup) queryUserId(sql string, userAuth string) (userId *server.Id) {
	result, err := self.conn.Query(self.ctx, sql, userAuth)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&userId))
		}
	})
	return
}

func (self *pgUserAuthUserIdLookup) passwordAuthUserId(userAuth string) *server.Id {
	return self.queryUserId(
		`SELECT user_id FROM network_user_auth_password WHERE user_auth = $1 LIMIT 1`,
		userAuth,
	)
}

func (self *pgUserAuthUserIdLookup) legacyUserAuthUserId(userAuth string) *server.Id {
	legacyUsers := accountsCreatedWithUserAuth(self.ctx, self.conn, userAuth)
	if len(legacyUsers) == 0 {
		return nil
	}
	return &legacyUsers[0].UserId
}

type AuthVerifyCreateCodeArgs struct {
	UserAuth string `json:"user_auth"`
	CodeType VerifyCodeType
	// The user whose password the request asking for this code proved for the
	// address: a password sign-in that needs the address verified, or the
	// sign-up that set it. A code sent so is bound to the client network that
	// proved it, and verifying it there keeps the password
	// (auth_verify_code_binding.go). Never read from a request body.
	PasswordUserId *server.Id `json:"-"`
}

type AuthVerifyCreateCodeResult struct {
	VerifyCode *string                    `json:"verify_code,omitempty"`
	Error      *AuthVerifyCreateCodeError `json:"error,omitempty"`
}

type AuthVerifyCreateCodeError struct {
	Message string `json:"message"`
}

// The verification code to mail or text to an email or phone: the user's live
// code again, where a new code would be the same code to its reader
// (auth_code_resend.go), or a new code that voids the codes sent before it.
// Either spends the send limits and budgets.
func AuthVerifyCreateCode(
	verifyCreateCode AuthVerifyCreateCodeArgs,
	clientSession *session.ClientSession,
) (*AuthVerifyCreateCodeResult, error) {
	userAuth, _ := NormalUserAuthV1(&verifyCreateCode.UserAuth)

	if userAuth == nil {
		result := &AuthVerifyCreateCodeResult{
			Error: &AuthVerifyCreateCodeError{
				Message: "Invalid user auth.",
			},
		}
		return result, nil
	}

	// no code to an address at a blocked domain, refused before any budget
	// is spent (email_domain_block.go)
	if err := emailDomainBlockedCodeRefusal(clientSession, *userAuth); err != nil {
		return nil, err
	}

	// Rate-limit code sends (keyed by user_auth + client address) so an attacker
	// cannot bomb a target's email/SMS or repeatedly invalidate their pending code.
	// Each send intentionally consumes its attempt budget, that of the codes sent
	// (not marked success).
	if userAuthAttemptId, allow := userAuthCodeSendAttempt(userAuth, clientSession); !allow {
		return nil, userAuthAttemptId.refusal(userAuth)
	}

	// no code is sent to an address locked out by wrong codes
	// (auth_verify_code_limit.go): it could not be verified until the
	// lockout ends
	if err := verifyCodeSendRefusal(clientSession, *userAuth); err != nil {
		return nil, err
	}

	settings := DefaultUserAuthCodeSettings()
	issued := false
	var verifyCode string
	var sendErr error

	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		// a rerun starts over
		issued = false
		verifyCode = ""
		sendErr = nil

		userId := findUserIdByUserAuth(
			&pgUserAuthUserIdLookup{ctx: clientSession.Ctx, conn: tx},
			*userAuth,
		)

		if userId == nil {
			return
		}

		// the user's code sends one after another, each reading what the one
		// before it wrote: the budget, and the code it sends again or replaces
		lockUserAuthCodeSendsInTx(clientSession.Ctx, tx, *userId, AccountActionVerifyCodeSend)

		// the address's daily budget (auth_code_send_limit.go), spent by a code
		// sent again as by a new one, and before the code already sent is
		// replaced, so a refusal leaves it usable
		sendErr = spendUserAuthCodeSendInTx(clientSession.Ctx, tx, *userAuth, AccountActionVerifyCodeSend)
		if sendErr != nil {
			return
		}

		// The code is bound to the address, and to this client network when
		// this request proved the account's password, or when it asks again
		// for a code that this client was sent after proving it (a resend).
		clientKey := verifyCodeClientKey(clientSession)
		var passwordClientKey *[32]byte
		if clientKey != nil {
			passwordProven := verifyCreateCode.PasswordUserId != nil && *verifyCreateCode.PasswordUserId == *userId
			if passwordProven || liveVerifyCodeProvenInTx(clientSession.Ctx, tx, *userId, *userAuth, *clientKey) {
				passwordClientKey = clientKey
			}
		}

		// the live code sent again, so the messages already sent keep working
		if liveCode, ok := resendVerifyCodeInTx(clientSession.Ctx, tx, *userId, *userAuth, verifyCreateCode.CodeType, passwordClientKey, settings); ok {
			issued = true
			verifyCode = liveCode
			return
		}

		// invalidate existing codes and create a new code.
		// `used = false` bounds the update to the user's live codes; without it
		// every code send rewrote the user's entire code history (already-used
		// rows included), which bloated the table and serialized concurrent sends
		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
				UPDATE user_auth_verify
				SET used = true
				WHERE user_id = $1 AND used = false
			`,
			userId,
		))

		issued = true
		verifyCode = createVerifyCode(verifyCreateCode.CodeType)
		userAuthVerifyId := newVerifyCodeId(*userId, verifyCode, *userAuth, passwordClientKey)
		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
				INSERT INTO user_auth_verify
				(user_auth_verify_id, user_id, verify_code)
				VALUES ($1, $2, $3)
			`,
			userAuthVerifyId,
			userId,
			verifyCode,
		))
	}, server.TxReadCommitted)

	if sendErr != nil {
		return nil, sendErr
	}
	if issued {
		result := &AuthVerifyCreateCodeResult{
			VerifyCode: &verifyCode,
		}
		return result, nil
	}

	// no account for the user auth: a refusal the caller sees
	return nil, errors.New("400 Invalid login.")
}

type AuthPasswordResetCreateCodeArgs struct {
	UserAuth string `json:"error"`
}

type AuthPasswordResetCreateCodeResult struct {
	ResetCode *string                           `json:"reset_code,omitempty"`
	Error     *AuthPasswordResetCreateCodeError `json:"error,omitempty"`
}

type AuthPasswordResetCreateCodeError struct {
	Message string `json:"message"`
}

// the refusal of a password reset code for an email or phone that was never
// verified
const AuthPasswordResetUnverifiedMessage = "This email or phone has not been verified, so a password reset code cannot be sent to it."

// The password reset code to mail or text to an email or phone: the user's
// live code again, where it was sent to that address (auth_code_resend.go), or
// a new code that voids the codes sent before it. Either spends the send
// limits and budgets.
func AuthPasswordResetCreateCode(
	resetCreateCode AuthPasswordResetCreateCodeArgs,
	clientSession *session.ClientSession,
) (*AuthPasswordResetCreateCodeResult, error) {
	userAuth, _ := NormalUserAuthV1(&resetCreateCode.UserAuth)

	if userAuth == nil {
		result := &AuthPasswordResetCreateCodeResult{
			Error: &AuthPasswordResetCreateCodeError{
				Message: "Invalid user auth.",
			},
		}
		return result, nil
	}

	// no code to an address at a blocked domain, refused before any budget
	// is spent (email_domain_block.go)
	if err := emailDomainBlockedCodeRefusal(clientSession, *userAuth); err != nil {
		return nil, err
	}

	// Rate-limit code sends (keyed by user_auth + client address) so an attacker
	// cannot bomb a target's email/SMS or repeatedly invalidate their pending code.
	// Each send intentionally consumes its attempt budget, that of the codes sent
	// (not marked success).
	if userAuthAttemptId, allow := userAuthCodeSendAttempt(userAuth, clientSession); !allow {
		return nil, userAuthAttemptId.refusal(userAuth)
	}

	settings := DefaultUserAuthCodeSettings()
	issued := false
	var resetCode string
	var sendErr error

	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		// a rerun starts over
		issued = false
		resetCode = ""
		sendErr = nil

		lookup := &pgUserAuthUserIdLookup{ctx: clientSession.Ctx, conn: tx}
		userId := findUserIdByUserAuth(lookup, *userAuth)

		if userId == nil {
			return
		}

		// a reset code goes only to an email or phone the account verified. A
		// sign-up with someone else's address is never verified, and its
		// address was sent a reset code on every request (support inbox 835).
		// An address that is only the identity the account was created with,
		// such as a Google or Apple account's email, has no sign-in row to
		// check and is sent its code as before; so is one the account holds by
		// an Apple or Google sign-in. An email or phone sign-up nobody verified
		// within UnverifiedUserAuthClaimTimeout is abandoned, or held with
		// someone else's address: its address is sent the code, and the reset
		// replaces the password whoever signed up set and ends every
		// credential (AuthPasswordSet). Signing in then verifies the address.
		hold, _, _ := authVerifyHoldInTx(clientSession.Ctx, tx, *userId, *userAuth)
		if !hold.held() {
			// removed since the lookup: no account for the user auth
			return
		}
		if hold.pending() && !(hold.signUp() && hold.stale(server.NowUtc())) {
			sendErr = errors.New("400 " + AuthPasswordResetUnverifiedMessage)
			return
		}

		// the user's reset code sends one after another, each reading what
		// the one before it wrote: the budget, and the code it sends again or
		// replaces
		lockUserAuthCodeSendsInTx(clientSession.Ctx, tx, *userId, AccountActionResetCodeSend)

		// the address's daily budget (auth_code_send_limit.go), spent by a code
		// sent again as by a new one, and before the code already sent is
		// replaced, so a refusal leaves it usable
		sendErr = spendUserAuthCodeSendInTx(clientSession.Ctx, tx, *userAuth, AccountActionResetCodeSend)
		if sendErr != nil {
			return
		}

		// the live code sent again, so the messages already sent keep working
		if liveCode, ok := resendResetCodeInTx(clientSession.Ctx, tx, *userId, *userAuth, settings); ok {
			issued = true
			resetCode = liveCode
			return
		}

		// delete existing codes and create a new code. A code that ends keeps
		// no address (auth_code_resend.go)
		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
				UPDATE user_auth_reset
				SET used = true, user_auth_hash = NULL
				WHERE user_id = $1
			`,
			userId,
		))

		issued = true
		userAuthResetId := server.NewId()
		resetCode = createResetCode()
		// the code keeps the address it is sent to while it lives
		// (auth_code_resend.go)
		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
				INSERT INTO user_auth_reset
				(user_auth_reset_id, user_id, reset_code, user_auth_hash)
				VALUES ($1, $2, $3, $4)
			`,
			userAuthResetId,
			userId,
			resetCode,
			resetCodeAddressHash(*userAuth),
		))
	}, server.TxReadCommitted)

	if sendErr != nil {
		return nil, sendErr
	}
	if issued {
		result := &AuthPasswordResetCreateCodeResult{
			ResetCode: &resetCode,
		}
		return result, nil
	}

	// no account for the user auth: a refusal the caller sees
	return nil, errors.New("400 Invalid login.")
}

type AuthPasswordSetArgs struct {
	ResetCode string `json:"reset_code"`
	Password  string `json:"password"`
}

// IMPORTANT do not return this to the client.
// The result of setting the password must not reveal the user auth to the client, in case the reset code was guessed
type AuthPasswordSetResult struct {
	NetworkId server.Id
	Error     *AuthPasswordSetError
}

type AuthPasswordSetError struct {
	Message string `json:"message"`
}

// the refusal for a reset of an account with no email or phone password sign-in
const AuthPasswordSetNoPasswordAuthMessage = "This account has no password sign-in. Add an email or phone with a password in Settings, or sign in with Google, Apple or your wallet."

type authPasswordSetBeforeLifecycleLockKey struct{}

func AuthPasswordSet(
	passwordSet AuthPasswordSetArgs,
	clientSession *session.ClientSession,
) (*AuthPasswordSetResult, error) {
	// apply the same password policy as adding a password auth method.
	// This is checked before the reset code so the response does not depend on
	// whether the code is valid, and an invalid password leaves the code unused.
	if !passwordValid(passwordSet.Password) {
		return &AuthPasswordSetResult{
			Error: &AuthPasswordSetError{
				Message: fmt.Sprintf("Password must have at least %d characters", MinPasswordLength),
			},
		}, nil
	}

	userAuthAttemptId, allow := UserAuthAttempt(nil, clientSession)
	if !allow {
		// nil user auth: the reset code must not reveal which account it
		// belongs to, so this attempt is recorded against the client address
		// alone and the refusal is address-scoped.
		return nil, maxUserAuthAttemptsError(nil)
	}

	resetValidSeconds := int(DefaultUserAuthCodeSettings().ResetCodeTimeout / time.Second)

	var userId server.Id
	var userAuthResetId *server.Id
	var networkId server.Id
	var networkName string
	var hasPasswordAuth bool
	// the user administers the network, its personal network; else the network
	// is the team its own converted into in place (NetworkOfOwnSignInSql), where
	// the reset is of the person's own account alone (QD-1716)
	var admin bool
	// the account's emails and phones, whose attempt histories the reset clears
	var passwordUserAuths []string

	server.Db(clientSession.Ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			clientSession.Ctx,
			`
				SELECT
					network_user.user_id,
					user_auth_reset.user_auth_reset_id,
					network.network_id,
					network.network_name,
					EXISTS (
						SELECT 1 FROM network_user_auth_password
						WHERE network_user_auth_password.user_id = network_user.user_id
					) AS has_password_auth,
					COALESCE(network.admin_user_id = network_user.user_id, false)
				FROM network_user
				INNER JOIN user_auth_reset ON
					user_auth_reset.user_id = network_user.user_id AND
					user_auth_reset.reset_code = $1 AND
					used = false AND
					now() - INTERVAL '1 seconds' * $2 <= user_auth_reset.reset_time
				INNER JOIN network ON network.network_id = `+NetworkOfOwnSignInSql("network_user.user_id")+`
			`,
			passwordSet.ResetCode,
			resetValidSeconds,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(
					&userId,
					&userAuthResetId,
					&networkId,
					&networkName,
					&hasPasswordAuth,
					&admin,
				))
			}
		})
	})

	if userAuthResetId == nil {
		// an unknown, used or expired reset code
		return nil, errors.New("400 Invalid login.")
	}

	// A reset code also reaches an account whose only email is the legacy
	// network_user.user_auth, e.g. a Google or Apple sign-in. Such an account
	// has no password sign-in, so the update below would change nothing while
	// the result reported success. The code is left unused and no session is
	// retired.
	if !hasPasswordAuth {
		return &AuthPasswordSetResult{
			Error: &AuthPasswordSetError{
				Message: AuthPasswordSetNoPasswordAuthMessage,
			},
		}, nil
	}

	// valid reset code
	passwordSalt := createPasswordSalt()
	passwordHash := computePasswordHashV1([]byte(passwordSet.Password), passwordSalt)

	operationId := server.NewId()
	// another reset, or the removal of a sign-in, used the code since it was read
	codeUsed := false
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		codeUsed = false
		if hook, ok := clientSession.Ctx.Value(authPasswordSetBeforeLifecycleLockKey{}).(func()); ok {
			hook()
		}
		server.Raise(session.LockSessionLifecycle(clientSession.Ctx, tx, networkId, true))
		// Include every login admitted before this exclusive lock. Sampling before
		// the wait incorrectly spared old-password logins which won that race.
		cutoff := server.NowUtc()
		// Consume the reset under its row lock; concurrent reuse cannot rotate twice.
		var unused bool
		server.Raise(tx.QueryRow(clientSession.Ctx, `SELECT NOT used FROM user_auth_reset WHERE user_auth_reset_id=$1 FOR UPDATE`, userAuthResetId).Scan(&unused))
		if !unused {
			codeUsed = true
			return
		}
		if admin {
			server.Raise(session.JournalSessionRetirementInTx(clientSession.Ctx, tx, networkId, operationId, "reset", cutoff))
			server.RaisePgResult(tx.Exec(clientSession.Ctx, `UPDATE auth_code SET remaining_uses=0 WHERE network_id=$1 AND create_time<$2 AND active`, networkId, cutoff))
		} else {
			// a team's sessions are its every member's, so the reset retires
			// none of them: the credential_change_time below refuses each token
			// of this person's, a member's among them, and only the person's
			// own codes end (QD-1716)
			server.RaisePgResult(tx.Exec(clientSession.Ctx, `UPDATE auth_code SET remaining_uses=0 WHERE network_id=$1 AND user_id=$3 AND create_time<$2 AND active`, networkId, cutoff, userId))
		}
		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
				UPDATE network_user_auth_password
				SET password_hash = $1, password_salt = $2
				WHERE user_id = $3
			`,
			passwordHash,
			passwordSalt,
			userId,
		))

		// a used code keeps no address (auth_code_resend.go)
		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
				UPDATE user_auth_reset
				SET used = true, user_auth_hash = NULL
				WHERE user_auth_reset_id = $1
			`,
			userAuthResetId,
		))

		// A password reset is an account-wide credential rotation. Any API or
		// connect JWT created before this timestamp is rejected immediately:
		// the revocation records refuse them before the rotation commits.
		server.Raise(session.RotateCredentialRecordsInTx(clientSession.Ctx, tx, userId, cutoff))
		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
				UPDATE network_user
				SET credential_change_time = $2
				WHERE user_id = $1
			`,
			userId, cutoff,
		))
		// and it ends the applications the user approved
		RevokeUserGrantsInTx(clientSession.Ctx, tx, userId, cutoff)

		// the password-changed notice commits with the change
		addPasswordSetNoticeInTx(clientSession.Ctx, tx, networkId, admin, userId, *userAuthResetId)

		// a rerun starts over
		passwordUserAuths = nil
		result, err := tx.Query(
			clientSession.Ctx,
			`
				SELECT user_auth FROM network_user_auth_password
				WHERE user_id = $1
			`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var userAuth string
				server.Raise(result.Scan(&userAuth))
				passwordUserAuths = append(passwordUserAuths, userAuth)
			}
		})
	}, server.TxReadCommitted)
	if codeUsed {
		return nil, errors.New("400 Invalid login.")
	}

	SetUserAuthAttemptSuccess(clientSession.Ctx, userAuthAttemptId, true)
	// the reset proved the account's address: its earlier failed sign-ins and
	// reset sends no longer refuse the sign-in that follows
	setUserAuthAttemptsResetSuccess(clientSession, passwordUserAuths)

	result := &AuthPasswordSetResult{
		NetworkId: networkId,
	}
	return result, nil
}

// The random bytes of an auth code. Its text is their URL-safe base64, 684
// characters with its padding.
const authCodeByteCount = 512

// What a code that redeems nothing is answered with: why, as far as the code's
// own records tell.
const (
	authCodeIncompleteMessage = "This auth code is incomplete. Copy the whole code and try again."
	authCodeExpiredMessage    = "This auth code has expired. Create a new code and try again."
	authCodeUsedMessage       = "This auth code was already used. Create a new code and try again."
	authCodeReplacedMessage   = "This auth code was replaced: the account signed out or changed its sign-in after the code was created. Create a new code and try again."
	authCodeInvalidMessage    = "Invalid auth code."
)

const ActiveAuthCodeLimitPerNetwork = 500
const DefaultAuthCodeDuration = 1 * time.Minute
const MaxAuthCodeDuration = 24 * time.Hour
const DefaultAuthCodeUses = 1
const MaxAuthCodeUses = 100

type AuthCodeCreateArgs struct {
	DurationMinutes float64 `json:"duration_minutes,omitempty"`
	Uses            int     `json:"uses,omitempty"`

	// identity roles and principal carried by logins minted from this code.
	// Only a network-level non-guest session may set these; when omitted, the
	// session's own roles and principal are inherited.
	Roles     []string `json:"roles,omitempty"`
	Principal string   `json:"principal,omitempty"`
}

type AuthCodeCreateResult struct {
	AuthCode        string               `json:"auth_code,omitempty"`
	DurationMinutes float64              `json:"duration_minutes,omitempty"`
	Uses            int                  `json:"uses,omitempty"`
	Error           *AuthCodeCreateError `json:"error,omitempty"`
}

type AuthCodeCreateError struct {
	AuthCodeLimitExceeded bool   `json:"auth_code_limit_exceeded,omitempty"`
	Message               string `json:"message,omitempty"`
}

func AuthCodeCreate(
	codeCreate *AuthCodeCreateArgs,
	clientSession *session.ClientSession,
) (codeCreateResult *AuthCodeCreateResult, returnErr error) {
	// the caller's session is registered again before a code derives from it:
	// a refusal, or a session store that does not answer, is the route's
	// answer, not a 500
	defer recoverSessionRefusal(&codeCreateResult, &returnErr)

	// // todo:  the device needs to be cleaned up. There is an issue where we should keep the admin jwt in the device  and create clients on demand, or when they expire.
	// // when the device is fixed the client id check can come back in
	//
	// if session.ByJwt.ClientId != nil {
	// 	// the clientId is not threaded currently
	// 	// no need to implement this now
	// 	codeCreateResult = &AuthCodeCreateResult{
	// 		Error: &AuthCodeCreateError{
	// 			AuthCodeLimitExceeded: true,
	// 			Message:               "A client JWT cannot create an auth code.",
	// 		},
	// 	}
	// 	return
	// }

	// the code signs in as the network (AuthCodeLogin), with none of an agent
	// key's caps: a key the network handed an agent never gets one
	// (agent_key_model.go)
	if agentKeySession(clientSession) {
		return nil, errAgentKeyCreatesNoAuthCode
	}

	roles, principal, message := validateClientIdentityArgs(codeCreate.Roles, codeCreate.Principal, clientSession)
	if message != "" {
		codeCreateResult = &AuthCodeCreateResult{
			Error: &AuthCodeCreateError{
				Message: message,
			},
		}
		return
	}

	limited := clientSession.LimitedSignIn()
	if limited && !server.SidecarMg0Linked() {
		// the code could not say that its sign-in is limited
		return nil, session.SignInAgainRequired()
	}
	teamSso := clientSession.ByJwt.TeamSso
	if teamSso && !server.SidecarMg0Linked() {
		// nor that a team's IdP gave it
		return nil, session.OwnSignInRequired()
	}

	authCodeId := server.NewId()
	authCodeBytes := make([]byte, authCodeByteCount)
	if _, err := rand.Read(authCodeBytes); err != nil {
		return nil, err
	}
	authCode := base64.URLEncoding.EncodeToString(authCodeBytes)

	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		server.Raise(session.LockSessionLifecycle(clientSession.Ctx, tx, clientSession.ByJwt.NetworkId, false))
		// the network's code creates one after another, each counting the
		// codes the one before it minted: two copies of one request sent
		// together used to count before either minted, and both passed the
		// limit with room for one. Taken after the shared lifecycle lock, as
		// every create takes them.
		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			fmt.Sprintf("auth-code-create/v1:%s", clientSession.ByJwt.NetworkId),
		))
		server.Raise(session.ValidateByJwtStateInTx(clientSession.Ctx, tx, clientSession.ByJwt, false))
		result, err := tx.Query(
			clientSession.Ctx,
			`
			SELECT COUNT(*) AS auth_code_count
			FROM auth_code
			WHERE
				network_id = $1 AND
				active = true
			`,
			clientSession.ByJwt.NetworkId,
		)

		authCodeCount := 0

		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&authCodeCount))
			}
		})
		if ActiveAuthCodeLimitPerNetwork <= authCodeCount {
			codeCreateResult = &AuthCodeCreateResult{
				Error: &AuthCodeCreateError{
					AuthCodeLimitExceeded: true,
					Message:               "Auth code limit exceeded.",
				},
			}
			return
		}

		duration := DefaultAuthCodeDuration
		if 0 < codeCreate.DurationMinutes {
			duration = time.Duration(codeCreate.DurationMinutes*60*1000) * time.Millisecond
		}
		if MaxAuthCodeDuration < duration {
			duration = MaxAuthCodeDuration
		}
		uses := DefaultAuthCodeUses
		if 0 < codeCreate.Uses {
			uses = codeCreate.Uses
		}
		if MaxAuthCodeUses < uses {
			uses = MaxAuthCodeUses
		}

		// the auth code assumes the create time of the root jwt
		// this is to enable all derivative auth to be expired by expiring the root
		createTime := clientSession.ByJwt.CreateTime
		now := server.NowUtc()
		endTime := now.Add(duration)
		if clientSession.ByJwt.SessionId != nil {
			horizon, err := session.RegisterRestoredSessionInTx(clientSession.Ctx, tx, clientSession.ByJwt, now)
			server.Raise(err)
			// in UTC, as the end_time column holds it
			effective := time.UnixMilli(horizon.AcceptUntil).UTC()
			if effective.Before(endTime) {
				endTime = effective
				duration = endTime.Sub(now)
			}
			if duration <= 0 {
				server.Raise(&session.SessionError{Code: "session_upgrade_required", Status: 409})
			}
		}

		server.RaisePgResult(tx.Exec(
			clientSession.Ctx,
			`
			INSERT INTO auth_code (
				auth_code_id,
	            network_id,
	            user_id,
	            auth_code,
	            create_time,
	            end_time,
	            uses,
	            remaining_uses,
	            principal,
 origin_session_id
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $7, $8, $9)
			`,
			authCodeId,
			clientSession.ByJwt.NetworkId,
			clientSession.ByJwt.UserId,
			authCode,
			createTime,
			endTime,
			uses,
			principal,
			clientSession.ByJwt.SessionId,
		))

		// the code ends with the key it descends from (§7.4), and so does the
		// login it mints
		apiKeyId := clientSession.ApiKeyId
		if apiKeyId == nil {
			apiKeyId = clientSession.ByJwt.ApiKeyId
		}
		if apiKeyId != nil && server.SidecarMg0Linked() {
			server.RaisePgResult(tx.Exec(
				clientSession.Ctx,
				`UPDATE auth_code SET api_key_id = $2 WHERE auth_code_id = $1`,
				authCodeId,
				apiKeyId,
			))
		}
		// the code of a limited sign-in signs in with a limited one
		if limited {
			server.RaisePgResult(tx.Exec(
				clientSession.Ctx,
				`UPDATE auth_code SET limited = true WHERE auth_code_id = $1`,
				authCodeId,
			))
		}
		// the code of a team's IdP signs in as that IdP does, to the team alone
		if teamSso {
			server.RaisePgResult(tx.Exec(
				clientSession.Ctx,
				`UPDATE auth_code SET team_sso = true WHERE auth_code_id = $1`,
				authCodeId,
			))
		}

		if 0 < len(roles) {
			server.BatchInTx(clientSession.Ctx, tx, func(batch server.PgBatch) {
				for _, role := range roles {
					batch.Queue(
						`
						INSERT INTO auth_code_role (
							auth_code_id,
							role
						) VALUES ($1, $2)
						`,
						authCodeId,
						role,
					)
				}
			})
		}

		codeCreateResult = &AuthCodeCreateResult{
			AuthCode:        authCode,
			DurationMinutes: float64(duration) / float64(time.Minute),
			Uses:            uses,
		}
	}, server.TxReadCommitted)

	return
}

// removeExpiredAuthCodesBatchSize / removeExpiredVerifyCodesBatchSize bound each
// delete pass so the reap drains in bounded, short-locking transactions instead
// of deleting the whole expired backlog under one long lock. Vars (not consts)
// so tests can drive the multi-batch drain loop with a small batch.
var removeExpiredAuthCodesBatchSize = 10000
var removeExpiredVerifyCodesBatchSize = 50000

func RemoveExpiredAuthCodes(ctx context.Context, minTime time.Time) (authCodeCount int) {
	// LIMIT-batched drain: each pass selects at most a batch of expired auth
	// codes (ordered by end_time) and deletes them from auth_code + auth_code_role
	// in its own tx, until a pass removes fewer than the batch size.
	for {
		batchCount := 0
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			result, err := tx.Query(
				ctx,
				`
					SELECT
						auth_code_id
					FROM auth_code
					WHERE
						NOT active OR
						end_time < $1
					ORDER BY end_time
					LIMIT $2
				`,
				minTime.UTC(),
				removeExpiredAuthCodesBatchSize,
			)
			authCodeIds := []server.Id{}
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var authCodeId server.Id
					server.Raise(result.Scan(&authCodeId))
					authCodeIds = append(authCodeIds, authCodeId)
				}
			})

			batchCount = len(authCodeIds)
			if batchCount == 0 {
				return
			}

			server.RaisePgResult(tx.Exec(
				ctx,
				`
				DELETE FROM auth_code
				WHERE auth_code_id = ANY($1::uuid[])
				`,
				authCodeIds,
			))

			server.RaisePgResult(tx.Exec(
				ctx,
				`
				DELETE FROM auth_code_role
				WHERE auth_code_id = ANY($1::uuid[])
				`,
				authCodeIds,
			))
		})

		authCodeCount += batchCount
		if batchCount < removeExpiredAuthCodesBatchSize {
			break
		}
	}

	return
}

func RemoveExpiredVerifyCodes(ctx context.Context, minTime time.Time) {
	verifyMinTime := server.NowUtc().Add(-DefaultUserAuthCodeSettings().VerifyCodeTimeout)
	// LIMIT-batched drain (ordered by verify_time, served by the
	// user_auth_verify_verify_time index), each pass its own tx until a pass
	// removes fewer than the batch size. Raise on error so a silently failing
	// cleanup cannot quietly let the table grow unbounded again (see
	// AuthVerifyCreateCode).
	for {
		batchCount := int64(0)
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
				DELETE FROM user_auth_verify
				USING (
					SELECT user_auth_verify_id
					FROM user_auth_verify
					WHERE
						(used = true AND verify_time < $1)
						OR verify_time < $2
					ORDER BY verify_time
					LIMIT $3
				) t
				WHERE user_auth_verify.user_auth_verify_id = t.user_auth_verify_id
				`,
				minTime.UTC(),
				verifyMinTime.UTC(),
				removeExpiredVerifyCodesBatchSize,
			))
			batchCount = tag.RowsAffected()
		})
		if batchCount < int64(removeExpiredVerifyCodesBatchSize) {
			break
		}
	}

	return
}

type AuthCodeLoginArgs struct {
	RequestId *server.Id `json:"request_id,omitempty"`
	AuthCode  string     `json:"auth_code,omitempty"`
}

type AuthCodeLoginResult struct {
	ByJwt string              `json:"by_jwt,omitempty"`
	Error *AuthCodeLoginError `json:"error,omitempty"`
}

type AuthCodeLoginError struct {
	Message string `json:"message,omitempty"`
}

func AuthCodeLogin(codeLogin *AuthCodeLoginArgs, clientSession *session.ClientSession) (*AuthCodeLoginResult, error) {
	return authCodeLoginSession(codeLogin, clientSession)
}

// The network admin has null email/phone auth. Optional notifications may
// skip this outcome, but must still propagate database failures.
var ErrMissingUserAuth = errors.New("Missing user auth.")

// The network admin's email or phone, read on a pooled connection.
func GetUserAuth(ctx context.Context, networkId server.Id) (userAuth string, returnErr error) {
	server.Db(ctx, func(conn server.PgConn) {
		userAuth, returnErr = getUserAuth(ctx, conn, networkId)
	})
	return
}

// Reads on the caller's transaction, so code that runs in an open transaction
// does not hold a second pooled connection for the read.
func GetUserAuthInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (string, error) {
	return getUserAuth(ctx, tx, networkId)
}

// The email or phone of each network's admin, read on the caller's
// transaction in one query. Networks whose admin has neither, and networks
// that are gone, are absent.
func GetUserAuthsInTx(ctx context.Context, tx server.PgTx, networkIds []server.Id) map[server.Id]string {
	networkIdUserAuths := map[server.Id]string{}
	if len(networkIds) == 0 {
		return networkIdUserAuths
	}
	result, err := tx.Query(
		ctx,
		`
			SELECT
				network.network_id,
				network_user.user_auth
			FROM network
			INNER JOIN network_user ON network_user.user_id = network.admin_user_id
			WHERE
				network.network_id = ANY($1) AND
				network_user.user_auth IS NOT NULL
		`,
		networkIds,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var networkId server.Id
			var userAuth string
			server.Raise(result.Scan(&networkId, &userAuth))
			networkIdUserAuths[networkId] = userAuth
		}
	})
	return networkIdUserAuths
}

// An admin without email or phone auth is `ErrMissingUserAuth`; a missing
// network is an empty user auth and no error.
func getUserAuth(ctx context.Context, query server.PgCanQuery, networkId server.Id) (userAuth string, returnErr error) {
	result, err := query.Query(
		ctx,
		`
			SELECT
				network_user.user_auth
			FROM network
			INNER JOIN network_user ON network_user.user_id = network.admin_user_id
			WHERE network.network_id = $1
		`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var userAuth_ *string
			server.Raise(result.Scan(&userAuth_))
			if userAuth_ != nil {
				userAuth = *userAuth_
			} else {
				// jwt auth
				returnErr = ErrMissingUserAuth
			}
		}
	})
	return
}
