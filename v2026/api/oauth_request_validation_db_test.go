package api

// Through the router, against the database: the consent page's description of
// a request is validated before the sign-in is checked, and a token request
// that names no grant type is malformed.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

func oauthRequestValidationTestError(t testing.TB, w *httptest.ResponseRecorder) string {
	t.Helper()
	var refusal struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("answer %d is not an oauth error: %s", w.Code, w.Body.String())
	}
	return refusal.Error
}

// The consent page asked a signed out visitor to sign in for a request that
// could never be approved: the server answered login_required before it looked
// at the request. A request with an unknown client, an unregistered
// redirect_uri or no S256 challenge is now refused with its oauth error and no
// sign-in, a valid one is still answered login_required, and every refusal of
// a signed-in caller stays.
func TestOauthConsentValidatesTheRequestBeforeSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)

		redirectUri := "https://client.example/callback"
		clientId := oauthApprovalTestClient(t, ctx, "web", redirectUri)
		javascriptClientId := oauthApprovalTestClient(t, ctx, "native", "javascript:alert(document.domain)//")

		request := func(change func(request map[string]any)) map[string]any {
			request := oauthApprovalTestRequest(clientId, redirectUri)
			change(request)
			return request
		}

		cases := []struct {
			name    string
			request map[string]any
			error   string
		}{
			{"an unknown client", request(func(r map[string]any) { r["client_id"] = "urn_client_" + server.NewId().String() }), "invalid_client"},
			{"no client", request(func(r map[string]any) { delete(r, "client_id") }), "invalid_request"},
			{"an unregistered redirect_uri", request(func(r map[string]any) { r["redirect_uri"] = "https://elsewhere.example/callback" }), "invalid_request"},
			{"no code_challenge", request(func(r map[string]any) { delete(r, "code_challenge"); delete(r, "code_challenge_method") }), "invalid_request"},
			{"a plain code_challenge_method", request(func(r map[string]any) { r["code_challenge_method"] = "plain" }), "invalid_request"},
			{"a code_challenge that is not S256", request(func(r map[string]any) { r["code_challenge"] = "synthetic" }), "invalid_request"},
			{"a token response_type", request(func(r map[string]any) { r["response_type"] = "token" }), "invalid_request"},
			{"a registered javascript: redirect", oauthApprovalTestRequest(javascriptClientId, "javascript:alert(document.domain)//"), "invalid_request"},
		}
		for _, c := range cases {
			for _, authorization := range []string{"", self.key(), self.root()} {
				w := self.serve(http.MethodPost, "/oauth/consent", authorization, c.request)
				if w.Code != http.StatusBadRequest || oauthRequestValidationTestError(t, w) != c.error {
					t.Errorf("consent with %s (signed in %t): %d %s, want 400 %s", c.name, authorization != "", w.Code, w.Body.String(), c.error)
				}
			}
		}

		// a valid request: signed out, the page asks for a sign-in; an API key
		// is refused, as before; nothing is written
		valid := oauthApprovalTestRequest(clientId, redirectUri)
		if w := self.serve(http.MethodPost, "/oauth/consent", "", valid); w.Code != http.StatusUnauthorized || oauthRequestValidationTestError(t, w) != "login_required" {
			t.Errorf("signed out consent with a valid request: %d %s, want 401 login_required", w.Code, w.Body.String())
		}
		if w := self.serve(http.MethodPost, "/oauth/consent", "Bearer synthetic-invalid-token", valid); w.Code != http.StatusUnauthorized || oauthRequestValidationTestError(t, w) != "login_required" {
			t.Errorf("consent with an invalid token: %d %s, want 401 login_required", w.Code, w.Body.String())
		}
		if w := self.serve(http.MethodPost, "/oauth/consent", self.key(), valid); w.Code != http.StatusForbidden || oauthRequestValidationTestError(t, w) != "access_denied" {
			t.Errorf("consent with an API key: %d %s, want 403 access_denied", w.Code, w.Body.String())
		}
		for _, approvalClientId := range []string{clientId, javascriptClientId} {
			if consents, codes := oauthApprovalTestRows(ctx, approvalClientId); consents != 0 || codes != 0 {
				t.Errorf("client %s: %d consents and %d codes written", approvalClientId, consents, codes)
			}
		}
	})
}

// A token request from a registered client that names no grant type was
// answered unsupported_grant_type. rfc 6749 5.2 makes a missing required
// parameter invalid_request; a grant type the server does not support is
// still unsupported_grant_type.
func TestOauthTokenWithoutGrantTypeIsInvalidRequest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)

		redirectUri := "https://client.example/callback"
		clientId := oauthApprovalTestClient(t, ctx, "web", redirectUri)

		post := func(form url.Values) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
			r.RemoteAddr = "198.51.100.42:4000"
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			self.router.ServeHTTP(w, r)
			return w
		}

		w := post(url.Values{"client_id": {clientId}, "code": {"synthetic-code"}, "redirect_uri": {redirectUri}, "code_verifier": {oauthApprovalTestCodeVerifier}})
		if w.Code != http.StatusBadRequest || oauthRequestValidationTestError(t, w) != "invalid_request" {
			t.Errorf("token without grant_type: %d %s, want 400 invalid_request", w.Code, w.Body.String())
		}

		w = post(url.Values{"client_id": {clientId}, "grant_type": {"password"}})
		if w.Code != http.StatusBadRequest || oauthRequestValidationTestError(t, w) != "unsupported_grant_type" {
			t.Errorf("token with an unsupported grant_type: %d %s, want 400 unsupported_grant_type", w.Code, w.Body.String())
		}
	})
}
