//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-16's two ends: the bench measures three scripted models, and its reports ship in the signed policy that Dana's
// laptop reads its next run's settings from.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench/record"
)

// The two releases the bench ships in, and what the laptop's own calls are timed against.
const (
	par16FirstRelease  = "2026-12-20"
	par16SecondRelease = "2026-12-21"
	// a model the bench has not measured
	par16Fresh = "fresh"
	// the 19th of 20 probes, in the two bands a laptop's prompt can fall in
	par16SmallP95 = 47 * time.Second
	par16LargeP95 = 53 * time.Second
	// what the laptop's own calls take to their first token
	par16OwnFirstToken = 200 * time.Millisecond
	par16Taught        = "Make the calls that don't depend on each other in one response. Give a part of the work to a child"
)

// One model's measurement on its way to the policy.
type par16Measured struct {
	style  par16Style
	report *harnessbench.ParallelReport
	probes []record.FirstTokenSample
}

// The policy row the bench proposes.
func (self *par16Measured) change(t testing.TB, measuredOn string) *sidecar.ComputePolicyModelChange {
	t.Helper()
	strength := sidecar.HarnessStrengthStrong
	if self.style == par16Weak {
		strength = sidecar.HarnessStrengthWeak
	}
	change := &sidecar.ComputePolicyModelChange{Provider: userTeeProvider, Model: string(self.style), Family: "synthetic-" + string(self.style),
		ProviderModelId: self.report.Provenance.ModelVersion, GpuCount: userTeeModelGpuCount, HarnessStrength: strength, Measured: true, MeasuredOn: measuredOn}
	if err := record.ApplyParallelReport(change, measuredOn, self.report, self.probes); err != nil {
		t.Fatalf("propose the %s model's settings: %v", self.style, err)
	}
	return change
}

// The pins of one model under a release of the bench. A test build carries no version, which the release script stamps.
func par16Pins(style par16Style, version, release string) harnessbench.Provenance {
	return harnessbench.Provenance{Serving: harnessbench.ServingPin{Provider: userTeeProvider}, HarnessVersion: "par16-build-1", Model: string(style), ModelVersion: version,
		FixtureVersion: "par16-" + release, Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingMetered}
}

// Times twenty probes of each prompt size through the fake provider, from the request to its first token.
func probePar16(t *testing.T, pins harnessbench.Provenance) []record.FirstTokenSample {
	t.Helper()
	samples := []record.FirstTokenSample{}
	synctest.Test(t, func(t *testing.T) {
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Clock: sidecar.RealClock{}})
		if err != nil {
			t.Fatal(err)
		}
		parDeskExplain(t, model)
		router, err := model.Router(nil)
		if err != nil {
			t.Fatal(err)
		}
		for tokens, last := range map[int64]time.Duration{2000: par16SmallP95, 12000: par16LargeP95} {
			for probe := range 20 {
				if err := model.Script(parDeskText(nil, "Ready.")); err != nil {
					t.Fatal(err)
				}
				began := time.Now()
				if err := par16Take(t.Context(), last+time.Duration(probe-18)*time.Second); err != nil {
					t.Fatal(err)
				}
				events, err := router.Infer(t.Context(), &sidecar.InferRequest{Model: computetest.ScriptedModelDefaultName,
					Messages: []*sidecar.InferMessage{{Role: sidecar.InferRoleUser, Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: strings.Repeat("word ", int(tokens))}}}}})
				if err != nil {
					t.Fatal(err)
				}
				first := time.Duration(0)
				for event := range events {
					if event.Kind == sidecar.InferEventText && first == 0 {
						first = time.Since(began)
					}
				}
				samples = append(samples, record.FirstTokenSample{Provider: pins.Serving.Provider, Model: pins.Model, Version: pins.ModelVersion,
					Effort: sidecar.InferEffortOff, Tokens: tokens, Delay: first})
			}
		}
	})
	return samples
}

// Steps 1 to 5 on the bench host: what each trial reports, and what each model keeps and loses.
func checkPar16Report(t testing.TB, style par16Style, report *harnessbench.ParallelReport) {
	t.Helper()
	held := len(harnessbench.TaskIds(harnessbench.MilestoneM11)) - (len(harnessbench.TaskIds(harnessbench.MilestoneM11))+2)/3
	seen := map[string]int{}
	helped := map[bool]int{}
	for _, task := range report.Tasks {
		seen[task.Setting]++
		if task.Wall <= 0 || task.CriticalPath <= 0 || task.Wall < task.CriticalPath || task.ToolShare < 0 || 1 < task.ToolShare || task.Parallel <= 0 || task.SpentNanoUsd == 0 {
			t.Fatalf("%s reports %+v", style, task)
		}
		if task.Setting != "delayed_results" {
			continue
		}
		switch par16KindOf(task.TaskId) {
		case par16Approval, par16Question:
			// the person takes a minute over each, whether it holds the agent or not
			cause := sidecar.HarnessWaitApproval
			if par16KindOf(task.TaskId) == par16Question {
				cause = sidecar.HarnessWaitPerson
			}
			if task.Waits[string(cause)] < par16PersonTime {
				t.Fatalf("%s %s waited %v, not on the %s", style, task.TaskId, task.Waits, cause)
			}
		case par16Jobs:
			if !task.Enabled && task.ToolShare < 0.5 {
				t.Fatalf("%s %s spent %.2f of its time in its build", style, task.TaskId, task.ToolShare)
			}
		case par16Children:
			if task.Enabled != (task.ChildrenHelped != nil) {
				t.Fatalf("%s %s enabled=%t says nothing of its children", style, task.TaskId, task.Enabled)
			}
			if task.ChildrenHelped != nil {
				helped[*task.ChildrenHelped]++
			}
			if task.Parallel <= 1 {
				t.Fatalf("%s %s ran two children at parallelism %.2f", style, task.TaskId, task.Parallel)
			}
		}
	}
	// strong works while its children do, and the others only wait for them
	if (style == par16Strong) != (helped[true] != 0) || (style == par16Strong) == (helped[false] != 0) {
		t.Fatalf("%s: children shortened %d critical paths and not %d", style, helped[true], helped[false])
	}
	settings := []string{"delayed_results", "batch_reminders", "step_reviews"}
	if style == par16Weak {
		settings = append(settings, "park_calls", "ask_and_continue", "jobs", "push_child_answers")
	}
	if len(seen) != len(settings) {
		t.Fatalf("%s was measured on %v", style, seen)
	}
	for _, name := range settings {
		decision := report.Decisions[name]
		// weak solves none of the single calls that park, so that arm has no cost per solved task
		if seen[name] != 6*held || decision.On.Runs != 3*held || decision.Off.Runs != 3*held || decision.Off.CostPerSolveNanoUsd == nil ||
			(decision.On.CostPerSolveNanoUsd == nil) != (decision.On.Passed == 0) || decision.On.Passed == 0 && (style != par16Weak || name != "park_calls") {
			t.Fatalf("%s %s covers %d trials: %+v", style, name, seen[name], decision)
		}
	}
	for _, arm := range []string{"true", "false"} {
		if count := report.Pass3[arm]; count.Total != held || count.Passed == 0 {
			t.Fatalf("%s pass^3 with delayed results %s is %+v", style, arm, count)
		}
	}
	want := map[string]bool{"park_calls": true, "ask_and_continue": true, "jobs": true, "push_child_answers": true, "batch_reminders": true, "step_reviews": false}
	foreground := 30 * time.Second
	if style == par16Weak {
		// it loses over 3 points with all of them, two of them alone, and its polls stretch the limit to its build's end
		both, park, ask := report.Decisions["delayed_results"], report.Decisions["park_calls"], report.Decisions["ask_and_continue"]
		if (both.Off.Success-both.On.Success)*100 <= 3 || (park.Off.Success-park.On.Success)*100 <= 3 || (ask.Off.Success-ask.On.Success)*100 <= 3 {
			t.Fatalf("weak lost %+v, %+v and %+v", both, park, ask)
		}
		want["park_calls"], want["ask_and_continue"], want["step_reviews"] = false, false, true
		if foreground = report.Foreground; foreground <= 30*time.Second {
			t.Fatalf("weak polls its build and keeps a limit of %s", foreground)
		}
	}
	for name, enabled := range want {
		if report.Enabled[name] != enabled {
			t.Fatalf("%s: %s is %t, want %t: %+v", style, name, report.Enabled[name], enabled, report.Decisions[name])
		}
	}
	if report.Foreground != foreground {
		t.Fatalf("%s: the foreground limit is %s", style, report.Foreground)
	}
	t.Logf("%s over %d trials: %v, foreground %s, pass^3 %v", style, len(report.Tasks), report.Enabled, report.Foreground, report.Pass3)
}

// Dana's laptop on the signed policy.
type par16Dana struct {
	*parDesk
	closing *caseClose
	world   *directComputeWorld
	caller  *directComputeCaller
	model   *computetest.ScriptedModel
	// what the stores hold of her runs, and the words of her notes they may not
	privacy *sidecartest.PrivacyCapture
	canary  string
	// holds a write of hers until it is closed, nil while none is held
	write atomic.Pointer[chan struct{}]
}

// Signs previous with the bench's rows and has the laptop fetch it.
func (self *par16Dana) release(t testing.TB, ctx context.Context, previous *computetest.FakeSignedPolicy, measuredOn string, measured ...*par16Measured) *computetest.FakeSignedPolicy {
	t.Helper()
	changes := &sidecar.ComputePolicyChangeSet{}
	for _, one := range measured {
		changes.Models = append(changes.Models, one.change(t, measuredOn))
	}
	built, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Clock: self.world.clock}).Build(&sidecar.ComputePolicyBuildArgs{Previous: previous.Policy, Changes: changes})
	if err != nil {
		t.Fatalf("build the bench's policy: %v", err)
	}
	signed, err := self.world.fakePolicy.Sign(built.Policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := self.world.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	self.world.policy = signed
	self.world.tickets.Publish(signed)
	self.world.tickets.Sit(batch)
	if err := self.caller.policyDevice.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	return signed
}

// Opens Dana's agent on a policy model over five private notes.
func (self *par16Dana) notesAgent(t testing.TB, name, style string) (sidecar.HarnessAgent, string, string) {
	t.Helper()
	model := "chutes-" + style + "-off"
	agent, workspace := self.agent(t, map[string]any{"name": name, "model": model, "tools": []string{"read", "write", sidecar.AgentToolWorkPlan, sidecar.HarnessToolAskPerson, sidecar.HarnessToolAgentLaunch}})
	for _, note := range par16Notes {
		if err := os.WriteFile(filepath.Join(workspace, note+".md"), []byte("The "+note+" note. "+self.canary+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return agent, workspace, model
}

// The limit a call of the run held its agent for and the delay its first model call would have hedged at.
func par16Limits(t testing.TB, events *parDeskEvents) (foreground, hedge time.Duration) {
	t.Helper()
	for _, event := range events.seen {
		wait := event.Wait()
		if event.Type != sidecar.HarnessEventWait || wait == nil || wait.Phase != sidecar.HarnessWaitPhaseStart {
			continue
		}
		switch limit := wait.Deadline.Sub(wait.Started); {
		case wait.Row == "K-21" && foreground == 0:
			foreground = limit
		case wait.Row == "K-5":
			hedge = limit
		}
	}
	return foreground, hedge
}

// Whether a wait that began a moment into its limit had limit.
func par16Near(got, limit time.Duration) bool {
	return limit-5*time.Second < got && got <= limit
}

// One run in which the model asks the evening and reads on, and Dana answers from the app. waits is whether the bench
// set the model to ask and wait.
func (self *par16Dana) asks(t testing.TB, ctx context.Context, style string, waits, reminds bool, foreground time.Duration) {
	t.Helper()
	agent, workspace, model := self.notesAgent(t, "dana-"+style+"-asks", style)
	script := &par16Script{t: t, model: model}
	script.files = []string{"schedule.md"}
	for _, note := range par16Notes {
		script.files = append(script.files, note+".md")
	}
	schedule := script.write("schedule", "schedule.md", "Thursday evening.\n")
	script.starts(par16Style(style), "Prepare the practice schedule.", script.ask())
	if waits {
		script.got("ask", schedule)
	} else {
		script.got("ask", script.read("alpha"))
		script.got("read-alpha", script.read("bravo"))
		script.got("read-bravo", script.read("charlie"))
		if reminds {
			script.told(par16Reminder, script.read("delta"), script.read("echo"))
		} else {
			script.got("read-charlie", script.read("delta"), script.read("echo"))
		}
		script.says(computetest.ScriptedMatch{ToolCallId: "read-echo"}, "Read the notes while the question waits.")
		script.told("Thursday", schedule)
	}
	script.says(computetest.ScriptedMatch{ToolCallId: "schedule"}, "Practice is on Thursday.")
	first := len(self.model.Calls())
	if err := self.model.Script(script.turns...); err != nil {
		t.Fatal(err)
	}
	events, closeEvents := self.watch(t, ctx, agent)
	defer closeEvents()
	if err := self.view.Prompt(agent.Id().String(), "Prepare the practice schedule."); err != nil {
		t.Fatal(err)
	}
	question := events.until(t, "the question", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventQuestion }).Question()
	if question == nil || question.Working == waits {
		t.Fatalf("%s asked %+v, want it to wait: %t", style, question, waits)
	}
	if !waits {
		events.until(t, "the notes read while the question waits", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentEnd })
	}
	made := len(self.model.Calls()) - first
	if waits && made != 1 {
		t.Fatalf("%s made %d calls while its question waited", style, made)
	}
	answer, err := json.Marshal(&sidecar.HarnessQuestionResponse{Id: question.Id, Answers: []sidecar.HarnessQuestionAnswer{{Question: 0, Choices: []int{1}}}})
	if err != nil {
		t.Fatal(err)
	}
	// a call shows how long it may hold its agent as it begins to, which a write that is over at once may never do
	written := make(chan struct{})
	self.write.Store(&written)
	if err := self.view.RespondQuestion(agent.Id().String(), agent.Run().Id().String(), string(answer)); err != nil {
		t.Fatal(err)
	}
	events.until(t, "the write's limit", func(event *sidecar.HarnessEvent) bool {
		wait := event.Wait()
		return event.Type == sidecar.HarnessEventWait && wait != nil && wait.Row == "K-21" && wait.On == "write"
	})
	self.write.Store(nil)
	close(written)
	events.until(t, "the schedule", func(event *sidecar.HarnessEvent) bool {
		message := event.Message()
		return event.Type == sidecar.HarnessEventMessageEnd && message != nil && message.Text() == "Practice is on Thursday."
	})
	if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
		t.Fatalf("%s ended as %q: %s", style, reason, message)
	}
	if !par16Holds(workspace, "schedule.md", "Thursday") || self.model.Remaining() != 0 {
		t.Fatalf("%s left %d turns unplayed or the wrong schedule", style, self.model.Remaining())
	}
	if limit, _ := par16Limits(t, events); !par16Near(limit, foreground) {
		t.Fatalf("%s held its agent %s for a call, want %s", style, limit, foreground)
	}
	self.closing.parRunShown(t, "laptop", agent.Name()+"'s run", events.seen, "Practice is on Thursday.")
	self.close(t, agent, workspace)
}

// One run of three reads a turn each, in a harness that then reminds the model or does not.
func (self *par16Dana) reads(t testing.TB, ctx context.Context, name, style string, reminds bool) *parDeskEvents {
	t.Helper()
	agent, workspace, model := self.notesAgent(t, name, style)
	script := &par16Script{t: t, model: model}
	script.told("Read the notes.", script.read("alpha"))
	script.got("read-alpha", script.read("bravo"))
	script.got("read-bravo", script.read("charlie"))
	if reminds {
		script.told(par16Reminder, script.read("delta"), script.read("echo"))
	} else {
		script.got("read-charlie", script.read("delta"), script.read("echo"))
	}
	script.says(computetest.ScriptedMatch{ToolCallId: "read-echo"}, "Read them.")
	if err := self.model.Script(script.turns...); err != nil {
		t.Fatal(err)
	}
	events, closeEvents := self.watch(t, ctx, agent)
	defer closeEvents()
	if err := self.view.Prompt(agent.Id().String(), "Read the notes."); err != nil {
		t.Fatal(err)
	}
	if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded || self.model.Remaining() != 0 {
		t.Fatalf("%s ended as %q with %d turns unplayed: %s", name, reason, self.model.Remaining(), message)
	}
	self.closing.parRunShown(t, "laptop", name+"'s run", events.seen, self.canary, "Read them.")
	self.close(t, agent, workspace)
	return events
}

// The laptop hedges at the catalog's p95 until it has timed 50 calls of its own, then at theirs. It times each prompt
// size apart, and Dana's long list keeps every call of the run in the second.
func (self *par16Dana) times(t testing.TB, ctx context.Context) {
	t.Helper()
	const style = string(par16Strong)
	agent, workspace, model := self.notesAgent(t, "dana-times", style)
	script := &par16Script{t: t, model: model}
	turns := sidecar.DefaultHarnessSettings().HedgeSampleCount
	const prompt = "Time the notes."
	list := strings.Repeat(" Each copy holds one word.", 1400)
	script.told(prompt, script.read("alpha"))
	last := "read-alpha"
	for turn := 1; turn < turns; turn++ {
		// each copy holds its own word, since ten turns that bring nothing new end a run
		name := fmt.Sprintf("copy-%d", turn)
		if err := os.WriteFile(filepath.Join(workspace, name+".md"), fmt.Appendf(nil, "Word-%d.\n", turn), 0o600); err != nil {
			t.Fatal(err)
		}
		script.turns = append(script.turns, parDeskCalls(&computetest.ScriptedMatch{Model: model}, script.read(name)))
		last = "read-" + name
	}
	script.turns = append(script.turns, parDeskText(&computetest.ScriptedMatch{Model: model}, "Timed them."))
	if err := self.model.Script(script.turns...); err != nil {
		t.Fatal(err)
	}
	events, closeEvents := self.watch(t, ctx, agent)
	defer closeEvents()
	if err := self.view.Prompt(agent.Id().String(), prompt+list); err != nil {
		t.Fatal(err)
	}
	events.until(t, "the first timed calls", par17ToolEnd("read-copy-1"))
	if _, hedge := par16Limits(t, events); !par16Near(hedge, par16LargeP95) {
		t.Fatalf("the laptop's first calls hedge at %s, not the catalog's p95", hedge)
	}
	events.until(t, "the fiftieth timed call", par17ToolEnd(last))
	if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
		t.Fatalf("the timed run ended as %q: %s", reason, message)
	}
	if _, hedge := par16Limits(t, events); hedge <= 0 || par16LargeP95/2 < hedge {
		t.Fatalf("after %d calls of its own the laptop hedges at %s", turns, hedge)
	}
	self.close(t, agent, workspace)
}

// The catalog as the app and the terminal show it: each measured model's settings beside its strength.
func (self *par16Dana) catalog(t testing.TB, ctx context.Context, measuredOn string, measured ...*par16Measured) {
	t.Helper()
	encoded, err := self.app.Models().Catalog()
	if err != nil {
		t.Fatal(err)
	}
	listing := &sidecar.InferModelsListing{}
	if err := json.Unmarshal([]byte(encoded), listing); err != nil {
		t.Fatal(err)
	}
	entries := map[string]*sidecar.InferModelsEntry{}
	for _, entry := range listing.Entries {
		entries[entry.Alias] = entry
	}
	for _, one := range measured {
		want := one.change(t, measuredOn)
		entry := entries["chutes-"+string(one.style)]
		if entry == nil || !entry.Signed || !entry.Measured || entry.HarnessStrength != want.HarnessStrength || entry.HarnessSettings == nil || *entry.HarnessSettings != *want.HarnessSettings {
			t.Fatalf("the app's catalog shows %s as %+v", one.style, entry)
		}
		output, err := self.cli.command(ctx, self.cli.executable, "models", "show", "chutes-"+string(one.style)).CombinedOutput()
		if err != nil {
			t.Fatalf("ur models show: %v: %s", err, output)
		}
		shown := string(output)
		self.closing.Screens().Showed("laptop", "ur models show", shown)
		self.closing.Screens().Says("laptop", "ur models show", "settings measured "+measuredOn)
		lines := []string{fmt.Sprintf("harness: %s (measured %s)", want.HarnessStrength, measuredOn), "settings measured " + measuredOn + ":",
			fmt.Sprintf("wait for a command up to: %s", time.Duration(want.HarnessSettings.JobForegroundMs)*time.Millisecond)}
		for name, on := range one.report.Enabled {
			words := par16SettingWords[name]
			if words == "" {
				t.Fatalf("the test has no words for the setting %s", name)
			}
			lines = append(lines, words+": "+map[bool]string{true: "on", false: "off"}[on])
		}
		for _, line := range lines {
			if !strings.Contains(shown, line) {
				t.Errorf("ur models show lacks %q for %s:\n%s", line, one.style, shown)
			}
		}
	}
	if fresh := entries["chutes-"+par16Fresh]; fresh == nil || fresh.Measured || fresh.HarnessSettings != nil {
		t.Fatalf("the catalog shows measurements of a model the bench has not seen: %+v", fresh)
	}
}

// What ur models show calls each setting that the bench measures.
var par16SettingWords = map[string]string{
	"ask_and_continue": "go on while a question waits", "batch_reminders": "remind it to do steps together", "jobs": "run long commands in the background",
	"park_calls": "go on while an answer waits", "push_child_answers": "hand it other agents' answers as they come", "step_reviews": "have each step reviewed",
}

// What each strength is taught: the prompt of a strong harness says it, a weak one's does not, and the launch tool's
// description says it in both.
func (self *par16Dana) taught(t testing.TB) {
	t.Helper()
	seen := map[bool]int{}
	for _, call := range self.model.Calls() {
		weak := call.Name == "chutes-"+string(par16Weak)+"-off"
		system := ""
		for _, message := range call.Request.Messages {
			if message.Role == sidecar.InferRoleSystem {
				system += message.Text()
			}
		}
		if strings.Contains(system, par16Taught) == weak {
			t.Fatalf("%s is taught to run its work side by side in its prompt: %t", call.Name, !weak)
		}
		for _, tool := range call.Request.Tools {
			if tool.Name != sidecar.HarnessToolAgentLaunch {
				continue
			}
			for _, words := range []string{par16Reminder, "Give the child what it needs", "go on with what doesn't need it", "Never poll"} {
				if !strings.Contains(tool.Description, words) {
					t.Fatalf("%s's %s does not say %q", call.Name, tool.Name, words)
				}
			}
			seen[weak]++
		}
	}
	if seen[true] == 0 || seen[false] == 0 {
		t.Fatalf("the launch tool's words were read in %d weak and %d strong requests", seen[true], seen[false])
	}
}

// Dana's laptop on a policy that lists the three models before the bench measured them, and that policy.
func newPar16Dana(t testing.TB, ctx context.Context, world *directComputeWorld, closing *caseClose, executable string, first map[par16Style]*par16Measured) (*par16Dana, *computetest.FakeSignedPolicy) {
	t.Helper()
	installBotHiringTee(t, ctx, world)
	signed := parSignTeePolicy(t, world, 1, func(*sidecar.ComputePolicyModel) []*sidecar.ComputePolicyModel {
		rows := []*sidecar.ComputePolicyModel{{Model: par16Fresh, Family: "synthetic-fresh", ProviderModelId: sidecar.NewId().String()}}
		for _, style := range []par16Style{par16Strong, par16Single, par16Weak} {
			rows = append(rows, &sidecar.ComputePolicyModel{Model: string(style), Family: "synthetic-" + string(style), ProviderModelId: first[style].report.Provenance.ModelVersion})
		}
		return rows
	})
	prices := map[string]int64{par16Fresh: 1_000_000_000}
	for style := range first {
		prices[string(style)] = 1_000_000_000
	}
	parPublishTeeModels(t, ctx, world, prices)
	model, err := computetest.NewScriptedModel(nil)
	if err != nil {
		t.Fatal(err)
	}
	parDeskExplain(t, model)
	caller := parPaidLaptop(t, ctx, world, "dana-models", &parTeeModels{clock: world.clock, model: model, firstToken: par16OwnFirstToken})
	// a run takes its session's claim in the member's own vault before it starts
	prepareUserBotFileRecord(ctx, t, caller.device.Sidecar())
	privacy := world.T3().Net().Capture()
	dana := &par16Dana{parDesk: newParDesk(t, ctx, executable, caller.device.Sidecar()), closing: closing, world: world, caller: caller, model: model,
		privacy: privacy, canary: privacy.CanaryText("PAR-16 private practice note")}
	dana.harness.ObserveCallsForTest(func(ctx context.Context, tool string) {
		if written := dana.write.Load(); written != nil && tool == "write" {
			select {
			case <-*written:
			case <-ctx.Done():
			}
		}
	})
	return dana, signed
}

// The release reaches Dana: before it every mechanism is on, after it each model runs as the bench set it, and a second
// release changes the next run again.
func runPar16Ship(t *testing.T, stock *parDeskStock, first map[par16Style]*par16Measured, second *par16Measured) {
	t.Helper()
	closing := openParClose(t, "PAR-16", "the case is about how its runs wait, and the close holds the compute accounts to their own lots and charges",
		"its runs are the Harness's ordinary ones, whose signed record PAR-15 and PAR-17 read back")
	executable := parDeskExecutable(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		dana, signed := newPar16Dana(t, ctx, world, closing, executable, first)
		checkpoint := func(index uint64) {
			if stock.cutsAt(index, 3) {
				// the broker restarts between two runs: the settings are the policy's, which the laptop holds
				restartParBroker(t, ctx, world, dana.caller.device, stock, nil)
			}
		}

		dana.asks(t, ctx, par16Fresh, false, true, 30*time.Second)
		checkpoint(0)
		released := dana.release(t, ctx, signed, par16FirstRelease, first[par16Strong], first[par16Single], first[par16Weak])
		dana.catalog(t, ctx, par16FirstRelease, first[par16Strong], first[par16Single], first[par16Weak])
		dana.asks(t, ctx, string(par16Weak), true, false, first[par16Weak].report.Foreground)
		dana.asks(t, ctx, string(par16Single), false, true, 30*time.Second)
		checkpoint(1)
		dana.reads(t, ctx, "dana-reminded", string(par16Single), true)
		dana.times(t, ctx)
		dana.release(t, ctx, released, par16SecondRelease, second)
		checkpoint(2)
		dana.catalog(t, ctx, par16SecondRelease, second)
		dana.reads(t, ctx, "dana-unreminded", string(par16Single), false)
		dana.taught(t)

		// nothing of Dana's runs is in what the bench read or wrote, nor at any service
		reports := []any{second}
		for _, one := range first {
			reports = append(reports, one.report, one.probes)
		}
		encoded, err := json.Marshal(append(reports, second.report, second.probes, world.policy.Policy))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), dana.canary) {
			t.Fatal("Dana's note reached the bench's reports")
		}
		stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, capture := range []*sidecartest.PrivacyCapture{dana.privacy, world.serviceLog} {
			for _, finding := range capture.Scan() {
				t.Errorf("Dana's private text %s appeared in %s as %s", finding.Needle, finding.Class, finding.Form)
			}
		}
		if len(stores.Errors()) != 0 {
			t.Fatalf("the stores' capture failed: %v", stores.Errors())
		}
		if left := dana.folders(t); len(left) != 0 {
			t.Fatalf("Dana's closed agents left %v", left)
		}
		closing.finish(ctx, t)
	})
}

// The bench's second release of the single-call model, whose new version drops a note when it is reminded.
func measurePar16Second(t *testing.T, version string) *par16Measured {
	t.Helper()
	pins := par16Pins(par16Single, version, par16SecondRelease)
	_, report := measurePar16(t, par16Reminded, pins)
	decision := report.Decisions["batch_reminders"]
	if report.Enabled["batch_reminders"] || decision.Off.Success <= decision.On.Success {
		t.Fatalf("a model hurt by the reminder keeps it: %+v", decision)
	}
	return &par16Measured{style: par16Single, report: report, probes: probePar16(t, pins)}
}

// Measures the three models once each.
func measurePar16Models(t *testing.T) map[par16Style]*par16Measured {
	t.Helper()
	measured := map[par16Style]*par16Measured{}
	runs := map[string]bool{}
	for _, style := range []par16Style{par16Strong, par16Single, par16Weak} {
		pins := par16Pins(style, sidecar.NewId().String(), par16FirstRelease)
		_, report := measurePar16(t, style, pins)
		checkPar16Report(t, style, report)
		measured[style] = &par16Measured{style: style, report: report, probes: probePar16(t, pins)}
		runs[report.Provenance.ModelVersion] = true
	}
	if len(runs) != 3 || !slices.Contains(harnessbench.TaskIds(harnessbench.MilestoneM11), measured[par16Weak].report.Tasks[0].TaskId) {
		t.Fatal("the bench did not measure three models on its named tasks")
	}
	return measured
}
