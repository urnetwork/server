// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// The in-app offer experiments read exposure from the onboarding's welcome
// offer decision, recorded in every arm as offer.screen.eligible: the client
// sends it where the flow decides whether to show the offer, with the surface
// the decision is for and whether this client shows it (false in the
// holdout). The closed schema accepts it from a client.
func TestNormalizeClientEventAcceptsTheWelcomeOfferDecision(t *testing.T) {
	now := time.Date(2026, 11, 30, 21, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		surface string
		shows   bool
	}{
		{surface: "intro_step", shows: true},
		{surface: "intro_step", shows: false},
		{surface: "final_screen", shows: true},
	} {
		event, err := normalizeClientEvent(&ClientEvent{
			Name:     "offer.screen.eligible",
			Platform: "android",
			Props: map[string]any{
				"surface":    c.surface,
				"shows":      c.shows,
				"experiment": "offer_screen_test",
				"variant":    "holdout",
			},
		}, now)
		if err != nil {
			t.Errorf("surface %s shows %t: refused: %v", c.surface, c.shows, err)
			continue
		}
		connect.AssertEqual(t, c.surface, event.Props["surface"])
		connect.AssertEqual(t, c.shows, event.Props["shows"])
	}

	// the decision names an onboarding surface and says whether it shows
	refusals := []map[string]any{
		{"surface": "email_link", "shows": true},
		{"surface": "intro_step"},
		{"shows": true},
		{"surface": "intro_step", "shows": "yes"},
		{"surface": "intro_step", "shows": true, "price_shown": 1.0},
	}
	for _, props := range refusals {
		if _, err := normalizeClientEvent(&ClientEvent{Name: "offer.screen.eligible", Platform: "web", Props: props}, now); err == nil {
			t.Errorf("props %v: expected a refusal", props)
		}
	}
}

// A decision is stamped with the experiment of the surface it names, as an
// offer.screen.shown is: an experiment on the final screen alone takes the
// final screen's decisions, and the in-app offer experiment (offer.in_app,
// the intro step and the final screen together) takes the rest.
func TestClientEventAssignmentStampsTheWelcomeOfferDecisionBySurface(t *testing.T) {
	inApp := &model.ExperimentAssignment{ExperimentId: "offer_screen_test", Variant: "holdout"}
	finalScreen := &model.ExperimentAssignment{ExperimentId: "final_copy_test", Variant: "months"}
	assignments := map[string]*model.ExperimentAssignment{
		model.ExperimentSurfaceOfferInApp:       inApp,
		model.ExperimentSurfaceOfferFinalScreen: finalScreen,
	}
	decision := func(surface string) *model.OnboardingEvent {
		return &model.OnboardingEvent{Name: "offer.screen.eligible", Props: map[string]any{"surface": surface, "shows": false}}
	}
	connect.AssertEqual(t, inApp, clientEventAssignment(assignments, decision("intro_step")))
	connect.AssertEqual(t, finalScreen, clientEventAssignment(assignments, decision("final_screen")))

	// with only the in-app offer experiment, every decision is its exposure
	onlyInApp := map[string]*model.ExperimentAssignment{model.ExperimentSurfaceOfferInApp: inApp}
	connect.AssertEqual(t, inApp, clientEventAssignment(onlyInApp, decision("intro_step")))
	connect.AssertEqual(t, inApp, clientEventAssignment(onlyInApp, decision("final_screen")))
}
