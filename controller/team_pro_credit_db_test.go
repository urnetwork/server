//go:build sidecar_pending

package controller

// The Pro of a market that credits nothing itself, taken over by a Team that Stripe bills
// (DESIGN.md 20.5, 20.9; owner decision 922), against a fake Stripe and a fake Play, on Postgres
// with MG6.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

type testStorePro struct {
	market        model.SubscriptionMarket
	transactionId string
	purchaseToken string
	start         time.Time
	paidEnd       time.Time
	netRevenue    model.NanoCents
	// the App Store's ledger: its price in thousandths, nil for no entry
	milliunits *int64
	currency   string
}

func testAddStorePro(t testing.TB, ctx context.Context, networkId server.Id, pro *testStorePro) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(model.AddSubscriptionRenewalInTx(tx, ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          pro.start,
			EndTime:            pro.paidEnd.Add(24 * time.Hour),
			NetRevenue:         pro.netRevenue,
			PurchaseToken:      pro.purchaseToken,
			SubscriptionMarket: pro.market,
			TransactionId:      pro.transactionId,
			PaidEndTime:        &pro.paidEnd,
		}))
		if pro.milliunits != nil {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO apple_subscription_transaction (transaction_id, notification_uuid, network_id, product_id, price_milliunits, currency) VALUES ($1, $2, $3, 'pro', $4, $5)`,
				pro.transactionId, server.NewId(), networkId, *pro.milliunits, pro.currency,
			))
		}
	})
}

func testMilliunits(value int64) *int64 { return &value }

// Half of a paid year is credited once, at what was paid and never more than the list price; that
// Pro ends in the same step, so a redelivery credits nothing again. A trial, and time that is over,
// give nothing.
func TestTeamCreditsAProOfTheAppStoreOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		defer model.Testing_SetProPriceTiers(model.Testing_ProPriceTier("standard", 5, 40))()
		start := server.NowUtc().Truncate(time.Second)

		for _, c := range []struct {
			name   string
			pro    testStorePro
			credit int64
		}{
			{"usd", testStorePro{milliunits: testMilliunits(30000), currency: "USD", netRevenue: model.UsdToNanoCents(24)}, 1500},
			{"foreign", testStorePro{milliunits: testMilliunits(45000), currency: "CHF", netRevenue: model.UsdToNanoCents(0.01)}, 2000},
			{"above_the_list", testStorePro{milliunits: testMilliunits(90000), currency: "USD", netRevenue: model.UsdToNanoCents(72)}, 2000},
			{"free", testStorePro{milliunits: testMilliunits(0), currency: "USD", netRevenue: model.UsdToNanoCents(0.01)}, 0},
		} {
			networkId, clientSession := newTeamStripeTestNetwork(t, ctx)
			pro := c.pro
			pro.market = model.SubscriptionMarketApple
			pro.transactionId = "apple_" + c.name
			pro.start, pro.paidEnd = start.Add(-182*24*time.Hour), start.Add(182*24*time.Hour)
			testAddStorePro(t, ctx, networkId, &pro)

			billing, err := GetNetworkTeamBilling(clientSession)
			connect.AssertEqual(t, err, nil)
			if 0 < c.credit {
				connect.AssertEqual(t, len(billing.Pro), 1)
				connect.AssertEqual(t, billing.Pro[0].PersonEnds, true)
				connect.AssertEqual(t, *billing.Pro[0].CreditUsd, float64(c.credit)/100)
			} else {
				connect.AssertEqual(t, len(billing.Pro), 0)
			}
			// the Team can be bought beside it
			checkout, err := TeamCheckout(&TeamCheckoutArgs{}, clientSession)
			connect.AssertEqual(t, err, nil)
			if checkout.Error != nil {
				t.Fatalf("%s: checkout beside an App Store Pro: %+v", c.name, checkout.Error)
			}

			subscriptionId := "sub_synthetic_apple_" + c.name
			periodStart := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
			env.setSubscription(subscriptionId, networkId, true, "active")
			env.setSubscriptionSeats(subscriptionId, false, true, 0, periodStart, testTeamMonthAfter(periodStart))
			setTestSeatsInvoice(env, "in_apple_"+c.name, subscriptionId, "paid", "subscription_create", false, true, 0, periodStart, testTeamMonthAfter(periodStart))
			restore := testSetTeamSeatsNow(start)
			for range 2 {
				env.deliverInvoiceEvent(t, clientSession, "invoice.paid", "in_apple_"+c.name)
			}
			restore()
			credits := env.customerCredits("cus_synthetic_" + subscriptionId)
			if c.credit == 0 {
				connect.AssertEqual(t, len(credits), 0)
				continue
			}
			connect.AssertEqual(t, credits, []int64{c.credit})
			connect.AssertEqual(t, len(model.GetTeamProPurchases(ctx, networkId, start)), 0)
			connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, "apple", model.PaymentReconcileActionTeamProCredited, pro.transactionId), 1)
			connect.AssertEqual(t, model.NetworkTierOf(ctx, networkId), model.NetworkTierTeam)
		}
	})
}

// A Team's paid invoice whose event was lost is credited by the reconciler, the Pro before it too, and
// all of it on the session that holds the run's lock: disableAllReconcileStores' guard refuses a second.
func TestReconcileCreditsAProOnItsOwnSession(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		defer model.Testing_SetProPriceTiers(model.Testing_ProPriceTier("standard", 5, 40))()
		now := server.NowUtc().Truncate(time.Second)
		defer testSetTeamSeatsNow(now)()
		networkId, _ := newTeamStripeTestNetwork(t, ctx)
		testAddStorePro(t, ctx, networkId, &testStorePro{
			market: model.SubscriptionMarketApple, transactionId: "apple_synthetic_lost", netRevenue: model.UsdToNanoCents(24),
			start: now.Add(-182 * 24 * time.Hour), paidEnd: now.Add(182 * 24 * time.Hour),
			milliunits: testMilliunits(30000), currency: "USD",
		})

		const subscriptionId, invoiceId = "sub_synthetic_lost", "in_synthetic_lost"
		periodStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		env.setSubscription(subscriptionId, networkId, true, "active")
		env.setSubscriptionSeats(subscriptionId, false, true, 0, periodStart, testTeamMonthAfter(periodStart))
		setTestSeatsInvoice(env, invoiceId, subscriptionId, "paid", "subscription_create", false, true, 0, periodStart, testTeamMonthAfter(periodStart))
		env.stateLock.Lock()
		env.listedPaidInvoiceIds = []string{invoiceId}
		env.stateLock.Unlock()

		defer disableAllReconcileStores(t)()
		stripeReconcileHasCredentials = func() bool { return true }
		for range 2 {
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), &PaymentReconcileRunOptions{})
			if err != nil || result == nil {
				t.Fatalf("reconcile: %+v %v", result, err)
			}
		}
		connect.AssertEqual(t, env.customerCredits("cus_synthetic_"+subscriptionId), []int64{1500})
		connect.AssertEqual(t, len(model.GetTeamProPurchases(ctx, networkId, now)), 0)
		connect.AssertEqual(t, model.NetworkTierOf(ctx, networkId), model.NetworkTierTeam)
		connect.AssertEqual(t, model.GetTeamSeats(ctx, networkId, now).Paid, int64(3))
	})
}

// Play's Pro is canceled before it is credited, so nobody pays for both, and its row's paid period
// starts where the one before ended.
func TestTeamCreditsAProOfGooglePlay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		defer model.Testing_SetProPriceTiers(model.Testing_ProPriceTier("standard", 5, 40))()
		fake := newTestComputePlayFake(t)
		previousBaseUrl, previousPackage, previousAuthorization := playPublisherApiBaseUrl, playPackageNameFunc, playAuthorizationFunc
		playPublisherApiBaseUrl = fake.server.URL
		playPackageNameFunc = func() string { return testComputePlayPackage }
		playAuthorizationFunc = func(ctx context.Context) (string, error) { return "Bearer synthetic", nil }
		defer func() {
			playPublisherApiBaseUrl, playPackageNameFunc, playAuthorizationFunc = previousBaseUrl, previousPackage, previousAuthorization
		}()

		networkId, clientSession := newTeamStripeTestNetwork(t, ctx)
		now := server.NowUtc().Truncate(time.Second)
		const token = "token_synthetic_play_pro"
		subscribed := now.Add(-75 * 24 * time.Hour)
		for i, paidEnd := range []time.Time{now.Add(-15 * 24 * time.Hour), now.Add(15 * 24 * time.Hour)} {
			testAddStorePro(t, ctx, networkId, &testStorePro{
				market: model.SubscriptionMarketGoogle, purchaseToken: token, transactionId: []string{"GPA.1", "GPA.1..0"}[i],
				start: subscribed, paidEnd: paidEnd, netRevenue: model.UsdToNanoCents(3.5),
			})
		}
		fake.subscription(token, "supporter", "GPA.1..0", subscribed, now.Add(15*24*time.Hour), networkId.String(), "")
		fake.renewal(token, "SUBSCRIPTION_STATE_ACTIVE", true)

		const subscriptionId = "sub_synthetic_play_pro"
		periodStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		env.setSubscription(subscriptionId, networkId, true, "active")
		env.setSubscriptionSeats(subscriptionId, false, true, 0, periodStart, testTeamMonthAfter(periodStart))
		setTestSeatsInvoice(env, "in_play_pro", subscriptionId, "paid", "subscription_create", false, true, 0, periodStart, testTeamMonthAfter(periodStart))
		defer testSetTeamSeatsNow(now)()
		for range 2 {
			env.deliverInvoiceEvent(t, clientSession, "invoice.paid", "in_play_pro")
		}
		// half of a month at $5
		connect.AssertEqual(t, env.customerCredits("cus_synthetic_"+subscriptionId), []int64{250})
		fake.stateLock.Lock()
		connect.AssertEqual(t, len(fake.cancels[token]), 1)
		fake.stateLock.Unlock()
		connect.AssertEqual(t, len(model.GetTeamProPurchases(ctx, networkId, now)), 0)
	})
}
