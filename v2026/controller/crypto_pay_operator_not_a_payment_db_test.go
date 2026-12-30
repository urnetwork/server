package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A transfer that is not a customer's payment, recorded without an intent, is
// closed once, by exactly the record the dry run showed: the gauge stops
// counting it, a redelivery records nothing again, and its event is no return.
// A customer's underpayment and an unknown signature are refused.
func TestCryptoOperatorNotAPayment(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := reconcileTestSession(t, ctx)
		transactionTime := server.NowUtc().Add(-2 * time.Hour)
		sender := "SyntheticSender11111111111111111111111111"
		record := func(signature string, reason string, amountUsd float64) *model.UnfulfilledSolanaPayment {
			payment := &model.UnfulfilledSolanaPayment{
				TxSignature: signature, Reason: reason, TokenAmountUsd: amountUsd, TransactionTime: &transactionTime, SenderAccount: &sender,
			}
			connect.AssertEqual(t, model.RecordUnfulfilledSolanaPayment(ctx, payment), nil)
			return payment
		}
		uncredited := func() int64 {
			return model.LoadSubscriptionMetricsSnapshot(ctx, server.NowUtc()).UncreditedPayments[model.CryptoAssetUsdcSolana]
		}
		transfer := record("SyntheticNotAPayment", model.SolanaUnfulfilledReasonNoIntent, 1234.5)
		record("SyntheticUnderpaid", model.SolanaUnfulfilledReasonUnderpaid, 5)
		connect.AssertEqual(t, uncredited(), int64(2))

		plan, err := CryptoOperatorPlanNotAPayment(ctx, transfer.TxSignature)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.Refusal, nil)
		connect.AssertEqual(t, plan.Amount, "1234.500000")
		connect.AssertEqual(t, plan.SenderAccount, sender)
		connect.AssertEqual(t, uncredited(), int64(2))
		// another digest than the record's closes nothing
		_, err = CryptoOperatorCommitNotAPayment(clientSession, transfer.TxSignature, plan.Digest+"0")
		connect.AssertEqual(t, err, ErrCryptoNotAPaymentDigestMismatch)
		connect.AssertEqual(t, uncredited(), int64(2))

		committed, err := CryptoOperatorCommitNotAPayment(clientSession, transfer.TxSignature, plan.Digest)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, committed.EventId != nil, true)
		connect.AssertEqual(t, uncredited(), int64(1))
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketSolana, model.PaymentReconcileActionNotAPayment, transfer.TxSignature), 1)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketSolana, model.PaymentReconcileActionReturned, transfer.TxSignature), 0)

		// a redelivery records nothing again, and it is closed once
		connect.AssertEqual(t, model.RecordUnfulfilledSolanaPayment(ctx, transfer), nil)
		connect.AssertEqual(t, uncredited(), int64(1))
		for signature, want := range map[string]string{
			transfer.TxSignature: "recorded as returned",
			"SyntheticUnderpaid": "recorded as underpaid",
			"SyntheticUnknown":   "no unfulfilled USDC payment",
		} {
			refused, err := CryptoOperatorCommitNotAPayment(clientSession, signature, plan.Digest)
			connect.AssertEqual(t, err != nil && strings.Contains(err.Error(), want), true)
			connect.AssertEqual(t, refused.EventId, (*server.Id)(nil))
		}
	})
}
