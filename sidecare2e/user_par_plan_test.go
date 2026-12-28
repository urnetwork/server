//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-8: a plan runs as a graph. Dana's Go starts the steps that need nothing, each later step starts as its last need
// ends, a step whose check fails stops only what needs it, and the program keeps the graph for its next run.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// One ur command in a terminal of its own, which Dana reads and answers as it goes.
type parTerminal struct {
	args     []string
	cmd      *exec.Cmd
	terminal *os.File
	ended    chan struct{}

	stateLock sync.Mutex
	output    bytes.Buffer
	readErr   error
	changed   chan struct{}
	// where the next await starts reading
	read int
}

// Runs ur at the laptop's terminal, and follows what it shows.
func (self *parStack) openTerminal(ctx context.Context, t testing.TB, args ...string) *parTerminal {
	t.Helper()
	return self.followTerminal(t, self.terminal.command(ctx, self.terminal.executable, args...))
}

// Starts a command in a terminal of its own.
func (self *parStack) followTerminal(t testing.TB, cmd *exec.Cmd) *parTerminal {
	t.Helper()
	args := cmd.Args[1:]
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 50, Cols: 200})
	if err != nil {
		t.Fatalf("open a terminal for ur %v: %v", args, err)
	}
	opened := &parTerminal{args: args, cmd: cmd, terminal: terminal, ended: make(chan struct{}), changed: make(chan struct{})}
	go opened.follow()
	t.Cleanup(func() {
		if t.Failed() {
			opened.stateLock.Lock()
			t.Logf("ur %v showed:\n%.6000s", args, opened.output.String())
			opened.stateLock.Unlock()
		}
		select {
		case <-opened.ended:
		default:
			cmd.Process.Kill()
			<-opened.ended
		}
		terminal.Close()
		cmd.Wait()
	})
	return opened
}

// Keeps what the terminal shows until the command ends.
func (self *parTerminal) follow() {
	defer close(self.ended)
	buffer := make([]byte, 4096)
	for {
		n, err := self.terminal.Read(buffer)
		self.stateLock.Lock()
		self.output.Write(buffer[:n])
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, syscall.EIO) {
			self.readErr = err
		}
		close(self.changed)
		self.changed = make(chan struct{})
		self.stateLock.Unlock()
		if err != nil {
			// nothing writes to it any more
			casePrinted(self.cmd, self.output.String())
			return
		}
	}
}

// Waits for text past what was read before, and answers what was shown up to its end.
func (self *parTerminal) await(ctx context.Context, t testing.TB, text string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		self.stateLock.Lock()
		shown, changed := self.output.String()[self.read:], self.changed
		if index := strings.Index(shown, text); 0 <= index {
			self.read += index + len(text)
			self.stateLock.Unlock()
			return shown[:index+len(text)]
		}
		self.stateLock.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("ur %v never showed %q", self.args, text)
		}
	}
}

// Types one line.
func (self *parTerminal) send(t testing.TB, line string) {
	t.Helper()
	if _, err := self.terminal.WriteString(line + "\n"); err != nil {
		t.Fatalf("type to ur %v: %v", self.args, err)
	}
}

// Waits for the command to end well, and answers all it showed.
func (self *parTerminal) finish(ctx context.Context, t testing.TB) string {
	t.Helper()
	select {
	case <-self.ended:
	case <-ctx.Done():
		t.Fatalf("ur %v did not end: %v", self.args, ctx.Err())
	}
	if err := self.cmd.Wait(); err != nil || self.readErr != nil {
		t.Fatalf("ur %v: %v, %v", self.args, err, self.readErr)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.output.String()
}

// Waits for the command to end with a failure of its own.
func (self *parTerminal) fails(ctx context.Context, t testing.TB) {
	t.Helper()
	select {
	case <-self.ended:
	case <-ctx.Done():
		t.Fatalf("ur %v did not end: %v", self.args, ctx.Err())
	}
	var exit *exec.ExitError
	if err := self.cmd.Wait(); !errors.As(err, &exit) || !exit.Exited() {
		t.Fatalf("ur %v was to be refused: %v", self.args, err)
	}
}

// One step of a scripted plan, and the script of the child that does it.
type parStep struct {
	id       string
	title    string
	estimate int
	after    []string
	makes    []string

	task  string
	model *computetest.ScriptedModel
}

// Names each step's child for the engine by a task of its own.
func (self *parStack) steps(steps ...*parStep) []*parStep {
	for _, step := range steps {
		step.task = self.canary("PAR-8 " + step.id + " task")
	}
	return steps
}

// The step's child answers once released.
func (self *parStep) answers(t testing.TB, stack *parStack, text string) *computetest.ScriptedStall {
	t.Helper()
	turn, hold := parHeld(parSays(text))
	self.model = stack.engine.script(t, self.task, turn)
	return hold
}

// The step's child has made no request beyond count.
func (self *parStep) checkCalls(t testing.TB, count int, label string) {
	t.Helper()
	made := 0
	if self.model != nil {
		made = len(self.model.Calls())
	}
	if made != count {
		t.Fatalf("%s: step %s's child made %d requests, want %d", label, self.id, made, count)
	}
}

// The call that reports steps as the agent's plan, each a child's launch.
func parPlanCall(t testing.TB, id, goal string, steps []*parStep) *computetest.ScriptedToolCall {
	t.Helper()
	listed := []any{}
	for _, step := range steps {
		listed = append(listed, map[string]any{"id": step.id, "title": step.title, "state": "todo", "estimate": step.estimate,
			"after": append([]string{}, step.after...), "makes": append([]string{}, step.makes...),
			"agent": map[string]any{"instructions": step.task, "model": parModelName, "tools": []string{"read"}}})
	}
	return parCall(t, id, sidecar.AgentToolWorkPlan, map[string]any{"goal": goal, "done": "Every step's work is in", "steps": listed})
}

// The release's program as Dana's phone lists it, once the laptop's signed record reached the phone.
func (self *parStack) phoneProgram(ctx context.Context, t testing.TB, prompt string) string {
	t.Helper()
	programId, seen := "", ""
	defer func() {
		if programId == "" {
			t.Logf("the phone last listed: %.1500s", seen)
		}
	}()
	userBot4Flush(ctx, t, self.laptopRecord)
	awaitPassiveVaultT3(t, ctx, "the release's program on Dana's phone", func(ctx context.Context) (bool, error) {
		if err := self.phoneRecord.Reader().Sync(ctx, self.vaultId); err != nil {
			return false, err
		}
		listed, err := self.phone.app.Programs().List(`{}`)
		if err != nil {
			seen = err.Error()
			return false, nil
		}
		seen = listed
		list := &sidecar.ProgramListView{}
		if err := json.Unmarshal([]byte(listed), list); err != nil {
			return false, err
		}
		for _, program := range append(list.Running, list.All...) {
			if strings.Contains(program.Name, prompt) {
				programId = program.Id.String()
			}
		}
		return programId != "", nil
	})
	return programId
}

// Waits until ur program show prints every line wanted.
func (self *parStack) awaitProgramShows(ctx context.Context, t testing.TB, programId string, want ...string) string {
	t.Helper()
	shown, missing, reads := "", "a page", 0
	defer func() {
		if missing != "" {
			t.Logf("ur program show printed %d pages, none with %q, the last:\n%s", reads, missing, shown)
		}
	}()
	awaitPassiveVaultT3(t, ctx, "the program's page in the terminal", func(ctx context.Context) (bool, error) {
		data, err := self.terminal.command(ctx, self.terminal.executable, "program", "show", programId).CombinedOutput()
		if err != nil {
			// one cut at the wait's end keeps what the page before it showed
			if ctx.Err() == nil {
				shown, missing = string(data), "a page"
			}
			return false, nil
		}
		shown, reads = string(data), reads+1
		for _, line := range want {
			if missing = line; !strings.Contains(shown, line+"\n") {
				return false, nil
			}
		}
		missing = ""
		return true, nil
	})
	return shown
}

var parStartedAgent = regexp.MustCompile(`Started program \S+: agent (\S+) on `)

// Steps 1 to 3: the approved graph runs, and the program's next run fans out by it with the docs' check failing.
func parPlanRuns(ctx context.Context, t testing.TB, stack *parStack, run *parStockRun) {
	t.Helper()
	ask := stack.canary("PAR-8 release prompt")
	steps := stack.steps(
		&parStep{id: "changelog", title: "Write the changelog", estimate: 2, makes: []string{"CHANGELOG.md"}},
		&parStep{id: "docs-version", title: "Set the docs' version", estimate: 4, makes: []string{"docs/version.md"}},
		&parStep{id: "tag", title: "Tag the release", estimate: 3, after: []string{"changelog", "docs-version"}},
		&parStep{id: "announcement", title: "Draft the announcement", estimate: 2, after: []string{"changelog"}, makes: []string{"announcement.md"}})
	changelog, docs, tag, announcement := steps[0], steps[1], steps[2], steps[3]
	lead := stack.engine.script(t, ask, parCalls(parPlanCall(t, "plan-release", "Cut release 2.4", steps)),
		parSays("The release is under way."), parSays("The changelog is in."), parSays("The announcement is drafted."),
		parSays("The docs name 2.4."), parSays("Release 2.4 is cut."))
	holds := map[*parStep]*computetest.ScriptedStall{}
	for _, step := range steps {
		hold := step.answers(t, stack, step.title+": done")
		defer hold.Release()
		holds[step] = hold
	}

	prompt := "Cut release 2.4. " + ask
	terminal := stack.openTerminal(ctx, t, "harness", "--agent=release", "--model="+parModelName, "--plan")
	terminal.await(ctx, t, "Type to prompt")
	terminal.send(t, prompt)
	card := terminal.await(ctx, t, "3. Stop")
	for _, want := range []string{"Lane 1 · changelog · docs-version\r\n", "Lane 2 · tag · announcement\r\n",
		"Critical path · docs-version → tag · 7 min\r\n", "1. Go\r\n", "2. Steer\r\n"} {
		if !strings.Contains(card, want) {
			t.Fatalf("the plan's card lacks %q:\n%s", want, card)
		}
	}
	agent := stack.child(t, "release")
	programId := stack.phoneProgram(ctx, t, ask)
	graph := []string{"Lane 1 · changelog · docs-version", "Lane 2 · tag · announcement", "  tag needs changelog, docs-version",
		"  announcement needs changelog", "Critical path · docs-version → tag · 7 min"}
	stack.awaitProgramShows(ctx, t, programId, graph...)
	for _, step := range steps {
		step.checkCalls(t, 0, "before Go")
	}

	terminal.send(t, "1")
	awaitParStall(ctx, t, holds[changelog], "the changelog's child")
	awaitParStall(ctx, t, holds[docs], "the docs' child")
	terminal.await(ctx, t, "The release is under way.")
	tag.checkCalls(t, 0, "with both its needs at work")
	announcement.checkCalls(t, 0, "with its need at work")
	holds[changelog].Release()
	awaitParStall(ctx, t, holds[announcement], "the announcement's child")
	terminal.await(ctx, t, "The changelog is in.")
	tag.checkCalls(t, 0, "with one need at work")
	run.checkpoint(ctx, t, stack, func() {
		holds[announcement].Release()
		terminal.await(ctx, t, "The announcement is drafted.")
	})
	tag.checkCalls(t, 0, "with one need at work")
	holds[docs].Release()
	awaitParStall(ctx, t, holds[tag], "the tag's child")
	holds[tag].Release()
	terminal.await(ctx, t, "Release 2.4 is cut.")
	terminal.await(ctx, t, "$0.00 this run")
	terminal.send(t, "/quit")
	terminal.finish(ctx, t)
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	final := parLastRequest(t, lead)
	for _, step := range steps {
		step.checkCalls(t, 1, "at the release's end")
		if count := parCountIn(final, step.title+": done"); count != 1 {
			t.Fatalf("the lead read step %s's answer %d times", step.id, count)
		}
	}
	stack.closeAgent(t, "release")
	stack.closeSteps(t)

	// run again: the graph comes from the program, so both ready steps start before the agent's first request
	for _, step := range []*parStep{changelog, announcement} {
		holds[step] = step.answers(t, stack, step.title+": done again")
		defer holds[step].Release()
	}
	// the docs' child claims a file it never wrote, which its own check finds each time it tries
	claims := []*computetest.ScriptedTurn{}
	for range 6 {
		claims = append(claims, parSays("I wrote docs/version.md"))
	}
	first, docsHold := parHeld(claims[0])
	defer docsHold.Release()
	stack.engine.script(t, docs.task, append([]*computetest.ScriptedTurn{first}, claims[1:]...)...)
	summary := "Done: the changelog and the announcement. Blocked: the tag, since docs-version failed its check."
	stack.engine.script(t, ask, parSays("Cutting 2.4 again."), parSays("The new changelog is in."), parSays("The new announcement is drafted."), parSays(summary))
	stack.turnProgramReviewOff(ctx, t, programId)
	// her own shell is the yes: ur asks again only where an agent runs it
	started := parStartedAgent.FindStringSubmatch(stack.openTerminal(ctx, t, "program", "run", programId).finish(ctx, t))
	if started == nil {
		t.Fatal("ur program run named no agent")
	}
	awaitParStall(ctx, t, holds[changelog], "the second changelog's child")
	awaitParStall(ctx, t, docsHold, "the second docs' child")
	again := stack.child(t, started[1])
	following := stack.openTerminal(ctx, t, "harness", "--agent="+started[1])
	following.await(ctx, t, "Cutting 2.4 again.")
	if text := parPersonText(lead.Calls()[len(lead.Calls())-1].Request); !strings.Contains(text, "This program keeps the plan below") {
		t.Fatal("the second run's agent was not told of the graph it started from")
	}
	announcement.checkCalls(t, 1, "the second run with its need at work")
	holds[changelog].Release()
	awaitParStall(ctx, t, holds[announcement], "the second announcement's child")
	following.await(ctx, t, "The new changelog is in.")
	holds[announcement].Release()
	following.await(ctx, t, "The new announcement is drafted.")
	run.checkpoint(ctx, t, stack, func() {
		docsHold.Release()
		following.await(ctx, t, summary)
	})
	following.await(ctx, t, "$0.00 this run")
	following.send(t, "/quit")
	following.finish(ctx, t)
	if err := again.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	final = parLastRequest(t, lead)
	if parCountIn(final, `Step "docs-version" stopped: its check failed. The steps that need it cannot start.`) != 1 ||
		parCountIn(final, `"blocked_by":{"tag":"docs-version"}`) == 0 {
		t.Fatal("the lead was not told which step stopped, why, and what it blocks")
	}
	for step, count := range map[*parStep]int{changelog: 2, announcement: 2, docs: 7, tag: 1} {
		step.checkCalls(t, count, "at the second run's end")
	}
	stack.awaitProgramShows(ctx, t, programId, append(graph, "  tag is blocked by docs-version")...)
	stack.closeAgent(t, started[1])
	stack.closeSteps(t)
}

// Closes every child a plan started.
func (self *parStack) closeSteps(t testing.TB) {
	t.Helper()
	for _, agent := range self.harness(t).Agents() {
		if strings.HasPrefix(agent.Name(), "step-") {
			agent.Close()
		}
	}
}

// Also: a plan whose steps need nothing runs them all at once.
func parPlanWide(ctx context.Context, t testing.TB, stack *parStack) {
	t.Helper()
	ask := stack.canary("PAR-8 wide prompt")
	steps := stack.steps(&parStep{id: "one", title: "Read page one"}, &parStep{id: "two", title: "Read page two"},
		&parStep{id: "three", title: "Read page three"})
	lead := stack.engine.script(t, ask, parCalls(parPlanCall(t, "plan-wide", "Read three pages", steps)), parSays("Three pages are out."))
	stack.engine.spare(t, ask, len(steps))
	holds := []*computetest.ScriptedStall{}
	for _, step := range steps {
		hold := step.answers(t, stack, step.title+": read")
		defer hold.Release()
		holds = append(holds, hold)
	}
	agent := stack.newAgent(t, "wide")
	if err := stack.view.Prompt(agent.Id().String(), "Read the pages. "+ask); err != nil {
		t.Fatal(err)
	}
	for i, hold := range holds {
		awaitParStall(ctx, t, hold, steps[i].title)
	}
	for _, hold := range holds {
		hold.Release()
	}
	awaitPassiveVaultT3(t, ctx, "three pages in the lead's context", func(context.Context) (bool, error) {
		return !agent.Running() && len(parAnswersIn(t, parLastRequest(t, lead))) == len(steps), nil
	})
	stack.closeAgent(t, "wide")
	stack.closeSteps(t)
}

// Also: a plan whose steps each need the one before runs them one at a time, in order.
func parPlanChain(ctx context.Context, t testing.TB, stack *parStack) {
	t.Helper()
	ask := stack.canary("PAR-8 chain prompt")
	steps := stack.steps(&parStep{id: "first", title: "Pack"}, &parStep{id: "second", title: "Sign", after: []string{"first"}},
		&parStep{id: "third", title: "Ship", after: []string{"second"}})
	lead := stack.engine.script(t, ask, parCalls(parPlanCall(t, "plan-chain", "Ship the box", steps)), parSays("The first step is out."))
	holds := []*computetest.ScriptedStall{}
	for _, step := range steps {
		hold := step.answers(t, stack, step.title+": done")
		defer hold.Release()
		holds = append(holds, hold)
		stack.engine.script(t, ask, parSays("Heard: "+step.title))
	}
	agent := stack.newAgent(t, "chain")
	if err := stack.view.Prompt(agent.Id().String(), "Ship the box. "+ask); err != nil {
		t.Fatal(err)
	}
	stack.events.await(ctx, t, "the chain's launch", agent.Id(), 1, parSaid("The first step is out."))
	for i, step := range steps {
		awaitParStall(ctx, t, holds[i], step.title)
		for _, later := range steps[i+1:] {
			later.checkCalls(t, 0, "with "+step.id+" at work")
		}
		holds[i].Release()
		stack.events.await(ctx, t, step.id+"'s answer", agent.Id(), 1, parSaid("Heard: "+step.title))
	}
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	answers := parAnswersIn(t, parLastRequest(t, lead))
	if len(answers) != len(steps) {
		t.Fatalf("the lead read %d answers of %d", len(answers), len(steps))
	}
	for i, step := range steps {
		if answers[i].Message != step.title+": done" {
			t.Fatalf("answer %d is %q, want step %s's", i+1, answers[i].Message, step.id)
		}
	}
	stack.closeAgent(t, "chain")
	stack.closeSteps(t)
}
