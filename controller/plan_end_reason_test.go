//go:build sidecar_pending

package controller

// Why the plan that kept a network's files ended (plan_end_reason.go; owner decision 1504): 30 days only where the
// market itself says that the person ended it, a compute plan's as much as the network's own. No market is asked for
// real: each lookup is the test's.

import (
	"context"
	"errors"
	"testing"
	"time"

	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func TestNetworkPlanEndReasonOfEachMarket(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		previousLookups, previousStripe := downgradeGraceStoreLookups, planEndStripeSubscriptionFunc
		t.Cleanup(func() { downgradeGraceStoreLookups, planEndStripeSubscriptionFunc = previousLookups, previousStripe })
		// what each handle's market says, and which handles were asked
		reasons := map[string]MarketEndReason{}
		asked := map[string]int{}
		lookup := func(ctx context.Context, handle string) (*subscriptionStoreState, error) {
			asked[handle] += 1
			reason, ok := reasons[handle]
			if !ok {
				return nil, errors.New("synthetic store failure")
			}
			return &subscriptionStoreState{EndReason: reason}, nil
		}
		downgradeGraceStoreLookups = &subscriptionStoreLookupSet{
			stripe: func(ctx context.Context, customerId string, invoiceId string) (*subscriptionStoreState, error) {
				return lookup(ctx, invoiceId)
			},
			apple:  lookup,
			google: lookup,
		}
		planEndStripeSubscriptionFunc = func(ctx context.Context, subscriptionId string) (*stripeCustomerSubscription, error) {
			asked[subscriptionId] += 1
			reason, ok := reasons[subscriptionId]
			if !ok {
				return nil, errors.New("synthetic Stripe failure")
			}
			sub := &stripeCustomerSubscription{Id: subscriptionId, Status: "canceled"}
			if reason == MarketEndReasonCustomerCancel {
				sub.CancellationDetails.Reason = "cancellation_requested"
			} else if reason == MarketEndReasonPaymentFailed {
				sub.CancellationDetails.Reason = "payment_failed"
			}
			return sub, nil
		}
		endTime := server.NowUtc().Truncate(time.Microsecond).AddDate(0, 0, -5)
		const missing = MarketEndReason("a store that fails")

		for index, test := range []struct {
			name string
			// the ended compute plan's market, 0 for none, and what it says
			market  sidecarmodel.ComputeMarket
			compute MarketEndReason
			// the network's own plan: when it ended after the compute plan, and what its market says
			own      bool
			ownAfter time.Duration
			ownSays  MarketEndReason
			want     MarketEndReason
			fails    bool
		}{
			{name: "Stripe, by the person", market: sidecarmodel.ComputeMarketStripe, compute: MarketEndReasonCustomerCancel, want: MarketEndReasonCustomerCancel},
			{name: "Stripe, unpaid", market: sidecarmodel.ComputeMarketStripe, compute: MarketEndReasonPaymentFailed, want: MarketEndReasonPaymentFailed},
			{name: "App Store, by the person", market: sidecarmodel.ComputeMarketAppStore, compute: MarketEndReasonCustomerCancel, want: MarketEndReasonCustomerCancel},
			{name: "App Store, a price that nobody accepted", market: sidecarmodel.ComputeMarketAppStore, compute: MarketEndReasonPriceIncreaseDeclined, want: MarketEndReasonPriceIncreaseDeclined},
			{name: "Play, closed by us", market: sidecarmodel.ComputeMarketGooglePlay, compute: MarketEndReasonDeveloperCancel, want: MarketEndReasonDeveloperCancel},
			{name: "Play, which says nothing", market: sidecarmodel.ComputeMarketGooglePlay, compute: "", want: MarketEndReasonUnknown},
			{name: "a store that fails", market: sidecarmodel.ComputeMarketGooglePlay, compute: missing, want: MarketEndReasonUnknown, fails: true},
			{name: "Stripe that fails", market: sidecarmodel.ComputeMarketStripe, compute: missing, want: MarketEndReasonUnknown, fails: true},
			{name: "no compute plan", own: true, ownSays: MarketEndReasonCustomerCancel, want: MarketEndReasonCustomerCancel},
			{name: "both ended by the person", market: sidecarmodel.ComputeMarketAppStore, compute: MarketEndReasonCustomerCancel, own: true, ownAfter: 24 * time.Hour, ownSays: MarketEndReasonCustomerCancel, want: MarketEndReasonCustomerCancel},
			{name: "the person ended one, the other wasn't paid", market: sidecarmodel.ComputeMarketAppStore, compute: MarketEndReasonCustomerCancel, own: true, ownAfter: 24 * time.Hour, ownSays: MarketEndReasonBillingRetryExhausted, want: MarketEndReasonBillingRetryExhausted},
			{name: "the same the other way", market: sidecarmodel.ComputeMarketAppStore, compute: MarketEndReasonBillingRetryExhausted, own: true, ownAfter: -24 * time.Hour, ownSays: MarketEndReasonCustomerCancel, want: MarketEndReasonBillingRetryExhausted},
			{name: "its own plan ended last", market: sidecarmodel.ComputeMarketAppStore, compute: MarketEndReasonBillingRetryExhausted, own: true, ownAfter: 72 * time.Hour, ownSays: MarketEndReasonCustomerCancel, want: MarketEndReasonCustomerCancel},
			{name: "its own plan ended long before", market: sidecarmodel.ComputeMarketAppStore, compute: MarketEndReasonCustomerCancel, own: true, ownAfter: -72 * time.Hour, ownSays: MarketEndReasonBillingRetryExhausted, want: MarketEndReasonCustomerCancel},
		} {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "end"+networkId.String()[24:], server.NewId())
			computeRef, ownRef := "sub_compute_"+networkId.String(), "own_"+networkId.String()
			if test.market != 0 {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `
						INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
						VALUES ($1, $2, $3, $4, $5, $5, $6, $5)
					`, networkId, int16(sidecarmodel.ComputeTierLevelMini), int16(test.market), computeRef, endTime, int16(sidecarmodel.ComputeTierStateEnded)))
				})
				if test.compute != missing {
					reasons[computeRef] = test.compute
				}
				// the Pro that came with it says nothing of why it ended, and nothing asks for it
				if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
					NetworkId: networkId, SubscriptionType: model.SubscriptionTypeSupporter, SubscriptionMarket: model.SubscriptionMarketComputeTier,
					StartTime: endTime.AddDate(0, -1, 0), EndTime: endTime.Add(24 * time.Hour), TransactionId: "bundled_" + networkId.String(),
				}); err != nil {
					t.Fatal(err)
				}
			}
			if test.own {
				ownEnd := endTime.Add(test.ownAfter)
				if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
					NetworkId: networkId, SubscriptionType: model.SubscriptionTypeSupporter, SubscriptionMarket: model.SubscriptionMarketApple,
					StartTime: ownEnd.AddDate(0, -1, 0), EndTime: ownEnd, TransactionId: ownRef, NetRevenue: model.UsdToNanoCents(5),
				}); err != nil {
					t.Fatal(err)
				}
				reasons[ownRef] = test.ownSays
			}
			reason, err := ReadNetworkPlanEndReason(ctx, networkId)
			if reason != test.want || (err != nil) != test.fails {
				t.Errorf("%d %s: %q, %v; want %q", index, test.name, reason, err, test.want)
			}
			if asked["bundled_"+networkId.String()] != 0 {
				t.Errorf("%s: the bundled Pro was asked", test.name)
			}
		}
	})
}
