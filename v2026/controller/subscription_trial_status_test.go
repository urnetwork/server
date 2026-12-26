package controller

// Hermetic tests (no database) of the free trial's status on GET
// /subscription/details (subscription_trial_status.go) and of the payment
// failed notice's fields on the balance (subscription_stripe_dunning.go): what
// each store's answer says about a trial, its end and its price, and what the
// apps read.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The welcome offer as onboarding.yml configures it: 25% off, the Play
// offer's tag.
func setTrialStatusTestOnboardingConfig(t *testing.T) {
	restore := model.Testing_SetOnboardingConfig(&model.OnboardingConfig{
		Offer: model.OnboardingOfferConfig{PercentOff: 25, ValidityDays: 7, PlayOfferTag: "welcome-offer"},
	})
	t.Cleanup(restore)
}

func TestStripeSubscriptionTrial(t *testing.T) {
	setTrialStatusTestOnboardingConfig(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	trialEnd := now.Add(14 * 24 * time.Hour)
	trialing := func(metadata map[string]string, unitAmount int64, currency string) *stripeCustomerSubscription {
		sub := &stripeCustomerSubscription{Id: "sub_trial", Status: "trialing", TrialEnd: trialEnd.Unix(), Metadata: metadata}
		item := stripeCustomerSubscriptionItem{}
		item.Price.Id = "price_pro_yearly"
		item.Price.UnitAmount = unitAmount
		item.Price.Currency = currency
		sub.Items.Data = append(sub.Items.Data, item)
		return sub
	}

	trial := stripeSubscriptionTrial(trialing(map[string]string{}, 3999, "usd"), now)
	if trial == nil || !trial.EndTime.Equal(trialEnd) || trial.Price == nil || trial.Price.AmountMicros != 39_990_000 || trial.Price.Currency != "USD" {
		t.Fatalf("a trialing subscription: %+v %+v", trial, trial.Price)
	}
	// started with the welcome offer: the first year at its price
	trial = stripeSubscriptionTrial(trialing(map[string]string{"onboarding_offer": "1"}, 3999, "usd"), now)
	if trial == nil || trial.Price == nil || trial.Price.AmountMicros != 29_990_000 {
		t.Fatalf("the welcome offer's trial: %+v", trial.Price)
	}
	// a zero-decimal currency counts whole units
	trial = stripeSubscriptionTrial(trialing(map[string]string{}, 6000, "jpy"), now)
	if trial == nil || trial.Price == nil || trial.Price.AmountMicros != 6_000_000_000 || trial.Price.Currency != "JPY" {
		t.Fatalf("a yen price: %+v", trial.Price)
	}
	// no price on the items: the trial without one
	trial = stripeSubscriptionTrial(trialing(map[string]string{}, 0, ""), now)
	if trial == nil || trial.Price != nil {
		t.Fatalf("no price: %+v", trial)
	}
	// not trialing, or the trial is over: none
	active := trialing(map[string]string{}, 3999, "usd")
	active.Status = "active"
	if stripeSubscriptionTrial(active, now) != nil {
		t.Fatalf("an active subscription is in no trial")
	}
	if stripeSubscriptionTrial(trialing(map[string]string{}, 3999, "usd"), trialEnd) != nil {
		t.Fatalf("a trial at its end is over")
	}

	// the store state, which reads the clock, carries it to the entry
	live := trialing(map[string]string{}, 3999, "usd")
	liveEnd := server.NowUtc().Add(14 * 24 * time.Hour).Truncate(time.Second)
	live.TrialEnd = liveEnd.Unix()
	detail := &SubscriptionDetail{Store: model.SubscriptionMarketStripe}
	applySubscriptionStoreState(detail, stripeSubscriptionState(live))
	if detail.Trial == nil || !detail.Trial.EndTime.Equal(liveEnd) || detail.Trial.Price == nil || detail.Trial.Price.AmountMicros != 39_990_000 {
		t.Fatalf("entry trial: %+v", detail.Trial)
	}
}

func TestAppleSubscriptionTrial(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	expires := now.Add(14 * 24 * time.Hour)
	transaction := func(claims map[string]any) map[string]any {
		out := map[string]any{"productId": "supporter_yearly_26", "expiresDate": float64(expires.UnixMilli())}
		for key, value := range claims {
			out[key] = value
		}
		return out
	}
	renewal := map[string]any{"autoRenewStatus": float64(1), "renewalPrice": float64(39990), "currency": "usd"}

	trial := appleSubscriptionTrial(transaction(map[string]any{"offerType": float64(1), "offerDiscountType": "FREE_TRIAL", "price": float64(0)}), renewal, now)
	if trial == nil || !trial.EndTime.Equal(expires) || trial.Price == nil || trial.Price.AmountMicros != 39_990_000 || trial.Price.Currency != "USD" {
		t.Fatalf("a free trial: %+v %+v", trial, trial.Price)
	}
	// a payload from before the discount type, that took no money
	if trial := appleSubscriptionTrial(transaction(map[string]any{"offerType": float64(1), "price": float64(0)}), nil, now); trial == nil || trial.Price != nil {
		t.Fatalf("an older free trial payload: %+v", trial)
	}
	for name, claims := range map[string]map[string]any{
		"pay as you go":       {"offerType": float64(1), "offerDiscountType": "PAY_AS_YOU_GO", "price": float64(990)},
		"paid, no type":       {"offerType": float64(1), "price": float64(990)},
		"offer code":          {"offerType": float64(3), "offerDiscountType": "PAY_UP_FRONT"},
		"no introductory one": {},
	} {
		if trial := appleSubscriptionTrial(transaction(claims), renewal, now); trial != nil {
			t.Errorf("%s: %+v, want no trial", name, trial)
		}
	}
	if appleSubscriptionTrial(transaction(map[string]any{"offerType": float64(1), "offerDiscountType": "FREE_TRIAL"}), renewal, expires) != nil {
		t.Fatalf("a trial at its end is over")
	}
	if appleSubscriptionTrial(nil, renewal, now) != nil {
		t.Fatalf("no transaction is no trial")
	}

	// through the store state: an entitled trial transaction
	future := server.NowUtc().Add(10 * 24 * time.Hour)
	statuses := &appleSubscriptionStatusesResponse{
		Data: []*appleSubscriptionGroup{{
			LastTransactions: []*appleLastTransaction{{
				Status:                1,
				OriginalTransactionId: "2000000999",
				SignedTransactionInfo: appleTestJws(t, map[string]any{
					"productId":         "supporter_yearly_26",
					"expiresDate":       float64(future.UnixMilli()),
					"offerType":         float64(1),
					"offerDiscountType": "FREE_TRIAL",
				}),
				SignedRenewalInfo: appleTestJws(t, map[string]any{
					"autoRenewStatus": float64(1),
					"renewalPrice":    float64(5990000),
					"currency":        "JPY",
				}),
			}},
		}},
	}
	state := appleSubscriptionState(statuses)
	if state == nil || state.Trial == nil || state.Trial.Price == nil || state.Trial.Price.AmountMicros != 5_990_000_000 || state.Trial.Price.Currency != "JPY" {
		t.Fatalf("the store state's trial: %+v", state)
	}
	statuses.Data[0].LastTransactions[0].Status = 2
	if state := appleSubscriptionState(statuses); state.Trial != nil {
		t.Fatalf("an expired subscription is in no trial")
	}
}

func TestPlaySubscriptionTrial(t *testing.T) {
	setTrialStatusTestOnboardingConfig(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	expiry := now.Add(14 * 24 * time.Hour)
	item := func(freeTrial bool, recurringPrice string) *PlaySubscriptionPurchaseLineItem {
		li := &PlaySubscriptionPurchaseLineItem{
			ProductId:  "supporter",
			ExpiryTime: expiry.Format(time.RFC3339),
			AutoRenewingPlan: &PlayAutoRenewingPlan{
				AutoRenewEnabled: true,
				RecurringPrice:   json.RawMessage(recurringPrice),
			},
		}
		if freeTrial {
			li.OfferPhase = &PlayOfferPhase{FreeTrial: json.RawMessage(`{}`)}
		} else {
			li.OfferPhase = &PlayOfferPhase{BasePrice: json.RawMessage(`{}`)}
		}
		return li
	}
	euro := `{"currencyCode":"EUR","units":"39","nanos":990000000}`

	trial := playSubscriptionTrial(&PlaySubscription{LineItems: []*PlaySubscriptionPurchaseLineItem{item(true, euro)}}, now)
	if trial == nil || !trial.EndTime.Equal(expiry) || trial.Price == nil || trial.Price.AmountMicros != 39_990_000 || trial.Price.Currency != "EUR" {
		t.Fatalf("a free trial: %+v %+v", trial, trial.Price)
	}
	// under the welcome offer the first year's price is not reported: none
	welcome := &PlaySubscription{LineItems: []*PlaySubscriptionPurchaseLineItem{item(true, euro)}}
	welcome.LineItems[0].OfferDetails = &PlayOfferDetails{OfferTags: []string{"welcome-offer"}}
	if trial := playSubscriptionTrial(welcome, now); trial == nil || trial.Price != nil {
		t.Fatalf("the welcome offer's trial: %+v", trial)
	}
	// the base price phase, an unreadable price, a trial at its end
	if playSubscriptionTrial(&PlaySubscription{LineItems: []*PlaySubscriptionPurchaseLineItem{item(false, euro)}}, now) != nil {
		t.Fatalf("the base price phase is no trial")
	}
	if trial := playSubscriptionTrial(&PlaySubscription{LineItems: []*PlaySubscriptionPurchaseLineItem{item(true, `{"currencyCode":"EUR","units":"x"}`)}}, now); trial == nil || trial.Price != nil {
		t.Fatalf("an unreadable price: %+v", trial)
	}
	if playSubscriptionTrial(&PlaySubscription{LineItems: []*PlaySubscriptionPurchaseLineItem{item(true, euro)}}, expiry) != nil {
		t.Fatalf("a trial at its end is over")
	}

	// through the store state: only an active purchase has a trial
	live := item(true, euro)
	live.ExpiryTime = server.NowUtc().Add(10 * 24 * time.Hour).Format(time.RFC3339)
	state := playSubscriptionState(&PlaySubscription{SubscriptionState: "SUBSCRIPTION_STATE_ACTIVE", LineItems: []*PlaySubscriptionPurchaseLineItem{live}})
	if state.Trial == nil || state.Trial.Price == nil || state.Trial.Price.Currency != "EUR" {
		t.Fatalf("an active trial: %+v", state.Trial)
	}
	state = playSubscriptionState(&PlaySubscription{SubscriptionState: "SUBSCRIPTION_STATE_EXPIRED", LineItems: []*PlaySubscriptionPurchaseLineItem{live}})
	if state.Trial != nil {
		t.Fatalf("an expired purchase is in no trial")
	}
}

// The entry's JSON the apps and the web read.
func TestSubscriptionDetailTrialJson(t *testing.T) {
	end := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	detail := &SubscriptionDetail{Store: "stripe", Plan: "supporter", Cadence: "yearly"}
	applySubscriptionStoreState(detail, &subscriptionStoreState{
		AutoRenew: boolPtr(true),
		Cadence:   "yearly",
		Trial:     &SubscriptionTrial{EndTime: end, Price: &SubscriptionPrice{AmountMicros: 39_990_000, Currency: "USD"}},
	})
	data, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}
	want := `"trial":{"end_time":"2026-12-14T12:00:00Z","price":{"amount_micros":39990000,"currency":"USD"}}`
	if !strings.Contains(string(data), want) {
		t.Fatalf("entry json = %s\nwant it to hold %s", data, want)
	}
	// no trial: no field
	data, _ = json.Marshal(&SubscriptionDetail{Store: "stripe"})
	if strings.Contains(string(data), `"trial"`) {
		t.Fatalf("an entry in no trial = %s", data)
	}
}

// The payment failed notice's fields: the failing invoice's Stripe page to
// retry on, and whether it is a trial's first charge.
func TestPaymentPastDueFromFailure(t *testing.T) {
	failTime := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	failure := &model.StripeInvoicePaymentFailure{
		InvoiceId:        "in_failed",
		FirstFailTime:    failTime,
		HostedInvoiceUrl: "https://invoice.stripe.com/i/acct_example/test_example",
	}
	pastDue := paymentPastDueFromFailure(failure, false)
	if pastDue.PaymentUrl != failure.HostedInvoiceUrl || !pastDue.FirstCharge || pastDue.Store != "stripe" || pastDue.UpdatePaymentUrl != StripeUpdatePaymentMethodUrl || !pastDue.FailTime.Equal(failTime) {
		t.Fatalf("a trial's first charge: %+v", pastDue)
	}
	data, err := json.Marshal(pastDue)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"store":"stripe","fail_time":"2026-11-28T09:00:00Z","update_payment_url":"https://ur.io/app/subscription","payment_url":"https://invoice.stripe.com/i/acct_example/test_example","first_charge":true}`
	if string(data) != want {
		t.Fatalf("past due json = %s\nwant %s", data, want)
	}

	// a renewal, and a page not on Stripe's domain: left out
	failure.HostedInvoiceUrl = "https://example.com/pay"
	pastDue = paymentPastDueFromFailure(failure, true)
	if pastDue.PaymentUrl != "" || pastDue.FirstCharge {
		t.Fatalf("a renewal with a foreign page: %+v", pastDue)
	}
	data, _ = json.Marshal(pastDue)
	if strings.Contains(string(data), `"payment_url"`) || strings.Contains(string(data), `"first_charge"`) {
		t.Fatalf("an older client's shape changed: %s", data)
	}
}
