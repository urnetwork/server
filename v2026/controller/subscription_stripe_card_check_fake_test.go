package controller

// A fake Stripe api for the trial card check and the abandoned-sheet sweep:
// the raw-HTTP reads (stripeApiBaseUrl) and the stripe-go calls (its api
// backend) alike, keeping what each write did. Shared by the hermetic and the
// database tests.

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/server/v2026"
)

type stripeCardCheckFake struct {
	stateLock sync.Mutex

	subscriptions  map[string]map[string]any
	invoices       map[string]map[string]any
	paymentMethods map[string]map[string]any
	customers      map[string]map[string]any
	sessions       map[string]map[string]any
	// the paid invoices the reconcile lists
	listInvoices []map[string]any

	// "METHOD /path" -> the status the fake answers it with instead
	failRoutes map[string]int

	// every request, as "METHOD /path"
	requests []string
	// the subscription updates, as "<id> <form>"
	updates []string
	// the payment methods detached
	detached []string
	// the subscriptions canceled
	canceled []string
	// the search queries
	searchQueries []string
	// runs, with stateLock held, after each search is answered: what changes
	// at Stripe between the search and the reads after it
	afterSearch func()
	// subscription updates by idempotency key: a repeated key is answered the
	// first answer, replayed, and changes nothing, as Stripe does
	idempotent map[string]map[string]any

	// the trial card authorizations (subscription_stripe_card_authorization.go):
	// a card's answer, by payment method id: "" approves, "api_error" fails
	// with a 500, "authentication_required" and "processing_error" are card
	// errors with that code, any other value is a decline with that decline
	// code
	authorizationAnswers map[string]string
	// the payment intents made, by id
	paymentIntents map[string]map[string]any
	// each authorization Stripe processed (not a replay), as its sorted form
	authorizationForms []string
	// the payment intents canceled (released)
	releasedIntents []string
	// payment intent creates by idempotency key: the status and body of the
	// first answer, replayed as Stripe does
	idempotentIntents map[string]stripeCardCheckFakeAnswer
	// how many payment intent cancels to come are answered a 500 (Stripe
	// failing the request), whatever the intent
	intentCancelFailures int
	// payment intent cancels by idempotency key: the status and body of the
	// first answer, replayed as Stripe does, a server error included
	idempotentCancels map[string]stripeCardCheckFakeAnswer
	// the idempotency key of each payment intent cancel, in order, "" for none
	intentCancelKeys []string
	// a card's answers in turn, by payment method id, one per authorization
	// Stripe processes, the last repeated; ahead of authorizationAnswers
	authorizationAnswerSequences map[string][]string
	// the idempotency keys of the authorizations in flight: another request
	// under one is answered 409 idempotency_key_in_use, as Stripe does
	inFlightIntentKeys map[string]bool
	// the authorizations answered idempotency_key_in_use
	intentKeyConflicts int
	// runs, without stateLock, while an authorization is in flight, before it
	// is answered: what the test holds it for
	holdAuthorization func(idempotencyKey string)
	// runs, without stateLock, after a request was answered
	// idempotency_key_in_use
	onKeyConflict func()
	// the checkout sessions expired
	expiredSessions []string
	// the subscription cancels, as "<id> <form>"
	cancelForms []string
	// the events delivered, by id, as GET /v1/events/{id} answers them
	events map[string]map[string]any
	// the charges and the paid plans (subscription_stripe_trial_rule_fake_test.go)
	trialRule stripeTrialRuleFake
}

// An answer of the fake: its status and body.
type stripeCardCheckFakeAnswer struct {
	status int
	body   map[string]any
}

// Serves the fake through both seams, restored when the test ends.
func newStripeCardCheckFake(t testing.TB) *stripeCardCheckFake {
	fake := &stripeCardCheckFake{
		idempotent:           map[string]map[string]any{},
		subscriptions:        map[string]map[string]any{},
		invoices:             map[string]map[string]any{},
		paymentMethods:       map[string]map[string]any{},
		customers:            map[string]map[string]any{},
		sessions:             map[string]map[string]any{},
		failRoutes:           map[string]int{},
		authorizationAnswers: map[string]string{},
		paymentIntents:       map[string]map[string]any{},
		idempotentIntents:    map[string]stripeCardCheckFakeAnswer{},
		idempotentCancels:    map[string]stripeCardCheckFakeAnswer{},

		authorizationAnswerSequences: map[string][]string{},
		inFlightIntentKeys:           map[string]bool{},
		events:                       map[string]map[string]any{},
	}
	testServer := httptest.NewServer(http.HandlerFunc(fake.serve))
	// a test without the test environment never asks a Redis; one with it says so
	// (installStripeTrialRuleRedis)
	installStripeTrialRuleMemory(t)

	previousBaseUrl := stripeApiBaseUrl
	previousTokenFunc := stripeApiTokenFunc
	previousToken := stripeApiToken
	previousBackend := stripe.GetBackend(stripe.APIBackend)
	stripeApiBaseUrl = testServer.URL
	stripeApiTokenFunc = func() string { return "sk_test_card_check" }
	stripeApiToken = func() string { return "sk_test_card_check" }
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               stripe.String(testServer.URL),
		MaxNetworkRetries: stripe.Int64(0),
	}))
	t.Cleanup(func() {
		stripeApiBaseUrl = previousBaseUrl
		stripeApiTokenFunc = previousTokenFunc
		stripeApiToken = previousToken
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		testServer.Close()
	})
	return fake
}

// ----- objects -----

// A card whose CVC check answered cvcCheck ("" for no check at all).
func (self *stripeCardCheckFake) addCard(paymentMethodId string, customerId string, cvcCheck string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	card := map[string]any{"brand": "visa", "last4": "4242"}
	if cvcCheck != "" {
		card["checks"] = map[string]any{
			"cvc_check":                 cvcCheck,
			"address_line1_check":       nil,
			"address_postal_code_check": nil,
		}
	}
	self.paymentMethods[paymentMethodId] = map[string]any{
		"id":       paymentMethodId,
		"object":   "payment_method",
		"type":     "card",
		"customer": customerId,
		"card":     card,
	}
}

// A payment method of another kind than a card (link, us_bank_account, ...),
// as Stripe answers it: no card, so no CVC check to read.
func (self *stripeCardCheckFake) addPaymentMethod(paymentMethodId string, customerId string, paymentMethodType string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.paymentMethods[paymentMethodId] = map[string]any{
		"id":              paymentMethodId,
		"object":          "payment_method",
		"type":            paymentMethodType,
		"customer":        customerId,
		paymentMethodType: map[string]any{},
	}
}

// A customer, with its invoice default payment method ("" for none).
func (self *stripeCardCheckFake) addCustomer(customerId string, defaultPaymentMethod string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var paymentMethod any
	if defaultPaymentMethod != "" {
		paymentMethod = defaultPaymentMethod
	}
	self.customers[customerId] = map[string]any{
		"id":               customerId,
		"object":           "customer",
		"email":            "buyer@example.com",
		"invoice_settings": map[string]any{"default_payment_method": paymentMethod},
		"default_source":   nil,
	}
}

// A subscription of the network: status, metadata beside network_id, its
// default payment method ("" for none) and latest invoice, created at created
// with its trial ending at trialEnd (zero for none).
func (self *stripeCardCheckFake) addSubscription(
	subscriptionId string,
	customerId string,
	networkId server.Id,
	status string,
	metadata map[string]string,
	defaultPaymentMethod string,
	invoiceId string,
	created time.Time,
	trialEnd time.Time,
) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	allMetadata := map[string]any{"network_id": networkId.String()}
	for key, value := range metadata {
		allMetadata[key] = value
	}
	var paymentMethod any
	if defaultPaymentMethod != "" {
		paymentMethod = defaultPaymentMethod
	}
	var trialEndUnix any
	if !trialEnd.IsZero() {
		trialEndUnix = trialEnd.Unix()
	}
	var latestInvoice any
	if invoiceId != "" {
		latestInvoice = invoiceId
	}
	self.subscriptions[subscriptionId] = map[string]any{
		"id":                     subscriptionId,
		"object":                 "subscription",
		"status":                 status,
		"customer":               customerId,
		"metadata":               allMetadata,
		"default_payment_method": paymentMethod,
		"default_source":         nil,
		"latest_invoice":         latestInvoice,
		"created":                created.Unix(),
		"trial_end":              trialEndUnix,
		"items":                  map[string]any{"object": "list", "data": []any{}},
	}
}

// A paid invoice of the subscription for total (0: a trial's), billing
// [periodStart, periodEnd).
func (self *stripeCardCheckFake) addInvoice(invoiceId string, subscriptionId string, total int, periodStart time.Time, periodEnd time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	customerId, _ := self.subscriptions[subscriptionId]["customer"].(string)
	self.invoices[invoiceId] = map[string]any{
		"id":             invoiceId,
		"object":         "invoice",
		"status":         "paid",
		"total":          total,
		"amount_paid":    total,
		"currency":       "usd",
		"billing_reason": "subscription_create",
		"customer":       customerId,
		"subscription":   subscriptionId,
		"charge":         nil,
		"lines": map[string]any{"data": []map[string]any{{
			"type":         "subscription",
			"subscription": subscriptionId,
			"period":       map[string]any{"start": periodStart.Unix(), "end": periodEnd.Unix()},
		}}},
	}
}

// A completed Pro checkout of the network that started the subscription.
func (self *stripeCardCheckFake) addCheckout(sessionId string, networkId server.Id, subscriptionId string, invoiceId string, customerId string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.sessions[sessionId] = map[string]any{
		"id":                  sessionId,
		"object":              "checkout.session",
		"mode":                "subscription",
		"status":              "complete",
		"payment_status":      "no_payment_required",
		"client_reference_id": networkId.String(),
		"customer":            customerId,
		"subscription":        subscriptionId,
		"invoice":             invoiceId,
		"created":             server.NowUtc().Add(-time.Minute).Unix(),
	}
}

// The subscription's metadata now.
func (self *stripeCardCheckFake) metadata(subscriptionId string) map[string]string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	out := map[string]string{}
	stored, _ := self.subscriptions[subscriptionId]["metadata"].(map[string]any)
	for key, value := range stored {
		out[key], _ = value.(string)
	}
	return out
}

// The subscription's status now.
func (self *stripeCardCheckFake) status(subscriptionId string) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	status, _ := self.subscriptions[subscriptionId]["status"].(string)
	return status
}

// The subscription's default payment method now, "" for none.
func (self *stripeCardCheckFake) defaultPaymentMethod(subscriptionId string) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	paymentMethod, _ := self.subscriptions[subscriptionId]["default_payment_method"].(string)
	return paymentMethod
}

// Removes a metadata key of a stored subscription.
func (self *stripeCardCheckFake) deleteMetadata(subscriptionId string, key string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	metadata, _ := self.subscriptions[subscriptionId]["metadata"].(map[string]any)
	delete(metadata, key)
}

// Sets a field of a stored subscription.
func (self *stripeCardCheckFake) setSubscriptionField(subscriptionId string, key string, value any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.subscriptions[subscriptionId][key] = value
}

// Answers the route with status instead (0 to stop).
func (self *stripeCardCheckFake) failRoute(route string, status int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if status == 0 {
		delete(self.failRoutes, route)
	} else {
		self.failRoutes[route] = status
	}
}

// What the writes did so far.
func (self *stripeCardCheckFake) writes() (updates []string, detached []string, canceled []string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.updates), slices.Clone(self.detached), slices.Clone(self.canceled)
}

// Takes the stamps of trials let start (stripeTrialRule.claim) out of the updates:
// the subscriptions stamped, and the updates that are left.
func splitStripeFirstTrials(updates []string) (started []string, others []string) {
	for _, update := range updates {
		if subscriptionId, ok := strings.CutSuffix(update, " metadata["+stripeMetadataTrialCard+"]="+stripeTrialCardFirst); ok {
			started = append(started, subscriptionId)
		} else {
			others = append(others, update)
		}
	}
	return started, others
}

// The country a card was issued in.
func (self *stripeCardCheckFake) setCardCountry(paymentMethodId string, country string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	card, _ := self.paymentMethods[paymentMethodId]["card"].(map[string]any)
	card["country"] = country
}

// The subscription's one item: a yearly price of unitAmount in currency's
// smallest unit.
func (self *stripeCardCheckFake) setSubscriptionItem(subscriptionId string, itemId string, priceId string, unitAmount int64, currency string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.subscriptions[subscriptionId]["items"] = map[string]any{"object": "list", "data": []any{map[string]any{
		"id":     itemId,
		"object": "subscription_item",
		"price": map[string]any{
			"id":          priceId,
			"object":      "price",
			"active":      true,
			"unit_amount": unitAmount,
			"currency":    currency,
			"recurring":   map[string]any{"interval": "year"},
		},
	}}}
}

// What the card's authorization answers (see authorizationAnswers).
func (self *stripeCardCheckFake) answerAuthorization(paymentMethodId string, answer string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.authorizationAnswers[paymentMethodId] = answer
}

// What the card's authorizations answer in turn, the last one repeated (see
// authorizationAnswers for the answers).
func (self *stripeCardCheckFake) answerAuthorizations(paymentMethodId string, answers ...string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.authorizationAnswerSequences[paymentMethodId] = answers
}

// A checkout session that is still open, of mode, for the network, with the
// customer Checkout made and the email its buyer typed.
func (self *stripeCardCheckFake) addOpenCheckout(sessionId string, mode string, networkId server.Id, customerId string, email string, paymentIntentId string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var customer any
	if customerId != "" {
		customer = customerId
	}
	var paymentIntent any
	if paymentIntentId != "" {
		paymentIntent = paymentIntentId
	}
	self.sessions[sessionId] = map[string]any{
		"id":                  sessionId,
		"object":              "checkout.session",
		"mode":                mode,
		"status":              "open",
		"payment_status":      "unpaid",
		"client_reference_id": networkId.String(),
		"customer":            customer,
		"customer_email":      nil,
		"customer_details":    map[string]any{"email": email},
		"payment_intent":      paymentIntent,
		"created":             server.NowUtc().Add(-time.Minute).Unix(),
	}
}

// An event Stripe delivers, which it also answers when it is read again.
func (self *stripeCardCheckFake) addEvent(eventId string, eventType string, object map[string]any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.events[eventId] = map[string]any{
		"id":     eventId,
		"object": "event",
		"type":   eventType,
		"data":   map[string]any{"object": object},
	}
}

// The checkout sessions expired so far, and the subscription cancels.
func (self *stripeCardCheckFake) expired() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.expiredSessions)
}

// The authorizations answered idempotency_key_in_use so far.
func (self *stripeCardCheckFake) keyConflicts() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.intentKeyConflicts
}

// The authorizations Stripe processed, and the payment intents released.
func (self *stripeCardCheckFake) authorizations() (forms []string, released []string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.authorizationForms), slices.Clone(self.releasedIntents)
}

// The next count payment intent cancels are answered a 500, as when Stripe
// fails the request.
func (self *stripeCardCheckFake) failIntentCancels(count int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.intentCancelFailures = count
}

// The idempotency key of each payment intent cancel so far, "" for none.
func (self *stripeCardCheckFake) cancelKeys() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.intentCancelKeys)
}

// How many requests matched "METHOD /path" with the path's prefix.
func (self *stripeCardCheckFake) requestCount(methodAndPrefix string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := 0
	for _, request := range self.requests {
		if strings.HasPrefix(request, methodAndPrefix) {
			count += 1
		}
	}
	return count
}

// ----- the api -----

var (
	stripeCardCheckFakeSubscriptionPath  = regexp.MustCompile(`^/v1/subscriptions/([A-Za-z0-9_]+)$`)
	stripeCardCheckFakeInvoicePath       = regexp.MustCompile(`^/v1/invoices/([A-Za-z0-9_]+)$`)
	stripeCardCheckFakeSessionPath       = regexp.MustCompile(`^/v1/checkout/sessions/([A-Za-z0-9_]+)$`)
	stripeCardCheckFakeMethodPath        = regexp.MustCompile(`^/v1/payment_methods/([A-Za-z0-9_]+)$`)
	stripeCardCheckFakeDetachPath        = regexp.MustCompile(`^/v1/payment_methods/([A-Za-z0-9_]+)/detach$`)
	stripeCardCheckFakeCustomerPath      = regexp.MustCompile(`^/v1/customers/([A-Za-z0-9_]+)$`)
	stripeCardCheckFakeSearchStatus      = regexp.MustCompile(`status:'([a-z_]+)'`)
	stripeCardCheckFakeIntentCancelPath  = regexp.MustCompile(`^/v1/payment_intents/([A-Za-z0-9_]+)/cancel$`)
	stripeCardCheckFakeEventPath         = regexp.MustCompile(`^/v1/events/([A-Za-z0-9_]+)$`)
	stripeCardCheckFakeSessionExpirePath = regexp.MustCompile(`^/v1/checkout/sessions/([A-Za-z0-9_]+)/expire$`)
)

// Answers a trial card authorization (POST /v1/payment_intents) by the card's
// answer, replaying the first answer of an idempotency key as Stripe does.
// stateLock must be held.
func (self *stripeCardCheckFake) serveAuthorization(w http.ResponseWriter, r *http.Request) {
	idempotencyKey := r.Header.Get("Idempotency-Key")
	if replay, ok := self.idempotentIntents[idempotencyKey]; ok && idempotencyKey != "" {
		w.Header().Set("Idempotent-Replayed", "true")
		w.WriteHeader(replay.status)
		json.NewEncoder(w).Encode(replay.body)
		return
	}
	form := []string{}
	for key, values := range r.PostForm {
		form = append(form, fmt.Sprintf("%s=%s", key, strings.Join(values, ",")))
	}
	slices.Sort(form)
	self.authorizationForms = append(self.authorizationForms, strings.Join(form, "&"))

	paymentMethodId := r.PostForm.Get("payment_method")
	intentId := fmt.Sprintf("pi_%s_%d", paymentMethodId, len(self.authorizationForms))
	decision := self.authorizationAnswers[paymentMethodId]
	if sequence := self.authorizationAnswerSequences[paymentMethodId]; 0 < len(sequence) {
		decision = sequence[0]
		if 1 < len(sequence) {
			self.authorizationAnswerSequences[paymentMethodId] = sequence[1:]
		}
	}
	amount, _ := strconv.ParseInt(r.PostForm.Get("amount"), 10, 64)
	intent := map[string]any{
		"id":             intentId,
		"object":         "payment_intent",
		"amount":         amount,
		"currency":       r.PostForm.Get("currency"),
		"customer":       r.PostForm.Get("customer"),
		"payment_method": paymentMethodId,
		"capture_method": r.PostForm.Get("capture_method"),
	}
	answer := stripeCardCheckFakeAnswer{status: http.StatusOK}
	// the answer is a snapshot, as Stripe replays the first answer whatever
	// happened to the intent since
	cardError := func(code string, declineCode string) {
		intent["status"] = "requires_payment_method"
		answer.status = http.StatusPaymentRequired
		answer.body = map[string]any{"error": map[string]any{
			"type":           "card_error",
			"code":           code,
			"decline_code":   declineCode,
			"message":        "Your card was declined.",
			"payment_intent": maps.Clone(intent),
		}}
	}
	switch decision {
	case "":
		intent["status"] = "requires_capture"
		answer.body = maps.Clone(intent)
	case "api_error":
		answer.status = http.StatusInternalServerError
		answer.body = map[string]any{"error": map[string]any{"type": "api_error", "message": "synthetic failure"}}
	case "authentication_required", "processing_error":
		cardError(decision, "")
	default:
		cardError("card_declined", decision)
	}
	self.paymentIntents[intentId] = intent
	self.addAuthorizationCharge(r.PostForm, paymentMethodId, intent["status"] == "requires_capture")
	if idempotencyKey != "" {
		self.idempotentIntents[idempotencyKey] = answer
	}
	w.WriteHeader(answer.status)
	json.NewEncoder(w).Encode(answer.body)
}

// The fields the request asks to expand, as stripe-go (expand[0]=...) and the
// raw reads (expand[]=...) send them.
func stripeCardCheckFakeExpand(r *http.Request) map[string]bool {
	expand := map[string]bool{}
	for key, values := range r.URL.Query() {
		if strings.HasPrefix(key, "expand[") {
			for _, value := range values {
				expand[value] = true
			}
		}
	}
	if r.Form != nil {
		for key, values := range r.Form {
			if strings.HasPrefix(key, "expand[") {
				for _, value := range values {
					expand[value] = true
				}
			}
		}
	}
	return expand
}

func (self *stripeCardCheckFake) serve(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	route := r.Method + " " + r.URL.Path
	self.stateLock.Lock()
	self.requests = append(self.requests, route)
	failStatus := 0
	for failRoute, status := range self.failRoutes {
		if failRoute == route || (strings.HasSuffix(failRoute, "*") && strings.HasPrefix(route, strings.TrimSuffix(failRoute, "*"))) {
			failStatus = status
		}
	}
	self.stateLock.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if failStatus != 0 {
		w.WriteHeader(failStatus)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "api_error", "message": "synthetic failure"}})
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents" {
		// an authorization stays in flight while the test holds it, so
		// another request under its key is answered as Stripe answers it
		idempotencyKey := r.Header.Get("Idempotency-Key")
		self.stateLock.Lock()
		if idempotencyKey != "" && self.inFlightIntentKeys[idempotencyKey] {
			self.intentKeyConflicts += 1
			onKeyConflict := self.onKeyConflict
			self.stateLock.Unlock()
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"type":    "idempotency_error",
				"code":    "idempotency_key_in_use",
				"message": "There is currently another in-progress request using this idempotency key.",
			}})
			if onKeyConflict != nil {
				onKeyConflict()
			}
			return
		}
		hold := self.holdAuthorization
		if idempotencyKey != "" {
			self.inFlightIntentKeys[idempotencyKey] = true
		}
		self.stateLock.Unlock()
		if hold != nil {
			hold(idempotencyKey)
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.inFlightIntentKeys, idempotencyKey)
		self.serveAuthorization(w, r)
		return
	}
	expand := stripeCardCheckFakeExpand(r)

	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	notFound := func() {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing", "message": "No such object"}})
	}
	answer := func(object any) {
		json.NewEncoder(w).Encode(object)
	}
	if self.serveTrialRule(w, r) {
		return
	}

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/subscriptions/search":
		query := r.Form.Get("query")
		self.searchQueries = append(self.searchQueries, query)
		status := ""
		if match := stripeCardCheckFakeSearchStatus.FindStringSubmatch(query); match != nil {
			status = match[1]
		}
		data := []any{}
		for _, id := range slices.Sorted(maps.Keys(self.subscriptions)) {
			sub := self.subscriptions[id]
			metadata, _ := sub["metadata"].(map[string]any)
			// the age is the caller's to judge: what the search returns may lag
			if metadata["payment_sheet"] == "pending" && sub["status"] == status {
				data = append(data, self.subscriptionObject(sub, nil))
			}
		}
		answer(map[string]any{"object": "search_result", "data": data, "has_more": false, "next_page": nil, "url": "/v1/subscriptions/search"})
		if self.afterSearch != nil {
			self.afterSearch()
		}

	case r.Method == http.MethodGet && stripeCardCheckFakeEventPath.MatchString(r.URL.Path):
		event, ok := self.events[stripeCardCheckFakeEventPath.FindStringSubmatch(r.URL.Path)[1]]
		if !ok {
			notFound()
			return
		}
		answer(event)

	case r.Method == http.MethodGet && r.URL.Path == "/v1/subscriptions":
		customerId := r.Form.Get("customer")
		data := []any{}
		for _, id := range slices.Sorted(maps.Keys(self.subscriptions)) {
			sub := self.subscriptions[id]
			if customerId == "" || sub["customer"] == customerId {
				data = append(data, self.subscriptionObject(sub, map[string]bool{"default_payment_method": expand["data.default_payment_method"]}))
			}
		}
		answer(map[string]any{"object": "list", "data": data, "has_more": false, "url": "/v1/subscriptions"})

	case stripeCardCheckFakeSubscriptionPath.MatchString(r.URL.Path):
		id := stripeCardCheckFakeSubscriptionPath.FindStringSubmatch(r.URL.Path)[1]
		sub, ok := self.subscriptions[id]
		if !ok {
			notFound()
			return
		}
		switch r.Method {
		case http.MethodPost:
			idempotencyKey := r.Header.Get("Idempotency-Key")
			if replay, ok := self.idempotent[idempotencyKey]; ok {
				w.Header().Set("Idempotent-Replayed", "true")
				answer(replay)
				return
			}
			defer func() {
				self.idempotent[idempotencyKey] = self.subscriptionObject(sub, expand)
			}()
			form := []string{}
			for key, values := range r.PostForm {
				form = append(form, fmt.Sprintf("%s=%s", key, strings.Join(values, ",")))
				if strings.HasPrefix(key, "metadata[") {
					metadata, _ := sub["metadata"].(map[string]any)
					name := strings.TrimSuffix(strings.TrimPrefix(key, "metadata["), "]")
					if values[0] == "" {
						delete(metadata, name)
					} else {
						metadata[name] = values[0]
					}
				}
				if key == "default_payment_method" {
					if values[0] == "" {
						sub["default_payment_method"] = nil
					} else {
						sub["default_payment_method"] = values[0]
					}
				}
			}
			slices.Sort(form)
			self.updates = append(self.updates, id+" "+strings.Join(form, "&"))
		case http.MethodDelete:
			form := []string{}
			for key, values := range r.Form {
				form = append(form, fmt.Sprintf("%s=%s", key, strings.Join(values, ",")))
			}
			slices.Sort(form)
			self.cancelForms = append(self.cancelForms, id+" "+strings.Join(form, "&"))
			if sub["status"] == "canceled" {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
					"type":    "invalid_request_error",
					"message": "A canceled subscription can only update its cancellation_details and metadata.",
				}})
				return
			}
			sub["status"] = "canceled"
			sub["canceled_at"] = server.NowUtc().Unix()
			self.canceled = append(self.canceled, id)
		}
		answer(self.subscriptionObject(sub, expand))

	case r.Method == http.MethodGet && r.URL.Path == "/v1/prices":
		// a tier's price by its lookup key (StripePriceIdForTier): found
		data := []any{}
		for key, values := range r.Form {
			if strings.HasPrefix(key, "lookup_keys") {
				for _, value := range values {
					data = append(data, map[string]any{"id": "price_" + value, "object": "price", "active": true, "lookup_key": value})
				}
			}
		}
		answer(map[string]any{"object": "list", "data": data, "has_more": false, "url": "/v1/prices"})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/invoices":
		answer(map[string]any{"object": "list", "data": self.listInvoices, "has_more": false})

	case r.Method == http.MethodGet && stripeCardCheckFakeInvoicePath.MatchString(r.URL.Path):
		id := stripeCardCheckFakeInvoicePath.FindStringSubmatch(r.URL.Path)[1]
		invoice, ok := self.invoices[id]
		if !ok {
			notFound()
			return
		}
		object := maps.Clone(invoice)
		if expand["subscription"] {
			subscriptionId, _ := invoice["subscription"].(string)
			if sub, ok := self.subscriptions[subscriptionId]; ok {
				object["subscription"] = map[string]any{"id": subscriptionId, "status": sub["status"], "metadata": sub["metadata"]}
			}
		}
		if expand["customer"] {
			customerId, _ := invoice["customer"].(string)
			object["customer"] = map[string]any{"id": customerId, "email": "buyer@example.com"}
		}
		answer(object)

	case r.Method == http.MethodGet && r.URL.Path == "/v1/checkout/sessions":
		// the list's filters, as Stripe applies them
		data := []any{}
		for _, id := range slices.Sorted(maps.Keys(self.sessions)) {
			checkoutSession := self.sessions[id]
			matches := true
			for _, filter := range []string{"subscription", "customer", "payment_intent", "status"} {
				if value := r.Form.Get(filter); value != "" && checkoutSession[filter] != value {
					matches = false
				}
			}
			if r.Form.Get("subscription") == "" && r.Form.Get("customer") == "" && r.Form.Get("payment_intent") == "" {
				// the listing by subscription found none for none, as before
				matches = checkoutSession["subscription"] == ""
			}
			if matches {
				data = append(data, checkoutSession)
			}
		}
		answer(map[string]any{"data": data, "has_more": false})

	case r.Method == http.MethodPost && stripeCardCheckFakeSessionExpirePath.MatchString(r.URL.Path):
		id := stripeCardCheckFakeSessionExpirePath.FindStringSubmatch(r.URL.Path)[1]
		checkoutSession, ok := self.sessions[id]
		if !ok {
			notFound()
			return
		}
		if checkoutSession["status"] != "open" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"type":    "invalid_request_error",
				"message": "Only Checkout Sessions with a status in [\"open\"] can be expired.",
			}})
			return
		}
		checkoutSession["status"] = "expired"
		self.expiredSessions = append(self.expiredSessions, id)
		answer(checkoutSession)

	case r.Method == http.MethodGet && stripeCardCheckFakeSessionPath.MatchString(r.URL.Path):
		id := stripeCardCheckFakeSessionPath.FindStringSubmatch(r.URL.Path)[1]
		checkout, ok := self.sessions[id]
		if !ok {
			notFound()
			return
		}
		answer(checkout)

	case r.Method == http.MethodGet && stripeCardCheckFakeMethodPath.MatchString(r.URL.Path):
		id := stripeCardCheckFakeMethodPath.FindStringSubmatch(r.URL.Path)[1]
		paymentMethod, ok := self.paymentMethods[id]
		if !ok {
			notFound()
			return
		}
		answer(paymentMethod)

	case r.Method == http.MethodGet && stripeCardCheckFakeCustomerPath.MatchString(r.URL.Path):
		id := stripeCardCheckFakeCustomerPath.FindStringSubmatch(r.URL.Path)[1]
		stored, ok := self.customers[id]
		if !ok {
			notFound()
			return
		}
		object := maps.Clone(stored)
		if expand["invoice_settings.default_payment_method"] {
			settings, _ := stored["invoice_settings"].(map[string]any)
			if paymentMethodId, ok := settings["default_payment_method"].(string); ok {
				if paymentMethod, ok := self.paymentMethods[paymentMethodId]; ok {
					object["invoice_settings"] = map[string]any{"default_payment_method": paymentMethod}
				}
			}
		}
		answer(object)

	case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
		self.serveAuthorization(w, r)

	case r.Method == http.MethodPost && stripeCardCheckFakeIntentCancelPath.MatchString(r.URL.Path):
		// a cancel under a key seen before is answered the key's first answer,
		// replayed as Stripe does, a server error included
		idempotencyKey := r.Header.Get("Idempotency-Key")
		self.intentCancelKeys = append(self.intentCancelKeys, idempotencyKey)
		if replay, ok := self.idempotentCancels[idempotencyKey]; ok && idempotencyKey != "" {
			w.Header().Set("Idempotent-Replayed", "true")
			w.WriteHeader(replay.status)
			json.NewEncoder(w).Encode(replay.body)
			return
		}
		reply := func(status int, body map[string]any) {
			if idempotencyKey != "" {
				self.idempotentCancels[idempotencyKey] = stripeCardCheckFakeAnswer{status: status, body: body}
			}
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(body)
		}
		id := stripeCardCheckFakeIntentCancelPath.FindStringSubmatch(r.URL.Path)[1]
		intent, ok := self.paymentIntents[id]
		switch {
		case 0 < self.intentCancelFailures:
			self.intentCancelFailures -= 1
			reply(http.StatusInternalServerError, map[string]any{"error": map[string]any{"type": "api_error", "message": "synthetic failure"}})
		case !ok:
			notFound()
		case intent["status"] != "requires_capture":
			reply(http.StatusBadRequest, map[string]any{"error": map[string]any{
				"type":    "invalid_request_error",
				"code":    "payment_intent_unexpected_state",
				"message": "You cannot cancel this PaymentIntent because it has a status of " + fmt.Sprint(intent["status"]) + ".",
			}})
		default:
			intent["status"] = "canceled"
			intent["cancellation_reason"] = r.PostForm.Get("cancellation_reason")
			self.releasedIntents = append(self.releasedIntents, id)
			reply(http.StatusOK, maps.Clone(intent))
		}

	case r.Method == http.MethodPost && stripeCardCheckFakeDetachPath.MatchString(r.URL.Path):
		id := stripeCardCheckFakeDetachPath.FindStringSubmatch(r.URL.Path)[1]
		paymentMethod, ok := self.paymentMethods[id]
		if !ok {
			notFound()
			return
		}
		paymentMethod["customer"] = nil
		self.detached = append(self.detached, id)
		answer(paymentMethod)

	default:
		notFound()
	}
}

// The subscription as Stripe answers it, with the asked fields expanded.
// stateLock must be held.
func (self *stripeCardCheckFake) subscriptionObject(sub map[string]any, expand map[string]bool) map[string]any {
	object := maps.Clone(sub)
	if expand["default_payment_method"] {
		if paymentMethodId, ok := sub["default_payment_method"].(string); ok {
			if paymentMethod, ok := self.paymentMethods[paymentMethodId]; ok {
				object["default_payment_method"] = paymentMethod
			}
		}
	}
	if expand["customer"] {
		if customerId, ok := sub["customer"].(string); ok {
			if customer, ok := self.customers[customerId]; ok {
				object["customer"] = customer
			}
		}
	}
	if expand["latest_invoice"] {
		if invoiceId, ok := sub["latest_invoice"].(string); ok {
			if invoice, ok := self.invoices[invoiceId]; ok {
				object["latest_invoice"] = invoice
			}
		}
	}
	return object
}
