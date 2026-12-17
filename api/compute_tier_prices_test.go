package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/sidecar/handler"
)

// QD-1955. A present but malformed credential is private even on refusal.
// The anonymous feed cannot use any caller state.
func TestComputeTiersCacheOnlyTheAnonymousFeed(t *testing.T) {
	setComputeApiRead(t, &computeApiLedgerLinked, func() bool { return true })
	setComputeApiRead(t, &computeApiNetworkBilling, func(context.Context, server.Id) model.ComputeNetworkBilling {
		t.Fatal("read a network on the public feed")
		return model.ComputeNetworkBilling{}
	})
	calls := 0
	setComputeApiRead(t, &computeApiPublicTiers, func(context.Context) *handler.ComputeApiAnswer {
		calls++
		return &handler.ComputeApiAnswer{Status: http.StatusOK, Body: []byte(`{"plans":[],"price_list":{}}`)}
	})
	route := computeApiRoutesByKey(t)["GET /compute/tiers"]
	serve := func(values []string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/compute/tiers", nil)
		if values != nil {
			req.Header["Authorization"] = values
		}
		w := httptest.NewRecorder()
		router.NewRouter(context.Background(), []*router.Route{route}).ServeHTTP(w, req)
		if w.Header().Get("Vary") != "Authorization" {
			t.Fatalf("a cache can conflate public and private requests: %v", w.Header())
		}
		return w
	}
	if w := serve(nil); w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "public, max-age=300" || calls != 1 {
		t.Fatal("no public feed")
	}
	for _, values := range [][]string{{""}, {" "}, {"Bearer"}, {"Bearer invalid"}, {"Bearer invalid", ""}} {
		w := serve(values)
		if w.Code < 400 || w.Header().Get("Cache-Control") != "private, no-store" || calls != 1 {
			t.Fatalf("malformed credential reached the cache: %d %v", w.Code, w.Header())
		}
	}
}
