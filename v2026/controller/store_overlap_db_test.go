package controller

// The overlap of a store's plan with days paid for in another way
// (model/store_overlap_model.go), through the stores' own credits and refunds.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func requirePaidUntil(t testing.TB, ctx context.Context, name string, networkId server.Id, want time.Time) {
	t.Helper()
	if end := model.GetPaidProCoverEnd(ctx, networkId, server.NowUtc()); end == nil || !end.Equal(want) {
		t.Fatalf("%s: the network's paid time ends %v, want %s", name, end, want)
	}
}

// An App Store plan bought beside a coin year: each charged period adds its 30
// days to the end of the paid time, once however often Apple reports it; a free
// trial adds none; a refund takes its days back, and a reversed refund gives them
// again, for a period that is over too. Before, those days were paid twice and lost.
func TestAppStorePlanBesidePaidDaysAddsThem(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		month := 30 * runningPlanTestDay
		coinEnd := now.Add(200 * runningPlanTestDay)
		newNetwork := func(name string) server.Id {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "synthetic-"+name, server.NewId())
			runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketMonero, now.Add(-10*runningPlanTestDay), coinEnd, manualPaymentGracePeriod, model.UsdToNanoCents(40))
			return networkId
		}

		networkId := newNetwork("store-overlap-apple")
		first := appleReversalDbClaims(networkId, "overlap-1-"+networkId.String(), now.Add(-month), month)
		second := appleReversalDbClaims(networkId, "overlap-2-"+networkId.String(), now, month)
		for range 2 {
			appleReversalDbNotify(t, ctx, "SUBSCRIBED", server.NewId().String(), first)
			// 10 of its 30 days ran beside the coin year
			requirePaidUntil(t, ctx, "the first period", networkId, coinEnd.Add(10*runningPlanTestDay))
		}
		for range 2 {
			appleReversalDbNotify(t, ctx, "DID_RENEW", server.NewId().String(), second)
			requirePaidUntil(t, ctx, "the renewal", networkId, coinEnd.Add(40*runningPlanTestDay))
		}
		appleReversalDbNotify(t, ctx, "REFUND", server.NewId().String(), second)
		requirePaidUntil(t, ctx, "the renewal refunded", networkId, coinEnd.Add(10*runningPlanTestDay))
		appleReversalDbNotify(t, ctx, "REFUND_REVERSED", server.NewId().String(), second)
		requirePaidUntil(t, ctx, "the refund reversed", networkId, coinEnd.Add(40*runningPlanTestDay))
		appleReversalDbNotify(t, ctx, "REFUND", server.NewId().String(), first)
		requirePaidUntil(t, ctx, "the past period refunded", networkId, coinEnd.Add(30*runningPlanTestDay))
		for range 2 {
			appleReversalDbNotify(t, ctx, "REFUND_REVERSED", server.NewId().String(), first)
			requirePaidUntil(t, ctx, "the past period's refund reversed", networkId, coinEnd.Add(40*runningPlanTestDay))
		}

		trialNetworkId := newNetwork("store-overlap-apple-trial")
		trial := appleReversalDbClaims(trialNetworkId, "overlap-trial-"+trialNetworkId.String(), now, 14*runningPlanTestDay)
		trial["price"] = float64(0)
		trial["offerDiscountType"] = "FREE_TRIAL"
		appleReversalDbNotify(t, ctx, "SUBSCRIBED", server.NewId().String(), trial)
		requirePaidUntil(t, ctx, "a free trial", trialNetworkId, coinEnd)
	})
}

// A Google Play plan bought beside a coin year: the free trial adds nothing, the
// first charged month its own 30 days and not the trial's, once however often it
// is polled.
func TestGooglePlayPlanBesidePaidDaysAddsThem(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayWebhookTestEnv(t, map[string]*Sku{
			playTerminalTestSubscriptionId: {FeeFraction: 0.3, PriceAmountUsd: 5.00, Supporter: true},
		})
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "storeoverlapplay")
		now := server.NowUtc().Truncate(time.Second)
		coinEnd := now.Add(200 * runningPlanTestDay)
		runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketMonero, now.Add(-30*runningPlanTestDay), coinEnd, manualPaymentGracePeriod, model.UsdToNanoCents(40))

		token := "synthetic-overlap-" + networkId.String()
		start := now.Add(-10 * runningPlanTestDay)
		trialEnd := start.Add(14 * runningPlanTestDay)
		subscription := playTestSubscription(networkId, playTerminalTestSubscriptionId, start, trialEnd)
		subscription.AcknowledgementState = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
		env.subscriptions[token] = subscription
		poll := func() {
			t.Helper()
			_, err := PlaySubscriptionRenewal(playTerminalTestArgs(networkId, env.packageName, token), clientSession)
			connect.AssertEqual(t, err, nil)
		}
		poll()
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketGoogle), 1)
		requirePaidUntil(t, ctx, "the free trial", networkId, coinEnd)

		subscription.LineItems[0].ExpiryTime = trialEnd.Add(30 * runningPlanTestDay).UTC().Format(time.RFC3339)
		for range 2 {
			poll()
			requirePaidUntil(t, ctx, "the first charged month", networkId, coinEnd.Add(30*runningPlanTestDay))
		}
	})
}

// requirePaidRestAfter checks that the days of a period that end at paidEnd were added
// after `after`: from a moment between `from` and now on, when the network got them.
func requirePaidRestAfter(t testing.TB, ctx context.Context, name string, networkId server.Id, after time.Time, paidEnd time.Time, from time.Time) {
	t.Helper()
	earliest, latest := after.Add(paidEnd.Sub(server.NowUtc())), after.Add(paidEnd.Sub(from))
	if end := model.GetPaidProCoverEnd(ctx, networkId, server.NowUtc()); end == nil || end.Before(earliest) || latest.Before(*end) {
		t.Fatalf("%s: the network's paid time ends %v, want between %s and %s", name, end, earliest, latest)
	}
}

// An App Store plan that moves to an account with a coin year: the rest of its charged
// period is added after the coin year, once, and a refund takes it back.
func TestAppleMovedPlanBesidePaidDaysAddsThemDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := server.NowUtc().Truncate(time.Second)
		coinEnd := now.Add(200 * runningPlanTestDay)

		deletedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, deletedNetworkId, "synthetic-moved-overlap-gone", server.NewId())
		claims := appleMoveDbClaims(deletedNetworkId, "synthetic-moved-overlap-orig", "synthetic-moved-overlap", now.Add(-10*runningPlanTestDay))
		_, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
			NotificationType: "SUBSCRIBED",
			NotificationUUID: server.NewId().String(),
			SignedDate:       now.UnixMilli(),
			TransactionInfo:  claims,
		}, products)
		connect.AssertEqual(t, err, nil)
		outcome, _ := model.RemoveNetworkWithStoreSnapshot(ctx, deletedNetworkId, nil, &model.RemoveNetworkStoreSnapshot{
			AppleTransactionIds: []string{claims["transactionId"].(string)},
		})
		connect.AssertEqual(t, outcome, model.RemoveNetworkRemoved)

		clientSession, networkId := verifyTestSession(ctx, t, "synthetic-moved-overlap")
		runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketMonero, now.Add(-10*runningPlanTestDay), coinEnd, manualPaymentGracePeriod, model.UsdToNanoCents(40))
		from := server.NowUtc()
		for _, status := range []string{VerifyPurchaseStatusCredited, VerifyPurchaseStatusAlreadyCredited} {
			result, err := VerifyAppleTransactionClaims(claims, products, clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Status, status)
			requirePaidRestAfter(t, ctx, "the moved plan", networkId, coinEnd, now.Add(20*runningPlanTestDay), from)
		}
		appleMoveDbRefund(t, ctx, claims, products, now)
		requirePaidUntil(t, ctx, "the moved plan refunded", networkId, coinEnd)
	})
}

// A moved plan is paid for to its paid end, so a card, coin or gamma plan bought later
// starts after it. A free trial that moves delays nothing, and adds nothing after a coin
// year.
func TestAppleMovedPlanIsPaidForDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := server.NowUtc().Truncate(time.Second)
		coinEnd := now.Add(200 * runningPlanTestDay)

		for _, test := range []struct {
			name     string
			price    float64
			coinYear bool
		}{
			{"paid", 4990, false},
			{"trial", 0, false},
			{"trial-beside-coins", 0, true},
		} {
			name, price := test.name, test.price
			deletedNetworkId := server.NewId()
			model.Testing_CreateNetwork(ctx, deletedNetworkId, "synthetic-moved-gone-"+name, server.NewId())
			claims := appleMoveDbClaims(deletedNetworkId, "synthetic-moved-orig-"+name, "synthetic-moved-"+name, now.Add(-10*runningPlanTestDay))
			claims["price"] = price
			if price == 0 {
				claims["offerDiscountType"] = "FREE_TRIAL"
			}
			_, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
				NotificationType: "SUBSCRIBED",
				NotificationUUID: server.NewId().String(),
				SignedDate:       now.UnixMilli(),
				TransactionInfo:  claims,
			}, products)
			connect.AssertEqual(t, err, nil)
			outcome, _ := model.RemoveNetworkWithStoreSnapshot(ctx, deletedNetworkId, nil, &model.RemoveNetworkStoreSnapshot{
				AppleTransactionIds: []string{claims["transactionId"].(string)},
			})
			connect.AssertEqual(t, outcome, model.RemoveNetworkRemoved)

			clientSession, networkId := verifyTestSession(ctx, t, "synthetic-moved-to-"+name)
			if test.coinYear {
				runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketMonero, now.Add(-10*runningPlanTestDay), coinEnd, manualPaymentGracePeriod, model.UsdToNanoCents(40))
			}
			result, err := VerifyAppleTransactionClaims(claims, products, clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Status, VerifyPurchaseStatusCredited)
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
			if price != 0 {
				requirePaidUntil(t, ctx, name, networkId, now.Add(20*runningPlanTestDay))
			} else if test.coinYear {
				requirePaidUntil(t, ctx, name, networkId, coinEnd)
			} else if end := model.GetPaidProCoverEnd(ctx, networkId, server.NowUtc()); end != nil {
				t.Fatalf("%s: the network's paid time ends %s, want none", name, end)
			}
		}
	})
}

// The rest of a window that ended early is added after a coin year too.
func TestAppleCutWindowRestBesidePaidDaysAddsThemDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := appleCutWindowNow()
		coinEnd := now.Truncate(time.Second).Add(200 * runningPlanTestDay)

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-cut-overlap", server.NewId())
		claims := appleMoveDbClaims(networkId, "synthetic-cut-overlap-orig", "synthetic-cut-overlap", now.Add(-20*runningPlanTestDay))
		appleMoveDbEndedCreditBeforeLedger(t, ctx, networkId, "synthetic-cut-overlap-app", now.Add(-20*runningPlanTestDay+time.Minute), appleCutWindowOldEnd(claims), now)
		runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketMonero, now.Add(-10*runningPlanTestDay), coinEnd, manualPaymentGracePeriod, model.UsdToNanoCents(40))

		from := server.NowUtc()
		for _, want := range []bool{true, false} {
			credited, _, err := appleReconcileCreditTransaction(ctx, claims, products, false)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, credited, want)
			requirePaidRestAfter(t, ctx, "the rest", networkId, coinEnd, now.Add(10*runningPlanTestDay), from)
		}
	})
}
