package controller

// Pix for data packs (owner, 2026-11-28). Pix is Brazil's instant payment, and
// Stripe Checkout offers it only in BRL. The data packs are priced in USD, so
// Pix reaches their checkouts through the account's Dashboard settings alone:
// its payment methods, and Adaptive Pricing, which shows the USD price in BRL
// while the session, its line items and its payment intent stay in USD. No
// code turns it on, so these tests pin what keeps it reachable and safe:
//
//   - every data-pack checkout leaves the payment methods to the Dashboard: no
//     payment_method_types, payment_method_configuration or
//     excluded_payment_method_types; Adaptive Pricing not switched off; no
//     manual capture, under which Adaptive Pricing does not apply; no
//     setup_future_usage, which hides the methods that can't be saved for
//     later, Pix among them; and the price in USD on the pack's own product,
//     which the fulfilment reads;
//   - a Pix checkout completes before the money moves (the buyer pays from a
//     bank app while the QR code is valid): checkout.session.completed arrives
//     unpaid and starts nothing, checkout.session.async_payment_succeeded
//     fulfils it, and checkout.session.async_payment_failed (the code expired
//     unpaid) fulfils nothing and is recorded once for support.
//
// Hermetic: a fake Stripe API behind stripe-go's backend and the raw-HTTP
// seam, and the failure record's seam. The credit through the balance-code
// ledger, once however often Stripe delivers, is in
// subscription_stripe_checkout_pix_db_test.go.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The Stripe products the test's data packs are attached to.
const (
	stripePixTestProduct1Tib  = "prod_synthetic_pix_1tib"
	stripePixTestProduct10Tib = "prod_synthetic_pix_10tib"
)

// A fake Stripe API that makes every Checkout session and keeps the form each
// was made with, and answers anything else not found. Safe for concurrent use.
type stripePixCheckoutTestApi struct {
	stateLock sync.Mutex
	forms     []url.Values
}

// Installs the fake API, the card packs as config/all/pro.yml sells them, a
// product for each, the checkout urls, and the seams a checkout passes before
// it reaches Stripe: the network has a sign-in, and no purchase-start budget.
func newStripePixCheckoutTestApi(t testing.TB) *stripePixCheckoutTestApi {
	api := &stripePixCheckoutTestApi{}
	writeJson := func(w http.ResponseWriter, status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			writeJson(w, http.StatusBadRequest, `{"error": {"type": "invalid_request_error", "message": "unreadable form"}}`)
			return
		}
		api.stateLock.Lock()
		api.forms = append(api.forms, r.PostForm)
		n := len(api.forms)
		api.stateLock.Unlock()
		writeJson(w, http.StatusOK, fmt.Sprintf(
			`{"id": "cs_synthetic_pix_%d", "object": "checkout.session", "url": "https://checkout.stripe.com/c/pay/cs_synthetic_pix_%d", "client_secret": "cs_synthetic_pix_%d_secret", "mode": "payment", "status": "open"}`,
			n, n, n,
		))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJson(w, http.StatusNotFound, `{"error": {"type": "invalid_request_error", "message": "not in the fake"}}`)
	})
	testServer := httptest.NewServer(mux)

	dataPackTestInstall(t, dataPackTestSkus()...)
	cryptoTestHasAuthMethod(t, true)

	previousToken := stripeApiToken
	previousTokenFunc := stripeApiTokenFunc
	previousPublishableKey := stripePublishableKey
	previousUrls := stripeCheckoutUrls
	previousSkus := stripeSkus
	previousPurchaseStartSettings := stripePurchaseStartSettingsFunc
	previousBackend := stripe.GetBackend(stripe.APIBackend)
	stripeApiToken = func() string { return "sk_test_pix" }
	stripeApiTokenFunc = func() string { return "sk_test_pix" }
	stripePublishableKey = func() string { return "pk_test_pix" }
	stripeCheckoutUrls = func() StripeCheckoutUrls {
		return StripeCheckoutUrls{
			SuccessUrl: "https://ur.io/checkout/success?session_id={CHECKOUT_SESSION_ID}",
			CancelUrl:  "https://ur.io/checkout/cancel",
			ReturnUrl:  "https://ur.io/checkout/complete?session_id={CHECKOUT_SESSION_ID}",
		}
	}
	stripeSkus = func() map[string]*Sku {
		return map[string]*Sku{
			stripePixTestProduct1Tib:  {FeeFraction: 0.3, BalanceByteCountHumanReadable: "1tib"},
			stripePixTestProduct10Tib: {FeeFraction: 0.3, BalanceByteCountHumanReadable: "10tib"},
		}
	}
	// no per-network budget: it needs the database, and it is not what this
	// test is about (subscription_stripe_purchase_limit_db_test.go)
	stripePurchaseStartSettingsFunc = func() *stripePurchaseStartSettings { return &stripePurchaseStartSettings{} }
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               stripe.String(testServer.URL),
		MaxNetworkRetries: stripe.Int64(0),
	}))
	t.Cleanup(func() {
		stripeApiToken = previousToken
		stripeApiTokenFunc = previousTokenFunc
		stripePublishableKey = previousPublishableKey
		stripeCheckoutUrls = previousUrls
		stripeSkus = previousSkus
		stripePurchaseStartSettingsFunc = previousPurchaseStartSettings
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		testServer.Close()
	})
	return api
}

// The form of the newest session, and how many were made.
func (self *stripePixCheckoutTestApi) last() (url.Values, int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.forms) == 0 {
		return nil, 0
	}
	return self.forms[len(self.forms)-1], len(self.forms)
}

// A client session with no client address, so the per-address limits, which
// need redis, let it through (model.CheckOnboardingRateLimit, payDataIpLimiter).
func stripePixTestClientSession(networkId server.Id) *session.ClientSession {
	clientId := server.NewId()
	clientSession := session.Testing_CreateClientSession(context.Background(), &session.ByJwt{
		NetworkId: networkId,
		ClientId:  &clientId,
		UserId:    server.NewId(),
	})
	clientSession.ClientAddress = ""
	return clientSession
}

// The session parameters that would keep a Dashboard payment method off a
// checkout. Each is a prefix of the form keys stripe-go sends.
var stripePixTestPinningKeys = []string{
	// a fixed list shows only the methods on it
	"payment_method_types",
	// a fixed configuration shows only the methods it enables
	"payment_method_configuration",
	// an exclusion hides the methods it names
	"excluded_payment_method_types",
	// saving the method for later hides the methods that can't be saved
	"payment_intent_data[setup_future_usage]",
	// Adaptive Pricing does not apply to a session captured by hand
	"payment_intent_data[capture_method]",
}

// Checks that a data-pack session leaves its payment methods to the Dashboard
// and keeps the price in USD on the pack's own product.
func requireStripePixTestDashboardMethods(t testing.TB, label string, form url.Values, productId string, unitAmount string) {
	t.Helper()
	if form == nil {
		t.Fatalf("%s: no checkout session was made", label)
	}
	for key, values := range form {
		for _, prefix := range stripePixTestPinningKeys {
			if strings.HasPrefix(key, prefix) {
				t.Fatalf("%s: the session sets %s=%q, so the methods the Dashboard enables (Pix among them) may not show", label, key, values)
			}
		}
	}
	// Pix needs the BRL presentment that only Adaptive Pricing gives a USD
	// price; a gift order switches it off on purpose (gift_checkout_controller.go)
	if form.Get("adaptive_pricing[enabled]") == "false" {
		t.Fatalf("%s: the session switches Adaptive Pricing off, so Pix can't show on a USD price", label)
	}
	connect.AssertEqual(t, form.Get("mode"), "payment")
	// the price stays in USD: Adaptive Pricing converts it at checkout, and the
	// session and its line items stay in USD for the fulfilment and refunds
	connect.AssertEqual(t, form.Get("line_items[0][price_data][currency]"), "usd")
	connect.AssertEqual(t, form.Get("line_items[0][price_data][product]"), productId)
	connect.AssertEqual(t, form.Get("line_items[0][price_data][unit_amount]"), unitAmount)
	connect.AssertEqual(t, form.Get("line_items[0][quantity]"), "1")
}

// Every data-pack checkout the server makes, signed in (hosted, embedded, and
// the account panel's inline embedded form) and signed out (/pay/data/checkout,
// for a code by email or for a named network), leaves the payment methods to
// the Dashboard, so Pix shows wherever the Dashboard and Adaptive Pricing offer
// it, and keeps the USD price the fulfilment reads.
func TestStripeDataPackCheckoutsLeavePaymentMethodsToTheDashboard(t *testing.T) {
	api := newStripePixCheckoutTestApi(t)

	packs := []struct {
		itemId     string
		byteCount  model.ByteCount
		productId  string
		unitAmount string
	}{
		{itemId: StripeItemData1Tib, byteCount: model.Tib, productId: stripePixTestProduct1Tib, unitAmount: "300"},
		{itemId: StripeItemData10Tib, byteCount: 10 * model.Tib, productId: stripePixTestProduct10Tib, unitAmount: "2000"},
	}
	made := 0
	for _, pack := range packs {
		// signed in: the session names the buyer's network
		networkId := server.NewId()
		signedIn := stripePixTestClientSession(networkId)
		for _, c := range []struct {
			uiMode               string
			redirectOnCompletion string
		}{
			{uiMode: "", redirectOnCompletion: ""},
			{uiMode: StripeUiModeHosted, redirectOnCompletion: ""},
			{uiMode: StripeUiModeEmbedded, redirectOnCompletion: ""},
			{uiMode: StripeUiModeEmbedded, redirectOnCompletion: "never"},
		} {
			label := fmt.Sprintf("signed in %s ui_mode %q redirect %q", pack.itemId, c.uiMode, c.redirectOnCompletion)
			result, err := StripeCreateCheckoutSession(&StripeCreateCheckoutSessionArgs{
				ItemId:               pack.itemId,
				UiMode:               c.uiMode,
				RedirectOnCompletion: c.redirectOnCompletion,
			}, signedIn)
			if err != nil || result == nil || result.Error != nil || result.SessionId == "" {
				t.Fatalf("%s: %+v %v", label, result, err)
			}
			form, n := api.last()
			made += 1
			connect.AssertEqual(t, n, made)
			requireStripePixTestDashboardMethods(t, label, form, pack.productId, pack.unitAmount)
			connect.AssertEqual(t, form.Get("client_reference_id"), networkId.String())
		}

		// signed out, a code by email
		label := fmt.Sprintf("signed out %s, a code by email", pack.itemId)
		result, err := PayDataCheckout(&PayDataCheckoutArgs{
			ItemId: pack.itemId,
			Email:  "buyer@example.invalid",
		}, stripePixTestClientSession(server.NewId()))
		if err != nil || result == nil || result.Error != nil || result.Url == "" {
			t.Fatalf("%s: %+v %v", label, result, err)
		}
		form, n := api.last()
		made += 1
		connect.AssertEqual(t, n, made)
		requireStripePixTestDashboardMethods(t, label, form, pack.productId, pack.unitAmount)
		connect.AssertEqual(t, form.Get("customer_email"), "buyer@example.invalid")
		connect.AssertEqual(t, form.Get("client_reference_id"), "")

		// signed out, for a named network: the checkout PayDataCheckout makes
		// once the name has resolved (a database lookup)
		label = fmt.Sprintf("signed out %s, for a named network", pack.itemId)
		namedNetworkId := server.NewId()
		checkoutUrl, _, errCode, errMessage := payDataStripeCheckout(context.Background(), payDataTarget{
			ItemId:      pack.itemId,
			ByteCount:   pack.byteCount,
			NetworkId:   &namedNetworkId,
			NetworkName: "pixtestnet",
		})
		if checkoutUrl == "" || errMessage != "" {
			t.Fatalf("%s: %q %s %s", label, checkoutUrl, errCode, errMessage)
		}
		form, n = api.last()
		made += 1
		connect.AssertEqual(t, n, made)
		requireStripePixTestDashboardMethods(t, label, form, pack.productId, pack.unitAmount)
		connect.AssertEqual(t, form.Get("client_reference_id"), namedNetworkId.String())
		connect.AssertEqual(t, form.Get("metadata["+payDataMetadataApplyToNetwork+"]"), payDataMetadataApplyYes)
	}
}

// Who a data pack paid with Pix is for, as the checkout carries it.
type stripePixTestDestination string

const (
	// signed in: client_reference_id names the buyer's network
	stripePixTestSignedIn stripePixTestDestination = "signed in"
	// /pay/data/checkout for a named network: client_reference_id and the
	// apply_to_network metadata
	stripePixTestNamedNetwork stripePixTestDestination = "named network"
	// /pay/data/checkout with no network: the code goes to the email Stripe
	// collected
	stripePixTestEmailedCode stripePixTestDestination = "emailed code"
)

var stripePixTestDestinations = []stripePixTestDestination{
	stripePixTestSignedIn,
	stripePixTestNamedNetwork,
	stripePixTestEmailedCode,
}

// A data-pack checkout session paid with Pix, as Stripe's checkout events
// carry it under Adaptive Pricing: the session in USD (the $3 pack), what the
// buyer was shown in BRL in presentment_details.
func stripePixTestSession(sessionId string, paymentStatus string, destination stripePixTestDestination, networkId server.Id) map[string]any {
	object := map[string]any{
		"id":              sessionId,
		"object":          "checkout.session",
		"mode":            "payment",
		"status":          "complete",
		"payment_status":  paymentStatus,
		"currency":        "usd",
		"amount_subtotal": 300,
		"amount_total":    300,
		"presentment_details": map[string]any{
			"presentment_amount":   1650,
			"presentment_currency": "brl",
		},
		"payment_method_types": []any{"card", "pix"},
		"payment_intent":       "pi_synthetic_" + sessionId,
		"customer_details":     map[string]any{"email": "buyer@example.invalid"},
		"metadata":             map[string]any{payDataMetadataItemId: StripeItemData1Tib},
	}
	switch destination {
	case stripePixTestSignedIn:
		object["client_reference_id"] = networkId.String()
	case stripePixTestNamedNetwork:
		object["client_reference_id"] = networkId.String()
		object["metadata"] = map[string]any{
			payDataMetadataItemId:         StripeItemData1Tib,
			payDataMetadataApplyToNetwork: payDataMetadataApplyYes,
			payDataMetadataNetworkId:      networkId.String(),
			payDataMetadataNetworkName:    "pixtestnet",
		}
	}
	return object
}

// A Pix payment completes the checkout unpaid, and nothing of the fulfilment
// runs, not even the read of what it bought; the Pix clearing
// (async_payment_succeeded, paid) starts it. A Pix that expired unpaid
// (async_payment_failed) starts nothing and is recorded once per session, with
// the USD amount and the buyer's email for support. Each delivery is answered
// 200, so Stripe doesn't retry it. Every way a data pack is bought.
func TestStripePixDataPackIsFulfilledOnlyOnceThePixClears(t *testing.T) {
	recorded := map[string]*model.PaymentReconciliationEvent{}
	previousRecord := stripeRecordCheckoutPaymentFailed
	stripeRecordCheckoutPaymentFailed = func(ctx context.Context, event *model.PaymentReconciliationEvent) (bool, error) {
		// once per session, as model.AddPaymentReconciliationEventOnce
		if _, ok := recorded[event.Evidence]; ok {
			return false, nil
		}
		recorded[event.Evidence] = event
		return true, nil
	}
	t.Cleanup(func() {
		stripeRecordCheckoutPaymentFailed = previousRecord
	})

	for _, destination := range stripePixTestDestinations {
		// the fulfilment reads the line items first; a supporter line then
		// leaves the rest to invoice.paid, so no database is needed here
		api := newStripeCheckoutPaymentTestApi(t, false)
		clientSession := session.Testing_CreateClientSession(context.Background(), nil)
		networkId := server.NewId()
		deliver := func(eventType string, sessionId string, paymentStatus string) {
			t.Helper()
			result, err := StripeWebhook(stripeWebhookEvent(t, eventType, stripePixTestSession(sessionId, paymentStatus, destination, networkId)), clientSession)
			if err != nil || result == nil || result.Error != nil {
				t.Fatalf("%s: %s %s (%s): %+v %v", destination, eventType, sessionId, paymentStatus, result, err)
			}
		}

		paidSession := fmt.Sprintf("cs_synthetic_pix_paid_%s", strings.ReplaceAll(string(destination), " ", "_"))
		// the buyer has the QR code: the checkout is complete, the Pix not paid
		deliver("checkout.session.completed", paidSession, "unpaid")
		// an out-of-order success event still needs the money
		deliver("checkout.session.async_payment_succeeded", paidSession, "unpaid")
		if reads := api.reads(); reads != 0 {
			t.Fatalf("%s: a Pix checkout started its fulfilment (%d line item reads) before the Pix was paid", destination, reads)
		}
		// the bank confirms the Pix
		deliver("checkout.session.async_payment_succeeded", paidSession, "paid")
		if reads := api.reads(); reads != 1 {
			t.Fatalf("%s: a paid Pix must be fulfilled, got %d line item reads", destination, reads)
		}

		failedSession := fmt.Sprintf("cs_synthetic_pix_expired_%s", strings.ReplaceAll(string(destination), " ", "_"))
		deliver("checkout.session.completed", failedSession, "unpaid")
		// the QR code expired unpaid, delivered three times
		for range 3 {
			deliver("checkout.session.async_payment_failed", failedSession, "unpaid")
		}
		if reads := api.reads(); reads != 1 {
			t.Fatalf("%s: a Pix that expired unpaid started a fulfilment (%d line item reads in all)", destination, reads)
		}
		record, ok := recorded[failedSession]
		if !ok {
			t.Fatalf("%s: the expired Pix was not recorded", destination)
		}
		if record.Store != model.SubscriptionMarketStripe || record.Action != model.PaymentReconcileActionPaymentFailed {
			t.Fatalf("%s: the expired Pix's record is %+v", destination, record)
		}
		connect.AssertEqual(t, record.Details["amount_total"], 300)
		connect.AssertEqual(t, record.Details["customer_email"], "buyer@example.invalid")
		connect.AssertEqual(t, record.Details["mode"], "payment")
		switch destination {
		case stripePixTestEmailedCode:
			// no network: support finds the buyer by the email
			connect.AssertEqual(t, record.NetworkId == nil, true)
		default:
			if record.NetworkId == nil || *record.NetworkId != networkId {
				t.Fatalf("%s: the expired Pix's record names network %v, want %s", destination, record.NetworkId, networkId)
			}
		}
	}
	connect.AssertEqual(t, len(recorded), len(stripePixTestDestinations))
}
