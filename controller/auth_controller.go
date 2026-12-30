package controller

import (
	// "context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	// "time"
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

var SsoRedirectUrl = sync.OnceValue(func() string {
	c := server.Config.RequireSimpleResource("sso.yml").Parse()
	return c["web_connect"].(map[string]any)["redirect_url"].(string)
})

type AuthWalletChallengeArgs struct {
	WalletAddress *string `json:"wallet_address,omitempty"`
	Blockchain    *string `json:"blockchain,omitempty"`
	// the operator the client means to sign in to (model.WalletAuthChallengeArgs)
	Operator *string `json:"operator,omitempty"`
	// "connect" asks for a subnet payout wallet challenge and "add" for a
	// sign-in method add's, issued to the caller's network: the request must
	// carry the network's bearer (AuthWalletChallengeWantsCaller). Any other
	// value, or none, asks for a sign-in challenge.
	Purpose *string `json:"purpose,omitempty"`
}

// Whether a challenge request is authenticated: only one for a subnet payout
// wallet or a sign-in method add, which is issued to the caller's network. A
// sign-in challenge reads no credential, so a stale token never refuses it.
func AuthWalletChallengeWantsCaller(args AuthWalletChallengeArgs) bool {
	return model.WalletAuthChallengeWantsCaller(args.Purpose)
}

type AuthWalletChallengeResult = model.WalletAuthChallengeResult

func AuthWalletChallenge(
	args AuthWalletChallengeArgs,
	clientSession *session.ClientSession,
) (*AuthWalletChallengeResult, error) {
	walletAuthChallengeAttemptId, allow := model.WalletAuthChallengeAttempt(clientSession)
	if !allow {
		return nil, model.MaxWalletAuthChallengeAttemptsError()
	}

	var networkId *server.Id
	if AuthWalletChallengeWantsCaller(args) && clientSession.ByJwt != nil {
		networkId = &clientSession.ByJwt.NetworkId
	}
	result := model.CreateWalletAuthChallenge(model.WalletAuthChallengeArgs{
		WalletAddress: args.WalletAddress,
		Blockchain:    args.Blockchain,
		Operator:      args.Operator,
		Purpose:       args.Purpose,
		NetworkId:     networkId,
	}, clientSession.Ctx)

	success := result.Error == nil
	model.SetWalletAuthChallengeAttemptSuccess(clientSession.Ctx, walletAuthChallengeAttemptId, success)

	if !success {
		return nil, fmt.Errorf("%s", result.Error.Message)
	}

	return result, nil
}

func AuthLogin(
	login model.AuthLoginArgs,
	clientSession *session.ClientSession,
) (*model.AuthLoginResult, error) {
	// fixme
	/*
	   userAuth, userAuthType := normalUserAuthV1(login.userAuth)

	   if userAuth == nil {
	       // fixme try to infer the login type based on the input
	       // if phone, and there there is no +xxx yyyy, infer the country code based on ipinfo
	   }
	*/

	result, err := authLogin(login, clientSession, model.AuthLogin)
	if err == nil && result != nil && result.Network != nil {
		recordSignInMailContext(clientSession, result.Network.ByJwt, login.TimeZone, login.Locales)
	}
	return result, err
}

// The model's login, injected so the result handling runs without a database.
type authLoginFunction func(model.AuthLoginArgs, *session.ClientSession) (*model.AuthLoginResult, error)

// Logs in. A coded refusal (a wallet signature that does not verify for its
// address) reaches a client that asked for `result_errors` in the result
// `error`; an older client gets it as the HTTP 401 it had before the code.
func authLogin(
	login model.AuthLoginArgs,
	clientSession *session.ClientSession,
	modelLogin authLoginFunction,
) (*model.AuthLoginResult, error) {
	result, err := modelLogin(login, clientSession)
	if err == nil && result != nil && result.Error != nil && result.Error.Code != "" && !login.ResultErrors {
		return nil, fmt.Errorf("401 %s", result.Error.Message)
	}
	return result, err
}

func AuthLoginWithPassword(
	loginWithPassword model.AuthLoginWithPasswordArgs,
	clientSession *session.ClientSession,
) (*model.AuthLoginWithPasswordResult, error) {
	result, err := authLoginWithPassword(loginWithPassword, clientSession, model.AuthLoginWithPassword, authVerifySendResult)
	if err == nil && result != nil && result.Network != nil && result.Network.ByJwt != nil {
		recordSignInMailContext(clientSession, *result.Network.ByJwt, loginWithPassword.TimeZone, loginWithPassword.Locales)
	}
	return result, err
}

type authLoginWithPasswordFunction func(model.AuthLoginWithPasswordArgs, *session.ClientSession) (*model.AuthLoginWithPasswordResult, error)

type authVerifySendFunction func(AuthVerifySendArgs, *session.ClientSession) (*AuthVerifySendResult, error)

// Logs in, and when the account still needs verification sends a code. Why a
// code was not sent goes to `verification_required.send_error`; it used to be
// dropped, so the apps said a code was sent when it was not.
func authLoginWithPassword(
	loginWithPassword model.AuthLoginWithPasswordArgs,
	clientSession *session.ClientSession,
	login authLoginWithPasswordFunction,
	verifySend authVerifySendFunction,
) (*model.AuthLoginWithPasswordResult, error) {
	result, err := login(loginWithPassword, clientSession)
	// if verification required, send it
	if result != nil && result.VerificationRequired != nil {
		result.VerificationRequired.SendError = sendVerification(
			result.VerificationRequired.UserAuth,
			loginWithPassword.VerifyOtpNumeric,
			// the sign-in proved the password
			result.VerificationRequired.PasswordUserId,
			clientSession,
			verifySend,
		)
	}
	return result, err
}

// Sends a verification code after login or sign-up. passwordUserId is the user
// whose password the request proved or set. Returns why no code was sent, or
// nil when it was.
func sendVerification(
	userAuth string,
	useNumeric bool,
	passwordUserId *server.Id,
	clientSession *session.ClientSession,
	verifySend authVerifySendFunction,
) *AuthVerifySendError {
	result, err := verifySend(AuthVerifySendArgs{
		UserAuth:       userAuth,
		UseNumeric:     useNumeric,
		PasswordUserId: passwordUserId,
	}, clientSession)
	if err != nil {
		// no code was created, so none can have been sent
		glog.Warningf("[auth]verification code not sent: %s\n", err)
		return &AuthVerifySendError{
			Code:    model.AuthVerifySendErrorCodeSendFailed,
			Message: verifySendFailedMessage,
		}
	}
	return result.Error
}

type AuthVerifySendArgs struct {
	UserAuth   string `json:"user_auth"`
	UseNumeric bool   `json:"use_numeric,omitempty"`
	// return a rate-limit refusal or a send failure in the result `error`
	// with a 200, instead of the HTTP 429 / 502 older clients expect
	ResultErrors bool `json:"result_errors,omitempty"`
	// the user whose password the sending request proved or set: a password
	// sign-in or a sign-up (model.AuthVerifyCreateCodeArgs.PasswordUserId).
	// Never read from a request body.
	PasswordUserId *server.Id `json:"-"`
}

type AuthVerifySendError = model.AuthVerifySendError

type AuthVerifySendResult struct {
	UserAuth string `json:"user_auth"`
	// set when no code was sent
	Error *AuthVerifySendError `json:"error,omitempty"`
}

const verifySendFailedMessage = "The verification code could not be sent. Please try again."

func AuthVerifySend(
	verifySend AuthVerifySendArgs,
	clientSession *session.ClientSession,
) (*AuthVerifySendResult, error) {
	result, err := authVerifySendResult(verifySend, clientSession)
	if err != nil {
		return nil, err
	}
	if result.Error != nil && !verifySend.ResultErrors {
		// older clients show any error status as a failed send
		return nil, legacyAuthVerifySendError(result.Error)
	}
	return result, nil
}

func authVerifySendResult(
	verifySend AuthVerifySendArgs,
	clientSession *session.ClientSession,
) (*AuthVerifySendResult, error) {
	return authVerifySend(verifySend, clientSession, model.AuthVerifyCreateCode, GetAWSMessageSender())
}

type authVerifyCreateCodeFunction func(model.AuthVerifyCreateCodeArgs, *session.ClientSession) (*model.AuthVerifyCreateCodeResult, error)

// Sends a verification code: the address's live code again, or a new one
// (model.AuthVerifyCreateCode). A rate-limit refusal and a send failure come
// back in the result `Error`, never dropped: the caller must not tell the user
// a code was sent. Other errors are returned as errors.
func authVerifySend(
	verifySend AuthVerifySendArgs,
	clientSession *session.ClientSession,
	createCode authVerifyCreateCodeFunction,
	messageSender MessageSender,
) (*AuthVerifySendResult, error) {
	userAuth, _ := model.NormalUserAuthV1(&verifySend.UserAuth)
	if userAuth == nil {
		return nil, fmt.Errorf("400 Invalid user auth.")
	}

	verifyCodeType := model.VerifyCodeDefault
	if verifySend.UseNumeric {
		verifyCodeType = model.VerifyCodeNumeric
	}

	verifyCreateCode := model.AuthVerifyCreateCodeArgs{
		UserAuth:       *userAuth,
		CodeType:       verifyCodeType,
		PasswordUserId: verifySend.PasswordUserId,
	}
	verifyCreateCodeResult, err := createCode(verifyCreateCode, clientSession)
	if err != nil {
		var rateLimit interface{ RetryAfterSeconds() int }
		if errors.As(err, &rateLimit) {
			return &AuthVerifySendResult{
				UserAuth: *userAuth,
				Error: &AuthVerifySendError{
					Code:              model.AuthVerifySendErrorCodeRateLimited,
					Message:           strings.TrimPrefix(err.Error(), "429 "),
					RetryAfterSeconds: rateLimit.RetryAfterSeconds(),
				},
			}, nil
		}
		if blockedError := emailDomainBlockedVerifySendError(err); blockedError != nil {
			return &AuthVerifySendResult{
				UserAuth: *userAuth,
				Error:    blockedError,
			}, nil
		}
		return nil, err
	}

	result := &AuthVerifySendResult{
		UserAuth: *userAuth,
	}
	if verifyCreateCodeResult.VerifyCode == nil {
		message := verifySendFailedMessage
		if verifyCreateCodeResult.Error != nil {
			message = verifyCreateCodeResult.Error.Message
		}
		result.Error = &AuthVerifySendError{
			Code:    model.AuthVerifySendErrorCodeSendFailed,
			Message: message,
		}
		return result, nil
	}
	err = messageSender.SendAccountMessageTemplate(
		*userAuth,
		&AuthVerifyTemplate{
			VerifyCode: *verifyCreateCodeResult.VerifyCode,
		},
	)
	if err != nil {
		// a text the send caps refused (aws_sms_send_cap.go) is a rate limit
		// with its wait, as the code budgets answer; a text to a blocked
		// country (aws_sms_blocked_country.go) asks for another sign-in method
		if refusalError := smsSendRefusalVerifySendError(err); refusalError != nil {
			result.Error = refusalError
			return result, nil
		}
		// the sender counts the failure and reports it at most once per
		// interval; a client can repeat this request, so the line is verbose.
		// The error can carry the address, so the line names its kind alone
		// (I-13)
		if glog.V(1) {
			glog.Infof("[auth]verification code send %s\n", accountMessageSendFailureKind(err))
		}
		result.Error = &AuthVerifySendError{
			Code:    model.AuthVerifySendErrorCodeSendFailed,
			Message: verifySendFailedMessage,
		}
	}
	return result, nil
}

// The error status /auth/verify-send answered before `result_errors`: 429 with
// a Retry-After for a rate limit (unchanged), a country's included, and 502 for
// a failed send, which older clients show as a failed send instead of a 200
// that claimed one.
func legacyAuthVerifySendError(sendError *AuthVerifySendError) error {
	switch sendError.Code {
	case model.AuthVerifySendErrorCodeRateLimited, model.AuthVerifySendErrorCodeSmsCountryRateLimited:
		return &verifySendStatusError{
			message:           fmt.Sprintf("429 %s", sendError.Message),
			retryAfterSeconds: sendError.RetryAfterSeconds,
		}
	case model.AuthVerifySendErrorCodeEmailDomainBlocked:
		// a refusal of the address, not a failed send: retrying cannot help
		return &verifySendStatusError{
			message: fmt.Sprintf("400 %s", sendError.Message),
		}
	default:
		return &verifySendStatusError{
			message: fmt.Sprintf("502 %s", sendError.Message),
		}
	}
}

// The refusal of a code to an address at a blocked domain
// (model/email_domain_block.go) as the code's send error, or nil for any other
// error.
func emailDomainBlockedVerifySendError(err error) *AuthVerifySendError {
	var blocked *model.EmailDomainBlockedError
	if !errors.As(err, &blocked) {
		return nil
	}
	return &AuthVerifySendError{
		Code:    model.AuthVerifySendErrorCodeEmailDomainBlocked,
		Message: blocked.Message,
	}
}

// An error status the router maps from the "<status> " prefix, with the
// Retry-After hint it reads through `RetryAfterSeconds`.
type verifySendStatusError struct {
	message           string
	retryAfterSeconds int
}

func (self *verifySendStatusError) Error() string {
	return self.message
}

func (self *verifySendStatusError) RetryAfterSeconds() int {
	return self.retryAfterSeconds
}

func Testing_SendAuthVerifyCode(userAuth string) {
	normalUserAuth, _ := model.NormalUserAuthV1(&userAuth)

	verifyCode := model.Testing_CreateVerifyCode()

	awsMessageSender := GetAWSMessageSender()
	awsMessageSender.SendAccountMessageTemplate(
		*normalUserAuth,
		&AuthVerifyTemplate{
			VerifyCode: verifyCode,
		},
	)
}

type AuthPasswordResetArgs struct {
	UserAuth string `json:"user_auth"`
	// return a rate-limit refusal or a send failure in the result `error`
	// with a 200, instead of the HTTP 429 / 502 older clients expect
	ResultErrors bool `json:"result_errors,omitempty"`
}

type AuthPasswordResetResult struct {
	UserAuth string `json:"user_auth"`
	// set when no reset code was sent
	Error *AuthVerifySendError `json:"error,omitempty"`
}

func AuthPasswordReset(
	reset AuthPasswordResetArgs,
	clientSession *session.ClientSession,
) (*AuthPasswordResetResult, error) {
	result, err := authPasswordReset(reset, clientSession, model.AuthPasswordResetCreateCode, GetAWSMessageSender())
	if err != nil {
		return nil, err
	}
	if result.Error != nil && !reset.ResultErrors {
		// older clients show any error status as a failed send
		return nil, legacyAuthVerifySendError(result.Error)
	}
	return result, nil
}

const passwordResetSendFailedMessage = "The password reset code could not be sent. Please try again."

type authPasswordResetCreateCodeFunction func(model.AuthPasswordResetCreateCodeArgs, *session.ClientSession) (*model.AuthPasswordResetCreateCodeResult, error)

// Sends a password reset code: the address's live code again, or a new one
// (model.AuthPasswordResetCreateCode). A rate-limit refusal and a send failure
// come back in the result `Error` with the verify send codes, never dropped:
// the caller must not tell the user a code was sent. Other errors are returned
// as errors.
func authPasswordReset(
	reset AuthPasswordResetArgs,
	clientSession *session.ClientSession,
	createCode authPasswordResetCreateCodeFunction,
	messageSender MessageSender,
) (*AuthPasswordResetResult, error) {
	userAuth, _ := model.NormalUserAuthV1(&reset.UserAuth)
	if userAuth == nil {
		return nil, fmt.Errorf("400 Invalid user auth.")
	}

	resetCreateCode := model.AuthPasswordResetCreateCodeArgs{
		UserAuth: *userAuth,
	}
	resetCreateCodeResult, err := createCode(resetCreateCode, clientSession)
	if err != nil {
		var rateLimit interface{ RetryAfterSeconds() int }
		if errors.As(err, &rateLimit) {
			return &AuthPasswordResetResult{
				UserAuth: *userAuth,
				Error: &AuthVerifySendError{
					Code:              model.AuthVerifySendErrorCodeRateLimited,
					Message:           strings.TrimPrefix(err.Error(), "429 "),
					RetryAfterSeconds: rateLimit.RetryAfterSeconds(),
				},
			}, nil
		}
		if blockedError := emailDomainBlockedVerifySendError(err); blockedError != nil {
			return &AuthPasswordResetResult{
				UserAuth: *userAuth,
				Error:    blockedError,
			}, nil
		}
		return nil, err
	}

	result := &AuthPasswordResetResult{
		UserAuth: *userAuth,
	}
	if resetCreateCodeResult.ResetCode == nil {
		message := passwordResetSendFailedMessage
		if resetCreateCodeResult.Error != nil {
			message = resetCreateCodeResult.Error.Message
		}
		result.Error = &AuthVerifySendError{
			Code:    model.AuthVerifySendErrorCodeSendFailed,
			Message: message,
		}
		return result, nil
	}
	err = messageSender.SendAccountMessageTemplate(
		*userAuth,
		&AuthPasswordResetTemplate{
			ResetCode: *resetCreateCodeResult.ResetCode,
		},
	)
	if err != nil {
		// a text the send caps refused (aws_sms_send_cap.go) is a rate limit
		// with its wait, as the code budgets answer; a text to a blocked
		// country (aws_sms_blocked_country.go) asks for another sign-in method
		if refusalError := smsSendRefusalVerifySendError(err); refusalError != nil {
			result.Error = refusalError
			return result, nil
		}
		// the sender counts the failure and reports it at most once per
		// interval; a client can repeat this request, so the line is verbose.
		// The error can carry the address, so the line names its kind alone
		// (I-13)
		if glog.V(1) {
			glog.Infof("[auth]password reset code send %s\n", accountMessageSendFailureKind(err))
		}
		result.Error = &AuthVerifySendError{
			Code:    model.AuthVerifySendErrorCodeSendFailed,
			Message: passwordResetSendFailedMessage,
		}
	}
	return result, nil
}

type AuthPasswordSetResult struct {
	Error *model.AuthPasswordSetError `json:"error,omitempty"`
}

func AuthPasswordSet(passwordSet model.AuthPasswordSetArgs, clientSession *session.ClientSession) (*AuthPasswordSetResult, error) {
	passwordSetResult, err := model.AuthPasswordSet(passwordSet, clientSession)
	if err != nil {
		return nil, err
	}
	if passwordSetResult.Error != nil {
		return &AuthPasswordSetResult{
			Error: passwordSetResult.Error,
		}, nil
	}
	// The password-changed notice was added to the account message outbox in
	// the transaction that changed the password (model.AuthPasswordSet), for
	// the admin's email or phone when the account has one.

	safePasswordSetResult := &AuthPasswordSetResult{}
	return safePasswordSetResult, nil
}

func AuthVerify(
	verify model.AuthVerifyArgs,
	clientSession *session.ClientSession,
) (*model.AuthVerifyResult, error) {
	result, err := model.AuthVerify(verify, clientSession)
	if err == nil {
		// what the sign-in reported, before the enrollment that places E1
		// from it
		if result != nil && result.Network != nil {
			recordSignInMailContext(clientSession, result.Network.ByJwt, verify.TimeZone, verify.Locales)
		}
		completeAuthVerify(result, verify.UserAuth, clientSession, defaultAuthVerifyEffects())
	}
	return result, err
}

// authVerifyEffects are the side effects of a successful verification, after
// its commit. The welcome is not one of them: model.AuthVerify adds it to the
// account message outbox in the verification's transaction.
type authVerifyEffects struct {
	// enrollOnboarding enrolls the verified network and returns its parsed jwt
	enrollOnboarding func(*model.AuthVerifyResult, string, *session.ClientSession) *session.ByJwt
	parseByJwt       func(*session.ClientSession, string) *session.ByJwt
	// syncProductUpdates runs with the verified network's jwt
	syncProductUpdates func(*session.ClientSession)
}

func defaultAuthVerifyEffects() authVerifyEffects {
	return authVerifyEffects{
		enrollOnboarding: enrollAuthVerifyOnboardingPostPrimary,
		parseByJwt: func(clientSession *session.ClientSession, signedByJwt string) *session.ByJwt {
			byJwt, err := session.ParseByJwt(clientSession.Ctx, signedByJwt)
			if err != nil {
				return nil
			}
			return byJwt
		},
		syncProductUpdates: func(verifiedSession *session.ClientSession) {
			// the preference the sign-up form asked for was persisted by
			// NetworkCreate; completing verification syncs it, and writes
			// only a missing one, so it never takes back a choice
			server.Tx(verifiedSession.Ctx, func(tx server.PgTx) {
				model.AddAccountPreferencesInTx(tx, verifiedSession.Ctx, verifiedSession.ByJwt.NetworkId, true)
				ScheduleSyncProductUpdatesForUser(verifiedSession, verifiedSession.ByJwt.UserId, tx)
			})
		},
	}
}

// completeAuthVerify runs after the verification is committed. The onboarding
// campaign, like the welcome email the verification owed in its transaction, is
// for a new account only: verifying an email or phone added later to an
// existing account (one created with Apple, Google, a wallet, or another email
// or phone) is not a sign-up. Every verification syncs the network's existing
// product-updates preference, which never overrides an opt-out.
func completeAuthVerify(
	result *model.AuthVerifyResult,
	userAuth string,
	clientSession *session.ClientSession,
	effects authVerifyEffects,
) {
	if result == nil || result.Network == nil {
		return
	}
	var byJwt *session.ByJwt
	if result.NewAccount {
		byJwt = effects.enrollOnboarding(result, userAuth, clientSession)
	} else {
		byJwt = effects.parseByJwt(clientSession, result.Network.ByJwt)
	}
	if byJwt != nil {
		effects.syncProductUpdates(clientSession.WithByJwt(byJwt))
	}
}

func enrollAuthVerifyOnboardingPostPrimary(
	result *model.AuthVerifyResult,
	userAuth string,
	clientSession *session.ClientSession,
) (byJwt *session.ByJwt) {
	if result == nil || result.Network == nil {
		return nil
	}
	runPostPrimaryOnboarding(clientSession, func(postSession *session.ClientSession) {
		parsedByJwt, err := session.ParseByJwt(postSession.Ctx, result.Network.ByJwt)
		if err != nil {
			return
		}
		byJwt = parsedByJwt
		// Verification is already committed. Enroll before optional welcome
		// and preference projections so their failures cannot skip the row.
		EnrollNetworkOnboarding(postSession, byJwt.NetworkId, userAuth, false)
	})
	return
}

/**
 * Refresh JWT
 */

type RefreshTokenError struct {
	Message string `json:"message"`
	// A structured code a client acts on. restore_required alone so far, which
	// is no refusal (RefreshToken).
	Code string `json:"code,omitempty"`
}

// A strict_exp refresh's answer while api lacks the sidecar's identity, binding
// or a registration, as after a Postgres restore (§5.6, §19.10).
const RefreshTokenCodeRestoreRequired = "restore_required"

type RefreshTokenResult struct {
	ByJwt string             `json:"by_jwt,omitempty"`
	Error *RefreshTokenError `json:"error,omitempty"`
}

// refreshMintHook runs after the router's state check and before a refresh
// mints its token. Tests land a credential change in that gap with it.
var refreshMintHook atomic.Pointer[func(*session.ClientSession)]

// Testing_SetRefreshMintHook runs hook between the router's state check and the
// mint of /auth/refresh and /auth/network-refresh. It returns the function that
// restores the previous hook.
func Testing_SetRefreshMintHook(hook func(*session.ClientSession)) func() {
	previous := refreshMintHook.Swap(&hook)
	return func() {
		refreshMintHook.Store(previous)
	}
}

func runRefreshMintHook(clientSession *session.ClientSession) {
	if hook := refreshMintHook.Load(); hook != nil && *hook != nil {
		(*hook)(clientSession)
	}
}

// A refresh reads the database and renews in it, and either can fail for a
// dependency: the database or the session store was unreachable, out of
// capacity or past the request's deadline. That says nothing about the
// presented token. It must never become a refusal in the result, which the
// apps sign out on, and it was a 500: the reads raise past authentication's
// recovery to the router, and the renewal returned its error undeclared. It is
// answered as authentication answers an unavailable store, with
// session.ErrAuthUnavailable: a 503 the client retries, its cause in the
// server log. A refusal keeps its answer, and any other failure stays a 500.
func refreshDependencyUnavailable(err error) bool {
	return errors.Is(err, session.ErrAuthUnavailable) ||
		errors.Is(err, session.ErrSessionStoreUnavailable) ||
		server.IsDependencyUnavailable(err)
}

// Deferred by a refresh: a raise that is a dependency failure returns
// session.ErrAuthUnavailable; any other raise continues to the router.
func recoverRefreshDependencyUnavailable[R any](route string, result *R, returnErr *error) {
	recovered := recover()
	if recovered == nil {
		return
	}
	err, ok := recovered.(error)
	if !ok || !refreshDependencyUnavailable(err) {
		panic(recovered)
	}
	glog.Infof("[auth]%s dependency unavailable: %s\n", route, err)
	var empty R
	*result, *returnErr = empty, session.ErrAuthUnavailable
}

// The answer to a renewal's error: a refusal (session.RenewalRefused) keeps
// its 401, a dependency failure is session.ErrAuthUnavailable, and any other
// error is returned as it is.
func refreshRenewalError(route string, err error) error {
	if session.RenewalRefused(err) || !refreshDependencyUnavailable(err) {
		return err
	}
	if !errors.Is(err, session.ErrAuthUnavailable) {
		glog.Infof("[auth]%s renewal dependency unavailable: %s\n", route, err)
	}
	return session.ErrAuthUnavailable
}

func RefreshToken(clientSession *session.ClientSession) (result *RefreshTokenResult, returnErr error) {
	defer recoverRefreshDependencyUnavailable("refresh", &result, &returnErr)
	networkId := clientSession.ByJwt.NetworkId

	if clientSession.ByJwt.ClientId == nil {
		return &RefreshTokenResult{
			Error: &RefreshTokenError{
				Message: "Client ID is required for token refresh.",
			},
		}, nil
	}

	if clientSession.ByJwt.DeviceId == nil {
		return &RefreshTokenResult{
			Error: &RefreshTokenError{
				Message: "Device ID is required for token refresh.",
			},
		}, nil
	}

	// active only: a removed client must stop refreshing (the app logs out
	// on this error), not keep its jwt alive until the row is reaped
	clientNetworkId, err := model.FindActiveClientNetwork(
		clientSession.Ctx,
		*clientSession.ByJwt.ClientId,
	)
	if err != nil {
		return &RefreshTokenResult{
			Error: &RefreshTokenError{
				Message: "Client does not exist",
			},
		}, nil
	}

	if clientNetworkId != networkId {
		// not sure why this would happen, but doesn't hurt to check
		return &RefreshTokenResult{
			Error: &RefreshTokenError{
				Message: "Client does not belong to the authenticated network.",
			},
		}, nil
	}

	// §5.6, §19.10: after a Postgres restore api may lack a sidecar's identity,
	// binding or registrations. That answer is no refusal, and only a strict_exp
	// bearer, a sidecar's, gets it: the sidecar posts its newest binding again,
	// re-registers, and refreshes again, its token still good.
	if clientSession.ByJwt.StrictExp && model.SidecarRestoreRequired(clientSession.Ctx, networkId, *clientSession.ByJwt.ClientId) {
		return &RefreshTokenResult{
			Error: &RefreshTokenError{
				Message: "Re-register this sidecar, then refresh again.",
				Code:    RefreshTokenCodeRestoreRequired,
			},
		}, nil
	}

	isPro := model.IsProFresh(
		clientSession.Ctx,
		&networkId,
	)

	// Re-read the current network name from the DB rather than carrying
	// forward session.ByJwt.NetworkName -- that's just whatever name was
	// baked into the JWT being refreshed, so a rename via
	// change-name/claim-name would never show up in the client until it
	// happened to get a truly fresh JWT (e.g. by logging out and back in).
	//
	// The token's own network, never the network its user owns: a team
	// member's token names the team, and its user's personal network is
	// another network (TEAM-M6-02).
	networkName := clientSession.ByJwt.NetworkName
	server.Db(clientSession.Ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			clientSession.Ctx,
			`
				SELECT network_name FROM network
				WHERE network_id = $1
			`,
			clientSession.ByJwt.NetworkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkName))
			}
		})
	})

	// The refreshed token keeps the presented token's create time, as every
	// derived credential keeps its root's (AuthCodeCreate, AuthNetworkClient).
	// A password reset expires the tokens created before its cutoff
	// (credential_change_time). The renewal checks the presented token again
	// under the session lifecycle lock the reset holds exclusively, so a reset
	// that commits after the router's state check refuses it with 401. A reset
	// that commits after the renewal expires the refreshed token too: its cutoff
	// is read from the resetting host's clock, and a fresh create time stamped
	// here, by a clock ahead of that one, would outlive it.
	runRefreshMintHook(clientSession)
	// the apps refresh a client token when a client limit hold starts, so its
	// claim of whether UR Pro raises the limit is current for the hold's prompt
	clientLimitUpgrade := model.ClientLimitUpgradeClaim(clientSession.Ctx, networkId, isPro)
	signed, err := session.RenewSessionCredential(clientSession, networkName, isPro, clientLimitUpgrade)
	if err != nil {
		return nil, refreshRenewalError("refresh", err)
	}
	// a strict_exp bearer's refresh is its liveness for the idle sweep: an
	// HTTPS-only client, such as a page Worker, never connects, so auth_time
	// would stay at its mint (§18.8's cost row; plan-SDK-http-only-idle-reap).
	// A failed write leaves the renewal standing; the next refresh writes it.
	if clientSession.ByJwt.StrictExp {
		if err := model.RefreshStrictExpClientAuthTime(clientSession.Ctx, *clientSession.ByJwt.ClientId, server.NowUtc()); err != nil {
			glog.Infof("[auth]strict_exp refresh left auth_time: %s\n", err)
		}
	}
	return &RefreshTokenResult{ByJwt: signed}, nil

}

/**
 * Refresh a network JWT
 */

// The network token is the network's sign-in token: a by_jwt with no client.
// It lives 30 days like every token, and /auth/refresh renews only client
// tokens, so a network token renews here. The route is network only
// (api/route_authz.go): the router refuses a client token before this runs,
// because a client token must never obtain a network token. That is why
// /auth/refresh became client only (3b48aa3d).

type NetworkRefreshTokenResult = RefreshTokenResult

// the bounded outcomes of a network token refresh
const (
	networkRefreshRenewed       = "renewed"
	networkRefreshRefusedClient = "refused_client"
	networkRefreshRefusedApiKey = "refused_api_key"
	networkRefreshStateInvalid  = "state_invalid"
)

var networkRefreshCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "auth",
		Name:      "network_refreshes_total",
		Help:      "Network token refreshes (POST /auth/network-refresh) by bounded outcome",
	},
	[]string{"outcome"},
)

func init() {
	for _, outcome := range []string{
		networkRefreshRenewed,
		networkRefreshRefusedClient,
		networkRefreshRefusedApiKey,
		networkRefreshStateInvalid,
	} {
		networkRefreshCounter.WithLabelValues(outcome)
	}
	prometheus.MustRegister(networkRefreshCounter)
}

// What the renewal is asked for. A caller that sends no body asks for nothing.
type NetworkRefreshTokenArgs struct {
	// a limited sign-in for the presented one (session/limited_sign_in.go): the
	// same session and the same first time, refused what asks for a recent
	// sign-in. The presented one stays as it is. A limited one renews to a
	// limited one, whatever this says.
	Limited bool `json:"limited,omitempty"`
}

func NetworkRefreshToken(clientSession *session.ClientSession) (result *NetworkRefreshTokenResult, returnErr error) {
	return NetworkRefreshTokenAs(&NetworkRefreshTokenArgs{}, clientSession)
}

func NetworkRefreshTokenAs(args *NetworkRefreshTokenArgs, clientSession *session.ClientSession) (result *NetworkRefreshTokenResult, returnErr error) {
	// the network read and the renewal fail for a dependency as RefreshToken's
	// do, and are answered the same way
	defer recoverRefreshDependencyUnavailable("network refresh", &result, &returnErr)
	if clientSession.ByJwt.ClientId != nil || clientSession.ByJwt.DeviceId != nil {
		// the router refuses a client token first. This keeps the handler from
		// minting a network token for one whatever routes to it.
		networkRefreshCounter.WithLabelValues(networkRefreshRefusedClient).Inc()
		return &NetworkRefreshTokenResult{
			Error: &RefreshTokenError{
				Message: "A client token is not refreshed as a network token. Refresh it with /auth/refresh.",
			},
		}, nil
	}
	if clientSession.ApiKeyAuthenticated {
		// An API key does not expire. Its session holds the network identity
		// the key stands for, and signing that would turn a key that can be
		// removed into a token that outlives the removal.
		networkRefreshCounter.WithLabelValues(networkRefreshRefusedApiKey).Inc()
		return &NetworkRefreshTokenResult{
			Error: &RefreshTokenError{
				Message: "An API key does not expire and is not refreshed.",
			},
		}, nil
	}

	networkId := clientSession.ByJwt.NetworkId
	// the current name, not the one in the presented token, so a rename shows
	// on the next refresh
	network := model.GetNetwork(clientSession)
	signedIn := false
	if network != nil {
		if clientSession.ByJwt.MemberId != nil {
			// a team member's token: still that membership (TEAM-M6-02)
			signIn := model.ResolveNetworkSignIn(clientSession.Ctx, clientSession.ByJwt.UserId, networkId, server.NowUtc())
			signedIn = signIn != nil && signIn.MemberId != nil && *signIn.MemberId == *clientSession.ByJwt.MemberId
		} else {
			signedIn = network.AdminUserId != nil && *network.AdminUserId == clientSession.ByJwt.UserId
		}
	}
	if !signedIn {
		// the network was removed, changed admin, or lost the membership,
		// after the router's state check
		networkRefreshCounter.WithLabelValues(networkRefreshStateInvalid).Inc()
		return nil, fmt.Errorf("%d Not authorized.", http.StatusUnauthorized)
	}
	isPro := model.IsProFresh(clientSession.Ctx, &networkId)

	// keeps the presented token's create time, for the reason RefreshToken
	// does: the password reset that expires the presented token expires the
	// refreshed one too, whenever the reset commits
	runRefreshMintHook(clientSession)
	// a network token carries no client limit claim; its client tokens do
	var signed string
	var err error
	if args != nil && args.Limited {
		signed, err = session.RenewLimitedSessionCredential(clientSession, network.NetworkName, isPro)
	} else {
		signed, err = session.RenewSessionCredential(clientSession, network.NetworkName, isPro, nil)
	}
	if err != nil {
		if session.RenewalRefused(err) {
			// rotated or revoked after the router's state check: the 401
			// authentication gives the same token
			networkRefreshCounter.WithLabelValues(networkRefreshStateInvalid).Inc()
		}
		return nil, refreshRenewalError("network refresh", err)
	}
	networkRefreshCounter.WithLabelValues(networkRefreshRenewed).Inc()
	return &NetworkRefreshTokenResult{ByJwt: signed}, nil

}

type AddAuthArgs = model.AddAuthMethod
type AddAuthResult = model.AddAuthMethodResult

func AddAuth(args AddAuthArgs, clientSession *session.ClientSession) (*AddAuthResult, error) {
	result, err := model.AddAuth(args, clientSession)
	if err == nil && result != nil && result.Error != nil &&
		result.Error.Code == model.AddAuthErrorCodeSignInInUse &&
		model.IsPaidGuestNetwork(clientSession.Ctx, clientSession.ByJwt.NetworkId) {
		result.Error.Message = paidGuestSignInInUseMessage
	}
	return result, err
}

type RemoveAuthArgs struct {
	AuthType string `json:"auth_type"`
}

type RemoveAuthResult struct {
	Error *RemoveAuthError `json:"error,omitempty"`
}

type RemoveAuthError struct {
	Message string `json:"message"`
}

const removeAuthOwnerOnlyMessage = "Only the network's own sign-in can remove a sign-in method."

func RemoveAuth(args RemoveAuthArgs, clientSession *session.ClientSession) (*RemoveAuthResult, error) {
	// An API key or an application's token acts as the network but is not its
	// owner (accountOwnerSession). A guest's own token still may remove: a
	// guest that added sign-ins holds it until its next sign-in.
	if clientSession.ApiKeyAuthenticated || clientSession.UnsignedIdentity {
		return &RemoveAuthResult{Error: &RemoveAuthError{Message: removeAuthOwnerOnlyMessage}}, nil
	}
	err := model.RemoveAuth(clientSession.Ctx, clientSession.ByJwt.UserId, args.AuthType)
	if err != nil {
		// Every other refusal keeps the spec'd 200 + RemoveAuthResult.error
		// shape (bringyour.yml RemoveAuthResult), so the structured field stays
		// reachable. Peel the status prefix the model uses for the paths that
		// DO answer with a status, or the literal digits render in the client's
		// error toast.
		return &RemoveAuthResult{
			Error: &RemoveAuthError{
				Message: model.PeelStatusPrefix(err.Error()),
			},
		}, nil
	}
	return &RemoveAuthResult{}, nil
}
