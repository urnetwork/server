package model

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server/v2026"
)

// The apps' reminder test in the checked-in reengagement.yml, once the
// registry carries it (it holds before and after, so the server and config
// repos merge in either order): a valid entry on the reminder surface,
// running 50/50 between control (reminders) and holdout, which the plan
// response assigns from its start.
func TestReengageReminderTestInRegistryFile(t *testing.T) {
	data := configRepoFile(t, filepath.Join("main", "reengagement.yml"))
	var y reengagementYaml
	connect.AssertEqual(t, nil, yaml.Unmarshal(data, &y))
	raw := 0
	for _, e := range y.Reengagement.Experiments {
		if e != nil && e.Surface == ExperimentSurfaceReengageReminder {
			raw += 1
		}
	}
	if raw == 0 {
		t.Skip("the registry has no reminder test yet")
	}
	c := newReengagementConfig(&y.Reengagement)
	var reminder *OnboardingExperiment
	for _, e := range c.Experiments {
		if e.Surface == ExperimentSurfaceReengageReminder {
			connect.AssertEqual(t, (*OnboardingExperiment)(nil), reminder)
			reminder = e
		}
	}
	if reminder == nil {
		t.Fatal("the reminder test does not validate")
	}
	connect.AssertEqual(t, ExperimentStatusRunning, reminder.Status)
	connect.AssertEqual(t, 50.0, reminder.Allocation["control"])
	connect.AssertEqual(t, 50.0, reminder.Allocation[ExperimentVariantHoldout])
	start, err := parseExperimentDay(reminder.Start)
	connect.AssertEqual(t, nil, err)
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if start != nil && at.Before(*start) {
		at = start.Add(time.Hour)
	}
	a := c.AssignmentForSurface(server.NewId(), ExperimentSurfaceReengageReminder, at)
	if a == nil {
		t.Fatal("no assignment once the test runs")
	}
	connect.AssertEqual(t, reminder.Id, a.ExperimentId)
	connect.AssertEqual(t, true, a.Variant == "control" || a.Variant == ExperimentVariantHoldout)
}
