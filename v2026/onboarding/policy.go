// SPDX-License-Identifier: MPL-2.0

package onboarding

// Who the campaign emails may go to, by the policy's outcomes for the
// reader's country and by the evidence behind the product-updates preference
// (mmm/onboarding/REVIEW.md finding 12, mmm/reengagement/PLAN.md "Audiences"
// and RESEARCH.md §5), and which networks the product-updates lists leave out.
// Pure: the controllers pass the facts and the configured lists, so every rule
// has a unit test. The lists are data in onboarding.yml `policy`, and these
// are only the defaults.
//
// A network keeps the policy's outcomes, never the country (owner,
// 2026-12-10: "Rule outcomes only"): the lists are read once, at sign-up,
// against the sign-up address's country (Outcomes), and every later mail
// reads the outcomes kept then.

import (
	"slices"
	"strings"
)

// How a network's product-updates preference came to be what it is
// (account_preferences.product_updates_source).
const (
	// a sign-up whose form showed the "Periodic product updates" switch: the
	// create request carried the field
	ConsentSourceSignupSwitch = "signup_switch"
	// a sign-up from a client that never showed the switch: the server's default
	ConsentSourceSignupDefault = "signup_default"
	// the user changed it in settings
	ConsentSourceSettings = "settings"
	// an unsubscribe link or a mailbox's one-click unsubscribe
	ConsentSourceUnsubscribe = "unsubscribe"
	// an explicit opt-in (a control that starts off)
	ConsentSourceOptIn = "opt_in"
	// recorded before the source was tracked
	ConsentSourceUnknown = ""
)

// What a mail is for. The rules are the same for every purpose since Canada
// joined the evidence countries (owner, 2026-12-10); the purpose is kept for
// the callers and for a rule that may differ by it again.
const (
	PurposeOnboarding   = "onboarding"
	PurposeReengagement = "reengagement"
	PurposeWinback      = "winback"
	// the offer to keep Pro when a gift year ends
	// (controller/service_reminders_controller.go)
	PurposeGiftEnding = "gift_ending"
)

// Policy exit reasons (recorded as campaign exits). A row an earlier release
// exited may name canada_consent, Canada's implied-consent rule before Canada
// joined the evidence countries.
const (
	ExitCountryNoMarketing = "country_no_marketing"
	ExitConsentEvidence    = "consent_evidence"
)

// MailPolicy is the configured rule set.
type MailPolicy struct {
	// countries that get no marketing mail at all, ISO 3166-1 alpha-2: no
	// campaign mail (explicit-consent regimes, advertising bans, sanctions),
	// and no place on the product-updates lists (NoMarketing). Service and
	// account mail is not marketing and never reads this.
	NoMarketingCountries []string
	// countries that never get an offer (prices, discounts) by email
	NoOfferCountries []string
	// countries where mail needs evidence that the reader saw the opt-out at
	// collection or chose to receive it (EU/EEA/UK soft opt-in, and Canada)
	EvidenceCountries []string
	// treat an unknown country as an evidence country (the strictest reading)
	EvidenceWhenCountryUnknown bool
}

// Defaults, used when onboarding.yml has no `policy` block. Read through
// DefaultMailPolicy, which copies them.
var (
	// China (consent and an "AD" subject prefix), Russia (prior consent;
	// advertising VPNs is banned since 2025-09-01), and the sanctioned
	// countries Iran, Cuba, North Korea and Syria (owner, 2026-11-13; config
	// main lists the same). Crimea and the occupied Donetsk and Luhansk
	// regions are sanctioned too, but a country code cannot tell them apart
	// from the rest of Ukraine (or Russia), so no entry here covers them.
	DefaultNoMarketingCountries = []string{"CN", "RU", "IR", "CU", "KP", "SY"}
	DefaultNoOfferCountries     = []string{"IR", "CU", "KP", "SY"}
	// the EU, the EEA, the United Kingdom, Switzerland, and Canada, whose
	// implied-consent windows (CASL) the policy no longer reads (owner,
	// 2026-12-10: Canada joins the consent-evidence group)
	DefaultEvidenceCountries = []string{
		"AT", "BE", "BG", "HR", "CY", "CZ", "DK", "EE", "FI", "FR", "DE", "GR", "HU", "IE",
		"IT", "LV", "LT", "LU", "MT", "NL", "PL", "PT", "RO", "SK", "SI", "ES", "SE",
		"IS", "LI", "NO", "GB", "CH", "CA",
	}
)

// DefaultMailPolicy is the rule set without configuration. Each call returns
// its own copy of the lists.
func DefaultMailPolicy() MailPolicy {
	return MailPolicy{
		NoMarketingCountries:       slices.Clone(DefaultNoMarketingCountries),
		NoOfferCountries:           slices.Clone(DefaultNoOfferCountries),
		EvidenceCountries:          slices.Clone(DefaultEvidenceCountries),
		EvidenceWhenCountryUnknown: true,
	}
}

// MailOutcomes are the policy's outcomes for a reader's country: what a
// network keeps in place of the country (owner, 2026-12-10: "Rule outcomes
// only"), read from the sign-up address's country once, at sign-up. A value
// shared by many countries, never the country itself.
type MailOutcomes struct {
	// no marketing mail at all (NoMarketingCountries)
	NoMarketing bool
	// no offer by email (NoOfferCountries)
	NoOffer bool
	// mail needs evidence that the reader saw the opt-out or chose to receive
	// it (EvidenceCountries)
	EvidenceNeeded bool
}

// Outcomes are the policy's outcomes for a country, nil for an unknown one:
// each rule reads nil as its strictest case (EvidenceWhenCountryUnknown, no
// offer), and an unknown country is no no-marketing country.
func (p MailPolicy) Outcomes(country string) *MailOutcomes {
	country = normalizeCountry(country)
	if country == "" {
		return nil
	}
	return &MailOutcomes{
		NoMarketing:    containsCountry(p.NoMarketingCountries, country),
		NoOffer:        containsCountry(p.NoOfferCountries, country),
		EvidenceNeeded: containsCountry(p.EvidenceCountries, country),
	}
}

// MailFacts are the facts the policy reads for one network and send.
type MailFacts struct {
	// the outcomes the network keeps, nil when its country was unknown
	Outcomes      *MailOutcomes
	ConsentSource string
}

func normalizeCountry(country string) string {
	return strings.ToUpper(strings.TrimSpace(country))
}

func containsCountry(list []string, country string) bool {
	if country == "" {
		return false
	}
	for _, c := range list {
		if normalizeCountry(c) == country {
			return true
		}
	}
	return false
}

// HasConsentEvidence reports whether the preference was set where the reader
// saw it: the sign-up switch, settings, or an explicit opt-in.
func HasConsentEvidence(source string) bool {
	switch source {
	case ConsentSourceSignupSwitch, ConsentSourceSettings, ConsentSourceOptIn:
		return true
	default:
		return false
	}
}

// NoMarketing reports whether the outcomes keep the network from all
// marketing mail: no campaign mail (Exit) and no place on the product-updates
// lists. An unknown country (nil) is not one of them.
func (p MailPolicy) NoMarketing(o *MailOutcomes) bool {
	return o != nil && o.NoMarketing
}

// NoMarketingCountryCodes are the NoMarketingCountries the way a stored code
// compares with them: trimmed, upper case, once each, blanks dropped. The
// product-updates queries read a row the release before wrote, which keeps a
// country and no outcomes, by them.
func (p MailPolicy) NoMarketingCountryCodes() []string {
	codes := []string{}
	for _, country := range p.NoMarketingCountries {
		if code := normalizeCountry(country); code != "" && !slices.Contains(codes, code) {
			codes = append(codes, code)
		}
	}
	return codes
}

// Exit is the policy's exit reason for a campaign mail, or "" when it may go.
// It does not look at the product-updates value itself (the campaigns check
// that first). The rules are the same for every purpose.
func (p MailPolicy) Exit(purpose string, f MailFacts) string {
	if p.NoMarketing(f.Outcomes) {
		return ExitCountryNoMarketing
	}
	needsEvidence := (f.Outcomes != nil && f.Outcomes.EvidenceNeeded) || (f.Outcomes == nil && p.EvidenceWhenCountryUnknown)
	if needsEvidence && !HasConsentEvidence(f.ConsentSource) {
		return ExitConsentEvidence
	}
	return ""
}

// OfferAllowed reports whether a mail may carry an offer (a price or a
// discount) under the outcomes. An unknown country (nil) may not.
func (p MailPolicy) OfferAllowed(o *MailOutcomes) bool {
	return o != nil && !o.NoOffer
}
