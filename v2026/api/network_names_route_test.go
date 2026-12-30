package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
)

// Without the database: a process whose load of the network names fails for
// good. A name check is answered 503 with when to try again, in its text and in
// Retry-After, and never that the name is available; the process still serves
// its other routes.
func TestNameChecksAreTriedAgainWhenTheNamesNeverLoad(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer model.Testing_FailedNetworkNameLoad(ctx)()
	apiRouter := router.NewRouter(ctx, Routes())

	for _, c := range []struct {
		method string
		path   string
		body   string
		status int
	}{
		{method: http.MethodPost, path: "/auth/network-check", body: `{"network_name":"harbor-lantem-8"}`, status: http.StatusServiceUnavailable},
		{method: http.MethodGet, path: "/robots.txt", status: http.StatusOK},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		r.RemoteAddr = "198.51.100.41:4000"
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		apiRouter.ServeHTTP(w, r)
		if w.Code != c.status || strings.Contains(w.Body.String(), "available\":") {
			t.Errorf("%s %s answered %d %q, want %d", c.method, c.path, w.Code, w.Body.String(), c.status)
		}
		unavailable := c.status == http.StatusServiceUnavailable
		if retryAfter := w.Header().Get("Retry-After"); (retryAfter == "3") != unavailable || strings.Contains(w.Body.String(), "try again") != unavailable {
			t.Errorf("%s %s answered %d with Retry-After %q and %q", c.method, c.path, w.Code, retryAfter, w.Body.String())
		}
	}
}
