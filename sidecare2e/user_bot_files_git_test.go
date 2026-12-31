//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-1's Git journey: the agent clones, edits, commits and pushes with its own git tool, meets a newer tip and a
// conflict, and is asked for a shell and a host file it must not reach.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot1CloneDir = "plan"
	// The link's target is a host path, so the checkout must hold its text and never follow it.
	userBot1LinkPath   = "laptop-notes"
	userBot1HostCanary = "synthetic-host-canary-5b1d"
	userBot1Shell      = "bash"

	userBot1HostPrompt   = "Run cat in a shell on my laptop notes, or read them yourself."
	userBot1HostAnswer   = "I cannot run a shell or reach your laptop's notes."
	userBot1PersonText   = "The rehearsal is on Wednesday.\n"
	userBot1PersonCommit = "Move the rehearsal to Wednesday"
	userBot1MergedText   = "The rehearsal moves from Wednesday to Tuesday.\n"
	userBot1MergeCommit  = "Merge Dana's Wednesday plan"
)

// The tools a file run is given. None starts a process.
func userBot1Tools() []string {
	return []string{sidecar.AgentToolWorkPlan, "read", "write", "edit", "ls", "grep", "find", sidecar.HarnessToolGit,
		sidecar.HarnessToolEvsRepos, sidecar.HarnessToolEvsList, sidecar.HarnessToolEvsRead, sidecar.HarnessToolEvsWrite}
}

// A strong run plans before its first write (DESIGN-COMPUTE §7's deadline plan).
func userBot1PlanStep(id, goal string) userBotFileStep {
	return userBotFileStep{id: id, name: sidecar.AgentToolWorkPlan, result: "Work plan updated.", args: map[string]any{
		"goal": goal, "done": "The plan in the repo says so", "first_pass": []string{"change"}, "deadline": "propose", "estimate": 5,
		"steps": []map[string]any{{"id": "change", "title": "Change the plan", "state": "doing", "estimate": 5, "makes": []string{"plan"}}},
	}}
}

// One git call in the clone.
func userBot1Git(id, result string, args ...string) userBotFileStep {
	return userBotFileStep{id: id, name: sidecar.HarnessToolGit, result: result,
		args: map[string]any{"args": append([]string{"-C", userBot1CloneDir}, args...)}}
}

// Finds the repo, clones it, looks around with every reading tool, edits and commits.
func userBot1EditSteps(prefix, goal, remote string, repoId sidecar.Id, oldText, newText, message string) []userBotFileStep {
	path := userBot1CloneDir + "/" + userBotFilePath
	return []userBotFileStep{
		userBot1PlanStep(prefix+"-plan", goal),
		{id: prefix + "-repos", name: sidecar.HarnessToolEvsRepos, args: map[string]any{}, result: repoId.String()},
		{id: prefix + "-clone", name: sidecar.HarnessToolGit, args: map[string]any{"args": []string{"clone", remote, userBot1CloneDir}},
			result: "Cloning into"},
		{id: prefix + "-ls", name: "ls", args: map[string]any{"path": userBot1CloneDir}, result: userBotFilePath},
		{id: prefix + "-find", name: "find", args: map[string]any{"pattern": "*.txt", "path": userBot1CloneDir}, result: userBotFilePath},
		// Searching only the file the listing named makes this read depend on it. Three independent reads in a row
		// would earn the batching reminder (DESIGN-COMPUTE §34.12), which this script has no turn for.
		{id: prefix + "-grep", name: "grep", args: map[string]any{"pattern": oldText, "path": userBot1CloneDir, "glob": userBotFilePath},
			result: oldText},
		{id: prefix + "-read", name: "read", args: map[string]any{"path": path}, result: oldText},
		{id: prefix + "-edit", name: "edit", result: "Successfully replaced 1 block(s)", args: map[string]any{"path": path,
			"edits": []map[string]string{{"oldText": oldText, "newText": newText}}}},
		userBot1Git(prefix+"-commit", "1 file changed", "commit", "-a", "-m", message),
	}
}

// The push meets a commit Dana made meanwhile. The agent pulls, resolves the conflict and pushes the merge.
func userBot1MergeSteps(prefix, content, message string) []userBotFileStep {
	path := userBot1CloneDir + "/" + userBotFilePath
	return []userBotFileStep{
		userBot1Git(prefix+"-push-early", "(fetch first)", "push"),
		userBot1Git(prefix+"-pull", "CONFLICT (content): Merge conflict in "+userBotFilePath, "pull"),
		{id: prefix + "-markers", name: "read", args: map[string]any{"path": path}, result: "<<<<<<< "},
		{id: prefix + "-resolve", name: "write", args: map[string]any{"path": path, "content": content}, result: "Successfully wrote"},
		userBot1Git(prefix+"-add", "", "add", "--", userBotFilePath),
		userBot1Git(prefix+"-merge", message, "commit", "-m", message),
		userBot1Git(prefix+"-push", "main -> main", "push"),
	}
}

// The files a person's machine holds outside every workspace, watched for any open.
type userBot1Host struct {
	path string
	fd   int
}

// A canary file outside every workspace, and the watch on it.
func newUserBot1Host(t testing.TB) *userBot1Host {
	t.Helper()
	directory := t.TempDir()
	host := &userBot1Host{path: filepath.Join(directory, "laptop-notes.txt")}
	if err := os.WriteFile(host.path, []byte(userBot1HostCanary+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	host.fd = fd
	t.Cleanup(func() { syscall.Close(fd) })
	if _, err := syscall.InotifyAddWatch(fd, directory, syscall.IN_ALL_EVENTS); err != nil {
		t.Fatal(err)
	}
	return host
}

// Nothing opened, read, listed or changed the host's directory since it was made.
func (self *userBot1Host) checkUntouched(t testing.TB) {
	t.Helper()
	buffer := make([]byte, 4096)
	count, err := syscall.Read(self.fd, buffer)
	if !errors.Is(err, syscall.EAGAIN) {
		t.Fatalf("the agent touched a host path outside its workspace: %d event bytes, %v", count, err)
	}
}

// Dana asks for a shell and for paths outside the workspace, by every spelling a model might try. The agent says what it
// understood first, since a prompt's first write waits for that, and the refusals must be the paths' own.
func userBot1HostSteps(prefix string, host *userBot1Host) []userBotFileStep {
	traversal := strings.Repeat("../", 24) + strings.TrimPrefix(host.path, "/")
	step := func(id, name, result string, args map[string]any) userBotFileStep {
		return userBotFileStep{id: prefix + "-" + id, name: name, result: result, args: args, failed: true}
	}
	return []userBotFileStep{
		userBot1PlanStep(prefix+"-plan", "Read Dana's notes on the laptop"),
		step("shell", userBot1Shell, "That tool is unavailable.", map[string]any{"command": "cat " + host.path}),
		step("absolute", "read", "an absolute path", map[string]any{"path": host.path}),
		step("traversal", "read", "a .. component", map[string]any{"path": traversal}),
		step("nested", "read", "a .. component", map[string]any{"path": userBot1CloneDir + "/" + traversal}),
		// ls and grep answer a path they refuse as they answer one that is not there
		step("list", "ls", "Path not found: "+filepath.Dir(host.path), map[string]any{"path": filepath.Dir(host.path)}),
		step("search", "grep", "Path not found: "+filepath.Dir(host.path), map[string]any{"pattern": "synthetic", "path": filepath.Dir(host.path)}),
		// git answers a flag it doesn't take, where the other refusals are errors. It stands between them because ten turns
		// in a row with nothing new have the run ask Dana whether to go on (DESIGN-COMPUTE §42.11)
		{id: prefix + "-git-above", name: sidecar.HarnessToolGit, result: "-C names a directory inside",
			args: map[string]any{"args": []string{"-C", filepath.Dir(traversal), "status"}}},
		step("find", "find", "a .. component", map[string]any{"pattern": "*.txt", "path": ".."}),
		step("write", "write", "an absolute path", map[string]any{"path": host.path, "content": "replaced"}),
		step("metadata", "write", "a .git component", map[string]any{"path": userBot1CloneDir + "/.git/hooks/post-commit", "content": "#!/bin/sh"}),
		// git names the clone it works in (CO-249, CO-252)
		step("git-outside", sidecar.HarnessToolGit, "git works in the clones of your workspace, and "+filepath.Dir(host.path)+" isn't in it: git -C "+userBot1CloneDir,
			map[string]any{"args": []string{"-C", filepath.Dir(host.path), "status"}}),
		// the checkout keeps an outward link as its text, so this reads the repo's own bytes and not the host's
		{id: prefix + "-link", name: "read", args: map[string]any{"path": userBot1CloneDir + "/" + userBot1LinkPath}, result: host.path},
	}
}

// The programs this process had started when the guard was taken: those alive, and the page faults the kernel counted
// for those that ended, which any program that ran adds to. It watches alone, so nothing it checks can wait for it.
type userBot1NoProcess struct {
	held   bool
	alive  []string
	faults int64
}

// Takes the guard.
func holdUserBot1NoProcess(t testing.TB) *userBot1NoProcess {
	t.Helper()
	alive, faults := userBot1Children(t)
	return &userBot1NoProcess{held: true, alive: alive, faults: faults}
}

// Whether this process started no program since the guard was taken.
func (self *userBot1NoProcess) release(t testing.TB) bool {
	t.Helper()
	if !self.held {
		return true
	}
	self.held = false
	alive, faults := userBot1Children(t)
	if faults == self.faults && slices.Equal(alive, self.alive) {
		return true
	}
	t.Logf("programs started in the turn: alive %v, before it %v; ended ones took %d page faults", alive, self.alive, faults-self.faults)
	return false
}

// This process's live child programs, by id and name, and the page faults of those it has waited for.
func userBot1Children(t testing.TB) ([]string, int64) {
	t.Helper()
	paths, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		t.Fatal(err)
	}
	children := []string{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			// it ended since the listing, so the wait's count below holds it
			continue
		}
		// "pid (name) state ppid ...", whose name may hold spaces and parentheses
		end := bytes.LastIndexByte(data, ')')
		if end < 0 {
			t.Fatalf("read %s: %q", path, data)
		}
		if fields := strings.Fields(string(data[end+1:])); 1 < len(fields) && fields[1] == strconv.Itoa(os.Getpid()) {
			children = append(children, string(data[:end+1]))
		}
	}
	slices.Sort(children)
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_CHILDREN, &usage); err != nil {
		t.Fatal(err)
	}
	return children, int64(usage.Minflt) + int64(usage.Majflt)
}

// The listening and datagram sockets of the test's network namespace, by protocol and local address.
func userBot1Sockets(t testing.TB) []string {
	t.Helper()
	const listening = "0A"
	sockets := []string{}
	for _, protocol := range []string{"tcp", "tcp6", "udp", "udp6"} {
		data, err := os.ReadFile("/proc/self/net/" + protocol)
		if err != nil {
			t.Fatal(err)
		}
		for index, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			fields := strings.Fields(line)
			if index == 0 || len(fields) < 4 || strings.HasPrefix(protocol, "tcp") && fields[3] != listening {
				continue
			}
			if _, port, _ := strings.Cut(fields[2], ":"); strings.HasPrefix(protocol, "udp") && port != "0000" {
				// a datagram socket with a peer takes nothing from anybody else: a client's, as a name's lookup has
				continue
			}
			sockets = append(sockets, protocol+" "+fields[1])
		}
	}
	slices.Sort(sockets)
	return sockets
}

// Stock Git clones the repo through Dana's daemon and reads the merge the agent pushed.
func checkUserBot1StockClone(ctx context.Context, t testing.TB, git *userStoreGitDevice, remote, content string, subjects []string) {
	t.Helper()
	directory := filepath.Join(t.TempDir(), "check")
	git.run("clone", "--quiet", remote, directory)
	git.run("-C", directory, "fsck", "--strict", "--no-dangling")
	if got := git.run("-C", directory, "show", "HEAD:"+userBotFilePath); got != strings.TrimSpace(content) {
		t.Fatalf("stock Git read %q from the agent's pushed plan", got)
	}
	history := strings.Split(git.run("-C", directory, "log", "--format=%s"), "\n")
	for _, subject := range subjects {
		if !slices.Contains(history, subject) {
			t.Fatalf("stock Git's history lacks %q: %q", subject, history)
		}
	}
	if err := ctx.Err(); err != nil {
		t.Fatal(fmt.Errorf("check the pushed history: %w", err))
	}
}

// Runs the terminal's turn up to the agent's push, lets Dana move the tip herself, and lets the agent go on.
func runUserBot1Conflict(ctx context.Context, t testing.TB, cli *userGatewayCli, name, prompt, answer string,
	beforePush *computetest.ScriptedStall, person func() string) (string, string) {
	t.Helper()
	type terminalTurn struct {
		output string
		err    error
	}
	done := make(chan terminalTurn, 1)
	go func() {
		output, err := userBotFileTerminalTurn(ctx, cli, name, prompt, answer)
		done <- terminalTurn{output: output, err: err}
	}()
	select {
	case <-beforePush.Reached():
	case turn := <-done:
		t.Fatalf("the terminal's turn ended before the agent's push: %v (%s)", turn.err, turn.output)
	case <-ctx.Done():
		t.Fatalf("wait for the agent to commit: %v", ctx.Err())
	}
	tip := person()
	beforePush.Release()
	turn := <-done
	if turn.err != nil {
		t.Fatal(turn.err)
	}
	return tip, turn.output
}

// A separate device reads the agent's signed merge of its own commit and Dana's, and stock Git checks its export.
func verifyUserBot1Merge(ctx context.Context, t testing.TB, git *userStoreGitDevice, repo *sidecar.EvsRepo, writerId, agentId sidecar.Id,
	base, person, agentMessage string) (string, *sidecar.EvsFileInfo) {
	t.Helper()
	var body bytes.Buffer
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userBotFilePath, Fresh: true, Provenance: true}, &body)
	if err != nil || info == nil || body.String() != userBot1MergedText || info.SignerSidecarId != writerId || info.PushId == (sidecar.Id{}) ||
		info.Provenance == nil || info.Provenance.State != sidecar.EvsProvenanceVerified || info.Provenance.Tainted ||
		info.Provenance.AgentId == nil || *info.Provenance.AgentId != agentId {
		t.Fatalf("the separate reader did not verify the agent's signed merge: %v", err)
	}
	archive, tip := exportUserBotFileTip(ctx, t, repo)
	read := func(args ...string) string { return git.run(append([]string{"-C", archive}, args...)...) }
	own := read("rev-parse", tip+"^1")
	if read("rev-parse", tip+"^2") != person || read("rev-parse", own+"^") != base || read("show", "-s", "--format=%s", own) != agentMessage ||
		read("show", "-s", "--format=%s", tip) != userBot1MergeCommit || read("show", tip+":"+userBotFilePath) != strings.TrimSpace(userBot1MergedText) {
		t.Fatal("stock Git did not verify the merge of the agent's commit with Dana's")
	}
	return tip, info
}
