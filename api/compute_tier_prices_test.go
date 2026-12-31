package api

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/sidecar/handler"
	sidecarmodel "github.com/urnetwork/sidecar/model"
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

// The public plans carry pro.yml's prices, as the checkouts charge them: a changed pro.yml
// changes the next answer, a price it lacks is left out and never replaced, and the answer
// still holds the plans and the price list alone (QD-1955). It reads no network, and no table
// of the ledger, whose link a binary without it answers for
// (TestComputeApiMountAnswersUnavailableWithoutTheLedger).
func TestComputeTiersPlansAtProYmlsPrices(t *testing.T) {
	setComputeApiRead(t, &computeApiLedgerLinked, func() bool { return true })
	setComputeApiRead(t, &computeApiNetworkBilling, func(context.Context, server.Id) model.ComputeNetworkBilling {
		t.Fatal("read a network on the public feed")
		return model.ComputeNetworkBilling{}
	})
	// installs the sources, once a process
	route := computeApiRoutesByKey(t)["GET /compute/tiers"]
	setComputeApiRead(t, &computeApiPublicTiers, func(ctx context.Context) *handler.ComputeApiAnswer {
		tiers, err := handler.ComputePublicTiersOf(nil, ctx, &sidecarmodel.ComputePriceList{})
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(tiers)
		if err != nil {
			t.Fatal(err)
		}
		return &handler.ComputeApiAnswer{Status: http.StatusOK, Body: body}
	})
	plans := func() map[string]string {
		w := httptest.NewRecorder()
		router.NewRouter(context.Background(), []*router.Route{route}).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/compute/tiers", nil))
		answer := map[string]json.RawMessage{}
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != http.StatusOK {
			t.Fatalf("public feed %d, %v", w.Code, err)
		}
		if keys := slices.Sorted(maps.Keys(answer)); !slices.Equal(keys, []string{"plans", "price_list"}) {
			t.Fatalf("the public answer holds %v", keys)
		}
		rows := []json.RawMessage{}
		if err := json.Unmarshal(answer["plans"], &rows); err != nil || len(rows) != 6 {
			t.Fatalf("plans %s, %v", answer["plans"], err)
		}
		return map[string]string{"network_pro": string(rows[1]), "team": string(rows[5])}
	}
	check := func(pro string, team string) {
		t.Helper()
		if actual := plans(); actual["network_pro"] != pro || actual["team"] != team {
			t.Errorf("plans\n got %s\n     %s\nwant %s\n     %s", actual["network_pro"], actual["team"], pro, team)
		}
	}

	defer model.Testing_SetProPriceTiers(model.Testing_ProPriceTier("t1", 5, 40))()
	// Pro's storage lies on its own devices until one can move it here (sidecar.yml's storage_move)
	if pro := plans()["network_pro"]; strings.Contains(pro, "storage_byte_count") {
		t.Errorf("Pro names storage with us while none can move here: %s", pro)
	}
	defer server.Testing_PushSidecarConfig("sidecar:\n  storage_move: {enabled: true}\n")()
	restoreTeam := model.Testing_SetTeamPrices(model.Testing_TeamPrices{BaseUsd: 10, BaseYearUsd: 80, SeatUsd: 10, SeatYearUsd: 80, IncludedSeats: 3, TransferTibUsd: 3, SeatQuotas: []string{"data", "storage"}, StorageByteCount: 10_000_000_000})
	check(`{"plan":"network_pro","name":"Pro","month_nano_usd":5000000000,"year_nano_usd":40000000000,"storage_byte_count":10000000000}`,
		`{"plan":"team","name":"Team","month_nano_usd":10000000000,"year_nano_usd":80000000000,"included_seats":3,"seat_month_nano_usd":10000000000,"seat_year_nano_usd":80000000000,"transfer_tib_nano_usd":3000000000,"storage_byte_count":10000000000}`)
	restoreTeam()

	// a year with no price for a further seat is not sold, and the month stays. Storage that no seat
	// adds to is none of the Team's
	restoreTeam = model.Testing_SetTeamPrices(model.Testing_TeamPrices{BaseUsd: 10, BaseYearUsd: 80, SeatUsd: 10, IncludedSeats: 3, StorageByteCount: 10_000_000_000})
	check(`{"plan":"network_pro","name":"Pro","month_nano_usd":5000000000,"year_nano_usd":40000000000,"storage_byte_count":10000000000}`,
		`{"plan":"team","name":"Team","month_nano_usd":10000000000,"included_seats":3,"seat_month_nano_usd":10000000000}`)
	restoreTeam()

	// 4.1 dollars in floating point end just under 4100000000 nano-dollars: a truncation loses one
	restorePro := model.Testing_SetProPriceTiers(model.Testing_ProPriceTier("t1", 4.1, 0))
	defer model.Testing_SetTeamPrices(model.Testing_TeamPrices{BaseUsd: 12.1, SeatUsd: 2.01, StorageByteCount: 20_000_000_000})()
	check(`{"plan":"network_pro","name":"Pro","month_nano_usd":4100000000,"storage_byte_count":20000000000}`,
		`{"plan":"team","name":"Team","month_nano_usd":12100000000,"seat_month_nano_usd":2010000000}`)
	restorePro()

	// no price for a further seat is a Team no checkout sells
	defer model.Testing_SetTeamPrices(model.Testing_TeamPrices{BaseUsd: 10, IncludedSeats: 3, SeatQuotas: []string{"storage"}, StorageByteCount: 10_000_000_000})()
	defer model.Testing_SetProPriceTiers()()
	defer model.Testing_SetSkuPrices(0, 0, nil)()
	if row := plans()["team"]; row != `{"plan":"team","name":"Team"}` {
		t.Errorf("a Team without a seat price: %s", row)
	}
}

func TestComputePlanNanoUsd(t *testing.T) {
	for usd, expected := range map[float64]int64{
		-1: 0, 0: 0, 0.29: 290_000_000, 2.01: 2_010_000_000, 4.1: 4_100_000_000, 4.22: 4_220_000_000, 79.99: 79_990_000_000,
	} {
		if actual := computePlanNanoUsd(usd); actual != expected {
			t.Errorf("$%v is %d nano-dollars, not %d", usd, actual, expected)
		}
	}
}
