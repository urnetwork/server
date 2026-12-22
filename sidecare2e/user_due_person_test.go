//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-22: the Harness works at full speed on a person's own devices, and the
// person still comes first.
package sidecare2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The longest a key may take to show, on an idle laptop and on a full one.
	due22Echo = 500 * time.Millisecond
	// The longest a steer or a Stop may take to be taken up.
	due22Act = 2 * time.Second
	// How long one search of the repo keeps a core busy on this machine.
	due22Search = 6 * time.Second
	// The most rg reads in one call.
	due22RepoBytes = 64 << 20
	// The most of a file rg reads.
	due22FileBytes = 16 << 20
	due22Line      = "the old harbour keeps a needle beside the quiet wall and waits there\n"
	due22Pattern   = "([a-z]+ )+needle$"
)

// The two classes below a person's own work, as Linux schedules them.
const (
	due22First = unix.SCHED_BATCH
	due22Later = unix.SCHED_IDLE
	// ionice's idle class.
	due22IdleIo = 3
)

// One thread of this process that runs below the person's own work.
type due22Thread struct {
	id     int
	policy int
	nice   int
	io     int
}

// Every thread the Harness has lowered now.
func due22Lowered(t testing.TB) []due22Thread {
	t.Helper()
	stats, err := filepath.Glob("/proc/self/task/*/stat")
	if err != nil {
		t.Fatal(err)
	}
	var threads []due22Thread
	for _, name := range stats {
		data, err := os.ReadFile(name)
		if err != nil {
			continue // the thread ended
		}
		// The name may hold spaces. The state, field 3, follows it.
		fields := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
		thread := due22Thread{}
		for field, value := range map[int]*int{19: &thread.nice, 41: &thread.policy} {
			if *value, err = strconv.Atoi(fields[field-3]); err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
		}
		if thread.policy != due22First && thread.policy != due22Later {
			continue
		}
		thread.id, err = strconv.Atoi(filepath.Base(filepath.Dir(name)))
		if err != nil {
			t.Fatal(err)
		}
		priority, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, 1, uintptr(thread.id), 0)
		if errno != 0 {
			continue
		}
		thread.io = int(priority >> 13)
		threads = append(threads, thread)
	}
	return threads
}

// Wait until count threads run under policy at once, and check that every
// lowered thread is below the person's in CPU and I/O alike.
func due22AwaitLowered(ctx context.Context, t testing.TB, what string, policy, count int) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		threads := due22Lowered(t)
		found := 0
		for _, thread := range threads {
			// A thread is lowered in three calls, so one is read half way.
			if thread.policy == policy && thread.io == due22IdleIo && (policy == due22Later || thread.nice == 1) {
				found++
			}
		}
		if found >= count {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("%s never ran on %d threads of policy %d, the last were %+v: %v", what, count, policy, threads, ctx.Err())
		}
	}
}

// Wait until no lowered thread is left. A lowered thread ends with its work.
func due22AwaitNone(ctx context.Context, t testing.TB, what string) {
	t.Helper()
	due22AwaitLeft(ctx, t, what, 0)
}

// Wait until no more than most lowered threads are left.
func due22AwaitLeft(ctx context.Context, t testing.TB, what string, most int) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		threads := due22Lowered(t)
		if len(threads) <= most {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("%s left lowered threads %+v, want %d: %v", what, threads, most, ctx.Err())
		}
	}
}

// The CPU time this process has used.
func due22Cpu(t testing.TB) time.Duration {
	t.Helper()
	var usage unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &usage); err != nil {
		t.Fatal(err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// The programs this process has started and that still run, by process id.
func due22Children(t testing.TB) map[int]string {
	t.Helper()
	stats, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		t.Fatal(err)
	}
	children := map[int]string{}
	for _, name := range stats {
		data, err := os.ReadFile(name)
		if err != nil {
			continue // the process ended
		}
		text := string(data)
		end := strings.LastIndexByte(text, ')')
		if fields := strings.Fields(text[end+1:]); fields[1] == strconv.Itoa(os.Getpid()) && fields[0] != "Z" {
			id, err := strconv.Atoi(filepath.Base(filepath.Dir(name)))
			if err != nil {
				t.Fatal(err)
			}
			children[id] = text[strings.IndexByte(text, '(')+1 : end]
		}
	}
	return children
}

// The laptop's engine. While loaded is set, a call keeps the thread it was
// given busy until it has its whole answer, as a real engine's does.
type due22Engine struct {
	*computetest.ScriptedModel
	loaded atomic.Bool
}

// See sidecar.InferLocalEngine.
func (self *due22Engine) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	if !self.loaded.Load() {
		return self.ScriptedModel.Generate(ctx, call, emit)
	}
	done := make(chan error, 1)
	go func() { done <- self.ScriptedModel.Generate(ctx, call, emit) }()
	for {
		select {
		case err := <-done:
			return err
		default:
		}
		for sum, i := 1, 0; i < 1<<16; i++ {
			sum = sum*31 + i
			due22Sink.Store(int64(sum))
		}
	}
}

// Keeps the compiler from dropping the engine's work.
var due22Sink atomic.Int64

// One rg call as the model makes it.
func due22Rg(id, path string) *computetest.ScriptedToolCall {
	return &computetest.ScriptedToolCall{Id: id, Name: sidecar.HarnessToolRg, Arguments: fmt.Sprintf(`{"args":["-n",%q,%q]}`, due22Pattern, path)}
}

// The parts of one run of DUE-22.
type due22Case struct {
	world           *dueHostWorld
	laptop, desktop *dueHostDevice
	app             *dueHostView
	// The bytes one search reads in due22Search on this machine.
	repoBytes int
}

// The only workspace of host that is not in known.
func (self *due22Case) workspace(t testing.TB, host *dueHostDevice, known map[string]bool) string {
	t.Helper()
	entries, err := os.ReadDir(host.workspaces)
	if err != nil {
		t.Fatal(err)
	}
	found := ""
	for _, entry := range entries {
		if known[entry.Name()] {
			continue
		}
		if found != "" {
			t.Fatalf("the %s made two workspaces, %s and %s", host.name, found, entry.Name())
		}
		found = entry.Name()
	}
	if found == "" {
		t.Fatalf("the %s made no workspace", host.name)
	}
	known[found] = true
	return filepath.Join(host.workspaces, found)
}

// Write size bytes of notes to directory, in files rg reads whole.
func due22Write(t testing.TB, directory string, size int) {
	t.Helper()
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; size > 0; i++ {
		lines := min(size, due22FileBytes) / len(due22Line)
		if lines == 0 {
			return
		}
		if err := os.WriteFile(filepath.Join(directory, fmt.Sprintf("notes-%02d.txt", i)), []byte(strings.Repeat(due22Line, lines)), 0o600); err != nil {
			t.Fatal(err)
		}
		size -= min(size, due22FileBytes)
	}
}

// Change what host's own meters read, and have its Harness read them. It reads
// them only while a run is under way.
func (self *due22Case) read(ctx context.Context, t testing.TB, host *dueHostDevice, change func(*sidecar.HarnessHostSample)) {
	t.Helper()
	host.host.set(change)
	self.world.sample(ctx, t, host)
}

// Type text on the console, and require that each key shows at once.
func due22Type(ctx context.Context, t testing.TB, console *dueConsole, when, text string) {
	t.Helper()
	if took := slices.Max(console.echo(ctx, t, text)); took > due22Echo {
		t.Fatalf("a key took %s to show on %s, more than %s", took, when, due22Echo)
	}
}

// DUE-22. Sam works on the laptop while an agent there reads a large repo with
// a local model. The agent's work runs below Sam's and near the laptop's
// target, a low battery or heat moves the heavy work to the idle desktop, and
// on the desktop the work drops below Sam's as soon as Sam is back.
//
// The bench sets no target, nothing helps out on a person's device, and a
// container's root has no cgroup of its own to give the engine, so the case
// is not complete. See the skip at its end.
func TestE2eUserDue22(t *testing.T) {
	qualification := readDueCapacityQualification(t, "DUE-22")
	hosts := sidecar.DefaultHarnessSettings().Hosts
	settings := defaultDueHostWorldSettings("sam-due22")
	settings.Agents = true
	// Only an agent that holds the tool to launch helpers has its plan's steps started.
	settings.ContextWindow = 1 << 20
	desktop := defaultDueHostSettings("desktop")
	desktop.Physical, desktop.Logical = 8, 16
	settings.Hosts = append(settings.Hosts, desktop)
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		authorization := sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, world.world, world.privacy, authorization)
		private := func(name string) string {
			text := world.privacy.CanaryText(name)
			authorization.Forbid(name, []byte(text))
			return text
		}
		self := &due22Case{world: world, laptop: world.hosts["laptop"], desktop: world.hosts["desktop"]}
		for _, host := range world.hosts {
			world.links.join(t, host.device.Sidecar())
		}
		engine := &due22Engine{ScriptedModel: self.laptop.model}
		if err := self.laptop.device.Sidecar().SetInferLocalEngine(engine); err != nil {
			t.Fatal(err)
		}
		// Sam is at the laptop, whose screen is on, and was last at the desktop
		// an hour ago.
		self.laptop.host.set(func(sample *sidecar.HarnessHostSample) { sample.Screen, sample.Load = true, .1 })
		self.desktop.host.set(func(sample *sidecar.HarnessHostSample) {
			sample.LastInput, sample.Load = world.started.Add(-time.Hour), .1
		})
		desk := self.laptop.openDesk(ctx, t, "due22")
		self.app = newDueHostView(t, "laptop", desk.app)
		self.app.registerKey(t)
		desk.skipReview(ctx, t)
		self.app.forgetTasks(t)

		started := due22Children(t)
		self.checkConsole(ctx, t, desk, engine, private)
		self.app.openSessions(ctx, t, self.desktop)
		self.checkHeavySteps(ctx, t, hosts)
		self.checkTargets(ctx, t, private)
		qualification.dropLinks(t, world, self.desktop, func() { self.app.manage(t, self.desktop) })
		self.checkReturn(ctx, t, private)

		// Holds: no command, build or test ran on either device. The agents
		// were offered no shell, and the only programs started are Sam's own.
		for _, host := range world.hosts {
			for _, call := range host.model.Calls() {
				for _, tool := range call.Request.Tools {
					if tool.Name == "bash" {
						t.Fatalf("an agent on the %s was offered a shell", host.name)
					}
				}
			}
		}
		for id, name := range due22Children(t) {
			if _, before := started[id]; !before && name != "ur" {
				t.Fatalf("%s was started on Sam's devices", name)
			}
		}
		due22AwaitNone(ctx, t, "the runs that ended")
		world.checkPrivacy(t, authorization)
	})
	if !t.Failed() && !t.Skipped() {
		t.Skip("DUE-22 is not complete: the bench writes no target for a kind of host (HarnessHostSettings.CpuTarget is read only by the scheduler), " +
			"no helping work is ever placed on a person's device (only the enclave's cache warming has that rank), a step already running on the desktop is not moved off it, " +
			"and the engine's own cgroup needs a delegated cgroup v2 subtree, which this container's root does not have (harness_cgroup_linux.go; its unit tests cover the weights). " +
			"The classes on macOS are covered by TestHarnessPriorityDarwinQos and Windows was not run. " +
			"The lowered threads, the echo, steer and Stop under load, both targets, the move to the desktop, critical heat and Sam's return passed above.")
	}
}

// Step 1. Sam types on the console, idle and then at full load, steers the
// agent and stops it. Everything the agent runs is lowered.
func (self *due22Case) checkConsole(ctx context.Context, t testing.TB, desk *dueHostDesk, engine *due22Engine, private func(string) string) {
	t.Helper()
	const name, idle, steer, more = "sam-search", "how long does a search take", "leave out the quiet wall", "one more thought on the harbour"
	agentId, err := self.app.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q}`, name, computetest.ScriptedModelDefaultName))
	if err != nil {
		t.Fatal(err)
	}
	agent := self.laptop.agent(t, agentId)
	console := desk.console(ctx, t, name)
	due22Type(ctx, t, console, "the idle laptop", idle)
	console.press(t, "\x03")
	console.await(ctx, t, "the cleared prompt", func(shown string) bool { return !strings.Contains(shown, idle) })

	plan := &dueCapacityPlan{Goal: "Find where the needle is kept", Done: "The notes name each place", FirstPass: []string{"search"}, Deadline: "2 hours",
		Steps: []dueCapacityStep{
			{Id: "search", Title: "Search the notes", State: "doing", Skeleton: true, Estimate: 20, Makes: []string{"places.json"}},
			{Id: "more", Title: "Search the older notes", State: "todo", Pass: "later", Estimate: 20, Makes: []string{"older.json"}, After: []string{"search"}},
		}}
	planned := &dueCapacityTurn{name: sidecar.AgentToolWorkPlan, args: plan.json(t)}
	small := &dueCapacityTurn{calls: []*computetest.ScriptedToolCall{due22Rg("due22-small", "small")}}
	burst := &dueCapacityTurn{}
	const width = 4
	for i := range width {
		burst.calls = append(burst.calls, due22Rg(fmt.Sprintf("due22-first-%d", i), "big"))
	}
	prompt := "Find every place the needle is kept. " + private("DUE-22 prompt")
	scriptDueCapacityTurns(t, self.laptop.model, "due22", prompt, []*dueCapacityTurn{planned, small, burst})
	written := &dueCapacityTurn{name: "write", args: `{"path":"places.json","content":"[]\n"}`}
	plan.state("done", "search")
	ready := &dueCapacityTurn{name: sidecar.AgentToolWorkPlan, args: plan.json(t)}
	plan.state("doing", "more")
	next := &dueCapacityTurn{name: sidecar.AgentToolWorkPlan, args: plan.json(t)}
	later := &dueCapacityTurn{calls: []*computetest.ScriptedToolCall{due22Rg("due22-later-0", "big"), due22Rg("due22-later-1", "big")}}
	scriptDueCapacityTurns(t, self.laptop.model, "due22-more", steer, []*dueCapacityTurn{written, ready, next, later})

	console.press(t, prompt+dueConsoleEnter)
	planned.await(ctx, t, "its plan")
	workspace := self.workspace(t, self.laptop, map[string]bool{})
	const smallBytes = 1 << 20
	due22Write(t, filepath.Join(workspace, "small"), smallBytes)
	planned.release()
	small.await(ctx, t, "its first search")
	begun := time.Now()
	small.release()
	burst.await(ctx, t, "its large searches")
	self.repoBytes = int(min(due22RepoBytes, max(smallBytes, smallBytes*float64(due22Search)/float64(time.Since(begun)))))
	due22Write(t, filepath.Join(workspace, "big"), self.repoBytes)

	// The first pass: four searches at once, and after them the engine.
	engine.loaded.Store(true)
	burst.release()
	due22AwaitLowered(ctx, t, "the first pass's searches", due22First, width)
	due22Type(ctx, t, console, "the laptop at work", steer)
	due22AwaitLowered(ctx, t, "the searches Sam typed through", due22First, 1)
	begun = time.Now()
	console.press(t, dueConsoleEnter)
	self.app.awaitWhere(ctx, t, "Sam's steer in the agent's queue", func(event *sidecar.HarnessEvent) bool {
		var queued []string
		return event.Type == sidecar.HarnessEventQueueUpdate && event.Agent == agentId && event.Decode("steering", &queued) && slices.Equal(queued, []string{steer})
	}, 1)
	if took := time.Since(begun); took > due22Act {
		t.Fatalf("the steer took %s to be taken up", took)
	}
	console.await(ctx, t, "that the steer was taken", func(shown string) bool { return strings.Contains(shown, "Steer queued") })

	// The steer is the agent's next message. Its engine runs lowered too.
	written.await(ctx, t, "Sam's steer")
	due22AwaitLowered(ctx, t, "the local engine", due22First, 1)
	written.release()
	ready.await(ctx, t, "the plan's second report")
	ready.release()
	next.await(ctx, t, "the plan's third report")
	next.release()

	// The first pass is ready, so what follows takes only what nobody uses.
	later.await(ctx, t, "its later searches")
	engine.loaded.Store(false)
	later.release()
	due22AwaitLowered(ctx, t, "the later searches", due22Later, len(later.calls))
	due22Type(ctx, t, console, "the laptop at later work", more)
	console.press(t, "\x03")

	// Stop, from the pill below the prompt.
	console.press(t, "\x1b[B")
	console.await(ctx, t, "the focused pills", func(shown string) bool { return strings.Contains(shown, "<Session>") })
	for _, pill := range []string{"Model", "Harness", "Agents", "Balance", "Stop"} {
		console.press(t, "\x1b[C")
		console.await(ctx, t, "the pill "+pill, func(shown string) bool { return strings.Contains(shown, "<"+pill+">") })
	}
	console.press(t, dueConsoleEnter)
	console.await(ctx, t, "what Stop stops", func(shown string) bool { return strings.Contains(shown, "Stop the turn and its agents") })
	if !agent.Running() {
		t.Fatal("the later searches ended before Sam stopped them")
	}
	settles := len(self.app.eventsOf(sidecar.HarnessEventAgentSettled))
	begun = time.Now()
	console.press(t, "\x1b[B"+dueConsoleEnter)
	// The searches end, and Sam sees each end. Only then does the run file what
	// it leaves with EVS and say that it settled, which nobody waits on.
	due22AwaitNone(ctx, t, "Stop")
	idled := time.Since(begun)
	self.app.awaitWhere(ctx, t, "the end of the searches Sam stopped", func(event *sidecar.HarnessEvent) bool {
		var id string
		return event.Type == sidecar.HarnessEventToolExecutionEnd && event.Agent == agentId && event.Decode("toolCallId", &id) &&
			slices.ContainsFunc(later.calls, func(call *computetest.ScriptedToolCall) bool { return call.Id == id })
	}, len(later.calls))
	stopped := time.Since(begun)
	self.app.await(ctx, t, sidecar.HarnessEventAgentSettled, settles+1)
	settled := time.Since(begun)
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("Stop: nothing ran lowered after %s, the searches showed as ended after %s, the run settled after %s", idled, stopped, settled)
	if stopped > due22Act {
		t.Errorf("Stop took %s to show", stopped)
	}
	console.leave(t)

	// The record holds each call once, with Sam's own words.
	calls := self.laptop.model.Calls()
	self.world.checkRecord(ctx, t, self.laptop.record, self.laptop, agent, calls, steer)
	ended := map[string]int{}
	for _, event := range self.app.eventsOf(sidecar.HarnessEventToolExecutionEnd) {
		var id string
		if event.Agent == agentId && event.Decode("toolCallId", &id) {
			ended[id]++
		}
	}
	for _, turn := range []*dueCapacityTurn{small, burst} {
		for _, call := range turn.calls {
			if ended[call.Id] != 1 {
				t.Fatalf("the search %s ended %d times", call.Id, ended[call.Id])
			}
		}
	}
	if err := self.app.view.Close(agentId); err != nil {
		t.Fatal(err)
	}
}

// Step 2, the heavy half. A step that runs a local model stays on the laptop
// while it has mains power and is cool, and otherwise goes to the desktop
// where that has room.
func (self *due22Case) checkHeavySteps(ctx context.Context, t testing.TB, hosts sidecar.HarnessHostSettings) {
	t.Helper()
	both := []*dueHostDevice{self.laptop, self.desktop}
	for i, check := range []struct {
		name    string
		battery float64
		mains   bool
		thermal string
		full    bool
		want    *dueHostDevice
	}{
		{name: "mains", battery: .25, mains: true, thermal: "nominal", want: self.laptop},
		{name: "battery", battery: .25, thermal: "nominal", want: self.desktop},
		{name: "charged", battery: hosts.BatteryThreshold, thermal: "nominal", want: self.laptop},
		{name: "warm", battery: 1, mains: true, thermal: "fair", want: self.desktop},
		{name: "full-desktop", battery: .25, thermal: "nominal", full: true, want: self.laptop},
	} {
		step := fmt.Sprintf("heavy-%d", i)
		scouts := self.app.openScouts(ctx, t, self.laptop, "sam-"+check.name, both, dueScoutStep(step, 30))
		load := .1
		if check.full {
			load = hosts.CpuTarget
		}
		self.read(ctx, t, self.desktop, func(sample *sidecar.HarnessHostSample) { sample.Load = load })
		self.read(ctx, t, self.laptop, func(sample *sidecar.HarnessHostSample) {
			sample.OnBattery, sample.Battery, sample.Thermal = !check.mains, check.battery, check.thermal
		})
		// The laptop's Harness knows both machines as they are now.
		self.app.awaitHosts(ctx, t, scouts.agent.Run().Id(), "both hosts for "+check.name, func(host *dueHostDevice, sample *sidecar.HarnessHostSample) bool {
			if host == self.desktop {
				return sample.Load == load
			}
			return sample.OnBattery == !check.mains && sample.Battery == check.battery && sample.Thermal == check.thermal
		}, both...)
		scouts.plan.release()
		if got := scouts.host(ctx, t, step); got != check.want {
			t.Fatalf("with the laptop on %s the heavy step went to the %s, want the %s", check.name, got.name, check.want.name)
		}
		scouts.finish(ctx, t, self.app, self.laptop)
		for _, event := range self.app.eventsOf(sidecar.HarnessEventWait) {
			if record := event.Wait(); record.RunId == scouts.agent.Run().Id() && record.Row == "K-98" {
				t.Fatalf("with the laptop on %s the step waited for it: %+v", check.name, record)
			}
		}
	}
	self.desktop.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = .1 })
	self.laptop.host.set(func(sample *sidecar.HarnessHostSample) {
		sample.OnBattery, sample.Battery, sample.Thermal = false, 1, "nominal"
	})
}

// Step 2, what starts. At critical heat only the turn Sam waits on goes on.
// The target is 95%, falls to 50% on a low battery or a warm laptop, and is
// back once the laptop is plugged in and cool.
func (self *due22Case) checkTargets(ctx context.Context, t testing.TB, private func(string) string) {
	t.Helper()
	known := map[string]bool{}
	if entries, err := os.ReadDir(self.laptop.workspaces); err != nil {
		t.Fatal(err)
	} else {
		for _, entry := range entries {
			known[entry.Name()] = true
		}
	}
	agentId, err := self.app.view.NewAgent(fmt.Sprintf(`{"name":"sam-targets","model":%q}`, computetest.ScriptedModelDefaultName))
	if err != nil {
		t.Fatal(err)
	}
	agent := self.laptop.agent(t, agentId)
	const childPrompt, childAnswer = "Search the old notes for the needle.", "The needle is by the wall."
	launch := &dueCapacityTurn{name: sidecar.HarnessToolAgentLaunch, args: fmt.Sprintf(
		`{"name":"old-notes","model":%q,"instructions":%q,"tools":["rg"],"workspace":"shared"}`, computetest.ScriptedModelDefaultName, childPrompt)}
	// Each search has notes of its own. The same search over and over is taken
	// for a loop.
	places := map[string]string{}
	search := func(id string) *dueCapacityTurn {
		places[id+".txt"] = id + " has a place for the needle\n"
		return &dueCapacityTurn{calls: []*computetest.ScriptedToolCall{due22Rg("due22-"+id, filepath.Join("small", id+".txt"))}}
	}
	critical := search("critical")
	wait := &dueCapacityTurn{name: sidecar.HarnessToolAgentWait, args: `{"agent":"old-notes"}`}
	planned := duePlanTurn(t, "Look for the needle again", "The notes name each place", "Search the notes", 30)
	turns := []*dueCapacityTurn{planned, launch, critical, wait}
	// Each check is one search: where the laptop's meters stand, and whether
	// the search has to wait until they change.
	checks := []struct {
		name    string
		load    float64
		battery float64
		thermal string
		waits   bool
		turn    *dueCapacityTurn
	}{
		{name: "near-target", load: .94, battery: 1, thermal: "nominal"},
		{name: "at-target", load: .95, battery: 1, thermal: "nominal", waits: true},
		{name: "low-battery", load: .6, battery: .25, thermal: "nominal", waits: true},
		{name: "low-battery-room", load: .4, battery: .25, thermal: "nominal"},
		{name: "plugged-in", load: .6, battery: 1, thermal: "nominal"},
		{name: "warm", load: .6, battery: 1, thermal: "fair", waits: true},
		{name: "cooled", load: .6, battery: 1, thermal: "nominal"},
	}
	for i := range checks {
		checks[i].turn = search(checks[i].name)
		turns = append(turns, checks[i].turn)
	}
	end := &dueCapacityTurn{text: "The needle is by the wall in every note."}
	turns = append(turns, end)
	prompt := "Look for the needle again. " + private("DUE-22 second prompt")
	scriptDueCapacityTurns(t, self.laptop.model, "due22-targets", prompt, turns)
	helper := []*dueCapacityTurn{{calls: []*computetest.ScriptedToolCall{due22Rg("due22-child", "big")}}, {text: childAnswer}}
	scriptDueCapacityTurns(t, self.laptop.model, "due22-helper", childPrompt, helper)

	if err := self.app.view.Prompt(agentId, prompt); err != nil {
		t.Fatal(err)
	}
	planned.await(ctx, t, "its second plan")
	planned.release()
	launch.await(ctx, t, "its launch")
	workspace := self.workspace(t, self.laptop, known)
	if err := os.Mkdir(filepath.Join(workspace, "small"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range places {
		if err := os.WriteFile(filepath.Join(workspace, "small", name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	due22Write(t, filepath.Join(workspace, "big"), self.repoBytes)
	launch.release()
	critical.await(ctx, t, "the turn after its launch")
	helper[0].await(ctx, t, "the helper's search")
	helper[0].release()
	self.app.awaitWhere(ctx, t, "the helper's search", func(event *sidecar.HarnessEvent) bool {
		var id string
		return event.Type == sidecar.HarnessEventToolExecutionStart && event.Decode("toolCallId", &id) && id == helper[0].calls[0].Id
	}, 1)
	// The call of the agent's own turn, which the test holds, is lowered too.
	const own = 1
	due22AwaitLowered(ctx, t, "the helper's search beside the agent's own call", due22First, own+1)

	// Critical heat pauses the helper. The turn Sam asked for goes on.
	waits := self.app.hostWaits(self.laptop, "thermal")
	self.read(ctx, t, self.laptop, func(sample *sidecar.HarnessHostSample) { sample.Thermal = "critical" })
	self.app.awaitHostWaits(ctx, t, self.laptop, "thermal", waits, 1)
	due22AwaitLeft(ctx, t, "critical heat", own)
	critical.release()
	wait.await(ctx, t, "the turn after its search at critical heat")
	if again := self.app.hostWaits(self.laptop, "thermal"); again != waits+1 {
		t.Fatalf("%d calls waited for the laptop to cool, want the helper's alone", again-waits)
	}
	wait.release()
	self.read(ctx, t, self.laptop, func(sample *sidecar.HarnessHostSample) { sample.Thermal = "nominal" })
	helper[1].await(ctx, t, "the helper's answer")
	helper[1].release()
	checks[0].turn.await(ctx, t, "the helper's answer in its hands")
	if shown := dueLastRequest(t, self.laptop.model); !strings.Contains(shown, childAnswer) {
		t.Fatalf("the agent was not given its helper's answer:\n%s", shown)
	}

	for i, check := range checks {
		waits := self.app.hostWaits(self.laptop, "CPU")
		self.read(ctx, t, self.laptop, func(sample *sidecar.HarnessHostSample) {
			sample.Load, sample.Battery, sample.OnBattery, sample.Thermal = check.load, check.battery, check.battery < 1, check.thermal
		})
		check.turn.release()
		if check.waits {
			self.app.awaitHostWaits(ctx, t, self.laptop, "CPU", waits, 1)
			waits++
			self.read(ctx, t, self.laptop, func(sample *sidecar.HarnessHostSample) { sample.Load = .1 })
		}
		following := end
		if i+1 < len(checks) {
			following = checks[i+1].turn
		}
		following.await(ctx, t, "the turn after the search "+check.name)
		if got := self.app.hostWaits(self.laptop, "CPU"); got != waits {
			t.Fatalf("the search %s was shown waiting %d times too often", check.name, got-waits)
		}
	}
	end.release()
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	self.laptop.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = .1 })
	if err := self.app.view.Close(agentId); err != nil {
		t.Fatal(err)
	}
}

// Step 3. Nobody is at the desktop, so its agent runs there at full speed.
// Sam comes back and types, and the work is below Sam's at once. With the
// desktop then full of Sam's own programs, its agent's next step goes to the
// laptop.
func (self *due22Case) checkReturn(ctx context.Context, t testing.TB, private func(string) string) {
	t.Helper()
	const name, back = "sam-desktop", "I am back at my desk"
	desk := self.desktop.openDesk(ctx, t, "due22-desktop")
	view := newDueHostView(t, "desktop", desk.app)
	view.registerKey(t)
	known := map[string]bool{}
	entries, err := os.ReadDir(self.desktop.workspaces)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		known[entry.Name()] = true
	}
	const width = 2
	searches := &dueCapacityTurn{}
	for i := range width {
		searches.calls = append(searches.calls, due22Rg(fmt.Sprintf("due22-desktop-%d", i), "big"))
	}
	prompt := "Search the desktop's notes. " + private("DUE-22 desktop prompt")
	end := &dueCapacityTurn{text: "The desktop's notes name no place."}
	scriptDueCapacityTurns(t, self.desktop.model, "due22-desk", prompt, []*dueCapacityTurn{searches})
	scriptDueCapacityTurns(t, self.desktop.model, "due22-back", back, []*dueCapacityTurn{end})
	self.app.manage(t, self.desktop)
	agent := self.desktop.agent(t, self.app.launch(ctx, t, self.desktop, name, prompt, sidecar.HarnessToolRg))
	searches.await(ctx, t, "its searches")
	due22Write(t, filepath.Join(self.workspace(t, self.desktop, known), "big"), self.repoBytes)
	console := desk.console(ctx, t, name)
	due22AwaitNone(ctx, t, "the work before")

	// Half a second of the desktop's CPU goes by with nothing lowered.
	begun := due22Cpu(t)
	searches.release()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for due22Cpu(t)-begun < due22Search/12 {
		if threads := due22Lowered(t); len(threads) != 0 {
			t.Fatalf("with nobody at the desktop its work was lowered: %+v", threads)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("the desktop's searches took no CPU: %v", ctx.Err())
		}
	}

	due22Type(ctx, t, console, "the busy desktop", back)
	returned := time.Now()
	console.press(t, dueConsoleEnter)
	due22AwaitLowered(ctx, t, "the desktop's searches", due22First, width)
	if took := time.Since(returned); took > due22Act {
		t.Fatalf("the desktop's work took %s to drop below Sam's", took)
	}
	end.await(ctx, t, "Sam's words")
	end.release()
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	console.leave(t)
	calls := self.desktop.model.Calls()
	self.world.checkRecord(ctx, t, self.laptop.record, self.desktop, agent, calls[len(calls)-2:], back)

	view.openSessions(ctx, t, self.laptop)
	view.forgetTasks(t)
	scouts := view.openScouts(ctx, t, self.desktop, "sam-desk-pages", []*dueHostDevice{self.laptop, self.desktop}, dueScoutStep("away", 30))
	self.read(ctx, t, self.desktop, func(sample *sidecar.HarnessHostSample) { sample.Load = 1 })
	scouts.plan.release()
	if got := scouts.host(ctx, t, "away"); got != self.laptop {
		t.Fatalf("the full desktop kept the step")
	}
	self.read(ctx, t, self.desktop, func(sample *sidecar.HarnessHostSample) { sample.Load = .1 })
	scouts.finish(ctx, t, view, self.desktop)
}
