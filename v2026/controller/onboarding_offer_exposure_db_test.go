// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The welcome offer decision through POST /client/events: stored once per
// network and surface (a flow that runs again, or a client that resends,
// adds nothing), stamped with the in-app offer experiment and the network's
// arm whichever arm it is in, and the decision's own props kept as sent.
func TestClientEventsRecordTheWelcomeOfferDecisionOncePerSurface(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		experiment := &model.OnboardingExperiment{
			Id:         "offer_screen_test",
			Surface:    model.ExperimentSurfaceOfferInApp,
			Status:     model.ExperimentStatusRunning,
			Allocation: map[string]float64{"control": 50, "holdout": 50},
			Variants:   map[string]map[string]any{"control": {"copy": "offer_copy_v1"}, "holdout": {"copy": "none"}},
		}
		defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{experiment}})()

		// one network in each arm: new ids until the hash assigns the arm
		networkIn := func(variant string) server.Id {
			for {
				networkId := server.NewId()
				if experiment.Assign(networkId) == variant {
					return networkId
				}
			}
		}
		for _, arm := range []string{"control", model.ExperimentVariantHoldout} {
			name := "synthetic-offer-decision-" + arm
			networkId := networkIn(arm)
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, userId)
			// a country the offer's country rule allows: the decision of a
			// network it refuses is not stored (onboarding_offer_country_db_test.go)
			createWelcomeOfferSignupRow(ctx, networkId, welcomeOfferAllowedTestCountry)
			clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
			shows := arm != model.ExperimentVariantHoldout

			decision := func(surface string) *ClientEvent {
				return &ClientEvent{
					Name:     "offer.screen.eligible",
					Platform: "android",
					Props:    map[string]any{"surface": surface, "shows": shows, "experiment": experiment.Id, "variant": arm},
				}
			}
			send := func(events ...*ClientEvent) {
				result, err := ClientEventsSend(&ClientEventsSendArgs{Events: events}, clientSession)
				if err != nil {
					t.Fatal(err)
				}
				if result.Accepted != len(events) || len(result.Rejected) != 0 {
					refusals := []string{}
					for _, rejection := range result.Rejected {
						refusals = append(refusals, rejection.Message)
					}
					t.Fatalf("%s: accepted %d of %d, rejected %q", name, result.Accepted, len(events), refusals)
				}
			}
			// the decision twice in one batch, again in a later batch (the
			// flow ran again), and the final screen's own decision
			send(decision("intro_step"), decision("intro_step"))
			send(decision("intro_step"), decision("final_screen"))

			bySurface := map[string]int{}
			for _, event := range model.ListOnboardingEvents(ctx, networkId, 100) {
				if event.Name != "offer.screen.eligible" {
					continue
				}
				surface, _ := event.Props["surface"].(string)
				bySurface[surface] += 1
				if event.Experiment != experiment.Id || event.Variant != arm {
					t.Errorf("%s: %s decision stamped %q/%q, want %q/%q", name, surface, event.Experiment, event.Variant, experiment.Id, arm)
				}
				if event.Props["shows"] != shows {
					t.Errorf("%s: %s decision shows %v, want %t", name, surface, event.Props["shows"], shows)
				}
			}
			if bySurface["intro_step"] != 1 || bySurface["final_screen"] != 1 || len(bySurface) != 2 {
				t.Errorf("%s: stored decisions by surface %v, want one intro_step and one final_screen", name, bySurface)
			}
		}
	})
}
