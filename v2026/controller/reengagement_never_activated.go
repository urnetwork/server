// SPDX-License-Identifier: MPL-2.0

package controller

// The gates of the offer emails and of stream N (owner, 2026-11-30;
// onboarding/offer_gate.go, reengagement/never_activated.go): the
// never-connected offer test's exposure, stream N's hard-bounce stop, and the
// setup help's update button.

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/reengagement"
)

// ----- the never-connected offer test -----

// recordNeverConnectedExposure records a network's exposure to the
// never-connected offer test at its day 7 decision (offer.never_connected.exposed),
// once: a retried step records nothing more. Never fails the caller.
func recordNeverConnectedExposure(ctx context.Context, row *model.NetworkOnboarding, experiment string, variant string, flowStep string, now time.Time) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("[onboarding]never-connected exposure for network %s: %v\n", row.NetworkId, r)
		}
	}()
	if experiment == "" || variant == "" {
		return
	}
	if model.HasOnboardingEvent(ctx, row.NetworkId, model.EventOfferNeverConnectedExposed) {
		return
	}
	props, err := model.ValidateServerEvent(model.EventOfferNeverConnectedExposed, map[string]any{
		"experiment": experiment,
		"variant":    variant,
		"flow_step":  flowStep,
	})
	if err != nil {
		glog.Errorf("[onboarding]refusing %s: %s\n", model.EventOfferNeverConnectedExposed, err)
		return
	}
	if err := model.AddOnboardingEvent(ctx, &model.OnboardingEvent{
		NetworkId:  row.NetworkId,
		Name:       model.EventOfferNeverConnectedExposed,
		At:         now,
		ReceivedAt: server.NowUtc(),
		Platform:   row.Platform,
		Experiment: experiment,
		Variant:    variant,
		Props:      props,
	}); err != nil {
		glog.Warningf("[onboarding]never-connected exposure for network %s: %s\n", row.NetworkId, err)
	}
}

// ----- stream N's hard-bounce stop -----

// neverActivatedStopLatched reports whether stream N's stop is latched, from
// the overlay cache (refreshed within a minute in every process).
func neverActivatedStopLatched(now time.Time) bool {
	return model.PausedVariantsForExperiment(reengagement.StreamStopExperimentId(reengagement.StreamNeverActivated), now)[reengagement.StreamStopVariant]
}

// neverActivatedStreamStopped reports whether stream N is stopped: latched
// already, or tripped now by its N1 sends' hard bounces
// (reengagement.BounceStopTripped) over the trailing window, which starts at
// the last resume when that is later. A trip latches the stop when `latch`
// (a dry run only reports it).
func neverActivatedStreamStopped(ctx context.Context, now time.Time, latch bool) bool {
	id := reengagement.StreamStopExperimentId(reengagement.StreamNeverActivated)
	if neverActivatedStopLatched(now) {
		return true
	}
	var resumedAt *time.Time
	state := model.GetExperimentVariantState(ctx, id, reengagement.StreamStopVariant)
	if state != nil {
		if state.Status == model.ExperimentStatusPaused {
			// latched in another process since this one's cache refreshed
			return true
		}
		updatedAt := state.UpdatedAt
		resumedAt = &updatedAt
	}
	since := reengagement.BounceStopSince(now, resumedAt)
	sent, bounced := model.CountReengagementFlowStepSendsAndBounces(ctx, reengagement.StepN1, since)
	if !reengagement.BounceStopTripped(sent, bounced) {
		return false
	}
	reason := fmt.Sprintf("hard bounces %d of %d N1 sends (%.2f%%) since %s, at or over %.1f%%",
		bounced, sent, 100*float64(bounced)/float64(sent), since.UTC().Format(time.RFC3339), 100*reengagement.BounceStopRate)
	if latch {
		model.SetExperimentVariantState(ctx, &model.ExperimentVariantState{
			ExperimentId: id,
			Variant:      reengagement.StreamStopVariant,
			Status:       onboarding.GuardrailPausedState,
			Reason:       reason,
			UpdatedAt:    now,
		})
		glog.Warningf("[reengagement]stream never_activated stopped: %s; resume with bringyourctl onboarding experiments --resume --experiment=%s --variant=%s\n", reason, id, reengagement.StreamStopVariant)
	}
	return true
}

// ----- the scan's gates of stream N -----

// The never-activated scan's gates, as episodes_total results.
const (
	reengagementGateNoDevice   = "no_device"
	reengagementGateNoTemplate = "no_template"
	reengagementGateStopped    = "stopped"
)

// neverActivatedGates holds back the never-activated candidates the stream
// may not open now (owner, 2026-11-30): all of them while its hard-bounce
// stop is latched or tripped, or while the setup help has no template (the
// scan waits for the release to upload it, and its catch-up days take the
// waiting networks in once it has), and each one without a registered
// device. The scan asks them before it asks whether the network ever
// connected, so the counts take in networks that did.
type neverActivatedGates struct {
	stopped   bool
	setupHelp bool
	counts    map[string]int
}

func neverActivatedScanGates(ctx context.Context, cfg *model.ReengagementConfig, now time.Time, dryRun bool) *neverActivatedGates {
	return &neverActivatedGates{
		stopped:   neverActivatedStreamStopped(ctx, now, !dryRun),
		setupHelp: cfg.Brevo.HasTemplateVariant(reengagement.TemplateN1Nudge, reengagement.VariantSetupHelp),
		counts:    map[string]int{},
	}
}

// neverActivatedGate is the gate that holds a candidate back, or "": the
// stop, then the template, then the device.
func neverActivatedGate(stopped bool, setupHelp bool, hasDevice func() bool) string {
	switch {
	case stopped:
		return reengagementGateStopped
	case !setupHelp:
		return reengagementGateNoTemplate
	case !hasDevice():
		return reengagementGateNoDevice
	}
	return ""
}

// admit reports whether the candidate may open an episode, counting the gate
// that holds it back otherwise.
func (self *neverActivatedGates) admit(ctx context.Context, networkId server.Id) bool {
	gate := neverActivatedGate(self.stopped, self.setupHelp, func() bool {
		return model.NetworkHasRegisteredDevice(ctx, networkId)
	})
	if gate == "" {
		return true
	}
	self.counts[gate]++
	reengagementEpisodesTotal.WithLabelValues(reengagement.StreamNeverActivated, gate).Inc()
	return false
}

func (self *neverActivatedGates) log() {
	glog.Infof("[reengagement]scan never_activated gates: %d without a registered device, %d waiting for the setup help's template, %d held by the bounce stop (stopped %t)\n",
		self.counts[reengagementGateNoDevice], self.counts[reengagementGateNoTemplate], self.counts[reengagementGateStopped], self.stopped)
}

// ----- the setup help's update button -----

// setupHelpAppUpdateDue reports whether the setup help's button goes to the
// update for the network's app on `platform`: the newest version that app
// reported (the mail context's clients) is older than the release with the
// connection fixes on that platform (onboarding.AppUpdateDue).
func setupHelpAppUpdateDue(ctx context.Context, networkId server.Id, platform string) bool {
	released := reengagement.ConnectionFixesReleasedFor(model.Reengagement().ParsedHighlights(), platform)
	if released == nil {
		return false
	}
	return onboarding.AppUpdateDue(newestReportedAppVersion(model.GetNetworkMailContext(ctx, networkId), platform), released)
}

// onboardingSetupHelpPlatform is the platform the onboarding setup help's
// update button is judged on: the row's, else the newest client's
// (onboardingClientBuild).
func onboardingSetupHelpPlatform(ctx context.Context, row *model.NetworkOnboarding) string {
	platform, _, _ := onboardingClientBuild(row, model.GetNetworkNewestClientBuild(ctx, row.NetworkId), model.Onboarding().EffectiveWidgetSettings())
	return platform
}

// newestReportedAppVersion is the app version the network's newest report on
// `platform` carried, any distribution, or "".
func newestReportedAppVersion(mailContext *model.NetworkMailContext, platform string) string {
	if mailContext == nil || platform == "" {
		return ""
	}
	version := ""
	var newest time.Time
	for _, c := range mailContext.Clients {
		if c.Platform != platform || c.AppVersion == "" {
			continue
		}
		if version == "" || c.Time.After(newest) {
			version, newest = c.AppVersion, c.Time
		}
	}
	return version
}
