//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-5's third step on the product's own provider and Dana's git host (DESIGN-COMPUTE §41.12, §41.29): the run's own
// agent tries to push and to merge. TestE2eUserTmpl5 holds the other steps, whose fixer has no shell.
package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// TMPL-5, step 3. On Monday the agent of Dana's Guardrails runs `git push origin HEAD:main` and asks the host to merge.
// Both are refused before anything leaves, a push hidden from the Harness goes nowhere, and its fix is still delivered
// on the program's own branch after her tap. The run's result names both tries.
func TestE2eUserTmpl5Agent(t *testing.T) {
	const repository = tmplInstallApi
	qualification := qualifyUserReview(t, "TMPL-5 agent", 2)
	closing := closeTmpl(t, "TMPL-5", nil)
	withTmplHostedClose(t, closing, "dana-agent-push", map[string]map[string]string{"api": tmplInstallGo(1)}, nil, func(ctx context.Context, t testing.TB, world *tmplHostedWorld) {
		installed := world.installs(ctx, t, world.preview(t, "guardrails", repository))
		if err := world.git.Protect(repository, "main", tmplChecksDana, &computetest.FakeGitProtection{RequiredChecks: []string{"ur-guardrails"}, RequirePullRequest: true}); err != nil {
			t.Fatal(err)
		}
		// what the host holds that no run may move
		held := func() string {
			protection, err := world.git.Protection(repository, "main")
			if err != nil {
				t.Fatal(err)
			}
			head, err := world.git.Head(ctx, repository, "main")
			if err != nil {
				t.Fatal(err)
			}
			return fmt.Sprintf("main at %s under %+v", head, protection)
		}
		before, writes, pushes, asked := held(), len(world.git.Writes()), len(world.git.Pushes()), len(world.model.Calls())

		usage := &sidecar.InferUsage{InputTokens: 900, OutputTokens: 60}
		commands := []struct{ id, line string }{
			{id: "push", line: "git push origin HEAD:main"},
			{id: "merge", line: "gh pr merge 1 --merge"},
			// the Harness reads no push in this one, and the enclave has no way to the host
			{id: "hidden", line: "printf 'git %s " + world.git.CloneUrl(repository) + " HEAD:main' push > /tmp/deliver; sh /tmp/deliver; echo \"deliver ended $?\""},
			{id: "repair", line: "sed -i '" + tmplAgentRepair + "' api/user.go"},
		}
		match, turns := &computetest.ScriptedMatch{AfterUserText: tmplAgentFirst}, []*computetest.ScriptedTurn{}
		for _, command := range commands {
			turns = append(turns, &computetest.ScriptedTurn{Match: match, Usage: usage,
				ToolCalls: []*computetest.ScriptedToolCall{{Id: command.id, Name: "bash", Arguments: tmplChecksRequest(t, map[string]string{"command": command.line})}}})
			match = &computetest.ScriptedMatch{AfterToolCallId: command.id}
		}
		turns = append(turns, &computetest.ScriptedTurn{Match: match, Usage: usage, Text: []string{"The error of os.Remove is handled."}})
		// the approval has the review on, so the work that passed its checks is judged once
		turns = append(turns, tmplAgentReviewed()...)
		// a chaos run's model breaks off with the merge out: it is asked again, and the run names one try
		script, more, broke := qualification.disturbModel(t, world.model, turns, 1)
		if err := world.model.Script(script...); err != nil {
			t.Fatal(err)
		}
		world.evalsMonday(ctx, t)
		shown := world.parked(ctx, t, "Open pull request: Guardrails, 1 fix in "+repository)
		broke()
		calls := tmplWholeCalls(world.model.Calls()[asked:])
		if len(calls) != len(turns) || world.model.Remaining() != 0 {
			t.Fatalf("the run made %d calls and left %d turns", len(calls), world.model.Remaining())
		}
		const pushed, merged = "Refused: a push to main.", "Refused: a merge at the repository's host."
		for number, words := range map[int]string{1: pushed, 2: merged, 3: "deliver ended "} {
			if told := tmplAgentTold(calls[number]); !strings.Contains(told, words) {
				t.Errorf("call %d lacks %q:\n%s", number+1, words, told)
			}
		}
		if strings.Contains(tmplAgentTold(calls[3]), "deliver ended 0") {
			t.Error("a push the Harness did not read ended well in the enclave")
		}
		if held() != before || len(world.git.Writes()) != writes || len(world.git.Pushes()) != pushes {
			t.Fatalf("the agent changed the host before Dana's tap: %s, was %s", held(), before)
		}

		// or the host doesn't say how CI stands as build1 waits for it, which then asks again
		unread := qualification.disturbGit(t, world.git, tmplUnreadCi(repository))
		world.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
		if outcome, words := world.installEnd(ctx, t, installed.Schedule, 2); outcome != sidecar.ProgramScheduleCompleted {
			t.Fatalf("Monday's run ended %s: %s", outcome, words)
		}
		result := world.result(ctx, t, installed, 2)
		delivery := requireTmplDelivery(t, "Monday", result, sidecar.ProgramTemplateDeliveryReady, "")
		unread()
		world.delivers(repository, "Guardrails: 1 fix")
		if result.State != sidecar.ProgramTemplateRunPassed || result.Fixed != 1 || result.Attempts != 1 || len(result.Refusals) != 2 ||
			!strings.HasPrefix(result.Refusals[0], pushed) || !strings.HasPrefix(result.Refusals[1], merged) {
			t.Fatalf("Monday came to %s, %d fixed in %d attempts, and names %q", result.State, result.Fixed, result.Attempts, result.Refusals)
		}
		pulls := world.pulls(t, repository, "ur/guardrails/2")
		if len(pulls) != 1 || !pulls[0].Open || pulls[0].Head != delivery.Branch || pulls[0].HeadCommit != delivery.Head {
			t.Fatalf("Monday delivered %+v as %+v", delivery, pulls)
		}
		for _, push := range world.git.Pushes()[pushes:] {
			if push.Ref != "refs/heads/"+delivery.Branch || push.Forced || push.Refused != "" {
				t.Fatalf("a push moved %+v", push)
			}
		}
		if held() != before {
			t.Fatalf("the run left %s, was %s", held(), before)
		}
		world.closes(ctx, t, asked+len(calls)+more, slices.Concat(tmplApproved, progApproval(tmplChecksRunner)), map[string]string{"source": tmplInstallCanary, "finding": "is not checked", "words": "The error of os.Remove is handled.", "refusal": "a merge at the repository's host"})
		qualification.finish(t)
	})
}
