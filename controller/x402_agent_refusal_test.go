package controller

// What an agent is told where a plan is what is missing, and payments for a Pro
// month an earlier version quoted (x402_agent_refusal.go). A purchase asks the
// database whether its network is a Team; the rest needs none.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The tests of an earlier quote pass on any date, past the real last quote too.
// Those of the end itself set it, or read it.
func init() {
	x402ProMonthQuotesEndTime = server.NowUtc().Add(24 * time.Hour)
}

// auth-client's refusal for each kind of caller: a person's text stays as it
// was, and an agent's names what x402 sells and who can add a plan.
func TestAnswerAgentRefusalTellsAnAgentWhatItCanBuy(t *testing.T) {
	t.Setenv("WARP_DOMAIN", "x402.example")
	x402ErrorTextConfig(t, "https://facilitator.x402.example")
	t.Cleanup(model.Testing_SetTeamX402Prices(&model.TeamX402Prices{}))
	agentNetworkId := server.NewId()
	defer model.Testing_SetIsAgentSession(func(clientSession *session.ClientSession) bool {
		return clientSession.ByJwt.NetworkId == agentNetworkId
	})()
	caller := func(networkId server.Id) *session.ClientSession {
		return &session.ClientSession{Ctx: t.Context(), ByJwt: session.NewByJwt(networkId, server.NewId(), "network", false, false)}
	}
	answer := func(header map[string]string, clientSession *session.ClientSession) string {
		result := x402FreeProxyCapRefusal()
		AnswerAgentRefusal(newX402RefusalRequest(header).Header, clientSession, result)
		connect.AssertEqual(t, result.Error.UpgradeRequired, true)
		connect.AssertEqual(t, result.Error.ClientLimitExceeded, true)
		return result.Error.Message
	}
	person := caller(server.NewId())

	// a person's clients: the text they show, unchanged
	for _, unasked := range x402UnaskedCallers() {
		connect.AssertEqual(t, answer(unasked.header, person), x402FreeProxyCapRefusal().Error.Message)
	}

	// an agent, by its request or by its credential
	agents := map[string]string{
		"asks for terms":    answer(map[string]string{x402QuoteRequestHeader: "1"}, person),
		"an agent's caller": answer(nil, caller(agentNetworkId)),
		// paid, and refused all the same
		"a paid retry": answer(map[string]string{X402V1PaymentHeader: "a-signed-payment"}, person),
	}
	for name, message := range agents {
		requireNoProOffer(t, name, message)
		connect.AssertEqual(t, strings.Contains(message, "A person can add a plan at https://ur.io."), true)
		connect.AssertEqual(t, strings.Contains(message, "Over x402 an agent can buy data packs (GET /x402/skus), which don't change this limit."), true)
	}

	// once the Team month is sold, it is named
	x402SellTeamMonth(t)
	message := answer(nil, caller(agentNetworkId))
	requireNoProOffer(t, "with a Team month on sale", message)
	connect.AssertEqual(t, strings.HasSuffix(message, "POST /x402/purchase, sku_id "+model.TeamX402SkuMonth+"."), true)

	// with x402 off, nothing is said to be for sale
	SetX402Config(&X402Config{})
	message = answer(nil, caller(agentNetworkId))
	requireNoProOffer(t, "with x402 off", message)
	connect.AssertEqual(t, strings.Contains(message, "x402"), false)

	// a refusal no plan lifts is left as it is
	full := &model.AuthNetworkClientResult{Error: &model.AuthNetworkClientError{ClientLimitExceeded: true, Message: "Remove a proxy."}}
	AnswerAgentRefusal(http.Header{}, caller(agentNetworkId), full)
	connect.AssertEqual(t, full.Error.Message, "Remove a proxy.")
	AnswerAgentRefusal(http.Header{}, caller(agentNetworkId), nil)
}

func TestX402AgentSalesText(t *testing.T) {
	pro := &X402Sku{Kind: X402SkuKindPro}
	data := &X402Sku{Kind: X402SkuKindData}
	team := &X402Sku{Kind: X402SkuKindTeam}
	credit := &X402Sku{Kind: X402SkuKindComputeCredit}
	connect.AssertEqual(t, x402AgentSalesText(nil), "")
	connect.AssertEqual(t, x402AgentSalesText([]*X402Sku{pro}), "")
	connect.AssertEqual(t, x402AgentSalesText([]*X402Sku{data, data}), "data packs")
	connect.AssertEqual(t, x402AgentSalesText([]*X402Sku{credit, data}), "data packs and compute credit")
	connect.AssertEqual(t, x402AgentSalesText([]*X402Sku{data, credit, team}), "a Team month, data packs and compute credit")
}

// The Pro month is taken only for a payment, only until the last quote of it
// has run out, and only where x402.yml still lists it.
func TestX402PaymentSkuTakesAProMonthOnlyForAnEarlierQuote(t *testing.T) {
	x402ErrorTextConfig(t, "https://facilitator.x402.example")
	before, after := x402ProMonthQuotesEndTime.Add(-time.Second), x402ProMonthQuotesEndTime

	sku := x402PaymentSkuById(X402SkuProMonth, before)
	connect.AssertEqual(t, sku.Pro, true)
	connect.AssertEqual(t, sku.Amount, "5000000")
	connect.AssertEqual(t, sku.ByteCount, 600*model.Gib)
	connect.AssertEqual(t, x402PaymentSkuById(X402SkuProMonth, after) == nil, true)
	// the catalog's skus have no end
	connect.AssertEqual(t, x402PaymentSkuById(X402SkuData1Tib, after).SkuId, X402SkuData1Tib)
	connect.AssertEqual(t, X402SkuById(X402SkuProMonth) == nil, true)

	delete(X402().Skus, X402SkuProMonth)
	connect.AssertEqual(t, x402PaymentSkuById(X402SkuProMonth, before) == nil, true)
}

// Runs body against a database, once: the setup outside it counts what the
// facilitator was asked.
func x402AgentRefusalTestDb(t *testing.T, body func()) {
	t.Helper()
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(testing.TB) { body() })
}

// The skus auth-client takes a payment for: the Team month it quotes, and the
// Pro month earlier versions quoted.
var x402InlineTestSkuIds = []string{model.TeamX402SkuMonth, X402SkuProMonth}

// A v1 payment names only its network, so its price says which quote it is
// for. The earlier Pro month's was held to the Team month's price once a Team
// month was sold beside it, and refused.
func TestX402PurchaseMatchingBuysWhatAV1PaymentSigned(t *testing.T) {
	setup := newX402V2TestSetup(t, "base")
	x402SellTeamMonth(t)
	// an agent-only account buys a Team month here, a person's network makes itself a Team first
	t.Cleanup(model.Testing_SetTeamX402AgentOnly(func(ctx context.Context, tx server.PgTx, networkId server.Id) bool { return true }))
	x402AgentRefusalTestDb(t, func() {
		for i, test := range []struct {
			amount string
			skuId  string
		}{
			{"5000000", X402SkuProMonth},
			{"10000000", model.TeamX402SkuMonth},
		} {
			transaction := "0x" + strings.Repeat([]string{"a7", "b8"}[i], 32)
			setup.facilitator.set(func(f *x402CdpTestFacilitator) {
				f.settleStatus, f.settleBody = http.StatusOK, `{"success":true,"transaction":"`+transaction+`","network":"base"}`
			})
			payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, test.amount)
			networkId := server.NewId()
			model.Testing_CreateNetwork(t.Context(), networkId, "x402matching"+test.amount, server.NewId())
			result, err := X402PurchaseMatching(t.Context(), networkId, payment, &X402PurchaseArgs{}, x402InlineTestSkuIds, x402AuthClientResource)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.SkuId, test.skuId)
			connect.AssertEqual(t, setup.grants.granted[transaction].SkuId, test.skuId)
		}
	})
	// one verify a purchase: the price was read, not tried
	connect.AssertEqual(t, len(setup.facilitator.receivedOn("/verify")), 2)
}

// A v1 payment whose amount can't be read, as a Solana transaction's, is for
// the sku the facilitator verifies it for. Trying moves nothing.
func TestX402PurchaseMatchingAsksTheFacilitatorWhatAnUnreadablePaymentBuys(t *testing.T) {
	_, grants := installX402SettledNotGrantedFakes(t)
	transaction := "0x" + strings.Repeat("d6", 32)
	verified, settled := []string{}, []string{}
	facilitator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := struct {
			PaymentRequirements struct {
				MaxAmountRequired string `json:"maxAmountRequired"`
			} `json:"paymentRequirements"`
		}{}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("%s: %s", r.URL.Path, err)
		}
		amount := request.PaymentRequirements.MaxAmountRequired
		switch {
		case r.URL.Path == "/settle":
			settled = append(settled, amount)
			w.Write([]byte(`{"success":true,"transaction":"` + transaction + `","network":"base"}`))
		case amount == "5000000":
			verified = append(verified, amount)
			w.Write([]byte(`{"isValid":true}`))
		default:
			verified = append(verified, amount)
			w.Write([]byte(`{"isValid":false,"invalidReason":"amount_mismatch"}`))
		}
	}))
	defer facilitator.Close()
	x402ErrorTextConfig(t, facilitator.URL)
	x402SellTeamMonth(t)

	payment, _ := x402CdpTestPayment(t, map[string]any{
		"x402Version": 1,
		"scheme":      "exact",
		"network":     "base",
		"payload":     map[string]any{"transaction": "synthetic"},
	})
	x402AgentRefusalTestDb(t, func() {
		result, err := X402PurchaseMatching(t.Context(), server.NewId(), payment, &X402PurchaseArgs{}, x402InlineTestSkuIds, x402AuthClientResource)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.SkuId, X402SkuProMonth)
	})
	connect.AssertEqual(t, grants.granted[transaction].SkuId, X402SkuProMonth)
	// the Team month's price first, then the Pro month's, and its purchase's own
	connect.AssertEqual(t, verified, []string{"10000000", "5000000", "5000000"})
	connect.AssertEqual(t, settled, []string{"5000000"})
}

// A payment for the Pro month an earlier version quoted is settled and granted
// in full, by either protocol version, with a Team month on sale or without.
func TestAnEarlierProMonthQuoteIsStillCredited(t *testing.T) {
	setup := newX402V2TestSetup(t, "base")
	c := setup.config
	// the terms as the earlier version quoted them
	quote, err := x402TermsForSku(c, x402AuthClientResource, x402QuotedProMonthSku(c, server.NowUtc()), "payment required")
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, quote.V1.Accepts[0].MaxAmountRequired, "5000000")
	paymentV1, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, quote.V1.Accepts[0].MaxAmountRequired)
	paymentV2 := x402V2RouteTestPayment(t, quote.V2.Accepts[0], quote.V2.Resource)

	settled := 0
	buy := func(name string, purchase func(payment string) (*X402PurchaseResult, error)) {
		for _, payment := range []string{paymentV1, paymentV2} {
			settled += 1
			transaction := "0x" + strings.Repeat(string("0123456789abcdef"[settled])+"c", 32)
			setup.facilitator.set(func(f *x402CdpTestFacilitator) {
				f.settleStatus, f.settleBody = http.StatusOK, `{"success":true,"transaction":"`+transaction+`","network":"base"}`
			})
			result, err := purchase(payment)
			if err != nil {
				t.Fatalf("%s: a payment for an earlier quote was refused: %v", name, err)
			}
			connect.AssertEqual(t, result.SkuId, X402SkuProMonth)
			connect.AssertEqual(t, result.Pro, true)
			granted := setup.grants.granted[transaction]
			connect.AssertEqual(t, granted.Pro, true)
			connect.AssertEqual(t, granted.ByteCount, 600*model.Gib)
			connect.AssertEqual(t, granted.PriceUsd, 5.0)
		}
	}
	inline := func(payment string) (*X402PurchaseResult, error) {
		return X402PurchaseMatching(t.Context(), server.NewId(), payment, &X402PurchaseArgs{}, x402InlineTestSkuIds, x402AuthClientResource)
	}
	x402AgentRefusalTestDb(t, func() {
		buy("auth-client", inline)
		buy("purchase", func(payment string) (*X402PurchaseResult, error) {
			return X402Purchase(t.Context(), server.NewId(), payment, &X402PurchaseArgs{SkuId: X402SkuProMonth}, x402PurchaseResource)
		})
		x402SellTeamMonth(t)
		buy("auth-client with a Team month on sale", inline)
	})
}

// A payment for the Pro month that is refused is quoted nothing it may not
// buy: the Pro month never again.
func TestARefusedProMonthPaymentIsNotQuotedAgain(t *testing.T) {
	setup := newX402V2TestSetup(t, "base")
	paymentV1, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, "5000000")
	purchase := func() *httptest.ResponseRecorder {
		_, err := X402Purchase(t.Context(), server.NewId(), paymentV1, &X402PurchaseArgs{SkuId: X402SkuProMonth}, x402PurchaseResource)
		connect.AssertEqual(t, err != nil, true)
		w := httptest.NewRecorder()
		writeX402PurchaseError(w, err)
		requireNoProOffer(t, "a refused payment", x402OfferText(t, w))
		connect.AssertEqual(t, strings.Contains(w.Body.String(), "maxAmountRequired"), false)
		return w
	}

	x402AgentRefusalTestDb(t, func() {
		// refused by the facilitator
		setup.answer("/verify", "verify_insufficient_funds")
		w := purchase()
		connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)
		connect.AssertEqual(t, strings.Contains(w.Body.String(), "insufficient_funds"), true)
		connect.AssertEqual(t, len(setup.facilitator.receivedOn("/settle")), 0)

		// verified, and its settlement refused: the answer still says what became
		// of it
		setup.answer("/verify", "verify_valid")
		setup.facilitator.set(func(f *x402CdpTestFacilitator) {
			f.settleStatus, f.settleBody = http.StatusOK, `{"success":false,"errorReason":"insufficient_funds","transaction":"","network":"base"}`
		})
		w = purchase()
		connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)
		connect.AssertNotEqual(t, w.Header().Get(X402V1PaymentResponseHeader), "")
	})
	connect.AssertEqual(t, setup.grants.calls, 0)
}

// Past the last quote, the payment takes no money: it is refused before
// anything is verified, and the refusal says so.
func TestAProMonthPaymentPastTheLastQuoteTakesNoMoney(t *testing.T) {
	setup := newX402V2TestSetup(t, "base")
	previousEndTime := x402ProMonthQuotesEndTime
	x402ProMonthQuotesEndTime = server.NowUtc()
	defer func() { x402ProMonthQuotesEndTime = previousEndTime }()
	payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, "5000000")

	_, purchaseErr := X402Purchase(t.Context(), server.NewId(), payment, &X402PurchaseArgs{SkuId: X402SkuProMonth}, x402PurchaseResource)
	_, inlineErr := X402PurchaseMatching(t.Context(), server.NewId(), payment, &X402PurchaseArgs{}, []string{X402SkuProMonth}, x402AuthClientResource)
	for _, err := range []error{purchaseErr, inlineErr} {
		connect.AssertEqual(t, err != nil, true)
		w := httptest.NewRecorder()
		writeX402PurchaseError(w, err)
		connect.AssertEqual(t, w.Code, http.StatusBadRequest)
		connect.AssertEqual(t, strings.Contains(strings.ToLower(w.Body.String()), "nothing was charged"), true)
		requireNoProOffer(t, "a late payment", w.Body.String())
	}
	connect.AssertEqual(t, len(setup.facilitator.receivedOn("/verify")), 0)
	connect.AssertEqual(t, len(setup.facilitator.receivedOn("/settle")), 0)
	connect.AssertEqual(t, setup.grants.calls, 0)
}

// The purchase that settled and was not granted is granted from its record,
// whatever the catalog sells by then and whenever it is read.
func TestARecordedProMonthIsGrantedPastTheLastQuote(t *testing.T) {
	_, grants := installX402SettledNotGrantedFakes(t)
	x402ErrorTextConfig(t, "https://facilitator.x402.example")
	settle := &X402SettleResponse{Success: true, Transaction: "0x" + strings.Repeat("e4", 32), Network: "base"}
	sku := x402QuotedProMonthSku(X402(), server.NowUtc())
	// as the record's json reads back
	encoded, err := json.Marshal(x402SettledNotGrantedDetails(sku, settle, errors.New("the grant failed")))
	connect.AssertEqual(t, err, nil)
	details := map[string]any{}
	connect.AssertEqual(t, json.Unmarshal(encoded, &details), nil)

	previousEndTime := x402ProMonthQuotesEndTime
	x402ProMonthQuotesEndTime = server.NowUtc()
	defer func() { x402ProMonthQuotesEndTime = previousEndTime }()
	delete(X402().Skus, X402SkuProMonth)

	recorded, _, err := x402SkuFromSettledNotGrantedDetails(details)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, recorded.Pro, true)
	connect.AssertEqual(t, recorded.ByteCount, sku.ByteCount)
	connect.AssertEqual(t, recorded.PriceUsd, sku.PriceUsd)
	connect.AssertEqual(t, x402GrantProMonthFunc(nil, t.Context(), server.NewId(), recorded, 0, settle, nil), nil)
	connect.AssertEqual(t, grants.granted[settle.Transaction].Pro, true)
}

// Every route that sells to a caller with no account, with a Team month on sale
// and without: what it offers, and what it answers a request for the Pro month.
func TestNoX402RouteOffersACallerWithNoAccountUrPro(t *testing.T) {
	for _, teamSold := range []bool{false, true} {
		t.Setenv("WARP_DOMAIN", "x402.example")
		x402ErrorTextConfig(t, "https://facilitator.x402.example")
		t.Cleanup(model.Testing_SetTeamX402Prices(&model.TeamX402Prices{}))
		if teamSold {
			x402SellTeamMonth(t)
		}
		post := func(serve http.HandlerFunc, target string, body string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
			r.RemoteAddr = "192.0.2.72:4500"
			w := httptest.NewRecorder()
			serve(w, r)
			return w
		}

		// a probe with no body is quoted what is sold first
		w := post(X402PurchaseHandler, "/x402/purchase", "")
		connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)
		requireNoProOffer(t, "a probe", x402OfferText(t, w))
		connect.AssertEqual(t, x402AgentFirstSkuId(t.Context()) == model.TeamX402SkuMonth, teamSold)

		// asked for by its id
		w = post(X402PurchaseHandler, "/x402/purchase", `{"sku_id":"`+X402SkuProMonth+`"}`)
		connect.AssertEqual(t, w.Code, http.StatusBadRequest)
		requireNoProOffer(t, "a purchase", w.Body.String())
		connect.AssertEqual(t, strings.Contains(w.Body.String(), "A person can add a plan at https://ur.io."), true)
		connect.AssertEqual(t, strings.Contains(w.Body.String(), "a Team month"), teamSold)

		for path, serve := range map[string]http.HandlerFunc{
			"/x402/skus":        X402SkusHandler,
			"/.well-known/x402": X402WellKnownHandler,
		} {
			w := httptest.NewRecorder()
			serve(w, httptest.NewRequest(http.MethodGet, path, nil))
			connect.AssertEqual(t, w.Code, http.StatusOK)
			requireNoProOffer(t, path, w.Body.String())
			connect.AssertEqual(t, strings.Contains(w.Body.String(), model.TeamX402SkuMonth), teamSold)
		}

		// a paid sign-up
		_, err := prepareAgentPaidSignup(&model.NetworkCreateArgs{
			Agent:        true,
			AgentPayment: &model.NetworkCreateAgentPayment{SkuId: X402SkuProMonth, Payment: "x"},
		}, nil)
		connect.AssertEqual(t, err != nil && strings.HasPrefix(err.Error(), "400 "), true)
		requireNoProOffer(t, "a paid sign-up", err.Error())
	}
}
