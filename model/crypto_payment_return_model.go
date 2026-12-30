package model

// Crypto returns (owner decision 3, 2026-12-10: "Add them"): what the operator
// tools record once the owner has sent coins back by hand. Nothing here sends
// coins, and nothing here starts or offers a return: crypto returns wait for
// the customer's own request and are the owner's (owner, 2026-11-11).
//
// Two kinds of return:
//   - a refund of a purchase: a crypto invoice (bringyourctl crypto refund
//     --intent) or a payment of the old Solana Pay endpoints (POST
//     /solana/payment-intent, POST /pay/data/solana-intent; crypto refund
//     --reference). It ends what the payment bought that still runs, and marks
//     each renewal window and data balance it covers, running or over, with a
//     refunded_renewal or refunded_balance event, so the revenue and the
//     data-pack fulfilment stop counting them;
//   - a return of a payment that bought nothing (bringyourctl crypto return): a
//     held receipt moves to returned, an unfulfilled USDC record to the
//     returned reason, with a returned event. Neither counts as uncredited nor
//     alerts again.
//
// The unlink pointer. The unlinks (once final with the refund code shown, or
// 30 days on; crypto_payment_refund_model.go) give what a
// payment bought a new id in place of the payment's own: a plan's renewal a new
// transaction id, a data code a new purchase event, a gift order's codes a new
// purchase event base, a data pack's balance a purchase token. That id is an
// HMAC under the server's pepper (password.yml) of the payment's refund secret,
// which only its buyer's refund code carries once it is credited
// (cryptoRefundPointer), or, for a payment with no refund code (its client
// did not show one, or it was made before them), of the payment's id (cryptoUnlinkPointer, below), so a refund finds exactly what
// that payment bought, and nobody who reads only the database can tie it to
// the payment. Payments unlinked before the pointer have random ids, which
// nothing can find again: their refund ends nothing and says so.
//
// A refund names both the payment and what it bought (the payment's event, the
// windows' and balances' markers), so it ties an unlinked payment to its
// network again. That is the customer's own request about that payment, and
// the owner's record of the return names both anyway.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
)

// A receipt the owner returned by hand (bringyourctl crypto return): it was
// held for review (any reason but orphaned) or ignored, and its coins went
// back. It never counts toward a payment, and neither the uncredited gauge
// nor any alert counts it. The scanner keeps it: a receipt it sees again only
// moves between seen, confirmed and orphaned (UpsertCryptoPaymentReceiptInTx).
const CryptoReceiptStateReturned = "returned"

// The reason of an unfulfilled USDC payment the owner returned by hand
// (bringyourctl crypto return). The row stays, so a webhook redelivery or a
// reconcile leg never records the payment again (they insert ON CONFLICT DO
// NOTHING), and no leg credits it (they read no_intent and underpaid only).
// Neither the uncredited gauge nor any alert counts it. Its reason before is in
// its returned event. A transfer that is not a customer's payment
// (bringyourctl crypto not-a-payment) is closed with it too; its not_a_payment
// event tells the two apart.
const SolanaUnfulfilledReasonReturned = "returned"

// The events of the returns, in payment_reconciliation_event.
const (
	// The owner returned a payment that bought nothing: a held receipt, or an
	// unfulfilled USDC payment. Evidence is its transaction (the receipt's, or
	// the USDC signature); details carry the outgoing transaction, the
	// destination, the amount and why it was held. Not a refund: it granted
	// nothing.
	PaymentReconcileActionReturned = "returned"
	// An operator closed an unfulfilled USDC transfer as not a customer's
	// payment. Evidence is its signature. No customer's coins went back.
	PaymentReconcileActionNotAPayment = "not_a_payment"
	// A renewal window a crypto refund covers, ended by it or over already.
	// Store is the window's market and evidence its transaction id as the
	// window holds it; the unlinks carry it to the window's new id. The
	// revenue counts nothing for the window.
	PaymentReconcileActionRefundedRenewal = "refunded_renewal"
	// A data balance a crypto refund covers (a data pack's, a redeemed data
	// code's), ended by it or over already. Store is the payment's market and
	// evidence the balance id. The data-pack fulfilment counts nothing for it.
	PaymentReconcileActionRefundedBalance = "refunded_balance"
)

// The leg the refund and return events record (details "leg").
const (
	PaymentReconcileLegOperatorRefund = "operator_refund"
	PaymentReconcileLegOperatorReturn = "operator_return"
	// bringyourctl crypto not-a-payment
	PaymentReconcileLegOperatorNotAPayment = "operator_not_a_payment"
)

// ----- the unlink pointer -----

// The purposes of the unlink pointers: one per thing a payment bought, so no
// two pointers of one payment are equal.
const (
	cryptoUnlinkPointerRenewal = "crypto-renewal"
	cryptoUnlinkPointerBalance = "crypto-balance"
	cryptoUnlinkPointerCode    = "crypto-code"
	cryptoUnlinkPointerGift    = "crypto-gift"
	solanaUnlinkPointerRenewal = "solana-renewal"
	solanaUnlinkPointerBalance = "solana-balance"
)

// The prefix of the unlinked purchase events and purchase tokens of the crypto
// invoices (a data code's, a gift order's base, a data pack's balance).
const cryptoUnlinkedPurchasePrefix = "crypto/unlinked/"

// The purchase token of a data pack bought through POST
// /pay/data/solana-intent: this prefix and the payment's reference. Once
// unlinked, the prefix and an unlink pointer.
const (
	solanaDataPackPurchasePrefix         = "solana_data_pack/"
	solanaDataPackUnlinkedPurchasePrefix = "solana_data_pack/unlinked/"
)

// The id the unlinks write in place of a payment's own on one thing it bought,
// for a payment with no refund code: HMAC-SHA256 of the purpose and the
// payment's id under the server's pepper, truncated to an id. Deterministic,
// so a refund computes it again; keyed, so the database alone does not. A
// payment with a refund secret uses cryptoRefundPointer instead, which the
// server cannot compute again.
func cryptoUnlinkPointer(purpose string, paymentId string) server.Id {
	mac := hmac.New(sha256.New, passwordPepper())
	for _, part := range []string{"urnetwork/crypto-unlink-pointer/v1", purpose, paymentId} {
		_, err := mac.Write([]byte(part))
		server.Raise(err)
		_, err = mac.Write([]byte{0})
		server.Raise(err)
	}
	var pointer server.Id
	copy(pointer[:], mac.Sum(nil))
	return pointer
}

// The transaction id the unlink gives the plan renewal of a crypto invoice made
// before refund codes, for every coin: its pointer, with the SOL prefix for a
// SOL year (a SOL year shares the solana market with USDC,
// CryptoRenewalAsset). CryptoUnlinkKeys has every pointer of either kind.
func CryptoPaymentUnlinkedRenewalTransactionId(asset string, intentId server.Id) string {
	transactionId := cryptoUnlinkPointer(cryptoUnlinkPointerRenewal, intentId.String()).String()
	if asset == CryptoAssetSol {
		return CryptoUnlinkedSolTransactionPrefix + transactionId
	}
	return transactionId
}

// The purchase event the unlink gives the data code of a crypto invoice made
// before refund codes.
func CryptoPaymentUnlinkedPurchaseEventId(intentId server.Id) string {
	return cryptoUnlinkedPurchasePrefix + cryptoUnlinkPointer(cryptoUnlinkPointerCode, intentId.String()).String()
}

// The purchase event base the unlink gives the codes of the gift order a
// crypto invoice with no refund code paid (unlinkGiftOrderPaymentInTx),
// which the order takes as its own.
func CryptoPaymentUnlinkedGiftPurchaseEventBase(intentId server.Id) string {
	return cryptoUnlinkedPurchasePrefix + cryptoUnlinkPointer(cryptoUnlinkPointerGift, intentId.String()).String()
}

// The purchase token the unlink gives the data balance a crypto invoice made
// before refund codes delivered to a network.
func CryptoPaymentUnlinkedBalancePurchaseToken(intentId server.Id) string {
	return cryptoUnlinkedPurchasePrefix + cryptoUnlinkPointer(cryptoUnlinkPointerBalance, intentId.String()).String()
}

// The transaction id the unlink gives the renewal of a plan bought through
// POST /solana/payment-intent before refund codes, by its reference.
func SolanaPaymentUnlinkedRenewalTransactionId(reference string) string {
	return cryptoUnlinkPointer(solanaUnlinkPointerRenewal, reference).String()
}

// The purchase token of the balance of a data pack bought through POST
// /pay/data/solana-intent, by its reference: the credit writes it (controller
// solanaCreditDataPackInTx), so a refund finds exactly that balance. The x402
// data grants' tokens are their settle transactions and the Play tokens are
// Google's, so none is this.
func SolanaDataPackPurchaseToken(reference string) string {
	return solanaDataPackPurchasePrefix + reference
}

// The purchase token the 30-day unlink gives the balance of a data pack bought
// through POST /pay/data/solana-intent.
func SolanaDataPackUnlinkedPurchaseToken(reference string) string {
	return solanaDataPackUnlinkedPurchasePrefix + cryptoUnlinkPointer(solanaUnlinkPointerBalance, reference).String()
}

// The refund markers follow a renewal the unlink gives a new transaction id:
// the window stays refunded under its new id. In the unlink's transaction.
func carryRefundedRenewalMarkersInTx(
	tx server.PgTx,
	ctx context.Context,
	market string,
	transactionIds []string,
	unlinkedTransactionId string,
) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE payment_reconciliation_event
			SET evidence = $3
			WHERE store = $1
			  AND action = $4
			  AND evidence = ANY($2)
		`,
		market,
		transactionIds,
		unlinkedTransactionId,
		PaymentReconcileActionRefundedRenewal,
	))
}

// ----- what a payment bought, for a refund -----

// One supporter renewal row a refund covers.
type CryptoRefundRenewal struct {
	Market        string
	TransactionId string
	NetworkId     server.Id
	StartTime     time.Time
	EndTime       time.Time
	PaidEndTime   *time.Time
	NetRevenue    NanoCents
}

// The supporter renewals of the market with one of the transaction ids, on any
// network, oldest first. None for no ids.
func GetCryptoRefundRenewalsInTx(
	tx server.PgTx,
	ctx context.Context,
	market string,
	transactionIds []string,
) []*CryptoRefundRenewal {
	renewals := []*CryptoRefundRenewal{}
	if len(transactionIds) == 0 {
		return renewals
	}
	result, err := tx.Query(
		ctx,
		`
			SELECT network_id, start_time, end_time, paid_end_time, net_revenue_nano_cents, transaction_id
			FROM subscription_renewal
			WHERE subscription_type = $1
			  AND market = $2
			  AND transaction_id = ANY($3)
			ORDER BY start_time, end_time, network_id
		`,
		SubscriptionTypeSupporter,
		market,
		transactionIds,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			renewal := &CryptoRefundRenewal{Market: market}
			server.Raise(result.Scan(
				&renewal.NetworkId,
				&renewal.StartTime,
				&renewal.EndTime,
				&renewal.PaidEndTime,
				&renewal.NetRevenue,
				&renewal.TransactionId,
			))
			renewals = append(renewals, renewal)
		}
	})
	return renewals
}

// The transaction ids of the market a goodwill marker keeps running at now
// (payment_goodwill_model.go): the end paths do not end their windows, so a
// refund leaves them running.
func CryptoRefundGoodwillKeptInTx(
	tx server.PgTx,
	ctx context.Context,
	market string,
	transactionIds []string,
	now time.Time,
) map[string]bool {
	if len(transactionIds) == 0 {
		return map[string]bool{}
	}
	return paymentGoodwillKeptTransactionIdsInTx(tx, ctx, market, nil, transactionIds, now)
}

// One transfer balance a refund covers.
type CryptoRefundBalance struct {
	BalanceId  server.Id
	NetworkId  server.Id
	StartTime  time.Time
	EndTime    time.Time
	ByteCount  ByteCount
	NetRevenue NanoCents
	Pro        bool
}

const cryptoRefundBalanceColumns = `
	balance_id,
	network_id,
	start_time,
	end_time,
	start_balance_byte_count,
	net_revenue_nano_cents,
	pro
`

func scanCryptoRefundBalance(result pgx.Rows) *CryptoRefundBalance {
	balance := &CryptoRefundBalance{}
	server.Raise(result.Scan(
		&balance.BalanceId,
		&balance.NetworkId,
		&balance.StartTime,
		&balance.EndTime,
		&balance.ByteCount,
		&balance.NetRevenue,
		&balance.Pro,
	))
	return balance
}

// One balance, nil when there is none.
func GetCryptoRefundBalanceInTx(tx server.PgTx, ctx context.Context, balanceId server.Id) (balance *CryptoRefundBalance) {
	result, err := tx.Query(
		ctx,
		`SELECT `+cryptoRefundBalanceColumns+` FROM transfer_balance WHERE balance_id = $1`,
		balanceId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			balance = scanCryptoRefundBalance(result)
		}
	})
	return
}

// The balances that carry the purchase token, oldest first. None for "".
func GetCryptoRefundBalancesByPurchaseTokenInTx(tx server.PgTx, ctx context.Context, purchaseToken string) []*CryptoRefundBalance {
	balances := []*CryptoRefundBalance{}
	if purchaseToken == "" {
		return balances
	}
	result, err := tx.Query(
		ctx,
		`
			SELECT `+cryptoRefundBalanceColumns+`
			FROM transfer_balance
			WHERE purchase_token = $1
			ORDER BY start_time, balance_id
		`,
		purchaseToken,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			balances = append(balances, scanCryptoRefundBalance(result))
		}
	})
	return balances
}

// One balance code a refund covers.
type CryptoRefundCode struct {
	BalanceCodeId   server.Id
	PurchaseEventId string
	ByteCount       ByteCount
	// the balance its redemption made; nil while unredeemed
	RedeemBalanceId *server.Id
	// voided (by a refund, a dispute, or a payment that left the chain)
	Cancelled bool
}

// The balance codes of a purchase event: the
// event itself, and its lines (<event>/<n>), as
// ClawbackBalanceCodesForPurchaseEventInTx scopes them. None for "".
func GetCryptoRefundCodesInTx(tx server.PgTx, ctx context.Context, purchaseEventId string) []*CryptoRefundCode {
	codes := []*CryptoRefundCode{}
	if purchaseEventId == "" {
		return codes
	}
	result, err := tx.Query(
		ctx,
		`
			SELECT balance_code_id, purchase_event_id, balance_byte_count, redeem_balance_id, cancel_time IS NOT NULL
			FROM transfer_balance_code
			WHERE purchase_event_id = $1 OR starts_with(purchase_event_id, $1 || '/')
			ORDER BY balance_code_id
		`,
		purchaseEventId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			code := &CryptoRefundCode{}
			server.Raise(result.Scan(
				&code.BalanceCodeId,
				&code.PurchaseEventId,
				&code.ByteCount,
				&code.RedeemBalanceId,
				&code.Cancelled,
			))
			codes = append(codes, code)
		}
	})
	return codes
}

// The gift order a crypto invoice paid, nil for any other invoice and once the
// unlink passed it.
func GetCryptoGiftOrderIdInTx(tx server.PgTx, ctx context.Context, intentId server.Id) *server.Id {
	return cryptoGiftOrderIdInTx(tx, ctx, intentId)
}

// The gift order whose codes have the purchase event base: past the unlink, the
// one its unlink pointer names. nil when none has it.
func GetGiftOrderIdByPurchaseEventBaseInTx(tx server.PgTx, ctx context.Context, purchaseEventBase string) (giftOrderId *server.Id) {
	result, err := tx.Query(
		ctx,
		`SELECT gift_order_id FROM gift_order WHERE purchase_event_base = $1`,
		purchaseEventBase,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var id server.Id
			server.Raise(result.Scan(&id))
			giftOrderId = &id
		}
	})
	return
}

// What RefundCryptoGiftOrderInTx would do to the order now, without a lock and
// without writing: the codes it would void (Refunded), the redeemed and the
// void ones. nil when there is no such order. A dry run reads it; the commit's
// refund decides again under the order's lock.
func PreviewCryptoGiftOrderRefundInTx(tx server.PgTx, ctx context.Context, giftOrderId server.Id) *GiftCryptoRefund {
	var order *giftRefundOrder
	result, err := tx.Query(
		ctx,
		`
			SELECT status, quantity, unit_price_cents, delivery, purchase_event_base, rail
			FROM gift_order
			WHERE gift_order_id = $1
		`,
		giftOrderId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			order = &giftRefundOrder{giftOrderId: giftOrderId}
			server.Raise(result.Scan(
				&order.status,
				&order.quantity,
				&order.unitPriceCents,
				&order.delivery,
				&order.purchaseEventBase,
				&order.rail,
			))
		}
	})
	if order == nil {
		return nil
	}
	refund := &GiftCryptoRefund{Quantity: order.quantity}
	if order.finalSale() {
		refund.FinalSale = true
		return refund
	}
	for _, code := range giftRefundCodesInTx(tx, ctx, order) {
		switch {
		case code.redeemed:
			refund.Redeemed += 1
		case code.voided:
			refund.AlreadyVoid += 1
		default:
			refund.Refunded += 1
		}
	}
	return refund
}

// The invoice linked to a Solana Pay intent, in the caller's transaction; nil
// for an intent of the old endpoints.
func GetCryptoPaymentIntentBySolanaReferenceInTx(tx server.PgTx, ctx context.Context, reference string) (intent *CryptoPaymentIntent) {
	if reference == "" {
		return nil
	}
	result, err := tx.Query(
		ctx,
		`SELECT `+cryptoPaymentIntentColumns+` FROM crypto_payment_intent WHERE solana_reference = $1`,
		reference,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			intent = scanCryptoPaymentIntent(result)
		}
	})
	return
}

// Whether an operator refund of the old endpoints' payment with the reference
// is recorded: its refunded event (store solana, evidence the reference). That
// event is the payment's refund one-shot, under the Solana Pay intent's row
// lock (LockSolanaPaymentIntentInTx).
func SolanaPaymentRefundedInTx(tx server.PgTx, ctx context.Context, reference string) (refunded bool) {
	result, err := tx.Query(
		ctx,
		`
			SELECT 1
			FROM payment_reconciliation_event
			WHERE store = $1
			  AND action = $2
			  AND evidence = $3
			  AND NOT dry_run
			LIMIT 1
		`,
		SubscriptionMarketSolana,
		PaymentReconcileActionRefunded,
		reference,
	)
	server.WithPgResult(result, err, func() {
		refunded = result.Next()
	})
	return
}

// ----- the refund's writes -----

// Takes the invoice's row lock for the rest of the
// caller's transaction. false when there is no such invoice.
func LockCryptoPaymentIntentInTx(tx server.PgTx, ctx context.Context, intentId server.Id) (found bool) {
	result, err := tx.Query(
		ctx,
		`SELECT 1 FROM crypto_payment_intent WHERE intent_id = $1 FOR UPDATE`,
		intentId,
	)
	server.WithPgResult(result, err, func() {
		found = result.Next()
	})
	return
}

// Takes the Solana Pay intent's row lock for the
// rest of the caller's transaction. false when there is no such intent.
func LockSolanaPaymentIntentInTx(tx server.PgTx, ctx context.Context, reference string) (found bool) {
	result, err := tx.Query(
		ctx,
		`SELECT 1 FROM solana_payment_intent WHERE payment_reference = $1 FOR UPDATE`,
		reference,
	)
	server.WithPgResult(result, err, func() {
		found = result.Next()
	})
	return
}

// The balance a refund ends is owned by another writer: the caller's
// transaction aborts, to retry whole.
var errCryptoRefundBalanceBusy = errors.New("the balance is busy; nothing was written: run the commit again")

// Ends a balance a refund covers at now, when it
// still runs, under the balance's ownership (as the end paths do). Returns its
// network when it ended it. The caller's transaction must use OptNoRetry.
func EndCryptoRefundBalanceInTx(tx server.PgTx, ctx context.Context, balanceId server.Id, now time.Time) (networkId *server.Id) {
	admitted, err := tryTransferBalanceOwnershipInTx(ctx, tx, []server.Id{balanceId})
	server.Raise(err)
	if !admitted {
		server.Raise(errCryptoRefundBalanceBusy)
	}
	result, err := tx.Query(
		ctx,
		`
			UPDATE transfer_balance
			SET end_time = $2
			WHERE balance_id = $1 AND end_time > $2
			RETURNING network_id
		`,
		balanceId,
		now,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var ended server.Id
			server.Raise(result.Scan(&ended))
			networkId = &ended
		}
	})
	return
}

// Records, in the refund's transaction, a refunded_renewal event for each
// renewal transaction id and a refunded_balance event for each balance the
// refund covers, under the payment's store (its market). They name no network:
// the window and the balance carry it. The Pro days that a Team put after itself for
// such a renewal go with it. Returns the networks where days that ran ended.
func AddCryptoRefundMarkersInTx(
	tx server.PgTx,
	ctx context.Context,
	runId server.Id,
	store string,
	renewalTransactionIds []string,
	balanceIds []server.Id,
	now time.Time,
) (endedNetworkIds []server.Id) {
	for _, transactionId := range renewalTransactionIds {
		server.Raise(AddPaymentReconciliationEventInTx(tx, ctx, &PaymentReconciliationEvent{
			RunId:    runId,
			Store:    store,
			Action:   PaymentReconcileActionRefundedRenewal,
			Evidence: transactionId,
			Details:  map[string]any{"leg": PaymentReconcileLegOperatorRefund},
		}))
	}
	for _, balanceId := range balanceIds {
		server.Raise(AddPaymentReconciliationEventInTx(tx, ctx, &PaymentReconciliationEvent{
			RunId:    runId,
			Store:    store,
			Action:   PaymentReconcileActionRefundedBalance,
			Evidence: balanceId.String(),
			Details:  map[string]any{"leg": PaymentReconcileLegOperatorRefund},
		}))
	}
	for _, renewal := range GetCryptoRefundRenewalsInTx(tx, ctx, store, renewalTransactionIds) {
		if !slices.Contains(endedNetworkIds, renewal.NetworkId) && settleTeamProDaysInTx(tx, ctx, renewal.NetworkId, now) {
			endedNetworkIds = append(endedNetworkIds, renewal.NetworkId)
		}
	}
	return
}

// ----- returns of payments that bought nothing -----

// One receipt by its key, in the caller's transaction, with its row lock when
// lock (a commit); nil when there is none.
func GetCryptoPaymentReceiptInTx(
	tx server.PgTx,
	ctx context.Context,
	key CryptoPaymentReceiptKey,
	lock bool,
) (receipt *CryptoPaymentReceipt) {
	lockSql := ""
	if lock {
		lockSql = "FOR UPDATE"
	}
	result, err := tx.Query(
		ctx,
		`
			SELECT `+cryptoPaymentReceiptColumns+`
			FROM crypto_payment_receipt
			WHERE asset = $1 AND tx_id = $2 AND output_key = $3
			`+lockSql,
		key.Asset,
		key.TxId,
		key.OutputKey,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			receipt = scanCryptoPaymentReceipt(result)
		}
	})
	return
}

// Moves a receipt from the state the return was planned on to returned. Its
// review reason stays: why it was held. false when it is no longer in that
// state.
func MarkCryptoPaymentReceiptReturnedInTx(
	tx server.PgTx,
	ctx context.Context,
	key CryptoPaymentReceiptKey,
	fromState string,
	now time.Time,
) bool {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE crypto_payment_receipt
			SET state = $5, update_time = $6
			WHERE asset = $1 AND tx_id = $2 AND output_key = $3 AND state = $4
		`,
		key.Asset,
		key.TxId,
		key.OutputKey,
		fromState,
		CryptoReceiptStateReturned,
		now,
	))
	return tag.RowsAffected() == 1
}

// Takes the recorded payment's row lock for the rest of the caller's
// transaction. false when there is no such record.
func LockUnfulfilledSolanaPaymentInTx(tx server.PgTx, ctx context.Context, txSignature string) (found bool) {
	result, err := tx.Query(
		ctx,
		`SELECT 1 FROM solana_unfulfilled_payment WHERE tx_signature = $1 FOR UPDATE`,
		txSignature,
	)
	server.WithPgResult(result, err, func() {
		found = result.Next()
	})
	return
}

// Moves a recorded payment from the reason the return was planned on to
// returned. false when it no longer has
// that reason.
func MarkUnfulfilledSolanaPaymentReturnedInTx(
	tx server.PgTx,
	ctx context.Context,
	txSignature string,
	fromReason string,
) bool {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE solana_unfulfilled_payment
			SET reason = $3
			WHERE tx_signature = $1 AND reason = $2
		`,
		txSignature,
		fromReason,
		SolanaUnfulfilledReasonReturned,
	))
	return tag.RowsAffected() == 1
}
