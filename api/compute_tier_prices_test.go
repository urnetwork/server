package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/sidecar/handler"
)

// The plans sheet's caller carries the network's tier as it is read, whatever its credential, and a read that fails
// refuses the sheet: no plan is named by one.
func TestComputeTiersCallerCarriesTheNetworksTier(t *testing.T) {
	mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
	networkId := server.NewId()
	for _, credential := range []handler.ComputeApiCredential{
		handler.ComputeApiCredentialSidecar, handler.ComputeApiCredentialNetwork, handler.ComputeApiCredentialAgent,
	} {
		for _, billing := range []model.ComputeNetworkBilling{
			{Tier: model.NetworkTierFree, Community: true}, {Tier: model.NetworkTierPro, Community: true}, {Tier: model.NetworkTierTeam, Team: true},
		} {
			setComputeApiRead(t, &computeApiNetworkBilling, func(_ context.Context, billingNetworkId server.Id) model.ComputeNetworkBilling {
				if billingNetworkId != networkId {
					t.Fatal("read another network")
				}
				return billing
			})
			caller := &handler.ComputeApiCaller{Credential: credential, NetworkId: networkId}
			if refusal := mount.planCaller(t.Context(), caller); refusal != nil || caller.NetworkTier != string(billing.Tier) || caller.Team != billing.Team {
				t.Errorf("%v on %s: %+v, %+v", credential, billing.Tier, caller, refusal)
			}
		}
		setComputeApiRead(t, &computeApiNetworkBilling, func(context.Context, server.Id) model.ComputeNetworkBilling {
			panic(errors.New("the read failed"))
		})
		caller := &handler.ComputeApiCaller{Credential: credential, NetworkId: networkId}
		refusal := mount.planCaller(t.Context(), caller)
		if refusal == nil || refusal.status != http.StatusServiceUnavailable || refusal.code != computeApiRefusalUnavailable ||
			refusal.retryAfter != mount.settings.UnavailableRetryAfter || caller.NetworkTier != "" || caller.Team {
			t.Errorf("%v after a failed read: %+v, %+v", credential, caller, refusal)
		}
	}
}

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
