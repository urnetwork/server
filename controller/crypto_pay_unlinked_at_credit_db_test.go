package controller

// Database-backed tests that a crypto payment is unlinked from the account it
// paid for at its credit, not 30 days on (owner, 2026-12-10: "Unlink at
// crediting", keeping only a refund hash; model
// crypto_payment_refund_model.go): a plan's invoice and its buyer's email, a
// gift order paid in coins, a plan of the old Solana Pay endpoints, and the
// Solana reconcile leg, which leaves such a credit standing. They use only
// what the rail had before the unlink at the credit, so they run against a
// build without it as well, and fail there. Needs the test database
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

// The count one query returns.
func cryptoUnlinkedAtCreditTestCount(t testing.TB, ctx context.Context, sql string, args ...any) (count int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&count))
	})
	return
}

// The moment its credit commits, a plan's invoice names neither the network it
// paid for nor its buyer's email, and nothing the network holds names the
// invoice; the plan and its Pro stay.
func TestCryptoPlanInvoiceIsUnlinkedAtItsCredit(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		networkId, adminEmail, clientSession := cryptoDbTestNetwork(t, ctx, "cryptounlinkedatcredit")

		plan := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, 451)
		cryptoDbExec(ctx, `UPDATE crypto_payment_intent SET email = $2 WHERE intent_id = $1`, plan.IntentId, adminEmail)
		plan = model.GetCryptoPaymentIntent(ctx, plan.IntentId)
		receipt := cryptoDbReceipt(t, ctx, plan, "tx-unlinked-at-credit", plan.AmountAtomic, 2)
		credited, err := cryptoCreditIntent(clientSession, plan, &cryptoCredit{
			usdNanoCents: plan.PriceUsdNanoCents,
			receipts:     []model.CryptoPaymentReceiptKey{receipt.Key()},
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)

		// what it bought stays
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		renewal := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketMonero)
		connect.AssertEqual(t, renewal.count, 1)
		connect.AssertEqual(t, renewal.netRevenue, plan.PriceUsdNanoCents)

		// the invoice names no account, at once
		after := model.GetCryptoPaymentIntent(ctx, plan.IntentId)
		connect.AssertEqual(t, after.CreditedAt != nil, true)
		connect.AssertEqual(t, after.CreditedUsdNanoCents != nil && *after.CreditedUsdNanoCents == plan.PriceUsdNanoCents, true)
		connect.AssertEqual(t, after.UnlinkedAt != nil, true)
		connect.AssertEqual(t, after.NetworkId, (*server.Id)(nil))
		connect.AssertEqual(t, after.Email, "")
		connect.AssertEqual(t, after.BalanceId, (*server.Id)(nil))
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(
			t, ctx,
			`SELECT count(*) FROM crypto_payment_intent WHERE network_id = $1 OR email = $2`,
			networkId, adminEmail,
		), 0)
		// and nothing the network holds names the invoice
		connect.AssertEqual(t, renewal.transactionId != plan.IntentId.String(), true)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(
			t, ctx,
			`SELECT count(*) FROM subscription_renewal WHERE transaction_id = $1`,
			plan.IntentId.String(),
		), 0)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(
			t, ctx,
			`SELECT count(*) FROM transfer_balance WHERE network_id = $1 AND purchase_token LIKE '%' || $2 || '%'`,
			networkId, plan.IntentId.String(),
		), 0)
		// the receipt keeps its amount and its state, and its time only as the
		// day
		receipts := model.GetCryptoPaymentReceiptsForIntent(ctx, plan.IntentId)
		connect.AssertEqual(t, len(receipts), 1)
		connect.AssertEqual(t, receipts[0].State, model.CryptoReceiptStateCredited)
		connect.AssertEqual(t, receipts[0].AmountAtomic, plan.AmountAtomic)
		connect.AssertEqual(t, receipts[0].FirstSeenAt.Equal(receipts[0].FirstSeenAt.Truncate(24*time.Hour)), true)
	})
}

// A gift order paid in coins forgets its invoice at the invoice's credit: the
// order no longer names it and no code carries the invoice's id, while the
// order keeps its codes.
func TestGiftCryptoOrderIsUnlinkedAtItsCredit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		giftPurchaseTestConfig(t)
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		taskSession := session.Testing_CreateClientSession(ctx, nil)

		paid := giftCryptoTestPaidOrder(t, ctx, taskSession, 2, 951, "tx-gift-unlinked-at-credit", 2)
		connect.AssertEqual(t, paid.intent.CreditedAt != nil, true)
		connect.AssertEqual(t, paid.intent.UnlinkedAt != nil, true)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(
			t, ctx,
			`SELECT count(*) FROM gift_order WHERE crypto_intent_id = $1`,
			paid.intent.IntentId,
		), 0)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(
			t, ctx,
			`SELECT count(*) FROM transfer_balance_code WHERE purchase_event_id LIKE $1 || '%'`,
			model.CryptoPaymentPurchaseEventId(paid.intent.IntentId),
		), 0)
		connect.AssertEqual(t, len(model.GetGiftOrderCodes(ctx, paid.order.GiftOrderId)), 2)
	})
}

// A plan of the old Solana Pay endpoints is unlinked at its Helius credit: its
// intent no longer names the network, and the renewal no longer carries the
// payment's reference; the plan and its Pro stay.
func TestSolanaPayPlanIsUnlinkedAtItsCredit(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		newSolanaReconcileTestEnv(t)

		networkId, _, userSession := cryptoDbTestNetwork(t, ctx, "solanaunlinkedatcredit")
		reference := "solana-unlinked-at-credit-ref"
		connect.AssertEqual(t, model.CreateSolanaPaymentIntent(reference, 5.0, model.SolanaPlanMonthly, userSession), nil)
		webhook, err := HeliusWebhook(
			[]*SolanaTransaction{solanaTestPayment(reference, "sig-solana-unlinked-at-credit", 5.0)},
			session.Testing_CreateClientSession(ctx, nil),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")

		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		renewal := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketSolana)
		connect.AssertEqual(t, renewal.count, 1)
		connect.AssertEqual(t, renewal.transactionId != reference, true)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(
			t, ctx,
			`SELECT count(*) FROM solana_payment_intent WHERE payment_reference = $1 AND network_id IS NOT NULL`,
			reference,
		), 0)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(
			t, ctx,
			`SELECT count(*) FROM solana_payment_intent WHERE network_id = $1`,
			networkId,
		), 0)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(
			t, ctx,
			`SELECT count(*) FROM subscription_renewal WHERE transaction_id = $1`,
			reference,
		), 0)
	})
}

// A Solana Pay plan unlinked at its credit is not re-verified by the Solana
// reconcile leg, which finds a payment's renewal only through the link: past
// the finality grace, with its signature unknown to the chain, its credit
// stands, as every unlinked credit does. Nothing is examined or ended.
func TestPaymentReconcileSolanaLeavesAnUnlinkedCreditStanding(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		newSolanaReconcileTestEnv(t)

		networkId, _, userSession := cryptoDbTestNetwork(t, ctx, "reconcilesolanaunlinked")
		reference := "reconcile-solana-unlinked-ref"
		connect.AssertEqual(t, model.CreateSolanaPaymentIntent(reference, 5.0, model.SolanaPlanMonthly, userSession), nil)
		webhook, err := HeliusWebhook(
			[]*SolanaTransaction{solanaTestPayment(reference, "sig-reconcile-solana-unlinked", 5.0)},
			session.Testing_CreateClientSession(ctx, nil),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
		// past the finality grace, where a linked credit is re-verified
		cryptoDbExec(
			ctx,
			`UPDATE subscription_renewal SET start_time = start_time - interval '2 hours' WHERE network_id = $1 AND market = $2`,
			networkId,
			model.SubscriptionMarketSolana,
		)
		cryptoDbExec(
			ctx,
			`UPDATE transfer_balance SET start_time = start_time - interval '2 hours' WHERE network_id = $1 AND pro`,
			networkId,
		)

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketSolana}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 0)
		connect.AssertEqual(t, result.StoreResults[model.SubscriptionMarketSolana].Examined, 0)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketSolana, model.PaymentReconcileActionEnded), 0)
	})
}
