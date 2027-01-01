//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// PROG-3's journey: three programs of Dana's at work at once, one with a plan, one open-ended and one with no goal, and
// what her phone, her terminal and her desktop menu show of each. The test plays only what the models answer.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	prog3MigrationName = "migration"
	prog3CheckerName   = "checker"
	prog3SupportName   = "support"
	prog3LettersName   = "letters"
	prog3SorterName    = "sorter"
	prog3ReaderName    = "reader"

	prog3CheckerTask = "Check the moved repos on build1."
	prog3SorterTask  = "Sort the letters that came in."

	// The step whose items are the repos, and how many a call reports.
	prog3RepoStep   = "step-03"
	prog3RepoCount  = 500
	prog3ItemsCount = 100
	// What the finished steps so far cost, and what the app then says of the ten left: 150 s a step is 25 minutes, which
	// lies between two of the times it names, 15 and 30 minutes, and nearer the second.
	prog3StepTime     = 150 * time.Second
	prog3TimeLeft     = 30 * time.Minute
	prog3TimeLeftWord = "about 30 min left"
	// The characters that a plan keeps of a step's title.
	prog3TitleMax = 120
)

// The migration's steps as its agent first plans them. The third holds the repos.
var prog3Titles = []string{"List the repos", "Choose the new tool", "", "Fix the builds", "Update the docs", "Move the secrets",
	"Close the old jobs", "Tell the owners", "Check the links", "Archive the old tool", "Count what is left", "Write the summary"}

// See the file's comment.
func runUserProg3(t *testing.T, run *userVariantRun) {
	t.Helper()
	withProg3World(t, run, func(t testing.TB, ctx context.Context, world *prog3World) {
		support, letters := world.openSupport(ctx, t), world.openLetters(ctx, t)
		migration := world.openMigration(ctx, t)
		migration.fills(ctx, t)
		support.shows(ctx, t)
		letters.shows(ctx, t)
		support.staysAStub(ctx, t)
		migration.refusesLimits(ctx, t)
		migration.grows(ctx, t)
		migration.waits(ctx, t)
		migration.losesBuild(ctx, t)
		support.shows(ctx, t)
		letters.shows(ctx, t)
		migration.stops(ctx, t)
	})
}

// A program one of whose agents works on until the case ends, and how it reads meanwhile.
type prog3Standing struct {
	world   *prog3World
	program sidecar.Id
	agent   string
	// The words `ur` shows, and the menu's row.
	words []string
	row   func(*sdk.NetworkMenuProgram) bool
	// What the program wrote of its own that no other agent's model may read.
	private []string
}

// The program that answers whoever calls. It came from outside, so its run is tainted from its start.
func (self *prog3World) openSupport(ctx context.Context, t testing.TB) *prog3Standing {
	t.Helper()
	const open, answered = 5, 31
	goal := "Answer whoever calls " + self.privacy.Canary("the support goal")
	caller := "Answer " + self.privacy.Canary("the support step")
	// figures no other value holds, so a server that has one of them was sent the count
	total := int64(70_000_000_000) + self.random.Int64N(9_000_000_000)
	done := total/2 + self.random.Int64N(9_000_000_000)
	for name, figure := range map[string]int64{"the letters read": done, "all the letters": total} {
		self.privacy.Capture.Forbid(name, []byte(strconv.FormatInt(figure, 10)))
		self.closing.currentCapture().Forbid(name, []byte(strconv.FormatInt(figure, 10)))
	}
	steps := []map[string]any{}
	for i := range open + answered {
		steps = append(steps, map[string]any{"id": fmt.Sprintf("call-%02d", i+1), "title": fmt.Sprintf("Answer caller %d", i+1), "state": "todo", "estimate": 5})
	}
	steps[answered]["title"] = caller
	steps[answered+1]["count"] = map[string]any{"done": done, "total": total, "unit": "letters"}
	plan := func() string {
		return string(userProgramJson(t, map[string]any{"goal": goal, "open_ended": true, "done": "Every caller has an answer.",
			"first_pass": []string{"call-01"}, "deadline": "in 8 hours", "steps": steps}))
	}
	turns := []*dueCapacityTurn{{name: sidecar.AgentToolWorkPlan, args: plan()}}
	for _, step := range steps[:answered] {
		step["state"] = "done"
	}
	steps[answered]["state"] = "doing"
	turns = append(turns, &dueCapacityTurn{name: sidecar.AgentToolWorkPlan, args: plan()})
	scriptDueCapacityTurns(t, self.model, prog3SupportName, prog1Start, turns)
	// a program's run goes on in a fresh session once steps finish, and is told its plan there
	next := []*dueCapacityTurn{{text: "Next caller."}}
	scriptDueCapacityTurns(t, self.model, prog3SupportName+"-next", goal, next)
	turns = append(turns, next...)
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: "Caller support", Description: "Answers whoever calls.",
		Entry: prog3SupportName, Agents: []sidecar.ProgramAgent{prog3Agent(prog3SupportName, "Support", "Answer every caller.", sidecar.AgentToolWorkPlan, "read")}}
	self.save(ctx, t, program)
	if started := self.start(t, program); !started.Tainted {
		t.Error("the program from outside runs as one of Dana's own")
	}
	self.play(ctx, t, "the support program's", turns)
	return &prog3Standing{world: self, program: program.Id, agent: prog3SupportName, private: []string{goal, caller},
		words: []string{"● Working", fmt.Sprintf("[//////////] %d open · %d done in 24 h", open, answered)},
		row: func(row *sdk.NetworkMenuProgram) bool {
			return row.Group == sdk.NetworkMenuProgramGroupWorking && row.ProgressKind == string(sidecar.AgentWorkProgressOpenEnded) &&
				row.ProgressOpen == open && row.HasProgressDone24h && row.ProgressDone24h == answered && !row.HasTimeLeft
		}}
}

// The program with no goal: its agents have no tool to report one with.
func (self *prog3World) openLetters(ctx context.Context, t testing.TB) *prog3Standing {
	t.Helper()
	turns := []*dueCapacityTurn{
		{name: sidecar.HarnessToolAgentLaunch, args: string(userProgramJson(t, map[string]any{"name": prog3SorterName,
			"model": computetest.ScriptedModelDefaultName, "instructions": prog3SorterTask, "tools": []string{"read"}}))},
		{text: "The letters are being sorted."},
	}
	sorter := []*dueCapacityTurn{{text: "The letters are sorted."}}
	scriptDueCapacityTurns(t, self.model, prog3LettersName, prog1Start, turns)
	scriptDueCapacityTurns(t, self.model, prog3SorterName, prog3SorterTask, sorter)
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: "Morning letters", Description: "Sorts the letters.",
		Entry: prog3LettersName, Trusted: true,
		Agents: []sidecar.ProgramAgent{
			prog3Agent(prog3LettersName, "Clerk", "Have the letters sorted.", sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait),
			prog3Agent(prog3SorterName, "Sorter", prog3SorterTask, "read"),
		},
		Edges: []sidecar.ProgramEdge{{From: prog3LettersName, To: prog3SorterName, Kind: sidecar.ProgramEdgeLaunches}}}
	self.save(ctx, t, program)
	self.start(t, program)
	self.play(ctx, t, "the letters program's", turns)
	sorter[0].await(ctx, t, "the letters program's second agent")
	return &prog3Standing{world: self, program: program.Id, agent: prog3LettersName,
		words: []string{"● Working", "[//////////] No goal · 2 agents running"},
		row: func(row *sdk.NetworkMenuProgram) bool {
			return row.Group == sdk.NetworkMenuProgramGroupWorking && row.ProgressKind == string(sidecar.AgentWorkProgressNone) &&
				row.ProgressOpen == 2 && !row.HasTimeLeft && !row.HasProgressDone24h
		}}
}

// Lets an agent have each of its answers in order, and holds it at the last, where it works on.
func (self *prog3World) play(ctx context.Context, t testing.TB, whose string, turns []*dueCapacityTurn) {
	t.Helper()
	for i, turn := range turns {
		turn.await(ctx, t, fmt.Sprintf("%s turn %d", whose, i))
		if i < len(turns)-1 {
			turn.release()
		}
	}
}

// The program reads the same in Dana's terminal, her desktop menu and on her phone, which shows no share of a whole.
func (self *prog3Standing) shows(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	world.terminalShows(ctx, t, self.program, self.words...)
	world.menuShows(ctx, t, self.program, self.agent+" as its agents left it", self.row)
	desk := world.await(ctx, t, world.desk.app, self.program, world.settings.LiveTravel, self.agent+" at work", func(status *sidecar.ProgramStatus) bool {
		return status.Busy == sidecar.AgentStateWorking && status.Progress.Fraction == nil && status.Progress.TimeLeftS == nil
	})
	world.await(ctx, t, world.Phone.app, self.program, world.settings.statusLimit(), self.agent+" on the phone as on the laptop", func(status *sidecar.ProgramStatus) bool {
		return status.Busy == desk.Busy && status.Progress.Kind == desk.Progress.Kind && status.Progress.Fraction == nil && status.Progress.Open == desk.Progress.Open
	})
}

// Another agent of Dana's lists her agents, and its model is shown that this one runs and nothing it wrote.
func (self *prog3Standing) staysAStub(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	const prompt = "Which of my agents are at work?"
	turns := []*dueCapacityTurn{{name: sidecar.AgentToolList, args: "{}"}, {text: "Three of them are."}}
	scriptDueCapacityTurns(t, world.model, prog3ReaderName, prompt, turns)
	reader := world.prompt(t, prog3ReaderName, prompt)
	for i, turn := range turns {
		turn.await(ctx, t, fmt.Sprintf("the reader's turn %d", i))
		turn.release()
	}
	if err := reader.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	listed := prog3Answer(t, world.model, turns[0].calls[0].Id)
	if !strings.Contains(listed, "\nname: "+self.agent+"\n") || !strings.Contains(listed, prog3MigrationName+" (") || !strings.Contains(listed, "1 agents' text is withheld as stubs") {
		t.Errorf("the reader's list names no agent of the program as a stub:\n%s", listed)
	}
	for _, call := range world.model.Calls() {
		text := dueText(call.Request)
		if !strings.Contains(text, prompt) {
			continue
		}
		for _, private := range self.private {
			if strings.Contains(text, private) {
				t.Errorf("another agent's model read %q of a tainted run", private)
			}
		}
	}
}

// Dana's migration, prompted in her desktop app and followed from her phone.
type prog3Migration struct {
	world   *prog3World
	agent   sidecar.HarnessAgent
	program sidecar.Id
	prompt  string
	plan    *dueCapacityPlan
	// The repos as they move: which of them fail, and the one whose name no server may read.
	failed   []int
	repoName string
	turns    []*dueCapacityTurn
	statuses *prog3Statuses
	approval sidecar.Id
}

// The calls the migration's agent makes, in its turns' order.
const (
	prog3TurnPlan   = 0
	prog3TurnRepos  = 1 // the first of five calls, a hundred repos in each
	prog3TurnFirst  = 6
	prog3TurnSecond = 7
	prog3TurnHalf   = 8
	prog3TurnLimits = 9
	prog3TurnRest   = 10
	prog3TurnGrown  = 11
	prog3TurnWrite  = 12
	prog3TurnEnd    = 13
	prog3TurnCount  = 14
)

// The program's move from the laptop to the enclave, with a goal and steps that hold the case's words.
func (self *prog3World) openMigration(ctx context.Context, t testing.TB) *prog3Migration {
	t.Helper()
	// what a program writes is shown as it stands, and names nothing but itself
	repos := "**Move** <b>the repos</b> " + self.privacy.Canary("the migration's step")
	migration := &prog3Migration{world: self, repoName: "tools/" + self.privacy.Canary("the migration's repo"), statuses: &prog3Statuses{},
		failed: self.random.Perm(prog3RepoCount)[:3], prompt: "Move my 500 repos to the new tool in 8 hours.",
		plan: &dueCapacityPlan{Goal: "Move every repo " + self.privacy.Canary("the migration's goal"), Done: "Every repo builds with the new tool.",
			FirstPass: []string{"The repos are moved"}, Deadline: "8 hours"}}
	for i, title := range prog3Titles {
		if title == "" {
			title = repos
		}
		migration.add(title, i)
	}
	migration.script(t)
	migration.agent = self.prompt(t, prog3MigrationName, migration.prompt)
	migration.turns[prog3TurnPlan].await(ctx, t, "the migration's plan")
	migration.program = self.programOf(ctx, t, migration.agent)
	self.follow(t, migration.agent)
	return migration
}

// Adds step i to the plan.
func (self *prog3Migration) add(title string, i int) {
	id := fmt.Sprintf("step-%02d", i+1)
	self.plan.Steps = append(self.plan.Steps, dueCapacityStep{Id: id, Title: title, State: "todo", Estimate: 10, Makes: []string{}})
}

// The repos from one to another as work_items takes them, each in the state finished gives it.
func (self *prog3Migration) items(t testing.TB, from, to int, finished bool) string {
	t.Helper()
	items := []map[string]string{}
	for i := from; i < to; i++ {
		state := "todo"
		if finished {
			state = "done"
			if slices.Contains(self.failed, i) {
				state = "failed"
			}
		}
		items = append(items, map[string]string{"id": fmt.Sprintf("repo-%03d", i), "name": self.name(i), "state": state})
	}
	return string(userProgramJson(t, map[string]any{"step": prog3RepoStep, "total": prog3RepoCount, "items": items}))
}

// A repo's name. The first that fails carries a word no server may read.
func (self *prog3Migration) name(i int) string {
	if i == self.failed[0] {
		return self.repoName
	}
	return fmt.Sprintf("tools/repo-%03d", i)
}

// Everything the agent does until it waits for Dana. The plan it repeats changes from call to call.
func (self *prog3Migration) script(t testing.TB) {
	t.Helper()
	planned := func() *dueCapacityTurn {
		return &dueCapacityTurn{name: sidecar.AgentToolWorkPlan, args: self.plan.json(t)}
	}
	listed := func(from, to int, finished bool) *dueCapacityTurn {
		return &dueCapacityTurn{name: sidecar.AgentToolWorkItems, args: self.items(t, from, to, finished)}
	}
	turns := make([]*dueCapacityTurn, prog3TurnCount)
	self.plan.state("doing", "step-01")
	turns[prog3TurnPlan] = planned()
	for i := range prog3RepoCount / prog3ItemsCount {
		turns[prog3TurnRepos+i] = listed(i*prog3ItemsCount, (i+1)*prog3ItemsCount, false)
	}
	self.plan.state("done", "step-01")
	self.plan.state("doing", "step-02")
	turns[prog3TurnFirst] = planned()
	self.plan.state("done", "step-02")
	self.plan.state("doing", prog3RepoStep)
	turns[prog3TurnSecond] = planned()
	// it looks who else is at work with its first repos, since an agent that only reports is stopped for making no progress
	turns[prog3TurnHalf] = &dueCapacityTurn{calls: []*computetest.ScriptedToolCall{
		dueCall(t, "migration-others", sidecar.AgentToolList, map[string]any{}),
		{Id: "migration-half", Name: sidecar.AgentToolWorkItems, Arguments: self.items(t, 0, prog3RepoCount/2, true)}}}
	turns[prog3TurnLimits] = &dueCapacityTurn{calls: self.overLimits(t)}
	turns[prog3TurnRest] = listed(prog3RepoCount/2, prog3RepoCount, true)
	for i := range 7 {
		self.add(fmt.Sprintf("Look again at group %d", i+1), len(prog3Titles)+i)
	}
	// longer than a plan has room for, which is cut and costs the agent no turn
	self.add("Look again at group 8"+strings.Repeat(" and its builds", 10), len(prog3Titles)+7)
	self.plan.state("done", prog3RepoStep)
	self.plan.state("doing", "step-04")
	turns[prog3TurnGrown] = planned()
	turns[prog3TurnWrite] = &dueCapacityTurn{name: sidecar.HarnessToolEvsWrite, args: string(userProgramJson(t, map[string]any{
		"repo": self.world.repoId.String(), "path": prog3ChecklistPath, "content": prog3ChecklistAfter, "base_version": self.world.baseline}))}
	turns[prog3TurnEnd] = &dueCapacityTurn{text: "The checklist waits for your approval."}
	scriptDueCapacityTurns(t, self.world.model, prog3MigrationName, self.prompt, turns)
	self.turns = turns
}

// What a report may not hold, each call over one limit alone, and what the agent is told. A text too long for its room is
// no such call: the tool cuts it and takes the report (CO-249).
var prog3Refusals = []struct{ id, reason string }{
	{"over-id", `"steps" item member "id" must have at most 120 characters`},
	{"over-steps", `"steps" must have at most 100 items`},
	{"over-items", `"items" must have at most 500 items`},
	{"over-total", `"total" must be at most 10000`},
	{"bare-percentage", `needs the required member "goal"`},
}

// A call past each limit the tools hold a plan to, in the order of prog3Refusals.
func (self *prog3Migration) overLimits(t testing.TB) []*computetest.ScriptedToolCall {
	t.Helper()
	step := func(id string) map[string]any {
		return map[string]any{"id": id, "title": "over", "state": "todo"}
	}
	plan := func(steps ...map[string]any) map[string]any {
		return map[string]any{"goal": self.plan.Goal, "steps": steps}
	}
	many, items := []map[string]any{}, []map[string]any{}
	for i := range 101 {
		many = append(many, step(fmt.Sprintf("step-%03d", i)))
	}
	for i := range 501 {
		items = append(items, map[string]any{"id": fmt.Sprintf("repo-%03d", i), "name": "over", "state": "todo"})
	}
	bare := map[string]any{"percentage": 60}
	return []*computetest.ScriptedToolCall{
		dueCall(t, prog3Refusals[0].id, sidecar.AgentToolWorkPlan, plan(step(strings.Repeat("a", 121)))),
		dueCall(t, prog3Refusals[1].id, sidecar.AgentToolWorkPlan, plan(many...)),
		dueCall(t, prog3Refusals[2].id, sidecar.AgentToolWorkItems, map[string]any{"step": prog3RepoStep, "items": items}),
		dueCall(t, prog3Refusals[3].id, sidecar.AgentToolWorkItems, map[string]any{"step": prog3RepoStep, "total": 10_001, "items": items[:1]}),
		dueCall(t, prog3Refusals[4].id, sidecar.AgentToolWorkPlan, bare),
	}
}

// Whether a status's bar stands at finished steps of total and done of one more.
func prog3Bar(status *sidecar.ProgramStatus, finished, total int64, more float64) bool {
	progress := &status.Progress
	return progress.Kind == sidecar.AgentWorkProgressSteps && progress.Done+progress.Failed+progress.Skipped == finished && progress.Total == total &&
		progress.Fraction != nil && math.Abs(*progress.Fraction-(float64(finished)+more)/float64(total)) < 1e-9
}

// Waits for the desktop app, which reads the laptop's own Harness, to show the bar.
func (self *prog3Migration) deskBar(ctx context.Context, t testing.TB, what string, finished, total int64, more float64) *sidecar.ProgramStatus {
	t.Helper()
	return self.world.await(ctx, t, self.world.desk.app, self.program, 30*time.Second, what, func(status *sidecar.ProgramStatus) bool {
		return prog3Bar(status, finished, total, more)
	})
}

// Waits for the live link to bring the phone the plan as matches asks, at once after changed.
func (self *prog3Migration) phoneLive(ctx context.Context, t testing.TB, what string, changed time.Time, matches func(*sidecar.AgentWorkSnapshot) bool) {
	t.Helper()
	ctx, cancel := context.WithDeadline(ctx, changed.Add(self.world.settings.LiveTravel))
	defer cancel()
	self.world.live.awaitWhere(ctx, t, what, func(event *sidecar.HarnessEvent) bool {
		update := event.WorkUpdate()
		return update != nil && update.RunId == self.agent.Run().Id() && update.Work != nil && matches(update.Work)
	}, 1)
}

// Step 1: the bar fills as steps and repos finish, and after two steps the app says how long the rest may take.
func (self *prog3Migration) fills(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	subscription, err := world.laptop.app.Programs().Subscribe(self.program.String(), self.statuses)
	if err != nil {
		t.Fatalf("follow the migration in the app: %v", err)
	}
	defer subscription.Close()
	planned := time.Now()
	for _, turn := range self.turns[prog3TurnPlan:prog3TurnFirst] {
		turn.release()
	}
	self.phoneLive(ctx, t, "the migration's plan", planned, func(work *sidecar.AgentWorkSnapshot) bool {
		return work.Goal == self.plan.Goal && len(work.Steps) == len(prog3Titles)
	})
	self.turns[prog3TurnFirst].await(ctx, t, "its first finished step")
	if status := self.deskBar(ctx, t, "the migration's empty bar", 0, 12, 0); status.Progress.TimeLeftS != nil {
		t.Errorf("the app guesses the time left before a step finished: %d s", *status.Progress.TimeLeftS)
	}
	self.statuses.check(ctx, t, "the migration's plan", func(status *sidecar.ProgramStatus) bool { return prog3Bar(status, 0, 12, 0) })

	world.clock.advanceTo(t, world.clock.Now().Add(prog3StepTime))
	self.turns[prog3TurnFirst].release()
	self.turns[prog3TurnSecond].await(ctx, t, "its second finished step")
	if status := self.deskBar(ctx, t, "one finished step", 1, 12, 0); status.Progress.TimeLeftS != nil {
		t.Errorf("the app guesses the time left after one step: %d s", *status.Progress.TimeLeftS)
	}
	world.clock.advanceTo(t, world.clock.Now().Add(prog3StepTime))
	changed := time.Now()
	self.turns[prog3TurnSecond].release()
	self.phoneLive(ctx, t, "two finished steps", changed, func(work *sidecar.AgentWorkSnapshot) bool { return work.Counts.Done == 2 })
	self.turns[prog3TurnHalf].await(ctx, t, "its first repos")
	status := self.deskBar(ctx, t, "two finished steps", 2, 12, 0)
	if status.Busy != sidecar.AgentStateWorking || status.Progress.TimeLeftS == nil || time.Duration(*status.Progress.TimeLeftS)*time.Second != prog3TimeLeft {
		t.Errorf("after two steps the app shows %+v", status)
	}
	shown := world.terminalShows(ctx, t, self.program, "● Working", "[##--------] 2 of 12 steps finished · "+prog3TimeLeftWord)
	for _, line := range []string{"Reported by the program · " + self.plan.Goal, self.plan.Steps[2].Title} {
		if !strings.Contains(shown, line) {
			t.Errorf("ur program show does not print %q as it stands:\n%s", line, shown)
		}
	}
	world.menuShows(ctx, t, self.program, "the migration's two steps", func(row *sdk.NetworkMenuProgram) bool {
		return row.Group == sdk.NetworkMenuProgramGroupWorking && row.ProgressKind == string(sidecar.AgentWorkProgressSteps) && row.ProgressFinished == 2 &&
			row.ProgressTotal == 12 && row.HasTimeLeft && row.TimeLeftSeconds == int64(prog3TimeLeft/time.Second)
	})
	// the phone reads the same from the agent's status, with no link to the laptop
	world.await(ctx, t, world.Phone.app, self.program, world.settings.statusLimit()-time.Since(changed), "two finished steps on the phone", func(status *sidecar.ProgramStatus) bool {
		return prog3Bar(status, 2, 12, 0) && status.Progress.Goal != nil && *status.Progress.Goal == self.plan.Goal
	})

	self.turns[prog3TurnHalf].release()
	self.turns[prog3TurnLimits].await(ctx, t, "its calls over the limits")
	self.deskBar(ctx, t, "half of the repos", 2, 12, .5)
}

// A report over a limit is refused with its reason, and what the plan was, it stays.
func (self *prog3Migration) refusesLimits(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	before := prog3Page(t, world.desk.app, self.program)
	self.turns[prog3TurnLimits].release()
	self.turns[prog3TurnRest].await(ctx, t, "the rest of its repos")
	for _, refusal := range prog3Refusals {
		if answer := prog3Answer(t, world.model, refusal.id); !strings.Contains(answer, refusal.reason) {
			t.Errorf("%s was answered %q, without %q", refusal.id, answer, refusal.reason)
		}
	}
	after := prog3Page(t, world.desk.app, self.program)
	if before.Work == nil || after.Work == nil || before.Work.Revision != after.Work.Revision || !prog3Bar(after.Status, 2, 12, .5) {
		t.Errorf("a refused report changed the plan from %+v to %+v", before.Work, after.Work)
	}

	self.turns[prog3TurnRest].release()
	self.turns[prog3TurnGrown].await(ctx, t, "its longer plan")
	self.deskBar(ctx, t, "every repo", 2, 12, 1)
	header := "Items of " + prog3RepoStep + " in run " + self.agent.Run().Id().String() + " · 500 of 500 finished · 3 failed"
	first := world.desk.run(t, ctx, "program", "show", self.program.String(), "--items="+prog3RepoStep)
	if !strings.HasPrefix(first, header+"\n") || !strings.Contains(first, "\nMore: ur program show ") {
		t.Errorf("ur does not show the repos a page at a time:\n%s", first)
	}
	failed := world.desk.run(t, ctx, "program", "show", self.program.String(), "--items="+prog3RepoStep, "--state=failed")
	if strings.Count(failed, "[Failed] ") != len(self.failed) {
		t.Errorf("ur shows other failed repos than %d:\n%s", len(self.failed), failed)
	}
	for _, i := range self.failed {
		if !strings.Contains(failed, "[Failed] "+self.name(i)+"\n") {
			t.Errorf("ur does not show that %s failed:\n%s", self.name(i), failed)
		}
	}
	sayUserReview(prog3LaptopName, "ur program show --items", first+failed, header, "[Failed] "+self.repoName)
}

// Step 2: eight more steps move the bar back, and the app says why.
func (self *prog3Migration) grows(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	world.breakLink(t, self.agent)
	changed := time.Now()
	self.turns[prog3TurnGrown].release()
	self.phoneLive(ctx, t, "the eight added steps", changed, func(work *sidecar.AgentWorkSnapshot) bool {
		return work.Added == 8 && len(work.Steps) == 20
	})
	last := ""
	for _, step := range prog3Page(t, world.desk.app, self.program).Work.Steps {
		if step.Id == "step-20" {
			last = step.Title
		}
	}
	if utf8.RuneCountInString(last) > prog3TitleMax || !strings.HasPrefix(last, "Look again at group 8 and its builds") || !strings.HasSuffix(last, "…") {
		t.Errorf("a step's title past a plan's room was kept as %q", last)
	}
	self.turns[prog3TurnWrite].await(ctx, t, "its write of the checklist")
	if status := self.deskBar(ctx, t, "the longer plan", 3, 20, 0); status.Progress.Added != 8 || status.Busy != sidecar.AgentStateWorking {
		t.Errorf("after eight more steps the app shows %+v", status)
	}
	world.terminalShows(ctx, t, self.program, "● Working", "[##--------] 3 of 20 steps finished · 8 added")
}

// With chaos, the NAS that holds Dana's files restarts while the migration waits for her, and her laptop and her phone read
// from it again.
func (self *prog3World) restartStore(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.run.Variant != userVariantStore || !self.run.Picks(0, 1) {
		return
	}
	self.Nas.Stop()
	self.Nas.Start(ctx, t)
	self.Nas.AwaitStorage(ctx, t, self.mode())
	for _, core := range []*sidecar.Sidecar{self.laptopCore(), self.phoneCore()} {
		// a read may still go out on a stream the NAS left, which the device gives up once that has been silent
		awaitPassiveVaultWithinT3(t, ctx, 90*time.Second, "the checklist from the NAS that restarted", func(ctx context.Context) (bool, error) {
			_, _, err := userProgramRead(ctx, core.EvsClient().Repo(self.repoId), prog3ChecklistPath)
			return err == nil, nil
		})
	}
	self.run.AddFaults(1)
}

// The agent has nothing left to do but wait for Dana: the dot turns although its plan still says it works, and her phone
// leads her to the approval.
func (self *prog3Migration) waits(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	var tablet *userLifeWakePhone
	if world.tablet != nil {
		tablet = world.sleepTablet(ctx, t)
	}
	harness, err := world.laptopCore().Harness()
	if err != nil {
		t.Fatal(err)
	}
	changed := time.Now()
	self.turns[prog3TurnWrite].release()
	self.turns[prog3TurnEnd].await(ctx, t, "its last words before it waits")
	parked := harness.ParkedCalls(self.agent.Run().Id())
	if len(parked) != 1 || parked[0].ToolName != sidecar.HarnessToolEvsWrite || parked[0].CallId != self.turns[prog3TurnWrite].calls[0].Id {
		t.Fatalf("the migration waits on %+v", parked)
	}
	self.approval = parked[0].ApprovalId
	self.turns[prog3TurnEnd].release()
	needsHer := func(status *sidecar.ProgramStatus) bool {
		return status.Busy == sidecar.AgentStateWaiting && status.NeedsYou == 1 && status.Progress.TimeLeftS == nil &&
			prog3Bar(status, 3, 20, 0) && status.Progress.Added == 8 && status.Progress.Ended == nil
	}
	world.await(ctx, t, world.desk.app, self.program, 30*time.Second, "that the migration waits for Dana", needsHer)
	if page := prog3Page(t, world.desk.app, self.program); page.Work == nil || page.Work.Counts.Doing != 1 {
		t.Errorf("the plan no longer says that the migration works: %+v", page.Work)
	}
	world.terminalShows(ctx, t, self.program, "○ Waiting", "[##--------] 3 of 20 steps finished · 8 added", "needs you (1)")
	world.menuShows(ctx, t, self.program, "that the migration needs Dana", func(row *sdk.NetworkMenuProgram) bool {
		return row.Group == sdk.NetworkMenuProgramGroupNeedsYou && row.NeedsYouCount == 1 && row.Busy == string(sidecar.AgentStateWaiting) && !row.HasTimeLeft
	})
	if err := flushCaseRecord(ctx, world.writer); err != nil {
		t.Fatal(err)
	}
	if _, err := world.writer.ApprovalNotices().Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if tablet != nil {
		world.checkWake(ctx, t, tablet, self.approval)
	}

	phone := world.Phone.app
	world.await(ctx, t, phone, self.program, world.settings.statusLimit()-time.Since(changed), "Needs you (1) on the phone", needsHer)
	page := prog3Page(t, phone, self.program)
	run := slices.IndexFunc(page.Runs, func(run *sidecar.ProgramPageRun) bool { return run.RunId == self.agent.Run().Id() })
	if run < 0 || page.Runs[run].NeedsYou != 1 || page.Runs[run].Oldest == nil || page.Runs[run].Oldest.Kind != sidecar.AgentWorkAttentionApproval {
		t.Fatalf("the phone's page of the migration names no approval: %+v", page.Runs)
	}
	approvals := phone.GetApprovals()
	item := awaitUserRecordApprovalItem(ctx, t, approvals, self.approval)
	if !strings.Contains(item.Text, prog3ChecklistPath) {
		t.Errorf("the approval the phone opened names no file: %q", item.Text)
	}
	sayUserReview(prog3PhoneName, irevNeedsYou, item.Text, prog3ChecklistPath)
	world.restartStore(ctx, t)
	if _, signed, err := userProgramRead(ctx, world.laptopCore().EvsClient().Repo(world.repoId), prog3ChecklistPath); err != nil || signed == nil || signed.Version != world.baseline {
		t.Fatalf("the checklist changed before Dana approved it: %v", err)
	}

	// what the agent does once its write is through: a checker on build1, and most of the plan
	checker := []*dueCapacityTurn{{name: sidecar.AgentToolWorkPlan, args: self.checkerPlan(t)}, {text: "Two groups are left to check."}}
	scriptDueCapacityTurns(t, world.buildModel, prog3CheckerName, prog3CheckerTask, checker)
	self.plan.state("done", "step-04", "step-05", "step-06", "step-07", "step-08", "step-09", "step-10", "step-11")
	self.plan.state("failed", "step-12")
	self.plan.state("doing", "step-13")
	resumed := []*dueCapacityTurn{
		{name: sidecar.HarnessToolAgentLaunch, args: string(userProgramJson(t, map[string]any{"name": prog3CheckerName, "model": computetest.ScriptedModelDefaultName,
			"instructions": prog3CheckerTask, "tools": []string{"read", sidecar.AgentToolWorkPlan}, "where": prog3Where(world.build.app.Core())}))},
		{name: sidecar.AgentToolWorkPlan, args: self.plan.json(t)},
		{text: "The rest goes on."},
	}
	scriptDueCapacityTurns(t, world.model, prog3MigrationName+"-on", prog1Resumed, resumed)
	// the approved write loses the answer of its first push: the agent finds its own commit, and does not write twice
	disturbed := func() {}
	if world.run.Variant != userVariantStore {
		disturbed = world.run.Disturb(t, world.World, 0, 1, userLostPush(1, world.repoId))
	}
	s12SdkResult(ctx, t, "approve the checklist on the phone", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, item, sdk.SidecarDecisionApprove, callback)
	})
	if err := flushCaseRecord(ctx, world.reader); err != nil {
		t.Fatal(err)
	}
	if err := world.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	world.play(ctx, t, "the approved migration's", resumed)
	disturbed()
	world.play(ctx, t, "the checker's", checker)
	data, signed, err := userProgramRead(ctx, world.laptopCore().EvsClient().Repo(world.repoId), prog3ChecklistPath)
	if err != nil || signed == nil || signed.Version != world.baseline+1 || string(data) != prog3ChecklistAfter {
		t.Errorf("the approved write did not land once, as Dana read it: %q, %v", data, err)
	}
}

// The checker's own plan, which the program's bar never counts.
func (self *prog3Migration) checkerPlan(t testing.TB) string {
	t.Helper()
	plan := &dueCapacityPlan{Goal: "Check the moved repos " + self.world.privacy.Canary("the checker's goal"), Done: "Every group was built.", FirstPass: []string{"groups"}, Deadline: "1 hour"}
	for i, state := range []string{"doing", "todo", "todo"} {
		plan.Steps = append(plan.Steps, dueCapacityStep{Id: fmt.Sprintf("group-%d", i+1), Title: fmt.Sprintf("Build group %d", i+1), State: state, Estimate: 10, Makes: []string{}})
	}
	return plan.json(t)
}

// The checker shows its plan on its own card, never in the program's bar. When build1 goes away the page names it.
func (self *prog3Migration) losesBuild(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	twelve := func(status *sidecar.ProgramStatus) bool {
		return prog3Bar(status, 12, 20, 0) && status.Progress.Failed == 1 && status.NeedsYou == 0 && status.Busy == sidecar.AgentStateWorking
	}
	world.await(ctx, t, world.desk.app, self.program, 30*time.Second, "twelve finished steps", twelve)
	client, err := world.phoneCore().AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	var card *sidecar.AgentStatusRead
	awaitPassiveVaultWithinT3(t, ctx, world.settings.statusLimit(), "the checker's plan on its own card on the phone", func(ctx context.Context) (bool, error) {
		read, err := client.Status(ctx, sidecar.AgentName(prog3CheckerName))
		if err != nil || read == nil || read.Status == nil || read.Status.Work == nil {
			// its card has not landed yet
			return false, nil
		}
		card = read
		return len(read.Status.Work.Steps) == 3, nil
	})
	if card.WriterSidecarId != world.build.app.Core().Identity().SidecarId || !strings.HasPrefix(card.Status.Work.Goal, "Check the moved repos") {
		t.Errorf("the phone shows another plan on the checker's card: %+v", card.Status.Work)
	}
	sayUserReview(prog3PhoneName, "the checker's card", card.Status.Work.Goal, "Check the moved repos")
	page := prog3Page(t, world.desk.app, self.program)
	node := slices.IndexFunc(page.Nodes, func(node *sidecar.ProgramPageNode) bool { return node.Name == prog3CheckerName })
	if node < 0 || page.Nodes[node].Place == nil || page.Nodes[node].Place.Name != prog3BuildName || len(page.Unreachable) != 0 || !twelve(page.Status) {
		t.Errorf("the page does not show the checker at work on build1: %+v, status %+v", page.Nodes, page.Status)
	}

	closed := time.Now()
	if err := world.build.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("switch build1 off: %v", err)
	}
	// long enough for its last status to grow old, and for the page to be read again
	limit := world.settings.OfflineAfter + world.settings.statusLimit()
	for name, app := range map[string]*sdk.Sidecar{prog3LaptopName: world.desk.app, prog3PhoneName: world.Phone.app} {
		world.await(ctx, t, app, self.program, limit-time.Since(closed), "on the "+name+" that a device of the migration is away", func(status *sidecar.ProgramStatus) bool {
			return status.DevicesOffline == 1 && twelve(status)
		})
		page := prog3Page(t, app, self.program)
		if len(page.Unreachable) != 1 || page.Unreachable[0].Name != prog3BuildName {
			t.Errorf("the page on the %s does not name build1 as away: %+v", name, page.Unreachable)
		}
	}
	shown := world.terminalShows(ctx, t, self.program, "● Working", "[######----] 12 of 20 steps finished · 1 failed", "1 device offline")
	if !strings.Contains(shown, "\nCan't reach: "+prog3BuildName+"\n") {
		t.Errorf("ur program show does not name build1 as away:\n%s", shown)
	}
}

// Dana stops the run: the bar stays where it was on her laptop and on her phone.
func (self *prog3Migration) stops(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	if err := world.desk.app.Programs().Stop(self.program.String()); err != nil {
		t.Fatalf("stop the migration in the app: %v", err)
	}
	stopped := time.Now()
	stands := func(status *sidecar.ProgramStatus) bool {
		return prog3Bar(status, 12, 20, 0) && status.Progress.Ended != nil && *status.Progress.Ended == sidecar.AgentWorkOutcomeStopped && status.Progress.TimeLeftS == nil
	}
	world.await(ctx, t, world.desk.app, self.program, 30*time.Second, "where the migration stopped", stands)
	world.terminalShows(ctx, t, self.program, "[######----] Stopped at 12 of 20 steps finished")
	world.await(ctx, t, world.Phone.app, self.program, world.settings.statusLimit()-time.Since(stopped), "on the phone where the migration stopped", stands)
}

// What a subscription told of one program, and when.
type prog3Statuses struct {
	stateLock sync.Mutex
	times     []time.Time
	last      string
}

// Keeps the status, and when it came.
func (self *prog3Statuses) OnStatus(statusJson string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.times, self.last = append(self.times, time.Now()), statusJson
}

// A subscription tells at most two changes a second however fast they come, and the last of them is how things stand.
func (self *prog3Statuses) check(ctx context.Context, t testing.TB, what string, stands func(*sidecar.ProgramStatus) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		status := &sidecar.ProgramStatus{}
		if err := json.Unmarshal([]byte(self.last), status); err != nil || !stands(status) {
			return fmt.Errorf("it told %d changes, the last %s", len(self.times), self.last)
		}
		return nil
	}); err != nil {
		t.Fatalf("the subscription did not tell of %s: %v", what, err)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if span, told := self.times[len(self.times)-1].Sub(self.times[0]), len(self.times)-1; int64(span/(500*time.Millisecond))+1 < int64(told) {
		t.Errorf("the subscription told %d changes in %s", told, span)
	}
}
