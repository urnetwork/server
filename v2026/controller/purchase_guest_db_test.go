package controller

// A guest pays first and adds a sign-in after (purchase_guest.go), against the
// database: a real legacy guest network, with no row in any auth table and a
// refreshed jwt that no longer carries GuestMode. Every purchase used to answer it
// guest_sign_in_required. Needs the test database and redis
// (server.DefaultTestEnv).

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

type purchaseGuestDbNetwork struct {
	networkId     server.Id
	userId        server.Id
	networkName   string
	clientSession *session.ClientSession
}

func newPurchaseGuestDbNetwork(t testing.TB, ctx context.Context) *purchaseGuestDbNetwork {
	networkId := server.NewId()
	userId := server.NewId()
	model.Testing_CreateLegacyGuestNetwork(ctx, networkId, userId)
	networkName := "g" + networkId.String()
	return &purchaseGuestDbNetwork{
		networkId:   networkId,
		userId:      userId,
		networkName: networkName,
		clientSession: session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId:   networkId,
			UserId:      userId,
			NetworkName: networkName,
		}),
	}
}

// Asks for userAuth as the guest's sign-in, as the apps do.
func (self *purchaseGuestDbNetwork) addAuth(t testing.TB, userAuth string) *model.AddAuthMethodError {
	password := "SomeValidPassword123!"
	result, err := AddAuth(AddAuthArgs{UserAuth: &userAuth, Password: &password}, self.clientSession)
	if err != nil || result == nil {
		t.Fatalf("AddAuth result=%+v err=%v", result, err)
	}
	return result.Error
}

// Enters the code sent to userAuth, signed in to the guest's network.
func (self *purchaseGuestDbNetwork) confirm(t testing.TB, ctx context.Context, userAuth string) {
	signed, err := session.MintNetworkSession(ctx, session.NewByJwt(self.networkId, self.userId, self.networkName, false, false), "password")
	connect.AssertEqual(t, err, nil)
	clientSession := session.Testing_CreateClientSession(ctx, nil)
	code, err := model.AuthVerifyCreateCode(model.AuthVerifyCreateCodeArgs{UserAuth: userAuth}, clientSession)
	connect.AssertEqual(t, err, nil)
	clientSession.Header["Authorization"] = []string{"Bearer " + signed}
	verified, err := model.AuthVerify(model.AuthVerifyArgs{UserAuth: userAuth, VerifyCode: *code.VerifyCode}, clientSession)
	if err != nil || verified.Error != nil {
		t.Fatalf("AuthVerify result=%+v err=%v", verified, err)
	}
}

// What the balance says: a guest, a guest that can pay, paid without a sign-in.
func (self *purchaseGuestDbNetwork) balance(t testing.TB) (guest bool, guestCanPay bool, paidWithoutSignIn bool) {
	balance, err := SubscriptionBalance(self.clientSession)
	if err != nil || balance == nil {
		t.Fatalf("balance=%+v err=%v", balance, err)
	}
	return balance.Guest, balance.GuestCanPay, balance.PaidWithoutSignIn
}

func (self *purchaseGuestDbNetwork) requireBalance(t testing.TB, when string, guest bool, guestCanPay bool, paidWithoutSignIn bool) {
	t.Helper()
	gotGuest, gotGuestCanPay, gotPaid := self.balance(t)
	if gotGuest != guest || gotGuestCanPay != guestCanPay || gotPaid != paidWithoutSignIn {
		t.Fatalf(
			"%s: guest=%t guest_can_pay=%t paid_without_sign_in=%t, want %t %t %t",
			when, gotGuest, gotGuestCanPay, gotPaid, guest, guestCanPay, paidWithoutSignIn,
		)
	}
}

// Buys a year with USDC and has the payment credited.
func (self *purchaseGuestDbNetwork) payYear(t testing.TB, ctx context.Context, name string) {
	reference := solanaSyntheticReference(name + self.networkId.String())
	quote, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{Reference: reference, Plan: model.SolanaPlanYearly}, self.clientSession)
	if err != nil || quote.Error != nil {
		t.Fatalf("a guest's USDC plan: result=%+v err=%v", quote.Error, err)
	}
	webhook, err := HeliusWebhook(
		[]*SolanaTransaction{solanaTestPayment(reference, "sig-"+reference, quote.AmountUsd)},
		session.Testing_CreateClientSession(ctx, nil),
	)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
}

// A guest buys a year. The balance then asks for a sign-in until one is confirmed,
// and adding it leaves the network, its Pro and the plan as they were.
func TestGuestPaysFirstAndAddsASignInAfter(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		guest := newPurchaseGuestDbNetwork(t, ctx)
		guest.requireBalance(t, "before the payment", true, true, false)

		guest.payYear(t, ctx, "guestfirst")
		guest.requireBalance(t, "right after the payment", true, true, true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, guest.networkId), true)
		plan := cryptoDbRenewals(t, ctx, guest.networkId, model.SubscriptionMarketSolana)
		connect.AssertEqual(t, plan.count, 1)

		// an added email whose code was not entered may be mistyped
		userAuth := fmt.Sprintf("guest-first-%s@example.com", guest.networkId)
		if refused := guest.addAuth(t, userAuth); refused != nil {
			t.Fatalf("the sign-in was refused: %+v", refused)
		}
		guest.requireBalance(t, "before the code is entered", false, false, true)
		guest.confirm(t, ctx, userAuth)
		guest.requireBalance(t, "with a sign-in", false, false, false)

		network := model.GetNetwork(guest.clientSession)
		if network == nil || network.NetworkId == nil || *network.NetworkId != guest.networkId {
			t.Fatalf("the sign-in opens network %+v, want %s", network, guest.networkId)
		}
		connect.AssertEqual(t, model.IsProNetwork(ctx, guest.networkId), true)
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, guest.networkId, model.SubscriptionMarketSolana), plan)
	})
}

// A sign-in that opens another account is refused with its code, and both accounts
// keep what they have: the guest its paid year, the other one its sign-in. A guest
// that paid is told so in the owner's words, which name what it paid for; one that
// did not is told the plain refusal.
func TestPaidGuestKeepsItsPlanWhenTheSignInIsAnotherAccounts(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		otherNetworkId, otherEmail, _ := cryptoDbTestNetwork(t, ctx, "guestother")
		guest := newPurchaseGuestDbNetwork(t, ctx)
		unpaid := guest.addAuth(t, otherEmail)
		if unpaid == nil || unpaid.Code != model.AddAuthErrorCodeSignInInUse || strings.Contains(unpaid.Message, "paid") {
			t.Fatalf("the sign-in of another account, before the payment: %+v", unpaid)
		}
		guest.payYear(t, ctx, "guestinuse")
		plan := cryptoDbRenewals(t, ctx, guest.networkId, model.SubscriptionMarketSolana)

		refused := guest.addAuth(t, otherEmail)
		if refused == nil || refused.Code != model.AddAuthErrorCodeSignInInUse {
			t.Fatalf("the sign-in of another account: %+v, want %s", refused, model.AddAuthErrorCodeSignInInUse)
		}
		connect.AssertEqual(t, refused.Message, "This sign-in already belongs to another account. Use a different one, so you keep what you paid for here.")
		guest.requireBalance(t, "after the refusal", true, true, true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, guest.networkId), true)
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, guest.networkId, model.SubscriptionMarketSolana), plan)
		connect.AssertEqual(t, model.IsProNetwork(ctx, otherNetworkId), false)

		// another sign-in is taken
		if refused := guest.addAuth(t, fmt.Sprintf("guest-in-use-%s@example.com", guest.networkId)); refused != nil {
			t.Fatalf("a sign-in of its own was refused: %+v", refused)
		}
	})
}

// The apps' payment sheet sells to a guest.
func TestGuestBuysWithThePaymentSheet(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		installWinbackTestEnv(t)
		stripeEnv := installWinbackStripeTestEnv(t)
		guest := newPurchaseGuestDbNetwork(t, context.Background())
		guest.clientSession.ClientAddress = "198.51.100.181:40001"
		if sheet := gammaCardTestSheet(t, guest.clientSession); sheet.Error != nil {
			t.Fatalf("a guest's payment sheet: %+v (unexpected stripe calls %v)", sheet.Error, stripeEnv.unexpected)
		}
		connect.AssertEqual(t, len(stripeEnv.subscriptionForms), 1)
		connect.AssertEqual(t, stripeEnv.lastSubscriptionForm().Get("metadata["+stripeMetadataNetworkId+"]"), guest.networkId.String())
	})
}

// The card checkout sells to a guest.
func TestGuestBuysWithACard(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		api := newStripeCardHoldTestApi(t)
		guest := newPurchaseGuestDbNetwork(t, ctx)
		guest.clientSession.ClientAddress = "198.51.100.180:40001"
		tierName := ResolvePriceTier(guest.clientSession, "").Tier.Name
		for _, plan := range []string{model.PlanMonthly, model.PlanYearly} {
			cacheKey := tierName + "/" + plan
			if _, ok := stripeTierPriceCache.Load(cacheKey); !ok {
				stripeTierPriceCache.Store(cacheKey, "price_synthetic_guest_"+plan)
				t.Cleanup(func() {
					stripeTierPriceCache.Delete(cacheKey)
				})
			}
		}
		for _, itemId := range []string{StripeItemProMonthly, StripeItemProYearly} {
			checkout := stripeCardHoldTestCheckout(t, guest.clientSession, itemId)
			if checkout.Error != nil || checkout.SessionId == "" {
				t.Fatalf("a guest's checkout of %s: %+v", itemId, checkout.Error)
			}
		}
		connect.AssertEqual(t, api.created(), 2)
	})
}

// The buy-data pages' purchases for a guest network named by the buyer, and a data
// pack with crypto for the guest's own network. A visitor's network of the speed
// test site is removed within the day, so it is no destination.
func TestGuestNetworkBuysData(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		// a Stripe that answers every Checkout session with its hosted page
		stripeApi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id": "cs_synthetic_guest_data", "object": "checkout.session", "url": "https://checkout.example/session"}`))
		}))
		t.Cleanup(stripeApi.Close)
		MoneyIdempotencyTestUseStripe(t, stripeApi.URL)
		guest := newPurchaseGuestDbNetwork(t, ctx)
		now := server.NowUtc()
		visitor := model.CreateLagGuestNetwork(ctx, now, now.Add(time.Hour))
		// the buy-data page: no sign-in
		anonymous := session.Testing_CreateClientSession(ctx, nil)

		// purchase answers the error code of each way to buy for a named network
		type purchase struct {
			name string
			buy  func(networkName string) string
		}
		purchases := []*purchase{
			{"card", func(networkName string) string {
				result, err := PayDataCheckout(&PayDataCheckoutArgs{ItemId: StripeItemData1Tib, NetworkName: networkName}, anonymous)
				connect.AssertEqual(t, err, nil)
				if result.Error != nil {
					return result.Error.Code
				}
				return ""
			}},
			{"USDC", func(networkName string) string {
				reference := solanaSyntheticReference("guestdata" + server.NewId().String())
				result, err := PayDataSolanaIntent(&PayDataSolanaIntentArgs{ItemId: StripeItemData1Tib, NetworkName: networkName, Reference: reference}, anonymous)
				connect.AssertEqual(t, err, nil)
				if result.Error != nil {
					return result.Error.Code
				}
				return ""
			}},
			{"coin", func(networkName string) string {
				result, err := CreateDataCryptoPaymentIntent(&CreateDataCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, ItemId: StripeItemData1Tib, NetworkName: networkName}, anonymous)
				connect.AssertEqual(t, err, nil)
				if result.Error != nil {
					return result.Error.Code
				}
				return ""
			}},
		}
		for _, purchase := range purchases {
			cryptoTestResetLimiters()
			if code := purchase.buy(guest.networkName); code != "" {
				t.Fatalf("data by %s for the guest network was refused: %s", purchase.name, code)
			}
			if code := purchase.buy(visitor.NetworkName); code != "network_not_found" {
				t.Fatalf("data by %s for a visitor's network: %q, want network_not_found", purchase.name, code)
			}
		}

		cryptoTestResetLimiters()
		own, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, ItemId: StripeItemData1Tib}, guest.clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, own.Error, (*CryptoPaymentError)(nil))
		plan, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly}, guest.clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.Error, (*CryptoPaymentError)(nil))
	})
}

// A Gamma data pack is sold to a guest network.
func TestGuestNetworkBuysAGammaDataPack(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newGammaDbFixture(t)
		f.run()
		guest := newPurchaseGuestDbNetwork(t, f.ctx)
		for _, delivery := range []string{"", model.CryptoDeliveryCode} {
			if pack := gammaDbIntent(t, guest.clientSession, &CreateGammaPaymentIntentArgs{ItemId: StripeItemData1Tib, Delivery: delivery}); pack.Error != nil {
				t.Fatalf("a guest's Gamma data with delivery %q was refused: %+v", delivery, pack.Error)
			}
		}
	})
}

// An agent pays with x402 on a guest network's credential.
func TestGuestNetworkPaysWithX402(t *testing.T) {
	// the grant after a settlement, observed in memory
	installX402SettledNotGrantedFakes(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		var facilitatorCalls atomic.Int32
		facilitator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			facilitatorCalls.Add(1)
			switch r.URL.Path {
			case "/verify":
				w.Write([]byte(`{"isValid":true}`))
			default:
				w.Write([]byte(`{"success":true,"transaction":"0x6e7e57","network":"base"}`))
			}
		}))
		tb.Cleanup(facilitator.Close)
		x402ErrorTextConfig(tb, facilitator.URL)
		guest := newPurchaseGuestDbNetwork(tb, ctx)

		r := httptest.NewRequest(http.MethodPost, "/x402/purchase", bytes.NewReader([]byte(`{"sku_id":"data_1tib"}`)))
		r.RemoteAddr = "192.0.2.54:4500"
		r.Header.Set("Authorization", "Bearer "+session.NewByJwt(guest.networkId, guest.userId, guest.networkName, false, false).Testing_Sign())
		payment, _ := x402CdpTestEvmPayment(tb, "base", x402CdpTestPayToBase, "10000000")
		r.Header.Set(X402V1PaymentHeader, payment)
		w := httptest.NewRecorder()
		X402PurchaseHandler(w, r)
		if w.Code != http.StatusOK {
			tb.Fatalf("a guest's x402 purchase: %d %q", w.Code, w.Body.String())
		}
		if facilitatorCalls.Load() == 0 {
			tb.Fatal("the facilitator was never asked")
		}
	})
}
