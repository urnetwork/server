package controller

// One x402 payment buys once, whichever networks present it. Nothing in an
// x402 payment names the network it is for, and the facilitator answers the
// same signed payment with the same settle transaction each time it is
// presented (x402Settle asks again with the same request; an agent retries
// the same payment). The grant's idempotency was keyed on the network and
// the transaction, so the same payment presented by a second signed-in
// network was granted again. These tests present one payment through the
// real routes (their auth and guest guard), the real grants and the
// database, with a facilitator that answers as it does for a payment it
// settled already.
//
// Needs the test database (server.DefaultTestEnv).

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The settle transaction of the test payment: synthetic, of an EVM hash's
// form.
var x402SettleOnceTestTransaction = "0x" + strings.Repeat("5e", 32)

// A facilitator that verifies every payment and answers each settle with
// settle(); the default answers success with the test transaction.
func x402SettleOnceTestFacilitator(tb testing.TB, settle func() string) string {
	tb.Helper()
	facilitator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/verify":
			w.Write([]byte(`{"isValid":true}`))
		default:
			w.Write([]byte(settle()))
		}
	}))
	tb.Cleanup(facilitator.Close)
	return facilitator.URL
}

func x402SettleOnceSuccess() string {
	return `{"success":true,"transaction":"` + x402SettleOnceTestTransaction + `","network":"base"}`
}

func x402SettleOncePending() string {
	return `{"success":false,"errorReason":"settlement_pending","transaction":"` + x402SettleOnceTestTransaction + `","network":"base"}`
}

// A signed-in network that buys with x402.
type x402SettleOnceTestNetwork struct {
	networkId   server.Id
	userId      server.Id
	networkName string
}

func newX402SettleOnceTestNetwork(tb testing.TB, ctx context.Context, name string) *x402SettleOnceTestNetwork {
	network := &x402SettleOnceTestNetwork{
		networkId:   server.NewId(),
		userId:      server.NewId(),
		networkName: name,
	}
	model.Testing_CreateNetwork(ctx, network.networkId, network.networkName, network.userId)
	return network
}

// The network's request to target, carrying payment.
func (self *x402SettleOnceTestNetwork) request(target string, body string, payment string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, target, bytes.NewReader([]byte(body)))
	r.RemoteAddr = "192.0.2.54:4500"
	r.Header.Set("Authorization", "Bearer "+session.NewByJwt(self.networkId, self.userId, self.networkName, false, false).Testing_Sign())
	r.Header.Set(X402V1PaymentHeader, payment)
	return r
}

// POST /x402/purchase of data_1tib with payment.
func (self *x402SettleOnceTestNetwork) buyData(payment string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	X402PurchaseHandler(w, self.request("/x402/purchase", `{"sku_id":"data_1tib"}`, payment))
	return w
}

// The network's data balances bought with the settle transaction.
func x402SettleOnceDataBalances(tb testing.TB, ctx context.Context, networkId server.Id, transaction string) (count int) {
	tb.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM transfer_balance WHERE network_id = $1 AND purchase_token = $2 AND NOT pro`,
			networkId,
			transaction,
		).Scan(&count))
	})
	return
}

// The network's x402 renewals of the settle transaction.
func x402SettleOnceRenewals(tb testing.TB, ctx context.Context, networkId server.Id, transaction string) (count int) {
	tb.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM subscription_renewal WHERE network_id = $1 AND market = $2 AND transaction_id = $3`,
			networkId,
			model.SubscriptionMarketX402,
			transaction,
		).Scan(&count))
	})
	return
}

// A data pack paid once and presented again by a second signed-in network
// buys nothing there: the second network is answered 409 and has no
// balance, and the first network's retry is still its one purchase. Before,
// the second network was answered 200 and granted a second pack.
func TestX402DataPaymentPresentedByAnotherNetworkBuysNothing(t *testing.T) {
	installSyntheticPro(t)
	// the reconciler's events, the Stripe record and the grants are the real ones
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		x402ErrorTextConfig(tb, x402SettleOnceTestFacilitator(tb, x402SettleOnceSuccess))
		previousStripe := x402StripeRecordEnabledFunc
		x402StripeRecordEnabledFunc = func() bool { return false }
		tb.Cleanup(func() { x402StripeRecordEnabledFunc = previousStripe })

		buyer := newX402SettleOnceTestNetwork(tb, ctx, "x402oncebuyer")
		other := newX402SettleOnceTestNetwork(tb, ctx, "x402onceother")
		payment, _ := x402CdpTestEvmPayment(tb, "base", x402CdpTestPayToBase, "10000000")

		w := buyer.buyData(payment)
		connect.AssertEqual(tb, w.Code, http.StatusOK)
		connect.AssertEqual(tb, x402SettleOnceDataBalances(tb, ctx, buyer.networkId, x402SettleOnceTestTransaction), 1)

		// the same payment, presented by another network
		w = other.buyData(payment)
		if w.Code != http.StatusConflict {
			tb.Fatalf("the payment presented again by another network was answered %d %q, want 409", w.Code, w.Body.String())
		}
		connect.AssertEqual(tb, w.Body.String(), x402SettleTransactionUsedMessage+"\n")
		connect.AssertEqual(tb, x402SettleOnceDataBalances(tb, ctx, other.networkId, x402SettleOnceTestTransaction), 0)

		// the buyer's retry is its one purchase, granted once
		w = buyer.buyData(payment)
		connect.AssertEqual(tb, w.Code, http.StatusOK)
		connect.AssertEqual(tb, x402SettleOnceDataBalances(tb, ctx, buyer.networkId, x402SettleOnceTestTransaction), 1)
		connect.AssertEqual(tb, x402SettleOnceDataBalances(tb, ctx, other.networkId, x402SettleOnceTestTransaction), 0)
	})
}

// The inline Pro month (an agent's paid retry of a request an earlier version
// refused with its terms, Pro's renewal shape) settled once and presented again
// by another network upgrades nothing there. Before, the second network got its
// own month.
func TestX402InlineProMonthPresentedByAnotherNetworkGrantsNothing(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		x402ErrorTextConfig(tb, x402SettleOnceTestFacilitator(tb, x402SettleOnceSuccess))
		previousStripe := x402StripeRecordEnabledFunc
		x402StripeRecordEnabledFunc = func() bool { return false }
		tb.Cleanup(func() { x402StripeRecordEnabledFunc = previousStripe })

		buyer := newX402SettleOnceTestNetwork(tb, ctx, "x402oncepro")
		other := newX402SettleOnceTestNetwork(tb, ctx, "x402onceproother")
		payment, _ := x402CdpTestEvmPayment(tb, "base", x402CdpTestPayToBase, "5000000")

		w := httptest.NewRecorder()
		if !X402SettleInlineUpgrade(w, buyer.request("/network/auth-client", `{}`, payment)) {
			tb.Fatalf("the buyer's inline upgrade was refused: %d %q", w.Code, w.Body.String())
		}
		connect.AssertEqual(tb, x402SettleOnceRenewals(tb, ctx, buyer.networkId, x402SettleOnceTestTransaction), 1)
		connect.AssertEqual(tb, model.IsProNetwork(ctx, buyer.networkId), true)

		w = httptest.NewRecorder()
		if X402SettleInlineUpgrade(w, other.request("/network/auth-client", `{}`, payment)) {
			tb.Fatal("the payment presented again by another network continued its request")
		}
		connect.AssertEqual(tb, w.Code, http.StatusConflict)
		connect.AssertEqual(tb, x402SettleOnceRenewals(tb, ctx, other.networkId, x402SettleOnceTestTransaction), 0)
		connect.AssertEqual(tb, model.IsProNetwork(ctx, other.networkId), false)
	})
}

// A settlement the facilitator could not confirm is the network's that
// presented it: the reconciler grants it there once the chain shows it. The
// same payment presented by another network once the facilitator answers it
// settled buys nothing there, and the first network's retry is granted.
// Before, the second network was granted, and the first network's later
// grant (its retry or the reconciler's) made it two.
func TestX402PendingSettlementBelongsToTheNetworkThatPresentedIt(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		pending := true
		x402ErrorTextConfig(tb, x402SettleOnceTestFacilitator(tb, func() string {
			if pending {
				return x402SettleOncePending()
			}
			return x402SettleOnceSuccess()
		}))
		previousStripe := x402StripeRecordEnabledFunc
		x402StripeRecordEnabledFunc = func() bool { return false }
		tb.Cleanup(func() { x402StripeRecordEnabledFunc = previousStripe })

		buyer := newX402SettleOnceTestNetwork(tb, ctx, "x402oncepending")
		other := newX402SettleOnceTestNetwork(tb, ctx, "x402oncependingother")
		payment, _ := x402CdpTestEvmPayment(tb, "base", x402CdpTestPayToBase, "10000000")

		// broadcast, not confirmed: recorded for the buyer, nothing granted
		w := buyer.buyData(payment)
		connect.AssertEqual(tb, w.Code, http.StatusPaymentRequired)
		connect.AssertEqual(tb, x402SettleOnceDataBalances(tb, ctx, buyer.networkId, x402SettleOnceTestTransaction), 0)

		// confirmed now; another network presents the same payment first
		pending = false
		w = other.buyData(payment)
		if w.Code != http.StatusConflict {
			tb.Fatalf("the buyer's pending payment presented by another network was answered %d %q, want 409", w.Code, w.Body.String())
		}
		connect.AssertEqual(tb, x402SettleOnceDataBalances(tb, ctx, other.networkId, x402SettleOnceTestTransaction), 0)

		w = buyer.buyData(payment)
		connect.AssertEqual(tb, w.Code, http.StatusOK)
		connect.AssertEqual(tb, x402SettleOnceDataBalances(tb, ctx, buyer.networkId, x402SettleOnceTestTransaction), 1)
		connect.AssertEqual(tb, x402SettleOnceDataBalances(tb, ctx, other.networkId, x402SettleOnceTestTransaction), 0)
	})
}

// The reconciler's retry of a settled payment whose grant failed grants
// nothing when the settle transaction is another network's already: it
// records the payment for support (credit_unfulfillable, granted to another
// network), which resolves the event. Before, it granted the payment a
// second time.
func TestX402ReconcileGrantsNoSecondNetwork(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		x402ErrorTextConfig(tb, x402SettleOnceTestFacilitator(tb, x402SettleOnceSuccess))
		previousStripe := x402StripeRecordEnabledFunc
		x402StripeRecordEnabledFunc = func() bool { return false }
		tb.Cleanup(func() { x402StripeRecordEnabledFunc = previousStripe })

		holder := newX402SettleOnceTestNetwork(tb, ctx, "x402onceholder")
		other := newX402SettleOnceTestNetwork(tb, ctx, "x402oncereconciled")
		sku := X402SkuById(X402SkuData1Tib)
		settled := &X402SettleResponse{Success: true, Transaction: x402SettleOnceTestTransaction, Network: "base"}

		// the transaction granted to one network
		err := x402GrantData(ctx, holder.networkId, sku, model.UsdToNanoCents(sku.PriceUsd), settled, nil)
		connect.AssertEqual(tb, err, nil)
		// and recorded settled, not granted, for another
		err = addPaymentReconciliationEvent(nil, ctx, &model.PaymentReconciliationEvent{
			RunId:     server.NewId(),
			Store:     model.SubscriptionMarketX402,
			NetworkId: &other.networkId,
			Action:    model.PaymentReconcileActionSettledNotGranted,
			Evidence:  x402SettleOnceTestTransaction,
			Details:   x402SettledNotGrantedDetails(sku, settled, errX402SettleOnceTestGrantFailure),
		})
		connect.AssertEqual(tb, err, nil)

		run := x402ReconcileTestRun(false)
		run.now = server.NowUtc()
		_, err = reconcileX402(run, run.now)
		connect.AssertEqual(tb, err, nil)

		connect.AssertEqual(tb, x402SettleOnceDataBalances(tb, ctx, holder.networkId, x402SettleOnceTestTransaction), 1)
		connect.AssertEqual(tb, x402SettleOnceDataBalances(tb, ctx, other.networkId, x402SettleOnceTestTransaction), 0)
		// resolved, for support
		unresolved := model.GetUnresolvedSettledNotGrantedEventsInConn(nil, ctx, model.SubscriptionMarketX402, 100)
		for _, event := range unresolved {
			if event.Evidence == x402SettleOnceTestTransaction {
				tb.Fatalf("the payment granted to another network is still unresolved: %+v", event)
			}
		}
	})
}

// The grant failure the reconciler's event records.
var errX402SettleOnceTestGrantFailure = &X402PaymentError{Status: http.StatusBadGateway, Message: "synthetic grant failure"}
