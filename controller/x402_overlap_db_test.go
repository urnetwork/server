package controller

// A month paid by x402 beside Pro the network has paid for already, against the test
// database.

import (
	"context"
	"fmt"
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

// x402SameSecondTestPay credits a month of kind, "Pro" or "Team", paid at `at`, as a settled
// payment is: a Team month paid for a network that is no Team gives what one gave before Teams.
func x402SameSecondTestPay(ctx context.Context, tx server.PgTx, networkId server.Id, kind string, transaction string, at time.Time) error {
	if kind == "Team" {
		_, _, err := model.GrantSettledTeamX402MonthInTx(ctx, tx, networkId, transaction, &model.TeamX402Prices{MonthUsd: 10, IncludedSeats: 3}, model.UsdToNanoCents(10), at)
		return err
	}
	sku := &X402Sku{SkuId: X402SkuProMonth, PriceUsd: 5, Pro: true, ByteCount: model.Pro().DataAmount(true)}
	_, err := x402GrantProMonthInTx(tx, ctx, networkId, sku, model.UsdToNanoCents(sku.PriceUsd), &X402SettleResponse{Success: true, Transaction: transaction, Network: "base"}, nil, at, at.Add(x402ProMonthDuration+manualPaymentGracePeriod))
	return err
}

// x402SameSecondTestNear is whether two times differ by less than a second for each of
// the months paid in one second: each can start that much earlier.
func x402SameSecondTestNear(got time.Time, want time.Time, months int) bool {
	slack := time.Duration(months) * time.Second
	return !got.Before(want.Add(-slack)) && !want.Add(slack).Before(got)
}

// A program can pay for several months at once. Each month's days are added, also when
// the payments fall into one second, a Team month follows the one before it, and a
// payment credited again adds none.
func TestX402MonthsPaidInOneSecondAddAllTheirDays(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		month := 30 * runningPlanTestDay
		for _, kinds := range [][]string{{"Pro", "Pro", "Pro"}, {"Pro", "Team", "Team"}, {"Team", "Pro", "Team"}} {
			networkId := secondSubscriptionTestNetwork(t, ctx)
			second := server.NowUtc().Truncate(time.Second)
			teamMonths := 0
			for i, kind := range kinds {
				transaction := "0xsecond-" + server.NewId().String()
				at := second.Add(time.Duration(i+1) * 100 * time.Millisecond)
				credits := 1
				if kind == "Pro" {
					// the same payment again
					credits = 2
				}
				for range credits {
					server.Tx(ctx, func(tx server.PgTx) {
						server.Raise(x402SameSecondTestPay(ctx, tx, networkId, kind, transaction, at))
					}, server.TxReadCommitted)
				}

				start := at
				if kind == "Team" {
					start = at.Add(time.Duration(teamMonths) * month)
					teamMonths += 1
				}
				term := model.GetProTerm(ctx, networkId, model.SubscriptionMarketX402, transaction)
				if term == nil || !term.PaidEndTime.Equal(term.StartTime.Add(month)) || start.Before(term.StartTime) || !x402SameSecondTestNear(term.StartTime, start, i+1) {
					t.Fatalf("%v: month %d is %+v, paid at %s", kinds, i+1, term, at)
				}
				want := second.Add(time.Duration(i+1) * month)
				if end := model.GetPaidProCoverEnd(ctx, networkId, at); end == nil || !x402SameSecondTestNear(*end, want, i+1) {
					t.Fatalf("%v: after %d payments the paid days end %v, want %s", kinds, i+1, end, want)
				}
				if 0 < teamMonths {
					want := second.Add(time.Duration(teamMonths) * month)
					if plan := model.GetTeamPlan(ctx, networkId, at); !plan.Live || !x402SameSecondTestNear(*plan.EndTime, want, i+1) {
						t.Fatalf("%v: after %d payments the Team plan is %+v, want it to %s", kinds, i+1, plan, want)
					}
				}
			}
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
		}
	})
}

// The transactions waiting on the network's Pro grant lock in this database.
func x402SameSecondTestLockWaiters(ctx context.Context, networkId server.Id) (waiters int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT COUNT(*) FROM pg_locks
			WHERE locktype = 'advisory'
			  AND NOT granted
			  AND objsubid = 1
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			  AND ((classid::bigint << 32) | objid::bigint) = hashtextextended($1, 0)
			`,
			fmt.Sprintf("pro_grant_cycle/%s", networkId),
		).Scan(&waiters))
	})
	return
}

// Two payments in one second can be credited side by side. The second waits until the
// first is committed and then finds a second of its own: without the wait, neither
// credit sees the other's month, and the days of one are lost. The first credit's
// transaction stays open until the second waits on the network's lock, and fails the
// test when it doesn't in time.
func TestX402MonthsCreditedSideBySideAddAllTheirDays(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		month := 30 * runningPlanTestDay
		for _, kinds := range [][2]string{{"Pro", "Pro"}, {"Pro", "Team"}, {"Team", "Pro"}} {
			networkId := secondSubscriptionTestNetwork(t, ctx)
			second := server.NowUtc().Truncate(time.Second)
			transactions := [2]string{"0xfirst-" + server.NewId().String(), "0xsecond-" + server.NewId().String()}
			credit := func(i int, then func()) {
				server.Tx(ctx, func(tx server.PgTx) {
					server.Raise(x402SameSecondTestPay(ctx, tx, networkId, kinds[i], transactions[i], second.Add(time.Duration(i+1)*100*time.Millisecond)))
					then()
				}, server.TxReadCommitted)
			}
			secondDone := make(chan error, 1)
			started := false
			waited := false
			credit(0, func() {
				if started {
					return
				}
				started = true
				go func() {
					var creditErr error
					server.HandleError(func() {
						credit(1, func() {})
					}, func(err error) {
						creditErr = err
					})
					secondDone <- creditErr
				}()
				for deadline := time.Now().Add(2 * time.Minute); !waited && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					waited = 0 < x402SameSecondTestLockWaiters(ctx, networkId)
				}
			})
			connect.AssertEqual(t, <-secondDone, nil)
			connect.AssertEqual(t, waited, true)

			ends := map[int64]bool{}
			for _, transaction := range transactions {
				term := model.GetProTerm(ctx, networkId, model.SubscriptionMarketX402, transaction)
				if term == nil {
					t.Fatalf("%v: no month for %s", kinds, transaction)
				}
				ends[term.PaidEndTime.Unix()] = true
			}
			want := second.Add(2 * month)
			if end := model.GetPaidProCoverEnd(ctx, networkId, second.Add(time.Second)); end == nil || !x402SameSecondTestNear(*end, want, 2) {
				t.Fatalf("%v: the paid days end %v, want %s", kinds, end, want)
			}
			connect.AssertEqual(t, len(ends), 2)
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
