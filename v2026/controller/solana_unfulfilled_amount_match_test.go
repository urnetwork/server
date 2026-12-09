package controller

// The webhook's decision past the memo grace (solanaDecidePaymentPastMemoGrace)
// for a USDC payment whose memo matched no intent, with the intents in memory
// (solanaFakePaymentLookups). The reconcile's amount leg acts on it; its
// database-backed tests are solana_unfulfilled_amount_match_db_test.go. Fixed
// clock, fixed amounts, synthetic accounts.

import (
	"testing"
	"time"

	"github.com/mr-tron/base58"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A memo an exchange adds to its withdrawals: its own, naming no intent.
const solanaAmountMatchTestExchangeMemo = "synthetic-exchange-memo-1001"

// solanaMemolessPayment with the exchange's memo instruction.
func solanaExchangeMemoPayment(signature string, amountUsd float64, sentAt time.Time) *SolanaTransaction {
	payment := solanaMemolessPayment(signature, solanaReceiverAddresses[0], amountUsd, sentAt)
	payment.Instructions = []Instruction{{
		ProgramId: "MemoSq4gqABAXKb96qnH8TysNcWxMyWCqXgDLGmfcHr",
		Data:      base58.Encode([]byte(solanaAmountMatchTestExchangeMemo)),
	}}
	return payment
}

// The reported shape: one open intent quoted exactly the amount, and a payment
// of exactly that amount two minutes later from an exchange whose memo
// matches no intent. As it arrives the webhook records it (the reference of
// another payment of the intent must win); past the memo grace it is the
// intent's, as a payment without a memo would be.
func TestSolanaExchangeMemoPaymentIsMatchedByAmountPastTheGrace(t *testing.T) {
	networkId := server.NewId()
	lookups := &solanaFakePaymentLookups{
		intents: []*model.SolanaPaymentIntent{
			solanaMemolessIntent("amount-match-ref-1", networkId, 6.002417),
			// another open quote, another unique amount
			solanaMemolessIntent("amount-match-ref-2", server.NewId(), 6.000913),
		},
	}
	payment := solanaExchangeMemoPayment("sig-amount-match-1", 6.002417, solanaMemolessQuoteTime.Add(2*time.Minute))

	arriving := solanaDecidePayment(payment, lookups)
	connect.AssertEqual(t, arriving.action, solanaPaymentActionRecord)
	connect.AssertEqual(t, *arriving.unfulfilled.MatchNote, "memo-less: not matched by amount: the transaction carries a memo that matched no open intent")

	decision := solanaDecidePaymentPastMemoGrace(payment, lookups)
	if decision.action != solanaPaymentActionCredit {
		t.Fatalf("an exact payment past the grace whose memo matched no intent was not credited: action=%d", decision.action)
	}
	connect.AssertEqual(t, decision.intent.PaymentReference, "amount-match-ref-1")
	connect.AssertEqual(t, *decision.intent.NetworkId, networkId)
	connect.AssertEqual(t, decision.intent.SubscriptionPlan, model.SolanaPlanYearly)
	connect.AssertEqual(t, decision.tokenAmountUsd, 6.002417)
}

// Past the grace, a memo payment is credited only on the match a payment
// without a memo needs. Everything else is recorded, as before, and nothing is
// credited: an off amount (a fee taken, a typo), two intents quoted the amount,
// the intent paid, outside its window, two transfers, or its crypto invoice
// credited, voided, refunded or holding a payment for sanctions screening.
func TestSolanaExchangeMemoPaymentPastTheGraceNeedsAnUnambiguousMatch(t *testing.T) {
	sentAt := solanaMemolessQuoteTime.Add(2 * time.Minute)
	paidSignature := "sig-amount-match-earlier"
	paid := solanaMemolessIntent("amount-match-paid", server.NewId(), 6.002417)
	paid.TxSignature = &paidSignature
	held := func(reference string, hold string) *model.SolanaPaymentIntent {
		intent := solanaMemolessIntent(reference, server.NewId(), 6.002417)
		intent.InvoiceHold = hold
		return intent
	}

	twoTransfers := solanaExchangeMemoPayment("sig-amount-match-split", 6.002417, sentAt)
	twoTransfers.TokenTransfers = append(twoTransfers.TokenTransfers, TokenTransfer{
		Mint:            solanaUsdcMint,
		FromUserAccount: solanaMemolessSender,
		ToUserAccount:   solanaReceiverAddresses[0],
		TokenAmount:     1,
	})

	cases := []struct {
		name        string
		intents     []*model.SolanaPaymentIntent
		transaction *SolanaTransaction
		note        string
	}{
		{
			name:        "short by an exchange's fee",
			intents:     []*model.SolanaPaymentIntent{solanaMemolessIntent("amount-match-a", server.NewId(), 6.002417)},
			transaction: solanaExchangeMemoPayment("sig-amount-match-fee", 5.502417, sentAt),
			note:        "memo-less: no intent was quoted 5.502417 USDC",
		},
		{
			name:        "one micro-USDC off, a typo",
			intents:     []*model.SolanaPaymentIntent{solanaMemolessIntent("amount-match-b", server.NewId(), 6.002417)},
			transaction: solanaExchangeMemoPayment("sig-amount-match-typo", 6.002418, sentAt),
			note:        "memo-less: no intent was quoted 6.002418 USDC",
		},
		{
			name: "two intents quoted the amount",
			intents: []*model.SolanaPaymentIntent{
				solanaMemolessIntent("amount-match-c", server.NewId(), 6.002417),
				solanaMemolessIntent("amount-match-d", server.NewId(), 6.002417),
			},
			transaction: solanaExchangeMemoPayment("sig-amount-match-ambiguous", 6.002417, sentAt),
			note:        "memo-less: ambiguous: 2 intents were quoted 6.002417 USDC: amount-match-c, amount-match-d",
		},
		{
			name:        "the intent was already paid",
			intents:     []*model.SolanaPaymentIntent{paid},
			transaction: solanaExchangeMemoPayment("sig-amount-match-second", 6.002417, sentAt),
		},
		{
			name:        "sent after the quote expired",
			intents:     []*model.SolanaPaymentIntent{solanaMemolessIntent("amount-match-e", server.NewId(), 6.002417)},
			transaction: solanaExchangeMemoPayment("sig-amount-match-late", 6.002417, solanaMemolessQuoteTime.Add(time.Hour+time.Second)),
		},
		{
			name:        "sent before the quote was made",
			intents:     []*model.SolanaPaymentIntent{solanaMemolessIntent("amount-match-f", server.NewId(), 6.002417)},
			transaction: solanaExchangeMemoPayment("sig-amount-match-early", 6.002417, solanaMemolessQuoteTime.Add(-time.Hour)),
		},
		{
			name:        "two transfers to our addresses",
			intents:     []*model.SolanaPaymentIntent{solanaMemolessIntent("amount-match-g", server.NewId(), 6.002417)},
			transaction: twoTransfers,
			note:        "memo-less: not matched by amount: 2 USDC transfers to our addresses",
		},
		{
			name:        "its invoice is credited",
			intents:     []*model.SolanaPaymentIntent{held("amount-match-h", model.SolanaInvoiceHoldCredited)},
			transaction: solanaExchangeMemoPayment("sig-amount-match-credited", 6.002417, sentAt),
		},
		{
			name:        "its invoice was voided",
			intents:     []*model.SolanaPaymentIntent{held("amount-match-i", model.SolanaInvoiceHoldVoided)},
			transaction: solanaExchangeMemoPayment("sig-amount-match-voided", 6.002417, sentAt),
		},
		{
			name:        "its invoice was refunded",
			intents:     []*model.SolanaPaymentIntent{held("amount-match-j", model.SolanaInvoiceHoldRefunded)},
			transaction: solanaExchangeMemoPayment("sig-amount-match-refunded", 6.002417, sentAt),
		},
		{
			name:        "its invoice holds a payment for sanctions screening",
			intents:     []*model.SolanaPaymentIntent{held("amount-match-k", model.SolanaInvoiceHoldScreening)},
			transaction: solanaExchangeMemoPayment("sig-amount-match-screening", 6.002417, sentAt),
		},
	}
	for _, c := range cases {
		decision := solanaDecidePaymentPastMemoGrace(c.transaction, &solanaFakePaymentLookups{intents: c.intents})
		if decision.action != solanaPaymentActionRecord {
			t.Fatalf("%s: action=%d, want the payment recorded and not credited", c.name, decision.action)
		}
		connect.AssertEqual(t, decision.unfulfilled.Reason, model.SolanaUnfulfilledReasonNoIntent)
		connect.AssertEqual(t, decision.unfulfilled.TxSignature, c.transaction.Signature)
		if c.note != "" && *decision.unfulfilled.MatchNote != c.note {
			t.Fatalf("%s: note %q, want %q", c.name, *decision.unfulfilled.MatchNote, c.note)
		}
	}

	// the hold reads in the note support gets
	decision := solanaDecidePaymentPastMemoGrace(
		solanaExchangeMemoPayment("sig-amount-match-note", 6.002417, sentAt),
		&solanaFakePaymentLookups{intents: []*model.SolanaPaymentIntent{held("amount-match-l", model.SolanaInvoiceHoldVoided)}},
	)
	connect.AssertEqual(t, decision.action, solanaPaymentActionRecord)
	note := *decision.unfulfilled.MatchNote
	connect.AssertEqual(t, len(model.SolanaMatchNoteNetworkIds(note)), 1)
	connect.AssertEqual(t, note[len(note)-len(": its crypto invoice is voided"):], ": its crypto invoice is voided")
}

// Past the grace a payment's reference still comes first: a memo that names
// an open intent credits that intent, by its reference, whatever the amount
// would match.
func TestSolanaMemoPaymentPastTheGraceMatchesItsReferenceFirst(t *testing.T) {
	networkId := server.NewId()
	lookups := &solanaFakePaymentLookups{
		intents: []*model.SolanaPaymentIntent{
			solanaMemolessIntent("amount-match-named", networkId, 40.004317),
			solanaMemolessIntent("amount-match-other", server.NewId(), 40.000001),
		},
	}
	payment := solanaMemolessPayment("sig-amount-match-reference", solanaReceiverAddresses[0], 40.004317, solanaMemolessQuoteTime.Add(2*time.Minute))
	payment.Instructions = []Instruction{{
		ProgramId: "MemoSq4gqABAXKb96qnH8TysNcWxMyWCqXgDLGmfcHr",
		Data:      base58.Encode([]byte("amount-match-named")),
	}}
	for _, decision := range []*solanaPaymentDecision{
		solanaDecidePayment(payment, lookups),
		solanaDecidePaymentPastMemoGrace(payment, lookups),
	} {
		connect.AssertEqual(t, decision.action, solanaPaymentActionCredit)
		connect.AssertEqual(t, decision.intent.PaymentReference, "amount-match-named")
		connect.AssertEqual(t, *decision.intent.NetworkId, networkId)
	}
}
