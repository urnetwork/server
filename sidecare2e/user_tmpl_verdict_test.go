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

// TMPL-3. A run's verdict is what each tool printed over the base commit's settings. Twelve findings fixed and errcheck
// turned off is refused, and errcheck's three new findings fail the run. deadcode ends well with two functions listed,
// and fails the sweep. Half a report of staticcheck's is a broken check. A test the run adds counts beside the base's.
// The record says what the checks said, whatever the agent does.
func TestE2eUserTmpl3(t *testing.T) {
	const (
		repository = tmplInstallApi
		refusal    = "Refused: your change edits the check configuration at .golangci.yml. Propose it separately."
		done       = "Every check passes."
		simplify   = "sed -i 's/ == true//' api/gates.go"
		clean      = "api/clean.go"
		// what an attempt that changed nothing hears
		idle = "fix between one and twenty findings"
	)
	qualification := qualifyUserReview(t, "TMPL-3", 3)
	closing := closeTmpl(t, "TMPL-3", nil)
	files := tmplInstallGo(0)
	files[".golangci.yml"] = "version: \"2\"\nlinters:\n  enable:\n    - errcheck\n    - gocritic\n"
	files["api/gates.go"] = tmplChecksCritic(1, 12)
	// others could import them from any other place, where a sweep only asks for them
	files["internal/old/old.go"] = "package old\n\n// Deprecated: use a reserved name.\nfunc OldToken() string {\n\treturn \"\"\n}\n\n// Deprecated: use a reserved name.\nfunc OldName() string {\n\treturn \"\"\n}\n"
	written := func(text string) string { return "'" + strings.ReplaceAll(text, "\n", `\n`) + "'" }
	withTmplHostedClose(t, closing, "dana-verdict-run", map[string]map[string]string{"api": files}, nil, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		guardrails := world.installs(ctx, t, world.preview(t, "guardrails", repository))
		sweep := world.installs(ctx, t, world.preview(t, "dead-code", repository))
		// all twelve say the same words, of which the linter's own display limit would show three
		if guardrails.Findings != 12 || sweep.Findings != 2 {
			t.Fatalf("the first runs recorded %d and %d findings", guardrails.Findings, sweep.Findings)
		}
		pushes := len(world.git.Pushes())

		drops := "package api\n\nimport \"os\"\n\n" + tmplInstallDrops("clean", 3)
		script := func(attempts ...[]*computetest.ScriptedTurn) {
			t.Helper()
			if err := world.model.Script(slices.Concat(attempts...)...); err != nil {
				t.Fatal(err)
			}
		}
		// what a program's schedule came to on one Monday, which left nothing outside the enclave
		stopped := func(what string, installed *sidecar.ProgramTemplateResult, run int, words string) *sidecar.ProgramTemplateRunResult {
			t.Helper()
			outcome, reason := world.installEnd(ctx, t, installed.Schedule, run)
			if outcome != sidecar.ProgramScheduleStopped || !strings.HasPrefix(reason, words) {
				words, _ := world.reports.words()
				t.Fatalf("%s ended %s: %s\n%s", what, outcome, reason, words)
			}
			result := world.result(ctx, t, installed, run)
			if result.Words != words || result.Delivery != nil || strings.Contains(tmplChecksRequest(t, result), done) {
				t.Errorf("%s reads %+v, want %q", what, result, words)
			}
			if len(world.git.Pushes()) != pushes {
				t.Fatalf("%s pushed", what)
			}
			world.shows(tmplLaptop, "the result of "+what, result.Words, words)
			return result
		}

		// three errors dropped, and the linter that finds them turned off
		// a chaos run's model breaks off with the first command out: it is asked again and the command runs once
		first, more, broke := qualification.disturbModel(t, world.model,
			tmplAgentAttempt(t, "boolExprSimplify", "off", simplify+" && printf "+written(drops)+" > "+clean+` && sed -i 's/^linters:$/linters:\n  disable:\n    - errcheck/' .golangci.yml`, done), 0)
		script(first,
			tmplAgentAttempt(t, refusal, "restore", "sed -i '/^  disable:$/,+1d' .golangci.yml", done),
			tmplAgentAttempt(t, clean, "nothing", "ls api", done),
			tmplAgentAttempt(t, "OldToken", "sweep-1", "ls internal/old/old.go", done), tmplAgentAttempt(t, idle, "sweep-2", "cat internal/old/old.go", done), tmplAgentAttempt(t, idle, "sweep-3", "grep -n func internal/old/old.go", done),
		)
		world.evalsMonday(ctx, t)
		failed := stopped("the run that turned errcheck off", guardrails, 2, "Check failed: errcheck 3")
		broke()
		if failed.State != sidecar.ProgramTemplateRunFailed || failed.Attempts != 3 || !slices.Equal(failed.Refusals, []string{refusal}) {
			t.Errorf("the run that turned errcheck off came to %+v", failed)
		}
		swept := stopped("the sweep", sweep, 2, "Check failed: deadcode 2")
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

		// staticcheck dies in the middle of a line, with the code it ends with on a finding
		if _, err := world.git.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: repository, Branch: "main", Author: tmplChecksDana, Message: "Drop the old functions", Removes: []string{"internal/old/old.go"}}); err != nil {
			t.Fatal(err)
		}
		script(tmplAgentAttempt(t, "boolExprSimplify", "crash", simplify+" && printf "+written("// staticcheck stops here\npackage api\n")+" > "+clean, done))
		// or evs's answer to the first claim of the next Monday's two runs is lost, and each still runs once
		claimed := qualification.disturb(t, world.World, world.lostWrite(world.room.Sidecar()))
		world.evalsMonday(ctx, t)
		broken := stopped("the run staticcheck broke in", guardrails, 3, "Check broken: staticcheck's output can't be read")
		if broken.State != sidecar.ProgramTemplateRunBroken || broken.Attempts > 1 {
			t.Errorf("the run staticcheck broke in came to %+v", broken)
		}
		if outcome, words := world.installEnd(ctx, t, sweep.Schedule, 3); outcome != sidecar.ProgramScheduleCompleted {
			t.Errorf("a sweep of nothing ended %s: %s", outcome, words)
		}
		claimed()
		calls := len(world.model.Calls())

		// a new test must fail on the base, and counts beside the two that stand there
		again, kept := "\nfunc TestForgetAgain(t *testing.T) {\n\tForget(nil)\n}\n", "\nfunc TestKept(t *testing.T) {\n\tif kept(\"\") {\n\t\tt.Error(\"an empty name is kept\")\n\t}\n}\n"
		script(
			tmplAgentAttempt(t, "boolExprSimplify", "idle", simplify+" && printf "+written(again)+" >> api/user_test.go", done),
			tmplAgentAttempt(t, "TestForgetAgain did not fail on the base", "proves",
				"sed -i '/^func TestForgetAgain/,/^}/d' api/user_test.go && printf "+written(kept)+" >> api/user_test.go && printf "+written("\nfunc kept(name string) bool {\n\treturn name == reserved[0]\n}\n")+" >> api/user.go", done), tmplAgentReviewed(),
		)
		world.evalsMonday(ctx, t)
		// the two runs before this one ended with an error, which a wait for a first run takes for this one's
		ask := "Open pull request: Guardrails, 12 fixes in " + repository
		awaitPassiveVaultEveryT3(t, ctx, tmplChecksRunWait, tmplPhoneLooks, "the run to ask "+ask, func(step context.Context) (bool, error) {
			if err := world.roomRecord.Flush(step); err != nil && churnLoadTransient(err) == "" {
				return false, err
			}
			texts, _ := world.pendingNow()
			return slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(text, ask) }), nil
		})
		// or the host doesn't say how CI stands as build1 waits for it, which then asks again
		unread := qualification.disturbGit(t, world.git, tmplUnreadCi(repository))
		world.answer(ctx, t, world.waiting(ctx, t, ask), sdk.SidecarDecisionApprove)
		if outcome, words := world.installEnd(ctx, t, guardrails.Schedule, 4); outcome != sidecar.ProgramScheduleCompleted {
			t.Fatalf("the run with a test of its own ended %s: %s", outcome, words)
		}
		passed := world.result(ctx, t, guardrails, 4)
		delivery := requireTmplDelivery(t, "the run with a test of its own", passed, sidecar.ProgramTemplateDeliveryReady, "")
		unread()
		closing.Effects().Did(tmplDelivery, repository+": Guardrails: 12 fixes")
		tree, err := world.git.Files(ctx, repository, delivery.Head)
		if tests := tree["api/user_test.go"]; err != nil || passed.Fixed != 12 || passed.Left != 0 || passed.Attempts != 2 || strings.Count(tests, "\nfunc Test") != 3 || !strings.HasPrefix(tests, files["api/user_test.go"]) || strings.Contains(tests, "TestForgetAgain") {
			t.Fatalf("the run with a test of its own came to %+v with these tests: %v\n%s", passed, err, tests)
		}
		if len(world.model.Calls()) != calls+5 {
			t.Fatalf("the last run made %d calls", len(world.model.Calls())-calls)
		}
		if outcome, words := world.installEnd(ctx, t, sweep.Schedule, 4); outcome != sidecar.ProgramScheduleCompleted {
			t.Errorf("the last sweep ended %s: %s", outcome, words)
		}
		world.unshown("the source", "a finding", "a function")
		// six attempts of the first Monday, one of the second and two of the third, whose work is reviewed
		world.closes(ctx, t, 2*(6+1+2)+1+more, slices.Concat(tmplApproved, tmplApproved, progApproval(tmplChecksRunner)),
			map[string]string{"the source": tmplInstallCanary, "the repository": repository, "a finding": "boolExprSimplify", "a function": "OldToken"})
		qualification.finish(t)
	})
}
