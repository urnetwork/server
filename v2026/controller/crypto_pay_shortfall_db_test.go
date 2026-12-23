package controller

// Database-backed tests of how far a crypto payment may fall short
// (crypto_pay_shortfall.go): the scanner credits by itself what an earlier
// judgment held within the allowance, the Solana reconcile's reference leg
// takes the webhook's rule, and the reconcile keeps a credit whose remaining
// receipts would still have paid it.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Payments already held as underpaid when the allowance grew: the next scan
// credits the one within it, once, with no operator, and leaves the one short
// by more, the one whose invoice was voided, and the one whose coins went back.
func TestCryptoScannerCreditsAHeldPaymentShortByCents(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		cryptoTestStandardRates(t)
		wallet := newFakeCryptoWallet(model.CryptoAssetXmr)
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{model.CryptoAssetXmr: wallet})
		networkId, _, _ := cryptoDbTestNetwork(t, ctx, "cryptoshortfall")
		taskSession := session.Testing_CreateClientSession(ctx, nil)

		// a $3 pack paid shortCents short in time, held once its quote ended
		hold := func(index int64, txId string, shortCents int64, state string) *model.CryptoPaymentIntent {
			intent := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, StripeItemData1Tib, 3, index)
			receipt := cryptoDbReceipt(t, ctx, intent, txId, intent.AmountAtomic-intent.AmountAtomic*shortCents/300, 4)
			model.SetCryptoPaymentReceiptsStateInConn(nil, ctx, &intent.IntentId, []model.CryptoPaymentReceiptKey{receipt.Key()}, state, model.CryptoReviewReasonUnderpaid)
			now := server.NowUtc()
			cryptoDbExec(ctx, `UPDATE crypto_payment_receipt SET first_seen_at = $2 WHERE intent_id = $1`, intent.IntentId, now.Add(-2*time.Hour))
			cryptoDbExec(ctx, `UPDATE crypto_payment_intent SET quoted_at = $2, expires_at = $3 WHERE intent_id = $1`, intent.IntentId, now.Add(-130*time.Minute), now.Add(-100*time.Minute))
			return intent
		}
		within := hold(811, "tx-shortfall-within", 2, model.CryptoReceiptStateReview)
		beyond := hold(812, "tx-shortfall-beyond", 10, model.CryptoReceiptStateReview)
		voided := hold(813, "tx-shortfall-voided", 2, model.CryptoReceiptStateReview)
		connect.AssertEqual(t, model.VoidCryptoPaymentIntent(ctx, voided.IntentId, server.NowUtc()), true)
		returned := hold(814, "tx-shortfall-returned", 2, model.CryptoReceiptStateReturned)

		for i, credited := range []int{1, 0} {
			scan, err := RunCryptoPaymentScan(taskSession, model.CryptoAssetXmr)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, scan.Error, "")
			if scan.Credited != credited || scan.CreditErrored != 0 {
				t.Fatalf("scan %d credited %d, failed %d, want %d credited", i, scan.Credited, scan.CreditErrored, credited)
			}
		}
		paid := model.GetCryptoPaymentIntent(ctx, within.IntentId)
		connect.AssertEqual(t, paid.CreditedAt != nil, true)
		connect.AssertEqual(t, *paid.CreditedUsdNanoCents, model.UsdToNanoCents(3))
		for _, intent := range []*model.CryptoPaymentIntent{beyond, voided, returned} {
			connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intent.IntentId).CreditedAt, (*time.Time)(nil))
		}
		// one pack, not two
		packs := 0
		for _, balance := range model.GetActiveTransferBalances(ctx, networkId) {
			if !balance.Pro && balance.StartBalanceByteCount == model.Tib {
				packs += 1
			}
		}
		connect.AssertEqual(t, packs, 1)
	})
}

// The reference leg's amount rule is the webhook's: a recorded payment whose
// reference now names its quote is credited 5 cents short of $6, and one 10
// cents short stays recorded.
func TestSolanaReconcileReferenceLegCreditsAPaymentShortByCents(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, amountMicro := test.quote("shortwithin", 6, 2561, 30*time.Minute)
		signature := test.recordNamed("shortwithin", reference, amountMicro-50_000)
		beyondNetworkId, beyondReference, beyondAmountMicro := test.quote("shortbeyond", 6, 2562, 30*time.Minute)
		beyondSignature := test.recordNamed("shortbeyond", beyondReference, beyondAmountMicro-100_000)

		result := test.reconcile(false)
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 1)
		test.assertCreditedOnce(networkId, reference, signature)
		test.assertUncredited(beyondNetworkId, beyondReference, beyondSignature)
	})
}

// A credit of two receipts, the second of 2 cents: when that one leaves the
// chain, the first alone would still have paid the invoice, so the plan stands
// and only the receipt is marked orphaned. When the first goes too, the credit
// is ended as before.
func TestCryptoReconcileKeepsACreditStillPaidWithoutAReceipt(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		moneroReconcileHasCredentials = func() bool { return true }
		cryptoTestStandardRates(t)
		wallet := newFakeCryptoWallet(model.CryptoAssetXmr)
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{model.CryptoAssetXmr: wallet})
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptoshortfallorphan")

		intent := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 3, 821)
		centsAtomic := intent.AmountAtomic * 2 / 300
		most := cryptoDbReceipt(t, ctx, intent, "tx-shortfall-most", intent.AmountAtomic-centsAtomic, 12)
		cents := cryptoDbReceipt(t, ctx, intent, "tx-shortfall-cents", centsAtomic, 12)
		keys := []model.CryptoPaymentReceiptKey{most.Key(), cents.Key()}
		credited, err := cryptoCreditIntent(clientSession, intent, &cryptoCredit{
			usdNanoCents: intent.PriceUsdNanoCents,
			receipts:     keys,
			receiptUsd: map[model.CryptoPaymentReceiptKey]model.NanoCents{
				most.Key():  cryptoOnTimeShareNanoCents(intent, most.AmountAtomic),
				cents.Key(): cryptoOnTimeShareNanoCents(intent, cents.AmountAtomic),
			},
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		model.MarkCryptoPaymentReceiptsFinalInConn(nil, ctx, model.CryptoAssetXmr, keys, server.NowUtc())
		model.SetCryptoScanCursorSuccessInConn(nil, ctx, model.CryptoAssetXmr, 1000, 1000, 1000, 1000, server.NowUtc())

		reconcile := func() *PaymentReconcileStoreResult {
			result, err := RunPaymentReconciliationWithOptions(
				reconcileTestSession(t, ctx),
				&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketMonero}},
			)
			connect.AssertEqual(t, err, nil)
			return result.StoreResults[model.SubscriptionMarketMonero]
		}
		states := func() map[string]string {
			txIdStates := map[string]string{}
			for _, receipt := range model.GetCryptoPaymentReceiptsForIntent(ctx, intent.IntentId) {
				txIdStates[receipt.TxId] = receipt.State
			}
			return txIdStates
		}

		// the wallet still shows the large one
		wallet.pay("tx-shortfall-most", 821, uint64(most.AmountAtomic))
		wallet.mine("tx-shortfall-most", 989)
		connect.AssertEqual(t, reconcile().Ended, 0)
		connect.AssertEqual(t, states(), map[string]string{
			"tx-shortfall-most":  model.CryptoReceiptStateCredited,
			"tx-shortfall-cents": model.CryptoReceiptStateOrphaned,
		})
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intent.IntentId).CreditedAt != nil, true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)

		// and then nothing of it
		wallet.drop("tx-shortfall-most")
		connect.AssertEqual(t, reconcile().Ended, 1)
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intent.IntentId).CreditedAt, (*time.Time)(nil))
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
	})
}
