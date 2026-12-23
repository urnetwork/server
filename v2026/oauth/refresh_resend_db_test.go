package oauth

// A refresh whose answer is lost is sent again by the client, with the token
// it still holds. The rotation had retired that token, so the resend tripped
// reuse detection and revoked the grant, the token in the lost answer
// included (refresh_replay.go). These tests use only the token endpoint, so
// they also run against a server without the replay, where they fail.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// The oauth issuer and signer key of vault auth.yml, which the test vault does
// not hold: a synthetic issuer and a P-256 key of the test's own, for the
// tests that mint tokens. Restored when the test ends.
func installTestOauthSigner(t testing.TB) {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	kid, err := SignerKid(&privateKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	config := &oauthConfig{
		Issuer:                "https://oauth.example",
		AuthorizationEndpoint: "https://oauth.example/authorize",
		SignerKeys:            []*signerKeyConfig{{Kid: kid, Alg: signerAlgEs256}},
	}
	keys := []*SignerKey{{Kid: kid, Alg: signerAlgEs256, PrivateKey: privateKey}}
	previousConfig, previousSignerKeys := Config, signerKeys
	Config = func() *oauthConfig { return config }
	signerKeys = func() []*SignerKey { return keys }
	t.Cleanup(func() {
		Config, signerKeys = previousConfig, previousSignerKeys
	})
}

// A client approved for offline access, and the refresh token its code was
// exchanged for.
func testRefreshGrant(t testing.TB, ctx context.Context) (*Client, string) {
	t.Helper()
	client := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
	user := testAuthorizingUser(t, ctx)
	request := testAuthorizationRequest(client, []string{ScopeOfflineAccess, ScopeMcpRead})
	code, err := Authorize(ctx, request, user)
	connect.AssertEqual(t, err, nil)
	exchanged, err := ExchangeCode(ctx, &ExchangeCodeArgs{
		Code:         code,
		ClientId:     client.ClientId,
		RedirectUri:  request.RedirectUri,
		CodeVerifier: testCodeVerifier,
		Resource:     testResource,
	})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, exchanged.RefreshToken != "", true)
	return client, exchanged.RefreshToken
}

// Posts a refresh to the token endpoint from remoteAddr, as a client does.
func testPostRefresh(ctx context.Context, clientId string, refreshToken string, scope string, remoteAddr string) *httptest.ResponseRecorder {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", clientId)
	if scope != "" {
		form.Set("scope", scope)
	}
	r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode())).WithContext(ctx)
	r.RemoteAddr = remoteAddr
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	TokenHandler(w, r)
	return w
}

func testRefreshAnswer(t testing.TB, w *httptest.ResponseRecorder) *TokenResponse {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("the refresh was answered %d: %s", w.Code, w.Body.String())
	}
	response := &TokenResponse{}
	if err := json.Unmarshal(w.Body.Bytes(), response); err != nil {
		t.Fatal(err)
	}
	return response
}

// The root cause: a refresh resent by its client after its answer was lost is
// answered with that answer, the same successor and access token, and the
// grant lives on: the successor refreshes. Before, the resend was refused as
// reuse and revoked the grant, the successor in the lost answer included.
func TestRefreshResentAfterALostAnswerKeepsTheGrant(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, refreshToken := testRefreshGrant(t, ctx)

		// rotated; the answer is lost on the way back
		lost := testPostRefresh(ctx, client.ClientId, refreshToken, "", "203.0.113.10:40000")
		// the client's resend: the same request, from the same address
		resent := testPostRefresh(ctx, client.ClientId, refreshToken, "", "203.0.113.10:40001")

		lostAnswer := testRefreshAnswer(t, lost)
		if resent.Code != http.StatusOK {
			t.Fatalf("the resend of a refresh whose answer was lost was answered %d: %s", resent.Code, resent.Body.String())
		}
		resentAnswer := testRefreshAnswer(t, resent)
		connect.AssertEqual(t, resentAnswer.RefreshToken, lostAnswer.RefreshToken)
		connect.AssertEqual(t, resentAnswer.AccessToken, lostAnswer.AccessToken)
		connect.AssertEqual(t, resentAnswer.RefreshToken != refreshToken, true)

		// the grant lives: the successor rotates
		next := testRefreshAnswer(t, testPostRefresh(ctx, client.ClientId, resentAnswer.RefreshToken, "", "203.0.113.10:40002"))
		connect.AssertEqual(t, next.RefreshToken != resentAnswer.RefreshToken, true)
	})
}
