// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/reengagement"
)

// The in-app welcome offer's country rule (welcomeOfferCountryAllowed) is the
// offer emails' rule, onboarding.MailPolicy.OfferAllowed, over the outcomes a
// network kept in place of its country (owner 2026-12-21, "Skip those four
// in-app"). Under the policy's lists, which config main repeats: no offer for
// Iran, Cuba, North Korea or Syria, and none for an unknown country; every
// other country is allowed, the countries that get no marketing mail (China,
// Russia) included.
func TestWelcomeOfferCountryRuleRefusesTheFourAndAnUnknownCountry(t *testing.T) {
	policy := onboarding.DefaultMailPolicy()
	for _, country := range []string{"IR", "CU", "KP", "SY", "ir", " sy "} {
		if policy.OfferAllowed(policy.Outcomes(country)) {
			t.Errorf("%q: offer allowed, want refused", country)
		}
	}
	for _, country := range []string{"US", "DE", "GB", "CA", "BR", "IN", "UA", "CN", "RU"} {
		if !policy.OfferAllowed(policy.Outcomes(country)) {
			t.Errorf("%q: offer refused, want allowed", country)
		}
	}
	// an unknown country keeps no outcomes, which the rule reads as its
	// strictest case
	connect.AssertEqual(t, (*onboarding.MailOutcomes)(nil), policy.Outcomes(""))
	connect.AssertEqual(t, false, policy.OfferAllowed(nil))
}

// The outcomes the rule reads: the sign-up row's when it kept them, else the
// App Store's, Google Play's, then the Stripe card's, as the re-engagement
// context reads them; none known is nil, which the rule refuses.
func TestResolveKeptOutcomesTakesTheSignupRowThenEachPurchase(t *testing.T) {
	policy := onboarding.DefaultMailPolicy()
	row := func(country string) *model.NetworkOnboarding {
		return &model.NetworkOnboarding{Outcomes: policy.Outcomes(country), PriceTier: "synthetic-row-" + country}
	}
	purchase := func(country string) *model.PurchaseOutcomes {
		return &model.PurchaseOutcomes{Outcomes: policy.Outcomes(country), PriceTier: "synthetic-purchase-" + country}
	}
	for _, c := range []struct {
		name     string
		onb      *model.NetworkOnboarding
		appStore *model.PurchaseOutcomes
		play     *model.PurchaseOutcomes
		stripe   *model.PurchaseOutcomes
		tier     string
		source   string
		allowed  bool
	}{
		{name: "a refused sign-up row over allowed purchases", onb: row("IR"), appStore: purchase("US"), play: purchase("US"), stripe: purchase("US"), tier: "synthetic-row-IR", source: reengagement.ContextSourceOnboarding, allowed: false},
		{name: "an allowed sign-up row over refused purchases", onb: row("US"), appStore: purchase("SY"), play: purchase("SY"), stripe: purchase("SY"), tier: "synthetic-row-US", source: reengagement.ContextSourceOnboarding, allowed: true},
		{name: "an unknown sign-up country, the App Store first", onb: row(""), appStore: purchase("CU"), play: purchase("US"), stripe: purchase("US"), tier: "synthetic-purchase-CU", source: reengagement.ContextSourceAppStore, allowed: false},
		{name: "no sign-up row, Google Play", play: purchase("KP"), stripe: purchase("US"), tier: "synthetic-purchase-KP", source: reengagement.ContextSourcePlay, allowed: false},
		{name: "no sign-up row, the Stripe card", stripe: purchase("DE"), tier: "synthetic-purchase-DE", source: reengagement.ContextSourceStripe, allowed: true},
		{name: "an unknown sign-up country and no purchase", onb: row(""), tier: "", source: "", allowed: false},
		{name: "nothing at all", tier: "", source: "", allowed: false},
	} {
		outcomes, tier, source := resolveKeptOutcomes(c.onb, c.appStore, c.play, c.stripe)
		if tier != c.tier || source != c.source {
			t.Errorf("%s: tier %q from %q, want %q from %q", c.name, tier, source, c.tier, c.source)
		}
		if allowed := policy.OfferAllowed(outcomes); allowed != c.allowed {
			t.Errorf("%s: offer allowed %t, want %t", c.name, allowed, c.allowed)
		}
	}
}
