// SPDX-License-Identifier: MPL-2.0

package model

// What the mail programs keep of a reader's country: the mail policy's
// outcomes for it (onboarding.MailOutcomes) and the price tier it resolves
// to, never the country or a time zone (owner, 2026-12-10: "Rule outcomes
// only"; server mail_policy_outcomes_schema.go). A sign-up's are read once,
// from the sign-up address's country (network_onboarding); a re-engagement
// episode keeps a copy (network_reengagement); a product-updates opt-in keeps
// whether its address's country gets no marketing
// (network_product_updates_email).
//
// A row keeps its outcomes as three nullable flags, NULL together when the
// country was unknown, which every rule reads as its strictest case, and its
// tier as a nullable name.
//
// The release before kept the country and the zone, and while it runs beside
// this one it still writes them, with no outcomes. Such a row is read from its
// country until server.ReplaceKeptMailCountries replaces it
// (legacyMailOutcomes), so it is mailed as the policy says in the meantime.

import (
	"github.com/urnetwork/server/v2026/onboarding"
)

// The outcome columns' values for a row: NULL for an unknown country.
func mailOutcomeNoMarketing(o *onboarding.MailOutcomes) *bool {
	if o == nil {
		return nil
	}
	value := o.NoMarketing
	return &value
}

func mailOutcomeNoOffer(o *onboarding.MailOutcomes) *bool {
	if o == nil {
		return nil
	}
	value := o.NoOffer
	return &value
}

func mailOutcomeEvidenceNeeded(o *onboarding.MailOutcomes) *bool {
	if o == nil {
		return nil
	}
	value := o.EvidenceNeeded
	return &value
}

// The outcomes a row's three columns keep, nil unless all three are set.
func mailOutcomesFromColumns(noMarketing *bool, noOffer *bool, evidenceNeeded *bool) *onboarding.MailOutcomes {
	if noMarketing == nil || noOffer == nil || evidenceNeeded == nil {
		return nil
	}
	return &onboarding.MailOutcomes{
		NoMarketing:    *noMarketing,
		NoOffer:        *noOffer,
		EvidenceNeeded: *evidenceNeeded,
	}
}

// KeptPriceTier is the tier a row kept by name: the default tier when it kept
// none (its country was unknown) or pro.yml no longer names it, as the price
// for an unknown country always was.
func KeptPriceTier(name string) *ProPriceTier {
	if name != "" {
		if tier := Pro().PriceTierByName(name); tier != nil {
			return tier
		}
	}
	return Pro().DefaultPriceTier()
}

// The price tier column's value: NULL for none.
func nullablePriceTier(tier string) *string {
	if tier == "" {
		return nil
	}
	return &tier
}

// MailOutcomesForCountry are the mail policy's outcomes and the price tier for
// a country, under the configured policy and tiers: what a sign-up keeps for
// its address's country, and an episode for a purchase's. nil and "" for an
// unknown country. The country itself is not kept.
func MailOutcomesForCountry(country string) (*onboarding.MailOutcomes, string) {
	code := NormalizeCountryCode(country)
	if code == "" {
		return nil, ""
	}
	return Onboarding().MailPolicy().Outcomes(code), Pro().PriceTierForCountry(code).Name
}

// The outcomes and tier of a row that has none and kept a country
// (legacyCountry): one the release before wrote. Read from the country, so
// the row is mailed as the policy says until its country is replaced. What
// the row has is kept.
func legacyMailOutcomes(outcomes *onboarding.MailOutcomes, tier string, legacyCountry string) (*onboarding.MailOutcomes, string) {
	if outcomes != nil && tier != "" {
		return outcomes, tier
	}
	legacyOutcomes, legacyTier := MailOutcomesForCountry(legacyCountry)
	if outcomes == nil {
		outcomes = legacyOutcomes
	}
	if tier == "" {
		tier = legacyTier
	}
	return outcomes, tier
}
