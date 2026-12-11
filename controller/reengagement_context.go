// SPDX-License-Identifier: MPL-2.0

package controller

// A network's mail context for the re-engagement program
// (mmm/reengagement/PLAN.md "Server" 7 and 10): the locale its emails are
// rendered in, the time zone its sends are placed in, the platform its "what
// changed" items are chosen for, and the mail policy's outcomes and the price
// tier its mail is decided and priced by. The onboarding row decides the
// outcomes, the tier and the platform when it has them: it kept the outcomes
// and the tier of the sign-up address's country, never the country (owner,
// 2026-12-10: "Rule outcomes only"). A network older than the onboarding
// program (signed up before 2026-09-15), or whose sign-up country was
// unknown, has none, and its outcomes and tier are read from its purchases'
// country, its platform from its own clients' reports
// (reengagement/context.go). The time zone and the locale follow the chain of
// controller/mail_context.go, which reads first what the network's apps and
// browsers last reported. Never an IP lookup: without a source a part stays
// unknown, and unknown outcomes are the mail policy's strictest case.

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
)

// ReengagementContext is a network's resolved mail context, with where each
// part came from (reengagement.ContextSource*, "" when no source had it).
type ReengagementContext struct {
	// the email locale a send would be written in (onboarding.EmailLocales);
	// "" when no source names one, which is English
	Locale       string `json:"locale"`
	LocaleSource string `json:"locale_source"`
	// the IANA zone a device reported, which sends are placed in; "" when
	// none, or for the sign-up hour's frame (TimeZoneSource signup)
	TimeZone       string `json:"time_zone"`
	TimeZoneSource string `json:"time_zone_source"`
	Platform       string `json:"platform"`
	PlatformSource string `json:"platform_source"`
	// the mail policy's outcomes and the price tier: the onboarding row's,
	// else those of the purchases' country; nil and "" when neither is known.
	// Never the country.
	Outcomes       *onboarding.MailOutcomes `json:"outcomes"`
	PriceTier      string                   `json:"price_tier"`
	OutcomesSource string                   `json:"outcomes_source"`
}

// reengagementContextSources is what a context is resolved from.
type reengagementContextSources struct {
	// nil for a network that never entered the onboarding program
	Onboarding *model.NetworkOnboarding
	// the countries of the network's latest App Store and Google Play
	// subscription rows and of its Stripe card, as recorded (alpha-2, or the
	// App Store's alpha-3); normalized here
	AppStoreCountry string
	PlayCountry     string
	StripeCountry   string
	// what the network's clients last reported; nil when not read
	Client *model.NetworkClientContext
	// what the network's apps and browsers last reported on auth-client,
	// sign-up and sign-in; nil when nothing
	MailContext *model.NetworkMailContext
	// when the network was created, the sign-up hour a send falls back to;
	// nil when unknown or not read
	SignupAt *time.Time
	// the hour a sign-up frame places sends at; 0 is the default schedule's
	SendHour int
	// nil is onboarding.DefaultMailLanguageSettings
	LanguageSettings *onboarding.MailLanguageSettings
}

// mailReaderSources are the mail chain's view of the sources.
func (self *reengagementContextSources) mailReaderSources() mailReaderSources {
	s := mailReaderSources{
		MailContext:     self.MailContext,
		Onboarding:      self.Onboarding,
		AppStoreCountry: self.AppStoreCountry,
		PlayCountry:     self.PlayCountry,
		StripeCountry:   self.StripeCountry,
		SignupAt:        self.SignupAt,
	}
	if self.Client != nil {
		s.EventLocale = self.Client.EventLocale
	}
	return s
}

func (self *reengagementContextSources) languageSettings() *onboarding.MailLanguageSettings {
	if self.LanguageSettings != nil {
		return self.LanguageSettings
	}
	return onboarding.DefaultMailLanguageSettings()
}

func (self *reengagementContextSources) sendHour() int {
	if 0 < self.SendHour {
		return self.SendHour
	}
	return reengagement.DefaultSchedule.SendHour
}

// resolveReengagementContext takes each part from its first source with a
// usable value. The outcomes and the tier: the onboarding row's, then those
// of the App Store storefront, the Google Play region or the Stripe card's
// billing country, in that order. The platform: the onboarding row's, then
// the newer of the newest client event's and the one the newest client's
// device spec names. The time zone and the locale: the mail chain
// (resolveMailReader), the locale as the email locale it picks among the
// shipped ones. Countries are normalized to alpha-2; a value that does not
// normalize is no value.
func resolveReengagementContext(s reengagementContextSources) ReengagementContext {
	c, _ := resolveReengagementContextReader(s)
	return c
}

// resolveReengagementContextReader is resolveReengagementContext with the
// mail chain's resolution, whose send zone places the episode's steps.
func resolveReengagementContextReader(s reengagementContextSources) (ReengagementContext, mailReader) {
	c := ReengagementContext{}
	if onb := s.Onboarding; onb != nil {
		if platform := reengagementEventPlatform(onb.Platform); platform != "" {
			c.Platform, c.PlatformSource = platform, reengagement.ContextSourceOnboarding
		}
		if onb.Outcomes != nil {
			c.Outcomes, c.PriceTier, c.OutcomesSource = onb.Outcomes, onb.PriceTier, reengagement.ContextSourceOnboarding
		}
	}
	if c.Outcomes == nil {
		for _, candidate := range []struct {
			country string
			source  string
		}{
			{s.AppStoreCountry, reengagement.ContextSourceAppStore},
			{s.PlayCountry, reengagement.ContextSourcePlay},
			{s.StripeCountry, reengagement.ContextSourceStripe},
		} {
			if country := model.CountryCodeFromStorefront(candidate.country); country != "" {
				c.Outcomes, c.PriceTier = model.MailOutcomesForCountry(country)
				c.OutcomesSource = candidate.source
				break
			}
		}
	}
	if client := s.Client; client != nil && c.Platform == "" {
		c.Platform, c.PlatformSource = newestClientPlatform(client)
	}

	reader := resolveMailReader(s.mailReaderSources(), s.sendHour(), 0)
	c.TimeZone, c.TimeZoneSource = reader.TimeZone, reader.TimeZoneSource
	if locale, source := onboarding.ChooseTemplateLocale(reader.Languages, onboarding.EmailLocales, s.languageSettings()); source != "" {
		c.Locale, c.LocaleSource = locale, source
	}
	return c, reader
}

// reengagementEventPlatform is the platform as the events and the highlights
// name it (model.EventPlatforms), or "".
func reengagementEventPlatform(platform string) string {
	platform = strings.ToLower(strings.TrimSpace(platform))
	if slices.Contains(model.EventPlatforms, platform) {
		return platform
	}
	return ""
}

// newestClientPlatform is the platform of the more recent of the two client
// reports that name one: the newest client event, or the device spec of the
// newest client as of that client's last authentication. A spec that names no
// platform (an automation's "socks5") is no report; a Mac's "<os version>
// <model>" spec names macos (macAppModelSpec). On a tie the event wins: it
// names its platform outright.
func newestClientPlatform(client *model.NetworkClientContext) (platform string, source string) {
	eventPlatform := reengagementEventPlatform(client.EventPlatform)
	devicePlatform := platformFromDeviceSpec(client.DeviceSpec)
	deviceNewer := client.DeviceSpecAt != nil && (client.EventPlatformAt == nil || client.DeviceSpecAt.After(*client.EventPlatformAt))
	switch {
	case devicePlatform != "" && (eventPlatform == "" || deviceNewer):
		return devicePlatform, reengagement.ContextSourceDevice
	case eventPlatform != "":
		return eventPlatform, reengagement.ContextSourceClientEvent
	}
	return "", ""
}

// reengagementContext resolves the network's context, reading only what can
// change it: the onboarding row and the mail context always; the network's
// creation time when no device reported a zone; the purchase countries when
// the row kept no outcomes or the mail chain could fall back to them; the
// clients' reports when the platform is unknown or no reported language has
// a template.
func reengagementContext(ctx context.Context, networkId server.Id) ReengagementContext {
	c, _ := reengagementContextReader(ctx, networkId)
	return c
}

// reengagementContextReader is reengagementContext with the mail chain's
// resolution, whose send zone places the episode's first step.
func reengagementContextReader(ctx context.Context, networkId server.Id) (ReengagementContext, mailReader) {
	cfg := model.Reengagement()
	languageSettings := model.Onboarding().EffectiveMailLanguageSettings()
	sources := reengagementContextSources{
		Onboarding:       model.GetNetworkOnboarding(ctx, networkId),
		MailContext:      model.GetNetworkMailContext(ctx, networkId),
		SendHour:         cfg.ScheduleValue().SendHour,
		LanguageSettings: languageSettings,
	}
	if mailReaderNeedsSignupAt(sources.mailReaderSources()) {
		sources.SignupAt = networkSignupAt(ctx, networkId)
	}
	c := resolveReengagementContext(sources)
	if c.Outcomes == nil || mailReaderNeedsPurchaseCountries(sources.mailReaderSources(), languageSettings) {
		sources.AppStoreCountry, sources.PlayCountry = model.NetworkStoreCountries(ctx, networkId)
		if sources.AppStoreCountry == "" && sources.PlayCountry == "" {
			sources.StripeCountry = model.NetworkStripeBillingCountry(ctx, networkId)
		}
	}
	if c.Platform == "" || !mailReaderServesALanguage(sources.mailReaderSources(), languageSettings) {
		sources.Client = model.GetNetworkClientContext(ctx, networkId)
	}
	return resolveReengagementContextReader(sources)
}

// reengagementMailReader resolves an episode's send zone and languages at
// send time, so a zone or language a device reported after the episode
// opened places and writes its later steps; without one, the sign-up hour.
func reengagementMailReader(ctx context.Context, row *model.NetworkReengagement) mailReader {
	onb := model.GetNetworkOnboarding(ctx, row.NetworkId)
	sources := loadMailReaderSources(ctx, row.NetworkId, onb)
	return resolveMailReader(sources, model.Reengagement().ScheduleValue().SendHour, 0)
}

// countReengagementContextSources records where a scan candidate's context
// came from, part by part: the program's reach by source.
func countReengagementContextSources(stream string, c ReengagementContext) {
	for _, part := range []struct {
		name   string
		source string
	}{
		{"outcomes", c.OutcomesSource},
		{"locale", c.LocaleSource},
		{"platform", c.PlatformSource},
		{"time_zone", c.TimeZoneSource},
	} {
		source := part.source
		if source == "" {
			source = reengagement.ContextSourceUnknown
		}
		reengagementContextSourcesTotal.WithLabelValues(stream, part.name, source).Inc()
	}
}
