package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/sidecar/handler"

	"github.com/urnetwork/server"
)

// Why a compute call failed is in api's log, by the network's id and the route, and nothing in it is of a person: Stripe's
// error of a payment prints the payer's name, address and card, of which the log keeps the kind and the request's id.
func TestComputeApiLogsAFailureWithNothingOfThePayer(t *testing.T) {
	logged := []string{}
	setComputeApiRead(t, &computeApiFailureLog, func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) })
	declined := &stripe.Error{
		HTTPStatusCode: http.StatusPaymentRequired, Type: stripe.ErrorTypeCard, Code: stripe.ErrorCodeCardDeclined, RequestID: "req_synthetic",
		Msg: "the card of Synthetic Payer was declined",
		PaymentMethod: &stripe.PaymentMethod{
			BillingDetails: &stripe.PaymentMethodBillingDetails{Name: "Synthetic Payer", Email: "payer@customer.example"},
			Card:           &stripe.PaymentMethodCard{Last4: "4242"},
		},
	}
	unavailable := &stripe.Error{HTTPStatusCode: http.StatusServiceUnavailable, Type: stripe.ErrorTypeAPI, RequestID: "req_other"}
	if text := declined.Error(); !strings.Contains(text, "payer@customer.example") {
		t.Fatalf("Stripe's own error no longer names the payer: %s", text)
	}
	route, caller := &handler.ComputeApiRoute{Method: http.MethodPost, Path: "/compute/checkout"}, &handler.ComputeApiCaller{NetworkId: server.NewId()}
	// as a tier change that Stripe refused, and then would not take back
	failure := fmt.Errorf("compute stripe: the refused tier change of sub_synthetic: %w", errors.Join(declined, unavailable))
	computeApiNoteFailure(t.Context(), route, caller, &handler.ComputeApiAnswer{Status: http.StatusInternalServerError, Err: failure})
	if len(logged) != 1 {
		t.Fatalf("logged %q", logged)
	}
	for _, kept := range []string{caller.NetworkId.String(), "POST /compute/checkout", "sub_synthetic", "stripe 402 card_error card_declined", "req_synthetic", "stripe 503 api_error", "req_other"} {
		if !strings.Contains(logged[0], kept) {
			t.Errorf("the line has no %q: %s", kept, logged[0])
		}
	}
	for _, named := range []string{"Synthetic Payer", "customer.example", "4242", "{"} {
		if strings.Contains(logged[0], named) {
			t.Errorf("the line names %q: %s", named, logged[0])
		}
	}

	computeApiNoteFailure(t.Context(), route, caller, &handler.ComputeApiAnswer{Status: http.StatusConflict})
	if len(logged) != 1 {
		t.Errorf("a refusal of the caller's own is logged: %q", logged[1:])
	}

	// a caller who left isn't logged, and a call that ran out of its time is
	left, leave := context.WithCancel(t.Context())
	leave()
	computeApiNoteFailure(left, route, caller, &handler.ComputeApiAnswer{Status: http.StatusInternalServerError, Err: left.Err()})
	if len(logged) != 1 {
		t.Errorf("a caller who left is logged: %q", logged[1:])
	}
	late, end := context.WithDeadline(t.Context(), time.Unix(1, 0))
	defer end()
	computeApiNoteFailure(late, route, caller, &handler.ComputeApiAnswer{Status: http.StatusInternalServerError, Err: late.Err()})
	if len(logged) != 2 || !strings.Contains(logged[1], context.DeadlineExceeded.Error()) {
		t.Errorf("a call that ran out of its time left %q", logged[1:])
	}
}
