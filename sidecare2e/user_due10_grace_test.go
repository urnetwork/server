//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The house party DUE-10's agent hasn't finished at its 40 minutes. What the
// steps left are decides whether it goes on, for 10 minutes more.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// A plan whose first two steps are done well before the deadline.
func due10HousePlan(title string, estimates ...int) *due6Plan {
	plan := &due6Plan{Goal: "Plan the house party", Done: "Every part of the plan parses", Deadline: "40 minutes"}
	plan.first("rooms", "Choose the rooms", 5)
	plan.first("menu", "Write the menu", 5)
	for i, estimate := range estimates {
		plan.first([]string{"music", "lights"}[i], []string{title, "Place the lights"}[i], estimate)
	}
	plan.later("map", "Draw the map", 5)
	return plan
}

// The first 38 minutes of each run: two steps done, and the third in hand.
func due10SlowStart(t testing.TB, plan *due6Plan) []*due6Turn {
	t.Helper()
	return []*due6Turn{
		{at: 10 * time.Second, calls: due6Calls(plan.call(t, "plan", "rooms=doing"))},
		{at: 10 * time.Minute, calls: due6Calls(
			due6Write(t, "rooms", "rooms.json", `{"rooms":["hall"]}`),
			due6Write(t, "menu", "menu.json", `{"menu":["soup"]}`))},
		{at: 12 * time.Minute, calls: due6Calls(plan.call(t, "two", "rooms=done", "menu=done", "music=doing"))},
		{at: 38 * time.Minute, calls: due6Calls(due6Read("rooms-read", "rooms.json"))},
	}
}

// Waits until the newest deadline the app shows of a run is in phase, and returns it with its grace.
func (self *due6Run) awaitPhase(ctx context.Context, t testing.TB, phase string) sidecar.HarnessDeadline {
	t.Helper()
	for {
		self.stateLock.Lock()
		changed := self.changed
		self.stateLock.Unlock()
		reading := sidecar.HarnessDeadline{}
		if events := self.seen(sidecar.HarnessEventDeadline); len(events) != 0 && !events[len(events)-1].Decode("deadline", &reading) {
			t.Fatalf("the app showed a deadline of %s without its reading", self.name)
		}
		if reading.Phase == phase {
			return reading
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the app showed %s in %q, never in %s: %v", self.name, reading.Phase, phase, ctx.Err())
		}
	}
}

// Fails unless the run's one partial delivery holds exactly these files, checked, and names what is missing.
func (self *due6Record) wantPartial(t testing.TB, at int, missing []string, files map[string]string) {
	t.Helper()
	if at >= len(self.results) {
		t.Fatalf("the record holds the results %v", self.stages())
	}
	result := self.results[at]
	held := self.checkpoints[result.Checkpoint]
	same := result.Stage == "partial" && !result.Notice && result.Checks == "passed" && slices.Equal(result.Missing, missing) && len(held) == len(files)
	for path, content := range files {
		same = same && string(held[path]) == content
	}
	if !same {
		t.Errorf("the partial delivery is %+v with %d files, wanted %v missing and %d files", result, len(held), missing, len(files))
	}
}

// The bounds of a run nobody gave more time, which stops at its deadline or at its grace's end.
var due10Stopped = []due6Bound{{Due: 40 * time.Minute, Source: sidecar.HarnessDeadlinePerson}, {Due: 40 * time.Minute, Source: sidecar.HarnessDeadlinePerson, Stopped: true}}

// What the first pass holds of the two steps done.
var due10Works = map[string]string{"rooms.json": `{"rooms":["hall"]}`, "menu.json": `{"menu":["soup"]}`}

// Steps 1 and 2. Seven known minutes fit the grace, and Dana's 15 more clear Overdue.
func due10GoesOn(ctx context.Context, t testing.TB, desk *due6Desk, prompt string) {
	t.Helper()
	wakes := desk.phone.wakes(ctx, t)
	run := desk.agent(t, "grace", due6ModelName("due-strong"))
	plan := due10HousePlan("Pick the music", 4, 3)
	turns := append(due10SlowStart(t, plan),
		&due6Turn{at: 40*time.Minute + 5*time.Second, calls: due6Calls(due6Read("menu-read", "menu.json"))},
		&due6Turn{at: 41 * time.Minute, clock: "Overdue 0 min · first pass 2 of 4 · about 7 min for it · 24 min behind", sees: []string{due6OverdueSteer}, act: func() {
			if shown := run.awaitPhase(ctx, t, "Overdue"); shown.GraceEnd.Sub(run.requested) != 50*time.Minute {
				t.Errorf("the deadline event shows the grace's end at %s", due6Time(shown.GraceEnd))
			}
			const overdue = "Overdue 1 min · first pass 2 of 4 · due 3:40 pm"
			run.awaitBusy(ctx, t, overdue)
			if shown := desk.ur(ctx, t, "", "harness", "deadline", run.agentId); !strings.Contains(shown, overdue) {
				t.Errorf("ur harness deadline shows\n%s", shown)
			}
			partial := run.await(ctx, t, sidecar.HarnessEventFirstPass, 1)
			result := sidecar.HarnessPassResult{}
			if len(partial) != 1 || !partial[0].Decode("first_pass", &result) || result.Stage != "partial" || !slices.Equal(result.Missing, []string{"Pick the music", "Place the lights"}) {
				t.Errorf("the app showed %d deliveries, the last %+v", len(partial), result)
			}
		}, calls: due6Calls(plan.call(t, "late-map", "map=doing"))},
		&due6Turn{at: 42 * time.Minute, sees: []string{"leave later work for the next run"}, act: func() {
			// what works so far is no ready first pass, and wakes no one
			if count := wakes(); count != 0 {
				t.Errorf("the partial delivery woke Dana's phone %d times", count)
			}
			// nothing waited for Dana to look at the card
			desk.phone.open(ctx, t, run)
			card := desk.phone.card(t, run)
			text := strings.Join(card.Lines(), "\n")
			if !strings.Contains(text, "Overdue 2 min · first pass 2 of 4 · due 3:40 pm") || !strings.Contains(text, "Missing · Pick the music · Place the lights") {
				t.Errorf("the phone's card shows\n%s", text)
			}
			moved := desk.phone.tap(t, run, sidecar.HarnessDeadlineChange{Extend: 15 * time.Minute})
			if due6Time(moved.Due) != "3:55 pm" || moved.Phase == "Overdue" || !moved.GraceEnd.IsZero() || run.clock(t).Phase == "Overdue" {
				t.Errorf("15 minutes more moved the deadline to %s, %s", due6Time(moved.Due), moved.Phase)
			}
			// 13 of the 55 minutes are left, less than the 30% in which nothing later starts
			if shown := run.awaitPhase(ctx, t, "finalize"); !shown.Due.Equal(moved.Due) || !shown.GraceEnd.IsZero() {
				t.Errorf("the app shows the moved deadline as %+v", shown)
			}
		}, calls: due6Calls(due6Write(t, "music", "music.json", `{"music":["cello"]}`))},
		&due6Turn{at: 43 * time.Minute, lacks: []string{due6OverdueSteer}, calls: due6Calls(plan.call(t, "three", "map=todo", "music=done", "lights=doing"))},
		&due6Turn{at: 45 * time.Minute, calls: due6Calls(due6Write(t, "lights", "lights.json", `{"lights":12}`))},
		&due6Turn{at: 46 * time.Minute, calls: due6Calls(plan.call(t, "four", "lights=done"))},
		&due6Turn{text: "The party is planned."})
	run.play(ctx, t, prompt, turns)
	record := run.recorded(ctx, t)
	record.wantBounds(t, "grace", due6Bound{Due: 40 * time.Minute, Source: sidecar.HarnessDeadlinePerson}, due6Bound{Due: 55 * time.Minute, Source: sidecar.HarnessDeadlinePerson})
	if stages := record.stages(); !slices.Equal(stages, []string{"partial", "delivered"}) {
		t.Fatalf("the record holds the results %v", stages)
	}
	record.wantPartial(t, 0, []string{"Pick the music", "Place the lights"}, due10Works)
	if !record.results[1].Notice {
		t.Error("the finished first pass gave no notice")
	}
	awaitPassiveVaultT3(t, ctx, "the ready first pass's summons of the phone", func(context.Context) (bool, error) { return wakes() == 1, nil })
	if run.file(t, "map.json") != "" {
		t.Error("the later map was drawn past the deadline")
	}
	run.close(t)
}

// Steps 3 and 4. An investigation, or more minutes than the grace has, stops the run at its deadline.
func due10Stops(ctx context.Context, t testing.TB, desk *due6Desk, prompt string) {
	t.Helper()
	for _, item := range []struct {
		name, title string
		estimates   []int
		missing     []string
	}{
		{name: "investigation", title: "Find why the cache test flakes", estimates: []int{5}, missing: []string{"Find why the cache test flakes"}},
		{name: "too-long", title: "Pick the music", estimates: []int{8, 6}, missing: []string{"Pick the music", "Place the lights"}},
	} {
		run := desk.agent(t, item.name, due6ModelName("due-strong"))
		run.play(ctx, t, prompt, append(due10SlowStart(t, due10HousePlan(item.title, item.estimates...)),
			// the answer in flight at the deadline finishes, and its call never runs
			&due6Turn{at: 40*time.Minute + 5*time.Second, calls: due6Calls(due6Write(t, "music", "music.json", `{"music":["cello"]}`))}))
		if err := run.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		if run.file(t, "music.json") != "" {
			t.Errorf("%s wrote past its deadline", item.name)
		}
		for _, event := range run.seen(sidecar.HarnessEventDeadline) {
			reading := sidecar.HarnessDeadline{}
			if !event.Decode("deadline", &reading) || !reading.GraceEnd.IsZero() || reading.Phase == "Overdue" {
				t.Fatalf("%s was given a grace: %+v", item.name, reading)
			}
		}
		text := strings.Join(run.card(t).Lines(), "\n")
		if !strings.Contains(text, "Delivered at ") || !strings.Contains(text, "first pass 2 of ") || !strings.Contains(text, "Missing · "+strings.Join(item.missing, " · ")) {
			t.Errorf("%s's card shows\n%s", item.name, text)
		}
		record := run.recorded(ctx, t)
		if stages := record.stages(); !slices.Equal(stages, []string{"partial"}) {
			t.Fatalf("%s's record holds the results %v", item.name, stages)
		}
		record.wantBounds(t, item.name, due10Stopped...)
		record.wantPartial(t, 0, item.missing, due10Works)
		run.close(t)
	}
}

// The card's other choices: an hour more, a time of Dana's own, and Stop, which ends the run with what works.
func due10StopsOnTap(ctx context.Context, t testing.TB, desk *due6Desk, prompt string) {
	t.Helper()
	run := desk.agent(t, "tapped", due6ModelName("due-strong"))
	plan := due10HousePlan("Pick the music", 4, 3)
	var stopped *sidecar.HarnessDeadline
	run.play(ctx, t, prompt, append(due10SlowStart(t, plan),
		&due6Turn{at: 40*time.Minute + 5*time.Second, calls: due6Calls(due6Write(t, "music", "music.json", `{"music":["cello"]}`))},
		&due6Turn{at: 41 * time.Minute, sees: []string{due6OverdueSteer}, act: func() {
			desk.phone.open(ctx, t, run)
			hour := desk.phone.tap(t, run, sidecar.HarnessDeadlineChange{Extend: time.Hour})
			if hour.Due.Sub(run.requested) != 100*time.Minute || hour.Phase == "Overdue" {
				t.Errorf("an hour more moved the deadline by %s, %s", hour.Due.Sub(run.requested), hour.Phase)
			}
			chosen := run.requested.Add(50 * time.Minute)
			if changed := desk.phone.tap(t, run, sidecar.HarnessDeadlineChange{Due: chosen}); !changed.Due.Equal(chosen) {
				t.Errorf("the deadline is %s, not Dana's %s", due6Time(changed.Due), due6Time(chosen))
			}
		}, calls: due6Calls(plan.call(t, "three", "music=done", "lights=doing"))},
		&due6Turn{at: 42 * time.Minute, act: func() {
			if stopped = desk.phone.tap(t, run, sidecar.HarnessDeadlineChange{Stop: true}); !stopped.Stopped || stopped.Phase != "stop" {
				t.Errorf("Stop left the run in %s", stopped.Phase)
			}
			// at once, with the model's answer still on its way
			if err := run.agent.WaitForIdle(ctx); err != nil {
				t.Fatalf("the run went on after Dana's Stop: %v", err)
			}
		}, calls: due6Calls(due6Write(t, "lights", "lights.json", `{"lights":12}`))}))
	if err := run.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if run.file(t, "lights.json") != "" {
		t.Error("the run went on after Dana's Stop")
	}
	delivered := "Delivered at " + due6Time(stopped.StoppedAt) + " · first pass 3 of 4"
	for name, card := range map[string]*sidecar.HarnessRunCard{"laptop": run.card(t), "phone": desk.phone.card(t, run)} {
		if text := strings.Join(card.Lines(), "\n"); !strings.Contains(text, delivered) || !strings.Contains(text, "Missing · Place the lights") {
			t.Errorf("after Dana's Stop the %s's card shows no %q in\n%s", name, delivered, text)
		}
	}
	record := run.recorded(ctx, t)
	record.wantBounds(t, "tapped", due6Bound{Due: 40 * time.Minute, Source: sidecar.HarnessDeadlinePerson}, due6Bound{Due: 100 * time.Minute, Source: sidecar.HarnessDeadlinePerson},
		due6Bound{Due: 50 * time.Minute, Source: sidecar.HarnessDeadlinePerson}, due6Bound{Due: 50 * time.Minute, Source: sidecar.HarnessDeadlinePerson, Stopped: true})
	if stages := record.stages(); !slices.Equal(stages, []string{"partial", "partial"}) {
		t.Fatalf("the record holds the results %v", stages)
	}
	record.wantPartial(t, 1, []string{"Place the lights"}, map[string]string{"rooms.json": due10Works["rooms.json"], "menu.json": due10Works["menu.json"], "music.json": `{"music":["cello"]}`})
	run.close(t)
}

// A first-pass call held for Dana waits through the grace. Her yes after it runs that call and nothing else.
func due10RunsHeldCall(ctx context.Context, t testing.TB, desk *due6Desk, prompt string) {
	t.Helper()
	word := desk.privacy.word("Dana's notes") + "\n"
	notes, version := desk.sharedFile(ctx, t, due9NotesPath, due9Notes+word)
	run := desk.agentOf(t, map[string]any{"name": "held", "model": due6ModelName("due-strong"), "tools": due9Tools()})
	plan := due10HousePlan("Pick the music", 4, 3)
	turns := due10SlowStart(t, plan)
	turns[3].calls = append(turns[3].calls, due6Evs(t, "notes", sidecar.HarnessToolEvsWrite,
		map[string]any{"repo": notes.String(), "path": due9NotesPath, "content": due9NotesEdited + word, "base_version": version}))
	var parked *sidecar.HarnessParkedCall
	run.play(ctx, t, prompt, append(turns,
		&due6Turn{at: 40*time.Minute + 5*time.Second, act: func() {
			parked = run.await(ctx, t, sidecar.HarnessEventCallParked, 1)[0].ParkedCall()
			if parked == nil || parked.Later {
				t.Fatalf("the app shows the held call %+v", parked)
			}
			desk.phone.approval(ctx, t, parked.ApprovalId)
		}, calls: due6Calls(due6Read("menu-read", "menu.json"))},
		&due6Turn{at: 50*time.Minute + 5*time.Second, sees: []string{due6OverdueSteer}, calls: due6Calls(due6Write(t, "music", "music.json", `{"music":["cello"]}`))}))
	if err := run.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if resumed := run.seen(sidecar.HarnessEventCallResumed); len(resumed) != 0 {
		t.Fatalf("the held call ended with the grace: %+v", resumed[0].ParkedCall())
	}
	calls := len(desk.model.Calls())
	desk.phone.approve(ctx, t, parked.ApprovalId)
	resumed := run.await(ctx, t, sidecar.HarnessEventCallResumed, 1)[0].ParkedCall()
	if resumed == nil || resumed.Id != parked.Id || resumed.Outcome != sidecar.HarnessParkedRan {
		t.Fatalf("Dana's yes left the held call %+v", resumed)
	}
	awaitPassiveVaultT3(t, ctx, "the edited notes", func(ctx context.Context) (bool, error) {
		held, signed, err := userProgramRead(ctx, desk.core.EvsClient().Repo(notes), due9NotesPath)
		return err == nil && signed != nil && signed.Version > version && string(held) == due9NotesEdited+word, err
	})
	if err := run.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if more := len(desk.model.Calls()) - calls; more != 0 || run.file(t, "music.json") != "" {
		t.Errorf("the late yes also ran %d model calls", more)
	}
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatal(err)
	}
	view, err := desk.phone.record.SessionReader().Open(ctx, desk.vaultId, run.agent.Run().Id())
	if err != nil {
		t.Fatal(err)
	}
	followUps := 0
	for _, node := range view.Nodes {
		if node.Body != nil && strings.Contains(string(node.Body.GetItem()), "Your call notes (evs_write") {
			followUps++
		}
	}
	if followUps != 1 {
		t.Errorf("the held call's result came as %d follow-ups", followUps)
	}
	record := run.recorded(ctx, t)
	record.wantBounds(t, "held", due10Stopped...)
	if stages := record.stages(); !slices.Equal(stages, []string{"partial"}) {
		t.Fatalf("the record holds the results %v", stages)
	}
	record.wantPartial(t, 0, []string{"Pick the music", "Place the lights"}, due10Works)
	run.close(t)
}

// Step 5. The same task as a program's one scheduled run, which no one attends.
func due10RunsUnattended(ctx context.Context, t testing.TB, desk *due6Desk) {
	t.Helper()
	remove, err := desk.daemon.HostLocalProgramSchedules(desk.core.Identity().NetworkId)
	if err != nil {
		t.Fatal(err)
	}
	defer remove()
	tools := []string{"read", "write", sidecar.AgentToolWorkPlan}
	// Dana turned the program's reviewer off, so only its own checks decide what is delivered
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: "party", Description: "Plan the house party", Entry: "party",
		Agents: []sidecar.ProgramAgent{{Role: "Planner", Spec: sidecar.HarnessAgentSpec{Name: "party", Profile: sidecar.HarnessProfileLocal,
			Model: due6ModelName("due-strong"), Instructions: "Plan the house party.", Tools: tools, SingleAttempt: true,
			Reviewer: &sidecar.HarnessReviewer{Model: "auto", On: false}}}}, Trusted: true, Favorite: true}
	target, scheduleId := desk.schedule(ctx, t, program, tools, 40*time.Minute)

	run := &due6Run{desk: desk, name: "party", model: due6ModelName("due-strong"), changed: make(chan struct{})}
	started := make(chan string, 1)
	// no app or terminal of Dana's opens the run, so the laptop's own Harness tells of it
	defer desk.harness.Subscribe(func(event *sidecar.HarnessEvent) {
		if event.Type == sidecar.HarnessEventAgentStart {
			select {
			case started <- event.Agent:
			default:
			}
		}
		run.observe(event)
	})()
	before := desk.folders(t)
	run.prompt = func(string) error {
		desk.clock.moveTo(target)
		select {
		case run.agentId = <-started:
		case <-ctx.Done():
			return fmt.Errorf("the scheduled run never started: %w", ctx.Err())
		}
		run.agent = userBotFileAgent(t, desk.core, run.agentId)
		return nil
	}
	run.deadline = func() (*sidecar.HarnessDeadline, error) {
		return desk.harness.Deadline(run.agent.Id(), run.agent.Run().Id())
	}
	plan := due10HousePlan("Pick the music", 4, 3)
	run.play(ctx, t, "", append(due10SlowStart(t, plan),
		&due6Turn{at: 40*time.Minute + 5*time.Second, act: func() {
			made := slices.DeleteFunc(desk.folders(t), func(folder string) bool { return slices.Contains(before, folder) })
			if len(made) != 1 {
				t.Fatalf("the scheduled run opened %d workspaces", len(made))
			}
			run.workspace = made[0]
		}, calls: due6Calls(due6Write(t, "music", "music.json", `{"music":["cello"]}`))},
		&due6Turn{at: 43*time.Minute + 5*time.Second, clock: "Overdue 0 min · first pass 2 of 4 · about 7 min for it · 24 min behind", sees: []string{due6OverdueSteer}, calls: due6Calls(plan.call(t, "three", "music=done", "lights=doing"))},
		// a program's run goes on in a fresh context after each finished step (§31.11), told what is left; the grace ends
		// with the lights still open
		&due6Turn{at: 50*time.Minute + 5*time.Second, sees: []string{`{"step":"lights","state":"doing"}`, due6WrapReminder}, calls: due6Calls(due6Write(t, "lights", "lights.json", `{"lights":12}`))}))
	desk.scheduleEnded(ctx, t, scheduleId)
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatal(err)
	}
	record := run.recorded(ctx, t)
	record.wantBounds(t, "party", due6Bound{Due: 40 * time.Minute, Source: sidecar.HarnessDeadlineProgram}, due6Bound{Due: 40 * time.Minute, Source: sidecar.HarnessDeadlineProgram, Stopped: true})
	if stages := record.stages(); !slices.Equal(stages, []string{"partial", "partial"}) {
		t.Fatalf("the record holds the results %v", stages)
	}
	record.wantPartial(t, 0, []string{"Pick the music", "Place the lights"}, due10Works)
	record.wantPartial(t, 1, []string{"Place the lights"}, map[string]string{"rooms.json": due10Works["rooms.json"], "menu.json": due10Works["menu.json"], "music.json": `{"music":["cello"]}`})
	awaitPassiveVaultT3(t, ctx, "the program on the phone", func(context.Context) (bool, error) {
		list, err := desk.phone.phone.app.Programs().List("{}")
		return err == nil && strings.Contains(list, program.Id.String()), nil
	})
}

// Schedules one run of program with a window, as Dana confirms it on the phone. Returns its start.
func (self *due6Desk) schedule(ctx context.Context, t testing.TB, program *sidecar.Program, tools []string, window time.Duration) (time.Time, sidecar.Id) {
	t.Helper()
	store, err := self.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the saved program", func(ctx context.Context) (bool, error) {
		_, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true})
		if errors.Is(err, sidecar.ErrProgramJournalUnavailable) {
			// the run before it wrote its last entry while this version was signed, and nothing was saved: its writer saves it again
			return false, nil
		}
		return err == nil, err
	})
	if err := flushCaseRecord(ctx, self.record); err != nil {
		t.Fatal(err)
	}
	sheet, err := self.core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	target := self.clock.Now().UTC().Add(5 * time.Minute).Truncate(time.Minute)
	pause := uint32(60)
	preview, err := sheet.Review(ctx, program.Id, &sidecar.ProgramPageScheduleRequest{
		Trigger: "once " + target.Format("2006-01-02 15:04") + " due " + target.Add(window).Format("15:04"), Zone: "UTC",
		Runner: self.core.Identity().SidecarId.String(), RunnerName: "Dana's laptop", Scope: &sidecar.ProgramStandingScope{}, Tools: tools,
		RunBudgetNanoUsd: 1_000_000, MonthBudgetNanoUsd: 10_000_000, PauseLimitMinutes: &pause,
	})
	if err != nil {
		t.Fatalf("review the schedule: %v", err)
	}
	pending, err := sheet.Schedule(ctx, preview.ReviewId)
	if err != nil || pending.ApprovalId == nil {
		t.Fatalf("the schedule asks for no approval: %v", err)
	}
	self.phone.approve(ctx, t, *pending.ApprovalId)
	filed, err := sheet.Schedule(ctx, preview.ReviewId)
	if err != nil || filed.State != sidecar.ProgramPageStateFiled || filed.ScheduleId == nil || !self.clock.Now().Before(target) {
		t.Fatalf("file the approved schedule: %v", err)
	}
	return target, *filed.ScheduleId
}

// Waits until the laptop has recorded the schedule's one run as completed.
func (self *due6Desk) scheduleEnded(ctx context.Context, t testing.TB, scheduleId sidecar.Id) {
	t.Helper()
	sheet, err := self.core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the scheduled run's outcome", func(ctx context.Context) (bool, error) {
		rows, err := sheet.List(ctx)
		if errors.Is(err, sidecar.ErrProgramStandingHistoryUnproved) {
			// a list read while the vault syncs proves nothing yet, and the next look reads it again
			return false, nil
		}
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			if row.ScheduleId == nil || *row.ScheduleId != scheduleId || row.LastOutcome == "" || row.LastOutcome == sidecar.ProgramScheduleRunning {
				continue
			}
			if row.LastOutcome != sidecar.ProgramScheduleCompleted {
				return false, fmt.Errorf("the scheduled run ended %q", row.LastOutcome)
			}
			return true, nil
		}
		return false, nil
	})
}
