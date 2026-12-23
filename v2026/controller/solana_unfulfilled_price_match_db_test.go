package controller

// The amount leg's price match (solana_memoless_match.go,
// solana_unfulfilled_amount_match.go): a USDC payment of exactly a plan's
// price, without the sub-cent suffix its quote added, sent with no memo
// minutes after one network's intent of that price was quoted. The webhook
// records it no_intent ("no intent was quoted 3.000000 USDC") and nothing
// credited it: the reference path takes a payment a little short of its quote
// (crypto_pay_shortfall.go), the amount path took none. Past the memo grace the reconcile credits
// it when exactly one intent of the price was open when it was sent, leaves it
// for support otherwise, and still leaves it when the network paid again by
// another route.
//
// Database-backed, with the fake chain and the composed reconcile of
// solana_unfulfilled_amount_match_db_test.go. Every account, signature and
// amount is synthetic.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A wallet's transfer of amountMicro to our receiver with no memo, sent
// sentAgo before the test's clock: put on the fake chain (finalized,
// jsonParsed), then delivered to the Helius webhook, which records it.
func (self *solanaAmountLegTest) payWithoutMemo(name string, amountMicro int64, sentAgo time.Duration) string {
	signature := solanaAmountLegTestSignature(name)
	sentAt := self.now.Add(-sentAgo)

	self.slot += 1
	onChain := solanaReceiverFakeTransfer(
		signature, self.slot, sentAt,
		solanaAmountLegTestExchange, solanaAmountLegTestExchangeToken,
		solanaAmountLegTestReceiver, solanaAmountLegTestReceiverToken,
		amountMicro,
	)
	self.rpc.tokenAccountHistories[solanaAmountLegTestChain] = append(
		[]*solanaReceiverFakeTransaction{onChain},
		self.rpc.tokenAccountHistories[solanaAmountLegTestChain]...,
	)

	delivery := &SolanaTransaction{
		Type:      "TRANSFER",
		Signature: signature,
		Timestamp: sentAt.Unix(),
		TokenTransfers: []TokenTransfer{{
			Mint:             solanaUsdcMint,
			FromTokenAccount: solanaAmountLegTestExchangeToken,
			FromUserAccount:  solanaAmountLegTestExchange,
			ToTokenAccount:   solanaAmountLegTestReceiverToken,
			ToUserAccount:    solanaAmountLegTestReceiver,
			TokenAmount:      model.SolanaMicroToUsd(amountMicro),
		}},
		AccountData: []AccountData{
			{Account: solanaAmountLegTestExchange},
			{Account: solanaAmountLegTestExchangeToken},
			{Account: solanaAmountLegTestReceiverToken},
			{Account: solanaUsdcMint},
			{Account: solanaReceiverFakeTokenProgram},
		},
	}
	webhook, err := HeliusWebhook([]*SolanaTransaction{delivery}, session.Testing_CreateClientSession(self.ctx, nil))
	connect.AssertEqual(self.t, err, nil)
	connect.AssertEqual(self.t, webhook.Message, "No payment intent found for this network ID")
	recorded, err := model.GetUnfulfilledSolanaPayment(self.ctx, signature)
	connect.AssertEqual(self.t, err, nil)
	connect.AssertEqual(self.t, recorded.Reason, model.SolanaUnfulfilledReasonNoIntent)
	return signature
}

// The reported case: one intent of the price 3 USDC was quoted 3.004321, and
// minutes later exactly 3 USDC arrived with no memo. The webhook recorded
// it no_intent and nothing credited it. Past the memo grace the reconcile
// credits it to that intent, once: a dry run writes nothing, the run credits
// and clears the record, and a second run credits nothing.
func TestSolanaReconcileCreditsAPaymentOfThePriceWithoutItsSuffix(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, amountMicro := test.quote("price", 3, 4321, 30*time.Minute)
		connect.AssertEqual(t, amountMicro, int64(3_004_321))
		signature := test.payWithoutMemo("price", 3_000_000, 26*time.Minute)
		recorded, err := model.GetUnfulfilledSolanaPayment(ctx, signature)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *recorded.MatchNote, "memo-less: no intent was quoted 3.000000 USDC")
		test.assertUncredited(networkId, reference, signature)

		dryRun := test.reconcile(true)
		connect.AssertEqual(t, len(test.events(dryRun, model.PaymentReconcileActionWouldCredit)), 1)
		test.assertUncredited(networkId, reference, signature)

		result := test.reconcile(false)
		credited := test.events(result, model.PaymentReconcileActionCredited)
		if len(credited) != 1 {
			t.Fatalf("the reconcile credited %d payments, want the payment of the price without its suffix credited once", len(credited))
		}
		connect.AssertEqual(t, credited[0].Evidence, signature)
		// a crypto store's event names no network
		connect.AssertEqual(t, credited[0].NetworkId, (*server.Id)(nil))
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionError)), 0)
		test.assertCreditedOnce(networkId, reference, signature)

		again := test.reconcile(false)
		connect.AssertEqual(t, len(test.events(again, model.PaymentReconcileActionCredited)), 0)
		test.assertCreditedOnce(networkId, reference, signature)
	})
}

// Two intents of the price were open when the payment was sent: the price
// names neither, neither is credited, and support's note names both.
func TestSolanaReconcileLeavesAPaymentOfThePriceTwoIntentsOfThePriceWereOpen(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, _ := test.quote("pricea", 3, 4322, 30*time.Minute)
		otherNetworkId, otherReference, _ := test.quote("priceb", 3, 2001, 20*time.Minute)
		signature := test.payWithoutMemo("pricetwo", 3_000_000, 15*time.Minute)

		result := test.reconcile(false)
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 0)
		test.assertUncredited(networkId, reference, signature)
		test.assertUncredited(otherNetworkId, otherReference, signature)
		recorded, err := model.GetUnfulfilledSolanaPayment(ctx, signature)
		connect.AssertEqual(t, err, nil)
		if !strings.HasPrefix(*recorded.MatchNote, "past the memo grace: memo-less: ambiguous by price: 2 intents") ||
			!strings.Contains(*recorded.MatchNote, reference) || !strings.Contains(*recorded.MatchNote, otherReference) {
			t.Fatalf("note %q, want the two intents of the price named for support", *recorded.MatchNote)
		}
	})
}

// A payment off its quote by more than the suffix (an exchange's fee) or with
// a sub-cent part no quote has (a mistyped suffix) is never matched by price,
// and an intent of the price that expired before the payment was sent names
// nothing.
func TestSolanaReconcileLeavesAPaymentThePriceDoesNotName(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		feeNetworkId, feeReference, _ := test.quote("pricefee", 3, 6175, 40*time.Minute)
		feeSignature := test.payWithoutMemo("pricefee", 2_706_175, 38*time.Minute)
		typoNetworkId, typoReference, _ := test.quote("pricetypo", 4, 67, 40*time.Minute)
		typoSignature := test.payWithoutMemo("pricetypo", 4_000_670, 37*time.Minute)
		// quoted 3 hours ago, open for an hour: expired before the payment
		lateNetworkId, lateReference, _ := test.quote("pricelate", 5, 3301, 3*time.Hour)
		lateSignature := test.payWithoutMemo("pricelate", 5_000_000, 30*time.Minute)

		result := test.reconcile(false)
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 0)
		test.assertUncredited(feeNetworkId, feeReference, feeSignature)
		test.assertUncredited(typoNetworkId, typoReference, typoSignature)
		test.assertUncredited(lateNetworkId, lateReference, lateSignature)
	})
}

// The network paid again by another route after the payment was sent (a card
// subscription five minutes later): a second term for one purchase is
// support's decision, so the payment stays recorded, and its note names the
// intent of the price, its quote and what was paid.
func TestSolanaReconcileLeavesAPaymentOfThePriceWhoseNetworkWasCreditedSince(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, _ := test.quote("priceagain", 3, 4323, 30*time.Minute)
		signature := test.payWithoutMemo("priceagain", 3_000_000, 26*time.Minute)
		solanaAmountLegTestTerm(t, ctx, networkId, model.SubscriptionMarketStripe, test.now.Add(-21*time.Minute))

		for range 2 {
			result := test.reconcile(false)
			connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 0)
		}
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, reference).TxSignature, (*string)(nil))
		recorded, err := model.GetUnfulfilledSolanaPayment(ctx, signature)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *recorded.MatchNote, "past the memo grace: memo-less: intent "+reference+
			" (network "+networkId.String()+", plan "+model.SolanaPlanMonthly+", quoted 3.004323, paid 3.000000 USDC): "+
			solanaAmountLegCreditedSinceReason)
	})
}
