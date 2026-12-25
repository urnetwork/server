//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// DEC-10 (INTEGRATION.md) on Community with no shared store: a plan's sign-in stays on the island where it was made.

package sidecare2e

import (
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// DEC-10 on Community with no shared store. Dana signs in to ChatGPT on her laptop's island. Her page's island gets no
// copy and starts no such sign-in, so ChatGPT stays unavailable there, while Grok signs in and keeps to the policy as
// it does on a shared store. A native island stands in for the page's Worker, as in TestE2eUserDec10.
func TestE2eUserDec10Island(t *testing.T) {
	closing := newCaseClose(t, "DEC-10", nil)
	closing.leaveOutPlanMoney()
	closing.leaveOut("each island keeps its login in its own store, and the case reads there that the other has none of it", sidecartest.CaseCheckRecord)
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "DEC-10", 1, "default")
	executable := buildUserGatewayUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel, plans, _, islands := newUserPlanIslands(t, "dana-laptop", "dana-page")
		defer cancel()
		laptop, browser := islands[0], islands[1]
		laptopTerminal, browserTerminal := laptop.terminal(t, ctx, executable), browser.terminal(t, ctx, executable)
		page := &userDec10Page{host: browser.Sidecar().PlanPageHostForTest(ctx)}
		defer page.host.Close()
		// each island keeps its own choices, and the page's calls leave by URnetwork
		for _, island := range islands {
			setUserModel9OnPhone(t, sdk.NewSidecarModelsForTest(t, island.Sidecar()), userModel9Default, sidecar.ModelEgressAuto)
		}
		connectUserPlanChatGpt(t, ctx, plans, laptopTerminal, plans.companies.name, "connect")
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, laptop)
		requireUserDec10Answers(t, ctx, plans, "on the laptop's island", sidecar.PlanIdChatGpt, laptop)

		unavailable := func(when string) {
			t.Helper()
			if listed, _ := page.list(t, ctx); listed[sidecar.PlanIdChatGpt] != nil {
				t.Errorf("the page's island lists the laptop's login %s: %v", when, listed)
			}
			offered := browserTerminal.planRun(t, ctx, "models")
			if strings.Contains(offered, userPlanChatGptModel) {
				t.Errorf("the page's island is offered ChatGPT %s:\n%s", when, offered)
			}
			closing.Screens().Showed(browser.Name, "the models "+when, offered)
			requireUserDec10Stopped(t, ctx, plans, when, sidecar.PlanIdChatGpt, browser)
			requireUserDec10Refused(t, ctx, plans, page)
		}
		unavailable("with no copy of it")
		acknowledgeUserPlanDisclosure(t, ctx, browserTerminal, sidecar.PlanDisclosureId(sidecar.PlanIdGrok))
		signInUserDec10Grok(t, ctx, plans, page)
		awaitUserPlan(t, ctx, sidecar.PlanIdGrok, sidecar.ConnectionStateActive, browser)
		requireUserDec10Answers(t, ctx, plans, "on the page's island", sidecar.PlanIdGrok, browser)
		views := laptopTerminal.planList(t, ctx)
		if len(views) != 1 || views[0].Id != sidecar.PlanIdChatGpt {
			t.Errorf("the laptop's island lists another island's login: %s", userPlanText(views))
		}
		closing.Screens().Showed(laptop.Name, "ur plan", userPlanText(views))
		closing.Screens().Says(laptop.Name, "ur plan", sidecar.PlanIdChatGpt)
		qualification.at(t, ctx, plans, 0, browser)

		plans.turnUserDec10Plan(t, ctx, sidecar.PlanIdGrok, false)
		requireUserDec10Stopped(t, ctx, plans, "with the plan off", sidecar.PlanIdGrok, browser)
		plans.turnUserDec10Plan(t, ctx, sidecar.PlanIdGrok, true)
		requireUserDec10Answers(t, ctx, plans, "with the plan on again", sidecar.PlanIdGrok, browser)
		unavailable("once Grok works there")
		closing.Screens().Says(browser.Name, "the models once Grok works there", userPlanGrokModel)

		if plans.authorizeCount.Load() != 0 || len(plans.provider.Calls()) != 0 {
			t.Error("a plan's call reached the broker")
		}
		requireUserPlanReferrer(t, plans)
		plans.checkUnnamed(t)
		plans.checkTokens(t, map[string][]byte{"what the page was told": page.told.Bytes()})
		// the public half of a key a locked device seals new records to, which checkTokens held to its one place there
		for _, folder := range plans.appFolders {
			if err := plans.T3().Net().Capture().ExpectCredential("spool_public_key", sidecartest.PrivacyClassStore, folder); err != nil {
				t.Fatal(err)
			}
		}
		closing.plantSaid([]string{userDec10Answer}, userDec10Question)
		closing.expectPlans(t, plans, map[string]int{sidecar.PlanIdChatGpt: 1, sidecar.PlanIdGrok: 2}, sidecar.PlanIdChatGpt, sidecar.PlanIdGrok)
		closing.finish(ctx, t)
		qualification.complete()
	})
}
