package controller

// `bringyourctl crypto not-a-payment`: closes the record of a USDC transfer to
// one of our receivers that is not a customer's payment. A transfer that names
// no intent is recorded (no_intent) and reported whatever its amount, since it
// may be a payment that lost its reference. Nothing on the chain tells the two
// apart, so an operator says it, one transfer at a time.
//
// The record moves to the returned reason, which every reader takes for closed:
// no reconcile leg credits it, a redelivery does not record it again, and
// neither the uncredited gauge nor any alert counts it. A not_a_payment event
// says why, so it is no return to a customer in any account of returns.
//
// The dry run reads in one read-only transaction and prints the digest of what
// it read; --commit --expect=<digest> takes the record's row lock, reads and
// decides again, refuses unless the digest is the same, and writes the reason
// and the event in one transaction.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

var ErrCryptoNotAPaymentDigestMismatch = errors.New("crypto not-a-payment: --expect is not the digest of this record now; nothing was written; run the dry run again")

// The record as it is read, and whether it can be closed.
type CryptoNotAPaymentPlan struct {
	// when it was read
	Time      time.Time
	Signature string
	Amount    string
	// the wallet that sent it, and why it matched no intent
	SenderAccount   string
	MatchNote       string
	TransactionTime *time.Time
	RecordTime      time.Time

	// why it is refused; nil when it can be closed
	Refusal error
	// the digest of what is read, when it is not refused
	Digest string
	// a commit: its not_a_payment event
	EventId *server.Id
}

// The dry run. It reads in one read-only transaction and writes nothing.
func CryptoOperatorPlanNotAPayment(ctx context.Context, signature string) (plan *CryptoNotAPaymentPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan = readCryptoNotAPaymentInTx(tx, ctx, signature, server.NowUtc())
		}, pgx.ReadOnly)
	}, func(err error) {
		returnErr = err
	})
	return
}

// Closes the record when the digest of what it reads again under the row lock
// is expect. An error when it refuses or fails: nothing was written then.
func CryptoOperatorCommitNotAPayment(clientSession *session.ClientSession, signature string, expect string) (plan *CryptoNotAPaymentPlan, returnErr error) {
	ctx := clientSession.Ctx
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			model.LockUnfulfilledSolanaPaymentInTx(tx, ctx, signature)
			plan = readCryptoNotAPaymentInTx(tx, ctx, signature, server.NowUtc())
			switch {
			case plan.Refusal != nil:
				returnErr = plan.Refusal
				return
			case plan.Digest != expect:
				returnErr = ErrCryptoNotAPaymentDigestMismatch
				return
			}
			if !model.MarkUnfulfilledSolanaPaymentReturnedInTx(tx, ctx, signature, model.SolanaUnfulfilledReasonNoIntent) {
				server.Raise(errors.New("the record is closed already"))
			}
			event := &model.PaymentReconciliationEvent{
				RunId:    server.NewId(),
				Store:    model.SubscriptionMarketSolana,
				Action:   model.PaymentReconcileActionNotAPayment,
				Evidence: signature,
				Details: map[string]any{
					"asset":  model.CryptoAssetUsdcSolana,
					"amount": plan.Amount,
					"leg":    model.PaymentReconcileLegOperatorNotAPayment,
				},
			}
			server.Raise(model.AddPaymentReconciliationEventInTx(tx, ctx, event))
			plan.EventId = &event.EventId
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		if plan != nil {
			plan.EventId = nil
		}
		returnErr = err
	})
	return
}

// Reads the record at now and decides. Only a transfer no intent matched and
// nothing credited can be no customer's payment: one short of its quote names
// a customer's intent.
func readCryptoNotAPaymentInTx(tx server.PgTx, ctx context.Context, signature string, now time.Time) *CryptoNotAPaymentPlan {
	plan := &CryptoNotAPaymentPlan{Time: now, Signature: signature}
	payment := model.GetUnfulfilledSolanaPaymentInTx(tx, ctx, signature)
	if payment == nil {
		plan.Refusal = errors.New("no unfulfilled USDC payment is recorded with that signature")
		return plan
	}
	plan.Amount = solanaFormatMicro(model.SolanaUsdToMicro(payment.TokenAmountUsd))
	plan.TransactionTime = payment.TransactionTime
	plan.RecordTime = payment.RecordTime
	if payment.SenderAccount != nil {
		plan.SenderAccount = *payment.SenderAccount
	}
	if payment.MatchNote != nil {
		plan.MatchNote = *payment.MatchNote
	}
	switch {
	case payment.Reason != model.SolanaUnfulfilledReasonNoIntent:
		plan.Refusal = fmt.Errorf("the payment is recorded as %s: only a %s record can be closed as not a payment", payment.Reason, model.SolanaUnfulfilledReasonNoIntent)
	case model.GetSolanaSignatureCreditsInTx(tx, ctx, signature).Credited():
		plan.Refusal = errors.New("the signature is credited: it is a customer's payment")
	default:
		plan.Digest = cryptoNotAPaymentDigest(plan)
	}
	return plan
}

// The sha256, in hex, of everything the closing depends on, one fact a line.
func cryptoNotAPaymentDigest(plan *CryptoNotAPaymentPlan) string {
	transactionTime := "none"
	if plan.TransactionTime != nil {
		transactionTime = plan.TransactionTime.UTC().Format(time.RFC3339Nano)
	}
	lines := []string{
		"urnetwork crypto not a payment v1",
		"signature " + strconv.Quote(plan.Signature),
		"amount " + plan.Amount,
		"sender " + strconv.Quote(plan.SenderAccount),
		"match_note " + strconv.Quote(plan.MatchNote),
		"transaction_time " + transactionTime,
		"record_time " + plan.RecordTime.UTC().Format(time.RFC3339Nano),
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}
