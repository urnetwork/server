// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
)

// An in-app offer experiment running over the test cohorts.
func resultsFunnelTestExperiment() *model.OnboardingExperiment {
	return &model.OnboardingExperiment{
		Id:         "offer_screen_test",
		Surface:    model.ExperimentSurfaceOfferInApp,
		Status:     model.ExperimentStatusRunning,
		Start:      "2026-11-01",
		Allocation: map[string]float64{"control": 50, "holdout": 50},
		Variants:   map[string]map[string]any{"control": {"copy": "offer_copy_v1"}, "holdout": {"copy": "none"}},
	}
}

// A new network id the experiment assigns to variant.
func resultsFunnelTestNetworkIn(experiment *model.OnboardingExperiment, variant string) server.Id {
	for {
		networkId := server.NewId()
		if experiment.Assign(networkId) == variant {
			return networkId
		}
	}
}

// The rows' exposures and connect_7d summed by experiment id, and the
// platforms each experiment id's rows carry.
func resultsFunnelTestSums(rows []*model.OnboardingResultsRow) (exposures map[string]int, connect7d map[string]int, platforms map[string]map[string]bool) {
	exposures = map[string]int{}
	connect7d = map[string]int{}
	platforms = map[string]map[string]bool{}
	for _, r := range rows {
		exposures[r.Experiment] += r.Exposures
		connect7d[r.Experiment] += r.Connect7d
		if platforms[r.Experiment] == nil {
			platforms[r.Experiment] = map[string]bool{}
		}
		platforms[r.Experiment][r.Platform] = true
	}
	return
}

// The funnel rows (_all) count the app and web sign-ups only. A network that
// entered with no platform, which on Main is almost always a hosted-proxy API
// account whose only device is the hosted proxy, connects through that proxy
// every day, and made the pooled connect_7d and D7 read the proxies' uptime.
// Those networks are written under _api instead, readable as before, so
// _all + _api is the old _all row for row. A registry experiment's own rows
// are not changed: they count every enrolled network the experiment covers,
// as their pre-registered reads assume.
func TestBuildOnboardingResultsRowsKeepsApiNetworksOutOfTheFunnel(t *testing.T) {
	experiment := resultsFunnelTestExperiment()
	config := &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{experiment}}
	cohortAt := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	now := cohortAt.Add(9 * 24 * time.Hour)

	cohort := []*model.NetworkOnboarding{}
	facts := map[server.Id]*onboarding.NetworkFacts{}
	add := func(platform string, connectedAfter time.Duration) {
		row := &model.NetworkOnboarding{NetworkId: server.NewId(), CreatedAt: cohortAt, Platform: platform, Locale: "en-US", PriceTier: model.Pro().PriceTierForCountry("US").Name, Path: "b"}
		cohort = append(cohort, row)
		f := &onboarding.NetworkFacts{CohortAt: cohortAt, FirstEventAt: map[string]time.Time{}}
		if 0 <= connectedAfter {
			f.ConnectionDays = append(f.ConnectionDays, onboarding.CohortDay(cohortAt.Add(connectedAfter)))
		}
		facts[row.NetworkId] = f
	}
	const never = time.Duration(-1)
	// the app and web sign-ups: one connects on day 2
	add("android", 2*24*time.Hour)
	add("web", never)
	add("ios", never)
	// the hosted proxies of three API accounts, all connected the first day
	add("", 0)
	add("", 0)
	add("", 0)

	rows := buildOnboardingResultsRows(config, cohort, facts, now)
	exposures, connect7d, platforms := resultsFunnelTestSums(rows)

	connect.AssertEqual(t, 3, exposures[ResultsExperimentAll])
	connect.AssertEqual(t, 1, connect7d[ResultsExperimentAll])
	connect.AssertEqual(t, false, platforms[ResultsExperimentAll][resultsUnknown])
	connect.AssertEqual(t, 3, exposures["_api"])
	connect.AssertEqual(t, 3, connect7d["_api"])
	connect.AssertEqual(t, map[string]bool{resultsUnknown: true}, platforms["_api"])
	// the cohort rows split the same way
	connect.AssertEqual(t, 3, exposures[onboarding.CohortExperimentId(ResultsExperimentAll, onboarding.CohortUnknown)])
	connect.AssertEqual(t, 3, exposures[onboarding.CohortExperimentId("_api", onboarding.CohortUnknown)])

	// the experiment's own rows are as they were: every network it covers
	connect.AssertEqual(t, 6, exposures[experiment.Id])
	connect.AssertEqual(t, 4, connect7d[experiment.Id])
	connect.AssertEqual(t, true, platforms[experiment.Id][resultsUnknown])
}

// The in-app offer experiment's triggered rows: "<experiment>@exposed" counts
// the networks that reached the onboarding's welcome offer decision, whichever
// arm they are in (the holdout records the decision too, where it would have
// seen the offer), under the same dimensions and outcomes as the experiment's
// own rows. A network that never reached it (an App Store build that cannot
// show the screen, a hosted-proxy API account) is in the experiment's rows
// and not in these. The experiment's own rows and the guardrail check, which
// reads the registry id, are unchanged.
func TestBuildOnboardingResultsRowsCountsTheTriggeredExposure(t *testing.T) {
	experiment := resultsFunnelTestExperiment()
	emailExperiment := &model.OnboardingExperiment{
		Id:         "email_sequence_test",
		Surface:    model.ExperimentSurfaceEmailSequence,
		Status:     model.ExperimentStatusRunning,
		Start:      "2026-11-01",
		Allocation: map[string]float64{"control": 100},
		Variants:   map[string]map[string]any{"control": {"template": "default"}},
	}
	laterExperiment := resultsFunnelTestExperiment()
	laterExperiment.Id = "offer_screen_later_test"
	laterExperiment.Surface = model.ExperimentSurfaceOfferIntroStep
	laterExperiment.Start = "2026-12-01"
	config := &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{experiment, emailExperiment, laterExperiment}}
	cohortAt := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	now := cohortAt.Add(9 * 24 * time.Hour)

	cohort := []*model.NetworkOnboarding{}
	facts := map[server.Id]*onboarding.NetworkFacts{}
	add := func(variant string, platform string, decided bool, purchaseStarted bool) {
		row := &model.NetworkOnboarding{NetworkId: resultsFunnelTestNetworkIn(experiment, variant), CreatedAt: cohortAt, Email: true, Platform: platform, Locale: "en-US", PriceTier: model.Pro().PriceTierForCountry("US").Name, Path: "b"}
		cohort = append(cohort, row)
		f := &onboarding.NetworkFacts{CohortAt: cohortAt, FirstEventAt: map[string]time.Time{}}
		if decided {
			f.FirstEventAt["offer.screen.eligible"] = cohortAt.Add(time.Minute)
		}
		if purchaseStarted {
			f.FirstEventAt[onboarding.EventPurchaseStarted] = cohortAt.Add(time.Hour)
		}
		facts[row.NetworkId] = f
	}
	for _, variant := range []string{"control", "holdout"} {
		// reached the decision and started a purchase; reached it and did
		// not; an App Store build that never reached it
		add(variant, "android", true, true)
		add(variant, "web", true, false)
		add(variant, "ios", false, false)
	}

	rows := buildOnboardingResultsRows(config, cohort, facts, now)
	byVariant := map[string]*model.OnboardingResultsRow{}
	for _, r := range rows {
		key := r.Experiment + "/" + r.Variant
		if sum, ok := byVariant[key]; ok {
			sum.Exposures += r.Exposures
			sum.PurchaseStarted7d += r.PurchaseStarted7d
		} else {
			copied := *r
			byVariant[key] = &copied
		}
	}
	exposedId := experiment.Id + "@exposed"
	for _, variant := range []string{"control", "holdout"} {
		exposed := byVariant[exposedId+"/"+variant]
		if exposed == nil {
			t.Fatalf("no %s rows for %s", exposedId, variant)
		}
		connect.AssertEqual(t, 2, exposed.Exposures)
		connect.AssertEqual(t, 1, exposed.PurchaseStarted7d)
		connect.AssertEqual(t, experiment.Surface, exposed.Surface)
		// the intent-to-treat rows still count every covered network
		connect.AssertEqual(t, 3, byVariant[experiment.Id+"/"+variant].Exposures)
	}
	for _, r := range rows {
		if r.Experiment == exposedId && r.Platform == "ios" {
			t.Errorf("an App Store network that never reached the decision counts as exposed: %+v", r)
		}
		// an email experiment is not exposed by the in-app decision, nor is
		// an experiment that did not cover the cohort
		if strings.HasPrefix(r.Experiment, emailExperiment.Id+"@exposed") || strings.HasPrefix(r.Experiment, laterExperiment.Id) {
			t.Errorf("unexpected row %s/%s", r.Experiment, r.Variant)
		}
	}
}
