package controller

// checkout.session.completed of a Team's checkout. Its lines are the Team's prices, whose products
// are no sku of stripe.yml, and Stripe delivers an event it got no 200 for again and again. The
// Stripe API is a fake that lists such a line for every session.

import (
	"maps"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The session as the event has it once the first period is paid, with the metadata TeamCheckout
// gives it.
func testTeamCheckoutCompleted(networkId server.Id) map[string]any {
	return map[string]any{
		"id":                  "cs_test_synthetic_team",
		"object":              "checkout.session",
		"mode":                "subscription",
		"status":              "complete",
		"payment_status":      "paid",
		"amount_total":        6000,
		"currency":            "usd",
		"client_reference_id": networkId.String(),
		"customer":            "cus_synthetic_team",
		"customer_details":    map[string]any{"email": "buyer@example.invalid"},
		"subscription":        "sub_synthetic_team",
		"invoice":             "in_synthetic_team",
		"payment_intent":      nil,
		"metadata": map[string]any{
			stripeMetadataTeam:      stripeTeamMark,
			stripeMetadataTeamTerm:  TeamTermMonth,
			stripeMetadataTeamSeats: "3",
		},
	}
}

func TestTeamCheckoutCompletedIsAnswered(t *testing.T) {
	api := newStripeCheckoutPaymentTestApi(t, false)
	stripeTestUnpaidCheckouts(t)
	// the skus of a deployment, none of them the Team's product
	stripeSkusFunc = func() map[string]*Sku {
		return map[string]*Sku{"prod_synthetic_pro": {Supporter: true}}
	}
	networkId := server.NewId()
	clientSession := session.Testing_CreateClientSession(t.Context(), nil)

	// the event as it comes, delivered again, and once more for a bank debit that cleared later
	completed := testTeamCheckoutCompleted(networkId)
	for _, eventType := range []string{"checkout.session.completed", "checkout.session.async_payment_succeeded"} {
		event := stripeWebhookEvent(t, eventType, completed)
		for delivery := range 3 {
			if result, err := StripeWebhook(event, clientSession); err != nil || result == nil {
				t.Fatalf("%s, delivery %d: %+v, %v", eventType, delivery, result, err)
			}
		}
	}
	if reads := api.reads(); reads != 0 {
		t.Fatalf("the lines of a Team's checkout were read %d times", reads)
	}

	// anything else with an unknown product still fails, at each delivery
	other := func(change func(checkout map[string]any)) map[string]any {
		checkout := maps.Clone(completed)
		change(checkout)
		return checkout
	}
	for name, checkout := range map[string]map[string]any{
		"no metadata":     other(func(checkout map[string]any) { delete(checkout, "metadata") }),
		"another mark":    other(func(checkout map[string]any) { checkout["metadata"] = map[string]any{stripeMetadataTeam: "0"} }),
		"no subscription": other(func(checkout map[string]any) { checkout["subscription"] = nil }),
	} {
		event := stripeWebhookEvent(t, "checkout.session.completed", checkout)
		for range 2 {
			if _, err := StripeWebhook(event, clientSession); err == nil || !strings.Contains(err.Error(), "sku not found") {
				t.Fatalf("%s: a product we don't know is answered %v", name, err)
			}
		}
	}
}
