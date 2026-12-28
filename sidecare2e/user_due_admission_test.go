//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-23: a job starts where its measured peak fits, and a writer child where
// its copy fits. The memory figures are the spec's own. Copies are really made
// on disk, so every storage figure of the spec is one thousandth of its size.
// Only the measured image's own build gives an agent in a container git and
// files, so the writers work on a second host, with build1's volume and cores
// and no shell.
package sidecare2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	due23Gib = int64(1024 * 1024 * 1024)
	due23Mib = int64(1024 * 1024)
	// The cores of each host, of which fewer than three quarters may be writers.
	due23Cores = 8
	due23Repo  = "app"
)

// A worker that ends as its gate says: with its work done, or as one the
// kernel killed for memory.
const due23Worker = `#!/bin/bash
root=$(cd "$(dirname "$0")/.." && pwd)
read -r _ _ _ _ group _ < /proc/$$/stat
echo "begin $1 $2 $group" > "$root/events"
read -r word < "$root/gates/$1"
[ "$word" = oom ] && kill -KILL $$
echo "end $1 $2 $group" > "$root/events"
`

// The enclave's shell with the kernel's memory accounting, which a container
// of directories does not have: the test says which command it killed.
type due23Shell struct {
	*dueHostShell

	killLock sync.Mutex
	kills    map[string]int64
}

var _ sidecar.HarnessContainer = (*due23Shell)(nil)

// See sidecar.HarnessContainer.
func (self *due23Shell) Exec(ctx context.Context, spec *sidecar.EnclaveContainerExec) (sidecar.EnclaveContainerProcess, error) {
	process, err := self.dueHostShell.Exec(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &due23Process{EnclaveContainerProcess: process, shell: self, line: spec.Argv[len(spec.Argv)-1]}, nil
}

// Kill the worker of the running command line for memory, at its peak.
func (self *due23Shell) oom(t testing.TB, line, gate string, peak int64) {
	t.Helper()
	func() {
		self.killLock.Lock()
		defer self.killLock.Unlock()
		self.kills[line] = peak
	}()
	if _, err := self.gates[gate].WriteString("oom\n"); err != nil {
		t.Fatal(err)
	}
}

// One command, with what the kernel counted for it.
type due23Process struct {
	sidecar.EnclaveContainerProcess
	shell *due23Shell
	line  string
}

var _ sidecar.EnclaveContainerMemoryKill = (*due23Process)(nil)

// See sidecar.EnclaveContainerMemoryKill.
func (self *due23Process) MemoryKill() (int64, bool) {
	self.shell.killLock.Lock()
	defer self.shell.killLock.Unlock()
	peak, killed := self.shell.kills[self.line]
	delete(self.shell.kills, self.line)
	return peak, killed
}

// Read the JSON a tool answered. An untrusted answer comes between its marks,
// and the last answer of a turn is followed by the turn's meter.
func dueToolAnswer(text string, answer any) error {
	at := strings.IndexByte(text, '{')
	if at < 0 {
		return fmt.Errorf("no answer in %q", text)
	}
	return json.NewDecoder(strings.NewReader(text[at:])).Decode(answer)
}

// The jobs an agent was told of, by the call that started each.
func due23Jobs(t testing.TB, model *computetest.ScriptedModel) map[string]string {
	t.Helper()
	jobs := map[string]string{}
	calls := model.Calls()
	for _, message := range calls[len(calls)-1].Request.Messages {
		var view struct {
			Job  string `json:"job"`
			Call string `json:"call"`
		}
		if message != nil && message.Role == sidecar.InferRoleTool && dueToolAnswer(message.Text(), &view) == nil && view.Job != "" {
			jobs[view.Call] = view.Job
		}
	}
	return jobs
}

// A turn that waits for the jobs these calls started.
func due23JobWait(t testing.TB, model *computetest.ScriptedModel, callIds ...string) *dueCapacityTurn {
	return &dueCapacityTurn{name: sidecar.HarnessToolJobWait, args: "{}", late: func() string {
		jobs := due23Jobs(t, model)
		var ids []string
		for _, callId := range callIds {
			if jobs[callId] == "" {
				t.Fatalf("the agent was told of the jobs %v, none of them %s", jobs, callId)
			}
			ids = append(ids, jobs[callId])
		}
		return due23Args(t, map[string]any{"ids": ids, "mode": "all", "timeout_ms": (30 * time.Minute).Milliseconds()})
	}}
}

// A tool call's arguments.
func due23Args(t testing.TB, args map[string]any) string {
	t.Helper()
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The capacity waits of one call for a resource of host, as a surface showed
// them. Each names the host and what it lacks.
func due23Waits(view *dueHostView, host *dueHostDevice, resource, callId string) int {
	count := 0
	for _, event := range view.eventsOf(sidecar.HarnessEventWait) {
		if dueHostWait(event, "host "+host.id().String()+": "+resource) && event.Wait().CallId == callId {
			count++
		}
	}
	return count
}

// Dana's hosts, her surfaces and build1's shell, for the three agents of the
// journey.
type due23Case struct {
	world  *dueHostWorld
	laptop *dueHostDevice
	build1 *dueHostDevice
	// The host of the writers.
	depot *dueHostDevice
	app   *dueHostView
	// The two hosts as the laptop's app names them.
	names map[*dueHostDevice]string
	shell *due23Shell

	stateLock sync.Mutex
	// build1's memory beside its commands, and the depot's storage beside its
	// writers' copies.
	available int64
	free      int64
	// The agents' workspaces that are not a writer's copy.
	kept map[string]bool
}

// The bytes the writers' copies hold on the depot's disk.
func (self *due23Case) copies(t testing.TB) int64 {
	var held int64
	for _, name := range self.copyNames(t) {
		filepath.WalkDir(filepath.Join(self.depot.workspaces, name), func(_ string, entry fs.DirEntry, err error) error {
			// a copy may be removed while it is read
			if err == nil && entry.Type().IsRegular() {
				if info, err := entry.Info(); err == nil {
					held += info.Size()
				}
			}
			return nil
		})
	}
	return held
}

// The writers' workspaces on the depot that hold a copy. A writer that waits
// for its host has an empty one.
func (self *due23Case) copyNames(t testing.TB) []string {
	return slices.DeleteFunc(self.workspaces(t), func(name string) bool {
		entries, err := os.ReadDir(filepath.Join(self.depot.workspaces, name))
		// one may be removed meanwhile
		return err != nil || len(entries) == 0
	})
}

// The writers' workspaces on the depot.
func (self *due23Case) workspaces(t testing.TB) []string {
	workspaces, err := userWorkspacesIn(self.depot.workspaces)
	if err != nil {
		t.Errorf("read the depot's workspaces: %v", err)
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var names []string
	for _, workspace := range workspaces {
		if name := filepath.Base(workspace); !self.kept[name] {
			names = append(names, name)
		}
	}
	return names
}

// Take every workspace there is now as no writer's copy.
func (self *due23Case) keep(t testing.TB) {
	t.Helper()
	names := self.workspaces(t)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, name := range names {
		self.kept[name] = true
	}
}

// Set the memory build1 has beside its commands, and have it reported.
func (self *due23Case) memory(ctx context.Context, t testing.TB, available int64) {
	t.Helper()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.available = available
	}()
	self.world.sample(ctx, t, self.build1)
}

// What each command of the journey holds while it runs.
func due23Use(line string) int64 {
	switch {
	case strings.Contains(line, "make integration"):
		// 12 GiB with the 15% a measured peak is counted with
		return 12 * due23Gib * 100 / 115
	case strings.Contains(line, "make db"):
		return 6 * due23Gib
	case strings.Contains(line, "make lint"):
		return 2 * due23Gib
	case strings.Contains(line, "make giant"):
		return 26 * due23Gib
	}
	return 0
}

// Launch one agent on host from Dana's laptop, and prompt it.
func (self *due23Case) launch(ctx context.Context, t testing.TB, host *dueHostDevice, name, prompt string, tools ...string) sidecar.HarnessAgent {
	t.Helper()
	return host.agent(t, self.app.launch(ctx, t, host, name, prompt, append(tools, sidecar.AgentToolWorkPlan)...))
}

// The turn that writes down what a prompt asks for, which comes before its
// first change (§33.6). The one step makes nothing the Harness could check.
func due23Plan(t testing.TB, goal string) *dueCapacityTurn {
	t.Helper()
	return &dueCapacityTurn{name: sidecar.AgentToolWorkPlan, args: due23PlanArgs(t, goal)}
}

// A plan of one step that makes nothing the Harness could check.
func due23PlanArgs(t testing.TB, goal string) string {
	t.Helper()
	return due23Args(t, map[string]any{"goal": goal, "done": "The task is done.", "first_pass": []string{"work"}, "deadline": "5 hours",
		"steps": []map[string]any{{"id": "work", "title": goal, "state": "doing"}}})
}

// DUE-23. Dana's agent on build1, her enclave of 32 GB, starts jobs, and one on
// the host beside it writer children. A job waits for the memory its measured
// peak needs, a writer for the storage its copy needs, and each such wait names
// the host and what it lacks.
func TestE2eUserDue23(t *testing.T) {
	qualification := readDueCapacityQualification(t, "DUE-23")
	closing := newDueCaseClose(t, "DUE-23")
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		t.Skip("requires the built ur CLI in UR_START3_CLI")
	}
	binDir := t.TempDir()
	for _, name := range []string{"ur", "git-remote-ur"} {
		if err := os.Symlink(executable, filepath.Join(binDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	shell := &due23Shell{dueHostShell: newDueHostShell(t, "integration", "db", "lint", "giant"), kills: map[string]int64{}}
	build, depot := defaultDueHostSettings("build1"), defaultDueHostSettings("depot")
	for _, host := range []*dueHostSettings{build, depot} {
		host.Physical, host.Logical = due23Cores, due23Cores
		host.Memory, host.Available = 32*due23Gib, 30*due23Gib
		host.Storage, host.Free = 100*due23Mib, 50*due23Mib
	}
	// Something else on build1 holds the rest until the journey gives it back.
	build.Available = 14 * due23Gib
	settings := defaultDueHostWorldSettings("dana-due23")
	settings.Closing = closing
	settings.Hosts = append(settings.Hosts, build, depot, defaultDueHostSettings("studio"))
	settings.ContextWindow = 256 * 1024
	settings.Configure = func(host string, settings *sidecar.SidecarSettings) {
		// Git names a hosted repo by the network's label below this root.
		settings.UserRoot = userStoreLabelRoot
		if host == build.Name {
			settings.Harness.SetContainerForTest(shell)
		}
	}
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		private := world.private
		self := &due23Case{world: world, laptop: world.hosts["laptop"], build1: world.hosts["build1"], depot: world.hosts["depot"], shell: shell,
			available: build.Available, free: depot.Free, kept: map[string]bool{}, names: map[*dueHostDevice]string{}}
		shell.file(t, "bin/hungry", due23Worker, 0o755)
		for _, name := range []string{"integration", "db", "lint", "giant"} {
			shell.file(t, name+"/Makefile", fmt.Sprintf("%s:\n\t@../bin/hungry %s %s\n\t@echo '%s passed'\n", name, name, name, name), 0o644)
		}
		self.build1.host.following(func(sample *sidecar.HarnessHostSample) {
			state, _, _ := shell.state()
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			sample.Available = self.available
			for _, command := range state.running() {
				sample.Available = max(0, sample.Available-due23Use(command.Line))
			}
		})
		self.depot.host.following(func(sample *sidecar.HarnessHostSample) {
			held := self.copies(t)
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			sample.Volumes[0].Free = max(0, self.free-held)
		})
		desk := self.laptop.openDesk(ctx, t, "due23")
		self.app = newDueHostView(t, "laptop", desk.app)
		self.app.registerKey(t)
		desk.skipReview(ctx, t)
		world.links.join(t, self.laptop.device.Sidecar())
		for _, host := range []*dueHostDevice{self.build1, self.depot} {
			world.links.join(t, host.device.Sidecar())
			self.names[host] = self.app.manage(t, host)
		}

		self.checkJobs(ctx, t, private("DUE-23 jobs prompt"))
		qualification.dropLinks(t, world, self.depot, func() { self.names[self.depot] = self.app.manage(t, self.depot) })
		self.checkCopies(ctx, t, private, gitBinary, binDir)
		for host := range self.names {
			if left := host.model.Remaining(); left != 0 {
				t.Fatalf("%d of the %s's scripted answers were never asked for", left, host.name)
			}
		}
		if state, _, err := shell.state(); err != nil || len(state.running()) != 0 {
			t.Fatalf("commands left on build1: %+v, %v", state.running(), err)
		}
		self.app.says(t, closing, "The integration tests passed.", "The three pages are written.")
		world.finish(ctx, t)
		qualification.completed = true
	})
}

// Steps 1 and 4, both holds on memory, and the job no host can hold. Work that
// runs alone, the agent's own model call too, is measured by what is available
// before it and while it runs. So the memory beside build1's jobs only grows.
func (self *due23Case) checkJobs(ctx context.Context, t testing.TB, private string) {
	t.Helper()
	const integration, db, lint, giant = "cd integration && make integration", "cd db && make db", "cd lint && make lint", "cd giant && make giant"
	model, shell, app := self.build1.model, self.shell, self.app
	plan := due23Plan(t, "Run the integration tests")
	// The commands of one turn reach the host in no order, so each that has to
	// come behind another is a turn of its own.
	first, behind := dueShellTurn(t, "first", integration), dueShellTurn(t, "behind", lint)
	firstWait := due23JobWait(t, model, "first-000", "behind-000")
	other, fit := dueShellTurn(t, "other", db), dueShellTurn(t, "fit", integration, lint)
	fitWait := due23JobWait(t, model, "other-000", "fit-000", "fit-001")
	beside, kill := dueShellTurn(t, "beside", lint), dueShellTurn(t, "kill", integration)
	killWait := due23JobWait(t, model, "beside-000", "kill-000")
	large, largeWait := dueShellTurn(t, "large", giant), due23JobWait(t, model, "large-000")
	never := dueShellTurn(t, "never", giant)
	end := &dueCapacityTurn{text: "The integration tests passed."}
	turns := []*dueCapacityTurn{plan, first, behind, firstWait, other, fit, fitWait, beside, kill, killWait, large, largeWait, never, end}
	prompt := "Run the integration tests. " + private
	seen := len(model.Calls())
	scriptDueCapacityTurns(t, model, "due23", prompt, turns)
	began := func(name string, count int) func(*dueShellState) bool {
		return func(state *dueShellState) bool { return state.Begun[name] == count }
	}
	// The agent's own next turn waits without a call.
	const nextTurn = ""
	waits := func(callId string, count int) {
		t.Helper()
		app.awaitWhere(ctx, t, fmt.Sprintf("call %q waiting for build1's memory", callId), func(event *sidecar.HarnessEvent) bool {
			return dueHostWait(event, "host "+self.build1.id().String()+": memory") && event.Wait().CallId == callId
		}, count)
	}
	still := func(name string, count int) {
		t.Helper()
		if state, _, _ := shell.state(); state.Begun[name] != count {
			t.Fatalf("make %s began %d times, want %d", name, state.Begun[name], count)
		}
	}
	// Let the running command of name end, and have build1 report the room.
	finish := func(name string) {
		t.Helper()
		shell.release(t, name, 1)
		shell.await(ctx, t, "the end of make "+name, func(state *dueShellState) bool {
			return !slices.ContainsFunc(state.running(), func(command dueShellCommand) bool { return strings.Contains(command.Line, "make "+name) })
		})
		self.world.sample(ctx, t, self.build1)
	}

	// Nothing like it was ever measured on Dana's hosts, so the first runs alone.
	agent := self.launch(ctx, t, self.build1, "dana-checks", prompt, "bash", sidecar.HarnessToolJobWait)
	plan.await(ctx, t, "its plan")
	plan.release()
	// Not even the agent's next turn, on the model build1 serves, starts beside it.
	first.await(ctx, t, "its first command")
	first.release()
	shell.await(ctx, t, "the integration tests", began("integration", 1))
	waits(nextTurn, 1)
	self.world.sample(ctx, t, self.build1)
	finish("integration")
	// The lint needs 2 GB and there are 14. It was never measured, so it counts
	// as the largest command that was.
	behind.await(ctx, t, "the lint after them")
	behind.release()
	waits("behind-000", 1)
	self.world.sample(ctx, t, self.build1)
	still("lint", 0)
	self.memory(ctx, t, 20*due23Gib)
	shell.await(ctx, t, "the lint once a guess of 12 GB fits", began("lint", 1))
	self.world.sample(ctx, t, self.build1)
	finish("lint")
	firstWait.await(ctx, t, "the wait for its first commands")
	firstWait.release()

	// Step 1. The database takes 6 of 20 GB. With the 14 left the integration
	// tests would break the 3.2 GB of headroom, and the lint behind them starts.
	other.await(ctx, t, "the database")
	other.release()
	shell.await(ctx, t, "the database", began("db", 1))
	self.world.sample(ctx, t, self.build1)
	fit.await(ctx, t, "the integration tests and the lint")
	fit.release()
	shell.await(ctx, t, "the lint past the integration tests", began("lint", 2))
	waits("fit-000", 1)
	finish("lint")
	still("integration", 1)
	finish("db")
	shell.await(ctx, t, "the integration tests with 20 GB available", began("integration", 2))
	finish("integration")
	fitWait.await(ctx, t, "the wait for its checks")
	fitWait.release()

	// Step 4. Killed for memory at its 12 GB, it counts as 14.4 GB and queues
	// again. Beside the lint 12.5 GB are left over the headroom, and 16.8 after.
	beside.await(ctx, t, "the lint beside the tests that are killed")
	beside.release()
	shell.await(ctx, t, "the lint", began("lint", 3))
	self.world.sample(ctx, t, self.build1)
	kill.await(ctx, t, "the tests that are killed")
	kill.release()
	shell.await(ctx, t, "the integration tests beside the lint", began("integration", 3))
	queued := due23Waits(app, self.build1, "memory", "kill-000")
	shell.oom(t, integration, "integration", due23Use(integration))
	waits("kill-000", queued+1)
	self.world.sample(ctx, t, self.build1)
	still("integration", 3)
	finish("lint")
	shell.await(ctx, t, "the integration tests again", began("integration", 4))
	finish("integration")
	killWait.await(ctx, t, "the wait for the tests that were killed")
	killWait.release()

	// Also: 26 GB measured count as 29.9, which not even an idle build1 has.
	large.await(ctx, t, "the giant")
	self.memory(ctx, t, 31*due23Gib)
	large.release()
	shell.await(ctx, t, "the giant", began("giant", 1))
	self.world.sample(ctx, t, self.build1)
	finish("giant")
	largeWait.await(ctx, t, "the wait for the giant")
	largeWait.release()
	never.await(ctx, t, "the giant again")
	never.release()
	end.await(ctx, t, "its last words")
	end.release()
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	calls := model.Calls()[seen:]
	if len(calls) != len(turns) {
		t.Fatalf("Dana's agent made %d model calls, want %d", len(calls), len(turns))
	}
	// Its 26 GB were measured beside the agent's own next turn, which held some
	// of what build1 had less.
	said := dueCapacityRequest(t, calls[len(calls)-1])
	var needs int64
	if _, text, ok := strings.Cut(said, "no host fits the required memory ("); ok {
		fmt.Sscan(text, &needs)
	}
	if most := 26*due23Gib*115/100 + 1; needs <= most-due23Gib || needs > most {
		t.Errorf("a job no host can hold was said to need %d bytes, want nearly %d:\n%s", needs, most, said)
	}
	// The killed job is one job to its agent, and it passed.
	for i, turn := range turns {
		count := map[*dueCapacityTurn]int{firstWait: 2, fitWait: 3, killWait: 2, largeWait: 1}[turn]
		if count == 0 {
			continue
		}
		var passed struct {
			Settled []struct {
				Call   string `json:"call"`
				Result string `json:"result"`
				Error  bool   `json:"error"`
			} `json:"settled"`
		}
		// The Harness's own notes may follow the answer.
		var text string
		for _, message := range slices.Backward(calls[i+1].Request.Messages) {
			if message.Role == sidecar.InferRoleTool {
				text = message.Text()
				break
			}
		}
		if err := dueToolAnswer(text, &passed); err != nil || len(passed.Settled) != count {
			t.Fatalf("the wait of turn %d was answered %s, %v", i, text, err)
		}
		for _, job := range passed.Settled {
			if job.Error || !strings.Contains(job.Result, `"exit_code":0`) || !strings.Contains(job.Result, " passed") {
				t.Fatalf("the job of %s ended %+v", job.Call, job)
			}
		}
	}
	state, _, err := shell.state()
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, command := range state.Commands {
		lines = append(lines, command.Line)
	}
	if want := []string{integration, lint, db, lint, integration, lint, integration, integration, giant}; !slices.Equal(lines, want) {
		t.Fatalf("build1 started %q, want %q", lines, want)
	}
	self.world.checkRecord(ctx, t, self.laptop.record, self.build1, agent, calls, "The integration tests passed.")
}

// One writer child of an agent on the depot.
type due23Writer struct {
	name    string
	started *computetest.ScriptedStall
	ended   *computetest.ScriptedStall
}

// Script count writers, each held before its first change and before its last
// words, and answer the calls that launch them.
func (self *due23Case) writers(t testing.TB, prefix string, count int) ([]*due23Writer, []*computetest.ScriptedToolCall) {
	t.Helper()
	var writers []*due23Writer
	var launches []*computetest.ScriptedToolCall
	for i := range count {
		name := fmt.Sprintf("%s-%d", prefix, i+1)
		writer := &due23Writer{name: name, started: computetest.NewScriptedStall(0), ended: computetest.NewScriptedStall(0)}
		task := "Write the page of " + name + "."
		page := due23Repo + "/pages/" + name + ".md"
		usage := &sidecar.InferUsage{InputTokens: 40, OutputTokens: 8}
		for _, turn := range []*computetest.ScriptedTurn{
			{Match: &computetest.ScriptedMatch{AfterUserText: task}, Stall: writer.started, Usage: usage, ToolCalls: []*computetest.ScriptedToolCall{
				{Id: "plan-" + name, Name: sidecar.AgentToolWorkPlan, Arguments: due23PlanArgs(t, task)}}},
			{Match: &computetest.ScriptedMatch{AfterToolCallId: "plan-" + name}, Usage: usage, ToolCalls: []*computetest.ScriptedToolCall{
				{Id: "write-" + name, Name: "write", Arguments: due23Args(t, map[string]any{"path": page, "content": "The page of " + name + ".\n"})}}},
			{Match: &computetest.ScriptedMatch{AfterToolCallId: "write-" + name}, Stall: writer.ended, Usage: usage, Text: []string{name + " is written."}},
		} {
			if err := self.depot.model.Script(turn); err != nil {
				t.Fatal(err)
			}
		}
		writers = append(writers, writer)
		launches = append(launches, due23Launch(t, name, task, page))
	}
	return writers, launches
}

// The call that launches one writer of page.
func due23Launch(t testing.TB, name, task, page string) *computetest.ScriptedToolCall {
	t.Helper()
	return &computetest.ScriptedToolCall{Id: "launch-" + name, Name: sidecar.HarnessToolAgentLaunch, Arguments: due23Args(t, map[string]any{
		"name": name, "model": computetest.ScriptedModelDefaultName, "instructions": task, "paths": []string{page},
		"tools": []string{"read", "write", "edit", sidecar.HarnessToolGit, sidecar.AgentToolWorkPlan}})}
}

// Wait until the writer asks for its first words, which it does once its copy
// is made.
func (self *due23Writer) awaitStart(ctx context.Context, t testing.TB) {
	t.Helper()
	select {
	case <-self.started.Reached():
	case <-ctx.Done():
		t.Fatalf("%s never started: %v", self.name, ctx.Err())
	}
}

// Let the writer write its page and end.
func (self *due23Writer) finish() {
	self.started.Release()
	self.ended.Release()
}

// Add an agent's turns, each after the one before, whatever it is shown. The
// messages its jobs and children send come between them.
func due23Script(t testing.TB, model *computetest.ScriptedModel, prefix, prompt string, turns []*dueCapacityTurn) {
	t.Helper()
	for i, turn := range turns {
		turn.stall = computetest.NewScriptedStall(0)
		scripted := &computetest.ScriptedTurn{Stall: turn.stall, Usage: &sidecar.InferUsage{InputTokens: 40, OutputTokens: 8}}
		if i == 0 {
			scripted.Match = &computetest.ScriptedMatch{AfterUserText: prompt}
		}
		if turn.name != "" {
			turn.calls = []*computetest.ScriptedToolCall{{Id: fmt.Sprintf("%s-%02d", prefix, i), Name: turn.name, Arguments: turn.args}}
		}
		if turn.late != nil {
			turn.text = "Next."
		}
		if turn.text != "" {
			scripted.Text = []string{turn.text}
		}
		scripted.ToolCalls = turn.calls
		if err := model.Script(scripted); err != nil {
			t.Fatal(err)
		}
	}
}

// A turn that waits for one child's end.
func due23AgentWait(t testing.TB, name string) *dueCapacityTurn {
	t.Helper()
	return &dueCapacityTurn{name: sidecar.HarnessToolAgentWait,
		args: due23Args(t, map[string]any{"agent": name, "timeout_ms": (30 * time.Minute).Milliseconds()})}
}

// A git call in an agent's clone.
func due23Git(t testing.TB, args ...string) *dueCapacityTurn {
	t.Helper()
	return &dueCapacityTurn{name: sidecar.HarnessToolGit, args: due23Args(t, map[string]any{"args": args})}
}

// Steps 2 and 3, the storage hold and the cap on writers.
func (self *due23Case) checkCopies(ctx context.Context, t testing.TB, private func(string) string, gitBinary, binDir string) {
	t.Helper()
	world, model := self.world, self.depot.model
	phone, _ := world.openPhone(ctx, t)
	studio := newUserStoreGitDevice(ctx, t, world.hosts["studio"].device, gitBinary, binDir)
	label := userStoreDeviceLabel(ctx, t, self.depot.device)
	// Dana's repo, with one incompressible file of just under 10 MB. A copy
	// holds it twice, as the file and as git's object.
	seed := func(name string, size int64) string {
		t.Helper()
		bound := userStoreCreateRepo(ctx, t, world.network, phone.app.GetEvs(), name)
		userStoreCatchUp(ctx, t, phone)
		repoId, err := sidecar.ParseId(bound.String())
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world.world, world.network, repoId)
		remote := "ur://" + label + "/id:" + bound.String()
		studio.cloneDir = filepath.Join(filepath.Dir(studio.cloneDir), name)
		studio.run("clone", "--quiet", remote, studio.cloneDir)
		studio.mount(repoId, "Dana")
		// a fixed seed: the same bytes on every run, which no compression makes smaller
		data := make([]byte, size)
		rand.NewChaCha8([32]byte{23}).Read(data)
		readme := private("DUE-23 " + name)
		for path, content := range map[string][]byte{"README.md": []byte(readme), "assets.bin": data} {
			if err := os.WriteFile(filepath.Join(studio.cloneDir, path), content, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		studio.git("add", "-A")
		studio.git("commit", "--quiet", "-m", "Start the "+name)
		studio.git("push", "origin", "HEAD:refs/heads/main")
		self.world.settings.Closing.Screens().Showed("studio", name, studio.git("show", "HEAD:README.md"))
		self.world.settings.Closing.Screens().Says("studio", name, readme)
		return remote
	}
	remote := seed("site", 10*due23Mib-128*1024)

	writers, launches := self.writers(t, "writer", 3)
	plan, clone := due23Plan(t, "Write the three pages"), due23Git(t, "clone", remote, due23Repo)
	launch, launchThird := &dueCapacityTurn{calls: launches[:2]}, &dueCapacityTurn{calls: launches[2:]}
	firstEnd := due23AgentWait(t, writers[0].name)
	var branch string
	fetch, merge := due23Git(t), due23Git(t)
	fetch.late = func() string {
		calls := model.Calls()
		messages := calls[len(calls)-1].Request.Messages
		var ended struct {
			Branches []struct {
				Branch string `json:"branch"`
				Status string `json:"status"`
			} `json:"branches"`
		}
		for _, message := range slices.Backward(messages) {
			if message.Role == sidecar.InferRoleTool {
				if err := dueToolAnswer(message.Text(), &ended); err != nil {
					t.Fatalf("the first writer's answer was %s: %v", message.Text(), err)
				}
				break
			}
		}
		if len(ended.Branches) != 1 || ended.Branches[0].Status != "pushed" {
			t.Fatalf("the first writer's branches are %+v", ended.Branches)
		}
		branch = ended.Branches[0].Branch
		return due23Args(t, map[string]any{"args": []string{"-C", due23Repo, "fetch", "origin", branch}})
	}
	merge.late = func() string {
		return due23Args(t, map[string]any{"args": []string{"-C", due23Repo, "merge", "origin/" + branch}})
	}
	thirdCopy := due23JobWait(t, model, launches[2].Id)
	secondEnd, thirdEnd := due23AgentWait(t, writers[1].name), due23AgentWait(t, writers[2].name)
	end := &dueCapacityTurn{text: "The three pages are written."}
	turns := []*dueCapacityTurn{plan, clone, launch, launchThird, firstEnd, fetch, merge, thirdCopy, secondEnd, thirdEnd, end}
	prompt := "Write the three pages. " + private("DUE-23 writers prompt")
	due23Script(t, model, "due23-writers", prompt, turns)
	lead := self.launch(ctx, t, self.depot, "dana-writers", prompt, "read", "write", sidecar.HarnessToolGit, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait, sidecar.HarnessToolJobWait)

	// Step 2: two copies take 40 of the 50 free. The third would leave less
	// than the 10 of the reserve.
	plan.await(ctx, t, "its plan for the pages")
	plan.release()
	clone.await(ctx, t, "the clone")
	clone.release()
	launch.await(ctx, t, "its first two writers")
	self.keep(t)
	self.world.sample(ctx, t, self.depot)
	launch.release()
	writers[0].awaitStart(ctx, t)
	writers[1].awaitStart(ctx, t)
	launchThird.await(ctx, t, "its third writer")
	launchThird.release()
	self.app.awaitHostWaits(ctx, t, self.depot, "storage", 0, 1)
	self.world.sample(ctx, t, self.depot)
	copies := self.copyNames(t)
	if held := self.copies(t); len(copies) != 2 || held <= 38*due23Mib || held > 40*due23Mib {
		t.Fatalf("%d writers' copies hold %d bytes, want two of just under 20 MB", len(copies), held)
	}
	// The wait holds the launch and not the lead, which goes on once the call
	// is a job.
	world.clock.Advance(sidecar.DefaultHarnessSettings().JobForegroundLimit)
	firstEnd.await(ctx, t, "the wait for its first writer")
	firstEnd.release()

	// Step 3: the first writer's branch is pushed and merged, so its copy goes
	// and the third is made in its place.
	writers[0].finish()
	fetch.await(ctx, t, "the fetch")
	if count := len(self.copyNames(t)); count != 2 {
		t.Fatalf("%d copies are left before the first writer's branch is merged", count)
	}
	fetch.release()
	merge.await(ctx, t, "the merge")
	merge.release()
	thirdCopy.await(ctx, t, "the wait for its third writer")
	thirdCopy.release()
	awaitPassiveVaultT3(t, ctx, "the first writer's copy removed", func(context.Context) (bool, error) {
		return !slices.Contains(self.copyNames(t), copies[0]) || !slices.Contains(self.copyNames(t), copies[1]), nil
	})
	self.world.sample(ctx, t, self.depot)
	writers[2].awaitStart(ctx, t)
	if names := self.copyNames(t); len(names) != 2 {
		t.Fatalf("%d copies once the third writer started, want two", len(names))
	}
	writers[1].finish()
	writers[2].finish()
	secondEnd.await(ctx, t, "the wait for its second writer")
	secondEnd.release()
	thirdEnd.await(ctx, t, "the wait for its third writer's end")
	thirdEnd.release()
	end.await(ctx, t, "its last words")
	end.release()
	if err := lead.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	runId := lead.Run().Id()
	pushed := 0
	for _, line := range strings.Split(studio.run("ls-remote", "--heads", remote), "\n") {
		if strings.Contains(line, "refs/heads/ur/"+hex.EncodeToString(runId[:])+"/") {
			pushed++
		}
	}
	if pushed != len(writers) || !strings.HasPrefix(branch, "ur/"+hex.EncodeToString(runId[:])+"/") {
		t.Fatalf("%d writers' branches reached EVS, the first %s, want %d", pushed, branch, len(writers))
	}
	// The run's end gives back the two copies that were never merged. Her
	// laptop only shows the run, so Dana closes it on the depot.
	depot := newDueHostView(t, "depot", self.depot.openDesk(ctx, t, "due23-depot").app)
	if err := depot.view.Close(lead.Id().String()); err != nil {
		t.Fatalf("close the writers' agent: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "every copy gone with the run", func(context.Context) (bool, error) { return len(self.workspaces(t)) == 0, nil })
	self.checkWriterCap(ctx, t, seed("notes", 4*1024))
}

// Also: writers with copies of their own stay fewer than three quarters of
// the depot's eight cores, however little their copies hold.
func (self *due23Case) checkWriterCap(ctx context.Context, t testing.TB, remote string) {
	t.Helper()
	const most = due23Cores*3/4 - 1
	model := self.depot.model
	writers, launches := self.writers(t, "note", most)
	// The last never starts, so the model has no words for it.
	over := due23Launch(t, "note-over", "Write one note too many.", due23Repo+"/pages/over.md")
	plan, clone := due23Plan(t, "Write the notes"), due23Git(t, "clone", remote, due23Repo)
	launch, launchOver := &dueCapacityTurn{calls: launches}, &dueCapacityTurn{calls: []*computetest.ScriptedToolCall{over}}
	stop := &dueCapacityTurn{name: sidecar.HarnessToolJobStop, args: "{}", late: func() string {
		return due23Args(t, map[string]any{"id": due23Jobs(t, model)[over.Id]})
	}}
	last := &dueCapacityTurn{text: "The notes are written."}
	turns, ends := []*dueCapacityTurn{plan, clone, launch, launchOver, stop}, []*dueCapacityTurn{}
	for _, writer := range writers {
		ends = append(ends, due23AgentWait(t, writer.name))
	}
	turns = append(append(turns, ends...), last)
	const prompt = "Write the notes."
	due23Script(t, model, "due23-notes", prompt, turns)
	lead := self.launch(ctx, t, self.depot, "dana-notes", prompt, "read", "write", sidecar.HarnessToolGit, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait, sidecar.HarnessToolJobStop)
	plan.await(ctx, t, "its plan for the notes")
	plan.release()
	clone.await(ctx, t, "the clone of the notes")
	clone.release()
	launch.await(ctx, t, "its writers")
	self.keep(t)
	self.world.sample(ctx, t, self.depot)
	launch.release()
	for _, writer := range writers {
		writer.awaitStart(ctx, t)
	}
	launchOver.await(ctx, t, "one writer too many")
	launchOver.release()
	self.app.awaitHostWaits(ctx, t, self.depot, "CPU for writer", 0, 1)
	self.world.sample(ctx, t, self.depot)
	if count := len(self.copyNames(t)); count != most {
		t.Fatalf("%d writers have a copy on %d cores, want %d", count, due23Cores, most)
	}
	self.world.clock.Advance(sidecar.DefaultHarnessSettings().JobForegroundLimit)
	stop.await(ctx, t, "the stop of the last writer")
	stop.release()
	for i, writer := range writers {
		ends[i].await(ctx, t, "the wait for "+writer.name)
		writer.finish()
		ends[i].release()
	}
	last.await(ctx, t, "its last words")
	last.release()
	if err := lead.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
}
