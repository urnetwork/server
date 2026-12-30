//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-10: signing in to a person's plans, and each call by them, keeps to the signed policy on every device. Dana signs in
// to ChatGPT on her phone and her laptop, and to Grok on both and on her ur.io page. A native device stands in for the page's Worker: it answers the
// frame's own messages over its enrolled plans (sidecar.PlanPageHostForTest), and Dana has her calls leave by
// URnetwork, as a page's do. TestE2eUserDec10Browser asks the Worker itself (user_dec10_page_test.go). The companies,
// their pages and the policy's signer are the fixture's.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userDec10Question = "Does the policy let this through?"
	userDec10Answer   = "The policy lets it."
)

// ur.io's page as its frame speaks to the Worker, with all the Worker told it.
type userDec10Page struct {
	host *sidecar.PlanPageHost
	turn int
	told bytes.Buffer
}

// Sends one message and reads the whole answer.
func (self *userDec10Page) send(t testing.TB, ctx context.Context, message map[string]any) map[string]any {
	t.Helper()
	self.turn++
	id := fmt.Sprintf("page-%d", self.turn)
	message["id"] = id
	encoded, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	raw := self.host.HandleJson(ctx, encoded)
	self.told.Write(raw)
	reply := map[string]any{}
	if err := json.Unmarshal(raw, &reply); err != nil || reply["id"] != id {
		t.Fatalf("the page asked %s and was answered %s: %v", encoded, raw, err)
	}
	return reply
}

// The plans the page shows, by id, and the notice it shows before a Grok sign-in.
func (self *userDec10Page) list(t testing.TB, ctx context.Context) (map[string]map[string]any, string) {
	t.Helper()
	reply := self.send(t, ctx, map[string]any{"op": "plan_list"})
	notice, _ := reply["notice"].(string)
	refusal, _ := reply["device_refusal"].(string)
	if reply["ok"] != true || notice != sidecar.PlanGrokNotice || !strings.Contains(refusal, "a page opens no connection of its own") {
		t.Fatalf("the page's plans: %v", reply)
	}
	listed := map[string]map[string]any{}
	rows, _ := reply["plans"].([]any)
	for _, row := range rows {
		plan, _ := row.(map[string]any)
		if id, ok := plan["id"].(string); ok {
			listed[id] = plan
		}
	}
	return listed, notice
}

// How many times a device or a page has turned to a company to sign in or renew.
func userDec10Signins(plans *userPlanWorld) int {
	return len(plans.companies.browser.Requests()) + len(plans.companies.code.Requests())
}

// The page starts no ChatGPT sign-in, whatever it asks, and no Grok one before Dana accepted the notice it shows. No
// answer carries an address to go to, and the companies hear nothing.
func requireUserDec10Refused(t testing.TB, ctx context.Context, plans *userPlanWorld, page *userDec10Page) {
	t.Helper()
	before := userDec10Signins(plans)
	for _, message := range []map[string]any{
		{"op": "plan_device_code", "plan": sidecar.PlanIdChatGpt, "confirmed": true, "notice": sidecar.PlanGrokNotice},
		{"op": "plan_browser", "plan": sidecar.PlanIdChatGpt, "confirmed": true},
		{"op": "plan_redirect", "plan": sidecar.PlanIdChatGpt, "confirmed": true},
		{"op": "plan_device_code", "plan": sidecar.PlanIdGrok, "confirmed": true},
		{"op": "plan_device_code", "plan": sidecar.PlanIdGrok, "notice": sidecar.PlanGrokNotice},
	} {
		asked := fmt.Sprintf("%v %v", message["op"], message["plan"])
		reply := page.send(t, ctx, message)
		code, _ := reply["code"].(string)
		if reply["ok"] != false || code == "" || reply["url"] != nil || reply["user_code"] != nil || reply["handle"] != nil {
			t.Errorf("the page asked %s and was answered %v", asked, reply)
		}
	}
	if now := userDec10Signins(plans); now != before {
		t.Errorf("the page's refused sign-ins sent the companies %d requests", now-before)
	}
}

// Dana accepts the notice on ur.io, types the code on Grok's own page and comes back signed in. The page learns the
// code and where to type it, and nothing it could sign in with.
func signInUserDec10Grok(t testing.TB, ctx context.Context, plans *userPlanWorld, page *userDec10Page) {
	t.Helper()
	_, notice := page.list(t, ctx)
	shown := page.send(t, ctx, map[string]any{"op": "plan_device_code", "plan": sidecar.PlanIdGrok, "confirmed": true, "notice": notice})
	url, _ := shown["url"].(string)
	code, _ := shown["user_code"].(string)
	if shown["ok"] != true || url == "" || code == "" || shown["handle"] == nil || len(shown) != 6 {
		t.Fatalf("the page's Grok sign-in: %v", shown)
	}
	if err := plans.answerCode(ctx, url, code, plans.companies.name, "approve"); err != nil {
		t.Fatal(err)
	}
	if done := page.send(t, ctx, map[string]any{"op": "plan_wait", "handle": shown["handle"]}); done["ok"] != true || len(done) != 2 {
		t.Fatalf("the page after Dana typed the code: %v", done)
	}
}

// Each device asks the plan's model once and is answered, by one of URnetwork's exits.
func requireUserDec10Answers(t testing.TB, ctx context.Context, plans *userPlanWorld, when, planId string, devices ...*userPlanDevice) {
	t.Helper()
	requireUserDec10Calls(t, ctx, plans, when, planId, 1, devices...)
}

// Each device asks the plan's model and is answered in count calls, each by one of URnetwork's exits.
func requireUserDec10Calls(t testing.TB, ctx context.Context, plans *userPlanWorld, when, planId string, count int, devices ...*userPlanDevice) {
	t.Helper()
	api, model := plans.companies.chat, userPlanChatGptModel
	if planId == sidecar.PlanIdGrok {
		api, model = plans.companies.grok, userPlanGrokModel
	}
	skip := len(userPlanCalls(t, api))
	for _, device := range devices {
		if err := api.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{userDec10Answer},
			Usage: computetest.FakeInferenceUsage{InputTokens: 12, OutputTokens: 4}}); err != nil {
			t.Fatal(err)
		}
		if text, err := device.ask(ctx, model, userDec10Question); err != nil || text != userDec10Answer {
			t.Fatalf("%s's %s call %s: %q, %v", device.Name, planId, when, text, err)
		} else {
			showedPlanAnswer(device.Name, text, userDec10Answer)
		}
	}
	calls := userPlanCalls(t, api)[skip:]
	if len(calls) != count*len(devices) {
		t.Fatalf("%d devices made %d %s calls %s", len(devices), len(calls), planId, when)
	}
	for _, call := range calls {
		requireUserModel9Source(t, "a "+planId+" call "+when, call.Peer.Addr(), plans.providers)
	}
}

// No device can use the plan's model, and its company is asked for no answer, no list of models and no renewal.
func requireUserDec10Stopped(t testing.TB, ctx context.Context, plans *userPlanWorld, when, planId string, devices ...*userPlanDevice) {
	t.Helper()
	model, api, issuer := userPlanChatGptModel, plans.companies.chat, plans.companies.browser
	if planId == sidecar.PlanIdGrok {
		model, api, issuer = userPlanGrokModel, plans.companies.grok, plans.companies.code
	}
	before := len(api.Requests()) + len(issuer.Requests())
	for _, device := range devices {
		if text, err := device.ask(ctx, model, "Does the policy still let this through?"); err == nil {
			t.Errorf("%s used %s %s: %q", device.Name, model, when, text)
		} else {
			t.Logf("%s's %s %s: %v", device.Name, model, when, err)
		}
	}
	if now := len(api.Requests()) + len(issuer.Requests()); now != before {
		t.Errorf("%d requests reached %s's company %s", now-before, planId, when)
	}
}

// Turns one plan on or off in the signed policy.
func (self *userPlanWorld) turnUserDec10Plan(t testing.TB, ctx context.Context, planId string, on bool) {
	t.Helper()
	self.publishPlans(t, ctx, func(line map[string]any) {
		if line["id"] == planId {
			line["on"] = on
		}
	})
}

// Dana's agent has read her Google calendar, whose data no plan may have (DESIGN-COMPUTE 25.10, 30.7): her plan is refused
// by name, the app says why and what works instead, and she carries on with the model on her phone.
func requireUserDec10LocalOffer(t testing.TB, ctx context.Context, plans *userPlanWorld, app *sdk.Sidecar, phone *userPlanDevice) {
	t.Helper()
	chat := newUserPlanChat(t, ctx, app, phone, "calendar-chat", userPlanChatGptModel)
	const answer = "Ask me about the calendar."
	if err := plans.companies.chat.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{answer},
		Usage: computetest.FakeInferenceUsage{InputTokens: 12, OutputTokens: 4}}); err != nil {
		t.Fatal(err)
	}
	if err := chat.exchange(ctx, "Hello.", answer); err != nil {
		t.Fatal(err)
	}
	harness, err := phone.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	id, err := sidecar.ParseId(chat.id)
	if err != nil {
		t.Fatal(err)
	}
	agent, running := harness.Agent(id)
	if !running {
		t.Fatal("the phone's agent is gone")
	}
	runs, err := phone.Sidecar().Runs()
	if err == nil {
		err = runs.Mark(ctx, agent.Run().Id(), sidecar.RunMarkLimitedUse)
	}
	if err != nil {
		t.Fatalf("mark the run as one that read the calendar: %v", err)
	}

	called := len(userPlanCalls(t, plans.companies.chat))
	if err := chat.view.Prompt(chat.id, "What is on the calendar?"); err != nil {
		t.Fatal(err)
	}
	for question := (*sidecar.HarnessUiRequest)(nil); question == nil; {
		event, err := chat.next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		switch event.Type {
		case sidecar.HarnessEventAgentSettled:
			t.Fatal("the agent ended without asking Dana what to do")
		case sidecar.HarnessEventUiRequest, sidecar.HarnessEventApprovalPending:
			question = event.UiRequest()
			if question == nil || question.Method != sidecar.HarnessUiSelect || !strings.Contains(question.Title, userPlanChatGptModel) ||
				!strings.Contains(question.Title, string(sidecar.InferErrorServiceModel)) ||
				!strings.Contains(question.Message, "this session read a Google calendar, and this model may not get that") ||
				!strings.Contains(question.Message, "Use a model on this device") ||
				!slices.Contains(question.Options, sidecar.HarnessFailureLocal) {
				t.Fatalf("the app asked %s", userPlanQuestion(event))
			}
			chat.choose(t, question, sidecar.HarnessFailureLocal)
		}
	}
	if err := chat.settled(ctx, userModel9Local); err != nil {
		t.Fatal(err)
	}
	if now := len(userPlanCalls(t, plans.companies.chat)); now != called {
		t.Errorf("the company took %d calls of a run under limited use", now-called)
	}
}

// Dana signs in to both plans on each device whose company's page may be opened there, and each uses its own login with no
// ticket. The policy turns a plan off, and later runs out: no call leaves in either. A run under limited use stays on the
// phone. With the phone off, ur.io still uses the Grok login that was made there.
func TestE2eUserDec10(t *testing.T) {
	closing := newCaseClose(t, "DEC-10", nil)
	closing.leaveOutPlanMoney()
	closing.leaveOut("the case reads the run's model calls and the whole of Dana's record on her own devices (modelCalls, userPlanRecord)", sidecartest.CaseCheckRecord)
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "DEC-10", 3, "default")
	executable, local := buildUserGatewayUr(t), newUserModel9Local(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		dana := plans.enrollAlone(t, ctx, "dana-policy", 3, local)
		phone, laptop, browser := dana.devices[0], dana.devices[1], dana.devices[2]
		terminal, app := laptop.terminal(t, ctx, executable), phone.app(t, ctx)
		page := &userDec10Page{host: browser.Sidecar().PlanPageHostForTest(ctx)}
		defer page.host.Close()
		for _, planId := range []string{sidecar.PlanIdChatGpt, sidecar.PlanIdGrok} {
			acknowledgeUserPlanDisclosure(t, ctx, terminal, sidecar.PlanDisclosureId(planId))
		}
		models := sdk.NewSidecarModelsForTest(t, phone.Sidecar())
		setUserModel9OnPhone(t, models, userModel9Default, sidecar.ModelEgressAuto)
		awaitUserModel9(t, ctx, map[string]sidecar.ModelEgress{userModel9Default: sidecar.ModelEgressAuto}, dana.devices...)

		// Step 1: ChatGPT on the phone, whose app opens the company's page. The page starts no such sign-in, and Grok's only
		// with its notice accepted; the app holds to the same notice.
		if listed, _ := page.list(t, ctx); len(listed) != 0 {
			t.Fatalf("the page lists plans nobody signed in to: %v", listed)
		}
		requireUserDec10Refused(t, ctx, plans, page)
		app.SetConnectHost(&userPlanHost{open: func(page *sidecar.PlanPresentation) (string, error) {
			return "", plans.approveBrowser(ctx, page.Url, plans.companies.name)
		}})
		if err := app.Plans().Connect(sidecar.PlanIdChatGpt); err != nil {
			t.Fatalf("sign in to ChatGPT on the phone: %v", err)
		}
		native := []*userPlanDevice{phone, laptop}
		plans.signInEach(t, ctx, sidecar.PlanIdChatGpt, native...)
		requireUserPlanSilent(t, plans, "before Dana accepted the Grok notice", func() {
			if app.Plans().GrokNotice() != sidecar.PlanGrokNotice {
				t.Errorf("the app's Grok notice: %q", app.Plans().GrokNotice())
			}
			if err := app.Plans().Connect(sidecar.PlanIdGrok); err == nil || !strings.Contains(err.Error(), sidecar.PlanGrokNotice) {
				t.Errorf("the app's Grok sign-in with the notice unread: %v", err)
			}
		})
		signInUserDec10Grok(t, ctx, plans, page)
		plans.signInEach(t, ctx, sidecar.PlanIdGrok, native...)
		awaitUserPlan(t, ctx, sidecar.PlanIdGrok, sidecar.ConnectionStateActive, dana.devices...)
		// the page shows the login that was made there, and none of her phone's or laptop's
		listed, _ := page.list(t, ctx)
		if plan := listed[sidecar.PlanIdGrok]; len(listed) != 1 || plan == nil || plan["state"] != string(sidecar.ConnectionStateActive) ||
			plan["exit"] != string(sidecar.ModelEgressAuto) {
			t.Errorf("the page shows %v", listed)
		}
		plans.requireNoChatGpt(t, ctx, browser)
		requireUserDec10Refused(t, ctx, plans, page)
		qualification.at(t, ctx, plans, 0, laptop)

		// Step 2: every device uses its plans under a policy version no ticket was ever signed for.
		plans.publishPolicy(t, ctx, func(*sidecar.ComputePolicy) {})
		if slices.ContainsFunc(plans.tickets.Released(), func(ticket *computetest.FakeTicket) bool {
			return ticket.Ticket.PolicyVersion == plans.policy.Version
		}) {
			t.Fatal("a ticket names the policy the plans are used under")
		}
		both := func(when string) {
			t.Helper()
			requireUserDec10Answers(t, ctx, plans, when, sidecar.PlanIdChatGpt, native...)
			requireUserDec10Answers(t, ctx, plans, when, sidecar.PlanIdGrok, dana.devices...)
		}
		both("with no ticket")
		// The policy turns Grok off, and ChatGPT stays.
		plans.turnUserDec10Plan(t, ctx, sidecar.PlanIdGrok, false)
		requireUserDec10Stopped(t, ctx, plans, "with the plan off", sidecar.PlanIdGrok, dana.devices...)
		if offered := terminal.planRun(t, ctx, "models"); strings.Contains(offered, userPlanGrokModel) || !strings.Contains(offered, userPlanChatGptModel) {
			t.Errorf("the laptop's models with Grok off:\n%s", offered)
		} else {
			closing.Screens().Showed(laptop.Name, "the models with Grok off", offered)
			closing.Screens().Says(laptop.Name, "the models with Grok off", userPlanChatGptModel)
		}
		requireUserDec10Answers(t, ctx, plans, "with Grok off", sidecar.PlanIdChatGpt, native...)
		plans.turnUserDec10Plan(t, ctx, sidecar.PlanIdGrok, true)
		both("with both plans on again")
		// The policy runs out while both logins are still good, and the next one lets the same calls through.
		const left, past = 10 * time.Minute, 20 * time.Minute
		until := func(end time.Time) {
			t.Helper()
			plans.publishPolicy(t, ctx, func(policy *sidecar.ComputePolicy) { policy.NotAfterMs = end.UnixMilli() })
		}
		until(plans.clock.Now().Add(left))
		both("just before the policy's deadline")
		plans.clock.Advance(past)
		requireUserDec10Stopped(t, ctx, plans, "past the policy's deadline", sidecar.PlanIdChatGpt, dana.devices...)
		requireUserDec10Stopped(t, ctx, plans, "past the policy's deadline", sidecar.PlanIdGrok, dana.devices...)
		until(plans.clock.Now().Add(90 * 24 * time.Hour))
		both("under the next policy")
		qualification.at(t, ctx, plans, 1, phone)
		requireUserDec10LocalOffer(t, ctx, plans, app, phone)

		// The phone goes off, once its run is in the record Dana's other devices read. The page goes on with the login made
		// there, and renews it by itself.
		if calls := phone.modelCalls(t, ctx, dana.vault); len(calls) == 0 {
			t.Error("the phone's run left no model call in Dana's record")
		}
		phone.T3Device.Close()
		requireUserDec10Answers(t, ctx, plans, "with the phone off", sidecar.PlanIdGrok, browser)
		plans.lapsed(func() {
			renewals := userPlanRenewals(plans.companies.code)
			// one call the company refuses for its lapsed token, and one with the renewed token
			requireUserDec10Calls(t, ctx, plans, "with the phone off and its token lapsed", sidecar.PlanIdGrok, 2, browser)
			if count := userPlanRenewals(plans.companies.code) - renewals; count != 1 {
				t.Errorf("the page renewed its login %d times", count)
			}
		})
		if listed, _ := page.list(t, ctx); listed[sidecar.PlanIdGrok] == nil {
			t.Errorf("the page lost Grok with the phone off: %v", listed)
		}
		qualification.at(t, ctx, plans, 2, browser)

		if world.authorizeCount.Load() != 0 || len(world.provider.Calls()) != 0 {
			t.Error("a plan's call reached the broker")
		}
		for issuer, want := range map[*computetest.FakePlanIssuer]int{plans.companies.browser: len(native), plans.companies.code: len(dana.devices)} {
			if grants := issuer.Oauth().Grants(); len(grants) != want || len(issuer.Oauth().RepeatedPresentations()) != 0 {
				t.Errorf("a company made %d logins, with %d tokens spent twice, want %d", len(grants), len(issuer.Oauth().RepeatedPresentations()), want)
			}
		}
		requireUserPlanReferrer(t, plans)
		plans.checkUnnamed(t)
		plans.checkTokens(t, userPlanRecord(t, ctx, laptop, dana.vault), map[string][]byte{"what the page was told": page.told.Bytes()})
		closing.Screens().Showed(browser.Name, "her plans", page.told.String())
		closing.Screens().Says(browser.Name, "her plans", sidecar.PlanIdGrok, string(sidecar.ConnectionStateActive))
		closing.plantSaid([]string{userDec10Answer}, userDec10Question)
		// ChatGPT answered the phone and the laptop in four rounds, with Grok off, and the chat's first question. Grok answered
		// all three in four rounds, and the page with the phone off: once, and twice as its token had lapsed.
		closing.expectPlans(t, plans, map[string]int{sidecar.PlanIdChatGpt: 4*2 + 2 + 1, sidecar.PlanIdGrok: 4*3 + 1 + 2},
			sidecar.PlanIdChatGpt, sidecar.PlanIdChatGpt, sidecar.PlanIdGrok, sidecar.PlanIdGrok, sidecar.PlanIdGrok)
		closing.finish(ctx, t)
		qualification.complete()
	}, closing.join)
}
