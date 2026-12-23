package controller

// A pro.yml that lists data packs and gives data no duration
// (data_code.duration is zero) sells none of them, on any rail.
//
// Before, every rail quoted the packs. x402 settled the payment and granted
// data that ended as it started, with no error anywhere. The card, the coins,
// Solana Pay and Gamma took the payment and refused the credit, so the
// customer had paid and waited until pro.yml was fixed.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

const dataPackNotForSaleTestRefusal = "The 1 TiB data pack is not for sale."

// Sets the duration of data in the test's product spec, which
// installSyntheticPro puts back.
func dataPackTestSetDuration(duration time.Duration) {
	model.Pro().DataCodeDuration = duration
}

// The payment is an official client's for the 1 TiB pack, which buys the pack
// while data has a duration (TestX402V2PaymentIsVerifiedAndSettledInV2). With
// none it reaches no facilitator: it is neither verified nor settled.
func TestX402SellsNoDataPackWithoutADuration(t *testing.T) {
	installSyntheticPro(t)
	setup := newX402V2TestSetup(t)
	payment, _ := x402V2TestClientPayment(t)

	for _, duration := range []time.Duration{0, -time.Hour} {
		dataPackTestSetDuration(duration)

		_, err := X402Purchase(context.Background(), server.NewId(), payment, &X402PurchaseArgs{SkuId: X402SkuData1Tib}, x402PurchaseResource)
		for _, path := range []string{"/verify", "/settle"} {
			if n := len(setup.facilitator.receivedOn(path)); n != 0 {
				t.Fatalf("with a duration of %s the facilitator was asked to %s the payment %d time(s)", duration, path[1:], n)
			}
		}
		var paymentErr *X402PaymentError
		if !errorsAsX402PaymentError(err, &paymentErr) {
			t.Fatalf("with a duration of %s the purchase was answered %v, want a refusal", duration, err)
		}
		connect.AssertEqual(t, paymentErr.Status, http.StatusBadRequest)
		connect.AssertEqual(t, setup.grants.calls, 0)

		// no terms to pay, and nothing in the catalog but the Pro month
		if _, err := X402TermsFor(x402PurchaseResource, X402SkuData1Tib, ""); err == nil {
			t.Errorf("with a duration of %s the 1 TiB pack has terms", duration)
		}
		w := httptest.NewRecorder()
		X402SkusHandler(w, httptest.NewRequest(http.MethodGet, "/x402/skus", nil))
		catalog := struct {
			Skus []struct {
				SkuId string `json:"sku_id"`
			} `json:"skus"`
		}{}
		if err := json.Unmarshal(w.Body.Bytes(), &catalog); err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, len(catalog.Skus), 1)
		connect.AssertEqual(t, catalog.Skus[0].SkuId, X402SkuProMonth)
	}
}

// By card, signed in and on /pay/data/checkout, the pack is refused before a
// checkout session is made.
func TestCardSellsNoDataPackWithoutADuration(t *testing.T) {
	installSyntheticPro(t)
	dataPackTestSetDuration(0)
	cryptoTestHasAuthMethod(t, true)
	cryptoTestResetLimiters()

	result, err := StripeCreateCheckoutSession(&StripeCreateCheckoutSessionArgs{ItemId: StripeItemData1Tib}, solanaTestPaymentSession(server.NewId()))
	connect.AssertEqual(t, err, nil)
	if result.Error == nil {
		t.Fatalf("the checkout was not refused: %+v", result)
	}
	connect.AssertEqual(t, result.Error.Code, PurchaseErrorCodeItemUnavailable)
	connect.AssertEqual(t, result.Error.Message, dataPackNotForSaleTestRefusal)

	lineItems, errCode, errMessage := stripeDataPackLineItems(StripeItemData1Tib)
	connect.AssertEqual(t, len(lineItems), 0)
	connect.AssertEqual(t, errCode, PurchaseErrorCodeItemUnavailable)
	connect.AssertEqual(t, errMessage, dataPackNotForSaleTestRefusal)

	payData, err := PayDataCheckout(&PayDataCheckoutArgs{ItemId: StripeItemData1Tib}, session.Testing_CreateClientSession(context.Background(), nil))
	connect.AssertEqual(t, err, nil)
	if payData.Error == nil {
		t.Fatalf("/pay/data/checkout was not refused: %+v", payData)
	}
	connect.AssertEqual(t, payData.Error.Code, PurchaseErrorCodeItemUnavailable)
	connect.AssertEqual(t, payData.Error.Message, dataPackNotForSaleTestRefusal)
}

// No coin quotes the pack or makes an invoice or a Solana Pay intent for it,
// and no coin's catalog offers it.
func TestCryptoSellsNoDataPackWithoutADuration(t *testing.T) {
	installSyntheticPro(t)
	cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{
		model.CryptoAssetXmr: newFakeCryptoWallet(model.CryptoAssetXmr),
		model.CryptoAssetZec: newFakeCryptoWallet(model.CryptoAssetZec),
	})
	cryptoTestStandardRates(t)
	cryptoTestHasAuthMethod(t, true)
	clientSession := solanaTestPaymentSession(server.NewId())
	quoteOf := func(asset string) *CryptoPaymentQuoteResult {
		cryptoTestResetLimiters()
		quote, err := CryptoPaymentQuote(&CryptoPaymentQuoteArgs{Asset: asset, ItemId: StripeItemData1Tib}, clientSession)
		connect.AssertEqual(t, err, nil)
		return quote
	}
	// with a duration the pack is quoted
	connect.AssertEqual(t, quoteOf(model.CryptoAssetUsdcSolana).Error == nil, true)

	dataPackTestSetDuration(0)
	for _, asset := range []string{model.CryptoAssetUsdcSolana, model.CryptoAssetXmr, model.CryptoAssetZec} {
		quote := quoteOf(asset)
		if quote.Error == nil {
			t.Fatalf("%s quoted a pack: %+v", asset, quote)
		}
		connect.AssertEqual(t, quote.Error.Code, PurchaseErrorCodeItemUnavailable)
		connect.AssertEqual(t, quote.Error.Message, dataPackNotForSaleTestRefusal)

		cryptoTestResetLimiters()
		intent, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: asset, ItemId: StripeItemData1Tib}, clientSession)
		connect.AssertEqual(t, err, nil)
		if intent.Error == nil {
			t.Fatalf("%s made an invoice for a pack", asset)
		}
		connect.AssertEqual(t, intent.Error.Code, PurchaseErrorCodeItemUnavailable)

		cryptoTestResetLimiters()
		dataIntent, err := CreateDataCryptoPaymentIntent(&CreateDataCryptoPaymentIntentArgs{Asset: asset, ItemId: StripeItemData1Tib}, clientSession)
		connect.AssertEqual(t, err, nil)
		if dataIntent.Error == nil {
			t.Fatalf("%s made an invoice without sign-in for a pack", asset)
		}
		connect.AssertEqual(t, dataIntent.Error.Code, PurchaseErrorCodeItemUnavailable)

		connect.AssertEqual(t, cryptoPayConfigFunc().Asset(asset).SellsItem(StripeItemData1Tib), false)
	}
	connect.AssertEqual(t, cryptoPayKnownItems(), []string{})

	cryptoTestResetLimiters()
	solana, err := PayDataSolanaIntent(&PayDataSolanaIntentArgs{
		ItemId:      StripeItemData1Tib,
		NetworkName: "somenetwork",
		Reference:   "7Gk3sQx9pLmN2vB4cD6eF8hJ1kM5nP7rS9tU2wY4zA6B",
	}, session.Testing_CreateClientSession(context.Background(), nil))
	connect.AssertEqual(t, err, nil)
	if solana.Error == nil {
		t.Fatalf("a Solana Pay intent was not refused: %+v", solana)
	}
	connect.AssertEqual(t, solana.Error.Code, PurchaseErrorCodeItemUnavailable)
	connect.AssertEqual(t, solana.Error.Message, dataPackNotForSaleTestRefusal)
}

// Gamma makes no intent for a pack, and the biller charges no automatic
// top-up, though the account pays with gamma and its data has run out. Once
// data has a duration again, the next run tops up.
func TestGammaSellsNoDataPackWithoutADuration(t *testing.T) {
	installSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newGammaDbFixture(t)
		ctx := f.ctx
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "gammanoduration")
		f.run()

		// a pack bought as a code: the account pays with gamma, its deposit
		// holds more, and it has no data of its own
		intent := gammaDbIntent(t, clientSession, &CreateGammaPaymentIntentArgs{ItemId: StripeItemData1Tib, Delivery: model.CryptoDeliveryCode})
		if intent.Error != nil {
			t.Fatalf("the intent was refused: %+v", intent.Error)
		}
		hotkey := gammaTestAccount(t, intent.DepositHotkey)
		f.sim.setDeposit(hotkey, &gammaSimDeposit{coldkey: gammaTestAccount(t, gammaTestColdkey), balance: 20_000_000_000})
		f.run()
		f.sim.mine()
		f.run()
		connect.AssertEqual(t, gammaDbStatus(t, clientSession, intent).Status, gammaStatusPaid)
		balance := f.sim.deposit(hotkey).balance
		topups := func() int {
			return gammaDbCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'topup'`, networkId)
		}

		duration := model.Pro().DataCodeDuration
		dataPackTestSetDuration(0)
		f.autoNow()
		f.run()
		f.sim.mine()
		f.run()
		if n := topups(); n != 0 {
			t.Fatalf("the biller made %d top-up charge(s) for data with no duration", n)
		}
		connect.AssertEqual(t, f.sim.deposit(hotkey).balance, balance)

		refused := gammaDbIntent(t, clientSession, &CreateGammaPaymentIntentArgs{ItemId: StripeItemData1Tib})
		if refused.Error == nil {
			t.Fatalf("Gamma made an intent for a pack: %+v", refused)
		}
		connect.AssertEqual(t, refused.Error.Code, PurchaseErrorCodeItemUnavailable)
		connect.AssertEqual(t, refused.Error.Message, dataPackNotForSaleTestRefusal)
		terms, err := GammaTerms(clientSession)
		connect.AssertEqual(t, err, nil)
		for _, item := range terms.Items {
			connect.AssertEqual(t, item.ItemId, "")
		}
		// a claim as data waits too: what the hotkey spent stays claimable
		_, ok := gammaClaimDataBytes(7_000_000_000)
		connect.AssertEqual(t, ok, false)

		dataPackTestSetDuration(duration)
		f.autoNow()
		f.run()
		connect.AssertEqual(t, topups(), 1)
	})
}

// The last guard: a payment that settled anyway grants nothing while data has
// no duration, and is recorded settled_not_granted. The reconciler leaves it
// open until pro.yml has a duration, then grants it once, as bought.
func TestX402SettledDataWithoutADurationWaitsForTheReconciler(t *testing.T) {
	installSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := context.Background()
		previousStripe := x402StripeRecordEnabledFunc
		x402StripeRecordEnabledFunc = func() bool { return false }
		tb.Cleanup(func() { x402StripeRecordEnabledFunc = previousStripe })
		network := newX402SettleOnceTestNetwork(tb, ctx, "x402noduration")
		sku := &X402Sku{SkuId: X402SkuData1Tib, PriceUsd: 3, ByteCount: model.Tib, Kind: X402SkuKindData}
		settled := &X402SettleResponse{Success: true, Transaction: x402SettleOnceTestTransaction, Network: "base"}
		balanceCount := func() int {
			return x402SettleOnceDataBalances(tb, ctx, network.networkId, x402SettleOnceTestTransaction)
		}
		unresolvedCount := func() int {
			return len(model.GetUnresolvedSettledNotGrantedEventsInConn(nil, ctx, model.SubscriptionMarketX402, 100))
		}
		reconcile := func() *paymentReconcileRun {
			run := x402ReconcileTestRun(false)
			run.now = server.NowUtc()
			_, err := reconcileX402(run, run.now)
			connect.AssertEqual(tb, err, nil)
			return run
		}

		duration := model.Pro().DataCodeDuration
		dataPackTestSetDuration(0)
		err := x402GrantSettled(ctx, network.networkId, sku, settled, nil)
		if err == nil {
			tb.Fatalf("a payment bought data with no duration (%d balance(s))", balanceCount())
		}
		connect.AssertEqual(tb, balanceCount(), 0)
		connect.AssertEqual(tb, unresolvedCount(), 1)

		connect.AssertEqual(tb, reconcile().credited, 0)
		connect.AssertEqual(tb, balanceCount(), 0)
		connect.AssertEqual(tb, unresolvedCount(), 1)

		dataPackTestSetDuration(duration)
		connect.AssertEqual(tb, reconcile().credited, 1)
		connect.AssertEqual(tb, unresolvedCount(), 0)
		balances := model.GetActiveTransferBalances(ctx, network.networkId)
		connect.AssertEqual(tb, len(balances), 1)
		connect.AssertEqual(tb, balances[0].BalanceByteCount, model.Tib)
		connect.AssertEqual(tb, balances[0].EndTime.Sub(balances[0].StartTime), duration)

		// a retry of a payment that has its data is answered as granted, with
		// or without a duration now
		dataPackTestSetDuration(0)
		connect.AssertEqual(tb, x402GrantSettled(ctx, network.networkId, sku, settled, nil), nil)
		connect.AssertEqual(tb, balanceCount(), 1)
		connect.AssertEqual(tb, unresolvedCount(), 0)
	})
}
