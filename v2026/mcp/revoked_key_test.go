package mcp

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The mcp host takes our authorization server's access tokens alone, so a
// sign-in token is refused there whoever signed it, a revoked key too.
func TestMcpRefusesARevokedKeysToken(t *testing.T) {
	handler := testRefusalRouter(t)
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
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", what, recorder.Code)
		}
	}
}
