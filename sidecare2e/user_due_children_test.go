//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-11: a child's deadline falls inside its parent's (DESIGN-COMPUTE.md §35.5, §35.12).
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Who works on Dana's guide, and what the lead makes of their work.
const (
	due11Lead     = "api-lead"
	due11Docs     = "api-docs"
	due11Tests    = "tests"
	due11Examples = "examples"
	due11Fixtures = "fixtures"

	due11Guide     = "docs/guide.md"
	due11GuideText = "# The guide\n\nSee docs/api.md, checks/api.json and examples/hello.json.\n"
)

// One agent below the lead: its model, the file it makes and its first pass.
type due11Child struct {
	name, model, path, text string
	estimate                int
	role                    *dueRole
	id                      string
	agent                   sidecar.HarnessAgent
}

// The guide's children, and the one a child launches itself.
func due11Children() (docs, tests, examples, fixtures *due11Child) {
	child := func(name, path, text string, estimate int) *due11Child {
		return &due11Child{name: name, model: "local-due11-" + name + "-off", path: path, text: text, estimate: estimate}
	}
	return child(due11Docs, "docs/api.md", "# The API\n\nEach call takes a token.\n", 12),
		child(due11Tests, "checks/api.json", "{\"calls\":3,\"passed\":3}\n", 12),
		child(due11Examples, "examples/hello.json", "{\"call\":\"hello\"}\n", 6),
		child(due11Fixtures, "checks/fixture.json", "{\"token\":\"synthetic\"}\n", 4)
}

// The models of the lead and its children, one each.
func due11Models(t testing.TB, children ...*due11Child) (string, []*sidecar.InferManifestModel) {
	t.Helper()
	model, lead := dueNamedModel("due11-lead", nil)
	models := []*sidecar.InferManifestModel{model}
	for _, child := range children {
		model, name := dueNamedModel("due11-"+child.name, nil)
		if name != child.model {
			t.Fatalf("%s runs on %s", child.name, name)
		}
		models = append(models, model)
	}
	return lead, models
}

// The child's own plan: a first pass of the one file it makes.
func (self *due11Child) plan(state string) duePlan {
	return duePlan{Goal: "Write " + self.path, Ask: "Write " + self.path + ".", Done: self.path + " is written.",
		FirstPass: []string{"write"}, Deadline: "3:45 pm", Estimate: self.estimate,
		Steps: []dueStep{{Id: "write", Title: "Write " + self.path, State: state, Pass: 1, Estimate: self.estimate, Makes: []string{self.path}}}}
}

// The arguments of a scripted agent_launch.
type dueLaunch struct {
	Name         string           `json:"name"`
	Model        string           `json:"model"`
	Instructions string           `json:"instructions"`
	Tools        []string         `json:"tools,omitempty"`
	Intent       *dueLaunchIntent `json:"intent,omitempty"`
	Paths        []string         `json:"paths,omitempty"`
	Workspace    string           `json:"workspace,omitempty"`
	Deadline     string           `json:"deadline,omitempty"`
}

// The intent note a launch hands its child.
type dueLaunchIntent struct {
	Ask       string   `json:"ask"`
	Done      string   `json:"done"`
	FirstPass []string `json:"first_pass"`
}

// The launch of the child, with a deadline only where due is set.
func (self *due11Child) launch(t testing.TB, id string, due time.Time) *computetest.ScriptedToolCall {
	t.Helper()
	launch := &dueLaunch{Name: self.name, Model: self.model, Instructions: "Write " + self.path + ".",
		Tools: []string{"read", "write", "work_plan", "agent_launch", "agent_wait"}, Paths: []string{self.path}, Workspace: "shared",
		Intent: &dueLaunchIntent{Ask: "Write " + self.path + ".", Done: self.path + " is written.", FirstPass: []string{self.path}}}
	if !due.IsZero() {
		launch.Deadline = due.Format(time.RFC3339Nano)
	}
	return dueCall(t, id, "agent_launch", launch)
}

// Fails unless the child's first request holds the note its launch wrote, with a first pass of the child's own.
func (self *due11Child) wantNote(t testing.TB, request *sidecar.InferRequest) {
	t.Helper()
	if note := `"first_pass":["` + self.path + `"]`; !strings.Contains(dueText(request), note) {
		t.Fatalf("%s was launched without %s in its note:\n%s", self.name, note, dueText(request))
	}
}

// The child's delivery: its file, then its finished plan.
func (self *due11Child) deliver(t testing.TB) []*computetest.ScriptedToolCall {
	t.Helper()
	return []*computetest.ScriptedToolCall{dueWrite(t, self.name+"-write", self.path, self.text),
		dueCall(t, self.name+"-done", "work_plan", self.plan("done"))}
}

// Opens the launched child in the laptop's app.
func (self *due11Child) open(ctx context.Context, t testing.TB, desk *dueDesk) sidecar.HarnessDeadline {
	t.Helper()
	self.id, self.agent = desk.agent(t, self.name, self.model)
	if !slices.ContainsFunc(desk.harness.Agents(), func(agent sidecar.HarnessAgent) bool { return agent.Id() == self.agent.Id() }) {
		t.Fatalf("%s is not among the laptop's agents", self.name)
	}
	return desk.card(t, self.id).Clock
}

// The lead's plan: three files its children make, and the guide it merges them into.
func due11Plan(docs, tests, examples *due11Child) duePlan {
	return duePlan{Goal: "Write the API guide", Ask: "Write the API guide with its checks and examples.",
		Done: "The guide names the docs, checks and examples, and each is written.", FirstPass: []string{"docs", "tests", "examples", "merge"},
		Deadline: "3:50 pm", Estimate: 16,
		Steps: []dueStep{
			{Id: "docs", Title: "Write the docs", State: "doing", Pass: 1, Estimate: docs.estimate, Makes: []string{docs.path}},
			{Id: "tests", Title: "Write the checks", State: "doing", Pass: 1, Estimate: tests.estimate, Makes: []string{tests.path}},
			{Id: "examples", Title: "Write the examples", State: "todo", Pass: 1, Estimate: examples.estimate, Makes: []string{examples.path}},
			{Id: "merge", Title: "Merge the guide", State: "todo", Pass: 1, Estimate: 4, After: []string{"docs", "tests", "examples"}, Makes: []string{due11Guide}},
		}}
}

// DUE-11. A lead's children, and theirs, end inside the lead's 50 minutes with
// room left for the lead to merge and check.
func TestE2eUserDue11(t *testing.T) {
	docs, tests, examples, fixtures := due11Children()
	leadModel, models := due11Models(t, docs, tests, examples, fixtures)
	withDueDesk(t, closeDueCase(t, "DUE-11", &dueOptions{Hour: 15, Models: models}), func(t testing.TB, ctx context.Context, desk *dueDesk) {
		desk.knows(ctx, t, docs.model, tests.model, examples.model, fixtures.model)
		leadId, lead := desk.agent(t, due11Lead, leadModel)
		role := desk.role(leadModel)
		for _, child := range []*due11Child{docs, tests, examples, fixtures} {
			child.role = desk.role(child.model)
		}
		plan := due11Plan(docs, tests, examples)
		word := desk.privacy.word("DUE-11 guide")
		guide := due11GuideText + "\n" + word + "\n"

		// 3:00: the lead reads its 50 minutes, the last 5 of them its own
		desk.clock.advanceTo(t, desk.start)
		planned := role.turn(t, "", dueCall(t, "plan", "work_plan", plan))
		if err := desk.view.Prompt(leadId, "Write the API guide with its checks and examples in 50 minutes. End it with: "+word); err != nil {
			t.Fatal(err)
		}
		role.request(ctx, t, planned)
		clock := desk.card(t, leadId).Clock
		at := func(minutes int) time.Time { return clock.Requested.Add(time.Duration(minutes) * time.Minute) }
		dueWantDue(t, "the lead", clock, at(50), sidecar.HarnessDeadlinePerson)
		if window := clock.Due.Sub(clock.WrapAt); window != 5*time.Minute {
			t.Fatalf("the lead keeps %s to merge and check", window)
		}

		// 3:10: two children with no deadline of their own take the lead's time left, less its window
		launched := role.turn(t, "", docs.launch(t, "launch-docs", time.Time{}), tests.launch(t, "launch-tests", time.Time{}))
		planned.stall.Release()
		role.request(ctx, t, launched)
		desk.clock.advanceTo(t, at(10))
		docsPlanned := docs.role.turn(t, "", dueCall(t, "docs-plan", "work_plan", docs.plan("doing")))
		testsPlanned := tests.role.turn(t, "", dueCall(t, "tests-plan", "work_plan", tests.plan("doing")), fixtures.launch(t, "launch-fixtures", time.Time{}))
		again := role.turn(t, "", examples.launch(t, "launch-late", at(48)), examples.launch(t, "launch-examples", at(35)))
		launched.stall.Release()
		for _, child := range []*due11Child{docs, tests} {
			turn := docsPlanned
			if child == tests {
				turn = testsPlanned
			}
			child.wantNote(t, child.role.request(ctx, t, turn))
			dueWantDue(t, child.name, child.open(ctx, t, desk), at(45), sidecar.HarnessDeadlineParent)
		}

		// a grandchild falls inside its own parent's window the same way
		testsClock := desk.card(t, tests.id).Clock
		fixturesPlanned := fixtures.role.turn(t, "", dueCall(t, "fixtures-plan", "work_plan", fixtures.plan("doing")))
		testsWaited := tests.role.turn(t, "", dueCall(t, "tests-wait", "agent_wait", map[string]any{"agent": fixtures.name}))
		testsPlanned.stall.Release()
		fixtures.wantNote(t, fixtures.role.request(ctx, t, fixturesPlanned))
		dueWantDue(t, fixtures.name, fixtures.open(ctx, t, desk), testsClock.WrapAt, sidecar.HarnessDeadlineParent)
		if meter := dueMeter(t, tests.role.request(ctx, t, testsWaited)); !strings.Contains(meter, "0 of 35 min") {
			t.Fatalf("%s starts on %q", tests.name, meter)
		}
		if !testsClock.WrapAt.Before(testsClock.Due) || !testsClock.Due.Before(clock.Due) {
			t.Fatalf("the windows end at %s, %s and %s", testsClock.WrapAt, testsClock.Due, clock.Due)
		}

		// 3:20: a deadline past the lead's window is refused, and one inside it is the child's
		role.request(ctx, t, again)
		desk.clock.advanceTo(t, desk.card(t, docs.id).Clock.Requested.Add(10*time.Minute))
		examplesPlanned := examples.role.turn(t, "", append([]*computetest.ScriptedToolCall{dueCall(t, "examples-plan", "work_plan", examples.plan("doing"))}, examples.deliver(t)...)...)
		waited := role.turn(t, "", dueCall(t, "wait", "agent_wait", map[string]any{"agents": []string{docs.name, tests.name, examples.name}, "mode": "all",
			"timeout_ms": (25 * time.Minute).Milliseconds()}))
		again.stall.Release()
		examples.wantNote(t, examples.role.request(ctx, t, examplesPlanned))
		dueWantDue(t, examples.name, examples.open(ctx, t, desk), at(35), sidecar.HarnessDeadlineSpec)
		if refused := dueText(role.request(ctx, t, waited)); !strings.Contains(refused, "a child must finish before its parent wraps up") {
			t.Fatalf("a child past the lead's window was launched:\n%s", refused)
		}

		// its meter counts down to 3:45, and the laptop's terminal says the same
		docsDelivered := docs.role.turn(t, "", docs.deliver(t)...)
		docsPlanned.stall.Release()
		if meter := dueMeter(t, docs.role.request(ctx, t, docsDelivered)); !strings.Contains(meter, "10 of 35 min · first pass") {
			t.Fatalf("%s reads %q at 3:20", docs.name, meter)
		}
		if card := desk.card(t, docs.id); !slices.Equal(card.FirstPass, []string{"write"}) || card.Clock.FirstCount != 1 {
			t.Fatalf("%s's own first pass is %v", docs.name, card.FirstPass)
		}
		if shown := desk.ur(ctx, t, "harness", "deadline", docs.name); !strings.Contains(shown, "due 3:45 pm") {
			t.Fatalf("ur harness deadline shows\n%s", shown)
		}
		desk.phoneShows(ctx, t, map[string]string{due11Lead: "", docs.name: due11Lead, tests.name: due11Lead, examples.name: due11Lead, fixtures.name: tests.name})
		waited.stall.Release()
		desk.interruptStore(t)

		// the children deliver on time
		testsWaited.stall.Release()
		fixturesDelivered := fixtures.role.turn(t, "", fixtures.deliver(t)...)
		fixturesDone := fixtures.role.turn(t, "The fixture is written.")
		testsDelivered := tests.role.turn(t, "", tests.deliver(t)...)
		testsDone := tests.role.turn(t, "The checks are written.")
		docsDone := docs.role.turn(t, "The docs are written.")
		examplesDone := examples.role.turn(t, "The examples are written.")
		merging := role.turn(t, "", dueCall(t, "merging", "work_plan", plan.with(map[string]string{"docs": "done", "tests": "done", "examples": "done", "merge": "doing"})))
		merged := role.turn(t, "", dueWrite(t, "merge", due11Guide, guide),
			dueCall(t, "merged", "work_plan", plan.with(map[string]string{"docs": "done", "tests": "done", "examples": "done", "merge": "done"})))
		delivered := role.turn(t, "The guide is written.")
		for _, turn := range []*dueTurn{fixturesPlanned, fixturesDelivered, fixturesDone, testsDelivered, testsDone, docsDelivered, docsDone, examplesPlanned, examplesDone} {
			turn.stall.Release()
		}
		for _, child := range []*due11Child{fixtures, examples, docs, tests} {
			desk.idle(ctx, t, child.agent)
			ready := desk.card(t, child.id).Clock
			if ready.FirstReady.IsZero() || !ready.FirstReady.Before(ready.Due) || ready.FirstChecked != 1 {
				t.Fatalf("%s delivered %d of its first pass at %s, due %s", child.name, ready.FirstChecked, ready.FirstReady, ready.Due)
			}
			if card := desk.card(t, child.id); !slices.Equal(card.FirstPass, []string{"write"}) {
				t.Fatalf("%s's own first pass is %v", child.name, card.FirstPass)
			}
			desk.workspaceHolds(t, child.path, child.text)
		}
		desk.wantCount(t, examples.role.request(ctx, t, examplesDone), desk.card(t, examples.id).Clock.Requested, 15, "")

		// the lead merges in its own window and delivers by 3:50
		answers := dueText(role.request(ctx, t, merging))
		for _, child := range []*due11Child{docs, tests, examples} {
			if !strings.Contains(answers, "are written.") || !strings.Contains(answers, child.name) {
				t.Fatalf("the lead merges without %s's answer:\n%s", child.name, answers)
			}
		}
		desk.clock.advanceTo(t, at(44))
		merging.stall.Release()
		role.request(ctx, t, merged)
		desk.clock.advanceTo(t, at(46))
		merged.stall.Release()
		if meter := dueMeter(t, role.request(ctx, t, delivered)); !strings.Contains(meter, "46 of 50 min") {
			t.Fatalf("the lead reads %q in its window", meter)
		}
		delivered.stall.Release()
		desk.idle(ctx, t, lead)
		ready := desk.card(t, leadId).Clock
		if ready.FirstChecked != 4 || !ready.FirstReady.After(ready.WrapAt) || !ready.FirstReady.Before(ready.Due) {
			t.Fatalf("the lead delivered %d of 4 at %s, due %s", ready.FirstChecked, ready.FirstReady, ready.Due)
		}
		desk.workspaceHolds(t, due11Guide, guide)

		// the signed record keeps each deadline inside its parent's
		records := map[string]sidecar.HarnessDeadline{due11Lead: desk.recordedDeadline(ctx, t, lead)}
		for _, child := range []*due11Child{docs, tests, examples, fixtures} {
			parent := due11Lead
			if child == fixtures {
				parent = tests.name
			}
			record := desk.recordedDeadline(ctx, t, child.agent)
			if above := records[parent]; record.Due.After(above.WrapAt) || !above.WrapAt.Before(above.Due) || record.FirstReady.IsZero() {
				t.Fatalf("the record keeps %s due %s and its parent %s", child.name, record.Due, above.WrapAt)
			}
			records[child.name] = record
		}
		desk.says(t, due26Laptop, due26RunView, word)
		desk.says(t, due26Laptop, due26TerminalView, "due 3:45 pm")
	})
}

// Waits until Dana's phone lists each agent on the laptop below its parent.
func (self *dueDesk) phoneShows(ctx context.Context, t testing.TB, parents map[string]string) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the agent tree on Dana's phone", func(context.Context) (bool, error) {
		listed := readUserBotAgentsJson[sidecar.AgentList](t, self.phone.Agents().List)
		shown := 0
		for _, entry := range listed.Agents {
			if entry == nil || entry.State == "" {
				continue
			}
			if parent, ok := parents[entry.Name]; ok && entry.Parent == parent {
				shown++
			}
		}
		return shown == len(parents), nil
	})
}

// The last deadline an agent's signed record keeps.
func (self *dueDesk) recordedDeadline(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) sidecar.HarnessDeadline {
	t.Helper()
	readings := self.recordedDeadlines(ctx, t, agent.Run().Id())
	if len(readings) == 0 {
		t.Fatalf("%s's record keeps no deadline", agent.Name())
	}
	return readings[len(readings)-1]
}

// DUE-11. A child whose first pass can't fit says so in its plan, and the lead
// cuts a feature to make it room.
func TestE2eUserDue11Replan(t *testing.T) {
	measured := &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-14"}
	leadServed, leadModel := dueNamedModel("due11-lead", measured)
	shortServed, shortModel := dueNamedModel("due11-short", measured)
	longServed, longModel := dueNamedModel("due11-long", measured)
	withDueDesk(t, closeDueCase(t, "DUE-11", &dueOptions{Hour: 15, Models: []*sidecar.InferManifestModel{leadServed, shortServed, longServed}}), func(t testing.TB, ctx context.Context, desk *dueDesk) {
		desk.knows(ctx, t, shortModel, longModel)
		leadId, lead := desk.agent(t, due11Lead, leadModel)
		role := desk.role(leadModel)
		child := func(name, model string) *due11Child {
			return &due11Child{name: name, model: model, path: "examples/hello.json", text: "{\"call\":\"hello\"}\n", estimate: 15, role: desk.role(model)}
		}
		short, long := child("examples", shortModel), child("examples-again", longModel)
		plan := duePlan{Goal: "Write the API guide", Ask: "Write the API guide.", Done: "The guide names the examples and the tour, and each is written.",
			FirstPass: []string{"examples", "tour", "merge"}, Deadline: "3:50 pm", Estimate: 20,
			Steps: []dueStep{
				{Id: "examples", Title: "Write the examples", State: "doing", Pass: 1, Estimate: 6, Makes: []string{short.path}},
				{Id: "tour", Title: "Write the tour", State: "todo", Pass: 1, Estimate: 10, After: []string{"examples"}, Makes: []string{"docs/tour.md"}},
				{Id: "merge", Title: "Merge and check the guide", State: "todo", Pass: 1, Estimate: 4, After: []string{"examples", "tour"}, Makes: []string{due11Guide}},
			}}

		// the lead gives the examples 20 minutes
		desk.clock.advanceTo(t, desk.start)
		planned := role.turn(t, "", dueCall(t, "plan", "work_plan", plan))
		if err := desk.view.Prompt(leadId, "Write the API guide in 50 minutes. Its readers know "+desk.privacy.word("DUE-11 readers")); err != nil {
			t.Fatal(err)
		}
		role.request(ctx, t, planned)
		clock := desk.card(t, leadId).Clock
		at := func(minutes int) time.Time { return clock.Requested.Add(time.Duration(minutes) * time.Minute) }
		launched := role.turn(t, "", short.launch(t, "launch-short", at(20)))
		waited := role.turn(t, "", dueCall(t, "wait-short", "agent_wait", map[string]any{"agent": short.name}))
		drafted := short.role.turn(t, "", dueCall(t, "short-plan", "work_plan", short.plan("todo")))
		planned.stall.Release()
		role.request(ctx, t, launched)
		launched.stall.Release()
		role.request(ctx, t, waited)
		waited.stall.Release()
		short.role.request(ctx, t, drafted)
		dueWantDue(t, short.name, short.open(ctx, t, desk), at(20), sidecar.HarnessDeadlineSpec)

		// 15 minutes of work stretched by the time held back pass 20, and its one item can't be cut
		const why = "The examples are 15 minutes of work, too much for these 20."
		said := short.role.turn(t, "", dueCall(t, "short-stuck", "work_plan", short.plan("blocked").noted(map[string]string{"write": why})))
		told := short.role.turn(t, why+" I need until 3:40 pm.")
		drafted.stall.Release()
		if heard := dueTail(short.role.request(ctx, t, said)); !strings.Contains(heard, "Cut the first pass to what fits") {
			t.Fatalf("%s is not told that its draft doesn't fit:\n%s", short.name, heard)
		}
		if card := desk.card(t, short.id); card.Fit.Fits || card.Fit.EstimateMinutes != 15 {
			t.Fatalf("%s's draft fits as %+v", short.name, card.Fit)
		}
		grown := plan
		grown.Steps = slices.Clone(plan.Steps)
		grown.Steps[0].Estimate = 15
		counted := role.turn(t, "", dueCall(t, "counted", "work_plan", grown))
		said.stall.Release()
		short.role.request(ctx, t, told)
		desk.phoneShowsBlocked(ctx, t, short.name, why)
		told.stall.Release()
		desk.idle(ctx, t, short.agent)

		// the lead counts the examples whole, sees its own first pass run past the deadline and cuts the tour
		if heard := dueText(role.request(ctx, t, counted)); !strings.Contains(heard, why) {
			t.Fatalf("the lead never hears why the examples are missing:\n%s", heard)
		}
		const cutWhy = "The examples need the time."
		cut := grown
		cut.FirstPass = []string{"examples", "merge"}
		// an offer: one it promised would start once the guide is delivered with time left
		cut.Later = []dueLater{{Text: "Write the tour", Why: cutWhy, Kind: "offer"}}
		cut.Steps = slices.Clone(grown.Steps)
		cut.Steps[1].Pass, cut.Steps[1].After, cut.Steps[2].After = "later", nil, []string{"examples"}
		notes := map[string]string{"tour": cutWhy}
		replanned := role.turn(t, "", dueCall(t, "cut", "work_plan", cut.noted(notes)))
		counted.stall.Release()
		if heard := dueText(role.request(ctx, t, replanned)); !strings.Contains(heard, "Cut the first pass to what fits") {
			t.Fatalf("the lead is not told that its plan no longer fits:\n%s", heard)
		}
		if card := desk.card(t, leadId); card.Fit.Fits {
			t.Fatalf("the lead's plan still fits as %+v", card.Fit)
		}
		relaunched := role.turn(t, "", long.launch(t, "launch-long", at(40)))
		replanned.stall.Release()
		role.request(ctx, t, relaunched)
		if card := desk.card(t, leadId); !card.Fit.Fits || len(card.Fit.Cuts) != 1 || card.Fit.Cuts[0].Step != "tour" || card.Fit.Cuts[0].Why != cutWhy {
			t.Fatalf("the lead's new plan fits as %+v", card.Fit)
		}
		desk.interruptStore(t)

		// the examples now have the room they asked for
		again := role.turn(t, "", dueCall(t, "wait-long", "agent_wait", map[string]any{"agent": long.name}))
		written := long.role.turn(t, "", append([]*computetest.ScriptedToolCall{dueCall(t, "long-plan", "work_plan", long.plan("doing"))}, long.deliver(t)...)...)
		done := long.role.turn(t, "The examples are written.")
		relaunched.stall.Release()
		role.request(ctx, t, again)
		long.role.request(ctx, t, written)
		dueWantDue(t, long.name, long.open(ctx, t, desk), at(40), sidecar.HarnessDeadlineSpec)
		again.stall.Release()
		written.stall.Release()
		long.role.request(ctx, t, done)
		if card := desk.card(t, long.id); !card.Fit.Fits {
			t.Fatalf("%s's plan fits as %+v", long.name, card.Fit)
		}
		merged := role.turn(t, "", dueWrite(t, "merge", due11Guide, due11GuideText))
		finished := role.turn(t, "", dueCall(t, "merged", "work_plan", cut.with(map[string]string{"examples": "done", "merge": "done"}).noted(notes)))
		delivered := role.turn(t, "The guide is written, without its tour.")
		done.stall.Release()
		desk.idle(ctx, t, long.agent)

		// the lead delivers in time, the tour left for later with its reason
		if heard := dueText(role.request(ctx, t, merged)); !strings.Contains(heard, "The examples are written.") {
			t.Fatalf("the lead merges without the examples:\n%s", heard)
		}
		for _, turn := range []*dueTurn{merged, finished, delivered} {
			turn.stall.Release()
		}
		desk.idle(ctx, t, lead)
		card := desk.card(t, leadId)
		if ready := card.Clock; ready.FirstReady.IsZero() || ready.FirstChecked != 2 || !ready.FirstReady.Before(ready.Due) ||
			len(card.Later) != 1 || card.Later[0].Text != "Write the tour" || card.Later[0].Why != cutWhy {
			t.Fatalf("the lead delivered %+v and left %+v", card.Clock, card.Later)
		}
		desk.workspaceHolds(t, long.path, long.text)
		desk.workspaceHolds(t, due11Guide, due11GuideText)
		desk.says(t, due26Laptop, due26RunView, "Write the API guide in 50 minutes.", cutWhy)
	})
}

// A plan's step with a word on it.
type dueNotedStep struct {
	dueStep
	Note string `json:"note,omitempty"`
}

// A plan whose steps carry their notes.
type dueNotedPlan struct {
	duePlan
	Steps []dueNotedStep `json:"steps"`
}

// The same plan with these notes on its steps.
func (self duePlan) noted(notes map[string]string) dueNotedPlan {
	noted := dueNotedPlan{duePlan: self}
	for _, step := range self.Steps {
		noted.Steps = append(noted.Steps, dueNotedStep{dueStep: step, Note: notes[step.Id]})
	}
	return noted
}

// Waits until Dana's phone shows a step of this agent's plan as blocked, and why.
func (self *dueDesk) phoneShowsBlocked(ctx context.Context, t testing.TB, name, why string) {
	t.Helper()
	agents, err := self.phone.Core().AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the blocked step on Dana's phone", func(ctx context.Context) (bool, error) {
		read, err := agents.Status(ctx, sidecar.AgentName(name))
		if err != nil || read == nil || read.Status == nil || read.Status.Work == nil {
			return false, err
		}
		for _, step := range read.Status.Work.Steps {
			if step.State == sidecar.AgentWorkBlocked && step.Note == why {
				return true, nil
			}
		}
		return false, nil
	})
}
