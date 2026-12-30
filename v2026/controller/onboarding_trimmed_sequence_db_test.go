// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/session"
)

// The trimmed sequence (owner 2026-12-21) through the step task, on a dry-run
// config with the setup help's templates: a never-connected network on path
// A gets the setup help on its day 7, with the one-tap reason links, and its
// sequence ends there; a connected one on path A gets nothing that day (E4a's
// feedback is dropped); a row still waiting on e5 ends as done without a
// send. A tap on one of the setup help's reasons opens the feedback screen
// and records the answer.
func TestOnboardingTrimmedSequenceSteps(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		restore := model.Testing_SetOnboardingConfig(&model.OnboardingConfig{
			// dry run: the engine decides and records, and sends nothing
			Enabled: false,
			SiteUrl: "https://ur.io",
			Brevo: model.OnboardingBrevoConfig{Templates: map[string]map[string]map[string]int{
				onboarding.TemplateE1Connect:    {onboarding.VariantDefault: {"en": 30}},
				onboarding.TemplateE4Feedback:   {onboarding.VariantEngaged: {"en": 142}, onboarding.VariantNotActivated: {"en": 170}},
				onboarding.TemplateE3LastChance: {onboarding.VariantDefault: {"en": 114}},
				onboarding.TemplateE4bSetupHelp: {onboarding.VariantDefault: {"en": 510}},
			}},
		})
		defer restore()
		now := server.NowUtc()
		createdAt := now.Add(-7*24*time.Hour - time.Hour)

		enroll := func(name string, path string, step string, connected bool) server.Id {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("synthetic-trim-%s-%s", name, networkId), server.NewId())
			model.AccountPreferencesSetForNetwork(ctx, networkId, true)
			if !model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{NetworkId: networkId, CreatedAt: createdAt,
				Path: path, Email: true, Platform: "android", Distribution: session.ClientDistributionPlay,
				NextStep: step, NextSendAt: &now}) {
				tb.Fatal("campaign fixture missing", name)
			}
			testingReportUtcMailZone(tb, ctx, networkId)
			if connected {
				server.Raise(model.AddOnboardingEvent(ctx, &model.OnboardingEvent{
					NetworkId: networkId,
					Name:      model.EventConnectDay,
					At:        createdAt.Add(time.Hour),
				}))
			}
			return networkId
		}
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()
		run := func(networkId server.Id, step string) *OnboardingCampaignStepResult {
			result, err := OnboardingCampaignStep(&OnboardingCampaignStepArgs{NetworkId: networkId, Step: step}, owner)
			if err != nil {
				tb.Fatalf("%s step: %s", step, err)
			}
			return result
		}

		// a never-connected network on path A: the setup help on day 7, with
		// the reasons, and nothing after it
		neverA := enroll("never-a", onboarding.PathA, onboarding.StepE4, false)
		preview, err := OnboardingCampaignPreview(ctx, neverA, onboarding.StepE4)
		connect.AssertEqual(tb, err, nil)
		connect.AssertEqual(tb, preview.Error, "")
		connect.AssertEqual(tb, preview.Decision.Template, onboarding.TemplateE4bSetupHelp)
		if preview.Plan == nil {
			tb.Fatal("no send plan for the setup help")
		}
		connect.AssertEqual(tb, preview.Plan.TemplateId, 510)
		for i, reason := range []string{"not_needed", "not_working", "trust", "other"} {
			url := preview.Plan.Params[fmt.Sprintf("reason_url_%d", i+1)]
			if !strings.HasPrefix(url, "https://ur.io/f/") || !strings.HasSuffix(url, "?why="+reason) {
				tb.Errorf("reason_url_%d = %q", i+1, url)
			}
		}
		result := run(neverA, onboarding.StepE4)
		connect.AssertEqual(tb, result.Action, onboarding.ActionSend)
		connect.AssertEqual(tb, result.Template, onboarding.TemplateE4bSetupHelp)
		connect.AssertEqual(tb, result.NextStep, "")
		row := model.GetNetworkOnboarding(ctx, neverA)
		connect.AssertEqual(tb, row.NextStep, "")
		if row.NextSendAt != nil {
			tb.Errorf("a next send after the setup help: %s", row.NextSendAt)
		}

		// a connected network on path A: nothing on day 7, and done
		connectedA := enroll("connected-a", onboarding.PathA, onboarding.StepE4, true)
		result = run(connectedA, onboarding.StepE4)
		connect.AssertEqual(tb, result.Action, onboarding.ActionSkip)
		connect.AssertEqual(tb, result.NextStep, "")
		connect.AssertEqual(tb, model.GetNetworkOnboarding(ctx, connectedA).NextStep, "")

		// never connected, path B, day 5: no feedback email
		neverB := enroll("never-b", onboarding.PathB, onboarding.StepE3, false)
		result = run(neverB, onboarding.StepE3)
		connect.AssertEqual(tb, result.Action, onboarding.ActionSkip)
		connect.AssertEqual(tb, result.NextStep, onboarding.StepE4)

		// a row still waiting on E5b, with the offer on its last day: done,
		// no send
		waiting := enroll("waiting-e5", onboarding.PathB, onboarding.StepE5, true)
		if _, _, err := model.IssueOnboardingOffer(ctx, &model.IssueOnboardingOfferArgs{
			NetworkId: waiting, IssuedBy: model.OnboardingOfferIssuedByEmail, Surface: model.OnboardingOfferSurfaceEmailLink,
			Tier: "standard", PercentOff: 25, MonthsFree: 3, Validity: 24 * time.Hour,
		}); err != nil {
			tb.Fatal(err)
		}
		result = run(waiting, onboarding.StepE5)
		connect.AssertEqual(tb, result.Action, onboarding.ActionExit)
		connect.AssertEqual(tb, result.ExitReason, onboarding.ExitDone)
		connect.AssertEqual(tb, len(model.ListNetworkOnboardingEmails(ctx, waiting)), 0)

		// a tap on the setup help's "It didn't work" opens the feedback
		// screen with the reason, and records the answer for day 7's step
		token, err := onboarding.NewToken(&onboarding.TokenClaims{
			NetworkId: neverA,
			Step:      onboarding.TemplateE4bSetupHelp,
			FlowStep:  onboarding.StepE4,
			ExpiresAt: now.Add(30 * 24 * time.Hour).Unix(),
		})
		connect.AssertEqual(tb, err, nil)
		tap, err := OnboardingFeedbackToken(token, "", onboarding.ReasonNotWorking, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(tb, err, nil)
		connect.AssertEqual(tb, tap.Ok, true)
		connect.AssertEqual(tb, tap.Step, onboarding.SlugFeedback)
		connect.AssertEqual(tb, tap.Reason, onboarding.ReasonNotWorking)
		var tapped *model.OnboardingEvent
		for _, event := range model.ListOnboardingEvents(ctx, neverA, 100) {
			if event.Name == model.EventFeedbackTapped {
				tapped = event
			}
		}
		if tapped == nil {
			tb.Fatal("the tap recorded no feedback.tapped")
		}
		connect.AssertEqual(tb, tapped.Props["reason"], onboarding.ReasonNotWorking)
		connect.AssertEqual(tb, tapped.Props["flow_step"], onboarding.StepE4)
	})
}
