//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_pro_test.go -- the card company's part for UR Pro in the server of the journeys (alone_world_money_test.go):
// payment pages and payment sheets for the month, a subscription with its invoices, a refund, the next month and the end,
// each as far as our server asks for it, and the company's signed notices of them. It charges nobody.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/server"

	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	aloneProMonthPrice = "price_alone_pro_month"
	aloneProYearPrice  = "price_alone_pro_year"
	aloneProProduct    = "prod_alone_pro"
	aloneProMonthCents = 500
	// in every id that this part makes
	aloneProMark = "_alonepro"
)

type alonePro struct {
	secret string

	stateLock     sync.Mutex
	idCount       int
	pages         map[string]*aloneProPage
	subscriptions map[string]*aloneProSubscription
	// what each idempotency key was answered
	answers map[string][]byte
	sent    []*aloneProNotice
}

// A payment page, open until it is paid.
type aloneProPage struct {
	id, networkId, uiMode, customerId string
	metadata                          map[string]string
	created                           time.Time
	subscription                      *aloneProSubscription
}

type aloneProSubscription struct {
	id, customerId string
	metadata       map[string]string
	// incomplete until the first payment, then active, canceled at the end
	status   string
	ends     bool
	invoices []*aloneProInvoice
}

type aloneProInvoice struct {
	id, chargeId, reason string
	start, end           time.Time
	paid, refunded       bool
}

type aloneProNotice struct {
	id   string
	body []byte
}

func newAlonePro(secret string) *alonePro {
	return &alonePro{secret: secret, pages: map[string]*aloneProPage{}, subscriptions: map[string]*aloneProSubscription{}, answers: map[string][]byte{}}
}

func (self *alonePro) owns(id string) bool {
	return strings.Contains(id, aloneProMark)
}

// Whether a request to the card company is about Pro.
func (self *alonePro) sells(r *http.Request, form url.Values) bool {
	switch form.Get("line_items[0][price]") + form.Get("items[0][price]") {
	case aloneProMonthPrice, aloneProYearPrice:
		return true
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /v1/ephemeral_keys", "POST /v1/billing_portal/sessions", "GET /v1/subscriptions":
		return true
	case "GET /v1/subscriptions/search":
		return !strings.Contains(form.Get("query"), "compute")
	}
	if self.owns(r.URL.Path) || strings.HasPrefix(r.URL.Path, "/v1/prices/price_alone_pro") {
		return true
	}
	for _, name := range []string{"charge", "subscription", "invoice", "payment_intent"} {
		if self.owns(form.Get(name)) {
			return true
		}
	}
	return false
}

func (self *alonePro) newId(kind string) string {
	self.idCount += 1
	return fmt.Sprintf("%s%s%d", kind, aloneProMark, self.idCount)
}

func (self *alonePro) serve(w http.ResponseWriter, r *http.Request, form url.Values) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	w.Header().Set("Content-Type", "application/json")
	key := r.Header.Get("Idempotency-Key")
	if r.Method != http.MethodPost {
		key = ""
	}
	if answer := self.answers[key]; key != "" && answer != nil {
		w.Header().Set("Idempotent-Replayed", "true")
		w.Write(answer)
		return
	}
	value, err := self.answer(r.Method, strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/"), form)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing", "message": err.Error()}})
		return
	}
	answer, err := json.Marshal(value)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if key != "" {
		self.answers[key] = answer
	}
	w.Write(answer)
}

func aloneList(rows []any) map[string]any {
	return map[string]any{"object": "list", "data": rows, "has_more": false}
}

// The names that a request asks to have in full.
func aloneExpands(form url.Values, name string) bool {
	for key, values := range form {
		if strings.HasPrefix(key, "expand[") && slices.Contains(values, name) {
			return true
		}
	}
	return false
}

func aloneMetadata(form url.Values, prefix string) map[string]string {
	metadata := map[string]string{}
	for key, values := range form {
		if name, found := strings.CutPrefix(key, prefix+"metadata]["); found && prefix != "" {
			metadata[strings.TrimSuffix(name, "]")] = values[0]
		} else if name, found := strings.CutPrefix(key, "metadata["); found && prefix == "" {
			metadata[strings.TrimSuffix(name, "]")] = values[0]
		}
	}
	return metadata
}

// Answers one request, path without /v1/. Called with the lock.
func (self *alonePro) answer(method string, path []string, form url.Values) (any, error) {
	id := ""
	if 1 < len(path) {
		id = path[len(path)-1]
	}
	missing := fmt.Errorf("the journeys' card company has no %s %s for Pro", method, strings.Join(path, "/"))
	switch method + " " + path[0] {
	case "POST ephemeral_keys":
		return map[string]any{"id": self.newId("ephkey"), "object": "ephemeral_key", "secret": "ek_test_alone"}, nil
	case "POST billing_portal":
		return map[string]any{"id": self.newId("bps"), "object": "billing_portal.session", "url": "https://billing.stripe.com/p/session/" + form.Get("customer")}, nil
	case "GET prices":
		if id != aloneProMonthPrice {
			return nil, missing
		}
		return map[string]any{"id": id, "object": "price", "active": true, "currency": "usd", "unit_amount": aloneProMonthCents,
			"product": aloneProProduct, "recurring": map[string]any{"interval": "month", "interval_count": 1}}, nil
	case "GET customers":
		return map[string]any{"id": id, "object": "customer"}, nil
	case "POST checkout":
		return self.openPage(form)
	case "GET checkout":
		if id == "sessions" {
			rows := []any{}
			for _, page := range self.pages {
				if page.subscription != nil && page.subscription.id == form.Get("subscription") {
					rows = append(rows, self.page(page))
				}
			}
			return aloneList(rows), nil
		}
		if len(path) == 4 && path[3] == "line_items" && self.pages[path[2]] != nil {
			return aloneList([]any{map[string]any{"id": "li_" + path[2], "object": "item", "amount_total": aloneProMonthCents, "currency": "usd", "quantity": 1,
				"price": map[string]any{"id": aloneProMonthPrice, "product": aloneProProduct, "unit_amount": aloneProMonthCents}}}), nil
		}
		if page := self.pages[id]; page != nil {
			return self.page(page), nil
		}
	case "POST subscriptions":
		if id == "" {
			return self.openSheet(form)
		}
		if subscription := self.subscriptions[id]; subscription != nil {
			if ends := form.Get("cancel_at_period_end"); ends != "" {
				subscription.ends = ends == "true"
			}
			for name, value := range aloneMetadata(form, "") {
				subscription.metadata[name] = value
			}
			return self.subscription(subscription, form), nil
		}
	case "DELETE subscriptions":
		if subscription := self.subscriptions[id]; subscription != nil {
			self.end(subscription)
			return self.subscription(subscription, form), nil
		}
	case "GET subscriptions":
		if id == "" || id == "search" {
			rows := []any{}
			for _, subscription := range self.subscriptions {
				if id == "" && subscription.customerId == form.Get("customer") || id == "search" && strings.Contains(form.Get("query"), subscription.metadata["network_id"]) {
					rows = append(rows, self.subscription(subscription, form))
				}
			}
			return aloneList(rows), nil
		}
		if subscription := self.subscriptions[id]; subscription != nil {
			return self.subscription(subscription, form), nil
		}
	case "GET invoices":
		if id == "" {
			rows := []any{}
			if subscription := self.subscriptions[form.Get("subscription")]; subscription != nil {
				for _, invoice := range slices.Backward(subscription.invoices) {
					rows = append(rows, self.invoice(subscription, invoice, form))
				}
			}
			return aloneList(rows), nil
		}
		if subscription, invoice := self.invoiceOf(id); invoice != nil {
			return self.invoice(subscription, invoice, form), nil
		}
	case "GET charges":
		if _, invoice := self.invoiceOf(id); invoice != nil {
			return self.charge(invoice), nil
		}
	case "GET refunds":
		rows := []any{}
		if _, invoice := self.invoiceOf(form.Get("charge")); invoice != nil && invoice.refunded {
			rows = append(rows, self.refunded(invoice))
		}
		return aloneList(rows), nil
	}
	return nil, missing
}

func (self *alonePro) newSubscription(customerId string, metadata map[string]string) *aloneProSubscription {
	now := time.Now()
	subscription := &aloneProSubscription{id: self.newId("sub"), customerId: customerId, metadata: metadata, status: "incomplete"}
	subscription.invoices = []*aloneProInvoice{{id: self.newId("in"), chargeId: self.newId("ch"), reason: "subscription_create", start: now, end: now.AddDate(0, 1, 0)}}
	self.subscriptions[subscription.id] = subscription
	return subscription
}

// A page of the company's for the month. The year begins with days for nothing, which no journey takes.
func (self *alonePro) openPage(form url.Values) (any, error) {
	if _, err := server.ParseId(form.Get("client_reference_id")); err != nil || form.Get("mode") != "subscription" || form.Get("line_items[0][price]") != aloneProMonthPrice {
		return nil, errors.New("no page for a month of Pro")
	}
	page := &aloneProPage{id: self.newId("cs"), networkId: form.Get("client_reference_id"), uiMode: form.Get("ui_mode"), customerId: form.Get("customer"),
		metadata: aloneMetadata(form, "subscription_data["), created: time.Now()}
	self.pages[page.id] = page
	return self.page(page), nil
}

func (self *alonePro) openSheet(form url.Values) (any, error) {
	if form.Get("items[0][price]") != aloneProMonthPrice || form.Get("customer") == "" {
		return nil, errors.New("no payment sheet for a month of Pro")
	}
	return self.subscription(self.newSubscription(form.Get("customer"), aloneMetadata(form, "")), form), nil
}

func (self *alonePro) page(page *aloneProPage) map[string]any {
	shown := map[string]any{"id": page.id, "object": "checkout.session", "mode": "subscription", "status": "open", "payment_status": "unpaid", "currency": "usd",
		"amount_total": aloneProMonthCents, "client_reference_id": page.networkId, "metadata": map[string]string{}, "created": page.created.Unix(), "customer": nil,
		"ui_mode": page.uiMode, "url": nil}
	if page.customerId != "" {
		shown["customer"] = page.customerId
	}
	if subscription := page.subscription; subscription != nil {
		shown["status"], shown["payment_status"] = "complete", "paid"
		shown["subscription"], shown["invoice"], shown["customer"] = subscription.id, subscription.invoices[0].id, subscription.customerId
	} else if page.uiMode == "embedded" {
		shown["client_secret"] = page.id + "_secret_alone"
	} else {
		shown["url"] = aloneCheckoutBase + page.id
	}
	return shown
}

func (self *alonePro) subscription(subscription *aloneProSubscription, form url.Values) map[string]any {
	last := subscription.invoices[len(subscription.invoices)-1]
	shown := map[string]any{"id": subscription.id, "object": "subscription", "status": subscription.status, "customer": subscription.customerId,
		"metadata": subscription.metadata, "cancel_at_period_end": subscription.ends, "current_period_start": last.start.Unix(), "current_period_end": last.end.Unix(),
		"created": subscription.invoices[0].start.Unix(), "latest_invoice": last.id, "default_payment_method": nil,
		"items": aloneList([]any{map[string]any{"id": "si_" + subscription.id, "object": "subscription_item", "quantity": 1, "current_period_start": last.start.Unix(),
			"current_period_end": last.end.Unix(), "price": map[string]any{"id": aloneProMonthPrice, "object": "price", "product": aloneProProduct, "unit_amount": aloneProMonthCents,
				"currency": "usd", "recurring": map[string]any{"interval": "month", "interval_count": 1}}}})}
	if subscription.invoices[0].paid {
		shown["default_payment_method"] = "pm_" + subscription.id
		if aloneExpands(form, "default_payment_method") {
			shown["default_payment_method"] = map[string]any{"id": "pm_" + subscription.id, "object": "payment_method", "type": "card",
				"card": map[string]any{"brand": "visa", "last4": "4242", "country": "US"}}
		}
	}
	if aloneExpands(form, "latest_invoice") || aloneExpands(form, "data.latest_invoice") || aloneExpands(form, "latest_invoice.confirmation_secret") {
		invoice := self.invoice(subscription, last, nil)
		if !last.paid {
			invoice["confirmation_secret"] = map[string]any{"type": "payment_intent", "client_secret": "pi_" + subscription.id + "_secret_alone"}
		}
		shown["latest_invoice"] = invoice
	}
	return shown
}

func (self *alonePro) invoice(subscription *aloneProSubscription, invoice *aloneProInvoice, form url.Values) map[string]any {
	shown := map[string]any{"id": invoice.id, "object": "invoice", "status": "open", "currency": "usd", "total": aloneProMonthCents, "amount_paid": 0,
		"billing_reason": invoice.reason, "created": invoice.start.Unix(), "period_start": invoice.start.Unix(), "period_end": invoice.end.Unix(),
		"customer": subscription.customerId, "subscription": subscription.id,
		"lines": aloneList([]any{map[string]any{"id": "il_" + invoice.id, "object": "line_item", "type": "subscription", "subscription": subscription.id, "amount": aloneProMonthCents,
			"currency": "usd", "quantity": 1, "price": map[string]any{"id": aloneProMonthPrice, "product": aloneProProduct, "unit_amount": aloneProMonthCents},
			"period": map[string]int64{"start": invoice.start.Unix(), "end": invoice.end.Unix()}}})}
	if invoice.paid {
		shown["status"], shown["amount_paid"], shown["charge"] = "paid", aloneProMonthCents, invoice.chargeId
	}
	if aloneExpands(form, "customer") {
		shown["customer"] = map[string]any{"id": subscription.customerId, "object": "customer"}
	}
	if aloneExpands(form, "subscription") {
		shown["subscription"] = self.subscription(subscription, nil)
	}
	return shown
}

func (self *alonePro) charge(invoice *aloneProInvoice) map[string]any {
	refunded, refunds := 0, []any{}
	if invoice.refunded {
		refunded, refunds = aloneProMonthCents, []any{self.refunded(invoice)}
	}
	status := "pending"
	if invoice.paid {
		status = "succeeded"
	}
	return map[string]any{"id": invoice.chargeId, "object": "charge", "invoice": invoice.id, "payment_intent": "pi_" + invoice.id, "amount": aloneProMonthCents,
		"amount_refunded": refunded, "captured": invoice.paid, "paid": invoice.paid, "status": status, "refunded": invoice.refunded, "disputed": false,
		"currency": "usd", "refunds": aloneList(refunds)}
}

func (self *alonePro) refunded(invoice *aloneProInvoice) map[string]any {
	return map[string]any{"id": "re_" + invoice.chargeId, "object": "refund", "charge": invoice.chargeId, "payment_intent": "pi_" + invoice.id, "amount": aloneProMonthCents,
		"currency": "usd", "status": "succeeded"}
}

// The invoice with this id, or with the charge that paid it.
func (self *alonePro) invoiceOf(id string) (*aloneProSubscription, *aloneProInvoice) {
	for _, subscription := range self.subscriptions {
		for _, invoice := range subscription.invoices {
			if invoice.id == id || invoice.chargeId == id {
				return subscription, invoice
			}
		}
	}
	return nil, nil
}

// Tells our server of kind, about object.
func (self *alonePro) tell(kind string, object map[string]any) error {
	id := self.newId("evt")
	body, err := json.Marshal(map[string]any{"id": id, "object": "event", "type": kind, "created": time.Now().Unix(), "data": map[string]any{"object": object}})
	if err != nil {
		return err
	}
	self.sent = append(self.sent, &aloneProNotice{id: id, body: body})
	return nil
}

func (self *alonePro) notices(world *World) []*aloneNotice {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	notices := []*aloneNotice{}
	for _, notice := range self.sent {
		notices = append(notices, &aloneNotice{id: notice.id, deliver: func(ctx context.Context) (int, error) {
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, world.apiOrigin()+"/pay/stripe", bytes.NewReader(notice.body))
			if err != nil {
				return 0, err
			}
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Stripe-Signature", computetest.FakeStripeSignature(time.Now(), notice.body, self.secret))
			response, err := world.apiClient().Do(request)
			if err != nil {
				return 0, err
			}
			response.Body.Close()
			return response.StatusCode, nil
		}})
	}
	return notices
}

// The subscription that id names: its own, or the one that its page made.
func (self *alonePro) named(id string) (*aloneProSubscription, error) {
	if page := self.pages[id]; page != nil && page.subscription != nil {
		return page.subscription, nil
	}
	if subscription := self.subscriptions[id]; subscription != nil {
		return subscription, nil
	}
	return nil, fmt.Errorf("nobody paid %s", id)
}

// The person pays on the page or the sheet that id names, with a card that the bank takes or refuses.
func (self *alonePro) pay(id string, declined bool) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	page, subscription := self.pages[id], self.subscriptions[id]
	if page == nil && subscription == nil || page != nil && page.subscription != nil || subscription != nil && subscription.status != "incomplete" {
		return fmt.Errorf("%s isn't open", id)
	}
	if declined {
		return errors.New("the bank refuses the card")
	}
	if page != nil {
		if page.customerId == "" {
			page.customerId = self.newId("cus")
		}
		page.subscription = self.newSubscription(page.customerId, page.metadata)
		subscription = page.subscription
	}
	subscription.status = "active"
	subscription.invoices[0].paid = true
	if page != nil {
		if err := self.tell("checkout.session.completed", self.page(page)); err != nil {
			return err
		}
	}
	return self.tell("invoice.paid", self.invoice(subscription, subscription.invoices[0], nil))
}

// The company gives the last payment back.
func (self *alonePro) refund(id string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	subscription, err := self.named(id)
	if err != nil {
		return err
	}
	last := subscription.invoices[len(subscription.invoices)-1]
	if !last.paid || last.refunded {
		return fmt.Errorf("%s has no payment to give back", id)
	}
	last.refunded = true
	return self.tell("charge.refunded", self.charge(last))
}

// The month is over: the next one is paid, or the subscription ends where the person canceled it.
func (self *alonePro) renew(id string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	subscription, err := self.named(id)
	if err != nil {
		return err
	}
	if subscription.status != "active" {
		return fmt.Errorf("%s is %s", id, subscription.status)
	}
	if subscription.ends {
		self.end(subscription)
		return self.tell("customer.subscription.deleted", self.subscription(subscription, nil))
	}
	last := subscription.invoices[len(subscription.invoices)-1]
	next := &aloneProInvoice{id: self.newId("in"), chargeId: self.newId("ch"), reason: "subscription_cycle", start: last.end, end: last.end.AddDate(0, 1, 0), paid: true}
	subscription.invoices = append(subscription.invoices, next)
	return self.tell("invoice.paid", self.invoice(subscription, next, nil))
}

// The person ends the renewal on the company's own page of their payments.
func (self *alonePro) cancel(id string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	subscription, err := self.named(id)
	if err != nil {
		return err
	}
	subscription.ends = true
	return self.tell("customer.subscription.updated", self.subscription(subscription, nil))
}

func (self *alonePro) end(subscription *aloneProSubscription) {
	subscription.status = "canceled"
}

// Whether the next month will be charged.
func (self *alonePro) renews(id string) (bool, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	subscription, err := self.named(id)
	if err != nil {
		return false, err
	}
	return subscription.status == "active" && !subscription.ends, nil
}

// How often the network paid, and how much of it was given back, in cents.
func (self *alonePro) charged(networkId string) (count int, cents int, refunded int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, subscription := range self.subscriptions {
		if subscription.metadata["network_id"] != networkId {
			continue
		}
		for _, invoice := range subscription.invoices {
			if invoice.paid {
				count, cents = count+1, cents+aloneProMonthCents
			}
			if invoice.refunded {
				refunded += aloneProMonthCents
			}
		}
	}
	return count, cents, refunded
}

func (self *alonePro) pageCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.pages) + len(self.subscriptions)
}
