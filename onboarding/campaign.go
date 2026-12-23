// SPDX-License-Identifier: MPL-2.0

package onboarding

// The onboarding email campaign state machine (mmm/onboarding/PLAN.md "THE
// EMAIL SEQUENCE"). This file is pure: it decides what a step does from facts
// the controller loads, and where the next send lands in the network's local
// time. Nothing here touches the database or Brevo, so every branch has a unit
// test.
//
// The trimmed sequence (owner 2026-12-21, "approved go ahead and merge"; option
// C of the unsubscribe investigation that followed email_sequence_2's guardrail
// breach), which cuts the mail to networks that never connected and the late
// emails:
//   - a network that never connected gets E1 and the day 7 setup help
//     (TemplateE4bSetupHelp, on either path) and nothing else: E2's
//     not-activated nudge and the not-activated feedback email (E3b, E4a) are
//     gone, and the setup help now carries the one-tap "what got in the way?"
//     reasons and says it is the last setup email;
//   - a connected network on path B gets E2, the E3b feedback and the E4b
//     offer; on path A, E2 and E3a;
//   - E4a's feedback (day 6, path A) and E5b's last chance (day 11, path B)
//     are dropped. A row still waiting on e5 ends as done.
// In the never-connected offer test's control arm (offer_gate.go), day 7
// still sends the offer instead of the setup help, as the test requires.

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Steps of the sequence. Paths share the step names; the day offset and the
// template differ by path (A saw the in-app offer, B did not).
const (
	StepE1 = "e1"
	StepE2 = "e2"
	StepE3 = "e3"
	StepE4 = "e4"
	StepE5 = "e5"
)

// Paths. PathA = the welcome offer was issued in-app (the network saw the
// offer screen); PathB = it was not, so the campaign issues it by email (E4b).
const (
	PathA = "A"
	PathB = "B"
)

// Templates are the mmm/onboarding/templates/<step> names, uploaded to Brevo
// as onboarding/<template>/<variant>/<locale>.
const (
	TemplateE1Connect    = "e1_connect"
	TemplateE2Widget     = "e2_widget"
	TemplateE3LastChance = "e3_last_chance"
	TemplateE4Feedback   = "e4_feedback"
	TemplateE4bOffer     = "e4b_offer"
)

// Template variants.
const (
	VariantDefault      = "default"
	VariantActivated    = "activated"
	VariantNotActivated = "not_activated"
	VariantEngaged      = "engaged"
	// E2's habit email on a platform without a widget (windows, linux, web):
	// the browser extension pinned to the toolbar, or the app started with
	// the computer (mmm/ONBOARDING-RETENTION.md P18)
	VariantDesktop = "desktop"
)

// Openings of the shared last-chance template (params.opening).
const (
	OpeningJoined   = "joined"
	OpeningLastNote = "last_note"
)

// Exit reasons recorded on the network_onboarding row.
const (
	ExitNoEmail        = "no_email"
	ExitHoldout        = "holdout"
	ExitPaused         = "paused"
	ExitOptOut         = "opt_out"
	ExitPro            = "pro"
	ExitNetworkDeleted = "network_deleted"
	ExitBounced        = "bounced"
	ExitComplained     = "complained"
	ExitDone           = "done"
	// marketing mail is suppressed for the network (a bounce or complaint on
	// any program, a re-engagement "switched" answer, an operator's
	// suppression): account_preferences.marketing_suppressed_at
	ExitSuppressed = "suppressed"
)

// Actions of a decision.
const (
	ActionSend = "send"
	ActionSkip = "skip"
	ActionExit = "exit"
	// nothing goes now: the same step runs again at Decision.At
	ActionDefer = "defer"
)

// Schedule is the day offset of every step from the account email, per path,
// and the local send window (onboarding.yml schedule.*).
type Schedule struct {
	E1Day  int
	E2Day  int
	E3aDay int
	// path A's E4: since the trimmed sequence, the setup help for a network
	// that never connected (E4a's feedback is dropped), on day 7 as path B's
	E4aDay int
	E3bDay int
	E4bDay int
	// E5b is dropped in the trimmed sequence: no step is scheduled on it. The
	// field stays so a config that still names e5b_day parses
	E5bDay int
	// "HH:MM-HH:MM" local; sends outside it are clamped to its edges
	SendWindow string
}

// DefaultSchedule is the plan's table, trimmed (owner 2026-12-21): E4 is day 7
// on both paths.
var DefaultSchedule = Schedule{
	E1Day:      1,
	E2Day:      3,
	E3aDay:     4,
	E4aDay:     7,
	E3bDay:     5,
	E4bDay:     7,
	E5bDay:     11,
	SendWindow: "08:00-21:00",
}

// Day is the offset in days of `step` on `path`, or -1 when the path has no
// such step (E5b was path B's alone and is dropped in the trimmed sequence).
func (s Schedule) Day(step string, path string) int {
	switch step {
	case StepE1:
		return s.E1Day
	case StepE2:
		return s.E2Day
	case StepE3:
		if path == PathA {
			return s.E3aDay
		}
		return s.E3bDay
	case StepE4:
		if path == PathA {
			return s.E4aDay
		}
		return s.E4bDay
	}
	return -1
}

// NextStep is the step after `step` on `path`, or "" when the sequence is over:
// E4 is the last step on both paths since the trimmed sequence (E5b is
// dropped), so `path` no longer changes the answer.
func NextStep(step string, path string) string {
	switch step {
	case "":
		return StepE1
	case StepE1:
		return StepE2
	case StepE2:
		return StepE3
	case StepE3:
		return StepE4
	}
	return ""
}

// Facts is everything a step decision looks at, loaded by the controller at
// send time (never earlier: conditions are re-evaluated when the task runs).
type Facts struct {
	// Path is the effective path now: A when an in-app offer exists, else the
	// row's path, else B. It is re-evaluated at every step.
	Path string

	// ----- global exits -----
	HasEmail       bool
	Holdout        bool // email.sequence variant is `holdout`
	Paused         bool // the row's (experiment, variant) is paused by the guardrail overlay, the row has no variant (AssignmentStopped), or it has no experiment, was never mailed, and no sequence test runs any more
	ProductUpdates bool // the sign-up preference; false after an unsubscribe too
	Pro            bool
	NetworkExists  bool
	Bounced        bool
	Complained     bool
	ComplainedStep string
	// marketing mail is suppressed for the network (every program)
	Suppressed bool
	// the mail policy's exit (policy.go: country and consent evidence), or ""
	PolicyExit string
	// the offer steps (E3a, E4b) may not go: the country gets no offers by
	// email, or the network's store cannot redeem the emailed offer yet
	NoOfferEmail bool

	// ----- step conditions -----
	// the row's platform: ios, macos, android, windows, linux, web; for a row
	// without one, the platform of the network's newest active client; ""
	// when neither is known
	Platform string
	// the distribution of Platform's app (session.ClientDistribution*): the
	// row's when Platform is the row's, "" when it came from the client's
	// device spec, which names no distribution. With Platform it decides who
	// bills the reader (StoreBilledPlatform) and whether the offer may be
	// emailed (OfferEmailWithheld)
	Distribution string
	// the network's newest active client is an app build with the home
	// screen widget (WidgetSettings.HasWidget): E2's widget email goes only
	// then
	WidgetBuild  bool
	HasConnected bool
	WidgetAdded  bool
	OfferState   string // "" (none) | active | redeemed | expired
	// the offer expires within LastChanceWindow of the send (OfferEndsSoon):
	// the last-chance email's "end tomorrow" holds
	OfferEndsSoon bool
	// when the active offer's last-chance email goes (LastChanceAt), set only
	// while that moment lies ahead: an in-app offer issued after sign-up
	// still has days left on E3a's day 4, and E3a waits for it
	LastChanceAt *time.Time
	// the desktop habit email (e2_widget/desktop) has a Brevo template: until
	// the release uploads it, a desktop network's E2 is skipped as before
	DesktopTemplate bool
	// the browser extension's hosted proxies are a part of Pro, which this
	// network does not have (model.NetworkHostedProxies): no email sends it to
	// the extension, in the 30 days that still work either
	ExtensionNeedsPro bool
	// an answer to the feedback step: the app's feedback form
	// (account_feedback, feedback.submitted) or a one-tap answer from the
	// feedback email (feedback.tapped)
	FeedbackSubmitted bool
	// a feedback email (e4_feedback) already went to the network. Before the
	// trimmed sequence a B -> A path flip let E4a send E3b's again; E3b is the
	// only feedback step now, and the check still keeps it to one
	FeedbackEmailSent bool
	// ----- the offer gate (offer_gate.go) -----
	// the never-connected offer test (surface offer.never_connected): its
	// experiment and the network's arm, "" when no test runs
	NeverConnectedExperiment string
	NeverConnectedArm        string
	// the setup help email (e4b_setup_help) has a Brevo template: until the
	// release uploads it, a never-connected network's day 7 sends nothing
	SetupHelpTemplate bool
	// recorded for the status tooling only: opens decide nothing (Apple Mail
	// Privacy Protection and proxies open every message; REVIEW.md finding 1)
	EmailOpens int
}

// Offer states, as model.OnboardingOfferState reports them.
const (
	OfferStateNone     = ""
	OfferStateActive   = "active"
	OfferStateRedeemed = "redeemed"
	OfferStateExpired  = "expired"
)

// LastChanceWindow is how near its end an offer must be for the last-chance
// email, whose subject says the free months "end tomorrow".
const LastChanceWindow = 36 * time.Hour

// OfferEndsSoon reports whether an offer expiring at expiresAt ends within
// LastChanceWindow of now, and has not ended yet.
func OfferEndsSoon(expiresAt time.Time, now time.Time) bool {
	left := expiresAt.Sub(now)
	return 0 < left && left <= LastChanceWindow
}

// LastChanceAt is when the last-chance email goes for an offer expiring at
// expiresAt: on the reader's local day before the expiry's, at the expiry's
// local time, clamped into the send window. "End tomorrow" then names the
// reader's next day, and with the default window the send falls 16 to 27
// hours before the expiry, inside LastChanceWindow, so OfferEndsSoon holds
// when it runs. Day arithmetic goes through time.Date in loc, as SendAt's
// does.
func LastChanceAt(expiresAt time.Time, loc *time.Location, w SendWindow) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	local := expiresAt.In(loc)
	return w.clampDay(time.Date(local.Year(), local.Month(), local.Day()-1, local.Hour(), local.Minute(), 0, 0, loc)).UTC()
}

// Decision is what a step does.
type Decision struct {
	Action   string
	Template string
	Variant  string
	// Opening is the last-chance template's opening (params.opening)
	Opening string
	// Browser is E2's desktop email's browser branch (params.browser): the
	// platform it was decided for is the web
	Browser bool
	// IssueOffer: issue the welcome offer by email before sending (E4b)
	IssueOffer bool
	// NoOfferEmail is Facts.NoOfferEmail at the send: the offer may not be
	// emailed to the network, so E1 leaves out its offer line (the offer
	// steps do not send at all then)
	NoOfferEmail bool
	// the App Store or Google Play bills the reader's app
	// (StoreBilledPlatform of Facts.Platform and Facts.Distribution), so the
	// offer emails name no price (params.store_billed). Decided on the
	// reader's app as the facts resolve it, not on the row alone: a row
	// recorded without a platform is often an Android app reader, who buys
	// through Google Play, and used to be quoted the Stripe price in USD
	StoreBilled bool
	// NeverConnectedExposure: this day 7 decision exposes the network to the
	// never-connected offer test (offer_gate.go): it never connected, is on
	// path B and has an assignment, whatever its arm and whatever is sent
	NeverConnectedExposure bool
	// ExitReason when Action == ActionExit
	ExitReason string
	// NextStep after this one on the effective path ("" = done); for
	// ActionDefer the step itself
	NextStep string
	// At is when a deferred step runs again (ActionDefer)
	At time.Time
}

// The web platform: a browser sign-up, whose app is the extension.
const PlatformWeb = "web"

// WidgetPlatform reports whether E2's activated email, which points at the
// widget on the home screen, fits the platform: a phone, iOS or Android, and
// then only when the reader's app build has the widget (Facts.WidgetBuild). A
// Mac has no home screen, in either distribution (the App Store build's
// widgets would sit on the desktop and in the Notification Center; the
// direct-download build has none), so a Mac reader gets the desktop email, as
// Windows, Linux and the web do (DesktopPlatform). An unknown platform ("")
// gets neither: the widget copy would be wrong on a computer and the desktop
// copy on a phone. Until the 2026-11-13 review the widget email went to every
// phone, to the App Store Mac and to an unknown platform, whatever the build.
func WidgetPlatform(platform string) bool {
	switch platform {
	case "ios", "android":
		return true
	}
	return false
}

// DesktopPlatform reports whether E2's desktop email fits the platform: the
// Windows, Linux and macOS apps, whose Settings have "Launch URnetwork on
// system startup" (the email's app branch), and the web, whose extension pins
// to the browser's toolbar (its browser branch).
func DesktopPlatform(platform string) bool {
	switch platform {
	case "windows", "linux", "macos", PlatformWeb:
		return true
	}
	return false
}

// engaged is the feedback-variant rule: the network connected. Opens used to
// count too (two or more), but machine opens (Apple Mail Privacy Protection,
// proxies) made a network that never connected "engaged", and its feedback
// email then said "You've connected on 0 of your first 6 days"
// (mmm/onboarding/REVIEW.md finding 1).
func engaged(f Facts) bool {
	return f.HasConnected
}

// GlobalExit is the exit that applies before any step, or "" when none does.
// Checked at send time for every step, in the plan's order.
func GlobalExit(f Facts) string {
	switch {
	case !f.HasEmail:
		return ExitNoEmail
	case !f.NetworkExists:
		return ExitNetworkDeleted
	case f.Holdout:
		return ExitHoldout
	case f.Paused:
		return ExitPaused
	case !f.ProductUpdates:
		return ExitOptOut
	case f.Suppressed:
		return ExitSuppressed
	case f.PolicyExit != "":
		return f.PolicyExit
	case f.Pro:
		return ExitPro
	case f.Complained:
		return ExitComplained
	case f.Bounced:
		return ExitBounced
	}
	return ""
}

// Decide applies the plan's table to one step. An unknown step exits as done.
func Decide(step string, f Facts) Decision {
	path := f.Path
	if path != PathA {
		path = PathB
	}
	if reason := GlobalExit(f); reason != "" {
		return Decision{Action: ActionExit, ExitReason: reason}
	}
	next := NextStep(step, path)
	skip := Decision{Action: ActionSkip, NextStep: next}
	send := func(template string, variant string) Decision {
		return Decision{Action: ActionSend, Template: template, Variant: variant, NoOfferEmail: f.NoOfferEmail,
			StoreBilled: StoreBilledPlatform(f.Platform, f.Distribution), NextStep: next}
	}
	feedback := func() Decision {
		// once per network, and only to a network that connected: the
		// not-activated feedback email is dropped in the trimmed sequence
		// (the setup help asks a never-connected network instead)
		if f.FeedbackSubmitted || f.FeedbackEmailSent || !engaged(f) {
			return skip
		}
		return send(TemplateE4Feedback, VariantEngaged)
	}
	// day 7 for a network that never connected: the setup help, which issues
	// no offer; nothing until the release uploads its template
	setupHelp := func() Decision {
		if !f.SetupHelpTemplate {
			return skip
		}
		return Decision{Action: ActionSend, Template: TemplateE4bSetupHelp, Variant: VariantDefault, NextStep: next}
	}

	switch step {
	case StepE1:
		// day 1: the first connection is the goal; a network that already
		// connected does not need the nudge
		if f.HasConnected {
			return skip
		}
		return send(TemplateE1Connect, VariantDefault)
	case StepE2:
		// day 3: activated -> the widget habit on a phone whose app has the
		// widget, unless one is added; the desktop habit on a computer or the
		// web; nothing on a phone without the widget or an unknown platform.
		// Not activated -> nothing: the trimmed sequence dropped E2's second
		// connect nudge (E1 and the day 7 setup help cover a network that
		// never connected)
		if !f.HasConnected {
			return skip
		}
		switch {
		case WidgetPlatform(f.Platform):
			if f.WidgetBuild && !f.WidgetAdded {
				return send(TemplateE2Widget, VariantActivated)
			}
		case DesktopPlatform(f.Platform):
			// windows, linux and macos: the desktop email, the app started
			// with the computer; the web: the extension pinned to the
			// toolbar, once the extension is linked (widget.added on the
			// web). Each once its template is uploaded
			// (mmm/ONBOARDING-RETENTION.md P18), and the extension's only
			// to a network that may use it
			if f.DesktopTemplate && (f.Platform != PlatformWeb || f.WidgetAdded && !f.ExtensionNeedsPro) {
				d := send(TemplateE2Widget, VariantDesktop)
				d.Browser = f.Platform == PlatformWeb
				return d
			}
		}
		return skip
	case StepE3:
		if path == PathA {
			// E3a day 4: the in-app offer's last day, still free. Only when the
			// offer does end within LastChanceWindow: the subject says
			// "tomorrow". An offer issued after sign-up has days left on day 4,
			// so E3a waits for its last day (mmm/ONBOARDING-RETENTION.md P7).
			// Only to a network that has connected (offer_gate.go; owner,
			// 2026-11-30): the never-connected offer test covers path B alone
			if f.OfferState == OfferStateActive && !f.NoOfferEmail && f.HasConnected {
				if f.OfferEndsSoon {
					d := send(TemplateE3LastChance, VariantDefault)
					d.Opening = OpeningJoined
					return d
				}
				if f.LastChanceAt != nil {
					return Decision{Action: ActionDefer, Template: TemplateE3LastChance, Variant: VariantDefault, Opening: OpeningJoined, NextStep: StepE3, At: *f.LastChanceAt}
				}
			}
			return skip
		}
		// E3b day 5: feedback, to a network that connected
		return feedback()
	case StepE4:
		if path == PathA {
			// path A's day 7: the setup help for a network that never
			// connected; a connected one is done after E3a (E4a's feedback is
			// dropped in the trimmed sequence)
			if f.HasConnected {
				return skip
			}
			return setupHelp()
		}
		// E4b day 7: issue the offer by email when none exists yet, and only
		// where the offer may be emailed and redeemed, to a network that has
		// connected or is in the never-connected test's control arm. Any
		// other never-connected network gets the setup help and no offer
		// (offer_gate.go; owner, 2026-11-30)
		exposed := neverConnectedExposure(f)
		if !OfferEmailAllowed(f) {
			// until the release uploads the setup help, day 7 sends nothing,
			// and still issues no offer
			d := setupHelp()
			d.NeverConnectedExposure = exposed
			return d
		}
		if f.OfferState == OfferStateNone && !f.NoOfferEmail {
			d := send(TemplateE4bOffer, VariantDefault)
			d.IssueOffer = true
			d.NeverConnectedExposure = exposed
			return d
		}
		d := skip
		d.NeverConnectedExposure = exposed
		return d
	}
	// E5b (day 11, path B) is dropped in the trimmed sequence: a row still
	// waiting on e5 ends here, as does an unknown step
	return Decision{Action: ActionExit, ExitReason: ExitDone}
}

// ----- send time -----

// SendWindow is the local window sends are clamped into.
type SendWindow struct {
	StartHour, StartMinute int
	EndHour, EndMinute     int
}

// DefaultSendWindow is 08:00-21:00.
var DefaultSendWindow = SendWindow{StartHour: 8, EndHour: 21}

// ParseSendWindow parses "HH:MM-HH:MM". Empty = the default; malformed = error.
func ParseSendWindow(value string) (SendWindow, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return DefaultSendWindow, nil
	}
	parts := strings.Split(value, "-")
	if len(parts) != 2 {
		return SendWindow{}, fmt.Errorf("send window %q is not HH:MM-HH:MM", value)
	}
	parse := func(s string) (int, int, error) {
		hm := strings.Split(strings.TrimSpace(s), ":")
		if len(hm) != 2 {
			return 0, 0, fmt.Errorf("send window time %q is not HH:MM", s)
		}
		h, err := strconv.Atoi(hm[0])
		if err != nil || h < 0 || 23 < h {
			return 0, 0, fmt.Errorf("send window hour %q", hm[0])
		}
		m, err := strconv.Atoi(hm[1])
		if err != nil || m < 0 || 59 < m {
			return 0, 0, fmt.Errorf("send window minute %q", hm[1])
		}
		return h, m, nil
	}
	sh, sm, err := parse(parts[0])
	if err != nil {
		return SendWindow{}, err
	}
	eh, em, err := parse(parts[1])
	if err != nil {
		return SendWindow{}, err
	}
	w := SendWindow{StartHour: sh, StartMinute: sm, EndHour: eh, EndMinute: em}
	if w.endMinutes() <= w.startMinutes() {
		return SendWindow{}, fmt.Errorf("send window %q ends before it starts", value)
	}
	return w, nil
}

func (w SendWindow) startMinutes() int { return w.StartHour*60 + w.StartMinute }
func (w SendWindow) endMinutes() int   { return w.EndHour*60 + w.EndMinute }

// NextOpen is the first moment from `at` on when the window is open in `loc`:
// `at` itself inside the window (both edges count, as in SendAt's clamp), else
// the next window start: that day's before the window, the next day's after
// it.
func (w SendWindow) NextOpen(at time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	local := at.In(loc)
	minutes := local.Hour()*60 + local.Minute()
	if minutes < w.startMinutes() {
		return time.Date(local.Year(), local.Month(), local.Day(), w.StartHour, w.StartMinute, 0, 0, loc).UTC()
	}
	if w.endMinutes() < minutes {
		return time.Date(local.Year(), local.Month(), local.Day()+1, w.StartHour, w.StartMinute, 0, 0, loc).UTC()
	}
	return at.UTC()
}

// SendAt places a step: the sign-up's local hour and minute, `day` days later,
// clamped into the window. Local means `loc` (the network's time zone, or UTC
// when unknown, which is why the clamp exists). Day arithmetic goes through
// time.Date in `loc`, so a DST change between sign-up and the step keeps the
// wall-clock hour rather than shifting it.
func SendAt(createdAt time.Time, day int, loc *time.Location, w SendWindow) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	local := createdAt.In(loc)
	return w.clampDay(time.Date(local.Year(), local.Month(), local.Day()+day, local.Hour(), local.Minute(), 0, 0, loc)).UTC()
}

// clampDay moves a local time into the window on its own day: before the
// window to its start, after it to its end.
func (w SendWindow) clampDay(at time.Time) time.Time {
	minutes := at.Hour()*60 + at.Minute()
	if minutes < w.startMinutes() {
		return time.Date(at.Year(), at.Month(), at.Day(), w.StartHour, w.StartMinute, 0, 0, at.Location())
	}
	if w.endMinutes() < minutes {
		return time.Date(at.Year(), at.Month(), at.Day(), w.EndHour, w.EndMinute, 0, 0, at.Location())
	}
	return at
}

// DueSendAt is where a step that is already due goes (a long retry, a late
// enable, a late scan): right away while the window is open (a minute on once
// `now` is past the minute's start), else the next window start. Past the
// window's end that is the next morning: SendAt's same-day clamp lands in the
// past there, and sending a minute on would mail at night.
func DueSendAt(now time.Time, loc *time.Location, w SendWindow) time.Time {
	at := SendAt(now, 0, loc, w)
	if at.Before(now) {
		at = now.Add(time.Minute)
	}
	return w.NextOpen(at, loc)
}

// MinSendGap is the least time between two onboarding emails to one network.
// The schedule's steps are a day or more apart; a step that runs late (an E3a
// that waited for the offer's last day, a long retry, a late enable) must not
// send the next one minutes after it.
const MinSendGap = 20 * time.Hour

// NextSendAt places the next step: its day on the schedule (SendAt), the next
// window opening when that has passed (DueSendAt), and, when this step sent
// an email at sentAt, no sooner than MinSendGap after it.
func NextSendAt(createdAt time.Time, day int, sentAt *time.Time, now time.Time, loc *time.Location, w SendWindow) time.Time {
	at := SendAt(createdAt, day, loc, w)
	if at.Before(now) {
		at = DueSendAt(now, loc, w)
	}
	if sentAt != nil {
		if earliest := sentAt.Add(MinSendGap); at.Before(earliest) {
			at = DueSendAt(earliest, loc, w)
		}
	}
	return at
}

// LoadLocation resolves an IANA zone name, falling back to UTC for "" or an
// unknown name. The fallback is deliberate: a bad zone must never stop a step.
func LoadLocation(name string) *time.Location {
	name = strings.TrimSpace(name)
	if name == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	return loc
}

// EventForWebhook maps a Brevo transactional webhook event name to the
// campaign event name (model.EventEmail*), or "" when the event is not one the
// campaign records. `opened`, `unique_opened` and `proxy_open` each count as
// an open, which only the reports read (no step decides on opens: engaged);
// `request` is the accepted-for-delivery ack and is not recorded.
func EventForWebhook(event string) string {
	switch strings.ToLower(strings.TrimSpace(event)) {
	case "delivered":
		return "email.delivered"
	case "opened", "unique_opened", "proxy_open":
		return "email.opened"
	case "click", "clicked":
		return "email.clicked"
	case "hard_bounce", "blocked", "invalid_email", "error":
		return "email.bounced"
	case "spam", "complaint":
		return "email.complained"
	case "unsubscribed", "unsubscribe":
		return "email.unsubscribed"
	}
	return ""
}

// WebhookExit is the campaign exit a webhook event forces, or "".
func WebhookExit(campaignEvent string) string {
	switch campaignEvent {
	case "email.bounced":
		return ExitBounced
	case "email.complained":
		return ExitComplained
	case "email.unsubscribed":
		return ExitOptOut
	}
	return ""
}
