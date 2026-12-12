package controller

// What the mail programs keep of a reader's reported languages (owner
// decision 27, 2026-12-11): each language only as the template locale it
// resolves to, as a purchase keeps the template locale its country resolves
// to (model.PurchaseOutcomes), never the reported tag, whose region names a
// country ("en-IN", "es-AR" is es-419). The network's mail context keeps its
// languages so (RecordNetworkMailContext), the onboarding row its locale
// (EnrollNetworkOnboarding, RecordOnboardingClientContext), and Brevo's LOCALE
// attribute gets the row's; ReplaceKeptMailLanguages rewrites what was kept
// before, and ResyncBrevoOnboardingLocales sends it once to the contacts made
// before. A language no template serves is not kept: a report whose
// languages have none leaves the languages kept before. The device's own time
// zone is kept as it reports it (owner, item 18).

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
)

// Every template locale a reader's language is chosen from: the campaign
// emails' (onboarding.EmailLocales), then those of the trial mail and the
// gift cards that the campaign lacks, each once, so a language any email is
// written in is kept for it.
var mailTemplateLocales = sync.OnceValue(func() []string {
	locales := []string{}
	for _, set := range [][]string{onboarding.EmailLocales, trialMailLocales, giftCardLanguages} {
		for _, locale := range set {
			if !slices.Contains(locales, locale) {
				locales = append(locales, locale)
			}
		}
	}
	return locales
})

// mailTemplateLocale is the template locale a reported language resolves to,
// "" when no template serves it. A template locale resolves to itself.
func mailTemplateLocale(tag string, settings *onboarding.MailLanguageSettings) string {
	if strings.TrimSpace(tag) == "" {
		return ""
	}
	locale, _ := onboarding.MatchTemplateLocale([]onboarding.LanguageCandidate{{Tag: tag}}, mailTemplateLocales(), settings)
	return locale
}

// mailTemplateLanguages is what a reported language list keeps: each language
// only as the template locale it resolves to, in order, once, so each email
// still chooses from the reader's languages in the reader's order.
func mailTemplateLanguages(tags []string, settings *onboarding.MailLanguageSettings) []string {
	languages := []string{}
	for _, tag := range tags {
		if locale := mailTemplateLocale(tag, settings); locale != "" && !slices.Contains(languages, locale) {
			languages = append(languages, locale)
		}
	}
	return languages
}

// onboardingTemplateLocale is what an onboarding row keeps of a reported
// locale: the template locale it resolves to, "" for none.
func onboardingTemplateLocale(locale string, settings *onboarding.MailLanguageSettings) string {
	return mailTemplateLocale(normalizeLocale(locale), settings)
}

// ReplaceKeptMailLanguages rewrites the languages the mail programs kept
// before with the template locales they resolve to: each network's mail
// context language list, and each onboarding row's locale, "" for one no
// template serves. Run by the nightly onboarding results job, which also
// rewrites what a release before this one writes while it runs beside it,
// and by `bringyourctl db replace-kept-places`. That release reads a template
// locale as this one does, so nothing waits for it to be gone. Idempotent: a
// run with nothing left to rewrite reads each table once and changes nothing.
// Returns how many rows it changed.
func ReplaceKeptMailLanguages(ctx context.Context) (replacedCount int64) {
	settings := model.Onboarding().EffectiveMailLanguageSettings()
	templateLocales := mailTemplateLocales()
	replacedCount += model.ReplaceNetworkMailContextLanguages(ctx, templateLocales, func(languages []string) []string {
		return mailTemplateLanguages(languages, settings)
	})
	replacedCount += model.ReplaceNetworkOnboardingLocales(ctx, templateLocales, func(locale string) string {
		return onboardingTemplateLocale(locale, settings)
	})
	if 0 < replacedCount {
		glog.Infof("[mail]kept only the template locales of %d language lists and locales\n", replacedCount)
	}
	return
}

// The attributes an onboarding contact is created or updated with in Brevo,
// which the campaign's segments use: no zone (the row keeps none, owner
// 2026-12-10) and the template locale of the row's locale.
func brevoOnboardingContactAttributes(row *model.NetworkOnboarding) map[string]string {
	return map[string]string{
		"EXT_ID":   row.NetworkId.String(),
		"PLATFORM": row.Platform,
		"LOCALE":   onboardingTemplateLocale(row.Locale, model.Onboarding().EffectiveMailLanguageSettings()),
	}
}
