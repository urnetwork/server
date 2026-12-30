//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The two issuer modes, private TLS listener and signed catalog used by
// the hosted delivery-review tests. No public account or service is used.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The issuers share only their synthetic listener and roots.
type userReviewCompanies struct {
	code, browser *computetest.FakePlanIssuer
	grok, chat    *computetest.FakePlanApi
	name          string
	// what the signed definition says of every model of OpenAI's, whose list gives a name alone
	chatDefaults sidecar.PlanModelDefaults
	// the efforts it names where the case gives its models none; nil for the first model's own
	chatEfforts []string
}

// Authorize exactly two signed models. The additional invisible row has
// no evidence and must never be used by the reviewer.
func newUserReviewCompanies(t testing.TB, world *directComputeWorld) *userReviewCompanies {
	t.Helper()
	return newUserPlanCompanies(t, world, func(computetest.FakePlanKind) []computetest.FakePlanModel {
		return []computetest.FakePlanModel{
			{Id: "judge", Visible: true, ContextWindow: 65536},
			{Id: "withdrawn", Visible: false, ContextWindow: 65536},
		}
	})
}

// The two companies, each listing models to the one person both know.
func newUserPlanCompanies(t testing.TB, world *directComputeWorld, models func(computetest.FakePlanKind) []computetest.FakePlanModel) *userReviewCompanies {
	t.Helper()
	people := &userReviewCompanies{name: "review-person"}
	// a company takes a request as long as the windows it sells, not one of an issuer's forms
	settings := computetest.DefaultFakePlanIssuerSettings()
	settings.BodyMaxByteCount = 4 * 1024 * 1024
	issuer := func(kind computetest.FakePlanKind, beside *computetest.FakePlanIssuer) (*computetest.FakePlanIssuer, *computetest.FakePlanApi) {
		t.Helper()
		company, err := computetest.NewFakePlanIssuer(&computetest.FakePlanIssuerArgs{Kind: kind, Settings: settings, Clock: world.clock, Seed: t.Name() + string(kind), Beside: beside})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(company.Close)
		if err := company.AddPerson(people.name); err != nil {
			t.Fatal(err)
		}
		api, err := computetest.NewFakePlanApi(&computetest.FakePlanApiArgs{Issuer: company, Models: models(kind)})
		if err != nil {
			t.Fatal(err)
		}
		return company, api
	}
	people.code, people.grok = issuer(computetest.FakePlanGrok, nil)
	people.browser, people.chat = issuer(computetest.FakePlanChatGpt, people.code)
	people.chatDefaults = userPlanChatDefaults(models(computetest.FakePlanChatGpt))
	return people
}

// What holds for all the models the person is offered: the least window, and the efforts of the first of them.
func userPlanChatDefaults(models []computetest.FakePlanModel) sidecar.PlanModelDefaults {
	defaults := sidecar.PlanModelDefaults{ContextWindow: 65536, MaxOutput: 4096}
	offered := slices.DeleteFunc(slices.Clone(models), func(model computetest.FakePlanModel) bool { return !model.Visible })
	for index, model := range offered {
		if index == 0 || model.ContextWindow < defaults.ContextWindow {
			defaults.ContextWindow = model.ContextWindow
		}
	}
	if 0 < len(offered) {
		for _, effort := range offered[0].Efforts {
			defaults.Efforts = append(defaults.Efforts, sidecar.InferEffort(effort))
		}
	}
	return defaults
}

// Give each issuer its own disclosure and exact case-sensitive maker
// entry. Only fixture DNS names appear on the signed line.
func (self *userReviewCompanies) install(t testing.TB, world *directComputeWorld, extra bool) {
	t.Helper()
	policy := world.fakePolicy.NewPolicy(1)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
	self.addPlans(t, world, policy, func(id string) []sidecar.PlanModelFamily {
		return []sidecar.PlanModelFamily{{ModelId: "judge", Family: map[string]string{sidecar.PlanIdGrok: "grok", sidecar.PlanIdChatGpt: "gpt"}[id]}}
	})
	tee := policy.Provider(userTeeProvider)
	if tee == nil || len(tee.Models) != 1 || tee.Models[0].Model != "testmodel" {
		t.Fatal("missing synthetic TEE model")
	}
	tee.Models[0].Family = "qwen"
	if extra {
		for _, family := range []string{"gemma", "kimi", "glm"} {
			tee.Models = append(tee.Models, &sidecar.ComputePolicyModel{Model: family, Family: family, ProviderModelId: sidecar.NewId().String()})
		}
	}
	publishUserPlanPolicy(t, world, policy)
}

// Signs policy as the world's own, for every device enrolled from now on.
func publishUserPlanPolicy(t testing.TB, world *directComputeWorld, policy *sidecar.ComputePolicy) {
	t.Helper()
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	world.policy = signed
	world.tickets.Publish(signed)
}

// Puts both plans on policy, each with its disclosure and what families gives
// as the makers of its models.
func (self *userReviewCompanies) addPlans(t testing.TB, world *directComputeWorld, policy *sidecar.ComputePolicy, families func(id string) []sidecar.PlanModelFamily) {
	t.Helper()
	lines := []map[string]any{}
	for _, id := range []string{sidecar.PlanIdGrok, sidecar.PlanIdChatGpt} {
		name := "Grok"
		signin := map[string]any{"kind": "device_code", "client_id": self.code.DeviceClientId(), "name_hint": "URnetwork", "referrer": "urnetwork-test",
			"scopes": []string{"openid", "profile", "email", "offline_access", "fixture_plan"}, "plan_scope": "fixture_plan"}
		renewal := map[string]any{"kind": "strict", "grace_seconds": 0}
		if id == sidecar.PlanIdChatGpt {
			name = "ChatGPT"
			signin = map[string]any{"kind": "browser", "client_id": computetest.FakePlanDynamicClient, "name_hint": "URnetwork", "register_at_first_use": true, "pkce": "S256",
				"scopes": []string{"openid", "email", "offline_access", "fixture_plan"}, "plan_scope": "fixture_plan", "resource": self.browser.Resource()}
			renewal["access_token_seconds"] = 3600
		}
		disclosure := world.fakePolicy.Disclosure(sidecar.PlanDisclosureId(id), 1, time.UnixMilli(policy.Disclosures[0].SinceMs))
		disclosure.Locales[0].Summary = name + " receives the synthetic task, answer and evidence."
		policy.Disclosures = append(policy.Disclosures, disclosure)
		line := map[string]any{
			"id": id, "name": name, "on": true, "signin": signin, "renewal": renewal, "disclosure": sidecar.PlanDisclosureId(id),
			"hosts":          map[string]string{"issuer": "https://auth." + id + ".plan.example", "api": "https://api." + id + ".plan.example"},
			"api":            map[string]any{"responses": map[string]string{"method": "POST", "path": "/v1/responses"}, "models": map[string]string{"method": "GET", "path": "/v1/models"}, "store": false, "stream": true},
			"errors":         map[string]any{"limit": []string{"plan_limit"}, "not_allowed": []string{"plan_not_allowed"}, "revoked": []string{"refresh_token_reused"}},
			"model_families": families(id),
		}
		if id == sidecar.PlanIdChatGpt {
			// its list names no windows and no efforts
			defaults := self.chatDefaults
			if 0 < len(self.chatEfforts) {
				defaults.Efforts = nil
				for _, effort := range self.chatEfforts {
					defaults.Efforts = append(defaults.Efforts, sidecar.InferEffort(effort))
				}
			}
			line["model_defaults"] = defaults
		}
		lines = append(lines, line)
	}
	raw, err := json.Marshal(lines)
	if err != nil {
		t.Fatal(err)
	}
	if definitions, err := sidecar.ParsePlanDefinitions(raw, policy.Version, nil); err != nil || len(definitions.List()) != 2 {
		t.Fatalf("private plans: %v", err)
	}
	policy.Plans = raw
}

// Preserve the provider's verified base row and add three named synthetic
// rows with the identical reviewed price. No extra model is invoked here.
func publishUserReviewFamilies(t testing.TB, ctx context.Context, world *directComputeWorld) {
	t.Helper()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, world.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("fixture catalog: %v", err)
	}
	version := versions[0]
	provider := world.policy.Policy.Provider(userTeeProvider)
	if provider == nil || len(provider.Models) != 4 {
		t.Fatal("missing maker evidence")
	}
	for _, row := range provider.Models[1:] {
		version.Answer.Models = append(version.Answer.Models, &protocol.InferCatalogModel{
			Provider: provider.Id, Model: row.Model, ProviderModelId: row.ProviderModelId,
			Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE, Label: string(provider.Label),
			ServingCodeUnmeasured: provider.Label == sidecar.ComputeLabelAp,
			Efforts:               []string{"off"}, DefaultEffort: "off", ContextWindow: 65536, MaxOutput: 4096, Tools: true, Modalities: []string{"text"},
			InputNanoUsdPerMillion: 2_125_000_000, OutputNanoUsdPerMillion: 2_621_093_750,
		})
	}
	version.Version++
	version.PublishedTime = world.clock.Now()
	version.Answer.Version = version.Version
	version.Answer.PublishedMs = version.PublishedTime.UnixMilli()
	if err := store.Publish(ctx, version); err != nil {
		t.Fatal(err)
	}
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	world.awaitBroker(ctx)
}

// Grant only the synthetic individuals' exact plan disclosures. These do
// not approve review, grant a prompt or satisfy a Team's policy.
func (self *userReviewCompanies) connect(t testing.TB, ctx context.Context, device *sidecar.EnrolledDirectInferTest, core *sidecar.Sidecar) {
	t.Helper()
	signin, err := device.ReviewPlansForTest(self.browser)
	if err != nil {
		t.Fatal(err)
	}
	check, err := core.PlanDisclosureCheck()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{sidecar.PlanIdGrok, sidecar.PlanIdChatGpt} {
		if err := check.RequireConnect(ctx, id, "en"); err == nil {
			t.Fatal("fresh account already covered")
		}
		if err := core.AckComputeDisclosure(ctx, &sidecar.ComputeDisclosureAckArgs{Origin: sidecar.SidecarActConfirmed, Id: sidecar.PlanDisclosureId(id), Version: 1}); err != nil {
			t.Fatal(err)
		}
		if err := check.RequireConnect(ctx, id, "en"); err != nil {
			t.Fatal(err)
		}
	}
	code, err := signin.BeginDeviceCode(ctx, &sidecar.PlanSigninArgs{Origin: sidecar.SidecarActConfirmed, PlanId: sidecar.PlanIdGrok, NoticeAccepted: true})
	if err != nil {
		t.Fatal(err)
	}
	defer code.Close()
	client := self.code.HttpClient()
	defer client.CloseIdleConnections()
	approval, err := client.PostForm(code.VerificationUri(), url.Values{"user_code": {code.UserCode()}, "person": {self.name}, "decision": {"approve"}})
	if err != nil {
		t.Fatal("fixture device decision failed")
	}
	approval.Body.Close()
	if approval.StatusCode != http.StatusNoContent {
		t.Fatal("unexpected private device response")
	}
	if result, err := code.Wait(ctx); err != nil || result == nil || result.How != sidecar.PlanSigninNew {
		t.Fatalf("synthetic device sign-in: %v", err)
	}
	self.signInBrowser(t, ctx, signin)
}

// Signs the person in to ChatGPT on the device of signin, whose disclosure they took, by the company's page in a browser there.
func (self *userReviewCompanies) signInBrowser(t testing.TB, ctx context.Context, signin *sidecar.PlanSignin) {
	t.Helper()
	browser, err := signin.BeginBrowser(ctx, &sidecar.PlanSigninArgs{Origin: sidecar.SidecarActConfirmed, PlanId: sidecar.PlanIdChatGpt})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	target := browser.Loopback().Address()
	if !target.Addr().IsLoopback() {
		t.Fatal("browser fixture requires a loopback callback")
	}
	redirect, err := self.browser.SignIn(ctx, browser.AuthorizationUrl(), &computetest.FakeOauthConsent{User: self.name})
	if err != nil || redirect.Code == "" {
		t.Fatal("synthetic browser consent failed")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, redirect.Url, nil)
	if err != nil || request.URL.Host != target.String() || request.URL.Scheme != "http" || request.URL.User != nil {
		t.Fatal("unexpected browser return address")
	}
	callback := &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer callback.CloseIdleConnections()
	answer, err := callback.Do(request)
	if err != nil {
		t.Fatal("synthetic local callback failed")
	}
	answer.Body.Close()
	if result, err := browser.Wait(ctx); err != nil || result == nil || result.How != sidecar.PlanSigninNew {
		t.Fatalf("synthetic browser sign-in: %v", err)
	}
}

// Only the signed synthetic service is reachable. The member, model
// settings, labels, authorization and fresh catalog checks remain active.
func userReviewDevice(t testing.TB, ctx context.Context, world *directComputeWorld, core *sidecar.Sidecar, companies *userReviewCompanies, path sidecar.InferRemotePath) *sidecar.EnrolledDirectInferTest {
	t.Helper()
	policy, err := world.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{Release: world.policy, Sources: []sidecar.ComputePolicySource{world.tickets}})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	device, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
		Device: core, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: world.apiClient(), Egress: &directFixtureEgress{provider: world.provider, exitId: sidecar.NewId()},
		ProviderRoots: world.provider.RootCAs(), Marks: directFixtureMarks{device: core}, TeePath: path,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := device.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	companies.connect(t, ctx, device, core)
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	return device
}

// Count only application requests. A catalog GET cannot count as a review.
func userReviewRequests(t testing.TB, api *computetest.FakePlanApi) int {
	t.Helper()
	count := 0
	for _, request := range api.Requests() {
		if !request.Peer.Addr().IsLoopback() {
			t.Fatal("unexpected plan endpoint")
		}
		if request.Method == http.MethodGet && request.Path == "/v1/models" {
			continue
		}
		if request.Method != http.MethodPost || request.Path != "/v1/responses" || request.BodyTruncated {
			t.Fatal("unexpected plan operation")
		}
		count++
	}
	return count
}

// The compute world whose vault host takes the format this release's member
// vaults are created in, which the shared direct world leaves off. configure
// adds a case's own settings.
func runUserReviewCompute(t *testing.T, run func(context.Context, *directComputeWorld), configure ...func(*WorldSettings)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		configureComputeLedgerWorld(settings, "")
		for _, add := range configure {
			add(settings)
		}
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer world.Close()
		if err := world.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		run(ctx, newDirectComputeWorld(t, ctx, world))
	})
}

// Verify the full TEE and plan mix through the device's public picker and
// the independent program quote. A personal login remains private, even
// when its maker is known to the delivery reviewer.
//
// Dana meets it on her desktop. She opens her agent in the app, a Qwen worker
// with a Grok mentor, and reads each reviewer sheet in the terminal before
// she answers it.
func runUserReviewFamilies(t *testing.T, closing *caseClose, directory string, qualification *userReviewQualification) {
	t.Helper()
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		tees := map[string]string{"qwen": userPolicyTee, "gemma": "chutes-gemma-off", "kimi": "chutes-kimi-off", "glm": "chutes-glm-off"}
		useUserReviewStrengths(t, "tee", tees)
		companies := newUserReviewCompanies(t, world)
		companies.install(t, world, true)
		path := installBotHiringTee(t, ctx, world)
		publishUserReviewBudget(t, ctx, world)
		world.awaitBroker(ctx)
		publishUserReviewFamilies(t, ctx, world)
		team, ana, cleo := newUserModelPolicyTeam(t, ctx, world)
		world.ledger.allowNetwork(sidecar.Id(team.NetworkId))
		core := cleo.Sidecar()
		userReviewDevice(t, ctx, world, core, companies, path)
		const mentor = "grok-judge-off"
		spec := sidecar.HarnessAgentSpec{Name: "review-writer", Model: userPolicyTee, Mentor: mentor, MentorLabelAcknowledged: true,
			Profile: sidecar.HarnessProfileLocal, Instructions: "Check the synthetic inventory.", Tools: []string{"read"}}
		program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Trusted: true, Entry: spec.Name, Name: "private-inventory",
			Description: "Check the private inventory.", Agents: []sidecar.ProgramAgent{{Role: "Writer", Spec: spec}}}
		view, err := core.InferModels(ctx, &sidecar.InferModelsFilter{Task: string(sidecar.PickerChat), All: true}, nil)
		if err != nil || view == nil || view.Picker == nil {
			t.Fatalf("picker: %v", err)
		}
		seen := map[string]bool{}
		for _, row := range view.Picker.Rows {
			if row == nil || row.Worker == nil || row.Mentor != nil || row.WholeTask || row.Disabled != "" || row.Worker.Unavailable != "" || row.Tag.Disabled || row.Tag.Task != sidecar.PickerChat {
				continue
			}
			model := row.Worker
			switch model.Name {
			case mentor, "chatgpt-judge-off":
				if model.Signed || model.Kind != sidecar.InferCatalogKindPlan || model.Label != sidecar.ComputeLabelNone || model.Family != "" {
					t.Fatal("private plan witness became an ordinary public grant")
				}
			case userPolicyTee, "chutes-gemma-off", "chutes-kimi-off", "chutes-glm-off":
				if !model.Signed || model.Kind != sidecar.InferCatalogKindTee || model.Label != sidecar.ComputeLabelAp {
					t.Fatal("TEE row lost its signed label")
				}
			default:
				if strings.Contains(model.Name, "withdrawn") {
					t.Fatal("private hidden model available")
				}
				continue
			}
			seen[model.Name] = true
		}
		if len(seen) != 6 {
			var rows []string
			for _, row := range view.Picker.Rows {
				if row != nil && row.Worker != nil {
					rows = append(rows, fmt.Sprintf("%s (%s %q %q %q)", row.Id, row.Worker.Kind, row.Disabled, row.Worker.Unavailable, row.Tag.Status))
				}
			}
			t.Fatalf("the member can choose from %d of the 6 fixture models: %s; remote models: %q", len(seen), strings.Join(rows, ", "), view.RemoteUnavailable)
		}
		inspect := func(want, choice string, same bool) {
			t.Helper()
			cards, err := core.ProgramReviewers(ctx, program, sidecar.Id{})
			card := cards[spec.Name]
			if err != nil || len(cards) != 1 || card.Model != want || card.Choice != choice || card.SameFamily != same || card.Label != string(sidecar.ComputeLabelAp) || card.WorstCaseNanoUsd != 150_000_000 {
				t.Fatalf("expected exact %s reviewer %s, got %+v: %v", choice, want, card, err)
			}
			body := &sidecar.ProgramStandingApproval{Agents: []*sidecar.ProgramStandingAgent{{Name: spec.Name, Model: userPolicyTee, Label: string(sidecar.ComputeLabelAp), Reviewer: card}}}
			text := strings.Join(body.Lines(), "\n")
			if !strings.Contains(text, want) || strings.Contains(text, irevSameFamily) != (same && choice == "auto") {
				t.Fatal("missing selection or Auto fallback on approval")
			}
		}
		checkUserReviewStrengths(t, view.Picker, sidecar.PickerChat, tees)
		best := tees["glm"]
		inspect(best, "auto", false)
		program.Agents[0].Spec.Task = string(sidecar.PickerHardBug)
		inspect(tees["kimi"], "auto", false)
		program.Agents[0].Spec.Task = ""
		program.Agents[0].Spec.Reviewer = &sidecar.HarnessReviewer{On: true, Model: userPolicyTee}
		inspect(userPolicyTee, "named", true)
		program.Agents[0].Spec.Reviewer = nil

		desk := newUserReviewTerminal(t, ctx, directory, "families", core)
		const name, held = "april-inventory", irevTeeCost
		if _, err := beginUserChat(ctx, t, desk.view, fmt.Sprintf(`{"name":%q,"model":%q,"mentor":%q,"mentor_label_acknowledged":true}`, name, userPolicyTee, mentor)); err != nil {
			t.Fatalf("open Dana's agent with its mentor: %v", err)
		}
		everything := append([]string{mentor, "chatgpt-judge-off", userPolicyTee}, irevTeeOthers...)
		desk.models(t, ctx, everything, nil)
		qualification.checkpoint(t, world.World)
		sheets := desk.reviewer(t, ctx, name, "auto", best, "", held, "n")
		if _, chosen := desk.reviewers(t).Agents[name]; chosen {
			t.Fatal("a declined sheet changed the reviewer")
		}
		sheets += desk.reviewer(t, ctx, name, "auto", best, "", held, "y")
		if choice := desk.reviewers(t).Agents[name]; !choice.On || choice.Model != "auto" {
			t.Fatalf("the reviewer Dana turned on is not Auto: %+v", choice)
		}
		saveUserModelPolicy(t, ctx, team, ana, sidecar.ComputeLabelNone, userTeeProvider, sidecar.PlanIdGrok)
		allow := []string{userPolicyTee, mentor}
		if _, err := core.InferSetModels(ctx, &sidecar.InferModelsChange{Allow: &allow}); err != nil {
			t.Fatal(err)
		}
		inspect(userPolicyTee, "auto", true)
		desk.models(t, ctx, allow, everything)
		qualification.checkpoint(t, world.World)
		sheets += desk.reviewer(t, ctx, name, "auto", userPolicyTee, irevSameFamily+". ", held, "y")
		program.Agents[0].Spec.Reviewer = &sidecar.HarnessReviewer{On: true, Model: userPolicyTee}
		inspect(userPolicyTee, "named", true)
		sheets += desk.reviewer(t, ctx, name, userPolicyTee, "", "", held, "y")
		if choice := desk.reviewers(t).Agents[name]; !choice.On || choice.Model != userPolicyTee {
			t.Fatalf("the reviewer Dana named was not kept: %+v", choice)
		}
		if path.invokes.Load() != 0 || userReviewRequests(t, companies.chat) != 0 || userReviewRequests(t, companies.grok) != 0 {
			t.Fatal("a setup quote invoked a model")
		}
		sayUserReview(irevDesktop, irevSheets, sheets, name, best, irevSameFamily)
		closing.Plant(closing.currentCapture(), "an agent's name", name)
		closing.finish(ctx, t)
	}, closing.join)
}

// Admit the worker once on each run. The second run has the extra
// synthetic evidence for its TEE reviewer. Match the admitted run on
// every call before passing it to the existing evidence fixture.
type userReviewTeeChecks struct {
	core          *sidecar.Sidecar
	first, second *userBot8ScriptedTeePath
	run           sidecar.Id
	actor         sidecar.Id
	taint         bool
}

// Check the original enrolled run before each synthetic TEE response.
func (self *userReviewTeeChecks) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	request := call.Request
	if request == nil || request.RunId == nil || *request.RunId != self.run || request.AgentId == nil || *request.AgentId != self.actor || self.core.RunTainted(self.run) != self.taint {
		return errors.New("review dispatch lost its active agent, run or taint")
	}
	if self.taint {
		return self.second.Infer(ctx, call, emit)
	}
	return self.first.Infer(ctx, call, emit)
}

// A direct chat with the chosen model is not an unattended agent. No
// review is offered or invoked, even with unattended review enabled.
func checkUserReviewChat(ctx context.Context, t testing.TB, stack *userBot7Stack) {
	t.Helper()
	router, err := stack.app.Core().InferRouter()
	if err != nil {
		t.Fatal(err)
	}
	const question = "Name the total."
	const response = "The total is 42."
	start := len(stack.model.Calls())
	if err := stack.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevWorker, UserText: question}, Text: []string{response}, Usage: &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}}); err != nil {
		t.Fatal(err)
	}
	messages := []*sidecar.InferMessage{{Role: sidecar.InferRoleUser, Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: question}}}}
	events, err := router.Infer(ctx, &sidecar.InferRequest{Model: irevWorker, Messages: messages})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	ended := false
	for event := range events {
		switch event.Kind {
		case sidecar.InferEventText:
			out.WriteString(event.Text)
		case sidecar.InferEventEnd:
			ended = true
		case sidecar.InferEventError:
			t.Fatal(event.Error)
		}
	}
	calls := stack.model.Calls()[start:]
	if !ended || out.String() != response || len(calls) != 1 || calls[0].Name != irevWorker || calls[0].Err != nil || stack.model.Remaining() != 0 {
		t.Fatal("chat took an extra model turn")
	}
}
