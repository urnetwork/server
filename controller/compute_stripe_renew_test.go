//go:build sidecar_pending

package controller

// Auto-renew's Stripe against a fake Stripe (BAL-M12-11; DESIGN-COMPUTE §9.5, §9.8, §48.5, §48.6; TIER-2, TIER-8 and
// TIER-11's grant part on Stripe): a top-up sent off-session on the payer's saved card under the job's key, its card
// errors read as answers; a compute tier's Checkout in subscription mode at its one price carrying its metadata onto
// the subscription, and a tier on Stripe changed in place, an upgrade prorated at once and a downgrade at the renewal;
// and the renewals' webhook events, a top-up's success, a tier's completion replacing the network's Pro subscription
// with proration, its paid invoice crediting the month's grant and granting the period's Pro once, an upgrade's
// prorated invoice the difference, and its deletion, each taken by compute's branch, crediting once however often
// delivered, so none reaches Pro's handlers. Under -tags sidecar_pending, since the ledger's tables are MG-C1's.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	servermodel "github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

// A fake Stripe for auto-renew's calls: PaymentIntents made and read, a planned card error, payment methods and their
// detach, Checkout sessions, customers, subscriptions and their cancel, invoice payments and refunds.
type testComputeRenewFake struct {
	stateLock     sync.Mutex
	intents       map[string]map[string]any
	intentForms   map[string]url.Values
	keys          map[string]string
	cardError     string
	sessionForms  []url.Values
	subscriptions map[string]string
	// whole subscriptions where a test sets one: what a retrieve and a search answer
	staleSubscriptions  []any
	subscriptionObjects map[string]map[string]any
	// run once, before the next retrieve answers with the subscription as it was: a change on Stripe meanwhile
	duringRetrieve func()
	updates        map[string][]url.Values
	// each subscription update's form and answer under its idempotency key, which another form is refused under
	updateKeys map[string]*testComputeRenewUpdate
	// the key of each update made, in order
	updateKeyOrder []string
	// a card that pays for no update of a subscription
	updateDeclined bool
	cancelled      []string
	cancelForms    []url.Values
	detached       []string
	invoiceIntent  map[string]string
	invoiceStatus  map[string]string
	refunds        []url.Values
	// what a list of refunds by their time answers, each with its created
	refundsByTime []map[string]any
	// the code each refund is refused with, "" for none
	refundError string
	// each Checkout session's status, by its id
	sessionStatus map[string]string
	server        *httptest.Server
}

// A subscription update as Stripe keeps it under its key, a refusal too.
type testComputeRenewUpdate struct {
	form   string
	status int
	answer map[string]any
}

func newTestComputeRenewFake(t testing.TB) *testComputeRenewFake {
	fake := &testComputeRenewFake{
		intents: map[string]map[string]any{}, intentForms: map[string]url.Values{}, keys: map[string]string{},
		subscriptions: map[string]string{}, invoiceIntent: map[string]string{}, invoiceStatus: map[string]string{}, sessionStatus: map[string]string{},
		subscriptionObjects: map[string]map[string]any{}, updates: map[string][]url.Values{}, updateKeys: map[string]*testComputeRenewUpdate{},
	}
	writeJson := func(w http.ResponseWriter, status int, object any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(object)
	}
	form := func(r *http.Request) url.Values {
		body, _ := io.ReadAll(r.Body)
		values, _ := url.ParseQuery(string(body))
		return values
	}
	metadataOf := func(values url.Values) map[string]any {
		metadata := map[string]any{}
		for key, value := range values {
			if strings.HasPrefix(key, "metadata[") {
				metadata[strings.TrimSuffix(strings.TrimPrefix(key, "metadata["), "]")] = value[0]
			}
		}
		return metadata
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/payment_intents", func(w http.ResponseWriter, r *http.Request) {
		values := form(r)
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		if id, ok := fake.keys[r.Header.Get("Idempotency-Key")]; ok {
			writeJson(w, http.StatusOK, fake.intents[id])
			return
		}
		id := fmt.Sprintf("pi_synthetic_renew_%d", len(fake.intents)+1)
		amount := values.Get("amount")
		intent := map[string]any{
			"id": id, "object": "payment_intent", "status": "succeeded", "amount": json.Number(amount), "amount_received": json.Number(amount),
			"currency": values.Get("currency"), "metadata": metadataOf(values),
			"payment_method": map[string]any{"id": values.Get("payment_method"), "object": "payment_method", "card": map[string]any{"fingerprint": "fp_synthetic_renew"}},
		}
		fake.intents[id] = intent
		fake.intentForms[id] = values
		fake.keys[r.Header.Get("Idempotency-Key")] = id
		if fake.cardError != "" {
			intent["status"] = "requires_payment_method"
			writeJson(w, http.StatusPaymentRequired, map[string]any{"error": map[string]any{
				"type": "card_error", "code": fake.cardError, "message": "synthetic", "payment_intent": intent,
			}})
			return
		}
		writeJson(w, http.StatusOK, intent)
	})
	mux.HandleFunc("GET /v1/payment_intents/{intentId}", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		intent, ok := fake.intents[r.PathValue("intentId")]
		if !ok {
			writeJson(w, http.StatusNotFound, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing"}})
			return
		}
		writeJson(w, http.StatusOK, intent)
	})
	mux.HandleFunc("GET /v1/payment_methods/{methodId}", func(w http.ResponseWriter, r *http.Request) {
		writeJson(w, http.StatusOK, map[string]any{
			"id": r.PathValue("methodId"), "object": "payment_method", "customer": map[string]any{"id": "cus_synthetic_renew", "object": "customer"},
			"card": map[string]any{"fingerprint": "fp_synthetic_" + r.PathValue("methodId")},
		})
	})
	mux.HandleFunc("POST /v1/payment_methods/{methodId}/detach", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		fake.detached = append(fake.detached, r.PathValue("methodId"))
		writeJson(w, http.StatusOK, map[string]any{"id": r.PathValue("methodId"), "object": "payment_method"})
	})
	mux.HandleFunc("GET /v1/customers/search", func(w http.ResponseWriter, r *http.Request) {
		writeJson(w, http.StatusOK, map[string]any{"object": "search_result", "data": []any{}, "has_more": false})
	})
	mux.HandleFunc("POST /v1/customers", func(w http.ResponseWriter, r *http.Request) {
		writeJson(w, http.StatusOK, map[string]any{"id": "cus_synthetic_renew", "object": "customer", "metadata": metadataOf(form(r))})
	})
	mux.HandleFunc("POST /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		values := form(r)
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		fake.sessionForms = append(fake.sessionForms, values)
		id := fmt.Sprintf("cs_synthetic_renew_%d", len(fake.sessionForms))
		fake.sessionStatus[id] = "open"
		writeJson(w, http.StatusOK, map[string]any{
			"id": id, "object": "checkout.session",
			"url": "https://checkout.stripe.com/c/pay/cs_synthetic_renew", "expires_at": 4102444800,
		})
	})
	mux.HandleFunc("GET /v1/checkout/sessions/{sessionId}", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		status, ok := fake.sessionStatus[r.PathValue("sessionId")]
		if !ok {
			writeJson(w, http.StatusNotFound, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing"}})
			return
		}
		writeJson(w, http.StatusOK, map[string]any{
			"id": r.PathValue("sessionId"), "object": "checkout.session", "status": status,
			"url": "https://checkout.stripe.com/c/pay/cs_synthetic_renew", "expires_at": 4102444800,
		})
	})
	mux.HandleFunc("GET /v1/subscriptions/search", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		data := append([]any{}, fake.staleSubscriptions...)
		for _, object := range fake.subscriptionObjects {
			metadata, _ := object["metadata"].(map[string]any)
			if networkId, _ := metadata["network_id"].(string); networkId != "" && strings.Contains(r.URL.Query().Get("query"), "'"+networkId+"'") {
				data = append(data, object)
			}
		}
		writeJson(w, http.StatusOK, map[string]any{"object": "search_result", "data": data, "has_more": false})
	})
	mux.HandleFunc("POST /v1/subscriptions/{subscriptionId}", func(w http.ResponseWriter, r *http.Request) {
		values := form(r)
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		id := r.PathValue("subscriptionId")
		object, ok := fake.subscriptionObjects[id]
		if !ok {
			writeJson(w, http.StatusNotFound, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing"}})
			return
		}
		key := r.Header.Get("Idempotency-Key")
		if kept, ok := fake.updateKeys[key]; ok {
			if kept.form != values.Encode() {
				writeJson(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "idempotency_error", "message": "synthetic: other parameters under this key"}})
				return
			}
			writeJson(w, kept.status, kept.answer)
			return
		}
		update := &testComputeRenewUpdate{form: values.Encode()}
		if fake.updateDeclined {
			update.status = http.StatusPaymentRequired
			update.answer = map[string]any{"error": map[string]any{"type": "card_error", "code": "card_declined", "message": "synthetic"}}
		} else {
			fake.updates[id] = append(fake.updates[id], values)
			fake.updateKeyOrder = append(fake.updateKeyOrder, key)
			// a new object, so a retrieve answers with the subscription as it was when it began
			changed := maps.Clone(object)
			if metadata := metadataOf(values); 0 < len(metadata) {
				changed["metadata"] = metadata
			}
			if values.Get("cancel_at_period_end") == "true" {
				changed["cancel_at_period_end"] = true
			}
			// a trial is a period of its own, from now until its end
			if trialEnd := values.Get("trial_end"); trialEnd != "" {
				changed["status"] = "trialing"
				if items, ok := object["items"].(map[string]any); ok {
					item := maps.Clone(items["data"].([]any)[0].(map[string]any))
					item["current_period_start"], item["current_period_end"] = server.NowUtc().Unix(), json.Number(trialEnd)
					items = maps.Clone(items)
					items["data"] = []any{item}
					changed["items"] = items
				}
			}
			fake.subscriptionObjects[id] = changed
			update.status, update.answer = http.StatusOK, changed
		}
		fake.updateKeys[key] = update
		writeJson(w, update.status, update.answer)
	})
	mux.HandleFunc("GET /v1/subscriptions/{subscriptionId}", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		if object, ok := fake.subscriptionObjects[r.PathValue("subscriptionId")]; ok {
			if during := fake.duringRetrieve; during != nil {
				fake.duringRetrieve = nil
				fake.stateLock.Unlock()
				during()
				fake.stateLock.Lock()
			}
			writeJson(w, http.StatusOK, object)
			return
		}
		status, ok := fake.subscriptions[r.PathValue("subscriptionId")]
		if !ok {
			writeJson(w, http.StatusNotFound, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing"}})
			return
		}
		writeJson(w, http.StatusOK, map[string]any{"id": r.PathValue("subscriptionId"), "object": "subscription", "status": status})
	})
	mux.HandleFunc("DELETE /v1/subscriptions/{subscriptionId}", func(w http.ResponseWriter, r *http.Request) {
		values := form(r)
		for key, value := range r.URL.Query() {
			values[key] = value
		}
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		fake.subscriptions[r.PathValue("subscriptionId")] = "canceled"
		if object, ok := fake.subscriptionObjects[r.PathValue("subscriptionId")]; ok {
			object["status"] = "canceled"
		}
		fake.cancelled = append(fake.cancelled, r.PathValue("subscriptionId"))
		fake.cancelForms = append(fake.cancelForms, values)
		writeJson(w, http.StatusOK, map[string]any{"id": r.PathValue("subscriptionId"), "object": "subscription", "status": "canceled"})
	})
	mux.HandleFunc("GET /v1/invoices/{invoiceId}", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		writeJson(w, http.StatusOK, map[string]any{"id": r.PathValue("invoiceId"), "object": "invoice", "status": fake.invoiceStatus[r.PathValue("invoiceId")]})
	})
	mux.HandleFunc("GET /v1/invoice_payments", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		data := []any{}
		if intentId, ok := fake.invoiceIntent[r.URL.Query().Get("invoice")]; ok {
			data = append(data, map[string]any{
				"id": "inpay_synthetic", "object": "invoice_payment", "status": "paid",
				"payment": map[string]any{"type": "payment_intent", "payment_intent": map[string]any{"id": intentId, "object": "payment_intent"}},
			})
		}
		writeJson(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false})
	})
	mux.HandleFunc("GET /v1/refunds", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		data := []any{}
		if since, err := strconv.ParseInt(r.URL.Query().Get("created[gte]"), 10, 64); err == nil {
			for _, refund := range fake.refundsByTime {
				if since <= refund["created"].(int64) {
					data = append(data, refund)
				}
			}
			writeJson(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false})
			return
		}
		for index, values := range fake.refunds {
			if values.Get("payment_intent") == r.URL.Query().Get("payment_intent") {
				data = append(data, map[string]any{
					"id": fmt.Sprintf("re_synthetic_renew_%d", index+1), "object": "refund", "status": "succeeded",
					"payment_intent": values.Get("payment_intent"), "amount": json.Number(values.Get("amount")), "metadata": metadataOf(values),
				})
			}
		}
		writeJson(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false})
	})
	mux.HandleFunc("POST /v1/refunds", func(w http.ResponseWriter, r *http.Request) {
		values := form(r)
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		if fake.refundError != "" {
			writeJson(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": fake.refundError, "message": "synthetic"}})
			return
		}
		fake.refunds = append(fake.refunds, values)
		writeJson(w, http.StatusOK, map[string]any{"id": fmt.Sprintf("re_synthetic_renew_%d", len(fake.refunds)), "object": "refund", "status": "succeeded"})
	})
	fake.server = httptest.NewServer(mux)
	t.Cleanup(fake.server.Close)
	return fake
}

// An instance of compute's Stripe at fake, active, over the test's database and Redis.
func newTestComputeRenew(t testing.TB) (*ComputeServerStripe, *testComputeRenewFake, operator.Env) {
	fake := newTestComputeRenewFake(t)
	env, err := core.NewEnv(&sidecar.ServiceHost{Redis: sidecarhost.NewRedis(nil), Metrics: sidecartest.NewFakeMetrics(nil), Clock: sidecartest.NewFakeClock(server.NowUtc())}, &core.Grants{Db: true})
	if err != nil {
		t.Fatal(err)
	}
	settings := DefaultComputeStripeSettings()
	settings.ApiUrl = fake.server.URL
	instance := NewComputeServerStripe(settings, &ComputeStripeDeps{
		ApiKey: func() (string, error) { return "sk_test_synthetic_renew", nil },
		Config: func() (*ComputeStripeConfig, error) {
			return &ComputeStripeConfig{ProductId: testComputeStripeProduct, SuccessUrl: "https://ur.example/compute/success", CancelUrl: "https://ur.example/compute/cancel"}, nil
		},
		Env:              func() operator.Env { return env },
		Secrets:          func() sidecarcontroller.ComputeLedgerSecrets { return testComputeSecrets{} },
		Ledger:           model.DefaultComputeLedgerSettings(),
		Active:           func() bool { return true },
		TierEnclavePrice: testComputeTierEnclavePrice{hourNanoUsd: testComputeCpu1HourNanoUsd},
	})
	return instance, fake, env
}

// A top-up is a PaymentIntent of P on the saved card, confirm=true and off_session=true, card payments only, under the
// job's key with its renewal's metadata; Stripe's answers read as the job's outcomes: success, a decline as failed, the
// bank's ask as authentication_required, and the same key twice one charge.
func TestComputeChargeOffSessionSendsTheTopUp(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, _ := newTestComputeRenew(tb)
		ctx := context.Background()
		networkId, payerId := server.NewId(), server.NewId()
		charge := &sidecarcontroller.ComputeOffSessionCharge{
			NetworkId: networkId, PayerMemberId: payerId, StripeCustomerId: "cus_synthetic_renew", StripePaymentMethodId: "pm_synthetic_renew",
			PackCredits: 20, AmountNanoUsd: 20 * model.ComputeCreditNanoUsd, IdempotencyKey: "compute_top_up_synthetic_1",
		}
		answer, err := instance.ChargeOffSession(ctx, charge)
		if err != nil || answer.Outcome != sidecarcontroller.ComputeOffSessionSucceeded || answer.PaymentIntentId == "" {
			tb.Fatalf("a top-up: %+v %v", answer, err)
		}
		form := fake.intentForms[answer.PaymentIntentId]
		for key, want := range map[string]string{
			"amount": "2000", "currency": "usd", "customer": "cus_synthetic_renew", "payment_method": "pm_synthetic_renew",
			"confirm": "true", "off_session": "true", "payment_method_types[0]": "card",
			"metadata[urnetwork_compute]": "1", "metadata[compute_renewal]": "threshold", "metadata[compute_pack_credits]": "20",
			"metadata[compute_network_id]": networkId.String(), "metadata[compute_member_id]": payerId.String(),
		} {
			if form.Get(key) != want {
				tb.Errorf("%s = %q, want %q", key, form.Get(key), want)
			}
		}
		if form.Has("metadata[compute_auto_renew]") || form.Has("setup_future_usage") {
			tb.Error("a top-up names a pack checkout's auto-renew or saves a card again")
		}
		again, err := instance.ChargeOffSession(ctx, charge)
		if err != nil || again.PaymentIntentId != answer.PaymentIntentId || len(fake.intents) != 1 {
			tb.Fatalf("the same key again: %+v %v", again, err)
		}
		for code, want := range map[string]sidecarcontroller.ComputeOffSessionOutcome{
			"card_declined":           sidecarcontroller.ComputeOffSessionFailed,
			"authentication_required": sidecarcontroller.ComputeOffSessionAuthenticationRequired,
		} {
			fake.cardError = code
			charge.IdempotencyKey = "compute_top_up_synthetic_" + code
			answer, err := instance.ChargeOffSession(ctx, charge)
			if err != nil || answer.Outcome != want || answer.PaymentIntentId == "" {
				tb.Errorf("%s: %+v %v", code, answer, err)
			}
		}
	})
}

// A compute tier opens as a Checkout session in subscription mode at its one price a month, tax added, its
// subscription's metadata naming the network, the payer and the tier; a tier already on Stripe moves in place, its one
// item's price to the new tier's, an upgrade invoiced at once with Stripe's proration and a downgrade from the next
// renewal, the metadata naming the tier it replaced; a price that is not the tier's is refused before Stripe is asked.
func TestComputeTierCheckoutOpensASubscription(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, _ := newTestComputeRenew(tb)
		networkId, payerId := server.NewId(), server.NewId()
		pro, _ := sidecar.ComputeStoreProductOfTier(nil, sidecar.ComputeTierPro)
		answer, err := instance.TierCheckout(context.Background(), &sidecarcontroller.ComputeStripeTierRequest{
			NetworkId: networkId, MemberId: payerId, Tier: sidecar.ComputeTierPro, ProductId: pro.ProductId, PriceNanoUsd: pro.PriceNanoUsd,
		})
		if err != nil || answer.Changed || answer.Session == nil || answer.Session.Url == "" || len(fake.sessionForms) != 1 {
			tb.Fatalf("the tier's session: %+v %v", answer, err)
		}
		form := fake.sessionForms[0]
		for key, want := range map[string]string{
			"mode": "subscription", "customer": "cus_synthetic_renew", "automatic_tax[enabled]": "true",
			"line_items[0][price_data][unit_amount]": "2999", "line_items[0][price_data][recurring][interval]": "month",
			"line_items[0][price_data][product]": testComputeStripeProduct, "line_items[0][quantity]": "1",
			"subscription_data[metadata][compute_renewal]": "tier", "subscription_data[metadata][compute_tier]": "pro",
			"subscription_data[metadata][compute_network_id]": networkId.String(), "subscription_data[metadata][urnetwork_compute]": "1",
			"metadata[compute_renewal]": "tier",
		} {
			if form.Get(key) != want {
				tb.Errorf("%s = %q, want %q", key, form.Get(key), want)
			}
		}
		if _, err := instance.TierCheckout(context.Background(), &sidecarcontroller.ComputeStripeTierRequest{
			NetworkId: networkId, MemberId: payerId, Tier: sidecar.ComputeTierPro, ProductId: pro.ProductId, PriceNanoUsd: 25 * model.ComputeCreditNanoUsd,
		}); err == nil || len(fake.sessionForms) != 1 {
			tb.Fatalf("a price not the tier's: %v, %d sessions", err, len(fake.sessionForms))
		}
		// the tier on Stripe already: an upgrade in place, then a downgrade
		fake.stateLock.Lock()
		fake.sessionStatus["cs_synthetic_renew_1"] = "complete"
		fake.subscriptionObjects["sub_synthetic_tier"] = map[string]any{
			"id": "sub_synthetic_tier", "object": "subscription", "status": "active",
			"metadata": map[string]any{
				"urnetwork_compute": "1", "compute_renewal": "tier", "compute_tier": "pro", "compute_network_id": networkId.String(),
				"compute_member_id": payerId.String(),
			},
			"items": map[string]any{"object": "list", "data": []any{map[string]any{"id": "si_synthetic_tier", "object": "subscription_item"}}},
		}
		fake.stateLock.Unlock()
		mini, _ := sidecar.ComputeStoreProductOfTier(nil, sidecar.ComputeTierMini)
		if answer, err := instance.TierCheckout(context.Background(), &sidecarcontroller.ComputeStripeTierRequest{
			NetworkId: networkId, MemberId: server.NewId(), Tier: sidecar.ComputeTierMini, ProductId: mini.ProductId, PriceNanoUsd: mini.PriceNanoUsd,
			ReplacesSubscriptionId: "sub_synthetic_tier",
		}); err != nil || !answer.Held || answer.Changed || answer.Session != nil || len(fake.updates["sub_synthetic_tier"]) != 0 {
			tb.Fatalf("another member changing the tier payer's subscription: %+v, %v", answer, err)
		}
		for _, change := range []struct {
			tier      sidecar.ComputeTier
			from      string
			amount    string
			proration string
		}{
			{sidecar.ComputeTierUltra, "pro", "9999", "always_invoice"},
			{sidecar.ComputeTierMini, "ultra", "1499", "none"},
		} {
			product, _ := sidecar.ComputeStoreProductOfTier(nil, change.tier)
			answer, err := instance.TierCheckout(context.Background(), &sidecarcontroller.ComputeStripeTierRequest{
				NetworkId: networkId, MemberId: payerId, Tier: change.tier, ProductId: product.ProductId, PriceNanoUsd: product.PriceNanoUsd,
				ReplacesSubscriptionId: "sub_synthetic_tier",
			})
			if err != nil || !answer.Changed || answer.Session != nil {
				tb.Fatalf("the change to %s: %+v %v", change.tier.Name(), answer, err)
			}
			fake.stateLock.Lock()
			updates := fake.updates["sub_synthetic_tier"]
			update := updates[len(updates)-1]
			fake.stateLock.Unlock()
			for key, want := range map[string]string{
				"items[0][id]": "si_synthetic_tier", "items[0][price_data][unit_amount]": change.amount,
				"items[0][price_data][recurring][interval]": "month", "proration_behavior": change.proration,
				"metadata[compute_tier]": change.tier.String(), "metadata[compute_tier_from]": change.from,
			} {
				if update.Get(key) != want {
					tb.Errorf("the change to %s: %s = %q, want %q", change.tier.Name(), key, update.Get(key), want)
				}
			}
			if update.Get("metadata[compute_tier_change_ms]") == "" {
				tb.Errorf("the change to %s names no time", change.tier.Name())
			}
		}
		if len(fake.sessionForms) != 1 {
			tb.Fatalf("a change in place opened %d sessions", len(fake.sessionForms)-1)
		}
		// its next bill moved past another plan's days: Stripe prorates nothing then, so an upgrade is a new plan
		fake.stateLock.Lock()
		fake.subscriptionObjects["sub_synthetic_tier"]["status"] = "trialing"
		updateCount := len(fake.updates["sub_synthetic_tier"])
		fake.stateLock.Unlock()
		for range 2 {
			// asked again, it is the page that stands open, so no plan is paid twice
			answer, err = instance.TierCheckout(context.Background(), &sidecarcontroller.ComputeStripeTierRequest{
				NetworkId: networkId, MemberId: payerId, Tier: sidecar.ComputeTierPro, ProductId: pro.ProductId, PriceNanoUsd: pro.PriceNanoUsd,
				ReplacesSubscriptionId: "sub_synthetic_tier",
			})
			if err != nil || answer.Changed || answer.Session == nil || answer.Session.SessionId != "cs_synthetic_renew_2" || len(fake.sessionForms) != 2 || len(fake.updates["sub_synthetic_tier"]) != updateCount {
				tb.Fatalf("an upgrade while its bill is moved: %+v %v", answer, err)
			}
		}
	})
}

// A compute tier on Stripe as a test holds it, renewing as tier, and its record as the network's plan.
func (self *testComputeRenewFake) holdTier(t testing.TB, env operator.Env, networkId server.Id, payerId server.Id, subscriptionId string, tier sidecar.ComputeTier) {
	t.Helper()
	self.stateLock.Lock()
	self.subscriptionObjects[subscriptionId] = map[string]any{
		"id": subscriptionId, "object": "subscription", "status": "active",
		"metadata": map[string]any{
			"urnetwork_compute": "1", "compute_renewal": "tier", "compute_tier": tier.String(),
			"compute_network_id": networkId.String(), "compute_member_id": payerId.String(),
		},
		"items": map[string]any{"object": "list", "data": []any{map[string]any{"id": "si_" + subscriptionId, "object": "subscription_item"}}},
	}
	self.stateLock.Unlock()
	if err := sidecarcontroller.ComputeMonthlySubscribed(env, context.Background(), model.DefaultComputeLedgerSettings(), &sidecarcontroller.ComputeMonthlySubscription{
		NetworkId: networkId, PayerMemberId: payerId, Tier: tier, StripeCustomerId: "cus_synthetic_renew", StripeSubscriptionId: subscriptionId,
	}); err != nil {
		t.Fatal(err)
	}
}

// Each change of tier Stripe made of a subscription, the tier it left and the one it moved to, in order.
func (self *testComputeRenewFake) changesOf(subscriptionId string) []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	changes := []string{}
	for _, update := range self.updates[subscriptionId] {
		changes = append(changes, update.Get("metadata[compute_tier_from]")+" "+update.Get("metadata[compute_tier]"))
	}
	return changes
}

// The request to move a network's tier on Stripe to tier in place.
func testComputeTierMove(networkId server.Id, payerId server.Id, subscriptionId string, tier sidecar.ComputeTier) *sidecarcontroller.ComputeStripeTierRequest {
	product, _ := sidecar.ComputeStoreProductOfTier(nil, tier)
	return &sidecarcontroller.ComputeStripeTierRequest{
		NetworkId: networkId, MemberId: payerId, Tier: tier, ProductId: product.ProductId, PriceNanoUsd: product.PriceNanoUsd,
		ReplacesSubscriptionId: subscriptionId,
	}
}

// A change of tier Stripe made, its answer or its record lost, is taken up: the same request again is changed with no
// second move, and the subscription's own event records the tier it renews as, so the plan shown and an undo follow it
// (D-BAL-8, §48.6).
func TestComputeTierChangeWithALostAnswerIsTakenUp(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, env := newTestComputeRenew(tb)
		ctx := context.Background()
		networkId, payerId := server.NewId(), server.NewId()
		servermodel.Testing_CreateNetwork(ctx, networkId, "compute-stripe-lost", payerId)
		const subscriptionId = "sub_synthetic_lost"
		fake.holdTier(tb, env, networkId, payerId, subscriptionId, sidecar.ComputeTierPro)
		renewsAs := func(want sidecar.ComputeTier) {
			tb.Helper()
			state, err := sidecarcontroller.ComputeAutoRenew(env, ctx, model.DefaultComputeLedgerSettings(), networkId)
			if err != nil || !state.Monthly.On || state.Monthly.Tier != want {
				tb.Fatalf("the plan %+v, %v, want %s", state, err, want.Name())
			}
		}
		// Stripe moves the subscription, and nobody hears of it
		if answer, err := instance.TierCheckout(ctx, testComputeTierMove(networkId, payerId, subscriptionId, sidecar.ComputeTierUltra)); err != nil || !answer.Changed {
			tb.Fatalf("the change: %+v %v", answer, err)
		}
		renewsAs(sidecar.ComputeTierPro)
		if answer, err := instance.TierCheckout(ctx, testComputeTierMove(networkId, payerId, subscriptionId, sidecar.ComputeTierUltra)); err != nil || !answer.Changed {
			tb.Fatalf("the change asked again: %+v %v", answer, err)
		}
		if changes := fake.changesOf(subscriptionId); !slices.Equal(changes, []string{"pro ultra"}) {
			tb.Fatalf("Stripe made the changes %q", changes)
		}
		// its own event alone, which carries the subscription as it was before the change
		event := testComputeRenewEvent("customer.subscription.updated", map[string]any{
			"id": subscriptionId, "object": "subscription", "status": "active",
			"metadata": map[string]any{"urnetwork_compute": "1", "compute_renewal": "tier", "compute_tier": "pro"},
		})
		if handled, _, err := instance.Webhook(ctx, event); err != nil || !handled {
			tb.Fatalf("the event: handled %t, %v", handled, err)
		}
		renewsAs(sidecar.ComputeTierUltra)
		// a later change that overtakes an event's read is what stays recorded
		fake.stateLock.Lock()
		fake.duringRetrieve = func() {
			if answer, err := instance.TierCheckout(ctx, testComputeTierMove(networkId, payerId, subscriptionId, sidecar.ComputeTierMini)); err != nil || !answer.Changed {
				tb.Errorf("the change meanwhile: %+v %v", answer, err)
			}
		}
		fake.stateLock.Unlock()
		if handled, _, err := instance.Webhook(ctx, event); err != nil || !handled {
			tb.Fatalf("the overtaken event: handled %t, %v", handled, err)
		}
		renewsAs(sidecar.ComputeTierMini)
	})
}

// Each change of tier is one of its own to Stripe, which keeps a request's answer under its idempotency key for a day,
// a refusal too, and refuses the key for a request with other parameters: a declined upgrade asked again with a card
// that pays, and a change made again after its undo on one day, both succeed, while the same change sent twice at once
// is made and charged once (D-BAL-8, §48.6).
func TestComputeTierChangeIsOneOfItsOwnToStripe(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, env := newTestComputeRenew(tb)
		ctx := context.Background()
		networkId, payerId := server.NewId(), server.NewId()
		servermodel.Testing_CreateNetwork(ctx, networkId, "compute-stripe-again", payerId)
		const subscriptionId = "sub_synthetic_again"
		fake.holdTier(tb, env, networkId, payerId, subscriptionId, sidecar.ComputeTierPro)
		clock, err := env.Clock()
		if err != nil {
			tb.Fatal(err)
		}
		decline := func(declined bool) {
			fake.stateLock.Lock()
			fake.updateDeclined = declined
			fake.stateLock.Unlock()
		}
		move := func(tier sidecar.ComputeTier) *sidecarcontroller.ComputeStripeTierAnswer {
			tb.Helper()
			// no two tries share a millisecond
			clock.(*sidecartest.FakeClock).Advance(time.Second)
			answer, err := instance.TierCheckout(ctx, testComputeTierMove(networkId, payerId, subscriptionId, tier))
			if err != nil {
				tb.Fatalf("the change to %s: %v", tier.Name(), err)
			}
			return answer
		}
		decline(true)
		for range 2 {
			if answer := move(sidecar.ComputeTierUltra); !answer.Declined || answer.Changed || answer.Session != nil {
				tb.Fatalf("a declined upgrade: %+v", answer)
			}
		}
		decline(false)
		for _, tier := range []sidecar.ComputeTier{sidecar.ComputeTierUltra, sidecar.ComputeTierPro, sidecar.ComputeTierUltra} {
			if answer := move(tier); !answer.Changed || answer.Declined {
				tb.Fatalf("the change to %s: %+v", tier.Name(), answer)
			}
		}
		if changes := fake.changesOf(subscriptionId); !slices.Equal(changes, []string{"pro ultra", "ultra pro", "pro ultra"}) {
			tb.Fatalf("Stripe made the changes %q", changes)
		}
		// two of one change at once: the second reads the subscription before the first moves it
		fake.stateLock.Lock()
		fake.duringRetrieve = func() {
			if answer, err := instance.TierCheckout(ctx, testComputeTierMove(networkId, payerId, subscriptionId, sidecar.ComputeTierMini)); err != nil || !answer.Changed {
				tb.Errorf("the change meanwhile: %+v %v", answer, err)
			}
			clock.(*sidecartest.FakeClock).Advance(time.Second)
		}
		fake.stateLock.Unlock()
		if answer := move(sidecar.ComputeTierMini); !answer.Changed {
			tb.Fatalf("the same change at once: %+v", answer)
		}
		if changes := fake.changesOf(subscriptionId); !slices.Equal(changes, []string{"pro ultra", "ultra pro", "pro ultra", "ultra mini"}) {
			tb.Fatalf("Stripe made the changes %q", changes)
		}
	})
}

// An event of the webhook's, its object JSON.
func testComputeRenewEvent(kind string, object map[string]any) *StripeWebhookArgs {
	data, _ := json.Marshal(object)
	return &StripeWebhookArgs{Id: "evt_synthetic_" + kind, Type: kind, Data: &StripeEventData{Object: data}}
}

// The renewals' events are compute's branch's: a top-up's success credits its lot once however often delivered; a
// tier's completion turns monthly on at the tier and cancels the network's Pro subscription on Stripe with proration
// (§48.6); its paid invoice credits the tier's month's grant once by the invoice's PaymentIntent and grants the
// period's Pro through Pro's cycle chain once by the invoice's id; an upgrade's prorated invoice credits the two
// tiers' difference for the rest of the month and grants no second Pro; its deletion turns monthly off; and an
// invoice of no tier of ours goes on to Pro's handlers.
func TestComputeRenewalEventsCreditOnceAndReachNoProHandler(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, env := newTestComputeRenew(tb)
		ctx := context.Background()
		ledger := model.DefaultComputeLedgerSettings()
		networkId, payerId := server.NewId(), server.NewId()
		servermodel.Testing_CreateNetwork(ctx, networkId, "compute-stripe-tier", payerId)
		deliver := func(event *StripeWebhookArgs) {
			tb.Helper()
			handled, _, err := instance.Webhook(ctx, event)
			if err != nil || !handled {
				tb.Fatalf("%s: handled %t, %v", event.Type, handled, err)
			}
		}
		// a top-up sent by the job, its success delivered twice
		answer, err := instance.ChargeOffSession(ctx, &sidecarcontroller.ComputeOffSessionCharge{
			NetworkId: networkId, PayerMemberId: payerId, StripeCustomerId: "cus_synthetic_renew", StripePaymentMethodId: "pm_synthetic_renew",
			PackCredits: 20, AmountNanoUsd: 20 * model.ComputeCreditNanoUsd, IdempotencyKey: "compute_top_up_synthetic_event",
		})
		if err != nil {
			tb.Fatal(err)
		}
		intentEvent := testComputeRenewEvent("payment_intent.succeeded", fake.intents[answer.PaymentIntentId])
		deliver(intentEvent)
		deliver(intentEvent)
		lot, err := instance.lotOf(ctx, answer.PaymentIntentId)
		if err != nil || lot == nil || lot.AmountNanoUsd != 20*model.ComputeCreditNanoUsd || lot.Kind != model.ComputeLotKindPurchase {
			tb.Fatalf("the top-up's lot: %+v %v", lot, err)
		}
		// the tier, replacing the network's Pro subscription on Stripe
		metadata := map[string]any{
			"urnetwork_compute": "1", "compute_renewal": "tier", "compute_tier": "pro",
			"compute_network_id": networkId.String(), "compute_member_id": payerId.String(),
		}
		fake.stateLock.Lock()
		fake.subscriptionObjects["sub_synthetic_pro_yearly"] = map[string]any{
			"id": "sub_synthetic_pro_yearly", "object": "subscription", "status": "active",
			"metadata": map[string]any{"network_id": networkId.String()},
		}
		fake.stateLock.Unlock()
		completed := testComputeRenewEvent("checkout.session.completed", map[string]any{
			"id": "cs_synthetic_plan", "object": "checkout.session", "mode": "subscription", "metadata": metadata,
			"subscription": "sub_synthetic_plan", "customer": "cus_synthetic_renew",
		})
		deliver(completed)
		deliver(completed)
		state, err := sidecarcontroller.ComputeAutoRenew(env, ctx, ledger, networkId)
		if err != nil || !state.Monthly.On || state.Monthly.Credits != 15 || state.Monthly.Tier != sidecar.ComputeTierPro ||
			state.Monthly.PayerMemberId == nil || *state.Monthly.PayerMemberId != payerId {
			tb.Fatalf("the tier: %+v %v", state, err)
		}
		fake.stateLock.Lock()
		cancelled, cancelForms := append([]string{}, fake.cancelled...), append([]url.Values{}, fake.cancelForms...)
		fake.stateLock.Unlock()
		if len(cancelled) != 1 || cancelled[0] != "sub_synthetic_pro_yearly" || cancelForms[0].Get("prorate") != "true" ||
			cancelForms[0].Get("invoice_now") != "true" {
			tb.Fatalf("the Pro subscription the tier replaces: cancelled %v, %v", cancelled, cancelForms)
		}
		fake.stateLock.Lock()
		fake.intents["pi_synthetic_invoice"] = map[string]any{
			"id": "pi_synthetic_invoice", "object": "payment_intent", "status": "succeeded", "amount": 2999, "currency": "usd",
			"payment_method": map[string]any{"id": "pm_synthetic_renew", "object": "payment_method", "card": map[string]any{"fingerprint": "fp_synthetic_renew"}},
		}
		fake.invoiceIntent["in_synthetic_plan"] = "pi_synthetic_invoice"
		fake.subscriptions["sub_synthetic_plan"] = "active"
		fake.stateLock.Unlock()
		periodStart := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
		periodEnd := periodStart.AddDate(0, 1, 0)
		lines := map[string]any{"object": "list", "data": []any{map[string]any{
			"amount": 2999, "period": map[string]any{"start": periodStart.Unix(), "end": periodEnd.Unix()},
		}}}
		invoice := testComputeRenewEvent("invoice.paid", map[string]any{
			"id": "in_synthetic_plan", "object": "invoice", "subtotal": 2999, "currency": "usd", "billing_reason": "subscription_create",
			"lines":  lines,
			"parent": map[string]any{"type": "subscription_details", "subscription_details": map[string]any{"metadata": metadata, "subscription": "sub_synthetic_plan"}},
		})
		deliver(invoice)
		deliver(invoice)
		// the invoice of nothing of a bill moved past another plan's days sells no month
		deliver(testComputeRenewEvent("invoice.paid", map[string]any{
			"id": "in_synthetic_moved", "object": "invoice", "status": "paid", "subtotal": 0, "amount_due": 0, "amount_paid": 0,
			"currency": "usd", "billing_reason": "subscription_update",
			"lines": map[string]any{"object": "list", "data": []any{map[string]any{
				"amount": 0, "period": map[string]any{"start": periodStart.Unix(), "end": periodEnd.AddDate(0, 0, 9).Unix()},
			}}},
			"parent": map[string]any{"type": "subscription_details", "subscription_details": map[string]any{"metadata": metadata, "subscription": "sub_synthetic_plan"}},
		}))
		proGrant := testComputeTierGrantNanoUsd(sidecar.ComputeTierPro, testComputeCpu1HourNanoUsd)
		month, err := instance.lotOf(ctx, "pi_synthetic_invoice")
		if err != nil || month == nil || month.Kind != model.ComputeLotKindSubscription || month.AmountNanoUsd != proGrant {
			tb.Fatalf("the month's lot: %+v %v, want %d", month, err, proGrant)
		}
		if moved, err := instance.lotOf(ctx, "in_synthetic_moved"); err != nil || moved != nil {
			tb.Fatalf("an invoice of nothing credited %+v, %v", moved, err)
		}
		renewals := computeTierProTestRenewals(tb, ctx, networkId, servermodel.SubscriptionMarketComputeTier)
		if len(renewals) != 1 || renewals[0].transactionId != "in_synthetic_plan" || renewals[0].purchaseToken != "sub_synthetic_plan" ||
			!renewals[0].startTime.Equal(periodStart) || renewals[0].paidEndTime == nil || !renewals[0].paidEndTime.Equal(periodEnd) {
			tb.Fatalf("the tier's Pro periods %+v", renewals)
		}
		if !servermodel.IsProNetworkFresh(ctx, networkId) {
			tb.Fatal("the tier's paid invoice did not grant Pro")
		}
		// a renewal waits for its payer to confirm it with their bank: compute's event, never Pro's, and the tier is in
		// its retry. One paid since, or one that the payer confirms where they bought it, changes nothing
		for _, test := range []struct {
			status, reason string
			want           model.ComputeTierState
		}{
			{"paid", "subscription_cycle", model.ComputeTierStateActive}, {"open", "subscription_update", model.ComputeTierStateActive},
			{"open", "subscription_cycle", model.ComputeTierStateRetry},
		} {
			fake.stateLock.Lock()
			fake.invoiceStatus["in_synthetic_unconfirmed"] = test.status
			fake.stateLock.Unlock()
			deliver(testComputeRenewEvent("invoice.payment_action_required", map[string]any{
				"id": "in_synthetic_unconfirmed", "object": "invoice", "status": "open", "subtotal": 2999, "currency": "usd", "billing_reason": test.reason,
				"parent": map[string]any{"type": "subscription_details", "subscription_details": map[string]any{"metadata": metadata, "subscription": "sub_synthetic_plan"}},
			}))
			if tier, err := model.ComputeTierGet(env, ctx, networkId); err != nil || tier == nil || tier.State != test.want {
				tb.Fatalf("%+v: the tier %+v %v", test, tier, err)
			}
		}
		// an upgrade to Compute Ultra in place, a day into the month: its prorated invoice credits the difference
		changed := periodStart.Add(24 * time.Hour)
		upgradeMetadata := map[string]any{}
		for key, value := range metadata {
			upgradeMetadata[key] = value
		}
		upgradeMetadata["compute_tier"], upgradeMetadata["compute_tier_from"] = "ultra", "pro"
		upgradeMetadata["compute_tier_change_ms"] = fmt.Sprint(changed.UnixMilli())
		upgradeMetadata["compute_tier_paid_start"] = fmt.Sprint(periodStart.Unix())
		fake.stateLock.Lock()
		fake.intents["pi_synthetic_upgrade"] = map[string]any{
			"id": "pi_synthetic_upgrade", "object": "payment_intent", "status": "succeeded", "amount": 6800, "currency": "usd",
			"payment_method": map[string]any{"id": "pm_synthetic_renew", "object": "payment_method", "card": map[string]any{"fingerprint": "fp_synthetic_renew"}},
		}
		fake.invoiceIntent["in_synthetic_upgrade"] = "pi_synthetic_upgrade"
		fake.stateLock.Unlock()
		upgrade := testComputeRenewEvent("invoice.paid", map[string]any{
			"id": "in_synthetic_upgrade", "object": "invoice", "subtotal": 6800, "currency": "usd", "billing_reason": "subscription_update",
			"lines": map[string]any{"object": "list", "data": []any{map[string]any{
				"amount": 6800, "period": map[string]any{"start": changed.Unix(), "end": periodEnd.Unix()},
			}}},
			"parent": map[string]any{"type": "subscription_details", "subscription_details": map[string]any{"metadata": upgradeMetadata, "subscription": "sub_synthetic_plan"}},
		})
		deliver(upgrade)
		deliver(upgrade)
		ultraGrant := testComputeTierGrantNanoUsd(sidecar.ComputeTierUltra, testComputeCpu1HourNanoUsd)
		wantUpgrade := sidecarcontroller.ComputeTierRestOfMonth(ultraGrant, proGrant, int64(periodEnd.Sub(periodStart)), int64(periodEnd.Sub(changed)))
		upgraded, err := instance.lotOf(ctx, "pi_synthetic_upgrade")
		if err != nil || upgraded == nil || upgraded.AmountNanoUsd != wantUpgrade || ultraGrant-proGrant <= wantUpgrade || wantUpgrade <= (ultraGrant-proGrant)/2 {
			tb.Fatalf("the upgrade's lot: %+v %v, want %d", upgraded, err, wantUpgrade)
		}
		if renewals := computeTierProTestRenewals(tb, ctx, networkId, servermodel.SubscriptionMarketComputeTier); len(renewals) != 1 {
			tb.Fatalf("the upgrade's invoice wrote a second Pro period: %+v", renewals)
		}
		deliver(testComputeRenewEvent("customer.subscription.deleted", map[string]any{
			"id": "sub_synthetic_plan", "object": "subscription", "metadata": metadata, "status": "canceled",
		}))
		if state, err := sidecarcontroller.ComputeAutoRenew(env, ctx, ledger, networkId); err != nil || state.Monthly.On {
			tb.Fatalf("after the plan's deletion: %+v %v", state, err)
		}
		// an invoice of no tier of ours is Pro's
		handled, _, err := instance.Webhook(ctx, testComputeRenewEvent("invoice.paid", map[string]any{
			"id": "in_synthetic_pro", "object": "invoice", "subtotal": 4000, "currency": "usd",
			"parent": map[string]any{"type": "subscription_details", "subscription_details": map[string]any{"metadata": map[string]any{"network_id": networkId.String()}, "subscription": "sub_synthetic_pro"}},
		}))
		if handled || err != nil {
			tb.Fatalf("Pro's invoice: handled %t, %v", handled, err)
		}
	})
}

// A tier's subscription set to cancel at its period's end has its tier ending, so nothing counts the grant of a renewal
// that never comes (TIER-11; §9.12, §48.13), and one kept after all has it active again. What is recorded is the
// subscription as Stripe holds it, whatever a late event says of it, and Pro's own subscription goes on to Pro.
func TestComputeTierUpdateRecordsWhetherItRenews(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, env := newTestComputeRenew(tb)
		ctx := context.Background()
		ledger := model.DefaultComputeLedgerSettings()
		networkId, payerId := server.NewId(), server.NewId()
		servermodel.Testing_CreateNetwork(ctx, networkId, "compute-stripe-ending", payerId)
		const subscriptionId = "sub_synthetic_ending"
		if err := sidecarcontroller.ComputeMonthlySubscribed(env, ctx, ledger, &sidecarcontroller.ComputeMonthlySubscription{
			NetworkId: networkId, PayerMemberId: payerId, Tier: sidecar.ComputeTierMini,
			StripeCustomerId: "cus_synthetic_renew", StripeSubscriptionId: subscriptionId,
		}); err != nil {
			tb.Fatal(err)
		}
		periodStart := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
		periodEnd := periodStart.AddDate(0, 1, 0)
		if _, _, err := sidecarcontroller.ComputeMonthlyGrant(env, ctx, ledger, &sidecarcontroller.ComputeMonthlyGrantRequest{
			NetworkId: networkId, PaymentIntentId: "pi_synthetic_ending", Tier: sidecar.ComputeTierMini, SubscriptionId: subscriptionId,
			PeriodStart: periodStart, PeriodEnd: periodEnd, EnclavePrice: testComputeTierEnclavePrice{hourNanoUsd: testComputeCpu1HourNanoUsd},
		}); err != nil {
			tb.Fatal(err)
		}
		metadata := map[string]any{
			"urnetwork_compute": "1", "compute_renewal": "tier", "compute_tier": "mini",
			"compute_network_id": networkId.String(), "compute_member_id": payerId.String(),
		}
		subscription := func(status string, atPeriodEnd bool, cancelAt int64) map[string]any {
			return map[string]any{
				"id": subscriptionId, "object": "subscription", "status": status, "metadata": metadata,
				"cancel_at_period_end": atPeriodEnd, "cancel_at": cancelAt,
				"items": map[string]any{"object": "list", "data": []any{map[string]any{
					"id": "si_synthetic_ending", "object": "subscription_item",
					"current_period_start": periodStart.Unix(), "current_period_end": periodEnd.Unix(),
				}}},
			}
		}
		active, retry, ending := model.ComputeTierStateActive, model.ComputeTierStateRetry, model.ComputeTierStateEnding
		// each on what the one before it left
		for _, step := range []struct {
			name  string
			held  map[string]any
			event map[string]any
			want  model.ComputeTierState
		}{
			{"cancelled at the period's end", subscription("active", true, 0), subscription("active", true, 0), ending},
			{"an earlier update, late", subscription("active", true, 0), subscription("active", false, 0), ending},
			{"kept after all", subscription("active", false, 0), subscription("active", false, 0), active},
			{"cancelled at the period's end by its time", subscription("active", false, periodEnd.Unix()), subscription("active", false, periodEnd.Unix()), ending},
			{"cancelled at a later renewal's end", subscription("active", false, periodEnd.AddDate(0, 1, 0).Unix()), subscription("active", false, 0), active},
			{"in its billing retry", subscription("past_due", false, 0), subscription("past_due", false, 0), retry},
			{"paid again", subscription("active", false, 0), subscription("active", false, 0), active},
			{"over, which its deletion's event ends", subscription("canceled", true, 0), subscription("active", true, 0), active},
		} {
			fake.stateLock.Lock()
			fake.subscriptionObjects[subscriptionId] = step.held
			fake.stateLock.Unlock()
			handled, _, err := instance.Webhook(ctx, testComputeRenewEvent("customer.subscription.updated", step.event))
			if err != nil || !handled {
				tb.Fatalf("%s: handled %t, %v", step.name, handled, err)
			}
			tier, err := model.ComputeTierGet(env, ctx, networkId)
			if err != nil || tier == nil || tier.State != step.want || !tier.PeriodEnd.Equal(periodEnd) {
				tb.Fatalf("%s: the tier %+v, %v, want %s", step.name, tier, err, step.want)
			}
			// what the balance route answers of the plan: off once it is set to end, as a store's plan is
			state, err := sidecarcontroller.ComputeAutoRenew(env, ctx, ledger, networkId)
			if err != nil || state.Monthly.On != (step.want != ending) || state.Monthly.Market != model.ComputeMarketStripe {
				tb.Fatalf("%s: the plan %+v, %v, want on %t", step.name, state, err, step.want != ending)
			}
		}
		// one update reads the subscription, which is cancelled and recorded as ending before that update records it
		fake.stateLock.Lock()
		fake.subscriptionObjects[subscriptionId] = subscription("active", false, 0)
		fake.duringRetrieve = func() {
			fake.stateLock.Lock()
			fake.subscriptionObjects[subscriptionId] = subscription("active", true, 0)
			fake.stateLock.Unlock()
			handled, _, err := instance.Webhook(ctx, testComputeRenewEvent("customer.subscription.updated", subscription("active", true, 0)))
			if err != nil || !handled {
				tb.Errorf("the cancellation meanwhile: handled %t, %v", handled, err)
			}
		}
		fake.stateLock.Unlock()
		if handled, _, err := instance.Webhook(ctx, testComputeRenewEvent("customer.subscription.updated", subscription("active", false, 0))); err != nil || !handled {
			tb.Fatalf("the update a cancellation overtakes: handled %t, %v", handled, err)
		}
		if tier, err := model.ComputeTierGet(env, ctx, networkId); err != nil || tier == nil || tier.State != ending {
			tb.Fatalf("the tier %+v, %v after a cancellation overtook an update, want it ending", tier, err)
		}
		handled, _, err := instance.Webhook(ctx, testComputeRenewEvent("customer.subscription.updated", map[string]any{
			"id": "sub_synthetic_pro", "object": "subscription", "status": "active", "metadata": map[string]any{"network_id": networkId.String()},
		}))
		if handled || err != nil {
			tb.Fatalf("Pro's subscription: handled %t, %v", handled, err)
		}
	})
}

// A tier cancelled before its rows were written, as where its paid invoice or its checkout's completion is delivered
// again later, is ending too, whichever of the three events comes last (TIER-11; §9.12, §48.13).
func TestComputeTierCancelledBeforeItIsRecordedIsEnding(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, env := newTestComputeRenew(tb)
		ctx := context.Background()
		periodStart := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
		periodEnd := periodStart.AddDate(0, 1, 0)
		const updated, paid, completed = "customer.subscription.updated", "invoice.paid", "checkout.session.completed"
		for index, order := range [][]string{{updated, paid, completed}, {updated, completed, paid}, {paid, updated, completed}, {completed, updated, paid}} {
			networkId, payerId := server.NewId(), server.NewId()
			servermodel.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("compute-stripe-early-%d", index), payerId)
			subscriptionId, invoiceId, intentId := fmt.Sprintf("sub_synthetic_early_%d", index), fmt.Sprintf("in_synthetic_early_%d", index), fmt.Sprintf("pi_synthetic_early_%d", index)
			metadata := map[string]any{
				"urnetwork_compute": "1", "compute_renewal": "tier", "compute_tier": "mini",
				"compute_network_id": networkId.String(), "compute_member_id": payerId.String(),
			}
			subscription := map[string]any{
				"id": subscriptionId, "object": "subscription", "status": "active", "metadata": metadata, "cancel_at_period_end": true,
			}
			fake.stateLock.Lock()
			fake.subscriptionObjects[subscriptionId] = subscription
			fake.intents[intentId] = map[string]any{
				"id": intentId, "object": "payment_intent", "status": "succeeded", "amount": 1499, "currency": "usd",
				"payment_method": map[string]any{"id": "pm_synthetic_renew", "object": "payment_method", "card": map[string]any{"fingerprint": "fp_synthetic_renew"}},
			}
			fake.invoiceIntent[invoiceId] = intentId
			fake.stateLock.Unlock()
			objects := map[string]map[string]any{
				updated: subscription,
				paid: {
					"id": invoiceId, "object": "invoice", "subtotal": 1499, "currency": "usd", "billing_reason": "subscription_create",
					"lines": map[string]any{"object": "list", "data": []any{map[string]any{
						"amount": 1499, "period": map[string]any{"start": periodStart.Unix(), "end": periodEnd.Unix()},
					}}},
					"parent": map[string]any{"type": "subscription_details", "subscription_details": map[string]any{"metadata": metadata, "subscription": subscriptionId}},
				},
				completed: {
					"id": fmt.Sprintf("cs_synthetic_early_%d", index), "object": "checkout.session", "mode": "subscription", "metadata": metadata,
					"subscription": subscriptionId, "customer": "cus_synthetic_renew",
				},
			}
			for _, kind := range order {
				if handled, _, err := instance.Webhook(ctx, testComputeRenewEvent(kind, objects[kind])); err != nil || !handled {
					tb.Fatalf("%v: %s: handled %t, %v", order, kind, handled, err)
				}
			}
			tier, err := model.ComputeTierGet(env, ctx, networkId)
			if err != nil || tier == nil || tier.MarketRef != subscriptionId || tier.State != model.ComputeTierStateEnding || !tier.PeriodEnd.Equal(periodEnd) {
				tb.Fatalf("%v: the tier %+v, %v, want it ending", order, tier, err)
			}
		}
	})
}

// The refunds made, each its form's first values, under the fake's lock, which the caller holds.
func (self *testComputeRenewFake) refundsMade() []map[string]string {
	made := []map[string]string{}
	for _, values := range self.refunds {
		refund := map[string]string{}
		for key := range values {
			refund[key] = values.Get(key)
		}
		made = append(made, refund)
	}
	return made
}

// Only the payer moves an active Pro subscription. Another member starts Checkout
// on a separate customer. A Team subscription survives both the search and cancel.
func TestComputeTierFromProChargesOnlyThePayer(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, _, env := newTestComputeRenew(tb)
		ctx := context.Background()
		now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
		clock := sidecartest.NewFakeClock(now.Add(-24 * time.Hour))
		stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Seed: "tier payer", Clock: clock})
		if err != nil {
			tb.Fatal(err)
		}
		defer stores.Close()
		rail := stores.Stripe
		instance.settings.ApiUrl = rail.Url()
		instance.deps.ApiKey = func() (string, error) { return rail.ApiKey(), nil }
		networkId, payerId, otherId := server.NewId(), server.NewId(), server.NewId()
		servermodel.Testing_CreateNetwork(ctx, networkId, "tier-payer", payerId)
		customer, err := instance.ComputeStripeCustomer(ctx, networkId, payerId)
		if err != nil {
			tb.Fatal(err)
		}
		card := &computetest.FakeStripeCard{Label: "pro payer", Behavior: computetest.FakeStripeCardSucceeds}
		subscriptionId, err := rail.AddSubscription(customer, "prod_pro", 500, map[string]string{stripeMetadataNetworkId: networkId.String(), stripeMetadataProPayer: payerId.String()}, card)
		if err != nil {
			tb.Fatal(err)
		}
		teamId, err := rail.AddSubscription(customer, "prod_team", 1200, map[string]string{stripeMetadataNetworkId: networkId.String(), stripeMetadataTeam: stripeTeamMark}, card)
		if err != nil {
			tb.Fatal(err)
		}
		clock.Advance(24 * time.Hour)
		product, _ := sidecar.ComputeStoreProductOfTier(nil, sidecar.ComputeTierMini)
		request := &sidecarcontroller.ComputeStripeTierRequest{NetworkId: networkId, MemberId: otherId, Tier: product.Tier, ProductId: product.ProductId, PriceNanoUsd: product.PriceNanoUsd}
		answer, err := instance.TierCheckout(ctx, request)
		if err != nil || answer.Changed || answer.Session == nil || len(rail.SubscriptionInvoices(subscriptionId)) != 0 {
			tb.Fatalf("other member: %+v, %v", answer, err)
		}
		request.MemberId = payerId
		answer, err = instance.TierCheckout(ctx, request)
		if err != nil || !answer.Changed || answer.Session != nil || len(rail.SubscriptionInvoices(subscriptionId)) != 1 {
			tb.Fatalf("payer: %+v, %v", answer, err)
		}
		paid := rail.Events().Last("invoice.paid")
		if paid == nil {
			tb.Fatal("no prorated invoice")
		}
		event := &StripeWebhookArgs{}
		if err := json.Unmarshal(paid.Body, event); err != nil {
			tb.Fatal(err)
		}
		invoice := &computeStripeInvoiceObject{}
		if err := json.Unmarshal(event.Data.Object, invoice); err != nil {
			tb.Fatal(err)
		}
		if invoice.Subtotal <= 999 || invoice.Subtotal >= 1499 || invoice.BillingReason != computeStripeBillingReasonUpdate {
			tb.Fatalf("not prorated: %+v", invoice)
		}
		for range 2 {
			if handled, _, err := instance.Webhook(ctx, event); err != nil || !handled {
				tb.Fatalf("paid: %v, %v", handled, err)
			}
		}
		tier, err := model.ComputeTierGet(env, ctx, networkId)
		if err != nil || tier == nil || tier.MarketRef != subscriptionId || tier.Tier != model.ComputeTierLevelMini || !tier.PeriodStart.Equal(now) || !tier.PeriodEnd.Equal(now.AddDate(0, 1, 0)) {
			tb.Fatalf("tier: %+v, %v", tier, err)
		}
		client, err := instance.client()
		if err != nil {
			tb.Fatal(err)
		}
		intent, err := instance.invoiceIntent(ctx, client, invoice.Id)
		if err != nil {
			tb.Fatal(err)
		}
		lot, err := instance.lotOf(ctx, intent)
		if err != nil || lot == nil || lot.AmountNanoUsd != testComputeTierGrantNanoUsd(product.Tier, testComputeCpu1HourNanoUsd) {
			tb.Fatalf("first grant: %+v, %v", lot, err)
		}
		if rows := computeTierProTestRenewals(tb, ctx, networkId, servermodel.SubscriptionMarketComputeTier); len(rows) != 1 || rows[0].transactionId != invoice.Id {
			tb.Fatalf("renewals: %+v", rows)
		}
		if err := instance.replacePro(ctx, networkId); err != nil || rail.Subscription(teamId)["status"] != "active" || rail.Subscription(subscriptionId)["status"] != "active" {
			tb.Fatalf("Team and tier must survive: %v", err)
		}
	})
}

// Unused yearly Pro credit can cover an entire tier month. The new tier line
// determines its period. The negative Pro line can run well past that month.
func TestComputeTierFromProCoveredByYearlyCredit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, _, env := newTestComputeRenew(tb)
		ctx := context.Background()
		networkId, payerId := server.NewId(), server.NewId()
		servermodel.Testing_CreateNetwork(ctx, networkId, "tier-credit", payerId)
		start := time.Date(2026, time.December, 8, 0, 0, 0, 0, time.UTC)
		end := start.AddDate(0, 1, 0)
		newLine := map[string]any{"amount": 1499, "period": map[string]any{"start": start.Unix(), "end": end.Unix()}}
		invoice := map[string]any{
			"id": "in_paid_by_credit", "status": "paid", "currency": "usd", "customer": "cus_synthetic_renew",
			"amount_due": 0, "amount_paid": 0, "subtotal": -501, "billing_reason": "subscription_update",
			"lines": map[string]any{"data": []any{
				newLine,
				map[string]any{"amount": -2000, "period": map[string]any{"start": start.Unix(), "end": start.AddDate(0, 8, 0).Unix()}},
			}},
			"parent": map[string]any{"subscription_details": map[string]any{
				"subscription": "sub_from_yearly",
				"metadata": map[string]any{
					"urnetwork_compute": "1", "compute_renewal": "tier", "compute_tier": "mini",
					"compute_network_id": networkId.String(), "compute_member_id": payerId.String(), "compute_tier_from": computeStripeFromPro,
				},
			}},
		}
		deliver := func() {
			tb.Helper()
			if handled, _, err := instance.Webhook(ctx, testComputeRenewEvent("invoice.paid", invoice)); err != nil || !handled {
				tb.Fatalf("invoice %v %v", handled, err)
			}
		}
		newLine["amount"] = 1
		deliver()
		if lot, err := instance.lotOf(ctx, "in_paid_by_credit"); err != nil || lot != nil {
			tb.Fatalf("underpriced invoice credited %v %v", lot, err)
		}
		// a renewal of Pro failed before the move, and its invoice is still open
		server.Tx(ctx, func(tx server.PgTx) {
			servermodel.RecordStripeInvoicePaymentFailureInTx(ctx, tx, &servermodel.StripeInvoicePaymentFailure{
				InvoiceId: "in_pro_before", NetworkId: networkId, CustomerId: "cus_synthetic_renew", SubscriptionId: "sub_from_yearly", AttemptCount: 1,
			}, server.NowUtc())
		})
		pastDue := func() *PaymentPastDue {
			return paymentPastDueForNetwork(ctx, networkId, server.NowUtc(), defaultStripeDunningSettings())
		}
		if pastDue() == nil {
			tb.Fatal("the failed renewal of Pro isn't past due")
		}
		newLine["amount"] = 1499
		deliver()
		if owed := pastDue(); owed != nil {
			tb.Fatalf("moved over from Pro and paid, still past due: %+v", owed)
		}
		deliver()
		tier, err := model.ComputeTierGet(env, ctx, networkId)
		if err != nil || tier == nil || !tier.PeriodStart.Equal(start) || !tier.PeriodEnd.Equal(end) {
			tb.Fatalf("wrong period %v %v", tier, err)
		}
		if lot, err := instance.lotOf(ctx, "in_paid_by_credit"); err != nil || lot == nil || lot.AmountNanoUsd != testComputeTierGrantNanoUsd(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd) {
			tb.Fatalf("wrong credit %v %v", lot, err)
		}
		if rows := computeTierProTestRenewals(tb, ctx, networkId, servermodel.SubscriptionMarketComputeTier); len(rows) != 1 {
			tb.Fatalf("got %d Pro periods", len(rows))
		}
	})
}

// Stripe's index lags a move from Pro by up to a minute, and Redis may keep nothing of it. The subscription read again
// says it is the tier: the payer has it already, another member may not change it, and nobody is sold a second one.
func TestComputeTierIsNotSoldAgainWhileTheSearchLags(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, _ := newTestComputeRenew(tb)
		networkId, payerId := server.NewId(), server.NewId()
		const subscriptionId = "sub_moved_unseen"
		fake.stateLock.Lock()
		fake.staleSubscriptions = []any{map[string]any{
			"id": subscriptionId, "object": "subscription", "status": "active",
			"metadata": map[string]any{stripeMetadataNetworkId: networkId.String(), stripeMetadataProPayer: payerId.String()},
		}}
		fake.subscriptionObjects[subscriptionId] = map[string]any{
			"id": subscriptionId, "object": "subscription", "status": "active",
			"metadata": map[string]any{
				"urnetwork_compute": "1", computeStripeMetadataRenewal: computeStripeRenewTier, computeStripeMetadataTier: "pro",
				computeStripeMetadataNetwork: networkId.String(), computeStripeMetadataMember: payerId.String(),
			},
			"items": map[string]any{"object": "list", "data": []any{map[string]any{"id": "si_moved_unseen", "object": "subscription_item"}}},
		}
		fake.stateLock.Unlock()
		pro, _ := sidecar.ComputeStoreProductOfTier(nil, sidecar.ComputeTierPro)
		for memberId, changed := range map[server.Id]bool{payerId: true, server.NewId(): false} {
			answer, err := instance.TierCheckout(context.Background(), &sidecarcontroller.ComputeStripeTierRequest{
				NetworkId: networkId, MemberId: memberId, Tier: pro.Tier, ProductId: pro.ProductId, PriceNanoUsd: pro.PriceNanoUsd,
			})
			if err != nil || answer.Session != nil || answer.Changed != changed || answer.Held == changed {
				tb.Fatalf("asked by the payer %t: %+v, %v", changed, answer, err)
			}
		}
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		if len(fake.sessionForms) != 0 || len(fake.updates[subscriptionId]) != 0 {
			tb.Fatalf("%d checkouts and %d changes of a tier the network has", len(fake.sessionForms), len(fake.updates[subscriptionId]))
		}
	})
}

// Stripe search can lag an in-place move. The fresh subscription governs
// cancellation even if the search still describes a Pro subscription.
func TestComputeTierDoesNotCancelARecentlyMovedSubscription(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, _ := newTestComputeRenew(tb)
		networkId := server.NewId()
		const subscriptionId = "sub_just_moved"
		fake.stateLock.Lock()
		fake.staleSubscriptions = []any{map[string]any{
			"id": subscriptionId, "object": "subscription", "status": "active",
			"metadata": map[string]any{stripeMetadataNetworkId: networkId.String()},
		}}
		fake.subscriptionObjects[subscriptionId] = map[string]any{
			"id": subscriptionId, "object": "subscription", "status": "active",
			"metadata": map[string]any{"urnetwork_compute": "1", "compute_network_id": networkId.String(), "compute_tier": "pro"},
		}
		fake.stateLock.Unlock()
		if err := instance.replacePro(context.Background(), networkId); err != nil {
			tb.Fatal(err)
		}
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		if len(fake.cancelled) != 0 {
			tb.Fatal("a stale Pro search cancelled a live compute subscription")
		}
	})
}
