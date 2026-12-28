package model

// The password a sign-up's app sends again with the code
// (AuthVerifyArgs.Password).
//
// The code of a sign-up is bound to the client network the sign-up came from
// (auth_verify_code_binding.go). A person who signs up on Wi-Fi and enters the
// code on mobile data was a stranger to the account they had just made: it was
// handed to them as the verifier, and the password they had just chosen was
// retired. The app holds that password until the code is answered and sends it
// with the code. The right one proves the same person wherever they are, as the
// network does: the password and the sign-up are kept.
//
// The rule it stands beside is unchanged. Whoever enters a code without the
// password, or with a wrong one, gets the outcome and the answer they got
// before, so nobody keeps a password on an address they signed up but don't
// control, and a wrong password isn't told apart from none.
//
// A right code with a password is a try of that password, so it is counted as
// a password sign-in is (UserAuthAttempt), with the same refusal, and before
// the password is compared. A right code that stays live gives no sign-in tries
// back (AuthVerify).
//
// Only a sign-up's own address takes it. An address added to an account later
// is verified by a signed-in caller or after a password sign-in, as before.

import (
	"crypto/subtle"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// What the password sent with a code proved: the hash of the sign-in it
// matched, nil for nothing.
type signUpPasswordProof struct {
	passwordHash []byte
}

// Whether the proof holds for the address, read and locked in the
// verification's transaction: it is the one the account was signed up with, and
// its password is still the one that was compared.
func (self signUpPasswordProof) proves(hold *userAuthHold) bool {
	return hold.signUp() &&
		0 < len(self.passwordHash) &&
		subtle.ConstantTimeCompare(self.passwordHash, hold.passwordHash) == 1
}

// Whether a password sent with the code decides anything: not where there is
// none, and not where the code already proves it for the caller's network, so a
// person who stays on one network spends no sign-in try.
func signUpPasswordDecides(
	password string,
	code liveVerifyCode,
	userId server.Id,
	verifyCode string,
	userAuth string,
	clientKey *[32]byte,
) bool {
	if password == "" {
		return false
	}
	binding, _ := classifyVerifyCode(code.userAuthVerifyId, userId, verifyCode, userAuth, nil, clientKey)
	return binding != verifyCodeBoundAddressPassword
}

// Compares password with the one of the unverified sign-in at userAuth, as a
// password sign-in does: the attempt is counted first, and one past the limits
// is refused as the sign-in is, with the code still live. A wrong password
// proves nothing and is no error. The hash is computed outside the
// verification's transaction, which reads the row again (proves).
func proveSignUpPassword(
	clientSession *session.ClientSession,
	userId server.Id,
	userAuth string,
	password string,
) (proof signUpPasswordProof, returnErr error) {
	userAuthAttemptId, allow := UserAuthAttempt(&userAuth, clientSession)
	if !allow {
		return signUpPasswordProof{}, userAuthAttemptId.refusal(&userAuth)
	}

	var passwordHash []byte
	var passwordSalt []byte
	server.Db(clientSession.Ctx, func(conn server.PgConn) {
		passwordHash = nil
		passwordSalt = nil
		result, err := conn.Query(
			clientSession.Ctx,
			`
				SELECT password_hash, password_salt
				FROM network_user_auth_password
				WHERE user_id = $1 AND user_auth = $2 AND NOT verified
			`,
			userId,
			userAuth,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&passwordHash, &passwordSalt))
			}
		})
	})
	if len(passwordHash) == 0 {
		return signUpPasswordProof{}, nil
	}
	if subtle.ConstantTimeCompare(passwordHash, computePasswordHashV1([]byte(password), passwordSalt)) != 1 {
		return signUpPasswordProof{}, nil
	}
	return signUpPasswordProof{passwordHash: passwordHash}, nil
}
