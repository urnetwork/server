// SPDX-License-Identifier: MPL-2.0

package controller

// The trial end confirmations (owner 2026-11-30 decision 1;
// trial_mail_controller.go has the whole design): trial_converted and
// trial_ended from the daily task, once per trial, and trial_payment_failed
// from the Stripe dunning for a failed first charge after a trial. Each in the
// reader's language (trial_mail_strings.go).

import (
	"context"
	"fmt"
	htmltemplate "html/template"
	"slices"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
)

const (
	// a trial_converted notice goes for a first payment taken in the last
	// three days, the days a missed run leaves behind included
	trialConvertedLookback = 3 * day
	// a paid window this long after the trial's end is a new subscription,
	// not the trial's conversion (the stores retry a failed first charge for
	// weeks)
	trialConversionMaxDelay = 30 * day
	// trial_ended waits a day past the trial's end for the report of a first
	// charge, and covers the days a missed run leaves behind
	trialEndedDelay    = 1 * day
	trialEndedLookback = 3 * day
	// trial_converted retries a failed Stripe read of the invoice while its
	// payment is younger than this, then goes without the amount
	trialConvertedAmountRetry = 2 * day
)

// ----- the end confirmations -----

// trialOutcome is a trial's end confirmation the daily task owes.
type trialOutcome struct {
	Trial     *model.TrialWindow
	Converted bool
}

// trialOutcomesDue are the end confirmations due in the run at `now`, on
// `stores`: trial_converted for a trial whose first payment (within
// trialConversionMaxDelay of its end) was taken in the last
// trialConvertedLookback; trial_ended for a trial that ended
// trialEndedDelay to trialEndedDelay + trialEndedLookback ago with no
// payment, unless its network has an open Stripe payment failure (the
// dunning's first-charge notice owns it).
func trialOutcomesDue(trials []*model.TrialWindow, openFailures map[server.Id]bool, stores []string, now time.Time) []*trialOutcome {
	outcomes := []*trialOutcome{}
	for _, trial := range trials {
		if !slices.Contains(stores, trial.Store) {
			continue
		}
		if trial.Paid != nil {
			paidAt := trial.Paid.PaidAt
			if paidAt.After(now) || paidAt.Before(now.Add(-trialConvertedLookback)) || paidAt.After(trial.EndTime.Add(trialConversionMaxDelay)) {
				continue
			}
			outcomes = append(outcomes, &trialOutcome{Trial: trial, Converted: true})
			continue
		}
		if trial.EndTime.Before(now.Add(-trialEndedDelay-trialEndedLookback)) || !trial.EndTime.Before(now.Add(-trialEndedDelay)) {
			continue
		}
		if openFailures[trial.NetworkId] {
			continue
		}
		outcomes = append(outcomes, &trialOutcome{Trial: trial})
	}
	return outcomes
}

// trialOutcomeKey is the outbox key of a trial's confirmation: one per trial.
func trialOutcomeKey(trial *model.TrialWindow) string {
	return fmt.Sprintf("trial_outcome/%s/%s/%d", trial.NetworkId, trial.Store, trial.StartTime.Unix())
}

// appleMinorAmount is an App Store ledger price (milliunits) in the
// currency's minor unit.
func appleMinorAmount(milliunits int64, currency string) int64 {
	if stripeZeroDecimalCurrencies[strings.ToLower(currency)] {
		return milliunits / 1000
	}
	return milliunits / 10
}

// trialConvertedStripeInvoiceFunc reads a paid Stripe invoice's amount and
// currency. Replaceable by tests.
var trialConvertedStripeInvoiceFunc = func(ctx context.Context, invoiceId string) (amount int64, currency string, err error) {
	invoice, err := stripeDunningFetchInvoice(ctx, invoiceId, stripeDunningSettingsFunc())
	if err != nil {
		return 0, "", err
	}
	return invoice.AmountDue, invoice.Currency, nil
}

// trialConvertedAmount is the first payment of a converted trial, as
// trial_converted states it: the Stripe invoice's (read from Stripe), the App
// Store ledger's price; 0 when unknown (Play's revenue is a placeholder).
// retry: the Stripe read failed while the payment is young enough to try
// again in the next run.
func trialConvertedAmount(ctx context.Context, trial *model.TrialWindow, now time.Time) (amount int64, currency string, retry bool) {
	paid := trial.Paid
	switch trial.Store {
	case model.OnboardingStoreStripe:
		if paid.TransactionId == "" {
			return 0, "", false
		}
		amount, currency, err := trialConvertedStripeInvoiceFunc(ctx, paid.TransactionId)
		if err != nil {
			if now.Sub(paid.PaidAt) < trialConvertedAmountRetry {
				glog.Warningf("[service_reminders]trial converted: invoice %s: %s; trying again next run\n", paid.TransactionId, err)
				return 0, "", true
			}
			return 0, "", false
		}
		return amount, currency, false
	case model.OnboardingStoreApple:
		if paid.PriceMilliunits != nil && 0 < *paid.PriceMilliunits && paid.Currency != "" {
			return appleMinorAmount(*paid.PriceMilliunits, paid.Currency), strings.ToLower(paid.Currency), false
		}
	}
	return 0, "", false
}

// ----- the reader -----

// trialMailReader is where a network's confirmation is written: the reader's
// locale as the campaigns choose theirs (the first of the reader's languages a
// trial locale serves, else their purchases' country's, else English), the
// zone their device reported ("" for none), and the mail policy's outcomes
// the network kept (nil when unknown).
func trialMailReader(ctx context.Context, networkId server.Id) (locale string, timeZone string, outcomes *onboarding.MailOutcomes) {
	mailContext, reader := reengagementContextReader(ctx, networkId)
	chosen, _ := onboarding.ChooseTemplateLocale(reader.Languages, trialMailLocales, model.Onboarding().EffectiveMailLanguageSettings())
	return trialMailLocale(chosen), mailContext.TimeZone, mailContext.Outcomes
}

// trialMailDate is a calendar date in the reader's zone as the campaign
// emails write one (onboarding.FormatDateLocale's numeric forms; Persian and
// Turkish theirs).
func trialMailDate(locale string, timeZone string, t time.Time) string {
	if t.IsZero() {
		return ""
	}
	local := t.In(model.GiftOrderLocation(timeZone))
	switch trialMailLocale(locale) {
	case "fa":
		return local.Format("2006/01/02")
	case "tr":
		return local.Format("02.01.2006")
	}
	return onboarding.FormatDateLocale(local, local.Location(), locale)
}

// trialMailFuncs are a confirmation's template functions: `T` (the text in
// its language) and `Upper` (the text part's headline).
func trialMailFuncs(funcs texttemplate.FuncMap, base *BaseTemplate, locale string) {
	base.Funcs(funcs)
	funcs["T"] = func(key string, args ...string) string {
		return trialMailText(locale, key, args...)
	}
	funcs["Upper"] = strings.ToUpper
}

// trialMailQuestionsHtml is the support line with its address linked.
func trialMailQuestionsHtml(locale string) htmltemplate.HTML {
	const address = "support@ur.io"
	escaped := htmltemplate.HTMLEscapeString(trialMailText(locale, "common.questions"))
	link := `<a class="ur-link" href="mailto:` + address + `" style="color:#0039de; text-decoration:underline;">` + address + `</a>`
	return htmltemplate.HTML(strings.Replace(escaped, address, link, 1))
}

// ----- trial_converted -----

// TrialConvertedTemplate confirms that a free trial turned into a paid
// subscription: the amount charged and how to manage or cancel it.
type TrialConvertedTemplate struct {
	Lang     string `json:"language"`
	TimeZone string `json:"time_zone,omitempty"`
	// apple | play | stripe
	Store        string    `json:"store"`
	TrialEndTime time.Time `json:"trial_end_time"`
	// the first payment in the currency's minor unit; 0 when unknown
	Amount   int64  `json:"amount,omitempty"`
	Currency string `json:"currency,omitempty"`
	BaseTemplate
}

func (self *TrialConvertedTemplate) Name() string {
	return "trial_converted"
}

func (self *TrialConvertedTemplate) Language() string {
	return trialMailLocale(self.Lang)
}

func (self *TrialConvertedTemplate) Funcs(funcs texttemplate.FuncMap) {
	trialMailFuncs(funcs, &self.BaseTemplate, self.Language())
}

func (self *TrialConvertedTemplate) Title() string {
	return trialMailText(self.Language(), "converted.title")
}

func (self *TrialConvertedTemplate) Date() string {
	return trialMailDate(self.Language(), self.TimeZone, self.TrialEndTime)
}

func (self *TrialConvertedTemplate) Stripe() bool {
	return self.Store == model.OnboardingStoreStripe
}

// ChargedLine is what was charged: the amount when known, else the price the
// reader saw.
func (self *TrialConvertedTemplate) ChargedLine() string {
	amount := ""
	if 0 < self.Amount && self.Currency != "" {
		amount = stripeFormatAmount(self.Amount, self.Currency)
	}
	switch self.Store {
	case model.OnboardingStoreStripe:
		if amount != "" {
			return trialMailText(self.Language(), "converted.charged.stripe", "amount", amount)
		}
		return trialMailText(self.Language(), "converted.charged.unknown.stripe")
	case model.OnboardingStoreApple:
		if amount != "" {
			return trialMailText(self.Language(), "converted.charged.apple", "amount", amount)
		}
		return trialMailText(self.Language(), "converted.charged.unknown.apple")
	default:
		return trialMailText(self.Language(), "converted.charged.unknown.play")
	}
}

// ManageLine is where the store that bills the reader manages and cancels it.
func (self *TrialConvertedTemplate) ManageLine() string {
	switch self.Store {
	case model.OnboardingStoreApple:
		return trialMailText(self.Language(), "converted.manage.apple")
	case model.OnboardingStorePlay:
		return trialMailText(self.Language(), "converted.manage.play")
	default:
		return trialMailText(self.Language(), "converted.manage.stripe")
	}
}

func (self *TrialConvertedTemplate) ManageUrl() string {
	return StripeUpdatePaymentMethodUrl
}

func (self *TrialConvertedTemplate) QuestionsHtml() htmltemplate.HTML {
	return trialMailQuestionsHtml(self.Language())
}

// ----- trial_ended -----

// TrialEndedTemplate confirms that a free trial ended with nothing charged,
// and what happens now.
type TrialEndedTemplate struct {
	Lang         string    `json:"language"`
	TimeZone     string    `json:"time_zone,omitempty"`
	Store        string    `json:"store"`
	TrialEndTime time.Time `json:"trial_end_time"`
	// the free plan's daily data, preformatted ("30 GiB")
	DailyDataGb string `json:"daily_data_gb"`
	// what the network's hosted proxies do without Pro (model.HostedProxies),
	// as of the time the mail was queued; empty until they are a part of Pro
	HostedProxies        string    `json:"hosted_proxies,omitempty"`
	HostedProxiesEndTime time.Time `json:"hosted_proxies_end_time,omitzero"`
	BaseTemplate
}

func (self *TrialEndedTemplate) Name() string {
	return "trial_ended"
}

func (self *TrialEndedTemplate) Language() string {
	return trialMailLocale(self.Lang)
}

func (self *TrialEndedTemplate) Funcs(funcs texttemplate.FuncMap) {
	trialMailFuncs(funcs, &self.BaseTemplate, self.Language())
}

func (self *TrialEndedTemplate) Title() string {
	return trialMailText(self.Language(), "ended.title")
}

func (self *TrialEndedTemplate) Date() string {
	return trialMailDate(self.Language(), self.TimeZone, self.TrialEndTime)
}

// ProxiesLine is what happens to the reader's hosted proxies now.
func (self *TrialEndedTemplate) ProxiesLine() string {
	switch self.HostedProxies {
	case model.HostedProxiesGrace:
		return trialMailText(
			self.Language(),
			"ended.proxies.grace",
			"date", trialMailDate(self.Language(), self.TimeZone, self.HostedProxiesEndTime),
		)
	case model.HostedProxiesProRequired:
		return trialMailText(self.Language(), "ended.proxies.pro")
	default:
		return trialMailText(self.Language(), "ended.proxies")
	}
}

// PlansUrl is where Pro starts again: ur.io's subscription page.
func (self *TrialEndedTemplate) PlansUrl() string {
	return StripeUpdatePaymentMethodUrl
}

func (self *TrialEndedTemplate) QuestionsHtml() htmltemplate.HTML {
	return trialMailQuestionsHtml(self.Language())
}

// trialEndedDailyData is the free plan's daily data as the template states it.
func trialEndedDailyData() string {
	return onboarding.FormatGb(float64(model.Pro().Free.Data) / float64(model.Gib))
}

// ----- trial_payment_failed -----

// TrialPaymentFailedTemplate is the dunning's notice when the first charge
// after a free trial fails (subscription_stripe_dunning.go): the trial's end,
// the amount, the retry, and where offered a one-time crypto year. It stands
// in for subscription_payment_failed, whose copy speaks of a renewal.
type TrialPaymentFailedTemplate struct {
	Lang         string    `json:"language"`
	TimeZone     string    `json:"time_zone,omitempty"`
	TrialEndTime time.Time `json:"trial_end_time"`
	// the final notice rather than the first
	Final bool `json:"final,omitempty"`
	// the payment waits on the customer to confirm it with their bank (3D
	// Secure) rather than having been declined
	ActionRequired bool `json:"action_required,omitempty"`
	// the invoice's Stripe-hosted payment page, or ""
	HostedInvoiceUrl string `json:"hosted_invoice_url,omitempty"`
	// the amount due in the currency's minor unit, and its code
	AmountDue int64  `json:"amount_due"`
	Currency  string `json:"currency"`
	// Stripe's next automatic attempt; nil when it will not retry again
	NextAttemptTime *time.Time `json:"next_attempt_time,omitempty"`
	// the crypto line: the reader's country may get an offer by email
	// (onboarding.yml policy), where ur.io's one-time crypto year is offered
	Crypto bool `json:"crypto,omitempty"`
	BaseTemplate
}

func (self *TrialPaymentFailedTemplate) Name() string {
	return "trial_payment_failed"
}

func (self *TrialPaymentFailedTemplate) Language() string {
	return trialMailLocale(self.Lang)
}

func (self *TrialPaymentFailedTemplate) Funcs(funcs texttemplate.FuncMap) {
	trialMailFuncs(funcs, &self.BaseTemplate, self.Language())
}

func (self *TrialPaymentFailedTemplate) t(key string, args ...string) string {
	return trialMailText(self.Language(), key, args...)
}

func (self *TrialPaymentFailedTemplate) Title() string {
	if self.ActionRequired {
		return self.t("failed.title.action")
	}
	return self.t("failed.title")
}

func (self *TrialPaymentFailedTemplate) Subject() string {
	if self.Final {
		return self.t("failed.eyebrow.final") + ": " + self.Title()
	}
	if self.ActionRequired {
		return self.t("failed.subject.action")
	}
	return self.t("failed.subject")
}

func (self *TrialPaymentFailedTemplate) Preheader() string {
	if self.ActionRequired {
		return self.t("failed.preheader.action")
	}
	return self.t("failed.preheader")
}

func (self *TrialPaymentFailedTemplate) Eyebrow() string {
	if self.Final {
		return self.t("failed.eyebrow.final")
	}
	return self.t("failed.eyebrow")
}

func (self *TrialPaymentFailedTemplate) Amount() string {
	return stripeFormatAmount(self.AmountDue, self.Currency)
}

func (self *TrialPaymentFailedTemplate) Date() string {
	return trialMailDate(self.Language(), self.TimeZone, self.TrialEndTime)
}

func (self *TrialPaymentFailedTemplate) NextDate() string {
	if self.NextAttemptTime == nil || self.NextAttemptTime.IsZero() {
		return ""
	}
	return trialMailDate(self.Language(), self.TimeZone, *self.NextAttemptTime)
}

// Message is the notice's paragraph: what happened, the next attempt, and
// what keeps Pro.
func (self *TrialPaymentFailedTemplate) Message() string {
	amount := self.Amount()
	parts := []string{}
	switch {
	case self.ActionRequired && self.Final:
		parts = append(parts, self.t("failed.intro.action.final", "amount", amount))
	case self.ActionRequired:
		parts = append(parts, self.t("failed.intro.action", "date", self.Date(), "amount", amount))
	case self.Final:
		parts = append(parts, self.t("failed.intro.final", "amount", amount))
	default:
		parts = append(parts, self.t("failed.intro", "date", self.Date(), "amount", amount))
	}
	if next := self.NextDate(); next != "" && !self.ActionRequired {
		parts = append(parts, self.t("failed.next", "next_date", next))
	}
	if !self.ActionRequired && !self.Final {
		parts = append(parts, self.t("failed.keep"))
	}
	separator := " "
	switch self.Language() {
	case "ja", "zh", "zh-HK":
		separator = ""
	}
	return strings.Join(parts, separator)
}

// Button is the notice's one button: the invoice's page (pay, or confirm
// with the bank) when there is one, else ur.io's Manage Subscription.
func (self *TrialPaymentFailedTemplate) ButtonUrl() string {
	if self.HostedInvoiceUrl != "" {
		return self.HostedInvoiceUrl
	}
	return StripeUpdatePaymentMethodUrl
}

func (self *TrialPaymentFailedTemplate) ButtonLabel() string {
	switch {
	case self.HostedInvoiceUrl == "":
		return self.t("failed.button.update")
	case self.ActionRequired:
		return self.t("failed.button.confirm")
	}
	return self.t("failed.button.pay")
}

func (self *TrialPaymentFailedTemplate) UpdatePaymentUrl() string {
	return StripeUpdatePaymentMethodUrl
}

// CryptoLine is the one-time crypto year, for a declined first charge where
// offered; "" otherwise.
func (self *TrialPaymentFailedTemplate) CryptoLine() string {
	if !self.Crypto || self.ActionRequired {
		return ""
	}
	return self.t("failed.crypto")
}

// Note is the muted line under the buttons.
func (self *TrialPaymentFailedTemplate) Note() string {
	note := self.t("failed.note.manage")
	if self.HostedInvoiceUrl != "" {
		if self.ActionRequired {
			note = self.t("failed.note.action")
		} else {
			note = self.t("failed.note.invoice")
		}
	}
	ignore := self.t("failed.note.ignore")
	if self.ActionRequired {
		ignore = self.t("failed.note.ignore.action")
	}
	separator := " "
	switch self.Language() {
	case "ja", "zh", "zh-HK":
		separator = ""
	}
	return note + separator + ignore
}

func (self *TrialPaymentFailedTemplate) Why() string {
	if self.ActionRequired {
		return self.t("failed.why.action")
	}
	return self.t("failed.why")
}

func (self *TrialPaymentFailedTemplate) QuestionsHtml() htmltemplate.HTML {
	return trialMailQuestionsHtml(self.Language())
}

// ----- the dunning's first charge -----

// A trial's first charge: its invoice is made when the free period ends.
// Stripe makes it at trial_end; a few hours either way covers clock and
// processing slack, and a renewal a year later is far outside.
const (
	stripeTrialFirstChargeEarly = 1 * time.Hour
	stripeTrialFirstChargeLate  = 2 * day
)

// stripeTrialFirstChargeEnd is when the free trial ended when the failing
// invoice is the subscription's first charge after it: the subscription had a
// trial and the invoice was made at its end. ok false for any other invoice,
// a renewal among them, also one after days paid ahead.
func stripeTrialFirstChargeEnd(invoice *stripeDunningInvoice, sub *stripeDunningSubscription) (trialEnd time.Time, ok bool) {
	if invoice == nil || sub == nil || sub.TrialEnd <= 0 || invoice.Created <= 0 || stripePaidAheadInvoice(sub.Metadata, sub.TrialEnd) != "" {
		return time.Time{}, false
	}
	trialEnd = time.Unix(sub.TrialEnd, 0).UTC()
	created := time.Unix(invoice.Created, 0).UTC()
	if created.Before(trialEnd.Add(-stripeTrialFirstChargeEarly)) || trialEnd.Add(stripeTrialFirstChargeLate).Before(created) {
		return time.Time{}, false
	}
	return trialEnd, true
}

// stripeTrialFirstChargeFailure is what the dunning needs to send a failed trial
// first charge's notice: the trial's end and the reader.
type stripeTrialFirstChargeFailure struct {
	TrialEndTime time.Time
	Lang         string
	TimeZone     string
	Crypto       bool
}

// stripeDunningTrialFirstCharge is the trial notice's facts when the failing
// invoice is the first charge after the subscription's trial and the trial
// notices are on (service_reminders trial_ending for Stripe); nil otherwise,
// and the dunning sends its renewal notice as before.
func stripeDunningTrialFirstCharge(ctx context.Context, invoice *stripeDunningInvoice, sub *stripeDunningSubscription, networkId server.Id) *stripeTrialFirstChargeFailure {
	trialEnd, ok := stripeTrialFirstChargeEnd(invoice, sub)
	if !ok || !trialEndingStoreEnabled(model.Reengagement().ServiceReminders, model.OnboardingStoreStripe) {
		return nil
	}
	locale, timeZone, outcomes := trialMailReader(ctx, networkId)
	return &stripeTrialFirstChargeFailure{
		TrialEndTime: trialEnd,
		Lang:         locale,
		TimeZone:     timeZone,
		Crypto:       trialMailCryptoAllowed(outcomes),
	}
}

// trialMailCryptoAllowed is whether the notice may name the one-time crypto
// year: only where the mail policy lets an offer go under the kept outcomes
// (onboarding.yml policy; unknown outcomes may not).
func trialMailCryptoAllowed(outcomes *onboarding.MailOutcomes) bool {
	return model.Onboarding().MailPolicy().OfferAllowed(outcomes)
}

// message is the notice the failure owes, to `email`: the account's, else the
// invoice's (stripeDunningRecipientInTx). The reader is the network's either
// way.
func (self *stripeTrialFirstChargeFailure) message(networkId server.Id, email string, notice stripePaymentFailedNotice, invoice *stripeDunningInvoice, hostedInvoiceUrl string) *accountMessage {
	return &accountMessage{
		key:       stripePaymentFailedNoticeKey(invoice.Id, notice),
		networkId: &networkId,
		userAuth:  email,
		template: &TrialPaymentFailedTemplate{
			Lang:             self.Lang,
			TimeZone:         self.TimeZone,
			TrialEndTime:     self.TrialEndTime,
			Final:            notice == stripePaymentFailedNoticeFinal,
			ActionRequired:   invoice.PaymentActionRequired,
			HostedInvoiceUrl: hostedInvoiceUrl,
			AmountDue:        invoice.AmountDue,
			Currency:         invoice.Currency,
			NextAttemptTime:  invoice.nextAttemptTime(),
			Crypto:           self.Crypto,
		},
	}
}

// ----- the daily task's part -----

// runTrialConfirmations queues the end confirmations the trials in `rows`
// owe now, on `stores` (runTrialMail). With send false it only counts.
func runTrialConfirmations(ctx context.Context, rows []*model.TrialRenewalRow, stores []string, now time.Time, send bool, result *ServiceRemindersResult) {
	trials := model.ClassifyTrialWindows(rows)
	stripeNetworkIds := []server.Id{}
	for _, trial := range trials {
		if trial.Store == model.OnboardingStoreStripe && trial.Paid == nil {
			stripeNetworkIds = append(stripeNetworkIds, trial.NetworkId)
		}
	}
	openFailures := model.NetworksWithOpenStripePaymentFailure(ctx, stripeNetworkIds)
	for _, outcome := range trialOutcomesDue(trials, openFailures, stores, now) {
		if !send {
			if outcome.Converted {
				result.TrialConverted++
			} else {
				result.TrialEnded++
			}
			continue
		}
		trial := outcome.Trial
		locale, timeZone, _ := trialMailReader(ctx, trial.NetworkId)
		var template Template
		if outcome.Converted {
			amount, currency, retry := trialConvertedAmount(ctx, trial, now)
			if retry {
				continue
			}
			template = &TrialConvertedTemplate{
				Lang:         locale,
				TimeZone:     timeZone,
				Store:        trial.Store,
				TrialEndTime: trial.EndTime,
				Amount:       amount,
				Currency:     currency,
			}
		} else {
			hostedProxies := model.NetworkHostedProxiesWithoutPro(ctx, trial.NetworkId, now)
			template = &TrialEndedTemplate{
				Lang:                 locale,
				TimeZone:             timeZone,
				Store:                trial.Store,
				TrialEndTime:         trial.EndTime,
				DailyDataGb:          trialEndedDailyData(),
				HostedProxies:        hostedProxies.State,
				HostedProxiesEndTime: hostedProxies.EndTime,
			}
		}
		if addServiceReminder(ctx, trial.NetworkId, trialOutcomeKey(trial), template) {
			if outcome.Converted {
				result.TrialConverted++
			} else {
				result.TrialEnded++
			}
		}
	}
}
