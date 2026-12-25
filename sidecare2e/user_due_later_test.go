//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-3's later step that waits for a core other programs keep busy, and DUE-5's later items done at once by helpers.
package sidecare2e

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

// DUE-3, also. The later step a weak model starts waits while other programs keep every core of the laptop busy, behind
// any first pass that waits for room. Dana sees what it waits for and a plan with the step still to do, and it starts
// once cores are idle.
func TestE2eUserDue3Busy(t *testing.T) {
	laptop := newDueHost(defaultDueHostSettings("laptop"))
	options := closeDueCase(t, "DUE-3", &dueOptions{Harness: func(settings *sidecar.HarnessSettings) { settings.SetHostMeterForTest(laptop) }})
	executable := dueTerminal(t)
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		desktop, closeDesktop := stack.desktop(ctx, t, executable)
		defer closeDesktop()
		stack.clock.advanceTo(t, stack.start)
		desktop.usedBefore(ctx, t, dueWeak)
		agent, closeAgent := desktop.openAgent(ctx, t, "weak-busy", dueWeak, "read", "write", "work_plan")
		defer closeAgent()
		script, plan := stack.script(dueWeak), dueOrderPlan("in 40 minutes")
		// what other programs take of the cores, read twice so that the first reading was handed on
		load := func(share float64) {
			t.Helper()
			laptop.set(func(sample *sidecar.HarnessHostSample) { sample.Load = share })
			for range 2 {
				count := laptop.measureCount()
				stack.clock.advanceTo(t, stack.clock.Now().Add(sidecar.DefaultHarnessSettings().Hosts.SampleInterval))
				laptop.awaitMeasure(ctx, t, count)
			}
		}
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", plan))
		word := stack.privacy.word("Dana's request")
		if err := agent.view.Prompt(agent.id, "Fix the login bug in 40 minutes. "+word); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, first)
		start := script.turn(t, "", dueCall(t, "start", "work_plan", plan.with(map[string]string{"4": "doing"})))
		first.stall.Release()
		script.request(ctx, t, start)
		load(1)
		next := script.turn(t, "I will go on after your word.")
		start.stall.Release()
		event, _ := agent.await(ctx, t, "the later step's wait for a core", func(event *sidecar.HarnessEvent) bool {
			wait := event.Wait()
			return wait != nil && wait.CallId == "start" && wait.Cause == sidecar.HarnessWaitHost && wait.Phase == sidecar.HarnessWaitPhaseStart
		})
		if wait := event.Wait(); wait.Row != "K-97" || wait.On != "host "+stack.laptop.Sidecar().Identity().SidecarId.String()+": CPU" {
			t.Fatalf("the later step waits as %+v", wait)
		}
		if steps := agent.steps(t); steps["4"].State != sidecar.AgentWorkTodo || steps["1"].State != sidecar.AgentWorkDoing || next.taken() {
			t.Fatalf("while no core is idle the plan stands as %+v", steps)
		}
		stack.interruptStore(t)
		load(.1)
		answered := script.request(ctx, t, next)
		if steps := agent.steps(t); steps["4"].State != sidecar.AgentWorkDoing {
			t.Fatalf("with idle cores the report answered %q and the plan stands as %+v", dueAnswer(t, answered, "start"), steps)
		}
		if stopped := agent.change(t, map[string]any{"stop": true}); !stopped.Stopped {
			t.Fatal("Stop now left the run open")
		}
		next.stall.Release()
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		stack.says(t, due26Laptop, due26RunView, word)
	})
}

// A scripted plan some of whose steps are done by helpers.
type dueHelpedPlan struct {
	duePlan
	Steps []dueHelpedStep `json:"steps"`
}

// A step with the helper that does it, where it has one.
type dueHelpedStep struct {
	dueStep
	Agent *dueHelpedAgent `json:"agent,omitempty"`
}

// The helper as the plan names it.
type dueHelpedAgent struct {
	Model        string   `json:"model"`
	Instructions string   `json:"instructions"`
	Tools        []string `json:"tools"`
}

// The plan with some steps in another state, each step named in models done by a helper on that model.
func dueHelped(plan duePlan, models, states map[string]string) dueHelpedPlan {
	helped := dueHelpedPlan{duePlan: plan}
	for _, step := range plan.with(states).Steps {
		var agent *dueHelpedAgent
		if model := models[step.Id]; model != "" {
			agent = &dueHelpedAgent{Model: model, Instructions: step.Title + ".", Tools: []string{"bash", "work_plan"}}
		}
		helped.Steps = append(helped.Steps, dueHelpedStep{dueStep: step, Agent: agent})
	}
	return helped
}

// The turn in which a helper plans its one page, writes it and reports it.
func (self *dueScript) helps(t testing.TB, id, page, text string) *dueTurn {
	t.Helper()
	plan := duePlan{Goal: "Make " + page, Done: "It is written.", FirstPass: []string{"page"}, Deadline: "with the run", Estimate: 2,
		Steps: []dueStep{{Id: "page", Title: "Write " + page, State: "doing", Pass: 1, Estimate: 2, Makes: []string{page}}}}
	return self.turn(t, "", dueCall(t, id+"-plan", "work_plan", plan), dueCall(t, id+"-write", "bash", map[string]string{"command": dueShellWrite(page, text)}),
		dueCall(t, id+"-written", "work_plan", plan.with(map[string]string{"page": "done"})))
}

// DUE-5, at once. Two later items have a helper each, which work at the same time in copies of the last checkpoint. They
// are kept one at a time in the order they finished, whatever the mentor ranked first: each is merged onto the checkpoint
// as it is then, and checked there. The agent's own item comes on top of both.
func TestE2eUserDue5AtOnce(t *testing.T) {
	const testsPage, testsText = "docs/tests.md", "# Tests\n\nmake test runs them all.\n"
	options := closeDueCase(t, "DUE-5", &dueOptions{Build: true, Harness: func(settings *sidecar.HarnessSettings) { settings.SetHostMeterForTest(dueIdleHost{}) }})
	executable := dueTerminal(t)
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		machine, closeMachine := stack.daemonOf(ctx, t, executable, stack.build.Sidecar())
		defer closeMachine()
		// an agent's own children have their results reviewed unless Dana turns that off (§49.10), and IREV's cases cover it
		machine.terminal(ctx, t, "Turn off independent review for unattended runs?", "y", "harness", "reviewer", "none", "--default")
		const name = "build-pair"
		agent, closeAgent := machine.openChoice(ctx, t, &dueChoice{Name: name, Model: dueWorker, Mentor: dueMentor, Tools: []string{"bash", "work_plan", "agent_launch"}})
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
		script, mentor := stack.script(dueWorker), stack.script(dueMentor)
		plan := dueBuildPlan()
		plan.Later[2] = dueLater{Text: "Explain the tests", Why: "New people run them first.", Kind: "do"}
		plan.Steps[3] = dueStep{Id: "tests", Title: "Explain the tests", State: "todo", Pass: "later", Estimate: 2, Makes: []string{testsPage}}
		helpers := map[string]string{"empty": dueHelper, "docs": dueMeasured}
		for i, step := range plan.Steps {
			if helpers[step.Id] != "" {
				plan.Steps[i].After = []string{"fix"}
			}
		}
		begin := script.turn(t, "", dueCall(t, "plan", "work_plan", dueHelped(plan, helpers, nil)))
		word := stack.privacy.word("Dana's request")
		if err := agent.view.Prompt(agent.id, "Fix the login bug in 40 minutes. "+word); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, begin)
		fix := script.turn(t, "", dueCall(t, "fix", "bash", map[string]string{"command": dueShellWrite(dueBuildLogin, dueBuildFixed)}),
			dueCall(t, "fixed", "work_plan", dueHelped(plan, helpers, map[string]string{"fix": "done"})))
		begin.stall.Release()
		script.request(ctx, t, fix)

		// the mentor reads the first pass, and ranks what is left of the plan
		review := mentor.turn(t, "The comparison is right.\nLATER: [\"docs\", \"tests\", \"empty\"]")
		report := script.turn(t, "The right password signs in again.")
		writes := map[string]*dueTurn{
			"empty": stack.script(dueHelper).helps(t, "empty", dueBuildEmpty, dueBuildNoEmpty),
			"docs":  stack.script(dueMeasured).helps(t, "docs", dueBuildDocs, dueDocsText),
		}
		fix.stall.Release()
		if asked := dueText(mentor.request(ctx, t, review)); !strings.Contains(asked, "If the pending later items would give more value per minute in another order") {
			t.Fatalf("the mentor was not asked for an order:\n%s", asked)
		}
		review.stall.Release()
		first := agent.firstPass(ctx, t)
		script.request(ctx, t, report)
		ranked := []string{"Document signing in", "Explain the tests", "Test an empty password"}
		if shown := agent.ranked(t); !slices.Equal(shown, ranked) {
			t.Fatalf("after the mentor's order the plan view ranks %q", shown)
		}

		// both helpers are at work now, and the item ranked last is done first
		children := map[string]string{}
		for _, id := range []string{"empty", "docs"} {
			if asked := dueText(stack.script(helpers[id]).request(ctx, t, writes[id])); !strings.Contains(asked, "a copy of the run's last checkpoint that no other agent writes") {
				t.Fatalf("the helper of %s was asked:\n%s", id, asked)
			}
			agent.await(ctx, t, "the launch of "+id, func(event *sidecar.HarnessEvent) bool {
				var model, child string
				if event.Type != sidecar.HarnessEventAgentSpawned || !event.Decode("model", &model) || model != helpers[id] || !event.Decode("child", &child) {
					return false
				}
				children[id] = child
				return true
			})
		}
		for _, id := range []string{"empty", "docs"} {
			helper := stack.script(helpers[id])
			last := helper.turn(t, "It stands.")
			writes[id].stall.Release()
			helper.request(ctx, t, last)
			last.stall.Release()
			agent.await(ctx, t, "the end of "+id, func(event *sidecar.HarnessEvent) bool {
				return event.Type == sidecar.HarnessEventAgentSettled && event.Agent == children[id]
			})
		}
		noted := script.turn(t, "Both items are in.")
		report.stall.Release()
		script.request(ctx, t, noted)
		if steps := agent.laterSteps(t); len(steps) != 2 || steps[0].Stage != "kept" || steps[0].Index != 1 || steps[1].Stage != "kept" || steps[1].Index != 2 {
			t.Fatalf("the two items came to %+v", steps)
		}
		all := map[string]string{"fix": "done", "empty": "done", "docs": "done", "tests": "done"}
		own := script.turn(t, "", dueCall(t, "tests-write", "bash", map[string]string{"command": dueShellWrite(testsPage, testsText)}),
			dueCall(t, "tests-done", "work_plan", dueHelped(plan, helpers, all)))
		noted.stall.Release()
		if asked := dueTail(script.request(ctx, t, own)); !strings.Contains(asked, "Work on just this agreed later item.") || !strings.Contains(asked, "Explain the tests") {
			t.Fatalf("instead of its own item the agent was asked:\n%s", asked)
		}
		last := script.turn(t, "The tests are explained.")
		own.stall.Release()
		script.request(ctx, t, last)
		last.stall.Release()
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}

		// each checkpoint stands on the one before it, and the last holds everything
		view := stack.recorded(ctx, t, stack.buildRecord, stack.laptopRecord, agent.agent)
		results := dueWantPasses(t, view, stack.build.Sidecar().Identity().SidecarId, "delivered", "kept", "kept", "kept")
		files := map[string]string{dueBuildLogin: dueBuildFixed}
		stack.container.wantTree(ctx, t, first.Branch, files)
		for i, added := range [][2]string{{dueBuildEmpty, dueBuildNoEmpty}, {dueBuildDocs, dueDocsText}, {testsPage, testsText}} {
			files[added[0]] = added[1]
			stack.container.wantTree(ctx, t, results[i+1].Branch, files)
			if results[i+1].Index != i+1 || results[i+1].Checks != "passed" ||
				stack.container.git(ctx, t, "rev-parse", results[i+1].Branch+"^") != stack.container.git(ctx, t, "rev-parse", results[i].Branch) {
				t.Fatalf("item %d does not stand on the checkpoint before it: %+v", i+1, results[i+1])
			}
		}
		shown := machine.terminal(ctx, t, "", "", "harness", "deadline", name)
		for _, want := range []string{"First pass · delivered at ", "Later item 1 · kept at ", "Later item 2 · kept at ", "Later item 3 · kept at "} {
			if !strings.Contains(shown, want) {
				t.Fatalf("the terminal shows no %q:\n%s", want, shown)
			}
		}
		if left, err := filepath.Glob(filepath.Join(filepath.Dir(stack.container.Workspace()), "tmp", "*")); err != nil || len(left) != 0 {
			t.Fatalf("the later items left %q behind: %v", left, err)
		}
		stack.says(t, dueBuild1, due26RunView, word)
	})
}
