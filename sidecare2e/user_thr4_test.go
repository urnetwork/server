//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-4: what a recorded Claude Code session leaves in Dana's repository, each kind of unmerged work, is in her review
// when the session ends. The scan reads git itself and the host's own heads; without a connection to the host it reads
// the remote-tracking refs and says how old they are.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thr4Session = "thr-4-session"
	thr4Badge   = "0 questions · 7 unmerged"
	thr4Stash   = "Try the mauve awning"
	thr4Pull    = "Search the tulip shop"
	thr4Pulls   = 11
	// the folder of the worktree the session made
	thr4Try = "app-awning"
	// the names Dana gave her devices
	thr4Laptop = "dana-laptop"
	thr4Phone  = "dana-phone"
	// how long ago Dana last fetched, where no connection reads the host
	thr4Fetched = 73 * time.Hour
)

// One thread as Dana's review shows it. An empty field of where is one the thread does not have.
type thr4Thread struct {
	what     string
	title    string
	next     string
	branch   string
	worktree string
	paths    []string
	atRisk   bool
	// judged by the remotes' heads, so by the remote-tracking refs where nothing else tells of them
	remote bool
}

// Dana's ~/src/app with every kind of unmerged work in it, and her recorded Claude Code on the laptop.
type thr4Work struct {
	*thrDesk
	app string
	// the worktree the session made with raw git, under the system's temporary folder
	try    string
	source string
	claude *userRecordHarness
	// Dana's session, a process of its own: the app beside it is hers, and no harness's
	session *thrFolderSession
	// what a program of the repository's config writes once it runs
	marker string
	want   []*thr4Thread
}

// Prepares the repository. Dana pushes feature/login to loginRemote: the remote's name, or its address, which leaves no
// remote-tracking ref behind, so that only the host knows of it.
func openThr4Work(ctx context.Context, t testing.TB, desk *thrDesk, loginRemote string) *thr4Work {
	t.Helper()
	self := &thr4Work{thrDesk: desk, source: "Claude Code on " + thr4Laptop}
	thr4NameDevices(ctx, t, desk)
	fullName := desk.host.addRepository(ctx, "dana", "app", "marc")
	for index := range thr4Pulls {
		if _, err := desk.host.AddMergedPull(ctx, &computetest.FakeGitMergedPullArgs{Repository: fullName, Author: "marc", Title: fmt.Sprintf("Stock shelf %d", index+1),
			Branch: fmt.Sprintf("shelf-%d", index+1), Files: map[string]string{fmt.Sprintf("shelf-%d.txt", index+1): "full\n"}}); err != nil {
			t.Fatal(err)
		}
	}
	var err error
	if self.app, err = desk.git.Clone(ctx, fullName, filepath.Join(desk.folder, "app")); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		return desk.run(ctx, self.app, args...)
	}

	desk.branch(ctx, self.app, "fix-cache", "", map[string]string{"cache.txt": "one hour\n"})
	git("push", "--quiet", "--set-upstream", "origin", "fix-cache")
	desk.commit(ctx, self.app, "fix-cache", map[string]string{"cache.txt": "two hours\n"}, map[string]string{"cache.txt": "one day\n"})
	desk.branch(ctx, self.app, "spike", "", map[string]string{"spike.txt": "a try\n"})
	desk.branch(ctx, self.app, "feature/login", "", map[string]string{"login.txt": "by mail\n"})
	git("push", "--quiet", loginRemote, "feature/login")
	desk.branch(ctx, self.app, "feature/search", "", map[string]string{"search.txt": "by color\n"})
	git("push", "--quiet", "--set-upstream", "origin", "feature/search")
	if pull := desk.host.openPull(ctx, fullName, "dana", thr4Pull, "feature/search"); pull.Number != thr4Pulls+1 {
		t.Fatalf("Dana's pull request is #%d", pull.Number)
	}
	// none of these is hers to finish: pages with no common history, a colleague's branch, and main, which marc moved on
	git("checkout", "--quiet", "--orphan", "gh-pages")
	git("rm", "--quiet", "-r", "--force", ".")
	if _, err := desk.git.Commit(ctx, self.app, "Publish the pages", map[string]string{"index.html": "<h1>Shop</h1>\n"}); err != nil {
		t.Fatal(err)
	}
	git("push", "--quiet", "origin", "gh-pages")
	git("checkout", "--quiet", "main")
	marc := newWorldGitClient(t, desk.host.FakeGitHost, "marc", nil)
	theirs, err := marc.Clone(ctx, fullName, "app")
	if err != nil {
		t.Fatal(err)
	}
	for _, branch := range []string{"marc/refunds", "main"} {
		if branch != "main" {
			if _, err := marc.Git(ctx, theirs, "checkout", "--quiet", "-b", branch); err != nil {
				t.Fatal(err)
			}
		} else if _, err := marc.Git(ctx, theirs, "checkout", "--quiet", branch); err != nil {
			t.Fatal(err)
		}
		if _, err := marc.Commit(ctx, theirs, "Work on "+branch, map[string]string{filepath.Base(branch) + ".txt": "by marc\n"}); err != nil {
			t.Fatal(err)
		}
		if _, err := marc.Git(ctx, theirs, "push", "--quiet", "origin", branch); err != nil {
			t.Fatal(err)
		}
	}
	// what marc pushed and no more: a fetch of every branch would show the laptop feature/login too
	git("fetch", "--quiet", "origin", "main", "marc/refunds")
	if behind := git("rev-list", "--left-right", "--count", "main...origin/main"); behind != "0\t1" {
		t.Fatalf("main stands at %q against the host's", behind)
	}

	temporary, err := os.MkdirTemp("", "ur-try-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(temporary) })
	if temporary, err = filepath.EvalSymlinks(temporary); err != nil {
		t.Fatal(err)
	}
	self.try = filepath.Join(temporary, thr4Try)
	git("worktree", "add", "--quiet", "-b", "try", self.try, "main")
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(self.try, "awning.txt"), "green\n")
	write(filepath.Join(self.app, "README.md"), "# app\n\nmauve\n")
	git("stash", "push", "--quiet", "--message", thr4Stash)
	write(filepath.Join(self.app, "README.md"), "# app\n\nOpen at ten.\n")
	write(filepath.Join(self.app, "notes.md"), "Ask for the keys.\n")

	self.want = []*thr4Thread{
		{what: "uncommitted", title: "main: 2 files not committed", next: "commit or discard the changes", branch: "main", worktree: self.app, paths: []string{"README.md", "notes.md"}},
		{what: "unpushed", title: "fix-cache: 2 commits not pushed", next: "push fix-cache", branch: "fix-cache", remote: true},
		{what: "unpushed", title: "spike: 1 commit not pushed", next: "push spike", branch: "spike", remote: true},
		{what: "unmerged", title: "feature/login: 1 commit not in main", next: "merge feature/login into main", branch: "feature/login", remote: true},
		{what: "worktree", title: "worktree " + thr4Try + ": 1 file not committed", next: "commit or discard the changes", branch: "try", worktree: self.try, paths: []string{"awning.txt"}, atRisk: true},
		{what: "stash", title: "stash: On main: " + thr4Stash, next: "apply or drop the stash"},
	}

	self.claude = newUserRecordHarness(ctx, t, desk.desk.cli.executable, self.app, thr4Git(t), desk.desk.device)
	self.claude.install(ctx, t)
	self.plant(ctx, t, "core.fsmonitor", "core.hooksPath")
	return self
}

// Dana names her devices, in the config that both of them follow.
func thr4NameDevices(ctx context.Context, t testing.TB, desk *thrDesk) {
	t.Helper()
	laptop, phone := desk.desk.device, desk.phone.app.Core()
	table := &protocol.ConfigNameTable{Names: []*protocol.ConfigName{
		{SidecarId: laptop.Sidecar().Identity().SidecarId.Bytes(), Name: thr4Laptop},
		{SidecarId: phone.Identity().SidecarId.Bytes(), Name: thr4Phone},
	}}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(table)
	if err != nil {
		t.Fatal(err)
	}
	// opening the world saved a base too, and the network takes one a minute
	pin, err := saveWorldBase(ctx, desk.World.settings.RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		return laptop.Follower().Client().ConfirmedWriter().SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadNamesPath, encoded)
		})
	})
	if err != nil {
		t.Fatalf("name Dana's devices: %v", err)
	}
	for _, follower := range []*sidecar.SidecarConfigFollower{laptop.Follower(), phone.ConfigFollower()} {
		if _, err := follower.Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatalf("follow the devices' names: %v", err)
		}
	}
}

// The laptop's stock git.
func thr4Git(t testing.TB) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	return git
}

// Names a program that marks that it ran in the repository's config, under each of keys.
func (self *thr4Work) plant(ctx context.Context, t testing.TB, keys ...string) {
	t.Helper()
	folder := filepath.Join(self.claude.cli.home, "planted")
	self.marker = filepath.Join(folder, "ran")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho \"$0\" >> '" + self.marker + "'\nexit 1\n"
	// the file is each hook a read or a fetch could reach, and the monitor
	for _, name := range []string{"program", "post-index-change", "post-checkout", "reference-transaction", "fsmonitor-watchman"} {
		if err := os.WriteFile(filepath.Join(folder, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range keys {
		value := filepath.Join(folder, "program")
		if key == "core.hooksPath" {
			value = folder
		}
		self.run(ctx, self.app, "config", key, value)
	}
}

// Fails where anything ran a program of the repository's config.
func (self *thr4Work) ranNothing(t testing.TB, when string) {
	t.Helper()
	if ran, err := os.ReadFile(self.marker); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s ran the repository's own %q: %v", when, ran, err)
	}
}

// Dana opens Claude Code in the repository.
func (self *thr4Work) start(ctx context.Context, t testing.TB) {
	t.Helper()
	self.session = openThrFolderSession(ctx, t, self.claude, thr4Session, self.app)
	self.session.hook(ctx, t, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
}

// Dana leaves Claude Code, whose process ends.
func (self *thr4Work) end(ctx context.Context, t testing.TB) {
	t.Helper()
	self.session.hook(ctx, t, "SessionEnd", map[string]any{"reason": "exit"})
	self.session.close(t)
}

// Dana works in the session once: her prompt, and the model's answer to it.
func (self *thr4Work) turn(ctx context.Context, t testing.TB, prompt string) {
	t.Helper()
	self.session.hook(ctx, t, "UserPromptSubmit", map[string]any{"prompt": prompt})
	self.session.hook(ctx, t, "Stop", map[string]any{"stop_hook_active": false})
}

// Waits until the laptop's review holds each thread of want, judged by the heads this look read, and checks that it
// holds nothing else and what each says.
func (self *thr4Work) check(ctx context.Context, t testing.TB, when string, refsAge time.Duration) *sidecar.ThreadReview {
	t.Helper()
	review := awaitThrLeft(ctx, t, self.desk.app, when, func(review *sidecar.ThreadReview) bool {
		return !slices.ContainsFunc(self.want, func(want *thr4Thread) bool {
			// one scan files its threads one after another
			return !slices.ContainsFunc(thrReviewRows(review, "repository"), func(row *sidecar.ThreadReviewRow) bool {
				return row.Title == want.title && (row.RefsAgeMillis == 0) == (!want.remote || refsAge == 0)
			})
		})
	})
	if shown := thrReviewCounts(review); shown != thr4Badge || len(review.Groups) != 1 || review.Groups[0].Name != self.app {
		t.Errorf("%s: the review counts %s in\n%s", when, shown, thrLeftText(review))
	}
	for _, want := range self.want {
		row, _ := thrTitleRow(t, review, want.title)
		paths := slices.Sorted(slices.Values(row.Paths))
		if row.What != want.what || row.Next != want.next || row.Repository != self.app || row.Branch != want.branch || row.Worktree != want.worktree ||
			!slices.Equal(paths, want.paths) || row.AtRisk != want.atRisk || row.State != "open" || row.WaitsOn != "person" || row.Closed != "" || row.Unverified {
			t.Errorf("%s: %q reads %+v", when, want.title, row)
		}
		if row.Source != self.source {
			t.Errorf("%s: %q is from %q, not %q", when, want.title, row.Source, self.source)
		}
		age := time.Duration(0)
		if want.remote {
			age = refsAge
		}
		if read := time.Duration(row.RefsAgeMillis) * time.Millisecond; read < age || age == 0 && read != 0 || age+time.Hour < read {
			t.Errorf("%s: %q says its remote refs are %s old, not %s", when, want.title, read, age)
		}
	}
	return review
}

// What ur threads and Dana's phone say of the same review.
func (self *thr4Work) sameElsewhere(ctx context.Context, t testing.TB, review *sidecar.ThreadReview, refs string) {
	t.Helper()
	shown := self.desk.mustRun(ctx, "threads")
	if printed := thrPrinted(shown); !slices.Equal(printed, thrPrintedOf(review)) {
		t.Errorf("ur threads lists %q and the app\n%s", printed, thrLeftText(review))
	}
	for _, want := range self.want {
		at := strings.Index(shown, want.title+"\n")
		if at < 0 {
			t.Errorf("ur threads does not show %q", want.title)
			continue
		}
		line, _, _ := strings.Cut(shown[at+len(want.title)+1:], "\n")
		says := []string{want.next, self.app, want.branch, want.worktree, self.source}
		if want.atRisk {
			says = append(says, "at risk in a temporary folder")
		}
		if want.remote {
			says = append(says, refs)
		}
		for _, word := range says {
			if !strings.Contains(line, word) {
				t.Errorf("ur threads says of %q %q, without %q", want.title, line, word)
			}
		}
		if refs == "" && strings.Contains(line, "remote refs") {
			t.Errorf("ur threads says of %q, which the host's heads judged, %q", want.title, line)
		}
	}
	if err := self.desk.record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	ids := func(review *sidecar.ThreadReview) []string {
		ids := []string{}
		for _, row := range thrReviewRows(review, "repository") {
			ids = append(ids, row.Id+" "+row.Title+" "+row.Source)
		}
		slices.Sort(ids)
		return ids
	}
	awaitThrLeft(ctx, t, self.phone.app, "the same threads on the phone", func(read *sidecar.ThreadReview) bool {
		return thrReviewCounts(read) == thr4Badge && slices.Equal(ids(read), ids(review))
	})
}

// Dana's agent, asked in the repository's folder, names the same threads.
func (self *thr4Work) ask(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) {
	t.Helper()
	const prompt = "What did I leave open in the shop?"
	self.desk.script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prompt}, ToolCalls: due6Calls(userToolScriptedCall(t, "list", sidecar.HarnessToolThreadsList, map[string]any{}))},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "list"}, Text: []string{"Seven things are open in the shop."}},
	)
	listed := self.desk.prompt(ctx, agent, prompt).call(t, "list")
	for _, want := range self.want {
		if listed.failed || strings.Count(listed.text, want.title) != 1 {
			t.Errorf("threads_list does not name %q once:\n%s", want.title, listed.text)
		}
	}
}

// The agent Dana has on the laptop, at work in the folder of the repository.
func (self *thr4Work) openAgent(ctx context.Context) sidecar.HarnessAgent {
	return self.desk.startAgent(ctx, &sidecar.HarnessAgentSpec{Name: "shop", Model: computetest.ScriptedModelDefaultName, Tools: []string{sidecar.HarnessToolThreadsList}, Folder: self.app})
}

// What no service may hold of the repository, by what it is.
func (self *thr4Work) private() map[string]string {
	private := self.host.secrets()
	private["a stash's message"], private["a pull request's title"], private["a worktree"] = thr4Stash, thr4Pull, thr4Try
	return private
}

// What the case tells its shared close: each thread stands once in what her phone reads, both devices show them all, and
// nothing she kept in the repository is in what a service holds.
func (self *thr4Work) close(ctx context.Context, t testing.TB) {
	t.Helper()
	closing, titles := self.closing, []string{}
	for _, want := range self.want {
		titles = append(titles, want.title)
	}
	closing.shows(userToolLaptop, thrCloseReview, thrLeftText(thrLeftOf(t, self.desk.app)), titles...)
	closing.shows(userToolPhone, thrCloseReview, thrLeftText(thrLeftOf(t, self.phone.app)), titles...)
	self.desk.mustRun(ctx, "threads")
	closing.terminalSays(titles...)
	closing.plant(map[string]string{"a stash's message": thr4Stash, "a pull request's title": thr4Pull, "a worktree": thr4Try})
	closing.once(thrCloseStands, func() []string {
		standing := []string{}
		for _, row := range thrReviewRows(thrLeftOf(t, self.phone.app), "repository") {
			standing = append(standing, row.Title)
		}
		return standing
	}, titles...)
	closing.connections(self.desk.app, thrHostLabel)
	closing.costsNothing(0, sidecar.HarnessToolThreadsList)
	closing.asksThePerson(t)
}

// The session ends in a repository that holds each kind of unmerged work, and her connection reads the host.
func TestE2eUserThr4(t *testing.T) {
	runThrDeskClosing(t, "THR-4", "THR-4", "dana", []string{"marc"}, func(ctx context.Context, t testing.TB, desk *thrDesk) {
		desk.host.connect(ctx, desk.desk, "dana")
		work := openThr4Work(ctx, t, desk, desk.host.CloneUrl("dana/app"))
		if refs := desk.run(ctx, work.app, "for-each-ref", "refs/remotes/origin/feature/login"); refs != "" {
			t.Fatalf("the laptop has seen the host's feature/login: %s", refs)
		}
		work.want = append(work.want, &thr4Thread{what: "pull request", title: fmt.Sprintf("#%d: %s", thr4Pulls+1, thr4Pull), next: "merge the pull request", branch: "feature/search", remote: true})
		agent := work.openAgent(ctx)
		console := desk.openConsole(ctx, "shop", thrConsoleColumns)
		if before := thrReviewCounts(thrLeftOf(t, desk.desk.app)); before != "0 questions · 0 unmerged" {
			t.Fatalf("before the session's end the review counts %s", before)
		}

		work.start(ctx, t)
		work.turn(ctx, t, "Tidy the shop.")
		work.end(ctx, t)
		if run := work.claude.run(ctx, t, thr4Session); run.Harness != "claude" {
			t.Errorf("the session is recorded as %q", run.Harness)
		}
		review := work.check(ctx, t, "the session's end", 0)
		work.sameElsewhere(ctx, t, review, "")
		console.awaitBadge(ctx, thr4Badge, false)
		console.leave(ctx, t)
		work.ranNothing(t, "the session's end")
		desk.host.checkOnlyReads("dana")

		// a second look, now that every file passes a filter, finds the same and files nothing twice
		if err := os.WriteFile(filepath.Join(work.app, ".git", "info", "attributes"), []byte("* filter=planted\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		work.plant(ctx, t, "filter.planted.clean", "filter.planted.smudge", "filter.planted.process")
		desk.watchFolder(ctx)
		if again := work.check(ctx, t, "the folder's scan", 0); !slices.Equal(thrPrintedOf(again), thrPrintedOf(review)) {
			t.Errorf("the second scan changed the review to\n%s", thrLeftText(again))
		}
		work.ranNothing(t, "the folder's scan")
		work.ask(ctx, t, agent)

		// Dana's own git does run them, so the marker would have told
		if _, err := desk.git.Git(ctx, work.app, "status"); err != nil {
			t.Logf("Dana's git: %v", err)
		}
		if ran, err := os.ReadFile(work.marker); err != nil || len(ran) == 0 {
			t.Errorf("the planted programs mark nothing when git runs them: %v", err)
		}
		desk.requirePrivate(t, work.private())
		// she connected the host, then opened her agent
		desk.closing.sealed(userToolLaptop)
		desk.closing.registered(userToolLaptop)
		work.close(ctx, t)
	})
}

// Also: with no connection the remote-tracking refs judge, each thread says how old they are, and #12 is no thread, its
// branch judged by main alone. Once Dana connects the host, the branch's thread is the pull request's.
func TestE2eUserThr4Unconnected(t *testing.T) {
	runThrDeskClosing(t, "THR-4", "THR-4", "dana", []string{"marc"}, func(ctx context.Context, t testing.TB, desk *thrDesk) {
		work := openThr4Work(ctx, t, desk, "origin")
		work.want = append(work.want, &thr4Thread{what: "unmerged", title: "feature/search: 1 commit not in main", next: "merge feature/search into main", branch: "feature/search", remote: true})
		fetched := desk.clock.Now().Add(-thr4Fetched)
		if err := os.Chtimes(filepath.Join(work.app, ".git", "FETCH_HEAD"), fetched, fetched); err != nil {
			t.Fatal(err)
		}
		agent := work.openAgent(ctx)
		asked := len(desk.host.Requests())

		work.start(ctx, t)
		work.turn(ctx, t, "Tidy the shop.")
		review := work.check(ctx, t, "the first turn's end", thr4Fetched)
		work.sameElsewhere(ctx, t, review, "remote refs read 3d ago")
		if requests := desk.host.Requests(); len(requests) != asked {
			t.Errorf("with no connection the scan asked the host %s %s", requests[asked].Method, requests[asked].Path)
		}
		branch, _ := thrTitleRow(t, review, "feature/search: 1 commit not in main")

		desk.host.connect(ctx, desk.desk, "dana")
		work.want[len(work.want)-1] = &thr4Thread{what: "pull request", title: fmt.Sprintf("#%d: %s", thr4Pulls+1, thr4Pull), next: "merge the pull request", branch: "feature/search", remote: true}
		work.turn(ctx, t, "Go on.")
		work.end(ctx, t)
		review = work.check(ctx, t, "the session's end", 0)
		if pull, _ := thrTitleRow(t, review, work.want[len(work.want)-1].title); pull.Id != branch.Id {
			t.Errorf("the pull request is the thread %s beside its branch's %s", pull.Id, branch.Id)
		}
		desk.host.checkOnlyReads("dana")
		work.ranNothing(t, "the session")
		work.ask(ctx, t, agent)
		desk.requirePrivate(t, work.private())
		// her agent was open before she connected the host
		desk.closing.registered(userToolLaptop)
		desk.closing.sealed(userToolLaptop)
		work.close(ctx, t)
	})
}
