// SPDX-License-Identifier: MPL-2.0

package onboarding

// Onboarding/retention evaluation 2026-11-10: the copy and trigger fixes. Each
// test reproduces a defect the evaluation found on Main.

import (
	"testing"
	"time"

	"golang.org/x/text/language"
)

// T5: E1's footer line ("Your welcome offer, 3 months of Pro free, is
// available until ...") reached path-A networks the offer may not be emailed
// to: onboarding.yml no_offer_countries (IR, CU, KP, SY) and an unknown
// country. The offer steps (E3a, E4b, E5b) stood down there; E1 named the
// offer anyway, because its params set offer_expires_at whenever an offer
// existed. E1 follows the offer steps' rule now.
func TestE1OfferLineFollowsTheOfferRule(t *testing.T) {
	expires := time.Date(2026, 9, 14, 22, 5, 0, 0, time.UTC)
	f := healthy(PathA)
	f.OfferState = OfferStateActive
	f.NoOfferEmail = true
	d := Decide(StepE1, f)
	if d.Action != ActionSend || d.Template != TemplateE1Connect {
		t.Fatalf("e1 where the offer may not be emailed: %+v", d)
	}
	if !d.NoOfferEmail {
		t.Errorf("the e1 decision does not carry the offer rule: %+v", d)
	}
	in := ParamsInput{
		Template: TemplateE1Connect, Variant: VariantDefault, NoOfferEmail: true,
		OfferExpiresAt: &expires, DailyDataGb: 30, Location: time.UTC,
		Token: "T", SiteUrl: "https://ur.io",
	}
	if got := BuildParams(in)["offer_expires_at"]; got != "" {
		t.Errorf("e1 states the offer where it may not be emailed: offer_expires_at %q", got)
	}

	// where the offer may be emailed, path A keeps the line
	f.NoOfferEmail = false
	if d := Decide(StepE1, f); d.NoOfferEmail {
		t.Errorf("e1 where the offer may be emailed: %+v", d)
	}
	in.NoOfferEmail = false
	if got := BuildParams(in)["offer_expires_at"]; got != "Sep 14, 2026 at 10:05 PM UTC" {
		t.Errorf("e1 offer line where the offer may be emailed: %q", got)
	}
	// and without an offer there is no line either way
	in.OfferExpiresAt = nil
	if got := BuildParams(in)["offer_expires_at"]; got != "" {
		t.Errorf("e1 offer line without an offer: %q", got)
	}

	// the countries behind the fact: the default no-offer list, and an
	// unknown country
	policy := DefaultMailPolicy()
	for _, country := range []string{"IR", "CU", "KP", "SY", ""} {
		if policy.OfferAllowed(policy.Outcomes(country)) {
			t.Errorf("an offer may be emailed to %q", country)
		}
	}
	if !policy.OfferAllowed(policy.Outcomes("US")) {
		t.Error("an offer may be emailed to US")
	}
}

// T6: which Chinese locales read Traditional characters. The script decides
// where there is one; without one, Hong Kong, Macau and Taiwan do.
func TestTraditionalChinese(t *testing.T) {
	for locale, want := range map[string]bool{
		"zh-TW": true, "zh-HK": true, "zh-MO": true, "zh_TW": true, "zh-tw": true,
		"zh-Hant": true, "zh-hant": true, "zh-Hant-TW": true, "zh-Hant-US": true, "zh-Hant-CN": true,
		"zh": false, "zh-CN": false, "zh-SG": false, "zh-US": false,
		"zh-Hans": false, "zh-Hans-HK": false, "zh-Hans-TW": false,
		"": false, "en-TW": false, "ja-Hant": false,
	} {
		if got := TraditionalChinese(locale); got != want {
			t.Errorf("TraditionalChinese(%q) = %t, want %t", locale, got, want)
		}
	}
	// the date and device-word styles follow the same rule
	for _, locale := range []string{"zh-TW", "zh-MO", "zh-Hant", "zh-Hant-US", "zh-Hans-HK", "zh-CN", "zh-SG", "zh"} {
		want := "zh"
		if TraditionalChinese(locale) {
			want = "zh-HK"
		}
		if got := EmailLocale(locale); got != want {
			t.Errorf("EmailLocale(%q) = %q, want %q", locale, got, want)
		}
	}
}

// T6: the store locale a regional tag reads before its bare language. The
// Spanish and Portuguese region lists are CLDR's parent locales: every listed
// region's tag has es-419 or pt-PT for its parent in golang.org/x/text's CLDR
// data.
func TestRegionalStoreLocale(t *testing.T) {
	for locale, want := range map[string]string{
		"zh-TW": "zh-HK", "zh-MO": "zh-HK", "zh-HK": "zh-HK", "zh-Hant": "zh-HK", "zh-Hant-US": "zh-HK", "zh_hant_tw": "zh-HK",
		"zh": "", "zh-CN": "", "zh-SG": "", "zh-Hans-HK": "",
		"es-AR": "es-419", "es-us": "es-419", "es_CO": "es-419", "es-MX": "es-419", "es-ES": "", "es-419": "", "es": "",
		"pt-AO": "pt-PT", "pt-MZ": "pt-PT", "pt-BR": "", "pt-PT": "", "pt": "",
		"de-AT": "", "en-US": "", "fr-CA": "", "": "",
	} {
		if got := RegionalStoreLocale(locale); got != want {
			t.Errorf("RegionalStoreLocale(%q) = %q, want %q", locale, got, want)
		}
	}
	for region := range latinAmericanSpanishRegions {
		if parent := language.MustParse("es-" + region).Parent().String(); parent != "es-419" {
			t.Errorf("es-%s: the CLDR parent is %s, not es-419", region, parent)
		}
	}
	for region := range europeanPortugueseRegions {
		if parent := language.MustParse("pt-" + region).Parent().String(); parent != "pt-PT" {
			t.Errorf("pt-%s: the CLDR parent is %s, not pt-PT", region, parent)
		}
	}
	// the regions the evaluation found reading es instead of es-419
	for _, region := range []string{"AR", "CO", "CL", "PE", "VE", "UY", "EC", "BO", "PY", "CR", "GT", "HN", "NI", "PA", "SV", "DO", "PR", "CU", "US"} {
		if got := RegionalStoreLocale("es-" + region); got != "es-419" {
			t.Errorf("es-%s reads %q", region, got)
		}
	}
}

// C3: the counts the emails quote were grouped with "," in every locale, so
// "4,812 providers" read as 4.812 in de, es, fr, it, pt, ru and the other
// locales that write "," as the decimal mark. They group as the template's
// locale does (CLDR's symbols, as golang.org/x/text has them), in the Latin
// digits the rest of the copy uses: the Arabic copy writes "3" and "10 TiB"
// too, so Arabic keeps "4,812" rather than "٤٬٨١٢".
func TestCountGroupingFollowsTheLocale(t *testing.T) {
	nbsp := "\u00a0"
	for locale, want := range map[string]string{
		"": "4,812", "en": "4,812", "ar": "4,812", "cs": "4" + nbsp + "812", "de": "4.812", "el": "4.812",
		"es": "4.812", "es-419": "4,812", "es-MX": "4,812", "fr": "4" + nbsp + "812", "he": "4,812",
		"hi": "4,812", "id": "4.812", "it": "4.812", "ja": "4,812", "ko": "4,812", "nl": "4.812",
		"pl": "4" + nbsp + "812", "pt": "4.812", "pt-BR": "4.812", "pt-PT": "4" + nbsp + "812",
		"ru": "4" + nbsp + "812", "sv": "4" + nbsp + "812", "sw": "4,812", "th": "4,812",
		"uk": "4" + nbsp + "812", "vi": "4.812", "zh": "4,812", "zh-HK": "4,812",
	} {
		for _, variant := range []string{VariantActivated, VariantNotActivated} {
			p := BuildParams(ParamsInput{
				Template: TemplateE2Widget, Variant: variant, Locale: locale,
				ProvidersOnline: 4812, CountriesOnline: 91, DaysActive: 3, ConnectDays: 2,
				Token: "T", SiteUrl: "https://ur.io",
			})
			if got := p["providers_online"]; got != want {
				t.Errorf("%q %s: providers_online %q, want %q", locale, variant, got, want)
			}
			if variant == VariantActivated && (p["countries_online"] != "91" || p["connect_days"] != "2" || p["days_active"] != "3") {
				t.Errorf("%q: small counts %q %q %q", locale, p["countries_online"], p["connect_days"], p["days_active"])
			}
		}
	}
	// large counts: the locale's grouping all the way, Indian grouping in Hindi
	for locale, want := range map[string]string{
		"en": "1,234,567", "de": "1.234.567", "fr": "1" + nbsp + "234" + nbsp + "567", "hi": "12,34,567", "ar": "1,234,567",
	} {
		p := BuildParams(ParamsInput{Template: TemplateE2Widget, Variant: VariantNotActivated, Locale: locale, ProvidersOnline: 1234567, Token: "T", SiteUrl: "https://ur.io"})
		if got := p["providers_online"]; got != want {
			t.Errorf("%q: providers_online %q, want %q", locale, got, want)
		}
	}
}

// C4: the free grant is 30 GiB a day (config/all/pro.yml free.data: 30gib,
// model.Gib), the apps and ur.io say GiB, and email_pro_value reads "10 TiB
// of data a month instead of {daily_data_gb} a day", but daily_data_gb said
// "30 GB". Every template that quotes it says GiB now.
func TestDailyDataIsInGiB(t *testing.T) {
	if got := FormatGb(30); got != "30 GiB" {
		t.Errorf("FormatGb(30) = %q", got)
	}
	if got := FormatGb(2.5); got != "2.5 GiB" {
		t.Errorf("FormatGb(2.5) = %q", got)
	}
	expires := time.Date(2026, 9, 14, 22, 5, 0, 0, time.UTC)
	for _, template := range []string{TemplateE1Connect, TemplateE3LastChance, TemplateE4bOffer} {
		p := BuildParams(ParamsInput{
			Template: template, Variant: VariantDefault, DailyDataGb: 30, OfferExpiresAt: &expires,
			Location: time.UTC, Token: "T", SiteUrl: "https://ur.io",
		})
		if got := p["daily_data_gb"]; got != "30 GiB" {
			t.Errorf("%s: daily_data_gb %q", template, got)
		}
	}
}

// T7: providersOnline answers 0/0 until its query succeeds, and E2 printed
// "0 providers are online right now" (and "across 0 countries"). An unknown
// count is sent empty, so a template guard ({% if params.providers_online %})
// can drop the line. The activated line quotes both counts, so it goes empty
// as a whole when either is unknown; the keys stay (the manifests list them).
func TestE2ProvidersLineEmptyWhileTheCountIsUnknown(t *testing.T) {
	for _, c := range []struct {
		variant              string
		providers, countries int
		wantProviders        string
		wantCountries        string
	}{
		{VariantNotActivated, 0, 0, "", ""},
		{VariantNotActivated, 4812, 0, "4,812", ""},
		{VariantActivated, 0, 0, "", ""},
		{VariantActivated, 0, 91, "", ""},
		{VariantActivated, 4812, 0, "", ""},
		{VariantActivated, 4812, 91, "4,812", "91"},
	} {
		p := BuildParams(ParamsInput{
			Template: TemplateE2Widget, Variant: c.variant, Locale: "en",
			ProvidersOnline: c.providers, CountriesOnline: c.countries, DaysActive: 3, ConnectDays: 2,
			Token: "T", SiteUrl: "https://ur.io",
		})
		providers, ok := p["providers_online"]
		if !ok || providers != c.wantProviders {
			t.Errorf("%s with %d providers in %d countries: providers_online %q (present %t), want %q",
				c.variant, c.providers, c.countries, providers, ok, c.wantProviders)
		}
		countries, hasCountries := p["countries_online"]
		if c.variant == VariantActivated && (!hasCountries || countries != c.wantCountries) {
			t.Errorf("%s with %d providers in %d countries: countries_online %q (present %t), want %q",
				c.variant, c.providers, c.countries, countries, hasCountries, c.wantCountries)
		}
		if c.variant == VariantNotActivated && hasCountries {
			t.Errorf("not_activated carries countries_online %q", countries)
		}
	}
}

// T2: E3a's subject is "3 free months of Pro end tomorrow", and it went
// whenever the in-app offer was active. An offer issued days after sign-up
// (the offer screen seen late) still had days left at E3a: on Main 10 of 403
// E3a sends in 60 days had more than 36 hours left. E3a goes only when the
// offer ends within 36 hours of the send. Otherwise it waits for the offer's
// last day when one lies ahead (mmm/ONBOARDING-RETENTION.md P7, approved
// 2026-11-10: TestE3aWaitsForALateOffersLastDay), and is skipped when none
// does, as here.
func TestE3aOnlyWhenTheOfferEndsWithin36Hours(t *testing.T) {
	now := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		left time.Duration
		want bool
	}{
		{20 * time.Hour, true}, {36 * time.Hour, true}, {time.Minute, true},
		{36*time.Hour + time.Minute, false}, {72 * time.Hour, false}, {0, false}, {-time.Hour, false},
	} {
		if got := OfferEndsSoon(now.Add(c.left), now); got != c.want {
			t.Errorf("an offer with %s left ends soon: %t, want %t", c.left, got, c.want)
		}
	}

	f := healthy(PathA)
	// the offer emails go only to a network that has connected (offer_gate.go)
	f.HasConnected = true
	f.OfferState = OfferStateActive
	// 72 hours left: "end tomorrow" would be false
	f.OfferEndsSoon = false
	if d := Decide(StepE3, f); d.Action != ActionSkip || d.NextStep != StepE4 {
		t.Errorf("e3a with the offer ending in days: %+v", d)
	}
	f.OfferEndsSoon = true
	if d := Decide(StepE3, f); d.Action != ActionSend || d.Template != TemplateE3LastChance || d.Opening != OpeningJoined || d.NextStep != StepE4 {
		t.Errorf("e3a with the offer ending tomorrow: %+v", d)
	}
	// ending soon is no reason to send an offer that is not active, or that
	// may not be emailed
	for _, state := range []string{OfferStateNone, OfferStateRedeemed, OfferStateExpired} {
		f.OfferState = state
		if d := Decide(StepE3, f); d.Action != ActionSkip {
			t.Errorf("e3a with offer %q: %+v", state, d)
		}
	}
	f.OfferState = OfferStateActive
	f.NoOfferEmail = true
	if d := Decide(StepE3, f); d.Action != ActionSkip {
		t.Errorf("e3a where the offer may not be emailed: %+v", d)
	}
}

// T2, E5b: the last note on path B was the same template with the same
// subject ("3 free months of Pro end tomorrow"), sent only when the offer
// ended within 36 hours. The trimmed sequence (owner 2026-12-21) drops E5b:
// it ends a row as done whether the offer ends tomorrow or in days.
func TestE5bOnlyWhenTheOfferEndsWithin36Hours(t *testing.T) {
	f := healthy(PathB)
	f.HasConnected = true
	f.OfferState = OfferStateActive
	for _, endsSoon := range []bool{false, true} {
		f.OfferEndsSoon = endsSoon
		if d := Decide(StepE5, f); d.Action != ActionExit || d.ExitReason != ExitDone || d.Template != "" {
			t.Errorf("e5b, the offer ending soon %t: %+v", endsSoon, d)
		}
	}
}

// T3: path B sent the feedback email at E3b (day 5) and path A at E4a (day
// 6). A network that flipped from B to A between day 5 and 7 (it sees the
// in-app offer late) ran both: 15 networks got two or more feedback emails
// in 60 days on Main. The feedback step goes once per network, and since the
// trimmed sequence (owner 2026-12-21) E4a is gone: path A's day 7 sends a
// connected network nothing.
func TestFeedbackEmailGoesOncePerNetwork(t *testing.T) {
	f := healthy(PathB)
	f.HasConnected = true
	d := Decide(StepE3, f)
	if d.Action != ActionSend || d.Template != TemplateE4Feedback || d.NextStep != StepE4 {
		t.Fatalf("e3b: %+v", d)
	}
	// the in-app offer appears on day 6: E4 runs on path A, after E3b's send
	f.Path = PathA
	f.OfferState = OfferStateActive
	f.FeedbackEmailSent = true
	if d := Decide(StepE4, f); d.Action != ActionSkip || d.NextStep != "" {
		t.Errorf("e4a after e3b sent the feedback email: %+v", d)
	}
	// a replayed e3b skips too
	f.Path = PathB
	if d := Decide(StepE3, f); d.Action != ActionSkip || d.NextStep != StepE4 {
		t.Errorf("e3b after the feedback email: %+v", d)
	}
	// without an earlier feedback email, path A's day 7 still sends a
	// connected network nothing: E4a's feedback is dropped
	f.Path = PathA
	f.FeedbackEmailSent = false
	if d := Decide(StepE4, f); d.Action != ActionSkip || d.NextStep != "" {
		t.Errorf("e4a: %+v", d)
	}
	// and E3b's feedback goes only to a network that connected: the
	// not-activated feedback email is dropped
	f.Path = PathB
	f.HasConnected = false
	if d := Decide(StepE3, f); d.Action != ActionSkip || d.NextStep != StepE4 {
		t.Errorf("e3b, never connected: %+v", d)
	}
}

// T4: E2's activated variant ("Add URnetwork to your home screen", "on
// {platform} it is one tap from the lock screen") had no platform check:
// windows, linux and web rows got it (126 sends in 30 days on Main), and
// those apps have no widget (the Windows app's WidgetAdded event is never
// raised). It skips there now. Since the 2026-11-13 review it goes only to a
// phone whose app build has the widget (Facts.WidgetBuild, WidgetSettings):
// the App Store's 2026.8.17 has none, so an iPhone reader was told to add a
// widget the app lacks. A Mac has no home screen (it gets the desktop email
// once uploaded, TestE2MacGetsTheDesktopEmail), and an unknown platform gets
// neither. The not-activated variant was a connect nudge that went
// everywhere; the trimmed sequence (owner 2026-12-21) drops it everywhere.
func TestE2WidgetEmailOnlyWhereThereIsAWidget(t *testing.T) {
	for _, c := range []struct {
		platform    string
		widgetBuild bool
		wantSend    bool
	}{
		{"ios", true, true}, {"android", true, true},
		// a phone whose app has no widget
		{"ios", false, false}, {"android", false, false},
		// no home screen, or no known platform, whatever the build
		{"macos", true, false}, {"", true, false}, {"windows", true, false}, {"linux", true, false}, {"web", true, false},
		{"macos", false, false}, {"", false, false},
	} {
		platform, wantSend := c.platform, c.wantSend
		f := healthy(PathB)
		f.Platform = platform
		f.WidgetBuild = c.widgetBuild
		f.HasConnected = true
		d := Decide(StepE2, f)
		if wantSend && (d.Action != ActionSend || d.Template != TemplateE2Widget || d.Variant != VariantActivated) {
			t.Errorf("e2 activated on %q: %+v", platform, d)
		}
		if !wantSend && (d.Action != ActionSkip || d.NextStep != StepE3) {
			t.Errorf("e2 activated on %q (widget build %t), which has no widget: %+v", platform, c.widgetBuild, d)
		}
		f.HasConnected = false
		if d := Decide(StepE2, f); d.Action != ActionSkip || d.NextStep != StepE3 {
			t.Errorf("e2 not activated on %q: %+v", platform, d)
		}
	}
}
