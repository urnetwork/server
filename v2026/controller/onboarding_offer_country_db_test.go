// SPDX-License-Identifier: MPL-2.0

package controller

// The in-app welcome offer's country rule (owner 2026-12-21, "Skip those four
// in-app"; growth guardrail G8: no paid offers aimed at Iran, Cuba, North
// Korea or Syria), through the app's one issue path, POST
// /onboarding/offer/issue, on every in-app surface: the onboarding's intro
// step and final screen, the account screen, and the out-of-data prompt. It
// reads the outcomes a network kept in place of its country, never an
// address, and answers a refusal exactly as an offer that is not enabled, so
// every app shows its regular plans. The decision of a refused network is no
// exposure of the in-app offer experiment, in any arm.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The country an allowed synthetic network signs up from in the offer tests.
const welcomeOfferAllowedTestCountry = "US"

// The surfaces an app issues the offer from.
var welcomeOfferInAppSurfaces = []string{
	model.OnboardingOfferSurfaceIntroStep,
	model.OnboardingOfferSurfaceFinalScreen,
	model.OnboardingOfferSurfaceAccount,
	model.OnboardingOfferSurfaceOutOfData,
	model.OnboardingOfferSurfaceExtension,
}

// Gives the network the sign-up row an app sign-up from `country` keeps: the
// mail policy's outcomes and the tier the country resolves to, never the
// country. "" keeps none, as a sign-up whose country was unknown.
func createWelcomeOfferSignupRow(ctx context.Context, networkId server.Id, country string) {
	outcomes, tier := model.MailOutcomesForCountry(country)
	if !model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{
		NetworkId: networkId,
		CreatedAt: server.NowUtc(),
		Platform:  "android",
		Outcomes:  outcomes,
		PriceTier: tier,
	}) {
		panic(fmt.Sprintf("the sign-up row of synthetic network %s was not created", networkId))
	}
}

// A synthetic network without a sign-up row, as one older than the
// onboarding program.
func newWelcomeOfferCountryNetwork(ctx context.Context) (networkId server.Id, userId server.Id) {
	networkId = server.NewId()
	userId = server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("offercountry%s", networkId), userId)
	return
}

// A synthetic network with the sign-up row of `country` ("" for unknown).
func newWelcomeOfferSignupNetwork(ctx context.Context, country string) (networkId server.Id, userId server.Id) {
	networkId, userId = newWelcomeOfferCountryNetwork(ctx)
	createWelcomeOfferSignupRow(ctx, networkId, country)
	return
}

// Issues from an app's session on the network, from `surface`.
func issueWelcomeOfferFrom(t testing.TB, ctx context.Context, networkId server.Id, userId server.Id, clientInfo string, surface string) *OnboardingOfferIssueResult {
	result, err := OnboardingOfferIssue(&OnboardingOfferIssueArgs{Surface: surface}, appleOfferReaderSession(t, ctx, networkId, userId, clientInfo, ""))
	if err != nil || result == nil {
		t.Fatalf("surface %s: the offer call failed: result %+v, err %v", surface, result, err)
	}
	return result
}

// The answer as an app reads it.
func welcomeOfferAnswerJson(t testing.TB, result *OnboardingOfferIssueResult) string {
	answer, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return string(answer)
}

// The answer an app gets when no offer applies: the offer not enabled, for a
// network the country rule allows. The config is put back as it was.
func welcomeOfferNotEnabledAnswer(t testing.TB, ctx context.Context) string {
	config := model.Onboarding()
	percentOff := config.Offer.PercentOff
	config.Offer.PercentOff = 0
	defer func() { config.Offer.PercentOff = percentOff }()
	networkId, userId := newWelcomeOfferSignupNetwork(ctx, welcomeOfferAllowedTestCountry)
	result := issueWelcomeOfferFrom(t, ctx, networkId, userId, appleOfferReaderPlay, model.OnboardingOfferSurfaceIntroStep)
	if result.Error == nil || result.Offer != nil {
		t.Fatalf("with the offer not enabled the call answered %+v", result)
	}
	return welcomeOfferAnswerJson(t, result)
}

// A network that signed up from Iran, Cuba, North Korea or Syria is refused
// the offer on every in-app surface, with the answer of an offer that is not
// enabled; no offer is issued, and no App Store one-time code is drawn for an
// App Store reader.
func TestWelcomeOfferIssueRefusesTheNoOfferCountriesOnEveryInAppSurface(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		setAppleOfferReaderTestConfig(t)
		loadAppleOfferReaderTestCodes(t, ctx, "SYNTHETIC-COUNTRY", 1)
		notEnabled := welcomeOfferNotEnabledAnswer(t, ctx)

		for _, country := range []string{"IR", "CU", "KP", "SY"} {
			for _, reader := range []struct {
				name       string
				clientInfo string
			}{
				{name: "the Play app", clientInfo: appleOfferReaderPlay},
				{name: "the iOS app", clientInfo: appleOfferReaderIos},
				{name: "ur.io", clientInfo: appleOfferReaderWeb},
			} {
				networkId, userId := newWelcomeOfferSignupNetwork(ctx, country)
				for _, surface := range welcomeOfferInAppSurfaces {
					result := issueWelcomeOfferFrom(t, ctx, networkId, userId, reader.clientInfo, surface)
					if answer := welcomeOfferAnswerJson(t, result); answer != notEnabled {
						t.Errorf("%s, %s, surface %s: answered %s, want %s", country, reader.name, surface, answer, notEnabled)
					}
				}
				if offer := model.GetOnboardingOffer(ctx, networkId); offer != nil {
					t.Errorf("%s, %s: an offer was issued: %+v", country, reader.name, offer)
				}
			}
		}
		if left := appleOfferReaderPoolLeft(ctx); left != 1 {
			t.Errorf("refused App Store readers drew %d of the pool's 1 code", 1-left)
		}
	})
}

// Every other country gets the offer on every in-app surface, the countries
// with no marketing mail (China, Russia) and the consent-evidence countries
// included: the rule is the offer rule alone.
func TestWelcomeOfferIssueAllowsEveryOtherCountryOnEveryInAppSurface(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		setAppleOfferReaderTestConfig(t)

		for _, country := range []string{"US", "DE", "GB", "BR", "IN", "CN", "RU"} {
			for _, surface := range welcomeOfferInAppSurfaces {
				networkId, userId := newWelcomeOfferSignupNetwork(ctx, country)
				result := issueWelcomeOfferFrom(t, ctx, networkId, userId, appleOfferReaderPlay, surface)
				if result.Error != nil || result.Offer == nil || !result.Created {
					t.Errorf("%s, surface %s: answered %s, want a new offer", country, surface, welcomeOfferAnswerJson(t, result))
					continue
				}
				if result.Offer.State != model.OnboardingOfferStateActive || result.Offer.PercentOff != 25 {
					t.Errorf("%s, surface %s: the offer is not the welcome offer: %+v", country, surface, result.Offer)
				}
				if offer := model.GetOnboardingOffer(ctx, networkId); offer == nil || offer.Surface != surface || offer.IssuedBy != model.OnboardingOfferIssuedByInApp {
					t.Errorf("%s, surface %s: stored offer %+v, want one issued in-app from the surface", country, surface, offer)
				}
			}
		}
	})
}

// An unknown country is the rule's strictest case: a network whose sign-up
// country was unknown, or that has no sign-up row and no purchase that kept a
// country, is refused on every in-app surface with the answer of an offer
// that is not enabled. A network without a sign-up row is read from what its
// purchases kept, as the re-engagement program reads it: its Stripe card's
// billing country, allowed or refused.
func TestWelcomeOfferIssueRefusesAnUnknownCountry(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		setAppleOfferReaderTestConfig(t)
		notEnabled := welcomeOfferNotEnabledAnswer(t, ctx)

		withStripeCard := func(country string) (server.Id, server.Id) {
			networkId, userId := newWelcomeOfferCountryNetwork(ctx)
			customerId := fmt.Sprintf("cus_synthetic_%s", networkId)
			if err := model.CreateStripeCustomerForNetwork(ctx, networkId, customerId); err != nil {
				t.Fatal(err)
			}
			if !model.SetStripeCustomerBillingCountry(ctx, customerId, country) {
				t.Fatalf("the synthetic card's country %s was not kept", country)
			}
			return networkId, userId
		}

		for _, c := range []struct {
			name    string
			network func() (server.Id, server.Id)
			allowed bool
		}{
			{name: "a sign-up whose country was unknown", network: func() (server.Id, server.Id) { return newWelcomeOfferSignupNetwork(ctx, "") }},
			{name: "a network without a sign-up row or a purchase", network: func() (server.Id, server.Id) { return newWelcomeOfferCountryNetwork(ctx) }},
			{name: "a network without a sign-up row, its card from Syria", network: func() (server.Id, server.Id) { return withStripeCard("SY") }},
			{name: "a network without a sign-up row, its card from Germany", network: func() (server.Id, server.Id) { return withStripeCard("DE") }, allowed: true},
		} {
			for _, surface := range welcomeOfferInAppSurfaces {
				networkId, userId := c.network()
				result := issueWelcomeOfferFrom(t, ctx, networkId, userId, appleOfferReaderPlay, surface)
				if c.allowed {
					if result.Offer == nil || !result.Created {
						t.Errorf("%s, surface %s: answered %s, want a new offer", c.name, surface, welcomeOfferAnswerJson(t, result))
					}
					continue
				}
				if answer := welcomeOfferAnswerJson(t, result); answer != notEnabled {
					t.Errorf("%s, surface %s: answered %s, want %s", c.name, surface, answer, notEnabled)
				}
				if offer := model.GetOnboardingOffer(ctx, networkId); offer != nil {
					t.Errorf("%s, surface %s: an offer was issued: %+v", c.name, surface, offer)
				}
			}
		}
	})
}

// The out-of-data prompt (owner 2026-12-15) issues the offer to a free
// account out of today's data only where the country rule allows it; the
// refused account gets the answer the apps turn into the regular trial.
func TestWelcomeOfferIssueOutOfDataFollowsTheCountryRule(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		setAppleOfferReaderTestConfig(t)
		notEnabled := welcomeOfferNotEnabledAnswer(t, ctx)

		refusedId, refusedUserId := newWelcomeOfferSignupNetwork(ctx, "IR")
		refused := issueWelcomeOfferFrom(t, ctx, refusedId, refusedUserId, appleOfferReaderAndroid, model.OnboardingOfferSurfaceOutOfData)
		if answer := welcomeOfferAnswerJson(t, refused); answer != notEnabled {
			t.Errorf("out of data, Iran: answered %s, want %s", answer, notEnabled)
		}
		// asked again, as the prompt is each time the account runs out
		again := issueWelcomeOfferFrom(t, ctx, refusedId, refusedUserId, appleOfferReaderAndroid, model.OnboardingOfferSurfaceOutOfData)
		if answer := welcomeOfferAnswerJson(t, again); answer != notEnabled {
			t.Errorf("out of data again, Iran: answered %s, want %s", answer, notEnabled)
		}
		if offer := model.GetOnboardingOffer(ctx, refusedId); offer != nil {
			t.Errorf("out of data, Iran: an offer was issued: %+v", offer)
		}

		allowedId, allowedUserId := newWelcomeOfferSignupNetwork(ctx, welcomeOfferAllowedTestCountry)
		allowed := issueWelcomeOfferFrom(t, ctx, allowedId, allowedUserId, appleOfferReaderAndroid, model.OnboardingOfferSurfaceOutOfData)
		if allowed.Offer == nil || !allowed.Created {
			t.Fatalf("out of data, allowed: answered %s, want a new offer", welcomeOfferAnswerJson(t, allowed))
		}
		if offer := model.GetOnboardingOffer(ctx, allowedId); offer == nil || offer.Surface != model.OnboardingOfferSurfaceOutOfData {
			t.Errorf("out of data, allowed: stored offer %+v, want one from out_of_data", offer)
		}
	})
}

// An offer a refused network already holds (issued before the rule, or by
// email before the mail policy) is answered as before, and runs out within
// its validity: the rule keeps a new offer from being issued and takes back
// none.
func TestWelcomeOfferIssueAnswersTheOfferARefusedNetworkHolds(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		setAppleOfferReaderTestConfig(t)

		networkId, userId := newWelcomeOfferSignupNetwork(ctx, "CU")
		owner := appleOfferReaderSession(t, ctx, networkId, userId, "", "")
		if _, created, err := IssueOnboardingOfferByEmail(owner, networkId, "standard"); err != nil || !created {
			t.Fatalf("could not issue the synthetic email offer: created %t, err %v", created, err)
		}
		held := model.GetOnboardingOffer(ctx, networkId)
		for _, surface := range welcomeOfferInAppSurfaces {
			result := issueWelcomeOfferFrom(t, ctx, networkId, userId, appleOfferReaderPlay, surface)
			if result.Error != nil || result.Offer == nil || result.Created {
				t.Fatalf("surface %s: answered %s, want the offer it holds", surface, welcomeOfferAnswerJson(t, result))
			}
			if !result.Offer.IssuedAt.Equal(held.IssuedAt) || result.Offer.State != model.OnboardingOfferStateActive || result.Offer.PercentOff != 25 {
				t.Errorf("surface %s: answered offer %+v, want the email offer issued at %s", surface, result.Offer, held.IssuedAt)
			}
		}
		if offer := model.GetOnboardingOffer(ctx, networkId); offer == nil || offer.IssuedBy != model.OnboardingOfferIssuedByEmail {
			t.Errorf("the held offer changed: %+v", offer)
		}
	})
}

// The in-app offer experiment's exposure leaves a refused network out of
// every arm alike: its welcome offer decision (offer.screen.eligible) is
// accepted, so the app does not resend it, and not stored, so the
// "<experiment>@exposed" rows never count it, whichever arm it is in. The
// rest of its batch is stored as before, and an allowed network's decision is
// stored in every arm.
func TestClientEventsExcludeTheWelcomeOfferDecisionOfARefusedNetworkInEveryArm(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		experiment := &model.OnboardingExperiment{
			Id:         "offer_country_test",
			Surface:    model.ExperimentSurfaceOfferInApp,
			Status:     model.ExperimentStatusRunning,
			Allocation: map[string]float64{"control": 50, "holdout": 50},
			Variants:   map[string]map[string]any{"control": {"copy": "offer_copy_v1"}, "holdout": {"copy": "none"}},
		}
		defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{experiment}})()

		excludedBefore := clientEventsIntakeCount(t, "android", model.EventOfferScreenEligible, clientEventOutcomeExcluded, clientEventReasonOfferCountry)
		excluded := 0
		for _, arm := range []string{"control", model.ExperimentVariantHoldout} {
			for _, c := range []struct {
				name    string
				country string
				row     bool
				exposed bool
			}{
				{name: "Iran", country: "IR", row: true},
				{name: "North Korea", country: "KP", row: true},
				{name: "an unknown sign-up country", country: "", row: true},
				{name: "no sign-up row", row: false},
				{name: "the United States", country: "US", row: true, exposed: true},
			} {
				var networkId server.Id
				for {
					networkId = server.NewId()
					if experiment.Assign(networkId) == arm {
						break
					}
				}
				userId := server.NewId()
				model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("offercountryexposure%s", networkId), userId)
				if c.row {
					createWelcomeOfferSignupRow(ctx, networkId, c.country)
				}
				clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
				shows := arm != model.ExperimentVariantHoldout
				decision := &ClientEvent{
					Name:     model.EventOfferScreenEligible,
					Platform: "android",
					Props:    map[string]any{"surface": model.OnboardingOfferSurfaceIntroStep, "shows": shows, "experiment": experiment.Id, "variant": arm},
				}
				first := &ClientEvent{Name: model.EventConnectFirst, Platform: "android"}
				result, err := ClientEventsSend(&ClientEventsSendArgs{Events: []*ClientEvent{decision, first}}, clientSession)
				if err != nil {
					t.Fatal(err)
				}
				if result.Accepted != 2 || len(result.Rejected) != 0 {
					t.Fatalf("%s, %s: accepted %d of 2, rejected %d", c.name, arm, result.Accepted, len(result.Rejected))
				}
				if !c.exposed {
					excluded += 1
				}

				decisions, firsts := 0, 0
				for _, event := range model.ListOnboardingEvents(ctx, networkId, 100) {
					switch event.Name {
					case model.EventOfferScreenEligible:
						decisions += 1
						if event.Experiment != experiment.Id || event.Variant != arm {
							t.Errorf("%s, %s: decision stamped %q/%q, want %q/%q", c.name, arm, event.Experiment, event.Variant, experiment.Id, arm)
						}
					case model.EventConnectFirst:
						firsts += 1
					}
				}
				wantDecisions := 0
				if c.exposed {
					wantDecisions = 1
				}
				if decisions != wantDecisions || firsts != 1 {
					t.Errorf("%s, %s: stored %d decisions and %d connect.first, want %d and 1", c.name, arm, decisions, firsts, wantDecisions)
				}
			}
		}
		excludedAfter := clientEventsIntakeCount(t, "android", model.EventOfferScreenEligible, clientEventOutcomeExcluded, clientEventReasonOfferCountry)
		if int(excludedAfter-excludedBefore) != excluded {
			t.Errorf("counted %v decisions excluded for the offer's country, want %d", excludedAfter-excludedBefore, excluded)
		}
	})
}
