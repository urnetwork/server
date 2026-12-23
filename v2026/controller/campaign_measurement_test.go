package controller

// The campaign measurement of 2026-11-30 (owner, "Register now, read 12-09,
// then 10%"; campaigns review §4 item 1): the decision-metric columns of the
// two results rollups, the exposure-event and program-holdout rows of the
// onboarding rollup, and the program-wide holdout's precedence in both
// engines. Pure: no database, and the paused-variant overlay is a fixed
// empty one.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/reengagement"
)

// the registry entry of the program-wide holdout, as config main/onboarding.yml
// carries it, with a status
func testProgramHoldout(status string) *model.OnboardingExperiment {
	return &model.OnboardingExperiment{
		Id:         "program_holdout_1",
		Surface:    model.ExperimentSurfaceProgram,
		Status:     status,
		Start:      "2026-12-10",
		Allocation: map[string]float64{"control": 90, model.ExperimentVariantHoldout: 10},
		Variants:   map[string]map[string]any{"control": {"template": "default"}, model.ExperimentVariantHoldout: {"template": "none"}},
	}
}

func testEmailSequence() *model.OnboardingExperiment {
	return &model.OnboardingExperiment{
		Id:         "email_sequence_test",
		Surface:    model.ExperimentSurfaceEmailSequence,
		Status:     model.ExperimentStatusRunning,
		Start:      "2026-11-18",
		Allocation: map[string]float64{"control": 50, model.ExperimentVariantHoldout: 50},
		Variants:   map[string]map[string]any{"control": {"template": "default"}, model.ExperimentVariantHoldout: {"template": "none"}},
	}
}

func testLapsedTest() *model.OnboardingExperiment {
	return &model.OnboardingExperiment{
		Id:         "reengage_lapsed_test",
		Surface:    model.ExperimentSurfaceReengagementLapsed,
		Status:     model.ExperimentStatusRunning,
		Start:      "2026-11-03",
		Allocation: map[string]float64{"control": 50, model.ExperimentVariantHoldout: 50},
		Variants:   map[string]map[string]any{"control": {"template": "default"}, model.ExperimentVariantHoldout: {"template": "none"}},
	}
}

// a network the experiment's hash puts in `variant`
func networkInVariant(e *model.OnboardingExperiment, variant string) server.Id {
	for {
		networkId := server.NewId()
		if e.Assign(networkId) == variant {
			return networkId
		}
	}
}

// pro_start_d1_14d and connect_d7_21d per variant of the sequence experiment,
// over the stored variants: the first own Pro after day 1 counts, one on day 0
// does not; a connection on day 9 counts, one on day 2 does not; a cohort
// younger than a window counts nothing in it; and the endpoint row carries
// both under their column names.
func TestBuildOnboardingResultsRowsDecisionMetrics(t *testing.T) {
	sequence := testEmailSequence()
	config := &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{sequence}}
	cohortAt := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time {
		t := cohortAt.Add(d)
		return &t
	}

	cohort := []*model.NetworkOnboarding{}
	facts := map[server.Id]*onboarding.NetworkFacts{}
	add := func(variant string, firstPro *time.Time, connectDays ...time.Time) {
		row := &model.NetworkOnboarding{NetworkId: server.NewId(), CreatedAt: cohortAt, Email: true, Platform: "android", Path: "b",
			ExperimentId: sequence.Id, EmailVariant: variant}
		cohort = append(cohort, row)
		facts[row.NetworkId] = &onboarding.NetworkFacts{CohortAt: cohortAt, FirstEventAt: map[string]time.Time{}, FirstProAt: firstPro, ConnectionDays: connectDays}
	}
	// per arm: Pro on day 0, Pro on day 3 with a day-9 connection, a day-2
	// connection only; the holdout adds a day-12 Pro
	for _, variant := range []string{"control", model.ExperimentVariantHoldout} {
		add(variant, at(2*time.Hour))
		add(variant, at(3*24*time.Hour), cohortAt.Add(9*24*time.Hour+time.Hour))
		add(variant, nil, cohortAt.Add(2*24*time.Hour))
	}
	add(model.ExperimentVariantHoldout, at(12*24*time.Hour))

	rowsAt := func(now time.Time) map[string]*model.OnboardingResultsRow {
		byVariant := map[string]*model.OnboardingResultsRow{}
		for _, r := range buildOnboardingResultsRows(config, cohort, facts, now) {
			if r.Experiment == sequence.Id {
				byVariant[r.Variant] = r
			}
		}
		connect.AssertEqual(t, 2, len(byVariant))
		return byVariant
	}

	matured := rowsAt(cohortAt.Add(22 * 24 * time.Hour))
	connect.AssertEqual(t, 3, matured["control"].Exposures)
	connect.AssertEqual(t, 1, matured["control"].ProStartD1To14d)
	connect.AssertEqual(t, 1, matured["control"].ConnectD7To21d)
	connect.AssertEqual(t, 4, matured[model.ExperimentVariantHoldout].Exposures)
	connect.AssertEqual(t, 2, matured[model.ExperimentVariantHoldout].ProStartD1To14d)
	connect.AssertEqual(t, 1, matured[model.ExperimentVariantHoldout].ConnectD7To21d)
	// pro_start_14d counts the day-0 Pro too
	connect.AssertEqual(t, 2, matured["control"].ProStart14d)

	// at day 15 the 14-day window has closed and the 21-day one has not
	day15 := rowsAt(cohortAt.Add(15 * 24 * time.Hour))
	connect.AssertEqual(t, 1, day15["control"].ProStartD1To14d)
	connect.AssertEqual(t, 0, day15["control"].ConnectD7To21d)
	// at day 13 neither has
	day13 := rowsAt(cohortAt.Add(13 * 24 * time.Hour))
	connect.AssertEqual(t, 0, day13["control"].ProStartD1To14d)

	b, err := json.Marshal(matured["control"])
	connect.AssertEqual(t, nil, err)
	connect.AssertEqual(t, true, strings.Contains(string(b), `"pro_start_d1_14d":1`))
	connect.AssertEqual(t, true, strings.Contains(string(b), `"connect_d7_21d":1`))
}

// The never-connected offer test counts a network from its exposure event,
// whenever it signed up, like the offer email test; without the event it is
// not exposed, and a draft entry counts nothing.
func TestBuildOnboardingResultsRowsNeverConnectedExposure(t *testing.T) {
	test := &model.OnboardingExperiment{
		Id:         "offer_never_connected_test",
		Surface:    resultsSurfaceOfferNeverConnected,
		Status:     model.ExperimentStatusRunning,
		Start:      "2026-12-03",
		Allocation: map[string]float64{"control": 50, "setup_help": 50},
		Variants:   map[string]map[string]any{"control": {"template": "e4b_offer"}, "setup_help": {"template": "e4b_setup_help"}},
	}
	// signed up before the entry's start: the exposure, not the cohort, decides
	cohortAt := time.Date(2026, 11, 28, 6, 0, 0, 0, time.UTC)
	exposedAt := cohortAt.Add(7 * 24 * time.Hour)
	cohort := []*model.NetworkOnboarding{}
	facts := map[server.Id]*onboarding.NetworkFacts{}
	add := func(networkId server.Id, exposed bool, connectDays ...time.Time) {
		row := &model.NetworkOnboarding{NetworkId: networkId, CreatedAt: cohortAt, Email: true, Platform: "web", Path: "b"}
		cohort = append(cohort, row)
		f := &onboarding.NetworkFacts{CohortAt: cohortAt, FirstEventAt: map[string]time.Time{}, ConnectionDays: connectDays}
		if exposed {
			f.FirstEventAt[resultsEventOfferNeverConnectedExposed] = exposedAt
		}
		facts[networkId] = f
	}
	add(networkInVariant(test, "control"), true)
	add(networkInVariant(test, "setup_help"), true, cohortAt.Add(10*24*time.Hour))
	add(networkInVariant(test, "setup_help"), true)
	// connected, so never decided: not exposed
	add(networkInVariant(test, "setup_help"), false, cohortAt.Add(time.Hour))

	now := cohortAt.Add(22 * 24 * time.Hour)
	count := func(config *model.OnboardingConfig) map[string]*model.OnboardingResultsRow {
		byVariant := map[string]*model.OnboardingResultsRow{}
		for _, r := range buildOnboardingResultsRows(config, cohort, facts, now) {
			if r.Experiment == test.Id {
				byVariant[r.Variant] = r
			}
		}
		return byVariant
	}
	rows := count(&model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{test}})
	connect.AssertEqual(t, 2, len(rows))
	connect.AssertEqual(t, 1, rows["control"].Exposures)
	connect.AssertEqual(t, 0, rows["control"].ConnectD7To21d)
	connect.AssertEqual(t, 2, rows["setup_help"].Exposures)
	connect.AssertEqual(t, 1, rows["setup_help"].ConnectD7To21d)

	draft := *test
	draft.Status = model.ExperimentStatusDraft
	connect.AssertEqual(t, 0, len(count(&model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{&draft}})))
}

// The program-wide holdout's rows count the email networks only, each in the
// variant its row was served (a held-out row is stamped with the entry), and
// a draft entry has no rows.
func TestBuildOnboardingResultsRowsProgramHoldout(t *testing.T) {
	program := testProgramHoldout(model.ExperimentStatusRunning)
	cohortAt := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	cohort := []*model.NetworkOnboarding{}
	facts := map[server.Id]*onboarding.NetworkFacts{}
	add := func(networkId server.Id, email bool, stamped bool) {
		row := &model.NetworkOnboarding{NetworkId: networkId, CreatedAt: cohortAt, Email: email, Platform: "ios", Path: "b"}
		if stamped {
			row.ExperimentId, row.EmailVariant = program.Id, model.ExperimentVariantHoldout
		}
		cohort = append(cohort, row)
		facts[networkId] = &onboarding.NetworkFacts{CohortAt: cohortAt, FirstEventAt: map[string]time.Time{}}
	}
	add(networkInVariant(program, model.ExperimentVariantHoldout), true, true)
	add(networkInVariant(program, "control"), true, false)
	add(networkInVariant(program, "control"), true, false)
	// no email login: the mail cannot reach it, so neither arm counts it
	add(networkInVariant(program, model.ExperimentVariantHoldout), false, true)

	now := cohortAt.Add(20 * 24 * time.Hour)
	byVariant := map[string]int{}
	for _, r := range buildOnboardingResultsRows(&model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{program}}, cohort, facts, now) {
		if r.Experiment == program.Id {
			byVariant[r.Variant] += r.Exposures
			connect.AssertEqual(t, model.ExperimentSurfaceProgram, r.Surface)
		}
	}
	connect.AssertEqual(t, map[string]int{"control": 2, model.ExperimentVariantHoldout: 1}, byVariant)

	draft := testProgramHoldout(model.ExperimentStatusDraft)
	for _, r := range buildOnboardingResultsRows(&model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{draft}}, cohort, facts, now) {
		if r.Experiment == draft.Id {
			t.Fatalf("a draft program holdout has a row: %+v", r)
		}
	}
}

// The program-wide holdout comes before the sequence experiment at
// enrollment: while it runs, the networks it holds out are enrolled under it
// as holdout and the rest under the sequence's test; as a draft it changes
// nothing; a paused holdout variant is served as control.
func TestOnboardingEnrollmentAssignmentProgramHoldoutFirst(t *testing.T) {
	model.SetPausedVariantsForTest(map[string]map[string]bool{})
	defer model.SetPausedVariantsForTest(nil)
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	sequence := testEmailSequence()

	running := &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{testProgramHoldout(model.ExperimentStatusRunning), sequence}}
	draft := &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{testProgramHoldout(model.ExperimentStatusDraft), sequence}}
	program := testProgramHoldout(model.ExperimentStatusRunning)

	heldOut := networkInVariant(program, model.ExperimentVariantHoldout)
	a := onboardingEnrollmentAssignment(running, heldOut, now)
	connect.AssertEqual(t, "program_holdout_1", a.ExperimentId)
	connect.AssertEqual(t, model.ExperimentVariantHoldout, a.Variant)
	// a draft: the sequence's own test, as before
	a = onboardingEnrollmentAssignment(draft, heldOut, now)
	connect.AssertEqual(t, sequence.Id, a.ExperimentId)
	connect.AssertEqual(t, sequence.Assign(heldOut), a.Variant)
	// the mailed share: the sequence's own test
	mailed := networkInVariant(program, "control")
	a = onboardingEnrollmentAssignment(running, mailed, now)
	connect.AssertEqual(t, sequence.Id, a.ExperimentId)
	// before its start nothing changes either
	a = onboardingEnrollmentAssignment(running, heldOut, time.Date(2026, 12, 9, 23, 0, 0, 0, time.UTC))
	connect.AssertEqual(t, sequence.Id, a.ExperimentId)
	// with no sequence test the mailed share has no assignment
	alone := &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{testProgramHoldout(model.ExperimentStatusRunning)}}
	connect.AssertEqual(t, true, onboardingEnrollmentAssignment(alone, mailed, now) == nil)
	connect.AssertEqual(t, "program_holdout_1", onboardingEnrollmentAssignment(alone, heldOut, now).ExperimentId)
	// a paused holdout is served as control: the network is mailed
	model.SetPausedVariantsForTest(map[string]map[string]bool{"program_holdout_1": {model.ExperimentVariantHoldout: true}})
	connect.AssertEqual(t, true, alone.ProgramHoldout(heldOut, now) == nil)

	// the hash holds out about a tenth
	model.SetPausedVariantsForTest(map[string]map[string]bool{})
	held := 0
	const networks = 5000
	for i := 0; i < networks; i++ {
		if running.ProgramHoldout(server.NewId(), now) != nil {
			held += 1
		}
	}
	if share := float64(held) / networks; share < 0.08 || 0.12 < share {
		t.Fatalf("the program holdout holds out %.3f of networks, want about 0.10", share)
	}
}

// Every re-engagement episode opens under the program-wide holdout first: a
// network it holds out runs the episode under it as holdout (virtual sends);
// the others under the stream's own test, or none; a draft changes nothing.
func TestReengagementEpisodeAssignmentProgramHoldoutFirst(t *testing.T) {
	model.SetPausedVariantsForTest(map[string]map[string]bool{})
	defer model.SetPausedVariantsForTest(nil)
	now := time.Date(2026, 12, 11, 2, 30, 0, 0, time.UTC)
	lapsed := testLapsedTest()
	streams := &model.ReengagementConfig{Experiments: []*model.OnboardingExperiment{lapsed}}
	program := testProgramHoldout(model.ExperimentStatusRunning)
	running := &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{program}}
	draft := &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{testProgramHoldout(model.ExperimentStatusDraft)}}

	heldOut := networkInVariant(program, model.ExperimentVariantHoldout)
	a := reengagementEpisodeAssignment(running, streams, heldOut, reengagement.StreamLapsed, now)
	connect.AssertEqual(t, "program_holdout_1", a.ExperimentId)
	connect.AssertEqual(t, model.ExperimentVariantHoldout, a.Variant)
	// every stream, a stream without a test too
	a = reengagementEpisodeAssignment(running, streams, heldOut, reengagement.StreamNeverActivated, now)
	connect.AssertEqual(t, "program_holdout_1", a.ExperimentId)

	mailed := networkInVariant(program, "control")
	a = reengagementEpisodeAssignment(running, streams, mailed, reengagement.StreamLapsed, now)
	connect.AssertEqual(t, lapsed.Id, a.ExperimentId)
	connect.AssertEqual(t, lapsed.Assign(mailed), a.Variant)
	connect.AssertEqual(t, true, reengagementEpisodeAssignment(running, streams, mailed, reengagement.StreamNeverActivated, now) == nil)

	// a draft: the stream's own test for every network
	a = reengagementEpisodeAssignment(draft, streams, heldOut, reengagement.StreamLapsed, now)
	connect.AssertEqual(t, lapsed.Id, a.ExperimentId)
	connect.AssertEqual(t, lapsed.Assign(heldOut), a.Variant)
}

// The re-engagement rollup carries reactivation_14d and trial_to_paid_35d from
// the episode facts to the rows and the endpoint's JSON.
func TestBuildReengagementResultsRowsDecisionMetrics(t *testing.T) {
	day := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	step := day.Add(16 * time.Hour)
	now := day.Add(40 * 24 * time.Hour)
	episode := func(variant string, facts reengagement.EpisodeFacts) *model.ReengagementCohortEpisode {
		facts.FirstStepAt = step
		return &model.ReengagementCohortEpisode{NetworkId: server.NewId(), Experiment: "reengage_test", Variant: variant,
			Stream: reengagement.StreamNeverActivated, FlowStep: "n1", Platform: "android", Facts: facts}
	}
	rows := buildReengagementResultsRows(day, []*model.ReengagementCohortEpisode{
		episode("control", reengagement.EpisodeFacts{Sent: true, ConnectDays: []time.Time{step.Add(13 * 24 * time.Hour)}, PaidPeriodStarts: []time.Time{step.Add(20 * 24 * time.Hour)}}),
		episode("control", reengagement.EpisodeFacts{Sent: true, ConnectDays: []time.Time{step.Add(20 * 24 * time.Hour)}, PaidStarts: []time.Time{step.Add(2 * 24 * time.Hour)}}),
		episode(model.ExperimentVariantHoldout, reengagement.EpisodeFacts{Virtual: true}),
	}, now)
	byVariant := map[string]*model.ReengagementResultsRow{}
	for _, r := range rows {
		byVariant[r.Variant] = r
	}
	connect.AssertEqual(t, 2, byVariant["control"].Exposures)
	connect.AssertEqual(t, 1, byVariant["control"].Reactivation14d)
	connect.AssertEqual(t, 2, byVariant["control"].Reactivation30d)
	connect.AssertEqual(t, 1, byVariant["control"].TrialToPaid35d)
	connect.AssertEqual(t, 0, byVariant[model.ExperimentVariantHoldout].Reactivation14d)
	b, err := json.Marshal(byVariant["control"])
	connect.AssertEqual(t, nil, err)
	connect.AssertEqual(t, true, strings.Contains(string(b), `"reactivation_14d":1`))
	connect.AssertEqual(t, true, strings.Contains(string(b), `"trial_to_paid_35d":1`))
}
