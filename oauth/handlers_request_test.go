// The authorization server's answers to a request that leaves out what it
// must carry, through the http handlers, with no database: each is refused as
// invalid_request before any client lookup or sign-in.
package oauth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// Serves one request and decodes its rfc 6749 error.
func testOauthErrorResponse(t *testing.T, handler http.HandlerFunc, request *http.Request) (int, oauthError) {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler(recorder, request)
	var refusal oauthError
	if recorder.Code != http.StatusOK {
		if err := json.Unmarshal(recorder.Body.Bytes(), &refusal); err != nil {
			t.Fatalf("answer %d is not an oauth error: %q", recorder.Code, recorder.Body.String())
		}
	}
	return recorder.Code, refusal
}

func testFormRequest(path string, form url.Values) *http.Request {
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return request
}

// A token request without grant_type was answered unsupported_grant_type, or
// invalid_client when it named no client, though it names no grant type at
// all: rfc 6749 5.2 makes a missing required parameter invalid_request.
func TestTokenWithoutGrantTypeIsInvalidRequest(t *testing.T) {
	for _, form := range []url.Values{
		{},
		{"code": {"synthetic-code"}, "code_verifier": {testCodeVerifier}},
		{"grant_type": {""}, "refresh_token": {"synthetic-refresh-token"}},
	} {
		code, refusal := testOauthErrorResponse(t, TokenHandler, testFormRequest("/oauth/token", form))
		if code != http.StatusBadRequest || refusal.Error != "invalid_request" {
			t.Errorf("form %v: %d %+v, want 400 invalid_request", form, code, refusal)
		}
	}
}

// A grant type the server does not support is still unsupported_grant_type;
// the client is resolved first, as before, so a request that names no client
// is invalid_client.
func TestTokenWithUnknownGrantTypeKeepsItsRefusal(t *testing.T) {
	code, refusal := testOauthErrorResponse(t, TokenHandler, testFormRequest("/oauth/token", url.Values{"grant_type": {"password"}}))
	if code != http.StatusBadRequest || refusal.Error != "invalid_client" {
		t.Errorf("%d %+v, want 400 invalid_client", code, refusal)
	}
}

// A revocation without the token was answered 200, as for a revoked token,
// though rfc 7009 2.1 requires the token: it is invalid_request.
func TestRevokeWithoutTokenIsInvalidRequest(t *testing.T) {
	code, refusal := testOauthErrorResponse(t, RevokeHandler, testFormRequest("/oauth/revoke", url.Values{"token_type_hint": {"refresh_token"}}))
	if code != http.StatusBadRequest || refusal.Error != "invalid_request" {
		t.Errorf("%d %+v, want 400 invalid_request", code, refusal)
	}
}

// The consent page asked a signed out visitor to sign in before it learned the
// request could never be approved. A request without a client is refused as
// invalid_request first, with no sign-in.
func TestConsentRefusesARequestWithoutAClientBeforeSignIn(t *testing.T) {
	body, err := json.Marshal(&ConsentRequest{
		RedirectUri:         testRedirectUri,
		ResponseType:        "code",
		CodeChallenge:       testCodeChallenge(),
		CodeChallengeMethod: PkceMethodS256,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/oauth/consent", strings.NewReader(string(body))),
		httptest.NewRequest(http.MethodPost, "/oauth/consent", strings.NewReader("{")),
	} {
		code, refusal := testOauthErrorResponse(t, ConsentHandler, request)
		if code != http.StatusBadRequest || refusal.Error != "invalid_request" {
			t.Errorf("%d %+v, want 400 invalid_request", code, refusal)
		}
	}
}
