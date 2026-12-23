// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/reengagement"
)

// Stream N's scan gates (owner, 2026-11-30): the latched bounce stop holds
// every candidate, then the missing setup help template, then a candidate
// without a registered device; the device is read only when it decides.
func TestNeverActivatedScanGateOrder(t *testing.T) {
	for _, c := range []struct {
		stopped, setupHelp, device bool
		want                       string
		reads                      int
	}{
		{true, true, true, reengagementGateStopped, 0},
		{true, false, false, reengagementGateStopped, 0},
		{false, false, true, reengagementGateNoTemplate, 0},
		{false, true, false, reengagementGateNoDevice, 1},
		{false, true, true, "", 1},
	} {
		reads := 0
		got := neverActivatedGate(c.stopped, c.setupHelp, func() bool {
			reads++
			return c.device
		})
		if got != c.want || reads != c.reads {
			t.Errorf("stopped %t, template %t, device %t: gate %q after %d device reads, want %q after %d",
				c.stopped, c.setupHelp, c.device, got, reads, c.want, c.reads)
		}
	}
}

// The setup help's update button reads the newest version the network's app
// reported on the platform, whatever its distribution.
func TestNewestReportedAppVersion(t *testing.T) {
	at := func(day int) time.Time { return time.Date(2026, 11, day, 12, 0, 0, 0, time.UTC) }
	mailContext := &model.NetworkMailContext{Clients: []model.NetworkMailClient{
		{Platform: "android", Distribution: "play", AppVersion: "2026.10.15-1073121200", Time: at(20)},
		{Platform: "android", Distribution: "github", AppVersion: "2026.11.28-1086000000", Time: at(28)},
		{Platform: "android", Distribution: "", AppVersion: "", Time: at(29)},
		{Platform: "windows", AppVersion: "2026.11.19", Time: at(29)},
	}}
	if v := newestReportedAppVersion(mailContext, "android"); v != "2026.11.28-1086000000" {
		t.Errorf("android: %q", v)
	}
	if v := newestReportedAppVersion(mailContext, "ios"); v != "" {
		t.Errorf("ios: %q", v)
	}
	if v := newestReportedAppVersion(mailContext, ""); v != "" {
		t.Errorf("no platform: %q", v)
	}
	if v := newestReportedAppVersion(nil, "android"); v != "" {
		t.Errorf("no context: %q", v)
	}
	released := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	if onboarding.AppUpdateDue(newestReportedAppVersion(mailContext, "android"), &released) {
		t.Error("the newest android build has the fixes")
	}
	mailContext.Clients = mailContext.Clients[:1]
	if !onboarding.AppUpdateDue(newestReportedAppVersion(mailContext, "android"), &released) {
		t.Error("Google Play's 2026.10.15 lacks the fixes")
	}
}

// The overlay commands take a stream's stop (bringyourctl onboarding
// experiments --resume --experiment=stream:never_activated --variant=all)
// besides the registry's variants.
func TestOverlayTargetTakesStreamStops(t *testing.T) {
	defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{
		Experiments: []*model.OnboardingExperiment{{
			Id: "offer_never_connected_1", Surface: model.ExperimentSurfaceOfferNeverConnected, Status: model.ExperimentStatusRunning,
			Allocation: map[string]float64{"control": 50, "setup_help": 50},
			Variants:   map[string]map[string]any{"control": {}, "setup_help": {}},
		}},
	})()
	stop := reengagement.StreamStopExperimentId(reengagement.StreamNeverActivated)
	if err := findOverlayTarget(stop, reengagement.StreamStopVariant); err != nil {
		t.Errorf("the stream stop: %s", err)
	}
	if err := findOverlayTarget(stop, "control"); err == nil || !strings.Contains(err.Error(), "all") {
		t.Errorf("a stream stop with another variant: %v", err)
	}
	if err := findOverlayTarget("offer_never_connected_1", "setup_help"); err != nil {
		t.Errorf("a registry variant: %s", err)
	}
	if err := findOverlayTarget("offer_never_connected_1", "nope"); err == nil {
		t.Error("an undeclared variant")
	}
	if err := findOverlayTarget("stream:nope", reengagement.StreamStopVariant); err == nil {
		t.Error("an unknown stream is no stream stop, and no registry experiment")
	}
}

// DB-backed (pending env on 2026-11-30: the local test env was down; run
// through test-env.sh against 10.213.0.1 only). Stream N's bounce stop trips
// at 1.5% of at least 100 N1 sends, latches, holds until resumed, and after a
// resume counts from the resume.
func TestNeverActivatedBounceStopLatches(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		model.SetPausedVariantsForTest(nil)
		now := server.NowUtc()
		event := func(name string, at time.Time) {
			server.Raise(model.AddOnboardingEvent(ctx, &model.OnboardingEvent{
				NetworkId: server.NewId(),
				Name:      name,
				At:        at,
				Props:     map[string]any{"step": reengagement.TemplateN1Nudge, "flow_step": reengagement.StepN1, "variant": reengagement.VariantSetupHelp},
			}))
		}
		for i := 0; i < 100; i++ {
			event(model.EventReengageEmailSent, now.Add(-time.Duration(i+1)*time.Hour))
		}
		event(model.EventReengageEmailBounced, now.Add(-time.Hour))
		if neverActivatedStreamStopped(ctx, now, true) {
			t.Fatal("1 bounce in 100 sends stopped the stream")
		}
		event(model.EventReengageEmailBounced, now.Add(-time.Hour))
		// a dry run reports the trip and latches nothing
		if !neverActivatedStreamStopped(ctx, now, false) {
			t.Fatal("2 bounces in 100 sends did not stop the stream")
		}
		if model.GetExperimentVariantState(ctx, reengagement.StreamStopExperimentId(reengagement.StreamNeverActivated), reengagement.StreamStopVariant) != nil {
			t.Fatal("a dry run latched the stop")
		}
		if !neverActivatedStreamStopped(ctx, now, true) {
			t.Fatal("the trip")
		}
		state := model.GetExperimentVariantState(ctx, reengagement.StreamStopExperimentId(reengagement.StreamNeverActivated), reengagement.StreamStopVariant)
		if state == nil || state.Status != model.ExperimentStatusPaused || !strings.Contains(state.Reason, "2 of 100") {
			t.Fatalf("the latch: %+v", state)
		}
		// the resume restarts the window: the old bounces no longer count
		if err := ResumeExperimentVariant(ctx, reengagement.StreamStopExperimentId(reengagement.StreamNeverActivated), reengagement.StreamStopVariant); err != nil {
			t.Fatal(err)
		}
		if neverActivatedStreamStopped(ctx, server.NowUtc().Add(time.Minute), true) {
			t.Fatal("the stream stayed stopped after the resume")
		}
	})
}

// DB-backed (pending env on 2026-11-30, as above). The never-connected offer
// test's exposure is written once per network, with its experiment and arm,
// however often the day 7 step runs (a Brevo failure retries it).
func TestNeverConnectedExposureOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		row := &model.NetworkOnboarding{NetworkId: server.NewId(), Platform: "android"}
		now := server.NowUtc()
		recordNeverConnectedExposure(ctx, row, "", "setup_help", onboarding.StepE4, now)
		if model.HasOnboardingEvent(ctx, row.NetworkId, model.EventOfferNeverConnectedExposed) {
			t.Fatal("an exposure without an experiment")
		}
		for i := 0; i < 3; i++ {
			recordNeverConnectedExposure(ctx, row, "offer_never_connected_1", "setup_help", onboarding.StepE4, now.Add(time.Duration(i)*time.Minute))
		}
		if n := model.CountOnboardingEvents(ctx, row.NetworkId, model.EventOfferNeverConnectedExposed); n != 1 {
			t.Fatalf("%d exposures, want 1", n)
		}
	})
}
