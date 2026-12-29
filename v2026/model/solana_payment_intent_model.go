package model

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The Solana subscription plans. These are recorded on the intent so the webhook can
// grant what was actually bought, instead of assuming.
const (
	SolanaPlanMonthly = "monthly"
	SolanaPlanYearly  = "yearly"
	// the welcome offer: a year at the tier's yearly price less the onboarding
	// discount, plus the 14-day trial, only while the network's offer is redeemable
	SolanaPlanYearlyOnboarding = "yearly_onboarding"
)

// CreateSolanaPaymentIntent records what the customer was QUOTED: the price shown to
// them, and the plan they picked.
//
// Without this the webhook had nothing to check an arriving payment against, so it
// hardcoded `>= 40 USDC` and always granted a year. The $5 monthly option on the site
// therefore took the money and delivered nothing (5 < 40, ignored as "no matching USDC
// payment"), while any payment of 40+ bought a year regardless of size.
func CreateSolanaPaymentIntent(
	reference string,
	expectedAmountUsd float64,
	subscriptionPlan string,
	session *session.ClientSession,
) (err error) {

	server.Tx(session.Ctx, func(tx server.PgTx) {

		// a failed insert raises, which ends the transaction at once. It used
		// to set the error result while the transaction went on to a commit
		// that server.Tx retried for a minute.
		tag := server.RaisePgResult(tx.Exec(
			session.Ctx,
			`
				INSERT INTO solana_payment_intent
				(payment_reference, network_id, expires_at, expected_amount_usd, subscription_plan)
				VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT DO NOTHING
			`,
			reference,
			session.ByJwt.NetworkId,
			server.NowUtc().Add(1*time.Hour),
			expectedAmountUsd,
			subscriptionPlan,
		))
		if tag.RowsAffected() == 0 {
			err = errors.New("payment_reference already exists")
			return
		}

	})

	return

}

/**
 * The Helius webhook returns an array of accounts
 * There is no indication which is the reference id, so we have to search them all
 */

type PaymentIntentSearchResult struct {
	NetworkId        *server.Id `json:"network_id"`
	PaymentReference string     `json:"payment_reference"`
	// what the customer was quoted, and what they picked. 0 / "" for intents created
	// before these were recorded: the webhook then falls back to the old behavior.
	ExpectedAmountUsd float64 `json:"expected_amount_usd"`
	SubscriptionPlan  string  `json:"subscription_plan"`
	// its client showed the buyer the refund code (shows_refund_code): the
	// intent has a refund secret, and its credit's sales notice names no
	// network
	ShowsRefundCode bool `json:"-"`
}

// SearchPaymentIntents is the open intent references name, when exactly one
// does: nil when none does, and nil when more than one does, which no caller
// may credit (SearchOpenPaymentIntentsInConn).
func SearchPaymentIntents(
	references []string,
	session *session.ClientSession,
) (*PaymentIntentSearchResult, error) {
	return SearchPaymentIntentsInConn(nil, references, session)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func SearchPaymentIntentsInConn(connOwner server.PgConn,
	references []string,
	session *session.ClientSession,
) (*PaymentIntentSearchResult, error) {
	intents, err := SearchOpenPaymentIntentsInConn(connOwner, references, nil, session)
	if err != nil || len(intents) != 1 {
		return nil, err
	}
	return intents[0], nil
}

// The most open intents SearchOpenPaymentIntentsInConn returns: two tell an
// ambiguous payment from one that names a single intent.
const SolanaReferenceSearchLimit = 2

// SearchOpenPaymentIntentsInConn returns the open intents whose reference is
// one of references, at most SolanaReferenceSearchLimit, in reference order.
// More than one is an ambiguous payment: the caller credits none of them.
//
// createdBy, when set, leaves out an intent created after it: a payment's
// reference comes from its intent, so an intent made after the payment was
// sent did not give it (the caller passes the on-chain time plus the clock
// skew). nil for no bound, when the payment's time is not known.
func SearchOpenPaymentIntentsInConn(connOwner server.PgConn,
	references []string,
	createdBy *time.Time,
	session *session.ClientSession,
) ([]*PaymentIntentSearchResult, error) {

	intents := []*PaymentIntentSearchResult{}
	if len(references) == 0 {
		return intents, nil
	}

	server.TxInConn(session.Ctx, connOwner, func(tx server.PgTx) {

		result, err := tx.Query(
			session.Ctx,
			`
			SELECT payment_reference, network_id, expected_amount_usd, subscription_plan, refund_secret IS NOT NULL
		    FROM solana_payment_intent
		    WHERE tx_signature IS NULL
		      AND payment_reference = ANY($1)
		      AND ($2::timestamp IS NULL OR created_at <= $2::timestamp)
		    ORDER BY payment_reference
		    LIMIT $3
			`,
			references,
			createdBy,
			SolanaReferenceSearchLimit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				paymentIntent := &PaymentIntentSearchResult{}
				server.Raise(result.Scan(
					&paymentIntent.PaymentReference,
					&paymentIntent.NetworkId,
					&paymentIntent.ExpectedAmountUsd,
					&paymentIntent.SubscriptionPlan,
					&paymentIntent.ShowsRefundCode,
				))
				intents = append(intents, paymentIntent)
			}
		})
	})

	return intents, nil

}

// MarkPaymentIntentCompletedInTx consumes the intent. completed = false means the
// intent was already consumed (or never existed) -- the caller must NOT credit.
//
// The `tx_signature IS NULL` predicate is the concurrency gate: two deliveries of
// the same transaction both set the SAME signature, so the unique index on
// tx_signature never fires. Under READ COMMITTED the second UPDATE blocks on the
// row lock, re-evaluates the predicate after the first commits, and affects zero
// rows -- exactly one delivery wins the credit.
func MarkPaymentIntentCompletedInTx(
	tx server.PgTx,
	reference string,
	signature string,
	session *session.ClientSession,
) (completed bool, err error) {
	// a failed update aborts the caller's transaction, so it raises rather
	// than leave the credit path to commit a rollback
	tag := server.RaisePgResult(tx.Exec(
		session.Ctx,
		`
		UPDATE solana_payment_intent
		SET tx_signature = $1
		WHERE payment_reference = $2
		  AND tx_signature IS NULL
		`,
		signature,
		reference,
	))
	return tag.RowsAffected() != 0, nil
}

func MarkPaymentIntentCompleted(
	reference string,
	signature string,
	session *session.ClientSession,
) (completed bool, err error) {

	server.Tx(session.Ctx, func(tx server.PgTx) {
		completed, err = MarkPaymentIntentCompletedInTx(tx, reference, signature, session)
	})

	return

}

// IsSolanaPaymentCompleted reports whether a transaction signature has already
// consumed an intent -- i.e. this exact on-chain payment has already been credited.
// The webhook uses it to tell a REDELIVERY of a credited payment (nothing to do)
// apart from a payment that never matched an intent (record it for an operator).
func IsSolanaPaymentCompleted(
	ctx context.Context,
	signature string,
) (completed bool) {
	return IsSolanaPaymentCompletedInConn(nil, ctx, signature)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func IsSolanaPaymentCompletedInConn(connOwner server.PgConn,
	ctx context.Context,
	signature string,
) (completed bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT 1 FROM solana_payment_intent
			WHERE tx_signature = $1
			`,
			signature,
		)
		server.WithPgResult(result, err, func() {
			completed = result.Next()
		})
	})
	return
}

// The reasons a received payment could not be fulfilled -- see
// RecordUnfulfilledSolanaPayment.
const (
	SolanaUnfulfilledReasonNoIntent  = "no_intent"
	SolanaUnfulfilledReasonUnderpaid = "underpaid"
)

// UnfulfilledSolanaPayment records a USDC payment that arrived at one of our
// receiving addresses but bought nothing: either no open intent matched any of
// the transaction's account keys (a late payment whose intent was already swept,
// or an unknown reference), or the amount was under the quote. The money moved
// on-chain and Helius is acked 200 either way (it never re-examines a delivered
// tx), so this row is the operator-visible record with enough detail to repair
// by hand.
type UnfulfilledSolanaPayment struct {
	TxSignature    string
	Reason         string
	TokenAmountUsd float64
	// what the payment was checked against, when an intent matched (underpaid)
	ExpectedAmountUsd *float64
	PaymentReference  *string
	NetworkId         *server.Id
	// the account keys the reference was searched among, when none matched
	ReferenceCandidates []string
	// the on-chain timestamp, when the webhook carried one
	TransactionTime *time.Time
	// the wallet that sent the payment, when it was a single transfer
	SenderAccount *string
	// why a payment without a reference was not matched by its amount, with
	// the candidate intents, for support to credit by hand
	MatchNote *string
	// when it was recorded; set by GetUnfulfilledSolanaPaymentInTx and by the
	// reconcile legs' reads (ListUnfulfilledSolanaPaymentsNewestInConn,
	// ListUnfulfilledSolanaPaymentsSentBetweenInConn)
	RecordTime time.Time
}

// RecordUnfulfilledSolanaPayment writes the row. Idempotent on the tx signature
// (ON CONFLICT DO NOTHING), so a Helius redelivery does not duplicate it. Never
// raises: recording must not turn an acked payment into a retry loop.
func RecordUnfulfilledSolanaPayment(
	ctx context.Context,
	payment *UnfulfilledSolanaPayment,
) (err error) {
	return RecordUnfulfilledSolanaPaymentInConn(nil, ctx, payment)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func RecordUnfulfilledSolanaPaymentInConn(
	connOwner server.PgConn,
	ctx context.Context,
	payment *UnfulfilledSolanaPayment,
) (err error) {

	var referenceCandidates *string
	if 0 < len(payment.ReferenceCandidates) {
		candidatesJson, jsonErr := json.Marshal(payment.ReferenceCandidates)
		if jsonErr == nil {
			candidatesJsonStr := string(candidatesJson)
			referenceCandidates = &candidatesJsonStr
		}
	}

	// a failed insert raises, which ends the transaction at once; the error
	// result is always nil. It used to be assigned to the result while the
	// transaction went on to a commit that server.Tx retried for a minute.
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO solana_unfulfilled_payment
			(tx_signature, reason, token_amount_usd, expected_amount_usd,
			 payment_reference, network_id, reference_candidates, transaction_time,
			 sender_account, match_note)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			ON CONFLICT DO NOTHING
			`,
			payment.TxSignature,
			payment.Reason,
			payment.TokenAmountUsd,
			payment.ExpectedAmountUsd,
			payment.PaymentReference,
			payment.NetworkId,
			referenceCandidates,
			payment.TransactionTime,
			payment.SenderAccount,
			payment.MatchNote,
		))
	})

	return
}

// ListUnfulfilledSolanaPayments returns recorded payments with the given
// reason, oldest first, with the reference candidates decoded -- the shape the
// reconciler sweeps: a no_intent payment whose reference NOW resolves to an
// open intent can be credited after all.
func ListUnfulfilledSolanaPayments(
	ctx context.Context,
	reason string,
	limit int,
) []*UnfulfilledSolanaPayment {
	return ListUnfulfilledSolanaPaymentsInConn(nil, ctx, reason, limit)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func ListUnfulfilledSolanaPaymentsInConn(connOwner server.PgConn,
	ctx context.Context,
	reason string,
	limit int,
) []*UnfulfilledSolanaPayment {
	payments := []*UnfulfilledSolanaPayment{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT tx_signature, token_amount_usd, expected_amount_usd,
			       payment_reference, network_id, reference_candidates
			FROM solana_unfulfilled_payment
			WHERE reason = $1
			ORDER BY record_time ASC
			LIMIT $2
			`,
			reason,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				payment := &UnfulfilledSolanaPayment{
					Reason: reason,
				}
				var referenceCandidates *string
				server.Raise(result.Scan(
					&payment.TxSignature,
					&payment.TokenAmountUsd,
					&payment.ExpectedAmountUsd,
					&payment.PaymentReference,
					&payment.NetworkId,
					&referenceCandidates,
				))
				if referenceCandidates != nil {
					json.Unmarshal([]byte(*referenceCandidates), &payment.ReferenceCandidates)
				}
				payments = append(payments, payment)
			}
		})
	})
	return payments
}

// ListUnfulfilledSolanaPaymentsSentBetweenInConn lists the recorded payments
// of reason sent (on-chain time) in [minTransactionTime, maxTransactionTime]
// that moved at least minAmountUsd, newest first, at most limit, each with
// its signature, amount, on-chain time, record time and match note: the
// payments the reconcile's amount leg matches by their exact amount. A record
// without an on-chain time is never listed. Reuse the caller's PostgreSQL
// session; nil selects the outer acquisition boundary.
func ListUnfulfilledSolanaPaymentsSentBetweenInConn(
	connOwner server.PgConn,
	ctx context.Context,
	reason string,
	minTransactionTime time.Time,
	maxTransactionTime time.Time,
	minAmountUsd float64,
	limit int,
) []*UnfulfilledSolanaPayment {
	payments := []*UnfulfilledSolanaPayment{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT tx_signature, token_amount_usd, transaction_time, record_time, match_note
			FROM solana_unfulfilled_payment
			WHERE reason = $1
			  AND $2 <= transaction_time
			  AND transaction_time <= $3
			  AND $4 <= token_amount_usd
			ORDER BY transaction_time DESC, tx_signature
			LIMIT $5
			`,
			reason,
			minTransactionTime,
			maxTransactionTime,
			minAmountUsd,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				payment := &UnfulfilledSolanaPayment{
					Reason: reason,
				}
				server.Raise(result.Scan(
					&payment.TxSignature,
					&payment.TokenAmountUsd,
					&payment.TransactionTime,
					&payment.RecordTime,
					&payment.MatchNote,
				))
				payments = append(payments, payment)
			}
		})
	})
	return payments
}

// Where a newest-first read of recorded payments goes on: after the payment
// recorded at RecordTime with TxSignature.
type UnfulfilledSolanaPaymentCursor struct {
	RecordTime  time.Time
	TxSignature string
}

// ListUnfulfilledSolanaPaymentsNewestInConn lists one page of the recorded
// payments of reason that moved at least minAmountUsd, newest recorded first,
// at most limit, after before (nil starts at the newest), each with every
// column the reconcile's reference leg reads: the signature, the amounts, the
// reference, the network, the reference candidates, the on-chain time, the
// match note and the record time. The next page starts after the last
// payment of this one. Reuse the caller's PostgreSQL session; nil selects the
// outer acquisition boundary.
func ListUnfulfilledSolanaPaymentsNewestInConn(
	connOwner server.PgConn,
	ctx context.Context,
	reason string,
	minAmountUsd float64,
	before *UnfulfilledSolanaPaymentCursor,
	limit int,
) []*UnfulfilledSolanaPayment {
	payments := []*UnfulfilledSolanaPayment{}
	// with no cursor, every record is before the end of time
	beforeRecordTime := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	beforeSignature := ""
	if before != nil {
		beforeRecordTime = before.RecordTime
		beforeSignature = before.TxSignature
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT tx_signature, token_amount_usd, expected_amount_usd,
			       payment_reference, network_id, reference_candidates,
			       transaction_time, match_note, record_time, sender_account
			FROM solana_unfulfilled_payment
			WHERE reason = $1
			  AND $2 <= token_amount_usd
			  AND (record_time < $3 OR (record_time = $3 AND $4 <> '' AND tx_signature < $4))
			ORDER BY record_time DESC, tx_signature DESC
			LIMIT $5
			`,
			reason,
			minAmountUsd,
			beforeRecordTime,
			beforeSignature,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				payment := &UnfulfilledSolanaPayment{
					Reason: reason,
				}
				var referenceCandidates *string
				server.Raise(result.Scan(
					&payment.TxSignature,
					&payment.TokenAmountUsd,
					&payment.ExpectedAmountUsd,
					&payment.PaymentReference,
					&payment.NetworkId,
					&referenceCandidates,
					&payment.TransactionTime,
					&payment.MatchNote,
					&payment.RecordTime,
					&payment.SenderAccount,
				))
				if referenceCandidates != nil {
					json.Unmarshal([]byte(*referenceCandidates), &payment.ReferenceCandidates)
				}
				payments = append(payments, payment)
			}
		})
	})
	return payments
}

// SetUnfulfilledSolanaPaymentNoteInConn replaces the match note of the
// recorded payment of reason with txSignature, when it is another note:
// why the reconcile, looking at it again, still did not credit it. updated =
// false when there is no such record or its note is already that. Reuse the
// caller's PostgreSQL session; nil selects the outer acquisition boundary.
func SetUnfulfilledSolanaPaymentNoteInConn(
	connOwner server.PgConn,
	ctx context.Context,
	txSignature string,
	reason string,
	note string,
) (updated bool) {
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE solana_unfulfilled_payment
			SET match_note = $3
			WHERE tx_signature = $1
			  AND reason = $2
			  AND match_note IS DISTINCT FROM $3
			`,
			txSignature,
			reason,
			note,
		))
		updated = tag.RowsAffected() == 1
	})
	return
}

// RemoveUnfulfilledSolanaPayment clears a recorded payment once it is no
// longer unfulfilled (the reconciler credited it, or found it already
// credited by a redelivery).
func RemoveUnfulfilledSolanaPayment(
	ctx context.Context,
	txSignature string,
) (err error) {
	return RemoveUnfulfilledSolanaPaymentInConn(nil, ctx, txSignature)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func RemoveUnfulfilledSolanaPaymentInConn(connOwner server.PgConn,
	ctx context.Context,
	txSignature string,
) (err error) {
	// a failed delete raises, which ends the transaction at once; the error
	// result is always nil
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM solana_unfulfilled_payment
			WHERE tx_signature = $1
			`,
			txSignature,
		))
	})
	return
}

// RemoveUnfulfilledSolanaPaymentInTx clears a recorded payment of the given
// reason in the caller's transaction: an operator's credit of it (controller
// CryptoOperatorCommitUsdcCredit) resolves the record in the credit's own
// transaction. removed = false when no such record is there; the caller then
// rolls the credit back.
func RemoveUnfulfilledSolanaPaymentInTx(
	tx server.PgTx,
	ctx context.Context,
	txSignature string,
	reason string,
) (removed bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
		DELETE FROM solana_unfulfilled_payment
		WHERE tx_signature = $1 AND reason = $2
		`,
		txSignature,
		reason,
	))
	return tag.RowsAffected() == 1
}

// GetUnfulfilledSolanaPaymentInTx reads one recorded payment by signature in
// the caller's transaction, with every column; nil when there is none.
func GetUnfulfilledSolanaPaymentInTx(
	tx server.PgTx,
	ctx context.Context,
	txSignature string,
) (payment *UnfulfilledSolanaPayment) {
	result, err := tx.Query(
		ctx,
		`
		SELECT reason, token_amount_usd, expected_amount_usd,
		       payment_reference, network_id, reference_candidates,
		       transaction_time, sender_account, match_note, record_time
		FROM solana_unfulfilled_payment
		WHERE tx_signature = $1
		`,
		txSignature,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			payment = &UnfulfilledSolanaPayment{
				TxSignature: txSignature,
			}
			var referenceCandidates *string
			server.Raise(result.Scan(
				&payment.Reason,
				&payment.TokenAmountUsd,
				&payment.ExpectedAmountUsd,
				&payment.PaymentReference,
				&payment.NetworkId,
				&referenceCandidates,
				&payment.TransactionTime,
				&payment.SenderAccount,
				&payment.MatchNote,
				&payment.RecordTime,
			))
			if referenceCandidates != nil {
				json.Unmarshal([]byte(*referenceCandidates), &payment.ReferenceCandidates)
			}
		}
	})
	return
}

// SolanaSignatureCredits counts the records that name a transaction signature
// as the payment of something already granted.
type SolanaSignatureCredits struct {
	// the Solana Pay intents it consumed (tx_signature is unique, so at most
	// one): every webhook, reconcile and crypto invoice credit sets it, and
	// the retention unlink keeps it
	IntentCount int
	// the solana and x402 renewals keyed by it: the Solana credits of
	// 2025-09-06 to 2025-09-09, and an x402 Pro grant's settle transaction
	RenewalCount int
	// the balances bought with it (purchase_token): an x402 data grant
	BalanceCount int
}

// Credited reports whether any record names the signature.
func (self *SolanaSignatureCredits) Credited() bool {
	return 0 < self.IntentCount || 0 < self.RenewalCount || 0 < self.BalanceCount
}

// GetSolanaSignatureCreditsInTx counts, in the caller's transaction, where a
// transaction signature is already credited.
func GetSolanaSignatureCreditsInTx(
	tx server.PgTx,
	ctx context.Context,
	signature string,
) *SolanaSignatureCredits {
	credits := &SolanaSignatureCredits{}
	server.Raise(tx.QueryRow(
		ctx,
		`
		SELECT
			(SELECT count(*) FROM solana_payment_intent WHERE tx_signature = $1),
			(SELECT count(*) FROM subscription_renewal WHERE market = ANY($2) AND transaction_id = $1),
			(SELECT count(*) FROM transfer_balance WHERE purchase_token = $1)
		`,
		signature,
		[]string{SubscriptionMarketSolana, SubscriptionMarketX402},
	).Scan(&credits.IntentCount, &credits.RenewalCount, &credits.BalanceCount))
	return credits
}

// GetSolanaPaymentIntentSignature returns the tx signature a completed intent
// was consumed by. ok = false means the intent does not exist or is still
// open. The reconciler uses this to re-verify credited payments on-chain.
func GetSolanaPaymentIntentSignature(
	ctx context.Context,
	reference string,
) (signature string, ok bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT tx_signature FROM solana_payment_intent
			WHERE payment_reference = $1
			  AND tx_signature IS NOT NULL
			`,
			reference,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&signature))
				ok = true
			}
		})
	})
	return
}

// GetSolanaPaymentIntentCompletion returns the immutable local owner and chain
// signature of a consumed intent. Reconciliation uses both fields before a
// provider verdict can repair entitlement metadata; a valid signature owned
// by a different network is never authority for this renewal.
func GetSolanaPaymentIntentCompletion(
	ctx context.Context,
	reference string,
) (networkId server.Id, signature string, ok bool) {
	return GetSolanaPaymentIntentCompletionInConn(nil, ctx, reference)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetSolanaPaymentIntentCompletionInConn(connOwner server.PgConn,
	ctx context.Context,
	reference string,
) (networkId server.Id, signature string, ok bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT network_id, tx_signature
			FROM solana_payment_intent
			WHERE payment_reference = $1
			  AND tx_signature IS NOT NULL
			`,
			reference,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				// a USDC data code bought without a network has no owner for a
				// renewal: not a completion this lookup reports
				var owner *server.Id
				server.Raise(result.Scan(&owner, &signature))
				if owner != nil {
					networkId = *owner
					ok = true
				}
			}
		})
	})
	return
}

// GetUnfulfilledSolanaPayment reads one recorded payment back by signature.
func GetUnfulfilledSolanaPayment(
	ctx context.Context,
	txSignature string,
) (payment *UnfulfilledSolanaPayment, returnErr error) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT reason, token_amount_usd, expected_amount_usd,
			       payment_reference, network_id, sender_account, match_note
			FROM solana_unfulfilled_payment
			WHERE tx_signature = $1
			`,
			txSignature,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				payment = &UnfulfilledSolanaPayment{
					TxSignature: txSignature,
				}
				server.Raise(result.Scan(
					&payment.Reason,
					&payment.TokenAmountUsd,
					&payment.ExpectedAmountUsd,
					&payment.PaymentReference,
					&payment.NetworkId,
					&payment.SenderAccount,
					&payment.MatchNote,
				))
			} else {
				returnErr = errors.New("Unfulfilled payment not found.")
			}
		})
	})
	return
}

// CleanupExpiredPaymentIntents deletes the unpaid intents whose unique amount's
// hold ran out before now: an intent is kept until its expiry plus
// SolanaUniqueAmountHold, as long as no other quote can take its amount, so a
// late payment still finds it, by the reference it names or by its unique
// amount, and is credited (owner, December 2026: "Keep them 30 days"). It used
// to be deleted an hour past its expiry, and a payment that came later was
// recorded no_intent, credited by nothing. A paid intent is never deleted.
//
// An intent linked from a crypto payment invoice (USDC on the generic API) is
// also kept while the invoice is: re-quoting the invoice extends its intent,
// and a late payment must still find it (mmm/ZCASH-CONTRACT.md §3.13.11). It
// is swept once the invoice's retention unlink has run and its hold has run
// out.
func CleanupExpiredPaymentIntents(
	ctx context.Context,
	now time.Time,
) (err error) {

	server.MaintenanceTx(ctx, func(tx server.PgTx) {

		_, err = tx.Exec(
			ctx,
			`
			DELETE FROM solana_payment_intent
			WHERE expires_at < $1
			  AND tx_signature IS NULL
			  AND NOT EXISTS (
				SELECT 1 FROM crypto_payment_intent invoice
				WHERE invoice.solana_reference = solana_payment_intent.payment_reference
				  AND invoice.unlinked_at IS NULL
			  )
			`,
			now.Add(-SolanaUniqueAmountHold),
		)
		server.Raise(err)

	})

	return

}

// CreateSolanaPaymentIntentForNetwork records a quote for a network that is
// not the caller's: the buy-data page sells USDC data packs to a NAMED network
// with no sign-in (controller.PayDataSolanaIntent). subscriptionPlan carries the
// data item id ("data_1tib") there, which is how the webhook tells a data pack
// from a plan when it credits. The expiry is the caller's: a payment sent by
// hand takes longer than a wallet flow.
func CreateSolanaPaymentIntentForNetwork(
	ctx context.Context,
	reference string,
	networkId server.Id,
	expectedAmountUsd float64,
	subscriptionPlan string,
	expiresAt time.Time,
) (err error) {
	server.Tx(ctx, func(tx server.PgTx) {
		// a failed insert raises, which ends the transaction at once
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO solana_payment_intent
				(payment_reference, network_id, expires_at, expected_amount_usd, subscription_plan)
				VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT DO NOTHING
			`,
			reference,
			networkId,
			expiresAt,
			expectedAmountUsd,
			subscriptionPlan,
		))
		if tag.RowsAffected() == 0 {
			err = errors.New("payment_reference already exists")
			return
		}
	})
	return
}

// SolanaPaymentIntent is one intent row, open or consumed.
type SolanaPaymentIntent struct {
	PaymentReference string
	// the zero id when the intent has no network: a USDC data code bought
	// without one (network_id is NULL until the code is redeemed). Every
	// reader treats it as no network, which matches no caller and no admin.
	NetworkId         server.Id
	ExpectedAmountUsd float64
	SubscriptionPlan  string
	CreatedAt         time.Time
	ExpiresAt         *time.Time
	// set once the intent was consumed by an on-chain payment
	TxSignature *string
	// the refund secret until the intent is unlinked, and the refund hash the
	// unlink keeps in its place (crypto_payment_refund_model.go); both nil
	// for an intent whose client did not show a refund code
	// (shows_refund_code) or made before refund codes, and for a USDC
	// invoice's, whose invoice holds them
	RefundSecret []byte
	RefundHash   []byte
	// why the crypto invoice the intent is linked from (USDC on the generic
	// crypto API) cannot take a credit by amount alone, one of the
	// SolanaInvoiceHold values; "" when it can, or when no invoice links the
	// intent. Only ListSolanaPaymentIntentsByAmountMicro reads it.
	InvoiceHold string
}

// Why a Solana Pay intent's crypto invoice cannot take a credit by amount
// alone (SolanaPaymentIntent.InvoiceHold): it is credited already, an
// operator voided it, it was refunded, or a payment to it is held for
// sanctions screening. Each reads in a match note after "its crypto invoice
// is".
const (
	SolanaInvoiceHoldCredited  = "credited"
	SolanaInvoiceHoldVoided    = "voided"
	SolanaInvoiceHoldRefunded  = "refunded"
	SolanaInvoiceHoldScreening = "held for sanctions screening"
)

// GetSolanaPaymentIntent reads one intent back by reference, consumed or not.
// nil when there is none (or it was swept after expiring).
func GetSolanaPaymentIntent(
	ctx context.Context,
	reference string,
) (intent *SolanaPaymentIntent) {
	server.Db(ctx, func(conn server.PgConn) {
		intent = getSolanaPaymentIntent(ctx, conn, reference)
	})
	return
}

// GetSolanaPaymentIntentInTx is GetSolanaPaymentIntent in the caller's
// transaction.
func GetSolanaPaymentIntentInTx(
	tx server.PgTx,
	ctx context.Context,
	reference string,
) *SolanaPaymentIntent {
	return getSolanaPaymentIntent(ctx, tx, reference)
}

func getSolanaPaymentIntent(
	ctx context.Context,
	query server.PgCanQuery,
	reference string,
) (intent *SolanaPaymentIntent) {
	result, err := query.Query(
		ctx,
		`
		SELECT
			payment_reference,
			network_id,
			expected_amount_usd,
			subscription_plan,
			created_at,
			expires_at,
			tx_signature,
			refund_secret,
			refund_hash
		FROM solana_payment_intent
		WHERE payment_reference = $1
		`,
		reference,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			intent = &SolanaPaymentIntent{}
			var networkId *server.Id
			var expectedAmountUsd *float64
			var subscriptionPlan *string
			server.Raise(result.Scan(
				&intent.PaymentReference,
				&networkId,
				&expectedAmountUsd,
				&subscriptionPlan,
				&intent.CreatedAt,
				&intent.ExpiresAt,
				&intent.TxSignature,
				&intent.RefundSecret,
				&intent.RefundHash,
			))
			if networkId != nil {
				intent.NetworkId = *networkId
			}
			if expectedAmountUsd != nil {
				intent.ExpectedAmountUsd = *expectedAmountUsd
			}
			if subscriptionPlan != nil {
				intent.SubscriptionPlan = *subscriptionPlan
			}
		}
	})
	return
}

// Unique quote amounts for memo-less payments.
//
// A buyer whose wallet cannot add a memo sends the quoted amount with no
// reference. To identify the intent from the amount alone, every new quote is
// the price plus a sub-cent suffix of 1 to SolanaUniqueAmountMaxSuffixMicro
// micro-USDC (USDC has 6 decimals), and that exact amount is reserved for the
// intent in solana_payment_amount_reservation until the intent's expiry plus
// SolanaUniqueAmountHold. No two intents hold the same amount at once, and an
// amount is not quoted again until a late payment of the previous quote is
// implausible. When no suffix is free the quote is the plain price and the
// intent matches by reference only, as before.
const (
	SolanaUsdcMicroPerUsd = 1_000_000
	// the suffix stays under a cent
	SolanaUniqueAmountMaxSuffixMicro = 9_999
	// how long an amount stays reserved after its intent expires
	SolanaUniqueAmountHold = 30 * 24 * time.Hour
	// random suffixes tried before quoting the plain price
	solanaUniqueAmountAttempts = 32
)

// SolanaUsdToMicro is the exact micro-USDC of a usd amount. Rounded, so float
// dust in a quote or a chain-reported token amount never shifts it.
func SolanaUsdToMicro(amountUsd float64) int64 {
	return int64(math.Round(amountUsd * SolanaUsdcMicroPerUsd))
}

// SolanaMicroToUsd is the usd amount of exact micro-USDC.
func SolanaMicroToUsd(amountMicro int64) float64 {
	return float64(amountMicro) / SolanaUsdcMicroPerUsd
}

// SolanaUniqueAmountMicro is the quote for a price with a suffix. ok = false
// for a suffix out of range or a non-positive price.
func SolanaUniqueAmountMicro(priceUsd float64, suffixMicro int64) (amountMicro int64, ok bool) {
	if priceUsd <= 0 || suffixMicro < 1 || SolanaUniqueAmountMaxSuffixMicro < suffixMicro {
		return 0, false
	}
	return SolanaUsdToMicro(priceUsd) + suffixMicro, true
}

// CreateSolanaPaymentIntentWithUniqueAmount records a quote of priceUsd plus a
// reserved suffix and returns the amount the buyer must send. pickSuffixMicro
// returns a candidate suffix in [1, SolanaUniqueAmountMaxSuffixMicro]; it is
// injected so tests are deterministic.
//
// The intent row is inserted first, so a duplicate reference reserves nothing.
// A reservation is taken only when the amount is free or its previous hold has
// lapsed (ON CONFLICT ... WHERE reserved_until < now): the primary key on the
// amount makes concurrent quotes of the same amount exclusive. With no free
// suffix after solanaUniqueAmountAttempts tries the intent keeps the plain
// price and no expected_amount_micro, so it can only match by reference.
//
// created_at is set here from the same clock as expires_at: the memo-less
// match compares the on-chain time against both.
func CreateSolanaPaymentIntentWithUniqueAmount(
	ctx context.Context,
	reference string,
	networkId server.Id,
	priceUsd float64,
	subscriptionPlan string,
	expiresAt time.Time,
	pickSuffixMicro func() int64,
) (amountUsd float64, err error) {
	return CreateSolanaPaymentIntentWithRefundSecret(ctx, reference, networkId, priceUsd, subscriptionPlan, expiresAt, pickSuffixMicro, "", nil)
}

// CreateSolanaPaymentIntentWithRefundSecret is
// CreateSolanaPaymentIntentWithUniqueAmount with, in the same transaction, the
// evidence of the plan's price tier (json, controller.PriceTierEvidence; ""
// for nothing) and the intent's refund secret (crypto_payment_refund_model.go;
// nil for none), which its credit replaces with its refund hash.
func CreateSolanaPaymentIntentWithRefundSecret(
	ctx context.Context,
	reference string,
	networkId server.Id,
	priceUsd float64,
	subscriptionPlan string,
	expiresAt time.Time,
	pickSuffixMicro func() int64,
	priceTierEvidenceJson string,
	refundSecret []byte,
) (amountUsd float64, err error) {
	server.Tx(ctx, func(tx server.PgTx) {
		amountUsd, err = CreateSolanaPaymentIntentWithUniqueAmountInTx(
			tx,
			ctx,
			reference,
			&networkId,
			priceUsd,
			subscriptionPlan,
			expiresAt,
			pickSuffixMicro,
		)
		if err != nil {
			return
		}
		if priceTierEvidenceJson != "" {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE solana_payment_intent
					SET price_tier_evidence = $2::jsonb
					WHERE payment_reference = $1
				`,
				reference,
				priceTierEvidenceJson,
			))
		}
		if refundSecret != nil {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE solana_payment_intent
					SET refund_secret = $2
					WHERE payment_reference = $1
				`,
				reference,
				refundSecret,
			))
		}
	})
	if err != nil {
		return 0, err
	}
	return amountUsd, nil
}

// CreateSolanaPlanPaymentIntentWithUniqueAmount is
// CreateSolanaPaymentIntentWithUniqueAmount for a plan the server priced at a
// regional tier: the intent keeps what decided the tier (json,
// controller.PriceTierEvidence; "" for nothing) in the same transaction.
func CreateSolanaPlanPaymentIntentWithUniqueAmount(
	ctx context.Context,
	reference string,
	networkId server.Id,
	priceUsd float64,
	subscriptionPlan string,
	expiresAt time.Time,
	pickSuffixMicro func() int64,
	priceTierEvidenceJson string,
) (amountUsd float64, err error) {
	return CreateSolanaPaymentIntentWithRefundSecret(ctx, reference, networkId, priceUsd, subscriptionPlan, expiresAt, pickSuffixMicro, priceTierEvidenceJson, nil)
}

// CreateSolanaPaymentIntentWithUniqueAmountInTx is
// CreateSolanaPaymentIntentWithUniqueAmount in the caller's transaction.
// networkId is nil for a USDC data code bought without a network: the crypto
// invoice linked to the intent delivers it (CreateLinkedSolanaCryptoPaymentIntent).
func CreateSolanaPaymentIntentWithUniqueAmountInTx(
	tx server.PgTx,
	ctx context.Context,
	reference string,
	networkId *server.Id,
	priceUsd float64,
	subscriptionPlan string,
	expiresAt time.Time,
	pickSuffixMicro func() int64,
) (amountUsd float64, err error) {
	now := server.NowUtc()
	// a failed statement raises, which ends the transaction at once. Each
	// used to set the error result while the transaction went on to a
	// commit that server.Tx retried for a minute.
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO solana_payment_intent
			(payment_reference, network_id, created_at, expires_at, expected_amount_usd, subscription_plan)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT DO NOTHING
		`,
		reference,
		networkId,
		now,
		expiresAt,
		priceUsd,
		subscriptionPlan,
	))
	if tag.RowsAffected() == 0 {
		return 0, errors.New("payment_reference already exists")
	}
	amountUsd = priceUsd

	for range solanaUniqueAmountAttempts {
		amountMicro, ok := SolanaUniqueAmountMicro(priceUsd, pickSuffixMicro())
		if !ok {
			continue
		}
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO solana_payment_amount_reservation
				(amount_micro, payment_reference, reserved_until)
				VALUES ($1, $2, $3)
				ON CONFLICT (amount_micro) DO UPDATE
				SET payment_reference = EXCLUDED.payment_reference,
					reserved_until = EXCLUDED.reserved_until
				WHERE solana_payment_amount_reservation.reserved_until < $4
			`,
			amountMicro,
			reference,
			expiresAt.Add(SolanaUniqueAmountHold),
			now,
		))
		if tag.RowsAffected() == 0 {
			// held by another quote
			continue
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE solana_payment_intent
				SET expected_amount_usd = $2,
					expected_amount_micro = $3
				WHERE payment_reference = $1
			`,
			reference,
			SolanaMicroToUsd(amountMicro),
			amountMicro,
		))
		return SolanaMicroToUsd(amountMicro), nil
	}
	return amountUsd, nil
}

// CreateLinkedSolanaCryptoPaymentIntent records a USDC invoice of the generic
// crypto API: the Solana Pay intent the Helius webhook matches (reference,
// unique amount, plan or data item) and the crypto invoice linked to it, in
// one transaction. The invoice's amount is the Solana quote in micro-USDC.
// The webhook's credit of the Solana intent goes through the invoice's
// credit (controller cryptoCreditIntentInConn).
func CreateLinkedSolanaCryptoPaymentIntent(
	ctx context.Context,
	intent *CryptoPaymentIntent,
	priceUsd float64,
	pickSuffixMicro func() int64,
) (returnErr error) {
	_, returnErr = CreateLinkedSolanaCryptoPaymentIntentOrReuse(ctx, intent, priceUsd, pickSuffixMicro, nil)
	return
}

// CreateLinkedSolanaCryptoPaymentIntent for a purchase that hands out its open
// invoice again (reuse; nil for none). Its invoice holds the purchase's reuse
// slot (purchase_reuse_schema.go), and the look for the open invoice is
// repeated in the insert's transaction, then read committed: of two copies of
// one purchase that both looked before either inserted, one insert conflicts
// on the slot, and that copy gets the other's invoice (open), rolling back its
// Solana intent and the amount it reserved
// (CreateCryptoPaymentIntentWithAddressOrReuse).
func CreateLinkedSolanaCryptoPaymentIntentOrReuse(
	ctx context.Context,
	intent *CryptoPaymentIntent,
	priceUsd float64,
	pickSuffixMicro func() int64,
	reuse *CryptoPaymentIntentReuse,
) (open *CryptoPaymentIntent, returnErr error) {
	if intent.SolanaReference == nil {
		return nil, errors.New("a linked USDC invoice needs a Solana reference")
	}
	intent.Reusable = reuse != nil
	options := []any{}
	if reuse != nil {
		// a look after the conflict sees the invoice that took the slot
		options = append(options, server.TxReadCommitted)
	}
	var opened *CryptoPaymentIntent
	open, err := recordCryptoPurchaseOrReuse(ctx, reuse, func() {
		server.Tx(ctx, func(tx server.PgTx) {
			opened = nil
			returnErr = nil
			if reuse != nil {
				if opened = openOrReleaseCryptoPurchaseReuseInTx(tx, ctx, reuse); opened != nil {
					return
				}
			}
			amountUsd, err := CreateSolanaPaymentIntentWithUniqueAmountInTx(
				tx,
				ctx,
				*intent.SolanaReference,
				intent.NetworkId,
				priceUsd,
				intent.Item,
				intent.ExpiresAt,
				pickSuffixMicro,
			)
			if err != nil {
				returnErr = err
				return
			}
			intent.AmountAtomic = SolanaUsdToMicro(amountUsd)
			if reuse != nil && cryptoPurchaseReuseBeforeInsert != nil {
				cryptoPurchaseReuseBeforeInsert()
			}
			if !CreateCryptoPaymentIntentInTx(tx, ctx, intent) {
				server.Raise(errCryptoPurchaseReuseTaken)
			}
		}, options...)
	})
	if err != nil {
		return nil, err
	}
	if open != nil {
		return open, nil
	}
	return opened, returnErr
}

// ListSolanaPaymentIntentsByAmountMicro returns every intent, open or consumed,
// quoted exactly amountMicro that expires after minExpiresAt. The memo-less
// match passes the payment time less SolanaUniqueAmountHold, so the result
// holds every intent the amount could belong to; more than one is ambiguous
// and is not credited. Each intent carries why its crypto invoice, when one
// links it, cannot take a credit by amount (InvoiceHold): credited, voided,
// refunded, or a payment to it held for sanctions screening.
func ListSolanaPaymentIntentsByAmountMicro(
	ctx context.Context,
	amountMicro int64,
	minExpiresAt time.Time,
) (intents []*SolanaPaymentIntent, returnErr error) {
	return ListSolanaPaymentIntentsByAmountMicroInConn(nil, ctx, amountMicro, minExpiresAt)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition
// boundary. The payment reconcile's legs read on the run's session.
func ListSolanaPaymentIntentsByAmountMicroInConn(
	connOwner server.PgConn,
	ctx context.Context,
	amountMicro int64,
	minExpiresAt time.Time,
) (intents []*SolanaPaymentIntent, returnErr error) {
	intents = []*SolanaPaymentIntent{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		// the invoice by its unique Solana reference; its receipts by their
		// intent index
		result, err := conn.Query(
			ctx,
			`
			SELECT
				intent.payment_reference,
				intent.network_id,
				intent.expected_amount_usd,
				intent.subscription_plan,
				intent.created_at,
				intent.expires_at,
				intent.tx_signature,
				intent.refund_secret,
				CASE
					WHEN invoice.intent_id IS NULL THEN ''
					WHEN invoice.credited_at IS NOT NULL THEN $3::text
					WHEN invoice.voided_at IS NOT NULL THEN $4::text
					WHEN invoice.refunded_at IS NOT NULL THEN $5::text
					WHEN EXISTS (
						SELECT 1 FROM crypto_payment_receipt receipt
						WHERE receipt.intent_id = invoice.intent_id
						  AND receipt.state = $6
						  AND receipt.review_reason = ANY($7)
					) THEN $8::text
					ELSE ''
				END
			FROM solana_payment_intent intent
			LEFT JOIN crypto_payment_intent invoice
				ON invoice.solana_reference = intent.payment_reference
			WHERE intent.expected_amount_micro = $1
			  AND $2 < intent.expires_at
			ORDER BY intent.payment_reference
			LIMIT 8
			`,
			amountMicro,
			minExpiresAt,
			SolanaInvoiceHoldCredited,
			SolanaInvoiceHoldVoided,
			SolanaInvoiceHoldRefunded,
			CryptoReceiptStateReview,
			[]string{CryptoReviewReasonSanctionsHold, CryptoReviewReasonScreeningUnavailable},
			SolanaInvoiceHoldScreening,
		)
		if err != nil {
			returnErr = err
			return
		}
		server.WithPgResult(result, err, func() {
			for result.Next() {
				intent := &SolanaPaymentIntent{}
				var networkId *server.Id
				server.Raise(result.Scan(
					&intent.PaymentReference,
					&networkId,
					&intent.ExpectedAmountUsd,
					&intent.SubscriptionPlan,
					&intent.CreatedAt,
					&intent.ExpiresAt,
					&intent.TxSignature,
					&intent.RefundSecret,
					&intent.InvoiceHold,
				))
				if networkId != nil {
					intent.NetworkId = *networkId
				}
				intents = append(intents, intent)
			}
		})
	})
	return
}

// ListSolanaPaymentIntentsQuotingPriceMicroInConn returns every intent, open or
// consumed, quoted priceMicro plus a reserved sub-cent suffix (a quote of
// priceMicro + 1 to priceMicro + SolanaUniqueAmountMaxSuffixMicro) whose window
// covers sentAt: made by sentAt + clockSkew and expiring at sentAt or later.
// A payment of exactly a plan's price, without the suffix the quote added,
// names the intents of that price open when it was sent; more than one is
// ambiguous and is not credited. Each intent carries its InvoiceHold, as
// ListSolanaPaymentIntentsByAmountMicroInConn's do.
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition
// boundary. The payment reconcile's legs read on the run's session.
func ListSolanaPaymentIntentsQuotingPriceMicroInConn(
	connOwner server.PgConn,
	ctx context.Context,
	priceMicro int64,
	sentAt time.Time,
	clockSkew time.Duration,
) (intents []*SolanaPaymentIntent, returnErr error) {
	intents = []*SolanaPaymentIntent{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		// a range of the (expected_amount_micro, expires_at) index; the invoice
		// by its unique Solana reference, its receipts by their intent index
		result, err := conn.Query(
			ctx,
			`
			SELECT
				intent.payment_reference,
				intent.network_id,
				intent.expected_amount_usd,
				intent.subscription_plan,
				intent.created_at,
				intent.expires_at,
				intent.tx_signature,
				intent.refund_secret,
				CASE
					WHEN invoice.intent_id IS NULL THEN ''
					WHEN invoice.credited_at IS NOT NULL THEN $5::text
					WHEN invoice.voided_at IS NOT NULL THEN $6::text
					WHEN invoice.refunded_at IS NOT NULL THEN $7::text
					WHEN EXISTS (
						SELECT 1 FROM crypto_payment_receipt receipt
						WHERE receipt.intent_id = invoice.intent_id
						  AND receipt.state = $8
						  AND receipt.review_reason = ANY($9)
					) THEN $10::text
					ELSE ''
				END
			FROM solana_payment_intent intent
			LEFT JOIN crypto_payment_intent invoice
				ON invoice.solana_reference = intent.payment_reference
			WHERE $1 < intent.expected_amount_micro
			  AND intent.expected_amount_micro <= $2
			  AND $3 <= intent.expires_at
			  AND intent.created_at <= $4
			ORDER BY intent.payment_reference
			LIMIT 8
			`,
			priceMicro,
			priceMicro+SolanaUniqueAmountMaxSuffixMicro,
			sentAt,
			sentAt.Add(clockSkew),
			SolanaInvoiceHoldCredited,
			SolanaInvoiceHoldVoided,
			SolanaInvoiceHoldRefunded,
			CryptoReceiptStateReview,
			[]string{CryptoReviewReasonSanctionsHold, CryptoReviewReasonScreeningUnavailable},
			SolanaInvoiceHoldScreening,
		)
		if err != nil {
			returnErr = err
			return
		}
		server.WithPgResult(result, err, func() {
			for result.Next() {
				intent := &SolanaPaymentIntent{}
				var networkId *server.Id
				server.Raise(result.Scan(
					&intent.PaymentReference,
					&networkId,
					&intent.ExpectedAmountUsd,
					&intent.SubscriptionPlan,
					&intent.CreatedAt,
					&intent.ExpiresAt,
					&intent.TxSignature,
					&intent.RefundSecret,
					&intent.InvoiceHold,
				))
				if networkId != nil {
					intent.NetworkId = *networkId
				}
				intents = append(intents, intent)
			}
		})
	})
	return
}

// ----- the unlink of the old Solana Pay endpoints' payments -----
//
// The payments of POST /solana/payment-intent (a plan for the signed-in
// network) and POST /pay/data/solana-intent (a data pack for a named network)
// whose clients showed the refund code are unlinked from the network they
// paid for once final, a minute after their credit, as a crypto invoice is
// (crypto_payment_refund_model.go; UnlinkSolanaPaymentIntents); any other
// 30 days after its credit, as before refund codes. An intent linked from a
// crypto invoice (USDC through the invoice flow) is the invoice's to unlink,
// and these never touch it.

// solanaMatchNoteNetworkPattern finds a network id in an unfulfilled
// payment's match note: the memo-less match describes a candidate intent as
// "intent <reference> (network <id>, plan <plan>, quoted <amount> USDC)".
const solanaMatchNoteNetworkPattern = `network [0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`

// What an unlinked match note says in place of the network id.
const solanaMatchNoteNetworkUnlinked = `network (unlinked)`

// solanaMatchNoteNetworkRegexp is solanaMatchNoteNetworkPattern with the id
// captured, case-insensitive as the unlink's match is.
var solanaMatchNoteNetworkRegexp = regexp.MustCompile(`(?i)network ([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`)

// SolanaMatchNoteNetworkIds is every network a match note names, in order,
// once each, without the zero id (a candidate intent that has no network). A
// note the unlink rewrote names none.
func SolanaMatchNoteNetworkIds(note string) []server.Id {
	networkIds := []server.Id{}
	for _, match := range solanaMatchNoteNetworkRegexp.FindAllStringSubmatch(note, -1) {
		networkId, err := server.ParseId(strings.ToLower(match[1]))
		if err != nil || networkId == (server.Id{}) || slices.Contains(networkIds, networkId) {
			continue
		}
		networkIds = append(networkIds, networkId)
	}
	return networkIds
}

// What the unlink of one paid intent reads, under its row lock.
type solanaUnlinkRow struct {
	reference    string
	networkId    server.Id
	signature    string
	refundSecret []byte
}

// UnlinkSolanaPaymentIntents is the unlink job's pass over the old endpoints'
// payments, every paid intent still linked to its network, by its credit's
// time (renewalCreditTimeSql for a plan, which can start long after it; the
// balance's start for a data pack):
//   - one with a refund secret (its client showed the refund code), once the
//     payment is final, a minute after its credit (CryptoPaymentFinality;
//     owner decision 31, 2026-12-11): until then a payment that leaves the
//     chain still loses what it bought;
//   - one with none, credited before cutoff (unlink_after, 30 days, before
//     now): its client did not show a refund code (shows_refund_code), or it
//     was made before refund codes, and it stays linked for those 30 days, as
//     before them.
//
// After the batch, every Solana event older than cutoff loses its network,
// whatever it names, as the crypto stores' events do. One batch per call,
// oldest first; the caller repeats while a batch comes back full.
func UnlinkSolanaPaymentIntents(ctx context.Context, cutoff time.Time, limit int) (unlinked int) {
	server.Tx(ctx, func(tx server.PgTx) {
		unlinked = 0
		rows := []*solanaUnlinkRow{}
		result, err := tx.Query(
			ctx,
			`
				SELECT intent.payment_reference, intent.network_id, intent.tx_signature, intent.refund_secret
				FROM solana_payment_intent intent
				LEFT JOIN LATERAL (
					SELECT min(`+renewalCreditTimeSql("renewal")+`) AS credit_time
					FROM subscription_renewal renewal
					WHERE renewal.network_id = intent.network_id
					  AND renewal.market = $3
					  AND renewal.transaction_id IN (intent.payment_reference, intent.tx_signature)
				) credit ON true
				LEFT JOIN LATERAL (
					SELECT min(balance.start_time) AS start_time
					FROM transfer_balance balance
					WHERE balance.network_id = intent.network_id
					  AND balance.purchase_token = $5 || intent.payment_reference
				) pack ON true
				WHERE intent.tx_signature IS NOT NULL
				  AND intent.network_id IS NOT NULL
				  AND NOT EXISTS (
					SELECT 1 FROM crypto_payment_intent invoice
					WHERE invoice.solana_reference = intent.payment_reference
				  )
				  AND (
					(intent.refund_secret IS NOT NULL AND COALESCE(credit.credit_time, pack.start_time, intent.created_at) < $4)
					OR COALESCE(credit.credit_time, intent.created_at) < $1
				  )
				ORDER BY COALESCE(credit.credit_time, intent.created_at), intent.payment_reference
				LIMIT $2
				FOR UPDATE OF intent SKIP LOCKED
			`,
			cutoff,
			limit,
			SubscriptionMarketSolana,
			cryptoSolanaFinalBefore(server.NowUtc()),
			solanaDataPackPurchasePrefix,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				row := &solanaUnlinkRow{}
				server.Raise(result.Scan(&row.reference, &row.networkId, &row.signature, &row.refundSecret))
				rows = append(rows, row)
			}
		})
		for _, row := range rows {
			unlinkSolanaPaymentIntentInTx(tx, ctx, row)
		}
		unlinked = len(rows)

		// and every Solana event older than the cutoff, whatever it names:
		// also those about a USDC invoice's payment, which name its signature
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE payment_reconciliation_event
				SET network_id = NULL
				WHERE store = $1 AND network_id IS NOT NULL AND event_time < $2
			`,
			SubscriptionMarketSolana,
			cutoff,
		))
	}, server.TxReadCommitted)
	return
}

// unlinkSolanaPaymentIntentInTx drops the link between one paid intent of the
// old endpoints and the network it paid for, in the caller's transaction,
// which holds the intent's row lock:
//   - a plan's renewal gets the payment's unlink pointer as its transaction id
//     (CryptoUnlinkKeys.SolanaRenewalTransactionId), and a refund's markers of
//     its window follow it. The renewal is keyed by the reference, or by the
//     signature for the credits of 2025-09-06 to 2025-09-09, and neither finds
//     it after: only the buyer's refund code does, for a refund
//     (crypto_payment_refund_model.go);
//   - a data pack's balance, which carries the reference as its purchase
//     token (SolanaDataPackPurchaseToken), takes the payment's unlink pointer
//     instead (CryptoUnlinkKeys.SolanaDataPackPurchaseToken), and the note
//     that the pack is on its network takes a key that names the balance, not
//     the reference;
//   - the intent loses its network and the evidence of its price tier (the
//     network's countries), its times are truncated to the day, and its
//     refund secret is replaced by its refund hash (an intent whose client
//     did not show its refund code, or made before refund codes, has none:
//     it is unlinked 30 days after its credit, and its pointers are keyed by
//     its reference, so an operator still refunds it);
//   - the reconciliation events about its payment (store solana, evidence its
//     signature or its reference) lose their network;
//   - the unfulfilled payments about it lose their network, also in the
//     match note: an underpayment of its quote, and a memo-less payment whose
//     note names it.
//
// The reference, the signature, the amounts and the days stay for
// accounting, and the signature also keeps a redelivery of the payment from
// being credited again. The network's renewal, balances and welcome offer are
// its own and stay; someone with database access could still correlate their
// amounts and times with the payment, as for the crypto invoices. The amount
// reservation names no network, and its hold must run out.
func unlinkSolanaPaymentIntentInTx(tx server.PgTx, ctx context.Context, row *solanaUnlinkRow) {
	keys := SolanaPaymentUnlinkKeys(row.reference, row.refundSecret)
	// a plan's renewal; a data pack has none
	unlinkedTransactionId := keys.SolanaRenewalTransactionId()
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE subscription_renewal
			SET transaction_id = $5
			WHERE network_id = $1 AND market = $2 AND transaction_id IN ($3, $4)
		`,
		row.networkId,
		SubscriptionMarketSolana,
		row.reference,
		row.signature,
		unlinkedTransactionId,
	))
	carryRefundedRenewalMarkersInTx(tx, ctx, SubscriptionMarketSolana, []string{row.reference, row.signature}, unlinkedTransactionId)
	// a data pack's balance; a plan has none
	result, err := tx.Query(
		ctx,
		`
			UPDATE transfer_balance
			SET purchase_token = $3
			WHERE network_id = $1 AND purchase_token = $2
			RETURNING balance_id
		`,
		row.networkId,
		SolanaDataPackPurchaseToken(row.reference),
		keys.SolanaDataPackPurchaseToken(),
	)
	balanceIds := []server.Id{}
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var balanceId server.Id
			server.Raise(result.Scan(&balanceId))
			balanceIds = append(balanceIds, balanceId)
		}
	})
	for _, balanceId := range balanceIds {
		// the note that the data is on the network, owed by a credit of a
		// build before refund codes, named the reference in its key
		rekeyAccountMessageInTx(
			tx,
			ctx,
			SubscriptionDataAppliedTemplateName,
			"solana_data_pack/"+row.reference,
			CryptoDataAppliedNoteKey(balanceId),
		)
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE solana_payment_intent
			SET network_id = NULL,
				price_tier_evidence = NULL,
				created_at = date_trunc('day', created_at),
				expires_at = date_trunc('day', expires_at),
				refund_hash = COALESCE($2, refund_hash),
				refund_secret = NULL
			WHERE payment_reference = $1
		`,
		row.reference,
		CryptoRefundHash(row.refundSecret),
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE payment_reconciliation_event
			SET network_id = NULL
			WHERE store = $1 AND network_id IS NOT NULL AND evidence = ANY($2)
		`,
		SubscriptionMarketSolana,
		[]string{row.signature, row.reference},
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE solana_unfulfilled_payment
			SET network_id = NULL,
				match_note = regexp_replace(match_note, $2, $3, 'gi')
			WHERE (network_id IS NOT NULL OR match_note ~* $2)
			  AND (
				payment_reference = $1
				OR strpos(match_note, 'intent ' || $1 || ' (network ') > 0
			  )
		`,
		row.reference,
		solanaMatchNoteNetworkPattern,
		solanaMatchNoteNetworkUnlinked,
	))
}

// GetSolanaPaymentIntentByRefundSecretInTx is the reference of the old
// endpoints' paid intent a refund secret names: the one that keeps its refund
// hash, or one an older build credited that still keeps the secret itself
// until the unlink job unlinks it. ok = false when none does.
func GetSolanaPaymentIntentByRefundSecretInTx(tx server.PgTx, ctx context.Context, secret []byte) (reference string, ok bool) {
	if len(secret) == 0 {
		return
	}
	for _, query := range []struct {
		sql string
		arg []byte
	}{
		{`SELECT payment_reference FROM solana_payment_intent WHERE refund_hash = $1`, CryptoRefundHash(secret)},
		{`SELECT payment_reference FROM solana_payment_intent WHERE refund_secret = $1 AND tx_signature IS NOT NULL`, secret},
	} {
		result, err := tx.Query(ctx, query.sql, query.arg)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&reference))
				ok = true
			}
		})
		if ok {
			return
		}
	}
	return
}

// UnlinkSolanaUnfulfilledPayments drops the network from the unfulfilled
// Solana payments recorded before cutoff: money that arrived and bought
// nothing, an underpayment of a quote (whose network is the quote's) or a
// payment no open intent matched (whose match note may name a candidate
// intent's network). Each loses its network, in the column and in the note.
// The row stays, with its signature, amounts, reference, sender and times: it
// is the one record of money to refund or credit by hand, and the chain shows
// all of those to anyone who has the signature. One batch per call, oldest
// first; the caller repeats while a batch comes back full.
func UnlinkSolanaUnfulfilledPayments(ctx context.Context, cutoff time.Time, limit int) (unlinked int) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE solana_unfulfilled_payment
				SET network_id = NULL,
					match_note = regexp_replace(match_note, $2, $3, 'gi')
				WHERE tx_signature IN (
					SELECT tx_signature
					FROM solana_unfulfilled_payment
					WHERE record_time < $1
					  AND (network_id IS NOT NULL OR match_note ~* $2)
					ORDER BY record_time, tx_signature
					LIMIT $4
					FOR UPDATE SKIP LOCKED
				)
			`,
			cutoff,
			solanaMatchNoteNetworkPattern,
			solanaMatchNoteNetworkUnlinked,
			limit,
		))
		unlinked = int(tag.RowsAffected())
	}, server.TxReadCommitted)
	return
}
