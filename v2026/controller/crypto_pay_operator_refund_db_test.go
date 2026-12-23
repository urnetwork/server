package controller

// Database-backed tests of the crypto refund entry points (owner decision 3,
// 2026-12-10: "Add them"): a refund of an invoice whose grant ran out, a
// refund past the 30-day unlink through the invoice's unlink pointer, a
// refund of the old Solana Pay endpoints' payments by their reference, and the
// guard that never credits a refunded invoice again. Needs the test database
// (server.DefaultTestEnv).

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A synthetic Monero address of the refund destination's shape.
var cryptoRefundTestPayout = "5" + fmt.Sprintf("%094d", 7)

// A synthetic Solana address of the refund destination's shape.
const cryptoRefundTestSolanaPayout = "SyntheticPayout1111111111111111111111111111"

// Credits an xmr invoice from one confirmed receipt of its full amount, as the
// scanner does, and reads it back.
func cryptoRefundTestCredit(
	t testing.TB,
	ctx context.Context,
	clientSession *session.ClientSession,
	intent *model.CryptoPaymentIntent,
	txId string,
) *model.CryptoPaymentIntent {
	t.Helper()
	receipt := cryptoDbReceipt(t, ctx, intent, txId, intent.AmountAtomic, 4)
	credited, err := cryptoCreditIntent(clientSession, intent, &cryptoCredit{
		usdNanoCents: intent.PriceUsdNanoCents,
		receipts:     []model.CryptoPaymentReceiptKey{receipt.Key()},
		receiptUsd:   map[model.CryptoPaymentReceiptKey]model.NanoCents{receipt.Key(): intent.PriceUsdNanoCents},
	})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, credited, true)
	return model.GetCryptoPaymentIntent(ctx, intent.IntentId)
}

// The end time of a renewal row by its market and transaction id, and how
// many rows carry it.
func cryptoRefundTestRenewalEnd(t testing.TB, ctx context.Context, market string, transactionId string) (endTime time.Time, count int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT end_time FROM subscription_renewal WHERE market = $1 AND transaction_id = $2`,
			market,
			transactionId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				server.Raise(result.Scan(&endTime))
				count += 1
			}
		})
	})
	return
}

// The end time of a transfer balance.
func cryptoRefundTestBalanceEnd(t testing.TB, ctx context.Context, balanceId server.Id) (endTime time.Time) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT end_time FROM transfer_balance WHERE balance_id = $1`, balanceId).Scan(&endTime))
	})
	return
}

// A refund of an invoice whose grant ran out is recorded, once: refunded_at,
// its refunded event with the destination, and a refund marker of the pack's
// balance, which the data-pack fulfilment then stops counting. Nothing is
// ended: the balance keeps its own end. It used to be refused as ending
// nothing, recorded nothing, and kept counting.
func TestCryptoOperatorRefundAfterTheGrantEnded(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		cryptoTestSanctions(t, map[string]bool{}, nil)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptorefundended")

		pack := cryptoRefundTestCredit(t, ctx, clientSession, cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, StripeItemData1Tib, 3, 701), "tx-refund-ended")
		// its data ran out an hour ago
		endedAt := server.NowUtc().Add(-time.Hour).Truncate(time.Microsecond)
		cryptoDbExec(ctx, `UPDATE transfer_balance SET end_time = $2 WHERE balance_id = $1`, *pack.BalanceId, endedAt)

		refund, err := CryptoOperatorRefund(clientSession, pack.IntentId, cryptoRefundTestPayout)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refund.EndedNetworkIds, []server.Id(nil))
		connect.AssertEqual(t, refund.ReceivedAtomic, pack.AmountAtomic)
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, pack.IntentId).RefundedAt != nil, true)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketMonero, model.PaymentReconcileActionRefunded, pack.IntentId.String()), 1)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketMonero, model.PaymentReconcileActionRefundedBalance, pack.BalanceId.String()), 1)
		connect.AssertEqual(t, cryptoRefundTestBalanceEnd(t, ctx, *pack.BalanceId).Equal(endedAt), true)

		// the fulfilment no longer counts the refunded pack
		snapshot := model.LoadSubscriptionMetricsSnapshot(ctx, server.NowUtc())
		connect.AssertEqual(t, snapshot.DataPackFulfillments[model.SubscriptionMetricsDataPackWindow{
			Source: model.SubscriptionMetricsDataPackDirect,
			Window: model.SubscriptionMetricsWindowAll,
		}], int64(0))

		// once (mmm/ZCASH-CONTRACT.md §3.13.8)
		_, err = CryptoOperatorRefund(clientSession, pack.IntentId, cryptoRefundTestPayout)
		connect.AssertEqual(t, err, errCryptoRefundRefused)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketMonero, model.PaymentReconcileActionRefunded, pack.IntentId.String()), 1)
	})
}

// Past the 30-day unlink an invoice is refunded through its unlink pointer: a
// plan ends exactly its own renewal, never another year of the same network,
// coin and price, and the network stays Pro on that other year; a data pack
// ends exactly its own balance; a data code is voided. Each is recorded once,
// the plan's window marked under its pointer. It used to be refused (refund by
// hand), and the unlink's random ids left nothing to find the renewal by.
func TestCryptoOperatorRefundPastTheUnlink(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		cryptoTestSanctions(t, map[string]bool{}, nil)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptorefundunlinked")

		first := cryptoRefundTestCredit(t, ctx, clientSession, cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, 711), "tx-unlinked-first")
		second := cryptoRefundTestCredit(t, ctx, clientSession, cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, 712), "tx-unlinked-second")
		pack := cryptoRefundTestCredit(t, ctx, clientSession, cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, StripeItemData1Tib, 3, 713), "tx-unlinked-pack")
		code := cryptoRefundTestCredit(t, ctx, clientSession, cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, nil, StripeItemData1Tib, 3, 714), "tx-unlinked-code")
		packBalanceId := *pack.BalanceId
		codeId := *code.BalanceCodeId

		// the unlink, as if 30 days had passed since each credit
		now := server.NowUtc()
		connect.AssertEqual(t, model.UnlinkCryptoPaymentIntents(ctx, now.Add(time.Hour), 100, now), 4)
		for _, intent := range []*model.CryptoPaymentIntent{first, second, pack, code} {
			unlinked := model.GetCryptoPaymentIntent(ctx, intent.IntentId)
			connect.AssertEqual(t, unlinked.UnlinkedAt != nil, true)
			connect.AssertEqual(t, unlinked.NetworkId, (*server.Id)(nil))
		}
		// the renewals no longer carry the invoices' ids, but their pointers
		firstPointer := model.CryptoPaymentUnlinkedRenewalTransactionId(model.CryptoAssetXmr, first.IntentId)
		secondPointer := model.CryptoPaymentUnlinkedRenewalTransactionId(model.CryptoAssetXmr, second.IntentId)
		_, count := cryptoRefundTestRenewalEnd(t, ctx, model.SubscriptionMarketMonero, first.IntentId.String())
		connect.AssertEqual(t, count, 0)
		secondEnd, count := cryptoRefundTestRenewalEnd(t, ctx, model.SubscriptionMarketMonero, secondPointer)
		connect.AssertEqual(t, count, 1)

		beforeRefund := server.NowUtc()
		refund, err := CryptoOperatorRefund(clientSession, first.IntentId, cryptoRefundTestPayout)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refund.EndedNetworkIds, []server.Id{networkId})
		// exactly the first year ended; the second, which waited for it, is whole
		firstEnd, count := cryptoRefundTestRenewalEnd(t, ctx, model.SubscriptionMarketMonero, firstPointer)
		connect.AssertEqual(t, count, 1)
		connect.AssertEqual(t, firstEnd.Before(beforeRefund.Truncate(time.Microsecond)), false)
		connect.AssertEqual(t, server.NowUtc().Before(firstEnd), false)
		keptEnd, count := cryptoRefundTestRenewalEnd(t, ctx, model.SubscriptionMarketMonero, secondPointer)
		connect.AssertEqual(t, count, 1)
		connect.AssertEqual(t, keptEnd, secondEnd)
		// the hourly task starts the second year now, though its invoice no longer
		// knows the network
		moved, err := RebaseQueuedGiftYears(&RebaseQueuedGiftYearsArgs{}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, moved.NetworkCount, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		// recorded once, past the unlink: the refund's day, its event naming no
		// network, its window marked under its pointer
		refunded := model.GetCryptoPaymentIntent(ctx, first.IntentId)
		connect.AssertEqual(t, refunded.RefundedAt != nil, true)
		connect.AssertEqual(t, refunded.RefundedAt.Equal(refunded.RefundedAt.Truncate(24*time.Hour)), true)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketMonero, model.PaymentReconcileActionRefunded, first.IntentId.String()), 1)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketMonero, model.PaymentReconcileActionRefundedRenewal, firstPointer), 1)
		_, err = CryptoOperatorRefund(clientSession, first.IntentId, cryptoRefundTestPayout)
		connect.AssertEqual(t, err, errCryptoRefundRefused)

		// the data pack: exactly its own balance, found by its pointer
		refund, err = CryptoOperatorRefund(clientSession, pack.IntentId, cryptoRefundTestPayout)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refund.EndedNetworkIds, []server.Id{networkId})
		connect.AssertEqual(t, server.NowUtc().Before(cryptoRefundTestBalanceEnd(t, ctx, packBalanceId)), false)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketMonero, model.PaymentReconcileActionRefundedBalance, packBalanceId.String()), 1)

		// the code: voided, found by its pointer
		refund, err = CryptoOperatorRefund(clientSession, code.IntentId, cryptoRefundTestPayout)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refund.EndedNetworkIds, []server.Id(nil))
		var voided bool
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT cancel_time IS NOT NULL FROM transfer_balance_code WHERE balance_code_id = $1`, codeId).Scan(&voided))
		})
		connect.AssertEqual(t, voided, true)
	})
}

// The old Solana Pay endpoints' payments are refunded by their reference: a
// plan of POST /solana/payment-intent ends its renewal, its Pro balance and
// its cycle's grant; a data pack of POST /pay/data/solana-intent ends exactly
// its own balance, which keeps its reference, and not another pack of the same
// network and price; past the old endpoints' unlink a plan is found by its
// pointer. Each is recorded once, as a refunded event under its reference
// with a marker of what it covered; a stale digest writes nothing. There was
// no entry point: no crypto invoice names these payments.
func TestCryptoOperatorRefundBySolanaReference(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		setProCycleTestData(t, reconcileTestProByteCount)
		cryptoTestSanctions(t, map[string]bool{}, nil)
		taskSession := session.Testing_CreateClientSession(ctx, nil)
		day := 24 * time.Hour

		// a yearly plan, credited by the webhook a day ago
		planReference := solanaSyntheticReference("refund-plan-reference")
		planNetworkId, _, _ := solanaUnlinkTestPlan(t, ctx, "solanarefundplan", planReference, "sig-refund-plan", day, day)
		paid := readReconcileTestEntitlement(t, ctx, planNetworkId)
		target := CryptoRefundTarget{SolanaReference: planReference}
		plan, err := CryptoOperatorPlanRefund(ctx, target, cryptoRefundTestSolanaPayout, "SyntheticReturnTx1")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.State, CryptoRefundStateRefund)
		connect.AssertEqual(t, plan.Kind, cryptoRefundKindPlan)
		connect.AssertEqual(t, len(plan.Renewals), 1)
		connect.AssertEqual(t, plan.Renewals[0].TransactionId, planReference)
		connect.AssertEqual(t, plan.Running(plan.Renewals[0].EndTime), true)
		// a stale digest writes nothing
		_, err = CryptoOperatorCommitRefund(taskSession, target, cryptoRefundTestSolanaPayout, "SyntheticReturnTx1", strings.Repeat("0", 64))
		connect.AssertEqual(t, err, ErrCryptoRefundDigestMismatch)
		assertReconcileTestKept(t, "a stale digest", ctx, planNetworkId, paid)
		// the commit
		beforeRefund := server.NowUtc()
		committed, err := CryptoOperatorCommitRefund(taskSession, target, cryptoRefundTestSolanaPayout, "SyntheticReturnTx1", plan.Digest)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, committed.State, CryptoRefundStateRefunded)
		connect.AssertEqual(t, committed.EndedNetworkIds, []server.Id{planNetworkId})
		assertReconcileTestEnded(t, "the refunded plan", ctx, planNetworkId, paid, beforeRefund)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketSolana, model.PaymentReconcileActionRefunded, planReference), 1)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketSolana, model.PaymentReconcileActionRefundedRenewal, planReference), 1)
		// once
		again, err := CryptoOperatorPlanRefund(ctx, target, cryptoRefundTestSolanaPayout, "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.State, CryptoRefundStateRefused)
		connect.AssertEqual(t, again.RefusalError(), errCryptoRefundSolanaRefused)

		// two packs of the same network and price, bought on the buy-data page
		packNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, packNetworkId, "solanarefundpack", server.NewId())
		pageSession := session.Testing_CreateClientSession(ctx, nil)
		solanaTestAmountSuffixes(t, 211, 212)
		buy := func(reference string, signature string) {
			quote, err := PayDataSolanaIntent(&PayDataSolanaIntentArgs{
				ItemId:      StripeItemData1Tib,
				NetworkName: "solanarefundpack",
				Reference:   reference,
			}, pageSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, quote.Error, (*PayDataCheckoutError)(nil))
			webhook, err := HeliusWebhook([]*SolanaTransaction{solanaTestMemoPayment(reference, signature, quote.AmountUsd)}, taskSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
		}
		refundedPackReference := solanaSyntheticReference("SyntheticRefundPackReferenceAAAAAAAAAAAAAA")
		keptPackReference := solanaSyntheticReference("SyntheticRefundPackReferenceBBBBBBBBBBBBBB")
		buy(refundedPackReference, "sig-refund-pack-a")
		buy(keptPackReference, "sig-refund-pack-b")
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, packNetworkId)), 2)

		packTarget := CryptoRefundTarget{SolanaReference: refundedPackReference}
		packPlan, err := CryptoOperatorPlanRefund(ctx, packTarget, cryptoRefundTestSolanaPayout, "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, packPlan.State, CryptoRefundStateRefund)
		connect.AssertEqual(t, packPlan.Kind, cryptoRefundKindData)
		connect.AssertEqual(t, len(packPlan.Balances), 1)
		connect.AssertEqual(t, packPlan.NothingFound, "")
		packBalanceId := packPlan.Balances[0].BalanceId
		committed, err = CryptoOperatorCommitRefund(taskSession, packTarget, cryptoRefundTestSolanaPayout, "", packPlan.Digest)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, committed.EndedNetworkIds, []server.Id{packNetworkId})
		// exactly its own balance ended; the other pack runs
		left := model.GetActiveTransferBalances(ctx, packNetworkId)
		connect.AssertEqual(t, len(left), 1)
		connect.AssertEqual(t, left[0].BalanceId != packBalanceId, true)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketSolana, model.PaymentReconcileActionRefunded, refundedPackReference), 1)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketSolana, model.PaymentReconcileActionRefundedBalance, packBalanceId.String()), 1)

		// a plan past the old endpoints' unlink: credited 31 days ago
		unlinkedReference := solanaSyntheticReference("refund-plan-unlinked-reference")
		unlinkedNetworkId, unlinkedSession, _ := solanaUnlinkTestPlan(t, ctx, "solanarefundunlinked", unlinkedReference, "sig-refund-plan-unlinked", 31*day, 31*day)
		result, err := RunCryptoPaymentUnlink(unlinkedSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.SolanaUnlinked, 1)
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, unlinkedReference).NetworkId, server.Id{})
		unlinkedPaid := readReconcileTestEntitlement(t, ctx, unlinkedNetworkId)
		unlinkedTarget := CryptoRefundTarget{SolanaReference: unlinkedReference}
		unlinkedPlan, err := CryptoOperatorPlanRefund(ctx, unlinkedTarget, cryptoRefundTestSolanaPayout, "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, unlinkedPlan.State, CryptoRefundStateRefund)
		connect.AssertEqual(t, unlinkedPlan.PastUnlink, true)
		connect.AssertEqual(t, len(unlinkedPlan.Renewals), 1)
		connect.AssertEqual(t, unlinkedPlan.Renewals[0].TransactionId, model.SolanaPaymentUnlinkedRenewalTransactionId(unlinkedReference))
		beforeRefund = server.NowUtc()
		_, err = CryptoOperatorCommitRefund(taskSession, unlinkedTarget, cryptoRefundTestSolanaPayout, "", unlinkedPlan.Digest)
		connect.AssertEqual(t, err, nil)
		assertReconcileTestEnded(t, "the refunded plan past the unlink", ctx, unlinkedNetworkId, unlinkedPaid, beforeRefund)

		// the other pack past the unlink, quoted 31 days ago: its balance
		// carries the payment's pointer, and its refund ends exactly it
		quotedAt := server.NowUtc().Add(-31 * day)
		cryptoDbExec(
			ctx,
			`UPDATE solana_payment_intent SET created_at = $2, expires_at = $3 WHERE payment_reference = $1`,
			keptPackReference,
			quotedAt,
			quotedAt.Add(payDataSolanaIntentDuration),
		)
		result, err = RunCryptoPaymentUnlink(unlinkedSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.SolanaUnlinked, 1)
		keptTarget := CryptoRefundTarget{SolanaReference: keptPackReference}
		keptPlan, err := CryptoOperatorPlanRefund(ctx, keptTarget, cryptoRefundTestSolanaPayout, "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, keptPlan.State, CryptoRefundStateRefund)
		connect.AssertEqual(t, keptPlan.PastUnlink, true)
		connect.AssertEqual(t, len(keptPlan.Balances), 1)
		connect.AssertEqual(t, keptPlan.Balances[0].BalanceId, left[0].BalanceId)
		committed, err = CryptoOperatorCommitRefund(taskSession, keptTarget, cryptoRefundTestSolanaPayout, "", keptPlan.Digest)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, committed.EndedNetworkIds, []server.Id{packNetworkId})
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, packNetworkId)), 0)
	})
}

// A refunded invoice is never credited again: when the reconcile's verify leg
// then finds its payment gone from the chain, the invoice stays credited and
// refunded, and `crypto credit` refuses it, so the refunded year is not
// granted anew. The verify leg used to take the credit back, and a credit
// again granted the year a second time. An invoice whose client did not show
// the refund code, still linked and refunded by its id, has its receipt held
// for review; one whose client showed it, unlinked once final and refunded by
// its code, has its receipt marked orphaned, and the reconcile records the
// transaction once for an operator.
func TestCryptoOperatorCreditRefusesARefundedInvoice(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		moneroReconcileHasCredentials = func() bool { return true }
		cryptoTestStandardRates(t)
		wallet := newFakeCryptoWallet(model.CryptoAssetXmr)
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{model.CryptoAssetXmr: wallet})
		cryptoTestSanctions(t, map[string]bool{}, nil)

		// a year paid by a transaction the wallet no longer shows, final, then
		// refunded
		type refunded struct {
			intent        *model.CryptoPaymentIntent
			networkId     server.Id
			clientSession *session.ClientSession
			linked        bool
		}
		refund := func(name string, index int64, txId string, linked bool) *refunded {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, name)
			intent := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, index)
			var refundCode string
			if !linked {
				// its client showed the refund code, so it is unlinked once final
				refundCode = model.FormatCryptoRefundCode(cryptoTestShowRefundCode(t, ctx, intent))
			}
			receipt := cryptoDbReceipt(t, ctx, intent, txId, intent.AmountAtomic, 12)
			credited, err := cryptoCreditIntent(clientSession, intent, &cryptoCredit{
				usdNanoCents: intent.PriceUsdNanoCents,
				receipts:     []model.CryptoPaymentReceiptKey{receipt.Key()},
				receiptUsd:   map[model.CryptoPaymentReceiptKey]model.NanoCents{receipt.Key(): intent.PriceUsdNanoCents},
			})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, credited, true)
			model.MarkCryptoPaymentReceiptsFinalInConn(nil, ctx, model.CryptoAssetXmr, []model.CryptoPaymentReceiptKey{receipt.Key()}, server.NowUtc())
			// final: unlinked when its client showed the refund code
			model.UnlinkFinalCryptoPaymentIntents(ctx, model.CryptoAssetXmr, 100, server.NowUtc())
			connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intent.IntentId).UnlinkedAt == nil, linked)

			if linked {
				_, err = CryptoOperatorRefund(clientSession, intent.IntentId, cryptoRefundTestPayout)
			} else {
				_, err = CryptoOperatorRefundByCode(clientSession, refundCode, cryptoRefundTestPayout)
			}
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
			return &refunded{intent: intent, networkId: networkId, clientSession: clientSession, linked: linked}
		}
		payments := []*refunded{
			refund("cryptorefundgone", 721, "tx-refunded-gone", true),
			refund("cryptorefundgoneunlinked", 722, "tx-refunded-gone-unlinked", false),
		}

		model.SetCryptoScanCursorSuccessInConn(nil, ctx, model.CryptoAssetXmr, 1000, 1000, 1000, 1000, server.NowUtc())
		_, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketMonero}},
		)
		connect.AssertEqual(t, err, nil)
		for _, payment := range payments {
			intent := payment.intent
			for _, held := range model.GetCryptoPaymentReceiptsForIntent(ctx, intent.IntentId) {
				if payment.linked {
					connect.AssertEqual(t, held.State, model.CryptoReceiptStateReview)
					connect.AssertEqual(t, held.ReviewReason, model.CryptoReviewReasonOrphaned)
				} else {
					connect.AssertEqual(t, held.State, model.CryptoReceiptStateOrphaned)
				}
			}
			after := model.GetCryptoPaymentIntent(ctx, intent.IntentId)
			connect.AssertEqual(t, after.CreditedAt != nil, true)
			connect.AssertEqual(t, after.RefundedAt != nil, true)

			credited, err := CryptoOperatorCredit(payment.clientSession, intent.IntentId, false)
			connect.AssertEqual(t, credited, false)
			connect.AssertEqual(t, err != nil && strings.Contains(err.Error(), "refunded"), true)
			connect.AssertEqual(t, model.IsProNetwork(ctx, payment.networkId), false)
			connect.AssertEqual(t, cryptoDbRenewals(t, ctx, payment.networkId, model.SubscriptionMarketMonero).count, 1)

			// the model's own guard, past the controller's
			server.Tx(ctx, func(tx server.PgTx) {
				connect.AssertEqual(t, model.UncreditCryptoPaymentIntentInTx(tx, ctx, intent.IntentId), false)
			})
			connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intent.IntentId).CreditedAt != nil, true)
		}
		// the unlinked payment's transaction is recorded once, naming no
		// network
		var recorded int
		var named int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
				SELECT count(*), count(network_id) FROM payment_reconciliation_event
				WHERE store = 'monero' AND action = 'error' AND evidence = 'tx-refunded-gone-unlinked'
			`).Scan(&recorded, &named))
		})
		connect.AssertEqual(t, recorded, 1)
		connect.AssertEqual(t, named, 0)
	})
}

// The refund's refusals write nothing: an unknown invoice, one never
// credited, a destination that is not an address, an outgoing transaction that
// is not one, and a Solana Pay reference nothing paid or no intent has.
func TestCryptoOperatorRefundRefusals(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		cryptoTestSanctions(t, map[string]bool{}, nil)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptorefundrefusals")
		refusedWith := func(name string, plan *CryptoRefundPlan, err error, want string) {
			t.Helper()
			connect.AssertEqual(t, err, nil)
			if plan.State != CryptoRefundStateRefused || plan.Digest != "" || !strings.Contains(strings.Join(plan.Refusals, "; "), want) {
				t.Fatalf("%s: state %s, refusals %v, want one that says %q", name, plan.State, plan.Refusals, want)
			}
		}

		missing := server.NewId()
		plan, err := CryptoOperatorPlanRefund(ctx, CryptoRefundTarget{IntentId: &missing}, cryptoRefundTestPayout, "")
		refusedWith("no such invoice", plan, err, "no such invoice")
		open := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, 741)
		plan, err = CryptoOperatorPlanRefund(ctx, CryptoRefundTarget{IntentId: &open.IntentId}, cryptoRefundTestPayout, "")
		refusedWith("never credited", plan, err, "never credited")

		pack := cryptoRefundTestCredit(t, ctx, clientSession, cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, StripeItemData1Tib, 3, 742), "tx-refund-refusals")
		plan, err = CryptoOperatorPlanRefund(ctx, CryptoRefundTarget{IntentId: &pack.IntentId}, "not an address", "")
		refusedWith("not an address", plan, err, "does not look like a xmr address")
		plan, err = CryptoOperatorPlanRefund(ctx, CryptoRefundTarget{IntentId: &pack.IntentId}, cryptoRefundTestPayout, "tx with spaces")
		refusedWith("not a transaction", plan, err, "does not look like a transaction id")
		_, err = CryptoOperatorCommitRefund(clientSession, CryptoRefundTarget{IntentId: &pack.IntentId}, cryptoRefundTestPayout, "tx with spaces", strings.Repeat("0", 64))
		connect.AssertEqual(t, err != nil, true)
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, pack.IntentId).RefundedAt, (*time.Time)(nil))
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketMonero, model.PaymentReconcileActionRefunded, pack.IntentId.String()), 0)

		// an old endpoint's reference nothing paid, and one no intent has
		reference := "refund-refused-open-reference"
		connect.AssertEqual(t, model.CreateSolanaPaymentIntentForNetwork(ctx, reference, networkId, 1, StripeItemData1Tib, server.NowUtc().Add(time.Hour)), nil)
		plan, err = CryptoOperatorPlanRefund(ctx, CryptoRefundTarget{SolanaReference: reference}, cryptoRefundTestSolanaPayout, "")
		refusedWith("never paid", plan, err, "never paid")
		plan, err = CryptoOperatorPlanRefund(ctx, CryptoRefundTarget{SolanaReference: "refund-refused-no-such-reference"}, cryptoRefundTestSolanaPayout, "")
		refusedWith("no such reference", plan, err, "no Solana Pay payment has that reference")
	})
}
