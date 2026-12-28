package controller

// An App Store notification that Apple repeats after a later one was processed.
// Needs the test database (server.DefaultTestEnv). Every network and transaction
// is synthetic.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A renewal's first processed notification comes after its refund's. While the
// refund stands nothing credits the renewal, neither the notification nor the
// app's report. Once Apple takes the refund back, the report credits it, once.
func TestAppleRenewalAfterItsRefundCreditsNothingDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-late-renewal", userId)
		transactionId := "synthetic-late-renewal"
		purchase := server.NowUtc().Truncate(time.Millisecond).Add(-3 * 24 * time.Hour)
		claims := appleReversalDbClaims(networkId, transactionId, purchase, 30*24*time.Hour)
		report := func() string {
			result, err := VerifyAppleTransactionClaims(
				claims,
				[]string{appleRefundTestProductId},
				session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId}),
			)
			connect.AssertEqual(t, err, nil)
			return result.Status
		}
		assertRunning := func(step string, count int) {
			t.Helper()
			if got := activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple); got != count {
				t.Fatalf("%s: %d running plans, want %d", step, got, count)
			}
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), 0 < count)
		}

		appleReversalDbNotify(t, ctx, "REFUND", server.NewId().String(), claims)
		assertRunning("the refund", 0)
		appleReversalDbNotify(t, ctx, "DID_RENEW", server.NewId().String(), claims)
		assertRunning("the renewal's notification after its refund", 0)
		connect.AssertEqual(t, report(), VerifyPurchaseStatusInvalid)
		assertRunning("the app's report after the refund", 0)

		appleReversalDbNotify(t, ctx, "REFUND_REVERSED", server.NewId().String(), claims)
		connect.AssertEqual(t, report(), VerifyPurchaseStatusCredited)
		assertRunning("the report after the refund was taken back", 1)
		connect.AssertEqual(t, report(), VerifyPurchaseStatusAlreadyCredited)
		assertRunning("a second report", 1)

		// a refund holds back no other purchase
		appleReversalDbNotify(t, ctx, "REFUND", server.NewId().String(), claims)
		assertRunning("a second refund", 0)
		nextClaims := appleReversalDbClaims(networkId, transactionId+"-next", server.NowUtc().Truncate(time.Millisecond), 30*24*time.Hour)
		appleReversalDbNotify(t, ctx, "SUBSCRIBED", server.NewId().String(), nextClaims)
		assertRunning("the next purchase", 1)
	})
}

// A refund's notification comes after its reversal's: Apple took the refund back, so
// the plan runs on, whether the reconcile had ended it for the refund or nothing had.
// A refund that Apple signed after the reversal ends it.
func TestAppleRefundAfterItsReversalEndsNothingDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		for _, name := range []string{"untouched", "ended-by-the-reconcile"} {
			networkId, userId := server.NewId(), server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "synthetic-late-refund-"+name, userId)
			transactionId := "synthetic-late-refund-" + name
			now := server.NowUtc().Truncate(time.Millisecond)
			claims := appleReversalDbClaims(networkId, transactionId, now.Add(-3*24*time.Hour), 30*24*time.Hour)
			notify := func(notificationType string, signedTime time.Time) {
				_, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
					NotificationType: notificationType,
					NotificationUUID: server.NewId().String(),
					SignedDate:       signedTime.UnixMilli(),
					TransactionInfo:  claims,
				}, []string{appleRefundTestProductId})
				connect.AssertEqual(t, err, nil)
			}
			assertPlan := func(step string, count int, status string) {
				t.Helper()
				if got := activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple); got != count {
					t.Fatalf("%s, %s: %d running plans, want %d", name, step, got, count)
				}
				connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), 0 < count)
				result, err := VerifyAppleTransactionClaims(
					claims,
					[]string{appleRefundTestProductId},
					session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId}),
				)
				connect.AssertEqual(t, err, nil)
				if result.Status != status {
					t.Fatalf("%s, %s: the app's report answered %s, want %s", name, step, result.Status, status)
				}
			}

			notify("SUBSCRIBED", now.Add(-3*24*time.Hour))
			assertPlan("the purchase", 1, VerifyPurchaseStatusAlreadyCredited)
			if name == "ended-by-the-reconcile" {
				server.Tx(ctx, func(tx server.PgTx) {
					model.EndReconciledEntitlementForTransactionsInTx(tx, ctx, model.SubscriptionMarketApple, []string{transactionId}, server.NowUtc())
					server.Raise(model.AddPaymentReconciliationEventInTx(tx, ctx, &model.PaymentReconciliationEvent{
						RunId:     server.NewId(),
						Store:     model.SubscriptionMarketApple,
						NetworkId: &networkId,
						Action:    model.PaymentReconcileActionEnded,
						Evidence:  transactionId,
						Details:   map[string]any{"status": appleStatusRevoked},
					}))
					server.RaisePgResult(tx.Exec(
						ctx,
						`UPDATE payment_reconciliation_event SET event_time = $1 WHERE evidence = $2`,
						now.Add(-12*time.Hour),
						transactionId,
					))
				}, server.TxReadCommitted, server.OptNoRetry())
				assertPlan("the reconcile's end", 0, VerifyPurchaseStatusInvalid)
			}

			notify("REFUND_REVERSED", now.Add(-2*time.Hour))
			assertPlan("the reversal", 1, VerifyPurchaseStatusAlreadyCredited)
			notify("REFUND", now.Add(-24*time.Hour))
			assertPlan("the refund from before the reversal", 1, VerifyPurchaseStatusAlreadyCredited)
			connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketApple, model.PaymentReconcileActionRevoked, transactionId), 0)

			notify("REFUND", now.Add(-time.Hour))
			assertPlan("a refund from after the reversal", 0, VerifyPurchaseStatusInvalid)
		}
	})
}
