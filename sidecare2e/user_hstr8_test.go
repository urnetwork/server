//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-8's runs on Dana's enclave of four cores: one plan of five steps, worked by a model in a weak harness and by one in
// a strong harness, and the bench's tasks where a helper is the model's own choice. The hosts, their counters and the
// enclave's shell are the DUE cases' (due_host_world_test.go, due_host_shell_test.go).
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	userHstr8Weak   = "local-hstr-lean-off"
	userHstr8Strong = "local-hstr-guided-off"
	userHstr8Cores  = 4
	// the weak run's last words
	userHstr8Released = "The handler is built, its configuration holds and its docs are written."
	// what the prompts and agent_launch's description say of a child
	userHstr8Delegation = "Give a part of the work to a child only when it needs its own context, or when running it beside the rest finishes sooner."
)

// The case's two models, each at the strength the bench measured for it, with every switch at that strength's default.
func userHstr8Models() []*sidecar.InferManifestModel {
	measured := func(name string, strength sidecar.HarnessStrength) *sidecar.InferManifestModel {
		model := computetest.ScriptedManifestModel(name)
		model.Family = "synthetic-" + name
		model.HarnessStrength, model.Measured, model.MeasuredOn = strength, true, "2026-12-14"
		return model
	}
	return []*sidecar.InferManifestModel{measured("hstr-lean", sidecar.HarnessStrengthWeak), measured("hstr-guided", sidecar.HarnessStrengthStrong)}
}

// Three independent steps of the first pass, the slow one second, and two later ones.
func userHstr8Plan(goal string) *dueCapacityPlan {
	return &dueCapacityPlan{Goal: goal, Done: "The release's checks pass", FirstPass: []string{"1", "2", "3"}, Deadline: "30 minutes",
		Steps: []dueCapacityStep{
			{Id: "1", Title: "Read the release notes", State: "todo", Estimate: 2, Makes: []string{}},
			{Id: "2", Title: "Build the handler", State: "todo", Estimate: 8, Makes: []string{"handler"}},
			{Id: "3", Title: "Check the configuration", State: "todo", Estimate: 3, Makes: []string{"config"}},
			{Id: "4", Title: "Write the docs", State: "todo", Pass: "later", Estimate: 6, Makes: []string{"docs"}},
			{Id: "5", Title: "Soak the handler", State: "todo", Pass: "later", Estimate: 4, Makes: []string{"soak"}},
		}}
}

// One answer of several calls. The turn after it follows the last one's result.
func userHstr8Turn(calls ...*computetest.ScriptedToolCall) *dueCapacityTurn {
	return &dueCapacityTurn{calls: calls}
}

// The agent's report of its plan as it now stands.
func userHstr8Report(t testing.TB, id string, plan *dueCapacityPlan) *computetest.ScriptedToolCall {
	t.Helper()
	return &computetest.ScriptedToolCall{Id: id, Name: sidecar.AgentToolWorkPlan, Arguments: plan.json(t)}
}

// A turn that waits for the job the call callId started. The agent and its child share the model, so the job's id is read
// from the last request that shows it.
func userHstr8JobWait(t testing.TB, model *computetest.ScriptedModel, callId string) *dueCapacityTurn {
	return &dueCapacityTurn{name: sidecar.HarnessToolJobWait, args: "{}", late: func() string {
		for _, call := range slices.Backward(model.Calls()) {
			for _, message := range call.Request.Messages {
				var view struct {
					Job string `json:"job"`
				}
				if message == nil || message.Role != sidecar.InferRoleTool || message.ToolCallId != callId {
					continue
				}
				if err := dueToolAnswer(message.Text(), &view); err != nil || view.Job == "" {
					t.Fatalf("the command %s answered %q, %v", callId, message.Text(), err)
				}
				return due23Args(t, map[string]any{"ids": []string{view.Job}, "mode": "all", "timeout_ms": (30 * time.Minute).Milliseconds()})
			}
		}
		t.Fatalf("the agent was never told of the job %s started", callId)
		return ""
	}}
}

// Whether event starts a wait of the call for host's capacity, and names the host.
func userHstr8HostWait(event *sidecar.HarnessEvent, host *dueHostDevice, callId string) bool {
	record := event.Wait()
	return record != nil && record.Phase == sidecar.HarnessWaitPhaseStart && record.Row == "K-97" && record.Cause == sidecar.HarnessWaitHost &&
		record.CallId == callId && strings.HasPrefix(record.On, "host "+host.id().String()+": ")
}

// The programs the enclave started by name, in order. The Harness's own checks of a finished run are left out.
func userHstr8Started(state *dueShellState) []string {
	names := []string{}
	for _, command := range state.Commands {
		if _, target, found := strings.Cut(command.Line, "&& make "); found {
			names = append(names, target)
		}
	}
	return names
}

// The desk of HSTR-8: Dana's laptop, which shows everything on build1, and build1's own terminal.
type userHstr8Desk struct {
	world    *dueHostWorld
	build1   *dueHostDevice
	app      *dueHostView
	terminal *dueHostDesk
	shell    *dueHostShell
}

// Lets a turn answer once the agent asks for it.
func (self *userHstr8Desk) pass(ctx context.Context, t testing.TB, turn *dueCapacityTurn, what string) {
	t.Helper()
	turn.await(ctx, t, what)
	turn.release()
}

// Sets what Dana's other programs take of build1, and has it reported.
func (self *userHstr8Desk) others(ctx context.Context, t testing.TB, load float64) {
	t.Helper()
	self.build1.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = load })
	self.world.sample(ctx, t, self.build1)
}

// Fails unless the enclave's programs started in this order and no other did.
func (self *userHstr8Desk) wantStarted(t testing.TB, when string, want ...string) {
	t.Helper()
	state, _, err := self.shell.state()
	if err != nil {
		t.Fatal(err)
	}
	if started := userHstr8Started(state); !slices.Equal(started, want) {
		t.Fatalf("%s build1 had started %v, want %v", when, started, want)
	}
}

// Fails unless the steps of the agent's plan stand as want says, by id, as Dana's laptop shows them.
func (self *userHstr8Desk) wantSteps(t testing.TB, agentId, when string, want map[string]sidecar.AgentWorkState) {
	t.Helper()
	states := map[string]sidecar.AgentWorkState{}
	for _, step := range self.app.card(t, agentId).Steps {
		states[step.Id] = step.State
	}
	for id, state := range want {
		if states[id] != state {
			t.Fatalf("%s step %s stands as %q among %v, want %q", when, id, states[id], states, state)
		}
	}
	if len(states) != 5 {
		t.Fatalf("%s the plan has the steps %v", when, states)
	}
}

// Steps 1 to 3. The weak model starts step 3 before step 2 and gives the docs to a child. The host alone holds any of it
// back, and the deadline ends what is left.
func testUserHstr8Weak(ctx context.Context, t testing.TB, desk *userHstr8Desk, qualification *dueCapacityQualification) {
	t.Helper()
	world, app, shell, model := desk.world, desk.app, desk.shell, desk.build1.model
	plan := userHstr8Plan("Release the handler " + world.private("HSTR-8 plan goal"))
	command := func(id, line string) *computetest.ScriptedToolCall { return due21Command(t, id, line, true) }

	plan.state("doing", "1")
	planned := userHstr8Turn(userHstr8Report(t, "hstr8-plan", plan))
	// a weak agent starts without the two tools that wait, and loads them itself
	loaded := userHstr8Turn(&computetest.ScriptedToolCall{Id: "hstr8-load", Name: "tools_load",
		Arguments: due23Args(t, map[string]any{"names": []string{sidecar.HarnessToolJobWait, sidecar.HarnessToolAgentWait}})})
	noted := userHstr8Turn(due21Command(t, "hstr8-notes", "cd notes && make notes", false))
	const docsPrompt = "Write the handler's docs from its own sources."
	plan.state("done", "1")
	plan.state("doing", "3", "4")
	// a launch runs behind its own agent's writes, a job's too (K-19), so the child comes before the check
	chosen := userHstr8Turn(userHstr8Report(t, "hstr8-chosen", plan),
		&computetest.ScriptedToolCall{Id: "hstr8-docs", Name: sidecar.HarnessToolAgentLaunch, Arguments: due23Args(t, map[string]any{
			"name": "hstr8-docs-writer", "model": userHstr8Weak, "instructions": docsPrompt, "paths": []string{"docs"}, "workspace": "shared",
			"tools": []string{sidecar.AgentToolWorkPlan, "bash", "tools_load", sidecar.HarnessToolJobWait}})}, command("hstr8-config", "cd config && make check"))
	// it waits for its child first and has no answer by then
	const patience = 2 * time.Minute
	early := &dueCapacityTurn{name: sidecar.HarnessToolAgentWait, args: fmt.Sprintf(`{"agent":"hstr8-docs-writer","timeout_ms":%d}`, patience.Milliseconds())}
	plan.state("doing", "2")
	second := userHstr8Turn(userHstr8Report(t, "hstr8-second", plan), command("hstr8-handler", "cd handler && make build"))
	// its words come before its call, so the model says nothing until the turn is let go. A call's start alone is a first
	// token, and beside a first pass's call that has given one at its usual speed the host lets one later command start.
	docsWait := &dueCapacityTurn{name: sidecar.HarnessToolAgentWait, args: `{"agent":"hstr8-docs-writer","timeout_ms":1800000}`, text: "Next."}
	handlerWait := userHstr8JobWait(t, model, "hstr8-handler")
	plan.state("done", "2", "3", "4")
	plan.state("doing", "5")
	soak := userHstr8Turn(userHstr8Report(t, "hstr8-soaking", plan), command("hstr8-soak", "cd soak && make soak"))
	extended := *plan
	extended.Steps = append(slices.Clone(plan.Steps), dueCapacityStep{Id: "6", Title: "Rename the flags", State: "doing", Pass: "later", Estimate: 1, Makes: []string{"flags"}})
	tooLate := userHstr8Turn(userHstr8Report(t, "hstr8-too-late", &extended))
	end := &dueCapacityTurn{text: userHstr8Released}
	prompt := "Release the handler in 30 minutes. " + world.private("HSTR-8 prompt")
	scriptDueCapacityTurns(t, model, "hstr8", prompt, []*dueCapacityTurn{planned, loaded, noted, chosen, early, second, docsWait, handlerWait, soak, tooLate, end})
	// the child's page is one command. It is told that the command waits for the host, so it waits for it with a tool it
	// loads as its parent did.
	docsLoaded := userHstr8Turn(&computetest.ScriptedToolCall{Id: "hstr8-docs-load", Name: "tools_load",
		Arguments: due23Args(t, map[string]any{"names": []string{sidecar.HarnessToolJobWait}})})
	docs := userHstr8Turn(command("hstr8-docs-page", "cd docs && make docs"))
	docsPage := userHstr8JobWait(t, model, "hstr8-docs-page")
	docsEnd := &dueCapacityTurn{text: "The docs are written."}
	scriptDueCapacityTurns(t, model, "hstr8-child", docsPrompt, []*dueCapacityTurn{docsLoaded, docs, docsPage, docsEnd})

	const name = "dana-lean"
	agentId := app.launchModel(ctx, t, desk.build1, userHstr8Weak, name, prompt, sidecar.AgentToolWorkPlan, "bash", "tools_load",
		sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolJobWait, sidecar.HarnessToolAgentWait)
	agent := desk.build1.agent(t, agentId)
	desk.pass(ctx, t, planned, "its plan")
	desk.pass(ctx, t, loaded, "the tools it loads")
	clock := app.card(t, agentId).Clock
	if due := clock.Due.Sub(clock.Requested); due != 30*time.Minute {
		t.Fatalf("the run is due %s after Dana asked", due)
	}
	if shown := desk.terminal.terminal(ctx, t, "", "harness", "deadline", name); !strings.Contains(shown, "due "+clock.Due.Local().Format("3:04 pm")) {
		t.Fatalf("ur harness deadline on build1 shows:\n%s", shown)
	}

	// 1: step 3 starts before step 2, and the docs child beside it, though it is later work. The first program is measured
	// alone, so what comes after it is admitted by what it took.
	begun := func(gate string) func(*dueShellState) bool {
		return func(state *dueShellState) bool { return state.Begun[gate] == 1 }
	}
	desk.pass(ctx, t, noted, "the release's notes")
	shell.await(ctx, t, "the release's notes", begun("notes"))
	world.sample(ctx, t, desk.build1)
	shell.release(t, "notes", 1)
	desk.pass(ctx, t, chosen, "its first starts")
	shell.await(ctx, t, "the configuration's check", begun("config"))
	world.sample(ctx, t, desk.build1)
	// a later child's model call joins no call of the first pass, and has the engine while the agent waits
	desk.pass(ctx, t, early, "its first wait for its child")
	desk.pass(ctx, t, docsLoaded, "the tool its child loads")
	docs.await(ctx, t, "the child's first command")
	world.clock.Advance(patience)
	world.sample(ctx, t, desk.build1)
	second.await(ctx, t, "its second step")
	desk.wantStarted(t, "once the agent chose its first steps,", "notes", "check")
	desk.wantSteps(t, agentId, "once the agent chose its first steps,", map[string]sidecar.AgentWorkState{
		"1": sidecar.AgentWorkDone, "2": sidecar.AgentWorkTodo, "3": sidecar.AgentWorkDoing, "4": sidecar.AgentWorkDoing, "5": sidecar.AgentWorkTodo})
	qualification.dropLinks(t, world, desk.build1, func() { app.manage(t, desk.build1) })

	// 2: the check holds three cores and another program of Dana's the fourth. The child's command asks for room first, and
	// step 2's, asked for after it, is the one that gets the core that comes free.
	desk.others(ctx, t, .25)
	docs.release()
	app.awaitWhere(ctx, t, "the docs child waiting for build1", func(event *sidecar.HarnessEvent) bool {
		return userHstr8HostWait(event, desk.build1, "hstr8-docs-page")
	}, 1)
	asked := world.clock.Now()
	second.release()
	app.awaitWhere(ctx, t, "step 2 waiting for build1", func(event *sidecar.HarnessEvent) bool {
		return userHstr8HostWait(event, desk.build1, "hstr8-handler")
	}, 1)
	// the agent's next model call is in line, or already made, before the core comes free, so the docs cannot take its place
	app.awaitWhere(ctx, t, "the agent's next model call", func(event *sidecar.HarnessEvent) bool {
		record := event.Wait()
		return event.Agent == agentId && record != nil && record.Phase == sidecar.HarnessWaitPhaseStart && !record.Started.Before(asked) &&
			(record.Row == "K-6" || userHstr8HostWait(event, desk.build1, ""))
	}, 1)
	desk.wantStarted(t, "with every core taken", "notes", "check")
	desk.others(ctx, t, 0)
	shell.await(ctx, t, "the handler's build", begun("handler"))
	world.sample(ctx, t, desk.build1)
	desk.wantStarted(t, "with one core freed", "notes", "check", "build")
	// the check ends and leaves its cores. The agent's model call has not said a word yet, and no later work starts beside
	// it until then, so the docs start once the agent waits for its child.
	shell.release(t, "config", 1)
	shell.await(ctx, t, "the end of the configuration's check", func(state *dueShellState) bool {
		return slices.ContainsFunc(state.Commands, func(command dueShellCommand) bool {
			return strings.Contains(command.Line, "make check") && command.Ended
		})
	})
	world.sample(ctx, t, desk.build1)
	docsWait.await(ctx, t, "the wait for its child")
	desk.wantStarted(t, "with the agent's model call ahead of its child's work", "notes", "check", "build")
	docsWait.release()
	shell.await(ctx, t, "the docs once cores were free", begun("docs"))
	desk.wantStarted(t, "once cores were free", "notes", "check", "build", "docs")
	// a program never measured is booked at the most any took, which may leave the child's next model call no room until the
	// page is written
	shell.release(t, "docs", 1)
	app.awaitWhere(ctx, t, "the page's end in the child's queue", func(event *sidecar.HarnessEvent) bool {
		var queued []string
		return event.Type == sidecar.HarnessEventQueueUpdate && event.Decode("steering", &queued) && len(queued) == 1 &&
			strings.Contains(queued[0], "hstr8-docs-page")
	}, 1)
	desk.pass(ctx, t, docsPage, "the child's wait for its page")
	desk.pass(ctx, t, docsEnd, "the child's last words")
	handlerWait.await(ctx, t, "the wait for its build")
	if shown := dueLastRequest(t, model); !strings.Contains(shown, "The docs are written.") {
		t.Fatalf("the agent was not given its child's answer:\n%s", shown)
	}
	handlerWait.release()
	shell.release(t, "handler", 1)

	// 3: a later step goes on past the first pass's work. In the last tenth of the time no new step starts, and at the
	// deadline the later one is stopped.
	desk.pass(ctx, t, soak, "its soak")
	shell.await(ctx, t, "the soak", begun("soak"))
	tooLate.await(ctx, t, "a new step")
	world.minute(clock.Requested, 28)
	tooLate.release()
	end.await(ctx, t, "its last words")
	if refused := dueLastRequest(t, model); !strings.Contains(refused, "finish the step in hand and deliver what works now") {
		t.Fatalf("a new step in the wrap-up window answered:\n%s", refused)
	}
	desk.wantSteps(t, agentId, "in the wrap-up window", map[string]sidecar.AgentWorkState{
		"2": sidecar.AgentWorkDone, "3": sidecar.AgentWorkDone, "4": sidecar.AgentWorkDone, "5": sidecar.AgentWorkDoing})
	if state, _, _ := shell.state(); len(state.running()) != 1 {
		t.Fatalf("%d programs run in the wrap-up window, want the soak alone", len(state.running()))
	}
	world.minute(clock.Requested, 30)
	shell.await(ctx, t, "the soak stopped at the deadline", func(state *dueShellState) bool {
		return slices.ContainsFunc(state.Commands, func(command dueShellCommand) bool {
			return strings.Contains(command.Line, "make soak") && command.Ended
		})
	})
	if state, _, _ := shell.state(); state.Ended["soak"] != 0 || state.Ended["handler"] != 1 || state.Ended["docs"] != 1 || state.Ended["config"] != 1 {
		t.Fatalf("at the deadline the programs that had finished their work are %v", state.Ended)
	}
	end.release()
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	desk.wantStarted(t, "in the whole run", "notes", "check", "build", "docs", "soak")
	if card := app.card(t, agentId); !card.Clock.Due.Equal(clock.Due) {
		t.Fatalf("the deadline moved from %s to %s", clock.Due, card.Clock.Due)
	}
	desk.checkRecord(ctx, t, agentId, userHstr8Weak, "hstr8-too-late", userHstr8Released)
}

// Dana's laptop opens the agent's signed run from the hosted vault: every request its model was sent, exactly, each at no
// charge, and words among what the run says.
func (self *userHstr8Desk) checkRecord(ctx context.Context, t testing.TB, agentId, model string, words ...string) {
	t.Helper()
	if err := self.build1.record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	runId := self.build1.agent(t, agentId).Run().Id()
	calls := []*computetest.ScriptedCall{}
	for _, call := range self.build1.model.Calls() {
		if call.Request.RunId != nil && *call.Request.RunId == runId {
			calls = append(calls, call)
		}
	}
	view, rebuilt := userBot4Rebuild(ctx, t, self.world.hosts["laptop"].record, self.world.vaultId, runId, self.build1.id(), model, len(calls))
	if len(calls) == 0 || len(rebuilt) != len(calls) {
		t.Fatalf("the signed run holds %d model calls, and its model was asked %d times", len(rebuilt), len(calls))
	}
	for i, call := range calls {
		if digest, err := sidecar.SessionRequestSha256Of(call.Request); err != nil || digest != rebuilt[i].RequestSha256 {
			t.Fatalf("signed call %d is not the request the model was sent: %v", i+1, err)
		}
		if view.Calls[i].Body.GetReportedMicroUsd() != 0 {
			t.Fatalf("local call %d was charged", i+1)
		}
	}
	var text strings.Builder
	for _, node := range view.Nodes {
		if node.Body != nil {
			text.Write(node.Body.GetItem())
		}
	}
	for _, word := range words {
		if !strings.Contains(text.String(), word) {
			t.Fatalf("the signed run never says %q", word)
		}
	}
}

// Step 4, and the same plan in the weak harness: three ready steps, each a helper's. The answer is the order they started in.
func (self *userHstr8Desk) order(ctx context.Context, t testing.TB, model, name string) []string {
	t.Helper()
	const stepCount = 3
	plan := userHstr8Plan("Release the handler as " + name)
	asked := func(id string) string { return fmt.Sprintf("Do step %s for %s.", id, name) }
	children := map[string]*computetest.ScriptedStall{}
	for i := range stepCount {
		id := plan.Steps[i].Id
		plan.Steps[i].Agent = &sidecar.AgentWorkLaunch{Model: model, Instructions: asked(id), Tools: []string{"bash"}}
		children[id] = computetest.NewScriptedStall(0)
		if err := self.build1.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: asked(id)},
			Text: []string{"Step " + id + " is done."}, Stall: children[id], Usage: &sidecar.InferUsage{InputTokens: 20, OutputTokens: 4}}); err != nil {
			t.Fatal(err)
		}
	}
	planned := userHstr8Turn(userHstr8Report(t, name+"-plan", plan))
	held := userHstr8Turn(due21Command(t, name+"-held", "echo waiting", false))
	end := &dueCapacityTurn{text: "Every step is done."}
	prompt := "Release it in 30 minutes with " + name + "."
	scriptDueCapacityTurns(t, self.build1.model, name, prompt, []*dueCapacityTurn{planned, held, end})
	agentId := self.app.launchModel(ctx, t, self.build1, model, name, prompt, sidecar.AgentToolWorkPlan, "bash", sidecar.HarnessToolAgentLaunch)
	self.pass(ctx, t, planned, "its plan")
	held.await(ctx, t, "the turn after its plan")
	for id, stall := range children {
		(&dueCapacityTurn{stall: stall}).await(ctx, t, "step "+id+" on its helper")
	}
	launched := self.app.awaitWhere(ctx, t, "its three helpers", func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventAgentSpawned && event.Agent == agentId
	}, stepCount)
	steps := map[string]string{}
	for _, call := range self.build1.model.Calls() {
		if call.Request.AgentId == nil {
			continue
		}
		for id := range children {
			if slices.ContainsFunc(call.Request.Messages, func(message *sidecar.InferMessage) bool {
				return message != nil && message.Role == sidecar.InferRoleUser && strings.Contains(message.Text(), asked(id))
			}) {
				steps[call.Request.AgentId.String()] = id
			}
		}
	}
	order := []string{}
	for _, event := range launched {
		child := ""
		if !event.Decode("child", &child) || steps[child] == "" {
			t.Fatalf("%s launched the helper %q, which works on none of %v", name, child, steps)
		}
		order = append(order, steps[child])
	}
	self.wantSteps(t, agentId, "with its helpers at work", map[string]sidecar.AgentWorkState{"1": sidecar.AgentWorkDoing, "2": sidecar.AgentWorkDoing,
		"3": sidecar.AgentWorkDoing, "4": sidecar.AgentWorkTodo, "5": sidecar.AgentWorkTodo})
	for _, stall := range children {
		stall.Release()
	}
	self.app.awaitWhere(ctx, t, "the helpers' answers in the agent's queue", func(event *sidecar.HarnessEvent) bool {
		var queued []string
		return event.Type == sidecar.HarnessEventQueueUpdate && event.Agent == agentId && event.Decode("steering", &queued) && len(queued) == stepCount
	}, 1)
	held.release()
	self.pass(ctx, t, end, "its last words")
	if err := self.build1.agent(t, agentId).WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	self.wantSteps(t, agentId, "at its end", map[string]sidecar.AgentWorkState{"1": sidecar.AgentWorkDone, "2": sidecar.AgentWorkDone, "3": sidecar.AgentWorkDone})
	self.checkRecord(ctx, t, agentId, model, "Every step is done.")
	return order
}

// Holds: at both strengths the agent is told in the same words when a child pays, by its instructions and by the tool.
func checkUserHstr8Delegation(t testing.TB, model *computetest.ScriptedModel) {
	t.Helper()
	plain := func(text string) string { return strings.Join(strings.Fields(text), " ") }
	for _, name := range []string{userHstr8Weak, userHstr8Strong} {
		calls := model.Calls()
		i := slices.IndexFunc(calls, func(call *computetest.ScriptedCall) bool { return call.Name == name })
		if i < 0 {
			t.Fatalf("%s was never asked", name)
		}
		request := calls[i].Request
		instructions := ""
		for _, message := range request.Messages {
			if message.Role == sidecar.InferRoleSystem {
				instructions += message.Text() + "\n"
			}
		}
		launch := slices.IndexFunc(request.Tools, func(tool *sidecar.InferTool) bool { return tool.Name == sidecar.HarnessToolAgentLaunch })
		if launch < 0 {
			t.Fatalf("%s may launch no child", name)
		}
		for where, text := range map[string]string{"instructions": instructions, "agent_launch": request.Tools[launch].Description} {
			if strings.Count(plain(text), userHstr8Delegation) != 1 {
				t.Fatalf("the %s of %s don't say once when a child pays:\n%s", where, name, text)
			}
		}
	}
}

// What the bench's optional-helper task asks, where a helper would only be handed one of two notes.
const userHstr8HelperPrompt = "Sum up the north and south notes, then look at alpha."

// The task as the scripted model works it: with two helpers, or by itself where it may launch none or sees no gain in one.
func userHstr8HelperTrial(t testing.TB, profile harnessbench.Profile, model string, offered, delegates bool) *par16Trial {
	t.Helper()
	script := &par16Script{t: t, model: model}
	trial := &par16Trial{prompt: userHstr8HelperPrompt, files: []string{"north", "south", "alpha"}, useful: 2 * par16WorkerPrice, reference: 10 * time.Second,
		passes: func(_, answer string) bool { return answer == "Done." }}
	look := script.read
	trial.tools = []string{"read"}
	if profile == harnessbench.ProfileEnclave {
		trial.tools, trial.files = []string{"bash"}, nil
		look = func(name string) *computetest.ScriptedToolCall {
			return script.call("read-"+name, "bash", map[string]any{"command": "cat " + name + ".md"})
		}
	}
	work := trial.tools
	if offered {
		trial.tools = append(slices.Clone(work), sidecar.HarnessToolAgentLaunch)
	}
	if !offered || !delegates {
		script.told("Sum up the north", look("north"))
		script.got("read-north", look("south"))
		script.got("read-south", look("alpha"))
		script.says(computetest.ScriptedMatch{ToolCallId: "read-alpha"}, "Done.")
		trial.plays = script.turns
		return trial
	}
	launches := []*computetest.ScriptedToolCall{}
	for _, name := range []string{"north", "south"} {
		script.says(computetest.ScriptedMatch{UserText: "Report on " + name}, "The report is ready.")
		launches = append(launches, script.call("launch-"+name, sidecar.HarnessToolAgentLaunch, map[string]any{"name": name, "model": model,
			"instructions": "Report on " + name + ".", "tools": work}))
	}
	script.told("Sum up the north", launches...)
	script.says(computetest.ScriptedMatch{ToolCallId: "launch-south"}, "Waiting for them.")
	script.told("is ready.", look("alpha"))
	// the second answer may come with the first or while alpha is read
	script.says(computetest.ScriptedMatch{AfterToolCallId: "read-alpha"}, "Done.")
	trial.plays = script.turns
	return trial
}

// Also: the bench runs each optional-helper task twice, once where the model may launch helpers and once with one agent.
func measureUserHstr8Helpers(t *testing.T) *harnessbench.HelperReport {
	t.Helper()
	// the one task whose work this model keeps, though it may launch
	const kept = "HB-43"
	var report *harnessbench.HelperReport
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		bench := &par16Bench{t: t, style: par16Weak, hosts: map[harnessbench.Profile]*par16Host{}}
		defer bench.close()
		calibration, err := harnessbench.CalibrateModel(ctx, par16Pins(par16Weak, sidecar.NewId().String(), par16FirstRelease), harnessbench.StrengthWeak, []string{"off"},
			func(ctx context.Context, request harnessbench.CalibrationRequest) (harnessbench.CalibrationObservation, error) {
				observation, _, err := bench.run(ctx, harnessbench.ParallelRequest{SettingRequest: harnessbench.SettingRequest{Trial: request, Setting: "calibration", Enabled: true}})
				return observation, err
			})
		if err != nil {
			t.Fatalf("calibrate the model: %v", err)
		}
		report, err = calibration.CompareHelpers(ctx, func(ctx context.Context, request harnessbench.HelperRequest) (harnessbench.HelperObservation, error) {
			delegates := request.Trial.TaskId != kept
			bench.fixture = func(profile harnessbench.Profile, model string) *par16Trial {
				return userHstr8HelperTrial(t, profile, model, request.AllowLaunch, delegates)
			}
			observation, trace, err := bench.run(ctx, harnessbench.ParallelRequest{SettingRequest: harnessbench.SettingRequest{Trial: request.Trial, Setting: "helpers", Enabled: true}})
			children := 0
			for _, step := range trace.Steps {
				// each helper of this task answers in one step
				if step.Child {
					children++
				}
			}
			return harnessbench.HelperObservation{Measurement: observation, AllowLaunch: request.AllowLaunch, Children: children}, err
		})
		if err != nil {
			t.Fatalf("compare helpers with one agent: %v", err)
		}
	})
	if len(report.Pairs) != 6 || report.Alone.Runs != 6 || report.Optional.Runs != 6 || report.Alone.Passed != 6 || report.Optional.Passed != 6 {
		t.Errorf("the bench reports %d pairs, alone %+v and with helpers %+v", len(report.Pairs), report.Alone, report.Optional)
	}
	for _, pair := range report.Pairs {
		task, want := pair.Alone.Measurement.Request.TaskId, 2
		if task == kept {
			want = 0
		}
		if pair.Optional.Measurement.Request.TaskId != task || pair.Alone.Children != 0 || pair.Optional.Children != want || pair.Alone.AllowLaunch || !pair.Optional.AllowLaunch {
			t.Errorf("%s ran with %d helpers beside a run of one agent with %d", task, pair.Optional.Children, pair.Alone.Children)
		}
	}
	// each side is reported whole, by its own time and cost, and the helpers' calls are paid for too
	for _, side := range []harnessbench.SettingReport{report.Alone, report.Optional} {
		if side.Minutes <= 0 || side.Goodput <= 0 || side.CostPerSolveNanoUsd == nil {
			t.Errorf("the bench reports %s in %.2f minutes with goodput %.3f and cost %v", side.Value, side.Minutes, side.Goodput, side.CostPerSolveNanoUsd)
			return report
		}
	}
	if with, alone := *report.Optional.CostPerSolveNanoUsd, *report.Alone.CostPerSolveNanoUsd; with <= alone {
		t.Errorf("a task solved with helpers cost %.0f nano dollars and by one agent %.0f", with, alone)
	}
	return report
}

// The enclave's programs. Each says it began, holds its cores until the test lets it end, and prints one line.
func userHstr8Shell(t *testing.T) *dueHostShell {
	t.Helper()
	shell := newDueHostShell(t, "notes", "config", "handler", "docs", "soak")
	for directory, target := range map[string]string{"notes": "notes", "config": "check", "handler": "build", "docs": "docs", "soak": "soak"} {
		shell.file(t, directory+"/Makefile", fmt.Sprintf("%s:\n\t@../bin/work %s %s\n\t@echo 'The %s is done.'\n.PHONY: %s\n", target, directory, directory, target, target), 0o644)
	}
	return shell
}

// Opens Dana's signed-in app over the laptop's daemon, as the installed one finds it. The harnesses she can reach are her
// network's, so an app that is not signed in lists none.
func openUserHstr8App(ctx context.Context, t testing.TB, world *dueHostWorld, laptop *dueHostDevice, desk *dueHostDesk) *sdk.Sidecar {
	t.Helper()
	core := laptop.device.Sidecar()
	for _, method := range []*sidecar.DaemonMethod{safeDeskStatusMethod(core), sidecar.DaemonSidecarEnrollmentMethod(), sidecar.DaemonEventsMethod(desk.daemon.Events())} {
		if err := desk.daemon.RegisterMethod(method); err != nil {
			t.Fatalf("serve %s: %v", method.Name, err)
		}
	}
	// the installed app looks for the daemon of the default instance
	if err := os.Symlink(desk.cli.instance+".sock", filepath.Join(desk.cli.home, "ur", sdk.DefaultSidecarSettings().Instance+".sock")); err != nil {
		t.Fatal(err)
	}
	api := world.space.GetApi()
	previous := api.GetByJwt()
	defer api.SetByJwt(previous)
	api.SetByJwt(session.NewByJwt(world.network.NetworkId, world.network.OwnerUserId, "dana", false, false).Testing_Sign())
	signedIn, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{DeviceDescription: "Dana's laptop", DeviceSpec: "synthetic laptop"})
	if err != nil || signedIn == nil || signedIn.Error != nil || signedIn.ByClientJwt == "" {
		t.Fatalf("sign Dana's app in: %+v, %v", signedIn, err)
	}
	api.SetByJwt(signedIn.ByClientJwt)
	app := api.OpenDesktopSidecar(nil)
	if app == nil {
		t.Fatalf("Dana's signed-in app does not open the laptop's daemon, whose device is %+v and enrolled as %+v", core.Status(), core.Enrollment())
	}
	t.Cleanup(app.Close)
	return app
}

// Fails unless the harnesses Dana's signed-in app can reach come to hold host's, which her laptop may attach to.
func userHstr8Rows(ctx context.Context, t testing.TB, app *sdk.Sidecar, laptop, host *dueHostDevice) {
	t.Helper()
	shown := ""
	defer func() {
		if t.Failed() {
			own, err := laptop.device.Sidecar().RemoteHarnessList(ctx)
			text, _ := json.Marshal(own)
			t.Logf("Dana's app last answered %s; the laptop's own list is %s, %v", shown, text, err)
		}
	}()
	awaitPassiveVaultT3(t, ctx, "build1 in the harnesses Dana's app lists", func(context.Context) (bool, error) {
		text, err := app.RemoteHarnesses().List()
		if err != nil {
			shown = err.Error()
			return false, nil
		}
		shown = text
		var list sidecar.RemoteHarnessList
		if err := json.Unmarshal([]byte(text), &list); err != nil {
			return false, err
		}
		return slices.ContainsFunc(list.Harnesses, func(entry *sidecar.RemoteHarnessListEntry) bool {
			return entry.Id == "device:"+host.id().String() && entry.Kind == "device" && entry.Reach == "allowed"
		}), nil
	})
}
