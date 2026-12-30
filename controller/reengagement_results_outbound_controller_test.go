// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/reengagement"
)

// The outbound campaigns' rows, per experiment and arm: a holdout's virtual
// exposure beside the mailed arm's, each measure counted in its own column and
// only for its own campaign, and an episode whose start was not recorded taking
// its stream from its first step.
func TestBuildReengagementResultsRowsOutbound(t *testing.T) {
	day := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	step := day.Add(15 * time.Hour)
	at := func(days float64) time.Time { return step.Add(time.Duration(days * 24 * float64(time.Hour))) }
	released := at(1)
	episode := func(campaign string, arm string, platform string, facts reengagement.OutboundResultsFacts) *model.ReengagementCohortEpisode {
		facts.Campaign, facts.Measured = campaign, reengagement.OutboundCampaignMeasures(campaign)
		return &model.ReengagementCohortEpisode{
			NetworkId: server.NewId(), Experiment: "outbound_" + campaign + "_test", Variant: arm,
			FlowStep: reengagement.OutboundFirstStep(campaign), Platform: platform,
			Facts: reengagement.EpisodeFacts{
				FirstStepAt: step, Sent: arm != model.ExperimentVariantHoldout, Virtual: arm == model.ExperimentVariantHoldout,
				ConnectDays: []time.Time{at(50)}, Outbound: &facts,
			},
		}
	}
	const team, relaunch = reengagement.OutboundCampaignTeam, reengagement.OutboundCampaignRelaunch
	rows := buildReengagementResultsRows(day, []*model.ReengagementCohortEpisode{
		episode(team, "control", "macos", reengagement.OutboundResultsFacts{Answer: reengagement.AnswerAgents, TeamCreatedAts: []time.Time{at(2)}, TeammateInvitedAts: []time.Time{at(3), at(4)}}),
		episode(team, "control", "macos", reengagement.OutboundResultsFacts{Answer: reengagement.AnswerOther, CliDeviceAts: []time.Time{at(1), at(6)}}),
		episode(team, "control", "macos", reengagement.OutboundResultsFacts{Answer: reengagement.AnswerLabs}),
		episode(team, model.ExperimentVariantHoldout, "macos", reengagement.OutboundResultsFacts{TeamCreatedAts: []time.Time{at(8)}}),
		episode(relaunch, "control", "ios", reengagement.OutboundResultsFacts{BotReleasedAt: &released}),
		episode(relaunch, model.ExperimentVariantHoldout, "ios", reengagement.OutboundResultsFacts{BotReleasedAt: &released}),
		episode(relaunch, model.ExperimentVariantHoldout, "ios", reengagement.OutboundResultsFacts{}),
	}, day.Add(95*24*time.Hour))

	summary := map[string]string{}
	for _, r := range rows {
		if r.Stream != reengagement.StreamOutbound {
			t.Errorf("%+v is of stream %q", r.Key(), r.Stream)
		}
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		_, measures, _ := strings.Cut(string(b), `"trial_to_paid_35d":0,`)
		counts := map[string]any{}
		if err := json.Unmarshal(b, &counts); err != nil {
			t.Fatal(err)
		}
		if counts["exposures"] == nil || counts["reactivation_7d"] != float64(0) {
			t.Errorf("%+v: %s", r.Key(), b)
		}
		summary[r.Experiment+"/"+r.Variant] = strings.TrimSuffix(measures, "}")
		if virtual := r.Variant == model.ExperimentVariantHoldout; (r.VirtualExposures == r.Exposures) != virtual || (r.Sent == r.Exposures) == virtual {
			t.Errorf("%+v: %d exposures, %d virtual, %d sent", r.Key(), r.Exposures, r.VirtualExposures, r.Sent)
		}
	}
	for key, want := range map[string]string{
		"outbound_team_test/control": `"reactivation_90d":3,"teams_21d":1,"cli_two_devices_21d":1,"teammates_invited_21d":2,` +
			`"answers_machines":0,"answers_domain":0,"answers_agents":1,"answers_files":0,"answers_security":0,"answers_other":1,"answers_bill":0,"answers_labs":1,` +
			`"burner_address_14d":null,"bot_released":null`,
		"outbound_team_test/holdout": `"reactivation_90d":1,"teams_21d":1,"cli_two_devices_21d":0,"teammates_invited_21d":0,` +
			`"answers_machines":0,"answers_domain":0,"answers_agents":0,"answers_files":0,"answers_security":0,"answers_other":0,"answers_bill":0,"answers_labs":0,` +
			`"burner_address_14d":null,"bot_released":null`,
		"outbound_relaunch_test/control": `"reactivation_90d":1,"teams_21d":null,"cli_two_devices_21d":null,"teammates_invited_21d":null,` +
			`"answers_machines":null,"answers_domain":null,"answers_agents":null,"answers_files":null,"answers_security":null,"answers_other":null,"answers_bill":null,"answers_labs":null,` +
			`"burner_address_14d":null,"bot_released":1`,
		"outbound_relaunch_test/holdout": `"reactivation_90d":2,"teams_21d":null,"cli_two_devices_21d":null,"teammates_invited_21d":null,` +
			`"answers_machines":null,"answers_domain":null,"answers_agents":null,"answers_files":null,"answers_security":null,"answers_other":null,"answers_bill":null,"answers_labs":null,` +
			`"burner_address_14d":null,"bot_released":1`,
	} {
		if summary[key] != want {
			t.Errorf("%s:\n  %s\nwant\n  %s", key, summary[key], want)
		}
	}
	if len(rows) != 4 {
		t.Errorf("%d rows, want 4", len(rows))
	}
}

// Seeds outbound episodes on one day as the stream's controllers write them,
// and what their networks did after.
type outboundResultsSeed struct {
	ctx context.Context
	day time.Time
}

func (self *outboundResultsSeed) at(days float64) time.Time {
	return self.day.Add(15 * time.Hour).Add(time.Duration(days * 24 * float64(time.Hour)))
}

// An episode of a campaign in an arm, and each of what its network did.
func (self *outboundResultsSeed) episode(campaign string, arm string, platform string, did ...func(networkId server.Id)) {
	networkId := server.NewId()
	seed := reengagementResultsSeed{ctx: self.ctx}
	experiment := "outbound_" + campaign + "_test"
	step := reengagement.OutboundFirstStep(campaign)
	template := reengagement.OutboundStepTemplate(step)
	seed.event(networkId, model.EventReengageEpisodeStarted, self.at(-0.5), "", "", map[string]any{
		"stream": reengagement.StreamOutbound, "campaign": campaign, "experiment": experiment, "arm": arm,
	})
	name := model.EventReengageEmailSent
	if arm == model.ExperimentVariantHoldout {
		name = model.EventReengageVirtualSend
	}
	server.Raise(model.AddOnboardingEvent(self.ctx, &model.OnboardingEvent{
		NetworkId: networkId, Name: name, At: self.at(0), Platform: platform, Experiment: experiment, Variant: arm,
		Props: map[string]any{"step": template, "flow_step": step, "variant": reengagement.OutboundTemplateVariants(template)[0]},
	}))
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`INSERT INTO network_reengagement (network_id, stream, started_at, platform, country, experiment_id, variant) VALUES ($1, $2, $3, $4, 'US', $5, $6)`,
			networkId, reengagement.StreamOutbound, self.at(-0.5), platform, experiment, arm,
		))
	})
	for _, do := range did {
		do(networkId)
	}
}

func (self *outboundResultsSeed) answered(answer string) func(networkId server.Id) {
	return func(networkId server.Id) {
		reengagementResultsSeed{ctx: self.ctx}.event(networkId, model.EventReengageOutboundAnswerSaved, self.at(0.5), "", "", map[string]any{
			"answer": answer, "flow_step": reengagement.StepTeamLaunch,
		})
	}
}

func (self *outboundResultsSeed) connected(days float64) func(networkId server.Id) {
	return func(networkId server.Id) {
		reengagementResultsSeed{ctx: self.ctx}.event(networkId, model.EventConnectDay, self.at(days), "", "", nil)
	}
}

func (self *outboundResultsSeed) exec(sql string, args ...any) {
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, sql, args...))
	})
}

func (self *outboundResultsSeed) installedCli(days ...float64) func(networkId server.Id) {
	return func(networkId server.Id) {
		for _, d := range days {
			self.exec(`INSERT INTO device (device_id, network_id, device_name, device_spec, create_time) VALUES ($1, $2, 'synthetic', 'ur', $3)`, server.NewId(), networkId, self.at(d))
		}
	}
}

// The network became a team, and invited, where the team tables are there.
func (self *outboundResultsSeed) madeTeam(days float64, invitations int) func(networkId server.Id) {
	return func(networkId server.Id) {
		if !server.SidecarMg1Linked() || !server.SidecarMg6Linked() {
			return
		}
		actions := []string{model.AdminEventActionTeamCreate}
		for range invitations {
			actions = append(actions, model.AdminEventActionMemberInviteCreate)
		}
		for i, action := range actions {
			self.exec(
				`
					INSERT INTO network_admin_event (network_id, seq, event_time, actor_kind, action, target_kind, result, prev_sha256, chain_sha256)
					VALUES ($1, $2, $3, 'system', $4, 'network', 'ok', '\x00', '\x00')
				`,
				networkId, i+1, self.at(days).Add(time.Duration(i)*time.Minute), action,
			)
		}
	}
}

// The network turned its mail on, where the mail table is there.
func (self *outboundResultsSeed) turnedMailOn(days float64) func(networkId server.Id) {
	return func(networkId server.Id) {
		if server.SidecarMg7Linked() {
			self.exec(`INSERT INTO mail_network (network_id, create_time) VALUES ($1, $2)`, networkId, self.at(days))
		}
	}
}

// The stored outbound rows of one cohort day in key order, with the columns the
// test compares. A measure whose bit is not set in `measured` is nil, and its
// column holds zero.
func outboundResultsTestRows(ctx context.Context, t testing.TB, day time.Time) (rows []*model.ReengagementResultsRow, measured []reengagement.ResultsMeasures) {
	columns := []struct {
		name    string
		measure reengagement.ResultsMeasures
		count   func(r *model.ReengagementResultsRow) **int
	}{
		{"reactivation_90d", reengagement.MeasureReactivation90d, func(r *model.ReengagementResultsRow) **int { return &r.Reactivation90d }},
		{"teams_21d", reengagement.MeasureTeams, func(r *model.ReengagementResultsRow) **int { return &r.Teams21d }},
		{"cli_two_devices_21d", reengagement.MeasureCliTwoDevices, func(r *model.ReengagementResultsRow) **int { return &r.CliTwoDevices21d }},
		{"teammates_invited_21d", reengagement.MeasureTeammatesInvited, func(r *model.ReengagementResultsRow) **int { return &r.TeammatesInvited21d }},
		{"answers_machines", reengagement.MeasureAnswers, func(r *model.ReengagementResultsRow) **int { return &r.AnswersMachines }},
		{"answers_domain", reengagement.MeasureAnswers, func(r *model.ReengagementResultsRow) **int { return &r.AnswersDomain }},
		{"answers_agents", reengagement.MeasureAnswers, func(r *model.ReengagementResultsRow) **int { return &r.AnswersAgents }},
		{"answers_files", reengagement.MeasureAnswers, func(r *model.ReengagementResultsRow) **int { return &r.AnswersFiles }},
		{"answers_security", reengagement.MeasureAnswers, func(r *model.ReengagementResultsRow) **int { return &r.AnswersSecurity }},
		{"answers_other", reengagement.MeasureAnswers, func(r *model.ReengagementResultsRow) **int { return &r.AnswersOther }},
		{"burner_address_14d", reengagement.MeasureBurnerAddress, func(r *model.ReengagementResultsRow) **int { return &r.BurnerAddress14d }},
		{"bot_released", reengagement.MeasureBotReleased, func(r *model.ReengagementResultsRow) **int { return &r.BotReleased }},
	}
	names := []string{}
	for _, column := range columns {
		names = append(names, column.name)
	}
	server.Db(ctx, func(conn server.PgConn) {
		rows = []*model.ReengagementResultsRow{}
		measured = []reengagement.ResultsMeasures{}
		result, err := conn.Query(ctx, `
			SELECT
				to_char(cohort_day, 'YYYY-MM-DD'), experiment, variant, stream, platform, tier,
				exposures, virtual_exposures, reactivation_7d, measured, `+strings.Join(names, ", ")+`
			FROM reengagement_results_daily
			WHERE cohort_day = $1 AND stream = $2
			ORDER BY cohort_day, experiment, variant, stream, platform, tier
		`, day, reengagement.StreamOutbound)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				r := &model.ReengagementResultsRow{}
				bits := 0
				counts := make([]int, len(columns))
				into := []any{
					&r.CohortDayStr, &r.Experiment, &r.Variant, &r.Stream, &r.Platform, &r.Tier,
					&r.Exposures, &r.VirtualExposures, &r.Reactivation7d, &bits,
				}
				for i := range counts {
					into = append(into, &counts[i])
				}
				server.Raise(result.Scan(into...))
				for i, column := range columns {
					if reengagement.ResultsMeasures(bits).Has(column.measure) {
						*column.count(r) = &counts[i]
					} else if counts[i] != 0 {
						t.Errorf("%+v: %s is %d, and the row says it was not measured", r.Key(), column.name, counts[i])
					}
				}
				rows = append(rows, r)
				measured = append(measured, reengagement.ResultsMeasures(bits))
			}
		})
	})
	return
}

// The nightly rollup over both outbound campaigns, and the rows it stores.
// Mailed and virtual exposures count per arm. Team measures are available once
// the Team schema is applied. Burner creation is unavailable even when networks
// enabled mail during the window.
func TestReengagementResultsOutboundRollup(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		const team, relaunch = reengagement.OutboundCampaignTeam, reengagement.OutboundCampaignRelaunch
		const holdout = model.ExperimentVariantHoldout
		teamLinked := server.SidecarMg1Linked() && server.SidecarMg6Linked()

		// a hundred days ago, so every window has closed, Bot's release included
		day := server.NowUtc().Truncate(24 * time.Hour).Add(-100 * 24 * time.Hour)
		defer model.Testing_SetReengagementConfig(&model.ReengagementConfig{Outbound: model.ReengagementOutboundConfig{
			Steps: map[string]map[string]*model.ReengagementOutboundStepConfig{
				reengagement.TemplateRelaunchBot: {reengagement.VariantLapsed: {Released: map[string]string{"ios": day.Format(time.DateOnly)}}},
			},
		}})()
		seed := &outboundResultsSeed{ctx: ctx, day: day}

		// the Team launch: twelve mailed and ten held out
		seed.episode(team, "control", "macos", seed.answered(reengagement.AnswerAgents), seed.madeTeam(2, 3), seed.installedCli(1, 9), seed.connected(3))
		seed.episode(team, "control", "macos", seed.answered(reengagement.AnswerAgents), seed.madeTeam(20, 0), seed.connected(80))
		seed.episode(team, "control", "windows", seed.answered(reengagement.AnswerDomain), seed.madeTeam(22, 5))
		seed.episode(team, "control", "windows", seed.answered(reengagement.AnswerOther), seed.installedCli(-30, 4))
		for range 8 {
			seed.episode(team, "control", "linux")
		}
		seed.episode(team, holdout, "macos", seed.madeTeam(5, 1), seed.connected(6))
		for range 9 {
			seed.episode(team, holdout, "linux", seed.installedCli(2))
		}
		// the relaunch: ten mailed and ten held out, half of each on ios
		seed.episode(relaunch, "control", "ios", seed.turnedMailOn(4), seed.connected(6))
		seed.episode(relaunch, "control", "ios", seed.turnedMailOn(13.5), seed.connected(60))
		seed.episode(relaunch, "control", "ios", seed.turnedMailOn(20))
		for range 2 {
			seed.episode(relaunch, "control", "ios")
		}
		for range 5 {
			seed.episode(relaunch, "control", "android")
		}
		seed.episode(relaunch, holdout, "ios", seed.turnedMailOn(1))
		for range 4 {
			seed.episode(relaunch, holdout, "ios")
		}
		for range 5 {
			seed.episode(relaunch, holdout, "android", seed.connected(89))
		}
		// an arm of three exposures
		for range 3 {
			seed.episode(team, "tiny", "macos", seed.answered(reengagement.AnswerSecurity), seed.madeTeam(1, 1))
		}

		wantNotMeasured := []string{}
		if !teamLinked {
			wantNotMeasured = append(wantNotMeasured, "teams_21d:source_absent", "teammates_invited_21d:source_absent")
		}
		wantNotMeasured = append(wantNotMeasured, "burner_address_14d:source_absent", "local_model_runs:never_per_arm")
		names := func(notMeasured []*reengagement.NotMeasured) []string {
			out := []string{}
			for _, m := range notMeasured {
				out = append(out, m.Measure+":"+m.Reason)
			}
			return out
		}

		result, err := RunReengagementResultsRollup(ctx, day, day)
		if err != nil {
			t.Fatal(err)
		}
		if result.EpisodesByStream[reengagement.StreamOutbound] != 45 || result.VirtualEpisodesByStream[reengagement.StreamOutbound] != 20 {
			t.Fatalf("rollup result %+v", result)
		}
		if got := names(result.NotMeasured); !slices.Equal(got, wantNotMeasured) {
			t.Errorf("the rollup leaves out %v, want %v", got, wantNotMeasured)
		}

		rows, measured := outboundResultsTestRows(ctx, t, day)
		if got := names(reengagement.OutboundNotMeasured(measured)); !slices.Equal(got, wantNotMeasured) {
			t.Errorf("the stored rows leave out %v, want %v", got, wantNotMeasured)
		}

		// Each arm's sums over its rows.
		type arm struct {
			exposures, virtual                        int
			reactivation7d, reactivation90d           int
			teams, cli, invited, agents, answers, bot int
			sawTeams, sawBot, sawAnswers              bool
		}
		arms := map[string]*arm{}
		for _, r := range rows {
			a := arms[r.Experiment+"/"+r.Variant]
			if a == nil {
				a = &arm{}
				arms[r.Experiment+"/"+r.Variant] = a
			}
			add := func(into *int, count *int) bool {
				if count == nil {
					return false
				}
				*into += *count
				return true
			}
			a.exposures += r.Exposures
			a.virtual += r.VirtualExposures
			a.reactivation7d += r.Reactivation7d
			add(&a.reactivation90d, r.Reactivation90d)
			a.sawTeams = add(&a.teams, r.Teams21d) || a.sawTeams
			add(&a.cli, r.CliTwoDevices21d)
			add(&a.invited, r.TeammatesInvited21d)
			a.sawAnswers = add(&a.agents, r.AnswersAgents) || a.sawAnswers
			for _, count := range []*int{r.AnswersMachines, r.AnswersDomain, r.AnswersAgents, r.AnswersFiles, r.AnswersSecurity, r.AnswersOther} {
				add(&a.answers, count)
			}
			if r.BurnerAddress14d != nil {
				t.Errorf("%s/%s: first Burner address should be unavailable, got %d", r.Experiment, r.Variant, *r.BurnerAddress14d)
			}
			a.sawBot = add(&a.bot, r.BotReleased) || a.sawBot
		}
		if len(arms) != 5 {
			t.Fatalf("%d arms %v, want five", len(arms), arms)
		}
		want := map[string]arm{
			"outbound_team_test/control": {exposures: 12, virtual: 0, reactivation7d: 1, reactivation90d: 2,
				teams: 2, cli: 2, invited: 3, agents: 2, answers: 4, sawTeams: true, sawAnswers: true},
			"outbound_team_test/holdout": {exposures: 10, virtual: 10, reactivation7d: 1, reactivation90d: 1,
				teams: 1, cli: 0, invited: 1, sawTeams: true, sawAnswers: true},
			"outbound_team_test/tiny": {exposures: 3, virtual: 0,
				teams: 3, invited: 3, answers: 3, sawTeams: true, sawAnswers: true},
			"outbound_relaunch_test/control": {exposures: 10, virtual: 0, reactivation7d: 1, reactivation90d: 2,
				bot: 5, sawBot: true},
			"outbound_relaunch_test/holdout": {exposures: 10, virtual: 10, reactivation7d: 0, reactivation90d: 5,
				bot: 5, sawBot: true},
		}
		for key, w := range want {
			// what a table that is not there leaves out
			if !teamLinked {
				w.teams, w.invited, w.sawTeams = 0, 0, false
			}
			if got := arms[key]; got == nil || *got != w {
				t.Errorf("%s: %+v, want %+v", key, got, w)
			}
		}

		// a source that was not there is no measured zero, in no row
		for i, m := range measured {
			if m.Has(reengagement.MeasureBurnerAddress) {
				t.Errorf("%+v: an unavailable Burner count reads as measured", rows[i].Key())
			}
			if !teamLinked && (m.Has(reengagement.MeasureTeams) || m.Has(reengagement.MeasureTeammatesInvited)) {
				t.Errorf("%+v: a team count that was not measured reads as zero", rows[i].Key())
			}
		}
		// a window with no outbound rows leaves out nothing
		quiet, err := RunReengagementResultsRollup(ctx, day.Add(24*time.Hour), day.Add(24*time.Hour))
		if err != nil || quiet.Rows != 0 || quiet.NotMeasured == nil || len(quiet.NotMeasured) != 0 {
			t.Errorf("a day with no outbound rows %+v, %v", quiet, err)
		}
	})
}
