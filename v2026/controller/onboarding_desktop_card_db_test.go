// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The desktop card form test (config main/onboarding.yml
// desktop_card_checkout_1) through POST /client/events: a Windows or Linux
// card purchase's start and its end are stored with the test and the
// network's arm, whichever arm it is in, so each start's outcome is read per
// arm from the events; another platform's card purchase and a coin's on the
// desktop carry no experiment.
func TestClientEventsStampDesktopCardPurchasesWithTheCardFormArm(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		experiment := &model.OnboardingExperiment{
			Id:         "desktop_card_checkout_test",
			Surface:    model.ExperimentSurfacePurchaseDesktopCard,
			Status:     model.ExperimentStatusRunning,
			Allocation: map[string]float64{"control": 50, "hosted_checkout": 50},
			Variants:   map[string]map[string]any{"control": {"card_form": "pay_sheet"}, "hosted_checkout": {"card_form": "hosted_checkout"}},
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
		for _, arm := range []string{"control", "hosted_checkout"} {
			name := "synthetic-desktop-card-" + arm
			networkId := networkIn(arm)
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, userId)
			clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})

			purchase := func(eventName string, platform string, store string, purchaseId string) *ClientEvent {
				props := map[string]any{"store": store, "plan": "yearly", "trial": store == model.OnboardingStoreStripe, "purchase_id": purchaseId}
				if eventName == "purchase.completed" && store == model.OnboardingStoreStripe {
					props["store_ref"] = "sub_" + purchaseId[2:]
				}
				return &ClientEvent{Name: eventName, Platform: platform, AppVersion: "2026.12.22", Props: props}
			}
			events := []*ClientEvent{
				// the card form test's: a Windows attempt and a Linux one
				purchase("purchase.started", "windows", model.OnboardingStoreStripe, "p_00000000000000a1"),
				purchase("purchase.completed", "windows", model.OnboardingStoreStripe, "p_00000000000000a1"),
				purchase("purchase.started", "linux", model.OnboardingStoreStripe, "p_00000000000000a2"),
				purchase("purchase.cancelled", "linux", model.OnboardingStoreStripe, "p_00000000000000a2"),
				// not the test's: another platform's card, a coin on the desktop
				purchase("purchase.started", "android", model.OnboardingStoreStripe, "p_00000000000000b1"),
				purchase("purchase.started", "windows", model.OnboardingStoreZcash, "p_00000000000000b2"),
			}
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

			stamped := map[string]int{}
			unstamped := map[string]int{}
			for _, event := range model.ListOnboardingEvents(ctx, networkId, 100) {
				purchaseId, _ := event.Props["purchase_id"].(string)
				if purchaseId == "" {
					continue
				}
				switch {
				case event.Experiment == experiment.Id && event.Variant == arm:
					stamped[purchaseId] += 1
				case event.Experiment == "" && event.Variant == "":
					unstamped[purchaseId] += 1
				default:
					t.Errorf("%s: %s %s stamped %q/%q", name, event.Name, purchaseId, event.Experiment, event.Variant)
				}
			}
			if stamped["p_00000000000000a1"] != 2 || stamped["p_00000000000000a2"] != 2 || len(stamped) != 2 {
				t.Errorf("%s: stamped by attempt %v, want the Windows and the Linux card attempts' start and end", name, stamped)
			}
			if unstamped["p_00000000000000b1"] != 1 || unstamped["p_00000000000000b2"] != 1 || len(unstamped) != 2 {
				t.Errorf("%s: unstamped by attempt %v, want the Android card start and the desktop coin start", name, unstamped)
			}
		}
	})
}
