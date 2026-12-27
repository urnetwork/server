// The compute credits item's refusals on POST /pay/crypto/intent that need no database (crypto_pay_compute.go; entry 23
// §48.8, D-TIER-14, Q-TIER-4, TIER-6): a compute tier is refused "credits only", a quantity is refused beside any other
// item and off the ledger's 1 to 20 steps, naming the $100 an invoice, the guest guard holds, and a binary that links
// no compute ledger sells none. The ledger's own rules and the credit are crypto_pay_compute_db_test.go's.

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

// The amount of a quantity of steps: $5 a step, 1 to 20 steps, nothing else.
func TestCryptoComputeAmountIsFiveDollarSteps(t *testing.T) {
	ledger := sidecarmodel.DefaultComputeLedgerSettings()
	for quantity := int64(1); quantity <= 20; quantity += 1 {
		amount, ok := cryptoComputeAmountNanoUsd(ledger, quantity)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, amount, quantity*5*sidecarmodel.ComputeCreditNanoUsd)
	}
	for _, quantity := range []int64{0, -1, 21, 100} {
		_, ok := cryptoComputeAmountNanoUsd(ledger, quantity)
		connect.AssertEqual(t, ok, false)
	}
	// an invoice's quantity reads back from its price
	intent := &model.CryptoPaymentIntent{Item: CryptoItemComputeCredits, PriceUsdNanoCents: model.UsdToNanoCents(25)}
	connect.AssertEqual(t, cryptoComputeQuantity(intent), int64(5))
	intent.Item = StripeItemData1Tib
	connect.AssertEqual(t, cryptoComputeQuantity(intent), int64(0))
	// a value credited is the ledger's nano-USD as it is: server's nano-cents are 10^9 to the dollar
	connect.AssertEqual(t, cryptoComputeCreditNanoUsd(model.UsdToNanoCents(25)), 25*sidecarmodel.ComputeCreditNanoUsd)
}

// Which names are a compute tier's, which crypto never buys: the tiers' product ids and any compute plan, never the
// credits item.
func TestCryptoComputeTierNames(t *testing.T) {
	for _, names := range [][2]string{{"compute.pro.monthly", ""}, {"compute.mini.monthly", ""}, {"", "compute.ultra.monthly"}, {"compute_pro", ""}} {
		connect.AssertEqual(t, cryptoNamesComputeTier(names[0], names[1]), true)
	}
	for _, names := range [][2]string{{"", CryptoItemComputeCredits}, {model.SolanaPlanYearly, ""}, {"", StripeItemData1Tib}} {
		connect.AssertEqual(t, cryptoNamesComputeTier(names[0], names[1]), false)
	}
}

// A purchase past a limit is told the limit and the most that works now, on the steps and at most what an invoice buys;
// with no room, the limit alone.
func TestCryptoComputeLimitRefusalOffersWhatWorksNow(t *testing.T) {
	ledger := sidecarmodel.DefaultComputeLedgerSettings()
	usd := sidecarmodel.ComputeCreditNanoUsd
	for name, c := range map[string]struct {
		reason   sidecarcontroller.ComputeLimitReason
		room     int64
		code     string
		offer    string
		quantity int64
	}{
		"a day's room":    {sidecarcontroller.ComputeLimitDailyLoad, 43 * usd, CryptoComputeErrorCodeDailyLimit, "$40 works now", 8},
		"past an invoice": {sidecarcontroller.ComputeLimitDailyLoad, 400 * usd, CryptoComputeErrorCodeDailyLimit, "$100 works now", 20},
		"a full day":      {sidecarcontroller.ComputeLimitDailyLoad, 0, CryptoComputeErrorCodeDailyLimit, "", 0},
		"the cap's room":  {sidecarcontroller.ComputeLimitBalanceCap, 5 * usd, CryptoComputeErrorCodeBalanceCap, "$5 works now", 1},
		"under one step":  {sidecarcontroller.ComputeLimitBalanceCap, 4 * usd, CryptoComputeErrorCodeBalanceCap, "", 0},
	} {
		code, message, quantity := cryptoComputeLimitRefusal(ledger, &sidecarcontroller.ComputePurchaseAnswer{
			Breaches: []*sidecarcontroller.ComputeLimitBreach{{Reason: c.reason, RoomNanoUsd: c.room}},
		})
		if code != c.code || quantity != c.quantity || strings.Contains(message, "works now") != (c.offer != "") || !strings.Contains(message, c.offer) {
			t.Errorf("%s: %s %q %d", name, code, message, quantity)
		}
	}
}

// TIER-6's refusals before any invoice: a Compute Pro plan in USDC is refused "credits only"; $105, a quantity of 21,
// and a quantity of 0 are refused naming the $100 an invoice; a quantity beside a data pack is refused; a legacy guest
// network buys no credits; and a binary that links no compute ledger sells none.
func TestCryptoComputeIntentRefusals(t *testing.T) {
	cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{model.CryptoAssetXmr: newFakeCryptoWallet(model.CryptoAssetXmr)})
	cryptoTestResetLimiters()
	t.Cleanup(cryptoTestResetLimiters)
	previous := cryptoComputeDeps
	cryptoComputeDeps = &ComputeStoreDeps{Active: func() bool { return false }}
	t.Cleanup(func() { cryptoComputeDeps = previous })
	clientSession := solanaTestPaymentSession(server.NewId())

	refusal := func(args *CreateCryptoPaymentIntentArgs) *CryptoPaymentError {
		t.Helper()
		result, err := CreateCryptoPaymentIntent(args, clientSession)
		connect.AssertEqual(t, err, nil)
		if result.Error == nil {
			t.Fatalf("%+v was not refused", args)
		}
		connect.AssertEqual(t, result.Status, (*CryptoPaymentStatusResult)(nil))
		connect.AssertEqual(t, result.IntentId, "")
		return result.Error
	}

	cryptoTestHasAuthMethod(t, true)
	for _, args := range []*CreateCryptoPaymentIntentArgs{
		{Asset: model.CryptoAssetXmr, Plan: "compute.pro.monthly"},
		{Asset: model.CryptoAssetXmr, ItemId: "compute.pro.monthly"},
		{Asset: model.CryptoAssetXmr, ItemId: "compute.mini.monthly", Quantity: 1},
	} {
		refused := refusal(args)
		connect.AssertEqual(t, refused.Code, PurchaseErrorCodePlanUnavailable)
		connect.AssertEqual(t, strings.Contains(refused.Message, "compute credits only"), true)
	}
	for _, quantity := range []int64{21, 0, -1} {
		refused := refusal(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, ItemId: CryptoItemComputeCredits, Quantity: quantity})
		connect.AssertEqual(t, refused.Code, PurchaseErrorCodeInvalidRequest)
		connect.AssertEqual(t, strings.Contains(refused.Message, "$100"), true)
	}
	connect.AssertEqual(t, refusal(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, ItemId: StripeItemData1Tib, Quantity: 2}).Code, PurchaseErrorCodeInvalidRequest)
	connect.AssertEqual(t, refusal(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, Plan: model.SolanaPlanYearly, Quantity: 2}).Code, PurchaseErrorCodeInvalidRequest)
	// a binary without the compute ledger
	connect.AssertEqual(t, refusal(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, ItemId: CryptoItemComputeCredits, Quantity: 5}).Code, PurchaseErrorCodeItemUnavailable)
	// the coin's kill switch comes first, whatever the item
	connect.AssertEqual(t, refusal(&CreateCryptoPaymentIntentArgs{Asset: "ltc", ItemId: CryptoItemComputeCredits, Quantity: 5}).Code, PurchaseErrorCodeInvalidRequest)

	// a legacy guest network buys no credits
	cryptoTestHasAuthMethod(t, false)
	connect.AssertEqual(t, refusal(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, ItemId: CryptoItemComputeCredits, Quantity: 5}).Code, PurchaseErrorCodeGuestSignInRequired)

	// without sign-in, compute credits are no data pack
	result, err := CreateDataCryptoPaymentIntent(&CreateDataCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, ItemId: CryptoItemComputeCredits, NetworkName: "someone"}, clientSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.Error != nil && result.Error.Code == PurchaseErrorCodeItemUnavailable, true)
}

// Where the network keeps its own storage, compute credit takes the person's own sign-in: a device's token and a key are
// refused before anything is priced, and everything else sells as before.
func TestCryptoComputeIntentTakesThePersonsSignInWhereTheNetworkKeepsItsStorage(t *testing.T) {
	cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{model.CryptoAssetXmr: newFakeCryptoWallet(model.CryptoAssetXmr)})
	cryptoTestResetLimiters()
	t.Cleanup(cryptoTestResetLimiters)
	deps, ownStorage := cryptoComputeDeps, cryptoComputeNetworkOwnStorage
	cryptoComputeDeps = &ComputeStoreDeps{Active: func() bool { return false }}
	t.Cleanup(func() { cryptoComputeDeps, cryptoComputeNetworkOwnStorage = deps, ownStorage })
	cryptoTestHasAuthMethod(t, true)
	keyId := server.NewId()
	for name, edit := range map[string]func(clientSession *session.ClientSession){
		"the person": nil,
		"a device": func(clientSession *session.ClientSession) {
			clientSession.ByJwt = clientSession.ByJwt.Client(server.NewId(), server.NewId())
		},
		"a key":           func(clientSession *session.ClientSession) { clientSession.ApiKeyAuthenticated = true },
		"a key's sign-in": func(clientSession *session.ClientSession) { clientSession.ByJwt.ApiKeyId = &keyId },
	} {
		for _, own := range []bool{true, false} {
			cryptoComputeNetworkOwnStorage = func(ctx context.Context, networkId server.Id) bool { return own }
			clientSession := solanaTestPaymentSession(server.NewId())
			if edit != nil {
				edit(clientSession)
			}
			result, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, ItemId: CryptoItemComputeCredits, Quantity: 5}, clientSession)
			// past the refusal it is the ledger that this binary lacks
			code := PurchaseErrorCodeItemUnavailable
			if own && edit != nil {
				code = PurchaseErrorCodeMayNotBuy
			}
			if err != nil || result == nil || result.Error == nil || result.Error.Code != code {
				t.Errorf("%s, own storage %v: %+v, %v", name, own, result, err)
			}
		}
	}
}

// One slot may never hand out an invoice of another quantity, even if it
// was inserted between the quote and the create.
func TestCryptoComputeInvoiceReuseNeedsTheSameQuantity(t *testing.T) {
	request := &cryptoIntentRequest{item: CryptoItemComputeCredits, priceUsd: 25}
	open := &model.CryptoPaymentIntent{PriceUsdNanoCents: model.UsdToNanoCents(25)}
	if !cryptoSamePurchase(open, request) {
		t.Fatal("same quantity was refused")
	}
	request.priceUsd = 20
	if cryptoSamePurchase(open, request) {
		t.Fatal("handed out an invoice with a different quantity")
	}
}
