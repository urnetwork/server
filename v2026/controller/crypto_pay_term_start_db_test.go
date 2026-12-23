package controller

// A plan paid once with a coin, beside another plan: always sold, always
// credited, and its days begin where the Pro the network has paid for ends
// (model.PaidProCoverEndInTx). Against the test database.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

const runningPlanTestDay = 24 * time.Hour

// runningPlanWindow records a supporter window of a market as its credit does,
// the renewal and its Pro marker, paid to paidEnd. Returns its store handle.
func runningPlanWindow(
	t testing.TB,
	ctx context.Context,
	networkId server.Id,
	market string,
	start time.Time,
	paidEnd time.Time,
	grace time.Duration,
	revenue model.NanoCents,
) string {
	handle := "synthetic-" + market + "-" + server.NewId().String()
	renewal := &model.SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          start,
		EndTime:            paidEnd.Add(grace),
		NetRevenue:         revenue,
		SubscriptionMarket: market,
		PaidEndTime:        &paidEnd,
	}
	if market == model.SubscriptionMarketGoogle {
		renewal.PurchaseToken = handle
	} else {
		renewal.TransactionId = handle
	}
	connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, renewal), nil)
	model.AddTransferBalance(ctx, &model.TransferBalance{
		NetworkId:         networkId,
		StartTime:         start,
		EndTime:           paidEnd.Add(grace),
		SubsidyNetRevenue: revenue,
		Pro:               true,
	})
	return handle
}

// The Pro markers of the network over exactly one window.
func runningPlanMarkerCount(t testing.TB, ctx context.Context, networkId server.Id, start time.Time, end time.Time) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT count(*) FROM transfer_balance WHERE network_id = $1 AND pro AND start_time = $2 AND end_time = $3`,
			networkId,
			start,
			end,
		).Scan(&count))
	})
	return
}

// A coin plan sells to everyone, whatever plan the network has: a paid plan or a
// free trial, one that renews, one canceled for its end, a coin year, a gift
// (owner, 2026-12-22: a customer is never kept from paying). It asks no store, so
// a store that is down keeps nobody from paying either.
func TestCoinPlanSellsBesideEveryPlan(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		previousLookups := subscriptionStoreLookups
		previousBaseUrl := stripeApiBaseUrl
		stripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("a coin purchase asked Stripe: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(func() {
			subscriptionStoreLookups = previousLookups
			stripeApiBaseUrl = previousBaseUrl
			stripe.Close()
		})
		stripeApiBaseUrl = stripe.URL
		asked := func(ctx context.Context, handle string) (*subscriptionStoreState, error) {
			t.Errorf("a coin purchase asked a store")
			return nil, errors.New("synthetic store failure")
		}
		subscriptionStoreLookups.apple = asked
		subscriptionStoreLookups.google = asked
		now := server.NowUtc().Truncate(time.Microsecond)
		start, paidEnd := now.Add(-10*runningPlanTestDay), now.Add(20*runningPlanTestDay)
		paid := model.UsdToNanoCents(5)

		for _, entry := range []struct {
			name    string
			market  string
			revenue model.NanoCents
		}{
			{"no plan", "", 0},
			{"a card plan", model.SubscriptionMarketStripe, paid},
			{"a card trial", model.SubscriptionMarketStripe, 0},
			{"an App Store plan", model.SubscriptionMarketApple, paid},
			{"an App Store trial", model.SubscriptionMarketApple, 0},
			{"a family member's copy of an App Store plan", model.SubscriptionMarketAppleFamily, 0},
			{"a Google Play plan", model.SubscriptionMarketGoogle, paid},
			{"a Google Play trial", model.SubscriptionMarketGoogle, 0},
			{"a plan paid with Gamma that renews", model.SubscriptionMarketGamma, paid},
			{"a coin year", model.SubscriptionMarketMonero, paid},
			{"a gift year", model.SubscriptionMarketGift, 0},
			{"a manual grant", model.SubscriptionMarketManual, 0},
			{"an agent's x402 month", model.SubscriptionMarketX402, paid},
		} {
			cryptoTestResetLimiters()
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "coinbeside-"+server.NewId().String())
			if entry.market != "" {
				runningPlanWindow(t, ctx, networkId, entry.market, start, paidEnd, manualPaymentGracePeriod, entry.revenue)
			}
			switch entry.market {
			case model.SubscriptionMarketStripe:
				connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, networkId, "cus_"+networkId.String()), nil)
			case model.SubscriptionMarketGamma:
				server.Tx(ctx, func(tx server.PgTx) {
					model.RecordGammaAccountPaymentInTx(tx, ctx, networkId, gammaTestColdkey, model.SolanaPlanYearly, model.PriceTierStandard, now)
				})
			}

			invoice, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly}, clientSession)
			connect.AssertEqual(t, err, nil)
			if invoice.Error != nil || invoice.Address == "" || invoice.Amount == "" {
				t.Fatalf("a coin year beside %s answered %+v, want an invoice", entry.name, invoice.Error)
			}
			requote, err := CryptoPaymentRequote(&CryptoPaymentRequoteArgs{IntentId: invoice.IntentId, StatusToken: invoice.StatusToken}, clientSession)
			connect.AssertEqual(t, err, nil)
			if requote.Error != nil && requote.Error.Code == PurchaseErrorCodeAlreadySubscribed {
				t.Fatalf("a new quote beside %s answered %+v", entry.name, requote.Error)
			}
			quote, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{Reference: solanaSyntheticReference(networkId.String()), Plan: model.SolanaPlanMonthly}, clientSession)
			connect.AssertEqual(t, err, nil)
			if quote.Error != nil || quote.AmountUsd <= 0 {
				t.Fatalf("a USDC month beside %s answered %+v, want a quote", entry.name, quote.Error)
			}
		}
	})
}

// A coin plan paid while a card plan runs is credited, a year on an invoice and a
// month on the older USDC quote, and its days begin where the card's end: first
// the year, then the month. Before, each term started at its payment, over days
// the card had paid for already.
func TestCoinPlanPaidBesideACardPlanStartsAfterIt(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		solanaTestAmountSuffixes(t, 401, 402)
		webhookSession := session.Testing_CreateClientSession(ctx, nil)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "coinbesidecard")
		now := server.NowUtc().Truncate(time.Microsecond)
		paidEnd := now.Add(20 * runningPlanTestDay)
		runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketStripe, now.Add(-10*runningPlanTestDay), paidEnd, manualPaymentGracePeriod, model.UsdToNanoCents(5))

		invoice, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, invoice.Error, (*CryptoPaymentError)(nil))
		reference := solanaSyntheticReference("coinbesidecard-month")
		quote, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{Reference: reference, Plan: model.SolanaPlanMonthly}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, quote.Error, (*SolanaPaymentIntentError)(nil))

		webhook, err := HeliusWebhook([]*SolanaTransaction{solanaTestPayment(invoice.Memo, "sig-coinbesidecard-year", 40.000401)}, webhookSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
		year := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketSolana)
		connect.AssertEqual(t, year.count, 1)
		yearPaidEnd := paidEnd.Add(SubscriptionYearDuration)
		connect.AssertEqual(t, year.startTime.Equal(paidEnd), true)
		connect.AssertEqual(t, year.endTime.Equal(yearPaidEnd.Add(manualPaymentGracePeriod)), true)
		connect.AssertEqual(t, runningPlanMarkerCount(t, ctx, networkId, year.startTime, year.endTime), 1)

		webhook, err = HeliusWebhook([]*SolanaTransaction{solanaTestPayment(reference, "sig-coinbesidecard-month", quote.AmountUsd)}, webhookSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
		month := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketSolana)
		connect.AssertEqual(t, month.count, 2)
		connect.AssertEqual(t, month.startTime.Equal(yearPaidEnd), true)
		connect.AssertEqual(t, month.endTime.Equal(yearPaidEnd.Add(solanaPlanDuration(model.SolanaPlanMonthly)+manualPaymentGracePeriod)), true)
		connect.AssertEqual(t, runningPlanMarkerCount(t, ctx, networkId, month.startTime, month.endTime), 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
	})
}

// A coin year starts where the Pro already paid for ends, whoever sold it: a
// second coin year after the first, and one after a gift year. Days nobody paid
// for delay nothing: a trial, a free grant, and the grace past a paid period.
func TestCoinYearStartsWhereThePaidProEnds(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		now := server.NowUtc().Truncate(time.Microsecond)
		paidEnd := now.Add(20 * runningPlanTestDay)

		for i, entry := range []struct {
			name    string
			market  string
			start   time.Time
			paidEnd time.Time
			revenue model.NanoCents
			// the coin year waits for paidEnd
			waits bool
		}{
			{"a coin year", model.SubscriptionMarketZcash, now.Add(-345 * runningPlanTestDay), paidEnd, model.UsdToNanoCents(40), true},
			{"a gift year", model.SubscriptionMarketGift, now.Add(-345 * runningPlanTestDay), paidEnd, 0, true},
			{"an App Store month", model.SubscriptionMarketApple, now.Add(-10 * runningPlanTestDay), paidEnd, model.UsdToNanoCents(5), true},
			{"a card trial", model.SubscriptionMarketStripe, now.Add(-2 * runningPlanTestDay), paidEnd, 0, false},
			{"a free grant", model.SubscriptionMarketManual, now.Add(-2 * runningPlanTestDay), paidEnd, 0, false},
			{"a card month in its grace", model.SubscriptionMarketStripe, now.Add(-40 * runningPlanTestDay), now.Add(-10 * runningPlanTestDay), model.UsdToNanoCents(5), false},
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "coinstarts-"+server.NewId().String())
			runningPlanWindow(t, ctx, networkId, entry.market, entry.start, entry.paidEnd, manualPaymentGracePeriod, entry.revenue)

			before := server.NowUtc().Truncate(time.Microsecond)
			plan := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, int64(900+i))
			credited := cryptoRefundTestCredit(t, ctx, clientSession, plan, "tx-coinstarts-"+networkId.String())
			connect.AssertEqual(t, credited.CreditedAt != nil, true)

			year := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketMonero)
			connect.AssertEqual(t, year.count, 1)
			if entry.waits && !year.startTime.Equal(entry.paidEnd) {
				t.Fatalf("a coin year beside %s starts %s, want %s", entry.name, year.startTime, entry.paidEnd)
			}
			if !entry.waits && (year.startTime.Before(before) || server.NowUtc().Before(year.startTime)) {
				t.Fatalf("a coin year beside %s starts %s, want its payment", entry.name, year.startTime)
			}
			connect.AssertEqual(t, year.endTime.Sub(year.startTime), SubscriptionYearDuration+manualPaymentGracePeriod)
			connect.AssertEqual(t, runningPlanMarkerCount(t, ctx, networkId, year.startTime, year.endTime), 1)
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		}
	})
}
