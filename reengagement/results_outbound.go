// SPDX-License-Identifier: MPL-2.0

package reengagement

// The outbound campaigns' measures (QD-1482, QD-1493, QD-1494;
// mmm/outbound/PLAN.md §3's and §4's Measurement, decisions in §7). The nightly
// rollup counts an outbound episode by experiment and arm as it counts every
// other stream's, and adds these, each for its own campaign:
//
//	Team launch   teams_21d, its primary measure: a team made
//	              cli_two_devices_21d: the CLI reached a second device
//	              teammates_invited_21d: invitations, read per team made
//	              answers_<answer>: the one-tap answer saved, by kind
//	relaunch      burner_address_14d: first address, unavailable to this rollup
//	              bot_released: Bot's release reached the reader's platform
//
// and reactivation_90d for every stream, beside reactivation_7d.
//
// The team tables arrive with their own migration groups, and first Burner
// address creation stays in the network's encrypted mail configuration.
// ResultsMeasures records the sources available to the rollup. NotMeasured
// explains unavailable counts in the readout.
//
// Pure, as results.go: the model loads the facts
// (model/reengagement_results_outbound_model.go).

import (
	"slices"
	"time"
)

// ----- what a row measured -----

// The measures a results row holds, as the bits of its `measured` column: the
// ones the rollup that wrote the row could read. A row an older release wrote
// has none.
type ResultsMeasures int

// The bits. Each value is stored, so it never changes.
const (
	MeasureReactivation90d  ResultsMeasures = 1
	MeasureTeams            ResultsMeasures = 2
	MeasureCliTwoDevices    ResultsMeasures = 4
	MeasureTeammatesInvited ResultsMeasures = 8
	MeasureAnswers          ResultsMeasures = 16
	MeasureBurnerAddress    ResultsMeasures = 32
	MeasureBotReleased      ResultsMeasures = 64
	// The earlier six-choice counts do not establish coverage of these two.
	MeasureBillAndLabs ResultsMeasures = 128
)

// Whether every measure of m is among these.
func (self ResultsMeasures) Has(m ResultsMeasures) bool {
	return self&m == m
}

// One measure of an outbound campaign, by its name in the answer.
type outboundMeasure struct {
	measure  ResultsMeasures
	name     string
	campaign string
	// why the count is unavailable when its source was absent
	unavailable string
}

// The campaigns' measures, in the order the answer names them.
func outboundMeasures() []outboundMeasure {
	return []outboundMeasure{
		{measure: MeasureTeams, name: "teams_21d", campaign: OutboundCampaignTeam, unavailable: "Team creation requires the Team tables."},
		{measure: MeasureCliTwoDevices, name: "cli_two_devices_21d", campaign: OutboundCampaignTeam, unavailable: "CLI installation requires device registrations."},
		{measure: MeasureTeammatesInvited, name: "teammates_invited_21d", campaign: OutboundCampaignTeam, unavailable: "Invitations require the Team tables."},
		{measure: MeasureAnswers, name: "answers", campaign: OutboundCampaignTeam, unavailable: "Answer counts require saved answers."},
		{measure: MeasureBillAndLabs, name: "answers_bill_labs", campaign: OutboundCampaignTeam, unavailable: "Bill and frontier labs counts require the seven-choice launch."},
		{measure: MeasureBurnerAddress, name: "burner_address_14d", campaign: OutboundCampaignRelaunch, unavailable: "First Burner address creation stays in each network's encrypted mail configuration, outside the rollup's sources."},
		{measure: MeasureBotReleased, name: "bot_released", campaign: OutboundCampaignRelaunch, unavailable: "Bot release reach requires the configured release dates."},
	}
}

// The measures of a campaign, as bits.
func OutboundCampaignMeasures(campaign string) (measures ResultsMeasures) {
	for _, m := range outboundMeasures() {
		if m.campaign == campaign {
			measures |= m.measure
		}
	}
	return
}

// ----- one episode -----

// What the rollup knows of an outbound episode besides EpisodeFacts. Times are
// the network's, from the first step on.
type OutboundResultsFacts struct {
	// the campaign the first step belongs to
	Campaign string
	// the measures whose sources could be read; one not here was not measured
	Measured ResultsMeasures
	// Answer is the one-tap answer saved last in the episode, "" for none
	Answer string
	// when the network became a team (team.create in its admin event log: a
	// team is the reader's own network, converted in place)
	TeamCreatedAts []time.Time
	// when an invitation into the team was made, one for each
	TeammateInvitedAts []time.Time
	// when each device of the ur CLI was first registered, the ones before
	// the step included, oldest first
	CliDeviceAts []time.Time
	// when Bot's release reached the reader's platform, nil when no date is
	// set for it
	BotReleasedAt *time.Time
}

// Adds an outbound episode's own measures at `now`:
//
//   - teams_21d: a team made in (step, step + 21d]
//   - teammates_invited_21d: the invitations made in (step, step + 21d] by a
//     network that counts in teams_21d, so the average per team is the one over
//     the other. A count of invitations, unlike the rest, which count episodes
//   - cli_two_devices_21d: the CLI's second device registered in
//     (step, step + 21d]: a reader who had two before the step counts in
//     neither arm, and one who had one counts with the next
//   - answers_<answer>: the answer saved last in the episode, so a reader who
//     changed it counts once. The share that picked My AI agents is
//     answers_agents over the six together (Q-OB-14)
//   - bot_released: Bot's release date for the reader's platform has passed
//
// A holdout's episode is measured as a mailed one is.
func computeOutboundOutcomes(o *EpisodeOutcomes, step time.Time, f *OutboundResultsFacts, settings *ResultsSettings, now time.Time) {
	closed := func(window time.Duration) bool {
		return !now.Before(step.Add(window))
	}
	within := func(at time.Time, window time.Duration) bool {
		return step.Before(at) && !step.Add(window).Before(at)
	}
	measured := f.Measured & OutboundCampaignMeasures(f.Campaign) &^ MeasureBurnerAddress
	o.Measured |= measured

	if measured.Has(MeasureTeams) && closed(settings.Teams21d) {
		o.Teams21d = anyAfterStep(step, f.TeamCreatedAts, 0, settings.Teams21d)
	}
	if measured.Has(MeasureTeammatesInvited) && closed(settings.TeammatesInvited21d) &&
		anyAfterStep(step, f.TeamCreatedAts, 0, settings.Teams21d) {
		for _, at := range f.TeammateInvitedAts {
			if within(at, settings.TeammatesInvited21d) {
				o.TeammatesInvited21d += 1
			}
		}
	}
	if measured.Has(MeasureCliTwoDevices) && closed(settings.CliTwoDevices21d) {
		ats := slices.Clone(f.CliDeviceAts)
		slices.SortFunc(ats, time.Time.Compare)
		n := max(1, settings.CliDevices)
		o.CliTwoDevices21d = n <= len(ats) && within(ats[n-1], settings.CliTwoDevices21d)
	}
	if measured.Has(MeasureAnswers) && IsOutboundAnswer(f.Answer) {
		o.Answer = f.Answer
	}
	if measured.Has(MeasureBotReleased) {
		o.BotReleased = f.BotReleasedAt != nil && !now.Before(*f.BotReleasedAt)
	}
}

// ----- what an answer leaves out -----

// Why a measure is left out of an answer.
const (
	// the rollup had no access to its source
	NotMeasuredSourceAbsent = "source_absent"
	// the row was written by a release that does not know the measure; the
	// next nightly rollup measures it
	NotMeasuredNotComputed = "not_computed"
	// it is never read per arm
	NotMeasuredNeverPerArm = "never_per_arm"
)

// The relaunch's other measure, which no row holds (NotMeasured).
const MeasureNameLocalModelRuns = "local_model_runs"

// A measure an answer leaves out, and why. It is left out, not zero.
type NotMeasured struct {
	Measure  string `json:"measure"`
	Campaign string `json:"campaign"`
	// one of NotMeasured*
	Reason string `json:"reason"`
	// the reason in words, for a person reading the answer
	Detail string `json:"detail"`
}

// What an answer holding these outbound rows leaves out, one entry for each
// measure and reason, given what each row measured. A row's campaign is the one
// it measured anything of. A row that measured neither was written before the
// measures were, and stands for both.
//
// The local-model runs are named whenever the relaunch is, since no row can
// hold them (QD-1494).
func OutboundNotMeasured(rows []ResultsMeasures) []*NotMeasured {
	team, relaunch := OutboundCampaignMeasures(OutboundCampaignTeam), OutboundCampaignMeasures(OutboundCampaignRelaunch)
	out := []*NotMeasured{}
	add := func(m outboundMeasure, reason string, detail string) {
		out = append(out, &NotMeasured{Measure: m.name, Campaign: m.campaign, Reason: reason, Detail: detail})
	}
	notComputed := slices.ContainsFunc(rows, func(row ResultsMeasures) bool {
		return row&(team|relaunch) == 0
	})
	hasRelaunch := notComputed || slices.ContainsFunc(rows, func(row ResultsMeasures) bool {
		return row&relaunch != 0
	})
	for _, m := range outboundMeasures() {
		if m.measure == MeasureBurnerAddress {
			if hasRelaunch {
				add(m, NotMeasuredSourceAbsent, m.unavailable)
			}
			continue
		}
		campaign := OutboundCampaignMeasures(m.campaign)
		absent := slices.ContainsFunc(rows, func(row ResultsMeasures) bool {
			return row&campaign != 0 && !row.Has(m.measure)
		})
		if m.measure == MeasureBillAndLabs && absent {
			add(m, NotMeasuredNotComputed, m.unavailable)
			continue
		}
		if absent {
			add(m, NotMeasuredSourceAbsent, m.unavailable+" Its source was unavailable when the rollup ran.")
		}
		if notComputed {
			add(m, NotMeasuredNotComputed, "These rows were written before the rollup could compute "+m.name+".")
		}
	}
	if hasRelaunch {
		out = append(out, &NotMeasured{
			Measure:  MeasureNameLocalModelRuns,
			Campaign: OutboundCampaignRelaunch,
			Reason:   NotMeasuredNeverPerArm,
			Detail:   "a local model's run never reaches a server, and the opt-in counts of them are tied to no account, so they are read only in aggregate and never by arm. Bot is read by reactivation and bot_released.",
		})
	}
	return out
}
