// The mcp host's answers to a browser and to a token it refuses, through the
// production routes (Routes) with the authorization server's own signer
// installed: no database, network or clock dependence.
package mcp

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/oauth"
	"github.com/urnetwork/server/v2026/router"
)

// The production routes, with a synthetic issuer and signer installed for the
// test's duration.
func testRefusalRouter(t *testing.T) http.Handler {
	t.Helper()
	restoreSigner, err := oauth.Testing_InstallSigner()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		restoreSigner()
	})
	return router.NewRouter(ctx, Routes())
}

// A token the verifier refuses was answered with the verifier's reason as the
// 401 body, and the reason can quote the token's own header: an unknown kid
// came back verbatim. The body is now the bare "invalid token" for every
// refusal, and the challenge still tells the client where to authorize.
func TestRefusedTokenBodyCarriesNoVerifierDetail(t *testing.T) {
	handler := testRefusalRouter(t)

	const kidMarker = "synthetic-unknown-kid-4f1c"
	foreignKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	unknownKid := gojwt.NewWithClaims(gojwt.SigningMethodES256, &oauth.AccessTokenClaims{
		NetworkId: server.NewId(),
		RegisteredClaims: gojwt.RegisteredClaims{
			Issuer:    oauth.Issuer(),
			Subject:   server.NewId().String(),
			Audience:  gojwt.ClaimStrings{McpResource},
			ExpiresAt: gojwt.NewNumericDate(server.NowUtc().Add(time.Hour)),
		},
	})
	unknownKid.Header["kid"] = kidMarker
	unknownKidToken, err := unknownKid.SignedString(foreignKey)
	if err != nil {
		t.Fatal(err)
	}

	mint := func(audience string, notAfter *time.Time) string {
		accessToken, _, err := oauth.MintAccessToken(&oauth.MintAccessTokenArgs{
			UserId:       server.NewId(),
			NetworkId:    server.NewId(),
			ClientId:     "https://client.example/oauth/client.json",
			Audience:     audience,
			Scopes:       []string{oauth.ScopeMcpRead},
			NotAfterTime: notAfter,
		})
		if err != nil {
			t.Fatal(err)
		}
		return accessToken
	}
	expired := server.NowUtc().Add(-time.Hour)

	for _, c := range []struct {
		name   string
		token  string
		detail []string
	}{
		{name: "unknown kid", token: unknownKidToken, detail: []string{kidMarker, "kid", "keyfunc"}},
		{name: "another resource", token: mint("https://other.example", nil), detail: []string{"audience", "other.example"}},
		{name: "expired", token: mint(McpResource, &expired), detail: []string{"expired", "claims"}},
		{name: "not a jwt", token: "synthetic.not-a.jwt", detail: []string{"malformed", "segment"}},
	} {
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
		request.Header.Set("Authorization", "Bearer "+c.token)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)

		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", c.name, recorder.Code)
		}
		body := recorder.Body.String()
		if body != "invalid token\n" {
			t.Errorf("%s: body %q, want the bare refusal", c.name, body)
		}
		for _, detail := range c.detail {
			if strings.Contains(strings.ToLower(body), strings.ToLower(detail)) {
				t.Errorf("%s: body %q carries %q", c.name, body, detail)
			}
		}
		challenge := recorder.Header().Get("WWW-Authenticate")
		if !strings.Contains(challenge, `error="invalid_token"`) || !strings.Contains(challenge, "resource_metadata=") {
			t.Errorf("%s: challenge %q", c.name, challenge)
		}
	}
}

// The protected resource metadata had two Access-Control-Allow-Origin values
// for an origin on the load balancer's allowlist: the sdk handler's "*" and
// the load balancer's echo, which a browser refuses. The service now leaves
// those origins to the load balancer and answers "*" for every other one, so
// each answer carries exactly one value, and none while the allowlist is
// unknown.
func TestProtectedResourceMetadataSendsOneAllowOrigin(t *testing.T) {
	handler := testRefusalRouter(t)

	serve := func(method string, origin string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, "/.well-known/oauth-protected-resource", nil)
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}

	restoreOrigins := controller.Testing_SetLbCorsOrigins([]string{"https://site.example"}, true)
	for _, c := range []struct {
		origin string
		want   []string
	}{
		{origin: "https://site.example", want: nil},
		{origin: "https://other.example", want: []string{"*"}},
		{origin: "", want: []string{"*"}},
	} {
		for _, method := range []string{http.MethodGet, http.MethodOptions} {
			recorder := serve(method, c.origin)
			if values := recorder.Header().Values("Access-Control-Allow-Origin"); !slices.Equal(values, c.want) {
				t.Errorf("%s origin %q: Access-Control-Allow-Origin %v, want %v", method, c.origin, values, c.want)
			}
		}
	}

	// the document is unchanged
	recorder := serve(http.MethodGet, "https://other.example")
	body, _ := io.ReadAll(recorder.Body)
	metadata := &oauth.ProtectedResourceMetadata{}
	if recorder.Code != http.StatusOK || json.Unmarshal(body, metadata) != nil || metadata.Resource != McpResource || len(metadata.AuthorizationServers) != 1 || metadata.AuthorizationServers[0] != oauth.Issuer() {
		t.Errorf("metadata %d %s", recorder.Code, body)
	}
	if recorder.Header().Get("Content-Type") != "application/json" {
		t.Errorf("content type %q", recorder.Header().Get("Content-Type"))
	}
	if recorder := serve(http.MethodOptions, "https://other.example"); recorder.Code != http.StatusNoContent {
		t.Errorf("preflight %d", recorder.Code)
	}
	restoreOrigins()

	// the load balancer answers every origin
	restoreOrigins = controller.Testing_SetLbCorsOrigins([]string{"*"}, true)
	for _, origin := range []string{"https://site.example", "https://other.example", ""} {
		if values := serve(http.MethodGet, origin).Header().Values("Access-Control-Allow-Origin"); values != nil {
			t.Errorf("with * on the list, origin %q: %v", origin, values)
		}
	}
	restoreOrigins()

	// the allowlist is unknown: never a second value
	restoreOrigins = controller.Testing_SetLbCorsOrigins(nil, false)
	for _, origin := range []string{"https://site.example", "https://other.example", ""} {
		if values := serve(http.MethodGet, origin).Header().Values("Access-Control-Allow-Origin"); values != nil {
			t.Errorf("with the list unknown, origin %q: %v", origin, values)
		}
	}
	restoreOrigins()
}
