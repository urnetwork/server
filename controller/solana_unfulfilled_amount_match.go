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
//     paid, made after the payment or expired before it, or its crypto
//     invoice is credited, voided, refunded or holds a payment for sanctions
//     screening (solanaMemolessIntentOf). A payment off the quote by an
//     exchange's fee or a typo never matches an amount;
//   - a payment whose network was credited again after it was sent is left
//     too: a supporter renewal that started at or after its on-chain time
//     means the customer paid again by another route (or support already
//     granted the term), and crediting this payment as well would give two
//     terms for one purchase. Whether it goes back to the customer or buys a
//     longer term is support's decision (the owner's, for a duplicate USDC
//     payment). A renewal that started before the payment holds nothing back:
//     buying another term while Pro is not a duplicate;
//   - otherwise the transaction is read from the chain (finalized) and put
//     through the webhook's own decision past the grace
//     (solanaDecidePaymentPastMemoGrace): its reference first, then its exact
//     amount with the memo no longer in the way, exactly one USDC transfer to
//     our receivers, and the window and intent checks of a payment without a
//     memo;
//   - a credit goes through the intent's one-shot, as every credit does
//     (solanaChainAct), so a late delivery or another leg crediting the same
//     payment credits once, and the record is cleared as the first leg clears
//     one. Anything else leaves the record as it is, for support.
//
// A dry run reads as a real run does and records would_credit; it writes
// nothing else. A failed read or credit is an error event, and the record is
// examined again next run.

import (
	"fmt"
	"time"

	"github.com/urnetwork/server/model"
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
	rpc := solanaChainRpcFor(rpcUrl)
	lookups := solanaChainLookupsFor(run)
	memoGrace := max(settings.MemoGrace, 0)

	readCount := 0
	defer func() {
		run.storeDetail(store)["amount_transactions"] = readCount
	}()
	fail := func(signature string, err error) {
		run.record(store, model.PaymentReconcileActionError, nil, signature, map[string]any{
			"error": err.Error(),
			"leg":   solanaAmountLegName,
		})
	}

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
		if model.IsSolanaPaymentCompletedInConn(run.connOwner, ctx, payment.TxSignature) {
			// a delivery or another leg credited it: the record is stale. A
			// dry run leaves it for the real run to clear.
			if !run.dryRun {
				model.RemoveUnfulfilledSolanaPaymentInConn(run.connOwner, ctx, payment.TxSignature)
			}
			continue
		}
		intent, _, err := solanaMemolessIntentOf(&solanaMemolessTransfer{
			amountMicro:     model.SolanaUsdToMicro(payment.TokenAmountUsd),
			tokenAmountUsd:  payment.TokenAmountUsd,
			transactionTime: *payment.TransactionTime,
		}, lookups)
		if err != nil {
			fail(payment.TxSignature, err)
			continue
		}
		if intent == nil {
			// its amount and time decide it: it stays recorded as it is
			continue
		}
		// credited again since it was sent: a second term for one purchase
		// is support's to decide (see the file header)
		if model.HasSupporterRenewalStartedSinceInConn(run.connOwner, ctx, intent.NetworkId, *payment.TransactionTime) {
			continue
		}

		if !run.spend(store) {
			return
		}
		parsed, err := solanaFinalizedTransaction(ctx, rpc, payment.TxSignature)
		if err != nil {
			fail(payment.TxSignature, fmt.Errorf("getTransaction: %w", err))
			continue
		}
		if parsed == nil {
			// recorded, but not served as finalized yet: read again next run
			continue
		}
		transaction := solanaTransactionFromParsed(payment.TxSignature, parsed)
		if transaction.Timestamp == 0 || run.now.Sub(time.Unix(transaction.Timestamp, 0)) < memoGrace {
			// the chain's own time is what the grace is measured on
			continue
		}
		readCount += 1
		run.examine(store)
		decision := solanaDecidePaymentPastMemoGrace(transaction, lookups)
		switch decision.action {
		case solanaPaymentActionCredit:
			// the network the chain's decision credits, held to the same rule
			if decision.intent.NetworkId != nil &&
				model.HasSupporterRenewalStartedSinceInConn(run.connOwner, ctx, *decision.intent.NetworkId, *payment.TransactionTime) {
				continue
			}
		case solanaPaymentActionError:
		default:
			// recorded already, with the note support reads
			continue
		}
		if !solanaChainAct(run, store, payment.TxSignature, decision, solanaAmountLegName) || run.dryRun {
			continue
		}
		if model.IsSolanaPaymentCompletedInConn(run.connOwner, ctx, payment.TxSignature) {
			// credited, by this leg or by a delivery racing it: the record
			// is resolved
			model.RemoveUnfulfilledSolanaPaymentInConn(run.connOwner, ctx, payment.TxSignature)
		}
	}
}
