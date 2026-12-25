//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-15: a design handed over with "done in 1 day" (DESIGN-COMPUTE.md §35.11).
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A step of the day's plan, which may be on the skeleton and may launch a child.
type due15Step struct {
	dueStep
	Skeleton bool        `json:"skeleton,omitempty"`
	Note     string      `json:"note,omitempty"`
	Agent    *due15Agent `json:"agent,omitempty"`
}

// The child a step launches once its needs are met.
type due15Agent struct {
	Model        string   `json:"model"`
	Instructions string   `json:"instructions"`
	Tools        []string `json:"tools"`
	Workspace    string   `json:"workspace"`
}

// The day's plan.
type due15Plan struct {
	duePlan
	Steps []due15Step `json:"steps"`
}

// Changes a copy of the plan's steps in order.
func (self due15Plan) revise(change func(*due15Step)) due15Plan {
	self.Steps = slices.Clone(self.Steps)
	for i := range self.Steps {
		change(&self.Steps[i])
	}
	return self
}

// The same plan with some steps in another state.
func (self due15Plan) with(states map[string]string) due15Plan {
	return self.revise(func(step *due15Step) {
		if state := states[step.Id]; state != "" {
			step.State = state
		}
	})
}

// The same plan with these steps cut to later, each for its reason.
func (self due15Plan) cut(reasons map[string]string) due15Plan {
	self.FirstPass = slices.DeleteFunc(slices.Clone(self.FirstPass), func(id string) bool { return reasons[id] != "" })
	later := slices.Clone(self.Later)
	plan := self.revise(func(step *due15Step) {
		if why := reasons[step.Id]; why != "" {
			later = append(later, dueLater{Text: step.Title, Why: why, Kind: "offer"})
			step.Pass, step.Note = "later", why
		}
		step.After = slices.DeleteFunc(slices.Clone(step.After), func(id string) bool { return reasons[id] != "" })
	})
	plan.Later = later
	return plan
}

// The design's 14 features: seven in the draft's first pass, seven later. The later ones are offers, the next plan's,
// since a run with time left starts by itself what its plan promises after the first pass.
var due15Later = []dueLater{
	{Text: "Audit log", Why: "No one reads it on the first day.", Kind: "offer"},
	{Text: "Webhooks", Why: "No partner listens yet.", Kind: "offer"},
	{Text: "Offline mode", Why: "The first users are online.", Kind: "offer"},
	{Text: "Translations", Why: "The first users share a language.", Kind: "offer"},
	{Text: "Admin page", Why: "The terminal does it for now.", Kind: "offer"},
	{Text: "Weekly report", Why: "There is no week of data yet.", Kind: "offer"},
	{Text: "Mobile page", Why: "The first users sit at a desk.", Kind: "offer"},
}

// Where each step's result goes.
func due15Path(id string) string {
	return "service/" + id + ".json"
}

// The draft: the smallest path that runs end to end, then seven features on it,
// 1,000 minutes on its longest path.
func due15Draft(accounts, search string) due15Plan {
	step := func(id, title string, estimate int, after ...string) due15Step {
		return due15Step{dueStep: dueStep{Id: id, Title: title, State: "todo", Pass: 1, Estimate: estimate, After: after, Makes: []string{due15Path(id)}}}
	}
	child := func(step due15Step, model string) due15Step {
		step.Agent = &due15Agent{Model: model, Instructions: "Build " + step.Title + " in " + due15Path(step.Id) + ".",
			Tools: []string{"read", "write", "work_plan"}, Workspace: "shared"}
		return step
	}
	plan := due15Plan{duePlan: duePlan{Goal: "Build the service", Ask: "Build docs/design.md in 1 day.", Done: "A request runs end to end and each part parses.",
		FirstPass: []string{"route", "store", "accounts", "search", "export", "billing", "imports", "themes", "sharing", "whole"},
		Deadline:  "9:00 am tomorrow", Estimate: 1000, Later: slices.Clone(due15Later)},
		Steps: []due15Step{
			step("route", "Answer one request", 60), step("store", "Store one record", 70, "route"),
			child(step("accounts", "Accounts", 100, "store"), accounts), child(step("search", "Search", 100, "store"), search),
			step("export", "Export", 100, "accounts", "search"), step("billing", "Billing", 150, "export"),
			step("imports", "Imports", 180, "billing"), step("themes", "Themes", 150, "imports"), step("sharing", "Sharing", 120, "themes"),
			step("whole", "Check the whole service", 70, "export", "billing", "imports", "themes", "sharing"),
			step("webhooks", "Webhooks", 60, "store"),
		}}
	plan.Steps[0].Skeleton, plan.Steps[1].Skeleton = true, true
	plan.Steps[len(plan.Steps)-1].Pass = "later"
	return plan
}

// The plan without a step that ran beside the first pass.
func (self due15Plan) without(id string) due15Plan {
	self.Steps = slices.DeleteFunc(slices.Clone(self.Steps), func(step due15Step) bool { return step.Id == id })
	return self
}

// What a step leaves in the workspace.
func due15Result(id string) string {
	return fmt.Sprintf("{\"part\":%q,\"runs\":true}\n", id)
}

// The write of a step's result.
func due15Write(t testing.TB, id string) *computetest.ScriptedToolCall {
	t.Helper()
	return dueWrite(t, "write-"+id, due15Path(id), due15Result(id))
}

// Fails unless the card's cuts are these, in the order they were made.
func due15WantCuts(t testing.TB, card sidecar.HarnessRunCard, reasons map[string]string, order ...string) {
	t.Helper()
	cut := []string{}
	for _, item := range card.Fit.Cuts {
		cut = append(cut, item.Step)
		if item.Why != reasons[item.Step] {
			t.Fatalf("%s was cut because %q", item.Step, item.Why)
		}
	}
	later := map[string]bool{}
	for _, step := range card.Steps {
		later[step.Id] = step.Later
	}
	if !slices.Equal(cut, order) || slices.ContainsFunc(order, func(id string) bool { return !later[id] }) ||
		later["route"] || later["store"] || later["whole"] {
		t.Fatalf("the card shows the cuts %v and the later steps %v, want %v", cut, later, order)
	}
}

// DUE-15. The agent cuts a day's plan to what fits, starts at once and keeps
// what Dana moves back.
func TestE2eUserDue15(t *testing.T) {
	const name = "service-lead"
	correction := &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-14", DeadlineEstimatePercent: 120}
	leadModel, leadName := dueNamedModel("due15-lead", correction)
	accountsModel, accountsName := dueNamedModel("due15-accounts", nil)
	searchModel, searchName := dueNamedModel("due15-search", nil)
	mentorModel, mentorName := dueNamedModel("due15-mentor", nil)
	withDueDesk(t, closeDueCase(t, "DUE-15", &dueOptions{Hour: 9, Models: []*sidecar.InferManifestModel{leadModel, accountsModel, searchModel, mentorModel}}), func(t testing.TB, ctx context.Context, desk *dueDesk) {
		design := "# The service\n\n" + desk.privacy.word("DUE-15 design") + "\n"
		for i, title := range []string{"Accounts", "Search", "Export", "Billing", "Imports", "Themes", "Sharing", "Audit log", "Webhooks", "Offline mode", "Translations", "Admin page", "Weekly report", "Mobile page"} {
			design += fmt.Sprintf("\n%d. %s\n", i+1, title)
		}
		desk.knows(ctx, t, accountsName, searchName)
		leadId, lead := desk.paired(t, name, leadName, mentorName)
		desk.put(t, "docs/design.md", design)
		role, mentor := desk.role(leadName), desk.role(mentorName)
		draft := due15Draft(accountsName, searchName)
		reasons := map[string]string{"imports": "People can type their first records.", "themes": "One look is enough today.",
			"sharing": "One person tries it first.", "billing": "No one pays on the first day."}

		// 9:00 am: the paired mentor reads the design and writes the triage
		desk.clock.advanceTo(t, desk.start)
		triage, err := json.Marshal(draft)
		if err != nil {
			t.Fatal(err)
		}
		read := role.turn(t, "", dueCall(t, "design", "read", map[string]string{"path": "docs/design.md"}))
		asked := role.turn(t, "", dueCall(t, "triage", "mentor_ask", map[string]string{"question": "Which features make the smallest working first pass?"}))
		advised := mentor.turn(t, string(triage))
		drafted := role.turn(t, "", dueCall(t, "draft", "work_plan", draft))
		if err := desk.view.Prompt(leadId, "Build docs/design.md. I need it done in 1 day. Its first user is "+desk.privacy.word("DUE-15 user")); err != nil {
			t.Fatal(err)
		}
		role.request(ctx, t, read)
		clock := desk.card(t, leadId).Clock
		at := func(minutes int) time.Time { return clock.Requested.Add(time.Duration(minutes) * time.Minute) }
		dueWantDue(t, "the day", clock, at(24*60), sidecar.HarnessDeadlinePerson)
		read.stall.Release()
		role.request(ctx, t, asked)
		asked.stall.Release()
		if shown := dueText(mentor.request(ctx, t, advised)); !strings.Contains(shown, "14. Mobile page") {
			t.Fatalf("the mentor triages without the design:\n%s", shown)
		}
		advised.stall.Release()
		if advice := dueText(role.request(ctx, t, drafted)); !strings.Contains(advice, "[Mentor "+mentorName+"]") || !strings.Contains(advice, "Mobile page") {
			t.Fatalf("the mentor's triage did not reach the agent:\n%s", advice)
		}

		// the draft's 20 hours do not fit, so none of it starts: a check and the skeleton stay, the rest is cut from its end
		wrong := role.turn(t, "", dueCall(t, "wrong-cut", "work_plan", draft.cut(map[string]string{"store": "Later."})))
		drafted.stall.Release()
		told := dueTail(role.request(ctx, t, wrong))
		if !strings.Contains(told, "Cut the first pass to what fits: later work first, then the lowest-value first-pass items, never the checks.") {
			t.Fatalf("the agent is not asked to cut:\n%s", told)
		}
		card := desk.card(t, leadId)
		if card.Fit.Fits || card.Fit.EstimateMinutes != 1200 || card.Fit.ReviewMinutes != 144 || card.Fit.ForecastMinutes != 2000 || len(card.Fit.Cuts) != 0 {
			t.Fatalf("the draft's fit is %+v", card.Fit)
		}
		if agents := desk.harness.Agents(); len(agents) != 1 {
			t.Fatalf("%d agents run on a draft that does not fit", len(agents))
		}
		fitted := draft.without("webhooks").cut(map[string]string{"imports": reasons["imports"], "themes": reasons["themes"], "sharing": reasons["sharing"]}).with(map[string]string{"route": "doing"})
		unchecked := role.turn(t, "", dueCall(t, "wrong-check", "work_plan", draft.cut(map[string]string{"whole": "Later."})))
		wrong.stall.Release()
		if refused := dueTail(role.request(ctx, t, unchecked)); !strings.Contains(refused, "a skeleton step belongs to the first pass") {
			t.Fatalf("a skeleton step was cut:\n%s", refused)
		}
		cut := role.turn(t, "", dueCall(t, "cut", "work_plan", fitted))
		unchecked.stall.Release()
		if refused := dueTail(role.request(ctx, t, cut)); !strings.Contains(refused, "keep the agreed first-pass") {
			t.Fatalf("a check was cut:\n%s", refused)
		}

		// the plan that fits starts at once, its cuts on the card and on her phone
		routed := role.turn(t, "", due15Write(t, "route"))
		cut.stall.Release()
		meter := dueMeter(t, role.request(ctx, t, routed))
		if !strings.Contains(meter, "0 of 1440 min · first pass") {
			t.Fatalf("the agent's clock reads %q", meter)
		}
		card = desk.card(t, leadId)
		if !card.Fit.Fits || card.Fit.EstimateMinutes != 660 || card.Fit.ForecastMinutes != 1100 || card.Clock.FirstCount != 7 {
			t.Fatalf("the cut plan's fit is %+v", card.Fit)
		}
		due15WantCuts(t, card, reasons, "imports", "themes", "sharing")
		for _, id := range []string{"imports", "themes", "sharing"} {
			desk.events.await(ctx, t, "the cut of "+id, func(event *sidecar.HarnessEvent) bool {
				var item sidecar.HarnessPlanCut
				return event.Type == sidecar.HarnessEventPlanCut && event.Decode("cut", &item) && item.Step == id && item.Why == reasons[id]
			})
		}
		// a plan of this size loses its reasons in the 2 KiB an agent's status holds, so the phone opens the run's own card
		run := &due6Run{name: name, agentId: leadId, agent: lead}
		phone := (&due6Desk{core: desk.laptop.Sidecar(), view: desk.view}).reachFrom(ctx, t, desk.device)
		phone.open(ctx, t, run)
		due15WantCuts(t, *phone.card(t, run), reasons, "imports", "themes", "sharing")

		// Dana moves one back while the agent works, and the agent makes room elsewhere
		shown := desk.card(t, leadId)
		if _, err := desk.view.MovePlanStep(leadId, shown.Clock.Run.String(), int64(shown.Clock.Revision), int64(shown.WorkRevision), "imports", "", true); err != nil {
			t.Fatalf("move Imports back: %v", err)
		}
		// its longest path of 660 minutes is corrected to 792 and stretched to 1320, with 1296 left before her review
		if card = desk.card(t, leadId); card.Fit.Fits || card.Fit.EstimateMinutes != 792 || !slices.Contains(card.FirstPass, "imports") {
			t.Fatalf("after her move the first pass is %v and its fit %+v", card.FirstPass, card.Fit)
		}
		desk.interruptStore(t)
		second := fitted
		second.FirstPass = append(slices.Clone(fitted.FirstPass), "imports")
		second.Later = slices.DeleteFunc(slices.Clone(fitted.Later), func(item dueLater) bool { return item.Text == "Imports" })
		second = second.revise(func(step *due15Step) {
			switch step.Id {
			case "imports":
				step.Pass, step.Note, step.After = 1, "", []string{"billing"}
			case "whole":
				step.After = append(slices.Clone(step.After), "imports")
			}
		}).cut(map[string]string{"billing": reasons["billing"]}).revise(func(step *due15Step) {
			if step.Id == "imports" {
				step.After = []string{"export"}
			}
		})
		done := map[string]string{"route": "done", "store": "doing"}
		refit := role.turn(t, "", dueCall(t, "refit", "work_plan", second.with(done)))
		routed.stall.Release()
		told = dueText(role.request(ctx, t, refit))
		if !strings.Contains(told, "Your person moved steps back into the first pass. Keep them there. Step ids follow.\n[\"imports\"]") ||
			strings.Count(told, "Cut the first pass to what fits") != 2 {
			t.Fatalf("her move did not reach the agent:\n%s", dueTail(role.stack.heard(t, refit)))
		}
		// the whole day, and her eight steps in it
		desk.wantCount(t, role.stack.heard(t, refit), card.Clock.Requested, 1440, " · first pass 0 of 8")
		stored := role.turn(t, "", due15Write(t, "store"), dueCall(t, "stored", "work_plan", second.with(map[string]string{"route": "done", "store": "done"})))
		refit.stall.Release()
		role.request(ctx, t, stored)
		card = desk.card(t, leadId)
		if !card.Fit.Fits || card.Fit.EstimateMinutes >= 660 {
			t.Fatalf("the second cut's fit is %+v", card.Fit)
		}
		due15WantCuts(t, card, reasons, "themes", "sharing", "billing")
		phoneCard := phone.card(t, run)
		due15WantCuts(t, *phoneCard, reasons, "themes", "sharing", "billing")
		desk.keepsText(due26Phone, dueCardView, strings.Join(phoneCard.Lines(), "\n"))

		// the independent steps run at once as children, each inside the day with its own first pass
		accounts := desk.stepChild("accounts", accountsName)
		search := desk.stepChild("search", searchName)
		children := []*due11Child{accounts, search}
		plans := map[*due11Child]*dueTurn{}
		for _, child := range children {
			plans[child] = child.role.turn(t, "", dueCall(t, child.name+"-plan", "work_plan", child.plan("doing")))
		}
		waiting := role.turn(t, "I'll wait for both parts.")
		desk.clock.advanceTo(t, at(130))
		stored.stall.Release()
		role.request(ctx, t, waiting)
		desk.events.await(ctx, t, "the working skeleton", func(event *sidecar.HarnessEvent) bool {
			var stage string
			return event.Type == sidecar.HarnessEventFirstPass && event.Decode("stage", &stage) && stage == sidecar.HarnessFirstPassSkeleton
		})
		for _, child := range children {
			child.role.request(ctx, t, plans[child])
			child.find(ctx, t, desk)
			dueWantDue(t, child.name, desk.card(t, child.id).Clock, clock.WrapAt, sidecar.HarnessDeadlineParent)
		}
		deliveries := map[*due11Child][]*dueTurn{}
		for _, child := range children {
			deliveries[child] = []*dueTurn{child.role.turn(t, "", child.deliver(t)...), child.role.turn(t, child.name+" is built.")}
			plans[child].stall.Release()
			child.role.request(ctx, t, deliveries[child][0])
			if card := desk.card(t, child.id); !slices.Equal(card.FirstPass, []string{"write"}) || card.Clock.FirstCount != 1 {
				t.Fatalf("%s has the first pass %v", child.name, card.FirstPass)
			}
		}
		desk.clock.advanceTo(t, at(250))
		// the lead waits for both, as it must before they can end: a child's last words are no first-pass work, and wait
		// for the engine while a first-pass call on it has not answered (K-97)
		done = map[string]string{"route": "done", "store": "done", "accounts": "done", "search": "done", "export": "doing"}
		exporting := role.turn(t, "", dueCall(t, "exporting", "work_plan", second.with(done)))
		waiting.release(dueCall(t, "wait-parts", "agent_wait", map[string]any{"agents": []string{accounts.agent.Name(), search.agent.Name()}, "mode": "all"}))
		for _, child := range children {
			for _, turn := range deliveries[child] {
				turn.stall.Release()
			}
		}
		for _, child := range children {
			desk.idle(ctx, t, child.agent)
			if ready := desk.card(t, child.id).Clock; ready.FirstReady.IsZero() || ready.FirstChecked != 1 {
				t.Fatalf("%s landed unchecked: %+v", child.name, ready)
			}
			desk.workspaceHolds(t, child.path, child.text)
		}

		// the rest lands step by step, and at 7:00 pm the first pass is one checked, reviewed result
		answers := dueText(role.request(ctx, t, exporting))
		for _, child := range children {
			if !strings.Contains(answers, child.name+" is built.") {
				t.Fatalf("%s's answer did not reach the agent", child.name)
			}
		}
		before := exporting
		for i, id := range []string{"export", "imports", "whole"} {
			done[id] = "done"
			if next := []string{"imports", "whole", ""}[i]; next != "" {
				done[next] = "doing"
			}
			turn := role.turn(t, "", due15Write(t, id), dueCall(t, id+"-done", "work_plan", second.with(done)))
			before.stall.Release()
			role.request(ctx, t, turn)
			desk.clock.advanceTo(t, at([]int{370, 530, 600}[i]))
			before = turn
		}
		// the mentor's one consult on the delivery grades it by criteria, each with its evidence (§42.13)
		dueGrade(t, desk.model, mentorName, "14. Mobile page", "14. Mobile page")
		ended := role.turn(t, "The service runs end to end.")
		before.stall.Release()
		role.request(ctx, t, ended)
		ended.stall.Release()
		desk.idle(ctx, t, lead)
		card = desk.card(t, leadId)
		if len(card.Results) != 1 || card.Results[0].Stage != "delivered" || card.Results[0].Checks != "passed" || card.Results[0].Checkpoint == "" ||
			!strings.Contains(card.Results[0].Review, "verified 6 criteria against the cited evidence") {
			t.Fatalf("the day delivers %+v", card.Results)
		}
		if delivered := card.Clock.FirstReady; delivered.Local().Format("3:04 pm") != "7:00 pm" || !delivered.Before(card.Clock.Due) || card.Clock.FirstChecked != 7 {
			t.Fatalf("the first pass, %d checked, is delivered at %s", card.Clock.FirstChecked, delivered.Local())
		}
		for _, id := range []string{"route", "store", "accounts", "search", "export", "imports", "whole"} {
			if id == accounts.name || id == search.name {
				continue
			}
			desk.workspaceHolds(t, due15Path(id), due15Result(id))
		}
		next := []string{}
		for _, item := range card.Later {
			next = append(next, item.Text)
			if item.Why == "" {
				t.Fatalf("%s is left for later with no reason", item.Text)
			}
		}
		if want := []string{"Audit log", "Webhooks", "Offline mode", "Translations", "Admin page", "Weekly report", "Mobile page", "Themes", "Sharing", "Billing"}; !slices.Equal(next, want) ||
			card.Clock.LaterCount != len(want) || card.Clock.LaterKept != 0 {
			t.Errorf("the next plan is %v, %d of %d kept", next, card.Clock.LaterKept, card.Clock.LaterCount)
		}

		// nothing waited on Dana, and no request showed the agent the time held back
		events, _ := desk.events.read(t)
		for _, event := range events {
			if event.Type == sidecar.HarnessEventUiRequest || event.Type == sidecar.HarnessEventApprovalPending {
				t.Fatalf("the run asked Dana: %v", event.Type)
			}
		}
		for _, request := range desk.calls(leadName) {
			if text := strings.ToLower(dueText(request)); strings.Contains(text, "buffer") || strings.Contains(text, "80th") {
				t.Fatal("a request tells the agent of the buffer")
			}
		}
		desk.says(t, due26Laptop, due26RunView, "Build docs/design.md. I need it done in 1 day.")
		// the phone's card is shown under the name the phone's own helpers give it
		desk.closing.Screens().Says(thrClosePhone, dueCardView, "Later", "Themes", "Sharing", "Billing")
	})
}

// The child a step launches, which the Harness names itself.
func (self *dueDesk) stepChild(id, model string) *due11Child {
	return &due11Child{name: id, model: model, path: due15Path(id), text: due15Result(id), estimate: 60, role: self.role(model)}
}

// Opens the step's child in the laptop's app, found by the model it alone runs on.
func (self *due11Child) find(ctx context.Context, t testing.TB, desk *dueDesk) {
	t.Helper()
	var name string
	desk.events.await(ctx, t, "the launch of "+self.name, func(event *sidecar.HarnessEvent) bool {
		var model string
		return event.Type == sidecar.HarnessEventAgentSpawned && event.Decode("model", &model) && model == self.model && event.Decode("name", &name)
	})
	self.id, self.agent = desk.agent(t, name, self.model)
}
