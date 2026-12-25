package controller

// Database-backed tests of the unlink once final (owner decision 31,
// 2026-12-11: credit as fast as now, keep the link until the chain is final,
// then unlink; model.CryptoPaymentFinality): a payment whose client showed the
// refund code and that leaves the chain before its coin's final depth still
// loses what it bought, as before refund codes, and one that reaches the depth
// is unlinked in the scan that sees it. Needs the test database
// (server.DefaultTestEnv).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A Monero plan whose client showed the refund code, credited at one
// confirmation, is linked until its final depth of 10 blocks: when its
// payment leaves the chain before then, the reconcile follows the link,
// takes the credit back and ends its Pro, holding the payment for review.
func TestCryptoPaymentLeavingTheChainBeforeItIsFinalLosesItsGrant(t *testing.T) {
	installSyntheticPro(t)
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
		// final, is due for re-verification. The reconcile takes the wallet's
		// "not found" as proof only once the chain is the final depth past
		// the payment's block (block 1000, 10 blocks: 1010), as the scanner
		// does, and the payment is still linked then: a receipt that left the
		// chain is never marked final, so its invoice is never unlinked
		wallet.drop("tx-unlink-final-drop")
		wallet.setHeight(1010)
		cryptoDbExec(ctx, `UPDATE crypto_payment_receipt SET update_time = now() - interval '3 hours' WHERE intent_id = $1`, intentId)
		model.SetCryptoScanCursorSuccessInConn(nil, ctx, model.CryptoAssetXmr, 1010, 1010, 1010, 1010, server.NowUtc())
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intentId).UnlinkedAt, (*time.Time)(nil))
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
	installSyntheticPro(t)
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
	installSyntheticPro(t)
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

// Once a payment whose client showed the refund code is final and unlinked,
// every time on a row that names it is a day, whatever was written after the
// unlink: the invoice's and its quote's (its rate answers keep no fetch
// time), its receipts' through a later scan's re-report, its pool address's,
// the reconcile's events about it, and its data code's made time. A day and
// an amount stay, as the launch notes say; an exact time would join the
// payment to the renewal or the code it bought.
func TestCryptoUnlinkLeavesOnlyDays(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		wallet, taskSession := cryptoUnlinkTestRail(t, ctx)
		_, _, clientSession := cryptoDbTestNetwork(t, ctx, "unlinkdays")
		pageSession := session.Testing_CreateClientSession(ctx, nil)

		plan, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, Plan: model.SolanaPlanYearly, ShowsRefundCode: true}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.Error, (*CryptoPaymentError)(nil))
		code, err := CreateDataCryptoPaymentIntent(&CreateDataCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, ItemId: StripeItemData1Tib, Email: "unlinkdays@synthetic.example", ShowsRefundCode: true}, pageSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, code.Error, (*CryptoPaymentError)(nil))
		planId := server.RequireParseId(plan.IntentId)
		codeId := server.RequireParseId(code.IntentId)
		cryptoUnlinkTestPayXmr(t, ctx, wallet, taskSession, plan.IntentId, "tx-unlink-days-plan", 1000)
		cryptoUnlinkTestPayXmr(t, ctx, wallet, taskSession, code.IntentId, "tx-unlink-days-code", 1000)
		// an event of the reconcile's about the plan, at its exact time
		cryptoDbExec(ctx, `
			INSERT INTO payment_reconciliation_event (event_id, run_id, store, network_id, action, evidence, details, event_time)
			VALUES ($1, $2, 'monero', NULL, 'credited', $3, '{}', $4)
		`, server.NewId(), server.NewId(), planId.String(), server.NowUtc())

		// final, and unlinked; then a later scan reports the receipts again
		wallet.setHeight(1009)
		scanned, err := RunCryptoPaymentScan(taskSession, model.CryptoAssetXmr)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, scanned.Unlinked, 2)
		wallet.setHeight(1010)
		_, err = RunCryptoPaymentScan(taskSession, model.CryptoAssetXmr)
		connect.AssertEqual(t, err, nil)

		count := func(sql string, args ...any) int {
			return cryptoUnlinkedAtCreditTestCount(t, ctx, sql, args...)
		}
		for _, intentId := range []server.Id{planId, codeId} {
			connect.AssertEqual(t, count(`
				SELECT count(*) FROM crypto_payment_intent
				WHERE intent_id = $1 AND (
					quoted_at <> date_trunc('day', quoted_at) OR expires_at <> date_trunc('day', expires_at)
					OR create_time <> date_trunc('day', create_time) OR credited_at <> date_trunc('day', credited_at)
					OR unlinked_at <> date_trunc('day', unlinked_at)
				)
			`, intentId), 0)
			connect.AssertEqual(t, count(`SELECT count(*) FROM crypto_payment_intent WHERE intent_id = $1 AND rate_sources::text LIKE '%fetched_at%'`, intentId), 0)
			connect.AssertEqual(t, count(`
				SELECT count(*) FROM crypto_payment_receipt
				WHERE intent_id = $1 AND (
					first_seen_at <> date_trunc('day', first_seen_at) OR confirmed_at <> date_trunc('day', confirmed_at)
					OR final_at <> date_trunc('day', final_at) OR update_time <> date_trunc('day', update_time)
				)
			`, intentId), 0)
			connect.AssertEqual(t, count(`SELECT count(*) FROM crypto_payment_receipt WHERE intent_id = $1 AND final_at IS NOT NULL`, intentId), 1)
			connect.AssertEqual(t, count(`SELECT count(*) FROM crypto_payment_address WHERE intent_id = $1 AND allocated_at <> date_trunc('day', allocated_at)`, intentId), 0)
		}
		connect.AssertEqual(t, count(`SELECT count(*) FROM payment_reconciliation_event WHERE evidence = $1 AND event_time <> date_trunc('day', event_time)`, planId.String()), 0)
		balanceCodeId := model.GetCryptoPaymentIntent(ctx, codeId).BalanceCodeId
		connect.AssertEqual(t, balanceCodeId != nil, true)
		connect.AssertEqual(t, count(`SELECT count(*) FROM transfer_balance_code WHERE balance_code_id = $1 AND create_time <> date_trunc('day', create_time)`, *balanceCodeId), 0)
	})
}

// A plan and a data pack of the old Solana Pay endpoints record their
// revenue in whole cents: the plan's price, never the payment's own amount
// with its unique sub-cent suffix, which the unlinked intent and the chain
// keep, so no equality of amounts joins the network's renewal or balance to
// the payment.
func TestSolanaPayRevenueIsWholeCents(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoUnlinkTestRail(t, ctx)
		webhookSession := session.Testing_CreateClientSession(ctx, nil)
		wholeCents := func(nanoCents model.NanoCents) bool { return nanoCents%10_000_000 == 0 }

		planNetworkId, _, planSession := cryptoDbTestNetwork(t, ctx, "solanarevenueplan")
		planReference := solanaSyntheticReference("SolanaRevenuePlanRef")
		plan, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{Reference: planReference, Plan: model.SolanaPlanYearly, ShowsRefundCode: true}, planSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.Error, (*SolanaPaymentIntentError)(nil))
		_, err = HeliusWebhook([]*SolanaTransaction{solanaTestPayment(planReference, "sig-solana-revenue-plan", plan.AmountUsd)}, webhookSession)
		connect.AssertEqual(t, err, nil)
		renewal := cryptoDbRenewals(t, ctx, planNetworkId, model.SubscriptionMarketSolana)
		connect.AssertEqual(t, renewal.count, 1)
		connect.AssertEqual(t, wholeCents(renewal.netRevenue), true)
		connect.AssertEqual(t, renewal.netRevenue != model.UsdToNanoCents(plan.AmountUsd), true)
		connect.AssertEqual(t, model.UsdToNanoCents(plan.AmountUsd)-renewal.netRevenue < 10_000_000, true)

		packNetworkId, _, _ := cryptoDbTestNetwork(t, ctx, "solanarevenuepack")
		packReference := solanaSyntheticReference("SolanaRevenuePackRef")
		pack, err := PayDataSolanaIntent(&PayDataSolanaIntentArgs{ItemId: StripeItemData1Tib, NetworkName: "solanarevenuepack", Reference: packReference, ShowsRefundCode: true}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, pack.Error, (*PayDataCheckoutError)(nil))
		_, err = HeliusWebhook([]*SolanaTransaction{solanaTestMemoPayment(packReference, "sig-solana-revenue-pack", pack.AmountUsd)}, webhookSession)
		connect.AssertEqual(t, err, nil)
		balances := model.GetActiveTransferBalances(ctx, packNetworkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertEqual(t, wholeCents(balances[0].NetRevenue), true)
		connect.AssertEqual(t, balances[0].NetRevenue != model.UsdToNanoCents(pack.AmountUsd), true)
	})
}

// A credit racing the 30-day unlink of an invoice never credited, which read
// the invoice before the unlink forgot its network, credits nothing: its
// one-shot no longer takes an account's invoice without its network, so no
// renewal is written under the invoice's id, which no unlink would rename.
func TestCryptoCreditAfterTheUnlinkOfAnInvoiceNeverCreditedMakesNothing(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// the rail without its address pool refill: cryptoDbCreateIntent
		// stores the invoice with its own pool address (901), which a refilled
		// pool's first free address would take the place of
		cryptoTestResetLimiters()
		cryptoTestStandardRates(t)
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{model.CryptoAssetXmr: newFakeCryptoWallet(model.CryptoAssetXmr)})
		cryptoTestSanctions(t, map[string]bool{}, nil)
		taskSession := session.Testing_CreateClientSession(ctx, nil)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "unlinkrace")
		stale := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, 901)
		receipt := cryptoDbReceipt(t, ctx, stale, "tx-unlink-race", stale.AmountAtomic, 2)

		// 30 days on, the unlink forgets the invoice never credited
		cryptoDbExec(ctx, `UPDATE crypto_payment_intent SET create_time = $2 WHERE intent_id = $1`, stale.IntentId, server.NowUtc().Add(-721*time.Hour))
		result, err := RunCryptoPaymentUnlink(taskSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Unlinked, 1)

		// a credit that read it before
		credited, err := cryptoCreditIntent(clientSession, stale, &cryptoCredit{
			usdNanoCents: stale.PriceUsdNanoCents,
			receipts:     []model.CryptoPaymentReceiptKey{receipt.Key()},
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, false)
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, stale.IntentId).CreditedAt, (*time.Time)(nil))
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(t, ctx, `SELECT count(*) FROM subscription_renewal WHERE transaction_id = $1`, stale.IntentId.String()), 0)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
	})
}

// A per-address coin's invoice, credited and unlinked once final, stays in
// the scanner's warm watch tier through the day after its credit, as a
// credited invoice still linked does, so a second payment whose webhook hint
// was lost is still read: the unlink keeps its credit's time only as its day.
func TestCryptoWatchKeepsAnUnlinkedCreditedInvoice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		networkId, _, _ := cryptoDbTestNetwork(t, ctx, "unlinkwatch")
		intent := cryptoDbCreateIntent(t, ctx, model.CryptoAssetEth, &networkId, model.SolanaPlanYearly, 40, 811)
		cryptoDbExec(ctx, `
			UPDATE crypto_payment_intent
			SET credited_at = date_trunc('day', now() AT TIME ZONE 'UTC'), unlinked_at = date_trunc('day', now() AT TIME ZONE 'UTC'), network_id = NULL
			WHERE intent_id = $1
		`, intent.IntentId)
		now := server.NowUtc()
		found := false
		for _, watched := range model.ListCryptoPaymentWatchedAddressesInConn(nil, ctx, model.CryptoAssetEth, now, now.Add(-24*time.Hour), 100) {
			if watched.IntentId == intent.IntentId {
				found = true
			}
		}
		connect.AssertEqual(t, found, true)
	})
}

// The gift retention leaves the buyer's address of a paid order unlinked from
// its invoice until its buyer's cards email is owed, which the print's post
// owes with its own copy of the address: an order whose payment was held past
// 30 days, then credited and unlinked once final, keeps the address its cards
// are owed to. Once the email is owed, or a week after the payment with none
// in the outbox (removed a week after it was added), the retention blanks it.
func TestGiftRetentionKeepsAPaidOrdersAddressUntilItsCardsAreOwed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		giftPurchaseTestConfig(t)
		now := server.NowUtc()
		// made 35 days ago, paid at paidTime, and unlinked from its invoice
		paidOrder := func(paidTime time.Time) *model.GiftOrder {
			order := giftCryptoTestOrderOf(2, model.GiftDeliveryMe, time.Time{})
			connect.AssertEqual(t, model.CreateGiftOrder(ctx, order), nil)
			cryptoDbExec(
				ctx,
				`UPDATE gift_order SET status = $2, paid_time = $3, crypto_intent_id = NULL, create_time = $4 WHERE gift_order_id = $1`,
				order.GiftOrderId,
				model.GiftOrderStatusPaid,
				paidTime,
				now.Add(-35*24*time.Hour),
			)
			return order
		}
		buyerEmail := func(order *model.GiftOrder) string {
			return model.GetGiftOrder(ctx, order.GiftOrderId).BuyerEmail
		}
		retention := func() {
			_, err := runGiftRetention(ctx, now)
			connect.AssertEqual(t, err, nil)
		}

		late := paidOrder(now)
		gone := paidOrder(now.Add(-8 * 24 * time.Hour))
		// its cards not owed yet: kept; a week on with none owed: blanked
		retention()
		connect.AssertEqual(t, buyerEmail(late), "buyer@synthetic.example")
		connect.AssertEqual(t, buyerEmail(gone), "")

		// owed by the print's post, with its own copy of the address: blanked
		server.Tx(ctx, func(tx server.PgTx) {
			addGiftOrderEmailsInTx(ctx, tx, model.GetGiftOrder(ctx, late.GiftOrderId), now)
		})
		retention()
		connect.AssertEqual(t, buyerEmail(late), "")
		message := model.GetAccountMessageByKey(ctx, giftCardsBuyerTemplateName, giftBuyerEmailKey(late.GiftOrderId))
		connect.AssertNotEqual(t, message, (*model.AccountMessage)(nil))
		connect.AssertEqual(t, message.UserAuth, "buyer@synthetic.example")
	})
}

// A network whose plan, paid in coins by a client that showed the refund
// code, was refunded by that code after its unlink no longer reads as a paid
// supporter for the winback offers: the refund's event names no network, but
// its marker names the renewal it ended, which is the network's.
func TestCryptoRefundByCodeBlocksTheWinbackOffer(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		wallet, taskSession := cryptoUnlinkTestRail(t, ctx)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "unlinkwinback")
		plan, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, Plan: model.SolanaPlanYearly, ShowsRefundCode: true}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.Error, (*CryptoPaymentError)(nil))
		// final at once: credited and unlinked in one scan
		cryptoUnlinkTestPayXmr(t, ctx, wallet, taskSession, plan.IntentId, "tx-unlink-winback", 990)
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, server.RequireParseId(plan.IntentId)).UnlinkedAt != nil, true)
		connect.AssertEqual(t, model.NetworkHasPaidSupporterPeriod(ctx, networkId), true)

		_, err = CryptoOperatorRefundByCode(session.Testing_CreateClientSession(ctx, nil), plan.RefundCode, cryptoRefundTestPayout)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, model.NetworkHasPaidSupporterPeriod(ctx, networkId), false)
	})
}
