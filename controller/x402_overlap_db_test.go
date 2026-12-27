package controller

// A month paid by x402 beside Pro the network has paid for already, against the test
// database.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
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
						// a second month paid in the first's second starts in the one before
						if term.StartTime.Before(before.Add(-time.Duration(i)*time.Second)) || server.NowUtc().Before(term.StartTime) {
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

// A program can pay for several months at once. Each month's days are added, also when
// the payments fall into one second, a Team month follows the one before it, and a
// payment credited again adds none.
func TestX402MonthsPaidInOneSecondAddAllTheirDays(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		month := 30 * runningPlanTestDay

		pays := map[string]func(tx server.PgTx, networkId server.Id, transaction string, at time.Time) error{
			"Pro": func(tx server.PgTx, networkId server.Id, transaction string, at time.Time) error {
				sku := &X402Sku{SkuId: X402SkuProMonth, PriceUsd: 5, Pro: true, ByteCount: model.Pro().DataAmount(true)}
				_, err := x402GrantProMonthInTx(tx, ctx, networkId, sku, model.UsdToNanoCents(sku.PriceUsd), &X402SettleResponse{Success: true, Transaction: transaction, Network: "base"}, nil, at, at.Add(x402ProMonthDuration+manualPaymentGracePeriod))
				return err
			},
			"Team": func(tx server.PgTx, networkId server.Id, transaction string, at time.Time) error {
				_, _, err := model.GrantTeamX402MonthInTx(ctx, tx, networkId, transaction, &model.TeamX402Prices{MonthUsd: 10, IncludedSeats: 3}, model.UsdToNanoCents(10), at)
				return err
			},
		}
		for _, kinds := range [][]string{{"Pro", "Pro", "Pro"}, {"Pro", "Team", "Team"}, {"Team", "Pro", "Team"}} {
			networkId := secondSubscriptionTestNetwork(t, ctx)
			second := server.NowUtc().Truncate(time.Second)
			teamMonths := 0
			for i, kind := range kinds {
				// each month moves by less than the seconds paid for before it
				slack := time.Duration(i+1) * time.Second
				near := func(got time.Time, want time.Time) bool {
					return !got.Before(want.Add(-slack)) && !want.Add(slack).Before(got)
				}
				transaction := "0xsecond-" + server.NewId().String()
				at := second.Add(time.Duration(i+1) * 100 * time.Millisecond)
				server.Tx(ctx, func(tx server.PgTx) {
					server.Raise(pays[kind](tx, networkId, transaction, at))
				}, server.TxReadCommitted)
				if kind == "Pro" {
					// the same payment again
					server.Tx(ctx, func(tx server.PgTx) {
						server.Raise(pays[kind](tx, networkId, transaction, at))
					}, server.TxReadCommitted)
				}

				start := at
				if kind == "Team" {
					start = at.Add(time.Duration(teamMonths) * month)
					teamMonths += 1
				}
				term := model.GetProTerm(ctx, networkId, model.SubscriptionMarketX402, transaction)
				if term == nil || !term.PaidEndTime.Equal(term.StartTime.Add(month)) || !near(term.StartTime, start) || start.Before(term.StartTime) {
					t.Fatalf("%v: month %d is %+v, paid at %s", kinds, i+1, term, at)
				}
				want := second.Add(time.Duration(i+1) * month)
				if end := model.GetPaidProCoverEnd(ctx, networkId, at); end == nil || !near(*end, want) {
					t.Fatalf("%v: after %d payments the paid days end %v, want %s", kinds, i+1, end, want)
				}
				if 0 < teamMonths {
					want := second.Add(time.Duration(teamMonths) * month)
					if plan := model.GetTeamPlan(ctx, networkId, at); !plan.Live || !near(*plan.EndTime, want) {
						t.Fatalf("%v: after %d payments the Team plan is %+v, want it to %s", kinds, i+1, plan, want)
					}
				}
			}
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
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
