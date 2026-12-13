package controller

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The apps' in-app reminder test (the sdk's ReengageInApp): the plan
// response carries its assignment beside the onboarding tests', and the apps'
// reengage.* events are stamped with it.

func reengageReminderTestConfig() *model.ReengagementConfig {
	return &model.ReengagementConfig{
		Experiments: []*model.OnboardingExperiment{
			{
				Id:         "reengage_reminder_1",
				Surface:    model.ExperimentSurfaceReengageReminder,
				Status:     model.ExperimentStatusRunning,
				Start:      "2026-12-01",
				Allocation: map[string]float64{"control": 50, "holdout": 50},
				Variants: map[string]map[string]any{
					"control": {"reminders": "on"},
					"holdout": {"reminders": "off"},
				},
			},
			// an email stream's test never reaches the plan response
			{
				Id:         "reengage_lapsed_test",
				Surface:    model.ExperimentSurfaceReengagementLapsed,
				Status:     model.ExperimentStatusRunning,
				Start:      "2026-11-03",
				Allocation: map[string]float64{"control": 50, "holdout": 50},
				Variants: map[string]map[string]any{
					"control": {"template": "default"},
					"holdout": {"template": "none"},
				},
			},
		},
	}
}

// reengageTestNetworkId is a fixed id per index, so the split is the same on
// every run.
func reengageTestNetworkId(index int) server.Id {
	idBytes := make([]byte, 16)
	binary.BigEndian.PutUint64(idBytes[8:], uint64(index)+1)
	idBytes[0] = 0x01
	return server.RequireIdFromBytes(idBytes)
}

// The plan response's experiments carry the reminder test from its start, by
// the registry's network hash, about half and half; never an email stream's
// test, and nothing before the start.
func TestPlanExperimentAssignmentsCarryTheReminderTest(t *testing.T) {
	defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{})()
	defer model.Testing_SetReengagementConfig(reengageReminderTestConfig())()
	experiment := model.Reengagement().Experiments[0]

	before := time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)
	_, assigned := planExperimentAssignments(reengageTestNetworkId(0), before)[model.ExperimentSurfaceReengageReminder]
	connect.AssertEqual(t, false, assigned)

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	holdout := 0
	networkCount := 2000
	for i := 0; i < networkCount; i += 1 {
		networkId := reengageTestNetworkId(i)
		assignments := planExperimentAssignments(networkId, now)
		a := assignments[model.ExperimentSurfaceReengageReminder]
		if a == nil {
			t.Fatalf("network %d: no reminder assignment", i)
		}
		connect.AssertEqual(t, "reengage_reminder_1", a.ExperimentId)
		connect.AssertEqual(t, experiment.Assign(networkId), a.Variant)
		// the same answer every time
		connect.AssertEqual(t, a.Variant, planExperimentAssignments(networkId, now)[model.ExperimentSurfaceReengageReminder].Variant)
		_, lapsed := assignments[model.ExperimentSurfaceReengagementLapsed]
		connect.AssertEqual(t, false, lapsed)
		if a.Variant == model.ExperimentVariantHoldout {
			holdout += 1
		}
	}
	if holdout < networkCount*45/100 || networkCount*55/100 < holdout {
		t.Fatalf("holdout %d of %d", holdout, networkCount)
	}
}

// reengage.* events are exposures of the reminder test; offer.* events keep
// the offer test; others carry none.
func TestClientEventAssignmentStampsReengageEvents(t *testing.T) {
	reminder := &model.ExperimentAssignment{ExperimentId: "reengage_reminder_1", Variant: "holdout"}
	offer := &model.ExperimentAssignment{ExperimentId: "offer_test", Variant: "control"}
	assignments := map[string]*model.ExperimentAssignment{
		model.ExperimentSurfaceReengageReminder: reminder,
		model.ExperimentSurfaceOfferInApp:       offer,
	}
	for _, name := range []string{
		model.EventReengageReminderScheduled, model.EventReengageReminderOpened, model.EventReengageReminderSettingChanged,
		model.EventReengageWelcomeBackShown, model.EventReengageWelcomeBackConnect, model.EventReengageWelcomeBackDismissed,
		model.EventReengageReasonSubmitted, model.EventReengageAutoConnectShown, model.EventReengageAutoConnectAccepted,
		model.EventReengageAutoConnectDismissed,
	} {
		connect.AssertEqual(t, reminder, clientEventAssignment(assignments, &model.OnboardingEvent{Name: name}))
	}
	connect.AssertEqual(t, offer, clientEventAssignment(assignments, &model.OnboardingEvent{Name: model.EventOfferCardTapped}))
	connect.AssertEqual(t, (*model.ExperimentAssignment)(nil), clientEventAssignment(assignments, &model.OnboardingEvent{Name: model.EventConnectFirst}))
	// without a running reminder test the events carry none
	delete(assignments, model.ExperimentSurfaceReengageReminder)
	connect.AssertEqual(t, (*model.ExperimentAssignment)(nil), clientEventAssignment(assignments, &model.OnboardingEvent{Name: model.EventReengageReminderScheduled}))
}

// The plan response's items for the apps come from the config's highlights,
// flattened per platform, and are a list even without highlights.
func TestReengageAppHighlightsFromConfig(t *testing.T) {
	defer model.Testing_SetReengagementConfig(&model.ReengagementConfig{
		Highlights: []*model.ReengagementHighlightConfig{
			{Id: "connection_fixes", Released: map[string]string{"windows": "2026-10-22", "android": "2026-11-25"}},
			{Id: "post_quantum", Released: map[string]string{}},
			{Id: "broken", Released: map[string]string{"linux": "not a date"}},
		},
	})()
	highlights := model.Reengagement().AppHighlights()
	connect.AssertEqual(t, 2, len(highlights))
	connect.AssertEqual(t, "android", highlights[0].Platform)
	connect.AssertEqual(t, time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC), highlights[0].ReleasedAt)
	connect.AssertEqual(t, "windows", highlights[1].Platform)

	defer model.Testing_SetReengagementConfig(&model.ReengagementConfig{})()
	connect.AssertEqual(t, 0, len(model.Reengagement().AppHighlights()))
	connect.AssertEqual(t, true, model.Reengagement().AppHighlights() != nil)
}
