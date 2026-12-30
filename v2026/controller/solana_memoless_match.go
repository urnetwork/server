package controller

import (
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Crediting a USDC payment on Solana that arrived WITHOUT its reference.
//
// Some wallets and exchanges cannot add a memo and do not open Solana Pay
// links, so the transfer carries nothing but the amount. Every quote is a
// unique amount (the price plus a reserved sub-cent suffix, see
// model.CreateSolanaPaymentIntentWithUniqueAmount), and the webhook falls back
// to that amount only after the reference search found no open intent and the
// signature was not already credited. Reference matching runs first and is
// unchanged.
//
// The match is credited only when it is unambiguous:
//   - the transaction has no memo, or it is past the memo grace (see below)
//   - exactly one USDC transfer to one of our receiving addresses, and the
//     transaction carries its on-chain time
//   - exactly one intent, open or consumed, was quoted that exact micro-USDC
//     amount within the reservation hold of the payment time
//   - that intent is open, its stored quote is the same amount, and the payment
//     time is inside its window [created_at - skew, expires_at + the
//     reservation hold]: no other quote can take the amount until the hold
//     ends, so a payment of it after the quote expired is still the intent's,
//     and late is not fraudulent. The sweep keeps an unpaid intent that long
//     (model.CleanupExpiredPaymentIntents; owner, December 2026: "Keep them
//     30 days", so late payments are credited)
//   - the crypto invoice the intent is linked from, if any, can take the
//     credit: not credited, voided or refunded, and no payment to it held for
//     sanctions screening (model.SolanaPaymentIntent.InvoiceHold)
//
// A memo that matched no intent keeps a payment from the amount match while
// the payment is young: an exchange's withdrawal carries the exchange's own
// memo, but so could a second payment of an intent whose own payment, naming
// its reference, is on its way, and the reference must win. The webhook
// records such a payment; once its on-chain time is the memo grace past, the
// reconcile's amount leg (solana_unfulfilled_amount_match.go) decides it again
// with the memo no longer in the way (solanaDecidePaymentPastMemoGrace).
//
// Past the memo grace, a payment of exactly a plan's price (whole cents, no
// sub-cent part) that no intent was quoted is matched by its price: the buyer
// paid the price and left off the suffix the quote added. On Main a buyer sent
// exactly a plan's price minutes after one intent of that price was quoted
// the price plus its suffix, and bought nothing; the reference path takes a
// payment a little short of its quote (crypto_pay_shortfall.go), the amount
// path took none. It is credited only when it is unambiguous: exactly one
// intent, open or consumed, was quoted the price plus a sub-cent suffix with a window
// [created_at - skew, expires_at] covering the payment time, and that intent
// is open, has a network, and its crypto invoice, if any, can take the credit.
// This window ends at the quote's expiry, not the hold's: many quotes share a
// price, and only the quotes open when it was sent tell them apart.
// A payment off its quote by more (an exchange's fee) or with a sub-cent part
// that matches no quote (a mistyped suffix) is never matched.
//
// Anything else is recorded as unfulfilled (no_intent) with the sender and a
// note naming the candidates, so support can credit it by hand. Crediting goes
// through the same intent one-shot as a reference match, so a redelivery or a
// race never credits twice.

// Block times are estimates; a payment a little "before" its quote is clock
// drift. A real payment cannot precede the quote by more than this.
const solanaMemolessClockSkew = 2 * time.Minute

// The match note of a payment the webhook records because its memo matched no
// intent: the reconcile's amount leg takes it up past the memo grace, and
// rewrites the note with what it found.
const solanaMemoBlockedNote = "memo-less: not matched by amount: the transaction carries a memo that matched no open intent"

type solanaMemolessTransfer struct {
	amountMicro     int64
	tokenAmountUsd  float64
	senderAccount   string
	transactionTime time.Time
}

// solanaReceivedUsdcTransfers lists the USDC transfers to our receiving
// addresses, each from its start on (solanaReceives): the filter every path
// applies before anything else.
func solanaReceivedUsdcTransfers(transaction *SolanaTransaction) []TokenTransfer {
	transfers := []TokenTransfer{}
	for _, tokenTransfer := range transaction.TokenTransfers {
		if tokenTransfer.Mint == solanaUsdcMint &&
			solanaReceives(tokenTransfer.ToUserAccount, transaction) &&
			0 < tokenTransfer.TokenAmount {
			transfers = append(transfers, tokenTransfer)
		}
	}
	return transfers
}

// solanaTransactionHasMemo reports whether any top-level or inner instruction is
// a memo with content.
func solanaTransactionHasMemo(transaction *SolanaTransaction) bool {
	for _, instruction := range transaction.Instructions {
		if 0 < len(solanaMemoTexts(instruction.ProgramId, instruction.Data)) {
			return true
		}
		for _, inner := range instruction.InnerInstructions {
			if 0 < len(solanaMemoTexts(inner.ProgramId, inner.Data)) {
				return true
			}
		}
	}
	return false
}

// solanaMemolessTransferOf returns the one transfer a memo-less payment must
// be, or nil and the reason the transaction cannot be matched by amount. A
// memo that matched no open intent is that reason until the payment is past
// the memo grace (pastMemoGrace, see the file header).
func solanaMemolessTransferOf(transaction *SolanaTransaction, pastMemoGrace bool) (*solanaMemolessTransfer, string) {
	if !pastMemoGrace && solanaTransactionHasMemo(transaction) {
		return nil, solanaMemoBlockedNote
	}
	transfers := solanaReceivedUsdcTransfers(transaction)
	if len(transfers) != 1 {
		return nil, fmt.Sprintf("memo-less: not matched by amount: %d USDC transfers to our addresses", len(transfers))
	}
	if transaction.Timestamp == 0 {
		return nil, "memo-less: not matched by amount: the transaction has no on-chain time"
	}
	transfer := transfers[0]
	return &solanaMemolessTransfer{
		amountMicro:     model.SolanaUsdToMicro(transfer.TokenAmount),
		tokenAmountUsd:  transfer.TokenAmount,
		senderAccount:   transfer.FromUserAccount,
		transactionTime: time.Unix(transaction.Timestamp, 0).UTC(),
	}, ""
}

// solanaMatchMemolessIntent picks the intent a memo-less transfer pays, from
// every intent quoted the same amount within the reservation hold. nil and a
// note for support unless the match is unambiguous (see the file header).
func solanaMatchMemolessIntent(
	transfer *solanaMemolessTransfer,
	candidates []*model.SolanaPaymentIntent,
) (*model.SolanaPaymentIntent, string) {
	amount := solanaFormatMicro(transfer.amountMicro)
	switch len(candidates) {
	case 0:
		return nil, solanaNoIntentQuotedNote(transfer.amountMicro)
	case 1:
	default:
		references := []string{}
		for _, candidate := range candidates {
			references = append(references, candidate.PaymentReference)
		}
		return nil, fmt.Sprintf(
			"memo-less: ambiguous: %d intents were quoted %s USDC: %s",
			len(candidates), amount, strings.Join(references, ", "),
		)
	}

	intent := candidates[0]
	describe := fmt.Sprintf(
		"intent %s (network %s, plan %s, quoted %s USDC)",
		intent.PaymentReference, intent.NetworkId, intent.SubscriptionPlan, amount,
	)
	if intent.TxSignature != nil {
		return nil, fmt.Sprintf("memo-less: %s was already paid by %s", describe, *intent.TxSignature)
	}
	if model.SolanaUsdToMicro(intent.ExpectedAmountUsd) != transfer.amountMicro {
		return nil, fmt.Sprintf(
			"memo-less: %s has a stored quote of %v USDC, not the amount received",
			describe, intent.ExpectedAmountUsd,
		)
	}
	if intent.NetworkId == (server.Id{}) {
		return nil, fmt.Sprintf("memo-less: %s has no network", describe)
	}
	if intent.ExpiresAt == nil {
		return nil, fmt.Sprintf("memo-less: %s has no expiry", describe)
	}
	if transfer.transactionTime.Before(intent.CreatedAt.Add(-solanaMemolessClockSkew)) {
		return nil, fmt.Sprintf(
			"memo-less: %s: sent at %s, before the quote was made at %s",
			describe, transfer.transactionTime.Format(time.RFC3339), intent.CreatedAt.Format(time.RFC3339),
		)
	}
	// late, but inside the amount's hold, is still this intent's
	if holdEnd := intent.ExpiresAt.Add(model.SolanaUniqueAmountHold); holdEnd.Before(transfer.transactionTime) {
		return nil, fmt.Sprintf(
			"memo-less: %s: sent at %s, after the amount's hold ended at %s",
			describe, transfer.transactionTime.Format(time.RFC3339), holdEnd.Format(time.RFC3339),
		)
	}
	return intent, ""
}

// The note of a memo-less payment no intent was quoted the exact amount of.
func solanaNoIntentQuotedNote(amountMicro int64) string {
	return fmt.Sprintf("memo-less: no intent was quoted %s USDC", solanaFormatMicro(amountMicro))
}

// A cent in micro-USDC: every quote is a whole-cent price plus a suffix under
// it (model.SolanaUniqueAmountMaxSuffixMicro).
const solanaCentMicro = model.SolanaUsdcMicroPerUsd / 100

// solanaMatchPriceIntent picks the intent a payment of exactly a plan's price
// pays, from every intent quoted that price plus a sub-cent suffix whose
// window covers the payment time (see the file header). nil and a note for
// support unless the match is unambiguous; noMatchNote is the exact amount's
// note, kept when no intent of the price was open.
func solanaMatchPriceIntent(
	transfer *solanaMemolessTransfer,
	candidates []*model.SolanaPaymentIntent,
	noMatchNote string,
) (*model.SolanaPaymentIntent, string) {
	amount := solanaFormatMicro(transfer.amountMicro)
	switch len(candidates) {
	case 0:
		return nil, noMatchNote
	case 1:
	default:
		references := []string{}
		for _, candidate := range candidates {
			references = append(references, candidate.PaymentReference)
		}
		return nil, fmt.Sprintf(
			"memo-less: ambiguous by price: %d intents quoted %s USDC plus a sub-cent suffix were open when it was sent: %s",
			len(candidates), amount, strings.Join(references, ", "),
		)
	}

	intent := candidates[0]
	quoteMicro := model.SolanaUsdToMicro(intent.ExpectedAmountUsd)
	describe := fmt.Sprintf(
		"by price: intent %s (network %s, plan %s, quoted %s USDC, paid %s USDC)",
		intent.PaymentReference, intent.NetworkId, intent.SubscriptionPlan, solanaFormatMicro(quoteMicro), amount,
	)
	if intent.TxSignature != nil {
		return nil, fmt.Sprintf("memo-less: %s was already paid by %s", describe, *intent.TxSignature)
	}
	if quoteMicro <= transfer.amountMicro || transfer.amountMicro+model.SolanaUniqueAmountMaxSuffixMicro < quoteMicro {
		return nil, fmt.Sprintf("memo-less: %s: the stored quote is not the price plus a sub-cent suffix", describe)
	}
	if intent.NetworkId == (server.Id{}) {
		return nil, fmt.Sprintf("memo-less: %s has no network", describe)
	}
	if intent.ExpiresAt == nil {
		return nil, fmt.Sprintf("memo-less: %s has no expiry", describe)
	}
	if transfer.transactionTime.Before(intent.CreatedAt.Add(-solanaMemolessClockSkew)) ||
		intent.ExpiresAt.Before(transfer.transactionTime) {
		return nil, fmt.Sprintf(
			"memo-less: %s: sent at %s, outside the quote's window %s to %s",
			describe,
			transfer.transactionTime.Format(time.RFC3339),
			intent.CreatedAt.Format(time.RFC3339),
			intent.ExpiresAt.Format(time.RFC3339),
		)
	}
	return intent, ""
}

// solanaFormatMicro prints a micro-USDC amount with all 6 decimals.
func solanaFormatMicro(amountMicro int64) string {
	return fmt.Sprintf("%d.%06d", amountMicro/model.SolanaUsdcMicroPerUsd, amountMicro%model.SolanaUsdcMicroPerUsd)
}

// solanaMemolessIntentOf is the intent an amount-matchable transfer pays: the
// intents quoted its exact amount within the reservation hold of its time and
// the unambiguous match among them (solanaMatchMemolessIntent). With byPrice
// (past the memo grace), a whole-cent amount no intent was quoted is matched
// by its price: the intents quoted that price plus a sub-cent suffix that were
// open when it was sent, and the unambiguous match among them
// (solanaMatchPriceIntent). Then that intent's crypto invoice, if any, must be
// able to take the credit. nil and a note for support otherwise; err when a
// lookup failed.
func solanaMemolessIntentOf(
	transfer *solanaMemolessTransfer,
	lookups solanaPaymentLookups,
	byPrice bool,
) (*model.SolanaPaymentIntent, string, error) {
	candidates, err := lookups.intentsByAmountMicro(
		transfer.amountMicro,
		transfer.transactionTime.Add(-model.SolanaUniqueAmountHold),
	)
	if err != nil {
		return nil, "", err
	}
	intent, note := solanaMatchMemolessIntent(transfer, candidates)
	if intent == nil && len(candidates) == 0 && byPrice &&
		0 < transfer.amountMicro && transfer.amountMicro%solanaCentMicro == 0 {
		priceCandidates, err := lookups.intentsQuotingPriceMicro(transfer.amountMicro, transfer.transactionTime)
		if err != nil {
			return nil, "", err
		}
		intent, note = solanaMatchPriceIntent(transfer, priceCandidates, note)
	}
	if intent == nil {
		return nil, note, nil
	}
	if intent.InvoiceHold != "" {
		return nil, fmt.Sprintf(
			"memo-less: intent %s (network %s, plan %s, quoted %s USDC): its crypto invoice is %s",
			intent.PaymentReference,
			intent.NetworkId,
			intent.SubscriptionPlan,
			solanaFormatMicro(model.SolanaUsdToMicro(intent.ExpectedAmountUsd)),
			intent.InvoiceHold,
		), nil
	}
	return intent, "", nil
}

// solanaDecideMemolessPayment is the webhook's fallback for a payment whose
// reference matched no open intent and whose signature was not credited:
// credit the unambiguous amount match, or record the payment with what support
// needs. unfulfilled is the record solanaDecidePayment would otherwise write.
// pastMemoGrace: a memo that matched no intent no longer keeps the payment
// from the amount match, and a payment of exactly a plan's price is matched by
// its price (see the file header).
func solanaDecideMemolessPayment(
	transaction *SolanaTransaction,
	lookups solanaPaymentLookups,
	unfulfilled *model.UnfulfilledSolanaPayment,
	pastMemoGrace bool,
) *solanaPaymentDecision {
	record := func(note string) *solanaPaymentDecision {
		if transfers := solanaReceivedUsdcTransfers(transaction); 0 < len(transfers) {
			senderAccount := transfers[0].FromUserAccount
			unfulfilled.SenderAccount = &senderAccount
		}
		unfulfilled.MatchNote = &note
		return &solanaPaymentDecision{
			action:      solanaPaymentActionRecord,
			skipMessage: "No payment intent found for this network ID",
			unfulfilled: unfulfilled,
		}
	}

	transfer, note := solanaMemolessTransferOf(transaction, pastMemoGrace)
	if transfer == nil {
		return record(note)
	}

	intent, note, err := solanaMemolessIntentOf(transfer, lookups, pastMemoGrace)
	if err != nil {
		return &solanaPaymentDecision{
			action: solanaPaymentActionError,
			err:    err,
		}
	}
	if intent == nil {
		return record(note)
	}

	networkId := intent.NetworkId
	return &solanaPaymentDecision{
		action: solanaPaymentActionCredit,
		intent: &model.PaymentIntentSearchResult{
			NetworkId:         &networkId,
			PaymentReference:  intent.PaymentReference,
			ExpectedAmountUsd: intent.ExpectedAmountUsd,
			SubscriptionPlan:  intent.SubscriptionPlan,
			ShowsRefundCode:   intent.RefundSecret != nil,
		},
		tokenAmountUsd: transfer.tokenAmountUsd,
	}
}
