package controller

// The overlap of a store's plan with days paid for in another way
// (model/store_overlap_model.go), through the stores' own credits and refunds.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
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
// again. Before, those days were paid twice and lost.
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
