package controller

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stripe/stripe-go/v85"

	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// Keeps the lines that stripe-go logs by default.
type testStripeLog struct{ lines []string }

// Drops the line, as the default level does.
func (self *testStripeLog) Debugf(format string, args ...any) {}

// Keeps the line.
func (self *testStripeLog) Infof(format string, args ...any) {
	self.lines = append(self.lines, fmt.Sprintf(format, args...))
}

// Keeps the line.
func (self *testStripeLog) Warnf(format string, args ...any) {
	self.lines = append(self.lines, fmt.Sprintf(format, args...))
}

// Keeps the line.
func (self *testStripeLog) Errorf(format string, args ...any) {
	self.lines = append(self.lines, fmt.Sprintf(format, args...))
}

// A refusal of a compute payment names its payer in Stripe's own error. Neither the error that a job, a webhook or a route
// logs nor stripe-go's own log holds any of it, and the code that reads Stripe's answer still finds it whole.
func TestComputeStripeRefusalPrintsNothingOfThePayer(t *testing.T) {
	stripeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Request-Id", "req_synthetic")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":{"type":"invalid_request_error","code":"resource_missing","message":"the card of Synthetic Payer",
			"payment_method":{"id":"pm_synthetic","billing_details":{"name":"Synthetic Payer","email":"payer@customer.example"},"card":{"last4":"4242"}}}}`)
	}))
	defer stripeServer.Close()
	log, previous := &testStripeLog{}, stripe.DefaultLeveledLogger
	stripe.DefaultLeveledLogger = log
	defer func() { stripe.DefaultLeveledLogger = previous }()
	settings := DefaultComputeStripeSettings()
	settings.ApiUrl = stripeServer.URL
	instance := NewComputeServerStripe(settings, &ComputeStripeDeps{
		ApiKey: func() (string, error) { return "sk_test_synthetic_log", nil },
	})

	client, err := instance.client()
	if err != nil {
		t.Fatal(err)
	}
	_, refused := client.V1PaymentIntents.Retrieve(t.Context(), "pi_synthetic", nil)
	var whole *stripe.Error
	if !errors.As(refused, &whole) || whole.PaymentMethod == nil || whole.PaymentMethod.BillingDetails.Email != "payer@customer.example" || !computeStripeGone(refused) {
		t.Fatalf("Stripe's answer is not found in %v", refused)
	}
	_, missing := instance.ComputeStripeCustomer(t.Context(), server.NewId(), server.NewId())
	_, charged := instance.ChargeOffSession(t.Context(), &sidecarcontroller.ComputeOffSessionCharge{
		NetworkId: server.NewId(), PayerMemberId: server.NewId(), StripeCustomerId: "cus_synthetic", StripePaymentMethodId: "pm_synthetic",
		PackCredits: 20, AmountNanoUsd: 20 * model.ComputeCreditNanoUsd, IdempotencyKey: "compute_top_up_synthetic_log",
	})
	texts := append([]string{}, log.lines...)
	for _, err := range []error{refused, missing, charged} {
		if err != nil {
			texts = append(texts, err.Error())
		}
	}
	for _, kept := range []string{"stripe 400 invalid_request_error resource_missing", "req_synthetic"} {
		if !strings.Contains(refused.Error(), kept) {
			t.Errorf("the refusal has no %q: %s", kept, refused)
		}
	}
	if missing == nil {
		t.Error("a customer search that Stripe refused found one")
	}
	for _, text := range texts {
		for _, named := range []string{"Synthetic Payer", "customer.example", "4242"} {
			if strings.Contains(text, named) {
				t.Errorf("%q is printed in: %s", named, text)
			}
		}
	}
}
