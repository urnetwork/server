package controller

// The one retry of a store call that failed transiently
// (payment_reconcile_retry.go), through the composed reconcile run: the Play
// fake of play_webhook_test.go and the App Store fake of
// payment_reconcile_controller_test.go answer a read with a transient failure
// first, and the relayed wallet daemon of crypto_pay_rpc_test.go loses a read.
// The run's waits are not slept (disableAllReconcileStores). Needs the test
// database (server.DefaultTestEnv). Every network, token, address and
// transaction is synthetic.

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The Play fake with the Play store on.
func paymentReconcileRetryTestPlayEnv(t testing.TB) *playWebhookTestEnv {
	playEnv := newPlayWebhookTestEnv(t, map[string]*Sku{
		"supporter_monthly": {Supporter: true},
	})
	newSolanaReconcileTestEnv(t)
	previousHasCredentials := playReconcileHasCredentials
	playReconcileHasCredentials = func() bool { return true }
	t.Cleanup(func() { playReconcileHasCredentials = previousHasCredentials })
	return playEnv
}

// A Play purchase whose renewal covers now, served by the Play fake. Returns
// its purchase token.
func paymentReconcileRetryTestPlayPurchase(t testing.TB, ctx context.Context, playEnv *playWebhookTestEnv, name string) string {
	now := server.NowUtc().Truncate(time.Microsecond)
	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name, server.NewId())
	purchaseToken := "play-reconcile-retry-" + name
	startTime := now.Add(-24 * time.Hour)
	endTime := now.Add(24 * time.Hour)
	connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          startTime,
		EndTime:            endTime,
		PurchaseToken:      purchaseToken,
		SubscriptionMarket: model.SubscriptionMarketGoogle,
	}), nil)
	playEnv.subscriptions[purchaseToken] = playTestSubscription(networkId, "supporter_monthly", startTime, endTime)
	return purchaseToken
}

// The reported shape: Play answers a purchase's read with a 503, then answers
// the same read with the purchase. The run sends the read once more and the
// purchase is reconciled: no error, and the store's watermark advances as
// after any clean run. The purchase is read exactly once more than a clean
// purchase of the same run. Before the retry the 503 was the run's store
// error.
func TestPaymentReconcileRetriesAPlayReadThatFailedOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		playEnv := paymentReconcileRetryTestPlayEnv(t)
		failingToken := paymentReconcileRetryTestPlayPurchase(t, ctx, playEnv, "reconcileretryonce")
		cleanToken := paymentReconcileRetryTestPlayPurchase(t, ctx, playEnv, "reconcileretryclean")
		priorWatermark := server.NowUtc().Add(-6 * time.Hour)
		connect.AssertEqual(t, model.SetPaymentReconcileWatermark(ctx, model.SubscriptionMarketGoogle, priorWatermark), nil)
		playEnv.statusFailures[failingToken] = http.StatusServiceUnavailable
		playEnv.statusFailureCounts[failingToken] = 1

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		if result.Errors != 0 {
			t.Fatalf("the run counted %d errors, want a 503 answered on its one retry to be no failure", result.Errors)
		}
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketGoogle, model.PaymentReconcileActionError), 0)
		connect.AssertEqual(t, playEnv.readCount(failingToken), playEnv.readCount(cleanToken)+1)
		watermark, ok := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketGoogle)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, watermark.After(priorWatermark), true)
	})
}

// The credit path reads the purchase again after the leg's read (to credit a
// renewal its notification missed under the purchase's lock), and Play answers
// that read with a 503 once. The run sends it once more and the purchase is
// reconciled with no error. Before, the leg's own read was retried but the
// credit path's was not, so a 503 there was the run's store error
// (leg "credit"), as on Main after the retry shipped.
func TestPaymentReconcileRetriesAPlayCreditReadThatFailedOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		playEnv := paymentReconcileRetryTestPlayEnv(t)
		failingToken := paymentReconcileRetryTestPlayPurchase(t, ctx, playEnv, "reconcileretrycredit")
		cleanToken := paymentReconcileRetryTestPlayPurchase(t, ctx, playEnv, "reconcileretrycreditclean")
		playEnv.statusFailures[failingToken] = http.StatusServiceUnavailable
		playEnv.statusFailureFirstReads[failingToken] = 2
		playEnv.statusFailureCounts[failingToken] = 1

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		if result.Errors != 0 {
			t.Fatalf("the run counted %d errors, want a 503 of the credit path's read answered on its one retry to be no failure", result.Errors)
		}
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketGoogle, model.PaymentReconcileActionError), 0)
		connect.AssertEqual(t, playEnv.readCount(failingToken), playEnv.readCount(cleanToken)+1)
	})
}

// A read that fails on its retry too is the run's one store error for that
// purchase, and the read is not sent a third time; the watermark stays.
func TestPaymentReconcileCountsAPlayReadThatFailsTwiceOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		playEnv := paymentReconcileRetryTestPlayEnv(t)
		purchaseToken := paymentReconcileRetryTestPlayPurchase(t, ctx, playEnv, "reconcileretrytwice")
		priorWatermark := server.NowUtc().Add(-6 * time.Hour)
		connect.AssertEqual(t, model.SetPaymentReconcileWatermark(ctx, model.SubscriptionMarketGoogle, priorWatermark), nil)
		playEnv.statusFailures[purchaseToken] = http.StatusServiceUnavailable

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 1)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketGoogle, model.PaymentReconcileActionError), 1)
		connect.AssertEqual(t, playEnv.readCount(purchaseToken), 2)
		watermark, ok := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketGoogle)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, watermark.Equal(priorWatermark), true)
	})
}

// A 4xx answer is never retried: one read, one error.
func TestPaymentReconcileNeverRetriesAPlayClientError(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		playEnv := paymentReconcileRetryTestPlayEnv(t)
		purchaseToken := paymentReconcileRetryTestPlayPurchase(t, ctx, playEnv, "reconcileretryclient")
		playEnv.statusFailures[purchaseToken] = http.StatusForbidden

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 1)
		connect.AssertEqual(t, playEnv.readCount(purchaseToken), 1)
	})
}

// The App Store answers a subscription's status read with its
// GeneralInternalRetryableError (500, errorCode 5000001), then with the
// status. The run sends the read once more and records no error.
func TestPaymentReconcileRetriesAnAppStoreStatusReadThatFailedOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		appleEnv := newAppleReconcileTestEnv(t, []string{"supporter_monthly"})
		now := server.NowUtc().Truncate(time.Millisecond)
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconcileretryapple", server.NewId())
		transactionId := "synthetic-retry-apple-transaction"
		purchaseTime := now.Add(-24 * time.Hour)
		expiresTime := now.Add(29 * 24 * time.Hour)
		appleTestCredit(t, ctx, networkId, transactionId, "supporter_monthly", purchaseTime, expiresTime)
		appleEnv.statuses[transactionId] = appleTestStatuses(t, 1, transactionId,
			appleTestTransactionClaims(t, networkId, transactionId, "supporter_monthly", purchaseTime, expiresTime))
		appleEnv.failures[transactionId] = []appleReconcileTestFailure{{status: http.StatusInternalServerError, errorCode: 5000001}}

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		if result.Errors != 0 {
			t.Fatalf("the run counted %d errors, want a retryable App Store error answered on its one retry to be no failure", result.Errors)
		}
		connect.AssertEqual(t, appleEnv.readCount(transactionId), 2)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
	})
}

// The ledger leg's first read of a wallet daemon (Monero's get_height, Zcash's
// getblockchaininfo) lost unanswered by the relay in front of the daemon, on a
// new connection, so the client's own resend of a read whose kept-alive
// connection was gone does not cover it: the read fails with EOF. The run
// sends it once more after its wait, and the leg reads the daemon's ledger
// with no error event. A 4xx in its place is never sent again: one request,
// the run's one error. Before, the EOF was the run's store error
// ("get_height: transport: EOF", 8 in a day on Main).
func TestPaymentReconcileRetriesADaemonReadTheRelayLost(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		for _, c := range []struct {
			asset          string
			store          string
			auth           cryptoRpcAuth
			hasCredentials *func() bool
			// the leg's first read, and its ledger read
			read       string
			ledgerRead string
		}{
			{
				asset:          model.CryptoAssetXmr,
				store:          model.SubscriptionMarketMonero,
				auth:           cryptoRpcAuthDigest,
				hasCredentials: &moneroReconcileHasCredentials,
				read:           "get_height",
				ledgerRead:     "get_transfers",
			},
			{
				asset:          model.CryptoAssetZec,
				store:          model.SubscriptionMarketZcash,
				auth:           cryptoRpcAuthBasic,
				hasCredentials: &zcashReconcileHasCredentials,
				read:           "getblockchaininfo",
				ledgerRead:     "z_listtransactions",
			},
		} {
			daemon := newFakeRelayedDaemon(t, c.auth, 0, fakeRelayedAnswers(c.asset))
			restoreConfig := setCryptoPayConfigForTest(cryptoRpcTestConfig(t, daemon, DefaultCryptoRpcSettings()))
			*c.hasCredentials = func() bool { return true }
			// the scanner is current, so the ledger leg reads the daemon
			model.SetCryptoScanCursorSuccessInConn(nil, ctx, c.asset, 1000, 1000, 1000, 1000, server.NowUtc())
			reconcile := func() (*PaymentReconcileStoreResult, []*model.PaymentReconciliationEvent) {
				result, err := RunPaymentReconciliationWithOptions(
					reconcileTestSession(t, ctx),
					&PaymentReconcileRunOptions{Stores: []string{c.store}},
				)
				connect.AssertEqual(t, err, nil)
				return result.StoreResults[c.store], model.GetPaymentReconciliationEvents(ctx, result.RunId)
			}

			// lost once, then answered
			daemon.failNext(c.read, fakeRelayedFailure{})
			storeResult, events := reconcile()
			if storeResult.Errors != 0 {
				t.Fatalf("%s: the run counted %d errors, want a read the relay lost answered on its one retry to be no failure", c.asset, storeResult.Errors)
			}
			connect.AssertEqual(t, countReconcileEvents(events, c.store, model.PaymentReconcileActionError), 0)
			counts := daemon.counts()
			connect.AssertEqual(t, counts.failed[c.read], 1)
			connect.AssertEqual(t, counts.lost, 1)
			connect.AssertEqual(t, counts.calls[c.read], 1)
			connect.AssertEqual(t, counts.calls[c.ledgerRead], 1)

			// a 4xx in its place: one request, the run's one error
			daemon.failNext(c.read, fakeRelayedFailure{status: http.StatusTooManyRequests})
			storeResult, events = reconcile()
			connect.AssertEqual(t, storeResult.Errors, 1)
			connect.AssertEqual(t, countReconcileEvents(events, c.store, model.PaymentReconcileActionError), 1)
			counts = daemon.counts()
			connect.AssertEqual(t, counts.failed[c.read], 2)
			connect.AssertEqual(t, counts.calls[c.read], 1)
			connect.AssertEqual(t, counts.calls[c.ledgerRead], 1)

			restoreConfig()
			*c.hasCredentials = func() bool { return false }
		}
	})
}
