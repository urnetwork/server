package controller

// Database-backed tests of `bringyourctl crypto return` (owner decision 3,
// 2026-12-10: "Add them"): a held receipt and an unfulfilled USDC payment the
// owner sent back by hand are recorded as returned, and then neither counts
// as uncredited nor can be credited. Needs the test database
// (server.DefaultTestEnv) and pro.yml.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A held receipt whose coins the owner sent back is recorded as returned: the
// dry run writes nothing, a stale digest writes nothing, the commit moves the
// receipt to returned (its review reason kept) and records the outgoing
// transaction. The uncredited gauge stops counting it, `crypto credit` finds
// nothing to credit, the scanner seeing it again keeps it returned, and a
// second return is refused. `crypto credit` used to credit the returned
// coins.
func TestCryptoOperatorReturnOfAHeldReceipt(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		cryptoTestSanctions(t, map[string]bool{}, nil)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptoreturnheld")
		settings := model.DefaultSubscriptionMetricsSettings()
		settings.UncreditedMinAge = 0

		// half the quote, on time, held as underpaid
		intent := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, StripeItemData1Tib, 3, 731)
		short := cryptoDbReceipt(t, ctx, intent, "tx-returned-short", intent.AmountAtomic/2, 4)
		intentId := intent.IntentId
		model.SetCryptoPaymentReceiptsStateInConn(nil, ctx, &intentId, []model.CryptoPaymentReceiptKey{short.Key()}, model.CryptoReceiptStateReview, model.CryptoReviewReasonUnderpaid)
		connect.AssertEqual(t, model.LoadSubscriptionMetricsSnapshotWithSettings(ctx, server.NowUtc(), settings).UncreditedPayments[model.CryptoAssetXmr], int64(1))

		key := short.Key()
		target := CryptoReturnTarget{Receipt: &key}
		returnTx := "SyntheticReturnTx0123456789abcdef"
		plan, err := CryptoOperatorPlanReturn(ctx, target, cryptoRefundTestPayout, returnTx, false)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.State, CryptoReturnStateReturn)
		connect.AssertEqual(t, plan.AmountAtomic, short.AmountAtomic)
		connect.AssertEqual(t, *plan.IntentId, intentId)
		connect.AssertEqual(t, *plan.NetworkId, networkId)
		_, err = CryptoOperatorCommitReturn(clientSession, target, cryptoRefundTestPayout, returnTx, false, strings.Repeat("0", 64))
		connect.AssertEqual(t, err, ErrCryptoReturnDigestMismatch)
		connect.AssertEqual(t, model.GetCryptoPaymentReceiptsForIntent(ctx, intentId)[0].State, model.CryptoReceiptStateReview)

		committed, err := CryptoOperatorCommitReturn(clientSession, target, cryptoRefundTestPayout, returnTx, false, plan.Digest)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, committed.State, CryptoReturnStateReturned)
		returned := model.GetCryptoPaymentReceiptsForIntent(ctx, intentId)[0]
		connect.AssertEqual(t, returned.State, model.CryptoReceiptStateReturned)
		connect.AssertEqual(t, returned.ReviewReason, model.CryptoReviewReasonUnderpaid)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketMonero, model.PaymentReconcileActionReturned, key.TxId), 1)
		connect.AssertEqual(t, model.LoadSubscriptionMetricsSnapshotWithSettings(ctx, server.NowUtc(), settings).UncreditedPayments[model.CryptoAssetXmr], int64(0))

		// nothing credits the returned coins
		credited, err := CryptoOperatorCredit(clientSession, intentId, false)
		connect.AssertEqual(t, credited, false)
		connect.AssertEqual(t, err != nil, true)
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intentId).CreditedAt, (*time.Time)(nil))
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 0)

		// the scanner sees it again, deeper: it stays returned
		_, stored := model.UpsertCryptoPaymentReceiptInConn(nil, ctx, cryptoTestReceipt(intent, key.TxId, short.AmountAtomic, 12, short.FirstSeenAt, model.CryptoReceiptStateConfirmed))
		connect.AssertEqual(t, stored.State, model.CryptoReceiptStateReturned)

		// once
		again, err := CryptoOperatorPlanReturn(ctx, target, cryptoRefundTestPayout, returnTx, false)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.State, CryptoReturnStateRefused)
		connect.AssertEqual(t, again.RefusalError(), errCryptoReturnReturned)
	})
}

// A receipt is returned only when it is held and its coins are on the chain:
// a credited one is refunded instead, one the scanner may still credit waits
// for its invoice's void, and a sanctions hold needs counsel's clearance.
func TestCryptoOperatorReturnRefusals(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		cryptoTestSanctions(t, map[string]bool{}, nil)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptoreturnrefusals")
		returnTx := "SyntheticReturnTx0123456789abcdef"
		refusedWith := func(name string, key model.CryptoPaymentReceiptKey, sanctionsCleared bool, want string) {
			t.Helper()
			plan, err := CryptoOperatorPlanReturn(ctx, CryptoReturnTarget{Receipt: &key}, cryptoRefundTestPayout, returnTx, sanctionsCleared)
			connect.AssertEqual(t, err, nil)
			if plan.State != CryptoReturnStateRefused || !strings.Contains(strings.Join(plan.Refusals, "; "), want) {
				t.Fatalf("%s: state %s, refusals %v, want one that says %q", name, plan.State, plan.Refusals, want)
			}
		}

		paid := cryptoRefundTestCredit(t, ctx, clientSession, cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, StripeItemData1Tib, 3, 751), "tx-return-credited")
		refusedWith("credited", model.GetCryptoPaymentReceiptsForIntent(ctx, paid.IntentId)[0].Key(), false, "refund its invoice")

		open := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, StripeItemData1Tib, 3, 752)
		seen := cryptoDbReceipt(t, ctx, open, "tx-return-seen", open.AmountAtomic, 1)
		refusedWith("not held", seen.Key(), false, "the scanner may still credit it")

		held := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, StripeItemData1Tib, 3, 753)
		listed := cryptoDbReceipt(t, ctx, held, "tx-return-listed", held.AmountAtomic, 4)
		heldId := held.IntentId
		model.SetCryptoPaymentReceiptsStateInConn(nil, ctx, &heldId, []model.CryptoPaymentReceiptKey{listed.Key()}, model.CryptoReceiptStateReview, model.CryptoReviewReasonSanctionsHold)
		refusedWith("a sanctions hold", listed.Key(), false, "--sanctions-cleared")
		plan, err := CryptoOperatorPlanReturn(ctx, CryptoReturnTarget{Receipt: &model.CryptoPaymentReceiptKey{Asset: listed.Asset, TxId: listed.TxId, OutputKey: listed.OutputKey}}, cryptoRefundTestPayout, returnTx, true)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.State, CryptoReturnStateReturn)

		model.SetCryptoPaymentReceiptsStateInConn(nil, ctx, &heldId, []model.CryptoPaymentReceiptKey{listed.Key()}, model.CryptoReceiptStateReview, model.CryptoReviewReasonOrphaned)
		refusedWith("left the chain", listed.Key(), true, "left the chain")
		refusedWith("no such receipt", model.CryptoPaymentReceiptKey{Asset: model.CryptoAssetXmr, TxId: "tx-return-none", OutputKey: "0"}, false, "no such receipt")
	})
}

// An unfulfilled USDC payment whose coins the owner sent back is recorded as
// returned: its row keeps the returned reason and records nothing else, a
// returned event names it, the uncredited gauge stops counting it, a webhook
// redelivery does not record it again, no reconcile leg lists it, and a second
// return is refused. Nothing but a credit used to clear it.
func TestCryptoOperatorReturnOfAnUnfulfilledUsdcPayment(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestSanctions(t, map[string]bool{}, nil)
		clientSession := reconcileTestSession(t, ctx)
		now := server.NowUtc()

		transactionTime := now.Add(-2 * time.Hour)
		sender := "SyntheticSender11111111111111111111111111"
		payment := &model.UnfulfilledSolanaPayment{
			TxSignature:     "SyntheticReturnedUsdcSignature",
			Reason:          model.SolanaUnfulfilledReasonNoIntent,
			TokenAmountUsd:  40,
			TransactionTime: &transactionTime,
			SenderAccount:   &sender,
		}
		connect.AssertEqual(t, model.RecordUnfulfilledSolanaPayment(ctx, payment), nil)
		connect.AssertEqual(t, model.LoadSubscriptionMetricsSnapshot(ctx, now).UncreditedPayments[model.CryptoAssetUsdcSolana], int64(1))

		target := CryptoReturnTarget{UsdcSignature: payment.TxSignature}
		returnTx := "SyntheticUsdcReturnSignature"
		plan, err := CryptoOperatorPlanReturn(ctx, target, sender, returnTx, false)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.State, CryptoReturnStateReturn)
		connect.AssertEqual(t, plan.AmountAtomic, int64(40_000_000))
		connect.AssertEqual(t, plan.Reason, model.SolanaUnfulfilledReasonNoIntent)
		committed, err := CryptoOperatorCommitReturn(clientSession, target, sender, returnTx, false, plan.Digest)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, committed.State, CryptoReturnStateReturned)

		returned, err := model.GetUnfulfilledSolanaPayment(ctx, payment.TxSignature)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, returned.Reason, model.SolanaUnfulfilledReasonReturned)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketSolana, model.PaymentReconcileActionReturned, payment.TxSignature), 1)
		connect.AssertEqual(t, model.LoadSubscriptionMetricsSnapshot(ctx, server.NowUtc()).UncreditedPayments[model.CryptoAssetUsdcSolana], int64(0))

		// a redelivery records nothing again, and no leg lists it
		connect.AssertEqual(t, model.RecordUnfulfilledSolanaPayment(ctx, payment), nil)
		returned, err = model.GetUnfulfilledSolanaPayment(ctx, payment.TxSignature)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, returned.Reason, model.SolanaUnfulfilledReasonReturned)
		for _, reason := range []string{model.SolanaUnfulfilledReasonNoIntent, model.SolanaUnfulfilledReasonUnderpaid} {
			for _, listed := range model.ListUnfulfilledSolanaPayments(ctx, reason, 100) {
				connect.AssertEqual(t, listed.TxSignature != payment.TxSignature, true)
			}
		}

		// once
		again, err := CryptoOperatorPlanReturn(ctx, target, sender, returnTx, false)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.State, CryptoReturnStateRefused)
		connect.AssertEqual(t, again.RefusalError(), errCryptoReturnReturned)
	})
}
