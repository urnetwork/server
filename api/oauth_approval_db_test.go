package api

// End to end through the router, against the database: what the ur.io consent
// page calls, /oauth/consent for the screen and /oauth/authorize on Allow.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/oauth"
)

const oauthApprovalTestCodeVerifier = "oauth-approval-test-code-verifier-oauth-approval-test"

// Registers a client as registration stored one, whatever its redirect uris.
func oauthApprovalTestClient(t testing.TB, ctx context.Context, applicationType string, redirectUri string) string {
	t.Helper()
	clientId := "urn_client_" + server.NewId().String()
	redirectUrisJson, err := json.Marshal([]string{redirectUri})
	server.Raise(err)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO oauth_client (client_id, client_type, client_name, application_type, redirect_uris_json)
			VALUES ($1, 'dynamic', 'Claude', $2, $3)
			`,
			clientId,
			applicationType,
			string(redirectUrisJson),
		))
	})
	return clientId
}

func oauthApprovalTestRequest(clientId string, redirectUri string) map[string]any {
	sum := sha256.Sum256([]byte(oauthApprovalTestCodeVerifier))
	return map[string]any{
		"client_id":             clientId,
		"redirect_uri":          redirectUri,
		"response_type":         "code",
		"scope":                 "offline_access mcp:read mcp:fetch",
		"state":                 "approval-test-state",
		"code_challenge":        base64.RawURLEncoding.EncodeToString(sum[:]),
		"code_challenge_method": "S256",
		"resource":              "https://mcp.bringyour.com",
	}
}

func oauthApprovalTestRows(ctx context.Context, clientId string) (consents int, codes int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM oauth_consent WHERE client_id = $1`, clientId).Scan(&consents))
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM oauth_authorization_code WHERE client_id = $1`, clientId).Scan(&codes))
	})
	return
}

// Only a person signed in to the account reads the consent screen and approves
// an application. Before, an API key approved one: anyone holding a key could
// connect an application to the account, and its grant outlived the key.
func TestOauthApprovalNeedsASignedInUser(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)

		redirectUri := "https://client.example/callback"
		clientId := oauthApprovalTestClient(t, ctx, "web", redirectUri)
		request := oauthApprovalTestRequest(clientId, redirectUri)

		for _, path := range []string{"/oauth/consent", "/oauth/authorize"} {
			if w := self.serve(http.MethodPost, path, self.key(), request); w.Code != http.StatusForbidden {
				t.Fatalf("POST %s with an API key: status = %d, want 403: %s", path, w.Code, w.Body.String())
			}
		}
		if consents, codes := oauthApprovalTestRows(ctx, clientId); consents != 0 || codes != 0 {
			t.Fatalf("the API key's approval wrote %d consents and %d codes", consents, codes)
		}

		// The sign-in approves. Both responses carry the issuer from vault
		// auth.yml, which the local fixture vault does not have, so where it is
		// missing the approval is read from what it recorded.
		for _, path := range []string{"/oauth/consent", "/oauth/authorize"} {
			if w := self.serve(http.MethodPost, path, self.root(), request); w.Code == http.StatusForbidden || w.Code == http.StatusBadRequest {
				t.Fatalf("POST %s with the sign-in: status = %d: %s", path, w.Code, w.Body.String())
			} else if w.Code == http.StatusOK && path == "/oauth/authorize" {
				var authorized struct {
					RedirectUri string `json:"redirect_uri"`
				}
				if json.Unmarshal(w.Body.Bytes(), &authorized) != nil || !strings.HasPrefix(authorized.RedirectUri, redirectUri+"?") || !strings.Contains(authorized.RedirectUri, "code=") {
					t.Fatalf("approval redirect: %s", w.Body.String())
				}
			}
		}
		if consents, codes := oauthApprovalTestRows(ctx, clientId); consents != 1 || codes != 1 {
			t.Fatalf("the sign-in's approval recorded %d consents and %d codes, want 1 and 1", consents, codes)
		}
	})
}

// The two answers of the page for a device's code are a signed-in person's too:
// an API key is refused both before the code is looked at, and an account's
// sign-in gets past that to a code that nobody has.
func TestOauthDeviceApprovalNeedsASignedInUser(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		defer oauth.InstallDeviceAuthorizationStore()()

		for _, path := range []string{"/oauth/device_consent", "/oauth/device_approve"} {
			for _, approve := range []bool{true, false} {
				body := map[string]any{"user_code": "BBBB-BBBB", "consent_receipt": "", "approve": approve}
				var refusal struct {
					Error string `json:"error"`
				}
				w := self.serve(http.MethodPost, path, self.key(), body)
				if w.Code != http.StatusForbidden || json.Unmarshal(w.Body.Bytes(), &refusal) != nil || refusal.Error != "access_denied" {
					t.Fatalf("POST %s with an API key: status = %d, want 403 access_denied: %s", path, w.Code, w.Body.String())
				}
				if w := self.serve(http.MethodPost, path, self.root(), body); w.Code == http.StatusForbidden || w.Code == http.StatusUnauthorized || w.Code == http.StatusOK {
					t.Fatalf("POST %s with the sign-in: status = %d: %s", path, w.Code, w.Body.String())
				}
			}
		}
	})
}

// A client registered with a javascript: redirect before the redirect uri
// rules cannot use it. The consent page navigates to the redirect on Allow and
// on Cancel, so the javascript ran in ur.io's origin, where the session token
// is. Now the screen's request is refused, the page has nothing to cancel to,
// and Allow returns no redirect.
func TestOauthConsentRefusesARegisteredJavascriptRedirect(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)

		for _, redirectUri := range []string{
			"javascript:alert(document.domain)//",
			"data:text/html,<script>alert(document.domain)</script>",
		} {
			clientId := oauthApprovalTestClient(t, ctx, "native", redirectUri)
			request := oauthApprovalTestRequest(clientId, redirectUri)

			for _, path := range []string{"/oauth/consent", "/oauth/authorize"} {
				w := self.serve(http.MethodPost, path, self.root(), request)
				if w.Code != http.StatusBadRequest {
					t.Fatalf("POST %s with redirect %q: status = %d, want 400: %s", path, redirectUri, w.Code, w.Body.String())
				}
				if strings.Contains(w.Body.String(), "redirect_uri\":") {
					t.Fatalf("POST %s returned a redirect: %s", path, w.Body.String())
				}
			}
			if consents, codes := oauthApprovalTestRows(ctx, clientId); consents != 0 || codes != 0 {
				t.Fatalf("redirect %q: %d consents and %d codes written", redirectUri, consents, codes)
			}
		}
	})
}

// The consent screen showed only the name a client registered under, so a
// client that called itself URnetwork and linked ur.io read as URnetwork's
// own. Registration now refuses that name, and the screen is told the client
// is a third party URnetwork has not verified and where approving sends the
// user, without a link or logo on another site.
func TestOauthConsentDescribesAThirdPartyClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)

		redirectUri := "https://acme.example/callback"
		register := func(clientName string) *httptest.ResponseRecorder {
			// registration is open: no authorization
			return self.serve(http.MethodPost, "/oauth/register", "", map[string]any{
				"client_name":   clientName,
				"client_uri":    "https://ur.io",
				"logo_uri":      "https://ur.io/favicon.png",
				"redirect_uris": []string{redirectUri},
			})
		}

		if w := register("URnetwork"); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_client_metadata") {
			t.Fatalf("registering URnetwork: status = %d: %s", w.Code, w.Body.String())
		}

		w := register("Acme Agent")
		var registered struct {
			ClientId string `json:"client_id"`
		}
		if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &registered) != nil || registered.ClientId == "" {
			t.Fatalf("registering Acme Agent: status = %d: %s", w.Code, w.Body.String())
		}

		// the answer carries the issuer of vault auth.yml, which the release
		// gate's fixture vault holds (sn scripts/server-fixture)
		w = self.serve(http.MethodPost, "/oauth/consent", self.root(), oauthApprovalTestRequest(registered.ClientId, redirectUri))
		consent := map[string]any{}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &consent) != nil {
			t.Fatalf("consent: status = %d: %s", w.Code, w.Body.String())
		}
		for name, want := range map[string]any{
			"client_name":   "Acme Agent",
			"client_type":   "dynamic",
			"verified":      false,
			"redirect_host": "acme.example",
			"redirect_type": "web",
		} {
			if consent[name] != want {
				t.Errorf("%s = %v, want %v", name, consent[name], want)
			}
		}
		for _, name := range []string{"client_uri", "logo_uri"} {
			if value, ok := consent[name]; ok {
				t.Errorf("%s = %v: another site's", name, value)
			}
		}
	})
}
