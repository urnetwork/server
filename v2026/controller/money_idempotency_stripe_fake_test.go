package controller_test

// A synthetic Stripe for the money routes' idempotency tests. It makes what
// the purchase starts ask for (customers, ephemeral keys, Pro subscriptions
// with their first invoice's payment intent or setup intent, Checkout
// Sessions), lists and cancels subscriptions, and answers an idempotency key
// it has seen as Stripe does: the first answer again, replayed, for the same
// request, and an idempotency_error for another request. stripe-go sends a
// fresh key with every write that names none. Nothing reaches Stripe.

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/server/v2026/controller"
)

// One write Stripe received.
type moneyTestStripeWrite struct {
	// "METHOD /path"
	route string
	key   string
	// answered with an earlier answer of its key
	replayed bool
}

// The first request of an idempotency key and its answer.
type moneyTestStripeAnswer struct {
	request string
	status  int
	body    []byte
}

// Safe for concurrent use.
type moneyTestStripe struct {
	t testing.TB

	stateLock sync.Mutex
	// what was made (not replayed), by kind: customer, ephemeral_key,
	// subscription, checkout_session
	made   map[string]int
	writes []moneyTestStripeWrite
	// by idempotency key
	answers       map[string]*moneyTestStripeAnswer
	subscriptions map[string]map[string]any
	// the payment intent of each invoice, by invoice id
	invoicePaymentIntents map[string]map[string]any
	// the subscriptions canceled
	canceled []string
}

var (
	moneyTestStripeSubscriptionPath = regexp.MustCompile(`^/v1/subscriptions/([A-Za-z0-9_]+)$`)
	moneyTestStripeInvoicePath      = regexp.MustCompile(`^/v1/invoices/([A-Za-z0-9_]+)$`)
	moneyTestStripeCustomerPath     = regexp.MustCompile(`^/v1/customers/([A-Za-z0-9_]+)$`)
)

// A synthetic Stripe that this package's Stripe calls go to until the test
// ends.
func newMoneyTestStripe(t testing.TB) *moneyTestStripe {
	fake := &moneyTestStripe{
		t:                     t,
		made:                  map[string]int{},
		answers:               map[string]*moneyTestStripeAnswer{},
		subscriptions:         map[string]map[string]any{},
		invoicePaymentIntents: map[string]map[string]any{},
	}
	testServer := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(testServer.Close)
	controller.MoneyIdempotencyTestUseStripe(t, testServer.URL)
	return fake
}

// How many objects of the kind were made.
func (self *moneyTestStripe) madeCount(kind string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.made[kind]
}

// The subscriptions canceled so far.
func (self *moneyTestStripe) canceledSubscriptions() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.canceled)
}

// The writes so far.
func (self *moneyTestStripe) received() []moneyTestStripeWrite {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.writes)
}

// The fields a request asks to expand, as stripe-go (expand[0]=...) and the
// raw reads (expand[]=...) send them.
func moneyTestStripeExpand(r *http.Request) map[string]bool {
	expand := map[string]bool{}
	for key, values := range r.Form {
		if strings.HasPrefix(key, "expand[") {
			for _, value := range values {
				expand[value] = true
			}
		}
	}
	return expand
}

// The metadata of a write's form.
func moneyTestStripeMetadata(r *http.Request, prefix string) map[string]any {
	metadata := map[string]any{}
	for key, values := range r.PostForm {
		if name, ok := strings.CutPrefix(key, prefix+"metadata["); ok {
			metadata[strings.TrimSuffix(name, "]")] = values[0]
		}
	}
	return metadata
}

func (self *moneyTestStripe) serve(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	route := r.Method + " " + r.URL.Path
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	respond := func(status int, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(body)
	}
	encode := func(object any) []byte {
		body, err := json.Marshal(object)
		if err != nil {
			self.t.Errorf("synthetic Stripe answer: %v", err)
		}
		return body
	}

	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		status, object := self.read(r, route)
		respond(status, encode(object))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	request := route + "?" + r.PostForm.Encode()
	if previous, ok := self.answers[key]; ok && key != "" {
		if previous.request != request {
			self.writes = append(self.writes, moneyTestStripeWrite{route: route, key: key})
			respond(http.StatusBadRequest, encode(map[string]any{"error": map[string]any{
				"type":    "idempotency_error",
				"message": "Keys for idempotent requests can only be used with the same parameters they were first used with.",
			}}))
			return
		}
		self.writes = append(self.writes, moneyTestStripeWrite{route: route, key: key, replayed: true})
		w.Header().Set("Idempotent-Replayed", "true")
		respond(previous.status, previous.body)
		return
	}
	self.writes = append(self.writes, moneyTestStripeWrite{route: route, key: key})
	status, object := self.write(r, route, len(self.writes))
	body := encode(object)
	if key != "" {
		self.answers[key] = &moneyTestStripeAnswer{request: request, status: status, body: body}
	}
	respond(status, body)
}

func moneyTestStripeNotFound(route string) (int, any) {
	return http.StatusNotFound, map[string]any{"error": map[string]any{
		"type":    "invalid_request_error",
		"code":    "resource_missing",
		"message": "not in the synthetic Stripe: " + route,
	}}
}

// Answers a read, with stateLock held.
func (self *moneyTestStripe) read(r *http.Request, route string) (int, any) {
	switch {
	case r.Method == http.MethodGet && moneyTestStripeInvoicePath.MatchString(r.URL.Path):
		invoiceId := moneyTestStripeInvoicePath.FindStringSubmatch(r.URL.Path)[1]
		paymentIntent, ok := self.invoicePaymentIntents[invoiceId]
		if !ok {
			return moneyTestStripeNotFound(route)
		}
		return http.StatusOK, map[string]any{"id": invoiceId, "object": "invoice", "payment_intent": paymentIntent}
	case r.Method == http.MethodGet && r.URL.Path == "/v1/subscriptions":
		customerId := r.Form.Get("customer")
		data := []any{}
		for _, id := range slices.Sorted(maps.Keys(self.subscriptions)) {
			if subscription := self.subscriptions[id]; customerId == "" || subscription["customer"] == customerId {
				data = append(data, subscription)
			}
		}
		return http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false, "url": "/v1/subscriptions"}
	case r.Method == http.MethodGet && r.URL.Path == "/v1/subscriptions/search":
		return http.StatusOK, map[string]any{"object": "search_result", "data": []any{}, "has_more": false, "next_page": nil, "url": "/v1/subscriptions/search"}
	case r.Method == http.MethodGet && moneyTestStripeCustomerPath.MatchString(r.URL.Path):
		return http.StatusOK, map[string]any{"id": moneyTestStripeCustomerPath.FindStringSubmatch(r.URL.Path)[1], "object": "customer"}
	}
	return moneyTestStripeNotFound(route)
}

// Makes what the n-th write asks for, with stateLock held.
func (self *moneyTestStripe) write(r *http.Request, route string, n int) (int, any) {
	switch {
	case route == "POST /v1/customers":
		self.made["customer"] += 1
		return http.StatusOK, map[string]any{
			"id":       fmt.Sprintf("cus_synthetic_%d", n),
			"object":   "customer",
			"metadata": moneyTestStripeMetadata(r, ""),
		}
	case route == "POST /v1/ephemeral_keys":
		self.made["ephemeral_key"] += 1
		return http.StatusOK, map[string]any{
			"id":     fmt.Sprintf("ephkey_synthetic_%d", n),
			"object": "ephemeral_key",
			"secret": fmt.Sprintf("ek_test_synthetic_%d", n),
		}
	case route == "POST /v1/subscriptions":
		self.made["subscription"] += 1
		expand := moneyTestStripeExpand(r)
		subscriptionId := fmt.Sprintf("sub_synthetic_%d", n)
		invoiceId := fmt.Sprintf("in_synthetic_%d", n)
		paymentIntent := map[string]any{"id": fmt.Sprintf("pi_synthetic_%d", n), "object": "payment_intent", "client_secret": fmt.Sprintf("pi_synthetic_%d_secret", n)}
		self.invoicePaymentIntents[invoiceId] = paymentIntent
		trial := r.PostForm.Get("trial_period_days") != ""
		status := "incomplete"
		if trial {
			status = "trialing"
		}
		stored := map[string]any{
			"id":                     subscriptionId,
			"object":                 "subscription",
			"status":                 status,
			"customer":               r.PostForm.Get("customer"),
			"metadata":               moneyTestStripeMetadata(r, ""),
			"default_payment_method": nil,
			"latest_invoice":         invoiceId,
			"items":                  map[string]any{"object": "list", "data": []any{}},
		}
		self.subscriptions[subscriptionId] = stored
		object := maps.Clone(stored)
		if expand["latest_invoice"] || expand["latest_invoice.confirmation_secret"] {
			invoice := map[string]any{"id": invoiceId, "object": "invoice"}
			if !trial {
				invoice["confirmation_secret"] = map[string]any{"client_secret": paymentIntent["client_secret"], "type": "payment_intent"}
			}
			object["latest_invoice"] = invoice
		}
		if trial && expand["pending_setup_intent"] {
			object["pending_setup_intent"] = map[string]any{
				"id":            fmt.Sprintf("seti_synthetic_%d", n),
				"object":        "setup_intent",
				"client_secret": fmt.Sprintf("seti_synthetic_%d_secret", n),
				"usage":         "off_session",
			}
		}
		return http.StatusOK, object
	case r.Method == http.MethodDelete && moneyTestStripeSubscriptionPath.MatchString(r.URL.Path):
		subscriptionId := moneyTestStripeSubscriptionPath.FindStringSubmatch(r.URL.Path)[1]
		subscription, ok := self.subscriptions[subscriptionId]
		if !ok {
			return moneyTestStripeNotFound(route)
		}
		subscription["status"] = "canceled"
		self.canceled = append(self.canceled, subscriptionId)
		return http.StatusOK, maps.Clone(subscription)
	case route == "POST /v1/checkout/sessions":
		self.made["checkout_session"] += 1
		sessionId := fmt.Sprintf("cs_synthetic_%d", n)
		return http.StatusOK, map[string]any{
			"id":            sessionId,
			"object":        "checkout.session",
			"url":           "https://checkout.stripe.example/c/pay/" + sessionId,
			"client_secret": sessionId + "_secret",
			"mode":          r.PostForm.Get("mode"),
			"status":        "open",
			"metadata":      moneyTestStripeMetadata(r, ""),
		}
	}
	return moneyTestStripeNotFound(route)
}
