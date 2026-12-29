//go:build !sidecar_pending

package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/router"
)

// A binary without the table takes no report: it answers 503 with Retry-After and touches no store, which this test
// doesn't have.
func TestBashMissingCommandsRouteIsDarkWithoutTheTable(t *testing.T) {
	if server.MissingCommandLinked() {
		t.Skip("this build has the table")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := serveRouteAccess(router.NewRouter(ctx, Routes()), http.MethodPost, "/bash/missing-commands", "")
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || w.Body.Len() != 0 {
		t.Fatalf("answered %d %v %q", w.Code, w.Header(), w.Body.String())
	}
}
