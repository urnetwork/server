package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A verification or password reset code asked for again while the user's code
// is live is sent again, not replaced (owner 2026-12-11, "Accept all
// recommendations", idempotency item 11). A request repeated without an
// idempotency key, by a transport resend or a caller's retry, and a person who
// asks again because the first message is slow, get the code they were
// already sent: every message carries a code that works, where the second
// used to void the code in the first.
//
// A live code is sent again only where a new code would be the same code to
// its reader: sent to the same address, and, for a verification code, of the
// kind asked for (`use_numeric`) and carrying the password proof a new code
// would carry (auth_verify_code_binding.go). It must also have
// ResendMinRemaining of its life left. Otherwise a new code replaces it, as
// every request did before. A code sent again keeps its send time, so it ends
// when it would have, and its tries (auth_verify_code_limit.go), so asking
// again gives no more guesses at it.
//
// Sending a code again spends what a new code spends: the auth attempt limit,
// the address's daily budget and its domain's (spendUserAuthCodeSendInTx).
// Those budgets bound the messages an address is sent, and a message with the
// code already sent fills an inbox as much as one with a new code; exempting
// it would let anyone mail an address its live code without end.
//
// The sends of a user run one after another under its send lock
// (lockUserAuthCodeSendsInTx), so each reads the code the one before it left:
// two copies of one request sent together send one code twice.

// The lifetimes of the codes mailed or texted to an email or phone, and when a
// live one is sent again.
type UserAuthCodeSettings struct {
	// How long a verification code verifies after it is sent (AuthVerify), and
	// how long its tries are counted.
	VerifyCodeTimeout time.Duration
	// How long a password reset code resets after it is sent (AuthPasswordSet).
	ResetCodeTimeout time.Duration
	// The least of a live code's life left for it to be sent again. A code
	// with less left is replaced, so nobody is sent a code about to end: an
	// hour covers an email that greylisting holds for many minutes and the
	// time to enter the code, and a code of four hours is sent again for its
	// first three. Non-positive sends a live code again until it ends; at
	// least a code's timeout sends none again.
	ResendMinRemaining time.Duration
}

// Returns a new instance every call.
func DefaultUserAuthCodeSettings() *UserAuthCodeSettings {
	return &UserAuthCodeSettings{
		VerifyCodeTimeout:  4 * time.Hour,
		ResetCodeTimeout:   4 * time.Hour,
		ResendMinRemaining: time.Hour,
	}
}

// The age up to which a live code that lives timeout is sent again; not
// positive when none is.
func (self *UserAuthCodeSettings) resendAge(timeout time.Duration) time.Duration {
	return timeout - max(self.ResendMinRemaining, 0)
}

// The code to send again for a request for a verification code of codeType to
// userAuth, or false when a new code is to replace the user's live codes.
// passwordClientKey is the client network a new code would be bound to
// (AuthVerifyCreateCode), or nil. The user's newest live code is read in the
// caller's transaction, under the user's send lock.
//
// A code bound to a client network's password proof is sent again for a
// request that proves none: what a code proves is decided where it is
// verified, by the client network there, so the request changes nothing it
// proves. One without the proof a new code would carry is replaced, so the
// person who proved the password keeps it when they verify.
func resendVerifyCodeInTx(
	ctx context.Context,
	tx server.PgTx,
	userId server.Id,
	userAuth string,
	codeType VerifyCodeType,
	passwordClientKey *[32]byte,
	settings *UserAuthCodeSettings,
) (verifyCode string, ok bool) {
	resendAge := settings.resendAge(settings.VerifyCodeTimeout)
	if resendAge <= 0 {
		return "", false
	}
	var userAuthVerifyId server.Id
	found := false
	result, err := tx.Query(
		ctx,
		`
			SELECT user_auth_verify_id, verify_code
			FROM user_auth_verify
			WHERE
				user_id = $1 AND
				used = false AND
				now() - INTERVAL '1 seconds' * $2 <= verify_time
			ORDER BY verify_time DESC, user_auth_verify_id
			LIMIT 1
		`,
		userId,
		int(resendAge/time.Second),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&userAuthVerifyId, &verifyCode))
			found = true
		}
	})
	if !found || !verifyCodeIsOfType(verifyCode, codeType) {
		return "", false
	}
	binding, _ := classifyVerifyCode(userAuthVerifyId, userId, verifyCode, userAuth, nil, passwordClientKey)
	switch binding {
	case verifyCodeBoundAddressPassword:
		return verifyCode, true
	case verifyCodeBoundAddress:
		return verifyCode, passwordClientKey == nil
	default:
		// sent to another address, or before codes were bound
		return "", false
	}
}

// The keyed hash of the address a password reset code is sent to, which the
// code's row keeps while the code lives (user_auth_reset.user_auth_hash,
// server/user_auth_reset_address_schema.go): the hash the address's code
// budgets are recorded under (userAuthCodeSendBudgetId), so the table holds no
// email or phone. A reset code resets the account whichever of its addresses
// it went to, so the hash proves nothing at the reset. It keeps a code to the
// address it was sent to: a request for another address gets a new code and
// voids this one, so a person who asks at their phone to get away from a
// mailbox someone else reads is not sent the mailbox's code. A code issued
// before the column keeps none, and is replaced, as every code was before.
func resetCodeAddressHash(userAuth string) server.Id {
	return userAuthCodeSendBudgetId(userAuth)
}

// The code to send again for a request for a password reset code to userAuth,
// or false when a new code is to replace the user's live codes. The user's
// newest live code is read in the caller's transaction, under the user's send
// lock, and is sent again only to the address it was sent to.
func resendResetCodeInTx(
	ctx context.Context,
	tx server.PgTx,
	userId server.Id,
	userAuth string,
	settings *UserAuthCodeSettings,
) (resetCode string, ok bool) {
	resendAge := settings.resendAge(settings.ResetCodeTimeout)
	if resendAge <= 0 {
		return "", false
	}
	var sentTo *server.Id
	found := false
	result, err := tx.Query(
		ctx,
		`
			SELECT reset_code, user_auth_hash
			FROM user_auth_reset
			WHERE
				user_id = $1 AND
				used = false AND
				now() - INTERVAL '1 seconds' * $2 <= reset_time
			ORDER BY reset_time DESC, user_auth_reset_id DESC
			LIMIT 1
		`,
		userId,
		int(resendAge/time.Second),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&resetCode, &sentTo))
			found = true
		}
	})
	if !found || sentTo == nil || *sentTo != resetCodeAddressHash(userAuth) {
		return "", false
	}
	return resetCode, true
}
