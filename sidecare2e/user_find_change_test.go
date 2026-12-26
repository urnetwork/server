//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// FIND-4: Dana's agents change files on her laptop, and the next search on each of her devices shows every change and
// nothing a change took away. The index only ever saves a read.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sidecar"
)

const (
	userFindRollout   = "rollout window"
	userFindLaunch    = "launch window"
	userFindGuideWord = "chapter"
	// the plan, before and after its rename
	userFindPlanPath   = "notes/plan.md"
	userFindLaunchPath = "notes/launch.md"
	userFindOldPath    = "notes/last-year.md"
	userFindSparePath  = "notes/spare.md"
	userFindTodayPath  = "notes/today.md"
	userFindLogPath    = "logs/build.log"
	userFindSheetPath  = "notes/sheet.txt"
	userFindCodePath   = "schedule.txt"
	// two files that hold words no other does, and of whose pushes the index takes only the second
	userFindTide        = "tide table"
	userFindLeftOutPath = "notes/harbor.md"
	userFindTakenPath   = "notes/pier.md"
	// how many files hold none of the words a search looks for
	userFindGuideCount = 12
)

// FIND-4 for each kind of change: files, git's, a worktree's and an erasure.
func runUserFind4(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "FIND-4", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, world := newUserFindWorld(t, run, DefaultUserFindSettings())
		journey := &userFind4Journey{userFindWorld: world, docs: world.makeRepo(ctx, t, "docs"), code: world.makeRepo(ctx, t, "code")}
		journey.seed(ctx, t)
		// with chaos, the seed picks the step that the store's outage comes before: what changes next must still show at
		// once on a phone that has just lost its store and found it again
		for index, change := range []func(context.Context, testing.TB){
			journey.changeFiles, journey.changeGit, journey.changeWorktree, journey.erase,
		} {
			if run.Chaos && index == 1+int(run.Seed%3) {
				journey.searchWithStoreLost(ctx, t)
			}
			change(ctx, t)
		}
		journey.finishChanges(ctx, t, closing, "docs", "code")
		run.Complete()
	})
}

// FIND-4 for changes made while a device was away from the store, or the store from every device.
func runUserFind4Away(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "FIND-4", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, world := newUserFindWorld(t, run, DefaultUserFindSettings())
		journey := &userFind4Journey{userFindWorld: world, docs: world.makeRepo(ctx, t, "docs"), code: world.makeRepo(ctx, t, "code")}
		journey.seed(ctx, t)
		journey.docs.write(ctx, t, userFindLaunchPath, "The "+userFindLaunch+journey.planTail)
		journey.changeGit(ctx, t)
		journey.changeWhileAway(ctx, t)
		journey.searchWithStoreLost(ctx, t)
		if run.Variant == userVariantStore {
			journey.searchWithoutHolder(ctx, t)
		}
		journey.finishChanges(ctx, t, closing, "docs", "code")
		run.Complete()
	})
}

// The phone's agent searches the docs, and with chaos once more while the store is away from both devices.
func (self *userFind4Journey) searchWithStoreLost(ctx context.Context, t testing.TB) {
	t.Helper()
	search := []string{"-n", userFindLaunch}
	self.docs.searchOn(ctx, t, self.phone, nil, nil, search)
	older := userFindRipgrep(ctx, t, self.docs.checkout(ctx, t), self.docs.url, search...)
	self.loseStore(ctx, t, self.docs, func() { self.docs.searchAway(ctx, t, older, search...) })
}

// FIND-4 for what an index holds and leaves out: large and binary files, a git push once its index has landed, a push
// that brings the index nothing, and a repo whose index is off.
func runUserFind4Unindexed(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "FIND-4", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, world := newUserFindWorld(t, run, DefaultUserFindSettings())
		journey := &userFind4Journey{userFindWorld: world, docs: world.makeRepo(ctx, t, "docs"), code: world.makeRepo(ctx, t, "code")}
		journey.seed(ctx, t)
		journey.docs.write(ctx, t, userFindLaunchPath, "The "+userFindLaunch+journey.planTail)
		journey.searchWithStoreLost(ctx, t)
		journey.changeLargeAndBinary(ctx, t)
		journey.searchGitIndexed(ctx, t)
		journey.searchLeftOut(ctx, t)
		journey.searchUnindexed(ctx, t)
		journey.finishChanges(ctx, t, closing, "docs", "code")
		run.Complete()
	})
}

// The end of each of FIND-4's three tests, which share its steps so that each ends within a P0 case's five minutes: both
// agents did all that was asked, a Community network's repos never reached the hosted services, and the close holds.
func (self *userFind4Journey) finishChanges(ctx context.Context, t testing.TB, closing *caseClose, repos ...string) {
	t.Helper()
	self.desk.checkModel(t)
	self.phone.checkModel(t)
	if self.Nas != nil {
		if calls := append(self.Ingress.Calls("", "evs", ""), self.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Fatalf("a Community network's repo went to the hosted services: %+v", calls)
		}
		if tip := self.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api holds a log to %d", tip)
		}
	}
	self.privacy.Check(ctx, t)
	closing.Screens().Says(userVariantPhone, "its agent's work", userFindLaunch)
	closing.Screens().Says(userFindDeskName, "its agent's work", userFindLaunch)
	self.finish(ctx, t, closing, &userFindClose{repos: []*userFindRepo{self.docs}, statements: self.statements(repos...)})
}

// What the case changes, and where it looks for it.
type userFind4Journey struct {
	*userFindWorld
	// acme/docs, a file-mode repo, and a repo git pushes to
	docs *userFindRepo
	code *userFindRepo
	// The plan as it stands: its lines beside the two words of the window, a canary among them.
	planTail string
	// the plan's first version, which Dana erases
	rolloutVersion uint64
	// stock git's clone on the laptop
	clone *userStore1Clone
	// Claude Code on the laptop, as `ur install` set it up
	claude *home1Harness
}

// A guide that none of the searches' words is in, so the index rules it out.
func userFindGuide(index int) (string, string) {
	return fmt.Sprintf("guide/%02d.md", index), fmt.Sprintf("# Part %d\n\nThis chapter explains piece %d of the machine.\n", index, index)
}

// The repo before Dana's agents work, indexed on both devices.
func (self *userFind4Journey) seed(ctx context.Context, t testing.TB) {
	t.Helper()
	self.planTail = " opens at nine, says " + self.privacy.Canary("plan") + ".\nAsk her first.\n"
	for index := range userFindGuideCount {
		path, content := userFindGuide(index)
		self.docs.write(ctx, t, path, content)
	}
	self.docs.write(ctx, t, userFindOldPath, "Last year's "+userFindRollout+" is closed.\n")
	self.docs.write(ctx, t, userFindTodayPath, "Nothing is planned.\n")
	for _, agent := range []*userFindAgent{self.desk, self.phone} {
		self.docs.awaitIndexed(ctx, t, agent)
	}
}

// Runs changes on the laptop's agent with searches after them, then the same searches on the phone's at once, and holds
// both to ripgrep. The phone reads each content of changed whole and none the index rules out.
func (self *userFind4Journey) change(ctx context.Context, t testing.TB, repo *userFindRepo, writes []*userFindCall, landed func([]*userToolCall),
	changed []string, searches ...[]string) {
	t.Helper()
	// The phone hears of the push while the laptop's agent still searches, and its index's round may open the changed
	// file before the phone's own search asks for it.
	mark := self.opened.mark()
	repo.searchOn(ctx, t, self.desk, writes, landed, searches...)
	if notices := repo.searchOn(ctx, t, self.phone, nil, nil, searches...); len(notices) != 0 {
		t.Fatalf("the phone's search held something back: %q", notices)
	}
	for _, content := range changed {
		if !self.opened.has(self.phone.core, mark, content) {
			t.Fatalf("the phone answered without reading the changed file %.60q", content)
		}
	}
	self.checkRuledOut(t, mark)
}

// Fails where the phone opened a guide since mark.
func (self *userFind4Journey) checkRuledOut(t testing.TB, mark int) {
	t.Helper()
	read := []string{}
	for index := range userFindGuideCount {
		if path, content := userFindGuide(index); self.opened.has(self.phone.core, mark, content) {
			read = append(read, path)
		}
	}
	if len(read) != 0 {
		t.Fatalf("the phone read %q, which its index rules out", read)
	}
}

// Steps 1 to 3: a new file, a change to it, its rename and another file's removal, each in the very next search.
func (self *userFind4Journey) changeFiles(ctx context.Context, t testing.TB) {
	t.Helper()
	docs := self.docs
	plan := func(words string) string { return "The " + words + self.planTail }
	rollout, launch := []string{"-n", userFindRollout}, []string{"-n", userFindLaunch}

	self.change(ctx, t, docs, []*userFindCall{docs.writeCall(userFindPlanPath, plan(userFindRollout))}, func(shown []*userToolCall) {
		docs.wrote(ctx, t, shown[0], userFindPlanPath, plan(userFindRollout))
		self.rolloutVersion = docs.versions[userFindPlanPath]
	}, []string{plan(userFindRollout)}, rollout)

	// The phone's index takes a repo's first push of a quiet minute at once and the next ones at the minute's end, so
	// with the push above indexed there the next one is not yet.
	docs.awaitIndexed(ctx, t, self.phone)
	self.change(ctx, t, docs, []*userFindCall{docs.writeCall(userFindPlanPath, plan(userFindLaunch))}, func(shown []*userToolCall) {
		docs.wrote(ctx, t, shown[0], userFindPlanPath, plan(userFindLaunch))
	}, []string{plan(userFindLaunch)}, launch, rollout)
	self.searchChanged(ctx, t)

	self.change(ctx, t, docs, []*userFindCall{docs.writeCall(userFindLaunchPath, plan(userFindLaunch)), docs.deleteCall(userFindPlanPath), docs.deleteCall(userFindOldPath)},
		func(shown []*userToolCall) {
			docs.wrote(ctx, t, shown[0], userFindLaunchPath, plan(userFindLaunch))
			docs.removed(userFindPlanPath)
			docs.removed(userFindOldPath)
		}, []string{plan(userFindLaunch)}, launch, rollout, []string{"--files"})
	self.awaitSearched(ctx, t, self.desk, userFindLaunch, userFindLaunchPath)
	self.awaitSearched(ctx, t, self.phone, userFindLaunch, userFindLaunchPath)
	self.awaitSearched(ctx, t, self.phone, userFindRollout)
}

// Step 3: search finds the change at once on the laptop, which holds the text it pushed. The phone says one change is
// not yet searchable, and shows the hit after its index's next round. At no moment is the hit just missing.
func (self *userFind4Journey) searchChanged(ctx context.Context, t testing.TB) {
	t.Helper()
	docs := self.docs
	shown := self.desk.ask(ctx, t, docs.searchCall(userFindLaunch), docs.searchCall(userFindRollout))
	if found := docs.searched(t, shown[0]); !slices.Equal(found.paths, []string{userFindPlanPath}) || found.uncovered != 0 {
		t.Fatalf("the laptop's search of its own push found %q with %d changes to come", found.paths, found.uncovered)
	}
	if found := docs.searched(t, shown[1]); !slices.Equal(found.paths, []string{userFindOldPath}) {
		t.Fatalf("the laptop's search of the replaced words found %q", found.paths)
	}
	shown = self.phone.ask(ctx, t, docs.searchCall(userFindLaunch), docs.searchCall(userFindRollout))
	if found := docs.searched(t, shown[0]); len(found.paths) != 0 || found.uncovered != 1 {
		t.Fatalf("the phone's search before its index's round found %q with %d changes to come", found.paths, found.uncovered)
	}
	if found := docs.searched(t, shown[1]); slices.Contains(found.paths, userFindPlanPath) {
		t.Fatalf("the phone's search shows the plan under words it no longer has: %q", found.paths)
	}
	self.awaitSearched(ctx, t, self.phone, userFindLaunch, userFindPlanPath)
}

// Waits until a device's search of query shows paths and no change to come, in its app, and then holds its agent's
// search to the same. Until then the app must say a change is to come.
func (self *userFind4Journey) awaitSearched(ctx context.Context, t testing.TB, agent *userFindAgent, query string, paths ...string) {
	t.Helper()
	slices.Sort(paths)
	if err := waitUserFind(ctx, t, func() error {
		shown, uncovered, err := self.docs.appSearch(ctx, agent, query)
		if err != nil {
			return err
		}
		slices.Sort(shown)
		same := slices.Equal(shown, paths)
		if !same && uncovered == 0 {
			t.Fatalf("the %s's search of %q shows %q and says nothing is missing, wanted %q", agent.name, query, shown, paths)
		}
		if !same || uncovered != 0 {
			return fmt.Errorf("it shows %q with %d changes to come", shown, uncovered)
		}
		return nil
	}); err != nil {
		t.Fatalf("the %s's search of %q: %v", agent.name, query, err)
	}
	found := self.docs.searched(t, agent.ask(ctx, t, self.docs.searchCall(query))[0])
	slices.Sort(found.paths)
	if !slices.Equal(found.paths, paths) || found.uncovered != 0 {
		t.Fatalf("the %s's agent finds %q for %q with %d changes to come, wanted %q", agent.name, found.paths, query, found.uncovered, paths)
	}
}

// Step 4: the laptop's agent commits and pushes with its bundled git. The phone's next search reads the file, whether an
// index covers the push by then or none does.
func (self *userFind4Journey) changeGit(ctx context.Context, t testing.TB) {
	t.Helper()
	code, file := self.code, userBot1CloneDir+"/"+userFindCodePath
	first, second := "The gate opens on Monday.\nAsk for its "+userFindLaunch+".\n", "The gate opens on Monday.\nIts "+userFindLaunch+" is an hour.\n"
	commit := func(content string, before ...*userFindCall) []*userFindCall {
		calls := []*userFindCall{{name: "write", writes: true, args: map[string]any{"path": file, "content": content}}}
		calls = append(calls, before...)
		return append(calls, userFindGit("add", "--", userFindCodePath), userFindGit("commit", "-m", "Say when the gate opens"), userFindGit("push", "-u", "origin", "main"))
	}
	pushed := func(content string) func([]*userToolCall) {
		return func(shown []*userToolCall) {
			if text := shown[len(shown)-1].text; !strings.Contains(text, "main -> main") {
				t.Fatalf("the agent's push printed %q", text)
			}
			code.files[userFindCodePath] = content
		}
	}
	launch := []string{"-n", userFindLaunch}
	self.change(ctx, t, code, commit(first, userFindGit("init", code.remote)), pushed(first), []string{first}, launch)
	self.change(ctx, t, code, commit(second), pushed(second), []string{second}, launch, []string{"--files"})
}

// Step 5: an uncommitted edit shows in the workspace's search alone, and in both once it is pushed.
func (self *userFind4Journey) changeWorktree(ctx context.Context, t testing.TB) {
	t.Helper()
	code := self.code
	edited := strings.Replace(code.files[userFindCodePath], "an hour", "two hours", 1)
	both := func() []*userFindCall {
		return []*userFindCall{userFindRg("-n", userFindLaunch, userBot1CloneDir), userFindRg("-n", userFindLaunch, code.url)}
	}
	check := func(what string, shown []*userToolCall) {
		t.Helper()
		work := t.TempDir()
		writeUserFindFile(t, work, userFindCodePath, edited)
		for index, want := range []string{
			userFindRipgrep(ctx, t, work, userBot1CloneDir, "-n", userFindLaunch),
			userFindRipgrep(ctx, t, code.checkout(ctx, t), code.url, "-n", userFindLaunch),
		} {
			if text, _ := userFindRgText(shown[index]); text != want {
				t.Fatalf("%s, rg over %s printed %q, wanted %q", what, []string{"the workspace", "the repo"}[index], text, want)
			}
		}
	}
	edit := &userFindCall{name: "write", writes: true, args: map[string]any{"path": userBot1CloneDir + "/" + userFindCodePath, "content": edited}}
	check("before the commit", self.desk.ask(ctx, t, append([]*userFindCall{edit}, both()...)...)[1:])
	shown := self.desk.ask(ctx, t, append([]*userFindCall{userFindGit("commit", "-a", "-m", "Double the hour"), userFindGit("push")}, both()...)...)
	code.files[userFindCodePath] = edited
	check("after the push", shown[2:])
}

// Step 4's end: once the index of a git push has landed, the phone's search reads its candidates alone again. It opens the
// pushed file that matches and never the one the index rules out.
func (self *userFind4Journey) searchGitIndexed(ctx context.Context, t testing.TB) {
	t.Helper()
	matching, other := "Its "+userFindLaunch+" is an hour.\n", "Nobody opens this page on a Sunday.\n"
	files := map[string]string{userFindCodePath: matching, "pages/closed.txt": other}
	calls := []*userFindCall{userFindGit("init", self.code.remote)}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		calls = append(calls, &userFindCall{name: "write", writes: true, args: map[string]any{"path": userBot1CloneDir + "/" + path, "content": files[path]}},
			userFindGit("add", "--", path))
	}
	calls = append(calls, userFindGit("commit", "-m", "Say when the gate opens"), userFindGit("push", "-u", "origin", "main"))
	mark := self.opened.mark()
	shown := self.desk.ask(ctx, t, calls...)
	if text := shown[len(shown)-1].text; !strings.Contains(text, "main -> main") {
		t.Fatalf("the agent's push printed %q", text)
	}
	maps.Copy(self.code.files, files)
	self.awaitGitIndex(ctx, t, self.code)
	if notices := self.code.searchOn(ctx, t, self.phone, nil, nil, []string{"-n", userFindLaunch}); len(notices) != 0 {
		t.Fatalf("the phone's search of what git pushed held something back: %q", notices)
	}
	if !self.opened.has(self.phone.core, mark, matching) || self.opened.has(self.phone.core, mark, other) {
		t.Fatalf("over an indexed git push the phone read the file that matches %t, and the one ruled out %t",
			self.opened.has(self.phone.core, mark, matching), self.opened.has(self.phone.core, mark, other))
	}
}

// Step 6: the laptop pushes to both repos while the phone is offline. The phone answers from the last heads it has and
// says how old they are, and the first search back online shows both changes.
func (self *userFind4Journey) changeWhileAway(ctx context.Context, t testing.TB) {
	t.Helper()
	docs, code := self.docs, self.code
	search := []string{"-n", userFindLaunch}
	// both apps of this process are the phone at the front, so the laptop here is its `ur` daemon and Dana's git
	stock := &userStore1Journey{world: self.userVariantWorld, run: self.run, git: self.git, tools: userStore1Tools(t, self.binary), author: "Dana",
		fileName: userFindCodePath, repoId: code.sdkId, holder: self.Nas}
	self.clone = stock.clone(ctx, t, self.Laptop)
	self.checkTerminal(ctx, t, docs, search)
	older := map[*userFindRepo]string{}
	for _, repo := range []*userFindRepo{docs, code} {
		repo.searchOn(ctx, t, self.phone, nil, nil, search)
		older[repo] = userFindRipgrep(ctx, t, repo.checkout(ctx, t), repo.url, search...)
	}

	self.claude = installHome1Harness(ctx, t, self.Laptop)

	self.Ingress.SetOffline(userVariantPhone, true)
	moved := code.files[userFindCodePath] + "The next " + userFindLaunch + " is in May.\n"
	self.clone.commit(ctx, t, userFindCodePath, moved, "Add the next window")
	self.clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
	code.files[userFindCodePath] = moved
	session, end := self.startClaude(ctx, t)
	defer end()
	today := "The " + userFindLaunch + " moved to noon.\n"
	var written struct {
		Status  string
		Version uint64
	}
	readUserRecordMcp(ctx, t, session, sidecar.HarnessToolEvsWrite, map[string]any{
		"repo": docs.id.String(), "path": userFindTodayPath, "content": today, "base_version": docs.versions[userFindTodayPath],
	}, &written)
	if written.Status != "written" || written.Version == 0 {
		t.Fatalf("Claude Code's evs_write on the laptop answered %+v", written)
	}
	docs.took(userVariantLaptop, userFindTodayPath, today, written.Version)

	for _, repo := range []*userFindRepo{docs, code} {
		repo.searchAway(ctx, t, older[repo], search...)
	}

	self.returnOnline()
	self.awaitOnline(ctx, t, self.docs)
	for _, repo := range []*userFindRepo{docs, code} {
		if notices := repo.searchOn(ctx, t, self.phone, nil, nil, search); len(notices) != 0 {
			t.Fatalf("the phone back online still says %q", notices)
		}
	}
	self.checkTerminal(ctx, t, docs, search)
}

// Dana starts Claude Code on the laptop, as `ur install` set it up: its hook tells her sidecar of a session that has read
// nothing yet, and its MCP server is the installed one. A harness with no hook, or one nobody installed, acts in a run
// that reads tainted, and every search would withhold what it writes (DESIGN §16.6).
func (self *userFind4Journey) startClaude(ctx context.Context, t testing.TB) (*mcpclient.ClientSession, func()) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(self.claude.home, ".claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	var installed struct {
		McpServers map[string]struct {
			Command string
			Args    []string
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &installed); err != nil || installed.McpServers["ur"].Command != self.Laptop.binary {
		t.Fatalf("the installed MCP server is not the laptop's ur: %v\n%s", err, data)
	}
	folder := t.TempDir()
	self.claude.hook(ctx, t, folder, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
	self.claude.hook(ctx, t, folder, "UserPromptSubmit", map[string]any{"prompt": "Write down that the launch window moved."})
	command := self.Laptop.command(ctx, installed.McpServers["ur"].Args...)
	command.Dir = folder
	session, err := mcpclient.NewClient(&mcpclient.Implementation{Name: "claude", Version: "1"}, nil).Connect(ctx, &mcpclient.CommandTransport{Command: command}, nil)
	if err != nil {
		t.Fatalf("open the laptop's installed MCP server: %v", err)
	}
	return session, func() { session.Close() }
}

// `ur rg` in the laptop's terminal prints what ripgrep does over the repo's head.
func (self *userFind4Journey) checkTerminal(ctx context.Context, t testing.TB, repo *userFindRepo, args []string) {
	t.Helper()
	want := userFindRipgrep(ctx, t, repo.checkout(ctx, t), repo.url, args...)
	output, err := self.Laptop.command(ctx, slices.Concat([]string{"rg"}, args, []string{repo.url})...).Output()
	if err != nil || string(output) != want {
		t.Fatalf("ur rg in the laptop's terminal printed %q, wanted %q: %v", output, want, err)
	}
}

// A 3 MiB log changed in its second MiB is found in the next search, and a file that turned binary leaves rg's output.
func (self *userFind4Journey) changeLargeAndBinary(ctx context.Context, t testing.TB) {
	t.Helper()
	docs := self.docs
	const lineCount, changedLine = 48 * 1024, 24 * 1024
	lines := make([]string, lineCount)
	for index := range lines {
		// 64 bytes a line, so the changed one begins 1.5 MiB in
		lines[index] = fmt.Sprintf("%06d %-56s", index, "the build step ended well")
	}
	log := strings.Join(lines, "\n") + "\n"
	docs.write(ctx, t, userFindLogPath, log)
	docs.write(ctx, t, userFindSheetPath, "One "+userFindLaunch+" a row.\n")
	search := []string{"-n", userFindLaunch}
	docs.searchOn(ctx, t, self.phone, nil, nil, search)

	lines[changedLine] = fmt.Sprintf("%06d %-56s", changedLine, "the build step missed its "+userFindLaunch)
	docs.write(ctx, t, userFindLogPath, strings.Join(lines, "\n")+"\n")
	docs.write(ctx, t, userFindSheetPath, "One\x00"+userFindLaunch+" a row.\n")
	mark := self.opened.mark()
	docs.searchOn(ctx, t, self.phone, nil, nil, search, []string{"-c", userFindLaunch}, []string{"--files"})
	docs.searchOn(ctx, t, self.desk, nil, nil, search)
	self.checkRuledOut(t, mark)
}

// On Community, while the NAS is away both searches answer from the phone's own copies and say so, and they catch up
// once it is back.
func (self *userFind4Journey) searchWithoutHolder(ctx context.Context, t testing.TB) {
	t.Helper()
	docs := self.docs
	self.awaitSearchedAgain(ctx, t)
	want := userFindRipgrep(ctx, t, docs.checkout(ctx, t), docs.url, "-n", userFindLaunch)
	self.Nas.Stop()
	// both calls go out in one turn, and the search does not wait for what rg learns of the store
	self.phone.awaitStoreAway(ctx, t)
	shown := self.phone.ask(ctx, t, userFindRg("-n", userFindLaunch, docs.url), docs.searchCall(userFindLaunch))
	text, notices := userFindRgText(shown[0])
	if text != want || len(notices) != 1 || !strings.HasSuffix(notices[0], ": this device can't reach its store.") {
		t.Fatalf("with the NAS away the phone's rg printed %q and said %q, wanted %q", text, notices, want)
	}
	if found := docs.searched(t, shown[1]); !slices.Contains(found.paths, userFindLaunchPath) || !found.result.Status.StoreAway {
		t.Fatalf("with the NAS away the phone's search found %q and said %+v", found.paths, found.result.Status)
	}
	self.Nas.Start(ctx, t)
	self.awaitOnline(ctx, t, self.docs)
	back := "The NAS is back for the " + userFindLaunch + ".\n"
	docs.write(ctx, t, "notes/back.md", back)
	docs.searchOn(ctx, t, self.phone, nil, nil, []string{"-n", userFindLaunch})
	self.awaitSearchedAgain(ctx, t)
}

// Waits until the phone's search of the launch window shows every file that has it as text.
func (self *userFind4Journey) awaitSearchedAgain(ctx context.Context, t testing.TB) {
	t.Helper()
	paths := []string{}
	for path, content := range self.docs.files {
		if strings.Contains(content, userFindLaunch) && !strings.Contains(content, "\x00") {
			paths = append(paths, path)
		}
	}
	self.awaitSearched(ctx, t, self.phone, userFindLaunch, paths...)
}

// Step 7: Dana erases the plan's old words. No device finds them in the index, in a cache or in the file.
func (self *userFind4Journey) erase(ctx context.Context, t testing.TB) {
	t.Helper()
	docs := self.docs
	repo := self.phone.core.EvsClient().Repo(docs.id)
	// a file that still stands, whose words are in the laptop's part of the index and which the phone erases
	docs.write(ctx, t, userFindSparePath, "A spare "+userFindRollout+" is closed.\n")
	if err := waitUserFind(ctx, t, func() error {
		indexed, err := self.indexedPaths(ctx)
		if err == nil && !slices.Contains(indexed, userFindSparePath) {
			err = fmt.Errorf("the repo's index holds only %q", indexed)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// the others are gone since the plan was renamed, and their kept versions go now as the app erases them
	erasedPaths := []string{userFindPlanPath, userFindOldPath, userFindSparePath}
	back := func() { self.awaitOnline(ctx, t, docs) }
	for _, path := range erasedPaths {
		var preview *sidecar.EvsFileErasePreview
		if err := self.Nas.AskPastClockStep(ctx, t, back, func() (err error) {
			self.withDryRuns(ctx, t, func() { preview, err = repo.PreviewFileErase(ctx, &sidecar.EvsFileErasePreviewArgs{Path: path}) })
			return err
		}); err != nil || preview.Removed == (path == userFindSparePath) || preview.Route != sidecar.EvsFileEraseHistory || preview.VersionCount == 0 {
			t.Fatalf("preview the erasure of %s: %+v, %v\n%s", path, preview, err, self.Laptop.recentLogs())
		}
		// a dry run of its own comes before the drop, and the same erasure run again goes on where that one stopped
		var erased *sidecar.EvsFileErased
		// the store serves none of the versions from now on, and deletes their segments a day later
		if err := self.Nas.AskPastClockStep(ctx, t, back, func() (err error) {
			self.withDryRuns(ctx, t, func() {
				erased, err = repo.EraseFile(ctx, &sidecar.EvsFileEraseArgs{PreviewId: preview.PreviewId, ConfirmPath: path, ConfirmWord: sidecar.EvsFileEraseConfirmWord})
			})
			return err
		}); err != nil || erased.State != sidecar.SidecarErasureRewriting {
			t.Fatalf("erase %s: %+v, %v", path, erased, err)
		}
	}
	delete(docs.files, userFindSparePath)
	delete(docs.versions, userFindSparePath)
	docs.written[userFindSparePath] = append(docs.written[userFindSparePath], &caseFileWrite{deviceName: self.phone.device})
	// the index itself, in no file of which a row or a posting of the erased versions stays, masked or not
	if err := waitUserFind(ctx, t, func() error {
		indexed, err := self.indexedPaths(ctx)
		if err != nil {
			return err
		}
		for _, path := range indexed {
			if slices.Contains(erasedPaths, path) {
				return fmt.Errorf("the repo's index still holds %s", path)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []*userFindAgent{self.phone, self.desk} {
		if err := waitUserFind(ctx, t, func() error {
			_, err := agent.core.EvsClient().Repo(docs.id).ReadVersion(ctx, &sidecar.EvsReadArgs{Path: userFindPlanPath, Version: self.rolloutVersion}, io.Discard)
			if !errors.Is(err, sidecar.ErrEvsDropped) {
				return fmt.Errorf("it answers %v", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("the %s still reads the erased plan: %v", agent.name, err)
		}
		docs.searchOn(ctx, t, agent, nil, nil, []string{"-n", userFindRollout}, []string{"-n", "--hidden", "--no-ignore", userFindRollout})
		self.awaitSearched(ctx, t, agent, userFindRollout)
		older := docs.searchCall(userFindRollout)
		older.args.(map[string]any)["more"] = true
		if found := docs.searched(t, agent.ask(ctx, t, older)[0]); len(found.paths) != 0 {
			t.Fatalf("the %s's search of its whole index still finds %q", agent.name, found.paths)
		}
	}
}

// The file paths the docs repo's index holds a row of, in every slot and shard at its head. A device that writes the index
// meanwhile takes the files of the head being read away, and the caller then reads the next one.
func (self *userFind4Journey) indexedPaths(ctx context.Context) ([]string, error) {
	paths, err := sidecar.ReadSearchTestEvsIndexPaths(ctx, self.desk.core.EvsClient().Repo(self.docs.id))
	if err != nil {
		return nil, fmt.Errorf("read the repo's index: %w", err)
	}
	return paths, nil
}

// Runs act while the store answers the dry runs it files for the docs repo: taskworker's job for the hosted store, and
// the NAS's own.
func (self *userFind4Journey) withDryRuns(ctx context.Context, t testing.TB, act func()) {
	t.Helper()
	if self.Nas != nil {
		act()
		return
	}
	worker, err := newEvsConcurrencyWorker(self.World)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.close()
	done, finished := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := worker.runDryRuns(ctx, self.docs.id, 50*time.Millisecond, done)
		finished <- err
	}()
	act()
	close(done)
	if err := <-finished; err != nil {
		t.Fatalf("run the dry runs: %v", err)
	}
}

// The last Hold, for a push that brings nothing for the index, as a writer that must merge first leaves one: rg prints its
// line at once, and each device's search says that one change is not yet searchable. It still says so once its index's
// round has passed the push, which it has when it finds the next one.
func (self *userFind4Journey) searchLeftOut(ctx context.Context, t testing.TB) {
	t.Helper()
	docs := self.docs
	evs := self.desk.core.EvsClient()
	evs.SetWritePlanHook(nil)
	docs.write(ctx, t, userFindLeftOutPath, "The "+userFindTide+" hangs by the door.\n")
	if err := self.desk.core.BindSearchWrites(evs); err != nil {
		t.Fatal(err)
	}
	docs.write(ctx, t, userFindTakenPath, "A new "+userFindTide+" comes in spring.\n")
	for _, agent := range []*userFindAgent{self.phone, self.desk} {
		docs.searchOn(ctx, t, agent, nil, nil, []string{"-n", userFindTide})
		if err := waitUserFind(ctx, t, func() error {
			shown, uncovered, err := docs.appSearch(ctx, agent, userFindTide)
			if err != nil {
				return err
			}
			if uncovered == 0 || slices.Contains(shown, userFindLeftOutPath) {
				t.Fatalf("the %s's search shows %q with %d changes to come, and the index lacks %s", agent.name, shown, uncovered, userFindLeftOutPath)
			}
			status := agent.app.GetSearch().GetStatus(docs.sdkId)
			if !slices.Equal(shown, []string{userFindTakenPath}) || uncovered != 1 || status == nil || status.Uncovered != 1 {
				return fmt.Errorf("it shows %q with %d changes to come, its status %+v", shown, uncovered, status)
			}
			return nil
		}); err != nil {
			t.Fatalf("the %s's search past a push the index lacks: %v", agent.name, err)
		}
		if found := docs.searched(t, agent.ask(ctx, t, docs.searchCall(userFindTide))[0]); !slices.Equal(found.paths, []string{userFindTakenPath}) || found.uncovered != 1 {
			t.Fatalf("the %s's agent finds %q with %d changes to come", agent.name, found.paths, found.uncovered)
		}
	}
}

// With the repo's index off, each search prints the same and reads every file.
func (self *userFind4Journey) searchUnindexed(ctx context.Context, t testing.TB) {
	t.Helper()
	docs := self.docs
	searches := [][]string{{"-n", userFindLaunch}, {"-n", userFindRollout}, {"-l", userFindLaunch}, {"--files"}}
	mark := self.opened.mark()
	docs.searchOn(ctx, t, self.phone, nil, nil, searches...)
	self.checkRuledOut(t, mark)
	if _, err := self.phone.core.EvsClient().Repo(docs.id).IndexSettings(ctx, &sidecar.EvsIndexSettingsArgs{Action: sidecar.EvsIndexOff}); err != nil {
		t.Fatalf("turn the repo's index off: %v", err)
	}
	if err := waitUserFind(ctx, t, func() error {
		if status := self.phone.app.GetSearch().GetStatus(docs.sdkId); status != nil && status.IndexOn {
			return errors.New("the phone still shows the index on")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mark = self.opened.mark()
	docs.searchOn(ctx, t, self.phone, nil, nil, searches...)
	if _, content := userFindGuide(0); !self.opened.has(self.phone.core, mark, content) {
		t.Fatal("with the index off the phone's search left a guide unread")
	}
}
