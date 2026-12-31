package model

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/solana-foundation/solana-go/v2"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

type NetworkUser struct {
	UserId   server.Id `json:"user_id"`
	UserAuth *string   `json:"user_auth,omitempty"`
	// the account proved UserAuth (networkUserAddressVerified); false without one
	Verified        bool                        `json:"verified"`
	AuthType        string                      `json:"auth_type"`
	NetworkName     string                      `json:"network_name"`
	WalletAddress   *string                     `json:"wallet_address,omitempty"` // one bound wallet, or empty; WalletAuths lists all, at most one per chain
	UserAuths       []NetworkUserUserAuth       `json:"user_auths,omitempty"`
	SsoAuths        []NetworkUserSsoAuth        `json:"sso_auths,omitempty"`
	WalletAuths     []NetworkUserWalletAuth     `json:"wallet_auths,omitempty"`
	SeedphraseAuths []NetworkUserSeedphraseAuth `json:"seedphrase_auths,omitempty"`
	AuthTypes       []string                    `json:"auth_types"`
}

type NetworkUserUserAuth struct {
	UserAuth     string       `json:"user_auth,omitempty"`
	AuthType     UserAuthType `json:"auth_type"`
	Verified     bool         `json:"-"`
	PasswordHash []byte       `json:"-"`
	PasswordSalt []byte       `json:"-"`
}

type NetworkUserSsoAuth struct {
	UserId   *server.Id  `json:"user_id,omitempty"`
	AuthType SsoAuthType `json:"auth_type"`
	// Always empty. GET /network/user answers this type to any app
	// credential, a client token included, and it carried the sign-in token
	// stored when the sign-in was added: an unexpired one signs in at
	// /auth/login as the network. The api documents the key as a required
	// string, so it stays, empty; the readers below never read the stored
	// token.
	AuthJwt  string  `json:"auth_jwt"`
	UserAuth *string `json:"user_auth,omitempty"`
	// the provider's stable id of the account (AuthJwt.Subject), nil until
	// recorded. Only the sign-in lookups read it; never answered.
	ProviderSub *string `json:"-"`
}

type NetworkUserWalletAuth struct {
	UserId        *server.Id `json:"user_id,omitempty"`
	WalletAddress *string    `json:"wallet_address,omitempty"`
	Blockchain    string     `json:"blockchain"`
	// the double key the wallet's network registered, nil for none
	// (wallet_auth_double_key.go). Only getWalletAuthsByAddress reads it;
	// never answered.
	DoublePublicKey []byte `json:"-"`
}

type NetworkUserSeedphraseAuth struct {
	Seedphrase string    `json:"-"`
	CreateTime time.Time `json:"create_time"`
}

func GetNetworkUser(
	ctx context.Context,
	userId server.Id,
) *NetworkUser {

	var networkUser *NetworkUser

	server.Db(ctx, func(conn server.PgConn) {

		result, err := conn.Query(
			ctx,
			`
			SELECT
				network_user.user_id,
				network_user.auth_type,
				network_user.user_auth,
				network_user.wallet_address,
				network.network_name
			FROM network_user
			LEFT JOIN network ON
				network.network_id = `+NetworkOfOwnSignInSql("network_user.user_id")+`
			WHERE network_user.user_id = $1
		`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {

				networkUser = &NetworkUser{}

				server.Raise(result.Scan(
					&networkUser.UserId,
					&networkUser.AuthType,
					&networkUser.UserAuth,
					&networkUser.WalletAddress,
					&networkUser.NetworkName,
				))
			}
		})

	})

	// Authentication readers own separate transactions. Release the profile
	// connection before they acquire another slot from the same pool.

	if networkUser == nil {
		glog.Infof("No network user found for user ID: %s", userId)
		// No user found with this ID
		return nil
	}

	/**
	 * Get SSO auths for the user
	 */
	ssoAuths, err := getSsoAuths(ctx, userId)
	server.Raise(err)
	networkUser.SsoAuths = ssoAuths

	/**
	 * Get email/phone + password auths for the user
	 */
	userAuths, err := getUserAuths(userId, ctx)
	server.Raise(err)
	networkUser.UserAuths = userAuths

	networkUser.Verified = networkUserAddressVerified(networkUser.UserAuth, userAuths, ssoAuths)

	/**
	 * Get wallet auths for the user
	 */
	walletAuths, err := getWalletAuths(ctx, userId)
	server.Raise(err)
	networkUser.WalletAuths = walletAuths

	/**
	 * Get seedphrase auths for the user
	 */
	seedphraseAuths, err := getSeedphraseAuths(ctx, userId)
	server.Raise(err)
	networkUser.SeedphraseAuths = seedphraseAuths

	/**
	 * Build composite auth_types list
	 */
	for _, a := range userAuths {
		networkUser.AuthTypes = append(networkUser.AuthTypes, string(a.AuthType))
	}
	for _, a := range ssoAuths {
		networkUser.AuthTypes = append(networkUser.AuthTypes, string(a.AuthType))
	}
	// an account holds at most one wallet per chain, each listed once
	walletAuthTypes := map[AuthType]bool{}
	for _, a := range walletAuths {
		authType := walletAuthType(a.Blockchain)
		if !walletAuthTypes[authType] {
			walletAuthTypes[authType] = true
			networkUser.AuthTypes = append(networkUser.AuthTypes, authType)
		}
	}
	if len(seedphraseAuths) > 0 {
		networkUser.AuthTypes = append(networkUser.AuthTypes, "seedphrase")
	}

	return networkUser
}

// Whether the account proved the address: a code verified its password sign-in
// with the address, or an SSO provider verified the address for its sign-in.
// Another verified sign-in of the account says nothing about this one.
// network_user.verified is not read: a verification writes the sign-in's row
// alone.
func networkUserAddressVerified(userAuth *string, userAuths []NetworkUserUserAuth, ssoAuths []NetworkUserSsoAuth) bool {
	normalUserAuth, _ := NormalUserAuthV1(userAuth)
	if normalUserAuth == nil {
		return false
	}
	for _, a := range userAuths {
		if a.Verified && a.UserAuth == *normalUserAuth {
			return true
		}
	}
	for _, a := range ssoAuths {
		if a.UserAuth != nil && *a.UserAuth == *normalUserAuth {
			return true
		}
	}
	return false
}

/**
 * Add an authentication method to a network user
 * Allows user to add an email, phone, password, sso, or wallet authentication method
 */
type AddAuthMethod struct {
	UserAuth    *string         `json:"user_auth,omitempty"`
	AuthJwt     *string         `json:"auth_jwt,omitempty"`
	AuthJwtType *string         `json:"auth_jwt_type,omitempty"`
	Password    *string         `json:"password,omitempty"`
	WalletAuth  *WalletAuthArgs `json:"wallet_auth,omitempty"`
	// the random secret of the sign-in that AuthJwt comes from, the same with
	// every request that carries the token (sign_in_token_use.go). Optional.
	SignInSecret *string `json:"sign_in_secret,omitempty"`
}

type AddAuthMethodResult struct {
	Error *AddAuthMethodError `json:"error,omitempty"`
}

type AddAuthMethodError struct {
	// `WalletAuthErrorCodeSignatureMismatch` for a wallet signature that does
	// not verify for its address, `SignInErrorCodeExpired` for a sign-in token
	// past its use, `AddAuthErrorCodeSignInInUse` for a sign-in of another
	// account, "" for every other refusal. Added after `Message`; older
	// clients ignore it.
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// The sign-in belongs to another account. Neither account changes: the caller
// keeps its network with everything paid on it, and adds another sign-in.
const AddAuthErrorCodeSignInInUse = "sign_in_in_use"

type signInInUseError struct {
	message string
}

func (self *signInInUseError) Error() string {
	return self.message
}

// The account has the sign-in that the token added to it before.
var errSignInAddedBefore = errors.New("the sign-in was added before")

// signInTokenRefusedLink answers an add whose token was used up, or comes without
// its secret, as one whose token has expired.
func signInTokenRefusedLink(provider AuthType, err error) (*AddAuthMethodResult, error) {
	var refused *signInTokenRefusedError
	if !errors.As(err, &refused) {
		return nil, err
	}
	return &AddAuthMethodResult{
		Error: &AddAuthMethodError{
			Code:    SignInErrorCodeExpired,
			Message: signInAgainMessage(provider),
		},
	}, nil
}

// Whether the account has the sign-in that the token names.
func userHasSsoAuthInTx(ctx context.Context, tx server.PgTx, userId server.Id, parsedAuthJwt *AuthJwt) (has bool) {
	userAuth, _ := NormalUserAuth(parsedAuthJwt.UserAuth)
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1 FROM network_user_auth_sso
				WHERE user_id = $1 AND auth_type = $2 AND user_auth = $3
			)
		`,
		userId,
		parsedAuthJwt.AuthType,
		userAuth,
	).Scan(&has))
	return
}

func addAuthRefused(err error) *AddAuthMethodResult {
	refusal := &AddAuthMethodError{
		Message: PeelStatusPrefix(err.Error()),
	}
	var inUse *signInInUseError
	if errors.As(err, &inUse) {
		refusal.Code = AddAuthErrorCodeSignInInUse
	}
	return &AddAuthMethodResult{Error: refusal}
}

// Each add spends one of the account's daily adds (AccountActionAddAuth), and
// only an add that succeeds spends one. A budget already spent refuses first,
// before the add's checks, a token's parse or a wallet challenge's use, on a
// read without the budget's lock, which only ever refuses. The add itself then
// reads the budget again and records its attempt in its own transaction,
// under the budget's lock (addAuthWithinBudget), so the adds of an account run
// one after another and copies sent together never pass the budget: two
// copies used to read it before either recorded, and both passed a budget
// with room for one.
func AddAuth(
	authArgs AddAuthMethod,
	session *session.ClientSession,
) (result *AddAuthMethodResult, resultErr error) {
	if err := CheckAccountActionRateLimit(
		session.Ctx,
		session.ByJwt.UserId,
		AccountActionAddAuth,
		AccountActionAddAuthDailyLimit,
		AccountActionDailyWindow,
	); err != nil {
		return &AddAuthMethodResult{
			Error: &AddAuthMethodError{
				Message: err.Error(),
			},
		}, nil
	}

	if authArgs.UserAuth != nil && authArgs.Password != nil {
		/**
		 * user is adding an email/phone + password auth method
		 */

		// todo - check if userAuth is email or phone
		//
		if !passwordValid(*authArgs.Password) {
			return &AddAuthMethodResult{
				Error: &AddAuthMethodError{
					Message: fmt.Sprintf("Password must have at least %d characters", MinPasswordLength),
				},
			}, nil
		}

		// before anything is read: the refusal of an address another account
		// holds tells the caller it has an account (auth_address_lookup.go).
		// An address that does not parse names no account, and is refused
		// below.
		if userAuth, _ := NormalUserAuthV1(authArgs.UserAuth); userAuth != nil {
			if err := spendAddressLookup(session, session.ByJwt.UserId, *userAuth, verifyCodeLimitNow(session.Ctx), DefaultAddressLookupSettings()); err != nil {
				return &AddAuthMethodResult{
					Error: &AddAuthMethodError{
						Message: PeelStatusPrefix(err.Error()),
					},
				}, nil
			}
		}

		passwordSalt := createPasswordSalt()
		passwordHash := computePasswordHashV1([]byte(*authArgs.Password), passwordSalt)

		err := addAuthWithinBudget(session.Ctx, session.ByJwt.UserId, func(tx server.PgTx) error {
			return addUserAuthWithNoticeInTx(
				session.Ctx,
				tx,
				&AddUserAuthArgs{
					UserId:       session.ByJwt.UserId,
					UserAuth:     authArgs.UserAuth,
					PasswordHash: passwordHash,
					PasswordSalt: passwordSalt,
				},
			)
		})
		if err != nil {
			return addAuthRefused(err), nil
		}

		return &AddAuthMethodResult{}, nil
	} else if authArgs.AuthJwt != nil && authArgs.AuthJwtType != nil {
		// user is adding a social login auth method

		if message := ssoAuthOffMessage(AuthType(*authArgs.AuthJwtType)); message != "" {
			return &AddAuthMethodResult{Error: &AddAuthMethodError{Message: message}}, nil
		}

		parsedAuthJwt, err := ParseAuthJwt(*authArgs.AuthJwt, AuthType(*authArgs.AuthJwtType))

		if signInTokenExpired(err) {
			return &AddAuthMethodResult{
				Error: &AddAuthMethodError{
					Code:    SignInErrorCodeExpired,
					Message: appleSignInExpiredMessage,
				},
			}, nil
		}
		if err != nil {
			return &AddAuthMethodResult{
				Error: &AddAuthMethodError{
					// NOT peeled, unlike the other three branches: ParseAuthJwt
					// propagates errors from the third-party JWT parsers, so
					// this is the one message here the model did not construct.
					// Peeling it could truncate a provider string that merely
					// happens to begin with digits (an echoed "400 Bad
					// Request"), and there is no prefix to remove because
					// nothing on this path adds one.
					Message: fmt.Sprintf("Error parsing auth jwt: %s", err.Error()),
				},
			}, nil
		}

		if parsedAuthJwt == nil {
			return &AddAuthMethodResult{
				Error: &AddAuthMethodError{
					Message: fmt.Sprintf("Parsed auth jwt is nil for auth type %s", *authArgs.AuthJwtType),
				},
			}, nil
		}

		tokenUse := newSignInTokenUse(signInTokenUseLink, parsedAuthJwt, authArgs.SignInSecret, session.ByJwt.UserId.String())
		if err := presentSignInToken(session.Ctx, tokenUse); err != nil {
			return signInTokenRefusedLink(parsedAuthJwt.AuthType, err)
		}

		err = addAuthWithinBudget(session.Ctx, session.ByJwt.UserId, func(tx server.PgTx) error {
			if err := tokenUse.takeInTx(session.Ctx, tx); err != nil {
				return err
			}
			if tokenUse.result == signInTokenRepeated {
				// the token added a sign-in to this account before
				if userHasSsoAuthInTx(session.Ctx, tx, session.ByJwt.UserId, parsedAuthJwt) {
					return errSignInAddedBefore
				}
				// removed since: adding it takes a new token
				if err := tokenUse.refuseRepeated(); err != nil {
					return err
				}
			}
			err := addSsoAuthWithNoticeInTx(
				session.Ctx,
				tx,
				&AddSsoAuthArgs{
					ParsedAuthJwt: *parsedAuthJwt,
					AuthJwtType:   SsoAuthType(*authArgs.AuthJwtType),
					AuthJwt:       *authArgs.AuthJwt,
					UserId:        session.ByJwt.UserId,
					Notify:        true,
					// ParseAuthJwt verified the token and its email
					Proven: true,
				},
			)
			if err == nil {
				tokenUse.useInTx(session.Ctx, tx)
			}
			return err
		})
		if tokenUse.refused() {
			tokenUse.count()
			return signInTokenRefusedLink(parsedAuthJwt.AuthType, err)
		}
		if errors.Is(err, errSignInAddedBefore) {
			// the same request again, whose answer was lost: the same answer
			err = nil
		}
		if err != nil {
			return addAuthRefused(err), nil
		}
		tokenUse.count()

		return &AddAuthMethodResult{}, nil
	} else if authArgs.WalletAuth != nil {
		// user is adding a wallet auth method
		addWalletAuthArgs := &AddWalletAuthArgs{
			WalletAuth: authArgs.WalletAuth,
			UserId:     session.ByJwt.UserId,
			NetworkId:  session.ByJwt.NetworkId,
		}
		err := useAddWalletAuthChallenge(addWalletAuthArgs, session.Ctx)
		if err == nil {
			err = addAuthWithinBudget(session.Ctx, session.ByJwt.UserId, func(tx server.PgTx) error {
				return addWalletAuthWithNoticeInTx(session.Ctx, tx, addWalletAuthArgs)
			})
		}
		if errors.Is(err, errWalletSignatureMismatch) {
			// coded, so the apps can say the wallet signed with another account
			return &AddAuthMethodResult{
				Error: &AddAuthMethodError{
					Code:    WalletAuthErrorCodeSignatureMismatch,
					Message: walletAuthSignatureMismatchMessage,
				},
			}, nil
		}
		if err != nil {
			return addAuthRefused(err), nil
		}
		return &AddAuthMethodResult{}, nil
	}

	// A body that matches none of the three branches above.
	//
	// This used to `return nil, nil`. The router sees a nil error and marshals
	// the typed-nil result, so the caller got HTTP 200 with the body `null` --
	// indistinguishable from success to a status-checking client, and not the
	// AddAuthResult shape the spec describes. Reachable from an ordinary
	// request: {"user_auth":"a@b.com"} with no password, {"auth_jwt":"..."}
	// with no auth_jwt_type, or {}.
	return &AddAuthMethodResult{
		Error: &AddAuthMethodError{
			Message: "no auth method supplied",
		},
	}, nil
}

// Runs one add of a sign-in method (`add`, in the transaction it is given) in
// a read committed transaction that takes the lock of the user's add budget
// first, reads the budget after it, and records the add's attempt with it
// when the add succeeds. A refusal by the budget, or by the add, records
// nothing. The lock is the first this transaction takes, so a waiter for it
// holds no row another add or a removal needs. Its wait is bounded by the main
// pool's lock bound (server.PgLockTimeout, 2 s); a wait past it raises out of
// the add with nothing written.
func addAuthWithinBudget(ctx context.Context, userId server.Id, add func(tx server.PgTx) error) (addErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		addErr = nil
		now := server.NowUtc()
		if !lockAndReadAccountActionBudgetInTx(
			ctx,
			tx,
			userId,
			AccountActionAddAuth,
			AccountActionAddAuthDailyLimit,
			AccountActionDailyWindow,
			now,
		) {
			addErr = maxAccountActionAttemptsError(AccountActionAddAuth, AccountActionDailyWindow)
			return
		}
		addErr = add(tx)
		if addErr == nil {
			insertAccountActionAttemptInTx(ctx, tx, userId, AccountActionAddAuth, now)
		}
	}, server.TxReadCommitted)
	return
}

type AddUserAuthArgs struct {
	UserId   server.Id
	UserAuth *string
	// password string,
	PasswordHash []byte
	PasswordSalt []byte
	Verified     bool
}

// Adds an email or phone password sign-in to an account, owing the sign-in
// notice with it.
func addUserAuth(
	args *AddUserAuthArgs,
	ctx context.Context,
) (returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		returnErr = addUserAuthWithNoticeInTx(ctx, tx, args)
	})
	return
}

// addUserAuth in the caller's transaction (AddAuth's, addAuthWithinBudget).
func addUserAuthWithNoticeInTx(
	ctx context.Context,
	tx server.PgTx,
	args *AddUserAuthArgs,
) error {
	watch := watchSignInMethodsInTx(ctx, tx, args.UserId)
	err := addUserAuthInTx(tx, args, ctx)
	if err == nil {
		userAuth, userAuthType := NormalUserAuthV1(args.UserAuth)
		method := SecuritySignInMethodEmail
		if userAuthType == UserAuthTypePhone {
			method = SecuritySignInMethodPhone
		}
		watch.noticeInTx(ctx, tx, newSecuritySignInChange(ctx, SecuritySignInAdded, method, maskUserAuth(*userAuth)))
	}
	return err
}

// Adds an email or phone password auth to the user in the caller's
// transaction. Returns a refusal (no user auth, another user holds it, or the
// user has one of its type), and raises a failed statement.
func addUserAuthInTx(
	tx server.PgTx,
	args *AddUserAuthArgs,
	ctx context.Context,
) (returnErr error) {
	userAuth, userAuthType := NormalUserAuthV1(args.UserAuth)

	if userAuth == nil {
		returnErr = fmt.Errorf("user_auth is required")
		return
	}

	// TODO - if they have authed through SSO, mark them as verified

	/**
	 * Check if this user_auth is already associated with a different user.
	 * An unverified hold older than UnverifiedUserAuthClaimTimeout yields to
	 * this one and is released (auth_user_auth_claim.go). The row is added
	 * unverified unless the caller says otherwise: an email or phone added to
	 * an account is pending, and grants nothing, until a code sent to it
	 * verifies it (AuthVerify).
	 */
	err := claimUserAuthInTx(
		ctx,
		tx,
		*userAuth,
		args.UserId,
		false,
	)
	if err != nil {
		returnErr = err
		return
	}

	/**
	 * Check if this type of userauth already exists for the user
	 */
	// A failed query raises, through WithPgResult, which ends the transaction
	// at once with its own error. It used to be returned, and the caller's
	// callback went on to a commit that postgres rolled back.
	result, queryErr := tx.Query(
		ctx,
		`
		SELECT
			auth_type
		FROM network_user_auth_password
		WHERE user_id = $1 AND auth_type = $2
	`,
		args.UserId,
		userAuthType,
	)

	exists := false

	server.WithPgResult(result, queryErr, func() {
		if result.Next() {
			exists = true
		}
	})

	if exists {
		err := fmt.Errorf("User exists with auth type %s", userAuthType)
		returnErr = err
		return
	}

	/**
	 * No record exists with this auth type, create a new one
	 */

	_, dbErr := tx.Exec(
		ctx,
		`
			INSERT INTO network_user_auth_password
			(user_id, user_auth, auth_type, password_salt, password_hash, verified)
			VALUES ($1, $2, $3, $4, $5, $6)
		`,
		args.UserId,
		userAuth,
		userAuthType,
		args.PasswordSalt,
		args.PasswordHash,
		args.Verified,
	)
	server.Raise(dbErr)
	lockSignInUserInTx(ctx, tx, args.UserId)

	return
}

func getUserAuths(
	userId server.Id,
	ctx context.Context,
) ([]NetworkUserUserAuth, error) {

	var userAuths []NetworkUserUserAuth

	server.Tx(ctx, func(tx server.PgTx) {

		result, err := tx.Query(
			ctx,
			`
			SELECT
				user_auth,
				auth_type,
				verified,
				password_hash,
				password_salt
			FROM network_user_auth_password
			WHERE user_id = $1
		`,
			userId,
		)
		if err != nil {
			server.Raise(err)
		}

		server.WithPgResult(result, err, func() {
			for result.Next() {
				userAuth := NetworkUserUserAuth{}
				server.Raise(result.Scan(
					&userAuth.UserAuth,
					&userAuth.AuthType,
					&userAuth.Verified,
					&userAuth.PasswordHash,
					&userAuth.PasswordSalt,
				))
				userAuths = append(userAuths, userAuth)
			}
		})

	})

	return userAuths, nil

}

/**
 * Allow different SSO auth methods
 */

type AddSsoAuthArgs struct {
	ParsedAuthJwt AuthJwt `json:"auth_jwt"`
	// the token as presented; the row keeps its stored form (storedSsoAuthJwt)
	AuthJwt     string      `json:"auth_jwt_str"`
	AuthJwtType SsoAuthType `json:"auth_jwt_type"`
	UserId      server.Id   `json:"user_id"`
	// owe the sign-in notice when the sign-in is added: true when an account
	// gains a sign-in method (AddAuth, a sign-in that links the provider), false
	// for an account's creation, a migration, or a legacy Apple account's
	// backfill, which add no way in that the account did not already have
	Notify bool `json:"-"`
	// the provider verified this token's email just now (ParseAuthJwt). An
	// unverified email or phone that another account holds yields to it and is
	// released (claimUserAuthInTx). A migration's stored token is no proof.
	Proven bool `json:"-"`
}

func addSsoAuth(
	args *AddSsoAuthArgs,
	ctx context.Context,
) (returnErr error) {

	server.Tx(ctx, func(tx server.PgTx) {
		returnErr = addSsoAuthWithNoticeInTx(ctx, tx, args)
	})

	return returnErr

}

// addSsoAuth in the caller's transaction (AddAuth's, addAuthWithinBudget),
// owing the sign-in notice when args.Notify.
func addSsoAuthWithNoticeInTx(
	ctx context.Context,
	tx server.PgTx,
	args *AddSsoAuthArgs,
) error {
	var watch *signInMethodWatch
	if args.Notify {
		watch = watchSignInMethodsInTx(ctx, tx, args.UserId)
	}

	err := addSsoAuthInTx(tx, ctx, args)

	if err == nil && watch != nil {
		method := SecuritySignInMethodGoogle
		switch args.ParsedAuthJwt.AuthType {
		case AuthTypeApple:
			method = SecuritySignInMethodApple
		case AuthTypeMicrosoft:
			method = SecuritySignInMethodMicrosoft
		case AuthTypeX:
			method = SecuritySignInMethodX
		}
		watch.noticeInTx(ctx, tx, newSecuritySignInChange(ctx, SecuritySignInAdded, method, maskUserAuth(args.ParsedAuthJwt.UserAuth)))
	}
	return err
}

func addSsoAuthInTx(
	tx server.PgTx,
	ctx context.Context,
	args *AddSsoAuthArgs,
) (returnErr error) {

	parsedAuthJwt := args.ParsedAuthJwt

	normalJwtUserAuth, _ := NormalUserAuth(parsedAuthJwt.UserAuth)

	/**
	 * Check user auth isn't already associated with a different user. A
	 * verified token proves its email, so an unverified hold of another
	 * account yields to it at once and is released (claimUserAuthInTx).
	 */
	// rows are stored under the normalized user auth, so the conflict check
	// must use it too
	err := claimUserAuthInTx(
		ctx,
		tx,
		normalJwtUserAuth,
		args.UserId,
		args.Proven,
	)
	if err != nil {
		returnErr = err
		return
	}

	// A failed insert raises, so it never reads as the refusal below. Another
	// user's concurrent link of the same identity commits after this
	// transaction's snapshot and meets the insert on UNIQUE (user_auth,
	// auth_type); the rerun's availability check then refuses it.
	// the row keeps the verified token's subject, which later sign-ins with
	// this provider and email must present (handleLoginParsedAuthJwtWithStore)
	result := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_user_auth_sso
			(user_id, auth_type, user_auth, auth_jwt, provider_sub)
			VALUES ($1, $2, $3, $4, NULLIF($5, ''))
			ON CONFLICT (user_id, auth_type) DO NOTHING;
		`,
		args.UserId,
		parsedAuthJwt.AuthType,
		normalJwtUserAuth,
		storedSsoAuthJwt(args.AuthJwt, parsedAuthJwt),
		ssoProviderSub(parsedAuthJwt.Subject),
	))

	if result.RowsAffected() <= 0 {
		// If no rows were affected, it means the user_id and auth_type already exist
		returnErr = fmt.Errorf("SSO auth for user_id %s and auth_type %s already exists", args.UserId, parsedAuthJwt.AuthType)
		return
	}

	lockSignInUserInTx(ctx, tx, args.UserId)

	return nil

}

/**
 * Get all SSO auths for a user by user ID
 */
func getSsoAuths(
	ctx context.Context,
	userId server.Id,
) ([]NetworkUserSsoAuth, error) {

	var ssoAuths []NetworkUserSsoAuth

	server.Tx(ctx, func(tx server.PgTx) {

		result, err := tx.Query(
			ctx,
			`
			SELECT
				user_id,
				auth_type,
				user_auth
			FROM network_user_auth_sso
			WHERE user_id = $1
		`,
			userId,
		)
		if err != nil {
			server.Raise(err)
		}

		server.WithPgResult(result, err, func() {
			for result.Next() {
				ssoAuth := NetworkUserSsoAuth{}
				server.Raise(result.Scan(
					&ssoAuth.UserId,
					&ssoAuth.AuthType,
					&ssoAuth.UserAuth,
				))
				ssoAuths = append(ssoAuths, ssoAuth)
			}
		})

	})

	return ssoAuths, nil
}

/**
 * Get SSO auths by user auth
 */
func getSsoAuthsByUserAuth(
	ctx context.Context,
	userAuth string,
) ([]NetworkUserSsoAuth, error) {

	var ssoAuths []NetworkUserSsoAuth

	server.Tx(ctx, func(tx server.PgTx) {

		result, err := tx.Query(
			ctx,
			`
				SELECT
					user_id,
					auth_type,
					user_auth,
					provider_sub
				FROM network_user_auth_sso
				WHERE user_auth = $1
			`,
			userAuth,
		)
		if err != nil {
			server.Raise(err)
		}

		server.WithPgResult(result, err, func() {
			for result.Next() {
				ssoAuth := NetworkUserSsoAuth{}
				server.Raise(result.Scan(
					&ssoAuth.UserId,
					&ssoAuth.AuthType,
					&ssoAuth.UserAuth,
					&ssoAuth.ProviderSub,
				))
				ssoAuths = append(ssoAuths, ssoAuth)
			}
		})

	})

	return ssoAuths, nil
}

/**
 * One wallet auth per chain per user: at most one Solana and one Bittensor
 * wallet (see addWalletAuthInTx)
 */
type AddWalletAuthArgs struct {
	UserId     server.Id       `json:"user_id"`
	WalletAuth *WalletAuthArgs `json:"wallet_auth"`
	// the signed-in network the wallet is added to, which its challenge must
	// have been issued to (WalletAuthChallengePurposeAddSignIn); from the
	// caller's session, never from a request body
	NetworkId server.Id `json:"-"`
}

func addWalletAuth(
	addWalletAuth *AddWalletAuthArgs,
	ctx context.Context,
) (err error) {
	if err = useAddWalletAuthChallenge(addWalletAuth, ctx); err != nil {
		return err
	}
	server.Tx(ctx, func(tx server.PgTx) {
		err = addWalletAuthWithNoticeInTx(ctx, tx, addWalletAuth)
	})
	return err
}

// Checks the signature of a wallet add and spends its challenge, in a
// transaction of its own, before the add (addWalletAuthWithNoticeInTx).
func useAddWalletAuthChallenge(
	addWalletAuth *AddWalletAuthArgs,
	ctx context.Context,
) error {
	if err := validateWalletAuth(addWalletAuth.WalletAuth); err != nil {
		return err
	}
	// Adding a wallet is proof of key possession: the signed message must be
	// the exact text of a single-use challenge issued by
	// POST /auth/wallet-challenge for adding a sign-in (purpose "add") to this
	// network, unexpired and unused. A sign-in challenge, which anyone can ask
	// for their own wallet, another network's, or a signature over any other
	// text is refused, so neither a wallet signed for someone else nor a
	// captured signature can be added to this account.
	walletAuth := addWalletAuth.WalletAuth
	useResult, useErr := UseWalletAuthChallenge(&UseWalletAuthChallengeArgs{
		Blockchain:      walletAuth.Blockchain,
		PublicKey:       walletAuth.PublicKey,
		Message:         walletAuth.Message,
		Signature:       walletAuth.Signature,
		DoublePublicKey: walletAuth.DoublePublicKey,
		DoubleSignature: walletAuth.DoubleSignature,
		Purpose:         WalletAuthChallengePurposeAddSignIn,
		NetworkId:       &addWalletAuth.NetworkId,
	}, ctx)
	if useErr != nil {
		return useErr
	}
	if useResult.SignatureMismatch {
		// validateWalletAuth already refuses this signature; kept so the code
		// survives if that check ever goes
		return errWalletSignatureMismatch
	}
	if !useResult.Valid {
		if useResult.NotIssuedForThisUse {
			// an app from before add challenges asks for a sign-in challenge
			return errors.New("403 " + walletAuthAddChallengeNotIssuedMessage)
		}
		if useResult.Error != nil {
			return errors.New(useResult.Error.Message)
		}
		return errors.New("401 invalid wallet challenge")
	}
	return nil
}

// the refusal of a wallet add whose challenge was not issued to this network
// for adding a sign-in: a sign-in challenge, a payout wallet challenge or
// another network's
const walletAuthAddChallengeNotIssuedMessage = "This wallet challenge was not issued to this account for adding a sign-in. Update the app to add a wallet sign-in."

// Adds a wallet whose challenge was spent (useAddWalletAuthChallenge) in the
// caller's transaction (addWalletAuth's, or AddAuth's addAuthWithinBudget),
// owing the sign-in notice when it binds the wallet.
func addWalletAuthWithNoticeInTx(
	ctx context.Context,
	tx server.PgTx,
	addWalletAuth *AddWalletAuthArgs,
) error {
	walletAuth := addWalletAuth.WalletAuth
	watch := watchSignInMethodsInTx(ctx, tx, addWalletAuth.UserId)
	added, err := addWalletAuthInTxAdded(tx, addWalletAuth, ctx)
	// re-adding a bound wallet changes nothing and owes nothing
	if err == nil && added {
		watch.noticeInTx(ctx, tx, newSecuritySignInChange(
			ctx,
			SecuritySignInAdded,
			securityWalletSignInMethod(walletAuth.Blockchain),
			MaskWalletAddress(walletAuth.PublicKey),
		))
	}
	return err
}

func validateWalletAuth(walletAuth *WalletAuthArgs) error {
	if walletAuth == nil {
		return errors.New("400 wallet auth is required")
	}
	if walletAuth.Signature == "" || walletAuth.Message == "" {
		return errors.New("400 wallet signature and message are required")
	}
	if walletAuth.Blockchain == "" {
		walletAuth.Blockchain = SOL.String()
	}
	parsedBlockchain, err := ParseBlockchain(walletAuth.Blockchain)
	if err != nil {
		return errors.New("400 " + err.Error())
	}
	if parsedBlockchain != SOL && parsedBlockchain != TAO {
		return errors.New("400 wallet auth only supports solana and bittensor")
	}
	walletAuth.Blockchain = parsedBlockchain.String()
	// Validate the address before verifying, the way CreateWalletAuthChallenge
	// and UseWalletAuthChallenge do. Without it a malformed address surfaces
	// from the chain verifier as a signature problem, which points an
	// integrator at the wrong half of the request.
	validAddress := false
	switch parsedBlockchain {
	case SOL:
		_, addrErr := solana.PublicKeyFromBase58(walletAuth.PublicKey)
		validAddress = addrErr == nil
	case TAO:
		validAddress = IsValidBittensorAddress(walletAuth.PublicKey)
	}
	if !validAddress {
		return errors.New("400 invalid wallet address")
	}
	isValid, err := VerifySignature(
		walletAuth.Blockchain,
		walletAuth.PublicKey,
		walletAuth.Message,
		walletAuth.Signature,
	)
	if err != nil {
		// A verifier error is always client input (an undecodable signature,
		// or a key the curve rejects), never a server fault. Returning it
		// verbatim reaches the router as an unprefixed error and becomes a
		// 500 carrying the raw text; answer in the same shape as a signature
		// that decoded and simply did not verify.
		glog.Infof(
			"Wallet signature verification failed: blockchain=%s err=%s",
			walletAuth.Blockchain,
			err.Error(),
		)
		if errors.Is(err, ErrWalletSignatureEncoding) {
			return errors.New("400 invalid signature encoding")
		}
		return errors.New("401 invalid signature")
	}
	if !isValid {
		// decoded cleanly but not this address over this message
		return errWalletSignatureMismatch
	}
	// a double key is kept with the wallet's row only once its signature
	// verified here (addWalletAuthInTxAdded)
	_, err = verifyWalletDoubleSignature(
		walletAuth.PublicKey,
		walletAuth.Message,
		walletAuth.DoublePublicKey,
		walletAuth.DoubleSignature,
	)
	return err
}

func walletAuthType(blockchain string) AuthType {
	parsedBlockchain, err := ParseBlockchain(blockchain)
	if err == nil && parsedBlockchain == TAO {
		return AuthTypeBittensor
	}
	return AuthTypeSolana
}

func addWalletAuthInTx(
	tx server.PgTx,
	addWalletAuth *AddWalletAuthArgs,
	ctx context.Context,
) (err error) {
	_, err = addWalletAuthInTxAdded(tx, addWalletAuth, ctx)
	return
}

// addWalletAuthInTx, which also returns whether it added the wallet: false for
// a refusal, and for a wallet the user has bound already.
func addWalletAuthInTxAdded(
	tx server.PgTx,
	addWalletAuth *AddWalletAuthArgs,
	ctx context.Context,
) (added bool, err error) {
	walletAuth := addWalletAuth.WalletAuth

	// Check for an existing binding of this wallet to a different user
	// before attempting the INSERT below, mirroring the claimUserAuthInTx
	// pre-check addUserAuthInTx does for email/phone auth. A unique violation
	// from the INSERT or the mirror
	// update aborts this transaction and is no answer for the client, so
	// every conflict that is already committed is refused here, at once.
	// Only a concurrent link of the same wallet, committed after this
	// transaction's snapshot, can still meet a unique index; the statement
	// raises, and server.Tx's rerun sees that link in these checks.
	//
	// The wallet half of this deliberately does NOT filter on blockchain.
	// UNIQUE (wallet_address, blockchain) is byte exact, so a row holding a
	// non-canonical label -- the legacy lowercase 'solana' that
	// MigrateNetworkUserChildAuths writes -- is invisible both to the
	// constraint and to a `blockchain = 'SOL'` pre-check, which let the same
	// wallet bind to a second account. A single address string belongs to one
	// chain in practice (a 32 byte base58 Solana key and a 35/36 byte ss58
	// Bittensor address cannot collide), so any row for this address that
	// belongs to another user is a conflict regardless of its label.
	//
	// The user half enforces one wallet per chain per account: at most one
	// Solana and one Bittensor wallet, both usable for sign-in. The chain is
	// classified in Go through walletAuthType, never by comparing labels, for
	// the same reason as above: a legacy 'solana' row and a canonical 'SOL'
	// add are the same chain, and the table's PRIMARY KEY (user_id,
	// blockchain) is byte exact, so it is only a backstop for a concurrent
	// add of the same canonical label. A different wallet of the same chain
	// is refused rather than replacing the bound one, which may be the only
	// credential that could still sign the user in.
	//
	// Note the interaction with RemoveAuth, which refuses to remove the last
	// remaining auth method: a wallet-only account (created through wallet
	// network-create, no email or password) can no longer swap wallets in one
	// call, and must add a second sign-in method first. That is deliberate.
	// The alternative -- permitting the replacement precisely when the wallet
	// is the sole credential -- keeps the silent overwrite in the one case
	// where getting it wrong loses the account permanently, so the error says
	// what to do instead.
	addChain := walletAuthType(walletAuth.Blockchain)
	var conflictUserId *server.Id
	alreadyBound := false
	sameChainBound := false
	result, queryErr := tx.Query(
		ctx,
		`
				SELECT user_id, wallet_address, blockchain FROM network_user_auth_wallet
				WHERE wallet_address = $1 OR user_id = $2
			`,
		walletAuth.PublicKey,
		addWalletAuth.UserId,
	)
	server.WithPgResult(result, queryErr, func() {
		for result.Next() {
			var rowUserId *server.Id
			var rowWalletAddress *string
			var rowBlockchain string
			server.Raise(result.Scan(&rowUserId, &rowWalletAddress, &rowBlockchain))
			if rowUserId != nil && *rowUserId == addWalletAuth.UserId {
				if rowWalletAddress != nil && *rowWalletAddress == walletAuth.PublicKey {
					alreadyBound = true
				} else if walletAuthType(rowBlockchain) == addChain {
					sameChainBound = true
				}
				continue
			}
			if rowWalletAddress != nil && *rowWalletAddress == walletAuth.PublicKey {
				conflictUserId = rowUserId
			}
		}
	})
	if conflictUserId != nil {
		err = &signInInUseError{message: "409 This wallet is already linked to another account."}
		return
	}
	if !alreadyBound && sameChainBound {
		err = fmt.Errorf(
			"409 A different wallet is already linked to this account. Remove that %s wallet first; if it is your only sign-in method, add an email, phone, or generate a seedphrase before removing it.",
			walletChainName(addChain),
		)
		return
	}

	// network_user.wallet_address has a global (not per-user) unique index
	// too, and a legacy account can hold the wallet there alone: its
	// network_user.wallet_address was set before network_user_auth_wallet
	// existed and was never cleared. That is the same refusal; without it the
	// mirror update below fails on the index and the client gets no answer.
	var legacyHolder bool
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1 FROM network_user
				WHERE wallet_address = $1 AND user_id <> $2
			)
		`,
		walletAuth.PublicKey,
		addWalletAuth.UserId,
	).Scan(&legacyHolder))
	if legacyHolder {
		err = &signInInUseError{message: "409 This wallet is already linked to another account."}
		return
	}

	// Re-adding a bound wallet is a no-op. The address check above, not a
	// constraint, is what keeps it one: a legacy 'solana' row re-added as
	// 'SOL' matches neither unique key, and an INSERT would give the account
	// two rows for one wallet.
	if !alreadyBound {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_user_auth_wallet
				(user_id, wallet_address, blockchain)
				VALUES ($1, $2, $3)
			`,
			addWalletAuth.UserId,
			walletAuth.PublicKey,
			walletAuth.Blockchain,
		))
		if walletAuth.DoublePublicKey != "" {
			doublePublicKey, decodeErr := base64.StdEncoding.DecodeString(walletAuth.DoublePublicKey)
			server.Raise(decodeErr)
			setWalletDoubleKeyInTx(ctx, tx, addWalletAuth.UserId, walletAuth.PublicKey, doublePublicKey)
		}
		added = true
	}

	// Mirror onto network_user's top-level wallet columns. They hold one
	// wallet, and a bound wallet keeps them: they take this wallet only while
	// they name none of this user's wallets -- empty, or a stale legacy value
	// with no row here (this wallet's row, inserted above, counts) -- so
	// adding the second chain's wallet leaves them alone, and a stale value
	// is released from the global unique index as it was before. RemoveAuth
	// points them at the remaining wallet when it removes the one they name.
	//
	// The row is written even when the columns keep their value: RemoveAuth
	// locks it FOR UPDATE before it reads the wallets, and only a write makes
	// a concurrent removal and this add take turns on it. A removal that
	// waited for this write reads this wallet (it reads committed rows); this
	// write, when it waits for a removal, sets the columns from what the
	// removal left (a repeatable read add fails to serialize and reruns).
	// Without it a removal could read the wallets without this one and clear
	// the columns while this wallet is bound.
	server.RaisePgResult(tx.Exec(
		ctx,
		`UPDATE network_user
			 SET
				wallet_address = CASE WHEN NOT EXISTS (
					SELECT 1 FROM network_user_auth_wallet w
					WHERE w.user_id = $1 AND w.wallet_address = network_user.wallet_address
				) THEN $2 ELSE wallet_address END,
				wallet_blockchain = CASE WHEN NOT EXISTS (
					SELECT 1 FROM network_user_auth_wallet w
					WHERE w.user_id = $1 AND w.wallet_address = network_user.wallet_address
				) THEN $3 ELSE wallet_blockchain END
			 WHERE user_id = $1`,
		addWalletAuth.UserId,
		walletAuth.PublicKey,
		walletAuth.Blockchain,
	))
	return added, nil
}

// walletChainName names a wallet auth type's chain for a person to read.
func walletChainName(authType AuthType) string {
	if authType == AuthTypeBittensor {
		return "Bittensor"
	}
	return "Solana"
}

func getWalletAuths(
	ctx context.Context,
	userId server.Id,
) ([]NetworkUserWalletAuth, error) {

	var walletAuths []NetworkUserWalletAuth

	server.Tx(ctx, func(tx server.PgTx) {

		result, err := tx.Query(
			ctx,
			`
			SELECT
				wallet_address,
				blockchain
			FROM network_user_auth_wallet
			WHERE user_id = $1
			ORDER BY create_time, wallet_address
		`,
			userId,
		)
		if err != nil {
			server.Raise(err)
		}

		server.WithPgResult(result, err, func() {
			for result.Next() {
				walletAuth := NetworkUserWalletAuth{}
				server.Raise(result.Scan(
					&walletAuth.WalletAddress,
					&walletAuth.Blockchain,
				))
				walletAuths = append(walletAuths, walletAuth)
			}
		})

	})

	return walletAuths, nil
}

func getSeedphraseAuths(
	ctx context.Context,
	userId server.Id,
) ([]NetworkUserSeedphraseAuth, error) {

	var seedphraseAuths []NetworkUserSeedphraseAuth

	server.Tx(ctx, func(tx server.PgTx) {

		result, err := tx.Query(
			ctx,
			`
			SELECT
				create_time
			FROM network_user_auth_seedphrase
			WHERE user_id = $1
		`,
			userId,
		)
		if err != nil {
			server.Raise(err)
		}

		server.WithPgResult(result, err, func() {
			for result.Next() {
				sa := NetworkUserSeedphraseAuth{}
				server.Raise(result.Scan(
					&sa.CreateTime,
				))
				seedphraseAuths = append(seedphraseAuths, sa)
			}
		})

	})

	return seedphraseAuths, nil
}

func getWalletAuthsByAddress(
	ctx context.Context,
	walletAddress string,
) ([]NetworkUserWalletAuth, error) {

	var walletAuths []NetworkUserWalletAuth

	doublePublicKeyColumn := "NULL::bytea"
	if server.SidecarWalletDoubleKeyLinked() {
		doublePublicKeyColumn = "double_public_key"
	}

	server.Tx(ctx, func(tx server.PgTx) {

		result, err := tx.Query(
			ctx,
			`
				SELECT
					user_id,
					wallet_address,
					blockchain,
					`+doublePublicKeyColumn+`
				FROM network_user_auth_wallet
				WHERE wallet_address = $1
				ORDER BY create_time, user_id
			`,
			walletAddress,
		)
		if err != nil {
			server.Raise(err)
		}

		server.WithPgResult(result, err, func() {
			for result.Next() {
				walletAuth := NetworkUserWalletAuth{}
				server.Raise(result.Scan(
					&walletAuth.UserId,
					&walletAuth.WalletAddress,
					&walletAuth.Blockchain,
					&walletAuth.DoublePublicKey,
				))
				walletAuths = append(walletAuths, walletAuth)
			}
		})

	})

	return walletAuths, nil
}

// filterWalletAuthsByBlockchain keeps the bindings whose stored blockchain
// resolves to the same chain as the presented one. Both sides go through
// ParseBlockchain rather than a string compare, so a column value written
// before canonicalization ('solana') resolves the same account as the
// canonical 'SOL' a client presents -- a byte-exact or even case-insensitive
// compare would stop resolving those accounts and silently present them as a
// new signup. A row whose value does not parse at all is dropped rather than
// matched by accident.
func filterWalletAuthsByBlockchain(
	walletAuths []NetworkUserWalletAuth,
	blockchain string,
) []NetworkUserWalletAuth {
	if strings.TrimSpace(blockchain) == "" {
		blockchain = SOL.String()
	}
	presented, err := ParseBlockchain(blockchain)
	if err != nil {
		return nil
	}
	matched := []NetworkUserWalletAuth{}
	for _, walletAuth := range walletAuths {
		stored, err := ParseBlockchain(walletAuth.Blockchain)
		if err == nil && stored == presented {
			matched = append(matched, walletAuth)
		}
	}
	return matched
}

func FindNetworkIdByWalletAddress(ctx context.Context, walletAddress string) (networkId *server.Id, err error) {

	server.Tx(ctx, func(tx server.PgTx) {

		result, execErr := tx.Query(
			ctx,
			`
			SELECT network.network_id
			FROM network
			WHERE EXISTS (
			  SELECT 1 FROM network_user_auth_wallet
			  WHERE network_user_auth_wallet.user_id = network.admin_user_id AND network_user_auth_wallet.wallet_address = $1
			)
			`,
			walletAddress,
		)
		if execErr != nil {
			err = execErr
		}

		server.WithPgResult(result, err, func() {
			for result.Next() {
				server.Raise(result.Scan(
					&networkId,
				))
			}
		})
	})

	return
}

// migratedWalletBlockchain canonicalises a legacy network_user.wallet_blockchain
// for the network_user_auth_wallet row the migration writes.
//
// Both migrations passed SOL unconditionally while the value was sitting in the
// row they had already read (NetworkUserToMigrate.Blockchain, scanned from
// nu.wallet_blockchain). A legacy TAO account migrated that way gets a row
// labelled 'SOL': filterWalletAuthsByBlockchain then drops it for a TAO caller,
// so the account is unreachable by its own wallet and GET /network/user reports
// auth_types:["solana"].
//
// The uniqueness checks and filterWalletAuthsByBlockchain compare this column
// byte-exactly, so the label must be the canonical one ParseBlockchain produces,
// not the raw legacy text. SOL stays the fallback for a NULL or unparseable
// value -- what the column held before wallet_blockchain existed.
func migratedWalletBlockchain(blockchain *string) string {
	if blockchain != nil {
		if parsed, err := ParseBlockchain(*blockchain); err == nil {
			return parsed.String()
		}
	}
	return SOL.String()
}

/**
 * Migrating network_user to the new model
 * This is a temporary structure to hold the data
 */
type NetworkUserToMigrate struct {
	UserId        server.Id `json:"user_id"`
	UserAuth      *string   `json:"user_auth,omitempty"`
	Verified      bool      `json:"verified"`
	AuthType      *string   `json:"auth_type"`
	PasswordHash  *[]byte   `json:"-"`
	PasswordSalt  *[]byte   `json:"-"`
	AuthJwt       *string   `json:"auth_jwt"`
	WalletAddress *string   `json:"wallet_address,omitempty"`
	Blockchain    *string   `json:"wallet_blockchain"`
}

/**
 * Remove this once migration is complete
 */

func MigrateNetworkUserChildAuthsOriginal(
	ctx context.Context,
) {

	server.Db(ctx, func(conn server.PgConn) {

		server.Tx(ctx, func(tx server.PgTx) {
			result, err := conn.Query(
				ctx,
				`
				SELECT
					user_id,
					user_auth,
					verified,
					auth_type,
					password_hash,
					password_salt,
					auth_jwt,
					wallet_address,
					blockchain
				FROM network_user
				`,
			)

			var networkUsers []NetworkUserToMigrate

			// a failed query or scan raises, which ends the migration with its
			// cause
			server.WithPgResult(result, err, func() {
				for result.Next() {

					networkUser := NetworkUserToMigrate{}

					server.Raise(result.Scan(
						&networkUser.UserId,
						&networkUser.UserAuth,
						&networkUser.Verified,
						&networkUser.AuthType,
						&networkUser.PasswordHash,
						&networkUser.PasswordSalt,
						&networkUser.AuthJwt,
						&networkUser.WalletAddress,
						&networkUser.Blockchain,
					))

					networkUsers = append(networkUsers, networkUser)
				}
			})

			for _, networkUser := range networkUsers {

				if networkUser.UserAuth != nil && networkUser.PasswordHash != nil && networkUser.PasswordSalt != nil {

					/**
					 * Email or phone + password auth
					 */

					err := addUserAuthInTx(
						tx,
						&AddUserAuthArgs{
							UserId:       networkUser.UserId,
							UserAuth:     networkUser.UserAuth,
							PasswordHash: *networkUser.PasswordHash,
							PasswordSalt: *networkUser.PasswordSalt,
							Verified:     networkUser.Verified,
						},
						ctx,
					)

					if err != nil {
						glog.Errorf("Error adding user auth for user %s: %v", networkUser.UserId, err)
					} else {
						glog.Infof("Added user auth for user %s", networkUser.UserId)
					}
				}

				if networkUser.AuthJwt != nil && networkUser.AuthType != nil {

					/**
					 * Google or Apple SSO auth
					 */
					authJwt, err := ParseAuthJwtUnverified(*networkUser.AuthJwt, AuthType(*networkUser.AuthType))
					if err != nil {
						glog.Errorf("Error parsing auth jwt for user %s: %v", networkUser.UserId, err)
						continue
					}

					err = addSsoAuth(
						&AddSsoAuthArgs{
							ParsedAuthJwt: *authJwt,
							AuthJwt:       *networkUser.AuthJwt,
							AuthJwtType:   SsoAuthType(*networkUser.AuthType),
							UserId:        networkUser.UserId,
						},
						ctx,
					)

					if err != nil {
						glog.Errorf("Error adding SSO auth for user %s: %v", networkUser.UserId, err)
					} else {
						// the auth type, never the token: the stored sign-in
						// token must not reach the logs
						glog.Infof("Added SSO auth for user %s: %s", networkUser.UserId, *networkUser.AuthType)
					}

				}

				if networkUser.WalletAddress != nil {

					/**
					 * Wallet auth
					 */

					// a failed insert aborts the migration's transaction, so it
					// raises rather than go on to commit a rollback
					server.RaisePgResult(tx.Exec(
						ctx,
						`
							INSERT INTO network_user_auth_wallet
							(user_id, wallet_address, blockchain)
							VALUES ($1, $2, $3)
						`,
						networkUser.UserId,
						networkUser.WalletAddress,
						// the blockchain column, not the auth type: writing
						// AuthTypeSolana ("solana") here produced rows that the
						// byte-exact 'SOL' uniqueness checks could not see
						migratedWalletBlockchain(networkUser.Blockchain),
					))
					glog.Infof("Added wallet auth for user %s: %s", networkUser.UserId, *networkUser.WalletAddress)

				}

			}

		})

	})
}

/**
 * Remove this once migration is complete
 */

func MigrateNetworkUserChildAuths(
	ctx context.Context,
) {
	server.Tx(ctx, func(tx server.PgTx) {
		result, err := tx.Query(
			ctx,
			`
			SELECT
			    nu.user_id,
			    nu.user_auth,
			    nu.verified,
			    nu.auth_type,
			    nu.password_hash,
			    nu.password_salt,
			    nu.auth_jwt,
			    nu.wallet_address,
			    nu.wallet_blockchain
			FROM
			    network_user nu
			LEFT JOIN
			    network_user_auth_sso sso ON nu.user_id = sso.user_id
			LEFT JOIN
			    network_user_auth_password pass ON nu.user_id = pass.user_id
			LEFT JOIN
			    network_user_auth_wallet wallet ON nu.user_id = wallet.user_id
			WHERE
			    sso.user_id IS NULL
			    AND pass.user_id IS NULL
			    AND wallet.user_id IS NULL
				AND nu.auth_type != 'guest';
			`,
		)

		var networkUsers []NetworkUserToMigrate
		userCount := 0

		// a failed query or scan raises, which ends the migration with its
		// cause
		server.WithPgResult(result, err, func() {
			for result.Next() {

				networkUser := NetworkUserToMigrate{}

				server.Raise(result.Scan(
					&networkUser.UserId,
					&networkUser.UserAuth,
					&networkUser.Verified,
					&networkUser.AuthType,
					&networkUser.PasswordHash,
					&networkUser.PasswordSalt,
					&networkUser.AuthJwt,
					&networkUser.WalletAddress,
					&networkUser.Blockchain,
				))

				networkUsers = append(networkUsers, networkUser)
				userCount += 1
			}
		})

		glog.Infof("Migrating %d network users", userCount)

		i := 0

		for _, networkUser := range networkUsers {

			glog.Infof("Migrating user %d/%d: %s", i+1, userCount, networkUser.UserId)

			i += 1

			if networkUser.UserAuth != nil && networkUser.PasswordHash != nil && networkUser.PasswordSalt != nil {

				/**
				 * Email or phone + password auth
				 */

				err := addUserAuthInTx(
					tx,
					&AddUserAuthArgs{
						UserId:       networkUser.UserId,
						UserAuth:     networkUser.UserAuth,
						PasswordHash: *networkUser.PasswordHash,
						PasswordSalt: *networkUser.PasswordSalt,
						Verified:     networkUser.Verified,
					},
					ctx,
				)

				if err != nil {
					glog.Errorf("Error adding user auth for user %s: %v", networkUser.UserId, err)
				} else {
					glog.Infof("Added user auth for user %s", networkUser.UserId)
				}
			}

			if networkUser.AuthJwt != nil && networkUser.AuthType != nil {

				/**
				 * Google or Apple SSO auth
				 */
				authJwt, err := ParseAuthJwtUnverified(*networkUser.AuthJwt, AuthType(*networkUser.AuthType))
				if err != nil {
					glog.Errorf("Error parsing auth jwt for user %s: %v", networkUser.UserId, err)
					continue
				}

				err = addSsoAuth(
					&AddSsoAuthArgs{
						ParsedAuthJwt: *authJwt,
						AuthJwt:       *networkUser.AuthJwt,
						AuthJwtType:   SsoAuthType(*networkUser.AuthType),
						UserId:        networkUser.UserId,
					},
					ctx,
				)

				if err != nil {
					glog.Errorf("Error adding SSO auth for user %s: %v", networkUser.UserId, err)
				} else {
					// the auth type, never the token: the stored sign-in token
					// must not reach the logs
					glog.Infof("Added SSO auth for user %s: %s", networkUser.UserId, *networkUser.AuthType)
				}

			}

			if networkUser.WalletAddress != nil {

				/**
				 * Wallet auth
				 */

				// a failed insert aborts the migration's transaction, so it
				// raises rather than go on to commit a rollback
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_user_auth_wallet
						(user_id, wallet_address, blockchain)
						VALUES ($1, $2, $3)
					`,
					networkUser.UserId,
					networkUser.WalletAddress,
					// the blockchain column, not the auth type -- see the same
					// fix in MigrateNetworkUserChildAuthsOriginal
					migratedWalletBlockchain(networkUser.Blockchain),
				))
				glog.Infof("Added wallet auth for user %s: %s", networkUser.UserId, *networkUser.WalletAddress)

			}

		}

	})
}

// HasAnyAuthMethod reports whether userId has at least one bound
// password/phone, SSO, wallet, or seedphrase auth method.
//
// This exists because neither the JWT's GuestMode claim nor
// network_user.auth_type reliably reflect whether a legacy guest account
// (auth_type = 'guest', now silently treated as a normal account since guest
// signup was retired) has since added a real auth method via AddAuth:
// RefreshToken re-signs guest JWTs with GuestMode=false unconditionally, and
// AddAuth never updates network_user.auth_type when adding a guest's first
// real method. A live count across the auth tables is the only accurate
// signal, and it self-heals the moment a guest adds a method -- no refresh
// or auth_type backfill required.
func HasAnyAuthMethod(ctx context.Context, userId server.Id) bool {
	var count int
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT COUNT(*) FROM (
				SELECT 1 FROM network_user_auth_password WHERE user_id = $1
				UNION ALL
				SELECT 1 FROM network_user_auth_sso WHERE user_id = $1
				UNION ALL
				SELECT 1 FROM network_user_auth_wallet WHERE user_id = $1
				UNION ALL
				SELECT 1 FROM network_user_auth_seedphrase WHERE user_id = $1
			) AS auth_counts`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&count))
			}
		})
	})
	return 0 < count
}

// removeAuthMethodIsBound reports whether the row backing a requested auth
// method exists, so RemoveAuth can refuse instead of running a DELETE that
// matches nothing and reporting success.
func removeAuthMethodIsBound(
	ctx context.Context,
	tx server.PgTx,
	query string,
	args ...any,
) bool {
	bound := false
	result, err := tx.Query(ctx, query, args...)
	server.WithPgResult(result, err, func() {
		bound = result.Next()
	})
	return bound
}

// Removes one sign-in method of the user's, and spends one of the account's
// daily removals (AccountActionRemoveAuth); a refusal spends none. The
// removal, the read of the budget and the record of its attempt are one read
// committed transaction under the budget's lock, which it takes first, so the
// removals of an account run one after another, each reading what the one
// before it removed and spent. Two removals sent together used to read the
// budget before either recorded, and both passed a budget with room for one.
// The lock's wait is bounded by the main pool's lock bound
// (server.PgLockTimeout, 2 s); a wait past it raises out of the removal with
// nothing written.
func RemoveAuth(ctx context.Context, userId server.Id, authType string) error {
	var validationErr error

	server.Tx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		validationErr = nil
		now := server.NowUtc()
		if !lockAndReadAccountActionBudgetInTx(
			ctx,
			tx,
			userId,
			AccountActionRemoveAuth,
			AccountActionRemoveAuthDailyLimit,
			AccountActionDailyWindow,
			now,
		) {
			validationErr = maxAccountActionAttemptsError(AccountActionRemoveAuth, AccountActionDailyWindow)
			return
		}

		// Lock the user row for the duration of this tx, after the budget's
		// lock, so a concurrent change of the account's sign-in methods that
		// writes it (a wallet add, addWalletAuthInTxAdded) takes turns with
		// this removal, and the auth-method count read after it is current:
		// two removals that both read a stale count could leave the account
		// with zero remaining auth methods.
		server.RaisePgResult(tx.Exec(
			ctx,
			`SELECT 1 FROM network_user WHERE user_id = $1 FOR UPDATE`,
			userId,
		))

		currentCount := 0
		countResult, err := tx.Query(
			ctx,
			`SELECT COUNT(*) FROM (
				SELECT 1 FROM network_user_auth_password WHERE user_id = $1
				UNION ALL
				SELECT 1 FROM network_user_auth_sso WHERE user_id = $1
				UNION ALL
				SELECT 1 FROM network_user_auth_wallet WHERE user_id = $1
				UNION ALL
				SELECT 1 FROM network_user_auth_seedphrase WHERE user_id = $1
			) AS auth_counts`,
			userId,
		)
		server.WithPgResult(countResult, err, func() {
			if countResult.Next() {
				server.Raise(countResult.Scan(&currentCount))
			}
		})
		if currentCount <= 1 {
			validationErr = fmt.Errorf("cannot remove your last auth method")
			return
		}

		// the sign-in notice goes to the addresses before the removal too, so a
		// removed email address hears of its own removal
		watch := watchSignInMethodsInTx(ctx, tx, userId)
		// the removed method's identity, read before its row is deleted
		removedIdentity := func(sql string, args ...any) string {
			identity := ""
			if guardSecurityNoticeInTx(ctx, tx, SecurityNoticeSignIn, func() string {
				result, err := tx.Query(ctx, sql, args...)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						var userAuth string
						server.Raise(result.Scan(&userAuth))
						identity = maskUserAuth(userAuth)
					}
				})
				return ""
			}) {
				return identity
			}
			return ""
		}
		var removedChange *SecuritySignInChange
		// the sign-in the account was created with never got a row
		unstored := accountUserAuthUnstoredInTx(ctx, tx, userId)

		// Deletes an email, phone or SSO sign-in, and what else the account
		// has of its address: the account's own address (network_user
		// .user_auth) and the codes sent to it
		// (auth_account_user_auth.go).
		removeUserAuth := func(sql string, args ...any) {
			removedUserAuths := []string{}
			result, err := tx.Query(ctx, sql, args...)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var userAuth string
					server.Raise(result.Scan(&userAuth))
					removedUserAuths = append(removedUserAuths, userAuth)
				}
			})
			for _, userAuth := range removedUserAuths {
				releaseAccountUserAuthInTx(ctx, tx, userId, userAuth)
			}
			endUserAuthCodesInTx(ctx, tx, userId)
		}

		// The wallets this account has bound -- at most one per chain, oldest
		// first -- each named the way auth_types[] names it. Read before the
		// switch because two things need them: the wallet branch below, and
		// the scalar reconcile at the end of this function, which used to
		// classify the chain with its own SQL CASE. That CASE recognised 'TAO'
		// but not the 'bittensor' spelling ParseBlockchain also accepts, so a
		// row carrying the non-canonical label was reconciled to 'solana'.
		// Deriving the name once, in Go, through walletAuthType leaves one
		// classification rule instead of two.
		//
		// blockchain is `varchar(32) NOT NULL`, so scanning into a string
		// cannot raise and turn a refusal into a 500.
		type boundWallet struct {
			address    string
			blockchain string
			label      AuthType
		}
		var wallets []boundWallet
		walletResult, walletErr := tx.Query(
			ctx,
			`SELECT wallet_address, blockchain FROM network_user_auth_wallet
			 WHERE user_id = $1
			 ORDER BY create_time, wallet_address`,
			userId,
		)
		server.WithPgResult(walletResult, walletErr, func() {
			for walletResult.Next() {
				var wallet boundWallet
				server.Raise(walletResult.Scan(&wallet.address, &wallet.blockchain))
				wallet.label = walletAuthType(wallet.blockchain)
				wallets = append(wallets, wallet)
			}
		})

		// Every branch below refuses a method this account does not actually
		// have. Previously the only guard was the last-method count: the DELETE
		// then matched nothing and the call still reported success, so a client
		// that unlinked Apple from a google+email account was told it worked.
		//
		// The wallet branch was the sharpest instance. Its DELETE had no
		// blockchain predicate, so "solana" and "bittensor" behaved as
		// interchangeable aliases and {"auth_type":"solana"} deleted a
		// Bittensor wallet. Matching the requested type against each wallet's
		// label makes the chain a predicate instead of a label, and deleting
		// by the matched wallet's address leaves the other chain's wallet
		// bound.
		//
		// The message carries the status the refusal deserves even though this
		// function's only caller answers 200 with a structured body and peels
		// the prefix off (controller.RemoveAuth). That is deliberate: every
		// user-caused refusal in this package states its own status, so the
		// value is right wherever the error ends up, and the endpoint's wire
		// shape stays a decision made at the boundary rather than encoded here.
		notBound := func() {
			validationErr = fmt.Errorf("400 %s is not a sign-in method on this account", authType)
		}

		switch authType {
		case "email", "phone":
			if !removeAuthMethodIsBound(
				ctx, tx,
				`SELECT 1 FROM network_user_auth_password WHERE user_id = $1 AND auth_type = $2`,
				userId, authType,
			) {
				notBound()
				return
			}
			identity := removedIdentity(
				`SELECT user_auth FROM network_user_auth_password WHERE user_id = $1 AND auth_type = $2`,
				userId, authType,
			)
			removeUserAuth(
				`DELETE FROM network_user_auth_password
				 WHERE user_id = $1 AND auth_type = $2
				 RETURNING user_auth`,
				userId, authType,
			)
			removedChange = newSecuritySignInChange(ctx, SecuritySignInRemoved, authType, identity)
		case "apple", "google", "microsoft", "x":
			if !removeAuthMethodIsBound(
				ctx, tx,
				`SELECT 1 FROM network_user_auth_sso WHERE user_id = $1 AND auth_type = $2`,
				userId, authType,
			) {
				notBound()
				return
			}
			identity := removedIdentity(
				`SELECT user_auth FROM network_user_auth_sso WHERE user_id = $1 AND auth_type = $2`,
				userId, authType,
			)
			removeUserAuth(
				`DELETE FROM network_user_auth_sso
				 WHERE user_id = $1 AND auth_type = $2
				 RETURNING user_auth`,
				userId, authType,
			)
			removedChange = newSecuritySignInChange(ctx, SecuritySignInRemoved, authType, identity)
		case "solana", "bittensor":
			var removed *boundWallet
			var remaining []boundWallet
			for i, wallet := range wallets {
				if removed == nil && wallet.label == authType {
					removed = &wallets[i]
				} else {
					remaining = append(remaining, wallet)
				}
			}
			if removed == nil {
				notBound()
				return
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`DELETE FROM network_user_auth_wallet
				 WHERE user_id = $1 AND wallet_address = $2`,
				userId, removed.address,
			))
			// If network_user's wallet fields name no wallet this account
			// still has -- the removed one, a stale legacy value, or nothing
			// -- point them at the remaining wallet, or clear them, so the
			// removed wallet can be reused to create a fresh account. Fields
			// naming the remaining wallet are left alone. They have a global
			// unique index: a remaining wallet that another account still
			// holds there (a legacy shape) clears them instead of failing the
			// removal.
			var slotAddress, slotBlockchain *string
			if 0 < len(remaining) {
				var heldElsewhere bool
				server.Raise(tx.QueryRow(
					ctx,
					`SELECT EXISTS (
						SELECT 1 FROM network_user
						WHERE wallet_address = $1 AND user_id <> $2
					)`,
					remaining[0].address, userId,
				).Scan(&heldElsewhere))
				if !heldElsewhere {
					// canonical, as the add path writes it, even when the
					// remaining row carries a legacy label
					blockchain := migratedWalletBlockchain(&remaining[0].blockchain)
					slotAddress = &remaining[0].address
					slotBlockchain = &blockchain
				}
			}
			// runs after the DELETE, so the removed wallet no longer has a row
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_user
				 SET wallet_address = $2, wallet_blockchain = $3
				 WHERE user_id = $1 AND NOT EXISTS (
					SELECT 1 FROM network_user_auth_wallet w
					WHERE w.user_id = $1 AND w.wallet_address = network_user.wallet_address
				 )`,
				userId, slotAddress, slotBlockchain,
			))
			removedChange = newSecuritySignInChange(ctx, SecuritySignInRemoved, authType, MaskWalletAddress(removed.address))
			wallets = remaining
		case "seedphrase":
			if !removeAuthMethodIsBound(
				ctx, tx,
				`SELECT 1 FROM network_user_auth_seedphrase WHERE user_id = $1`,
				userId,
			) {
				notBound()
				return
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`DELETE FROM network_user_auth_seedphrase
				 WHERE user_id = $1`,
				userId,
			))
			removedChange = newSecuritySignInChange(ctx, SecuritySignInRemoved, SecuritySignInMethodSeedphrase, "")
		default:
			// network_user.auth_type is a second, wider vocabulary (it can hold
			// 'password', 'bringyour', 'guest'); a client that echoes that
			// scalar back lands here. Name the surface that carries the values
			// this endpoint does accept.
			validationErr = fmt.Errorf(
				"unknown auth type: %s (use a value from auth_types in GET /network/user)",
				authType,
			)
			return
		}

		// Update network_user.auth_type to match what's actually left.
		// The app reads this field to show available sign-in methods,
		// so it must reflect reality after removal.
		//
		// The wallet arm names the oldest wallet that survives this call, and
		// is NULL when none does, so it is skipped exactly as an empty
		// subquery would have been.
		//
		// An account whose first sign-in never got a row, and still signs in
		// with it, keeps the auth_type that names it
		// (auth_account_user_auth.go).
		var remainingWalletLabel *string
		if 0 < len(wallets) {
			remainingWalletLabel = &wallets[0].label
		}
		if !(unstored && accountUserAuthUnstoredInTx(ctx, tx, userId)) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_user
				 SET auth_type = COALESCE(
					 (SELECT auth_type FROM network_user_auth_password  WHERE user_id = $1 LIMIT 1),
					 (SELECT 'apple'   FROM network_user_auth_sso       WHERE user_id = $1 AND auth_type = 'apple'  LIMIT 1),
					 (SELECT 'google'  FROM network_user_auth_sso       WHERE user_id = $1 AND auth_type = 'google' LIMIT 1),
					 (SELECT 'microsoft' FROM network_user_auth_sso     WHERE user_id = $1 AND auth_type = 'microsoft' LIMIT 1),
					 (SELECT 'x'       FROM network_user_auth_sso       WHERE user_id = $1 AND auth_type = 'x'      LIMIT 1),
					 (SELECT $2::text  FROM network_user_auth_wallet    WHERE user_id = $1 LIMIT 1),
					 (SELECT 'seedphrase' FROM network_user_auth_seedphrase WHERE user_id = $1 LIMIT 1),
					 auth_type
				 )
				 WHERE user_id = $1`,
				userId,
				remainingWalletLabel,
			))
		}

		if removedChange != nil {
			watch.noticeInTx(ctx, tx, removedChange)
		}

		insertAccountActionAttemptInTx(ctx, tx, userId, AccountActionRemoveAuth, now)
	}, server.TxReadCommitted)

	return validationErr
}

// Testing_AddWalletAuth binds a wallet to a user without a signature, for tests
// that need an account in a given wallet state rather than to exercise the
// signature path.
//
// Blockchain is a parameter, unlike Testing_CreateNetworkByWallet which hard
// codes AuthTypeSolana -- a TAO fixture built on that helper silently produces
// a SOL row and any assertion about Bittensor reporting passes for the wrong
// reason.
//
// A second call with the byte-identical blockchain label replaces that row's
// wallet; any other label, including another spelling of the same chain
// ('solana' and 'SOL'), adds a second row. Production code never holds two
// rows of one chain, so build legacy-label shapes with care.
func Testing_AddWalletAuth(
	ctx context.Context,
	userId server.Id,
	blockchain string,
	walletAddress string,
) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_user_auth_wallet
				(user_id, wallet_address, blockchain)
				VALUES ($1, $2, $3)
				ON CONFLICT (user_id, blockchain)
				DO UPDATE SET
					wallet_address = $2
			`,
			userId,
			walletAddress,
			blockchain,
		))
	})
}
