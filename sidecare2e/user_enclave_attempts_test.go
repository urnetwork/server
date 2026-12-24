//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-7: several tries at once, the passing one kept. It runs at BOT-11's desk, whose laptop, enclave, cheap model and
// paired mentor are the case's: the signed policy adds what the bench measured, 3 attempts for the cheap model and none
// for the stronger one. The attempts, their copies, their checks and the choice between them are the product's. build1's
// agents work in the container's /workspace, a clone of Sam's Go repo, and git and the shell in it are real. The runner
// has no Go toolchain, so the image's go says what go test would of the repo's one function (userBot10Go).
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

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// what the bench measured for the cheap model
	userEnc7Attempts = 3
	// room for three attempts, the mentor's choice and its last look, and for one attempt with that look alone
	userEnc7Budget       = 3_500_000_000
	userEnc7SingleBudget = 1_500_000_000

	userEnc7Broken = "return a - b"
	// how the Harness begins an attempt's prompt, its judge's and the note on what it kept
	userEnc7Alone  = "Work only in the current isolated checkout."
	userEnc7Judge  = "Choose the best of these passing diffs"
	userEnc7Kept   = "passed the configured check. Its changes are in the workspace."
	userEnc7Answer = "Sum adds. All tests pass."
)

// See the file header.
type userEnc7Desk struct {
	*userBot11Desk
	// the container's /workspace and /tmp, where its agents see them
	workspace string
	copies    string
	repoId    sidecar.Id
	// the pushed commit, whose test fails
	first string
	// everything build1's app shows, of each agent
	feed *userParFeed
	// the turns scripted so far
	turnCount int
	races     int
}

// The policy Sam's devices verify: the bench measured three attempts for the cheap model, and no gain for the strong one.
func userEnc7Policy(policy *sidecar.ComputePolicy) {
	userBot11Policy(policy)
	policy.Tags = nil
	worker := policy.Provider(userTeeProvider).Models[0]
	worker.HarnessStrength, worker.Measured, worker.MeasuredOn = sidecar.HarnessStrengthStrong, true, "2026-12-14"
	worker.Amplifiers.ParallelAttempts = userEnc7Attempts
}

// The container has a /workspace and a /tmp of its own, and the runner can mount neither. Each command is started with
// the folder's own path where it names one of them, and in this machine's / where it names no folder.
func userEnc7Container(t testing.TB) *userParContainer {
	t.Helper()
	container := newUserParContainer(t)
	if err := os.WriteFile(filepath.Join(container.bin, "go"), []byte(userBot10Go), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(container.root, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	paths := strings.NewReplacer("/workspace", filepath.Join(container.root, "workspace"), "/tmp/ur-", filepath.Join(container.root, "tmp", "ur-"))
	home := "HOME=" + t.TempDir()
	container.prepare = func(cmd *exec.Cmd) {
		if cmd.Dir == container.root {
			cmd.Dir = "/"
		}
		for index := range cmd.Args {
			cmd.Args[index] = paths.Replace(cmd.Args[index])
		}
		// the image's root has a home the runner's user may not read
		cmd.Env = append(slices.DeleteFunc(cmd.Env, func(line string) bool { return strings.HasPrefix(line, "HOME=") }), home)
	}
	return container
}

// Runs one case at Sam's desk, with her Go repo cloned in her enclave.
func withUserEnc7Desk(t *testing.T, run func(ctx context.Context, t testing.TB, sam *userEnc7Desk)) {
	t.Helper()
	closing := newUserParDeskClose(t, "ENC-7", "default", &userParDeskReads{
		Once: "the paid models' script holds each turn to one request, and a turn left over fails the desk (withUserEnc7Desk)",
		Money: "the paid models answer behind a seller at a scripted charge no ledger books, and each attempt's receipt must name the charge " +
			"of its own calls (checkKept)",
		Record: "Sam's laptop opens each signed attempt, its parent, its diff and what became of it (checkKept)",
		Screen: "each step compares the desktop's row, the app's card and the terminal's output with what ran",
	})
	args := &userParDeskArgs{Who: "sam", Variant: "default", Close: closing, Compute: true, Build: userEnc7Container(t), Device: func(settings *sidecar.SidecarSettings) {
		settings.Infer.ComputeServiceRetryCount, settings.Infer.ComputeServiceRetryAfterMaxDuration = 1, time.Millisecond
		settings.Attest.FetchBaseUrls = nil
	}}
	withUserParDesk(t, "ENC-7", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		// three sessions are recorded side by side
		desk.settings.ShownTimeout = 2 * time.Minute
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{})
		if err != nil {
			t.Fatal(err)
		}
		parDeskExplain(t, model)
		sam := &userEnc7Desk{
			userBot11Desk: &userBot11Desk{desk: desk, model: model, container: args.Build},
			workspace:     filepath.Join(args.Build.root, "workspace"), copies: filepath.Join(args.Build.root, "tmp"),
		}
		sam.remote = newExtendedDirectComputeWorld(t, ctx, desk.compute, &directFixtureClock{}, &directComputeExtension{
			policy: userEnc7Policy,
			models: func(_ context.Context, world *directComputeWorld) []*protocol.InferCatalogModel {
				return userBot11Rows(world.policy.Policy)
			},
		})
		sam.remote.ledger.allowNetwork(desk.laptop.core.Identity().NetworkId)
		sam.pay(ctx, t, desk.laptop.core)
		sam.pay(ctx, t, desk.build.core)

		sam.repoId = desk.laptop.source(ctx, t, map[string]string{
			"go.mod":      "module example.com/orchard\n\ngo 1.27\n",
			"sum.go":      "package orchard\n\n// " + desk.canary("Sum adds two crates") + "\nfunc Sum(a, b int) int {\n\t" + userEnc7Broken + "\n}\n",
			"sum_test.go": "package orchard\n\n// " + desk.canary("TestSum wants 5 of 2 and 3") + "\n",
		})
		desk.build.clone(ctx, t, sam.repoId, sam.workspace)
		sam.first = desk.build.git.run("-C", sam.workspace, "rev-parse", "HEAD")
		sam.feed = newUserParFeed(ctx, desk.settings, "")
		defer desk.build.view.AddListener(sam.feed).Close()

		run(ctx, t, sam)
		if remaining := model.Remaining(); remaining != 0 {
			t.Fatalf("%d of the paid models' turns were never asked for", remaining)
		}
		for _, finding := range sam.remote.serviceLog.Scan() {
			t.Errorf("the broker's log holds %s", finding.Needle)
		}
		// the card's runs are agents of the program's, which the desk opened none of
		lines := []string{}
		for _, event := range sam.feed.shown() {
			line, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			lines = append(lines, string(line))
		}
		closing.Screens().Showed("enclave", "build1's app", strings.Join(lines, "\n"))
	})
}

// Adds turns to the paid models' script, and answers the place of the first.
func (self *userEnc7Desk) turns(t testing.TB, turns ...*computetest.ScriptedTurn) int {
	t.Helper()
	first := self.turnCount
	self.script(t, turns...)
	self.turnCount += len(turns)
	return first
}

// The workspace as Sam pushed it, the last run's work gone.
func (self *userEnc7Desk) reset(t testing.TB) {
	t.Helper()
	git := self.desk.build.git
	git.run("-C", self.workspace, "reset", "--hard", "--quiet", self.first)
	git.run("-C", self.workspace, "clean", "--force", "-d", "--quiet")
}

// The one line of sum.go that adds.
func (self *userEnc7Desk) sum(t testing.TB, directory string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(directory, "sum.go"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(line, "\treturn ") {
			return strings.TrimSpace(line)
		}
	}
	t.Fatalf("sum.go in %s returns nothing: %q", directory, data)
	return ""
}

// The copies of the workspace in the container.
func (self *userEnc7Desk) copyDirs(t testing.TB) []string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(self.copies, "ur-*"))
	if err != nil {
		t.Fatal(err)
	}
	return dirs
}

// One attempt: the change its model makes, and whether the test passes with it.
type userEnc7Change struct {
	line string
	pass bool
}

// An attempt as it ran: its place among the run's, its session, and the call that made its change.
type userEnc7Try struct {
	userEnc7Change
	index  int
	run    sidecar.Id
	callId string
}

// The three attempts of one prompt, all held at their first answer.
type userEnc7Race struct {
	agentId string
	from    int
	tries   []*userEnc7Try
	stalls  []*computetest.ScriptedStall
	// where each attempt is held again, its change made
	changed []*computetest.ScriptedStall
}

// Starts a run whose attempts make changes, and answers once every one of them has asked its model and is held there.
// None has touched anything yet: each has a clean copy of its own, and only a shell and its plan to work with.
func (self *userEnc7Desk) race(ctx context.Context, t testing.TB, prompt string, changes []userEnc7Change, start func() (agentId string)) *userEnc7Race {
	t.Helper()
	self.races++
	race := &userEnc7Race{from: len(self.feed.shown())}
	callId := func(index int) string { return fmt.Sprintf("try-%d-%d", self.races, index+1) }
	opening, rest := []*computetest.ScriptedTurn{}, []*computetest.ScriptedTurn{}
	for index, change := range changes {
		stall := computetest.NewScriptedStall(0)
		race.stalls = append(race.stalls, stall)
		opening = append(opening, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: userBot11Worker, AfterUserText: userEnc7Alone}, Stall: stall,
			ToolCalls: []*computetest.ScriptedToolCall{
				userBot9Call(t, "plan-"+callId(index), sidecar.AgentToolWorkPlan, map[string]any{
					"goal": "The tests pass", "done": "go test passes", "first_pass": []string{"Mend Sum"}, "deadline": "in an hour",
				}),
				userBot9Call(t, callId(index), "bash", map[string]any{"command": fmt.Sprintf("sed -i 's|%s|%s|' sum.go", userEnc7Broken, change.line)}),
			}})
		changed := computetest.NewScriptedStall(0)
		race.changed = append(race.changed, changed)
		rest = append(rest, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: userBot11Worker, AfterToolCallId: callId(index)}, Stall: changed, Text: []string{"The change is in."}})
		if !change.pass {
			// the failed check goes back once in each of the run's own three goes at it
			for range userBot10Answers - 1 {
				rest = append(rest, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: userBot11Worker, AfterUserText: "Check failed. Repair"}, Text: []string{"I can't see what is wrong."}})
			}
		}
	}
	first := self.turns(t, append(opening, rest...)...)
	race.agentId = start()
	for index, stall := range race.stalls {
		select {
		case <-stall.Reached():
		case <-ctx.Done():
			t.Fatalf("%d of %d attempts asked their model: %v\n%s", index, len(changes), ctx.Err(), userParShown(self.feed.shown()[race.from:]))
		}
	}

	runs := self.spawned(t, race.agentId, race.from, len(changes))
	race.tries = make([]*userEnc7Try, len(changes))
	for _, call := range self.model.Calls() {
		if call.Turn < first || first+len(changes) <= call.Turn {
			continue
		}
		index := slices.Index(runs, *call.Request.RunId)
		if index < 0 || race.tries[index] != nil {
			t.Fatalf("run %s asked for an attempt's first answer; the app shows %v", call.Request.RunId, runs)
		}
		race.tries[index] = &userEnc7Try{userEnc7Change: changes[call.Turn-first], index: index + 1, run: runs[index], callId: callId(call.Turn - first)}
		if !userBot9Holds(call, prompt) {
			t.Errorf("attempt %d was not given Sam's prompt", index+1)
		}
		// an attempt has nothing that reaches a mailbox, a calendar or anyone else
		for _, tool := range call.Request.Tools {
			if tool.Name != "bash" && tool.Name != sidecar.AgentToolWorkPlan {
				t.Errorf("attempt %d is offered %s", index+1, tool.Name)
			}
		}
	}
	dirs := self.copyDirs(t)
	if len(dirs) != len(changes) {
		t.Fatalf("%d attempts have the copies %v", len(changes), dirs)
	}
	for _, dir := range append(dirs, self.workspace) {
		if line, state := self.sum(t, dir), self.desk.build.git.run("-C", dir, "status", "--porcelain"); line != userEnc7Broken || state != "" {
			t.Errorf("%s began with %q and the changes %q", filepath.Base(dir), line, state)
		}
	}
	return race
}

// Lets the attempts make their changes, and then go on. The changes come one after the other: the enclave runs a kind of
// command it has not measured yet alone, and hands the next one back as a queued job (K-97). Once all are made, each is
// in its own copy and none in the workspace.
func (self *userEnc7Desk) release(ctx context.Context, t testing.TB, race *userEnc7Race) {
	t.Helper()
	for index, stall := range race.stalls {
		stall.Release()
		select {
		case <-race.changed[index].Reached():
		case <-ctx.Done():
			t.Fatalf("%d of %d attempts made their changes: %v\n%s", index, len(race.stalls), ctx.Err(), userParShown(self.feed.shown()[race.from:]))
		}
	}
	made, want := []string{}, []string{}
	for _, dir := range self.copyDirs(t) {
		made = append(made, self.sum(t, dir))
	}
	for _, try := range race.tries {
		want = append(want, try.line)
	}
	slices.Sort(made)
	slices.Sort(want)
	if line := self.sum(t, self.workspace); line != userEnc7Broken || !slices.Equal(made, want) {
		t.Errorf("before a check, the workspace holds %q and the copies %q, want %q", line, made, want)
	}
	for _, stall := range race.changed {
		stall.Release()
	}
}

// The attempt whose change reads line.
func (self *userEnc7Race) made(line string) *userEnc7Try {
	return self.tries[slices.IndexFunc(self.tries, func(try *userEnc7Try) bool { return try.line == line })]
}

// The sessions agentId's run started, in the order it started them, once the app shows count of them.
func (self *userEnc7Desk) spawned(t testing.TB, agentId string, from, count int) []sidecar.Id {
	t.Helper()
	runs := []sidecar.Id{}
	self.feed.await(t, fmt.Sprintf("%d attempts", count), func(events []*sidecar.HarnessEvent) bool {
		runs = userEnc7Spawned(events[from:], agentId)
		return count <= len(runs)
	})
	if len(runs) != count {
		t.Fatalf("the app shows %d attempts, want %d", len(runs), count)
	}
	return runs
}

// The sessions agentId started among events.
func userEnc7Spawned(events []*sidecar.HarnessEvent, agentId string) []sidecar.Id {
	runs := []sidecar.Id{}
	for _, event := range events {
		run := sidecar.Id{}
		if event.Type == sidecar.HarnessEventAgentSpawned && event.Agent == agentId && event.Decode("run", &run) {
			runs = append(runs, run)
		}
	}
	return runs
}

// Waits until agentId's run, begun at from, ended, and answers its own events. Nothing of it asked Sam anything.
func (self *userEnc7Desk) ended(t testing.TB, agentId string, from int) []*sidecar.HarnessEvent {
	t.Helper()
	asked := func(events []*sidecar.HarnessEvent) bool {
		return slices.ContainsFunc(events, func(event *sidecar.HarnessEvent) bool {
			return event.Type == sidecar.HarnessEventUiRequest || event.Type == sidecar.HarnessEventApprovalPending
		})
	}
	settled := func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventAgentSettled && event.Agent == agentId
	}
	events := self.feed.await(t, "the run to end", func(events []*sidecar.HarnessEvent) bool {
		return slices.ContainsFunc(events[from:], settled) || asked(events[from:])
	})[from:]
	if asked(events) {
		t.Fatalf("the run asked Sam a question\n%s", userParShown(events))
	}
	own := slices.DeleteFunc(slices.Clone(events[:slices.IndexFunc(events, settled)+1]), func(event *sidecar.HarnessEvent) bool { return event.Agent != agentId })
	var reason string
	if !own[len(own)-1].Decode("stopReason", &reason) || reason != sidecar.HarnessStopEnded {
		t.Fatalf("the run ended as %q\n%s", reason, userParShown(events))
	}
	return own
}

// The attempts a run's end and its last meter show.
func userEnc7Receipts(t testing.TB, own []*sidecar.HarnessEvent) (ended, metered []sidecar.HarnessAttempt) {
	t.Helper()
	for _, event := range slices.Backward(own) {
		var meter sidecar.HarnessTurnMeter
		switch {
		case event.Type == sidecar.HarnessEventAgentEnd:
			event.Decode("attempts", &ended)
		case event.Type == sidecar.HarnessEventUsage && event.Decode("turnMeter", &meter):
			return ended, meter.Attempts
		}
	}
	t.Fatalf("the run showed no meter\n%s", userParShown(own))
	return nil, nil
}

// The run kept winner. Its end and its meter show every attempt and what each cost, the workspace has the winner's change
// alone, the copies are gone, and the record keeps each attempt's own session.
func (self *userEnc7Desk) checkKept(ctx context.Context, t testing.TB, race *userEnc7Race, own []*sidecar.HarnessEvent, winner *userEnc7Try) {
	t.Helper()
	want := []sidecar.HarnessAttempt{}
	for _, try := range race.tries {
		status := "failed"
		switch {
		case try == winner:
			status = "selected"
		case try.pass:
			status = "passed"
		}
		want = append(want, sidecar.HarnessAttempt{Index: try.index, Run: try.run, NanoUsd: uint64(len(self.calls(try.run, userBot11Worker))) * userBot11WorkerCharge, Status: status})
	}
	if ended, metered := userEnc7Receipts(t, own); !slices.Equal(ended, want) || !slices.Equal(metered, want) {
		t.Errorf("the run's end shows the attempts %+v and its meter %+v, want %+v", ended, metered, want)
	}
	if check := userBot10End(t, own, 0); check.Result != "passed" {
		t.Errorf("the run ended with %q", check.text())
	}
	if line, state := self.sum(t, self.workspace), self.desk.build.git.run("-C", self.workspace, "status", "--porcelain"); line != winner.line || state != "M sum.go" {
		t.Errorf("the workspace holds %q with the changes %q, want %q", line, state, winner.line)
	}
	if dirs := self.copyDirs(t); len(dirs) != 0 {
		t.Errorf("the run left the copies %v", dirs)
	}

	userBot4Flush(ctx, t, self.desk.build.writer)
	for _, try := range race.tries {
		view, err := self.desk.reader.SessionReader().Open(ctx, self.desk.vaultId, try.run)
		if err != nil {
			t.Fatalf("open attempt %d's signed run: %v", try.index, err)
		}
		if asked := len(self.calls(try.run, userBot11Worker)); len(view.Calls) != asked {
			t.Errorf("attempt %d's signed run holds %d calls of its %d", try.index, len(view.Calls), asked)
		}
		self.desk.recorded(ctx, t, try.run, view).checkCalls(t, "plan-"+try.callId, try.callId)
	}
}

// Waits for a run that makes one attempt, agentId's own in the workspace itself, and answers its events.
func (self *userEnc7Desk) checkSingle(t testing.TB, agentId string, runId sidecar.Id, model string, from int, wantCalls int) []*sidecar.HarnessEvent {
	t.Helper()
	own := self.ended(t, agentId, from)
	ended, metered := userEnc7Receipts(t, own)
	if spawned := userEnc7Spawned(own, agentId); len(spawned) != 0 || len(ended) != 0 || len(metered) != 0 {
		t.Errorf("a run with one attempt started %v and shows %+v and %+v", spawned, ended, metered)
	}
	if asked := len(self.calls(runId, model)); asked != wantCalls {
		t.Errorf("the run asked its model %d times, want %d", asked, wantCalls)
	}
	if dirs := self.copyDirs(t); len(dirs) != 0 {
		t.Errorf("the run made the copies %v", dirs)
	}
	return own
}

// The three turns of model's own go at prompt: its plan, its change, and what it says of it.
func (self *userEnc7Desk) alone(t testing.TB, model, prompt, name, answer string, makes []string, change *computetest.ScriptedToolCall) []*computetest.ScriptedTurn {
	t.Helper()
	plan := userBot9Call(t, "plan-"+name, sidecar.AgentToolWorkPlan, map[string]any{
		"goal": "What Sam asked", "done": "It is in the workspace", "first_pass": []string{"work"}, "deadline": "in an hour",
		"steps": []map[string]any{{"id": "work", "title": "Do what was asked", "makes": makes, "state": string(sidecar.AgentWorkDoing)}},
	})
	return []*computetest.ScriptedTurn{
		{Match: &computetest.ScriptedMatch{Model: model, AfterUserText: prompt}, ToolCalls: []*computetest.ScriptedToolCall{plan}},
		{Match: &computetest.ScriptedMatch{Model: model, AfterToolCallId: plan.Id}, ToolCalls: []*computetest.ScriptedToolCall{change}},
		{Match: &computetest.ScriptedMatch{Model: model, AfterToolCallId: change.Id}, Text: []string{answer}},
	}
}

// The edit that mends Sum, as call id.
func userEnc7Mend(t testing.TB, id string) *computetest.ScriptedToolCall {
	t.Helper()
	return userBot9Call(t, id, "edit", map[string]any{"path": "sum.go", "edits": []map[string]string{{"oldText": userEnc7Broken, "newText": "return a + b"}}})
}

// What the agent says once the Harness told it which attempt it kept.
func userEnc7Reports() *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: userBot11Worker, AfterUserText: userEnc7Kept}, Text: []string{userEnc7Answer}}
}

// Step 1. Sam asks for the fix from her app. Three attempts go at it side by side, one passes and is kept, and she keeps
// it too. The store then has the winner's line and nothing of the others.
func (self *userEnc7Desk) testOnePasses(ctx context.Context, t testing.TB, agent *userParAgent) {
	t.Helper()
	desk := self.desk
	prompt := self.canary("Make the tests pass.")
	changes := []userEnc7Change{{line: "return a + b", pass: true}, {line: "return b - a"}, {line: "return a * b"}}
	desk.random.Shuffle(len(changes), func(i, j int) { changes[i], changes[j] = changes[j], changes[i] })
	race := self.race(ctx, t, prompt, changes, func() string {
		agent.prompt(t, prompt)
		return agent.id
	})
	self.turns(t, userEnc7Reports(), userBot11Advice(userBot11Mentor, "PASS", nil))
	self.release(ctx, t, race)
	own := self.ended(t, agent.id, race.from)
	self.checkKept(ctx, t, race, own, race.made("return a + b"))
	// with one passing, nobody is asked to choose
	if asked := self.consults(t, agent, userBot11Mentor); len(asked) != 1 || userBot9Holds(asked[0], userEnc7Judge) {
		t.Errorf("the mentor was asked %d times, want its last look alone", len(asked))
	}

	desk.build.keep(t, self.workspace, "Sam", "Sum adds")
	if kept := desk.read(ctx, t, self.repoId, "sum.go"); !strings.Contains(kept.body, "\treturn a + b\n") {
		t.Errorf("the store holds %q", kept.body)
	}
	desk.outage(ctx, t, self.repoId, "sum.go")
}

// Step 2. She asks again from her terminal. Two attempts pass, so the mentor reads both diffs and picks one, and until it
// has, nothing is in the workspace. The terminal prints each attempt with what it cost.
func (self *userEnc7Desk) testMentorPicks(ctx context.Context, t testing.TB, agent *userParAgent) {
	t.Helper()
	self.reset(t)
	prompt := self.canary("Mend Sum in the orchard.")
	changes := []userEnc7Change{{line: "return a + b // both crates", pass: true}, {line: "return a + b // the two together", pass: true}, {line: "return b - a"}}
	self.desk.random.Shuffle(len(changes), func(i, j int) { changes[i], changes[j] = changes[j], changes[i] })
	type printed struct {
		output string
		err    error
	}
	terminal := make(chan printed, 1)
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	before := len(self.consults(t, agent, userBot11Mentor))
	// what the terminal prints of this request: it first shows the run so far, then the request as Sam typed it and as
	// the run took it
	since := func(output string) string {
		if parts := strings.SplitN(output, prompt, 3); len(parts) == 3 {
			return parts[2]
		}
		return ""
	}
	race := self.race(ctx, t, prompt, changes, func() string {
		go func() {
			output, err := userBotFileTerminalUntil(ctx, self.desk.build.cli, agent.Name(), prompt, func(output string) bool {
				_, rest, found := strings.Cut(since(output), "Attempt 3 · ")
				return found && strings.Contains(rest, "Checked: ")
			})
			terminal <- printed{output: output, err: err}
		}()
		return agent.id
	})
	passing := slices.DeleteFunc(slices.Clone(race.tries), func(try *userEnc7Try) bool { return !try.pass })
	// not the first that passed, which is what the run would keep unasked
	winner := passing[1]
	judge := computetest.NewScriptedStall(0)
	// the mentor had its one last look at this agent's work in step 1
	self.turns(t, userBot11Advice(userBot11Mentor, fmt.Sprint(winner.index), judge), userEnc7Reports())
	self.release(ctx, t, race)
	agent.awaitStall(ctx, t, judge)
	asked := self.consults(t, agent, userBot11Mentor)[before:]
	if len(asked) != 1 || !userBot9Holds(asked[0], userEnc7Judge) || !userBot9Holds(asked[0], prompt) {
		t.Fatalf("the mentor was asked %d times, or not to choose for Sam's request", len(asked))
	}
	for _, try := range race.tries {
		if userBot9Holds(asked[0], "+\t"+try.line) != try.pass || userBot9Holds(asked[0], fmt.Sprintf("attempt %d", try.index)) != try.pass {
			t.Errorf("the mentor's choice shows it attempt %d, which passed: %t\n%.4000s", try.index, try.pass, par17Text(asked[0]))
		}
	}
	if line := self.sum(t, self.workspace); line != userEnc7Broken {
		t.Errorf("the workspace holds %q before the mentor chose", line)
	}
	judge.Release()
	own := self.ended(t, agent.id, race.from)
	self.checkKept(ctx, t, race, own, winner)
	if consults, charged := par17Meter(t, &parDeskEvents{seen: own}); consults != 2 || charged != 2*userBot11MentorCharge {
		t.Errorf("the meter's mentor line shows %d consults at %d nano-USD", consults, charged)
	}
	var shown printed
	select {
	case shown = <-terminal:
	case <-ctx.Done():
		t.Fatalf("wait for ur harness: %v", ctx.Err())
	}
	if shown.err != nil {
		t.Fatalf("ur harness does not show the run's end: %v", shown.err)
	}
	for _, try := range race.tries {
		status, cost := "failed", "$0.02"
		switch {
		case try == winner:
			status, cost = "selected", "$0.01"
		case try.pass:
			status, cost = "passed", "$0.01"
		}
		output := since(shown.output)
		if line := fmt.Sprintf("Attempt %d · %s · %s", try.index, status, cost); strings.Count(output, line) != 1 {
			t.Errorf("ur harness does not print %q once\n%q", line, output[max(0, len(output)-4000):])
		}
	}
}

// Step 2's other half: a run whose budget has room for one attempt and the mentor's last look makes one.
func (self *userEnc7Desk) testSmallBudget(ctx context.Context, t testing.TB) {
	t.Helper()
	self.reset(t)
	prompt := self.canary("Mend Sum for little money.")
	agent := self.desk.build.openSpec(ctx, t, &sidecar.HarnessAgentSpec{Name: "sam-thrifty", Model: userBot11Worker, Mentor: userBot11Mentor,
		Budget: &sidecar.HarnessBudget{Id: sidecar.NewId(), RunNanoUsd: userEnc7SingleBudget}})
	turns := self.alone(t, userBot11Worker, prompt, "thrifty", userEnc7Answer, []string{"sum.go"}, userEnc7Mend(t, "mend-thrifty"))
	self.turns(t, append(turns, userBot11Advice(userBot11Mentor, "PASS", nil))...)
	from := len(self.feed.shown())
	agent.prompt(t, prompt)
	self.checkMended(t, self.checkSingle(t, agent.id, agent.Run().Id(), userBot11Worker, from, len(turns)))
	agent.finish(t)
}

// The one attempt mended the workspace itself, and its test passes.
func (self *userEnc7Desk) checkMended(t testing.TB, own []*sidecar.HarnessEvent) {
	t.Helper()
	if check := userBot10End(t, own, 0); check.Result != "passed" {
		t.Errorf("the run ended with %q", check.text())
	}
	if line := self.sum(t, self.workspace); line != "return a + b" {
		t.Errorf("the workspace holds %q", line)
	}
}

// Step 3. Sam keeps the fix as a program, whose run makes three attempts. On its card on her laptop she turns them off,
// and the program's next run on her enclave makes one.
func (self *userEnc7Desk) testCard(ctx context.Context, t testing.TB) {
	t.Helper()
	const name = "tend-tests"
	desk := self.desk
	store, err := desk.laptop.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: name, Description: "Mends what the day broke", Entry: name, Trusted: true,
		Agents: []sidecar.ProgramAgent{{Role: "Mender", Spec: sidecar.HarnessAgentSpec{Name: name, Profile: sidecar.HarnessProfileEnclave, Model: userBot11Worker,
			// Sam reads what the program did, so she takes no independent reviewer for it
			Mentor: userBot11Mentor, Reviewer: &sidecar.HarnessReviewer{Model: "auto", On: false}, Instructions: "Do what Sam asks.", Tools: []string{"bash", "edit", sidecar.AgentToolWorkPlan, sidecar.HarnessToolAgentLaunch},
			Budget: &sidecar.HarnessBudget{Id: sidecar.NewId(), RunNanoUsd: userEnc7Budget}}}},
		Inputs: []sidecar.ProgramInput{{Name: "work", Kind: sidecar.ProgramInputText, Prompt: "What to mend"}},
	}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("save Sam's program: %v", err)
	}
	userBot4Flush(ctx, t, desk.laptop.writer)
	// the program's card, as each machine's app shows it once it has version
	card := func(machine *userParMachine, single bool) *sidecar.ProgramPick {
		page := &sidecar.ProgramPage{}
		awaitPassiveVaultT3(t, ctx, "the program's card", func(context.Context) (bool, error) {
			// the enclave has no such program until its log has caught up
			if _, err := machine.app.Programs().Show(program.Id.String()); err != nil {
				return false, nil
			}
			page = readUserBotAgentsJson[sidecar.ProgramPage](t, func() (string, error) { return machine.app.Programs().Show(program.Id.String()) })
			return page.Pick != nil && page.Pick.SingleAttempt != nil && *page.Pick.SingleAttempt == single, nil
		})
		return page.Pick
	}
	// runs it on build1 for work, with the app on its run
	start := func(work string) *sidecar.ProgramRunResult {
		started := userBot4Decode[sidecar.ProgramRunResult](t, func() (string, error) {
			return desk.build.app.Programs().Run(program.Id.String(), string(userProgramJson(t, map[string]string{"work": work})))
		})
		if started.Program != program.Id || started.Tainted {
			t.Fatalf("Sam's program started as %+v", started)
		}
		if opened, err := desk.build.view.NewAgent(fmt.Sprintf(`{"name":%q}`, name)); err != nil || opened != started.Agent.String() {
			t.Fatalf("the enclave's app opened %q for the program's %s: %v", opened, started.Agent, err)
		}
		return started
	}
	leave := func(started *sidecar.ProgramRunResult) {
		if err := desk.build.view.Close(started.Agent.String()); err != nil {
			t.Fatalf("close the program's agent: %v", err)
		}
	}

	self.reset(t)
	card(desk.build, false)
	prompt := self.canary("Mend Sum tonight.")
	var started *sidecar.ProgramRunResult
	race := self.race(ctx, t, prompt, []userEnc7Change{{line: "return b - a"}, {line: "return a * b"}, {line: "return a + b", pass: true}}, func() string {
		started = start(prompt)
		return started.Agent.String()
	})
	self.turns(t, userEnc7Reports(), userBot11Advice(userBot11Mentor, "PASS", nil))
	self.release(ctx, t, race)
	self.checkKept(ctx, t, race, self.ended(t, race.agentId, race.from), race.made("return a + b"))
	leave(started)

	pick := card(desk.laptop, false)
	programs := self.signedInApp(ctx, t).Programs()
	if err := programs.SetSingleAttempt(program.Id.String(), pick.Version.String(), true, false); err == nil {
		t.Error("the card changed without Sam's yes")
	}
	if err := programs.SetSingleAttempt(program.Id.String(), pick.Version.String(), true, true); err != nil {
		t.Fatalf("turn parallel attempts off on the card: %v", err)
	}
	if after := card(desk.laptop, true); after.Version == pick.Version || after.Id != pick.Id {
		t.Errorf("the switch left the card at %+v, was %+v", after, pick)
	}
	card(desk.build, true)

	self.reset(t)
	prompt = self.canary("Mend Sum the next night.")
	turns := self.alone(t, userBot11Worker, prompt, "night", userEnc7Answer, []string{"sum.go"}, userEnc7Mend(t, "mend-night"))
	self.turns(t, append(turns, userBot11Advice(userBot11Mentor, "PASS", nil))...)
	from := len(self.feed.shown())
	started = start(prompt)
	self.checkMended(t, self.checkSingle(t, started.Agent.String(), started.Run, userBot11Worker, from, len(turns)))
	leave(started)
}

// Sam's app on her laptop, signed in as she is and opened at the laptop's daemon on her network, which a change on a
// program's card needs.
func (self *userEnc7Desk) signedInApp(ctx context.Context, t testing.TB) *sdk.Sidecar {
	t.Helper()
	desk := self.desk
	// what the app asks a daemon as it opens: whose device it runs, how that device enrolled and what happens on it
	daemon := desk.laptop.git.daemon
	for _, method := range []*sidecar.DaemonMethod{safeDeskStatusMethod(desk.laptop.core), sidecar.DaemonSidecarEnrollmentMethod(), sidecar.DaemonEventsMethod(daemon.Events())} {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	// the installed app looks for the daemon of the default instance
	home := desk.laptop.cli.home
	instance := sdk.DefaultSidecarSettings().Instance
	if err := os.Symlink(desk.laptop.cli.instance+".sock", filepath.Join(home, "ur", instance+".sock")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", home)
	api := desk.space.GetApi()
	previous := api.GetByJwt()
	defer api.SetByJwt(previous)
	api.SetByJwt(session.NewByJwt(desk.network.NetworkId, desk.network.OwnerUserId, "sam", false, false).Testing_Sign())
	signedIn, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{DeviceDescription: "Sam's laptop", DeviceSpec: "synthetic laptop"})
	if err != nil || signedIn == nil || signedIn.Error != nil || signedIn.ByClientJwt == "" {
		t.Fatalf("sign the laptop's app in: %+v, %v", signedIn, err)
	}
	api.SetByJwt(signedIn.ByClientJwt)
	app := api.OpenDesktopSidecar(nil)
	if app == nil {
		t.Fatalf("the signed-in app does not open the laptop's daemon, whose device is %+v and enrolled as %+v",
			desk.laptop.core.Status(), desk.laptop.core.Enrollment())
	}
	t.Cleanup(app.Close)
	return app
}

// Sam asks for a fix in her enclave: three attempts, the passing one kept, the mentor's choice where two pass, one where
// the budget holds one, and one once she turned them off.
func TestE2eUserEnc7(t *testing.T) {
	withUserEnc7Desk(t, func(ctx context.Context, t testing.TB, sam *userEnc7Desk) {
		agent := sam.desk.build.openSpec(ctx, t, &sidecar.HarnessAgentSpec{Name: "sam-build", Model: userBot11Worker, Mentor: userBot11Mentor,
			Budget: &sidecar.HarnessBudget{Id: sidecar.NewId(), RunNanoUsd: userEnc7Budget}})
		sam.testOnePasses(ctx, t, agent)
		sam.testMentorPicks(ctx, t, agent)
		agent.finish(t)
		sam.testSmallBudget(ctx, t)
		sam.testCard(ctx, t)
	})
}

// Also: with no mentor the model itself chooses between the diffs that pass, a model the bench showed no gain for makes
// one attempt, and so does work with no test to pick a winner, such as a letter.
func TestE2eUserEnc7Alone(t *testing.T) {
	withUserEnc7Desk(t, func(ctx context.Context, t testing.TB, sam *userEnc7Desk) {
		build := sam.desk.build
		budget := func() *sidecar.HarnessBudget {
			return &sidecar.HarnessBudget{Id: sidecar.NewId(), RunNanoUsd: 4 * userEnc7Budget}
		}

		agent := build.openSpec(ctx, t, &sidecar.HarnessAgentSpec{Name: "sam-alone", Model: userBot11Worker, Budget: budget()})
		prompt := sam.canary("Make the tests pass.")
		race := sam.race(ctx, t, prompt, []userEnc7Change{{line: "return a + b // both crates", pass: true}, {line: "return b - a"}, {line: "return a + b // the two together", pass: true}}, func() string {
			agent.prompt(t, prompt)
			return agent.id
		})
		passing := slices.DeleteFunc(slices.Clone(race.tries), func(try *userEnc7Try) bool { return !try.pass })
		first := sam.turns(t, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: userBot11Worker, UserText: userEnc7Judge}, Text: []string{fmt.Sprint(passing[1].index)}}, userEnc7Reports())
		sam.release(ctx, t, race)
		sam.checkKept(ctx, t, race, sam.ended(t, agent.id, race.from), passing[1])
		judged := slices.DeleteFunc(sam.model.Calls(), func(call *computetest.ScriptedCall) bool { return call.Turn != first })
		if len(judged) != 1 || len(judged[0].Request.Tools) != 0 || *judged[0].Request.RunId != agent.Run().Id() {
			t.Fatalf("%d calls judged the diffs, or one that could act", len(judged))
		}
		for _, try := range race.tries {
			if userBot9Holds(judged[0], "+\t"+try.line) != try.pass {
				t.Errorf("the judge is shown attempt %d, which passed: %t", try.index, try.pass)
			}
		}
		agent.finish(t)
		sam.desk.outage(ctx, t, sam.repoId, "sum.go")

		sam.reset(t)
		strong := build.openSpec(ctx, t, &sidecar.HarnessAgentSpec{Name: "sam-strong", Model: userBot11Strong, Budget: budget()})
		prompt = sam.canary("Mend Sum with the strong model.")
		turns := sam.alone(t, userBot11Strong, prompt, "strong", userEnc7Answer, []string{"sum.go"}, userEnc7Mend(t, "mend-strong"))
		sam.turns(t, turns...)
		from := len(sam.feed.shown())
		strong.prompt(t, prompt)
		sam.checkMended(t, sam.checkSingle(t, strong.id, strong.Run().Id(), userBot11Strong, from, len(turns)))
		strong.finish(t)

		sam.reset(t)
		build.git.run("-C", sam.workspace, "rm", "--quiet", "-r", ".")
		letters := filepath.Join(sam.workspace, "letters")
		if err := os.MkdirAll(letters, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(letters, "ada.md"), []byte("Ada, the crates are here.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		build.git.run("-C", sam.workspace, "add", "--all")
		build.git.run("-C", sam.workspace, "-c", "user.name=Sam", "-c", "user.email=sam@people.example", "commit", "--quiet", "--message", "Keep the letters here")
		writer := build.openSpec(ctx, t, &sidecar.HarnessAgentSpec{Name: "sam-letters", Model: userBot11Worker, Budget: budget()})
		prompt = sam.canary("Tell Bo that the crates come on Friday.")
		turns = sam.alone(t, userBot11Worker, prompt, "letter", "The letter to Bo is ready.", []string{"letters/bo.md"},
			userBot9Call(t, "letter", "write", map[string]any{"path": "letters/bo.md", "content": "Bo, the crates come on Friday.\n"}))
		sam.turns(t, turns...)
		from = len(sam.feed.shown())
		writer.prompt(t, prompt)
		own := sam.checkSingle(t, writer.id, writer.Run().Id(), userBot11Worker, from, len(turns))
		if check := userBot10End(t, own, 0); strings.Contains(check.Detail, "tests pass") {
			t.Errorf("a letter was checked by %q", check.text())
		}
		if data, err := os.ReadFile(filepath.Join(letters, "bo.md")); err != nil || string(data) != "Bo, the crates come on Friday.\n" {
			t.Errorf("the letter reads %q, %v", data, err)
		}
		writer.finish(t)
	})
}
