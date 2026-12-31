package controller

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// The out-of-data upsell's contract (owner 2026-12-15): the apps issue the
// welcome offer when a free account runs out of today's free data (surface
// out_of_data), and report the out-of-data screen and the data and plan
// alerts as client events.

// out_of_data is an in-app surface beside the onboarding's; empty is the
// intro step; email_link (the campaign engine's) and anything else is refused
// as "Unknown surface.", which the apps answer with the regular trial.
func TestOnboardingOfferIssueSurface(t *testing.T) {
	for _, c := range []struct {
		value   string
		surface string
	}{
		{"", model.OnboardingOfferSurfaceIntroStep},
		{"intro_step", model.OnboardingOfferSurfaceIntroStep},
		{"final_screen", model.OnboardingOfferSurfaceFinalScreen},
		{"account", model.OnboardingOfferSurfaceAccount},
		{"out_of_data", model.OnboardingOfferSurfaceOutOfData},
		{" out_of_data ", model.OnboardingOfferSurfaceOutOfData},
		{"extension", model.OnboardingOfferSurfaceExtension},
	} {
		surface, ok := onboardingOfferIssueSurface(c.value)
		connect.AssertEqual(t, true, ok)
		connect.AssertEqual(t, c.surface, surface)
	}
	for _, value := range []string{"email_link", "out-of-data", "OUT_OF_DATA", "paywall"} {
		_, ok := onboardingOfferIssueSurface(value)
		connect.AssertEqual(t, false, ok)
	}
	// the stored surface fits network_onboarding_offer.surface varchar(32)
	connect.AssertEqual(t, true, len(model.OnboardingOfferSurfaceOutOfData) <= 32)
}

// The upsell and alert events are no experiment's exposures.
func TestClientEventAssignmentLeavesOutOfDataUpsellEventsUnstamped(t *testing.T) {
	assignments := map[string]*model.ExperimentAssignment{
		model.ExperimentSurfaceReengageReminder: {ExperimentId: "reengage_reminder_1", Variant: "control"},
		model.ExperimentSurfaceOfferInApp:       {ExperimentId: "offer_test", Variant: "control"},
	}
	for _, name := range []string{model.EventAlertDataLowShown, model.EventAlertProEndingShown, model.EventUpsellOutOfDataShown, model.EventUpsellOutOfDataTapped} {
		connect.AssertEqual(t, (*model.ExperimentAssignment)(nil), clientEventAssignment(assignments, &model.OnboardingEvent{Name: name}))
	}
}

// The upsell and alert events pass the client event schema with their props,
// and an offer shown on the out-of-data screen may name its surface.
func TestNormalizeOutOfDataUpsellEvents(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name  string
		props map[string]any
	}{
		{model.EventAlertDataLowShown, nil},
		{model.EventAlertProEndingShown, map[string]any{}},
		{model.EventUpsellOutOfDataShown, map[string]any{"plan": "free", "offer": "welcome"}},
		{model.EventUpsellOutOfDataTapped, map[string]any{"plan": "pro", "offer": "data"}},
		{model.EventOfferScreenShown, map[string]any{"surface": "out_of_data"}},
	} {
		event, err := normalizeClientEvent(&ClientEvent{Name: c.name, Platform: "android", Props: c.props}, now)
		if err != nil {
			t.Fatalf("%s: %s", c.name, err)
		}
		connect.AssertEqual(t, c.name, event.Name)
	}
	_, err := normalizeClientEvent(&ClientEvent{Name: model.EventUpsellOutOfDataShown, Platform: "ios", Props: map[string]any{"plan": "free"}}, now)
	connect.AssertEqual(t, true, err != nil)
}
