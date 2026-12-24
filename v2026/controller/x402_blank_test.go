package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// pushBlankX402Config stands in for a vault/<env>/x402.yml that someone flipped to
// enabled: true before filling in the keys -- the exact half-configured state the stub
// warns about.
func pushBlankX402Config() func() {
	return server.Vault.PushSimpleResource("x402.yml", []byte(`
enabled: true

facilitator:
  url: ""
  api_key_id: ""
  api_key_secret: ""

pay_to: {}

networks:
  - base

asset: usdc

skus:
  pro_1month: {}
  data_1tib: {}
  data_10tib: {}

max_payment_usd: 100.00

receipt:
  enabled: true
`))
}

// TestX402BlankConfigNoops proves that a half-filled x402.yml -- `enabled: true` but a
// blank facilitator and a blank pay_to, which is exactly the state of the checked-in stub
// with someone having flipped the switch early -- does not crash and does not take money.
// It noops.
//
// Being HALF configured is the dangerous state, worse than being off: a blank pay_to would
// quote payment terms that settle NOWHERE (the agent's money leaves and lands nothing),
// and a blank facilitator would mean we never actually verify or settle what we accept.
//
// This drives the real HTTP handlers, not the config struct, because "the handler is
// behind a gate" is a claim about the wiring and the wiring is what can rot.
func TestX402BlankConfigNoops(t *testing.T) {
	// Stand in for vault/<env>/x402.yml. This must happen before anything reads the
	// config -- x402Config is a sync.OnceValue, so the first read wins for the process.
	pop := pushBlankX402Config()
	defer pop()

	c := X402()

	// the loader must have refused to enable a half-configured x402, and said so
	connect.AssertEqual(t, false, c.Enabled)
	connect.AssertEqual(t, false, X402Enabled())
	connect.AssertEqual(t, "", c.Facilitator.Url)
	connect.AssertEqual(t, 0, len(c.PayTo))

	ctx := context.Background()

	// 1. GET /x402/skus -> 404. Nothing is advertised.
	rec := httptest.NewRecorder()
	X402SkusHandler(rec, httptest.NewRequest("GET", "/x402/skus", nil))
	connect.AssertEqual(t, http.StatusNotFound, rec.Code)

	// 2. POST /x402/purchase -> 404. No terms quoted, so no agent ever pays.
	rec = httptest.NewRecorder()
	X402PurchaseHandler(rec, httptest.NewRequest(
		"POST", "/x402/purchase", strings.NewReader(`{"sku_id":"pro_1month"}`),
	))
	connect.AssertEqual(t, http.StatusNotFound, rec.Code)

	// 3. the inline-upgrade settle path declines to handle the request at all
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/network/auth-client", strings.NewReader(`{}`))
	req.Header.Set(X402V1PaymentHeader, "a-signed-payment")
	connect.AssertEqual(t, false, X402SettleInlineUpgrade(rec, req))

	// 4. no terms are quoted for anything
	_, err := X402PaymentRequiredFor("/network/auth-client", X402SkuProMonth, "limit")
	connect.AssertNotEqual(t, nil, err)

	// 5. THE MONEY PATH. Even called directly -- bypassing every gate above -- verify and
	//    settle refuse before any http leaves the process. A blank facilitator url would
	//    otherwise send the request to a relative "/settle" and return a confusing
	//    "unsupported protocol scheme", which is a terrible way to find out that a payment
	//    was accepted but never actually settled.
	_, err = X402Verify(ctx, "a-signed-payment", X402Accept{})
	connect.AssertNotEqual(t, nil, err)
	connect.AssertEqual(t, true, strings.Contains(err.Error(), "facilitator is not configured"))

	_, err = X402Settle(ctx, "a-signed-payment", X402Accept{})
	connect.AssertNotEqual(t, nil, err)
	connect.AssertEqual(t, true, strings.Contains(err.Error(), "facilitator is not configured"))
}

// TestX402ConfigUsable is the deterministic half of the above.
//
// TestX402BlankConfigNoops drives the real handlers, but it can only observe x402 in
// whatever state the process loaded it (x402Config is a sync.OnceValue, so the first read
// wins and a test cannot count on being first). This one takes the decision function
// directly and pins it against every half-configured shape, with no ordering to depend on.
//
// The rule: a MISSING piece means off. Not "off for the missing part" -- off entirely.
// Half configured is worse than off, because it looks live.
func TestX402ConfigUsable(t *testing.T) {
	facilitator := x402TestFacilitator(t)
	full := func() *X402Config {
		return &X402Config{
			Enabled:     true,
			Facilitator: facilitator,
			PayTo:       map[string]string{"base": x402CdpTestPayToBase},
			Networks:    []string{"base"},
			Asset:       "usdc",
		}
	}

	// the fully-filled config is the only one that may take money
	connect.AssertEqual(t, true, x402ConfigUsable(full()))

	// ...and every way of being half-filled turns it off
	for name, breakIt := range map[string]func(*X402Config){
		"blank facilitator url":        func(c *X402Config) { c.Facilitator.Url = "" },
		"blank facilitator api key id": func(c *X402Config) { c.Facilitator.ApiKeyId = "" },
		"blank facilitator api secret": func(c *X402Config) { c.Facilitator.ApiKeySecret = "" },
		"blank pay_to":                 func(c *X402Config) { c.PayTo = nil },
		"pay_to missing this network": func(c *X402Config) {
			c.PayTo = map[string]string{"solana": x402CdpTestPayToSolana}
		},
		"a second network with no pay_to": func(c *X402Config) {
			c.Networks = []string{"base", "solana"}
		},
		"no networks":         func(c *X402Config) { c.Networks = nil },
		"the checked-in stub": func(c *X402Config) { *c = X402Config{Enabled: true} },
	} {
		c := full()
		breakIt(c)
		if x402ConfigUsable(c) {
			t.Errorf("x402 must be off with %s -- half configured takes money and delivers nothing", name)
		}
	}

	// not enabled is not usable, however complete the rest of it is
	c := full()
	c.Enabled = false
	connect.AssertEqual(t, false, x402ConfigUsable(c))
}

// TestX402SkuCatalogRefusesFreeProducts pins the rule that nothing is ever offered for
// $0.00. The prices all come from pro.yml; if pro.yml is missing, every price is zero, and
// a sku quoted at zero would settle against a payment of nothing -- an agent would get a
// Pro month, or 10 TiB, for free. An unpriced sku is simply not for sale.
func TestX402SkuCatalogRefusesFreeProducts(t *testing.T) {
	// a config that offers everything, with no price backing any of it
	c := &X402Config{
		Enabled:  true,
		Networks: []string{"base"},
		Skus: map[string]x402SkuConfig{
			X402SkuProMonth:  {},
			X402SkuData1Tib:  {},
			X402SkuData10Tib: {},
		},
	}

	for _, sku := range x402SkusForConfig(c) {
		// whatever survives into the catalog must carry a real price and real goods
		connect.AssertEqual(t, true, 0 < sku.PriceUsd)
		connect.AssertEqual(t, true, 0 < sku.ByteCount)
	}

	// nor is a payment for an earlier version's quote taken with no price behind it
	defer model.Testing_SetSkuPrices(0, 0, nil)()
	connect.AssertEqual(t, true, x402QuotedProMonthSku(c, x402ProMonthQuotesEndTime.Add(-time.Second)) == nil)
}
