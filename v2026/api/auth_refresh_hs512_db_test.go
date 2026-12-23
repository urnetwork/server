package api

// End to end through the router the API serves, against the database: once
// the keyring signs with a shared secret (PQ plan G3, session/TOKEN-HS512.md),
// a client token and a network token signed with a classical key renew at
// their refresh routes as HS512 tokens of the same identity, and the renewed
// tokens authenticate the next request. This is the swap the apps make with no
// change of their own: the refresh they already make hands them the new token.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"net/http"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/session"
)

// The algorithm and kid headers of a signed token.
func byJwtHeader(t testing.TB, signed string) (algorithm string, kid string) {
	t.Helper()
	token, _, err := gojwt.NewParser().ParseUnverified(signed, gojwt.MapClaims{})
	if err != nil {
		t.Fatal(err)
	}
	kid, _ = token.Header["kid"].(string)
	return token.Method.Alg(), kid
}

// A synthetic 64-byte secret and its kid, derived as session's jwtSecretKid
// documents: HMAC-SHA-256 keyed by the secret over "urnetwork-jwt-kid-v1", 16
// bytes, unpadded base64url.
func hs512TestSecret() (secret []byte, kid string) {
	sum := sha512.Sum512([]byte("urnetwork synthetic test secret: api refresh swap"))
	mac := hmac.New(sha256.New, sum[:])
	mac.Write([]byte("urnetwork-jwt-kid-v1"))
	return sum[:], base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

func TestRefreshSwapsAClassicalTokenForHs512(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)

		// the tokens an app holds, signed with the process's classical key
		clientId, minted, presentedClient := self.agedClientToken(t)
		presentedNetwork := self.agedNetworkToken()
		signedClient := presentedClient.Testing_Sign()
		signedNetwork := presentedNetwork.Testing_Sign()
		for _, signed := range []string{signedClient, signedNetwork} {
			if algorithm, _ := byJwtHeader(t, signed); algorithm == "HS512" {
				t.Fatalf("the presented token is already %s", algorithm)
			}
		}

		secret, kid := hs512TestSecret()
		defer session.Testing_AddByJwtSharedSecret(secret, server.NowUtc().Add(-time.Minute))()

		// the client token renews at GET /auth/refresh
		var clientResult controller.RefreshTokenResult
		self.call(t, http.MethodGet, "/auth/refresh", "Bearer "+signedClient, nil, http.StatusOK, &clientResult)
		if clientResult.Error != nil || clientResult.ByJwt == "" {
			t.Fatalf("client refresh = %+v", clientResult)
		}
		if algorithm, renewedKid := byJwtHeader(t, clientResult.ByJwt); algorithm != "HS512" || renewedKid != kid {
			t.Fatalf("client refresh signed %s under kid %q, want HS512 under the secret's", algorithm, renewedKid)
		}
		renewedClient, err := session.ParseByJwt(ctx, clientResult.ByJwt)
		if err != nil {
			t.Fatal(err)
		}
		if renewedClient.NetworkId != self.networkId || renewedClient.UserId != self.userId ||
			renewedClient.ClientId == nil || *renewedClient.ClientId != clientId ||
			renewedClient.DeviceId == nil || *renewedClient.DeviceId != *minted.DeviceId ||
			!renewedClient.CreateTime.Equal(presentedClient.CreateTime) {
			t.Fatalf("client refresh changed the identity: %+v", renewedClient)
		}
		// the renewed token authenticates, and renews as HS512 again
		var againResult controller.RefreshTokenResult
		self.call(t, http.MethodGet, "/auth/refresh", "Bearer "+clientResult.ByJwt, nil, http.StatusOK, &againResult)
		if algorithm, _ := byJwtHeader(t, againResult.ByJwt); againResult.Error != nil || algorithm != "HS512" {
			t.Fatalf("refresh of the HS512 token = %+v (%s)", againResult, algorithm)
		}

		// the network token renews at POST /auth/network-refresh
		var networkResult controller.NetworkRefreshTokenResult
		self.call(t, http.MethodPost, "/auth/network-refresh", "Bearer "+signedNetwork, nil, http.StatusOK, &networkResult)
		if networkResult.Error != nil || networkResult.ByJwt == "" {
			t.Fatalf("network refresh = %+v", networkResult)
		}
		if algorithm, renewedKid := byJwtHeader(t, networkResult.ByJwt); algorithm != "HS512" || renewedKid != kid {
			t.Fatalf("network refresh signed %s under kid %q, want HS512 under the secret's", algorithm, renewedKid)
		}
		renewedNetwork := self.networkRefresh(t, networkResult.ByJwt)
		if renewedNetwork.NetworkId != self.networkId || renewedNetwork.UserId != self.userId ||
			renewedNetwork.ClientId != nil || !renewedNetwork.CreateTime.Equal(presentedNetwork.CreateTime) {
			t.Fatalf("network refresh changed the identity: %+v", renewedNetwork)
		}

		// the classical tokens still authenticate beside the secret
		self.call(t, http.MethodGet, "/auth/refresh", "Bearer "+signedClient, nil, http.StatusOK, nil)
	})
}
