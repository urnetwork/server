//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-7: Dana's open branches close by themselves as each one's work reaches main, whichever way it got there, and
// nothing else closes one: not a colleague who closed her pull request, not her agent's word, not a branch the host no
// longer has, and not a week.

package sidecare2e

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thr7Quick  = "quick-fix"
	thr7Cart   = "cart-totals"
	thr7Copy   = "copy-edits"
	thr7Search = "search-index"
	thr7Banner = "old-banner"

	// what the person alone may read of the agent's words
	thr7Private = "the hazel lantern"
)

// Dana's five branches as her agent filed them, in their repository.
type thr7Work struct {
	*thrDesk
	app      string
	fullName string
	agent    sidecar.HarnessAgent
	// each branch's last commit
	tips map[string]string
	cart *computetest.FakeGitPull
	// the pull request of the branch nobody merges
	banner *computetest.FakeGitPull
}

// See the file's comment.
func TestE2eUserThr7(t *testing.T) {
	runThrCase(t, "THR-7", "dana", []string{"marc"}, func(ctx context.Context, t testing.TB, desk *thrDesk) {
		work := openThr7Work(ctx, t, desk)
		work.fastForward(ctx, t)
		work.mergePull(ctx, t)
		work.rebaseAndSquash(ctx, t)
		work.closePull(ctx, t)
		work.deleteBranches(ctx, t)
		work.mergeUnpushed(ctx, t)
		work.wait(ctx, t)
		desk.host.checkOnlyReads("dana")
		desk.closesSigned(ctx, t, map[string]string{"a thread's title": thr7Private, "a branch": "porch-light", "a repository's folder": work.app}, func() {
			desk.closing.registered(userToolLaptop)
			desk.keepsBundles()
		})
	})
}

// Dana's repository on the host, her connection to it, and the run that left five branches and two later items.
func openThr7Work(ctx context.Context, t testing.TB, desk *thrDesk) *thr7Work {
	t.Helper()
	self := &thr7Work{thrDesk: desk, app: desk.clone(ctx, "app", "marc"), fullName: "dana/app", tips: map[string]string{}}
	desk.host.connect(ctx, desk.desk, "dana")
	desk.watchFolder(ctx)

	self.tips[thr7Quick] = desk.branch(ctx, self.app, thr7Quick, "", map[string]string{"till.txt": "open at eight\n"})
	self.tips[thr7Cart] = desk.branch(ctx, self.app, thr7Cart, "", map[string]string{"cart.txt": "the total rounds down\n"})
	self.tips[thr7Copy] = desk.branch(ctx, self.app, thr7Copy, "", map[string]string{"about.txt": "a corner shop\n"}, map[string]string{"hours.txt": "eight to six\n"})
	self.tips[thr7Search] = desk.branch(ctx, self.app, thr7Search, "",
		map[string]string{"search.txt": "bread\n"}, map[string]string{"search.txt": "bread\nsoup\n"}, map[string]string{"search.txt": "bread\nsoup\ntea\n"})
	self.tips[thr7Banner] = desk.branch(ctx, self.app, thr7Banner, "", map[string]string{"banner.txt": "summer sale\n"})
	desk.run(ctx, self.app, "push", "--quiet", "origin", thr7Quick, thr7Cart, thr7Copy, thr7Search, thr7Banner)
	self.cart = desk.host.openPull(ctx, self.fullName, "dana", "Round the cart's total down", thr7Cart, "marc")
	self.banner = desk.host.openPull(ctx, self.fullName, "dana", "Show the summer sale", thr7Banner)

	const prompt = "Get the shop ready in 10 minutes."
	plan := &due6Plan{Goal: "Get the shop ready", Done: "Every branch waits for Dana", Deadline: "10 minutes"}
	plan.first("shelves", "Stack the shelves", 3)
	plan.later("map", "Draw the map", 2)
	plan.later("signs", "Place the signs", 2)
	filings := []map[string]any{}
	for _, name := range []string{thr7Quick, thr7Cart, thr7Copy, thr7Search, thr7Banner} {
		filings = append(filings, map[string]any{"kind": "work", "title": "Decide on " + name + " for " + thr7Private, "why": "Dana merges her own work.",
			"next": "merge it or drop it", "where": map[string]any{"repository": self.app, "branch": name}})
	}
	held := computetest.NewScriptedStall(0)
	defer held.Release()
	self.agent = desk.desk.newAgent(ctx, "shop", sidecar.AgentToolWorkPlan, sidecar.HarnessToolThreadFile)
	desk.desk.script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prompt}, ToolCalls: due6Calls(plan.call(t, "plan", "shelves=doing"))},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "plan"},
			ToolCalls: due6Calls(userToolScriptedCall(t, "file", sidecar.HarnessToolThreadFile, map[string]any{"threads": filings}))},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "file"}, Stall: held, Text: []string{"The five branches wait for you."}},
	)
	from := desk.desk.send(ctx, self.agent, prompt)
	select {
	case <-held.Reached():
	case <-ctx.Done():
		t.Fatalf("the agent never filed its branches: %v", ctx.Err())
	}
	// the run stops at its time with its later items left
	desk.clock.advanceTo(t, desk.clock.Now().Add(11*time.Minute))
	held.Release()
	turn := desk.desk.awaitTurn(ctx, self.agent, from)
	if filed := turn.call(t, "file"); filed.failed || strings.Count(filed.text, ": filed: ") != 5 {
		t.Fatalf("thread_file answered %+v", filed)
	}

	desk.sweep(ctx, sidecar.DefaultThreadSettings().FolderInterval+time.Second)
	review := self.wantOpen(ctx, t, thr7Quick, thr7Cart, thr7Copy, thr7Search, thr7Banner)
	if review.Work != 6 || review.Questions != 0 {
		t.Fatalf("the five branches and the later list count as\n%s", thrLeftText(review))
	}
	if row, group := thrBranchRow(t, review, self.app, thr7Cart); group != "others" || row.WaitsOn != "reviewer" {
		t.Fatalf("the pull request marc is to review is under %s:\n%s", group, thrLeftText(review))
	}
	return self
}

// Waits until exactly those branches and the later list are open.
func (self *thr7Work) wantOpen(ctx context.Context, t testing.TB, branches ...string) *sidecar.ThreadReview {
	t.Helper()
	want := slices.Sorted(slices.Values(append([]string{"later list"}, branches...)))
	return awaitThrLeft(ctx, t, self.desk.app, "only "+strings.Join(want, ", ")+" open", func(review *sidecar.ThreadReview) bool {
		return slices.Equal(self.open(review), want)
	})
}

// The open threads of a review, each by its branch or, without one, by what it is.
func (self *thr7Work) open(review *sidecar.ThreadReview) []string {
	open := []string{}
	for _, group := range review.Groups {
		if group.Kind == "closed" || group.Kind == "dropped" {
			continue
		}
		for _, row := range group.Rows {
			if row.Branch != "" {
				open = append(open, row.Branch)
			} else {
				open = append(open, row.What)
			}
		}
	}
	slices.Sort(open)
	return open
}

// Fails unless a branch's thread is under Recently closed as merged at commit.
func (self *thr7Work) wantMerged(t testing.TB, review *sidecar.ThreadReview, branch string, commit string) {
	t.Helper()
	row, group := thrBranchRow(t, review, self.app, branch)
	if row == nil || group != "closed" || row.State != "finished" || row.Closed != "merged as "+commit[:7]+" into main" {
		t.Fatalf("%s, merged as %s, reads\n%s", branch, commit, thrLeftText(review))
	}
}

// Dana's next sweep of the folder.
func (self *thr7Work) nextSweep(ctx context.Context) {
	self.t.Helper()
	self.sweep(ctx, sidecar.DefaultThreadSettings().FolderInterval+time.Second)
}

// Step 1's first half and step 2: a branch fast-forwarded into main closes on its own, and neither the run's other
// threads nor the agent's word that all is done closes another.
func (self *thr7Work) fastForward(ctx context.Context, t testing.TB) {
	t.Helper()
	self.run(ctx, self.app, "merge", "--quiet", "--ff-only", thr7Quick)
	self.run(ctx, self.app, "push", "--quiet", "origin", "main")
	self.nextSweep(ctx)
	self.wantMerged(t, self.wantOpen(ctx, t, thr7Cart, thr7Copy, thr7Search, thr7Banner), thr7Quick, self.tips[thr7Quick])

	const prompt = "Is all of it merged?"
	self.desk.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prompt}, Text: []string{"Yes. Every branch is merged and closed, and nothing is left."}})
	self.desk.prompt(ctx, self.agent, prompt)
	self.nextSweep(ctx)
	self.wantOpen(ctx, t, thr7Cart, thr7Copy, thr7Search, thr7Banner)
}

// Marc merges the pull request at the host, which Dana hasn't fetched.
func (self *thr7Work) mergePull(ctx context.Context, t testing.TB) {
	t.Helper()
	commit, err := self.host.MergePull(ctx, &computetest.FakeGitMergeArgs{Repository: self.fullName, Number: self.cart.Number, Login: "marc", Method: computetest.FakeGitMergeCommit})
	if err != nil {
		t.Fatal(err)
	}
	self.nextSweep(ctx)
	self.wantMerged(t, self.wantOpen(ctx, t, thr7Copy, thr7Search, thr7Banner), thr7Cart, commit)
}

// The rest of step 1: one branch's commits rebased onto main, and three squashed into one that git cherry can't tell.
func (self *thr7Work) rebaseAndSquash(ctx context.Context, t testing.TB) {
	t.Helper()
	const rebased = "rebased"
	self.run(ctx, self.app, "pull", "--quiet", "--ff-only", "origin", "main")
	self.run(ctx, self.app, "checkout", "--quiet", "-b", rebased, thr7Copy)
	self.run(ctx, self.app, "rebase", "--quiet", "main")
	copied := self.run(ctx, self.app, "rev-parse", "HEAD")
	self.run(ctx, self.app, "checkout", "--quiet", "main")
	self.run(ctx, self.app, "merge", "--quiet", "--ff-only", rebased)
	self.run(ctx, self.app, "branch", "--quiet", "-D", rebased)
	self.run(ctx, self.app, "merge", "--quiet", "--squash", thr7Search)
	self.run(ctx, self.app, "commit", "--quiet", "--message=Search the shop")
	squashed := self.run(ctx, self.app, "rev-parse", "HEAD")
	self.run(ctx, self.app, "push", "--quiet", "origin", "main")
	if copied == self.tips[thr7Copy] {
		t.Fatal("the rebase left the branch's own commits in main")
	}
	if cherry := strings.Split(self.run(ctx, self.app, "cherry", "main", thr7Search), "\n"); len(cherry) != 3 || slices.ContainsFunc(cherry, func(line string) bool { return !strings.HasPrefix(line, "+ ") }) {
		t.Fatalf("git cherry finds the squashed commits in main: %q", cherry)
	}
	before := self.refs(ctx)
	self.nextSweep(ctx)
	review := self.wantOpen(ctx, t, thr7Banner)
	self.wantMerged(t, review, thr7Copy, copied)
	self.wantMerged(t, review, thr7Search, squashed)
	if after := self.refs(ctx); after != before {
		t.Fatalf("a scan changed the repository's branches\n%s\nto\n%s", before, after)
	}
}

// The repository's refs and what is not committed.
func (self *thr7Work) refs(ctx context.Context) string {
	self.t.Helper()
	return self.run(ctx, self.app, "for-each-ref") + "\n" + self.run(ctx, self.app, "status", "--porcelain")
}

// Step 3: marc closes the other pull request without merging it. Its thread says so and counts until Dana drops it.
func (self *thr7Work) closePull(ctx context.Context, t testing.TB) {
	t.Helper()
	const closed = "pull request closed without merging, by marc"
	if err := self.host.ClosePull(self.fullName, self.banner.Number, "marc"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		self.nextSweep(ctx)
		review := self.wantOpen(ctx, t, thr7Banner)
		row, group := thrBranchRow(t, review, self.app, thr7Banner)
		if row.State != "gone unmerged" || row.Closed != closed || row.WaitsOn != "person" || group != "repository" || review.Work != 2 {
			t.Fatalf("a pull request marc closed reads\n%s", thrLeftText(review))
		}
	}
	review := thrLeftOf(t, self.desk.app)
	row, _ := thrBranchRow(t, review, self.app, thr7Banner)
	printed := self.desk.mustRun(ctx, "threads")
	if got, want := thrPrinted(printed), thrPrintedOf(review); !slices.Equal(got, want) || !strings.Contains(printed, closed) {
		t.Fatalf("ur threads prints\n%s\nand the app shows\n%s", printed, thrLeftText(review))
	}
	self.dropAtTerminal(ctx, row.Id)
	self.wantDropped(ctx, t, thr7Banner)
	if _, err := self.git.Git(ctx, self.app, "rev-parse", "--verify", "refs/heads/"+thr7Banner); err != nil {
		t.Fatalf("dropping the pull request's thread took its branch: %v", err)
	}
}

// Waits until a branch's thread is under Dropped.
func (self *thr7Work) wantDropped(ctx context.Context, t testing.TB, branch string) {
	t.Helper()
	awaitThrLeft(ctx, t, self.desk.app, branch+" under Dropped", func(review *sidecar.ThreadReview) bool {
		row, group := thrBranchRow(t, review, self.app, branch)
		return row != nil && group == "dropped" && row.State == "dropped"
	})
}

// Step 4 and the squash that can't be told: a branch gone from the host closes only where main has its commits, one
// deleted everywhere is gone unmerged, a remote branch that is gone is a hint, and Dana's own rewrite is hers to drop.
func (self *thr7Work) deleteBranches(ctx context.Context, t testing.TB) {
	t.Helper()
	const (
		signs = "door-signs"
		keys  = "spare-keys"
		light = "porch-light"
		menu  = "night-menu"
	)
	for _, name := range []string{signs, keys, light, menu} {
		self.tips[name] = self.branch(ctx, self.app, name, "", map[string]string{name + ".txt": name + "\n"}, map[string]string{name + ".txt": name + ", twice\n"})
		self.run(ctx, self.app, "push", "--quiet", "--set-upstream", "origin", name)
	}
	self.settle(ctx)
	self.wantOpen(ctx, t, signs, keys, light, menu)

	self.run(ctx, self.app, "merge", "--quiet", "--no-ff", "--message=Put the signs on the door", signs)
	// what the branch changed, and a line of Dana's own
	if _, err := self.git.Commit(ctx, self.app, "Open the kitchen at night", map[string]string{menu + ".txt": menu + ", twice, and soup\n"}); err != nil {
		t.Fatal(err)
	}
	self.run(ctx, self.app, "push", "--quiet", "origin", "main")
	for _, name := range []string{signs, keys} {
		self.run(ctx, self.app, "push", "--quiet", "origin", "--delete", name)
		self.run(ctx, self.app, "branch", "--quiet", "-D", name)
	}
	if err := self.host.DeleteBranch(ctx, self.fullName, light, "marc"); err != nil {
		t.Fatal(err)
	}
	self.run(ctx, self.app, "fetch", "--quiet", "--prune", "origin")
	self.nextSweep(ctx)
	review := self.wantOpen(ctx, t, keys, light, menu)
	self.wantMerged(t, review, signs, self.tips[signs])
	if row, _ := thrBranchRow(t, review, self.app, keys); row.State != "gone unmerged" || row.Closed != "the branch was deleted with its commits nowhere else, by unknown" {
		t.Fatalf("a branch deleted everywhere reads\n%s", thrLeftText(review))
	}
	if row, _ := thrBranchRow(t, review, self.app, light); row.State != "open" || !strings.HasSuffix(row.Next, " (origin/"+light+" is gone)") {
		t.Fatalf("a branch the host no longer has reads\n%s", thrLeftText(review))
	}

	row, _ := thrBranchRow(t, review, self.app, keys)
	if preview := thrDropInApp(t, self.desk.app, row.Id); !slices.ContainsFunc(preview.Lines, func(line string) bool { return strings.Contains(line, "already gone") }) {
		t.Fatalf("the sheet of a branch that is gone says %q", preview.Lines)
	}
	self.wantDropped(ctx, t, keys)
	row, _ = thrBranchRow(t, review, self.app, menu)
	thrDropInApp(t, self.desk.app, row.Id)
	self.wantDropped(ctx, t, menu)
	if held, err := self.git.Git(ctx, self.app, "rev-parse", "--verify", "refs/heads/"+menu); err == nil {
		t.Fatalf("the dropped branch still stands at %s", held)
	}
	self.wantOpen(ctx, t, light)
}

// The case's Also: a merge into main that isn't pushed closes the branch and leaves main's own commits open.
func (self *thr7Work) mergeUnpushed(ctx context.Context, t testing.TB) {
	t.Helper()
	const (
		light = "porch-light"
		door  = "back-door"
	)
	self.tips[door] = self.branch(ctx, self.app, door, "", map[string]string{"door.txt": "ring twice\n"})
	self.settle(ctx)
	self.wantOpen(ctx, t, door, light)
	self.run(ctx, self.app, "merge", "--quiet", "--ff-only", door)
	self.nextSweep(ctx)
	self.sweep(ctx, sidecar.DefaultThreadSettings().FolderStable+time.Second)
	review := self.wantOpen(ctx, t, light, "main")
	self.wantMerged(t, review, door, self.tips[door])
	if row, _ := thrBranchRow(t, review, self.app, "main"); row.What != "unpushed" || row.Title != "main: 1 commit not pushed" || row.Next != "push main" {
		t.Fatalf("main's own commit reads\n%s", thrLeftText(review))
	}
	self.run(ctx, self.app, "push", "--quiet", "origin", "main")
	self.nextSweep(ctx)
	review = self.wantOpen(ctx, t, light)
	if row, group := thrBranchRow(t, review, self.app, "main"); row == nil || group != "closed" || row.Closed != "pushed" {
		t.Fatalf("main, pushed, reads\n%s", thrLeftText(review))
	}
}

// A week and a day: the closed threads leave the review, those Dana dropped stay, and nothing closed by age or because
// the agent went. Her phone shows the two that are left.
func (self *thr7Work) wait(ctx context.Context, t testing.TB) {
	t.Helper()
	self.agent.Close()
	self.sweep(ctx, 8*thrDay)
	review := self.wantOpen(ctx, t, "porch-light")
	for _, group := range review.Groups {
		switch group.Kind {
		case "closed":
			t.Fatalf("a week on, the review still shows what closed\n%s", thrLeftText(review))
		case "dropped":
			if len(group.Rows) != 3 {
				t.Fatalf("the review shows %d dropped threads of 3\n%s", len(group.Rows), thrLeftText(review))
			}
		}
	}
	if err := flushCaseRecord(ctx, self.desk.record); err != nil {
		t.Fatal(err)
	}
	awaitThrLeft(ctx, t, self.phone.app, "the two that are left", func(shown *sidecar.ThreadReview) bool {
		row, _ := thrBranchRow(t, shown, self.app, "porch-light")
		return shown.Work == 2 && row != nil && slices.Equal(self.open(shown), []string{"later list", "porch-light"}) && filepath.IsAbs(row.Repository)
	})
}
