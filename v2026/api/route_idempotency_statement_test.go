package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/router"
)

// The api's answers say that it runs each idempotency key once, so a client
// may send a keyed request that waits on a silent connection again: the
// routes the clients key, payments and sign-ups among them, are in the table
// of idempotent routes, whose tests hold each to one effect for two copies.
func TestApiSaysItRunsAKeyOnce(t *testing.T) {
	defer server.Vault.PushSimpleResource("idempotency.yml", []byte("idempotency_pepper: synthetic-idempotency-pepper-0003\n"))()
	apiRouter := router.NewRouter(t.Context(), Routes())
	w := httptest.NewRecorder()
	apiRouter.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/no-such-route", nil))
	if w.Code != http.StatusNotFound || w.Header().Get("X-UR-Idempotency") != "1" {
		t.Fatalf("answered %d with the statement %q, want 404 and 1", w.Code, w.Header().Get("X-UR-Idempotency"))
	}
}
