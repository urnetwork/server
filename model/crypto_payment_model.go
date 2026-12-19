package model

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
)

// The crypto payment rail's tables (mmm/ZCASH-CONTRACT.md §3.1): an
// invoice per purchase (crypto_payment_intent) with its re-quote history
// (crypto_payment_quote), every incoming output the scanner saw
// (crypto_payment_receipt), the pool of pre-derived receive addresses
// (crypto_payment_address) and each coin's scan cursor (crypto_scan_cursor).
//
// The controller (controller/crypto_pay_*.go) owns the policy: what a quote
// is, when a payment is enough, and the one credit transaction. This file only
// reads and writes rows, with an InTx/InConn form wherever a caller already
// holds a transaction or a connection.

// The coins, by the name every API and table uses. "currency" already means
// the fiat currency ("USD") elsewhere, so the coin is an asset.
const (
	CryptoAssetUsdcSolana = "usdc_solana"
	CryptoAssetZec        = "zec"
	CryptoAssetXmr        = "xmr"
	// received into our Coinbase account, one address per invoice
	// (mmm/BTCPAY.md §17): TAO on Bittensor (Finney), Bitcoin, ETH on
	// Ethereum mainnet and native SOL
	CryptoAssetTao = "tao"
	CryptoAssetBtc = "btc"
	CryptoAssetEth = "eth"
	CryptoAssetSol = "sol"
)

// CryptoAssets are the rail's coins, in the order every UI shows them: the main
// selector's USDC, Zcash and Monero, then "More coins": TAO, Bitcoin, ETH, SOL
// (mmm/BTCPAY.md §17.6). The rail sells these (controller/crypto_pay_config.go)
// and the payment monitor accepts exactly these as a held or stalled coin
// (monitor/signal_payment_failures.go).
var CryptoAssets = []string{
	CryptoAssetUsdcSolana,
	CryptoAssetZec,
	CryptoAssetXmr,
	CryptoAssetTao,
	CryptoAssetBtc,
	CryptoAssetEth,
	CryptoAssetSol,
}

// Where a paid invoice delivers: the signed-in caller's network, a network
// named without signing in, or a balance code shown on the page (and emailed
// when an address was given).
const (
	CryptoDeliveryAccount = "account"
	CryptoDeliveryNetwork = "network"
	CryptoDeliveryCode    = "code"
)

// A receipt's state. seen: in the mempool (not counted while the wallet
// flags it as a double spend, review_reason double_spend); confirmed: in a
// block, not yet credited; credited: part of a credited payment; review:
// needs an operator (review_reason says why); orphaned: dropped from the
// chain before it was credited, so it no longer counts (it comes back if the
// chain shows it again); ignored: never counted (time-locked, or a
// transparent Zcash output). A held or ignored receipt whose coins the owner
// sent back is returned (CryptoReceiptStateReturned,
// crypto_payment_return_model.go).
const (
	CryptoReceiptStateSeen      = "seen"
	CryptoReceiptStateConfirmed = "confirmed"
	CryptoReceiptStateCredited  = "credited"
	CryptoReceiptStateReview    = "review"
	CryptoReceiptStateOrphaned  = "orphaned"
	CryptoReceiptStateIgnored   = "ignored"
)

// Why a receipt is in review or ignored.
const (
	// short of the quote when it expired
	CryptoReviewReasonUnderpaid = "underpaid"
	// arrived after the quote expired and is worth less than the price at its
	// first-seen rate
	CryptoReviewReasonLateUnderpaid = "late_underpaid"
	// a payment to an invoice that was already paid
	CryptoReviewReasonExtra = "extra"
	// paid to an address no invoice was given (or to the wallet's primary
	// address)
	CryptoReviewReasonUnknownAddress = "unknown_address"
	// a credited payment that dropped out of the chain; its entitlement was
	// ended
	CryptoReviewReasonOrphaned = "orphaned"
	// paid to an invoice an operator closed (bringyourctl crypto void)
	CryptoReviewReasonVoided = "voided"
	// ignored: carries an unlock time
	CryptoReviewReasonLocked = "locked"
	// seen: the wallet flags the mempool transaction as a double spend, so it
	// does not count until it is mined
	CryptoReviewReasonDoubleSpend = "double_spend"
	// the credit kept failing (CryptoPaymentCreditFailureLimit times in a
	// row): an operator finds out why and credits by hand
	CryptoReviewReasonCreditFailed = "credit_failed"
	// ignored: a transparent Zcash output (decision 4: shielded only)
	CryptoReviewReasonTransparent = "transparent"
	// a sender of the payment (a Bitcoin input, an ETH or SOL sender, the TAO
	// transfer's origin) is on OFAC's list of sanctioned addresses
	// (mmm/BTCPAY.md §17.3, §17.5): held for the owner and counsel, never
	// credited by the scanner
	CryptoReviewReasonSanctionsHold = "sanctions_hold"
	// the payment's senders could not be screened (no list loaded, an address
	// the list cannot read, a sender the chain does not name): held, never
	// credited unscreened. The scanner screens it again each scan and lets it
	// through once the screen is clean.
	CryptoReviewReasonScreeningUnavailable = "screening_unavailable"
	// a TAO transfer of a shape the rail does not credit by itself (a batch,
	// a proxy or multisig call, an EVM precompile send, a stake transfer):
	// Coinbase publishes nothing on which shapes it credits, so an operator
	// checks the Coinbase account first (controller/crypto_pay_bittensor.go)
	CryptoReviewReasonTransferShape = "transfer_shape"
	// a payment to a coin's one shared deposit address (Coinbase gave no
	// address per invoice) whose amount is no open invoice's unique amount
	CryptoReviewReasonAmountUnmatched = "amount_unmatched"
	// a payment the late-payment rules would credit to an invoice the
	// retention unlink has passed: the unlink forgot the network (or the gift
	// order) the invoice was for, so the rail cannot deliver it, and an
	// operator matches it to its buyer (a data code invoice still credits: its
	// buyer reads the code with the status token). A gift order's invoice that
	// received a payment before the unlink stays linked until the payment is
	// resolved (cryptoGiftInvoiceHeldSql), so on a gift invoice this is a
	// payment first seen after the unlink
	CryptoReviewReasonUnlinked = "unlinked"
)

// The most status tokens one invoice keeps: the first plus the ones handed to
// later callers that reused the open invoice.
const CryptoPaymentIntentMaxStatusTokens = 8

var ErrCryptoAddressPoolEmpty = errors.New("no free receive address in the pool")

// CryptoPaymentIntent is one invoice row.
type CryptoPaymentIntent struct {
	IntentId               server.Id
	StatusTokenHash        []byte
	ExtraStatusTokenHashes [][]byte
	Asset                  string
	Delivery               string
	// nil for code delivery, and once unlinked: once final when its client
	// showed the refund code, else 30 days after the credit, or 30 days after
	// it was made when never credited
	NetworkId *server.Id
	// a plan (yearly, yearly_onboarding) or a data item (data_1tib, data_10tib)
	Item         string
	Tier         string
	OfferApplied bool
	// what the buyer pays, and the item's regular price (the offer's full
	// price for yearly_onboarding)
	PriceUsdNanoCents        NanoCents
	RegularPriceUsdNanoCents NanoCents
	// what decided a plan's tier, json (controller.PriceTierEvidence); "" for
	// a data item, and cleared at the unlink with the network it describes
	PriceTierEvidenceJson string
	// code delivery only; cleared at the unlink
	Email        string
	Address      string
	AddressIndex *int64
	// usdc_solana: the linked solana_payment_intent's reference
	SolanaReference *string
	AmountAtomic    int64
	RateUsd         float64
	// the rate sources' answers behind the quote, json
	RateSourcesJson string
	QuotedAt        time.Time
	ExpiresAt       time.Time
	CreateTime      time.Time
	CreditedAt      *time.Time
	// the credit's USD value: the price for an on-time payment, the receipts'
	// first-seen value capped at the price for a late one
	CreditedUsdNanoCents *NanoCents
	// the transfer balance the credit granted (plan and account/network data)
	BalanceId *server.Id
	// the balance code the credit created (code delivery)
	BalanceCodeId *server.Id
	VoidedAt      *time.Time
	// the operator refund (one-shot)
	RefundedAt *time.Time
	// the credits of the invoice that failed in a row
	CreditFailureCount int
	UnlinkedAt         *time.Time
	// the refund secret, kept only while the invoice is not credited: its
	// buyer's refund code (FormatCryptoRefundCode). nil for an invoice made
	// without shows_refund_code (or before refund codes), and once credited
	RefundSecret []byte
	// the refund hash the credit keeps in the secret's place
	// (CryptoRefundHash); nil before the credit, and for an invoice made
	// without shows_refund_code (or before refund codes)
	RefundHash []byte
	// an invoice for an account or a named network holds its purchase's reuse
	// slot while it is open (purchase_reuse_schema.go): written on insert,
	// never read back
	Reusable bool
}

// MatchesStatusToken reports whether the hash of a presented status token is
// one this invoice handed out. Every stored hash is compared in constant time,
// so the answer's timing says nothing about which one matched or how much.
func (self *CryptoPaymentIntent) MatchesStatusToken(tokenHash []byte) bool {
	match := 0
	for _, stored := range append([][]byte{self.StatusTokenHash}, self.ExtraStatusTokenHashes...) {
		match |= subtle.ConstantTimeCompare(stored, tokenHash)
	}
	return match == 1
}

// MatchesCreatorStatusToken reports whether the hash of a presented status
// token is the one the invoice was made with: its creator's, not one handed
// out with it again (ExtraStatusTokenHashes). Compared in constant time.
func (self *CryptoPaymentIntent) MatchesCreatorStatusToken(tokenHash []byte) bool {
	return subtle.ConstantTimeCompare(self.StatusTokenHash, tokenHash) == 1
}

const cryptoPaymentIntentColumns = `
	intent_id,
	status_token_hash,
	extra_status_token_hashes,
	asset,
	delivery,
	network_id,
	item,
	tier,
	offer_applied,
	price_usd_nano_cents,
	regular_price_usd_nano_cents,
	price_tier_evidence::text,
	email,
	address,
	address_index,
	solana_reference,
	amount_atomic,
	rate_usd,
	rate_sources::text,
	quoted_at,
	expires_at,
	create_time,
	credited_at,
	credited_usd_nano_cents,
	balance_id,
	balance_code_id,
	voided_at,
	refunded_at,
	credit_failure_count,
	unlinked_at,
	refund_secret,
	refund_hash
`

func scanCryptoPaymentIntent(result pgx.Rows) *CryptoPaymentIntent {
	intent := &CryptoPaymentIntent{}
	var tier *string
	var priceTierEvidence *string
	var email *string
	var rateSources *string
	server.Raise(result.Scan(
		&intent.IntentId,
		&intent.StatusTokenHash,
		&intent.ExtraStatusTokenHashes,
		&intent.Asset,
		&intent.Delivery,
		&intent.NetworkId,
		&intent.Item,
		&tier,
		&intent.OfferApplied,
		&intent.PriceUsdNanoCents,
		&intent.RegularPriceUsdNanoCents,
		&priceTierEvidence,
		&email,
		&intent.Address,
		&intent.AddressIndex,
		&intent.SolanaReference,
		&intent.AmountAtomic,
		&intent.RateUsd,
		&rateSources,
		&intent.QuotedAt,
		&intent.ExpiresAt,
		&intent.CreateTime,
		&intent.CreditedAt,
		&intent.CreditedUsdNanoCents,
		&intent.BalanceId,
		&intent.BalanceCodeId,
		&intent.VoidedAt,
		&intent.RefundedAt,
		&intent.CreditFailureCount,
		&intent.UnlinkedAt,
		&intent.RefundSecret,
		&intent.RefundHash,
	))
	if tier != nil {
		intent.Tier = *tier
	}
	if priceTierEvidence != nil {
		intent.PriceTierEvidenceJson = *priceTierEvidence
	}
	if email != nil {
		intent.Email = *email
	}
	if rateSources != nil {
		intent.RateSourcesJson = *rateSources
	}
	return intent
}

func nullIfEmptyString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// A reuse slot's column (purchase_reuse_schema.go): true, or null for none.
func nullIfFalse(value bool) *bool {
	if !value {
		return nil
	}
	return &value
}

// CreateCryptoPaymentIntentInTx inserts the invoice and its first quote. For
// xmr and zec the caller has already allocated the address in the same
// transaction (AllocateCryptoPaymentAddressInTx), so the address and the
// invoice commit together or not at all. A reusable invoice whose purchase's
// slot another open invoice holds (purchase_reuse_schema.go) inserts nothing:
// created = false, after the holder's transaction committed. Any other
// conflict raises.
func CreateCryptoPaymentIntentInTx(tx server.PgTx, ctx context.Context, intent *CryptoPaymentIntent) (created bool) {
	if intent.CreateTime.IsZero() {
		intent.CreateTime = server.NowUtc()
	}
	if intent.ExtraStatusTokenHashes == nil {
		intent.ExtraStatusTokenHashes = [][]byte{}
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO crypto_payment_intent (
				intent_id,
				status_token_hash,
				extra_status_token_hashes,
				asset,
				delivery,
				network_id,
				item,
				tier,
				offer_applied,
				price_usd_nano_cents,
				regular_price_usd_nano_cents,
				email,
				address,
				address_index,
				solana_reference,
				amount_atomic,
				rate_usd,
				rate_sources,
				quoted_at,
				expires_at,
				create_time,
				price_tier_evidence,
				refund_secret,
				reusable
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18::jsonb, $19, $20, $21, $22::jsonb, $23, $24)
			ON CONFLICT (network_id, asset, item, delivery)
				WHERE reusable AND credited_at IS NULL AND voided_at IS NULL
				DO NOTHING
		`,
		intent.IntentId,
		intent.StatusTokenHash,
		intent.ExtraStatusTokenHashes,
		intent.Asset,
		intent.Delivery,
		intent.NetworkId,
		intent.Item,
		nullIfEmptyString(intent.Tier),
		intent.OfferApplied,
		intent.PriceUsdNanoCents,
		intent.RegularPriceUsdNanoCents,
		nullIfEmptyString(intent.Email),
		intent.Address,
		intent.AddressIndex,
		intent.SolanaReference,
		intent.AmountAtomic,
		intent.RateUsd,
		nullIfEmptyString(intent.RateSourcesJson),
		intent.QuotedAt,
		intent.ExpiresAt,
		intent.CreateTime,
		nullIfEmptyString(intent.PriceTierEvidenceJson),
		intent.RefundSecret,
		nullIfFalse(intent.Reusable),
	))
	if tag.RowsAffected() != 1 {
		return false
	}
	addCryptoPaymentQuoteInTx(tx, ctx, intent.IntentId, intent.QuotedAt, intent.AmountAtomic, intent.RateUsd, intent.RateSourcesJson, intent.ExpiresAt)
	return true
}

func addCryptoPaymentQuoteInTx(
	tx server.PgTx,
	ctx context.Context,
	intentId server.Id,
	quotedAt time.Time,
	amountAtomic int64,
	rateUsd float64,
	rateSourcesJson string,
	expiresAt time.Time,
) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO crypto_payment_quote (intent_id, quoted_at, amount_atomic, rate_usd, rate_sources, expires_at)
			VALUES ($1, $2, $3, $4, $5::jsonb, $6)
			ON CONFLICT (intent_id, quoted_at) DO NOTHING
		`,
		intentId,
		quotedAt,
		amountAtomic,
		rateUsd,
		nullIfEmptyString(rateSourcesJson),
		expiresAt,
	))
}

// CreateCryptoPaymentIntentWithAddress allocates a pool address (when
// allocateAddress) and inserts the invoice in one transaction. An empty pool
// is ErrCryptoAddressPoolEmpty and writes nothing. A pool address made with
// an invoice id reserved for it (a Coinbase deposit address, named with the
// id it will serve) gives the invoice that id.
func CreateCryptoPaymentIntentWithAddress(ctx context.Context, intent *CryptoPaymentIntent, allocateAddress bool) (returnErr error) {
	_, returnErr = CreateCryptoPaymentIntentWithAddressOrReuse(ctx, intent, allocateAddress, nil)
	return
}

// A purchase that hands out its open invoice again rather than a second one
// (GetOpenCryptoPaymentIntentForReuse): the network, coin, item and delivery
// it is found by, at now.
type CryptoPaymentIntentReuse struct {
	NetworkId server.Id
	Asset     string
	Item      string
	Delivery  string
	Now       time.Time
}

// The reusable insert found its purchase's slot taken by another copy of the
// purchase, which committed since this one looked: the transaction is rolled
// back, with what it allocated, and that copy's invoice handed out.
var errCryptoPurchaseReuseTaken = errors.New("the purchase's open invoice was recorded by another copy")

// Runs in a reusable invoice's recording transaction, before its insert; nil
// but in tests, which hold a copy there (purchase_reuse_db_test.go).
var cryptoPurchaseReuseBeforeInsert func()

// The purchase's open invoice in tx (read committed), else its reuse slot
// freed from a holder that is no longer handed out: expired by reuse.Now, or
// held for review. A holder still handed out keeps the slot, so a purchase
// recorded by another copy since this one looked makes this one's reusable
// insert conflict (crypto_payment_intent_reusable).
func openOrReleaseCryptoPurchaseReuseInTx(tx server.PgTx, ctx context.Context, reuse *CryptoPaymentIntentReuse) *CryptoPaymentIntent {
	if open := getOpenCryptoPaymentIntentForReuse(ctx, tx, reuse.NetworkId, reuse.Asset, reuse.Item, reuse.Delivery, reuse.Now); open != nil {
		return open
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE crypto_payment_intent
			SET reusable = NULL
			WHERE network_id = $1 AND asset = $2 AND item = $3 AND delivery = $4
			  AND reusable AND credited_at IS NULL AND voided_at IS NULL
			  AND (
				expires_at <= $5
				OR EXISTS (
					SELECT 1 FROM crypto_payment_receipt receipt
					WHERE receipt.intent_id = crypto_payment_intent.intent_id
					  AND receipt.state = 'review'
				)
			  )
		`,
		reuse.NetworkId,
		reuse.Asset,
		reuse.Item,
		reuse.Delivery,
		reuse.Now,
	))
	return nil
}

// Runs record, the transaction that inserts a reusable invoice of the
// purchase (reuse). When another copy of the purchase took the slot first,
// record raises errCryptoPurchaseReuseTaken, which rolls it back, and this
// returns that copy's invoice; an error when it is no longer open (paid or
// voided since). Any other raise passes on.
func recordCryptoPurchaseOrReuse(ctx context.Context, reuse *CryptoPaymentIntentReuse, record func()) (open *CryptoPaymentIntent, returnErr error) {
	taken := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				if err, ok := r.(error); ok && errors.Is(err, errCryptoPurchaseReuseTaken) {
					taken = true
					return
				}
				panic(r)
			}
		}()
		record()
	}()
	if !taken {
		return nil, nil
	}
	open = GetOpenCryptoPaymentIntentForReuse(ctx, reuse.NetworkId, reuse.Asset, reuse.Item, reuse.Delivery, reuse.Now)
	if open == nil {
		return nil, errCryptoPurchaseReuseTaken
	}
	return open, nil
}

// CreateCryptoPaymentIntentWithAddress for a purchase that hands out its open
// invoice again (reuse; nil for none). Its invoice holds the purchase's reuse
// slot (purchase_reuse_schema.go), and the look for the open invoice is
// repeated in the insert's transaction: of two copies of one purchase that
// both looked before either inserted (a resend while the first copy runs, or
// two copies sent together), one insert conflicts on the slot, and that copy
// gets the other's invoice (open), rolling back the address it drew.
func CreateCryptoPaymentIntentWithAddressOrReuse(ctx context.Context, intent *CryptoPaymentIntent, allocateAddress bool, reuse *CryptoPaymentIntentReuse) (open *CryptoPaymentIntent, returnErr error) {
	intent.Reusable = reuse != nil
	var opened *CryptoPaymentIntent
	open, err := recordCryptoPurchaseOrReuse(ctx, reuse, func() {
		server.Tx(ctx, func(tx server.PgTx) {
			opened = nil
			returnErr = nil
			if reuse != nil {
				if opened = openOrReleaseCryptoPurchaseReuseInTx(tx, ctx, reuse); opened != nil {
					return
				}
			}
			if allocateAddress {
				address, addressIndex, intentId, ok := AllocateCryptoPaymentAddressInTx(tx, ctx, intent.Asset, intent.IntentId, server.NowUtc())
				if !ok {
					returnErr = ErrCryptoAddressPoolEmpty
					return
				}
				intent.IntentId = intentId
				intent.Address = address
				intent.AddressIndex = &addressIndex
			}
			if reuse != nil && cryptoPurchaseReuseBeforeInsert != nil {
				cryptoPurchaseReuseBeforeInsert()
			}
			if !CreateCryptoPaymentIntentInTx(tx, ctx, intent) {
				server.Raise(errCryptoPurchaseReuseTaken)
			}
		}, server.TxReadCommitted)
	})
	if err != nil {
		return nil, err
	}
	if open != nil {
		return open, nil
	}
	return opened, returnErr
}

// GetCryptoPaymentIntent reads one invoice, or nil.
func GetCryptoPaymentIntent(ctx context.Context, intentId server.Id) *CryptoPaymentIntent {
	return GetCryptoPaymentIntentInConn(nil, ctx, intentId)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetCryptoPaymentIntentInConn(connOwner server.PgConn, ctx context.Context, intentId server.Id) (intent *CryptoPaymentIntent) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		intent = getCryptoPaymentIntent(ctx, conn, intentId)
	})
	return
}

// GetCryptoPaymentIntentInTx reads one invoice in the caller's transaction.
func GetCryptoPaymentIntentInTx(tx server.PgTx, ctx context.Context, intentId server.Id) *CryptoPaymentIntent {
	return getCryptoPaymentIntent(ctx, tx, intentId)
}

func getCryptoPaymentIntent(ctx context.Context, query server.PgCanQuery, intentId server.Id) (intent *CryptoPaymentIntent) {
	result, err := query.Query(
		ctx,
		`SELECT `+cryptoPaymentIntentColumns+` FROM crypto_payment_intent WHERE intent_id = $1`,
		intentId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			intent = scanCryptoPaymentIntent(result)
		}
	})
	return
}

// GetCryptoPaymentIntentByRefundSecretInTx is the credited invoice a refund
// secret names, in the caller's transaction: the one that keeps its refund
// hash, or one an older build credited that still keeps the secret itself
// until the unlink job unlinks it. nil when none does.
func GetCryptoPaymentIntentByRefundSecretInTx(tx server.PgTx, ctx context.Context, secret []byte) (intent *CryptoPaymentIntent) {
	if len(secret) == 0 {
		return nil
	}
	for _, query := range []struct {
		sql string
		arg []byte
	}{
		{`SELECT ` + cryptoPaymentIntentColumns + ` FROM crypto_payment_intent WHERE refund_hash = $1`, CryptoRefundHash(secret)},
		{`SELECT ` + cryptoPaymentIntentColumns + ` FROM crypto_payment_intent WHERE refund_secret = $1 AND credited_at IS NOT NULL`, secret},
	} {
		result, err := tx.Query(ctx, query.sql, query.arg)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				intent = scanCryptoPaymentIntent(result)
			}
		})
		if intent != nil {
			return
		}
	}
	return
}

// GetCryptoPaymentIntentBySolanaReference is the invoice linked to a Solana
// Pay intent, or nil when the Solana intent was made by the old endpoints.
func GetCryptoPaymentIntentBySolanaReference(ctx context.Context, reference string) *CryptoPaymentIntent {
	return GetCryptoPaymentIntentBySolanaReferenceInConn(nil, ctx, reference)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetCryptoPaymentIntentBySolanaReferenceInConn(connOwner server.PgConn, ctx context.Context, reference string) (intent *CryptoPaymentIntent) {
	if reference == "" {
		return nil
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+cryptoPaymentIntentColumns+` FROM crypto_payment_intent WHERE solana_reference = $1`,
			reference,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				intent = scanCryptoPaymentIntent(result)
			}
		})
	})
	return
}

// GetCryptoPaymentIntentsByAddressesInConn maps each given receive address of
// a coin to its invoice. Addresses no invoice was given are absent from the
// map. Reuse the caller's PostgreSQL session; nil selects the outer
// acquisition boundary.
func GetCryptoPaymentIntentsByAddressesInConn(
	connOwner server.PgConn,
	ctx context.Context,
	asset string,
	addresses []string,
) map[string]*CryptoPaymentIntent {
	intents := map[string]*CryptoPaymentIntent{}
	if len(addresses) == 0 {
		return intents
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT `+cryptoPaymentIntentColumns+`
				FROM crypto_payment_intent
				WHERE asset = $1 AND address = ANY($2) AND solana_reference IS NULL
			`,
			asset,
			addresses,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				intent := scanCryptoPaymentIntent(result)
				intents[intent.Address] = intent
			}
		})
	})
	return intents
}

// GetCryptoPaymentIntentsByAddressIndexesInConn maps each given address index
// of a coin (a Monero subaddress minor index, a Zcash diversifier index) to
// the invoice given that address. Indexes no invoice was given are absent.
// The scanner matches receipts this way: zecd reports the single receiver a
// payment reached, not the unified address that was handed out, so only the
// index identifies the invoice.
func GetCryptoPaymentIntentsByAddressIndexesInConn(
	connOwner server.PgConn,
	ctx context.Context,
	asset string,
	addressIndexes []int64,
) map[int64]*CryptoPaymentIntent {
	intents := map[int64]*CryptoPaymentIntent{}
	if len(addressIndexes) == 0 {
		return intents
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT `+cryptoPaymentIntentColumns+`
				FROM crypto_payment_intent
				WHERE asset = $1 AND address_index = ANY($2)
			`,
			asset,
			addressIndexes,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				intent := scanCryptoPaymentIntent(result)
				if intent.AddressIndex != nil {
					intents[*intent.AddressIndex] = intent
				}
			}
		})
	})
	return intents
}

// GetOpenCryptoPaymentIntentForReuse is the network's newest invoice for the
// coin, item and delivery that holds its purchase's reuse slot (reusable), is
// not credited, not voided and not expired, and none of whose receipts waits
// for an operator; nil when there is none. An invoice made without reuse (an
// Embed network's app user's, a named network's without sign-in, a code) is
// never handed out again: it stays with whoever made it. A
// second request returns this invoice (same address, same quote) instead of
// drawing another address: one open invoice per network, coin, item and
// delivery (decision 13, mmm/ZCASH-CONTRACT.md §3.13.5). The delivery is part of the
// key, so the buy-data page (delivery network, no sign-in) never receives a
// token for the account's own signed-in invoice, and the reverse.
func GetOpenCryptoPaymentIntentForReuse(
	ctx context.Context,
	networkId server.Id,
	asset string,
	item string,
	delivery string,
	now time.Time,
) (intent *CryptoPaymentIntent) {
	server.Db(ctx, func(conn server.PgConn) {
		intent = getOpenCryptoPaymentIntentForReuse(ctx, conn, networkId, asset, item, delivery, now)
	})
	return
}

func getOpenCryptoPaymentIntentForReuse(
	ctx context.Context,
	query server.PgCanQuery,
	networkId server.Id,
	asset string,
	item string,
	delivery string,
	now time.Time,
) (intent *CryptoPaymentIntent) {
	result, err := query.Query(
		ctx,
		`
			SELECT `+cryptoPaymentIntentColumns+`
			FROM crypto_payment_intent
			WHERE network_id = $1
			  AND asset = $2
			  AND item = $3
			  AND delivery = $5
			  AND reusable
			  AND credited_at IS NULL
			  AND $4 < expires_at
			  AND voided_at IS NULL
			  AND NOT EXISTS (
				SELECT 1 FROM crypto_payment_receipt receipt
				WHERE receipt.intent_id = crypto_payment_intent.intent_id
				  AND receipt.state = 'review'
			  )
			ORDER BY create_time DESC
			LIMIT 1
		`,
		networkId,
		asset,
		item,
		now,
		delivery,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			intent = scanCryptoPaymentIntent(result)
		}
	})
	return
}

// AddCryptoPaymentIntentStatusToken keeps one more status token for an open
// invoice handed to a new caller, so every caller that holds one can poll. The
// oldest extra tokens are dropped past CryptoPaymentIntentMaxStatusTokens.
func AddCryptoPaymentIntentStatusToken(ctx context.Context, intentId server.Id, tokenHash []byte) (returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		returnErr = nil
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE crypto_payment_intent
				SET extra_status_token_hashes = (
					array_append(extra_status_token_hashes, $2::bytea)
				)[greatest(1, cardinality(extra_status_token_hashes) + 2 - $3):]
				WHERE intent_id = $1
			`,
			intentId,
			tokenHash,
			CryptoPaymentIntentMaxStatusTokens-1,
		))
		if tag.RowsAffected() == 0 {
			returnErr = errors.New("crypto payment intent not found")
		}
	}, server.TxReadCommitted)
	return
}

// CountOpenCryptoPaymentIntents is the number of the coin's invoices that are
// neither credited nor expired, of one delivery ("" counts every delivery).
func CountOpenCryptoPaymentIntents(ctx context.Context, asset string, delivery string, now time.Time) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT count(*)
				FROM crypto_payment_intent
				WHERE asset = $1 AND credited_at IS NULL AND $2 < expires_at
				  AND ($3 = '' OR delivery = $3)
			`,
			asset,
			now,
			delivery,
		).Scan(&count))
	})
	return
}

// CryptoPaymentQuote is one quote of an invoice.
type CryptoPaymentQuote struct {
	QuotedAt        time.Time
	AmountAtomic    int64
	RateUsd         float64
	RateSourcesJson string
	ExpiresAt       time.Time
}

// RequoteCryptoPaymentIntent gives an open invoice a new amount, rate and
// expiry for the same address and keeps the quote in the history. Refused
// (requoted = false) once the invoice is credited or voided, or once anything
// was received for it: a quote must not change under a payment.
func RequoteCryptoPaymentIntent(ctx context.Context, intentId server.Id, quote *CryptoPaymentQuote) (requoted bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		requoted = false
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE crypto_payment_intent
				SET amount_atomic = $2,
					rate_usd = $3,
					rate_sources = $4::jsonb,
					quoted_at = $5,
					expires_at = $6
				WHERE intent_id = $1
				  AND credited_at IS NULL
				  AND voided_at IS NULL
				  AND NOT EXISTS (
					SELECT 1 FROM crypto_payment_receipt receipt
					WHERE receipt.intent_id = $1
					  AND receipt.state NOT IN ('ignored', 'orphaned')
				  )
			`,
			intentId,
			quote.AmountAtomic,
			quote.RateUsd,
			nullIfEmptyString(quote.RateSourcesJson),
			quote.QuotedAt,
			quote.ExpiresAt,
		))
		if tag.RowsAffected() == 0 {
			return
		}
		addCryptoPaymentQuoteInTx(tx, ctx, intentId, quote.QuotedAt, quote.AmountAtomic, quote.RateUsd, quote.RateSourcesJson, quote.ExpiresAt)
		requoted = true
	}, server.TxReadCommitted)
	return
}

// ExtendSolanaCryptoPaymentIntent moves a USDC invoice's expiry, with its
// Solana intent's and its unique-amount reservation's, while neither is
// consumed. A USDC quote is already in dollars, so a "re-quote" only gives the
// buyer more time. extended = false when the invoice is credited or voided.
//
// Both rows are locked before either is written, invoice first and Solana
// intent second: the order the credit takes them in, so the two never wait on
// each other in a cycle.
func ExtendSolanaCryptoPaymentIntent(ctx context.Context, intentId server.Id, reference string, quotedAt time.Time, expiresAt time.Time) (extended bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		extended = false
		open := false
		result, err := tx.Query(
			ctx,
			`
				SELECT 1 FROM crypto_payment_intent
				WHERE intent_id = $1 AND solana_reference = $2 AND credited_at IS NULL AND voided_at IS NULL
				FOR UPDATE
			`,
			intentId,
			reference,
		)
		server.WithPgResult(result, err, func() {
			open = result.Next()
		})
		if !open {
			return
		}
		open = false
		result, err = tx.Query(
			ctx,
			`
				SELECT 1 FROM solana_payment_intent
				WHERE payment_reference = $1 AND tx_signature IS NULL
				FOR UPDATE
			`,
			reference,
		)
		server.WithPgResult(result, err, func() {
			open = result.Next()
		})
		if !open {
			return
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE solana_payment_intent SET expires_at = $2 WHERE payment_reference = $1`,
			reference,
			expiresAt,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE crypto_payment_intent SET quoted_at = $2, expires_at = $3 WHERE intent_id = $1`,
			intentId,
			quotedAt,
			expiresAt,
		))
		// the amount stays reserved for the hold past the new expiry, while this
		// intent still holds it
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE solana_payment_amount_reservation
				SET reserved_until = greatest(reserved_until, $2)
				WHERE payment_reference = $1
			`,
			reference,
			expiresAt.Add(SolanaUniqueAmountHold),
		))
		var amountAtomic int64
		var rateUsd float64
		server.Raise(tx.QueryRow(
			ctx,
			`SELECT amount_atomic, rate_usd FROM crypto_payment_intent WHERE intent_id = $1`,
			intentId,
		).Scan(&amountAtomic, &rateUsd))
		addCryptoPaymentQuoteInTx(tx, ctx, intentId, quotedAt, amountAtomic, rateUsd, "", expiresAt)
		extended = true
	}, server.TxReadCommitted)
	return
}

// MarkCryptoPaymentIntentCreditedInTx is the invoice one-shot. credited =
// false means another caller already credited it, an operator voided it, or
// it does not exist: the caller must NOT credit. Under READ COMMITTED a second
// UPDATE blocks on the row lock, re-evaluates `credited_at IS NULL` after the
// first commits, and affects zero rows -- so a scanner run racing a reconcile
// credit of the same invoice credits exactly once, and a void that commits
// first wins over a credit (mmm/ZCASH-CONTRACT.md §3.13.12). An invoice
// delivered to an account or a network that the 30-day unlink of invoices
// never credited forgot is not credited either, even by a caller that read it
// before: its credit would write a renewal named by the invoice that no
// unlink renames (F6 of the second review); the payment is then held as
// unlinked, for an operator. A code invoice still credits: its buyer reads
// its code with the status token.
func MarkCryptoPaymentIntentCreditedInTx(
	tx server.PgTx,
	ctx context.Context,
	intentId server.Id,
	creditedAt time.Time,
	creditedUsdNanoCents NanoCents,
) (credited bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE crypto_payment_intent
			SET credited_at = $2, credited_usd_nano_cents = $3
			WHERE intent_id = $1 AND credited_at IS NULL AND voided_at IS NULL
			  AND (delivery = $4 OR network_id IS NOT NULL)
		`,
		intentId,
		creditedAt,
		creditedUsdNanoCents,
		CryptoDeliveryCode,
	))
	return tag.RowsAffected() == 1
}

// SetCryptoPaymentIntentGrantInTx records what the credit granted: the
// transfer balance and/or the balance code.
func SetCryptoPaymentIntentGrantInTx(
	tx server.PgTx,
	ctx context.Context,
	intentId server.Id,
	balanceId *server.Id,
	balanceCodeId *server.Id,
) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE crypto_payment_intent
			SET balance_id = $2, balance_code_id = $3
			WHERE intent_id = $1
		`,
		intentId,
		balanceId,
		balanceCodeId,
	))
}

// UncreditCryptoPaymentIntentInTx takes back an invoice's credit after what
// it granted was ended because the paying transaction left the chain: the
// invoice is open again (not credited), with its receipts held for review, so
// `bringyourctl crypto credit` can grant it again through the one credit. A
// code's balance code stops naming the invoice, so a new credit makes a new
// code. A refunded invoice keeps its credit: its coins went back, so nothing
// may grant it again. uncredited = false when it was not credited, or was
// refunded.
func UncreditCryptoPaymentIntentInTx(tx server.PgTx, ctx context.Context, intentId server.Id) (uncredited bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE crypto_payment_intent
			SET credited_at = NULL,
				credited_usd_nano_cents = NULL,
				balance_id = NULL,
				balance_code_id = NULL,
				credit_failure_count = 0
			WHERE intent_id = $1 AND credited_at IS NOT NULL AND refunded_at IS NULL
		`,
		intentId,
	))
	uncredited = tag.RowsAffected() == 1
	if uncredited {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE transfer_balance_code
				SET purchase_event_id = $2, purchase_email = ''
				WHERE purchase_event_id = $1
			`,
			CryptoPaymentPurchaseEventId(intentId),
			"crypto/ended/"+server.NewId().String(),
		))
	}
	return
}

// MarkCryptoPaymentIntentRefundedInTx is the operator refund's one-shot: only
// a credited invoice that was not refunded yet is marked, linked or unlinked
// (its refund finds what it bought through the unlink pointers of its refund
// code, or, for one with no refund code, of its id;
// crypto_payment_refund_model.go). An unlinked invoice keeps its times to the
// day, as the unlink left them. refunded = false otherwise.
func MarkCryptoPaymentIntentRefundedInTx(tx server.PgTx, ctx context.Context, intentId server.Id, now time.Time) (refunded bool) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE crypto_payment_intent
			SET refunded_at = CASE
				WHEN unlinked_at IS NULL THEN $2
				ELSE date_trunc('day', $2::timestamp)
			END
			WHERE intent_id = $1
			  AND refunded_at IS NULL
			  AND credited_at IS NOT NULL
		`,
		intentId,
		now,
	))
	return tag.RowsAffected() == 1
}

// The credits of one invoice that may fail in a row before its receipts go to
// review (credit_failed).
const CryptoPaymentCreditFailureLimit = 5

// AddCryptoPaymentIntentCreditFailure counts one more failed credit of an
// invoice and returns the count.
func AddCryptoPaymentIntentCreditFailure(ctx context.Context, intentId server.Id) (count int) {
	server.Tx(ctx, func(tx server.PgTx) {
		count = 0
		err := tx.QueryRow(
			ctx,
			`
				UPDATE crypto_payment_intent
				SET credit_failure_count = credit_failure_count + 1
				WHERE intent_id = $1 AND credited_at IS NULL
				RETURNING credit_failure_count
			`,
			intentId,
		).Scan(&count)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		server.Raise(err)
	}, server.TxReadCommitted)
	return
}

// VoidCryptoPaymentIntent closes an open invoice by hand. A payment that
// still arrives for it goes to review. voided = false when it is credited,
// already void, or missing.
func VoidCryptoPaymentIntent(ctx context.Context, intentId server.Id, now time.Time) (voided bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE crypto_payment_intent
				SET voided_at = $2
				WHERE intent_id = $1 AND credited_at IS NULL AND voided_at IS NULL
			`,
			intentId,
			now,
		))
		voided = tag.RowsAffected() == 1
	}, server.TxReadCommitted)
	return
}

// ListCryptoPaymentIntents lists invoices for the operator tools, newest
// first. asset "" lists every coin.
func ListCryptoPaymentIntents(ctx context.Context, asset string, limit int) (intents []*CryptoPaymentIntent) {
	intents = []*CryptoPaymentIntent{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT `+cryptoPaymentIntentColumns+`
				FROM crypto_payment_intent
				WHERE ($1 = '' OR asset = $1)
				ORDER BY create_time DESC
				LIMIT $2
			`,
			asset,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				intents = append(intents, scanCryptoPaymentIntent(result))
			}
		})
	})
	return
}

// ----- receipts -----

// CryptoPaymentReceipt is one incoming output, keyed by the coin, the
// transaction and the output within it.
type CryptoPaymentReceipt struct {
	Asset     string
	TxId      string
	OutputKey string
	// nil: paid to an address no invoice was given
	IntentId *server.Id
	// the address as the wallet reports it, and its index in the wallet (the
	// Monero subaddress minor index, the Zcash diversifier index)
	Address      string
	AddressIndex *int64
	// zec: the pool the output landed in (orchard, ironwood, sapling,
	// transparent), as last reported
	Pool         string
	AmountAtomic int64
	// nil while in the mempool
	BlockHeight   *int64
	Confirmations int
	// when it was first seen: the daemon's mempool or block time, not before
	// the invoice's quote and not after the scan (mmm/ZCASH-CONTRACT.md §3.13.4)
	FirstSeenAt time.Time
	// the wallet's height when it was first seen
	FirstSeenHeight  *int64
	FirstSeenRateUsd *float64
	ConfirmedAt      *time.Time
	FinalAt          *time.Time
	// this receipt's share of the credited USD value
	UsdValueNanoCents *NanoCents
	State             string
	ReviewReason      string
	UpdateTime        time.Time
}

// Key is the receipt's identity.
func (self *CryptoPaymentReceipt) Key() CryptoPaymentReceiptKey {
	return CryptoPaymentReceiptKey{Asset: self.Asset, TxId: self.TxId, OutputKey: self.OutputKey}
}

type CryptoPaymentReceiptKey struct {
	Asset     string
	TxId      string
	OutputKey string
}

const cryptoPaymentReceiptColumns = `
	asset,
	tx_id,
	output_key,
	intent_id,
	address,
	address_index,
	pool,
	amount_atomic,
	block_height,
	confirmations,
	first_seen_at,
	first_seen_height,
	first_seen_rate_usd,
	confirmed_at,
	final_at,
	usd_value_nano_cents,
	state,
	review_reason,
	update_time
`

func scanCryptoPaymentReceipt(result pgx.Rows) *CryptoPaymentReceipt {
	receipt := &CryptoPaymentReceipt{}
	var address *string
	var pool *string
	var reviewReason *string
	server.Raise(result.Scan(
		&receipt.Asset,
		&receipt.TxId,
		&receipt.OutputKey,
		&receipt.IntentId,
		&address,
		&receipt.AddressIndex,
		&pool,
		&receipt.AmountAtomic,
		&receipt.BlockHeight,
		&receipt.Confirmations,
		&receipt.FirstSeenAt,
		&receipt.FirstSeenHeight,
		&receipt.FirstSeenRateUsd,
		&receipt.ConfirmedAt,
		&receipt.FinalAt,
		&receipt.UsdValueNanoCents,
		&receipt.State,
		&reviewReason,
		&receipt.UpdateTime,
	))
	if address != nil {
		receipt.Address = *address
	}
	if pool != nil {
		receipt.Pool = *pool
	}
	if reviewReason != nil {
		receipt.ReviewReason = *reviewReason
	}
	return receipt
}

// UpsertCryptoPaymentReceipt records what the wallet reports about one output,
// idempotently on (asset, tx_id, output_key): a scan that sees it again never
// adds a second receipt. A new receipt takes the state and reason the scanner
// decided. A known one only takes the new observation (height,
// confirmations, its amount until it is credited, a first-seen rate or
// height it lacked) and moves between seen and confirmed: a mempool receipt
// the wallet flags as a double spend is seen (double_spend) and becomes
// confirmed when it is mined, and a receipt dropped before its credit
// (orphaned) comes back when the chain shows it again. An ignored receipt
// flagged as a double spend before this rule also becomes confirmed once
// mined (mmm/ZCASH-CONTRACT.md §3.13.3). Credited, review and the other ignored
// receipts keep their state: those are decisions, not observations. The
// first sighting's time stays. inserted reports a new receipt.
func UpsertCryptoPaymentReceiptInConn(connOwner server.PgConn, ctx context.Context, receipt *CryptoPaymentReceipt) (inserted bool, stored *CryptoPaymentReceipt) {
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		inserted, stored = UpsertCryptoPaymentReceiptInTx(tx, ctx, receipt)
	}, server.TxReadCommitted)
	return
}

func UpsertCryptoPaymentReceiptInTx(tx server.PgTx, ctx context.Context, receipt *CryptoPaymentReceipt) (inserted bool, stored *CryptoPaymentReceipt) {
	now := server.NowUtc()
	if receipt.FirstSeenAt.IsZero() {
		receipt.FirstSeenAt = now
	}
	var confirmedAt *time.Time
	if receipt.BlockHeight != nil {
		confirmedAt = &now
	}
	result, err := tx.Query(
		ctx,
		`
			INSERT INTO crypto_payment_receipt AS receipt (
				asset,
				tx_id,
				output_key,
				intent_id,
				address,
				address_index,
				pool,
				amount_atomic,
				block_height,
				confirmations,
				first_seen_at,
				first_seen_height,
				first_seen_rate_usd,
				confirmed_at,
				state,
				review_reason,
				update_time
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $17, $12, $13, $14, $15, $16)
			ON CONFLICT (asset, tx_id, output_key) DO UPDATE
			SET block_height = EXCLUDED.block_height,
				pool = COALESCE(EXCLUDED.pool, receipt.pool),
				amount_atomic = CASE
					WHEN receipt.state = 'credited' THEN receipt.amount_atomic
					ELSE EXCLUDED.amount_atomic
				END,
				confirmations = EXCLUDED.confirmations,
				confirmed_at = COALESCE(
					receipt.confirmed_at,
					CASE WHEN `+cryptoReceiptUnlinkedSql("receipt")+` THEN date_trunc('day', EXCLUDED.confirmed_at) ELSE EXCLUDED.confirmed_at END
				),
				first_seen_height = COALESCE(receipt.first_seen_height, EXCLUDED.first_seen_height),
				first_seen_rate_usd = COALESCE(receipt.first_seen_rate_usd, EXCLUDED.first_seen_rate_usd),
				state = CASE
					WHEN receipt.state IN ('seen', 'confirmed', 'orphaned')
					  OR (receipt.state = 'ignored' AND receipt.review_reason = 'double_spend'
						  AND EXCLUDED.block_height IS NOT NULL) THEN
						CASE WHEN EXCLUDED.block_height IS NULL THEN 'seen' ELSE 'confirmed' END
					ELSE receipt.state
				END,
				review_reason = CASE
					WHEN receipt.state IN ('seen', 'confirmed', 'orphaned')
					  OR (receipt.state = 'ignored' AND receipt.review_reason = 'double_spend'
						  AND EXCLUDED.block_height IS NOT NULL) THEN
						CASE
							WHEN EXCLUDED.block_height IS NULL AND EXCLUDED.review_reason = 'double_spend' THEN 'double_spend'
							ELSE NULL
						END
					ELSE receipt.review_reason
				END,
				update_time = CASE
					WHEN `+cryptoReceiptUnlinkedSql("receipt")+` THEN date_trunc('day', EXCLUDED.update_time)
					ELSE EXCLUDED.update_time
				END
			RETURNING (xmax = 0), `+cryptoPaymentReceiptColumns,
		receipt.Asset,
		receipt.TxId,
		receipt.OutputKey,
		receipt.IntentId,
		nullIfEmptyString(receipt.Address),
		receipt.AddressIndex,
		nullIfEmptyString(receipt.Pool),
		receipt.AmountAtomic,
		receipt.BlockHeight,
		receipt.Confirmations,
		receipt.FirstSeenAt,
		receipt.FirstSeenRateUsd,
		confirmedAt,
		receipt.State,
		nullIfEmptyString(receipt.ReviewReason),
		now,
		receipt.FirstSeenHeight,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			stored = &CryptoPaymentReceipt{}
			var address *string
			var pool *string
			var reviewReason *string
			server.Raise(result.Scan(
				&inserted,
				&stored.Asset,
				&stored.TxId,
				&stored.OutputKey,
				&stored.IntentId,
				&address,
				&stored.AddressIndex,
				&pool,
				&stored.AmountAtomic,
				&stored.BlockHeight,
				&stored.Confirmations,
				&stored.FirstSeenAt,
				&stored.FirstSeenHeight,
				&stored.FirstSeenRateUsd,
				&stored.ConfirmedAt,
				&stored.FinalAt,
				&stored.UsdValueNanoCents,
				&stored.State,
				&reviewReason,
				&stored.UpdateTime,
			))
			if address != nil {
				stored.Address = *address
			}
			if pool != nil {
				stored.Pool = *pool
			}
			if reviewReason != nil {
				stored.ReviewReason = *reviewReason
			}
		}
	})
	return
}

// GetCryptoPaymentReceiptsForIntent lists an invoice's receipts, oldest first.
func GetCryptoPaymentReceiptsForIntent(ctx context.Context, intentId server.Id) []*CryptoPaymentReceipt {
	return GetCryptoPaymentReceiptsForIntentInConn(nil, ctx, intentId)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetCryptoPaymentReceiptsForIntentInConn(connOwner server.PgConn, ctx context.Context, intentId server.Id) (receipts []*CryptoPaymentReceipt) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		receipts = getCryptoPaymentReceiptsForIntent(ctx, conn, intentId)
	})
	return
}

// GetCryptoPaymentReceiptsForIntentInTx reads an invoice's receipts in the
// caller's transaction.
func GetCryptoPaymentReceiptsForIntentInTx(tx server.PgTx, ctx context.Context, intentId server.Id) []*CryptoPaymentReceipt {
	return getCryptoPaymentReceiptsForIntent(ctx, tx, intentId)
}

func getCryptoPaymentReceiptsForIntent(ctx context.Context, query server.PgCanQuery, intentId server.Id) []*CryptoPaymentReceipt {
	receipts := []*CryptoPaymentReceipt{}
	result, err := query.Query(
		ctx,
		`
			SELECT `+cryptoPaymentReceiptColumns+`
			FROM crypto_payment_receipt
			WHERE intent_id = $1
			ORDER BY first_seen_at, tx_id, output_key
		`,
		intentId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			receipts = append(receipts, scanCryptoPaymentReceipt(result))
		}
	})
	return receipts
}

// cryptoReceiptUnlinkedSql is whether the receipt row of alias belongs to an
// unlinked invoice: its times are then written as their day, as the unlink
// wrote the times it found, so a time written after the unlink (a re-report
// within the reorg window, a state's change, a final mark) never joins the
// payment to what it bought (F1 of the second review).
func cryptoReceiptUnlinkedSql(alias string) string {
	return `EXISTS (
		SELECT 1 FROM crypto_payment_intent unlinked_intent
		WHERE unlinked_intent.intent_id = ` + alias + `.intent_id
		  AND unlinked_intent.unlinked_at IS NOT NULL
	)`
}

// SetCryptoPaymentReceiptsStateInTx moves the given receipts to a state with
// its reason ("" clears it). Only receipts of the invoice move.
func SetCryptoPaymentReceiptsStateInTx(
	tx server.PgTx,
	ctx context.Context,
	intentId *server.Id,
	keys []CryptoPaymentReceiptKey,
	state string,
	reviewReason string,
) {
	now := server.NowUtc()
	for _, key := range keys {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE crypto_payment_receipt
				SET state = $5, review_reason = $6,
					update_time = CASE WHEN `+cryptoReceiptUnlinkedSql("crypto_payment_receipt")+` THEN $8::timestamp ELSE $7::timestamp END
				WHERE asset = $1 AND tx_id = $2 AND output_key = $3
				  AND intent_id IS NOT DISTINCT FROM $4
			`,
			key.Asset,
			key.TxId,
			key.OutputKey,
			intentId,
			state,
			nullIfEmptyString(reviewReason),
			now,
			now.Truncate(24*time.Hour),
		))
	}
}

// SetCryptoPaymentReceiptsState is SetCryptoPaymentReceiptsStateInTx in its
// own transaction on the caller's connection.
func SetCryptoPaymentReceiptsStateInConn(
	connOwner server.PgConn,
	ctx context.Context,
	intentId *server.Id,
	keys []CryptoPaymentReceiptKey,
	state string,
	reviewReason string,
) {
	if len(keys) == 0 {
		return
	}
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		SetCryptoPaymentReceiptsStateInTx(tx, ctx, intentId, keys, state, reviewReason)
	}, server.TxReadCommitted)
}

// SetCryptoPaymentReceiptUsdValueInTx records a credited receipt's share of
// the credit's USD value.
func SetCryptoPaymentReceiptUsdValueInTx(tx server.PgTx, ctx context.Context, key CryptoPaymentReceiptKey, usdValueNanoCents NanoCents) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE crypto_payment_receipt
			SET usd_value_nano_cents = $4
			WHERE asset = $1 AND tx_id = $2 AND output_key = $3
		`,
		key.Asset,
		key.TxId,
		key.OutputKey,
		usdValueNanoCents,
	))
}

// SetCryptoPaymentReceiptFirstSeenRate fills a receipt's first-seen rate when
// it has none yet (the rate was unavailable when it was first seen).
func SetCryptoPaymentReceiptFirstSeenRateInConn(connOwner server.PgConn, ctx context.Context, key CryptoPaymentReceiptKey, rateUsd float64) {
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE crypto_payment_receipt
				SET first_seen_rate_usd = $4
				WHERE asset = $1 AND tx_id = $2 AND output_key = $3 AND first_seen_rate_usd IS NULL
			`,
			key.Asset,
			key.TxId,
			key.OutputKey,
			rateUsd,
		))
	}, server.TxReadCommitted)
}

// MarkCryptoPaymentReceiptsFinalInConn stamps final_at on the coin's receipts
// in blocks at least finalConfirmations deep. Returns how many it stamped.
func MarkCryptoPaymentReceiptsFinalInConn(
	connOwner server.PgConn,
	ctx context.Context,
	asset string,
	keys []CryptoPaymentReceiptKey,
	now time.Time,
) (marked int64) {
	if len(keys) == 0 {
		return 0
	}
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		marked = 0
		for _, key := range keys {
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE crypto_payment_receipt
					SET final_at = CASE WHEN `+cryptoReceiptUnlinkedSql("crypto_payment_receipt")+` THEN $5::timestamp ELSE $4::timestamp END
					WHERE asset = $1 AND tx_id = $2 AND output_key = $3
					  AND final_at IS NULL AND block_height IS NOT NULL
				`,
				asset,
				key.TxId,
				key.OutputKey,
				now,
				now.Truncate(24*time.Hour),
			))
			marked += tag.RowsAffected()
		}
	}, server.TxReadCommitted)
	return
}

// ListCryptoPaymentReceiptsByStateInConn lists the coin's receipts in the
// given states, oldest first.
func ListCryptoPaymentReceiptsByStateInConn(
	connOwner server.PgConn,
	ctx context.Context,
	asset string,
	states []string,
	limit int,
) (receipts []*CryptoPaymentReceipt) {
	receipts = []*CryptoPaymentReceipt{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT `+cryptoPaymentReceiptColumns+`
				FROM crypto_payment_receipt
				WHERE ($1 = '' OR asset = $1) AND state = ANY($2)
				ORDER BY first_seen_at, tx_id, output_key
				LIMIT $3
			`,
			asset,
			states,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				receipts = append(receipts, scanCryptoPaymentReceipt(result))
			}
		})
	})
	return
}

// ListCryptoPaymentReceiptsToVerifyInConn lists the coin's credited receipts
// the reconciler re-checks against the wallet: those stamped final since
// finalSince, and those credited before staleBefore that never reached final
// depth (a credited transaction that left the chain stops being reported, so
// it would never be stamped final). A receipt of an invoice unlinked once
// final (its refund code was shown) carries the day as its update time, so
// it is due at once: an early check of a receipt the wallet still shows
// changes nothing.
func ListCryptoPaymentReceiptsToVerifyInConn(
	connOwner server.PgConn,
	ctx context.Context,
	asset string,
	finalSince time.Time,
	staleBefore time.Time,
	limit int,
) (receipts []*CryptoPaymentReceipt) {
	receipts = []*CryptoPaymentReceipt{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT `+cryptoPaymentReceiptColumns+`
				FROM crypto_payment_receipt
				WHERE asset = $1
				  AND state = 'credited'
				  AND (
					$2 <= final_at
					OR (final_at IS NULL AND update_time < $3)
				  )
				ORDER BY first_seen_at, tx_id, output_key
				LIMIT $4
			`,
			asset,
			finalSince,
			staleBefore,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				receipts = append(receipts, scanCryptoPaymentReceipt(result))
			}
		})
	})
	return
}

// SumCryptoPaymentReceiptsInConn totals the coin's mined receipts in the
// height range [fromHeight, toHeight) that still count as on the chain (every
// state but orphaned), for the reconciler's ledger check against the wallet.
func SumCryptoPaymentReceiptsInConn(
	connOwner server.PgConn,
	ctx context.Context,
	asset string,
	fromHeight int64,
	toHeight int64,
) (totalAtomic int64, count int) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT COALESCE(sum(amount_atomic), 0)::bigint, count(*)
				FROM crypto_payment_receipt
				WHERE asset = $1
				  AND $2 <= block_height AND block_height < $3
				  AND state <> 'orphaned'
				  AND NOT (state = 'review' AND review_reason = 'orphaned')
			`,
			asset,
			fromHeight,
			toHeight,
		).Scan(&totalAtomic, &count))
	})
	return
}

// CountCryptoPaymentReceiptsByState counts the coin's receipts per state and
// review reason (the metrics).
func CountCryptoPaymentReceiptsByState(ctx context.Context, asset string) map[[2]string]int64 {
	counts := map[[2]string]int64{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT state, COALESCE(review_reason, ''), count(*)
				FROM crypto_payment_receipt
				WHERE asset = $1
				GROUP BY state, COALESCE(review_reason, '')
			`,
			asset,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var state string
				var reason string
				var count int64
				server.Raise(result.Scan(&state, &reason, &count))
				counts[[2]string{state, reason}] = count
			}
		})
	})
	return counts
}

// ----- address pool -----

// AllocateCryptoPaymentAddressInTx takes the coin's lowest free pool address
// for an invoice. SKIP LOCKED: two invoices made at once never draw the same
// address, and neither waits on the other. ok = false when the pool is empty.
// allocatedIntentId is the invoice id the address was made for, when the
// pool row reserved one (a Coinbase deposit address is named with the id of
// the invoice it serves), else intentId: the caller gives the invoice this id.
func AllocateCryptoPaymentAddressInTx(
	tx server.PgTx,
	ctx context.Context,
	asset string,
	intentId server.Id,
	now time.Time,
) (address string, addressIndex int64, allocatedIntentId server.Id, ok bool) {
	err := tx.QueryRow(
		ctx,
		`
			UPDATE crypto_payment_address
			SET allocated_at = $3, intent_id = COALESCE(crypto_payment_address.intent_id, $2)
			WHERE (asset, address_index) = (
				SELECT asset, address_index
				FROM crypto_payment_address
				WHERE asset = $1 AND allocated_at IS NULL
				ORDER BY address_index
				LIMIT 1
				FOR UPDATE SKIP LOCKED
			)
			RETURNING address, address_index, intent_id
		`,
		asset,
		intentId,
		now,
	).Scan(&address, &addressIndex, &allocatedIntentId)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, server.Id{}, false
	}
	server.Raise(err)
	return address, addressIndex, allocatedIntentId, true
}

// CryptoPaymentAddress is a pre-derived receive address.
type CryptoPaymentAddress struct {
	Asset        string
	AddressIndex int64
	Address      string
	// the id of the invoice the address will serve, when it was made for one:
	// a Coinbase deposit address is created with that id as its name, so the
	// invoice that draws it takes this id (AllocateCryptoPaymentAddressInTx).
	// nil for a derived address (Monero, Zcash)
	ReservedIntentId *server.Id
}

// AddCryptoPaymentAddresses adds freshly derived addresses to the pool. An
// address or index already present is skipped. Returns how many were added.
// A free row's intent_id holds its reserved invoice id until it is drawn.
func AddCryptoPaymentAddresses(ctx context.Context, addresses []*CryptoPaymentAddress) (added int64) {
	if len(addresses) == 0 {
		return 0
	}
	server.Tx(ctx, func(tx server.PgTx) {
		added = 0
		for _, address := range addresses {
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO crypto_payment_address (asset, address_index, address, intent_id)
					VALUES ($1, $2, $3, $4)
					ON CONFLICT DO NOTHING
				`,
				address.Asset,
				address.AddressIndex,
				address.Address,
				address.ReservedIntentId,
			))
			added += tag.RowsAffected()
		}
	}, server.TxReadCommitted)
	return
}

// GetCryptoPaymentAddressIndexesInConn maps each given address of a coin that
// the pool holds (drawn by an invoice or still free) to its index. Addresses
// the pool does not hold are absent. The per-address coins match a transfer to
// the invoice by this index. Reuse the caller's PostgreSQL session; nil
// selects the outer acquisition boundary.
func GetCryptoPaymentAddressIndexesInConn(connOwner server.PgConn, ctx context.Context, asset string, addresses []string) map[string]int64 {
	indexes := map[string]int64{}
	if len(addresses) == 0 {
		return indexes
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT address, address_index FROM crypto_payment_address WHERE asset = $1 AND address = ANY($2)`,
			asset,
			addresses,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var address string
				var index int64
				server.Raise(result.Scan(&address, &index))
				indexes[address] = index
			}
		})
	})
	return indexes
}

// CryptoPaymentWatchedAddress is an invoice address a per-address coin's
// scanner reads the chain for.
type CryptoPaymentWatchedAddress struct {
	Address      string
	AddressIndex int64
	IntentId     server.Id
	// read every scan: the invoice is open, or a payment to it is not yet at
	// its final depth. Otherwise it closed within the watch window (expired,
	// credited or voided) and is read less often, for a late or extra payment.
	Hot bool
}

// The invoice addresses of a per-address coin (ETH, SOL) its scanner reads
// every scan or often: open invoices, invoices with a receipt still in the
// mempool or not yet confirmed, and invoices that expired, were credited or
// were voided after watchSince; a credited invoice also once it is unlinked,
// whose credit's time is its day, through the day after (a second payment's
// webhook hint can be lost). Hot first, newest first, at most limit. Every
// other address an invoice was given is read by the scan's sweep
// (ListCryptoAddressesToSweepInConn). Reuse the caller's PostgreSQL session;
// nil selects the outer acquisition boundary.
func ListCryptoPaymentWatchedAddressesInConn(
	connOwner server.PgConn,
	ctx context.Context,
	asset string,
	now time.Time,
	watchSince time.Time,
	limit int,
) (addresses []*CryptoPaymentWatchedAddress) {
	addresses = []*CryptoPaymentWatchedAddress{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT address, address_index, intent_id, hot
				FROM (
					SELECT
						intent.address,
						intent.address_index,
						intent.intent_id,
						intent.create_time,
						(
							(intent.credited_at IS NULL AND intent.voided_at IS NULL AND $2 < intent.expires_at)
							OR EXISTS (
								SELECT 1 FROM crypto_payment_receipt receipt
								WHERE receipt.intent_id = intent.intent_id
								  AND receipt.state IN ('seen', 'confirmed')
							)
						) AS hot
					FROM crypto_payment_intent intent
					WHERE intent.asset = $1
					  AND intent.address_index IS NOT NULL
					  AND (intent.unlinked_at IS NULL OR intent.credited_at IS NOT NULL)
					  AND (
						(intent.credited_at IS NULL AND intent.voided_at IS NULL AND $3 < intent.expires_at)
						OR $3 < intent.credited_at
						-- unlinked once final, its credit's time is its day
						OR (intent.unlinked_at IS NOT NULL AND $3 < intent.credited_at + interval '1 day')
						OR $3 < intent.voided_at
						OR EXISTS (
							SELECT 1 FROM crypto_payment_receipt receipt
							WHERE receipt.intent_id = intent.intent_id
							  AND receipt.state IN ('seen', 'confirmed')
						)
					  )
				) watched
				ORDER BY hot DESC, create_time DESC
				LIMIT $4
			`,
			asset,
			now,
			watchSince,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				address := &CryptoPaymentWatchedAddress{}
				server.Raise(result.Scan(&address.Address, &address.AddressIndex, &address.IntentId, &address.Hot))
				addresses = append(addresses, address)
			}
		})
	})
	return
}

// An address an invoice of a coin was given: the pool index the invoice drew
// it at, and when the invoice was made (the day only, once the retention
// unlink has passed it).
type CryptoPaymentIssuedAddress struct {
	AddressIndex int64
	CreateTime   time.Time
}

// Whether an invoice of the coin was ever given an address of the pool: one
// probe of the invoice address index. Reuse the caller's PostgreSQL session;
// nil selects the outer acquisition boundary.
func CryptoPaymentAddressesIssuedInConn(connOwner server.PgConn, ctx context.Context, asset string) (issued bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1 FROM crypto_payment_intent
					WHERE asset = $1 AND address_index IS NOT NULL AND solana_reference IS NULL
				)
			`,
			asset,
		).Scan(&issued))
	})
	return
}

// Maps each given address of a coin that an invoice was ever given to its
// pool index and the invoice's time, in one lookup by the invoice address
// index: every invoice, open or closed, credited, voided or past the
// retention unlink, since a payment can reach any of them at any time. The
// block readers ask it with every address their blocks pay (Bitcoin once a
// block, TAO once a scan) and judge the invoice's time against the block's:
// an invoice made after its block was mined was not paid in it. Addresses no
// invoice was given are absent. Reuse the caller's PostgreSQL session; nil
// selects the outer acquisition boundary.
func GetCryptoPaymentIssuedAddressesInConn(
	connOwner server.PgConn,
	ctx context.Context,
	asset string,
	addresses []string,
) (issuedAddresses map[string]*CryptoPaymentIssuedAddress) {
	issuedAddresses = map[string]*CryptoPaymentIssuedAddress{}
	if len(addresses) == 0 {
		return
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT address, address_index, create_time
				FROM crypto_payment_intent
				WHERE asset = $1
				  AND address = ANY($2)
				  AND solana_reference IS NULL
				  AND address_index IS NOT NULL
			`,
			asset,
			addresses,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var address string
				issuedAddress := &CryptoPaymentIssuedAddress{}
				server.Raise(result.Scan(&address, &issuedAddress.AddressIndex, &issuedAddress.CreateTime))
				issuedAddresses[address] = issuedAddress
			}
		})
	})
	return
}

// GetCryptoPaymentReceiptAddressesForTxInConn lists the addresses a coin's
// stored receipts of one transaction were paid to, for a re-read of the
// transaction by a per-address coin (a transfer by a contract does not name
// its recipient in the transaction). Reuse the caller's PostgreSQL session;
// nil selects the outer acquisition boundary.
func GetCryptoPaymentReceiptAddressesForTxInConn(connOwner server.PgConn, ctx context.Context, asset string, txId string) (addresses []string) {
	addresses = []string{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT address FROM crypto_payment_receipt
				WHERE asset = $1 AND tx_id = $2 AND address IS NOT NULL
				ORDER BY address
			`,
			asset,
			txId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var address string
				server.Raise(result.Scan(&address))
				addresses = append(addresses, address)
			}
		})
	})
	return
}

// GetCryptoPaymentInvoiceAddressesInConn lists which of the given addresses
// are invoice addresses of the coin (any invoice, open or closed).
// The Helius and Alchemy webhooks use it to tell a payment to one of our
// invoices from an unrelated transfer. Reuse the caller's PostgreSQL session;
// nil selects the outer acquisition boundary.
func GetCryptoPaymentInvoiceAddressesInConn(connOwner server.PgConn, ctx context.Context, asset string, addresses []string) (invoiceAddresses []string) {
	invoiceAddresses = []string{}
	if len(addresses) == 0 {
		return
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT address FROM crypto_payment_intent
				WHERE asset = $1 AND address = ANY($2) AND solana_reference IS NULL
				ORDER BY address
			`,
			asset,
			addresses,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var address string
				server.Raise(result.Scan(&address))
				invoiceAddresses = append(invoiceAddresses, address)
			}
		})
	})
	return
}

// CountFreeCryptoPaymentAddresses is the coin's pool depth.
func CountFreeCryptoPaymentAddresses(ctx context.Context, asset string) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT count(*) FROM crypto_payment_address WHERE asset = $1 AND allocated_at IS NULL`,
			asset,
		).Scan(&count))
	})
	return
}

// MaxCryptoPaymentAddressIndex is the highest index the coin's pool holds,
// -1 when it is empty.
func MaxCryptoPaymentAddressIndex(ctx context.Context, asset string) (maxIndex int64) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COALESCE(max(address_index), -1) FROM crypto_payment_address WHERE asset = $1`,
			asset,
		).Scan(&maxIndex))
	})
	return
}

// GetCryptoPaymentPoolAddressAt is the coin's pool address with the lowest
// index (lowest = true) or the highest; ok = false when the pool is empty.
// The lowest is the wallet identity check's reference (an address derived
// long ago that a different wallet would not derive again); the highest is
// the one a Monero wallet must still own after a rebuild.
func GetCryptoPaymentPoolAddressAt(ctx context.Context, asset string, lowest bool) (addressIndex int64, address string, ok bool) {
	return GetCryptoPaymentPoolAddressAtInConn(nil, ctx, asset, lowest)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetCryptoPaymentPoolAddressAtInConn(connOwner server.PgConn, ctx context.Context, asset string, lowest bool) (addressIndex int64, address string, ok bool) {
	order := "DESC"
	if lowest {
		order = "ASC"
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT address_index, address FROM crypto_payment_address WHERE asset = $1 ORDER BY address_index `+order+` LIMIT 1`,
			asset,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&addressIndex, &address))
				ok = true
			}
		})
	})
	return
}

// IsCryptoPaymentPoolAddress reports whether an address was derived for the
// pool, issued or not.
func IsCryptoPaymentPoolAddressInConn(connOwner server.PgConn, ctx context.Context, asset string, address string) (pool bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT 1 FROM crypto_payment_address WHERE asset = $1 AND address = $2`,
			asset,
			address,
		)
		server.WithPgResult(result, err, func() {
			pool = result.Next()
		})
	})
	return
}

// ----- scan cursor -----

// CryptoScanCursor is where a coin's scanner is.
type CryptoScanCursor struct {
	Asset         string
	Height        int64
	BlockHash     string
	WalletHeight  *int64
	NodeHeight    *int64
	NetworkHeight *int64
	LastSuccessAt *time.Time
	LastError     string
	UpdateTime    time.Time
}

// GetCryptoScanCursor reads the coin's cursor, or nil before its first scan.
func GetCryptoScanCursor(ctx context.Context, asset string) *CryptoScanCursor {
	return GetCryptoScanCursorInConn(nil, ctx, asset)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetCryptoScanCursorInConn(connOwner server.PgConn, ctx context.Context, asset string) (cursor *CryptoScanCursor) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT asset, height, block_hash, wallet_height, node_height, network_height,
				       last_success_at, last_error, update_time
				FROM crypto_scan_cursor
				WHERE asset = $1
			`,
			asset,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				cursor = &CryptoScanCursor{}
				var blockHash *string
				var lastError *string
				server.Raise(result.Scan(
					&cursor.Asset,
					&cursor.Height,
					&blockHash,
					&cursor.WalletHeight,
					&cursor.NodeHeight,
					&cursor.NetworkHeight,
					&cursor.LastSuccessAt,
					&lastError,
					&cursor.UpdateTime,
				))
				if blockHash != nil {
					cursor.BlockHash = *blockHash
				}
				if lastError != nil {
					cursor.LastError = *lastError
				}
			}
		})
	})
	return
}

// SetCryptoScanCursorSuccess records a complete scan: the height the next
// scan starts from (before its reorg window) and the heights it saw. A node
// or network height of 0 is unknown and stored as NULL: the quote path then
// treats the coin as unavailable, and nothing is orphaned on its word.
func SetCryptoScanCursorSuccessInConn(
	connOwner server.PgConn,
	ctx context.Context,
	asset string,
	height int64,
	walletHeight int64,
	nodeHeight int64,
	networkHeight int64,
	now time.Time,
) {
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO crypto_scan_cursor
				(asset, height, wallet_height, node_height, network_height, last_success_at, last_error, update_time)
				VALUES ($1, $2, $3, NULLIF($4, 0), NULLIF($5, 0), $6, NULL, $6)
				ON CONFLICT (asset) DO UPDATE
				SET height = EXCLUDED.height,
					wallet_height = EXCLUDED.wallet_height,
					node_height = EXCLUDED.node_height,
					network_height = EXCLUDED.network_height,
					last_success_at = EXCLUDED.last_success_at,
					last_error = NULL,
					update_time = EXCLUDED.update_time
			`,
			asset,
			height,
			walletHeight,
			nodeHeight,
			networkHeight,
			now,
		))
	}, server.TxReadCommitted)
}

// CryptoScanChain is a block reader's view of the recent chain, kept with its
// coin's cursor (the Bitcoin block scanner, controller/crypto_pay_bitcoin.go):
// the cursor's height and block hash, and the recent blocks it read, in the
// reader's own json (crypto_scan_cursor.recent_blocks).
type CryptoScanChain struct {
	Height       int64
	BlockHash    string
	RecentBlocks string
}

// GetCryptoScanChainInConn reads the coin's kept chain, or nil before its
// first scan. Only a block reader reads it: the other coins' cursors are read
// without recent_blocks. Reuse the caller's PostgreSQL session; nil selects
// the outer acquisition boundary.
func GetCryptoScanChainInConn(connOwner server.PgConn, ctx context.Context, asset string) (chain *CryptoScanChain) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT height, block_hash, recent_blocks::text
				FROM crypto_scan_cursor
				WHERE asset = $1
			`,
			asset,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				chain = &CryptoScanChain{}
				var blockHash *string
				var recentBlocks *string
				server.Raise(result.Scan(&chain.Height, &blockHash, &recentBlocks))
				if blockHash != nil {
					chain.BlockHash = *blockHash
				}
				if recentBlocks != nil {
					chain.RecentBlocks = *recentBlocks
				}
			}
		})
	})
	return
}

// SetCryptoScanCursorChainSuccessInConn is SetCryptoScanCursorSuccessInConn
// for a block reader: the cursor, the heights and the reader's kept chain in
// one write, so the chain a reader starts from is always the one its last
// complete scan left.
func SetCryptoScanCursorChainSuccessInConn(
	connOwner server.PgConn,
	ctx context.Context,
	asset string,
	walletHeight int64,
	nodeHeight int64,
	networkHeight int64,
	now time.Time,
	chain *CryptoScanChain,
) {
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO crypto_scan_cursor
				(asset, height, block_hash, recent_blocks, wallet_height, node_height, network_height, last_success_at, last_error, update_time)
				VALUES ($1, $2, $3, $4::jsonb, $5, NULLIF($6, 0), NULLIF($7, 0), $8, NULL, $8)
				ON CONFLICT (asset) DO UPDATE
				SET height = EXCLUDED.height,
					block_hash = EXCLUDED.block_hash,
					recent_blocks = EXCLUDED.recent_blocks,
					wallet_height = EXCLUDED.wallet_height,
					node_height = EXCLUDED.node_height,
					network_height = EXCLUDED.network_height,
					last_success_at = EXCLUDED.last_success_at,
					last_error = NULL,
					update_time = EXCLUDED.update_time
			`,
			asset,
			chain.Height,
			nullIfEmptyString(chain.BlockHash),
			nullIfEmptyString(chain.RecentBlocks),
			walletHeight,
			nodeHeight,
			networkHeight,
			now,
		))
	}, server.TxReadCommitted)
}

// SetCryptoScanCursorError records why the coin's last scan failed. The
// cursor and the last success stay where they were.
func SetCryptoScanCursorErrorInConn(connOwner server.PgConn, ctx context.Context, asset string, lastError string, now time.Time) {
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO crypto_scan_cursor (asset, last_error, update_time)
				VALUES ($1, $2, $3)
				ON CONFLICT (asset) DO UPDATE
				SET last_error = EXCLUDED.last_error, update_time = EXCLUDED.update_time
			`,
			asset,
			lastError,
			now,
		))
	}, server.TxReadCommitted)
}

// ----- crediting a balance code inside the caller's transaction -----

// CreateBalanceCodeInTx is CreateBalanceCode in the caller's transaction, for
// a credit that must create its code atomically with the rest of the credit.
// The purchase event id is unique: a second call for one event creates no
// second code and returns the first (created = false).
func CreateBalanceCodeInTx(
	tx server.PgTx,
	ctx context.Context,
	balanceByteCount ByteCount,
	duration time.Duration,
	netRevenue NanoCents,
	purchaseEventId string,
	purchaseRecord string,
	purchaseEmail string,
) (balanceCode *BalanceCode, created bool, returnErr error) {
	var existingId *server.Id
	result, err := tx.Query(
		ctx,
		`SELECT balance_code_id FROM transfer_balance_code WHERE purchase_event_id = $1`,
		purchaseEventId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&existingId))
		}
	})
	if existingId != nil {
		balanceCode = &BalanceCode{}
		result, err := tx.Query(
			ctx,
			`
				SELECT create_time, start_time, end_time, balance_byte_count, net_revenue_nano_cents,
				       balance_code_secret, purchase_event_id, purchase_record, purchase_email
				FROM transfer_balance_code
				WHERE balance_code_id = $1
			`,
			*existingId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				balanceCode.BalanceCodeId = *existingId
				server.Raise(result.Scan(
					&balanceCode.CreateTime,
					&balanceCode.StartTime,
					&balanceCode.EndTime,
					&balanceCode.BalanceByteCount,
					&balanceCode.NetRevenue,
					&balanceCode.Secret,
					&balanceCode.PurchaseEventId,
					&balanceCode.PurchaseRecord,
					&balanceCode.PurchaseEmail,
				))
			}
		})
		return balanceCode, false, nil
	}

	secret, err := newCodeBase32()
	if err != nil {
		return nil, false, err
	}
	createTime := server.NowUtc()
	// the same window CreateBalanceCode gives a code: from 00:00 the day it is
	// made to 00:00 the day after its duration ends
	startTime := time.Date(createTime.Year(), createTime.Month(), createTime.Day(), 0, 0, 0, 0, createTime.Location())
	endTime := startTime.Add(24 * time.Hour).Add(duration)
	balanceCodeId := server.NewId()
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO transfer_balance_code (
				balance_code_id,
				create_time,
				start_time,
				end_time,
				balance_byte_count,
				net_revenue_nano_cents,
				balance_code_secret,
				purchase_event_id,
				purchase_record,
				purchase_email
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		`,
		balanceCodeId,
		createTime,
		startTime,
		endTime,
		balanceByteCount,
		netRevenue,
		secret,
		purchaseEventId,
		purchaseRecord,
		purchaseEmail,
	))
	return &BalanceCode{
		BalanceCodeId:    balanceCodeId,
		CreateTime:       createTime,
		StartTime:        startTime,
		EndTime:          endTime,
		BalanceByteCount: balanceByteCount,
		NetRevenue:       netRevenue,
		Secret:           secret,
		PurchaseEventId:  purchaseEventId,
		PurchaseRecord:   purchaseRecord,
		PurchaseEmail:    purchaseEmail,
	}, true, nil
}

// GetBalanceCodeSecretInConn is the secret of a balance code, for the status
// of the invoice that created it.
func GetBalanceCodeSecretInConn(connOwner server.PgConn, ctx context.Context, balanceCodeId server.Id) (secret string) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT balance_code_secret FROM transfer_balance_code WHERE balance_code_id = $1`,
			balanceCodeId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&secret))
			}
		})
	})
	return
}

// ----- ending what a credit granted -----

// EndCryptoPaymentGrantInTx ends, at now, what an invoice's credit granted
// and is still running: a plan's renewal and Pro balance (by the renewal's
// transaction id), an account or network data pack's balance, or a balance
// code (voided when unredeemed, its balance ended when redeemed). Returns the
// networks whose balances it ended, which the caller refreshes the Pro cache
// of after commit, and whether it ended anything at all (a voided code ends
// no network's balance). The caller's transaction must use OptNoRetry: a
// balance owned by another writer aborts it (errTransferBalanceOwnershipBusy)
// to retry whole.
func EndCryptoPaymentGrantInTx(
	tx server.PgTx,
	ctx context.Context,
	intent *CryptoPaymentIntent,
	market SubscriptionMarket,
	renewalTransactionId string,
	plan bool,
	now time.Time,
) (endedNetworkIds []server.Id, ended bool) {
	if plan {
		if renewalTransactionId != "" {
			endedNetworkIds = append(endedNetworkIds, EndReconciledEntitlementForTransactionsInTx(
				tx, ctx, market, []string{renewalTransactionId}, now,
			)...)
		}
		ended = 0 < len(endedNetworkIds)
		return
	}
	// a gift order's invoice (the reconcile's orphan leg; an operator's refund
	// of one is RefundCryptoGiftOrderInTx): every unredeemed code voided and
	// every redeemed code's year ended, each recorded, so a credit again
	// restores exactly them (gift_refund_model.go)
	if giftOrderId := cryptoGiftOrderIdInTx(tx, ctx, intent.IntentId); giftOrderId != nil {
		return endCryptoGiftOrderGrantInTx(tx, ctx, *giftOrderId, now)
	}
	if intent.BalanceCodeId != nil {
		_, voidedCount, endedNetworks := ClawbackBalanceCodesForPurchaseEventInTx(tx, ctx, CryptoPaymentPurchaseEventId(intent.IntentId), now)
		endedNetworkIds = append(endedNetworkIds, endedNetworks...)
		ended = 0 < voidedCount || 0 < len(endedNetworks)
		return
	}
	if intent.BalanceId != nil {
		admitted, err := tryTransferBalanceOwnershipInTx(ctx, tx, []server.Id{*intent.BalanceId})
		server.Raise(err)
		if !admitted {
			server.Raise(errTransferBalanceOwnershipBusy)
		}
		result, err := tx.Query(
			ctx,
			`
				UPDATE transfer_balance
				SET end_time = $2
				WHERE balance_id = $1 AND end_time > $2
				RETURNING network_id
			`,
			*intent.BalanceId,
			now,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				endedNetworkIds = append(endedNetworkIds, networkId)
			}
		})
		ended = 0 < len(endedNetworkIds)
	}
	return
}

// The prefix of every purchase event of the crypto rail's codes: an invoice's
// (crypto/<intent id>), a gift order's lines (crypto/<intent id>/gift/<n>),
// and the unlinked ones (crypto/unlinked/<pointer>).
const cryptoPaymentPurchaseEventPrefix = "crypto/"

// CryptoPaymentPurchaseEventId is the balance-code purchase event of an
// invoice's code: one code per invoice.
func CryptoPaymentPurchaseEventId(intentId server.Id) string {
	return cryptoPaymentPurchaseEventPrefix + intentId.String()
}

// ----- the unlink (decision 9; once final with the code shown, decision 31) -----

// CryptoPaymentUnlinkResult is what one unlink pass did.
type CryptoPaymentUnlinkResult struct {
	Unlinked int
}

// What the unlink of one invoice reads, under the invoice's row lock.
type cryptoUnlinkRow struct {
	intentId        server.Id
	asset           string
	item            string
	delivery        string
	networkId       *server.Id
	solanaReference *string
	balanceId       *server.Id
	balanceCodeId   *server.Id
	creditedAt      *time.Time
	refundSecret    []byte
}

const cryptoUnlinkRowColumns = `
	intent_id,
	asset,
	item,
	delivery,
	network_id,
	solana_reference,
	balance_id,
	balance_code_id,
	credited_at,
	refund_secret
`

func scanCryptoUnlinkRow(result pgx.Rows) *cryptoUnlinkRow {
	row := &cryptoUnlinkRow{}
	server.Raise(result.Scan(
		&row.intentId,
		&row.asset,
		&row.item,
		&row.delivery,
		&row.networkId,
		&row.solanaReference,
		&row.balanceId,
		&row.balanceCodeId,
		&row.creditedAt,
		&row.refundSecret,
	))
	return row
}

// CryptoChainFinality is when a payment on one chain can no longer leave it:
// the chain's own finality rule, the depth the rail counts it at, and about
// how long that takes.
type CryptoChainFinality struct {
	// the confirmations, as the scanner counts them, at which a receipt is
	// final (crypto_pay.yml's final_confirmations defaults to this)
	Confirmations int64
	// about how long the depth takes after the payment's block; for USDC on
	// Solana, whose credits the rail counts no depth of, the time after its
	// credit at which it is final
	About time.Duration
	// the rule, and where it is from
	Rule string
}

// CryptoPaymentFinality is, per chain, when a credited payment is final
// (owner decision 31, 2026-12-11: credit as fast as now, keep the link until
// the chain is final, then unlink). Until then a payment that leaves the
// chain still loses what it bought, as it did before refund codes: the
// reconcile follows the link to end it. Once final, a payment whose client
// showed the refund code is unlinked (UnlinkFinalCryptoPaymentIntents,
// UnlinkCryptoPaymentIntents, UnlinkSolanaPaymentIntents).
var CryptoPaymentFinality = map[string]CryptoChainFinality{
	CryptoAssetXmr: {
		Confirmations: 10,
		About:         20 * time.Minute,
		Rule:          "Monero: an output is spendable 10 blocks deep (CRYPTONOTE_DEFAULT_TX_SPENDABLE_AGE, monero src/cryptonote_config.h), 2-minute blocks",
	},
	CryptoAssetZec: {
		Confirmations: 24,
		About:         30 * time.Minute,
		Rule:          "Zcash: proof of work with no finality gadget; the rail's final depth, 24 blocks of 75 s (72 of 25 s from NU7, final_confirmations_after_nu7; mmm/ZCASH-CONTRACT.md)",
	},
	CryptoAssetBtc: {
		Confirmations: 6,
		About:         time.Hour,
		Rule:          "Bitcoin: 6 blocks, the depth of the whitepaper's attacker analysis (Nakamoto 2008, section 11); its deposits are held at Coinbase",
	},
	CryptoAssetEth: {
		Confirmations: 1,
		About:         13 * time.Minute,
		Rule:          "Ethereum: the finalized checkpoint, two epochs of 32 12-second slots (Casper FFG; the JSON-RPC finalized block tag), which the scanner reads, so a credit is final",
	},
	CryptoAssetSol: {
		Confirmations: 1,
		About:         13 * time.Second,
		Rule:          "Solana: the finalized commitment, a block a supermajority rooted with 31 blocks on top, about 32 slots of 400 ms, which the scanner reads, so a credit is final",
	},
	CryptoAssetTao: {
		Confirmations: 1,
		About:         time.Minute,
		Rule:          "Bittensor: GRANDPA finality of its Substrate chain (the finalized head), which the scanner reads, so a credit is final",
	},
	CryptoAssetUsdcSolana: {
		Confirmations: 1,
		About:         time.Minute,
		Rule:          "USDC on Solana: Helius delivers a transfer at the confirmed commitment, finalized about 13 s (32 slots) later; final one minute after its credit",
	},
}

// The time after its credit at which a USDC payment, a USDC invoice's or one
// of the old Solana Pay endpoints', is final.
func cryptoSolanaFinalBefore(now time.Time) time.Time {
	return now.Add(-CryptoPaymentFinality[CryptoAssetUsdcSolana].About)
}

// cryptoIntentFinalSql is whether the credited invoice of alias is final: a
// USDC invoice, which has no receipts, once its credit is older than
// finalBefore (a parameter placeholder); any other once each of its credited
// receipts is final, stamped by the scanner or the reconcile at its coin's
// depth (CryptoPaymentFinality).
func cryptoIntentFinalSql(alias string, finalBefore string) string {
	return `(CASE WHEN ` + alias + `.asset = '` + CryptoAssetUsdcSolana + `'
		THEN ` + alias + `.credited_at < ` + finalBefore + `
		ELSE EXISTS (
			SELECT 1 FROM crypto_payment_receipt final_receipt
			WHERE final_receipt.intent_id = ` + alias + `.intent_id
			  AND final_receipt.state = '` + CryptoReceiptStateCredited + `'
		) AND NOT EXISTS (
			SELECT 1 FROM crypto_payment_receipt open_receipt
			WHERE open_receipt.intent_id = ` + alias + `.intent_id
			  AND open_receipt.state = '` + CryptoReceiptStateCredited + `'
			  AND open_receipt.final_at IS NULL
		)
	END)`
}

// UnlinkFinalCryptoPaymentIntents unlinks, in one transaction, a coin's
// credited invoices still linked whose clients showed their refund codes
// (they keep their refund secrets) and that are final
// (cryptoIntentFinalSql): the credit keeps the link until then (owner
// decision 31, 2026-12-11). The scanner runs it once it has marked its
// receipts final, so an invoice is unlinked in the scan its payment reaches
// its depth; the unlink job (UnlinkCryptoPaymentIntents) takes any it missed,
// and USDC's. The steps are unlinkCryptoPaymentIntentInTx's. At most limit
// invoices, oldest credit first.
func UnlinkFinalCryptoPaymentIntents(ctx context.Context, asset string, limit int, now time.Time) (unlinked int) {
	var afterCommit []func()
	server.Tx(ctx, func(tx server.PgTx) {
		afterCommit = nil
		unlinked = 0
		rows := []*cryptoUnlinkRow{}
		result, err := tx.Query(
			ctx,
			`
				SELECT `+cryptoUnlinkRowColumns+`
				FROM crypto_payment_intent intent
				WHERE intent.asset = $1
				  AND intent.credited_at IS NOT NULL
				  AND intent.unlinked_at IS NULL
				  AND intent.refund_secret IS NOT NULL
				  AND `+cryptoIntentFinalSql("intent", "$2")+`
				ORDER BY intent.credited_at
				LIMIT $3
				FOR UPDATE OF intent SKIP LOCKED
			`,
			asset,
			cryptoSolanaFinalBefore(now),
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				rows = append(rows, scanCryptoUnlinkRow(result))
			}
		})
		for _, row := range rows {
			if finish := unlinkCryptoPaymentIntentInTx(tx, ctx, row, now); finish != nil {
				afterCommit = append(afterCommit, finish)
			}
			unlinked += 1
		}
	}, server.TxReadCommitted)
	for _, finish := range afterCommit {
		finish()
	}
	return
}

// UnlinkCryptoPaymentIntents is the unlink job's pass over the invoices
// (decision 9, mmm/ZCASH-CONTRACT.md §3.13.6), one transaction a batch:
//   - every credited invoice still linked that has a refund secret (its
//     client showed the refund code) and is final (cryptoIntentFinalSql;
//     owner decision 31): one the scanner's pass missed
//     (UnlinkFinalCryptoPaymentIntents), and USDC's, final a minute after its
//     credit;
//   - every credited invoice still linked that has none, credited before
//     cutoff (unlink_after, 30 days, before now): its client did not show a
//     refund code (shows_refund_code), or it was made before refund codes,
//     and it stays linked for those 30 days, as before them;
//   - every invoice never credited that was made before cutoff, except a gift
//     order's invoice that has received a payment it was not credited for
//     yet, which stays linked until that payment is resolved
//     (cryptoGiftInvoiceHeldSql). An open invoice keeps its network, so a
//     payment that arrives late still credits the account it was for;
//   - every unlinked invoice of a data code whose code is redeemed, or that
//     was credited before cutoff, forgets its code: the unlink keeps an
//     unredeemed code's link, so its buyer reads the code with the status
//     token (the redemption itself drops an unlinked invoice's,
//     ForgetRedeemedCryptoBalanceCodeInTx; this covers a redemption by an
//     older api during its deploy).
//
// Each invoice's steps are unlinkCryptoPaymentIntentInTx's. One batch per
// call, oldest first; the caller repeats while a batch comes back full.
func UnlinkCryptoPaymentIntents(ctx context.Context, cutoff time.Time, limit int, now time.Time) (unlinked int) {
	var afterCommit []func()
	server.Tx(ctx, func(tx server.PgTx) {
		afterCommit = nil
		unlinked = 0
		rows := []*cryptoUnlinkRow{}
		result, err := tx.Query(
			ctx,
			`
				SELECT `+cryptoUnlinkRowColumns+`
				FROM crypto_payment_intent
				WHERE intent_id IN (
					(
						SELECT intent_id FROM crypto_payment_intent intent
						WHERE credited_at IS NOT NULL AND unlinked_at IS NULL
						  AND (
							(refund_secret IS NOT NULL AND `+cryptoIntentFinalSql("intent", "$3")+`)
							OR (refund_secret IS NULL AND credited_at < $1)
						  )
						ORDER BY credited_at
						LIMIT $2
					)
					UNION ALL
					(
						SELECT intent_id FROM crypto_payment_intent intent
						WHERE credited_at IS NULL AND unlinked_at IS NULL AND create_time < $1
						  AND NOT `+cryptoGiftInvoiceHeldSql("intent")+`
						ORDER BY create_time
						LIMIT $2
					)
				)
				  AND unlinked_at IS NULL
				LIMIT $2
				FOR UPDATE SKIP LOCKED
			`,
			cutoff,
			limit,
			cryptoSolanaFinalBefore(now),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				rows = append(rows, scanCryptoUnlinkRow(result))
			}
		})
		for _, row := range rows {
			if finish := unlinkCryptoPaymentIntentInTx(tx, ctx, row, now); finish != nil {
				afterCommit = append(afterCommit, finish)
			}
			unlinked += 1
		}
		// the data codes whose buyers no longer need to read them
		forgetCryptoBalanceCodesInTx(tx, ctx, cutoff, limit)
		// and every crypto store's event older than the cutoff, whatever it
		// names
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE payment_reconciliation_event
				SET network_id = NULL
				WHERE store = ANY($2) AND network_id IS NOT NULL AND event_time < $1
			`,
			cutoff,
			cryptoPaymentUnlinkAllStores,
		))
	}, server.TxReadCommitted)
	for _, finish := range afterCommit {
		finish()
	}
	return
}

// unlinkCryptoPaymentIntentInTx drops the link between one invoice and the
// network, the gift order and the email it was for, in the caller's
// transaction, which holds the invoice's row lock:
//   - the renewal's transaction id becomes the invoice's unlink pointer
//     (CryptoUnlinkKeys.RenewalTransactionId), and a refund's markers of its
//     window follow it;
//   - a data pack's balance takes the invoice's unlink pointer as its
//     purchase token (CryptoUnlinkKeys.BalancePurchaseToken), and the note
//     that the pack is on its network, owed in the credit's transaction,
//     takes a key that names the balance, not the invoice;
//   - a USDC invoice's Solana intent loses its network, and its times are
//     truncated to the day;
//   - a code's purchase event id stops naming the invoice and becomes its
//     unlink pointer (CryptoUnlinkKeys.CodePurchaseEventId), its purchase
//     record and email are cleared, its made time becomes its day (its redeem
//     window stays), and the email that carries it takes a key that names the
//     code, not the invoice;
//   - a gift order the invoice paid forgets it: its codes' purchase events
//     (crypto/<id>/gift/<n>) move to a base of the invoice's unlink pointer,
//     the order's own, and lose their purchase record and email, and the
//     order loses the invoice's id, its exact times (its day stays) and its
//     referrer (its codes keep theirs) (unlinkCryptoGiftOrderInTx). The order
//     keeps its codes, so its cards still deliver and its codes still redeem.
//     A credited order keeps its buyer's address, which its cards are still
//     owed to: the delivery forgets it after the last friend's email, and the
//     gift retention covers one it missed. An order never paid also forgets
//     its buyer's address once no friend's email needs it, as before;
//   - the reconciliation events about it (by the invoice id, one of its
//     receipts' transactions, or a USDC invoice's reference and signature)
//     lose their network, and their times become their day;
//   - the invoice forgets its network, email and grant handles (but the code
//     of a data code not yet redeemed, which its buyer reads with the status
//     token), and the evidence of its price tier (the network's countries; its
//     tier stays), and its times are truncated to the day, as are its
//     receipts' and its pool address's; its quote history is deleted (the
//     invoice keeps the final quote, whose rate answers lose the times they
//     were fetched at); a receipt time written after this is a day too
//     (cryptoReceiptUnlinkedSql);
//   - a credited invoice's refund secret is replaced by its refund hash
//     (CryptoRefundHash): the unlink pointers are derived from the secret, so
//     from now on only the buyer's refund code finds what the invoice bought.
//     An invoice whose client did not show its refund code
//     (shows_refund_code), or made before refund codes, has none: it is
//     unlinked 30 days after its credit, and its pointers are keyed by its id
//     (CryptoInvoiceUnlinkKeys), so an operator still refunds it.
//
// The amounts, the coin, the transaction ids, the addresses and the days stay
// for accounting and for the scanner, which still knows every address an
// invoice was given. Someone with database access could still correlate an
// amount and a day with a subscription record; the launch notes say so.
func unlinkCryptoPaymentIntentInTx(tx server.PgTx, ctx context.Context, row *cryptoUnlinkRow, now time.Time) (finish func()) {
	credited := row.creditedAt != nil
	keys := CryptoInvoiceUnlinkKeys(row.intentId, row.refundSecret)
	if row.item == cryptoItemComputeCredits && server.SidecarMgC1Linked() {
		finish = unlinkCryptoComputeLotInTx(tx, ctx, row.intentId, keys, now)
	}
	if row.networkId != nil {
		market, transactionId := cryptoPaymentRenewalHandle(row.asset, row.intentId, row.solanaReference)
		// the renewal keeps no link to the invoice but its pointer, and a SOL
		// year keeps its coin: it shares USDC's market (CryptoRenewalAsset)
		unlinkedTransactionId := keys.RenewalTransactionId(row.asset)
		if market != "" && transactionId != "" {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE subscription_renewal
					SET transaction_id = $4
					WHERE network_id = $1 AND market = $2 AND transaction_id = $3
				`,
				*row.networkId,
				market,
				transactionId,
				unlinkedTransactionId,
			))
			carryRefundedRenewalMarkersInTx(tx, ctx, market, []string{transactionId}, unlinkedTransactionId)
		}
	}
	if row.balanceId != nil {
		// a data pack's balance (a plan's is its Pro marker, found by its
		// renewal's window): its pointer, for a refund
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE transfer_balance
				SET purchase_token = $2
				WHERE balance_id = $1
				  AND NOT pro
				  AND COALESCE(purchase_token, '') = ''
			`,
			*row.balanceId,
			keys.BalancePurchaseToken(),
		))
		// the note that the data is on the network, owed by a credit of a
		// build before refund codes, named the invoice in its key
		rekeyAccountMessageInTx(
			tx,
			ctx,
			SubscriptionDataAppliedTemplateName,
			"crypto_data_pack/"+row.intentId.String(),
			CryptoDataAppliedNoteKey(*row.balanceId),
		)
	}
	signature := ""
	if row.solanaReference != nil {
		result, err := tx.Query(
			ctx,
			`
				UPDATE solana_payment_intent
				SET network_id = NULL,
					created_at = date_trunc('day', created_at),
					expires_at = date_trunc('day', expires_at)
				WHERE payment_reference = $1
				RETURNING COALESCE(tx_signature, '')
			`,
			*row.solanaReference,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&signature))
			}
		})
		// the USDC payments recorded about its reference (an underpayment of
		// its quote, a memo-less payment whose note names it) lose their
		// network too, as an old endpoint's do (unlinkSolanaPaymentIntentInTx)
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE solana_unfulfilled_payment
				SET network_id = NULL,
					match_note = regexp_replace(match_note, $2, $3, 'gi')
				WHERE (network_id IS NOT NULL OR match_note ~* $2)
				  AND (
					payment_reference = $1
					OR strpos(match_note, 'intent ' || $1 || ' (network ') > 0
				  )
			`,
			*row.solanaReference,
			solanaMatchNoteNetworkPattern,
			solanaMatchNoteNetworkUnlinked,
		))
	}
	if row.balanceCodeId != nil {
		// the email that carries the code, owed by a credit of a build before
		// refund codes, named the invoice in its key
		rekeyAccountMessageInTx(
			tx,
			ctx,
			SubscriptionTransferBalanceCodeTemplateName,
			fmt.Sprintf("crypto_code/%s/%s", row.intentId, *row.balanceCodeId),
			CryptoCodeEmailKey(*row.balanceCodeId),
		)
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE transfer_balance_code
			SET purchase_event_id = $2, purchase_record = '', purchase_email = '',
				create_time = date_trunc('day', create_time)
			WHERE purchase_event_id = $1
		`,
		CryptoPaymentPurchaseEventId(row.intentId),
		keys.CodePurchaseEventId(),
	))
	// an order paid by an invoice whose refund code was shown is unlinked at
	// its credit, when its cards are owed to its buyer's address; any other
	// paid order is unlinked 30 days after its credit, its cards long sent,
	// and forgets the address as before refund codes
	unlinkCryptoGiftOrderInTx(tx, ctx, row.intentId, keys, credited && row.refundSecret != nil)
	// the events name the invoice, one of its receipts' transactions, or a
	// USDC invoice's reference and signature (a USDC invoice has no receipts)
	evidence := []string{row.intentId.String()}
	if row.solanaReference != nil {
		evidence = append(evidence, *row.solanaReference)
	}
	if signature != "" {
		evidence = append(evidence, signature)
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE payment_reconciliation_event
			SET network_id = NULL,
				event_time = date_trunc('day', event_time)
			WHERE store = ANY($3)
			  AND (network_id IS NOT NULL OR event_time <> date_trunc('day', event_time))
			  AND (
				evidence = ANY($1)
				OR evidence IN (SELECT tx_id FROM crypto_payment_receipt WHERE intent_id = $2)
			  )
		`,
		evidence,
		row.intentId,
		CryptoPaymentReconcileStores,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE crypto_payment_receipt
			SET first_seen_at = date_trunc('day', first_seen_at),
				confirmed_at = date_trunc('day', confirmed_at),
				final_at = date_trunc('day', final_at),
				update_time = date_trunc('day', update_time)
			WHERE intent_id = $1
		`,
		row.intentId,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE crypto_payment_address
			SET allocated_at = date_trunc('day', allocated_at)
			WHERE intent_id = $1
		`,
		row.intentId,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`DELETE FROM crypto_payment_quote WHERE intent_id = $1`,
		row.intentId,
	))
	// a data code bought without a network keeps its code while it is not
	// redeemed: no account holds it yet, and its buyer reads it with the
	// status token. A gift order's first code is not its buyer's to read
	keepCode := credited &&
		row.delivery == CryptoDeliveryCode &&
		row.item != cryptoGiftItem &&
		row.balanceCodeId != nil &&
		!cryptoBalanceCodeRedeemedInTx(tx, ctx, *row.balanceCodeId)
	var refundHash []byte
	if credited {
		refundHash = CryptoRefundHash(row.refundSecret)
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE crypto_payment_intent
			SET network_id = NULL,
				email = NULL,
				balance_id = NULL,
				balance_code_id = CASE WHEN $3 THEN balance_code_id END,
				price_tier_evidence = NULL,
				quoted_at = date_trunc('day', quoted_at),
				expires_at = date_trunc('day', expires_at),
				create_time = date_trunc('day', create_time),
				credited_at = date_trunc('day', credited_at),
				voided_at = date_trunc('day', voided_at),
				refunded_at = date_trunc('day', refunded_at),
				rate_sources = CASE
					WHEN jsonb_typeof(rate_sources -> 'answers') = 'array' THEN jsonb_set(
						rate_sources,
						'{answers}',
						COALESCE((
							SELECT jsonb_agg(answer - 'fetched_at' - 'source_time')
							FROM jsonb_array_elements(rate_sources -> 'answers') answer
						), '[]'::jsonb)
					)
					ELSE rate_sources
				END,
				unlinked_at = date_trunc('day', $2::timestamp),
				refund_hash = COALESCE($4, refund_hash),
				refund_secret = CASE WHEN $5 THEN NULL ELSE refund_secret END
			WHERE intent_id = $1
		`,
		row.intentId,
		now,
		keepCode,
		refundHash,
		credited,
	))
	return
}

// The crypto invoice item of a gift order (controller giftCryptoItem).
const cryptoGiftItem = "gift_pro_year"

// Whether a balance code was redeemed, in the caller's transaction.
func cryptoBalanceCodeRedeemedInTx(tx server.PgTx, ctx context.Context, balanceCodeId server.Id) (redeemed bool) {
	result, err := tx.Query(
		ctx,
		`SELECT redeem_balance_id IS NOT NULL FROM transfer_balance_code WHERE balance_code_id = $1`,
		balanceCodeId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&redeemed))
		}
	})
	return
}

// forgetCryptoBalanceCodesInTx drops the code of every unlinked invoice whose
// code no longer needs its buyer: redeemed (its network holds it now), or
// credited before cutoff, the 30 days its buyer may read it with the status
// token. At most limit invoices.
func forgetCryptoBalanceCodesInTx(tx server.PgTx, ctx context.Context, cutoff time.Time, limit int) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE crypto_payment_intent
			SET balance_code_id = NULL
			WHERE intent_id IN (
				SELECT intent.intent_id
				FROM crypto_payment_intent intent
				LEFT JOIN transfer_balance_code code ON code.balance_code_id = intent.balance_code_id
				WHERE intent.balance_code_id IS NOT NULL
				  AND intent.unlinked_at IS NOT NULL
				  AND (
					code.balance_code_id IS NULL
					OR code.redeem_balance_id IS NOT NULL
					OR intent.credited_at < $1
				  )
				LIMIT $2
				FOR UPDATE OF intent SKIP LOCKED
			)
		`,
		cutoff,
		limit,
	))
}

// ForgetRedeemedCryptoBalanceCodeInTx drops an unlinked crypto invoice's link
// to its data code in the transaction that redeems the code
// (RedeemBalanceCodeInTx): the code now names the network that redeemed it,
// and the invoice must not lead to it. An invoice still linked, one whose
// client did not show its refund code, keeps the code until its 30-day
// unlink, as before refund codes (UnlinkCryptoPaymentIntents). A code no
// invoice names changes nothing; the lookup is one probe of the invoices'
// code index.
func ForgetRedeemedCryptoBalanceCodeInTx(tx server.PgTx, ctx context.Context, balanceCodeId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE crypto_payment_intent
			SET balance_code_id = NULL
			WHERE balance_code_id = $1 AND unlinked_at IS NOT NULL
		`,
		balanceCodeId,
	))
}

// The outbox key of the note that a data pack is on its network: the
// balance's, which the network holds, never the payment's.
func CryptoDataAppliedNoteKey(balanceId server.Id) string {
	return "crypto_data_pack/balance/" + balanceId.String()
}

// The outbox key of the email that carries a data code bought with a coin:
// the code's, never the invoice's. One email per code: a code granted again
// is a new code, and a new email.
func CryptoCodeEmailKey(balanceCodeId server.Id) string {
	return "crypto_code/" + balanceCodeId.String()
}

// The template names of the account messages a crypto credit owes, as the
// controller registers them (SubscriptionDataAppliedTemplate,
// SubscriptionTransferBalanceCodeTemplate).
const (
	SubscriptionDataAppliedTemplateName         = "subscription_data_applied"
	SubscriptionTransferBalanceCodeTemplateName = "subscription_transfer_balance_code"
)

// rekeyAccountMessageInTx moves an outbox message from the key a writer gave
// it to another, in the caller's transaction; when a message has the new key
// already, the old one goes, the same message owed twice. Nothing when no
// message has the old key.
func rekeyAccountMessageInTx(tx server.PgTx, ctx context.Context, templateName string, fromKey string, toKey string) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE account_message_outbox
			SET message_key = $2
			WHERE message_key = $1
			  AND NOT EXISTS (SELECT 1 FROM account_message_outbox other WHERE other.message_key = $2)
		`,
		AccountMessageKey(templateName, fromKey),
		AccountMessageKey(templateName, toKey),
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`DELETE FROM account_message_outbox WHERE message_key = $1`,
		AccountMessageKey(templateName, fromKey),
	))
}

// cryptoGiftInvoiceHeldSql is whether the never-credited invoice of alias is
// held from the retention unlink (owner, 2026-11-16: only unpaid gift invoices
// unlink): a gift order's invoice (one a gift_order names) that is neither
// voided nor refunded, and has received a payment the rail can still credit or
// an operator holds:
//   - a receipt in the mempool or a block and not credited yet (seen,
//     confirmed), or one held for review for any reason (review): underpaid,
//     late_underpaid, credit_failed, a sanctions or screening hold, a TAO
//     transfer shape, a credited payment that left the chain (orphaned, its
//     credit taken back), and the rest;
//   - for USDC, a recorded unfulfilled Solana payment that names the
//     invoice's Solana Pay reference: an underpayment of it, or a payment sent
//     without the reference whose match note names it. A code invoice's, so a
//     gift invoice's, is never matched by its amount alone: an operator
//     credits it with `bringyourctl crypto credit-usdc`, which needs the
//     Solana Pay intent that the sweep deletes once the invoice is unlinked.
//     A payment the owner returned (`bringyourctl crypto return`, the
//     returned reason) holds nothing, as a returned receipt does not.
//
// Unlinked, the invoice would forget its order (unlinkCryptoGiftOrderInTx)
// and nothing could credit the payment or deliver the order's cards: the scan
// holds a late credit as unlinked, and `bringyourctl crypto credit` finds no
// order. Held, the scan or an operator still credits it, and the order's codes
// are made and its cards delivered. Every payment that holds an invoice is on
// a payment alert until it is resolved (monitor/SIGNALS.md §2.22: the crypto
// hold classes, payment-received-uncredited, payment-received-held,
// payment-solana-unfulfilled), so no invoice is held unseen.
//
// The hold ends with the payment's resolution, and the unlink then takes the
// invoice at its first run past its due time:
//   - credited: once final when its refund code was shown
//     (UnlinkFinalCryptoPaymentIntents), else unlink_after past the credit,
//     as before refund codes;
//   - voided (`bringyourctl crypto void`: the payment is given up): by the
//     never-credited rule, unlink_after past the invoice's creation, which an
//     invoice the hold kept is already past, so at the next run;
//   - no payment left that holds it (each receipt orphaned, ignored or
//     returned, each USDC record resolved or returned: `bringyourctl crypto
//     return` records coins the owner sent back): at the next run too.
//
// A refunded invoice stays credited (UncreditCryptoPaymentIntentInTx): it
// is unlinked as a credited one is.
//
// A receipt never counted (ignored: time-locked, or a transparent Zcash
// output) or one that left the chain before any credit (orphaned) does not
// hold an invoice: neither the scan nor `bringyourctl crypto credit` credits
// one, and no alert names it. One that comes back on the chain is seen again
// and holds the invoice from then on. A payment first recorded while an unlink
// batch is running is not seen by that batch: at its invoice's due time to the
// second, it is held as unlinked, as every payment after the unlink is.
func cryptoGiftInvoiceHeldSql(alias string) string {
	return `(
		` + alias + `.voided_at IS NULL AND
		` + alias + `.refunded_at IS NULL AND
		EXISTS (
			SELECT 1 FROM gift_order held_order
			WHERE held_order.crypto_intent_id = ` + alias + `.intent_id
		) AND
		(
			EXISTS (
				SELECT 1 FROM crypto_payment_receipt held_receipt
				WHERE held_receipt.intent_id = ` + alias + `.intent_id
				  AND held_receipt.state IN ('` + CryptoReceiptStateSeen + `', '` + CryptoReceiptStateConfirmed + `', '` + CryptoReceiptStateReview + `')
			) OR
			(
				` + alias + `.solana_reference IS NOT NULL AND
				` + alias + `.solana_reference <> '' AND
				EXISTS (
					SELECT 1 FROM solana_unfulfilled_payment held_unfulfilled
					WHERE held_unfulfilled.reason <> '` + SolanaUnfulfilledReasonReturned + `'
					  AND (
						held_unfulfilled.payment_reference = ` + alias + `.solana_reference
						OR strpos(held_unfulfilled.match_note, ` + alias + `.solana_reference) > 0
					  )
				)
			)
		)
	)`
}

// unlinkCryptoGiftOrderInTx is the unlink of the gift order an invoice paid
// for, or was made for (unlinkCryptoPaymentIntentInTx), in its transaction:
// the order forgets the invoice's id, and its codes' purchase events,
// "crypto/<intent id>/gift/<n>", become "<base>/gift/<n>" under a base of the
// invoice's unlink pointer, "crypto/unlinked/<pointer>"
// (CryptoUnlinkKeys.GiftPurchaseEventBase), which the order takes as its own
// purchase event base, so it still finds its codes (GetGiftOrderCodes); like
// an invoice's data code, they lose their purchase record and email. The
// codes are matched by their exact purchase event ids, the unique key.
// Nothing for an invoice no gift order names. keepBuyerEmail: the order keeps
// its buyer's address, its cards owed to it from the credit on (an invoice
// unlinked once final with its refund code shown); else it is blanked unless
// a friend's email is still owed. A Gamma intent's order is unlinked the same
// way, to a random base (unlinkGiftOrderPaymentInTx, UnlinkGammaGiftOrders).
func unlinkCryptoGiftOrderInTx(tx server.PgTx, ctx context.Context, intentId server.Id, keys *CryptoUnlinkKeys, keepBuyerEmail bool) {
	unlinkGiftOrderPaymentInTx(tx, ctx, giftOrderCryptoLink, intentId, keys.GiftPurchaseEventBase(), !keepBuyerEmail)
}

// CryptoUnlinkedSolTransactionPrefix starts the transaction id the 30-day
// unlink gives a SOL year's renewal: the invoice's unlink pointer, which
// nothing but the server ties to the invoice, with the coin kept (USDC's
// renewals share the solana market).
const CryptoUnlinkedSolTransactionPrefix = "sol/"

// The coin of each one-time crypto market but solana, which USDC and native
// SOL share.
var cryptoRenewalMarketAssets = map[string]string{
	SubscriptionMarketMonero:    CryptoAssetXmr,
	SubscriptionMarketZcash:     CryptoAssetZec,
	SubscriptionMarketBittensor: CryptoAssetTao,
	SubscriptionMarketBitcoin:   CryptoAssetBtc,
	SubscriptionMarketEthereum:  CryptoAssetEth,
}

// cryptoRenewalAssetOf is a one-time crypto renewal's coin, given whether a
// solana renewal was paid in native SOL; "" for any other market.
func cryptoRenewalAssetOf(market string, sol bool) string {
	if market == SubscriptionMarketSolana {
		if sol {
			return CryptoAssetSol
		}
		return CryptoAssetUsdcSolana
	}
	return cryptoRenewalMarketAssets[market]
}

// cryptoRenewalSolSql is whether the renewal row of alias was paid in native
// SOL: a solana renewal whose transaction id is a SOL invoice's id (while
// linked) or an unlinked SOL renewal's (CryptoUnlinkedSolTransactionPrefix).
// A USDC renewal's is a Solana Pay reference, never a uuid.
func cryptoRenewalSolSql(alias string) string {
	return `(` + alias + `.market = 'solana' AND (
		` + alias + `.transaction_id LIKE '` + CryptoUnlinkedSolTransactionPrefix + `%' OR EXISTS (
			SELECT 1 FROM crypto_payment_intent sol_intent
			WHERE sol_intent.asset = '` + CryptoAssetSol + `'
			  AND sol_intent.intent_id = (
				CASE WHEN ` + alias + `.transaction_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
				THEN ` + alias + `.transaction_id::uuid END
			  )
		)
	))`
}

// CryptoRenewalAsset is the coin a one-time crypto renewal was paid with
// (usdc_solana, sol, xmr, zec, tao, btc, eth), read from its market and
// transaction id; "" for a market that is not one-time crypto. Native SOL
// and USDC share the solana market: a SOL year's transaction id is its
// invoice's unlink pointer with the SOL prefix, which its credit writes (an
// older build's credit wrote the invoice's id, until the unlink job ran).
func CryptoRenewalAsset(ctx context.Context, market string, transactionId string) string {
	if market != SubscriptionMarketSolana {
		return cryptoRenewalMarketAssets[market]
	}
	if strings.HasPrefix(transactionId, CryptoUnlinkedSolTransactionPrefix) {
		return CryptoAssetSol
	}
	if intentId, err := server.ParseId(transactionId); err == nil {
		if intent := GetCryptoPaymentIntent(ctx, intentId); intent != nil && intent.Asset == CryptoAssetSol {
			return CryptoAssetSol
		}
	}
	return CryptoAssetUsdcSolana
}

// cryptoPaymentRenewalHandle is where a plan credit's renewal is found: its
// market and transaction id (the invoice id for every coin but USDC, the
// Solana reference for USDC so the Solana reconcile leg still finds it).
// Native SOL credits under the solana market too, by its invoice id: the
// Solana reconcile leg verifies only the renewals a Solana Pay intent names.
func cryptoPaymentRenewalHandle(asset string, intentId server.Id, solanaReference *string) (SubscriptionMarket, string) {
	switch asset {
	case CryptoAssetXmr:
		return SubscriptionMarketMonero, intentId.String()
	case CryptoAssetZec:
		return SubscriptionMarketZcash, intentId.String()
	case CryptoAssetTao:
		return SubscriptionMarketBittensor, intentId.String()
	case CryptoAssetBtc:
		return SubscriptionMarketBitcoin, intentId.String()
	case CryptoAssetEth:
		return SubscriptionMarketEthereum, intentId.String()
	case CryptoAssetSol:
		return SubscriptionMarketSolana, intentId.String()
	case CryptoAssetUsdcSolana:
		if solanaReference != nil {
			return SubscriptionMarketSolana, *solanaReference
		}
	}
	return "", ""
}

// CryptoPaymentReconcileStores are the reconcile stores of the crypto
// invoice rail's own legs, whose events an invoice's unlink detaches from
// their network: the one-time crypto markets (and solana, where the native
// SOL legs and the operator refunds of every Solana invoice record).
var CryptoPaymentReconcileStores = []string{
	SubscriptionMarketMonero,
	SubscriptionMarketZcash,
	SubscriptionMarketBittensor,
	SubscriptionMarketBitcoin,
	SubscriptionMarketEthereum,
	SubscriptionMarketSolana,
}

// The stores whose every event older than the cutoff loses its network at
// the unlink, whatever it names: the rail's own markets. Not solana, whose
// Solana Pay events of the old endpoints have rules of their own.
var cryptoPaymentUnlinkAllStores = []string{
	SubscriptionMarketMonero,
	SubscriptionMarketZcash,
	SubscriptionMarketBittensor,
	SubscriptionMarketBitcoin,
	SubscriptionMarketEthereum,
}

// CryptoPaymentRenewalHandle exports cryptoPaymentRenewalHandle for the
// controller.
func CryptoPaymentRenewalHandle(intent *CryptoPaymentIntent) (SubscriptionMarket, string) {
	return cryptoPaymentRenewalHandle(intent.Asset, intent.IntentId, intent.SolanaReference)
}

// MarshalCryptoRateSources is the json kept with a quote.
func MarshalCryptoRateSources(sources any) string {
	if sources == nil {
		return ""
	}
	sourcesJson, err := json.Marshal(sources)
	if err != nil {
		return ""
	}
	return string(sourcesJson)
}

// GetLatestOneTimeSubscriptionRenewal is the network's supporter renewal in
// one of the given one-time markets (solana, monero, zcash) that ends last and
// has not ended at now. ok = false when there is none.
func GetLatestOneTimeSubscriptionRenewal(
	ctx context.Context,
	networkId server.Id,
	markets []string,
	now time.Time,
) (market string, asset string, endTime time.Time, ok bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT market, end_time, `+cryptoRenewalSolSql("subscription_renewal")+`
				FROM subscription_renewal
				WHERE network_id = $1
				  AND subscription_type = $2
				  AND market = ANY($3)
				  AND $4 < end_time
				ORDER BY end_time DESC
				LIMIT 1
			`,
			networkId,
			SubscriptionTypeSupporter,
			markets,
			now,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var sol bool
				server.Raise(result.Scan(&market, &endTime, &sol))
				asset = cryptoRenewalAssetOf(market, sol)
				ok = true
			}
		})
	})
	return
}
