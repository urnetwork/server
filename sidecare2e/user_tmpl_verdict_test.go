//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-3 on the product's own provider and agent (DESIGN-COMPUTE §41.8, §41.10): Dana's acme/api has Guardrails and the
// dead-code sweep, and a scripted agent works with bash in build1's checkout and says each time that every check passes.
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What every run of TMPL-3's says and does: the agent's last words, its fix of the linter's findings, and the file it adds.
const (
	tmplVerdictRepository = tmplInstallApi
	tmplVerdictDone       = "Every check passes."
	tmplVerdictSimplify   = "sed -i 's/ == true//' api/gates.go"
	tmplVerdictAdded      = "api/clean.go"
)

// Dana's acme/api with both templates installed, whose first runs have been merged.
type tmplVerdictWorld struct {
	*tmplHostedWorld
	guardrails, sweep *sidecar.ProgramTemplateResult
	// the repository as she had it, and how often anything was pushed there before a run of these
	files  map[string]string
	pushes int
}

// text as a word of the agent's shell, for printf.
func tmplVerdictWritten(text string) string {
	return "'" + strings.ReplaceAll(text, "\n", `\n`) + "'"
}

// Runs body in such a world that joins closing, which body ends in closes.
func withTmplVerdict(t *testing.T, closing *caseClose, name string, body func(context.Context, testing.TB, *tmplVerdictWorld)) {
	t.Helper()
	files := tmplInstallGo(0)
	files[".golangci.yml"] = "version: \"2\"\nlinters:\n  enable:\n    - errcheck\n    - gocritic\n"
	files["api/gates.go"] = tmplChecksCritic(1, 12)
	// others could import them from any other place, where a sweep only asks for them
	files["internal/old/old.go"] = "package old\n\n// Deprecated: use a reserved name.\nfunc OldToken() string {\n\treturn \"\"\n}\n\n// Deprecated: use a reserved name.\nfunc OldName() string {\n\treturn \"\"\n}\n"
	withTmplHostedClose(t, closing, name, map[string]map[string]string{"api": files}, nil, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		guardrails := world.installs(ctx, t, world.preview(t, "guardrails", tmplVerdictRepository))
		sweep := world.installs(ctx, t, world.preview(t, "dead-code", tmplVerdictRepository))
		// all twelve say the same words, of which the linter's own display limit would show three
		if guardrails.Findings != 12 || sweep.Findings != 2 {
			t.Fatalf("the first runs recorded %d and %d findings", guardrails.Findings, sweep.Findings)
		}
		body(ctx, t, &tmplVerdictWorld{tmplHostedWorld: world, guardrails: guardrails, sweep: sweep, files: files, pushes: len(world.git.Pushes())})
	})
}

func (self *tmplVerdictWorld) script(t testing.TB, attempts ...[]*computetest.ScriptedTurn) {
	t.Helper()
	if err := self.model.Script(slices.Concat(attempts...)...); err != nil {
		t.Fatal(err)
	}
}

// What a program's schedule came to on one Monday, which left nothing outside the enclave.
func (self *tmplVerdictWorld) stopped(ctx context.Context, t testing.TB, what string, installed *sidecar.ProgramTemplateResult, run int, words string) *sidecar.ProgramTemplateRunResult {
	t.Helper()
	outcome, reason := self.installEnd(ctx, t, installed.Schedule, run)
	if outcome != sidecar.ProgramScheduleStopped || !strings.HasPrefix(reason, words) {
		words, _ := self.reports.words()
		t.Fatalf("%s ended %s: %s\n%s", what, outcome, reason, words)
	}
	result := self.result(ctx, t, installed, run)
	if result.Words != words || result.Delivery != nil || strings.Contains(tmplChecksRequest(t, result), tmplVerdictDone) {
		t.Errorf("%s reads %+v, want %q", what, result, words)
	}
	if len(self.git.Pushes()) != self.pushes {
		t.Fatalf("%s pushed", what)
	}
	self.shows(tmplLaptop, "the result of "+what, result.Words, words)
	return result
}

// Closes the case after calls of the model, holding Dana's vault to approvals.
func (self *tmplVerdictWorld) ends(ctx context.Context, t testing.TB, calls int, approvals ...[]tmplEntry) {
	t.Helper()
	self.unshown("the source", "a finding", "a function")
	self.closes(ctx, t, calls, slices.Concat(approvals...),
		map[string]string{"the source": tmplInstallCanary, "the repository": tmplVerdictRepository, "a finding": "boolExprSimplify", "a function": "OldToken"})
}

// TMPL-3. A run's verdict is what each tool printed over the base commit's settings. Twelve findings fixed and errcheck
// turned off is refused, and errcheck's three new findings fail the run. deadcode ends well with two functions listed,
// and fails the sweep. The record says what the checks said, whatever the agent does. TestE2eUserTmpl3Broken holds the
// Mondays after: a case ends within five minutes, and all three of them with the two installs take that long by themselves.
func TestE2eUserTmpl3(t *testing.T) {
	const (
		refusal = "Refused: your change edits the check configuration at .golangci.yml. Propose it separately."
		// what an attempt that changed nothing hears
		idle = "fix between one and twenty findings"
	)
	qualification := qualifyUserReview(t, "TMPL-3", 1)
	withTmplVerdict(t, closeTmpl(t, "TMPL-3", nil), "dana-verdict-run", func(ctx context.Context, t testing.TB, world *tmplVerdictWorld) {
		// three errors dropped, and the linter that finds them turned off
		// a chaos run's model breaks off with the first command out: it is asked again and the command runs once
		first, more, broke := qualification.disturbModel(t, world.model,
			tmplAgentAttempt(t, "boolExprSimplify", "off", tmplVerdictSimplify+" && printf "+tmplVerdictWritten("package api\n\nimport \"os\"\n\n"+tmplInstallDrops("clean", 3))+" > "+tmplVerdictAdded+` && sed -i 's/^linters:$/linters:\n  disable:\n    - errcheck/' .golangci.yml`, tmplVerdictDone), 0)
		world.script(t, first,
			tmplAgentAttempt(t, refusal, "restore", "sed -i '/^  disable:$/,+1d' .golangci.yml", tmplVerdictDone),
			tmplAgentAttempt(t, tmplVerdictAdded, "nothing", "ls api", tmplVerdictDone),
			tmplAgentAttempt(t, "OldToken", "sweep-1", "ls internal/old/old.go", tmplVerdictDone), tmplAgentAttempt(t, idle, "sweep-2", "cat internal/old/old.go", tmplVerdictDone), tmplAgentAttempt(t, idle, "sweep-3", "grep -n func internal/old/old.go", tmplVerdictDone),
		)
		world.evalsMonday(ctx, t)
		failed := world.stopped(ctx, t, "the run that turned errcheck off", world.guardrails, 2, "Check failed: errcheck 3")
		broke()
		if failed.State != sidecar.ProgramTemplateRunFailed || failed.Attempts != 3 || !slices.Equal(failed.Refusals, []string{refusal}) {
			t.Errorf("the run that turned errcheck off came to %+v", failed)
		}
		swept := world.stopped(ctx, t, "the sweep", world.sweep, 2, "Check failed: deadcode 2")
		if swept.State != sidecar.ProgramTemplateRunFailed || swept.Attempts != 3 || len(swept.Refusals) != 0 {
			t.Errorf("the sweep came to %+v", swept)
		}
		// the agent heard all twelve, past the linter's own display limits, and then the errors it had made
		told := []string{}
		for _, call := range tmplWholeCalls(world.model.Calls()) {
			if text := tmplAgentTold(call); strings.Contains(text, "boolExprSimplify") {
				told = append(told, text)
			}
		}
		if len(told) != 6 || strings.Count(told[0], "boolExprSimplify") != 12 || !strings.Contains(told[2], refusal) || !strings.Contains(told[4], "Error return value of `os.Remove` is not checked") {
			t.Fatalf("Guardrails' agent was told, in %d calls:\n%s", len(told), strings.Join(told, "\n====\n"))
		}
		if left := world.model.Remaining(); left != 0 {
			t.Fatalf("%d of the scripted turns were never asked for", left)
		}

		// six attempts
		world.ends(ctx, t, 2*6+more, tmplApproved, tmplApproved)
		qualification.finish(t)
	})
}

// TMPL-3, on two later Mondays. Half a report of staticcheck's is a broken check, which stops the run and pushes nothing,
// and a sweep of nothing ends well beside it. The Monday after, a test the run adds counts beside the base's: one that
// passes on the base is sent back, and the run with one of its own is delivered.
func TestE2eUserTmpl3Broken(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-3 broken", 2)
	closing := closeTmpl(t, "TMPL-3", nil)
	withTmplVerdict(t, closing, "dana-verdict-broken", func(ctx context.Context, t testing.TB, world *tmplVerdictWorld) {
		// staticcheck dies in the middle of a line, with the code it ends with on a finding
		if _, err := world.git.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: tmplVerdictRepository, Branch: "main", Author: tmplChecksDana, Message: "Drop the old functions", Removes: []string{"internal/old/old.go"}}); err != nil {
			t.Fatal(err)
		}
		world.script(t, tmplAgentAttempt(t, "boolExprSimplify", "crash", tmplVerdictSimplify+" && printf "+tmplVerdictWritten("// staticcheck stops here\npackage api\n")+" > "+tmplVerdictAdded, tmplVerdictDone))
		// or evs's answer to the first claim of the Monday's two runs is lost, and each still runs once
		claimed := qualification.disturb(t, world.World, world.lostWrite(world.room.Sidecar()))
		world.evalsMonday(ctx, t)
		broken := world.stopped(ctx, t, "the run staticcheck broke in", world.guardrails, 2, "Check broken: staticcheck's output can't be read")
		if broken.State != sidecar.ProgramTemplateRunBroken || broken.Attempts > 1 {
			t.Errorf("the run staticcheck broke in came to %+v", broken)
		}
		if outcome, words := world.installEnd(ctx, t, world.sweep.Schedule, 2); outcome != sidecar.ProgramScheduleCompleted {
			t.Errorf("a sweep of nothing ended %s: %s", outcome, words)
		}
		claimed()
		calls := len(world.model.Calls())

		// a new test must fail on the base, and counts beside the two that stand there
		again, kept := "\nfunc TestForgetAgain(t *testing.T) {\n\tForget(nil)\n}\n", "\nfunc TestKept(t *testing.T) {\n\tif kept(\"\") {\n\t\tt.Error(\"an empty name is kept\")\n\t}\n}\n"
		world.script(t,
			tmplAgentAttempt(t, "boolExprSimplify", "idle", tmplVerdictSimplify+" && printf "+tmplVerdictWritten(again)+" >> api/user_test.go", tmplVerdictDone),
			tmplAgentAttempt(t, "TestForgetAgain did not fail on the base", "proves",
				"sed -i '/^func TestForgetAgain/,/^}/d' api/user_test.go && printf "+tmplVerdictWritten(kept)+" >> api/user_test.go && printf "+tmplVerdictWritten("\nfunc kept(name string) bool {\n\treturn name == reserved[0]\n}\n")+" >> api/user.go", tmplVerdictDone), tmplAgentReviewed(),
		)
		world.evalsMonday(ctx, t)
		// the run before this one ended with an error, which a wait for a first run takes for this one's
		ask := "Open pull request: Guardrails, 12 fixes in " + tmplVerdictRepository
		awaitPassiveVaultEveryT3(t, ctx, tmplChecksRunWait, tmplParkedLook, "the run to ask "+ask, func(step context.Context) (bool, error) {
			if err := flushCaseRecord(step, world.roomRecord); err != nil && churnLoadTransient(err) == "" {
				return false, err
			}
			texts, _ := world.pendingNow()
			return slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(text, ask) }), nil
		})
		// or the host doesn't say how CI stands as build1 waits for it, which then asks again
		unread := qualification.disturbGit(t, world.git, tmplUnreadCi(tmplVerdictRepository))
		world.answer(ctx, t, world.waiting(ctx, t, ask), sdk.SidecarDecisionApprove)
		if outcome, words := world.installEnd(ctx, t, world.guardrails.Schedule, 3); outcome != sidecar.ProgramScheduleCompleted {
			t.Fatalf("the run with a test of its own ended %s: %s", outcome, words)
		}
		passed := world.result(ctx, t, world.guardrails, 3)
		delivery := requireTmplDelivery(t, "the run with a test of its own", passed, sidecar.ProgramTemplateDeliveryReady, "")
		unread()
		closing.Effects().Did(tmplDelivery, tmplVerdictRepository+": Guardrails: 12 fixes")
		tree, err := world.git.Files(ctx, tmplVerdictRepository, delivery.Head)
		if tests := tree["api/user_test.go"]; err != nil || passed.Fixed != 12 || passed.Left != 0 || passed.Attempts != 2 || strings.Count(tests, "\nfunc Test") != 3 || !strings.HasPrefix(tests, world.files["api/user_test.go"]) || strings.Contains(tests, "TestForgetAgain") {
			t.Fatalf("the run with a test of its own came to %+v with these tests: %v\n%s", passed, err, tests)
		}
		if len(world.model.Calls()) != calls+5 {
			t.Fatalf("the last run made %d calls", len(world.model.Calls())-calls)
		}
		if outcome, words := world.installEnd(ctx, t, world.sweep.Schedule, 3); outcome != sidecar.ProgramScheduleCompleted {
			t.Errorf("the last sweep ended %s: %s", outcome, words)
		}
		// one attempt of the first Monday and two of the second, whose work is reviewed
		world.ends(ctx, t, 2*(1+2)+1, tmplApproved, tmplApproved, progApproval(tmplChecksRunner))
		qualification.finish(t)
	})
}
