package controller

// Operator tools for the crypto payment rail (mmm/ZCASH-CONTRACT.md
// §3.10, §3.13), behind `bringyourctl crypto`: list and show invoices, credit
// one by hand after review (including one whose credit was taken back when
// its payment seemed to leave the chain), void an open one, and refund one
// once (the entitlement ends and the balance is clawed back like the Stripe
// refund path; the coins are sent by hand from the cold wallet, decision 8:
// crypto_pay_operator_refund.go). A refunded invoice is never credited again,
// and a returned receipt never counts toward a credit
// (crypto_pay_operator_return.go).

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// CryptoOperatorInvoice is an invoice as the operator tools show it.
type CryptoOperatorInvoice struct {
	Intent   *model.CryptoPaymentIntent
	Receipts []*model.CryptoPaymentReceipt
	// the status the buyer sees (§2.5)
	Status       string
	ReviewReason string
}

// CryptoOperatorListInvoices lists invoices, newest first, with their status.
// asset "" is every coin; status "" is every status.
func CryptoOperatorListInvoices(ctx context.Context, asset string, status string, limit int) []*CryptoOperatorInvoice {
	config := cryptoPayConfigFunc()
	now := server.NowUtc()
	invoices := []*CryptoOperatorInvoice{}
	for _, intent := range model.ListCryptoPaymentIntents(ctx, asset, limit) {
		invoice := cryptoOperatorInvoice(ctx, config, intent, now)
		if status == "" || invoice.Status == status {
			invoices = append(invoices, invoice)
		}
	}
	return invoices
}

func cryptoOperatorInvoice(ctx context.Context, config *CryptoPayConfig, intent *model.CryptoPaymentIntent, now time.Time) *CryptoOperatorInvoice {
	receipts := model.GetCryptoPaymentReceiptsForIntent(ctx, intent.IntentId)
	view := cryptoEvaluateIntent(intent, receipts, cryptoIntentPolicyFor(config, intent.Asset), now)
	return &CryptoOperatorInvoice{
		Intent:       intent,
		Receipts:     receipts,
		Status:       view.Status,
		ReviewReason: view.ReviewReason,
	}
}

// CryptoOperatorShowInvoice is one invoice, or nil.
func CryptoOperatorShowInvoice(ctx context.Context, intentId server.Id) *CryptoOperatorInvoice {
	intent := model.GetCryptoPaymentIntent(ctx, intentId)
	if intent == nil {
		return nil
	}
	return cryptoOperatorInvoice(ctx, cryptoPayConfigFunc(), intent, server.NowUtc())
}

// CryptoOperatorUnmatchedReceipts lists the receipts paid to an address no
// invoice was given (and the change of our own offline spends, which lands on
// the Monero primary address).
func CryptoOperatorUnmatchedReceipts(ctx context.Context, asset string, limit int) []*model.CryptoPaymentReceipt {
	receipts := []*model.CryptoPaymentReceipt{}
	for _, receipt := range model.ListCryptoPaymentReceiptsByStateInConn(nil, ctx, asset, []string{model.CryptoReceiptStateReview}, limit) {
		if receipt.IntentId == nil {
			receipts = append(receipts, receipt)
		}
	}
	return receipts
}

// CryptoOperatorCredit credits an invoice by hand after review. Every receipt
// paid to it counts, at its value (its share of the quoted price when on
// time, its first-seen rate when late), capped at the price, except one that
// never counts (ignored), one that left the chain before any credit
// (orphaned), and a mempool sighting the wallet flags as a double spend. It
// also grants again an invoice whose credit was taken back because its
// payment seemed to leave the chain (its receipts in review/orphaned, and any
// that stayed credited), once the operator has seen the payment on the chain
// (mmm/ZCASH-CONTRACT.md §3.13.2). A voided invoice is never credited. USDC is credited
// only by its webhook and reconciler, which know the paying transaction. A
// gift order's invoice is credited past its 30 days while a payment to it
// holds it linked (model.UnlinkCryptoPaymentIntents), which delivers the
// order's cards; one the unlink passed is refused, as it no longer knows its
// order.
//
// A payment the sanctions screen held as a match (sanctions_hold) is credited
// only with sanctionsCleared: the owner and counsel cleared it (mmm/BTCPAY.md
// §17.3). A payment held because it could not be screened is not refused:
// the operator's review stands in for the screen.
//
// A refunded invoice is refused: its coins went back, so nothing grants it
// again, also when the reconcile's verify leg found its payment gone from the
// chain after the refund. A receipt the owner returned never counts.
func CryptoOperatorCredit(clientSession *session.ClientSession, intentId server.Id, sanctionsCleared bool) (bool, error) {
	ctx := clientSession.Ctx
	intent := model.GetCryptoPaymentIntent(ctx, intentId)
	if intent == nil {
		return false, errors.New("no such invoice")
	}
	if intent.RefundedAt != nil {
		return false, errCryptoCreditRefunded
	}
	if !sanctionsCleared {
		for _, receipt := range model.GetCryptoPaymentReceiptsForIntent(ctx, intentId) {
			if receipt.State == model.CryptoReceiptStateReview && receipt.ReviewReason == model.CryptoReviewReasonSanctionsHold {
				return false, errors.New("a payment to this invoice is held because a sender is on the sanctions list: credit it only once the owner and counsel cleared it (--sanctions-cleared)")
			}
		}
	}
	if intent.CreditedAt != nil {
		return false, errors.New("the invoice is already credited")
	}
	if intent.VoidedAt != nil {
		return false, errors.New("the invoice is void: it is never credited; return the coins by hand")
	}
	if intent.Asset == model.CryptoAssetUsdcSolana {
		return false, errors.New("a USDC invoice is credited by its Solana payment (the Helius webhook or `payments reconcile`)")
	}
	if intent.Delivery != model.CryptoDeliveryCode && intent.NetworkId == nil {
		return false, errors.New("the invoice is unlinked from its network (retention): grant by hand")
	}
	if cryptoGiftInvoice(intent) && intent.UnlinkedAt != nil {
		// a gift invoice with a payment stays linked until the payment is
		// resolved (model.UnlinkCryptoPaymentIntents): this one had none when
		// it was unlinked, or was unlinked before that rule
		return false, errors.New("the gift invoice is unlinked from its gift order (retention), so no credit can find the order: match the payment to its buyer by hand")
	}
	decimals := cryptoAssetDecimals(intent.Asset)
	// on time as the scanner judges it: by the quote's expiry plus the coin's
	// confirmation grace (Bitcoin's)
	onTimeUntil := cryptoIntentPolicyFor(cryptoPayConfigFunc(), intent.Asset).onTimeUntil(intent)
	credit := &cryptoCredit{receiptUsd: map[model.CryptoPaymentReceiptKey]model.NanoCents{}}
	for _, receipt := range model.GetCryptoPaymentReceiptsForIntent(ctx, intentId) {
		switch {
		case receipt.State == model.CryptoReceiptStateIgnored, receipt.State == model.CryptoReceiptStateOrphaned:
			continue
		case receipt.State == model.CryptoReceiptStateReturned:
			// its coins went back to the payer
			continue
		case receipt.State == model.CryptoReceiptStateSeen && receipt.ReviewReason == model.CryptoReviewReasonDoubleSpend:
			continue
		}
		var value model.NanoCents
		if !receipt.FirstSeenAt.After(onTimeUntil) {
			value = cryptoOnTimeShareNanoCents(intent, receipt.AmountAtomic)
		} else if receipt.FirstSeenRateUsd != nil {
			value = cryptoAtomicUsdValueNanoCents(receipt.AmountAtomic, decimals, *receipt.FirstSeenRateUsd)
			credit.late = true
		}
		credit.receipts = append(credit.receipts, receipt.Key())
		credit.receiptUsd[receipt.Key()] = value
		credit.usdNanoCents += value
	}
	if len(credit.receipts) == 0 {
		return false, errors.New("the invoice has no receipt to credit")
	}
	credit.usdNanoCents = min(credit.usdNanoCents, intent.PriceUsdNanoCents)
	return cryptoCreditIntent(clientSession, intent, credit)
}

// CryptoOperatorVoid closes an open invoice: a payment that still arrives is
// held for review.
func CryptoOperatorVoid(ctx context.Context, intentId server.Id) (bool, error) {
	if model.GetCryptoPaymentIntent(ctx, intentId) == nil {
		return false, errors.New("no such invoice")
	}
	return model.VoidCryptoPaymentIntent(ctx, intentId, server.NowUtc()), nil
}

// CryptoOperatorRefundResult is what a refund ended and what to send back.
type CryptoOperatorRefundResult struct {
	Intent          *model.CryptoPaymentIntent
	EndedNetworkIds []server.Id
	ReceivedAtomic  int64
	// the amount received, in coin units, for the operator's transfer
	Received string
	// a gift order's invoice: which codes were refunded, and the amount to
	// send back, only their share of what was received
	Gift *CryptoOperatorGiftRefund
}

// CryptoOperatorGiftRefund is an operator's refund of a gift order's invoice
// (decision 16): only the unredeemed codes are refundable, so only they are
// voided and paid back; a redeemed code's year never ends.
type CryptoOperatorGiftRefund struct {
	Quantity int
	// the unredeemed codes voided, the ones paid back
	Refunded int
	// the redeemed codes, not refundable
	Redeemed int
	// codes void before, by another cause
	AlreadyVoid int
	// the amount to send back: the refunded codes' share of what was received
	// (Refunded / Quantity of it), in atomic units and in coin units
	RefundAtomic int64
	Refund       string
	// the same share of the USD value the invoice was credited at
	RefundUsd float64
}

// cryptoOperatorGiftRefund is what to send back for a gift invoice's refund:
// each refunded code's share, at the invoice's credited valuation.
func cryptoOperatorGiftRefund(intent *model.CryptoPaymentIntent, receivedAtomic int64, refund *model.GiftCryptoRefund) *CryptoOperatorGiftRefund {
	gift := &CryptoOperatorGiftRefund{
		Quantity:    refund.Quantity,
		Refunded:    refund.Refunded,
		Redeemed:    refund.Redeemed,
		AlreadyVoid: refund.AlreadyVoid,
	}
	if 0 < refund.Quantity {
		share := new(big.Int).Mul(big.NewInt(receivedAtomic), big.NewInt(int64(refund.Refunded)))
		gift.RefundAtomic = share.Quo(share, big.NewInt(int64(refund.Quantity))).Int64()
		if intent.CreditedUsdNanoCents != nil {
			usd := new(big.Int).Mul(big.NewInt(*intent.CreditedUsdNanoCents), big.NewInt(int64(refund.Refunded)))
			gift.RefundUsd = model.NanoCentsToUsd(usd.Quo(usd, big.NewInt(int64(refund.Quantity))).Int64())
		}
	}
	gift.Refund = cryptoFormatAtomic(gift.RefundAtomic, cryptoAssetDecimals(intent.Asset))
	return gift
}

// cryptoValidRefundAddress is a shape check of an address the account holder
// gave: alphanumeric (base58 or bech32) and of a plausible length. The coins
// are sent by hand, and the operator's wallet validates it again.
func cryptoValidRefundAddress(asset string, address string) bool {
	if !cryptoUriAddressOk(address) {
		return false
	}
	switch asset {
	case model.CryptoAssetXmr:
		return len(address) == 95 || len(address) == 106
	case model.CryptoAssetZec:
		return 26 <= len(address)
	case model.CryptoAssetUsdcSolana, model.CryptoAssetSol:
		return 32 <= len(address) && len(address) <= 44
	case model.CryptoAssetBtc:
		return 26 <= len(address) && len(address) <= 62
	case model.CryptoAssetEth:
		return cryptoEthereumAddressOk(address)
	case model.CryptoAssetTao:
		_, err := cryptoTaoRefundAddressCanonical(address)
		return err == nil
	}
	return false
}

// A refund of an invoice that was refunded in the meantime.
var errCryptoRefundRefused = errors.New("the invoice was refunded already")

// A refund of a gift order's invoice none of whose codes is refundable.
var errCryptoRefundGiftNothingRefundable = errors.New("every code of the gift order is redeemed or void: none is refundable, so no refund was recorded")

// A refund of a gift order paid with Gamma, which is final sale: Gamma cannot
// be refunded, so no code is voided and no refund is recorded. No coin's
// invoice pays such an order, so only a defect reaches this.
var errCryptoRefundGiftFinalSale = fmt.Errorf("%w; no refund was recorded", model.ErrGiftOrderFinalSale)

// A credit of a refunded invoice: its coins went back.
var errCryptoCreditRefunded = errors.New("the invoice was refunded: its coins went back, so it is never credited again")

// CryptoOperatorRefund refunds a credited invoice with no refund code (its
// client did not show one, or it was made before them) at once, linked or
// unlinked, whether what it bought still runs or not: the
// refund's plan (CryptoOperatorPlanRefund), then its commit with the plan's
// own digest (CryptoOperatorCommitRefund). It records the refund (with the
// address the coins go to) as a reconciliation event, once: refunded_at is the
// one-shot (mmm/ZCASH-CONTRACT.md §3.13.8). The coins themselves are sent by
// hand from the cold wallet. A gift order's invoice refunds only its
// unredeemed codes (decision 16), and the result's Gift says how much of what
// was received to send back. A refusal is its first reason; nothing was
// written. `bringyourctl crypto refund` runs the plan and the commit as a dry
// run and a commit of its digest instead.
func CryptoOperatorRefund(clientSession *session.ClientSession, intentId server.Id, payoutAddress string) (*CryptoOperatorRefundResult, error) {
	return cryptoOperatorRefund(clientSession, CryptoRefundTarget{IntentId: &intentId}, payoutAddress)
}

// CryptoOperatorRefundByCode is CryptoOperatorRefund of the payment a refund
// code names: the only way to what a payment unlinked with its code shown bought
// (model/crypto_payment_refund_model.go).
func CryptoOperatorRefundByCode(clientSession *session.ClientSession, refundCode string, payoutAddress string) (*CryptoOperatorRefundResult, error) {
	return cryptoOperatorRefund(clientSession, CryptoRefundTarget{RefundCode: refundCode}, payoutAddress)
}

func cryptoOperatorRefund(clientSession *session.ClientSession, target CryptoRefundTarget, payoutAddress string) (*CryptoOperatorRefundResult, error) {
	plan, err := CryptoOperatorPlanRefund(clientSession.Ctx, target, payoutAddress, "")
	if err != nil {
		return nil, err
	}
	if plan.State == CryptoRefundStateRefused {
		return nil, plan.RefusalError()
	}
	committed, err := CryptoOperatorCommitRefund(clientSession, target, payoutAddress, "", plan.Digest)
	if err != nil {
		return nil, err
	}
	return &CryptoOperatorRefundResult{
		Intent:          committed.intent,
		EndedNetworkIds: committed.EndedNetworkIds,
		ReceivedAtomic:  committed.ReceivedAtomic,
		Received:        committed.Received,
		Gift:            committed.Gift,
	}, nil
}
