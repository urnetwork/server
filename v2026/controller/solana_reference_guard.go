package controller

// What keeps a Solana Pay payment on the intent that gave it its reference.
//
// A payment is matched to an intent by a reference among its account keys and
// memos (solanaReferenceCandidates), and three rules keep that match on the
// buyer's own intent:
//
//   - an account the transaction names in another role is not a candidate
//     (solanaTransactionRoleAccounts), and no intent is opened under a
//     well-known account (solanaValidIntentReference);
//   - an intent created after the payment was sent is not matched
//     (solanaReferenceCreatedBy): the buyer had the reference before paying;
//   - a payment naming more than one open intent credits none of them: it is
//     recorded for an operator and counted (solanaAmbiguousReferenceDecision).

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The payments that named more than one open intent, by the path that read
// them ("payment": the webhook's or the receiver leg's decision, "reference":
// the reconcile's reference leg). None is credited; each is an operator's.
var solanaReferenceAmbiguous = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "solana",
	Name:      "reference_ambiguous_total",
	Help:      "Decisions on USDC payments whose references name more than one open Solana Pay intent, credited to none and left for an operator, by path",
}, []string{"path"})

// The open intents' references the chain leg does not read: not a canonical
// public key, or a well-known account (solanaValidIntentReference).
var solanaChainReferencesSkipped = prometheus.NewCounter(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "solana",
	Name:      "chain_references_skipped_total",
	Help:      "Open Solana Pay intent references the reconcile's chain leg skipped because no wallet can carry them (not a canonical public key, or a well-known account)",
})

// Registers the counters with the default registry.
func init() {
	prometheus.MustRegister(solanaReferenceAmbiguous)
	prometheus.MustRegister(solanaChainReferencesSkipped)
}

// solanaReferenceCreatedBy is the latest creation time of an intent a payment
// sent at sentAt can have its reference from: sentAt plus the clock skew
// between our clock and the chain's. nil, for no bound, when the payment's
// time is not known.
func solanaReferenceCreatedBy(sentAt *time.Time) *time.Time {
	if sentAt == nil || sentAt.IsZero() {
		return nil
	}
	createdBy := sentAt.UTC().Add(solanaMemolessClockSkew)
	return &createdBy
}

// The match note of a payment whose references name more than one open
// intent.
func solanaAmbiguousReferenceNote(intents []*model.PaymentIntentSearchResult) string {
	references := []string{}
	for _, intent := range intents {
		references = append(references, intent.PaymentReference)
	}
	return fmt.Sprintf(
		"reference: ambiguous: the transaction names %d or more open intents (%s); none is credited",
		len(intents),
		strings.Join(references, ", "),
	)
}

// solanaAmbiguousReferenceDecision is the decision for a payment naming more
// than one open intent: recorded as no_intent for an operator, with the
// intents in its match note, and counted. Not matched by amount either.
func solanaAmbiguousReferenceDecision(
	transaction *SolanaTransaction,
	tokenAmountUsd float64,
	candidates []string,
	transactionTime *time.Time,
	intents []*model.PaymentIntentSearchResult,
) *solanaPaymentDecision {
	note := solanaAmbiguousReferenceNote(intents)
	solanaReferenceAmbiguous.WithLabelValues("payment").Inc()
	glog.Errorf("HeliusWebhook: transaction %s: %s; recording as unfulfilled\n", transaction.Signature, note)
	return &solanaPaymentDecision{
		action:      solanaPaymentActionRecord,
		skipMessage: "The payment names more than one payment intent",
		unfulfilled: &model.UnfulfilledSolanaPayment{
			TxSignature:         transaction.Signature,
			Reason:              model.SolanaUnfulfilledReasonNoIntent,
			TokenAmountUsd:      tokenAmountUsd,
			ReferenceCandidates: candidates,
			TransactionTime:     transactionTime,
			MatchNote:           &note,
		},
	}
}

// solanaStoredReferenceCandidates is the part of a recorded payment's
// reference candidates that can still name its intent. A record made before
// the candidates left out the accounts in other roles keeps every account
// key: the well-known accounts and the sender are taken out here. The sender's
// token account and other role accounts of such a record stay, which is why
// the reference leg also bounds the intent's creation by the payment's time
// (solanaReferenceCreatedBy) and credits no ambiguous match.
func solanaStoredReferenceCandidates(payment *model.UnfulfilledSolanaPayment) []string {
	wellKnown := solanaWellKnownAccounts()
	candidates := []string{}
	for _, candidate := range payment.ReferenceCandidates {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || wellKnown[candidate] || slices.Contains(candidates, candidate) {
			continue
		}
		if payment.SenderAccount != nil && candidate == *payment.SenderAccount {
			continue
		}
		candidates = append(candidates, candidate)
	}
	return candidates
}
