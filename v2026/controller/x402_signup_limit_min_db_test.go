package controller

// Minimum $3 to skip the per-source sign-up limit (owner 2026-12-20), through
// the two purchases that make a network: the paid agent sign-up
// (agent_signup.go) and an agent's purchase with no account
// (x402_agent_purchase.go). A sku under the minimum, the 256 GiB pack at
// $0.75, makes its network under the per-source limit as a free sign-up does;
// a sku of at least $3 skips it; a purchase signed in to a network is under no
// sign-up limit. Before, any paid sku skipped the limit, so $0.75 bought a
// network past it.
//
// Payments are local only: a test payer and a facilitator that moves nothing.
// Addresses are documentation ranges. Needs the test database
// (server.DefaultTestEnv).

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// The packs' atomic USDC amounts (dataPackTestSkus): 256 GiB at $0.75, 1 TiB
// at $3.
const (
	x402MinTestAmount256Gib = "750000"
	x402MinTestAmount1Tib   = "3000000"
)

// The x402 config of the agents' DB tests with the packs pro.yml sells: 1 TiB
// at $3, 10 TiB at $20, and 256 GiB at $0.75 over x402.
func x402MinTestConfig(tb testing.TB, facilitatorUrl string) {
	tb.Helper()
	x402AgentTestDbConfig(tb, facilitatorUrl)
	dataPackTestInstall(tb, dataPackTestSkus()...)
	tb.Cleanup(model.Testing_SetAgentSignupSettings(&model.AgentSignupSettings{PaidDailyMax: 10}))
}

// Spends clientAddress's per-source sign-up budget until it refuses, as free
// sign-ups from it would.
func x402MinTestExhaustSourceLimit(tb testing.TB, ctx context.Context, clientAddress string) {
	tb.Helper()
	for i := 0; i < 50; i += 1 {
		err := model.CheckNetworkCreateRateLimit(ctx, session.NewLocalClientSession(ctx, clientAddress, nil))
		if err == nil {
			continue
		}
		if !strings.HasPrefix(err.Error(), "429 ") {
			tb.Fatalf("the per-source limit answered %q", err)
		}
		return
	}
	tb.Fatalf("the per-source limit never refused %s", clientAddress)
}

// The agent networks made so far.
func x402MinTestAgentNetworkCount(ctx context.Context) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM network_agent`).Scan(&count))
	})
	return
}

// POST target from clientAddress, presenting payment, signed in with bearer
// when it is not "".
func x402MinTestPost(ctx context.Context, target string, body string, clientAddress string, payment string, bearer string) *httptest.ResponseRecorder {
	routes := router.NewRouter(ctx, []*router.Route{
		router.NewRoute("POST", "/x402/purchase", X402PurchaseHandler),
		router.NewRoute("POST", "/x402/agent/([^/]+)", X402AgentPurchaseHandler),
	})
	r := httptest.NewRequest(http.MethodPost, target, bytes.NewReader([]byte(body)))
	r.RemoteAddr = clientAddress
	r.Header.Set(X402V1PaymentHeader, payment)
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	routes.ServeHTTP(w, r)
	return w
}

// An agent's purchase with no account of the $0.75 pack, from a source past
// its sign-up limit, is refused 429 as a free sign-up from it is: no network
// is made and the payment does not settle. Before, every paid sku skipped the
// limit, and $0.75 made a network past it.
func TestX402PurchaseWithoutAnAccountUnderTheMinimumIsUnderThePerSourceLimit(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402OrderTestFacilitator(tb)
		x402MinTestConfig(tb, facilitator.url)
		facilitator.settled("0x" + strings.Repeat("5b", 32))
		clientAddress := "198.51.100.81:4500"
		x402MinTestExhaustSourceLimit(tb, ctx, clientAddress)

		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, x402MinTestAmount256Gib)
		w := x402MinTestPost(ctx, "/x402/agent/"+X402SkuData256Gib, "", clientAddress, payment, "")
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf(
				"the $0.75 purchase without an account from a source past its sign-up limit was answered %d (networks made %d, settles %d): %q",
				w.Code, x402MinTestAgentNetworkCount(ctx), facilitator.settleCalls.Load(), w.Body.String(),
			)
		}
		answer := map[string]any{}
		connect.AssertEqual(t, json.Unmarshal(w.Body.Bytes(), &answer), nil)
		connect.AssertEqual(t, answer["reason"], "source_limit")
		connect.AssertNotEqual(t, w.Header().Get("Retry-After"), "")
		connect.AssertEqual(t, x402MinTestAgentNetworkCount(ctx), 0)
		connect.AssertEqual(t, facilitator.settleCalls.Load(), int64(0))

		// the same at /x402/purchase
		w = x402MinTestPost(ctx, "/x402/purchase", `{"sku_id":"`+X402SkuData256Gib+`"}`, clientAddress, payment, "")
		connect.AssertEqual(t, w.Code, http.StatusTooManyRequests)
		connect.AssertEqual(t, x402MinTestAgentNetworkCount(ctx), 0)
		connect.AssertEqual(t, facilitator.settleCalls.Load(), int64(0))
	})
}

// An agent's purchase with no account of the $0.75 pack, from a source with
// room under its sign-up limit, makes its network, as a free sign-up from it
// would.
func TestX402PurchaseWithoutAnAccountUnderTheMinimumIsAdmittedUnderThePerSourceLimit(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402OrderTestFacilitator(tb)
		x402MinTestConfig(tb, facilitator.url)
		transaction := "0x" + strings.Repeat("6c", 32)
		facilitator.settled(transaction)

		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, x402MinTestAmount256Gib)
		w := x402MinTestPost(ctx, "/x402/agent/"+X402SkuData256Gib, "", "203.0.113.82:4500", payment, "")
		if w.Code != http.StatusOK {
			t.Fatalf("the $0.75 purchase without an account from a fresh source was answered %d %q", w.Code, w.Body.String())
		}
		answer := &X402AgentPurchaseResult{}
		connect.AssertEqual(t, json.Unmarshal(w.Body.Bytes(), answer), nil)
		connect.AssertEqual(t, answer.Granted, true)
		connect.AssertEqual(t, answer.Transaction, transaction)
		connect.AssertEqual(t, answer.CreatedNetwork.AgentOnly, true)
		connect.AssertEqual(t, x402MinTestAgentNetworkCount(ctx), 1)
		connect.AssertEqual(t, facilitator.settleCalls.Load(), int64(1))
	})
}

// An agent's purchase with no account of a sku at the minimum, the 1 TiB pack
// at $3, skips the per-source limit (Q-AG-3): from a source past it, the
// network is made and the pack granted.
func TestX402PurchaseWithoutAnAccountAtTheMinimumSkipsThePerSourceLimit(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402OrderTestFacilitator(tb)
		x402MinTestConfig(tb, facilitator.url)
		transaction := "0x" + strings.Repeat("7d", 32)
		facilitator.settled(transaction)
		clientAddress := "198.51.100.83:4500"
		x402MinTestExhaustSourceLimit(tb, ctx, clientAddress)

		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, x402MinTestAmount1Tib)
		w := x402MinTestPost(ctx, "/x402/agent/"+X402SkuData1Tib, "", clientAddress, payment, "")
		if w.Code != http.StatusOK {
			t.Fatalf("the $3 purchase without an account from a source past its sign-up limit was answered %d %q", w.Code, w.Body.String())
		}
		answer := &X402AgentPurchaseResult{}
		connect.AssertEqual(t, json.Unmarshal(w.Body.Bytes(), answer), nil)
		connect.AssertEqual(t, answer.Granted, true)
		connect.AssertEqual(t, answer.Transaction, transaction)
		connect.AssertEqual(t, answer.SkuId, X402SkuData1Tib)
		connect.AssertEqual(t, x402MinTestAgentNetworkCount(ctx), 1)
		connect.AssertEqual(t, facilitator.settleCalls.Load(), int64(1))
	})
}

// A paid agent sign-up for the $0.75 pack, from a source past its sign-up
// limit, is refused 429 as a free sign-up from it is: no network is made and
// the payment, verified only, does not settle. Before, every paid sku skipped
// the limit, and $0.75 made a network past it.
func TestAgentPaidSignupUnderTheMinimumIsUnderThePerSourceLimit(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402OrderTestFacilitator(tb)
		x402MinTestConfig(tb, facilitator.url)
		facilitator.settled("0x" + strings.Repeat("8e", 32))
		clientAddress := "198.51.100.84:4500"
		x402MinTestExhaustSourceLimit(tb, ctx, clientAddress)

		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, x402MinTestAmount256Gib)
		result, err := NetworkCreate(
			model.NetworkCreateArgs{
				Terms:        true,
				Agent:        true,
				AgentPayment: &model.NetworkCreateAgentPayment{SkuId: X402SkuData256Gib, Payment: payment},
			},
			session.NewLocalClientSession(ctx, clientAddress, nil),
		)
		if err == nil {
			made := result != nil && result.Network != nil
			t.Fatalf(
				"the $0.75 paid sign-up from a source past its sign-up limit was admitted (network made %v, settles %d)",
				made, facilitator.settleCalls.Load(),
			)
		}
		connect.AssertEqual(t, strings.HasPrefix(err.Error(), "429 "), true)
		connect.AssertEqual(t, x402MinTestAgentNetworkCount(ctx), 0)
		connect.AssertEqual(t, facilitator.settleCalls.Load(), int64(0))
	})
}

// A paid agent sign-up for a sku at the minimum, the 1 TiB pack at $3, skips
// the per-source limit (Q-AG-3): from a source past it, the network is made
// and the pack granted.
func TestAgentPaidSignupAtTheMinimumSkipsThePerSourceLimit(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402OrderTestFacilitator(tb)
		x402MinTestConfig(tb, facilitator.url)
		transaction := "0x" + strings.Repeat("9f", 32)
		facilitator.settled(transaction)
		clientAddress := "198.51.100.85:4500"
		x402MinTestExhaustSourceLimit(tb, ctx, clientAddress)

		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, x402MinTestAmount1Tib)
		result, err := NetworkCreate(
			model.NetworkCreateArgs{
				Terms:        true,
				Agent:        true,
				AgentPayment: &model.NetworkCreateAgentPayment{SkuId: X402SkuData1Tib, Payment: payment},
			},
			session.NewLocalClientSession(ctx, clientAddress, nil),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.AgentPurchase.Granted, true)
		connect.AssertEqual(t, result.AgentPurchase.Transaction, transaction)
		agent := model.GetNetworkAgent(ctx, result.Network.NetworkId)
		connect.AssertEqual(t, agent.PaidSignup, true)
		connect.AssertEqual(t, x402MinTestAgentNetworkCount(ctx), 1)
		connect.AssertEqual(t, facilitator.settleCalls.Load(), int64(1))
	})
}

// A purchase of the $0.75 pack signed in to a network makes no network, so no
// sign-up limit holds it: from a source past its sign-up limit, at both
// purchase routes, the pack is granted to the network.
func TestX402PurchaseSignedInUnderTheMinimumIsUnderNoSignupLimit(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402OrderTestFacilitator(tb)
		x402MinTestConfig(tb, facilitator.url)
		clientAddress := "198.51.100.86:4500"
		x402MinTestExhaustSourceLimit(tb, ctx, clientAddress)

		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "x402minsignedin", userId)
		bearer := session.NewByJwt(networkId, userId, "x402minsignedin", false, false).Testing_Sign()

		agentTransaction := "0x" + strings.Repeat("a2", 32)
		facilitator.settled(agentTransaction)
		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, x402MinTestAmount256Gib)
		w := x402MinTestPost(ctx, "/x402/agent/"+X402SkuData256Gib, "", clientAddress, payment, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("the signed-in $0.75 purchase at /x402/agent was answered %d %q", w.Code, w.Body.String())
		}
		connect.AssertEqual(t, x402AgentTestPurchaseCount(t, ctx, agentTransaction), 1)

		purchaseTransaction := "0x" + strings.Repeat("b3", 32)
		facilitator.settled(purchaseTransaction)
		payment, _ = x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, x402MinTestAmount256Gib)
		w = x402MinTestPost(ctx, "/x402/purchase", `{"sku_id":"`+X402SkuData256Gib+`"}`, clientAddress, payment, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("the signed-in $0.75 purchase at /x402/purchase was answered %d %q", w.Code, w.Body.String())
		}
		connect.AssertEqual(t, x402AgentTestPurchaseCount(t, ctx, purchaseTransaction), 1)
		connect.AssertEqual(t, facilitator.settleCalls.Load(), int64(2))
		connect.AssertEqual(t, x402MinTestAgentNetworkCount(ctx), 0)
	})
}
