//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-7: writer children work on branches of their own in copies of the lead's clone, and the lead merges them with
// the bundled git. Stock git, on the same laptop, is the judge of every branch, merge and tree.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The directory every agent clones the repo into, in its own workspace.
const parCloneName = "app"

// A repo of Dana's in git mode, with her own stock git clone of it.
type parRepo struct {
	id     sidecar.Id
	remote string
	git    *userStoreGitDevice
}

// Makes a repo in Dana's app and pushes its first commit with stock git.
func openParRepo(ctx context.Context, t testing.TB, stack *parStack, name string, files map[string][]byte) *parRepo {
	t.Helper()
	bound := userStoreCreateRepo(ctx, t, stack.network, stack.phone.app.GetEvs(), name)
	userStoreCatchUp(ctx, t, stack.phone)
	repoId, err := sidecar.ParseId(bound.String())
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, stack.world, stack.network, repoId)
	git := *stack.git
	git.cloneDir = filepath.Join(filepath.Dir(stack.git.cloneDir), "clone-"+name)
	repo := &parRepo{id: repoId, remote: "ur://" + git.label + "/id:" + bound.String(), git: &git}
	git.run("clone", "--quiet", repo.remote, git.cloneDir)
	git.mount(repoId, "Dana")
	for path, body := range files {
		full := filepath.Join(git.cloneDir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git.git("add", "-A")
	git.git("commit", "--quiet", "-m", "Start the "+name)
	git.git("push", "origin", "HEAD:refs/heads/main")
	return repo
}

// Whether the hosted repo holds branch now, by EVS's own list rather than the laptop's mirror of it.
func (self *parRepo) holds(ctx context.Context, t testing.TB, branch string) bool {
	t.Helper()
	repo := self.git.evs.Repo(self.id)
	refId, err := repo.RefIdOf(ctx, []byte(branch))
	if err != nil {
		t.Fatalf("name the branch %s to EVS: %v", branch, err)
	}
	listing, err := repo.ListRefs(ctx, nil)
	if err != nil {
		t.Fatalf("list the hosted repo's branches: %v", err)
	}
	return slices.ContainsFunc(listing.Refs, func(ref *protocol.EvsHeadSummary) bool {
		return bytes.Equal(ref.GetRefId(), refId.Bytes()) && 0 < ref.GetVersion()
	})
}

// One child of a lead that has the repo cloned.
type parWriter struct {
	name  string
	paths []string
	// the files it writes in its own clone, none for a child with no write tool
	files map[string]string
	// commits its work itself, rather than leaving that to its end
	commits bool
	// reads the message of an agent outside the Harness before it writes
	reads bool

	model        *computetest.ScriptedModel
	started      *computetest.ScriptedStall
	wrote        *computetest.ScriptedStall
	answer, task string
	agent        sidecar.HarnessAgent
	branch       string
}

// One lead's run over a clone of the repo with children of its own.
type parWriterRun struct {
	stack    *parStack
	repo     *parRepo
	name     string
	ask      string
	model    *computetest.ScriptedModel
	lead     sidecar.HarnessAgent
	children []*parWriter
	// the lead's own clone
	main string
	// the lead's last commit, which no remote holds when its children start
	base string
}

// A git command of an agent's, in its clone.
func parGit(t testing.TB, id string, args ...string) *computetest.ScriptedToolCall {
	return parCall(t, id, sidecar.HarnessToolGit, map[string]any{"args": append([]string{"-C", parCloneName}, args...)})
}

// Writes one file of an agent's clone.
func parWrite(t testing.TB, id, path, content string) *computetest.ScriptedToolCall {
	return parCall(t, id, "write", map[string]any{"path": parCloneName + "/" + path, "content": content})
}

// Opens a lead that clones the repo, commits twice without a push and launches every child, each held before its first
// change.
func startParWriterRun(ctx context.Context, t testing.TB, stack *parStack, repo *parRepo, name, sparse string, children ...*parWriter) *parWriterRun {
	t.Helper()
	run := &parWriterRun{stack: stack, repo: repo, name: name, ask: stack.canary("PAR-7 " + name + " prompt"), children: children}
	launches := []*computetest.ScriptedToolCall{}
	for _, child := range children {
		launches = append(launches, run.script(t, child))
	}
	clone := []string{"clone", repo.remote, parCloneName}
	notes, plan := "notes/"+name+".md", "notes/"+name+"-plan.md"
	if sparse != "" {
		clone = append(clone, "--sparse", sparse)
		notes, plan = sparse+"/"+name+".md", sparse+"/"+name+"-plan.md"
	}
	run.model = stack.engine.script(t, run.ask, parPlans(t, "Change the app"),
		parCalls(parCall(t, "clone", sidecar.HarnessToolGit, map[string]any{"args": clone})),
		parCalls(parWrite(t, "write-notes", notes, "Notes of "+name+".\n"), parGit(t, "stage-notes", "add", "-A"),
			parGit(t, "commit-notes", "commit", "-m", "Keep the notes of "+name),
			parWrite(t, "write-plan", plan, "Plan of "+name+".\n"), parGit(t, "stage-plan", "add", "-A"),
			parGit(t, "commit-plan", "commit", "-m", "Keep the plan of "+name)),
		parCalls(launches...), parSays("The writers are at work."),
		// its two commits wait for the merge, which the check at its turn's end asks it to file (THR-13)
		parCalls(parCall(t, "file-main", sidecar.HarnessToolThreadFile, map[string]any{"threads": []any{map[string]any{"kind": "work",
			"title": "main waits for the writers", "why": "The writers' branches are merged first.", "next": "push main",
			"where": map[string]any{"repository": parCloneName, "branch": "main"}}}})),
		parSays("The writers go on."))
	run.lead = stack.newAgent(t, name)
	if err := stack.view.Prompt(run.lead.Id().String(), "Change the app. "+run.ask); err != nil {
		t.Fatal(err)
	}
	stack.events.await(ctx, t, name+"'s launches", run.lead.Id(), 1, parSaid("The writers go on."))
	for _, child := range children {
		awaitParStall(ctx, t, child.started, child.name+"'s first request")
		child.agent = stack.child(t, child.name)
		child.branch = "ur/" + parIdHex(run.lead.Run().Id()) + "/" + parIdHex(child.agent.Run().Id())
	}
	run.main = run.clone(t, "main")
	run.base = run.stock(run.main, "rev-parse", "HEAD")
	if ahead := run.stock(run.main, "rev-list", "--count", "origin/main..HEAD"); ahead != "2" {
		t.Fatalf("%s's clone is %s commits past the remote, want its two unpushed", name, ahead)
	}
	return run
}

// Scripts one child, held before its first change and again before its last turn, and answers the launch the lead makes.
func (self *parWriterRun) script(t testing.TB, child *parWriter) *computetest.ScriptedToolCall {
	t.Helper()
	child.task = self.stack.canary("PAR-7 " + self.name + " " + child.name + " task")
	child.answer = self.stack.canary("PAR-7 " + self.name + " " + child.name + " answer")
	tools := []string{"read"}
	calls := []*computetest.ScriptedToolCall{}
	if len(child.files) == 0 {
		calls = append(calls, parCall(t, "read-readme", "read", map[string]any{"path": parCloneName + "/README.md"}))
	} else {
		tools = append(tools, sidecar.AgentToolWorkPlan, "write", "edit", sidecar.HarnessToolGit)
	}
	if child.reads {
		tools = append(tools, sidecar.AgentToolInbox)
	}
	for _, path := range parPaths(child.files) {
		calls = append(calls, parWrite(t, "write-"+strings.ReplaceAll(path, "/", "-"), path, child.files[path]))
	}
	turns := []*computetest.ScriptedTurn{parCalls(calls...)}
	if child.reads {
		turns = slices.Insert(turns, 0, parCalls(parCall(t, "read-inbox", sidecar.AgentToolInbox, map[string]any{})))
	}
	if 0 < len(child.files) {
		turns = slices.Insert(turns, 0, parPlans(t, "Do the part of "+child.name))
	}
	_, child.started = parHeld(turns[0])
	if child.commits {
		committed, wrote := parHeld(parCalls(parGit(t, "stage", "add", "-A"), parGit(t, "commit", "commit", "-m", "Change "+child.name)))
		child.wrote = wrote
		turns = append(turns, committed, parSays(child.answer))
	} else {
		said, wrote := parHeld(parSays(child.answer))
		child.wrote = wrote
		turns = append(turns, said)
	}
	child.model = self.stack.engine.script(t, child.task, turns...)
	return parCall(t, "launch-"+child.name, sidecar.HarnessToolAgentLaunch, map[string]any{
		"name": child.name, "model": parModelName, "instructions": child.task, "paths": child.paths, "tools": tools})
}

// Lets every held child go, so a failed case ends.
func (self *parWriterRun) release() {
	for _, child := range self.children {
		child.started.Release()
		child.wrote.Release()
	}
}

// Closes the lead and those of its children no merge has closed. No copy of a writer's is left.
func (self *parWriterRun) close(t testing.TB) {
	t.Helper()
	for _, child := range self.children {
		if self.stack.open(t, child.name) != nil {
			self.stack.closeAgent(t, child.name)
		}
	}
	self.stack.closeAgent(t, self.name)
	for _, child := range self.children {
		if copies := self.stack.clones(t, child.branch); len(copies) != 0 {
			t.Fatalf("%s left its copy of the lead's worktree at %v", child.name, copies)
		}
	}
}

// A run id as branch names write it.
func parIdHex(id sidecar.Id) string {
	return hex.EncodeToString(id[:])
}

// The paths of files, sorted, so a script does not depend on a map's order.
func parPaths(files map[string]string) []string {
	paths := []string{}
	for path := range files {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return paths
}

// Reads one of the agents' clones with stock git, which takes no lock and refreshes no index of theirs.
func (self *parWriterRun) stock(dir string, args ...string) string {
	return self.repo.git.run(append([]string{"--no-optional-locks", "-C", dir}, args...)...)
}

// The one clone in the laptop's agent workspaces that has branch checked out.
func (self *parWriterRun) clone(t testing.TB, branch string) string {
	t.Helper()
	found := self.stack.clones(t, branch)
	if len(found) != 1 {
		t.Fatalf("%d of the laptop's workspaces have %s checked out, want one", len(found), branch)
	}
	return found[0]
}

// Every clone in the laptop's agent workspaces that has branch checked out.
func (self *parStack) clones(t testing.TB, branch string) []string {
	t.Helper()
	workspaces, err := os.ReadDir(self.workspace)
	if err != nil {
		t.Fatal(err)
	}
	found := []string{}
	for _, workspace := range workspaces {
		dir := filepath.Join(self.workspace, workspace.Name(), parCloneName)
		head, err := os.ReadFile(filepath.Join(dir, ".git", "HEAD"))
		if err == nil && strings.TrimSpace(string(head)) == "ref: refs/heads/"+branch {
			found = append(found, dir)
		}
	}
	return found
}

// Lets every child write at once, and checks that each wrote in its own workspace alone and on its own branch, which
// no remote holds yet.
func (self *parWriterRun) write(ctx context.Context, t testing.TB) {
	t.Helper()
	for _, child := range self.children {
		child.started.Release()
	}
	for _, child := range self.children {
		awaitParStall(ctx, t, child.wrote, child.name+"'s finished work")
	}
	if status := self.stock(self.main, "status", "--porcelain"); status != "" {
		t.Fatalf("a child's work reached %s's own workspace: %s", self.name, status)
	}
	for _, child := range self.children {
		if len(child.files) == 0 {
			if copies := self.stack.clones(t, child.branch); len(copies) != 0 {
				t.Fatalf("%s, which cannot write, has a copy and a branch", child.name)
			}
			continue
		}
		clone := self.clone(t, child.branch)
		if head := self.stock(clone, "rev-parse", "HEAD"); head != self.base {
			t.Fatalf("%s starts from %s, want the lead's unpushed %s", child.name, head, self.base)
		}
		changed := []string{}
		for _, line := range strings.Split(self.stock(clone, "status", "--porcelain", "--untracked-files=all"), "\n") {
			if fields := strings.Fields(line); 0 < len(fields) {
				changed = append(changed, fields[len(fields)-1])
			}
		}
		slices.Sort(changed)
		if !slices.Equal(changed, parPaths(child.files)) {
			t.Fatalf("%s's workspace changed %v, want its own %v", child.name, changed, parPaths(child.files))
		}
	}
}

// No branch of a child's is on the remote before it ends.
func (self *parWriterRun) checkUnpushed(ctx context.Context, t testing.TB) {
	t.Helper()
	for _, child := range self.children {
		if self.repo.holds(ctx, t, child.branch) {
			t.Fatalf("the branch %s reached the remote before its child ended", child.branch)
		}
	}
}

// Ends one child, and checks the answer that names its branch and the branch it pushed.
func (self *parWriterRun) finish(ctx context.Context, t testing.TB, child *parWriter) {
	t.Helper()
	noted := "Noted what " + child.name + " did."
	self.stack.engine.script(t, self.ask, parSays(noted))
	child.wrote.Release()
	self.stack.events.await(ctx, t, self.name+"'s answer to "+child.name, self.lead.Id(), 1, parSaid(noted))
	answers := parAnswersIn(t, parLastRequest(t, self.model))
	index := slices.IndexFunc(answers, func(answer *parAnswer) bool { return answer.Name == child.name })
	if index < 0 || answers[index].Message != child.answer {
		t.Fatalf("%s's answer did not reach its lead: %+v", child.name, answers)
	}
	branches := answers[index].Branches
	if len(child.files) == 0 {
		if len(branches) != 0 || self.repo.holds(ctx, t, child.branch) {
			t.Fatalf("%s, which cannot write, pushed a branch: %+v", child.name, branches)
		}
		return
	}
	if len(branches) != 1 || branches[0].Directory != parCloneName || branches[0].Branch != child.branch || branches[0].Status != "pushed" {
		t.Fatalf("%s's answer does not name its pushed branch %s: %+v", child.name, child.branch, branches)
	}
	if !self.repo.holds(ctx, t, child.branch) {
		t.Fatalf("%s says it pushed %s, which EVS does not hold", child.name, child.branch)
	}
	git := self.repo.git
	tip := "origin/" + child.branch
	// her own git shows the branch at the first fetch, whoever pushed it
	git.git("fetch", "--quiet", "origin")
	if count := git.git("rev-list", "--count", "origin/main.."+tip); count != "3" {
		t.Fatalf("%s's branch holds %s commits past the remote's main, want the lead's two and its one", child.name, count)
	}
	if parent := git.git("rev-parse", tip+"^"); parent != self.base {
		t.Fatalf("%s's one commit is on %s, want the lead's %s", child.name, parent, self.base)
	}
	if changed := strings.Fields(git.git("diff", "--name-only", self.base, tip)); !slices.Equal(changed, parPaths(child.files)) {
		t.Fatalf("%s's branch changes %v, want %v", child.name, changed, parPaths(child.files))
	}
	if subject := git.git("log", "-1", "--format=%s", tip); child.commits != (subject == "Change "+child.name) {
		t.Fatalf("%s's branch ends at %q", child.name, subject)
	}
}

// The branches of the children, as the lead's fetch names them.
func (self *parWriterRun) fetchCall(t testing.TB) *computetest.ScriptedToolCall {
	args := []string{"fetch", "origin"}
	for _, child := range self.children {
		if 0 < len(child.files) {
			args = append(args, child.branch)
		}
	}
	return parGit(t, "fetch", args...)
}

// Merges the same branches with stock git in a clone of its own, and answers its directory and the last merge's
// output. Only the last may conflict, where conflict says so.
func (self *parWriterRun) stockMerge(t testing.TB, conflict bool, children ...*parWriter) (dir, output string) {
	t.Helper()
	git := self.repo.git
	dir = filepath.Join(t.TempDir(), "merge")
	git.run("clone", "--quiet", self.repo.remote, dir)
	git.run("-C", dir, "config", "user.name", "Dana")
	git.run("-C", dir, "config", "user.email", "dana@people.example")
	git.run("-C", dir, "checkout", "--quiet", "--detach", self.base)
	for i, child := range children {
		// the bundled git writes a conflict with the text both sides came from, which stock git does in this style
		merge := git.command("-C", dir, "-c", "merge.conflictStyle=diff3", "merge", "--no-edit", "origin/"+child.branch)
		data, err := merge.CombinedOutput()
		output = string(data)
		if stops := conflict && i == len(children)-1; stops != (err != nil) {
			t.Fatalf("stock git's merge of %s: %v\n%s", child.name, err, output)
		}
	}
	return dir, output
}

// The results of the merge checks a request carries, each once in a message of its job's, by the git call it checked.
func parMergeChecks(t testing.TB, request *sidecar.InferRequest) map[string]string {
	t.Helper()
	callResults := map[string]string{}
	for _, message := range request.Messages {
		if message == nil || message.Role != sidecar.InferRoleUser {
			continue
		}
		_, encoded, found := strings.Cut(message.Text(), "Job result\n")
		if !found {
			continue
		}
		view := struct {
			Call   string `json:"call"`
			Result string `json:"result"`
		}{}
		if err := json.NewDecoder(strings.NewReader(encoded)).Decode(&view); err != nil {
			t.Fatalf("read a job's result from the lead's request: %v", err)
		}
		if _, twice := callResults[view.Call]; twice {
			t.Fatalf("the check of %s reached the lead twice", view.Call)
		}
		callResults[view.Call] = view.Result
	}
	return callResults
}

// Has the lead fetch its children's branches and take turns, the first of which is held through the schedule's
// checkpoint, and answers the merge checks that reached it as messages, by the git call each checked.
func (self *parWriterRun) merge(ctx context.Context, t testing.TB, schedule *parStockRun, checks int, turns ...*computetest.ScriptedTurn) map[string]string {
	t.Helper()
	_, hold := parHeld(turns[0])
	defer hold.Release()
	// a new prompt is planned anew before its first change
	self.stack.engine.script(t, self.ask, append([]*computetest.ScriptedTurn{parPlans(t, "Merge the branches"), parCalls(self.fetchCall(t))}, turns...)...)
	// a check that ends after the lead's last turn wakes it, and one that ends before shares a request; and each time
	// that a lead with main not pushed comes to rest it is asked once what it leaves (§36.10)
	self.stack.engine.spare(t, self.ask, 2*checks+1)
	// Dana prompts a lead at rest: its last words come before its turn ends, and one at work takes no prompt
	userBot4Idle(ctx, t, self.lead)
	if err := self.stack.view.Prompt(self.lead.Id().String(), "Merge what they did."); err != nil {
		t.Fatal(err)
	}
	awaitParStall(ctx, t, hold, self.name+"'s first merge")
	finish := func() {
		hold.Release()
		awaitPassiveVaultT3(t, ctx, self.name+"'s merge checks in its context", func(context.Context) (bool, error) {
			return !self.lead.Running() && len(parMergeChecks(t, parLastRequest(t, self.model))) == checks, nil
		})
	}
	cut := schedule.checkpoint(ctx, t, self.stack, finish)
	// a writer whose work its lead has merged is closed and its copy removed before the check's result goes out (§35.15)
	for _, child := range self.children {
		if len(child.files) == 0 {
			continue
		}
		if self.stack.open(t, child.name) != nil {
			t.Fatalf("%s is still open after its branch was merged", child.name)
		}
		if cut {
			// a copy goes only once EVS says that it holds the work (§36.7), and the Harness asks again each minute
			awaitPassiveVaultWithinT3(t, ctx, 2*time.Minute, child.name+"'s copy removed once the store answers", func(context.Context) (bool, error) {
				return len(self.stack.clones(t, child.branch)) == 0, nil
			})
		} else if len(self.stack.clones(t, child.branch)) != 0 {
			t.Fatalf("%s still has its workspace after its branch was merged", child.name)
		}
	}
	return parMergeChecks(t, parLastRequest(t, self.model))
}

// Dana pushes the lead's merged main from its clone, with the terminal's own git.
func (self *parWriterRun) push(ctx context.Context, t testing.TB) {
	t.Helper()
	command := self.stack.terminal.command(ctx, self.stack.terminal.executable, "git", "push", "origin", "main")
	// ur git takes a -C only below the directory it runs in
	command.Dir = self.main
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("push the merged main: %v\n%s", err, output)
	}
}

// The result of one of an agent's tool calls, as its model read it.
func parToolResult(t testing.TB, request *sidecar.InferRequest, callId string) string {
	t.Helper()
	for _, message := range request.Messages {
		if message != nil && message.Role == sidecar.InferRoleTool && message.ToolCallId == callId {
			return parResultText(message)
		}
	}
	t.Fatalf("the agent's context has no result of %s", callId)
	return ""
}

// What a tool returned, without the meter's line, which the Harness adds after the newest result.
func parResultText(message *sidecar.InferMessage) string {
	text, _, _ := strings.Cut(message.Text(), "[sidecar] turn ")
	return text
}

// The merged main the lead pushed is whole for stock git, reaches every child's branch and has the wanted tree.
func (self *parWriterRun) checkMerged(t testing.TB, tree string) {
	t.Helper()
	git := self.repo.git
	archive := filepath.Join(t.TempDir(), "check")
	git.run("clone", "--quiet", "--branch", "main", self.repo.remote, archive)
	git.run("-C", archive, "fsck", "--full", "--strict")
	if merged := git.run("-C", archive, "rev-parse", "HEAD^{tree}"); merged != tree {
		t.Fatalf("the lead merged the tree %s, stock git %s", merged, tree)
	}
	for _, child := range self.children {
		if 0 < len(child.files) {
			git.run("-C", archive, "merge-base", "--is-ancestor", "origin/"+child.branch, "HEAD")
		}
	}
	if parents := strings.Fields(git.run("-C", archive, "log", "-1", "--format=%P")); len(parents) != 2 {
		t.Fatalf("the second merge has %d parents, want a three-way merge's two", len(parents))
	}
}

// The files the app starts with.
func parAppFiles() map[string][]byte {
	options := []string{"name: app"}
	for i := range 12 {
		options = append(options, fmt.Sprintf("option_%02d: %d", i, i))
	}
	return map[string][]byte{
		"README.md": []byte("# App\n\nStatus: draft\n"), "api/README.md": []byte("# Api\n\nCalls: one\n"),
		"api/server.go": []byte("package api\n\nfunc Serve() {}\n"), "docs/guide.md": []byte("# Guide\n"),
		"config.yaml": []byte(strings.Join(options, "\n") + "\n"),
	}
}

// The app's config with one line added after the line that starts with after.
func parConfigWith(after, line string) string {
	lines := strings.Split(string(parAppFiles()["config.yaml"]), "\n")
	index := slices.IndexFunc(lines, func(held string) bool { return strings.HasPrefix(held, after) })
	return strings.Join(slices.Insert(lines, index+1, line), "\n")
}

// Steps 1 to 3: two writers and a reader, the writers' branches and the checked three-way merge.
func parWritersMerge(ctx context.Context, t testing.TB, stack *parStack, repo *parRepo, schedule *parStockRun) {
	t.Helper()
	api := &parWriter{name: "api", paths: []string{"api"}, commits: true, files: map[string]string{
		"api/server.go": "package api\n\nfunc Serve() {}\n\nfunc Stop() {}\n", "api/stop.go": "package api\n"}}
	docs := &parWriter{name: "docs", paths: []string{"docs", "api/README.md"}, files: map[string]string{
		"docs/guide.md": "# Guide\n\nStop ends the server.\n", "api/README.md": "# Api\n\nCalls: two\n"}}
	audit := &parWriter{name: "audit", paths: []string{"README.md"}}
	run := startParWriterRun(ctx, t, stack, repo, "release", "", api, docs, audit)
	defer run.release()
	// both writers write while neither has ended, so neither waits on the other's calls
	schedule.checkpoint(ctx, t, stack, func() { run.write(ctx, t) })
	run.checkUnpushed(ctx, t)
	if text := parPersonText(parLastRequest(t, docs.model)); !strings.Contains(text, `"siblings":["api"]`) {
		t.Fatal("docs was not told of api at its launch")
	}
	if text := parPersonText(parLastRequest(t, api.model)); !strings.Contains(text, `Sibling "docs" is working on an overlapping path`) {
		t.Fatal("api was not told of docs when it launched")
	}
	if text := parPersonText(parLastRequest(t, audit.model)); strings.Contains(text, "siblings") || strings.Contains(text, "Sibling") {
		t.Fatal("audit was told of children whose files it does not share")
	}
	if text := parToolResult(t, parLastRequest(t, audit.model), "read-readme"); !strings.Contains(text, "Status: draft") {
		t.Fatalf("audit did not read the lead's workspace: %.200s", text)
	}
	run.finish(ctx, t, audit)
	run.finish(ctx, t, api)
	run.finish(ctx, t, docs)
	callChecks := run.merge(ctx, t, schedule, 2,
		parCalls(parGit(t, "merge-api", "merge", "origin/"+api.branch), parGit(t, "merge-docs", "merge", "origin/"+docs.branch)),
		parSays("Both are merged."))
	for _, callId := range []string{"merge-api", "merge-docs"} {
		if !strings.Contains(callChecks[callId], "passed the local checks on 2 changed files") {
			t.Fatalf("the check of %s answered %q", callId, callChecks[callId])
		}
	}
	run.push(ctx, t)
	stockDir, _ := run.stockMerge(t, false, api, docs)
	run.checkMerged(t, repo.git.run("-C", stockDir, "rev-parse", "HEAD^{tree}"))
	run.close(t)
}

// Step 4: two branches that merge cleanly into a config with one key twice.
func parWritersBreak(ctx context.Context, t testing.TB, stack *parStack, repo *parRepo) {
	t.Helper()
	client := &parWriter{name: "client-retries", paths: []string{"config.yaml"}, files: map[string]string{"config.yaml": parConfigWith("option_01", "retries: 3")}}
	server := &parWriter{name: "server-retries", paths: []string{"config.yaml"}, files: map[string]string{"config.yaml": parConfigWith("option_10", "retries: 5")}}
	run := startParWriterRun(ctx, t, stack, repo, "retries", "", client, server)
	defer run.release()
	run.write(ctx, t)
	run.finish(ctx, t, client)
	run.finish(ctx, t, server)
	callChecks := run.merge(ctx, t, nil, 2,
		parCalls(parGit(t, "merge-client", "merge", "origin/"+client.branch)), parCalls(parGit(t, "merge-server", "merge", "origin/"+server.branch)),
		parSays("Both are merged."))
	if result := parToolResult(t, parLastRequest(t, run.model), "merge-server"); strings.Contains(result, "CONFLICT") {
		t.Fatalf("the second branch did not merge cleanly: %s", result)
	}
	if !strings.Contains(callChecks["merge-client"], "passed the local checks on 1 changed files") {
		t.Fatalf("the first merge's check answered %q", callChecks["merge-client"])
	}
	if check := callChecks["merge-server"]; !strings.Contains(check, "Merge check failed") || !strings.Contains(check, "app/config.yaml") || !strings.Contains(check, "retries") {
		t.Fatalf("the check of a config with one key twice answered %q", check)
	}
	stockDir, _ := run.stockMerge(t, false, client, server)
	if merged, stock := run.stock(run.main, "rev-parse", "HEAD^{tree}"), repo.git.run("-C", stockDir, "rev-parse", "HEAD^{tree}"); merged != stock {
		t.Fatalf("the lead merged the tree %s, stock git %s", merged, stock)
	}
	if config := run.stock(run.main, "show", "HEAD:config.yaml"); strings.Count(config, "retries: ") != 2 {
		t.Fatalf("the clean merge does not hold the key twice:\n%s", config)
	}
	run.close(t)
}

// Step 5: the second merge stops at a conflict, which the lead resolves, commits and pushes.
func parWritersConflict(ctx context.Context, t testing.TB, stack *parStack, repo *parRepo) {
	t.Helper()
	beta := &parWriter{name: "beta", paths: []string{"README.md"}, files: map[string]string{"README.md": "# App\n\nStatus: beta\n"}}
	stable := &parWriter{name: "stable", paths: []string{"README.md"}, files: map[string]string{"README.md": "# App\n\nStatus: stable\n"}}
	run := startParWriterRun(ctx, t, stack, repo, "status", "", beta, stable)
	defer run.release()
	run.write(ctx, t)
	run.finish(ctx, t, beta)
	run.finish(ctx, t, stable)
	stockDir, stockOutput := run.stockMerge(t, true, beta, stable)
	conflicted, err := os.ReadFile(filepath.Join(stockDir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	callChecks := run.merge(ctx, t, nil, 2,
		parCalls(parGit(t, "merge-beta", "merge", "origin/"+beta.branch)),
		parCalls(parGit(t, "merge-stable", "merge", "origin/"+stable.branch), parCall(t, "read-conflict", "read", map[string]any{"path": parCloneName + "/README.md"})),
		parCalls(parCall(t, "resolve", "edit", map[string]any{"path": parCloneName + "/README.md", "edits": []any{map[string]any{
			"oldText": string(conflicted[strings.Index(string(conflicted), "<<<<<<<"):]), "newText": "Status: stable\n"}}})),
		parCalls(parGit(t, "stage", "add", "README.md"), parGit(t, "commit", "commit", "-m", "Settle the status"), parGit(t, "push", "push", "origin", "main")),
		parSays("The status is settled."))
	request := parLastRequest(t, run.model)
	if result := parToolResult(t, request, "merge-stable"); !strings.Contains(result, "CONFLICT (content): Merge conflict in README.md") ||
		!strings.Contains(stockOutput, "CONFLICT (content): Merge conflict in README.md") {
		t.Fatalf("the merge did not stop as stock git's does: %s", result)
	}
	if read := parToolResult(t, request, "read-conflict"); strings.TrimSpace(read) != strings.TrimSpace(string(conflicted)) {
		t.Fatalf("the conflicted file is %q, stock git's %q", read, conflicted)
	}
	for _, callId := range []string{"merge-beta", "commit"} {
		if !strings.Contains(callChecks[callId], "passed the local checks on 1 changed files") {
			t.Fatalf("the check of %s answered %q", callId, callChecks[callId])
		}
	}
	if err := os.WriteFile(filepath.Join(stockDir, "README.md"), []byte("# App\n\nStatus: stable\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo.git.run("-C", stockDir, "add", "README.md")
	repo.git.run("-C", stockDir, "commit", "--quiet", "-m", "Settle the status")
	run.checkMerged(t, repo.git.run("-C", stockDir, "rev-parse", "HEAD^{tree}"))
	run.close(t)
}

// A tainted child's branch taints a run as it fetches it: here one that never read the child's answer, which taints
// the lead by itself.
func parWritersTaint(ctx context.Context, t testing.TB, stack *parStack, repo *parRepo) {
	t.Helper()
	child := &parWriter{name: "importer", paths: []string{"docs"}, reads: true, files: map[string]string{"docs/import.md": "# Imported\n"}}
	run := startParWriterRun(ctx, t, stack, repo, "import", "", child)
	defer run.release()
	ask := stack.canary("PAR-7 reviewer prompt")
	review := stack.engine.script(t, ask, parPlans(t, "Clone main"), parCalls(parCall(t, "clone", sidecar.HarnessToolGit, map[string]any{"args": []string{"clone", repo.remote, parCloneName}})),
		parSays("Main is cloned."), parPlans(t, "Fetch the imports"), parCalls(parGit(t, "fetch", "fetch", "origin", child.branch)), parSays("The branch is here."))
	reviewer := stack.newAgent(t, "reviewer")
	if err := stack.view.Prompt(reviewer.Id().String(), "Review the imports. "+ask); err != nil {
		t.Fatal(err)
	}
	stack.events.await(ctx, t, "the reviewer's clone", reviewer.Id(), 1, parSaid("Main is cloned."))
	if reviewer.Run().Tainted() || run.lead.Run().Tainted() || child.agent.Run().Tainted() {
		t.Fatal("a run was tainted before any untrusted text reached it")
	}
	outside, closeOutside, err := openAgentsMcp(ctx, stack.laptop, "outside")
	if err != nil {
		t.Fatal(err)
	}
	defer closeOutside()
	note := stack.canary("PAR-7 outside note")
	stack.tell(ctx, t, outside, child.name, note)
	run.write(ctx, t)
	if parCountIn(parLastRequest(t, child.model), note) != 1 || !child.agent.Run().Tainted() {
		t.Fatal("the outside agent's message did not reach and taint the child")
	}
	if run.lead.Run().Tainted() {
		t.Fatal("the child's taint reached its lead before its answer did")
	}
	run.finish(ctx, t, child)
	if !run.lead.Run().Tainted() {
		t.Fatal("a tainted child's answer did not taint its lead")
	}
	if reviewer.Run().Tainted() {
		t.Fatal("the reviewer was tainted before it fetched the branch")
	}
	if err := stack.view.Prompt(reviewer.Id().String(), "Fetch it."); err != nil {
		t.Fatal(err)
	}
	stack.events.await(ctx, t, "the reviewer's fetch", reviewer.Id(), 1, parSaid("The branch is here."))
	if result := parToolResult(t, parLastRequest(t, review), "fetch"); !strings.Contains(result, "[new branch]") || !reviewer.Run().Tainted() {
		t.Fatalf("a tainted child's branch did not taint the run that fetched it: %s", result)
	}
	stack.closeAgent(t, "reviewer")
	run.close(t)
}

// Holds the EVS requests of one repo, so a fetch stays at work for as long as a test needs it to.
type parEvsGate struct {
	stateLock sync.Mutex
	repo      string
	reached   chan struct{}
	open      chan struct{}
}

// Holds every request of repoId from now on; reached closes at the first of them.
func (self *parEvsGate) hold(repoId sidecar.Id) (reached <-chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.repo = "/repos/" + parIdHex(repoId)
	self.reached, self.open = make(chan struct{}), make(chan struct{})
	return self.reached
}

// Lets the held requests and every later one through.
func (self *parEvsGate) release() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.repo != "" {
		self.repo = ""
		close(self.open)
	}
}

// The service behind the gate.
func (self *parEvsGate) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		self.pass(request)
		next.ServeHTTP(writer, request)
	})
}

// Waits where the request's repo is held.
func (self *parEvsGate) pass(request *http.Request) {
	self.stateLock.Lock()
	if self.repo == "" || !strings.Contains(request.URL.Path, self.repo) {
		self.stateLock.Unlock()
		return
	}
	select {
	case <-self.reached:
	default:
		close(self.reached)
	}
	open := self.open
	self.stateLock.Unlock()
	select {
	case <-open:
	case <-request.Context().Done():
	}
}

// A writer launched to share its lead's workspace writes there, and its write waits for the lead's call that holds the
// same files.
func parWritersShare(ctx context.Context, t testing.TB, stack *parStack, repo *parRepo) {
	t.Helper()
	ask, task := stack.canary("PAR-7 pair prompt"), stack.canary("PAR-7 pair task")
	answer := stack.canary("PAR-7 pair answer")
	writes, started := parHeld(parCalls(parWrite(t, "write-shared", "docs/shared.md", "# Shared\n")))
	child := stack.engine.script(t, task, parPlans(t, "Write the shared page"), writes, parSays(answer))
	defer started.Release()
	fetches, held := parHeld(parCalls(parGit(t, "fetch-main", "fetch", "origin", "main"), parGit(t, "status", "status", "--porcelain")))
	defer held.Release()
	lead := stack.engine.script(t, ask, parPlans(t, "Work on the docs together"), parCalls(parCall(t, "clone", sidecar.HarnessToolGit, map[string]any{"args": []string{"clone", repo.remote, parCloneName}})),
		parCalls(parCall(t, "launch", sidecar.HarnessToolAgentLaunch, map[string]any{"name": "pair", "model": parModelName, "instructions": task,
			"workspace": "shared", "paths": []string{"docs"}, "tools": []string{"read", "write", sidecar.AgentToolWorkPlan}})),
		fetches, parSays("The tree is current."))
	// the child's answer may share the lead's last request or wake it for one more, and either of its turns may end
	// with the child's page not committed, which the end check asks about once
	stack.engine.spare(t, ask, 3)
	agent := stack.newAgent(t, "sharing")
	if err := stack.view.Prompt(agent.Id().String(), "Work on the docs together. "+ask); err != nil {
		t.Fatal(err)
	}
	awaitParStall(ctx, t, started, "the pair's request after its plan")
	awaitParStall(ctx, t, held, "the lead's request after its launch")
	reached := stack.gate.hold(repo.id)
	defer stack.gate.release()
	held.Release()
	select {
	case <-reached:
	case <-ctx.Done():
		t.Fatalf("the lead's fetch did not reach EVS: %v", ctx.Err())
	}
	started.Release()
	pair := stack.child(t, "pair")
	stack.events.await(ctx, t, "the pair's write behind the lead's fetch", pair.Id(), 1, func(event *sidecar.HarnessEvent) bool {
		record := &sidecar.HarnessWaitRecord{}
		return event.Type == sidecar.HarnessEventWait && event.Decode("wait", record) && record.Phase == sidecar.HarnessWaitPhaseStart &&
			record.CallId == "write-shared" && record.Cause == sidecar.HarnessWaitKey && strings.Contains(record.On, "fetch-main")
	})
	clones := stack.clones(t, "main")
	if len(clones) != 1 {
		t.Fatalf("%d clones exist, want the lead's alone", len(clones))
	}
	shared := filepath.Join(clones[0], "docs", "shared.md")
	if _, err := os.Stat(shared); err == nil {
		t.Fatal("the pair wrote while the lead's fetch held the tree")
	}
	stack.gate.release()
	awaitPassiveVaultT3(t, ctx, "the pair's answer in the lead's context", func(context.Context) (bool, error) {
		return !agent.Running() && len(parAnswersIn(t, parLastRequest(t, lead))) == 1, nil
	})
	if data, err := os.ReadFile(shared); err != nil || string(data) != "# Shared\n" {
		t.Fatalf("the pair's file is not in the lead's workspace: %q, %v", data, err)
	}
	if answers := parAnswersIn(t, parLastRequest(t, lead)); answers[0].Message != answer || len(answers[0].Branches) != 0 {
		t.Fatalf("a child that shares its lead's workspace answered %+v", answers[0])
	}
	// the lead's own status call came first in the queue, so it did not see the pair's file
	if status := parToolResult(t, parLastRequest(t, lead), "status"); strings.Contains(status, "shared.md") {
		t.Fatalf("the pair's write passed an earlier call of the lead's: %s", status)
	}
	if text := parToolResult(t, parLastRequest(t, child), "write-shared"); !strings.Contains(text, "Successfully wrote") {
		t.Fatalf("the pair's write answered %s", text)
	}
	for _, name := range []string{"pair", "sharing"} {
		stack.closeAgent(t, name)
	}
}

// A lead with a sparse clone: a writer's copy is sparse too, inside a cap the whole tree would pass.
func parWritersSparse(ctx context.Context, t testing.TB, stack *parStack) {
	t.Helper()
	// random bytes, which no store makes smaller
	film := make([]byte, 3*parWorkspaceByteCount/2)
	if _, err := rand.NewChaCha8([32]byte{7}).Read(film); err != nil {
		t.Fatal(err)
	}
	repo := openParRepo(ctx, t, stack, "site", map[string][]byte{"pages/index.md": []byte("# Site\n"), "README.md": []byte("# Site\n"), "assets/film.bin": film})
	whole := stack.canary("PAR-7 whole clone prompt")
	model := stack.engine.script(t, whole, parPlans(t, "Clone the site"), parCalls(parCall(t, "clone", sidecar.HarnessToolGit, map[string]any{"args": []string{"clone", repo.remote, parCloneName}})), parSays("It is too large."))
	agent := stack.newAgent(t, "whole")
	if err := stack.view.Prompt(agent.Id().String(), "Clone the site. "+whole); err != nil {
		t.Fatal(err)
	}
	stack.events.await(ctx, t, "the whole clone's refusal", agent.Id(), 1, parSaid("It is too large."))
	if result := parToolResult(t, parLastRequest(t, model), "clone"); !strings.Contains(result, sidecar.ErrHarnessWorkspaceFull.Error()) {
		t.Fatalf("a whole clone fits a workspace that cannot hold it: %s", result)
	}
	stack.closeAgent(t, "whole")
	child := &parWriter{name: "pages", paths: []string{"pages"}, files: map[string]string{"pages/about.md": "# About\n"}}
	run := startParWriterRun(ctx, t, stack, repo, "site", "pages", child)
	defer run.release()
	run.write(ctx, t)
	clone := run.clone(t, child.branch)
	if _, err := os.Stat(filepath.Join(clone, "assets")); !os.IsNotExist(err) {
		t.Fatalf("the writer's copy of a sparse clone holds what the lead's does not: %v", err)
	}
	size := int64(0)
	if err := filepath.Walk(filepath.Dir(clone), func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			size += info.Size()
		}
		return err
	}); err != nil || parWorkspaceByteCount < size {
		t.Fatalf("the writer's workspace holds %d bytes, past its cap of %d: %v", size, parWorkspaceByteCount, err)
	}
	run.finish(ctx, t, child)
	if files := repo.git.git("ls-tree", "-r", "--name-only", "origin/"+child.branch); !strings.Contains(files, "assets/film.bin") || !strings.Contains(files, "pages/about.md") {
		t.Fatalf("a sparse writer's branch lost the files outside its copy: %s", files)
	}
	run.close(t)
}

// The cap PAR-7 gives each agent's workspace.
const parWorkspaceByteCount = 2 * 1024 * 1024
