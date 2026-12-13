package model

import (
	"path/filepath"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/reengagement"
)

// With stream T on, the checked-in reengagement.yml hands every trial scan
// from the test's start to reengage_trial_1, split evenly, on trial_to_paid_35d:
// the scan opens no trial episode outside a running test
// (controller.reengagementTrialTestRunning), and an episode keeps its arm.
func TestReengagementTrialStreamHasItsTest(t *testing.T) {
	data := configRepoFile(t, filepath.Join("main", "reengagement.yml"))
	var y reengagementYaml
	if err := yaml.Unmarshal(data, &y); err != nil {
		t.Fatal(err)
	}
	c := newReengagementConfig(&y.Reengagement)
	if !c.StreamEnabled(reengagement.StreamTrial) {
		t.Skip("stream T is off in this config")
	}
	var test *OnboardingExperiment
	for _, e := range c.Experiments {
		if e.Id == "reengage_trial_1" {
			test = e
		}
	}
	if test == nil {
		t.Fatal("streams.trial is on without reengage_trial_1")
	}
	if test.Surface != ExperimentSurfaceReengagementTrial || test.PrimaryMetric != "trial_to_paid_35d" {
		t.Fatalf("reengage_trial_1: surface %s, primary %s", test.Surface, test.PrimaryMetric)
	}
	start, err := ParseExperimentDay(test.Start)
	if err != nil || start == nil {
		t.Fatalf("reengage_trial_1 start %q", test.Start)
	}
	for _, at := range []time.Time{start.Add(2*time.Hour + 30*time.Minute), start.Add(60*24*time.Hour + 2*time.Hour + 30*time.Minute)} {
		arms := map[string]int{}
		const networks = 4000
		for i := 0; i < networks; i++ {
			a := c.AssignmentForSurface(server.NewId(), ExperimentSurfaceReengagementTrial, at)
			if a == nil || a.ExperimentId != "reengage_trial_1" {
				t.Fatalf("%s: the trial scan's assignment %+v", at, a)
			}
			arms[a.Variant] += 1
		}
		for _, arm := range []string{"control", ExperimentVariantHoldout} {
			if share := float64(arms[arm]) / networks; share < 0.45 || 0.55 < share {
				t.Fatalf("%s: %s holds %.3f of the trial scan, want half", at, arm, share)
			}
		}
	}
	// the day before the start no test covers the stream, so no trial
	// episode opens that day
	if a := c.AssignmentForSurface(server.NewId(), ExperimentSurfaceReengagementTrial, start.Add(-21*time.Hour)); a != nil {
		t.Fatalf("a test covers the trial scan before reengage_trial_1's start: %+v", a)
	}
}
