package controller

// Database-backed tests of the Solana reconcile's unfulfilled-payment legs and
// their isolation (solana_unfulfilled_reference_match.go,
// solana_unfulfilled_amount_match.go, solana_receiver_sweep.go, the chain leg):
//
//   - each record, transaction or reference signature is its own step: a
//     panic in one (paymentReconcilePurchaseFault) is its error event, and the
//     leg goes on, or for the receiver leg stops and reads it again next run,
//     while the store's other legs go on;
//   - the reference leg reads the newest records first, so a backlog of old
//     records never hides a new one;
//   - the reference leg's credit records its onboarding (the welcome offer) on
//     the run's session;
//   - a leg that leaves a payment rewrites its match note with why.
//
// The harness is the amount leg's (solana_unfulfilled_amount_match_db_test.go):
// the reconcile's composed path, with the connection guard, the fake chain and
// a real database. Every account, signature, memo and amount is synthetic.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Faults the step of each named signature with a panic, for the test.
func solanaFollowupTestFault(t testing.TB, signatures ...string) {
	previous := paymentReconcilePurchaseFault
	paymentReconcilePurchaseFault = func(store string, evidence string) {
		for _, signature := range signatures {
			if store == model.SubscriptionMarketSolana && evidence == signature {
				panic("synthetic fault of one payment's step")
			}
		}
	}
	t.Cleanup(func() {
		paymentReconcilePurchaseFault = previous
	})
}

// The run's panic error events, by evidence.
func (self *solanaAmountLegTest) panics(result *PaymentReconcileRunResult) map[string]bool {
	evidences := map[string]bool{}
	for _, event := range self.events(result, model.PaymentReconcileActionError) {
		if _, ok := event.Details["panic"]; ok {
			evidences[event.Evidence] = true
		}
	}
	return evidences
}

// A no_intent record of a payment that names reference among its account
// keys, as the webhook records one whose reference matched no open intent.
func (self *solanaAmountLegTest) recordNamed(name string, reference string, amountMicro int64) string {
	signature := solanaAmountLegTestSignature(name)
	sentAt := self.now.Add(-20 * time.Minute)
	err := model.RecordUnfulfilledSolanaPayment(self.ctx, &model.UnfulfilledSolanaPayment{
		TxSignature:         signature,
		Reason:              model.SolanaUnfulfilledReasonNoIntent,
		TokenAmountUsd:      model.SolanaMicroToUsd(amountMicro),
		ReferenceCandidates: []string{solanaAmountLegTestExchange, solanaAmountLegTestReceiverToken, reference},
		TransactionTime:     &sentAt,
	})
	connect.AssertEqual(self.t, err, nil)
	return signature
}

// The match note of a recorded payment.
func (self *solanaAmountLegTest) note(signature string) string {
	recorded, err := model.GetUnfulfilledSolanaPayment(self.ctx, signature)
	connect.AssertEqual(self.t, err, nil)
	if recorded.MatchNote == nil {
		return ""
	}
	return *recorded.MatchNote
}

// A panic in one record's step of the amount leg is that record's error
// event: the next record is still credited, and the faulted one stays
// recorded for the next run.
func TestSolanaReconcileAmountLegGoesOnPastAPanic(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		faultedNetworkId, faultedReference, faultedAmountMicro := test.quote("faulted", 6, 2501, 30*time.Minute)
		networkId, reference, amountMicro := test.quote("next", 6, 2502, 30*time.Minute)
		// the faulted payment is the newer, so the leg reaches it first
		signature := test.pay("next", amountMicro, 29*time.Minute)
		faultedSignature := test.pay("faulted", faultedAmountMicro, 28*time.Minute)
		solanaFollowupTestFault(t, faultedSignature)

		result := test.reconcile(false)
		connect.AssertEqual(t, test.panics(result), map[string]bool{faultedSignature: true})
		test.assertUncredited(faultedNetworkId, faultedReference, faultedSignature)
		test.assertCreditedOnce(networkId, reference, signature)
	})
}

// A panic in one record's step of the reference leg is that record's error
// event, and the next record whose reference resolves is still credited.
func TestSolanaReconcileReferenceLegGoesOnPastAPanic(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		faultedNetworkId, faultedReference, faultedAmountMicro := test.quote("refaulted", 6, 2511, 30*time.Minute)
		networkId, reference, amountMicro := test.quote("refnext", 6, 2512, 30*time.Minute)
		signature := test.recordNamed("refnext", reference, amountMicro)
		faultedSignature := test.recordNamed("refaulted", faultedReference, faultedAmountMicro)
		solanaFollowupTestFault(t, faultedSignature)

		result := test.reconcile(false)
		connect.AssertEqual(t, test.panics(result), map[string]bool{faultedSignature: true})
		test.assertUncredited(faultedNetworkId, faultedReference, faultedSignature)
		test.assertCreditedOnce(networkId, reference, signature)
	})
}

// The reference leg reads the newest records first: with three older records
// a page ahead, a new record whose reference resolves is credited in the
// run. The leg used to read only the run's row limit of the oldest records.
func TestSolanaReconcileReferenceLegReadsNewestRecordsFirst(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		// three older records whose references name nothing, recorded a day
		// before the new one
		for i := range 3 {
			name := fmt.Sprintf("backlog%d", i)
			signature := test.recordNamed(name, "SyntheticSweptReference"+name, int64(7_000_000+i))
			cryptoDbExec(ctx, `UPDATE solana_unfulfilled_payment SET record_time = $2 WHERE tx_signature = $1`, signature, test.now.Add(-24*time.Hour-time.Duration(i)*time.Minute))
		}
		networkId, reference, amountMicro := test.quote("newest", 6, 2521, 30*time.Minute)
		signature := test.recordNamed("newest", reference, amountMicro)

		settings := DefaultPaymentReconcileSettings()
		settings.RowLimit = 2
		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketSolana}, Settings: settings},
		)
		connect.AssertEqual(t, err, nil)
		if credited := test.events(result, model.PaymentReconcileActionCredited); len(credited) != 1 || credited[0].Evidence != signature {
			t.Fatalf("the reconcile credited %d payments, want the newest record credited behind a backlog of older ones", len(credited))
		}
		test.assertCreditedOnce(networkId, reference, signature)
	})
}

// The reference leg's credit records the credit's onboarding as the webhook
// does: the welcome offer a yearly_onboarding intent applied is redeemed, on
// the run's session.
func TestSolanaReconcileReferenceLegRecordsOnboarding(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, _, _ := cryptoDbTestNetwork(t, ctx, "amountlegoffer")
		_, created, err := model.IssueOnboardingOffer(ctx, &model.IssueOnboardingOfferArgs{
			NetworkId:  networkId,
			IssuedBy:   model.OnboardingOfferIssuedByInApp,
			Surface:    "synthetic",
			Tier:       "standard",
			PercentOff: 20,
			Validity:   7 * 24 * time.Hour,
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, created, true)
		reference := "SyntheticAmountLegRefOffer" + strings.Repeat("1", 17)
		amountUsd, err := model.CreateSolanaPaymentIntentWithUniqueAmount(
			ctx,
			reference,
			networkId,
			32,
			model.SolanaPlanYearlyOnboarding,
			test.now.Add(30*time.Minute),
			func() int64 { return 2531 },
		)
		connect.AssertEqual(t, err, nil)
		// quoted before the payment was sent: a reference resolves only to an
		// intent made by then
		cryptoDbExec(ctx, `UPDATE solana_payment_intent SET created_at = $2 WHERE payment_reference = $1`, reference, test.now.Add(-30*time.Minute))
		signature := test.recordNamed("offer", reference, model.SolanaUsdToMicro(amountUsd))

		result := test.reconcile(false)
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 1)
		connect.AssertEqual(t, *model.GetSolanaPaymentIntent(ctx, reference).TxSignature, signature)
		offer := model.GetOnboardingOffer(ctx, networkId)
		if offer == nil || offer.RedeemedAt == nil || offer.Store == nil || *offer.Store != model.OnboardingStoreSolana {
			t.Fatalf("the reference leg's credit of the welcome offer did not redeem it on solana: %+v", offer)
		}
	})
}

// A leg that leaves a payment says why in its match note: the amount leg
// when two intents were quoted its amount, and when its network got another
// term since; the reference leg when the reference now resolves but the
// payment is under the quote.
func TestSolanaReconcileNotesWhyItLeftAPayment(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		// two intents quoted the amount
		_, _, ambiguousAmountMicro := test.quote("noteone", 6, 2541, 30*time.Minute)
		_, otherReference, _ := test.quote("notetwo", 6, 2542, 30*time.Minute)
		cryptoDbExec(
			ctx,
			`UPDATE solana_payment_intent SET expected_amount_usd = $2, expected_amount_micro = $3 WHERE payment_reference = $1`,
			otherReference,
			model.SolanaMicroToUsd(ambiguousAmountMicro),
			ambiguousAmountMicro,
		)
		ambiguousSignature := test.pay("noteambiguous", ambiguousAmountMicro, 28*time.Minute)

		// the network got another term since
		againNetworkId, againReference, againAmountMicro := test.quote("noteagain", 6, 2543, 30*time.Minute)
		againSignature := test.pay("noteagain", againAmountMicro, 28*time.Minute)
		solanaAmountLegTestTerm(t, ctx, againNetworkId, cryptoAssetMarket(model.CryptoAssetSol), test.now.Add(-10*time.Minute))

		// the reference resolves, but the payment is under its quote
		_, underReference, underAmountMicro := test.quote("noteunder", 6, 2544, 30*time.Minute)
		underSignature := test.recordNamed("noteunder", underReference, underAmountMicro-1_000_000)

		before := map[string]string{
			ambiguousSignature: test.note(ambiguousSignature),
			againSignature:     test.note(againSignature),
			underSignature:     test.note(underSignature),
		}
		result := test.reconcile(false)
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 0)

		if note := test.note(ambiguousSignature); !strings.HasPrefix(note, "past the memo grace: memo-less: ambiguous: 2 intents were quoted 6.002541 USDC: ") {
			t.Fatalf("the ambiguous payment's note is %q (was %q)", note, before[ambiguousSignature])
		}
		if note := test.note(againSignature); note != fmt.Sprintf(
			"past the memo grace: memo-less: intent %s (network %s, plan %s, quoted 6.002543 USDC): %s",
			againReference,
			againNetworkId,
			model.SolanaPlanMonthly,
			solanaAmountLegCreditedSinceReason,
		) {
			t.Fatalf("the payment of a network credited since has note %q (was %q)", note, before[againSignature])
		}
		if note := test.note(underSignature); !strings.HasPrefix(note, "reference: intent "+underReference+" (network ") ||
			!strings.HasSuffix(note, "but the payment of 5.002544 USDC is under its quote of 6.002544 USDC") {
			t.Fatalf("the underpaid reference's note is %q (was %q)", note, before[underSignature])
		}

		// a second run leaves the same notes: the amount leg keeps its own
		// note, and the reference leg's note is not the amount leg's to replace
		notes := map[string]string{}
		for _, signature := range []string{ambiguousSignature, againSignature, underSignature} {
			notes[signature] = test.note(signature)
		}
		test.reconcile(false)
		for _, signature := range []string{ambiguousSignature, againSignature, underSignature} {
			connect.AssertEqual(t, test.note(signature), notes[signature])
		}
	})
}

// A panic in one receiver transaction's step is its error event: the
// receiver leg stops there without moving its cursor past it, the store's
// other legs still run (the chain leg credits a lost delivery in the same
// run), and the next run reads the transaction again and credits it.
func TestSolanaReconcileReceiverPanicStopsOnlyItsLeg(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		// a lost delivery the receiver leg reads (its reference names an open
		// intent)
		receiverNetworkId, receiverReference, receiverAmountMicro := test.quote("recvfault", 6, 2551, 50*time.Minute)
		receiverSignature := solanaAmountLegTestSignature("recvfault")
		test.rpc.ownerTokenAccounts[solanaAmountLegTestReceiver] = []string{solanaAmountLegTestReceiverToken}
		test.rpc.tokenAccountHistories[solanaAmountLegTestReceiverToken] = []*solanaReceiverFakeTransaction{
			solanaReceiverFakeTransfer(
				receiverSignature, 8001, test.now.Add(-40*time.Minute),
				solanaAmountLegTestExchange, solanaAmountLegTestExchangeToken,
				solanaAmountLegTestReceiver, solanaAmountLegTestReceiverToken,
				receiverAmountMicro, receiverReference,
			),
		}
		// a lost delivery only the chain leg reads, by its intent's reference
		chainNetworkId, chainReference, chainAmountMicro := test.quote("chainnext", 6, 2552, 50*time.Minute)
		chainSignature := solanaAmountLegTestSignature("chainnext")
		test.rpc.tokenAccountHistories[chainReference] = []*solanaReceiverFakeTransaction{
			solanaReceiverFakeTransfer(
				chainSignature, 8002, test.now.Add(-40*time.Minute),
				solanaAmountLegTestExchange, solanaAmountLegTestExchangeToken,
				solanaAmountLegTestReceiver, "SyntheticAmountReceiverOtherToken111111111",
				chainAmountMicro, chainReference,
			),
		}
		solanaFollowupTestFault(t, receiverSignature)

		result := test.reconcile(false)
		connect.AssertEqual(t, test.panics(result), map[string]bool{receiverSignature: true})
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, receiverReference).TxSignature, (*string)(nil))
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, receiverNetworkId, model.SubscriptionMarketSolana).count, 0)
		// the store went on: the chain leg credited its lost delivery
		connect.AssertEqual(t, *model.GetSolanaPaymentIntent(ctx, chainReference).TxSignature, chainSignature)
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, chainNetworkId, model.SubscriptionMarketSolana).count, 1)

		// without the fault, the next run reads the transaction again
		paymentReconcilePurchaseFault = nil
		result = test.reconcile(false)
		connect.AssertEqual(t, len(test.panics(result)), 0)
		connect.AssertEqual(t, *model.GetSolanaPaymentIntent(ctx, receiverReference).TxSignature, receiverSignature)
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, receiverNetworkId, model.SubscriptionMarketSolana).count, 1)
	})
}

// A panic in one transaction's step of the chain leg is its error event, and
// the leg goes on to the next reference.
func TestSolanaReconcileChainLegGoesOnPastAPanic(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		signatures := map[string]string{}
		references := map[string]string{}
		networkIds := map[string]server.Id{}
		for i, name := range []string{"chainone", "chaintwo"} {
			networkId, reference, amountMicro := test.quote(name, 6, int64(2561+i), 50*time.Minute)
			signature := solanaAmountLegTestSignature(name)
			test.rpc.tokenAccountHistories[reference] = []*solanaReceiverFakeTransaction{
				solanaReceiverFakeTransfer(
					signature, uint64(8100+i), test.now.Add(-40*time.Minute),
					solanaAmountLegTestExchange, solanaAmountLegTestExchangeToken,
					solanaAmountLegTestReceiver, "SyntheticAmountReceiverOtherToken111111111",
					amountMicro, reference,
				),
			}
			signatures[name] = signature
			references[name] = reference
			networkIds[name] = networkId
		}
		solanaFollowupTestFault(t, signatures["chainone"])

		result := test.reconcile(false)
		connect.AssertEqual(t, test.panics(result), map[string]bool{signatures["chainone"]: true})
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, references["chainone"]).TxSignature, (*string)(nil))
		connect.AssertEqual(t, *model.GetSolanaPaymentIntent(ctx, references["chaintwo"]).TxSignature, signatures["chaintwo"])
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkIds["chaintwo"], model.SubscriptionMarketSolana).count, 1)
	})
}
