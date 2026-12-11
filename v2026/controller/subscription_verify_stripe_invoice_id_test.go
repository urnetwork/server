package controller

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The card purchase report's answer names the invoice the purchase stands on
// (invoice_id), so the app's purchase events can carry the id the
// stripe_invoice ledger and the renewals key the credit on. The answer named
// only a status, and the app knew only the checkout session (cs_) or the
// payment sheet's subscription (sub_), which neither ledger stores: a card
// purchase's events joined no ledger row.
func TestVerifyStripeCheckoutAnswerNamesTheInvoice(t *testing.T) {
	env := newStripeVerifyTestEnv(t)
	networkId := server.NewId()
	clientSession := stripeVerifyTestSession(networkId)

	// the invoice_id of the JSON the app reads, "" for none
	answeredInvoiceId := func(name string, args *VerifyStripeCheckoutArgs, status string) string {
		t.Helper()
		result, err := VerifyStripeCheckout(args, clientSession)
		requireVerifyStatus(t, name, result, err, status)
		data, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		var answer map[string]any
		if err := json.Unmarshal(data, &answer); err != nil {
			t.Fatal(err)
		}
		invoiceId, _ := answer["invoice_id"].(string)
		return invoiceId
	}

	// a checkout: credited by the report, then already credited
	env.setProCheckout("cs_test_named", networkId, "complete", "in_named")
	env.setInvoice("in_named", networkId, "paid", 400, "")
	connect.AssertEqual(t, "in_named", answeredInvoiceId("credited checkout", &VerifyStripeCheckoutArgs{SessionId: "cs_test_named"}, VerifyPurchaseStatusCredited))
	connect.AssertEqual(t, "in_named", answeredInvoiceId("checkout reported again", &VerifyStripeCheckoutArgs{SessionId: "cs_test_named"}, VerifyPurchaseStatusAlreadyCredited))

	// a checkout whose session names its subscription only: the
	// subscription's latest invoice
	env.setProCheckout("cs_test_by_subscription", networkId, "complete", "")
	env.subscriptions["sub_verify"] = map[string]any{
		"id":             "sub_verify",
		"object":         "subscription",
		"status":         "active",
		"customer":       "cus_verify",
		"metadata":       map[string]any{"network_id": networkId.String()},
		"latest_invoice": "in_by_subscription",
	}
	env.setInvoice("in_by_subscription", networkId, "paid", 400, "")
	connect.AssertEqual(t, "in_by_subscription", answeredInvoiceId("checkout by its subscription", &VerifyStripeCheckoutArgs{SessionId: "cs_test_by_subscription"}, VerifyPurchaseStatusCredited))

	// a checkout whose invoice Stripe is still taking: the invoice it will be
	env.setProCheckout("cs_test_open_invoice", networkId, "complete", "in_open")
	env.setInvoice("in_open", networkId, "open", 400, "")
	connect.AssertEqual(t, "in_open", answeredInvoiceId("open invoice", &VerifyStripeCheckoutArgs{SessionId: "cs_test_open_invoice"}, VerifyPurchaseStatusPending))

	// the payment sheet's subscription: its first invoice
	env.setPaymentSheetSubscription("sub_named", networkId, "active", "pending", "pm_card", "in_sheet")
	env.setInvoice("in_sheet", networkId, "paid", 500, "")
	connect.AssertEqual(t, "in_sheet", answeredInvoiceId("credited sheet", &VerifyStripeCheckoutArgs{SubscriptionId: "sub_named"}, VerifyPurchaseStatusCredited))

	// the sheet's trial: held until its card is attached, then credited
	env.setPaymentSheetSubscription("sub_trial_named", networkId, "trialing", "pending", "", "in_trial_named")
	env.setInvoice("in_trial_named", networkId, "paid", 0, "")
	connect.AssertEqual(t, "in_trial_named", answeredInvoiceId("trial without a card", &VerifyStripeCheckoutArgs{SubscriptionId: "sub_trial_named"}, VerifyPurchaseStatusPending))
	env.setPaymentSheetSubscription("sub_trial_named", networkId, "trialing", "pending", "pm_card", "in_trial_named")
	env.heldInvoices["cus_sheet"] = "in_trial_named"
	connect.AssertEqual(t, "in_trial_named", answeredInvoiceId("trial with a card", &VerifyStripeCheckoutArgs{SubscriptionId: "sub_trial_named"}, VerifyPurchaseStatusCredited))

	// never an invoice of another network's purchase
	otherNetworkId := server.NewId()
	env.setProCheckout("cs_test_elsewhere", networkId, "complete", "in_elsewhere")
	env.setInvoice("in_elsewhere", networkId, "paid", 400, "")
	env.ledger["in_elsewhere"] = otherNetworkId
	connect.AssertEqual(t, "", answeredInvoiceId("invoice credited elsewhere", &VerifyStripeCheckoutArgs{SessionId: "cs_test_elsewhere"}, VerifyPurchaseStatusWrongNetwork))
	env.setPaymentSheetSubscription("sub_elsewhere", otherNetworkId, "active", "attached", "pm_card", "in_other_sheet")
	connect.AssertEqual(t, "", answeredInvoiceId("another network's sheet", &VerifyStripeCheckoutArgs{SubscriptionId: "sub_elsewhere"}, VerifyPurchaseStatusWrongNetwork))

	// nor one no credit comes from: a void invoice, a canceled sheet never
	// credited
	env.setProCheckout("cs_test_void_named", networkId, "complete", "in_void_named")
	env.setInvoice("in_void_named", networkId, "void", 400, "")
	connect.AssertEqual(t, "", answeredInvoiceId("void invoice", &VerifyStripeCheckoutArgs{SessionId: "cs_test_void_named"}, VerifyPurchaseStatusInvalid))
	env.setPaymentSheetSubscription("sub_canceled_named", networkId, "canceled", "attached", "pm_card", "in_canceled_named")
	connect.AssertEqual(t, "", answeredInvoiceId("canceled sheet", &VerifyStripeCheckoutArgs{SubscriptionId: "sub_canceled_named"}, VerifyPurchaseStatusInvalid))

	// a data pack's checkout has no invoice
	env.sessions["cs_test_data_named"] = map[string]any{
		"id":                  "cs_test_data_named",
		"object":              "checkout.session",
		"mode":                "payment",
		"status":              "complete",
		"payment_status":      "paid",
		"client_reference_id": networkId.String(),
		"amount_total":        500,
		"payment_intent":      "pi_data_named",
		"created":             stripeVerifyTestNow.Add(-time.Minute).Unix(),
	}
	connect.AssertEqual(t, "", answeredInvoiceId("data pack", &VerifyStripeCheckoutArgs{SessionId: "cs_test_data_named"}, VerifyPurchaseStatusCredited))
}
