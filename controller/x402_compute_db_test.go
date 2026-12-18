//go:build sidecar_pending

// Compute credits over x402 on the private stack's PostgreSQL and Redis (x402_compute.go; entry 23 §48.8, Q-TIER-5,
// QD-1892, TIER-6's "Also"): a $5 payment settled through the fake CDP facilitator is one purchase lot, market x402,
// named by the settlement's transaction, credited to the caller's network; the agent's retry of the same payment, which
// the facilitator settles to the same transaction, credits nothing more; sales closed and the $1,500 daily load refuse a
// purchase before the facilitator is asked, while no new-account limit binds it. Under -tags sidecar_pending, since
// the ledger's tables are MG-C1's.

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// The recorded official-client payment, its Base term's amount made usd dollars.
func testX402ComputePayment(t testing.TB, usd int64) string {
	_, decoded := x402V2TestClientPayment(t)
	payment := x402V2TestCopy(t, decoded)
	amount := fmt.Sprintf("%d", usd*1_000_000)
	payment["accepted"].(map[string]any)["amount"] = amount
	payment["payload"].(map[string]any)["authorization"].(map[string]any)["value"] = amount
	return x402V2TestPayment(t, payment)
}

// Replaying the same payment must credit the ledger once.
func TestX402ComputeCreditsCreditOnceOnTheLedger(t *testing.T) {
	setup := newX402V2TestSetup(t)
	testX402ComputeListed(t, setup, true)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		store := newTestComputeStoreEnv(t)
		previous := x402ComputeDeps
		x402ComputeDeps = store.deps
		t.Cleanup(func() { x402ComputeDeps = previous })
		testComputeSpendableOnce.Do(func() {
			sidecarcontroller.RegisterComputeSpendableService("controller_test_spendable", testComputeSpendableSale)
		})
		networkId, _, _ := cryptoDbTestNetwork(t, ctx, "x402computeonce")
		payment := testX402ComputePayment(t, 5)
		purchase := &X402PurchaseArgs{SkuId: X402SkuComputeCredits, Quantity: 1}

		// sales closed until a service the network may use can spend: refused before the facilitator
		verified := len(setup.facilitator.receivedOn("/verify"))
		_, err := X402Purchase(ctx, networkId, payment, purchase, x402PurchaseResource)
		paymentError := &X402PaymentError{}
		if !errors.As(err, &paymentError) || paymentError.Reason != CryptoComputeErrorCodeSalesClosed {
			t.Fatalf("closed sales: %v", err)
		}
		connect.AssertEqual(t, len(setup.facilitator.receivedOn("/verify")), verified)
		testComputeSpendableSale.open(networkId)

		result, err := X402Purchase(ctx, networkId, payment, purchase, x402PurchaseResource)
		if err != nil {
			t.Fatalf("the purchase failed: %v (facilitator saw %s)", err, x402CdpTestDescribe(setup.facilitator.received()))
		}
		connect.AssertEqual(t, result.Complete, true)
		connect.AssertEqual(t, result.SkuId, X402SkuComputeCredits)
		lot := store.lot(sidecarmodel.ComputeMarketX402, result.Transaction)
		if lot == nil {
			t.Fatal("no x402 lot named by the settlement's transaction")
		}
		connect.AssertEqual(t, lot.Kind, sidecarmodel.ComputeLotKindPurchase)
		connect.AssertEqual(t, lot.NetworkId.String(), networkId.String())
		connect.AssertEqual(t, lot.AmountNanoUsd, 5*sidecarmodel.ComputeCreditNanoUsd)
		connect.AssertEqual(t, lot.ExpireTime, (*time.Time)(nil))
		connect.AssertEqual(t, store.credited(networkId), float64(5))

		// the agent's retry of the same payment settles to the same transaction and credits nothing more
		again, err := X402Purchase(ctx, networkId, payment, purchase, x402PurchaseResource)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.Transaction, result.Transaction)
		connect.AssertEqual(t, store.credited(networkId), float64(5))
		connect.AssertEqual(t, store.count(`SELECT count(*) FROM compute_lot WHERE network_id = $1`, networkId), int64(1))

		// No other network can claim the same settlement, even when
		// another device repeats the exact signed payment.
		other, _, _ := cryptoDbTestNetwork(t, ctx, "x402computeother")
		settle := &X402SettleResponse{Success: true, Transaction: result.Transaction}
		err = x402GrantComputeCredits(ctx, other, &X402Sku{SkuId: X402SkuComputeCredits, Quantity: 1}, settle)
		connect.AssertEqual(t, errors.Is(err, errX402SettleTransactionUsed), true)
		err = x402GrantComputeCredits(ctx, networkId, &X402Sku{SkuId: X402SkuComputeCredits, Quantity: 2}, settle)
		connect.AssertEqual(t, errors.Is(err, errX402SettleTransactionUsed), true)
		connect.AssertEqual(t, store.count(`SELECT count(*) FROM compute_lot WHERE network_id = $1`, other), int64(0))

		// no new-account limit binds x402: a new network's $100 more today, past a card's $100, is quoted
		ledger := sidecarmodel.DefaultComputeLedgerSettings()
		_, err = sidecarcontroller.ComputeCreditLot(store.env, ctx, ledger, &sidecarcontroller.ComputeCreditRequest{
			NetworkId: networkId, Kind: sidecarmodel.ComputeLotKindPurchase, Market: sidecarmodel.ComputeMarketX402,
			MarketRef: "0xsynthetic-x402-0", AmountNanoUsd: 100 * sidecarmodel.ComputeCreditNanoUsd,
		})
		connect.AssertEqual(t, err, nil)
		sku, err := x402ComputePurchaseSku(ctx, networkId, 20)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, sku.PriceUsd, float64(100))

		// the $1,500 daily load binds the next payment, refused before the facilitator is asked
		for i := 1; i < 15; i += 1 {
			_, err := sidecarcontroller.ComputeCreditLot(store.env, ctx, ledger, &sidecarcontroller.ComputeCreditRequest{
				NetworkId: networkId, Kind: sidecarmodel.ComputeLotKindPurchase, Market: sidecarmodel.ComputeMarketX402,
				MarketRef: fmt.Sprintf("0xsynthetic-x402-%d", i), AmountNanoUsd: 100 * sidecarmodel.ComputeCreditNanoUsd,
			})
			connect.AssertEqual(t, err, nil)
		}
		verified = len(setup.facilitator.receivedOn("/verify"))
		_, err = X402Purchase(ctx, networkId, payment, purchase, x402PurchaseResource)
		paymentError = &X402PaymentError{}
		if !errors.As(err, &paymentError) || paymentError.Status != http.StatusForbidden || !strings.Contains(paymentError.Message, "$1500") {
			t.Fatalf("past the daily load: %v", err)
		}
		connect.AssertEqual(t, len(setup.facilitator.receivedOn("/verify")), verified)
	})
}

// A device can present only its own, unspent count. A concurrent repeat
// reaches no facilitator, and a payment refused at verify releases its count.
func TestX402ComputeDeviceRequiresOneMatchingBudgetCount(t *testing.T) {
	setup := newX402V2TestSetup(t)
	testX402ComputeListed(t, setup, true)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		previous := x402ComputeDeps
		x402ComputeDeps = store.deps
		tb.Cleanup(func() { x402ComputeDeps = previous })
		testComputeSpendableOnce.Do(func() {
			sidecarcontroller.RegisterComputeSpendableService("controller_test_spendable", testComputeSpendableSale)
		})
		ctx := store.ctx
		networkId, _, _ := cryptoDbTestNetwork(tb, ctx, "x402device")
		testComputeSpendableSale.open(networkId)
		payment := testX402ComputePayment(tb, 5)
		ledger := sidecarmodel.DefaultComputeLedgerSettings()
		clientId, sidecarId, agentId := server.NewId(), server.NewId(), server.NewId()
		budgets := func(ctx context.Context, subjects *sidecarcontroller.ComputeBudgetSubjects) ([]*sidecarmodel.ComputeBudgetLine, error) {
			return sidecarmodel.ComputeDefaultBudgetLines(ledger, &sidecarmodel.ComputeBudgetCaller{SidecarId: subjects.SidecarId, AgentId: subjects.AgentId})
		}
		lines, err := budgets(ctx, &sidecarcontroller.ComputeBudgetSubjects{SidecarId: sidecarId, AgentId: &agentId})
		if err != nil {
			tb.Fatal(err)
		}
		take := func(signature string) server.Id {
			tb.Helper()
			if _, err := sidecarcontroller.ComputeRebuild(store.env, ctx, ledger, networkId, budgets); err != nil {
				tb.Fatal(err)
			}
			topupId := sidecar.ComputeX402TopupId(networkId, signature)
			answer, err := sidecarmodel.ComputeX402Topup(store.env, ctx, ledger, &sidecarmodel.ComputeX402TopupRequest{
				NetworkId: networkId, ClientId: clientId, SidecarId: sidecarId, AgentId: agentId, TopupId: topupId, Quantity: 1, Lines: lines,
			})
			if err != nil || answer.Outcome != sidecarmodel.ComputeHoldTaken {
				tb.Fatalf("budget count %+v %v", answer, err)
			}
			return topupId
		}
		ask := &X402PurchaseArgs{SkuId: X402SkuComputeCredits, Quantity: 1}
		assertRefusal := func(client server.Id, signature string, quantity int64) {
			tb.Helper()
			_, err := x402ComputeDevicePurchase(ctx, networkId, client, signature, &X402PurchaseArgs{SkuId: X402SkuComputeCredits, Quantity: quantity}, nil)
			var refusal *X402PaymentError
			if !errors.As(err, &refusal) || refusal.Status != http.StatusForbidden {
				tb.Fatalf("wrong approval accepted or wrong refusal %v", err)
			}
		}
		assertRefusal(clientId, payment, 1)
		bad := take("malformed")
		if _, err := x402ComputeDevicePurchase(ctx, networkId, clientId, "malformed", ask, nil); err == nil {
			tb.Fatal("malformed payment succeeded")
		}
		if op, err := sidecarmodel.ComputeOpGet(store.env, ctx, networkId, bad); err != nil || op.State != sidecarmodel.ComputeOpStateVoid {
			tb.Fatalf("rejection kept its budget %v %v", op, err)
		}
		guest := take("guest")
		if _, err := x402ComputeDevicePurchase(ctx, networkId, clientId, "guest", ask, &X402PaymentError{Status: http.StatusForbidden}); err == nil {
			tb.Fatal("guest accepted")
		}
		if op, err := sidecarmodel.ComputeOpGet(store.env, ctx, networkId, guest); err != nil || op.State != sidecarmodel.ComputeOpStateVoid {
			tb.Fatalf("guest refusal kept its budget %v %v", op, err)
		}
		paid := take(payment)
		assertRefusal(server.NewId(), payment, 1)
		assertRefusal(clientId, payment, 2)
		assertRefusal(clientId, "different", 1)
		if len(setup.facilitator.receivedOn("/verify")) != 0 {
			tb.Fatal("unapproved request reached verify")
		}
		results := make(chan error, 2)
		for range cap(results) {
			go func() {
				_, err := x402ComputeDevicePurchase(ctx, networkId, clientId, payment, ask, nil)
				results <- err
			}()
		}
		first, second := <-results, <-results
		if (first == nil) == (second == nil) {
			tb.Fatalf("want one success, got %v and %v", first, second)
		}
		assertRefusal(clientId, payment, 1)
		if len(setup.facilitator.receivedOn("/settle")) != 1 || store.credited(networkId) != 5 {
			tb.Fatal("one payment must settle and credit once")
		}
		if op, err := sidecarmodel.ComputeOpGet(store.env, ctx, networkId, paid); err != nil || op.State != sidecarmodel.ComputeOpStateApplied {
			tb.Fatalf("a replay undid the budget %v %v", op, err)
		}
	})
}
