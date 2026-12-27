//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// DEC-10 in ur.io's own Worker: the page Dana opens, its frame and the Worker's js/wasm build, admitted on her laptop as a
// device of hers. She signs in to Grok there by xAI's code. The page starts no ChatGPT sign-in and uses the login she made
// on her phone, also once the phone is off, and renews it by itself. Every one of its calls leaves by a volunteer's exit.
// The policies published while the page is open reach it from the key origin, and hold it as they hold a native device.
//
// The Worker is the release's code with what a build of a release fixes and a source build leaves out: the policy it
// carries and the key that policy is trusted by, here the case's (testdata/page/testbuild).

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userDec10PageTab      = "plans"
	userDec10PageQuestion = "Does the policy let the page ask?"
	userDec10PageAnswer   = "The page may ask."
)

// Dana's world: her phone and laptop, the page, both companies beyond the exits, and the policy that names them.
type userDec10Browser struct {
	*userVariantWorld
	public *userPublicNet
	plans  *userPlanWorld
	page   *sitePage
	// where each of the companies' hosts listens for an exit
	places map[string]netip.Addr
	// the newest policy the signers published
	signed *computetest.FakeSignedPolicy
}

// What the page shows of Dana's plans.
type userDec10PagePlans struct {
	Notice        string `json:"notice"`
	DeviceRefusal string `json:"device_refusal"`
	Plans         []struct {
		Id      string `json:"id"`
		State   string `json:"state"`
		Exit    string `json:"exit"`
		Waiting bool   `json:"waiting"`
	} `json:"plans"`
}

// DEC-10 at ur.io: which of Dana's plans a page may call, and what it says of the ones it can't.
func TestE2eUserDec10Browser(t *testing.T) {
	run := newUserVariantRun(t, "DEC-10", "default")
	closing := newCaseClose(t, "DEC-10", nil)
	closing.leaveOutPlanMoney()
	closing.leaveOut("the page and the phone each show the logins their own sealed copies hold, and TestE2eUserDec10 reads the record", sidecartest.CaseCheckRecord)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) { runUserDec10Browser(t, run, closing) })
	run.Complete()
}

// Dana signs in on her phone and at the page, and the page keeps to the policy at each step.
func runUserDec10Browser(t testing.TB, run *userVariantRun, closing *caseClose) {
	self, ctx, settings, keep := openUserDec10Browser(t, closing, userDec10PageWindowCount)
	self.openPage(ctx, t, settings)
	companies := self.plans.companies

	// Before Dana signs in anywhere the page lists nothing and says why it opens no connection of its own.
	if shown := self.shown(ctx, t); len(shown.Plans) != 0 {
		t.Fatalf("the page lists plans nobody signed in to: %+v", shown)
	}
	self.requireRefused(ctx, t)

	self.signIn(ctx, t, run, closing)
	requireUserPlanReferrer(t, self.plans)
	self.requireRefused(ctx, t)
	awaitPassiveVaultT3(t, ctx, "the page's Grok login on the phone", func(step context.Context) (bool, error) {
		views, err := self.Phone.app.Core().PlanViews(step)
		return err == nil && slices.ContainsFunc(views, func(view *sidecar.PlanView) bool {
			return view.Id == sidecar.PlanIdGrok && view.State == sidecar.ConnectionStateActive
		}), nil
	})
	phoneViews, err := self.Phone.app.Core().PlanViews(ctx)
	if err != nil {
		t.Fatal(err)
	}
	closing.Screens().Showed(userVariantPhone, "her plans", userPlanText(phoneViews))
	closing.Screens().Says(userVariantPhone, "her plans", sidecar.PlanIdChatGpt, sidecar.PlanIdGrok)

	self.ask(ctx, t, "both", sidecar.PlanIdGrok, 1)
	self.ask(ctx, t, "both", sidecar.PlanIdChatGpt, 1)

	// With the phone off the page goes on by its own copy of the login made there, and renews it once when it lapses.
	closeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := self.Phone.app.CloseAndWait(closeCtx); err != nil {
		t.Fatal(err)
	}
	self.Phone.app = nil
	self.ask(ctx, t, "alone", sidecar.PlanIdChatGpt, 1)
	self.plans.lapsed(func() {
		renewals := userPlanRenewals(companies.browser)
		// one call the company refuses for its lapsed token, and one with the renewed token
		self.ask(ctx, t, "lapsed", sidecar.PlanIdChatGpt, 2)
		if count := userPlanRenewals(companies.browser) - renewals; count != 1 {
			t.Errorf("the page renewed its login %d times", count)
		}
	})
	for _, issuer := range []*computetest.FakePlanIssuer{companies.browser, companies.code} {
		if grants := issuer.Oauth().Grants(); len(grants) != 1 || len(issuer.Oauth().RepeatedPresentations()) != 0 {
			t.Errorf("a company made %d logins, with %d tokens spent twice, want one login", len(grants), len(issuer.Oauth().RepeatedPresentations()))
		}
	}
	self.requireNoToken(ctx, t, keep)
	closing.plantSaid([]string{userDec10PageAnswer}, userDec10PageQuestion)
	closing.expectPlans(t, self.plans, map[string]int{sidecar.PlanIdChatGpt: 1 + 1 + 2, sidecar.PlanIdGrok: 1}, sidecar.PlanIdChatGpt, sidecar.PlanIdGrok)
	closing.finish(ctx, t)
}

// Dana signs in to ChatGPT on her phone and to Grok on the page, which then uses both.
func (self *userDec10Browser) signIn(ctx context.Context, t testing.TB, run *userVariantRun, closing *caseClose) {
	t.Helper()
	// ChatGPT on the phone, whose app opens OpenAI's page. The page gets a sealed copy of its own, with chaos although evs'
	// answer to one of its calls is lost.
	disturbed := run.DisturbFront(t, self.Ingress, 0, 1, userVariantFault{Device: self.page.settings.Name, Service: "evs", Count: 1})
	phone := &userPickSeat{name: userVariantPhone, world: &userPickWorld{userPlanWorld: self.plans}, app: self.Phone.app}
	if err := phone.connectChatGpt(t, ctx); err != nil {
		t.Fatalf("sign in to ChatGPT on the phone: %v", err)
	}
	if err := phone.acceptPlan("Grok", sidecar.PlanIdGrok); err != nil {
		t.Fatal(err)
	}
	self.awaitPlans(ctx, t, sidecar.PlanIdChatGpt)
	disturbed()

	// Grok on the page, by the code Dana types at xAI.
	shown := self.shown(ctx, t)
	code := struct {
		Handle   string `json:"handle"`
		UserCode string `json:"user_code"`
		Url      string `json:"url"`
	}{}
	self.page.Do(ctx, t, userDec10PageTab, "plan_device_code", map[string]any{"plan": sidecar.PlanIdGrok, "confirmed": true, "notice": shown.Notice}, &code)
	if code.Handle == "" || code.UserCode == "" || code.Url == "" {
		t.Fatalf("the page's Grok sign-in shows %+v", code)
	}
	if err := self.plans.answerCode(ctx, code.Url, code.UserCode, self.plans.companies.name, "approve"); err != nil {
		t.Fatal(err)
	}
	self.page.Do(ctx, t, userDec10PageTab, "plan_wait", map[string]any{"handle": code.Handle}, nil)
	self.awaitPlans(ctx, t, sidecar.PlanIdChatGpt, sidecar.PlanIdGrok)
	plansShown := self.page.Request(ctx, t, userDec10PageTab, "plan_list", nil)
	closing.Screens().Showed("browser", "her plans", string(plansShown.raw))
	closing.Screens().Says("browser", "her plans", sidecar.PlanIdChatGpt, sidecar.PlanIdGrok, string(sidecar.ConnectionStateActive))
}

const (
	// How often the page asks for a newer policy here, in place of every 6 hours.
	userDec10PagePolicyInterval = 2 * time.Second
	// How long the policy that runs out is good for, in which the page has to fetch it.
	userDec10PagePolicyLeft = 20 * time.Second
	// The windows the page may open to the exits, as userDec10PageWindowCount counts them: Grok's code and its login, and
	// an answer from each company under the first policy, one from ChatGPT and one from Grok as Grok goes off and on, and
	// one from each under the last.
	userDec10PagePolicyWindowCount = 8
)

// DEC-10 at ur.io, with the page open while the signers publish: a policy that turns Grok off stops the page's Grok calls
// and leaves ChatGPT's, the next one lets Grok answer again, one that runs out stops both, and the one after it lets both
// answer. The page takes each from the key origin's own copy, the one place its policy lets it read one from.
// TestE2eUserDec10 holds native devices to the same.
func TestE2eUserDec10BrowserPolicy(t *testing.T) {
	run := newUserVariantRun(t, "DEC-10", "default")
	closing := newCaseClose(t, "DEC-10", nil)
	closing.leaveOutPlanMoney()
	closing.leaveOut("the page and the phone each show the logins their own sealed copies hold, and TestE2eUserDec10 reads the record", sidecartest.CaseCheckRecord)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) { runUserDec10BrowserPolicy(t, run, closing) })
	run.Complete()
}

// See TestE2eUserDec10BrowserPolicy.
func runUserDec10BrowserPolicy(t testing.TB, run *userVariantRun, closing *caseClose) {
	self, ctx, settings, keep := openUserDec10Browser(t, closing, userDec10PagePolicyWindowCount)
	settings.Release.FetchIntervalMs = userDec10PagePolicyInterval.Milliseconds()
	self.openPage(ctx, t, settings)
	self.signIn(ctx, t, run, closing)

	// A bot on each plan, open from before the first change to after the last.
	bots, said := map[string]*sitePageAgent{}, []string{}
	answers := func(when string, planIds ...string) {
		t.Helper()
		for _, planId := range planIds {
			said = append(said, self.answers(ctx, t, bots[planId], planId, when))
		}
	}
	for _, planId := range []string{sidecar.PlanIdChatGpt, sidecar.PlanIdGrok} {
		bots[planId] = self.page.openAgent(ctx, t, userDec10PageTab, map[string]any{"name": "open-" + planId, "model": userDec10PageModel(planId)})
	}
	answers("under the policy its build carries", sidecar.PlanIdChatGpt, sidecar.PlanIdGrok)

	self.turn(t, sidecar.PlanIdGrok, false)
	self.awaitTaken(ctx, t, sidecar.PlanIdGrok, false)
	self.requireStopped(ctx, t, bots[sidecar.PlanIdGrok], sidecar.PlanIdGrok, "with the plan off")
	answers("with Grok off", sidecar.PlanIdChatGpt)
	self.turn(t, sidecar.PlanIdGrok, true)
	self.awaitTaken(ctx, t, sidecar.PlanIdGrok, true)
	answers("with Grok on again", sidecar.PlanIdGrok)

	// Nothing else ends the page's calls here: the policies before this one are good for months.
	self.publish(t, func(policy *sidecar.ComputePolicy) {
		policy.NotAfterMs = time.Now().Add(userDec10PagePolicyLeft).UnixMilli()
	})
	for _, planId := range []string{sidecar.PlanIdChatGpt, sidecar.PlanIdGrok} {
		self.awaitTaken(ctx, t, planId, false)
		self.requireStopped(ctx, t, bots[planId], planId, "past the policy's deadline")
	}
	self.publish(t, func(policy *sidecar.ComputePolicy) {
		policy.NotAfterMs = time.Now().Add(90 * 24 * time.Hour).UnixMilli()
	})
	for _, planId := range []string{sidecar.PlanIdChatGpt, sidecar.PlanIdGrok} {
		self.awaitTaken(ctx, t, planId, true)
	}
	answers("under the next policy", sidecar.PlanIdChatGpt, sidecar.PlanIdGrok)

	self.requireNoToken(ctx, t, keep)
	closing.plantSaid(said, userDec10PageQuestion)
	closing.expectPlans(t, self.plans, map[string]int{sidecar.PlanIdChatGpt: 3, sidecar.PlanIdGrok: 3}, sidecar.PlanIdChatGpt, sidecar.PlanIdGrok)
	closing.finish(ctx, t)
}

// The plan's model as a person picks it.
func userDec10PageModel(planId string) string {
	if planId == sidecar.PlanIdGrok {
		return userPlanGrokModel
	}
	return userPlanChatGptModel
}

// Signs the policy after the newest one, as change leaves it, and publishes it at ur.io, whose key origin serves it to the
// page. The phone's app fetches none.
func (self *userDec10Browser) publish(t testing.TB, change func(policy *sidecar.ComputePolicy)) {
	t.Helper()
	policy := *self.signed.Policy
	policy.Version += 1
	change(&policy)
	signed, err := self.plans.fakePolicy.Sign(&policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	self.signed = signed
	self.page.PublishPolicy(t, signed)
}

// Publishes a policy with one plan on or off.
func (self *userDec10Browser) turn(t testing.TB, planId string, on bool) {
	t.Helper()
	self.publish(t, func(policy *sidecar.ComputePolicy) {
		lines := []map[string]any{}
		if err := json.Unmarshal(policy.Plans, &lines); err != nil {
			t.Fatal(err)
		}
		for _, line := range lines {
			if line["id"] == planId {
				line["on"] = on
			}
		}
		raw, err := json.Marshal(lines)
		if err != nil {
			t.Fatal(err)
		}
		policy.Plans = raw
	})
}

// Waits until the page opens a bot on the plan's model, or opens none on it any more.
func (self *userDec10Browser) awaitTaken(ctx context.Context, t testing.TB, planId string, taken bool) {
	t.Helper()
	var reply *sitePageReply
	if err := self.page.await(ctx, func() bool {
		reply = self.page.Request(ctx, t, userDec10PageTab, sidecar.HarnessPageOpAgent, map[string]any{"name": "asks-" + planId, "model": userDec10PageModel(planId)})
		if !reply.Ok {
			return !taken
		}
		opened := struct {
			Harness *sitePageAgent `json:"harness"`
		}{}
		reply.into(t, &opened)
		if opened.Harness == nil {
			t.Fatalf("the page opened no bot: %s", reply.raw)
		}
		self.page.Do(ctx, t, userDec10PageTab, sidecar.HarnessPageOpClose, map[string]any{"agent": opened.Harness.Agent}, nil)
		return taken
	}); err != nil {
		t.Fatalf("under policy %d the page takes %s: want %t, and it answers %s (%v)\n%s", self.signed.Version, planId, taken, reply.raw, err, self.page.diagnosis())
	}
}

// Dana asks bot, which stays open, and its plan's company answers in one call. Returns the answer, which no other has.
func (self *userDec10Browser) answers(ctx context.Context, t testing.TB, bot *sitePageAgent, planId string, when string) string {
	t.Helper()
	api := self.plans.companies.chat
	if planId == sidecar.PlanIdGrok {
		api = self.plans.companies.grok
	}
	answer := fmt.Sprintf("%s By %s, %s.", userDec10PageAnswer, planId, when)
	if err := api.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{answer},
		Usage: computetest.FakeInferenceUsage{InputTokens: 12, OutputTokens: 4}}); err != nil {
		t.Fatal(err)
	}
	called := len(userPlanCalls(t, api))
	self.page.Prompt(ctx, t, userDec10PageTab, bot, userDec10PageQuestion)
	self.page.AwaitSaid(ctx, t, userDec10PageTab, bot, answer)
	showedPlanAnswer("browser", answer, answer)
	self.page.AwaitRest(ctx, t, userDec10PageTab, bot)
	if calls := len(userPlanCalls(t, api)) - called; calls != 1 {
		t.Errorf("the page asked %s in %d calls %s", planId, calls, when)
	}
	return answer
}

// The bot Dana had open on the plan's model gets no answer: it tells her that the model failed and asks what to do, and
// she leaves it. The plan's company hears nothing, of an answer, a list of models or a renewal.
func (self *userDec10Browser) requireStopped(ctx context.Context, t testing.TB, bot *sitePageAgent, planId string, when string) {
	t.Helper()
	api, issuer := self.plans.companies.chat, self.plans.companies.browser
	if planId == sidecar.PlanIdGrok {
		api, issuer = self.plans.companies.grok, self.plans.companies.code
	}
	before := len(api.Requests()) + len(issuer.Requests())
	self.page.Prompt(ctx, t, userDec10PageTab, bot, userDec10PageQuestion)
	var asked *sidecar.HarnessUiRequest
	if err := self.page.await(ctx, func() bool {
		if dialogs := self.page.Dialogs(ctx, t, userDec10PageTab, bot); len(dialogs) != 0 {
			asked = dialogs[0]
		}
		return asked != nil
	}); err != nil {
		t.Fatalf("the page asks Dana nothing of %s %s: %v\n%s", planId, when, err, self.page.diagnosis())
	}
	if asked.Method != sidecar.HarnessUiSelect || !strings.Contains(asked.Title, userDec10PageModel(planId)+" failed") ||
		!slices.Contains(asked.Options, sidecar.HarnessFailureAnotherModel) {
		t.Errorf("the page asks of %s %s: %+v", planId, when, asked)
	}
	t.Logf("the page's %s %s: %s, %s", planId, when, asked.Title, asked.Message)
	self.page.Do(ctx, t, userDec10PageTab, sidecar.HarnessPageOpRespondUi,
		map[string]any{"agent": bot.Agent, "response": map[string]any{"id": asked.Id, "cancelled": true}}, nil)
	self.page.AwaitRest(ctx, t, userDec10PageTab, bot)
	if now := len(api.Requests()) + len(issuer.Requests()); now != before {
		t.Errorf("%d requests reached %s's company %s", now-before, planId, when)
	}
}

// How many windows the page may open to the exits, one for each call to a company at most: Grok's code and its login, an
// answer from each company with the phone on, one from ChatGPT with it off, and after the login lapsed the refused call,
// the renewal and the call again.
const userDec10PageWindowCount = 8

// Sets up the world up to Dana's devices, with neither plan signed in to. The page may open windowCount windows.
func openUserDec10Browser(t testing.TB, closing *caseClose, windowCount int) (*userDec10Browser, context.Context, *sitePageSettings, func(page *sitePage)) {
	t.Helper()
	model, err := computetest.NewScriptedModel(nil)
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	public := newUserPublicNet(t, nil)

	// Both companies and the policy that names them, by the real clock every device here reads.
	clock := &directFixtureClock{}
	signer, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: clock, Seed: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	world := &directComputeWorld{clock: clock, fakePolicy: signer}
	companies := newUserReviewCompanies(t, world)
	policy := signer.NewPolicy(1)
	companies.addPlans(t, world, policy, func(id string) []sidecar.PlanModelFamily {
		return []sidecar.PlanModelFamily{{ModelId: "judge", Family: map[string]string{sidecar.PlanIdGrok: "grok", sidecar.PlanIdChatGpt: "gpt"}[id]}}
	})
	signed, err := signer.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	releaseKey := signer.Keys().Release.PublicKey()

	settings := DefaultUserVariantSettings(userVariantHosted)
	settings.Configure = append(settings.Configure, closing.join, public.configureWorld, func(settings *WorldSettings) { configureComputeLedgerWorld(settings, "") },
		// a page the platform refuses is offline, and keeps no login while it cannot tell which storage its network has
		admitSitePageOrigin)
	// the phone's build carries the same policy
	settings.OpenApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, func(settings *sidecar.SidecarSettings) {
			settings.Plan.SignInOn = true
			settings.Oauth.Seal.SyncInterval = 2 * time.Second
			settings.Attest.FetchBaseUrls = nil
			settings.Attest.SetTestReleaseForTest([]ssh.PublicKey{releaseKey}, false, signed.Document, signed.Signature)
		})
		if err != nil {
			t.Fatalf("open the phone's app: %v", err)
		}
		hearCaseApp(t, app)
		return app
	}
	// the Worker checks the companies' certificates itself, through the exit
	root, err := computetest.FakeTlsRootPem(t.Name()+string(computetest.FakePlanGrok), computetest.FakeTlsServiceOauth(companies.code.Oauth().Issuer()))
	if err != nil {
		t.Fatal(err)
	}
	pageSettings := DefaultSitePageSettings()
	pageSettings.Model, pageSettings.Roots = model, append(sitePublicNetRoots(), root...)
	pageSettings.Release = newSitePageRelease(model, signer, signed, nil)
	pageSettings.Release.PlanSignIn = true
	keep := pageSettings.keepCredentials(settings)

	self := &userDec10Browser{public: public, places: map[string]netip.Addr{}, signed: signed}
	self.userVariantWorld = newUserVariantBase(t, settings)
	ctx, cancel := self.World.StepContext(t.Context(), 8*time.Minute)
	userVariantCleanup(t, cancel)
	compute := attachComputeLedgerWorld(t, self.World)
	public.start(ctx, self.World)
	userVariantCleanup(t, public.close)
	public.expectWindowEnds(closing, windowCount)
	if err := compute.Start(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	self.SignUp(ctx, t)
	self.OpenDevices(ctx, t)
	core := self.Phone.app.Core()
	awaitUserPlanVault(ctx, t, "phone", core, makeUserPlanVault(ctx, t, core, self.Network.MemberId()))

	// The phone reaches the companies from its own address, the page through a volunteer's exit alone.
	self.plans = &userPlanWorld{directComputeWorld: world, companies: companies, hosts: map[string]netip.AddrPort{}}
	for index, host := range []string{"auth.chatgpt.plan.example", "api.chatgpt.plan.example", "auth.grok.plan.example", "api.grok.plan.example"} {
		dial := func(ctx context.Context) (net.Conn, error) {
			return companies.browser.DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
		}
		conn, err := dial(ctx)
		if err != nil {
			t.Fatal(err)
		}
		self.plans.hosts[host] = netip.MustParseAddrPort(conn.RemoteAddr().String())
		conn.Close()
		self.places[host] = netip.AddrFrom4([4]byte{203, 0, 113, byte(130 + index)})
		public.serve(host, self.places[host], dial)
	}
	leaf := &userPlanLeaf{hosts: self.plans.hosts, device: self.plans.newExit(userVariantPhone, ""), exits: map[string]*userPlanExit{}}
	if err := core.InstallServiceEgressDialerForTest(leaf, companies.browser.RootCAs()); err != nil {
		t.Fatal(err)
	}
	return self, ctx, pageSettings, keep
}

// Dana signs in at ur.io and admits the browser on her laptop.
func (self *userDec10Browser) openPage(ctx context.Context, t testing.TB, settings *sitePageSettings) {
	t.Helper()
	self.page = newSitePage(ctx, t, self.userVariantWorld, settings)
	self.page.Open(ctx, t, userDec10PageTab)
	self.page.SignIn(ctx, t, self.mailbox.address, self.mailbox.password)
	self.page.Enroll(ctx, t, userDec10PageTab)
	self.page.ApproveOn(ctx, t, userDec10PageTab, self.Laptop)
}

// Dana's plans as the page shows them, once it can.
func (self *userDec10Browser) shown(ctx context.Context, t testing.TB) *userDec10PagePlans {
	t.Helper()
	var reply *sitePageReply
	if err := self.page.await(ctx, func() bool {
		reply = self.page.Request(ctx, t, userDec10PageTab, "plan_list", nil)
		return reply.Ok
	}); err != nil {
		t.Fatalf("the page shows no plans: %v %s\n%s", err, reply.raw, self.page.diagnosis())
	}
	shown := &userDec10PagePlans{}
	reply.into(t, shown)
	if shown.Notice != sidecar.PlanGrokNotice || !strings.Contains(shown.DeviceRefusal, "a page opens no connection of its own") {
		t.Fatalf("the page shows its plans with %q and %q", shown.Notice, shown.DeviceRefusal)
	}
	return shown
}

// Waits until the page shows exactly these plans, each ready and leaving by URnetwork.
func (self *userDec10Browser) awaitPlans(ctx context.Context, t testing.TB, planIds ...string) {
	t.Helper()
	var shown *userDec10PagePlans
	if err := self.page.await(ctx, func() bool {
		shown = self.shown(ctx, t)
		ready := 0
		for _, plan := range shown.Plans {
			if plan.State == string(sidecar.ConnectionStateActive) && !plan.Waiting && slices.Contains(planIds, plan.Id) {
				ready += 1
			}
		}
		return ready == len(planIds) && len(shown.Plans) == ready
	}); err != nil {
		t.Fatalf("the page shows %+v, not %v: %v\n%s", shown.Plans, planIds, err, self.page.diagnosis())
	}
	for _, plan := range shown.Plans {
		if plan.Exit != string(sidecar.ModelEgressAuto) {
			t.Errorf("the page's %s leaves by %q", plan.Id, plan.Exit)
		}
	}
}

// The page starts no ChatGPT sign-in, whatever it asks, and no Grok one before Dana accepted the notice it shows. No
// answer carries an address to go to, and the companies hear nothing.
func (self *userDec10Browser) requireRefused(ctx context.Context, t testing.TB) {
	t.Helper()
	before := userDec10Signins(self.plans)
	for _, asked := range []struct {
		operation string
		fields    map[string]any
	}{
		{operation: "plan_device_code", fields: map[string]any{"plan": sidecar.PlanIdChatGpt, "confirmed": true, "notice": sidecar.PlanGrokNotice}},
		{operation: "plan_browser", fields: map[string]any{"plan": sidecar.PlanIdChatGpt, "confirmed": true}},
		{operation: "plan_redirect", fields: map[string]any{"plan": sidecar.PlanIdChatGpt, "confirmed": true}},
		{operation: "plan_device_code", fields: map[string]any{"plan": sidecar.PlanIdGrok, "confirmed": true}},
		{operation: "plan_device_code", fields: map[string]any{"plan": sidecar.PlanIdGrok, "notice": sidecar.PlanGrokNotice}},
	} {
		reply := self.page.Request(ctx, t, userDec10PageTab, asked.operation, asked.fields)
		answer := map[string]json.RawMessage{}
		reply.into(t, &answer)
		if reply.Ok || reply.Code == "" || answer["url"] != nil || answer["user_code"] != nil || answer["handle"] != nil {
			t.Errorf("the page asked %s %v and was answered %s", asked.operation, asked.fields, reply.raw)
		}
	}
	if now := userDec10Signins(self.plans); now != before {
		t.Errorf("the page's refused sign-ins sent the companies %d requests", now-before)
	}
}

// Dana asks the plan's model on the page and is answered, in count calls that a volunteer's exit carried.
func (self *userDec10Browser) ask(ctx context.Context, t testing.TB, when string, planId string, count int) {
	t.Helper()
	api, model := self.plans.companies.chat, userPlanChatGptModel
	if planId == sidecar.PlanIdGrok {
		api, model = self.plans.companies.grok, userPlanGrokModel
	}
	if err := api.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{userDec10PageAnswer},
		Usage: computetest.FakeInferenceUsage{InputTokens: 12, OutputTokens: 4}}); err != nil {
		t.Fatal(err)
	}
	called, dialed := len(userPlanCalls(t, api)), self.dials("api."+planId+".plan.example")
	bot := self.page.openAgent(ctx, t, userDec10PageTab, map[string]any{"name": when + "-" + planId, "model": model})
	self.page.Prompt(ctx, t, userDec10PageTab, bot, userDec10PageQuestion)
	self.page.AwaitSaid(ctx, t, userDec10PageTab, bot, userDec10PageAnswer)
	showedPlanAnswer("browser", userDec10PageAnswer, userDec10PageAnswer)
	self.page.AwaitRest(ctx, t, userDec10PageTab, bot)
	if calls := len(userPlanCalls(t, api)) - called; calls != count {
		t.Errorf("the page asked %s %s in %d calls, not %d", planId, when, calls, count)
	}
	if self.dials("api."+planId+".plan.example") <= dialed {
		t.Errorf("no exit carried the page's %s call %s", planId, when)
	}
	self.page.Do(ctx, t, userDec10PageTab, sidecar.HarnessPageOpClose, map[string]any{"agent": bot.Agent}, nil)
}

// How often an exit reached host for a device.
func (self *userDec10Browser) dials(host string) int {
	count := 0
	for _, dial := range self.public.siteDials() {
		if dial.Served && dial.Address.Addr() == self.places[host] {
			count += 1
		}
	}
	return count
}

// The page was told nothing it could sign in with, by URnetwork or by a company, and its browser kept to the origins its
// policy names.
func (self *userDec10Browser) requireNoToken(ctx context.Context, t testing.TB, keep func(page *sitePage)) {
	t.Helper()
	keep(self.page)
	func() {
		self.page.stateLock.Lock()
		defer self.page.stateLock.Unlock()
		tokens := self.plans.tokens()
		if len(tokens) < 2 {
			t.Fatalf("the scan has %d credentials to look for", len(tokens))
		}
		for _, message := range self.page.shown {
			for _, token := range tokens {
				if bytes.Contains(message, token) {
					t.Errorf("the page was told a company's token: %.300s", message)
				}
			}
		}
	}()
	if told := self.page.RequireNoKey(ctx, t); told == 0 {
		t.Error("the page was told nothing at all")
	}
}
