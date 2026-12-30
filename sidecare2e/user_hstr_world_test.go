//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What HSTR-1 to HSTR-5 run on: BOT-7's laptop and phone, whose signed policy names a TEE seller's models, and beside
// them Dana's own ChatGPT plan, answered by a stand-in of OpenAI's API. Both sellers keep each request as it reached
// them, so a case reads what a model was sent from the seller's side.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userHstrAstraId = "gpt-6.2-astra"
	userHstrSolId   = "gpt-6.2-sol"
	userHstrLunaId  = "gpt-6-luna"
	// a model of the plan's with no reasoning, which xAI's list gives no effort
	userHstrPlainId = "grok-4.5-plain"
	userHstrQwenId  = "qwen3.8-27b-tee"

	userHstrDay  = "2026-12-14"
	userHstrLine = "More structure for smaller models, less for strong ones."

	userHstrPlanWindow = 200 * 1024
	userHstrJarsFile   = "jars.txt"
	userHstrAnswer     = "There are three jars."
	// how the call that grades an answer opens (31.11)
	userHstrGrade        = "Grade the result."
	userHstrPromptEffect = "a prompt a model took"
)

// The plan's name for a model at an effort, and the seller's.
func userHstrPlanName(modelId string, effort sidecar.InferEffort) string {
	return sidecar.PlanIdChatGpt + "-" + modelId + "-" + string(effort)
}

func userHstrTeeName(model string, effort sidecar.InferEffort) string {
	return userTeeProvider + "-" + model + "-" + string(effort)
}

// Dana's laptop, with her plan beside the TEE seller.
type userHstrDana struct {
	*userBot7Dana
	// nil where the case signs her in to none
	plans *userPlanWorld
	// what she asked her agents, in her order
	prompts []string
}

// What a case's world is made with.
type userHstrArgs struct {
	name    string
	closing *caseClose
	tee     *teeComputeWorldSettings
	// The models OpenAI's API lists to Dana's login. None leaves her without a plan.
	plan []computetest.FakePlanModel
	// The efforts the signed definition gives the plan's models, since OpenAI's list names none; the first is a session's.
	planEfforts []string
	// What the first signed policy says of them, a row for each it marks or measured.
	planModels []*sidecar.PlanModelStrength
	// The models xAI's API lists to Dana's login beside OpenAI's, each with its own efforts: OpenAI's list says none, and
	// the policy's defaults hold for all its models (30.7). None leaves her signed in to ChatGPT alone.
	grokPlan []computetest.FakePlanModel
	// See userBot7Args.
	outputNanoUsd  uint64
	fundingNanoUsd int64
}

// The seller of further models, each with every effort of a reasoning model and high as its default. The first model
// of the seller has no reasoning, and its only effort is off.
func userHstrSeller(models ...string) *teeComputeWorldSettings {
	seller := userBot7TeeSettings(nil)
	seller.More = models
	seller.MoreCatalogModel = func(row *protocol.InferCatalogModel) {
		row.Efforts, row.DefaultEffort = []string{"low", "medium", "high"}, "high"
	}
	return seller
}

// Runs a case in its world.
func runUserHstr(t *testing.T, args *userHstrArgs, run func(ctx context.Context, t testing.TB, dana *userHstrDana)) {
	t.Helper()
	bot := &userBot7Args{name: args.name, closing: args.closing, tee: args.tee, outputNanoUsd: args.outputNanoUsd, fundingNanoUsd: args.fundingNanoUsd}
	if len(args.plan) != 0 {
		// a device's syncs seconds apart
		bot.configure = func(_ string, settings *sidecar.SidecarSettings) {
			settings.Oauth.Seal.SyncInterval = 2 * time.Second
			settings.Infer.RemoteCatalogFailureRetryInterval = time.Second
		}
		bot.methods = func(*sidecart3.T3Device) []*sidecar.DaemonMethod { return sidecar.DaemonPlanMethods() }
	}
	runUserBot7(t, bot, func(ctx context.Context, t testing.TB, dana *userBot7Dana) {
		self := &userHstrDana{userBot7Dana: dana}
		serveUserHarnessShow(t, self.desk.daemon, self.desk.core)
		args.closing.Effects().Read(userHstrPromptEffect, func(context.Context) ([]string, error) { return self.prompted(t), nil })
		if len(args.plan) != 0 {
			self.joinPlan(ctx, t, args)
		}
		run(ctx, t, self)
	})
}

// Puts Dana's plan on the signed policy, and signs her in to it from the laptop's app.
func (self *userHstrDana) joinPlan(ctx context.Context, t testing.TB, args *userHstrArgs) {
	t.Helper()
	world := self.tee.directComputeWorld
	companies := newUserPlanCompanies(t, world, func(kind computetest.FakePlanKind) []computetest.FakePlanModel {
		if kind == computetest.FakePlanChatGpt {
			return args.plan
		}
		return append([]computetest.FakePlanModel{}, args.grokPlan...)
	})
	companies.chatEfforts = args.planEfforts
	self.revise(ctx, t, func(policy *sidecar.ComputePolicy) {
		companies.addPlans(t, world, policy, func(id string) []sidecar.PlanModelFamily {
			families := []sidecar.PlanModelFamily{}
			models, family := args.plan, "gpt"
			if id == sidecar.PlanIdGrok {
				models, family = args.grokPlan, "grok"
			}
			for _, model := range models {
				families = append(families, sidecar.PlanModelFamily{ModelId: model.Id, Family: family})
			}
			return families
		})
		setUserHstrPlanModels(t, policy, args.planModels...)
	})
	self.plans = openUserPlanWorld(t, ctx, world, companies)
	leaf := &userPlanLeaf{hosts: self.plans.hosts, device: self.plans.newExit("laptop", ""), providers: self.plans.providers, exits: map[string]*userPlanExit{}}
	if err := self.desk.core.InstallServiceEgressDialerForTest(leaf, companies.browser.RootCAs()); err != nil {
		t.Fatal(err)
	}
	seat := &userPickSeat{name: "laptop", world: &userPickWorld{userPlanWorld: self.plans}, closing: args.closing, app: self.desk.app}
	if err := seat.connectChatGpt(t, ctx); err != nil {
		t.Fatalf("sign Dana in to ChatGPT: %v", err)
	}
	if len(args.grokPlan) != 0 {
		if err := seat.connectGrok(t, ctx); err != nil {
			t.Fatalf("sign Dana in to Grok: %v", err)
		}
	}
	awaitPassiveVaultT3(t, ctx, "Dana's plans to list their models", func(context.Context) (bool, error) {
		listed := self.catalog(t)
		for id, models := range map[string][]computetest.FakePlanModel{sidecar.PlanIdChatGpt: args.plan, sidecar.PlanIdGrok: args.grokPlan} {
			for _, model := range models {
				if !slices.ContainsFunc(listed.Entries, func(entry *sidecar.InferModelsEntry) bool {
					return entry.Kind == sidecar.InferCatalogKindPlan && entry.Alias == id+"-"+model.Id
				}) {
					return false, fmt.Errorf("the app lists no %s, and says %q", model.Id, listed.RemoteUnavailable)
				}
			}
		}
		return true, nil
	})
}

// The models the laptop's app lists.
func (self *userHstrDana) catalog(t testing.TB) *sidecar.InferModelsListing {
	t.Helper()
	return readUserBotAgentsJson[sidecar.InferModelsListing](t, self.desk.app.Models().Catalog)
}

// Signs the next version of the policy, as change leaves it, which the broker holds at once and the laptop fetches.
func (self *userHstrDana) revise(ctx context.Context, t testing.TB, change func(policy *sidecar.ComputePolicy)) {
	t.Helper()
	policy := *self.tee.policy.Policy
	policy.Version++
	change(&policy)
	self.publish(ctx, t, &policy)
}

// Makes the plan's line say models of its models, in place of what it said.
func setUserHstrPlanModels(t testing.TB, policy *sidecar.ComputePolicy, models ...*sidecar.PlanModelStrength) {
	t.Helper()
	lines := []map[string]any{}
	if err := json.Unmarshal(policy.Plans, &lines); err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(lines, func(line map[string]any) bool { return line["id"] == sidecar.PlanIdChatGpt })
	if index == -1 {
		t.Fatal("the policy names no ChatGPT plan")
	}
	delete(lines[index], "model_strengths")
	if len(models) != 0 {
		lines[index]["model_strengths"] = models
	}
	raw, err := json.Marshal(lines)
	if err != nil {
		t.Fatal(err)
	}
	policy.Plans = raw
}

// Changes the seller's row of model, leaving the rows of the policy before it as they were signed.
func setUserHstrTeeModel(t testing.TB, policy *sidecar.ComputePolicy, model string, change func(row *sidecar.ComputePolicyModel)) {
	t.Helper()
	policy.Providers = slices.Clone(policy.Providers)
	for index, provider := range policy.Providers {
		if provider.Id != userTeeProvider {
			continue
		}
		copied := *provider
		copied.Models = slices.Clone(provider.Models)
		policy.Providers[index] = &copied
		for place, row := range copied.Models {
			if row.Model == model {
				next := *row
				change(&next)
				copied.Models[place] = &next
				return
			}
		}
	}
	t.Fatalf("the policy names no %s of the seller's", model)
}

// One request as its seller received it, in the words both sellers' forms share.
type userHstrRequest struct {
	modelId string
	// the effort parameter, and whether the request has one at all
	effort    string
	hasEffort bool
	// the request's head and tools as the Harness holds them, for BOT-8's checks
	head *sidecar.InferRequest
	// what the person's side said since the model last spoke or called a tool
	opening string
	body    string
}

// Takes one message after the head, by who sent it.
func (self *userHstrRequest) say(role, text string) {
	switch role {
	case string(sidecar.InferRoleUser):
		self.opening += text + "\n"
	case string(sidecar.InferRoleSystem), "developer":
	default:
		// the model, its tool's result, or an item of a plan's request that names no one
		self.opening = ""
	}
}

// Reads a Responses request, whose head is a developer's message.
func readUserHstrPlanRequest(body []byte) (*userHstrRequest, error) {
	type function struct {
		Name       string
		Parameters json.RawMessage
	}
	sent := struct {
		Model     string
		Input     []json.RawMessage
		Reasoning *struct{ Effort string }
		Tools     []struct {
			function
			// a ChatGPT plan's functions stand in one namespace
			Type  string
			Tools []function
		}
	}{}
	if err := json.Unmarshal(body, &sent); err != nil {
		return nil, err
	}
	request := &userHstrRequest{modelId: sent.Model, head: &sidecar.InferRequest{}, body: string(body)}
	if sent.Reasoning != nil {
		request.effort, request.hasEffort = sent.Reasoning.Effort, true
	}
	if len(sent.Input) != 0 {
		first := struct{ Role, Content string }{}
		if err := json.Unmarshal(sent.Input[0], &first); err != nil || first.Role != "developer" {
			return nil, fmt.Errorf("the request opens with %.200s: %v", sent.Input[0], err)
		}
		request.lead(first.Content)
		for _, item := range sent.Input[1:] {
			next := struct {
				Role    string
				Content json.RawMessage
			}{}
			if err := json.Unmarshal(item, &next); err != nil {
				return nil, err
			}
			request.say(next.Role, string(next.Content))
		}
	}
	for _, tool := range sent.Tools {
		functions := []function{tool.function}
		if tool.Type == "namespace" {
			functions = tool.Tools
		}
		for _, function := range functions {
			request.head.Tools = append(request.head.Tools, &sidecar.InferTool{Name: function.Name, Schema: function.Parameters})
		}
	}
	return request, nil
}

// Reads a Chat Completions request as the seller's machine opened it.
func readUserHstrTeeRequest(body []byte) (*userHstrRequest, error) {
	sent := struct {
		Model    string
		Effort   *string `json:"reasoning_effort"`
		Messages []struct {
			Role    string
			Content json.RawMessage
		}
		Tools []struct {
			Function struct {
				Name       string
				Parameters json.RawMessage
			}
		}
	}{}
	if err := json.Unmarshal(body, &sent); err != nil {
		return nil, err
	}
	request := &userHstrRequest{modelId: sent.Model, head: &sidecar.InferRequest{}, body: string(body)}
	if sent.Effort != nil {
		request.effort, request.hasEffort = *sent.Effort, true
	}
	if len(sent.Messages) != 0 {
		text := ""
		if err := json.Unmarshal(sent.Messages[0].Content, &text); err != nil || sent.Messages[0].Role != "system" {
			return nil, fmt.Errorf("the request opens with a %s message: %v", sent.Messages[0].Role, err)
		}
		request.lead(text)
		for _, message := range sent.Messages[1:] {
			request.say(message.Role, string(message.Content))
		}
	}
	for _, tool := range sent.Tools {
		request.head.Tools = append(request.head.Tools, &sidecar.InferTool{Name: tool.Function.Name, Schema: tool.Function.Parameters})
	}
	return request, nil
}

// Takes text as the request's system message.
func (self *userHstrRequest) lead(text string) {
	self.head.Messages = []*sidecar.InferMessage{{Role: sidecar.InferRoleSystem, Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: text}}}}
}

// The company's API that answers for the plan.
func (self *userHstrDana) planApi(id string) *computetest.FakePlanApi {
	if id == sidecar.PlanIdGrok {
		return self.plans.companies.grok
	}
	return self.plans.companies.chat
}

// Every request the plan's company took, oldest first.
func (self *userHstrDana) planRequests(t testing.TB, id string) []*userHstrRequest {
	t.Helper()
	if self.plans == nil {
		return nil
	}
	requests := []*userHstrRequest{}
	for _, call := range userPlanCalls(t, self.planApi(id)) {
		request, err := readUserHstrPlanRequest(call.Body)
		if err != nil {
			t.Fatalf("a request the API of %s took: %v", id, err)
		}
		requests = append(requests, request)
	}
	return requests
}

// Every request the seller's machines opened, oldest first.
func (self *userHstrDana) teeRequests(t testing.TB) []*userHstrRequest {
	t.Helper()
	requests := []*userHstrRequest{}
	for _, call := range self.tee.chutes.Calls() {
		request, err := readUserHstrTeeRequest(call.Body)
		if err != nil {
			t.Fatalf("a request the seller opened: %v", err)
		}
		requests = append(requests, request)
	}
	return requests
}

// The requests of every seller so far.
func (self *userHstrDana) requests(t testing.TB) []*userHstrRequest {
	t.Helper()
	return slices.Concat(self.planRequests(t, sidecar.PlanIdChatGpt), self.planRequests(t, sidecar.PlanIdGrok), self.teeRequests(t))
}

// One of Dana's agents.
type userHstrRun struct {
	agent sidecar.HarnessAgent
	name  string
	// The name of the agent's model, with the effort its calls run at.
	model    string
	strength sidecar.HarnessStrength
	folder   string
	// nil for a model of the plan's
	script *userBot7Script
	meters []*sidecar.HarnessTurnMeter
	// the prompts so far, what the last one asked of the seller, and the calls it ended in an error
	count    int
	requests []*userHstrRequest
	failed   []string
}

// Opens an agent of Dana's on what spec asks, whose calls run as model.
func (self *userHstrDana) start(t testing.TB, spec map[string]any, model string, strength sidecar.HarnessStrength) *userHstrRun {
	t.Helper()
	name, _ := spec["name"].(string)
	spec["hedge"] = sidecar.HarnessHedgeOff
	agent, folder := self.open(t, spec)
	run := &userHstrRun{agent: agent, name: name, model: model, strength: strength, folder: folder}
	if run.plan() == "" {
		run.script = self.script(t, model, name)
		run.script.strong = strength == sidecar.HarnessStrengthStrong
	}
	return run
}

// The plan the agent's model is of, empty for another seller's.
func (self *userHstrRun) plan() string {
	for _, id := range []string{sidecar.PlanIdChatGpt, sidecar.PlanIdGrok} {
		if strings.HasPrefix(self.model, id+"-") {
			return id
		}
	}
	return ""
}

// Every request the run's kind of model was sent, oldest first.
func (self *userHstrDana) sent(t testing.TB, run *userHstrRun) []*userHstrRequest {
	t.Helper()
	switch {
	case run.plan() != "":
		return self.planRequests(t, run.plan())
	case !strings.HasPrefix(run.model, "local-"):
		return self.teeRequests(t)
	}
	return self.localRequests()
}

// Every request the laptop's own models took, oldest first.
func (self *userHstrDana) localRequests() []*userHstrRequest {
	requests := []*userHstrRequest{}
	for _, call := range self.desk.model.Calls() {
		request, texts := &userHstrRequest{head: call.Request}, []string{}
		for _, message := range call.Request.Messages {
			texts = append(texts, message.Text())
			request.say(string(message.Role), message.Text())
		}
		request.body = strings.Join(texts, "\n")
		requests = append(requests, request)
	}
	return requests
}

// Every prompt a model took, once for each request that opened with it. The grade of an answer repeats the prompt's
// words and answers no one (31.11).
func (self *userHstrDana) prompted(t testing.TB) []string {
	t.Helper()
	taken := []string{}
	for _, request := range slices.Concat(self.requests(t), self.localRequests()) {
		if strings.Contains(request.opening, userHstrGrade) {
			continue
		}
		for _, text := range self.prompts {
			if strings.Contains(request.opening, text) {
				taken = append(taken, text)
			}
		}
	}
	return taken
}

// Notes a prompt Dana sends, which one model takes once.
func (self *userHstrDana) sends(text string) {
	self.prompts = append(self.prompts, text)
	self.closing.Effects().Did(userHstrPromptEffect, text)
}

// What Dana asks the agent the nth time. It names no file, since the Harness has the model grade an answer whose source
// the task names, in a call of its own (graded).
func (self *userHstrRun) prompt(number int) string {
	return fmt.Sprintf("Count the jars for %s, time %d.", self.name, number)
}

// Dana asks the agent to count the jars. Its model reads the file with calls beside it, and answers.
func (self *userHstrDana) count(ctx context.Context, t testing.TB, run *userHstrRun, beside ...*computetest.ScriptedToolCall) {
	t.Helper()
	run.count++
	prompt := run.prompt(run.count)
	// a new file each time, since a file read again unchanged is not shown again
	read, jar := fmt.Sprintf("%s-read-%d", run.name, run.count), fmt.Sprintf("amber-%d", run.count)
	if err := os.WriteFile(filepath.Join(run.folder, userHstrJarsFile), []byte("blue\ngreen\n"+jar+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := append(slices.Clone(beside), userBot7Call(t, read, "read", map[string]any{"path": userHstrJarsFile}))
	before := len(self.sent(t, run))
	if run.plan() != "" {
		planned := []computetest.FakePlanToolCall{}
		for _, call := range calls {
			planned = append(planned, computetest.FakePlanToolCall{Id: call.Id, Name: call.Name, Arguments: call.Arguments})
		}
		usage := computetest.FakeInferenceUsage{InputTokens: userBot7InputTokens, CachedInputTokens: userBot7CachedTokens, OutputTokens: userBot7OutputTokens}
		modelId := self.planModelId(t, run.model)
		if err := self.planApi(run.plan()).Script(
			computetest.FakePlanTurn{Model: modelId, ToolCalls: planned, Usage: usage},
			computetest.FakePlanTurn{Model: modelId, TextDeltas: []string{userHstrAnswer}, Usage: usage},
		); err != nil {
			t.Fatal(err)
		}
	} else {
		run.script.then(
			&userBot7Step{reads: []string{prompt}, calls: calls},
			&userBot7Step{after: read, reads: []string{jar}, text: userHstrAnswer})
	}
	self.sends(prompt)
	shown := self.prompt(ctx, t, run.agent, prompt, sidecar.HarnessStopEnded)
	if run.script != nil {
		run.script.requireDone()
	} else if left := self.planApi(run.plan()).Remaining(); left != 0 {
		t.Fatalf("%s left %d of its model's answers unasked", run.name, left)
	}
	run.take(shown)
	run.requests = self.sent(t, run)[before:]
	if len(run.requests) != 2 {
		for index, request := range run.requests {
			t.Logf("request %d of %s ends with %s", index+1, run.name, request.body[max(0, len(request.body)-2000):])
		}
		t.Fatalf("%s's prompt made %d requests of its model, want two", run.name, len(run.requests))
	}
	if !strings.Contains(run.requests[0].body, prompt) || strings.Contains(run.requests[0].body, jar) || !strings.Contains(run.requests[1].body, jar) {
		t.Fatalf("%s's model was not sent the prompt and then the file", run.name)
	}
}

// Dana asks the plan's model for what one named file holds, and the Harness has it grade its own answer against that
// file. Answers the three requests, the last of them the grade's.
func (self *userHstrDana) graded(ctx context.Context, t testing.TB, run *userHstrRun) []*userHstrRequest {
	t.Helper()
	read := userBot7Call(t, run.name+"-read-named", "read", map[string]any{"path": userHstrJarsFile})
	usage := computetest.FakeInferenceUsage{InputTokens: userBot7InputTokens, CachedInputTokens: userBot7CachedTokens, OutputTokens: userBot7OutputTokens}
	modelId, before := self.planModelId(t, run.model), len(self.planRequests(t, run.plan()))
	if err := os.WriteFile(filepath.Join(run.folder, userHstrJarsFile), []byte("blue\ngreen\namber\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := self.planApi(run.plan()).Script(
		computetest.FakePlanTurn{Model: modelId, ToolCalls: []computetest.FakePlanToolCall{{Id: read.Id, Name: read.Name, Arguments: read.Arguments}}, Usage: usage},
		computetest.FakePlanTurn{Model: modelId, TextDeltas: []string{userHstrAnswer}, Usage: usage},
		computetest.FakePlanTurn{Model: modelId, TextDeltas: []string{"[]"}, Usage: usage},
	); err != nil {
		t.Fatal(err)
	}
	prompt := fmt.Sprintf("Count the jars in %s for %s.", userHstrJarsFile, run.name)
	self.sends(prompt)
	self.prompt(ctx, t, run.agent, prompt, sidecar.HarnessStopEnded)
	requests := self.planRequests(t, run.plan())[before:]
	if left := self.planApi(run.plan()).Remaining(); left != 0 || len(requests) != 3 || !strings.Contains(requests[2].body, userHstrGrade) {
		t.Fatalf("%s's answer from a named file made %d requests and left %d, want a grade as the third", run.name, len(requests), left)
	}
	return requests
}

// Keeps the meters the app showed, and the calls it showed failing.
func (self *userHstrRun) take(shown []*sidecar.HarnessEvent) {
	self.failed = nil
	for _, event := range shown {
		id, failed := "", false
		if event.Type == sidecar.HarnessEventToolExecutionEnd && event.Decode("toolCallId", &id) && event.Decode("isError", &failed) && failed {
			self.failed = append(self.failed, id)
		}
		if meter := event.TurnMeter(); meter != nil {
			self.meters = append(self.meters, meter)
		}
	}
}

// The company's own id of a model the plan names.
func (self *userHstrDana) planModelId(t testing.TB, name string) string {
	t.Helper()
	parsed, err := sidecar.InferParseModelName(name, sidecar.DefaultInferSettings())
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Model
}

// Holds what a run's surfaces say of its strength: the app's state of the agent, and ur harness show with the line
// that explains it.
func (self *userHstrDana) checkCard(ctx context.Context, t testing.TB, run *userHstrRun) {
	t.Helper()
	states := *readUserBotAgentsJson[[]struct {
		Agent    string
		Strength sidecar.HarnessStrength `json:"harness"`
	}](t, self.desk.view.Agents)
	id := run.agent.Id().String()
	index := slices.IndexFunc(states, func(state struct {
		Agent    string
		Strength sidecar.HarnessStrength `json:"harness"`
	}) bool {
		return state.Agent == id
	})
	if index == -1 || states[index].Strength != run.strength {
		t.Errorf("the app's card of %s says %+v, want a %s harness", run.name, states, run.strength)
	}
	// the terminal reads the run from the person's record
	if err := self.desk.record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	title := map[sidecar.HarnessStrength]string{sidecar.HarnessStrengthStrong: "Strong harness", sidecar.HarnessStrengthWeak: "Weak harness"}[run.strength]
	shown := self.desk.mustRun(ctx, "harness", "show", run.agent.Run().Id().String())
	if !strings.HasPrefix(shown, title+"\n"+userHstrLine+"\n") {
		t.Errorf("ur harness show opens %s's run with %.200q, want %q and the line under it", run.name, shown, title)
	}
	self.closing.Screens().Showed("laptop", "ur harness show "+run.name, shown)
}

// Holds what the person's record keeps of a run, read on Dana's phone: its strength, which never changes, where that
// came from, and every meter the app showed.
func (self *userHstrDana) checkRecord(ctx context.Context, t testing.TB, run *userHstrRun, source, measuredOn string) {
	t.Helper()
	if err := self.desk.record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	entries := checkUserBot8Record(ctx, t, &userBot8Recorded{device: "phone", screen: "the record of " + run.name, closing: self.closing, reader: self.phoneRecord.SessionReader(), vaultId: self.vaultId,
		writerId: self.desk.core.Identity().SidecarId, runId: run.agent.Run().Id(), strength: run.strength, meters: run.meters})
	for _, each := range entries {
		if each.entry.Type() != sidecar.HarnessPiEntryModelChange {
			continue
		}
		var kept, day string
		json.Unmarshal(each.entry.Field("harnessSource"), &kept)
		json.Unmarshal(each.entry.Field("harnessMeasuredOn"), &day)
		if kept != source || day != measuredOn {
			t.Errorf("the record says %s's strength is by %q on %q, want %q on %q", run.name, kept, day, source, measuredOn)
		}
		return
	}
	t.Errorf("the record of %s names no model", run.name)
}

// What a device reads of a run afresh from the person's record.
func (self *userHstrDana) reread(run *userHstrRun) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		entries, err := readUserBot7Session(ctx, self.phoneRecord.SessionReader(), self.vaultId, run.agent.Run().Id())
		if err != nil || len(entries) == 0 {
			return "", errors.Join(err, errors.New("the phone has not read the session"))
		}
		return fmt.Sprintf("%d entries to %s", len(entries), entries[len(entries)-1].entry.Id()), nil
	}
}
