//go:build sidecar_pending

package controller

// A fake Stripe for Team's checkout and events (QUOTA-M6-02): prices, Checkout sessions, whose
// forms it records, invoices and subscriptions, read through the raw-HTTP seam and the stripe-go
// backend alike. Under -tags sidecar_pending, since a Team's tables are MG6's.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

const (
	testTeamPriceSeatsMonth = "price_synthetic_team_seats_month"
	testTeamPriceSeatsYear  = "price_synthetic_team_seats_year"
	testTeamPriceSeatMonth  = "price_synthetic_team_seat_month"
	testTeamPriceSeatYear   = "price_synthetic_team_seat_year"
	// a Team made before seats were bought up front
	testTeamPriceBase     = "price_synthetic_team_base"
	testTeamPriceSeats    = "price_synthetic_team_seats"
	testTeamPriceTransfer = "price_synthetic_team_transfer"
	testTeamPriceStorage  = "price_synthetic_team_storage"
)

type teamStripeTestEnv struct {
	stateLock            sync.Mutex
	prices               map[string]map[string]any
	invoices             map[string]map[string]any
	listedPaidInvoiceIds []string
	subscriptions        map[string]map[string]any
	cancellations        map[string]int
	// each cancellation's query, by subscription: a credited Pro's prorates
	cancellationQueries      map[string][]url.Values
	rejectNextCancellation   bool
	checkoutForms            []url.Values
	checkouts                []map[string]any
	checkoutKeys             map[string]int
	afterCheckoutList        func()
	afterSubscriptionRead    func(string)
	loseNextCheckoutResponse bool
	// changes of a subscription's items, in order, and what each charged
	updateForms   []url.Values
	updateCharges []int64
	updateKeys    map[string]int
	// the next change's charge is refused, or its answer is lost after it was made
	declineNextCharge      bool
	loseNextUpdateResponse bool
	// called once, when the next change arrives
	onNextUpdate func()
	// the next change whose key ends with this step is refused for another reason than the card
	refuseUpdateStep string
	// each customer's balance: credits are negative
	balances map[string][]map[string]any
	// the charges that paid invoices, by id, the refunds and the disputes, and the invoice of a payment
	// intent whose charge names none
	charges         map[string]map[string]any
	refunds         []map[string]any
	disputes        []map[string]any
	invoicePayments map[string]string
	// Stripe lists no checkout sessions: each listing is answered 503
	refuseCheckoutLists bool
	// called under the lock with each session that is asked to be closed, before it is; a status it returns is the answer
	onCheckoutExpire func(checkoutSession map[string]any) int

	testServer *httptest.Server
}

// Starts the fake with pro.yml's Team prices configured on both sides: the process's config and
// matching Stripe prices under team_prices' ids, with storage overage unpriced as it ships.
func newTeamStripeTestEnv(t testing.TB) *teamStripeTestEnv {
	env := &teamStripeTestEnv{
		prices:              map[string]map[string]any{},
		invoices:            map[string]map[string]any{},
		subscriptions:       map[string]map[string]any{},
		cancellations:       map[string]int{},
		cancellationQueries: map[string][]url.Values{},
		checkoutKeys:        map[string]int{},
		updateKeys:          map[string]int{},
		balances:            map[string][]map[string]any{},
		charges:             map[string]map[string]any{},
		invoicePayments:     map[string]string{},
	}
	writeJson := func(w http.ResponseWriter, status int, object any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(object)
	}
	notFound := func(w http.ResponseWriter) {
		writeJson(w, http.StatusNotFound, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "not found"}})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/customers", func(w http.ResponseWriter, r *http.Request) {
		writeJson(w, http.StatusOK, map[string]any{"id": "cus_synthetic_" + r.FormValue("metadata[network_id]"), "object": "customer"})
	})
	mux.HandleFunc("GET /v1/prices/{priceId}", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		price, ok := env.prices[r.PathValue("priceId")]
		env.stateLock.Unlock()
		if !ok {
			notFound(w)
			return
		}
		writeJson(w, http.StatusOK, price)
	})
	mux.HandleFunc("POST /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, err := url.ParseQuery(string(body))
		if err != nil {
			writeJson(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "bad form"}})
			return
		}
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		key := r.Header.Get("Idempotency-Key")
		if index, ok := env.checkoutKeys[key]; ok {
			if form.Encode() != env.checkoutForms[index].Encode() {
				writeJson(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "idempotency_error"}})
				return
			}
			writeJson(w, http.StatusOK, env.checkouts[index])
			return
		}
		env.checkoutKeys[key] = len(env.checkouts)
		env.checkoutForms = append(env.checkoutForms, form)
		sessionId := fmt.Sprintf("cs_synthetic_%d", len(env.checkoutForms))
		uiMode := form.Get("ui_mode")
		if uiMode == "" {
			uiMode = StripeUiModeHosted
		}
		expiresAt, _ := strconv.ParseInt(form.Get("expires_at"), 10, 64)
		// Stripe answers every key it was given
		metadata := map[string]string{}
		for name := range form {
			if key, ok := strings.CutPrefix(name, "metadata["); ok {
				metadata[strings.TrimSuffix(key, "]")] = form.Get(name)
			}
		}
		s := map[string]any{
			"id":                     sessionId,
			"object":                 "checkout.session",
			"customer":               form.Get("customer"),
			"mode":                   form.Get("mode"),
			"ui_mode":                uiMode,
			"status":                 "open",
			"client_reference_id":    form.Get("client_reference_id"),
			"redirect_on_completion": form.Get("redirect_on_completion"),
			"metadata":               metadata,
			"expires_at":             expiresAt,
			"created":                teamCheckoutNow().Unix(),
			"url":                    "https://checkout.stripe.example/c/" + sessionId,
			"client_secret":          sessionId + "_secret",
		}
		env.checkouts = append(env.checkouts, s)
		if env.loseNextCheckoutResponse {
			env.loseNextCheckoutResponse = false
			writeJson(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"type": "api_error", "message": "synthetic lost response"}})
			return
		}
		writeJson(w, http.StatusOK, s)
	})
	mux.HandleFunc("GET /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		if env.refuseCheckoutLists {
			env.stateLock.Unlock()
			writeJson(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"type": "api_error", "message": "synthetic refused listing"}})
			return
		}
		data := []any{}
		minCreated, _ := strconv.ParseInt(r.URL.Query().Get("created[gte]"), 10, 64)
		for i := len(env.checkouts) - 1; 0 <= i; i-- {
			if r.URL.Query().Has("payment_intent") {
				// a subscription's checkout has no payment intent of its own
				break
			}
			s := env.checkouts[i]
			if !r.URL.Query().Has("customer") || s["customer"] == r.URL.Query().Get("customer") {
				if minCreated > 0 && s["created"].(int64) < minCreated {
					continue
				}
				if s["status"] == "open" && s["expires_at"].(int64) <= teamCheckoutNow().Unix() {
					s["status"] = "expired"
				}
				listed := maps.Clone(s)
				delete(listed, "client_secret")
				data = append(data, listed)
			}
		}
		after := env.afterCheckoutList
		env.stateLock.Unlock()
		if after != nil && r.URL.Query().Has("created[gte]") {
			after()
		}
		writeJson(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false})
	})
	mux.HandleFunc("GET /v1/checkout/sessions/{sessionId}", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		for _, s := range env.checkouts {
			if s["id"] == r.PathValue("sessionId") {
				writeJson(w, http.StatusOK, s)
				return
			}
		}
		notFound(w)
	})
	// Only the paid invoices selected for the reconciler appear in its store-side listing.
	mux.HandleFunc("GET /v1/invoices", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		data := []any{}
		for _, id := range env.listedPaidInvoiceIds {
			invoice := env.invoices[id]
			data = append(data, map[string]any{"id": id, "total": invoice["total"], "currency": invoice["currency"], "customer": "cus_synthetic_" + invoice["subscription"].(string)})
		}
		writeJson(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false})
	})
	mux.HandleFunc("GET /v1/invoices/{invoiceId}", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		invoice, ok := env.invoices[r.PathValue("invoiceId")]
		served := map[string]any{}
		for key, value := range invoice {
			served[key] = value
		}
		// expanded, with the subscription as it is now
		if subscriptionId, _ := invoice["subscription"].(string); subscriptionId != "" {
			served["subscription"] = maps.Clone(env.subscriptions[subscriptionId])
		}
		env.stateLock.Unlock()
		if !ok {
			notFound(w)
			return
		}
		writeJson(w, http.StatusOK, served)
	})
	mux.HandleFunc("GET /v1/charges/{chargeId}", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		charge, ok := env.charges[r.PathValue("chargeId")]
		if !ok {
			notFound(w)
			return
		}
		writeJson(w, http.StatusOK, charge)
	})
	mux.HandleFunc("GET /v1/refunds", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		data := []any{}
		for _, refund := range env.refunds {
			if chargeId := r.URL.Query().Get("charge"); chargeId == "" || refund["charge"] == chargeId {
				data = append(data, refund)
			}
		}
		writeJson(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false})
	})
	mux.HandleFunc("GET /v1/disputes", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		data := []any{}
		for _, dispute := range env.disputes {
			data = append(data, dispute)
		}
		writeJson(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false})
	})
	mux.HandleFunc("GET /v1/disputes/{disputeId}", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		for _, dispute := range env.disputes {
			if dispute["id"] == r.PathValue("disputeId") {
				writeJson(w, http.StatusOK, dispute)
				return
			}
		}
		notFound(w)
	})
	mux.HandleFunc("GET /v1/invoice_payments", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		data := []any{}
		if invoiceId, ok := env.invoicePayments[r.URL.Query().Get("payment[payment_intent]")]; ok {
			data = append(data, map[string]any{"id": "inpay_" + invoiceId, "object": "invoice_payment", "invoice": invoiceId, "status": "paid"})
		}
		writeJson(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false})
	})
	mux.HandleFunc("GET /v1/subscriptions/{subscriptionId}", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		sub, ok := env.subscriptions[r.PathValue("subscriptionId")]
		sub = maps.Clone(sub)
		after := env.afterSubscriptionRead
		env.stateLock.Unlock()
		if !ok {
			notFound(w)
			return
		}
		if after != nil {
			after(r.PathValue("subscriptionId"))
		}
		writeJson(w, http.StatusOK, sub)
	})
	mux.HandleFunc("DELETE /v1/subscriptions/{subscriptionId}", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		id := r.PathValue("subscriptionId")
		sub := env.subscriptions[id]
		if sub == nil {
			notFound(w)
			return
		}
		if env.rejectNextCancellation {
			env.rejectNextCancellation = false
			writeJson(w, http.StatusServiceUnavailable, map[string]any{"error": "synthetic unavailable"})
			return
		}
		env.cancellations[id]++
		env.cancellationQueries[id] = append(env.cancellationQueries[id], r.URL.Query())
		sub["status"] = "canceled"
		sub["cancellation_details"] = map[string]any{"reason": stripeCancellationReasonRequested}
		writeJson(w, http.StatusOK, sub)
	})
	mux.HandleFunc("POST /v1/checkout/sessions/{sessionId}/expire", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		for _, s := range env.checkouts {
			if s["id"] == r.PathValue("sessionId") {
				if env.onCheckoutExpire != nil {
					if status := env.onCheckoutExpire(s); status != 0 {
						writeJson(w, status, map[string]any{"error": map[string]any{"type": "api_error", "message": "synthetic lost answer"}})
						return
					}
				}
				if s["status"] != "open" {
					writeJson(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "not open"}})
					return
				}
				s["status"] = "expired"
				writeJson(w, http.StatusOK, s)
				return
			}
		}
		notFound(w)
	})
	mux.HandleFunc("POST /v1/subscriptions/{subscriptionId}", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		sub := env.subscriptions[r.PathValue("subscriptionId")]
		if sub == nil {
			notFound(w)
			return
		}
		if onUpdate := env.onNextUpdate; onUpdate != nil {
			env.onNextUpdate = nil
			onUpdate()
		}
		key := r.Header.Get("Idempotency-Key")
		if index, ok := env.updateKeys[key]; ok && key != "" {
			if r.PostForm.Encode() != env.updateForms[index].Encode() {
				writeJson(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "idempotency_error"}})
				return
			}
			writeJson(w, http.StatusOK, sub)
			return
		}
		if step := env.refuseUpdateStep; step != "" && strings.HasSuffix(key, "/"+step) {
			env.refuseUpdateStep = ""
			writeJson(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "refused"}})
			return
		}
		items, charge := env.changedItemsWithLock(sub, "", r.PostForm)
		if r.PostForm.Get("proration_behavior") != "always_invoice" {
			charge = 0
		}
		if 0 < charge && env.declineNextCharge {
			// error_if_incomplete: nothing changes
			env.declineNextCharge = false
			writeJson(w, http.StatusPaymentRequired, map[string]any{"error": map[string]any{"type": "card_error", "code": "card_declined", "message": "declined"}})
			return
		}
		env.updateKeys[key] = len(env.updateForms)
		env.updateForms = append(env.updateForms, r.PostForm)
		env.updateCharges = append(env.updateCharges, charge)
		sub["items"] = map[string]any{"object": "list", "data": items}
		if cancel := r.PostForm.Get("cancel_at_period_end"); cancel != "" {
			sub["cancel_at_period_end"] = cancel == "true"
		}
		if env.loseNextUpdateResponse {
			env.loseNextUpdateResponse = false
			writeJson(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"type": "api_error", "message": "synthetic lost response"}})
			return
		}
		writeJson(w, http.StatusOK, sub)
	})
	mux.HandleFunc("POST /v1/invoices/create_preview", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		sub := env.subscriptions[r.PostForm.Get("subscription")]
		if sub == nil {
			notFound(w)
			return
		}
		_, total := env.changedItemsWithLock(sub, "subscription_details", r.PostForm)
		writeJson(w, http.StatusOK, map[string]any{"id": "upcoming_in_synthetic", "object": "invoice", "total": total, "currency": "usd"})
	})
	mux.HandleFunc("GET /v1/customers/{customerId}/balance_transactions", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		data := []any{}
		for _, entry := range env.balances[r.PathValue("customerId")] {
			data = append(data, entry)
		}
		writeJson(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false})
	})
	mux.HandleFunc("POST /v1/customers/{customerId}/balance_transactions", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		customerId := r.PathValue("customerId")
		amount, _ := strconv.ParseInt(r.PostForm.Get("amount"), 10, 64)
		entry := map[string]any{
			"id":       fmt.Sprintf("cbtxn_synthetic_%d", len(env.balances[customerId])+1),
			"object":   "customer_balance_transaction",
			"amount":   amount,
			"currency": r.PostForm.Get("currency"),
			"metadata": map[string]any{stripeMetadataTeamProPurchase: r.PostForm.Get("metadata[" + stripeMetadataTeamProPurchase + "]")},
		}
		env.balances[customerId] = append(env.balances[customerId], entry)
		writeJson(w, http.StatusOK, entry)
	})
	mux.HandleFunc("GET /v1/subscriptions/search", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		data := []any{}
		for _, sub := range env.subscriptions {
			metadata := sub["metadata"].(map[string]any)
			q := r.URL.Query().Get("query")
			if q == fmt.Sprintf("metadata['network_id']:'%s'", metadata["network_id"]) || q == "metadata['team']:'1'" && metadata["team"] == stripeTeamMark {
				data = append(data, sub)
			}
		}
		writeJson(w, http.StatusOK, map[string]any{"object": "search_result", "data": data, "has_more": false})
	})
	mux.HandleFunc("GET /v1/subscriptions", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		data := []any{}
		for _, sub := range env.subscriptions {
			if sub["customer"] == r.URL.Query().Get("customer") {
				data = append(data, sub)
			}
		}
		writeJson(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false})
	})
	env.testServer = httptest.NewServer(mux)

	previousBaseUrl := stripeApiBaseUrl
	previousTokenFunc := stripeApiTokenFunc
	previousToken := stripeApiToken
	previousPublishableKey := stripePublishableKey
	previousBackend := stripe.GetBackend(stripe.APIBackend)
	previousTeamPrices := stripeTeamPrices
	previousCheckoutUrls := stripeCheckoutUrls
	stripeApiBaseUrl = env.testServer.URL
	stripeApiTokenFunc = func() string { return "sk_test_team" }
	stripeApiToken = func() string { return "sk_test_team" }
	stripePublishableKey = func() string { return "pk_test_team" }
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               stripe.String(env.testServer.URL),
		MaxNetworkRetries: stripe.Int64(0),
	}))
	stripeTeamPrices = func() StripeTeamPrices {
		return StripeTeamPrices{
			SeatsMonth:      testTeamPriceSeatsMonth,
			SeatsYear:       testTeamPriceSeatsYear,
			SeatMonth:       testTeamPriceSeatMonth,
			SeatYear:        testTeamPriceSeatYear,
			Base:            testTeamPriceBase,
			Seats:           testTeamPriceSeats,
			TransferOverage: testTeamPriceTransfer,
			StorageOverage:  testTeamPriceStorage,
		}
	}
	stripeCheckoutUrls = func() StripeCheckoutUrls {
		return StripeCheckoutUrls{
			SuccessUrl: "https://ur.example/checkout/success",
			CancelUrl:  "https://ur.example/checkout/cancel",
			ReturnUrl:  "https://ur.example/checkout/return",
		}
	}
	restoreTeamPrices := model.Testing_SetTeamPrices(testTeamPrices())
	t.Cleanup(func() {
		restoreTeamPrices()
		stripeApiBaseUrl = previousBaseUrl
		stripeApiTokenFunc = previousTokenFunc
		stripeApiToken = previousToken
		stripePublishableKey = previousPublishableKey
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		stripeTeamPrices = previousTeamPrices
		stripeCheckoutUrls = previousCheckoutUrls
		env.testServer.Close()
	})

	for priceId, interval := range map[string]string{
		testTeamPriceSeatsMonth: "month",
		testTeamPriceSeatMonth:  "month",
		testTeamPriceSeatsYear:  "year",
		testTeamPriceSeatYear:   "year",
	} {
		env.setPrice(priceId, map[string]any{
			"billing_scheme":      "per_unit",
			"unit_amount":         testTeamPriceCents[priceId],
			"unit_amount_decimal": strconv.FormatInt(testTeamPriceCents[priceId], 10),
			"recurring":           map[string]any{"interval": interval, "interval_count": 1, "usage_type": "licensed"},
		})
	}
	env.setPrice(testTeamPriceBase, map[string]any{
		"billing_scheme":      "per_unit",
		"unit_amount":         10000,
		"unit_amount_decimal": "10000",
		"recurring":           map[string]any{"interval": "month", "interval_count": 1, "usage_type": "licensed"},
	})
	env.setPrice(testTeamPriceSeats, map[string]any{
		"billing_scheme": "tiered",
		"tiers_mode":     "graduated",
		"tiers": []any{
			map[string]any{"up_to": 5, "unit_amount": 0, "unit_amount_decimal": "0"},
			map[string]any{"up_to": nil, "unit_amount": 2000, "unit_amount_decimal": "2000"},
		},
		"recurring": map[string]any{"interval": "month", "interval_count": 1, "usage_type": "metered", "meter": "mtr_synthetic_seats"},
	})
	env.setPrice(testTeamPriceTransfer, map[string]any{
		"billing_scheme":      "per_unit",
		"unit_amount_decimal": "0.29296875",
		"recurring":           map[string]any{"interval": "month", "interval_count": 1, "usage_type": "metered", "meter": "mtr_synthetic_transfer"},
	})
	env.setPrice(testTeamPriceStorage, map[string]any{
		"billing_scheme":      "per_unit",
		"unit_amount_decimal": "0.065753424658",
		"recurring":           map[string]any{"interval": "month", "interval_count": 1, "usage_type": "metered", "meter": "mtr_synthetic_storage"},
	})
	return env
}

// The decided prices, in cents.
var testTeamPriceCents = map[string]int64{
	testTeamPriceSeatsMonth: 1000,
	testTeamPriceSeatMonth:  1000,
	testTeamPriceSeatsYear:  8000,
	testTeamPriceSeatYear:   8000,
}

// A subscription's items after a form's change of them, and what Stripe would charge for it now,
// prorated from the form's proration_date to the period's end, as Stripe prorates by the second.
func (self *teamStripeTestEnv) changedItemsWithLock(sub map[string]any, prefix string, form url.Values) (items []any, charge int64) {
	field := func(names ...string) string {
		key := ""
		for i, name := range append([]string{prefix}, names...) {
			switch {
			case name == "":
			case key == "" && (i == 0 || prefix == ""):
				key = name
			default:
				key += "[" + name + "]"
			}
		}
		return form.Get(key)
	}
	for _, item := range sub["items"].(map[string]any)["data"].([]any) {
		items = append(items, maps.Clone(item.(map[string]any)))
	}
	start, _ := sub["test_period_start"].(time.Time)
	end, _ := sub["test_period_end"].(time.Time)
	prorationDate, _ := strconv.ParseInt(field("proration_date"), 10, 64)
	share := func(cents int64) int64 {
		period := end.Unix() - start.Unix()
		if period <= 0 {
			return 0
		}
		return (cents*(end.Unix()-prorationDate) + period/2) / period
	}
	quantity, _ := strconv.ParseInt(field("items", "0", "quantity"), 10, 64)
	if id := field("items", "0", "id"); id != "" {
		kept := []any{}
		for _, item := range items {
			held := item.(map[string]any)
			if held["id"] == id {
				priceId := held["price"].(map[string]any)["id"].(string)
				charge = share((quantity - held["quantity"].(int64)) * testTeamPriceCents[priceId])
				if field("items", "0", "deleted") == "true" {
					charge = 0
					continue
				}
				held["quantity"] = quantity
			}
			kept = append(kept, held)
		}
		items = kept
	} else if priceId := field("items", "0", "price"); priceId != "" {
		charge = share(quantity * testTeamPriceCents[priceId])
		items = append(items, map[string]any{"id": "si_" + priceId, "object": "subscription_item", "price": map[string]any{"id": priceId, "object": "price"}, "quantity": quantity})
	}
	return
}

// Sets what the subscription bills by the seat, and its running period.
func (self *teamStripeTestEnv) setSubscriptionSeats(subscriptionId string, year bool, base bool, furtherSeats int64, start time.Time, end time.Time) {
	seatsPriceId, seatPriceId := testTeamPriceSeatsMonth, testTeamPriceSeatMonth
	if year {
		seatsPriceId, seatPriceId = testTeamPriceSeatsYear, testTeamPriceSeatYear
	}
	items := []any{}
	if base {
		items = append(items, map[string]any{"id": "si_" + seatsPriceId, "object": "subscription_item", "price": map[string]any{"id": seatsPriceId, "object": "price"}, "quantity": int64(1)})
	}
	if 0 < furtherSeats {
		items = append(items, map[string]any{"id": "si_" + seatPriceId, "object": "subscription_item", "price": map[string]any{"id": seatPriceId, "object": "price"}, "quantity": furtherSeats})
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	sub := self.subscriptions[subscriptionId]
	sub["items"] = map[string]any{"object": "list", "data": items}
	sub["test_period_start"], sub["test_period_end"] = start, end
}

// The changes of items made so far, what each charged, and the quantity of further seats now.
func (self *teamStripeTestEnv) seatUpdates(subscriptionId string) (forms []url.Values, charges []int64, furtherSeats int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, item := range self.subscriptions[subscriptionId]["items"].(map[string]any)["data"].([]any) {
		held := item.(map[string]any)
		if priceId := held["price"].(map[string]any)["id"]; priceId == testTeamPriceSeatMonth || priceId == testTeamPriceSeatYear {
			furtherSeats = held["quantity"].(int64)
		}
	}
	return append([]url.Values{}, self.updateForms...), append([]int64{}, self.updateCharges...), furtherSeats
}

// Sets the charge that paid the invoice, refundedCents of it given back.
func (self *teamStripeTestEnv) setCharge(invoiceId string, cents int64, refundedCents int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.charges["ch_"+invoiceId] = map[string]any{
		"id": "ch_" + invoiceId, "object": "charge", "invoice": invoiceId, "payment_intent": "pi_" + invoiceId,
		"amount": cents, "amount_refunded": refundedCents, "captured": true,
	}
}

// Leaves the invoice out of its charge, as Stripe's API versions from 2025-03-31 do.
func (self *teamStripeTestEnv) unnameChargeInvoice(invoiceId string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.charges["ch_"+invoiceId], "invoice")
	self.invoicePayments["pi_"+invoiceId] = invoiceId
}

// Lists a refund, or a dispute, of the invoice's charge.
func (self *teamStripeTestEnv) addRefund(invoiceId string, refundId string, cents int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refunds = append(self.refunds, map[string]any{"id": refundId, "object": "refund", "charge": "ch_" + invoiceId, "amount": cents, "status": "succeeded"})
}

func (self *teamStripeTestEnv) setDispute(invoiceId string, disputeId string, status string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, dispute := range self.disputes {
		if dispute["id"] == disputeId {
			dispute["status"] = status
			return
		}
	}
	self.disputes = append(self.disputes, map[string]any{
		"id": disputeId, "object": "dispute", "charge": "ch_" + invoiceId, "payment_intent": "pi_" + invoiceId,
		"amount": self.charges["ch_"+invoiceId]["amount"], "status": status,
	})
}

// The customer's credits, in cents.
func (self *teamStripeTestEnv) customerCredits(customerId string) (credits []int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, entry := range self.balances[customerId] {
		credits = append(credits, -entry["amount"].(int64))
	}
	return
}

// Sets a live USD price with the given fields.
func (self *teamStripeTestEnv) setPrice(priceId string, fields map[string]any) {
	price := map[string]any{
		"id":       priceId,
		"object":   "price",
		"active":   true,
		"currency": "usd",
	}
	for key, value := range fields {
		price[key] = value
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.prices[priceId] = price
}

// The Checkout session forms posted so far.
func (self *teamStripeTestEnv) postedCheckoutForms() []url.Values {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]url.Values{}, self.checkoutForms...)
}

func (self *teamStripeTestEnv) confirmedCancellations() map[string]int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return maps.Clone(self.cancellations)
}

// The queries of the subscription's confirmed cancellations, in order.
func (self *teamStripeTestEnv) cancellationQueriesOf(subscriptionId string) []url.Values {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]url.Values{}, self.cancellationQueries[subscriptionId]...)
}

// Names the Pro subscription a Team subscription credits in its metadata, as checkout does.
func (self *teamStripeTestEnv) setSubscriptionProCredit(subscriptionId string, proSubscriptionId string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.subscriptions[subscriptionId]["metadata"].(map[string]any)[stripeMetadataTeamProCredit] = proSubscriptionId
}

// Sets a subscription in `status`, with the network and, for a Team's, the team mark in its
// metadata.
func (self *teamStripeTestEnv) setSubscription(subscriptionId string, networkId server.Id, team bool, status string) {
	metadata := map[string]any{"network_id": networkId.String()}
	if team {
		metadata[stripeMetadataTeam] = stripeTeamMark
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.subscriptions[subscriptionId] = map[string]any{
		"id":       subscriptionId,
		"object":   "subscription",
		"status":   status,
		"customer": "cus_synthetic_" + subscriptionId,
		"metadata": metadata,
		"items":    map[string]any{"object": "list", "data": []any{}},
	}
}

func (self *teamStripeTestEnv) setSubscriptionStatus(subscriptionId string, status string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.subscriptions[subscriptionId]["status"] = status
}

// An invoice line of a subscription item.
func testTeamInvoiceLine(subscriptionId string, priceId string, amount int64, start time.Time, end time.Time) map[string]any {
	return map[string]any{
		"id":           "il_" + server.NewId().String(),
		"object":       "line_item",
		"type":         "subscription",
		"subscription": subscriptionId,
		"amount":       amount,
		"currency":     "usd",
		"price":        map[string]any{"id": priceId},
		"period":       map[string]any{"start": start.Unix(), "end": end.Unix()},
	}
}

// Sets the subscription's invoice as Stripe reports it now. An open invoice has one failed
// attempt and another to come. A paid invoice took its total (amount_paid), which main's
// grace reads to tell a paid period from a trial's (stripeInvoiceTookPayment).
func (self *teamStripeTestEnv) setInvoice(invoiceId string, subscriptionId string, status string, billingReason string, total int64, lines ...map[string]any) {
	created := server.NowUtc().Add(-time.Hour)
	amountPaid := int64(0)
	if status == "paid" {
		amountPaid = total
	}
	invoice := map[string]any{
		"id":                 invoiceId,
		"object":             "invoice",
		"status":             status,
		"paid":               status == "paid",
		"billing_reason":     billingReason,
		"attempt_count":      0,
		"hosted_invoice_url": "https://invoice.stripe.com/i/acct_synthetic/" + invoiceId,
		"amount_due":         total,
		"amount_paid":        amountPaid,
		"total":              total,
		"currency":           "usd",
		"created":            created.Unix(),
		"customer":           map[string]any{"id": "cus_synthetic_" + subscriptionId, "object": "customer", "email": ""},
		"subscription":       subscriptionId,
		"lines":              map[string]any{"object": "list", "data": lines, "has_more": false},
	}
	if status == "open" {
		invoice["attempt_count"] = 1
		invoice["next_payment_attempt"] = created.Add(3 * 24 * time.Hour).Unix()
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.invoices[invoiceId] = invoice
}

// A team network, as team-create leaves it, and a session of its owner of record's network
// credential.
func newTeamStripeTestNetwork(t testing.TB, ctx context.Context) (server.Id, *session.ClientSession) {
	networkId := server.NewId()
	userId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, "team-"+networkId.String(), userId)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, networkId))
	})
	clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
		NetworkId: networkId,
		UserId:    userId,
	})
	return networkId, clientSession
}

// Delivers an invoice event of the invoice as the fake holds it.
func (self *teamStripeTestEnv) deliverInvoiceEvent(t testing.TB, clientSession *session.ClientSession, eventType string, invoiceId string) {
	t.Helper()
	self.stateLock.Lock()
	invoice := self.invoices[invoiceId]
	object := map[string]any{
		"id":             invoiceId,
		"object":         "invoice",
		"total":          invoice["total"],
		"currency":       invoice["currency"],
		"billing_reason": invoice["billing_reason"],
		"status":         invoice["status"],
		"customer":       "cus_synthetic_" + invoice["subscription"].(string),
	}
	self.stateLock.Unlock()
	result, err := StripeWebhook(stripeWebhookEvent(t, eventType, object), clientSession)
	if err != nil || result == nil {
		t.Fatalf("%s for %s: %+v %v", eventType, invoiceId, result, err)
	}
}

// Delivers customer.subscription.updated of the subscription as the fake holds it.
func (self *teamStripeTestEnv) deliverSubscriptionUpdated(t testing.TB, clientSession *session.ClientSession, subscriptionId string) {
	t.Helper()
	self.stateLock.Lock()
	object := maps.Clone(self.subscriptions[subscriptionId])
	self.stateLock.Unlock()
	result, err := StripeWebhook(stripeWebhookEvent(t, "customer.subscription.updated", object), clientSession)
	if err != nil || result == nil {
		t.Fatalf("customer.subscription.updated for %s: %+v %v", subscriptionId, result, err)
	}
}

// Delivers customer.subscription.deleted of the subscription as the fake holds it.
func (self *teamStripeTestEnv) deliverSubscriptionDeleted(t testing.TB, clientSession *session.ClientSession, subscriptionId string) {
	t.Helper()
	self.stateLock.Lock()
	object := map[string]any{}
	for key, value := range self.subscriptions[subscriptionId] {
		object[key] = value
	}
	self.stateLock.Unlock()
	result, err := StripeWebhook(stripeWebhookEvent(t, "customer.subscription.deleted", object), clientSession)
	if err != nil || result == nil {
		t.Fatalf("customer.subscription.deleted for %s: %+v %v", subscriptionId, result, err)
	}
}

// A transfer balance of the network, as the tests read it.
type testTeamBalance struct {
	grantKind string
	tier      string
	pro       bool
	startTime time.Time
	endTime   time.Time
}

func testTeamBalances(t testing.TB, ctx context.Context, networkId server.Id) (balances []*testTeamBalance) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(
			ctx,
			`SELECT COALESCE(grant_kind, ''), COALESCE(tier, ''), pro, start_time, end_time FROM transfer_balance WHERE network_id = $1 ORDER BY start_time, grant_kind`,
			networkId,
		)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				balance := &testTeamBalance{}
				server.Raise(rows.Scan(&balance.grantKind, &balance.tier, &balance.pro, &balance.startTime, &balance.endTime))
				balance.startTime = balance.startTime.UTC()
				balance.endTime = balance.endTime.UTC()
				balances = append(balances, balance)
			}
		})
	})
	return
}

// The network's balance of the kind that starts at startTime, nil when there is none.
func testTeamBalanceAt(balances []*testTeamBalance, grantKind string, startTime time.Time) *testTeamBalance {
	for _, balance := range balances {
		if balance.grantKind == grantKind && balance.startTime.Equal(startTime) {
			return balance
		}
	}
	return nil
}

// The network's renewals of the type, as (start, end, revenue) rows by start.
type testTeamRenewal struct {
	startTime     time.Time
	endTime       time.Time
	netRevenue    model.NanoCents
	transactionId string
}

func testTeamRenewals(t testing.TB, ctx context.Context, networkId server.Id, subscriptionType string) (renewals []*testTeamRenewal) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(
			ctx,
			`SELECT start_time, end_time, net_revenue_nano_cents, COALESCE(transaction_id, '') FROM subscription_renewal WHERE network_id = $1 AND subscription_type = $2 ORDER BY start_time`,
			networkId,
			subscriptionType,
		)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				renewal := &testTeamRenewal{}
				server.Raise(rows.Scan(&renewal.startTime, &renewal.endTime, &renewal.netRevenue, &renewal.transactionId))
				renewal.startTime = renewal.startTime.UTC()
				renewal.endTime = renewal.endTime.UTC()
				renewals = append(renewals, renewal)
			}
		})
	})
	return
}

// Sets the clock the Stripe handlers read until the returned restore function runs.
func testSetStripeDunningNow(now time.Time) func() {
	previous := stripeDunningNow
	stripeDunningNow = func() time.Time { return now }
	return func() { stripeDunningNow = previous }
}
