package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The sha256 (hex) of the next receiver, so a changed address changes here too
// and the address itself stays out of test data. Set with
// solanaNextReceiverAddress.
const solanaNextReceiverSha256 = "d96e730ffd632873dd96bfe6e08f88d2c616625545a6301eab52b86760f09e04"

// The gate of a release that changes the receiver: the next receiver is set, is
// a wallet's address, and is received at.
func TestSolanaNextReceiverIsSet(t *testing.T) {
	if !slices.Contains(solanaReceiverAddresses, solanaNextReceiverAddress) {
		t.Fatalf("%q is no wallet address: set solanaNextReceiverAddress before this lands", solanaNextReceiverAddress)
	}
	sum := sha256.Sum256([]byte(solanaNextReceiverAddress))
	connect.AssertEqual(t, hex.EncodeToString(sum[:]), solanaNextReceiverSha256)
	// the two that stay and the next one, each once
	connect.AssertEqual(t, len(solanaReceiverAddresses), 3)
	// it counts already, so a payment to a quote that names it is never early,
	// and the two that stay always did
	startTime, ok := solanaReleasedStartTimes[solanaNextReceiverAddress]
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, startTime.After(server.NowUtc()), false)
	connect.AssertEqual(t, len(solanaReleasedStartTimes), 1)
}

// Lets a receiver count from startTime for the test.
func solanaTestStartTime(t testing.TB, receiver string, startTime time.Time) {
	previousStartTimes := solanaReceiverStartTimes
	t.Cleanup(func() { solanaReceiverStartTimes = previousStartTimes })
	solanaReceiverStartTimes = map[string]time.Time{receiver: startTime}
}

// A transfer from before its receiver's start is no payment: not credited, even
// when it fits an open quote to the micro-USDC, and not recorded. From the
// start on it is one, and so is one whose time is not known. A receiver without
// a start always counted.
func TestSolanaReceiverCountsFromItsStart(t *testing.T) {
	startTime := solanaMemolessQuoteTime.Add(10 * time.Minute)
	solanaTestReceivers(t, solanaTestRotatedReceiver, solanaTestMerchant)
	solanaTestStartTime(t, solanaTestRotatedReceiver, startTime)

	decide := func(receiver string, amountUsd float64, sentAt time.Time) solanaPaymentAction {
		lookups := &solanaFakePaymentLookups{
			intents: []*model.SolanaPaymentIntent{solanaMemolessIntent("start-ref", server.NewId(), 40.004317)},
		}
		payment := solanaMemolessPayment("sig-start", receiver, amountUsd, sentAt)
		if sentAt.IsZero() {
			payment.Timestamp = 0
		}
		return solanaDecidePayment(payment, lookups).action
	}
	for _, c := range []struct {
		name      string
		receiver  string
		amountUsd float64
		sentAt    time.Time
		action    solanaPaymentAction
	}{
		{"an open quote's amount, a second early", solanaTestRotatedReceiver, 40.004317, startTime.Add(-time.Second), solanaPaymentActionSkip},
		{"another amount, a second early", solanaTestRotatedReceiver, 1500, startTime.Add(-time.Second), solanaPaymentActionSkip},
		{"an open quote's amount at the start", solanaTestRotatedReceiver, 40.004317, startTime, solanaPaymentActionCredit},
		{"another amount at the start", solanaTestRotatedReceiver, 1500, startTime, solanaPaymentActionRecord},
		{"another amount, its time not known", solanaTestRotatedReceiver, 1500, time.Time{}, solanaPaymentActionRecord},
		{"a receiver without a start", solanaTestMerchant, 40.004317, startTime.Add(-time.Second), solanaPaymentActionCredit},
	} {
		if action := decide(c.receiver, c.amountUsd, c.sentAt); action != c.action {
			t.Errorf("%s: action %d, not %d", c.name, action, c.action)
		}
	}
}

// The receiver leg reads a new receiver's history back to its sweep start. What
// arrived before the receiver's own start is passed over for good: nothing is
// recorded or credited, and the cursor moves on. The first payment after the
// start is recorded.
func TestSolanaReceiverLegPassesTransfersFromBeforeTheStart(t *testing.T) {
	test := newSolanaReceiverLegTest(t)
	solanaTestStartTime(t, solanaReceiverTestReceiver, solanaReceiverTestNow.Add(-3*time.Hour))
	before := test.payment("before", 1, 4*time.Hour, 1_500_000_000)
	test.history(before)
	reconcileSolanaReceivers(test.run(false))
	connect.AssertEqual(t, len(test.records), 0)
	connect.AssertEqual(t, len(test.credits), 0)
	connect.AssertEqual(t, test.cursorSignature(), "before")

	test.history(test.payment("after", 2, 2*time.Hour, 40_000_000), before)
	reconcileSolanaReceivers(test.run(false))
	connect.AssertEqual(t, len(test.records), 1)
	connect.AssertEqual(t, test.records[0].TxSignature, "after")
	connect.AssertEqual(t, len(test.credits), 0)
}

// Address-poisoning dust that names no intent is not recorded, so nothing
// reports it. A payment a few cents short of the smallest quote is no dust: it
// is recorded, so support can find it.
func TestSolanaDustIsNotRecorded(t *testing.T) {
	dustUsd := DefaultSolanaReceiverSweepSettings().DustUsd
	for _, c := range []struct {
		amountUsd float64
		action    solanaPaymentAction
	}{
		{0.001, solanaPaymentActionSkip},
		{dustUsd - 0.000001, solanaPaymentActionSkip},
		{dustUsd, solanaPaymentActionRecord},
		{0.48, solanaPaymentActionRecord},
	} {
		payment := solanaMemolessPayment("sig-dust", solanaReceiverAddresses[0], c.amountUsd, solanaMemolessQuoteTime)
		if decision := solanaDecidePayment(payment, &solanaFakePaymentLookups{}); decision.action != c.action {
			t.Errorf("%f USDC: action %d, not %d", c.amountUsd, decision.action, c.action)
		}
	}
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
