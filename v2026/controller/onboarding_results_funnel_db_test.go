// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/session"
)

// One experiment id's rows for the cohort days [from, to], read as the
// admin results endpoint reads them, with no volume floor, summed by variant
// and platform.
func resultsFunnelTestRows(ctx context.Context, experiment string, from time.Time, to time.Time) map[string]*model.OnboardingResultsRow {
	sums := map[string]*model.OnboardingResultsRow{}
	rows, _ := model.ListOnboardingResults(ctx, model.OnboardingResultsFilter{Experiment: experiment, From: from, To: to, Limit: 1000})
	for _, r := range rows {
		key := r.Variant + "/" + r.Platform
		sum, ok := sums[key]
		if !ok {
			sum = &model.OnboardingResultsRow{Experiment: r.Experiment, Variant: r.Variant, Platform: r.Platform}
			sums[key] = sum
		}
		sum.Exposures += r.Exposures
		sum.Connect7d += r.Connect7d
		sum.PurchaseStarted7d += r.PurchaseStarted7d
	}
	return sums
}

// The exposures over every variant and platform.
func resultsFunnelTestTotal(sums map[string]*model.OnboardingResultsRow) int {
	total := 0
	for _, sum := range sums {
		total += sum.Exposures
	}
	return total
}

// The nightly rollup end to end, from the stored campaign rows and events to
// the rows GET /admin/onboarding/results serves: _all is the app and web
// sign-ups, _api the networks that entered with no platform (here a hosted
// proxy that connects every day), the in-app offer experiment's own rows count
// both kinds as before, and its "@exposed" rows count the networks whose app
// recorded the welcome offer decision, in both arms.
func TestOnboardingResultsRollupWritesTheCleanFunnelAndTheTriggeredExposure(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		experiment := resultsFunnelTestExperiment()
		experiment.Start = "2026-10-01"
		defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{experiment}})()

		cohortAt := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)
		day := onboarding.CohortDay(cohortAt)
		events := []*model.OnboardingEvent{}
		enroll := func(variant string, platform string) server.Id {
			row := &model.NetworkOnboarding{
				NetworkId: resultsFunnelTestNetworkIn(experiment, variant),
				CreatedAt: cohortAt,
				Platform:  platform,
				Locale:    "en-US",
				PriceTier: model.Pro().PriceTierForCountry("US").Name,
				Path:      "b",
			}
			if !model.CreateNetworkOnboarding(ctx, row) {
				t.Fatalf("enroll %s %s", variant, platform)
			}
			return row.NetworkId
		}
		connectDay := func(networkId server.Id, after time.Duration) {
			at := cohortAt.Add(after)
			events = append(events, &model.OnboardingEvent{NetworkId: networkId, Name: model.EventConnectDay, At: at, ReceivedAt: at, Props: map[string]any{}})
		}
		decided := func(networkId server.Id, platform string, shows bool) {
			at := cohortAt.Add(time.Minute)
			events = append(events, &model.OnboardingEvent{NetworkId: networkId, Name: "offer.screen.eligible", At: at, ReceivedAt: at, Platform: platform, Props: map[string]any{
				"surface": "intro_step", "shows": shows,
			}})
		}
		purchaseStarted := func(networkId server.Id, platform string) {
			at := cohortAt.Add(time.Hour)
			events = append(events, &model.OnboardingEvent{NetworkId: networkId, Name: model.EventPurchaseStarted, At: at, ReceivedAt: at, Platform: platform, Props: map[string]any{
				"store": model.OnboardingStorePlay, "plan": model.PlanYearly, "trial": true,
			}})
		}

		for _, variant := range []string{"control", "holdout"} {
			// an Android sign-up that reached the decision and started a
			// purchase, and an App Store build that never could
			android := enroll(variant, "android")
			decided(android, "android", variant == "control")
			purchaseStarted(android, "android")
			connectDay(android, time.Hour)
			enroll(variant, "ios")
			// a hosted-proxy API account: no platform, its proxy connected
			// every day of the week
			api := enroll(variant, "")
			for d := 0; d < 7; d += 1 {
				connectDay(api, time.Duration(d)*24*time.Hour)
			}
		}
		if err := model.AddOnboardingEvents(ctx, events); err != nil {
			t.Fatal(err)
		}

		result, err := RunOnboardingResultsRollup(ctx, day, day)
		if err != nil {
			t.Fatal(err)
		}
		if result.CohortNetworks != 6 {
			t.Fatalf("rollup cohort %d networks, want 6", result.CohortNetworks)
		}

		funnel := resultsFunnelTestRows(ctx, ResultsExperimentAll, day, day)
		if total := resultsFunnelTestTotal(funnel); total != 4 {
			t.Errorf("_all counts %d networks, want the 4 app sign-ups", total)
		}
		if _, ok := funnel[ResultsVariantAll+"/"+resultsUnknown]; ok {
			t.Errorf("_all has a row without a platform: %+v", funnel[ResultsVariantAll+"/"+resultsUnknown])
		}
		if android := funnel[ResultsVariantAll+"/android"]; android == nil || android.Exposures != 2 || android.Connect7d != 2 {
			t.Errorf("_all android row %+v, want 2 networks, 2 connected", android)
		}
		apiRows := resultsFunnelTestRows(ctx, "_api", day, day)
		if api := apiRows[ResultsVariantAll+"/"+resultsUnknown]; api == nil || api.Exposures != 2 || api.Connect7d != 2 || len(apiRows) != 1 {
			t.Errorf("_api rows %v, want one row of the 2 API networks, both connected", apiRows)
		}

		own := resultsFunnelTestRows(ctx, experiment.Id, day, day)
		exposed := resultsFunnelTestRows(ctx, experiment.Id+"@exposed", day, day)
		for _, variant := range []string{"control", "holdout"} {
			// intent to treat: every enrolled network the experiment covers
			armTotal := 0
			for _, platform := range []string{"android", "ios", resultsUnknown} {
				if sum := own[variant+"/"+platform]; sum != nil {
					armTotal += sum.Exposures
				}
			}
			if armTotal != 3 {
				t.Errorf("%s %s rows count %d, want 3", experiment.Id, variant, armTotal)
			}
			// triggered: the network that recorded the decision, in each arm
			android := exposed[variant+"/android"]
			if android == nil || android.Exposures != 1 || android.PurchaseStarted7d != 1 {
				t.Errorf("%s@exposed %s android row %+v, want 1 network that started a purchase", experiment.Id, variant, android)
			}
		}
		if total := resultsFunnelTestTotal(exposed); total != 2 {
			t.Errorf("%s@exposed counts %d networks, want 2", experiment.Id, total)
		}
		// the guardrail check reads the registry id's rows only
		guardrailExposures := 0
		for _, r := range model.ListOnboardingResultsForGuardrails(ctx, experiment.Id, day, day) {
			guardrailExposures += r.Exposures
		}
		if guardrailExposures != 6 {
			t.Errorf("guardrail rows count %d exposures, want the experiment's 6", guardrailExposures)
		}
	})
}

// An email sign-up that has not verified its address is in no results row:
// the sign-up endpoint answers it with the code to verify and no token, so it
// writes no network_onboarding row and has no device to enter through; only
// its verification enrolls it (TestAccountEnrollmentCallsitesPersistAfterCallerCancellation).
// The rollup's cohort is those rows, so the unverified sign-up waves of
// 2026-11-28 on stay out of every funnel and experiment count. This pins the
// rule as it is; nothing changes it.
func TestUnverifiedSignUpsStayOutOfTheOnboardingResults(t *testing.T) {
	server.UseIpDbFileForTest(t, syntheticGeoLite2Database)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{})()
		messages := newOutboxTestSender()
		previousSender := GetAWSMessageSender()
		SetMessageSender(messages)
		defer SetMessageSender(previousSender)

		suffix := server.NewId().String()[:8]
		userAuth := fmt.Sprintf("synthetic-unverified-%s@signup.example", suffix)
		password := "bar123456789Foo!"
		pending, err := NetworkCreate(model.NetworkCreateArgs{
			UserAuth:    &userAuth,
			Password:    &password,
			NetworkName: "synthetic-unverified-" + suffix,
			Terms:       true,
		}, session.Testing_CreateClientSession(ctx, nil))
		if err != nil {
			t.Fatal(err)
		}
		if pending.VerificationRequired == nil || pending.Network == nil || pending.Network.ByJwt != nil {
			t.Fatalf("the email sign-up did not wait on its verification: %+v", pending)
		}
		pendingId := pending.Network.NetworkId
		if row := model.GetNetworkOnboarding(ctx, pendingId); row != nil {
			t.Fatalf("an unverified sign-up was enrolled: %+v", row)
		}

		// a verified sign-up the same day, through the same enrollment
		verifiedId := server.NewId()
		verifiedUserId := server.NewId()
		verifiedUserAuth := model.Testing_CreateNetwork(ctx, verifiedId, "synthetic-verified-"+suffix, verifiedUserId)
		enrollNetworkCreateOnboardingPostPrimary(&model.NetworkCreateResult{
			Network:  &model.NetworkCreateResultNetwork{NetworkId: verifiedId},
			UserAuth: &verifiedUserAuth,
		}, session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: verifiedId, UserId: verifiedUserId}))
		verified := model.GetNetworkOnboarding(ctx, verifiedId)
		if verified == nil {
			t.Fatal("the verified sign-up was not enrolled")
		}

		_, pendingCreatedAt, ok := model.NetworkEnrollmentFacts(ctx, pendingId)
		if !ok {
			t.Fatal("the unverified sign-up has no network")
		}
		from := onboarding.CohortDay(pendingCreatedAt)
		to := onboarding.CohortDay(verified.CreatedAt)
		if to.Before(from) {
			from, to = to, from
		}
		result, err := RunOnboardingResultsRollup(ctx, from, to)
		if err != nil {
			t.Fatal(err)
		}
		if result.CohortNetworks != 1 {
			t.Errorf("rollup cohort %d networks, want only the verified sign-up", result.CohortNetworks)
		}
		for _, row := range model.ListNetworkOnboardingCohort(ctx, from, to.Add(24*time.Hour)) {
			if row.NetworkId == pendingId {
				t.Errorf("the unverified sign-up is in the rollup cohort")
			}
		}
		total := 0
		for _, experiment := range []string{ResultsExperimentAll, "_api"} {
			total += resultsFunnelTestTotal(resultsFunnelTestRows(ctx, experiment, from, to))
		}
		if total != 1 {
			t.Errorf("the funnel rows count %d networks, want only the verified sign-up", total)
		}
	})
}
