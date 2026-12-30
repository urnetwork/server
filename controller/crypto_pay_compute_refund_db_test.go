//go:build sidecar_pending

// The public invoice API against the synthetic wallet and private compute ledger.
// Only a new invoice's creator can opt in to a refund code and recover it while open.
package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Sell credits to a test network's person through the ordinary invoice path. The network has no plan and so keeps its
// own storage, where a device's token buys no credit (cryptoComputeNeedsPersonsSignIn): the session is the person's.
func testCryptoComputeBuyer(t testing.TB, ctx context.Context, name string) *session.ClientSession {
	t.Helper()
	testComputeSpendableOnce.Do(func() {
		sidecarcontroller.RegisterComputeSpendableService("controller_test_spendable", testComputeSpendableSale)
	})
	networkId, _, client := cryptoDbTestNetwork(t, ctx, name)
	client.ByJwt.ClientId = nil
	testComputeSpendableSale.open(networkId)
	return client
}

// Require a usable invoice without writing its buyer's credentials to a failure.
func testCryptoComputeInvoice(t testing.TB, client *session.ClientSession, args *CreateCryptoPaymentIntentArgs) *CryptoPaymentIntentResult {
	t.Helper()
	result, err := CreateCryptoPaymentIntent(args, client)
	if err != nil || result == nil || result.Error != nil || result.Status == nil || result.StatusToken == "" {
		if err == nil && result != nil && result.Error != nil {
			t.Fatalf("compute invoice was refused: %s", result.Error.Code)
		}
		t.Fatal("compute invoice was refused or incomplete")
	}
	connect.AssertEqual(t, result.ItemId, CryptoItemComputeCredits)
	connect.AssertEqual(t, result.Quantity, args.Quantity)
	connect.AssertEqual(t, result.Status.Quantity, args.Quantity)
	return result
}

// Reuse issues a fresh read token. Only the original token may recover the code.
func testCryptoComputeReused(t testing.TB, client *session.ClientSession, first, again *CryptoPaymentIntentResult) {
	t.Helper()
	if first.IntentId != again.IntentId || first.StatusToken == again.StatusToken {
		t.Fatal("expected the original invoice with a new status token")
	}
	if again.RefundCode != "" || again.Status.RefundCode != "" {
		t.Fatal("reused invoice exposed a refund code")
	}
	for _, invoice := range []*CryptoPaymentIntentResult{first, again} {
		status, err := CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: invoice.IntentId, StatusToken: invoice.StatusToken}, client)
		if err != nil || status == nil || status.Error != nil || status.Status != CryptoPaymentStatusPending || status.RefundCode != invoice.RefundCode {
			t.Fatal("open compute status did not preserve the creator's choice")
		}
	}
}

// Exercise all three wire choices and their consequences after a final payment.
func TestCryptoComputeInvoiceRefundChoice(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		store := testCryptoComputeLedger(t)
		wallet, task := cryptoUnlinkTestRail(t, ctx)
		for _, c := range []struct {
			name  string
			field string
			shows bool
		}{
			{"omitted", "", false},
			{"hidden", `, "shows_refund_code": false`, false},
			{"shown", `, "shows_refund_code": true`, true},
		} {
			client := testCryptoComputeBuyer(t, ctx, "computerefund"+c.name)
			body := `{"asset":"xmr", "item_id":"compute_credits", "quantity":2` + c.field + "}"
			args := cryptoUnlinkedAtCreditTestArgs[CreateCryptoPaymentIntentArgs](t, body)
			first := testCryptoComputeInvoice(t, client, args)
			if (first.RefundCode != "") != c.shows || first.Status.RefundCode != first.RefundCode ||
				c.shows && !strings.HasPrefix(first.RefundCode, model.CryptoRefundCodePrefix) {
				t.Fatalf("%s: compute invoice ignored the buyer's refund code choice", c.name)
			}
			args.ShowsRefundCode = !c.shows
			testCryptoComputeReused(t, client, first, testCryptoComputeInvoice(t, client, args))

			id := server.RequireParseId(first.IntentId)
			cryptoUnlinkedAtCreditTestPay(t, ctx, wallet, task, id, "tx-compute-refund-"+c.name, 990)
			paid := model.GetCryptoPaymentIntent(ctx, id)
			if (paid.UnlinkedAt != nil) != c.shows || (paid.NetworkId == nil) != c.shows || len(paid.RefundSecret) != 0 {
				t.Fatalf("%s: unexpected links or retained refund secret after final payment", c.name)
			}
			status, err := CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: first.IntentId, StatusToken: first.StatusToken}, client)
			if err != nil || status == nil || status.Error != nil || status.RefundCode != "" || status.CreditedAt == nil {
				t.Fatalf("%s: expected paid status without a code", c.name)
			}
			lot := store.lot(sidecarmodel.ComputeMarketCrypto, first.IntentId)
			if (lot == nil) != c.shows {
				t.Fatalf("%s: wrong compute lot linkage", c.name)
			}
			target := CryptoRefundTarget{IntentId: &id}
			if c.shows {
				byId, err := CryptoOperatorPlanRefund(ctx, target, cryptoRefundTestPayout, "")
				if err != nil || byId.RefusalError() != errCryptoRefundNeedsCode {
					t.Fatal("unlinked purchase did not require its refund code")
				}
				target = CryptoRefundTarget{RefundCode: first.RefundCode}
			}
			plan, err := CryptoOperatorPlanRefund(ctx, target, cryptoRefundTestPayout, "")
			if err != nil || plan.State != CryptoRefundStateRefund || plan.Kind != cryptoRefundKindCompute || plan.PastUnlink != c.shows {
				t.Fatalf("%s: the buyer's original refund path was lost", c.name)
			}
		}
	})
}

// Force a winning insert after the second request's open-invoice lookup and
// before its insert. The losing request must never see the winner's code.
func TestCryptoComputeInvoiceConcurrentReuse(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		testCryptoComputeLedger(t)
		cryptoUnlinkTestRail(t, ctx)
		client := testCryptoComputeBuyer(t, ctx, "computerefundrace")
		args := &CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, ItemId: CryptoItemComputeCredits, Quantity: 2, ShowsRefundCode: true}
		insert := cryptoCreateIntentWithAddress
		defer func() { cryptoCreateIntentWithAddress = insert }()
		var winner *CryptoPaymentIntentResult
		cryptoCreateIntentWithAddress = func(ctx context.Context, intent *model.CryptoPaymentIntent, reuse *model.CryptoPaymentIntentReuse) (*model.CryptoPaymentIntent, error) {
			cryptoCreateIntentWithAddress = insert
			winner = testCryptoComputeInvoice(t, client, args)
			return insert(ctx, intent, reuse)
		}
		other := testCryptoComputeInvoice(t, client, args)
		if winner == nil || winner.RefundCode == "" {
			t.Fatal("the winning opted-in compute invoice has no refund code")
		}
		testCryptoComputeReused(t, client, winner, other)
	})
}
