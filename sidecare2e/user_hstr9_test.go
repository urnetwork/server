//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-9's run: Sam's agent on a model in a weak harness, with 20 minutes and a first pass of four steps the fit gives 8.
// The DUE cases' laptop, clock and scripted answers carry it (user_due_fixture_test.go).
package sidecare2e

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The cases of this family that run on the DUE cases' laptop, whose receipt names the case by its test.
var userHstrTestName = regexp.MustCompile(`^TestE2eUser(Hstr)([1-9][0-9]*)`)

// The case's models, both in a weak harness. The bench turned step checks on for both, so the meter counts a step once
// its files pass, and the refusal of later work on for the second alone.
const (
	userHstr9Weak  = "local-hstr-weak-off"
	userHstr9Stern = "local-hstr-stern-off"
)

// The files of the four first steps and of the two later ones.
const (
	userHstr9SessionTestPath = "auth/session_test.go"
	userHstr9SessionTestText = "package auth\n\nimport \"testing\"\n\nfunc TestSessionName(t *testing.T) {\n\tif (Session{Name: \"sam\"}).Name != \"sam\" {\n\t\tt.Fatal(\"a session lost its name\")\n\t}\n}\n"
	userHstr9TokenPath       = "auth/token.go"
	userHstr9TokenText       = "package auth\n\n// What a signed-in browser sends.\ntype Token struct {\n\tValue string\n}\n"
	userHstr9Refused         = "the first pass is due: deliver it before later work"
)

// Weak models, each measured to gain from one kind of help and set to have it.
func userHstr9Models() []*sidecar.InferManifestModel {
	const measuredOn = "2026-12-14"
	weak := func(name string, settings *sidecar.HarnessModelSettings) *sidecar.InferManifestModel {
		model := computetest.ScriptedManifestModel(name)
		model.Family = "synthetic-" + name
		model.HarnessStrength, model.Measured, model.MeasuredOn = sidecar.HarnessStrengthWeak, true, measuredOn
		settings.MeasuredOn = measuredOn
		model.HarnessSettings = settings
		return model
	}
	return []*sidecar.InferManifestModel{
		weak("hstr-weak", &sidecar.HarnessModelSettings{StepChecks: sidecar.HarnessSwitchOn}),
		weak("hstr-stern", &sidecar.HarnessModelSettings{StepChecks: sidecar.HarnessSwitchOn, RefuseLater: sidecar.HarnessSwitchOn}),
	}
}

// Four steps of two minutes, one after another, and two later ones.
func userHstr9Plan() duePlan {
	return duePlan{
		Goal: "Fix the login bug", Ask: "Fix the login bug.", Done: "The right password signs in and the login checks pass.",
		FirstPass: []string{"1", "2", "3", "4"}, Deadline: "in 20 minutes", Estimate: 8,
		Later: []dueLater{
			{Text: "Name the token", Why: "The next change needs its type.", Kind: "do"},
			{Text: "Document signing in", Why: "New people ask how it works.", Kind: "do"},
		},
		Steps: []dueStep{
			{Id: "1", Title: "Fix the comparison", State: "doing", Pass: 1, Estimate: 2, Makes: []string{dueLoginPath}},
			{Id: "2", Title: "Test an empty password", State: "todo", Pass: 1, Estimate: 2, After: []string{"1"}, Makes: []string{dueTestPath}},
			{Id: "3", Title: "Keep the session's name", State: "todo", Pass: 1, Estimate: 2, After: []string{"2"}, Makes: []string{dueSessionPath}},
			{Id: "4", Title: "Test the session", State: "todo", Pass: 1, Estimate: 2, After: []string{"3"}, Makes: []string{userHstr9SessionTestPath}},
			{Id: "5", Title: "Name the token", State: "todo", Pass: "later", Estimate: 3, Makes: []string{userHstr9TokenPath}},
			{Id: "6", Title: "Document signing in", State: "todo", Pass: "later", Estimate: 2, Makes: []string{dueDocsPath}},
		},
	}
}

// One of Sam's runs, up to the request at minute 3: its first two steps are done and checked, and its next answer sets a
// later step to doing while two steps of the first pass are open.
type userHstr9Run struct {
	*dueAgent
	stack  *dueStack
	script *dueScript
	name   string
	// The plan with its first two steps done and the third begun, and the same with step 5 beside it.
	half, beside duePlan
	// The answer that writes the first two steps' files, held, and the one that starts step 5.
	fix, early *dueTurn
}

// Starts a weak model on the login bug with 20 minutes, up to its written plan.
func openUserHstr9Run(ctx context.Context, t testing.TB, stack *dueStack, desktop *dueDesktop, name, model string) (*userHstr9Run, func()) {
	t.Helper()
	agent, closeAgent := desktop.openAgent(ctx, t, name, model, "read", "edit", "write", "work_plan")
	run := &userHstr9Run{dueAgent: agent, stack: stack, script: stack.script(model), name: name}
	plan := userHstr9Plan()
	run.half = plan.with(map[string]string{"1": "done", "2": "done", "3": "doing"})
	run.beside = run.half.with(map[string]string{"5": "doing"})
	first := run.script.turn(t, "", dueCall(t, "plan", "work_plan", plan))
	if err := agent.view.Prompt(agent.id, "Fix the login bug in 20 minutes. "+stack.privacy.word("Sam's prompt to "+name)); err != nil {
		t.Fatal(err)
	}
	run.script.request(ctx, t, first)
	run.fix = run.script.turn(t, "", dueWrite(t, "fix", dueLoginPath, dueLoginFixed), dueWrite(t, "test", dueTestPath, dueTestText),
		dueCall(t, "half", "work_plan", run.half))
	first.stall.Release()
	run.script.request(ctx, t, run.fix)
	return run, closeAgent
}

// Lets the first two steps finish, and answers the request that follows, whose answer starts step 5.
func (self *userHstr9Run) finishTwo(ctx context.Context, t testing.TB) *sidecar.InferRequest {
	t.Helper()
	self.early = self.script.turn(t, "", dueCall(t, "early", "work_plan", self.beside))
	self.fix.stall.Release()
	return self.script.request(ctx, t, self.early)
}

// Fails unless the card says two of the first pass's four steps were checked and about four minutes are left of it. A
// step is checked as its turn ends, so the meter shows it from the next turn on.
func (self *userHstr9Run) wantTwoChecked(t testing.TB) {
	t.Helper()
	if clock := self.deadline(t); clock.FirstChecked != 2 || clock.FirstCount != 4 || clock.RemainingMinutes != 4 || clock.BehindMinutes != 0 {
		t.Fatalf("at minute 3 the card shows %d of %d steps, %d min left and %d min behind", clock.FirstChecked, clock.FirstCount, clock.RemainingMinutes, clock.BehindMinutes)
	}
}

// Moves the clock to this long after Sam's request.
func (self *userHstr9Run) to(t testing.TB, after time.Duration) {
	t.Helper()
	self.stack.clock.advanceTo(t, self.deadline(t).Requested.Add(after))
}

// Has Sam stop the run, whose last answer was already asked for. What his app showed of it, words among it, goes to the
// case's close.
func (self *userHstr9Run) stop(ctx context.Context, t testing.TB, last *dueTurn, words ...string) {
	t.Helper()
	if stopped := self.change(t, map[string]any{"stop": true}); !stopped.Stopped {
		t.Fatal("Stop now left the run open")
	}
	last.stall.Release()
	if err := self.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	events, _, err := self.events.read()
	if err != nil {
		t.Fatalf("read what Sam's app was told of %s: %v", self.name, err)
	}
	var shown strings.Builder
	for _, event := range events {
		line, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		shown.Write(line)
		shown.WriteByte('\n')
	}
	thrShowed("laptop", self.name+"'s run", shown.String(), words...)
}

// Fails unless the plan's steps stand as want says, by id.
func (self *userHstr9Run) wantSteps(t testing.TB, when string, want map[string]sidecar.AgentWorkState) {
	t.Helper()
	steps := self.steps(t)
	for id, state := range want {
		if steps[id].State != state {
			t.Fatalf("%s step %s stands as %+v, want %s", when, id, steps[id], state)
		}
	}
}

// Steps 1 to 3 on the model's defaults.
func testUserHstr9Default(ctx context.Context, t testing.TB, stack *dueStack, desktop *dueDesktop) {
	t.Helper()
	run, closeRun := openUserHstr9Run(ctx, t, stack, desktop, "sam-login", userHstr9Weak)
	script := run.script

	// 1: minute 3, two steps of the first pass open. The later step starts as the agent chose.
	run.to(t, 3*time.Minute)
	run.finishTwo(ctx, t)
	run.wantTwoChecked(t)
	look := script.turn(t, "", dueCall(t, "look", "read", map[string]string{"path": dueLoginPath}))
	run.early.stall.Release()
	script.request(ctx, t, look)
	run.wantSteps(t, "at minute 3", map[string]sidecar.AgentWorkState{"3": sidecar.AgentWorkDoing, "4": sidecar.AgentWorkTodo, "5": sidecar.AgentWorkDoing})

	// 2: the ninth minute, past the 8 the fit gave the first pass. A read answers, step 5 goes on, and step 6 is refused.
	run.to(t, 8*time.Minute+20*time.Second)
	late := script.turn(t, "", dueWrite(t, "token", userHstr9TokenPath, userHstr9TokenText),
		dueCall(t, "late", "work_plan", run.beside.with(map[string]string{"6": "doing"})),
		dueCall(t, "look-late", "read", map[string]string{"path": userHstr9TokenPath}))
	look.stall.Release()
	request := script.request(ctx, t, late)
	dueWantMeter(t, request, "8 of 20 min · first pass 2 of 4 · about 4 min for it · 1 min behind")
	if read := dueAnswer(t, request, "look"); !strings.Contains(read, "Reports whether the password matches") {
		t.Fatalf("a read past the first pass's time answered %q", read)
	}
	if shown := desktop.terminal(ctx, t, "", "", "harness", "deadline", run.name); !strings.Contains(shown, "2 of 4 · first pass in about 4 min · due 3:20 pm") {
		t.Fatalf("ur harness deadline shows:\n%s", shown)
	}
	rest := script.turn(t, "", dueWrite(t, "session", dueSessionPath, dueSessionText), dueWrite(t, "session-test", userHstr9SessionTestPath, userHstr9SessionTestText),
		dueCall(t, "done", "work_plan", run.beside.with(map[string]string{"3": "done", "4": "done"})))
	late.stall.Release()
	request = script.request(ctx, t, rest)
	if refused := dueAnswer(t, request, "late"); !strings.Contains(refused, userHstr9Refused) {
		t.Fatalf("a later step past the first pass's time answered %q", refused)
	}
	if read := dueAnswer(t, request, "look-late"); !strings.Contains(read, "What a signed-in browser sends") {
		t.Fatalf("a read beside the refused step answered %q", read)
	}
	run.workspaceHolds(t, userHstr9TokenPath, userHstr9TokenText)
	run.wantSteps(t, "past the first pass's time", map[string]sidecar.AgentWorkState{"3": sidecar.AgentWorkDoing, "5": sidecar.AgentWorkDoing, "6": sidecar.AgentWorkTodo})

	// 3: minute 11, the last steps are done, their checks pass and the first pass is delivered. Step 6 starts.
	if clock := run.deadline(t); !clock.FirstReady.IsZero() {
		t.Fatalf("the first pass was ready at %s, before its last steps", clock.FirstReady)
	}
	run.to(t, 11*time.Minute)
	after := script.turn(t, "", dueCall(t, "after", "work_plan", run.beside.with(map[string]string{"3": "done", "4": "done", "6": "doing"})))
	rest.stall.Release()
	script.request(ctx, t, after)
	if result := run.firstPass(ctx, t); result.Checks != "passed" {
		t.Fatalf("the first pass was delivered with its checks %q", result.Checks)
	}
	clock := run.deadline(t)
	if ready := clock.FirstReady.Sub(clock.Requested); ready < 11*time.Minute || 12*time.Minute <= ready || clock.FirstChecked != 4 {
		t.Fatalf("the first pass was ready after %s with %d of 4 steps checked", ready, clock.FirstChecked)
	}
	last := script.turn(t, "I will go on after your word.")
	after.stall.Release()
	request = script.request(ctx, t, last)
	if step := run.steps(t)["6"]; step.State != sidecar.AgentWorkDoing {
		t.Fatalf("after the first pass was delivered step 6 stands as %+v, answered %q", step, dueAnswer(t, request, "after"))
	}
	if passes := run.firstPasses(t); passes != 1 {
		t.Fatalf("the first pass was delivered %d times", passes)
	}
	run.stop(ctx, t, last, userHstr9Refused)
	view := stack.recorded(ctx, t, stack.laptopRecord, stack.phoneRecord, run.agent)
	if stages := dueRecordedPasses(t, view, stack.laptop.Sidecar().Identity().SidecarId); len(stages) == 0 || stages[0].Stage != "delivered" || stages[0].Checks != "passed" {
		t.Fatalf("Sam's phone reads the run's results as %+v", stages)
	}
	closeRun()
}

// Holds: with the refusal on for the model, the same step at minute 3 is refused.
func testUserHstr9Stern(ctx context.Context, t testing.TB, stack *dueStack, desktop *dueDesktop) {
	t.Helper()
	run, closeRun := openUserHstr9Run(ctx, t, stack, desktop, "sam-stern", userHstr9Stern)
	run.to(t, 3*time.Minute)
	run.finishTwo(ctx, t)
	run.wantTwoChecked(t)
	last := run.script.turn(t, "I will finish the first pass.")
	run.early.stall.Release()
	if refused := dueAnswer(t, run.script.request(ctx, t, last), "early"); !strings.Contains(refused, "finish the first pass first: steps 3 and 4 are open") {
		t.Fatalf("with the refusal on, the later step at minute 3 answered %q", refused)
	}
	run.wantSteps(t, "at minute 3, with the refusal on,", map[string]sidecar.AgentWorkState{"3": sidecar.AgentWorkDoing, "5": sidecar.AgentWorkTodo})
	run.stop(ctx, t, last)
	closeRun()
}

// Also: Sam takes the deadline away. An hour later the first pass is behind nothing, and the later step starts.
func testUserHstr9NoDeadline(ctx context.Context, t testing.TB, stack *dueStack, desktop *dueDesktop) {
	t.Helper()
	run, closeRun := openUserHstr9Run(ctx, t, stack, desktop, "sam-no-deadline", userHstr9Weak)
	requested := run.deadline(t).Requested
	if changed := run.change(t, map[string]any{"remove": true}); !changed.Due.IsZero() || changed.Source != sidecar.HarnessDeadlineNone {
		t.Fatalf("the removed deadline reads %+v", changed)
	}
	stack.clock.advanceTo(t, requested.Add(time.Hour))
	if line := dueMeter(t, run.finishTwo(ctx, t)); strings.Contains(line, "behind") {
		t.Fatalf("with no deadline the meter reads %q", line)
	}
	last := run.script.turn(t, "I will go on after your word.")
	run.early.stall.Release()
	run.script.request(ctx, t, last)
	run.wantSteps(t, "an hour in, with no deadline,", map[string]sidecar.AgentWorkState{"3": sidecar.AgentWorkDoing, "4": sidecar.AgentWorkTodo, "5": sidecar.AgentWorkDoing})
	run.stop(ctx, t, last)
	closeRun()
}
