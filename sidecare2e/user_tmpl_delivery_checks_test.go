//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-9 whole: what a check people stop acting on leaves its machine as, a proposal about the check itself, which is a
// pull request of its own that no fix waits for (user_tmpl_delivery_world_test.go).
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// Dana's mark on the newest result's finding at index, under a rule's own name.
func (self *tmplDeliveryWorld) markNotUseful(ctx context.Context, t testing.TB, installed *sidecar.ProgramTemplateResult, rule string, index int) {
	t.Helper()
	view := self.checks(t, installed.Program)
	row := tmplChecksRow(view, rule[strings.LastIndex(rule, "/")+1:])
	if row == nil || len(row.Findings) <= index || !row.Findings[index].CanMark {
		t.Fatalf("Dana can't mark finding %d of %s: %+v", index, rule, row)
	}
	mark := &sidecar.ProgramTemplateCheckRequest{ProgramId: installed.Program, EntryId: view.EntryId, Rule: rule, FindingId: &row.Findings[index].Id}
	if err := self.laptop.app.Programs().TemplateFinding(tmplChecksRequest(t, mark)); err != nil {
		t.Fatalf("mark a finding: %v", err)
	}
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
}

// TMPL-9. Dana merges gocritic's first twenty fixes and closes the next, which counts as not acted on. Her third mark in
// twenty-one pauses the check: the next run leaves it alone and proposes turning it off in a pull request of its own.
// She closes that, so it is not proposed again, and starts the check again at her terminal.
func TestE2eUserTmpl9(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-9", 2)
	closing := closeTmpl(t, "TMPL-9", nil)
	const (
		repository = tmplInstallApi
		rule       = "Go/golangci-lint/gocritic"
		proposal   = "Changes checks: Guardrails, 1 proposal"
	)
	files := map[string]string{"go.mod": "module acme.example/api\n\ngo 1.27\n", "gates.go": tmplChecksCritic(1, 20), ".golangci.yml": tmplChecksGolangci,
		"api_test.go": "package api\n\nimport \"testing\"\n\nfunc TestGates(t *testing.T) {}\n"}
	withTmplDeliveryClose(t, closing, "dana-proposal", map[string]map[string]string{"api": files}, func(ctx context.Context, t testing.TB, world *tmplDeliveryWorld) {
		installed, _ := world.install(ctx, t, "guardrails", repository)
		world.agent(repository, "guardrails", func(_ int, request sidecar.ProgramTemplateFixRequest, tree map[string]string) string {
			for name, text := range tree {
				if strings.HasSuffix(name, ".go") && strings.Contains(request.Failure, "gocritic") {
					tree[name] = strings.ReplaceAll(text, " == true", "")
				}
			}
			return ""
		})
		critic := func() *sidecar.ProgramTemplateCheckView {
			row := tmplChecksRow(world.checks(t, installed.Program), "gocritic")
			if row == nil {
				t.Fatal("the program's checks have no gocritic")
			}
			return row
		}

		// twenty fixes she merges and marks two of, one she closes
		world.monday(ctx, t, 1)
		world.answer(ctx, t, world.waiting(ctx, t, tmplDeliveryOpens), sdk.SidecarDecisionApprove)
		world.delivers(repository, "Guardrails: 20 fixes")
		first := requireTmplDelivery(t, "the first Monday", world.result(ctx, t, installed, 1), sidecar.ProgramTemplateDeliveryReady, "")
		world.merge(ctx, t, repository, tmplDeliveryNumber(t, first), tmplChecksDana)
		world.markNotUseful(ctx, t, installed, rule, 0)
		world.markNotUseful(ctx, t, installed, rule, 1)
		if row := critic(); row.Health.NotUseful != 2 || row.Health.Paused {
			t.Fatalf("two marks in twenty: %+v", row.Health)
		}
		world.commit(ctx, t, repository, "One more gate", map[string]string{"more.go": tmplChecksCritic(21, 1)})
		world.monday(ctx, t, 2)
		world.answer(ctx, t, world.waiting(ctx, t, "Open pull request: Guardrails, 1 fix in acme/api"), sdk.SidecarDecisionApprove)
		world.delivers(repository, "Guardrails: 1 fix")
		run := world.result(ctx, t, installed, 2)
		second := requireTmplDelivery(t, "the second Monday", run, sidecar.ProgramTemplateDeliveryReady, "")
		if run.Changes != nil {
			t.Fatalf("two marks in twenty proposed %+v", run.Changes)
		}
		if row := critic(); row.Health.Reported != 21 || row.Health.ActedOn != 20 {
			t.Fatalf("after she merged twenty of twenty-one: %+v", row.Health)
		}
		if err := world.git.ClosePull(repository, tmplDeliveryNumber(t, second), tmplChecksDana); err != nil {
			t.Fatal(err)
		}
		// a chaos run loses evs's answer to her third mark, which counts once
		marked := qualification.disturb(t, world.World, world.lostWrite(world.laptop.core))
		world.markNotUseful(ctx, t, installed, rule, 0)
		marked()
		if row := critic(); !row.Health.Paused || row.Health.NotUseful != 3 {
			t.Fatalf("three marks in twenty-one: %+v", row.Health)
		}

		// neither fixed nor told of, and proposed off
		world.monday(ctx, t, 3)
		world.answer(ctx, t, world.waiting(ctx, t, "Open pull request: "+proposal+" in acme/api"), sdk.SidecarDecisionApprove)
		world.delivers(repository, proposal)
		run = world.result(ctx, t, installed, 3)
		if run.Delivery != nil || run.Fixed != 0 || run.Left != 0 || !slices.ContainsFunc(run.Checks, func(check sidecar.ProgramTemplateRunCheck) bool {
			return check.Name == "gocritic" && check.State == "paused"
		}) {
			t.Fatalf("a run past the pause: %+v", run)
		}
		changes := run.Changes
		if changes == nil || changes.State != sidecar.ProgramTemplateDeliveryReady || len(changes.Findings) != 1 || changes.Findings[0].Change != sidecar.ProgramTemplateChangeOff || changes.Findings[0].Rule != "gocritic" ||
			changes.Findings[0].Text != "3 of its last 21 findings marked not useful" || !strings.HasPrefix(changes.Branch, "ur/guardrails/checks-") {
			t.Fatalf("the pause proposed %+v", changes)
		}
		pull, err := world.git.Pull(repository, tmplDeliveryNumber(t, changes))
		if err != nil {
			t.Fatal(err)
		}
		base, proposed := world.files(ctx, t, repository), map[string]string{}
		if proposed, err = world.git.Files(ctx, repository, changes.Branch); err != nil {
			t.Fatal(err)
		}
		for name, text := range proposed {
			if base[name] != text && name != ".golangci.yml" {
				t.Fatalf("the proposal also changes %s", name)
			}
		}
		if pull.Title != proposal || pull.Draft || !strings.Contains(base[".golangci.yml"], "- gocritic\n") || strings.Contains(proposed[".golangci.yml"], "gocritic") || !strings.Contains(proposed[".golangci.yml"], "- depguard\n") {
			t.Fatalf("%q changes the settings from\n%s\nto\n%s", pull.Title, base[".golangci.yml"], proposed[".golangci.yml"])
		}
		requireTmplInstallSays(t, "the proposal", pull.Body, "3 of its last 21 findings marked not useful")
		view := world.checks(t, installed.Program)
		if view.Changes == nil || view.Changes.Pull != changes.Pull || view.Changes.Ci != sidecar.ProgramTemplateCiPassing {
			t.Fatalf("the program's row shows the proposal as %+v", view.Changes)
		}
		if row := critic(); row.State != "paused" || row.Health.ActedOn != 20 || row.Health.Reported != 21 {
			t.Fatalf("a fix she closed counts as acted on: %+v", row.Health)
		}
		if shown := world.laptop.run(t, ctx, "program", "checks", "guardrails"); !strings.Contains(shown, rule+"  Paused: 3 of 21 not useful  ") || !strings.Contains(shown, "Changes checks  "+changes.Pull+"  CI passing") {
			t.Fatalf("ur program checks shows:\n%s", shown)
		}

		// closed, it is not proposed again
		if err := world.git.ClosePull(repository, pull.Number, tmplChecksDana); err != nil {
			t.Fatal(err)
		}
		pushes := len(world.git.Pushes())
		world.monday(ctx, t, 4)
		run = world.result(ctx, t, installed, 4)
		if run.Changes != nil || run.ChangesEnded == nil || run.ChangesEnded.Merged || run.Delivery != nil || len(world.git.Pushes()) != pushes {
			t.Fatalf("after she closed the proposal: %+v", run)
		}

		// her own word at the terminal starts it again, and the run fixes what stood
		if said := world.laptop.confirm(t, ctx, "Start "+rule+" again? Its marks stay.", "y", "program", "checks", "guardrails", "--resume=gocritic"); !strings.Contains(said, rule+" runs again.") {
			t.Fatalf("the resume said %s", said)
		}
		if err := flushCaseRecord(ctx, world.writer); err != nil {
			t.Fatal(err)
		}
		world.monday(ctx, t, 5)
		// or the host doesn't say how CI stands as build1 waits for it, which then asks again
		unread := qualification.disturbGit(t, world.git, tmplUnreadCi(repository))
		world.answer(ctx, t, world.waiting(ctx, t, "Open pull request: Guardrails, 1 fix in acme/api"), sdk.SidecarDecisionApprove)
		world.delivers(repository, "Guardrails: 1 fix")
		run = world.result(ctx, t, installed, 5)
		unread()
		if again := requireTmplDelivery(t, "the Monday after the resume", run, sidecar.ProgramTemplateDeliveryReady, ""); len(again.Findings) != 1 || again.Findings[0].Rule != "gocritic" || run.Changes != nil {
			t.Fatalf("the resumed check delivered %+v and proposed %+v", again, run.Changes)
		}
		world.closes(ctx, t, 0, slices.Concat(tmplApproved, progApproval(tmplChecksRunner), progApproval(tmplChecksRunner), progApproval(tmplChecksRunner), progApproval(tmplChecksRunner)), map[string]string{"finding": "boolExprSimplify", "rule": rule, "mark": "not_useful", "file": "gates.go", "proposal": proposal})
		qualification.finish(t)
	})
}
