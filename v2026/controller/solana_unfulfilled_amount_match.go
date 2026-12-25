package controller

// The amount leg of the Solana reconcile: a recorded USDC payment whose memo
// or reference matched no intent is matched by its exact amount, as a payment
// without a memo is, once it is past the memo grace (owner 2026-12-08: "it is
// not ok for us to not deliver the product when people pay for it").
//
// An exchange's withdrawal carries the exchange's own memo, which names no
// intent of ours. A memo that matched nothing kept a payment from the exact
// amount match a payment without a memo gets (solana_memoless_match.go), so a
// payment of exactly the quote, sent from an exchange two minutes after one
// open intent was quoted that amount, was recorded no_intent and bought
// nothing.
//
// The webhook still records such a payment when it arrives: a payment of the
// same intent that names its reference, sent around the same time, must be
// credited by its reference first. Once the payment's on-chain time is the
// memo grace past, each run of this leg takes it up again:
//
//   - the records it examines: no_intent, with an on-chain time between
//     MaxAge and MemoGrace ago, of at least DustUsd, newest first, up to the
//     run's row limit;
//   - a record its amount and time already decide costs no chain read: no
//     intent was quoted the amount, more than one was, the one quoted it was
//     paid, made after the payment or its amount's hold ended before it (a
//     payment after the quote expired, inside the hold, is credited), or its
//     crypto invoice is credited, voided, refunded or holds a payment for sanctions
//     screening (solanaMemolessIntentOf). A payment of exactly a plan's price
//     that no intent was quoted is matched by its price: the one intent of
//     that price open when it was sent, its suffix left off (on Main, a
//     payment of the price sent minutes after such a quote bought nothing).
//     A payment off the quote by an exchange's fee or a mistyped suffix never
//     matches;
//   - a payment whose network was credited again after it was sent is left
//     too: a supporter renewal credited at or after its on-chain time means
//     the customer paid again by another route (or support already granted the
//     term), and crediting this payment as well would give two terms for one
//     purchase. Whether it goes back to the customer or buys a longer term is
//     support's decision (the owner's, for a duplicate USDC payment). A renewal
//     credited before the payment holds nothing back, also one that waits for
//     paid days and starts after it: buying another term while Pro is not a
//     duplicate;
//   - otherwise the transaction is read from the chain (finalized) and put
//     through the webhook's own decision past the grace
//     (solanaDecidePaymentPastMemoGrace): its reference first, then its exact
//     amount with the memo no longer in the way, exactly one USDC transfer to
//     our receivers, and the window and intent checks of a payment without a
//     memo;
//   - a credit goes through the intent's one-shot, as every credit does
//     (solanaChainAct), so a late delivery or another leg crediting the same
//     payment credits once, and the record is cleared as the first leg clears
//     one. Anything else leaves the record for support, its match note
//     rewritten to say why the leg left it (solanaNoteUnfulfilledPayment,
//     starting "past the memo grace: "), not why the webhook did. Only the
//     webhook's memo note, its note that no intent was quoted the amount (when
//     the leg found more, such as an intent of the price), and the leg's own
//     are rewritten: another leg's note (the reference leg's, a Shopify
//     order's) says more about the payment.
//
// Each record is its own step (paymentReconcileRun.isolatePurchase): a panic
// in one is that record's error event, and the leg goes on. A dry run reads as
// a real run does and records would_credit; it writes nothing else. A chain
// read that failed transiently is sent once more (paymentReconcileLegRpc). A
// failed read or credit is an error event, and the record is examined again
// next run.

import (
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

// The amount leg's tunables.
type SolanaUnfulfilledAmountMatchSettings struct {
	// A recorded payment whose memo matched no intent is matched by its exact
	// amount only once its on-chain time is this far past, so a payment of
	// the same intent that names its reference, sent around the same time,
	// is credited by its reference first. Non-positive matches at once.
	MemoGrace time.Duration
	// A payment sent longer ago than this is not examined again. Its amount
	// was reserved for its intent until the intent's expiry plus the
	// reservation hold, so an older payment of it is at the edge of what the
	// amount still identifies. Non-positive examines none.
	MaxAge time.Duration
	// A recorded payment of less USDC than this is not examined: address
	// poisoning dust and wallet tests, under every quote the server makes,
	// so they never crowd a payment out of the run's row limit. Zero examines
	// every record.
	DustUsd float64
}

// A new instance on every call.
func DefaultSolanaUnfulfilledAmountMatchSettings() *SolanaUnfulfilledAmountMatchSettings {
	return &SolanaUnfulfilledAmountMatchSettings{
		// past the delivery of a payment that names its reference, and the
		// webhook's retries of it
		MemoGrace: 10 * time.Minute,
		// the amount reservation's hold past an intent's expiry
		MaxAge: model.SolanaUniqueAmountHold,
		// as the receiver leg's: every quote is more
		DustUsd: 0.5,
	}
}

// The amount leg (see the file header). It runs on the run's session and
// takes a store call only for a record whose amount and time name exactly
// one intent that can take the credit.
func reconcileSolanaUnfulfilledByAmount(run *paymentReconcileRun) {
	ctx := run.clientSession.Ctx
	store := model.SubscriptionMarketSolana
	settings := run.solanaUnfulfilledAmountMatchSettings
	if settings == nil {
		settings = DefaultSolanaUnfulfilledAmountMatchSettings()
	}
	if settings.MaxAge <= 0 {
		return
	}
	rpcUrl, ok := solanaChainRpcUrl()
	if !ok {
		return
	}
	rpc := newPaymentReconcileLegRpc(run, store, solanaChainRpcFor(rpcUrl), nil)
	lookups := solanaChainLookupsFor(run)
	memoGrace := max(settings.MemoGrace, 0)

	readCount := 0
	defer func() {
		run.storeDetail(store)["amount_transactions"] = readCount
	}()
	noteSince := solanaUnfulfilledNoteSince(run)

	payments := model.ListUnfulfilledSolanaPaymentsSentBetweenInConn(
		run.connOwner,
		ctx,
		model.SolanaUnfulfilledReasonNoIntent,
		run.now.Add(-settings.MaxAge),
		run.now.Add(-memoGrace),
		settings.DustUsd,
		run.runSettings().RowLimit,
	)
	for _, payment := range payments {
		// each record is its own step: a panic in one is its error event,
		// and the leg goes on. false: the store's budget ran out.
		if !run.isolatePurchase(store, nil, payment.TxSignature, func() bool {
			return solanaReconcileUnfulfilledAmount(run, store, rpc, lookups, memoGrace, noteSince, payment, &readCount)
		}) {
			return
		}
	}
}

// One record of the amount leg (see the file header). false when the store's
// budget ran out before its chain read; it is read again next run.
func solanaReconcileUnfulfilledAmount(
	run *paymentReconcileRun,
	store string,
	rpc solanaChainRpc,
	lookups solanaPaymentLookups,
	memoGrace time.Duration,
	noteSince time.Time,
	payment *model.UnfulfilledSolanaPayment,
	readCount *int,
) bool {
	ctx := run.clientSession.Ctx
	if paymentReconcilePurchaseFault != nil {
		paymentReconcilePurchaseFault(store, payment.TxSignature)
	}
	fail := func(err error) {
		run.record(store, model.PaymentReconcileActionError, nil, payment.TxSignature, map[string]any{
			"error": err.Error(),
			"leg":   solanaAmountLegName,
		})
	}
	// leaves the payment recorded, its note saying why. Only a note this leg
	// stands behind is replaced: the webhook's memo note, its note that no
	// intent was quoted the amount once the leg found more (an intent of the
	// price), or the leg's own from an earlier run. Another leg's note (the
	// reference leg's, a Shopify order's) says more about the payment than its
	// amount does, and stays.
	noIntentQuotedNote := solanaNoIntentQuotedNote(model.SolanaUsdToMicro(payment.TokenAmountUsd))
	leave := func(note string) {
		if note == "" {
			return
		}
		if payment.MatchNote != nil &&
			*payment.MatchNote != solanaMemoBlockedNote &&
			!(*payment.MatchNote == noIntentQuotedNote && note != noIntentQuotedNote) &&
			!strings.HasPrefix(*payment.MatchNote, solanaAmountLegNotePrefix) {
			return
		}
		solanaNoteUnfulfilledPayment(run, payment, noteSince, solanaAmountLegNotePrefix+note)
	}

	if model.IsSolanaPaymentCompletedInConn(run.connOwner, ctx, payment.TxSignature) {
		// a delivery or another leg credited it: the record is stale. A dry
		// run leaves it for the real run to clear.
		if !run.dryRun {
			model.RemoveUnfulfilledSolanaPaymentInConn(run.connOwner, ctx, payment.TxSignature)
		}
		return true
	}
	transfer := &solanaMemolessTransfer{
		amountMicro:     model.SolanaUsdToMicro(payment.TokenAmountUsd),
		tokenAmountUsd:  payment.TokenAmountUsd,
		transactionTime: *payment.TransactionTime,
	}
	// past the memo grace: a payment of exactly a plan's price is matched by
	// its price too
	intent, note, err := solanaMemolessIntentOf(transfer, lookups, true)
	if err != nil {
		fail(err)
		return true
	}
	if intent == nil {
		// its amount and time decide it: it stays recorded, with why
		leave(note)
		return true
	}
	// credited again since it was sent: a second term for one purchase is
	// support's to decide (see the file header)
	if model.HasSupporterRenewalStartedSinceInConn(run.connOwner, ctx, intent.NetworkId, *payment.TransactionTime) {
		leave(solanaAmountLegCreditedSinceNote(intent, transfer))
		return true
	}

	if !run.spend(store) {
		return false
	}
	parsed, err := solanaFinalizedTransaction(ctx, rpc, payment.TxSignature)
	if err != nil {
		fail(fmt.Errorf("getTransaction: %w", err))
		return true
	}
	if parsed == nil {
		// recorded, but not served as finalized yet: read again next run
		return true
	}
	transaction := solanaTransactionFromParsed(payment.TxSignature, parsed)
	if transaction.Timestamp == 0 || run.now.Sub(time.Unix(transaction.Timestamp, 0)) < memoGrace {
		// the chain's own time is what the grace is measured on
		return true
	}
	*readCount += 1
	run.examine(store)
	decision := solanaDecidePaymentPastMemoGrace(transaction, lookups)
	switch decision.action {
	case solanaPaymentActionCredit:
		// the network the chain's decision credits, held to the same rule
		if decision.intent.NetworkId != nil &&
			model.HasSupporterRenewalStartedSinceInConn(run.connOwner, ctx, *decision.intent.NetworkId, *payment.TransactionTime) {
			leave(fmt.Sprintf(
				"memo-less: intent %s (network %s, plan %s): %s",
				decision.intent.PaymentReference,
				*decision.intent.NetworkId,
				decision.intent.SubscriptionPlan,
				solanaAmountLegCreditedSinceReason,
			))
			return true
		}
	case solanaPaymentActionError:
	case solanaPaymentActionRecord:
		// it stays recorded, with the chain's own reason
		if decision.unfulfilled != nil && decision.unfulfilled.MatchNote != nil {
			leave(*decision.unfulfilled.MatchNote)
		}
		return true
	default:
		return true
	}
	if !solanaChainAct(run, store, payment.TxSignature, decision, solanaAmountLegName) || run.dryRun {
		return true
	}
	if model.IsSolanaPaymentCompletedInConn(run.connOwner, ctx, payment.TxSignature) {
		// credited, by this leg or by a delivery racing it: the record is
		// resolved
		model.RemoveUnfulfilledSolanaPaymentInConn(run.connOwner, ctx, payment.TxSignature)
	}
	return true
}

// How the amount leg's match notes start: what it found when it looked at the
// payment again past the memo grace.
const solanaAmountLegNotePrefix = "past the memo grace: "

// Why the amount leg leaves a payment whose network was credited again after
// it was sent, as its match note says.
const solanaAmountLegCreditedSinceReason = "the network got another supporter term after this payment was sent; a second term for one purchase (a return, or a longer term) is support's decision"

// The match note of a payment the amount leg leaves because its network was
// credited again since it was sent. A payment matched by its price says what
// it paid beside the quote.
func solanaAmountLegCreditedSinceNote(intent *model.SolanaPaymentIntent, transfer *solanaMemolessTransfer) string {
	quoteMicro := model.SolanaUsdToMicro(intent.ExpectedAmountUsd)
	quoted := solanaFormatMicro(quoteMicro)
	if quoteMicro != transfer.amountMicro {
		quoted = fmt.Sprintf("%s, paid %s", quoted, solanaFormatMicro(transfer.amountMicro))
	}
	return fmt.Sprintf(
		"memo-less: intent %s (network %s, plan %s, quoted %s USDC): %s",
		intent.PaymentReference,
		intent.NetworkId,
		intent.SubscriptionPlan,
		quoted,
		solanaAmountLegCreditedSinceReason,
	)
}
