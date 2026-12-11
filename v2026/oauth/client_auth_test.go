package oauth

// Coverage for confidential clients and for the defaults a generic oauth
// client relies on (no resource, no scope, no pkce from a confidential
// client), driven through the token handler so the wire forms are tested:
// basic and post credentials, and the 400/401 answers.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

const testZapierRedirectUri = "https://zapier.com/dashboard/auth/oauth/return/App252875CLIAPI/"

type testTokenRequest struct {
	form        url.Values
	basicId     string
	basicSecret string
}

func (self *testTokenRequest) do(handler http.HandlerFunc) (int, map[string]any, http.Header) {
	r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(self.form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if self.basicId != "" {
		r.SetBasicAuth(url.QueryEscape(self.basicId), url.QueryEscape(self.basicSecret))
	}
	w := httptest.NewRecorder()
	handler(w, r)
	body := map[string]any{}
	json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body, w.Header()
}

func TestRegisterConfidentialClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		// public by default: no secret
		public, secret, err := RegisterClient(ctx, &clientMetadataDocument{
			RedirectUris: []string{testZapierRedirectUri},
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, secret, "")
		connect.AssertEqual(t, public.Confidential(), false)

		for _, method := range []string{TokenEndpointAuthSecretBasic, TokenEndpointAuthSecretPost} {
			client, secret, err := RegisterClient(ctx, &clientMetadataDocument{
				RedirectUris:            []string{testZapierRedirectUri},
				TokenEndpointAuthMethod: method,
			})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, secret != "", true)

			// only the hash is stored, and it survives a reload
			loaded, err := GetClient(ctx, client.ClientId)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, loaded.Confidential(), true)
			connect.AssertEqual(t, string(loaded.SecretHash) != secret, true)
			connect.AssertEqual(t, string(loaded.SecretHash), string(tokenHash(secret)))
		}

		// a native app cannot keep a secret
		_, _, err = RegisterClient(ctx, &clientMetadataDocument{
			ApplicationType:         ApplicationTypeNative,
			RedirectUris:            []string{"http://127.0.0.1:1234/callback"},
			TokenEndpointAuthMethod: TokenEndpointAuthSecretBasic,
		})
		connect.AssertEqual(t, err != nil, true)

		// nor is an unknown method silently made public
		_, _, err = RegisterClient(ctx, &clientMetadataDocument{
			RedirectUris:            []string{testZapierRedirectUri},
			TokenEndpointAuthMethod: "private_key_jwt",
		})
		connect.AssertEqual(t, err != nil, true)
	})
}

// The flow a generic integration platform runs: no resource, no scope and no
// pkce on the authorization request, then the code exchanged with the client
// secret, then a refresh.
func TestConfidentialClientCodeFlowWithoutPkce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		client, secret, err := RegisterClient(ctx, &clientMetadataDocument{
			ClientName:              "Zapier",
			RedirectUris:            []string{testZapierRedirectUri},
			TokenEndpointAuthMethod: TokenEndpointAuthSecretBasic,
		})
		connect.AssertEqual(t, err, nil)
		user := testAuthorizingUser(t, ctx)

		authorize := func() string {
			code, err := Authorize(ctx, &AuthorizationRequest{
				ClientId:     client.ClientId,
				RedirectUri:  testZapierRedirectUri,
				ResponseType: "code",
				State:        "zap-state",
				// the consent page defaults the method even without a
				// challenge (handlers.go no longer does)
				CodeChallengeMethod: PkceMethodS256,
			}, user)
			connect.AssertEqual(t, err, nil)
			return code
		}

		codeForm := func(code string) url.Values {
			return url.Values{
				"grant_type":   {"authorization_code"},
				"code":         {code},
				"redirect_uri": {testZapierRedirectUri},
			}
		}

		// without the secret the code is not redeemable, and the failure
		// does not spend it
		code := authorize()
		form := codeForm(code)
		form.Set("client_id", client.ClientId)
		status, body, _ := (&testTokenRequest{form: form}).do(TokenHandler)
		connect.AssertEqual(t, status, http.StatusBadRequest)
		connect.AssertEqual(t, body["error"], "invalid_client")

		// a wrong secret by basic is a 401 with a basic challenge
		status, body, header := (&testTokenRequest{
			form:        codeForm(code),
			basicId:     client.ClientId,
			basicSecret: "wrong",
		}).do(TokenHandler)
		connect.AssertEqual(t, status, http.StatusUnauthorized)
		connect.AssertEqual(t, body["error"], "invalid_client")
		connect.AssertEqual(t, strings.HasPrefix(header.Get("WWW-Authenticate"), "Basic"), true)

		// the right secret by basic redeems it
		status, body, _ = (&testTokenRequest{
			form:        codeForm(code),
			basicId:     client.ClientId,
			basicSecret: secret,
		}).do(TokenHandler)
		connect.AssertEqual(t, status, http.StatusOK)
		accessToken, _ := body["access_token"].(string)
		refreshToken, _ := body["refresh_token"].(string)
		connect.AssertEqual(t, refreshToken != "", true)
		// the default scope: the mcp scopes, with a refresh token
		connect.AssertEqual(t, body["scope"], FormatScope(append(McpResourceScopes(), ScopeOfflineAccess)))

		// and the token is for the default resource
		claims, err := VerifyAccessToken(accessToken, DefaultResource)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, claims.Subject, user.UserId.String())

		// the secret in the body (client_secret_post) works too
		form = codeForm(authorize())
		form.Set("client_id", client.ClientId)
		form.Set("client_secret", secret)
		status, _, _ = (&testTokenRequest{form: form}).do(TokenHandler)
		connect.AssertEqual(t, status, http.StatusOK)

		// but not both methods at once
		form = codeForm(authorize())
		form.Set("client_secret", secret)
		status, _, _ = (&testTokenRequest{form: form, basicId: client.ClientId, basicSecret: secret}).do(TokenHandler)
		connect.AssertEqual(t, status, http.StatusUnauthorized)

		// a refresh also needs the secret
		refreshForm := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}, "client_id": {client.ClientId}}
		status, _, _ = (&testTokenRequest{form: refreshForm}).do(TokenHandler)
		connect.AssertEqual(t, status, http.StatusBadRequest)
		refreshForm.Del("client_id")
		status, body, _ = (&testTokenRequest{form: refreshForm, basicId: client.ClientId, basicSecret: secret}).do(TokenHandler)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, body["refresh_token"] != refreshToken, true)
	})
}

// A code minted without a challenge must never be redeemable without client
// authentication, even if it somehow reached a public path.
func TestCodeWithoutPkceNeedsClientAuthentication(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		client, _, err := RegisterClient(ctx, &clientMetadataDocument{
			RedirectUris:            []string{testZapierRedirectUri},
			TokenEndpointAuthMethod: TokenEndpointAuthSecretPost,
		})
		connect.AssertEqual(t, err, nil)
		user := testAuthorizingUser(t, ctx)

		code, err := Authorize(ctx, &AuthorizationRequest{
			ClientId:     client.ClientId,
			RedirectUri:  testZapierRedirectUri,
			ResponseType: "code",
		}, user)
		connect.AssertEqual(t, err, nil)

		_, err = ExchangeCode(ctx, &ExchangeCodeArgs{
			Code:        code,
			ClientId:    client.ClientId,
			RedirectUri: testZapierRedirectUri,
		})
		connect.AssertEqual(t, err != nil, true)
	})
}

// A public client still must use pkce, and still may not present a secret.
func TestPublicClientRulesUnchanged(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		client := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		user := testAuthorizingUser(t, ctx)

		request := testAuthorizationRequest(client, []string{ScopeMcpRead})
		request.CodeChallenge = ""
		_, err := Authorize(ctx, request, user)
		connect.AssertEqual(t, err != nil, true)

		// no resource and no scope are defaulted for a public client too
		request = testAuthorizationRequest(client, nil)
		request.Resource = ""
		code, err := Authorize(ctx, request, user)
		connect.AssertEqual(t, err, nil)

		form := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"redirect_uri":  {testRedirectUri},
			"client_id":     {client.ClientId},
			"code_verifier": {testCodeVerifier},
			"client_secret": {"anything"},
		}
		status, body, _ := (&testTokenRequest{form: form}).do(TokenHandler)
		connect.AssertEqual(t, status, http.StatusBadRequest)
		connect.AssertEqual(t, body["error"], "invalid_client")

		form.Del("client_secret")
		status, body, _ = (&testTokenRequest{form: form}).do(TokenHandler)
		connect.AssertEqual(t, status, http.StatusOK)
		_, err = VerifyAccessToken(body["access_token"].(string), DefaultResource)
		connect.AssertEqual(t, err, nil)
	})
}
