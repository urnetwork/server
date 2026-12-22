package controller

// What the synthetic Stripe of subscription_stripe_card_check_fake_test.go knows of
// charges, their search, and the paid plan of a yes: the parts the rule of one free
// trial per card asks for (subscription_stripe_trial_rule.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

type stripeTrialRuleFake struct {
	// oldest first
	charges []map[string]any
	// charges younger than this are not found by the search yet; the list has
	// them at once
	searchDelay time.Duration
	// a card's answer to a plan's first payment, by payment method id: "" pays,
	// "confirm" waits for the customer at the bank, any other value declines
	planPayments map[string]string
	// subscription creates by idempotency key: the first answer, replayed
	plans map[string]map[string]any
	// how many creates to come are answered 409: another one runs under the key
	planConflicts int
	// each plan Stripe made (not a replay), as its sorted form
	planForms []string
	// what the cards were charged, in the currency's smallest unit
	charged []int64
	voided  []string
}

// The card of the payment method has this fingerprint at Stripe: one card, however
// often it is entered.
func (self *stripeCardCheckFake) setCardFingerprint(paymentMethodId string, fingerprint string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	card, _ := self.paymentMethods[paymentMethodId]["card"].(map[string]any)
	card["fingerprint"] = fingerprint
}

func (self *stripeCardCheckFake) setSearchDelay(delay time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.trialRule.searchDelay = delay
}

func (self *stripeCardCheckFake) answerPlanPayment(paymentMethodId string, answer string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.trialRule.planPayments == nil {
		self.trialRule.planPayments = map[string]string{}
	}
	self.trialRule.planPayments[paymentMethodId] = answer
}

// The next count creates of a plan are answered as while another request makes it.
func (self *stripeCardCheckFake) conflictPlans(count int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.trialRule.planConflicts = count
}

// The plans made, what the cards were charged, and the invoices voided.
func (self *stripeCardCheckFake) plans() (forms []string, charged []int64, voided []string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.trialRule.planForms), slices.Clone(self.trialRule.charged), slices.Clone(self.trialRule.voided)
}

// An earlier charge of a card, as a trial's card check leaves it.
func (self *stripeCardCheckFake) addTrialCheckCharge(fingerprint string, subscriptionId string, created time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.addCharge(fingerprint, map[string]any{"purpose": "trial_card_check", "subscription_id": subscriptionId}, true, created)
}

// The same, naming the network the trial was of.
func (self *stripeCardCheckFake) addCheckedTrial(fingerprint string, subscriptionId string, networkId server.Id, created time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.addCharge(fingerprint, map[string]any{"purpose": "trial_card_check", "subscription_id": subscriptionId, "network_id": networkId.String()}, true, created)
}

// stateLock must be held.
func (self *stripeCardCheckFake) addCharge(fingerprint string, metadata map[string]any, succeeded bool, created time.Time) {
	status := "failed"
	if succeeded {
		status = "succeeded"
	}
	self.trialRule.charges = append(self.trialRule.charges, map[string]any{
		"id":                     fmt.Sprintf("ch_%d", len(self.trialRule.charges)+1),
		"object":                 "charge",
		"status":                 status,
		"created":                created.Unix(),
		"metadata":               metadata,
		"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"fingerprint": fingerprint}},
	})
}

// The charge of a card's authorization. stateLock must be held.
func (self *stripeCardCheckFake) addAuthorizationCharge(form url.Values, paymentMethodId string, approved bool) {
	card, _ := self.paymentMethods[paymentMethodId]["card"].(map[string]any)
	fingerprint, _ := card["fingerprint"].(string)
	metadata := map[string]any{}
	for key, values := range form {
		if name, ok := strings.CutPrefix(key, "metadata["); ok {
			metadata[strings.TrimSuffix(name, "]")] = values[0]
		}
	}
	self.addCharge(fingerprint, metadata, approved, server.NowUtc())
}

var (
	stripeTrialRuleFakeSearch = regexp.MustCompile(`^(payment_method_details\.card\.fingerprint|metadata\["network_id"\]):"([A-Za-z0-9-]+)" AND metadata\["purpose"\]:"([a-z_]+)" AND status:"([a-z]+)"$`)
	stripeTrialRuleFakeStamp  = regexp.MustCompile(`^metadata\['card_check'\]:'([a-z_]+)' AND status:'canceled' AND created>([0-9]+)$`)
	stripeTrialRuleFakeVoid   = regexp.MustCompile(`^/v1/invoices/([A-Za-z0-9_]+)/void$`)
)

// Answers the request when it is one of the rule's; false leaves it to the rest of
// the fake. stateLock must be held.
func (self *stripeCardCheckFake) serveTrialRule(w http.ResponseWriter, r *http.Request) bool {
	answer := func(object any) bool {
		json.NewEncoder(w).Encode(object)
		return true
	}
	refuse := func(status int, message string) bool {
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": message}})
		return true
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/charges/search":
		match := stripeTrialRuleFakeSearch.FindStringSubmatch(r.Form.Get("query"))
		if match == nil {
			return refuse(http.StatusBadRequest, "unknown query "+r.Form.Get("query"))
		}
		data := []any{}
		foundBefore := server.NowUtc().Add(-self.trialRule.searchDelay).Unix()
		for _, charge := range slices.Backward(self.trialRule.charges) {
			details, _ := charge["payment_method_details"].(map[string]any)
			card, _ := details["card"].(map[string]any)
			metadata, _ := charge["metadata"].(map[string]any)
			created, _ := charge["created"].(int64)
			value := card["fingerprint"]
			if strings.HasPrefix(match[1], "metadata") {
				value = metadata["network_id"]
			}
			if value == match[2] && metadata["purpose"] == match[3] && charge["status"] == match[4] && created <= foundBefore {
				data = append(data, charge)
			}
		}
		return answer(map[string]any{"object": "search_result", "data": data, "has_more": false, "next_page": nil, "url": "/v1/charges/search"})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/charges":
		since, _ := strconv.ParseInt(r.Form.Get("created[gte]"), 10, 64)
		data := []any{}
		for _, charge := range slices.Backward(self.trialRule.charges) {
			if created, _ := charge["created"].(int64); since <= created {
				data = append(data, charge)
			}
		}
		return answer(map[string]any{"object": "list", "data": data, "has_more": false, "url": "/v1/charges"})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/subscriptions/search" && strings.Contains(r.Form.Get("query"), "card_check"):
		match := stripeTrialRuleFakeStamp.FindStringSubmatch(r.Form.Get("query"))
		if match == nil {
			return refuse(http.StatusBadRequest, "unknown query "+r.Form.Get("query"))
		}
		since, _ := strconv.ParseInt(match[2], 10, 64)
		data := []any{}
		for _, id := range slices.Sorted(maps.Keys(self.subscriptions)) {
			sub := self.subscriptions[id]
			metadata, _ := sub["metadata"].(map[string]any)
			created, _ := sub["created"].(int64)
			if metadata["card_check"] == match[1] && sub["status"] == "canceled" && since < created {
				data = append(data, self.subscriptionObject(sub, nil))
			}
		}
		return answer(map[string]any{"object": "search_result", "data": data, "has_more": false, "next_page": nil, "url": "/v1/subscriptions/search"})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/subscriptions":
		if 0 < self.trialRule.planConflicts {
			self.trialRule.planConflicts -= 1
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"type":    "idempotency_error",
				"code":    "idempotency_key_in_use",
				"message": "There is currently another in-progress request using this idempotency key.",
			}})
			return true
		}
		key := r.Header.Get("Idempotency-Key")
		if replay, ok := self.trialRule.plans[key]; ok {
			w.Header().Set("Idempotent-Replayed", "true")
			return answer(replay)
		}
		plan, problem := self.makePlan(r.PostForm)
		if problem != "" {
			return refuse(http.StatusBadRequest, problem)
		}
		if self.trialRule.plans == nil {
			self.trialRule.plans = map[string]map[string]any{}
		}
		self.trialRule.plans[key] = plan
		return answer(plan)

	case r.Method == http.MethodPost && stripeTrialRuleFakeVoid.MatchString(r.URL.Path):
		id := stripeTrialRuleFakeVoid.FindStringSubmatch(r.URL.Path)[1]
		invoice, ok := self.invoices[id]
		if !ok || invoice["status"] != "open" {
			return refuse(http.StatusBadRequest, "only an open invoice can be voided")
		}
		invoice["status"] = "void"
		self.trialRule.voided = append(self.trialRule.voided, id)
		return answer(invoice)
	}
	return false
}

// The item, with its price, that a subscription of the fake has for priceId, nil for
// none. stateLock must be held.
func (self *stripeCardCheckFake) itemOfPrice(priceId string) map[string]any {
	for _, sub := range self.subscriptions {
		items, _ := sub["items"].(map[string]any)
		data, _ := items["data"].([]any)
		for _, value := range data {
			item, _ := value.(map[string]any)
			if price, _ := item["price"].(map[string]any); price["id"] == priceId {
				return item
			}
		}
	}
	return nil
}

// A plan on a saved card, its first payment tried at once (allow_incomplete), or why
// Stripe refuses it. stateLock must be held.
func (self *stripeCardCheckFake) makePlan(form url.Values) (plan map[string]any, problem string) {
	customerId, paymentMethodId := form.Get("customer"), form.Get("default_payment_method")
	if self.paymentMethods[paymentMethodId]["customer"] != customerId {
		return nil, "the payment method is not the customer's"
	}
	if form.Get("payment_behavior") != "allow_incomplete" || form.Get("trial_period_days") != "" || form.Get("trial_end") != "" {
		return nil, "this Stripe makes only a plan that is paid at once"
	}
	item := self.itemOfPrice(form.Get("items[0][price]"))
	if item == nil {
		return nil, "no such price"
	}
	formText := []string{}
	metadata := map[string]any{}
	for key, values := range form {
		formText = append(formText, fmt.Sprintf("%s=%s", key, strings.Join(values, ",")))
		if name, ok := strings.CutPrefix(key, "metadata["); ok {
			metadata[strings.TrimSuffix(name, "]")] = values[0]
		}
	}
	slices.Sort(formText)
	self.trialRule.planForms = append(self.trialRule.planForms, strings.Join(formText, "&"))
	count := len(self.trialRule.planForms)
	planId, invoiceId := fmt.Sprintf("sub_plan%d", count), fmt.Sprintf("in_plan%d", count)

	price, _ := item["price"].(map[string]any)
	amount, _ := price["unit_amount"].(int64)
	if form.Get("discounts[0][coupon]") != "" {
		amount = amount * 3 / 4
	}
	status, invoiceStatus, intentStatus, paid := "active", "paid", "succeeded", amount
	switch self.trialRule.planPayments[paymentMethodId] {
	case "":
		self.trialRule.charged = append(self.trialRule.charged, amount)
	case "confirm":
		status, invoiceStatus, intentStatus, paid = "incomplete", "open", "requires_action", 0
	default:
		status, invoiceStatus, intentStatus, paid = "incomplete", "open", "requires_payment_method", 0
	}
	now := server.NowUtc()
	self.invoices[invoiceId] = map[string]any{
		"id":                 invoiceId,
		"object":             "invoice",
		"status":             invoiceStatus,
		"total":              amount,
		"amount_paid":        paid,
		"currency":           price["currency"],
		"billing_reason":     "subscription_create",
		"customer":           customerId,
		"subscription":       planId,
		"charge":             nil,
		"hosted_invoice_url": "https://invoice.stripe.com/i/" + invoiceId,
		"payments": map[string]any{"object": "list", "has_more": false, "data": []any{map[string]any{
			"id":     "inpay_" + invoiceId,
			"object": "invoice_payment",
			"payment": map[string]any{
				"type":           "payment_intent",
				"payment_intent": map[string]any{"id": "pi_" + invoiceId, "object": "payment_intent", "status": intentStatus},
			},
		}}},
		"lines": map[string]any{"data": []map[string]any{{
			"type":         "subscription",
			"subscription": planId,
			"period":       map[string]any{"start": now.Unix(), "end": now.Add(365 * 24 * time.Hour).Unix()},
		}}},
	}
	self.subscriptions[planId] = map[string]any{
		"id":                     planId,
		"object":                 "subscription",
		"status":                 status,
		"customer":               customerId,
		"metadata":               metadata,
		"default_payment_method": paymentMethodId,
		"default_source":         nil,
		"latest_invoice":         invoiceId,
		"created":                now.Unix(),
		"trial_end":              nil,
		"items":                  map[string]any{"object": "list", "data": []any{item}},
	}
	return self.subscriptionObject(self.subscriptions[planId], nil), ""
}

// The customer confirmed the plan's first payment at the bank.
func (self *stripeCardCheckFake) confirmPlan(planId string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	invoiceId, _ := self.subscriptions[planId]["latest_invoice"].(string)
	invoice := self.invoices[invoiceId]
	amount, _ := invoice["total"].(int64)
	self.subscriptions[planId]["status"] = "active"
	invoice["status"] = "paid"
	invoice["amount_paid"] = amount
	self.trialRule.charged = append(self.trialRule.charged, amount)
}

// ----- the rule's own state, in memory -----

type memoryStripeTrialQuestionNotes struct {
	stateLock       sync.Mutex
	subscriptionIds map[server.Id]string
}

func (self *memoryStripeTrialQuestionNotes) set(ctx context.Context, networkId server.Id, subscriptionId string, ttl time.Duration) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.subscriptionIds[networkId] = subscriptionId
	return nil
}

func (self *memoryStripeTrialQuestionNotes) get(ctx context.Context, networkId server.Id) (string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.subscriptionIds[networkId], nil
}

func (self *memoryStripeTrialQuestionNotes) clear(ctx context.Context, networkId server.Id) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.subscriptionIds, networkId)
	return nil
}

// Installs the turn and the notes as the server has them, in the test environment's
// Redis: after newStripeCardCheckFake, and only inside server.DefaultTestEnv.
func installStripeTrialRuleRedis(t testing.TB) {
	previousTurn, previousNotes := stripeTakeTrialTurnFunc, stripeTrialQuestionNotes
	stripeTakeTrialTurnFunc, stripeTrialQuestionNotes = stripeTakeTrialTurn, &redisStripeTrialQuestionNotes{}
	t.Cleanup(func() {
		stripeTakeTrialTurnFunc, stripeTrialQuestionNotes = previousTurn, previousNotes
	})
}

// Installs the turn and the notes in memory, for the tests without Redis.
func installStripeTrialRuleMemory(t testing.TB) *memoryStripeTrialQuestionNotes {
	turn := make(chan struct{}, 1)
	notes := &memoryStripeTrialQuestionNotes{subscriptionIds: map[server.Id]string{}}
	previousTurn, previousNotes := stripeTakeTrialTurnFunc, stripeTrialQuestionNotes
	stripeTakeTrialTurnFunc = func(ctx context.Context, settings *stripeTrialRuleSettings) (func(), error) {
		select {
		case turn <- struct{}{}:
			return func() { <-turn }, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	stripeTrialQuestionNotes = notes
	t.Cleanup(func() {
		stripeTakeTrialTurnFunc, stripeTrialQuestionNotes = previousTurn, previousNotes
	})
	return notes
}
