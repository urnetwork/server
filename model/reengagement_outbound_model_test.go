package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/reengagement"
)

// reengagement.yml's `outbound` section lays its values over the stream's
// defaults: a positive number or a present list replaces the default,
// team_3_reply's line follows half the configured stop line unless it is set
// itself, and absent values keep the defaults.
func TestOutboundSettingsLayTheConfig(t *testing.T) {
	cfg := NewReengagementConfigForTest(&ReengagementConfig{})
	if s := cfg.OutboundSettings(); s.Team.StopLine != 0.0008 || s.Relaunch.MinHoldoutPercent != 20 || s.Relaunch.WaiveCooldown || s.Relaunch.LegacyReaders {
		t.Fatalf("defaults: %+v %+v", s.Team, s.Relaunch)
	}
	consumer := []string{"consumer.example"}
	cfg = NewReengagementConfigForTest(&ReengagementConfig{Outbound: ReengagementOutboundConfig{
		Team:            ReengagementOutboundCampaignConfig{StopLine: 0.002, DailyBatch: 50},
		Relaunch:        ReengagementOutboundCampaignConfig{StopLine: 0.004, ReplyComplaintLine: 0.0001, BandMonths: []int{6, 0, 3, 18}, WaiveCooldown: true, LegacyReaders: true},
		ConsumerDomains: &consumer,
		GmailDailyLimit: 100,
		TokenDays:       60,
	}})
	s := cfg.OutboundSettings()
	if s.Team.StopLine != 0.002 || s.Team.ReplyComplaintLine != 0.001 || s.Team.DailyBatch != 50 || s.Team.MinHoldoutPercent != 10 {
		t.Errorf("team: %+v", s.Team)
	}
	if s.Relaunch.StopLine != 0.004 || s.Relaunch.ReplyComplaintLine != 0.0001 || !slices.Equal(s.Relaunch.BandMonths, []int{6, 18}) || !s.Relaunch.WaiveCooldown || !s.Relaunch.LegacyReaders || s.Team.LegacyReaders {
		t.Errorf("relaunch: %+v", s.Relaunch)
	}
	if !slices.Equal(s.ConsumerDomains, consumer) || s.GmailDailyLimit != 100 || s.TokenTtl != 60*24*time.Hour || len(s.GmailDomains) == 0 {
		t.Errorf("stream: %+v", s)
	}
	empty := []string{}
	cfg = NewReengagementConfigForTest(&ReengagementConfig{Outbound: ReengagementOutboundConfig{ConsumerDomains: &empty}})
	if len(cfg.OutboundSettings().ConsumerDomains) != 0 {
		t.Error("an explicitly empty list is none")
	}
	if !NewReengagementConfigForTest(&ReengagementConfig{Streams: ReengagementStreamsConfig{Outbound: true}}).StreamEnabled(reengagement.StreamOutbound) ||
		NewReengagementConfigForTest(&ReengagementConfig{}).StreamEnabled(reengagement.StreamOutbound) {
		t.Error("streams.outbound switches the stream, absent is off")
	}
}

// A version is live only switched on, with a person's confirmation of its
// needs recorded beside the switch (who, and a date not in the future), and
// with an uploaded template; the relaunch's release dates are read per
// platform.
func TestOutboundStepStateNeedsAConfirmation(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	steps := map[string]map[string]*ReengagementOutboundStepConfig{
		reengagement.TemplateTeamLaunch: {reengagement.VariantDefault: {On: true, ConfirmedBy: "owner", ConfirmedAt: "2026-12-14"}},
		reengagement.TemplateTeamFollow: {
			reengagement.VariantGeneral: {On: true},
			reengagement.VariantDev:     {On: true, ConfirmedBy: "owner", ConfirmedAt: "2026-12-16"},
			reengagement.VariantOps:     {On: true, ConfirmedAt: "2026-12-14"},
			reengagement.VariantProduct: {On: true, ConfirmedBy: "owner", ConfirmedAt: "not a date"},
		},
		reengagement.TemplateRelaunchBurner: {reengagement.VariantLapsed: {On: true, ConfirmedBy: "owner", ConfirmedAt: "2026-12-14", Released: map[string]string{"iOS": "2026-12-10", "android": "nope"}}},
	}
	templates := map[string]map[string]map[string]int{
		reengagement.TemplateTeamLaunch: {reengagement.VariantDefault: {"en": 101}},
		reengagement.TemplateTeamFollow: {reengagement.VariantGeneral: {"en": 102}},
	}
	cfg := NewReengagementConfigForTest(&ReengagementConfig{Outbound: ReengagementOutboundConfig{Steps: steps, Brevo: OnboardingBrevoConfig{Templates: templates}}})
	if state := cfg.OutboundStepState(reengagement.TemplateTeamLaunch, reengagement.VariantDefault, now); !state.Live() {
		t.Errorf("confirmed launch: %+v", state)
	}
	follow := cfg.OutboundVersions(reengagement.TemplateTeamFollow, now)
	if len(follow) != 5 {
		t.Fatalf("versions %v", follow)
	}
	if state := follow[reengagement.VariantGeneral]; state.Live() || !state.Unconfirmed() || !state.TemplateReady {
		t.Errorf("general, no confirmation: %+v", state)
	}
	for _, variant := range []string{reengagement.VariantDev, reengagement.VariantOps, reengagement.VariantProduct} {
		if state := follow[variant]; state.Confirmed || !state.Unconfirmed() {
			t.Errorf("%s: a future date, no one, or no date confirms nothing: %+v", variant, state)
		}
	}
	if state := follow[reengagement.VariantSecurity]; state.On || state.Unconfirmed() {
		t.Errorf("security, absent: %+v", state)
	}
	released := cfg.OutboundReleased(reengagement.TemplateRelaunchBurner, reengagement.VariantLapsed)
	if len(released) != 1 || !released["ios"].Equal(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("released %v", released)
	}
}

// A campaign opens only under its own running experiment on
// reengagement.outbound whose holdout arm holds at least the campaign's
// share; a network's arm is the registry's hash.
func TestOutboundExperimentNeedsItsHoldout(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 30, 0, 0, time.UTC)
	SetPausedVariantsForTest(map[string]map[string]bool{})
	defer SetPausedVariantsForTest(nil)
	experiment := func(id string, surface string, status string, holdout float64) *OnboardingExperiment {
		return &OnboardingExperiment{
			Id: id, Surface: surface, Status: status, Start: "2026-12-01",
			Allocation: map[string]float64{"control": 100 - holdout, ExperimentVariantHoldout: holdout},
			Variants:   map[string]map[string]any{"control": {}, ExperimentVariantHoldout: {}},
		}
	}
	cases := []struct {
		experiments []*OnboardingExperiment
		name        string
		want        string
	}{
		{nil, "", OutboundExperimentNone},
		{nil, "missing", OutboundExperimentNotFound},
		{[]*OnboardingExperiment{experiment("x", ExperimentSurfaceReengagementLapsed, ExperimentStatusRunning, 10)}, "x", OutboundExperimentWrongSurface},
		{[]*OnboardingExperiment{experiment("x", ExperimentSurfaceReengagementOutbound, ExperimentStatusDraft, 10)}, "x", OutboundExperimentNotRunning},
		{[]*OnboardingExperiment{experiment("x", ExperimentSurfaceReengagementOutbound, ExperimentStatusRunning, 5)}, "x", OutboundExperimentHoldoutShort},
		{[]*OnboardingExperiment{experiment("x", ExperimentSurfaceReengagementOutbound, ExperimentStatusRunning, 10)}, "x", ""},
	}
	for _, c := range cases {
		cfg := NewReengagementConfigForTest(&ReengagementConfig{
			Experiments: c.experiments,
			Outbound:    ReengagementOutboundConfig{Team: ReengagementOutboundCampaignConfig{Experiment: c.name}},
		})
		if e, refusal := cfg.OutboundExperiment(reengagement.OutboundCampaignTeam, now); refusal != c.want || (refusal == "") != (e != nil) {
			t.Errorf("%q: %q, want %q", c.name, refusal, c.want)
		}
	}
	// the relaunch asks 20%: Team's 10% experiment is short for it
	ten := experiment("y", ExperimentSurfaceReengagementOutbound, ExperimentStatusRunning, 10)
	cfg := NewReengagementConfigForTest(&ReengagementConfig{
		Experiments: []*OnboardingExperiment{ten},
		Outbound:    ReengagementOutboundConfig{Team: ReengagementOutboundCampaignConfig{Experiment: "y"}, Relaunch: ReengagementOutboundCampaignConfig{Experiment: "y"}},
	})
	if _, refusal := cfg.OutboundExperiment(reengagement.OutboundCampaignRelaunch, now); refusal != OutboundExperimentHoldoutShort {
		t.Errorf("relaunch on 10%%: %q", refusal)
	}
	networkId := server.NewId()
	if a := cfg.OutboundAssignment(reengagement.OutboundCampaignTeam, networkId, now); a == nil || a.ExperimentId != "y" || a.Variant != ten.Assign(networkId) {
		t.Errorf("assignment %+v", a)
	}
	if a := cfg.OutboundAssignment(reengagement.OutboundCampaignRelaunch, networkId, now); a != nil {
		t.Errorf("no assignment without a holdout: %+v", a)
	}
}

// A network in a running experiment's holdout, of any program, is held out
// of the outbound campaigns: the program-wide holdout, an onboarding
// experiment for a network enrolled in its window, and a re-engagement
// experiment its episode opened in. An experiment that ended holds no one.
func TestReengagementHoldoutOfEveryProgram(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 30, 0, 0, time.UTC)
	SetPausedVariantsForTest(map[string]map[string]bool{})
	defer SetPausedVariantsForTest(nil)
	allHoldout := func(id string, surface string, start string, stop string) *OnboardingExperiment {
		return &OnboardingExperiment{
			Id: id, Surface: surface, Status: ExperimentStatusRunning, Start: start, Stop: stop,
			Allocation: map[string]float64{"control": 0, ExperimentVariantHoldout: 100},
			Variants:   map[string]map[string]any{"control": {}, ExperimentVariantHoldout: {}},
		}
	}
	none := &OnboardingConfig{}
	reengagementNone := NewReengagementConfigForTest(&ReengagementConfig{})
	networkId := server.NewId()
	if a := ReengagementHoldoutOf(none, reengagementNone, networkId, nil, nil, nil, now); a != nil {
		t.Fatalf("no experiment holds out %+v", a)
	}
	program := &OnboardingConfig{Experiments: []*OnboardingExperiment{allHoldout("program_holdout_1", ExperimentSurfaceProgram, "2026-12-01", "")}}
	if a := ReengagementHoldoutOf(program, reengagementNone, networkId, nil, nil, nil, now); a == nil || a.ExperimentId != "program_holdout_1" {
		t.Errorf("program holdout: %+v", a)
	}
	sequence := &OnboardingConfig{Experiments: []*OnboardingExperiment{allHoldout("email_sequence_2", ExperimentSurfaceEmailSequence, "2026-11-24", "2026-12-22")}}
	inWindow, before := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if a := ReengagementHoldoutOf(sequence, reengagementNone, networkId, &inWindow, nil, nil, now); a == nil || a.ExperimentId != "email_sequence_2" {
		t.Errorf("enrolled in the sequence test's window: %+v", a)
	}
	if a := ReengagementHoldoutOf(sequence, reengagementNone, networkId, &before, nil, nil, now); a != nil {
		t.Errorf("enrolled before its window: %+v", a)
	}
	if a := ReengagementHoldoutOf(sequence, reengagementNone, networkId, nil, nil, nil, now); a != nil {
		t.Errorf("never enrolled: %+v", a)
	}
	lapsed := NewReengagementConfigForTest(&ReengagementConfig{Experiments: []*OnboardingExperiment{
		allHoldout("reengage_lapsed_2", ExperimentSurfaceReengagementLapsed, "2026-12-02", ""),
		allHoldout("reengage_lapsed_1", ExperimentSurfaceReengagementLapsed, "2026-11-03", "2026-12-02"),
	}})
	starts := []*ReengagementEpisodeStart{{Stream: reengagement.StreamLapsed, Experiment: "reengage_lapsed_2", Arm: ExperimentVariantHoldout}}
	if a := ReengagementHoldoutOf(none, lapsed, networkId, nil, nil, starts, now); a == nil || a.ExperimentId != "reengage_lapsed_2" {
		t.Errorf("an episode in a running holdout: %+v", a)
	}
	ended := []*ReengagementEpisodeStart{{Stream: reengagement.StreamLapsed, Experiment: "reengage_lapsed_1", Arm: ExperimentVariantHoldout}}
	if a := ReengagementHoldoutOf(none, lapsed, networkId, nil, nil, ended, now); a != nil {
		t.Errorf("a decided and ended test holds no one (Q-OB-11): %+v", a)
	}
	row := &NetworkReengagement{ExperimentId: "reengage_lapsed_2", Variant: ExperimentVariantHoldout}
	if a := ReengagementHoldoutOf(none, lapsed, networkId, nil, row, nil, now); a == nil {
		t.Error("the row's own arm")
	}
	control := []*ReengagementEpisodeStart{{Stream: reengagement.StreamLapsed, Experiment: "reengage_lapsed_2", Arm: "control"}}
	if a := ReengagementHoldoutOf(none, lapsed, networkId, nil, nil, control, now); a != nil {
		t.Errorf("the mailed arm: %+v", a)
	}
}

// The events the stream and outbound-answer-links write are declared: an
// answer saved, a call asked, an episode's campaign and band, and the
// stream's flow steps on its sends and clicks. A client writes none of them.
func TestOutboundEventsAreDeclared(t *testing.T) {
	for _, c := range []struct {
		name  string
		props map[string]any
	}{
		{EventReengageOutboundAnswerSaved, map[string]any{"answer": "agents", "follow_up": "product", "flow_step": "tm1", "changed": true}},
		{EventReengageOutboundCallAsked, map[string]any{"answer": "machines", "flow_step": "tm1"}},
		{EventReengageOutboundCallAsked, map[string]any{"flow_step": "tm1"}},
		{EventReengageEpisodeStarted, map[string]any{"stream": "outbound", "campaign": "relaunch", "band": 2, "experiment": "outbound_relaunch_1", "arm": "holdout"}},
		{EventReengageEmailSent, map[string]any{"step": "team_2_follow", "flow_step": "tm2", "variant": "product"}},
		{EventReengageVirtualSend, map[string]any{"step": "relaunch_2_bot", "flow_step": "rl2", "variant": "lapsed"}},
		{EventReengageLandingClicked, map[string]any{"step": "connect", "flow_step": "rl1"}},
		{EventReengageExit, map[string]any{"stream": "outbound", "reason": reengagement.ExitHasTeam}},
	} {
		if _, err := ValidateServerEvent(c.name, c.props); err != nil {
			t.Errorf("%s %v: %s", c.name, c.props, err)
		}
		if _, err := ValidateClientEvent(c.name, c.props); err == nil {
			t.Errorf("a client may write %s", c.name)
		}
	}
	for _, c := range []struct {
		name  string
		props map[string]any
	}{
		{EventReengageOutboundAnswerSaved, map[string]any{"answer": "stopped", "flow_step": "tm1"}},
		{EventReengageOutboundAnswerSaved, map[string]any{"flow_step": "tm1"}},
		{EventReengageOutboundAnswerSaved, map[string]any{"answer": "agents", "follow_up": "general_x", "flow_step": "tm1"}},
		{EventReengageOutboundCallAsked, map[string]any{"answer": "agents"}},
		{EventReengageEpisodeStarted, map[string]any{"stream": "outbound", "campaign": "other"}},
	} {
		if _, err := ValidateServerEvent(c.name, c.props); err == nil {
			t.Errorf("%s accepted %v", c.name, c.props)
		}
	}
	if !slices.Equal(ReengagementOutboundAnswerValues, reengagement.OutboundAnswers()) || !slices.Equal(ReengagementOutboundCampaignValues, reengagement.OutboundCampaigns()) {
		t.Error("the schema's answers and campaigns are the stream's")
	}
	for _, variant := range reengagement.OutboundTemplateVariants(reengagement.TemplateTeamFollow) {
		if !slices.Contains(ReengagementOutboundFollowUpValues, variant) {
			t.Errorf("follow-up %q", variant)
		}
	}
	if !slices.Contains(ReengagementStreamValues, reengagement.StreamOutbound) {
		t.Error("the stream")
	}
}

// The store: the candidate pages, the one-tap answer saved only on an open
// Team episode past the launch, the waves and the day's due sends, the
// episode starts and the last re-engagement send.
func TestOutboundStoreReadsAndTheAnswer(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		network := func(name string) server.Id {
			networkId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, "synthetic-outbound-"+name+"-"+networkId.String(), server.NewId())
			return networkId
		}
		eligible, suppressed, optedOut, open := network("eligible"), network("suppressed"), network("opted-out"), network("open")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO account_preferences (network_id, product_updates, marketing_suppressed_at, marketing_suppressed_reason) VALUES ($1, true, $2, 'complained')`, suppressed, now))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO account_preferences (network_id, product_updates) VALUES ($1, false)`, optedOut))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO device (device_id, network_id, device_name, device_spec) VALUES ($1, $2, 'mac', '15.7.9 macbook air (m1, 2020)')`, server.NewId(), eligible))
		})
		lastConnect := now.Add(-40 * 24 * time.Hour).Truncate(time.Microsecond)
		server.Raise(AddOnboardingEvent(ctx, &OnboardingEvent{NetworkId: eligible, Name: EventConnectDay, At: lastConnect, ReceivedAt: now, Props: map[string]any{}}))
		server.Raise(AddOnboardingEvent(ctx, &OnboardingEvent{NetworkId: eligible, Name: EventSignupLikelyBot, At: lastConnect, ReceivedAt: now, Props: map[string]any{"reason": "farm_user_agent"}}))
		if !StartNetworkReengagement(ctx, &NetworkReengagement{NetworkId: open, Stream: reengagement.StreamLapsed, StartedAt: now, NextStep: reengagement.StepR1}, now, now) {
			t.Fatal("open episode")
		}

		ids := []server.Id{}
		var found *OutboundCandidate
		after := server.Id{}
		for page := 0; page < 10; page++ {
			batch := ListOutboundCandidates(ctx, after, 1)
			for _, c := range batch {
				ids = append(ids, c.NetworkId)
				if c.NetworkId == eligible {
					found = c
				}
			}
			if len(batch) < 1 {
				break
			}
			after = batch[len(batch)-1].NetworkId
		}
		if len(ids) != 1 || found == nil {
			t.Fatalf("candidates %v: only the mailable network without an open episode", ids)
		}
		if found.LastConnectAt == nil || !found.LastConnectAt.Equal(lastConnect) || !found.LikelyBot || !found.HasDevice || found.OnboardingActive || found.UserAuth == "" {
			t.Errorf("candidate %+v", found)
		}
		if specs := ListNetworkDeviceSpecs(ctx, eligible, 10); len(specs) != 1 {
			t.Errorf("device specs %v", specs)
		}

		// the one-tap answer
		team := network("team")
		start := func(networkId server.Id, stream string, nextStep string) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_reengagement WHERE network_id = $1`, networkId))
			})
			if !StartNetworkReengagement(ctx, &NetworkReengagement{NetworkId: networkId, Stream: stream, StartedAt: now, NextStep: nextStep}, now, now) {
				t.Fatal("start", stream, nextStep)
			}
		}
		start(team, reengagement.StreamOutbound, reengagement.StepTeamLaunch)
		if SetNetworkOutboundAnswer(ctx, team, reengagement.AnswerAgents, now) {
			t.Error("an answer before the launch went")
		}
		start(team, reengagement.StreamOutbound, reengagement.StepTeamFollow)
		if !SetNetworkOutboundAnswer(ctx, team, reengagement.AnswerAgents, now) {
			t.Fatal("the answer was not saved")
		}
		if answer, at, isOpen := GetNetworkOutboundAnswer(ctx, team); answer != reengagement.AnswerAgents || at == nil || !isOpen {
			t.Errorf("answer %q %v %t", answer, at, isOpen)
		}
		later := now.Add(time.Hour)
		if !SetNetworkOutboundAnswer(ctx, team, reengagement.AnswerSecurity, later) {
			t.Fatal("a later tap does not change it")
		}
		if answer, at, _ := GetNetworkOutboundAnswer(ctx, team); answer != reengagement.AnswerSecurity || !at.Equal(later) {
			t.Errorf("changed answer %q %v", answer, at)
		}
		if SetNetworkOutboundAnswer(ctx, team, "stopped", now) {
			t.Error("an answer outside the six")
		}
		ExitNetworkReengagement(ctx, team, reengagement.ExitDone, now)
		if SetNetworkOutboundAnswer(ctx, team, reengagement.AnswerFiles, now) {
			t.Error("an ended episode saves nothing")
		}
		if answer, _, isOpen := GetNetworkOutboundAnswer(ctx, team); answer != reengagement.AnswerSecurity || isOpen {
			t.Errorf("after the end %q %t", answer, isOpen)
		}
		start(team, reengagement.StreamOutbound, reengagement.StepRelaunchBot)
		if SetNetworkOutboundAnswer(ctx, team, reengagement.AnswerAgents, now) {
			t.Error("the relaunch takes no answer")
		}
		start(team, reengagement.StreamLapsed, reengagement.StepR2)
		if SetNetworkOutboundAnswer(ctx, team, reengagement.AnswerAgents, now) {
			t.Error("another stream's episode takes no answer")
		}
		if answer, _, _ := GetNetworkOutboundAnswer(ctx, team); answer != "" {
			t.Errorf("another stream's reason is no outbound answer: %q", answer)
		}

		// waves, due sends and episode starts
		wave := now.Add(-2 * 24 * time.Hour)
		for i, arm := range []string{"control", "control", ExperimentVariantHoldout} {
			server.Raise(AddOnboardingEvent(ctx, &OnboardingEvent{NetworkId: server.NewId(), Name: EventReengageEpisodeStarted, At: wave.Add(time.Duration(i) * time.Minute), ReceivedAt: now,
				Props: map[string]any{"stream": "outbound", "campaign": "relaunch", "band": int64(1), "experiment": "x", "arm": arm}}))
		}
		server.Raise(AddOnboardingEvent(ctx, &OnboardingEvent{NetworkId: server.NewId(), Name: EventReengageEpisodeStarted, At: wave, ReceivedAt: now,
			Props: map[string]any{"stream": "outbound", "campaign": "team", "experiment": "x", "arm": "control"}}))
		waves := ListOutboundWaves(ctx, reengagement.OutboundCampaignRelaunch, now.Add(-7*24*time.Hour))
		if len(waves) != 1 || waves[0].Band != 1 || waves[0].Episodes != 3 || waves[0].Mailed != 2 || !waves[0].Day.Equal(reengagement.OutboundWaveDay(wave)) {
			t.Errorf("waves %+v", waves)
		}
		dueNetwork := network("due")
		dueAt := now.Add(time.Hour)
		if !StartNetworkReengagement(ctx, &NetworkReengagement{NetworkId: dueNetwork, Stream: reengagement.StreamOutbound, StartedAt: now, NextStep: reengagement.StepTeamLaunch, NextSendAt: &dueAt, Variant: "control"}, now, now) {
			t.Fatal("due episode")
		}
		if due := ListOutboundDue(ctx, now, now.Add(24*time.Hour), 10); len(due) != 1 || due[0].NetworkId != dueNetwork || due[0].UserAuth == "" {
			t.Errorf("due %+v", due)
		}
		server.Raise(AddOnboardingEvent(ctx, &OnboardingEvent{NetworkId: dueNetwork, Name: EventReengageEpisodeStarted, At: now, ReceivedAt: now,
			Props: map[string]any{"stream": "outbound", "campaign": "team", "experiment": "x", "arm": "control"}}))
		starts := ListNetworkReengagementEpisodeStarts(ctx, dueNetwork, 10)
		if len(starts) != 1 || !OutboundCampaignHad(starts, reengagement.OutboundCampaignTeam) || OutboundCampaignHad(starts, reengagement.OutboundCampaignRelaunch) {
			t.Errorf("starts %+v", starts)
		}

		if at := LastReengagementProgramSendAt(ctx, dueNetwork); at != nil {
			t.Error("no send yet")
		}
		sentAt := now.Add(-3 * 24 * time.Hour)
		server.Tx(ctx, func(tx server.PgTx) {
			AddNetworkReengagementEmailInTx(tx, ctx, &NetworkReengagementEmail{MessageId: "<synthetic-" + server.NewId().String() + "@smtp.example>", NetworkId: dueNetwork,
				Step: reengagement.StepTeamLaunch, Template: reengagement.TemplateTeamLaunch, Variant: reengagement.VariantDefault, SentAt: sentAt})
		})
		if at := LastReengagementProgramSendAt(ctx, dueNetwork); at == nil || !at.Equal(sentAt) {
			t.Errorf("last send %v", at)
		}
		if at := LastCampaignSendAt(ctx, dueNetwork); at == nil || !at.Equal(sentAt) {
			t.Errorf("the one-a-week rule reads the outbound send: %v", at)
		}
	})
}
