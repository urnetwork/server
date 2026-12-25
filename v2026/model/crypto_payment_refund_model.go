package model

// Unlinked once credited and final (owner, 2026-12-10; decision 30,
// 2026-12-11: as clients update; decision 31: once final): a crypto payment
// whose client shows its buyer the refund code stops being linked to the
// account it paid for once it is credited and its chain is final
// (CryptoPaymentFinality), and only a refund hash is kept, a value the buyer
// presents to claim a refund that names no account. Every coin of the crypto
// rail and the USDC of the old Solana Pay endpoints. A client says that it
// shows the code with shows_refund_code, on the call that makes the invoice
// or intent; only a UI that displays the code may set it. The credit itself
// is as fast as before, and until the payment is final it stays linked, so a
// payment that leaves the chain still loses what it bought.
//
// The refund code. A crypto invoice, and a Solana Pay intent of the old
// endpoints, made with shows_refund_code gets a refund secret when it is
// made: 20 random bytes, which the buyer receives as its refund code
// (FormatCryptoRefundCode: "REFUND-" and the 32 base32 characters of the
// secret in groups of four) with the invoice, in the intent's answer and,
// while the payment is open, its status. The row keeps the secret until the
// unlink; nothing grants anything before the credit, so there is nothing a
// refund could find. An invoice keeps the choice it was made with: a
// requote, a status, or the reuse of an open invoice neither makes a secret
// nor drops one.
//
// Once final, the unlink (unlinkCryptoPaymentIntentInTx,
// unlinkSolanaPaymentIntentInTx) gives each thing the payment bought, a
// plan's renewal, a data pack's balance, a data code, a gift order's codes,
// an id derived from the secret (cryptoRefundPointer, an HMAC-SHA256 under the
// server's pepper), keeps the refund hash (CryptoRefundHash, another HMAC of
// the secret) on the payment, and forgets the secret. From then on the server
// holds no value that ties the payment, its address or its transaction to
// what it bought: the pepper alone derives neither the pointers nor the hash.
// The buyer's refund code derives both, so `bringyourctl crypto refund
// --refund-code` finds the payment by its hash and what it bought by its
// pointers, and nothing else; before the unlink it finds the payment by its
// secret.
//
// A payment with no secret, one whose client did not show the code (an older
// client), or made before refund codes, stays linked as before them: the
// unlink job unlinks it 30 days after its credit (UnlinkCryptoPaymentIntents,
// UnlinkSolanaPaymentIntents), with the old pointers keyed by the payment's
// own id (cryptoUnlinkPointer). Nothing in the database alone then ties it,
// the server's pepper does, and its refund finds what it bought by its
// invoice id or reference (`--intent`, `--reference`), linked or not.

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"strings"

	"github.com/urnetwork/server/v2026"
)

// The bytes of a refund secret: 160 bits, 32 base32 characters.
const cryptoRefundSecretBytes = 20

// The prefix of a refund code, so a buyer, support and the operator tools tell
// it apart from a balance code and a status token.
const CryptoRefundCodePrefix = "REFUND-"

// The characters of a refund code's groups.
const cryptoRefundCodeGroup = 4

var cryptoRefundEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewCryptoRefundSecret is a fresh refund secret.
func NewCryptoRefundSecret() []byte {
	secret := make([]byte, cryptoRefundSecretBytes)
	// crypto/rand.Read never fails as of go 1.24; a predictable secret would
	// let anyone claim a refund, so there is deliberately no fallback
	if _, err := rand.Read(secret); err != nil {
		panic(err)
	}
	return secret
}

// FormatCryptoRefundCode is the refund code of a secret, as the buyer receives it:
// the prefix and the secret in base32, in groups of four
// ("REFUND-ABCD-EFGH-..."). "" for no secret.
func FormatCryptoRefundCode(secret []byte) string {
	if len(secret) != cryptoRefundSecretBytes {
		return ""
	}
	text := cryptoRefundEncoding.EncodeToString(secret)
	groups := []string{}
	for start := 0; start < len(text); start += cryptoRefundCodeGroup {
		groups = append(groups, text[start:min(start+cryptoRefundCodeGroup, len(text))])
	}
	return CryptoRefundCodePrefix + strings.Join(groups, "-")
}

// ParseCryptoRefundCode is the secret of a refund code as a person may type
// it: any case, with or without the prefix, its dashes and spaces, or with
// spaces in place of the dashes. ok = false for anything that cannot be one.
func ParseCryptoRefundCode(code string) (secret []byte, ok bool) {
	text := strings.ReplaceAll(strings.Join(strings.Fields(strings.ToUpper(code)), ""), "-", "")
	// the prefix, however it was set off from the code: only a text one
	// prefix longer than a code, so a code that starts with its letters reads
	prefix := strings.TrimSuffix(CryptoRefundCodePrefix, "-")
	if len(text) == len(prefix)+cryptoRefundEncoding.EncodedLen(cryptoRefundSecretBytes) {
		var found bool
		text, found = strings.CutPrefix(text, prefix)
		if !found {
			return nil, false
		}
	}
	decoded, err := cryptoRefundEncoding.DecodeString(text)
	if err != nil || len(decoded) != cryptoRefundSecretBytes {
		return nil, false
	}
	return decoded, true
}

// cryptoRefundMac is HMAC-SHA256 under the server's pepper of the domain and
// the parts, each ended by a zero byte.
func cryptoRefundMac(domain string, parts ...[]byte) []byte {
	mac := hmac.New(sha256.New, passwordPepper())
	for _, part := range append([][]byte{[]byte(domain)}, parts...) {
		_, err := mac.Write(part)
		server.Raise(err)
		_, err = mac.Write([]byte{0})
		server.Raise(err)
	}
	return mac.Sum(nil)
}

// CryptoRefundHash is what a payment keeps of its refund secret once it is
// credited: a keyed hash, so the database alone does not confirm a guessed
// code, and a value that names no account. nil for no secret.
func CryptoRefundHash(secret []byte) []byte {
	if len(secret) == 0 {
		return nil
	}
	return cryptoRefundMac("urnetwork/crypto-refund-hash/v1", secret)
}

// cryptoRefundPointer is the id the unlink writes in place of a payment's own
// on one thing it bought, from the payment's refund secret: unlike the old
// pointer (cryptoUnlinkPointer, keyed by the payment's id), nothing the server
// keeps derives it.
func cryptoRefundPointer(purpose string, secret []byte) server.Id {
	var pointer server.Id
	copy(pointer[:], cryptoRefundMac("urnetwork/crypto-refund-pointer/v1", []byte(purpose), secret))
	return pointer
}

// CryptoUnlinkKeys names what one payment bought once it is unlinked: from its
// refund secret, or, for a payment with no refund code (its client did not
// show one, or it was made before them), from its own id (the old pointers).
type CryptoUnlinkKeys struct {
	// the payment's own id: an invoice's id, or an old endpoint's reference
	paymentId string
	// nil for a payment with no refund code
	secret []byte
}

// CryptoInvoiceUnlinkKeys are a crypto invoice's keys: from its refund secret
// (nil for an invoice with no refund code).
func CryptoInvoiceUnlinkKeys(intentId server.Id, secret []byte) *CryptoUnlinkKeys {
	return &CryptoUnlinkKeys{paymentId: intentId.String(), secret: cloneCryptoRefundSecret(secret)}
}

// SolanaPaymentUnlinkKeys are a payment of the old Solana Pay endpoints' keys,
// by its reference: from its refund secret (nil for an intent made before
// refund codes).
func SolanaPaymentUnlinkKeys(reference string, secret []byte) *CryptoUnlinkKeys {
	return &CryptoUnlinkKeys{paymentId: reference, secret: cloneCryptoRefundSecret(secret)}
}

// A copy of a refund secret, nil for none: an empty secret is no secret, so
// its keys are the old pointers and never an HMAC of nothing.
func cloneCryptoRefundSecret(secret []byte) []byte {
	if len(secret) == 0 {
		return nil
	}
	return bytes.Clone(secret)
}

// Whether the keys come from a refund secret.
func (self *CryptoUnlinkKeys) Refundable() bool {
	return self.secret != nil
}

func (self *CryptoUnlinkKeys) pointer(purpose string) server.Id {
	if self.secret != nil {
		return cryptoRefundPointer(purpose, self.secret)
	}
	return cryptoUnlinkPointer(purpose, self.paymentId)
}

// The transaction id of a crypto invoice's plan renewal once unlinked, with
// the SOL prefix for a SOL year (CryptoRenewalAsset).
func (self *CryptoUnlinkKeys) RenewalTransactionId(asset string) string {
	transactionId := self.pointer(cryptoUnlinkPointerRenewal).String()
	if asset == CryptoAssetSol {
		return CryptoUnlinkedSolTransactionPrefix + transactionId
	}
	return transactionId
}

// The purchase event of a crypto invoice's data code once unlinked.
func (self *CryptoUnlinkKeys) CodePurchaseEventId() string {
	return cryptoUnlinkedPurchasePrefix + self.pointer(cryptoUnlinkPointerCode).String()
}

// The purchase event base of the codes of the gift order a crypto invoice paid
// once unlinked.
func (self *CryptoUnlinkKeys) GiftPurchaseEventBase() string {
	return cryptoUnlinkedPurchasePrefix + self.pointer(cryptoUnlinkPointerGift).String()
}

// The purchase token of the data balance a crypto invoice delivered to a
// network once unlinked.
func (self *CryptoUnlinkKeys) BalancePurchaseToken() string {
	return cryptoUnlinkedPurchasePrefix + self.pointer(cryptoUnlinkPointerBalance).String()
}

// The transaction id of the renewal of a plan bought through POST
// /solana/payment-intent once unlinked.
func (self *CryptoUnlinkKeys) SolanaRenewalTransactionId() string {
	return self.pointer(solanaUnlinkPointerRenewal).String()
}

// The purchase token of the balance of a data pack bought through POST
// /pay/data/solana-intent once unlinked.
func (self *CryptoUnlinkKeys) SolanaDataPackPurchaseToken() string {
	return solanaDataPackUnlinkedPurchasePrefix + self.pointer(solanaUnlinkPointerBalance).String()
}
