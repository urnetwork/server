// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/reengagement"
)

// Stream T opens episodes only while a test runs on its surface: a scan
// outside every running test would mail the whole stream with no holdout.
// A running entry on another surface, a draft, or a test before its start or
// after its stop does not count.
func TestReengagementTrialTestRunning(t *testing.T) {
	now := time.Date(2026, 12, 5, 2, 30, 0, 0, time.UTC)
	entry := func(surface string, status string, start string, stop string) *model.OnboardingExperiment {
		return &model.OnboardingExperiment{
			Id: "x_" + surface + "_" + status, Surface: surface, Status: status, Start: start, Stop: stop,
			Allocation: map[string]float64{"control": 50, model.ExperimentVariantHoldout: 50},
			Variants:   map[string]map[string]any{"control": {}, model.ExperimentVariantHoldout: {}},
		}
	}
	cases := []struct {
		name        string
		experiments []*model.OnboardingExperiment
		want        bool
	}{
		{"none", nil, false},
		{"running on the surface", []*model.OnboardingExperiment{entry(model.ExperimentSurfaceReengagementTrial, model.ExperimentStatusRunning, "2026-12-03", "")}, true},
		{"another surface", []*model.OnboardingExperiment{entry(model.ExperimentSurfaceReengagementLapsed, model.ExperimentStatusRunning, "2026-11-03", "")}, false},
		{"a draft", []*model.OnboardingExperiment{entry(model.ExperimentSurfaceReengagementTrial, model.ExperimentStatusDraft, "2026-12-03", "")}, false},
		{"not started", []*model.OnboardingExperiment{entry(model.ExperimentSurfaceReengagementTrial, model.ExperimentStatusRunning, "2026-12-06", "")}, false},
		{"stopped", []*model.OnboardingExperiment{entry(model.ExperimentSurfaceReengagementTrial, model.ExperimentStatusRunning, "2026-12-03", "2026-12-04")}, false},
	}
	for _, c := range cases {
		cfg := model.NewReengagementConfigForTest(&model.ReengagementConfig{Experiments: c.experiments})
		if got := reengagementTrialTestRunning(cfg, now); got != c.want {
			t.Errorf("%s: %t, want %t", c.name, got, c.want)
		}
	}
}

// T1's send plan carries the trial's end and the Pro plan's hosted proxy cap
// the server enforces; without a trial window the date stays empty.
func TestReengagementTrialParams(t *testing.T) {
	end := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	in := reengagement.ParamsInput{}
	reengagementTrialParams(&in, reengagement.Facts{Stream: reengagement.StreamTrial, Trial: reengagement.TrialFacts{Found: true, EndAt: end}})
	if in.TrialEndAt == nil || !in.TrialEndAt.Equal(end) || in.ProProxies != model.ProHostedProxyLimit() || in.ProProxies <= 0 {
		t.Fatalf("params input: %+v", in)
	}
	in = reengagement.ParamsInput{}
	reengagementTrialParams(&in, reengagement.Facts{Stream: reengagement.StreamTrial})
	if in.TrialEndAt != nil {
		t.Fatalf("no trial window: %+v", in)
	}
}
