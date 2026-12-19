// Check an existing compute listener during a recovery hold and after the primary is restored.
package computehost

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/urnetwork/server"
)

// Exercise the already latched listener. A new hold must precede authentication, even on a reused connection.
// A primary restored under this incident must keep refusing data after the global switch clears.
func testComputeBlockRecovery(tb testing.TB, ctx context.Context, base string) {
	tb.Helper()
	request := func(method string, path string, want int) {
		tb.Helper()
		req, err := http.NewRequestWithContext(ctx, method, base+path, nil)
		if err != nil {
			tb.Fatal(err)
		}
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			tb.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			tb.Fatal(err)
		}
		retry := response.Header.Get("Retry-After")
		if response.StatusCode != want || want == http.StatusServiceUnavailable && retry != "60" {
			tb.Errorf("%s %s returned %d %s with Retry-After %q, want %d", method, path, response.StatusCode, body, retry, want)
		}
	}
	held := func() {
		tb.Helper()
		request(http.MethodGet, "/status", http.StatusOK)
		request(http.MethodGet, "/v1/catalog", http.StatusServiceUnavailable)
		request(http.MethodPost, "/status", http.StatusServiceUnavailable)
	}
	clear := func() {
		tb.Helper()
		request(http.MethodGet, "/v1/catalog", http.StatusUnauthorized)
	}

	defer server.Testing_RereadSidecarConfig("sidecar: {restore_hold: true}")()
	held()
	defer server.Testing_RereadSidecarConfig("sidecar: [")()
	held()
	defer server.Testing_RereadSidecarConfig("sidecar: {restore_hold: false}")()
	clear()
	defer server.Testing_RereadSidecarConfig("sidecar: [")()
	clear()
	server.Testing_ForgetSidecarConfig()
	held()
	defer server.Testing_RereadSidecarConfig("sidecar: {restore_hold: true}")()
	held()
	server.Db(ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(ctx, `DO $$ BEGIN EXECUTE format(
			'COMMENT ON DATABASE %I IS %L', current_database(), 'sidecar-restore incident=local-test quarantine=compute,feedback'
		); END $$`))
	})
	defer server.Testing_RereadSidecarConfig("sidecar: {restore_hold: false}")()
	held()
	held()
	// Simulate completed independent reconciliation of compute only on the disposable primary.
	server.Db(ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(ctx, `DO $$ BEGIN EXECUTE format(
			'COMMENT ON DATABASE %I IS %L', current_database(), 'sidecar-restore incident=local-test quarantine=feedback'
		); END $$`))
	})
	clear()
	clear()
}
