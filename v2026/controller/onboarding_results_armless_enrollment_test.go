// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
)

// An email sign-up enrolled while every arm of the sequence experiment was
// paused names the experiment and no arm (onboarding.AssignmentStopped): it
// was served neither arm, so the experiment's rows count it in neither,
// whatever its hash would assign; the funnel still counts it. The rollup used
// to count such a network in its hash's arm: from 2026-12-04, when the
// guardrail paused email_sequence_2's control after its holdout, every
// sign-up enrolled with no arm went to both arms, and from 12-05 to 12-09,
// before the stop reached the enrollment, the networks in the holdout's share
// were mailed.
func TestTheRollupCountsAnEnrollmentWithNoArmInNeitherArm(t *testing.T) {
	experiment := &model.OnboardingExperiment{
		Id:         "email_sequence_test",
		Surface:    model.ExperimentSurfaceEmailSequence,
		Status:     model.ExperimentStatusRunning,
		Start:      "2026-11-18",
		Allocation: map[string]float64{"control": 50, "holdout": 50},
		Variants:   map[string]map[string]any{"control": {"template": "default"}, "holdout": {"template": "none"}},
	}
	config := &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{experiment}}
	cohortAt := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)

	cohort := []*model.NetworkOnboarding{}
	facts := map[server.Id]*onboarding.NetworkFacts{}
	enroll := func(hashed string, served string) {
		row := &model.NetworkOnboarding{
			NetworkId:    resultsFunnelTestNetworkIn(experiment, hashed),
			CreatedAt:    cohortAt,
			Email:        true,
			Platform:     "android",
			Path:         "b",
			ExperimentId: experiment.Id,
			EmailVariant: served,
		}
		cohort = append(cohort, row)
		f := &onboarding.NetworkFacts{CohortAt: cohortAt, FirstEventAt: map[string]time.Time{}}
		if served != "holdout" {
			// the mail went out, to an arm or to none
			f.FirstEventAt[onboarding.EventEmailSent] = cohortAt.Add(24 * time.Hour)
		}
		facts[row.NetworkId] = f
	}
	enroll("control", "control")
	enroll("holdout", "holdout")
	// every arm paused: no arm, whichever the hash names
	enroll("control", "")
	enroll("holdout", "")
	enroll("holdout", "")

	exposures := map[string]int{}
	sent := map[string]int{}
	for _, r := range buildOnboardingResultsRows(config, cohort, facts, cohortAt.Add(15*24*time.Hour)) {
		experimentId := r.Experiment
		if strings.HasPrefix(experimentId, experiment.Id+"@") {
			experimentId = experiment.Id + "@cohort"
		}
		exposures[experimentId+"/"+r.Variant] += r.Exposures
		sent[experimentId+"/"+r.Variant] += r.Sent
	}
	connect.AssertEqual(t, 1, exposures[experiment.Id+"/control"])
	connect.AssertEqual(t, 1, exposures[experiment.Id+"/holdout"])
	connect.AssertEqual(t, 1, sent[experiment.Id+"/control"])
	// the holdout holds no network that was mailed
	connect.AssertEqual(t, 0, sent[experiment.Id+"/holdout"])
	// the sign-up cohort rows follow the experiment's
	connect.AssertEqual(t, 1, exposures[experiment.Id+"@cohort/control"])
	connect.AssertEqual(t, 1, exposures[experiment.Id+"@cohort/holdout"])
	// the funnel counts every sign-up
	connect.AssertEqual(t, 5, exposures[ResultsExperimentAll+"/"+ResultsVariantAll])
}
