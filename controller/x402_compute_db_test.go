//go:build sidecar_pending

package controller

// Compute credits over x402 on the private stack's PostgreSQL and Redis (x402_compute.go; entry 23 §48.8, Q-TIER-5,
// QD-1892, TIER-6's "Also"): a $5 payment settled through the fake CDP facilitator is one purchase lot, market x402,
// named by the settlement's transaction, credited to the caller's network; the agent's retry of the same payment, which
// the facilitator settles to the same transaction, credits nothing more; sales closed and the $1,500 daily load refuse a
// purchase before the facilitator is asked, while no new-account limit binds it. Under -tags sidecar_pending, since
// the ledger's tables are MG-C1's.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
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
