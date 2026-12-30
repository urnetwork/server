package model

// The attempt limits of an account at one client address
// (auth_model_attempt.go), through what the sign-in, sign-up and reset screens
// call, every step from the person's own address. The root cause: the sign-ins,
// the codes asked for and the codes entered shared one count of five in five
// minutes, so the steps of one ordinary sign-in spent it before its last. The
// right code was refused with a 429 after one resend or one mistyped code, and
// a reset code after three mistyped passwords. Each kind has its own count now,
// with the limit unchanged.

import (
	"context"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

const attemptKindsTestPassword = "attempt-kinds-password"

// The steps of the screens, each failing the test unless it is answered.
type attemptKindsTestScreens struct {
	t             testing.TB
	ctx           context.Context
	clientSession *session.ClientSession
	userAuth      string
}

func newAttemptKindsTestScreens(t testing.TB, ctx context.Context, network int, prefix string) *attemptKindsTestScreens {
	return &attemptKindsTestScreens{
		t:             t,
		ctx:           ctx,
		clientSession: emailClaimTestSession(ctx, network, nil),
		userAuth:      emailClaimTestAddress(prefix),
	}
}

// The first step: the email or phone alone.
func (self *attemptKindsTestScreens) lookUp() {
	self.t.Helper()
	if _, err := AuthLogin(AuthLoginArgs{UserAuth: &self.userAuth}, self.clientSession); err != nil {
		self.t.Fatalf("the look up of the address was refused: %v", err)
	}
}

func (self *attemptKindsTestScreens) signUp() (userId server.Id) {
	self.t.Helper()
	_, userId = emailClaimSignUp(self.t, self.ctx, self.clientSession, self.userAuth, attemptKindsTestPassword)
	return
}

// A verification code, as the sign-up, the password sign-in and a resend send
// one.
func (self *attemptKindsTestScreens) sendCode(passwordUserId *server.Id) string {
	self.t.Helper()
	code, err := verifyCodeTestSend(self.clientSession, self.userAuth, VerifyCodeNumeric, passwordUserId)
	if err != nil {
		self.t.Fatalf("the code was not sent: %v", err)
	}
	return code
}

func (self *attemptKindsTestScreens) enterCode(code string) (*AuthVerifyResult, error) {
	return verifyCodeTestTry(self.clientSession, self.userAuth, code)
}

// The account was made and its address verified earlier, from another address.
func (self *attemptKindsTestScreens) verifiedElsewhere() {
	self.t.Helper()
	elsewhere := emailClaimTestSession(self.ctx, 2, nil)
	_, userId := emailClaimSignUp(self.t, self.ctx, elsewhere, self.userAuth, attemptKindsTestPassword)
	code := emailClaimProvenCode(self.t, elsewhere, self.userAuth, &userId)
	if result := emailClaimVerify(self.t, elsewhere, self.userAuth, code); result.Network == nil {
		self.t.Fatalf("the account was not verified: %+v", result)
	}
}

func (self *attemptKindsTestScreens) requireVerified(code string) {
	self.t.Helper()
	result, err := self.enterCode(code)
	if err != nil {
		self.t.Fatalf("the right code was refused: %v", err)
	}
	if result.Error != nil || result.Network == nil {
		self.t.Fatalf("the right code did not verify: %+v", result)
	}
}

// Someone who left a sign-up before its code signs in with the password, asks
// for the code once more and enters it once: the fifth step from their address.
func TestAuthVerifyTakesTheRightCodeAfterAResend(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		screens := newAttemptKindsTestScreens(t, ctx, 1, "resend")
		// the sign-up was made earlier, from another address
		emailClaimSignUp(t, ctx, emailClaimTestSession(ctx, 2, nil), screens.userAuth, attemptKindsTestPassword)

		screens.lookUp()
		signIn := emailClaimPasswordSignIn(t, screens.clientSession, screens.userAuth, attemptKindsTestPassword)
		if signIn.VerificationRequired == nil {
			t.Fatalf("the sign-in did not ask for the code: %+v", signIn)
		}
		screens.sendCode(signIn.VerificationRequired.PasswordUserId)
		screens.requireVerified(screens.sendCode(nil))
	})
}

// Someone who signs up mistypes the code once and then enters the right one:
// the fifth step from their address.
func TestAuthVerifyTakesTheRightCodeAfterAMistypedOne(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		screens := newAttemptKindsTestScreens(t, ctx, 1, "mistyped")

		screens.lookUp()
		userId := screens.signUp()
		code := screens.sendCode(&userId)
		result, err := screens.enterCode(verifyCodeTestWrongGuess(code, 0))
		if err != nil || result.Error == nil || result.Error.Message != "Invalid code." {
			t.Fatalf("the mistyped code was answered %+v, %v", result, err)
		}
		screens.requireVerified(code)
	})
}

// Someone who mistypes the password three times asks for a reset code: the
// fifth step from their address.
func TestAuthPasswordResetSendsACodeAfterMistypedPasswords(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		screens := newAttemptKindsTestScreens(t, ctx, 1, "forgot")
		screens.verifiedElsewhere()

		screens.lookUp()
		for range 3 {
			signIn := emailClaimPasswordSignIn(t, screens.clientSession, screens.userAuth, "mistyped-password")
			if signIn.Error == nil {
				t.Fatalf("a mistyped password was answered %+v", signIn)
			}
		}
		result, err := AuthPasswordResetCreateCode(AuthPasswordResetCreateCodeArgs{UserAuth: screens.userAuth}, screens.clientSession)
		if err != nil {
			t.Fatalf("the reset code was refused: %v", err)
		}
		if result.ResetCode == nil {
			t.Fatalf("no reset code was made: %+v", result)
		}
	})
}

// Each kind is still held to the limit at one address: the fifth attempt of a
// kind in five minutes is refused. A verification and a reset code sent are one
// kind, and the right code is refused as the wrong ones are once the codes
// entered have reached the limit.
func TestAuthAttemptKindsKeepTheirLimits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		const refusal = "Too many recent sign-in attempts for this account"
		screens := newAttemptKindsTestScreens(t, ctx, 1, "limits")
		// a reset code is sent only to a verified address
		screens.verifiedElsewhere()

		// the last code sent, which the codes entered are tried against
		code := ""
		for _, kind := range []struct {
			name    string
			attempt func(i int) error
		}{
			{"sign-in", func(i int) error {
				_, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: screens.userAuth, Password: "mistyped-password"}, screens.clientSession)
				return err
			}},
			{"code sent", func(i int) (err error) {
				if i%2 == 1 {
					_, err = AuthPasswordResetCreateCode(AuthPasswordResetCreateCodeArgs{UserAuth: screens.userAuth}, screens.clientSession)
					return
				}
				sentCode, err := verifyCodeTestSend(screens.clientSession, screens.userAuth, VerifyCodeNumeric, nil)
				if err == nil {
					code = sentCode
				}
				return
			}},
			{"code entered", func(i int) error {
				guess := code
				if i < AttemptFailedCountThreshold-1 {
					guess = verifyCodeTestWrongGuess(code, i)
				}
				_, err := screens.enterCode(guess)
				return err
			}},
		} {
			for i := range AttemptFailedCountThreshold - 1 {
				if err := kind.attempt(i); err != nil {
					t.Fatalf("%s: attempt %d was refused: %v", kind.name, i+1, err)
				}
			}
			verifyCodeTestRequireRefusal(t, kind.attempt(AttemptFailedCountThreshold-1), AttemptLookback, refusal)
		}
	})
}

// A verification proves the address, so it gives back what the account's
// attempts of every kind spent, as a sign-in does.
func TestAuthVerifyGivesBackEveryAttemptKind(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		screens := newAttemptKindsTestScreens(t, ctx, 1, "given-back")
		emailClaimSignUp(t, ctx, emailClaimTestSession(ctx, 2, nil), screens.userAuth, attemptKindsTestPassword)

		// every kind short of its limit, before and after
		attempts := func(name string) (code string) {
			for i := range AttemptFailedCountThreshold - 2 {
				_, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: screens.userAuth, Password: "mistyped-password"}, screens.clientSession)
				if err != nil {
					t.Fatalf("%s: sign-in %d was refused: %v", name, i+1, err)
				}
			}
			for i := range 2 {
				sentCode, err := verifyCodeTestSend(screens.clientSession, screens.userAuth, VerifyCodeNumeric, nil)
				if err != nil {
					t.Fatalf("%s: code %d was not sent: %v", name, i+1, err)
				}
				code = sentCode
			}
			for i := range AttemptFailedCountThreshold - 2 {
				if _, err := screens.enterCode(verifyCodeTestWrongGuess(code, i)); err != nil {
					t.Fatalf("%s: code entered %d was refused: %v", name, i+1, err)
				}
			}
			return
		}
		screens.requireVerified(attempts("before"))
		screens.requireVerified(attempts("after"))
	})
}

// The account's limit from anywhere is one for all kinds, so counting them apart
// at an address gives no account more tries in all: every kind, from an address
// of its own each time, spends the same limit.
func TestAuthAttemptKindsShareTheAccountsLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		userAuth := emailClaimTestAddress("shared")
		now := server.NowUtc()
		attempt := func(network int, kind userAuthAttemptKind) (UserAuthAttemptId, bool) {
			settings := defaultUserAuthAttemptSettings()
			settings.kind = kind
			settings.globalLimit = 2 * len(userAuthAttemptKinds)
			return userAuthAttemptAt(&userAuth, emailClaimTestSession(ctx, network, nil), now, settings)
		}

		network := 0
		spend := func(count int) (last UserAuthAttemptId) {
			for i := range count {
				network += 1
				kind := userAuthAttemptKinds[i%len(userAuthAttemptKinds)]
				attemptId, allow := attempt(network, kind)
				if !allow {
					t.Fatalf("attempt %d (%q) was refused", i+1, kind)
				}
				last = attemptId
			}
			return
		}
		last := spend(2*len(userAuthAttemptKinds) - 1)
		for _, kind := range userAuthAttemptKinds {
			network += 1
			if _, allow := attempt(network, kind); allow {
				t.Fatalf("the account's limit was reached, and another attempt (%q) was allowed", kind)
			}
		}
		// a success gives the account's limit back to every kind
		SetUserAuthAttemptSuccess(ctx, last, true)
		spend(2*len(userAuthAttemptKinds) - 1)
	})
}
