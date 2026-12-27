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
	"net/http"
	"net/http/httptest"
	"net/url"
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
	updates             map[string][]url.Values
	updateKeys          []string
	cancelled           []string
	cancelForms         []url.Values
	detached            []string
	invoiceIntent       map[string]string
	invoiceStatus       map[string]string
	refunds             []url.Values
	// what a list of refunds by their time answers, each with its created
	refundsByTime []map[string]any
	server        *httptest.Server
}

func newTestComputeRenewFake(t testing.TB) *testComputeRenewFake {
	fake := &testComputeRenewFake{
		intents: map[string]map[string]any{}, intentForms: map[string]url.Values{}, keys: map[string]string{},
		subscriptions: map[string]string{}, invoiceIntent: map[string]string{}, invoiceStatus: map[string]string{},
		subscriptionObjects: map[string]map[string]any{}, updates: map[string][]url.Values{},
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
		writeJson(w, http.StatusOK, map[string]any{
			"id": fmt.Sprintf("cs_synthetic_renew_%d", len(fake.sessionForms)), "object": "checkout.session",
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
		fake.updates[id] = append(fake.updates[id], values)
		fake.updateKeys = append(fake.updateKeys, r.Header.Get("Idempotency-Key"))
		if metadata := metadataOf(values); 0 < len(metadata) {
			object["metadata"] = metadata
		}
		if values.Get("cancel_at_period_end") == "true" {
			object["cancel_at_period_end"] = true
		}
		// a trial is a period of its own, from now until its end
		if trialEnd := values.Get("trial_end"); trialEnd != "" {
			object["status"] = "trialing"
			if items, ok := object["items"].(map[string]any); ok {
				item := items["data"].([]any)[0].(map[string]any)
				item["current_period_start"], item["current_period_end"] = server.NowUtc().Unix(), json.Number(trialEnd)
			}
		}
		writeJson(w, http.StatusOK, object)
	})
	mux.HandleFunc("GET /v1/subscriptions/{subscriptionId}", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		if object, ok := fake.subscriptionObjects[r.PathValue("subscriptionId")]; ok {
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
					"payment_intent": values.Get("payment_intent"), "metadata": metadataOf(values),
				})
			}
		}
		writeJson(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false})
	})
	mux.HandleFunc("POST /v1/refunds", func(w http.ResponseWriter, r *http.Request) {
		values := form(r)
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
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
		if _, err := instance.TierCheckout(context.Background(), &sidecarcontroller.ComputeStripeTierRequest{
			NetworkId: networkId, MemberId: server.NewId(), Tier: sidecar.ComputeTierMini, ProductId: mini.ProductId, PriceNanoUsd: mini.PriceNanoUsd,
			ReplacesSubscriptionId: "sub_synthetic_tier",
		}); err == nil || len(fake.updates["sub_synthetic_tier"]) != 0 {
			tb.Fatal("another member could change the tier payer's subscription")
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
		answer, err = instance.TierCheckout(context.Background(), &sidecarcontroller.ComputeStripeTierRequest{
			NetworkId: networkId, MemberId: payerId, Tier: sidecar.ComputeTierPro, ProductId: pro.ProductId, PriceNanoUsd: pro.PriceNanoUsd,
			ReplacesSubscriptionId: "sub_synthetic_tier",
		})
		if err != nil || answer.Changed || answer.Session == nil || len(fake.sessionForms) != 2 || len(fake.updates["sub_synthetic_tier"]) != updateCount {
			tb.Fatalf("an upgrade while its bill is moved: %+v %v", answer, err)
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
// period's Pro through Pro's cycle chain once by the invoice's id; an upgrade's prorated invoice credits the new
// tier's grant less the old tier's unused part and grants no second Pro; its deletion turns monthly off; and an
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
		wantUpgrade := sidecarcontroller.ComputeTierPlanChange(ultraGrant, proGrant, int64(periodEnd.Sub(periodEnd.AddDate(0, -1, 0))), int64(periodEnd.Sub(changed)))
		upgraded, err := instance.lotOf(ctx, "pi_synthetic_upgrade")
		if err != nil || upgraded == nil || upgraded.AmountNanoUsd != wantUpgrade || wantUpgrade <= ultraGrant-proGrant || ultraGrant <= wantUpgrade {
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
