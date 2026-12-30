package controller

// Agents don't buy UR Pro (owner 2026-12-18: "agents don't buy UR pro. They buy
// teams with x402").
//
// Root cause: the Pro month was in the x402 catalog wherever x402.yml listed
// it, and auth-client's 402 always quoted it. So where no Team month was sold,
// an agent that asked for terms at a plan's limit was quoted a Pro month at $5,
// and GET /x402/skus offered it to every agent. This file uses nothing the fix
// added, so its first test compiles, and fails, before it. No database.

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// Puts the Team month on sale in the x402 config in use, $10 for three seats.
func x402SellTeamMonth(t testing.TB) {
	t.Helper()
	x402AgentTestTeamPrices(t)
	X402().Skus[model.TeamX402SkuMonth] = x402SkuConfig{}
}

// What an answer offers: its body, and each x402 header decoded.
func x402OfferText(t testing.TB, w *httptest.ResponseRecorder) string {
	t.Helper()
	text := w.Body.String()
	for _, name := range []string{X402V2PaymentRequiredHeader} {
		if header := w.Header().Get(name); header != "" {
			decoded, err := base64.StdEncoding.DecodeString(header)
			if err != nil {
				t.Fatalf("%s is not base64: %q", name, header)
			}
			text += "\n" + string(decoded)
		}
	}
	return text
}

// UR Pro as an offer: by its name, "Pro" alone too, by its sku, or as a sku
// that grants it.
var x402ProOffer = regexp.MustCompile(`\bPro\b|` + X402SkuProMonth + `|"pro":true|"kind":"pro"`)

// Fails when text offers UR Pro.
func requireNoProOffer(t testing.TB, what string, text string) {
	t.Helper()
	if offer := x402ProOffer.FindString(text); offer != "" {
		t.Errorf("%s offers an agent UR Pro (%q): %s", what, offer, text)
	}
}

func TestAgentIsNeverQuotedAProMonth(t *testing.T) {
	t.Setenv("WARP_DOMAIN", "x402.example")
	// x402.yml lists the Pro month and a data pack, and no Team month is priced
	x402ErrorTextConfig(t, "https://facilitator.x402.example")
	t.Cleanup(model.Testing_SetTeamX402Prices(&model.TeamX402Prices{}))
	asks := map[string]string{"Content-Type": "application/json", x402QuoteRequestHeader: "1"}

	// refused at its plan's limit, and asking for terms: no terms, so the
	// handler answers the JSON refusal
	w := httptest.NewRecorder()
	if WriteX402UpgradeRequired(w, newX402RefusalRequest(asks), x402FreeProxyCapRefusal()) {
		t.Errorf("a refused agent was quoted %d with no Team month on sale: %s", w.Code, x402OfferText(t, w))
	}
	// the catalog, and the terms of the sku by its id
	w = httptest.NewRecorder()
	X402SkusHandler(w, httptest.NewRequest(http.MethodGet, "/x402/skus", nil))
	connect.AssertEqual(t, w.Code, http.StatusOK)
	requireNoProOffer(t, "GET /x402/skus", x402OfferText(t, w))
	connect.AssertEqual(t, strings.Contains(w.Body.String(), X402SkuData1Tib), true)
	if terms, err := X402TermsFor(x402PurchaseResource, X402SkuProMonth, ""); err == nil {
		t.Errorf("the Pro month's terms are quoted: %+v", terms.V1)
	}

	// once the Team month is sold, it is what a refused agent is quoted
	x402SellTeamMonth(t)
	w = httptest.NewRecorder()
	connect.AssertEqual(t, WriteX402UpgradeRequired(w, newX402RefusalRequest(asks), x402FreeProxyCapRefusal()), true)
	connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)
	text := x402OfferText(t, w)
	requireNoProOffer(t, "auth-client's 402", text)
	connect.AssertEqual(t, strings.Contains(text, `"maxAmountRequired":"10000000"`), true)
}
