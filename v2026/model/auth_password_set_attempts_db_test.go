package model

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Support inbox 10236 (monitor alert 229): a person who reached the sign-in
// attempt limit for their account at their address, reset the password with
// the emailed code and signed in at once was refused again for the limit's
// lookback, since the reset kept every failed sign-in and reset send before
// it, and the apps showed the refusal as "Something went wrong". The reset
// proves the account's address, so it clears the account's histories as a
// successful sign-in does, for every email and phone the account signs in
// with, and the sign-in that follows goes through.
func TestAuthPasswordSetClearsTheAccountsSignInAttempts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		userId := server.NewId()
		userAuth := Testing_CreateNetwork(ctx, networkId, "resetattempts", userId)
		// a phone the account also signs in with
		phone := "+1 415-555-0178"
		passwordSalt := createPasswordSalt()
		addUserAuth(
			&AddUserAuthArgs{
				UserId:       userId,
				UserAuth:     &phone,
				PasswordHash: computePasswordHashV1([]byte("password"), passwordSalt),
				PasswordSalt: passwordSalt,
				Verified:     true,
			},
			ctx,
		)
		normalPhone, _ := NormalUserAuthV1(&phone)

		clientSession := session.NewLocalClientSession(ctx, "198.51.100.243:443", nil)
		defer clientSession.Cancel()

		// the code is mailed first; its send counts as an attempt too
		reset, err := AuthPasswordResetCreateCode(
			AuthPasswordResetCreateCodeArgs{UserAuth: userAuth},
			clientSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, reset.ResetCode, nil)

		// wrong passwords until the account's limit at this address refuses,
		// and the phone's too
		limited := func(userAuth string) bool {
			for attempt := 0; attempt <= AttemptFailedCountThreshold; attempt++ {
				_, err := AuthLoginWithPassword(
					AuthLoginWithPasswordArgs{UserAuth: userAuth, Password: "synthetic-wrong-password"},
					clientSession,
				)
				if err != nil {
					var rateLimit *rateLimitError
					return asRateLimitError(err, &rateLimit)
				}
			}
			return false
		}
		if !limited(userAuth) {
			t.Fatal("the account's attempt limit never refused the email")
		}
		if !limited(*normalPhone) {
			t.Fatal("the account's attempt limit never refused the phone")
		}

		const newPassword = "synthetic-new-password"
		result, err := AuthPasswordSet(
			AuthPasswordSetArgs{ResetCode: *reset.ResetCode, Password: newPassword},
			clientSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Error, nil)

		// the sign-in that follows the reset goes through, with the email and
		// with the phone
		for _, signIn := range []string{userAuth, *normalPhone} {
			login, err := AuthLoginWithPassword(
				AuthLoginWithPasswordArgs{UserAuth: signIn, Password: newPassword},
				clientSession,
			)
			if err != nil {
				t.Fatalf("the sign-in after the reset was refused: %v", err)
			}
			if login.Network == nil || login.Network.ByJwt == nil {
				t.Fatalf("the sign-in after the reset did not sign in: %+v", login)
			}
		}
	})
}

// Whether err is the attempt limit's refusal, set into target.
func asRateLimitError(err error, target **rateLimitError) bool {
	rateLimit, ok := err.(*rateLimitError)
	if ok {
		*target = rateLimit
	}
	return ok
}
