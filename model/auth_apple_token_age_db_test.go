package model

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// An Apple token issued more than an hour ago, or that doesn't say when, neither
// signs in, nor makes a network, nor is added to an account, and the person
// reads that they sign in with Apple again. One 59 minutes old does all three.
func TestAppleTokenAgeAtEverySignInDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Testing_SetSsoJwkKeys([]any{&key.PublicKey})()
		defer session.Testing_SetSsoClientIds([]string{"synthetic-apple-client"})()

		suffix := xNameDbTestSuffix()
		appleType := string(AuthTypeApple)
		address := 0
		clientSession := func(byJwt *session.ByJwt) *session.ClientSession {
			address += 1
			// each from its own address, under the per-address attempt limit
			return session.NewLocalClientSession(ctx, fmt.Sprintf("192.0.2.%d:40090", 150+address), byJwt)
		}
		mint := func(person string, age time.Duration, dated bool) *string {
			claims := gojwt.MapClaims{
				"iss":            "https://appleid.apple.com",
				"aud":            "synthetic-apple-client",
				"sub":            person + "-" + suffix,
				"email":          person + "-" + suffix + "@example.com",
				"email_verified": "true",
				"exp":            time.Now().Add(20 * time.Hour).Unix(),
				// two sign-ins never get the same token
				"jti": server.NewId().String(),
			}
			if dated {
				claims["iat"] = time.Now().Add(-age).Unix()
			}
			token, err := gojwt.NewWithClaims(gojwt.SigningMethodRS256, claims).SignedString(key)
			if err != nil {
				t.Fatal(err)
			}
			return &token
		}
		login := func(token *string) *AuthLoginResult {
			s := clientSession(nil)
			defer s.Cancel()
			result, err := AuthLogin(AuthLoginArgs{AuthJwt: token, AuthJwtType: &appleType}, s)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		create := func(token *string, name string) (*NetworkCreateResult, error) {
			s := clientSession(nil)
			defer s.Cancel()
			return NetworkCreate(NetworkCreateArgs{UserName: "Synthetic Person", AuthJwt: token, AuthJwtType: &appleType, NetworkName: name + suffix, Terms: true}, s)
		}

		// the name step, with a token that has waited 59 minutes
		created, err := create(mint("owner", 59*time.Minute, true), "applage")
		if err != nil || created.Error != nil || created.Network == nil {
			t.Fatalf("a token 59 minutes old made no network: %+v, %v", created, err)
		}
		if result := login(mint("owner", 59*time.Minute, true)); result.Error != nil || result.Network == nil {
			t.Fatalf("a token 59 minutes old did not sign in: %+v", result)
		}

		// refused for its age
		old := mint("owner", 61*time.Minute, true)
		if result := login(old); result.Network != nil || result.Error == nil || result.Error.Message != appleSignInExpiredMessage || result.Error.Code != "" {
			t.Fatalf("login answered a token 61 minutes old with %+v", result)
		}
		refused, err := create(mint("late", 61*time.Minute, true), "waitedtoolong")
		if err != nil || refused.Network != nil || refused.Error == nil || refused.Error.Code != SignInErrorCodeExpired || refused.Error.Error() != "401 "+appleSignInExpiredMessage {
			t.Fatalf("network create answered a token 61 minutes old with %+v, %v", refused, err)
		}

		// refused because it doesn't say its age
		undated := mint("undated", 0, false)
		if result := login(undated); result.Network != nil || result.Error == nil || result.Error.Message != ssoAuthJwtRejectedMessage {
			t.Fatalf("login answered an undated token with %+v", result)
		}
		if result, err := create(undated, "appundated"); err == nil {
			t.Fatalf("network create took an undated token: %+v", result)
		}

		// add-auth, on an account that has no sign-in with Apple
		userId, _, accountSession := authParityAccount(t, ctx, "appleage")
		before := len(authTypesOf(t, ctx, userId))
		add := func(token *string) *AddAuthMethodResult {
			result, err := AddAuth(AddAuthMethod{AuthJwt: token, AuthJwtType: &appleType}, accountSession)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		if result := add(mint("added", 61*time.Minute, true)); result.Error == nil || result.Error.Code != SignInErrorCodeExpired || result.Error.Message != appleSignInExpiredMessage {
			t.Fatalf("add-auth answered a token 61 minutes old with %+v", result.Error)
		}
		if result := add(undated); result.Error == nil || result.Error.Code != "" {
			t.Fatalf("add-auth answered an undated token with %+v", result.Error)
		}
		if after := len(authTypesOf(t, ctx, userId)); after != before {
			t.Fatalf("two refused tokens took the account from %d sign-ins to %d", before, after)
		}
		if result := add(mint("added", 59*time.Minute, true)); result.Error != nil {
			t.Fatalf("add-auth refused a token 59 minutes old: %+v", result.Error)
		}
		if after := len(authTypesOf(t, ctx, userId)); after != before+1 {
			t.Fatalf("a token 59 minutes old took the account from %d sign-ins to %d", before, after)
		}
	})
}
