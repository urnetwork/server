package controller

// A monthly card plan becomes yearly (subscription_stripe_plan_change.go),
// against the test database and a synthetic Stripe that works amounts out, holds a
// change until it is paid and answers a repeated request as Stripe does.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

type planChangeStripe struct {
	*otherPlanStripe
	// what the bank says: paid, declined, confirm or processing
	card string
	// the amounts charged, in order
	charged []int64
	// idempotency key -> its answer, nil while the first request runs
	answers map[string][]byte
	// how many requests for a change came
	changeRequestCount int
	// runs while a change is charged
	bank func()
	// runs when a request comes for a change that is being charged
	busy func()
	// invoice id -> applies its pending update
	pending map[string]func()
	count   int
}

func installPlanChangeStripe(t testing.TB) *planChangeStripe {
	fake := &planChangeStripe{otherPlanStripe: installOtherPlanStripe(t), card: "paid", answers: map[string][]byte{}, pending: map[string]func(){}}
	// the bank takes a moment
	fake.bank = func() { time.Sleep(200 * time.Millisecond) }
	fake.busy = func() {}
	rest, err := url.Parse(stripeApiBaseUrl)
	server.Raise(err)
	answer := func(w http.ResponseWriter, status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if bodyJson, ok := body.([]byte); ok {
			w.Write(bodyJson)
			return
		}
		json.NewEncoder(w).Encode(body)
	}
	refused := func(w http.ResponseWriter, status int, message string) {
		answer(w, status, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": message}})
	}
	mux := http.NewServeMux()
	mux.Handle("/", httputil.NewSingleHostReverseProxy(rest))
	mux.HandleFunc("POST /v1/invoices/create_preview", func(w http.ResponseWriter, r *http.Request) {
		server.Raise(r.ParseForm())
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		sub := fake.subs[r.PostForm.Get("subscription")]
		if sub == nil {
			refused(w, http.StatusBadRequest, "no such subscription")
			return
		}
		preview, err := fake.workOut(sub, r.PostForm, "subscription_details[", "]")
		if err != nil {
			refused(w, http.StatusBadRequest, err.Error())
			return
		}
		answer(w, http.StatusOK, preview)
	})
	mux.HandleFunc("POST /v1/subscriptions/{id}", func(w http.ResponseWriter, r *http.Request) {
		bodyForm := func() url.Values {
			server.Raise(r.ParseForm())
			return r.PostForm
		}
		if r.Header.Get("Idempotency-Key") == "" {
			httputil.NewSingleHostReverseProxy(rest).ServeHTTP(w, r)
			return
		}
		form := bodyForm()
		key := r.Header.Get("Idempotency-Key")
		fake.stateLock.Lock()
		fake.changeRequestCount += 1
		if first, ok := fake.answers[key]; ok {
			fake.stateLock.Unlock()
			if first == nil {
				fake.busy()
				refused(w, http.StatusConflict, "there is another request with this key")
				return
			}
			answer(w, http.StatusOK, first)
			return
		}
		fake.answers[key] = nil
		fake.stateLock.Unlock()
		fake.bank()
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		first, err := fake.change(fake.subs[r.PathValue("id")], form)
		if err != nil {
			delete(fake.answers, key)
			refused(w, http.StatusBadRequest, err.Error())
			return
		}
		fake.answers[key] = first
		answer(w, http.StatusOK, first)
	})
	mux.HandleFunc("POST /v1/invoices/{id}/void", func(w http.ResponseWriter, r *http.Request) {
		httputil.NewSingleHostReverseProxy(rest).ServeHTTP(w, r)
		if fake.invoiceStatus(r.PathValue("id")) == "void" {
			fake.stateLock.Lock()
			defer fake.stateLock.Unlock()
			delete(fake.pending, r.PathValue("id"))
		}
	})
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// stripe-go's calls carry the first, the server's own requests the second
		if got := r.Header.Get("Authorization"); got != "Bearer sk_test_plan_change" && got != "Bearer "+stripeApiTokenFunc() {
			t.Errorf("%s %s carried the key %q", r.Method, r.URL.Path, got)
		}
		mux.ServeHTTP(w, r)
	}))

	previousToken, previousBackend := stripeApiToken, stripe.GetBackend(stripe.APIBackend)
	stripeApiBaseUrl = testServer.URL
	stripeApiToken = func() string { return "sk_test_plan_change" }
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               stripe.String(testServer.URL),
		MaxNetworkRetries: stripe.Int64(0),
	}))
	priceIds := map[string]string{
		model.PriceTierStandard + "/" + model.PlanYearly: "price_standard_yearly",
		"regional/" + model.PlanYearly:                   "price_regional_yearly",
	}
	for key, id := range priceIds {
		stripeTierPriceCache.Store(key, id)
	}
	t.Cleanup(func() {
		stripeApiToken = previousToken
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		for key := range priceIds {
			stripeTierPriceCache.Delete(key)
		}
		testServer.Close()
	})
	return fake
}

var planChangeTestPrices = map[string]int64{"price_standard_yearly": 4000, "price_regional_yearly": 400}

// The invoice of a change, as Stripe works it out: the unused days of the month
// first, then the year. In the shape of both API versions the server reads.
func (self *planChangeStripe) workOut(sub map[string]any, form url.Values, prefix string, suffix string) (map[string]any, error) {
	get := func(name string) string {
		if prefix == "" {
			return form.Get(name)
		}
		first, rest := name, ""
		for i, c := range name {
			if c == '[' {
				first, rest = name[:i], name[i:]
				break
			}
		}
		return form.Get(prefix + first + suffix + rest)
	}
	item := sub["items"].(map[string]any)["data"].([]map[string]any)[0]
	month := item["price"].(map[string]any)
	price := planChangeTestPrices[get("items[0][price]")]
	switch {
	case price == 0 || get("items[0][id]") != item["id"]:
		return nil, fmt.Errorf("the change names item %q and price %q", get("items[0][id]"), get("items[0][price]"))
	case get("proration_behavior") != "always_invoice" || get("cancel_at_period_end") != "false":
		return nil, fmt.Errorf("the change sends %v", form)
	}
	now := time.Now().Unix()
	line := func(kind string, proration bool, amount int64, start int64, end int64) map[string]any {
		return map[string]any{
			"id":           "il_synthetic",
			"object":       "line_item",
			"type":         kind,
			"proration":    proration,
			"amount":       amount,
			"subscription": sub["id"],
			"period":       map[string]any{"start": start, "end": end},
			"parent": map[string]any{
				map[bool]string{true: "invoice_item_details", false: "subscription_item_details"}[proration]: map[string]any{"proration": proration, "subscription": sub["id"]},
			},
		}
	}
	var credit int64
	end := item["current_period_end"].(int64)
	date := now
	if sub["status"] == "trialing" {
		// nothing was charged for these days
		if get("trial_end") != "now" || get("proration_date") != "" {
			return nil, fmt.Errorf("a change in days paid ahead sends %v", form)
		}
	} else {
		var err error
		if date, err = strconv.ParseInt(get("proration_date"), 10, 64); err != nil || get("trial_end") != "" {
			return nil, fmt.Errorf("the change sends %v", form)
		}
		length := end - item["current_period_start"].(int64)
		credit = (month["unit_amount"].(int64)*(end-date) + length/2) / length
	}
	return map[string]any{
		"id":             "in_preview",
		"object":         "invoice",
		"billing_reason": "subscription_update",
		"currency":       "usd",
		"customer":       sub["customer"],
		"total":          price - credit,
		"amount_due":     price - credit,
		"lines": map[string]any{"object": "list", "has_more": false, "data": []map[string]any{
			line("invoiceitem", true, -credit, date, end),
			line("subscription", false, price, now, now+365*24*60*60),
		}},
	}, nil
}

func (self *planChangeStripe) change(sub map[string]any, form url.Values) ([]byte, error) {
	if form.Get("payment_behavior") != "pending_if_incomplete" {
		return nil, fmt.Errorf("the change sends %v", form)
	}
	invoice, err := self.workOut(sub, form, "", "")
	if err != nil {
		return nil, err
	}
	self.count += 1
	id := fmt.Sprintf("in_change_%d_%s", self.count, sub["id"])
	invoice["id"] = id
	invoice["amount_paid"] = 0
	invoice["status"] = "open"
	invoice["hosted_invoice_url"] = stripeHostedInvoiceUrlPrefix + "i/" + id
	paymentStatus := map[string]string{"declined": "requires_payment_method", "confirm": "requires_action", "klarna": "requires_confirmation", "processing": "processing"}[self.card]
	invoice["payments"] = map[string]any{"object": "list", "data": []map[string]any{{
		"id": "inpay_synthetic", "object": "invoice_payment", "status": "open",
		"payment": map[string]any{"type": "payment_intent", "payment_intent": map[string]any{"id": "pi_synthetic", "object": "payment_intent", "status": paymentStatus}},
	}}}
	self.invoices[id] = sub["id"].(string)
	self.invoiceFields[id] = invoice
	apply := func() {
		invoice["status"] = "paid"
		invoice["amount_paid"] = invoice["total"]
		self.charged = append(self.charged, invoice["total"].(int64))
		if form.Get("trial_end") == "now" {
			sub["trial_end"] = time.Now().Unix()
		}
		year := invoice["lines"].(map[string]any)["data"].([]map[string]any)[1]["period"].(map[string]any)
		sub["status"] = "active"
		sub["cancel_at_period_end"] = false
		item := sub["items"].(map[string]any)["data"].([]map[string]any)[0]
		item["current_period_start"], item["current_period_end"] = year["start"], year["end"]
		item["price"] = map[string]any{"id": form.Get("items[0][price]"), "product": "prod_pro", "unit_amount": planChangeTestPrices[form.Get("items[0][price]")], "currency": "usd", "recurring": map[string]any{"interval": "year"}}
		metadata := maps.Clone(sub["metadata"].(map[string]any))
		for _, name := range []string{stripeMetadataPlan, stripeMetadataPlanChange} {
			metadata[name] = form.Get("metadata[" + name + "]")
		}
		sub["metadata"] = metadata
		delete(self.pending, id)
	}
	if self.card == "paid" {
		apply()
	} else {
		// the update waits for its payment, and replaces one that waited
		for other := range self.pending {
			if self.invoices[other] == sub["id"] {
				self.invoiceFields[other]["status"] = "void"
				delete(self.pending, other)
			}
		}
		self.pending[id] = apply
	}
	changed := maps.Clone(sub)
	changed["latest_invoice"] = id
	return json.Marshal(changed)
}

func (self *planChangeStripe) setCard(card string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.card = card
}

func (self *planChangeStripe) charges() []int64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]int64{}, self.charged...)
}

func (self *planChangeStripe) changeRequests() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.changeRequestCount
}

func (self *planChangeStripe) invoiceStatus(id string) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.invoiceFields[id]["status"].(string)
}

// sellMonth is a monthly card plan bought and credited, with its period from
// start to end.
func (self *planChangeStripe) sellMonth(t testing.TB, clientSession *session.ClientSession, start time.Time, end time.Time, metadata map[string]any) (subId string, invoiceId string) {
	t.Helper()
	invoiceId = "in_month_" + server.NewId().String()
	metadata = maps.Clone(metadata)
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata[stripeMetadataNetworkId] = clientSession.ByJwt.NetworkId.String()
	subId = self.set(invoiceId, otherPlanTestSub("active", end, map[string]any{
		"metadata": metadata,
		"items": map[string]any{"data": []map[string]any{{
			"id":                   "si_synthetic",
			"current_period_start": start.Unix(),
			"current_period_end":   end.Unix(),
			"price":                map[string]any{"id": "price_monthly", "product": "prod_pro", "unit_amount": int64(500), "currency": "usd", "recurring": map[string]any{"interval": "month"}},
		}}},
	}))
	_, err := stripeHandleInvoicePaid(self.bill(invoiceId, subId, stripeInvoiceBillingReasonSubscriptionCreate, 500, start, end), clientSession)
	connect.AssertEqual(t, err, nil)
	return
}

func planChangeTestPreview(t testing.TB, clientSession *session.ClientSession) *StripePlanChangePreviewResult {
	t.Helper()
	preview, err := StripePlanChangePreview(&StripePlanChangePreviewArgs{Plan: model.PlanYearly}, clientSession)
	connect.AssertEqual(t, err, nil)
	return preview
}

func planChangeTestConfirm(t testing.TB, clientSession *session.ClientSession, preview *StripePlanChangePreviewResult) *StripePlanChangeResult {
	t.Helper()
	result, err := StripePlanChange(&StripePlanChangeArgs{Plan: model.PlanYearly, ProrationTime: preview.ProrationTime, AmountDue: preview.AmountDue}, clientSession)
	connect.AssertEqual(t, err, nil)
	return result
}

func planChangeTestRefusal(t testing.TB, name string, refusal *StripePlanChangeError, code string, reason string) {
	t.Helper()
	if refusal == nil || refusal.Code != code || refusal.Reason != reason || refusal.Message == "" {
		t.Fatalf("%s: the answer is %+v, want %s %s", name, refusal, code, reason)
	}
}

func planChangeTestUsd(cents int64) SubscriptionPrice {
	return SubscriptionPrice{AmountMicros: cents * 10_000, Currency: "USD"}
}

// The preview shows the year's price less the unused days of the month, in the
// plan's own tier, and changes nothing. Two taps at once and a request sent again
// after a lost answer charge exactly that amount once. The year starts at the
// payment: its price is already less the month's days, so they are not paid for
// beside it. Before, the credit read the invoice's first line, the days taken
// off, and the paid year gave nothing.
func TestMonthlyPlanBecomesYearlyForTheDifferenceOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		fake := installPlanChangeStripe(t)
		for tier, price := range map[string]int64{model.PriceTierStandard: 4000, "regional": 400} {
			now := server.NowUtc().Truncate(time.Second)
			monthEnd := now.Add(20 * runningPlanTestDay)
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "monthyear-"+server.NewId().String())
			subId, monthId := fake.sellMonth(t, clientSession, monthEnd.Add(-30*runningPlanTestDay), monthEnd, map[string]any{stripeMetadataPriceTier: tier})
			// canceled for its end: the customer now buys the year
			fake.setField(subId, "cancel_at_period_end", true)
			before := len(fake.charges())

			preview := planChangeTestPreview(t, clientSession)
			if preview.Error != nil {
				t.Fatalf("the preview answers %+v", preview.Error)
			}
			connect.AssertEqual(t, *preview.AmountDue, planChangeTestUsd(price-333))
			connect.AssertEqual(t, *preview.Price, planChangeTestUsd(price))
			connect.AssertEqual(t, *preview.Credit, planChangeTestUsd(333))
			connect.AssertEqual(t, *preview.RenewPrice, planChangeTestUsd(price))
			connect.AssertEqual(t, preview.CreditEndTime.Equal(monthEnd), true)
			if end := preview.EndTime.Sub(now) - 365*runningPlanTestDay; end < 0 || time.Minute < end {
				t.Fatalf("the preview's year ends at %s", preview.EndTime)
			}
			connect.AssertEqual(t, len(fake.charges()), before)
			connect.AssertEqual(t, fake.sub(subId).cadence(), SubscriptionCadenceMonthly)

			results := make([]*StripePlanChangeResult, 2)
			var taps sync.WaitGroup
			for i := range results {
				taps.Add(1)
				go func() {
					defer taps.Done()
					results[i], _ = StripePlanChange(&StripePlanChangeArgs{Plan: model.PlanYearly, ProrationTime: preview.ProrationTime, AmountDue: preview.AmountDue}, clientSession)
				}()
			}
			taps.Wait()
			results = append(results, planChangeTestConfirm(t, clientSession, preview))
			for _, result := range results {
				if result == nil || result.Error != nil || result.Status != StripePlanChangeStatusChanged {
					t.Fatalf("a confirmed change answers %+v", result)
				}
			}
			connect.AssertEqual(t, fake.charges()[before:], []int64{price - 333})
			sub := fake.sub(subId)
			connect.AssertEqual(t, sub.cadence(), SubscriptionCadenceYearly)
			connect.AssertEqual(t, sub.CancelAtPeriodEnd, false)
			connect.AssertEqual(t, sub.Items.Data[0].Price.Id, "price_"+tier+"_yearly")

			yearId := fmt.Sprintf("in_change_%d_%s", fake.count, subId)
			year := model.GetProTerm(ctx, networkId, model.SubscriptionMarketStripe, yearId)
			if year == nil || year.StartTime.Before(now) || time.Minute < year.StartTime.Sub(now) || !year.PaidEndTime.Equal(*sub.periodEnd()) || year.PaidEndTime.Sub(year.StartTime) != 365*runningPlanTestDay {
				t.Fatalf("the year was credited with %+v", year)
			}
			// invoice.paid comes too, and credits nothing more
			_, err := stripeHandleInvoicePaid(&StripeEventInvoiceObject{Id: yearId, BillingReason: stripeInvoiceBillingReasonSubscriptionUpdate, Total: int(price - 333)}, clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, gammaDbCount(t, ctx, `SELECT COUNT(*) FROM subscription_renewal WHERE network_id = $1`, networkId), 2)
			connect.AssertEqual(t, len(moveChargeTestPending(ctx, networkId)), 0)
			connect.AssertEqual(t, model.GetPaidProCoverEnd(ctx, networkId, now).Equal(year.PaidEndTime), true)
			connect.AssertEqual(t, gammaDbCount(t, ctx, `SELECT COUNT(*) FROM payment_reconciliation_event WHERE network_id = $1`, networkId), 0)
			connect.AssertEqual(t, model.GetProTerm(ctx, networkId, model.SubscriptionMarketStripe, monthId).PaidEndTime.Equal(monthEnd), true)

			planChangeTestRefusal(t, "a yearly plan", planChangeTestPreview(t, clientSession).Error, PurchaseErrorCodeAlreadySubscribed, stripePlanChangeReasonAlreadyYearly)
			other := *preview.ProrationTime
			other = other.Add(time.Second)
			result, err := StripePlanChange(&StripePlanChangeArgs{Plan: model.PlanYearly, ProrationTime: &other, AmountDue: preview.AmountDue}, clientSession)
			connect.AssertEqual(t, err, nil)
			planChangeTestRefusal(t, "another change of a yearly plan", result.Error, PurchaseErrorCodeAlreadySubscribed, stripePlanChangeReasonAlreadyYearly)
			connect.AssertEqual(t, len(fake.charges()), before+1)
		}
	})
}

// A declined card charges nothing, leaves the monthly plan as it is, and leaves no
// invoice a later charge could pay; another try works. A payment the bank wants to
// confirm waits at Stripe's page, the same one for a repeated request, and gives
// the year once it is confirmed. One whose end Stripe has not said is not called
// declined, and neither is one whose invoice could not be voided.
func TestPlanChangeThatIsNotPaidLeavesTheMonth(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		fake := installPlanChangeStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "monthyeardeclined")
		subId, _ := fake.sellMonth(t, clientSession, now.Add(-10*runningPlanTestDay), now.Add(20*runningPlanTestDay), nil)
		stays := func(name string) {
			t.Helper()
			if fake.sub(subId).cadence() != SubscriptionCadenceMonthly || len(fake.charges()) != 0 ||
				gammaDbCount(t, ctx, `SELECT COUNT(*) FROM subscription_renewal WHERE network_id = $1`, networkId) != 1 {
				t.Fatalf("%s changed the monthly plan", name)
			}
		}
		lastInvoice := func() string { return fmt.Sprintf("in_change_%d_%s", fake.count, subId) }

		fake.setCard("declined")
		preview := planChangeTestPreview(t, clientSession)
		for range 2 {
			planChangeTestRefusal(t, "a declined card", planChangeTestConfirm(t, clientSession, preview).Error, PurchaseErrorCodeCardDeclined, "")
			connect.AssertEqual(t, fake.invoiceStatus(lastInvoice()), "void")
			stays("a declined card")
		}
		connect.AssertEqual(t, fake.count, 1)

		fake.setCard("processing")
		time.Sleep(time.Second)
		planChangeTestRefusal(t, "a payment still running", planChangeTestConfirm(t, clientSession, planChangeTestPreview(t, clientSession)).Error, PurchaseErrorCodePaymentUnknown, "")
		connect.AssertEqual(t, fake.invoiceStatus(lastInvoice()), "open")
		stays("a payment still running")

		fake.setCard("declined")
		fake.refuseVoid = true
		time.Sleep(time.Second)
		planChangeTestRefusal(t, "an invoice that stays open", planChangeTestConfirm(t, clientSession, planChangeTestPreview(t, clientSession)).Error, PurchaseErrorCodePaymentUnknown, "")
		stays("an invoice that stays open")
		fake.refuseVoid = false

		fake.setCard("confirm")
		time.Sleep(time.Second)
		preview = planChangeTestPreview(t, clientSession)
		confirmUrl := ""
		for range 2 {
			result := planChangeTestConfirm(t, clientSession, preview)
			if result.Error != nil || result.Status != StripePlanChangeStatusConfirm || result.ConfirmUrl != stripeHostedInvoiceUrlPrefix+"i/"+lastInvoice() || confirmUrl != "" && result.ConfirmUrl != confirmUrl {
				t.Fatalf("a payment the bank wants to confirm answers %+v", result)
			}
			confirmUrl = result.ConfirmUrl
		}
		stays("a payment that waits for the bank")
		fake.stateLock.Lock()
		fake.pending[lastInvoice()]()
		fake.stateLock.Unlock()
		_, err := stripeHandleInvoicePaid(&StripeEventInvoiceObject{Id: lastInvoice(), BillingReason: stripeInvoiceBillingReasonSubscriptionUpdate, Total: 3667}, clientSession)
		connect.AssertEqual(t, err, nil)
		year := model.GetProTerm(ctx, networkId, model.SubscriptionMarketStripe, lastInvoice())
		if year == nil || time.Minute < year.StartTime.Sub(now) {
			t.Fatalf("the confirmed year was credited with %+v", year)
		}
		connect.AssertEqual(t, planChangeTestConfirm(t, clientSession, preview).Status, StripePlanChangeStatusChanged)
		connect.AssertEqual(t, len(fake.charges()), 1)
	})
}

// A monthly plan paid with Klarna: Stripe leaves the payment of the difference
// unconfirmed, for the customer to confirm. They are sent to Stripe's page for it, the
// same one for a repeated request, and never told that nobody knows whether they paid.
// The month stays until the year is paid. A new try replaces the payment that waited,
// so only one can ever be paid.
func TestPlanChangeOfAKlarnaPlanIsConfirmedAtStripesPage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		fake := installPlanChangeStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "monthyearklarna")
		subId, _ := fake.sellMonth(t, clientSession, now.Add(-10*runningPlanTestDay), now.Add(20*runningPlanTestDay), nil)
		lastInvoice := func() string { return fmt.Sprintf("in_change_%d_%s", fake.count, subId) }
		requirePage := func(preview *StripePlanChangePreviewResult) {
			t.Helper()
			result := planChangeTestConfirm(t, clientSession, preview)
			if result.Error != nil || result.Status != StripePlanChangeStatusConfirm || result.ConfirmUrl != stripeHostedInvoiceUrlPrefix+"i/"+lastInvoice() {
				t.Fatalf("an unconfirmed payment answers %+v %+v", result, result.Error)
			}
			if fake.sub(subId).cadence() != SubscriptionCadenceMonthly || len(fake.charges()) != 0 {
				t.Fatal("the monthly plan changed before the year was paid")
			}
		}

		fake.setCard("klarna")
		preview := planChangeTestPreview(t, clientSession)
		requirePage(preview)
		requirePage(preview)
		connect.AssertEqual(t, fake.count, 1)
		left := lastInvoice()
		time.Sleep(time.Second)
		preview = planChangeTestPreview(t, clientSession)
		requirePage(preview)
		connect.AssertEqual(t, fake.count, 2)
		connect.AssertEqual(t, fake.invoiceStatus(left), "void")

		fake.stateLock.Lock()
		fake.pending[lastInvoice()]()
		fake.stateLock.Unlock()
		for range 2 {
			_, err := stripeHandleInvoicePaid(&StripeEventInvoiceObject{Id: lastInvoice(), BillingReason: stripeInvoiceBillingReasonSubscriptionUpdate, Total: 3667}, clientSession)
			connect.AssertEqual(t, err, nil)
		}
		if year := model.GetProTerm(ctx, networkId, model.SubscriptionMarketStripe, lastInvoice()); year == nil || time.Minute < year.StartTime.Sub(now) {
			t.Fatalf("the confirmed year was credited with %+v", year)
		}
		connect.AssertEqual(t, planChangeTestConfirm(t, clientSession, preview).Status, StripePlanChangeStatusChanged)
		connect.AssertEqual(t, len(fake.charges()), 1)
	})
}

// Only the amount the customer saw is charged: another amount, or one shown too
// long ago, charges nothing and asks for a new preview. A plan whose last payment
// failed is paid first.
func TestPlanChangeChargesOnlyTheAmountShown(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		fake := installPlanChangeStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		_, _, clientSession := cryptoDbTestNetwork(t, ctx, "monthyearamount")
		subId, _ := fake.sellMonth(t, clientSession, now.Add(-10*runningPlanTestDay), now.Add(20*runningPlanTestDay), nil)
		preview := planChangeTestPreview(t, clientSession)
		less := planChangeTestUsd(100)
		old, ahead := preview.ProrationTime.Add(-stripePlanChangeQuoteTtl-time.Minute), preview.ProrationTime.Add(time.Hour)
		for name, args := range map[string]*StripePlanChangeArgs{
			"another amount":        {ProrationTime: preview.ProrationTime, AmountDue: &less},
			"an amount of long ago": {ProrationTime: &old, AmountDue: preview.AmountDue},
			"an amount of later":    {ProrationTime: &ahead, AmountDue: preview.AmountDue},
		} {
			args.Plan = model.PlanYearly
			result, err := StripePlanChange(args, clientSession)
			connect.AssertEqual(t, err, nil)
			planChangeTestRefusal(t, name, result.Error, PurchaseErrorCodeQuoteExpired, "")
		}
		result, err := StripePlanChange(&StripePlanChangeArgs{Plan: model.PlanYearly}, clientSession)
		connect.AssertEqual(t, err, nil)
		planChangeTestRefusal(t, "no amount", result.Error, PurchaseErrorCodeInvalidRequest, "")
		fake.setField(subId, "status", "past_due")
		planChangeTestRefusal(t, "a failed renewal", planChangeTestPreview(t, clientSession).Error, PurchaseErrorCodeAlreadySubscribed, stripePlanChangeReasonPastDue)
		planChangeTestRefusal(t, "a failed renewal", planChangeTestConfirm(t, clientSession, preview).Error, PurchaseErrorCodeAlreadySubscribed, stripePlanChangeReasonPastDue)
		connect.AssertEqual(t, len(fake.charges()), 0)
	})
}

// Where there is no card plan to change, the usual checkout sells one, so nobody
// who wants to pay is left with neither.
func TestNoCardPlanToChangeIsSoldAtTheCheckout(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		fake := installPlanChangeStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		start, end := now.Add(-10*runningPlanTestDay), now.Add(20*runningPlanTestDay)
		for name, plan := range map[string]func(networkId server.Id, customerId string, clientSession *session.ClientSession){
			"no plan": func(networkId server.Id, customerId string, clientSession *session.ClientSession) {},
			"an App Store plan": func(networkId server.Id, customerId string, clientSession *session.ClientSession) {
				runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketApple, start, end, 0, model.UsdToNanoCents(5))
			},
			"a card plan canceled at once, with days left": func(networkId server.Id, customerId string, clientSession *session.ClientSession) {
				subId, _ := fake.sellMonth(t, clientSession, start, end, nil)
				fake.setField(subId, "status", "canceled")
			},
			"a payment sheet that was left": func(networkId server.Id, customerId string, clientSession *session.ClientSession) {
				id := fake.set("in_"+customerId, otherPlanTestSub("trialing", end, map[string]any{
					"default_payment_method": nil,
					"metadata":               map[string]any{stripeMetadataNetworkId: networkId.String(), stripeMetadataPaymentSheet: stripePaymentSheetPending},
				}))
				fake.stateLock.Lock()
				fake.customers[customerId] = []string{id}
				fake.stateLock.Unlock()
			},
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "nocardplan-"+server.NewId().String())
			customerId := "cus_" + networkId.String()
			connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, networkId, customerId), nil)
			plan(networkId, customerId, clientSession)
			planChangeTestRefusal(t, name, planChangeTestPreview(t, clientSession).Error, PurchaseErrorCodePlanChangeUnavailable, stripePlanChangeReasonNoCardPlan)
			if refusal := stripeNewSubscriptionRefusal(clientSession, customerId); refusal != "" {
				t.Errorf("%s: the checkout refuses a card plan too: %s", name, refusal)
			}
		}

		// a sheet that was left does not hide the plan bought at the checkout
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cardplanbesidesheet")
		connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, networkId, "cus_besidesheet"), nil)
		sheetId := fake.set("in_besidesheet", otherPlanTestSub("trialing", end, map[string]any{
			"default_payment_method": nil,
			"metadata":               map[string]any{stripeMetadataPaymentSheet: stripePaymentSheetPending},
		}))
		fake.stateLock.Lock()
		fake.customers["cus_besidesheet"] = []string{sheetId}
		fake.stateLock.Unlock()
		fake.sellMonth(t, clientSession, start, end, nil)
		if preview := planChangeTestPreview(t, clientSession); preview.Error != nil {
			t.Fatalf("beside a sheet that was left the preview answers %+v", preview.Error)
		}
	})
}

// Pro paid for in another way still comes first: the year starts after a coin
// year, or after a month that itself started later, and Stripe's next charge moves
// to its end, as the preview said. Such a month has nothing to take off, since
// Stripe charged nothing for its running days, and its change is no trial's
// conversion.
func TestYearlyPlanStartsAfterOtherPaidDays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		fake := installPlanChangeStripe(t)
		otherPlanAppleStates(t)
		now := server.NowUtc().Truncate(time.Second)
		for _, entry := range []struct {
			name string
			// the other plan's paid end, and when it was bought
			market string
			end    time.Time
			later  bool
			credit int64
			start  time.Time
		}{
			{"a coin year bought after the month", model.SubscriptionMarketMonero, now.Add(385 * runningPlanTestDay), true, 333, now.Add(385 * runningPlanTestDay)},
			{"a month that starts after an App Store plan", model.SubscriptionMarketApple, now.Add(5 * runningPlanTestDay), false, 0, now.Add(35 * runningPlanTestDay)},
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "yearafter-"+server.NewId().String())
			other := func() {
				runningPlanWindow(t, ctx, networkId, entry.market, now.Add(-10*runningPlanTestDay), entry.end, 0, model.UsdToNanoCents(5))
			}
			if !entry.later {
				other()
			}
			start := now.Add(-10 * runningPlanTestDay)
			if entry.credit == 0 {
				start = now
			}
			subId, _ := fake.sellMonth(t, clientSession, start, start.Add(30*runningPlanTestDay), nil)
			if entry.later {
				other()
			} else {
				moveChargeTestRun(t, ctx, networkId)
				server.Tx(ctx, func(tx server.PgTx) { otherRenewalsTestDropInTx(tx, ctx, moveChargeTestName(), networkId) })
			}
			before := len(fake.charges())
			preview := planChangeTestPreview(t, clientSession)
			if preview.Error != nil {
				t.Fatalf("%s: the preview answers %+v", entry.name, preview.Error)
			}
			connect.AssertEqual(t, *preview.AmountDue, planChangeTestUsd(4000-entry.credit))
			connect.AssertEqual(t, preview.Credit == nil, entry.credit == 0)
			wantEnd := entry.start.Add(365 * runningPlanTestDay)
			connect.AssertEqual(t, preview.EndTime.Equal(wantEnd), true)
			result := planChangeTestConfirm(t, clientSession, preview)
			if result.Status != StripePlanChangeStatusChanged {
				t.Fatalf("%s: the change answers %+v", entry.name, result.Error)
			}
			connect.AssertEqual(t, fake.charges()[before:], []int64{4000 - entry.credit})
			paidAheadTestTerm(t, ctx, networkId, fmt.Sprintf("in_change_%d_%s", fake.count, subId), entry.start, wantEnd)
			moveChargeTestRun(t, ctx, networkId)
			// a charge moves at most stripePaidAheadMax ahead at once, and on from
			// there on a later run
			charge := fake.sub(subId).periodEnd()
			if farthest := now.Add(stripePaidAheadMax); wantEnd.After(farthest) {
				if charge.Before(farthest) || charge.After(server.NowUtc().Add(stripePaidAheadMax)) {
					t.Fatalf("%s: the next charge is at %s, want %s ahead", entry.name, charge, stripePaidAheadMax)
				}
			} else {
				connect.AssertEqual(t, charge.Equal(wantEnd), true)
			}
			connect.AssertEqual(t, model.HasOnboardingEvent(ctx, networkId, model.EventTrialConverted), false)
		}
	})
}
