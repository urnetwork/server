//go:build !sidecar_pending

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// A binary with main's migrations alone holds no bound device and no move of a network's storage. A device's report and
// its look at the moves answer 503, as the routes of the log do there, and never 500 with a mail address to write to. The
// owner's device that asks where its log's move stands is told that there is none, and opens its own store.
func TestStorageMoveRoutesAreUnavailableWithoutTheirTables(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		defer openSwitchedRoutes(self.networkId)()
		_, clientToken := self.mintClient(t, self.root(), nil)
		client := "Bearer " + clientToken
		for _, request := range []struct {
			what          string
			method        string
			path          string
			authorization string
			body          any
		}{
			{"a device's report", http.MethodPost, "/network/storage/move", client, map[string]any{"migration_id": server.NewId(), "state": "moving"}},
			{"a device's look", http.MethodGet, "/network/storage/move", client, nil},
			{"a sign-in's look", http.MethodGet, "/network/storage/move", self.root(), nil},
			{"a look at every device", http.MethodGet, "/network/storage/move?devices=all", client, nil},
		} {
			w := self.serve(request.method, request.path, request.authorization, request.body)
			if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "@") {
				t.Errorf("%s: %d %s", request.what, w.Code, w.Body.String())
			}
		}
		if w := self.serve(http.MethodPost, "/network/config/adopt", client, map[string]any{"step": "state"}); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "{}" {
			t.Errorf("where the log's move stands: %d %s", w.Code, w.Body.String())
		}
	})
}
