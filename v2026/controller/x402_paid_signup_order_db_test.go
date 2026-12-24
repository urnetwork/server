package controller

// Paid means delivered, for the x402 purchases that make the network they buy
// for: the paid agent sign-up (agent_signup.go) and an agent's purchase with no
// account (x402_agent_purchase.go). Each verifies the payment, makes the
// network, and only then settles it, so a sign-up that makes no network takes
// no money, and a payment that moved always has a network to be granted to.
//
// Before, both settled first. A create that failed after the settle left the
// payment taken: recorded for support when the create returned an error, and
// with no record at all when it panicked.
//
// Payments are local only: a test payer and a facilitator that moves nothing.
// Needs the test database (server.DefaultTestEnv).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// A facilitator that verifies every payment and answers each settle with
// settleAnswer, counting verifies and settles apart: a settle is where the
// money moves.
type x402OrderTestFacilitator struct {
	url          string
	verifyCalls  atomic.Int64
	settleCalls  atomic.Int64
	settleAnswer atomic.Value
}

const x402OrderTestPayer = "0x" + "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"

func newX402OrderTestFacilitator(tb testing.TB) *x402OrderTestFacilitator {
	tb.Helper()
	facilitator := &x402OrderTestFacilitator{}
	facilitator.settled("0x" + strings.Repeat("9e", 32))
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/verify":
			facilitator.verifyCalls.Add(1)
			fmt.Fprintf(w, `{"isValid":true,"payer":%q}`, x402OrderTestPayer)
		case "/settle":
			facilitator.settleCalls.Add(1)
			w.Write([]byte(facilitator.settleAnswer.Load().(string)))
		default:
			http.NotFound(w, r)
		}
	}))
	tb.Cleanup(testServer.Close)
	facilitator.url = testServer.URL
	return facilitator
}

// Settles each payment with transaction.
func (self *x402OrderTestFacilitator) settled(transaction string) {
	self.settleAnswer.Store(fmt.Sprintf(`{"success":true,"transaction":%q,"network":"base","payer":%q}`, transaction, x402OrderTestPayer))
}

// Broadcasts each payment as transaction and cannot confirm it.
func (self *x402OrderTestFacilitator) pending(transaction string) {
	self.settleAnswer.Store(fmt.Sprintf(`{"success":false,"errorReason":%q,"transaction":%q,"network":"base"}`, x402SettlementPending, transaction))
}

// Fails the next network creates from their name draw, as a database failure
// in the create's transaction would: the panic comes after the paid
// admission, before anything commits.
func x402OrderTestFailNetworkCreates(tb testing.TB) {
	tb.Cleanup(model.Testing_SetNetworkCreateSeedphraseSettings(&model.NetworkCreateSeedphraseSettings{
		GenerateName: func() (string, error) {
			panic(errors.New("synthetic network create failure"))
		},
		NameAttempts: 1,
	}))
}

// The settle transactions recorded for the reconciler, unresolved, with the
// network each is recorded for (nil for none).
func x402OrderTestRecorded(ctx context.Context, transaction string) (settledNotGranted []*server.Id, settlementPending []*server.Id) {
	for _, event := range model.GetUnresolvedSettledNotGrantedEvents(ctx, model.SubscriptionMarketX402, 1000) {
		if event.Evidence == transaction {
			settledNotGranted = append(settledNotGranted, event.NetworkId)
		}
	}
	for _, event := range model.GetUnresolvedSettlementPendingEvents(ctx, model.SubscriptionMarketX402, 1000) {
		if event.Evidence == transaction {
			settlementPending = append(settlementPending, event.NetworkId)
		}
	}
	return
}

// A paid agent sign-up whose network create panics after its paid admission
// takes no money. Before, the admission settled the payment, and the panic
// left it taken with no network and no record (PAYCHAN 12-20).
func TestAgentPaidSignupTakesNoMoneyWhenItsNetworkCreateFails(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402OrderTestFacilitator(tb)
		x402AgentTestDbConfig(tb, facilitator.url)
		tb.Cleanup(model.Testing_SetAgentSignupSettings(&model.AgentSignupSettings{PaidDailyMax: 5}))
		transaction := "0x" + strings.Repeat("41", 32)
		facilitator.settled(transaction)
		x402OrderTestFailNetworkCreates(tb)

		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, "10000000")
		clientSession := session.NewLocalClientSession(ctx, "198.51.100.41:4500", nil)
		failure := server.HandleError(func() {
			NetworkCreate(model.NetworkCreateArgs{
				Terms:        true,
				Agent:        true,
				AgentPayment: &model.NetworkCreateAgentPayment{SkuId: model.TeamX402SkuMonth, Payment: payment},
			}, clientSession)
		})
		if failure == nil {
			t.Fatalf("the injected create failure did not fail the sign-up")
		}

		// verified in the admission, never settled
		connect.AssertEqual(t, facilitator.verifyCalls.Load(), int64(1))
		if settles := facilitator.settleCalls.Load(); settles != 0 {
			settledNotGranted, settlementPending := x402OrderTestRecorded(ctx, transaction)
			t.Fatalf(
				"the payment settled %d time(s) for a sign-up whose network was never created (records: %d settled_not_granted, %d settlement_pending)",
				settles, len(settledNotGranted), len(settlementPending),
			)
		}
	})
}

// A paid agent sign-up refused once its paid admission ran, here as its wallet
// has an account, takes no money. Before, the payment settled first, and the
// agent was told to write to support to get it back.
func TestAgentPaidSignupTakesNoMoneyWhenItsWalletHasAnAccount(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402OrderTestFacilitator(tb)
		x402AgentTestDbConfig(tb, facilitator.url)
		tb.Cleanup(model.Testing_SetAgentSignupSettings(&model.AgentSignupSettings{PaidDailyMax: 5}))

		address, sign := testSnColdkey(t)
		blockchain := model.TAO.String()
		signup := func(networkName string, agentPayment *model.NetworkCreateAgentPayment) (*model.NetworkCreateResult, error) {
			challenge := model.CreateWalletAuthChallenge(model.WalletAuthChallengeArgs{
				WalletAddress: &address,
				Blockchain:    &blockchain,
			}, ctx)
			if challenge.Error != nil {
				t.Fatalf("challenge: %s", challenge.Error.Message)
			}
			clientSession := session.NewLocalClientSession(ctx, "198.51.100.42:4500", nil)
			return NetworkCreate(model.NetworkCreateArgs{
				NetworkName: networkName,
				Terms:       true,
				Agent:       true,
				WalletAuth: &model.WalletAuthArgs{
					PublicKey:  address,
					Signature:  sign(challenge.MessageTemplate),
					Message:    challenge.MessageTemplate,
					Blockchain: blockchain,
				},
				AgentPayment: agentPayment,
			}, clientSession)
		}
		suffix := strings.ToLower(server.NewId().String()[:8])

		// the wallet's own free sign-up
		result, err := signup("agentwallet-"+suffix, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, result.Network, nil)

		// paid, with the same wallet: refused as the account exists
		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, "10000000")
		_, err = signup("agentwalletpaid-"+suffix, &model.NetworkCreateAgentPayment{SkuId: model.TeamX402SkuMonth, Payment: payment})
		if err == nil || !strings.HasPrefix(err.Error(), "409 ") {
			t.Fatalf("the paid sign-up of a wallet with an account was answered %v, want a 409 refusal", err)
		}
		connect.AssertEqual(t, facilitator.verifyCalls.Load(), int64(1))
		connect.AssertEqual(t, facilitator.settleCalls.Load(), int64(0))
	})
}

// A paid agent sign-up whose settlement the facilitator broadcast and could not
// confirm gets its network, and the payment is held for that network: the
// reconciler grants it there once its chain confirms it.
func TestAgentPaidSignupPendingSettlementIsHeldForItsNetwork(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402OrderTestFacilitator(tb)
		x402AgentTestDbConfig(tb, facilitator.url)
		tb.Cleanup(model.Testing_SetAgentSignupSettings(&model.AgentSignupSettings{PaidDailyMax: 5}))
		transaction := "0x" + strings.Repeat("43", 32)
		facilitator.pending(transaction)

		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, "10000000")
		clientSession := session.NewLocalClientSession(ctx, "198.51.100.43:4500", nil)
		result, err := NetworkCreate(model.NetworkCreateArgs{
			Terms:        true,
			Agent:        true,
			AgentPayment: &model.NetworkCreateAgentPayment{SkuId: model.TeamX402SkuMonth, Payment: payment},
		}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, result.Network, nil)
		connect.AssertNotEqual(t, result.Seedphrase, nil)
		connect.AssertEqual(t, result.AgentPurchase.Transaction, transaction)
		connect.AssertEqual(t, result.AgentPurchase.Pending, true)
		connect.AssertEqual(t, result.AgentPurchase.Granted, false)

		_, settlementPending := x402OrderTestRecorded(ctx, transaction)
		connect.AssertEqual(t, len(settlementPending), 1)
		connect.AssertNotEqual(t, settlementPending[0], nil)
		connect.AssertEqual(t, *settlementPending[0], result.Network.NetworkId)
	})
}

// The router of an agent's purchase with no account.
func x402OrderTestAgentRoutes(ctx context.Context) *router.Router {
	return router.NewRouter(ctx, []*router.Route{
		router.NewRoute("POST", "/x402/agent/([^/]+)", X402AgentPurchaseHandler),
	})
}

func x402OrderTestAgentBuy(routes *router.Router, payment string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/x402/agent/compute_credit_5", nil)
	r.RemoteAddr = "192.0.2.74:4500"
	r.Header.Set(X402V1PaymentHeader, payment)
	w := httptest.NewRecorder()
	routes.ServeHTTP(w, r)
	return w
}

// An agent's purchase with no account whose network create fails takes no
// money. Before, the payment settled first, and a create that panicked left
// it taken with no network and no record.
func TestX402PurchaseWithoutAnAccountTakesNoMoneyWhenItsNetworkCreateFails(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402OrderTestFacilitator(tb)
		x402AgentTestDbConfig(tb, facilitator.url)
		tb.Cleanup(model.Testing_SetAgentSignupSettings(&model.AgentSignupSettings{PaidDailyMax: 5}))
		transaction := "0x" + strings.Repeat("44", 32)
		facilitator.settled(transaction)
		x402OrderTestFailNetworkCreates(tb)

		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, "5000000")
		w := x402OrderTestAgentBuy(x402OrderTestAgentRoutes(ctx), payment)
		if w.Code/100 != 5 {
			t.Fatalf("the purchase whose network create failed was answered %d %q", w.Code, w.Body.String())
		}
		connect.AssertEqual(t, facilitator.verifyCalls.Load(), int64(1))
		if settles := facilitator.settleCalls.Load(); settles != 0 {
			settledNotGranted, settlementPending := x402OrderTestRecorded(ctx, transaction)
			t.Fatalf(
				"the payment settled %d time(s) for a purchase whose network was never created (records: %d settled_not_granted, %d settlement_pending)",
				settles, len(settledNotGranted), len(settlementPending),
			)
		}
	})
}

// An agent's purchase with no account whose settlement the facilitator
// broadcast and could not confirm is answered its network, key and seedphrase,
// and the payment is held for that network, bound to it: the reconciler grants
// it there once its chain confirms it.
func TestX402PurchaseWithoutAnAccountPendingSettlementIsHeldForItsNetwork(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402OrderTestFacilitator(tb)
		x402AgentTestDbConfig(tb, facilitator.url)
		tb.Cleanup(model.Testing_SetAgentSignupSettings(&model.AgentSignupSettings{PaidDailyMax: 5}))
		transaction := "0x" + strings.Repeat("45", 32)
		facilitator.pending(transaction)

		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, "5000000")
		w := x402OrderTestAgentBuy(x402OrderTestAgentRoutes(ctx), payment)
		if w.Code != http.StatusOK {
			t.Fatalf("the pending purchase was answered %d %q", w.Code, w.Body.String())
		}
		answer := &X402AgentPurchaseResult{}
		connect.AssertEqual(t, json.Unmarshal(w.Body.Bytes(), answer), nil)
		connect.AssertEqual(t, answer.Pending, true)
		connect.AssertEqual(t, answer.Granted, false)
		connect.AssertEqual(t, answer.Transaction, transaction)
		connect.AssertNotEqual(t, answer.Seedphrase, "")
		connect.AssertEqual(t, strings.HasPrefix(answer.ApiKey, "urn_"), true)
		networkId := answer.CreatedNetwork.NetworkId

		_, settlementPending := x402OrderTestRecorded(ctx, transaction)
		connect.AssertEqual(t, len(settlementPending), 1)
		connect.AssertNotEqual(t, settlementPending[0], nil)
		connect.AssertEqual(t, *settlementPending[0], networkId)
		var boundTo server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT network_id FROM network_agent WHERE signup_transaction = $1`, transaction).Scan(&boundTo))
		})
		connect.AssertEqual(t, boundTo, networkId)
	})
}

// An agent's purchase with no account whose payment does not settle buys
// nothing and answers no network: the network made for it stays unbound, and
// none of its credentials is shown.
func TestX402PurchaseWithoutAnAccountUnsettledPaymentAnswersNoNetwork(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		t := tb
		facilitator := newX402OrderTestFacilitator(tb)
		x402AgentTestDbConfig(tb, facilitator.url)
		tb.Cleanup(model.Testing_SetAgentSignupSettings(&model.AgentSignupSettings{PaidDailyMax: 5}))
		facilitator.settleAnswer.Store(`{"success":false,"errorReason":"insufficient_funds","network":"base"}`)

		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, "5000000")
		w := x402OrderTestAgentBuy(x402OrderTestAgentRoutes(ctx), payment)
		connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)
		connect.AssertEqual(t, facilitator.settleCalls.Load(), int64(1))
		connect.AssertEqual(t, strings.Contains(w.Body.String(), "seedphrase"), false)
		connect.AssertEqual(t, strings.Contains(w.Body.String(), "api_key"), false)
		connect.AssertEqual(t, strings.Contains(w.Body.String(), "insufficient_funds"), true)
	})
}
