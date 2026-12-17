// SPDX-License-Identifier: MPL-2.0

// Package reengagement holds the re-engagement email program's decisions
// (mmm/reengagement/PLAN.md "THE SEQUENCES"): which stream a network is in,
// what each step does at send time, which "what changed" items apply, and the
// template params. Pure, like onboarding/campaign.go: the controller loads the
// facts, talks to Brevo and the scheduler, and records what happened.
package reengagement

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/server/onboarding"
)

// Streams. A network is in at most one episode at a time.
const (
	// connected before, then 30 days without a connection
	StreamLapsed = "lapsed"
	// signed up with email, never connected, onboarding over (day 30)
	StreamNeverActivated = "never_activated"
	// answered "it didn't work" / "stopped working" / "too slow"; one mail
	// when a fix for its platform ships
	StreamFix = "fix"
	// paid for Pro, which ended and was not renewed
	StreamWinback = "winback"
)

// Steps: the flow steps the tokens and events carry (onboarding/token.go). R3
// is the last step of an episode. There is no sunset check after it: nobody is
// removed from marketing for not answering R3 (owner, 2026-11-15). A task left
// from before that, for the old "end" step, is an unknown step and exits done.
const (
	StepR1 = onboarding.StepR1
	StepR2 = onboarding.StepR2
	StepR3 = onboarding.StepR3
	StepN1 = onboarding.StepN1
	StepF1 = onboarding.StepF1
	StepW1 = onboarding.StepW1
)

// Templates (mmm/reengagement/templates/<template>/<variant>), uploaded to
// Brevo as reengagement/<template>/<variant>/<locale>.
const (
	TemplateR1News    = "r1_news"
	TemplateR2Reason  = "r2_reason"
	TemplateR3Keep    = "r3_keep"
	TemplateN1Nudge   = "n1_nudge"
	TemplateW1Winback = "w1_winback"
)

const (
	VariantLapsed      = "lapsed"
	VariantFixFollowup = "fix_followup"
	VariantDefault     = "default"
	VariantNotNeeded   = "not_needed"
	VariantTrust       = "trust"
	VariantOffer       = "offer"
)

// The R2 one-tap reasons.
const (
	ReasonStopped   = "stopped"
	ReasonSlow      = "slow"
	ReasonNotNeeded = "not_needed"
	ReasonSwitched  = "switched"
	ReasonOther     = "other"
)

// R2Reasons is the order of R2's buttons (reason_url_1..5).
var R2Reasons = []string{ReasonStopped, ReasonSlow, ReasonNotNeeded, ReasonSwitched, ReasonOther}

// IsR2Reason reports whether reason is one of R2's buttons.
func IsR2Reason(reason string) bool {
	for _, r := range R2Reasons {
		if r == reason {
			return true
		}
	}
	return false
}

// AppReason is the reason the apps' feedback screen understands for a
// re-engagement answer (it knows the onboarding four), so the screen opens
// pre-filled; the precise answer is recorded server-side either way.
func AppReason(reason string) string {
	switch reason {
	case ReasonStopped, ReasonSlow:
		return onboarding.ReasonNotWorking
	case ReasonNotNeeded:
		return onboarding.ReasonNotNeeded
	default:
		return onboarding.ReasonOther
	}
}

// Actions.
const (
	ActionSend = "send"
	// a holdout network: the step is recorded as a virtual send at the same
	// moment, so both arms run on the same clock
	ActionVirtual = "virtual"
	ActionSkip    = "skip"
	ActionExit    = "exit"
	// a fact the step needs cannot be read now (the outbound stream's team
	// store or complaint counts, a release that has not reached the reader's
	// platform yet): nothing is sent, and the step runs again after a backoff
	// (RetryAt)
	ActionRetry = "retry"
)

// Exit reasons.
const (
	ExitNoEmail          = "no_email"
	ExitNetworkDeleted   = "network_deleted"
	ExitOptOut           = "opt_out"
	ExitSuppressed       = "suppressed"
	ExitBounced          = "bounced"
	ExitComplained       = "complained"
	ExitPro              = "pro"
	ExitOnboardingActive = "onboarding_active"
	ExitReactivated      = "reactivated"
	// the reader answered and the answer routed it elsewhere (fix list,
	// quiet, suppressed)
	ExitAnswered = "answered"
	// clicked or answered without reconnecting before R3
	ExitEngaged = "engaged"
	ExitCapped  = "capped"
	ExitDone    = "done"
	// the episode opened with no arm: every arm of its test, or of the
	// program-wide holdout, was paused, and a stopped experiment mails nothing
	// (onboarding.AssignmentStopped)
	ExitPaused = "paused"
)

// Suppression reasons this program applies (account_preferences.marketing_suppressed_reason):
// only the reader's own "I switched to another VPN" answer. Silence never
// suppresses: the day-60 sunset after R3 was dropped (owner, 2026-11-15).
const (
	SuppressSwitched = "switched"
)

// Suppression reasons an operator records with `bringyourctl reengagement
// suppress`. No connection lifts them.
const (
	// the account holder said they are in a sanctioned country (factury
	// support/RUN-MAIN.md §9; owner, 2026-11-13)
	SuppressSanctions = "sanctions"
	// the network belongs to a sign-up cohort that automation made
	SuppressAutomatedSignup = "automated_signup"
)

// OperatorSuppressions are the reasons `bringyourctl reengagement suppress`
// accepts.
func OperatorSuppressions() []string {
	return []string{SuppressSanctions, SuppressAutomatedSignup}
}

// LiftableSuppressions are the reasons a connection lifts: the program's own
// ("switched"); never a bounce, complaint, unsubscribe or an operator's
// suppression.
func LiftableSuppressions() []string {
	return []string{SuppressSwitched}
}

// LiftableSuppression reports whether a connection lifts the suppression
// (LiftableSuppressions).
func LiftableSuppression(reason string) bool {
	return slices.Contains(LiftableSuppressions(), reason)
}

// Schedule holds the day offsets and limits (reengagement.yml `schedule`).
type Schedule struct {
	DormantDays      int
	R2AfterR1Days    int
	R3Day            int
	NeverActiveDay   int
	NKeepAfterN1Days int
	CooldownDays     int
	QuietDays        int
	FixWindowDays    int
	WinbackDays      int
	// how long Apple and Google may still retry a failed renewal after the
	// recorded window ends (billing retry, grace and account hold): W1 waits
	// at least this long on those stores (PLAN.md "Billing failures are not
	// churn")
	StoreRetryDays int
	// how long a "Keep me posted" click is recorded as the reader's choice
	// (network_reengagement.keep_until); no step decides on it
	KeepDays   int
	MinGapDays int
	MaxPerYear int
	SendHour   int
	SendWindow string
}

// DefaultSchedule is PLAN.md's: lapse at 30 days, R2 a week after R1, R3 at
// day 30 as the episode's last email; never-activated at day 30 after
// sign-up; 180 days between episodes; W1 30 days after Pro ended (60 on the
// stores, which retry failed renewals that long); a week between marketing
// emails; six re-engagement emails a year at most.
var DefaultSchedule = Schedule{
	DormantDays:      30,
	R2AfterR1Days:    7,
	R3Day:            30,
	NeverActiveDay:   30,
	NKeepAfterN1Days: 30,
	CooldownDays:     180,
	QuietDays:        180,
	FixWindowDays:    180,
	WinbackDays:      30,
	StoreRetryDays:   60,
	KeepDays:         365,
	MinGapDays:       7,
	MaxPerYear:       6,
	SendHour:         10,
	SendWindow:       "09:00-20:00",
}

// WithDefaults fills unset (zero) fields from DefaultSchedule.
func (s Schedule) WithDefaults() Schedule {
	d := DefaultSchedule
	pick := func(v int, def int) int {
		if v <= 0 {
			return def
		}
		return v
	}
	s.DormantDays = pick(s.DormantDays, d.DormantDays)
	s.R2AfterR1Days = pick(s.R2AfterR1Days, d.R2AfterR1Days)
	s.R3Day = pick(s.R3Day, d.R3Day)
	s.NeverActiveDay = pick(s.NeverActiveDay, d.NeverActiveDay)
	s.NKeepAfterN1Days = pick(s.NKeepAfterN1Days, d.NKeepAfterN1Days)
	s.CooldownDays = pick(s.CooldownDays, d.CooldownDays)
	s.QuietDays = pick(s.QuietDays, d.QuietDays)
	s.FixWindowDays = pick(s.FixWindowDays, d.FixWindowDays)
	s.WinbackDays = pick(s.WinbackDays, d.WinbackDays)
	s.StoreRetryDays = pick(s.StoreRetryDays, d.StoreRetryDays)
	s.KeepDays = pick(s.KeepDays, d.KeepDays)
	s.MinGapDays = pick(s.MinGapDays, d.MinGapDays)
	s.MaxPerYear = pick(s.MaxPerYear, d.MaxPerYear)
	if s.SendHour <= 0 || 23 < s.SendHour {
		s.SendHour = d.SendHour
	}
	if strings.TrimSpace(s.SendWindow) == "" {
		s.SendWindow = d.SendWindow
	}
	return s
}

// WinbackAfterDays is how many days after a supporter window's recorded end
// W1 goes. Stripe, crypto, x402 and manual windows record their end with our
// 30-day grace already in it (Pro stops at end_time), so W1 goes WinbackDays
// after it. App Store and Play windows end at the store's expiry, and the store
// may still be retrying a failed renewal: W1 waits for the later of WinbackDays
// and StoreRetryDays.
func (s Schedule) WinbackAfterDays(graceInEnd bool) int {
	if graceInEnd || s.StoreRetryDays <= s.WinbackDays {
		return s.WinbackDays
	}
	return s.StoreRetryDays
}

// Facts is what a step decision reads, loaded at send time.
type Facts struct {
	Stream string

	// ----- global -----
	HasEmail       bool
	NetworkExists  bool
	ProductUpdates bool
	Suppressed     bool
	Bounced        bool
	Complained     bool
	Pro            bool
	Holdout        bool
	// the episode's experiment stopped before it opened: it has no arm
	// (ExitPaused)
	Paused bool
	// the mail policy's exit (onboarding/policy.go), or ""
	PolicyExit       string
	OnboardingActive bool
	SentLastYear     int

	// ----- progress in the episode -----
	// a connection since the episode began (never-activated: ever)
	Reactivated bool
	// a re-engagement landing click since the episode began
	Clicked bool
	// the R2 answer in this episode, or ""
	Reason string
	// the onboarding feedback email's answer (onboarding.Reason*), for N1
	OnboardingReason string
	// N1's setup help (never_activated.go): it has a Brevo template; the
	// stream's hard-bounce stop is latched; the reader's app is older than
	// the release with the connection fixes, so the button is the update
	SetupHelpTemplate bool
	StreamStopped     bool
	SetupUpdate       bool
	// the "what changed" items that apply to the network now
	Highlights []string
	// the lapsed R3 template (r3_reconnect/lapsed) has Brevo ids: until the
	// release uploads it, the lapsed R3 ends the episode without mail
	ReconnectTemplate bool
	// W1: the comeback offer may be issued for this network (store, country,
	// once per 12 months, never for anyone who never paid)
	OfferAllowed bool
	// stream T's own facts (trial.go)
	Trial TrialFacts
	// the outbound stream's own facts (outbound.go)
	Outbound OutboundFacts
}

// Decision is what a step does.
type Decision struct {
	Action     string
	Template   string
	Variant    string
	ExitReason string
	NextStep   string
	// days after the episode start
	NextDay int
	// apply this marketing suppression with the exit (only an answer does:
	// RouteAnswer's "switched")
	Suppress string
	// the network joins the fix list with this reason
	JoinFix string
	// quiet for the schedule's QuietDays
	Quiet bool
	// the version whose switch is on without a person's confirmation of its
	// needs (the outbound stream, §5): it sends nothing, and the controller
	// logs that it would have
	UnconfirmedVariant string
}

// GlobalExit is the exit that applies before any step, or "".
func GlobalExit(f Facts) string {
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
	case f.Pro:
		return ExitPro
	case f.OnboardingActive:
		return ExitOnboardingActive
	}
	return ""
}

// Decide applies the plan's table to one step of the network's stream.
func Decide(step string, f Facts, s Schedule) Decision {
	if f.Stream == StreamTrial {
		return DecideTrial(step, f, s)
	}
	if f.Stream == StreamOutbound {
		return DecideOutbound(step, f, s)
	}
	s = s.WithDefaults()
	if reason := GlobalExit(f); reason != "" {
		return Decision{Action: ActionExit, ExitReason: reason}
	}
	if 0 < s.MaxPerYear && s.MaxPerYear <= f.SentLastYear {
		return Decision{Action: ActionExit, ExitReason: ExitCapped}
	}
	mail := func(template string, variant string, next string, nextDay int) Decision {
		action := ActionSend
		if f.Holdout {
			action = ActionVirtual
		}
		return Decision{Action: action, Template: template, Variant: variant, NextStep: next, NextDay: nextDay}
	}
	exit := func(reason string) Decision {
		return Decision{Action: ActionExit, ExitReason: reason}
	}

	switch f.Stream {
	case StreamLapsed:
		if f.Reactivated {
			return exit(ExitReactivated)
		}
		switch step {
		case StepR1:
			if 0 < len(f.Highlights) {
				return mail(TemplateR1News, VariantLapsed, StepR2, s.R2AfterR1Days)
			}
			// nothing changed for this network: the reason ask takes R1's day
			return Decision{Action: ActionSkip, NextStep: StepR2, NextDay: 0}
		case StepR2:
			if f.Reason != "" {
				return exit(ExitAnswered)
			}
			return mail(TemplateR2Reason, VariantLapsed, StepR3, s.R3Day)
		case StepR3:
			if f.Reason != "" || f.Clicked {
				return exit(ExitEngaged)
			}
			// the last email of the episode, which ends with it: the one-tap
			// reconnect (reconnect.go), no permission ask. Never r3_keep, and
			// never a send without a template, which would retry for ever
			if !f.ReconnectTemplate {
				return exit(ExitNoTemplate)
			}
			return mail(TemplateR3Reconnect, VariantLapsed, "", 0)
		}
	case StreamNeverActivated:
		if f.Reactivated {
			return exit(ExitReactivated)
		}
		// the stream's hard-bounce stop (never_activated.go), for both arms
		if f.StreamStopped {
			return exit(ExitStreamStopped)
		}
		switch step {
		case StepN1:
			switch onboarding.FeedbackReasonCode(f.OnboardingReason) {
			case onboarding.ReasonNotNeeded:
				return mail(TemplateN1Nudge, VariantNotNeeded, StepR3, s.NKeepAfterN1Days)
			case onboarding.ReasonTrust:
				return mail(TemplateN1Nudge, VariantTrust, StepR3, s.NKeepAfterN1Days)
			case onboarding.ReasonNotWorking:
				return Decision{Action: ActionExit, ExitReason: ExitAnswered, JoinFix: onboarding.ReasonNotWorking}
			default:
				// no answer: the setup help, the episode's only email. It
				// replaced r3_keep, "Should I keep writing to you?" (owner,
				// 2026-11-30). Until its template is uploaded the episode
				// ends without mail, never a send that fails and retries
				if !f.SetupHelpTemplate {
					return exit(ExitSetupHelpNoTemplate)
				}
				return mail(TemplateN1Nudge, VariantSetupHelp, "", 0)
			}
		case StepR3:
			if f.Clicked {
				return exit(ExitEngaged)
			}
			return mail(TemplateR3Keep, VariantDefault, "", 0)
		}
	case StreamFix:
		if step == StepF1 {
			if f.Reactivated {
				return exit(ExitReactivated)
			}
			if len(f.Highlights) == 0 {
				return exit(ExitDone)
			}
			return mail(TemplateR1News, VariantFixFollowup, "", 0)
		}
	case StreamWinback:
		if step == StepW1 {
			variant := VariantDefault
			if f.OfferAllowed {
				variant = VariantOffer
			}
			return mail(TemplateW1Winback, variant, "", 0)
		}
	}
	return exit(ExitDone)
}

// Answer is what an R2 reason does to the network (recorded when it is
// tapped): end the episode and route the network.
type Answer struct {
	// the episode exits with this reason ("" = it continues)
	ExitReason string
	JoinFix    string
	Quiet      bool
	Suppress   string
}

// RouteAnswer maps an R2 reason to its effect (PLAN.md "What the R2 answers
// do").
func RouteAnswer(reason string) Answer {
	switch reason {
	case ReasonStopped, ReasonSlow:
		return Answer{ExitReason: ExitAnswered, JoinFix: reason}
	case ReasonNotNeeded:
		return Answer{ExitReason: ExitAnswered, Quiet: true}
	case ReasonSwitched:
		return Answer{ExitReason: ExitAnswered, Suppress: SuppressSwitched}
	case ReasonOther:
		// the feedback form opens with the reason; the episode ends quietly
		return Answer{ExitReason: ExitEngaged}
	}
	return Answer{}
}

// ----- the "what changed" items -----

// The highlight ids the templates have a paragraph for.
const (
	HighlightConnectionFixes  = "connection_fixes"
	HighlightConnectionRegion = "connection_region"
	HighlightPostQuantum      = "post_quantum"
	HighlightOutages          = "outages"
)

// TemplateHighlights is the template paragraphs' order.
var TemplateHighlights = []string{HighlightConnectionFixes, HighlightConnectionRegion, HighlightPostQuantum, HighlightOutages}

// Highlight is one configured "what changed" item (reengagement.yml
// `highlights`).
type Highlight struct {
	Id string
	// empty = every platform
	Platforms []string
	// empty = every country
	Countries []string
	// when the change reached each platform's installable build; "*" for
	// every platform at once. A platform without a date hasn't got it.
	Released map[string]time.Time
	// only for networks whose last connection fell in [From, To)
	LastConnectFrom *time.Time
	LastConnectTo   *time.Time
	// the reasons a fix answers (stopped, slow, not_working); empty = it is
	// news only, not a fix follow-up
	Fixes []string
}

func containsFold(list []string, v string) bool {
	for _, x := range list {
		if strings.EqualFold(strings.TrimSpace(x), v) {
			return true
		}
	}
	return false
}

func (h *Highlight) releasedAt(platform string) (time.Time, bool) {
	if t, ok := h.Released[platform]; ok {
		return t, true
	}
	t, ok := h.Released["*"]
	return t, ok
}

// applies reports whether the item is news to a network on `platform` in
// `country` whose news starts at `since` (its last connection, or its
// answer), as of now.
func (h *Highlight) applies(platform string, country string, since time.Time, lastConnect *time.Time, now time.Time) bool {
	if 0 < len(h.Platforms) && !containsFold(h.Platforms, platform) {
		return false
	}
	if 0 < len(h.Countries) && !containsFold(h.Countries, country) {
		return false
	}
	released, ok := h.releasedAt(platform)
	if !ok || released.After(now) || !released.After(since) {
		return false
	}
	if h.LastConnectFrom != nil || h.LastConnectTo != nil {
		if lastConnect == nil {
			return false
		}
		if h.LastConnectFrom != nil && lastConnect.Before(*h.LastConnectFrom) {
			return false
		}
		if h.LastConnectTo != nil && !lastConnect.Before(*h.LastConnectTo) {
			return false
		}
	}
	return true
}

// NewsHighlights are the template items that are news to a lapsed network:
// released for its platform (and country) after its last connection.
func NewsHighlights(highlights []*Highlight, platform string, country string, lastConnect time.Time, now time.Time) []string {
	out := []string{}
	for _, id := range TemplateHighlights {
		for _, h := range highlights {
			if h != nil && h.Id == id && h.applies(platform, country, lastConnect, &lastConnect, now) {
				out = append(out, id)
				break
			}
		}
	}
	return out
}

// FixHighlights are the items that answer a network's reported problem:
// fixes for its reason, released for its platform after the answer.
func FixHighlights(highlights []*Highlight, platform string, country string, reason string, answeredAt time.Time, now time.Time) []string {
	out := []string{}
	for _, id := range TemplateHighlights {
		for _, h := range highlights {
			if h != nil && h.Id == id && containsFold(h.Fixes, reason) && h.applies(platform, country, answeredAt, nil, now) {
				out = append(out, id)
				break
			}
		}
	}
	return out
}

// ----- send time -----

// SendAt places a step in a reader's own zone (SendAtZone).
func SendAt(startedAt time.Time, day int, loc *time.Location, s Schedule, now time.Time) time.Time {
	return SendAtZone(startedAt, day, onboarding.ZoneSendZone(loc), s, now)
}

// SendAtZone places a step: `day` days after the episode start, at the
// schedule's hour in the zone's location, clamped into the send window as the
// zone narrows it (a country's zone keeps the window inside every populated
// zone of the country), and never in the past.
func SendAtZone(startedAt time.Time, day int, zone onboarding.SendZone, s Schedule, now time.Time) time.Time {
	s = s.WithDefaults()
	loc := zone.Loc()
	w := sendWindow(zone, s)
	local := startedAt.In(loc)
	anchor := time.Date(local.Year(), local.Month(), local.Day(), s.SendHour, 0, 0, 0, loc)
	at := onboarding.SendAt(anchor, day, loc, w)
	if at.Before(now) {
		// due already (a late scan, a retry): the next window edge
		at = onboarding.DueSendAt(now, loc, w)
	}
	return at
}

// sendWindow is the schedule's send window as the zone narrows it.
func sendWindow(zone onboarding.SendZone, s Schedule) onboarding.SendWindow {
	w, err := onboarding.ParseSendWindow(s.SendWindow)
	if err != nil {
		w = onboarding.DefaultSendWindow
	}
	return zone.Window(w)
}

// ----- the one-email-a-week rule -----

// A deferred step runs again no sooner than DeferRetryMin after the run that
// deferred it, the wait doubling with each deferral in a row up to
// DeferRetryMax (DeferBackoff).
const (
	DeferRetryMin = time.Minute
	DeferRetryMax = 24 * time.Hour
)

// DeferBackoff is the least wait after a run that defers a step that was
// already deferred `deferrals` times in a row: DeferRetryMin, doubling with
// each deferral, at most DeferRetryMax.
func DeferBackoff(deferrals int) time.Duration {
	backoff := DeferRetryMin
	for i := 0; i < deferrals && backoff < DeferRetryMax; i++ {
		backoff *= 2
	}
	return min(backoff, DeferRetryMax)
}

// GapDeferral applies the one-email-a-week rule (MinGapDays, across both
// programs) to a step about to mail at now, after the network's last
// campaign email at lastSend (nil: none). While the gap runs, the step is
// deferred, and at is when it runs again: the send hour on the day the gap
// ends, as SendAtZone places it, or the gap's end when that is later, moved
// to the window's next opening while the window is closed. The step then
// runs again once, after the gap. at is also never sooner than
// DeferBackoff(deferrals) after now, so a step that keeps finding the gap
// running backs off. And it is never later than the window's first opening
// one gap after now, so a last send stamped ahead of the clock cannot hold
// the step for longer.
//
// The deferral took SendAtZone's placement alone. That lands inside the gap
// whenever the gap ends later in the day than the send hour: on the gap's
// last day the placement is the next window edge, a minute on, so the step
// ran every minute until the gap ended.
func GapDeferral(lastSend *time.Time, deferrals int, zone onboarding.SendZone, s Schedule, now time.Time) (at time.Time, deferred bool) {
	if lastSend == nil {
		return time.Time{}, false
	}
	s = s.WithDefaults()
	gap := time.Duration(s.MinGapDays) * 24 * time.Hour
	earliest := lastSend.Add(gap)
	if !now.Before(earliest) {
		return time.Time{}, false
	}
	at = SendAtZone(earliest, 0, zone, s, now)
	if at.Before(earliest) {
		at = earliest
	}
	if floor := now.Add(DeferBackoff(deferrals)); at.Before(floor) {
		at = floor
	}
	if ceiling := now.Add(gap); ceiling.Before(at) {
		at = ceiling
	}
	return sendWindow(zone, s).NextOpen(at, zone.Loc()), true
}

// RetryAt is when a step that could not read a fact it needs (ActionRetry)
// runs again: DeferBackoff(retries) after now, and at least minWait after
// now (non-positive: no floor of its own), moved to the window's next
// opening while the window is closed. A step that keeps failing backs off to
// DeferRetryMax.
func RetryAt(retries int, minWait time.Duration, zone onboarding.SendZone, s Schedule, now time.Time) time.Time {
	s = s.WithDefaults()
	wait := DeferBackoff(retries)
	if wait < minWait {
		wait = minWait
	}
	return sendWindow(zone, s).NextOpen(now.Add(wait), zone.Loc())
}

// ----- params -----

// ParamsInput is the data one send renders from.
type ParamsInput struct {
	Template string
	Variant  string
	Locale   string
	Location *time.Location
	Now      time.Time

	SiteUrl     string
	Token       string
	CompanyLine string
	DailyDataGb float64

	LastConnectAt *time.Time
	ReasonAt      *time.Time
	ProEndedAt    *time.Time
	// R3 reconnect: the reader's app is older than a change the email names,
	// so the button opens the new version (ReconnectUpdate)
	ReconnectUpdate bool
	// the comeback offer's real expiry (W1 offer)
	OfferExpiresAt *time.Time

	Highlights []string
	// N1's setup help (never_activated.go): the reader's device name in the
	// template's language (onboarding.DeviceName), and whether the button
	// is the update (onboarding.AppUpdateDue)
	SetupPlatform string
	SetupUpdate   bool
	// the post-quantum fix is live (n1 trust)
	PqReady bool
	// Apple lists a win-back offer for the subscription (W1)
	AppleOfferHint bool
	// T1: the trial's free period end, and the Pro plan's hosted proxy cap
	TrialEndAt *time.Time
	ProProxies int
}

// CtaSlug is the landing slug of a template's button.
func CtaSlug(template string, variant string) string {
	switch template {
	case TemplateR1News:
		if variant == VariantFixFollowup {
			return onboarding.SlugUpdate
		}
		return onboarding.SlugConnect
	case TemplateR3Keep:
		return onboarding.SlugKeep
	case TemplateN1Nudge:
		if variant == VariantTrust {
			return onboarding.SlugLearn
		}
		return onboarding.SlugConnect
	case TemplateW1Winback:
		return onboarding.SlugWinback
	case TemplateR3Reconnect:
		// connect; update when the app is out of date (ReconnectSlug)
		return onboarding.SlugConnect
	case TemplateR2Reason:
		return onboarding.SlugFeedback
	}
	return onboarding.SlugConnect
}

func flag(on bool) string {
	if on {
		return "1"
	}
	return ""
}

// BuildParams is exactly the manifest's keys for the template and variant
// (mmm/reengagement/templates/<template>/<variant>/manifest.json).
func BuildParams(in ParamsInput) map[string]string {
	site := strings.TrimRight(in.SiteUrl, "/")
	cta := site + "/o/" + CtaSlug(in.Template, in.Variant) + "?t=" + in.Token
	day := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return onboarding.FormatDayLocale(*t, in.Location, in.Locale, in.Now)
	}
	data := onboarding.FormatGb(in.DailyDataGb)
	highlights := func(p map[string]string, withAny bool) {
		any := false
		for _, id := range TemplateHighlights {
			on := containsFold(in.Highlights, id)
			p["hl_"+id] = flag(on)
			any = any || on
		}
		if withAny {
			p["hl_any"] = flag(any)
		}
	}
	p := map[string]string{"company_line": in.CompanyLine}
	if IsOutboundTemplate(in.Template) {
		// the outbound stream's templates (outbound.go)
		outboundParams(p, in)
		return p
	}
	switch in.Template {
	case TemplateR1News:
		p["cta_url"] = cta
		if in.Variant == VariantFixFollowup {
			p["reason_date"] = day(in.ReasonAt)
			highlights(p, false)
		} else {
			p["last_connect_date"] = day(in.LastConnectAt)
			p["daily_data_gb"] = data
			highlights(p, true)
		}
	case TemplateR2Reason:
		p["last_connect_date"] = day(in.LastConnectAt)
		for i, reason := range R2Reasons {
			p["reason_url_"+strconv.Itoa(i+1)] = onboarding.FeedbackUrl(in.SiteUrl, in.Token, "why="+reason)
		}
	case TemplateR3Keep:
		p["cta_url"] = cta
		p["daily_data_gb"] = data
	case TemplateN1Nudge:
		p["cta_url"] = cta
		switch in.Variant {
		case VariantTrust:
			p["pq_ready"] = flag(in.PqReady)
		case VariantSetupHelp:
			// the onboarding campaign's setup help copy: Connect, or the
			// update for an app older than the connection fixes. The landing
			// page routes by the url's slug; the token keeps connect
			p["cta_url"] = onboarding.SetupHelpCtaUrl(in.SiteUrl, in.Token, in.SetupUpdate)
			p["daily_data_gb"] = data
			p["platform"] = in.SetupPlatform
			p["update"] = flag(in.SetupUpdate)
		default:
			p["daily_data_gb"] = data
		}
	case TemplateW1Winback:
		p["cta_url"] = cta
		p["pro_ended_date"] = day(in.ProEndedAt)
		p["daily_data_gb"] = data
		if in.Variant == VariantOffer {
			expires := ""
			if in.OfferExpiresAt != nil {
				expires = onboarding.FormatDateTimeLocale(*in.OfferExpiresAt, in.Location, in.Locale)
			}
			p["offer_expires_at"] = expires
		} else {
			p["apple_offer_hint"] = flag(in.AppleOfferHint)
		}
	case TemplateR3Reconnect:
		reconnectParams(p, in)
	case TemplateT1Pro:
		p["cta_url"] = cta
		p["daily_data_gb"] = data
		trialParams(p, in)
	}
	return p
}
