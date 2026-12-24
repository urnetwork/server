//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-25: the skeleton of a plan to a deadline starts first, is announced when
// it works and stays when the plan is cut.
package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	due25SkeletonLine = "Skeleton working"
	due25LateLine     = "The skeleton isn't working yet"
)

// The scripted agent's plan for a notes app: three skeleton steps, three
// features and one check, each making one file.
func due25Plan(goal string, estimates map[string]int) *dueCapacityPlan {
	plan := &dueCapacityPlan{Goal: goal, Done: "Every page of the notes app parses", Deadline: "10 hours",
		Steps: []dueCapacityStep{
			{Id: "store", Title: "Store a note", Skeleton: true},
			{Id: "page", Title: "Show one page", Skeleton: true, After: []string{"store"}},
			{Id: "wire", Title: "Wire the page to the store", Skeleton: true, After: []string{"page"}},
			{Id: "search", Title: "Search the notes", After: []string{"wire"}},
			{Id: "edit", Title: "Edit a note", After: []string{"search"}},
			{Id: "share", Title: "Share a note", After: []string{"edit"}},
			{Id: "check", Title: "Check the app end to end"},
		}}
	for i := range plan.Steps {
		step := &plan.Steps[i]
		step.State, step.Estimate, step.Makes = "todo", estimates[step.Id], []string{step.Id + ".json"}
		plan.FirstPass = append(plan.FirstPass, step.Id)
	}
	return plan
}

// The turns of one run, added in order.
type due25Turns struct {
	turns []*dueCapacityTurn
	plan  *dueCapacityPlan
}

// Add one turn and return its place.
func (self *due25Turns) add(turn *dueCapacityTurn) int {
	self.turns = append(self.turns, turn)
	return len(self.turns) - 1
}

// The agent reports the plan as it stands now.
func (self *due25Turns) report(t testing.TB, minute int) int {
	t.Helper()
	return self.add(&dueCapacityTurn{minute: minute, name: sidecar.AgentToolWorkPlan, args: self.plan.json(t)})
}

// The agent reports a plan it changed for this one report.
func (self *due25Turns) tries(t testing.TB, minute int, change func(*dueCapacityPlan)) int {
	t.Helper()
	tried := *self.plan
	tried.FirstPass, tried.Steps = slices.Clone(self.plan.FirstPass), slices.Clone(self.plan.Steps)
	change(&tried)
	return self.add(&dueCapacityTurn{minute: minute, name: sidecar.AgentToolWorkPlan, args: tried.json(t)})
}

// The agent writes the file of one step.
func (self *due25Turns) write(minute int, id, content string) int {
	return self.add(&dueCapacityTurn{minute: minute, name: "write", args: fmt.Sprintf(`{"path":"%s.json","content":%q}`, id, content)})
}

// The agent writes the file of one step, reports it and goes on to next.
func (self *due25Turns) finish(t testing.TB, minute int, id, next string) int {
	t.Helper()
	self.write(minute, id, fmt.Sprintf("{\"part\":%q}\n", id))
	self.plan.state("done", id)
	if next != "" {
		self.plan.state("doing", next)
	}
	return self.report(t, minute)
}

// The skeleton stage of the run as a surface was told of it.
func due25Skeleton(event *sidecar.HarnessEvent) bool {
	var stage string
	return event.Type == sidecar.HarnessEventFirstPass && event.Decode("stage", &stage) && stage == "skeleton"
}

// Prompt the agent from the laptop and answer the deadline Dana's words set.
func due25Start(ctx context.Context, t testing.TB, app *dueHostView, agentId, prompt string) sidecar.HarnessDeadline {
	t.Helper()
	runs := len(app.eventsOf(sidecar.HarnessEventDeadline))
	if err := app.view.Prompt(agentId, prompt); err != nil {
		t.Fatal(err)
	}
	var clock sidecar.HarnessDeadline
	if event := app.await(ctx, t, sidecar.HarnessEventDeadline, runs+1)[runs]; !event.Decode("deadline", &clock) ||
		clock.Source != sidecar.HarnessDeadlinePerson || clock.Due.Sub(clock.Requested) != 10*time.Hour {
		t.Fatalf("Dana's ten hours became %+v", clock)
	}
	return clock
}

// DUE-25. Dana gives an agent ten hours at nine. The three skeleton steps
// start first and each is checked as it lands. At 10:45 the skeleton works, her
// phone and laptop say so once, and she steers the agent from the phone. In a
// second run it doesn't work at 11:30, so the agent cuts features and nothing
// of the skeleton. Minutes count from nine.
func TestE2eUserDue25(t *testing.T) {
	qualification := readDueCapacityQualification(t, "DUE-25")
	closing := newDueCaseClose(t, "DUE-25")
	settings := defaultDueHostWorldSettings("dana-due25")
	settings.Closing = closing
	settings.Configure = func(_ string, settings *sidecar.SidecarSettings) {
		// Twice ten hours pass in seconds, and this test looks at no host.
		// Reports five seconds apart would reach Dana's screens by the thousand.
		settings.Harness.Hosts.SampleInterval = settings.Harness.Hosts.WriteInterval
		settings.Harness.Hosts.MaximumAge = 2 * settings.Harness.Hosts.SampleInterval
	}
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		private := world.private
		laptop := world.hosts["laptop"]
		desk := laptop.openDesk(ctx, t, "due25")
		app := newDueHostView(t, "laptop", desk.app)
		app.registerKey(t)
		world.links.join(t, laptop.device.Sidecar())
		_, phone := world.openPhone(ctx, t)

		const agentName = "dana-notes-app"
		agentId, err := app.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q}`, agentName, computetest.ScriptedModelDefaultName))
		if err != nil {
			t.Fatal(err)
		}
		agent := laptop.agent(t, agentId)
		defer func() {
			if err := app.view.Close(agentId); err != nil {
				t.Errorf("close Dana's agent: %v", err)
			}
		}()

		script := &due25Turns{plan: due25Plan("Ship a notes app "+private("DUE-25 plan goal"),
			map[string]int{"store": 35, "page": 35, "wire": 30, "search": 40, "edit": 40, "share": 30, "check": 20})}
		// A feature first is refused, then the skeleton starts.
		eager := script.tries(t, 0, func(plan *dueCapacityPlan) {
			plan.Steps[3].After = nil
			plan.state("doing", "search")
		})
		script.plan.state("doing", "store")
		script.report(t, 0)
		// The first file doesn't parse, so its step doesn't count as working
		// until it is mended, long before the end of the run.
		script.write(33, "store", `{"part":`)
		script.plan.state("done", "store")
		script.plan.state("doing", "page")
		broken := script.report(t, 33)
		mended := script.write(40, "store", "{\"part\":\"store\",\"stub\":true}\n")
		paged := script.finish(t, 72, "page", "wire")
		wired := script.finish(t, 105, "wire", "search")
		steer := "Put the newest note first. " + private("DUE-25 steer")
		var before int
		var shown string
		var card *sidecar.HarnessRunCard
		steered := script.add(&dueCapacityTurn{minute: 106, name: "read", args: `{"path":"wire.json"}`, during: func() {
			phone.awaitWhere(ctx, t, "a working skeleton", due25Skeleton, 1)
			before = len(app.eventsOf(sidecar.HarnessEventAgentSettled))
			card = app.card(t, agentId)
			shown = desk.terminal(ctx, t, "", "harness", "deadline", agentName)
			if err := phone.view.Steer(agentId, steer); err != nil {
				t.Fatalf("steer the agent from Dana's phone: %v", err)
			}
		}})
		searched := script.finish(t, 145, "search", "edit")
		script.finish(t, 185, "edit", "share")
		script.finish(t, 215, "share", "check")
		checked := script.finish(t, 235, "check", "")
		script.add(&dueCapacityTurn{minute: 236, text: "The notes app works."})
		// Dana's phone loses its link as the skeleton comes to work, and she opens the agent there again.
		script.turns[wired].during = func() {
			qualification.dropLinks(t, world, laptop, func() { phone.attach(ctx, t, laptop, agent) })
		}

		prompt := "Build the notes app in 10 hours. " + private("DUE-25 prompt")
		scriptDueCapacityTurns(t, laptop.model, "due25", prompt, script.turns)
		phone.attach(ctx, t, laptop, agent)
		clock := due25Start(ctx, t, app, agentId, prompt)
		world.playDueCapacityTurns(ctx, t, clock.Requested, script.turns)
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		app.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
		phone.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
		calls := laptop.model.Calls()
		if len(calls) != len(script.turns) || laptop.model.Remaining() != 0 {
			t.Fatalf("the model answered %d calls with %d turns left, want %d", len(calls), laptop.model.Remaining(), len(script.turns))
		}

		// Step 1: the skeleton starts first, and each step is checked as it lands.
		if said := dueCapacityRequest(t, calls[eager+1]); !strings.Contains(said, "start the skeleton first: steps store, page, wire are open") {
			t.Fatalf("a feature ahead of the skeleton was answered:\n%s", said)
		}
		// A turn's work is checked as the turn ends, so the line after the next
		// turn is the first to count it.
		for turn, meter := range map[int]string{
			broken: "40 of 600 min · first pass 0 of 7", mended: "72 of 600 min · first pass 1 of 7",
			paged: "105 of 600 min · first pass 2 of 7", wired: "106 of 600 min · first pass 3 of 7",
			searched: "185 of 600 min · first pass 4 of 7",
		} {
			if said := dueCapacityRequest(t, calls[turn+2]); !strings.Contains(said, meter) {
				t.Errorf("the meter after what turn %d did at minute %d does not say %q:\n%s", turn, script.turns[turn].minute, meter, said)
			}
		}

		// Step 2: it works at 10:45, before two hours are gone, and says so once.
		if before != 0 || !card.Fit.SkeletonWorking || !card.Clock.FirstReady.IsZero() || card.Clock.FirstChecked != 3 {
			t.Fatalf("at 10:46 the run had ended %d times and its card was %+v %+v", before, card.Clock, card.Fit)
		}
		if strings.Count(shown, due25SkeletonLine) != 1 {
			t.Fatalf("the terminal's card at 10:46 does not say %q once:\n%s", due25SkeletonLine, shown)
		}
		for _, view := range []*dueHostView{app, phone} {
			var stages []string
			for _, event := range view.eventsOf(sidecar.HarnessEventFirstPass) {
				var stage string
				var at time.Time
				if !event.Decode("stage", &stage) {
					t.Fatalf("the %s got a first pass without its stage", view.name)
				}
				stages = append(stages, stage)
				if !due25Skeleton(event) {
					continue
				}
				if !event.Decode("at", &at) || at.Before(clock.Requested.Add(105*time.Minute)) || !at.Before(clock.Requested.Add(106*time.Minute)) {
					t.Fatalf("the %s was told that the skeleton worked %s into the run", view.name, at.Sub(clock.Requested))
				}
			}
			if !slices.Equal(stages, []string{"skeleton", "delivered"}) {
				t.Fatalf("the %s was told of the stages %v", view.name, stages)
			}
			for _, event := range view.eventsOf(sidecar.HarnessEventWait) {
				if record := event.Wait(); record.Cause == sidecar.HarnessWaitPerson || record.Cause == sidecar.HarnessWaitApproval {
					t.Fatalf("the run waited on Dana: %+v", record)
				}
			}
			if count := len(view.eventsOf(sidecar.HarnessEventUiRequest)); count != 0 {
				t.Fatalf("the run asked Dana %d questions", count)
			}
		}
		for i, call := range calls {
			if said := strings.Count(dueCapacityRequest(t, call), steer); said != 0 && i != steered+1 || said != 1 && i == steered+1 {
				t.Fatalf("the request after turn %d holds Dana's steer %d times", i-1, said)
			}
		}
		if card := app.card(t, agentId); card.Clock.FirstReady.IsZero() || card.Clock.FirstCount != 7 || len(card.Fit.Cuts) != 0 {
			t.Fatalf("the finished card is %+v", card)
		}
		if said := dueCapacityRequest(t, calls[checked+1]); strings.Contains(said, dueCutRequest) {
			t.Fatalf("a plan that fits was asked to cut:\n%s", said)
		}
		world.checkRecord(ctx, t, phone.record, laptop, agent, calls, "start the skeleton first", "Put the newest note first.")
		checkDue25Late(ctx, t, world, desk, app)
		app.says(t, closing, prompt, steer)
		phone.says(t, closing, prompt, steer)
		world.finish(ctx, t)
		qualification.completed = true
	})
}

// Step 3. The second run's skeleton isn't working at 11:30. The forecast alone
// still fits then, so only the skeleton's own mark fails the check.
func checkDue25Late(ctx context.Context, t testing.TB, world *dueHostWorld, desk *dueHostDesk, app *dueHostView) {
	t.Helper()
	const agentName, shareWhy = "dana-late-notes", "A note can be copied by hand"
	laptop := world.hosts["laptop"]
	agentId, err := app.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q}`, agentName, computetest.ScriptedModelDefaultName))
	if err != nil {
		t.Fatal(err)
	}
	agent := laptop.agent(t, agentId)
	defer func() {
		if err := app.view.Close(agentId); err != nil {
			t.Errorf("close the second agent: %v", err)
		}
	}()
	script := &due25Turns{plan: due25Plan("Ship the notes app again",
		map[string]int{"store": 30, "page": 30, "wire": 30, "search": 60, "edit": 60, "share": 30, "check": 20})}
	script.plan.state("doing", "store")
	script.report(t, 0)
	script.finish(t, 40, "store", "page")
	script.add(&dueCapacityTurn{minute: 149, name: "read", args: `{"path":"store.json"}`})
	quarter := script.add(&dueCapacityTurn{minute: 150, name: "read", args: `{"path":"store.json"}`})
	// Nothing of the skeleton and no check may go, whatever the agent tries.
	var refused []int
	for _, change := range []func(*dueCapacityPlan){
		func(plan *dueCapacityPlan) { plan.cut("wire", "The page can wait") },
		func(plan *dueCapacityPlan) { plan.cut("check", "It looks right") },
		func(plan *dueCapacityPlan) { plan.Steps[2].Skeleton = false },
	} {
		refused = append(refused, script.tries(t, 150, change))
	}
	script.plan.cut("share", shareWhy)
	cut := script.report(t, 151)
	// The plan fits again, so nothing more may go.
	refused = append(refused, script.tries(t, 152, func(plan *dueCapacityPlan) { plan.cut("edit", "Write it again") }))
	script.finish(t, 170, "page", "wire")
	wired := script.finish(t, 195, "wire", "search")
	script.finish(t, 255, "search", "edit")
	script.finish(t, 315, "edit", "check")
	script.finish(t, 335, "check", "")
	script.add(&dueCapacityTurn{minute: 336, text: "The notes app works, without sharing."})

	const prompt = "Build the notes app again in 10 hours."
	seen := len(laptop.model.Calls())
	cuts, stages := len(app.eventsOf(sidecar.HarnessEventPlanCut)), len(app.eventsOf(sidecar.HarnessEventFirstPass))
	scriptDueCapacityTurns(t, laptop.model, "due25-late", prompt, script.turns)
	clock := due25Start(ctx, t, app, agentId, prompt)
	world.playDueCapacityTurns(ctx, t, clock.Requested, script.turns)
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	calls := laptop.model.Calls()[seen:]
	if len(calls) != len(script.turns) {
		t.Fatalf("the second run made %d model calls, want %d", len(calls), len(script.turns))
	}
	for i, call := range calls {
		said := dueCapacityRequest(t, call)
		// The skeleton's mark was at minute 120. The clock runs on while the
		// agent reads, and a minute begun counts as one.
		behind := strings.Contains(said, "The forecast is 30 min behind.") || strings.Contains(said, "The forecast is 31 min behind.")
		if asked := strings.Contains(said, dueCutRequest); asked != (i == quarter+1) || strings.Contains(said, due25LateLine) != asked || asked != behind {
			t.Fatalf("the request after turn %d at minute %d asked to cut: %t\n%s", i-1, script.turns[max(0, i-1)].minute, asked, said)
		}
	}
	for i, turn := range refused {
		answer := "keep the agreed"
		if i == 0 {
			// No plan at all may hold a skeleton step for later.
			answer = "a skeleton step belongs to the first pass"
		}
		if said := dueCapacityRequest(t, calls[turn+1]); !strings.Contains(said, answer) {
			t.Errorf("the change of turn %d was answered:\n%s", turn, said)
		}
	}
	if said := dueCapacityRequest(t, calls[cut+2]); !strings.Contains(said, "152 of 600 min · first pass 1 of 6") {
		t.Errorf("the meter after the cut does not count six:\n%s", said)
	}
	events := app.awaitWhere(ctx, t, "the second run's delivery", func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventFirstPass
	}, stages+2)[stages:]
	var at time.Time
	if len(events) != 2 || !due25Skeleton(events[0]) || due25Skeleton(events[1]) || !events[0].Decode("at", &at) ||
		at.Before(clock.Requested.Add(time.Duration(script.turns[wired].minute)*time.Minute)) {
		t.Errorf("the late skeleton was announced as %d events, the first %s into the run", len(events), at.Sub(clock.Requested))
	}
	card := app.card(t, agentId)
	if len(app.eventsOf(sidecar.HarnessEventPlanCut)) != cuts+1 || len(card.Fit.Cuts) != 1 || card.Fit.Cuts[0].Step != "share" ||
		card.Fit.Cuts[0].Why != shareWhy || !card.Fit.Fits || !card.Fit.SkeletonWorking || card.Clock.FirstReady.IsZero() {
		t.Errorf("the second run's finished card is %+v %+v", card.Clock, card.Fit)
	}
	shown := desk.terminal(ctx, t, "", "harness", "deadline", agentName)
	if strings.Count(shown, due25SkeletonLine) != 1 || !strings.Contains(shown, shareWhy) {
		t.Errorf("the terminal's card of the second run:\n%s", shown)
	}
}
