package controller

// Database-backed test of the hourly reconcile's Bitcoin re-verification
// (cryptoReconcileVerify) of a credited payment that left the chain, through
// the composed path, with the in-memory Bitcoin reader and the helpers of
// crypto_pay_reconcile_btc_db_test.go. Needs the test database
// (server.DefaultTestEnv) and pro.yml. Every address and transaction is
// synthetic.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A credited Bitcoin payment that left the chain before its final depth is
// reported once: the reconcile records it for an operator (an error event,
// written once; credits stand for this coin, so nothing is ended or taken
// back) and marks its receipt orphaned, out of the re-verification. The next
// run neither reports it again nor counts an error, and neither run holds the
// coin's watermark. Root cause: the receipt stayed credited and short of
// final, so every run selected it again and recorded another error, and the
// store's errors held its watermark for good. Beside it, a credited payment
// still on the chain is read again and stamped final, its reader's read of the
// pool on the run's session (the guard refuses a second connection).
func TestCryptoReconcileReportsAKeptBitcoinCreditThatLeftTheChainOnce(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		wallet := cryptoReconcileTestBtc(t, map[string]bool{})
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "btcreconcilekept")

		// credited, 10 deep (block 991), and still on the chain
		present := cryptoDbCreateCoinbaseIntent(t, ctx, model.CryptoAssetBtc, &networkId, StripeItemData1Tib, 3, 822, "bc1qsynthetickept00822")
		presentReceipt := cryptoReconcileTestBtcReceipt(t, ctx, present, "tx-kept-present", present.AmountAtomic, model.CryptoReceiptStateConfirmed, "")
		wallet.payFrom("tx-kept-present", 822, present.AmountAtomic, []string{"bc1qsyntheticsenderkeptxxxxxxxxxxxxxxxxxx"})
		credited, err := cryptoCreditIntent(clientSession, present, &cryptoCredit{
			usdNanoCents: present.PriceUsdNanoCents,
			receipts:     []model.CryptoPaymentReceiptKey{presentReceipt.Key()},
			receiptUsd:   map[model.CryptoPaymentReceiptKey]model.NanoCents{presentReceipt.Key(): present.PriceUsdNanoCents},
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		cryptoDbExec(ctx, `UPDATE crypto_payment_receipt SET update_time = $2 WHERE intent_id = $1`, present.IntentId, server.NowUtc().Add(-3*time.Hour))

		// credited at depth 2, in block 999, and never final: the chain source
		// no longer knows its transaction
		const txId = "tx-kept-gone"
		intent := cryptoDbCreateCoinbaseIntent(t, ctx, model.CryptoAssetBtc, &networkId, model.SolanaPlanYearly, 40, 821, "bc1qsynthetickept00821")
		receipt := cryptoTestReceipt(intent, txId, intent.AmountAtomic, 2, server.NowUtc(), model.CryptoReceiptStateConfirmed)
		receipt.OutputKey = fakeCryptoOutputKey(model.CryptoAssetBtc, 821)
		inserted, stored := model.UpsertCryptoPaymentReceiptInConn(nil, ctx, receipt)
		connect.AssertEqual(t, inserted, true)
		credited, err = cryptoCreditIntent(clientSession, intent, &cryptoCredit{
			usdNanoCents: intent.PriceUsdNanoCents,
			receipts:     []model.CryptoPaymentReceiptKey{stored.Key()},
			receiptUsd:   map[model.CryptoPaymentReceiptKey]model.NanoCents{stored.Key(): intent.PriceUsdNanoCents},
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		cryptoDbExec(ctx, `UPDATE crypto_payment_receipt SET update_time = $2 WHERE intent_id = $1`, intent.IntentId, server.NowUtc().Add(-3*time.Hour))

		// each run: the scanner current, the wallet 100 blocks past the final
		// depth behind the receipt's block
		reconcile := func() *PaymentReconcileRunResult {
			model.SetCryptoScanCursorSuccessInConn(nil, ctx, model.CryptoAssetBtc, 1100, 1100, 1100, 1100, server.NowUtc())
			return cryptoReconcileTestBtcRun(t, ctx, false)
		}
		first := reconcile()
		second := reconcile()

		// one record in all, and none on the second run
		var records int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
					SELECT count(*) FROM payment_reconciliation_event
					WHERE store = $1 AND action = $2 AND evidence = $3 AND NOT dry_run
				`,
				model.SubscriptionMarketBitcoin,
				model.PaymentReconcileActionError,
				txId,
			).Scan(&records))
		})
		connect.AssertEqual(t, records, 1)
		connect.AssertEqual(t, countReconcileEvents(model.GetPaymentReconciliationEvents(ctx, second.RunId), model.SubscriptionMarketBitcoin, model.PaymentReconcileActionError), 0)
		connect.AssertEqual(t, second.StoreResults[model.SubscriptionMarketBitcoin].Errors, 0)

		// the first run's record names the invoice, and is a disposition: it
		// does not hold the watermark
		var disposition *model.PaymentReconciliationEvent
		for _, event := range model.GetPaymentReconciliationEvents(ctx, first.RunId) {
			if event.Store == model.SubscriptionMarketBitcoin && event.Action == model.PaymentReconcileActionError {
				disposition = event
			}
		}
		if disposition == nil {
			t.Fatalf("the first run recorded nothing about the payment that left the chain")
		}
		connect.AssertEqual(t, disposition.Evidence, txId)
		connect.AssertEqual(t, disposition.Details["leg"], "verify")
		connect.AssertEqual(t, disposition.Details["reason"], "tx_not_found")
		connect.AssertEqual(t, disposition.Details["intent_id"], intent.IntentId.String())
		connect.AssertEqual(t, first.StoreResults[model.SubscriptionMarketBitcoin].Errors, 0)
		connect.AssertEqual(t, first.StoreResults[model.SubscriptionMarketBitcoin].Ended, 0)
		watermark, ok := model.GetPaymentReconcileWatermarkInConn(nil, ctx, model.SubscriptionMarketBitcoin)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, server.NowUtc().Sub(watermark) < time.Hour, true)

		// the receipt is out of the re-verification, and the credit stands
		connect.AssertEqual(t, cryptoReconcileTestReceiptStates(ctx, intent.IntentId), []string{model.CryptoReceiptStateOrphaned + "/"})
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intent.IntentId).CreditedAt != nil, true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)

		// the payment still on the chain: credited, and final
		for _, receipt := range model.GetCryptoPaymentReceiptsForIntent(ctx, present.IntentId) {
			connect.AssertEqual(t, receipt.State, model.CryptoReceiptStateCredited)
			connect.AssertEqual(t, receipt.FinalAt != nil, true)
		}
	})
}
