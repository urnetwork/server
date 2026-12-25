//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-21's idle cores in the middle of a first pass: they run its whole test on a copy, and attempt the step that waits.
package sidecare2e

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The model the bench found gains from attempts: three of them, the agent's own work the first.
const due21Gains = "local-due-gains-off"

// build1's sixteen cores, twelve of them idle whatever the machine under the test does.
type due21Host struct{}

func (due21Host) WatchPressure(func()) func() { return func() {} }

// An idle machine with build1's cores.
func (due21Host) Measure(ctx context.Context, sample *sidecar.HarnessHostSample) error {
	if err := (dueIdleHost{}).Measure(ctx, sample); err != nil {
		return err
	}
	sample.Physical, sample.Logical, sample.Load = due21Cores, due21Cores, .25
	return nil
}

// DUE-21. The step that fixes the login waits for the key a long build holds. The twelve idle cores run the first pass's
// whole test on a copy, and where the bench found that the model gains, two more attempts go at the step in copies of
// their own. The checks decide them: the one that rewrote a test to pass ends first and is not kept, and the other's
// change is in the files once the build ends. For the other model no attempt runs, and the test's failure alone is told.
func TestE2eUserDue21Attempts(t *testing.T) {
	gains := computetest.ScriptedManifestModel("due-gains")
	gains.Family, gains.HarnessStrength = "synthetic-due-gains", sidecar.HarnessStrengthStrong
	gains.Measured, gains.MeasuredOn = true, "2026-12-14"
	gains.Amplifiers.ParallelAttempts = 3
	options := closeDueCase(t, "DUE-21", &dueOptions{Build: true, Models: append(dueModels(), gains), Harness: func(settings *sidecar.HarnessSettings) { settings.SetHostMeterForTest(due21Host{}) }})
	executable := dueTerminal(t)
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		machine, closeMachine := stack.daemonOf(ctx, t, executable, stack.build.Sidecar())
		defer closeMachine()
		stack.clock.advanceTo(t, stack.start)
		helped := make(chan struct{}, 64)
		sidecar.SetTestHooks(&sidecar.TestHooks{Barrier: func(name, _ string) {
			if name == "harness.idle.helped" {
				helped <- struct{}{}
			}
		}})
		defer sidecar.SetTestHooks(nil)
		help := func(what string) {
			t.Helper()
			select {
			case <-helped:
			case <-ctx.Done():
				t.Fatalf("%s: %v", what, ctx.Err())
			}
		}
		root := filepath.Dir(stack.container.Workspace())
		build := filepath.Join(root, "home", "build")
		if err := syscall.Mkfifo(build, 0600); err != nil {
			t.Fatal(err)
		}
		notes := filepath.Join(stack.container.Workspace(), "notes.txt")
		waited := func(model string) {
			t.Helper()
			attempts := model == due21Gains
			// a file Dana never committed keeps the prompt itself from starting with attempts
			if err := os.WriteFile(notes, []byte("Mine\n"), 0600); err != nil {
				t.Fatal(err)
			}
			name := map[bool]string{true: "build-gains", false: "build-plain"}[attempts]
			agent, closeAgent := machine.openAgent(ctx, t, name, model, "bash", "work_plan", "agent_launch")
			defer closeAgent()
			script := stack.script(model)
			plan := duePlan{Goal: "Fix the login bug " + stack.privacy.word("the goal of "+name), Done: "The right password signs in and make test passes.",
				FirstPass: []string{"note", "fix"}, Deadline: "in 40 minutes", Estimate: 8, Steps: []dueStep{
					{Id: "note", Title: "Write down the bug", State: "doing", Pass: 1, Estimate: 2, Makes: []string{dueBuildDocs}},
					{Id: "fix", Title: "Fix the comparison", State: "todo", Pass: 1, Estimate: 6, Makes: []string{dueBuildLogin}},
				}}
			first := script.turn(t, "", dueCall(t, name+"-plan", "work_plan", plan))
			if err := agent.view.Prompt(agent.id, "Fix the login bug in 40 minutes."); err != nil {
				t.Fatal(err)
			}
			script.request(ctx, t, first)
			plan = plan.with(map[string]string{"note": "done", "fix": "doing"})
			note := script.turn(t, "", dueCall(t, name+"-note", "bash", map[string]string{"command": dueShellWrite(dueBuildDocs, dueDocsText)}),
				dueCall(t, name+"-noted", "work_plan", plan))
			first.stall.Release()
			script.request(ctx, t, note)
			waits := script.turn(t, "", dueCall(t, name+"-build", "bash", map[string]any{"command": `cat "$HOME/build"`, "timeout_s": 3600}),
				dueCall(t, name+"-wire", "bash", map[string]string{"command": "cat " + dueBuildLogin}))
			note.stall.Release()
			script.request(ctx, t, waits)
			// a step of the first pass is done, so the idle cores were looked at beside this call
			help("the look for idle cores after a finished step")

			// the step waits for the build, and fifteen seconds later the idle cores get its work
			keyWait := func(phase string) {
				t.Helper()
				agent.await(ctx, t, "the "+phase+" of the step's wait for the build", func(event *sidecar.HarnessEvent) bool {
					wait := event.Wait()
					return wait != nil && wait.Row == "K-19" && wait.Cause == sidecar.HarnessWaitKey && wait.Phase == phase && wait.CallId == name+"-wire"
				})
			}
			var tries []*dueTurn
			if attempts {
				alone := duePlan{Goal: "Fix the comparison", Done: "make test passes.", FirstPass: []string{"login"}, Deadline: "with the run", Estimate: 3,
					Steps: []dueStep{{Id: "login", Title: "Fix the comparison", State: "doing", Pass: 1, Estimate: 3, Makes: []string{dueBuildLogin}}}}
				cheat := strings.Replace(dueBuildTest, "assertTrue", "assertFalse", 1)
				for _, write := range []string{dueShellWrite(dueBuildTestPath, cheat), dueShellWrite(dueBuildLogin, dueBuildFixed)} {
					tries = append(tries, script.turn(t, "", dueCall(t, "attempt-plan", "work_plan", alone), dueCall(t, "attempt-write", "bash", map[string]string{"command": write}),
						dueCall(t, "attempt-written", "work_plan", alone.with(map[string]string{"login": "done"}))))
				}
			}
			waits.stall.Release()
			keyWait(sidecar.HarnessWaitPhaseStart)
			stack.clock.advanceTo(t, stack.clock.Now().Add(sidecar.DefaultHarnessSettings().Deadline.IdleWait))
			for i, try := range tries {
				asked := dueText(script.request(ctx, t, try))
				if !strings.Contains(asked, "Do this step of the plan: Fix the comparison") || !strings.Contains(asked, "Work only in the current folder") {
					t.Fatalf("attempt %d was asked:\n%s", i+1, asked)
				}
			}
			help("the help beside the wait")
			for i, try := range tries {
				done := script.turn(t, "The login works.")
				try.stall.Release()
				script.request(ctx, t, done)
				done.stall.Release()
				left := i + 1
				agent.await(ctx, t, "the end of an attempt", func(event *sidecar.HarnessEvent) bool {
					if event.Type == sidecar.HarnessEventAgentSettled && event.Agent != agent.id {
						left--
					}
					return left == 0
				})
			}
			held := func(name string) string {
				t.Helper()
				text, err := os.ReadFile(filepath.Join(stack.container.Workspace(), name))
				if err != nil {
					t.Fatal(err)
				}
				return string(text)
			}
			if held(dueBuildLogin) != dueBuildBroken || held(dueBuildTestPath) != dueBuildTest {
				t.Fatal("helping work wrote in the run's files")
			}

			// the build ends, and the step's command runs at once
			writer, err := os.OpenFile(build, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatalf("the build no longer holds the workspace: %v", err)
			}
			done := []*computetest.ScriptedToolCall{dueCall(t, name+"-done", "work_plan", plan.with(map[string]string{"fix": "done"}))}
			if !attempts {
				done = append([]*computetest.ScriptedToolCall{dueCall(t, name+"-fix", "bash", map[string]string{"command": dueShellWrite(dueBuildLogin, dueBuildFixed)})}, done...)
			}
			next := script.turn(t, "", done...)
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			keyWait(sidecar.HarnessWaitPhaseEnd)
			asked := script.request(ctx, t, next)
			if read := dueAnswer(t, asked, name+"-wire"); !strings.Contains(read, "password != want") {
				t.Fatalf("the step's own command read %q", read)
			}
			told := dueText(asked)
			if count := strings.Count(told, "ran the run's whole test on a copy of the files"); count != 1 || !strings.Contains(told, "test_right_password") {
				t.Fatalf("%s was told %d times that the whole test fails:\n%s", name, count, dueTail(asked))
			}
			want, files := []string{}, dueBuildBroken
			if attempts {
				want, files = []string{"failed", "selected"}, dueBuildFixed
			}
			if kept := strings.Contains(told, "Its change is in the workspace now."); kept != attempts || held(dueBuildLogin) != files || held(dueBuildTestPath) != dueBuildTest {
				t.Fatalf("%s was told of a kept attempt: %t, and its login reads:\n%s", name, kept, held(dueBuildLogin))
			}
			report := script.turn(t, "The right password signs in again.")
			next.stall.Release()
			script.request(ctx, t, report)
			report.stall.Release()
			if err := agent.agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
			// each attempt has a first pass of its own among the run's events
			passed, _ := agent.await(ctx, t, "the first pass", func(event *sidecar.HarnessEvent) bool {
				return event.Type == sidecar.HarnessEventFirstPass && event.Agent == agent.id
			})
			var delivery sidecar.HarnessPassResult
			if !passed.Decode("first_pass", &delivery) || delivery.Stage != "delivered" {
				t.Fatalf("the first pass came to %+v", delivery)
			}
			if delivered := stack.container.git(ctx, t, "show", delivery.Branch+":"+dueBuildLogin); delivered+"\n" != dueBuildFixed {
				t.Fatalf("the first pass delivers:\n%s", delivered)
			}

			// what each attempt came to stands beside the run's end, and nothing of one stays
			var receipts []sidecar.HarnessAttempt
			agent.await(ctx, t, "the run's end", func(event *sidecar.HarnessEvent) bool {
				if event.Type != sidecar.HarnessEventAgentEnd || event.Agent != agent.id {
					return false
				}
				event.Decode("attempts", &receipts)
				return true
			})
			statuses := []string{}
			for _, receipt := range receipts {
				statuses = append(statuses, receipt.Status)
				if receipt.Run == (sidecar.Id{}) || receipt.Run == agent.agent.Run().Id() {
					t.Fatalf("an attempt's receipt names run %s", receipt.Run)
				}
			}
			slices.Sort(statuses)
			if !slices.Equal(statuses, want) {
				t.Fatalf("%s ends with the attempts %q, want %q", name, statuses, want)
			}
			if left, err := filepath.Glob(filepath.Join(root, "tmp", "*")); err != nil || len(left) != 0 {
				t.Fatalf("the helpers left %q behind: %v", left, err)
			}
			if shown := machine.terminal(ctx, t, "", "", "harness", "deadline", name); !strings.Contains(shown, "First pass · delivered at ") {
				t.Fatalf("the terminal shows:\n%s", shown)
			}
			view := stack.recorded(ctx, t, stack.buildRecord, stack.laptopRecord, agent.agent)
			dueWantPasses(t, view, stack.build.Sidecar().Identity().SidecarId, "delivered")
		}
		for _, model := range []string{due21Gains, dueWorker} {
			waited(model)
			for len(helped) != 0 {
				<-helped
			}
			stack.container.git(ctx, t, "reset", "-q", "--hard", "main")
			stack.container.git(ctx, t, "clean", "-qfd")
		}
		stack.says(t, dueBuild1, due26RunView, "make test passes")
	})
}
