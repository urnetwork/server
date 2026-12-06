// SPDX-License-Identifier: MPL-2.0

package controller

// The trial emails of the account mailer (owner 2026-11-30 decision 1): the
// reminder before a free trial's first charge, which every paywall promises,
// and the end confirmations after it. Service mail about the network's own
// subscription: it goes whatever the marketing preference.
//
//   - The reminder (trial_ending, service_reminders_controller.go): App Store
//     and Play trials two days before the first charge, found from the store's
//     subscription rows (model.ClassifyTrialWindows) and, as before, from the
//     app's purchase.completed{trial}; Stripe trials three days before, from
//     Stripe's trial_will_end. It states the end date and the price: Stripe's
//     from its subscription, a store's as the plan's price at the network's
//     tier in US dollars, which the store shows in local currency.
//   - The end confirmations, from the same rows, once per trial: trial_converted
//     when a paid window follows the trial (the amount charged, and how to
//     manage or cancel it in the store that bills it), trial_ended when the
//     trial ended with nothing charged (what happens now). A Stripe trial whose
//     first charge failed gets trial_payment_failed from the dunning instead
//     (subscription_stripe_dunning.go), and no trial_ended while the failure is
//     open.
//
// The confirmations are in the reader's language (trial_mail_strings.go), as
// the campaign emails choose it. They go when the existing
// service_reminders.trial_ending switch is on, for the stores
// trial_ending_stores names: no new knob.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
)

// ----- the windows -----

const (
	// how far back the daily task reads subscription rows: a trial (under 27
	// days) ending in the reminder window or ended in the outcome windows
	// started inside it, and so did the payment that converted it
	trialMailRenewalLookback = 45 * day
	// the most rows one run reads
	trialMailRenewalLimit = 50000
	// no second trial_ending message for a network within this: the outbox
	// keeps a finished message a week (accountMessageRetention), so in effect
	// a week
	trialEndingDedupeWindow = 14 * day
)

// ----- the reminder -----

// storeTrialReminder is an App Store or Play trial whose reminder the daily
// task owes.
type storeTrialReminder struct {
	NetworkId server.Id
	Store     string
	StartTime time.Time
	EndTime   time.Time
	PriceTier string
	Country   string
	// the outbox key: one per trial
	Key string
}

// storeTrialRemindersDue are the store trials whose reminder is due in the run
// at `now`: those on `stores` whose free period ends from now to the end of
// the notice day (trialEndingNoticeDays days from today, the days a missed run
// leaves behind included) with no payment yet. A trial is found from the
// store's subscription rows (`renewals`), whatever the app reported, and from
// the app's purchase.completed{trial} (`events`, its trial assumed
// onboarding.TrialLength long) when no row has it yet. One reminder per
// network and store.
func storeTrialRemindersDue(renewals []*model.TrialRenewalRow, events []*model.StoreTrial, stores []string, now time.Time) []*storeTrialReminder {
	today := dayStart(now)
	endTo := today.Add(time.Duration(trialEndingNoticeDays+1) * day)
	type networkStore struct {
		networkId server.Id
		store     string
	}
	seen := map[networkStore]bool{}
	reminders := []*storeTrialReminder{}
	for _, trial := range model.ClassifyTrialWindows(renewals) {
		if trial.Store == model.OnboardingStoreStripe || !slices.Contains(stores, trial.Store) || trial.Paid != nil {
			continue
		}
		if trial.EndTime.Before(now) || !trial.EndTime.Before(endTo) {
			continue
		}
		key := networkStore{trial.NetworkId, trial.Store}
		if seen[key] {
			continue
		}
		seen[key] = true
		reminders = append(reminders, &storeTrialReminder{
			NetworkId: trial.NetworkId,
			Store:     trial.Store,
			StartTime: trial.StartTime,
			EndTime:   trial.EndTime,
			PriceTier: trial.PriceTier,
			Country:   trial.Country,
			Key:       fmt.Sprintf("trial_ending/%s/%s/%d", trial.NetworkId, trial.Store, trial.StartTime.Unix()),
		})
	}
	startedTo := today.Add(time.Duration(trialEndingNoticeDays+1)*day - onboarding.TrialLength)
	startedFrom := startedTo.Add(-day - time.Duration(serviceRemindersCatchUpDays)*day)
	if startedFrom.Before(now.Add(-onboarding.TrialLength)) {
		startedFrom = now.Add(-onboarding.TrialLength)
	}
	for _, trial := range events {
		if trial == nil || !slices.Contains(stores, trial.Store) || trial.StartedAt.Before(startedFrom) || !trial.StartedAt.Before(startedTo) {
			continue
		}
		key := networkStore{trial.NetworkId, trial.Store}
		if seen[key] {
			continue
		}
		seen[key] = true
		reminders = append(reminders, &storeTrialReminder{
			NetworkId: trial.NetworkId,
			Store:     trial.Store,
			StartTime: trial.StartedAt,
			EndTime:   trial.StartedAt.Add(onboarding.TrialLength),
			// the key the event path always used
			Key: fmt.Sprintf("trial_ending/%s/%d", trial.NetworkId, trial.StartedAt.Unix()),
		})
	}
	return reminders
}

// trialEndingRemindersNotNotified are the reminders whose network has no
// trial_ending message in the outbox (`notified`, any key: the event path's,
// the renewal path's, Stripe's), and how many were left out for one.
func trialEndingRemindersNotNotified(reminders []*storeTrialReminder, notified map[server.Id]bool) (queue []*storeTrialReminder, deduplicated int) {
	queue = []*storeTrialReminder{}
	for _, reminder := range reminders {
		if notified[reminder.NetworkId] {
			deduplicated++
			continue
		}
		queue = append(queue, reminder)
	}
	return
}

// TrialPrice is what a trial's first charge takes, as the reminder states it
// (TrialEndingTemplate): Stripe's from its subscription, in the subscription's
// currency; a store's as the plan's US dollar price at the network's tier,
// which the store shows in local currency.
type TrialPrice struct {
	// Stripe: the first charge in the currency's minor unit, and its code
	Amount   int64  `json:"amount,omitempty"`
	Currency string `json:"currency,omitempty"`
	// Stripe: the regular charge when the first is discounted (the welcome
	// offer's first year)
	RegularAmount int64 `json:"regular_amount,omitempty"`
	// Stripe: year or month
	Interval string `json:"interval,omitempty"`
	// App Store and Play: the yearly plan at the network's tier in US
	// dollars, and the first year's when the welcome offer was redeemed in
	// that store
	StoreYearlyUsd    float64 `json:"store_yearly_usd,omitempty"`
	StoreFirstYearUsd float64 `json:"store_first_year_usd,omitempty"`
}

// The shapes of a Stripe subscription's price and discounts that
// customer.subscription.trial_will_end carries. A discount names its coupon
// as `coupon` (older API versions) or `source.coupon`, expanded or as an id.
type stripeTrialWillEndPricing struct {
	Items struct {
		Data []struct {
			Quantity int64 `json:"quantity"`
			Price    struct {
				UnitAmount int64  `json:"unit_amount"`
				Currency   string `json:"currency"`
				Recurring  *struct {
					Interval string `json:"interval"`
				} `json:"recurring"`
			} `json:"price"`
		} `json:"data"`
	} `json:"items"`
	Discount  json.RawMessage `json:"discount"`
	Discounts json.RawMessage `json:"discounts"`
}

type stripeTrialCoupon struct {
	PercentOff float64 `json:"percent_off"`
	AmountOff  int64   `json:"amount_off"`
	Currency   string  `json:"currency"`
}

// stripeTrialDiscountCoupon reads one discount's coupon: an expanded coupon
// (ok), or an id or nothing readable (named: a coupon applies, unknown).
func stripeTrialDiscountCoupon(raw json.RawMessage) (coupon *stripeTrialCoupon, named bool) {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	if raw[0] == '"' {
		// a discount id, not expanded
		return nil, true
	}
	var discount struct {
		Coupon json.RawMessage `json:"coupon"`
		Source *struct {
			Coupon json.RawMessage `json:"coupon"`
		} `json:"source"`
	}
	if err := json.Unmarshal(raw, &discount); err != nil {
		return nil, true
	}
	couponRaw := discount.Coupon
	if len(couponRaw) == 0 && discount.Source != nil {
		couponRaw = discount.Source.Coupon
	}
	couponRaw = json.RawMessage(strings.TrimSpace(string(couponRaw)))
	if len(couponRaw) == 0 || couponRaw[0] != '{' {
		return nil, true
	}
	var parsed stripeTrialCoupon
	if err := json.Unmarshal(couponRaw, &parsed); err != nil {
		return nil, true
	}
	return &parsed, true
}

// stripeTrialPriceFromPayload is the first charge of the trialing
// subscription in a trial_will_end payload: its items' price, less the
// discount its first invoice takes. A discount the payload names without its
// coupon (an id, not expanded) is the welcome offer's `offerPercentOff` when
// the network redeemed the offer in Stripe (the only coupon a trial carries),
// else unknown, and then no price is stated. nil when no price is readable.
func stripeTrialPriceFromPayload(object json.RawMessage, offerPercentOff int) *TrialPrice {
	var pricing stripeTrialWillEndPricing
	if err := json.Unmarshal(object, &pricing); err != nil {
		return nil
	}
	regular := int64(0)
	currency := ""
	interval := ""
	for _, item := range pricing.Items.Data {
		if item.Price.UnitAmount <= 0 {
			continue
		}
		if currency != "" && !strings.EqualFold(currency, item.Price.Currency) {
			return nil
		}
		currency = strings.ToLower(item.Price.Currency)
		quantity := max(item.Quantity, 1)
		regular += item.Price.UnitAmount * quantity
		if item.Price.Recurring != nil && interval == "" {
			interval = item.Price.Recurring.Interval
		}
	}
	if regular <= 0 || currency == "" {
		return nil
	}
	if interval != "month" {
		interval = "year"
	}
	// the API versions that carry both list the legacy `discount`'s id in
	// `discounts` too: an expanded legacy discount stands for the list
	discounts := []json.RawMessage{}
	if coupon, _ := stripeTrialDiscountCoupon(pricing.Discount); coupon != nil {
		discounts = append(discounts, pricing.Discount)
	} else {
		var list []json.RawMessage
		if err := json.Unmarshal(pricing.Discounts, &list); err == nil {
			discounts = append(discounts, list...)
		}
		if _, named := stripeTrialDiscountCoupon(pricing.Discount); named && len(discounts) == 0 {
			discounts = append(discounts, pricing.Discount)
		}
	}
	amount := regular
	for _, raw := range discounts {
		coupon, named := stripeTrialDiscountCoupon(raw)
		switch {
		case coupon != nil && 0 < coupon.PercentOff:
			amount -= int64(math.Round(float64(amount) * coupon.PercentOff / 100))
		case coupon != nil && 0 < coupon.AmountOff && strings.EqualFold(coupon.Currency, currency):
			amount -= coupon.AmountOff
		case coupon == nil && named && 0 < offerPercentOff:
			amount -= int64(math.Round(float64(amount) * float64(offerPercentOff) / 100))
		case coupon == nil && named:
			// a coupon applies and nothing says how much
			return nil
		}
	}
	amount = max(amount, 0)
	price := &TrialPrice{Amount: amount, Currency: currency, Interval: interval}
	if amount < regular {
		price.RegularAmount = regular
	}
	return price
}

// stripeTrialEndingPrice is the reminder's price for a trial_will_end payload,
// reading the network's welcome offer for a discount the payload names
// without its coupon.
func stripeTrialEndingPrice(ctx context.Context, object json.RawMessage, networkId server.Id) *TrialPrice {
	offerPercentOff := 0
	if offer := model.GetOnboardingOffer(ctx, networkId); offer != nil && offer.RedeemedAt != nil && offer.Store != nil && *offer.Store == model.OnboardingStoreStripe {
		offerPercentOff = offer.PercentOff
	}
	return stripeTrialPriceFromPayload(object, offerPercentOff)
}

// storeTrialPrice is a store trial's price: the yearly plan at the trial's
// tier (its row's, else its store country's) in US dollars, and the first
// year's when the network redeemed the welcome offer in the trial's store. nil
// when neither the tier nor the country is known.
func storeTrialPrice(reminder *storeTrialReminder, offer *model.OnboardingOffer) *TrialPrice {
	pro := model.Pro()
	var tier *model.ProPriceTier
	if reminder.PriceTier != "" {
		tier = pro.PriceTierByName(reminder.PriceTier)
	}
	if tier == nil && model.NormalizeCountryCode(reminder.Country) != "" {
		tier = pro.PriceTierForCountry(reminder.Country)
	}
	if tier == nil || tier.YearlyUsd <= 0 {
		return nil
	}
	price := &TrialPrice{StoreYearlyUsd: tier.YearlyUsd}
	if offer != nil && offer.RedeemedAt != nil && offer.Store != nil && *offer.Store == reminder.Store && 0 < offer.PercentOff && offer.PercentOff < 100 {
		regular := tier.YearlyUsd
		if offerTier := pro.PriceTierByName(offer.Tier); offerTier != nil && 0 < offerTier.YearlyUsd {
			regular = offerTier.YearlyUsd
		}
		price.StoreYearlyUsd = regular
		price.StoreFirstYearUsd = math.Round(regular*float64(100-offer.PercentOff)) / 100
	}
	return price
}

func trialMailUsd(usd float64) string {
	return fmt.Sprintf("$%.2f", usd)
}

// ----- the daily task -----

// runTrialMail queues the day's trial emails: the App Store and Play
// reminders and every store's end confirmations (ServiceReminders, 03:00
// UTC). With send false it only counts.
func runTrialMail(ctx context.Context, cfg model.ReengagementServiceRemindersConfig, now time.Time, send bool, result *ServiceRemindersResult) {
	stores := cfg.EffectiveTrialEndingStores()
	rows := model.ListTrialRenewalRows(
		ctx,
		[]string{model.SubscriptionMarketApple, model.SubscriptionMarketGoogle, model.SubscriptionMarketStripe},
		now.Add(-trialMailRenewalLookback),
		now,
		trialMailRenewalLimit,
	)
	if trialMailRenewalLimit <= len(rows) {
		glog.Warningf("[service_reminders]trial mail read %d subscription rows, the limit; the newest are left for the next run\n", len(rows))
	}

	// the reminders: Stripe's come from trial_will_end
	// (stripeHandleSubscriptionTrialWillEnd), not from here
	reminderStores := clientRecordedTrialStores(stores)
	today := dayStart(now)
	startedTo := today.Add(time.Duration(trialEndingNoticeDays+1)*day - onboarding.TrialLength)
	startedFrom := startedTo.Add(-day - time.Duration(serviceRemindersCatchUpDays)*day)
	events := model.ListOpenStoreTrialsStarted(ctx, startedFrom, startedTo, reminderStores, 5000)
	reminders := storeTrialRemindersDue(rows, events, reminderStores, now)
	reminderNetworkIds := []server.Id{}
	for _, reminder := range reminders {
		reminderNetworkIds = append(reminderNetworkIds, reminder.NetworkId)
	}
	notified := model.NetworksWithAccountMessageSince(ctx, (&TrialEndingTemplate{}).Name(), reminderNetworkIds, now.Add(-trialEndingDedupeWindow))
	queue, deduplicated := trialEndingRemindersNotNotified(reminders, notified)
	result.TrialEndingDeduplicated += deduplicated
	for _, reminder := range queue {
		if !send {
			result.TrialEnding++
			continue
		}
		template := &TrialEndingTemplate{
			EndTime: reminder.EndTime,
			Store:   reminder.Store,
			Price:   storeTrialPrice(reminder, model.GetOnboardingOffer(ctx, reminder.NetworkId)),
		}
		if addServiceReminder(ctx, reminder.NetworkId, reminder.Key, template) {
			result.TrialEnding++
		}
	}

	// the end confirmations (trial_mail_confirmations.go)
	runTrialConfirmations(ctx, rows, stores, now, send, result)
}
