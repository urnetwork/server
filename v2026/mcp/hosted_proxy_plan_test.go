package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/oauth"
	"github.com/urnetwork/server/v2026/session"
)

// The auth-client refusal of a hosted proxy that needs Pro (model
// hosted_proxy_plan.go).
func hostedProxyTestRefusal() *model.AuthNetworkClientError {
	return model.Testing_HostedProxyProRequiredRefusal()
}

// How often `request` was refused so far in this process, as the service
// exports it.
func hostedProxyTestRefusals(t testing.TB, request string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	connect.AssertEqual(t, err, nil)
	for _, family := range families {
		if family.GetName() != "urnetwork_hosted_proxy_plan_refusals_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "request" && label.GetValue() == request {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	t.Fatalf("no refusal series for %s", request)
	return 0
}

// x402 selling the Pro month, the Team month and the data packs, with no
// facilitator to reach.
func hostedProxyTestX402(t *testing.T) {
	t.Helper()
	t.Setenv("WARP_DOMAIN", "x402.example")
	t.Cleanup(model.Testing_SetSkuPrices(5, 600*model.Gib, []model.ProDataCodeSku{
		{Sku: "data_256gib", Data: 256 * model.Gib, PriceUsd: 0.75, Rails: []string{model.DataRailX402}},
	}))
	t.Cleanup(model.Testing_SetTeamX402Prices(&model.TeamX402Prices{MonthUsd: 10, SeatUsd: 10, IncludedSeats: 3}))
	c := fetchX402TestConfig(t, "https://facilitator.x402.example")
	if err := json.Unmarshal([]byte(`{"pro_1month":{},"team_1month":{}}`), &c.Skus); err != nil {
		t.Fatal(err)
	}
	controller.SetX402Config(c)
	t.Cleanup(func() { controller.SetX402Config(nil) })
}

// fetch and proxy_create say the same of a network whose plan has no hosted
// proxies: that a person can add one, where to write for special needs, the
// refusal's reason, and where to buy the Team month, which comes first in what to do next. Neither
// names Pro: agents buy Teams. fetch quotes nothing for it, though the Team
// month is on sale and quoted at the proxy cap, since fetch takes no payment
// from such a network. Where x402 does not sell the Team month they say what a
// person does.
func TestHostedProxyThatNeedsProIsRefusedWithoutTerms(t *testing.T) {
	hostedProxyTestX402(t)
	atCap := newUpgradeRequired(&model.AuthNetworkClientError{UpgradeRequired: true, ClientLimitExceeded: true, Message: "at the cap"})
	if atCap.terms == nil || atCap.reason != "" {
		t.Fatalf("the proxy cap's refusal: %+v, want the Team month's terms", atCap)
	}
	requireNoUrProOffer(t, "the proxy cap's terms", atCap.message+atCap.terms.V1.Error)
	upgrade := newUpgradeRequired(hostedProxyTestRefusal())
	if upgrade.terms != nil {
		t.Fatal("a hosted proxy that needs Pro was quoted")
	}

	message := "Hosted proxies need a plan that this network doesn't have. A person can add a plan at https://ur.io. Special proxy needs? Tell us about your use case: support@ur.io"
	nextStep := "Buy a Team month by x402 at POST /x402/purchase, sku_id team_1month, then call again. Or a person on the account adds a plan at https://ur.io."
	result, out, err := fetchUpgradeResult(upgrade)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.IsError, true)
	connect.AssertEqual(t, out.Reason, "proxy_pro_required")
	connect.AssertEqual(t, out.NextStep, nextStep)
	connect.AssertEqual(t, out.X402Version, 0)
	connect.AssertEqual(t, resultText(result), message+"\n"+nextStep)

	created := proxyCreateRefusedResult(hostedProxyTestRefusal(), false)
	connect.AssertEqual(t, created.IsError, true)
	connect.AssertEqual(t, resultText(created), message+"\n"+nextStep)
	connect.AssertEqual(t, *created.StructuredContent.(*ProxyCreateRefusal), ProxyCreateRefusal{
		Reason:   "proxy_pro_required",
		Message:  message,
		NextStep: nextStep,
	})

	// any other refusal of a create is its text for an agent alone, as before
	refusal := &model.AuthNetworkClientError{UpgradeRequired: true, ClientLimitExceeded: true, Message: "upgrade to UR Pro"}
	other := proxyCreateRefusedResult(refusal, false)
	connect.AssertEqual(t, resultText(other), refusal.AgentMessage())
	requireNoUrProOffer(t, "another refusal", resultText(other))
	connect.AssertEqual(t, other.StructuredContent == nil, true)

	// no Team month on sale, then x402 off: a person adds a plan, and no
	// purchase is named
	proMonthAlone := fetchX402TestConfig(t, "https://facilitator.x402.example")
	for _, c := range []*controller.X402Config{proMonthAlone, nil} {
		controller.SetX402Config(c)
		result, out, _ = fetchUpgradeResult(upgrade)
		connect.AssertEqual(t, out.NextStep, MsgPlanRequiredNextStep)
		connect.AssertEqual(t, resultText(result), message+"\n"+MsgPlanRequiredNextStep)
		requireNoUrProOffer(t, "a refusal with no Team month on sale", resultText(result))
	}
}

// What a new proxy's answer adds in the 30 days: when the proxy stops, how it is
// kept and where to write for special needs. The Team month is named where x402 sells it, except to
// a store's client, which is told of no payment, and Pro nowhere.
func TestNewHostedProxySaysWhenItStops(t *testing.T) {
	hostedProxyTestX402(t)
	connect.AssertEqual(t, hostedProxyEndStep(nil, false), "")
	plan := &model.HostedProxiesPlan{
		HostedProxies:        model.HostedProxiesGrace,
		HostedProxiesEndTime: time.Date(2027, 2, 19, 17, 0, 0, 0, time.UTC),
	}
	requireEndStep := func(name string, listingSafe bool, teamNamed bool) {
		t.Helper()
		endStep := hostedProxyEndStep(plan, listingSafe)
		for _, says := range []string{"2027-02-19 17:00 UTC", "a person can add a plan at https://ur.io", "Special proxy needs? Tell us about your use case: support@ur.io"} {
			if !strings.Contains(endStep, says) {
				t.Errorf("%s: %q lacks %q", name, endStep, says)
			}
		}
		connect.AssertEqual(t, strings.Contains(endStep, "sku_id team_1month"), teamNamed)
		requireNoUrProOffer(t, name, endStep)
		if listingSafe {
			for _, word := range listingSafeTestForbidden {
				if strings.Contains(endStep, word) {
					t.Errorf("%s: %q has %q", name, endStep, word)
				}
			}
		}
	}
	requireEndStep("a Team month on sale", false, true)
	requireEndStep("a store's client", true, false)
	controller.SetX402Config(nil)
	requireEndStep("x402 off", false, false)
}

// A store's client is told the same with no payment in it.
func TestListingSafeClientIsToldAHostedProxyNeedsProInPlainWords(t *testing.T) {
	hostedProxyTestX402(t)
	fetched, out, err := listingSafeFetchShortResult(newUpgradeRequired(hostedProxyTestRefusal()))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, out.Reason, "proxy_pro_required")
	connect.AssertEqual(t, out.NextStep, MsgPlanRequiredNextStep)
	for name, result := range map[string]*mcpsdk.CallToolResult{
		"fetch":        fetched,
		"proxy_create": proxyCreateRefusedResult(hostedProxyTestRefusal(), true),
	} {
		encoded, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		for _, word := range listingSafeTestForbidden {
			if strings.Contains(string(encoded), word) {
				t.Errorf("%s shows a store client %q: %s", name, word, encoded)
			}
		}
		if !strings.Contains(resultText(result), "Special proxy needs? Tell us about your use case: support@ur.io") {
			t.Errorf("%s does not say where to write for special needs: %s", name, resultText(result))
		}
	}
}

// After the 30 days, fetch refuses a network without Pro before anything else is
// done for it. The network is out of data and sends a signed payment for a data
// pack that verifies. fetch used to settle the payment first, and out of data it
// quoted the pack first: either way the network paid for a page that then could
// not be loaded. Nothing is verified, settled or granted, no pack is quoted and
// no proxy is created, with data or without. The same payment in the 30 days,
// when a page can be loaded, is still taken.
func TestFetchRefusesANetworkThatNeedsProBeforeItPays(t *testing.T) {
	defer Testing_SetMcpCatalogListed(true)()
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		facilitator := newFetchX402TestFacilitator(t)
		defer facilitator.close()
		controller.SetX402Config(fetchX402TestConfig(t, facilitator.url))
		defer controller.SetX402Config(nil)
		// the settle transaction is synthetic: never book it in Stripe
		defer controller.Testing_SetX402StripeRecordEnabled(func() bool { return false })()
		defer model.Testing_SetSkuPrices(5, 600*model.Gib, []model.ProDataCodeSku{
			{Sku: "data_256gib", Data: 256 * model.Gib, PriceUsd: 0.75, Rails: []string{model.DataRailX402}},
		})()
		restoreSigner, err := oauth.Testing_InstallSigner()
		connect.AssertEqual(t, err, nil)
		defer restoreSigner()
		serverUrl, cleanup := startTestServer(t)
		defer cleanup()
		ctx := context.Background()

		accessToken, networkId, userId := mintTestAccessToken(t, ctx, []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch})
		clientSession := connectTestClientWithToken(t, ctx, serverUrl, accessToken)
		defer clientSession.Close()
		modelSession := session.NewLocalClientSession(ctx, "", session.NewByJwt(networkId, userId, "", false, false))
		defer modelSession.Cancel()
		day := 24 * time.Hour
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network SET create_time = $2 WHERE network_id = $1`,
				networkId,
				now.Add(-100*day),
			))
			// its address is as old: a sign-up writes both at once
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_user_auth_password SET create_time = $2 WHERE user_id = $1`,
				userId,
				now.Add(-100*day),
			))
		})
		connect.AssertEqual(t, model.GetActiveTransferBalanceByteCount(ctx, networkId), model.ByteCount(0))

		terms, err := controller.X402TermsFor(fetchX402Resource, "data_256gib", "")
		connect.AssertEqual(t, err, nil)
		payer, err := crypto.GenerateKey()
		connect.AssertEqual(t, err, nil)
		payment := fetchX402TestSign(t, payer, terms.V2, terms.V2.Accepts[0])
		fetch := func(meta mcpsdk.Meta) *mcpsdk.CallToolResult {
			t.Helper()
			result, err := clientSession.CallTool(ctx, &mcpsdk.CallToolParams{
				Name: "fetch",
				// refused by the location, once the plan and the data allow it
				Arguments: map[string]any{"url": "https://target.example/", "location": "no such place"},
				Meta:      meta,
			})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.IsError, true)
			return result
		}
		requireRefused := func(name string, meta mcpsdk.Meta) {
			t.Helper()
			result := fetch(meta)
			if terms, _ := fetchX402TestPaymentRequired(t, result); terms != nil {
				t.Fatalf("%s: a payment was asked for: %s", name, resultText(result))
			}
			out := &FetchResult{}
			connect.AssertEqual(t, unmarshalStructured(t, result, out), nil)
			if out.Reason != model.ReasonProxyProRequired {
				t.Fatalf("%s: refused with %q: %s", name, out.Reason, resultText(result))
			}
			connect.AssertEqual(t, strings.HasPrefix(resultText(result), model.HostedProxyAgentMessage), true)
			requireNoUrProOffer(t, name, resultText(result))
			if _, settled := result.Meta[x402MetaPaymentResponse]; settled {
				t.Fatalf("%s: the refusal carries a settlement", name)
			}
			verifies, settles, _, _ := facilitator.counts()
			if verifies != 0 || settles != 0 {
				t.Fatalf("%s: %d verifies and %d settles, want none", name, verifies, settles)
			}
			listed, err := model.GetNetworkProxies(modelSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, len(listed.Clients), 0)
		}

		fetchRefusals := hostedProxyTestRefusals(t, "fetch")
		createRefusals := hostedProxyTestRefusals(t, "create")
		func() {
			defer model.Testing_SetCommunityHostedProxiesLaunchTime(now.Add(-31 * day))()
			requireRefused("out of data", nil)
			requireRefused("out of data, with a payment", mcpsdk.Meta{x402MetaPayment: payment})
			connect.AssertEqual(t, model.GetActiveTransferBalanceByteCount(ctx, networkId), model.ByteCount(0))

			// proxy_create takes no payment, and is refused the same
			result := callStructured(t, clientSession, "proxy_create", map[string]any{}, nil)
			connect.AssertEqual(t, result.IsError, true)
			refusal := &ProxyCreateRefusal{}
			refusalJson, err := json.Marshal(result.StructuredContent)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, json.Unmarshal(refusalJson, refusal), nil)
			connect.AssertEqual(t, refusal.Reason, model.ReasonProxyProRequired)
		}()
		// a refused page load is a fetch; proxy_create is auth-client's create
		connect.AssertEqual(t, hostedProxyTestRefusals(t, "fetch")-fetchRefusals, float64(2))
		connect.AssertEqual(t, hostedProxyTestRefusals(t, "create")-createRefusals, float64(1))

		// the same network and payment a day after the launch
		func() {
			defer model.Testing_SetCommunityHostedProxiesLaunchTime(now.Add(-day))()
			quoted, _ := fetchX402TestPaymentRequired(t, fetch(nil))
			connect.AssertEqual(t, quoted != nil, true)
			paid := fetch(mcpsdk.Meta{x402MetaPayment: payment})
			_, settled := paid.Meta[x402MetaPaymentResponse]
			connect.AssertEqual(t, settled, true)
			_, settles, _, _ := facilitator.counts()
			connect.AssertEqual(t, settles, 1)
			connect.AssertEqual(t, 0 < model.GetActiveTransferBalanceByteCount(ctx, networkId), true)

			// a proxy created now says when it stops
			created := &ProxyCreateResult{}
			if result := callStructured(t, clientSession, "proxy_create", map[string]any{}, created); result.IsError {
				t.Fatalf("proxy_create in the 30 days: %s", resultText(result))
			}
			connect.AssertEqual(t, strings.Contains(created.NextStep, now.Add(29*day).Format("2006-01-02 15:04 UTC")), true)
		}()

		// data does not help either: with a pack held, the page is refused
		// for the plan
		defer model.Testing_SetCommunityHostedProxiesLaunchTime(now.Add(-31 * day))()
		result := fetch(nil)
		out := &FetchResult{}
		connect.AssertEqual(t, unmarshalStructured(t, result, out), nil)
		connect.AssertEqual(t, out.Reason, model.ReasonProxyProRequired)
	})
}
