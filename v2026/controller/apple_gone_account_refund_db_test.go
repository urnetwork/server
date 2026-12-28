package controller

// The App Store's notice of a refund for a purchase whose account was deleted. Needs
// the test database (server.DefaultTestEnv). Every network and transaction is
// synthetic.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// An account is deleted, and then Apple refunds its purchase. The notice ends the
// window, once, so a restore finds nothing to move. A renewal of a deleted account is
// refused and recorded.
func TestAppleRefundAfterTheDeletionLeavesNothingToRestoreDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		products := []string{"supporter_monthly_26"}
		now := appleCutWindowNow()
		start := now.Add(-20 * 24 * time.Hour)

		for _, name := range []string{"ledger", "before-ledger"} {
			deletedNetworkId := server.NewId()
			model.Testing_CreateNetwork(ctx, deletedNetworkId, "synthetic-gone-"+name, server.NewId())
			transactionId := "synthetic-gone-" + name
			claims := appleMoveDbClaims(deletedNetworkId, transactionId+"-orig", transactionId, start)
			notify := func(notificationType string, notificationId server.Id, signed time.Time, claims map[string]any) error {
				_, err := ProcessAppleNotification(ctx, AppleNotificationDecodedPayload{
					NotificationType: notificationType,
					NotificationUUID: notificationId.String(),
					SignedDate:       signed.UnixMilli(),
					TransactionInfo:  claims,
				}, products)
				return err
			}
			windowTransactionId := transactionId
			if name == "ledger" {
				connect.AssertEqual(t, notify("SUBSCRIBED", server.NewId(), now, claims), nil)
			} else {
				windowTransactionId = transactionId + "-app"
				appleMoveDbCreditBeforeLedger(ctx, deletedNetworkId, windowTransactionId, start.Add(time.Minute), appleCutWindowOldEnd(claims))
			}
			outcome, _ := model.RemoveNetworkWithStoreSnapshot(ctx, deletedNetworkId, nil, &model.RemoveNetworkStoreSnapshot{
				AppleTransactionIds: []string{windowTransactionId},
			})
			connect.AssertEqual(t, outcome, model.RemoveNetworkRemoved)
			connect.AssertEqual(t, activeRenewalCount(t, ctx, deletedNetworkId, model.SubscriptionMarketApple), 1)

			refundId := server.NewId()
			refund := appleHistoryTestWith(claims, map[string]any{"revocationDate": float64(now.UnixMilli())})
			for delivery := range 2 {
				if err := notify("REFUND", refundId, now, refund); err != nil {
					t.Fatalf("%s: delivery %d of the refund: %v", name, delivery, err)
				}
				connect.AssertEqual(t, activeRenewalCount(t, ctx, deletedNetworkId, model.SubscriptionMarketApple), 0)
				connect.AssertEqual(t, model.IsProNetworkFresh(ctx, deletedNetworkId), false)
				connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketApple, model.PaymentReconcileActionRevoked, transactionId), 1)
			}
			// nothing else is written for an account that is gone
			connect.AssertEqual(t, model.HasOnboardingEvent(ctx, deletedNetworkId, model.EventRefund), false)

			renewalId := transactionId + "-renewal"
			renewalStart := start.Add(30 * 24 * time.Hour)
			renewal := appleMoveDbClaims(deletedNetworkId, transactionId+"-orig", renewalId, renewalStart)
			if err := notify("DID_RENEW", server.NewId(), renewalStart, renewal); !errors.Is(err, errAppleAccountNetworkMissing) {
				t.Fatalf("%s: a renewal of a deleted account answered %v", name, err)
			}
			connect.AssertEqual(t, activeRenewalCount(t, ctx, deletedNetworkId, model.SubscriptionMarketApple), 0)
			connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketApple, model.PaymentReconcileActionCreditUnfulfillable, renewalId), 1)

			// the proof from before the refund
			clientSession, networkId := verifyTestSession(ctx, t, "synthetic-gone-restore-"+name)
			result, err := VerifyAppleTransactionClaims(claims, products, clientSession)
			connect.AssertEqual(t, err, nil)
			if result.Status == VerifyPurchaseStatusCredited {
				t.Fatalf("%s: the refunded purchase was credited", name)
			}
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), false)
			connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 0)
		}
	})
}
