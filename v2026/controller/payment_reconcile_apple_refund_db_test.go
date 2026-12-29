package controller

// A refunded App Store purchase ends its Pro window in the reconcile: the
// renewal leg ends the window of every transaction the store reports revoked,
// and the notification history leg ends the window a REFUND names when the
// webhook did not (payment_reconcile_controller.go,
// payment_reconcile_apple_history.go). The App Store fakes of
// payment_reconcile_controller_test.go and
// payment_reconcile_apple_history_db_test.go answer the store reads. Needs the
// test database (server.DefaultTestEnv). Every network and transaction is
// synthetic.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The end of the network's latest App Store window of transactionId.
func appleRefundTestWindowEnd(t testing.TB, ctx context.Context, networkId server.Id, transactionId string) time.Time {
	var endTime time.Time
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT max(end_time) FROM subscription_renewal WHERE network_id = $1 AND market = $2 AND transaction_id = $3`,
			networkId,
			model.SubscriptionMarketApple,
			transactionId,
		).Scan(&endTime))
	})
	return endTime
}

// Whether a REFUND_REVERSED of the transaction would find that a refund ended
// its window here.
func appleRefundTestRefundEnded(ctx context.Context, transactionId string) bool {
	ended := false
	server.Tx(ctx, func(tx server.PgTx) {
		ended = model.AppleRefundEndedEntitlementInTx(tx, ctx, transactionId)
	})
	return ended
}

// The reported shape: a network with two App Store subscriptions, in two
// subscription groups, one of them refunded. The renewal leg examines the
// network's latest renewal, whose group is still active, so it took the
// credit direction and the refunded subscription's window stayed open with its
// Pro. Now the revoked transaction's own window ends, and the active one stays.
func TestPaymentReconcileAppleEndsARevokedWindowWhileAnotherGroupIsEntitled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		appleEnv := newAppleReconcileTestEnv(t, []string{"supporter_yearly", "supporter"})
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-refund-two-groups", server.NewId())
		activeId := "synthetic-refund-two-groups-active"
		activePurchase, activeExpires := now.Add(-10*day), now.Add(355*day)
		appleTestCredit(t, ctx, networkId, activeId, "supporter_yearly", activePurchase, activeExpires)
		refundedId := "synthetic-refund-two-groups-refunded"
		refundedPurchase, refundedExpires := now.Add(-12*day), now.Add(18*day)
		appleTestCredit(t, ctx, networkId, refundedId, "supporter", refundedPurchase, refundedExpires)
		activeEnd := appleRefundTestWindowEnd(t, ctx, networkId, activeId)

		refundedClaims := appleTestTransactionClaims(t, networkId, refundedId, "supporter", refundedPurchase, refundedExpires)
		refundedClaims["revocationDate"] = now.Add(-day).UnixMilli()
		refundedClaims["revocationReason"] = 0
		appleEnv.statuses[activeId] = &appleSubscriptionStatusesResponse{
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

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		if !appleRefundTestWindowEnd(t, ctx, networkId, refundedId).Before(server.NowUtc()) {
			t.Fatalf("the refunded subscription's window is still open")
		}
		connect.AssertEqual(t, result.Ended, 1)
		// the end is the refund's, so a REFUND_REVERSED gives it back
		connect.AssertEqual(t, appleRefundTestRefundEnded(ctx, refundedId), true)
		// the active subscription keeps its window and the network its Pro
		connect.AssertEqual(t, appleRefundTestWindowEnd(t, ctx, networkId, activeId).Equal(activeEnd), true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
	})
}

// The reported shape: the App Store refunded a credited purchase and the
// webhook never ended its window (a refused or undelivered REFUND). Nothing
// read the REFUND again: the history leg read only sales. Now the leg ends the
// window a REFUND names when the transaction is still revoked, and leaves one
// whose refund was reversed since.
func TestPaymentReconcileAppleHistoryEndsTheWindowOfARefund(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour

		refunded := func(name string) (server.Id, string, map[string]any) {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, server.NewId())
			transactionId := name
			purchase, expires := now.Add(-20*day), now.Add(345*day)
			appleTestCredit(t, ctx, networkId, transactionId, appleHistoryTestYearly, purchase, expires)
			claims := appleHistoryTestTransaction(t, &networkId, transactionId, appleHistoryTestYearly, purchase, expires)
			claims["revocationDate"] = now.Add(-3 * day).UnixMilli()
			claims["revocationReason"] = 1
			env.add(t, "REFUND", now.Add(-3*day), claims)
			return networkId, transactionId, claims
		}
		endedNetworkId, endedId, _ := refunded("synthetic-history-refund-stands")
		keptNetworkId, keptId, keptClaims := refunded("synthetic-history-refund-reversed")
		// Apple reversed this refund since: the transaction is not revoked now
		reversed := appleHistoryTestWith(keptClaims, nil)
		delete(reversed, "revocationDate")
		delete(reversed, "revocationReason")
		env.setCurrent(keptId, reversed)
		keptEnd := appleRefundTestWindowEnd(t, ctx, keptNetworkId, keptId)

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		if !appleRefundTestWindowEnd(t, ctx, endedNetworkId, endedId).Before(server.NowUtc()) {
			t.Fatalf("the refunded purchase's window is still open")
		}
		connect.AssertEqual(t, model.IsProNetwork(ctx, endedNetworkId), false)
		connect.AssertEqual(t, result.Ended, 1)
		// the end is the refund's, so a REFUND_REVERSED gives it back
		connect.AssertEqual(t, appleRefundTestRefundEnded(ctx, endedId), true)
		// the reversed refund leaves its window and Pro
		connect.AssertEqual(t, appleRefundTestWindowEnd(t, ctx, keptNetworkId, keptId).Equal(keptEnd), true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, keptNetworkId), true)

		// a later pass finds nothing open, and reads nothing for it
		reads := env.infoReadCount(endedId)
		result, err = RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Ended, 0)
		connect.AssertEqual(t, env.infoReadCount(endedId), reads)
	})
}

// A goodwill marker holds against a refund's end too (owner, 2026-12-09:
// "always honour the goodwill marker"): the history leg reads the REFUND and
// would end the window, and the marker keeps it to its own end.
func TestPaymentReconcileAppleHistoryRefundKeepsAGoodwillWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-history-refund-goodwill", server.NewId())
		transactionId := "synthetic-history-refund-goodwill"
		purchase, expires := now.Add(-20*day), now.Add(345*day)
		appleTestCredit(t, ctx, networkId, transactionId, appleHistoryTestYearly, purchase, expires)
		claims := appleHistoryTestTransaction(t, &networkId, transactionId, appleHistoryTestYearly, purchase, expires)
		claims["revocationDate"] = now.Add(-3 * day).UnixMilli()
		claims["revocationReason"] = 0
		env.add(t, "REFUND", now.Add(-3*day), claims)
		keptEnd := appleRefundTestWindowEnd(t, ctx, networkId, transactionId)

		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(model.AddPaymentGoodwillInTx(tx, ctx, server.NewId(), &model.PaymentGoodwill{
				Store:         model.SubscriptionMarketApple,
				NetworkId:     networkId,
				TransactionId: transactionId,
				Until:         keptEnd,
				Reason:        "synthetic-goodwill",
			}))
		})

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 0)
		connect.AssertEqual(t, appleRefundTestWindowEnd(t, ctx, networkId, transactionId).Equal(keptEnd), true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
	})
}
