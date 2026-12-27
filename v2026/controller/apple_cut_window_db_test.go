package controller

// App Store purchases credited by the notification handler from before the
// apple_subscription_transaction ledger, whose window names the app transaction:
// what a window that ended early gives back, and what a refund ends. Needs the test
// database (server.DefaultTestEnv). Every network and transaction is synthetic.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A time within the last second whose fraction is never zero, as the time an end
// writes.
func appleCutWindowNow() time.Time {
	return server.NowUtc().Truncate(time.Second).Add(-877 * time.Millisecond)
}

// The end the handler from before the ledger wrote for the claims.
func appleCutWindowOldEnd(claims map[string]any) time.Time {
	return time.UnixMilli(int64(claims["expiresDate"].(float64))).UTC().Truncate(time.Second).Add(SubscriptionGracePeriod)
}

// What the network's balances were recorded to have earned.
func appleCutWindowSubsidy(ctx context.Context, networkId server.Id) (total model.NanoCents) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COALESCE(SUM(subsidy_net_revenue_nano_cents), 0)::bigint FROM transfer_balance WHERE network_id = $1`,
			networkId,
		).Scan(&total))
	})
	return
}

// A plan whose window ended early while the App Store says it stands gets the rest up
// to the paid end, once, whichever report comes first, and nothing is sold twice.
func TestAppleCutWindowGivesBackItsRestOnceDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := appleCutWindowNow()

		reports := map[string]func(networkId server.Id, userId server.Id, claims map[string]any) bool{
			"restore": func(networkId server.Id, userId server.Id, claims map[string]any) bool {
				result, err := VerifyAppleTransactionClaims(claims, products, session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId}))
				connect.AssertEqual(t, err, nil)
				return result.Status == VerifyPurchaseStatusCredited
			},
			"notification": func(networkId server.Id, userId server.Id, claims map[string]any) bool {
				processed, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
					NotificationType: "SUBSCRIBED",
					NotificationUUID: server.NewId().String(),
					SignedDate:       now.UnixMilli(),
					TransactionInfo:  claims,
				}, products)
				connect.AssertEqual(t, err, nil)
				return processed
			},
			"reconciler": func(networkId server.Id, userId server.Id, claims map[string]any) bool {
				credited, _, err := appleReconcileCreditTransaction(ctx, claims, products, false)
				connect.AssertEqual(t, err, nil)
				return credited
			},
		}
		for name, report := range reports {
			networkId, userId := server.NewId(), server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "synthetic-cut-"+name, userId)
			transactionId := "synthetic-cut-" + name
			claims := appleMoveDbClaims(networkId, transactionId+"-orig", transactionId, now.Add(-20*24*time.Hour))
			oldEnd := appleCutWindowOldEnd(claims)
			appleMoveDbEndedCreditBeforeLedger(t, ctx, networkId, transactionId+"-app", now.Add(-20*24*time.Hour+time.Minute), oldEnd, now)

			for _, credited := range []bool{true, false} {
				if report(networkId, userId, claims) != credited {
					t.Fatalf("%s: credited is not %t", name, credited)
				}
				connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
				connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 1)
				windowEnd := appleRefundTestWindowEnd(t, ctx, networkId, transactionId)
				connect.AssertEqual(t, windowEnd.Truncate(time.Second).Equal(oldEnd), true)
				if revenue := appleMoveDbRevenue(ctx, networkId); revenue != model.UsdToNanoCents(3.5) {
					t.Fatalf("%s: the plans record %d nano cents, want the one sale's %d", name, revenue, model.UsdToNanoCents(3.5))
				}
				connect.AssertEqual(t, appleCutWindowSubsidy(ctx, networkId), model.UsdToNanoCents(3.5))
			}

			// a refund still ends it
			appleMoveDbRefund(t, ctx, claims, products, now)
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		}
	})
}

func appleMoveDbRefund(t testing.TB, ctx context.Context, claims map[string]any, products []string, now time.Time) {
	_, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
		NotificationType: "REFUND",
		NotificationUUID: server.NewId().String(),
		SignedDate:       now.UnixMilli(),
		TransactionInfo:  appleHistoryTestWith(claims, map[string]any{"revocationDate": float64(now.UnixMilli())}),
	}, products)
	connect.AssertEqual(t, err, nil)
}

// A purchase that nothing credited is a sale, also when another plan of the account
// from before the ledger started after it and ran to its own end; and a purchase
// whose window ended early and that was refunded or is over gets nothing.
func TestAppleCutWindowIsNotAnotherPurchasesDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := appleCutWindowNow()
		day := 24 * time.Hour

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-cut-other-plan", server.NewId())
		otherStart := now.Add(-15 * day).Truncate(time.Second)
		appleMoveDbCreditBeforeLedger(ctx, networkId, "synthetic-cut-other-plan-app", otherStart, otherStart.Add(7*day))
		credited, _, err := appleReconcileCreditTransaction(ctx, appleMoveDbClaims(networkId, "synthetic-cut-sale-orig", "synthetic-cut-sale", now.Add(-20*day)), products, false)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, model.UsdToNanoCents(3.5) < appleMoveDbRevenue(ctx, networkId), true)

		for name, change := range map[string]map[string]any{
			"synthetic-cut-refunded": {"revocationDate": float64(now.Add(-day).UnixMilli())},
			"synthetic-cut-over":     {"purchaseDate": float64(now.Add(-40 * day).UnixMilli()), "expiresDate": float64(now.Add(-10 * day).UnixMilli())},
		} {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, server.NewId())
			claims := appleHistoryTestWith(appleMoveDbClaims(networkId, name+"-orig", name, now.Add(-20*day)), change)
			purchaseTime := time.UnixMilli(int64(claims["purchaseDate"].(float64))).UTC()
			cut := purchaseTime.Add(5 * day)
			appleMoveDbCreditBeforeLedger(ctx, networkId, name+"-app", purchaseTime.Add(time.Minute), cut)
			model.UpdateProNetwork(ctx, networkId)
			credited, _, err := appleReconcileCreditTransaction(ctx, claims, products, false)
			connect.AssertEqual(t, err, nil)
			if credited {
				t.Fatalf("%s was credited", name)
			}
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
			connect.AssertEqual(t, appleMoveDbRevenue(ctx, networkId), model.UsdToNanoCents(3.5))
		}
	})
}

// The App Store's notice of a refund names the transaction, and the window of a
// credit from before the ledger names the app transaction. The notice ends that window
// too, only on the account the purchase names.
func TestAppleRefundNoticeEndsAWindowFromBeforeTheLedgerDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := appleCutWindowNow()

		networkId, otherNetworkId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-old-refund", server.NewId())
		model.Testing_CreateNetwork(ctx, otherNetworkId, "synthetic-old-refund-other", server.NewId())
		claims := appleMoveDbClaims(networkId, "synthetic-old-refund-orig", "synthetic-old-refund", now.Add(-20*24*time.Hour))
		for _, creditedNetworkId := range []server.Id{networkId, otherNetworkId} {
			appleMoveDbCreditBeforeLedger(ctx, creditedNetworkId, "synthetic-old-refund-app", now.Add(-20*24*time.Hour+time.Minute), appleCutWindowOldEnd(claims))
			connect.AssertEqual(t, model.IsProNetwork(ctx, creditedNetworkId), true)
		}

		appleMoveDbRefund(t, ctx, claims, products, now)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 0)
		connect.AssertEqual(t, appleRefundTestRefundEnded(ctx, "synthetic-old-refund"), true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, otherNetworkId), true)
	})
}

// A refund's notice without the purchase's dates is taken as any other, and ends the
// window that names the transaction.
func TestAppleRefundWithoutDatesEndsTheWindowItNamesDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := appleCutWindowNow()
		start := now.Add(-20 * 24 * time.Hour)

		for _, name := range []string{"ledger", "before-ledger"} {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "synthetic-no-dates-"+name, server.NewId())
			transactionId := "synthetic-no-dates-" + name
			claims := appleMoveDbClaims(networkId, transactionId+"-orig", transactionId, start)
			if name == "ledger" {
				_, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
					NotificationType: "SUBSCRIBED",
					NotificationUUID: server.NewId().String(),
					SignedDate:       now.UnixMilli(),
					TransactionInfo:  claims,
				}, products)
				connect.AssertEqual(t, err, nil)
			} else {
				appleMoveDbCreditBeforeLedger(ctx, networkId, transactionId+"-app", start.Add(time.Minute), appleCutWindowOldEnd(claims))
			}
			connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 1)

			undated := appleHistoryTestWith(claims, nil)
			for _, claim := range []string{"purchaseDate", "expiresDate", "price", "currency"} {
				delete(undated, claim)
			}
			appleMoveDbRefund(t, ctx, undated, products, now)
			ended := name == "ledger"
			if (activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple) == 0) != ended {
				t.Fatalf("%s: the refund ended its window is not %t", name, ended)
			}
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), !ended)
			connect.AssertEqual(t, appleRefundTestRefundEnded(ctx, transactionId), ended)
			connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketApple, model.PaymentReconcileActionRevoked, transactionId), 1)
		}
	})
}

// A proof of purchase from before a refund gives nothing back while the refund stands,
// whether the refund ended the window or found it ended. Once Apple takes the refund
// back, the account has its plan again, once.
func TestAppleProofFromBeforeARefundCreditsNothingDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := appleCutWindowNow()
		start := now.Add(-20 * 24 * time.Hour)

		for _, name := range []string{"cut-before", "cut-by-it"} {
			networkId, userId := server.NewId(), server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "synthetic-old-proof-"+name, userId)
			transactionId := "synthetic-old-proof-" + name
			claims := appleMoveDbClaims(networkId, transactionId+"-orig", transactionId, start)
			if name == "cut-before" {
				appleMoveDbEndedCreditBeforeLedger(t, ctx, networkId, transactionId+"-app", start.Add(time.Minute), appleCutWindowOldEnd(claims), now)
			} else {
				appleMoveDbCreditBeforeLedger(ctx, networkId, transactionId+"-app", start.Add(time.Minute), appleCutWindowOldEnd(claims))
			}
			prove := func() string {
				result, err := VerifyAppleTransactionClaims(claims, products, session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId}))
				connect.AssertEqual(t, err, nil)
				return result.Status
			}

			appleMoveDbRefund(t, ctx, claims, products, now)
			connect.AssertEqual(t, appleRefundTestRefundEnded(ctx, transactionId), name == "cut-by-it")
			for range 2 {
				if prove() == VerifyPurchaseStatusCredited {
					t.Fatalf("%s: the refunded purchase was credited", name)
				}
				connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), false)
				connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 0)
			}

			_, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
				NotificationType: "REFUND_REVERSED",
				NotificationUUID: server.NewId().String(),
				SignedDate:       now.UnixMilli(),
				TransactionInfo:  claims,
			}, products)
			connect.AssertEqual(t, err, nil)
			for range 2 {
				prove()
				connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
				connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 1)
				connect.AssertEqual(t, appleMoveDbRevenue(ctx, networkId), model.UsdToNanoCents(3.5))
			}
		}
	})
}

// Apple takes such a refund back: the rest of the window comes back with the notice,
// and a second notice adds nothing.
func TestAppleReversedRefundReopensAWindowFromBeforeTheLedgerDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := appleCutWindowNow()

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-old-reversal", server.NewId())
		claims := appleMoveDbClaims(networkId, "synthetic-old-reversal-orig", "synthetic-old-reversal", now.Add(-20*24*time.Hour))
		appleMoveDbCreditBeforeLedger(ctx, networkId, "synthetic-old-reversal-app", now.Add(-20*24*time.Hour+time.Minute), appleCutWindowOldEnd(claims))
		appleMoveDbRefund(t, ctx, claims, products, now)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)

		for range 2 {
			_, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
				NotificationType: "REFUND_REVERSED",
				NotificationUUID: server.NewId().String(),
				SignedDate:       now.UnixMilli(),
				TransactionInfo:  claims,
			}, products)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
			connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 1)
			connect.AssertEqual(t, appleMoveDbRevenue(ctx, networkId), model.UsdToNanoCents(3.5))
		}
	})
}

// The reconciler reads the refund whose notice it missed from the notification
// history, and such a window ends there too.
func TestAppleReconcilerHistoryRefundEndsAWindowFromBeforeTheLedgerDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := appleCutWindowNow()
		day := 24 * time.Hour

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-old-history", server.NewId())
		purchaseTime, expiresTime := now.Add(-200*day), now.Add(165*day)
		claims := appleHistoryTestTransaction(t, &networkId, "synthetic-old-history", appleHistoryTestYearly, purchaseTime, expiresTime)
		claims["revocationDate"] = now.Add(-3 * day).UnixMilli()
		env.add(t, "REFUND", now.Add(-3*day), claims)
		appleMoveDbCreditBeforeLedger(ctx, networkId, "synthetic-old-history-app", purchaseTime.Add(time.Minute), expiresTime.Truncate(time.Second).Add(SubscriptionGracePeriod))
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)

		for _, ended := range []int{1, 0} {
			result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Errors, 0)
			connect.AssertEqual(t, result.Ended, ended)
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		}
	})
}

// The renewal leg finds a refunded purchase beside one that runs: the refunded one's
// window ends, also when it is from before the ledger, and the other keeps Pro.
func TestAppleReconcilerEndsARefundedWindowFromBeforeTheLedgerBesideAPlanDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		appleEnv := newAppleReconcileTestEnv(t, []string{"supporter_yearly", "supporter"})
		now := appleCutWindowNow()
		day := 24 * time.Hour

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-old-two-groups", server.NewId())
		activeId, refundedId := "synthetic-old-two-groups-active", "synthetic-old-two-groups-refunded"
		activePurchase, activeExpires := now.Add(-10*day), now.Add(355*day)
		appleTestCredit(t, ctx, networkId, activeId, "supporter_yearly", activePurchase, activeExpires)
		activeEnd := appleRefundTestWindowEnd(t, ctx, networkId, activeId)
		refundedPurchase, refundedExpires := now.Add(-200*day), now.Add(165*day)
		appleMoveDbCreditBeforeLedger(ctx, networkId, refundedId+"-app", refundedPurchase.Add(time.Minute), refundedExpires.Truncate(time.Second).Add(SubscriptionGracePeriod))

		refundedClaims := appleTestTransactionClaims(t, networkId, refundedId, "supporter", refundedPurchase, refundedExpires)
		refundedClaims["revocationDate"] = now.Add(-day).UnixMilli()
		statuses := &appleSubscriptionStatusesResponse{
			Data: []*appleSubscriptionGroup{
				{LastTransactions: []*appleLastTransaction{{
					Status:                1,
					OriginalTransactionId: activeId,
					SignedTransactionInfo: appleTestJws(t, appleTestTransactionClaims(t, networkId, activeId, "supporter_yearly", activePurchase, activeExpires)),
				}}},
				{LastTransactions: []*appleLastTransaction{{
					Status:                5,
					OriginalTransactionId: refundedId,
					SignedTransactionInfo: appleTestJws(t, refundedClaims),
				}}},
			},
		}
		appleEnv.statuses[activeId] = statuses
		appleEnv.statuses[refundedId+"-app"] = statuses

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 1)
		connect.AssertEqual(t, appleRefundTestWindowEnd(t, ctx, networkId, refundedId+"-app").Before(server.NowUtc()), true)
		connect.AssertEqual(t, appleRefundTestRefundEnded(ctx, refundedId), true)
		connect.AssertEqual(t, appleRefundTestWindowEnd(t, ctx, networkId, activeId).Equal(activeEnd), true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
	})
}
