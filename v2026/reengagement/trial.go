// SPDX-License-Identifier: MPL-2.0

package reengagement

// Stream T, the trial-to-paid stream (campaigns review 2026-11-30 §4 item 2;
// owner decision 2026-11-30 "Emails + in-app status + reminder"): one
// campaign email, T1, early in a free Pro trial, that says what Pro adds,
// with one button into the app. It is campaign mail under the mail policy,
// like the other streams. The trial-ending reminder and the end
// confirmations are account mail (controller/service_reminders_controller.go),
// not part of this stream.
//
// T1 lands one to two days into the trial (TrialMailFrom to TrialMailBefore
// after the trial started) or not at all: the daily scan opens an episode for
// the trials that started on the UTC day before yesterday (TrialScanWindow),
// and the episode's first step goes at the reader's send hour on the scan
// day, as every stream's does. That puts T1 24 to 72 hours after the trial
// started, in every zone (trial_test.go walks the zones); a scan that runs
// late, or a step that keeps failing, exits the episode instead of mailing on
// day three.

import (
	"strings"
	"time"

	"github.com/urnetwork/server/v2026/onboarding"
)

// The stream, its one step and its template.
const (
	// a network in its first free Pro trial
	StreamTrial = "trial"
	StepT1      = onboarding.StepT1
	// mmm/reengagement/templates/t1_pro/default, uploaded to Brevo as
	// reengagement/t1_pro/default/<locale>
	TemplateT1Pro = "t1_pro"
)

// How far into the trial T1 may go: from TrialMailFrom after the trial
// started, and before TrialMailBefore ("trial day 1 or 2").
const (
	TrialMailFrom   = 24 * time.Hour
	TrialMailBefore = 72 * time.Hour
)

// The exits of stream T, besides the shared ones (no email, network deleted,
// opt-out, suppressed, the mail policy's, complained, bounced, capped).
const (
	// the trial no longer runs: Pro ended, or its free period is over
	ExitTrialNotRunning = "trial_not_running"
	// a paid window started since the trial began: it converted already
	ExitTrialPaid = "trial_paid"
	// another campaign email went within the schedule's MinGapDays: T1 is
	// never deferred, since a deferred T1 would land outside its days
	ExitTrialRecentMail = "trial_recent_mail"
	// T1 would go TrialMailBefore or more after the trial started
	ExitTrialLate = "trial_late"
	// T1 would go sooner than TrialMailFrom after the trial started; the
	// scan window rules this out, so it only guards a clock or scan fault
	ExitTrialEarly = "trial_early"
	// T1's template has no Brevo id yet: until the release uploads it and
	// writes its ids, the step ends the episode without mail (both arms)
	ExitTrialNoTemplate = "trial_no_template"
)

// TrialFacts are stream T's own facts, loaded at the step.
type TrialFacts struct {
	// the network's first trial window: when it started, when its free
	// period ends, and on which store (stripe, apple, google)
	StartedAt time.Time
	EndAt     time.Time
	Market    string
	// a trial window was found for the episode
	Found bool
	// a paid supporter window started at or after the trial's start
	Paid bool
	// another campaign email (either program) went within MinGapDays
	RecentMail bool
	// t1_pro/default has an uploaded Brevo template
	TemplateReady bool
	// the step's own clock
	Now time.Time
}

// Running is whether the trial is still on at its Now: the network is Pro,
// the free period has not ended, and nothing was paid yet.
func (t TrialFacts) Running(pro bool) bool {
	return t.Found && pro && !t.Paid && t.Now.Before(t.EndAt)
}

// trialGlobalExit is stream T's global exit, or "": the shared exits in the
// shared order, except Pro (a trialist is Pro) and an onboarding sequence
// still running (most trials start on the day of sign-up, while the
// onboarding sequence runs; the sequence itself exits as Pro at its next
// step).
func trialGlobalExit(f Facts) string {
	switch {
	case !f.HasEmail:
		return ExitNoEmail
	case !f.NetworkExists:
		return ExitNetworkDeleted
	case f.Paused:
		return ExitPaused
	case !f.ProductUpdates:
		return ExitOptOut
	case f.Suppressed:
		return ExitSuppressed
	case f.PolicyExit != "":
		return f.PolicyExit
	case f.Complained:
		return ExitComplained
	case f.Bounced:
		return ExitBounced
	}
	return ""
}

// DecideTrial applies stream T's rules to one step. Decide calls it for every
// step of a trial episode.
func DecideTrial(step string, f Facts, s Schedule) Decision {
	s = s.WithDefaults()
	exit := func(reason string) Decision {
		return Decision{Action: ActionExit, ExitReason: reason}
	}
	if reason := trialGlobalExit(f); reason != "" {
		return exit(reason)
	}
	if 0 < s.MaxPerYear && s.MaxPerYear <= f.SentLastYear {
		return exit(ExitCapped)
	}
	if step != StepT1 {
		return exit(ExitDone)
	}
	t := f.Trial
	switch {
	case !t.TemplateReady:
		return exit(ExitTrialNoTemplate)
	case t.Found && t.Paid:
		return exit(ExitTrialPaid)
	case !t.Running(f.Pro):
		return exit(ExitTrialNotRunning)
	case t.Now.Sub(t.StartedAt) < TrialMailFrom:
		return exit(ExitTrialEarly)
	case TrialMailBefore <= t.Now.Sub(t.StartedAt):
		return exit(ExitTrialLate)
	case t.RecentMail:
		return exit(ExitTrialRecentMail)
	}
	action := ActionSend
	if f.Holdout {
		action = ActionVirtual
	}
	// the episode's only email
	return Decision{Action: action, Template: TemplateT1Pro, Variant: VariantDefault}
}

// TrialScanWindow is the trial starts a scan on the UTC day `today` (its
// 00:00) opens episodes for: [from, to) is the UTC day before yesterday, and
// catchUp days before it when a scan was missed. With the first step at the
// reader's send hour on the scan day, T1 then goes 24 to 72 hours after the
// trial started in every zone (DecideTrial exits the rest).
func TrialScanWindow(today time.Time, catchUp time.Duration) (from time.Time, to time.Time) {
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	to = today.Add(-24 * time.Hour)
	from = to.Add(-24*time.Hour - catchUp)
	return from, to
}

// trialParams are t1_pro's params besides the shared ones.
func trialParams(p map[string]string, in ParamsInput) {
	end := ""
	if in.TrialEndAt != nil {
		end = onboarding.FormatDayLocale(*in.TrialEndAt, in.Location, in.Locale, in.Now)
	}
	p["trial_end_date"] = end
	proxies := ""
	if 0 < in.ProProxies {
		proxies = onboarding.FormatCount(in.ProProxies, in.Locale)
	}
	p["pro_proxies"] = proxies
}

// ----- the trial windows -----

// The stores whose windows can be trials, as subscription_renewal names them.
const (
	TrialMarketStripe = "stripe"
	TrialMarketApple  = "apple"
	TrialMarketGoogle = "google"
)

// The window shapes of a trial (the subscription metrics' classification,
// model/subscription_metrics_revenue_model.go): shorter than the shortest
// paid period, and on Google Play at least the days Play adds.
const (
	trialMaxPeriod   = 27 * 24 * time.Hour
	trialMinPlayDays = 2 * 24 * time.Hour
	// the day of slack the App Store's and Play's windows carry past their
	// expiry
	trialStoreGrace = 24 * time.Hour
	// a paid window is at least this long (a Play window shorter than this
	// is the days Play adds around a trial)
	trialPaidMinPeriod = 21 * 24 * time.Hour
)

// TrialRenewalWindow is one supporter window as the trial queries read it: the
// subscription_renewal row with, for an App Store row, its ledger price
// (apple_subscription_transaction.price_milliunits, nil without a ledger row)
// and, for a Stripe row, the paid period's end as the subscription metrics
// read it (subscriptionMetricsPaidEndSql).
type TrialRenewalWindow struct {
	Market              string
	StartTime           time.Time
	EndTime             time.Time
	NetRevenueNanoCents int64
	// the App Store ledger's price, in milliunits of its currency
	PriceMilliunits *int64
	// the Stripe window's paid period end
	PaidEndTime time.Time
}

// TrialWindowEnd classifies a window the way the trial queries' SQL does
// (model/reengagement_trial_model.go reengagementTrialWindowSql): whether it
// is a free trial, and when its free period ends.
//   - Stripe: a $0 window whose paid period ends within 27 days of its start;
//     the free period ends with the paid period.
//   - App Store: a ledger price of 0 on a window with revenue (the marker
//     revenue), whose expiry (its end less the day of slack) is within 27 days
//     of its start; the free period ends at the expiry.
//   - Google Play: a window with revenue whose expiry is 2 to 27 days after
//     its start; the free period ends at the expiry.
func TrialWindowEnd(w TrialRenewalWindow) (end time.Time, trial bool) {
	switch strings.ToLower(w.Market) {
	case TrialMarketStripe:
		if w.NetRevenueNanoCents == 0 && w.PaidEndTime.Before(w.StartTime.Add(trialMaxPeriod)) {
			return w.PaidEndTime, true
		}
	case TrialMarketApple:
		expiry := w.EndTime.Add(-trialStoreGrace)
		if w.PriceMilliunits != nil && *w.PriceMilliunits == 0 && 0 < w.NetRevenueNanoCents && expiry.Before(w.StartTime.Add(trialMaxPeriod)) {
			return expiry, true
		}
	case TrialMarketGoogle:
		expiry := w.EndTime.Add(-trialStoreGrace)
		if 0 < w.NetRevenueNanoCents && !expiry.Before(w.StartTime.Add(trialMinPlayDays)) && expiry.Before(w.StartTime.Add(trialMaxPeriod)) {
			return expiry, true
		}
	}
	return time.Time{}, false
}

// TrialPaidWindow is whether a window is a paid period for stream T's "converted
// already" exit: revenue, at least trialPaidMinPeriod long, and not a trial.
func TrialPaidWindow(w TrialRenewalWindow) bool {
	if _, trial := TrialWindowEnd(w); trial {
		return false
	}
	return 0 < w.NetRevenueNanoCents && trialPaidMinPeriod <= w.EndTime.Sub(w.StartTime)
}
