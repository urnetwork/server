package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A coin term's windows by its renewal's transaction id: the renewal's start,
// end and paid end, and the Pro markers over exactly that window.
func paidCoverTestCoinTerm(t testing.TB, ctx context.Context, networkId server.Id, transactionId string) (window [2]time.Time, paidEndTime time.Time, markerCount int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT
					renewal.start_time,
					renewal.end_time,
					renewal.paid_end_time,
					(
						SELECT count(*)
						FROM transfer_balance balance
						WHERE
							balance.network_id = renewal.network_id AND
							balance.pro AND
							balance.start_time = renewal.start_time AND
							balance.end_time = renewal.end_time
					)
				FROM subscription_renewal renewal
				WHERE renewal.network_id = $1 AND renewal.transaction_id = $2
			`,
			networkId,
			transactionId,
		).Scan(&window[0], &window[1], &paidEndTime, &markerCount))
	})
	return
}

// A coin year that waits for a card year, with a gift year behind it: while the
// card year runs nothing moves; once it is refunded the coin year starts now,
// its renewal and marker together, its full length paid and its grace after
// that, and the gift year follows at its paid end. The network gets one cycle's
// data, and a second run changes nothing. Before, only gift years moved up, so
// the coin year left the network without Pro until the card year's old end.
func TestRebaseQueuedCoinTermMovesUp(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetGiftConfig(Testing_GiftConfig())()
		testingSetProData(t, 16*Mib)

		now := server.NowUtc().Truncate(time.Microsecond)
		day := 24 * time.Hour
		grace := 30 * day
		year := 365 * day

		for _, market := range []SubscriptionMarket{SubscriptionMarketMonero, SubscriptionMarketGamma} {
			networkId := giftTestNetwork(t, ctx, "synthetic-requeue-"+market)
			cardPaidEnd := now.Add(355 * day)
			cardTransactionId := giftTestPeriod(t, ctx, networkId, SubscriptionMarketStripe, now.Add(-10*day), cardPaidEnd, grace, UsdToNanoCents(40))
			coinTransactionId := giftTestPeriod(t, ctx, networkId, market, cardPaidEnd, cardPaidEnd.Add(year), grace, UsdToNanoCents(40))
			_, codes := giftTestCodes(t, ctx, 1, nil)
			gift := giftTestRedeem(t, ctx, networkId, codes[0].Secret)
			if gift.Error != nil || gift.Pro == nil || !gift.Pro.Queued {
				t.Fatalf("the gift behind the coin year answered %+v", gift)
			}

			if rebased := RebaseQueuedGiftYears(ctx, server.NowUtc()); len(rebased) != 0 {
				t.Fatalf("a covered queue moved: %v", rebased)
			}
			if ended := EndReconciledEntitlementForTransactions(ctx, SubscriptionMarketStripe, []string{cardTransactionId}, server.NowUtc()); len(ended) == 0 {
				t.Fatal("the card year was not ended")
			}

			sweep := server.NowUtc().Truncate(time.Microsecond)
			if rebased := RebaseQueuedGiftYears(ctx, sweep); rebased[networkId] != 2 {
				t.Fatalf("the sweep moved %v, want the coin year and the gift year", rebased)
			}
			window, paidEnd, markerCount := paidCoverTestCoinTerm(t, ctx, networkId, coinTransactionId)
			if !giftTestSameWindow(window, [2]time.Time{sweep, sweep.Add(year + grace)}) || !paidEnd.Equal(sweep.Add(year)) || markerCount != 1 {
				t.Fatalf("the moved coin year is %v, paid to %s, with %d markers; want it from %s, paid for a year", window, paidEnd, markerCount, sweep)
			}
			renewal, marker, codeWindow := giftTestYearWindows(t, ctx, networkId, codes[0], gift.TransferBalance.TransferBalanceId)
			want := [2]time.Time{paidEnd, paidEnd.Add(giftTestYear)}
			if !giftTestSameWindow(renewal, want) || !giftTestSameWindow(marker, want) || !giftTestSameWindow(codeWindow, want) {
				t.Fatalf("the gift year is renewal %v marker %v code %v, want %v", renewal, marker, codeWindow, want)
			}
			if !IsProNetwork(ctx, networkId) {
				t.Fatal("the network is not Pro once its coin year moved up")
			}
			if running := giftTestRunningCycleGrants(t, ctx, networkId, server.NowUtc()); running != 1 {
				t.Fatalf("the moved coin year has %d running cycle grants, want 1", running)
			}
			if again := RebaseQueuedGiftYears(ctx, server.NowUtc()); len(again) != 0 {
				t.Fatalf("a second sweep moved %v", again)
			}
		}
	})
}

// The end of the Pro a network has paid for: the latest paid end in any market,
// never a grace, a trial, a free grant or an ended window, and never before
// now. Outside a ReadCommitted transaction it is now.
func TestPaidProCoverEnd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		day := 24 * time.Hour
		grace := 30 * day
		networkId := giftTestNetwork(t, ctx, "synthetic-paid-cover")
		coverEnd := func(options ...any) (end time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				end = PaidProCoverEndInTx(tx, ctx, networkId, now)
			}, options...)
			return
		}
		requireEnd := func(name string, want time.Time) {
			if end := coverEnd(server.TxReadCommitted); !end.Equal(want) {
				t.Fatalf("%s: the paid Pro ends %s, want %s", name, end, want)
			}
			// what the balance says: nothing when a plan would start now
			end := GetPaidProCoverEnd(ctx, networkId, now)
			if (end == nil) != want.Equal(now) || end != nil && !end.Equal(want) {
				t.Fatalf("%s: a plan bought now is said to start %v, want %s", name, end, want)
			}
		}

		requireEnd("no plan", now)
		giftTestPeriod(t, ctx, networkId, SubscriptionMarketStripe, now.Add(-2*day), now.Add(12*day), grace, 0)
		requireEnd("a trial", now)
		giftTestPeriod(t, ctx, networkId, SubscriptionMarketStripe, now.Add(-40*day), now.Add(-10*day), grace, UsdToNanoCents(5))
		requireEnd("a period in its grace", now)
		giftTestPeriod(t, ctx, networkId, SubscriptionMarketApple, now.Add(-5*day), now.Add(25*day), day, UsdToNanoCents(5))
		requireEnd("a paid month", now.Add(25*day))
		queuedId := giftTestPeriod(t, ctx, networkId, SubscriptionMarketMonero, now.Add(25*day), now.Add(390*day), grace, UsdToNanoCents(40))
		requireEnd("a coin year that waits", now.Add(390*day))
		if end := coverEnd(); !end.Equal(now) {
			t.Fatalf("outside ReadCommitted the paid Pro ends %s, want now", end)
		}

		// a coin year taken back before it started covers nothing
		if ended := EndReconciledEntitlementForTransactions(ctx, SubscriptionMarketMonero, []string{queuedId}, now); len(ended) == 0 {
			t.Fatal("the waiting coin year was not ended")
		}
		requireEnd("the waiting coin year taken back", now.Add(25*day))
	})
}

// A store's free trial delays nothing either, though its renewal carries revenue:
// the App Store credit writes a cent for a price of zero, and the Google Play
// credit the plan's price. Before, a plan bought beside one started after it.
// Days given back for ones that were paid for and didn't arrive do count: a plan
// bought later started before them, and they ran out beside it.
func TestPaidProCoverEndOfTrialsAndDaysGivenBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		day := 24 * time.Hour
		coverEnd := func(networkId server.Id) time.Time {
			if end := GetPaidProCoverEnd(ctx, networkId, now); end != nil {
				return *end
			}
			return now
		}
		requireEnd := func(name string, networkId server.Id, want time.Time) {
			if end := coverEnd(networkId); !end.Equal(want) {
				t.Fatalf("%s: the paid Pro ends %s, want %s", name, end, want)
			}
		}
		appleTransaction := func(networkId server.Id, transactionId string, priceMilliunits int64) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO apple_subscription_transaction (transaction_id, notification_uuid, network_id, product_id, price_milliunits)
						VALUES ($1, $2, $3, 'synthetic_yearly', $4)
					`,
					transactionId,
					server.NewId(),
					networkId,
					priceMilliunits,
				))
			})
		}

		networkId := giftTestNetwork(t, ctx, "synthetic-apple-trial")
		trialId := giftTestPeriod(t, ctx, networkId, SubscriptionMarketApple, now.Add(-4*day), now.Add(10*day), day, UsdToNanoCents(0.01))
		appleTransaction(networkId, trialId, 0)
		requireEnd("an App Store trial", networkId, now)
		// a price that isn't in dollars carries the same cent, and is paid
		paidId := giftTestPeriod(t, ctx, networkId, SubscriptionMarketApple, now.Add(10*day), now.Add(40*day), day, UsdToNanoCents(0.01))
		appleTransaction(networkId, paidId, 5990)
		requireEnd("an App Store month in another currency", networkId, now.Add(40*day))

		networkId = giftTestNetwork(t, ctx, "synthetic-play-trial")
		giftTestPeriod(t, ctx, networkId, SubscriptionMarketGoogle, now.Add(-4*day), now.Add(10*day), day, UsdToNanoCents(5))
		requireEnd("a Google Play trial", networkId, now)
		// its row starts at the purchase's start, as the trial's
		giftTestPeriod(t, ctx, networkId, SubscriptionMarketGoogle, now.Add(-4*day), now.Add(40*day), day, UsdToNanoCents(5))
		requireEnd("the month Google Play charged after its trial", networkId, now.Add(40*day))

		networkId = giftTestNetwork(t, ctx, "synthetic-given-back")
		giftTestPeriod(t, ctx, networkId, SubscriptionMarketSolana, now.Add(-5*day), now.Add(25*day), 0, UsdToNanoCents(5))
		giveBack := func(transactionId string, start time.Time, end time.Time) {
			server.Raise(AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   SubscriptionTypeSupporter,
				StartTime:          start,
				EndTime:            end,
				SubscriptionMarket: SubscriptionMarketManual,
				TransactionId:      transactionId,
				PaidEndTime:        &end,
			}))
		}
		giveBack("", now.Add(25*day), now.Add(35*day))
		requireEnd("a free grant", networkId, now.Add(25*day))
		giveBack("makegood:synthetic", now.Add(25*day), now.Add(55*day))
		requireEnd("days given back", networkId, now.Add(55*day))
	})
}

// The kinds of days that carry no revenue and were paid for all the same: given back by
// support, and the rest of an App Store period that moved or was cut. Each returns when
// the network's Pro and its paid time end.
func paidCoverTestDaysWithoutRevenue(t testing.TB, ctx context.Context, now time.Time) map[string]func(networkId server.Id) (end time.Time, paidEnd time.Time) {
	t.Helper()
	day := 24 * time.Hour
	add := func(networkId server.Id, market SubscriptionMarket, transactionId string, grace time.Duration) (end time.Time, paidEnd time.Time) {
		paidEnd = now.Add(25 * day)
		end = paidEnd.Add(grace)
		server.Raise(AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   SubscriptionTypeSupporter,
			StartTime:          now.Add(-5 * day),
			EndTime:            end,
			SubscriptionMarket: market,
			TransactionId:      transactionId,
			PaidEndTime:        &paidEnd,
		}))
		AddTransferBalance(ctx, &TransferBalance{NetworkId: networkId, StartTime: now.Add(-5 * day), EndTime: end, Pro: true})
		return
	}
	return map[string]func(networkId server.Id) (time.Time, time.Time){
		"days given back": func(networkId server.Id) (time.Time, time.Time) {
			return add(networkId, SubscriptionMarketManual, "makegood:synthetic-"+networkId.String(), 0)
		},
		"an App Store rest": func(networkId server.Id) (time.Time, time.Time) {
			return add(networkId, SubscriptionMarketApple, "synthetic-rest-"+networkId.String(), day)
		},
	}
}

// A gift year redeemed inside days that were given back, or that moved with an App
// Store plan, starts after them. A billing hold and a store's free trial were paid for
// by nobody and delay nothing.
func TestGiftYearWaitsForPaidDaysWithoutRevenue(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetGiftConfig(Testing_GiftConfig())()
		testingSetProData(t, 16*Mib)
		now := server.NowUtc().Truncate(time.Microsecond)

		for name, give := range paidCoverTestDaysWithoutRevenue(t, ctx, now) {
			networkId := giftTestNetwork(t, ctx, "synthetic-gift-behind-"+name)
			end, _ := give(networkId)
			_, codes := giftTestCodes(t, ctx, 1, nil)
			result := giftTestRedeem(t, ctx, networkId, codes[0].Secret)
			if result.Error != nil || result.Pro == nil || !result.Pro.Queued || !result.Pro.StartTime.Equal(end) {
				t.Fatalf("%s: the gift answered %+v, want its year from %s", name, result.Pro, end)
			}
			if rebased := RebaseQueuedGiftYears(ctx, server.NowUtc()); len(rebased) != 0 {
				t.Fatalf("%s: the waiting year moved: %v", name, rebased)
			}
		}

		for name, give := range map[string]func(networkId server.Id){
			"a hold": func(networkId server.Id) {
				server.Raise(AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
					NetworkId:          networkId,
					SubscriptionType:   SubscriptionTypeSupporter,
					StartTime:          now.Add(-31 * 24 * time.Hour),
					EndTime:            now.Add(10 * 24 * time.Hour),
					SubscriptionMarket: SubscriptionMarketApple,
					TransactionId:      "synthetic-hold-" + networkId.String(),
				}))
			},
			"a Google Play trial": func(networkId server.Id) {
				giftTestPeriod(t, ctx, networkId, SubscriptionMarketGoogle, now.Add(-4*24*time.Hour), now.Add(10*24*time.Hour), 24*time.Hour, UsdToNanoCents(5))
			},
		} {
			networkId := giftTestNetwork(t, ctx, "synthetic-gift-now-"+name)
			give(networkId)
			_, codes := giftTestCodes(t, ctx, 1, nil)
			if result := giftTestRedeem(t, ctx, networkId, codes[0].Secret); result.Error != nil || result.Pro == nil || result.Pro.Queued {
				t.Fatalf("beside %s the gift answered %+v, want its year from now", name, result.Pro)
			}
		}
	})
}

// The hourly run leaves a coin year that waits for such days where it is, and moves it
// up once they are over early.
func TestRebaseLeavesATermBehindPaidDaysWithoutRevenue(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetGiftConfig(Testing_GiftConfig())()
		testingSetProData(t, 16*Mib)
		now := server.NowUtc().Truncate(time.Microsecond)
		day := 24 * time.Hour

		for name, give := range paidCoverTestDaysWithoutRevenue(t, ctx, now) {
			networkId := giftTestNetwork(t, ctx, "synthetic-coin-behind-"+name)
			_, paidEnd := give(networkId)
			coinTransactionId := giftTestPeriod(t, ctx, networkId, SubscriptionMarketMonero, paidEnd, paidEnd.Add(365*day), 30*day, UsdToNanoCents(40))
			if rebased := RebaseQueuedGiftYears(ctx, server.NowUtc()); len(rebased) != 0 {
				t.Fatalf("%s: the waiting coin year moved: %v", name, rebased)
			}
			if window, _, _ := paidCoverTestCoinTerm(t, ctx, networkId, coinTransactionId); !window[0].Equal(paidEnd) {
				t.Fatalf("%s: the coin year starts %s, want %s", name, window[0], paidEnd)
			}

			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`UPDATE subscription_renewal SET end_time = $2 WHERE network_id = $1 AND start_time < $2`,
					networkId,
					now,
				))
			})
			if rebased := RebaseQueuedGiftYears(ctx, server.NowUtc()); rebased[networkId] != 1 {
				t.Fatalf("%s: once the days are over the run moved %v, want the coin year", name, rebased)
			}
		}
	})
}
