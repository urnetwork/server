package controller

// What a refusal of a Team's seats at Stripe prints (subscription_stripe_error_text.go).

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
// of it, and the change is still found refused for its card.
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
		// as this process's own logger is
		LeveledLogger: &stripeQuietLogger{logger: log},
	}))
	stripeApiToken = func() string { return "sk_test_synthetic_seats" }
	defer func() {
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		stripeApiToken = previousToken
	}()

	held := &stripeDunningSubscriptionItem{Id: "si_synthetic", Quantity: 1}
	held.Price.Id = "price_synthetic_seat"
	previousPrices := stripeTeamPrices
	stripeTeamPrices = func() StripeTeamPrices { return StripeTeamPrices{SeatMonth: held.Price.Id} }
	defer func() { stripeTeamPrices = previousPrices }()
	sub := &stripeDunningSubscription{Id: "sub_synthetic"}
	sub.Items.Data = append(sub.Items.Data, held)
	err := stripeSetTeamSeats(t.Context(), &teamSeatsPlan{
		networkId: server.NewId(), stripe: &model.TeamSeat{SubscriptionRef: sub.Id, BaseSeatCount: 3, SeatCount: 4, NextSeatCount: 4}, stripeSeats: 5,
	}, &model.TeamSeatChange{ChangeId: server.NewId()}, sub, 1)
	if err == nil {
		t.Fatal("the declined change bought its seat")
	}
	var stripeErr *stripe.Error
	if !stripePaymentRefused(err) || !errors.As(err, &stripeErr) || stripeErr.Code != stripe.ErrorCodeCardDeclined {
		t.Errorf("the change is not found declined in: %s", err)
	}
	if len(log.lines) == 0 {
		t.Error("stripe-go logged no refusal")
	}
	for _, text := range append(log.lines, err.Error()) {
		for _, named := range []string{"Synthetic Payer", "customer.example", "4242"} {
			if strings.Contains(text, named) {
				t.Errorf("%q is printed in: %s", named, text)
			}
		}
	}
}
