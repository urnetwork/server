package oauth

// Coverage for confidential clients and for the defaults a generic oauth
// client relies on (no resource, no scope, no pkce from a confidential
// client), driven through the token handler so the wire forms are tested:
// basic and post credentials, and the 400/401 answers.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

const testZapierRedirectUri = "https://automation.example/dashboard/auth/oauth/return/App000000CLIAPI/"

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

func clientAuthTestRequest(path string, form url.Values, authorization string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	// each request from a caller of its own, in its own /56, so the
	// metadata fetches these tests make are not metered against one caller
	// (rate_limit.go)
	callerId := server.NewId()
	r.RemoteAddr = fmt.Sprintf("[2001:db8:%x:%x00::1]:4000", callerId[12:14], callerId[14:15])
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	return r
}

// rfc 6749 2.3.1: the id and secret are form-urlencoded, then joined
func clientAuthTestBasic(clientId string, secret string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(clientId)+":"+url.QueryEscape(secret)))
}

func clientAuthTestResponse(handler http.HandlerFunc, r *http.Request) (int, oauthError, http.Header) {
	w := httptest.NewRecorder()
	handler(w, r)
	var refusal oauthError
	json.Unmarshal(w.Body.Bytes(), &refusal)
	return w.Code, refusal, w.Header()
}

// A client id that resolves to no client is the client's mistake, answered
// invalid_client (rfc 6749 5.2), never 500. On 2026-12-15 an outside client
// sent a client id metadata document url whose document claimed another
// client_id, and every token request was answered 500 server_error:
// AuthenticateClient wrapped only an unregistered id as invalid_client, so a
// document error reached writeClientAuthError unwrapped. Each way a client id
// can fail to resolve is checked, with form and with basic credentials, and at
// the revocation endpoint, which answers through the same path.
func TestTokenEndpointUnresolvableClientIsInvalidClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		// serves client id metadata documents, one way of failing per path;
		// a document's own id is the url it is fetched from
		documentServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			self := "https://" + r.Host + r.URL.Path
			document := func(value map[string]any) {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(value)
			}
			switch r.URL.Path {
			case "/valid.json":
				document(map[string]any{"client_id": self, "redirect_uris": []string{testRedirectUri}})
			case "/claims-another-id.json":
				document(map[string]any{"client_id": "https://" + r.Host + "/another.json", "redirect_uris": []string{testRedirectUri}})
			case "/not-json.json":
				w.Write([]byte("<html>not a document</html>"))
			case "/no-redirect-uris.json":
				document(map[string]any{"client_id": self})
			case "/bad-redirect-uri.json":
				document(map[string]any{"client_id": self, "redirect_uris": []string{"https://client.example/callback#fragment"}})
			case "/reserved-name.json":
				document(map[string]any{"client_id": self, "client_name": "URnetwork", "redirect_uris": []string{testRedirectUri}})
			case "/cut-short.json":
				// promises more body than it sends, so the connection
				// closes mid-body
				w.Header().Set("Content-Length", "4096")
				w.Write([]byte(`{"client_id": `))
			default:
				http.NotFound(w, r)
			}
		}))
		defer documentServer.Close()

		allowPrivateTargets, tlsClientConfig := cimdAllowPrivateTargets, cimdTlsClientConfig
		defer func() {
			cimdAllowPrivateTargets, cimdTlsClientConfig = allowPrivateTargets, tlsClientConfig
		}()
		cimdTlsClientConfig = documentServer.Client().Transport.(*http.Transport).TLSClientConfig

		// a document host that refuses the connection
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		connect.AssertEqual(t, err, nil)
		refusingHost := listener.Addr().String()
		listener.Close()

		// the document server is reachable and trusted: a valid document
		// resolves, so each failure below is the document's own
		cimdAllowPrivateTargets = true
		validClientId := documentServer.URL + "/valid.json"
		r := clientAuthTestRequest("/oauth/token", url.Values{"client_id": {validClientId}}, "")
		r.ParseForm()
		authenticated, err := AuthenticateClient(ctx, r)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, authenticated.ClientId, validClientId)
		// past client authentication: only the grant type is refused
		status, refusal, _ := clientAuthTestResponse(TokenHandler, clientAuthTestRequest("/oauth/token", url.Values{"client_id": {validClientId}, "grant_type": {"password"}}, ""))
		connect.AssertEqual(t, status, http.StatusBadRequest)
		connect.AssertEqual(t, refusal.Error, "unsupported_grant_type")

		cases := []struct {
			name         string
			clientId     string
			allowPrivate bool
			// the error wrapped as invalid_client, and the detail that shows
			// which check refused the client
			kind   error
			detail string
		}{
			{"unregistered id", "urn_client_" + server.NewId().String(), false, ErrUnknownClient, "unknown client"},
			// the 2026-12-15 case
			{"document claims another client_id", documentServer.URL + "/claims-another-id.json", true, ErrInvalidClientMeta, "client_id does not match the document url"},
			{"document not found", documentServer.URL + "/missing.json", true, ErrInvalidClientMeta, "status 404"},
			{"document not json", documentServer.URL + "/not-json.json", true, ErrInvalidClientMeta, "invalid character"},
			{"document without redirect_uris", documentServer.URL + "/no-redirect-uris.json", true, ErrInvalidClientMeta, "no redirect_uris"},
			{"document with a bad redirect_uri", documentServer.URL + "/bad-redirect-uri.json", true, ErrInvalidRedirect, "fragment"},
			{"document with a reserved client_name", documentServer.URL + "/reserved-name.json", true, ErrReservedClientName, "reserved"},
			{"document body cut short", documentServer.URL + "/cut-short.json", true, ErrInvalidClientMeta, "unexpected EOF"},
			{"document host refuses the connection", "https://" + refusingHost + "/client.json", true, ErrInvalidClientMeta, "refused"},
			{"document id with a fragment", "https://client.example/client.json#fragment", false, ErrInvalidClientMeta, "fragment"},
			{"loopback document id", "https://127.0.0.1/client.json", false, ErrInvalidClientMeta, "loopback"},
		}
		for _, c := range cases {
			cimdAllowPrivateTargets = c.allowPrivate

			r := clientAuthTestRequest("/oauth/token", url.Values{"client_id": {c.clientId}}, "")
			r.ParseForm()
			_, err := AuthenticateClient(ctx, r)
			if !errors.Is(err, ErrInvalidClient) || !errors.Is(err, c.kind) || !strings.Contains(err.Error(), c.detail) {
				t.Errorf("%s: client authentication error = %v, want invalid_client wrapping %q (%s)", c.name, err, c.kind, c.detail)
			}

			codeForm := func() url.Values {
				return url.Values{"grant_type": {"authorization_code"}, "code": {"code"}, "redirect_uri": {testRedirectUri}}
			}

			// form credentials: 400, no challenge
			form := codeForm()
			form.Set("client_id", c.clientId)
			status, refusal, header := clientAuthTestResponse(TokenHandler, clientAuthTestRequest("/oauth/token", form, ""))
			if status != http.StatusBadRequest || refusal.Error != "invalid_client" || header.Get("WWW-Authenticate") != "" {
				t.Errorf("%s: token with form credentials = %d %+v (challenge %q), want 400 invalid_client", c.name, status, refusal, header.Get("WWW-Authenticate"))
			}

			// basic credentials: 401 with a basic challenge
			status, refusal, header = clientAuthTestResponse(TokenHandler, clientAuthTestRequest("/oauth/token", codeForm(), clientAuthTestBasic(c.clientId, "secret")))
			if status != http.StatusUnauthorized || refusal.Error != "invalid_client" || !strings.HasPrefix(header.Get("WWW-Authenticate"), "Basic") {
				t.Errorf("%s: token with basic credentials = %d %+v (challenge %q), want 401 invalid_client with a Basic challenge", c.name, status, refusal, header.Get("WWW-Authenticate"))
			}

			// revocation
			status, refusal, _ = clientAuthTestResponse(RevokeHandler, clientAuthTestRequest("/oauth/revoke", url.Values{"token": {"token"}, "client_id": {c.clientId}}, ""))
			if status != http.StatusBadRequest || refusal.Error != "invalid_client" {
				t.Errorf("%s: revoke = %d %+v, want 400 invalid_client", c.name, status, refusal)
			}
		}
	})
}

// The credential checks made before a client id is resolved refuse the
// client's mistakes too: 400, or 401 with a basic challenge when the client
// used basic. None of them reaches the database.
func TestTokenEndpointCredentialErrorsAreInvalidClient(t *testing.T) {
	cases := []struct {
		name          string
		form          url.Values
		authorization string
		status        int
	}{
		{"no client_id", url.Values{}, "", http.StatusBadRequest},
		{"basic and a client_secret in the body", url.Values{"client_secret": {"secret"}}, clientAuthTestBasic("urn_client_a", "secret"), http.StatusUnauthorized},
		{"basic and a different client_id in the body", url.Values{"client_id": {"urn_client_b"}}, clientAuthTestBasic("urn_client_a", "secret"), http.StatusUnauthorized},
		{"basic credentials not form-urlencoded", url.Values{}, "Basic " + base64.StdEncoding.EncodeToString([]byte("%zz:secret")), http.StatusUnauthorized},
	}
	for _, c := range cases {
		form := url.Values{"grant_type": {"authorization_code"}, "code": {"code"}}
		for key, values := range c.form {
			form[key] = values
		}
		status, refusal, header := clientAuthTestResponse(TokenHandler, clientAuthTestRequest("/oauth/token", form, c.authorization))
		challenged := strings.HasPrefix(header.Get("WWW-Authenticate"), "Basic")
		if status != c.status || refusal.Error != "invalid_client" || challenged != (c.status == http.StatusUnauthorized) {
			t.Errorf("%s: token = %d %+v (challenge %q), want %d invalid_client", c.name, status, refusal, header.Get("WWW-Authenticate"), c.status)
		}
	}
}

// A server fault is not the client's mistake: it stays 500 server_error, with
// no basic challenge, whichever credentials the client sent. (A database
// failure while resolving a client panics out of AuthenticateClient, so it is
// never answered invalid_client either.)
func TestWriteClientAuthErrorKeepsServerFaultsAt500(t *testing.T) {
	for _, usedBasic := range []bool{false, true} {
		w := httptest.NewRecorder()
		writeClientAuthError(w, errors.New("synthetic server fault"), usedBasic)
		var refusal oauthError
		json.Unmarshal(w.Body.Bytes(), &refusal)
		if w.Code != http.StatusInternalServerError || refusal.Error != "server_error" || w.Header().Get("WWW-Authenticate") != "" {
			t.Errorf("basic %t: server fault = %d %+v (challenge %q), want 500 server_error", usedBasic, w.Code, refusal, w.Header().Get("WWW-Authenticate"))
		}
	}
}
