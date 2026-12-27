// SPDX-License-Identifier: MPL-2.0

package controller

// The mail context of a campaign email's reader, for both programs
// (onboarding and re-engagement): when in the reader's day a send goes and
// which language it is written in (the campaign review of 2026-11-13, item
// B). Every app has sent the device's zone and locale on auth-client since
// its 2026-09-09 build, but only a still-running onboarding row kept them; a
// network that finished onboarding, was a holdout, signed up through the
// device path or before 2026-09-15 was mailed at 10:00 UTC (02:00-07:00 in
// the Americas) and in English.
//
// Writing: every auth-client, sign-up and sign-in records what it reports in
// the network's durable mail context (model.NetworkMailContext), whatever the
// onboarding state: the device's zone, its ordered language list (the
// client's list or locale, then a browser's whole Accept-Language), each
// language only as the template locale it resolves to
// (mail_template_locale.go), and the app build it names. Only the latest
// values are kept.
//
// Reading, at send time (resolveMailReader), each step only when the one
// before gave nothing usable:
//
//   - the time zone: the newest zone a device reported (its own setting);
//     else the sign-up hour, the time of day the network was created, in a
//     frame that places a send at that time of day (owner, 2026-12-10). No
//     zone is kept for a reader: not the sign-up address's, not a country's.
//   - the language: the reader's own list, the onboarding row's locale and
//     the newest client event's, each matched in order against the email's
//     template locales; then the language a purchase's country resolved to
//     under a strict rule (onboarding.CountryLanguage), which the purchase
//     kept in place of the country (model.PurchaseOutcomes); then English.
//
// Nothing here makes an IP lookup, and no country is kept for it (owner,
// 2026-12-10: "Rule outcomes only").

import (
	"context"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/reengagement"
	"github.com/urnetwork/server/v2026/session"
)

// usableReportedTimeZone is a zone a client reported when mail can be placed
// in it: a name the time package loads, of at most 64 bytes, that is not UTC.
// A device that reports UTC is a server, an emulator or a privacy-hardened
// browser (Tor Browser, Firefox's resistFingerprinting) far more often than a
// reader, whose own zone has a name (Atlantic/Reykjavik, Africa/Abidjan);
// keeping it would stop the sign-up hour from placing the reader's mail. ""
// otherwise.
func usableReportedTimeZone(timeZone string) string {
	timeZone = strings.TrimSpace(timeZone)
	if timeZone == "" || 64 < len(timeZone) {
		return ""
	}
	switch strings.ToUpper(timeZone) {
	case "UTC", "ETC/UTC", "ETC/UCT", "UCT", "GMT", "ETC/GMT", "ETC/GMT+0", "ETC/GMT-0", "ETC/GMT0", "GMT0", "GMT+0", "GMT-0",
		"ETC/UNIVERSAL", "UNIVERSAL", "ETC/ZULU", "ZULU", "ETC/GREENWICH", "GREENWICH", "FACTORY", "LOCAL":
		return ""
	}
	loc, err := time.LoadLocation(timeZone)
	if err != nil || loc == time.UTC {
		return ""
	}
	return timeZone
}

// mailReportLanguages is the ordered language list a request reports: the
// client's own list, else its single locale, then the whole Accept-Language
// list of a browser (the apps send none), each tag once.
func mailReportLanguages(clientSession *session.ClientSession, locales []string, locale string, settings *onboarding.MailContextSettings) []string {
	reported := []string{}
	reported = append(reported, locales...)
	if locale != "" {
		reported = append(reported, locale)
	}
	if clientSession != nil {
		reported = append(reported, onboarding.AcceptLanguages(clientSession.Header["Accept-Language"], settings.MaxLanguages)...)
	}
	return onboarding.NormalizeLanguages(reported, settings.MaxLanguages)
}

// mailReportClient is the app build a request names: the platform and
// distribution its X-UR-ClientInfo declares with the app version, else the
// platform its device spec names; nil when it names no platform.
func mailReportClient(clientSession *session.ClientSession, deviceSpec string) *model.NetworkMailClient {
	platform, distribution := devicePlatform(clientSession, deviceSpec)
	if platform == "" {
		return nil
	}
	client := &model.NetworkMailClient{Platform: platform, Distribution: distribution}
	if clientSession != nil {
		if version := strings.TrimSpace(clientSession.ClientInfo.AppVersion); version != "" && len(version) <= 64 {
			client.AppVersion = version
		}
	}
	return client
}

// RecordNetworkMailContext keeps what a request reported for the network:
// its zone (usableReportedTimeZone), its languages (mailReportLanguages) as
// the template locales they resolve to (mailTemplateLanguages), and the app
// build it names. Called by auth-client, sign-up and sign-in, after the
// network's own write committed. Never fails the caller.
func RecordNetworkMailContext(
	clientSession *session.ClientSession,
	networkId server.Id,
	timeZone string,
	locales []string,
	locale string,
	deviceSpec string,
) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("[mail]context failed for network %s: %v\n", networkId, r)
		}
	}()
	if clientSession == nil {
		return
	}
	settings := onboarding.DefaultMailContextSettings()
	report := &model.NetworkMailContextReport{
		TimeZone: usableReportedTimeZone(timeZone),
		Languages: mailTemplateLanguages(
			mailReportLanguages(clientSession, locales, locale, settings),
			model.Onboarding().EffectiveMailLanguageSettings(),
		),
		Client: mailReportClient(clientSession, deviceSpec),
	}
	model.RecordNetworkMailContext(clientSession.Ctx, networkId, report, server.NowUtc(), settings)
}

// recordSignInMailContext keeps what a sign-up or sign-in reported for the
// network its token names, once the sign-in committed: the request's zone
// and languages (the args the apps and the web app send) and its app build.
// A token that does not parse records nothing.
func recordSignInMailContext(clientSession *session.ClientSession, signedByJwt string, timeZone string, locales []string) {
	if clientSession == nil || signedByJwt == "" {
		return
	}
	runPostPrimaryOnboarding(clientSession, func(postSession *session.ClientSession) {
		byJwt, err := session.ParseByJwt(postSession.Ctx, signedByJwt)
		if err != nil {
			return
		}
		RecordNetworkMailContext(postSession, byJwt.NetworkId, timeZone, locales, "", "")
	})
}

// mailReaderSources is what a reader's send zone and languages are
// resolved from.
type mailReaderSources struct {
	// what the network's apps and browsers last reported; nil when nothing
	MailContext *model.NetworkMailContext
	// the onboarding row, for its locale; nil for a network that never
	// entered the program
	Onboarding *model.NetworkOnboarding
	// what the countries of the network's purchases resolved to, which the
	// purchases kept in place of the countries: the latest App Store row's,
	// the latest Play row's, the Stripe card's; nil for none or not read
	AppStore *model.PurchaseOutcomes
	Play     *model.PurchaseOutcomes
	Stripe   *model.PurchaseOutcomes
	// the newest client event's locale; "" when none or not read
	EventLocale string
	// when the network was created, whose time of day is the sign-up hour a
	// send falls back to; nil when unknown or not read
	SignupAt *time.Time
}

// mailReader is a reader's resolved send zone and languages, with where
// each came from (reengagement.ContextSource*).
type mailReader struct {
	SendZone onboarding.SendZone
	// the IANA zone sends are placed in, "" for the sign-up hour's frame or
	// none: what the tooling shows
	TimeZone       string
	TimeZoneSource string
	Languages      onboarding.MailLanguages
}

// purchaseLanguage is the mail language the first purchase that kept a
// country's outcomes kept: the App Store row's, the Play row's, the Stripe
// card's; "" when none did, or its country resolved to no language. A
// reader's language falls back to it.
func (self *mailReaderSources) purchaseLanguage() string {
	for _, purchase := range []*model.PurchaseOutcomes{self.AppStore, self.Play, self.Stripe} {
		if purchase != nil {
			return purchase.MailLanguage
		}
	}
	return ""
}

// resolveMailReader takes the send zone and the languages from the sources,
// in the orders the file comment gives. frameHour and frameMinute are the
// local time a sign-up frame reads the network's creation as: the program's
// send hour (re-engagement), or the middle of the window (onboarding), so a
// send goes at the sign-up hour.
func resolveMailReader(s mailReaderSources, frameHour int, frameMinute int) mailReader {
	r := mailReader{}
	countryLanguage := s.purchaseLanguage()

	zoneSet := false
	if s.MailContext != nil {
		if timeZone := usableReportedTimeZone(s.MailContext.TimeZone); timeZone != "" {
			if loc, err := time.LoadLocation(timeZone); err == nil {
				r.SendZone, r.TimeZone, r.TimeZoneSource = onboarding.ZoneSendZone(loc), timeZone, reengagement.ContextSourceClient
				zoneSet = true
			}
		}
	}
	if !zoneSet && s.SignupAt != nil {
		r.SendZone, r.TimeZoneSource = onboarding.ActivitySendZone(*s.SignupAt, frameHour, frameMinute), reengagement.ContextSourceSignup
	}

	candidates := []onboarding.LanguageCandidate{}
	if s.MailContext != nil {
		for _, tag := range s.MailContext.Languages {
			candidates = append(candidates, onboarding.LanguageCandidate{Tag: tag, Source: reengagement.ContextSourceClient})
		}
	}
	if s.Onboarding != nil {
		if locale := normalizeLocale(s.Onboarding.Locale); locale != "" {
			candidates = append(candidates, onboarding.LanguageCandidate{Tag: locale, Source: reengagement.ContextSourceOnboarding})
		}
	}
	if locale := normalizeLocale(s.EventLocale); locale != "" {
		candidates = append(candidates, onboarding.LanguageCandidate{Tag: locale, Source: reengagement.ContextSourceClientEvent})
	}
	r.Languages = onboarding.MailLanguages{Candidates: candidates, CountryLanguage: countryLanguage}
	if countryLanguage != "" {
		r.Languages.CountrySource = reengagement.ContextSourceCountry
	}
	return r
}

// mailReaderNeedsPurchaseOutcomes reports whether the purchases' outcomes
// could change the resolution: no language the reader reported has a
// template, so the language may fall back to the one a purchase's country
// resolved to. The zone never reads them.
func mailReaderNeedsPurchaseOutcomes(s mailReaderSources, settings *onboarding.MailLanguageSettings) bool {
	return !mailReaderServesALanguage(s, settings)
}

// mailReaderNeedsSignupAt reports whether the sign-up hour could place the
// sends: no device reported a usable zone.
func mailReaderNeedsSignupAt(s mailReaderSources) bool {
	return s.MailContext == nil || usableReportedTimeZone(s.MailContext.TimeZone) == ""
}

// mailReaderServesALanguage reports whether a language the reader reported
// (the mail context's, the onboarding row's, the event's) has a template.
func mailReaderServesALanguage(s mailReaderSources, settings *onboarding.MailLanguageSettings) bool {
	languages := []string{}
	if s.MailContext != nil {
		languages = append(languages, s.MailContext.Languages...)
	}
	if s.Onboarding != nil && s.Onboarding.Locale != "" {
		languages = append(languages, s.Onboarding.Locale)
	}
	if s.EventLocale != "" {
		languages = append(languages, s.EventLocale)
	}
	return onboarding.ServesAnyLanguage(languages, settings)
}

// loadMailReaderSources reads a network's sources: its mail context, and
// only where they could change the resolution, the network's creation time,
// its purchases' outcomes and its newest client event's locale. onb is the
// onboarding row the caller read (nil without one).
func loadMailReaderSources(ctx context.Context, networkId server.Id, onb *model.NetworkOnboarding) mailReaderSources {
	settings := model.Onboarding().EffectiveMailLanguageSettings()
	s := mailReaderSources{
		MailContext: model.GetNetworkMailContext(ctx, networkId),
		Onboarding:  onb,
	}
	if mailReaderNeedsSignupAt(s) {
		s.SignupAt = networkSignupAt(ctx, networkId)
	}
	if mailReaderNeedsPurchaseOutcomes(s, settings) {
		s.AppStore, s.Play = model.NetworkStoreOutcomes(ctx, networkId)
		if s.AppStore == nil && s.Play == nil {
			s.Stripe = model.NetworkStripeBillingOutcomes(ctx, networkId)
		}
	}
	if !mailReaderServesALanguage(s, settings) {
		s.EventLocale = model.GetNetworkClientContext(ctx, networkId).EventLocale
	}
	return s
}

// networkSignupAt is when the network was created, nil when it is gone.
func networkSignupAt(ctx context.Context, networkId server.Id) *time.Time {
	if createTime, ok := model.GetNetworkCreateTimes(ctx, []server.Id{networkId})[networkId]; ok {
		return &createTime
	}
	return nil
}
