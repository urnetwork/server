package model

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// NetworkCreate counts every kind of sign-up: an account made with a seed
// phrase, a wallet, an email, a phone and a Google sign-in as allowed, and,
// once their address has used up its budget, one more of each kind that spends
// the budget as limited. A form mistake is counted as neither.
func TestNetworkCreateCountsEveryKindOfSignup(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := regressionSession(ctx, "203.0.113.1:41000")
		defer clientSession.Cancel()
		password := "own-password"
		userAuthSignup := func(userAuth string) (*NetworkCreateResult, error) {
			return NetworkCreate(NetworkCreateArgs{
				UserName:    "signup",
				UserAuth:    &userAuth,
				Password:    &password,
				NetworkName: emailClaimTestName("signup"),
				Terms:       true,
			}, clientSession)
		}
		phones := []string{"+13125550142", "+13125550143"}
		signups := []struct {
			kind   networkSignupKind
			create func(i int) (*NetworkCreateResult, error)
		}{
			{networkSignupSeedphrase, func(i int) (*NetworkCreateResult, error) { return seedphraseCreate(clientSession) }},
			{networkSignupWallet, func(i int) (*NetworkCreateResult, error) {
				return walletSignupCreate(t, ctx, clientSession, newSolanaAcceptanceWalletSigner(t), i)
			}},
			{networkSignupEmail, func(i int) (*NetworkCreateResult, error) { return userAuthSignup(emailClaimTestAddress("signup")) }},
			{networkSignupPhone, func(i int) (*NetworkCreateResult, error) { return userAuthSignup(phones[i]) }},
		}
		// Runs one sign-up and returns its answer; it must be counted once,
		// under kind and result, or not at all for an empty result.
		counted := func(what string, kind networkSignupKind, result networkSignupResult, create func() (*NetworkCreateResult, error)) (*NetworkCreateResult, error) {
			t.Helper()
			totalBefore := networkSignupTotal()
			want := 0.0
			countBefore := 0.0
			if result != "" {
				want = 1
				countBefore = networkSignupCount(kind, result)
			}
			createResult, err := create()
			if got := networkSignupTotal() - totalBefore; got != want {
				t.Fatalf("%s: %v sign-ups counted, want %v (%+v, %v)", what, got, want, createResult, err)
			}
			if result != "" {
				if got := networkSignupCount(kind, result) - countBefore; got != 1 {
					t.Fatalf("%s: counted %v as %s %s, want 1 (%+v, %v)", what, got, kind, result, createResult, err)
				}
			}
			return createResult, err
		}
		requireMade := func(what string, result *NetworkCreateResult, err error) {
			t.Helper()
			if err != nil || result.Error != nil || result.Network == nil {
				t.Fatalf("%s = %+v, %v, want an account", what, result, err)
			}
		}

		for _, signup := range signups {
			what := string(signup.kind) + " sign-up"
			result, err := counted(what, signup.kind, networkSignupAllowed, func() (*NetworkCreateResult, error) { return signup.create(0) })
			requireMade(what, result, err)
		}
		for i := len(signups); i < NetworkCreateDailyLimit; i += 1 {
			result, err := seedphraseCreate(clientSession)
			requireMade("a seed-phrase sign-up within the budget", result, err)
		}
		for _, signup := range signups {
			what := string(signup.kind) + " sign-up over the budget"
			_, err := counted(what, signup.kind, networkSignupLimited, func() (*NetworkCreateResult, error) { return signup.create(1) })
			if err == nil || !strings.HasPrefix(err.Error(), "429 ") {
				t.Fatalf("%s: err = %v, want a 429", what, err)
			}
		}

		// the terms are not accepted
		if result, err := counted("a form mistake", "", "", func() (*NetworkCreateResult, error) {
			return NetworkCreate(NetworkCreateArgs{}, clientSession)
		}); err != nil || result.Error == nil {
			t.Fatalf("a form mistake = %+v, %v, want a refusal", result, err)
		}

		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Testing_SetSsoJwkKeys([]any{&key.PublicKey})()
		defer session.Testing_SetSsoClientIds([]string{"signup-client.example"})()
		authJwt, err := gojwt.NewWithClaims(gojwt.SigningMethodRS256, gojwt.MapClaims{
			"iss":            "https://accounts.google.com",
			"aud":            "signup-client.example",
			"sub":            "synthetic-signup-subject",
			"email":          emailClaimTestAddress("signup"),
			"email_verified": true,
			"iat":            time.Now().Add(-time.Minute).Unix(),
			"exp":            time.Now().Add(time.Hour).Unix(),
		}).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		authJwtType := AuthTypeGoogle
		googleSession := regressionSession(ctx, "198.51.100.1:41000")
		defer googleSession.Cancel()
		result, err := counted("google sign-up", networkSignupGoogle, networkSignupAllowed, func() (*NetworkCreateResult, error) {
			return NetworkCreate(NetworkCreateArgs{
				UserName:    "signup",
				AuthJwt:     &authJwt,
				AuthJwtType: &authJwtType,
				NetworkName: emailClaimTestName("signup"),
				Terms:       true,
			}, googleSession)
		})
		requireMade("google sign-up", result, err)
	})
}
