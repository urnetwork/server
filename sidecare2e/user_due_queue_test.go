//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-13: short of capacity, the first pass runs first (DESIGN-COMPUTE.md §35.13, §34.6, §34.8).
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The atlas's children, ready at once, and how many agents one run has at work.
const (
	due13PartCount  = 36
	due13ExtraCount = 10
	due13Backstop   = 32

	due13Lead   = "atlas-lead"
	due13Check  = "atlas-check"
	due13Needle = "needle-meridian"
	// A search that reads every line to its end, so it keeps a core busy.
	due13Pattern = "(?:x+x+x+x+x+)+y|needle-[a-z]+"
	// How much more of each line the archive's search tries, and how many files it reads, so that it still runs when a
	// check has been launched beside it. Once it has made room for the check, the last few files are enough.
	due13LongRuns     = 60
	due13ArchiveCount = 96
	due13ArchiveKept  = 2
	due13Brief        = "Each part names its map, its scale and its legend.\n"
)

// The laptop's counters, for real ones would show the machine this suite runs on. The laptop is cool and has room, and
// a search the case watches keeps all eight cores busy for as long as it is at work.
type due13Meter struct {
	stateLock sync.Mutex
	searching func() bool
	// closed at the next sample that finds a search at work
	busy chan struct{}
}

func newDue13Meter() *due13Meter { return &due13Meter{busy: make(chan struct{})} }

// See sidecar.HarnessHostMeterForTest.
func (self *due13Meter) Measure(ctx context.Context, sample *sidecar.HarnessHostSample) error {
	searching := func() func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.searching
	}()
	sample.Model, sample.Physical, sample.Logical = "due13", 8, 8
	sample.Total, sample.Available = 64*1024*1024*1024, 48*1024*1024*1024
	sample.Volumes = []sidecar.HarnessHostVolume{{Name: "workspace", Total: 1024 * 1024 * 1024 * 1024, Free: 900 * 1024 * 1024 * 1024, BytesPerSecond: 1024 * 1024 * 1024}}
	sample.Battery, sample.Thermal, sample.Load = 1, "nominal", 0
	if searching != nil && searching() {
		sample.Load = 1
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		close(self.busy)
		self.busy = make(chan struct{})
	}
	return nil
}

// It never warns of memory.
func (self *due13Meter) WatchPressure(notify func()) func() { return func() {} }

// Has the cores busy whenever searching says so.
func (self *due13Meter) watch(searching func() bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.searching = searching
}

// What closes at the next sample that finds a search at work.
func (self *due13Meter) nextBusy() <-chan struct{} {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.busy
}

// Puts the meter in place of the platform's counters.
func (self *due13Meter) install(core *sidecar.SidecarSettings) {
	if core.Harness == nil {
		core.Harness = sidecar.DefaultHarnessSettings()
	}
	core.Harness.SetHostMeterForTest(self)
}

// Every event of the laptop's Harness, each child's too, which the app hears only for the agents it has opened.
func (self *dueDesk) hearAll(t testing.TB) *dueDeskEvents {
	t.Helper()
	heard := newDueDeskEvents(self.settings.TerminalTimeout)
	t.Cleanup(self.harness.Subscribe(func(event *sidecar.HarnessEvent) {
		line, err := event.Json()
		if err != nil {
			t.Errorf("read an event of the laptop's Harness: %v", err)
			return
		}
		heard.OnEvent(string(line))
	}))
	return heard
}

// Waits until the state the events tell of satisfies ready.
func (self *dueDeskEvents) until(ctx context.Context, t testing.TB, what string, ready func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.timeout)
	defer cancel()
	for {
		events, changed := self.read(t)
		if ready() {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v, after %s", what, ctx.Err(), dueEventTail(events))
		}
	}
}

// One wait as its two events tell it: which event opened it and which closed it, or -1.
type dueHeardWait struct {
	sidecar.HarnessWaitRecord
	agent       string
	opened, end int
}

// Every wait heard so far on this row of Appendix K, oldest first.
func (self *dueDeskEvents) waits(t testing.TB, row string) []*dueHeardWait {
	t.Helper()
	events, _ := self.read(t)
	waits, open := []*dueHeardWait{}, map[uint64]*dueHeardWait{}
	for i := range events {
		record := events[i].Wait()
		if record == nil || record.Row != row {
			continue
		}
		if wait := open[record.Id]; wait != nil {
			wait.end = i
			continue
		}
		wait := &dueHeardWait{HarnessWaitRecord: *record, agent: events[i].Agent, opened: i, end: -1}
		open[record.Id] = wait
		waits = append(waits, wait)
	}
	return waits
}

// Waits until the call of this id runs, which is once its foreground time counts, and returns its agent.
func (self *dueDeskEvents) awaitRunning(ctx context.Context, t testing.TB, what, callId string) string {
	t.Helper()
	var agent string
	self.until(ctx, t, what+" to run", func() bool {
		for _, wait := range self.waits(t, "K-21") {
			if wait.CallId == callId {
				agent = wait.agent
			}
		}
		return agent != ""
	})
	return agent
}

// Whether the call of this id is at work: it has started, has not ended and waits for no host.
func (self *dueDeskEvents) working(callId string) bool {
	self.stateLock.Lock()
	events := self.events[:len(self.events):len(self.events)]
	self.stateLock.Unlock()
	started, open := false, map[uint64]bool{}
	for i := range events {
		event := &events[i]
		switch event.Type {
		case sidecar.HarnessEventToolExecutionStart, sidecar.HarnessEventToolExecutionEnd:
			if due13Tool(event.Type, callId)(event) {
				started = event.Type == sidecar.HarnessEventToolExecutionStart
			}
		case sidecar.HarnessEventWait:
			if record := event.Wait(); record != nil && record.Row == "K-97" && record.CallId == callId {
				if record.Phase == sidecar.HarnessWaitPhaseStart {
					open[record.Id] = true
				} else {
					delete(open, record.Id)
				}
			}
		}
	}
	return started && len(open) == 0
}

// Waits until the laptop's counters have shown a search at work.
func (self *dueDesk) awaitBusy(ctx context.Context, t testing.TB, meter *due13Meter, what string) {
	t.Helper()
	busy := meter.nextBusy()
	self.clock.advanceTo(t, self.clock.Now().Add(sidecar.DefaultHarnessSettings().Hosts.SampleInterval))
	window, cancel := context.WithTimeout(ctx, self.settings.TerminalTimeout)
	defer cancel()
	select {
	case <-busy:
	case <-window.Done():
		t.Fatalf("the laptop took no sample of %s at work: %v", what, window.Err())
	}
}

// The laptop's agents by name.
func (self *dueDesk) named(prefix string) map[string]sidecar.HarnessAgent {
	agents := map[string]sidecar.HarnessAgent{}
	for _, agent := range self.harness.Agents() {
		if strings.HasPrefix(agent.Name(), prefix) {
			agents[agent.Name()] = agent
		}
	}
	return agents
}

// The agents of this prefix whose run now waits on this row, and for which cause.
func (self *dueDesk) waitingOn(prefix, row string) map[string]sidecar.HarnessWaitCause {
	causes := map[string]sidecar.HarnessWaitCause{}
	for name, agent := range self.named(prefix) {
		for _, wait := range self.harness.RunWaits(agent.Run().Id()).Open {
			if wait.Row == row {
				causes[name] = wait.Cause
			}
		}
	}
	return causes
}

// Waits until Dana's phone lists each of these children below the lead, waiting. A child whose model has yet to answer
// waits too, so the state alone tells no queued child from one at work.
func (self *dueDesk) phoneShowsQueued(ctx context.Context, t testing.TB, parent string, queued map[string]sidecar.HarnessWaitCause) {
	t.Helper()
	// each child's status is a push of its own, and 46 come at once
	window, cancel := context.WithTimeout(ctx, 2*self.settings.TerminalTimeout)
	defer cancel()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for began := time.Now(); ; {
		listed := readUserBotAgentsJson[sidecar.AgentList](t, self.phone.Agents().List)
		states, waiting := map[string]string{}, 0
		for _, entry := range listed.Agents {
			if entry == nil || entry.Parent != parent {
				continue
			}
			states[entry.Name] = entry.State
			if _, ok := queued[entry.Name]; ok && entry.State == string(sidecar.AgentStateWaiting) {
				waiting++
			}
		}
		if waiting == len(queued) {
			t.Logf("the phone showed the %d queued children after %s, with status writes refused: %v", waiting, time.Since(began).Round(time.Second), self.refusals.list())
			return
		}
		select {
		case <-tick.C:
		case <-window.Done():
			t.Fatalf("the phone shows %d of %d queued children: %v, with status writes refused: %v", waiting, len(queued), states, self.refusals.list())
		}
	}
}

// One child of the atlas: a pass-1 part or a later extra.
func due13Child(kind string, number int) string { return fmt.Sprintf("%s-%02d", kind, number) }

// The names of these children in order.
func due13Children(kind string, from, through int) []string {
	names := []string{}
	for number := from; number <= through; number++ {
		names = append(names, due13Child(kind, number))
	}
	return names
}

// The file a child writes, in a folder of its own: children that write into one folder are told of each other, and
// each word of that is a turn more.
func due13File(folder, name string) string { return folder + "/" + name + "/text.md" }

// The lead's plan: 36 parts and their check in the first pass, 10 extras later.
func due13Plan() duePlan {
	plan := duePlan{Goal: "Write the atlas", Ask: "Write the atlas's parts and check them.", Done: "Every part is written and checked.",
		FirstPass: []string{"parts", "check"}, Deadline: "5:00 pm", Estimate: 10}
	for _, name := range due13Children("part", 1, due13PartCount) {
		plan.Steps = append(plan.Steps, dueStep{Id: name, Title: "Write " + name, State: "todo", Pass: 1, Estimate: 5, Makes: []string{due13File("parts", name)}})
	}
	plan.Steps = append(plan.Steps, dueStep{Id: "check", Title: "Check the parts", State: "todo", Pass: 1, Estimate: 5, Makes: []string{"checks/parts.md"}})
	for _, name := range due13Children("extra", 1, due13ExtraCount) {
		plan.Steps = append(plan.Steps, dueStep{Id: name, Title: "Write " + name, State: "todo", Pass: "later", Estimate: 5, Makes: []string{due13File("extras", name)}})
	}
	return plan
}

// What a child is launched to do.
func due13Instructions(path string) string { return "Write " + path + "." }

// The launches of these children, each to write one file of the plan.
func due13Launches(t testing.TB, model, folder string, names []string) []*computetest.ScriptedToolCall {
	t.Helper()
	calls := []*computetest.ScriptedToolCall{}
	for _, name := range names {
		path := due13File(folder, name)
		if name == due13Check {
			path = "checks/parts.md"
		}
		calls = append(calls, dueCall(t, "launch-"+name, "agent_launch", &dueLaunch{Name: name, Model: model, Instructions: due13Instructions(path),
			Tools: []string{"read", "grep", "write"}, Paths: []string{path}, Workspace: "shared"}))
	}
	return calls
}

// The archive's search: due13Pattern's, with many more runs of x to try on each line.
func due13LongPattern() string {
	return "(?:" + strings.Repeat("x+", due13LongRuns) + ")+y|needle-[a-z]+"
}

// Fills a folder of the lead's with this many files that take a search a while to read, the needle in the last.
func (self *dueDesk) due13Tree(t testing.TB, folder string, fileCount int) {
	t.Helper()
	line := strings.Repeat("x", 8*1024-1) + "\n"
	text := strings.Repeat(line, 128)
	for i := range fileCount {
		if i == fileCount-1 {
			text += due13Needle + "\n"
		}
		self.put(t, fmt.Sprintf("%s/%03d.txt", folder, i), text)
	}
}

// Takes the files of a folder of the lead's away again, but for the last few.
func (self *dueDesk) due13Trim(t testing.TB, folder string, keepCount int) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(self.workspace, "*", folder, "*.txt"))
	if err != nil || len(paths) <= keepCount {
		t.Fatalf("%s holds %d files: %v", folder, len(paths), err)
	}
	slices.Sort(paths)
	for _, path := range paths[:len(paths)-keepCount] {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

// The child each of these answers is for, read from the file its request names.
func (self *dueDesk) due13Asked(t testing.TB, folder string, names []string, turns []*dueTurn) []string {
	t.Helper()
	asked := []string{}
	for _, turn := range turns {
		text := dueText(self.heard(t, turn))
		found := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !strings.Contains(text, due13Instructions(due13File(folder, name))) })
		if len(found) != 1 {
			t.Fatalf("a request names the files of %v", found)
		}
		asked = append(asked, found[0])
	}
	return asked
}

// Waits for this many requests to a model and returns them.
func (self *dueDesk) awaitCalls(ctx context.Context, t testing.TB, heard *dueDeskEvents, role *dueRole, turns []*dueTurn, count int) []*sidecar.InferRequest {
	t.Helper()
	for _, turn := range turns[:count] {
		role.request(ctx, t, turn)
	}
	return self.calls(role.model)
}

// DUE-13. The lead of an atlas launches 46 children under a backstop of 32
// agents at work: the 36 of its first pass run before any of the 10 later ones,
// and take a busy core back from them.
func TestE2eUserDue13(t *testing.T) {
	leadServed, leadModel := dueNamedModel("due13-lead", nil)
	partServed, partModel := dueNamedModel("due13-part", nil)
	// the bench found this model better off with its long calls in the foreground, so its search stays one call however long
	// the check takes to launch (§34.6)
	extraServed, extraModel := dueNamedModel("due13-extra", &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-14", JobForegroundMs: (10 * time.Minute).Milliseconds()})
	meter := newDue13Meter()
	configure := func(core *sidecar.SidecarSettings) {
		meter.install(core)
		// a desktop has 200 of one run's agents at work (§53.7): this laptop is set to the 32 every other host has, which
		// the atlas's 46 children pass
		core.Harness.AgentDesktopConcurrentCount = due13Backstop
	}
	// 31 agents open in one step, each with writes of its own to her network's record
	withDueDesk(t, closeDueCase(t, "DUE-13", &dueOptions{Hour: 15, Models: []*sidecar.InferManifestModel{leadServed, partServed, extraServed}, Configure: configure, StepWait: 2 * time.Minute}), func(t testing.TB, ctx context.Context, desk *dueDesk) {
		desk.knows(ctx, t, partModel, extraModel)
		greeted, heard := len(desk.calls(extraModel)), desk.hearAll(t)
		meter.watch(func() bool { return heard.working("survey") || heard.working("archive") })
		leadId, lead := desk.agent(t, due13Lead, leadModel)
		desk.due13Tree(t, "survey", 16)
		desk.due13Tree(t, "archive", due13ArchiveCount)
		desk.put(t, "brief.md", due13Brief)
		role, parts, extras := desk.role(leadModel), desk.role(partModel), desk.role(extraModel)
		partNames, extraNames := due13Children("part", 1, due13PartCount), due13Children("extra", 1, due13ExtraCount)

		// the lead plans, and its own search shows the laptop what a search takes: every core. Behind the plan it starts once
		// the model has ended its answer. A search beside a call to the laptop's own model is no measure of either
		planned := role.turn(t, "", dueCall(t, "plan", "work_plan", due13Plan()), dueCall(t, "survey", "grep", map[string]any{"pattern": due13Pattern, "path": "survey"}))
		first := role.turn(t, "", due13Launches(t, partModel, "parts", partNames[:due13Backstop-1])...)
		if err := desk.view.Prompt(leadId, "Write the atlas's 36 parts and check them, then the 10 extras, in 2 hours. It is for "+desk.privacy.word("DUE-13 reader")); err != nil {
			t.Fatal(err)
		}
		role.request(ctx, t, planned)
		planned.stall.Release()
		heard.awaitRunning(ctx, t, "the lead's search", "survey")
		desk.awaitBusy(ctx, t, meter, "the lead's search")
		// the search ends and leaves the cores idle again
		heard.until(ctx, t, "the end of the lead's search", func() bool {
			return len(heard.matching(t, due13Tool(sidecar.HarnessEventToolExecutionEnd, "survey"))) == 1
		})
		if request := role.request(ctx, t, first); !strings.Contains(dueText(request), due13Needle) {
			t.Fatalf("the lead's search found\n%s", dueTail(request))
		}

		// 31 parts take the places beside the lead's own; the 10 extras ask next, and the last 5 parts after them
		partTurns := []*dueTurn{}
		for range due13PartCount {
			partTurns = append(partTurns, parts.turn(t, "This part is written."))
		}
		extraTurns := []*dueTurn{extras.turn(t, "", dueCall(t, "archive", "grep", map[string]any{"pattern": due13LongPattern(), "path": "archive"}))}
		for range due13ExtraCount - 1 {
			extraTurns = append(extraTurns, extras.turn(t, "This extra is written."))
		}
		rest := role.turn(t, "", append(due13Launches(t, extraModel, "extras", extraNames), due13Launches(t, partModel, "parts", partNames[due13Backstop-1:])...)...)
		waited := role.turn(t, "", dueCall(t, "wait-parts", "agent_wait", map[string]any{"agents": partNames, "mode": "all"}))
		first.stall.Release()
		heard.until(ctx, t, "31 parts at work", func() bool { return len(heard.started(t, desk.named("part-"))) == due13Backstop-1 })
		role.request(ctx, t, rest)
		rest.stall.Release()
		if answer := dueText(role.request(ctx, t, waited)); strings.Count(answer, `"launched"`) != due13PartCount+due13ExtraCount {
			t.Fatalf("the lead launched %d children:\n%s", strings.Count(answer, `"launched"`), dueTail(desk.heard(t, waited)))
		}
		heard.until(ctx, t, "15 children waiting for a place", func() bool { return len(desk.waitingOn("", "K-33")) == 15 })

		// 1: a part takes the lead's place while it waits; the other 4 and all 10 extras wait, cause agent
		waited.stall.Release()
		desk.awaitCalls(ctx, t, heard, parts, partTurns, due13Backstop)
		queued := desk.waitingOn("", "K-33")
		for name, cause := range queued {
			if cause != sidecar.HarnessWaitAgent {
				t.Fatalf("%s waits for a place with cause %q", name, cause)
			}
		}
		if waitingParts, waitingExtras := desk.waitingOn("part-", "K-33"), desk.waitingOn("extra-", "K-33"); len(waitingParts) != due13PartCount-due13Backstop ||
			len(waitingExtras) != due13ExtraCount || len(queued) != len(waitingParts)+len(waitingExtras) {
			t.Fatalf("%v wait for a place", queued)
		}
		desk.phoneShowsQueued(ctx, t, due13Lead, queued)
		desk.interruptStore(t)

		// 2: as parts end, the waiting parts start and no extra does
		for _, turn := range partTurns[:4] {
			turn.stall.Release()
		}
		desk.awaitCalls(ctx, t, heard, parts, partTurns, due13PartCount)
		if waiting := desk.waitingOn("extra-", "K-33"); len(waiting) != due13ExtraCount || len(desk.calls(extraModel)) != greeted {
			t.Fatalf("with every part at work, %d extras wait and %d have asked their model", len(waiting), len(desk.calls(extraModel))-greeted)
		}
		// no part waits any more, so the extras start as places come free
		again := role.turn(t, "", dueCall(t, "wait-extras", "agent_wait", map[string]any{"agents": extraNames, "mode": "any"}))
		for _, turn := range partTurns[4:] {
			turn.stall.Release()
		}
		if answer := dueText(role.request(ctx, t, again)); strings.Count(answer, "This part is written.") < due13PartCount {
			t.Fatalf("the lead heard of %d parts", strings.Count(answer, "This part is written."))
		}
		again.stall.Release()
		desk.awaitCalls(ctx, t, heard, extras, extraTurns, due13ExtraCount)
		heard.wantOrder(t, desk.named("part-"), desk.named("extra-"))

		// 3: one extra's search takes the idle cores while the others hold long calls of their own
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("the archive's search, as the events tell it:\n%s", heard.due13Story(t, "archive"))
			}
		})
		ended := func() bool {
			return len(heard.matching(t, due13Tool(sidecar.HarnessEventToolExecutionEnd, "archive"))) != 0
		}
		archived := extras.turn(t, "The archive names the meridian.")
		extraTurns[0].stall.Release()
		searching := heard.awaitRunning(ctx, t, "an extra's search", "archive")
		desk.awaitBusy(ctx, t, meter, "an extra's search")
		// an extra ends and the lead asks its model what is next. That is first-pass work too: the search makes room for it,
		// and runs again once the model has answered
		atWork := desk.due13Asked(t, "extras", extraNames, extraTurns[2:])
		wait := func(id string, names []string) *computetest.ScriptedToolCall {
			return dueCall(t, id, "agent_wait", map[string]any{"agents": names, "mode": "any"})
		}
		// the lead launches the first pass's check as one more extra ends, and waits for the others. It asks its model nothing
		// in between, so the check is all of the first pass that then asks for a core
		launched := role.turn(t, "", wait("wait-next", atWork[:1]), due13Launches(t, partModel, "checks", []string{due13Check})[0], wait("wait-others", atWork[1:]))
		extraTurns[1].stall.Release()
		role.request(ctx, t, launched)
		asked := len(desk.calls(leadModel))
		heard.until(ctx, t, "the extra's search to stop for the lead", func() bool { return heard.searchWaits(t, searching, "archive") || ended() })
		launched.stall.Release()
		heard.until(ctx, t, "the extra's search to run again", func() bool { return heard.working("archive") || ended() })
		if ended() {
			t.Fatal("the extra's search ended before the check was launched")
		}
		desk.awaitBusy(ctx, t, meter, "the extra's search, run again,")

		// 4: the check needs a core: it is launched though the search goes on, the search stops and waits, and the check runs
		// through at once
		read := parts.turn(t, "", dueCall(t, "check-read", "read", map[string]string{"path": "brief.md"}))
		checked := parts.turn(t, "The parts are checked.")
		// the lead stays for the extras still at work, so that each one's end finds it waiting
		stayed := role.turn(t, "", dueCall(t, "wait-rest", "agent_wait", map[string]any{"agents": extraNames, "mode": "all"}))
		finished := role.turn(t, "The atlas is written.")
		extraTurns[2].stall.Release()
		parts.request(ctx, t, read)
		heard.until(ctx, t, "the extra's search to stop for the check", func() bool { return heard.searchWaits(t, searching, "archive") || ended() })
		if ended() {
			t.Fatal("the extra's search ended before the check needed its core, so nothing was preempted")
		}
		stops := slices.DeleteFunc(heard.waits(t, "K-97"), func(wait *dueHeardWait) bool { return wait.CallId != "archive" })
		t.Logf("the first pass has stopped the extra's search %d times", len(stops))
		read.stall.Release()
		if answer := dueText(parts.request(ctx, t, checked)); !strings.Contains(answer, strings.TrimSpace(due13Brief)) {
			t.Fatalf("the check read\n%s", answer)
		}
		if count := len(desk.calls(leadModel)); count != asked {
			t.Fatalf("the lead asked its model %d times beside the check, so the search may have stopped for that", count-asked)
		}
		checked.stall.Release()
		check, ok := desk.named(due13Check)[due13Check]
		if !ok {
			t.Fatal("the laptop lists no check")
		}
		desk.idle(ctx, t, check)
		if ended() {
			t.Fatal("the check ended after the later search it was to run before")
		}
		for _, row := range []string{"K-23", "K-33"} {
			for _, wait := range heard.waits(t, row) {
				if wait.agent == check.Id().String() {
					t.Fatalf("the check waited on %s with cause %s", wait.On, wait.Cause)
				}
			}
		}

		// the cores are idle again: the same search runs whole, asked for once. It starts from the first file every time, so
		// the last few show that it ran
		desk.due13Trim(t, "archive", due13ArchiveKept)
		extraTurns[3].stall.Release()
		if answer := dueText(role.request(ctx, t, stayed)); !strings.Contains(answer, "The parts are checked.") {
			t.Fatalf("the lead did not hear of the check:\n%s", dueTail(desk.heard(t, stayed)))
		}
		stayed.stall.Release()
		if answer := dueText(extras.request(ctx, t, archived)); !strings.Contains(answer, due13Needle) {
			t.Fatalf("the search that ran again found\n%s", answer)
		}
		if started := heard.matching(t, due13Tool(sidecar.HarnessEventToolExecutionStart, "archive")); len(started) != 1 {
			t.Fatalf("the extra asked for its search %d times", len(started))
		}
		archived.stall.Release()
		for _, turn := range extraTurns[4:] {
			turn.stall.Release()
		}
		if answer := dueText(role.request(ctx, t, finished)); strings.Count(answer, "This extra is written.") < due13ExtraCount-1 || !strings.Contains(answer, "The archive names the meridian.") {
			t.Fatalf("the lead did not hear of every extra:\n%s", dueTail(desk.heard(t, finished)))
		}
		finished.stall.Release()
		for _, agent := range desk.named("") {
			desk.idle(ctx, t, agent)
		}
		if open := desk.harness.RunWaits(lead.Run().Id()).Open; len(open) != 0 {
			t.Fatalf("the lead's run still waits on %+v", open)
		}
		desk.says(t, due26Laptop, due26RunView, "Write the atlas's 36 parts")
	})
}

// Finds an event of the tool call of this id.
func due13Tool(kind sidecar.HarnessEventType, callId string) func(*sidecar.HarnessEvent) bool {
	return func(event *sidecar.HarnessEvent) bool {
		var id string
		return event.Type == kind && event.Decode("toolCallId", &id) && id == callId
	}
}

// Where each event that satisfies found stands.
func (self *dueDeskEvents) matching(t testing.TB, found func(*sidecar.HarnessEvent) bool) []int {
	t.Helper()
	events, _ := self.read(t)
	at := []int{}
	for i := range events {
		if found(&events[i]) {
			at = append(at, i)
		}
	}
	return at
}

// A call's start, its end and its waits, with every wait for a host or a key and the last report of the laptop, for a
// test that failed.
func (self *dueDeskEvents) due13Story(t testing.TB, callId string) string {
	t.Helper()
	events, _ := self.read(t)
	lines, report := []string{}, ""
	for i := range events {
		event := &events[i]
		record := event.Wait()
		shown := record != nil && (record.CallId == callId || record.Row == "K-97" || record.Row == "K-19") ||
			due13Tool(sidecar.HarnessEventToolExecutionStart, callId)(event) || due13Tool(sidecar.HarnessEventToolExecutionEnd, callId)(event)
		if !shown && event.Type != sidecar.HarnessEventHosts {
			continue
		}
		text, err := event.Json()
		if err != nil {
			text = []byte(err.Error())
		}
		line := fmt.Sprintf("%d %s", i, text[:min(len(text), 700)])
		if shown {
			lines = append(lines, line)
		} else {
			report = line
		}
	}
	return strings.Join(append(lines[max(0, len(lines)-40):], report), "\n")
}

// Where each of these agents' first work began, which is after it got its place.
func (self *dueDeskEvents) started(t testing.TB, agents map[string]sidecar.HarnessAgent) map[string]int {
	t.Helper()
	events, _ := self.read(t)
	ids := map[string]string{}
	for name, agent := range agents {
		ids[agent.Id().String()] = name
	}
	started := map[string]int{}
	for i := range events {
		if name := ids[events[i].Agent]; events[i].Type == sidecar.HarnessEventAgentStart && name != "" {
			if _, known := started[name]; !known {
				started[name] = i
			}
		}
	}
	return started
}

// Fails unless every first-pass child got its place before any later one did.
func (self *dueDeskEvents) wantOrder(t testing.TB, first, later map[string]sidecar.HarnessAgent) {
	t.Helper()
	firstStarted, laterStarted := self.started(t, first), self.started(t, later)
	if len(firstStarted) != due13PartCount || len(laterStarted) != due13ExtraCount {
		t.Fatalf("%d parts and %d extras started", len(firstStarted), len(laterStarted))
	}
	last := 0
	for _, at := range firstStarted {
		last = max(last, at)
	}
	for name, at := range laterStarted {
		if at < last {
			t.Fatalf("%s started while a part still waited for a place", name)
		}
	}
	ids := map[string]bool{}
	for _, agent := range later {
		ids[agent.Id().String()] = true
	}
	waited := slices.DeleteFunc(self.waits(t, "K-33"), func(wait *dueHeardWait) bool { return !ids[wait.agent] })
	if len(waited) < due13ExtraCount {
		t.Fatalf("%d of the extras' waits for a place were shown", len(waited))
	}
	for _, wait := range waited {
		if wait.Cause != sidecar.HarnessWaitAgent || wait.end < 0 {
			t.Fatalf("an extra's wait for a place reads %+v", wait.HarnessWaitRecord)
		}
	}
}

// Whether an agent's call is now stopped and waits for its host, having run before.
func (self *dueDeskEvents) searchWaits(t testing.TB, agent, callId string) bool {
	t.Helper()
	started := self.matching(t, due13Tool(sidecar.HarnessEventToolExecutionStart, callId))
	for _, wait := range self.waits(t, "K-97") {
		if wait.agent == agent && wait.CallId == callId && wait.end < 0 && len(started) == 1 && wait.opened > started[0] {
			if wait.Cause != sidecar.HarnessWaitHost {
				t.Fatalf("the stopped search waits with cause %q", wait.Cause)
			}
			return true
		}
	}
	return false
}

// A job as its call's answer names it.
type due13Job struct {
	Job    string `json:"job"`
	Status string `json:"status"`
}

// What the call of this id answered: the job it became.
func due13JobOf(t testing.TB, request *sidecar.InferRequest, callId string) due13Job {
	t.Helper()
	for _, message := range request.Messages {
		if message.Role != sidecar.InferRoleTool || message.ToolCallId != callId {
			continue
		}
		// the Harness's own line may follow the answer
		var job due13Job
		if err := json.NewDecoder(strings.NewReader(message.Text())).Decode(&job); err != nil || job.Job == "" {
			t.Fatalf("%s became no job: %v\n%s", callId, err, dueTail(request))
		}
		return job
	}
	t.Fatalf("the request holds no answer to %s:\n%s", callId, dueTail(request))
	return due13Job{}
}

// Whether the job this call became runs now, as its events tell it.
func (self *dueDeskEvents) jobRuns(callId string) bool {
	self.stateLock.Lock()
	events := self.events[:len(self.events):len(self.events)]
	self.stateLock.Unlock()
	runs := false
	for i := range events {
		event := &events[i]
		if event.Type != sidecar.HarnessEventJobStart && event.Type != sidecar.HarnessEventJobUpdate && event.Type != sidecar.HarnessEventJobEnd {
			continue
		}
		var call, status string
		if event.Decode("call", &call) && call == callId && event.Decode("status", &status) {
			runs = event.Type != sidecar.HarnessEventJobEnd && status == "running"
		}
	}
	return runs
}

// DUE-13, step 4. One child's search is a job of the first pass, keeps every
// core busy and is stopped for nothing. The check launched beside it asks its
// model, reads and writes at once, and so does the lead that hears of it.
func TestE2eUserDue13Quick(t *testing.T) {
	leadServed, leadModel := dueNamedModel("due13-lead", nil)
	indexServed, indexModel := dueNamedModel("due13-index", nil)
	checkServed, checkModel := dueNamedModel("due13-check", nil)
	index := &due11Child{name: "atlas-index", model: indexModel, path: "index.md", text: "# The archive\n", estimate: 20}
	check := &due11Child{name: due13Check, model: checkModel, path: "checks/parts.md", text: "Every part names its legend.\n", estimate: 5}
	meter := newDue13Meter()
	withDueDesk(t, closeDueCase(t, "DUE-13", &dueOptions{Hour: 15, Models: []*sidecar.InferManifestModel{leadServed, indexServed, checkServed}, Configure: meter.install}), func(t testing.TB, ctx context.Context, desk *dueDesk) {
		desk.knows(ctx, t, leadModel, indexModel, checkModel)
		heard := desk.hearAll(t)
		meter.watch(func() bool { return heard.jobRuns("index") })
		leadId, lead := desk.agent(t, due13Lead, leadModel)
		desk.due13Tree(t, "archive", due13ArchiveCount)
		desk.put(t, "brief.md", due13Brief)
		role := desk.role(leadModel)
		index.role, check.role = desk.role(indexModel), desk.role(checkModel)
		plan := duePlan{Goal: "Index the archive", Ask: "Index the archive and check its parts.", Done: "The index is written and the parts are checked.",
			FirstPass: []string{"index", "check"}, Deadline: "5:00 pm", Estimate: 20,
			Steps: []dueStep{{Id: "index", Title: "Index the archive", State: "doing", Pass: 1, Estimate: index.estimate, Makes: []string{index.path}},
				{Id: "check", Title: "Check the parts", State: "doing", Pass: 1, Estimate: check.estimate, Makes: []string{check.path}}}}
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("the long search, as the events tell it:\n%s", heard.due13Story(t, "index"))
			}
		})

		// the long search is a child's job in the first pass, and the laptop's counters show every core busy
		planned := role.turn(t, "", dueCall(t, "plan", "work_plan", plan))
		indexing := role.turn(t, "", dueCall(t, "launch-index", "agent_launch", &dueLaunch{Name: index.name, Model: index.model, Instructions: "Write " + index.path + ".",
			Tools: []string{"read", "grep", "write", "work_plan", "job_stop"}, Paths: []string{index.path}, Workspace: "shared"}))
		launched := role.turn(t, "", check.launch(t, "launch-check", time.Time{}),
			dueCall(t, "wait-check", "agent_wait", map[string]any{"agents": []string{check.name}, "mode": "all"}))
		searched := index.role.turn(t, "", dueCall(t, "index-plan", "work_plan", index.plan("doing")),
			dueCall(t, "index", "grep", map[string]any{"pattern": due13LongPattern(), "path": "archive", "background": true}))
		stopped := index.role.turn(t, "I have what I need of the archive.")
		if err := desk.view.Prompt(leadId, "Index the archive and check its parts, in 2 hours. It is for "+desk.privacy.word("DUE-13 index reader")); err != nil {
			t.Fatal(err)
		}
		for _, turn := range []*dueTurn{planned, indexing} {
			role.request(ctx, t, turn)
			turn.stall.Release()
		}
		role.request(ctx, t, launched)
		index.role.request(ctx, t, searched)
		searched.stall.Release()
		job := due13JobOf(t, index.role.request(ctx, t, stopped), "index")
		heard.until(ctx, t, "the long search to run", func() bool { return heard.jobRuns("index") })
		desk.awaitBusy(ctx, t, meter, "the long search")

		desk.interruptStore(t)

		// the check is launched into the busy laptop, and nothing it does waits
		read := check.role.turn(t, "", dueCall(t, "check-plan", "work_plan", check.plan("doing")), dueCall(t, "check-read", "read", map[string]string{"path": "brief.md"}))
		wrote := check.role.turn(t, "", check.deliver(t)...)
		checked := check.role.turn(t, "The parts are checked.")
		waited := role.turn(t, "", dueCall(t, "wait-index", "agent_wait", map[string]any{"agents": []string{index.name}, "mode": "all"}))
		launched.stall.Release()
		check.role.request(ctx, t, read)
		read.stall.Release()
		if answer := dueAnswer(t, check.role.request(ctx, t, wrote), "check-read"); !strings.Contains(answer, strings.TrimSpace(due13Brief)) {
			t.Fatalf("the check read\n%s", answer)
		}
		wrote.stall.Release()
		check.role.request(ctx, t, checked)
		checked.stall.Release()
		if answer := dueAnswer(t, role.request(ctx, t, waited), "wait-check"); !strings.Contains(answer, "The parts are checked.") {
			t.Fatalf("the lead did not hear of the check:\n%s", answer)
		}
		if !heard.jobRuns("index") {
			t.Fatal("the long search was no longer at work when the lead heard of the check, so nothing was passed")
		}
		desk.workspaceHolds(t, check.path, check.text)
		for _, row := range []string{"K-23", "K-33", "K-97"} {
			if waits := heard.waits(t, row); len(waits) != 0 {
				t.Fatalf("%d waits on %s beside the long search, the first %+v", len(waits), row, waits[0].HarnessWaitRecord)
			}
		}
		for _, wait := range heard.waits(t, "K-19") {
			if strings.Contains(wait.On, "call index ") {
				t.Fatalf("a call waited for the long search's keys: %+v", wait.HarnessWaitRecord)
			}
		}

		// the search is ended by its own agent, which writes the index
		written := index.role.turn(t, "", index.deliver(t)...)
		indexed := index.role.turn(t, "The archive is indexed.")
		done := role.turn(t, "", dueCall(t, "done", "work_plan", plan.with(map[string]string{"index": "done", "check": "done"})))
		finished := role.turn(t, "The archive is indexed and its parts are checked.")
		waited.stall.Release()
		stopped.release(dueCall(t, "stop-index", "job_stop", map[string]string{"id": job.Job}))
		index.role.request(ctx, t, written)
		heard.until(ctx, t, "the long search to end", func() bool { return !heard.jobRuns("index") })
		for _, turn := range []*dueTurn{written, indexed} {
			turn.stall.Release()
		}
		if answer := dueAnswer(t, role.request(ctx, t, done), "wait-index"); !strings.Contains(answer, "The archive is indexed.") {
			t.Fatalf("the lead did not hear of the index:\n%s", answer)
		}
		done.stall.Release()
		role.request(ctx, t, finished)
		finished.stall.Release()
		desk.idle(ctx, t, lead)
		desk.workspaceHolds(t, index.path, index.text)
		desk.says(t, due26Laptop, due26RunView, "The archive is indexed and its parts are checked.")
	})
}

// DUE-13, Also. An agent with every job place taken starts its queued
// first-pass job before the later one it queued first.
func TestE2eUserDue13Jobs(t *testing.T) {
	const summary, appendix = "summary.md", "appendix.md"
	// a weak model may have a later step in hand beside the first pass (§35.8)
	served, model := dueNamedModel("due13-jobs", nil)
	served.HarnessStrength, served.Measured, served.MeasuredOn = sidecar.HarnessStrengthWeak, true, "2026-12-14"
	served.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-14", TypedTools: sidecar.HarnessSwitchOn}
	meter := newDue13Meter()
	withDueDesk(t, closeDueCase(t, "DUE-13", &dueOptions{Hour: 15, Models: []*sidecar.InferManifestModel{served}, Configure: meter.install}), func(t testing.TB, ctx context.Context, desk *dueDesk) {
		heard := desk.hearAll(t)
		id, agent := desk.agent(t, "summary-writer", model)
		desk.due13Tree(t, "archive", 48)
		role := desk.role(model)
		plan := duePlan{Goal: "Write the summary", Ask: "Write the summary, then its appendix.", Done: "The summary is written.",
			FirstPass: []string{"summary"}, Deadline: "5:00 pm", Estimate: 10,
			Steps: []dueStep{{Id: "summary", Title: "Write the summary", State: "doing", Pass: 1, Estimate: 10, Makes: []string{summary}},
				{Id: "appendix", Title: "Write the appendix", State: "doing", Pass: "later", Estimate: 5, Makes: []string{appendix}}}}

		// as many searches as the agent has places for, each of them long: one that only reads becomes a job after 5 seconds
		// (CO-249), and all have to be at work while both writes ask
		count := sidecar.DefaultHarnessSettings().JobConcurrentCount
		searches, names := []*computetest.ScriptedToolCall{}, []string{}
		for i := range count {
			names = append(names, fmt.Sprintf("search-%d", i))
			searches = append(searches, dueCall(t, names[i], "grep", map[string]any{"pattern": fmt.Sprintf("%s|atlas-%d", due13LongPattern(), i), "path": "archive", "background": true}))
		}
		planned := role.turn(t, "", dueCall(t, "plan", "work_plan", plan))
		searched := role.turn(t, "", searches...)
		// only a job takes one of the places (§34.6)
		write := func(id, path, content string) *computetest.ScriptedToolCall {
			return dueCall(t, id, "write", map[string]any{"path": path, "content": content, "background": true})
		}
		later := role.turn(t, "", write("write-appendix", appendix, "# Appendix\n"))
		first := role.turn(t, "", write("write-summary", summary, "# Summary\n"))
		if err := desk.view.Prompt(id, "Write the summary, then its appendix, in 2 hours. It is for "+desk.privacy.word("DUE-13 summary reader")); err != nil {
			t.Fatal(err)
		}
		for _, turn := range []*dueTurn{planned, searched, later} {
			role.request(ctx, t, turn)
			turn.stall.Release()
		}

		// both writes ask for a place while the searches hold them all, the appendix first
		request := role.request(ctx, t, first)
		if job := due13JobOf(t, request, "write-appendix"); job.Status != "queued" {
			t.Fatalf("the appendix is %s with %d searches at work", job.Status, count)
		}
		stopFirst := role.turn(t, "", dueCall(t, "stop-first", "job_stop", map[string]string{"id": due13JobOf(t, request, names[0]).Job}))
		first.stall.Release()
		request = role.request(ctx, t, stopFirst)
		if job := due13JobOf(t, request, "write-summary"); job.Status != "queued" {
			t.Fatalf("the summary is %s with %d searches at work", job.Status, count)
		}
		open := heard.waits(t, "K-23")
		if len(open) != 2 {
			t.Fatalf("%d jobs wait for a place", len(open))
		}
		for _, wait := range open {
			if wait.Cause != sidecar.HarnessWaitJob || wait.end >= 0 {
				t.Fatalf("a queued write's wait reads %+v", wait.HarnessWaitRecord)
			}
		}
		desk.interruptStore(t)

		// one place comes free: the summary takes it, then the appendix
		rest, stops := []string{}, []*computetest.ScriptedToolCall{}
		for _, name := range names[1:] {
			job := due13JobOf(t, request, name).Job
			rest = append(rest, job)
			stops = append(stops, dueCall(t, "stop-"+name, "job_stop", map[string]string{"id": job}))
		}
		writes := []string{due13JobOf(t, request, "write-appendix").Job, due13JobOf(t, request, "write-summary").Job}
		for _, turn := range []*dueTurn{stopFirst,
			role.turn(t, "", dueCall(t, "wait-writes", "job_wait", map[string]any{"ids": writes, "mode": "all"})),
			role.turn(t, "", stops...),
			role.turn(t, "", dueCall(t, "wait-rest", "job_wait", map[string]any{"ids": rest, "mode": "all"})),
			role.turn(t, "", dueCall(t, "done", "work_plan", plan.with(map[string]string{"summary": "done", "appendix": "done"}))),
			role.turn(t, "The summary and its appendix are written.")} {
			turn.stall.Release()
		}
		desk.idle(ctx, t, agent)
		ends := map[string]int{}
		events, _ := heard.read(t)
		for i := range events {
			var call string
			if events[i].Type == sidecar.HarnessEventJobEnd && events[i].Decode("call", &call) {
				ends[call] = i
			}
		}
		waits := map[string]*dueHeardWait{}
		for _, wait := range heard.waits(t, "K-23") {
			waits[wait.CallId] = wait
		}
		laterWait, firstWait := waits["write-appendix"], waits["write-summary"]
		if laterWait == nil || firstWait == nil || laterWait.opened > firstWait.opened || firstWait.end < 0 || laterWait.end < firstWait.end ||
			ends["write-summary"] == 0 || ends["write-appendix"] < ends["write-summary"] {
			t.Fatalf("the appendix queued %+v and the summary %+v, and they ended at %v", laterWait, firstWait, ends)
		}
		desk.workspaceHolds(t, summary, "# Summary\n")
		desk.workspaceHolds(t, appendix, "# Appendix\n")
		desk.says(t, due26Laptop, due26RunView, "Write the summary, then its appendix")
	})
}
