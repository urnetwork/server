package oauth

// Against the database, through a router as the api serves the token
// endpoint: a client id metadata document whose metadata its oauth_client row
// cannot hold is the client's mistake, answered invalid_client. Before, the
// document was fetched and checked, then postgres refused the row, the handler
// panicked, and the router answered 500.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/router"
)

func TestTokenEndpointUnstorableClientDocumentIsInvalidClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		longUri := "https://client.example/" + strings.Repeat("u", 1002)
		// a document's own id is the url it is fetched from
		documentServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			document := map[string]any{
				"client_id":     "https://" + r.Host + r.URL.RequestURI(),
				"client_name":   "Unstorable Probe",
				"redirect_uris": []string{testRedirectUri},
			}
			switch r.URL.Path {
			case "/valid.json":
			case "/long-client-name.json":
				document["client_name"] = strings.Repeat("n", 257)
			case "/nul-client-name.json":
				document["client_name"] = "Unstorable\x00Probe"
			case "/long-client-uri.json":
				document["client_uri"] = longUri
			case "/long-logo-uri.json":
				document["logo_uri"] = longUri
			case "/long-application-type.json":
				document["application_type"] = strings.Repeat("w", 17)
			case "/long-scope.json":
				document["scope"] = strings.Repeat("s", 1025)
			case "/long-client-id.json":
				// the query makes the id longer than its column
			default:
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(document)
		}))
		defer documentServer.Close()

		allowPrivateTargets, tlsClientConfig := cimdAllowPrivateTargets, cimdTlsClientConfig
		defer func() {
			cimdAllowPrivateTargets, cimdTlsClientConfig = allowPrivateTargets, tlsClientConfig
		}()
		cimdAllowPrivateTargets = true
		cimdTlsClientConfig = documentServer.Client().Transport.(*http.Transport).TLSClientConfig

		// the token endpoint as the api serves it, so a panic is answered as
		// the api answers it
		tokenRouter := router.NewRouter(ctx, []*router.Route{
			router.NewRoute("POST", "/oauth/token", TokenHandler),
		})
		token := func(clientId string) (int, oauthError) {
			form := url.Values{
				"grant_type":   {"authorization_code"},
				"code":         {"unstorable-code"},
				"redirect_uri": {testRedirectUri},
				"client_id":    {clientId},
			}
			r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			tokenRouter.ServeHTTP(w, r)
			var refusal oauthError
			json.Unmarshal(w.Body.Bytes(), &refusal)
			return w.Code, refusal
		}

		// the document server is reached and trusted: a storable document
		// resolves, and the code is what is refused
		if status, refusal := token(documentServer.URL + "/valid.json"); status != http.StatusBadRequest || refusal.Error != "invalid_grant" {
			t.Fatalf("token with a valid document = %d %+v, want 400 invalid_grant", status, refusal)
		}

		for _, clientId := range []string{
			documentServer.URL + "/long-client-name.json",
			documentServer.URL + "/nul-client-name.json",
			documentServer.URL + "/long-client-uri.json",
			documentServer.URL + "/long-logo-uri.json",
			documentServer.URL + "/long-application-type.json",
			documentServer.URL + "/long-scope.json",
			documentServer.URL + "/long-client-id.json?padding=" + strings.Repeat("p", 1024),
		} {
			status, refusal := token(clientId)
			if status != http.StatusBadRequest || refusal.Error != "invalid_client" {
				t.Errorf("token with document %.80s = %d %+v, want 400 invalid_client", clientId, status, refusal)
			}
		}
	})
}

// A refresh may narrow its grant's scope, and a scope it names more than once
// is still one scope. Before, the narrowed scope kept every repetition, the
// successor's scope no longer fit its column, the handler panicked, and the
// router answered 500 to a client refreshing its own grant.
func TestTokenEndpointRefreshWithARepeatedScopeIsAnswered(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		installTestOauthSigner(t)
		client, refreshToken := testRefreshGrant(t, ctx)

		tokenRouter := router.NewRouter(ctx, []*router.Route{
			router.NewRoute("POST", "/oauth/token", TokenHandler),
		})
		form := url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {refreshToken},
			"client_id":     {client.ClientId},
			"scope":         {strings.Repeat(ScopeMcpRead+" ", 200)},
		}
		r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		tokenRouter.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("refresh naming its scope 200 times = %d: %s, want 200", w.Code, w.Body.String())
		}
		var response TokenResponse
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if response.Scope != ScopeMcpRead || response.RefreshToken == "" {
			t.Fatalf("refresh = scope %q, refresh token %t, want scope %q and a successor", response.Scope, response.RefreshToken != "", ScopeMcpRead)
		}
	})
}
