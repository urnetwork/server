package api

// End to end through the router, against the database: input the oauth
// tables cannot hold (longer than its column, a NUL, invalid utf-8) is the
// client's mistake, answered 400 with the oauth error for the endpoint. Before,
// postgres refused the row or the comparison, the handler panicked, and the
// router answered 500.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A caller address of the test's own, in the documentation range, so the
// registration limit other tests spend from their address is not this test's.
func oauthUnstorableTestAddress() string {
	addressId := server.NewId()
	return fmt.Sprintf("[2001:db8:%x:%x::1]:4000", addressId[14:16], addressId[12:14])
}

func oauthUnstorableTestRegister(self *routeAccessDbFixture, clientAddress string, document map[string]any) *httptest.ResponseRecorder {
	body, err := json.Marshal(document)
	server.Raise(err)
	r := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(body))
	r.RemoteAddr = clientAddress
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	self.router.ServeHTTP(w, r)
	return w
}

func oauthUnstorableTestError(w *httptest.ResponseRecorder) string {
	var refusal struct {
		Error string `json:"error"`
	}
	json.Unmarshal(w.Body.Bytes(), &refusal)
	return refusal.Error
}

// Registration refuses metadata its oauth_client row cannot hold, and a
// redirect uri a code cannot hold: 400 invalid_client_metadata, nothing
// stored. Before, each field but the redirect uri answered 500, and the
// redirect uri registered, to fail every authorization after.
func TestOauthRegisterRefusesUnstorableMetadata(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		clientAddress := oauthUnstorableTestAddress()

		document := func(field string, value any) map[string]any {
			document := map[string]any{
				"client_name":   "Unstorable Probe",
				"redirect_uris": []string{"https://client.example/callback"},
			}
			document[field] = value
			return document
		}
		longUri := "https://client.example/" + strings.Repeat("u", 1002)

		cases := []struct {
			name     string
			document map[string]any
		}{
			{"client_name of 257 characters", document("client_name", strings.Repeat("n", 257))},
			{"client_name with a NUL", document("client_name", "Unstorable\x00Probe")},
			{"client_uri of 1025 characters", document("client_uri", longUri)},
			{"logo_uri of 1025 characters", document("logo_uri", longUri)},
			{"application_type of 17 characters", document("application_type", strings.Repeat("w", 17))},
			{"scope of 1025 characters", document("scope", strings.Repeat("s", 1025))},
			{"redirect_uri of 1025 characters", document("redirect_uris", []string{longUri})},
		}
		for _, c := range cases {
			w := oauthUnstorableTestRegister(self, clientAddress, c.document)
			if w.Code != http.StatusBadRequest || oauthUnstorableTestError(w) != "invalid_client_metadata" {
				t.Errorf("register with a %s = %d: %s, want 400 invalid_client_metadata", c.name, w.Code, w.Body.String())
			}
		}

		// the same document with storable values registers
		w := oauthUnstorableTestRegister(self, clientAddress, document("client_name", strings.Repeat("n", 256)))
		if w.Code != http.StatusCreated {
			t.Fatalf("register with a client_name of 256 characters = %d: %s, want 201", w.Code, w.Body.String())
		}
	})
}

// The token and revocation endpoints answer a client_id no client can hold
// invalid_client. Before, postgres refused to compare it with the stored ids
// and both answered 500.
func TestOauthTokenEndpointRefusesAnUnstorableClientId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)

		post := func(path string, form url.Values) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
			r.RemoteAddr = "198.51.100.42:4000"
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			self.router.ServeHTTP(w, r)
			return w
		}

		for _, clientId := range []string{
			"urn_client_\x00",
			"urn_client_\xff",
			"https://client.example/\x00/client.json",
			"urn_client_" + strings.Repeat("c", 1100),
		} {
			w := post("/oauth/token", url.Values{
				"grant_type":   {"authorization_code"},
				"code":         {"unstorable-code"},
				"redirect_uri": {"https://client.example/callback"},
				"client_id":    {clientId},
			})
			if w.Code != http.StatusBadRequest || oauthUnstorableTestError(w) != "invalid_client" {
				t.Errorf("token with client_id %+q = %d: %s, want 400 invalid_client", clientId, w.Code, w.Body.String())
			}

			w = post("/oauth/revoke", url.Values{"token": {"unstorable-token"}, "client_id": {clientId}})
			if w.Code != http.StatusBadRequest || oauthUnstorableTestError(w) != "invalid_client" {
				t.Errorf("revoke with client_id %+q = %d: %s, want 400 invalid_client", clientId, w.Code, w.Body.String())
			}
		}
	})
}

// The consent screen and the approval refuse an authorization request whose
// values a code cannot hold, before anything is written: 400. Before, the
// approval answered 500 for each, and the consent screen for the client_id.
func TestOauthApprovalRefusesUnstorableParameters(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)

		redirectUri := "https://client.example/callback"
		clientId := oauthApprovalTestClient(t, ctx, "web", redirectUri)
		// a client stored before registration refused such a redirect uri
		longRedirectUri := "https://client.example/" + strings.Repeat("r", 1002)
		longRedirectClientId := oauthApprovalTestClient(t, ctx, "web", longRedirectUri)

		request := func(field string, value string) map[string]any {
			request := oauthApprovalTestRequest(clientId, redirectUri)
			request[field] = value
			return request
		}
		longRedirectRequest := oauthApprovalTestRequest(longRedirectClientId, longRedirectUri)

		cases := []struct {
			name     string
			clientId string
			request  map[string]any
		}{
			{"nonce of 257 characters", clientId, request("nonce", strings.Repeat("n", 257))},
			{"nonce with a NUL", clientId, request("nonce", "nonce\x00")},
			{"code_challenge of 129 characters", clientId, request("code_challenge", strings.Repeat("c", 129))},
			{"resource of 1025 characters", clientId, request("resource", "https://resource.example/"+strings.Repeat("r", 1000))},
			{"client_id with a NUL", clientId, request("client_id", "urn_client_\x00")},
			{"redirect_uri of 1025 characters", longRedirectClientId, longRedirectRequest},
		}
		for _, c := range cases {
			for _, path := range []string{"/oauth/consent", "/oauth/authorize"} {
				w := self.serve(http.MethodPost, path, self.root(), c.request)
				if w.Code != http.StatusBadRequest {
					t.Errorf("POST %s with a %s = %d: %s, want 400", path, c.name, w.Code, w.Body.String())
				}
			}
			if consents, codes := oauthApprovalTestRows(ctx, c.clientId); consents != 0 || codes != 0 {
				t.Errorf("a %s: %d consents and %d codes written", c.name, consents, codes)
			}
		}

		// the request with storable values is approved: its code is written.
		// (The answer then carries the issuer of vault auth.yml, which the
		// release gate's fixture vault holds and a local test vault may not.)
		w := self.serve(http.MethodPost, "/oauth/authorize", self.root(), request("nonce", strings.Repeat("n", 256)))
		if _, codes := oauthApprovalTestRows(ctx, clientId); w.Code == http.StatusBadRequest || codes != 1 {
			t.Fatalf("approval with a nonce of 256 characters = %d: %s, with %d codes written, want 1", w.Code, w.Body.String(), codes)
		}
	})
}
