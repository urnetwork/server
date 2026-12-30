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
	computeApiNoteFailure(t.Context(), route, caller, &handler.ComputeApiAnswer{Status: http.StatusInternalServerError, Err: failure}, time.Second)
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

	computeApiNoteFailure(t.Context(), route, caller, &handler.ComputeApiAnswer{Status: http.StatusConflict}, time.Second)
	if len(logged) != 1 {
		t.Errorf("a refusal of the caller's own is logged: %q", logged[1:])
	}

	// a call that ran out of the time this server gives it is logged, a read's too
	late, end := context.WithDeadline(t.Context(), time.Unix(1, 0))
	defer end()
	for i, method := range []string{http.MethodPost, http.MethodGet} {
		logged = nil
		computeApiNoteFailure(late, &handler.ComputeApiRoute{Method: method, Path: "/compute/balance"}, caller,
			&handler.ComputeApiAnswer{Status: http.StatusInternalServerError, Err: late.Err()}, time.Second)
		if len(logged) != 1 || !strings.Contains(logged[0], method+" /compute/balance failed: "+context.DeadlineExceeded.Error()) {
			t.Errorf("call %d, %s, that ran out of its time left %q", i, method, logged)
		}
	}
}

// A purchase whose caller went away before the answer came leaves a line with how long they waited and what it was at: the
// person tells of a purchase that didn't work, and this is all that explains it. A read that nobody waits for any more
// leaves none.
func TestComputeApiLogsAPurchaseThatEndsWithItsCaller(t *testing.T) {
	logged := []string{}
	setComputeApiRead(t, &computeApiFailureLog, func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	caller := &handler.ComputeApiCaller{NetworkId: server.NewId()}
	ended := func(method string, path string) {
		computeApiNoteFailure(ctx, &handler.ComputeApiRoute{Method: method, Path: path}, caller,
			&handler.ComputeApiAnswer{Status: http.StatusInternalServerError, Err: fmt.Errorf("compute purchase limits: %w", ctx.Err())}, 30*time.Second)
	}
	ended(http.MethodGet, "/compute/balance")
	if len(logged) != 0 {
		t.Fatalf("a read that ended with its caller is logged: %q", logged)
	}
	ended(http.MethodPost, "/compute/checkout")
	if len(logged) != 1 {
		t.Fatalf("a purchase that ended with its caller left %d lines: %q", len(logged), logged)
	}
	for _, kept := range []string{caller.NetworkId.String(), "POST /compute/checkout", "after 30s", "compute purchase limits: context canceled"} {
		if !strings.Contains(logged[0], kept) {
			t.Errorf("the line has no %q: %s", kept, logged[0])
		}
	}
}
