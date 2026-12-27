package controller

// Database-backed tests of what a client's choice to show the refund code
// does to a crypto payment (owner decision 30, 2026-12-11: unlink as clients
// update; decision 31: once final; model crypto_payment_refund_model.go). A
// payment made with shows_refund_code gets a refund code and is unlinked from
// the account it paid for once it is credited and final: a plan's invoice and
// a gift order paid in coins deep enough to be final in the scan that credits
// them, and a plan of the old Solana Pay endpoints a minute after its credit;
// until then the Solana reconcile leg ends a credit that left the chain, and
// after it leaves the credit standing. A payment made without stays linked as
// before refund codes, is refunded by its id or reference, and is unlinked 30
// days after its credit.
//
// They make their payments through the api with arguments read from JSON,
// and use only what the rail had before refund codes, so they run against a
// build without them as well (the before-runs): there the flag is an unknown
// field, which the server drops, so the tests of a payment made with it fail,
// and the tests of a payment made without it pass, as they do here. Needs the
// test database (server.DefaultTestEnv).

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The count one query returns.
func cryptoUnlinkedAtCreditTestCount(t testing.TB, ctx context.Context, sql string, args ...any) (count int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&count))
	})
	return
}

// The arguments of a call as its JSON body reads, decoded as the api decodes
// it: a build that does not know a field drops it.
func cryptoUnlinkedAtCreditTestArgs[T any](t testing.TB, body string) *T {
	t.Helper()
	var args T
	connect.AssertEqual(t, json.Unmarshal([]byte(body), &args), nil)
	return &args
}

// One string field of an answer as its JSON reads; "" when it has none.
func cryptoUnlinkedAtCreditTestField(t testing.TB, answer any, name string) string {
	t.Helper()
	encoded, err := json.Marshal(answer)
	connect.AssertEqual(t, err, nil)
	fields := map[string]any{}
	connect.AssertEqual(t, json.Unmarshal(encoded, &fields), nil)
	value, _ := fields[name].(string)
	return value
}

// The rail switched on with a fake Monero wallet whose pool is filled and
// whose scanner is current, so invoices are made through the api.
func cryptoUnlinkedAtCreditTestRail(t testing.TB, ctx context.Context) (*fakeCryptoWallet, *session.ClientSession) {
	t.Helper()
	cryptoTestResetLimiters()
	giftPurchaseTestConfig(t)
	cryptoTestStandardRates(t)
	cryptoTestSanctions(t, map[string]bool{}, nil)
	wallet := newFakeCryptoWallet(model.CryptoAssetXmr)
	cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{model.CryptoAssetXmr: wallet})
	taskSession := session.Testing_CreateClientSession(ctx, nil)
	_, err := RunCryptoAddressRefill(taskSession, model.CryptoAssetXmr)
	connect.AssertEqual(t, err, nil)
	_, err = RunCryptoPaymentScan(taskSession, model.CryptoAssetXmr)
	connect.AssertEqual(t, err, nil)
	resetCryptoAvailability()
	return wallet, taskSession
}

// Pays an open xmr invoice in full in a block, and the scanner credits it.
func cryptoUnlinkedAtCreditTestPay(t testing.TB, ctx context.Context, wallet *fakeCryptoWallet, taskSession *session.ClientSession, intentId server.Id, txId string, height uint64) {
	t.Helper()
	intent := model.GetCryptoPaymentIntent(ctx, intentId)
	wallet.pay(txId, uint64(*intent.AddressIndex), uint64(intent.AmountAtomic))
	wallet.mine(txId, height)
	_, err := RunCryptoPaymentScan(taskSession, model.CryptoAssetXmr)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intentId).CreditedAt != nil, true)
}

// The Solana Pay endpoints with the reconcile's fakes, and sanctions screening
// that finds no one.
func cryptoUnlinkedAtCreditTestSolana(t testing.TB) {
	t.Helper()
	newSolanaReconcileTestEnv(t)
	cryptoTestResetLimiters()
	cryptoTestSanctions(t, map[string]bool{}, nil)
}

// A plan's invoice made by a client that shows its refund code answers that
// code, and paid deep enough to be final in the scan that credits it, it then
// names neither the network it paid for nor its buyer, and nothing the
// network holds names the invoice; the plan and its Pro stay. Fails before
// refund codes: the flag is dropped, and the invoice stays linked.
func TestCryptoInvoiceShowingItsRefundCodeIsUnlinkedOnceFinal(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		wallet, taskSession := cryptoUnlinkedAtCreditTestRail(t, ctx)
		networkId, adminEmail, clientSession := cryptoDbTestNetwork(t, ctx, "cryptoshowscode")

		plan, err := CreateCryptoPaymentIntent(
			cryptoUnlinkedAtCreditTestArgs[CreateCryptoPaymentIntentArgs](t, `{"asset": "xmr", "plan": "yearly", "shows_refund_code": true}`),
			clientSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.Error == nil, true)
		connect.AssertEqual(t, strings.HasPrefix(cryptoUnlinkedAtCreditTestField(t, plan, "refund_code"), "REFUND-"), true)
		intentId := server.RequireParseId(plan.IntentId)
		cryptoUnlinkedAtCreditTestPay(t, ctx, wallet, taskSession, intentId, "tx-shows-code", 991)

		// what it bought stays
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		renewal := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketMonero)
		connect.AssertEqual(t, renewal.count, 1)

		// the invoice names no account, at once
		after := model.GetCryptoPaymentIntent(ctx, intentId)
		connect.AssertEqual(t, after.CreditedAt != nil, true)
		connect.AssertEqual(t, after.UnlinkedAt != nil, true)
		connect.AssertEqual(t, after.NetworkId, (*server.Id)(nil))
		connect.AssertEqual(t, after.BalanceId, (*server.Id)(nil))
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(
			t, ctx,
			`SELECT count(*) FROM crypto_payment_intent WHERE network_id = $1 OR email = $2`,
			networkId, adminEmail,
		), 0)
		// and nothing the network holds names the invoice
		connect.AssertEqual(t, renewal.transactionId != intentId.String(), true)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(
			t, ctx,
			`SELECT count(*) FROM subscription_renewal WHERE transaction_id = $1`,
			intentId.String(),
		), 0)
		// the receipt keeps its amount and its state, and its time only as the
		// day
		receipts := model.GetCryptoPaymentReceiptsForIntent(ctx, intentId)
		connect.AssertEqual(t, len(receipts), 1)
		connect.AssertEqual(t, receipts[0].State, model.CryptoReceiptStateCredited)
		connect.AssertEqual(t, receipts[0].AmountAtomic, after.AmountAtomic)
		connect.AssertEqual(t, receipts[0].FirstSeenAt.Equal(receipts[0].FirstSeenAt.Truncate(24*time.Hour)), true)
	})
}

// A plan's invoice made by a client that does not show the refund code
// (older apps; the flag absent or false) has none, and stays linked as before
// refund codes: its credit keeps the network and the renewal keeps the
// invoice's id, an operator refunds it by its id, and the unlink job unlinks
// it only 30 days after its credit, with the old pointer the server derives.
// Passes before refund codes too.
func TestCryptoInvoiceWithoutItsRefundCodeStaysLinkedAsBefore(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		wallet, taskSession := cryptoUnlinkedAtCreditTestRail(t, ctx)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptohidescode")

		plan, err := CreateCryptoPaymentIntent(
			cryptoUnlinkedAtCreditTestArgs[CreateCryptoPaymentIntentArgs](t, `{"asset": "xmr", "plan": "yearly", "shows_refund_code": false}`),
			clientSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.Error == nil, true)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestField(t, plan, "refund_code"), "")
		intentId := server.RequireParseId(plan.IntentId)
		status, err := CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: plan.IntentId, StatusToken: plan.StatusToken}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestField(t, status, "refund_code"), "")
		cryptoUnlinkedAtCreditTestPay(t, ctx, wallet, taskSession, intentId, "tx-hides-code", 992)

		// linked as before: the invoice names its network, and the renewal
		// the invoice
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		after := model.GetCryptoPaymentIntent(ctx, intentId)
		connect.AssertEqual(t, after.UnlinkedAt, (*time.Time)(nil))
		connect.AssertEqual(t, *after.NetworkId, networkId)
		renewal := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketMonero)
		connect.AssertEqual(t, renewal.count, 1)
		connect.AssertEqual(t, renewal.transactionId, intentId.String())

		// an operator refunds it by its id
		refundPlan, err := CryptoOperatorPlanRefund(ctx, CryptoRefundTarget{IntentId: &intentId}, cryptoRefundTestPayout, "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refundPlan.State, CryptoRefundStateRefund)
		connect.AssertEqual(t, len(refundPlan.Renewals), 1)

		// the unlink job leaves it linked for 30 days after its credit
		result, err := RunCryptoPaymentUnlink(taskSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Unlinked, 0)
		connect.AssertEqual(t, *model.GetCryptoPaymentIntent(ctx, intentId).NetworkId, networkId)

		// and then unlinks it, to the old pointer keyed by its id, which the
		// refund by its id still finds
		cryptoDbExec(ctx, `UPDATE crypto_payment_intent SET credited_at = $2 WHERE intent_id = $1`, intentId, server.NowUtc().Add(-721*time.Hour))
		result, err = RunCryptoPaymentUnlink(taskSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Unlinked, 1)
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intentId).NetworkId, (*server.Id)(nil))
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketMonero).transactionId, model.CryptoPaymentUnlinkedRenewalTransactionId(model.CryptoAssetXmr, intentId))
		refundPlan, err = CryptoOperatorPlanRefund(ctx, CryptoRefundTarget{IntentId: &intentId}, cryptoRefundTestPayout, "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refundPlan.State, CryptoRefundStateRefund)
		connect.AssertEqual(t, len(refundPlan.Renewals), 1)
	})
}

// A gift order paid in coins on a page that shows the refund code forgets
// its invoice once the payment is credited and final: the order no longer
// names it and no code carries the invoice's id, while the order keeps its
// codes. Fails before refund codes.
func TestGiftCryptoOrderShowingItsRefundCodeIsUnlinkedOnceFinal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		wallet, taskSession := cryptoUnlinkedAtCreditTestRail(t, ctx)
		pageSession := session.Testing_CreateClientSession(ctx, nil)

		invoice, err := GiftCryptoIntent(
			cryptoUnlinkedAtCreditTestArgs[GiftCryptoIntentArgs](t, `{
				"quantity": 2,
				"delivery": "me",
				"email": "giftshowscode@synthetic.example",
				"language": "en",
				"asset": "xmr",
				"shows_refund_code": true
			}`),
			pageSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, invoice.Error == nil, true)
		connect.AssertEqual(t, strings.HasPrefix(cryptoUnlinkedAtCreditTestField(t, invoice, "refund_code"), "REFUND-"), true)
		giftOrderId := server.RequireParseId(invoice.OrderId)
		intentId := server.RequireParseId(invoice.IntentId)
		cryptoUnlinkedAtCreditTestPay(t, ctx, wallet, taskSession, intentId, "tx-gift-shows-code", 990)

		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intentId).UnlinkedAt != nil, true)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(
			t, ctx,
			`SELECT count(*) FROM gift_order WHERE crypto_intent_id = $1`,
			intentId,
		), 0)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(
			t, ctx,
			`SELECT count(*) FROM transfer_balance_code WHERE purchase_event_id LIKE $1 || '%'`,
			model.CryptoPaymentPurchaseEventId(intentId),
		), 0)
		connect.AssertEqual(t, len(model.GetGiftOrderCodes(ctx, giftOrderId)), 2)
	})
}

// A plan of the old Solana Pay endpoints bought by a client that shows the
// refund code stays linked at its Helius credit until it is final, and then
// the unlink job unlinks it: its intent no longer names the network, and the
// renewal no longer carries the payment's reference; the plan and its Pro
// stay. Fails before refund codes.
func TestSolanaPayPlanShowingItsRefundCodeIsUnlinkedOnceFinal(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		cryptoUnlinkedAtCreditTestSolana(t)

		networkId, _, userSession := cryptoDbTestNetwork(t, ctx, "solanashowscode")
		reference := solanaSyntheticReference("SolanaShowsCodeRef")
		quote, err := CreateSolanaPaymentIntent(
			cryptoUnlinkedAtCreditTestArgs[SolanaPaymentIntentArgs](t, `{"reference": "`+reference+`", "plan": "yearly", "shows_refund_code": true}`),
			userSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, quote.Error, (*SolanaPaymentIntentError)(nil))
		connect.AssertEqual(t, strings.HasPrefix(cryptoUnlinkedAtCreditTestField(t, quote, "refund_code"), "REFUND-"), true)
		webhook, err := HeliusWebhook(
			[]*SolanaTransaction{solanaTestPayment(reference, "sig-solana-shows-code", quote.AmountUsd)},
			session.Testing_CreateClientSession(ctx, nil),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
		taskSession := session.Testing_CreateClientSession(ctx, nil)

		// credited and not final yet: linked, and the unlink job leaves it
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		_, err = RunCryptoPaymentUnlink(taskSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, reference).NetworkId, networkId)
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketSolana).transactionId, reference)

		// final, minutes after its credit: unlinked by the job
		cryptoDbExec(ctx, `UPDATE subscription_renewal SET start_time = start_time - interval '3 minutes' WHERE network_id = $1 AND market = $2`, networkId, model.SubscriptionMarketSolana)
		_, err = RunCryptoPaymentUnlink(taskSession)
		connect.AssertEqual(t, err, nil)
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
			`SELECT count(*) FROM subscription_renewal WHERE transaction_id = $1`,
			reference,
		), 0)
	})
}

// A plan of the old Solana Pay endpoints bought by a client that does not
// show the refund code stays linked at its Helius credit, as before refund
// codes: the intent names its network, the renewal carries the reference,
// and an operator refunds it by its reference. Passes before refund codes
// too.
func TestSolanaPayPlanWithoutItsRefundCodeStaysLinkedAsBefore(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		cryptoUnlinkedAtCreditTestSolana(t)

		networkId, _, userSession := cryptoDbTestNetwork(t, ctx, "solanahidescode")
		reference := solanaSyntheticReference("SolanaHidesCodeRef")
		quote, err := CreateSolanaPaymentIntent(
			cryptoUnlinkedAtCreditTestArgs[SolanaPaymentIntentArgs](t, `{"reference": "`+reference+`", "plan": "yearly"}`),
			userSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, quote.Error, (*SolanaPaymentIntentError)(nil))
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestField(t, quote, "refund_code"), "")
		webhook, err := HeliusWebhook(
			[]*SolanaTransaction{solanaTestPayment(reference, "sig-solana-hides-code", quote.AmountUsd)},
			session.Testing_CreateClientSession(ctx, nil),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")

		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, reference).NetworkId, networkId)
		renewal := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketSolana)
		connect.AssertEqual(t, renewal.count, 1)
		connect.AssertEqual(t, renewal.transactionId, reference)
		refundPlan, err := CryptoOperatorPlanRefund(ctx, CryptoRefundTarget{SolanaReference: reference}, cryptoRefundTestSolanaPayout, "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refundPlan.State, CryptoRefundStateRefund)
		connect.AssertEqual(t, len(refundPlan.Renewals), 1)
	})
}

// A Solana Pay plan of a client that showed the refund code, past the
// reconcile's finality grace but not yet unlinked by the unlink job, is still
// linked: when its signature is unknown to the chain, the Solana reconcile leg
// ends it, and its network loses Pro, as before refund codes (owner decision
// 31, 2026-12-11). Passes before refund codes too.
func TestPaymentReconcileSolanaEndsAVanishedCreditBeforeItsUnlink(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		cryptoUnlinkedAtCreditTestSolana(t)

		networkId := cryptoUnlinkedAtCreditTestSolanaPlan(t, ctx, "reconcilesolanalinked", solanaSyntheticReference("ReconcileSolanaLinkedRef"), "sig-reconcile-solana-linked")
		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketSolana}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Ended, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketSolana, model.PaymentReconcileActionEnded), 1)
	})
}

// A Solana Pay plan of a client that showed the refund code, final and
// unlinked by the unlink job, is not re-verified by the Solana reconcile leg,
// which finds a payment's renewal only through the link: with its signature
// unknown to the chain, its credit stands, as every unlinked credit does.
// Nothing is examined or ended. Fails before refund codes, where the plan
// stays linked and is ended.
func TestPaymentReconcileSolanaLeavesAFinalUnlinkedCreditStanding(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		cryptoUnlinkedAtCreditTestSolana(t)

		networkId := cryptoUnlinkedAtCreditTestSolanaPlan(t, ctx, "reconcilesolanaunlinked", solanaSyntheticReference("ReconcileSolanaUnlinkedRef"), "sig-reconcile-solana-unlinked")
		_, err := RunCryptoPaymentUnlink(session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, solanaSyntheticReference("ReconcileSolanaUnlinkedRef")).NetworkId, server.Id{})

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketSolana}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 0)
		// a leg that examined nothing records no result for its store
		if storeResult := result.StoreResults[model.SubscriptionMarketSolana]; storeResult != nil {
			connect.AssertEqual(t, storeResult.Examined, 0)
		}
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketSolana, model.PaymentReconcileActionEnded), 0)
	})
}

// A yearly plan of the old Solana Pay endpoints, made by a client that shows
// the refund code and credited by Helius two hours ago, past the reconcile's
// finality grace; its network.
func cryptoUnlinkedAtCreditTestSolanaPlan(t testing.TB, ctx context.Context, name string, reference string, signature string) server.Id {
	t.Helper()
	networkId, _, userSession := cryptoDbTestNetwork(t, ctx, name)
	quote, err := CreateSolanaPaymentIntent(
		cryptoUnlinkedAtCreditTestArgs[SolanaPaymentIntentArgs](t, `{"reference": "`+reference+`", "plan": "yearly", "shows_refund_code": true}`),
		userSession,
	)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, quote.Error, (*SolanaPaymentIntentError)(nil))
	webhook, err := HeliusWebhook(
		[]*SolanaTransaction{solanaTestPayment(reference, signature, quote.AmountUsd)},
		session.Testing_CreateClientSession(ctx, nil),
	)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
	connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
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
	return networkId
}
