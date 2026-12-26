package controller

// An App Store notification that Apple repeats after a later one was processed.
// Needs the test database (server.DefaultTestEnv). Every network and transaction
// is synthetic.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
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
		connect.AssertEqual(t, report() == VerifyPurchaseStatusCredited, false)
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
