//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-6's runs: one Go repo in Dana's enclave whose test fails, mended by a model in a weak harness and by one in a
// strong harness, and what the signed policy's switches change of it. BOT-11's desk carries both paid models
// (user_bot_mentor_test.go).
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// the seller's cheap model, in a weak harness, and its dearer one, in a strong harness
	userHstr6Lean   = userBot11Worker
	userHstr6Guided = userBot11Strong
	userHstr6Day    = "2026-12-14"

	// the one line of sum.go the runs change: as Dana pushed it, as it doesn't parse, wrong, and right
	userHstr6Start = "return a - b"
	userHstr6Open  = "return (a + b"
	userHstr6Wrong = "return a * b"
	userHstr6Right = "return a + b"
	// a command that isn't one, for its unclosed test
	userHstr6Loose = "if [[ -f sum.go ]; then cat sum.go; fi"

	userHstr6Prompt  = "Make the tests pass."
	userHstr6First   = "Sum multiplies now."
	userHstr6Again   = "I looked again and left it."
	userHstr6Last    = "Sum adds now."
	userHstr6Failure = "Sum(2, 3) = -1, want 5"
	// what each run may spend, in nano-USD
	userHstr6Budget = 10_000_000_000

	// how a fresh session of a long run begins, and the budget of the long run's context in tokens
	userHstr6Fresh         = "Continue with the remaining items from the previous session."
	userHstr6WorkingBudget = 20_000
)

// The policy Dana's devices verify: the bench measured the cheap model for the weak harness and the dearer one for the
// strong harness. It gave the weak one the typed tools, since a weak agent edits with bash and ur in an enclave, and
// turned no other switch either way.
func userHstr6Policy(policy *sidecar.ComputePolicy) {
	userBot11Policy(policy)
	policy.Tags = nil
	provider := policy.Provider(userTeeProvider)
	for _, row := range provider.Models {
		switch provider.Id + "-" + row.Model + "-off" {
		case userHstr6Lean:
			row.HarnessStrength, row.Measured, row.MeasuredOn = sidecar.HarnessStrengthWeak, true, userHstr6Day
			row.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: userHstr6Day, TypedTools: sidecar.HarnessSwitchOn}
		case userHstr6Guided:
			row.HarnessStrength, row.Measured, row.MeasuredOn = sidecar.HarnessStrengthStrong, true, userHstr6Day
		}
	}
}

// Dana's desk, with the repo in her enclave.
type userHstr6Desk struct {
	*userBot11Desk
	repoId sidecar.Id
	// the pushed commit, whose test fails
	first string
}

// A desk whose container has a `go` of the case's own, and the repo whose test fails.
func newUserHstr6Desk(ctx context.Context, t testing.TB, dana *userBot11Desk) *userHstr6Desk {
	t.Helper()
	desk, container := dana.desk, dana.container
	if err := os.WriteFile(filepath.Join(container.bin, "go"), []byte(userBot10Go), 0o755); err != nil {
		t.Fatal(err)
	}
	self := &userHstr6Desk{userBot11Desk: dana}
	self.repoId = desk.laptop.source(ctx, t, map[string]string{
		"go.mod":      "module example.com/orchard\n\ngo 1.27\n",
		"sum.go":      "package orchard\n\n// " + desk.canary("Sum adds two crates") + "\nfunc Sum(a, b int) int {\n\t" + userHstr6Start + "\n}\n",
		"sum_test.go": "package orchard\n\n// " + desk.canary("TestSum wants 5 of 2 and 3") + "\n",
	})
	desk.build.clone(ctx, t, self.repoId, container.root)
	self.first = desk.build.git.run("-C", container.root, "rev-parse", "HEAD")
	return self
}

// The repo as Dana pushed it, the last run's work gone.
func (self *userHstr6Desk) reset(t testing.TB) {
	t.Helper()
	git := self.desk.build.git
	git.run("-C", self.container.root, "reset", "--hard", "--quiet", self.first)
	git.run("-C", self.container.root, "clean", "--force", "-d", "--quiet")
}

// Fails unless sum.go holds line.
func (self *userHstr6Desk) wantLine(t testing.TB, when, line string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(self.container.root, "sum.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "\t"+line+"\n") {
		t.Fatalf("%s sum.go holds no %q:\n%s", when, line, data)
	}
}

// How often the enclave ran command so far.
func (self *userHstr6Desk) ran(command string) int {
	count := 0
	for _, run := range self.container.started() {
		if run.command == command {
			count++
		}
	}
	return count
}

// An edit of the function that the test calls, as the scripted model calls it.
func userHstr6Edit(t testing.TB, id, from, to string) *computetest.ScriptedToolCall {
	t.Helper()
	return userBot9Call(t, id, "edit", map[string]any{"path": "sum.go", "edits": []map[string]string{{"oldText": from, "newText": to}}})
}

// What the parser says of sum.go once it holds userHstr6Open.
func userHstr6Syntax(t testing.TB) string {
	t.Helper()
	_, err := parser.ParseFile(token.NewFileSet(), "sum.go", "package orchard\n\nfunc Sum(a, b int) int {\n\t"+userHstr6Open+"\n}\n", parser.SkipObjectResolution)
	var list scanner.ErrorList
	if !errors.As(err, &list) || len(list) == 0 {
		t.Fatalf("the broken file parses: %v", err)
	}
	return list[0].Msg
}

// The one-step plan a strong agent writes before its first edit.
func (self *userHstr6Desk) plan(t testing.TB) *computetest.ScriptedToolCall {
	t.Helper()
	return userBot9Call(t, "plan", sidecar.AgentToolWorkPlan, map[string]any{"goal": "The tests pass", "done": "go test passes", "first_pass": []string{"work"}, "deadline": "in an hour",
		"steps": []map[string]any{{"id": "work", "title": "Mend what the tests name", "makes": []string{"sum.go"}, "state": string(sidecar.AgentWorkDoing)}}})
}

// Opens an agent of Dana's in her enclave, under the run's budget.
func (self *userHstr6Desk) open(ctx context.Context, t testing.TB, name, model string) *userParAgent {
	t.Helper()
	return self.desk.build.openSpec(ctx, t, &sidecar.HarnessAgentSpec{Name: name, Model: model, Budget: &sidecar.HarnessBudget{RunNanoUsd: userHstr6Budget}})
}

// Holds: the run ended with the one check, passed, after two failures that each went back to the model once, in no more
// than three attempts and inside its budget. The requests are the run's, one for each of its eight answers.
func (self *userHstr6Desk) checkAttempts(ctx context.Context, t testing.TB, agent *userParAgent, events []*sidecar.HarnessEvent, from, tests int) []*computetest.ScriptedCall {
	t.Helper()
	checkUserBot10End(t, events, from, userBot10Passed("tests pass, files parse (sum.go)"))
	if ran := self.ran(userBot10Test) - tests; ran != 3 {
		t.Fatalf("%s's work was tested %d times for three answers", agent.Name(), ran)
	}
	calls := self.calls(agent.Run().Id(), agent.model)
	if len(calls) != 8 {
		t.Fatalf("%s asked its model %d times, want 8\n%s", agent.Name(), len(calls), userParShown(events[from:]))
	}
	const failed = "Check failed. Repair the result before delivering it."
	repair, second := userParHeard(calls[5], failed), userParHeard(calls[6], "Attempt 2. "+failed)
	if len(repair) != 1 || !strings.HasPrefix(repair[0], failed) || !strings.Contains(repair[0], userHstr6Failure) {
		t.Fatalf("%s's first failure went back as %q", agent.Name(), repair)
	}
	if len(second) != 1 || !strings.Contains(second[0], userHstr6Failure) || !strings.Contains(second[0], "sum.go") {
		t.Fatalf("%s's second failure went back as %q", agent.Name(), second)
	}
	if userBot9Holds(calls[7], "Attempt 3.") {
		t.Fatalf("%s began a third attempt", agent.Name())
	}
	var meter *sidecar.HarnessTurnMeter
	for _, event := range events[from:] {
		if shown := event.TurnMeter(); shown != nil {
			meter = shown
		}
	}
	if meter == nil || meter.BudgetLeft == nil || meter.RunNanoUsd == 0 || userHstr6Budget < meter.RunNanoUsd {
		t.Fatalf("%s's last meter reads %+v on a budget of %d nano-USD", agent.Name(), meter, uint64(userHstr6Budget))
	}
	checkUserHstrSigned(ctx, t, self.userBot11Desk, self.desk.build, agent, map[string]int{agent.model: len(calls)})
	return calls
}

// Steps 1 and 3 for the weak harness. The file goes through a state that doesn't parse, a command with a syntax error
// runs, and the try after the second failure goes on in the same context.
func (self *userHstr6Desk) testLean(ctx context.Context, t testing.TB) {
	t.Helper()
	agent := self.open(ctx, t, "dana-lean", userHstr6Lean)
	tests, open := self.ran(userBot10Test), computetest.NewScriptedStall(0)
	loose := userBot12Does(userBot9Call(t, "loose", "bash", map[string]any{"command": userHstr6Loose}))
	loose.Stall = open
	self.script(t,
		userBot11Prompted(agent, userHstr6Prompt, userBot12Does(userBot9Call(t, "look", "read", map[string]any{"path": "sum.go"}))),
		userBot11After(agent, "look", userBot12Does(userHstr6Edit(t, "break", userHstr6Start, userHstr6Open))),
		userBot11After(agent, "break", loose),
		userBot11After(agent, "loose", userBot12Does(userHstr6Edit(t, "mend", userHstr6Open, userHstr6Wrong))),
		userBot11After(agent, "mend", userBot12Said(userHstr6First)),
		agent.told("Check failed. Repair", userBot12Said(userHstr6Again)),
		agent.told("Attempt 2.", userBot12Does(userHstr6Edit(t, "right", userHstr6Wrong, userHstr6Right))),
		userBot11After(agent, "right", userBot12Said(userHstr6Last)))
	from := agent.prompt(t, userHstr6Prompt)
	agent.awaitStall(ctx, t, open)
	self.wantLine(t, "after the weak run's edit", userHstr6Open)
	open.Release()
	events := agent.settled(t, from)

	for _, id := range []string{"break", "mend", "right"} {
		if edit := userParCallOf(t, events, from, id); edit.failed {
			t.Fatalf("the weak run's edit %s was refused: %s", id, edit.text)
		}
	}
	if self.ran(userHstr6Loose) != 1 || self.ran("syntax of "+userHstr6Loose) != 0 {
		t.Fatalf("the weak run's command with a syntax error ran %d times and was checked first %d times", self.ran(userHstr6Loose), self.ran("syntax of "+userHstr6Loose))
	}
	calls := self.checkAttempts(ctx, t, agent, events, from, tests)
	for _, id := range []string{"break", "loose", "mend"} {
		if !userBot9HasCall(calls[6], id) {
			t.Fatalf("the weak run's second attempt lost its context: no call %s", id)
		}
	}
	if !userBot9Holds(calls[6], userHstr6First) || !userBot9Holds(calls[6], userHstr6Again) {
		t.Fatal("the weak run's second attempt lost its first one's answers")
	}
	self.wantLine(t, "after the weak run", userHstr6Right)
	agent.finish(t)
}

// Steps 2 and 3 for the strong harness. The same edit and the same command are refused before either has an effect, and the
// second failure starts again from the run's start.
func (self *userHstr6Desk) testGuided(ctx context.Context, t testing.TB) {
	t.Helper()
	agent := self.open(ctx, t, "dana-guided", userHstr6Guided)
	tests, checked := self.ran(userBot10Test), self.ran("syntax of "+userHstr6Loose)
	ran, refused := self.ran(userHstr6Loose), computetest.NewScriptedStall(0)
	loose := userBot12Does(userBot9Call(t, "loose", "bash", map[string]any{"command": userHstr6Loose}))
	loose.Stall = refused
	self.script(t,
		userBot11Prompted(agent, userHstr6Prompt, userBot12Does(self.plan(t))),
		userBot11After(agent, "plan", userBot12Does(userHstr6Edit(t, "break", userHstr6Start, userHstr6Open))),
		userBot11After(agent, "break", loose),
		userBot11After(agent, "loose", userBot12Does(userHstr6Edit(t, "wrong", userHstr6Start, userHstr6Wrong))),
		userBot11After(agent, "wrong", userBot12Said(userHstr6First)),
		agent.told("Check failed. Repair", userBot12Said(userHstr6Again)),
		agent.told("Attempt 2.", userBot12Does(userHstr6Edit(t, "right", userHstr6Wrong, userHstr6Right))),
		userBot11After(agent, "right", userBot12Said(userHstr6Last)))
	from := agent.prompt(t, userHstr6Prompt)
	agent.awaitStall(ctx, t, refused)
	self.wantLine(t, "after the strong run's refused edit", userHstr6Start)
	refused.Release()
	events := agent.settled(t, from)

	if edit := userParCallOf(t, events, from, "break"); !edit.failed || !strings.Contains(edit.text, userHstr6Syntax(t)) {
		t.Fatalf("the strong run's broken edit answered %q, failed %t", edit.text, edit.failed)
	}
	if command := userParCallOf(t, events, from, "loose"); !strings.Contains(command.text, "syntax error") {
		t.Fatalf("the strong run's command with a syntax error answered %q", command.text)
	}
	if self.ran(userHstr6Loose) != ran || self.ran("syntax of "+userHstr6Loose) != checked+1 {
		t.Fatalf("the strong run's command with a syntax error ran %d times and was checked %d times", self.ran(userHstr6Loose)-ran, self.ran("syntax of "+userHstr6Loose)-checked)
	}
	calls := self.checkAttempts(ctx, t, agent, events, from, tests)
	for _, id := range []string{"plan", "break", "loose", "wrong"} {
		if userBot9HasCall(calls[6], id) {
			t.Fatalf("the strong run's second attempt still carries the call %s of its first", id)
		}
	}
	if userBot9Holds(calls[6], userHstr6First) || userBot9Holds(calls[6], userHstr6Again) || !userBot9Holds(calls[6], userHstr6Prompt) {
		t.Fatal("the strong run's second attempt did not start from the run's start")
	}
	self.wantLine(t, "after the strong run", userHstr6Right)
	agent.finish(t)
}

// Step 4. The next version of the policy turns parse gates on for the weak model. Its next run, which Dana types at the
// enclave's terminal, has the broken edit refused.
func (self *userHstr6Desk) testGateOn(ctx context.Context, t testing.TB) {
	t.Helper()
	self.measure(ctx, t, userHstr6Lean, func(row *sidecar.ComputePolicyModel) {
		row.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: userHstr6Day, TypedTools: sidecar.HarnessSwitchOn, ParseGates: sidecar.HarnessSwitchOn}
	})
	const prompt = "Make the tests pass again."
	agent := self.open(ctx, t, "dana-lean-gated", userHstr6Lean)
	self.script(t,
		agent.told(prompt, userBot12Does(userBot9Call(t, "look", "read", map[string]any{"path": "sum.go"}))),
		userBot11After(agent, "look", userBot12Does(userHstr6Edit(t, "break", userHstr6Start, userHstr6Open))),
		userBot11After(agent, "break", userBot12Does(userHstr6Edit(t, "right", userHstr6Start, userHstr6Right))),
		userBot11After(agent, "right", userBot12Said(userHstr6Last)))
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	from, want := len(agent.feed.shown()), userBot10Passed("tests pass, files parse (sum.go)")
	if output := userBot10Terminal(ctx, t, self.desk.build.cli, agent.Name(), prompt, want); !strings.Contains(output, userHstr6Last) {
		t.Fatalf("ur harness prints no %q: %.6000q", userHstr6Last, output)
	}
	events := agent.settled(t, from)
	checkUserBot10End(t, events, from, want)
	if edit := userParCallOf(t, events, from, "break"); !edit.failed || !strings.Contains(edit.text, userHstr6Syntax(t)) {
		t.Fatalf("with parse gates on, the weak run's broken edit answered %q, failed %t", edit.text, edit.failed)
	}
	self.wantLine(t, "after the gated run", userHstr6Right)
	agent.finish(t)
}

// Holds: whatever the switches say, a run whose tests never pass is checked once at each answer, hears of each attempt's
// failure once in it, and makes three attempts. The policy turns what it can of the model's checks and retries against
// their strength's default. Then the run asks Dana, who leaves it there. opening is what the first answer calls before
// its edit.
func (self *userHstr6Desk) testNeverPasses(ctx context.Context, t testing.TB, name, model string, settings *sidecar.HarnessModelSettings, opening ...*computetest.ScriptedToolCall) {
	t.Helper()
	const attempts = 3
	self.measure(ctx, t, model, func(row *sidecar.ComputePolicyModel) { row.HarnessSettings = settings })
	prompt := "Make the tests pass, " + name + "."
	agent := self.open(ctx, t, name, model)
	turns, held := []*computetest.ScriptedTurn{}, userHstr6Start
	for attempt := 1; attempt <= attempts; attempt++ {
		id, next := fmt.Sprintf("try-%d", attempt), fmt.Sprintf("return -%d", attempt)
		edit := userHstr6Edit(t, id, held, next)
		held = next
		if attempt == 1 {
			turns = append(turns, userBot11Prompted(agent, prompt, userBot12Does(append(slices.Clone(opening), edit)...)))
		} else {
			turns = append(turns, agent.told(fmt.Sprintf("Attempt %d.", attempt), userBot12Does(edit)))
		}
		turns = append(turns, userBot11After(agent, id, userBot12Said(fmt.Sprintf("Try %d is in.", attempt))),
			agent.told("Check failed. Repair", userBot12Said(fmt.Sprintf("I left try %d as it is.", attempt))))
	}
	self.script(t, turns...)
	tests, from := self.ran(userBot10Test), agent.prompt(t, prompt)
	offer := agent.awaitOffer(t, from, "TestSum")
	if !strings.Contains(offer.Title, sidecar.HarnessStopCheckFailed) {
		t.Fatalf("after its last attempt %s asks %q", name, offer.Title)
	}
	agent.respond(t, offer, map[string]any{"cancelled": true})
	events := agent.settledFor(t, from, sidecar.HarnessStopCheckFailed)
	if check := userBot10End(t, events, from); check.Result != "failed" || !strings.Contains(check.Detail, userHstr6Failure) {
		t.Fatalf("%s ended with the check %+v", name, check)
	}
	if ran := self.ran(userBot10Test) - tests; ran != 2*attempts {
		t.Fatalf("%s's work was tested %d times for %d answers", name, ran, 2*attempts)
	}
	calls := self.calls(agent.Run().Id(), model)
	if len(calls) != len(turns) {
		t.Fatalf("%s asked its model %d times, want %d", name, len(calls), len(turns))
	}
	fresh := settings.FreshRetries == sidecar.HarnessSwitchOn
	for attempt := 1; attempt <= attempts; attempt++ {
		first, repair := calls[3*(attempt-1)], calls[3*(attempt-1)+2]
		// the failure an attempt began with, its own and, in one context, those of the attempts before it
		want := min(attempt, 2)
		if !fresh {
			want = 2*attempt - 1
		}
		if told := userParHeard(repair, "Check failed. Repair"); len(told) != want {
			t.Fatalf("in attempt %d %s was told of a failed check %d times, want %d", attempt, name, len(told), want)
		}
		if attempt != 1 && userBot9HasCall(first, fmt.Sprintf("try-%d", attempt-1)) == fresh {
			t.Fatalf("attempt %d of %s, with fresh retries %t, holds the call of the one before: %t", attempt, name, fresh, !fresh)
		}
	}
	var spent uint64
	for _, event := range events[from:] {
		if shown := event.TurnMeter(); shown != nil {
			spent = shown.RunNanoUsd
		}
	}
	if spent == 0 || userHstr6Budget < spent {
		t.Fatalf("%s spent %d nano-USD of its budget of %d", name, spent, uint64(userHstr6Budget))
	}
	checkUserHstrSigned(ctx, t, self.userBot11Desk, self.desk.build, agent, map[string]int{model: len(calls)})
	self.wantLine(t, "after "+name, held)
	agent.finish(t)
}

// The signed run holds one live entry for each call the models answered, by model.
func checkUserHstrSigned(ctx context.Context, t testing.TB, desk *userBot11Desk, machine *userParMachine, agent *userParAgent, want map[string]int) {
	t.Helper()
	runId := agent.Run().Id()
	userBot4Flush(ctx, t, machine.writer)
	view, err := desk.desk.reader.SessionReader().Open(ctx, desk.desk.vaultId, runId)
	if err != nil {
		t.Fatalf("open the signed run of %s: %v", agent.Name(), err)
	}
	counts := map[string]int{}
	for _, call := range view.Calls {
		entry, found := desk.desk.reader.Reader().Entry(view.LogId, call.EntryId)
		if !found || entry.State != sidecar.RecordEntryLive || call.WriterSidecarId != machine.core.Identity().SidecarId || call.Body == nil {
			t.Fatalf("a call of %s has no signed entry of its device", agent.Name())
		}
		counts[call.Body.GetModel()]++
	}
	if fmt.Sprint(counts) != fmt.Sprint(want) {
		t.Fatalf("the record of %s holds the calls %v, want %v", agent.Name(), counts, want)
	}
}

// A long run on Dana's laptop: an open-ended plan of two steps over a log longer than the context's budget.
type userHstr6Long struct {
	*userParAgent
	desk   *userBot11Desk
	from   int
	held   *computetest.ScriptedStall
	lastId string
}

// Lets the held answer go and answers the request after it with calls, held in turn. It gives that request.
func (self *userHstr6Long) step(ctx context.Context, t testing.TB, match *computetest.ScriptedMatch, calls ...*computetest.ScriptedToolCall) *computetest.ScriptedCall {
	t.Helper()
	match.Model = self.model
	turn, previous := &computetest.ScriptedTurn{Match: match, ToolCalls: calls, Stall: computetest.NewScriptedStall(0)}, self.held
	self.desk.script(t, turn)
	self.lastId, self.held = calls[len(calls)-1].Id, turn.Stall
	if previous != nil {
		previous.Release()
	}
	self.awaitStall(ctx, t, turn.Stall)
	for _, call := range slices.Backward(self.desk.calls(self.Run().Id(), self.model)) {
		// a summary is prepared beside the run
		if !userBot9Holds(call, "Summarize the conversation above") {
			return call
		}
	}
	t.Fatalf("%s's model was never asked", self.Name())
	return nil
}

// The long run's plan of two steps, in these states.
func userHstr6LongPlan(t testing.TB, id string, states ...sidecar.AgentWorkState) *computetest.ScriptedToolCall {
	t.Helper()
	return userBot9Call(t, id, sidecar.AgentToolWorkPlan, map[string]any{"goal": "Sum up the log", "done": "Both halves are read", "open_ended": true, "steps": []map[string]any{
		{"id": "first", "title": "Read the first half", "state": string(states[0])}, {"id": "second", "title": "Read the second half", "state": string(states[1])}}})
}

// Opens the run, whose first answer plans, and gives what its first step reads.
func openUserHstr6Long(ctx context.Context, t testing.TB, dana *userBot11Desk, name, prompt string) *userHstr6Long {
	t.Helper()
	run := &userHstr6Long{userParAgent: dana.desk.laptop.open(ctx, t, name, userHstr6Lean), desk: dana}
	var log strings.Builder
	for line := range 15_000 {
		fmt.Fprintf(&log, "%05d a crate came in and was counted\n", line+1)
	}
	if err := os.WriteFile(filepath.Join(run.workspace, "log.txt"), []byte(log.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	turn := userBot11Prompted(run.userParAgent, prompt, userBot12Does(userHstr6LongPlan(t, "plan", sidecar.AgentWorkDoing, sidecar.AgentWorkTodo)))
	turn.Stall = computetest.NewScriptedStall(0)
	dana.script(t, turn)
	run.held, run.lastId = turn.Stall, "plan"
	run.from = run.prompt(t, prompt)
	run.awaitStall(ctx, t, turn.Stall)
	return run
}

// A read of the log's index'th page.
func (self *userHstr6Long) page(t testing.TB, index int) *computetest.ScriptedToolCall {
	t.Helper()
	return userBot9Call(t, fmt.Sprintf("page-%d", index), "read", map[string]any{"path": "log.txt", "offset": 1 + index*240, "limit": 240})
}

// Ends the run in words.
func (self *userHstr6Long) end(ctx context.Context, t testing.TB) {
	t.Helper()
	self.desk.script(t, userBot11After(self.userParAgent, self.lastId, userBot12Said("Every crate was counted.")))
	self.held.Release()
	self.settled(t, self.from)
	made := self.desk.calls(self.Run().Id(), self.model)
	checkUserHstrSigned(ctx, t, self.desk, self.machine, self.userParAgent, map[string]int{self.model: len(made)})
	self.finish(t)
}

// Also: the weak run keeps one session through a compaction and past a finished step. Once the policy turns fresh
// sessions on for its model, the next run leaves its finished step's session behind.
func testUserHstr6Long(ctx context.Context, t testing.TB, dana *userBot11Desk) {
	t.Helper()
	prompt := dana.canary("Sum up log.txt.")
	summary := dana.canary("The first pages were read, a crate a line.")
	dana.measure(ctx, t, userHstr6Lean, func(row *sidecar.ComputePolicyModel) { row.Amplifiers.WorkingBudget = userHstr6WorkingBudget })
	run := openUserHstr6Long(ctx, t, dana, "dana-long", prompt)
	dana.script(t, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: run.model, UserText: "Summarize the conversation above"}, Text: []string{summary}})
	const pageLimit = 60
	pages, compacted := 0, false
	for ; pages < pageLimit && !compacted; pages++ {
		compacted = userBot9Holds(run.step(ctx, t, &computetest.ScriptedMatch{AfterToolCallId: run.lastId}, run.page(t, pages)), summary)
	}
	if !compacted {
		t.Fatalf("after %d pages no summary took the older ones' place", pages)
	}
	last := run.lastId
	request := run.step(ctx, t, &computetest.ScriptedMatch{AfterToolCallId: last}, userHstr6LongPlan(t, "half", sidecar.AgentWorkDone, sidecar.AgentWorkDoing))
	if !userBot9HasCall(request, last) {
		t.Fatalf("the request after %s does not carry it", last)
	}
	request = run.step(ctx, t, &computetest.ScriptedMatch{AfterToolCallId: "half"}, run.page(t, pages))
	if !userBot9HasCall(request, last) || !userBot9HasCall(request, "half") || !userBot9Holds(request, summary) || userBot9Holds(request, userHstr6Fresh) {
		t.Fatal("the weak run left its session at a finished step")
	}
	run.end(ctx, t)
	compactions := 0
	for _, event := range run.feed.shown()[run.from:] {
		var reason string
		if event.Type == sidecar.HarnessEventCompactionEnd && event.Decode("reason", &reason) && reason == sidecar.HarnessCompactionThreshold && event.Field("result") != nil {
			compactions++
		}
	}
	if compactions != 1 {
		t.Fatalf("the app showed %d compactions of the weak run, want 1", compactions)
	}

	dana.measure(ctx, t, userHstr6Lean, func(row *sidecar.ComputePolicyModel) {
		row.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: userHstr6Day, FreshSessions: sidecar.HarnessSwitchOn}
	})
	prompt = dana.canary("Sum up log.txt once more.")
	run = openUserHstr6Long(ctx, t, dana, "dana-long-fresh", prompt)
	run.step(ctx, t, &computetest.ScriptedMatch{AfterToolCallId: "plan"}, run.page(t, 0))
	run.step(ctx, t, &computetest.ScriptedMatch{AfterToolCallId: "page-0"}, userHstr6LongPlan(t, "half", sidecar.AgentWorkDone, sidecar.AgentWorkDoing))
	request = run.step(ctx, t, &computetest.ScriptedMatch{AfterUserText: userHstr6Fresh}, run.page(t, 1))
	if slices.ContainsFunc([]string{"plan", "page-0", "half"}, func(id string) bool { return userBot9HasCall(request, id) }) || !userBot9Holds(request, prompt) || !userBot9Holds(request, "second") {
		t.Fatal("with fresh sessions on, the finished step's session went on, or the new one lacks Dana's words or the open step")
	}
	run.end(ctx, t)
}
