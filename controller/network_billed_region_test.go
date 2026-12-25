//go:build sidecar_pending

package controller

// Which payments say where a network is billed (network_billed_region.go), each through the path that credits it or the
// step that path takes: the App Store's and Play's for Pro and for compute's tiers, and Stripe's. A trial, a tester's
// purchase, a family member's copy and an unpaid invoice say nothing.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A network that stands in server's own table.
func testBilledNetwork(ctx context.Context) server.Id {
	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, "billed-"+networkId.String(), server.NewId())
	return networkId
}

// What GET /sidecar/limits would say of the network.
func testBilledOutside(ctx context.Context, networkId server.Id) bool {
	return model.NetworkBilledLimits(ctx, networkId, &sidecar.QuotaLimits{}).BilledOutsideEeaUk
}

func TestStorePaymentsSayWhereANetworkIsBilled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		apple := func(change func(*validatedAppleTransaction)) *validatedAppleTransaction {
			transaction := &validatedAppleTransaction{
				transactionId: "transaction_synthetic", purchaseTime: server.NowUtc(), priceMilliunits: 5000, currency: "USD",
				storefront: "USA", environment: "Production",
			}
			change(transaction)
			return transaction
		}
		for name, c := range map[string]struct {
			transaction *validatedAppleTransaction
			want        bool
		}{
			"outside":         {transaction: apple(func(*validatedAppleTransaction) {}), want: true},
			"inside":          {transaction: apple(func(transaction *validatedAppleTransaction) { transaction.storefront = "DEU" })},
			"the UK":          {transaction: apple(func(transaction *validatedAppleTransaction) { transaction.storefront = "GBR" })},
			"no storefront":   {transaction: apple(func(transaction *validatedAppleTransaction) { transaction.storefront = "" })},
			"sandbox":         {transaction: apple(func(transaction *validatedAppleTransaction) { transaction.environment = appleEnvironmentSandbox })},
			"a free trial":    {transaction: apple(func(transaction *validatedAppleTransaction) { transaction.priceMilliunits = 0 })},
			"a family's copy": {transaction: apple(func(transaction *validatedAppleTransaction) { transaction.familyShared = true })},
		} {
			c.transaction.networkId = testBilledNetwork(ctx)
			server.Tx(ctx, func(tx server.PgTx) {
				appleSetBilledRegionInTx(tx, ctx, c.transaction)
			})
			if outside := testBilledOutside(ctx, c.transaction.networkId); outside != c.want {
				t.Errorf("the App Store, %s: outside is %t, want %t", name, outside, c.want)
			}
		}
		for name, c := range map[string]struct {
			sub    *PlaySubscription
			credit playCredit
			want   bool
		}{
			"outside":       {sub: &PlaySubscription{RegionCode: "US"}, credit: playCreditNew, want: true},
			"a renewal":     {sub: &PlaySubscription{RegionCode: "US"}, credit: playCreditRenewal, want: true},
			"after a trial": {sub: &PlaySubscription{RegionCode: "US"}, credit: playCreditAfterTrial, want: true},
			"inside":        {sub: &PlaySubscription{RegionCode: "FR"}, credit: playCreditNew},
			"no region":     {sub: &PlaySubscription{}, credit: playCreditNew},
			"a free trial":  {sub: &PlaySubscription{RegionCode: "US"}, credit: playCreditTrial},
			"not charged":   {sub: &PlaySubscription{RegionCode: "US"}, credit: playCreditNotCharged},
			"a tester's":    {sub: &PlaySubscription{RegionCode: "US", TestPurchase: json.RawMessage(`{}`)}, credit: playCreditNew},
		} {
			networkId := testBilledNetwork(ctx)
			server.Tx(ctx, func(tx server.PgTx) {
				playSetBilledRegionInTx(tx, ctx, networkId, c.sub, c.credit)
			})
			if outside := testBilledOutside(ctx, networkId); outside != c.want {
				t.Errorf("Play, %s: outside is %t, want %t", name, outside, c.want)
			}
		}
	})
}

// A payment at Stripe counts by its billing address and by its card's issuer, and one of them inside is inside.
func TestStripePaymentsSayWhereANetworkIsBilled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		method := func(address string, card string) *stripe.PaymentMethod {
			return &stripe.PaymentMethod{
				BillingDetails: &stripe.PaymentMethodBillingDetails{Address: &stripe.Address{Country: address}},
				Card:           &stripe.PaymentMethodCard{Country: card},
			}
		}
		for name, c := range map[string]struct {
			method *stripe.PaymentMethod
			amount int64
			want   bool
		}{
			"outside":                                {method: method("US", "US"), amount: 1000, want: true},
			"inside":                                 {method: method("DE", "DE"), amount: 1000},
			"an address outside, a card from inside": {method: method("US", "DE"), amount: 1000},
			"an address inside, a card from outside": {method: method("GB", "US"), amount: 1000},
			"a card alone":                           {method: method("", "JP"), amount: 1000, want: true},
			"neither":                                {method: method("", ""), amount: 1000},
			"no payment method":                      {amount: 1000},
			"nothing paid":                           {method: method("US", "US")},
			"a bank account inside":                  {method: &stripe.PaymentMethod{SEPADebit: &stripe.PaymentMethodSEPADebit{Country: "NL"}}, amount: 1000},
		} {
			pro, compute := testBilledNetwork(ctx), testBilledNetwork(ctx)
			stripeSetBilledRegion(
				ctx,
				&stripe.Subscription{ID: "sub_synthetic", DefaultPaymentMethod: c.method, Metadata: map[string]string{stripeMetadataNetworkId: pro.String()}},
				&StripeEventInvoiceObject{Id: "in_synthetic", Total: int(c.amount), Created: server.NowUtc().Unix()},
			)
			computeStripeSetBilledRegion(ctx, compute, &stripe.PaymentIntent{PaymentMethod: c.method, AmountReceived: c.amount, Created: server.NowUtc().Unix()})
			if outside := testBilledOutside(ctx, pro); outside != c.want {
				t.Errorf("an invoice, %s: outside is %t, want %t", name, outside, c.want)
			}
			if outside := testBilledOutside(ctx, compute); outside != c.want {
				t.Errorf("a payment of compute's, %s: outside is %t, want %t", name, outside, c.want)
			}
		}
		// the charge says it too, and an invoice that credit paid has no payment
		networkId := testBilledNetwork(ctx)
		computeStripeSetBilledRegion(ctx, networkId, nil)
		connect.AssertEqual(t, testBilledOutside(ctx, networkId), false)
		computeStripeSetBilledRegion(ctx, networkId, &stripe.PaymentIntent{AmountReceived: 1000, Created: server.NowUtc().Unix(), LatestCharge: &stripe.Charge{
			BillingDetails:       &stripe.ChargeBillingDetails{Address: &stripe.Address{Country: "US"}},
			PaymentMethodDetails: &stripe.ChargePaymentMethodDetails{Card: &stripe.ChargePaymentMethodDetailsCard{Country: "CA"}},
		}})
		connect.AssertEqual(t, testBilledOutside(ctx, networkId), true)
		// no subscription read, or one that names no network
		stripeSetBilledRegion(ctx, nil, &StripeEventInvoiceObject{Total: 1000})
		stripeSetBilledRegion(ctx, &stripe.Subscription{DefaultPaymentMethod: method("US", "US")}, &StripeEventInvoiceObject{Total: 1000})
	})
}

// A compute tier bought in a store says it through the whole credit.
func TestComputeStoreCreditsSayWhereANetworkIsBilled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		apple, _ := newTestComputeAppleStore(store)
		fake := newTestComputePlayFake(tb)
		play := newTestComputePlayStore(store, fake)
		for index, c := range []struct {
			storefront string
			region     string
			want       bool
		}{
			{storefront: "USA", region: "US", want: true},
			{storefront: "FRA", region: "FR"},
			{},
		} {
			id := string(rune('1' + index))
			appleNetworkId, playNetworkId := testBilledNetwork(store.ctx), testBilledNetwork(store.ctx)
			store.networks.Store(appleNetworkId, true)
			store.networks.Store(playNetworkId, true)

			claims := (&testAppleTransaction{transactionId: "300000000000000" + id, productId: testComputeMini, networkId: &appleNetworkId, purchase: server.NowUtc()}).claims()
			if c.storefront != "" {
				claims["storefront"] = c.storefront
			}
			if result, err := apple.VerifyTransaction(store.ctx, claims, appleNetworkId); err != nil || result.Status != VerifyPurchaseStatusCredited {
				tb.Fatalf("the App Store's report: %+v %v", result, err)
			}
			connect.AssertEqual(tb, testBilledOutside(store.ctx, appleNetworkId), c.want)

			token, start := "token_synthetic_billed_"+id, server.NowUtc()
			fake.subscription(token, testComputeMini, "GPA.0000-0000-0000-0000"+id, start, start.AddDate(0, 1, 0), playNetworkId.String(), "")
			func() {
				fake.stateLock.Lock()
				defer fake.stateLock.Unlock()
				fake.subscriptions[token]["regionCode"] = c.region
			}()
			if result := testPlayReport(store.ctx, play, playNetworkId, testComputeMini, token); result.Status != VerifyPurchaseStatusCredited {
				tb.Fatalf("Play's report: %s", result.Status)
			}
			connect.AssertEqual(tb, testBilledOutside(store.ctx, playNetworkId), c.want)
		}
	})
}

// A payment that Stripe gives no time counts from now.
func TestStripeBilledTime(t *testing.T) {
	connect.AssertEqual(t, stripeBilledTime(1_700_000_000).Equal(time.Unix(1_700_000_000, 0)), true)
	if since := time.Since(stripeBilledTime(0)); since < 0 || time.Minute < since {
		t.Errorf("a payment with no time was made %s ago", since)
	}
}
