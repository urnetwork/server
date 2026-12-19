// SPDX-License-Identifier: MPL-2.0

package reengagement

import (
	"slices"
	"strings"
	"testing"
	"time"
)

var outboundResultsTestStep = time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)

// A time `days` after the first step.
func outboundResultsTestDay(days float64) time.Time {
	return outboundResultsTestStep.Add(time.Duration(days * 24 * float64(time.Hour)))
}

// The outcomes of a Team launch episode, every measure's source there.
func outboundResultsTestTeam(f OutboundResultsFacts, now time.Time) EpisodeOutcomes {
	f.Campaign, f.Measured = OutboundCampaignTeam, OutboundCampaignMeasures(OutboundCampaignTeam)
	return ComputeEpisodeOutcomes(EpisodeFacts{FirstStepAt: outboundResultsTestStep, Outbound: &f}, DefaultResultsSettings(), now)
}

// The outcomes of a relaunch episode, including Bot's release reach.
func outboundResultsTestRelaunch(f OutboundResultsFacts, now time.Time) EpisodeOutcomes {
	f.Campaign, f.Measured = OutboundCampaignRelaunch, OutboundCampaignMeasures(OutboundCampaignRelaunch)
	return ComputeEpisodeOutcomes(EpisodeFacts{FirstStepAt: outboundResultsTestStep, Outbound: &f}, DefaultResultsSettings(), now)
}

// teams_21d, the Team launch's primary measure: a team made after the launch
// and within 21 days of it, once the 21 days have passed.
func TestOutboundTeams21d(t *testing.T) {
	d, matured := outboundResultsTestDay, outboundResultsTestDay(22)
	for _, c := range []struct {
		name string
		at   []time.Time
		now  time.Time
		want bool
	}{
		{"no team", nil, matured, false},
		{"a team before the launch", []time.Time{d(-1)}, matured, false},
		{"a team at the launch itself", []time.Time{d(0)}, matured, false},
		{"a team a second after it", []time.Time{d(0).Add(time.Second)}, matured, true},
		{"a team exactly 21 days after", []time.Time{d(21)}, matured, true},
		{"a team just past 21 days", []time.Time{d(21).Add(time.Second)}, matured, false},
		{"a team on day 3, before the 21 days passed", []time.Time{d(3)}, d(21).Add(-time.Second), false},
		{"a team on day 3, as the 21 days pass", []time.Time{d(3)}, d(21), true},
	} {
		if got := outboundResultsTestTeam(OutboundResultsFacts{TeamCreatedAts: c.at}, c.now); got.Teams21d != c.want {
			t.Errorf("%s: teams_21d %t, want %t", c.name, got.Teams21d, c.want)
		}
	}
}

// teammates_invited_21d counts invitations, only a new team's and only the ones
// made within 21 days of the launch, so it averages over teams_21d.
func TestOutboundTeammatesInvited21d(t *testing.T) {
	d, matured := outboundResultsTestDay, outboundResultsTestDay(22)
	invites := []time.Time{d(2), d(3), d(3).Add(time.Minute), d(21), d(21).Add(time.Second)}
	for _, c := range []struct {
		name    string
		teams   []time.Time
		invites []time.Time
		now     time.Time
		want    int
	}{
		{"a team that invited three in time and one late", []time.Time{d(1)}, invites, matured, 4},
		{"a team that invited no one", []time.Time{d(1)}, nil, matured, 0},
		{"invitations of a network that made no team in time", []time.Time{d(30)}, invites, matured, 0},
		{"before the 21 days passed", []time.Time{d(1)}, invites, d(20), 0},
	} {
		if got := outboundResultsTestTeam(OutboundResultsFacts{TeamCreatedAts: c.teams, TeammateInvitedAts: c.invites}, c.now); got.TeammatesInvited21d != c.want {
			t.Errorf("%s: teammates_invited_21d %d, want %d", c.name, got.TeammatesInvited21d, c.want)
		}
	}
}

// cli_two_devices_21d: the CLI's second device is registered within 21 days of
// the launch. A reader who had two before it counts in neither arm.
func TestOutboundCliTwoDevices21d(t *testing.T) {
	d, matured := outboundResultsTestDay, outboundResultsTestDay(22)
	for _, c := range []struct {
		name string
		at   []time.Time
		now  time.Time
		want bool
	}{
		{"no CLI", nil, matured, false},
		{"one device", []time.Time{d(2)}, matured, false},
		{"two new devices", []time.Time{d(2), d(9)}, matured, true},
		{"one before and one new", []time.Time{d(-40), d(9)}, matured, true},
		{"two before and one new", []time.Time{d(-40), d(-3), d(9)}, matured, false},
		{"the second exactly 21 days after", []time.Time{d(2), d(21)}, matured, true},
		{"the second just past 21 days", []time.Time{d(2), d(21).Add(time.Second)}, matured, false},
		{"the second at the launch itself", []time.Time{d(-2), d(0)}, matured, false},
		{"three, in any order", []time.Time{d(12), d(2), d(9)}, matured, true},
		{"before the 21 days passed", []time.Time{d(2), d(9)}, d(20), false},
	} {
		if got := outboundResultsTestTeam(OutboundResultsFacts{CliDeviceAts: c.at}, c.now); got.CliTwoDevices21d != c.want {
			t.Errorf("%s: cli_two_devices_21d %t, want %t", c.name, got.CliTwoDevices21d, c.want)
		}
	}
	// the number of devices is a setting, and under one reads as one
	settings := DefaultResultsSettings()
	f := EpisodeFacts{FirstStepAt: outboundResultsTestStep, Outbound: &OutboundResultsFacts{
		Campaign: OutboundCampaignTeam, Measured: MeasureCliTwoDevices, CliDeviceAts: []time.Time{d(2)},
	}}
	settings.CliDevices = 0
	if !ComputeEpisodeOutcomes(f, settings, matured).CliTwoDevices21d {
		t.Error("one device reaches one")
	}
}

// The answer is the episode's own event: it counts at once, and only one of the
// six is an answer.
func TestOutboundAnswerByKind(t *testing.T) {
	for _, answer := range OutboundAnswers() {
		if got := outboundResultsTestTeam(OutboundResultsFacts{Answer: answer}, outboundResultsTestDay(0)); got.Answer != answer {
			t.Errorf("answer %q reads %q", answer, got.Answer)
		}
	}
	for _, answer := range []string{"", "stopped", "Agents"} {
		if got := outboundResultsTestTeam(OutboundResultsFacts{Answer: answer}, outboundResultsTestDay(30)); got.Answer != "" {
			t.Errorf("%q is no answer of the six, reads %q", answer, got.Answer)
		}
	}
}

// bot_released is whether Bot's release has reached the reader's platform by
// now, whenever the email went.
func TestOutboundBotReleased(t *testing.T) {
	d := outboundResultsTestDay
	released := d(5)
	for _, c := range []struct {
		now  time.Time
		want bool
	}{{d(4), false}, {d(5), true}, {d(40), true}} {
		if got := outboundResultsTestRelaunch(OutboundResultsFacts{BotReleasedAt: &released}, c.now); got.BotReleased != c.want {
			t.Errorf("at %s: bot_released %t, want %t", c.now, got.BotReleased, c.want)
		}
	}
	if outboundResultsTestRelaunch(OutboundResultsFacts{}, d(40)).BotReleased {
		t.Error("a platform with no release date has no Bot")
	}
	// the platform's own date, else "*"; an unknown platform has only "*"
	dates := map[string]time.Time{"ios": d(1), "*": d(9)}
	for platform, want := range map[string]time.Time{"iOS": d(1), "android": d(9), "": d(9)} {
		if at, ok := OutboundReleaseAt(dates, platform); !ok || !at.Equal(want) {
			t.Errorf("%q: release %s %t, want %s", platform, at, ok, want)
		}
	}
	if _, ok := OutboundReleaseAt(map[string]time.Time{"ios": d(1)}, ""); ok {
		t.Error("an unknown platform has no release but \"*\"'s")
	}
}

// Reactivation within 7 and 90 days is read for both campaigns, a holdout's
// episode as a mailed one's.
func TestOutboundReactivation(t *testing.T) {
	for _, campaign := range OutboundCampaigns() {
		for _, virtual := range []bool{false, true} {
			f := EpisodeFacts{
				FirstStepAt: outboundResultsTestStep,
				Virtual:     virtual,
				ConnectDays: []time.Time{outboundResultsTestDay(80)},
				Outbound:    &OutboundResultsFacts{Campaign: campaign, Measured: OutboundCampaignMeasures(campaign)},
			}
			got := ComputeEpisodeOutcomes(f, DefaultResultsSettings(), outboundResultsTestDay(91))
			measured := MeasureReactivation90d | OutboundCampaignMeasures(campaign)&^MeasureBurnerAddress
			if got.Virtual != virtual || got.Reactivation7d || !got.Reactivation90d || got.Measured != measured {
				t.Errorf("%s, virtual %t: %+v", campaign, virtual, got)
			}
			f.ConnectDays = []time.Time{outboundResultsTestDay(6)}
			if got := ComputeEpisodeOutcomes(f, DefaultResultsSettings(), outboundResultsTestDay(7)); !got.Reactivation7d || got.Reactivation90d {
				t.Errorf("%s, virtual %t, at day 7: %+v", campaign, virtual, got)
			}
		}
	}
}

// Each campaign is measured on its own measures alone, and only on the ones
// whose sources were there: the rest is not measured, whatever the facts hold.
func TestOutboundMeasuredOnlyWhatItsSourcesHold(t *testing.T) {
	d, matured := outboundResultsTestDay, outboundResultsTestDay(91)
	released := d(1)
	facts := OutboundResultsFacts{
		Answer:             AnswerAgents,
		TeamCreatedAts:     []time.Time{d(1)},
		TeammateInvitedAts: []time.Time{d(2)},
		CliDeviceAts:       []time.Time{d(1), d(2)},
		BotReleasedAt:      &released,
	}
	all := ResultsMeasures(0)
	for _, campaign := range OutboundCampaigns() {
		all |= OutboundCampaignMeasures(campaign)
	}
	compute := func(campaign string, measured ResultsMeasures) EpisodeOutcomes {
		f := facts
		f.Campaign, f.Measured = campaign, measured
		return ComputeEpisodeOutcomes(EpisodeFacts{FirstStepAt: outboundResultsTestStep, Outbound: &f}, DefaultResultsSettings(), matured)
	}

	team := compute(OutboundCampaignTeam, all)
	if want := (EpisodeOutcomes{
		Measured: MeasureReactivation90d | MeasureTeams | MeasureCliTwoDevices | MeasureTeammatesInvited | MeasureAnswers | MeasureBillAndLabs,
		Teams21d: true, CliTwoDevices21d: true, TeammatesInvited21d: 1, Answer: AnswerAgents,
	}); team != want {
		t.Errorf("team: %+v, want %+v", team, want)
	}
	relaunch := compute(OutboundCampaignRelaunch, all)
	if want := (EpisodeOutcomes{
		Measured: MeasureReactivation90d | MeasureBotReleased, BotReleased: true,
	}); relaunch != want {
		t.Errorf("relaunch: %+v, want %+v", relaunch, want)
	}
	// the Team tables are absent
	team = compute(OutboundCampaignTeam, all&^(MeasureTeams|MeasureTeammatesInvited))
	if want := (EpisodeOutcomes{
		Measured:         MeasureReactivation90d | MeasureCliTwoDevices | MeasureAnswers | MeasureBillAndLabs,
		CliTwoDevices21d: true, Answer: AnswerAgents,
	}); team != want {
		t.Errorf("team without its tables: %+v, want %+v", team, want)
	}
	// another stream's episode has none of them
	if got := ComputeEpisodeOutcomes(EpisodeFacts{FirstStepAt: outboundResultsTestStep}, DefaultResultsSettings(), matured); got.Measured != MeasureReactivation90d {
		t.Errorf("another stream's: %+v", got)
	}
}

// The bits are stored in reengagement_results_daily.measured, so they stay what
// they are, and each measure has its own.
func TestResultsMeasureBits(t *testing.T) {
	seen := ResultsMeasures(0)
	for measure, want := range map[ResultsMeasures]int{
		MeasureReactivation90d: 1, MeasureTeams: 2, MeasureCliTwoDevices: 4, MeasureTeammatesInvited: 8,
		MeasureAnswers: 16, MeasureBurnerAddress: 32, MeasureBotReleased: 64, MeasureBillAndLabs: 128,
	} {
		if int(measure) != want || seen&measure != 0 {
			t.Errorf("bit %d, want %d, of its own", int(measure), want)
		}
		seen |= measure
	}
	if OutboundCampaignMeasures(OutboundCampaignTeam)&OutboundCampaignMeasures(OutboundCampaignRelaunch) != 0 ||
		OutboundCampaignMeasures("another") != 0 {
		t.Error("a measure belongs to one campaign")
	}
}

// Explanations of unavailable measures, by campaign and source availability.
func TestOutboundNotMeasured(t *testing.T) {
	team, relaunch := OutboundCampaignMeasures(OutboundCampaignTeam), OutboundCampaignMeasures(OutboundCampaignRelaunch)
	summary := func(rows ...ResultsMeasures) []string {
		out := []string{}
		for _, m := range OutboundNotMeasured(rows) {
			if m.Campaign == "" || m.Detail == "" {
				t.Errorf("%+v says too little", m)
			}
			if m.Measure == "burner_address_14d" && !strings.Contains(m.Detail, "encrypted mail configuration") {
				t.Errorf("Burner source explanation: %q", m.Detail)
			}
			out = append(out, m.Campaign+"/"+m.Measure+":"+m.Reason)
		}
		return out
	}
	burner := "relaunch/burner_address_14d:source_absent"
	localModel := "relaunch/local_model_runs:never_per_arm"
	for _, c := range []struct {
		name string
		rows []ResultsMeasures
		want []string
	}{
		{"no outbound rows", nil, []string{}},
		{"the Team launch, everything there", []ResultsMeasures{MeasureReactivation90d | team}, []string{}},
		{"a six-choice row", []ResultsMeasures{team &^ MeasureBillAndLabs}, []string{"team/answers_bill_labs:not_computed"}},
		{"the relaunch", []ResultsMeasures{MeasureReactivation90d | relaunch&^MeasureBurnerAddress}, []string{burner, localModel}},
		{"the Team launch without the team tables", []ResultsMeasures{MeasureReactivation90d | team&^(MeasureTeams|MeasureTeammatesInvited)},
			[]string{"team/teams_21d:source_absent", "team/teammates_invited_21d:source_absent"}},
		{"both campaigns", []ResultsMeasures{MeasureReactivation90d | team, MeasureReactivation90d | relaunch&^MeasureBurnerAddress}, []string{burner, localModel}},
		{"a row an older release wrote", []ResultsMeasures{0}, []string{
			"team/teams_21d:not_computed", "team/cli_two_devices_21d:not_computed", "team/teammates_invited_21d:not_computed", "team/answers:not_computed", "team/answers_bill_labs:not_computed",
			burner, "relaunch/bot_released:not_computed", localModel,
		}},
	} {
		if got := summary(c.rows...); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// the local-model entry says why, in words: a run reaches no server, and
	// the counts are no one's account's
	entry := OutboundNotMeasured([]ResultsMeasures{relaunch &^ MeasureBurnerAddress})[1]
	for _, words := range []string{"never reaches a server", "tied to no account", "never by arm"} {
		if !strings.Contains(entry.Detail, words) {
			t.Errorf("the local-model entry lacks %q: %s", words, entry.Detail)
		}
	}
}
