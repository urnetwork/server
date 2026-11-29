package controller

// Root-cause tests of a data pack paid with Pix (owner, 2026-11-28), through
// the public webhook and the balance-code ledger. A Pix checkout completes
// unpaid, so nothing lands until the Pix clears; the data lands once when it
// does, however often Stripe delivers each event; and a Pix that expires
// unpaid lands nothing and is recorded once for support. Each way a data pack
// is bought: signed in, for a named network, and as a code by email. The
// hermetic counterparts are in subscription_stripe_checkout_pix_test.go. Needs
// the test database and redis (server.DefaultTestEnv), and pro.yml for the
// data codes' duration.

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The code a data purchase's message carries, and whether the message is the
// one its destination gets: "it is on your network" for a named network, the
// code otherwise.
func stripePixTestMessageCode(t testing.TB, destination stripePixTestDestination, send outboxTestSend) string {
	t.Helper()
	if send.userAuth != "buyer@example.invalid" {
		t.Fatalf("%s: a message went to %s, want the buyer", destination, send.userAuth)
	}
	switch template := send.template.(type) {
	case *SubscriptionDataAppliedTemplate:
		if destination != stripePixTestNamedNetwork || template.BalanceByteCount != model.Tib {
			t.Fatalf("%s: sent the applied note %+v", destination, template)
		}
		return template.Secret
	case *SubscriptionTransferBalanceCodeTemplate:
		if destination == stripePixTestNamedNetwork || template.BalanceByteCount != model.Tib {
			t.Fatalf("%s: sent the code %+v", destination, template)
		}
		return template.Secret
	}
	t.Fatalf("%s: sent %T", destination, send.template)
	return ""
}

func TestStripePixDataPackLandsOnceThePixClears(t *testing.T) {
	skipWithoutProYml(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		newStripeCheckoutPaymentTestApi(t, true)
		messages := newOutboxTestSender()
		previousSender := GetAWSMessageSender()
		SetMessageSender(messages)
		defer SetMessageSender(previousSender)
		clientSession := session.Testing_CreateClientSession(ctx, nil)

		for _, destination := range stripePixTestDestinations {
			slug := strings.ReplaceAll(string(destination), " ", "_")
			networkId := server.NewId()
			testingCreatePaymentNetworkRow(ctx, networkId)
			deliver := func(eventType string, sessionId string, paymentStatus string, networkId server.Id) {
				t.Helper()
				result, err := StripeWebhook(stripeWebhookEvent(t, eventType, stripePixTestSession(sessionId, paymentStatus, destination, networkId)), clientSession)
				if err != nil || result == nil || result.Error != nil {
					t.Fatalf("%s: %s %s (%s): %+v %v", destination, eventType, sessionId, paymentStatus, result, err)
				}
			}
			landed := func(sessionId string, networkId server.Id) (codeId *server.Id, balanceCount int) {
				if id, err := model.GetBalanceCodeIdForPurchaseEventId(ctx, sessionId); err == nil {
					codeId = &id
				}
				return codeId, len(model.GetActiveTransferBalances(ctx, networkId))
			}
			sentBefore := len(messages.sent())

			paidSession := "cs_synthetic_pix_db_paid_" + slug
			// the buyer has the QR code: the checkout is complete, the Pix not paid
			deliver("checkout.session.completed", paidSession, "unpaid", networkId)
			if codeId, balanceCount := landed(paidSession, networkId); codeId != nil || balanceCount != 0 {
				t.Fatalf("%s: an unpaid Pix checkout landed data (code %v, %d balances)", destination, codeId, balanceCount)
			}
			if sends := len(messages.sent()) - sentBefore; sends != 0 {
				t.Fatalf("%s: an unpaid Pix checkout sent %d messages", destination, sends)
			}

			// the bank confirms the Pix
			deliver("checkout.session.async_payment_succeeded", paidSession, "paid", networkId)
			codeId, balanceCount := landed(paidSession, networkId)
			if codeId == nil {
				t.Fatalf("%s: the paid Pix made no code", destination)
			}
			wantBalances := 1
			if destination == stripePixTestEmailedCode {
				// the code waits in the buyer's email
				wantBalances = 0
			}
			if balanceCount != wantBalances {
				t.Fatalf("%s: the paid Pix landed %d balances, want %d", destination, balanceCount, wantBalances)
			}
			sends := messages.sent()[sentBefore:]
			if len(sends) != 1 {
				t.Fatalf("%s: the paid Pix sent %d messages, want 1", destination, len(sends))
			}
			secret := stripePixTestMessageCode(t, destination, sends[0])

			// Stripe delivers both events again
			for range 2 {
				deliver("checkout.session.async_payment_succeeded", paidSession, "paid", networkId)
				deliver("checkout.session.completed", paidSession, "unpaid", networkId)
			}
			replayedCodeId, replayedBalanceCount := landed(paidSession, networkId)
			if replayedCodeId == nil || *replayedCodeId != *codeId || replayedBalanceCount != wantBalances {
				t.Fatalf("%s: redeliveries landed more (code %v then %v, %d balances)", destination, codeId, replayedCodeId, replayedBalanceCount)
			}
			// a redelivered payment re-sends its one code, never a second
			for _, send := range messages.sent()[sentBefore:] {
				if stripePixTestMessageCode(t, destination, send) != secret {
					t.Fatalf("%s: a redelivery sent a different code", destination)
				}
			}

			// a Pix whose QR code expired unpaid, its failure delivered three times
			expiredNetworkId := server.NewId()
			testingCreatePaymentNetworkRow(ctx, expiredNetworkId)
			expiredSession := "cs_synthetic_pix_db_expired_" + slug
			sentBefore = len(messages.sent())
			deliver("checkout.session.completed", expiredSession, "unpaid", expiredNetworkId)
			for range 3 {
				deliver("checkout.session.async_payment_failed", expiredSession, "unpaid", expiredNetworkId)
			}
			if codeId, balanceCount := landed(expiredSession, expiredNetworkId); codeId != nil || balanceCount != 0 {
				t.Fatalf("%s: an expired Pix landed data (code %v, %d balances)", destination, codeId, balanceCount)
			}
			if records := countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, "payment_failed", expiredSession); records != 1 {
				t.Fatalf("%s: the expired Pix must be recorded once, got %d records", destination, records)
			}
			if sends := len(messages.sent()) - sentBefore; sends != 0 {
				t.Fatalf("%s: an expired Pix sent %d messages", destination, sends)
			}
		}
	})
}
