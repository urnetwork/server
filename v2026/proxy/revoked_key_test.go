package proxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A proxy host's credential is the signed proxy id, never a sign-in token, so
// no sign-in token opens a proxy: not one a revoked key signed, in no form the
// host reads, a bearer or basic Authorization of the proxies and the device
// rpc's query parameter and header.
func TestProxyRefusesARevokedKeysToken(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Testing_RevokeByJwtPublicKey(&key.PublicKey, 1<<20)()
	network := session.NewByJwt(server.NewId(), server.NewId(), "revoked-key", false, false)
	for what, claims := range map[string]*session.ByJwt{
		"a network token": network,
		"a client token":  network.Client(server.NewId(), server.NewId()),
	} {
		token, err := gojwt.NewWithClaims(gojwt.SigningMethodES256, claims).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		for _, authorization := range []string{
			"Bearer " + token,
			"Basic " + base64.StdEncoding.EncodeToString([]byte(token+":")),
		} {
			if proxyId, err := authHeaderProxyId(authorization); err == nil {
				t.Errorf("%s: %.6s: opened proxy %s", what, authorization, proxyId)
			}
		}
		query := httptest.NewRequest(http.MethodGet, "https://proxy.service.example/?proxy="+url.QueryEscape(token), nil)
		header := httptest.NewRequest(http.MethodGet, "https://proxy.service.example/", nil)
		header.Header.Set("Authorization", "Bearer "+token)
		for form, r := range map[string]*http.Request{"query": query, "header": header} {
			if proxyId, err := deviceRpcSignedProxyId(r); err == nil {
				t.Errorf("%s: device rpc %s: opened proxy %s", what, form, proxyId)
			}
		}
	}
}
