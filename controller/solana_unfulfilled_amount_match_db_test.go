package controller

// Database-backed tests of the Solana reconcile's amount leg
// (solana_unfulfilled_amount_match.go): a USDC payment of exactly an open
// intent's unique quote, sent from an exchange that adds its own memo, was
// recorded no_intent and never credited, because a memo that matched no intent
// kept it from the exact-amount match. The leg credits it once the payment is
// past the memo grace, and only when the amount names exactly one intent that
// can take the credit.
//
// Each test runs the reconcile's composed path (RunPaymentReconciliationWithOptions,
// the Solana store only) on the run's one session, with the connection guard
// of the reconcile tests. The Solana RPC is the fake of
// solana_receiver_fake_test.go, serving the payment's finalized transaction;
// the database is real (server.DefaultTestEnv). The webhook records each
// payment first, as it does on arrival. Every account, signature, memo and
// amount is synthetic. The tests name only what existed before the leg, so
// they run unchanged against the code before it.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mr-tron/base58"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The receiver, the exchange and the exchange's memo of these tests.
const (
	solanaAmountLegTestReceiver      = "SyntheticAmountReceiver111111111111111111111"
	solanaAmountLegTestReceiverToken = "SyntheticAmountReceiverToken1111111111111111"
	solanaAmountLegTestExchange      = "SyntheticExchangeHotWa11et111111111111111111"
	solanaAmountLegTestExchangeToken = "SyntheticExchangeToken111111111111111111111"
	solanaAmountLegTestMemo          = "synthetic-exchange-memo-1001"
	solanaAmountLegTestMemoProgram   = "MemoSq4gqABAXKb96qnH8TysNcWxMyWCqXgDLGmfcHr"
	// the chain-only history the fake serves the payments' transactions from;
	// no receiver owns it, so the receiver leg never reads it
	solanaAmountLegTestChain = "SyntheticAmountChainOnly1111111111111111111"
)

// One test's fake chain, with the reconcile and the webhook pointed at it.
type solanaAmountLegTest struct {
	t   testing.TB
	ctx context.Context
	rpc *fakeSolanaReceiverRpc
	// the base of the test's clock: quotes and payments are placed before it
	now  time.Time
	slot uint64
}

// Points the Solana store at the fake chain and turns it on. Call after
// disableAllReconcileStores.
func newSolanaAmountLegTest(t testing.TB, ctx context.Context) *solanaAmountLegTest {
	cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
	test := &solanaAmountLegTest{
		t:    t,
		ctx:  ctx,
		rpc:  newFakeSolanaReceiverRpc(t),
		now:  server.NowUtc(),
		slot: 5000,
	}
	previousReceivers := solanaReceiverAddresses
	previousUrl := solanaChainRpcUrl
	previousRpcFor := solanaChainRpcFor
	previousHasCredentials := solanaReconcileHasCredentials
	solanaReceiverAddresses = []string{solanaAmountLegTestReceiver}
	solanaChainRpcUrl = func() (string, bool) { return "https://synthetic.invalid/?api-key=synthetic", true }
	solanaChainRpcFor = func(rpcUrl string) solanaChainRpc { return test.rpc }
	solanaReconcileHasCredentials = func() bool { return true }
	solanaParsedTransactions.reset()
	t.Cleanup(func() {
		solanaReceiverAddresses = previousReceivers
		solanaChainRpcUrl = previousUrl
		solanaChainRpcFor = previousRpcFor
		solanaReconcileHasCredentials = previousHasCredentials
		solanaParsedTransactions.reset()
	})
	return test
}

// A monthly plan quote for a new network, made quotedAgo before the test's
// clock and open for an hour, with the unique suffix suffixMicro. Returns the
// network, the reference and the quote in micro-USDC.
func (self *solanaAmountLegTest) quote(name string, priceUsd float64, suffixMicro int64, quotedAgo time.Duration) (server.Id, string, int64) {
	networkId, _, _ := cryptoDbTestNetwork(self.t, self.ctx, "amountleg"+name)
	reference := "SyntheticAmountLegRef" + name + strings.Repeat("1", 22-len(name))
	createdAt := self.now.Add(-quotedAgo)
	amountUsd, err := model.CreateSolanaPaymentIntentWithUniqueAmount(
		self.ctx,
		reference,
		networkId,
		priceUsd,
		model.SolanaPlanMonthly,
		createdAt.Add(time.Hour),
		func() int64 { return suffixMicro },
	)
	connect.AssertEqual(self.t, err, nil)
	amountMicro := model.SolanaUsdToMicro(amountUsd)
	connect.AssertEqual(self.t, amountMicro, model.SolanaUsdToMicro(priceUsd)+suffixMicro)
	// the quote was made back then
	cryptoDbExec(
		self.ctx,
		`UPDATE solana_payment_intent SET created_at = $2, expires_at = $3 WHERE payment_reference = $1`,
		reference,
		createdAt,
		createdAt.Add(time.Hour),
	)
	return networkId, reference, amountMicro
}

// A synthetic transaction signature for name.
func solanaAmountLegTestSignature(name string) string {
	return "SyntheticAmountLegSig" + name + strings.Repeat("1", 66-len(name))
}

// An exchange's withdrawal of amountMicro to our receiver, sent sentAgo before
// the test's clock with the exchange's memo: put on the fake chain (finalized,
// jsonParsed), then delivered to the Helius webhook, which records it.
func (self *solanaAmountLegTest) pay(name string, amountMicro int64, sentAgo time.Duration) string {
	signature := solanaAmountLegTestSignature(name)
	sentAt := self.now.Add(-sentAgo)

	self.slot += 1
	onChain := solanaReceiverFakeTransfer(
		signature, self.slot, sentAt,
		solanaAmountLegTestExchange, solanaAmountLegTestExchangeToken,
		solanaAmountLegTestReceiver, solanaAmountLegTestReceiverToken,
		amountMicro,
	)
	message := onChain.parsed["transaction"].(map[string]any)["message"].(map[string]any)
	message["instructions"] = append(message["instructions"].([]any), map[string]any{
		"program":   "spl-memo",
		"programId": solanaAmountLegTestMemoProgram,
		"parsed":    solanaAmountLegTestMemo,
	})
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
		Instructions: []Instruction{{
			ProgramId: solanaAmountLegTestMemoProgram,
			Data:      base58.Encode([]byte(solanaAmountLegTestMemo)),
		}},
	}
	webhook, err := HeliusWebhook([]*SolanaTransaction{delivery}, session.Testing_CreateClientSession(self.ctx, nil))
	connect.AssertEqual(self.t, err, nil)
	connect.AssertEqual(self.t, webhook.Message, "No payment intent found for this network ID")
	recorded, err := model.GetUnfulfilledSolanaPayment(self.ctx, signature)
	connect.AssertEqual(self.t, err, nil)
	connect.AssertEqual(self.t, recorded.Reason, model.SolanaUnfulfilledReasonNoIntent)
	return signature
}

// One real run of the Solana store, or a dry run.
func (self *solanaAmountLegTest) reconcile(dryRun bool) *PaymentReconcileRunResult {
	result, err := RunPaymentReconciliationWithOptions(
		reconcileTestSession(self.t, self.ctx),
		&PaymentReconcileRunOptions{DryRun: dryRun, Stores: []string{model.SubscriptionMarketSolana}},
	)
	connect.AssertEqual(self.t, err, nil)
	return result
}

// The run's events of action in the Solana store.
func (self *solanaAmountLegTest) events(result *PaymentReconcileRunResult, action string) []*model.PaymentReconciliationEvent {
	events := []*model.PaymentReconciliationEvent{}
	for _, event := range model.GetPaymentReconciliationEvents(self.ctx, result.RunId) {
		if event.Store == model.SubscriptionMarketSolana && event.Action == action {
			events = append(events, event)
		}
	}
	return events
}

// The network has no credit from the payment: its intent unpaid, no renewal,
// no Pro, and the payment still recorded for support.
func (self *solanaAmountLegTest) assertUncredited(networkId server.Id, reference string, signature string) {
	self.t.Helper()
	intent := model.GetSolanaPaymentIntent(self.ctx, reference)
	if intent.TxSignature != nil && *intent.TxSignature == signature {
		self.t.Fatalf("the payment consumed intent %s", reference)
	}
	connect.AssertEqual(self.t, model.IsSolanaPaymentCompleted(self.ctx, signature), false)
	_, err := model.GetUnfulfilledSolanaPayment(self.ctx, signature)
	connect.AssertEqual(self.t, err, nil)
	connect.AssertEqual(self.t, cryptoDbRenewals(self.t, self.ctx, networkId, model.SubscriptionMarketSolana).count, 0)
	connect.AssertEqual(self.t, model.IsProNetwork(self.ctx, networkId), false)
}

// The payment credited its intent once: the intent paid by it, one month's
// renewal, the network Pro, the record cleared.
func (self *solanaAmountLegTest) assertCreditedOnce(networkId server.Id, reference string, signature string) {
	self.t.Helper()
	intent := model.GetSolanaPaymentIntent(self.ctx, reference)
	if intent.TxSignature == nil || *intent.TxSignature != signature {
		self.t.Fatalf("the payment did not consume intent %s", reference)
	}
	renewal := cryptoDbRenewals(self.t, self.ctx, networkId, model.SubscriptionMarketSolana)
	connect.AssertEqual(self.t, renewal.count, 1)
	// unlinked at the credit: the renewal no longer carries the reference,
	// and the intent no longer names the network
	connect.AssertEqual(self.t, renewal.transactionId != reference, true)
	connect.AssertEqual(self.t, renewal.transactionId != "", true)
	connect.AssertEqual(self.t, intent.NetworkId, server.Id{})
	connect.AssertEqual(self.t, renewal.endTime.Sub(renewal.startTime), solanaPlanDuration(model.SolanaPlanMonthly)+manualPaymentGracePeriod)
	connect.AssertEqual(self.t, model.IsProNetwork(self.ctx, networkId), true)
	_, err := model.GetUnfulfilledSolanaPayment(self.ctx, signature)
	connect.AssertNotEqual(self.t, err, nil)
}

// The reported case: one open intent was quoted exactly the amount; two
// minutes later exactly that amount arrived from an exchange whose memo
// matched no intent. The webhook recorded it no_intent ("the transaction
// carries a memo that matched no open intent") and nothing credited it. Past
// the grace the reconcile credits it, once: a dry run first writes nothing,
// the run credits and clears the record, and a second run credits nothing.
func TestSolanaReconcileCreditsAnExactPaymentWhoseMemoMatchedNoIntent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, amountMicro := test.quote("exact", 6, 2417, 30*time.Minute)
		connect.AssertEqual(t, amountMicro, int64(6_002_417))
		signature := test.pay("exact", amountMicro, 28*time.Minute)
		recorded, err := model.GetUnfulfilledSolanaPayment(ctx, signature)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *recorded.MatchNote, "memo-less: not matched by amount: the transaction carries a memo that matched no open intent")
		test.assertUncredited(networkId, reference, signature)

		// a dry run decides and writes nothing
		dryRun := test.reconcile(true)
		connect.AssertEqual(t, len(test.events(dryRun, model.PaymentReconcileActionWouldCredit)), 1)
		test.assertUncredited(networkId, reference, signature)

		result := test.reconcile(false)
		credited := test.events(result, model.PaymentReconcileActionCredited)
		if len(credited) != 1 {
			t.Fatalf("the reconcile credited %d payments, want the exact payment whose memo matched no intent credited once", len(credited))
		}
		connect.AssertEqual(t, credited[0].Evidence, signature)
		// a crypto store's event names no network
		connect.AssertEqual(t, credited[0].NetworkId, (*server.Id)(nil))
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionError)), 0)
		test.assertCreditedOnce(networkId, reference, signature)

		// a second run, and a late delivery of the same payment, credit nothing
		again := test.reconcile(false)
		connect.AssertEqual(t, len(test.events(again, model.PaymentReconcileActionCredited)), 0)
		webhook, err := HeliusWebhook([]*SolanaTransaction{{
			Type:      "TRANSFER",
			Signature: signature,
			Timestamp: test.now.Add(-28 * time.Minute).Unix(),
			TokenTransfers: []TokenTransfer{{
				Mint:            solanaUsdcMint,
				FromUserAccount: solanaAmountLegTestExchange,
				ToUserAccount:   solanaAmountLegTestReceiver,
				TokenAmount:     model.SolanaMicroToUsd(amountMicro),
			}},
		}}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "No payment intent found for this network ID")
		test.assertCreditedOnce(networkId, reference, signature)
	})
}

// Inside the memo grace the payment stays recorded: a payment of the same
// intent that names its reference may still be on its way, and the reference
// must win.
func TestSolanaReconcileLeavesAMemoPaymentInsideTheGrace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, amountMicro := test.quote("young", 6, 2421, 5*time.Minute)
		signature := test.pay("young", amountMicro, 3*time.Minute)
		result := test.reconcile(false)
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 0)
		test.assertUncredited(networkId, reference, signature)
	})
}

// Two intents quoted the same amount: the amount names neither, and neither
// is credited.
func TestSolanaReconcileLeavesAMemoPaymentTwoIntentsWereQuoted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, amountMicro := test.quote("first", 6, 2422, 30*time.Minute)
		otherNetworkId, otherReference, _ := test.quote("second", 6, 2423, 30*time.Minute)
		// the second quote holds the same amount (a reservation that lapsed)
		cryptoDbExec(
			ctx,
			`UPDATE solana_payment_intent SET expected_amount_usd = $2, expected_amount_micro = $3 WHERE payment_reference = $1`,
			otherReference,
			model.SolanaMicroToUsd(amountMicro),
			amountMicro,
		)
		signature := test.pay("ambiguous", amountMicro, 28*time.Minute)
		result := test.reconcile(false)
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 0)
		test.assertUncredited(networkId, reference, signature)
		test.assertUncredited(otherNetworkId, otherReference, signature)
	})
}

// The intent was already paid, by a payment that named its reference. A
// second payment of the same amount from an exchange is not credited to it
// again, however often the reconcile runs.
func TestSolanaReconcileDoesNotCreditAPaidIntentTwice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, amountMicro := test.quote("paid", 6, 2424, 30*time.Minute)
		paidSignature := solanaAmountLegTestSignature("paidbyref")
		paid := solanaTestPayment(reference, paidSignature, model.SolanaMicroToUsd(amountMicro))
		paid.TokenTransfers[0].ToUserAccount = solanaAmountLegTestReceiver
		webhook, err := HeliusWebhook([]*SolanaTransaction{paid}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")

		signature := test.pay("paidagain", amountMicro, 28*time.Minute)
		for range 2 {
			result := test.reconcile(false)
			connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 0)
		}
		connect.AssertEqual(t, *model.GetSolanaPaymentIntent(ctx, reference).TxSignature, paidSignature)
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketSolana).count, 1)
		connect.AssertEqual(t, model.IsSolanaPaymentCompleted(ctx, signature), false)
		_, err = model.GetUnfulfilledSolanaPayment(ctx, signature)
		connect.AssertEqual(t, err, nil)
	})
}

// The intent's crypto invoice cannot take the credit: voided by an operator,
// refunded, or holding a payment for sanctions screening. The payment is not
// credited to it.
func TestSolanaReconcileLeavesAMemoPaymentToAnInvoiceThatCannotTakeIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		// the invoice linked to the quote, as the crypto rail links one
		invoice := func(name string, networkId server.Id, reference string, amountMicro int64) server.Id {
			_, tokenHash := cryptoNewStatusToken()
			intentId := server.NewId()
			createdAt := test.now.Add(-30 * time.Minute)
			intent := &model.CryptoPaymentIntent{
				IntentId:                 intentId,
				StatusTokenHash:          tokenHash,
				Asset:                    model.CryptoAssetUsdcSolana,
				Delivery:                 model.CryptoDeliveryNetwork,
				NetworkId:                &networkId,
				Item:                     model.SolanaPlanMonthly,
				Tier:                     "standard",
				PriceUsdNanoCents:        model.UsdToNanoCents(6),
				RegularPriceUsdNanoCents: model.UsdToNanoCents(6),
				Address:                  solanaAmountLegTestReceiver,
				SolanaReference:          &reference,
				AmountAtomic:             amountMicro,
				RateUsd:                  1,
				QuotedAt:                 createdAt,
				ExpiresAt:                createdAt.Add(time.Hour),
				CreateTime:               createdAt,
			}
			server.Tx(ctx, func(tx server.PgTx) {
				model.CreateCryptoPaymentIntentInTx(tx, ctx, intent)
			})
			return intentId
		}

		cases := []struct {
			name  string
			setup func(intentId server.Id)
		}{
			{
				name: "voided",
				setup: func(intentId server.Id) {
					cryptoDbExec(ctx, `UPDATE crypto_payment_intent SET voided_at = $2 WHERE intent_id = $1`, intentId, test.now.Add(-20*time.Minute))
				},
			},
			{
				name: "refunded",
				setup: func(intentId server.Id) {
					cryptoDbExec(ctx, `UPDATE crypto_payment_intent SET refunded_at = $2 WHERE intent_id = $1`, intentId, test.now.Add(-20*time.Minute))
				},
			},
			{
				name: "screening",
				setup: func(intentId server.Id) {
					cryptoDbExec(
						ctx,
						`
							INSERT INTO crypto_payment_receipt (asset, tx_id, output_key, intent_id, amount_atomic, first_seen_at, state, review_reason)
							VALUES ($1, $2, '0', $3, 1, $4, $5, $6)
						`,
						model.CryptoAssetUsdcSolana,
						"SyntheticHeldTx"+intentId.String(),
						intentId,
						test.now.Add(-20*time.Minute),
						model.CryptoReceiptStateReview,
						model.CryptoReviewReasonSanctionsHold,
					)
				},
			},
		}
		for i, c := range cases {
			networkId, reference, amountMicro := test.quote(c.name, 6, int64(2430+i), 30*time.Minute)
			c.setup(invoice(c.name, networkId, reference, amountMicro))
			signature := test.pay(c.name, amountMicro, 28*time.Minute)
			result := test.reconcile(false)
			if credited := test.events(result, model.PaymentReconcileActionCredited); len(credited) != 0 {
				t.Fatalf("%s: the payment was credited to an invoice that cannot take it", c.name)
			}
			test.assertUncredited(networkId, reference, signature)
		}
	})
}

// A payment off the quote, short by an exchange's fee or mistyped, is never
// credited by its amount; it stays recorded for support.
func TestSolanaReconcileLeavesAnOffAmountMemoPayment(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		// the quotes' suffixes are far apart, so no off amount is another's
		for i, offMicro := range []int64{-500_000, -1, 1, 90_000} {
			name := fmt.Sprintf("off%d", i)
			networkId, reference, amountMicro := test.quote(name, 6, int64(2440+10*i), 30*time.Minute)
			signature := test.pay(name, amountMicro+offMicro, 28*time.Minute)
			result := test.reconcile(false)
			connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 0)
			test.assertUncredited(networkId, reference, signature)
		}
	})
}

// The receiver leg credits a payment whose delivery was lost, through the
// intent's one-shot, and records the credit's onboarding (the price tier and
// the welcome offer) on the run's session. The onboarding record used to
// take a second connection while the run held its lock and its session,
// which the reconcile tests' connection guard refuses.
func TestSolanaReconcileReceiverCreditKeepsTheRunSession(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, amountMicro := test.quote("lost", 6, 2460, 50*time.Minute)
		signature := solanaAmountLegTestSignature("lost")
		test.rpc.ownerTokenAccounts[solanaAmountLegTestReceiver] = []string{solanaAmountLegTestReceiverToken}
		test.rpc.tokenAccountHistories[solanaAmountLegTestReceiverToken] = []*solanaReceiverFakeTransaction{
			solanaReceiverFakeTransfer(
				signature, 7001, test.now.Add(-40*time.Minute),
				solanaAmountLegTestExchange, solanaAmountLegTestExchangeToken,
				solanaAmountLegTestReceiver, solanaAmountLegTestReceiverToken,
				amountMicro, reference,
			),
		}

		result := test.reconcile(false)
		credited := test.events(result, model.PaymentReconcileActionCredited)
		if len(credited) != 1 {
			t.Fatalf("the receiver leg credited %d payments, want the lost delivery credited once", len(credited))
		}
		connect.AssertEqual(t, credited[0].Details["leg"], "receiver")
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionError)), 0)
		connect.AssertEqual(t, *model.GetSolanaPaymentIntent(ctx, reference).TxSignature, signature)
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketSolana).count, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
	})
}
