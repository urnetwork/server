package model

// A verification or password reset code asked for again while the user's code
// is live is sent again (auth_code_resend.go, idempotency item 11). The tests
// drive the real model paths against the database and Redis, and move a
// code's send time back to reach the end of its life instead of waiting for
// it. Besides the settings they read the ages from, and the address column
// of the reset codes that TestResetCodeKeepsItsAddressOnlyWhileItLives reads,
// they use only what the code before the change has, and they fail there:
// every request minted a new code and voided the code the message before it
// carried.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Moves the send time of every code of userId in table, user_auth_verify or
// user_auth_reset, back by age.
func authCodeResendTestAge(ctx context.Context, table string, userId server.Id, age time.Duration) {
	timeColumn := "verify_time"
	if table == "user_auth_reset" {
		timeColumn = "reset_time"
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			fmt.Sprintf(`UPDATE %[1]s SET %[2]s = %[2]s - INTERVAL '1 seconds' * $2 WHERE user_id = $1`, table, timeColumn),
			userId,
			int(age/time.Second),
		))
	})
}

// The codes of userId in table that are not used.
func authCodeResendTestLive(ctx context.Context, table string, userId server.Id) []string {
	codeColumn := "verify_code"
	if table == "user_auth_reset" {
		codeColumn = "reset_code"
	}
	codes := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, fmt.Sprintf(`SELECT %s FROM %s WHERE user_id = $1 AND NOT used`, codeColumn, table), userId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var code string
				server.Raise(result.Scan(&code))
				codes = append(codes, code)
			}
		})
	})
	return codes
}

// A password reset code as /auth/password-reset sends one.
func authCodeResendTestReset(t testing.TB, clientSession *session.ClientSession, userAuth string) string {
	t.Helper()
	result, err := AuthPasswordResetCreateCode(AuthPasswordResetCreateCodeArgs{UserAuth: userAuth}, clientSession)
	if err != nil || result == nil || result.ResetCode == nil {
		t.Fatalf("reset code for %s: result=%+v err=%v", userAuth, result, err)
	}
	return *result.ResetCode
}

// Whether resetCode sets a new password.
func authCodeResendTestResets(clientSession *session.ClientSession, resetCode string) bool {
	result, err := AuthPasswordSet(AuthPasswordSetArgs{ResetCode: resetCode, Password: "synthetic-new-password"}, clientSession)
	return err == nil && result != nil && result.Error == nil
}

// A verification code asked for again while it is live is sent again: a copy
// of the sign-up's send, and a request from another client network, get the
// code the sign-up's message carried, which stays the one live code, and that
// code verified on the sign-up's network completes the sign-up and keeps its
// password. Before, each request mailed a new code and voided the one before
// it. Both kinds of code: an email's eight hex digits and a phone's six digits
// (`use_numeric`).
func TestVerifyCodeAskedForAgainWhileLiveIsSentAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sources := &verifyCodeTestSources{ctx: ctx}
		password := "own-password"
		for _, c := range []struct {
			userAuth string
			codeType VerifyCodeType
		}{
			{userAuth: emailClaimTestAddress("resent"), codeType: VerifyCodeDefault},
			{userAuth: verifyCodeTestPhone(), codeType: VerifyCodeNumeric},
		} {
			// the sign-up's network makes four attempts with the address, all
			// the auth attempt limit lets it make in five minutes: the
			// sign-up, two sends and the verification
			own := sources.session(nil)
			_, userId := emailClaimSignUp(t, ctx, own, c.userAuth, password)
			send := func(clientSession *session.ClientSession, passwordUserId *server.Id) string {
				code, err := verifyCodeTestSend(clientSession, c.userAuth, c.codeType, passwordUserId)
				if err != nil {
					t.Fatalf("%s: the code was not sent: %v", c.userAuth, err)
				}
				return code
			}

			first := send(own, &userId)
			if copied := send(own, &userId); copied != first {
				t.Fatalf("%s: a copy of the sign-up's send mailed another code", c.userAuth)
			}
			if elsewhere := send(sources.session(nil), nil); elsewhere != first {
				t.Fatalf("%s: a request from another client network mailed another code", c.userAuth)
			}
			if live := authCodeResendTestLive(ctx, "user_auth_verify", userId); len(live) != 1 || live[0] != first {
				t.Fatalf("%s: %d live codes, want the one sent three times", c.userAuth, len(live))
			}

			result := emailClaimVerify(t, own, c.userAuth, first)
			if result.Error != nil || result.Network == nil || !result.NewAccount {
				t.Fatalf("%s: the first message's code did not complete the sign-up: %+v", c.userAuth, result)
			}
			if signIn := emailClaimPasswordSignIn(t, sources.session(nil), c.userAuth, password); !emailClaimSignedIn(signIn) {
				t.Fatalf("%s: the sign-up's password stopped working: %+v", c.userAuth, signIn)
			}
		}
	})
}

// A password reset code asked for again while it is live is sent again, from
// any client network: the code the first message carried stays the one live
// code, and it resets the password. Before, each request mailed a new code
// and voided the one before it.
func TestPasswordResetAskedForAgainWhileLiveIsSentAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sources := &verifyCodeTestSources{ctx: ctx}
		networkId := server.NewId()
		userId := server.NewId()
		userAuth := Testing_CreateNetwork(ctx, networkId, emailClaimTestName("resent"), userId)

		first := authCodeResendTestReset(t, sources.session(nil), userAuth)
		for i := range 2 {
			if again := authCodeResendTestReset(t, sources.session(nil), userAuth); again != first {
				t.Fatalf("request %d mailed another reset code", i+2)
			}
		}
		if live := authCodeResendTestLive(ctx, "user_auth_reset", userId); len(live) != 1 || live[0] != first {
			t.Fatalf("%d live reset codes, want the one sent three times", len(live))
		}
		if !authCodeResendTestResets(sources.session(nil), first) {
			t.Fatal("the first message's reset code did not reset the password")
		}
	})
}

// A live code with less than ResendMinRemaining of its life left is not sent
// again: a new code replaces it, and is then the code sent again. Past its
// timeout a code is not live, and a new code replaces it too. So nobody is
// mailed a code about to end, and a code ends when it would have. For a
// verification code and a password reset code.
func TestUserAuthCodeNearItsEndIsReplaced(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sources := &verifyCodeTestSources{ctx: ctx}
		settings := DefaultUserAuthCodeSettings()
		// live, a minute into its last ResendMinRemaining
		nearEnd := func(timeout time.Duration) time.Duration {
			return timeout - settings.ResendMinRemaining + time.Minute
		}

		userAuth := emailClaimTestAddress("near-end")
		_, userId := emailClaimSignUp(t, ctx, sources.session(nil), userAuth, "own-password")
		send := func() string {
			code, err := verifyCodeTestSend(sources.session(nil), userAuth, VerifyCodeDefault, nil)
			if err != nil {
				t.Fatalf("the code was not sent: %v", err)
			}
			return code
		}
		first := send()
		authCodeResendTestAge(ctx, "user_auth_verify", userId, nearEnd(settings.VerifyCodeTimeout))
		replacement := send()
		if replacement == first {
			t.Fatalf("a verification code in its last %s was sent again", settings.ResendMinRemaining)
		}
		if again := send(); again != replacement {
			t.Fatal("the verification code that replaced it was not sent again")
		}
		if result := emailClaimVerify(t, sources.session(nil), userAuth, first); result.Network != nil {
			t.Fatal("the replaced verification code verified")
		}
		// a minute past its end
		authCodeResendTestAge(ctx, "user_auth_verify", userId, settings.VerifyCodeTimeout+time.Minute)
		fresh := send()
		if fresh == replacement {
			t.Fatal("an ended verification code was sent again")
		}
		if result := emailClaimVerify(t, sources.session(nil), userAuth, fresh); result.Network == nil {
			t.Fatalf("the new verification code did not verify: %+v", result.Error)
		}

		networkId := server.NewId()
		resetUserId := server.NewId()
		resetUserAuth := Testing_CreateNetwork(ctx, networkId, emailClaimTestName("near-end"), resetUserId)
		reset := func() string {
			return authCodeResendTestReset(t, sources.session(nil), resetUserAuth)
		}
		firstReset := reset()
		authCodeResendTestAge(ctx, "user_auth_reset", resetUserId, nearEnd(settings.ResetCodeTimeout))
		replacementReset := reset()
		if replacementReset == firstReset {
			t.Fatalf("a reset code in its last %s was sent again", settings.ResendMinRemaining)
		}
		if again := reset(); again != replacementReset {
			t.Fatal("the reset code that replaced it was not sent again")
		}
		if authCodeResendTestResets(sources.session(nil), firstReset) {
			t.Fatal("the replaced reset code reset the password")
		}
		// a minute past its end
		authCodeResendTestAge(ctx, "user_auth_reset", resetUserId, settings.ResetCodeTimeout+time.Minute)
		freshReset := reset()
		if freshReset == replacementReset {
			t.Fatal("an ended reset code was sent again")
		}
		if !authCodeResendTestResets(sources.session(nil), freshReset) {
			t.Fatal("the new reset code did not reset the password")
		}
	})
}

// A verification code is sent again only to the address it was sent to and in
// the kind asked for: a request for another address of the account, or for
// the other kind (`use_numeric`), gets a new code, which voids the live one,
// and is then the code sent again. A code proves only its address, and a
// numeric entry screen cannot take a hex code.
func TestVerifyCodeForAnotherAddressOrKindIsNew(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sources := &verifyCodeTestSources{ctx: ctx}
		_, userId, _, byJwt := emailClaimSeedphraseAccount(t, ctx)
		email := emailClaimTestAddress("kinds")
		phone := verifyCodeTestPhone()
		emailClaimAddAuth(t, ctx, byJwt, email, "own-password")
		emailClaimAddAuth(t, ctx, byJwt, phone, "own-password")

		send := func(userAuth string, codeType VerifyCodeType) string {
			code, err := verifyCodeTestSend(sources.session(nil), userAuth, codeType, nil)
			if err != nil {
				t.Fatalf("the code for %s was not sent: %v", userAuth, err)
			}
			return code
		}
		requireLive := func(code string, what string) {
			if live := authCodeResendTestLive(ctx, "user_auth_verify", userId); len(live) != 1 || live[0] != code {
				t.Fatalf("%s: %d live codes, want only the code sent last", what, len(live))
			}
		}

		emailCode := send(email, VerifyCodeDefault)
		phoneCode := send(phone, VerifyCodeNumeric)
		if phoneCode == emailCode {
			t.Fatal("the phone was sent the email's code")
		}
		if again := send(phone, VerifyCodeNumeric); again != phoneCode {
			t.Fatal("the phone's code was not sent again")
		}
		requireLive(phoneCode, "the phone's code")

		numericCode := send(email, VerifyCodeNumeric)
		if numericCode == phoneCode || !verifyCodeIsOfType(numericCode, VerifyCodeNumeric) {
			t.Fatalf("the email's numeric code is %q", numericCode)
		}
		hexCode := send(email, VerifyCodeDefault)
		if hexCode == numericCode || !verifyCodeIsOfType(hexCode, VerifyCodeDefault) {
			t.Fatalf("a hex code was asked for and %q sent", hexCode)
		}
		if again := send(email, VerifyCodeDefault); again != hexCode {
			t.Fatal("the email's hex code was not sent again")
		}
		requireLive(hexCode, "the email's hex code")
	})
}

// A live verification code without the password proof a new code would carry
// is replaced: after a code was sent on a request that proved nothing, the
// sign-up's own send gets a new code bound to its client network. That code is
// then the one sent again, for the verify screen's resend and for a request
// from another client network, which prove nothing, and verified on the
// sign-up's network it keeps the sign-up's password.
func TestVerifyCodeWithoutTheProofAskedForIsReplaced(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sources := &verifyCodeTestSources{ctx: ctx}
		password := "own-password"
		userAuth := emailClaimTestAddress("proof")
		// the sign-up's network makes four attempts with the address, all the
		// auth attempt limit lets it make in five minutes: the sign-up, two
		// sends and the verification
		own := sources.session(nil)
		_, userId := emailClaimSignUp(t, ctx, own, userAuth, password)
		send := func(clientSession *session.ClientSession, passwordUserId *server.Id) string {
			code, err := verifyCodeTestSend(clientSession, userAuth, VerifyCodeDefault, passwordUserId)
			if err != nil {
				t.Fatalf("the code was not sent: %v", err)
			}
			return code
		}

		unproven := send(sources.session(nil), nil)
		proven := send(own, &userId)
		if proven == unproven {
			t.Fatal("the sign-up's send was sent a code that lacks its password proof")
		}
		if resent := send(own, nil); resent != proven {
			t.Fatal("the verify screen's resend was not sent the sign-up's code")
		}
		if elsewhere := send(sources.session(nil), nil); elsewhere != proven {
			t.Fatal("a request from another client network was not sent the sign-up's code")
		}

		result := emailClaimVerify(t, own, userAuth, proven)
		if result.Error != nil || result.Network == nil || !result.NewAccount {
			t.Fatalf("the sign-up's code did not complete the sign-up: %+v", result)
		}
		if signIn := emailClaimPasswordSignIn(t, sources.session(nil), userAuth, password); !emailClaimSignedIn(signIn) {
			t.Fatalf("the sign-up's password stopped working: %+v", signIn)
		}
	})
}

// A password reset code is sent again only to the address it was sent to: a
// request for another verified address of the account gets a new code, which
// voids the first, and is then the code sent again. So a person who asks at
// their phone leaves no working code in a mailbox someone else may read.
func TestPasswordResetForAnotherAddressIsNew(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sources := &verifyCodeTestSources{ctx: ctx}
		networkId := server.NewId()
		userId := server.NewId()
		email := Testing_CreateNetwork(ctx, networkId, emailClaimTestName("addresses"), userId)
		phone := verifyCodeTestPhone()
		passwordSalt := createPasswordSalt()
		err := addUserAuth(
			&AddUserAuthArgs{
				UserId:       userId,
				UserAuth:     &phone,
				PasswordHash: computePasswordHashV1([]byte("own-password"), passwordSalt),
				PasswordSalt: passwordSalt,
				Verified:     true,
			},
			ctx,
		)
		if err != nil {
			t.Fatalf("the phone was not added: %v", err)
		}

		emailCode := authCodeResendTestReset(t, sources.session(nil), email)
		phoneCode := authCodeResendTestReset(t, sources.session(nil), phone)
		if phoneCode == emailCode {
			t.Fatal("the phone was sent the email's reset code")
		}
		if again := authCodeResendTestReset(t, sources.session(nil), phone); again != phoneCode {
			t.Fatal("the phone's reset code was not sent again")
		}
		if authCodeResendTestResets(sources.session(nil), emailCode) {
			t.Fatal("the email's reset code still resets after the phone asked")
		}
		if !authCodeResendTestResets(sources.session(nil), phoneCode) {
			t.Fatal("the phone's reset code did not reset the password")
		}
	})
}

// The address a reset code was sent to, as its row keeps it: the keyed hash
// of the normalized address, or none.
func authCodeResendTestResetAddress(ctx context.Context, resetCode string) *server.Id {
	var sentTo *server.Id
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT user_auth_hash FROM user_auth_reset WHERE reset_code = $1`, resetCode).Scan(&sentTo))
	})
	return sentTo
}

// A reset code keeps the address it was sent to only while it lives, as the
// keyed hash of the normalized address: it loses it when a code for another
// address replaces it, and when it is used. The hourly account expiry clears
// it from a code past its timeout (taskworker
// TestRemoveExpiredAuthCodesClearsEndedResetCodeAddresses).
func TestResetCodeKeepsItsAddressOnlyWhileItLives(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sources := &verifyCodeTestSources{ctx: ctx}
		networkId := server.NewId()
		userId := server.NewId()
		email := Testing_CreateNetwork(ctx, networkId, emailClaimTestName("tie"), userId)
		phone := verifyCodeTestPhone()
		normalPhone, _ := NormalUserAuth(phone)
		passwordSalt := createPasswordSalt()
		err := addUserAuth(
			&AddUserAuthArgs{
				UserId:       userId,
				UserAuth:     &phone,
				PasswordHash: computePasswordHashV1([]byte("own-password"), passwordSalt),
				PasswordSalt: passwordSalt,
				Verified:     true,
			},
			ctx,
		)
		if err != nil {
			t.Fatalf("the phone was not added: %v", err)
		}
		requireAddress := func(resetCode string, want *server.Id, what string) {
			got := authCodeResendTestResetAddress(ctx, resetCode)
			if (got == nil) != (want == nil) || (got != nil && *got != *want) {
				t.Fatalf("%s keeps the address %v, want %v", what, got, want)
			}
		}
		emailHash := resetCodeAddressHash(email)
		phoneHash := resetCodeAddressHash(normalPhone)

		emailCode := authCodeResendTestReset(t, sources.session(nil), email)
		requireAddress(emailCode, &emailHash, "the email's live code")

		phoneCode := authCodeResendTestReset(t, sources.session(nil), phone)
		requireAddress(emailCode, nil, "the code the phone's replaced")
		requireAddress(phoneCode, &phoneHash, "the phone's live code")

		if !authCodeResendTestResets(sources.session(nil), phoneCode) {
			t.Fatal("the phone's reset code did not reset the password")
		}
		requireAddress(phoneCode, nil, "the used code")
	})
}

// A reset code issued before codes kept their address keeps none: the next
// request replaces it with a code that keeps its address, which the request
// after it is sent again. Before, every request replaced the code.
func TestResetCodeFromBeforeItsAddressIsReplacedOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sources := &verifyCodeTestSources{ctx: ctx}
		networkId := server.NewId()
		userId := server.NewId()
		userAuth := Testing_CreateNetwork(ctx, networkId, emailClaimTestName("before-tie"), userId)

		// a code as the release before the address column writes one
		before := "synthetic-reset-" + server.NewId().String()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO user_auth_reset (user_auth_reset_id, user_id, reset_code) VALUES ($1, $2, $3)`,
				server.NewId(),
				userId,
				before,
			))
		})

		replacement := authCodeResendTestReset(t, sources.session(nil), userAuth)
		if replacement == before {
			t.Fatal("a code that keeps no address was sent again")
		}
		if live := authCodeResendTestLive(ctx, "user_auth_reset", userId); len(live) != 1 || live[0] != replacement {
			t.Fatalf("%d live reset codes, want only the replacement", len(live))
		}
		if again := authCodeResendTestReset(t, sources.session(nil), userAuth); again != replacement {
			t.Fatal("the replacement was not sent again")
		}
	})
}
