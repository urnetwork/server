package controller

import (
	"context"
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"github.com/mr-tron/base58"
	"github.com/solana-foundation/solana-go/v2"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Database-backed tests of what keeps a Solana Pay payment on the intent that
// gave it its reference (solana_reference_guard.go), through the real routes,
// the real webhook and the real reconcile. The hermetic pieces are in
// solana_reference_capture_test.go.

// The system program's id: the all-zero key, named by every payment that
// creates an account or advances a durable nonce.
const solanaTestSystemProgram = "11111111111111111111111111111111"

// solanaSyntheticReference is a synthetic Solana Pay reference: the canonical
// base58 of 32 bytes derived from seed, so a test names it and it is a valid
// reference, as a client makes one (32 random bytes).
func solanaSyntheticReference(seed string) string {
	sum := sha256.Sum256([]byte("urnetwork/test/solana-reference/" + seed))
	return base58.Encode(sum[:])
}

// The USDC token account of our first receiving address under the token
// program.
func solanaTestReceiverTokenAccount() string {
	tokenAccount, _, err := solana.FindAssociatedTokenAddress(
		solana.MustPublicKeyFromBase58(solanaReceiverAddresses[0]),
		solana.MustPublicKeyFromBase58(solanaUsdcMint),
	)
	if err != nil {
		panic(err)
	}
	return tokenAccount.String()
}

// The synthetic accounts of solanaTestRoleAccountPayment.
var (
	solanaTestRoleFeePayer       = solanaSyntheticReference("role-fee-payer")
	solanaTestRoleNonceAuthority = solanaSyntheticReference("role-nonce-authority")
	solanaTestRoleNonceAccount   = solanaSyntheticReference("role-nonce-account")
	solanaTestRoleSourceAccount  = solanaSyntheticReference("role-source-token-account")
)

// solanaTestRoleAccountPayment is a USDC payment shaped as an exchange
// withdrawal sends one: a durable nonce (the system program's advanceNonce),
// a compute budget, a fee payer and a nonce authority that both sign, the
// exchange's USDC account whose balance falls, our receiver's USDC account
// whose balance rises, and, when reference is set, the buyer's Solana Pay
// reference as a read-only account of the transfer. Every account but the
// reference is synthetic or a program id, in a role a reference never has.
func solanaTestRoleAccountPayment(reference string, signature string, amountUsd float64, sentAt time.Time) *SolanaTransaction {
	receiverTokenAccount := solanaTestReceiverTokenAccount()
	tokenProgram := "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	computeBudget := "ComputeBudget111111111111111111111111111111"

	transferAccounts := []string{solanaTestRoleSourceAccount, receiverTokenAccount, solanaTestRoleNonceAuthority}
	accountData := []AccountData{
		{Account: solanaTestRoleFeePayer, NativeBalanceChange: -5000},
		{Account: solanaTestRoleNonceAuthority},
		{Account: solanaTestRoleSourceAccount, TokenBalanceChanges: []TokenBalanceChange{{
			Mint: solanaUsdcMint, TokenAccount: solanaTestRoleSourceAccount, UserAccount: solanaTestRoleNonceAuthority,
		}}},
		{Account: solanaTestRoleNonceAccount},
		{Account: receiverTokenAccount, TokenBalanceChanges: []TokenBalanceChange{{
			Mint: solanaUsdcMint, TokenAccount: receiverTokenAccount, UserAccount: solanaReceiverAddresses[0],
		}}},
		{Account: solanaTestSystemProgram},
		{Account: computeBudget},
		{Account: tokenProgram},
		{Account: solanaUsdcMint},
	}
	if reference != "" {
		transferAccounts = append(transferAccounts, reference)
		accountData = append(accountData, AccountData{Account: reference})
	}
	return &SolanaTransaction{
		Type:      "TRANSFER",
		Signature: signature,
		Timestamp: sentAt.Unix(),
		FeePayer:  solanaTestRoleFeePayer,
		TokenTransfers: []TokenTransfer{{
			Mint:             solanaUsdcMint,
			FromTokenAccount: solanaTestRoleSourceAccount,
			FromUserAccount:  solanaTestRoleNonceAuthority,
			ToTokenAccount:   receiverTokenAccount,
			ToUserAccount:    solanaReceiverAddresses[0],
			TokenAmount:      amountUsd,
		}},
		AccountData: accountData,
		Instructions: []Instruction{
			{ProgramId: solanaTestSystemProgram, Accounts: []string{solanaTestRoleNonceAccount, solanaTestRoleNonceAuthority}},
			{ProgramId: computeBudget},
			{ProgramId: tokenProgram, Accounts: transferAccounts},
		},
	}
}

// A buyer's payment names, besides the buyer's reference, the accounts every
// such payment names: the system program, the mint, the token accounts, the
// signers. With an open intent under one of them (here the system program, as
// a row made before the routes refused it), the buyer's intent is credited
// and the other stays open.
func TestSolanaWebhookCreditsTheBuyerNotARoleAccountIntent(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()

		// opened first, under the system program
		otherNetworkId, _, _ := cryptoDbTestNetwork(t, ctx, "refcaptureother")
		connect.AssertEqual(t, model.CreateSolanaPaymentIntentForNetwork(
			ctx, solanaTestSystemProgram, otherNetworkId, 1, StripeItemData1Tib, server.NowUtc().Add(24*time.Hour),
		), nil)

		buyerNetworkId, _, buyerSession := cryptoDbTestNetwork(t, ctx, "refcapturebuyer")
		buyerReference := solanaSyntheticReference("capture-buyer")
		quote, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{
			Reference: buyerReference,
			Plan:      model.SolanaPlanMonthly,
		}, buyerSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, quote.Error, (*SolanaPaymentIntentError)(nil))

		signature := "sig-refcapture-buyer"
		_, err = HeliusWebhook(
			[]*SolanaTransaction{solanaTestRoleAccountPayment(buyerReference, signature, quote.AmountUsd, server.NowUtc())},
			session.Testing_CreateClientSession(ctx, nil),
		)
		connect.AssertEqual(t, err, nil)

		buyer := model.GetSolanaPaymentIntent(ctx, buyerReference)
		if buyer.TxSignature == nil || *buyer.TxSignature != signature {
			t.Fatalf("the buyer's intent was not credited by the buyer's payment: %v", buyer.TxSignature)
		}
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, solanaTestSystemProgram).TxSignature, (*string)(nil))
		connect.AssertEqual(t, model.IsProNetwork(ctx, buyerNetworkId), true)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, otherNetworkId)), 0)
	})
}

// A payment naming two open intents credits neither: either credit could give
// one buyer's payment to another. It is recorded for an operator, with both
// intents in its note.
func TestSolanaWebhookCreditsNoPaymentNamingTwoIntents(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()

		firstNetworkId, _, firstSession := cryptoDbTestNetwork(t, ctx, "refambiguousfirst")
		firstReference := solanaSyntheticReference("ambiguous-first")
		firstQuote, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{Reference: firstReference, Plan: model.SolanaPlanMonthly}, firstSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, firstQuote.Error, (*SolanaPaymentIntentError)(nil))

		secondNetworkId, _, secondSession := cryptoDbTestNetwork(t, ctx, "refambiguoussecond")
		secondReference := solanaSyntheticReference("ambiguous-second")
		secondQuote, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{Reference: secondReference, Plan: model.SolanaPlanMonthly}, secondSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, secondQuote.Error, (*SolanaPaymentIntentError)(nil))

		signature := "sig-refambiguous"
		transaction := solanaTestRoleAccountPayment(firstReference, signature, max(firstQuote.AmountUsd, secondQuote.AmountUsd), server.NowUtc())
		transaction.AccountData = append(transaction.AccountData, AccountData{Account: secondReference})
		_, err = HeliusWebhook([]*SolanaTransaction{transaction}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)

		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, firstReference).TxSignature, (*string)(nil))
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, secondReference).TxSignature, (*string)(nil))
		connect.AssertEqual(t, model.IsProNetwork(ctx, firstNetworkId), false)
		connect.AssertEqual(t, model.IsProNetwork(ctx, secondNetworkId), false)

		recorded, err := model.GetUnfulfilledSolanaPayment(ctx, signature)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, recorded.Reason, model.SolanaUnfulfilledReasonNoIntent)
		if recorded.MatchNote == nil ||
			!strings.Contains(*recorded.MatchNote, firstReference) ||
			!strings.Contains(*recorded.MatchNote, secondReference) {
			t.Fatalf("the record's note does not name both intents: %v", recorded.MatchNote)
		}
	})
}

// A payment recorded as no_intent keeps the account keys its reference was
// searched among. An intent opened after the payment under one of them (the
// system program, as a row made before the routes refused it, and the nonce
// account, which is any key to the route) is not credited with it by the
// reconcile's reference leg, and the record stays for an operator.
func TestSolanaReconcileCreditsNoIntentMadeAfterThePayment(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		newSolanaReconcileTestEnv(t)
		cryptoTestResetLimiters()

		// a memo-less exchange withdrawal, sent three days ago, that matched
		// no intent and was recorded with every account key it named
		signature := "sig-refcapture-recorded"
		sentAt := server.NowUtc().Add(-72 * time.Hour)
		payment := solanaTestRoleAccountPayment("", signature, 4.01, sentAt)
		candidates := []string{}
		for _, accountData := range payment.AccountData {
			candidates = append(candidates, accountData.Account)
		}
		sender := solanaTestRoleNonceAuthority
		connect.AssertEqual(t, model.RecordUnfulfilledSolanaPayment(ctx, &model.UnfulfilledSolanaPayment{
			TxSignature:         signature,
			Reason:              model.SolanaUnfulfilledReasonNoIntent,
			TokenAmountUsd:      4.01,
			ReferenceCandidates: candidates,
			TransactionTime:     &sentAt,
			SenderAccount:       &sender,
		}), nil)

		// opened now, after the payment
		systemNetworkId, _, _ := cryptoDbTestNetwork(t, ctx, "refcapturesystem")
		connect.AssertEqual(t, model.CreateSolanaPaymentIntentForNetwork(
			ctx, solanaTestSystemProgram, systemNetworkId, 1, StripeItemData1Tib, server.NowUtc().Add(24*time.Hour),
		), nil)
		nonceNetworkId, _, _ := cryptoDbTestNetwork(t, ctx, "refcapturenonce")
		quote, err := PayDataSolanaIntent(&PayDataSolanaIntentArgs{
			ItemId:      StripeItemData1Tib,
			NetworkName: "refcapturenonce",
			Reference:   solanaTestRoleNonceAccount,
		}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, quote.Error, (*PayDataCheckoutError)(nil))

		// the reconcile's other legs read the chain, which this test's rpc
		// does not serve: their errors are theirs
		RunPaymentReconciliation(reconcileTestSession(t, ctx))

		connect.AssertEqual(t, model.IsSolanaPaymentCompleted(ctx, signature), false)
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, solanaTestSystemProgram).TxSignature, (*string)(nil))
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, solanaTestRoleNonceAccount).TxSignature, (*string)(nil))
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, systemNetworkId)), 0)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, nonceNetworkId)), 0)
		_, err = model.GetUnfulfilledSolanaPayment(ctx, signature)
		connect.AssertEqual(t, err, nil)
	})
}

// No route opens an intent under an empty reference, one that is not a
// canonical public key, or an account every payment names in another role.
func TestSolanaIntentRoutesRefuseRoleAccountReferences(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		_, _, clientSession := cryptoDbTestNetwork(t, ctx, "refcaptureroutes")

		for _, reference := range []string{"", "not-a-public-key", solanaUsdcMint, solanaReceiverAddresses[0], solanaTestSystemProgram} {
			cryptoTestResetLimiters()
			quote, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{Reference: reference, Plan: model.SolanaPlanMonthly}, clientSession)
			connect.AssertEqual(t, err, nil)
			if quote.Error == nil || quote.Error.Code != PurchaseErrorCodeInvalidRequest {
				t.Errorf("plan intent under %q: got %+v, want the invalid reference refusal", reference, quote)
			}
			connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, reference), (*model.SolanaPaymentIntent)(nil))

			pack, err := PayDataSolanaIntent(&PayDataSolanaIntentArgs{
				ItemId:      StripeItemData1Tib,
				NetworkName: "refcaptureroutes",
				Reference:   reference,
			}, session.Testing_CreateClientSession(ctx, nil))
			connect.AssertEqual(t, err, nil)
			if pack.Error == nil || pack.Error.Code != PurchaseErrorCodeInvalidRequest {
				t.Errorf("data pack intent under %q: got %+v, want the invalid reference refusal", reference, pack)
			}
			connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, reference), (*model.SolanaPaymentIntent)(nil))
		}
	})
}

// Neither intent route opens an intent under a program a payment's transaction
// names in another role (solanaTestPaymentProgramReferences): the guard
// program a wallet adds, a swap aggregator, the Shopify app's payment program,
// the native programs and sysvars.
func TestSolanaIntentRoutesRefusePaymentProgramReferences(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		_, _, clientSession := cryptoDbTestNetwork(t, ctx, "refprogramroutes")

		for _, reference := range solanaTestPaymentProgramReferences {
			cryptoTestResetLimiters()
			quote, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{Reference: reference, Plan: model.SolanaPlanMonthly}, clientSession)
			connect.AssertEqual(t, err, nil)
			if quote.Error == nil || quote.Error.Code != PurchaseErrorCodeInvalidRequest {
				t.Errorf("plan intent under %q: got %+v, want the invalid reference refusal", reference, quote)
			}
			connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, reference), (*model.SolanaPaymentIntent)(nil))

			pack, err := PayDataSolanaIntent(&PayDataSolanaIntentArgs{
				ItemId:      StripeItemData1Tib,
				NetworkName: "refprogramroutes",
				Reference:   reference,
			}, session.Testing_CreateClientSession(ctx, nil))
			connect.AssertEqual(t, err, nil)
			if pack.Error == nil || pack.Error.Code != PurchaseErrorCodeInvalidRequest {
				t.Errorf("data pack intent under %q: got %+v, want the invalid reference refusal", reference, pack)
			}
			connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, reference), (*model.SolanaPaymentIntent)(nil))
		}
	})
}
