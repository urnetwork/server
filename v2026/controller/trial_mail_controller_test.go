// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The trial-ending reminder (owner 2026-11-30 decision 1): its reach and its
// price.

// The daily run the trial tests place themselves at: 03:00 UTC.
var trialMailTestNow = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

func trialMailTestPrice(milliunits int64) *int64 {
	return &milliunits
}

// An App Store trial as its credit path writes it (14 days and the store's
// day of slack, the placeholder revenue, a ledger price of 0), ending `left`
// after the test's run.
func trialMailTestAppleRow(networkId server.Id, left time.Duration) *model.TrialRenewalRow {
	start := trialMailTestNow.Add(left - 14*day)
	return &model.TrialRenewalRow{
		NetworkId:       networkId,
		Market:          model.SubscriptionMarketApple,
		TransactionId:   "apple-trial-" + networkId.String(),
		StartTime:       start,
		EndTime:         start.Add(15 * day),
		NetRevenue:      1_000_000,
		PriceMilliunits: trialMailTestPrice(0),
		Currency:        "USD",
		PriceTier:       model.PriceTierStandard,
	}
}

// A Play trial (one purchase: the trial window), ending `left` after the run.
func trialMailTestPlayRow(networkId server.Id, left time.Duration) *model.TrialRenewalRow {
	start := trialMailTestNow.Add(left - 14*day)
	return &model.TrialRenewalRow{
		NetworkId:     networkId,
		Market:        model.SubscriptionMarketGoogle,
		PurchaseToken: "play-" + networkId.String(),
		TransactionId: "GPA.synthetic",
		StartTime:     start,
		EndTime:       start.Add(15 * day),
		NetRevenue:    1_000_000,
	}
}

// A Stripe trial ($0 invoice, paid period to the trial's end), ending `left`
// after the run.
func trialMailTestStripeRow(networkId server.Id, left time.Duration) *model.TrialRenewalRow {
	end := trialMailTestNow.Add(left)
	start := end.Add(-14 * day)
	return &model.TrialRenewalRow{
		NetworkId:     networkId,
		Market:        model.SubscriptionMarketStripe,
		TransactionId: "in_trial_" + networkId.String(),
		StartTime:     start,
		EndTime:       end.Add(30 * day),
		PaidEndTime:   &end,
		PriceTier:     model.PriceTierStandard,
	}
}

// The root cause of the reminder's reach (app onboarding review, 2026-11-30:
// 1 of 110 App Store trials could get it): the store trials were found only
// from the app's purchase.completed{trial}, which the App Store build
// 2026.8.17 never sends. A trial the store billed and the app never reported
// must get its reminder.
func TestStoreTrialReminderReachesATrialTheAppNeverReported(t *testing.T) {
	apple, play := server.NewId(), server.NewId()
	rows := []*model.TrialRenewalRow{
		trialMailTestAppleRow(apple, 2*day+7*time.Hour),
		trialMailTestPlayRow(play, 2*day+7*time.Hour),
	}
	stores := []string{model.OnboardingStoreApple, model.OnboardingStorePlay}
	reminders := storeTrialRemindersDue(rows, nil, stores, trialMailTestNow)
	got := map[server.Id]*storeTrialReminder{}
	for _, reminder := range reminders {
		got[reminder.NetworkId] = reminder
	}
	if got[apple] == nil || got[apple].Store != model.OnboardingStoreApple {
		t.Fatalf("the App Store trial the app never reported gets no reminder: %+v", reminders)
	}
	if got[play] == nil || got[play].Store != model.OnboardingStorePlay {
		t.Fatalf("the Play trial the app never reported gets no reminder: %+v", reminders)
	}
	if want := trialMailTestNow.Add(2*day + 7*time.Hour); !got[apple].EndTime.Equal(want) {
		t.Fatalf("the reminder's end %s, want the store's %s", got[apple].EndTime, want)
	}
}

// The reminder's window (the notice day, the days a missed run left behind),
// one per network and store across both sources, nothing for a trial that
// paid already, a Stripe trial (trial_will_end has those) or a store the
// config leaves out.
func TestStoreTrialRemindersDueWindowAndSources(t *testing.T) {
	stores := []string{model.OnboardingStoreApple, model.OnboardingStorePlay}
	due, tooLate, tooEarly, paid, stripe, eventOnly, both := server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId()
	paidRows := []*model.TrialRenewalRow{trialMailTestAppleRow(paid, 2*day)}
	paidRows = append(paidRows, &model.TrialRenewalRow{
		NetworkId: paid, Market: model.SubscriptionMarketApple, TransactionId: "apple-paid",
		StartTime: trialMailTestNow.Add(-time.Hour), EndTime: trialMailTestNow.Add(365 * day),
		NetRevenue: 27_000_000_000, PriceMilliunits: trialMailTestPrice(39_990), Currency: "USD",
	})
	rows := append([]*model.TrialRenewalRow{
		trialMailTestAppleRow(due, 1*day),
		trialMailTestAppleRow(tooLate, -time.Hour),
		trialMailTestAppleRow(tooEarly, 4*day),
		trialMailTestStripeRow(stripe, 2*day),
		trialMailTestPlayRow(both, 2*day),
	}, paidRows...)
	events := []*model.StoreTrial{
		// the app reported it and no row shows it yet: its trial assumed 14 days
		{NetworkId: eventOnly, StartedAt: trialMailTestNow.Add(2*day - 14*day), Store: model.OnboardingStorePlay},
		// both sources: one reminder, the row's
		{NetworkId: both, StartedAt: trialMailTestNow.Add(2*day - 14*day - time.Minute), Store: model.OnboardingStorePlay},
	}
	got := map[server.Id][]*storeTrialReminder{}
	for _, reminder := range storeTrialRemindersDue(rows, events, stores, trialMailTestNow) {
		got[reminder.NetworkId] = append(got[reminder.NetworkId], reminder)
	}
	if len(got[due]) != 1 {
		t.Fatalf("a trial ending tomorrow: %d reminders", len(got[due]))
	}
	for name, networkId := range map[string]server.Id{"ended": tooLate, "ending in 4 days": tooEarly, "paid": paid, "stripe": stripe} {
		if 0 < len(got[networkId]) {
			t.Fatalf("%s: got a reminder %+v", name, got[networkId][0])
		}
	}
	if len(got[eventOnly]) != 1 || !strings.HasPrefix(got[eventOnly][0].Key, "trial_ending/"+eventOnly.String()+"/") || strings.Contains(got[eventOnly][0].Key, "/play/") {
		t.Fatalf("the event's trial keeps the event path's key: %+v", got[eventOnly])
	}
	if len(got[both]) != 1 || !strings.Contains(got[both][0].Key, "/play/") {
		t.Fatalf("a trial both sources show gets one reminder, keyed by its row: %+v", got[both])
	}
	if reminders := storeTrialRemindersDue(rows, events, []string{model.OnboardingStoreApple}, trialMailTestNow); len(reminders) != 1 || reminders[0].NetworkId != due {
		t.Fatalf("with only the App Store configured: %+v", reminders)
	}
}

// A network that has a trial_ending message in the outbox, under any key,
// gets no second one.
func TestTrialEndingRemindersNotNotified(t *testing.T) {
	a, b := server.NewId(), server.NewId()
	queue, deduplicated := trialEndingRemindersNotNotified(
		[]*storeTrialReminder{{NetworkId: a}, {NetworkId: b}},
		map[server.Id]bool{a: true},
	)
	if deduplicated != 1 || len(queue) != 1 || queue[0].NetworkId != b {
		t.Fatalf("queue %+v, deduplicated %d", queue, deduplicated)
	}
}

// The reminder's price from Stripe's trial_will_end payload: the items'
// price less the first invoice's discount, read from either API shape; a
// discount named only by id is the redeemed welcome offer's, else unknown.
func TestStripeTrialPriceFromPayload(t *testing.T) {
	item := `"items":{"data":[{"quantity":1,"price":{"unit_amount":3999,"currency":"usd","recurring":{"interval":"year"}}}]}`
	for _, test := range []struct {
		name    string
		payload string
		offer   int
		want    *TrialPrice
	}{
		{"no discount", `{` + item + `,"discounts":[]}`, 0, &TrialPrice{Amount: 3999, Currency: "usd", Interval: "year"}},
		{"legacy discount object", `{` + item + `,"discount":{"coupon":{"percent_off":25}}}`, 0, &TrialPrice{Amount: 2999, RegularAmount: 3999, Currency: "usd", Interval: "year"}},
		{"expanded source coupon", `{` + item + `,"discounts":[{"source":{"coupon":{"percent_off":25}}}]}`, 0, &TrialPrice{Amount: 2999, RegularAmount: 3999, Currency: "usd", Interval: "year"}},
		{"discount id and the redeemed offer", `{` + item + `,"discounts":["di_1"]}`, 25, &TrialPrice{Amount: 2999, RegularAmount: 3999, Currency: "usd", Interval: "year"}},
		{"discount id and no offer", `{` + item + `,"discounts":["di_1"]}`, 0, nil},
		{"legacy object and its id in the list", `{` + item + `,"discount":{"coupon":{"percent_off":25}},"discounts":["di_1"]}`, 25, &TrialPrice{Amount: 2999, RegularAmount: 3999, Currency: "usd", Interval: "year"}},
		{"amount off", `{` + item + `,"discounts":[{"coupon":{"amount_off":500,"currency":"usd"}}]}`, 0, &TrialPrice{Amount: 3499, RegularAmount: 3999, Currency: "usd", Interval: "year"}},
		{"another currency, two seats, monthly", `{"items":{"data":[{"quantity":2,"price":{"unit_amount":499,"currency":"eur","recurring":{"interval":"month"}}}]}}`, 0, &TrialPrice{Amount: 998, Currency: "eur", Interval: "month"}},
		{"no items", `{"discounts":[]}`, 0, nil},
	} {
		got := stripeTrialPriceFromPayload(json.RawMessage(test.payload), test.offer)
		if (got == nil) != (test.want == nil) || (got != nil && *got != *test.want) {
			t.Fatalf("%s: got %+v, want %+v", test.name, got, test.want)
		}
	}
}

// The reminder states the end date and the price: Stripe's charge, with the
// regular price after a discounted first year; a store's plan price at the
// tier in US dollars, and the welcome offer's first year.
func TestTrialEndingTemplateStatesThePrice(t *testing.T) {
	end := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name  string
		store string
		price *TrialPrice
		want  []string
	}{
		{"stripe offer", model.OnboardingStoreStripe, &TrialPrice{Amount: 2999, RegularAmount: 3999, Currency: "usd", Interval: "year"},
			[]string{"we charge your card $29.99 for the first year, then $39.99 a year."}},
		{"stripe regular euro", model.OnboardingStoreStripe, &TrialPrice{Amount: 3999, Currency: "eur", Interval: "year"},
			[]string{"we charge your card 39.99 EUR a year."}},
		{"stripe unknown", model.OnboardingStoreStripe, nil,
			[]string{"we charge your card the price you saw when you started the trial."}},
		{"apple", model.OnboardingStoreApple, &TrialPrice{StoreYearlyUsd: 39.99},
			[]string{"Apple charges the price you saw when you started the trial.", "UR Pro is $39.99 a year in US dollars; Apple charges the price it showed you, in your currency."}},
		{"play offer", model.OnboardingStorePlay, &TrialPrice{StoreYearlyUsd: 39.99, StoreFirstYearUsd: 29.99},
			[]string{"With your welcome offer, the first year is $29.99 in US dollars, then $39.99 a year; Google Play charges the prices it showed you, in your currency."}},
	} {
		_, html, text, err := RenderEmailTemplate(&TrialEndingTemplate{EndTime: end, Store: test.store, Price: test.price})
		if err != nil {
			t.Fatalf("%s: %s", test.name, err)
		}
		flat := strings.Join(strings.Fields(text), " ")
		for _, want := range append(test.want, "December 14, 2026") {
			if !strings.Contains(flat, want) || !strings.Contains(html, want) {
				t.Fatalf("%s: lacks %q:\n%s", test.name, want, text)
			}
		}
	}
}

// A store trial's price: the trial's tier, which its row keeps in place of
// the store country (owner, 2026-12-10: "Rule outcomes only"); the welcome
// offer's first year only when it was redeemed in that store; none when
// nothing names the tier, or pro.yml no longer does.
func TestStoreTrialPrice(t *testing.T) {
	defer model.Testing_SetProPriceTiers(
		model.Testing_ProPriceTier(model.PriceTierStandard, 4.99, 39.99, "US"),
		model.Testing_ProPriceTier("regional", 0.5, 4),
	)()
	store := model.OnboardingStoreApple
	redeemed := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	offer := func(redeemedIn string) *model.OnboardingOffer {
		return &model.OnboardingOffer{Tier: model.PriceTierStandard, PercentOff: 25, RedeemedAt: &redeemed, Store: &redeemedIn}
	}
	for _, test := range []struct {
		name     string
		reminder *storeTrialReminder
		offer    *model.OnboardingOffer
		want     *TrialPrice
	}{
		{"row tier", &storeTrialReminder{Store: store, PriceTier: model.PriceTierStandard}, nil, &TrialPrice{StoreYearlyUsd: 39.99}},
		{"a regional row tier", &storeTrialReminder{Store: store, PriceTier: "regional"}, nil, &TrialPrice{StoreYearlyUsd: 4}},
		{"offer in this store", &storeTrialReminder{Store: store, PriceTier: model.PriceTierStandard}, offer(store), &TrialPrice{StoreYearlyUsd: 39.99, StoreFirstYearUsd: 29.99}},
		{"offer in another store", &storeTrialReminder{Store: store, PriceTier: model.PriceTierStandard}, offer(model.OnboardingStoreStripe), &TrialPrice{StoreYearlyUsd: 39.99}},
		{"nothing names the tier", &storeTrialReminder{Store: store}, nil, nil},
		{"a tier pro.yml no longer names", &storeTrialReminder{Store: store, PriceTier: "retired"}, nil, nil},
	} {
		got := storeTrialPrice(test.reminder, test.offer)
		if (got == nil) != (test.want == nil) || (got != nil && *got != *test.want) {
			t.Fatalf("%s: got %+v, want %+v", test.name, got, test.want)
		}
	}
}
