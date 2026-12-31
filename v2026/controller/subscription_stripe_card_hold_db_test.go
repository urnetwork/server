package controller

// Root-cause tests of the holds after card testing and the daily caps on
// card purchase starts (owner, 2026-11-28). A burst of declined cards was
// only logged, so the network and the address behind it went on making
// Checkout sessions, and a network or an address could start a free trial
// (a $0 card check) ten times an hour, every hour. They drive the public
// endpoints and the webhook against a fake Stripe API and the real Redis
// and database, and name the refusal code by its value, so they compile and
// read the same before and after the change. Need the test database and
// redis (server.DefaultTestEnv).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A fake Stripe API that makes every Checkout session, lists a customer's
// sessions as the test names them, and opens billing portal sessions;
// anything else is not found. Safe for concurrent use.
type stripeCardHoldTestApi struct {
	stateLock       sync.Mutex
	sessionsCreated int
	// customer id -> the Checkout session ids Stripe lists for it
	customerSessionIds map[string][]string
}

func newStripeCardHoldTestApi(t testing.TB) *stripeCardHoldTestApi {
	api := &stripeCardHoldTestApi{
		customerSessionIds: map[string][]string{},
	}
	writeJson := func(w http.ResponseWriter, status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		api.stateLock.Lock()
		api.sessionsCreated += 1
		n := api.sessionsCreated
		api.stateLock.Unlock()
		writeJson(w, http.StatusOK, fmt.Sprintf(
			`{"id": "cs_synthetic_hold_%d", "object": "checkout.session", "client_secret": "cs_synthetic_hold_%d_secret", "ui_mode": "embedded", "status": "open"}`,
			n, n,
		))
	})
	mux.HandleFunc("GET /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		api.stateLock.Lock()
		checkoutSessionIds := append([]string{}, api.customerSessionIds[r.URL.Query().Get("customer")]...)
		api.stateLock.Unlock()
		data := []map[string]any{}
		for _, checkoutSessionId := range checkoutSessionIds {
			data = append(data, map[string]any{"id": checkoutSessionId, "object": "checkout.session"})
		}
		body, _ := json.Marshal(map[string]any{"object": "list", "data": data, "has_more": false})
		writeJson(w, http.StatusOK, string(body))
	})
	mux.HandleFunc("POST /v1/billing_portal/sessions", func(w http.ResponseWriter, r *http.Request) {
		writeJson(w, http.StatusOK, `{"id": "bps_synthetic_hold", "object": "billing_portal.session", "url": "https://billing.example/session/synthetic"}`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJson(w, http.StatusNotFound, `{"error": {"type": "invalid_request_error", "message": "not in the fake"}}`)
	})
	testServer := httptest.NewServer(mux)

	previousToken := stripeApiToken
	previousPublishableKey := stripePublishableKey
	previousBackend := stripe.GetBackend(stripe.APIBackend)
	previousBaseUrl := stripeApiBaseUrl
	previousTokenFunc := stripeApiTokenFunc
	stripeApiToken = func() string { return "sk_test_card_hold" }
	stripePublishableKey = func() string { return "pk_test_card_hold" }
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               stripe.String(testServer.URL),
		MaxNetworkRetries: stripe.Int64(0),
	}))
	stripeApiBaseUrl = testServer.URL
	stripeApiTokenFunc = func() string { return "sk_test_card_hold" }
	t.Cleanup(func() {
		stripeApiToken = previousToken
		stripePublishableKey = previousPublishableKey
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		stripeApiBaseUrl = previousBaseUrl
		stripeApiTokenFunc = previousTokenFunc
		testServer.Close()
	})
	return api
}

// Has Stripe list the session for the customer, as Checkout does for the
// customer it makes when the cards are entered.
func (self *stripeCardHoldTestApi) listForCustomer(customerId string, checkoutSessionId string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.customerSessionIds[customerId] = append(self.customerSessionIds[customerId], checkoutSessionId)
}

// How many Checkout sessions were made.
func (self *stripeCardHoldTestApi) created() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.sessionsCreated
}

// newStripePurchaseLimitTestNetwork calling from the address, with the
// monthly price of its tier known too.
func newStripeCardHoldTestNetwork(t testing.TB, ctx context.Context, name string, clientAddress string) *session.ClientSession {
	clientSession := newStripePurchaseLimitTestNetwork(t, ctx, name)
	clientSession.ClientAddress = clientAddress
	cacheKey := ResolvePriceTier(clientSession, "").Tier.Name + "/" + model.PlanMonthly
	if _, ok := stripeTierPriceCache.Load(cacheKey); !ok {
		stripeTierPriceCache.Store(cacheKey, "price_synthetic_hold_monthly")
		t.Cleanup(func() {
			stripeTierPriceCache.Delete(cacheKey)
		})
	}
	return clientSession
}

// An embedded, fully inline Checkout session for the item.
func stripeCardHoldTestCheckout(t testing.TB, clientSession *session.ClientSession, itemId string) *StripeCreateCheckoutSessionResult {
	result, err := StripeCreateCheckoutSession(&StripeCreateCheckoutSessionArgs{
		ItemId:               itemId,
		UiMode:               StripeUiModeEmbedded,
		RedirectOnCompletion: "never",
	}, clientSession)
	if err != nil {
		t.Fatalf("checkout of %s: %v", itemId, err)
	}
	return result
}

// A card tester runs six cards through the free trial of one Checkout
// session, whose customer Checkout made. The burst holds the network that
// made the session and the address it came from: the network's next
// checkout and payment sheet, from anywhere, and a new account's checkout
// from that address (its /29), are refused too_many_attempts before anything
// reaches Stripe, while another network from another address is not, and the
// held network's customer portal still opens. Before, the burst was only
// logged and every one of them made a session.
func TestStripeCardTestingBurstRefusesTheNetworkAndAddressBehindIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		api := newStripeCardHoldTestApi(t)
		tester := newStripeCardHoldTestNetwork(t, ctx, "cardholdtester", "198.51.100.120:40001")

		trial := stripeCardHoldTestCheckout(t, tester, StripeItemProYearly)
		if trial.Error != nil || trial.SessionId == "" {
			t.Fatalf("the card tester's checkout: %+v", trial.Error)
		}
		// Checkout makes the session's customer when the cards are entered;
		// the server never learns it
		api.listForCustomer("cus_synthetic_card_tester", trial.SessionId)

		burstLabels := map[string]string{"owner": "customer"}
		burstsBefore := stripeCardFailureTestCounter(t, "urnetwork_subscription_stripe_failure_bursts_total", burstLabels)
		webhookSession := session.Testing_CreateClientSession(ctx, nil)
		for i := range 6 {
			event := stripeWebhookEvent(t, "setup_intent.setup_failed", map[string]any{
				"id":       "seti_synthetic_card_tester",
				"object":   "setup_intent",
				"customer": "cus_synthetic_card_tester",
				"status":   "requires_payment_method",
				"last_setup_error": map[string]any{
					"code":           "card_declined",
					"decline_code":   "generic_decline",
					"type":           "card_error",
					"payment_method": map[string]any{"id": fmt.Sprintf("pm_synthetic_%d", i), "type": "card"},
				},
			})
			if result, err := StripeWebhook(event, webhookSession); err != nil || result == nil {
				t.Fatalf("setup_intent.setup_failed: %+v %v", result, err)
			}
		}
		if got := stripeCardFailureTestCounter(t, "urnetwork_subscription_stripe_failure_bursts_total", burstLabels) - burstsBefore; got != 1 {
			t.Fatalf("bursts counted %v, want 1 for the six declined cards", got)
		}
		created := api.created()

		// the tester's network, from a new address
		tester.ClientAddress = "203.0.113.9:40001"
		if refused := stripeCardHoldTestCheckout(t, tester, StripeItemProMonthly); refused.Error == nil || refused.Error.Code != "too_many_attempts" || refused.SessionId != "" {
			t.Fatalf("the network behind the burst must be refused too_many_attempts, got %+v %+v", refused, refused.Error)
		}
		sheet, err := StripePaymentSheet(&StripePaymentSheetArgs{Plan: model.PlanYearly}, tester)
		if err != nil || sheet.Error == nil || sheet.Error.Code != "too_many_attempts" {
			t.Fatalf("the payment sheet of the network behind the burst must be refused too_many_attempts, got %+v %v", sheet, err)
		}
		// a new account from the address the burst came from
		newAccount := newStripeCardHoldTestNetwork(t, ctx, "cardholdnewaccount", "198.51.100.121:40002")
		if refused := stripeCardHoldTestCheckout(t, newAccount, StripeItemProYearly); refused.Error == nil || refused.Error.Code != "too_many_attempts" {
			t.Fatalf("a new account from the address behind the burst must be refused too_many_attempts, got %+v", refused.Error)
		}
		if got := api.created(); got != created {
			t.Fatalf("a held purchase start made a session: %d sessions, want %d", got, created)
		}

		// another network from another address
		bystander := newStripeCardHoldTestNetwork(t, ctx, "cardholdbystander", "192.0.2.77:40001")
		if result := stripeCardHoldTestCheckout(t, bystander, StripeItemProYearly); result.Error != nil {
			t.Fatalf("a network from another address was refused: %+v", result.Error)
		}

		// managing a subscription is never held
		if err := model.CreateStripeCustomer("cus_synthetic_card_hold_portal", tester); err != nil {
			t.Fatal(err)
		}
		portal, err := StripeCreateCustomerPortal(&StripeCreateCustomerPortalArgs{}, tester)
		if err != nil || portal.Error != nil || portal.Url == "" {
			t.Fatalf("the held network's customer portal must open, got %+v %v", portal, err)
		}
	})
}

// A network starts at most 3 free trials a day, its payment sheets among
// them, and an address at most 10 whatever its accounts; another address is
// not held back. Each refusal is too_many_attempts, before anything reaches
// Stripe. Before, a network started a free trial ten times an hour.
func TestStripeFreeTrialsAreCappedPerNetworkAndAddressPerDay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		api := newStripeCardHoldTestApi(t)
		const address = "198.51.100.130:40001"

		first := newStripeCardHoldTestNetwork(t, ctx, "trialcapfirst", address)
		for i := range 3 {
			if result := stripeCardHoldTestCheckout(t, first, StripeItemProYearly); result.Error != nil {
				t.Fatalf("free trial %d was refused: %+v", i+1, result.Error)
			}
		}
		refused := stripeCardHoldTestCheckout(t, first, StripeItemProYearly)
		if refused.Error == nil || refused.Error.Code != "too_many_attempts" || !strings.Contains(refused.Error.Message, "free trial") {
			t.Fatalf("the fourth free trial of the day must be refused too_many_attempts, got %+v", refused.Error)
		}
		requireStripeRefusalLimit(t, "checkout", refused, "trial")
		sheet, err := StripePaymentSheet(&StripePaymentSheetArgs{Plan: model.PlanYearly}, first)
		if err != nil || sheet.Error == nil || sheet.Error.Code != "too_many_attempts" {
			t.Fatalf("the payment sheet's free trial shares the network's, got %+v %v", sheet, err)
		}
		requireStripeRefusalLimit(t, "payment sheet", sheet, "trial")

		// new accounts from the address: 10 free trials from it in all
		for _, name := range []string{"trialcapsecond", "trialcapthird"} {
			clientSession := newStripeCardHoldTestNetwork(t, ctx, name, address)
			for i := range 3 {
				if result := stripeCardHoldTestCheckout(t, clientSession, StripeItemProYearly); result.Error != nil {
					t.Fatalf("%s free trial %d was refused: %+v", name, i+1, result.Error)
				}
			}
		}
		fourth := newStripeCardHoldTestNetwork(t, ctx, "trialcapfourth", address)
		if result := stripeCardHoldTestCheckout(t, fourth, StripeItemProYearly); result.Error != nil {
			t.Fatalf("the tenth free trial from the address was refused: %+v", result.Error)
		}
		refused = stripeCardHoldTestCheckout(t, fourth, StripeItemProYearly)
		if refused.Error == nil || refused.Error.Code != "too_many_attempts" || !strings.Contains(refused.Error.Message, "network address") {
			t.Fatalf("the eleventh free trial from the address must be refused too_many_attempts, got %+v", refused.Error)
		}
		if got := api.created(); got != 10 {
			t.Fatalf("%d sessions made, want 10", got)
		}

		fourth.ClientAddress = "203.0.113.130:40001"
		if result := stripeCardHoldTestCheckout(t, fourth, StripeItemProYearly); result.Error != nil {
			t.Fatalf("another address is not held back: %+v", result.Error)
		}
	})
}

// Fails unless the answer's refusal names the limit (trial, or general for one that
// every card purchase meets) and a time to try again within a day: what a client
// words the refusal with.
func requireStripeRefusalLimit(t testing.TB, name string, result any, limit string) {
	t.Helper()
	wire, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	answer := struct {
		Error struct {
			Limit   string    `json:"limit"`
			RetryAt time.Time `json:"retry_at"`
		} `json:"error"`
	}{}
	if err := json.Unmarshal(wire, &answer); err != nil {
		t.Fatal(err)
	}
	now := server.NowUtc()
	if answer.Error.Limit != limit || !answer.Error.RetryAt.After(now) || answer.Error.RetryAt.After(now.Add(24*time.Hour+time.Minute)) {
		t.Fatalf("%s: refused by the limit %q until %s, want %q within a day of %s", name, answer.Error.Limit, answer.Error.RetryAt, limit, now)
	}
}

// An address starts at most 20 card purchases a day whatever its accounts:
// the 21st, a monthly plan of a third network, is refused too_many_attempts.
// Before, only each network's hourly budget limited them.
func TestStripeCardPurchasesAreCappedPerAddressPerDay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		api := newStripeCardHoldTestApi(t)
		const address = "198.51.100.140:40001"

		starts := 0
		for _, name := range []string{"addresscapfirst", "addresscapsecond", "addresscapthird"} {
			clientSession := newStripeCardHoldTestNetwork(t, ctx, name, address)
			for range 7 {
				starts += 1
				result := stripeCardHoldTestCheckout(t, clientSession, StripeItemProMonthly)
				if starts <= 20 && result.Error != nil {
					t.Fatalf("card purchase %d from the address was refused: %+v", starts, result.Error)
				}
				if starts == 21 && (result.Error == nil || result.Error.Code != "too_many_attempts" || !strings.Contains(result.Error.Message, "card purchase from your network address")) {
					t.Fatalf("the 21st card purchase of the day from the address must be refused too_many_attempts, got %+v", result.Error)
				}
				if starts == 21 {
					requireStripeRefusalLimit(t, "the 21st card purchase", result, "general")
				}
			}
		}
		if got := api.created(); got != 20 {
			t.Fatalf("%d sessions made, want 20", got)
		}
	})
}
