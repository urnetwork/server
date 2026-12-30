package model

// The password an app sends again with its sign-up's code, against the
// database. The root cause: a code is bound to the client network that proved
// the password, so a person who signed up on Wi-Fi and entered the code on
// mobile data was a stranger to their own account, and the password they had
// just chosen was retired without a word.

import (
	"context"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// POST /auth/verify with the password sent again.
func verifyPasswordTestEnter(clientSession *session.ClientSession, userAuth string, code string, password string) (*AuthVerifyResult, error) {
	return AuthVerify(AuthVerifyArgs{UserAuth: userAuth, VerifyCode: code, Password: password}, clientSession)
}

func verifyPasswordTestVerified(t testing.TB, clientSession *session.ClientSession, userAuth string, code string, password string) *AuthVerifyResult {
	t.Helper()
	result, err := verifyPasswordTestEnter(clientSession, userAuth, code, password)
	if err != nil || result == nil || result.Error != nil || result.Network == nil {
		t.Fatalf("the right code did not sign in: %+v %v", result, err)
	}
	return result
}

// The person who signed up enters the code from another network, their app
// sending the password again: they keep it, and their account stays as they made
// it. Also after asking for the code again from there.
func TestVerifyCodeFromAnotherNetworkWithTheSignUpPasswordKeepsIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		password := "own-password"
		for i, resend := range []bool{false, true} {
			userAuth := emailClaimTestAddress("moved")
			wifi := emailClaimTestSession(ctx, 10*i+1, nil)
			mobile := emailClaimTestSession(ctx, 10*i+2, nil)
			networkId, userId := emailClaimSignUp(t, ctx, wifi, userAuth, password)
			code := emailClaimProvenCode(t, wifi, userAuth, &userId)
			if resend {
				code = emailClaimCode(t, ctx, mobile, userAuth)
			}

			result := verifyPasswordTestVerified(t, mobile, userAuth, code, password)
			if result.PasswordRetired || !result.NewAccount {
				t.Fatalf("resend %t: the sign-up was not completed as its own: %+v", resend, result)
			}
			if emailClaimSignedNetworkId(t, ctx, result.Network.ByJwt) != networkId {
				t.Fatalf("resend %t: signed in to another network", resend)
			}
			if signIn := emailClaimPasswordSignIn(t, emailClaimTestSession(ctx, 10*i+3, nil), userAuth, password); !emailClaimSignedIn(signIn) {
				t.Fatalf("resend %t: the password sent with the code stopped working: %+v", resend, signIn)
			}
		}
	})
}

// A wrong password beside a right code is answered as none is: the verifier is
// signed in, the sign-up's password is retired, and the answer says so.
func TestVerifyCodeWithAWrongPasswordIsAnsweredAsWithNone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		password := "claimant-password"
		for i, sent := range []string{"", "mistyped-password"} {
			userAuth := emailClaimTestAddress("wrong")
			claimant := emailClaimTestSession(ctx, 10*i+1, nil)
			_, userId := emailClaimSignUp(t, ctx, claimant, userAuth, password)
			code := emailClaimProvenCode(t, claimant, userAuth, &userId)

			result := verifyPasswordTestVerified(t, emailClaimTestSession(ctx, 10*i+2, nil), userAuth, code, sent)
			if !result.PasswordRetired || !result.NewAccount {
				t.Fatalf("password %q: %+v, want a retired password of a new account", sent, result)
			}
			if signIn := emailClaimPasswordSignIn(t, claimant, userAuth, password); emailClaimSignedIn(signIn) {
				t.Fatalf("password %q: the sign-up's password still signs in", sent)
			}
		}
	})
}

// On the network of the sign-up the password sent along decides nothing: a wrong
// one retires nothing.
func TestVerifyCodeOnTheSignUpsNetworkIgnoresThePasswordSent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		userAuth := emailClaimTestAddress("stayed")
		password := "own-password"
		own := emailClaimTestSession(ctx, 1, nil)
		_, userId := emailClaimSignUp(t, ctx, own, userAuth, password)
		code := emailClaimProvenCode(t, own, userAuth, &userId)
		if result := verifyPasswordTestVerified(t, own, userAuth, code, "mistyped-password"); result.PasswordRetired {
			t.Fatalf("the password was retired on the sign-up's own network: %+v", result)
		}
		if signIn := emailClaimPasswordSignIn(t, emailClaimTestSession(ctx, 2, nil), userAuth, password); !emailClaimSignedIn(signIn) {
			t.Fatalf("the sign-up's own password stopped working: %+v", signIn)
		}
	})
}

// Somebody else signed up with my address and a password I don't know. The code
// reaches me, and my app sends the password I chose: the account is mine, and
// nothing the other person set on it works.
func TestVerifyCodeOfAnothersSignUpOnMyAddressEndsTheirPassword(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		userAuth := emailClaimTestAddress("mine")
		theirPassword := "their-own-password"
		myPassword := "my-chosen-password"
		networkId, userId := emailClaimSignUp(t, ctx, emailClaimTestSession(ctx, 1, nil), userAuth, theirPassword)
		theirs := session.NewByJwt(networkId, userId, "theirs", false, false)
		_, err := session.MintNetworkSession(ctx, theirs, "password")
		server.Raise(err)
		apiKey, err := CreateApiKey(&CreateApiKeyArgs{Name: "theirs"}, emailClaimTestSession(ctx, 1, theirs))
		if err != nil || apiKey.Error != nil {
			t.Fatalf("api key: %+v %v", apiKey, err)
		}

		me := emailClaimTestSession(ctx, 2, nil)
		result := verifyPasswordTestVerified(t, me, userAuth, emailClaimCode(t, ctx, me, userAuth), myPassword)
		if !result.PasswordRetired {
			t.Fatalf("the answer does not say that the account has no password: %+v", result)
		}
		for _, password := range []string{theirPassword, myPassword} {
			if signIn := emailClaimPasswordSignIn(t, emailClaimTestSession(ctx, 3, nil), userAuth, password); emailClaimSignedIn(signIn) || signIn.VerificationRequired != nil {
				t.Fatalf("a password signs in to the account that changed hands: %+v", signIn)
			}
		}
		if count := countRows(ctx, `SELECT COUNT(*) FROM account_api_key WHERE network_id = $1`, networkId); count != 0 {
			t.Fatalf("%d API keys of the other person remain", count)
		}
	})
}

// A password sent with the code counts as a sign-in does: with the sign-ins of
// its network spent it is refused before it is compared, right or wrong, with
// the same words and wait. The code stays live, so the person verifies later
// and keeps the password.
func TestVerifyCodePasswordSpendsTheSignInsLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		userAuth := emailClaimTestAddress("spent")
		password := "own-password"
		wifi := emailClaimTestSession(ctx, 1, nil)
		mobile := emailClaimTestSession(ctx, 2, nil)
		_, userId := emailClaimSignUp(t, ctx, wifi, userAuth, password)
		code := emailClaimProvenCode(t, wifi, userAuth, &userId)

		for range AttemptFailedCountThreshold - 1 {
			emailClaimPasswordSignIn(t, mobile, userAuth, "mistyped-password")
		}
		for _, sent := range []string{password, "mistyped-password"} {
			_, err := verifyPasswordTestEnter(mobile, userAuth, code, sent)
			verifyCodeTestRequireRefusal(t, err, AttemptLookback, "Too many recent sign-in attempts for this account")
		}
		if result := verifyPasswordTestVerified(t, emailClaimTestSession(ctx, 3, nil), userAuth, code, password); result.PasswordRetired {
			t.Fatalf("the refused tries retired the password: %+v", result)
		}
		if signIn := emailClaimPasswordSignIn(t, emailClaimTestSession(ctx, 4, nil), userAuth, password); !emailClaimSignedIn(signIn) {
			t.Fatalf("the password was not kept: %+v", signIn)
		}
	})
}

// A right code that a wrong password leaves live is no way to try passwords
// without end: it gives back no sign-in try, whether it is entered with a
// password or without one in between. The code stays live here because the
// account holds another verified address and the code followed a password
// sign-in elsewhere.
func TestVerifyCodeThatStaysLiveBuysNoPasswords(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		userAuth := emailClaimTestAddress("guesses")
		password := "own-password"
		claimant := emailClaimTestSession(ctx, 1, nil)
		networkId, userId := emailClaimSignUp(t, ctx, claimant, userAuth, password)
		phone := verifyCodeTestPhone()
		normalPhone, _ := NormalUserAuth(phone)
		emailClaimAddAuth(t, ctx, session.NewByJwt(networkId, userId, "guesses", false, false), phone, "phone-password")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_user_auth_password SET verified = true WHERE user_id = $1 AND user_auth = $2`,
				userId,
				normalPhone,
			))
		})
		code := emailClaimProvenCode(t, claimant, userAuth, &userId)

		guesser := emailClaimTestSession(ctx, 2, nil)
		stillLive := func(sent string) {
			t.Helper()
			result, err := verifyPasswordTestEnter(guesser, userAuth, code, sent)
			if err != nil || result.Network != nil || result.Error == nil || result.Error.Message != AuthVerifySignInAgainMessage {
				t.Fatalf("a code that stays live was answered %+v %v", result, err)
			}
		}
		for range AttemptFailedCountThreshold - 1 {
			stillLive("mistyped-password")
			stillLive("")
		}
		_, err := verifyPasswordTestEnter(guesser, userAuth, code, password)
		verifyCodeTestRequireRefusal(t, err, AttemptLookback, "Too many recent sign-in attempts for this account")

		if result := verifyPasswordTestVerified(t, emailClaimTestSession(ctx, 3, nil), userAuth, code, password); result.PasswordRetired {
			t.Fatalf("the right password did not keep the sign-up: %+v", result)
		}
	})
}

// An address added to an account later takes no password with its code: a
// stranger to the account who knows it is told what a stranger was told before,
// and the address is released.
func TestVerifyCodeOfAnAddedAddressIgnoresThePasswordSent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, _, _, byJwt := emailClaimSeedphraseAccount(t, ctx)
		userAuth := emailClaimTestAddress("added")
		password := "added-password"
		emailClaimAddAuth(t, ctx, byJwt, userAuth, password)

		stranger := emailClaimTestSession(ctx, 2, nil)
		result, err := verifyPasswordTestEnter(stranger, userAuth, emailClaimCode(t, ctx, stranger, userAuth), password)
		if err != nil || result.Network != nil || result.PasswordRetired || result.Error == nil || result.Error.Message != AuthVerifyReleasedMessage {
			t.Fatalf("the added address was answered %+v %v", result, err)
		}
	})
}
