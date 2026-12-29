//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-21: cores the first pass leaves idle go to its checks, then to later
// work, then to warming the build cache, and come back when it needs them.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	due21Cores = 16
	due21Gib   = int64(1024 * 1024 * 1024)
	// The build cache: Go names an object's directory for its first byte.
	due21Shards      = 256
	due21ShardFiles  = 6
	due21ObjectBytes = 32 * 1024
	// The most the Harness may warm for one build, less than one directory.
	due21WarmBytes = 4 * due21ObjectBytes
)

// The enclave's shell with a stand-in go in its PATH.
type due21Shell struct{ *dueHostShell }

// See dueHostShell.Exec.
func (self *due21Shell) Exec(ctx context.Context, spec *sidecar.EnclaveContainerExec) (sidecar.EnclaveContainerProcess, error) {
	named := *spec
	named.Env = append(slices.Clone(spec.Env), "PATH="+self.root+"/bin:/usr/local/bin:/usr/bin:/bin")
	return self.dueHostShell.Exec(ctx, &named)
}

// A shell whose root is on a disk, since a cache in memory is always warm.
func newDue21Shell(t *testing.T, gates ...string) *due21Shell {
	t.Helper()
	memory := os.TempDir()
	disk, err := os.MkdirTemp(os.Getenv("HOME"), "due21-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(disk) })
	var volume unix.Statfs_t
	if err := unix.Statfs(disk, &volume); err != nil {
		t.Fatal(err)
	}
	if volume.Type == unix.TMPFS_MAGIC {
		t.Fatalf("%s is kept in memory", disk)
	}
	t.Setenv("TMPDIR", disk)
	shell := &due21Shell{dueHostShell: newDueHostShell(t, gates...)}
	// A check is let go before it begins again, so it may be over by then.
	shell.lateBegins = true
	t.Setenv("TMPDIR", memory)
	shell.file(t, "bin/go", "#!/bin/bash\nexec \"$(dirname \"$0\")/work\" go go\n", 0o755)
	shell.file(t, "app/Makefile", "build:\n\t@../bin/work build build\nwire:\n\t@../bin/work wire wire\n.PHONY: build wire\n", 0o644)
	shell.file(t, "link/Makefile", "link:\n\t@../bin/work link link\n.PHONY: link\n", 0o644)
	return shell
}

// Write the build cache and drop it from memory.
func (self *due21Shell) coolCache(t testing.TB) {
	t.Helper()
	for shard := range due21Shards {
		for object := range due21ShardFiles {
			name := fmt.Sprintf("root/.cache/go-build/%02x/%02x%062x-d", shard, shard, object+1)
			if _, err := os.Stat(filepath.Join(self.root, name)); err != nil {
				self.file(t, name, strings.Repeat("x", due21ObjectBytes), 0o644)
			}
		}
	}
	root, err := os.Open(self.root)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := unix.Syncfs(int(root.Fd())); err != nil {
		t.Fatal(err)
	}
	for _, name := range self.objects(t) {
		file, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		err = unix.Fadvise(int(file.Fd()), 0, 0, unix.FADV_DONTNEED)
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	if warm := self.warm(t); len(warm) != 0 {
		t.Fatalf("the build cache stayed in memory: %v", warm)
	}
}

// Every object of the build cache.
func (self *due21Shell) objects(t testing.TB) []string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(self.root, "root/.cache/go-build/*/*-d"))
	if err != nil || len(names) != due21Shards*due21ShardFiles {
		t.Fatalf("the build cache has %d objects, %v", len(names), err)
	}
	return names
}

// The bytes of each of the cache's directories that are in memory.
func (self *due21Shell) warm(t testing.TB) map[string]int {
	t.Helper()
	warm := map[string]int{}
	pages := make([]byte, due21ObjectBytes/os.Getpagesize())
	for _, name := range self.objects(t) {
		file, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		mapped, err := unix.Mmap(int(file.Fd()), 0, due21ObjectBytes, unix.PROT_READ, unix.MAP_SHARED)
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
		_, _, errno := unix.Syscall(unix.SYS_MINCORE, uintptr(unsafe.Pointer(&mapped[0])), uintptr(len(mapped)), uintptr(unsafe.Pointer(&pages[0])))
		if err := unix.Munmap(mapped); err != nil {
			t.Fatal(err)
		}
		if errno != 0 {
			t.Fatal(errno)
		}
		for _, page := range pages {
			if page&1 != 0 {
				warm[filepath.Base(filepath.Dir(name))] += os.Getpagesize()
			}
		}
	}
	return warm
}

// One command the agent runs. A background one is a job.
func due21Command(t testing.TB, id, command string, background bool) *computetest.ScriptedToolCall {
	t.Helper()
	args, err := json.Marshal(map[string]any{"command": command, "background": background, "timeout_s": 3600})
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedToolCall{Id: id, Name: "bash", Arguments: string(args)}
}

// One turn of background commands.
func due21Jobs(t testing.TB, id string, commands ...string) *dueCapacityTurn {
	t.Helper()
	turn := &dueCapacityTurn{}
	for i, command := range commands {
		turn.calls = append(turn.calls, due21Command(t, fmt.Sprintf("%s-%02d", id, i), command, true))
	}
	return turn
}

// The parts of one run of DUE-21.
type due21Case struct {
	world  *dueHostWorld
	build1 *dueHostDevice
	// Dana's laptop, which shows everything build1's agents do.
	app   *dueHostView
	shell *due21Shell
}

// A turn that waits for every job of turns, all by the same agent.
func (self *due21Case) wait(t testing.TB, turns ...*dueCapacityTurn) *dueCapacityTurn {
	return &dueCapacityTurn{name: sidecar.HarnessToolJobWait, args: "{}", late: func() string {
		var callIds, ids []string
		for _, turn := range turns {
			for _, call := range turn.calls {
				callIds = append(callIds, call.Id)
			}
		}
		// The two agents share a model, so take the last call that was shown these jobs.
		calls := self.build1.model.Calls()
		for i := len(calls) - 1; i >= 0 && len(ids) == 0; i-- {
			for _, message := range calls[i].Request.Messages {
				if message.Role != sidecar.InferRoleTool || !slices.Contains(callIds, message.ToolCallId) {
					continue
				}
				var view struct {
					Job string `json:"job"`
				}
				if err := dueToolAnswer(message.Text(), &view); err != nil || view.Job == "" {
					t.Fatalf("the command %s answered %s, %v", message.ToolCallId, message.Text(), err)
				}
				ids = append(ids, view.Job)
			}
		}
		if len(ids) != len(callIds) {
			t.Fatalf("the agent was told of %d jobs, want %d", len(ids), len(callIds))
		}
		args, err := json.Marshal(map[string]any{"ids": ids, "mode": "all", "timeout_ms": (30 * time.Minute).Milliseconds()})
		if err != nil {
			t.Fatal(err)
		}
		return string(args)
	}}
}

// Wait until call was shown waiting for the key that earlier holds, or done
// waiting for it, and return that record.
func (self *due21Case) keyWait(ctx context.Context, t testing.TB, call, earlier *computetest.ScriptedToolCall, phase string) *sidecar.HarnessWaitRecord {
	t.Helper()
	return self.app.awaitWhere(ctx, t, "the "+phase+" of "+call.Id+"'s wait for a key", func(event *sidecar.HarnessEvent) bool {
		record := event.Wait()
		return record != nil && record.Row == "K-19" && record.Cause == sidecar.HarnessWaitKey && record.Phase == phase && record.CallId == call.Id &&
			strings.HasPrefix(record.On, "call "+earlier.Id+" touching ")
	}, 1)[0].Wait()
}

// Let the turn go once the agent asks for it, so that no model call of the
// first pass is under way. While one is, it has build1's engine for itself and
// later work holds back.
func (self *due21Case) pass(ctx context.Context, t testing.TB, turn *dueCapacityTurn, what string) {
	t.Helper()
	turn.await(ctx, t, what)
	turn.release()
}

// DUE-21. Dana's agent on build1, her enclave of 16 cores, has a first-pass
// step that waits on a key a long build holds. The cores that leaves idle warm
// the build's cache, or go to a helper's later work. The first pass's checks
// take cores back from that work, and when the build ends the step starts at
// once.
//
// TestE2eUserDue21Attempts holds the first pass's whole test and the competing
// attempts that idle cores start in the middle of a run.
func TestE2eUserDue21(t *testing.T) {
	const suites, docs = 4, 20
	qualification := readDueCapacityQualification(t, "DUE-21")
	closing := newDueCaseClose(t, "DUE-21")
	shell := newDue21Shell(t, "go", "build", "wire", "link", "suite", "docs")
	for i := range suites {
		shell.file(t, fmt.Sprintf("suite/%02d/Makefile", i), fmt.Sprintf("test:\n\t@../../bin/work suite suite-%02d\n.PHONY: test\n", i), 0o644)
	}
	for i := range docs + 1 {
		shell.file(t, fmt.Sprintf("docs/%02d/Makefile", i), fmt.Sprintf("test:\n\t@../../bin/work docs docs-%02d\n.PHONY: test\n", i), 0o644)
	}
	suite := func(i int) string { return fmt.Sprintf("cd suite/%02d && make test", i) }
	doc := func(i int) string { return fmt.Sprintf("cd docs/%02d && make test", i) }
	const goBuild, build, wire, link = "go build ./app", "cd app && make build", "cd app && make wire", "cd link && make link"

	settings := defaultDueHostWorldSettings("dana-due21")
	settings.Closing = closing
	settings.Agents = true
	// Only an agent that holds the tool to launch helpers has its plan's steps started.
	settings.ContextWindow = 1024 * 1024
	for i := range 3 {
		host := defaultDueHostSettings(fmt.Sprintf("build%d", i+1))
		host.Physical, host.Logical = due21Cores, due21Cores
		host.Memory, host.Available = 64*due21Gib, 60*due21Gib
		settings.Hosts = append(settings.Hosts, host)
	}
	settings.Configure = func(host string, settings *sidecar.SidecarSettings) {
		if host == "build1" {
			settings.Harness.SetContainerForTest(shell)
			settings.Harness.Hosts.PrefetchBytes = due21WarmBytes
		}
	}
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		private := world.private
		laptop, build1 := world.hosts["laptop"], world.hosts["build1"]
		shell.measuredBy(build1.host, func(line string) dueShellUse {
			switch {
			case line == link:
				return dueShellUse{Memory: 40 * due21Gib, Cores: 1}
			case strings.HasSuffix(line, "make test"):
				// A test mostly waits.
				return dueShellUse{Memory: due21Gib, Cores: .25}
			}
			return dueShellUse{Memory: 2 * due21Gib, Cores: 1}
		})
		load := func(host *dueHostDevice, change func(*sidecar.HarnessHostSample)) {
			t.Helper()
			host.host.set(change)
			world.sample(ctx, t, host)
		}
		for _, host := range world.hosts {
			world.links.join(t, host.device.Sidecar())
		}
		// Dana sits at her laptop. From build1 she has a session open on each of
		// the other two, so its Harness counts all three.
		seated := laptop.openDesk(ctx, t, "due21-laptop")
		seated.skipReview(ctx, t)
		app := newDueHostView(t, "laptop", seated.app)
		app.registerKey(t)
		app.manage(t, build1)
		desk := build1.openDesk(ctx, t, "due21")
		seat := newDueHostView(t, "build1", desk.app)
		seat.registerKey(t)
		seat.openSessions(ctx, t, build1, world.hosts["build2"], world.hosts["build3"])
		seat.forgetTasks(t)
		self := &due21Case{world: world, build1: build1, app: app, shell: shell}

		plan := &dueCapacityPlan{Goal: "Ship the wired app " + private("DUE-21 plan goal"), Done: "The app is wired and its suites pass", FirstPass: []string{"app"}, Deadline: "4 hours",
			Steps: []dueCapacityStep{
				{Id: "app", Title: "Build and wire the app", State: "doing", Skeleton: true, Estimate: 60, Makes: []string{"app"}},
				{Id: "docs", Title: "Check the docs", State: "todo", Pass: "later", Estimate: 30, Makes: []string{"docs"}},
			}}
		planned := &dueCapacityTurn{name: sidecar.AgentToolWorkPlan, args: plan.json(t)}
		// Each kind of command runs once by itself, so what it takes is known.
		var alone []*dueCapacityTurn
		kinds := []struct{ gate, command string }{{gate: "go", command: goBuild}, {gate: "build", command: build}, {gate: "wire", command: wire}, {gate: "docs", command: doc(docs)}, {gate: "link", command: link}}
		for i, kind := range kinds {
			alone = append(alone, &dueCapacityTurn{calls: []*computetest.ScriptedToolCall{due21Command(t, fmt.Sprintf("due21-alone-%d", i), kind.command, false)}})
		}
		warmed := due21Jobs(t, "due21-warm", goBuild, wire)
		warmedWait := self.wait(t, warmed)
		const helperPrompt = "Check every page of the docs."
		launch := &dueCapacityTurn{name: sidecar.HarnessToolAgentLaunch, args: fmt.Sprintf(
			`{"name":"docs-helper","model":%q,"instructions":%q,"tools":["work_plan","bash","job_wait"],"paths":["docs"],"workspace":"shared"}`, computetest.ScriptedModelDefaultName, helperPrompt)}
		var firstPass, later []string
		firstPass = append(firstPass, build, wire)
		for i := range suites {
			firstPass = append(firstPass, suite(i))
		}
		for i := range docs {
			later = append(later, doc(i))
		}
		// Dana's agent waits for its helper first, and has no answer by then.
		const patience = 10 * time.Minute
		early := &dueCapacityTurn{name: sidecar.HarnessToolAgentWait, args: fmt.Sprintf(`{"agent":"docs-helper","timeout_ms":%d}`, patience.Milliseconds())}
		checks := due21Jobs(t, "due21-first", firstPass...)
		checksWait := self.wait(t, checks)
		helperWait := &dueCapacityTurn{name: sidecar.HarnessToolAgentWait, args: `{"agent":"docs-helper","timeout_ms":1800000}`}
		end := &dueCapacityTurn{text: "The app is wired and its suites pass."}
		turns := slices.Concat([]*dueCapacityTurn{planned}, alone, []*dueCapacityTurn{warmed, warmedWait, launch, early, checks, checksWait, helperWait, end})
		prompt := "Wire the app and check it. " + private("DUE-21 prompt")
		scriptDueCapacityTurns(t, build1.model, "due21", prompt, turns)
		pages := due21Jobs(t, "due21-docs", later...)
		// A helper writes down what it was asked before its first command too.
		helperPlan := duePlanTurn(t, "Check every page of the docs", "Every page passes", "Check the pages", 20)
		pagesWait, helperEnd := self.wait(t, pages), &dueCapacityTurn{text: "Every page of the docs passed."}
		helper := []*dueCapacityTurn{helperPlan, pages, pagesWait, helperEnd}
		scriptDueCapacityTurns(t, build1.model, "due21-helper", helperPrompt, helper)

		agent := build1.agent(t, app.launch(ctx, t, build1, "dana-wire", prompt,
			sidecar.AgentToolWorkPlan, "bash", sidecar.HarnessToolJobWait, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait))
		self.pass(ctx, t, planned, "its plan")
		for i, kind := range kinds {
			self.pass(ctx, t, alone[i], "its first "+kind.gate)
			shell.await(ctx, t, "the first "+kind.gate, func(state *dueShellState) bool {
				return slices.ContainsFunc(state.Threads, func(thread dueShellThread) bool { return thread.gate == kind.gate })
			})
			world.sample(ctx, t, build1)
			shell.release(t, kind.gate, 1)
		}

		// Step 1. The wiring waits on the key the build holds. With 15 cores idle
		// and nothing else to do, the build's cache is warmed, only read and
		// within its limit, until the build ends. The wiring then starts at once.
		warmed.await(ctx, t, "the build whose cache is warmed")
		shell.coolCache(t)
		before, _, _ := shell.state()
		warmed.release()
		self.keyWait(ctx, t, warmed.calls[1], warmed.calls[0], sidecar.HarnessWaitPhaseStart)
		shell.await(ctx, t, "the build", func(state *dueShellState) bool { return state.Begun["go"] == before.Begun["go"]+1 })
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		var warm map[string]int
		for len(warm) == 0 {
			select {
			case <-ticker.C:
				warm = shell.warm(t)
			case <-ctx.Done():
				t.Fatalf("the build's cache was never warmed: %v", ctx.Err())
			}
		}
		if state, _, _ := shell.state(); state.Begun["wire"] != before.Begun["wire"] {
			t.Fatal("the wiring did not wait for the build")
		}
		shell.release(t, "go", 1)
		shell.await(ctx, t, "the wiring once the build ended", func(state *dueShellState) bool { return state.Begun["wire"] == before.Begun["wire"]+1 })
		if ended := self.keyWait(ctx, t, warmed.calls[1], warmed.calls[0], sidecar.HarnessWaitPhaseEnd); ended.Ended != sidecar.HarnessWaitDone {
			t.Fatalf("the wait for the build ended %+v", ended)
		}
		// A command becomes a job only once it has started (§34.6), so the turn
		// ends here.
		self.pass(ctx, t, warmedWait, "the wait for the wiring")
		warm = shell.warm(t)
		for directory, bytes := range warm {
			if len(warm) != 1 || bytes > due21WarmBytes {
				t.Fatalf("%d bytes of the cache's directory %s were warmed among %v, more than %d", bytes, directory, warm, due21WarmBytes)
			}
		}
		shell.release(t, "wire", 1)

		// Nothing of the first pass is ready, so the helper's later checks take
		// every core, and four of them wait.
		self.pass(ctx, t, launch, "its helper")
		self.pass(ctx, t, early, "the wait for its helper")
		self.pass(ctx, t, helperPlan, "the helper's plan")
		pages.await(ctx, t, "the helper's checks")
		before, _, _ = shell.state()
		pages.release()
		full := func(state *dueShellState) bool { return len(state.Threads) == due21Cores }
		shell.await(ctx, t, "a later check on each core", full)
		self.pass(ctx, t, pagesWait, "the helper's wait")
		self.hostWaits(ctx, t, pages, docs-due21Cores)

		// The first pass's build and checks are ready and take five of the cores
		// back, though later checks were waiting before them.
		world.clock.Advance(patience)
		world.sample(ctx, t, build1)
		self.pass(ctx, t, checks, "the first pass's checks")
		self.keyWait(ctx, t, checks.calls[1], checks.calls[0], sidecar.HarnessWaitPhaseStart)
		first := slices.Concat([]string{build}, firstPass[2:])
		state := shell.await(ctx, t, "the first pass on the later work's cores", func(state *dueShellState) bool {
			return full(state) && len(state.Commands) >= len(before.Commands)+due21Cores+len(first)
		})
		var started []string
		for _, command := range state.Commands[len(before.Commands)+due21Cores:] {
			started = append(started, command.Line)
		}
		if !slices.Equal(slices.Sorted(slices.Values(started)), slices.Sorted(slices.Values(first))) {
			t.Fatalf("build1 started %q while the first pass's %q were ready", started, first)
		}
		self.checkStopped(t, state, later, len(first))

		// Step 3. The build ends and the wiring starts at once, ahead of the nine
		// later checks that wait. The first pass's checks end, and later work
		// gets their cores.
		shell.release(t, "build", 1)
		state = shell.await(ctx, t, "the wiring once the build ended", func(state *dueShellState) bool {
			return state.Begun["wire"] == before.Begun["wire"]+1 && full(state)
		})
		self.pass(ctx, t, checksWait, "the wait for its checks")
		self.checkStopped(t, state, later, -1)
		shell.release(t, "suite", suites)
		shell.await(ctx, t, "later work on the cores the checks left", func(state *dueShellState) bool {
			return full(state) && !slices.ContainsFunc(state.Threads, func(thread dueShellThread) bool { return thread.gate == "suite" })
		})
		self.app.awaitWhere(ctx, t, "a stopped check queued again", func(event *sidecar.HarnessEvent) bool {
			var call, status string
			var revision int
			return event.Type == sidecar.HarnessEventJobUpdate && event.Decode("status", &status) && status == "queued" && event.Decode("call", &call) &&
				event.Decode("revision", &revision) && revision > 1 && strings.HasPrefix(call, "due21-docs-")
		}, len(first))

		// The link to build1 is lost and opened again, and its agents work on.
		qualification.dropLinks(t, world, build1, func() { app.manage(t, build1) })
		shell.release(t, "wire", 1)
		// One for each check, and one for each that began again.
		shell.release(t, "docs", 2*docs)
		// Dana's agent has its answer first. The helper's later work has the
		// engine only once no call of the first pass does.
		self.pass(ctx, t, helperWait, "the wait for its helper")
		self.pass(ctx, t, helperEnd, "the helper's answer")
		state, _, _ = shell.state()
		for i := range docs {
			starts, stops := 0, 0
			for _, command := range state.Commands {
				if command.Line == doc(i) {
					starts++
					if command.Killed {
						stops++
					}
				}
			}
			// One stopped as it started never said that it began.
			if name := fmt.Sprintf("docs-%02d", i); state.Ended[name] != 1 || starts != 1+stops || state.Begun[name] < 1 || state.Begun[name] > starts {
				t.Errorf("%s was started %d times, began %d times, was stopped %d times and ended %d times: %s", name, starts, state.Begun[name], stops, state.Ended[name],
					self.jobHistory(pages.calls[i].Id))
			}
		}

		end.await(ctx, t, "its last words")
		end.release()
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}

		// Step 4. Work that is ready waits for memory while five of build1's cores
		// are idle, and the meter of Dana's terminal says so. A run that has read a
		// command's output may no longer ask her other hosts for their load
		// (QD-2069), so this is the first command of an agent of its own.
		linkPlan := duePlanTurn(t, "Link the app", "The app is linked", "Link the app", 20)
		linked := due21Jobs(t, "due21-link", link)
		linkedWait, linkedEnd := self.wait(t, linked), &dueCapacityTurn{text: "The app is linked."}
		linker := []*dueCapacityTurn{linkPlan, linked, linkedWait, linkedEnd}
		const linkPrompt = "Link the app."
		scriptDueCapacityTurns(t, build1.model, "due21-linker", linkPrompt, linker)
		linking := build1.agent(t, app.launch(ctx, t, build1, "dana-link", linkPrompt, sidecar.AgentToolWorkPlan, "bash", sidecar.HarnessToolJobWait))
		self.pass(ctx, t, linkPlan, "the plan of the link")
		linked.await(ctx, t, "a link that needs memory")
		load(world.hosts["build2"], func(sample *sidecar.HarnessHostSample) { sample.Load = .6 })
		load(world.hosts["build3"], func(sample *sidecar.HarnessHostSample) { sample.Load = .5425 })
		load(build1, func(sample *sidecar.HarnessHostSample) {
			sample.Load, sample.Available = .6875, 40*due21Gib
		})
		linked.release()
		app.awaitWhere(ctx, t, "the link waiting for build1's memory", func(event *sidecar.HarnessEvent) bool {
			return dueHostWait(event, "host "+build1.id().String()+": memory") && event.Wait().CallId == linked.calls[0].Id
		}, 1)
		console := desk.console(ctx, t, "dana-link")
		world.sample(ctx, t, build1)
		console.await(ctx, t, "the idle cores on its meter", func(shown string) bool {
			return strings.Contains(shown, "CPU 61% on 3 hosts · 5 cores idle with work ready")
		})
		console.leave(t)
		load(build1, func(sample *sidecar.HarnessHostSample) { sample.Load, sample.Available = 0, 60*due21Gib })
		shell.release(t, "link", 1)
		self.pass(ctx, t, linkedWait, "the wait for the link")
		self.pass(ctx, t, linkedEnd, "the link's last words")
		if err := linking.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}

		// Also: nobody found that this model gains from attempts, so the only
		// agent beside Dana's two is the helper one launched. No call thought
		// longer.
		calls := slices.DeleteFunc(build1.model.Calls(), func(call *computetest.ScriptedCall) bool { return *call.Request.RunId != agent.Run().Id() })
		if all := len(turns) + len(helper) + len(linker); len(calls) != len(turns) || len(build1.model.Calls()) != all {
			t.Fatalf("build1's model answered %d calls, %d of them those of Dana's first agent, want %d and %d", len(build1.model.Calls()), len(calls), all, len(turns))
		}
		for i, call := range build1.model.Calls() {
			if call.Effort != calls[0].Effort {
				t.Fatalf("call %d ran at effort %s, the first at %s", i, call.Effort, calls[0].Effort)
			}
		}
		world.checkRecord(ctx, t, laptop.record, build1, agent, calls, "The app is wired and its suites pass.")
		if build1.model.Remaining() != 0 {
			t.Fatalf("%d of build1's scripted answers were never asked for", build1.model.Remaining())
		}
		app.says(t, closing, prompt, "The app is wired and its suites pass.")
		world.finish(ctx, t)
		qualification.completed = true
	})
}

// Wait until count of the turn's commands were shown waiting for build1's CPU.
func (self *due21Case) hostWaits(ctx context.Context, t testing.TB, turn *dueCapacityTurn, count int) {
	t.Helper()
	self.app.awaitWhere(ctx, t, "commands waiting for build1's CPU", func(event *sidecar.HarnessEvent) bool {
		return dueHostWait(event, "host "+self.build1.id().String()+": CPU") &&
			slices.ContainsFunc(turn.calls, func(call *computetest.ScriptedToolCall) bool { return call.Id == event.Wait().CallId })
	}, count)
}

// What Dana's laptop showed of one job, in order.
func (self *due21Case) jobHistory(callId string) string {
	var shown []string
	for _, kind := range []sidecar.HarnessEventType{sidecar.HarnessEventJobStart, sidecar.HarnessEventJobUpdate, sidecar.HarnessEventJobEnd} {
		for _, event := range self.app.eventsOf(kind) {
			var call string
			if event.Decode("call", &call) && call == callId {
				text, _ := json.Marshal(event)
				shown = append(shown, string(text))
			}
		}
	}
	return strings.Join(shown, " ")
}

// Only the later commands may have been stopped, count of them unless it is
// negative.
func (self *due21Case) checkStopped(t testing.TB, state *dueShellState, later []string, count int) {
	t.Helper()
	stopped := 0
	for _, command := range state.Commands {
		if !command.Killed {
			continue
		}
		stopped++
		if !slices.Contains(later, command.Line) {
			t.Fatalf("%q was stopped, which is not later work", command.Line)
		}
	}
	if count >= 0 && stopped != count {
		t.Fatalf("%d later checks were stopped, want %d", stopped, count)
	}
}
