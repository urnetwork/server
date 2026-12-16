package controller

// The App Store history leg decides from a transaction's current state
// (payment_reconcile_apple_history.go): a notification carries the
// transaction as it was when the App Store signed it, and a refund, a
// revocation or an upgrade can come later. The history fake of
// payment_reconcile_apple_history_db_test.go serves Get Transaction Info.
// Needs the test database (server.DefaultTestEnv). Every network and
// transaction is synthetic.

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A copy of claims with the given claims set.
func appleHistoryTestWith(claims map[string]any, set map[string]any) map[string]any {
	current := maps.Clone(claims)
	maps.Copy(current, set)
	return current
}

// No event of any action recorded for the transaction in the run.
func appleHistoryTestAssertNothing(t testing.TB, events []*model.PaymentReconciliationEvent, transactionId string) {
	t.Helper()
	for _, action := range []string{model.PaymentReconcileActionCredited, model.PaymentReconcileActionCreditUnfulfillable, model.PaymentReconcileActionError} {
		if matched := appleHistoryTestEvents(events, action, transactionId); len(matched) != 0 {
			t.Fatalf("%s: recorded %s, want nothing", transactionId, action)
		}
	}
}

// The reported shape: a yearly purchase whose notification the App Store
// signed unrevoked, refunded by Apple two days later. The leg used to credit
// the notification's copy (on Main, five yearlies refunded months before). It
// now reads the transaction's state, finds the refund, and credits nothing.
// A purchase upgraded since its notification is left the same way.
func TestPaymentReconcileAppleHistoryLeavesASaleRefundedOrUpgradedSince(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour

		refundedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, refundedNetworkId, "synthetic-history-refunded-since", server.NewId())
		refundedId := "synthetic-history-refunded-since"
		refunded := appleHistoryTestTransaction(t, &refundedNetworkId, refundedId, appleHistoryTestYearly, now.Add(-20*day), now.Add(345*day))
		env.add(t, "SUBSCRIBED", now.Add(-20*day), refunded)
		env.setCurrent(refundedId, appleHistoryTestWith(refunded, map[string]any{"revocationDate": now.Add(-18 * day).UnixMilli(), "revocationReason": 0}))

		upgradedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, upgradedNetworkId, "synthetic-history-upgraded-since", server.NewId())
		upgradedId := "synthetic-history-upgraded-since"
		upgraded := appleHistoryTestTransaction(t, &upgradedNetworkId, upgradedId, appleHistoryTestYearly, now.Add(-30*day), now.Add(335*day))
		env.add(t, "DID_RENEW", now.Add(-30*day), upgraded)
		env.setCurrent(upgradedId, appleHistoryTestWith(upgraded, map[string]any{"isUpgraded": true}))

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		if result.Credited != 0 {
			t.Fatalf("the leg credited %d sales, want none for a sale refunded or upgraded since its notification", result.Credited)
		}
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		appleHistoryTestAssertNothing(t, events, refundedId)
		appleHistoryTestAssertNothing(t, events, upgradedId)
		connect.AssertEqual(t, model.IsProNetwork(ctx, refundedNetworkId), false)
		connect.AssertEqual(t, model.IsProNetwork(ctx, upgradedNetworkId), false)
		connect.AssertEqual(t, env.infoReadCount(refundedId), 1)
		connect.AssertEqual(t, env.infoReadCount(upgradedId), 1)
	})
}

// An ended period refunded since its notification is not a payment no network
// was credited for: the leg records nothing. On Main the first pass handed
// support such a month.
func TestPaymentReconcileAppleHistoryLeavesARefundedEndedPeriod(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-history-refunded-month", server.NewId())
		transactionId := "synthetic-history-refunded-month"
		month := appleHistoryTestTransaction(t, &networkId, transactionId, appleHistoryTestMonthly, now.Add(-60*day), now.Add(-30*day))
		env.add(t, "DID_RENEW", now.Add(-60*day), month)
		env.setCurrent(transactionId, appleHistoryTestWith(month, map[string]any{"revocationDate": now.Add(-50 * day).UnixMilli(), "revocationReason": 0}))

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		appleHistoryTestAssertNothing(t, model.GetPaymentReconciliationEvents(ctx, result.RunId), transactionId)
	})
}

// A transaction whose current state can't be read is the leg's error for it,
// and nothing is credited from the notification's copy alone. The pass still
// completes.
func TestPaymentReconcileAppleHistoryNeedsTheCurrentState(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-history-unreadable", server.NewId())
		transactionId := "synthetic-history-unreadable"
		env.add(t, "SUBSCRIBED", now.Add(-5*day), appleHistoryTestTransaction(t, &networkId, transactionId, appleHistoryTestYearly, now.Add(-5*day), now.Add(360*day)))
		// the App Store does not know the transaction now
		env.mutex.Lock()
		delete(env.transactions, transactionId)
		env.mutex.Unlock()

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, len(appleHistoryTestEvents(events, model.PaymentReconcileActionError, transactionId)), 1)
		connect.AssertEqual(t, len(appleHistoryTestEvents(events, model.PaymentReconcileActionCredited, transactionId)), 0)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
	})
}

// The current-state read is a store call of its own: with the leg's budget
// spent before a transaction's read, the pass stops incomplete and writes no
// checkpoint, and the next run reads the same window again and credits the
// sale it did not reach.
func TestPaymentReconcileAppleHistoryCurrentStateSpendsTheBudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour

		firstNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, firstNetworkId, "synthetic-history-budget-first", server.NewId())
		env.add(t, "SUBSCRIBED", now.Add(-6*day), appleHistoryTestTransaction(t, &firstNetworkId, "synthetic-history-budget-first", appleHistoryTestYearly, now.Add(-6*day), now.Add(359*day)))
		secondNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, secondNetworkId, "synthetic-history-budget-second", server.NewId())
		env.add(t, "SUBSCRIBED", now.Add(-5*day), appleHistoryTestTransaction(t, &secondNetworkId, "synthetic-history-budget-second", appleHistoryTestYearly, now.Add(-5*day), now.Add(360*day)))

		// the page and the first transaction's read
		settings := DefaultPaymentReconcileSettings()
		settings.LegApiBudget = 2
		result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), &PaymentReconcileRunOptions{Settings: settings})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, firstNetworkId), true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, secondNetworkId), false)
		_, checkpointed := model.GetPaymentReconcileCheckpointInConn(nil, ctx, model.SubscriptionMarketApple, paymentReconcileLegHistory)
		connect.AssertEqual(t, checkpointed, false)

		result, err = RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, secondNetworkId), true)
		_, checkpointed = model.GetPaymentReconcileCheckpointInConn(nil, ctx, model.SubscriptionMarketApple, paymentReconcileLegHistory)
		connect.AssertEqual(t, checkpointed, true)
	})
}
