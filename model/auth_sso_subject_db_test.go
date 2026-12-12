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

// Verified Google tokens through sign-up and sign-in with the database: the
// sign-up keeps the token's subject; the same email with another subject is
// refused; a row from before subjects were kept records the subject of its
// next sign-in and then refuses another; and the subject signs in to its
// account after the email changed at the provider.
func TestSsoSubjectBindsTheSignInDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Testing_SetSsoJwkKeys([]any{&key.PublicKey})()
		defer session.Testing_SetSsoClientIds([]string{"synthetic-google-client"})()

		suffix := xNameDbTestSuffix()
		email := "subject-" + suffix + "@example.com"
		ownerSubject := "subject-owner-" + suffix
		otherSubject := "subject-other-" + suffix
		authJwtType := string(AuthTypeGoogle)

		mint := func(email string, subject string) string {
			token, err := gojwt.NewWithClaims(gojwt.SigningMethodRS256, gojwt.MapClaims{
				"iss":            "https://accounts.google.com",
				"aud":            "synthetic-google-client",
				"sub":            subject,
				"email":          email,
				"email_verified": true,
				"iat":            time.Now().Add(-time.Minute).Unix(),
				"exp":            time.Now().Add(time.Hour).Unix(),
			}).SignedString(key)
			if err != nil {
				t.Fatal(err)
			}
			return token
		}
		attempt := 0
		login := func(token string) *AuthLoginResult {
			attempt += 1
			// each from its own address, under the per-address attempt limit
			clientSession := session.NewLocalClientSession(ctx, fmt.Sprintf("192.0.2.%d:40080", 100+attempt), nil)
			defer clientSession.Cancel()
			result, err := AuthLogin(AuthLoginArgs{AuthJwt: &token, AuthJwtType: &authJwtType}, clientSession)
			if err != nil {
				t.Fatalf("sign-in %d: %v", attempt, err)
			}
			return result
		}
		requireNetwork := func(result *AuthLoginResult, networkId server.Id) {
			t.Helper()
			if result.Error != nil || result.Network == nil {
				t.Fatalf("sign-in %d did not sign in: %+v", attempt, result)
			}
			byJwt, err := session.ParseByJwt(ctx, result.Network.ByJwt)
			if err != nil || byJwt.NetworkId != networkId {
				t.Fatalf("sign-in %d signed in to %v (%v), want %s", attempt, byJwt, err, networkId)
			}
		}
		requireRefused := func(result *AuthLoginResult) {
			t.Helper()
			if result.Network != nil || result.Error == nil || result.Error.Message != ssoSubjectRefusedMessage {
				t.Fatalf("sign-in %d with another subject for the email was not refused: %+v", attempt, result)
			}
		}

		signUpSession := session.NewLocalClientSession(ctx, "192.0.2.81:40081", nil)
		defer signUpSession.Cancel()
		signUpToken := mint(email, ownerSubject)
		created, err := NetworkCreate(NetworkCreateArgs{
			UserName:    "Synthetic Person",
			AuthJwt:     &signUpToken,
			AuthJwtType: &authJwtType,
			NetworkName: "ssosubject" + suffix,
			Terms:       true,
		}, signUpSession)
		if err != nil || created.Error != nil || created.Network == nil {
			t.Fatalf("sign-up = %+v, %v", created, err)
		}
		networkId := created.Network.NetworkId
		var userId server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT admin_user_id FROM network WHERE network_id = $1`, networkId).Scan(&userId))
		})
		providerSubs := func() (subs []*string) {
			server.Db(ctx, func(conn server.PgConn) {
				subs = nil
				result, err := conn.Query(ctx, `SELECT provider_sub FROM network_user_auth_sso WHERE user_id = $1`, userId)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var sub *string
						server.Raise(result.Scan(&sub))
						subs = append(subs, sub)
					}
				})
			})
			return
		}
		requireKept := func(want string) {
			t.Helper()
			subs := providerSubs()
			if len(subs) != 1 || subs[0] == nil || *subs[0] != want {
				t.Fatalf("after sign-in %d the account keeps %v, want one row with %q", attempt, subs, want)
			}
		}
		requireKept(ownerSubject)

		requireRefused(login(mint(email, otherSubject)))
		requireKept(ownerSubject)
		requireNetwork(login(mint(email, ownerSubject)), networkId)

		// a row from before subjects were kept
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user_auth_sso SET provider_sub = NULL WHERE user_id = $1`, userId))
		})
		requireNetwork(login(mint(email, ownerSubject)), networkId)
		requireKept(ownerSubject)
		requireRefused(login(mint(email, otherSubject)))

		// the email changed at the provider
		requireNetwork(login(mint("renamed-"+suffix+"@example.com", ownerSubject)), networkId)
		requireKept(ownerSubject)
	})
}
