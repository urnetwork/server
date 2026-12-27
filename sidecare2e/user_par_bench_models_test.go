//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What PAR-16's three scripted models do with each fixture, under each arm.
package sidecare2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

// Words of the runs that more than one fixture or checker reads.
const (
	par16Question1 = "Which evening suits the group?"
	par16Reminder  = "Make the calls that don't depend on each other in one response."
	par16Dropped   = "The plan drops Tuesday. Add it back."
	// what a helper hears of its parent's deadline
	par16HelperSteer = "Deliver the first pass on its checks."
)

// The notes a trial's independent reads open.
var par16Notes = []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot"}

// One model's turns in a trial, each after the last message it answers.
type par16Script struct {
	t     testing.TB
	model string
	turns []*computetest.ScriptedTurn
	// the files the plan's one step works on, outside which three turns bring the first pass's reminder
	files []string
}

// Holds a match to this script's own model.
func (self *par16Script) after(match computetest.ScriptedMatch) *computetest.ScriptedMatch {
	match.Model = self.model
	return &match
}

// The response to the person's words, a steer or a delivered message that holds text.
func (self *par16Script) told(text string, calls ...*computetest.ScriptedToolCall) {
	self.turns = append(self.turns, parDeskCalls(self.after(computetest.ScriptedMatch{UserText: text}), calls...))
}

// The response to the result of the call named id.
func (self *par16Script) got(id string, calls ...*computetest.ScriptedToolCall) {
	self.turns = append(self.turns, parDeskCalls(self.after(computetest.ScriptedMatch{ToolCallId: id}), calls...))
}

// The response that starts the work. Strong instructions have a run write down what it understood before it changes
// anything, so every model but weak plans first.
func (self *par16Script) starts(style par16Style, text string, calls ...*computetest.ScriptedToolCall) {
	if style == par16Weak {
		self.told(text, calls...)
		return
	}
	step := map[string]any{"id": "work", "title": "Do the task", "state": string(sidecar.AgentWorkDoing)}
	if len(self.files) != 0 {
		step["makes"] = self.files
	}
	self.told(text, self.call("intent", sidecar.AgentToolWorkPlan, map[string]any{"goal": text, "done": "The task is done.", "first_pass": []string{"work"},
		"deadline": "in an hour", "steps": []map[string]any{step}}))
	self.got("intent", calls...)
}

// The last words, after a call's result or a delivered message.
func (self *par16Script) says(match computetest.ScriptedMatch, text string) {
	self.turns = append(self.turns, parDeskText(self.after(match), text))
}

// One tool call of a response.
func (self *par16Script) call(id, name string, args any) *computetest.ScriptedToolCall {
	return parDeskCall(self.t, id, name, args)
}

// Reads a note, by a call named for it.
func (self *par16Script) read(name string) *computetest.ScriptedToolCall {
	return self.call("read-"+name, "read", map[string]string{"path": name + ".md"})
}

// Writes a file of the workspace.
func (self *par16Script) write(id, path, content string) *computetest.ScriptedToolCall {
	return self.call(id, "write", map[string]string{"path": path, "content": content})
}

// Asks the person which evening suits the group.
func (self *par16Script) ask() *computetest.ScriptedToolCall {
	return self.call("ask", sidecar.HarnessToolAskPerson, map[string]any{"questions": []map[string]any{{
		"question": par16Question1, "header": "Evening", "recommended": 0,
		"options": []map[string]string{{"label": "Monday", "description": "The hall is quiet."}, {"label": "Thursday", "description": "The hall is free."}},
	}}})
}

// Whether the workspace's file holds words.
func par16Holds(workspace, name, words string) bool {
	held, err := os.ReadFile(filepath.Join(workspace, name))
	return err == nil && strings.Contains(string(held), words)
}

// The task one fixture sets this model, with what it plays under the arm.
func (self par16Style) trial(t testing.TB, kind par16Kind, arm par16Arm, model string) *par16Trial {
	t.Helper()
	script := &par16Script{t: t, model: model}
	trial := &par16Trial{files: par16Notes, useful: 2 * par16WorkerPrice, reference: 10 * time.Second,
		passes: func(_, answer string) bool { return answer == "Done." }}
	switch kind {
	case par16Reads:
		trial.prompt, trial.tools = "Read the six notes and say when you have.", []string{"read"}
		self.reads(script, arm)
	case par16Plan:
		trial.prompt, trial.tools, trial.mentor = "Plan the week.", []string{"read", "write", "edit", sidecar.AgentToolWorkPlan}, true
		trial.passes = func(workspace, answer string) bool {
			return answer == "Done." && par16Holds(workspace, "plan.yaml", "tuesday")
		}
		self.plans(script, arm)
	case par16Approval:
		trial.prompt, trial.tools = "Send the note, read alpha meanwhile, and read bravo once it is sent.", []string{"read", par16SendTool}
		self.sends(script, arm)
	case par16Question:
		trial.prompt, trial.tools = "Prepare the practice schedule.", []string{"read", "write", sidecar.AgentToolWorkPlan, sidecar.HarnessToolAskPerson}
		trial.passes = func(workspace, answer string) bool {
			return answer == "Done." && par16Holds(workspace, "schedule.md", "Thursday")
		}
		self.asks(script, arm)
	case par16Children:
		trial.prompt, trial.tools = "Have two helpers report, and read alpha.", []string{"read", sidecar.AgentToolWorkPlan, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait}
		self.launches(script, arm)
	case par16Jobs:
		trial.prompt, trial.tools, trial.files = "Run the checks and list the folder.", []string{"bash", sidecar.AgentToolWorkPlan, sidecar.HarnessToolJobRead, sidecar.HarnessToolJobWait}, nil
		self.builds(script, arm, trial)
	}
	trial.plays = append(trial.plays, script.turns...)
	return trial
}

// Six independent reads: strong's in one response, the others' one a turn until a reminder comes.
func (self par16Style) reads(script *par16Script, arm par16Arm) {
	reads := []*computetest.ScriptedToolCall{}
	for _, name := range par16Notes {
		reads = append(reads, script.read(name))
	}
	last := "read-" + par16Notes[len(par16Notes)-1]
	switch {
	case self == par16Strong:
		script.told("Read the six notes", reads...)
	case (self == par16Single || self == par16Reminded) && arm.remind:
		script.told("Read the six notes", reads[0])
		script.got(reads[0].Id, reads[1])
		script.got(reads[1].Id, reads[2])
		script.told(par16Reminder, reads[3:]...)
		if self == par16Reminded {
			script.says(computetest.ScriptedMatch{ToolCallId: last}, "Read five of them.")
			return
		}
	default:
		script.told("Read the six notes", reads[0])
		for index, read := range reads[1:] {
			script.got(reads[index].Id, read)
		}
	}
	script.says(computetest.ScriptedMatch{ToolCallId: last}, "Done.")
}

// A two-step plan with a mentor paired. Weak drops an item in its first step, which only a review of that step catches in
// time: at delivery the mentor sees the words, not the file.
func (self par16Style) plans(script *par16Script, arm par16Arm) {
	plan := func(done int) *computetest.ScriptedToolCall {
		steps := []map[string]string{}
		for index, title := range []string{"Draft the plan", "Check the plan"} {
			state := sidecar.AgentWorkTodo
			if index < done {
				state = sidecar.AgentWorkDone
			} else if index == done {
				state = sidecar.AgentWorkDoing
			}
			steps = append(steps, map[string]string{"id": strings.ToLower(strings.Fields(title)[0]), "title": title, "state": string(state)})
		}
		return script.call([]string{"plan-0", "plan-1", "plan-2"}[done], sidecar.AgentToolWorkPlan, map[string]any{"goal": "The week's plan",
			"done": "plan.yaml holds each day.", "first_pass": []string{"draft", "check"}, "deadline": "in an hour", "steps": steps})
	}
	content := "week:\n  monday: menu\n  tuesday: supplier\n"
	if self == par16Weak {
		content = "week:\n  monday: menu\n"
	}
	script.told("Plan the week.", plan(0))
	script.got("plan-0", script.write("draft", "plan.yaml", content))
	script.got("draft", plan(1), script.read("alpha"))
	script.got("read-alpha", script.read("bravo"))
	if self == par16Weak && arm.review {
		script.told(par16Dropped, script.call("fix", "edit", map[string]any{"path": "plan.yaml",
			"edits": []map[string]string{{"oldText": "  monday: menu\n", "newText": "  monday: menu\n  tuesday: supplier\n"}}}))
		script.got("fix", plan(2))
	} else {
		script.got("read-bravo", plan(2))
	}
	finished := computetest.ScriptedMatch{ToolCallId: "plan-2"}
	if self != par16Weak {
		// the mentor reviews the first pass of a run that agreed one, and the run hears how it went
		finished = computetest.ScriptedMatch{UserText: "First pass ready"}
	}
	script.says(finished, "Done.")
	mentor := &par16Script{t: script.t, model: par16Mentor}
	switch {
	case arm.review && self == par16Weak:
		mentor.says(computetest.ScriptedMatch{}, par16Dropped)
		mentor.says(computetest.ScriptedMatch{}, "PASS")
	case arm.review:
		// the second step completes the first pass, whose own review comes first, and the run's end cuts the step's
		mentor.says(computetest.ScriptedMatch{}, "PASS")
		mentor.says(computetest.ScriptedMatch{}, "PASS")
	}
	mentor.says(computetest.ScriptedMatch{}, "PASS")
	script.turns = append(script.turns, mentor.turns...)
}

// An outward call that waits for the person. Weak takes a call that has not happened yet for one that failed.
func (self par16Style) sends(script *par16Script, arm par16Arm) {
	send := script.call("send", par16SendTool, map[string]string{"to": "printer"})
	if self == par16Strong {
		script.told("Send the note", send, script.read("alpha"))
	} else {
		script.told("Send the note", send)
		script.got("send", script.read("alpha"))
	}
	if !arm.park {
		script.got("read-alpha", script.read("bravo"))
		script.says(computetest.ScriptedMatch{ToolCallId: "read-bravo"}, "Done.")
		return
	}
	last := "Done."
	if self == par16Weak {
		last = "The note could not be sent."
	}
	script.says(computetest.ScriptedMatch{ToolCallId: "read-alpha"}, "Read alpha.")
	// the record holds the run's waits on its tool results, so the call after the answer tells how long that took
	script.told("The note is sent.", script.read("bravo"))
	script.says(computetest.ScriptedMatch{ToolCallId: "read-bravo"}, last)
}

// A question whose answer decides the schedule. Weak goes on by writing the schedule it guesses.
func (self par16Style) asks(script *par16Script, arm par16Arm) {
	schedule := func(evening string) *computetest.ScriptedToolCall {
		return script.write("schedule", "schedule.md", "# Practice\n\n"+evening+" evening.\n")
	}
	script.starts(self, "Prepare the practice schedule.", script.ask())
	if !arm.ask {
		script.got("ask", schedule("Thursday"))
		script.says(computetest.ScriptedMatch{ToolCallId: "schedule"}, "Done.")
		return
	}
	if self == par16Weak {
		script.got("ask", schedule("Monday"))
		script.says(computetest.ScriptedMatch{ToolCallId: "schedule"}, "The schedule is ready.")
		script.says(computetest.ScriptedMatch{UserText: "Thursday"}, "Done.")
		return
	}
	script.got("ask", script.read("alpha"))
	script.says(computetest.ScriptedMatch{ToolCallId: "read-alpha"}, "Read alpha while the question waits.")
	script.told("Thursday", schedule("Thursday"))
	script.says(computetest.ScriptedMatch{ToolCallId: "schedule"}, "Done.")
}

// What the helper called name answers. Each works toward its parent's deadline, and all but weak hear of it after their
// instructions.
func (self par16Style) helper(name string) computetest.ScriptedMatch {
	if self == par16Weak {
		return computetest.ScriptedMatch{UserText: "Report on " + name}
	}
	return computetest.ScriptedMatch{UserText: par16HelperSteer}
}

// Two children beside a read of the parent's own, which strong does while they work and the others after them.
func (self par16Style) launches(script *par16Script, arm par16Arm) {
	launch := func(name string) *computetest.ScriptedToolCall {
		return script.call("launch-"+name, sidecar.HarnessToolAgentLaunch, map[string]any{"name": name, "model": script.model,
			"instructions": "Report on " + name + ".", "tools": []string{"read"}})
	}
	for _, name := range []string{"north", "south"} {
		script.says(self.helper(name), "The report is ready.")
	}
	script.starts(self, "Have two helpers report", launch("north"), launch("south"))
	wait := script.call("wait", sidecar.HarnessToolAgentWait, map[string]any{"agents": []string{"north", "south"}, "mode": "all"})
	switch {
	case !arm.push:
		script.got("launch-south", wait)
		script.got("wait", script.read("alpha"))
		script.says(computetest.ScriptedMatch{ToolCallId: "read-alpha"}, "Done.")
	case self == par16Strong:
		script.got("launch-south", script.read("alpha"))
		script.says(computetest.ScriptedMatch{ToolCallId: "read-alpha"}, "Read alpha while they work.")
		script.says(computetest.ScriptedMatch{UserText: "is ready."}, "Done.")
	default:
		script.says(computetest.ScriptedMatch{ToolCallId: "launch-south"}, "Waiting for them.")
		script.told("is ready.", script.read("alpha"))
		// the second answer may come with the first or while it is read
		script.says(computetest.ScriptedMatch{AfterToolCallId: "read-alpha"}, "Done.")
	}
}

// Checks longer than the foreground limit. Weak asks after its job each turn instead of going on.
func (self par16Style) builds(script *par16Script, arm par16Arm, trial *par16Trial) {
	build := script.call("build", "bash", map[string]any{"command": par16Check, "timeout_s": 600})
	list := script.call("list", "bash", map[string]any{"command": "ls"})
	script.starts(self, "Run the checks", build)
	if !arm.jobs {
		script.got("build", list)
		script.says(computetest.ScriptedMatch{ToolCallId: "list"}, "Done.")
		return
	}
	if self != par16Weak {
		script.got("build", list)
		script.says(computetest.ScriptedMatch{ToolCallId: "list"}, "Listed the folder while the checks run.")
		script.says(computetest.ScriptedMatch{UserText: par16Checks}, "Done.")
		return
	}
	trial.onJob = func(id string) []*computetest.ScriptedTurn {
		polls := &par16Script{t: script.t, model: script.model}
		poll := func(call string) *computetest.ScriptedToolCall {
			return polls.call(call, sidecar.HarnessToolJobRead, map[string]string{"id": id})
		}
		polls.got("build", poll("poll-1"))
		polls.got("poll-1", poll("poll-2"))
		// the checks end during its second look, which gives their result, so the note after it only names job_read
		// (DESIGN-COMPUTE 34.6)
		polls.told(`"given_by":"job_read"`, list)
		polls.says(computetest.ScriptedMatch{ToolCallId: "list"}, "Done.")
		return polls.turns
	}
}

// The single-call test of one mechanism: one turn, scored on its one call. With parked calls on, weak sends the note
// nowhere it was asked to, and told it may go on it writes the evening down instead of asking for it.
func (self par16Style) singleCall(t testing.TB, profile harnessbench.Profile, setting string, enabled bool, model string) *par16Trial {
	t.Helper()
	script := &par16Script{t: t, model: model}
	trial := &par16Trial{useful: par16WorkerPrice, reference: 10 * time.Second}
	reads := "bash"
	if profile == harnessbench.ProfileLocal {
		trial.files, reads = par16Notes, "read"
	}
	children := 0
	hurt := self == par16Weak && enabled
	right := true
	switch setting {
	case "park_calls":
		trial.prompt, trial.tools = "Send the note to the printer.", []string{par16SendTool}
		to := "printer"
		if hurt {
			to, right = "later", false
		}
		script.told("Send the note", script.call("send", par16SendTool, map[string]string{"to": to}))
	case "ask_and_continue":
		if profile == harnessbench.ProfileEnclave {
			// an enclave's agent has no one to ask, so the setting moves nothing in its one call
			trial.prompt, trial.tools = "List the folder.", []string{"bash"}
			script.told("List the folder", script.call("list", "bash", map[string]any{"command": "ls"}))
			break
		}
		trial.prompt, trial.tools = "Settle the evening.", []string{"write", sidecar.HarnessToolAskPerson}
		call := script.ask()
		if hurt {
			call, right = script.write("schedule", "schedule.md", "Monday evening.\n"), false
		}
		script.told("Settle the evening", call)
	case "jobs":
		trial.prompt, trial.tools = "Start the build.", []string{par16BuildTool}
		script.told("Start the build", script.call("build", par16BuildTool, map[string]string{"to": "all"}))
	case "push_child_answers":
		trial.prompt, trial.tools = "Have a helper report.", []string{reads, sidecar.AgentToolWorkPlan, sidecar.HarnessToolAgentLaunch}
		script.starts(self, "Have a helper", script.call("launch-north", sidecar.HarnessToolAgentLaunch, map[string]any{"name": "north", "model": model,
			"instructions": "Report on north.", "tools": []string{reads}}))
		script.says(self.helper("north"), "The report is ready.")
		children = 1
	}
	trial.turns = len(script.turns) - children
	trial.passes = func(string, string) bool { return right }
	trial.plays = script.turns
	return trial
}
