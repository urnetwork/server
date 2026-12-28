package controller

// A month paid by x402 beside Pro the network has paid for already, against the test
// database.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// An x402 month beside other paid days starts at its payment, and the paid days it
// covers are added after everything the network has paid for, once however often the
// payment is granted. A second month adds what it covers of the first too, and a Team
// month bought while one runs, which starts later, adds what it will cover. A free
// gift adds nothing. Before, the days under the month were lost.
func TestX402MonthOverPaidDaysAddsThem(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		at := func(days int) time.Time { return now.Add(time.Duration(days) * runningPlanTestDay) }
		month := 30 * runningPlanTestDay

		buys := map[string]func(networkId server.Id, transaction string) error{
			"a Pro month": func(networkId server.Id, transaction string) error {
				sku := &X402Sku{SkuId: X402SkuProMonth, PriceUsd: 5, Pro: true, ByteCount: model.Pro().DataAmount(true)}
				return x402GrantProMonth(ctx, networkId, sku, model.UsdToNanoCents(sku.PriceUsd), &X402SettleResponse{Success: true, Transaction: transaction, Network: "base"}, nil)
			},
			"a Team month": func(networkId server.Id, transaction string) error {
				sku := &X402Sku{SkuId: model.TeamX402SkuMonth, PriceUsd: 10, Kind: X402SkuKindTeam, Seats: 3}
				return x402GrantAgentSkuInConn(nil, ctx, networkId, sku, model.UsdToNanoCents(sku.PriceUsd), &X402SettleResponse{Success: true, Transaction: transaction, Network: "base"}, nil)
			},
		}
		plans := []struct {
			name string
			// adds the days beside the months
			add func(networkId server.Id)
			// what the network has paid for before the first month
			paid time.Duration
		}{
			{"a card year", func(networkId server.Id) {
				runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketStripe, at(-10), at(355), manualPaymentGracePeriod, model.UsdToNanoCents(40))
			}, 355 * runningPlanTestDay},
			{"ten days of a coin month", func(networkId server.Id) {
				runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketMonero, at(-20), at(10), manualPaymentGracePeriod, model.UsdToNanoCents(5))
			}, 10 * runningPlanTestDay},
			{"days given back", func(networkId server.Id) {
				daysGivenBackTestAdd(t, ctx, networkId, at(-1), at(90))
			}, 90 * runningPlanTestDay},
			{"a gift year", func(networkId server.Id) {
				runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketGift, at(-1), at(364), 0, 0)
			}, 364 * runningPlanTestDay},
			{"a free gift", func(networkId server.Id) {
				runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketManual, at(-1), at(90), SubscriptionGracePeriod, 0)
			}, 0},
			{"nothing", func(networkId server.Id) {}, 0},
		}
		for name, buy := range buys {
			for _, plan := range plans {
				networkId := secondSubscriptionTestNetwork(t, ctx)
				plan.add(networkId)
				started := time.Duration(0)
				for i := range 2 {
					if i == 1 && name == "a Pro month" {
						// the days added are known by the second their month starts in: of
						// two months paid in the same one, the later's would be missing
						time.Sleep(time.Until(now.Add(started).Truncate(time.Second).Add(time.Second)))
					}
					transaction := "0xoverlap-" + server.NewId().String()
					before := server.NowUtc()
					for range 2 {
						connect.AssertEqual(t, buy(networkId, transaction), nil)
					}
					term := model.GetProTerm(ctx, networkId, model.SubscriptionMarketX402, transaction)
					if term == nil || !term.PaidEndTime.Equal(term.StartTime.Add(month)) {
						t.Fatalf("%s beside %s: the month is %+v", name, plan.name, term)
					}
					if i == 0 || name == "a Pro month" {
						if term.StartTime.Before(before) || server.NowUtc().Before(term.StartTime) {
							t.Fatalf("%s beside %s starts %s, not at its payment", name, plan.name, term.StartTime)
						}
					}
					if i == 0 {
						started = term.StartTime.Sub(now)
					}
					// every paid day, one after the other; a day passes for nobody
					// between the payments, a moment may
					want := now.Add(plan.paid + time.Duration(i+1)*month)
					end := model.GetPaidProCoverEnd(ctx, networkId, server.NowUtc())
					if end == nil || end.Before(want.Add(-time.Second)) || want.Add(started+time.Minute).Before(*end) {
						t.Fatalf("%s %d beside %s: the paid days end %v, want %s", name, i+1, plan.name, end, want)
					}
				}
				connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
			}
		}
	})
}

// The days an x402 month added go back when the plan they came from is refunded:
// nobody paid for them any more, and the month itself stays whole.
func TestX402MonthKeepsNoDaysOfARefundedPlan(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		networkId := secondSubscriptionTestNetwork(t, ctx)
		invoiceId := runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketStripe, now.Add(-10*runningPlanTestDay), now.Add(20*runningPlanTestDay), manualPaymentGracePeriod, model.UsdToNanoCents(5))
		transaction := "0xrefunded-" + server.NewId().String()
		sku := &X402Sku{SkuId: X402SkuProMonth, PriceUsd: 5, Pro: true, ByteCount: model.Pro().DataAmount(true)}
		connect.AssertEqual(t, x402GrantProMonth(ctx, networkId, sku, model.UsdToNanoCents(sku.PriceUsd), &X402SettleResponse{Success: true, Transaction: transaction, Network: "base"}, nil), nil)
		term := model.GetProTerm(ctx, networkId, model.SubscriptionMarketX402, transaction)
		windows := makeGoodSlideTestManualWindows(ctx, networkId)
		if len(windows) != 1 || windows[0][1].Sub(windows[0][0]).Round(time.Minute) != 20*runningPlanTestDay {
			t.Fatalf("the days added are %v, want 20", windows)
		}

		ended, err := model.EndReconciledEntitlementForNetworkTransactions(ctx, networkId, model.SubscriptionMarketStripe, []string{invoiceId}, term.StartTime)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, true)
		requirePaidUntil(t, ctx, "the refund", networkId, term.PaidEndTime)
	})
}
