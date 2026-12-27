package controller

// The win-back offer at Stripe's two purchase paths: the inline payment sheet
// every Android Stripe flavor (github, ungoogle, solana_dapp, ethos_dapp),
// Windows and Linux buy through, and the web's Checkout session. Each applies
// the network's promotion code to the monthly plan only, replaces a code a
// sheet used up without paying, and applies nothing where Stripe would not
// charge the half month (the regional tier). Against the test database and a
// fake Stripe API.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"
	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/reengagement"
	"github.com/urnetwork/server/v2026/session"
)

const winbackStripeTestCustomerId = "cus_winback_test"

type winbackStripeTestEnv struct {
	stateLock sync.Mutex
	// the promotion codes Stripe knows, by id
	promotionCodes map[string]map[string]any
	// the forms of POST /v1/subscriptions, /v1/checkout/sessions and
	// /v1/promotion_codes, in order
	subscriptionForms  []url.Values
	checkoutForms      []url.Values
	promotionCodeForms []url.Values
	// the Checkout sessions made, by id, as GET answers them
	checkoutSessions map[string]map[string]any
	// what a coupon takes off, by id; any other takes off 50
	couponPercentsOff map[string]float64
	setupIntentForms  []url.Values
	// Stripe refuses a Checkout session that names wallet options
	refusesWalletOptions bool
	// GET /v1/subscriptions lists the subscriptions made here, and those a test adds;
	// it lists none unless a test asks for them
	listsSubscriptions bool
	subscriptions      []map[string]any
	// the subscriptions that were canceled, by id, and the Checkout sessions that were
	// expired
	canceledSubscriptionIds   []string
	expiredCheckoutSessionIds []string
	unexpected                []string
}

// refused answers a request the way Stripe refuses it, and reports whether it did.
// params is Stripe's own list of what the request can carry (stripe-go's type for it):
// any other parameter is refused, as Stripe does. Link is no payment method that a
// request can exclude (seen in a sandbox on 2026-12-23).
func (self *winbackStripeTestEnv) refused(w http.ResponseWriter, form url.Values, params any) bool {
	param, code, message := "", "", "Invalid "
	for key, values := range form {
		if !stripeTestParamKnown(reflect.TypeOf(params), key) {
			param, code, message = key, "parameter_unknown", "Received unknown parameter: "
			break
		}
		if strings.HasPrefix(key, "excluded_payment_method_types") && slices.Contains(values, "link") {
			param = key
		}
		if self.refusesWalletOptions && strings.HasPrefix(key, "wallet_options") {
			param = key
		}
	}
	if param == "" {
		return false
	}
	self.writeJson(w, http.StatusBadRequest, map[string]any{"error": map[string]any{
		"type": "invalid_request_error", "code": code, "param": param, "message": message + param,
	}})
	return true
}

// stripeTestParamKnown reports whether Stripe takes the form key (a[b][0][c]) in a
// request with params of the type, by the form names stripe-go is generated with.
func stripeTestParamKnown(paramsType reflect.Type, key string) bool {
	names := strings.FieldsFunc(key, func(r rune) bool { return r == '[' || r == ']' })
	return stripeTestParamNamesKnown(paramsType, names)
}

func stripeTestParamNamesKnown(paramsType reflect.Type, names []string) bool {
	for paramsType.Kind() == reflect.Pointer {
		paramsType = paramsType.Elem()
	}
	if len(names) == 0 {
		return true
	}
	switch paramsType.Kind() {
	case reflect.Slice:
		return stripeTestParamNamesKnown(paramsType.Elem(), names[1:])
	case reflect.Map:
		return len(names) == 1
	case reflect.Struct:
		for i := range paramsType.NumField() {
			field := paramsType.Field(i)
			switch name, _, _ := strings.Cut(field.Tag.Get("form"), ","); name {
			case "*":
				// what every request has: metadata, expand
				if stripeTestParamNamesKnown(field.Type, names) {
					return true
				}
			case names[0]:
				return stripeTestParamNamesKnown(field.Type, names[1:])
			}
		}
	}
	return false
}

func (self *winbackStripeTestEnv) writeJson(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func (self *winbackStripeTestEnv) form(t testing.TB, r *http.Request) url.Values {
	if err := r.ParseForm(); err != nil {
		t.Errorf("fake stripe: %s", err)
	}
	return r.PostForm
}

// installWinbackStripeTestEnv stands up the fake Stripe API every call of the
// two purchase paths reaches, and the configured price ids of both tiers.
func installWinbackStripeTestEnv(t testing.TB) *winbackStripeTestEnv {
	env := &winbackStripeTestEnv{
		promotionCodes:   map[string]map[string]any{},
		checkoutSessions: map[string]map[string]any{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/subscriptions", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		listed := []any{}
		for _, sub := range env.subscriptions {
			if env.listsSubscriptions && sub["customer"] == r.URL.Query().Get("customer") {
				listed = append(listed, maps.Clone(sub))
			}
		}
		env.stateLock.Unlock()
		env.writeJson(w, http.StatusOK, map[string]any{"object": "list", "url": "/v1/subscriptions", "data": listed, "has_more": false})
	})
	mux.HandleFunc("DELETE /v1/subscriptions/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		env.stateLock.Lock()
		env.canceledSubscriptionIds = append(env.canceledSubscriptionIds, id)
		for _, sub := range env.subscriptions {
			if sub["id"] == id {
				sub["status"] = "canceled"
			}
		}
		env.stateLock.Unlock()
		env.writeJson(w, http.StatusOK, map[string]any{"id": id, "object": "subscription", "status": "canceled"})
	})
	mux.HandleFunc("POST /v1/subscriptions", func(w http.ResponseWriter, r *http.Request) {
		form := env.form(t, r)
		env.stateLock.Lock()
		env.subscriptionForms = append(env.subscriptionForms, form)
		n := len(env.subscriptionForms)
		env.stateLock.Unlock()
		if env.refused(w, form, &stripe.SubscriptionParams{}) {
			return
		}
		body := map[string]any{
			"id":       fmt.Sprintf("sub_winback_%d", n),
			"object":   "subscription",
			"customer": form.Get("customer"),
			"status":   "incomplete",
			"latest_invoice": map[string]any{
				"id":                  fmt.Sprintf("in_winback_%d", n),
				"object":              "invoice",
				"confirmation_secret": map[string]any{"client_secret": fmt.Sprintf("pi_winback_%d_secret", n), "type": "payment_intent"},
			},
		}
		if form.Get("trial_period_days") != "" {
			body["status"] = "trialing"
			body["trial_end"] = time.Now().Add(14 * 24 * time.Hour).Unix()
			body["pending_setup_intent"] = map[string]any{"id": fmt.Sprintf("seti_winback_%d", n), "object": "setup_intent", "client_secret": fmt.Sprintf("seti_winback_%d_secret", n), "payment_method_types": []string{"card", "link", "amazon_pay"}}
		}
		metadata := map[string]any{}
		for key, values := range form {
			if name, ok := strings.CutPrefix(key, "metadata["); ok {
				metadata[strings.TrimSuffix(name, "]")] = values[0]
			}
		}
		env.stateLock.Lock()
		env.subscriptions = append(env.subscriptions, map[string]any{
			"id": body["id"], "object": "subscription", "customer": form.Get("customer"), "status": body["status"], "metadata": metadata,
		})
		env.stateLock.Unlock()
		env.writeJson(w, http.StatusOK, body)
	})
	mux.HandleFunc("POST /v1/setup_intents/{id}", func(w http.ResponseWriter, r *http.Request) {
		form := env.form(t, r)
		env.stateLock.Lock()
		env.setupIntentForms = append(env.setupIntentForms, form)
		env.stateLock.Unlock()
		if env.refused(w, form, &stripe.SetupIntentParams{}) {
			return
		}
		env.writeJson(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "object": "setup_intent"})
	})
	mux.HandleFunc("POST /v1/customers", func(w http.ResponseWriter, r *http.Request) {
		env.writeJson(w, http.StatusOK, map[string]any{"id": "cus_winback_" + server.NewId().String(), "object": "customer"})
	})
	mux.HandleFunc("POST /v1/ephemeral_keys", func(w http.ResponseWriter, r *http.Request) {
		env.writeJson(w, http.StatusOK, map[string]any{"id": "ephkey_winback", "object": "ephemeral_key", "secret": "ek_winback_secret"})
	})
	mux.HandleFunc("POST /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		form := env.form(t, r)
		env.stateLock.Lock()
		env.checkoutForms = append(env.checkoutForms, form)
		if env.refused(w, form, &stripe.CheckoutSessionParams{}) {
			env.stateLock.Unlock()
			return
		}
		n := len(env.checkoutForms)
		id := fmt.Sprintf("cs_winback_%d", n)
		env.checkoutSessions[id] = map[string]any{
			"id":                  id,
			"object":              "checkout.session",
			"status":              "open",
			"mode":                form.Get("mode"),
			"client_reference_id": form.Get("client_reference_id"),
			"created":             time.Now().Unix(),
		}
		env.stateLock.Unlock()
		env.writeJson(w, http.StatusOK, map[string]any{"id": id, "object": "checkout.session", "client_secret": id + "_secret"})
	})
	mux.HandleFunc("GET /v1/checkout/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		checkoutSession := maps.Clone(env.checkoutSessions[r.PathValue("id")])
		env.stateLock.Unlock()
		if checkoutSession == nil {
			env.writeJson(w, http.StatusNotFound, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing", "message": "No such checkout session"}})
			return
		}
		env.writeJson(w, http.StatusOK, checkoutSession)
	})
	mux.HandleFunc("POST /v1/checkout/sessions/{id}/expire", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		env.stateLock.Lock()
		checkoutSession := env.checkoutSessions[id]
		open := checkoutSession != nil && checkoutSession["status"] == "open"
		if open {
			checkoutSession["status"] = "expired"
			env.expiredCheckoutSessionIds = append(env.expiredCheckoutSessionIds, id)
		}
		env.stateLock.Unlock()
		if !open {
			env.writeJson(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "Only Checkout Sessions with a status in [\"open\"] can be expired."}})
			return
		}
		env.writeJson(w, http.StatusOK, map[string]any{"id": id, "object": "checkout.session", "status": "expired"})
	})
	mux.HandleFunc("GET /v1/promotion_codes/{id}", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		promo, ok := env.promotionCodes[r.PathValue("id")]
		env.stateLock.Unlock()
		if !ok {
			env.writeJson(w, http.StatusNotFound, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing", "message": "No such promotion code"}})
			return
		}
		env.writeJson(w, http.StatusOK, promo)
	})
	mux.HandleFunc("POST /v1/promotion_codes", func(w http.ResponseWriter, r *http.Request) {
		form := env.form(t, r)
		env.stateLock.Lock()
		env.promotionCodeForms = append(env.promotionCodeForms, form)
		id := fmt.Sprintf("promo_replacement_%d", len(env.promotionCodeForms))
		env.stateLock.Unlock()
		promo := env.addPromotionCode(id, form.Get("customer"), 0)
		env.writeJson(w, http.StatusOK, promo)
	})
	mux.HandleFunc("GET /v1/invoices/{id}", func(w http.ResponseWriter, r *http.Request) {
		env.writeJson(w, http.StatusNotFound, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing", "message": "No such invoice"}})
	})
	mux.HandleFunc("GET /v1/coupons/{id}", func(w http.ResponseWriter, r *http.Request) {
		env.writeJson(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "object": "coupon", "percent_off": env.couponPercentOff(r.PathValue("id")), "duration": "once", "valid": true})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		env.stateLock.Lock()
		env.unexpected = append(env.unexpected, r.Method+" "+r.URL.Path)
		env.stateLock.Unlock()
		env.writeJson(w, http.StatusNotFound, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "unexpected " + r.URL.Path}})
	})
	testServer := httptest.NewServer(mux)

	previousToken := stripeApiToken
	previousTokenFunc := stripeApiTokenFunc
	previousBaseUrl := stripeApiBaseUrl
	previousPublishableKey := stripePublishableKey
	previousBackend := stripe.GetBackend(stripe.APIBackend)
	stripeApiToken = func() string { return "sk_test_winback" }
	// the raw reads too, so no test of these reaches Stripe itself
	stripeApiTokenFunc = stripeApiToken
	stripeApiBaseUrl = testServer.URL
	stripePublishableKey = func() string { return "pk_test_winback" }
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               stripe.String(testServer.URL),
		MaxNetworkRetries: stripe.Int64(0),
	}))
	// the tiers' price ids, as configured ids or the created ones are cached
	priceIds := map[string]string{
		model.PriceTierStandard + "/" + model.PlanMonthly: "price_standard_monthly",
		model.PriceTierStandard + "/" + model.PlanYearly:  "price_standard_yearly",
		"regional/" + model.PlanMonthly:                   "price_regional_monthly",
		"regional/" + model.PlanYearly:                    "price_regional_yearly",
	}
	for key, id := range priceIds {
		stripeTierPriceCache.Store(key, id)
	}
	t.Cleanup(func() {
		stripeApiToken = previousToken
		stripeApiTokenFunc = previousTokenFunc
		stripeApiBaseUrl = previousBaseUrl
		stripePublishableKey = previousPublishableKey
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		for key := range priceIds {
			stripeTierPriceCache.Delete(key)
		}
		testServer.Close()
	})
	return env
}

// addPromotionCode makes a promotion code Stripe knows: the comeback coupon,
// for the customer, redeemed timesRedeemed of its one time.
func (self *winbackStripeTestEnv) addPromotionCode(id string, customerId string, timesRedeemed int) map[string]any {
	promo := map[string]any{
		"id":              id,
		"object":          "promotion_code",
		"active":          timesRedeemed < 1,
		"max_redemptions": 1,
		"times_redeemed":  timesRedeemed,
		"expires_at":      time.Now().Add(7 * 24 * time.Hour).Unix(),
		"customer":        customerId,
		"promotion":       map[string]any{"type": "coupon", "coupon": "winback_monthly_50"},
	}
	self.stateLock.Lock()
	self.promotionCodes[id] = promo
	self.stateLock.Unlock()
	return promo
}

func (self *winbackStripeTestEnv) setCouponPercentOff(id string, percentOff float64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.couponPercentsOff == nil {
		self.couponPercentsOff = map[string]float64{}
	}
	self.couponPercentsOff[id] = percentOff
}

func (self *winbackStripeTestEnv) couponPercentOff(id string) float64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if percentOff, ok := self.couponPercentsOff[id]; ok {
		return percentOff
	}
	return 50
}

// setCheckoutStatus moves a Checkout session on: "complete" once its customer
// finished it.
func (self *winbackStripeTestEnv) setCheckoutStatus(id string, status string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.checkoutSessions[id]["status"] = status
}

func (self *winbackStripeTestEnv) lastSubscriptionForm() url.Values {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.subscriptionForms[len(self.subscriptionForms)-1]
}

func (self *winbackStripeTestEnv) lastCheckoutForm() url.Values {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.checkoutForms[len(self.checkoutForms)-1]
}

// A network with an active Stripe win-back offer buys the monthly plan
// through the payment sheet: the subscription carries its promotion code and
// names the offer, and the sheet quotes the half month; the yearly plan
// carries no code. A code the customer used up without paying (an abandoned
// sheet's subscription) is replaced with one of the offer's own expiry. At
// the regional tier the half month (0.25 USD) is below Stripe's minimum
// charge, so the purchase goes at the regular price. Web Checkout applies the
// same code, for the customer it was made for. The network's only country
// signal is its request's address, placed in each purchase's country.
func TestStripePurchasePathsApplyWinbackOffer(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		stripeEnv := installWinbackStripeTestEnv(t)
		addresses := installPriceTierDbAddresses(t)

		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "winback-stripe-"+networkId.String(), userId)
		connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, networkId, winbackStripeTestCustomerId), nil)
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})

		issuedAt := server.NowUtc().Truncate(time.Second)
		offer, created, err := model.IssueWinbackOffer(ctx, &model.IssueWinbackOfferArgs{
			NetworkId:             networkId,
			Store:                 reengagement.WinbackStoreStripe,
			Plan:                  model.PlanMonthly,
			PercentOff:            50,
			IssuedAt:              issuedAt,
			ExpiresAt:             issuedAt.Add(14 * 24 * time.Hour),
			StripePromotionCodeId: "promo_winback_first",
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, created, true)
		stripeEnv.addPromotionCode("promo_winback_first", winbackStripeTestCustomerId, 0)

		sheet := func(plan string, country string) *StripePaymentSheetResult {
			addresses[networkId] = country
			result, err := StripePaymentSheet(&StripePaymentSheetArgs{Plan: plan}, clientSession)
			connect.AssertEqual(t, err, nil)
			if result.Error != nil {
				t.Fatalf("payment sheet %s %s refused: %+v (unexpected stripe calls %v)", plan, country, result.Error, stripeEnv.unexpected)
			}
			return result
		}

		// the monthly plan, standard tier: the offer's code, half of 5 USD
		monthly := sheet(model.PlanMonthly, "US")
		connect.AssertEqual(t, monthly.WinbackOfferApplied, true)
		connect.AssertEqual(t, monthly.OfferApplied, false)
		connect.AssertEqual(t, monthly.AmountFirstPeriodUsd, 2.5)
		connect.AssertEqual(t, monthly.RegularPeriodUsd, 5.0)
		connect.AssertEqual(t, monthly.IntentType, "payment")
		form := stripeEnv.lastSubscriptionForm()
		connect.AssertEqual(t, form.Get("discounts[0][promotion_code]"), "promo_winback_first")
		connect.AssertEqual(t, form.Get("discounts[0][coupon]"), "")
		connect.AssertEqual(t, form.Get("metadata[winback_offer]"), offer.OfferId.String())
		connect.AssertEqual(t, form.Get("customer"), winbackStripeTestCustomerId)
		connect.AssertEqual(t, form.Get("items[0][price]"), "price_standard_monthly")
		// as every existing subscription has it, whatever the API version's default
		connect.AssertEqual(t, form.Get("billing_mode[type]"), "classic")

		// the yearly plan: no win-back code (the welcome offer is not issued)
		yearly := sheet(model.PlanYearly, "US")
		connect.AssertEqual(t, yearly.WinbackOfferApplied, false)
		form = stripeEnv.lastSubscriptionForm()
		connect.AssertEqual(t, form.Get("discounts[0][promotion_code]"), "")
		connect.AssertEqual(t, form.Get("metadata[winback_offer]"), "")

		// the code was used up by a sheet that never paid: a fresh one, for
		// the same customer and the offer's own expiry, and the record names it
		stripeEnv.addPromotionCode("promo_winback_first", winbackStripeTestCustomerId, 1)
		replaced := sheet(model.PlanMonthly, "US")
		connect.AssertEqual(t, replaced.WinbackOfferApplied, true)
		connect.AssertEqual(t, len(stripeEnv.promotionCodeForms), 1)
		promoForm := stripeEnv.promotionCodeForms[0]
		connect.AssertEqual(t, promoForm.Get("promotion[type]"), "coupon")
		connect.AssertEqual(t, promoForm.Get("promotion[coupon]"), "winback_monthly_50")
		connect.AssertEqual(t, promoForm.Get("customer"), winbackStripeTestCustomerId)
		connect.AssertEqual(t, promoForm.Get("max_redemptions"), "1")
		connect.AssertEqual(t, promoForm.Get("expires_at"), fmt.Sprintf("%d", offer.ExpiresAt.Unix()))
		connect.AssertEqual(t, stripeEnv.lastSubscriptionForm().Get("discounts[0][promotion_code]"), "promo_replacement_1")
		connect.AssertEqual(t, *model.GetWinbackOffer(ctx, offer.OfferId).StripePromotionCodeId, "promo_replacement_1")

		// the regional tier: half of 0.50 USD is below Stripe's minimum charge,
		// so the regular price, and the plan response does not show the offer
		regionalSheet := sheet(model.PlanMonthly, "BR")
		connect.AssertEqual(t, regionalSheet.WinbackOfferApplied, false)
		connect.AssertEqual(t, regionalSheet.AmountFirstPeriodUsd, 0.5)
		connect.AssertEqual(t, stripeEnv.lastSubscriptionForm().Get("discounts[0][promotion_code]"), "")
		connect.AssertEqual(t, stripeEnv.lastSubscriptionForm().Get("items[0][price]"), "price_regional_monthly")
		regional := model.Pro().PriceTierForCountry("BR")
		connect.AssertEqual(t, winbackPlanOfferResult(model.GetActiveWinbackOffer(ctx, networkId, server.NowUtc()), regional, server.NowUtc()) == nil, true)

		// web Checkout (embedded, inline): the same code, and the session is
		// made for the customer the code is restricted to
		checkout := func(itemId string, country string) url.Values {
			addresses[networkId] = country
			result, err := StripeCreateCheckoutSession(&StripeCreateCheckoutSessionArgs{
				ItemId:               itemId,
				UiMode:               StripeUiModeEmbedded,
				RedirectOnCompletion: "never",
			}, clientSession)
			connect.AssertEqual(t, err, nil)
			if result.Error != nil {
				t.Fatalf("checkout %s %s refused: %+v (unexpected stripe calls %v)", itemId, country, result.Error, stripeEnv.unexpected)
			}
			return stripeEnv.lastCheckoutForm()
		}
		checkoutForm := checkout(StripeItemProMonthly, "US")
		connect.AssertEqual(t, checkoutForm.Get("discounts[0][promotion_code]"), "promo_replacement_1")
		connect.AssertEqual(t, checkoutForm.Get("customer"), winbackStripeTestCustomerId)
		connect.AssertEqual(t, checkoutForm.Get("subscription_data[metadata][winback_offer]"), offer.OfferId.String())
		connect.AssertEqual(t, checkoutForm.Get("line_items[0][price]"), "price_standard_monthly")
		connect.AssertEqual(t, checkoutForm.Get("subscription_data[billing_mode][type]"), "classic")
		checkoutForm = checkout(StripeItemProYearly, "US")
		connect.AssertEqual(t, checkoutForm.Get("discounts[0][promotion_code]"), "")
		connect.AssertEqual(t, checkoutForm.Get("subscription_data[metadata][winback_offer]"), "")
		checkoutForm = checkout(StripeItemProMonthly, "BR")
		connect.AssertEqual(t, checkoutForm.Get("discounts[0][promotion_code]"), "")
		connect.AssertEqual(t, checkoutForm.Get("customer"), "")

		// once redeemed, nothing is applied
		server.Tx(ctx, func(tx server.PgTx) {
			model.RedeemWinbackOfferInTx(tx, ctx, networkId, reengagement.WinbackStoreStripe, &offer.OfferId, server.NowUtc())
		})
		after := sheet(model.PlanMonthly, "US")
		connect.AssertEqual(t, after.WinbackOfferApplied, false)
		connect.AssertEqual(t, stripeEnv.lastSubscriptionForm().Get("discounts[0][promotion_code]"), "")
		connect.AssertEqual(t, len(stripeEnv.unexpected), 0)
	})
}
