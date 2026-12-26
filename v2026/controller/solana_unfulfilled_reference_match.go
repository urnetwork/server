package controller

// The reference leg of the Solana reconcile, its first: a recorded no_intent
// USDC payment whose reference now resolves to an open intent is credited as
// the webhook would have credited it, and one credited elsewhere has its
// record cleared. The DB sweep costs no store API budget.
//
// It reads the records newest first, a page of the run's row limit at a time,
// at most MaxRecords a run, so a backlog of old records never hides a new one.
// It used to read the run's row limit of the oldest records, so a payment
// recorded after the first thousand was never examined. A record of less than
// DustUsd is not read: address poisoning dust pays no quote. For each record:
//
//   - credited elsewhere (its signature consumed an intent): the record is
//     cleared;
//   - its reference resolves to exactly one open intent made before the
//     payment was sent (solana_reference_guard.go) and it is not short of the
//     quote by more than the shortfall allowed (crypto_pay_shortfall.go):
//     credited through the intent's one-shot (solanaChainCredit), its
//     onboarding recorded on the run's session (the price tier and the welcome
//     offer, as the webhook records them after its credit), and the record
//     cleared;
//   - its reference resolves but it is short by more, or it names more
//     than one open intent: left, with a match note saying so
//     (solanaNoteUnfulfilledPayment);
//   - otherwise left as it is.
//
// Each record is its own step (paymentReconcileRun.isolatePurchase): a panic
// in one is that record's error event, and the leg goes on. A dry run reads as
// a real run does and records would_credit; it writes nothing else.

import (
	"fmt"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

// The reference leg's tunables.
type SolanaUnfulfilledReferenceSettings struct {
	// The most records one run reads, newest first. An older record's intents
	// are long swept, so its reference resolves to nothing. Non-positive
	// reads none.
	MaxRecords int
	// A recorded payment of less USDC than this is not read: address
	// poisoning dust and wallet tests, under every quote the server makes.
	// Zero reads every record.
	DustUsd float64
}

// A new instance on every call.
func DefaultSolanaUnfulfilledReferenceSettings() *SolanaUnfulfilledReferenceSettings {
	return &SolanaUnfulfilledReferenceSettings{
		// twice the thousand the leg read before
		MaxRecords: 2000,
		// as the receiver leg's: every quote is more
		DustUsd: 0.5,
	}
}

// The reference leg (see the file header).
func reconcileSolanaUnfulfilledByReference(run *paymentReconcileRun) {
	ctx := run.clientSession.Ctx
	store := model.SubscriptionMarketSolana
	settings := run.solanaUnfulfilledReferenceSettings
	if settings == nil {
		settings = DefaultSolanaUnfulfilledReferenceSettings()
	}
	pageSize := max(run.runSettings().RowLimit, 1)
	noteSince := solanaUnfulfilledNoteSince(run)

	readCount := 0
	var cursor *model.UnfulfilledSolanaPaymentCursor
	for readCount < settings.MaxRecords {
		limit := min(pageSize, settings.MaxRecords-readCount)
		payments := model.ListUnfulfilledSolanaPaymentsNewestInConn(
			run.connOwner,
			ctx,
			model.SolanaUnfulfilledReasonNoIntent,
			settings.DustUsd,
			cursor,
			limit,
		)
		for _, payment := range payments {
			readCount += 1
			run.examine(store)
			run.isolatePurchase(store, payment.NetworkId, payment.TxSignature, func() bool {
				solanaReconcileUnfulfilledReference(run, store, payment, noteSince)
				return true
			})
		}
		if len(payments) < limit {
			return
		}
		last := payments[len(payments)-1]
		cursor = &model.UnfulfilledSolanaPaymentCursor{
			RecordTime:  last.RecordTime,
			TxSignature: last.TxSignature,
		}
	}
}

// One record of the reference leg (see the file header).
func solanaReconcileUnfulfilledReference(
	run *paymentReconcileRun,
	store string,
	payment *model.UnfulfilledSolanaPayment,
	noteSince time.Time,
) {
	ctx := run.clientSession.Ctx
	if paymentReconcilePurchaseFault != nil {
		paymentReconcilePurchaseFault(store, payment.TxSignature)
	}
	if model.IsSolanaPaymentCompletedInConn(run.connOwner, ctx, payment.TxSignature) {
		// a redelivery already credited this exact payment: the record is
		// stale. A dry run leaves the record for the real run to clear.
		if !run.dryRun {
			model.RemoveUnfulfilledSolanaPaymentInConn(run.connOwner, ctx, payment.TxSignature)
		}
		return
	}
	// the candidates that can still name the payment's intent, and only an
	// intent made before the payment was sent (solana_reference_guard.go)
	candidates := solanaStoredReferenceCandidates(payment)
	if len(candidates) == 0 {
		return
	}
	sentAt := payment.TransactionTime
	if sentAt == nil && !payment.RecordTime.IsZero() {
		sentAt = &payment.RecordTime
	}
	searchResults, err := model.SearchOpenPaymentIntentsInConn(run.connOwner, candidates, solanaReferenceCreatedBy(sentAt), run.clientSession)
	if err != nil || len(searchResults) == 0 {
		return
	}
	if 1 < len(searchResults) {
		// more than one open intent: none is credited; support decides
		solanaReferenceAmbiguous.WithLabelValues("reference").Inc()
		solanaNoteUnfulfilledPayment(run, payment, noteSince, solanaAmbiguousReferenceNote(searchResults))
		return
	}
	searchResult := searchResults[0]
	// the webhook's amount rule: underpaying the resolved quote by more than
	// the shortfall allowed still buys nothing
	if !cryptoPayConfigFunc().Quote.Shortfall.AcceptsUsdc(searchResult.ExpectedAmountUsd, payment.TokenAmountUsd) {
		networkId := "(none)"
		if searchResult.NetworkId != nil {
			networkId = searchResult.NetworkId.String()
		}
		solanaNoteUnfulfilledPayment(run, payment, noteSince, fmt.Sprintf(
			"reference: intent %s (network %s, plan %s) now matches the reference, but the payment of %v USDC is under its quote of %v USDC",
			searchResult.PaymentReference,
			networkId,
			searchResult.SubscriptionPlan,
			payment.TokenAmountUsd,
			searchResult.ExpectedAmountUsd,
		))
		return
	}
	details := map[string]any{"reference": searchResult.PaymentReference}
	if run.dryRun {
		run.record(store, model.PaymentReconcileActionWouldCredit, searchResult.NetworkId, payment.TxSignature, details)
		return
	}
	credited, err := solanaChainCredit(run.connOwner, run.clientSession, searchResult, payment.TxSignature, payment.TokenAmountUsd)
	if err != nil {
		run.record(store, model.PaymentReconcileActionError, searchResult.NetworkId, payment.TxSignature, map[string]any{
			"error": err.Error(),
			"leg":   "credit",
		})
		return
	}
	if credited {
		// the price tier and the welcome offer, as the webhook records them
		solanaChainOnboarding(run.connOwner, run.clientSession, searchResult)
		run.record(store, model.PaymentReconcileActionCredited, searchResult.NetworkId, payment.TxSignature, details)
		model.RemoveUnfulfilledSolanaPaymentInConn(run.connOwner, ctx, payment.TxSignature)
	} else if model.IsSolanaPaymentCompletedInConn(run.connOwner, ctx, payment.TxSignature) {
		// lost the race to a concurrent delivery of this same payment:
		// credited either way, the record is resolved
		model.RemoveUnfulfilledSolanaPaymentInConn(run.connOwner, ctx, payment.TxSignature)
	}
}

// The oldest record whose match note the reconcile may still write: a record
// past the retention unlink has had the networks taken out of its note, and a
// new note must not put one back.
func solanaUnfulfilledNoteSince(run *paymentReconcileRun) time.Time {
	return run.now.Add(-cryptoPayConfigFunc().UnlinkAfter)
}

// Replaces a recorded payment's match note with why the reconcile, looking at
// it again, still left it, so support reads the current reason, not the one
// from when it was recorded. Not for a record older than noteSince
// (solanaUnfulfilledNoteSince), nor in a dry run.
func solanaNoteUnfulfilledPayment(run *paymentReconcileRun, payment *model.UnfulfilledSolanaPayment, noteSince time.Time, note string) {
	if run.dryRun || note == "" || payment.RecordTime.Before(noteSince) {
		return
	}
	if payment.MatchNote != nil && *payment.MatchNote == note {
		return
	}
	if model.SetUnfulfilledSolanaPaymentNoteInConn(run.connOwner, run.clientSession.Ctx, payment.TxSignature, payment.Reason, note) {
		payment.MatchNote = &note
	}
}
