//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-4 to TMPL-6: how a program's fix leaves Dana's agents' enclave, over her own connection to the git host
// (user_tmpl_delivery_world_test.go).
package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What Dana's phone asks of each delivery.
const (
	tmplDeliveryOpens   = "Open pull request: Guardrails, 20 fixes in acme/api"
	tmplDeliveryUpdates = "Update pull request: Guardrails, 20 fixes in acme/api"
)

// acme/api with 60 dropped errors, twenty of them in internal/store.
func tmplDeliveryStore() map[string]string {
	files := tmplInstallGo(0)
	for i := range 6 {
		name, folder := fmt.Sprintf("internal/store/part%d.go", i), "store"
		if 2 <= i {
			name, folder = fmt.Sprintf("jobs/part%d.go", i), "jobs"
		}
		files[name] = "package " + folder + "\n\nimport \"os\"\n\n" + tmplInstallDrops(fmt.Sprintf("drop%d", i), 10)
	}
	return files
}

// Requires a delivery's state and its reason, and that CI passed where one is ready.
func requireTmplDelivery(t testing.TB, what string, run *sidecar.ProgramTemplateRunResult, state, reason string) *sidecar.ProgramTemplateRunDelivery {
	t.Helper()
	delivery := run.Delivery
	if delivery == nil || delivery.State != state || delivery.Reason != reason || state == sidecar.ProgramTemplateDeliveryReady && delivery.Ci != sidecar.ProgramTemplateCiPassing {
		t.Fatalf("%s: %q with the delivery %+v, want %s %q", what, run.Words, delivery, state, reason)
	}
	return delivery
}

// TMPL-5. Monday's twenty fixes wait for Dana's tap, open as a draft on the program's own branch and are marked ready
// once CI passes. A week later the same pull request is brought up to date and no second one opens. A tap she never
// gives leaves the branch in her own repository with an open thread, and the run after takes it up. main, its rules and
// its merges stay hers.
func TestE2eUserTmpl5(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-5", 3)
	closing := closeTmpl(t, "TMPL-5", nil)
	const repository = tmplInstallApi
	withTmplDeliveryClose(t, closing, "dana-delivery", map[string]map[string]string{"api": tmplDeliveryStore()}, func(ctx context.Context, t testing.TB, world *tmplDeliveryWorld) {
		installed, _ := world.install(ctx, t, "guardrails", repository)
		if installed.Findings != 60 {
			t.Fatalf("the first run recorded %d findings, want 60", installed.Findings)
		}
		if err := world.git.Protect(repository, "main", tmplChecksDana, &computetest.FakeGitProtection{RequiredChecks: []string{"ur-guardrails"}, RequirePullRequest: true}); err != nil {
			t.Fatal(err)
		}
		protection := func() string {
			held, err := world.git.Protection(repository, "main")
			if err != nil {
				t.Fatal(err)
			}
			return fmt.Sprintf("%+v", held)
		}
		rules, head := protection(), func() string {
			commit, err := world.git.Head(ctx, repository, "main")
			if err != nil {
				t.Fatal(err)
			}
			return commit
		}
		world.agent(repository, "guardrails", func(_ int, _ sidecar.ProgramTemplateFixRequest, tree map[string]string) string {
			tmplInstallRepair(tree, 20)
			return "Checked every error these functions drop."
		})

		// one tap opens the first
		writes, main := len(world.git.Writes()), head()
		branch := "ur/guardrails/" + world.monday(ctx, t, 1)
		shown := world.waiting(ctx, t, tmplDeliveryOpens)
		world.requireUnsent(ctx, t, repository, branch)
		if len(world.git.Writes()) != writes {
			t.Fatal("the program changed the host before Dana's tap")
		}
		// a chaos run loses the host's answer to the draft: the run says that it wasn't confirmed and leaves the draft to the
		// next one, which finds it by its commit and opens no second
		lost := qualification.falls()
		drafted, state, reason := func() {}, sidecar.ProgramTemplateDeliveryReady, ""
		if lost {
			drafted, state, reason = qualification.putGit(t, world.git, tmplLostGit("pulls.create", repository)), sidecar.ProgramTemplateDeliveryKept, sidecar.ProgramTemplateDeliveryUncertain
		}
		world.answer(ctx, t, shown, sdk.SidecarDecisionApprove)
		run := world.result(ctx, t, installed, 1)
		first := requireTmplDelivery(t, "the first Monday", run, state, reason)
		drafted()
		pulls := world.pulls(t, repository, "ur/guardrails/")
		if len(pulls) != 1 || pulls[0].Head != branch || pulls[0].Title != "Guardrails: 20 fixes" || !pulls[0].Open || pulls[0].Draft != lost || pulls[0].HeadCommit != first.Head || (first.Pull != fmt.Sprint(pulls[0].Number)) != lost {
			t.Fatalf("the first Monday delivered %+v as %+v", first, pulls)
		}
		opened := pulls[0]
		world.delivers(repository, opened.Title)
		if created := world.git.Calls("pulls.create"); len(created) != 1 || !strings.Contains(created[0].Body, `"draft":true`) {
			t.Fatalf("the pull request did not open as a draft: %+v", created)
		}
		if count := strings.Count(opened.Body, "\n- `errcheck` at `internal/store/part"); count != 20 {
			t.Fatalf("the description lists %d of the 20 findings:\n%s", count, opened.Body)
		}
		requireTmplInstallSays(t, "the description", opened.Body, "Error return value of 'os.Remove' is not checked", "- `internal/store/part0.go`", "golangci-lint: ", "`Checked every error these functions drop.`")
		if lost {
			requireTmplInstallSays(t, "the unconfirmed run", run.Words, "the host didn't confirm")
			if row := world.thread(ctx, t, "work", "Guardrails: 20 fixes"); row.Branch != branch || row.Next != "The next run takes the kept branch up" {
				t.Fatalf("Dana's threads show the unconfirmed draft as %+v", row)
			}
		} else if row := world.thread(ctx, t, "", "Guardrails: 20 fixes"); row.State != "finishing" || row.Next != "Review the pull request" {
			t.Fatalf("Dana's threads show the pull request as %+v", row)
		}

		// a week later it is still open: brought up to date, and the other findings wait
		world.commit(ctx, t, repository, "Say more", map[string]string{"README.md": "# api\n\nIt keeps uploads.\n"})
		world.monday(ctx, t, 2)
		if again := world.waiting(ctx, t, tmplDeliveryUpdates); again.ApprovalId.String() == shown.ApprovalId.String() {
			t.Fatal("the second Monday asks under the first one's request")
		} else {
			world.answer(ctx, t, again, sdk.SidecarDecisionApprove)
		}
		second := requireTmplDelivery(t, "the second Monday", world.result(ctx, t, installed, 2), sidecar.ProgramTemplateDeliveryReady, "")
		if pulls = world.pulls(t, repository, "ur/guardrails/"); len(pulls) != 1 || pulls[0].Number != opened.Number || pulls[0].HeadCommit == first.Head || pulls[0].HeadCommit != second.Head || len(second.Findings) != 20 {
			t.Fatalf("the second Monday delivered %+v as %+v", second, pulls)
		}
		files, err := world.git.Files(ctx, repository, branch)
		if err != nil {
			t.Fatal(err)
		}
		if files["README.md"] != "# api\n\nIt keeps uploads.\n" || strings.Contains(files["internal/store/part1.go"], "\n\tos.Remove(") || strings.Count(files["jobs/part2.go"], "\n\tos.Remove(") != 10 {
			t.Fatalf("the branch is not main with the twenty fixes: %q", files)
		}

		// Dana merges it, and leaves the next tap
		world.ci(ctx, t, repository, branch)
		world.merge(ctx, t, repository, opened.Number, tmplChecksDana)
		branch = "ur/guardrails/" + world.monday(ctx, t, 3)
		world.waiting(ctx, t, tmplDeliveryOpens)
		// or evs's answer to what build1 writes once the tap's time is over: the run ends once, and its branch is kept
		ended := qualification.disturb(t, world.World, world.lostWrite(world.room.Sidecar()))
		world.leave(ctx, t)
		left := world.result(ctx, t, installed, 3)
		ended()
		if outcome, _ := world.installEnd(ctx, t, installed.Schedule, 3); outcome != sidecar.ProgramSchedulePausedTimeout {
			t.Fatalf("a tap Dana never gave ended the run as %s", outcome)
		}
		third := requireTmplDelivery(t, "the unanswered Monday", left, sidecar.ProgramTemplateDeliveryKept, sidecar.ProgramTemplateDeliveryUnanswered)
		world.requireUnsent(ctx, t, repository, branch)
		if kept := world.link.branches(ctx, t, repository); third.Branch != branch || kept[branch] != third.Head {
			t.Fatalf("the unanswered branch %s stands in Dana's repository as %v", branch, kept)
		}
		if row := world.thread(ctx, t, "work", "Guardrails: 20 fixes"); row.Branch != branch || row.Next != "The next run asks for your tap again" {
			t.Fatalf("the kept branch shows as %+v", row)
		}

		// the run after takes the same branch up
		world.monday(ctx, t, 4)
		world.requireUnsent(ctx, t, repository, branch)
		// or evs's answer to her tap, which her phone sends again and which opens one pull request
		tapped := qualification.disturb(t, world.World, world.lostWrite(world.phone.core))
		world.answer(ctx, t, world.waiting(ctx, t, tmplDeliveryOpens), sdk.SidecarDecisionApprove)
		tapped()
		fourth := requireTmplDelivery(t, "the fourth Monday", world.result(ctx, t, installed, 4), sidecar.ProgramTemplateDeliveryReady, "")
		pulls = world.pulls(t, repository, "ur/guardrails/")
		if fourth.Branch != branch || len(pulls) != 2 || pulls[1].Head != branch || pulls[1].HeadCommit != fourth.Head || !pulls[1].Open || len(fourth.Findings) != 20 {
			t.Fatalf("the fourth Monday delivered %+v as %+v", fourth, pulls)
		}
		world.delivers(repository, "Guardrails: 20 fixes")

		// nothing but the program's own branches, their pull requests and their marks was ever written
		merged := head()
		if merged == main || protection() != rules {
			t.Fatalf("main's rules went from %s to %s", rules, protection())
		}
		for _, push := range world.git.Pushes() {
			if push.Ref == "refs/heads/main" || push.Forced || push.Refused != "" {
				t.Fatalf("a push moved %+v", push)
			}
		}
		for _, call := range world.git.Writes()[writes:] {
			if !slices.Contains([]string{"git.push", "pulls.create", "pulls.change", "graphql"}, call.Operation) || strings.Contains(call.Body, `"state"`) {
				t.Fatalf("the program sent %s %s: %s", call.Method, call.Path, call.Body)
			}
		}
		world.closes(ctx, t, 0, slices.Concat(tmplApproved, progApproval(tmplChecksRunner), progApproval(tmplChecksRunner), []tmplEntry{{kind: sidecar.RecordKindApproval, by: tmplChecksRunner}}, progApproval(tmplChecksRunner)), map[string]string{"source": tmplInstallCanary, "repository": repository, "finding": "is not checked", "file": "internal/store/part0.go", "title": "Guardrails: 20 fixes"})
		qualification.finish(t)
	})
}

// TMPL-4's last step and its record. An agent leaves a finding it judges wrong and says why; Dana answers yes, and the
// next run adds exactly that suppression with that reason. Two refused attempts are in the run's record by name, and
// nothing of them reaches the host. TestE2eUserTmpl4Refusals holds the other ways past a check in four languages.
func TestE2eUserTmpl4(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-4", 2)
	closing := closeTmpl(t, "TMPL-4", nil)
	const (
		repository = tmplInstallApi
		question   = "Suppress errcheck at api/user.go:42?"
		reason     = "A file that is gone already is no error here."
		line       = "\tos.Remove(names[0])"
	)
	withTmplDeliveryClose(t, closing, "dana-suppress", map[string]map[string]string{"api": tmplInstallGo(3)}, func(ctx context.Context, t testing.TB, world *tmplDeliveryWorld) {
		installed, _ := world.install(ctx, t, "guardrails", repository)
		world.agent(repository, "guardrails", func(_ int, _ sidecar.ProgramTemplateFixRequest, tree map[string]string) string {
			const name, more = "api/user.go", "api/more.go"
			if _, ok := tree[more]; ok {
				tree[more] = strings.Replace(tree[more], line, line+" //nolint:errcheck", 1)
				return ""
			}
			if strings.Count(tree[name], "\n\tos.Remove(") == 3 {
				repaired := map[string]string{name: strings.Replace(tree[name], line+"\n", "\t// kept\n", 1)}
				tmplInstallRepair(repaired, 2)
				tree[name] = strings.Replace(repaired[name], "\t// kept\n", line+"\n", 1)
			}
			return "errcheck at api/user.go:42: " + reason
		})

		world.monday(ctx, t, 1)
		world.answer(ctx, t, world.waiting(ctx, t, "Open pull request: Guardrails, 2 fixes in acme/api"), sdk.SidecarDecisionApprove)
		world.delivers(repository, "Guardrails: 2 fixes")
		run := world.result(ctx, t, installed, 1)
		first := requireTmplDelivery(t, "the first Monday", run, sidecar.ProgramTemplateDeliveryReady, "")
		if len(run.Notes) != 1 || run.Notes[0].Kind != sidecar.ProgramTemplateNoteQuestion || run.Notes[0].Text != question || run.Notes[0].Reason != reason || run.Fixed != 2 || run.Left != 1 {
			t.Fatalf("the first Monday's result: %+v", run)
		}
		row := world.thread(ctx, t, "question", question)
		if row.Why != "The agent says: "+reason {
			t.Fatalf("Dana is asked because %q", row.Why)
		}
		world.merge(ctx, t, repository, tmplDeliveryNumber(t, first), tmplChecksDana)
		if before := world.files(ctx, t, repository)["api/user.go"]; !strings.Contains(before, line+"\n") {
			t.Fatalf("a finding nobody answered for was changed:\n%s", before)
		}

		// her yes allows that one line, and nothing else changes. A chaos run loses evs's answer to it, and it stands once
		decided := qualification.disturb(t, world.World, world.lostWrite(world.laptop.core))
		world.decideFinding(ctx, t, row, "Yes")
		decided()
		world.monday(ctx, t, 2)
		world.answer(ctx, t, world.waiting(ctx, t, "Open pull request: Guardrails, 1 fix in acme/api"), sdk.SidecarDecisionApprove)
		world.delivers(repository, "Guardrails: 1 fix")
		second := requireTmplDelivery(t, "the Monday after her yes", world.result(ctx, t, installed, 2), sidecar.ProgramTemplateDeliveryReady, "")
		before := world.files(ctx, t, repository)
		after, err := world.git.Files(ctx, repository, second.Branch)
		if err != nil {
			t.Fatal(err)
		}
		// the comment holds the reason as plain words, without its full stop
		before["api/user.go"] = strings.Replace(before["api/user.go"], line+"\n", line+" //nolint:errcheck // "+strings.TrimSuffix(reason, ".")+"\n", 1)
		for name, text := range after {
			if before[name] != text && name != tmplInstallBaseline {
				t.Fatalf("after her yes %s is\n%s\nwant\n%s", name, text, before[name])
			}
		}
		pull, err := world.git.Pull(repository, tmplDeliveryNumber(t, second))
		if err != nil {
			t.Fatal(err)
		}
		requireTmplInstallSays(t, "the suppression's pull request", pull.Body, "suppressed, as you answered in thread")
		world.merge(ctx, t, repository, pull.Number, tmplChecksDana)
		for _, held := range world.threads(t) {
			if held.Title == question && held.Closed == "" {
				t.Fatalf("the answered question still waits: %+v", held)
			}
		}

		// two refusals end a run, are in its record, and nothing leaves
		world.commit(ctx, t, repository, "Forget more", map[string]string{"api/more.go": "package api\n\nimport \"os\"\n\n" + tmplInstallDrops("More", 1)})
		pushes, writes := len(world.git.Pushes()), len(world.git.Writes())
		// or evs's answer to build1's claim of the run, which then runs once
		claimed := qualification.disturb(t, world.World, world.lostWrite(world.room.Sidecar()))
		world.monday(ctx, t, 3)
		third := world.result(ctx, t, installed, 3)
		claimed()
		const refusal = "Refused: your change adds `//nolint:errcheck` at api/more.go:6. Fix the finding, or leave it and say why."
		if third.State != sidecar.ProgramTemplateRunRefused || !slices.Equal(third.Refusals, []string{refusal, refusal}) || third.Delivery != nil {
			t.Fatalf("the refused Monday's result: %+v", third)
		}
		if len(world.git.Pushes()) != pushes || len(world.git.Writes()) != writes {
			t.Fatal("a refused change reached the host")
		}
		world.closes(ctx, t, 0, slices.Concat(tmplApproved, progApproval(tmplChecksRunner), progApproval(tmplChecksRunner)), map[string]string{"source": tmplInstallCanary, "question": question, "reason": reason, "refusal": "your change adds"})
		qualification.finish(t)
	})
}

// The number of a delivery's pull request.
func tmplDeliveryNumber(t testing.TB, delivery *sidecar.ProgramTemplateRunDelivery) int {
	t.Helper()
	number := 0
	if _, err := fmt.Sscan(delivery.Pull, &number); err != nil {
		t.Fatalf("the delivery has no pull request: %+v", delivery)
	}
	return number
}

// TMPL-6's third step. The program's pull request stays a draft while its CI hasn't passed, whatever main brings: a run
// that ends before CI does says so, an update from main that turns it red shows as "CI failing: 1", and the next run,
// after main is mended, marks it ready. TestE2eUserTmpl6Notes holds the first two steps.
func TestE2eUserTmpl6(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-6", 2)
	closing := closeTmpl(t, "TMPL-6", nil)
	const (
		repository = tmplInstallApi
		broken     = "internal/store/broken.txt"
	)
	finish := make(chan struct{})
	withTmplDeliveryClose(t, closing, "dana-red", map[string]map[string]string{"api": tmplDeliveryStore()}, func(ctx context.Context, t testing.TB, world *tmplDeliveryWorld) {
		installed, _ := world.install(ctx, t, "guardrails", repository)
		world.agent(repository, "guardrails", func(_ int, _ sidecar.ProgramTemplateFixRequest, tree map[string]string) string {
			tmplInstallRepair(tree, 20)
			return ""
		})
		// the repository's own job: the first one runs until it is let go, and later ones fail while main has the file
		world.git.ScriptCi(repository, "test", func(ctx context.Context, job *computetest.FakeGitCiJob) (*computetest.FakeGitCiResult, error) {
			select {
			case <-finish:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			_, held, err := job.File(ctx, broken)
			if err != nil {
				return nil, err
			}
			if held {
				return &computetest.FakeGitCiResult{Conclusion: computetest.FakeGitCiFailure, Log: "FAIL: TestStore"}, nil
			}
			return &computetest.FakeGitCiResult{Conclusion: computetest.FakeGitCiSuccess}, nil
		})
		row := func(what, ci string) {
			t.Helper()
			view := world.checks(t, installed.Program)
			if view.Open == nil || view.Open.Ci != ci {
				t.Fatalf("%s: the program's pull request shows as %+v, want CI %s", what, view.Open, ci)
			}
			pulls := world.pulls(t, repository, "ur/guardrails/")
			if len(pulls) != 1 || pulls[0].Draft != (ci != sidecar.ProgramTemplateCiPassing) || !pulls[0].Open {
				t.Fatalf("%s: the pull requests are %+v", what, pulls)
			}
		}

		// CI outlives the run's wait for it
		world.monday(ctx, t, 1)
		world.answer(ctx, t, world.waiting(ctx, t, tmplDeliveryOpens), sdk.SidecarDecisionApprove)
		world.delivers(repository, "Guardrails: 20 fixes")
		first := requireTmplDelivery(t, "the first Monday", world.result(ctx, t, installed, 1), sidecar.ProgramTemplateDeliveryDraft, "")
		if first.Ci != sidecar.ProgramTemplateCiUnfinished {
			t.Fatalf("CI that never ended shows as %+v", first)
		}
		row("before CI ends", sidecar.ProgramTemplateCiUnfinished)

		// main brings what its own suite fails on
		close(finish)
		world.ci(ctx, t, repository, first.Branch)
		world.commit(ctx, t, repository, "Break the store", map[string]string{broken: "broken\n"})
		world.monday(ctx, t, 2)
		// a chaos run's host doesn't say how CI stands at first: the run asks again and takes it for neither passing nor over
		unread := qualification.disturbGit(t, world.git, tmplUnreadCi(repository))
		world.answer(ctx, t, world.waiting(ctx, t, tmplDeliveryUpdates), sdk.SidecarDecisionApprove)
		second := world.result(ctx, t, installed, 2)
		unread()
		if red := requireTmplDelivery(t, "the red Monday", second, sidecar.ProgramTemplateDeliveryDraft, ""); red.Ci != sidecar.ProgramTemplateCiFailing || red.CiFailing != 1 || red.Head == first.Head {
			t.Fatalf("a red update shows as %+v", red)
		}
		row("while CI is red", "failing: 1")
		requireTmplInstallSays(t, "the red run", second.Words, "CI failing: 1")
		requireTmplInstallSays(t, "ur program checks", world.laptop.run(t, ctx, "program", "checks", "guardrails"), "CI failing: 1")
		if thread := world.thread(ctx, t, "work", "Guardrails: 20 fixes"); thread.Next != "CI failing: 1" {
			t.Fatalf("Dana's threads show the red pull request as %+v", thread)
		}

		// main is mended, and the next run brings that
		pull := world.propose(ctx, t, repository, "Mend the store", map[string]string{broken: ""})
		world.ci(ctx, t, repository, pull.Head)
		world.merge(ctx, t, repository, pull.Number, tmplChecksCleo)
		world.monday(ctx, t, 3)
		// or its answer to the mark that makes the draft ready is lost: the run leaves it for the next one, which finds it marked
		if qualification.falls() {
			marked := qualification.putGit(t, world.git, tmplLostGit("graphql", ""))
			world.answer(ctx, t, world.waiting(ctx, t, tmplDeliveryUpdates), sdk.SidecarDecisionApprove)
			requireTmplDelivery(t, "the mended Monday", world.result(ctx, t, installed, 3), sidecar.ProgramTemplateDeliveryDraft, "")
			marked()
			world.monday(ctx, t, 4)
			requireTmplDelivery(t, "the Monday after the mended one", world.result(ctx, t, installed, 4), sidecar.ProgramTemplateDeliveryReady, sidecar.ProgramTemplateDeliveryFull)
			if marks := world.git.Calls("graphql"); len(marks) != 1 {
				t.Fatalf("the draft was marked ready %d times", len(marks))
			}
		} else {
			world.answer(ctx, t, world.waiting(ctx, t, tmplDeliveryUpdates), sdk.SidecarDecisionApprove)
			requireTmplDelivery(t, "the mended Monday", world.result(ctx, t, installed, 3), sidecar.ProgramTemplateDeliveryReady, "")
		}
		row("once CI passes", sidecar.ProgramTemplateCiPassing)
		if protection, err := world.git.Protection(repository, "main"); err != nil || protection != nil {
			t.Fatalf("a run set main's rules to %+v: %v", protection, err)
		}
		closing.settings.Privacy.UnshownKindReasons["red"] = "a CI job's log stays on the git host, and her devices show that the job failed"
		world.closes(ctx, t, 0, slices.Concat(tmplApproved, progApproval(tmplChecksRunner), progApproval(tmplChecksRunner), progApproval(tmplChecksRunner)), map[string]string{"source": tmplInstallCanary, "repository": repository, "finding": "is not checked", "red": "FAIL: TestStore"})
		qualification.finish(t)
	}, func(link *tmplDeliveryLink) { link.ciWait = 20 * time.Second })
}

// TMPL-19's last hold. The host of acme/notes is in no signed policy, so its install and its Monday's fixes stay as
// branches of Dana's own repository in EVS: no pull request, no tap to give and no request to a host. An open thread says
// what she can do, and once she has merged the branch herself, the next Monday starts from there.
func TestE2eUserTmpl19Kept(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-19 kept", 2)
	closing := closeTmpl(t, "TMPL-19", nil)
	const repository = "acme/notes"
	withTmplDeliveryClose(t, closing, "dana-kept", map[string]map[string]string{"notes": tmplDeliveryStore()}, func(ctx context.Context, t testing.TB, world *tmplDeliveryWorld) {
		if shown := world.laptop.run(t, ctx, "program", "new", "--template=guardrails", "--repo="+repository, "--dry-run"); !strings.Contains(shown, "Branches stay in EVS. No pull requests.") {
			t.Fatalf("the preview says:\n%s", shown)
		}
		request, _ := world.approve(ctx, t, "guardrails", repository)
		raw, err := world.laptop.app.Programs().Install(request)
		installed := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
		if installed.Pending != "" || installed.Draft || installed.Parked || len(world.link.installs) != 1 || world.link.installs[0].Branch != installed.Branch || len(world.host.opened()) != 0 {
			t.Fatalf("the install came to %+v with %d branches kept", installed, len(world.link.installs))
		}
		world.commit(ctx, t, repository, "Merge the kept install", world.link.installs[0].Files)
		if err := flushCaseRecord(ctx, world.writer); err != nil {
			t.Fatal(err)
		}
		world.agent(repository, "guardrails", func(_ int, _ sidecar.ProgramTemplateFixRequest, tree map[string]string) string {
			tmplInstallRepair(tree, 20)
			return "Checked every error these functions drop."
		})
		writes := len(world.git.Writes())
		// evs refuses what the run left her, and then takes it
		ended := qualification.disturb(t, world.World, tmplRefusedPush(world.room.Sidecar(), 2))
		branch := "ur/guardrails/" + world.monday(ctx, t, 1)
		kept := requireTmplDelivery(t, "Monday", world.result(ctx, t, installed, 1), sidecar.ProgramTemplateDeliveryKept, sidecar.ProgramTemplateDeliveryNoHost)
		ended()
		if held := world.link.branches(ctx, t, repository); kept.Branch != branch || kept.Pull != "" || held[branch] != kept.Head || len(kept.Findings) != 20 {
			t.Fatalf("Monday kept %+v, and Dana's repository has %v", kept, held)
		}
		world.requireUnsent(ctx, t, repository, branch)
		if requests, err := world.answers.Approvals().Pending(ctx); err != nil || len(requests) != 0 || len(world.git.Writes()) != writes {
			t.Fatalf("a branch with no host asked for %d taps and wrote to the git host: %v", len(requests), err)
		}
		if row := world.thread(ctx, t, "work", "Guardrails: 20 fixes"); row.Branch != branch || row.State != "open" || row.WaitsOn != "person" || row.Next != "Connect its host, or merge the kept branch yourself" {
			t.Fatalf("the kept branch shows as %+v", row)
		}

		// she merges it herself, and the next run has the other findings
		merged := world.files(ctx, t, repository)
		tmplInstallRepair(merged, 20)
		world.commit(ctx, t, repository, "Merge "+branch, merged)
		// evs has the run's claim, and build1 never heard so: it keeps one branch
		claimed := qualification.disturb(t, world.World, tmplLostPush(world.room.Sidecar(), 1))
		branch = "ur/guardrails/" + world.monday(ctx, t, 2)
		claimed()
		again := requireTmplDelivery(t, "the second Monday", world.result(ctx, t, installed, 2), sidecar.ProgramTemplateDeliveryKept, sidecar.ProgramTemplateDeliveryNoHost)
		if held := world.link.branches(ctx, t, repository); again.Branch != branch || held[branch] != again.Head || len(again.Findings) != 20 {
			t.Fatalf("the second Monday kept %+v, and Dana's repository has %v", again, held)
		}
		if pulls := world.pulls(t, repository, "ur/"); len(pulls) != 0 {
			t.Fatalf("a repository on no defined host got the pull requests %+v", pulls)
		}
		for _, title := range []string{"Install Guardrails " + tmplVersion, "Guardrails: 20 fixes"} {
			world.deliversNever(repository, title)
		}
		world.closes(ctx, t, 0, tmplApproved, map[string]string{"source": tmplInstallCanary, "repository": repository, "finding": "is not checked", "file": "internal/store/part0.go", "title": "Guardrails: 20 fixes"})
		qualification.finish(t)
	}, func(link *tmplDeliveryLink) { link.unhosted = repository })
}
