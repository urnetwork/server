package controller

// Database-backed tests of a late USDC payment to an intent of the old Solana
// Pay endpoints (POST /solana/payment-intent, /pay/data/solana-intent): the
// sweep keeps an unpaid intent until its expiry plus its unique amount's hold
// (model.CleanupExpiredPaymentIntents), so a payment sent after the quote
// expired is credited through the normal paths: the webhook's decision, by the
// reference the payment names or by its unique amount, and the reconcile's
// reference and amount legs.
//
// Root cause: the sweep deleted an unpaid intent an hour after its expiry,
// though its amount stayed reserved for it 30 days. A payment that came later
// matched neither by reference nor by amount, was recorded no_intent ("no
// intent was quoted"), and nothing credited it; a payment matched by its
// amount was also refused for being sent after the quote expired.
//
// The fake chain and the reconcile wiring are the amount leg's
// (solana_unfulfilled_amount_match_db_test.go); the database is real
// (server.DefaultTestEnv). Every account, signature, memo and amount is
// synthetic.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Two plan quotes open for an hour, expired 61 minutes ago (the sweep used to
// delete them past an hour), and the sweep runs. A payment that names the
// first quote's reference is credited by the webhook's decision and through
// the webhook; a payment without a memo of the second quote's unique amount
// is credited too.
func TestSolanaLatePaymentIsCreditedThroughTheWebhook(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		namedNetworkId, namedReference, namedAmountMicro := test.quote("latenamed", 6, 2611, 121*time.Minute)
		amountNetworkId, amountReference, amountMicro := test.quote("latememoless", 6, 2612, 121*time.Minute)
		connect.AssertEqual(t, model.CleanupExpiredPaymentIntents(ctx, server.NowUtc()), nil)

		// a payment of the exact quote naming the reference, sent now
		namedSignature := solanaAmountLegTestSignature("latenamed")
		named := solanaTestPayment(namedReference, namedSignature, model.SolanaMicroToUsd(namedAmountMicro))
		named.TokenTransfers[0].ToUserAccount = solanaAmountLegTestReceiver
		named.Timestamp = test.now.Unix()
		decision := solanaDecidePayment(named, &solanaDbPaymentLookups{clientSession: session.Testing_CreateClientSession(ctx, nil)})
		if decision.action != solanaPaymentActionCredit {
			note := ""
			if decision.unfulfilled != nil && decision.unfulfilled.MatchNote != nil {
				note = *decision.unfulfilled.MatchNote
			}
			t.Fatalf("a late payment naming its reference was not credited: action=%d note=%q", decision.action, note)
		}
		connect.AssertEqual(t, decision.intent.PaymentReference, namedReference)
		connect.AssertEqual(t, *decision.intent.NetworkId, namedNetworkId)

		webhook, err := HeliusWebhook([]*SolanaTransaction{named}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
		test.assertCreditedOnce(namedNetworkId, namedReference, namedSignature)

		// a payment without a memo of the other quote's unique amount
		memolessSignature := solanaAmountLegTestSignature("latememoless")
		memoless := solanaMemolessPayment(memolessSignature, solanaAmountLegTestReceiver, model.SolanaMicroToUsd(amountMicro), test.now)
		webhook, err = HeliusWebhook([]*SolanaTransaction{memoless}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
		test.assertCreditedOnce(amountNetworkId, amountReference, memolessSignature)
	})
}

// Two plan quotes expired two hours ago, and the sweep runs. The reconcile's
// reference leg credits a recorded payment that names the first quote's
// reference; its amount leg credits an exchange's withdrawal of the second
// quote's unique amount, whose memo matched no intent, past the memo grace.
// Each once: a second run credits nothing.
func TestSolanaReconcileCreditsLatePaymentsOfKeptIntents(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		namedNetworkId, namedReference, namedAmountMicro := test.quote("legnamed", 6, 2613, 3*time.Hour)
		amountNetworkId, amountReference, amountMicro := test.quote("legamount", 6, 2614, 3*time.Hour)
		connect.AssertEqual(t, model.CleanupExpiredPaymentIntents(ctx, server.NowUtc()), nil)

		// a payment naming the reference, sent 30 minutes ago and recorded
		// no_intent, as the webhook records one whose reference resolved to
		// nothing when it arrived
		namedSignature := solanaAmountLegTestSignature("legnamed")
		sentAt := test.now.Add(-30 * time.Minute)
		connect.AssertEqual(t, model.RecordUnfulfilledSolanaPayment(ctx, &model.UnfulfilledSolanaPayment{
			TxSignature:         namedSignature,
			Reason:              model.SolanaUnfulfilledReasonNoIntent,
			TokenAmountUsd:      model.SolanaMicroToUsd(namedAmountMicro),
			ReferenceCandidates: []string{solanaAmountLegTestExchange, namedReference},
			TransactionTime:     &sentAt,
		}), nil)
		// an exchange's withdrawal of the exact amount with its own memo, sent
		// 30 minutes ago: the webhook records it
		amountSignature := test.pay("legamount", amountMicro, 30*time.Minute)

		result := test.reconcile(false)
		credited := test.events(result, model.PaymentReconcileActionCredited)
		if len(credited) != 2 {
			t.Fatalf("the reconcile credited %d late payments, want both", len(credited))
		}
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionError)), 0)
		test.assertCreditedOnce(namedNetworkId, namedReference, namedSignature)
		test.assertCreditedOnce(amountNetworkId, amountReference, amountSignature)

		again := test.reconcile(false)
		connect.AssertEqual(t, len(test.events(again, model.PaymentReconcileActionCredited)), 0)
		test.assertCreditedOnce(namedNetworkId, namedReference, namedSignature)
		test.assertCreditedOnce(amountNetworkId, amountReference, amountSignature)
	})
}

// The sweep still deletes an unpaid intent once its amount's hold has run out:
// a quote that expired the hold and a minute ago is gone, and a payment of its
// amount is recorded for support, not credited.
func TestSolanaSweepDeletesAnIntentPastItsHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, amountMicro := test.quote("pasthold", 6, 2615, time.Hour+model.SolanaUniqueAmountHold+time.Minute)
		connect.AssertEqual(t, model.CleanupExpiredPaymentIntents(ctx, server.NowUtc()), nil)
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, reference), (*model.SolanaPaymentIntent)(nil))

		signature := solanaAmountLegTestSignature("pasthold")
		webhook, err := HeliusWebhook([]*SolanaTransaction{
			solanaMemolessPayment(signature, solanaAmountLegTestReceiver, model.SolanaMicroToUsd(amountMicro), test.now),
		}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "No payment intent found for this network ID")
		recorded, err := model.GetUnfulfilledSolanaPayment(ctx, signature)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, recorded.Reason, model.SolanaUnfulfilledReasonNoIntent)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
	})
}
