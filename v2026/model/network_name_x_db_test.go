package model

// An X sign-up is named after its X handle in the database
// (network_name_x.go), adding X to an existing account renames nothing, and
// an account left with Microsoft or X names it as its sign-in method of
// record. All handles, names and emails are synthetic.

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

// 8 characters of a new id's random part: an id's leading characters are its
// time, which ids made in the same moment share
func xNameDbTestSuffix() string {
	id := strings.ReplaceAll(server.NewId().String(), "-", "")
	return strings.ToLower(id[len(id)-8:])
}

func xNameDbTestNetworkName(t testing.TB, ctx context.Context, networkId server.Id) string {
	t.Helper()
	var networkName string
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT network_name FROM network WHERE network_id = $1`, networkId).Scan(&networkName))
	})
	return networkName
}

func xNameDbTestSignUp(t testing.TB, ctx context.Context, token string, networkName string, clientAddress string) *NetworkCreateResult {
	t.Helper()
	clientSession := session.NewLocalClientSession(ctx, clientAddress, nil)
	defer clientSession.Cancel()
	authJwtType := string(AuthTypeX)
	result, err := NetworkCreate(NetworkCreateArgs{
		UserName:    "Synthetic Person",
		AuthJwt:     &token,
		AuthJwtType: &authJwtType,
		NetworkName: networkName,
		Terms:       true,
	}, clientSession)
	if err != nil || result.Error != nil || result.Network == nil {
		t.Fatalf("X sign-up = %+v, %v", result, err)
	}
	return result
}

// The first sign-up with a handle is named after it, a second account with
// the same handle's name gets the smallest free suffix, and a sign-up that
// asked for the handle's name after it was taken gets one too.
func TestXSignUpIsNamedAfterTheHandle(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer session.Testing_SetXSignInClient(&session.XSignInClient{ClientId: "synthetic-x-client", ClientSecret: "synthetic-x-secret"})()
		suffix := xNameDbTestSuffix()
		handle := "Xname_" + suffix
		base := "xname-" + suffix

		mint := func(email string) string {
			token, err := session.MintXSignInToken(session.XSignInClaims{
				UserId:   "id-" + email,
				Username: handle,
				Name:     "Synthetic Person",
				Email:    email,
			}, server.NowUtc())
			if err != nil {
				t.Fatal(err)
			}
			return token
		}

		first := xNameDbTestSignUp(t, ctx, mint("first-"+suffix+"@example.com"), "", "192.0.2.61:40061")
		if first.Network.NetworkName != base || xNameDbTestNetworkName(t, ctx, first.Network.NetworkId) != base {
			t.Fatalf("first sign-up named %q, want %q", first.Network.NetworkName, base)
		}

		// the handle's name, as the login suggested it to the second account
		// before the first took it
		second := xNameDbTestSignUp(t, ctx, mint("second-"+suffix+"@example.com"), base, "192.0.2.62:40062")
		if second.Network.NetworkName == base || !isXHandleNetworkName(handle, second.Network.NetworkName) {
			t.Fatalf("second sign-up named %q, want %s with a suffix", second.Network.NetworkName, base)
		}
		if xNameDbTestNetworkName(t, ctx, second.Network.NetworkId) != second.Network.NetworkName {
			t.Fatal("the stored name differs from the answered one")
		}
	})
}

// An existing account that adds X keeps its network name.
func TestAddingXKeepsTheNetworkName(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer session.Testing_SetXSignInClient(&session.XSignInClient{ClientId: "synthetic-x-client", ClientSecret: "synthetic-x-secret"})()
		_, _, clientSession := authParityAccount(t, ctx, "x-add")
		networkId := clientSession.ByJwt.NetworkId
		before := xNameDbTestNetworkName(t, ctx, networkId)

		suffix := xNameDbTestSuffix()
		token, err := session.MintXSignInToken(session.XSignInClaims{
			UserId:   "id-" + suffix,
			Username: "Some_Other_Handle",
			Email:    "x-add-" + suffix + "@example.com",
		}, server.NowUtc())
		if err != nil {
			t.Fatal(err)
		}
		authJwtType := string(AuthTypeX)
		result, err := AddAuth(AddAuthMethod{AuthJwt: &token, AuthJwtType: &authJwtType}, clientSession)
		if err != nil || result.Error != nil {
			t.Fatalf("add X: %+v, %v", result, err)
		}
		if after := xNameDbTestNetworkName(t, ctx, networkId); after != before {
			t.Fatalf("adding X renamed the network from %q to %q", before, after)
		}
		var linked bool
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT EXISTS (SELECT 1 FROM network_user_auth_sso WHERE user_id = $1 AND auth_type = 'x')`,
				clientSession.ByJwt.UserId,
			).Scan(&linked))
		})
		if !linked {
			t.Fatal("X was not linked")
		}
	})
}

// Removing the last other sign-in leaves Microsoft or X as the account's
// sign-in method of record (network_user.auth_type). Before the fix the
// update named only Apple and Google among the providers, so an account left
// with Microsoft or X kept naming the method it had just removed.
func TestRemovingTheOtherSignInLeavesMicrosoftOrXOfRecord(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer session.Testing_SetXSignInClient(&session.XSignInClient{ClientId: "synthetic-x-client", ClientSecret: "synthetic-x-secret"})()
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Testing_SetSsoJwkKeys([]any{&key.PublicKey})()
		defer session.Testing_SetSsoClientIds([]string{"synthetic-microsoft-client"})()

		for _, authType := range []AuthType{AuthTypeX, AuthTypeMicrosoft} {
			userId, userAuth, clientSession := authParityAccount(t, ctx, "remove-"+string(authType))
			suffix := xNameDbTestSuffix()
			email := "kept-" + suffix + "@example.com"
			var token string
			switch authType {
			case AuthTypeX:
				token, err = session.MintXSignInToken(session.XSignInClaims{UserId: "id-" + suffix, Username: "kept", Email: email}, server.NowUtc())
			case AuthTypeMicrosoft:
				token, err = gojwt.NewWithClaims(gojwt.SigningMethodRS256, gojwt.MapClaims{
					"iss":   "https://login.microsoftonline.com/" + session.MicrosoftConsumerTenantId + "/v2.0",
					"aud":   "synthetic-microsoft-client",
					"tid":   session.MicrosoftConsumerTenantId,
					"sub":   "synthetic-subject-" + suffix,
					"email": email,
					"iat":   time.Now().Add(-time.Minute).Unix(),
					"exp":   time.Now().Add(time.Hour).Unix(),
				}).SignedString(key)
			}
			if err != nil {
				t.Fatal(err)
			}
			authJwtType := string(authType)
			if result, err := AddAuth(AddAuthMethod{AuthJwt: &token, AuthJwtType: &authJwtType}, clientSession); err != nil || result.Error != nil {
				t.Fatalf("add %s: %+v, %v", authType, result, err)
			}
			userAuthType := "email"
			if _, normalType := NormalUserAuth(userAuth); normalType == UserAuthTypePhone {
				userAuthType = "phone"
			}
			if err := RemoveAuth(ctx, userId, userAuthType); err != nil {
				t.Fatalf("remove %s: %v", userAuthType, err)
			}
			var ofRecord string
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT auth_type FROM network_user WHERE user_id = $1`, userId).Scan(&ofRecord))
			})
			if ofRecord != string(authType) {
				t.Fatalf("left with %s, the method of record is %q", authType, ofRecord)
			}
		}
	})
}
