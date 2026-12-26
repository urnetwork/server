// SPDX-License-Identifier: MPL-2.0

package model

// What follows an experiment that stops. A running registry entry stops at its
// day by itself, on every server at once, while its successor reaches them only
// with a config release. Between the two no test runs on the surface, and two
// surfaces have no good answer then: the campaign mail would go to everyone
// with no holdout, and the App Store build hides the welcome offer the other
// clients keep showing. On 2026-12-22 email_sequence_2 and offer_screen_2
// stopped with their successors registered only in a config not yet live.

import (
	"fmt"
	"strings"
	"time"
)

// OfferSuccessorLeadTime is how long before a welcome offer test's stop its
// successor must be in the registry: time to decide it and to release the
// config with it.
const OfferSuccessorLeadTime = 14 * 24 * time.Hour

// SequenceTestClosed reports whether a test of the onboarding mail sequence
// (surface email.sequence) has started by `now`: any entry but a draft or one
// starting later. With none active the sequence then has no arm to follow, and
// a network no test assigned is not mailed (controller
// onboardingLateAssignment). False with no such entry at all, where the plain
// sequence runs.
func (c *OnboardingConfig) SequenceTestClosed(now time.Time) bool {
	return sequenceTestClosed(c.Experiments, now)
}

func sequenceTestClosed(experiments []*OnboardingExperiment, now time.Time) bool {
	started := false
	for _, e := range experiments {
		if e.Surface != ExperimentSurfaceEmailSequence || e.Status == ExperimentStatusDraft {
			continue
		}
		if e.Active(now) {
			return false
		}
		if start, err := parseExperimentDay(e.Start); err == nil && (start == nil || !now.Before(*start)) {
			started = true
		}
	}
	return started
}

// ExperimentStopGaps lists, one line each, the running entries that stop with
// no running entry on their surface from that same day, and a mail sequence
// left with no running test. A mail test (email.sequence and the
// re-engagement streams) needs its successor as soon as it has a stop; a
// welcome offer test from OfferSuccessorLeadTime before its stop. Any other
// surface may end: with no test its own rule applies. A test that is over is
// followed by an entry at 100% of the arm that was decided.
func ExperimentStopGaps(experiments []*OnboardingExperiment, now time.Time) []string {
	gaps := []string{}
	sequenceGap := false
	for _, e := range experiments {
		if e.Status != ExperimentStatusRunning {
			continue
		}
		stop, err := parseExperimentDay(e.Stop)
		if err != nil || stop == nil {
			continue
		}
		switch {
		case e.Surface == ExperimentSurfaceEmailSequence, strings.HasPrefix(e.Surface, "reengagement."):
		case e.Surface == ExperimentSurfaceOfferInApp, e.Surface == ExperimentSurfaceOfferIntroStep, e.Surface == ExperimentSurfaceOfferFinalScreen:
			if now.Before(stop.Add(-OfferSuccessorLeadTime)) {
				continue
			}
		default:
			continue
		}
		if experimentRunsAt(experiments, ExperimentSurfaceFallbacks(e.Surface), *stop) {
			continue
		}
		if e.Surface == ExperimentSurfaceEmailSequence {
			sequenceGap = true
		}
		gaps = append(gaps, fmt.Sprintf("%s stops on %s and no running entry on %s starts that day",
			e.Id, stop.Format("2006-01-02"), e.Surface))
	}
	if !sequenceGap && sequenceTestClosed(experiments, now) {
		gaps = append(gaps, fmt.Sprintf("no entry on %s runs, so no onboarding email goes to a new network; register the decided arm as a running entry at 100%%",
			ExperimentSurfaceEmailSequence))
	}
	return gaps
}

// experimentRunsAt is whether an entry on one of `surfaces` is active at `at`.
func experimentRunsAt(experiments []*OnboardingExperiment, surfaces []string, at time.Time) bool {
	for _, e := range experiments {
		for _, surface := range surfaces {
			if e.Surface == surface && e.Active(at) {
				return true
			}
		}
	}
	return false
}
