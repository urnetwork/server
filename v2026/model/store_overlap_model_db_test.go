package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The days given back to the network, by start.
func storeOverlapTestRows(ctx context.Context, networkId server.Id) (windows [][2]time.Time) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT start_time, end_time
				FROM subscription_renewal
				WHERE network_id = $1 AND market = $2 AND transaction_id LIKE $3 || '%'
				ORDER BY start_time
			`,
			networkId,
			SubscriptionMarketManual,
			storeOverlapTransactionPrefix,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				window := [2]time.Time{}
				server.Raise(result.Scan(&window[0], &window[1]))
				windows = append(windows, window)
			}
		})
	})
	return
}

func requireStoreOverlapRows(t testing.TB, ctx context.Context, name string, networkId server.Id, want ...[2]time.Time) {
	t.Helper()
	got := storeOverlapTestRows(ctx, networkId)
	if len(got) != len(want) {
		t.Fatalf("%s: days given back %v, want %v", name, got, want)
	}
	for i := range want {
		if !got[i][0].Equal(want[i][0]) || !got[i][1].Equal(want[i][1]) {
			t.Fatalf("%s: days given back %v, want %v", name, got, want)
		}
	}
}

func storeOverlapTestGive(ctx context.Context, networkId server.Id, market SubscriptionMarket, start time.Time, paidEnd time.Time, now time.Time) (added time.Duration) {
	server.Tx(ctx, func(tx server.PgTx) {
		added = GiveBackStoreOverlapInTx(tx, ctx, networkId, market, start, paidEnd, now)
	}, server.TxReadCommitted)
	return
}

// A store's charged period gives back what another paid window covers of it, once,
// after everything the network has paid for, and nothing for days nobody paid for
// twice.
func TestStoreOverlapIsGivenBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Second)
		day := 24 * time.Hour
		paid := UsdToNanoCents(5)
		type window struct {
			market  SubscriptionMarket
			start   int
			end     int
			grace   int
			revenue NanoCents
		}
		month := window{SubscriptionMarketApple, 0, 30, 1, paid}

		for name, test := range map[string]struct {
			others []window
			store  window
			added  int
			from   int
		}{
			"no other plan":                       {nil, month, 0, 0},
			"a coin year":                         {[]window{{SubscriptionMarketMonero, -10, 200, 30, paid}}, month, 30, 200},
			"a gift year":                         {[]window{{SubscriptionMarketGift, -10, 200, 0, 0}}, month, 30, 200},
			"a card month that ends sooner":       {[]window{{SubscriptionMarketStripe, -20, 10, 30, paid}}, month, 10, 30},
			"a plan that starts later":            {[]window{{SubscriptionMarketMonero, 30, 395, 30, paid}}, month, 0, 0},
			"a plan that starts on the way":       {[]window{{SubscriptionMarketMonero, 20, 385, 30, paid}}, month, 10, 385},
			"two plans at once":                   {[]window{{SubscriptionMarketMonero, -10, 20, 30, paid}, {SubscriptionMarketGamma, -5, 25, 30, paid}}, month, 25, 30},
			"a card trial":                        {[]window{{SubscriptionMarketStripe, -4, 10, 30, 0}}, month, 0, 0},
			"a free grant":                        {[]window{{SubscriptionMarketManual, -4, 100, 1, 0}}, month, 0, 0},
			"a card month in its grace":           {[]window{{SubscriptionMarketStripe, -31, -1, 30, paid}}, month, 0, 0},
			"the same store's period":             {[]window{{SubscriptionMarketApple, -20, 10, 1, paid}}, month, 0, 0},
			"a Google Play month":                 {[]window{{SubscriptionMarketGoogle, -20, 10, 1, paid}}, month, 10, 30},
			"a Google Play trial":                 {[]window{{SubscriptionMarketGoogle, -4, 10, 1, paid}}, month, 0, 0},
			"the rest of an App Store period":     {[]window{{SubscriptionMarketApple, -10, 20, 1, 0}}, window{SubscriptionMarketGoogle, 0, 30, 1, paid}, 20, 30},
			"a yearly plan beside its last weeks": {[]window{{SubscriptionMarketMonero, -345, 20, 30, paid}}, window{SubscriptionMarketApple, 0, 365, 1, paid}, 20, 365},
		} {
			networkId := giftTestNetwork(t, ctx, "synthetic-overlap-"+server.NewId().String())
			at := func(days int) time.Time { return now.Add(time.Duration(days) * day) }
			for _, w := range append(test.others, test.store) {
				giftTestPeriod(t, ctx, networkId, w.market, at(w.start), at(w.end), time.Duration(w.grace)*day, w.revenue)
			}
			want := [][2]time.Time{}
			if 0 < test.added {
				want = append(want, [2]time.Time{at(test.from), at(test.from + test.added)})
			}
			// the store sends its notice twice
			for i, added := range []int{test.added, 0} {
				if got := storeOverlapTestGive(ctx, networkId, test.store.market, at(test.store.start), at(test.store.end), now); got != time.Duration(added)*day {
					t.Fatalf("beside %s, call %d gave back %s, want %d days", name, i+1, got, added)
				}
				requireStoreOverlapRows(t, ctx, name, networkId, want...)
			}
		}
	})
}

// Each renewal of the store's plan gives back its own overlap, behind the days
// given back before it. What is no longer paid for goes again, and what is behind
// it moves up: a refunded store period's days, also when the period is over, and
// all days when the other plan is taken back.
func TestStoreOverlapFollowsRefunds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Second)
		day := 24 * time.Hour
		at := func(days int) time.Time { return now.Add(time.Duration(days) * day) }
		paid := UsdToNanoCents(5)
		network := func() (networkId server.Id, coinId string, storeIds []string) {
			networkId = giftTestNetwork(t, ctx, "synthetic-overlap-refund-"+server.NewId().String())
			coinId = giftTestPeriod(t, ctx, networkId, SubscriptionMarketMonero, at(-100), at(265), 30*day, UsdToNanoCents(40))
			for _, start := range []int{-60, -30, 0} {
				storeIds = append(storeIds, giftTestPeriod(t, ctx, networkId, SubscriptionMarketApple, at(start), at(start+30), day, paid))
				if added := storeOverlapTestGive(ctx, networkId, SubscriptionMarketApple, at(start), at(start+30), at(start)); added != 30*day {
					t.Fatalf("the period from day %d gave back %s, want 30 days", start, added)
				}
			}
			requireStoreOverlapRows(t, ctx, "three months", networkId,
				[2]time.Time{at(265), at(295)}, [2]time.Time{at(295), at(325)}, [2]time.Time{at(325), at(355)})
			if end := GetPaidProCoverEnd(ctx, networkId, now); end == nil || !end.Equal(at(355)) {
				t.Fatalf("a plan bought now would start %v, want after the days given back, %s", end, at(355))
			}
			return
		}

		// the running store period is refunded
		networkId, _, storeIds := network()
		EndReconciledEntitlementForTransactions(ctx, SubscriptionMarketApple, storeIds[2:], now)
		requireStoreOverlapRows(t, ctx, "the running period refunded", networkId, [2]time.Time{at(265), at(295)}, [2]time.Time{at(295), at(325)})

		// one that is over, which no end cuts
		networkId, _, storeIds = network()
		for range 2 {
			EndReconciledEntitlementForTransactions(ctx, SubscriptionMarketApple, storeIds[:1], now)
			server.Tx(ctx, func(tx server.PgTx) {
				RevokeStoreOverlapInTx(tx, ctx, SubscriptionMarketApple, storeIds[0], now)
			}, server.TxReadCommitted)
			requireStoreOverlapRows(t, ctx, "a past period refunded", networkId, [2]time.Time{at(265), at(295)}, [2]time.Time{at(295), at(325)})
		}

		// the running month is upgraded to a year on its 10th day: the year gives
		// back only the days after the month's, up to the end of the days given back
		// before it, which run beside the year too
		networkId, _, _ = network()
		giftTestPeriod(t, ctx, networkId, SubscriptionMarketApple, at(10), at(375), day, UsdToNanoCents(40))
		for i, added := range []time.Duration{325 * day, 0} {
			if got := storeOverlapTestGive(ctx, networkId, SubscriptionMarketApple, at(10), at(375), at(10)); got != added {
				t.Fatalf("the upgrade, call %d gave back %s, want %s", i+1, got, added)
			}
			requireStoreOverlapRows(t, ctx, "upgraded to a year", networkId, [2]time.Time{at(265), at(295)}, [2]time.Time{at(295), at(325)},
				[2]time.Time{at(325), at(355)}, [2]time.Time{at(375), at(700)})
		}

		// the coin year is taken back: the store periods overlapped it until now,
		// and what is left of that starts where the store's period ends
		networkId, coinId, _ := network()
		EndReconciledEntitlementForTransactions(ctx, SubscriptionMarketMonero, []string{coinId}, now)
		requireStoreOverlapRows(t, ctx, "the coin year taken back", networkId, [2]time.Time{at(30), at(60)}, [2]time.Time{at(60), at(90)})
	})
}

// A month whose window a refund cut on its tenth day, and whose money comes back after
// it: the month's twenty days without a window are given back, and the ten before as
// far as another plan covered them, once. They stay when that plan is taken back, and
// go with the month when it is refunded after all, also when they run already. A month
// from before paid_end_time is no different.
func TestShutPeriodIsGivenBackOnceItIsOver(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Second)
		day := 24 * time.Hour
		at := func(days int) time.Time { return now.Add(time.Duration(days) * day) }
		giveBack := func(networkId server.Id, storeId string, at time.Time, paidEnd time.Time) (added time.Duration) {
			server.Tx(ctx, func(tx server.PgTx) {
				added = GiveBackEndedStorePeriodInTx(tx, ctx, networkId, SubscriptionMarketApple, storeId, paidEnd, at)
			}, server.TxReadCommitted, server.OptNoRetry())
			return
		}
		network := func(coin bool, legacy bool) (networkId server.Id, coinId string, storeId string) {
			networkId = giftTestNetwork(t, ctx, "synthetic-shut-"+server.NewId().String())
			if coin {
				coinId = giftTestPeriod(t, ctx, networkId, SubscriptionMarketMonero, at(-100), at(265), 30*day, UsdToNanoCents(40))
			}
			storeId = giftTestPeriod(t, ctx, networkId, SubscriptionMarketApple, at(-60), at(-30), day, UsdToNanoCents(5))
			EndReconciledEntitlementForTransactions(ctx, SubscriptionMarketApple, []string{storeId}, at(-50))
			if legacy {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `UPDATE subscription_renewal SET paid_end_time = NULL WHERE network_id = $1 AND transaction_id = $2`, networkId, storeId))
				})
			}
			for i, step := range []struct {
				at    time.Time
				added int
			}{{at(-31), 0}, {now, 20}, {now, 0}} {
				if coin && 0 < step.added {
					step.added = 30
				}
				if added := giveBack(networkId, storeId, step.at, at(-30)); added != time.Duration(step.added)*day {
					t.Fatalf("call %d gave back %s, want %d days", i+1, added, step.added)
				}
			}
			return
		}
		refund := func(storeId string, now time.Time) (endedNetworkIds []server.Id) {
			server.Tx(ctx, func(tx server.PgTx) {
				endedNetworkIds = RevokeStoreOverlapInTx(tx, ctx, SubscriptionMarketApple, storeId, now)
			}, server.TxReadCommitted, server.OptNoRetry())
			return
		}

		for _, legacy := range []bool{false, true} {
			networkId, coinId, _ := network(true, legacy)
			requireStoreOverlapRows(t, ctx, "beside a coin year", networkId, [2]time.Time{at(265), at(295)})
			EndReconciledEntitlementForTransactions(ctx, SubscriptionMarketMonero, []string{coinId}, now)
			requireStoreOverlapRows(t, ctx, "the coin year taken back", networkId, [2]time.Time{now, at(30)})

			networkId, _, storeId := network(true, legacy)
			if ended := refund(storeId, now); len(ended) != 0 {
				t.Fatalf("a refund ended days that hadn't started: %v", ended)
			}
			requireStoreOverlapRows(t, ctx, "refunded before they start", networkId)

			networkId, _, storeId = network(false, legacy)
			requireStoreOverlapRows(t, ctx, "with nothing else", networkId, [2]time.Time{now, at(20)})
			for i, want := range []int{1, 0} {
				if ended := refund(storeId, at(5)); len(ended) != want {
					t.Fatalf("refund %d ended the days of %d networks, want %d", i+1, len(ended), want)
				}
				requireStoreOverlapRows(t, ctx, "refunded while they run", networkId, [2]time.Time{now, at(5)})
			}
		}

		// a month nothing cut has no rest
		networkId := giftTestNetwork(t, ctx, "synthetic-shut-none")
		storeId := giftTestPeriod(t, ctx, networkId, SubscriptionMarketApple, at(-60), at(-30), day, UsdToNanoCents(5))
		if added := giveBack(networkId, storeId, now, at(-30)); added != 0 {
			t.Fatalf("a month that ran gave back %s", added)
		}
	})
}

// A gift year redeemed beside a card plan waits for the card's paid days and their
// grace. The renewal that runs over it adds the days it covers after the year, once,
// and the hourly reconciliation moves nothing. Before, a card plan that renewed
// beside a gift year used the year up unseen.
func TestCardRenewalOverAGiftYearIsGivenBack(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetGiftConfig(Testing_GiftConfig())()
		now := server.NowUtc().Truncate(time.Second)
		day := 24 * time.Hour
		at := func(days int) time.Time { return now.Add(time.Duration(days) * day) }
		paid := UsdToNanoCents(5)

		networkId := giftTestNetwork(t, ctx, "synthetic-gift-card-renewal")
		giftTestPeriod(t, ctx, networkId, SubscriptionMarketStripe, at(-10), at(20), 30*day, paid)
		_, codes := giftTestCodes(t, ctx, 1, nil)
		giftTestRedeem(t, ctx, networkId, codes[0].Secret)
		giftEnd, ok := NetworkLastGiftWindowEnd(ctx, networkId)
		if !ok || giftEnd.Before(at(50+364)) {
			t.Fatalf("the gift year ends %s (redeemed %t), want it after the card's grace", giftEnd, ok)
		}

		for _, renewal := range []struct {
			name  string
			start int
			want  [][2]time.Time
		}{
			{"a renewal before the gift year", 20, nil},
			{"the renewal over its first month", 50, [][2]time.Time{{giftEnd, giftEnd.Add(30 * day)}}},
			{"the renewal over its second month", 80, [][2]time.Time{{giftEnd, giftEnd.Add(30 * day)}, {giftEnd.Add(30 * day), giftEnd.Add(60 * day)}}},
		} {
			giftTestPeriod(t, ctx, networkId, SubscriptionMarketStripe, at(renewal.start), at(renewal.start+30), 30*day, paid)
			for range 2 {
				storeOverlapTestGive(ctx, networkId, SubscriptionMarketStripe, at(renewal.start), at(renewal.start+30), now)
				requireStoreOverlapRows(t, ctx, renewal.name, networkId, renewal.want...)
			}
		}
		if rebased := RebaseQueuedGiftYears(ctx, server.NowUtc()); rebased[networkId] != 0 {
			t.Fatalf("the hourly reconciliation moved %d terms of a covered network", rebased[networkId])
		}
		if end, _ := NetworkLastGiftWindowEnd(ctx, networkId); !end.Equal(giftEnd) {
			t.Fatalf("the gift year ends %s, want %s", end, giftEnd)
		}
	})
}
