package oauth

// Against the database and redis, through the token and revocation
// endpoints: a client id metadata document fetch is metered against the
// caller that caused it, as dynamic registration is (rate_limit.go).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// Dynamic registration was limited per caller, but naming a new client id
// metadata document at the token endpoint, unauthenticated, fetched it and
// stored a client row every time: an unmetered registration, and a fetch of a
// url the caller chooses on every request. A caller past its limit is
// answered 429 temporarily_unavailable and nothing is fetched; a document
// already cached still serves it, and another caller still fetches.
func TestTokenEndpointMetersClientDocumentFetchesPerCaller(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		var documentRequests atomic.Int64
		documentServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			documentRequests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"client_id":     "https://" + r.Host + r.URL.Path,
				"client_name":   "Fetch Limit Probe",
				"redirect_uris": []string{testRedirectUri},
			})
		}))
		defer documentServer.Close()

		allowPrivateTargets, tlsClientConfig := cimdAllowPrivateTargets, cimdTlsClientConfig
		defer func() {
			cimdAllowPrivateTargets, cimdTlsClientConfig = allowPrivateTargets, tlsClientConfig
		}()
		cimdAllowPrivateTargets = true
		cimdTlsClientConfig = documentServer.Client().Transport.(*http.Transport).TLSClientConfig

		// caller addresses of the test's own, each in its own /56 (the
		// network a caller's limit counts), so no other test's or caller's
		// spending counts here
		runId := server.NewId()
		callerAddress := func(caller int) string {
			return fmt.Sprintf("[2001:db8:%x:%02x00::1]:4000", runId[14:16], caller)
		}
		clientId := func(n int) string {
			return fmt.Sprintf("%s/%s/client-%d.json", documentServer.URL, runId, n)
		}
		post := func(handler http.HandlerFunc, path string, caller int, form url.Values) (int, oauthError, http.Header) {
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
			r.RemoteAddr = callerAddress(caller)
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			handler(w, r)
			var refusal oauthError
			json.Unmarshal(w.Body.Bytes(), &refusal)
			return w.Code, refusal, w.Header()
		}
		token := func(caller int, clientId string) (int, oauthError, http.Header) {
			return post(TokenHandler, "/oauth/token", caller, url.Values{
				"grant_type":   {"authorization_code"},
				"code":         {"fetch-limit-code"},
				"redirect_uri": {testRedirectUri},
				"client_id":    {clientId},
			})
		}

		// one caller names new documents until it is refused; each one
		// before resolves (the code is what is refused) and is fetched once
		const maxFetches = 100
		limited := -1
		for n := 0; n < maxFetches; n += 1 {
			status, refusal, header := token(0, clientId(n))
			if status == http.StatusTooManyRequests {
				if refusal.Error != "temporarily_unavailable" || header.Get("Retry-After") == "" {
					t.Fatalf("document %d refused = %+v (Retry-After %q), want temporarily_unavailable with a Retry-After", n, refusal, header.Get("Retry-After"))
				}
				limited = n
				break
			}
			if status != http.StatusBadRequest || refusal.Error != "invalid_grant" {
				t.Fatalf("token with document %d = %d %+v, want 400 invalid_grant", n, status, refusal)
			}
		}
		if limited < 0 {
			t.Fatalf("one caller fetched %d new client id metadata documents unmetered", maxFetches)
		}
		if requests := documentRequests.Load(); requests != int64(limited) {
			t.Fatalf("%d document requests for %d documents allowed: the refused one was fetched", requests, limited)
		}

		// revocation meters the same caller
		status, refusal, _ := post(RevokeHandler, "/oauth/revoke", 0, url.Values{"token": {"fetch-limit-token"}, "client_id": {clientId(limited + 1)}})
		if status != http.StatusTooManyRequests || refusal.Error != "temporarily_unavailable" {
			t.Errorf("revoke past the limit = %d %+v, want 429 temporarily_unavailable", status, refusal)
		}

		// a cached document still serves the limited caller, unfetched
		if status, refusal, _ := token(0, clientId(0)); status != http.StatusBadRequest || refusal.Error != "invalid_grant" {
			t.Errorf("token with a cached document past the limit = %d %+v, want 400 invalid_grant", status, refusal)
		}
		// and another caller still fetches
		if status, refusal, _ := token(1, clientId(limited)); status != http.StatusBadRequest || refusal.Error != "invalid_grant" {
			t.Errorf("token from another caller = %d %+v, want 400 invalid_grant", status, refusal)
		}
		if requests := documentRequests.Load(); requests != int64(limited)+1 {
			t.Errorf("%d document requests, want %d: only the other caller's fetch", requests, limited+1)
		}
	})
}
