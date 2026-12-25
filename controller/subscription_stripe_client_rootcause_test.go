package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"
)

// Each request to Stripe carries the token its own caller holds, whatever
// token another request in flight holds. The token used to be stripe.Key, one
// variable of the process: a caller set it and stripe-go read it at each of
// the caller's calls, so a caller that started meanwhile replaced it.
//
// Two reads of an invoice's subscription overlap. Each takes its token first,
// then reads the invoice, and the synthetic Stripe answers no invoice before
// both have asked: both tokens are taken by then. Each then reads its
// subscription through stripe-go, and that request must carry its own token.
// The first read's carried the second's.
func TestStripeCallsAtTheSameTimeCarryTheirOwnTokens(t *testing.T) {
	const holdTimeout = 30 * time.Second

	invoiceAsked := make(chan string, 2)
	answerInvoices := make(chan struct{})
	subscriptionTokens := make(chan [2]string, 2)
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if name, ok := strings.CutPrefix(r.URL.Path, "/v1/invoices/in_"); ok {
			invoiceAsked <- name
			select {
			case <-answerInvoices:
			case <-r.Context().Done():
				return
			}
			fmt.Fprintf(w, `{"id":"in_%s","object":"invoice","subscription":"sub_%s"}`, name, name)
			return
		}
		if name, ok := strings.CutPrefix(r.URL.Path, "/v1/subscriptions/sub_"); ok {
			subscriptionTokens <- [2]string{name, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")}
			fmt.Fprintf(w, `{"id":"sub_%s","object":"subscription"}`, name)
			return
		}
		http.NotFound(w, r)
	}))
	defer testServer.Close()

	previousBaseUrl := stripeApiBaseUrl
	previousTokenFunc := stripeApiTokenFunc
	previousToken := stripeApiToken
	previousBackend := stripe.GetBackend(stripe.APIBackend)
	defer func() {
		stripeApiBaseUrl = previousBaseUrl
		stripeApiTokenFunc = previousTokenFunc
		stripeApiToken = previousToken
		stripe.SetBackend(stripe.APIBackend, previousBackend)
	}()
	// a token for each read, in the order they start
	tokens := make(chan string, 2)
	stripeApiBaseUrl = testServer.URL
	stripeApiTokenFunc = func() string { return "sk_test_invoice_read" }
	stripeApiToken = func() string {
		select {
		case token := <-tokens:
			return token
		default:
			return "sk_test_of_no_read"
		}
	}
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               stripe.String(testServer.URL),
		MaxNetworkRetries: stripe.Int64(0),
	}))

	ctx, cancel := context.WithTimeout(context.Background(), holdTimeout)
	defer cancel()
	names := []string{"first", "second"}
	readErrs := make(chan error, len(names))
	for _, name := range names {
		tokens <- "sk_test_" + name
		go func() {
			sub, err := stripeSubscriptionForInvoice(ctx, "in_"+name)
			if err == nil && (sub == nil || sub.ID != "sub_"+name) {
				err = fmt.Errorf("the %s read answered %+v", name, sub)
			}
			readErrs <- err
		}()
		// it holds its token and waits for its invoice
		select {
		case <-invoiceAsked:
		case <-ctx.Done():
			t.Fatalf("the %s read never asked for its invoice", name)
		}
	}
	close(answerInvoices)
	for range names {
		if err := <-readErrs; err != nil {
			t.Fatal(err)
		}
	}

	for range names {
		got := <-subscriptionTokens
		if want := "sk_test_" + got[0]; got[1] != want {
			t.Errorf("the %s read's subscription request carried the token %s, want %s", got[0], got[1], want)
		}
	}
}
