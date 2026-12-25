// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"slices"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
)

// The results rollup's funnel definition and triggered exposure rows
// (buildOnboardingResultsRows).
//
// The funnel (ResultsExperimentAll) counts the networks that signed up in an
// app or on the web: the campaign row's platform is one of
// model.EventPlatforms. A row with no platform entered through a device that
// named none, which on Main is almost always a hosted-proxy API account whose
// first and only device is its hosted proxy (79% of the rows of 2026-10-31 to
// 11-29). Its proxy writes connect.day every day, so pooled into the funnel
// those networks made connect_7d and retention_d7 read proxy uptime. They are
// written under ResultsExperimentApi instead, with the same dimensions and
// metrics, so ResultsExperimentAll + ResultsExperimentApi is the funnel as it
// was. Unverified email sign-ups are in neither: they write no campaign row
// until they verify (enrollNetworkCreateOnboardingPostPrimary).
//
// A registry experiment's own rows are not changed by the funnel definition:
// they count every network the experiment covers, as their pre-registered
// reads assume. An in-app offer experiment also gets triggered rows,
// "<experiment>@exposed": the networks whose app recorded the onboarding's
// welcome offer decision (model.EventOfferScreenEligible), in every arm, the
// holdout where it would have seen the offer. A network that never reached
// the decision (an App Store build that cannot show the screen, a build from
// before the event, an API account) is in the experiment's rows and not in
// these, and so is a network the offer's country rule refuses in every arm
// (welcomeOfferCountryAllowed): its decision is accepted and not stored.
//
// A network whose browser extension reached its Pro step was offered the welcome
// offer there, whatever its arm (model.EventOfferExtensionExposed), so an in-app
// offer experiment counts it in no arm, in either kind of row
// (resultsOutsideInAppOffer).

// The pseudo-experiment of the networks that entered with no app or web
// platform, beside ResultsExperimentAll. Its only variant is `all`.
const ResultsExperimentApi = "_api"

// The label of an experiment's triggered rows, "<experiment>@exposed"
// (onboarding.CohortExperimentId).
const ResultsCohortExposed = "exposed"

// The experiment surfaces with triggered rows, and the event that exposes a
// network to each: the in-app offer surfaces the onboarding's decision
// governs. The apps record the decision for the intro step, where the arms
// first differ, so an experiment on the final screen alone has none yet.
var resultsTriggeredExposureEvents = map[string]string{
	model.ExperimentSurfaceOfferInApp:     model.EventOfferScreenEligible,
	model.ExperimentSurfaceOfferIntroStep: model.EventOfferScreenEligible,
}

// The surfaces whose experiments decide who gets the welcome offer in an app.
var resultsInAppOfferSurfaces = []string{
	model.ExperimentSurfaceOfferInApp,
	model.ExperimentSurfaceOfferIntroStep,
	model.ExperimentSurfaceOfferFinalScreen,
}

// Whether the experiment on the surface leaves the network out, since the
// browser extension offered it what the experiment withholds from one arm.
func resultsOutsideInAppOffer(surface string, facts *onboarding.NetworkFacts) bool {
	if !slices.Contains(resultsInAppOfferSurfaces, surface) {
		return false
	}
	_, extension := facts.FirstEventAt[model.EventOfferExtensionExposed]
	return extension
}

// The funnel pseudo-experiment a campaign row counts in:
// ResultsExperimentAll for an app or web sign-up, else ResultsExperimentApi.
func resultsFunnelExperiment(row *model.NetworkOnboarding) string {
	if slices.Contains(model.EventPlatforms, row.Platform) {
		return ResultsExperimentAll
	}
	return ResultsExperimentApi
}
