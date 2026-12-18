// Compute credits over x402, hermetic (x402_compute.go; entry 23 §48.8, Q-TIER-5, QD-1892, TIER-6's "Also"): the sku is
// in the catalog only where x402.yml lists it and the binary links the ledger; a purchase off the $5 steps, of an
// unlisted sku or with no ledger is refused before the facilitator is asked; and a payment settled but not credited is
// left by the reconciliation run to X402ComputeLotSweep, which credits it once. The fake facilitator and event table
// are x402_v2_test.go's and x402_settled_not_granted_test.go's; the ledger's own credit is
// x402_compute_db_test.go's, on the private stack.

package controller

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Lists compute_credits in the setup's x402.yml, and links the ledger as active says, until the test ends.
func testX402ComputeListed(t testing.TB, setup *x402V2TestSetup, active bool) {
	c := *setup.config
	c.Skus = map[string]x402SkuConfig{}
	for skuId, sku := range setup.config.Skus {
		c.Skus[skuId] = sku
	}
	c.Skus[X402SkuComputeCredits] = x402SkuConfig{}
	SetX402Config(&c)
	t.Cleanup(func() { SetX402Config(setup.config) })
	testX402ComputeActive(t, active)
}

// The ledger linked or not, every other dep the process's own, until the test ends.
func testX402ComputeActive(t testing.TB, active bool) {
	previous := x402ComputeDeps
	x402ComputeDeps = &ComputeStoreDeps{Active: func() bool { return active }}
	t.Cleanup(func() { x402ComputeDeps = previous })
}

// The catalog's compute_credits sku, nil for none.
func testX402ComputeCatalogSku() *X402Sku {
	for _, sku := range X402Skus() {
		if sku.SkuId == X402SkuComputeCredits {
			return sku
		}
	}
	return nil
}

// Require both a listed product and a linked compute service to sell credits.
func TestX402ComputeCreditsSoldOnlyWhenListedAndLinked(t *testing.T) {
	setup := newX402V2TestSetup(t)
	testX402ComputeActive(t, true)
	connect.AssertEqual(t, testX402ComputeCatalogSku(), (*X402Sku)(nil))

	testX402ComputeListed(t, setup, false)
	connect.AssertEqual(t, testX402ComputeCatalogSku(), (*X402Sku)(nil))

	testX402ComputeListed(t, setup, true)
	sku := testX402ComputeCatalogSku()
	if sku == nil {
		t.Fatal("compute_credits is listed and linked but not in the catalog")
	}
	connect.AssertEqual(t, sku.PriceUsd, float64(5))
	connect.AssertEqual(t, sku.Amount, "5000000")
	connect.AssertEqual(t, sku.Quantity, int64(1))
	connect.AssertEqual(t, sku.QuantityMax, int64(20))
	connect.AssertEqual(t, sku.Pro, false)
	connect.AssertEqual(t, sku.ByteCount, model.ByteCount(0))

	// the terms for 20 steps quote $100 on every network, never the catalog's $5
	twenty := x402ComputeSkuForConfig(X402(), 20)
	terms, err := x402TermsForSkuConfig(X402(), x402PurchaseResource, twenty, "")
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, twenty.Description, "URnetwork compute credits, $100")
	for _, accept := range terms.V2.Accepts {
		connect.AssertEqual(t, accept.Amount, "100000000")
	}
	connect.AssertEqual(t, x402ComputeSkuForConfig(X402(), 21), (*X402Sku)(nil))
}

// Reject invalid purchases before sending a request to the facilitator.
func TestX402ComputePurchaseRefusalsReachNoFacilitator(t *testing.T) {
	setup := newX402V2TestSetup(t)
	payment, _ := x402V2TestClientPayment(t)
	refused := func(purchase *X402PurchaseArgs, status int, text string) {
		t.Helper()
		_, err := X402Purchase(context.Background(), server.NewId(), payment, purchase, x402PurchaseResource)
		paymentError := &X402PaymentError{}
		if !errors.As(err, &paymentError) {
			t.Fatalf("%+v: %v, want an x402 payment error", purchase, err)
		}
		connect.AssertEqual(t, paymentError.Status, status)
		if !strings.Contains(paymentError.Message, text) {
			t.Fatalf("%+v: %q, want it to say %q", purchase, paymentError.Message, text)
		}
		connect.AssertEqual(t, paymentError.QuotedTerms(), (*X402Terms)(nil))
	}

	// not listed in x402.yml
	testX402ComputeActive(t, true)
	refused(&X402PurchaseArgs{SkuId: X402SkuComputeCredits}, http.StatusBadRequest, "unknown x402 sku: compute_credits")

	// listed, but this binary links no ledger
	testX402ComputeListed(t, setup, false)
	refused(&X402PurchaseArgs{SkuId: X402SkuComputeCredits, Quantity: 1}, http.StatusServiceUnavailable, "not available yet")

	// off the steps: $105 and less than one step, naming the steps and the $100 a payment
	testX402ComputeListed(t, setup, true)
	for _, quantity := range []int64{21, -1} {
		refused(&X402PurchaseArgs{SkuId: X402SkuComputeCredits, Quantity: quantity}, http.StatusBadRequest, "steps of $5, quantity 1 to 20: $5 to $100")
	}

	// every other sku is sold one at a time
	refused(&X402PurchaseArgs{SkuId: X402SkuData1Tib, Quantity: 2}, http.StatusBadRequest, "one at a time")

	for _, path := range []string{"/verify", "/settle"} {
		connect.AssertEqual(t, len(setup.facilitator.receivedOn(path)), 0)
	}
	connect.AssertEqual(t, len(setup.grants.granted), 0)
}

// A compute payment whose credit fails after settlement is recorded settled_not_granted with its steps; the
// reconciliation run, on its pinned session, leaves it alone; the sweep after the run credits it once and resolves it.
func TestX402ComputeSettledNotGrantedIsSweptOnce(t *testing.T) {
	table, grants := installX402SettledNotGrantedFakes(t)
	testX402ComputeActive(t, true)
	previousList := x402ComputeListUnresolved
	previousGrant := x402GrantComputeCreditsFunc
	t.Cleanup(func() {
		x402ComputeListUnresolved = previousList
		x402GrantComputeCreditsFunc = previousGrant
	})
	x402ComputeListUnresolved = table.unresolved
	credited := map[string]int64{}
	var creditErr error = errors.New("the ledger is unreachable")
	calls := 0
	x402GrantComputeCreditsFunc = func(_ context.Context, _ server.Id, sku *X402Sku, settleResponse *X402SettleResponse) error {
		calls += 1
		if creditErr != nil {
			return creditErr
		}
		if _, ok := credited[settleResponse.Transaction]; !ok {
			credited[settleResponse.Transaction] = sku.Quantity
		}
		return nil
	}

	ctx := context.Background()
	networkId := server.NewId()
	transaction := "0xcompute-settled-not-granted"
	sku := &X402Sku{SkuId: X402SkuComputeCredits, PriceUsd: 10, Amount: "10000000", Quantity: 2, QuantityMax: 20}
	err := x402GrantSettled(ctx, networkId, sku, &X402SettleResponse{Success: true, Transaction: transaction, Network: "base"}, nil)
	if err == nil {
		t.Fatal("a failed credit after settlement answered no error")
	}
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionSettledNotGranted, transaction, false), 1)
	recorded := table.unresolved(ctx, 10)
	connect.AssertEqual(t, len(recorded), 1)
	connect.AssertEqual(t, recorded[0].Details["quantity"], float64(2))

	// the run, on its pinned session, credits no compute payment and records nothing for it
	creditErr = nil
	callsBefore := calls
	_, err = reconcileX402(x402ReconcileTestRun(false), time.Time{})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, calls, callsBefore)
	connect.AssertEqual(t, grants.calls, 0)
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionCredited, transaction, false), 0)

	// the sweep after it credits the two steps once
	result := X402ComputeLotSweep(ctx)
	connect.AssertEqual(t, result.Credited, 1)
	connect.AssertEqual(t, result.Errors, 0)
	connect.AssertEqual(t, credited[transaction], int64(2))
	connect.AssertEqual(t, table.count(model.PaymentReconcileActionCredited, transaction, false), 1)

	again := X402ComputeLotSweep(ctx)
	connect.AssertEqual(t, again.Credited, 0)
	connect.AssertEqual(t, calls, callsBefore+1)
}

// The device entry keeps the general payment handler's other products,
// receipt addresses, networks and legacy header off the device route.
func TestX402ComputeDeviceArguments(t *testing.T) {
	one := &X402PurchaseArgs{SkuId: X402SkuComputeCredits, Quantity: 1}
	if !x402ComputeDeviceArgs(one, nil) {
		t.Fatal("valid quote refused")
	}
	for _, purchase := range []*X402PurchaseArgs{
		{SkuId: "other", Quantity: 1},
		{SkuId: X402SkuComputeCredits, Quantity: 0},
		{SkuId: X402SkuComputeCredits, Quantity: 21},
		{SkuId: X402SkuComputeCredits, Quantity: 1, Email: "test@example.invalid"},
		{SkuId: X402SkuComputeCredits, Quantity: 1, Network: "other"},
	} {
		if x402ComputeDeviceArgs(purchase, nil) {
			t.Errorf("device could quote %+v", purchase)
		}
	}
	for _, header := range []http.Header{{"X-Payment": {"legacy"}}, {"Payment-Signature": {"first", "second"}}} {
		if x402ComputeDeviceArgs(one, header) {
			t.Fatal("ambiguous payment was accepted")
		}
	}
}

// A device can name only the compute product and quantity, each once.
func TestX402ComputeDeviceBody(t *testing.T) {
	for _, body := range []string{
		`{"sku_id":"compute_credits","quantity":1}`,
		`{"quantity":1, "sku_id":"compute_credits"}`,
	} {
		purchase := &X402PurchaseArgs{}
		if !x402ComputeDeviceBody([]byte(body), purchase) || purchase.SkuId != X402SkuComputeCredits || purchase.Quantity != 1 {
			t.Fatalf("did not read %q", body)
		}
	}
	for _, body := range []string{
		`{"sku_id":"compute_credits","quantity":1,"quantity":2}`,
		`{"sku_id":"compute_credits","quantity":1,"network_id":"other"}`,
		`{"sku_id":"compute_credits","quantity":1,"email":""}`,
		`{"sku_id":"compute_credits","quantity":1}{}`,
		`{"sku_id":"compute_credits"}`,
		`{"quantity":1}`,
	} {
		if x402ComputeDeviceBody([]byte(body), &X402PurchaseArgs{}) {
			t.Fatalf("accepted %q", body)
		}
	}
}
