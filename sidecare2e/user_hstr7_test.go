//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-7's runs: Sam's cheap model writes a report from notes it reads, and the stronger model she paired as its mentor
// checks the finished work once. BOT-11's desk carries both paid models (user_bot_mentor_test.go).
package sidecare2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userHstr7Goal     = "Report the harvest"
	userHstr7Done     = "harvest.md holds each orchard's crates and the total"
	userHstr7Ask      = "How many crates in all?"
	userHstr7Answer   = "harvest.md holds the table and the total."
	userHstr7Total    = "In all 100 crates."
	userHstr7Verified = "verified 6 criteria against the cited evidence"
	// how the product asks its grader, and a mentor about one finished step
	userHstr7Grader = "Return only a JSON array"
	userHstr7Review = "Review this completed step against the goal."
)

// The report's six steps, one a turn.
var userHstr7Steps = []string{"Read the north notes", "Read the south notes", "Read the west notes", "Write the table", "Add the total", "Check the report"}

// What each orchard's notes say, by file.
var userHstr7Notes = map[string]string{
	"north.md": "We picked 40 crates of pears in the north.", "south.md": "We picked 25 crates of plums in the south.",
	"west.md": "We picked 35 crates of quinces in the west.",
}

// The policy Sam's devices verify: the bench measured her cheap model for the strong harness and turned no switch.
func userHstr7Policy(policy *sidecar.ComputePolicy) {
	userBot11Policy(policy)
	policy.Tags = nil
	worker := policy.Provider(userTeeProvider).Models[0]
	worker.HarnessStrength, worker.Measured, worker.MeasuredOn = sidecar.HarnessStrengthStrong, true, userHstr6Day
}

// A grader's answer: one yes-or-no criterion for each thing it checks, each met, with a quote. What is said of the
// sources is quoted from source, and the rest from the report.
func userHstr7Grade(t testing.TB, report, source string) string {
	t.Helper()
	rows := []map[string]any{}
	for _, category := range []string{"delivery", "shape", "faithfulness", "consistency", "usability", "finish"} {
		quote := report
		if category == "faithfulness" {
			quote = source
		}
		rows = append(rows, map[string]any{"category": category, "criterion": "Is the harvest right in its " + category + "?", "met": true, "evidence": quote})
	}
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Sam's desk, its laptop's mentors' findings as they come.
type userHstr7Desk struct {
	*userBot11Desk
	found chan string
}

// Opens an agent on the cheap model with the orchards' notes in its workspace, paired with the mentor in Sam's terminal
// where paired says so.
func (self *userHstr7Desk) open(ctx context.Context, t testing.TB, name string, paired bool) *userParAgent {
	t.Helper()
	laptop := self.desk.laptop
	if paired {
		laptop.cli.confirm(t, ctx, "Send the run transcript to", "harness", "mentor", userBot11Mentor, "--agent="+name)
		if saved := readUserBotAgentsJson[sidecar.HarnessMentors](t, laptop.view.Mentors); saved.Agents[name] != userBot11Mentor {
			t.Fatalf("after ur harness mentor the app shows the mentors %+v", saved)
		}
	}
	agent := laptop.open(ctx, t, name, userBot11Worker)
	for path, text := range userHstr7Notes {
		if err := os.WriteFile(filepath.Join(agent.workspace, path), []byte(text+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return agent
}

// The report on its six steps, the first done of them finished and the next under way.
func userHstr7Plan(t testing.TB, id string, done int) *computetest.ScriptedToolCall {
	t.Helper()
	steps, first := []map[string]any{}, []string{}
	for index, title := range userHstr7Steps {
		step := map[string]any{"id": "step-" + string(rune('1'+index)), "title": title, "state": string(sidecar.AgentWorkTodo), "estimate": 2}
		if index < done {
			step["state"] = string(sidecar.AgentWorkDone)
		} else if index == done {
			step["state"] = string(sidecar.AgentWorkDoing)
		}
		if 3 <= index {
			step["makes"] = []string{"harvest.md"}
		}
		steps, first = append(steps, step), append(first, "step-"+string(rune('1'+index)))
	}
	ask := map[string]any{"text": userHstr7Ask}
	if done == len(steps) {
		ask["answered"] = "harvest.md"
	}
	return userBot9Call(t, id, sidecar.AgentToolWorkPlan, map[string]any{"goal": userHstr7Goal, "done": userHstr7Done, "asks": []any{ask},
		"first_pass": first, "deadline": "in 40 minutes", "estimate": 12, "steps": steps})
}

// The seven answers of one report, a step each and the last one that says all are done, and the words it ends with.
func userHstr7Report(t testing.TB, agent *userParAgent, prompt string) []*computetest.ScriptedTurn {
	t.Helper()
	read := func(id, path string) *computetest.ScriptedToolCall {
		return userBot9Call(t, id, "read", map[string]any{"path": path})
	}
	const table = "# Harvest\n\n| Orchard | Crates |\n| --- | --- |\n| North | 40 |\n| South | 25 |\n| West | 35 |\n"
	return []*computetest.ScriptedTurn{
		agent.told(prompt, userBot12Does(userHstr7Plan(t, "plan-0", 0), read("north", "north.md"))),
		userBot11After(agent, "north", userBot12Does(userHstr7Plan(t, "plan-1", 1), read("south", "south.md"))),
		userBot11After(agent, "south", userBot12Does(userHstr7Plan(t, "plan-2", 2), read("west", "west.md"))),
		userBot11After(agent, "west", userBot12Does(userHstr7Plan(t, "plan-3", 3), userBot9Call(t, "table", "write", map[string]any{"path": "harvest.md", "content": table}))),
		userBot11After(agent, "table", userBot12Does(userHstr7Plan(t, "plan-4", 4), userBot9Call(t, "total", "edit", map[string]any{"path": "harvest.md",
			"edits": []map[string]string{{"oldText": "| West | 35 |\n", "newText": "| West | 35 |\n\n" + userHstr7Total + "\n"}}}))),
		userBot11After(agent, "total", userBot12Does(userHstr7Plan(t, "plan-5", 5), read("look", "harvest.md"))),
		userBot11After(agent, "look", userBot12Does(userHstr7Plan(t, "plan-6", 6))),
		userBot11After(agent, "plan-6", userBot12Said(userHstr7Answer)),
	}
}

// The mentor's answer to the request that holds text.
func userHstr7Mentor(text, answer string, stall *computetest.ScriptedStall) *computetest.ScriptedTurn {
	turn := userBot11Advice(userBot11Mentor, answer, stall)
	turn.Match.UserText = text
	return turn
}

// What the run's end says it delivered, in order.
func userHstr7Deliveries(t testing.TB, events []*sidecar.HarnessEvent, from int) []sidecar.HarnessPassResult {
	t.Helper()
	results := []sidecar.HarnessPassResult{}
	index := userParIndex(events, from, sidecar.HarnessEventAgentEnd, "")
	if index < 0 || !events[index].Decode("deliveries", &results) {
		t.Fatalf("the run's end names nothing it delivered\n%s", userParShown(events[from:]))
	}
	return results
}

// The mentor's one check of the finished report: what it was given, when, and that the run ended on its verdict.
func (self *userHstr7Desk) checkGraded(t testing.TB, agent *userParAgent, events []*sidecar.HarnessEvent, from int, prompt string, grade *computetest.ScriptedCall) {
	t.Helper()
	for _, text := range []string{prompt, userHstr7Goal, userHstr7Done, userHstr7Ask, "files parse (harvest.md)", userHstr7Total, userHstr7Notes["north.md"], userHstr7Grader} {
		if !userBot9Holds(grade, text) {
			t.Fatalf("%s's mentor was not given %q:\n%s", agent.Name(), text, par17Text(grade))
		}
	}
	if len(grade.Request.Tools) != 0 {
		t.Fatalf("the grader was offered %d tools", len(grade.Request.Tools))
	}
	checkUserBot10End(t, events, from, userBot10Passed("files parse (harvest.md), "+userHstr7Verified))
	results := userHstr7Deliveries(t, events, from)
	if len(results) != 1 || results[0].Stage != "delivered" || results[0].Checks != "passed" || !strings.Contains(results[0].Review, userHstr7Verified) {
		t.Fatalf("the run delivered %+v", results)
	}
}

// Steps 1 and 2. Six steps finish one after another and no one asks the mentor. Once the first pass is ready it is asked
// once, and its verdict is the run's check.
func (self *userHstr7Desk) testOneCheck(ctx context.Context, t testing.TB) {
	t.Helper()
	agent, prompt := self.open(ctx, t, "sam-harvest", true), self.canary("Read north.md, south.md and west.md, and write what we picked to harvest.md, with the total, in 40 minutes.")
	turns := userHstr7Report(t, agent, prompt)
	last := len(turns) - 1
	self.script(t, append(slices.Clone(turns[:last]), userHstr7Mentor(userHstr7Grader, userHstr7Grade(t, userHstr7Total, userHstr7Notes["north.md"]), nil), turns[last])...)
	from := agent.prompt(t, prompt)
	events := agent.settled(t, from)

	runId, names := agent.Run().Id(), []string{}
	for _, call := range self.model.Calls() {
		if call.Request.RunId != nil && *call.Request.RunId == runId {
			names = append(names, call.Name)
		}
	}
	if want := append(slices.Repeat([]string{userBot11Worker}, last), userBot11Mentor, userBot11Worker); !slices.Equal(names, want) {
		t.Fatalf("the run asked %v, want the mentor once, after the steps' %d requests", names, last)
	}
	checkUserBot11Consults(t, events[from:], 0, 1)
	self.checkGraded(t, agent, events, from, prompt, self.consults(t, agent, userBot11Mentor)[0])
	if !self.offersMentor(t, agent) {
		t.Fatal("the paired agent can't ask its mentor")
	}
	checkUserHstrSigned(ctx, t, self.userBot11Desk, self.desk.laptop, agent, map[string]int{userBot11Worker: last + 1, userBot11Mentor: 1})
	agent.finish(t)
}

// Step 3 and the cap. The agent repeats a failing read, and the mentor is asked beside its next turn. It asks three times
// more itself, a fourth is refused, and the fifth consult is the one at delivery.
func (self *userHstr7Desk) testStuck(ctx context.Context, t testing.TB) {
	t.Helper()
	const missing, stuck, advised, answer = "crates.txt", "Repeated calls to read", "[Mentor " + userBot11Mentor + "]", "Nobody wrote the count down."
	agent, prompt, advice := self.open(ctx, t, "sam-stuck", true), self.canary("How many crates did we count?"), self.canary("Look in the orchards' notes.")
	read := func(id, path string) *computetest.ScriptedTurn {
		return userBot12Does(userBot9Call(t, id, "read", map[string]any{"path": path}))
	}
	questions := []string{"Do the notes count all of it?", "Is the north's count whole?", "Is the south's count whole?", "Is the west's count whole?"}
	ask := func(index int) *computetest.ScriptedTurn {
		return userBot12Does(userBot9Call(t, "ask-"+string(rune('1'+index)), "mentor_ask", map[string]any{"question": questions[index]}))
	}
	consult, beside := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
	look := agent.told(stuck, read("look", "north.md"))
	look.Stall = beside
	self.script(t, userBot11Prompted(agent, prompt, read("read-1", missing)), userBot11After(agent, "read-1", read("read-2", missing)),
		userBot11After(agent, "read-2", read("read-3", missing)), look, userHstr7Mentor(stuck, advice, consult), agent.told(advised, ask(0)),
		userHstr7Mentor(questions[0], "They do.", nil), userBot11After(agent, "ask-1", ask(1)),
		userHstr7Mentor(questions[1], "It is.", nil), userBot11After(agent, "ask-2", ask(2)),
		userHstr7Mentor(questions[2], "It is.", nil), userBot11After(agent, "ask-3", ask(3)),
		userBot11After(agent, "ask-4", userBot12Said(answer)), userBot11Advice(userBot11Mentor, "PASS", nil))
	from := agent.prompt(t, prompt)
	// the consult is out, and so is the agent's next request
	agent.awaitStall(ctx, t, consult)
	agent.awaitStall(ctx, t, beside)
	consult.Release()
	self.awaitFinding(ctx, t, advice)
	beside.Release()
	events := agent.settled(t, from)

	if stages := userBot9Loops(t, events, from, "read"); !slices.Equal(stages, []string{"note"}) {
		t.Fatalf("the run's loops went through %v", stages)
	}
	if fourth := userParCallOf(t, events, from, "ask-4"); !fourth.failed || !strings.Contains(fourth.text, "the mentor consult limit has been reached") {
		t.Fatalf("the question past the cap was answered %q", fourth.text)
	}
	asked := self.consults(t, agent, userBot11Mentor)
	if len(asked) != 5 || !userBot9Holds(asked[0], stuck) || !userBot9Holds(asked[4], answer) || !userBot9Holds(asked[4], prompt) {
		t.Fatalf("the mentor was asked %d times, want 5 with the last at delivery", len(asked))
	}
	if consults, charged := par17Meter(t, &parDeskEvents{seen: events[from:]}); consults != 5 || charged != 5*userBot11MentorCharge {
		t.Fatalf("the meter's mentor line shows %d consults at %d nano-USD", consults, charged)
	}
	agent.finish(t)
}

// Waits for the mentor's next finding, which must hold text.
func (self *userHstr7Desk) awaitFinding(ctx context.Context, t testing.TB, text string) {
	t.Helper()
	select {
	case found := <-self.found:
		if !strings.Contains(found, text) {
			t.Fatalf("the mentor's finding came back as %q", found)
		}
	case <-ctx.Done():
		t.Fatalf("wait for the mentor's finding: %v", ctx.Err())
	}
}

// Step 4. The next version of the policy turns step reviews on for the worker. Its next run's first four finished steps are
// each reviewed beside the next one, which leaves the fifth consult for the delivery, and no request waits on a review.
func (self *userHstr7Desk) testStepReviews(ctx context.Context, t testing.TB) {
	t.Helper()
	self.measure(ctx, t, userBot11Worker, func(row *sidecar.ComputePolicyModel) {
		row.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: userHstr6Day, StepReviews: sidecar.HarnessSwitchOn}
	})
	agent, prompt := self.open(ctx, t, "sam-reviewed", true), self.canary("Read north.md, south.md and west.md again, and write what we picked to harvest.md, with the total, in 40 minutes.")
	finding := self.canary("The north's crates are pears.")
	turns := userHstr7Report(t, agent, prompt)
	last := len(turns) - 1
	review, write, finish := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
	turns[3].Stall, turns[6].Stall = write, finish
	reviews := []*computetest.ScriptedTurn{userHstr7Mentor(userHstr7Steps[0], finding, review)}
	for _, title := range userHstr7Steps[1:4] {
		reviews = append(reviews, userHstr7Mentor(title, "PASS", nil))
	}
	self.script(t, slices.Concat(reviews, turns[:last], []*computetest.ScriptedTurn{userHstr7Mentor(userHstr7Grader, userHstr7Grade(t, userHstr7Total, userHstr7Notes["north.md"]), nil), turns[last]})...)
	from := agent.prompt(t, prompt)

	// the review of the first step is held, and the agent asks for its fourth step all the same
	agent.awaitStall(ctx, t, review)
	agent.awaitStall(ctx, t, write)
	review.Release()
	self.awaitFinding(ctx, t, finding)
	write.Release()
	agent.awaitStall(ctx, t, finish)
	agent.feed.await(t, "the four reviews to end", func(events []*sidecar.HarnessEvent) bool {
		return par17Waits(t, &parDeskEvents{seen: events[from:]}, "K-91", sidecar.HarnessWaitHoldsCall) == 4
	})
	finish.Release()
	events := agent.settled(t, from)

	asked := self.consults(t, agent, userBot11Mentor)
	if len(asked) != 5 {
		t.Fatalf("the mentor was asked %d times, want four reviews and the delivery's", len(asked))
	}
	for _, title := range userHstr7Steps[:4] {
		if count := len(slices.DeleteFunc(slices.Clone(asked[:4]), func(call *computetest.ScriptedCall) bool {
			heard := userParHeard(call, userHstr7Review)
			return len(heard) != 1 || !strings.Contains(heard[0], title)
		})); count != 1 {
			t.Fatalf("%q was reviewed %d times", title, count)
		}
	}
	worked := self.calls(agent.Run().Id(), userBot11Worker)
	if heard := userParHeard(worked[3], "[Mentor "); len(heard) != 0 {
		t.Fatalf("the fourth request already holds %q", heard)
	}
	if heard := userParHeard(worked[4], finding); len(heard) != 1 {
		t.Fatalf("the request after the review holds its finding %d times", len(heard))
	}
	checkUserBot11Consults(t, events[from:], 4, 1)
	self.checkGraded(t, agent, events, from, prompt, asked[4])
	agent.finish(t)
}

// Holds: with no mentor paired, the run's own model grades the finished work.
func (self *userHstr7Desk) testAlone(ctx context.Context, t testing.TB) {
	t.Helper()
	agent, prompt := self.open(ctx, t, "sam-alone", false), self.canary("Read north.md and write what we picked there to alone.md.")
	const line = "The north gave 40 crates."
	grade := userBot12Said(userHstr7Grade(t, line, userHstr7Notes["north.md"]))
	grade.Match = &computetest.ScriptedMatch{Model: agent.model, UserText: userHstr7Grader}
	self.script(t,
		userBot11Prompted(agent, prompt, userBot12Does(userBot9Call(t, "plan", sidecar.AgentToolWorkPlan, map[string]any{
			"goal": "Report the north", "done": "alone.md holds the north's crates", "first_pass": []string{"work"}, "deadline": "in an hour",
			"steps": []map[string]any{{"id": "work", "title": "Write the north's crates", "makes": []string{"alone.md"}, "state": string(sidecar.AgentWorkDoing)}},
		}), userBot9Call(t, "north", "read", map[string]any{"path": "north.md"}))),
		userBot11After(agent, "north", userBot12Does(userBot9Call(t, "write", "write", map[string]any{"path": "alone.md", "content": "# North\n\n" + line + "\n"}))),
		userBot11After(agent, "write", userBot12Said("alone.md holds the north's crates.")), grade)
	from := agent.prompt(t, prompt)
	events := agent.settled(t, from)
	calls := self.calls(agent.Run().Id(), agent.model)
	if len(calls) != 4 || !userBot9Holds(calls[3], line) || !userBot9Holds(calls[3], "files parse (alone.md)") || len(calls[3].Request.Tools) != 0 {
		t.Fatalf("the unpaired run asked its model %d times, or its grader without the work", len(calls))
	}
	checkUserBot11Consults(t, events[from:], 0, 0)
	if self.offersMentor(t, agent) || len(self.calls(agent.Run().Id(), userBot11Mentor)) != 0 {
		t.Fatal("an agent nobody paired reached a mentor")
	}
	checkUserBot10End(t, events, from, userBot10Passed("files parse (alone.md), "+userHstr7Verified))
	agent.finish(t)
}

// Also: a later item that rewrites the graded report is graded again with the cap's last consult. The one after it has
// none left, and the run ends on that item's own checks.
func (self *userHstr7Desk) testLater(ctx context.Context, t testing.TB) {
	t.Helper()
	agent, prompt := self.open(ctx, t, "sam-later", true), self.canary("Read north.md and south.md, and write what we picked to harvest.md in 40 minutes.")
	plan := func(id string, done int) *computetest.ScriptedToolCall {
		steps := []map[string]any{}
		for index, title := range []string{"Write the north", "Add the south", "Sort the table"} {
			step := map[string]any{"id": []string{"north", "south", "sort"}[index], "title": title, "state": string(sidecar.AgentWorkTodo), "estimate": 3, "makes": []string{"harvest.md"}}
			if index < done {
				step["state"] = string(sidecar.AgentWorkDone)
			}
			if 0 < index {
				step["pass"] = "later"
			} else if done == 0 {
				step["state"] = string(sidecar.AgentWorkDoing)
			}
			steps = append(steps, step)
		}
		return userBot9Call(t, id, sidecar.AgentToolWorkPlan, map[string]any{"goal": userHstr7Goal, "done": "harvest.md holds the crates", "first_pass": []string{"north"},
			"deadline": "in 40 minutes", "estimate": 3, "steps": steps, "later": []map[string]any{
				{"text": "Add the south", "kind": "do", "why": "Sam sells both."}, {"text": "Sort the table", "kind": "do", "why": "Easier to read."}}})
	}
	const north, south = "| North | 40 |\n", "| South | 25 |\n"
	write := func(id, rows string) *computetest.ScriptedToolCall {
		return userBot9Call(t, id, "write", map[string]any{"path": "harvest.md", "content": "# Harvest\n\n| Orchard | Crates |\n| --- | --- |\n" + rows})
	}
	read := func(id, path string) *computetest.ScriptedToolCall {
		return userBot9Call(t, id, "read", map[string]any{"path": path})
	}
	questions := []string{"Is one table enough?", "Are crates the unit?", "Do pears count?"}
	ask := func(index int) *computetest.ScriptedTurn {
		return userBot12Does(userBot9Call(t, "ask-"+string(rune('1'+index)), "mentor_ask", map[string]any{"question": questions[index]}))
	}
	self.script(t,
		agent.told(prompt, userBot12Does(plan("plan-0", 0), read("read-north", "north.md"), read("read-south", "south.md"))),
		userBot11After(agent, "read-south", ask(0)), userHstr7Mentor(questions[0], "It is.", nil),
		userBot11After(agent, "ask-1", ask(1)), userHstr7Mentor(questions[1], "They are.", nil),
		userBot11After(agent, "ask-2", ask(2)), userHstr7Mentor(questions[2], "They do.", nil),
		userBot11After(agent, "ask-3", userBot12Does(write("write-north", north), plan("plan-1", 1))),
		userHstr7Mentor(userHstr7Grader, userHstr7Grade(t, strings.TrimSpace(north), userHstr7Notes["north.md"]), nil),
		userBot11After(agent, "plan-1", userBot12Said("The north is in.")),
		agent.told("Add the south", userBot12Does(write("write-south", north+south), plan("plan-2", 2))),
		userBot11After(agent, "plan-2", userBot12Said("The south is in.")),
		userHstr7Mentor(userHstr7Grader, userHstr7Grade(t, strings.TrimSpace(south), userHstr7Notes["south.md"]), nil),
		agent.told("Sort the table", userBot12Does(write("write-sorted", south+north), plan("plan-3", 3))),
		userBot11After(agent, "plan-3", userBot12Said("The table is sorted.")))
	from := agent.prompt(t, prompt)
	events := agent.settled(t, from)

	results := userHstr7Deliveries(t, events, from)
	stages, graded := []string{}, []bool{}
	for _, result := range results {
		stages, graded = append(stages, result.Stage), append(graded, strings.Contains(result.Review, userHstr7Verified))
	}
	if !slices.Equal(stages, []string{"delivered", "kept", "kept"}) || !slices.Equal(graded, []bool{true, true, false}) || results[2].Review != "" {
		t.Fatalf("the run delivered %+v", results)
	}
	asked := self.consults(t, agent, userBot11Mentor)
	if len(asked) != 5 || !userBot9Holds(asked[4], strings.TrimSpace(south)) || !userBot9Holds(asked[4], prompt) || userBot9Holds(asked[3], strings.TrimSpace(south)) {
		t.Fatalf("the mentor was asked %d times, or the second look was not at the changed report", len(asked))
	}
	checkUserBot10End(t, events, from, userBot10Passed("files parse (harvest.md)"))
	if data, err := os.ReadFile(filepath.Join(agent.workspace, "harvest.md")); err != nil || !strings.HasSuffix(string(data), south+north) {
		t.Fatalf("the run delivered %q, %v", data, err)
	}
	checkUserHstrSigned(ctx, t, self.userBot11Desk, self.desk.laptop, agent, map[string]int{userBot11Worker: 10, userBot11Mentor: 5})
	agent.finish(t)
}

// Sam's desk, with a way to see her mentor's findings as they come.
func newUserHstr7Desk(sam *userBot11Desk) *userHstr7Desk {
	self := &userHstr7Desk{userBot11Desk: sam, found: make(chan string, 8)}
	sam.desk.laptop.harness.ObserveMentorFindingsForTest(func(_ sidecar.Id, advice string) { self.found <- advice })
	return self
}
