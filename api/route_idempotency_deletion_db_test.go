// Both deletion routes run external store steps. Exercise the real policy,
// gates and durable store with a counting handler in place of any provider.
package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/router"
)

// The real route wraps this handler with the original key and credential
// policies. Only an authorized synthetic request can reach it.
func deletionTestRouter(t testing.TB, path string, handler http.HandlerFunc) http.Handler {
	t.Helper()
	for _, route := range Routes() {
		if routeAccessKey(route) == "POST "+path {
			return router.NewRouter(t.Context(), []*router.Route{router.Testing_WithHandler(route, handler)})
		}
	}
	t.Fatalf("missing deletion route %s", path)
	return nil
}

// A duplicate stops at the same claim, including while the first copy is
// running. Different request content must not borrow the saved response.
func TestAccountDeletionKeysDeduplicateStoreOperations(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		// The durable claim and its encrypted answer use the real store.
		// Supply a request-local test secret so no service secret is needed.
		ctx = router.Testing_WithIdempotencyPepper(ctx, []byte("synthetic-account-deletion-retry"))
		fixture := newRouteAccessDbFixture(t, ctx)
		for _, path := range []string{"/auth/network-delete", "/network/team-delete"} {
			key := server.NewId().String()
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var calls atomic.Int32
			handler := deletionTestRouter(t, path, func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if n == 1 {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
						t.Error("the duplicate did not reach the key")
					}
				} else {
					unblock()
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"operation":%d}`, n)
			})
			serve := func(ctx context.Context, key string, body any) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, idempotencyTestRequest(ctx, path, fixture.root(), key, body))
				return w
			}
			body := map[string]any{}
			if path == "/network/team-delete" {
				body = map[string]any{"network_id": fixture.networkId, "network_name": fixture.networkName, "member_id": server.NewId()}
			}
			first := make(chan *httptest.ResponseRecorder, 1)
			go func() { first <- serve(ctx, key, body) }()
			select {
			case <-entered:
			case answer := <-first:
				t.Fatalf("%s answered %d before the store step", path, answer.Code)
			case <-ctx.Done():
				t.Fatal("the first request did not reach the store step")
			}
			copy := serve(idempotencyTestHold(ctx, unblock), key, body)
			answer := <-first
			requireResendAnsweredFirst(t, path, answer, copy)
			replay := serve(ctx, key, body)
			requireResendAnsweredFirst(t, path, answer, replay)
			if calls.Load() != 1 || replay.Header().Get(router.IdempotentReplayedHeader) != "true" {
				t.Fatalf("%s repeated the store operation", path)
			}
			other := serve(ctx, key, map[string]any{"network_id": server.NewId()})
			if other.Code != http.StatusUnprocessableEntity || calls.Load() != 1 {
				t.Fatalf("%s accepted a changed confirmation under the same key: %d", path, other.Code)
			}
			if fresh := serve(ctx, server.NewId().String(), body); fresh.Code != http.StatusOK || calls.Load() != 2 {
				t.Fatalf("%s failed to check a fresh operation", path)
			}
		}
	})
}
