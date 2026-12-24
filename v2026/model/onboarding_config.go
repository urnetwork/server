package model

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/onboarding"
)

// Onboarding is the parsed onboarding program config (config/<env>/onboarding.yml;
// see mmm/onboarding/PLAN.md). It carries the welcome offer terms, the email
// schedule, the Brevo template ids and the EXPERIMENT REGISTRY. Everything here is
// data: a change ships by config injection, never by a server release.
//
// The file is OPTIONAL. Without it every accessor returns the zero config, which
// is an INERT program: no offer can be issued (OfferEnabled is false), no
// experiment is running, and the campaign engine has nothing to send.

// ----- raw yaml shapes -----

type onboardingYaml struct {
	Onboarding OnboardingConfig `yaml:"onboarding"`
}

type OnboardingBrevoConfig struct {
	SenderId int `yaml:"sender_id"`
	// Templates is step -> variant -> locale -> Brevo template id, written by
	// mmm/onboarding/build.sh. Read through TemplateId, which applies the
	// variant (`default`) and locale (`en`) fallbacks; a missing or 0 id means
	// "not uploaded": the campaign engine must skip the step rather than send it.
	Templates  map[string]map[string]map[string]int `yaml:"templates"`
	TestListId int                                  `yaml:"test_list_id"`
	// CompanyLine is the footer company line every campaign template renders as
	// `{{ params.company_line }}` (the postal address never lives in a template).
	// Empty = the account mailer's line (OnboardingCompanyLineDefault).
	CompanyLine string `yaml:"company_line"`
	// ReplyTo is the monitored reply address on every campaign send. Empty =
	// support@ur.io.
	ReplyTo string `yaml:"reply_to"`
	// WebhookUrl is the public URL of POST /updates/brevo that the transactional
	// webhook is registered against (bringyourctl onboarding webhook-ensure).
	// Empty = the registration is skipped.
	WebhookUrl string `yaml:"webhook_url"`
}

// OnboardingCompanyLineDefault mirrors the account mailer's footer line
// (controller/email_templates/_layout.txt) so the two mails match when the
// config does not override it.
const OnboardingCompanyLineDefault = "BringYour, Inc. · 2261 Market Street #5245, San Francisco, CA 94114, United States"

// OnboardingAppleOfferCodesConfig is the non-secret side of the App Store
// Connect one-time offer code top-up (mmm/onboarding/PLAN.md "THE OFFER" App
// Store). The credentials live in vault/main/apple_app_store_connect.yml.
type OnboardingAppleOfferCodesConfig struct {
	// OfferCodeId is the App Store Connect `subscriptionOfferCodes` resource id
	// of the onboarding25 offer code. Empty = the top-up task is inert and the
	// custom code stays the only App Store path.
	OfferCodeId string `yaml:"offer_code_id"`
	// OfferReferenceName is the offer code's reference name in App Store
	// Connect. A redemption's transaction carries no appAccountToken; its
	// offerIdentifier claim names the offer code (offerType 3), and only a
	// redemption of this offer can be bound to a network that was issued a
	// code. Empty = OnboardingAppleOfferReferenceNameDefault.
	OfferReferenceName string `yaml:"offer_reference_name"`
	// BatchSize per top-up (Apple's minimum is 500)
	BatchSize int `yaml:"batch_size"`
	// MinAvailable: a top-up runs when fewer unassigned codes remain that an
	// offer issued before the next top-up can still take
	MinAvailable int `yaml:"min_available"`
	// ExpiryDays of a batch, counted from its generation. A code is handed only
	// to an offer it outlives, so this must exceed the offer's validity_days
	// by the top-up interval and a day; see
	// OnboardingConfig.AppleOfferCodeExpiryDays, which raises a lower value.
	ExpiryDays int `yaml:"expiry_days"`
}

// OnboardingAppleOfferCodeTopUpInterval is how often the daily task tops up the
// App Store one-time offer code pool (controller.AppleOfferCodeTopUp).
const OnboardingAppleOfferCodeTopUpInterval = 24 * time.Hour

// OnboardingAppleOfferCodeExpiryDaysDefault is a batch's expiry when
// offer.apple.expiry_days is not set.
const OnboardingAppleOfferCodeExpiryDaysDefault = 5

// OnboardingAppleOfferReferenceNameDefault is the reference name of the
// welcome offer code in App Store Connect (the yearly subscription's Offer
// Codes -> onboarding25).
const OnboardingAppleOfferReferenceNameDefault = "onboarding25"

// ReferenceName is the configured offer code reference name, or the default.
func (c OnboardingAppleOfferCodesConfig) ReferenceName() string {
	if name := strings.TrimSpace(c.OfferReferenceName); name != "" {
		return name
	}
	return OnboardingAppleOfferReferenceNameDefault
}

// AppleOneTimeOfferCodeBatchMin is the smallest one-time offer code batch App
// Store Connect generates.
const AppleOneTimeOfferCodeBatchMin = 500

// OnboardingAppleOfferCodeMinAvailableDefault is the top-up's floor when
// offer.apple.min_available is not set.
const OnboardingAppleOfferCodeMinAvailableDefault = 200

// EffectiveBatchSize is the batch a top-up requests: batch_size, never below
// Apple's minimum.
func (c OnboardingAppleOfferCodesConfig) EffectiveBatchSize() int {
	return max(c.BatchSize, AppleOneTimeOfferCodeBatchMin)
}

// EffectiveMinAvailable is the top-up's floor: min_available, or the default
// when it is not positive.
func (c OnboardingAppleOfferCodesConfig) EffectiveMinAvailable() int {
	if c.MinAvailable <= 0 {
		return OnboardingAppleOfferCodeMinAvailableDefault
	}
	return c.MinAvailable
}

// Template variant and locale fallbacks.
const (
	TemplateVariantDefault = "default"
	TemplateLocaleDefault  = "en"
)

// TemplateId selects a Brevo template: the step's variant (else `default`), in
// the recipient's locale (else the locale's language, else `en`). ok is false
// when nothing usable is configured.
func (c *OnboardingBrevoConfig) TemplateId(step string, variant string, locale string) (int, bool) {
	id, _, ok := c.TemplateIdLocale(step, variant, locale)
	return id, ok
}

// TemplateIdLocale is TemplateId with the store locale the chosen template was
// rendered in, which the params' dates and words must follow.
func (c *OnboardingBrevoConfig) TemplateIdLocale(step string, variant string, locale string) (int, string, bool) {
	variants, ok := c.Templates[step]
	if !ok {
		return 0, "", false
	}
	locales, ok := variants[variant]
	if !ok || len(locales) == 0 {
		locales, ok = variants[TemplateVariantDefault]
		if !ok || len(locales) == 0 {
			return 0, "", false
		}
	}
	for _, candidate := range TemplateLocaleCandidates(locale) {
		if id, ok := locales[candidate]; ok && 0 < id {
			return id, candidate, true
		}
	}
	return 0, "", false
}

// TemplateIdForReader selects the template for a reader: the step's variant
// (else `default`), in the locale onboarding.ChooseTemplateLocale picks from
// the reader's languages among the locales the variant has templates in.
// source is where that locale came from ("" for the English default). ok is
// false when nothing usable is configured.
func (c *OnboardingBrevoConfig) TemplateIdForReader(
	step string,
	variant string,
	languages onboarding.MailLanguages,
	settings *onboarding.MailLanguageSettings,
) (id int, locale string, source string, ok bool) {
	variants, ok := c.Templates[step]
	if !ok {
		return 0, "", "", false
	}
	locales, ok := variants[variant]
	if !ok || len(locales) == 0 {
		locales, ok = variants[TemplateVariantDefault]
		if !ok || len(locales) == 0 {
			return 0, "", "", false
		}
	}
	templateLocales := []string{}
	for candidate, id := range locales {
		if 0 < id {
			templateLocales = append(templateLocales, candidate)
		}
	}
	// the map's order must not decide between equals
	sort.Strings(templateLocales)
	locale, source = onboarding.ChooseTemplateLocale(languages, templateLocales, settings)
	if locale == "" {
		return 0, "", "", false
	}
	return locales[locale], locale, source, true
}

// HasTemplateVariant reports whether the step's variant itself has an uploaded
// template in some locale, without the `default` fallback: a new variant
// (e2_widget/desktop) goes only once the release has uploaded it and written
// its ids.
func (c *OnboardingBrevoConfig) HasTemplateVariant(step string, variant string) bool {
	for _, id := range c.Templates[step][variant] {
		if 0 < id {
			return true
		}
	}
	return false
}

// TemplateLocaleCandidates orders the locales to try for a recipient: the exact
// tag, the store locale its region reads (onboarding.RegionalStoreLocale:
// zh-TW and zh-Hant read zh-HK, es-AR reads es-419, pt-AO reads pt-PT), its
// language alone, then `en`, each once. Tags are matched as the store writes
// them (es-419, pt-BR, zh-HK), case-insensitively on the language.
func TemplateLocaleCandidates(locale string) []string {
	locale = strings.TrimSpace(strings.ReplaceAll(locale, "_", "-"))
	candidates := []string{}
	add := func(candidate string) {
		if candidate != "" && !slices.Contains(candidates, candidate) {
			candidates = append(candidates, candidate)
		}
	}
	if locale != "" {
		add(locale)
		add(onboarding.RegionalStoreLocale(locale))
		language, _, _ := strings.Cut(locale, "-")
		add(strings.ToLower(language))
	}
	add(TemplateLocaleDefault)
	return candidates
}

type OnboardingOfferConfig struct {
	PercentOff   int `yaml:"percent_off"`
	MonthsFree   int `yaml:"months_free"`
	ValidityDays int `yaml:"validity_days"`
	// Stripe coupon id, created or fetched by the server (percent_off applies)
	StripeCouponId string `yaml:"stripe_coupon_id"`
	// Play offer tag on the discounted first cycle of the yearly base plan
	PlayOfferTag string `yaml:"play_offer_tag"`
	// PlayPromotionCode is a Play Console custom (vanity) promotion code that
	// stands for the welcome offer. A purchase redeemed with it reports the
	// code in lineItems[].signupPromotion.vanityCode.promotionCode and carries
	// no obfuscated account id; it can be bound to a network that was issued
	// the offer (controller/play_purchase_binding_controller.go). Empty = no
	// code is recognized (one-time codes never are: subscriptionsv2 reports
	// them without an identifier).
	PlayPromotionCode string `yaml:"play_promotion_code"`
	// config resource path of an App Store Connect one-time offer code batch csv
	// (`code,expires` rows); loaded into the network_onboarding_apple_offer_code
	// pool. Empty = no batch.
	AppleOfferCodesPath string `yaml:"apple_offer_codes_path"`
	// App Store custom offer code (redeemable many times) used when the one-time
	// pool is empty or not configured
	AppleCustomOfferCode      string `yaml:"apple_custom_offer_code"`
	AppleOfferCodeBatchPrefix string `yaml:"apple_offer_code_batch_prefix"`
	// Apple is the App Store Connect one-time code top-up (S2); credentials in
	// vault/main/apple_app_store_connect.yml
	Apple OnboardingAppleOfferCodesConfig `yaml:"apple"`
	// AppleEmailEnabled lets the path-B offer emails (E4b, E5b) go to App
	// Store networks (platform ios or macos). Off until the App Store build
	// can redeem an emailed offer: the store build of 2026-08 has no offer
	// route and the one-time codes were never assigned (REVIEW.md findings 2
	// and 3), so those emails promised a price nobody could get.
	AppleEmailEnabled bool `yaml:"apple_email_enabled"`
}

type OnboardingScheduleConfig struct {
	E1Day      int    `yaml:"e1_day"`
	E2Day      int    `yaml:"e2_day"`
	E3aDay     int    `yaml:"e3a_day"`
	E4aDay     int    `yaml:"e4a_day"`
	E3bDay     int    `yaml:"e3b_day"`
	E4bDay     int    `yaml:"e4b_day"`
	E5bDay     int    `yaml:"e5b_day"`
	SendWindow string `yaml:"send_window"`
}

type OnboardingHoldoutConfig struct {
	InAppOfferHoldoutPercent int `yaml:"in_app_offer_holdout_percent"`
	EmailHoldoutPercent      int `yaml:"email_holdout_percent"`
}

// OnboardingExperiment is one registry entry, in the exact PLAN.md format.
type OnboardingExperiment struct {
	Id      string `yaml:"id"`
	Surface string `yaml:"surface"`
	// draft | running | paused | done. Only running experiments assign.
	Status string `yaml:"status"`
	// inclusive start day and exclusive stop day, YYYY-MM-DD (UTC); either may be empty
	Start string `yaml:"start"`
	Stop  string `yaml:"stop"`
	// percent per variant, summing to 100; a missing allocation splits evenly
	Allocation map[string]float64 `yaml:"allocation"`
	// per-variant data the surfaces read (copy key set, template name, offsets)
	Variants      map[string]map[string]any `yaml:"variants"`
	PrimaryMetric string                    `yaml:"primary_metric"`
	Secondary     []string                  `yaml:"secondary"`
	Guardrails    map[string]float64        `yaml:"guardrails"`
	MinExposures  int                       `yaml:"min_exposures"`
	// the planned control rate on the primary metric, fixed before the start;
	// the readout's sequential-test prior (mmm/onboarding/analyze.mjs)
	BaseRate float64 `yaml:"base_rate"`
	// why the experiment stopped or how to read it (a voided run, a restart)
	Note string `yaml:"note"`
}

type OnboardingConfig struct {
	// Enabled gates every outbound side effect of the campaign engine: Brevo
	// sends, contact upserts, the webhook registration and the App Store
	// Connect code batches. Default false: the engine still creates rows and
	// runs its schedule, and logs each send it would have made at V(1).
	Enabled bool `yaml:"enabled"`
	// SiteUrl is the base of the landing and feedback links (https://ur.io).
	SiteUrl     string                   `yaml:"site_url"`
	Brevo       OnboardingBrevoConfig    `yaml:"brevo"`
	Offer       OnboardingOfferConfig    `yaml:"offer"`
	Schedule    OnboardingScheduleConfig `yaml:"schedule"`
	Experiment  OnboardingHoldoutConfig  `yaml:"experiment"`
	Experiments []*OnboardingExperiment  `yaml:"experiments"`
	Results     OnboardingResultsConfig  `yaml:"results"`
	// who the campaign emails (onboarding and re-engagement) may go to
	Policy OnboardingPolicyConfig `yaml:"policy"`
	// which app builds have the home screen widget of E2's widget email
	Widgets OnboardingWidgetsConfig `yaml:"widgets"`
	// the language the campaign emails (onboarding and re-engagement) of a
	// reader known only by country are written in
	MailLanguage OnboardingMailLanguageConfig `yaml:"mail_language"`
}

// OnboardingMailLanguageConfig lays the owner's choices over
// onboarding.DefaultMailLanguageSettings, so a country's language is a config
// change, not a server release.
type OnboardingMailLanguageConfig struct {
	// CountryOverrides maps an alpha-2 country to the language its readers
	// known only by country get, entry by entry over the rule
	// (onboarding.CountryLanguage): `UA: uk`, `KZ: ru`; `en` pins English.
	// Ukraine, Kazakhstan and Belarus get English until the owner sets them.
	CountryOverrides map[string]string `yaml:"country_overrides"`
	// CountryLanguageMinPercent and CountryOtherLanguageMaxPercent replace
	// the rule's thresholds when positive (defaults 80 and 50).
	CountryLanguageMinPercent      float64 `yaml:"country_language_min_percent"`
	CountryOtherLanguageMaxPercent float64 `yaml:"country_other_language_max_percent"`
}

// EffectiveMailLanguageSettings are onboarding.DefaultMailLanguageSettings
// with mail_language laid over them. An override whose country is not two
// letters or whose language does not parse is ignored.
func (c *OnboardingConfig) EffectiveMailLanguageSettings() *onboarding.MailLanguageSettings {
	s := onboarding.DefaultMailLanguageSettings()
	for country, language := range c.MailLanguage.CountryOverrides {
		country = NormalizeCountryCode(country)
		language = onboarding.NormalizeLanguageTag(language)
		if country == "" || language == "" {
			continue
		}
		s.CountryOverrides[country] = language
	}
	if 0 < c.MailLanguage.CountryLanguageMinPercent {
		s.CountryLanguageMinPercent = c.MailLanguage.CountryLanguageMinPercent
	}
	if 0 < c.MailLanguage.CountryOtherLanguageMaxPercent {
		s.CountryOtherLanguageMaxPercent = c.MailLanguage.CountryOtherLanguageMaxPercent
	}
	return s
}

// OnboardingWidgetsConfig lays release records over
// onboarding.DefaultWidgetSettings, so a release that brings the home screen
// widget to another build (the App Store's, first) is a config change, not a
// server release.
type OnboardingWidgetsConfig struct {
	// MinVersions maps "<platform>/<distribution>" to the first app version
	// whose build has the widget (onboarding.WidgetSettings.MinVersions),
	// entry by entry over the defaults; an empty version removes a default.
	MinVersions map[string]string `yaml:"min_versions"`
}

// EffectiveWidgetSettings are onboarding.DefaultWidgetSettings with
// widgets.min_versions laid over them.
func (c *OnboardingConfig) EffectiveWidgetSettings() *onboarding.WidgetSettings {
	s := onboarding.DefaultWidgetSettings()
	for key, version := range c.Widgets.MinVersions {
		key = strings.TrimSpace(key)
		if version = strings.TrimSpace(version); version == "" {
			delete(s.MinVersions, key)
		} else {
			s.MinVersions[key] = version
		}
	}
	return s
}

// OnboardingPolicyConfig is the mail policy (onboarding/policy.go): the
// country lists and the consent-evidence rule. An absent list takes the
// default; an explicitly empty list (`[]`) means none.
type OnboardingPolicyConfig struct {
	// the onboarding campaign applies the policy (the re-engagement program
	// always does). Off by default so that deploying the server does not by
	// itself change who gets onboarding mail; the reviewed config turns it on.
	ApplyToOnboarding          bool      `yaml:"apply_to_onboarding"`
	NoMarketingCountries       *[]string `yaml:"no_marketing_countries"`
	NoOfferCountries           *[]string `yaml:"no_offer_countries"`
	EvidenceCountries          *[]string `yaml:"evidence_countries"`
	EvidenceWhenCountryUnknown *bool     `yaml:"evidence_when_country_unknown"`
}

// MailPolicy is the configured policy over the defaults.
func (c *OnboardingConfig) MailPolicy() onboarding.MailPolicy {
	p := onboarding.DefaultMailPolicy()
	if c.Policy.NoMarketingCountries != nil {
		p.NoMarketingCountries = *c.Policy.NoMarketingCountries
	}
	if c.Policy.NoOfferCountries != nil {
		p.NoOfferCountries = *c.Policy.NoOfferCountries
	}
	if c.Policy.EvidenceCountries != nil {
		p.EvidenceCountries = *c.Policy.EvidenceCountries
	}
	if c.Policy.EvidenceWhenCountryUnknown != nil {
		p.EvidenceWhenCountryUnknown = *c.Policy.EvidenceWhenCountryUnknown
	}
	return p
}

// OnboardingResultsConfig tunes the nightly results rollup and the admin
// results endpoint (PLAN.md "OPTIMIZATION LOOP" §3-§5).
type OnboardingResultsConfig struct {
	// MinExposures is the volume floor of /admin/onboarding/results and
	// /admin/reengagement/results: an experiment's variant with fewer
	// exposures in total over the request's cohort days and filters has none
	// of its rows returned (a handful of networks would be identifiable by
	// dimension alone). Held on the variant totals the readout sums, not per
	// row, which would drop most of each arm. Default 10.
	MinExposures int `yaml:"min_exposures"`
	// RollupDays is how many cohort days back the nightly rollup recomputes so
	// the fixed-window outcomes (up to 60 days) mature in place. Default 60.
	RollupDays int `yaml:"rollup_days"`
	// GuardrailDays is the cohort window the guardrail check sums over before
	// comparing a variant's rates with the registry thresholds. Default 14.
	GuardrailDays int `yaml:"guardrail_days"`
}

// Defaults of OnboardingResultsConfig.
const (
	OnboardingResultsMinExposuresDefault  = 10
	OnboardingResultsRollupDaysDefault    = 60
	OnboardingResultsGuardrailDaysDefault = 14
)

// EffectiveMinExposures is results.min_exposures or the default.
func (c *OnboardingConfig) EffectiveMinExposures() int {
	if 0 < c.Results.MinExposures {
		return c.Results.MinExposures
	}
	return OnboardingResultsMinExposuresDefault
}

// EffectiveRollupDays is results.rollup_days or the default.
func (c *OnboardingConfig) EffectiveRollupDays() int {
	if 0 < c.Results.RollupDays {
		return c.Results.RollupDays
	}
	return OnboardingResultsRollupDaysDefault
}

// EffectiveGuardrailDays is results.guardrail_days or the default.
func (c *OnboardingConfig) EffectiveGuardrailDays() int {
	if 0 < c.Results.GuardrailDays {
		return c.Results.GuardrailDays
	}
	return OnboardingResultsGuardrailDaysDefault
}

// OnboardingSiteUrlDefault is the site the campaign links point at.
const OnboardingSiteUrlDefault = "https://ur.io"

// EffectiveSiteUrl is SiteUrl or the default.
func (c *OnboardingConfig) EffectiveSiteUrl() string {
	if v := strings.TrimSpace(c.SiteUrl); v != "" {
		return v
	}
	return OnboardingSiteUrlDefault
}

// EffectiveCompanyLine is brevo.company_line or the account mailer's line.
func (c *OnboardingConfig) EffectiveCompanyLine() string {
	if v := strings.TrimSpace(c.Brevo.CompanyLine); v != "" {
		return v
	}
	return OnboardingCompanyLineDefault
}

// EffectiveReplyTo is brevo.reply_to or support@ur.io.
func (c *OnboardingConfig) EffectiveReplyTo() string {
	if v := strings.TrimSpace(c.Brevo.ReplyTo); v != "" {
		return v
	}
	return "support@ur.io"
}

// Experiment status values.
const (
	ExperimentStatusDraft   = "draft"
	ExperimentStatusRunning = "running"
	ExperimentStatusPaused  = "paused"
	ExperimentStatusDone    = "done"
)

// ExperimentVariantHoldout is the conventional name of the "show nothing" variant.
// It is an ordinary registry variant; the surfaces give it its meaning.
const ExperimentVariantHoldout = "holdout"

// Well-known surfaces. An experiment may name any surface; these are the ones the
// server's own stamping understands.
const (
	// the whole in-app offer: the intro plan step's welcome price and the final
	// offer screen together
	ExperimentSurfaceOfferInApp       = "offer.in_app"
	ExperimentSurfaceOfferIntroStep   = "offer.intro_step"
	ExperimentSurfaceOfferFinalScreen = "offer.final_screen"
	ExperimentSurfaceOfferEmail       = "offer.email"
	ExperimentSurfaceOfferAccount     = "offer.account"
	// the onboarding mail sequence E1..E5 as a whole
	ExperimentSurfaceEmailSequence = "email.sequence"
	ExperimentSurfaceCadence       = "cadence"
	// which card form the Windows and Linux apps open first when a card
	// purchase starts: the in-app pay sheet (ur.io /app/pay-sheet in a web
	// view, the control) or Stripe's hosted Checkout in the system browser
	// (config main/onboarding.yml desktop_card_checkout_1). The apps' card
	// purchase events are stamped with it (controller clientEventAssignment),
	// so the test is read per purchase start from the events.
	ExperimentSurfacePurchaseDesktopCard = "purchase.desktop_card"
)

// experimentBuckets is the resolution of the hash allocation: percents are
// applied in hundredths (basis points), so 0.01% is the smallest allocation.
const experimentBuckets = 10000

var onboardingConfig = sync.OnceValue(func() *OnboardingConfig {
	// OPTIONAL: see the package doc. A missing file is the inert program, not a
	// boot failure.
	resource, err := server.Config.SimpleResource("onboarding.yml")
	if err != nil {
		glog.Infof("[onboarding]onboarding.yml is not present; the onboarding program is inert. err = %s\n", err)
		return &OnboardingConfig{}
	}
	var y onboardingYaml
	if err := resource.UnmarshalYamlE(&y); err != nil {
		// a malformed registry must not take the process down; it runs inert
		// and says so
		glog.Errorf("[onboarding]onboarding.yml could not be parsed; the onboarding program is inert. err = %s\n", err)
		return &OnboardingConfig{}
	}
	return newOnboardingConfig(&y)
})

// newOnboardingConfig checks a parsed onboarding.yml: it drops the registry
// entries that cannot be assigned and raises an App Store offer code expiry
// that would not outlive the offer, logging each.
func newOnboardingConfig(y *onboardingYaml) *OnboardingConfig {
	c := &y.Onboarding
	c.Experiments = validExperiments(c.Experiments)
	for _, gap := range ExperimentStopGaps(c.Experiments, server.NowUtc()) {
		glog.Errorf("[onboarding]experiments: %s\n", gap)
	}
	clampAppleOfferCodeExpiry(c)
	return c
}

// Onboarding returns the parsed onboarding config (cached; parsed once).
func Onboarding() *OnboardingConfig {
	if c := onboardingConfigOverride.Load(); c != nil {
		return c
	}
	return onboardingConfig()
}

var onboardingConfigOverride atomic.Pointer[OnboardingConfig]

// Testing_SetOnboardingConfig makes Onboarding() answer c, checked the way the
// loader checks a parsed file, until the returned function restores the
// previous answer. For tests of the campaign's controllers, which no
// onboarding.yml reaches.
func Testing_SetOnboardingConfig(c *OnboardingConfig) func() {
	previous := onboardingConfigOverride.Swap(newOnboardingConfig(&onboardingYaml{Onboarding: *c}))
	return func() {
		onboardingConfigOverride.Store(previous)
	}
}

// validExperiments drops registry entries that cannot be assigned safely and logs
// each one. A bad entry must not stop the others.
func validExperiments(experiments []*OnboardingExperiment) []*OnboardingExperiment {
	out := make([]*OnboardingExperiment, 0, len(experiments))
	ids := map[string]bool{}
	for _, e := range experiments {
		if e == nil {
			continue
		}
		if err := e.Validate(); err != nil {
			glog.Errorf("[onboarding]experiment %q is skipped: %s\n", e.Id, err)
			continue
		}
		if ids[e.Id] {
			glog.Errorf("[onboarding]experiment %q is skipped: duplicate id\n", e.Id)
			continue
		}
		ids[e.Id] = true
		out = append(out, e)
	}
	return out
}

// Validate checks a registry entry: id and surface present, a known status,
// parseable dates, and an allocation that names only declared variants and sums
// to 100.
func (e *OnboardingExperiment) Validate() error {
	if strings.TrimSpace(e.Id) == "" {
		return fmt.Errorf("missing id")
	}
	if strings.TrimSpace(e.Surface) == "" {
		return fmt.Errorf("missing surface")
	}
	switch e.Status {
	case ExperimentStatusDraft, ExperimentStatusRunning, ExperimentStatusPaused, ExperimentStatusDone:
	default:
		return fmt.Errorf("unknown status %q", e.Status)
	}
	if _, err := parseExperimentDay(e.Start); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	if _, err := parseExperimentDay(e.Stop); err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	if len(e.Variants) == 0 {
		return fmt.Errorf("no variants")
	}
	if len(e.Allocation) == 0 {
		return nil
	}
	total := 0.0
	for name, percent := range e.Allocation {
		if _, ok := e.Variants[name]; !ok {
			return fmt.Errorf("allocation names undeclared variant %q", name)
		}
		if percent < 0 || math.IsNaN(percent) || math.IsInf(percent, 0) {
			return fmt.Errorf("allocation %q is not a percent", name)
		}
		total += percent
	}
	if math.Abs(total-100) > 0.001 {
		return fmt.Errorf("allocation sums to %g, not 100", total)
	}
	return nil
}

// ParseExperimentDay parses a registry start/stop day (YYYY-MM-DD or RFC 3339);
// empty means unbounded (nil).
func ParseExperimentDay(value string) (*time.Time, error) {
	return parseExperimentDay(value)
}

func parseExperimentDay(value string) (*time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	// yaml.v3 hands a bare date through as its text; accept a full timestamp too
	for _, layout := range []string{"2006-01-02", time.RFC3339} {
		if t, err := time.Parse(layout, value); err == nil {
			t = t.UTC()
			return &t, nil
		}
	}
	return nil, fmt.Errorf("invalid date %q", value)
}

// Active reports whether the experiment assigns at `now`: status running and
// start <= now < stop.
func (e *OnboardingExperiment) Active(now time.Time) bool {
	if e.Status != ExperimentStatusRunning {
		return false
	}
	start, err := parseExperimentDay(e.Start)
	if err != nil {
		return false
	}
	stop, err := parseExperimentDay(e.Stop)
	if err != nil {
		return false
	}
	if start != nil && now.Before(*start) {
		return false
	}
	if stop != nil && !now.Before(*stop) {
		return false
	}
	return true
}

// VariantNames are the declared variants in sorted order -- the order the
// allocation is walked in, so assignment does not depend on map iteration.
func (e *OnboardingExperiment) VariantNames() []string {
	names := make([]string, 0, len(e.Variants))
	for name := range e.Variants {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ExperimentBucket is hash(network_id, experiment_id) folded to [0, 10000). The
// same network lands in the same bucket on every server and every day, which is
// what keeps a variant stable for the life of an experiment with no assignment
// table.
func ExperimentBucket(networkId server.Id, experimentId string) int {
	h := sha256.New()
	h.Write(networkId.Bytes())
	h.Write([]byte{0})
	h.Write([]byte(experimentId))
	sum := h.Sum(nil)
	return int(binary.BigEndian.Uint64(sum[:8]) % experimentBuckets)
}

// VariantForBucket walks the allocation in sorted variant order and returns the
// variant whose share covers the bucket. Without an allocation the variants
// split evenly. Rounding leaves the last variant any remainder.
func (e *OnboardingExperiment) VariantForBucket(bucket int) string {
	names := e.VariantNames()
	if len(names) == 0 {
		return ""
	}
	if bucket < 0 {
		bucket = 0
	}
	if experimentBuckets <= bucket {
		bucket = experimentBuckets - 1
	}
	edge := 0
	for i, name := range names {
		var share int
		if len(e.Allocation) == 0 {
			share = experimentBuckets / len(names)
		} else {
			share = int(math.Round(e.Allocation[name] * experimentBuckets / 100))
		}
		if i == len(names)-1 {
			return name
		}
		edge += share
		if bucket < edge {
			return name
		}
	}
	return names[len(names)-1]
}

// Assign is the variant for a network: the hash bucket walked over the allocation.
func (e *OnboardingExperiment) Assign(networkId server.Id) string {
	return e.VariantForBucket(ExperimentBucket(networkId, e.Id))
}

// ExperimentAssignment is what the plan response carries per surface and what
// exposure events are stamped with.
type ExperimentAssignment struct {
	ExperimentId string `json:"experiment_id"`
	Variant      string `json:"variant"`
}

// ActiveExperiments are the registry entries assigning at `now`, in registry order.
func (c *OnboardingConfig) ActiveExperiments(now time.Time) []*OnboardingExperiment {
	out := []*OnboardingExperiment{}
	for _, e := range c.Experiments {
		if e.Active(now) {
			out = append(out, e)
		}
	}
	return out
}

// AssignExperiments returns the network's variant for every active experiment,
// keyed by surface. When two active experiments share a surface the first in
// registry order wins (and the registry should not do that).
//
// The experiment-state overlay (network_onboarding_experiment_state, written by
// the guardrail check and `bringyourctl onboarding experiments`) is applied on
// top of the hash assignment: a network whose variant is paused is served the
// control variant instead (see onboarding.EffectiveVariant), and with every
// variant paused it is served none: the experiment has stopped, and the
// surfaces that mail send it nothing (onboarding.AssignmentStopped). The
// registry assignment itself is unchanged, so resuming the variant restores
// the same networks to it.
func (c *OnboardingConfig) AssignExperiments(networkId server.Id, now time.Time) map[string]*ExperimentAssignment {
	assignments := map[string]*ExperimentAssignment{}
	for _, e := range c.ActiveExperiments(now) {
		if _, taken := assignments[e.Surface]; taken {
			continue
		}
		variant := e.Assign(networkId)
		if paused := PausedVariantsForExperiment(e.Id, now); len(paused) != 0 {
			variant = onboarding.EffectiveVariant(variant, e.VariantNames(), paused)
		}
		assignments[e.Surface] = &ExperimentAssignment{
			ExperimentId: e.Id,
			Variant:      variant,
		}
	}
	return assignments
}

// ExperimentSurfaceFallbacks maps a specific surface to the family surface that
// stands in for it when no experiment names it directly: an exposure on the
// intro step or the final screen belongs to the in-app offer experiment, and any
// email step belongs to the sequence experiment.
func ExperimentSurfaceFallbacks(surface string) []string {
	switch {
	case surface == ExperimentSurfaceOfferIntroStep, surface == ExperimentSurfaceOfferFinalScreen:
		return []string{surface, ExperimentSurfaceOfferInApp}
	case strings.HasPrefix(surface, "email.") && surface != ExperimentSurfaceEmailSequence:
		return []string{surface, ExperimentSurfaceEmailSequence}
	default:
		return []string{surface}
	}
}

// AssignmentForSurface is the assignment an exposure on `surface` is stamped
// with: the surface's own experiment, else its family's (see
// ExperimentSurfaceFallbacks), else nil.
func (c *OnboardingConfig) AssignmentForSurface(networkId server.Id, surface string, now time.Time) *ExperimentAssignment {
	assignments := c.AssignExperiments(networkId, now)
	for _, candidate := range ExperimentSurfaceFallbacks(surface) {
		if a, ok := assignments[candidate]; ok {
			return a
		}
	}
	return nil
}

// ----- the program-wide holdout -----

// ExperimentSurfaceProgram is the surface of the program-wide holdout (owner,
// 2026-11-30, "Register now, read 12-09, then 10%"): one registry entry in
// onboarding.yml (program_holdout_1) whose `holdout` variant gets no campaign
// email from either program, onboarding or re-engagement. It replaces the
// planned 80/20 phases of the per-program holdouts. Both engines read it
// before their own experiments, so a stream's test or the onboarding sequence
// test assigns only the networks it does not hold out.
const ExperimentSurfaceProgram = "program"

// ProgramHoldout is the network's assignment when the running program-wide
// holdout holds it out of all campaign email (its `holdout` variant), else
// nil: no entry on the surface is running (a draft is none, so nothing
// changes until the entry runs), or the network is in its mailed share. The
// assignment is the registry's salted hash, ExperimentBucket with the entry's
// id as the salt, so the two programs agree for every network; a paused
// holdout variant is served as control, as every registry variant is. With
// every variant paused the entry has stopped (onboarding.AssignmentStopped):
// it holds out every network, with no variant, so neither program mails it.
func (c *OnboardingConfig) ProgramHoldout(networkId server.Id, now time.Time) *ExperimentAssignment {
	a := c.AssignExperiments(networkId, now)[ExperimentSurfaceProgram]
	if a == nil {
		return nil
	}
	if a.Variant != ExperimentVariantHoldout && !onboarding.AssignmentStopped(a.ExperimentId, a.Variant) {
		return nil
	}
	return a
}

// MailsVariant reports whether the experiment sends its variant the mail the
// experiment is about. Every variant gets it, except the holdout of an email
// surface (email.* and the program-wide holdout): onboarding exits that arm
// as holdout and re-engagement runs it as virtual sends. The guardrail check
// judges an unmailed arm on no mail guardrail (onboarding.MailGuardrail).
func (e *OnboardingExperiment) MailsVariant(variant string) bool {
	emailSurface := strings.HasPrefix(e.Surface, "email.") || e.Surface == ExperimentSurfaceProgram
	return !emailSurface || variant != ExperimentVariantHoldout
}

// OfferEnabled reports whether a welcome offer can be issued at all: a positive
// discount with a positive validity. The zero config (no onboarding.yml) is not
// enabled, so nothing is ever promised that the config cannot describe.
func (c *OnboardingConfig) OfferEnabled() bool {
	return 0 < c.Offer.PercentOff && c.Offer.PercentOff < 100 && 0 < c.Offer.ValidityDays
}

// OfferValidity is how long an issued offer stays redeemable.
func (c *OnboardingConfig) OfferValidity() time.Duration {
	return time.Duration(c.Offer.ValidityDays) * 24 * time.Hour
}

// MinAppleOfferCodeExpiryDays is the shortest batch expiry that can serve the
// welcome offer. A code is handed only to an offer it outlives
// (assignAppleOfferCodeInTx), and offers keep being issued until the next
// top-up, so a batch must outlive an offer issued one top-up interval after it
// was generated, with a day to spare: validity_days + 2.
func (c *OnboardingConfig) MinAppleOfferCodeExpiryDays() int {
	return c.Offer.ValidityDays + int(OnboardingAppleOfferCodeTopUpInterval/(24*time.Hour)) + 1
}

// AppleOfferCodeExpiryDays is the expiry of a generated batch:
// offer.apple.expiry_days, or the default, raised to
// MinAppleOfferCodeExpiryDays when it would not outlive the offers it serves.
func (c *OnboardingConfig) AppleOfferCodeExpiryDays() int {
	days := c.Offer.Apple.ExpiryDays
	if days <= 0 {
		days = OnboardingAppleOfferCodeExpiryDaysDefault
	}
	return max(days, c.MinAppleOfferCodeExpiryDays())
}

// clampAppleOfferCodeExpiry raises an offer.apple.expiry_days that does not
// outlive the offer, and says so at every load. In 2026-10 expiry_days 5 equal
// to validity_days 5 kept every generated App Store code from ever being handed
// out: each batch expired before any offer issued after it.
func clampAppleOfferCodeExpiry(c *OnboardingConfig) {
	configured := c.Offer.Apple.ExpiryDays
	effective := c.AppleOfferCodeExpiryDays()
	if configured == effective {
		return
	}
	if 0 < configured {
		glog.Errorf(
			"[onboarding]onboarding.yml offer.apple.expiry_days %d does not outlive an offer (validity_days %d, a %s top-up interval and a day): no App Store offer code would ever be handed out. Using %d; set offer.apple.expiry_days to at least %d.\n",
			configured,
			c.Offer.ValidityDays,
			OnboardingAppleOfferCodeTopUpInterval,
			effective,
			c.MinAppleOfferCodeExpiryDays(),
		)
	}
	c.Offer.Apple.ExpiryDays = effective
}

// OfferPriceUsd is a price with the welcome discount applied, rounded to the cent.
func (c *OnboardingConfig) OfferPriceUsd(regularUsd float64) float64 {
	return math.Round(regularUsd*float64(100-c.Offer.PercentOff)) / 100
}
