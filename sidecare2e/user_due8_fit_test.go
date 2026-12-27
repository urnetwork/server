//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The theater program DUE-8's agent can't finish in 30 minutes: five steps, one
// after another but for the cover, which only its own value keeps in.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A program with a first pass and a second, whose lowest open leaf is the cover.
func due8ProgramPlan() *due6Plan {
	plan := &due6Plan{Goal: "Lay out the program", Done: "Every part parses and the links are checked", Deadline: "30 minutes"}
	plan.first("page", "Lay out the page", 2).Skeleton = true
	plan.first("story", "Write the story", 3)
	photos := plan.first("photos", "Add the photos", 3)
	plan.first("cover", "Paint the cover", 6)
	// the check needs no cover, so the cover is the plan's lowest open leaf
	plan.first("links", "Check the links", 2).After = []string{photos.Id}
	plan.Estimate = 14
	return plan
}

// The same plan with step id in later, as a cut writes it.
func (self *due6Plan) cut(t testing.TB, id, why string) *due6Plan {
	t.Helper()
	next := *self
	next.FirstPass = slices.DeleteFunc(slices.Clone(self.FirstPass), func(item string) bool { return item == id })
	next.Steps = nil
	for _, step := range self.Steps {
		moved := *step
		if step.Id == id {
			// only a first-pass step can be of the skeleton
			moved.Pass, moved.State, moved.Note, moved.Skeleton = "later", "todo", why, false
		}
		next.Steps = append(next.Steps, &moved)
	}
	if len(next.FirstPass) != len(self.FirstPass)-1 {
		t.Fatalf("the first pass has no step %s", id)
	}
	return &next
}

// The first 15 minutes of each run: two steps done, the third slow. Every
// check of the fit before the half passes.
func due8SlowStart(t testing.TB, plan *due6Plan) []*due6Turn {
	t.Helper()
	turns := []*due6Turn{
		{at: time.Minute, calls: due6Calls(plan.call(t, "plan", "page=doing"))},
		{at: 3 * time.Minute, calls: due6Calls(due6Write(t, "page", "page.json", `{"page":"two columns"}`))},
		{at: 4 * time.Minute, calls: due6Calls(plan.call(t, "one", "page=done", "story=doing"))},
		{at: 6 * time.Minute, calls: due6Calls(due6Write(t, "story", "story.json", `{"story":"three acts"}`))},
		{at: 7 * time.Minute, calls: due6Calls(plan.call(t, "two", "story=done", "photos=doing"))},
		{at: 10 * time.Minute, calls: due6Calls(due6Read("story-read", "story.json"))},
		{at: 15*time.Minute + 5*time.Second, calls: due6Calls(due6Read("page-read", "page.json"))},
	}
	for _, turn := range turns {
		turn.lacks = []string{due6CutReminder}
	}
	return turns
}

// Asks the person to move the deadline, for what the longer time brings.
func due8Ask(t testing.TB, id, brings string) *computetest.ScriptedToolCall {
	t.Helper()
	arguments, err := json.Marshal(map[string]any{"questions": []sidecar.HarnessQuestion{{
		Question: "Move the deadline to 4:05?", Header: "Deadline",
		Options: []sidecar.HarnessQuestionOption{
			{Label: "Yes, 4:05", Description: brings},
			{Label: "No", Description: "The cover waits for the next program"},
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedToolCall{Id: id, Name: sidecar.HarnessToolAskPerson, Arguments: string(arguments)}
}

// The cuts the app showed of a run.
func (self *due6Run) cuts(t testing.TB) []sidecar.HarnessPlanCut {
	t.Helper()
	cuts := []sidecar.HarnessPlanCut{}
	for _, event := range self.seen(sidecar.HarnessEventPlanCut) {
		cut := sidecar.HarnessPlanCut{}
		if !event.Decode("cut", &cut) {
			t.Fatal("the app showed a cut without its step")
		}
		cuts = append(cuts, cut)
	}
	return cuts
}

// Steps 1 to 3. The agent asks, goes on, and Dana answers from the phone.
func due8AsksDana(ctx context.Context, t testing.TB, desk *due6Desk, prompt string) {
	t.Helper()
	why := "The cover can wait for the next print of " + desk.privacy.word("the reason of a cut") + "."
	brings := "The cover gets painted too, with " + desk.privacy.word("an answer's own words")
	run := desk.agent(t, "asks", due6ModelName("due-strong"))
	plan := due8ProgramPlan()
	turns := due8SlowStart(t, plan)
	cut := plan.cut(t, "cover", why)
	// the agent's own word for the deadline moves nothing
	cut.Deadline = "45 minutes"
	turns = append(turns,
		&due6Turn{at: 15*time.Minute + 30*time.Second, sees: []string{due6CutReminder, "min behind."}, calls: due6Calls(due8Ask(t, "ask", brings))},
		// the ask answered at once, and no check may go
		&due6Turn{at: 16 * time.Minute, sees: []string{`"asked":`, "Go on with what the answer won't change"}, calls: due6Calls(plan.cut(t, "links", "No time to check.").call(t, "cut-check"))},
		&due6Turn{at: 16*time.Minute + 30*time.Second, sees: []string{"keep the agreed first"}, calls: due6Calls(cut.call(t, "cut-cover"))},
		&due6Turn{at: 17 * time.Minute, lacks: []string{due6CutReminder}, act: func() {
			asked := run.clock(t)
			if left := asked.Due.Sub(run.requested); left != 30*time.Minute || due6Time(asked.Due) != "3:50 pm" {
				t.Fatalf("the deadline moved to %s without Dana", due6Time(asked.Due))
			}
			desk.phone.open(ctx, t, run)
			pending := desk.phone.questions(t, run)
			if len(pending) != 1 || pending[0].Questions[0].Question != "Move the deadline to 4:05?" || pending[0].Questions[0].Options[0].Description != brings || !pending[0].Working {
				t.Fatalf("the phone shows the questions %+v", pending)
			}
			if list := desk.phone.phone.app.GetApprovals().GetPending(); list != nil && list.Len() != 0 {
				t.Fatalf("the question asks for %d approvals", list.Len())
			}
			moved := desk.phone.tap(t, run, sidecar.HarnessDeadlineChange{Extend: 15 * time.Minute})
			if due6Time(moved.Due) != "4:05 pm" || moved.Source != sidecar.HarnessDeadlinePerson || !run.clock(t).Due.Equal(moved.Due) {
				t.Fatalf("Dana's tap moved the deadline to %s (%s)", due6Time(moved.Due), moved.Source)
			}
			if shown := desk.ur(ctx, t, "", "harness", "deadline", run.agentId); !strings.Contains(shown, " · due 4:05 pm") {
				t.Fatalf("after Dana's tap ur harness deadline shows %q", shown)
			}
			desk.phone.answer(t, run, 0)
		}, calls: due6Calls(due6Write(t, "photos", "photos.json", `{"photos":["stage"]}`))},
		// the line counts toward 4:05, and the first pass is still 4 minutes behind its own estimate
		&due6Turn{at: 18 * time.Minute, clock: "17 of 45 min · first pass 2 of 4 · about 5 min for it · 4 min behind", sees: []string{"[sidecar] The person answered: ", "Yes, 4:05"},
			calls: due6Calls(cut.call(t, "three", "photos=done", "links=doing"))},
		&due6Turn{at: 19 * time.Minute, calls: due6Calls(due6Write(t, "links", "links.json", `{"links":"checked"}`))},
		&due6Turn{at: 20 * time.Minute, calls: due6Calls(cut.call(t, "four", "links=done"))},
		&due6Turn{text: "The program is laid out."})
	run.play(ctx, t, prompt, turns)
	cuts := run.cuts(t)
	if len(cuts) != 1 || cuts[0].Step != "cover" || cuts[0].Why != why {
		t.Fatalf("the app showed the cuts %+v", cuts)
	}
	shown := desk.phone.card(t, run)
	if len(shown.Fit.Cuts) != 1 || shown.Fit.Cuts[0].Step != "cover" || shown.Fit.Cuts[0].Why != why {
		t.Fatalf("the phone's card shows the cuts %+v", shown.Fit.Cuts)
	}
	for _, step := range shown.Steps {
		if step.Later != (step.Id == "cover") {
			t.Fatalf("the phone's card shows step %s with later %t", step.Id, step.Later)
		}
	}
	record := run.recorded(ctx, t)
	record.wantBounds(t, "asks", due6Bound{Due: 30 * time.Minute, Source: sidecar.HarnessDeadlinePerson}, due6Bound{Due: 45 * time.Minute, Source: sidecar.HarnessDeadlinePerson})
	if !slices.Contains(record.stages(), "delivered") {
		t.Fatalf("the run delivered %v", record.stages())
	}
	if len(run.seen(sidecar.HarnessEventQuestion)) != 1 || len(run.seen(sidecar.HarnessEventQuestionAnswered)) != 1 {
		t.Fatal("the app did not show the question once and its answer once")
	}
	run.close(t)
}

// Step 4. A cut without an ask fits the plan again, until a later check fails.
func due8CutsInstead(ctx context.Context, t testing.TB, desk *due6Desk, prompt string) {
	t.Helper()
	run := desk.agent(t, "cuts", due6ModelName("due-strong"))
	plan := due8ProgramPlan()
	turns := due8SlowStart(t, plan)
	cut := plan.cut(t, "cover", "The cover is worth the least.")
	turns = append(turns,
		&due6Turn{at: 15*time.Minute + 30*time.Second, sees: []string{due6CutReminder}, calls: due6Calls(cut.call(t, "cut-cover"))},
		&due6Turn{at: 17 * time.Minute, lacks: []string{due6CutReminder}, calls: due6Calls(due6Read("story-again", "story.json"))},
		// the check at three quarters of the time
		&due6Turn{at: 22*time.Minute + 35*time.Second, lacks: []string{due6CutReminder}, calls: due6Calls(due6Read("page-again", "page.json"))},
		&due6Turn{at: 23 * time.Minute, sees: []string{due6CutReminder}, calls: due6Calls(due6Write(t, "photos", "photos.json", `{"photos":["stage"]}`))},
		&due6Turn{at: 24 * time.Minute, calls: due6Calls(cut.call(t, "three", "photos=done", "links=doing"))},
		&due6Turn{at: 25 * time.Minute, calls: due6Calls(due6Write(t, "links", "links.json", `{"links":"checked"}`))},
		&due6Turn{at: 26 * time.Minute, calls: due6Calls(cut.call(t, "four", "links=done"))},
		&due6Turn{text: "The program is laid out."})
	run.play(ctx, t, prompt, turns)
	if cuts := run.cuts(t); len(cuts) != 1 || cuts[0].Step != "cover" {
		t.Fatalf("the app showed the cuts %+v", cuts)
	}
	record := run.recorded(ctx, t)
	record.wantBounds(t, "cuts", due6Bound{Due: 30 * time.Minute, Source: sidecar.HarnessDeadlinePerson})
	if stages := record.stages(); !slices.Equal(stages, []string{"delivered"}) {
		t.Fatalf("the run delivered %v", stages)
	}
	run.close(t)
}

// A cut never takes the skeleton. Its last step is open at the 25% check, which asks for a cut by itself. The model
// first cuts the photos, a skeleton step, beside the cover, and only the cover may go.
func due8KeepsSkeleton(ctx context.Context, t testing.TB, desk *due6Desk, prompt string) {
	t.Helper()
	run := desk.agent(t, "skeleton", due6ModelName("due-strong"))
	plan := due8ProgramPlan()
	for _, step := range plan.Steps {
		switch step.Id {
		case "photos":
			step.Skeleton = true
		case "links":
			// nothing that stays needs the photos, so the skeleton alone keeps them in
			step.After = []string{"story"}
		}
	}
	cut := plan.cut(t, "cover", "The cover is worth the least.")
	run.play(ctx, t, prompt, []*due6Turn{
		{at: time.Minute, calls: due6Calls(plan.call(t, "plan", "page=doing"))},
		{at: 3 * time.Minute, calls: due6Calls(due6Write(t, "page", "page.json", `{"page":"two columns"}`))},
		{at: 4 * time.Minute, calls: due6Calls(plan.call(t, "one", "page=done", "story=doing"))},
		{at: 6 * time.Minute, calls: due6Calls(due6Write(t, "story", "story.json", `{"story":"three acts"}`))},
		{at: 7 * time.Minute, calls: due6Calls(plan.call(t, "two", "story=done", "photos=doing"))},
		{at: 10 * time.Minute, lacks: []string{due6CutReminder}, calls: due6Calls(due6Read("story-read", "story.json"))},
		{at: 10*time.Minute + 30*time.Second, sees: []string{due6CutReminder, "The skeleton isn't working yet."},
			calls: due6Calls(plan.cut(t, "cover", "It can wait.").cut(t, "photos", "They can wait.").call(t, "cut-skeleton"))},
		{at: 11 * time.Minute, sees: []string{"keep the agreed first-pass order"}, calls: due6Calls(cut.call(t, "cut-cover", "page=done", "story=done", "photos=doing"))},
		{at: 12 * time.Minute, lacks: []string{due6CutReminder}, calls: due6Calls(due6Write(t, "photos", "photos.json", `{"photos":["stage"]}`))},
		{at: 13 * time.Minute, calls: due6Calls(cut.call(t, "three", "photos=done", "links=doing"))},
		{at: 14 * time.Minute, calls: due6Calls(due6Write(t, "links", "links.json", `{"links":"checked"}`))},
		{at: 15 * time.Minute, calls: due6Calls(cut.call(t, "four", "links=done"))},
		{text: "The program is laid out."},
	})
	if cuts := run.cuts(t); len(cuts) != 1 || cuts[0].Step != "cover" {
		t.Fatalf("the app showed the cuts %+v", cuts)
	}
	if card := run.card(t); !card.Fit.SkeletonWorking || !slices.Equal(card.FirstPass, []string{"page", "story", "photos", "links"}) {
		t.Fatalf("the card shows the first pass %v, its skeleton working %t", card.FirstPass, card.Fit.SkeletonWorking)
	}
	if stages := run.recorded(ctx, t).stages(); !slices.Equal(stages, []string{"delivered"}) {
		t.Fatalf("the run delivered %v", stages)
	}
	run.close(t)
}

// The weak harness's model reads the clock alone, and finishes the whole plan.
func due8WeakReadsClock(ctx context.Context, t testing.TB, desk *due6Desk, prompt string) {
	t.Helper()
	run := desk.agent(t, "weak", due6ModelName("due-weak"))
	plan := due8ProgramPlan()
	turns := append(due8SlowStart(t, plan),
		&due6Turn{at: 16 * time.Minute, calls: due6Calls(due6Write(t, "photos", "photos.json", `{"photos":["stage"]}`))},
		&due6Turn{at: 17 * time.Minute, calls: due6Calls(plan.call(t, "three", "photos=done", "cover=doing"))},
		&due6Turn{at: 23 * time.Minute, calls: due6Calls(due6Write(t, "cover", "cover.json", `{"cover":"curtain"}`))},
		&due6Turn{at: 24 * time.Minute, calls: due6Calls(plan.call(t, "four", "cover=done", "links=doing"))},
		&due6Turn{at: 25 * time.Minute, calls: due6Calls(due6Write(t, "links", "links.json", `{"links":"checked"}`))},
		&due6Turn{at: 26 * time.Minute, calls: due6Calls(plan.call(t, "five", "links=done"))},
		&due6Turn{text: "The program is laid out."})
	for _, turn := range turns {
		turn.lacks = append(turn.lacks, due6CutReminder, due6WrapReminder)
	}
	news := run.play(ctx, t, prompt, turns)
	due7ReadsClock(t, "weak", news, turns)
	if steers := run.recorded(ctx, t).steers; len(steers) != 0 {
		t.Fatalf("the weak harness's record holds the steers %q", steers)
	}
	run.close(t)
}

// A 20-minute step fits 45 minutes, and counts as 30 for the model that takes
// half again as long, which doesn't.
func due8CorrectsEstimates(ctx context.Context, t testing.TB, desk *due6Desk) {
	t.Helper()
	for _, item := range []struct {
		model, clock string
		behind       bool
	}{
		{model: "due-strong", clock: "2 of 45 min · first pass 0 of 1 · about 20 min for it"},
		{model: "due-optimist", clock: "2 of 45 min · first pass 0 of 1 · about 30 min for it", behind: true},
	} {
		run := desk.agent(t, "estimate-"+item.model, due6ModelName(item.model))
		plan := &due6Plan{Goal: "Write the story", Done: "The story parses", Deadline: "45 minutes"}
		plan.first("story", "Write the story", 20)
		news := run.play(ctx, t, "Write the story in 45 minutes.", []*due6Turn{
			{at: time.Minute, calls: due6Calls(plan.call(t, "plan", "story=doing"))},
			{at: 2 * time.Minute, calls: due6Calls(due6Write(t, "story", "story.json", `{"story":"three acts"}`))},
			{at: 3 * time.Minute, clock: item.clock, calls: due6Calls(plan.call(t, "done", "story=done"))},
			{text: "The story is written."},
		})
		if reminded := strings.Contains(news[1], due6CutReminder); reminded != item.behind {
			t.Fatalf("%s's 20 minutes were called too long %t", item.model, reminded)
		}
		record := run.recorded(ctx, t)
		record.wantAsked(t, run.name, 45*time.Minute, due6CutReminder, map[bool]int{true: 1}[item.behind])
		if stages := record.stages(); !slices.Equal(stages, []string{"delivered"}) {
			t.Fatalf("%s's record holds the deliveries %v", run.name, stages)
		}
		run.close(t)
	}
}
