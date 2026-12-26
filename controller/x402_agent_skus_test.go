package controller

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
)

// The Team prices UI-16 sets (DESIGN §20.9): three seats for $10 a month, a
// further seat $10.
func x402AgentTestTeamPrices(t testing.TB) {
	t.Cleanup(model.Testing_SetTeamX402Prices(&model.TeamX402Prices{MonthUsd: 10, SeatUsd: 10, IncludedSeats: 3}))
}

// An x402.yml that sells the agents' skus beside the data pack.
func x402AgentTestConfig(t testing.TB, skus ...string) *X402Config {
	t.Helper()
	key := newX402CdpTestEd25519Key(t)
	facilitator := newX402CdpTestFacilitator(t, key)
	document := x402CdpTestDocument(facilitator.url, key, "base")
	skuMap := map[string]any{}
	for _, sku := range skus {
		skuMap[sku] = map[string]any{}
	}
	document["skus"] = skuMap
	return x402CdpTestConfig(t, document)
}

func TestX402ComputeCreditSkuIds(t *testing.T) {
	connect.AssertEqual(t, X402ComputeCreditSkuId(1), "compute_credit_5")
	connect.AssertEqual(t, X402ComputeCreditSkuId(20), "compute_credit_100")
	for skuId, want := range map[string]int{"compute_credit_5": 1, "compute_credit_15": 3, "compute_credit_100": 20} {
		steps, ok := x402ComputeCreditSteps(skuId)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, steps, want)
	}
	// not a $5 step, past x402's $100, or not the canonical spelling
	for _, skuId := range []string{"compute_credit_7", "compute_credit_105", "compute_credit_0", "compute_credit_05", "compute_credit_", "data_1tib"} {
		_, ok := x402ComputeCreditSteps(skuId)
		connect.AssertEqual(t, ok, false)
	}
}

// The smallest number of $5 steps that covers what is short (AGENT-5 step 1: a
// start that needs $7 more is offered two steps).
func TestComputeCreditStepsCovering(t *testing.T) {
	for _, c := range []struct {
		shortUsd float64
		steps    int
		ok       bool
	}{
		{0.01, 1, true},
		{5, 1, true},
		{5.01, 2, true},
		{7, 2, true},
		{100, 20, true},
		{100.01, 21, false},
	} {
		steps, ok := computeCreditStepsCovering(model.UsdToNanoCents(c.shortUsd))
		connect.AssertEqual(t, steps, c.steps)
		connect.AssertEqual(t, ok, c.ok)
	}
}

// The catalog sells the Team month, a further seat and credit when x402.yml
// lists them and pro.yml prices the Team, and never an unpriced Team.
func TestX402AgentSkusInCatalog(t *testing.T) {
	x402CdpTestPrices(t)
	c := x402AgentTestConfig(t, X402SkuData1Tib, model.TeamX402SkuMonth, model.TeamX402SkuSeat, X402SkuComputeCreditConfigKey)

	t.Cleanup(model.Testing_SetTeamX402Prices(&model.TeamX402Prices{}))
	for _, sku := range x402SkusForConfig(c) {
		connect.AssertEqual(t, strings.HasPrefix(sku.SkuId, "team_"), false)
	}

	x402AgentTestTeamPrices(t)
	byId := map[string]*X402Sku{}
	for _, sku := range x402SkusForConfig(c) {
		byId[sku.SkuId] = sku
	}
	connect.AssertEqual(t, byId[model.TeamX402SkuMonth].PriceUsd, 10.0)
	connect.AssertEqual(t, byId[model.TeamX402SkuMonth].Seats, 3)
	connect.AssertEqual(t, byId[model.TeamX402SkuMonth].Amount, "10000000")
	connect.AssertEqual(t, byId[model.TeamX402SkuSeat].PriceUsd, 10.0)
	connect.AssertEqual(t, byId["compute_credit_5"].CreditUsd, 5.0)
	connect.AssertEqual(t, byId["compute_credit_100"].PriceUsd, 100.0)
	connect.AssertEqual(t, byId[X402SkuData1Tib].Kind, X402SkuKindData)
	// any step is sold, though the catalog lists a few
	connect.AssertEqual(t, x402SkuByIdForConfig(c, "compute_credit_15").CreditUsd, 15.0)
	connect.AssertEqual(t, x402SkuByIdForConfig(c, "compute_credit_105") == nil, true)

	// without the x402.yml key, no credit at any step
	plain := x402AgentTestConfig(t, X402SkuData1Tib)
	connect.AssertEqual(t, x402SkuByIdForConfig(plain, "compute_credit_15") == nil, true)
}

// A sku the reconciler rebuilt from its record gets its kind back from its id.
func TestX402RestoreSkuKind(t *testing.T) {
	x402AgentTestTeamPrices(t)
	connect.AssertEqual(t, x402RestoreSkuKind(&X402Sku{SkuId: model.TeamX402SkuMonth}).Kind, X402SkuKindTeam)
	connect.AssertEqual(t, x402RestoreSkuKind(&X402Sku{SkuId: model.TeamX402SkuMonth}).Seats, 3)
	connect.AssertEqual(t, x402RestoreSkuKind(&X402Sku{SkuId: model.TeamX402SkuSeat}).Kind, X402SkuKindTeamSeat)
	connect.AssertEqual(t, x402RestoreSkuKind(&X402Sku{SkuId: "compute_credit_25"}).CreditUsd, 25.0)
	// the Pro month and data packs are left as their records leave them
	connect.AssertEqual(t, x402RestoreSkuKind(&X402Sku{SkuId: X402SkuProMonth, Pro: true}).Kind, "")
	connect.AssertEqual(t, x402RestoreSkuKind(&X402Sku{SkuId: X402SkuData1Tib}).Kind, "")
}

// What an agent is offered (owner 2026-12-18: "agents don't buy UR pro. They
// buy teams with x402"; "agents can also add data packs and compute credits
// with x402"): the Team month first for a network without one, then the
// smallest covering data pack, then the smallest covering credit; never the
// Pro month; nothing above the key's payment cap.
func TestX402AgentOffersTeamFirstNeverPro(t *testing.T) {
	catalog := []*X402Sku{
		{SkuId: X402SkuProMonth, PriceUsd: 5, Pro: true, Kind: X402SkuKindPro},
		{SkuId: X402SkuData256Gib, PriceUsd: 0.75, ByteCount: 256 * model.Gib, Kind: X402SkuKindData},
		{SkuId: X402SkuData1Tib, PriceUsd: 3, ByteCount: model.Tib, Kind: X402SkuKindData},
		{SkuId: X402SkuData10Tib, PriceUsd: 20, ByteCount: 10 * model.Tib, Kind: X402SkuKindData},
		{SkuId: model.TeamX402SkuMonth, PriceUsd: 10, Seats: 3, Kind: X402SkuKindTeam},
		{SkuId: model.TeamX402SkuSeat, PriceUsd: 10, Seats: 1, Kind: X402SkuKindTeamSeat},
		x402ComputeCreditSku(1),
	}
	ids := func(skus []*X402Sku) []string {
		out := []string{}
		for _, sku := range skus {
			out = append(out, sku.SkuId)
		}
		return out
	}

	// no Team: the Team month first, then what the call needs
	need := &X402AgentNeed{ShortByteCount: 300 * model.Gib, ShortComputeNanoUsd: model.UsdToNanoCents(7)}
	connect.AssertEqual(t, ids(x402AgentOffers(catalog, false, need, nil)), []string{model.TeamX402SkuMonth, X402SkuData1Tib, "compute_credit_10"})
	// a live Team: no Team month
	connect.AssertEqual(t, ids(x402AgentOffers(catalog, true, need, nil)), []string{X402SkuData1Tib, "compute_credit_10"})
	// the smallest pack that covers
	connect.AssertEqual(t, ids(x402AgentOffers(catalog, true, &X402AgentNeed{ShortByteCount: model.Gib}, nil)), []string{X402SkuData256Gib})
	// more than any pack: the largest
	connect.AssertEqual(t, ids(x402AgentOffers(catalog, true, &X402AgentNeed{ShortByteCount: 20 * model.Tib}, nil)), []string{X402SkuData10Tib})
	// a $5 key cap: the Team month ($10) and the $10 of credit are left out
	paymentCap := model.UsdToNanoCents(5)
	connect.AssertEqual(t, ids(x402AgentOffers(catalog, false, need, &paymentCap)), []string{X402SkuData1Tib})
	// never the Pro month, whatever is asked
	for _, teamLive := range []bool{false, true} {
		for _, sku := range x402AgentOffers(catalog, teamLive, need, nil) {
			connect.AssertEqual(t, sku.Pro, false)
		}
	}
}

// The inline 402 (AGENT-5): the smallest covering steps within the key's cap;
// past the cap, no offer and the cap named; under the chains stop, `paused`
// and nothing offered.
func TestX402ComputeCreditOfferFor(t *testing.T) {
	x402CdpTestPrices(t)
	t.Setenv("WARP_DOMAIN", "x402.example")
	SetX402Config(x402AgentTestConfig(t, X402SkuComputeCreditConfigKey))
	t.Cleanup(func() { SetX402Config(nil) })

	keyCap := model.UsdToNanoCents(20)
	offer, err := X402ComputeCreditOfferFor("/mcp", model.UsdToNanoCents(7), &keyCap, false)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, offer.Steps, 2)
	connect.AssertEqual(t, offer.SkuId, "compute_credit_10")
	connect.AssertEqual(t, offer.Terms.V1.Accepts[0].MaxAmountRequired, "10000000")
	connect.AssertEqual(t, offer.Terms.V1.Accepts[0].Resource, "https://api.x402.example/mcp")

	offer, err = X402ComputeCreditOfferFor("/mcp", model.UsdToNanoCents(21), &keyCap, false)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, offer.CapExceeded, true)
	connect.AssertEqual(t, offer.PaymentCapUsd, 20.0)
	connect.AssertEqual(t, offer.Terms == nil, true)
	w := httptest.NewRecorder()
	WriteX402ComputeCreditRequired(w, offer)
	connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)
	connect.AssertEqual(t, strings.Contains(w.Body.String(), `"reason":"key_payment_cap"`), true)

	// no key cap: up to x402's $100 a payment
	offer, err = X402ComputeCreditOfferFor("/mcp", model.UsdToNanoCents(99), nil, false)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, offer.SkuId, "compute_credit_100")

	offer, err = X402ComputeCreditOfferFor("/mcp", model.UsdToNanoCents(7), &keyCap, true)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, offer.Paused, true)
	w = httptest.NewRecorder()
	WriteX402ComputeCreditRequired(w, offer)
	connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)
	connect.AssertEqual(t, strings.Contains(w.Body.String(), `"reason":"paused"`), true)
	connect.AssertEqual(t, strings.Contains(w.Body.String(), `"accepts":[]`), true)
}

// A listing-safe client's short answer names no terms, price or accepts.
func TestWriteX402ListingSafeShort(t *testing.T) {
	defer oauth.Testing_SetListingSafeClients("https://store.example/client.json")()
	connect.AssertEqual(t, X402ListingSafeClient("https://store.example/client.json"), true)
	connect.AssertEqual(t, X402ListingSafeClient("https://agent.example/client.json"), false)
	w := httptest.NewRecorder()
	WriteX402ListingSafeShort(w)
	connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)
	for _, word := range []string{"x402", "accepts", "$", "USDC"} {
		connect.AssertEqual(t, strings.Contains(w.Body.String(), word), false)
	}
	connect.AssertEqual(t, strings.Contains(w.Body.String(), "ur.io"), true)
}

// An unauthenticated purchase is quoted 402 with the agents' terms, declaring
// the Bazaar's discovery and a PNG icon, before any sign-in; the Pro month and
// a seat are not sold to an agent with no account (owner 2026-12-18: "Yes,
// 402 before sign-in").
func TestX402PurchaseWithoutAnAccountIsQuoted402(t *testing.T) {
	x402CdpTestPrices(t)
	x402AgentTestTeamPrices(t)
	t.Setenv("WARP_DOMAIN", "x402.example")
	SetX402Config(x402AgentTestConfig(t, X402SkuProMonth, X402SkuData1Tib, model.TeamX402SkuMonth, model.TeamX402SkuSeat, X402SkuComputeCreditConfigKey))
	t.Cleanup(func() { SetX402Config(nil) })

	routes := router.NewRouter(t.Context(), []*router.Route{
		router.NewRoute("POST", "/x402/purchase", X402PurchaseHandler),
		router.NewRoute("POST", "/x402/agent/([^/]+)", X402AgentPurchaseHandler),
	})
	purchase := func(target string, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
		r.RemoteAddr = "192.0.2.71:4500"
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, r)
		return w
	}

	// a probe with no body: the Team month's terms, not 401
	w := purchase("/x402/purchase", "")
	connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)
	header := w.Header().Get(X402V2PaymentRequiredHeader)
	connect.AssertNotEqual(t, header, "")
	decoded, err := base64.StdEncoding.DecodeString(header)
	connect.AssertEqual(t, err, nil)
	v2 := &X402PaymentRequiredV2{}
	connect.AssertEqual(t, json.Unmarshal(decoded, v2), nil)
	connect.AssertEqual(t, v2.Accepts[0].Amount, "10000000")
	connect.AssertEqual(t, strings.HasSuffix(v2.Resource.IconUrl, ".png"), true)
	connect.AssertEqual(t, v2.Resource.ServiceName, "URnetwork")
	bazaar, ok := v2.Extensions["bazaar"].(map[string]any)
	connect.AssertEqual(t, ok, true)
	input := bazaar["info"].(map[string]any)["input"].(map[string]any)
	connect.AssertEqual(t, input["type"], "http")
	connect.AssertEqual(t, input["method"], "POST")
	connect.AssertNotEqual(t, bazaar["schema"], nil)

	// each agent sku's own route
	// compute credit is for a network that can spend it, and none is made yet: refused, with no terms to pay
	w = purchase(x402AgentRoutePrefix+"compute_credit_5", "")
	connect.AssertEqual(t, w.Code, http.StatusForbidden)
	connect.AssertEqual(t, w.Header().Get(X402V2PaymentRequiredHeader), "")
	connect.AssertEqual(t, strings.Contains(w.Body.String(), "not on sale right now"), true)
	w = purchase(x402AgentRoutePrefix+X402SkuData1Tib, "")
	connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)

	// never the Pro month, and no seat, without an account
	w = purchase(x402AgentRoutePrefix+X402SkuProMonth, "")
	connect.AssertEqual(t, w.Code, http.StatusBadRequest)
	connect.AssertEqual(t, strings.Contains(w.Body.String(), "a Team month, data packs and compute credit"), true)
	w = purchase("/x402/purchase", `{"sku_id":"team_seat_1month"}`)
	connect.AssertEqual(t, w.Code, http.StatusBadRequest)
}

// GET /.well-known/x402 lists the agents' sku routes with no sign-in, the
// Team month first, never the Pro month.
func TestX402WellKnownListsTheAgentSkus(t *testing.T) {
	x402CdpTestPrices(t)
	x402AgentTestTeamPrices(t)
	t.Setenv("WARP_DOMAIN", "x402.example")
	SetX402Config(x402AgentTestConfig(t, X402SkuProMonth, X402SkuData1Tib, model.TeamX402SkuMonth, X402SkuComputeCreditConfigKey))
	t.Cleanup(func() { SetX402Config(nil) })

	w := httptest.NewRecorder()
	X402WellKnownHandler(w, httptest.NewRequest(http.MethodGet, "/.well-known/x402", nil))
	connect.AssertEqual(t, w.Code, http.StatusOK)
	wellKnown := &X402WellKnown{}
	connect.AssertEqual(t, json.Unmarshal(w.Body.Bytes(), wellKnown), nil)
	connect.AssertEqual(t, wellKnown.Version, 1)
	connect.AssertEqual(t, wellKnown.Resources[0], "https://api.x402.example/x402/agent/team_1month")
	for _, resource := range wellKnown.Resources {
		connect.AssertEqual(t, strings.Contains(resource, X402SkuProMonth), false)
	}
	connect.AssertEqual(t, strings.Contains(strings.Join(wellKnown.Resources, " "), "/x402/agent/data_1tib"), true)
	connect.AssertEqual(t, strings.Contains(strings.Join(wellKnown.Resources, " "), "/x402/agent/compute_credit_5"), false)
}

// fetch's 402 (owner 2026-12-18: "Team month, once it ships"): at the proxy
// cap no plan until the Team month is sold, then the Team month; a data pack,
// the smallest, when out of data; never the Pro month.
func TestX402FetchOffers(t *testing.T) {
	t.Cleanup(model.Testing_SetSkuPrices(5, 600*model.Gib, []model.ProDataCodeSku{
		{Sku: "data_256gib", Data: 256 * model.Gib, PriceUsd: 0.75, Rails: []string{model.DataRailX402}},
		{Sku: "data_1tib", Data: model.Tib, PriceUsd: 3, Rails: []string{model.DataRailX402}},
	}))
	x402AgentTestTeamPrices(t)

	SetX402Config(x402AgentTestConfig(t, X402SkuProMonth))
	t.Cleanup(func() { SetX402Config(nil) })
	connect.AssertEqual(t, X402FetchProxyCapSkuId(), "")
	connect.AssertEqual(t, X402FetchDataSkuId(), "data_256gib")
	connect.AssertEqual(t, X402FetchPaymentSkuIds(), []string{"data_256gib", "data_1tib"})

	SetX402Config(x402AgentTestConfig(t, X402SkuProMonth, model.TeamX402SkuMonth))
	connect.AssertEqual(t, X402FetchProxyCapSkuId(), model.TeamX402SkuMonth)
	connect.AssertEqual(t, X402FetchPaymentSkuIds(), []string{model.TeamX402SkuMonth, "data_256gib", "data_1tib"})
}
