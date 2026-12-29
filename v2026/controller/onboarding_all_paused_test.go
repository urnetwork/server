package controller

// An email experiment whose every arm is paused stops its mail. The
// 2026-12-07 correctness audit of Main found the sequence experiment with
// both arms paused: onboarding.EffectiveVariant served "", enrollment took
// "" for a started sequence, every step read "" as not paused, and sign-ups
// were enrolled with no arm and mailed E1. The guardrail check that paused
// the arms judged the holdout's unsubscribe rate, though the holdout gets no
// mail from the experiment. Pure: the overlay is a fixed one.

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/reengagement"
)

// Every arm of the sequence experiment paused: whichever arm the hash names,
// the network is enrolled under the experiment with no arm, and its row exits
// at once as paused, with no first step to send.
func TestOnboardingEnrollmentSendsNothingWhileEveryArmIsPaused(t *testing.T) {
	sequence := testEmailSequence()
	model.SetPausedVariantsForTest(map[string]map[string]bool{
		sequence.Id: {"control": true, model.ExperimentVariantHoldout: true},
	})
	defer model.SetPausedVariantsForTest(nil)
	now := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	cfg := &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{sequence}}

	for _, variant := range []string{"control", model.ExperimentVariantHoldout} {
		a := onboardingEnrollmentAssignment(cfg, networkInVariant(sequence, variant), now)
		connect.AssertEqual(t, sequence.Id, a.ExperimentId)
		connect.AssertEqual(t, "", a.Variant)
		connect.AssertEqual(t, onboarding.ExitPaused, onboardingEnrollmentExit(true, a.ExperimentId, a.Variant))
	}

	// the other enrollments are as before: a running arm starts the
	// sequence, as does no experiment at all; the holdout exits as holdout
	connect.AssertEqual(t, "", onboardingEnrollmentExit(true, sequence.Id, "control"))
	connect.AssertEqual(t, "", onboardingEnrollmentExit(true, "", ""))
	connect.AssertEqual(t, onboarding.ExitHoldout, onboardingEnrollmentExit(true, sequence.Id, model.ExperimentVariantHoldout))
	connect.AssertEqual(t, onboarding.ExitNoEmail, onboardingEnrollmentExit(false, sequence.Id, "control"))
}

// Every arm of the program-wide holdout paused stops all campaign email: the
// network is held out rather than passed to the sequence's own test, which
// would mail it.
func TestOnboardingEnrollmentSendsNothingWhileEveryProgramArmIsPaused(t *testing.T) {
	program := testProgramHoldout(model.ExperimentStatusRunning)
	sequence := testEmailSequence()
	model.SetPausedVariantsForTest(map[string]map[string]bool{
		program.Id: {"control": true, model.ExperimentVariantHoldout: true},
	})
	defer model.SetPausedVariantsForTest(nil)
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	cfg := &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{program, sequence}}

	a := onboardingEnrollmentAssignment(cfg, networkInVariant(sequence, "control"), now)
	connect.AssertEqual(t, true, a != nil)
	connect.AssertEqual(t, onboarding.ExitPaused, onboardingEnrollmentExit(true, a.ExperimentId, a.Variant))
}

// A row enrolled with no arm while every arm was paused stops at its next
// step, whatever the overlay says by then: it never had an arm to resume.
// A row with an arm follows the overlay, and a row of no experiment runs.
func TestOnboardingStepStopsRowsEnrolledWithoutAnArm(t *testing.T) {
	sequence := testEmailSequence()
	model.SetPausedVariantsForTest(map[string]map[string]bool{
		sequence.Id: {"control": true, model.ExperimentVariantHoldout: true},
	})
	defer model.SetPausedVariantsForTest(nil)
	now := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)

	decide := func(row *model.NetworkOnboarding, step string) onboarding.Decision {
		return onboarding.Decide(step, onboarding.Facts{
			Path:           onboarding.PathB,
			HasEmail:       true,
			ProductUpdates: true,
			NetworkExists:  true,
			Holdout:        row.EmailVariant == model.ExperimentVariantHoldout,
			Paused:         onboardingRowPaused(row, now),
		})
	}

	armless := &model.NetworkOnboarding{ExperimentId: sequence.Id, EmailVariant: ""}
	for _, step := range []string{onboarding.StepE1, onboarding.StepE2, onboarding.StepE3, onboarding.StepE4, onboarding.StepE5} {
		d := decide(armless, step)
		connect.AssertEqual(t, onboarding.ActionExit, d.Action)
		connect.AssertEqual(t, onboarding.ExitPaused, d.ExitReason)
	}

	model.SetPausedVariantsForTest(map[string]map[string]bool{})
	connect.AssertEqual(t, onboarding.ExitPaused, decide(armless, onboarding.StepE1).ExitReason)
	connect.AssertEqual(t, onboarding.ActionSend, decide(&model.NetworkOnboarding{ExperimentId: sequence.Id, EmailVariant: "control"}, onboarding.StepE1).Action)
	connect.AssertEqual(t, onboarding.ActionSend, decide(&model.NetworkOnboarding{}, onboarding.StepE1).Action)

	model.SetPausedVariantsForTest(map[string]map[string]bool{sequence.Id: {"control": true}})
	connect.AssertEqual(t, onboarding.ExitPaused, decide(&model.NetworkOnboarding{ExperimentId: sequence.Id, EmailVariant: "control"}, onboarding.StepE1).ExitReason)
}

// Re-engagement has the same rule: an episode opened with no arm, because
// every arm of the stream's test or of the program-wide holdout is paused,
// sends nothing. Its steps exit as paused, the trial stream's too.
func TestReengagementStepSendsNothingWhileEveryArmIsPaused(t *testing.T) {
	now := time.Date(2026, 12, 11, 2, 30, 0, 0, time.UTC)
	lapsed := testLapsedTest()
	streams := &model.ReengagementConfig{Experiments: []*model.OnboardingExperiment{lapsed}}
	program := testProgramHoldout(model.ExperimentStatusRunning)
	defer model.SetPausedVariantsForTest(nil)

	stepDecisions := func(row *model.NetworkReengagement) []reengagement.Decision {
		f := reengagement.Facts{
			Stream:         reengagement.StreamLapsed,
			HasEmail:       true,
			NetworkExists:  true,
			ProductUpdates: true,
		}
		reengagementArmFacts(&f, row)
		trial := f
		trial.Stream = reengagement.StreamTrial
		trial.Pro = true
		trial.Trial = reengagement.TrialFacts{
			StartedAt:     now.Add(-36 * time.Hour),
			EndAt:         now.Add(12 * 24 * time.Hour),
			Found:         true,
			TemplateReady: true,
			Now:           now,
		}
		return []reengagement.Decision{
			reengagement.Decide(reengagement.StepR2, f, reengagement.Schedule{}),
			reengagement.Decide(reengagement.StepT1, trial, reengagement.Schedule{}),
		}
	}

	cases := []struct {
		name          string
		onboardingCfg *model.OnboardingConfig
		paused        map[string]map[string]bool
	}{
		{"stream test", &model.OnboardingConfig{}, map[string]map[string]bool{lapsed.Id: {"control": true, model.ExperimentVariantHoldout: true}}},
		{"program holdout", &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{program}}, map[string]map[string]bool{program.Id: {"control": true, model.ExperimentVariantHoldout: true}}},
	}
	for _, c := range cases {
		model.SetPausedVariantsForTest(c.paused)
		networkId := networkInVariant(lapsed, "control")
		a := reengagementEpisodeAssignment(c.onboardingCfg, streams, networkId, reengagement.StreamLapsed, now)
		if a == nil {
			t.Fatalf("%s: no assignment", c.name)
		}
		row := &model.NetworkReengagement{NetworkId: networkId, Stream: reengagement.StreamLapsed, ExperimentId: a.ExperimentId, Variant: a.Variant}
		for _, d := range stepDecisions(row) {
			if d.Action != reengagement.ActionExit || d.ExitReason != reengagement.ExitPaused {
				t.Errorf("%s: episode with assignment %+v decided %+v, want exit paused", c.name, *a, d)
			}
		}
	}

	// a running arm still mails, and the holdout runs virtual sends
	model.SetPausedVariantsForTest(map[string]map[string]bool{})
	for variant, action := range map[string]string{"control": reengagement.ActionSend, model.ExperimentVariantHoldout: reengagement.ActionVirtual} {
		row := &model.NetworkReengagement{Stream: reengagement.StreamLapsed, ExperimentId: lapsed.Id, Variant: variant}
		for _, d := range stepDecisions(row) {
			connect.AssertEqual(t, action, d.Action)
		}
	}
}

// The mail guardrails judge the arms the experiment mails. The holdout of an
// email surface gets no campaign email from it, so mail other programs or the
// transactional account email bring it never pauses it, however few its sends;
// the mailed arm is judged as before, and so is the refund guardrail for every
// arm.
func TestOnboardingGuardrailsJudgeMailOnlyOnMailedArms(t *testing.T) {
	for _, e := range []*model.OnboardingExperiment{testEmailSequence(), testProgramHoldout(model.ExperimentStatusRunning)} {
		e.Guardrails = map[string]float64{
			onboarding.GuardrailUnsubscribeRate: 0.005,
			onboarding.GuardrailComplaintRate:   0.001,
			onboarding.GuardrailRefundRate:      0.06,
		}
		e.MinExposures = 1000
		quiet := onboarding.GuardrailInput{Exposures: 2000, Sent: 1900, Delivered: 1880, Unsubscribe: 3, Complaint: 1, ProStart14d: 40, Refund60d: 1}

		// the holdout's unsubscribes and complaints come from mail the
		// experiment did not send
		totals := map[string]onboarding.GuardrailInput{
			"control":                      quiet,
			model.ExperimentVariantHoldout: {Exposures: 2000, Sent: 60, Delivered: 60, Unsubscribe: 9, Complaint: 3, ProStart14d: 40, Refund60d: 1},
		}
		if breaches := onboardingGuardrailBreaches(e, totals, map[string]bool{}); len(breaches) != 0 {
			t.Fatalf("%s: the unmailed holdout was judged on mail: %+v", e.Id, breaches)
		}

		// the mailed arm's unsubscribes still pause it
		loud := quiet
		loud.Unsubscribe = 40
		totals = map[string]onboarding.GuardrailInput{"control": loud, model.ExperimentVariantHoldout: quiet}
		breaches := onboardingGuardrailBreaches(e, totals, map[string]bool{})
		connect.AssertEqual(t, 1, len(breaches))
		connect.AssertEqual(t, "control", breaches[0].variant)
		connect.AssertEqual(t, onboarding.GuardrailUnsubscribeRate, breaches[0].decision.Guardrail)
		// unless it is paused already
		connect.AssertEqual(t, 0, len(onboardingGuardrailBreaches(e, totals, map[string]bool{"control": true})))

		// refunds are judged on every arm
		refunds := quiet
		refunds.Refund60d = 10
		totals = map[string]onboarding.GuardrailInput{"control": quiet, model.ExperimentVariantHoldout: refunds}
		breaches = onboardingGuardrailBreaches(e, totals, map[string]bool{})
		connect.AssertEqual(t, 1, len(breaches))
		connect.AssertEqual(t, model.ExperimentVariantHoldout, breaches[0].variant)
		connect.AssertEqual(t, onboarding.GuardrailRefundRate, breaches[0].decision.Guardrail)
	}
}
