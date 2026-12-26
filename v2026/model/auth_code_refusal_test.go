package model

import (
	"crypto/rand"
	"encoding/base64"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A code that redeems nothing is answered with why, as far as its own records
// tell. The usage review of 2026-12-07 found one "Invalid auth code." for a
// truncated, expired, used or replaced code: one user had pasted 100 of the
// code's 684 characters and could not tell.

// Logs in with a code the server refuses, and returns the refusal's message.
func authCodeRefusalMessage(t testing.TB, authCode string) string {
	t.Helper()
	login := session.NewLocalClientSession(t.Context(), "192.0.2.61:1", nil)
	defer login.Cancel()
	requestId := server.NewId()
	result, err := AuthCodeLogin(&AuthCodeLoginArgs{AuthCode: authCode, RequestId: &requestId}, login)
	if err != nil || result == nil || result.Error == nil {
		t.Fatalf("login with a refused code = %+v, %v, want a refusal", result, err)
	}
	return result.Error.Message
}

// Logs in with a code the server redeems.
func authCodeRedeem(t testing.TB, authCode string) {
	t.Helper()
	login := session.NewLocalClientSession(t.Context(), "192.0.2.62:1", nil)
	defer login.Cancel()
	requestId := server.NewId()
	result, err := AuthCodeLogin(&AuthCodeLoginArgs{AuthCode: authCode, RequestId: &requestId}, login)
	if err != nil || result == nil || result.Error != nil || result.ByJwt == "" {
		t.Fatalf("login with a good code = %+v, %v", result, err)
	}
}

// A code cut short, missing its padding, or with a character outside its
// alphabet is incomplete; the whole code still redeems.
func TestAuthCodeLoginSaysAnIncompleteCodeIsIncomplete(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		restore := session.Testing_SetSessionCreationEnabled(true)
		defer restore()
		code := authCodeSessionCode(t, authCodeSessionCreator(t))
		if len(code) != 684 {
			t.Fatalf("a code is %d characters, want 684", len(code))
		}
		for _, damaged := range []string{code[:100], code[:len(code)-1], "*" + code[1:]} {
			if message := authCodeRefusalMessage(t, damaged); message != authCodeIncompleteMessage {
				t.Errorf("a %d-character damaged code is answered %q, want %q", len(damaged), message, authCodeIncompleteMessage)
			}
		}
		authCodeRedeem(t, code)
	})
}

// A code past its end time has expired.
func TestAuthCodeLoginSaysAnExpiredCodeHasExpired(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		restore := session.Testing_SetSessionCreationEnabled(true)
		defer restore()
		code := authCodeSessionCode(t, authCodeSessionCreator(t))
		server.Tx(t.Context(), func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(t.Context(), `UPDATE auth_code SET end_time = $2 WHERE auth_code = $1`, code, server.NowUtc().Add(-time.Minute)))
		})
		if message := authCodeRefusalMessage(t, code); message != authCodeExpiredMessage {
			t.Fatalf("an expired code is answered %q, want %q", message, authCodeExpiredMessage)
		}
	})
}

// A single-use code, once redeemed, was used: its row is gone, and its
// redemption says so.
func TestAuthCodeLoginSaysAUsedCodeWasUsed(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		restore := session.Testing_SetSessionCreationEnabled(true)
		defer restore()
		code := authCodeSessionCode(t, authCodeSessionCreator(t))
		authCodeRedeem(t, code)
		if message := authCodeRefusalMessage(t, code); message != authCodeUsedMessage {
			t.Fatalf("a used code is answered %q, want %q", message, authCodeUsedMessage)
		}
	})
}

// A code revoked by a sign-out (its remaining uses set to 0) or by a change of
// the account's sign-in after it was made was replaced.
func TestAuthCodeLoginSaysARevokedCodeWasReplaced(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		restore := session.Testing_SetSessionCreationEnabled(true)
		defer restore()
		creator := authCodeSessionCreator(t)

		signedOut := authCodeSessionCode(t, creator)
		// as a sign-out of the network's sessions does (network_sign_out_model.go)
		server.Tx(t.Context(), func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(t.Context(), `UPDATE auth_code SET remaining_uses = 0 WHERE auth_code = $1`, signedOut))
		})
		if message := authCodeRefusalMessage(t, signedOut); message != authCodeReplacedMessage {
			t.Fatalf("a signed-out code is answered %q, want %q", message, authCodeReplacedMessage)
		}

		changed := authCodeSessionCode(t, creator)
		// as a password reset does: the sign-in changed after the code was made
		server.Tx(t.Context(), func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(t.Context(), `UPDATE network_user SET credential_change_time = $2 WHERE user_id = $1`, creator.ByJwt.UserId, server.NowUtc().Add(time.Minute)))
		})
		if message := authCodeRefusalMessage(t, changed); message != authCodeReplacedMessage {
			t.Fatalf("a code from before a sign-in change is answered %q, want %q", message, authCodeReplacedMessage)
		}
	})
}

// A well-formed code with no record, never made or reaped since, stays
// invalid: nothing tells more about it.
func TestAuthCodeLoginKeepsInvalidForAnUnknownCode(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		unknownBytes := make([]byte, authCodeByteCount)
		if _, err := rand.Read(unknownBytes); err != nil {
			t.Fatal(err)
		}
		if message := authCodeRefusalMessage(t, base64.URLEncoding.EncodeToString(unknownBytes)); message != authCodeInvalidMessage {
			t.Fatalf("an unknown code is answered %q, want %q", message, authCodeInvalidMessage)
		}
	})
}

// A code made with nothing asked for redeems once and lives a minute: a page
// opened with one signs in at once, and the code is worth nothing after.
func TestAuthCodeRedeemsOnceWithinAMinuteByDefault(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		restore := session.Testing_SetSessionCreationEnabled(true)
		defer restore()
		creator := authCodeSessionCreator(t)
		result, err := AuthCodeCreate(&AuthCodeCreateArgs{}, creator)
		if err != nil || result == nil || result.Error != nil {
			t.Fatalf("code creation = %+v, %v", result, err)
		}
		if result.Uses != 1 || result.DurationMinutes != 1 {
			t.Fatalf("a default code has %d uses in %g minutes, want 1 in 1", result.Uses, result.DurationMinutes)
		}
		var endTime time.Time
		server.Db(t.Context(), func(conn server.PgConn) {
			server.Raise(conn.QueryRow(t.Context(), `SELECT end_time FROM auth_code WHERE auth_code = $1`, result.AuthCode).Scan(&endTime))
		})
		if left := endTime.Sub(server.NowUtc()); left <= 0 || time.Minute < left {
			t.Fatalf("a default code has %s left, want at most a minute", left)
		}
		authCodeRedeem(t, result.AuthCode)
		if message := authCodeRefusalMessage(t, result.AuthCode); message != authCodeUsedMessage {
			t.Fatalf("a used code is answered %q, want %q", message, authCodeUsedMessage)
		}
	})
}
