package controller

// What a refusal of a Team's seats at Stripe prints (teamSeatStripeBackend).

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A declined card's refusal names its payer. Neither the error that a seat route logs nor stripe-go's own log holds any
// of it, and the order is still found declined.
func TestTeamSeatRefusalPrintsNothingOfThePayer(t *testing.T) {
	stripeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Request-Id", "req_synthetic")
		w.WriteHeader(http.StatusPaymentRequired)
		fmt.Fprint(w, `{"error":{"type":"card_error","code":"card_declined","message":"the card of Synthetic Payer",
			"payment_method":{"id":"pm_synthetic","billing_details":{"name":"Synthetic Payer","email":"payer@customer.example"},"card":{"last4":"4242"}}}}`)
	}))
	defer stripeServer.Close()
	log := &testStripeLog{}
	previousBackend, previousToken := stripe.GetBackend(stripe.APIBackend), stripeApiToken
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               stripe.String(stripeServer.URL),
		MaxNetworkRetries: stripe.Int64(0),
		LeveledLogger:     log,
	}))
	stripeApiToken = func() string { return "sk_test_synthetic_seats" }
	defer func() {
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		stripeApiToken = previousToken
	}()

	_, err := teamSeatSetQuantity(t.Context(), &model.TeamSeatOrder{
		OrderId: server.NewId(), NetworkId: server.NewId(), SubscriptionId: "sub_synthetic", PaidSeatCount: 1, ToSeatCount: 2,
	}, "si_synthetic")
	if err == nil {
		t.Fatal("the declined order bought its seat")
	}
	if stripeErr, refused := teamSeatRefusal(err); !refused || stripeErr.Code != stripe.ErrorCodeCardDeclined {
		t.Errorf("the order is not found declined in: %s", err)
	}
	var whole *stripe.Error
	if !errors.As(err, &whole) || whole.PaymentMethod == nil || whole.PaymentMethod.BillingDetails.Email != "payer@customer.example" {
		t.Error("Stripe's own answer is not found in the refusal")
	}
	for _, text := range append(log.lines, err.Error()) {
		for _, named := range []string{"Synthetic Payer", "customer.example", "4242"} {
			if strings.Contains(text, named) {
				t.Errorf("%q is printed in: %s", named, text)
			}
		}
	}
}
