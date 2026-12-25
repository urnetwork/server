// SPDX-License-Identifier: MPL-2.0

package reengagement

// The results side of the program (mmm/reengagement/PLAN.md "MEASUREMENT"):
// the outcome windows the nightly rollup applies to one episode, the keyset
// cursor of GET /admin/reengagement/results and the rollup's schedule. Pure,
// like onboarding/results.go: the model loads each episode's facts, bounded per
// cohort day, and the controller aggregates the outcomes into
// reengagement_results_daily.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// The results' tunables (QD-702).
//
// The outcome windows are measured from the episode's first step (its real or
// virtual send) and open at the step: an event counts in (step, step + window].
// A window that has not closed when the rollup runs counts nothing; the row's
// matured_days says how far its cohort day has aged. A window's length is part
// of its measure's name (reactivation_7d), so the defaults are the only values
// a deployment uses.
type ResultsSettings struct {
	// A connection within each window: reactivation_7d, _14d, _30d and _90d.
	// The 14 days are reengage_never_1's, the first connection of a
	// never-activated network; the 90 days are the outbound campaigns'
	// (mmm/outbound/PLAN.md §4: 75% of win-backs come within 89 days).
	Reactivation7d  time.Duration
	Reactivation14d time.Duration
	Reactivation30d time.Duration
	Reactivation90d time.Duration
	// retention_90d: a connection on days 61 through 90 after the step, in
	// (step + from, step + to].
	Retention90dFrom time.Duration
	Retention90dTo   time.Duration
	// pro_restart_30d: a paid window of the network's own.
	ProRestart30d time.Duration
	// trial_to_paid_35d: a paid period beginning within 35 days of a step
	// sent during a free trial: the trial's end and the first charge's
	// retries fit inside it.
	TrialToPaid35d time.Duration

	// The outbound campaigns' windows (results_outbound.go): teams_21d,
	// cli_two_devices_21d and teammates_invited_21d of the Team launch.
	Teams21d            time.Duration
	CliTwoDevices21d    time.Duration
	TeammatesInvited21d time.Duration
	// How many devices the CLI must reach for cli_two_devices_21d. Under 1
	// reads as 1.
	CliDevices int

	// How long before the first step the episode's own events may be stamped:
	// Brevo's webhook times are whole seconds, so a delivery in the send's own
	// second reads as up to a second before it. Zero takes none before it.
	EventSlack time.Duration

	// When the nightly rollup runs, after midnight UTC: 02:45, after the 02:30
	// scan (the scan opens the day's episodes; the rollup recomputes the cohort
	// days up to yesterday).
	RollupTime time.Duration
	// How long one rollup may run. One statement per cohort day and source,
	// each bounded by the day's sends: minutes at the program's daily caps,
	// seconds at its expected volume.
	RollupMaxTime time.Duration
	// How many cohort days back the nightly rollup recomputes, the longest
	// window with a month to spare, so every window matures in place.
	// reengagement.yml's `results.rollup_days` replaces it.
	RollupDays int

	// The rows a page of GET /admin/reengagement/results returns when the
	// request names no limit, and the most it may name. A request outside
	// (0, MaxPageLimit] takes PageLimit.
	PageLimit    int
	MaxPageLimit int
}

// The results' defaults. Each call returns its own copy.
func DefaultResultsSettings() *ResultsSettings {
	const day = 24 * time.Hour
	return &ResultsSettings{
		Reactivation7d:      7 * day,
		Reactivation14d:     14 * day,
		Reactivation30d:     30 * day,
		Reactivation90d:     90 * day,
		Retention90dFrom:    60 * day,
		Retention90dTo:      90 * day,
		ProRestart30d:       30 * day,
		TrialToPaid35d:      35 * day,
		Teams21d:            21 * day,
		CliTwoDevices21d:    21 * day,
		TeammatesInvited21d: 21 * day,
		CliDevices:          2,
		EventSlack:          time.Minute,
		RollupTime:          2*time.Hour + 45*time.Minute,
		RollupMaxTime:       30 * time.Minute,
		RollupDays:          120,
		PageLimit:           500,
		MaxPageLimit:        1000,
	}
}

// How far past the first step the model loads connections: the longest window
// over them, so every window sees all it needs.
func (self *ResultsSettings) ConnectHorizon() time.Duration {
	return max(self.Reactivation7d, self.Reactivation14d, self.Reactivation30d, self.Reactivation90d, self.Retention90dTo)
}

// How far past the first step the model loads paid windows and periods.
func (self *ResultsSettings) PaidHorizon() time.Duration {
	return max(self.ProRestart30d, self.TrialToPaid35d)
}

// How far past the first step the model loads a team's creation and its
// invitations.
func (self *ResultsSettings) TeamHorizon() time.Duration {
	return max(self.Teams21d, self.TeammatesInvited21d)
}

// ResultsUnknown is the stream, platform or tier of an episode that did not
// record one.
const ResultsUnknown = "unknown"

// EpisodeFacts is what the rollup knows about one episode. The episode's own
// events are the ones from its first step (less the settings' EventSlack) to
// the next episode's start; its connections and paid windows are the network's,
// from the first step on, whatever came after (intent to treat).
type EpisodeFacts struct {
	// FirstStepAt is the episode's first real send (reengage.email.sent) or
	// virtual send (reengage.virtual_send)
	FirstStepAt time.Time
	// Virtual is whether the first step was a virtual send: the holdout
	Virtual bool

	// at least one event of each name in the episode
	Sent           bool
	Delivered      bool
	LandingClicked bool
	Answered       bool
	Kept           bool
	Unsubscribed   bool
	Complained     bool
	Bounced        bool

	// ConnectDays are the network's connect.day days (one per UTC day with a
	// connection, at the day's start) from the first step's day on; a day
	// counts after a step when any of it is (anyDayAfterStep)
	ConnectDays []time.Time
	// PaidStarts are the starts of the network's supporter windows with
	// positive net revenue from the first step on that the network bought: a
	// redeemed gift year carries its giver's payment and is not one
	PaidStarts []time.Time
	// PaidPeriodStarts are when the network's paid periods began from the
	// first step on, by the subscription metrics' paid rule
	// (model/subscription_metrics_revenue_model.go): a Stripe or crypto window
	// with revenue at its start; an App Store transaction with a price (or,
	// without the ledger's price, more than the $0.01 trial marker) at its
	// start; a Google Play window that charged (its expiry at least 27 days
	// past the purchase's start and 20 past the purchase's previous expiry) at
	// the purchase's previous expiry, the trial's end, since every window of a
	// Play purchase starts at the purchase's start. Store trial windows, which
	// carry a placeholder revenue, are never one.
	PaidPeriodStarts []time.Time

	// Outbound are an outbound episode's own facts (results_outbound.go), nil
	// for another stream's episode
	Outbound *OutboundResultsFacts
}

// EpisodeOutcomes are the per-episode booleans a results row counts.
type EpisodeOutcomes struct {
	Virtual         bool
	Sent            bool
	Delivered       bool
	LandingClicked  bool
	ReasonAnswered  bool
	Kept            bool
	Reactivation7d  bool
	Reactivation30d bool
	Retention90d    bool
	ProRestart30d   bool
	Unsubscribe     bool
	Complaint       bool
	HardBounce      bool
	// Reactivation14d: a connection within 14 days of the step
	Reactivation14d bool
	// TrialToPaid35d: a paid period beginning within 35 days of the step
	TrialToPaid35d bool

	// The measures the outbound campaigns brought (results_outbound.go).
	// Measured says which of them the facts could answer for this episode: one
	// not in it was not measured, whatever its value below.
	Measured ResultsMeasures
	// Reactivation90d: a connection within 90 days of the step, measured for
	// every stream
	Reactivation90d     bool
	Teams21d            bool
	CliTwoDevices21d    bool
	TeammatesInvited21d int
	// Answer is the one-tap answer saved last in the episode, or ""
	Answer      string
	BotReleased bool
}

// ComputeEpisodeOutcomes applies the settings' windows to one episode at `now`.
// The definitions (also documented on GET /admin/reengagement/results):
//   - sent, delivered, landing_clicked, reason_answers, keeps, unsubscribe,
//     complaint, hard_bounce: at least one reengage.email.sent,
//     reengage.email.delivered, reengage.landing.clicked, reengage.reason,
//     reengage.keep, reengage.email.unsubscribed, reengage.email.complained,
//     reengage.email.bounced in the episode
//   - reactivation_7d, reactivation_30d: a connect.day in (step, step + 7d],
//     (step, step + 30d]
//   - retention_90d: a connect.day in (step + 60d, step + 90d], days 61-90
//   - pro_restart_30d: a paid supporter window starting in (step, step + 30d],
//     one the network bought (never a redeemed gift year)
//   - reactivation_14d: a connect.day in (step, step + 14d]
//   - trial_to_paid_35d: a paid period beginning in (step, step + 35d]
//     (EpisodeFacts.PaidPeriodStarts: never a store trial window, and a
//     Google Play charge at the trial's end)
//   - reactivation_90d: a connect.day in (step, step + 90d]
//   - the outbound campaigns' measures: computeOutboundOutcomes
//
// A window that has not closed at `now` reports false; read matured_days to
// tell "not yet" from "did not".
func ComputeEpisodeOutcomes(f EpisodeFacts, settings *ResultsSettings, now time.Time) EpisodeOutcomes {
	step := f.FirstStepAt
	closed := func(window time.Duration) bool {
		return !now.Before(step.Add(window))
	}
	o := EpisodeOutcomes{
		Virtual:        f.Virtual,
		Sent:           f.Sent,
		Delivered:      f.Delivered,
		LandingClicked: f.LandingClicked,
		ReasonAnswered: f.Answered,
		Kept:           f.Kept,
		Unsubscribe:    f.Unsubscribed,
		Complaint:      f.Complained,
		HardBounce:     f.Bounced,
	}
	if closed(settings.Reactivation7d) {
		o.Reactivation7d = anyDayAfterStep(step, f.ConnectDays, 0, settings.Reactivation7d)
	}
	if closed(settings.Reactivation30d) {
		o.Reactivation30d = anyDayAfterStep(step, f.ConnectDays, 0, settings.Reactivation30d)
	}
	if closed(settings.Retention90dTo) {
		o.Retention90d = anyDayAfterStep(step, f.ConnectDays, settings.Retention90dFrom, settings.Retention90dTo)
	}
	if closed(settings.ProRestart30d) {
		o.ProRestart30d = anyAfterStep(step, f.PaidStarts, 0, settings.ProRestart30d)
	}
	if closed(settings.Reactivation14d) {
		o.Reactivation14d = anyDayAfterStep(step, f.ConnectDays, 0, settings.Reactivation14d)
	}
	if closed(settings.TrialToPaid35d) {
		o.TrialToPaid35d = anyAfterStep(step, f.PaidPeriodStarts, 0, settings.TrialToPaid35d)
	}
	o.Measured = MeasureReactivation90d
	if closed(settings.Reactivation90d) {
		o.Reactivation90d = anyDayAfterStep(step, f.ConnectDays, 0, settings.Reactivation90d)
	}
	if f.Outbound != nil {
		computeOutboundOutcomes(&o, step, f.Outbound, settings, now)
	}
	return o
}

// Whether any of days, each a UTC day's start, overlaps (step+from,
// step+to]: a connect.day keeps only its day, so a connection on the step's
// own day counts as after it. A lapsed episode's network has not connected
// earlier on the day its first step goes out.
func anyDayAfterStep(step time.Time, days []time.Time, from time.Duration, to time.Duration) bool {
	start := step.Add(from)
	end := step.Add(to)
	for _, day := range days {
		dayStart := day.UTC().Truncate(24 * time.Hour)
		if start.Before(dayStart.Add(24*time.Hour)) && !end.Before(dayStart) {
			return true
		}
	}
	return false
}

// anyAfterStep is whether any time falls in (step + from, step + to].
func anyAfterStep(step time.Time, times []time.Time, from time.Duration, to time.Duration) bool {
	start := step.Add(from)
	end := step.Add(to)
	for _, t := range times {
		if start.Before(t) && !end.Before(t) {
			return true
		}
	}
	return false
}

// FirstStepStream is the stream whose episodes open with `flowStep`: r1 and r2
// open a lapsed episode (R2 takes R1's day when nothing changed), n1 a
// never-activated one, f1 a fix follow-up, w1 a win-back, t1 a trial one, tm1
// and rl1 an outbound one (the Team launch and the relaunch). R3 never opens
// one.
// The rollup's fallback when neither the episode's reengage.episode.started
// nor its network_reengagement row names the stream; "" when the step says
// nothing.
func FirstStepStream(flowStep string) string {
	switch flowStep {
	case StepR1, StepR2:
		return StreamLapsed
	case StepN1:
		return StreamNeverActivated
	case StepF1:
		return StreamFix
	case StepW1:
		return StreamWinback
	case StepT1:
		return StreamTrial
	case StepTeamLaunch, StepRelaunchBurner:
		return StreamOutbound
	}
	return ""
}

// ----- admin results cursor -----

// ResultsKey is the ordering tuple of a results row and the keyset cursor of
// GET /admin/reengagement/results.
type ResultsKey struct {
	CohortDay  string `json:"d"`
	Experiment string `json:"e"`
	Variant    string `json:"v"`
	Stream     string `json:"s"`
	Platform   string `json:"p"`
	Tier       string `json:"t"`
}

// Less orders keys as the results table does: the dimension tuple in order.
func (k ResultsKey) Less(o ResultsKey) bool {
	if k.CohortDay != o.CohortDay {
		return k.CohortDay < o.CohortDay
	}
	if k.Experiment != o.Experiment {
		return k.Experiment < o.Experiment
	}
	if k.Variant != o.Variant {
		return k.Variant < o.Variant
	}
	if k.Stream != o.Stream {
		return k.Stream < o.Stream
	}
	if k.Platform != o.Platform {
		return k.Platform < o.Platform
	}
	return k.Tier < o.Tier
}

// EncodeResultsCursor is the opaque page cursor for a key.
func EncodeResultsCursor(key ResultsKey) string {
	b, _ := json.Marshal(key)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeResultsCursor parses a cursor; an empty cursor is the first page.
func DecodeResultsCursor(cursor string) (ResultsKey, error) {
	cursor = strings.TrimSpace(cursor)
	if cursor == "" {
		return ResultsKey{}, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return ResultsKey{}, fmt.Errorf("invalid cursor")
	}
	var key ResultsKey
	if err := json.Unmarshal(b, &key); err != nil {
		return ResultsKey{}, fmt.Errorf("invalid cursor")
	}
	if _, err := time.Parse("2006-01-02", key.CohortDay); err != nil {
		return ResultsKey{}, fmt.Errorf("invalid cursor")
	}
	return key, nil
}

// ----- schedule -----

// NextResultsRollupAt is the next rollup strictly after `now`: the settings'
// RollupTime, 02:45 UTC.
func NextResultsRollupAt(now time.Time, settings *ResultsSettings) time.Time {
	now = now.UTC()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	at := midnight.Add(settings.RollupTime)
	if !at.After(now) {
		at = at.Add(24 * time.Hour)
	}
	return at
}
