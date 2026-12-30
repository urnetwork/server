package model

// Database-backed tests of the make-good across an end and its restore
// (payment_make_good_slide_model.go). An end slides a make-good stacked after
// the cut window up to the cut; a won dispute, an App Store refund reversal or
// a gift year put back gives the window back, and then the make-good must move
// back after it, with one cycle grant running, so the network gets the paid
// time and the whole make-good, each month granted once (the owner's "Slide it
// to start now" of 2026-12-10, undone by the restore). Before, the make-good kept
// its slid start and overlapped the restored window, and the Stripe restore
// brought the cut window's cycle grant back beside the make-good's first. A
// gift year ended outside the shared end core, so a make-good stacked after a
// refunded gift year never slid, nor one stacked after gift years the hourly
// re-base moved up. Needs the test database (server.DefaultTestEnv). Every
// network, invoice, transaction and code is synthetic.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The network's cycle grants running at now: not ended, in window.
func makeGoodRestoreTestRunningGrants(t testing.TB, ctx context.Context, networkId server.Id, now time.Time) int {
	t.Helper()
	running := 0
	for _, row := range testingProCycleGrantedRows(t, ctx, networkId) {
		if row.endedTime == nil && !now.Before(row.startTime) && now.Before(row.endTime) {
			running += 1
		}
	}
	return running
}

// A dispute's clawback cuts a card window short and slides the make-good
// stacked after it up to the cut, granting its first cycle. The won dispute
// gives the window back: the make-good moves back to start at the window's
// paid end, and only the make-good's cycle grant runs, not the cut window's
// beside it.
func TestRestoreDisputedStripeEntitlementMovesTheMakeGoodBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testingSetProData(t, 10*Tib)
		now := testingProCycleClock()

		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "make-good-restore-stripe", server.NewId())
		invoiceId := "in_make_good_restore_" + server.NewId().String()
		startTime := now.Add(-10 * 24 * time.Hour)
		paidEndTime := now.Add(20 * 24 * time.Hour)
		grace := 30 * 24 * time.Hour
		makeGoodSlideTestPaid(t, ctx, networkId, SubscriptionMarketStripe, invoiceId, startTime, paidEndTime, grace)
		if !testingGrantProCycle(ctx, networkId, now.Add(-time.Hour)) {
			t.Fatal("no grant for the paid window")
		}
		makeGoodSlideTestMakeGood(t, ctx, networkId, paidEndTime, 365)

		if ended, err := EndReconciledEntitlementForNetworkTransactions(ctx, networkId, SubscriptionMarketStripe, []string{invoiceId}, now); err != nil || !ended {
			t.Fatalf("the clawback ended nothing: %t %v", ended, err)
		}
		assertMakeGoodSlideTestWindow(t, "after the clawback", makeGoodSlideTestMakeGoods(t, ctx, networkId)[0], now, 365)

		restoredAt := now.Add(time.Hour)
		var restored *ReconcileSubscriptionRenewal
		server.Tx(ctx, func(tx server.PgTx) {
			var err error
			restored, err = RestoreDisputedStripeEntitlementInTx(tx, ctx, networkId, invoiceId, startTime, paidEndTime, paidEndTime.Add(grace), restoredAt)
			server.Raise(err)
		}, server.TxReadCommitted, server.OptNoRetry())
		if restored == nil {
			t.Fatal("the won dispute restored nothing")
		}

		makeGoods := makeGoodSlideTestMakeGoods(t, ctx, networkId)
		if len(makeGoods) != 1 {
			t.Fatalf("%d make-goods, want 1", len(makeGoods))
		}
		assertMakeGoodSlideTestWindow(t, "after the won dispute", makeGoods[0], paidEndTime, 365)
		if running := makeGoodRestoreTestRunningGrants(t, ctx, networkId, restoredAt); running != 1 {
			t.Fatalf("%d cycle grants run after the won dispute, want 1: the month is granted once", running)
		}
		if !IsProNetworkFresh(ctx, networkId) {
			t.Fatal("not Pro after the won dispute")
		}
	})
}

// The App Store refund reversal gives back the window the refund cut, and the
// make-good the refund slid up moves back after it. The reversal already left
// the cut window's grant ended once a later cycle started.
func TestRestoreRefundedAppleEntitlementMovesTheMakeGoodBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testingSetProData(t, 10*Tib)
		now := testingProCycleClock()

		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "make-good-restore-apple", server.NewId())
		transactionId := "synthetic-make-good-restore-apple-" + server.NewId().String()
		purchaseTime := now.Add(-10 * 24 * time.Hour)
		paidEndTime := now.Add(20 * 24 * time.Hour)
		grace := 24 * time.Hour
		makeGoodSlideTestPaid(t, ctx, networkId, SubscriptionMarketApple, transactionId, purchaseTime, paidEndTime, grace)
		if !testingGrantProCycle(ctx, networkId, now.Add(-time.Hour)) {
			t.Fatal("no grant for the paid window")
		}
		makeGoodSlideTestMakeGood(t, ctx, networkId, paidEndTime, 365)

		if ended, err := EndReconciledEntitlementForNetworkTransactions(ctx, networkId, SubscriptionMarketApple, []string{transactionId}, now); err != nil || !ended {
			t.Fatalf("the refund ended nothing: %t %v", ended, err)
		}
		assertMakeGoodSlideTestWindow(t, "after the refund", makeGoodSlideTestMakeGoods(t, ctx, networkId)[0], now, 365)

		reversedAt := now.Add(time.Hour)
		var restored *ReconcileSubscriptionRenewal
		server.Tx(ctx, func(tx server.PgTx) {
			var err error
			restored, err = RestoreRefundedAppleEntitlementInTx(tx, ctx, networkId, transactionId, purchaseTime, paidEndTime, paidEndTime.Add(grace), reversedAt)
			server.Raise(err)
		}, server.TxReadCommitted, server.OptNoRetry())
		if restored == nil {
			t.Fatal("the reversal restored nothing")
		}

		assertMakeGoodSlideTestWindow(t, "after the reversal", makeGoodSlideTestMakeGoods(t, ctx, networkId)[0], paidEndTime, 365)
		if running := makeGoodRestoreTestRunningGrants(t, ctx, networkId, reversedAt); running != 1 {
			t.Fatalf("%d cycle grants run after the reversal, want 1", running)
		}
	})
}

// A month whose window a refund or a dispute cut on its tenth day, and whose money comes
// back twelve days later, with eight to go: the window comes back, and the twelve days
// are added after everything the network has paid for, less what a make-good that slid
// up covered of them, since that goes back whole. They stay when another plan is taken
// back, and a refund after all takes them again, also when they run already. A month
// from before paid_end_time is no different.
func TestRestoredPeriodGivesTheDaysItWasShut(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Second)
		day := 24 * time.Hour
		at := func(days int) time.Time { return now.Add(time.Duration(days) * day) }

		for _, market := range []SubscriptionMarket{SubscriptionMarketStripe, SubscriptionMarketApple} {
			for _, entry := range []struct {
				name   string
				coin   bool
				legacy bool
				// the days of a make-good behind the month
				makeGood int
				added    [][2]time.Time
			}{
				{"nothing else", false, false, 0, [][2]time.Time{{at(8), at(20)}}},
				{"nothing else", false, true, 0, [][2]time.Time{{at(8), at(20)}}},
				{"a make-good that covered six days", false, false, 6, [][2]time.Time{{at(14), at(20)}}},
				{"a make-good that covered them all", false, false, 365, nil},
				{"a coin year", true, false, 0, [][2]time.Time{{at(265), at(295)}}},
				{"a coin year", true, true, 0, [][2]time.Time{{at(265), at(295)}}},
			} {
				name := fmt.Sprintf("%s beside %s (legacy %t)", market, entry.name, entry.legacy)
				networkId := giftTestNetwork(t, ctx, "synthetic-shut-running-"+server.NewId().String())
				coinId := ""
				if entry.coin {
					coinId = giftTestPeriod(t, ctx, networkId, SubscriptionMarketMonero, at(-100), at(265), 30*day, UsdToNanoCents(40))
				}
				transactionId := giftTestPeriod(t, ctx, networkId, market, at(-22), at(8), day, UsdToNanoCents(5))
				if 0 < entry.makeGood {
					paidEnd := at(8 + entry.makeGood)
					server.Raise(AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
						NetworkId:          networkId,
						SubscriptionType:   SubscriptionTypeSupporter,
						StartTime:          at(8),
						EndTime:            paidEnd.Add(day),
						SubscriptionMarket: SubscriptionMarketManual,
						TransactionId:      MakeGoodTransactionId("test", server.NewId()),
						PaidEndTime:        &paidEnd,
					}))
				}
				EndReconciledEntitlementForTransactions(ctx, market, []string{transactionId}, at(-12))
				if entry.legacy {
					server.Tx(ctx, func(tx server.PgTx) {
						server.RaisePgResult(tx.Exec(ctx, `UPDATE subscription_renewal SET paid_end_time = NULL WHERE network_id = $1 AND transaction_id = $2`, networkId, transactionId))
					})
				}
				for i := range 2 {
					var restored *ReconcileSubscriptionRenewal
					server.Tx(ctx, func(tx server.PgTx) {
						var err error
						if market == SubscriptionMarketStripe {
							restored, err = RestoreDisputedStripeEntitlementInTx(tx, ctx, networkId, transactionId, at(-22), at(8), at(9), now)
						} else {
							restored, err = RestoreRefundedAppleEntitlementInTx(tx, ctx, networkId, transactionId, at(-22), at(8), at(9), now)
						}
						server.Raise(err)
					}, server.TxReadCommitted, server.OptNoRetry())
					if (restored != nil) != (i == 0) {
						t.Fatalf("%s: restore %d gave %+v", name, i+1, restored)
					}
					requireStoreOverlapRows(t, ctx, name, networkId, entry.added...)
				}
				if 0 < entry.makeGood {
					assertMakeGoodSlideTestWindow(t, name, makeGoodSlideTestMakeGoods(t, ctx, networkId)[0], at(8), entry.makeGood)
				}
				if entry.coin {
					// the ten days before the cut and the twelve after it
					EndReconciledEntitlementForTransactions(ctx, SubscriptionMarketMonero, []string{coinId}, now)
					requireStoreOverlapRows(t, ctx, name+", which is taken back", networkId, [2]time.Time{at(8), at(30)})
				}

				if market == SubscriptionMarketApple && entry.name == "nothing else" {
					server.Tx(ctx, func(tx server.PgTx) {
						RevokeStoreOverlapInTx(tx, ctx, market, transactionId, at(9))
					}, server.TxReadCommitted, server.OptNoRetry())
					requireStoreOverlapRows(t, ctx, name+", refunded while they run", networkId, [2]time.Time{at(8), at(9)})
				} else {
					EndReconciledEntitlementForTransactions(ctx, market, []string{transactionId}, now)
					requireStoreOverlapRows(t, ctx, name+", refunded", networkId)
				}
			}
		}
	})
}

// A refund of a redeemed gift ends its year (endGiftRenewalsInTx): the
// make-good stacked after the year slides up to the refund, and its first
// cycle is granted, so the network stays Pro.
func TestGiftYearRefundSlidesTheMakeGoodStackedAfterIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetGiftConfig(Testing_GiftConfig())()
		testingSetProData(t, 10*Tib)

		networkId := giftTestNetwork(t, ctx, "synthetic-make-good-gift-refund")
		order, codes := giftTestCodes(t, ctx, 1, nil)
		if result := giftTestRedeem(t, ctx, networkId, codes[0].Secret); result.Error != nil {
			t.Fatalf("redeem answered %+v", result)
		}
		year := giftTestRenewalOf(t, ctx, networkId, codes[0].BalanceCodeId)
		makeGoodSlideTestMakeGood(t, ctx, networkId, year.endTime, 30)

		now := testingProCycleClock().Add(time.Second)
		server.Tx(ctx, func(tx server.PgTx) {
			ClawbackBalanceCodesForPurchaseEventInTx(tx, ctx, order.StripeSessionId, now)
		}, server.TxReadCommitted, server.OptNoRetry())

		assertMakeGoodSlideTestWindow(t, "after the gift refund", makeGoodSlideTestMakeGoods(t, ctx, networkId)[0], now, 30)
		if !IsProNetworkFresh(ctx, networkId) {
			t.Fatal("not Pro after the gift refund: the make-good left a gap")
		}
		if running := makeGoodRestoreTestRunningGrants(t, ctx, networkId, now); running != 1 {
			t.Fatalf("%d cycle grants run after the gift refund, want the make-good's first", running)
		}
	})
}

// A gift order's lost dispute ends its redeemed year, and the make-good
// stacked after it slides up to the loss. When the dispute is then won, the
// year comes back: the make-good moves back after the year, and only one
// cycle grant runs.
func TestWonGiftDisputeMovesTheMakeGoodBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetGiftConfig(Testing_GiftConfig())()
		testingSetProData(t, 10*Tib)

		networkId := giftTestNetwork(t, ctx, "synthetic-make-good-gift-dispute")
		order, codes := giftTestCodes(t, ctx, 1, nil)
		if result := giftTestRedeem(t, ctx, networkId, codes[0].Secret); result.Error != nil {
			t.Fatalf("redeem answered %+v", result)
		}
		year := giftTestRenewalOf(t, ctx, networkId, codes[0].BalanceCodeId)
		makeGoodSlideTestMakeGood(t, ctx, networkId, year.endTime, 30)

		disputeId := "dp_synthetic_make_good_" + server.NewId().String()
		lostAt := testingProCycleClock().Add(time.Second)
		server.Tx(ctx, func(tx server.PgTx) {
			if loss := LoseGiftOrderDisputeInTx(tx, ctx, order.GiftOrderId, disputeId, lostAt); loss == nil || len(loss.EndedCodeIds) != 1 {
				t.Fatalf("the loss ended %+v, want the year", loss)
			}
		}, server.TxReadCommitted, server.OptNoRetry())
		assertMakeGoodSlideTestWindow(t, "after the loss", makeGoodSlideTestMakeGoods(t, ctx, networkId)[0], lostAt, 30)

		server.Tx(ctx, func(tx server.PgTx) {
			if restoration := WinGiftOrderDisputeInTx(tx, ctx, order.GiftOrderId, disputeId); restoration == nil || len(restoration.Codes) != 1 {
				t.Fatalf("the win restored %+v, want the year", restoration)
			}
		}, server.TxReadCommitted, server.OptNoRetry())

		assertMakeGoodSlideTestWindow(t, "after the win", makeGoodSlideTestMakeGoods(t, ctx, networkId)[0], year.endTime, 30)
		// read at the loss, which the make-good's first cycle starts at: the
		// test's clock, not the wall clock a second before it
		if running := makeGoodRestoreTestRunningGrants(t, ctx, networkId, lostAt); running != 1 {
			t.Fatalf("%d cycle grants run after the win, want 1", running)
		}
	})
}

// A gift redeemed during a card window is queued after it, and a make-good
// stacked after the gift. The card refund leaves the make-good in place (the
// queued year still covers up to it), and the hourly re-base moves the year up
// to start then: the make-good slides up behind the year, so the network has
// no gap between them.
func TestRebasedGiftYearsSlideTheMakeGoodStackedAfterThem(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetGiftConfig(Testing_GiftConfig())()
		testingSetProData(t, 10*Tib)
		now := testingProCycleClock()

		networkId := giftTestNetwork(t, ctx, "synthetic-make-good-gift-rebase")
		invoiceId := "in_make_good_gift_rebase_" + server.NewId().String()
		paidEndTime := now.Add(20 * 24 * time.Hour)
		makeGoodSlideTestPaid(t, ctx, networkId, SubscriptionMarketStripe, invoiceId, now.Add(-10*24*time.Hour), paidEndTime, 30*24*time.Hour)
		_, codes := giftTestCodes(t, ctx, 1, nil)
		if result := giftTestRedeem(t, ctx, networkId, codes[0].Secret); result.Error != nil || result.Pro == nil || !result.Pro.Queued {
			t.Fatalf("the queued redeem answered %+v", result)
		}
		year := giftTestRenewalOf(t, ctx, networkId, codes[0].BalanceCodeId)
		makeGoodSlideTestMakeGood(t, ctx, networkId, year.endTime, 30)

		if ended, err := EndReconciledEntitlementForNetworkTransactions(ctx, networkId, SubscriptionMarketStripe, []string{invoiceId}, now); err != nil || !ended {
			t.Fatalf("the refund ended nothing: %t %v", ended, err)
		}
		assertMakeGoodSlideTestWindow(t, "after the card refund", makeGoodSlideTestMakeGoods(t, ctx, networkId)[0], year.endTime, 30)

		rebaseAt := now.Add(time.Minute)
		if rebased := RebaseQueuedGiftYears(ctx, rebaseAt); rebased[networkId] != 1 {
			t.Fatalf("the re-base moved %d years, want 1", rebased[networkId])
		}
		rebasedYear := giftTestRenewalOf(t, ctx, networkId, codes[0].BalanceCodeId)
		if !rebasedYear.startTime.Equal(rebaseAt) {
			t.Fatalf("the year starts %s, want %s", rebasedYear.startTime, rebaseAt)
		}
		assertMakeGoodSlideTestWindow(t, "after the re-base", makeGoodSlideTestMakeGoods(t, ctx, networkId)[0], rebasedYear.endTime, 30)
	})
}
