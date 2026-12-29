package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/stats"
)

// A process serves, and reports itself ready, only after its wait for the
// network names, loaded or not. It used to serve at once, and until its names
// were loaded each name check it got was a search of the database.
func TestRunServesAfterTheWaitForTheNetworkNames(t *testing.T) {
	t.Setenv("WARP_VERSION", "2026.9.4+1037600680")
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		originalWait, originalStart := waitForNetworkNames, startApiBackground
		defer func() { waitForNetworkNames, startApiBackground = originalWait, originalStart }()

		for _, loaded := range []bool{true, false} {
			warpStatus := &router.WarpStatusState{}
			waits, serves := 0, 0
			started := false
			startApiBackground = func(context.Context) *stats.Stats {
				started = true
				return nil
			}
			waitForNetworkNames = func(context.Context) bool {
				waits += 1
				if !started {
					t.Errorf("the process waited for its names before it started their load")
				}
				if serves != 0 || warpStatus.Status() == "ok" {
					t.Errorf("the process served or was ready before its names were loaded")
				}
				return loaded
			}
			err := runWithDependencies(context.Background(), RunOptions{Port: 8080, WarpStatus: warpStatus},
				func(context.Context) error { return nil },
				func(context.Context) func() { return func() {} },
				func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error {
					serves += 1
					if waits != 1 || warpStatus.Status() != "ok" {
						t.Errorf("the process serves after %d waits for its names with the status %q", waits, warpStatus.Status())
					}
					return nil
				},
			)
			if err != nil || waits != 1 || serves != 1 {
				t.Errorf("names loaded %t: the start waited %d times, served %d times and returned %v", loaded, waits, serves, err)
			}
		}
	})
}

// A process whose names never load reports itself ready once its wait has ended,
// so its container is kept, and serves every route but the name checks: they
// are answered 503 with when to try again.
func TestRunServesAllButNameChecksWithoutTheNetworkNames(t *testing.T) {
	t.Setenv("WARP_VERSION", "2026.9.4+1037600680")
	// what /status reports
	t.Setenv("WARP_SERVICE", "api")
	t.Setenv("WARP_BLOCK", "g1")
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		originalStart := startApiBackground
		defer func() { startApiBackground = originalStart }()
		startApiBackground = func(context.Context) *stats.Stats { return nil }
		defer model.Testing_FailedNetworkNameLoad(ctx)()

		served := false
		warpStatus := &router.WarpStatusState{}
		err := runWithDependencies(ctx, RunOptions{Port: 8080, WarpStatus: warpStatus},
			func(context.Context) error { return nil },
			func(context.Context) func() { return func() {} },
			func(_ context.Context, _ string, handler http.Handler, _ bool, _ server.HttpServerOptions) error {
				served = true
				for _, c := range []struct {
					method     string
					path       string
					body       string
					status     int
					retryAfter string
				}{
					{method: "GET", path: "/status", status: http.StatusOK},
					{method: "GET", path: "/robots.txt", status: http.StatusOK},
					{method: "POST", path: "/auth/network-check", body: `{"network_name":"harbor-lantem-8"}`, status: http.StatusServiceUnavailable, retryAfter: "3"},
					{
						method:     "POST",
						path:       "/auth/network-create",
						body:       `{"user_name":"name load","user_auth":"name-load@example.com","password":"synthetic-password-1","network_name":"harbor-lantem-8","terms":true}`,
						status:     http.StatusServiceUnavailable,
						retryAfter: "3",
					},
					// a sign-up that gets a drawn name compares it with none
					{method: "POST", path: "/auth/network-create", body: `{"terms":true}`, status: http.StatusOK},
				} {
					r := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
					r.RemoteAddr = "198.51.100.41:4000"
					r.Header.Set("Content-Type", "application/json")
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, r)
					if w.Code != c.status || w.Header().Get("Retry-After") != c.retryAfter {
						t.Errorf("%s %s %s answered %d with Retry-After %q and %q, want %d and %q", c.method, c.path, c.body, w.Code, w.Header().Get("Retry-After"), w.Body.String(), c.status, c.retryAfter)
					}
				}
				return nil
			},
		)
		if err != nil || !served || warpStatus.Status() != "ok" {
			t.Errorf("the start served %t with the status %q and returned %v", served, warpStatus.Status(), err)
		}
	})
}
