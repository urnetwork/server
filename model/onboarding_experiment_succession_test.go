// SPDX-License-Identifier: MPL-2.0

package model

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

func testSuccessionEntry(id string, surface string, status string, start string, stop string) *OnboardingExperiment {
	return &OnboardingExperiment{Id: id, Surface: surface, Status: status, Start: start, Stop: stop,
		Variants: map[string]map[string]any{"control": {}, ExperimentVariantHoldout: {}}}
}

// The registry of 2026-12-21: the mail sequence's test and the welcome
// offer's both stop on 12-22 with nothing after them. Each is a gap, and the
// successors starting that day close both. A successor a day late, a draft
// one or one on another surface closes nothing.
func TestExperimentStopGapsNameTheTestsWithNoSuccessor(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	sequence := testSuccessionEntry("sequence_2", ExperimentSurfaceEmailSequence, ExperimentStatusRunning, "2026-11-18", "2026-12-22")
	offer := testSuccessionEntry("offer_2", ExperimentSurfaceOfferInApp, ExperimentStatusRunning, "2026-11-18", "2026-12-22")
	nextSequence := testSuccessionEntry("sequence_3", ExperimentSurfaceEmailSequence, ExperimentStatusRunning, "2026-12-22", "")
	nextOffer := testSuccessionEntry("offer_3", ExperimentSurfaceOfferInApp, ExperimentStatusRunning, "2026-12-22", "2027-01-26")

	gaps := ExperimentStopGaps([]*OnboardingExperiment{sequence, offer}, now)
	connect.AssertEqual(t, 2, len(gaps))
	connect.AssertEqual(t, true, strings.HasPrefix(gaps[0], "sequence_2 stops on 2026-12-22"))
	connect.AssertEqual(t, true, strings.HasPrefix(gaps[1], "offer_2 stops on 2026-12-22"))
	connect.AssertEqual(t, 0, len(ExperimentStopGaps([]*OnboardingExperiment{sequence, nextSequence, offer, nextOffer}, now)))

	late := testSuccessionEntry("sequence_late", ExperimentSurfaceEmailSequence, ExperimentStatusRunning, "2026-12-23", "")
	draft := testSuccessionEntry("sequence_draft", ExperimentSurfaceEmailSequence, ExperimentStatusDraft, "2026-12-22", "")
	for _, other := range []*OnboardingExperiment{late, draft, nextOffer} {
		connect.AssertEqual(t, 1, len(ExperimentStopGaps([]*OnboardingExperiment{sequence, other}, now)))
	}

	// a mail test needs its successor from the day it has a stop, a welcome
	// offer test from two weeks before its own; other surfaces may end
	early := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	connect.AssertEqual(t, 1, len(ExperimentStopGaps([]*OnboardingExperiment{sequence, offer}, early)))
	stream := testSuccessionEntry("lapsed_1", ExperimentSurfaceReengagementLapsed, ExperimentStatusRunning, "2026-11-03", "2026-12-22")
	connect.AssertEqual(t, 1, len(ExperimentStopGaps([]*OnboardingExperiment{stream}, early)))
	ending := testSuccessionEntry("offer_email_1", ExperimentSurfaceOfferEmail, ExperimentStatusRunning, "2026-11-18", "2026-12-22")
	connect.AssertEqual(t, 0, len(ExperimentStopGaps([]*OnboardingExperiment{ending}, now)))

	// a sequence test closed by hand with nothing running
	closed := testSuccessionEntry("sequence_1", ExperimentSurfaceEmailSequence, ExperimentStatusDone, "2026-09-15", "2026-10-27")
	connect.AssertEqual(t, 1, len(ExperimentStopGaps([]*OnboardingExperiment{closed, draft}, now)))
	connect.AssertEqual(t, 0, len(ExperimentStopGaps([]*OnboardingExperiment{closed, sequence, nextSequence}, now)))
	connect.AssertEqual(t, 0, len(ExperimentStopGaps([]*OnboardingExperiment{draft}, now)))
}

// A sequence test is closed from its stop until another runs, however it was
// closed; one that has not started, a draft, and no test at all are not.
func TestSequenceTestClosedFromTheStopUntilTheSuccessor(t *testing.T) {
	sequence := testSuccessionEntry("sequence_2", ExperimentSurfaceEmailSequence, ExperimentStatusRunning, "2026-11-18", "2026-12-22")
	successor := testSuccessionEntry("sequence_3", ExperimentSurfaceEmailSequence, ExperimentStatusRunning, "2026-12-24", "")
	stop := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	c := &OnboardingConfig{Experiments: []*OnboardingExperiment{sequence, successor}}
	connect.AssertEqual(t, false, c.SequenceTestClosed(stop.Add(-time.Second)))
	connect.AssertEqual(t, true, c.SequenceTestClosed(stop))
	connect.AssertEqual(t, true, c.SequenceTestClosed(stop.Add(48*time.Hour-time.Second)))
	connect.AssertEqual(t, false, c.SequenceTestClosed(stop.Add(48*time.Hour)))

	paused := testSuccessionEntry("sequence_1", ExperimentSurfaceEmailSequence, ExperimentStatusPaused, "2026-09-15", "")
	connect.AssertEqual(t, true, (&OnboardingConfig{Experiments: []*OnboardingExperiment{paused}}).SequenceTestClosed(stop))
	draft := testSuccessionEntry("sequence_4", ExperimentSurfaceEmailSequence, ExperimentStatusDraft, "", "")
	connect.AssertEqual(t, false, (&OnboardingConfig{Experiments: []*OnboardingExperiment{draft}}).SequenceTestClosed(stop))
	connect.AssertEqual(t, false, (&OnboardingConfig{Experiments: []*OnboardingExperiment{successor}}).SequenceTestClosed(stop))
	connect.AssertEqual(t, false, (&OnboardingConfig{}).SequenceTestClosed(stop))
}

// The checked-in registries (config/main/onboarding.yml and
// reengagement.yml, next to the server checkout or at URNETWORK_CONFIG_ROOT)
// leave no such gap. A failure names the entry: register its successor from
// its stop's day, and release that config before it.
func TestRegistryFilesFollowEveryStop(t *testing.T) {
	now := server.NowUtc()
	var o onboardingYaml
	connect.AssertEqual(t, nil, yaml.Unmarshal(configRepoFile(t, filepath.Join("main", "onboarding.yml")), &o))
	for _, gap := range ExperimentStopGaps(o.Onboarding.Experiments, now) {
		t.Errorf("onboarding.yml: %s", gap)
	}
	var r reengagementYaml
	connect.AssertEqual(t, nil, yaml.Unmarshal(configRepoFile(t, filepath.Join("main", "reengagement.yml")), &r))
	for _, gap := range ExperimentStopGaps(r.Reengagement.Experiments, now) {
		t.Errorf("reengagement.yml: %s", gap)
	}
}
