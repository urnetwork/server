package controller

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mr-tron/base58"
	"github.com/solana-foundation/solana-go/v2"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Buy data with USDC on Solana, without signing in.
//
// POST /pay/data/solana-intent quotes a data pack for a NAMED network and records
// the payment intent the Helius webhook (POST /pay/solana) credits when the USDC
// arrives at one of our receiving addresses. The quote names where to pay (the
// receiver and the mint, the same ones a plan intent names), so the page keeps
// no merchant address of its own. The buyer sends exactly the quoted amount
// either through a Solana Pay url, whose wallet attaches the reference as an
// account key of the transfer, or by hand from any wallet or exchange with the
// reference as the transfer MEMO. The webhook matches both
// (solanaReferenceCandidates), so there is no email, no hosted checkout and no
// code: the data lands on the network. A wallet that cannot add a memo still
// works: the quoted amount is unique, and a transfer of exactly that amount
// within the intent's window is matched by it (solana_memoless_match.go).
//
// POST /pay/data/solana-status is what the buy-data page polls while it waits.
//
// A data pack intent is a solana_payment_intent row whose subscription_plan is
// the data item id ("data_1tib", "data_10tib") instead of a plan name, which is
// how the webhook tells the two apart when it credits (solanaCreditPaymentIntent).
//
// Both endpoints are unauthenticated and per-ip rate limited.

const (
	// a hand-typed transfer from an exchange can take a while; the plan intents
	// made by a signed-in wallet flow expire after an hour
	payDataSolanaIntentDuration = 24 * time.Hour
)

const (
	PayDataSolanaStatusPending = "pending"
	PayDataSolanaStatusPaid    = "paid"
	PayDataSolanaStatusExpired = "expired"
	PayDataSolanaStatusUnknown = "unknown"
)

type PayDataSolanaIntentArgs struct {
	// a pack pro.yml sells with crypto: "data_1tib" or "data_10tib"
	ItemId string `json:"item_id"`
	// the network that receives the data. Required: with no sign-in and no
	// email, the network is the only place the data can go.
	NetworkName string `json:"network_name"`
	// the Solana Pay reference the client generated (a base58 public key). It is
	// also the transfer memo for a payment sent by hand.
	Reference string `json:"reference"`
	// true from a client that shows the payment's refund code to its buyer
	// (refund_code): only then does the intent get one, and only then is the
	// payment unlinked from the network, once final. Absent or false, it
	// stays linked until the 30-day unlink, as before refund codes, and an
	// operator refunds it by its reference
	ShowsRefundCode bool `json:"shows_refund_code,omitempty"`
}

type PayDataSolanaIntentResult struct {
	// the exact USDC amount to send: the pro.yml price plus a unique sub-cent
	// suffix (up to 6 decimals) that identifies a payment sent without the memo
	AmountUsd float64 `json:"amount_usd,omitempty"`
	Reference string  `json:"reference,omitempty"`
	// what to put in the transfer memo when paying by hand: the reference
	Memo      string     `json:"memo,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// the resolved network's name, as stored. Never its id: anyone may quote
	// for any network name, and the id is not theirs to learn
	NetworkName string `json:"network_name,omitempty"`
	// where to pay: the merchant address and the SPL token mint (USDC), both
	// base58, the same as a plan intent's. Empty from a server that predates
	// them, and then a client has nowhere to pay: it must not substitute an
	// address of its own.
	Recipient    string `json:"recipient,omitempty"`
	SplTokenMint string `json:"spl_token_mint,omitempty"`
	// the payment's refund code, the value its buyer presents to claim a
	// refund once it is paid, which names no account: once the payment is
	// credited and final the server unlinks it from the network and keeps only
	// the code's keyed hash (model/crypto_payment_refund_model.go), so it
	// cannot show the code again. Only for an intent made with
	// shows_refund_code; left out for any other. Older clients ignore it
	RefundCode string                `json:"refund_code,omitempty"`
	Error      *PayDataCheckoutError `json:"error,omitempty"`
}

// payDataSolanaIntentError is a refused intent: a `PurchaseErrorCode*` and its
// message.
func payDataSolanaIntentError(code string, message string) *PayDataSolanaIntentResult {
	return &PayDataSolanaIntentResult{
		Error: &PayDataCheckoutError{Code: code, Message: message},
	}
}

type PayDataSolanaStatusArgs struct {
	Reference string `json:"reference"`
}

// The status of a data pack intent names no network: its reference is on the
// chain for anyone to read, and anyone may ask for it, so an answer that named
// the network would link the payer's wallet to it. The page that polls already
// knows the network it named.
type PayDataSolanaStatusResult struct {
	// "pending", "paid", "expired" or "unknown"
	Status string `json:"status"`
	// the data item the intent is for, when known
	ItemId    string     `json:"item_id,omitempty"`
	AmountUsd float64    `json:"amount_usd,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// solanaIsDataPackPlan reports whether an intent's subscription_plan names a
// data item rather than a subscription plan. By the id's form alone, so an
// intent for a pack pro.yml has since dropped is refused at credit, never
// credited as a plan (an unknown plan is a year of Pro).
func solanaIsDataPackPlan(subscriptionPlan string) bool {
	return isDataPackItem(subscriptionPlan)
}

// solanaValidIntentReference reports whether a client may open an intent
// under reference: a Solana Pay reference, which the Solana Pay spec makes a
// base58 32-byte public key, in its canonical form (the memo of a payment sent
// by hand and the account key a wallet attaches are both that form), and not
// an account every payment, or any payment, names in another role
// (solanaWellKnownAccount). Every client makes it from 32 random bytes
// (sdk CreatePaymentReference, createPaymentReference in the sdk's js).
func solanaValidIntentReference(reference string) bool {
	key, err := solana.PublicKeyFromBase58(reference)
	if err != nil || key.String() != reference {
		return false
	}
	return !solanaWellKnownAccount(reference)
}

// The program ids a payment's transaction can name: the system program (also
// the all-zero key), the token programs, the associated token account program,
// both memo programs, the compute budget program, the address lookup table
// program, the other native programs and loaders, the signature verify
// precompiles, the sysvars (and their owner), the guard program a wallet adds
// to a transfer and the swap aggregator a wallet pays through. A reference is
// never one of them.
var solanaWellKnownProgramIds = []string{
	"11111111111111111111111111111111",
	"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA",
	"TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb",
	"ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL",
	"Memo1UhkJRfHyvLMcVucJwxXeuD728EqVDDwQDxFMNo",
	"MemoSq4gqABAXKb96qnH8TysNcWxMyWCqXgDLGmfcHr",
	"ComputeBudget111111111111111111111111111111",
	"AddressLookupTab1e1111111111111111111111111",
	"Sysvar1nstructions1111111111111111111111111",
	"SysvarC1ock11111111111111111111111111111111",
	"SysvarRent111111111111111111111111111111111",
	"SysvarRecentB1ockHashes11111111111111111111",
	"SysvarS1otHashes111111111111111111111111111",
	"SysvarStakeHistory1111111111111111111111111",
	"SysvarEpochSchedu1e111111111111111111111111",
	"SysvarFees111111111111111111111111111111111",
	"SysvarRewards111111111111111111111111111111",
	"BPFLoaderUpgradeab1e11111111111111111111111",
	"Stake11111111111111111111111111111111111111",
	"Vote111111111111111111111111111111111111111",
	"SysvarLastRestartS1ot1111111111111111111111",
	"SysvarS1otHistory11111111111111111111111111",
	"SysvarEpochRewards1111111111111111111111111",
	"Sysvar1111111111111111111111111111111111111",
	"Config1111111111111111111111111111111111111",
	"Feature111111111111111111111111111111111111",
	"NativeLoader1111111111111111111111111111111",
	"BPFLoader1111111111111111111111111111111111",
	"BPFLoader2111111111111111111111111111111111",
	"LoaderV411111111111111111111111111111111111",
	"Ed25519SigVerify111111111111111111111111111",
	"KeccakSecp256k11111111111111111111111111111",
	"Secp256r1SigVerify1111111111111111111111111",
	"ZkE1Gama1Proof11111111111111111111111111111",
	// the guard program wallets add to a transfer (Lighthouse)
	"L2TExMFKdjpN9kozasaurPirfHy9P8sbXoAN1qA3S95",
	// the swap aggregator a wallet pays through (Jupiter v6)
	"JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4",
}

// The wrapped SOL mint: a payment a wallet swaps from SOL into USDC on its way
// to us names it as a mint.
const solanaWrappedSolMint = "So11111111111111111111111111111111111111112"

// solanaWellKnownAccount reports whether account is one every USDC payment to
// us names in a role other than the reference: the USDC mint or the wrapped
// SOL mint (solanaWrappedSolMint), one of our receiving addresses (solanaReceiverAddresses) or its USDC token account
// under either token program, a well-known program id
// (solanaWellKnownProgramIds) or the Shopify Solana Pay app's payment program
// (solanaShopifyPayProgramIds).
func solanaWellKnownAccount(account string) bool {
	return solanaWellKnownAccounts()[account]
}

// The set of solanaWellKnownAccount, for a caller that checks many accounts.
func solanaWellKnownAccounts() map[string]bool {
	accounts := map[string]bool{solanaUsdcMint: true, solanaWrappedSolMint: true}
	for _, programId := range solanaWellKnownProgramIds {
		accounts[programId] = true
	}
	for _, programId := range solanaShopifyPayProgramIds {
		accounts[programId] = true
	}
	for _, receiver := range solanaReceiverAddresses {
		accounts[receiver] = true
	}
	for _, tokenAccount := range solanaReceiverTokenAccounts() {
		accounts[tokenAccount] = true
	}
	return accounts
}

// The USDC token accounts of our receiving addresses, under the token program
// and token-2022: the accounts a payment to us credits.
func solanaReceiverTokenAccounts() []string {
	mint, err := solana.PublicKeyFromBase58(solanaUsdcMint)
	if err != nil {
		return nil
	}
	tokenPrograms := []solana.PublicKey{}
	for _, programId := range solanaTokenProgramIds {
		if tokenProgram, err := solana.PublicKeyFromBase58(programId); err == nil {
			tokenPrograms = append(tokenPrograms, tokenProgram)
		}
	}
	tokenAccounts := []string{}
	for _, receiver := range solanaReceiverAddresses {
		owner, err := solana.PublicKeyFromBase58(receiver)
		if err != nil {
			continue
		}
		for _, tokenProgram := range tokenPrograms {
			tokenAccount, _, err := solana.FindProgramAddress(
				[][]byte{owner[:], tokenProgram[:], mint[:]},
				solana.SPLAssociatedTokenAccountProgramID,
			)
			if err == nil {
				tokenAccounts = append(tokenAccounts, tokenAccount.String())
			}
		}
	}
	return tokenAccounts
}

// solanaTransactionRoleAccounts are the accounts a transaction names in a role
// a Solana Pay reference never has, which therefore never identify its
// intent: the fee payer, a signer or a writable account (when the chain read
// says so), an account whose SOL or token balance changed, either side of a
// token or SOL transfer, a mint, an invoked program, an account of an
// instruction of any program but the token programs, and every well-known
// account (solanaWellKnownAccount). A reference is a read-only, non-signer
// account the wallet adds to the transfer, so it is none of these.
func solanaTransactionRoleAccounts(transaction *SolanaTransaction) map[string]bool {
	roles := solanaWellKnownAccounts()
	add := func(account string) {
		if account = strings.TrimSpace(account); account != "" {
			roles[account] = true
		}
	}
	add(transaction.FeePayer)
	for _, accountData := range transaction.AccountData {
		if accountData.signerOrWritable || accountData.NativeBalanceChange != 0 || 0 < len(accountData.TokenBalanceChanges) {
			add(accountData.Account)
		}
		for _, change := range accountData.TokenBalanceChanges {
			add(change.Mint)
			add(change.TokenAccount)
			add(change.UserAccount)
		}
	}
	for _, tokenTransfer := range transaction.TokenTransfers {
		add(tokenTransfer.Mint)
		add(tokenTransfer.FromTokenAccount)
		add(tokenTransfer.FromUserAccount)
		add(tokenTransfer.ToTokenAccount)
		add(tokenTransfer.ToUserAccount)
	}
	for _, nativeTransfer := range transaction.NativeTransfers {
		add(nativeTransfer.FromUserAccount)
		add(nativeTransfer.ToUserAccount)
	}
	// a program's own accounts: every instruction's program, and the accounts
	// of an instruction of any program but the token programs (a durable
	// nonce's account, a swap's pools). A wallet attaches the reference to the
	// token transfer alone
	addInstruction := func(programId string, accounts []string) {
		add(programId)
		if slices.Contains(solanaTokenProgramIds, programId) {
			return
		}
		for _, account := range accounts {
			add(account)
		}
	}
	for _, instruction := range transaction.Instructions {
		addInstruction(instruction.ProgramId, instruction.Accounts)
		for _, inner := range instruction.InnerInstructions {
			addInstruction(inner.ProgramId, inner.Accounts)
		}
	}
	return roles
}

// -----------------------------------------------------------------------------
// intent
// -----------------------------------------------------------------------------

func PayDataSolanaIntent(
	args *PayDataSolanaIntentArgs,
	clientSession *session.ClientSession,
) (*PayDataSolanaIntentResult, error) {
	itemId := strings.TrimSpace(args.ItemId)
	// USDC by Solana Pay is the crypto rail: a pack pro.yml does not sell with
	// crypto is refused with where it is sold
	if refusal := dataPackRefusal(itemId, model.DataRailCrypto); refusal != "" {
		return payDataSolanaIntentError(PurchaseErrorCodeItemUnavailable, refusal), nil
	}
	if model.Pro().DataCodeSku(itemId) == nil {
		return payDataSolanaIntentError(PurchaseErrorCodeInvalidRequest, "Unknown item."), nil
	}
	reference := strings.TrimSpace(args.Reference)
	if !solanaValidIntentReference(reference) {
		return payDataSolanaIntentError(PurchaseErrorCodeInvalidRequest, "Invalid payment reference."), nil
	}
	networkName := strings.TrimSpace(args.NetworkName)
	if networkName == "" {
		return payDataSolanaIntentError(PurchaseErrorCodeNetworkNameRequired, "Enter the network that should receive the data."), nil
	}

	if !payDataCheckoutLimiter.allow(clientSession) {
		return payDataSolanaIntentError(
			PurchaseErrorCodeRateLimited,
			"Too many payment attempts from this address. Try again in a minute.",
		), nil
	}

	// The price comes from pro.yml, keyed by the item. It is NEVER taken from the
	// client: the webhook checks the received amount against this quote.
	priceUsd, ok := dataPackPriceUsd(itemId, model.DataRailCrypto)
	if !ok {
		glog.Errorf("[paydata]no usable price in pro.yml for data pack %s\n", itemId)
		return payDataSolanaIntentError(PurchaseErrorCodeItemUnavailable, "That data pack is not available."), nil
	}

	networkId, storedName := model.FindNetworkByName(clientSession.Ctx, networkName)
	if networkId == nil {
		return payDataSolanaIntentError(PurchaseErrorCodeNetworkNotFound, fmt.Sprintf("No network named %s", networkName)), nil
	}
	if refuseGuestDestination(clientSession.Ctx, *networkId) {
		return payDataSolanaIntentError(PurchaseErrorCodeGuestSignInRequired, purchaseGuestNetworkMessage), nil
	}

	// the quote carries a reserved sub-cent suffix, so a payment sent without
	// the memo is still identified by its exact amount; the refund code is the
	// buyer's, made only when the client shows it, and the credit then keeps
	// only its keyed hash (model/crypto_payment_refund_model.go)
	expiresAt := server.NowUtc().Add(payDataSolanaIntentDuration)
	refundSecret := cryptoNewRefundSecret(args.ShowsRefundCode)
	amountUsd, err := model.CreateSolanaPaymentIntentWithRefundSecret(
		clientSession.Ctx,
		reference,
		*networkId,
		priceUsd,
		itemId,
		expiresAt,
		solanaPickAmountSuffixMicro,
		"",
		refundSecret,
	)
	if err != nil {
		// a duplicate reference or a failed insert must not send the buyer off to
		// pay against an intent that does not exist
		glog.Errorf("[paydata]could not create solana intent %s for %s: %s\n", reference, itemId, err)
		return payDataSolanaIntentError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage), nil
	}

	// never the network beside the reference, which the payment puts on the
	// chain: a log line must not link the two
	glog.Infof(
		"[paydata]solana intent %s: %s, %.6f USDC\n",
		reference, itemId, amountUsd,
	)

	return &PayDataSolanaIntentResult{
		AmountUsd:    amountUsd,
		Reference:    reference,
		Memo:         reference,
		ExpiresAt:    &expiresAt,
		NetworkName:  storedName,
		Recipient:    solanaPaymentRecipient(),
		SplTokenMint: solanaUsdcMint,
		RefundCode:   model.FormatCryptoRefundCode(refundSecret),
	}, nil
}

// -----------------------------------------------------------------------------
// status
// -----------------------------------------------------------------------------

func PayDataSolanaStatus(
	args *PayDataSolanaStatusArgs,
	clientSession *session.ClientSession,
) (*PayDataSolanaStatusResult, error) {
	reference := strings.TrimSpace(args.Reference)
	if !solanaValidIntentReference(reference) {
		return &PayDataSolanaStatusResult{Status: PayDataSolanaStatusUnknown}, nil
	}
	if !payDataLookupLimiter.allow(clientSession) {
		return nil, errors.New("429 Too many status checks from this address. Try again in a minute.")
	}

	intent := model.GetSolanaPaymentIntent(clientSession.Ctx, reference)
	// only data pack intents are reported here: a plan intent belongs to a
	// signed-in account, which sees its own status through its session
	if intent == nil || !solanaIsDataPackPlan(intent.SubscriptionPlan) {
		return &PayDataSolanaStatusResult{Status: PayDataSolanaStatusUnknown}, nil
	}
	// an intent of the generic crypto API is read through its invoice, with
	// the invoice's status token: its reference is on the chain for anyone to
	// see, and must not name the network it paid for (mmm/ZCASH-CONTRACT.md §3.13.7)
	if model.GetCryptoPaymentIntentBySolanaReference(clientSession.Ctx, reference) != nil {
		return &PayDataSolanaStatusResult{Status: PayDataSolanaStatusUnknown}, nil
	}
	// a payment its webhook has not delivered is found on the chain
	intent = payDataSolanaStatusCheck(clientSession, intent)

	return &PayDataSolanaStatusResult{
		Status:    payDataSolanaStatusOf(intent, server.NowUtc()),
		ItemId:    intent.SubscriptionPlan,
		AmountUsd: intent.ExpectedAmountUsd,
		ExpiresAt: intent.ExpiresAt,
	}, nil
}

// payDataSolanaStatusOf maps an intent row to the status the page shows. A
// consumed intent is paid whatever its expiry (a late payment still credits);
// an open one past its expiry is expired.
func payDataSolanaStatusOf(intent *model.SolanaPaymentIntent, now time.Time) string {
	if intent.TxSignature != nil {
		return PayDataSolanaStatusPaid
	}
	if intent.ExpiresAt != nil && intent.ExpiresAt.Before(now) {
		return PayDataSolanaStatusExpired
	}
	return PayDataSolanaStatusPending
}

// -----------------------------------------------------------------------------
// webhook: reference candidates
// -----------------------------------------------------------------------------

// The SPL memo program, both versions. A memo instruction's data is the utf8
// memo text.
var solanaMemoProgramIds = []string{
	"Memo1UhkJRfHyvLMcVucJwxXeuD728EqVDDwQDxFMNo",
	"MemoSq4gqABAXKb96qnH8TysNcWxMyWCqXgDLGmfcHr",
}

// the memo program refuses anything longer
const solanaMemoMaxBytes = 566

// solanaReferenceCandidates lists every string an intent's reference could be
// found under in a Helius transaction, in order and without duplicates:
//
//   - the account keys: a Solana Pay wallet attaches the `reference` of the
//     payment url as a read-only account of the transfer
//   - the memo texts: a buyer paying by hand from an exchange or a wallet
//     includes the reference as the transfer memo (top-level and inner
//     instructions of either memo program)
//
// Helius carries instruction data base58 encoded; the decoded utf8 text is the
// memo. The raw data string is kept as a candidate too, so a payload that
// carries the memo text verbatim still matches.
//
// An account the transaction names in another role (the payer, a signer, an
// account whose balance changed, a transfer's side, a mint, a program, our
// receivers and their token accounts: solanaTransactionRoleAccounts) is never
// a candidate, and neither is a memo naming one.
func solanaReferenceCandidates(transaction *SolanaTransaction) []string {
	roles := solanaTransactionRoleAccounts(transaction)
	candidates := []string{}
	seen := map[string]bool{}
	add := func(candidate string) {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || seen[candidate] || roles[candidate] {
			return
		}
		seen[candidate] = true
		candidates = append(candidates, candidate)
	}

	for _, accountData := range transaction.AccountData {
		add(accountData.Account)
	}
	for _, instruction := range transaction.Instructions {
		for _, memo := range solanaMemoTexts(instruction.ProgramId, instruction.Data) {
			add(memo)
		}
		for _, inner := range instruction.InnerInstructions {
			for _, memo := range solanaMemoTexts(inner.ProgramId, inner.Data) {
				add(memo)
			}
		}
	}
	return candidates
}

// solanaMemoTexts returns the memo texts a memo program instruction could
// carry: the base58-decoded data when it is utf8 text, and the data verbatim.
// Empty for any other program.
func solanaMemoTexts(programId string, data string) []string {
	if !slices.Contains(solanaMemoProgramIds, programId) {
		return nil
	}
	data = strings.TrimSpace(data)
	if data == "" || solanaMemoMaxBytes < len(data) {
		return nil
	}
	memos := []string{}
	if decoded, err := base58.Decode(data); err == nil && 0 < len(decoded) && utf8.Valid(decoded) {
		memos = append(memos, string(decoded))
	}
	memos = append(memos, data)
	return memos
}

// -----------------------------------------------------------------------------
// webhook: credit a data pack
// -----------------------------------------------------------------------------

// solanaCreditDataPack consumes a data pack intent and lands the data on the
// network it was bought for, in ONE tx, the way solanaCreditPaymentIntent grants
// a plan. The balance is data only (pro = false), valid for the data code
// duration from pro.yml and carries the received USDC as revenue. There is no
// code: nothing was emailed and nothing needs redeeming.
//
// The applied note for the network's admin login, when it is an email, is
// added to the account message outbox in the credit's transaction: it is owed
// exactly when the credit commits, and the delivery task sends it after.
func solanaCreditDataPack(
	clientSession *session.ClientSession,
	paymentSearchResult *model.PaymentIntentSearchResult,
	signature string,
	tokenAmountReceivedUsd float64,
) (credited bool, returnErr error) {
	return solanaCreditDataPackInConn(nil, clientSession, paymentSearchResult, signature, tokenAmountReceivedUsd)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func solanaCreditDataPackInConn(connOwner server.PgConn,
	clientSession *session.ClientSession,
	paymentSearchResult *model.PaymentIntentSearchResult,
	signature string,
	tokenAmountReceivedUsd float64,
) (credited bool, returnErr error) {
	itemId := paymentSearchResult.SubscriptionPlan
	// what the quoted pack grants, whatever its rails say now
	byteCount, ok := dataPackByteCount(itemId)
	if !ok || byteCount <= 0 {
		return false, fmt.Errorf("unknown data pack %s", itemId)
	}
	if paymentSearchResult.NetworkId == nil {
		return false, fmt.Errorf("data pack intent %s has no network", paymentSearchResult.PaymentReference)
	}
	// This is a PAID path. A zero duration would land data that expires the
	// instant it is created; refuse instead, so the webhook retries and the
	// failure is visible (the intent stays open).
	duration := model.Pro().DataCodeDuration
	if duration <= 0 {
		glog.Errorf(
			"[paydata]refusing to apply data pack %s with a zero duration (reference %s). Is pro.yml present?\n",
			itemId, paymentSearchResult.PaymentReference,
		)
		return false, fmt.Errorf("data code duration is not configured (pro.yml)")
	}

	networkId := *paymentSearchResult.NetworkId
	now := server.NowUtc()
	// whole cents, without the quote's unique suffix (solanaRevenueNanoCents)
	netRevenue := solanaRevenueNanoCents(tokenAmountReceivedUsd)

	server.TxInConn(clientSession.Ctx, connOwner, func(tx server.PgTx) {
		credited, returnErr = solanaCreditDataPackInTx(
			tx,
			clientSession,
			paymentSearchResult,
			signature,
			tokenAmountReceivedUsd,
			networkId,
			byteCount,
			now,
			duration,
			netRevenue,
		)
	}, server.TxReadCommitted)
	if returnErr != nil {
		return false, returnErr
	}
	if !credited {
		return false, nil
	}

	// never the network beside the payment: the credit unlinked the two
	glog.Infof(
		"[paydata]solana data pack %s applied (%s, %.2f USDC, %s)\n",
		itemId, model.ByteCountHumanReadable(byteCount), tokenAmountReceivedUsd, signature,
	)
	return true, nil
}

// solanaCreditDataPackInTx is one attempt of a data pack intent's credit, in
// the caller's ReadCommitted transaction: the intent one-shot, then the data
// balance, the applied note and the sales notice of the new payment. The
// balance keeps the payment's reference as its purchase token
// (model.SolanaDataPackPurchaseToken), so a refund by the reference ends
// exactly it (`bringyourctl crypto refund --reference`).
func solanaCreditDataPackInTx(
	tx server.PgTx,
	clientSession *session.ClientSession,
	paymentSearchResult *model.PaymentIntentSearchResult,
	signature string,
	tokenAmountReceivedUsd float64,
	networkId server.Id,
	byteCount model.ByteCount,
	now time.Time,
	duration time.Duration,
	netRevenue model.NanoCents,
) (credited bool, returnErr error) {
	if err := model.LockPaymentNetworkInTx(tx, clientSession.Ctx, networkId); err != nil {
		return false, err
	}
	completed, err := model.MarkPaymentIntentCompletedInTx(
		tx,
		paymentSearchResult.PaymentReference,
		signature,
		clientSession,
	)
	if err != nil {
		return false, err
	}
	if !completed {
		glog.Infof("[paydata]solana data pack: intent %s already completed; not applying again\n", paymentSearchResult.PaymentReference)
		return false, nil
	}
	// pro = false: a data pack is DATA ONLY, exactly like a redeemed code
	transferBalance := &model.TransferBalance{
		NetworkId:             networkId,
		StartTime:             now,
		EndTime:               now.Add(duration),
		StartBalanceByteCount: byteCount,
		BalanceByteCount:      byteCount,
		NetRevenue:            netRevenue,
		PurchaseToken:         model.SolanaDataPackPurchaseToken(paymentSearchResult.PaymentReference),
		Pro:                   false,
	}
	model.AddTransferBalanceInTx(clientSession.Ctx, tx, transferBalance)
	// keyed by the balance the network holds, never by the reference
	addDataAppliedNoteInTx(clientSession.Ctx, tx, networkId, byteCount, model.CryptoDataAppliedNoteKey(transferBalance.BalanceId))
	// the intent stays linked until the payment is final (owner decision 31,
	// 2026-12-11); then, when its client showed the refund code, the unlink
	// job gives the balance's purchase token an id only the buyer's refund
	// code derives and the intent forgets the network
	// (model.UnlinkSolanaPaymentIntents), else 30 days on, as before refund
	// codes.
	// this call consumed the intent: a new payment, posted once the
	// transaction commits
	addSalesPaymentNoticeInTx(tx, func() *model.SalesPaymentNotice {
		return solanaSalesNotice(paymentSearchResult, tokenAmountReceivedUsd, byteCount, paymentSearchResult.ShowsRefundCode)
	})
	return true, nil
}
