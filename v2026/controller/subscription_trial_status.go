package controller

// The free trial's status on GET /subscription/details (owner, 2026-11-30:
// "Emails + in-app status + reminder").
//
// Every app shows, while a network is in a store's free trial, when the trial
// ends and what the store charges then, and reminds the customer two days
// before (the sdk's SubscriptionState). The paywall promises that reminder,
// and the server's email reaches few store trials. This file reads the trial
// from the store answers the details already ask for, so it costs no more
// store calls:
//
//   - Stripe: a trialing subscription's trial_end. The first period costs the
//     item's price, with the welcome offer's discount when the subscription
//     was started with it (metadata onboarding_offer, as the payment sheet
//     shows it: model.Onboarding().OfferPriceUsd).
//   - App Store: the latest entitled transaction is an introductory free
//     trial (offerType 1, offerDiscountType FREE_TRIAL); it ends at
//     expiresDate, and the renewal info's renewalPrice and currency are what
//     Apple charges then.
//   - Google Play: a line item in its offer's free trial phase (offerPhase
//     freeTrial); it ends at expiryTime, and the plan's recurringPrice is what
//     Play charges then, unless the purchase was made under the welcome offer,
//     whose first year has an introductory price Play does not report: then
//     the price is left out.
//
// A trial whose end has passed is no trial. A price the store did not give is
// left out, never guessed; the apps then say the plan renews without the
// amount.

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

// A free trial (SubscriptionDetail.Trial).
type SubscriptionTrial struct {
	// when the free period ends: the store charges Price then, unless the
	// entry's auto_renew is off
	EndTime time.Time `json:"end_time"`
	// what the store charges at EndTime for the first period, when it said;
	// nil when it did not
	Price *SubscriptionPrice `json:"price,omitempty"`
}

// An amount of money, exactly.
type SubscriptionPrice struct {
	// the amount in millionths of the currency's unit (39.99 is 39990000)
	AmountMicros int64 `json:"amount_micros"`
	// ISO 4217, upper case
	Currency string `json:"currency"`
}

// The currencies Stripe counts in thousandths (stripeZeroDecimalCurrencies
// counts in whole units).
var stripeThreeDecimalCurrencies = map[string]bool{
	"bhd": true, "jod": true, "kwd": true, "omr": true, "tnd": true,
}

// A Stripe amount, in the currency's smallest unit, as a price; nil for none.
func stripeAmountPrice(amount int64, currency string) *SubscriptionPrice {
	code := strings.ToLower(strings.TrimSpace(currency))
	if amount <= 0 || len(code) != 3 {
		return nil
	}
	micros := amount * 10_000
	switch {
	case stripeZeroDecimalCurrencies[code]:
		micros = amount * 1_000_000
	case stripeThreeDecimalCurrencies[code]:
		micros = amount * 1_000
	}
	return &SubscriptionPrice{AmountMicros: micros, Currency: strings.ToUpper(code)}
}

// stripeSubscriptionTrial is a trialing subscription's free trial, nil for
// none (days paid ahead are none): its end, and the price of the first period,
// with the welcome offer's discount when the subscription was started with it.
func stripeSubscriptionTrial(sub *stripeCustomerSubscription, now time.Time) *SubscriptionTrial {
	if sub.Status != "trialing" || sub.TrialEnd <= 0 || stripePaidAheadInvoice(sub.Metadata, sub.TrialEnd) != "" {
		return nil
	}
	end := time.Unix(sub.TrialEnd, 0).UTC()
	if !now.Before(end) {
		return nil
	}
	trial := &SubscriptionTrial{EndTime: end}
	for _, item := range sub.Items.Data {
		price := stripeAmountPrice(item.Price.UnitAmount, item.Price.Currency)
		if price == nil {
			continue
		}
		if sub.Metadata[stripeMetadataOnboardingOffer] == "1" && price.Currency == "USD" {
			// the welcome offer's first year, as the payment sheet shows it
			offerUsd := model.Onboarding().OfferPriceUsd(float64(item.Price.UnitAmount) / 100)
			price.AmountMicros = int64(math.Round(offerUsd * 1_000_000))
		}
		trial.Price = price
		break
	}
	return trial
}

// The App Store's discount type of a free trial (of an
// appleOfferTypeIntroductory offer).
const appleOfferDiscountTypeFreeTrial = "FREE_TRIAL"

// appleSubscriptionTrial is the free trial of an entitled App Store
// subscription, from its latest transaction's and its renewal info's decoded
// payloads (either nil when absent); nil when the transaction is not an
// introductory free trial, or it has ended.
func appleSubscriptionTrial(transactionClaims map[string]any, renewalClaims map[string]any, now time.Time) *SubscriptionTrial {
	if transactionClaims == nil {
		return nil
	}
	offerType, _ := transactionClaims["offerType"].(float64)
	if int(offerType) != appleOfferTypeIntroductory {
		return nil
	}
	discountType, _ := appleControllerStringClaim(transactionClaims, "offerDiscountType")
	switch {
	case discountType == appleOfferDiscountTypeFreeTrial:
	case discountType == "":
		// a payload from before the discount type: an introductory offer that
		// took no money is the free trial
		if price, ok := transactionClaims["price"].(float64); ok && 0 < price {
			return nil
		}
	default:
		// an introductory price that is paid, not free
		return nil
	}
	expires, ok := transactionClaims["expiresDate"].(float64)
	if !ok || expires <= 0 {
		return nil
	}
	end := time.UnixMilli(int64(expires)).UTC()
	if !now.Before(end) {
		return nil
	}
	trial := &SubscriptionTrial{EndTime: end}
	if renewalClaims != nil {
		renewalPrice, _ := renewalClaims["renewalPrice"].(float64)
		currency, _ := appleControllerStringClaim(renewalClaims, "currency")
		currency = strings.ToUpper(strings.TrimSpace(currency))
		if 0 < renewalPrice && len(currency) == 3 {
			// milliunits
			trial.Price = &SubscriptionPrice{AmountMicros: int64(renewalPrice) * 1_000, Currency: currency}
		}
	}
	return trial
}

// playSubscriptionTrial is the free trial of an active Play purchase: a line
// item in its offer's free trial phase that has not expired. The plan's
// recurring price is what Play charges at its end, unless the purchase was
// made under the welcome offer, whose introductory price Play does not report.
// nil for none.
func playSubscriptionTrial(sub *PlaySubscription, now time.Time) *SubscriptionTrial {
	for _, item := range sub.LineItems {
		if item == nil || !item.OfferPhase.freeTrial() {
			continue
		}
		end, err := item.ParseExpiryTime()
		if err != nil || !now.Before(end) {
			continue
		}
		trial := &SubscriptionTrial{EndTime: end.UTC()}
		if tag := model.Onboarding().Offer.PlayOfferTag; tag == "" || !sub.HasOfferTag(tag) {
			trial.Price = playRecurringPrice(item)
		}
		return trial
	}
	return nil
}

// The plan's recurring price Play reports on a line item (a Money:
// currencyCode, units as a decimal string, nanos), nil when it reports none.
func playRecurringPrice(item *PlaySubscriptionPurchaseLineItem) *SubscriptionPrice {
	if item.AutoRenewingPlan == nil || len(item.AutoRenewingPlan.RecurringPrice) == 0 {
		return nil
	}
	var money struct {
		CurrencyCode string          `json:"currencyCode"`
		Units        json.RawMessage `json:"units"`
		Nanos        int64           `json:"nanos"`
	}
	if json.Unmarshal(item.AutoRenewingPlan.RecurringPrice, &money) != nil {
		return nil
	}
	currency := strings.ToUpper(strings.TrimSpace(money.CurrencyCode))
	if len(currency) != 3 || money.Nanos < 0 || 1_000_000_000 <= money.Nanos {
		return nil
	}
	unitsText := strings.Trim(string(money.Units), `"`)
	if unitsText == "" {
		unitsText = "0"
	}
	units, err := strconv.ParseInt(unitsText, 10, 64)
	if err != nil || units < 0 || math.MaxInt64/1_000_000 <= units {
		return nil
	}
	micros := units*1_000_000 + money.Nanos/1_000
	if micros <= 0 {
		return nil
	}
	return &SubscriptionPrice{AmountMicros: micros, Currency: currency}
}
