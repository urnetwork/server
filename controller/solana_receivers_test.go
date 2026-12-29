package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The sha256 (hex) of the next receiver, so a changed address changes here too
// and the address itself stays out of test data. Set with
// solanaNextReceiverAddress.
const solanaNextReceiverSha256 = "PUT-ITS-SHA256-HERE"

// The gate of a release that changes the receiver: the next receiver is set, is
// a wallet's address, and is received at. It fails while the placeholder
// stands.
func TestSolanaNextReceiverIsSet(t *testing.T) {
	if !slices.Contains(solanaReceiverAddresses, solanaNextReceiverAddress) {
		t.Fatalf("%q is no wallet address: set solanaNextReceiverAddress before this lands", solanaNextReceiverAddress)
	}
	sum := sha256.Sum256([]byte(solanaNextReceiverAddress))
	connect.AssertEqual(t, hex.EncodeToString(sum[:]), solanaNextReceiverSha256)
	// the two that stay and the next one, each once
	connect.AssertEqual(t, len(solanaReceiverAddresses), 3)
}

// A payment to any receiver is credited, whichever one is quoted.
func TestSolanaEveryReceiverIsCredited(t *testing.T) {
	for _, receiver := range solanaReceiverAddresses {
		lookups := &solanaFakePaymentLookups{
			intents: []*model.SolanaPaymentIntent{solanaMemolessIntent("receiver-ref", server.NewId(), 40.004317)},
		}
		payment := solanaMemolessPayment("sig-receiver", receiver, 40.004317, solanaMemolessQuoteTime.Add(10*time.Minute))
		if decision := solanaDecidePayment(payment, lookups); decision.action != solanaPaymentActionCredit {
			t.Errorf("a payment to %s is not credited: action=%d message=%q", receiver, decision.action, decision.skipMessage)
		}
	}
}

// Only wallet addresses are received at: a placeholder, a cut address and a
// token account are left out, and so is a second listing, so none of them is
// ever quoted, even listed first.
func TestSolanaWalletAddressesLeavesOutWhatIsNoWallet(t *testing.T) {
	addresses := solanaWalletAddresses(
		"PUT-THE-NEXT-RECEIVER-HERE",
		"",
		solanaTestRotatedReceiver[1:],
		solanaTestMerchantUsdcAccount,
		solanaTestMerchant,
		solanaTestMerchant,
	)
	connect.AssertEqual(t, addresses, []string{solanaTestMerchant})
}
