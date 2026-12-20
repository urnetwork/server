package controller

// Database-backed tests of the client's choice to show an invoice's refund
// code (shows_refund_code; owner decision 30, 2026-12-11): an invoice keeps
// the choice it was made with, whichever caller hands it out again, reads its
// status or requotes it; a credit that lost to one that unlinked the invoice
// makes nothing; and the unlink moves the email that carries a data code to
// the code's own key. Needs the test database (server.DefaultTestEnv) and
// pro.yml.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// An invoice keeps the choice it was made with. One made without the refund
// code has none, and gets none when a client that shows the code asks for the
// same plan again (the open invoice is handed out again), reads its status or
// requotes it; it stays linked. One made with the code answers it to its
// creator while it is open, by its first answer, its status and its requote,
// and never to a caller it is handed out to again; once it is credited the
// status shows it no more: the invoice keeps only its keyed hash.
func TestCryptoInvoiceKeepsItsRefundCodeChoice(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		wallet, taskSession := cryptoUnlinkTestRail(t, ctx)

		// made without: no code, ever
		_, _, hiddenSession := cryptoDbTestNetwork(t, ctx, "refundchoicehidden")
		hidden, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, Plan: model.SolanaPlanYearly}, hiddenSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, hidden.Error, (*CryptoPaymentError)(nil))
		connect.AssertEqual(t, hidden.RefundCode, "")
		again, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, Plan: model.SolanaPlanYearly, ShowsRefundCode: true}, hiddenSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.IntentId, hidden.IntentId)
		connect.AssertEqual(t, again.RefundCode, "")
		status, err := CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: hidden.IntentId, StatusToken: hidden.StatusToken}, hiddenSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, status.RefundCode, "")
		requoted, err := CryptoPaymentRequote(&CryptoPaymentRequoteArgs{IntentId: hidden.IntentId, StatusToken: hidden.StatusToken, ShowsRefundCode: true}, hiddenSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, requoted.Error, (*CryptoPaymentError)(nil))
		connect.AssertEqual(t, requoted.RefundCode, "")
		hiddenIntent := model.GetCryptoPaymentIntent(ctx, server.RequireParseId(hidden.IntentId))
		connect.AssertEqual(t, hiddenIntent.RefundSecret, []byte(nil))

		// made with: the code to its creator while it is open, and to no
		// caller it is handed out to again
		_, _, shownSession := cryptoDbTestNetwork(t, ctx, "refundchoiceshown")
		shown, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, Plan: model.SolanaPlanYearly, ShowsRefundCode: true}, shownSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, shown.Error, (*CryptoPaymentError)(nil))
		connect.AssertEqual(t, strings.HasPrefix(shown.RefundCode, model.CryptoRefundCodePrefix), true)
		again, err = CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, Plan: model.SolanaPlanYearly}, shownSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.IntentId, shown.IntentId)
		connect.AssertEqual(t, again.RefundCode, "")
		connect.AssertEqual(t, again.Status.RefundCode, "")
		status, err = CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: shown.IntentId, StatusToken: again.StatusToken}, shownSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, status.Status, CryptoPaymentStatusPending)
		connect.AssertEqual(t, status.RefundCode, "")
		status, err = CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: shown.IntentId, StatusToken: shown.StatusToken}, shownSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, status.RefundCode, shown.RefundCode)
		requoted, err = CryptoPaymentRequote(&CryptoPaymentRequoteArgs{IntentId: shown.IntentId, StatusToken: shown.StatusToken}, shownSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, requoted.Error, (*CryptoPaymentError)(nil))
		connect.AssertEqual(t, requoted.RefundCode, shown.RefundCode)

		// credited, and final at once: the status shows it no more, and the
		// invoice, unlinked, keeps its hash
		cryptoUnlinkTestPayXmr(t, ctx, wallet, taskSession, shown.IntentId, "tx-refund-choice-shown", 990)
		status, err = CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: shown.IntentId, StatusToken: shown.StatusToken}, shownSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, status.Status, CryptoPaymentStatusPaid)
		connect.AssertEqual(t, status.RefundCode, "")
		secret, ok := model.ParseCryptoRefundCode(shown.RefundCode)
		connect.AssertEqual(t, ok, true)
		shownIntent := model.GetCryptoPaymentIntent(ctx, server.RequireParseId(shown.IntentId))
		connect.AssertEqual(t, shownIntent.UnlinkedAt != nil, true)
		connect.AssertEqual(t, shownIntent.RefundSecret, []byte(nil))
		connect.AssertEqual(t, shownIntent.RefundHash, model.CryptoRefundHash(secret))

		// and the invoice made without stays linked through its credit
		cryptoUnlinkTestPayXmr(t, ctx, wallet, taskSession, hidden.IntentId, "tx-refund-choice-hidden", 995)
		hiddenIntent = model.GetCryptoPaymentIntent(ctx, hiddenIntent.IntentId)
		connect.AssertEqual(t, hiddenIntent.UnlinkedAt == nil, true)
		connect.AssertEqual(t, hiddenIntent.NetworkId != nil, true)
		connect.AssertEqual(t, hiddenIntent.RefundHash, []byte(nil))
	})
}

// A credit of an account's invoice that lost to one that credited it, reading
// the invoice after its unlink, makes nothing and reports no failure, as its
// one-shot would: the invoice no longer names a network, which an invoice
// never credited would be refused for.
func TestCryptoCreditAfterTheUnlinkMakesNothing(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		wallet, taskSession := cryptoUnlinkTestRail(t, ctx)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "refundchoicelost")
		plan, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, Plan: model.SolanaPlanYearly, ShowsRefundCode: true}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.Error, (*CryptoPaymentError)(nil))
		// deep enough to be final at once (11 confirmations at the wallet's
		// 1000), and inside the scanner's 10-block reorg window behind its
		// cursor, which the rail left at 1000: credited and unlinked in one
		// scan
		cryptoUnlinkTestPayXmr(t, ctx, wallet, taskSession, plan.IntentId, "tx-refund-choice-lost", 990)

		credited := model.GetCryptoPaymentIntent(ctx, server.RequireParseId(plan.IntentId))
		connect.AssertEqual(t, credited.NetworkId, (*server.Id)(nil))
		again, err := cryptoCreditIntent(taskSession, credited, &cryptoCredit{usdNanoCents: credited.PriceUsdNanoCents})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again, false)
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketMonero).count, 1)
	})
}

// The email that carries a data code, owed by a credit of a build before
// refund codes under a key that named the invoice
// ("crypto_code/<invoice>/<code>"), moves to the code's own key when the
// unlink job unlinks the invoice once final, so the outbox no longer names
// the invoice; the email is still owed once.
func TestCryptoUnlinkRekeysTheCodeEmail(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		wallet, taskSession := cryptoUnlinkTestRail(t, ctx)
		pageSession := session.Testing_CreateClientSession(ctx, nil)

		code, err := CreateDataCryptoPaymentIntent(&CreateDataCryptoPaymentIntentArgs{
			Asset:           model.CryptoAssetXmr,
			ItemId:          StripeItemData1Tib,
			Email:           "rekeycode@synthetic.example",
			ShowsRefundCode: true,
		}, pageSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, code.Error, (*CryptoPaymentError)(nil))
		intentId := server.RequireParseId(code.IntentId)

		// credited, not final yet, and its code's email keyed by the invoice
		// as a build before refund codes keyed it
		cryptoUnlinkTestPayXmr(t, ctx, wallet, taskSession, code.IntentId, "tx-refund-choice-code", 997)
		balanceCodeId := *model.GetCryptoPaymentIntent(ctx, intentId).BalanceCodeId
		newKey := model.AccountMessageKey(model.SubscriptionTransferBalanceCodeTemplateName, model.CryptoCodeEmailKey(balanceCodeId))
		oldKey := model.AccountMessageKey(model.SubscriptionTransferBalanceCodeTemplateName, fmt.Sprintf("crypto_code/%s/%s", intentId, balanceCodeId))
		cryptoDbExec(ctx, `UPDATE account_message_outbox SET message_key = $2 WHERE message_key = $1`, newKey, oldKey)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(t, ctx, `SELECT count(*) FROM account_message_outbox WHERE message_key = $1`, oldKey), 1)

		// final, and unlinked by the job
		cryptoDbExec(ctx, `UPDATE crypto_payment_receipt SET final_at = now() WHERE intent_id = $1`, intentId)
		result, err := RunCryptoPaymentUnlink(taskSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Unlinked, 1)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(t, ctx, `SELECT count(*) FROM account_message_outbox WHERE message_key = $1`, oldKey), 0)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(t, ctx, `SELECT count(*) FROM account_message_outbox WHERE message_key = $1`, newKey), 1)
	})
}
