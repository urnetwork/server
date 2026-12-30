package model

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/reengagement"
)

// Every measure of both campaigns, and the one all streams share.
func reengagementAllMeasuresForTest() reengagement.ResultsMeasures {
	measures := reengagement.MeasureReactivation90d
	for _, campaign := range reengagement.OutboundCampaigns() {
		measures |= reengagement.OutboundCampaignMeasures(campaign)
	}
	return measures
}

// One cohort day of outbound episodes, written as the stream's controllers
// write them.
type outboundResultsSeed struct {
	ctx context.Context
	day time.Time
}

func newOutboundResultsSeed(ctx context.Context, day time.Time) *outboundResultsSeed {
	return &outboundResultsSeed{ctx: ctx, day: day}
}

// A time on the cohort day, `days` after its 15:00, when each episode's first
// step goes.
func (self *outboundResultsSeed) at(days float64) time.Time {
	return self.day.Add(15 * time.Hour).Add(time.Duration(days * 24 * float64(time.Hour)))
}

func (self *outboundResultsSeed) event(networkId server.Id, name string, at time.Time, experiment string, arm string, props map[string]any) {
	server.Raise(AddOnboardingEvent(self.ctx, &OnboardingEvent{
		NetworkId: networkId, Name: name, At: at, Platform: "macos",
		Experiment: experiment, Variant: arm, Props: props,
	}))
}

// An episode of a campaign in an arm, its first step real or, for the holdout,
// virtual. Returns its network.
func (self *outboundResultsSeed) episode(campaign string, arm string) server.Id {
	networkId := server.NewId()
	self.episodeOf(networkId, campaign, arm)
	return networkId
}

func (self *outboundResultsSeed) episodeOf(networkId server.Id, campaign string, arm string) {
	experiment := "outbound_" + campaign + "_test"
	step := reengagement.OutboundFirstStep(campaign)
	template := reengagement.OutboundStepTemplate(step)
	self.event(networkId, EventReengageEpisodeStarted, self.at(-0.5), "", "", map[string]any{
		"stream": reengagement.StreamOutbound, "campaign": campaign, "experiment": experiment, "arm": arm,
	})
	name := EventReengageEmailSent
	if arm == ExperimentVariantHoldout {
		name = EventReengageVirtualSend
	}
	self.event(networkId, name, self.at(0), experiment, arm, map[string]any{
		"step": template, "flow_step": step, "variant": reengagement.OutboundTemplateVariants(template)[0],
	})
}

func (self *outboundResultsSeed) answer(networkId server.Id, answer string, at time.Time) {
	self.event(networkId, EventReengageOutboundAnswerSaved, at, "", "", map[string]any{
		"answer": answer, "follow_up": reengagement.OutboundFollowUp(answer), "flow_step": reengagement.StepTeamLaunch,
	})
}

// A device of the network, registered at `at`.
func (self *outboundResultsSeed) device(networkId server.Id, spec string, at time.Time) {
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`INSERT INTO device (device_id, network_id, device_name, device_spec, create_time) VALUES ($1, $2, 'synthetic', $3, $4)`,
			server.NewId(), networkId, spec, at,
		))
	})
}

// The day's episodes by network.
func (self *outboundResultsSeed) episodes() map[server.Id]*ReengagementCohortEpisode {
	byNetwork := map[server.Id]*ReengagementCohortEpisode{}
	for _, e := range ListReengagementCohortEpisodes(self.ctx, self.day) {
		byNetwork[e.NetworkId] = e
	}
	return byNetwork
}

func equalTimesForTest(got []time.Time, want ...time.Time) bool {
	return slices.EqualFunc(got, want, func(a time.Time, b time.Time) bool { return a.Equal(b) })
}

// An outbound episode is one of its day's cohort in its experiment and arm, a
// holdout's virtual step beside a mailed one's, with its campaign's facts: the
// answer saved last in the episode and the CLI's first two registrations.
// This runs at the published migration head, including under sidecar_pending
// where the binary links the Team groups before the test database applies them.
func TestListReengagementCohortEpisodesOutbound(t *testing.T) {
	env := &server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		server.ApplyDbMigrationsUpTo(ctx, server.ReengagementResultsTeamAnswersMigrationVersion())
		defer Testing_SetReengagementConfig(&ReengagementConfig{Outbound: ReengagementOutboundConfig{
			Steps: map[string]map[string]*ReengagementOutboundStepConfig{
				reengagement.TemplateRelaunchBot: {reengagement.VariantLapsed: {Released: map[string]string{"macos": "2026-12-20", "ios": "2026-12-01"}}},
			},
		}})()
		seed := newOutboundResultsSeed(ctx, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))

		mailed := seed.episode(reengagement.OutboundCampaignTeam, "control")
		holdout := seed.episode(reengagement.OutboundCampaignTeam, ExperimentVariantHoldout)
		silent := seed.episode(reengagement.OutboundCampaignTeam, "control")
		relaunched := seed.episode(reengagement.OutboundCampaignRelaunch, "control")
		lapsed := server.NewId()
		seed.event(lapsed, EventReengageEpisodeStarted, seed.at(-0.5), "", "", map[string]any{"stream": reengagement.StreamLapsed})
		seed.event(lapsed, EventReengageEmailSent, seed.at(0), "", "", map[string]any{"step": "r2_reason", "flow_step": "r2", "variant": "lapsed"})

		// The requests captured timestamps in reverse save order. The report
		// counts the last saved answer, as used by the follow-up.
		if !StartNetworkReengagement(ctx, &NetworkReengagement{
			NetworkId: mailed, Stream: reengagement.StreamOutbound, StartedAt: seed.at(-0.5),
			Platform: "macos", ExperimentId: "outbound_team_test", Variant: "control", NextStep: reengagement.StepTeamFollow,
		}, seed.at(-1), seed.at(0)) {
			t.Fatal("open Team follow-up")
		}
		if !SetNetworkOutboundAnswer(ctx, mailed, reengagement.AnswerFiles, seed.at(2)) ||
			!SetNetworkOutboundAnswer(ctx, mailed, reengagement.AnswerAgents, seed.at(0.1)) {
			t.Fatal("save Team answers in reverse timestamp order")
		}
		// an answer before the episode, and one in a later episode, are not its
		seed.answer(silent, reengagement.AnswerSecurity, seed.at(-30))
		seed.answer(silent, reengagement.AnswerDomain, seed.at(0).Add(-time.Second))
		seed.event(silent, EventReengageEpisodeStarted, seed.at(40), "", "", map[string]any{"stream": reengagement.StreamOutbound, "campaign": reengagement.OutboundCampaignRelaunch})
		seed.answer(silent, reengagement.AnswerOther, seed.at(41))

		// the CLI: one device from before, one in the window, a bridge link's
		// spec and case included; a phone and a late device are not counted
		seed.device(mailed, "ur", seed.at(-50))
		seed.device(mailed, " UR-Bridge", seed.at(4))
		seed.device(mailed, "iPhone17,1", seed.at(5))
		seed.device(mailed, "ur", seed.at(9))
		seed.device(mailed, "ur", seed.at(21.5))
		seed.device(holdout, "ur", seed.at(3))

		episodes := seed.episodes()
		if len(episodes) != 5 {
			t.Fatalf("%d episodes, want 5", len(episodes))
		}
		for _, c := range []struct {
			networkId  server.Id
			experiment string
			arm        string
			virtual    bool
			campaign   string
			answer     string
			cli        []time.Time
		}{
			{mailed, "outbound_team_test", "control", false, reengagement.OutboundCampaignTeam, reengagement.AnswerAgents, []time.Time{seed.at(-50), seed.at(4)}},
			{holdout, "outbound_team_test", ExperimentVariantHoldout, true, reengagement.OutboundCampaignTeam, "", []time.Time{seed.at(3)}},
			{silent, "outbound_team_test", "control", false, reengagement.OutboundCampaignTeam, "", nil},
			{relaunched, "outbound_relaunch_test", "control", false, reengagement.OutboundCampaignRelaunch, "", nil},
		} {
			e := episodes[c.networkId]
			if e == nil || e.Facts.Outbound == nil {
				t.Fatalf("no outbound episode for %+v", c)
			}
			f := e.Facts.Outbound
			if e.Stream != reengagement.StreamOutbound || e.Experiment != c.experiment || e.Variant != c.arm || e.Facts.Virtual != c.virtual || f.Campaign != c.campaign || f.Answer != c.answer {
				t.Errorf("episode %+v facts %+v, want %+v", e, f, c)
			}
			if !equalTimesForTest(f.CliDeviceAts, c.cli...) {
				t.Errorf("%s/%s: cli devices %v, want %v", c.campaign, c.arm, f.CliDeviceAts, c.cli)
			}
			// The Team sources are pending. First Burner creation is local.
			want := reengagement.OutboundCampaignMeasures(c.campaign) &^
				(reengagement.MeasureTeams | reengagement.MeasureTeammatesInvited | reengagement.MeasureBurnerAddress)
			if f.Measured != want || f.TeamCreatedAts != nil || f.TeammateInvitedAts != nil {
				t.Errorf("%s/%s: measured %d, want %d, with nothing of the tables that are not there: %+v", c.campaign, c.arm, f.Measured, want, f)
			}
		}
		// Bot's release date for the episode's platform
		if at := episodes[relaunched].Facts.Outbound.BotReleasedAt; at == nil || !at.Equal(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)) {
			t.Errorf("Bot reached macos at %v", at)
		}
		if episodes[lapsed].Facts.Outbound != nil {
			t.Errorf("a lapsed episode has outbound facts: %+v", episodes[lapsed].Facts.Outbound)
		}
	})
}

// Refuses the first CLI fact query after the base cohort was read.
type outboundResultsRetryTracer struct {
	cliQueries int
}

// The database wrapper retries an explicitly retryable read with a fresh attempt.
func (self *outboundResultsRetryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "SELECT device.create_time") {
		self.cliQueries++
		if self.cliQueries == 1 {
			server.Raise(&server.PgRetry{})
		}
	}
	return ctx
}

// The query start controls the sole injected failure.
func (self *outboundResultsRetryTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

// A retried outbound source read returns each cohort episode exactly once.
func TestListReengagementCohortEpisodesOutboundRetry(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		seed := newOutboundResultsSeed(ctx, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
		networkId := seed.episode(reengagement.OutboundCampaignTeam, ExperimentVariantHoldout)
		seed.device(networkId, "ur", seed.at(-2))
		seed.device(networkId, "ur", seed.at(1))

		tracer := &outboundResultsRetryTracer{}
		scope, err := server.NewTestPgQueryScope(ctx, tracer)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := scope.Close(); err != nil {
				t.Error(err)
			}
		}()
		episodes := ListReengagementCohortEpisodes(ctx, seed.day)
		if tracer.cliQueries != 2 || len(episodes) != 1 || episodes[0].NetworkId != networkId ||
			!episodes[0].Facts.Virtual || len(episodes[0].Facts.Outbound.CliDeviceAts) != 2 {
			t.Fatalf("CLI attempts %d, episodes %+v", tracer.cliQueries, episodes)
		}
	})
}

// The rows of a cohort day as the readout takes them from the table: a measure
// whose bit in measured is unset is none.
func reengagementResultsRowsForTest(ctx context.Context, day time.Time) (rows []*ReengagementResultsRow) {
	server.Db(ctx, func(conn server.PgConn) {
		attemptRows := []*ReengagementResultsRow{}
		result, err := conn.Query(
			ctx,
			"SELECT "+strings.Join(reengagementResultsColumnNames(), ", ")+
				" FROM reengagement_results_daily WHERE cohort_day = $1"+
				" ORDER BY experiment, variant, stream, platform, tier",
			day,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				r := &ReengagementResultsRow{}
				columns := reengagementMeasureColumns()
				counts := make([]int, len(columns))
				var measured int
				into := []any{
					&r.CohortDay, &r.Experiment, &r.Variant, &r.Stream, &r.Platform, &r.Tier,
					&r.Exposures, &r.VirtualExposures, &r.Sent, &r.Delivered, &r.LandingClicked,
					&r.ReasonAnswers, &r.Keeps, &r.Reactivation7d, &r.Reactivation30d,
					&r.Retention90d, &r.ProRestart30d, &r.Unsubscribe, &r.Complaint, &r.HardBounce,
					&r.MaturedDays, &r.ComputedAt,
					&r.Reactivation14d, &r.TrialToPaid35d,
				}
				for i := range counts {
					into = append(into, &counts[i])
				}
				server.Raise(result.Scan(append(into, &measured)...))
				for i, column := range columns {
					if reengagement.ResultsMeasures(measured).Has(column.measure) {
						addReengagementMeasure(column.count(r), counts[i])
					}
				}
				r.CohortDayStr = r.CohortDay.UTC().Format(cohortDayLayout)
				attemptRows = append(attemptRows, r)
			}
		})
		rows = attemptRows
	})
	return
}

// A row keeps what it was measured on: a measured zero comes back as 0, one
// not measured as none, and a row an older release wrote, which names none of
// the columns, as none of them. Writing it again replaces both.
func TestReengagementResultsRowsKeepWhatTheyMeasured(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		day := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
		computedAt := day.Add(30 * 24 * time.Hour)
		row := func(arm string, outcomes ...reengagement.EpisodeOutcomes) *ReengagementResultsRow {
			r := &ReengagementResultsRow{
				CohortDay: day, CohortDayStr: day.Format(cohortDayLayout), Experiment: "outbound_team_test", Variant: arm,
				Stream: reengagement.StreamOutbound, Platform: "macos", Tier: "standard", ComputedAt: computedAt,
			}
			for _, o := range outcomes {
				r.Add(o)
			}
			return r
		}
		team := reengagement.MeasureReactivation90d | reengagement.OutboundCampaignMeasures(reengagement.OutboundCampaignTeam)
		write := func(rows ...*ReengagementResultsRow) {
			server.Raise(ReplaceReengagementResults(ctx, day, day, rows, computedAt))
		}
		read := func() map[string]*ReengagementResultsRow {
			byArm := map[string]*ReengagementResultsRow{}
			for _, r := range reengagementResultsRowsForTest(ctx, day) {
				byArm[r.Variant] = r
			}
			return byArm
		}
		is := func(count *int, want int) bool { return count != nil && *count == want }

		write(
			row("control",
				reengagement.EpisodeOutcomes{Measured: team, Teams21d: true, TeammatesInvited21d: 3, Answer: reengagement.AnswerAgents, Reactivation90d: true},
				reengagement.EpisodeOutcomes{Measured: team, CliTwoDevices21d: true, Answer: reengagement.AnswerBill},
			),
			// the team tables were not there
			row(ExperimentVariantHoldout, reengagement.EpisodeOutcomes{
				Virtual:  true,
				Measured: team &^ (reengagement.MeasureTeams | reengagement.MeasureTeammatesInvited),
			}),
		)
		rows := read()
		control, holdout := rows["control"], rows[ExperimentVariantHoldout]
		if control == nil || holdout == nil {
			t.Fatalf("rows %v", rows)
		}
		if control.Measured() != team || !is(control.Teams21d, 1) || !is(control.TeammatesInvited21d, 3) || !is(control.CliTwoDevices21d, 1) ||
			!is(control.AnswersBill, 1) || !is(control.AnswersLabs, 0) || !is(control.AnswersAgents, 1) || !is(control.AnswersFiles, 0) || !is(control.Reactivation90d, 1) ||
			control.BurnerAddress14d != nil || control.BotReleased != nil {
			t.Errorf("control %+v", control)
		}
		if holdout.Teams21d != nil || holdout.TeammatesInvited21d != nil || !is(holdout.CliTwoDevices21d, 0) || !is(holdout.AnswersAgents, 0) ||
			holdout.VirtualExposures != 1 {
			t.Errorf("holdout %+v", holdout)
		}

		// an older release's rollup names none of the columns
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO reengagement_results_daily (cohort_day, experiment, variant, stream, platform, tier, exposures, computed_at)
					VALUES ($1, 'outbound_team_test', 'older', 'outbound', 'macos', 'standard', 5, $2)
				`,
				day,
				computedAt,
			))
		})
		if older := read()["older"]; older == nil || older.Exposures != 5 || older.Measured() != 0 || older.Teams21d != nil || older.Reactivation90d != nil {
			t.Errorf("an older release's row %+v", older)
		}

		// the next rollup's rows replace the day's, and measure what they can
		write(row(ExperimentVariantHoldout, reengagement.EpisodeOutcomes{Virtual: true, Measured: team, Teams21d: true}))
		rows = read()
		if len(rows) != 1 || !is(rows[ExperimentVariantHoldout].Teams21d, 1) || !is(rows[ExperimentVariantHoldout].TeammatesInvited21d, 0) {
			t.Errorf("after the next rollup %v", rows)
		}
		// two rows of one key in one write: the last stands
		write(row("control", reengagement.EpisodeOutcomes{Measured: team, Teams21d: true}), row("control", reengagement.EpisodeOutcomes{Measured: reengagement.MeasureReactivation90d}))
		if control := read()["control"]; control == nil || control.Teams21d != nil || !is(control.Reactivation90d, 0) {
			t.Errorf("the last of two rows %+v", control)
		}
	})
}

// The results' settings: rollup_days from reengagement.yml's `results` over the
// default.
func TestReengagementResultsSettingsLayTheConfig(t *testing.T) {
	defaults := reengagement.DefaultResultsSettings()
	for days, want := range map[int]int{0: defaults.RollupDays, -3: defaults.RollupDays, 45: 45} {
		cfg := NewReengagementConfigForTest(&ReengagementConfig{Results: ReengagementResultsConfig{RollupDays: days}})
		if got := cfg.ResultsSettings(); got.RollupDays != want {
			t.Errorf("rollup_days %d: %d, want %d", days, got.RollupDays, want)
		}
	}
	// a config no loader built has the defaults too
	if (&ReengagementConfig{}).ResultsSettings().RollupDays != 120 {
		t.Error("the default is 120 cohort days")
	}
}
