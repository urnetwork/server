//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-11: Dana finishes everything after one preview and one approval. Repositories go on at once and each repository's
// threads one after another, each checked again once it is merged. The one approval covers the previewed commands and
// nothing else, and a repository she approved until revoked asks for none until she revokes it.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thr11Window = "shop-window"
	thr11Prices = "price-list"
	thr11Export = "csv-export"
	thr11Banner = "summer-banner"
	thr11Footer = "new-footer"
	thr11Header = "new-header"

	// both prices, as the session joins Marc's line and Dana's
	thr11Resolved = "bread 3\nsoup 5\n"
	thr11Standing = " — Finish without asking"
)

// Dana's three repositories, with Claude Code in each.
type thr11Work struct {
	*thrDesk
	app, api, web       string
	inApp, inApi, inWeb *thrSession
}

func TestE2eUserThr11(t *testing.T) {
	openThrSessionPath(t)
	runThrDesk(t, "THR-11", "dana", []string{"marc"}, func(ctx context.Context, t testing.TB, desk *thrDesk) {
		work := openThr11Work(ctx, t, desk)
		work.finishAll(ctx, t)
		work.standing(ctx, t)
		work.revoked(ctx, t)
		desk.host.checkOnlyReads("dana")
		private := desk.host.secrets()
		private["a branch"], private["a repository's folder"] = thr11Window, work.app
		desk.requirePrivate(t, private)
	})
}

// A branch's open row, once the scanner has filed it.
func (self *thrDesk) awaitWork(ctx context.Context, repository string, branch string) *sidecar.ThreadReviewRow {
	self.t.Helper()
	review := awaitThrLeft(ctx, self.t, self.desk.app, "the work on "+branch, func(review *sidecar.ThreadReview) bool {
		return thrOpen(self.t, review, repository, branch)
	})
	row, _ := thrBranchRow(self.t, review, repository, branch)
	return row
}

// The work as Dana left it: app's two branches, the second in conflict with the main Marc moved, api's one, and web's,
// which she approved until revoked at an earlier Finish there.
func openThr11Work(ctx context.Context, t testing.TB, desk *thrDesk) *thr11Work {
	t.Helper()
	sessions := newThrSessions(ctx, t, desk)
	self := &thr11Work{thrDesk: desk, app: desk.finishable(ctx, "app", true), api: desk.finishable(ctx, "api", true), web: desk.finishable(ctx, "web", true)}
	desk.host.connect(ctx, desk.desk, "dana")
	desk.watchFolder(ctx)
	self.inApp = sessions.start(ctx, t, self.app, "dana/app", true)
	self.inApi = sessions.start(ctx, t, self.api, "dana/api", true)
	self.inWeb = sessions.start(ctx, t, self.web, "dana/web", true)
	self.inApp.resolve = map[string]string{"prices.txt": thr11Resolved}

	const prompt = "Is anything left open?"
	agent := desk.desk.newAgent(ctx, "clerk", "read")
	desk.desk.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prompt}, Text: []string{"Your branches wait for you."}})
	desk.desk.prompt(ctx, agent, prompt)

	desk.branch(ctx, self.web, thr11Banner, "", map[string]string{"banner.txt": "summer sale\n"})
	desk.settle(ctx)
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: desk.awaitWork(ctx, self.web, thr11Banner).Id, Always: true}
	sheet := thrFinishSheet(t, desk.desk.app, choice)
	if !slices.Contains(sheet.Lines, "Always finish work in "+self.web+" by this practice until revoked") {
		t.Errorf("the sheet of a standing approval reads\n%s", strings.Join(sheet.Lines, "\n"))
	}
	thrFinishAsked(t, desk.desk.app, choice, sheet)
	desk.approveFinish(ctx, sheet.Plan.Items)
	desk.awaitFinished(ctx, choice.Id, "dana/web", thr11Banner)
	self.inWeb.awaitDone(ctx, t, thrSessionSteps(sheet.Plan.Items[0], true, nil, true))

	// one sweep files the first, so it stands before the second in the batch
	desk.branch(ctx, self.app, thr11Window, "", map[string]string{"window.txt": "a lamp\n"})
	desk.settle(ctx)
	desk.awaitWork(ctx, self.app, thr11Window)
	desk.branch(ctx, self.app, thr11Prices, "", map[string]string{"prices.txt": "soup 5\n"})
	desk.branch(ctx, self.api, thr11Export, "", map[string]string{"export.txt": "one row for each day\n"})
	desk.branch(ctx, self.web, thr11Footer, "", map[string]string{"footer.txt": "open on Sunday\n"})
	desk.drift(ctx, self.app, "dana/app", map[string]string{"prices.txt": "bread 3\n"})
	desk.settle(ctx)
	desk.awaitWork(ctx, self.app, thr11Prices)
	desk.awaitWork(ctx, self.api, thr11Export)
	desk.awaitWork(ctx, self.web, thr11Footer)
	return self
}

// Holds the first check of each session until both are in one, which only repositories that go on at once reach.
func thr11Together(sessions ...*thrSession) {
	arrived := make(chan struct{}, len(sessions))
	all := make(chan struct{})
	var opened sync.Once
	for _, session := range sessions {
		var first sync.Once
		session.checking = func(ctx context.Context, run *sidecar.RecordedFinishRun) (err error) {
			first.Do(func() {
				arrived <- struct{}{}
				if len(arrived) == len(sessions) {
					opened.Do(func() { close(all) })
				}
				ctx, cancel := context.WithTimeout(ctx, thrSessionMeets)
				defer cancel()
				select {
				case <-all:
				case <-ctx.Done():
					err = fmt.Errorf("%s was checked with no other repository beside it: %w", run.Step.Branch, ctx.Err())
				}
			})
			return err
		}
	}
}

// The plan's step for a branch.
func thr11Step(t testing.TB, sheet *sidecar.ThreadPreview, repository string, branch string) sidecar.ThreadFinishStep {
	t.Helper()
	if sheet.Plan != nil {
		for _, step := range sheet.Plan.Items {
			if step.Repository == repository && step.Branch == branch {
				return step
			}
		}
	}
	t.Fatalf("the plan has no step for %s: %+v", branch, sheet)
	return sidecar.ThreadFinishStep{}
}

// Steps 1 to 4: one preview of all four, one approval on the phone for three of them, and the runs it starts.
func (self *thr11Work) finishAll(ctx context.Context, t testing.TB) {
	t.Helper()
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, All: true}
	sheet := thrFinishSheet(t, self.desk.app, choice)
	window, prices := thr11Step(t, sheet, self.app, thr11Window), thr11Step(t, sheet, self.app, thr11Prices)
	export, footer := thr11Step(t, sheet, self.api, thr11Export), thr11Step(t, sheet, self.web, thr11Footer)
	if len(sheet.Plan.Items) != 4 || window.Conflict || !prices.Conflict || export.Conflict || footer.Conflict || prices.After != window.Thread || window.After != "" {
		t.Errorf("the plan is %+v", sheet.Plan.Items)
	}
	for _, step := range []sidecar.ThreadFinishStep{window, prices, export, footer} {
		if step.Practice != sidecar.ThreadFinishMerge {
			t.Errorf("%s is finished by %q", step.Branch, step.Practice)
		}
		for _, command := range step.Commands() {
			argv, err := json.Marshal(command)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(sheet.Lines, string(argv)) {
				t.Errorf("the preview leaves out %s of %s", argv, step.Branch)
			}
		}
	}
	count := func(line string) int {
		return len(slices.DeleteFunc(slices.Clone(sheet.Lines), func(held string) bool { return held != line }))
	}
	if count("Merge conflict to resolve before checking") != 1 || count("No merge conflict found") != 3 || count(self.web+thr11Standing) != 1 {
		t.Errorf("the preview reads\n%s", strings.Join(sheet.Lines, "\n"))
	}

	thr11Together(self.inApp, self.inApi)
	from := len(self.host.Pushes())
	thrFinishAsked(t, self.desk.app, choice, sheet)
	for _, session := range []*thrSession{self.inApp, self.inApi, self.inWeb} {
		if done := session.take(); len(done) != 0 {
			t.Errorf("before her approval the session in %s did %q", session.repository, done)
		}
	}
	self.approveFinish(ctx, []sidecar.ThreadFinishStep{window, prices, export}, self.web)

	exported := self.awaitFinished(ctx, export.Thread, "dana/api", thr11Export)
	self.awaitFinished(ctx, footer.Thread, "dana/web", thr11Footer)
	last := self.awaitFinished(ctx, prices.Thread, "dana/app", thr11Prices)
	self.inApi.awaitDone(ctx, t, thrSessionSteps(export, true, nil, false))
	self.inWeb.awaitDone(ctx, t, thrSessionSteps(footer, true, nil, false))
	// the hook allowed the previewed commands and Dana was asked for the rest, the conflict's resolution among it; the
	// second began only once the first was merged and checked again
	self.inApp.awaitDone(ctx, t, slices.Concat(thrSessionSteps(window, true, nil, false), thrSessionSteps(prices, true, []string{"prices.txt"}, false)))

	log, err := self.host.Log(ctx, "dana/app", "main", 0)
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(log, func(commit *computetest.FakeGitCommit) bool { return commit.Id == last.Parents[0] })
	if at < 0 || !slices.Equal(log[at].Parents, []string{window.Base, self.run(ctx, self.app, "rev-parse", thr11Window)}) {
		t.Errorf("before the second merge main was at %s, not the merge of %s into %s", last.Parents[0], thr11Window, window.Base)
	}
	if closed, finished := thrFinished(thrLeftOf(t, self.desk.app), window.Thread); !finished || !strings.Contains(closed, last.Parents[0]) {
		t.Errorf("%s closed as %q, not merged as %s", thr11Window, closed, last.Parents[0])
	}
	files, err := self.host.Files(ctx, "dana/app", "main")
	if err != nil || files["prices.txt"] != thr11Resolved || files["window.txt"] != "a lamp\n" {
		t.Errorf("app's main at the host holds %q: %v", files, err)
	}
	if exported.Parents[0] != export.Base {
		t.Errorf("api's merge is on %s, not the previewed %s", exported.Parents[0], export.Base)
	}
	if pushed := self.pushed(from); !slices.Equal(pushed, []string{"dana/api refs/heads/main", "dana/app refs/heads/main", "dana/app refs/heads/main", "dana/web refs/heads/main"}) {
		t.Errorf("the batch pushed %q", pushed)
	}
	self.noRequest(ctx, t)
}

// Fails where a Finish still waits on the phone.
func (self *thr11Work) noRequest(ctx context.Context, t testing.TB) {
	t.Helper()
	if waiting, err := self.finishRequests(ctx); err != nil || len(waiting) != 0 {
		t.Errorf("%d approvals of a Finish wait on the phone: %v", len(waiting), err)
	}
}

// Leaves one more branch in web, and answers the sheet of the Finish all that has it alone.
func (self *thr11Work) webAlone(ctx context.Context, t testing.TB, branch string) (*sidecar.ThreadChoice, *sidecar.ThreadPreview) {
	t.Helper()
	self.branch(ctx, self.web, branch, "", map[string]string{branch + ".txt": "small\n"})
	self.settle(ctx)
	self.awaitWork(ctx, self.web, branch)
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, All: true}
	sheet := thrFinishSheet(t, self.desk.app, choice)
	if sheet.Plan == nil || len(sheet.Plan.Items) != 1 || sheet.Plan.Items[0].Branch != branch {
		t.Fatalf("Finish all with only %s open shows %+v", branch, sheet)
	}
	return choice, sheet
}

// Step 4 on its own: with nothing but web open, Finish all asks for no approval at all.
func (self *thr11Work) standing(ctx context.Context, t testing.TB) {
	t.Helper()
	choice, sheet := self.webAlone(ctx, t, thr11Header)
	if !slices.Contains(sheet.Lines, self.web+thr11Standing) {
		t.Errorf("the preview of web alone reads\n%s", strings.Join(sheet.Lines, "\n"))
	}
	if err := thrFinishConfirm(t, self.desk.app, choice, sheet); err != nil {
		t.Fatalf("finish web under its standing approval: %v", err)
	}
	self.awaitFinished(ctx, sheet.Plan.Items[0].Thread, "dana/web", thr11Header)
	self.inWeb.awaitDone(ctx, t, thrSessionSteps(sheet.Plan.Items[0], true, nil, false))
	self.noRequest(ctx, t)
}

// The Also: Dana revokes web's standing approval, as Settings › Agents does, and the next Finish all asks for it too.
func (self *thr11Work) revoked(ctx context.Context, t testing.TB) {
	t.Helper()
	threads := self.desk.app.Threads()
	policy := func() *sidecar.ThreadFinishPolicy {
		raw, err := threads.Policies()
		if err != nil {
			t.Fatalf("read the standing approvals: %v", err)
		}
		policies := []*sidecar.ThreadFinishPolicy{}
		if err := json.Unmarshal([]byte(raw), &policies); err != nil {
			t.Fatal(err)
		}
		standing := 0
		var held *sidecar.ThreadFinishPolicy
		for _, one := range policies {
			if one.Standing {
				standing++
			}
			if one.Repository == self.web {
				held = one
			}
		}
		if held == nil || 1 < standing || held.Standing != (standing == 1) {
			t.Fatalf("the standing approvals read %s", raw)
		}
		return held
	}
	granted := policy()
	if !granted.Standing {
		t.Fatalf("web's standing approval reads %+v", granted)
	}
	if err := threads.Revoke(string(userProgramJson(t, granted))); err != nil {
		t.Fatalf("revoke web's standing approval: %v", err)
	}
	if after := policy(); after.Standing || after.Practice != sidecar.ThreadFinishMerge {
		t.Errorf("after the revocation web reads %+v", after)
	}
	const branch = "opening-song"
	choice, sheet := self.webAlone(ctx, t, branch)
	if slices.Contains(sheet.Lines, self.web+thr11Standing) {
		t.Errorf("the revoked approval still shows\n%s", strings.Join(sheet.Lines, "\n"))
	}
	thrFinishAsked(t, self.desk.app, choice, sheet)
	self.approveFinish(ctx, sheet.Plan.Items)
	self.awaitFinished(ctx, sheet.Plan.Items[0].Thread, "dana/web", branch)
	self.inWeb.awaitDone(ctx, t, thrSessionSteps(sheet.Plan.Items[0], true, nil, false))
}
