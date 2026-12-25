//go:build sidecar_pending

package controller

// The fake Stripe's further seats of a Team (team_seat_controller.go): a licensed item's quantity, the preview of a
// change and the charge it makes, prorated to the second as Stripe prorates, under idempotency keys.

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// A further seat a month, in cents: testTeamPrices' $20.
const testTeamSeatCents = 2000

// How the next change of quantity ends.
type fakeStripeSeatPlan string

const (
	fakeStripeSeatPays fakeStripeSeatPlan = ""
	// the card is refused and nothing changes
	fakeStripeSeatDeclines fakeStripeSeatPlan = "declines"
	// it is applied and charged, and the answer is lost
	fakeStripeSeatLosesAnswer fakeStripeSeatPlan = "loses answer"
	// it never arrives
	fakeStripeSeatUnavailable fakeStripeSeatPlan = "unavailable"
	// the person who sent it leaves while Stripe works on it: leave runs, then it is applied, charged and answered
	fakeStripeSeatPersonLeaves fakeStripeSeatPlan = "person leaves"
)

// The fake Stripe's further seats. The environment's stateLock guards it.
type fakeStripeTeamSeats struct {
	env  *teamStripeTestEnv
	plan fakeStripeSeatPlan
	// what fakeStripeSeatPersonLeaves runs
	leave func()
	// each change that was applied, and the cents each one charged
	forms   []url.Values
	charges []int64
	// each key's form and whether its change was applied
	keys map[string]url.Values
	// the previews asked for
	previewCount int
}

// Serves the preview and the change of a subscription's quantity on mux.
func newFakeStripeTeamSeats(env *teamStripeTestEnv, mux *http.ServeMux, writeJson func(w http.ResponseWriter, status int, object any)) *fakeStripeTeamSeats {
	self := &fakeStripeTeamSeats{env: env, keys: map[string]url.Values{}}
	stripeError := func(w http.ResponseWriter, status int, errorType string) {
		writeJson(w, status, map[string]any{"error": map[string]any{"type": errorType, "message": "synthetic"}})
	}
	mux.HandleFunc("POST /v1/invoices/create_preview", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		self.previewCount += 1
		cents, _, ok := self.change(r.Form.Get("subscription"), r.Form, "subscription_details[%s]")
		if !ok {
			stripeError(w, http.StatusBadRequest, "invalid_request_error")
			return
		}
		writeJson(w, http.StatusOK, map[string]any{"object": "invoice", "currency": "usd", "total": cents, "amount_due": cents})
	})
	mux.HandleFunc("POST /v1/subscriptions/{subscriptionId}", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		env.stateLock.Lock()
		defer env.stateLock.Unlock()
		id, plan := r.PathValue("subscriptionId"), self.plan
		self.plan = fakeStripeSeatPays
		if plan == fakeStripeSeatUnavailable {
			stripeError(w, http.StatusServiceUnavailable, "api_error")
			return
		}
		if plan == fakeStripeSeatPersonLeaves {
			self.leave()
		}
		key := r.Header.Get("Idempotency-Key")
		if form, ok := self.keys[key]; ok {
			if form.Encode() != r.Form.Encode() {
				stripeError(w, http.StatusBadRequest, "idempotency_error")
				return
			}
			writeJson(w, http.StatusOK, env.subscriptions[id])
			return
		}
		cents, items, ok := self.change(id, r.Form, "%s")
		if !ok {
			stripeError(w, http.StatusBadRequest, "invalid_request_error")
			return
		}
		if plan == fakeStripeSeatDeclines && 0 < cents {
			stripeError(w, http.StatusPaymentRequired, "card_error")
			return
		}
		self.keys[key] = r.Form
		self.forms = append(self.forms, r.Form)
		self.charges = append(self.charges, cents)
		env.subscriptions[id]["items"] = items
		if plan == fakeStripeSeatLosesAnswer {
			stripeError(w, http.StatusServiceUnavailable, "api_error")
			return
		}
		writeJson(w, http.StatusOK, env.subscriptions[id])
	})
	return self
}

// What the form's change of the seats' quantity charges now, and the subscription's items after it. name formats a
// field's own name in the form. The caller holds the env's lock.
func (self *fakeStripeTeamSeats) change(subscriptionId string, form url.Values, name string) (cents int64, items map[string]any, ok bool) {
	field := func(inner string, rest string) string { return form.Get(fmt.Sprintf(name, inner) + rest) }
	sub := self.env.subscriptions[subscriptionId]
	if sub == nil {
		return 0, nil, false
	}
	data := slices.Clone(sub["items"].(map[string]any)["data"].([]any))
	base, _ := data[0].(map[string]any)
	quantity, err := strconv.ParseInt(field("items", "[0][quantity]"), 10, 64)
	if err != nil || quantity < 0 {
		return 0, nil, false
	}
	start, end := base["current_period_start"].(int64), base["current_period_end"].(int64)
	previous := int64(0)
	if base["price"].(map[string]any)["id"] == testTeamPriceSeats {
		// a subscription that sells further seats alone
		if len(data) != 1 || field("items", "[0][id]") != base["id"] {
			return 0, nil, false
		}
		previous, data = base["quantity"].(int64), nil
	} else if itemId := field("items", "[0][id]"); itemId != "" {
		if len(data) != 2 || data[1].(map[string]any)["id"] != itemId {
			return 0, nil, false
		}
		previous = data[1].(map[string]any)["quantity"].(int64)
	} else if len(data) != 1 || field("items", "[0][price]") != testTeamPriceSeats {
		return 0, nil, false
	}
	data = append(data[:min(len(data), 1):min(len(data), 1)], testTeamSubscriptionItem("si_seats_"+subscriptionId, testTeamPriceSeats, quantity, start, end))
	if field("proration_behavior", "") == "always_invoice" {
		at, err := strconv.ParseInt(field("proration_date", ""), 10, 64)
		if err != nil || at < start || end <= at {
			return 0, nil, false
		}
		cents = testTeamSeatProration(quantity-previous, start, end, at)
	}
	return cents, map[string]any{"object": "list", "data": data}, true
}

// What count seats cost from at to the end of a period, in cents.
func testTeamSeatProration(count int64, start int64, end int64, at int64) int64 {
	return int64(math.Round(float64(count*testTeamSeatCents) * float64(end-at) / float64(end-start)))
}

// One item of a subscription as Stripe answers it.
func testTeamSubscriptionItem(itemId string, priceId string, quantity int64, start int64, end int64) map[string]any {
	return map[string]any{
		"id": itemId, "object": "subscription_item", "price": map[string]any{"id": priceId, "object": "price"}, "quantity": quantity,
		"current_period_start": start, "current_period_end": end,
	}
}

// Sets the subscription's base item over the period, with quantity further seats, no item where it is 0.
func (self *fakeStripeTeamSeats) setItems(subscriptionId string, start time.Time, end time.Time, quantity int64) {
	data := []any{testTeamSubscriptionItem("si_base_"+subscriptionId, testTeamPriceBase, 1, start.Unix(), end.Unix())}
	if 0 < quantity {
		data = append(data, testTeamSubscriptionItem("si_seats_"+subscriptionId, testTeamPriceSeats, quantity, start.Unix(), end.Unix()))
	}
	self.env.stateLock.Lock()
	defer self.env.stateLock.Unlock()
	self.env.subscriptions[subscriptionId]["items"] = map[string]any{"object": "list", "data": data}
}

// Sets a subscription that sells further seats alone, over the period.
func (self *fakeStripeTeamSeats) setSeatsOnly(subscriptionId string, networkId server.Id, status string, start time.Time, end time.Time, quantity int64) {
	self.env.setSubscription(subscriptionId, networkId, true, status)
	self.env.stateLock.Lock()
	defer self.env.stateLock.Unlock()
	sub := self.env.subscriptions[subscriptionId]
	sub["metadata"].(map[string]any)[stripeMetadataTeamSeatsOnly] = stripeTeamMark
	sub["items"] = map[string]any{"object": "list", "data": []any{
		testTeamSubscriptionItem("si_seats_"+subscriptionId, testTeamPriceSeats, quantity, start.Unix(), end.Unix()),
	}}
}

// What becomes of the next changes of quantity.
func (self *fakeStripeTeamSeats) setPlan(plan fakeStripeSeatPlan) {
	self.env.stateLock.Lock()
	defer self.env.stateLock.Unlock()
	self.plan = plan
}

// The next change of quantity finds its person gone once Stripe has it: leave ends their request.
func (self *fakeStripeTeamSeats) setPersonLeaves(leave func()) {
	self.env.stateLock.Lock()
	defer self.env.stateLock.Unlock()
	self.plan, self.leave = fakeStripeSeatPersonLeaves, leave
}

// The further seats Stripe holds.
func (self *fakeStripeTeamSeats) quantity(subscriptionId string) int64 {
	self.env.stateLock.Lock()
	defer self.env.stateLock.Unlock()
	data := self.env.subscriptions[subscriptionId]["items"].(map[string]any)["data"].([]any)
	if len(data) < 2 {
		return 0
	}
	return data[1].(map[string]any)["quantity"].(int64)
}

// The applied changes' forms and charges so far.
func (self *fakeStripeTeamSeats) applied() ([]url.Values, []int64) {
	self.env.stateLock.Lock()
	defer self.env.stateLock.Unlock()
	return slices.Clone(self.forms), slices.Clone(self.charges)
}

// The invoice Stripe sends of an approved change, count seats from at to the period's end, paid.
func (self *fakeStripeTeamSeats) invoiceAdded(t testing.TB, subscriptionId string, invoiceId string, quantity int64, cents int64, at time.Time, end time.Time) {
	t.Helper()
	line := testTeamInvoiceLine(subscriptionId, testTeamPriceSeats, cents, at, end)
	line["quantity"] = quantity
	self.env.setInvoice(invoiceId, subscriptionId, "paid", "subscription_update", cents, line)
	connect.AssertEqual(t, 0 < cents, true)
}
