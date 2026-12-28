package controller

// Hermetic tests for the hourly payment reconciliation task (UPGRADE.md §8).
// Every store API is a fake httptest backend behind the same seams the S5
// Play webhook tests use; the credential seams default to ABSENT so the tests
// run identically with or without a local vault.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// disableAllReconcileStores pins every store to "no credentials" and restores
// the seams on cleanup. Called first in every test so the suite is hermetic
// even on a machine whose vault carries real store credentials.
func disableAllReconcileStores(t testing.TB) func() {
	closeScope := guardPaymentReconciliationConnections(t)
	// a store call's retry never waits in tests (payment_reconcile_retry.go);
	// a test that reads the waits replaces it again
	prevRetrySleep := paymentReconcileRetrySleep
	paymentReconcileRetrySleep = func(ctx context.Context, d time.Duration) bool { return ctx.Err() == nil }
	prevStripe := stripeReconcileHasCredentials
	prevApple := appleReconcileHasCredentials
	prevPlay := playReconcileHasCredentials
	prevSolana := solanaReconcileHasCredentials
	prevX402 := x402ReconcileHasCredentials
	prevMonero := moneroReconcileHasCredentials
	prevZcash := zcashReconcileHasCredentials
	prevCryptoRail := cryptoRailReconcileHasCredentials
	stripeReconcileHasCredentials = func() bool { return false }
	appleReconcileHasCredentials = func() bool { return false }
	playReconcileHasCredentials = func() bool { return false }
	solanaReconcileHasCredentials = func() bool { return false }
	x402ReconcileHasCredentials = func() bool { return false }
	moneroReconcileHasCredentials = func() bool { return false }
	zcashReconcileHasCredentials = func() bool { return false }
	cryptoRailReconcileHasCredentials = func() bool { return false }
	t.Cleanup(func() {
		paymentReconcileRetrySleep = prevRetrySleep
		stripeReconcileHasCredentials = prevStripe
		appleReconcileHasCredentials = prevApple
		playReconcileHasCredentials = prevPlay
		solanaReconcileHasCredentials = prevSolana
		x402ReconcileHasCredentials = prevX402
		moneroReconcileHasCredentials = prevMonero
		zcashReconcileHasCredentials = prevZcash
		cryptoRailReconcileHasCredentials = prevCryptoRail
	})
	return closeScope
}

func reconcileTestSession(t testing.TB, ctx context.Context) *session.ClientSession {
	ctx, cancel := context.WithCancelCause(ctx)
	t.Cleanup(func() { cancel(nil) })
	ctx = context.WithValue(ctx, paymentReconcileConnectionKey{}, &paymentReconcileConnectionState{cancel: cancel})
	clientId := server.NewId()
	return session.Testing_CreateClientSession(ctx, &session.ByJwt{
		NetworkId: server.NewId(),
		ClientId:  &clientId,
		UserId:    server.NewId(),
	})
}

func countReconcileEvents(events []*model.PaymentReconciliationEvent, store string, action string) int {
	count := 0
	for _, event := range events {
		if event.Store == store && event.Action == action {
			count += 1
		}
	}
	return count
}

func removeProEntitlementMetadata(t testing.TB, ctx context.Context, networkId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE transfer_balance SET pro = false WHERE network_id = $1`,
			networkId,
		))
	})
	model.UpdateProNetwork(ctx, networkId)
	connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
}

func countProEntitlementRepairMarkers(ctx context.Context, networkId server.Id) int {
	markerCount := 0
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT COUNT(*)
			FROM transfer_balance
			WHERE network_id = $1
			  AND pro
			  AND start_balance_byte_count = 0
			  AND balance_byte_count = 0
			  AND net_revenue_nano_cents = 0
			  AND subsidy_net_revenue_nano_cents = 0
			  AND NOT paid
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&markerCount))
			}
		})
	})
	return markerCount
}

// A vault file is not itself a credential. SKU-only, malformed and blank-token
// resources must skip Stripe before the reconciler reaches the strict token
// accessor; only a nonblank api.token enables remote calls.
func TestStripeReconcileCredentialsRequireNonblankAPIToken(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want bool
	}{
		{name: "sku only", yaml: "skus:\n  pro: price_test\n", want: false},
		{name: "malformed", yaml: "api: [\n", want: false},
		{name: "blank token", yaml: "api:\n  token: '   '\n", want: false},
		{name: "numeric token", yaml: "api:\n  token: 123\n", want: false},
		{name: "sequence token", yaml: "api:\n  token: [sk_test]\n", want: false},
		{name: "wrong api shape", yaml: "api: scalar\n", want: false},
		{name: "token", yaml: "api:\n  token: sk_test_reconcile\n", want: true},
	}
	for _, c := range cases {
		pop := server.Vault.PushSimpleResource("stripe.yml", []byte(c.yaml))
		got := stripeReconcileCredentialsPresent()
		pop()
		if got != c.want {
			t.Errorf("%s credentials = %t, want %t", c.name, got, c.want)
		}
	}
}

// Malformed Apple resources are absence, not a process panic. Every required
// field must be nonblank before the authenticated pull client can run.
func TestAppleReconcileCredentialsRequireCompleteServerAPIIdentity(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want bool
	}{
		{name: "malformed", yaml: "issuer_id: [\n", want: false},
		{name: "missing key", yaml: "issuer_id: issuer\nprivate_key: key\napp_store_notifications:\n  bundle_id: app\n", want: false},
		{name: "numeric key", yaml: "app_store_server_api_key_id: 123\nissuer_id: issuer\nprivate_key: key\napp_store_notifications:\n  bundle_id: app\n", want: false},
		{name: "blank bundle", yaml: "app_store_server_api_key_id: key-id\nissuer_id: issuer\nprivate_key: key\napp_store_notifications:\n  bundle_id: '  '\n", want: false},
		{name: "complete", yaml: "app_store_server_api_key_id: key-id\nissuer_id: issuer\nprivate_key: key\napp_store_notifications:\n  bundle_id: app.example\n", want: true},
	}
	for _, c := range cases {
		pop := server.Vault.PushSimpleResource("apple.yml", []byte(c.yaml))
		got := appleReconcileCredentialsFromVault() != nil
		pop()
		if got != c.want {
			t.Errorf("%s Apple credentials = %t, want %t", c.name, got, c.want)
		}
	}
}

// Play needs both the OAuth/package identity and a decodable nonempty SKU
// catalog. File existence alone previously admitted malformed resources into
// strict map assertions inside the run.
func TestPlayReconcileCredentialsRequireOAuthPackageAndSKUs(t *testing.T) {
	validGoogle := "webhook:\n  package_name: app.example\noauth:\n  client_id: client\n  client_secret: secret\n  refresh_token: refresh\n"
	validPlay := "skus:\n  pro: {}\n"
	cases := []struct {
		name       string
		googleYAML string
		playYAML   string
		want       bool
	}{
		{name: "malformed google", googleYAML: "oauth: [\n", playYAML: validPlay, want: false},
		{name: "blank oauth", googleYAML: "webhook:\n  package_name: app.example\noauth:\n  client_id: client\n  client_secret: ''\n  refresh_token: refresh\n", playYAML: validPlay, want: false},
		{name: "numeric oauth", googleYAML: "webhook:\n  package_name: app.example\noauth:\n  client_id: client\n  client_secret: 123\n  refresh_token: refresh\n", playYAML: validPlay, want: false},
		{name: "malformed skus", googleYAML: validGoogle, playYAML: "skus: [\n", want: false},
		{name: "empty skus", googleYAML: validGoogle, playYAML: "skus: {}\n", want: false},
		{name: "complete", googleYAML: validGoogle, playYAML: validPlay, want: true},
	}
	for _, c := range cases {
		popGoogle := server.Vault.PushSimpleResource("google.yml", []byte(c.googleYAML))
		popPlay := server.Config.PushSimpleResource("play.yml", []byte(c.playYAML))
		got := playReconcileCredentialsPresent()
		popPlay()
		popGoogle()
		if got != c.want {
			t.Errorf("%s Play credentials = %t, want %t", c.name, got, c.want)
		}
	}
}

// Helius reconciliation consumes helius.api_key specifically; unrelated
// webhook fields or an invalid YAML file cannot enable Solana RPC calls.
func TestSolanaReconcileCredentialsRequireNonblankHeliusAPIKey(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want bool
	}{
		{name: "malformed", yaml: "helius: [\n", want: false},
		{name: "unrelated", yaml: "helius:\n  webhook_auth_header: secret\n", want: false},
		{name: "blank", yaml: "helius:\n  api_key: '  '\n", want: false},
		{name: "numeric", yaml: "helius:\n  api_key: 123\n", want: false},
		{name: "complete", yaml: "helius:\n  api_key: test-key\n", want: true},
	}
	for _, c := range cases {
		pop := server.Vault.PushSimpleResource("helius.yml", []byte(c.yaml))
		got := solanaReconcileCredentialsPresent()
		pop()
		if got != c.want {
			t.Errorf("%s Solana credentials = %t, want %t", c.name, got, c.want)
		}
	}
}

// Reproduce the simulator's SKU-only vault shape through the orchestration
// path. It must emit skipped_store rather than entering reconcileStripe and
// recovering an unsafe token assertion as an error event.
func TestPaymentReconcileSkipsStripeWithSKUOnlyVault(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		previous := stripeReconcileHasCredentials
		stripeReconcileHasCredentials = stripeReconcileCredentialsPresent
		t.Cleanup(func() { stripeReconcileHasCredentials = previous })
		pop := server.Vault.PushSimpleResource("stripe.yml", []byte("skus:\n  pro: price_test\n"))
		t.Cleanup(pop)

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, len(result.SkippedStores), 1)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionSkippedStore), 1)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionError), 0)
	})
}

// Credential checks run outside each store's panic-isolation block, so every
// production checker must fail closed on malformed optional resources. This
// exercises all four together through the real run orchestration (x402 and
// the crypto rails stay switched off by disableAllReconcileStores).
func TestPaymentReconcileMalformedCredentialResourcesSkipAllStores(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		previousStripe := stripeReconcileHasCredentials
		previousApple := appleReconcileHasCredentials
		previousPlay := playReconcileHasCredentials
		previousSolana := solanaReconcileHasCredentials
		stripeReconcileHasCredentials = stripeReconcileCredentialsPresent
		appleReconcileHasCredentials = func() bool { return appleReconcileCredentialsFromVault() != nil }
		playReconcileHasCredentials = playReconcileCredentialsPresent
		solanaReconcileHasCredentials = solanaReconcileCredentialsPresent
		t.Cleanup(func() {
			stripeReconcileHasCredentials = previousStripe
			appleReconcileHasCredentials = previousApple
			playReconcileHasCredentials = previousPlay
			solanaReconcileHasCredentials = previousSolana
		})
		pops := []func(){
			server.Vault.PushSimpleResource("stripe.yml", []byte("api: [\n")),
			server.Vault.PushSimpleResource("apple.yml", []byte("issuer_id: [\n")),
			server.Vault.PushSimpleResource("google.yml", []byte("oauth: [\n")),
			server.Vault.PushSimpleResource("helius.yml", []byte("helius: [\n")),
			server.Config.PushSimpleResource("play.yml", []byte("skus: [\n")),
		}
		for _, pop := range pops {
			t.Cleanup(pop)
		}

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.SkippedStores, model.PaymentReconcileStores)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionSkippedStore), 1)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketApple, model.PaymentReconcileActionSkippedStore), 1)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketGoogle, model.PaymentReconcileActionSkippedStore), 1)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketSolana, model.PaymentReconcileActionSkippedStore), 1)
	})
}

// ----- stripe fake backend -----

type stripeReconcileTestEnv struct {
	// raw invoice objects the GET /v1/invoices listing serves, in its order.
	// As Stripe, the listing serves only the invoices created at or after its
	// created[gte]; an invoice with no "created" counts as made when served.
	listInvoices []map[string]any
	// raw event objects the GET /v1/events listing serves, newest first: those
	// of the listing's type created at or after its created[gte], as Stripe
	// serves them, an event with no "created" counting as made when served
	events            []map[string]any
	eventListRequests atomic.Int64
	// the listing's page size, which it serves after starting_after; 0 serves
	// every invoice on one page
	listPageSize int
	listRequests atomic.Int64
	// subscription id -> the invoices GET /v1/invoices?subscription= serves
	// (the customer.subscription.deleted webhook's listing); none for any
	// other subscription
	subscriptionInvoices map[string][]map[string]any
	// invoice id -> the expanded object GET /v1/invoices/{id} serves
	fullInvoices   map[string]map[string]any
	failList       bool
	statusRequests atomic.Int64
	// invoice id -> the reads of GET /v1/invoices/{id}
	invoiceReadsLock sync.Mutex
	invoiceReads     map[string]int
	// charge id -> the object GET /v1/charges/{id} serves; any other id is 404
	charges        map[string]map[string]any
	chargeRequests atomic.Int64
	// Overrides exercise invalid, partial, and failed destination lookups.
	checkoutResponse any
	checkoutStatus   int
	// the gift leg's reads (payment_reconcile_gift.go): session id -> the
	// object GET /v1/checkout/sessions/{id} serves (any other id is 404), or
	// the status it fails with instead; set them with setCheckoutSession and
	// failCheckoutSession
	checkoutSessionsLock    sync.Mutex
	checkoutSessions        map[string]map[string]any
	checkoutSessionFailures map[string]int
	checkoutSessionReads    map[string]int
	// called with the session id before a session read is answered
	onCheckoutSessionRead func(sessionId string)
	// the refund leg's listings (payment_reconcile_stripe_refunds.go), newest
	// first, as GET /v1/refunds and GET /v1/disputes serve them; empty unless
	// a test sets them
	refunds             []map[string]any
	disputes            []map[string]any
	refundListRequests  atomic.Int64
	disputeListRequests atomic.Int64
	// the reads of GET /v1/disputes/{id}, which serves the dispute of that id
	// in disputes, and answers any other id 404 as Stripe does
	disputeReadRequests atomic.Int64

	cancellations stripeTestCancellations

	testServer *httptest.Server
}

// The checkout session GET /v1/checkout/sessions/{id} serves from now on.
func (self *stripeReconcileTestEnv) setCheckoutSession(sessionId string, session map[string]any) {
	self.checkoutSessionsLock.Lock()
	defer self.checkoutSessionsLock.Unlock()
	self.checkoutSessions[sessionId] = session
	delete(self.checkoutSessionFailures, sessionId)
}

// The status GET /v1/checkout/sessions/{id} fails with from now on.
func (self *stripeReconcileTestEnv) failCheckoutSession(sessionId string, status int) {
	self.checkoutSessionsLock.Lock()
	defer self.checkoutSessionsLock.Unlock()
	self.checkoutSessionFailures[sessionId] = status
}

// How many times the session was read.
func (self *stripeReconcileTestEnv) checkoutSessionReadCount(sessionId string) int {
	self.checkoutSessionsLock.Lock()
	defer self.checkoutSessionsLock.Unlock()
	return self.checkoutSessionReads[sessionId]
}

// How many times GET /v1/invoices/{id} served the invoice.
func (self *stripeReconcileTestEnv) invoiceReadCount(invoiceId string) int {
	self.invoiceReadsLock.Lock()
	defer self.invoiceReadsLock.Unlock()
	return self.invoiceReads[invoiceId]
}

func newStripeReconcileTestEnv(t testing.TB) *stripeReconcileTestEnv {
	env := &stripeReconcileTestEnv{
		subscriptionInvoices:    map[string][]map[string]any{},
		invoiceReads:            map[string]int{},
		fullInvoices:            map[string]map[string]any{},
		charges:                 map[string]map[string]any{},
		checkoutSessions:        map[string]map[string]any{},
		checkoutSessionFailures: map[string]int{},
		checkoutSessionReads:    map[string]int{},
	}

	// as Stripe: the objects of a listing created at or after its
	// created[gte], in the listing's order; an object with no "created"
	// counts as made now. ok is false for a created[gte] that is no number.
	createdSince := func(r *http.Request, objects []map[string]any) (since []map[string]any, ok bool) {
		createdGte := r.URL.Query().Get("created[gte]")
		if createdGte == "" {
			return slices.Clone(objects), true
		}
		sinceUnix, err := strconv.ParseInt(createdGte, 10, 64)
		if err != nil {
			return nil, false
		}
		since = []map[string]any{}
		for _, object := range objects {
			if created, ok := stripeTestUnixTime(object["created"]); ok && created < sinceUnix {
				continue
			}
			since = append(since, object)
		}
		return since, true
	}

	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /v1/subscriptions/{subscriptionId}", func(w http.ResponseWriter, r *http.Request) {
		env.cancellations.handler(func() map[string]map[string]any { return env.fullInvoices }, func(w http.ResponseWriter, object any) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(object)
		})(w, r)
	})
	mux.HandleFunc("GET /v1/invoices", func(w http.ResponseWriter, r *http.Request) {
		env.listRequests.Add(1)
		if subscriptionId := r.URL.Query().Get("subscription"); subscriptionId != "" {
			invoices := env.subscriptionInvoices[subscriptionId]
			if invoices == nil {
				invoices = []map[string]any{}
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"data":     invoices,
				"has_more": false,
			})
			return
		}
		if env.failList {
			http.Error(w, "backend error", http.StatusInternalServerError)
			return
		}
		invoices, ok := createdSince(r, env.listInvoices)
		if !ok {
			http.Error(w, "invalid created[gte]", http.StatusBadRequest)
			return
		}
		// as Stripe: the page after starting_after, in the listing's order
		if startingAfter := r.URL.Query().Get("starting_after"); startingAfter != "" {
			index := slices.IndexFunc(invoices, func(invoice map[string]any) bool {
				return invoice["id"] == startingAfter
			})
			if index < 0 {
				http.Error(w, "no such invoice", http.StatusBadRequest)
				return
			}
			invoices = invoices[index+1:]
		}
		hasMore := false
		if 0 < env.listPageSize && env.listPageSize < len(invoices) {
			invoices = invoices[:env.listPageSize]
			hasMore = true
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"data":     invoices,
			"has_more": hasMore,
		})
	})
	mux.HandleFunc("GET /v1/invoices/{invoiceId}", func(w http.ResponseWriter, r *http.Request) {
		env.statusRequests.Add(1)
		env.invoiceReadsLock.Lock()
		env.invoiceReads[r.PathValue("invoiceId")] += 1
		env.invoiceReadsLock.Unlock()
		invoice, ok := env.fullInvoices[r.PathValue("invoiceId")]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(invoice)
	})
	mux.HandleFunc("GET /v1/charges/{chargeId}", func(w http.ResponseWriter, r *http.Request) {
		env.chargeRequests.Add(1)
		charge, ok := env.charges[r.PathValue("chargeId")]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(charge)
	})
	mux.HandleFunc("GET /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		if env.checkoutStatus != 0 {
			http.Error(w, "synthetic checkout lookup failure", env.checkoutStatus)
			return
		}
		response := env.checkoutResponse
		if response == nil {
			response = map[string]any{"data": []any{}, "has_more": false}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
	})
	mux.HandleFunc("GET /v1/checkout/sessions/{sessionId}", func(w http.ResponseWriter, r *http.Request) {
		sessionId := r.PathValue("sessionId")
		env.checkoutSessionsLock.Lock()
		env.checkoutSessionReads[sessionId] += 1
		onRead := env.onCheckoutSessionRead
		env.checkoutSessionsLock.Unlock()
		if onRead != nil {
			onRead(sessionId)
		}
		env.checkoutSessionsLock.Lock()
		failure := env.checkoutSessionFailures[sessionId]
		session, ok := env.checkoutSessions[sessionId]
		env.checkoutSessionsLock.Unlock()
		if failure != 0 {
			http.Error(w, "synthetic checkout session failure", failure)
			return
		}
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"type": "invalid_request_error",
				"code": "resource_missing",
			}})
			return
		}
		// as Stripe: the payment intent and its charge are objects only when
		// the read expands them; otherwise the session names the intent's id
		if intent, ok := session["payment_intent"].(map[string]any); ok &&
			!slices.Contains(r.URL.Query()["expand[]"], "payment_intent.latest_charge") {
			collapsed := maps.Clone(session)
			collapsed["payment_intent"] = intent["id"]
			session = collapsed
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(session)
	})
	// as Stripe: the page after starting_after, in the listing's order
	listAfter := func(w http.ResponseWriter, r *http.Request, objects []map[string]any) {
		if startingAfter := r.URL.Query().Get("starting_after"); startingAfter != "" {
			index := slices.IndexFunc(objects, func(object map[string]any) bool {
				return object["id"] == startingAfter
			})
			if index < 0 {
				http.Error(w, "no such object", http.StatusBadRequest)
				return
			}
			objects = objects[index+1:]
		}
		if objects == nil {
			objects = []map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"data":     objects,
			"has_more": false,
		})
	}
	mux.HandleFunc("GET /v1/refunds", func(w http.ResponseWriter, r *http.Request) {
		env.refundListRequests.Add(1)
		listAfter(w, r, env.refunds)
	})
	mux.HandleFunc("GET /v1/disputes", func(w http.ResponseWriter, r *http.Request) {
		env.disputeListRequests.Add(1)
		listAfter(w, r, env.disputes)
	})
	mux.HandleFunc("GET /v1/disputes/{disputeId}", func(w http.ResponseWriter, r *http.Request) {
		env.disputeReadRequests.Add(1)
		for _, dispute := range env.disputes {
			if dispute["id"] == r.PathValue("disputeId") {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(dispute)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
			"type": "invalid_request_error",
			"code": "resource_missing",
		}})
	})
	mux.HandleFunc("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		env.eventListRequests.Add(1)
		events, ok := createdSince(r, env.events)
		if !ok {
			http.Error(w, "invalid created[gte]", http.StatusBadRequest)
			return
		}
		if eventType := r.URL.Query().Get("type"); eventType != "" {
			events = slices.DeleteFunc(events, func(event map[string]any) bool {
				return event["type"] != eventType
			})
		}
		listAfter(w, r, events)
	})
	env.testServer = httptest.NewServer(mux)

	prevBaseUrl := stripeApiBaseUrl
	prevTokenFunc := stripeApiTokenFunc
	prevHasCredentials := stripeReconcileHasCredentials
	stripeApiBaseUrl = env.testServer.URL
	stripeApiTokenFunc = func() string { return "sk_test_reconcile" }
	stripeReconcileHasCredentials = func() bool { return true }

	t.Cleanup(func() {
		stripeApiBaseUrl = prevBaseUrl
		stripeApiTokenFunc = prevTokenFunc
		stripeReconcileHasCredentials = prevHasCredentials
		env.testServer.Close()
	})

	return env
}

// A Stripe object's unix time field as a test wrote it (an int, an int64 from
// time.Unix, or a float64 decoded from json); ok is false when it is absent
// or not a number.
func stripeTestUnixTime(value any) (unix int64, ok bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		return int64(v), true
	}
	return 0, false
}

// the expanded invoice shape BOTH legs read: stripeHandleInvoicePaid
// (StripeInvoiceExpanded: lines + subscription metadata) and the status leg
// (stripeReconcileInvoiceExpanded: subscription status). The invoice took
// payment (amount_paid); a trial's $0 invoice sets amount_paid to 0.
func stripeTestFullInvoice(
	invoiceId string,
	subscriptionId string,
	networkId server.Id,
	periodStart time.Time,
	periodEnd time.Time,
	subscriptionStatus string,
	cancelAtPeriodEnd bool,
) map[string]any {
	return map[string]any{
		"id":          invoiceId,
		"status":      "paid",
		"amount_paid": 1000,
		"customer":    map[string]any{"id": "cus_reconcile", "email": ""},
		"lines": map[string]any{
			"data": []map[string]any{
				{
					"type":         "subscription",
					"subscription": subscriptionId,
					"period": map[string]any{
						"start": periodStart.Unix(),
						"end":   periodEnd.Unix(),
					},
				},
			},
		},
		"subscription": map[string]any{
			"id":                   subscriptionId,
			"status":               subscriptionStatus,
			"cancel_at_period_end": cancelAtPeriodEnd,
			"metadata": map[string]any{
				"network_id": networkId.String(),
			},
		},
	}
}

// ----- apple fake backend -----

type appleReconcileTestEnv struct {
	// original transaction id -> the statuses response the fake API serves
	statuses map[string]*appleSubscriptionStatusesResponse
	// original transaction id -> the failing answers served, in order, before
	// the statuses response
	failures map[string][]appleReconcileTestFailure
	// original transaction id -> how many times its statuses were read
	reads     map[string]int
	readsLock sync.Mutex

	testServer *httptest.Server
}

// A failing answer of the fake App Store Server API: an HTTP status and the
// App Store's error object with errorCode.
type appleReconcileTestFailure struct {
	status    int
	errorCode int64
}

// How many times the statuses of transactionId were read.
func (self *appleReconcileTestEnv) readCount(transactionId string) int {
	self.readsLock.Lock()
	defer self.readsLock.Unlock()
	return self.reads[transactionId]
}

func newAppleReconcileTestEnv(t testing.TB, productIds []string) *appleReconcileTestEnv {
	env := &appleReconcileTestEnv{
		statuses: map[string]*appleSubscriptionStatusesResponse{},
		failures: map[string][]appleReconcileTestFailure{},
		reads:    map[string]int{},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /inApps/v1/subscriptions/{transactionId}", func(w http.ResponseWriter, r *http.Request) {
		transactionId := r.PathValue("transactionId")
		env.readsLock.Lock()
		env.reads[transactionId] += 1
		var failure *appleReconcileTestFailure
		if failures := env.failures[transactionId]; 0 < len(failures) {
			failure = &failures[0]
			env.failures[transactionId] = failures[1:]
		}
		env.readsLock.Unlock()
		if failure != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(failure.status)
			json.NewEncoder(w).Encode(map[string]any{"errorCode": failure.errorCode, "errorMessage": "synthetic failure"})
			return
		}
		statuses, ok := env.statuses[transactionId]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(statuses)
	})
	// the notification history leg's reads: no notifications
	mux.HandleFunc("POST /inApps/v1/notifications/history", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"notificationHistory":[],"hasMore":false}`)
	})
	env.testServer = httptest.NewServer(mux)

	prevBaseUrl := appleAppStoreServerApiBaseUrl
	prevCredentials := appleReconcileCredentialsFunc
	prevAuthHeader := appleServerApiAuthHeaderFunc
	prevHasCredentials := appleReconcileHasCredentials
	appleAppStoreServerApiBaseUrl = env.testServer.URL
	appleReconcileCredentialsFunc = func() *appleServerApiCredentials {
		return &appleServerApiCredentials{
			KeyId:      "TESTKEY",
			IssuerId:   "test-issuer",
			PrivateKey: "unused",
			BundleId:   "network.ur.test",
			ProductIds: productIds,
		}
	}
	appleServerApiAuthHeaderFunc = func(ctx context.Context, header http.Header) {
		header.Add("Authorization", "Bearer test-token")
	}
	appleReconcileHasCredentials = func() bool { return true }

	t.Cleanup(func() {
		appleAppStoreServerApiBaseUrl = prevBaseUrl
		appleReconcileCredentialsFunc = prevCredentials
		appleServerApiAuthHeaderFunc = prevAuthHeader
		appleReconcileHasCredentials = prevHasCredentials
		env.testServer.Close()
	})

	return env
}

// appleTestJws fabricates the JWS shape the App Store Server API serves. Only
// the payload is read (the reconciler pulls it directly from Apple over an
// authenticated channel and does not re-verify the signature), so the header
// and signature are stand-ins.
func appleTestJws(t testing.TB, claims map[string]any) string {
	payload, err := json.Marshal(claims)
	connect.AssertEqual(t, err, nil)
	return fmt.Sprintf(
		"%s.%s.%s",
		base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256"}`)),
		base64.RawURLEncoding.EncodeToString(payload),
		base64.RawURLEncoding.EncodeToString([]byte("sig")),
	)
}

func appleTestTransactionClaims(
	t testing.TB,
	networkId server.Id,
	transactionId string,
	productId string,
	purchaseTime time.Time,
	expiresTime time.Time,
) map[string]any {
	claims := map[string]any{
		"appAccountToken": networkId.String(),
		"transactionId":   transactionId,
		"productId":       productId,
		"purchaseDate":    purchaseTime.UnixMilli(),
		"expiresDate":     expiresTime.UnixMilli(),
		"price":           5000,
	}
	// Round-trip through JSON so the map carries JSON-decoded value types
	// (float64), exactly like every production claims map: the webhook
	// verifier and appleDecodeJwsPayload both produce json.Unmarshal output,
	// and appleControllerInt64Claim accepts float64/json.Number -- NOT the Go
	// int64 a raw fixture literal would carry.
	claimsJson, err := json.Marshal(claims)
	connect.AssertEqual(t, err, nil)
	var normalized map[string]any
	connect.AssertEqual(t, json.Unmarshal(claimsJson, &normalized), nil)
	return normalized
}

// appleTestCredit seeds an already-credited apple subscriber through the SAME
// ledger-gated shape the webhook uses, in a ReadCommitted tx as the webhook, the
// client's report and the reconciler credit: the period's Pro cycle is granted
// with it (model.GrantProCycleInTx grants nothing at another isolation).
func appleTestCredit(
	t testing.TB,
	ctx context.Context,
	networkId server.Id,
	transactionId string,
	productId string,
	purchaseTime time.Time,
	expiresTime time.Time,
) {
	transaction := &validatedAppleTransaction{
		networkId:     networkId,
		transactionId: transactionId,
		productId:     productId,
		purchaseTime:  purchaseTime,
		expiresTime:   expiresTime,
		netRevenue:    model.UsdToNanoCents(4.0),
	}
	credited := false
	server.Tx(ctx, func(tx server.PgTx) {
		credited = appleCreditSubscriptionTransactionInTx(tx, ctx, server.NewId(), transaction)
	}, server.TxReadCommitted)
	connect.AssertEqual(t, credited, true)
	model.UpdateProNetwork(ctx, networkId)
}

// ----- solana fake RPC -----

type solanaReconcileTestEnv struct {
	// signatures the fake chain knows; everything else answers null
	onChain map[string]bool

	testServer *httptest.Server

	stateLock sync.Mutex
	// getSignatureStatuses calls still to answer with a 503
	statusFailures int
	// getSignatureStatuses calls that reached the fake
	statusRequests int
}

// Answers the next count getSignatureStatuses calls with a 503.
func (self *solanaReconcileTestEnv) failStatuses(count int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.statusFailures += count
}

// The getSignatureStatuses calls that reached the fake.
func (self *solanaReconcileTestEnv) statusRequestCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.statusRequests
}

func newSolanaReconcileTestEnv(t testing.TB) *solanaReconcileTestEnv {
	env := &solanaReconcileTestEnv{
		onChain: map[string]bool{},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		json.NewDecoder(r.Body).Decode(&request)
		if request.Method == "getTokenAccountsByOwner" {
			// the receivers hold no USDC token account here: the receiver
			// leg (solana_receiver_sweep.go) has no history to read
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"result":  map[string]any{"context": map[string]any{"slot": 1}, "value": []any{}},
			})
			return
		}
		if request.Method != "getSignatureStatuses" || len(request.Params) == 0 {
			http.Error(w, "unknown method", http.StatusBadRequest)
			return
		}
		fail := false
		func() {
			env.stateLock.Lock()
			defer env.stateLock.Unlock()
			env.statusRequests += 1
			if 0 < env.statusFailures {
				env.statusFailures -= 1
				fail = true
			}
		}()
		if fail {
			http.Error(w, "synthetic: service unavailable", http.StatusServiceUnavailable)
			return
		}
		signatures, _ := request.Params[0].([]any)
		value := []any{}
		for _, signature := range signatures {
			if signatureStr, ok := signature.(string); ok && env.onChain[signatureStr] {
				value = append(value, map[string]any{
					"slot":               1,
					"confirmationStatus": "finalized",
				})
			} else {
				value = append(value, nil)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"result":  map[string]any{"value": value},
		})
	})
	env.testServer = httptest.NewServer(mux)

	prevRpcUrl := solanaRpcUrlFunc
	prevHasCredentials := solanaReconcileHasCredentials
	solanaRpcUrlFunc = func() string { return env.testServer.URL }
	solanaReconcileHasCredentials = func() bool { return true }

	t.Cleanup(func() {
		solanaRpcUrlFunc = prevRpcUrl
		solanaReconcileHasCredentials = prevHasCredentials
		env.testServer.Close()
	})

	return env
}

// ----- the tests -----

// TestPaymentReconcileSkipsStoresWithoutCredentials pins §8 principle 5: an
// env with no store credentials (local, test) skips every store with a
// visible audit row and still heartbeats -- never fails.
func TestPaymentReconcileSkipsStoresWithoutCredentials(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		connect.AssertEqual(t, result.Ended, 0)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.SkippedStores, model.PaymentReconcileStores)

		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		for _, store := range model.PaymentReconcileStores {
			connect.AssertEqual(t, countReconcileEvents(events, store, model.PaymentReconcileActionSkippedStore), 1)
			// a skipped store never advances its watermark
			_, ok := model.GetPaymentReconcileWatermark(ctx, store)
			connect.AssertEqual(t, ok, false)
		}
		connect.AssertEqual(t, countReconcileEvents(events, model.PaymentReconcileStoreAll, model.PaymentReconcileActionHeartbeat), 1)
	})
}

// TestPaymentReconcileHeartbeatAndWatermarkOnNoOpRun pins §8 principle 3: a
// run that repairs nothing writes ONLY the heartbeat, and a store that
// completed advances its watermark so the next run's listing is incremental.
func TestPaymentReconcileHeartbeatAndWatermarkOnNoOpRun(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		newStripeReconcileTestEnv(t)

		before := server.NowUtc()
		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		connect.AssertEqual(t, result.Ended, 0)
		connect.AssertEqual(t, result.Errors, 0)

		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.PaymentReconcileStoreAll, model.PaymentReconcileActionHeartbeat), 1)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionCredited), 0)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionEnded), 0)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionError), 0)

		// the completed store's watermark advanced to the run time
		watermark, ok := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, watermark.Before(before), false)

		// a second run advances it again
		result2, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		watermark2, ok := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, watermark2.Before(watermark), false)
		_ = result2
	})
}

// TestPaymentReconcileStoreFailureIsolated pins §8 principle 4: one broken
// store is recorded and skipped for the run without starving the others, and
// its watermark does NOT advance (the window is re-examined next run).
func TestPaymentReconcileStoreFailureIsolated(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		stripeEnv.failList = true
		newSolanaReconcileTestEnv(t)

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 1)

		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionError), 1)
		connect.AssertEqual(t, countReconcileEvents(events, model.PaymentReconcileStoreAll, model.PaymentReconcileActionHeartbeat), 1)

		// the failed store's watermark did not advance; the healthy store's did
		_, ok := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, ok, false)
		_, ok = model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketSolana)
		connect.AssertEqual(t, ok, true)
	})
}

func TestPaymentReconcileStoreWatermarkDecision(t *testing.T) {
	for _, test := range []struct {
		name                      string
		complete, dryRun          bool
		errorsBefore, errorsAfter int
		want                      bool
	}{
		{name: "healthy complete store", complete: true, want: true},
		{name: "per-object error", complete: true, errorsAfter: 1, want: false},
		{name: "prior store error is isolated", complete: true, errorsBefore: 7, errorsAfter: 7, want: true},
		{name: "current store error after prior error", complete: true, errorsBefore: 7, errorsAfter: 8, want: false},
		{name: "budget incomplete", complete: false, want: false},
		{name: "dry run", complete: true, dryRun: true, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := paymentReconcileStoreCanAdvanceWatermark(
				test.complete,
				test.dryRun,
				test.errorsBefore,
				test.errorsAfter,
			)
			connect.AssertEqual(t, got, test.want)
		})
	}
}

func TestPaymentReconcileStoreErrorCountDoesNotCreateResult(t *testing.T) {
	run := &paymentReconcileRun{
		storeResults: map[string]*PaymentReconcileStoreResult{},
	}
	connect.AssertEqual(t, run.watermarkErrorCount(model.SubscriptionMarketGoogle), 0)
	connect.AssertEqual(t, len(run.storeResults), 0)

	run.countStoreError(model.SubscriptionMarketGoogle)
	run.countStoreError(model.SubscriptionMarketGoogle)
	connect.AssertEqual(t, run.watermarkErrorCount(model.SubscriptionMarketGoogle), 2)
	connect.AssertEqual(t, run.storeResult(model.SubscriptionMarketGoogle).Errors, 2)
}

// A store can finish iterating while recording per-object errors. That is not
// an error-free pass and must not consume the store's retry frontier. Other
// stores and the global heartbeat still continue through the ordinary
// isolation boundary.
func TestPaymentReconcilePerObjectErrorDoesNotAdvanceStoreWatermark(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		playEnv := newPlayWebhookTestEnv(t, map[string]*Sku{
			"supporter_monthly": {Supporter: true},
		})
		newSolanaReconcileTestEnv(t)
		previousHasCredentials := playReconcileHasCredentials
		playReconcileHasCredentials = func() bool { return true }
		t.Cleanup(func() { playReconcileHasCredentials = previousHasCredentials })

		now := server.NowUtc().Truncate(time.Microsecond)
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconcileplaystatusfailure", server.NewId())
		purchaseToken := "play-reconcile-status-failure"
		startTime := now.Add(-24 * time.Hour)
		endTime := now.Add(24 * time.Hour)
		connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          startTime,
			EndTime:            endTime,
			PurchaseToken:      purchaseToken,
			SubscriptionMarket: model.SubscriptionMarketGoogle,
		}), nil)
		playEnv.subscriptions[purchaseToken] = playTestSubscription(
			networkId,
			"supporter_monthly",
			startTime,
			endTime,
		)

		priorWatermark := now.Add(-6 * time.Hour)
		connect.AssertEqual(t, model.SetPaymentReconcileWatermark(ctx, model.SubscriptionMarketGoogle, priorWatermark), nil)
		playEnv.statusFailures[purchaseToken] = http.StatusInternalServerError

		failed, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, failed.Errors, 1)
		failedEvents := model.GetPaymentReconciliationEvents(ctx, failed.RunId)
		connect.AssertEqual(t, countReconcileEvents(failedEvents, model.SubscriptionMarketGoogle, model.PaymentReconcileActionError), 1)
		connect.AssertEqual(t, countReconcileEvents(failedEvents, model.PaymentReconcileStoreAll, model.PaymentReconcileActionHeartbeat), 1)
		watermark, ok := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketGoogle)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, watermark.Equal(priorWatermark), true)
		_, solanaWatermarkSet := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketSolana)
		connect.AssertEqual(t, solanaWatermarkSet, true)

		delete(playEnv.statusFailures, purchaseToken)
		playEnv.subscriptions[purchaseToken].SubscriptionState = "SUBSCRIPTION_STATE_CANCELED"
		healthy, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, healthy.Errors, 0)
		watermark, ok = model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketGoogle)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, watermark.After(priorWatermark), true)
	})
}

// TestPaymentReconcileStripeCreditsMissedInvoice pins the stripe credit
// direction: a paid subscription invoice Stripe knows and our stripe_invoice
// ledger does not is credited THROUGH the webhook path (same network
// resolution, same ledger gate), exactly once across repeated runs.
func TestPaymentReconcileStripeCreditsMissedInvoice(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)

		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconcilestripe1", userId)

		invoiceId := "in_reconcile_missed_1"
		now := server.NowUtc().Truncate(time.Second)
		stripeEnv.listInvoices = []map[string]any{
			{"id": invoiceId, "total": 1000},
		}
		stripeEnv.fullInvoices[invoiceId] = stripeTestFullInvoice(
			invoiceId, "sub_reconcile_1", networkId,
			now.Add(-1*time.Hour), now.Add(30*24*time.Hour),
			"active", false,
		)

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 1)
		connect.AssertEqual(t, result.Errors, 0)

		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionCredited), 1)

		// the credit landed through the ledger-gated path
		balances := model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertEqual(t, balances[0].Pro, true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		ledgerNetworkId, credited := model.GetStripeInvoiceNetworkId(ctx, invoiceId)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, ledgerNetworkId, networkId)

		// a second run finds the ledger row and credits nothing new
		result2, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result2.Credited, 0)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 1)
	})
}

// The Stripe invoice period is not the entitlement expiry: a successful
// payment carries one manual-payment grace window, without relying on the
// local test database's timestamp timezone conversion.
func TestStripeInvoiceCreditIncludesManualPaymentGrace(t *testing.T) {
	stripeEnv := newStripeReconcileTestEnv(t)
	networkId := server.NewId()
	invoiceId := "in_synthetic_manual_grace"
	periodStart := time.Date(2099, time.January, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := periodStart.Add(30 * 24 * time.Hour)
	stripeEnv.fullInvoices[invoiceId] = stripeTestFullInvoice(
		invoiceId, "sub_synthetic_manual_grace", networkId,
		periodStart, periodEnd, "active", false,
	)

	credit, err := stripeResolveInvoiceCredit(
		invoiceId, &session.ClientSession{Ctx: context.Background()},
	)
	connect.AssertEqual(t, err, nil)
	if credit == nil {
		t.Fatal("synthetic paid subscription invoice was not credited")
	}
	connect.AssertEqual(t, credit.networkId, networkId)
	if !credit.startTime.Equal(periodStart) {
		t.Fatalf("credit starts at %v; want %v", credit.startTime, periodStart)
	}
	if !credit.paidEndTime.Equal(periodEnd) {
		t.Fatalf("credit's paid period ends at %v; want %v", credit.paidEndTime, periodEnd)
	}
	if !credit.endTime.Equal(periodEnd.Add(manualPaymentGracePeriod)) {
		t.Fatalf("credit ends at %v; want %v", credit.endTime, periodEnd.Add(manualPaymentGracePeriod))
	}
}

// The yearly plan's 14-day trial starts with a $0 invoice. Its window got the
// 30-day manual-payment grace, so a trial whose first charge failed stayed Pro
// for 44 days without a payment (20 such networks on 2026-11-13). A window no
// payment paid for gets the day App Store and Play trials get (owner,
// 2026-11-13).
func TestStripeInvoiceCreditGivesAFreePeriodADay(t *testing.T) {
	stripeEnv := newStripeReconcileTestEnv(t)
	periodStart := time.Date(2099, time.January, 1, 0, 0, 0, 0, time.UTC)
	trialEnd := periodStart.Add(14 * 24 * time.Hour)
	for _, c := range []struct {
		invoiceId     string
		invoiceStatus string
		amountPaid    int64
		wantGrace     time.Duration
	}{
		// the trial's $0 invoice
		{invoiceId: "in_synthetic_free_trial", invoiceStatus: "paid", amountPaid: 0, wantGrace: SubscriptionGracePeriod},
		// a paid period keeps the manual-payment grace
		{invoiceId: "in_synthetic_paid_after_trial", invoiceStatus: "paid", amountPaid: 4000, wantGrace: manualPaymentGracePeriod},
	} {
		invoice := stripeTestFullInvoice(
			c.invoiceId, "sub_synthetic_free_trial", server.NewId(),
			periodStart, trialEnd, "past_due", false,
		)
		invoice["status"] = c.invoiceStatus
		invoice["amount_paid"] = c.amountPaid
		stripeEnv.fullInvoices[c.invoiceId] = invoice

		credit, err := stripeResolveInvoiceCredit(
			c.invoiceId, &session.ClientSession{Ctx: context.Background()},
		)
		connect.AssertEqual(t, err, nil)
		if credit == nil {
			t.Fatalf("%s: the subscription invoice was not credited", c.invoiceId)
		}
		if !credit.paidEndTime.Equal(trialEnd) {
			t.Errorf("%s: the paid period ends at %v; want the invoice's period end %v", c.invoiceId, credit.paidEndTime, trialEnd)
		}
		if !credit.endTime.Equal(trialEnd.Add(c.wantGrace)) {
			t.Errorf("%s: the window ends at %v; want %v past the period, at %v", c.invoiceId, credit.endTime, c.wantGrace, trialEnd.Add(c.wantGrace))
		}
	}
}

// The invoice period reaches the timestamp columns, which pgx writes from a
// time's wall clock, dropping its zone. time.Unix answers in Local on every
// machine, even one whose zone is UTC, so an unconverted period fails here
// wherever this runs.
func TestStripeInvoiceCreditTimesAreUtc(t *testing.T) {
	stripeEnv := newStripeReconcileTestEnv(t)
	invoiceId := "in_synthetic_utc_period"
	periodStart := time.Date(2099, time.January, 1, 0, 0, 0, 0, time.UTC)
	stripeEnv.fullInvoices[invoiceId] = stripeTestFullInvoice(
		invoiceId, "sub_synthetic_utc_period", server.NewId(),
		periodStart, periodStart.Add(30*24*time.Hour), "active", false,
	)

	credit, err := stripeResolveInvoiceCredit(
		invoiceId, &session.ClientSession{Ctx: context.Background()},
	)
	connect.AssertEqual(t, err, nil)
	if credit == nil {
		t.Fatal("synthetic paid subscription invoice was not credited")
	}
	if credit.startTime.Location() != time.UTC || credit.paidEndTime.Location() != time.UTC || credit.endTime.Location() != time.UTC {
		t.Fatal("the credit's times were left in the process's zone, want them in time.UTC")
	}
}

// A paid invoice can outlive the network named by its subscription metadata.
// The lifecycle lock must still refuse every ledger/credit write, but this
// terminal business exception must not masquerade as a Stripe adapter error
// that pins the whole store watermark. The one-hour overlap lists the invoice
// again, which adds no credit-side write and no second record: the
// disposition is written once per invoice. Before, every pass that listed it
// wrote another.
func TestPaymentReconcileStripeDeletedDestinationIsDurableNotStoreError(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)

		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "syntheticdeletedstripe", userId)
		deletePaymentTestNetwork(t, ctx, networkId, userId)

		invoiceId := "in_synthetic_deleted_destination_2099"
		now := server.NowUtc()
		stripeEnv.listInvoices = []map[string]any{{"id": invoiceId, "total": 1700}}
		stripeEnv.fullInvoices[invoiceId] = stripeTestFullInvoice(
			invoiceId, "sub_synthetic_deleted_destination_2099", networkId,
			now.Add(-time.Hour), now.Add(17*24*time.Hour),
			"active", false,
		)

		before := server.NowUtc()
		first, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, first.Credited, 0)
		connect.AssertEqual(t, first.Errors, 0)
		firstEvents := model.GetPaymentReconciliationEvents(ctx, first.RunId)
		connect.AssertEqual(t, countReconcileEvents(firstEvents, model.SubscriptionMarketStripe, model.PaymentReconcileActionCreditUnfulfillable), 1)
		connect.AssertEqual(t, countReconcileEvents(firstEvents, model.SubscriptionMarketStripe, model.PaymentReconcileActionError), 0)
		connect.AssertEqual(t, countReconcileEvents(firstEvents, model.SubscriptionMarketStripe, model.PaymentReconcileActionCredited), 0)

		var terminal *model.PaymentReconciliationEvent
		for _, event := range firstEvents {
			if event.Store == model.SubscriptionMarketStripe && event.Action == model.PaymentReconcileActionCreditUnfulfillable {
				terminal = event
			}
		}
		connect.AssertNotEqual(t, terminal, nil)
		connect.AssertEqual(t, terminal.NetworkId, nil)
		connect.AssertEqual(t, terminal.Evidence, invoiceId)
		connect.AssertEqual(t, terminal.Details["reason"], "destination_deleted")
		connect.AssertEqual(t, terminal.Details["leg"], "credit")

		_, credited := model.GetStripeInvoiceNetworkId(ctx, invoiceId)
		connect.AssertEqual(t, credited, false)
		renewals, balances := paymentGuardWriteCounts(ctx, invoiceId)
		connect.AssertEqual(t, renewals, 0)
		connect.AssertEqual(t, balances, 0)
		watermark, ok := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, watermark.Before(before), false)

		second, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, second.Credited, 0)
		connect.AssertEqual(t, second.Errors, 0)
		// the overlap listed the invoice again (its credit was refused again)
		// and recorded nothing more
		connect.AssertEqual(t, second.StoreResults[model.SubscriptionMarketStripe].Examined, 1)
		secondEvents := model.GetPaymentReconciliationEvents(ctx, second.RunId)
		connect.AssertEqual(t, countReconcileEvents(secondEvents, model.SubscriptionMarketStripe, model.PaymentReconcileActionCreditUnfulfillable), 0)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionCreditUnfulfillable, invoiceId), 1)
		_, credited = model.GetStripeInvoiceNetworkId(ctx, invoiceId)
		connect.AssertEqual(t, credited, false)
		renewals, balances = paymentGuardWriteCounts(ctx, invoiceId)
		connect.AssertEqual(t, renewals, 0)
		connect.AssertEqual(t, balances, 0)
	})
}

// The terminal event is the only durable handle for an uncreditable paid
// invoice. If that one insert fails, both dry-run and real passes report an
// error; the real pass must retain its watermark so the normal overlap retries
// the invoice. A later successful append may then advance naturally.
func TestPaymentReconcileStripeDeletedDestinationAuditFailurePinsWatermark(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)

		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "syntheticauditfailure", userId)
		deletePaymentTestNetwork(t, ctx, networkId, userId)
		invoiceId := "in_synthetic_audit_failure_2099"
		now := server.NowUtc()
		stripeEnv.listInvoices = []map[string]any{{"id": invoiceId, "total": 1700}}
		stripeEnv.fullInvoices[invoiceId] = stripeTestFullInvoice(
			invoiceId, "sub_synthetic_audit_failure_2099", networkId,
			now.Add(-time.Hour), now.Add(17*24*time.Hour),
			"active", false,
		)

		// a dry run appends its row, and a real run appends the disposition once
		previousAdder := addPaymentReconciliationEvent
		previousOnceAdder := addPaymentReconciliationEventOnce
		failTerminalAppend := true
		addPaymentReconciliationEvent = func(connOwner server.PgConn, ctx context.Context, event *model.PaymentReconciliationEvent) error {
			if failTerminalAppend && event.Action == model.PaymentReconcileActionCreditUnfulfillable {
				return errors.New("synthetic terminal audit append failure")
			}
			return model.AddPaymentReconciliationEventInConn(connOwner, ctx, event)
		}
		addPaymentReconciliationEventOnce = func(connOwner server.PgConn, ctx context.Context, event *model.PaymentReconciliationEvent) (bool, error) {
			if failTerminalAppend && event.Action == model.PaymentReconcileActionCreditUnfulfillable {
				return false, errors.New("synthetic terminal audit append failure")
			}
			return model.AddPaymentReconciliationEventOnceInConn(connOwner, ctx, event)
		}
		t.Cleanup(func() {
			addPaymentReconciliationEvent = previousAdder
			addPaymentReconciliationEventOnce = previousOnceAdder
		})

		dryRun, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{DryRun: true},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, dryRun.Errors, 1)
		connect.AssertEqual(t, countReconcileEvents(model.GetPaymentReconciliationEvents(ctx, dryRun.RunId), model.SubscriptionMarketStripe, model.PaymentReconcileActionCreditUnfulfillable), 0)
		_, watermarkSet := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, watermarkSet, false)

		failedReal, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, failedReal.Errors, 1)
		connect.AssertEqual(t, countReconcileEvents(model.GetPaymentReconciliationEvents(ctx, failedReal.RunId), model.SubscriptionMarketStripe, model.PaymentReconcileActionCreditUnfulfillable), 0)
		_, watermarkSet = model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, watermarkSet, false)

		failTerminalAppend = false
		retried, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, retried.Errors, 0)
		connect.AssertEqual(t, countReconcileEvents(model.GetPaymentReconciliationEvents(ctx, retried.RunId), model.SubscriptionMarketStripe, model.PaymentReconcileActionCreditUnfulfillable), 1)
		_, watermarkSet = model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, watermarkSet, true)
		_, credited := model.GetStripeInvoiceNetworkId(ctx, invoiceId)
		connect.AssertEqual(t, credited, false)
	})
}

// A completed credit has its own durable ledger and business writes. Preserve
// the existing best-effort audit contract: losing only that secondary event
// must not report a store error or replay the successful credit window.
func TestPaymentReconcileCompletedCreditAuditFailureRemainsBestEffort(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "syntheticcreditedaudit", server.NewId())
		invoiceId := "in_synthetic_credited_audit_2099"
		now := server.NowUtc()
		stripeEnv.listInvoices = []map[string]any{{"id": invoiceId, "total": 1700}}
		stripeEnv.fullInvoices[invoiceId] = stripeTestFullInvoice(
			invoiceId, "sub_synthetic_credited_audit_2099", networkId,
			now.Add(-time.Hour), now.Add(17*24*time.Hour),
			"active", false,
		)

		previousAdder := addPaymentReconciliationEvent
		addPaymentReconciliationEvent = func(connOwner server.PgConn, ctx context.Context, event *model.PaymentReconciliationEvent) error {
			if event.Action == model.PaymentReconcileActionCredited {
				return errors.New("synthetic completed-credit audit append failure")
			}
			return model.AddPaymentReconciliationEventInConn(connOwner, ctx, event)
		}
		t.Cleanup(func() { addPaymentReconciliationEvent = previousAdder })

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 1)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, countReconcileEvents(model.GetPaymentReconciliationEvents(ctx, result.RunId), model.SubscriptionMarketStripe, model.PaymentReconcileActionCredited), 0)
		_, watermarkSet := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, watermarkSet, true)
		_, credited := model.GetStripeInvoiceNetworkId(ctx, invoiceId)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 1)
	})
}

// Dry-run destination qualification must describe the same terminal refusal
// as the real path while preserving an active sibling's ordinary would-credit
// result. Neither observation may consume a ledger, entitlement, or watermark.
func TestPaymentReconcileStripeDryRunQualifiesDeletedDestination(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)

		deletedNetworkId := server.NewId()
		deletedUserId := server.NewId()
		model.Testing_CreateNetwork(ctx, deletedNetworkId, "syntheticdrydeleted", deletedUserId)
		deletePaymentTestNetwork(t, ctx, deletedNetworkId, deletedUserId)
		activeNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, activeNetworkId, "syntheticdryactive", server.NewId())

		deletedInvoiceId := "in_synthetic_dry_deleted_2099"
		activeInvoiceId := "in_synthetic_dry_active_2099"
		now := server.NowUtc()
		stripeEnv.listInvoices = []map[string]any{
			{"id": deletedInvoiceId, "total": 1700},
			{"id": activeInvoiceId, "total": 1700},
		}
		stripeEnv.fullInvoices[deletedInvoiceId] = stripeTestFullInvoice(
			deletedInvoiceId, "sub_synthetic_dry_deleted_2099", deletedNetworkId,
			now.Add(-time.Hour), now.Add(17*24*time.Hour),
			"active", false,
		)
		stripeEnv.fullInvoices[activeInvoiceId] = stripeTestFullInvoice(
			activeInvoiceId, "sub_synthetic_dry_active_2099", activeNetworkId,
			now.Add(-time.Hour), now.Add(17*24*time.Hour),
			"active", false,
		)

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{DryRun: true},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 1)
		connect.AssertEqual(t, result.Errors, 0)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionCreditUnfulfillable), 1)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionWouldCredit), 1)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionError), 0)

		for _, event := range events {
			if event.Store != model.SubscriptionMarketStripe || event.Action != model.PaymentReconcileActionCreditUnfulfillable {
				continue
			}
			connect.AssertEqual(t, event.DryRun, true)
			connect.AssertEqual(t, event.NetworkId, nil)
			connect.AssertEqual(t, event.Evidence, deletedInvoiceId)
			connect.AssertEqual(t, event.Details["reason"], "destination_deleted")
			connect.AssertEqual(t, event.Details["leg"], "credit")
		}
		_, deletedCredited := model.GetStripeInvoiceNetworkId(ctx, deletedInvoiceId)
		_, activeCredited := model.GetStripeInvoiceNetworkId(ctx, activeInvoiceId)
		connect.AssertEqual(t, deletedCredited, false)
		connect.AssertEqual(t, activeCredited, false)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, activeNetworkId)), 0)
		_, watermarkSet := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, watermarkSet, false)
	})
}

// TestPaymentReconcileStripeCreditRacesLateWebhook pins §8 principle 1: the
// reconciler credits through the SAME gate the webhook uses, so a reconcile
// racing a late invoice.paid delivery for the same invoice produces exactly
// one credit between them: one renewal, one period's balance, and one cycle
// with one grant.
func TestPaymentReconcileStripeCreditRacesLateWebhook(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)

		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconcilestriperace", userId)

		invoiceId := "in_reconcile_race_1"
		now := server.NowUtc().Truncate(time.Second)
		periodStart := now.Add(-1 * time.Hour)
		periodEnd := now.Add(30 * 24 * time.Hour)
		invoiceTotal := 1000
		stripeEnv.listInvoices = []map[string]any{
			{"id": invoiceId, "total": invoiceTotal},
		}
		stripeEnv.fullInvoices[invoiceId] = stripeTestFullInvoice(
			invoiceId, "sub_reconcile_race_1", networkId,
			periodStart, periodEnd,
			"active", false,
		)

		webhookSession := session.Testing_CreateClientSession(ctx, nil)

		start := make(chan struct{})
		done := make(chan error, 2)
		go func() {
			<-start
			_, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
			done <- err
		}()
		go func() {
			<-start
			// the late webhook delivery of the same invoice
			_, err := stripeHandleInvoicePaid(&StripeEventInvoiceObject{
				Id:    invoiceId,
				Total: invoiceTotal,
			}, webhookSession)
			done <- err
		}()
		close(start)
		// drain BOTH workers before asserting: an assert failure FailNows the
		// attempt goroutine, and TestEnv.Run's teardown (pg pool Close) then
		// blocks on any sibling goroutine still holding a db connection -- the
		// hang is forever because close(done) is deferred behind teardown
		raceErr1 := <-done
		raceErr2 := <-done
		connect.AssertEqual(t, raceErr1, nil)
		connect.AssertEqual(t, raceErr2, nil)

		// exactly one credit between the two paths: the period's balance records
		// the invoice's revenue, and the cycle's grant its share of it, all of it
		// for a one-cycle month. The same float expression the credit path uses
		// (stripeHandleInvoicePaid), so the comparison cannot drift by an ulp
		netRevenue := model.UsdToNanoCents((1.0 - 0.3) * float64(invoiceTotal) / 100.0)
		raced := readReconcileTestEntitlement(t, ctx, networkId)
		raced.assertCredit(t, "the raced invoice", reconcileTestCredit{
			startTime:    periodStart,
			paidEndTime:  periodEnd,
			endTime:      periodEnd.Add(manualPaymentGracePeriod),
			netRevenue:   netRevenue,
			cycleEndTime: periodEnd,
		})
		balances := model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertEqual(t, balances[0].BalanceByteCount, reconcileTestProByteCount)

		// neither a later run, a redelivery nor the hourly sweep credits or
		// grants it again
		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		_, err = stripeHandleInvoicePaid(&StripeEventInvoiceObject{
			Id:    invoiceId,
			Total: invoiceTotal,
		}, webhookSession)
		connect.AssertEqual(t, err, nil)
		model.Testing_GrantDueProCycles(ctx, server.NowUtc())
		assertReconcileTestKept(t, "the raced invoice", ctx, networkId, raced)
	})
}

// TestPaymentReconcileStripeRepairsMissingProMetadata pins the old active
// status fast path: a credited renewal whose balance lost Pro metadata used to
// be accepted as healthy because Stripe still said active. The repair must add
// only a zero-value entitlement marker, preserve the original bytes/revenue,
// refresh the cache after commit, and be idempotent. The cycle's grant lost its
// Pro metadata too: its data stays, and its cycle is never granted again. A
// healthy sibling is the negative control.
func TestPaymentReconcileStripeRepairsMissingProMetadata(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconcilestripemetadata", server.NewId())
		invoiceId := "in_reconcile_metadata_1"
		startTime := now.Add(-24 * time.Hour)
		periodEnd := now.Add(29 * 24 * time.Hour)
		endTime := periodEnd.Add(manualPaymentGracePeriod)
		credited, err := stripeCreditInvoicePaid(
			ctx,
			networkId,
			invoiceId,
			model.UsdToNanoCents(7.0),
			startTime,
			endTime,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		stripeEnv.fullInvoices[invoiceId] = stripeTestFullInvoice(
			invoiceId,
			"sub_reconcile_metadata_1",
			networkId,
			startTime,
			periodEnd,
			"active",
			false,
		)

		healthyNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, healthyNetworkId, "reconcilestripemetadatahealthy", server.NewId())
		healthyInvoiceId := "in_reconcile_metadata_healthy_1"
		credited, err = stripeCreditInvoicePaid(
			ctx,
			healthyNetworkId,
			healthyInvoiceId,
			model.UsdToNanoCents(7.0),
			startTime,
			endTime,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		stripeEnv.fullInvoices[healthyInvoiceId] = stripeTestFullInvoice(
			healthyInvoiceId,
			"sub_reconcile_metadata_healthy_1",
			healthyNetworkId,
			startTime,
			periodEnd,
			"active",
			false,
		)
		healthy := readReconcileTestEntitlement(t, ctx, healthyNetworkId)
		healthy.assertCredit(t, "the healthy sibling", reconcileTestCredit{
			startTime:    startTime,
			paidEndTime:  periodEnd,
			endTime:      endTime,
			netRevenue:   model.UsdToNanoCents(7.0),
			cycleEndTime: periodEnd,
		})

		mismatchedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, mismatchedNetworkId, "reconcilestripemetadatamismatch", server.NewId())
		mismatchedInvoiceId := "in_reconcile_metadata_mismatch_1"
		credited, err = stripeCreditInvoicePaid(
			ctx,
			mismatchedNetworkId,
			mismatchedInvoiceId,
			model.UsdToNanoCents(7.0),
			startTime,
			endTime,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		stripeEnv.fullInvoices[mismatchedInvoiceId] = stripeTestFullInvoice(
			mismatchedInvoiceId,
			"sub_reconcile_metadata_mismatch_1",
			mismatchedNetworkId,
			startTime,
			periodEnd,
			"active",
			false,
		)
		server.Tx(ctx, func(tx server.PgTx) {
			// Simulate corrupted local ownership: provider metadata still names
			// the renewal network, but the immutable credit ledger does not.
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE stripe_invoice SET network_id = $2 WHERE invoice_id = $1`,
				mismatchedInvoiceId,
				healthyNetworkId,
			))
		})
		removeProEntitlementMetadata(t, ctx, mismatchedNetworkId)

		periodMismatchedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, periodMismatchedNetworkId, "reconcilestripemetadatawindow", server.NewId())
		periodMismatchedInvoiceId := "in_reconcile_metadata_window_1"
		credited, err = stripeCreditInvoicePaid(
			ctx,
			periodMismatchedNetworkId,
			periodMismatchedInvoiceId,
			model.UsdToNanoCents(7.0),
			startTime,
			endTime,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		stripeEnv.fullInvoices[periodMismatchedInvoiceId] = stripeTestFullInvoice(
			periodMismatchedInvoiceId,
			"sub_reconcile_metadata_window_1",
			periodMismatchedNetworkId,
			startTime.Add(time.Hour),
			periodEnd,
			"active",
			false,
		)
		removeProEntitlementMetadata(t, ctx, periodMismatchedNetworkId)

		var beforeByteCount model.ByteCount
		var beforeRevenue model.NanoCents
		var beforeBalanceCount int
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE transfer_balance SET pro = false WHERE network_id = $1`,
				networkId,
			))
		})
		model.UpdateProNetwork(ctx, networkId)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		server.Db(ctx, func(conn server.PgConn) {
			result, queryErr := conn.Query(
				ctx,
				`
				SELECT COUNT(*),
				       COALESCE(SUM(start_balance_byte_count), 0),
				       COALESCE(SUM(net_revenue_nano_cents + subsidy_net_revenue_nano_cents), 0)
				FROM transfer_balance
				WHERE network_id = $1
				`,
				networkId,
			)
			server.WithPgResult(result, queryErr, func() {
				if result.Next() {
					server.Raise(result.Scan(&beforeBalanceCount, &beforeByteCount, &beforeRevenue))
				}
			})
		})

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		connect.AssertEqual(t, result.EntitlementsRepaired, 1)
		connect.AssertEqual(t, result.StoreResults[model.SubscriptionMarketStripe].EntitlementsRepaired, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)

		var afterByteCount model.ByteCount
		var afterRevenue model.NanoCents
		var afterBalanceCount int
		var markerCount int
		server.Db(ctx, func(conn server.PgConn) {
			queryResult, queryErr := conn.Query(
				ctx,
				`
				SELECT COUNT(*),
				       COALESCE(SUM(start_balance_byte_count), 0),
				       COALESCE(SUM(net_revenue_nano_cents + subsidy_net_revenue_nano_cents), 0),
				       COUNT(*) FILTER (
				           WHERE pro
				             AND start_balance_byte_count = 0
				             AND balance_byte_count = 0
				             AND net_revenue_nano_cents = 0
				             AND subsidy_net_revenue_nano_cents = 0
				             AND NOT paid
				       )
				FROM transfer_balance
				WHERE network_id = $1
				`,
				networkId,
			)
			server.WithPgResult(queryResult, queryErr, func() {
				if queryResult.Next() {
					server.Raise(queryResult.Scan(&afterBalanceCount, &afterByteCount, &afterRevenue, &markerCount))
				}
			})
		})
		connect.AssertEqual(t, afterBalanceCount, beforeBalanceCount+1)
		connect.AssertEqual(t, afterByteCount, beforeByteCount)
		connect.AssertEqual(t, afterRevenue, beforeRevenue)
		connect.AssertEqual(t, markerCount, 1)
		// what the credit wrote: the period's balance without data, and the
		// cycle's grant; the repair's marker spans the period's window
		connect.AssertEqual(t, beforeBalanceCount, 2)
		connect.AssertEqual(t, beforeByteCount, reconcileTestProByteCount)
		repaired := readReconcileTestEntitlement(t, ctx, networkId)
		markers, _ := repaired.proBalances()
		connect.AssertEqual(t, len(markers), 1)
		connect.AssertEqual(t, markers[0].startTime.Equal(startTime), true)
		connect.AssertEqual(t, markers[0].endTime.Equal(endTime), true)
		connect.AssertEqual(t, len(repaired.cycles), 1)
		assertReconcileTestKept(t, "the healthy sibling", ctx, healthyNetworkId, healthy)
		connect.AssertEqual(t, model.IsProNetwork(ctx, mismatchedNetworkId), false)
		connect.AssertEqual(t, countProEntitlementRepairMarkers(ctx, mismatchedNetworkId), 0)
		connect.AssertEqual(t, model.IsProNetwork(ctx, periodMismatchedNetworkId), false)
		connect.AssertEqual(t, countProEntitlementRepairMarkers(ctx, periodMismatchedNetworkId), 0)

		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionEntitlementRepaired), 1)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionCredited), 0)

		result2, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result2.EntitlementsRepaired, 0)
		server.Db(ctx, func(conn server.PgConn) {
			queryResult, queryErr := conn.Query(ctx, `SELECT COUNT(*) FROM transfer_balance WHERE network_id = $1`, networkId)
			server.WithPgResult(queryResult, queryErr, func() {
				if queryResult.Next() {
					server.Raise(queryResult.Scan(&afterBalanceCount))
				}
			})
		})
		connect.AssertEqual(t, afterBalanceCount, beforeBalanceCount+1)

		// the running cycle had its grant, so the hourly sweep grants no other
		// for it, on the repaired network or on one left for an operator
		mismatched := readReconcileTestEntitlement(t, ctx, mismatchedNetworkId)
		grantedNetworkIds, endedNetworkIds := model.Testing_GrantDueProCycles(ctx, server.NowUtc())
		connect.AssertEqual(t, len(grantedNetworkIds), 0)
		connect.AssertEqual(t, len(endedNetworkIds), 0)
		assertReconcileTestKept(t, "the repaired network", ctx, networkId, repaired)
		assertReconcileTestKept(t, "the healthy sibling", ctx, healthyNetworkId, healthy)
		connect.AssertEqual(t, readReconcileTestEntitlement(t, ctx, mismatchedNetworkId), mismatched)
	})
}

// TestPaymentReconcileDryRunReportsMissingProMetadataWithoutRepair pins the
// metadata-only dry-run contract: provider reads and the exact-window check
// run, but no marker/cache update lands. A later real run performs the repair.
func TestPaymentReconcileDryRunReportsMissingProMetadataWithoutRepair(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconciledryrunmetadata", server.NewId())
		invoiceId := "in_reconcile_dryrun_metadata_1"
		startTime := now.Add(-24 * time.Hour)
		endTime := now.Add(29 * 24 * time.Hour)
		credited, err := stripeCreditInvoicePaid(
			ctx,
			networkId,
			invoiceId,
			model.UsdToNanoCents(7.0),
			startTime,
			endTime,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		stripeEnv.fullInvoices[invoiceId] = stripeTestFullInvoice(
			invoiceId,
			"sub_reconcile_dryrun_metadata_1",
			networkId,
			startTime,
			endTime.Add(-SubscriptionGracePeriod),
			"active",
			false,
		)
		removeProEntitlementMetadata(t, ctx, networkId)

		dryResult, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{
				DryRun: true,
				Stores: []string{model.SubscriptionMarketStripe},
			},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, dryResult.EntitlementsRepaired, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		connect.AssertEqual(t, countProEntitlementRepairMarkers(ctx, networkId), 0)
		dryEvents := model.GetPaymentReconciliationEvents(ctx, dryResult.RunId)
		connect.AssertEqual(t, countReconcileEvents(dryEvents, model.SubscriptionMarketStripe, model.PaymentReconcileActionWouldRepairEntitlement), 1)

		realResult, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, realResult.EntitlementsRepaired, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, countProEntitlementRepairMarkers(ctx, networkId), 1)
	})
}

// TestPaymentReconcileDeletedNetworkMakesNoProviderStatusRequest proves the
// owning iterator excludes orphaned renewal history before any per-account
// provider lookup. The store-wide Stripe invoice listing still runs, but no
// request is made for the deleted account's transaction.
func TestPaymentReconcileDeletedNetworkMakesNoProviderStatusRequest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc()
		orphanNetworkId := server.NewId()
		// Seed retained historical evidence directly. The production renewal
		// writer now rejects a missing network, but the reconciler must continue
		// to exclude orphan rows created before that invariant was enforced.
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO subscription_renewal (
						network_id, subscription_type, start_time, end_time,
						net_revenue_nano_cents, market, transaction_id
					)
					VALUES ($1, $2, $3, $4, $5, $6, $7)
				`,
				orphanNetworkId,
				model.SubscriptionTypeSupporter,
				now.Add(-24*time.Hour),
				now.Add(29*24*time.Hour),
				model.UsdToNanoCents(7.0),
				model.SubscriptionMarketStripe,
				"in_reconcile_deleted_network_1",
			))
		})

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.EntitlementsRepaired, 0)
		connect.AssertEqual(t, stripeEnv.statusRequests.Load(), int64(0))
	})
}

// TestPaymentReconcileStripeEndsRevokedNotCancelAtPeriodEnd pins the stripe
// end direction AND the cancelled ≠ expired rule: a subscription Stripe says
// is already over (canceled) is ended at now, with the period's balance and the
// cycle's grant, while cancel-at-period-end with time remaining -- paid-through
// time -- is never touched and keeps its cycle's data.
func TestPaymentReconcileStripeEndsRevokedNotCancelAtPeriodEnd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)

		now := server.NowUtc().Truncate(time.Second)
		periodStart := now.Add(-24 * time.Hour)
		periodEnd := now.Add(29 * 24 * time.Hour)
		credit := reconcileTestCredit{
			startTime:    periodStart,
			paidEndTime:  periodEnd,
			endTime:      periodEnd.Add(manualPaymentGracePeriod),
			netRevenue:   model.UsdToNanoCents(7.0),
			cycleEndTime: periodEnd,
		}

		// network A: store says the subscription is ALREADY over
		revokedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, revokedNetworkId, "reconcilestripeend1", server.NewId())
		revokedInvoiceId := "in_reconcile_end_1"
		credited, err := stripeCreditInvoicePaid(
			ctx, revokedNetworkId, revokedInvoiceId,
			credit.netRevenue, periodStart, credit.endTime,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, revokedNetworkId), true)
		revoked := readReconcileTestEntitlement(t, ctx, revokedNetworkId)
		revoked.assertCredit(t, "the subscription that is over", credit)
		stripeEnv.fullInvoices[revokedInvoiceId] = stripeTestFullInvoice(
			revokedInvoiceId, "sub_reconcile_end_1", revokedNetworkId,
			periodStart, periodEnd,
			"canceled", false,
		)

		// network B: cancel at period end, time remaining -- paid through
		cancelledNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, cancelledNetworkId, "reconcilestripeend2", server.NewId())
		cancelledInvoiceId := "in_reconcile_end_2"
		credited, err = stripeCreditInvoicePaid(
			ctx, cancelledNetworkId, cancelledInvoiceId,
			credit.netRevenue, periodStart, credit.endTime,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		cancelled := readReconcileTestEntitlement(t, ctx, cancelledNetworkId)
		cancelled.assertCredit(t, "the subscription cancelled at its period's end", credit)
		stripeEnv.fullInvoices[cancelledInvoiceId] = stripeTestFullInvoice(
			cancelledInvoiceId, "sub_reconcile_end_2", cancelledNetworkId,
			periodStart, periodEnd,
			"active", true,
		)

		beforeRun := server.NowUtc()
		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Ended, 1)
		connect.AssertEqual(t, result.Errors, 0)

		// the revoked network's entitlement is over NOW
		assertReconcileTestEnded(t, "the subscription that is over", ctx, revokedNetworkId, revoked, beforeRun)

		// the cancel-at-period-end network keeps its paid-through time
		assertReconcileTestKept(t, "the subscription cancelled at its period's end", ctx, cancelledNetworkId, cancelled)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, cancelledNetworkId)), 1)

		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionEnded), 1)

		// the ended cycle is never granted again, and the kept one only once
		model.Testing_GrantDueProCycles(ctx, server.NowUtc())
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, revokedNetworkId)), 0)
		assertReconcileTestKept(t, "the subscription cancelled at its period's end", ctx, cancelledNetworkId, cancelled)
	})
}

// A failed renewal keeps a verified paid window in past_due, unpaid, and
// payment-failed auto-cancel states, including legacy 24-hour credits. An
// intentional cancel or a mismatched payment ledger ends the grant instead;
// none of these states credits another invoice or transfer balance.
//
// The kept window is Pro through its period's own balance and starts no cycle:
// the paid period's last cycle keeps its grant for the day past the period, and
// from then until the charge recovers the network has the daily free data
// (owner, 2026-11-11: "extend daily data in grace"). An end takes the last
// cycle's grant even in that day.
func TestPaymentReconcileStripePastDueVersusUnpaid(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)
		// the paid month ended twelve hours ago, and its renewal failed
		startTime := now.Add(-30 * 24 * time.Hour)
		periodEnd := now.Add(-12 * time.Hour)
		endTime := periodEnd.Add(manualPaymentGracePeriod)
		credit := reconcileTestCredit{
			startTime:    startTime,
			paidEndTime:  periodEnd,
			endTime:      endTime,
			netRevenue:   model.UsdToNanoCents(7),
			cycleEndTime: periodEnd,
		}

		// A network that paid for the month, as it stands now: the credit, and
		// the cycle the credit granted when the month began.
		paidNetwork := func(name string, invoiceId string, subscriptionStatus string, cancellationReason string) (server.Id, *reconcileTestEntitlement) {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, server.NewId())
			credited, err := stripeCreditInvoicePaid(
				ctx, networkId, invoiceId,
				credit.netRevenue, startTime, endTime,
			)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, credited, true)
			server.Tx(ctx, func(tx server.PgTx) {
				connect.AssertEqual(t, model.Testing_GrantProCycleInTx(tx, ctx, networkId, startTime), true)
			}, server.TxReadCommitted)
			model.UpdateProNetwork(ctx, networkId)
			invoice := stripeTestFullInvoice(
				invoiceId, "sub_"+invoiceId, networkId,
				startTime, periodEnd, subscriptionStatus, false,
			)
			if cancellationReason != "" {
				invoice["subscription"].(map[string]any)["cancellation_details"] = map[string]any{"reason": cancellationReason}
			}
			stripeEnv.fullInvoices[invoiceId] = invoice
			paid := readReconcileTestEntitlement(t, ctx, networkId)
			paid.assertCredit(t, name, credit)
			return networkId, paid
		}

		pastDueNetworkId, pastDue := paidNetwork("pastduegrace", "in_synthetic_past_due_grace", "past_due", "")
		unpaidNetworkId, unpaid := paidNetwork("unpaidgraceend", "in_synthetic_unpaid_grace_end", "unpaid", "")
		failedNetworkId, failed := paidNetwork("failedpaymentgrace", "in_synthetic_failed_payment_grace", "canceled", "payment_failed")

		// The same month as it was credited before the manual-payment grace and
		// the cycles: a window to a day past the period, no paid end, and the
		// activation's own data.
		legacyNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, legacyNetworkId, "legacyunpaidgrace", server.NewId())
		legacyInvoiceId := "in_synthetic_legacy_unpaid_grace"
		legacyEndTime := periodEnd.Add(SubscriptionGracePeriod)
		credited, err := stripeCreditInvoicePaid(
			ctx, legacyNetworkId, legacyInvoiceId,
			credit.netRevenue, startTime, legacyEndTime,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE subscription_renewal SET paid_end_time = NULL WHERE network_id = $1`,
				legacyNetworkId,
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE transfer_balance SET start_balance_byte_count = $2, balance_byte_count = $2 WHERE network_id = $1 AND pro`,
				legacyNetworkId,
				legacyActivationTestByteCount,
			))
		})
		stripeEnv.fullInvoices[legacyInvoiceId] = stripeTestFullInvoice(
			legacyInvoiceId, "sub_synthetic_legacy_unpaid_grace", legacyNetworkId,
			startTime, periodEnd, "unpaid", false,
		)
		legacy := readReconcileTestEntitlement(t, ctx, legacyNetworkId)
		connect.AssertEqual(t, len(legacy.cycles), 0)

		unverifiedInvoiceId := "in_synthetic_unverified_unpaid"
		unverifiedNetworkId, unverified := paidNetwork("unverifiedunpaid", unverifiedInvoiceId, "unpaid", "")
		server.Tx(ctx, func(tx server.PgTx) {
			// A renewal is not proof of payment if its immutable invoice ledger
			// belongs to another network. Unpaid must not preserve that grant.
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE stripe_invoice SET network_id = $2 WHERE invoice_id = $1`,
				unverifiedInvoiceId,
				legacyNetworkId,
			))
		})

		canceledNetworkId, canceled := paidNetwork("requestedcancel", "in_synthetic_requested_cancel", "canceled", "cancellation_requested")

		beforeRun := server.NowUtc()
		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 2)
		connect.AssertEqual(t, result.Credited, 0)
		connect.AssertEqual(t, result.EntitlementsRepaired, 0)
		assertReconcileTestEnded(t, "an unpaid window with another network's payment", ctx, unverifiedNetworkId, unverified, beforeRun)
		assertReconcileTestEnded(t, "a cancel the customer asked for, past the paid period", ctx, canceledNetworkId, canceled, beforeRun)

		// the windows in grace are whole, and the hourly sweep starts no cycle in
		// them: not now, in their last cycle's extra day, and not weeks later
		for _, at := range []time.Time{now, now.Add(20 * 24 * time.Hour)} {
			grantedNetworkIds, endedNetworkIds := model.Testing_GrantDueProCycles(ctx, at)
			connect.AssertEqual(t, len(grantedNetworkIds), 0)
			connect.AssertEqual(t, len(endedNetworkIds), 0)
		}
		for _, kept := range []struct {
			name      string
			networkId server.Id
			before    *reconcileTestEntitlement
			data      model.ByteCount
		}{
			{"past_due", pastDueNetworkId, pastDue, reconcileTestProByteCount},
			{"unpaid", unpaidNetworkId, unpaid, reconcileTestProByteCount},
			{"canceled for payment_failed", failedNetworkId, failed, reconcileTestProByteCount},
			{"unpaid, credited before the manual-payment grace", legacyNetworkId, legacy, legacyActivationTestByteCount},
		} {
			assertReconcileTestKept(t, kept.name, ctx, kept.networkId, kept.before)
			balances := model.GetActiveTransferBalances(ctx, kept.networkId)
			if len(balances) != 1 || balances[0].BalanceByteCount != kept.data {
				t.Fatalf("%s: the network's data is %+v, want the %d it had", kept.name, balances, kept.data)
			}
		}
	})
}

// TestPaymentReconcileAppleCreditsMissedRenewal pins the apple credit
// direction: the store's latest active transaction is unknown to the
// apple_subscription_transaction ledger (a lost DID_RENEW), so the reconciler
// credits it through ProcessAppleNotification's crediting shape -- and a
// racing late notification for the SAME transaction produces exactly one
// credit.
func TestPaymentReconcileAppleCreditsMissedRenewal(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		defer disableAllReconcileStores(t)()
		appleEnv := newAppleReconcileTestEnv(t, []string{"supporter_monthly"})

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconcileapple1", server.NewId())

		now := server.NowUtc()

		// the previous period, credited normally, expired an hour ago (well
		// within the reconcile window)
		oldTransactionId := "1000000000000001"
		appleTestCredit(
			t, ctx, networkId, oldTransactionId, "supporter_monthly",
			now.Add(-31*24*time.Hour), now.Add(-1*time.Hour).Add(-SubscriptionGracePeriod),
		)

		// the store's truth: the subscription renewed; the notification was lost
		newTransactionId := "1000000000000002"
		renewalClaims := appleTestTransactionClaims(
			t,
			networkId, newTransactionId, "supporter_monthly",
			now.Add(-1*time.Hour), now.Add(29*24*time.Hour),
		)
		storeStatuses := &appleSubscriptionStatusesResponse{
			Data: []*appleSubscriptionGroup{
				{
					LastTransactions: []*appleLastTransaction{
						{
							Status:                1,
							OriginalTransactionId: oldTransactionId,
							SignedTransactionInfo: appleTestJws(t, renewalClaims),
						},
					},
				},
			},
		}
		// any transaction id of the subscription resolves the same statuses --
		// after the repair, the network's newest renewal row carries the new id
		appleEnv.statuses[oldTransactionId] = storeStatuses
		appleEnv.statuses[newTransactionId] = storeStatuses

		// race the reconcile against a late delivery of the DID_RENEW
		// notification for the same transaction
		start := make(chan struct{})
		done := make(chan error, 2)
		go func() {
			<-start
			_, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
			done <- err
		}()
		go func() {
			<-start
			_, err := ProcessAppleNotification(
				ctx,
				AppleNotificationDecodedPayload{
					NotificationType: "DID_RENEW",
					NotificationUUID: server.NewId().String(),
					SignedDate:       now.UnixMilli(),
					TransactionInfo:  renewalClaims,
				},
				[]string{"supporter_monthly"},
			)
			done <- err
		}()
		close(start)
		// drain BOTH workers before asserting (see the stripe race test for why
		// asserting mid-drain can hang TestEnv.Run's teardown)
		raceErr1 := <-done
		raceErr2 := <-done
		connect.AssertEqual(t, raceErr1, nil)
		connect.AssertEqual(t, raceErr2, nil)

		// exactly one credit for the renewal transaction
		connect.AssertEqual(t, model.IsAppleTransactionCredited(ctx, newTransactionId), true)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)

		var renewalCount int
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`SELECT COUNT(*) FROM subscription_renewal WHERE network_id = $1 AND transaction_id = $2`,
				networkId,
				newTransactionId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&renewalCount))
				}
			})
		})
		connect.AssertEqual(t, renewalCount, 1)

		// a followup run has nothing left to repair
		result2, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result2.Credited, 0)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 1)
	})
}

// TestPaymentReconcileAppleRepairsMissingProMetadata proves that an
// already-ledgered App Store transaction is not a terminal fast path. An
// entitled, validated transaction whose exact local window lost Pro metadata
// receives one metadata-only marker; a repeat status is a no-op.
func TestPaymentReconcileAppleRepairsMissingProMetadata(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		appleEnv := newAppleReconcileTestEnv(t, []string{"supporter_monthly"})

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconcileapplemetadata", server.NewId())
		now := server.NowUtc().Truncate(time.Millisecond)
		transactionId := "3000000000000001"
		purchaseTime := now.Add(-24 * time.Hour)
		expiresTime := now.Add(29 * 24 * time.Hour)
		appleTestCredit(
			t,
			ctx,
			networkId,
			transactionId,
			"supporter_monthly",
			purchaseTime,
			expiresTime,
		)
		removeProEntitlementMetadata(t, ctx, networkId)

		appleEnv.statuses[transactionId] = &appleSubscriptionStatusesResponse{
			Data: []*appleSubscriptionGroup{
				{
					LastTransactions: []*appleLastTransaction{
						{
							Status:                1,
							OriginalTransactionId: transactionId,
							SignedTransactionInfo: appleTestJws(t, appleTestTransactionClaims(
								t,
								networkId,
								transactionId,
								"supporter_monthly",
								purchaseTime,
								expiresTime,
							)),
						},
					},
				},
			},
		}

		mismatchedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, mismatchedNetworkId, "reconcileapplemetadatamismatch", server.NewId())
		mismatchedTransactionId := "3000000000000002"
		appleTestCredit(
			t,
			ctx,
			mismatchedNetworkId,
			mismatchedTransactionId,
			"supporter_monthly",
			purchaseTime,
			expiresTime,
		)
		removeProEntitlementMetadata(t, ctx, mismatchedNetworkId)
		appleEnv.statuses[mismatchedTransactionId] = &appleSubscriptionStatusesResponse{
			Data: []*appleSubscriptionGroup{
				{
					LastTransactions: []*appleLastTransaction{
						{
							Status:                1,
							OriginalTransactionId: mismatchedTransactionId,
							SignedTransactionInfo: appleTestJws(t, appleTestTransactionClaims(
								t,
								networkId,
								mismatchedTransactionId,
								"supporter_monthly",
								purchaseTime.Add(time.Hour),
								expiresTime,
							)),
						},
					},
				},
			},
		}

		ledgerMismatchedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, ledgerMismatchedNetworkId, "reconcileapplemetadataledger", server.NewId())
		ledgerMismatchedTransactionId := "3000000000000003"
		appleTestCredit(
			t,
			ctx,
			ledgerMismatchedNetworkId,
			ledgerMismatchedTransactionId,
			"supporter_monthly",
			purchaseTime,
			expiresTime,
		)
		removeProEntitlementMetadata(t, ctx, ledgerMismatchedNetworkId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE apple_subscription_transaction SET network_id = $2 WHERE transaction_id = $1`,
				ledgerMismatchedTransactionId,
				networkId,
			))
		})
		appleEnv.statuses[ledgerMismatchedTransactionId] = &appleSubscriptionStatusesResponse{
			Data: []*appleSubscriptionGroup{
				{
					LastTransactions: []*appleLastTransaction{
						{
							Status:                1,
							OriginalTransactionId: ledgerMismatchedTransactionId,
							SignedTransactionInfo: appleTestJws(t, appleTestTransactionClaims(
								t,
								ledgerMismatchedNetworkId,
								ledgerMismatchedTransactionId,
								"supporter_monthly",
								purchaseTime,
								expiresTime,
							)),
						},
					},
				},
			},
		}

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketApple}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		connect.AssertEqual(t, result.EntitlementsRepaired, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, countProEntitlementRepairMarkers(ctx, networkId), 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, mismatchedNetworkId), false)
		connect.AssertEqual(t, countProEntitlementRepairMarkers(ctx, mismatchedNetworkId), 0)
		connect.AssertEqual(t, model.IsProNetwork(ctx, ledgerMismatchedNetworkId), false)
		connect.AssertEqual(t, countProEntitlementRepairMarkers(ctx, ledgerMismatchedNetworkId), 0)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketApple, model.PaymentReconcileActionEntitlementRepaired), 1)

		result2, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketApple}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result2.EntitlementsRepaired, 0)
		connect.AssertEqual(t, countProEntitlementRepairMarkers(ctx, networkId), 1)
	})
}

// TestPaymentReconcileAppleEndsRevoked pins the apple end direction: the
// store says the subscription is revoked (status 5), so the active
// entitlement is ended at now, with the period's balance and the cycle's grant
// -- while a subscriber in billing grace (status 4, still entitled per Apple)
// is untouched.
func TestPaymentReconcileAppleEndsRevoked(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		appleEnv := newAppleReconcileTestEnv(t, []string{"supporter_monthly"})

		now := server.NowUtc().Truncate(time.Millisecond)
		credit := reconcileTestCredit{
			startTime:    now.Add(-24 * time.Hour),
			paidEndTime:  now.Add(29 * 24 * time.Hour),
			endTime:      now.Add(29 * 24 * time.Hour).Add(SubscriptionGracePeriod),
			netRevenue:   model.UsdToNanoCents(4.0),
			cycleEndTime: now.Add(29 * 24 * time.Hour),
		}

		// network A: revoked by the store, still active on our side
		revokedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, revokedNetworkId, "reconcileappleend1", server.NewId())
		revokedTransactionId := "2000000000000001"
		appleTestCredit(
			t, ctx, revokedNetworkId, revokedTransactionId, "supporter_monthly",
			now.Add(-24*time.Hour), now.Add(29*24*time.Hour),
		)
		connect.AssertEqual(t, model.IsProNetwork(ctx, revokedNetworkId), true)
		revoked := readReconcileTestEntitlement(t, ctx, revokedNetworkId)
		revoked.assertCredit(t, "the revoked subscription", credit)
		appleEnv.statuses[revokedTransactionId] = &appleSubscriptionStatusesResponse{
			Data: []*appleSubscriptionGroup{
				{
					LastTransactions: []*appleLastTransaction{
						{
							Status:                5,
							OriginalTransactionId: revokedTransactionId,
							SignedTransactionInfo: appleTestJws(t, appleTestTransactionClaims(
								t,
								revokedNetworkId, revokedTransactionId, "supporter_monthly",
								now.Add(-24*time.Hour), now.Add(29*24*time.Hour),
							)),
						},
					},
				},
			},
		}

		// network B: billing grace period -- Apple still grants entitlement
		graceNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, graceNetworkId, "reconcileappleend2", server.NewId())
		graceTransactionId := "2000000000000002"
		appleTestCredit(
			t, ctx, graceNetworkId, graceTransactionId, "supporter_monthly",
			now.Add(-24*time.Hour), now.Add(29*24*time.Hour),
		)
		grace := readReconcileTestEntitlement(t, ctx, graceNetworkId)
		grace.assertCredit(t, "the subscription in billing grace", credit)
		appleEnv.statuses[graceTransactionId] = &appleSubscriptionStatusesResponse{
			Data: []*appleSubscriptionGroup{
				{
					LastTransactions: []*appleLastTransaction{
						{
							Status:                4,
							OriginalTransactionId: graceTransactionId,
							// the latest transaction is the one already credited
							SignedTransactionInfo: appleTestJws(t, appleTestTransactionClaims(
								t,
								graceNetworkId, graceTransactionId, "supporter_monthly",
								now.Add(-24*time.Hour), now.Add(29*24*time.Hour),
							)),
						},
					},
				},
			},
		}

		beforeRun := server.NowUtc()
		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Ended, 1)
		connect.AssertEqual(t, result.Credited, 0)
		connect.AssertEqual(t, result.Errors, 0)

		assertReconcileTestEnded(t, "the revoked subscription", ctx, revokedNetworkId, revoked, beforeRun)

		assertReconcileTestKept(t, "the subscription in billing grace", ctx, graceNetworkId, grace)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, graceNetworkId)), 1)
	})
}

// TestPaymentReconcileGoogleCreditsMissedRenewal pins the google credit
// direction: the store says ACTIVE with a new expiry while our latest renewal
// row lapsed (a lost RTDN), so the reconciler runs the existing
// PlaySubscriptionRenewal path -- advisory lock, in-tx overlap re-check --
// and a repeat run credits nothing new.
func TestPaymentReconcileGoogleCreditsMissedRenewal(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		defer disableAllReconcileStores(t)()
		playEnv := newPlayWebhookTestEnv(t, map[string]*Sku{
			"supporter_monthly": {
				FeeFraction:    0.3,
				PriceAmountUsd: 5.0,
				Supporter:      true,
			},
		})
		prevHasCredentials := playReconcileHasCredentials
		playReconcileHasCredentials = func() bool { return true }
		t.Cleanup(func() { playReconcileHasCredentials = prevHasCredentials })

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconcileplay1", server.NewId())

		now := server.NowUtc()
		purchaseToken := "play-reconcile-token-1"

		// our side: the last credited period lapsed an hour ago
		err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          now.Add(-31 * 24 * time.Hour),
			EndTime:            now.Add(-1 * time.Hour),
			NetRevenue:         model.UsdToNanoCents(3.5),
			PurchaseToken:      purchaseToken,
			SubscriptionMarket: model.SubscriptionMarketGoogle,
		})
		connect.AssertEqual(t, err, nil)

		// the store's truth: renewed, active until next month
		playEnv.subscriptions[purchaseToken] = playTestSubscription(
			networkId,
			"supporter_monthly",
			now.Add(-31*24*time.Hour),
			now.Add(29*24*time.Hour),
		)

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 1)
		connect.AssertEqual(t, result.Errors, 0)

		balances := model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertEqual(t, balances[0].Pro, true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)

		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketGoogle, model.PaymentReconcileActionCredited), 1)

		// the overlap gate makes a repeat run a no-op
		result2, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result2.Credited, 0)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 1)
	})
}

// TestPaymentReconcileGoogleRepairsMissingProMetadata pins the Play overlap
// fast path. ACTIVE is authoritative only after the shared purchase-link
// resolver maps the obfuscated subscription-payment id to the renewal's
// network and the provider window exactly matches. The existing data grant is
// untouched and one Pro marker restores the entitlement.
func TestPaymentReconcileGoogleRepairsMissingProMetadata(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		playEnv := newPlayWebhookTestEnv(t, map[string]*Sku{
			"supporter_monthly": {
				FeeFraction:    0.3,
				PriceAmountUsd: 5.0,
				Supporter:      true,
			},
		})
		previousHasCredentials := playReconcileHasCredentials
		playReconcileHasCredentials = func() bool { return true }
		t.Cleanup(func() { playReconcileHasCredentials = previousHasCredentials })

		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconcileplaymetadata", userId)
		clientId := server.NewId()
		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
			UserId:    userId,
		})
		paymentIdResult, err := model.SubscriptionCreatePaymentId(
			&model.SubscriptionCreatePaymentIdArgs{},
			userSession,
		)
		connect.AssertEqual(t, err, nil)

		now := server.NowUtc().Truncate(time.Second)
		startTime := now.Add(-24 * time.Hour)
		expiryTime := now.Add(29 * 24 * time.Hour)
		purchaseToken := "play-reconcile-metadata-token-1"
		playEnv.subscriptions[purchaseToken] = playTestSubscription(
			networkId,
			"supporter_monthly",
			startTime,
			expiryTime,
		)
		playEnv.subscriptions[purchaseToken].ExternalAccountIdentifiers.ObfuscatedExternalAccountId =
			paymentIdResult.SubscriptionPaymentId.String()

		renewalResult, err := PlaySubscriptionRenewal(
			&PlaySubscriptionRenewalArgs{
				NetworkId:      networkId,
				PackageName:    playPackageNameFunc(),
				SubscriptionId: "supporter_monthly",
				PurchaseToken:  purchaseToken,
			},
			userSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, renewalResult.Renewed, true)
		removeProEntitlementMetadata(t, ctx, networkId)

		mismatchedNetworkId := server.NewId()
		mismatchedUserId := server.NewId()
		mismatchedClientId := server.NewId()
		model.Testing_CreateNetwork(ctx, mismatchedNetworkId, "reconcileplaymetadatamismatch", mismatchedUserId)
		mismatchedSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: mismatchedNetworkId,
			ClientId:  &mismatchedClientId,
			UserId:    mismatchedUserId,
		})
		mismatchedToken := "play-reconcile-metadata-token-2"
		playEnv.subscriptions[mismatchedToken] = playTestSubscription(
			mismatchedNetworkId,
			"supporter_monthly",
			startTime,
			expiryTime,
		)
		mismatchedRenewalResult, err := PlaySubscriptionRenewal(
			&PlaySubscriptionRenewalArgs{
				NetworkId:      mismatchedNetworkId,
				PackageName:    playPackageNameFunc(),
				SubscriptionId: "supporter_monthly",
				PurchaseToken:  mismatchedToken,
			},
			mismatchedSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, mismatchedRenewalResult.Renewed, true)
		removeProEntitlementMetadata(t, ctx, mismatchedNetworkId)
		// The provider response is still ACTIVE, but its shared link resolver
		// now names the sibling and its start does not match this renewal.
		playEnv.subscriptions[mismatchedToken].ExternalAccountIdentifiers.ObfuscatedExternalAccountId =
			paymentIdResult.SubscriptionPaymentId.String()
		playEnv.subscriptions[mismatchedToken].StartTime = startTime.Add(time.Hour).UTC().Format(time.RFC3339)

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketGoogle}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		connect.AssertEqual(t, result.EntitlementsRepaired, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, countProEntitlementRepairMarkers(ctx, networkId), 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, mismatchedNetworkId), false)
		connect.AssertEqual(t, countProEntitlementRepairMarkers(ctx, mismatchedNetworkId), 0)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketGoogle, model.PaymentReconcileActionEntitlementRepaired), 1)
	})
}

// TestPaymentReconcileGoogleEndsExpiredNotCancelWithTimeRemaining pins the
// google end direction and the cancelled ≠ expired rule: EXPIRED ends the
// active entitlement now; CANCELED with paid-through time remaining is never
// touched.
func TestPaymentReconcileGoogleEndsExpiredNotCancelWithTimeRemaining(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		defer disableAllReconcileStores(t)()
		playEnv := newPlayWebhookTestEnv(t, map[string]*Sku{
			"supporter_monthly": {
				FeeFraction:    0.3,
				PriceAmountUsd: 5.0,
				Supporter:      true,
			},
		})
		prevHasCredentials := playReconcileHasCredentials
		playReconcileHasCredentials = func() bool { return true }
		t.Cleanup(func() { playReconcileHasCredentials = prevHasCredentials })

		now := server.NowUtc()

		seedActive := func(name string, purchaseToken string) server.Id {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, server.NewId())
			playEnv.subscriptions[purchaseToken] = playTestSubscription(
				networkId,
				"supporter_monthly",
				now.Add(-1*24*time.Hour),
				now.Add(29*24*time.Hour),
			)
			webhookSession := session.Testing_CreateClientSession(ctx, nil)
			result, err := PlaySubscriptionRenewal(&PlaySubscriptionRenewalArgs{
				NetworkId:      networkId,
				PackageName:    playPackageNameFunc(),
				SubscriptionId: "supporter_monthly",
				PurchaseToken:  purchaseToken,
			}, webhookSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Renewed, true)
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
			return networkId
		}

		// network A: the store now says EXPIRED
		expiredToken := "play-reconcile-expired-1"
		expiredNetworkId := seedActive("reconcileplayend1", expiredToken)
		playEnv.subscriptions[expiredToken].SubscriptionState = "SUBSCRIPTION_STATE_EXPIRED"

		// network B: cancelled, but the expiry is still a month out
		cancelledToken := "play-reconcile-cancelled-1"
		cancelledNetworkId := seedActive("reconcileplayend2", cancelledToken)
		playEnv.subscriptions[cancelledToken].SubscriptionState = "SUBSCRIPTION_STATE_CANCELED"

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Ended, 1)
		connect.AssertEqual(t, result.Errors, 0)

		connect.AssertEqual(t, model.IsProNetwork(ctx, expiredNetworkId), false)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, expiredNetworkId)), 0)

		connect.AssertEqual(t, model.IsProNetwork(ctx, cancelledNetworkId), true)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, cancelledNetworkId)), 1)

		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketGoogle, model.PaymentReconcileActionEnded), 1)
	})
}

// TestPaymentReconcileSolanaCreditsResolvedUnfulfilled pins the solana credit
// direction: a recorded no_intent payment whose reference NOW resolves to an
// open intent is credited through the intent one-shot -- racing a webhook
// redelivery of the same transaction -- and the unfulfilled record is
// cleared. Exactly one credit either way.
func TestPaymentReconcileSolanaCreditsResolvedUnfulfilled(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		defer disableAllReconcileStores(t)()
		newSolanaReconcileTestEnv(t)

		networkId := server.NewId()
		clientId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconcilesolana1", userId)
		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
			UserId:    userId,
		})
		webhookSession := session.Testing_CreateClientSession(ctx, nil)

		reference := "reconcile-solana-ref-1"
		signature := "sig-reconcile-solana-1"
		amountUsd := 5.0

		// the intent exists (recreated / not yet swept) ...
		err := model.CreateSolanaPaymentIntent(reference, amountUsd, model.SolanaPlanMonthly, userSession)
		connect.AssertEqual(t, err, nil)

		// ... and the payment was recorded unfulfilled when it arrived without one
		err = model.RecordUnfulfilledSolanaPayment(ctx, &model.UnfulfilledSolanaPayment{
			TxSignature:         signature,
			Reason:              model.SolanaUnfulfilledReasonNoIntent,
			TokenAmountUsd:      amountUsd,
			ReferenceCandidates: []string{"SomeOtherAccountAAAAAAAAAAAAAAAAAAAAAAAAAAA", reference},
		})
		connect.AssertEqual(t, err, nil)

		// race the reconcile against a Helius redelivery of the same transaction
		start := make(chan struct{})
		done := make(chan error, 2)
		go func() {
			<-start
			_, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
			done <- err
		}()
		go func() {
			<-start
			_, err := HeliusWebhook(
				[]*SolanaTransaction{solanaTestPayment(reference, signature, amountUsd)},
				webhookSession,
			)
			done <- err
		}()
		close(start)
		// drain BOTH workers before asserting (see the stripe race test for why
		// asserting mid-drain can hang TestEnv.Run's teardown)
		raceErr1 := <-done
		raceErr2 := <-done
		connect.AssertEqual(t, raceErr1, nil)
		connect.AssertEqual(t, raceErr2, nil)

		// exactly one credit between the two paths
		balances := model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertEqual(t, balances[0].Pro, true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, model.IsSolanaPaymentCompleted(ctx, signature), true)

		// the record is resolved whichever path won the race; a followup run
		// (the reconciler may have lost the race before clearing) removes it
		RunPaymentReconciliation(reconcileTestSession(t, ctx))
		_, err = model.GetUnfulfilledSolanaPayment(ctx, signature)
		connect.AssertNotEqual(t, err, nil)
	})
}

// TestPaymentReconcileDryRunMakesNoWrites pins the dry-run contract on the
// stripe reconciler, both directions: the store reads happen for real, every
// write is suppressed -- no credit, no ended entitlement, no watermark
// advance -- and each suppressed repair is a would_credit/would_end audit row
// tagged dry_run. A real run through the SAME entry point then performs
// exactly the repairs the dry run predicted: the credit with its cycle's grant,
// and the end of the period's balance with its cycle's grant.
func TestPaymentReconcileDryRunMakesNoWrites(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)

		now := server.NowUtc().Truncate(time.Second)

		// network A: a paid invoice the webhook never delivered (credit
		// direction)
		missedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, missedNetworkId, "reconciledryrun1", server.NewId())
		missedInvoiceId := "in_reconcile_dryrun_1"
		missedPeriodStart := now.Add(-1 * time.Hour)
		missedPeriodEnd := now.Add(30 * 24 * time.Hour)
		stripeEnv.listInvoices = []map[string]any{
			{"id": missedInvoiceId, "total": 1000},
		}
		stripeEnv.fullInvoices[missedInvoiceId] = stripeTestFullInvoice(
			missedInvoiceId, "sub_reconcile_dryrun_1", missedNetworkId,
			missedPeriodStart, missedPeriodEnd,
			"active", false,
		)

		// network B: credited on our side, the store says already over (end
		// direction)
		revokedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, revokedNetworkId, "reconciledryrun2", server.NewId())
		revokedInvoiceId := "in_reconcile_dryrun_2"
		revokedPeriodStart := now.Add(-24 * time.Hour)
		revokedPeriodEnd := now.Add(29 * 24 * time.Hour)
		credited, err := stripeCreditInvoicePaid(
			ctx, revokedNetworkId, revokedInvoiceId,
			model.UsdToNanoCents(7.0), revokedPeriodStart, revokedPeriodEnd.Add(manualPaymentGracePeriod),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		revoked := readReconcileTestEntitlement(t, ctx, revokedNetworkId)
		revoked.assertCredit(t, "the subscription that is over", reconcileTestCredit{
			startTime:    revokedPeriodStart,
			paidEndTime:  revokedPeriodEnd,
			endTime:      revokedPeriodEnd.Add(manualPaymentGracePeriod),
			netRevenue:   model.UsdToNanoCents(7.0),
			cycleEndTime: revokedPeriodEnd,
		})
		stripeEnv.fullInvoices[revokedInvoiceId] = stripeTestFullInvoice(
			revokedInvoiceId, "sub_reconcile_dryrun_2", revokedNetworkId,
			revokedPeriodStart, revokedPeriodEnd,
			"canceled", false,
		)

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{DryRun: true},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.DryRun, true)
		connect.AssertEqual(t, result.Credited, 1)
		connect.AssertEqual(t, result.Ended, 1)
		connect.AssertEqual(t, result.Errors, 0)

		// no credit landed: no renewal, no balance, no cycle, no pro, no
		// stripe_invoice ledger row
		readReconcileTestEntitlement(t, ctx, missedNetworkId).assertNone(t, "the missed invoice")
		connect.AssertEqual(t, model.IsProNetwork(ctx, missedNetworkId), false)
		_, invoiceCredited := model.GetStripeInvoiceNetworkId(ctx, missedInvoiceId)
		connect.AssertEqual(t, invoiceCredited, false)

		// no entitlement ended: network B keeps its renewal, its period's
		// balance, its cycle's grant and pro state
		assertReconcileTestKept(t, "the subscription that is over", ctx, revokedNetworkId, revoked)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, revokedNetworkId)), 1)

		// the watermark did not advance: the dry run must not eat the
		// incremental window the later real run needs
		_, watermarkSet := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, watermarkSet, false)

		// the suppressed repairs are durable audit rows, tagged dry_run, with
		// the evidence the real repair would carry
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionWouldCredit), 1)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionWouldEnd), 1)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionCredited), 0)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketStripe, model.PaymentReconcileActionEnded), 0)
		for _, event := range events {
			connect.AssertEqual(t, event.DryRun, true)
			switch event.Action {
			case model.PaymentReconcileActionWouldCredit:
				connect.AssertEqual(t, event.Evidence, missedInvoiceId)
				connect.AssertEqual(t, *event.NetworkId, missedNetworkId)
			case model.PaymentReconcileActionWouldEnd:
				connect.AssertEqual(t, *event.NetworkId, revokedNetworkId)
			}
		}

		// per-store tallies for the CLI summary
		storeResult := result.StoreResults[model.SubscriptionMarketStripe]
		connect.AssertNotEqual(t, storeResult, nil)
		connect.AssertEqual(t, storeResult.Credited, 1)
		connect.AssertEqual(t, storeResult.Ended, 1)
		connect.AssertEqual(t, 0 < storeResult.Examined, true)

		// a real run through the same entry point performs exactly what the
		// dry run predicted
		beforeRealRun := server.NowUtc()
		realResult, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, realResult.DryRun, false)
		connect.AssertEqual(t, realResult.Credited, 1)
		connect.AssertEqual(t, realResult.Ended, 1)
		connect.AssertEqual(t, realResult.Errors, 0)

		connect.AssertEqual(t, model.IsProNetwork(ctx, missedNetworkId), true)
		readReconcileTestEntitlement(t, ctx, missedNetworkId).assertCredit(t, "the missed invoice", reconcileTestCredit{
			startTime:    missedPeriodStart,
			paidEndTime:  missedPeriodEnd,
			endTime:      missedPeriodEnd.Add(manualPaymentGracePeriod),
			netRevenue:   model.UsdToNanoCents((1.0 - 0.3) * float64(1000) / 100.0),
			cycleEndTime: missedPeriodEnd,
		})
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, missedNetworkId)), 1)
		assertReconcileTestEnded(t, "the subscription that is over", ctx, revokedNetworkId, revoked, beforeRealRun)
		_, watermarkSet = model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, watermarkSet, true)

		// the real run's events are not tagged dry_run
		for _, event := range model.GetPaymentReconciliationEvents(ctx, realResult.RunId) {
			connect.AssertEqual(t, event.DryRun, false)
		}
	})
}

// TestPaymentReconcileDryRunSolanaLeavesUnfulfilled pins the dry-run contract
// on the solana reconciler: a resolvable unfulfilled payment is reported as
// would_credit but neither credited nor cleared, and the later real run still
// finds and repairs it.
func TestPaymentReconcileDryRunSolanaLeavesUnfulfilled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		newSolanaReconcileTestEnv(t)

		networkId := server.NewId()
		clientId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconciledryrunsolana1", userId)
		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
			UserId:    userId,
		})

		reference := "reconcile-dryrun-solana-ref-1"
		signature := "sig-reconcile-dryrun-solana-1"
		err := model.CreateSolanaPaymentIntent(reference, 5.0, model.SolanaPlanMonthly, userSession)
		connect.AssertEqual(t, err, nil)
		err = model.RecordUnfulfilledSolanaPayment(ctx, &model.UnfulfilledSolanaPayment{
			TxSignature:         signature,
			Reason:              model.SolanaUnfulfilledReasonNoIntent,
			TokenAmountUsd:      5.0,
			ReferenceCandidates: []string{reference},
		})
		connect.AssertEqual(t, err, nil)

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{DryRun: true},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 1)
		connect.AssertEqual(t, result.Errors, 0)

		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketSolana, model.PaymentReconcileActionWouldCredit), 1)

		// nothing was credited and the unfulfilled record is still there for
		// the real run
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		connect.AssertEqual(t, model.IsSolanaPaymentCompleted(ctx, signature), false)
		_, err = model.GetUnfulfilledSolanaPayment(ctx, signature)
		connect.AssertEqual(t, err, nil)

		// the real run repairs what the dry run predicted
		realResult, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, realResult.Credited, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, model.IsSolanaPaymentCompleted(ctx, signature), true)
		_, err = model.GetUnfulfilledSolanaPayment(ctx, signature)
		connect.AssertNotEqual(t, err, nil)
	})
}

// TestPaymentReconcileStoreFilter pins the --store targeting: a filtered run
// touches ONLY the named store -- the others get no events (not even
// skipped_store) and no watermark.
func TestPaymentReconcileStoreFilter(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		newStripeReconcileTestEnv(t)
		newSolanaReconcileTestEnv(t)

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		// no skipped_store rows at all: apple/google were filtered out, not
		// skipped
		connect.AssertEqual(t, len(result.SkippedStores), 0)

		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		for _, event := range events {
			if event.Store != model.SubscriptionMarketStripe && event.Store != model.PaymentReconcileStoreAll {
				t.Errorf("filtered run touched store %s (action %s)", event.Store, event.Action)
			}
		}

		// only the filtered store's watermark advanced
		_, ok := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketStripe)
		connect.AssertEqual(t, ok, true)
		_, ok = model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketSolana)
		connect.AssertEqual(t, ok, false)
	})
}

// TestPaymentReconcileRunLockExcludesConcurrentRuns pins the CLI-vs-task
// mutual exclusion: while another session holds the run-level advisory lock,
// a real run reports busy instead of interleaving -- and a dry run (which
// writes nothing) still works. After release the real run proceeds.
func TestPaymentReconcileRunLockExcludesConcurrentRuns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()

		server.Db(ctx, func(conn server.PgConn) {
			locked := false
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT pg_try_advisory_lock(hashtextextended($1, 0))`,
				paymentReconcileRunLockKey,
			).Scan(&locked))
			connect.AssertEqual(t, locked, true)
			defer conn.Exec(
				ctx,
				`SELECT pg_advisory_unlock(hashtextextended($1, 0))`,
				paymentReconcileRunLockKey,
			)

			// a real run must not interleave with the lock holder
			_, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
			connect.AssertEqual(t, errors.Is(err, ErrPaymentReconcileRunInProgress), true)

			// a dry run writes nothing and runs lock-free
			dryResult, err := RunPaymentReconciliationWithOptions(
				reconcileTestSession(t, ctx),
				&PaymentReconcileRunOptions{DryRun: true},
			)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, dryResult.DryRun, true)
		}, server.OptNoRetry())

		// lock released: the real run proceeds
		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.SkippedStores, model.PaymentReconcileStores)
	})
}

// TestPaymentReconcileSolanaEndsVanishedPayment pins the solana end
// direction: a credited transaction Helius' full-history lookup cannot find
// never landed on-chain -- entitlement without payment -- and is ended, while
// a payment that IS on-chain is untouched.
func TestPaymentReconcileSolanaEndsVanishedPayment(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		defer disableAllReconcileStores(t)()
		solanaEnv := newSolanaReconcileTestEnv(t)

		webhookSession := session.Testing_CreateClientSession(ctx, nil)

		seedCredited := func(name string, reference string, signature string) server.Id {
			networkId := server.NewId()
			clientId := server.NewId()
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, userId)
			userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
				NetworkId: networkId,
				ClientId:  &clientId,
				UserId:    userId,
			})
			err := model.CreateSolanaPaymentIntent(reference, 5.0, model.SolanaPlanMonthly, userSession)
			connect.AssertEqual(t, err, nil)
			result, err := HeliusWebhook(
				[]*SolanaTransaction{solanaTestPayment(reference, signature, 5.0)},
				webhookSession,
			)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Message, "Processed 1 matching payments")
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)

			// push the credit past the finality grace so the reconciler
			// re-verifies it
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
					UPDATE subscription_renewal
					SET start_time = start_time - interval '2 hours'
					WHERE network_id = $1 AND market = $2
					`,
					networkId,
					model.SubscriptionMarketSolana,
				))
			})
			return networkId
		}

		// network A: the credited signature does not exist on-chain
		vanishedNetworkId := seedCredited("reconcilesolanaend1", "reconcile-vanish-ref-1", "sig-reconcile-vanished-1")

		// network B: the credited signature is on-chain and finalized
		healthyNetworkId := seedCredited("reconcilesolanaend2", "reconcile-healthy-ref-1", "sig-reconcile-healthy-1")
		solanaEnv.onChain["sig-reconcile-healthy-1"] = true

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Ended, 1)
		connect.AssertEqual(t, result.Errors, 0)

		connect.AssertEqual(t, model.IsProNetwork(ctx, vanishedNetworkId), false)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, vanishedNetworkId)), 0)

		connect.AssertEqual(t, model.IsProNetwork(ctx, healthyNetworkId), true)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, healthyNetworkId)), 1)

		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketSolana, model.PaymentReconcileActionEnded), 1)
	})
}

// TestPaymentReconcileSolanaRepairsMissingProMetadata proves that only the
// exact completed intent owner plus a successful finalized chain status can
// restore metadata. The already-credited plan's bytes and revenue remain on
// the original balance; reconciliation adds one zero-value Pro marker.
func TestPaymentReconcileSolanaRepairsMissingProMetadata(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		solanaEnv := newSolanaReconcileTestEnv(t)

		networkId := server.NewId()
		userId := server.NewId()
		clientId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reconcilesolanametadata", userId)
		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
			UserId:    userId,
		})
		webhookSession := session.Testing_CreateClientSession(ctx, nil)
		reference := "reconcile-solana-metadata-ref-1"
		signature := "sig-reconcile-solana-metadata-1"
		connect.AssertEqual(
			t,
			model.CreateSolanaPaymentIntent(reference, 5.0, model.SolanaPlanMonthly, userSession),
			nil,
		)
		webhookResult, err := HeliusWebhook(
			[]*SolanaTransaction{solanaTestPayment(reference, signature, 5.0)},
			webhookSession,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhookResult.Message, "Processed 1 matching payments")
		solanaEnv.onChain[signature] = true

		// Cross the existing finality grace while preserving the exact renewal
		// and balance window relationship used by the metadata repair.
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				UPDATE subscription_renewal
				SET start_time = start_time - interval '2 hours'
				WHERE network_id = $1 AND market = $2
				`,
				networkId,
				model.SubscriptionMarketSolana,
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				UPDATE transfer_balance
				SET start_time = start_time - interval '2 hours', pro = false
				WHERE network_id = $1
				`,
				networkId,
			))
		})
		model.UpdateProNetwork(ctx, networkId)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)

		mismatchedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, mismatchedNetworkId, "reconcilesolanametadatamismatch", server.NewId())
		connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          mismatchedNetworkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          server.NowUtc().Add(-2 * time.Hour),
			EndTime:            server.NowUtc().Add(29 * 24 * time.Hour),
			NetRevenue:         model.UsdToNanoCents(5.0),
			SubscriptionMarket: model.SubscriptionMarketSolana,
			TransactionId:      reference,
		}), nil)

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketSolana}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		connect.AssertEqual(t, result.EntitlementsRepaired, 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, countProEntitlementRepairMarkers(ctx, networkId), 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, mismatchedNetworkId), false)
		connect.AssertEqual(t, countProEntitlementRepairMarkers(ctx, mismatchedNetworkId), 0)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketSolana, model.PaymentReconcileActionEntitlementRepaired), 1)
	})
}

// TestSolanaStatusConfirmsPaymentRequiresSuccessfulConfirmation keeps a
// merely present signature status from becoming payment authority. Execution
// errors, pre-confirmation states, and missing states never permit repair.
func TestSolanaStatusConfirmsPaymentRequiresSuccessfulConfirmation(t *testing.T) {
	confirmed := "confirmed"
	finalized := "finalized"
	processed := "processed"
	if !solanaStatusConfirmsPayment(nil, &confirmed) {
		t.Fatal("confirmed successful status was rejected")
	}
	if !solanaStatusConfirmsPayment(nil, &finalized) {
		t.Fatal("finalized successful status was rejected")
	}
	if solanaStatusConfirmsPayment(map[string]any{"synthetic": true}, &finalized) {
		t.Fatal("failed finalized status permitted repair")
	}
	if solanaStatusConfirmsPayment(nil, &processed) {
		t.Fatal("unconfirmed status permitted repair")
	}
	if solanaStatusConfirmsPayment(nil, nil) {
		t.Fatal("missing confirmation status permitted repair")
	}
}
