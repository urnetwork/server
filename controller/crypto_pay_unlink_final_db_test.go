package controller

// Database-backed tests of the unlink once final (owner decision 31,
// 2026-12-11: credit as fast as now, keep the link until the chain is final,
// then unlink; model.CryptoPaymentFinality): a payment whose client showed the
// refund code and that leaves the chain before its coin's final depth still
// loses what it bought, as before refund codes, and one that reaches the depth
// is unlinked in the scan that sees it. Needs the test database
// (server.DefaultTestEnv) and pro.yml.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A Monero plan whose client showed the refund code, credited at one
// confirmation, is linked until its final depth of 10 blocks: when its
// payment leaves the chain before then, the reconcile follows the link,
// takes the credit back and ends its Pro, holding the payment for review.
func TestCryptoPaymentLeavingTheChainBeforeItIsFinalLosesItsGrant(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		moneroReconcileHasCredentials = func() bool { return true }
		wallet, taskSession := cryptoUnlinkTestRail(t, ctx)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "unlinkfinaldrop")

		plan, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, Plan: model.SolanaPlanYearly, ShowsRefundCode: true}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.Error, (*CryptoPaymentError)(nil))
		intentId := server.RequireParseId(plan.IntentId)
		// one confirmation: credited, not final
		cryptoUnlinkTestPayXmr(t, ctx, wallet, taskSession, plan.IntentId, "tx-unlink-final-drop", 1000)
		credited := model.GetCryptoPaymentIntent(ctx, intentId)
		connect.AssertEqual(t, credited.UnlinkedAt, (*time.Time)(nil))
		connect.AssertEqual(t, *credited.NetworkId, networkId)
		connect.AssertEqual(t, credited.RefundSecret != nil, true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		result, err := RunCryptoPaymentUnlink(taskSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Unlinked, 0)

		// the payment leaves the chain before its depth; its receipt, never
		// final, is due for re-verification
		wallet.drop("tx-unlink-final-drop")
		cryptoDbExec(ctx, `UPDATE crypto_payment_receipt SET update_time = now() - interval '3 hours' WHERE intent_id = $1`, intentId)
		model.SetCryptoScanCursorSuccessInConn(nil, ctx, model.CryptoAssetXmr, 1000, 1000, 1000, 1000, server.NowUtc())
		reconciled, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketMonero}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, reconciled.StoreResults[model.SubscriptionMarketMonero].Ended, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		for _, receipt := range model.GetCryptoPaymentReceiptsForIntent(ctx, intentId) {
			connect.AssertEqual(t, receipt.State, model.CryptoReceiptStateReview)
			connect.AssertEqual(t, receipt.ReviewReason, model.CryptoReviewReasonOrphaned)
		}
		taken := model.GetCryptoPaymentIntent(ctx, intentId)
		connect.AssertEqual(t, taken.CreditedAt, (*time.Time)(nil))
		connect.AssertEqual(t, taken.UnlinkedAt, (*time.Time)(nil))
	})
}

// A Monero plan whose client showed the refund code, credited at one
// confirmation, stays linked through the unlink job while it is short of its
// final depth; the scan that sees it 10 blocks deep marks it final and
// unlinks it: the renewal takes the pointer only its refund code derives,
// the invoice keeps only the code's hash, and its receipts' times are days.
// Its Pro stays.
func TestCryptoPaymentIsUnlinkedOnceItsChainIsFinal(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		wallet, taskSession := cryptoUnlinkTestRail(t, ctx)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "unlinkfinaldepth")

		plan, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, Plan: model.SolanaPlanYearly, ShowsRefundCode: true}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.Error, (*CryptoPaymentError)(nil))
		intentId := server.RequireParseId(plan.IntentId)
		secret, ok := model.ParseCryptoRefundCode(plan.RefundCode)
		connect.AssertEqual(t, ok, true)
		cryptoUnlinkTestPayXmr(t, ctx, wallet, taskSession, plan.IntentId, "tx-unlink-final-depth", 1000)

		// nine blocks on: still short of the depth, still linked
		wallet.setHeight(1008)
		_, err = RunCryptoPaymentScan(taskSession, model.CryptoAssetXmr)
		connect.AssertEqual(t, err, nil)
		result, err := RunCryptoPaymentUnlink(taskSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Unlinked, 0)
		connect.AssertEqual(t, *model.GetCryptoPaymentIntent(ctx, intentId).NetworkId, networkId)
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketMonero).transactionId, intentId.String())

		// ten blocks deep: final, and unlinked in that scan
		wallet.setHeight(1009)
		scanned, err := RunCryptoPaymentScan(taskSession, model.CryptoAssetXmr)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, scanned.Unlinked, 1)
		unlinked := model.GetCryptoPaymentIntent(ctx, intentId)
		connect.AssertEqual(t, unlinked.UnlinkedAt != nil, true)
		connect.AssertEqual(t, unlinked.NetworkId, (*server.Id)(nil))
		connect.AssertEqual(t, unlinked.RefundSecret, []byte(nil))
		connect.AssertEqual(t, unlinked.RefundHash, model.CryptoRefundHash(secret))
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketMonero).transactionId, model.CryptoInvoiceUnlinkKeys(intentId, secret).RenewalTransactionId(model.CryptoAssetXmr))
		day := func(value time.Time) bool { return value.Equal(value.Truncate(24 * time.Hour)) }
		for _, receipt := range model.GetCryptoPaymentReceiptsForIntent(ctx, intentId) {
			connect.AssertEqual(t, receipt.State, model.CryptoReceiptStateCredited)
			connect.AssertEqual(t, receipt.FinalAt != nil && day(*receipt.FinalAt), true)
			connect.AssertEqual(t, day(receipt.FirstSeenAt), true)
		}
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
	})
}

// A USDC invoice whose client showed the refund code, once credited and
// final, is unlinked with the payments the webhook recorded about its
// reference: an underpayment of its quote, recorded with the network, no
// longer names it.
func TestCryptoUnlinkForgetsAUsdcInvoicesRecordedPayments(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, taskSession := cryptoUnlinkTestRail(t, ctx)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "unlinkusdcshort")
		usdc, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly, ShowsRefundCode: true}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, usdc.Error, (*CryptoPaymentError)(nil))
		intentId := server.RequireParseId(usdc.IntentId)
		amountUsd := model.SolanaMicroToUsd(model.GetCryptoPaymentIntent(ctx, intentId).AmountAtomic)
		webhookSession := session.Testing_CreateClientSession(ctx, nil)

		// first too little, recorded with the network
		_, err = HeliusWebhook([]*SolanaTransaction{solanaTestPayment(usdc.Memo, "sig-unlink-usdc-short", amountUsd/2)}, webhookSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(t, ctx, `SELECT count(*) FROM solana_unfulfilled_payment WHERE payment_reference = $1 AND network_id = $2`, usdc.Memo, networkId), 1)
		// then in full: credited, and linked until final
		webhook, err := HeliusWebhook([]*SolanaTransaction{solanaTestPayment(usdc.Memo, "sig-unlink-usdc-full", amountUsd)}, webhookSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intentId).CreditedAt != nil, true)

		// final a minute after its credit: unlinked, and so is what the
		// webhook recorded about it
		cryptoDbExec(ctx, `UPDATE crypto_payment_intent SET credited_at = credited_at - interval '3 minutes' WHERE intent_id = $1`, intentId)
		result, err := RunCryptoPaymentUnlink(taskSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Unlinked, 1)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(t, ctx, `SELECT count(*) FROM solana_unfulfilled_payment WHERE payment_reference = $1 AND network_id IS NOT NULL`, usdc.Memo), 0)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(t, ctx, `SELECT count(*) FROM solana_unfulfilled_payment WHERE network_id = $1`, networkId), 0)
	})
}
