package controller

// The other plans that renew when a coin plan is credited (crypto_other_plan.go),
// against the test database, a synthetic Stripe and Google Play, and synthetic
// App Store answers.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// otherPlanStripe is a synthetic Stripe: it answers the reads of a network's
// subscriptions, and records what was turned off.
type otherPlanStripe struct {
	stateLock sync.Mutex
	// subscription id -> the subscription
	subs map[string]map[string]any
	// customer id -> its subscription ids
	customers map[string][]string
	// invoice id -> the subscription id it billed, "" for none
	invoices map[string]string
	// invoice id -> what the invoice says besides its subscription
	invoiceFields map[string]map[string]any
	// every change of a subscription is refused
	refuse bool
	// voiding an invoice is refused
	refuseVoid bool
	// a subscription that ends by itself before the server's cancel arrives,
	// which Stripe then answers with a 404
	goneBeforeCancel string
	// "<subscription id> period end", "<subscription id> renews", "<subscription
	// id> now", "<subscription id> charge at <unix seconds>" and "<invoice id>
	// void", in order
	turnedOff []string
}

func (self *otherPlanStripe) set(invoiceId string, sub map[string]any) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	id := sub["id"].(string)
	self.subs[id] = sub
	self.invoices[invoiceId] = id
	return id
}

// The paid invoice of a period of the subscription, as Stripe answers it.
func (self *otherPlanStripe) bill(invoiceId string, subscriptionId string, billingReason string, total int, start time.Time, end time.Time) *StripeEventInvoiceObject {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.invoices[invoiceId] = subscriptionId
	self.invoiceFields[invoiceId] = map[string]any{
		"status":         "paid",
		"total":          total,
		"amount_paid":    total,
		"billing_reason": billingReason,
		"customer":       map[string]any{"id": "cus_synthetic"},
		"lines": map[string]any{"data": []map[string]any{{
			"type":         "subscription",
			"subscription": subscriptionId,
			"period":       map[string]any{"start": start.Unix(), "end": end.Unix()},
		}}},
	}
	return &StripeEventInvoiceObject{Id: invoiceId, BillingReason: billingReason, Total: total}
}

// The renewal invoice of the subscription's next period, whose payment failed, as
// Stripe answers it, and the failure on record.
func (self *otherPlanStripe) failRenewal(ctx context.Context, networkId server.Id, subscriptionId string, start time.Time, end time.Time) *StripeEventInvoiceObject {
	invoice := self.bill("in_failed_"+server.NewId().String(), subscriptionId, stripeBillingReasonSubscriptionCycle, 500, start, end)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.invoiceFields[invoice.Id]["status"] = "open"
	self.invoiceFields[invoice.Id]["amount_paid"] = 0
	self.subs[subscriptionId]["status"] = "past_due"
	self.subs[subscriptionId]["items"].(map[string]any)["data"].([]map[string]any)[0]["current_period_end"] = end.Unix()
	server.Tx(ctx, func(tx server.PgTx) {
		model.RecordStripeInvoicePaymentFailureInTx(ctx, tx, &model.StripeInvoicePaymentFailure{
			InvoiceId:      invoice.Id,
			NetworkId:      networkId,
			CustomerId:     "cus_synthetic",
			SubscriptionId: subscriptionId,
			AttemptCount:   1,
		}, stripeDunningNow())
	})
	return invoice
}

// The failed renewal is paid after all, and Stripe reports it.
func (self *otherPlanStripe) payFailedRenewal(t testing.TB, clientSession *session.ClientSession, subscriptionId string, invoice *StripeEventInvoiceObject) {
	t.Helper()
	self.stateLock.Lock()
	self.invoiceFields[invoice.Id]["status"] = "paid"
	self.invoiceFields[invoice.Id]["amount_paid"] = invoice.Total
	if self.subs[subscriptionId]["status"] == "past_due" {
		self.subs[subscriptionId]["status"] = "active"
	}
	self.stateLock.Unlock()
	stripeResolveInvoicePaymentFailure(clientSession.Ctx, invoice.Id, model.StripeInvoicePaymentFailureResolvePaid, stripeDunningNow())
	_, err := stripeHandleInvoicePaid(invoice, clientSession)
	connect.AssertEqual(t, err, nil)
}

func (self *otherPlanStripe) invoiceStatus(invoiceId string) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	status, _ := self.invoiceFields[invoiceId]["status"].(string)
	return status
}

func (self *otherPlanStripe) setRefuseVoid(refuse bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refuseVoid = refuse
}

func (self *otherPlanStripe) sub(id string) (sub *stripeCustomerSubscription) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	subJson, err := json.Marshal(self.subs[id])
	server.Raise(err)
	server.Raise(json.Unmarshal(subJson, &sub))
	return
}

func (self *otherPlanStripe) setRefuse(refuse bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refuse = refuse
}

func (self *otherPlanStripe) setField(id string, name string, value any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.subs[id][name] = value
}

func (self *otherPlanStripe) changes() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.turnedOff)
}

func installOtherPlanStripe(t testing.TB) *otherPlanStripe {
	fake := &otherPlanStripe{
		subs:          map[string]map[string]any{},
		customers:     map[string][]string{},
		invoices:      map[string]string{},
		invoiceFields: map[string]map[string]any{},
	}
	answer := func(w http.ResponseWriter, status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(body)
	}
	change := func(w http.ResponseWriter, id string, what string, apply func(sub map[string]any)) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		sub, ok := fake.subs[id]
		if ok && fake.goneBeforeCancel == id {
			sub["status"] = "canceled"
			answer(w, http.StatusNotFound, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing"}})
			return
		}
		if !ok || fake.refuse {
			answer(w, http.StatusInternalServerError, map[string]any{})
			return
		}
		fake.turnedOff = append(fake.turnedOff, id+" "+what)
		apply(sub)
		answer(w, http.StatusOK, sub)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/subscriptions", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		subs := []map[string]any{}
		for _, id := range fake.customers[r.URL.Query().Get("customer")] {
			subs = append(subs, fake.subs[id])
		}
		answer(w, http.StatusOK, map[string]any{"object": "list", "data": subs, "has_more": false})
	})
	mux.HandleFunc("GET /v1/invoices", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		subscriptionId := r.URL.Query().Get("subscription")
		invoices := []map[string]any{}
		for id, of := range fake.invoices {
			if of == subscriptionId {
				invoice := maps.Clone(fake.invoiceFields[id])
				if invoice == nil {
					invoice = map[string]any{"status": "paid"}
				}
				invoice["id"], invoice["subscription"] = id, subscriptionId
				invoices = append(invoices, invoice)
			}
		}
		answer(w, http.StatusOK, map[string]any{"object": "list", "data": invoices, "has_more": false})
	})
	mux.HandleFunc("POST /v1/invoices/{id}/void", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		invoice := fake.invoiceFields[r.PathValue("id")]
		if fake.refuseVoid || invoice["status"] != "open" && invoice["status"] != "uncollectible" {
			answer(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "the invoice can't be voided"}})
			return
		}
		invoice["status"] = "void"
		fake.turnedOff = append(fake.turnedOff, r.PathValue("id")+" void")
		answer(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "object": "invoice", "status": "void"})
	})
	mux.HandleFunc("GET /v1/invoices/{id}", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		id, ok := fake.invoices[r.PathValue("id")]
		if !ok {
			answer(w, http.StatusNotFound, map[string]any{})
			return
		}
		invoice := map[string]any{"id": r.PathValue("id"), "object": "invoice", "customer": "cus_synthetic", "subscription": fake.subs[id]}
		maps.Copy(invoice, fake.invoiceFields[r.PathValue("id")])
		if customerId, ok := invoice["customer"].(string); ok && slices.Contains(r.URL.Query()["expand[]"], "customer") {
			invoice["customer"] = map[string]any{"id": customerId, "object": "customer"}
		}
		answer(w, http.StatusOK, invoice)
	})
	mux.HandleFunc("GET /v1/subscriptions/{id}", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		sub, ok := fake.subs[r.PathValue("id")]
		if !ok {
			answer(w, http.StatusNotFound, map[string]any{})
			return
		}
		answer(w, http.StatusOK, sub)
	})
	mux.HandleFunc("POST /v1/subscriptions/{id}", func(w http.ResponseWriter, r *http.Request) {
		err := r.ParseForm()
		if chargeAt, parseErr := strconv.ParseInt(r.PostForm.Get("trial_end"), 10, 64); err == nil && parseErr == nil {
			// as Stripe: the period runs to that date, and nothing is charged now
			if r.PostForm.Get("proration_behavior") != "none" || chargeAt <= time.Now().Unix() {
				t.Errorf("the next charge of subscription %s moves with %v", r.PathValue("id"), r.PostForm)
			}
			change(w, r.PathValue("id"), fmt.Sprintf("charge at %d", chargeAt), func(sub map[string]any) {
				sub["status"] = "trialing"
				sub["trial_end"] = chargeAt
				sub["cancel_at_period_end"] = r.PostForm.Get("cancel_at_period_end") == "true"
				sub["items"].(map[string]any)["data"].([]map[string]any)[0]["current_period_end"] = chargeAt
				for name, values := range r.PostForm {
					if key, ok := strings.CutPrefix(name, "metadata["); ok {
						sub["metadata"].(map[string]any)[strings.TrimSuffix(key, "]")] = values[0]
					}
				}
			})
			return
		}
		if value := r.PostForm.Get("cancel_at_period_end"); err != nil || value != "true" && value != "false" || len(r.PostForm) != 1 {
			t.Errorf("an update of subscription %s sends %v", r.PathValue("id"), r.PostForm)
		} else if value == "false" {
			change(w, r.PathValue("id"), "renews", func(sub map[string]any) { sub["cancel_at_period_end"] = false })
			return
		}
		change(w, r.PathValue("id"), "period end", func(sub map[string]any) { sub["cancel_at_period_end"] = true })
	})
	mux.HandleFunc("DELETE /v1/subscriptions/{id}", func(w http.ResponseWriter, r *http.Request) {
		change(w, r.PathValue("id"), "now", func(sub map[string]any) { sub["status"] = "canceled" })
	})
	testServer := httptest.NewServer(mux)

	previousBaseUrl := stripeApiBaseUrl
	previousTokenFunc := stripeApiTokenFunc
	previousSkusFunc := stripeSkusFunc
	previousToken, previousBackend := stripeApiToken, stripe.GetBackend(stripe.APIBackend)
	stripeApiBaseUrl = testServer.URL
	stripeApiTokenFunc = func() string { return "synthetic-other-plan" }
	stripeApiToken = stripeApiTokenFunc
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               stripe.String(testServer.URL),
		MaxNetworkRetries: stripe.Int64(0),
	}))
	stripeSkusFunc = func() map[string]*Sku {
		return map[string]*Sku{"prod_pro": {Supporter: true}, "prod_data": {}}
	}
	t.Cleanup(func() {
		stripeApiBaseUrl = previousBaseUrl
		stripeApiTokenFunc = previousTokenFunc
		stripeSkusFunc = previousSkusFunc
		stripeApiToken = previousToken
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		testServer.Close()
	})
	return fake
}

// A synthetic Pro subscription of Stripe's shape, with the given fields on top.
func otherPlanTestSub(status string, periodEnd time.Time, fields map[string]any) map[string]any {
	sub := map[string]any{
		"id":                     "sub_" + server.NewId().String(),
		"object":                 "subscription",
		"customer":               "cus_synthetic",
		"status":                 status,
		"cancel_at_period_end":   false,
		"default_payment_method": "pm_synthetic",
		"metadata":               map[string]any{},
		"items": map[string]any{"data": []map[string]any{{
			"current_period_end": periodEnd.Unix(),
			"price":              map[string]any{"id": "price_synthetic", "product": "prod_pro"},
		}}},
	}
	for name, value := range fields {
		sub[name] = value
	}
	return sub
}

// The App Store answers by the renewal's handle; one with none can't be asked.
func otherPlanAppleStates(t testing.TB) map[string]*subscriptionStoreState {
	states := map[string]*subscriptionStoreState{}
	previous := subscriptionStoreLookups
	subscriptionStoreLookups.apple = func(ctx context.Context, handle string) (*subscriptionStoreState, error) {
		if state, ok := states[handle]; ok {
			return state, nil
		}
		return nil, errors.New("synthetic App Store failure")
	}
	t.Cleanup(func() { subscriptionStoreLookups = previous })
	return states
}

func otherRenewalsTestName() string {
	return task.NewTaskTargetWithPost(TurnOffOtherRenewals, TurnOffOtherRenewalsPost).TargetFunctionName()
}

// The arguments of the network's scheduled checks after a coin plan.
func otherRenewalsTestPending(ctx context.Context, networkId server.Id) []*TurnOffOtherRenewalsArgs {
	return otherRenewalsTestArgs[TurnOffOtherRenewalsArgs](ctx, otherRenewalsTestName(), networkId)
}

// The arguments of the network's scheduled checks after a plan that renews.
func besidePlanTestPending(ctx context.Context, networkId server.Id) []*TurnOffRenewalsBesidePlanArgs {
	return otherRenewalsTestArgs[TurnOffRenewalsBesidePlanArgs](ctx, besidePlanTestName(), networkId)
}

func besidePlanTestName() string {
	return task.NewTaskTargetWithPost(TurnOffRenewalsBesidePlan, TurnOffRenewalsBesidePlanPost).TargetFunctionName()
}

func otherRenewalsTestArgs[T any](ctx context.Context, name string, networkId server.Id) (pending []*T) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT args_json FROM pending_task WHERE function_name = $1 AND args_json::jsonb->>'network_id' = $2 ORDER BY run_at`,
			name,
			networkId.String(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var argsJson []byte
				server.Raise(result.Scan(&argsJson))
				args := new(T)
				server.Raise(json.Unmarshal(argsJson, args))
				pending = append(pending, args)
			}
		})
	})
	return
}

// Runs the network's one scheduled check as the task worker does, and its post.
func otherRenewalsTestRun(t testing.TB, ctx context.Context, networkId server.Id) *TurnOffOtherRenewalsResult {
	t.Helper()
	pending := otherRenewalsTestPending(ctx, networkId)
	if len(pending) != 1 {
		t.Fatalf("%d checks are scheduled for the network, want 1", len(pending))
	}
	workerSession := session.Testing_CreateClientSession(ctx, nil)
	result, err := TurnOffOtherRenewals(pending[0], workerSession)
	connect.AssertEqual(t, err, nil)
	server.Tx(ctx, func(tx server.PgTx) {
		otherRenewalsTestDropInTx(tx, ctx, otherRenewalsTestName(), networkId)
		server.Raise(TurnOffOtherRenewalsPost(pending[0], result, workerSession, tx))
	})
	return result
}

// otherRenewalsTestRun after a plan of boughtStore.
func besidePlanTestRun(t testing.TB, ctx context.Context, networkId server.Id, boughtStore string) *TurnOffOtherRenewalsResult {
	t.Helper()
	pending := besidePlanTestPending(ctx, networkId)
	if len(pending) != 1 || pending[0].BoughtStore != boughtStore {
		t.Fatalf("the network's scheduled checks are %+v, want one for %s", pending, boughtStore)
	}
	workerSession := session.Testing_CreateClientSession(ctx, nil)
	result, err := TurnOffRenewalsBesidePlan(pending[0], workerSession)
	connect.AssertEqual(t, err, nil)
	server.Tx(ctx, func(tx server.PgTx) {
		otherRenewalsTestDropInTx(tx, ctx, besidePlanTestName(), networkId)
		server.Raise(TurnOffRenewalsBesidePlanPost(pending[0], result, workerSession, tx))
	})
	return result
}

func otherRenewalsTestDropInTx(tx server.PgTx, ctx context.Context, name string, networkId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`DELETE FROM pending_task WHERE function_name = $1 AND args_json::jsonb->>'network_id' = $2`,
		name,
		networkId.String(),
	))
}

// What the balance says about the other plan after a coin plan.
func otherPlanTestBalance(clientSession *session.ClientSession) *CryptoOtherPlan {
	return otherPlanTestFullBalance(clientSession).CryptoOtherPlan
}

func otherPlanTestFullBalance(clientSession *session.ClientSession) *SubscriptionBalanceResult {
	result, err := SubscriptionBalance(clientSession)
	server.Raise(err)
	decorateCryptoPay(result, clientSession)
	return result
}

// A coin year is credited beside each plan the server can turn off: the credit
// schedules one check, which turns the renewal off, once, the way that store
// needs it, and the balance says so. Before, the other plan went on and charged
// for days the coin year paid for.
func TestCoinCreditTurnsOffTheOtherRenewal(t *testing.T) {
	installSyntheticPro(t)
	play := newPlayCancelFake(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		stripe := installOtherPlanStripe(t)
		otherPlanAppleStates(t)
		yes := true
		now := server.NowUtc().Truncate(time.Second)
		start, paidEnd := now.Add(-10*runningPlanTestDay), now.Add(20*runningPlanTestDay)
		paid := model.UsdToNanoCents(5)

		for i, entry := range []struct {
			name    string
			market  string
			revenue model.NanoCents
			trial   bool
			// makes the store's plan behind the window's handle; returns the change
			// the store must see
			plan      func(networkId server.Id, handle string) string
			manageUrl string
		}{
			{"a card plan", model.SubscriptionMarketStripe, paid, false, func(networkId server.Id, handle string) string {
				return stripe.set(handle, otherPlanTestSub("active", paidEnd, nil)) + " period end"
			}, stripeManageSubscriptionUrl},
			{"a card trial", model.SubscriptionMarketStripe, 0, true, func(networkId server.Id, handle string) string {
				return stripe.set(handle, otherPlanTestSub("trialing", paidEnd, map[string]any{
					"metadata": map[string]any{stripeMetadataNetworkId: networkId.String()},
				})) + " period end"
			}, stripeManageSubscriptionUrl},
			{"a card plan Stripe is retrying", model.SubscriptionMarketStripe, paid, false, func(networkId server.Id, handle string) string {
				return stripe.set(handle, otherPlanTestSub("past_due", paidEnd, nil)) + " now"
			}, stripeManageSubscriptionUrl},
			{"a Google Play plan", model.SubscriptionMarketGoogle, paid, false, func(networkId server.Id, handle string) string {
				sub := playCancelTestSubscription("SUBSCRIPTION_STATE_ACTIVE", &yes)
				sub.LineItems[0].ExpiryTime = paidEnd.Format(time.RFC3339)
				play.subs[handle] = sub
				return handle
			}, playSubscriptionManageUrl("synthetic.package", "supporter")},
			{"a plan paid with Gamma", model.SubscriptionMarketGamma, paid, false, func(networkId server.Id, handle string) string {
				server.Tx(ctx, func(tx server.PgTx) {
					model.RecordGammaAccountPaymentInTx(tx, ctx, networkId, gammaTestColdkey, model.SolanaPlanYearly, model.PriceTierStandard, now)
				})
				return ""
			}, gammaManageUrl},
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "otherplan-"+server.NewId().String())
			handle := runningPlanWindow(t, ctx, networkId, entry.market, start, paidEnd, manualPaymentGracePeriod, entry.revenue)
			change := entry.plan(networkId, handle)
			before := len(stripe.changes()) + len(play.cancelled)
			connect.AssertEqual(t, len(otherRenewalsTestPending(ctx, networkId)), 0)

			plan := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, int64(1200+i))
			credited := cryptoRefundTestCredit(t, ctx, clientSession, plan, "tx-otherplan-"+networkId.String())
			connect.AssertEqual(t, credited.CreditedAt != nil, true)
			pending := otherRenewalsTestPending(ctx, networkId)
			connect.AssertEqual(t, len(pending), 1)
			// nothing is said before the store answered
			connect.AssertEqual(t, otherPlanTestBalance(clientSession), (*CryptoOtherPlan)(nil))

			result := otherRenewalsTestRun(t, ctx, networkId)
			connect.AssertEqual(t, result.Again, time.Duration(0))
			connect.AssertEqual(t, len(otherRenewalsTestPending(ctx, networkId)), 0)
			switch entry.market {
			case model.SubscriptionMarketStripe:
				if changes := stripe.changes(); changes[len(changes)-1] != change {
					t.Fatalf("beside %s Stripe saw %v, want %q last", entry.name, changes, change)
				}
			case model.SubscriptionMarketGoogle:
				connect.AssertEqual(t, play.cancelled[len(play.cancelled)-1], change)
				body, _ := play.cancelBody[len(play.cancelBody)-1]["cancellationContext"].(map[string]any)
				connect.AssertEqual(t, body["cancellationType"], playCancellationTypeUserStopRenewals)
				play.subs[handle].LineItems[0].AutoRenewingPlan.AutoRenewEnabled = false
			case model.SubscriptionMarketGamma:
				connect.AssertEqual(t, gammaAccountRenews(model.GetGammaAccount(ctx, networkId)), false)
			}
			said := otherPlanTestBalance(clientSession)
			if said == nil || said.Store != entry.market || said.Trial != entry.trial || !said.RenewalOff ||
				said.ManageUrl != entry.manageUrl || !said.EndTime.Equal(paidEnd) || !said.CreditTime.Equal(pending[0].CreditTime) {
				t.Fatalf("beside %s the balance says %+v", entry.name, said)
			}

			// a second run of the same check changes nothing
			again, err := TurnOffOtherRenewals(pending[0], session.Testing_CreateClientSession(ctx, nil))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, again.Again, time.Duration(0))
			want := before + 1
			if entry.market == model.SubscriptionMarketGamma {
				want = before
			}
			connect.AssertEqual(t, len(stripe.changes())+len(play.cancelled), want)
			connect.AssertEqual(t, otherPlanTestBalance(clientSession) != nil, true)
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		}
	})
}

// An App Store plan can only be canceled by the customer: the balance asks them
// to, the check runs again, and the notice goes away once the App Store says that
// the plan no longer renews.
func TestCoinCreditAsksToCancelAnAppStorePlan(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		installOtherPlanStripe(t)
		states := otherPlanAppleStates(t)
		yes, no := true, false
		now := server.NowUtc().Truncate(time.Second)
		paidEnd := now.Add(20 * runningPlanTestDay)

		for i, entry := range []struct {
			byNotification bool
			// the App Store tries a failed renewal again: the paid window is over
			retrying bool
		}{{true, false}, {false, false}, {false, true}} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "otherapple-"+server.NewId().String())
			windowEnd := paidEnd
			if entry.retrying {
				windowEnd = now.Add(-2 * runningPlanTestDay)
			}
			handle := runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketApple, now.Add(-40*runningPlanTestDay), windowEnd, 0, model.UsdToNanoCents(5))
			states[handle] = &subscriptionStoreState{Active: true, AutoRenew: &yes, EndTime: &paidEnd}
			if entry.retrying {
				states[handle] = &subscriptionStoreState{AutoRenew: &no, BillingRetry: true, EndTime: &paidEnd}
			}
			plan := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, int64(1300+i))
			cryptoRefundTestCredit(t, ctx, clientSession, plan, "tx-otherapple-"+networkId.String())

			result := otherRenewalsTestRun(t, ctx, networkId)
			connect.AssertEqual(t, result.Again, otherRenewalCheckMin)
			said := otherPlanTestBalance(clientSession)
			if said == nil || said.Store != model.SubscriptionMarketApple || said.RenewalOff || said.ManageUrl != appleManageSubscriptionsUrl || !said.EndTime.Equal(paidEnd) {
				t.Fatalf("beside an App Store plan the balance says %+v", said)
			}
			connect.AssertEqual(t, len(otherRenewalsTestPending(ctx, networkId)), 1)

			// the customer cancels it
			states[handle] = &subscriptionStoreState{Active: true, AutoRenew: &no, CancelAtPeriodEnd: true, EndTime: &paidEnd}
			if entry.byNotification {
				otherPlanRenewalChanged(ctx, networkId, model.SubscriptionMarketApple, "", true)
				connect.AssertEqual(t, otherPlanTestBalance(clientSession) != nil, true)
				otherPlanRenewalChanged(ctx, networkId, model.SubscriptionMarketApple, "", false)
				connect.AssertEqual(t, otherPlanTestBalance(clientSession), (*CryptoOtherPlan)(nil))
			}
			result = otherRenewalsTestRun(t, ctx, networkId)
			connect.AssertEqual(t, result.Again, time.Duration(0))
			connect.AssertEqual(t, len(otherRenewalsTestPending(ctx, networkId)), 0)
			connect.AssertEqual(t, otherPlanTestBalance(clientSession), (*CryptoOtherPlan)(nil))
		}
	})
}

// While an App Store plan keeps the check running, the customer turns a card
// plan on again that did not renew at the payment, and buys a plan with gamma.
// Both came after the payment, so both stay on. Before, the next check turned off
// whatever renewed by then.
func TestLaterCheckLeavesPlansOfTheCustomersOwnAlone(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		stripe := installOtherPlanStripe(t)
		states := otherPlanAppleStates(t)
		yes := true
		now := server.NowUtc().Truncate(time.Second)
		start, paidEnd := now.Add(-10*runningPlanTestDay), now.Add(20*runningPlanTestDay)
		paid := model.UsdToNanoCents(5)

		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "otherlater")
		appleHandle := runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketApple, start, paidEnd, 0, paid)
		states[appleHandle] = &subscriptionStoreState{Active: true, AutoRenew: &yes, EndTime: &paidEnd}
		cardHandle := runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketStripe, start, paidEnd, manualPaymentGracePeriod, paid)
		card := stripe.set(cardHandle, otherPlanTestSub("active", paidEnd, map[string]any{"cancel_at_period_end": true}))

		plan := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, 1390)
		cryptoRefundTestCredit(t, ctx, clientSession, plan, "tx-otherlater")
		connect.AssertEqual(t, otherRenewalsTestRun(t, ctx, networkId).Again, otherRenewalCheckMin)

		stripe.setField(card, "cancel_at_period_end", false)
		runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketGamma, now, paidEnd, manualPaymentGracePeriod, paid)
		server.Tx(ctx, func(tx server.PgTx) {
			model.RecordGammaAccountPaymentInTx(tx, ctx, networkId, gammaTestColdkey, model.SolanaPlanMonthly, model.PriceTierStandard, now)
		})
		connect.AssertEqual(t, otherRenewalsTestRun(t, ctx, networkId).Again, otherRenewalCheckMin)
		connect.AssertEqual(t, len(stripe.changes()), 0)
		connect.AssertEqual(t, gammaAccountRenews(model.GetGammaAccount(ctx, networkId)), true)
		said := otherPlanTestBalance(clientSession)
		if said == nil || said.Store != model.SubscriptionMarketApple || said.RenewalOff {
			t.Fatalf("the balance says %+v, want the App Store plan", said)
		}
	})
}

// An invoice nobody pays turns nothing off and says nothing, open or expired, and
// neither does a paid data pack.
func TestUnpaidCoinInvoiceAndDataPackLeaveTheOtherPlanAlone(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		stripe := installOtherPlanStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		paidEnd := now.Add(5 * runningPlanTestDay)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "otherunpaid")
		handle := runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketStripe, now.Add(-2*runningPlanTestDay), paidEnd, manualPaymentGracePeriod, 0)
		stripe.set(handle, otherPlanTestSub("trialing", paidEnd, nil))

		invoice, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, invoice.Error, (*CryptoPaymentError)(nil))
		connect.AssertEqual(t, len(otherRenewalsTestPending(ctx, networkId)), 0)
		cryptoDbExec(ctx, `UPDATE crypto_payment_intent SET create_time = create_time - interval '3 days', expires_at = expires_at - interval '3 days' WHERE network_id = $1`, networkId)
		_, err = CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: invoice.IntentId, StatusToken: invoice.StatusToken}, clientSession)
		connect.AssertEqual(t, err, nil)

		pack := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, StripeItemData1Tib, 5, 1400)
		cryptoRefundTestCredit(t, ctx, clientSession, pack, "tx-otherunpaid-pack")

		connect.AssertEqual(t, len(otherRenewalsTestPending(ctx, networkId)), 0)
		connect.AssertEqual(t, len(stripe.changes()), 0)
		connect.AssertEqual(t, otherPlanTestBalance(clientSession), (*CryptoOtherPlan)(nil))
	})
}

// Stripe refuses: the credit stands, the check runs again, the customer is asked
// to cancel after ten minutes, an operator hears after an hour, once, and a later
// attempt that works turns the renewal off and says so.
func TestCoinCreditStandsWhenTheOtherRenewalCannotBeTurnedOff(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		stripe := installOtherPlanStripe(t)
		stripe.setRefuse(true)
		now := server.NowUtc().Truncate(time.Second)
		paidEnd := now.Add(20 * runningPlanTestDay)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "otherrefused")
		handle := runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketStripe, now.Add(-10*runningPlanTestDay), paidEnd, manualPaymentGracePeriod, model.UsdToNanoCents(5))
		id := stripe.set(handle, otherPlanTestSub("active", paidEnd, nil))
		plan := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, 1500)
		cryptoRefundTestCredit(t, ctx, clientSession, plan, "tx-otherrefused")

		result := otherRenewalsTestRun(t, ctx, networkId)
		connect.AssertEqual(t, result.Again, otherRenewalCheckMin)
		connect.AssertEqual(t, otherPlanTestBalance(clientSession), (*CryptoOtherPlan)(nil))
		next := otherRenewalsTestPending(ctx, networkId)
		connect.AssertEqual(t, len(next), 1)
		year := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketMonero)
		connect.AssertEqual(t, year.count, 1)
		connect.AssertEqual(t, year.startTime.Equal(paidEnd), true)

		workerSession := session.Testing_CreateClientSession(ctx, nil)
		events := func() int {
			return gammaDbCount(t, ctx, `SELECT COUNT(*) FROM payment_reconciliation_event WHERE network_id = $1 AND action = $2 AND store = $3`,
				networkId, model.PaymentReconcileActionOtherRenewalLeftOn, model.SubscriptionMarketStripe)
		}
		late := *next[0]
		late.CreditTime = now.Add(-20 * time.Minute)
		result, err := TurnOffOtherRenewals(&late, workerSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, otherRenewalCheckMin < result.Again && result.Again < otherRenewalAskAfter, true)
		said := otherPlanTestBalance(clientSession)
		if said == nil || said.RenewalOff || said.ManageUrl != stripeManageSubscriptionUrl {
			t.Fatalf("after ten minutes of refusals the balance says %+v", said)
		}
		connect.AssertEqual(t, events(), 0)

		late.CreditTime = now.Add(-10 * time.Hour)
		for range 2 {
			result, err = TurnOffOtherRenewals(&late, workerSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Again, otherRenewalRetryMax)
			connect.AssertEqual(t, events(), 1)
		}
		connect.AssertEqual(t, len(stripe.changes()), 0)

		stripe.setRefuse(false)
		late.Plans = result.Plans
		result, err = TurnOffOtherRenewals(&late, workerSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Again, time.Duration(0))
		connect.AssertEqual(t, stripe.changes(), []string{id + " period end"})
		said = otherPlanTestBalance(clientSession)
		connect.AssertEqual(t, said != nil && said.RenewalOff, true)

		// the customer turns it on again: the notice goes away, and the same
		// payment never turns it off a second time
		updated := func() {
			object, err := json.Marshal(stripe.subs[id])
			connect.AssertEqual(t, err, nil)
			_, err = StripeWebhook(&StripeWebhookArgs{Id: "evt_synthetic", Type: "customer.subscription.updated", Data: &StripeEventData{Object: object}}, workerSession)
			connect.AssertEqual(t, err, nil)
		}
		stripe.setField(id, "metadata", map[string]any{stripeMetadataNetworkId: networkId.String()})
		updated()
		connect.AssertEqual(t, otherPlanTestBalance(clientSession) != nil, true)
		stripe.setField(id, "cancel_at_period_end", false)
		updated()
		connect.AssertEqual(t, otherPlanTestBalance(clientSession), (*CryptoOtherPlan)(nil))
		late.Plans = result.Plans
		result, err = TurnOffOtherRenewals(&late, workerSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Again, time.Duration(0))
		connect.AssertEqual(t, len(stripe.changes()), 1)
		connect.AssertEqual(t, otherPlanTestBalance(clientSession), (*CryptoOtherPlan)(nil))
	})
}

// A plan that charges nothing again, one of another network and one that is not
// Pro are left alone, and the balance says nothing.
func TestCoinCreditLeavesPlansThatDoNotRenewAlone(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		stripe := installOtherPlanStripe(t)
		otherPlanAppleStates(t)
		now := server.NowUtc().Truncate(time.Second)
		paidEnd := now.Add(20 * runningPlanTestDay)

		for i, entry := range []struct {
			name   string
			market string
			sub    map[string]any
		}{
			{"no plan", "", nil},
			{"a card plan canceled for its period end", model.SubscriptionMarketStripe, otherPlanTestSub("active", paidEnd, map[string]any{"cancel_at_period_end": true})},
			{"a card plan canceled for the date its period ends", model.SubscriptionMarketStripe, otherPlanTestSub("active", paidEnd, map[string]any{"cancel_at": paidEnd.Unix()})},
			{"a card plan that is over", model.SubscriptionMarketStripe, otherPlanTestSub("canceled", paidEnd, nil)},
			{"a card plan made for another network", model.SubscriptionMarketStripe, otherPlanTestSub("active", paidEnd, map[string]any{
				"metadata": map[string]any{stripeMetadataNetworkId: server.NewId().String()},
			})},
			{"a card subscription that is not Pro", model.SubscriptionMarketStripe, otherPlanTestSub("active", paidEnd, map[string]any{
				"items": map[string]any{"data": []map[string]any{{"current_period_end": paidEnd.Unix(), "price": map[string]any{"id": "price_data", "product": "prod_data"}}}},
			})},
			{"a payment sheet left without a card", model.SubscriptionMarketStripe, otherPlanTestSub("trialing", paidEnd, map[string]any{
				"default_payment_method": nil,
				"metadata":               map[string]any{stripeMetadataPaymentSheet: stripePaymentSheetPending},
			})},
			{"a card window Stripe has no invoice for", model.SubscriptionMarketStripe, nil},
			{"a family member's copy of an App Store plan", model.SubscriptionMarketAppleFamily, nil},
			{"a coin year", model.SubscriptionMarketZcash, nil},
			{"a gift year", model.SubscriptionMarketGift, nil},
			{"an agent's x402 month", model.SubscriptionMarketX402, nil},
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "otheralone-"+server.NewId().String())
			if entry.market != "" {
				handle := runningPlanWindow(t, ctx, networkId, entry.market, now.Add(-10*runningPlanTestDay), paidEnd, manualPaymentGracePeriod, model.UsdToNanoCents(5))
				if entry.sub != nil {
					stripe.set(handle, entry.sub)
				}
			}
			plan := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, int64(1600+i))
			cryptoRefundTestCredit(t, ctx, clientSession, plan, "tx-otheralone-"+networkId.String())
			result := otherRenewalsTestRun(t, ctx, networkId)
			if result.Again != 0 || len(result.Plans) != 0 || len(stripe.changes()) != 0 {
				t.Fatalf("beside %s the check answered %+v, and Stripe saw %v", entry.name, result, stripe.changes())
			}
			connect.AssertEqual(t, otherPlanTestBalance(clientSession), (*CryptoOtherPlan)(nil))
		}
	})
}

// The older USDC rail's credit schedules the check too.
func TestUsdcCreditTurnsOffTheOtherRenewal(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		stripe := installOtherPlanStripe(t)
		solanaTestAmountSuffixes(t, 501)
		now := server.NowUtc().Truncate(time.Second)
		paidEnd := now.Add(20 * runningPlanTestDay)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "otherusdc")
		handle := runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketStripe, now.Add(-10*runningPlanTestDay), paidEnd, manualPaymentGracePeriod, model.UsdToNanoCents(5))
		id := stripe.set(handle, otherPlanTestSub("active", paidEnd, nil))

		reference := solanaSyntheticReference("otherusdc")
		quote, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{Reference: reference, Plan: model.SolanaPlanMonthly}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, quote.Error, (*SolanaPaymentIntentError)(nil))
		connect.AssertEqual(t, len(otherRenewalsTestPending(ctx, networkId)), 0)
		webhook, err := HeliusWebhook([]*SolanaTransaction{solanaTestPayment(reference, "sig-otherusdc", quote.AmountUsd)}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")

		otherRenewalsTestRun(t, ctx, networkId)
		connect.AssertEqual(t, stripe.changes(), []string{id + " period end"})
		said := otherPlanTestBalance(clientSession)
		connect.AssertEqual(t, said != nil && said.RenewalOff && said.Store == model.SubscriptionMarketStripe, true)
	})
}
