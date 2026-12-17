package controller

// The one retry of a store call that failed transiently
// (payment_reconcile_retry.go), through the composed reconcile run: the Play
// fake of play_webhook_test.go and the App Store fake of
// payment_reconcile_controller_test.go answer a read with a transient failure
// first, the relayed wallet daemon of crypto_pay_rpc_test.go loses a read, and
// the Solana chain endpoint of crypto_pay_solana_native_test.go answers one
// with a 503. The run's waits are not slept (disableAllReconcileStores). Needs
// the test database (server.DefaultTestEnv). Every network, token, address and
// transaction is synthetic.

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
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
			// the run reconciles the one store, so its errors are the store's (a
			// store with nothing to report has no result of its own)
			reconcile := func() (*PaymentReconcileRunResult, []*model.PaymentReconciliationEvent) {
				result, err := RunPaymentReconciliationWithOptions(
					reconcileTestSession(t, ctx),
					&PaymentReconcileRunOptions{Stores: []string{c.store}},
				)
				connect.AssertEqual(t, err, nil)
				return result, model.GetPaymentReconciliationEvents(ctx, result.RunId)
			}

			// lost once, then answered
			daemon.failNext(c.read, fakeRelayedFailure{})
			result, events := reconcile()
			if result.Errors != 0 {
				t.Fatalf("%s: the run counted %d errors, want a read the relay lost answered on its one retry to be no failure", c.asset, result.Errors)
			}
			connect.AssertEqual(t, countReconcileEvents(events, c.store, model.PaymentReconcileActionError), 0)
			counts := daemon.counts()
			connect.AssertEqual(t, counts.failed[c.read], 1)
			connect.AssertEqual(t, counts.lost, 1)
			connect.AssertEqual(t, counts.calls[c.read], 1)
			connect.AssertEqual(t, counts.calls[c.ledgerRead], 1)

			// a 4xx in its place: one request, the run's one error
			daemon.failNext(c.read, fakeRelayedFailure{status: http.StatusTooManyRequests})
			result, events = reconcile()
			connect.AssertEqual(t, result.Errors, 1)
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

// The Solana pass through the run: the chain leg's seams
// (newSolanaChainLegTest, the run's events kept in its events), every chain
// read over HTTP through the real client (the bridge), and native SOL on with
// a fake wallet, each build of which is one run of the native SOL leg.
type paymentReconcileRetryTestSolana struct {
	*solanaChainLegTest
	bridge     *solanaChainLegTestBridge
	solLegRuns int
}

// Installs the pass's seams until the test ends.
func newPaymentReconcileRetryTestSolana(t testing.TB) *paymentReconcileRetryTestSolana {
	test := &paymentReconcileRetryTestSolana{
		solanaChainLegTest: newSolanaChainLegTest(t),
	}
	test.bridge = newSolanaChainLegTestBridge(t, test.rpc)
	test.bridge.install(t)
	previousHasCredentials := solanaReconcileHasCredentials
	solanaReconcileHasCredentials = func() bool { return true }
	cryptoTestEnable(t, &CryptoPayConfig{
		Assets: map[string]*CryptoPayAssetConfig{
			model.CryptoAssetSol: {Enabled: true, Network: cryptoNetworkMainnet},
		},
		UnlinkAfter: 720 * time.Hour,
	}, map[string]*fakeCryptoWallet{model.CryptoAssetSol: newFakeCryptoWallet(model.CryptoAssetSol)})
	walletFor := cryptoWalletFor
	cryptoWalletFor = func(asset string, settings *cryptoWalletSettings, assetConfig *CryptoPayAssetConfig) (cryptoWallet, error) {
		if asset == model.CryptoAssetSol {
			test.solLegRuns += 1
		}
		return walletFor(asset, settings, assetConfig)
	}
	t.Cleanup(func() {
		cryptoWalletFor = walletFor
		solanaReconcileHasCredentials = previousHasCredentials
	})
	return test
}

// One run of the Solana store.
func (self *paymentReconcileRetryTestSolana) reconcile(t testing.TB, ctx context.Context) *PaymentReconcileRunResult {
	result, err := RunPaymentReconciliationWithOptions(
		reconcileTestSession(t, ctx),
		&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketSolana}},
	)
	connect.AssertEqual(t, err, nil)
	return result
}

// The error events of a run.
func (self *paymentReconcileRetryTestSolana) errorEvents(runId server.Id) []*model.PaymentReconciliationEvent {
	errorEvents := []*model.PaymentReconciliationEvent{}
	for _, event := range self.events {
		if event.RunId == runId && event.Action == model.PaymentReconcileActionError {
			errorEvents = append(errorEvents, event)
		}
	}
	return errorEvents
}

// The reported shape, through the run: the chain leg's read of an open
// intent's reference answered with a 503 once is sent once more, the
// reference's lost delivery is credited, the run counts no error, and the
// native SOL leg runs after it. A read that fails on its retry too is the chain
// leg's one error event, and the native SOL leg still runs. Before, one 503
// ended the Solana pass: an error for the run, and no native SOL leg.
func TestPaymentReconcileSolanaChainLegRetriesAndTheSolLegRuns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newPaymentReconcileRetryTestSolana(t)
		test.intent()

		// once: sent again, credited, no error, and the native SOL leg ran
		test.bridge.failNext("getSignaturesForAddress", http.StatusServiceUnavailable)
		result := test.reconcile(t, ctx)
		if result.Errors != 0 {
			t.Fatalf("the run counted %d errors, want a 503 answered on its one retry to be no failure", result.Errors)
		}
		connect.AssertEqual(t, test.solLegRuns, 1)
		connect.AssertEqual(t, len(test.errorEvents(result.RunId)), 0)
		connect.AssertEqual(t, test.credits, []string{fmt.Sprintf("%s %s %.3f", solanaFixtureUsdcReference, solanaFixtureUsdcSignature, solanaFixtureUsdcAmount)})
		connect.AssertEqual(t, test.bridge.requestCount("getSignaturesForAddress"), 2)

		// twice: the chain leg's one error event, and the native SOL leg still
		// ran
		test.bridge.failNext("getSignaturesForAddress", http.StatusServiceUnavailable, http.StatusServiceUnavailable)
		result = test.reconcile(t, ctx)
		connect.AssertEqual(t, test.solLegRuns, 2)
		connect.AssertEqual(t, result.Errors, 1)
		errorEvents := test.errorEvents(result.RunId)
		connect.AssertEqual(t, len(errorEvents), 1)
		connect.AssertEqual(t, errorEvents[0].Details["leg"], solanaChainLegName)
		connect.AssertEqual(t, test.bridge.requestCount("getSignaturesForAddress"), 4)
		connect.AssertEqual(t, len(test.credits), 1)
	})
}

// The verify leg's getSignatureStatuses failing on its retry too, through the
// run: the failure is the leg's one error event, and the receiver, chain and
// native SOL legs still run (the chain leg credits a lost delivery). Before, it
// ended the Solana pass before all three.
func TestPaymentReconcileSolanaVerifyFailureLeavesTheOtherLegs(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		solanaEnv := newSolanaReconcileTestEnv(t)
		test := newPaymentReconcileRetryTestSolana(t)
		test.intent()

		// a credited payment past its finality grace: the verify leg reads its
		// signature's status
		now := server.NowUtc()
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "reconcileverifyfailure")
		reference := "synthetic-verify-failure-reference"
		signature := "synthetic-verify-failure-signature"
		connect.AssertEqual(t, model.CreateSolanaPaymentIntent(reference, 5.0, model.SolanaPlanMonthly, clientSession), nil)
		completed, err := model.MarkPaymentIntentCompleted(reference, signature, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, completed, true)
		connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          now.Add(-2 * time.Hour),
			EndTime:            now.Add(29 * 24 * time.Hour),
			NetRevenue:         model.UsdToNanoCents(5.0),
			SubscriptionMarket: model.SubscriptionMarketSolana,
			TransactionId:      reference,
		}), nil)

		solanaEnv.failStatuses(2)
		result := test.reconcile(t, ctx)
		// the receiver, chain and native SOL legs ran
		connect.AssertEqual(t, test.bridge.requestCount("getTokenAccountsByOwner"), 1)
		connect.AssertEqual(t, test.bridge.requestCount("getSignaturesForAddress"), 1)
		connect.AssertEqual(t, len(test.credits), 1)
		connect.AssertEqual(t, test.solLegRuns, 1)
		// the verify leg's read and its retry, and its one error event
		connect.AssertEqual(t, solanaEnv.statusRequestCount(), 2)
		connect.AssertEqual(t, result.Errors, 1)
		errorEvents := test.errorEvents(result.RunId)
		connect.AssertEqual(t, len(errorEvents), 1)
		connect.AssertEqual(t, errorEvents[0].Details["leg"], "verify")
		// nothing was ended on a status that was never read
		connect.AssertEqual(t, result.Ended, 0)
	})
}
