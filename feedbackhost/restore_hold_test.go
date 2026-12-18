//go:build sidecar_pending

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/feedback"
)

// Exercise the mounted handler and the real host reader on the private database.
// The request has no token. Only a known clear reaches token verification.
func TestFeedbackHostRequiresKnownRestoreState(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		host := sidecartest.NewFakeHost(ctx, nil, nil, nil, nil).ServiceHost()
		engine, err := newHostEngine(ctx, feedback.DefaultFeedbackSettings(), &hostDeps{Host: host})
		if err != nil {
			t.Fatal(err)
		}
		defer engine.Close()
		if !engine.Ready() {
			t.Fatal("pending service did not become ready")
		}
		handler := engine.Handler()
		require := func(want int) {
			t.Helper()
			request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/entries/100001/status", nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != want || want == http.StatusServiceUnavailable && response.Header().Get("Retry-After") != "60" {
				t.Fatalf("entry status returned %d with retry %q, want %d", response.Code, response.Header().Get("Retry-After"), want)
			}
		}
		const broken = "sidecar: [unterminated\n"
		const clear = "sidecar:\n  restore_hold: false\n"
		defer server.Testing_PushSidecarConfig(broken)()
		require(http.StatusServiceUnavailable)
		defer server.Testing_RereadSidecarConfig(clear)()
		require(http.StatusUnauthorized)
		defer server.Testing_RereadSidecarConfig(broken)()
		require(http.StatusUnauthorized)
		defer server.Testing_RereadSidecarConfig("sidecar:\n  restore_hold: true\n")()
		require(http.StatusServiceUnavailable)
		defer server.Testing_RereadSidecarConfig(broken)()
		require(http.StatusServiceUnavailable)
		// Simulate the restore script's marker on this test's private database.
		incident := server.NewId()
		mark := func(services string) {
			server.Db(ctx, func(conn server.PgConn) {
				server.RaisePgResult(conn.Exec(ctx, fmt.Sprintf(
					`DO $$ BEGIN EXECUTE format('COMMENT ON DATABASE %%I IS %%L', current_database(), 'sidecar-restore incident=%s quarantine=%s'); END $$`,
					incident, services,
				)))
			})
		}
		mark("feedback")
		defer server.Testing_RereadSidecarConfig(clear)()
		require(http.StatusServiceUnavailable)
		require(http.StatusServiceUnavailable)
		mark("none")
		require(http.StatusUnauthorized)
	})
}
