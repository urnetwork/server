package api

// Agents don't buy UR Pro (owner 2026-12-18: "agents don't buy UR pro. They buy
// teams with x402"): a free network's agent key calls every route an agent key
// may call, and the routes an agent uses with no account, through the router the
// api serves. No answer offers UR Pro, whether a Team month is on sale or not,
// and whether every plan has hosted proxies or they are part of Pro. A route
// added to agentKeyRoutes fails here until it is walked.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sdk"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
)

// Turns x402 on for Base USDC, with x402.yml listing the Pro month as it does
// today, a data pack in pro.yml, and a Team month priced or not. The returned
// count is of the facilitator's calls: nothing here may reach it.
func agentNeverProTestX402(t testing.TB, teamSold bool) *atomic.Int64 {
	t.Helper()
	calls := &atomic.Int64{}
	facilitator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/verify") || strings.HasSuffix(r.URL.Path, "/settle") {
			calls.Add(1)
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(facilitator.Close)
	_, cdpKey, err := ed25519.GenerateKey(rand.Reader)
	connect.AssertEqual(t, err, nil)
	c := &controller.X402Config{
		Enabled:       true,
		PayTo:         map[string]string{controller.X402NetworkBase: "0x" + strings.Repeat("c3", 20)},
		Networks:      []string{controller.X402NetworkBase},
		Asset:         controller.X402AssetUsdc,
		MaxPaymentUsd: 100,
	}
	c.Facilitator.Url = facilitator.URL
	c.Facilitator.ApiKeyId = "00000000-0000-4000-8000-0000000000e1"
	c.Facilitator.ApiKeySecret = base64.StdEncoding.EncodeToString(cdpKey)
	connect.AssertEqual(t, json.Unmarshal([]byte(`{"pro_1month":{},"team_1month":{},"compute_credit":{}}`), &c.Skus), nil)
	controller.SetX402Config(c)
	t.Cleanup(func() { controller.SetX402Config(nil) })
	t.Cleanup(model.Testing_SetSkuPrices(5, 600*model.Gib, []model.ProDataCodeSku{{Data: model.Tib, PriceUsd: 3}}))
	team := &model.TeamX402Prices{}
	if teamSold {
		team = &model.TeamX402Prices{MonthUsd: 10, SeatUsd: 10, IncludedSeats: 3}
	}
	t.Cleanup(model.Testing_SetTeamX402Prices(team))
	// the plans' features as pro.yml ships them: no OpenVPN on the free plan
	t.Cleanup(model.Testing_SetEnforceFeatures(true))
	openVpn := model.Pro().Free.OpenVpnProxy
	model.Pro().Free.OpenVpnProxy = false
	t.Cleanup(func() { model.Pro().Free.OpenVpnProxy = openVpn })
	return calls
}

// UR Pro as an offer: by its name, "Pro" alone too, or as a sku that grants it.
var agentNeverProOffer = regexp.MustCompile(`\bPro\b|[Uu]pgrade to|"pro":true|"kind":"pro"`)

// One request, and what its answer says.
type agentNeverProProbe struct {
	name   string
	method string
	path   string
	body   any
	// an agent that asks for x402 terms
	asksX402 bool
	// the agent key's, unless the caller has no account
	noAccount bool
	// a plan lifts the refusal it is answered with
	planRefusal bool
	// what a network that is no Team is answered, 403, where the call is one for a Team
	teamRefusal string
	// the caller's network has something to spend compute credit on (computeApiCheckout)
	creditOnSale bool
}

func (self *agentNeverProProbe) serve(t testing.TB, f *agentKeyDbFixture) *httptest.ResponseRecorder {
	t.Helper()
	bodyBytes := []byte{}
	if self.body != nil {
		var err error
		bodyBytes, err = json.Marshal(self.body)
		connect.AssertEqual(t, err, nil)
	}
	r := httptest.NewRequest(self.method, self.path, bytes.NewReader(bodyBytes))
	r.RemoteAddr = "198.51.100.43:4000"
	r.Header.Set("Content-Type", "application/json")
	if !self.noAccount {
		r.Header.Set("Authorization", f.agent())
	}
	if self.asksX402 {
		r.Header.Set("X-UR-X402", "1")
	}
	if self.creditOnSale {
		r = r.WithContext(context.WithValue(r.Context(), computeApiSalesNetworkKey{}, operator.Id(f.networkId)))
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	return w
}

func TestNoAgentRouteOffersUrPro(t *testing.T) {
	for _, partOfPro := range []bool{false, true} {
		for _, teamSold := range []bool{false, true} {
			noAgentRouteOffersUrPro(t, partOfPro, teamSold)
		}
	}
}

func noAgentRouteOffersUrPro(t *testing.T, partOfPro bool, teamSold bool) {
	registerComputeApiTestSales.Do(func() {
		sidecarcontroller.RegisterComputeSpendableService("api_community_checkout_test", &computeApiCheckout{})
	})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		facilitatorCalls := agentNeverProTestX402(t, teamSold)
		self := newAgentKeyDbFixture(t, ctx, map[string]any{"spend_cap_day_usd": 100, "payment_cap_usd": 100})

		country := &model.Location{LocationType: model.LocationTypeCountry, Country: "Germany", CountryCode: "de"}
		model.CreateLocation(ctx, country)
		proxy := func(change func(proxyConfig *model.ProxyConfig)) *model.AuthNetworkClientArgs {
			proxyConfig := &model.ProxyConfig{InitialDeviceState: &model.ExtendedProxyDeviceState{
				ProxyDeviceState: model.ProxyDeviceState{
					Location: &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{LocationId: server.ToSdkId(country.LocationId)}},
				},
			}}
			if change != nil {
				change(proxyConfig)
			}
			return &model.AuthNetworkClientArgs{Description: "agent", DeviceSpec: "agent", ProxyConfig: proxyConfig}
		}
		// the free plan's one hosted proxy, so the next is over its cap
		var opened model.AuthNetworkClientResult
		self.call(t, http.MethodPost, "/network/auth-client", self.agent(), proxy(nil), http.StatusOK, &opened)
		if opened.Error != nil || opened.ProxyConfigResult == nil {
			t.Fatalf("the plan's own proxy was not opened: %+v", opened.Error)
		}
		if partOfPro {
			// past the 30 days, so the network's plan has no hosted proxies
			launchTime := server.NowUtc().Add(-model.CommunityHostedProxyGrace - 24*time.Hour)
			defer model.Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
		}

		// every route an agent key may call, by agentKeyRoutes' names; the
		// key revokes itself last
		authClient := []*agentNeverProProbe{}
		for name, change := range map[string]func(proxyConfig *model.ProxyConfig){
			"the proxy cap":     nil,
			"a residential one": func(proxyConfig *model.ProxyConfig) { proxyConfig.ExitClass = model.ExitClassResidential },
			"a unique exit":     func(proxyConfig *model.ProxyConfig) { proxyConfig.UniqueExit = true },
			"OpenVPN":           func(proxyConfig *model.ProxyConfig) { proxyConfig.EnableOpenVpn = true },
		} {
			for _, asksX402 := range []bool{false, true} {
				authClient = append(authClient, &agentNeverProProbe{name: name, path: "/network/auth-client", body: proxy(change), asksX402: asksX402, planRefusal: true})
			}
		}
		walked := map[string][]*agentNeverProProbe{
			"POST /network/auth-client": authClient,
			"POST /network/remove-client": {
				{name: "another network's client", path: "/network/remove-client", body: map[string]any{"client_id": server.NewId()}},
			},
			"POST /network/find-providers2": {
				{name: "a residential exit", path: "/network/find-providers2", planRefusal: true, body: map[string]any{
					"specs": []map[string]any{{"best_available": true}}, "count": 1, "exit_class": model.ExitClassResidential,
				}},
			},
			"POST /x402/purchase": {
				{name: "a data pack", path: "/x402/purchase", body: map[string]any{"sku_id": "data_1tib"}},
				{name: "the Pro month by its id", path: "/x402/purchase", body: map[string]any{"sku_id": "pro_1month"}},
				{name: "no sku", path: "/x402/purchase"},
				{name: "no account and no sku", path: "/x402/purchase", noAccount: true},
				{name: "no account, the Pro month by its id", path: "/x402/purchase", body: map[string]any{"sku_id": "pro_1month"}, noAccount: true},
			},
			"POST /x402/agent/([^/]+)": {
				{name: "a data pack", path: "/x402/agent/data_1tib"},
				{name: "compute credit", path: "/x402/agent/compute_credit_5", creditOnSale: true},
				{name: "the Team month", path: "/x402/agent/team_1month", teamRefusal: model.ErrTeamX402NotTeam.Error()},
				{name: "the Pro month by its id", path: "/x402/agent/pro_1month"},
				{name: "no account, the Pro month by its id", path: "/x402/agent/pro_1month", noAccount: true},
			},
			"GET /account/usage": {{name: "usage", path: "/account/usage"}},
			"POST /account/api-key/revoke": {
				{name: "itself", path: "/account/api-key/revoke", body: map[string]any{"id": self.agentKeyId}},
			},
		}
		for key := range agentKeyRoutes {
			if len(walked[key]) == 0 {
				t.Errorf("%s takes an agent key and is not walked", key)
			}
		}
		connect.AssertEqual(t, len(walked), len(agentKeyRoutes))
		probes := []*agentNeverProProbe{}
		for key, routeProbes := range walked {
			method, _, _ := strings.Cut(key, " ")
			for _, probe := range routeProbes {
				probe.method = method
				if key != "POST /account/api-key/revoke" {
					probes = append(probes, probe)
				}
			}
		}
		// and what an agent reads and calls before it has an account
		for _, path := range []string{"/x402/skus", "/.well-known/x402", "/pay/gamma/services.json"} {
			probes = append(probes, &agentNeverProProbe{name: path, method: http.MethodGet, path: path, noAccount: true})
		}
		probes = append(probes, &agentNeverProProbe{name: "a paid sign-up", method: http.MethodPost, path: "/auth/network-create", noAccount: true, body: map[string]any{
			"terms": true, "agent": true, "agent_payment": map[string]any{"sku_id": "pro_1month"},
		}})
		probes = append(probes, walked["POST /account/api-key/revoke"]...)

		for _, probe := range probes {
			w := probe.serve(t, self)
			what := fmt.Sprintf("%s %s (%s), hosted proxies part of Pro = %t", probe.method, probe.path, probe.name, partOfPro)
			notTeam := probe.teamRefusal != "" && w.Code == http.StatusForbidden && strings.Contains(w.Body.String(), probe.teamRefusal)
			if w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden && !notTeam || w.Code == http.StatusNotFound || http.StatusInternalServerError <= w.Code {
				t.Errorf("%s was not reached: %d %s", what, w.Code, w.Body.String())
			}
			text := w.Body.String()
			if header := w.Header().Get("PAYMENT-REQUIRED"); header != "" {
				decoded, err := base64.StdEncoding.DecodeString(header)
				connect.AssertEqual(t, err, nil)
				text += "\n" + string(decoded)
			}
			if offer := agentNeverProOffer.FindString(text); offer != "" {
				t.Errorf("%s offers an agent UR Pro (%q): %s", what, offer, text)
			}
			// the id of the sku it asked for is its own
			if strings.Contains(text, "pro_1month") {
				t.Errorf("%s names the Pro month: %s", what, text)
			}
			// a network without them is told so, whichever proxy it asks for
			if probe.path == "/network/auth-client" {
				if refused := strings.Contains(text, model.ReasonProxyProRequired); refused != partOfPro {
					t.Errorf("%s: refused for want of hosted proxies = %t: %s", what, refused, text)
				}
			}
			if probe.planRefusal {
				if !strings.Contains(text, "erson can add a plan at https://ur.io") {
					t.Errorf("%s does not say who can add a plan: %s", what, text)
				}
				if quoted := w.Code == http.StatusPaymentRequired; quoted != (teamSold && probe.asksX402) {
					t.Errorf("%s: quoted = %t with a Team month on sale = %t: %s", what, quoted, teamSold, text)
				}
			}
		}
		connect.AssertEqual(t, facilitatorCalls.Load(), int64(0))
	})
}
