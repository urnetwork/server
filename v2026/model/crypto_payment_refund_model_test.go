package model

// The refund code and the ids it derives (crypto_payment_refund_model.go).

import (
	"bytes"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A refund code reads back as its secret however a person types it: any case,
// with or without its prefix, its dashes or spaces. Anything else is no code.
func TestCryptoRefundCodeRoundTrip(t *testing.T) {
	secret := NewCryptoRefundSecret()
	if len(secret) != cryptoRefundSecretBytes || bytes.Equal(secret, NewCryptoRefundSecret()) {
		t.Fatal("a refund secret is 20 fresh random bytes")
	}
	code := FormatCryptoRefundCode(secret)
	if !strings.HasPrefix(code, CryptoRefundCodePrefix) || len(code) != len(CryptoRefundCodePrefix)+32+7 {
		t.Fatalf("refund code %q", code)
	}
	bare := strings.ReplaceAll(strings.TrimPrefix(code, CryptoRefundCodePrefix), "-", "")
	for _, typed := range []string{
		code,
		strings.ToLower(code),
		" " + code + "\n",
		bare,
		strings.ToLower(bare),
		strings.ReplaceAll(code, "-", " "),
		"refund " + strings.ToLower(bare),
		"\t" + strings.ReplaceAll(code, "-", "\u00a0") + "\r\n",
	} {
		parsed, ok := ParseCryptoRefundCode(typed)
		if !ok || !bytes.Equal(parsed, secret) {
			t.Fatalf("%q does not read back as its secret", typed)
		}
	}
	// a bare code that happens to start with the prefix's letters reads too
	lookalike, ok := ParseCryptoRefundCode("REFUND" + bare[6:])
	if !ok || FormatCryptoRefundCode(lookalike) != CryptoRefundCodePrefix+strings.Join([]string{"REFU", "ND" + bare[6:8], bare[8:12], bare[12:16], bare[16:20], bare[20:24], bare[24:28], bare[28:32]}, "-") {
		t.Fatal("a bare code that starts with REFUND does not read as itself")
	}
	for _, notACode := range []string{"", "REFUND-", code[:len(code)-1], code + "AB", "REFUND-11111111", strings.Repeat("0", 32), "REFUNX" + bare, "REFUND REFUND " + bare} {
		if _, ok := ParseCryptoRefundCode(notACode); ok {
			t.Fatalf("%q reads as a refund code", notACode)
		}
	}
	if FormatCryptoRefundCode(nil) != "" || CryptoRefundHash(nil) != nil {
		t.Fatal("no secret is no code and no hash")
	}
}

// The ids a refund secret derives are the server's to compute only with the
// secret: none is the old pointer of the payment's id, no two of one payment
// are equal, the hash the payment keeps is none of them, and another secret
// derives others.
func TestCryptoRefundKeysNeedTheSecret(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		intentId := server.NewId()
		secret := NewCryptoRefundSecret()
		refundable := CryptoInvoiceUnlinkKeys(intentId, secret)
		legacy := CryptoInvoiceUnlinkKeys(intentId, nil)
		other := CryptoInvoiceUnlinkKeys(intentId, NewCryptoRefundSecret())
		if !refundable.Refundable() || legacy.Refundable() {
			t.Fatal("only keys with a secret are refundable")
		}
		ids := func(keys *CryptoUnlinkKeys) []string {
			return []string{
				keys.RenewalTransactionId(CryptoAssetXmr),
				keys.CodePurchaseEventId(),
				keys.GiftPurchaseEventBase(),
				keys.BalancePurchaseToken(),
				keys.SolanaRenewalTransactionId(),
				keys.SolanaDataPackPurchaseToken(),
			}
		}
		// the old pointers stay what they were, keyed by the payment's id
		if legacy.RenewalTransactionId(CryptoAssetXmr) != CryptoPaymentUnlinkedRenewalTransactionId(CryptoAssetXmr, intentId) ||
			legacy.CodePurchaseEventId() != CryptoPaymentUnlinkedPurchaseEventId(intentId) ||
			legacy.GiftPurchaseEventBase() != CryptoPaymentUnlinkedGiftPurchaseEventBase(intentId) ||
			legacy.BalancePurchaseToken() != CryptoPaymentUnlinkedBalancePurchaseToken(intentId) {
			t.Fatal("the old pointers moved")
		}
		seen := map[string]bool{}
		for _, id := range append(append(ids(refundable), ids(legacy)...), ids(other)...) {
			if seen[id] {
				t.Fatalf("id %s derived twice", id)
			}
			seen[id] = true
		}
		hash := CryptoRefundHash(secret)
		if len(hash) != 32 || bytes.Equal(hash, CryptoRefundHash(NewCryptoRefundSecret())) {
			t.Fatal("the refund hash is a 32-byte keyed hash of its secret")
		}
		for _, id := range ids(refundable) {
			if strings.Contains(id, intentId.String()) || strings.Contains(strings.ReplaceAll(id, "-", ""), strings.ReplaceAll(server.Id(hash[:16]).String(), "-", "")) {
				t.Fatalf("id %s names the payment or its hash", id)
			}
		}
		// a SOL year keeps its coin
		if !strings.HasPrefix(refundable.RenewalTransactionId(CryptoAssetSol), CryptoUnlinkedSolTransactionPrefix) {
			t.Fatal("a SOL year's renewal lost its prefix")
		}
	})
}

// An empty refund secret is no secret: its keys are the payment's old
// pointers, keyed by its id, never an HMAC of nothing that no code could
// derive; it has no code and no hash; and the keys keep their own copy of a
// secret, so a caller that reuses its slice moves nothing.
func TestCryptoRefundEmptySecretIsNoSecret(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		intentId := server.NewId()
		empty := CryptoInvoiceUnlinkKeys(intentId, []byte{})
		legacy := CryptoInvoiceUnlinkKeys(intentId, nil)
		if empty.Refundable() {
			t.Fatal("keys of an empty secret are refundable")
		}
		if empty.RenewalTransactionId(CryptoAssetXmr) != legacy.RenewalTransactionId(CryptoAssetXmr) ||
			empty.CodePurchaseEventId() != legacy.CodePurchaseEventId() ||
			empty.GiftPurchaseEventBase() != legacy.GiftPurchaseEventBase() ||
			empty.BalancePurchaseToken() != legacy.BalancePurchaseToken() {
			t.Fatal("an empty secret derived other ids than the old pointers")
		}
		emptySolana := SolanaPaymentUnlinkKeys("SyntheticReference", []byte{})
		legacySolana := SolanaPaymentUnlinkKeys("SyntheticReference", nil)
		if emptySolana.Refundable() ||
			emptySolana.SolanaRenewalTransactionId() != legacySolana.SolanaRenewalTransactionId() ||
			emptySolana.SolanaDataPackPurchaseToken() != legacySolana.SolanaDataPackPurchaseToken() {
			t.Fatal("an old endpoint's empty secret derived other ids than its old pointers")
		}
		if FormatCryptoRefundCode([]byte{}) != "" || CryptoRefundHash([]byte{}) != nil {
			t.Fatal("an empty secret has a code or a hash")
		}

		secret := NewCryptoRefundSecret()
		keys := CryptoInvoiceUnlinkKeys(intentId, secret)
		before := keys.RenewalTransactionId(CryptoAssetXmr)
		for i := range secret {
			secret[i] = 0
		}
		if keys.RenewalTransactionId(CryptoAssetXmr) != before {
			t.Fatal("the keys follow their caller's slice")
		}
	})
}
