package controller

// Paying for Pro or data with Zcash, Monero or USDC on Solana: the generic
// invoice API (mmm/ZCASH-CONTRACT.md §2, mmm/ZCASH.md §0).
//
//	GET  /pay/crypto/assets          the coins that can be paid with now, and what each sells
//	POST /pay/crypto/intent          an invoice for the signed-in caller's network
//	POST /pay/data/crypto-intent     a data pack for a named network, or a code, without signing in
//	POST /pay/crypto/status          an invoice's status, by its id and status token
//	POST /pay/crypto/requote         a fresh quote for an invoice nothing was paid to yet
//
// The server quotes and builds every payment URI; a client never names a
// price, an amount or an address. Each xmr and zec invoice gets its own receive
// address from a pool the taskworker fills, so a client request never waits on
// a wallet daemon. USDC keeps its Solana Pay intents (one merchant address, a
// reference and a unique amount): the invoice links one, and the Helius
// webhook's credit of it goes through the same credit as the other coins
// (crypto_pay_credit.go).
//
// The status token is the bearer secret of one invoice: anyone holding it may
// read the invoice's status, which is how a page or an app that is not signed
// in follows its payment. Only its SHA-256 is stored, and it travels only in
// request bodies, never in a url or a log.
//
// The refund code is the buyer's other secret of an invoice: the value they
// present to claim a refund once it is paid, which names no account
// (model/crypto_payment_refund_model.go). Only an invoice made with
// shows_refund_code, by a client that shows the code to its buyer, has one.
// The invoice hands it out with its status token, and the status repeats it
// while the invoice is open. Once the payment is credited and final the
// invoice is unlinked from the account it paid for and keeps only the refund
// code's keyed hash, so the server cannot show it again (the status stops at
// the credit): the app and the page keep it with the receipt. An invoice
// without one stays linked until the 30-day unlink, as before refund codes.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mr-tron/base58"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// ----- the api shapes (mmm/ZCASH-CONTRACT.md §2; the SDK and connect/api/bringyour.yml
// carry the same names and json fields) -----

// CryptoPaymentAsset is one coin that is on, and what it sells.
type CryptoPaymentAsset struct {
	// usdc_solana | zec | xmr | tao | btc | eth | sol
	Asset string `json:"asset"`
	// the chain the coin is paid on: solana (usdc_solana and sol), zcash,
	// monero, bittensor (tao), bitcoin, ethereum (eth, Ethereum mainnet only)
	Network string `json:"network"`
	// the decimals of the coin's atomic unit (amount_atomic = amount × 10^decimals)
	Decimals int `json:"decimals"`
	// the most decimals a quoted amount has: 8 for btc, 6 for every other coin
	QuoteDecimals int `json:"quote_decimals"`
	// whether the coin's invoices carry a payment uri: false for tao, which
	// has no payment link standard (the invoice gives the address and the
	// amount)
	PaymentLink bool `json:"payment_link"`
	// the plans the coin sells (yearly, yearly_onboarding; never monthly)
	Plans []string `json:"plans"`
	// the data items the coin sells (data_1tib, data_10tib)
	Items []string `json:"items"`
	// the confirmations a payment needs before it is credited
	ConfirmationsRequired int `json:"confirmations_required"`
	// how long a quote holds: the window to send the payment in
	QuoteTtlSeconds int `json:"quote_ttl_seconds"`
	// how long past the quote's expiry a payment sent within it may confirm
	// and still be credited at the quoted price: 10800 (3 hours) for btc,
	// whose payments are seen only once mined; left out (0) for every other
	// coin, whose quote ends at its expiry
	ConfirmationGraceSeconds int `json:"confirmation_grace_seconds,omitempty"`
	// whether the coin can be paid with now: true for every coin of assets
	// (and of the balance's crypto_assets), false for one of
	// unavailable_assets
	Available bool `json:"available"`
	// why a coin that is on cannot be paid with now: scanner_lagging (its
	// wallet scanner has not caught up with the network, or has stopped) or
	// network_height_unknown (the network's height or the wallet's is not
	// known, so the lag cannot be judged). Left out when the coin is available.
	UnavailableReason string `json:"unavailable_reason,omitempty"`
}

// CryptoPaymentAssetsResult is GET /pay/crypto/assets.
type CryptoPaymentAssetsResult struct {
	// the coins that can be paid with now, the only ones a client offers. The
	// order means nothing (every UI orders the methods Card, USDC, Zcash,
	// Monero)
	Assets []*CryptoPaymentAsset `json:"assets"`
	// the coins that are on but whose quotes are refused for now, each with
	// its unavailable_reason, for a page that shows them as temporarily
	// unavailable. Never offered: an older client reads only assets. [] when
	// none
	UnavailableAssets []*CryptoPaymentAsset `json:"unavailable_assets"`
}

// CryptoTerm is the network's latest one-time crypto credit whose grace has not
// ended (SubscriptionBalanceResult.CryptoTerm).
type CryptoTerm struct {
	// solana | monero | zcash | bittensor | bitcoin | ethereum
	Market string `json:"market"`
	// the coin the term was paid with: usdc_solana | sol | xmr | zec | tao |
	// btc | eth. USDC and native SOL share the solana market; this tells
	// them apart for the whole term, though its payment is unlinked from the
	// renewal once final
	Asset string `json:"asset"`
	// when the paid term ends and the grace begins; apps show the renewal
	// notice from here until GraceEndTime, never before
	TermEndTime  time.Time `json:"term_end_time"`
	GraceEndTime time.Time `json:"grace_end_time"`
}

// CreateCryptoPaymentIntentArgs is POST /pay/crypto/intent: exactly one of
// plan and item_id.
type CreateCryptoPaymentIntentArgs struct {
	Asset  string `json:"asset"`
	Plan   string `json:"plan,omitempty"`
	ItemId string `json:"item_id,omitempty"`
	// with item_id compute_credits alone: the number of $5 steps of compute
	// credits, 1 to 20, so $5 to $100 an invoice (crypto_pay_compute.go)
	Quantity int64 `json:"quantity,omitempty"`
	// a store's storefront country. No store sells this, so the price tier is
	// never taken from it (price_tier_signals.go); a plan's invoice keeps it
	// in its tier's evidence
	StorefrontCountry string `json:"storefront_country,omitempty"`
	// true from a client that shows the invoice's refund code to its buyer
	// (owner decision 30, 2026-12-11): only then does the invoice get a refund
	// code (refund_code), and only then is its payment unlinked from the
	// account, once final (decision 31). Absent or false, the invoice has none,
	// and its
	// payment stays linked until the 30-day unlink, as before refund codes,
	// so an operator refunds it by its id
	ShowsRefundCode bool `json:"shows_refund_code,omitempty"`
}

// CreateDataCryptoPaymentIntentArgs is POST /pay/data/crypto-intent: a data
// pack without signing in, for a named network or as a code.
type CreateDataCryptoPaymentIntentArgs struct {
	Asset  string `json:"asset"`
	ItemId string `json:"item_id"`
	// set: the data lands on this network. Empty: a balance code, shown once
	// paid and emailed when Email is given
	NetworkName string `json:"network_name,omitempty"`
	Email       string `json:"email,omitempty"`
	// not taken here: a plan is refused (invalid_request). Kept so that
	// refusal is explicit rather than a silently ignored field.
	Plan string `json:"plan,omitempty"`
	// as POST /pay/crypto/intent's: true from a client that shows the
	// invoice's refund code to its buyer
	ShowsRefundCode bool `json:"shows_refund_code,omitempty"`
}

// CryptoPaymentStatusArgs is POST /pay/crypto/status.
type CryptoPaymentStatusArgs struct {
	IntentId    string `json:"intent_id"`
	StatusToken string `json:"status_token"`
}

// CryptoPaymentRequoteArgs is POST /pay/crypto/requote: the invoice, by its
// status token.
type CryptoPaymentRequoteArgs struct {
	IntentId    string `json:"intent_id"`
	StatusToken string `json:"status_token"`
	// sent by a client that shows the refund code, as with every call that
	// starts an invoice, and changes nothing here: an invoice keeps the choice
	// it was made with (CreateCryptoPaymentIntentArgs.ShowsRefundCode)
	ShowsRefundCode bool `json:"shows_refund_code,omitempty"`
}

// CryptoPaymentError is a refusal: one of the PurchaseErrorCode* values and
// an English message to fall back to.
type CryptoPaymentError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// compute credits past a limit of the network: the largest quantity an invoice sells it now, 0 for none (absent)
	MaxQuantity int64 `json:"max_quantity,omitempty"`
}

// CryptoPaymentStatusResult is an invoice's status (§2.5).
type CryptoPaymentStatusResult struct {
	IntentId string `json:"intent_id"`
	Asset    string `json:"asset"`
	Plan     string `json:"plan"`
	ItemId   string `json:"item_id"`
	// item_id compute_credits: the invoice's number of $5 steps; else 0
	Quantity int64 `json:"quantity,omitempty"`
	// account | network | code
	Delivery string `json:"delivery"`
	// the named network (delivery network), else ""
	NetworkName string `json:"network_name"`
	// unknown | pending | seen | confirming | paid | expired | review
	Status string `json:"status"`
	// with review: underpaid | late_underpaid | extra | orphaned | voided |
	// unlinked
	ReviewReason string `json:"review_reason"`
	// exact decimal strings in coin units, and the same in atomic units
	Amount          string `json:"amount"`
	AmountAtomic    string `json:"amount_atomic"`
	Received        string `json:"received"`
	ReceivedAtomic  string `json:"received_atomic"`
	Remaining       string `json:"remaining"`
	RemainingAtomic string `json:"remaining_atomic"`
	// what was received beyond the amount ("0" when nothing was): an
	// overpayment is credited as paid, and the surplus is returned on request
	// to support, in the same coin
	Excess       string `json:"excess"`
	ExcessAtomic string `json:"excess_atomic"`
	// the chain the payment is sent on (as CryptoPaymentAsset.network)
	Network string `json:"network"`
	// the lowest among the receipts that make up the payment (0 in the mempool)
	Confirmations         int        `json:"confirmations"`
	ConfirmationsRequired int        `json:"confirmations_required"`
	ExpiresAt             *time.Time `json:"expires_at"`
	// as CryptoPaymentAsset.confirmation_grace_seconds: a payment sent before
	// expires_at is credited at the quoted price while it confirms within this
	// long after it (btc), and the invoice stays pending (or seen) until then
	ConfirmationGraceSeconds int        `json:"confirmation_grace_seconds,omitempty"`
	CreditedAt               *time.Time `json:"credited_at"`
	// delivery code, once paid: the balance code to redeem
	BalanceCode string `json:"balance_code"`
	// the invoice's refund code while it is open: what its buyer presents to
	// claim a refund once it is paid, read by the status token the invoice was
	// made with only (cryptoCreatorToken). Left out for a token handed out
	// with the invoice again, once the invoice is credited, when the server
	// forgets it, or voided, and for an invoice made without
	// shows_refund_code (or before refund codes), which has none
	RefundCode string              `json:"refund_code,omitempty"`
	Error      *CryptoPaymentError `json:"error,omitempty"`
}

// CryptoPaymentIntentResult is an invoice (§2.3), from intent, data-intent and
// requote.
type CryptoPaymentIntentResult struct {
	IntentId string `json:"intent_id"`
	// the invoice's bearer secret: keep it in memory, device storage, request
	// bodies and url fragments; never in a query string or a log
	StatusToken string `json:"status_token"`
	// the invoice's refund code ("REFUND-XXXX-..."), the value its buyer
	// presents to claim a refund once it is paid, which names no account.
	// Show it with the invoice and keep it with the receipt: the credit
	// unlinks the payment from the account and the server keeps only the
	// code's keyed hash, so it cannot show the code again. Only in the answer
	// that made the invoice (and a requote by its token): "" for an open
	// invoice handed out again (cryptoHandOutOpenIntent), for an invoice made
	// without shows_refund_code or before refund codes. Kept like the status
	// token
	RefundCode string `json:"refund_code"`
	Asset      string `json:"asset"`
	Plan       string `json:"plan"`
	ItemId     string `json:"item_id"`
	// item_id compute_credits: the invoice's number of $5 steps; else 0
	Quantity    int64  `json:"quantity,omitempty"`
	Delivery    string `json:"delivery"`
	NetworkName string `json:"network_name"`
	// when the name went to another network, for 90 days after, 0 for any other
	NameChangedMs int64   `json:"name_changed_ms,omitempty"`
	Tier          string  `json:"tier"`
	OfferApplied  bool    `json:"offer_applied"`
	PriceUsd      float64 `json:"price_usd"`
	// the item's regular price (the offer's full yearly price)
	RegularPriceUsd float64 `json:"regular_price_usd"`
	// the coin's USD rate the amount was quoted at (1 for USDC)
	RateUsd float64 `json:"rate_usd"`
	// where to pay, and exactly how much: at most 6 decimals, equal to
	// AmountAtomic
	Address      string `json:"address"`
	Amount       string `json:"amount"`
	AmountAtomic string `json:"amount_atomic"`
	// usdc_solana only: the reference, as the memo of a transfer sent by hand
	Memo string `json:"memo"`
	// the payment URI to show as a QR and open; never built by a client. ""
	// for tao, which has no payment link standard (uri_note says so)
	Uri string `json:"uri"`
	// when uri is "": why, in English ("TAO has no payment link standard: ...");
	// else ""
	UriNote string `json:"uri_note"`
	// the chain the payment must be sent on (as CryptoPaymentAsset.network)
	Network string `json:"network"`
	// what to send and on which network, in English, for a person or an agent
	// paying by hand (a coin sent on another network, or a token instead of
	// the coin, is not credited)
	NetworkWarning string     `json:"network_warning"`
	QuotedAt       *time.Time `json:"quoted_at"`
	// the end of the window to send the payment in
	ExpiresAt *time.Time `json:"expires_at"`
	// as CryptoPaymentAsset.confirmation_grace_seconds (btc 10800, left out
	// for every other coin)
	ConfirmationGraceSeconds int                        `json:"confirmation_grace_seconds,omitempty"`
	ConfirmationsRequired    int                        `json:"confirmations_required"`
	Status                   *CryptoPaymentStatusResult `json:"status,omitempty"`
	Error                    *CryptoPaymentError        `json:"error,omitempty"`
}

// The statuses of §2.5.
const (
	CryptoPaymentStatusUnknown    = "unknown"
	CryptoPaymentStatusPending    = "pending"
	CryptoPaymentStatusSeen       = "seen"
	CryptoPaymentStatusConfirming = "confirming"
	CryptoPaymentStatusPaid       = "paid"
	CryptoPaymentStatusExpired    = "expired"
	CryptoPaymentStatusReview     = "review"
)

func cryptoIntentError(code string, message string) *CryptoPaymentIntentResult {
	return &CryptoPaymentIntentResult{Error: &CryptoPaymentError{Code: code, Message: message}}
}

const cryptoAssetUnavailableMessage = "Paying with this coin is temporarily unavailable."

// One default-level report a minute per coin and cause of refused quotes: a
// rate source that is down refuses every request, and the log says so once.
var cryptoPayRefusalReports = newCryptoPayKeyedReport(time.Minute)

// ----- per-network limit of the signed-in endpoints -----

// The signed-in intent endpoints allow each network this many intents a
// minute: /pay/crypto/intent and /solana/payment-intent share the budget
// (decision 13; /solana/payment-intent had no limit before).
const cryptoPayNetworkIntentsPerMinute = 10

var cryptoPayNetworkLimiter = &payDataIpLimiter{limitPerMinute: cryptoPayNetworkIntentsPerMinute}

// allowNetworkIntent counts one intent of the network against its budget.
// The key is a hash of the network id, held in memory only.
// Code-delivery invoices (no sign-in, no network) one client address may
// start in an hour. Each draws a pool address that stays taken until its
// quote ends, so without this an anonymous caller could drain the pool.
const cryptoCodeIntentsPerAddressPerHour = 6

var cryptoCodeIntentLimiter = &cryptoWindowLimiter{limit: cryptoCodeIntentsPerAddressPerHour, window: time.Hour}

// The same budget for invoices for a named network without signing in
// (/pay/data/crypto-intent with network_name): a name is no credential, so
// each is a new invoice with an address of its own, as a code's is, and
// never the network's open invoice handed out again.
var cryptoNetworkIntentLimiter = &cryptoWindowLimiter{limit: cryptoCodeIntentsPerAddressPerHour, window: time.Hour}

// cryptoWindowLimiter counts calls per client address in a fixed window, like
// payDataIpLimiter but with a window of its own. It keeps only the hash of
// the address, in memory: no address is ever stored (mmm/ZCASH-CONTRACT.md §3.11).
type cryptoWindowLimiter struct {
	limit     int
	window    time.Duration
	stateLock sync.Mutex
	start     time.Time
	counts    map[[32]byte]int
}

func (self *cryptoWindowLimiter) allow(clientSession *session.ClientSession) (allow bool) {
	defer func() {
		if r := recover(); r != nil {
			allow = true
		}
	}()
	if clientSession == nil || clientSession.ClientAddress == "" {
		return true
	}
	clientAddressHash, _, err := clientSession.ClientAddressHashPort()
	if err != nil {
		return true
	}
	return self.allowHash(clientAddressHash, server.NowUtc())
}

func (self *cryptoWindowLimiter) allowHash(clientAddressHash [32]byte, now time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.start.IsZero() || self.window <= now.Sub(self.start) {
		self.start = now
		self.counts = map[[32]byte]int{}
	}
	self.counts[clientAddressHash] += 1
	return self.counts[clientAddressHash] <= self.limit
}

// reset starts the window afresh (tests).
func (self *cryptoWindowLimiter) reset() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.start = time.Time{}
	self.counts = nil
}

func allowNetworkIntent(networkId server.Id) bool {
	return cryptoPayNetworkLimiter.allowHash(sha256.Sum256(append([]byte("crypto-intent/"), networkId.Bytes()...)), server.NowUtc())
}

// ----- status tokens -----

const cryptoStatusTokenBytes = 32

// cryptoNewStatusToken is a fresh status token (32 random bytes, base64url
// without padding) and the hash that is stored.
func cryptoNewStatusToken() (token string, tokenHash []byte) {
	b := make([]byte, cryptoStatusTokenBytes)
	// crypto/rand.Read never fails as of go 1.24; a predictable token would
	// let anyone read an invoice, so there is deliberately no fallback
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("no entropy for a status token: %s", err))
	}
	sum := sha256.Sum256(b)
	return base64.RawURLEncoding.EncodeToString(b), sum[:]
}

// cryptoStatusTokenHash is the stored form of a presented token, or ok =
// false for a token that cannot be one.
func cryptoStatusTokenHash(token string) ([]byte, bool) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil || len(b) != cryptoStatusTokenBytes {
		return nil, false
	}
	sum := sha256.Sum256(b)
	return sum[:], true
}

// cryptoNewSolanaReference is a Solana Pay reference: 32 random bytes,
// base58, the wire form of a public key (as sdk/solana_pay.go makes them).
func cryptoNewSolanaReference() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("no entropy for a payment reference: %s", err))
	}
	return base58.Encode(b)
}

// ----- payment URIs (§3.5) -----

// cryptoItemDescription is the fixed English description a wallet shows.
func cryptoItemDescription(item string) string {
	if isDataPackItem(item) {
		// "URnetwork 1 TiB data", "URnetwork 256 GiB data" (a Gamma receipt)
		if byteCount, ok := dataPackByteCount(item); ok {
			return "URnetwork " + model.SalesDataItem(byteCount)
		}
	}
	switch item {
	case model.SolanaPlanYearly:
		return "URnetwork Pro yearly"
	case model.SolanaPlanYearlyOnboarding:
		return "URnetwork Pro yearly (welcome offer)"
	case StripeItemData1Tib:
		return "URnetwork 1 TiB data"
	case StripeItemData10Tib:
		return "URnetwork 10 TiB data"
	case giftCryptoItem:
		return "URnetwork Pro gift codes"
	case CryptoItemComputeCredits:
		return "URnetwork compute credits"
	}
	return "URnetwork"
}

// cryptoUriEscape percent-encodes a query value per RFC 3986: everything but
// the unreserved characters (A-Z a-z 0-9 - . _ ~), a space as %20. For the
// Solana Pay URI.
func cryptoUriEscape(value string) string {
	return cryptoPercentEncode(value, func(b byte) bool {
		return !('A' <= b && b <= 'Z' || 'a' <= b && b <= 'z' || '0' <= b && b <= '9' ||
			b == '-' || b == '.' || b == '_' || b == '~')
	})
}

// cryptoZip321Escape percent-encodes a ZIP-321 message or label: every
// control byte, space, " # % & / < = > ? [ \ ] ^ ` { | } and every non-ASCII
// byte, as the reference renderer does (zakura-zip321 QCHAR_ENCODE). ' + and ~
// stay literal; Go's url.QueryEscape would write a space as '+', which ZIP-321
// reads as a plus.
func cryptoZip321Escape(value string) string {
	return cryptoPercentEncode(value, func(b byte) bool {
		return b <= 0x20 || 0x7f <= b || strings.IndexByte("\"#%&/<=>?[\\]^`{|}", b) != -1
	})
}

// cryptoMoneroEscape percent-encodes a Monero URI's tx_description as
// wallet2's conver_to_url_format does: bytes up to space, from '{' up, and
// " < > % \ ^ [ ] ` + $ , @ : ; ! # &.
func cryptoMoneroEscape(value string) string {
	return cryptoPercentEncode(value, func(b byte) bool {
		return b <= 0x20 || 0x7b <= b || strings.IndexByte("\"<>%\\^[]`+$,@:;!#&", b) != -1
	})
}

// cryptoPercentEncode writes each byte escape reports as %XX (upper-case
// hex) and every other byte as it is.
func cryptoPercentEncode(value string, escape func(byte) bool) string {
	const hexDigits = "0123456789ABCDEF"
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		if escape(b) {
			out.WriteByte('%')
			out.WriteByte(hexDigits[b>>4])
			out.WriteByte(hexDigits[b&0x0f])
		} else {
			out.WriteByte(b)
		}
	}
	return out.String()
}

// cryptoUriAddressOk reports whether an address can go into a URI as it is:
// the base58 and bech32 alphabets are alphanumeric.
func cryptoUriAddressOk(address string) bool {
	if address == "" || 512 < len(address) {
		return false
	}
	for _, r := range address {
		if !('0' <= r && r <= '9' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z') {
			return false
		}
	}
	return true
}

// cryptoMoneroUri is monero:<address>?tx_amount=<amount>&tx_description=<description>.
// The amount is a plain decimal (wallet2's parser takes fewer than 12
// decimals); it is never escaped.
func cryptoMoneroUri(address string, amount string, description string) string {
	return fmt.Sprintf(
		"monero:%s?tx_amount=%s&tx_description=%s",
		address, amount, cryptoMoneroEscape(description),
	)
}

// cryptoZcashUri is the ZIP-321 request zcash:<address>?amount=<amount>&message=<description>,
// with no memo: the address alone identifies the invoice. ZIP-321 allows no
// percent-encoding in the address or the amount, and the amount has at most 8
// decimals, without a trailing point.
func cryptoZcashUri(address string, amount string, description string) string {
	return fmt.Sprintf(
		"zcash:%s?amount=%s&message=%s",
		address, amount, cryptoZip321Escape(description),
	)
}

// cryptoSolanaPayUri is the Solana Pay transfer request
// solana:<recipient>?amount=<amount>&spl-token=<mint>&reference=<reference>&label=URnetwork&message=<description>.
func cryptoSolanaPayUri(recipient string, amount string, mint string, reference string, description string) string {
	return fmt.Sprintf(
		"solana:%s?amount=%s&spl-token=%s&reference=%s&label=%s&message=%s",
		recipient,
		cryptoUriEscape(amount),
		cryptoUriEscape(mint),
		cryptoUriEscape(reference),
		cryptoUriEscape("URnetwork"),
		cryptoUriEscape(description),
	)
}

// cryptoBitcoinUri is the BIP 21 request
// bitcoin:<address>?amount=<amount>&label=URnetwork&message=<description>:
// the amount in BTC, at most 8 decimals; label and message percent-encoded
// per RFC 3986 (BIP 21 allows no '+' for a space).
func cryptoBitcoinUri(address string, amount string, description string) string {
	return fmt.Sprintf(
		"bitcoin:%s?amount=%s&label=%s&message=%s",
		address, amount, cryptoUriEscape("URnetwork"), cryptoUriEscape(description),
	)
}

// cryptoEthereumUri is the EIP-681 request ethereum:<address>@1?value=<wei>:
// native ETH on Ethereum mainnet (chain id 1), the value in wei as an
// integer. EIP-681 has no description; the invoice shows the item.
func cryptoEthereumUri(address string, amountWei int64) string {
	return fmt.Sprintf("ethereum:%s@1?value=%d", address, amountWei)
}

// cryptoSolanaNativeUri is the Solana Pay transfer request for native SOL:
// solana:<recipient>?amount=<amount>&reference=<reference>&label=URnetwork&message=<description>,
// without spl-token (Solana Pay 1.1). The recipient is the invoice's own
// address, which alone finds the payment; the reference is Solana Pay's
// usual extra, and the invoice's memo, as for USDC.
func cryptoSolanaNativeUri(recipient string, amount string, reference string, description string) string {
	return fmt.Sprintf(
		"solana:%s?amount=%s&reference=%s&label=%s&message=%s",
		recipient,
		cryptoUriEscape(amount),
		cryptoUriEscape(reference),
		cryptoUriEscape("URnetwork"),
		cryptoUriEscape(description),
	)
}

// cryptoSolReference is a native SOL invoice's Solana Pay reference: 32
// bytes derived from the invoice id, base58, so it needs no storage and is the
// same on every read.
func cryptoSolReference(intentId server.Id) string {
	sum := sha256.Sum256(append([]byte("urnetwork/sol-reference/"), intentId.Bytes()...))
	return base58.Encode(sum[:])
}

// cryptoPaymentUri is the URI for an invoice, or "" when its address cannot
// be put in one (it never is: every address comes from our own daemons or
// from Coinbase), or when the coin has no payment link standard (TAO: the
// invoice shows the address and the amount, mmm/BTCPAY.md §17.6).
func cryptoPaymentUri(intent *model.CryptoPaymentIntent) string {
	if !cryptoUriAddressOk(intent.Address) {
		return ""
	}
	amount := cryptoFormatAtomic(intent.AmountAtomic, cryptoAssetDecimals(intent.Asset))
	description := cryptoItemDescription(intent.Item)
	switch intent.Asset {
	case model.CryptoAssetXmr:
		return cryptoMoneroUri(intent.Address, amount, description)
	case model.CryptoAssetZec:
		return cryptoZcashUri(intent.Address, amount, description)
	case model.CryptoAssetUsdcSolana:
		if intent.SolanaReference == nil {
			return ""
		}
		return cryptoSolanaPayUri(intent.Address, amount, solanaUsdcMint, *intent.SolanaReference, description)
	case model.CryptoAssetBtc:
		return cryptoBitcoinUri(intent.Address, amount, description)
	case model.CryptoAssetEth:
		return cryptoEthereumUri(intent.Address, intent.AmountAtomic)
	case model.CryptoAssetSol:
		return cryptoSolanaNativeUri(intent.Address, amount, cryptoSolReference(intent.IntentId), description)
	case model.CryptoAssetTao:
		return ""
	}
	return ""
}

// ----- the coins on offer -----

// cryptoPaymentAssets is the list of §2.1: the coins that are on and can be
// paid with now (available), and the coins that are on but whose quotes the
// server refuses for now (unavailable: a scanned coin whose scanner lags the
// network, has stopped, or does not know a height, cryptoAssetAvailable). A
// client offers every coin of the first list, so a coin the quote path would
// refuse is never in it: on 2026-11-10 zec was listed while every zec quote
// was refused, its wallet about 15,900 blocks behind the network. Both lists
// read the quote path's own cached decision, so they agree with it.
func cryptoPaymentAssets(ctx context.Context, config *CryptoPayConfig) (available []*CryptoPaymentAsset, unavailable []*CryptoPaymentAsset) {
	available = []*CryptoPaymentAsset{}
	unavailable = []*CryptoPaymentAsset{}
	for _, asset := range cryptoPayAssets {
		if !cryptoAssetSwitchedOn(config, asset) {
			continue
		}
		assetConfig := config.Asset(asset)
		plans := []string{}
		for _, plan := range cryptoPayKnownPlans {
			if assetConfig.SellsPlan(plan) {
				plans = append(plans, plan)
			}
		}
		items := []string{}
		for _, item := range cryptoPayKnownItems() {
			if assetConfig.SellsItem(item) {
				items = append(items, item)
			}
		}
		if len(plans) == 0 && len(items) == 0 {
			continue
		}
		listed := &CryptoPaymentAsset{
			Asset:                    asset,
			Network:                  cryptoAssetNetwork(asset),
			Decimals:                 cryptoAssetDecimals(asset),
			QuoteDecimals:            cryptoAssetQuoteDecimals(asset),
			PaymentLink:              cryptoAssetPaymentLink(asset),
			Plans:                    plans,
			Items:                    items,
			ConfirmationsRequired:    int(assetConfig.CreditConfirmations),
			QuoteTtlSeconds:          int(cryptoAssetQuoteTtl(config, asset) / time.Second),
			ConfirmationGraceSeconds: int(cryptoAssetConfirmationGrace(asset) / time.Second),
		}
		if cryptoAssetConfigured(config, asset) != nil {
			// switched on, but the vault does not name everything selling it
			// needs (Bitcoin and ETH before alchemy.yml is filled in): shown
			// as unavailable, never sold
			listed.UnavailableReason = cryptoQuoteRefusedNotConfigured
			unavailable = append(unavailable, listed)
			continue
		}
		quotable, reason, judged := cryptoListedAvailability(ctx, config, asset)
		switch {
		case !judged:
			// the scanner's state could not be read: offered in neither list
		case quotable:
			listed.Available = true
			available = append(available, listed)
		default:
			listed.UnavailableReason = reason
			unavailable = append(unavailable, listed)
		}
	}
	return available, unavailable
}

// cryptoListedAvailability is cryptoAssetAvailable for the coins on offer.
// A cursor read that fails (a database error) is judged = false: that answer
// leaves the coin out of both lists rather than failing the whole list, or
// the balance it rides on, and nothing is cached, so the next answer reads
// again.
func cryptoListedAvailability(ctx context.Context, config *CryptoPayConfig, asset string) (available bool, reason string, judged bool) {
	defer func() {
		if r := recover(); r != nil {
			cryptoPayRefusalReports.report("listed/"+asset, func() {
				glog.Errorf("[cryptopay]could not read the %s scanner's state for the coins on offer; it is left out: %v\n", asset, r)
			})
			available, reason, judged = false, "", false
		}
	}()
	available, reason = cryptoAssetAvailable(ctx, config, asset)
	return available, reason, true
}

// CryptoPaymentAssets answers GET /pay/crypto/assets.
func CryptoPaymentAssets(clientSession *session.ClientSession) (*CryptoPaymentAssetsResult, error) {
	if !payDataLookupLimiter.allow(clientSession) {
		return nil, errors.New("429 Too many requests from this address. Try again in a minute.")
	}
	available, unavailable := cryptoPaymentAssets(clientSession.Ctx, cryptoPayConfigFunc())
	return &CryptoPaymentAssetsResult{Assets: available, UnavailableAssets: unavailable}, nil
}

// cryptoTermForNetwork is the network's latest one-time crypto credit (Solana,
// Monero or Zcash) whose grace has not ended, or nil.
func cryptoTermForNetwork(ctx context.Context, networkId server.Id, now time.Time) *CryptoTerm {
	market, asset, endTime, ok := model.GetLatestOneTimeSubscriptionRenewal(
		ctx,
		networkId,
		model.SubscriptionOneTimeCryptoMarkets,
		now,
	)
	if !ok {
		return nil
	}
	return &CryptoTerm{
		Market:       market,
		Asset:        asset,
		TermEndTime:  endTime.Add(-manualPaymentGracePeriod),
		GraceEndTime: endTime,
	}
}

// decorateCryptoPay fills the balance result's crypto fields: the coins that
// can be paid with now (the available list of GET /pay/crypto/assets; every
// app offers each coin it names, so the unavailable ones are not sent) and
// the network's one-time crypto term, the other plan that renewed when that
// term, a plan paid with gamma, or a card plan was paid (crypto_other_plan.go),
// and when the Pro already paid for ends (model.GetPaidProCoverEnd).
// Never fails the balance: a failed read leaves them out.
func decorateCryptoPay(result *SubscriptionBalanceResult, clientSession *session.ClientSession) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("[cryptopay]could not decorate the balance: %v\n", r)
		}
	}()
	assets, unavailable := cryptoPaymentAssets(clientSession.Ctx, cryptoPayConfigFunc())
	if 0 < len(assets) {
		result.CryptoAssets = assets
	}
	if 0 < len(unavailable) {
		result.CryptoUnavailableAssets = unavailable
	}
	if clientSession.ByJwt != nil {
		networkId := clientSession.ByJwt.NetworkId
		now := server.NowUtc()
		result.CryptoTerm = cryptoTermForNetwork(clientSession.Ctx, networkId, now)
		result.CryptoOtherPlan = shownOtherPlan(clientSession.Ctx, networkId, "", now)
		result.CardOtherPlan = shownOtherPlan(clientSession.Ctx, networkId, model.SubscriptionMarketStripe, now)
		result.GammaOtherPlan = shownOtherPlan(clientSession.Ctx, networkId, model.SubscriptionMarketGamma, now)
		if 0 < len(result.Subscriptions) {
			result.PaidTimeEnd = model.GetPaidProCoverEnd(clientSession.Ctx, networkId, now)
		}
	}
}

// ----- starting an invoice -----

// cryptoIntentRequest is a validated request for an invoice.
type cryptoIntentRequest struct {
	asset string
	// the plan or data item
	item     string
	plan     bool
	delivery string
	// nil for code delivery
	networkId   *server.Id
	networkName string
	email       string
	// the price from pro.yml for the caller's tier, never the client's
	priceUsd     float64
	regularUsd   float64
	tier         string
	offerApplied bool
	// what decided a plan's tier, json (PriceTierEvidence); "" for a data
	// pack
	priceTierEvidence string
	// open-invoice reuse applies: account delivery only, for a caller that
	// holds the network's credential (cryptoIntentReuse)
	reuse bool
	// the most this invoice may be: 0 is the quote's max_invoice_usd. A gift
	// order's is gift.crypto_max_invoice_usd (gift_crypto_controller.go).
	maxInvoiceUsd float64
	// the client shows the invoice's refund code to its buyer: only then is
	// one made (cryptoNewRefundSecret)
	showsRefundCode bool
}

// CreateCryptoPaymentIntent answers POST /pay/crypto/intent: an invoice for
// the signed-in caller's network. The rules, in order (§2.3): a pack pro.yml
// does not sell with crypto, the asset, the plan or item it sells, the guest
// guard, the welcome offer, the per-network limit, the price, open-invoice
// reuse, then the quote and the address.
func CreateCryptoPaymentIntent(
	args *CreateCryptoPaymentIntentArgs,
	clientSession *session.ClientSession,
) (*CryptoPaymentIntentResult, error) {
	// whatever the coin: the 256 GiB pack is x402 and Gamma only
	if refusal := dataPackRefusal(strings.TrimSpace(args.ItemId), model.DataRailCrypto); refusal != "" {
		return cryptoIntentError(PurchaseErrorCodeItemUnavailable, refusal), nil
	}
	config := cryptoPayConfigFunc()
	asset := strings.TrimSpace(args.Asset)
	if !slices.Contains(cryptoPayAssets, asset) {
		return cryptoIntentError(PurchaseErrorCodeInvalidRequest, "Unknown asset."), nil
	}
	if !cryptoAssetEnabled(config, asset) {
		cryptoPayQuoteResults.WithLabelValues(asset, cryptoQuoteRefusedDisabled).Inc()
		return cryptoIntentError(PurchaseErrorCodeAssetUnavailable, cryptoAssetUnavailableMessage), nil
	}
	assetConfig := config.Asset(asset)

	plan := strings.TrimSpace(args.Plan)
	itemId := strings.TrimSpace(args.ItemId)
	if (plan == "") == (itemId == "") {
		return cryptoIntentError(PurchaseErrorCodeInvalidRequest, "Name a plan or a data pack."), nil
	}
	// crypto buys compute credits, never a compute tier (crypto_pay_compute.go)
	if cryptoNamesComputeTier(plan, itemId) {
		return cryptoComputeTierRefusal(), nil
	}
	if itemId != CryptoItemComputeCredits && args.Quantity != 0 {
		return cryptoIntentError(PurchaseErrorCodeInvalidRequest, "Only compute credits take a quantity."), nil
	}
	if itemId == CryptoItemComputeCredits {
		return cryptoStartComputeIntent(args, clientSession, config, asset), nil
	}
	// a plan or a data pack asks a team's member for the billing, as the other
	// routes that sell one. The gate can't ask it for the route, which also
	// sells compute credits, to members without that right too (§9.10)
	if err := requireMemberBilling(clientSession); err != nil {
		return nil, err
	}
	if plan != "" {
		if refusal := proRefusalForTeam(clientSession.Ctx, clientSession.ByJwt.NetworkId); refusal != nil {
			return cryptoIntentError(refusal.Code, refusal.Message), nil
		}
	}
	if plan != "" && !assetConfig.SellsPlan(plan) {
		// monthly included: it is card only
		return cryptoIntentError(PurchaseErrorCodePlanUnavailable, "That plan is not available with this coin."), nil
	}
	if itemId != "" && !assetConfig.SellsItem(itemId) {
		return cryptoIntentError(PurchaseErrorCodeItemUnavailable, "That data pack is not available with this coin."), nil
	}

	networkId := clientSession.ByJwt.NetworkId
	request := &cryptoIntentRequest{
		asset:           asset,
		delivery:        model.CryptoDeliveryAccount,
		networkId:       &networkId,
		reuse:           cryptoReusesNetworkInvoice(clientSession),
		showsRefundCode: args.ShowsRefundCode,
	}
	if plan != "" {
		if plan == model.SolanaPlanYearlyOnboarding {
			if EligibleOnboardingOffer(clientSession, networkId) == nil {
				return cryptoIntentError(PurchaseErrorCodeOfferUnavailable, "The welcome offer is not available."), nil
			}
			request.offerApplied = true
		}
	}

	if !allowNetworkIntent(networkId) {
		return cryptoIntentError(PurchaseErrorCodeRateLimited, "Too many payment attempts. Try again in a minute."), nil
	}

	if plan != "" {
		// the price comes from pro.yml, keyed by the plan and the caller's
		// regional tier. Neither is ever taken from the client: the tier is
		// the one the server's country signals agree on
		tier := ResolvePurchasePriceTier(clientSession, args.StorefrontCountry)
		priceUsd, ok := solanaPlanPriceUsdForTier(plan, tier.Tier)
		if !ok || priceUsd <= 0 {
			return cryptoIntentError(PurchaseErrorCodePlanUnavailable, "That plan is not available."), nil
		}
		request.item = plan
		request.plan = true
		request.priceUsd = priceUsd
		request.regularUsd = priceUsd
		if request.offerApplied {
			request.regularUsd = tier.Tier.YearlyUsd
		}
		request.tier = tier.Tier.Name
		request.priceTierEvidence = tier.Evidence.rowJson()
	} else {
		priceUsd, ok := dataPackPriceUsd(itemId, model.DataRailCrypto)
		if !ok {
			glog.Errorf("[cryptopay]no usable price in pro.yml for data pack %s\n", itemId)
			return cryptoIntentError(PurchaseErrorCodeItemUnavailable, "That data pack is not available."), nil
		}
		request.item = itemId
		request.priceUsd = priceUsd
		request.regularUsd = priceUsd
	}

	return cryptoStartIntent(clientSession, config, request), nil
}

// cryptoStartComputeIntent is CreateCryptoPaymentIntent for compute credits
// (crypto_pay_compute.go), after the asset: the guest guard, the per-network
// limit, the ledger's rules, then the rail's last rules.
func cryptoStartComputeIntent(
	args *CreateCryptoPaymentIntentArgs,
	clientSession *session.ClientSession,
	config *CryptoPayConfig,
	asset string,
) *CryptoPaymentIntentResult {
	// the credits land on the caller's network (compute_buyer_guest.go)
	if ComputeBuyerIsGuest(clientSession) {
		return cryptoIntentError(PurchaseErrorCodeGuestSignInRequired, purchaseGuestSignInRequiredMessage)
	}
	networkId := clientSession.ByJwt.NetworkId
	if cryptoComputeNeedsPersonsSignIn(clientSession) {
		return cryptoIntentError(PurchaseErrorCodeMayNotBuy, "Sign in to your account to buy compute credits for this network.")
	}
	if !allowNetworkIntent(networkId) {
		return cryptoIntentError(PurchaseErrorCodeRateLimited, "Too many payment attempts. Try again in a minute.")
	}
	request, refusal := cryptoComputeIntentRequest(clientSession, asset, networkId, args.Quantity)
	if refusal != nil {
		return refusal
	}
	request.showsRefundCode = args.ShowsRefundCode
	return cryptoStartIntent(clientSession, config, request)
}

// CreateDataCryptoPaymentIntent answers POST /pay/data/crypto-intent: a data
// pack without signing in, for the named network, or as a balance code when
// no network is named. Per client address rate limited.
func CreateDataCryptoPaymentIntent(
	args *CreateDataCryptoPaymentIntentArgs,
	clientSession *session.ClientSession,
) (*CryptoPaymentIntentResult, error) {
	// whatever the coin: the 256 GiB pack is x402 and Gamma only
	if refusal := dataPackRefusal(strings.TrimSpace(args.ItemId), model.DataRailCrypto); refusal != "" {
		return cryptoIntentError(PurchaseErrorCodeItemUnavailable, refusal), nil
	}
	config := cryptoPayConfigFunc()
	asset := strings.TrimSpace(args.Asset)
	if !slices.Contains(cryptoPayAssets, asset) {
		return cryptoIntentError(PurchaseErrorCodeInvalidRequest, "Unknown asset."), nil
	}
	if !cryptoAssetEnabled(config, asset) {
		cryptoPayQuoteResults.WithLabelValues(asset, cryptoQuoteRefusedDisabled).Inc()
		return cryptoIntentError(PurchaseErrorCodeAssetUnavailable, cryptoAssetUnavailableMessage), nil
	}
	assetConfig := config.Asset(asset)

	itemId := strings.TrimSpace(args.ItemId)
	if strings.TrimSpace(args.Plan) != "" || itemId == "" {
		// plans need a signed-in account (the guest guard and the offer)
		return cryptoIntentError(PurchaseErrorCodeInvalidRequest, "Name a data pack."), nil
	}
	if !assetConfig.SellsItem(itemId) {
		return cryptoIntentError(PurchaseErrorCodeItemUnavailable, "That data pack is not available with this coin."), nil
	}
	email := strings.TrimSpace(args.Email)
	if email != "" && !payDataValidEmail(email) {
		return cryptoIntentError(PurchaseErrorCodeInvalidEmail, "That email address does not look right."), nil
	}
	networkName := strings.TrimSpace(args.NetworkName)
	codeDelivery := networkName == ""
	if codeDelivery && !assetConfig.CodeDeliveryEnabled() {
		cryptoPayQuoteResults.WithLabelValues(asset, cryptoQuoteRefusedNoCodes).Inc()
		return cryptoIntentError(PurchaseErrorCodeAssetUnavailable, cryptoAssetUnavailableMessage), nil
	}

	if !payDataCheckoutLimiter.allow(clientSession) {
		return cryptoIntentError(
			PurchaseErrorCodeRateLimited,
			"Too many payment attempts from this address. Try again in a minute.",
		), nil
	}
	// each invoice here is a new one with an address of its own, named
	// network or code alike (no open invoice is handed out again without the
	// network's credential): each delivery has its hourly budget per address
	anonymousLimiter := cryptoNetworkIntentLimiter
	if codeDelivery {
		anonymousLimiter = cryptoCodeIntentLimiter
	}
	if !anonymousLimiter.allow(clientSession) {
		return cryptoIntentError(
			PurchaseErrorCodeRateLimited,
			"Too many payment attempts from this address. Try again later.",
		), nil
	}

	priceUsd, ok := dataPackPriceUsd(itemId, model.DataRailCrypto)
	if !ok {
		glog.Errorf("[cryptopay]no usable price in pro.yml for data pack %s\n", itemId)
		return cryptoIntentError(PurchaseErrorCodeItemUnavailable, "That data pack is not available."), nil
	}
	request := &cryptoIntentRequest{
		asset:           asset,
		item:            itemId,
		priceUsd:        priceUsd,
		regularUsd:      priceUsd,
		showsRefundCode: args.ShowsRefundCode,
	}

	if !codeDelivery {
		networkId, storedName := model.FindNetworkByName(clientSession.Ctx, networkName)
		if networkId == nil || expiringDestination(clientSession.Ctx, *networkId) {
			return cryptoIntentError(PurchaseErrorCodeNetworkNotFound, fmt.Sprintf("No network named %s", networkName)), nil
		}
		// the data lands on the network: no code, and nothing to email. A new
		// invoice every time: a name is no credential, so the network's open
		// invoice, with its status token and its refund code, stays with
		// whoever started it, who reads it again by its status token
		// (/pay/crypto/status)
		request.delivery = model.CryptoDeliveryNetwork
		request.networkId = networkId
		request.networkName = storedName
	} else {
		request.delivery = model.CryptoDeliveryCode
		request.email = email
	}

	return cryptoStartIntent(clientSession, config, request), nil
}

// cryptoStartIntent applies the last rules of §2.3: the per-invoice cap,
// open-invoice reuse, then the quote and the address, and returns the new
// invoice.
func cryptoStartIntent(
	clientSession *session.ClientSession,
	config *CryptoPayConfig,
	request *cryptoIntentRequest,
) *CryptoPaymentIntentResult {
	ctx := clientSession.Ctx
	asset := request.asset
	maxInvoiceUsd := config.Quote.MaxInvoiceUsd
	if 0 < request.maxInvoiceUsd {
		maxInvoiceUsd = request.maxInvoiceUsd
	}
	if maxInvoiceUsd < request.priceUsd {
		glog.Errorf("[cryptopay]refusing to invoice %s with %s: the price is over the per-invoice cap\n", request.item, asset)
		cryptoPayQuoteResults.WithLabelValues(asset, cryptoQuoteRefusedOverMax).Inc()
		return cryptoIntentError(PurchaseErrorCodeItemUnavailable, "This purchase is not available with this coin.")
	}

	now := server.NowUtc()
	if reuse := cryptoIntentReuse(request, now); reuse != nil {
		// per delivery: the buy-data page never gets a token for the signed-in
		// account's own invoice, and the reverse (mmm/ZCASH-CONTRACT.md §3.13.5)
		if open := model.GetOpenCryptoPaymentIntentForReuse(ctx, reuse.NetworkId, reuse.Asset, reuse.Item, reuse.Delivery, now); open != nil {
			if cryptoSamePurchase(open, request) {
				return cryptoHandOutOpenIntent(ctx, config, open, request, now)
			}
			// The original invoice retains the single reusable slot. A different
			// quantity gets its own invoice without taking over that slot.
			request.reuse = false
		}
	}

	if request.delivery == model.CryptoDeliveryCode &&
		config.MaxOpenCodeIntentsFor(asset) <= model.CountOpenCryptoPaymentIntents(ctx, asset, model.CryptoDeliveryCode, now) {
		cryptoPayRefusalReports.report("too_many_codes/"+asset, func() {
			glog.Errorf("[cryptopay]%s has %d open code invoices or more; refusing new ones\n", asset, config.MaxOpenCodeIntentsFor(asset))
		})
		cryptoPayQuoteResults.WithLabelValues(asset, cryptoQuoteRefusedTooManyCodes).Inc()
		return cryptoIntentError(PurchaseErrorCodeAssetUnavailable, cryptoAssetUnavailableMessage)
	}

	if asset == model.CryptoAssetUsdcSolana {
		return cryptoStartUsdcIntent(clientSession, config, request, now)
	}

	if available, reason := cryptoAssetAvailable(ctx, config, asset); !available {
		cryptoPayQuoteResults.WithLabelValues(asset, reason).Inc()
		return cryptoIntentError(PurchaseErrorCodeAssetUnavailable, cryptoAssetUnavailableMessage)
	}
	if config.MaxOpenIntentsPerAsset <= model.CountOpenCryptoPaymentIntents(ctx, asset, "", now) {
		cryptoPayRefusalReports.report("too_many/"+asset, func() {
			glog.Errorf("[cryptopay]%s has %d open invoices or more; refusing new ones\n", asset, config.MaxOpenIntentsPerAsset)
		})
		cryptoPayQuoteResults.WithLabelValues(asset, cryptoQuoteRefusedTooMany).Inc()
		return cryptoIntentError(PurchaseErrorCodeAssetUnavailable, cryptoAssetUnavailableMessage)
	}

	rateQuote, reason := cryptoQuoteRate(ctx, config, asset)
	if rateQuote == nil {
		cryptoPayQuoteResults.WithLabelValues(asset, reason).Inc()
		cryptoPayRefusalReports.report("rate/"+asset, func() {
			glog.Warningf("[cryptopay]%s cannot be quoted now: %s\n", asset, reason)
		})
		return cryptoIntentError(PurchaseErrorCodeAssetUnavailable, cryptoAssetUnavailableMessage)
	}
	cryptoPayRateSpread.WithLabelValues(asset).Set(rateQuote.SpreadPercent)
	amountAtomic, ok := cryptoAssetQuoteAmountAtomic(asset, request.priceUsd, rateQuote.RateUsd, config.BufferPercentFor(asset))
	if !ok {
		cryptoPayQuoteResults.WithLabelValues(asset, cryptoQuoteRefusedBadAmount).Inc()
		return cryptoIntentError(PurchaseErrorCodeAssetUnavailable, cryptoAssetUnavailableMessage)
	}

	token, tokenHash := cryptoNewStatusToken()
	intent := &model.CryptoPaymentIntent{
		IntentId:                 server.NewId(),
		StatusTokenHash:          tokenHash,
		Asset:                    asset,
		Delivery:                 request.delivery,
		NetworkId:                request.networkId,
		Item:                     request.item,
		Tier:                     request.tier,
		OfferApplied:             request.offerApplied,
		PriceUsdNanoCents:        model.UsdToNanoCents(request.priceUsd),
		RegularPriceUsdNanoCents: model.UsdToNanoCents(request.regularUsd),
		PriceTierEvidenceJson:    request.priceTierEvidence,
		Email:                    request.email,
		RefundSecret:             cryptoNewRefundSecret(request.showsRefundCode),
		AmountAtomic:             amountAtomic,
		RateUsd:                  rateQuote.RateUsd,
		RateSourcesJson:          cryptoRateSourcesJson(rateQuote),
		QuotedAt:                 now,
		ExpiresAt:                now.Add(cryptoAssetQuoteTtl(config, asset)),
		CreateTime:               now,
	}
	open, err := cryptoCreateIntentWithAddress(ctx, intent, cryptoIntentReuse(request, now))
	if open != nil {
		// another copy of this purchase inserted its invoice since this one
		// looked
		return cryptoHandOutOpenIntent(ctx, config, open, request, now)
	}
	if errors.Is(err, model.ErrCryptoAddressPoolEmpty) {
		cryptoPayRefusalReports.report("pool/"+asset, func() {
			glog.Errorf("[cryptopay]the %s address pool is empty\n", asset)
		})
		cryptoPayQuoteResults.WithLabelValues(asset, cryptoQuoteRefusedPoolEmpty).Inc()
		return cryptoIntentError(PurchaseErrorCodeAssetUnavailable, cryptoAssetUnavailableMessage)
	}
	if err != nil {
		glog.Errorf("[cryptopay]could not create a %s invoice: %s\n", asset, err)
		cryptoPayQuoteResults.WithLabelValues(asset, cryptoQuoteRefusedDatabase).Inc()
		return cryptoIntentError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
	}
	cryptoPayQuoteResults.WithLabelValues(asset, "quoted").Inc()
	cryptoPayIntentsCreated.WithLabelValues(asset, request.delivery).Inc()
	glog.Infof("[cryptopay]invoice %s: %s %s, delivery %s\n", intent.IntentId, asset, request.item, request.delivery)
	return cryptoIntentResult(ctx, config, intent, token, request.networkName, now)
}

// cryptoNewRefundSecret is a new invoice's or Solana Pay intent's refund
// secret: a fresh one when its client shows the refund code to its buyer
// (shows_refund_code), else none. A payment with none stays linked to the
// account it paid for until the 30-day unlink, as before refund codes, and an
// operator refunds it by its id or reference; one with a secret is unlinked at
// its credit, and only its refund code finds what it bought.
func cryptoNewRefundSecret(showsRefundCode bool) []byte {
	if !showsRefundCode {
		return nil
	}
	return model.NewCryptoRefundSecret()
}

// The invoice insert with its pool address, or the open invoice of the
// purchase (reuse, nil for none) that another copy of it inserted since this
// one looked. Replaceable only by tests.
var cryptoCreateIntentWithAddress = func(ctx context.Context, intent *model.CryptoPaymentIntent, reuse *model.CryptoPaymentIntentReuse) (*model.CryptoPaymentIntent, error) {
	return model.CreateCryptoPaymentIntentWithAddressOrReuse(ctx, intent, true, reuse)
}

// cryptoReusesNetworkInvoice reports whether a signed-in caller is handed its
// network's open invoice of the same purchase again rather than a new one: the
// network's credential and an ordinary network's client token are. A client
// token that administers nothing (model.ClientCredentialRefusesAdmin: of a
// network that hands its client tokens to a third party's users, the Embed
// plan, or of a client an agent key opened, or of an adopted device) gets an
// invoice of its own each time, and its invoice never holds the purchase's
// reuse slot: the network's open invoice may be another user's, and theirs is
// never handed to anyone else.
func cryptoReusesNetworkInvoice(clientSession *session.ClientSession) bool {
	if clientSession.ByJwt.ClientId == nil {
		return true
	}
	return !model.ClientCredentialRefusesAdmin(clientSession.Ctx, clientSession.ByJwt)
}

// The purchase whose open invoice is handed out again rather than a second
// one, or nil: only an account's delivery, whose caller holds the network's
// credential (GetOpenCryptoPaymentIntentForReuse). Handing an invoice out
// again hands out a status token that reads it and its refund code, so a
// caller that only names a network (delivery network) or buys a code gets a
// new invoice each time.
func cryptoIntentReuse(request *cryptoIntentRequest, now time.Time) *model.CryptoPaymentIntentReuse {
	if !request.reuse || request.networkId == nil || request.delivery != model.CryptoDeliveryAccount {
		return nil
	}
	return &model.CryptoPaymentIntentReuse{
		NetworkId: *request.networkId,
		Asset:     request.asset,
		Item:      request.item,
		Delivery:  request.delivery,
		Now:       now,
	}
}

// A compute item has one SKU for every quantity. Check its price again
// after a concurrent insert wins a reusable slot.
func cryptoSamePurchase(open *model.CryptoPaymentIntent, request *cryptoIntentRequest) bool {
	return request.item != CryptoItemComputeCredits || open.PriceUsdNanoCents == model.UsdToNanoCents(request.priceUsd)
}

// Hands an open invoice of the purchase out again, with a new status token,
// to a caller of the same network credential (cryptoIntentReuse). Never with
// its refund code: one credential may serve many people (an Embed network's
// app users), and the code, which claims the payment's refund, is shown only
// to the invoice's creator, by its first answer and its creator's status
// token (cryptoCreatorToken). The invoice keeps the choice it was made with
// (shows_refund_code), whatever this caller shows.
func cryptoHandOutOpenIntent(
	ctx context.Context,
	config *CryptoPayConfig,
	open *model.CryptoPaymentIntent,
	request *cryptoIntentRequest,
	now time.Time,
) *CryptoPaymentIntentResult {
	if !cryptoSamePurchase(open, request) {
		return cryptoIntentError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
	}
	token, tokenHash := cryptoNewStatusToken()
	if err := model.AddCryptoPaymentIntentStatusToken(ctx, open.IntentId, tokenHash); err != nil {
		glog.Errorf("[cryptopay]could not hand out invoice %s again: %s\n", open.IntentId, err)
		return cryptoIntentError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
	}
	if glog.V(1) {
		glog.Infof("[cryptopay]reused open invoice %s (%s, %s)\n", open.IntentId, open.Asset, open.Item)
	}
	return cryptoWithoutRefundCode(cryptoIntentResult(ctx, config, open, token, request.networkName, now))
}

// cryptoWithoutRefundCode is an invoice answered to a caller that is not its
// creator: without its refund code, and its status's.
func cryptoWithoutRefundCode(result *CryptoPaymentIntentResult) *CryptoPaymentIntentResult {
	result.RefundCode = ""
	if result.Status != nil {
		result.Status.RefundCode = ""
	}
	return result
}

// cryptoCreatorToken reports whether a presented status token is the one the
// invoice was made with, which went to its creator, rather than one handed
// out with it again: only the creator's token reads the refund code.
func cryptoCreatorToken(intent *model.CryptoPaymentIntent, token string) bool {
	tokenHash, ok := cryptoStatusTokenHash(token)
	return ok && intent.MatchesCreatorStatusToken(tokenHash)
}

// cryptoStartUsdcIntent is the USDC adapter: a Solana Pay intent (one merchant
// address, a reference and a unique amount, exactly as /solana/payment-intent
// makes them) and the invoice linked to it, in one transaction.
func cryptoStartUsdcIntent(
	clientSession *session.ClientSession,
	config *CryptoPayConfig,
	request *cryptoIntentRequest,
	now time.Time,
) *CryptoPaymentIntentResult {
	ctx := clientSession.Ctx
	asset := model.CryptoAssetUsdcSolana
	reference := cryptoNewSolanaReference()
	token, tokenHash := cryptoNewStatusToken()
	intent := &model.CryptoPaymentIntent{
		IntentId:                 server.NewId(),
		StatusTokenHash:          tokenHash,
		Asset:                    asset,
		Delivery:                 request.delivery,
		NetworkId:                request.networkId,
		Item:                     request.item,
		Tier:                     request.tier,
		OfferApplied:             request.offerApplied,
		PriceUsdNanoCents:        model.UsdToNanoCents(request.priceUsd),
		RegularPriceUsdNanoCents: model.UsdToNanoCents(request.regularUsd),
		PriceTierEvidenceJson:    request.priceTierEvidence,
		Email:                    request.email,
		RefundSecret:             cryptoNewRefundSecret(request.showsRefundCode),
		Address:                  solanaPaymentRecipient(),
		SolanaReference:          &reference,
		RateUsd:                  1,
		QuotedAt:                 now,
		ExpiresAt:                now.Add(cryptoAssetQuoteTtl(config, asset)),
		CreateTime:               now,
	}
	open, err := cryptoCreateLinkedSolanaIntent(ctx, intent, request.priceUsd, cryptoIntentReuse(request, now))
	if open != nil {
		// another copy of this purchase inserted its invoice since this one
		// looked
		return cryptoHandOutOpenIntent(ctx, config, open, request, now)
	}
	if err != nil {
		glog.Errorf("[cryptopay]could not create a USDC invoice: %s\n", err)
		cryptoPayQuoteResults.WithLabelValues(asset, cryptoQuoteRefusedSolanaFail).Inc()
		return cryptoIntentError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
	}
	cryptoPayQuoteResults.WithLabelValues(asset, "quoted").Inc()
	cryptoPayIntentsCreated.WithLabelValues(asset, request.delivery).Inc()
	glog.Infof("[cryptopay]invoice %s: %s %s, delivery %s\n", intent.IntentId, asset, request.item, request.delivery)
	return cryptoIntentResult(ctx, config, intent, token, request.networkName, now)
}

// The linked USDC insert, or the open invoice of the purchase (reuse, nil
// for none) that another copy of it inserted since this one looked.
// Replaceable only by tests.
var cryptoCreateLinkedSolanaIntent = func(ctx context.Context, intent *model.CryptoPaymentIntent, priceUsd float64, reuse *model.CryptoPaymentIntentReuse) (*model.CryptoPaymentIntent, error) {
	return model.CreateLinkedSolanaCryptoPaymentIntentOrReuse(ctx, intent, priceUsd, solanaPickAmountSuffixMicro, reuse)
}

// cryptoIntentResult is the invoice as the client sees it, with its current
// status.
func cryptoIntentResult(
	ctx context.Context,
	config *CryptoPayConfig,
	intent *model.CryptoPaymentIntent,
	token string,
	networkName string,
	now time.Time,
) *CryptoPaymentIntentResult {
	decimals := cryptoAssetDecimals(intent.Asset)
	plan, itemId := cryptoSplitItem(intent.Item)
	quotedAt := intent.QuotedAt
	expiresAt := intent.ExpiresAt
	result := &CryptoPaymentIntentResult{
		IntentId:                 intent.IntentId.String(),
		StatusToken:              token,
		RefundCode:               model.FormatCryptoRefundCode(intent.RefundSecret),
		Asset:                    intent.Asset,
		Plan:                     plan,
		ItemId:                   itemId,
		Quantity:                 cryptoComputeQuantity(intent),
		Delivery:                 intent.Delivery,
		NetworkName:              networkName,
		NameChangedMs:            model.NetworkNameChangedMs(ctx, networkName),
		Tier:                     intent.Tier,
		OfferApplied:             intent.OfferApplied,
		PriceUsd:                 model.NanoCentsToUsd(intent.PriceUsdNanoCents),
		RegularPriceUsd:          model.NanoCentsToUsd(intent.RegularPriceUsdNanoCents),
		RateUsd:                  intent.RateUsd,
		Address:                  intent.Address,
		Amount:                   cryptoFormatAtomic(intent.AmountAtomic, decimals),
		AmountAtomic:             fmt.Sprintf("%d", intent.AmountAtomic),
		Uri:                      cryptoPaymentUri(intent),
		UriNote:                  cryptoAssetUriNote(intent.Asset),
		Network:                  cryptoAssetNetwork(intent.Asset),
		NetworkWarning:           cryptoAssetNetworkWarning(intent.Asset),
		QuotedAt:                 &quotedAt,
		ExpiresAt:                &expiresAt,
		ConfirmationGraceSeconds: int(cryptoAssetConfirmationGrace(intent.Asset) / time.Second),
		ConfirmationsRequired:    cryptoConfirmationsRequired(config, intent.Asset),
	}
	if intent.SolanaReference != nil {
		// USDC only: the merchant address is shared, so a transfer sent by
		// hand names its invoice with the memo. A SOL invoice has its own
		// deposit address and no memo: its Solana Pay reference is in the
		// link only (cryptoSolanaNativeUri)
		result.Memo = *intent.SolanaReference
	}
	receipts := []*model.CryptoPaymentReceipt{}
	if intent.Asset != model.CryptoAssetUsdcSolana && intent.CreditedAt == nil {
		receipts = model.GetCryptoPaymentReceiptsForIntent(ctx, intent.IntentId)
	}
	result.Status = cryptoStatusResult(ctx, config, intent, receipts, networkName, now)
	return result
}

// cryptoSplitItem is the plan or the item id of an invoice's item.
func cryptoSplitItem(item string) (plan string, itemId string) {
	if slices.Contains(cryptoPayKnownPlans, item) {
		return item, ""
	}
	return "", item
}

// cryptoConfirmationsRequired is the depth a coin's payment is credited at.
func cryptoConfirmationsRequired(config *CryptoPayConfig, asset string) int {
	if assetConfig := config.Asset(asset); assetConfig != nil {
		return int(assetConfig.CreditConfirmations)
	}
	return 1
}

// ----- scanner health, as the quote path sees it -----

// The quote path, and the coins on offer with it, re-read a coin's cursor at
// most this often per process.
const cryptoAvailabilityCacheTtl = 10 * time.Second

type cryptoAvailability struct {
	checkedAt time.Time
	available bool
	reason    string
}

var cryptoAvailabilityLock sync.Mutex
var cryptoAvailabilityByAsset = map[string]*cryptoAvailability{}

// The cursor read behind the availability. Replaceable only by tests.
var cryptoGetScanCursor = model.GetCryptoScanCursor

// The pool depth behind the availability. Replaceable only by tests.
var cryptoCountFreeAddresses = model.CountFreeCryptoPaymentAddresses

// The clock the availability and its cache read. Replaceable only by tests.
var cryptoAvailabilityNow = server.NowUtc

// cryptoAssetAvailable reports whether a scanned coin may be quoted now: its
// scanner succeeded within three scan intervals, it knows the network's
// height, its wallet is within max_lag_blocks of it, its address pool has a
// free address (a Coinbase coin whose wallet Coinbase has not opened yet has
// none), and its rates were not found stale or divergent lately
// (cryptoCachedRateAvailable). A coin whose payments would not be seen in
// time must not be sold, nor offered: the quotes, the re-quotes and the coins
// on offer (cryptoPaymentAssets) all read this one decision.
func cryptoAssetAvailable(ctx context.Context, config *CryptoPayConfig, asset string) (bool, string) {
	if !slices.Contains(cryptoPayScannedAssets, asset) {
		return true, ""
	}
	now := cryptoAvailabilityNow()
	cryptoAvailabilityLock.Lock()
	cached, ok := cryptoAvailabilityByAsset[asset]
	cryptoAvailabilityLock.Unlock()
	if ok && now.Sub(cached.checkedAt) < cryptoAvailabilityCacheTtl {
		return cached.available, cached.reason
	}
	available, reason := cryptoDecideAvailability(cryptoGetScanCursor(ctx, asset), config, asset, now)
	if available && cryptoCountFreeAddresses(ctx, asset) <= 0 {
		available, reason = false, cryptoQuoteRefusedPoolEmpty
	}
	if available {
		available, reason = cryptoCachedRateAvailable(config, asset, now)
	}
	cryptoAvailabilityLock.Lock()
	cryptoAvailabilityByAsset[asset] = &cryptoAvailability{checkedAt: now, available: available, reason: reason}
	cryptoAvailabilityLock.Unlock()
	return available, reason
}

// cryptoDecideAvailability is the rule of cryptoAssetAvailable on a cursor
// in hand.
func cryptoDecideAvailability(cursor *model.CryptoScanCursor, config *CryptoPayConfig, asset string, now time.Time) (bool, string) {
	if !cryptoCursorFresh(cursor, config, now) {
		return false, cryptoQuoteRefusedLagging
	}
	if cursor.WalletHeight == nil || cursor.NetworkHeight == nil || *cursor.NetworkHeight <= 0 {
		// no node, or one that answered no height: the lag cannot be judged
		return false, cryptoQuoteRefusedNoHeight
	}
	if !cryptoWalletCaughtUp(config, asset, *cursor.WalletHeight, *cursor.NetworkHeight) {
		return false, cryptoQuoteRefusedLagging
	}
	return true, ""
}

// cryptoCursorFresh reports a scanner that succeeded within three of its
// coin's scan intervals.
func cryptoCursorFresh(cursor *model.CryptoScanCursor, config *CryptoPayConfig, now time.Time) bool {
	return cursor != nil && cursor.LastSuccessAt != nil && now.Sub(*cursor.LastSuccessAt) <= 3*config.ScanIntervalFor(cursor.Asset)
}

// cryptoWalletCaughtUp reports a wallet within the coin's max lag of a known
// network height. The network height is the node's tip (Monero: or the height
// it syncs to), never an extrapolation from block times, so a slow block
// cannot make it trip (crypto_pay_zcash.go Heights).
func cryptoWalletCaughtUp(config *CryptoPayConfig, asset string, walletHeight int64, networkHeight int64) bool {
	return 0 < networkHeight && networkHeight-walletHeight <= config.MaxLagBlocksAt(asset, walletHeight)
}

// resetCryptoAvailability forgets the cached availability (tests).
func resetCryptoAvailability() {
	cryptoAvailabilityLock.Lock()
	defer cryptoAvailabilityLock.Unlock()
	cryptoAvailabilityByAsset = map[string]*cryptoAvailability{}
}

// ----- status -----

// cryptoLoadIntentForToken is the invoice whose status token this is, or nil.
// The token is compared in constant time against every hash the invoice
// keeps, and against a dummy when there is no such invoice, so the time it
// takes says nothing about which part failed.
func cryptoLoadIntentForToken(ctx context.Context, intentIdText string, token string) *model.CryptoPaymentIntent {
	tokenHash, tokenOk := cryptoStatusTokenHash(token)
	intentId, err := server.ParseId(strings.TrimSpace(intentIdText))
	if err != nil || !tokenOk {
		return nil
	}
	intent := model.GetCryptoPaymentIntent(ctx, intentId)
	if intent == nil {
		dummy := &model.CryptoPaymentIntent{StatusTokenHash: make([]byte, sha256.Size)}
		dummy.MatchesStatusToken(tokenHash)
		return nil
	}
	if !intent.MatchesStatusToken(tokenHash) {
		return nil
	}
	return intent
}

// CryptoPaymentStatus answers POST /pay/crypto/status. The scanner keeps the
// receipts of the scanned coins current; an open USDC invoice, which only its
// webhook or the hourly reconcile credits, is read from the chain here
// (solana_status_check.go).
func CryptoPaymentStatus(
	args *CryptoPaymentStatusArgs,
	clientSession *session.ClientSession,
) (*CryptoPaymentStatusResult, error) {
	if !payDataLookupLimiter.allow(clientSession) {
		return nil, errors.New("429 Too many status checks from this address. Try again in a minute.")
	}
	ctx := clientSession.Ctx
	intent := cryptoLoadIntentForToken(ctx, args.IntentId, args.StatusToken)
	if intent == nil {
		return &CryptoPaymentStatusResult{Status: CryptoPaymentStatusUnknown}, nil
	}
	creator := cryptoCreatorToken(intent, args.StatusToken)
	// a USDC payment its webhook has not delivered is found on the chain
	intent = cryptoUsdcStatusCheck(clientSession, intent)
	config := cryptoPayConfigFunc()
	receipts := []*model.CryptoPaymentReceipt{}
	if intent.Asset != model.CryptoAssetUsdcSolana {
		receipts = model.GetCryptoPaymentReceiptsForIntent(ctx, intent.IntentId)
	}
	result := cryptoStatusResult(ctx, config, intent, receipts, cryptoIntentNetworkName(ctx, intent), server.NowUtc())
	if !creator {
		// a token handed out with the invoice again reads its status, never
		// its refund code (cryptoHandOutOpenIntent)
		result.RefundCode = ""
	}
	return result, nil
}

// cryptoOpenRefundCode is the refund code a status shows to the invoice's
// creator (cryptoCreatorToken): the invoice's while it is open, and only when
// it was made with shows_refund_code. "" once it is
// credited (its credit forgets the secret) or voided, and for an invoice made
// without (or before refund codes), which keeps none: a status never makes
// one, so such a payment stays linked as before.
func cryptoOpenRefundCode(intent *model.CryptoPaymentIntent) string {
	if intent.CreditedAt != nil || intent.VoidedAt != nil {
		return ""
	}
	return model.FormatCryptoRefundCode(intent.RefundSecret)
}

// cryptoIntentNetworkName is the name of the network an invoice delivers to by
// name, "" for the other deliveries.
func cryptoIntentNetworkName(ctx context.Context, intent *model.CryptoPaymentIntent) string {
	if intent.Delivery != model.CryptoDeliveryNetwork || intent.NetworkId == nil {
		return ""
	}
	if networkName, _, ok := model.GetNetworkAdminUserAuth(ctx, *intent.NetworkId); ok {
		return networkName
	}
	return ""
}

// cryptoStatusResult is the status of §2.5 for an invoice and its receipts.
func cryptoStatusResult(
	ctx context.Context,
	config *CryptoPayConfig,
	intent *model.CryptoPaymentIntent,
	receipts []*model.CryptoPaymentReceipt,
	networkName string,
	now time.Time,
) *CryptoPaymentStatusResult {
	decimals := cryptoAssetDecimals(intent.Asset)
	plan, itemId := cryptoSplitItem(intent.Item)
	expiresAt := intent.ExpiresAt
	view := cryptoEvaluateIntent(intent, receipts, cryptoIntentPolicyFor(config, intent.Asset), now)
	result := &CryptoPaymentStatusResult{
		IntentId:                 intent.IntentId.String(),
		Asset:                    intent.Asset,
		Plan:                     plan,
		ItemId:                   itemId,
		Quantity:                 cryptoComputeQuantity(intent),
		Delivery:                 intent.Delivery,
		NetworkName:              networkName,
		Status:                   view.Status,
		ReviewReason:             cryptoBuyerReviewReason(view.ReviewReason),
		Amount:                   cryptoFormatAtomic(intent.AmountAtomic, decimals),
		AmountAtomic:             fmt.Sprintf("%d", intent.AmountAtomic),
		Received:                 cryptoFormatAtomic(view.ReceivedAtomic, decimals),
		ReceivedAtomic:           fmt.Sprintf("%d", view.ReceivedAtomic),
		Remaining:                cryptoFormatAtomic(view.RemainingAtomic, decimals),
		RemainingAtomic:          fmt.Sprintf("%d", view.RemainingAtomic),
		Excess:                   cryptoFormatAtomic(max(0, view.ReceivedAtomic-intent.AmountAtomic), decimals),
		ExcessAtomic:             fmt.Sprintf("%d", max(0, view.ReceivedAtomic-intent.AmountAtomic)),
		Network:                  cryptoAssetNetwork(intent.Asset),
		Confirmations:            view.Confirmations,
		ConfirmationsRequired:    cryptoConfirmationsRequired(config, intent.Asset),
		ExpiresAt:                &expiresAt,
		ConfirmationGraceSeconds: int(cryptoAssetConfirmationGrace(intent.Asset) / time.Second),
		CreditedAt:               intent.CreditedAt,
		RefundCode:               cryptoOpenRefundCode(intent),
	}
	switch view.Status {
	case CryptoPaymentStatusExpired:
		result.Error = &CryptoPaymentError{Code: PurchaseErrorCodeQuoteExpired, Message: "The quote expired with nothing received."}
	case CryptoPaymentStatusReview:
		if view.ReviewReason == model.CryptoReviewReasonUnderpaid || view.ReviewReason == model.CryptoReviewReasonLateUnderpaid {
			result.Error = &CryptoPaymentError{Code: PurchaseErrorCodeUnderpaid, Message: "The payment is short of the quote. Contact support."}
		}
	case CryptoPaymentStatusPaid:
		// a gift order's codes are on its cards (GET /pay/gift/cards.pdf); its
		// invoice's grant is only the first of them
		if intent.Delivery == model.CryptoDeliveryCode && intent.BalanceCodeId != nil && !cryptoGiftInvoice(intent) {
			result.BalanceCode = model.GetBalanceCodeSecretInConn(nil, ctx, *intent.BalanceCodeId)
		}
	}
	return result
}

// ----- requote -----

// CryptoPaymentRequote answers POST /pay/crypto/requote: a fresh quote for an
// invoice nothing was received for yet. XMR and ZEC get a new rate, amount and
// expiry for the same address (the old quote stays in the history); USDC's
// amount is already in dollars, so only its expiry moves.
func CryptoPaymentRequote(
	args *CryptoPaymentRequoteArgs,
	clientSession *session.ClientSession,
) (*CryptoPaymentIntentResult, error) {
	if !payDataCheckoutLimiter.allow(clientSession) {
		return cryptoIntentError(
			PurchaseErrorCodeRateLimited,
			"Too many payment attempts from this address. Try again in a minute.",
		), nil
	}
	ctx := clientSession.Ctx
	intent := cryptoLoadIntentForToken(ctx, args.IntentId, args.StatusToken)
	if intent == nil {
		return cryptoIntentError(PurchaseErrorCodeInvalidRequest, "Unknown invoice."), nil
	}
	config := cryptoPayConfigFunc()
	now := server.NowUtc()
	receipts := []*model.CryptoPaymentReceipt{}
	if intent.Asset != model.CryptoAssetUsdcSolana {
		receipts = model.GetCryptoPaymentReceiptsForIntent(ctx, intent.IntentId)
	}
	policy := cryptoIntentPolicyFor(config, intent.Asset)
	view := cryptoEvaluateIntent(intent, receipts, policy, now)
	if view.Status != CryptoPaymentStatusPending && view.Status != CryptoPaymentStatusExpired {
		return cryptoIntentError(PurchaseErrorCodeInvalidRequest, "This invoice can no longer be re-quoted."), nil
	}
	if intent.VoidedAt != nil {
		return cryptoIntentError(PurchaseErrorCodeInvalidRequest, "This invoice is closed."), nil
	}
	if cryptoRequoteInGrace(intent, policy, now) {
		return cryptoIntentError(PurchaseErrorCodeInvalidRequest, cryptoRequoteInGraceMessage(intent, policy)), nil
	}
	if !cryptoAssetEnabled(config, intent.Asset) {
		cryptoPayQuoteResults.WithLabelValues(intent.Asset, cryptoQuoteRefusedDisabled).Inc()
		return cryptoIntentError(PurchaseErrorCodeAssetUnavailable, cryptoAssetUnavailableMessage), nil
	}
	networkName := cryptoIntentNetworkName(ctx, intent)
	expiresAt := now.Add(cryptoAssetQuoteTtl(config, intent.Asset))

	if intent.Asset == model.CryptoAssetUsdcSolana {
		if intent.SolanaReference == nil || !model.ExtendSolanaCryptoPaymentIntent(ctx, intent.IntentId, *intent.SolanaReference, now, expiresAt) {
			return cryptoIntentError(PurchaseErrorCodeInvalidRequest, "This invoice can no longer be re-quoted."), nil
		}
	} else {
		if available, reason := cryptoAssetAvailable(ctx, config, intent.Asset); !available {
			cryptoPayQuoteResults.WithLabelValues(intent.Asset, reason).Inc()
			return cryptoIntentError(PurchaseErrorCodeAssetUnavailable, cryptoAssetUnavailableMessage), nil
		}
		rateQuote, reason := cryptoQuoteRate(ctx, config, intent.Asset)
		if rateQuote == nil {
			cryptoPayQuoteResults.WithLabelValues(intent.Asset, reason).Inc()
			return cryptoIntentError(PurchaseErrorCodeAssetUnavailable, cryptoAssetUnavailableMessage), nil
		}
		cryptoPayRateSpread.WithLabelValues(intent.Asset).Set(rateQuote.SpreadPercent)
		priceUsd := model.NanoCentsToUsd(intent.PriceUsdNanoCents)
		amountAtomic, ok := cryptoAssetQuoteAmountAtomic(intent.Asset, priceUsd, rateQuote.RateUsd, config.BufferPercentFor(intent.Asset))
		if !ok {
			cryptoPayQuoteResults.WithLabelValues(intent.Asset, cryptoQuoteRefusedBadAmount).Inc()
			return cryptoIntentError(PurchaseErrorCodeAssetUnavailable, cryptoAssetUnavailableMessage), nil
		}
		if !model.RequoteCryptoPaymentIntent(ctx, intent.IntentId, &model.CryptoPaymentQuote{
			QuotedAt:        now,
			AmountAtomic:    amountAtomic,
			RateUsd:         rateQuote.RateUsd,
			RateSourcesJson: cryptoRateSourcesJson(rateQuote),
			ExpiresAt:       expiresAt,
		}) {
			// a payment arrived or a credit landed since the status was read
			return cryptoIntentError(PurchaseErrorCodeInvalidRequest, "This invoice can no longer be re-quoted."), nil
		}
		cryptoPayQuoteResults.WithLabelValues(intent.Asset, "requoted").Inc()
	}

	requoted := model.GetCryptoPaymentIntent(ctx, intent.IntentId)
	if requoted == nil {
		return cryptoIntentError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage), nil
	}
	// the invoice keeps the choice it was made with: a requote neither makes
	// nor drops a refund code, whatever this caller shows
	if glog.V(1) {
		glog.Infof("[cryptopay]requoted invoice %s\n", intent.IntentId)
	}
	// the caller's own token: re-quoting does not change who may read it, nor
	// who reads its refund code (the creator only, as a status)
	result := cryptoIntentResult(ctx, config, requoted, strings.TrimSpace(args.StatusToken), networkName, now)
	if !cryptoCreatorToken(intent, args.StatusToken) {
		result = cryptoWithoutRefundCode(result)
	}
	return result, nil
}

// cryptoRequoteInGrace reports an invoice past its quote's expiry but within
// its coin's confirmation grace (Bitcoin's): a payment sent within the quote
// may still be unmined, and so unseen, and a new amount would be judged
// against it. Such an invoice is not re-quoted until the grace ends; a buyer
// who has not paid starts a new invoice, which has an address of its own
// (the open-invoice reuse ends at the expiry). Before the expiry a pending
// invoice is re-quoted as every coin's is, and a coin without a grace is
// never held.
func cryptoRequoteInGrace(intent *model.CryptoPaymentIntent, policy *cryptoIntentPolicy, now time.Time) bool {
	return 0 < policy.confirmationGrace && intent.ExpiresAt.Before(now) && !policy.onTimeUntil(intent).Before(now)
}

// cryptoRequoteInGraceMessage is the refusal of a re-quote in the grace.
func cryptoRequoteInGraceMessage(intent *model.CryptoPaymentIntent, policy *cryptoIntentPolicy) string {
	return fmt.Sprintf(
		"A payment sent before this quote expired may still be confirming, which can take up to %s, and it is credited at this quote's price. This invoice can be re-quoted from %s. To pay now, start a new invoice.",
		cryptoGraceHours(policy.confirmationGrace),
		policy.onTimeUntil(intent).UTC().Format(time.RFC3339),
	)
}

// ----- the state of an invoice (§2.5, ZCASH.md §4.10) -----

// cryptoIntentPolicy is what judging an invoice needs from the config.
type cryptoIntentPolicy struct {
	decimals            int
	shortfall           CryptoPayShortfallConfig
	creditConfirmations int64
	// how long past the quote's expiry a payment may first be seen and still
	// count as sent within it (cryptoAssetConfirmationGrace): Bitcoin's 3
	// hours, 0 for every other coin
	confirmationGrace time.Duration
}

func cryptoIntentPolicyFor(config *CryptoPayConfig, asset string) *cryptoIntentPolicy {
	policy := &cryptoIntentPolicy{
		decimals:            cryptoAssetDecimals(asset),
		shortfall:           config.Quote.Shortfall,
		creditConfirmations: 1,
		confirmationGrace:   cryptoAssetConfirmationGrace(asset),
	}
	if assetConfig := config.Asset(asset); assetConfig != nil && 0 < assetConfig.CreditConfirmations {
		policy.creditConfirmations = assetConfig.CreditConfirmations
	}
	return policy
}

// onTimeUntil is the last moment a payment to the invoice may first be seen
// and still count as sent within its quote: the quote's expiry, plus the
// coin's confirmation grace (Bitcoin's 3 hours, else none).
func (self *cryptoIntentPolicy) onTimeUntil(intent *model.CryptoPaymentIntent) time.Time {
	return intent.ExpiresAt.Add(self.confirmationGrace)
}

// What the scanner does with an invoice.
type cryptoIntentAction int

const (
	cryptoIntentActionNone cryptoIntentAction = iota
	// credit it (crypto_pay_credit.go) with CreditUsd and CreditReceipts
	cryptoIntentActionCredit
	// move ReviewReceipts to review with ActionReason
	cryptoIntentActionReview
)

// cryptoIntentView is an invoice judged at a moment: the status the buyer
// sees and what the scanner does about it.
type cryptoIntentView struct {
	Status          string
	ReviewReason    string
	ReceivedAtomic  int64
	RemainingAtomic int64
	Confirmations   int

	Action       cryptoIntentAction
	ActionReason string
	// the credit's USD value: the price on time, the receipts' first-seen
	// value capped at the price when late
	CreditUsd model.NanoCents
	Late      bool
	// the receipts that become credited, with each one's share of the value
	CreditReceipts  []model.CryptoPaymentReceiptKey
	ReceiptUsdValue map[model.CryptoPaymentReceiptKey]model.NanoCents
	// the receipts that go to review
	ReviewReceipts []model.CryptoPaymentReceiptKey
	// a late receipt has no first-seen rate yet, so the late payment cannot be
	// valued until the scanner records one
	NeedsRate bool
}

// cryptoReceiptCounts reports whether a receipt is part of what was paid
// toward an open invoice: in the mempool (unless the wallet flags it as a
// double spend: it counts once mined, mmm/ZCASH-CONTRACT.md §3.13.3) or a block, or
// held for an underpayment (a top-up can still make the invoice whole).
func cryptoReceiptCounts(receipt *model.CryptoPaymentReceipt) bool {
	switch receipt.State {
	case model.CryptoReceiptStateSeen:
		return receipt.ReviewReason != model.CryptoReviewReasonDoubleSpend
	case model.CryptoReceiptStateConfirmed:
		return true
	case model.CryptoReceiptStateReview:
		return receipt.ReviewReason == model.CryptoReviewReasonUnderpaid ||
			receipt.ReviewReason == model.CryptoReviewReasonLateUnderpaid
	}
	return false
}

// The review reasons only an operator clears, in the order the buyer is told
// about them when several apply: a credited payment that left the chain
// (its grant was ended), a credit that kept failing, a payment to a voided
// invoice, a second payment to a paid one.
var cryptoHeldReviewReasons = []string{
	model.CryptoReviewReasonOrphaned,
	model.CryptoReviewReasonCreditFailed,
	// held by the sanctions screen (crypto_pay_screen.go); the scanner lets
	// screening_unavailable through once a screen is clean
	model.CryptoReviewReasonSanctionsHold,
	model.CryptoReviewReasonScreeningUnavailable,
	// a TAO transfer shape the rail does not credit by itself, and a payment
	// to a shared deposit address that matches no invoice's amount
	model.CryptoReviewReasonTransferShape,
	model.CryptoReviewReasonAmountUnmatched,
	model.CryptoReviewReasonVoided,
	model.CryptoReviewReasonExtra,
	// a payment to an invoice never credited that the unlink passed, which no
	// longer knows its network
	model.CryptoReviewReasonUnlinked,
}

// Whether an invoice's credit has nowhere to go: one delivered to a network,
// never credited and past the unlink of such an invoice, 30 days after it was
// made, which forgot the network (RunCryptoPaymentUnlink), and a gift
// order's, whose order the unlink forgot in the same way. A code invoice still
// delivers: its buyer reads the code with the status token. A credited
// invoice never asks, whenever it was unlinked (once final, or 30 days on): a
// later payment to it is extra. A gift order's invoice that received a payment before its unlink was
// due is kept linked until the payment is resolved
// (model.UnlinkCryptoPaymentIntents), so it reaches this only with a payment
// first seen after the unlink.
func cryptoIntentUndeliverable(intent *model.CryptoPaymentIntent) bool {
	return intent.UnlinkedAt != nil && (intent.Delivery != model.CryptoDeliveryCode || cryptoGiftInvoice(intent))
}

// cryptoBuyerReviewReason is the review reason a buyer is shown: either
// sanctions screen hold reads "screening", whichever it is.
func cryptoBuyerReviewReason(reason string) string {
	switch reason {
	case model.CryptoReviewReasonSanctionsHold, model.CryptoReviewReasonScreeningUnavailable:
		return CryptoReviewReasonScreening
	}
	return reason
}

// cryptoReceiptHeld reports a receipt an operator holds: in review for a
// reason no payment can clear.
func cryptoReceiptHeld(receipt *model.CryptoPaymentReceipt) bool {
	return receipt.State == model.CryptoReceiptStateReview && slices.Contains(cryptoHeldReviewReasons, receipt.ReviewReason)
}

// Judges an invoice and its receipts at now. Pure: the status endpoint and
// the scanner share it, and the tests drive it directly.
//
// "The quote" below ends at expires_at plus the coin's confirmation grace
// (policy.onTimeUntil): Bitcoin's 3 hours, since its payments are first seen
// at their block, and none for every other coin. A receipt is on time when it
// was first seen by then. "Enough" is the amount, or the price, less the
// shortfall a payment is allowed (crypto_pay_shortfall.go).
//
//	credited                  paid (review/orphaned if a credited payment left the chain)
//	voided                    review/voided with anything received or held, else expired
//	held by an operator       review with the reason (orphaned: its credit was taken back
//	                          because the payment left the chain; credit_failed; extra)
//	nothing received          pending, or expired past the quote
//	received on time: enough  confirming until the payment is at credit depth, then credit at the price
//	past the quote, short     the late value at first-seen rates is enough for the price: credit
//	                          at that value capped at the price; else review (underpaid
//	                          when anything arrived on time, late_underpaid otherwise)
//	before the quote ends,    seen, with what remains to be sent
//	short
//	never credited, past      what the rows above would credit is review/unlinked
//	its 30-day unlink, to a   instead: the unlink forgot the network, so the credit
//	network                   has nowhere to go (a code invoice still credits; a gift
//	                          invoice with a payment is not unlinked until it is
//	                          resolved, so only a payment after the unlink lands here)
func cryptoEvaluateIntent(
	intent *model.CryptoPaymentIntent,
	receipts []*model.CryptoPaymentReceipt,
	policy *cryptoIntentPolicy,
	now time.Time,
) *cryptoIntentView {
	view := cryptoJudgeIntent(intent, receipts, policy, now)
	if view.Action == cryptoIntentActionCredit && cryptoIntentUndeliverable(intent) {
		view.Status = CryptoPaymentStatusReview
		view.ReviewReason = model.CryptoReviewReasonUnlinked
		view.RemainingAtomic = 0
		view.Action = cryptoIntentActionReview
		view.ActionReason = model.CryptoReviewReasonUnlinked
		view.ReviewReceipts = view.CreditReceipts
		view.CreditReceipts = nil
		view.CreditUsd = 0
		view.ReceiptUsdValue = map[model.CryptoPaymentReceiptKey]model.NanoCents{}
	}
	return view
}

// The table of cryptoEvaluateIntent but its last row: what the rules make of
// the invoice wherever its credit would go.
func cryptoJudgeIntent(
	intent *model.CryptoPaymentIntent,
	receipts []*model.CryptoPaymentReceipt,
	policy *cryptoIntentPolicy,
	now time.Time,
) *cryptoIntentView {
	view := &cryptoIntentView{ReceiptUsdValue: map[model.CryptoPaymentReceiptKey]model.NanoCents{}}

	if intent.Asset == model.CryptoAssetUsdcSolana {
		// Helius reports confirmed transfers only, and the Solana intent is
		// credited in one step: pending, paid or expired
		switch {
		case intent.CreditedAt != nil:
			view.Status = CryptoPaymentStatusPaid
			view.ReceivedAtomic = intent.AmountAtomic
			view.Confirmations = 1
		case intent.VoidedAt != nil || intent.ExpiresAt.Before(now):
			// a voided invoice is closed: a payment to it is recorded as an
			// unfulfilled Solana payment for an operator
			view.Status = CryptoPaymentStatusExpired
			view.RemainingAtomic = intent.AmountAtomic
		default:
			view.Status = CryptoPaymentStatusPending
			view.RemainingAtomic = intent.AmountAtomic
		}
		return view
	}

	if intent.CreditedAt != nil {
		view.Status = CryptoPaymentStatusPaid
		for _, receipt := range receipts {
			switch {
			case receipt.State == model.CryptoReceiptStateCredited:
				view.ReceivedAtomic += receipt.AmountAtomic
			case receipt.State == model.CryptoReceiptStateReview && receipt.ReviewReason == model.CryptoReviewReasonOrphaned:
				// the credited payment left the chain and its entitlement was
				// ended: the buyer must not see "paid"
				view.Status = CryptoPaymentStatusReview
				view.ReviewReason = model.CryptoReviewReasonOrphaned
			case (receipt.State == model.CryptoReceiptStateSeen || receipt.State == model.CryptoReceiptStateConfirmed) &&
				cryptoReceiptCounts(receipt):
				// a second payment to a paid invoice: never a second credit
				view.Action = cryptoIntentActionReview
				view.ActionReason = model.CryptoReviewReasonExtra
				view.ReviewReceipts = append(view.ReviewReceipts, receipt.Key())
			}
		}
		if view.Status == CryptoPaymentStatusPaid {
			view.Confirmations = int(policy.creditConfirmations)
			for _, receipt := range receipts {
				if receipt.State == model.CryptoReceiptStateCredited && receipt.Confirmations < view.Confirmations {
					view.Confirmations = receipt.Confirmations
				}
			}
		}
		return view
	}

	counted := []*model.CryptoPaymentReceipt{}
	held := []*model.CryptoPaymentReceipt{}
	for _, receipt := range receipts {
		switch {
		case cryptoReceiptCounts(receipt):
			counted = append(counted, receipt)
		case cryptoReceiptHeld(receipt):
			held = append(held, receipt)
		}
	}
	for _, receipt := range counted {
		view.ReceivedAtomic += receipt.AmountAtomic
	}
	for _, receipt := range held {
		view.ReceivedAtomic += receipt.AmountAtomic
	}

	if intent.VoidedAt != nil {
		// what was paid to a voided invoice is held for an operator, and stays
		// review/voided once the scanner has moved it there (mmm/ZCASH-CONTRACT.md
		// §3.13.12): a voided invoice is never credited
		view.RemainingAtomic = 0
		if 0 < len(counted)+len(held) {
			view.Status = CryptoPaymentStatusReview
			view.ReviewReason = model.CryptoReviewReasonVoided
			for _, receipt := range counted {
				view.ReviewReceipts = append(view.ReviewReceipts, receipt.Key())
			}
			if 0 < len(view.ReviewReceipts) {
				view.Action = cryptoIntentActionReview
				view.ActionReason = model.CryptoReviewReasonVoided
			}
		} else {
			view.Status = CryptoPaymentStatusExpired
		}
		return view
	}

	if 0 < len(held) {
		// an operator holds part of it: no credit and no new judgment until
		// they act (bringyourctl crypto credit)
		view.Status = CryptoPaymentStatusReview
		view.RemainingAtomic = 0
		for _, reason := range cryptoHeldReviewReasons {
			if slices.ContainsFunc(held, func(receipt *model.CryptoPaymentReceipt) bool { return receipt.ReviewReason == reason }) {
				view.ReviewReason = reason
				break
			}
		}
		return view
	}

	threshold := policy.shortfall.AcceptAtomic(intent.AmountAtomic, intent.PriceUsdNanoCents)
	// a Bitcoin payment sent before expires_at is first seen at its block: it
	// is on time while its block is within the confirmation grace, and the
	// invoice stays open until the grace ends (cryptoBitcoinConfirmationGrace)
	onTimeUntil := policy.onTimeUntil(intent)
	expired := onTimeUntil.Before(now)
	view.RemainingAtomic = max(0, intent.AmountAtomic-view.ReceivedAtomic)

	if len(counted) == 0 {
		if expired {
			view.Status = CryptoPaymentStatusExpired
		} else {
			view.Status = CryptoPaymentStatusPending
		}
		return view
	}

	onTime := []*model.CryptoPaymentReceipt{}
	var onTimeAtomic int64
	for _, receipt := range counted {
		if !receipt.FirstSeenAt.After(onTimeUntil) {
			onTime = append(onTime, receipt)
			onTimeAtomic += receipt.AmountAtomic
		}
	}

	if threshold <= onTimeAtomic {
		// paid in time: credit at the price once the receipts that make up
		// the payment are deep enough
		confirmations := cryptoCoveringConfirmations(onTime, func(receipt *model.CryptoPaymentReceipt) int64 {
			return receipt.AmountAtomic
		}, threshold)
		view.Confirmations = confirmations
		view.RemainingAtomic = 0
		if int64(confirmations) < policy.creditConfirmations {
			view.Status = CryptoPaymentStatusConfirming
			return view
		}
		view.Status = CryptoPaymentStatusConfirming
		view.Action = cryptoIntentActionCredit
		view.CreditUsd = intent.PriceUsdNanoCents
		for _, receipt := range counted {
			view.CreditReceipts = append(view.CreditReceipts, receipt.Key())
			view.ReceiptUsdValue[receipt.Key()] = cryptoOnTimeShareNanoCents(intent, receipt.AmountAtomic)
		}
		return view
	}

	if !expired {
		// short before the quote ends: the buyer can still top up
		view.Status = CryptoPaymentStatusSeen
		return view
	}

	// Past the quote and short of it on time. A late payment is valued at the
	// rate when it was first seen (late is not fraudulent); a receipt seen on
	// time keeps its share of the quoted price.
	values := map[model.CryptoPaymentReceiptKey]model.NanoCents{}
	var lateValue model.NanoCents
	for _, receipt := range counted {
		var value model.NanoCents
		if !receipt.FirstSeenAt.After(onTimeUntil) {
			value = cryptoOnTimeShareNanoCents(intent, receipt.AmountAtomic)
		} else {
			if receipt.FirstSeenRateUsd == nil {
				view.NeedsRate = true
				continue
			}
			value = cryptoAtomicUsdValueNanoCents(receipt.AmountAtomic, policy.decimals, *receipt.FirstSeenRateUsd)
		}
		values[receipt.Key()] = value
		lateValue += value
	}
	acceptValue := policy.shortfall.AcceptValueNanoCents(intent.PriceUsdNanoCents)
	if acceptValue <= lateValue && !view.NeedsRate {
		valued := []*model.CryptoPaymentReceipt{}
		for _, receipt := range counted {
			if _, ok := values[receipt.Key()]; ok {
				valued = append(valued, receipt)
			}
		}
		confirmations := cryptoCoveringConfirmations(valued, func(receipt *model.CryptoPaymentReceipt) int64 {
			return values[receipt.Key()]
		}, acceptValue)
		view.Confirmations = confirmations
		view.RemainingAtomic = 0
		view.Status = CryptoPaymentStatusConfirming
		view.Late = true
		if int64(confirmations) < policy.creditConfirmations {
			return view
		}
		view.Action = cryptoIntentActionCredit
		view.CreditUsd = min(lateValue, intent.PriceUsdNanoCents)
		for _, receipt := range counted {
			view.CreditReceipts = append(view.CreditReceipts, receipt.Key())
			view.ReceiptUsdValue[receipt.Key()] = values[receipt.Key()]
		}
		return view
	}
	if view.NeedsRate {
		// cannot value the late part yet; the scanner records its rate
		view.Status = CryptoPaymentStatusSeen
		return view
	}

	reason := model.CryptoReviewReasonLateUnderpaid
	if 0 < len(onTime) {
		reason = model.CryptoReviewReasonUnderpaid
	}
	view.Status = CryptoPaymentStatusReview
	view.ReviewReason = reason
	for _, receipt := range counted {
		if receipt.State != model.CryptoReceiptStateReview || receipt.ReviewReason != reason {
			view.ReviewReceipts = append(view.ReviewReceipts, receipt.Key())
		}
	}
	if 0 < len(view.ReviewReceipts) {
		view.Action = cryptoIntentActionReview
		view.ActionReason = reason
	}
	return view
}

// cryptoCoveringConfirmations is the confirmations a payment has: the lowest
// among the deepest receipts that together reach target (0 for the mempool).
func cryptoCoveringConfirmations(
	receipts []*model.CryptoPaymentReceipt,
	weight func(*model.CryptoPaymentReceipt) int64,
	target int64,
) int {
	sorted := slices.Clone(receipts)
	slices.SortStableFunc(sorted, func(a *model.CryptoPaymentReceipt, b *model.CryptoPaymentReceipt) int {
		// deepest first, then the first seen
		if a.Confirmations != b.Confirmations {
			return b.Confirmations - a.Confirmations
		}
		return a.FirstSeenAt.Compare(b.FirstSeenAt)
	})
	var total int64
	confirmations := 0
	for i, receipt := range sorted {
		if i == 0 || receipt.Confirmations < confirmations {
			confirmations = receipt.Confirmations
		}
		total += weight(receipt)
		if target <= total {
			break
		}
	}
	return confirmations
}

// cryptoOnTimeShareNanoCents is the share of the quoted price an on-time
// receipt carries: the price times its part of the quoted amount.
func cryptoOnTimeShareNanoCents(intent *model.CryptoPaymentIntent, amountAtomic int64) model.NanoCents {
	if intent.AmountAtomic <= 0 {
		return 0
	}
	share := new(big.Rat).SetFrac64(amountAtomic, intent.AmountAtomic)
	share.Mul(share, new(big.Rat).SetInt64(intent.PriceUsdNanoCents))
	floor := new(big.Int).Quo(share.Num(), share.Denom())
	if !floor.IsInt64() {
		return intent.PriceUsdNanoCents
	}
	return floor.Int64()
}
