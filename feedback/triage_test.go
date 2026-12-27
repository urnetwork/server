// Independent credentials and the operator's allowed transitions require no database.
package feedback

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// Only a test credential is mounted. No member credential shares its type or key.
func testTriageCredential(t testing.TB) (string, []byte) {
	var key [sha256.Size]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(key[:])
	return TriageAuthorizationPrefix + base64.RawURLEncoding.EncodeToString(key[:]), TriageDigest(hex.EncodeToString(digest[:]))
}

// Submit exactly the same key on a retry.
func (self *testFeedbackWorld) triage(credential, path, key string, input any) *testFeedbackResponse {
	self.t.Helper()
	method := http.MethodGet
	var data []byte
	if input != nil {
		method = http.MethodPost
		var err error
		data, err = json.Marshal(input)
		if err != nil {
			self.t.Fatal(err)
		}
	}
	return self.call(nil, method, "/v1/triage/"+path, map[string]string{
		"Authorization": credential, "Idempotency-Key": key,
	}, data)
}

// Every operation refuses member tokens. The independent key cannot get customer events.
func TestTriageCredentialApartFromCustomerTokens(t *testing.T) {
	world := newTestFeedbackWorld(t, nil, true)
	sender := world.device(server.NewId(), server.NewId())
	credential := world.triageCredential
	for _, route := range []struct{ method, path string }{
		{method: http.MethodGet, path: "entries"},
		{method: http.MethodGet, path: "entries/100001"},
		{method: http.MethodPost, path: "entries/100001/notes"},
		{method: http.MethodPost, path: "entries/100001/draft"},
		{method: http.MethodPost, path: "entries/100001/status"},
		{method: http.MethodPost, path: "pause"},
		{method: http.MethodGet, path: "duty"},
		{method: http.MethodPost, path: "duty/read"},
	} {
		for _, auth := range []string{"", "Bearer " + sender.Token, TriageAuthorizationPrefix + sender.Token, "Bearer " + strings.TrimPrefix(credential, TriageAuthorizationPrefix)} {
			response := world.call(nil, route.method, "/v1/triage/"+route.path, map[string]string{"Authorization": auth}, nil)
			if response.Status != http.StatusUnauthorized {
				t.Fatalf("%s accepted a non-operator credential", route.path)
			}
		}
	}
	if response := world.call(nil, http.MethodGet, "/v1/events", map[string]string{"Authorization": credential}, nil); response.Status != http.StatusUnauthorized {
		t.Fatal("triage key opened the customer route")
	}
	closed, err := NewFeedbackService(world.ctx, nil, &FeedbackServiceDeps{Authenticator: world.auth, TriageDigest: TriageDigest("malformed")})
	if err != nil {
		t.Fatal(err)
	}
	defer closed.Close()
	req := httptest.NewRequest(http.MethodGet, "/v1/triage/entries", nil)
	req.Header.Set("Authorization", credential)
	recorder := httptest.NewRecorder()
	closed.Handler().ServeHTTP(recorder, req)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatal("an absent credential opened triage")
	}
}

// Reopening, reconsideration, closure and a release each carry their own requirements.
func TestTriageStatusTable(t *testing.T) {
	next := "next"
	for _, c := range []struct {
		from  string
		write TriageWrite
		valid bool
	}{
		{from: "fixed", write: TriageWrite{To: "in_progress"}},
		{from: "fixed", write: TriageWrite{To: "in_progress", Note: "Reopened"}, valid: true},
		{from: "fixed", write: TriageWrite{To: "fixed", FixedIn: "2.31"}, valid: true},
		{from: "received", write: TriageWrite{To: "fixed", FixedIn: "server:2026-02-30"}},
		{from: "received", write: TriageWrite{To: "fixed", FixedIn: "server:2026-02-28"}, valid: true},
		{from: "received", write: TriageWrite{To: "closed", Reason: "not_actionable", Note: "No"}},
		{from: "received", write: TriageWrite{To: "closed", Reason: "answered"}, valid: true},
		{from: "in_progress", write: TriageWrite{To: "wont_fix"}},
		{from: "in_progress", write: TriageWrite{To: "wont_fix", Note: "Not planned"}, valid: true},
		{from: "wont_fix", write: TriageWrite{To: "fixed", FixedIn: "next"}},
		{from: "closed", write: TriageWrite{To: "received"}, valid: true},
	} {
		if _, valid := c.write.transition(c.from, &next, DefaultFeedbackSettings().FixedInMaxLength); valid != c.valid {
			t.Errorf("unexpected decision for %s to %s", c.from, c.write.To)
		}
	}
}
