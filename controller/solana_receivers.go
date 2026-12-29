package controller

// Where a Solana Pay payment goes: the wallet addresses USDC is received at.
// The webhook, the status reads and the reconcile credit a USDC transfer to
// any of them; the first is the one every intent path quotes
// (solanaPaymentRecipient). Clients pay the address the quote names and keep
// none of their own.
//
// Changing the receiver takes two releases, so that no server still running
// the release before sees a payment to an address it does not know:
//
//  1. the new address is listed after the quoted one: every server credits a
//     payment to it, and nothing quotes it yet;
//  2. the new address is listed first. The one before stays listed: quotes made
//     before the change, saved addresses and old apps still pay it.
//
// Outside this file a new address also needs its place in the Helius webhook's
// address list, before the second release, or its payments are credited only by
// the status reads and the hourly reconcile; and a USDC token account on the
// chain, which its first transfer makes: the transfer built for a browser
// wallet (solana_payment_transaction.go) does not make one.
//
// A receiver counts from its start (solanaReceiverStartTimes): a transfer to it
// from before then is no payment, so nothing credits, records or reports it,
// whichever path reads it.

import (
	"slices"
	"time"

	"github.com/solana-foundation/solana-go/v2"
)

// The receiver that takes over from the one quoted now. PUT THE ADDRESS HERE,
// copied and never typed: the form has no checksum. Until it is a wallet's
// address, nothing is quoted to it or credited from it
// (solanaWalletAddresses), and TestSolanaNextReceiverIsSet fails.
const solanaNextReceiverAddress = "PUT-THE-NEXT-RECEIVER-HERE"

// Replaceable only by tests.
var solanaReceiverAddresses = solanaWalletAddresses(
	solanaNextReceiverAddress,
	"4Fj9RCwJqHLdLNK28DwWHunHqWapxKbbzeYZLmreSYCM", // quoted before, and still paid
	"74UNdYRpvakSABaYHSZMQNaXBVtA6eY9Nt8chcqocKe7", // deprecating this
)

// When a receiver starts to count; one without a start always did. Never after
// the release that quotes it: a payment from before the start is not seen.
// Replaceable only by tests.
var solanaReceiverStartTimes = map[string]time.Time{
	solanaNextReceiverAddress: time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC),
}

// Whether a transfer to address in a transaction of this time is one to us. A
// transaction without a time counts: no payment is left out for want of one.
func solanaReceives(address string, transaction *SolanaTransaction) bool {
	if !slices.Contains(solanaReceiverAddresses, address) {
		return false
	}
	startTime, ok := solanaReceiverStartTimes[address]
	return !ok || transaction.Timestamp == 0 || !time.Unix(transaction.Timestamp, 0).Before(startTime)
}

// The receiver a client is told to pay: the one every intent result names
// (SolanaPaymentIntentResult.Recipient, PayDataSolanaIntentResult.Recipient)
// and the one the browser-wallet transfer pays (CreateSolanaPaymentTransaction).
func solanaPaymentRecipient() string {
	return solanaReceiverAddresses[0]
}

// The addresses that are a wallet's, in order, each once. What is left out
// cannot hold a payment for us: a placeholder, a slip that is no key, and a
// token account or another program's address, which has no key of its own.
func solanaWalletAddresses(addresses ...string) []string {
	walletAddresses := []string{}
	for _, address := range addresses {
		key, err := solana.PublicKeyFromBase58(address)
		if err != nil || !key.IsOnCurve() || slices.Contains(walletAddresses, address) {
			continue
		}
		walletAddresses = append(walletAddresses, address)
	}
	return walletAddresses
}
