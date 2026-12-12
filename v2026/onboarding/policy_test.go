// SPDX-License-Identifier: MPL-2.0

package onboarding

import (
	"slices"
	"testing"
)

// The outcomes a sign-up keeps in place of its country (owner, 2026-12-10:
// "Rule outcomes only"), one per rule: a no-marketing country, a no-offer
// country, an evidence country, Canada among them, a country with none, and
// an unknown country, which keeps no outcomes.
func TestMailPolicyOutcomes(t *testing.T) {
	p := DefaultMailPolicy()
	cases := []struct {
		country string
		want    *MailOutcomes
	}{
		{"CN", &MailOutcomes{NoMarketing: true}},
		{"RU", &MailOutcomes{NoMarketing: true}},
		{"IR", &MailOutcomes{NoMarketing: true, NoOffer: true}},
		{" sy ", &MailOutcomes{NoMarketing: true, NoOffer: true}},
		{"DE", &MailOutcomes{EvidenceNeeded: true}},
		{"gb", &MailOutcomes{EvidenceNeeded: true}},
		{"CA", &MailOutcomes{EvidenceNeeded: true}},
		{"US", &MailOutcomes{}},
		{"BR", &MailOutcomes{}},
		{"", nil},
		{"  ", nil},
	}
	for _, c := range cases {
		got := p.Outcomes(c.country)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%q: outcomes %+v, want %+v", c.country, got, c.want)
		}
	}
	// configured lists replace the defaults
	q := MailPolicy{NoMarketingCountries: []string{"FR"}, NoOfferCountries: []string{"BR"}, EvidenceCountries: []string{"JP"}}
	if o := q.Outcomes("fr"); o == nil || !o.NoMarketing || o.NoOffer || o.EvidenceNeeded {
		t.Errorf("configured no-marketing list: %+v", o)
	}
	if o := q.Outcomes("BR"); o == nil || o.NoMarketing || !o.NoOffer || o.EvidenceNeeded {
		t.Errorf("configured no-offer list: %+v", o)
	}
	if o := q.Outcomes("JP"); o == nil || o.NoMarketing || o.NoOffer || !o.EvidenceNeeded {
		t.Errorf("configured evidence list: %+v", o)
	}
	if o := q.Outcomes("CA"); o == nil || *o != (MailOutcomes{}) {
		t.Errorf("a configured evidence list without Canada: %+v", o)
	}
}

// What a mail's exit reads is the kept outcomes: a no-marketing network gets
// no marketing mail of any purpose, whatever its consent; a network whose
// outcomes need evidence, or whose country was unknown, gets mail only with
// evidence; any other gets it.
func TestMailPolicyExitReadsTheOutcomes(t *testing.T) {
	p := DefaultMailPolicy()
	noMarketing := &MailOutcomes{NoMarketing: true, NoOffer: true}
	evidence := &MailOutcomes{EvidenceNeeded: true}
	none := &MailOutcomes{}
	cases := []struct {
		name    string
		purpose string
		facts   MailFacts
		want    string
	}{
		{"none, default", PurposeOnboarding, MailFacts{Outcomes: none, ConsentSource: ConsentSourceSignupDefault}, ""},
		{"none, unknown source", PurposeReengagement, MailFacts{Outcomes: none}, ""},
		{"no marketing, opted in", PurposeOnboarding, MailFacts{Outcomes: noMarketing, ConsentSource: ConsentSourceOptIn}, ExitCountryNoMarketing},
		{"no marketing, the switch shown", PurposeReengagement, MailFacts{Outcomes: noMarketing, ConsentSource: ConsentSourceSignupSwitch}, ExitCountryNoMarketing},
		{"no marketing, win-back", PurposeWinback, MailFacts{Outcomes: noMarketing, ConsentSource: ConsentSourceSettings}, ExitCountryNoMarketing},
		{"evidence, default", PurposeOnboarding, MailFacts{Outcomes: evidence, ConsentSource: ConsentSourceSignupDefault}, ExitConsentEvidence},
		{"evidence, unknown source", PurposeOnboarding, MailFacts{Outcomes: evidence}, ExitConsentEvidence},
		{"evidence, the switch shown", PurposeOnboarding, MailFacts{Outcomes: evidence, ConsentSource: ConsentSourceSignupSwitch}, ""},
		{"evidence, from settings", PurposeReengagement, MailFacts{Outcomes: evidence, ConsentSource: ConsentSourceSettings}, ""},
		{"evidence, unsubscribed", PurposeReengagement, MailFacts{Outcomes: evidence, ConsentSource: ConsentSourceUnsubscribe}, ExitConsentEvidence},
		{"unknown country, default", PurposeOnboarding, MailFacts{ConsentSource: ConsentSourceSignupDefault}, ExitConsentEvidence},
		{"unknown country, the switch shown", PurposeOnboarding, MailFacts{ConsentSource: ConsentSourceSignupSwitch}, ""},
		{"unknown country, opted in", PurposeGiftEnding, MailFacts{ConsentSource: ConsentSourceOptIn}, ""},
	}
	for _, c := range cases {
		if got := p.Exit(c.purpose, c.facts); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	// an unknown country without the strictest reading needs no evidence
	lax := DefaultMailPolicy()
	lax.EvidenceWhenCountryUnknown = false
	if got := lax.Exit(PurposeOnboarding, MailFacts{ConsentSource: ConsentSourceSignupDefault}); got != "" {
		t.Errorf("an unknown country without the strictest reading: %q", got)
	}
}

// Canada is a consent-evidence country for every purpose (owner, 2026-12-10).
// Before, its onboarding mail went without evidence, and a later mail went on
// CASL's implied consent: a sign-up within six months, a purchase within two
// years. Now a Canadian network is mailed only with evidence, as the EU's.
func TestMailPolicyCanadaNeedsEvidence(t *testing.T) {
	p := DefaultMailPolicy()
	canada := p.Outcomes("CA")
	if canada == nil || !canada.EvidenceNeeded || canada.NoMarketing || canada.NoOffer {
		t.Fatalf("Canada's outcomes: %+v", canada)
	}
	for _, purpose := range []string{PurposeOnboarding, PurposeReengagement, PurposeWinback, PurposeGiftEnding} {
		for _, source := range []string{ConsentSourceSignupDefault, ConsentSourceUnknown, ConsentSourceUnsubscribe} {
			if got := p.Exit(purpose, MailFacts{Outcomes: canada, ConsentSource: source}); got != ExitConsentEvidence {
				t.Errorf("Canada, %s, source %q: exit %q, want %q", purpose, source, got, ExitConsentEvidence)
			}
		}
		for _, source := range []string{ConsentSourceSignupSwitch, ConsentSourceSettings, ConsentSourceOptIn} {
			if got := p.Exit(purpose, MailFacts{Outcomes: canada, ConsentSource: source}); got != "" {
				t.Errorf("Canada, %s, source %q: exit %q, want none", purpose, source, got)
			}
		}
	}
	if !p.OfferAllowed(canada) {
		t.Error("an offer to Canada")
	}
}

// The sanctioned countries (Iran, Cuba, North Korea, Syria) get no marketing
// mail of any purpose by default, as China and Russia; before 2026-11-13 only
// their offers were held back, and re-engagement and onboarding mail still
// went to them.
func TestMailPolicyDefaultNoMarketingCoversSanctionedCountries(t *testing.T) {
	p := DefaultMailPolicy()
	for _, country := range []string{"CN", "RU", "IR", "CU", "KP", "SY", "ir", " sy "} {
		o := p.Outcomes(country)
		if !p.NoMarketing(o) {
			t.Errorf("%q: marketing allowed", country)
		}
		for _, purpose := range []string{PurposeOnboarding, PurposeReengagement, PurposeWinback, PurposeGiftEnding} {
			// the strongest consent there is does not reopen it
			if got := p.Exit(purpose, MailFacts{Outcomes: o, ConsentSource: ConsentSourceOptIn}); got != ExitCountryNoMarketing {
				t.Errorf("%q %s: exit %q, want %q", country, purpose, got, ExitCountryNoMarketing)
			}
		}
	}
	for _, country := range []string{"US", "UA", "DE", "CA", ""} {
		if p.NoMarketing(p.Outcomes(country)) {
			t.Errorf("%q: no marketing", country)
		}
	}
	// the codes the product-updates queries compare a kept country with
	if codes := p.NoMarketingCountryCodes(); !slices.Equal(codes, []string{"CN", "RU", "IR", "CU", "KP", "SY"}) {
		t.Error("default codes", codes)
	}
	if codes := (MailPolicy{NoMarketingCountries: []string{" ir", "IR", "", "cu "}}).NoMarketingCountryCodes(); !slices.Equal(codes, []string{"IR", "CU"}) {
		t.Error("normalized codes", codes)
	}
	if codes := (MailPolicy{}).NoMarketingCountryCodes(); codes == nil || len(codes) != 0 {
		t.Error("an empty list", codes)
	}
}

// Each default policy owns its lists: a caller that edits one does not change
// the defaults the next caller gets.
func TestDefaultMailPolicyCopiesTheDefaults(t *testing.T) {
	p := DefaultMailPolicy()
	p.NoMarketingCountries[0] = "US"
	p.NoOfferCountries[0] = "US"
	p.EvidenceCountries[0] = "US"
	q := DefaultMailPolicy()
	if q.NoMarketing(q.Outcomes("US")) || !q.NoMarketing(q.Outcomes("CN")) || !q.OfferAllowed(q.Outcomes("US")) || q.OfferAllowed(q.Outcomes("IR")) {
		t.Error("an edit to one policy's lists reached the defaults")
	}
	if got := q.Exit(PurposeOnboarding, MailFacts{Outcomes: q.Outcomes("AT")}); got != ExitConsentEvidence {
		t.Errorf("an edit to one policy's evidence list reached the defaults: %q", got)
	}
}

func TestMailPolicyOffers(t *testing.T) {
	p := DefaultMailPolicy()
	for country, want := range map[string]bool{"US": true, "de": true, "CA": true, "CN": true, "IR": false, "CU": false, "KP": false, "SY": false, "": false} {
		if got := p.OfferAllowed(p.Outcomes(country)); got != want {
			t.Errorf("offer to %q: got %t, want %t", country, got, want)
		}
	}
	// configured lists replace the defaults
	q := MailPolicy{NoOfferCountries: []string{"FR"}}
	if q.OfferAllowed(q.Outcomes("FR")) || !q.OfferAllowed(q.Outcomes("IR")) {
		t.Error("configured no-offer list")
	}
	if HasConsentEvidence(ConsentSourceSignupDefault) || HasConsentEvidence(ConsentSourceUnsubscribe) || !HasConsentEvidence(ConsentSourceOptIn) {
		t.Error("evidence sources")
	}
}
