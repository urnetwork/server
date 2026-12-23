package controller

// Sign in with X's start and callback (auth_x_oauth_controller.go): the start
// sends the browser to X with the server's client and a PKCE challenge of the
// state, the callback redeems the code with HTTP Basic and the derived
// verifier, reads the account and returns the api's identity token to the
// app's scheme or ur.io's fragment, and every refusal goes back to the
// attempt. All ids, secrets and accounts are synthetic.

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026/session"
)

const xOAuthTestNonce = "n0nce-ABCDEFGHIJKLMNOPQRSTUVWXYZ_0123"

type xOAuthFake struct {
	server        *httptest.Server
	tokenForm     url.Values
	authorization string
	bearer        string
	tokenStatus   int
	tokenBody     map[string]any
	userStatus    int
	userBody      map[string]any
	// the verifier the token endpoint accepts; another one is invalid_grant
	verifier string
}

func newXOAuthFake(t *testing.T) *xOAuthFake {
	t.Helper()
	fake := &xOAuthFake{
		tokenStatus: http.StatusOK,
		tokenBody:   map[string]any{"token_type": "bearer", "access_token": "synthetic-access-token", "expires_in": 7200},
		userStatus:  http.StatusOK,
		userBody: map[string]any{"data": map[string]any{
			"id":              "1234567890",
			"name":            "Synthetic Person",
			"username":        "Synthetic_Handle",
			"confirmed_email": "person@example.com",
		}},
	}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/2/oauth2/token":
			if r.Method != http.MethodPost || r.ParseForm() != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fake.tokenForm = r.PostForm
			fake.authorization = r.Header.Get("Authorization")
			if fake.verifier != "" && r.PostForm.Get("code_verifier") != fake.verifier {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
				return
			}
			w.WriteHeader(fake.tokenStatus)
			json.NewEncoder(w).Encode(fake.tokenBody)
		case "/2/users/me":
			fake.bearer = r.Header.Get("Authorization")
			w.WriteHeader(fake.userStatus)
			json.NewEncoder(w).Encode(fake.userBody)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func withXOAuthTestClient(t *testing.T, fake *xOAuthFake, client *session.XSignInClient) {
	t.Helper()
	previousTokenUrl := xOAuthTokenUrl
	previousUserUrl := xOAuthUserUrl
	previousClient := xOAuthClientFunc
	if fake != nil {
		xOAuthTokenUrl = fake.server.URL + "/2/oauth2/token"
		xOAuthUserUrl = fake.server.URL + "/2/users/me?user.fields=confirmed_email,username,name"
	}
	xOAuthClientFunc = func() (*session.XSignInClient, bool) {
		return client, client != nil
	}
	// the token is minted and verified with the same client
	pop := session.Testing_SetXSignInClient(client)
	t.Cleanup(func() {
		xOAuthTokenUrl = previousTokenUrl
		xOAuthUserUrl = previousUserUrl
		xOAuthClientFunc = previousClient
		pop()
	})
}

func xOAuthTestClient() *session.XSignInClient {
	return &session.XSignInClient{ClientId: "synthetic-x-client", ClientSecret: "synthetic-x-secret"}
}

func TestXOAuthStartSendsTheBrowserToX(t *testing.T) {
	withXOAuthTestClient(t, nil, xOAuthTestClient())
	state := appleOAuthTestState("android")
	rec := httptest.NewRecorder()
	XOAuthStart(rec, microsoftOAuthTestRequest("/auth/x/start", url.Values{"state": {state}, "nonce": {xOAuthTestNonce}}))
	location := microsoftOAuthTestLocation(t, rec)
	if location.Scheme+"://"+location.Host+location.Path != xOAuthAuthorizeUrl {
		t.Fatalf("redirect to %q", location.String())
	}
	q := location.Query()
	providerState := state + "~" + xOAuthTestNonce
	for key, want := range map[string]string{
		"response_type":         "code",
		"client_id":             "synthetic-x-client",
		"redirect_uri":          "https://api.bringyour.com/auth/x/callback",
		"scope":                 "tweet.read users.read users.email",
		"state":                 providerState,
		"code_challenge":        xOAuthCodeChallenge(xOAuthCodeVerifier(xOAuthTestClient(), providerState)),
		"code_challenge_method": "S256",
	} {
		if q.Get(key) != want {
			t.Errorf("%s = %q, want %q", key, q.Get(key), want)
		}
	}
	if len(q.Get("state")) > 500 {
		t.Errorf("X's state is at most 500 characters, got %d", len(q.Get("state")))
	}
	if strings.Contains(location.String(), "synthetic-x-secret") || q.Has("code_verifier") {
		t.Fatal("the start leaked the secret or the verifier")
	}
}

// A malformed state has nowhere to go back to; a malformed nonce or a server
// without an X client goes back to the app with the error; the web platform
// goes back to ur.io's fragment.
func TestXOAuthStartRefusals(t *testing.T) {
	withXOAuthTestClient(t, nil, xOAuthTestClient())
	for _, state := range []string{"", "has space", "has~tilde", strings.Repeat("a", 401)} {
		rec := httptest.NewRecorder()
		XOAuthStart(rec, microsoftOAuthTestRequest("/auth/x/start", url.Values{"state": {state}, "nonce": {xOAuthTestNonce}}))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("state %q: status %d, want 400", state, rec.Code)
		}
	}
	state := appleOAuthTestState("windows")
	for _, nonce := range []string{"", "short", "has~tilde-and-is-long-enough", strings.Repeat("n", 65)} {
		rec := httptest.NewRecorder()
		XOAuthStart(rec, microsoftOAuthTestRequest("/auth/x/start", url.Values{"state": {state}, "nonce": {nonce}}))
		location := microsoftOAuthTestLocation(t, rec)
		if location.Scheme != "urnetwork" || location.Host != "oauth" || location.Path != "/x" || location.Query().Get("error") != "invalid_request" {
			t.Errorf("nonce %q: redirect %q", nonce, location.String())
		}
	}

	withXOAuthTestClient(t, nil, nil)
	rec := httptest.NewRecorder()
	XOAuthStart(rec, microsoftOAuthTestRequest("/auth/x/start", url.Values{"state": {appleOAuthTestState("ios")}, "nonce": {xOAuthTestNonce}}))
	if location := microsoftOAuthTestLocation(t, rec); location.Scheme != "urnetwork" || location.Path != "/x" || location.Query().Get("error") != "not_configured" {
		t.Errorf("not configured: redirect %q", location.String())
	}
	webState := appleOAuthTestState("web")
	rec = httptest.NewRecorder()
	XOAuthStart(rec, microsoftOAuthTestRequest("/auth/x/start", url.Values{"state": {webState}, "nonce": {xOAuthTestNonce}}))
	location := microsoftOAuthTestLocation(t, rec)
	if location.Scheme+"://"+location.Host+location.Path != xOAuthDefaultWebReturnUrl {
		t.Fatalf("web not configured: redirect %q", location.String())
	}
	if fragment, err := url.ParseQuery(location.Fragment); err != nil || fragment.Get("error") != "not_configured" || fragment.Get("state") != webState {
		t.Fatalf("web not configured: fragment %q", location.Fragment)
	}
}

func xOAuthTestCallback(t *testing.T, query url.Values) *url.URL {
	t.Helper()
	rec := httptest.NewRecorder()
	XOAuthCallback(rec, microsoftOAuthTestRequest("/auth/x/callback", query))
	return microsoftOAuthTestLocation(t, rec)
}

// The callback redeems the code with the client's Basic credentials and the
// verifier of the state, reads the account with the access token, and returns
// the api's identity token, which signs in as the account's confirmed email
// and carries the attempt's nonce and the handle.
func TestXOAuthCallbackReturnsTheApisIdentityToken(t *testing.T) {
	fake := newXOAuthFake(t)
	withXOAuthTestClient(t, fake, xOAuthTestClient())
	state := appleOAuthTestState("ios")
	providerState := state + "~" + xOAuthTestNonce
	fake.verifier = xOAuthCodeVerifier(xOAuthTestClient(), providerState)

	location := xOAuthTestCallback(t, url.Values{"state": {providerState}, "code": {"synthetic-code"}})
	if location.Scheme != "urnetwork" || location.Host != "oauth" || location.Path != "/x" {
		t.Fatalf("redirect %q", location.String())
	}
	q := location.Query()
	if q.Get("state") != state || q.Get("error") != "" {
		t.Fatalf("redirect %q", location.String())
	}
	wantBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("synthetic-x-client:synthetic-x-secret"))
	if fake.authorization != wantBasic {
		t.Fatalf("token authorization %q", fake.authorization)
	}
	for key, want := range map[string]string{
		"grant_type":    "authorization_code",
		"code":          "synthetic-code",
		"redirect_uri":  "https://api.bringyour.com/auth/x/callback",
		"code_verifier": fake.verifier,
	} {
		if fake.tokenForm.Get(key) != want {
			t.Errorf("token form %s = %q, want %q", key, fake.tokenForm.Get(key), want)
		}
	}
	if fake.tokenForm.Has("client_secret") {
		t.Error("the secret went in the form")
	}
	if fake.bearer != "Bearer synthetic-access-token" {
		t.Fatalf("user lookup authorization %q", fake.bearer)
	}
	idToken := q.Get("id_token")
	xJwt, err := session.ParseXJwt(idToken)
	if err != nil {
		t.Fatal(err)
	}
	if xJwt.UserAuth != "person@example.com" || xJwt.Username != "Synthetic_Handle" || xJwt.UserId != "1234567890" {
		t.Fatalf("token names %+v", xJwt)
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.Split(idToken, ".")[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil || claims["nonce"] != xOAuthTestNonce {
		t.Fatalf("nonce claim %v (%v)", claims["nonce"], err)
	}
}

// A state changed on the way back derives another verifier, so X refuses the
// code: a code is redeemed only with the state it began with.
func TestXOAuthCallbackWithAnotherStateIsRefused(t *testing.T) {
	fake := newXOAuthFake(t)
	withXOAuthTestClient(t, fake, xOAuthTestClient())
	state := appleOAuthTestState("android")
	fake.verifier = xOAuthCodeVerifier(xOAuthTestClient(), state+"~"+xOAuthTestNonce)

	location := xOAuthTestCallback(t, url.Values{"state": {state + "~" + "another-nonce-0123456789"}, "code": {"synthetic-code"}})
	if location.Scheme != "ur" || location.Query().Get("id_token") != "" || !strings.Contains(location.Query().Get("error"), "invalid_grant") {
		t.Fatalf("redirect %q", location.String())
	}
}

func TestXOAuthCallbackRefusals(t *testing.T) {
	fake := newXOAuthFake(t)
	withXOAuthTestClient(t, fake, xOAuthTestClient())
	state := appleOAuthTestState("linux")
	providerState := state + "~" + xOAuthTestNonce

	// a state without the nonce has nowhere to go back to
	rec := httptest.NewRecorder()
	XOAuthCallback(rec, microsoftOAuthTestRequest("/auth/x/callback", url.Values{"state": {state}, "code": {"c"}}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("state without nonce: status %d", rec.Code)
	}

	errorOf := func(query url.Values) string {
		location := xOAuthTestCallback(t, query)
		if location.Query().Get("state") != state || location.Query().Get("id_token") != "" {
			t.Fatalf("redirect %q", location.String())
		}
		return location.Query().Get("error")
	}
	if got := errorOf(url.Values{"state": {providerState}, "error": {"access_denied"}}); got != "access_denied" {
		t.Errorf("backed out: %q", got)
	}
	if got := errorOf(url.Values{"state": {providerState}}); got != "X did not return an authorization code." {
		t.Errorf("no code: %q", got)
	}

	// an account without a confirmed email does not sign in
	fake.userBody = map[string]any{"data": map[string]any{"id": "1234567890", "username": "no_email"}}
	if got := errorOf(url.Values{"state": {providerState}, "code": {"c"}}); got != xOAuthNoEmailMessage {
		t.Errorf("no email: %q", got)
	}

	// the api's X credits exhausted
	fake.userStatus = http.StatusPaymentRequired
	if got := errorOf(url.Values{"state": {providerState}, "code": {"c"}}); got != "X's account lookup answered 402." {
		t.Errorf("lookup refused: %q", got)
	}

	fake.tokenStatus = http.StatusBadRequest
	fake.tokenBody = map[string]any{"error": "invalid_request", "error_description": "trace 123"}
	if got := errorOf(url.Values{"state": {providerState}, "code": {"c"}}); got != "X rejected the sign-in: invalid_request." {
		t.Errorf("code refused: %q", got)
	}

	withXOAuthTestClient(t, fake, nil)
	if got := errorOf(url.Values{"state": {providerState}, "code": {"c"}}); got != "not_configured" {
		t.Errorf("not configured: %q", got)
	}
}

// The web platform returns to ur.io's X callback page with the result in the
// fragment.
func TestXOAuthCallbackWebReturnsInTheFragment(t *testing.T) {
	fake := newXOAuthFake(t)
	withXOAuthTestClient(t, fake, xOAuthTestClient())
	webState := appleOAuthTestState("web")
	location := xOAuthTestCallback(t, url.Values{"state": {webState + "~" + xOAuthTestNonce}, "code": {"c"}})
	if location.Scheme+"://"+location.Host+location.Path != xOAuthDefaultWebReturnUrl || location.RawQuery != "" {
		t.Fatalf("redirect %q", location.String())
	}
	fragment, err := url.ParseQuery(location.Fragment)
	if err != nil || fragment.Get("state") != webState || fragment.Get("id_token") == "" {
		t.Fatalf("fragment %q", location.Fragment)
	}
}
