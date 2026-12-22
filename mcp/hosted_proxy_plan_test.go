package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
)

// The auth-client refusal of a hosted proxy that needs Pro (model
// hosted_proxy_plan.go).
func hostedProxyTestRefusal() *model.AuthNetworkClientError {
	return &model.AuthNetworkClientError{
		UpgradeRequired: true,
		Reason:          model.ReasonProxyProRequired,
		Message:         model.HostedProxyProRequiredMessage,
	}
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

// fetch and proxy_create say the same of a network whose hosted proxies need
// Pro: the refusal's words, which name Pro and the Embed plan, its reason, and
// how to get Pro. fetch quotes nothing for it, though the Team month is on sale
// and quoted at the proxy cap, since fetch takes no payment from such a network.
func TestHostedProxyThatNeedsProIsRefusedWithoutTerms(t *testing.T) {
	hostedProxyTestX402(t)
	atCap := newUpgradeRequired(&model.AuthNetworkClientError{UpgradeRequired: true, ClientLimitExceeded: true, Message: "at the cap"})
	if atCap.terms == nil || atCap.reason != "" {
		t.Fatalf("the proxy cap's refusal: %+v, want the Team month's terms", atCap)
	}
	upgrade := newUpgradeRequired(hostedProxyTestRefusal())
	if upgrade.terms != nil {
		t.Fatal("a hosted proxy that needs Pro was quoted")
	}

	nextStep := "A person on the account gets Pro at https://ur.io, then call again. Or buy a Pro month by x402 at POST /x402/purchase, sku_id pro_1month."
	result, out, err := fetchUpgradeResult(upgrade)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.IsError, true)
	connect.AssertEqual(t, out.Reason, "proxy_pro_required")
	connect.AssertEqual(t, out.NextStep, nextStep)
	connect.AssertEqual(t, out.X402Version, 0)
	connect.AssertEqual(t, resultText(result), model.HostedProxyProRequiredMessage+"\n"+nextStep)

	created := proxyCreateRefusedResult(hostedProxyTestRefusal(), false)
	connect.AssertEqual(t, created.IsError, true)
	connect.AssertEqual(t, resultText(created), model.HostedProxyProRequiredMessage+"\n"+nextStep)
	connect.AssertEqual(t, *created.StructuredContent.(*ProxyCreateRefusal), ProxyCreateRefusal{
		Reason:   "proxy_pro_required",
		Message:  model.HostedProxyProRequiredMessage,
		NextStep: nextStep,
	})

	// any other refusal of a create is its message alone, as before
	other := proxyCreateRefusedResult(&model.AuthNetworkClientError{UpgradeRequired: true, ClientLimitExceeded: true, Message: "at the cap"}, false)
	connect.AssertEqual(t, resultText(other), "at the cap")
	connect.AssertEqual(t, other.StructuredContent == nil, true)

	// x402 off: a person gets Pro, and no purchase is named
	controller.SetX402Config(nil)
	_, out, _ = fetchUpgradeResult(upgrade)
	connect.AssertEqual(t, out.NextStep, MsgProRequiredNextStep)
}

// A store's client is told the same with no payment in it.
func TestListingSafeClientIsToldAHostedProxyNeedsProInPlainWords(t *testing.T) {
	hostedProxyTestX402(t)
	fetched, out, err := listingSafeFetchShortResult(newUpgradeRequired(hostedProxyTestRefusal()))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, out.Reason, "proxy_pro_required")
	connect.AssertEqual(t, out.NextStep, MsgProRequiredNextStep)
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
		if !strings.Contains(resultText(result), "ur.io/embed") {
			t.Errorf("%s does not name the Embed plan: %s", name, resultText(result))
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
			connect.AssertEqual(t, strings.HasPrefix(resultText(result), model.HostedProxyProRequiredMessage), true)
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
