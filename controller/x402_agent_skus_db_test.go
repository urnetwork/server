package controller

// The agents' x402 skus and the paid agent sign-up on the database (sidecar
// DESIGN-MCP.md §51.5, §51.8; AGENT-1 step 2, AGENT-3 step 1, AGENT-5 step 2,
// AGENT-2 step 2). Payments are local only: a test payer and a facilitator
// that settles nothing. Needs the test database (server.DefaultTestEnv).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	operator "github.com/urnetwork/operator-core"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/apikey"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// A facilitator that verifies every payment and settles each with
// transaction(), counting every call, so a test can say none was made.
type x402AgentTestFacilitator struct {
	url         string
	calls       atomic.Int64
	transaction atomic.Value
}

func newX402AgentTestFacilitator(tb testing.TB) *x402AgentTestFacilitator {
	tb.Helper()
	facilitator := &x402AgentTestFacilitator{}
	facilitator.transaction.Store("0x" + strings.Repeat("a1", 32))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		facilitator.calls.Add(1)
		switch r.URL.Path {
		case "/verify":
			w.Write([]byte(`{"isValid":true}`))
		default:
			fmt.Fprintf(w, `{"success":true,"transaction":%q,"network":"base"}`, facilitator.transaction.Load().(string))
		}
	}))
	tb.Cleanup(server.Close)
	facilitator.url = server.URL
	return facilitator
}

// The next settle answers with a new transaction.
func (self *x402AgentTestFacilitator) nextTransaction(tag string) string {
	transaction := "0x" + strings.Repeat(tag, 64/len(tag))
	self.transaction.Store(transaction)
	return transaction
}

func x402AgentTestDbConfig(tb testing.TB, facilitatorUrl string) {
	tb.Helper()
	key := newX402CdpTestEd25519Key(tb)
	SetX402Config(&X402Config{
		Enabled:     true,
		Facilitator: x402FacilitatorConfig{Url: facilitatorUrl, ApiKeyId: key.id, ApiKeySecret: key.secret},
		PayTo:       map[string]string{"base": x402CdpTestPayToBase},
		Networks:    []string{"base"},
		Asset:       "usdc",
		Skus: map[string]x402SkuConfig{
			X402SkuProMonth:               {},
			X402SkuData1Tib:               {},
			model.TeamX402SkuMonth:        {},
			model.TeamX402SkuSeat:         {},
			X402SkuComputeCreditConfigKey: {},
		},
	})
	tb.Cleanup(func() { SetX402Config(nil) })
	tb.Cleanup(model.Testing_SetSkuPrices(5, 600*model.Gib, []model.ProDataCodeSku{{Data: model.Tib, PriceUsd: 3}}))
	tb.Cleanup(model.Testing_SetTeamX402Prices(&model.TeamX402Prices{MonthUsd: 10, SeatUsd: 10, IncludedSeats: 3}))
	// where Teams are linked, an agent-only account alone buys a month here
	// (team_x402_model.go); these tests' networks stand for one
	tb.Cleanup(model.Testing_SetTeamX402AgentOnly(func(ctx context.Context, tx server.PgTx, networkId server.Id) bool { return true }))
	previousStripe := x402StripeRecordEnabledFunc
	x402StripeRecordEnabledFunc = func() bool { return false }
	tb.Cleanup(func() { x402StripeRecordEnabledFunc = previousStripe })
}

// POST /x402/purchase of skuId, paid with a payment of amount (atomic USDC),
// signed in with bearer.
func x402AgentTestBuy(tb testing.TB, bearer string, skuId string, amount string) *httptest.ResponseRecorder {
	tb.Helper()
	return x402AgentTestPay(tb, bearer, skuId, x402AgentTestPayment(tb, amount))
}

// Give each job a distinct synthetic authorization. A transport retry keeps it.
func x402AgentTestPayment(tb testing.TB, amount string) string {
	tb.Helper()
	_, data := x402CdpTestEvmPayment(tb, "base", x402CdpTestPayToBase, amount)
	auth := data["payload"].(map[string]any)["authorization"].(map[string]any)
	auth["nonce"] = fmt.Sprintf("0x%064x", server.NewId().Bytes())
	payment, _ := x402CdpTestPayment(tb, data)
	return payment
}

// Send an already prepared fixture through the signed-in purchase handler.
func x402AgentTestPay(tb testing.TB, bearer string, skuId string, payment string) *httptest.ResponseRecorder {
	tb.Helper()
	r := httptest.NewRequest(http.MethodPost, "/x402/purchase", bytes.NewReader([]byte(`{"sku_id":"`+skuId+`"}`)))
	r.RemoteAddr = "192.0.2.61:4500"
	r.Header.Set("Authorization", "Bearer "+bearer)
	r.Header.Set(X402V1PaymentHeader, payment)
	// the api's router marks the route as one that takes an agent key
	r = r.WithContext(session.WithAgentKeyRoute(r.Context()))
	w := httptest.NewRecorder()
	X402PurchaseHandler(w, r)
	return w
}

func x402AgentTestPurchaseCount(tb testing.TB, ctx context.Context, transaction string) (networkCount int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM x402_purchase WHERE transaction_id = $1`, transaction).Scan(&networkCount))
	})
	return
}

func TestX402AgentSkusOnTheDatabase(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402AgentTestFacilitator(tb)
		x402AgentTestDbConfig(tb, facilitator.url)

		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "x402agentteam", userId)
		bearer := session.NewByJwt(networkId, userId, "x402agentteam", false, false).Testing_Sign()

		// a seat before a Team month: refused before anything is verified
		w := x402AgentTestBuy(t, bearer, model.TeamX402SkuSeat, "10000000")
		connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)
		connect.AssertEqual(t, facilitator.calls.Load(), int64(0))

		// the Team month: a Team of three seats, prepaid (AGENT-3 step 1)
		teamTransaction := facilitator.nextTransaction("7e")
		w = x402AgentTestBuy(t, bearer, model.TeamX402SkuMonth, "10000000")
		connect.AssertEqual(t, w.Code, http.StatusOK)
		plan := model.GetTeamPlan(ctx, networkId, server.NowUtc())
		connect.AssertEqual(t, plan.Live, true)
		connect.AssertEqual(t, plan.Seats, 3)
		connect.AssertEqual(t, plan.Market, model.SubscriptionMarketX402)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		// the Team month has Pro's hosted proxies, long after they became a part of
		// Pro: what an agent is told to buy for one (AnswerAgentRefusal)
		func() {
			now := server.NowUtc()
			defer model.Testing_SetCommunityHostedProxiesLaunchTime(now.Add(-90 * 24 * time.Hour))()
			connect.AssertEqual(t, model.NetworkHostedProxies(ctx, networkId, now).State, model.HostedProxiesIncluded)
		}()
		connect.AssertEqual(t, x402AgentTestPurchaseCount(t, ctx, teamTransaction), 1)

		// a further seat's month
		facilitator.nextTransaction("5a")
		w = x402AgentTestBuy(t, bearer, model.TeamX402SkuSeat, "10000000")
		connect.AssertEqual(t, w.Code, http.StatusOK)
		connect.AssertEqual(t, model.GetTeamPlan(ctx, networkId, server.NowUtc()).Seats, 4)

		// a second month starts where the first ends
		facilitator.nextTransaction("6b")
		w = x402AgentTestBuy(t, bearer, model.TeamX402SkuMonth, "10000000")
		connect.AssertEqual(t, w.Code, http.StatusOK)
		connect.AssertEqual(t, model.GetTeamPlan(ctx, networkId, server.NowUtc()).EndTime.Sub(*plan.EndTime), model.TeamX402PeriodDuration)

		// compute credit: one lot's worth waiting for the ledger, once per
		// settlement, whoever presents it again (AGENT-5 step 2)
		creditTransaction := facilitator.nextTransaction("c4")
		// closed until something the network may use can spend it: refused before the facilitator, and quoted to nobody
		testComputeSpendableOnce.Do(func() {
			sidecarcontroller.RegisterComputeSpendableService("controller_test_spendable", testComputeSpendableSale)
		})
		closedCallCount := facilitator.calls.Load()
		w = x402AgentTestBuy(t, bearer, "compute_credit_10", "10000000")
		connect.AssertEqual(t, w.Code, http.StatusForbidden)
		connect.AssertEqual(t, strings.Contains(w.Body.String(), "not on sale right now"), true)
		quote := httptest.NewRequest(http.MethodPost, "/x402/purchase", strings.NewReader(`{"sku_id":"compute_credit_10"}`))
		quote.RemoteAddr = "192.0.2.61:4500"
		quote.Header.Set("Authorization", "Bearer "+bearer)
		w = httptest.NewRecorder()
		X402PurchaseHandler(w, quote)
		connect.AssertEqual(t, w.Code, http.StatusForbidden)
		connect.AssertEqual(t, w.Header().Get(X402V2PaymentRequiredHeader), "")
		connect.AssertEqual(t, facilitator.calls.Load(), closedCallCount)
		testComputeSpendableSale.open(networkId)
		// Retry the same authorization. A second job that is assigned the
		// same settlement by the fixture has no second payment to grant.
		payment := x402AgentTestPayment(t, "10000000")
		w = x402AgentTestPay(t, bearer, "compute_credit_10", payment)
		connect.AssertEqual(t, w.Code, http.StatusOK)
		confirmed := facilitator.calls.Load()
		w = x402AgentTestPay(t, bearer, "compute_credit_10", payment)
		connect.AssertEqual(t, w.Code, http.StatusOK)
		connect.AssertEqual(t, facilitator.calls.Load(), confirmed)
		w = x402AgentTestBuy(t, bearer, "compute_credit_10", "10000000")
		connect.AssertEqual(t, w.Code, http.StatusConflict)
		otherId, otherUserId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, otherId, "x402agentother", otherUserId)
		otherBearer := session.NewByJwt(otherId, otherUserId, "x402agentother", false, false).Testing_Sign()
		testComputeSpendableSale.open(otherId)
		w = x402AgentTestBuy(t, otherBearer, "compute_credit_10", "10000000")
		connect.AssertEqual(t, w.Code, http.StatusConflict)
		connect.AssertEqual(t, x402AgentTestPurchaseCount(t, ctx, creditTransaction), 1)
		pending := model.ListX402ComputeCreditsPending(ctx, 100)
		credited := int64(0)
		for _, credit := range pending {
			if credit.TransactionId == creditTransaction {
				credited += credit.AmountNanoUsd
				connect.AssertEqual(t, credit.NetworkId, networkId)
			}
		}
		connect.AssertEqual(t, credited, model.UsdToNanoCents(10))
		connect.AssertEqual(t, model.MarkX402ComputeCreditLedgered(ctx, creditTransaction, server.NowUtc()), true)
		connect.AssertEqual(t, model.MarkX402ComputeCreditLedgered(ctx, creditTransaction, server.NowUtc()), false)

		// an agent key's payment cap refuses before anything is verified
		// (AGENT-2 step 2), and a purchase under it counts to the key
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "x402agentteam", false, false))
		paymentCap := 5.0
		key, err := model.CreateApiKey(&model.CreateApiKeyArgs{Name: "agent", Agent: &model.AgentKeyPolicyArgs{PaymentCapUsd: &paymentCap}}, owner)
		connect.AssertEqual(t, err, nil)
		callsBefore := facilitator.calls.Load()
		w = x402AgentTestBuy(t, key.ApiKey, model.TeamX402SkuMonth, "10000000")
		connect.AssertEqual(t, w.Code, http.StatusForbidden)
		connect.AssertEqual(t, facilitator.calls.Load(), callsBefore)
		// so does the cap for the token of a client the key opened
		agentSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "x402agentteam", false, false))
		agentSession.ApiKeyAuthenticated = true
		agentSession.ApiKeyId = &key.Id
		client, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{Description: "agent", DeviceSpec: "agent"}, agentSession)
		connect.AssertEqual(t, err, nil)
		w = x402AgentTestBuy(t, *client.ByClientJwt, model.TeamX402SkuMonth, "10000000")
		connect.AssertEqual(t, w.Code, http.StatusForbidden)
		connect.AssertEqual(t, facilitator.calls.Load(), callsBefore)
		keyTransaction := facilitator.nextTransaction("d9")
		w = x402AgentTestBuy(t, key.ApiKey, "compute_credit_5", "5000000")
		connect.AssertEqual(t, w.Code, http.StatusOK)
		var keyId *server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT api_key_id FROM x402_purchase WHERE transaction_id = $1`, keyTransaction).Scan(&keyId))
		})
		connect.AssertEqual(t, *keyId, key.Id)
		keySession := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "x402agentteam", false, false))
		keySession.ApiKeyAuthenticated = true
		keySession.ApiKeyId = &key.Id
		usage, err := model.GetApiKeyUsage(&model.GetApiKeyUsageArgs{}, keySession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(usage.Days), 1)
		connect.AssertEqual(t, usage.Days[0].Purchases[0].TransactionId, keyTransaction)
	})
}

// A paid agent sign-up skips the per-source limit, under its own daily
// budget; a free one is under the limit, unchanged (AGENT-1 step 2; Q-AG-3).
func TestAgentPaidSignupSkipsThePerSourceLimit(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402AgentTestFacilitator(tb)
		x402AgentTestDbConfig(tb, facilitator.url)
		tb.Cleanup(model.Testing_SetAgentSignupSettings(&model.AgentSignupSettings{PaidDailyMax: 1}))

		// one address bucket, from a documentation range
		signup := func(payment *model.NetworkCreateAgentPayment) (*model.NetworkCreateResult, error) {
			clientSession := session.NewLocalClientSession(ctx, "198.51.100.23:4500", nil)
			return NetworkCreate(model.NetworkCreateArgs{Terms: true, Agent: true, AgentPayment: payment}, clientSession)
		}

		// free agent sign-ups until the bucket's limit refuses one
		created := 0
		for i := 0; i < 20; i += 1 {
			result, err := signup(nil)
			if err != nil {
				break
			}
			connect.AssertEqual(t, result.Network != nil, true)
			connect.AssertEqual(t, model.IsAgentOnlyNetwork(ctx, result.Network.NetworkId), true)
			created += 1
		}
		if created == 0 || 20 <= created {
			t.Fatalf("the per-source limit admitted %d free sign-ups from one bucket", created)
		}
		connect.AssertEqual(t, facilitator.calls.Load(), int64(0))

		// agents buy no Pro month
		_, err := signup(&model.NetworkCreateAgentPayment{SkuId: X402SkuProMonth, Payment: "x"})
		connect.AssertNotEqual(t, err, nil)
		connect.AssertEqual(t, strings.HasPrefix(err.Error(), "400 "), true)

		// no payment yet: 402 with the terms in the body
		_, err = signup(&model.NetworkCreateAgentPayment{SkuId: model.TeamX402SkuMonth})
		refusal := &agentSignupRefusal{}
		connect.AssertEqual(t, err != nil && strings.HasPrefix(err.Error(), "402 "), true)
		if refusalOk := asAgentSignupRefusal(err, &refusal); !refusalOk || refusal.body.X402 == nil {
			t.Fatalf("the 402 carried no terms: %v", err)
		}
		body, _ := json.Marshal(refusal.HttpErrorResultBody())
		connect.AssertEqual(t, strings.Contains(string(body), `"maxAmountRequired":"10000000"`), true)

		// paid: past the bucket's limit, the Team month granted to the network
		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, "10000000")
		transaction := facilitator.nextTransaction("ab")
		result, err := signup(&model.NetworkCreateAgentPayment{SkuId: model.TeamX402SkuMonth, Payment: payment})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.AgentPurchase.Granted, true)
		connect.AssertEqual(t, result.AgentPurchase.Transaction, transaction)
		networkId := result.Network.NetworkId
		agent := model.GetNetworkAgent(ctx, networkId)
		connect.AssertEqual(t, agent.PaidSignup, true)
		connect.AssertEqual(t, agent.AgentOnly(), true)
		connect.AssertEqual(t, model.GetTeamPlan(ctx, networkId, server.NowUtc()).Live, true)

		// the paid sign-ups' own budget, here 1 a day: refused before anything
		// moves
		callsBefore := facilitator.calls.Load()
		facilitator.nextTransaction("cd")
		_, err = signup(&model.NetworkCreateAgentPayment{SkuId: model.TeamX402SkuMonth, Payment: payment})
		connect.AssertEqual(t, err != nil && strings.HasPrefix(err.Error(), "429 "), true)
		connect.AssertEqual(t, facilitator.calls.Load(), callsBefore)
	})
}

func asAgentSignupRefusal(err error, target **agentSignupRefusal) bool {
	refusal, ok := err.(*agentSignupRefusal)
	if ok {
		*target = refusal
	}
	return ok
}

// Paying with no account makes exactly one agent-only network, bound to the
// paying wallet, and answers its key once; a replay of the payment makes
// nothing; the paid sign-ups' budget refuses before anything moves (owner
// 2026-12-18: "Yes, 402 before sign-in"; Q-AG-3).
func TestX402PurchaseWithoutAnAccountMakesOneAgentNetwork(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		// the sales read a broker's answer through the process's Env, as api sets it
		setPlayTestProcessEnv(tb)
		facilitator := newX402AgentTestFacilitator(tb)
		x402AgentTestDbConfig(tb, facilitator.url)
		tb.Cleanup(model.Testing_SetAgentSignupSettings(&model.AgentSignupSettings{PaidDailyMax: 5}))
		routes := router.NewRouter(ctx, []*router.Route{
			router.NewRoute("POST", "/x402/purchase", X402PurchaseHandler),
			router.NewRoute("POST", "/x402/agent/([^/]+)", X402AgentPurchaseHandler),
		})
		buy := func(target string, payment string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodPost, target, nil)
			r.RemoteAddr = "192.0.2.72:4500"
			if payment != "" {
				r.Header.Set(X402V1PaymentHeader, payment)
			}
			w := httptest.NewRecorder()
			routes.ServeHTTP(w, r)
			return w
		}
		signups := func(transaction string) (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM network_agent WHERE signup_transaction = $1`, transaction).Scan(&count))
			})
			return
		}

		// while a new network could spend no compute credit, it is refused, paid or not: nothing is verified or made
		testComputeSpendableOnce.Do(func() {
			sidecarcontroller.RegisterComputeSpendableService("controller_test_spendable", testComputeSpendableSale)
		})
		creditPayment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, "5000000")
		for _, presented := range []string{"", creditPayment} {
			w := buy("/x402/agent/compute_credit_5", presented)
			connect.AssertEqual(t, w.Code, http.StatusForbidden)
			connect.AssertEqual(t, w.Header().Get(X402V2PaymentRequiredHeader), "")
			connect.AssertEqual(t, facilitator.calls.Load(), int64(0))
		}
		listed := func() bool {
			for _, sku := range x402AgentPreAuthSkus(ctx) {
				if sku.Kind == X402SkuKindComputeCredit {
					return true
				}
			}
			return false
		}
		connect.AssertEqual(t, listed(), false)
		newNetworkId := server.Id(sidecarcontroller.ComputeSalesNewNetworkId)
		// web search alone sells an agent nothing: only a person accepts its terms
		creditEnv := x402ComputeCreditDepsOf(nil).Env()
		testBrokerSearchAnswer(t, ctx, creditEnv, newNetworkId)
		connect.AssertEqual(t, sidecarcontroller.ComputeSalesOpen(creditEnv, ctx, newNetworkId), true)
		connect.AssertEqual(t, listed(), false)
		for _, presented := range []string{"", creditPayment} {
			w := buy("/x402/agent/compute_credit_5", presented)
			connect.AssertEqual(t, w.Code, http.StatusForbidden)
			connect.AssertEqual(t, w.Header().Get(X402V2PaymentRequiredHeader), "")
			refused := map[string]string{}
			connect.AssertEqual(t, json.Unmarshal(w.Body.Bytes(), &refused), nil)
			connect.AssertEqual(t, refused["reason"], "agent_sales_closed")
			connect.AssertEqual(t, refused["error"], computeAgentSalesClosedMessage)
		}
		connect.AssertEqual(t, facilitator.calls.Load(), int64(0))
		testComputeSpendableSale.open(newNetworkId)
		tb.Cleanup(func() { testComputeSpendableSale.close(newNetworkId) })
		connect.AssertEqual(t, listed(), true)

		// unauthenticated, no payment: 402, nothing verified
		w := buy("/x402/agent/compute_credit_5", "")
		connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)
		connect.AssertEqual(t, facilitator.calls.Load(), int64(0))

		// paid: one agent-only network, its key and seedphrase once
		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, "5000000")
		transaction := facilitator.nextTransaction("e7")
		w = buy("/x402/agent/compute_credit_5", payment)
		if w.Code != http.StatusOK {
			t.Fatalf("the paid purchase was answered %d %q", w.Code, w.Body.String())
		}
		answer := &X402AgentPurchaseResult{}
		connect.AssertEqual(t, json.Unmarshal(w.Body.Bytes(), answer), nil)
		connect.AssertEqual(t, answer.Granted, true)
		connect.AssertEqual(t, answer.Transaction, transaction)
		connect.AssertEqual(t, answer.CreatedNetwork.AgentOnly, true)
		connect.AssertEqual(t, strings.HasPrefix(answer.ApiKey, "urn_"), true)
		connect.AssertNotEqual(t, answer.Seedphrase, "")
		networkId := answer.CreatedNetwork.NetworkId
		// the buyer is told that its key administers nothing and that the
		// seedphrase does, by a sign-in that works
		for _, told := range []string{"The key opens clients and proxies", "cannot administer the network", "sign in with the seedphrase: POST /auth/login"} {
			if !strings.Contains(answer.NextStep, told) {
				t.Errorf("the buyer is not told %q: %q", told, answer.NextStep)
			}
		}
		login, err := AuthLogin(model.AuthLoginArgs{Seedphrase: &answer.Seedphrase}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		if login.Network == nil || login.Network.ByJwt == "" {
			t.Fatalf("the seedphrase does not sign in: %+v", login)
		}
		byJwt, err := session.ParseByJwt(ctx, login.Network.ByJwt)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, byJwt.NetworkId, networkId)
		agent := model.GetNetworkAgent(ctx, networkId)
		connect.AssertEqual(t, agent.AgentOnly(), true)
		connect.AssertEqual(t, agent.PaidSignup, true)
		connect.AssertEqual(t, signups(transaction), 1)
		found := apikey.GetNetworkByApiKey(answer.ApiKey, ctx)
		connect.AssertNotEqual(t, found, nil)
		connect.AssertEqual(t, found.NetworkId, networkId)
		// its credit is one lot of the network's at once, since this process has the ledger, as api's does; where a binary
		// links none it waits for the reconciler's drain
		pending := 0
		for _, credit := range model.ListX402ComputeCreditsPending(ctx, 100) {
			if credit.TransactionId == transaction {
				pending += 1
				connect.AssertEqual(t, credit.NetworkId, networkId)
			}
		}
		if server.SidecarMgC1Linked() {
			connect.AssertEqual(t, pending, 0)
			db, err := creditEnv.Db()
			connect.AssertEqual(t, err, nil)
			var lot *sidecarmodel.ComputeLot
			err = db.Tx(ctx, func(tx operator.DbTx) (err error) {
				lot, err = sidecarmodel.ComputeLotByMarketRefInTx(creditEnv, ctx, tx, sidecarmodel.ComputeMarketX402, transaction, false)
				return err
			}, operator.DbIsolationReadCommitted, operator.DbReadOnly)
			connect.AssertEqual(t, err, nil)
			if lot == nil {
				t.Fatal("no x402 lot named by the settlement's transaction")
			}
			connect.AssertEqual(t, lot.Kind, sidecarmodel.ComputeLotKindPurchase)
			connect.AssertEqual(t, lot.NetworkId.String(), networkId.String())
			connect.AssertEqual(t, lot.AmountNanoUsd, 5*sidecarmodel.ComputeCreditNanoUsd)
		} else {
			connect.AssertEqual(t, pending, 1)
		}

		// nor is the network's own key sold credit on web search alone, and it is again once anything else can spend it
		keyRefusal := func() string {
			_, err := x402PurchaseSku(ctx, networkId, &X402PurchaseArgs{SkuId: "compute_credit_5"})
			refusal := &X402PaymentError{}
			if err == nil {
				return ""
			} else if !errors.As(err, &refusal) {
				t.Fatal(err)
			}
			return refusal.Reason
		}
		connect.AssertEqual(t, keyRefusal(), "sales_closed")
		testBrokerSearchAnswer(t, ctx, creditEnv, networkId)
		connect.AssertEqual(t, sidecarcontroller.ComputeSalesOpen(creditEnv, ctx, networkId), true)
		connect.AssertEqual(t, keyRefusal(), "agent_sales_closed")
		testComputeSpendableSale.open(networkId)
		connect.AssertEqual(t, keyRefusal(), "")
		testComputeSpendableSale.close(networkId)

		// the same payment again: refused, no second network, and answered
		// the network it made with no key
		w = buy("/x402/agent/compute_credit_5", payment)
		connect.AssertEqual(t, w.Code, http.StatusConflict)
		connect.AssertEqual(t, signups(transaction), 1)
		replayed := map[string]any{}
		connect.AssertEqual(t, json.Unmarshal(w.Body.Bytes(), &replayed), nil)
		connect.AssertEqual(t, replayed["reason"], "already_used")
		replayedNetwork, _ := replayed["created_network"].(map[string]any)
		connect.AssertEqual(t, replayedNetwork["network_id"], networkId.String())
		connect.AssertEqual(t, replayed["api_key"], nil)
		connect.AssertEqual(t, replayed["seedphrase"], nil)

		// the paid sign-ups' budget, here 1 a day: refused before anything moves
		tb.Cleanup(model.Testing_SetAgentSignupSettings(&model.AgentSignupSettings{PaidDailyMax: 1}))
		callsBefore := facilitator.calls.Load()
		facilitator.nextTransaction("f8")
		w = buy("/x402/agent/compute_credit_5", payment)
		connect.AssertEqual(t, w.Code, http.StatusTooManyRequests)
		connect.AssertEqual(t, facilitator.calls.Load(), callsBefore)
	})
}
