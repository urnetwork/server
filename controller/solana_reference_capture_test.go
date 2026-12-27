package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/mr-tron/base58"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// What keeps a Solana Pay payment on the intent that gave it its reference
// (solana_reference_guard.go), without Postgres. The database-backed tests
// through the routes, the webhook and the reconcile are in
// solana_reference_capture_db_test.go.

// Of a payment's account keys, only the buyer's reference is a candidate: the
// mint, the programs, our receiver's token account and the signers are not.
func TestSolanaReferenceCandidatesLeaveOutRoleAccounts(t *testing.T) {
	reference := solanaSyntheticReference("role-buyer")
	transaction := solanaTestRoleAccountPayment(reference, "sig-role-candidates", 3.5, time.Date(2026, 11, 8, 21, 0, 0, 0, time.UTC))
	connect.AssertEqual(t, solanaReferenceCandidates(transaction), []string{reference})

	// a payment with no reference has no candidate at all: it is matched by
	// its amount only
	memoless := solanaTestRoleAccountPayment("", "sig-role-candidates-memoless", 3.5, time.Date(2026, 11, 8, 21, 0, 0, 0, time.UTC))
	connect.AssertEqual(t, solanaReferenceCandidates(memoless), []string{})
}

// A transaction read from the chain marks its signers and writable keys: a
// reference is neither.
func TestSolanaReferenceCandidatesLeaveOutSignersAndWritableKeys(t *testing.T) {
	reference := solanaSyntheticReference("role-parsed-buyer")
	signer := solanaSyntheticReference("role-parsed-signer")
	writable := solanaSyntheticReference("role-parsed-writable")
	transaction := &SolanaTransaction{
		AccountData: []AccountData{
			{Account: signer, signerOrWritable: true},
			{Account: writable, signerOrWritable: true},
			{Account: reference},
		},
	}
	connect.AssertEqual(t, solanaReferenceCandidates(transaction), []string{reference})
}

// No intent is opened under a reference that is not a canonical 32-byte
// public key, or under an account every payment to us names in another role.
// The refusal comes before any lookup: the network name is left empty, which
// the route refused next, before this fix, for every one of these.
func TestPayDataSolanaIntentRefusesRoleAccountReferences(t *testing.T) {
	installSyntheticPro(t)
	dataPackTestInstall(t, dataPackTestSkus()...)
	clientSession := session.Testing_CreateClientSession(context.Background(), nil)
	key := solanaSyntheticReference("refused-route")
	refused := []string{
		"",
		"abcdefgh",
		"has a space in it",
		// 31 bytes
		base58.Encode(make([]byte, 31)),
		// a leading zero byte more: 33 bytes
		"1" + key,
		solanaUsdcMint,
		solanaReceiverAddresses[0],
		solanaReceiverTokenAccounts()[0],
		"11111111111111111111111111111111",
		"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA",
		"ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL",
		solanaMemoProgramIds[0],
		solanaMemoProgramIds[1],
		"ComputeBudget111111111111111111111111111111",
	}
	for _, reference := range refused {
		result, err := PayDataSolanaIntent(&PayDataSolanaIntentArgs{
			ItemId:      StripeItemData1Tib,
			NetworkName: " ",
			Reference:   reference,
		}, clientSession)
		connect.AssertEqual(t, err, nil)
		if result.Error == nil || result.Error.Message != "Invalid payment reference." {
			t.Errorf("reference %q: got %+v, want the invalid reference refusal", reference, result.Error)
		}
	}

	// a client's reference (32 random bytes) passes on to the next check
	result, err := PayDataSolanaIntent(&PayDataSolanaIntentArgs{
		ItemId:      StripeItemData1Tib,
		NetworkName: " ",
		Reference:   key,
	}, clientSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.Error.Code, PurchaseErrorCodeNetworkNameRequired)
}

func TestSolanaValidIntentReference(t *testing.T) {
	connect.AssertEqual(t, solanaValidIntentReference(solanaSyntheticReference("valid")), true)
	connect.AssertEqual(t, solanaValidIntentReference("7Gk3sQx9pLmN2vB4cD6eF8hJ1kM5nP7rS9tU2wY4zA6B"), true)
	connect.AssertEqual(t, solanaValidIntentReference(""), false)
	connect.AssertEqual(t, solanaValidIntentReference(" "+solanaSyntheticReference("valid")), false)
	connect.AssertEqual(t, solanaValidIntentReference(solanaUsdcMint), false)
	for _, receiver := range solanaReceiverAddresses {
		connect.AssertEqual(t, solanaValidIntentReference(receiver), false)
	}
	for _, tokenAccount := range solanaReceiverTokenAccounts() {
		connect.AssertEqual(t, solanaValidIntentReference(tokenAccount), false)
	}
	for _, programId := range solanaWellKnownProgramIds {
		connect.AssertEqual(t, solanaValidIntentReference(programId), false)
	}
	// the token accounts of both token programs, for every receiver
	connect.AssertEqual(t, len(solanaReceiverTokenAccounts()), 2*len(solanaReceiverAddresses))
}

// A payment naming two open intents credits neither: it is recorded for an
// operator with both in its note, and not matched by its amount either.
func TestSolanaDecisionCreditsNoAmbiguousReference(t *testing.T) {
	sentAt := time.Date(2026, 11, 8, 21, 0, 0, 0, time.UTC)
	first := solanaSyntheticReference("ambiguous-first")
	second := solanaSyntheticReference("ambiguous-second")
	expiresAt := sentAt.Add(time.Hour)
	lookups := &solanaFakePaymentLookups{intents: []*model.SolanaPaymentIntent{
		{PaymentReference: first, NetworkId: server.NewId(), ExpectedAmountUsd: 3.001, SubscriptionPlan: StripeItemData1Tib, CreatedAt: sentAt.Add(-time.Minute), ExpiresAt: &expiresAt},
		{PaymentReference: second, NetworkId: server.NewId(), ExpectedAmountUsd: 3.001, SubscriptionPlan: StripeItemData1Tib, CreatedAt: sentAt.Add(-time.Minute), ExpiresAt: &expiresAt},
	}}
	transaction := solanaTestRoleAccountPayment(first, "sig-ambiguous", 3.001, sentAt)
	transaction.AccountData = append(transaction.AccountData, AccountData{Account: second})

	decision := solanaDecidePayment(transaction, lookups)
	connect.AssertEqual(t, decision.action, solanaPaymentActionRecord)
	connect.AssertEqual(t, decision.intent, (*model.PaymentIntentSearchResult)(nil))
	connect.AssertEqual(t, decision.unfulfilled.Reason, model.SolanaUnfulfilledReasonNoIntent)
	connect.AssertEqual(t, decision.unfulfilled.MatchNote != nil, true)
	connect.AssertEqual(t, slices.Contains(decision.unfulfilled.ReferenceCandidates, first), true)
	connect.AssertEqual(t, slices.Contains(decision.unfulfilled.ReferenceCandidates, second), true)
}

// An intent made after the payment was sent did not give it its reference:
// it is not matched, whatever the payment names.
func TestSolanaDecisionSkipsAnIntentMadeAfterThePayment(t *testing.T) {
	sentAt := time.Date(2026, 11, 8, 21, 0, 0, 0, time.UTC)
	reference := solanaSyntheticReference("made-after")
	createdAt := sentAt.Add(solanaMemolessClockSkew + time.Minute)
	expiresAt := createdAt.Add(time.Hour)
	lookups := &solanaFakePaymentLookups{intents: []*model.SolanaPaymentIntent{
		{PaymentReference: reference, NetworkId: server.NewId(), ExpectedAmountUsd: 3.001, SubscriptionPlan: StripeItemData1Tib, CreatedAt: createdAt, ExpiresAt: &expiresAt},
	}}
	decision := solanaDecidePayment(solanaTestRoleAccountPayment(reference, "sig-made-after", 3.001, sentAt), lookups)
	connect.AssertEqual(t, decision.action, solanaPaymentActionRecord)

	// within the clock skew it is the payment's
	lookups.intents[0].CreatedAt = sentAt.Add(solanaMemolessClockSkew - time.Second)
	decision = solanaDecidePayment(solanaTestRoleAccountPayment(reference, "sig-made-after", 3.001, sentAt), lookups)
	connect.AssertEqual(t, decision.action, solanaPaymentActionCredit)
	connect.AssertEqual(t, decision.intent.PaymentReference, reference)
}

// A record made before the candidates left out role accounts kept every
// account key: the reconcile's reference leg drops the well-known accounts
// and the sender from them.
func TestSolanaStoredReferenceCandidatesLeaveOutWellKnownAccounts(t *testing.T) {
	reference := solanaSyntheticReference("stored-buyer")
	sender := solanaSyntheticReference("stored-sender")
	payment := &model.UnfulfilledSolanaPayment{
		SenderAccount: &sender,
		ReferenceCandidates: []string{
			sender,
			"11111111111111111111111111111111",
			"ComputeBudget111111111111111111111111111111",
			solanaUsdcMint,
			solanaReceiverAddresses[0],
			solanaReceiverTokenAccounts()[0],
			"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA",
			reference,
		},
	}
	connect.AssertEqual(t, solanaStoredReferenceCandidates(payment), []string{reference})
}

// The programs a USDC payment's transaction can carry besides the token, memo,
// system and compute budget programs: the guard program a wallet adds to a
// transfer, a swap aggregator a wallet pays through, the Shopify Solana Pay
// app's payment program (solanaShopifyPayProgramIds) and the native programs
// and sysvars the set left out; and the wrapped SOL mint a swapped payment
// names. Each is a fact of the chain that any number of payments name, never a
// reference a buyer generated.
var solanaTestPaymentProgramReferences = []string{
	// the wallet guard program (Lighthouse)
	"L2TExMFKdjpN9kozasaurPirfHy9P8sbXoAN1qA3S95",
	// the swap aggregator (Jupiter v6)
	"JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4",
	solanaShopifyPayProgramIds[0],
	"Config1111111111111111111111111111111111111",
	"Ed25519SigVerify111111111111111111111111111",
	"KeccakSecp256k11111111111111111111111111111",
	"Sysvar1111111111111111111111111111111111111",
	"SysvarEpochRewards1111111111111111111111111",
	"SysvarS1otHistory11111111111111111111111111",
	// the wrapped SOL mint
	"So11111111111111111111111111111111111111112",
}

// No intent is opened under a program a payment's transaction names in
// another role. The refusal comes before any lookup: the network name is left
// empty, which the route refused next, before this fix, for every one of
// these.
func TestPayDataSolanaIntentRefusesPaymentProgramReferences(t *testing.T) {
	installSyntheticPro(t)
	dataPackTestInstall(t, dataPackTestSkus()...)
	clientSession := session.Testing_CreateClientSession(context.Background(), nil)
	for _, reference := range solanaTestPaymentProgramReferences {
		result, err := PayDataSolanaIntent(&PayDataSolanaIntentArgs{
			ItemId:      StripeItemData1Tib,
			NetworkName: " ",
			Reference:   reference,
		}, clientSession)
		connect.AssertEqual(t, err, nil)
		if result.Error == nil || result.Error.Message != "Invalid payment reference." {
			t.Errorf("reference %q: got %+v, want the invalid reference refusal", reference, result.Error)
		}
	}
}

// A record made before the candidates left out role accounts kept every
// account key, the programs a wallet added included: the reconcile's
// reference leg drops them with the other well-known accounts.
func TestSolanaStoredReferenceCandidatesLeaveOutPaymentPrograms(t *testing.T) {
	reference := solanaSyntheticReference("stored-program-buyer")
	candidates := append(slices.Clone(solanaTestPaymentProgramReferences), reference)
	payment := &model.UnfulfilledSolanaPayment{ReferenceCandidates: candidates}
	connect.AssertEqual(t, solanaStoredReferenceCandidates(payment), []string{reference})
}
