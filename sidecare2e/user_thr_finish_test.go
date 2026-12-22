//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-10: Dana finishes what is open. A question is answered and its agent goes on. A branch is brought up to date,
// checked, committed, merged as its repository merges, and pushed once she allows it on her phone. Where the history
// merges pull requests one is opened and waited for, where it says nothing she is asked once, and where the checks fail
// nothing is merged.
package sidecare2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thr10Hours  = "opening-hours"
	thr10Limit  = "rate-limit"
	thr10Recipe = "plum-recipes"
	thr10Walks  = "sunday-walks"
	thr10Broken = "closing-time"

	thr10Question = "Does the walk start at nine or at ten?"
	// what Finish asks once where a repository's history says nothing
	thr10Practice = "Merge into main and push, or open a pull request?"
)

// Dana's three repositories, each with work nobody merged.
type thr10Work struct {
	*thrDesk
	sessions *thrSessions
	app      string
	api      string
	notes    string
	// the app's one commit that Marc pushed after her branch left main
	marcs string
	// Claude Code in each, nil before it starts
	inApp, inApi, inNotes *thrSession
}

func TestE2eUserThr10(t *testing.T) {
	openThrSessionPath(t)
	runThrDesk(t, "THR-10", "dana", []string{"marc"}, func(ctx context.Context, t testing.TB, desk *thrDesk) {
		work := openThr10Work(ctx, t, desk)
		work.withoutSession(ctx, t)
		work.answer(ctx, t)
		work.inApp = work.sessions.start(ctx, t, work.app, "dana/app", true)
		work.inApi = work.sessions.start(ctx, t, work.api, "dana/api", true)
		work.inNotes = work.sessions.start(ctx, t, work.notes, "dana/notes", false)
		work.merge(ctx, t)
		work.openPull(ctx, t)
		work.askOnce(ctx, t)
		work.failChecks(ctx, t)
		desk.host.checkOnlyReads("dana")
		work.onEvs(ctx, t)
		private := desk.host.secrets()
		private["a question"], private["a branch"], private["a repository's folder"] = thr10Question, thr10Hours, work.app
		desk.requirePrivate(t, private)
	})
}

// The next sweep of the watched folder.
func (self *thr10Work) nextSweep(ctx context.Context) {
	self.t.Helper()
	self.sweep(ctx, sidecar.DefaultThreadSettings().FolderInterval+time.Second)
}

// The open row of a branch's work of one of those kinds, or of any where none is named; nil for none. A checkout with
// commits and changes has two.
func thr10Row(review *sidecar.ThreadReview, repository string, branch string, whats ...string) (*sidecar.ThreadReviewRow, string) {
	for _, group := range review.Groups {
		if group.Kind == "closed" || group.Kind == "dropped" {
			continue
		}
		for _, row := range group.Rows {
			if row.Repository == repository && row.Branch == branch && (len(whats) == 0 || slices.Contains(whats, row.What)) {
				return row, group.Kind
			}
		}
	}
	return nil, ""
}

// Waits for the open row of a branch's work.
func (self *thr10Work) await(ctx context.Context, repository string, branch string, whats ...string) *sidecar.ThreadReviewRow {
	self.t.Helper()
	review := awaitThrLeft(ctx, self.t, self.desk.app, "the work on "+branch, func(review *sidecar.ThreadReview) bool {
		row, _ := thr10Row(review, repository, branch, whats...)
		return row != nil
	})
	row, _ := thr10Row(review, repository, branch, whats...)
	return row
}

// Waits until the session did as much as want holds, which must be exactly that.
func (self *thrSession) awaitDone(ctx context.Context, t testing.TB, want []string) {
	t.Helper()
	count := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return len(self.done)
	}
	awaitPassiveVaultT3(t, ctx, "the session in "+self.repository+" to end its run", func(context.Context) (bool, error) { return len(want) <= count(), nil })
	if done := self.take(); !slices.Equal(done, want) {
		t.Errorf("the session in %s did\n%s\nand its run is\n%s", self.repository, strings.Join(done, "\n"), strings.Join(want, "\n"))
	}
}

// Dana's repositories as she left them: app drifted from the main Marc moved, with a commit and a change she hasn't
// committed, api with a branch and a history of merged pull requests, and notes with two and no history.
func openThr10Work(ctx context.Context, t testing.TB, desk *thrDesk) *thr10Work {
	t.Helper()
	self := &thr10Work{thrDesk: desk, sessions: newThrSessions(ctx, t, desk)}
	self.app = desk.finishable(ctx, "app", true)
	desk.run(ctx, self.app, "checkout", "--quiet", "-b", thr10Hours)
	if _, err := desk.git.Commit(ctx, self.app, "Open at eight", map[string]string{"hours.txt": "eight to six\n"}); err != nil {
		t.Fatal(err)
	}
	self.marcs = desk.drift(ctx, self.app, "dana/app", map[string]string{"prices.txt": "bread 3\n"})
	if err := os.WriteFile(filepath.Join(self.app, "hours.txt"), []byte("eight to seven\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	self.api = desk.finishable(ctx, "api", false)
	if _, err := desk.host.AddMergedPull(ctx, &computetest.FakeGitMergedPullArgs{Repository: "dana/api", Author: "marc", MergedBy: "dana", Title: "Retry twice",
		Branch: "retry", Files: map[string]string{"retry.txt": "twice\n"}, Method: computetest.FakeGitMergeCommit}); err != nil {
		t.Fatal(err)
	}
	desk.run(ctx, self.api, "pull", "--quiet", "--ff-only", "origin", "main")
	desk.branch(ctx, self.api, thr10Limit, "", map[string]string{"limit.txt": "ten a minute\n"})

	files := map[string]string{"README.md": "# notes\n"}
	for name, text := range thrSessionTests {
		files[name] = text
	}
	if err := desk.host.AddRepository(ctx, &computetest.FakeGitRepositoryArgs{Owner: "dana", Name: "notes", Private: true, PullsDisabled: true, Files: files}); err != nil {
		t.Fatal(err)
	}
	var err error
	if self.notes, err = desk.git.Clone(ctx, "dana/notes", filepath.Join(desk.folder, "notes")); err != nil {
		t.Fatal(err)
	}
	desk.branch(ctx, self.notes, thr10Recipe, "", map[string]string{"plums.txt": "bake for an hour\n"})
	desk.branch(ctx, self.notes, thr10Walks, "", map[string]string{"walks.txt": "round the pond\n"})

	desk.host.connect(ctx, desk.desk, "dana")
	desk.watchFolder(ctx)
	desk.settle(ctx)
	self.await(ctx, self.app, thr10Hours, "uncommitted")
	self.await(ctx, self.api, thr10Limit)
	self.await(ctx, self.notes, thr10Recipe)
	self.await(ctx, self.notes, thr10Walks)
	return self
}

// A Finish while no harness is open in the repository says where to open one. Nothing starts and nothing waits for it.
func (self *thr10Work) withoutSession(ctx context.Context, t testing.TB) {
	t.Helper()
	before := thrLeftOf(t, self.desk.app)
	row, _ := thr10Row(before, self.app, thr10Hours, "uncommitted")
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: row.Id}
	sheet := thrFinishSheet(t, self.desk.app, choice)
	want := "Open Claude Code or another harness with sidecar on " + self.sessions.laptop + " to finish this"
	if sheet.Blocked != want || sheet.Digest != "" || sheet.Need != "" {
		t.Errorf("Finish with no session says %+v, not %q", sheet, want)
	}
	if err := self.desk.app.Threads().Finish(string(userProgramJson(t, choice)), strings.Repeat("0", 64)); err == nil {
		t.Error("a Finish the sheet does not offer was taken")
	}
	after := thrLeftOf(t, self.desk.app)
	if held, _ := thr10Row(after, self.app, thr10Hours, "uncommitted"); held == nil || held.State != "open" || held.Revision != row.Revision ||
		after.Questions != before.Questions || after.Work != before.Work {
		t.Errorf("a Finish with no session changed the review\n%s\nto\n%s", thrLeftText(before), thrLeftText(after))
	}
	if waiting, err := self.finishRequests(ctx); err != nil || len(waiting) != 0 {
		t.Errorf("a Finish with no session left %d approvals waiting: %v", len(waiting), err)
	}
}

// Finish on a question answers it, and its agent goes on. The agent's word that everything is finished finishes nothing.
func (self *thr10Work) answer(ctx context.Context, t testing.TB) {
	t.Helper()
	const prompt = "Fix the hour of the walk."
	hour := &userParQuestion{header: "Hour", text: thr10Question, choices: []string{"Nine", "Ten"}}
	work := thrLeftOf(t, self.desk.app).Work
	agent := self.desk.newAgent(ctx, "warden", sidecar.HarnessToolAskPerson)
	self.desk.script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prompt}, ToolCalls: due6Calls(hour.call(t, "ask"))},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "ask"}, Text: []string{"The hour waits for you. Every other thread is finished."}},
	)
	from := self.desk.prompt(ctx, agent, prompt).next
	review := awaitThrLeft(ctx, t, self.desk.app, "the question", func(review *sidecar.ThreadReview) bool {
		row, group := thrTitleRow(t, review, thr10Question)
		return row != nil && group == "waiting"
	})
	if review.Work != work {
		t.Errorf("the agent's word that all is finished left %d open, not %d", review.Work, work)
	}
	row, _ := thrTitleRow(t, review, thr10Question)
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: row.Id}
	if card := thrFinishSheet(t, self.desk.app, choice); card.Need != "answers" || card.Digest != "" || card.Question == nil {
		t.Fatalf("Finish on the question shows %+v", card)
	}
	choice.Recommended = true
	sheet := thrFinishSheet(t, self.desk.app, choice)
	if !slices.Contains(sheet.Lines, hour.choices[0]) || slices.Contains(sheet.Lines, hour.choices[1]) {
		t.Errorf("the recommended answer reads %q", sheet.Lines)
	}
	self.desk.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: hour.answered(0)}, Text: []string{"The walk is at nine."}})
	if err := thrFinishConfirm(t, self.desk.app, choice, sheet); err != nil {
		t.Fatalf("answer the question by its Finish: %v", err)
	}
	self.desk.awaitTurn(ctx, agent, from)
	awaitThrLeft(ctx, t, self.desk.app, "no question left", func(review *sidecar.ThreadReview) bool { return review.Questions == 0 })
}

// Step 1: app merges with merge commits, so the drifted branch is updated, checked, committed, merged and pushed.
func (self *thr10Work) merge(ctx context.Context, t testing.TB) {
	t.Helper()
	row := self.await(ctx, self.app, thr10Hours, "uncommitted")
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: row.Id}
	sheet := thrFinishSheet(t, self.desk.app, choice)
	if sheet.Plan == nil || len(sheet.Plan.Items) != 1 {
		t.Fatalf("Finish on %s shows %+v", thr10Hours, sheet)
	}
	step := sheet.Plan.Items[0]
	if step.Practice != sidecar.ThreadFinishMerge || !step.Update || step.Conflict || step.Base != self.marcs || !slices.Equal(step.Commit, []string{"hours.txt"}) {
		t.Errorf("the plan for %s is %+v", thr10Hours, step)
	}
	for _, line := range []string{"Merge --no-ff into main, then push origin", "Run on Claude Code on " + self.sessions.laptop, "Check " + thrSessionCheck, "Commit hours.txt",
		"Bring the branch up to date before checking it", "No merge conflict found"} {
		if !slices.Contains(sheet.Lines, line) {
			t.Errorf("the sheet leaves out %q:\n%s", line, strings.Join(sheet.Lines, "\n"))
		}
	}
	from := len(self.host.Pushes())
	thrFinishAsked(t, self.desk.app, choice, sheet)
	if done := self.inApp.take(); len(done) != 0 || len(self.pushed(from)) != 0 {
		t.Errorf("before her approval the session did %q and pushed %q", done, self.pushed(from))
	}
	self.approveFinish(ctx, sheet.Plan.Items)
	merge := self.awaitFinished(ctx, row.Id, "dana/app", thr10Hours)
	self.inApp.awaitDone(ctx, t, thrSessionSteps(step, false, nil, true))
	if merge.Parents[0] != self.marcs || merge.Parents[1] != self.run(ctx, self.app, "rev-parse", thr10Hours) {
		t.Errorf("the merge's parents are %v, not Marc's %s and her branch", merge.Parents, self.marcs)
	}
	files, err := self.host.Files(ctx, "dana/app", "main")
	if err != nil || files["hours.txt"] != "eight to seven\n" || files["prices.txt"] != "bread 3\n" {
		t.Errorf("main at the host holds %q: %v", files, err)
	}
	if pushed := self.pushed(from); !slices.Equal(pushed, []string{"dana/app refs/heads/main"}) {
		t.Errorf("the run pushed %q", pushed)
	}
	// the branch's own commits were a thread beside its uncommitted change, and the merge holds both
	self.nextSweep(ctx)
	awaitThrLeft(ctx, t, self.desk.app, "nothing open on "+thr10Hours, func(review *sidecar.ThreadReview) bool {
		row, _ := thr10Row(review, self.app, thr10Hours)
		return row == nil
	})
}

// Step 2: api merges pull requests, so the branch gets one, waits on Marc and closes when the host says it is merged.
func (self *thr10Work) openPull(ctx context.Context, t testing.TB) {
	t.Helper()
	row := self.await(ctx, self.api, thr10Limit)
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: row.Id}
	sheet := thrFinishSheet(t, self.desk.app, choice)
	if sheet.Plan == nil || len(sheet.Plan.Items) != 1 || sheet.Plan.Items[0].Practice != sidecar.ThreadFinishPull ||
		!slices.Contains(sheet.Lines, "Push "+thr10Limit+" to origin and open a pull request into main") {
		t.Fatalf("Finish on %s shows %+v", thr10Limit, sheet)
	}
	from, main := len(self.host.Pushes()), self.hostMain(ctx, "dana/api").Id
	thrFinishAsked(t, self.desk.app, choice, sheet)
	self.approveFinish(ctx, sheet.Plan.Items)
	reviewed := func(review *sidecar.ThreadReview) bool {
		return slices.ContainsFunc(review.Groups, func(group sidecar.ThreadReviewGroup) bool {
			return group.Kind == "others" && slices.ContainsFunc(group.Rows, func(held *sidecar.ThreadReviewRow) bool {
				return held.Id == row.Id && held.State == "finishing" && held.WaitsOn == "reviewer"
			})
		})
	}
	awaitThrLeft(ctx, t, self.desk.app, thr10Limit+" to wait on others", reviewed)
	self.inApi.awaitDone(ctx, t, thrSessionSteps(sheet.Plan.Items[0], true, nil, true))
	pulls, err := self.host.Pulls("dana/api")
	if err != nil || len(pulls) != 2 || !pulls[1].Open || pulls[1].Head != thr10Limit || pulls[1].Author != "dana" {
		t.Fatalf("the host has the pull requests %+v: %v", pulls, err)
	}
	if pushed := self.pushed(from); !slices.Equal(pushed, []string{"dana/api refs/heads/" + thr10Limit}) || self.hostMain(ctx, "dana/api").Id != main {
		t.Errorf("the run pushed %q, and main at the host is %s, not %s", pushed, self.hostMain(ctx, "dana/api").Id, main)
	}
	self.nextSweep(ctx)
	if review := thrLeftOf(t, self.desk.app); !reviewed(review) {
		t.Errorf("a pull request nobody merged reads\n%s", thrLeftText(review))
	}
	commit, err := self.host.MergePull(ctx, &computetest.FakeGitMergeArgs{Repository: "dana/api", Number: pulls[1].Number, Login: "marc", Method: computetest.FakeGitMergeCommit})
	if err != nil {
		t.Fatal(err)
	}
	self.nextSweep(ctx)
	review := awaitThrLeft(ctx, t, self.desk.app, thr10Limit+" merged at the host", func(review *sidecar.ThreadReview) bool {
		_, finished := thrFinished(review, row.Id)
		return finished
	})
	if closed, _ := thrFinished(review, row.Id); !strings.Contains(closed, commit[:7]) {
		t.Errorf("%s, merged as %s, closed as %q", thr10Limit, commit, closed)
	}
}

// Step 3: nothing says how notes merges, so the first Finish asks and the second does not.
func (self *thr10Work) askOnce(ctx context.Context, t testing.TB) {
	t.Helper()
	first := self.await(ctx, self.notes, thr10Recipe)
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: first.Id}
	if sheet := thrFinishSheet(t, self.desk.app, choice); sheet.Need != "practice" || sheet.Blocked != thr10Practice || sheet.Digest != "" {
		t.Fatalf("Finish on %s shows %+v", thr10Recipe, sheet)
	}
	choice.Practice = sidecar.ThreadFinishMerge
	for _, one := range []struct{ branch, id string }{{branch: thr10Recipe, id: first.Id}, {branch: thr10Walks, id: self.await(ctx, self.notes, thr10Walks).Id}} {
		choice.Id = one.id
		sheet := thrFinishSheet(t, self.desk.app, choice)
		if sheet.Need != "" || sheet.Plan == nil || len(sheet.Plan.Items) != 1 || sheet.Plan.Items[0].Practice != sidecar.ThreadFinishMerge {
			t.Fatalf("Finish on %s with %q picked shows %+v", one.branch, choice.Practice, sheet)
		}
		thrFinishAsked(t, self.desk.app, choice, sheet)
		self.approveFinish(ctx, sheet.Plan.Items)
		self.awaitFinished(ctx, one.id, "dana/notes", one.branch)
		self.inNotes.awaitDone(ctx, t, thrSessionSteps(sheet.Plan.Items[0], true, nil, true))
		// she picks nothing for the next one
		choice.Practice = ""
	}
}

// Step 4: two of app's tests fail on the next branch, so nothing of it reaches main and its row says so.
func (self *thr10Work) failChecks(ctx context.Context, t testing.TB) {
	t.Helper()
	tip := self.branch(ctx, self.app, thr10Broken, "", map[string]string{"closing.txt": "TODO the hour\n", "doors.txt": "TODO which door\n"})
	self.settle(ctx)
	row := self.await(ctx, self.app, thr10Broken)
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: row.Id}
	sheet := thrFinishSheet(t, self.desk.app, choice)
	from, main := len(self.host.Pushes()), self.hostMain(ctx, "dana/app").Id
	thrFinishAsked(t, self.desk.app, choice, sheet)
	self.approveFinish(ctx, sheet.Plan.Items)
	const failed = "tests fail: 2"
	open := func(review *sidecar.ThreadReview) bool {
		row, _ := thr10Row(review, self.app, thr10Broken)
		return row != nil && row.State == "open" && row.Next == failed
	}
	awaitThrLeft(ctx, t, self.desk.app, "the row that says what failed", open)
	self.inApp.awaitDone(ctx, t, []string{"start " + thr10Broken, "asked git switch " + thr10Broken, "check 2"})
	if shown := self.desk.mustRun(ctx, "threads"); !strings.Contains(shown, failed) {
		t.Errorf("ur threads leaves out %q:\n%s", failed, shown)
	}
	if held := self.hostMain(ctx, "dana/app").Id; held != main || self.run(ctx, self.app, "rev-parse", "main") != main || len(self.pushed(from)) != 0 ||
		self.run(ctx, self.app, "rev-parse", thr10Broken) != tip {
		t.Errorf("the failed run moved main to %s and pushed %q", held, self.pushed(from))
	}
	self.nextSweep(ctx)
	if review := thrLeftOf(t, self.desk.app); !open(review) {
		t.Errorf("after the next sweep the failed branch reads\n%s", thrLeftText(review))
	}
}

// The Also: what one of her own Harness's agents left in a repository on EVS waits on a branch of its run's, and a
// Finish there runs in the Harness of the laptop she finishes from.
func (self *thr10Work) onEvs(ctx context.Context, t testing.TB) {
	t.Helper()
	const (
		prompt = "Write down what to plant."
		plants = "Tulips along the wall.\n"
	)
	bound := userStoreCreateRepo(ctx, t, self.network, self.phone.app.GetEvs(), "garden")
	userStoreCatchUp(ctx, t, self.phone)
	repoId, err := sidecar.ParseId(bound.String())
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, self.World, self.network, repoId)
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	programs := t.TempDir()
	for _, name := range []string{"ur", "git-remote-ur"} {
		if err := os.Symlink(self.desk.cli.executable, filepath.Join(programs, name)); err != nil {
			t.Fatal(err)
		}
	}
	stock := newUserStoreGitDevice(ctx, t, self.desk.device, gitBinary, programs)
	remote := "ur://" + stock.label + "/id:" + bound.String()
	stock.run("clone", "--quiet", remote, stock.cloneDir)
	stock.mount(repoId, "Dana")
	started := stock.commit("beds.md", "Two beds.\n", "Start the garden")
	stock.git("push", "--quiet", "origin", "HEAD:refs/heads/main")

	agent := self.desk.newAgent(ctx, "gardener", sidecar.AgentToolWorkPlan, "read", "write", sidecar.HarnessToolGit)
	self.desk.script(userToolPlanned(t,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: prompt},
			ToolCalls: due6Calls(userToolScriptedCall(t, "clone", sidecar.HarnessToolGit, map[string]any{"args": []string{"clone", remote, "garden"}}))},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "clone"}, ToolCalls: due6Calls(dueWrite(t, "plants", "garden/plants.md", plants))},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "plants"}, Text: []string{"The list is in the garden's repository, not committed yet."}},
	)...)
	turn := self.desk.prompt(ctx, agent, prompt)
	for _, id := range []string{"clone", "plants"} {
		if call := turn.call(t, id); call.failed {
			t.Fatalf("the gardener's %s answered %s", id, call.text)
		}
	}
	if err := self.desk.view.Close(agent.Id().String()); err != nil {
		t.Fatalf("close the gardener in the app: %v", err)
	}
	var row *sidecar.ThreadReviewRow
	awaitThrLeft(ctx, t, self.desk.app, "the gardener's saved work", func(review *sidecar.ThreadReview) bool {
		row, _ = thrRow(t, review, "the saved work", func(row *sidecar.ThreadReviewRow) bool { return row.What == "workspace" && row.State == "open" })
		return row != nil
	})
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: row.Id}
	if sheet := thrFinishSheet(t, self.desk.app, choice); sheet.Need != "practice" || sheet.Blocked != thr10Practice {
		t.Fatalf("Finish on the gardener's work shows %+v", sheet)
	}
	choice.Practice = sidecar.ThreadFinishMerge
	sheet := thrFinishSheet(t, self.desk.app, choice)
	if sheet.Plan == nil || len(sheet.Plan.Items) != 1 || !slices.Contains(sheet.Lines, "Run on Harness on this device") {
		t.Fatalf("Finish on the gardener's work by a merge shows %+v", sheet)
	}
	thrFinishAsked(t, self.desk.app, choice, sheet)
	self.approveFinish(ctx, sheet.Plan.Items)
	review := awaitThrLeft(ctx, t, self.desk.app, "the gardener's work finished", func(review *sidecar.ThreadReview) bool {
		_, finished := thrFinished(review, row.Id)
		return finished
	})
	stock.git("fetch", "--quiet", "origin")
	merged := stock.git("rev-parse", "origin/main")
	if closed, _ := thrFinished(review, row.Id); !strings.Contains(closed, merged) || stock.git("rev-parse", "origin/main^1") != started ||
		stock.git("show", "origin/main:plants.md") != strings.TrimSpace(plants) {
		t.Errorf("the gardener's work closed as %q, and main on EVS is %s", closed, merged)
	}
}
