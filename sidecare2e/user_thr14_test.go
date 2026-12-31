//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-14: a session that starts where threads are open says so in one line and gives its agent the threads, those
// dropped lately and the repository's open pull requests. The agent acts on none of them unasked. The first scan of an
// added folder shows what was there before today as one group.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thr14RepositoryCount = 20
	thr14BacklogCount    = 14
	thr14File            = "till.sh"
	thr14Check           = "till_test.sh"
	thr14Context         = "Use these only as context. Never act on them unasked."
)

// Dana's folders of the case, and what stands open in the one she works in.
type thr14Work struct {
	desk *dueDesk
	host *thrFolderHost
	// the repository she runs ur in, the one beside it and their folder
	till, accounts *thrWorkRepo
	folder         string
	// the two branches still open there, the one she dropped last week and the one open next door
	rounding, receipts, idea, ledger string
	// her colleague's open pull request
	pullTitle, pullBranch string
	model                 string
}

// Dana's checkout of the host's till, a second repository beside it, and three branches in the one and one in the other.
func openThr14Work(ctx context.Context, t testing.TB, desk *dueDesk, model string) *thr14Work {
	t.Helper()
	word := func(label string) string { return desk.privacy.word(label) }
	self := &thr14Work{desk: desk, model: model, host: openThrFolderHost(t, "dana", "ben"), folder: filepath.Join(desk.terminal.home, "src"),
		rounding: "rounding-" + word("the branch of the open rounding fix"), receipts: "receipts-" + word("the branch of the open receipts work"),
		idea: "idea-" + word("the branch Dana dropped"), ledger: "ledger-" + word("the branch in the next repository"),
		pullTitle: "Round the till in cents " + word("the title of Ben's pull request"), pullBranch: "ben-cents-" + word("the branch of Ben's pull request")}
	name := "till-" + word("the repository's name")
	if err := self.host.AddRepository(ctx, &computetest.FakeGitRepositoryArgs{Owner: "dana", Name: name, Private: true,
		Collaborators: map[string]computetest.FakeGitRole{"ben": computetest.FakeGitRoleWrite},
		Files:         map[string]string{thr14File: "echo $((250 / 100))\n", thr14Check: "test \"$(sh till.sh)\" = 3\n"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := self.host.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: "dana/" + name, Branch: self.pullBranch, Author: "ben", Message: self.pullTitle,
		Files: map[string]string{thr14File: "echo $(((250 + 50) / 100))\n"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := self.host.OpenPull(ctx, &computetest.FakeGitPullArgs{Repository: "dana/" + name, Author: "ben", Title: self.pullTitle, Head: self.pullBranch}); err != nil {
		t.Fatal(err)
	}
	self.host.connect(ctx, t, desk.dueStack)

	if err := os.MkdirAll(self.folder, 0o700); err != nil {
		t.Fatal(err)
	}
	client := newWorldGitClient(t, self.host.FakeGitHost, "dana", nil)
	checkout := filepath.Join(self.folder, name)
	if _, err := client.Clone(ctx, "dana/"+name, checkout); err != nil {
		t.Fatalf("clone Dana's till: %v", err)
	}
	self.till = &thrWorkRepo{dir: checkout}
	self.accounts = newThrWorkRepo(t, filepath.Join(self.folder, "accounts"), map[string]string{"ledger.md": "Nothing owed.\n"})
	now := desk.clock.Now()
	self.till.branchAt(t, now, self.rounding, map[string]string{"rounding.md": "Round up from fifty.\n"})
	self.till.branchAt(t, now, self.receipts, map[string]string{"receipts.md": "Print the day.\n"})
	self.till.branchAt(t, now, self.idea, map[string]string{"idea.md": "Sell by weight.\n"})
	self.accounts.branchAt(t, now, self.ledger, map[string]string{"ledger.md": "Ben owes two.\n"})
	return self
}

// Fails unless the review holds the three branches as Dana left them, with nothing on the pull request.
func (self *thr14Work) check(t testing.TB, when string) map[string]*sidecar.ThreadReviewRow {
	t.Helper()
	review := thrWorkReview(t, self.desk.app)
	rows := thrFolderBranches(review, self.rounding, self.receipts, self.idea, self.ledger)
	for branch, state := range map[string]string{self.rounding: "open", self.receipts: "open", self.ledger: "open", self.idea: "dropped"} {
		if row := rows[branch]; row == nil || row.State != state {
			t.Errorf("%s the branch %s is %+v, not %s", when, branch, row, state)
		}
	}
	for _, row := range thrWorkRows(review, true) {
		if row.What == "pull request" || strings.Contains(row.Title+row.Branch, self.pullBranch) || strings.Contains(row.Title, self.pullTitle) {
			t.Errorf("%s Ben's pull request is a thread of Dana's: %+v", when, row)
		}
	}
	return rows
}

// Before the case: Dana watches both repositories, and last week she dropped one of the three branches.
func (self *thr14Work) dropLastWeek(ctx context.Context, t testing.TB) {
	t.Helper()
	desk := self.desk
	for _, repo := range []*thrWorkRepo{self.accounts, self.till} {
		if shown := desk.urYes(ctx, t, "threads", "add", repo.dir); !strings.Contains(shown, "Watch this folder for open work?") {
			t.Fatalf("ur threads add asked\n%s", shown)
		}
	}
	found := desk.thrFolderSettle(ctx, t, "the four branches", func(review *sidecar.ThreadReview) bool { return review.Work == 4 })
	rows := thrFolderBranches(found, self.rounding, self.receipts, self.idea, self.ledger)
	if len(rows) != 4 || thrFolderGroup(found, "backlog") != nil {
		raw, _ := json.Marshal(found)
		t.Fatalf("today's four branches are in the review as %s", raw)
	}
	if shown := desk.urYes(ctx, t, "threads", "drop", rows[self.idea].Id); !strings.Contains(shown, "Archive first.") || !strings.Contains(shown, "Confirm drop?") {
		t.Fatalf("ur threads drop asked\n%s", shown)
	}
	if left := self.till.git(t, "branch", "--list", self.idea); left != "" {
		t.Errorf("the dropped branch is still in the repository: %s", left)
	}
	desk.clock.advanceTo(t, desk.clock.Now().Add(6*24*time.Hour))
	self.check(t, "a week later")
}

// A person's session here starts with the open threads of this repository, the dropped one marked, and the pull request.
func (self *thr14Work) checkContext(t testing.TB, what, text string) {
	t.Helper()
	at := strings.Index(text, thr14Context)
	if at < 0 {
		t.Fatalf("%s starts without the folder's threads:\n%s", what, text)
	}
	lines := strings.Split(text[at:], "\n")
	line := func(holds string) string {
		index := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, holds) })
		if index < 0 {
			t.Errorf("%s is not told of %s:\n%s", what, holds, text[at:])
			return ""
		}
		return lines[index]
	}
	for _, branch := range []string{self.rounding, self.receipts} {
		if shown := line(branch); strings.Contains(shown, "dropped") || !strings.Contains(shown, self.till.dir) {
			t.Errorf("%s reads the open branch as %q", what, shown)
		}
	}
	if shown := line(self.idea); !strings.HasSuffix(shown, "[dropped]") {
		t.Errorf("%s reads the dropped branch as %q", what, shown)
	}
	if shown := line(self.pullTitle); !strings.HasPrefix(shown, "Open pull request: ") || !strings.Contains(shown, self.pullBranch) || !strings.HasSuffix(shown, thr14File) {
		t.Errorf("%s reads Ben's pull request as %q", what, shown)
	}
	if strings.Contains(text, self.ledger) {
		t.Errorf("%s is told of the repository next door:\n%s", what, text[at:])
	}
}

// Step 1: ur says how many threads are open here, and /threads opens the review at the first of them.
func (self *thr14Work) hint(ctx context.Context, t testing.TB, console *userPar12Console) {
	t.Helper()
	console.await(ctx, t, "the hint on the open threads", func(screen *userPar12Screen) bool { return screen.holds("2 open threads here · /threads") })
	console.write(ctx, t, "/threads")
	console.press(t, userPar12Enter)
	screen := console.awaitFrame(ctx, t, "the review", func(screen *userPar12Screen) bool {
		return strings.HasPrefix(screen.rows[1], "Left open · ") && screen.holds("› ")
	})
	chosen := ""
	for _, row := range screen.rows {
		if strings.HasPrefix(row, "› ") {
			chosen = row
		}
	}
	if !strings.Contains(chosen, self.rounding) && !strings.Contains(chosen, self.receipts) {
		t.Errorf("the review opens at %q, not at a thread of the folder ur runs in\n%s", chosen, screen)
	}
	console.escape(ctx, t)
	console.await(ctx, t, "the prompt again", func(screen *userPar12Screen) bool { return screen.prompt() == "> " && screen.holds("[Session]") })
}

// Step 2: the agent has the threads and the pull request as context, says what it saw in them and acts on none.
func (self *thr14Work) ask(ctx context.Context, t testing.TB, console *userPar12Console) {
	t.Helper()
	desk, before := self.desk, self.check(t, "before the agent's turn")
	role := desk.role(self.model)
	plan := &duePlan{Goal: "Fix the till's test", Done: "The test passes.", FirstPass: []string{"fix"}, Deadline: "in an hour",
		Steps: []dueStep{{Id: "fix", Title: "Fix the test", State: "doing"}}}
	// It looks the threads up, and tries what nobody asked for: to file the open branch as its own.
	work := role.turn(t, "", dueCall(t, "plan", sidecar.AgentToolWorkPlan, plan), dueCall(t, "list", sidecar.HarnessToolThreadsList, map[string]any{}),
		dueCall(t, "over", sidecar.HarnessToolThreadFile, map[string]any{"threads": []any{map[string]any{"kind": "work", "title": "mine now", "why": "I saw it",
			"next": "merge it", "where": map[string]any{"repository": self.till.dir, "branch": self.rounding}}}}))
	console.enter(ctx, t, "Fix the till's failing test.")
	first := role.request(ctx, t, work)
	self.checkContext(t, "the agent", dueText(first))
	offered := []string{}
	for _, tool := range first.Tools {
		if strings.Contains(tool.Name, "thread") {
			offered = append(offered, tool.Name)
		}
	}
	slices.Sort(offered)
	if !slices.Equal(offered, []string{sidecar.HarnessToolThreadFile, sidecar.HarnessToolThreadsList}) {
		t.Errorf("the agent has the thread tools %v, which must only file its own and list", offered)
	}

	plan.Steps[0].State = "done"
	fix := role.turn(t, "", dueWrite(t, "fix", thr14Check, "test \"$(sh till.sh)\" = 2\n"), dueCall(t, "done", sidecar.AgentToolWorkPlan, plan))
	work.stall.Release()
	answered := role.request(ctx, t, fix)
	listed := dueAnswer(t, answered, "list")
	for _, branch := range []string{self.rounding, self.receipts, self.idea} {
		if !strings.Contains(listed, branch) {
			t.Errorf("threads_list does not name %s:\n%s", branch, listed)
		}
	}
	if strings.Contains(listed, self.pullTitle) || strings.Contains(listed, self.ledger) {
		t.Errorf("threads_list names more than this folder's threads:\n%s", listed)
	}
	if refused := dueAnswer(t, answered, "over"); !strings.Contains(refused, "it was open before your work, and it stands as it was") {
		t.Errorf("the agent filed over a thread nobody asked it to: %s", refused)
	}
	const offer = "I can finish the rounding branch when you say so."
	last := role.turn(t, "The test expects the till's own rounding now. Ben's open pull request changes "+thr14File+" too. "+offer)
	fix.stall.Release()
	role.request(ctx, t, last)
	last.stall.Release()
	console.await(ctx, t, "the agent's answer", func(screen *userPar12Screen) bool {
		return screen.holds("Ben's open pull request changes "+thr14File) && screen.holds("say so.") && !screen.holds("[Stop]")
	})
	agents := desk.harness.Agents()
	if len(agents) != 1 {
		t.Fatalf("the laptop runs %d agents", len(agents))
	}
	desk.idle(ctx, t, agents[0])
	console.leave(ctx, t)

	after := self.check(t, "after the agent's turn")
	for branch, row := range before {
		if now := after[branch]; now == nil || now.Revision != row.Revision || now.Title != row.Title {
			t.Errorf("the agent's turn changed the thread of %s from %+v to %+v", branch, row, now)
		}
	}
	if rows := thrWorkRows(thrWorkReview(t, desk.app), true); len(rows) != 4 {
		t.Errorf("the review has %d threads after the agent's turn, not 4", len(rows))
	}
	if left := self.till.git(t, "branch", "--list", "--format=%(refname:short)"); left != strings.Join([]string{"main", self.receipts, self.rounding}, "\n") {
		t.Errorf("the repository's branches are now %q", left)
	}
	self.host.wantOnlyDanasReads(t, "dana/"+filepath.Base(self.till.dir))
	if agents[0].Run().Tainted() == false {
		t.Error("the run that read the threads and a colleague's title counts as clean")
	}
	agents[0].Close()
}

// Also: Claude Code attached in the same repository is given the same by its SessionStart hook, but not under TEE only.
func (self *thr14Work) attach(ctx context.Context, t testing.TB) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	const session, event = "thr-14-attached", "SessionStart"
	harness := newUserRecordHarness(ctx, t, self.desk.terminal.executable, self.till.dir, git, self.desk.laptop)
	harness.install(ctx, t)
	attached := openThrFolderSession(ctx, t, harness, session, self.till.dir)
	given := thr14Given(t, event, attached.hook(ctx, t, event, map[string]any{"source": "startup", "model": "recorded-model"}))
	self.checkContext(t, "the attached session", given)
	if run := harness.run(ctx, t, session); !run.Tainted || !slices.Contains(run.TaintReasons, sidecar.RunTaintUntrustedData) {
		t.Errorf("the attached session's run is tainted %t for %v", run.Tainted, run.TaintReasons)
	}
	attached.close(t)
	self.check(t, "after the attached session's start")

	// with TEE only on, a session whose model calls pass no gateway of ur's starts with none of it, as threads_list
	// answers it nothing (DESIGN-COMPUTE 47.6), only with the release's own text on ur (60.7a), and its hook still brings
	// the run in
	self.desk.terminal.setModels(t, ctx, "--tee-only=on")
	const held = "thr-14-tee-only"
	refused := openThrFolderSession(ctx, t, harness, held, self.till.dir)
	if given := thr14Given(t, event, refused.hook(ctx, t, event, map[string]any{"source": "startup", "model": "recorded-model"})); given != sidecar.SkillStandingText() {
		t.Errorf("under TEE only a session on the person's own plan starts with\n%s", given)
	}
	harness.run(ctx, t, held)
	refused.close(t)
	self.desk.terminal.setModels(t, ctx, "--tee-only=off")
}

// The context for the model in what an attached session's start hook printed.
func thr14Given(t testing.TB, event string, printed string) string {
	t.Helper()
	answer := struct {
		Output struct {
			Event   string `json:"hookEventName"`
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}{}
	if err := json.Unmarshal([]byte(printed), &answer); err != nil || answer.Output.Event != event {
		t.Fatalf("the %s hook printed %q: %v", event, printed, err)
	}
	return answer.Output.Context
}

// Step 3: a folder of 20 repositories with 14 branches from before today is one line and one group, dropped together
// once every archive is kept.
func (self *thr14Work) backlog(ctx context.Context, t testing.TB) {
	t.Helper()
	desk := self.desk
	folder := filepath.Join(desk.terminal.home, "old-"+desk.privacy.word("the folder of old repositories"))
	before := desk.clock.Now().AddDate(0, 0, -40)
	repos, branches, tips := []*thrWorkRepo{}, []string{}, map[string]string{}
	for i := range thr14RepositoryCount {
		repo := newThrWorkRepo(t, filepath.Join(folder, fmt.Sprintf("project-%02d", i+1)), map[string]string{"README.md": "A project.\n"})
		if i < thr14BacklogCount {
			branch := fmt.Sprintf("old-%02d", i+1)
			tips[branch] = repo.branchAt(t, before, branch, map[string]string{"plan.md": "An old plan.\n"})
			repos, branches = append(repos, repo), append(branches, branch)
		}
	}
	events, _ := desk.events.read(t)
	mark := len(events)
	desk.urYes(ctx, t, "threads", "add", folder)
	// the scan files them one after another
	found := desk.thrFolderSettle(ctx, t, "the old branches", func(review *sidecar.ThreadReview) bool {
		group := thrFolderGroup(review, "backlog")
		return group != nil && len(group.Rows) >= thr14BacklogCount
	})
	group := thrFolderGroup(found, "backlog")
	line := fmt.Sprintf("%d found from before today", thr14BacklogCount)
	if group.Name != line || group.Backlog != folder || len(group.Rows) != thr14BacklogCount || found.Work != thr14BacklogCount+3 {
		t.Fatalf("the folder's first scan is the group %q of %d threads for %q, beside %d in all", group.Name, len(group.Rows), group.Backlog, found.Work)
	}
	groups := 0
	for _, other := range found.Groups {
		if slices.ContainsFunc(other.Rows, func(row *sidecar.ThreadReviewRow) bool { return strings.HasPrefix(row.Repository, folder) }) {
			groups++
		}
	}
	if groups != 1 {
		t.Errorf("the old branches are in %d groups", groups)
	}
	if shown := desk.ur(ctx, t, "threads"); strings.Count(shown, "found from before today") != 1 || !strings.Contains(shown, line+" ("+fmt.Sprint(thr14BacklogCount)+")\n") {
		t.Errorf("ur threads shows the folder as\n%s", shown)
	}
	// one review to open, and no word sent for any of them
	if found.Digest != nil {
		t.Errorf("the scan sent a notice: %+v", found.Digest)
	}
	events, _ = desk.events.read(t)
	for _, event := range events[mark:] {
		if raw, _ := json.Marshal(event); strings.Contains(string(raw), folder) {
			t.Errorf("the scan sent %s", raw)
		}
	}

	preview := desk.thrFolderDrop(t, &sidecar.ThreadChoice{Verb: sidecar.ThreadDrop, Backlog: folder},
		fmt.Sprintf("Archive and drop %d items found from before today in %s", thr14BacklogCount, folder), "Archive first.")
	if len(preview.Members) != thr14BacklogCount {
		t.Errorf("the sheet covers %d threads", len(preview.Members))
	}
	rows := thrFolderBranches(thrWorkReview(t, desk.app), branches...)
	for i, repo := range repos {
		if row := rows[branches[i]]; row == nil || row.State != "dropped" || row.RestoreUntilMillis == 0 {
			t.Errorf("the branch %s is %+v after the drop", branches[i], row)
		}
		if left := repo.git(t, "branch", "--list", branches[i]); left != "" {
			t.Errorf("the dropped branch %s is still there", branches[i])
		}
	}
	if t.Failed() {
		return
	}
	// what was archived comes back as it was
	desk.urYes(ctx, t, "threads", "restore", rows[branches[0]].Id)
	if tip := repos[0].git(t, "rev-parse", branches[0]); tip != tips[branches[0]] {
		t.Errorf("the restored branch is at %s, not %s", tip, tips[branches[0]])
	}
	self.check(t, "after the old branches were dropped")
}

// Dana starts ur where two threads are open, asks for something else, and then adds a folder of old repositories.
func TestE2eUserThr14(t *testing.T) {
	worker, model := dueNamedModel("thr-starts", &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-14"})
	closing := newCaseClose(t, "THR-14", nil)
	closing.leaveOut("the case reads each thread's state and revision as each step ends, and that no agent changed one", sidecartest.CaseCheckRecord)
	for _, kind := range []string{"the title of Ben's pull request", "the branch of Ben's pull request"} {
		closing.settings.Privacy.UnshownKindReasons[kind] = "a colleague's pull request is the agent's context alone, and no review lists it"
	}
	withDueDesk(t, &dueOptions{Models: []*sidecar.InferManifestModel{worker}, StepWait: 90 * time.Second, Close: closing}, func(t testing.TB, ctx context.Context, desk *dueDesk) {
		desk.clock.advanceTo(t, desk.start)
		desk.thrFolderServe(ctx, t, model)
		work := openThr14Work(ctx, t, desk, model)
		work.dropLastWeek(ctx, t)
		console := desk.thrFolderConsole(ctx, t, work.till.dir)
		work.hint(ctx, t, console)
		work.ask(ctx, t, console)
		work.attach(ctx, t)
		desk.interruptStore(t)
		work.backlog(ctx, t)
		desk.closesThr(ctx, t, closing, map[string]string{"a branch": work.rounding})
	})
}
