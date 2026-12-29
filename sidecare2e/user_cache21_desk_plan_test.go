//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Dana's ChatGPT plan for the CACHE cases: the one route this build has that speaks Responses. A private issuer signs
// her in and its API keeps a prompt cache of its own, which bills top-level instructions uncached as GPT-6.2 does.
package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	cache21DeskPlanModel  = "gpt-6.2"
	cache21DeskPlanLow    = "chatgpt-" + cache21DeskPlanModel + "-low"
	cache21DeskPlanHigh   = "chatgpt-" + cache21DeskPlanModel + "-high"
	cache21DeskPlanPerson = "dana"
	cache21DeskPlanWindow = 272_000
)

// The efforts that the plan's model takes, its default first.
var cache21DeskPlanEfforts = []string{"low", "high"}

// The plan's issuer, its Responses API and that API's cache.
type cache21DeskPlan struct {
	issuer *computetest.FakePlanIssuer
	api    *computetest.FakePlanApi
	cache  *computetest.FakePrefixCache
}

// Starts the issuer and adds the plan to the world's signed policy, before any device reads it.
func newCache21DeskPlan(t testing.TB, world *directComputeWorld) *cache21DeskPlan {
	t.Helper()
	settings := computetest.DefaultFakePrefixCacheSettings(computetest.FakePrefixCacheResponses)
	settings.InstructionsUncached = true
	cache, err := computetest.NewFakePrefixCache(settings, world.clock)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := computetest.NewFakePlanIssuer(&computetest.FakePlanIssuerArgs{Kind: computetest.FakePlanChatGpt, Clock: world.clock, Seed: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(issuer.Close)
	if err := issuer.AddPerson(cache21DeskPlanPerson); err != nil {
		t.Fatal(err)
	}
	api, err := computetest.NewFakePlanApi(&computetest.FakePlanApiArgs{Issuer: issuer, Cache: cache, Models: []computetest.FakePlanModel{
		{Id: cache21DeskPlanModel, Visible: true, ContextWindow: cache21DeskPlanWindow, Efforts: cache21DeskPlanEfforts},
	}})
	if err != nil {
		t.Fatal(err)
	}
	self := &cache21DeskPlan{issuer: issuer, api: api, cache: cache}
	policy := world.fakePolicy.NewPolicy(1)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
	const id = sidecar.PlanIdChatGpt
	disclosure := world.fakePolicy.Disclosure(sidecar.PlanDisclosureId(id), 1, time.UnixMilli(policy.Disclosures[0].SinceMs))
	disclosure.Locales[0].Summary = "ChatGPT receives the synthetic conversation."
	policy.Disclosures = append(policy.Disclosures, disclosure)
	policy.Plans, err = json.Marshal([]map[string]any{{
		"id": id, "name": "ChatGPT", "on": true, "disclosure": sidecar.PlanDisclosureId(id),
		"signin": map[string]any{"kind": "browser", "client_id": computetest.FakePlanDynamicClient, "name_hint": "URnetwork",
			"register_at_first_use": true, "pkce": "S256", "scopes": []string{"openid", "email", "offline_access", "fixture_plan"},
			"plan_scope": "fixture_plan", "resource": issuer.Resource()},
		"renewal": map[string]any{"kind": "strict", "grace_seconds": 0, "access_token_seconds": 3600},
		"hosts":   map[string]string{"issuer": "https://auth." + id + ".plan.example", "api": "https://api." + id + ".plan.example"},
		"api": map[string]any{"responses": map[string]string{"method": "POST", "path": "/v1/responses"},
			"models": map[string]string{"method": "GET", "path": "/v1/models"}, "store": false, "stream": true},
		"errors":         map[string]any{"limit": []string{"plan_limit"}, "not_allowed": []string{"plan_not_allowed"}, "revoked": []string{"refresh_token_reused"}},
		"model_families": []sidecar.PlanModelFamily{{ModelId: cache21DeskPlanModel, Family: "gpt"}},
		// the company's own list has no efforts, so the policy says which its models take (DESIGN-COMPUTE 30.7)
		"model_defaults": map[string]any{"context_window": cache21DeskPlanWindow, "max_output": 4096, "efforts": cache21DeskPlanEfforts},
	}})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	world.policy = signed
	world.tickets.Publish(signed)
	return self
}

// Dana reads and accepts the plan's terms, then signs in from her browser.
func (self *cache21DeskPlan) connect(ctx context.Context, t testing.TB, caller *directComputeCaller) {
	t.Helper()
	core := caller.device.Sidecar()
	signin, err := caller.ReviewPlansForTest(self.issuer)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.AckComputeDisclosure(ctx, &sidecar.ComputeDisclosureAckArgs{
		Origin: sidecar.SidecarActConfirmed, Id: sidecar.PlanDisclosureId(sidecar.PlanIdChatGpt), Version: 1}); err != nil {
		t.Fatalf("accept the plan's terms: %v", err)
	}
	browser, err := signin.BeginBrowser(ctx, &sidecar.PlanSigninArgs{Origin: sidecar.SidecarActConfirmed, PlanId: sidecar.PlanIdChatGpt})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	target := browser.Loopback().Address()
	redirect, err := self.issuer.SignIn(ctx, browser.AuthorizationUrl(), &computetest.FakeOauthConsent{User: cache21DeskPlanPerson})
	if err != nil || redirect.Code == "" || !target.Addr().IsLoopback() {
		t.Fatalf("Dana's consent in the browser: %v", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, redirect.Url, nil)
	if err != nil || request.URL.Host != target.String() || request.URL.Scheme != "http" || request.URL.User != nil {
		t.Fatal("the browser returned somewhere other than her device")
	}
	callback := &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer callback.CloseIdleConnections()
	answer, err := callback.Do(request)
	if err != nil {
		t.Fatalf("return to her device: %v", err)
	}
	answer.Body.Close()
	if result, err := browser.Wait(ctx); err != nil || result == nil || result.How != sidecar.PlanSigninNew {
		t.Fatalf("sign in to the plan: %v", err)
	}
}

// The plan as a route a run takes.
func (self *cache21DeskPlan) route() *cache21DeskRoute {
	return &cache21DeskRoute{personal: true, api: sidecar.InferApiResponses, part: cache21DeskPlanModel, low: cache21DeskPlanLow, high: cache21DeskPlanHigh,
		recorded: sidecar.RecordModelCallRoutePlan, cache: self.cache, remaining: self.api.Remaining, script: func(answers ...*cache21DeskAnswer) error {
			turns := []computetest.FakePlanTurn{}
			for _, answer := range answers {
				turn := computetest.FakePlanTurn{Model: answer.part, LastItem: answer.last, Usage: computetest.FakeInferenceUsage{OutputTokens: 40}}
				if answer.text != "" {
					turn.TextDeltas = []string{answer.text}
				}
				for _, call := range answer.calls {
					turn.ToolCalls = append(turn.ToolCalls, computetest.FakePlanToolCall{Id: call.Id, Name: call.Name, Arguments: call.Arguments})
				}
				turns = append(turns, turn)
			}
			return self.api.Script(turns...)
		}}
}

// Every request the plan's API received was answered from the script: one it has no answer for is refused before the
// cache reads it, and a run may go on without.
func (self *cache21DeskPlan) checkAnswered(t testing.TB) {
	t.Helper()
	asked := 0
	for _, request := range self.api.Requests() {
		if request.Method == http.MethodPost && request.Path == "/v1/responses" {
			asked += 1
		}
	}
	if answered := len(self.cache.Records()); asked != answered {
		t.Fatalf("the plan's API was asked %d times and answered %d", asked, answered)
	}
}

// The body of each model request the plan's API received, in order, and what its cache read of it.
func (self *cache21DeskPlan) requests(t testing.TB) []*cache21DeskRequest {
	t.Helper()
	return cache21DeskRequests(t, self.cache.Records())
}
