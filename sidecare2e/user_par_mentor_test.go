//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-17's runs: a cheap scripted worker with a stronger scripted mentor on Sam's laptop, each model held by the test
// where the case says one goes on without the other.
package sidecare2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Sam's models, the task, and the words the mentor, the worker and the finished run say.
const (
	par17Worker = "local-writer-off"
	// a stronger worker with step reviews at their default, off, which plans before it writes
	par17Plain    = "local-plain-off"
	par17Mentor   = "local-mentor-off"
	par17StepSize = 6
	par17Goal     = "Turn the week's notes into notes/week.md and plan.yaml."
	par17Finding  = "plan.yaml drops Tuesday's item, the supplier call. Add it back."
	par17Answer   = "Wrote notes/week.md and updated plan.yaml."
	par17Checks   = "confirmed notes/week.md, confirmed plan.yaml, files parse (notes/week.md, plan.yaml)"
	par17Missing  = "The mentor review did not arrive."
)

// The days whose notes the worker reads, in order.
var par17Days = []string{"monday", "tuesday", "wednesday", "thursday", "friday"}

// Each day's note.
var par17Notes = map[string]string{
	"monday": "Monday: agree the menu.", "tuesday": "Tuesday: call the supplier.", "wednesday": "Wednesday: print the cards.",
	"thursday": "Thursday: set the tables.", "friday": "Friday: open the doors.",
}

// Sam's six steps with the first done of them finished and the next under way.
func par17Plan(t testing.TB, done int) *computetest.ScriptedToolCall {
	t.Helper()
	steps := []map[string]string{}
	for index, title := range []string{"Draft plan.yaml", "Draft the week", "Check the days", "Check the owners", "Tidy the words", "Finish the week"} {
		state := sidecar.AgentWorkTodo
		if index < done {
			state = sidecar.AgentWorkDone
		} else if index == done {
			state = sidecar.AgentWorkDoing
		}
		steps = append(steps, map[string]string{"id": fmt.Sprintf("step-%d", index+1), "title": title, "state": string(state)})
	}
	return parDeskCall(t, fmt.Sprintf("plan-%d", done), sidecar.AgentToolWorkPlan, map[string]any{"goal": "Notes and plan for the week", "steps": steps})
}

// Reads one day's note.
func par17Read(t testing.TB, day string) *computetest.ScriptedToolCall {
	t.Helper()
	return parDeskCall(t, "read-"+day, "read", map[string]string{"path": "notes/" + day + ".md"})
}

// The plan file, with Tuesday's item or without it.
func par17PlanFile(tuesday bool) string {
	lines := []string{"week:"}
	for _, day := range par17Days {
		if day != "tuesday" || tuesday {
			_, item, _ := strings.Cut(par17Notes[day], ": ")
			lines = append(lines, "  "+day+": "+strings.TrimSuffix(item, "."))
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

// A mentor's or grader's one-model answer. A stall holds it before its first word.
func par17Review(text string, stall *computetest.ScriptedStall) *computetest.ScriptedTurn {
	turn := parDeskText(&computetest.ScriptedMatch{Model: par17Mentor}, text)
	turn.Stall = stall
	return turn
}

// The delivery consult's grade, every criterion met and quoted from the finished files.
func par17Grade() string {
	rows := []string{}
	for _, category := range []string{"delivery", "shape", "faithfulness", "consistency", "usability", "finish"} {
		rows = append(rows, fmt.Sprintf(`{"category":%q,"criterion":"each day is there","met":true,"evidence":"call the supplier"}`, category))
	}
	return "[" + strings.Join(rows, ",") + "]"
}

// After reads the result of the call that ended the worker's last response.
func par17After(id string) *computetest.ScriptedMatch {
	return &computetest.ScriptedMatch{Model: par17Worker, ToolCallId: id}
}

// One check of the finished work, as it starts or ends.
type par17Check struct {
	name  string
	ended bool
}

// Sam's laptop, Sam's phone and the two scripted models.
type par17Laptop struct {
	*parDesk
	stack    *userBot7Stack
	findings chan string
	checks   chan par17Check
	// Gates the report check of the run in progress, nil to let it through.
	report chan struct{}
}

// Opens the laptop's Harness on both models, with the week's notes in its workspace.
func newPar17Laptop(t testing.TB, ctx context.Context, executable string, stack *userBot7Stack) *par17Laptop {
	t.Helper()
	core := stack.owner.Sidecar()
	if _, err := stack.owner.EvsClient(); err != nil {
		t.Fatal(err)
	}
	if err := core.SetInferLocalEngine(stack.model); err != nil {
		t.Fatal(err)
	}
	parDeskExplain(t, stack.model)
	laptop := &par17Laptop{parDesk: newParDesk(t, ctx, executable, core), stack: stack, findings: make(chan string, 8), checks: make(chan par17Check, 64)}
	laptop.harness.ObserveMentorFindingsForTest(func(_ sidecar.Id, advice string) { laptop.findings <- advice })
	laptop.harness.ObserveOutcomeChecksForTest(func(ctx context.Context, name string, ended bool) {
		if held := laptop.report; name == "report" && !ended && held != nil {
			select {
			case <-held:
			case <-ctx.Done():
			}
		}
		laptop.checks <- par17Check{name: name, ended: ended}
	})
	return laptop
}

// Opens an agent whose workspace holds the week's notes.
func (self *par17Laptop) notesAgent(t testing.TB, name, model string) (sidecar.HarnessAgent, string) {
	t.Helper()
	agent, workspace := self.agent(t, map[string]any{"name": name, "model": model, "tools": []string{"read", "write", "edit", sidecar.AgentToolWorkPlan}})
	if err := os.MkdirAll(filepath.Join(workspace, "notes"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, day := range par17Days {
		if err := os.WriteFile(filepath.Join(workspace, "notes", day+".md"), []byte(par17Notes[day]+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return agent, workspace
}

// Pairs or unpairs the mentor as Sam does in a terminal.
func (self *par17Laptop) pair(t testing.TB, ctx context.Context, agent, mentor string) {
	t.Helper()
	question := "Send the run transcript to"
	if mentor == "none" {
		question = "Remove the mentor for"
	}
	self.cli.confirm(t, ctx, question, "harness", "mentor", mentor, "--agent="+agent)
}

// The calls each model took since the script's first.
func (self *par17Laptop) calls(first int, model string) []*computetest.ScriptedCall {
	return slices.DeleteFunc(self.stack.model.Calls()[first:], func(call *computetest.ScriptedCall) bool { return call.Name != model })
}

// The check and its words from the run's end.
func par17Outcome(t testing.TB, events *parDeskEvents) (string, string) {
	t.Helper()
	var status, detail string
	ends := 0
	for _, event := range events.seen {
		if event.Type == sidecar.HarnessEventAgentEnd {
			ends++
			event.Decode("check", &status)
			event.Decode("checkDetail", &detail)
		}
	}
	if ends != 1 {
		t.Fatalf("the run ended %d times", ends)
	}
	return status, detail
}

// The waits of one row a run closed, each held to what it held.
func par17Waits(t testing.TB, events *parDeskEvents, row string, holds sidecar.HarnessWaitHolds) int {
	t.Helper()
	count := 0
	for _, event := range events.seen {
		wait := event.Wait()
		if event.Type != sidecar.HarnessEventWait || wait == nil || wait.Row != row || wait.Phase != sidecar.HarnessWaitPhaseEnd {
			continue
		}
		count++
		if wait.Holds != holds {
			t.Fatalf("%s held the %s, want the %s", row, wait.Holds, holds)
		}
	}
	return count
}

// The start of row's wait. A consult whose answer is there before the run looks for it shows no wait, so a case that counts
// one holds the answer until this.
func par17WaitStart(row string) func(*sidecar.HarnessEvent) bool {
	return func(event *sidecar.HarnessEvent) bool {
		wait := event.Wait()
		return event.Type == sidecar.HarnessEventWait && wait != nil && wait.Row == row && wait.Phase == sidecar.HarnessWaitPhaseStart
	}
}

// The last meter shown and its mentor line.
func par17Meter(t testing.TB, events *parDeskEvents) (int, uint64) {
	t.Helper()
	for _, event := range slices.Backward(events.seen) {
		var meter sidecar.HarnessTurnMeter
		if event.Type == sidecar.HarnessEventUsage && event.Decode("turnMeter", &meter) {
			return meter.MentorConsults, meter.MentorNanoUsd
		}
	}
	t.Fatal("the run showed no meter")
	return 0, 0
}

// Waits until the run shows that it waits for its held delivery consult. An answer that is there at once is no wait.
func par17DeliveryWait(t testing.TB, events *parDeskEvents) {
	t.Helper()
	events.until(t, "the delivery consult's wait", par17WaitStart("K-92"))
}

// The steers that carry advice, each between markers naming the mentor.
func par17Steers(events *parDeskEvents, advice string) int {
	count := 0
	for _, event := range events.seen {
		message := event.Message()
		if event.Type == sidecar.HarnessEventMessageEnd && message != nil && message.Text() == "[Mentor "+par17Mentor+"]\n"+advice+"\n[/Mentor]" {
			count++
		}
	}
	return count
}

// Steps 1 to 4 and every Holds line in one run, with Sam's phone reading its record afterward. The other cases share the
// laptop: a stuck worker, a delivery consult that never comes, no mentor, and a mentor turned off mid-run.
func runPar17Notes(t *testing.T, stock *parDeskStock) {
	t.Helper()
	closing := openParClose(t, "PAR-17", "the pair's models are the laptop's own, which nothing charges for",
		"Sam's phone rebuilds each signed call of the run to the request its model took")
	executable := parDeskExecutable(t)
	worker, plain, mentor := computetest.ScriptedManifestModel("writer"), computetest.ScriptedManifestModel("plain"), computetest.ScriptedManifestModel("mentor")
	worker.HarnessStrength, worker.Measured, worker.MeasuredOn = sidecar.HarnessStrengthWeak, true, "2026-11-20"
	worker.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: "2026-11-20", StepReviews: sidecar.HarnessSwitchOn}
	withUserBotLocalModels(t, []*sidecar.InferManifestModel{worker, plain, mentor}, func(t testing.TB, ctx context.Context, stack *userBot7Stack) {
		privacy, authorization := stack.world.T3().Net().Capture(), sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, stack.world, privacy, authorization)
		laptop := newPar17Laptop(t, ctx, executable, stack)
		laptopRecord, phoneRecord := prepareUserBotFileRecord(ctx, t, laptop.core), prepareUserBotFileRecord(ctx, t, stack.app.Core())

		laptop.pair(t, ctx, "sam-notes", par17Mentor)
		runPar17Beside(t, ctx, laptop, stock, closing, authorization, laptopRecord, phoneRecord)
		laptop.pair(t, ctx, "sam-stuck", par17Mentor)
		runPar17Stuck(t, ctx, laptop)
		laptop.pair(t, ctx, "sam-late", par17Mentor)
		runPar17Late(t, ctx, laptop)
		runPar17Alone(t, ctx, laptop)
		laptop.pair(t, ctx, "sam-off", par17Mentor)
		runPar17Off(t, ctx, laptop)
		if left := laptop.folders(t); len(left) != 0 {
			t.Fatalf("the closed agents left %d workspaces", len(left))
		}

		stores, err := sidecart3.CaptureStores(stack.world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, capture := range []*sidecartest.PrivacyCapture{privacy, authorization} {
			for _, finding := range capture.Scan() {
				t.Errorf("Sam's private text %s appeared in %s as %s", finding.Needle, finding.Class, finding.Form)
			}
		}
		if objects, keys, rows := stores.Counts(); objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
			t.Fatalf("the privacy captures saw %d objects, %d keys and %d rows: %v", objects, keys, rows, stores.Errors())
		}
		closing.finish(ctx, t)
	}, closing.join)
}

// PAR-17's four steps. The mentor's answers and the worker's next requests are both held, so each review is seen open
// while the step after it is under way.
func runPar17Beside(t testing.TB, ctx context.Context, laptop *par17Laptop, stock *parDeskStock, closing *caseClose, authorization *sidecartest.PrivacyCapture,
	laptopRecord, phoneRecord *sidecar.SidecarRecord) {
	t.Helper()
	agent, workspace := laptop.notesAgent(t, "sam-notes", par17Worker)
	canary := closing.currentCapture().CanaryText("PAR-17 private Monday note")
	authorization.Forbid("Monday note", []byte(canary))
	if err := os.WriteFile(filepath.Join(workspace, "notes", "monday.md"), []byte(par17Notes["monday"]+" "+canary+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	week := "# The week\n"
	for _, day := range par17Days {
		week += "\n- [" + par17Notes[day] + "](" + day + ".md)"
	}
	week += "\n"

	reviews, next := []*computetest.ScriptedStall{}, []*computetest.ScriptedStall{}
	for range 5 {
		reviews = append(reviews, computetest.NewScriptedStall(0))
	}
	for range 4 {
		next = append(next, computetest.NewScriptedStall(0))
	}
	hold := func(turn *computetest.ScriptedTurn, stall *computetest.ScriptedStall) *computetest.ScriptedTurn {
		turn.Stall = stall
		return turn
	}
	write := func(id, path, content string) *computetest.ScriptedToolCall {
		return parDeskCall(t, id, "write", map[string]string{"path": path, "content": content})
	}
	first := len(laptop.stack.model.Calls())
	if err := laptop.stack.model.Script(
		// step 1
		parDeskCalls(&computetest.ScriptedMatch{Model: par17Worker, UserText: par17Goal}, par17Read(t, "monday"), par17Read(t, "tuesday"), par17Read(t, "wednesday"), par17Plan(t, 0)),
		parDeskCalls(par17After("plan-0"), write("plan-file", "plan.yaml", par17PlanFile(false)), par17Plan(t, 1)),
		// step 2, beside the review of step 1
		parDeskCalls(par17After("plan-1"), par17Read(t, "thursday"), par17Read(t, "friday")),
		hold(parDeskCalls(par17After("read-friday"), write("week-draft", "notes/week.md", "# Draft\n")), next[0]),
		parDeskCalls(&computetest.ScriptedMatch{Model: par17Worker, UserText: par17Finding}, parDeskCall(t, "plan-fix", "edit", map[string]any{"path": "plan.yaml",
			"edits": []map[string]string{{"oldText": "  wednesday:", "newText": "  tuesday: call the supplier\n  wednesday:"}}}), par17Plan(t, 2)),
		// steps 3 and 4, and step 5 beside the last review before delivery
		hold(parDeskCalls(par17After("plan-2"), par17Plan(t, 3)), next[1]),
		hold(parDeskCalls(par17After("plan-3"), par17Plan(t, 4)), next[2]),
		hold(parDeskCalls(par17After("plan-4"), par17Plan(t, 5)), next[3]),
		parDeskCalls(par17After("plan-5"), write("week-file", "notes/week.md", week), par17Plan(t, 6)),
		parDeskText(par17After("plan-6"), par17Answer),
		par17Review(par17Finding, reviews[0]), par17Review("PASS", reviews[1]), par17Review("PASS", reviews[2]), par17Review("PASS", reviews[3]), par17Review(par17Grade(), reviews[4]),
	); err != nil {
		t.Fatal(err)
	}
	laptop.report = make(chan struct{})
	events, closeEvents := laptop.watch(t, ctx, agent)
	defer closeEvents()
	if err := laptop.view.Prompt(agent.Id().String(), par17Goal); err != nil {
		t.Fatal(err)
	}

	parDeskAwait(t, ctx, "the review of step 1", reviews[0].Reached())
	parDeskAwait(t, ctx, "step 2's second request", next[0].Reached())
	if worked, asked := laptop.calls(first, par17Worker), laptop.calls(first, par17Mentor); len(worked) != 4 || len(asked) != 1 ||
		!strings.Contains(par17Text(asked[0]), "Draft plan.yaml") || len(asked[0].Request.Tools) != 0 || asked[0].Request.ToolChoice != "none" {
		t.Fatalf("beside the held review the worker made %d calls and the mentor %d, or the mentor held tools", len(worked), len(asked))
	}
	events.until(t, "step 2's reads", par17ToolEnd("read-friday"))
	reviews[0].Release()
	if advice := parDeskAwait(t, ctx, "the mentor's finding", laptop.findings); !strings.Contains(advice, par17Finding) {
		t.Fatalf("the finding read %q", advice)
	}
	next[0].Release()
	var storeBack func() int
	for index := 1; index <= 3; index++ {
		parDeskAwait(t, ctx, fmt.Sprintf("the review of step %d", index+1), reviews[index].Reached())
		parDeskAwait(t, ctx, fmt.Sprintf("the request after step %d", index+1), next[index].Reached())
		if stock.cutsAt(uint64(index-1), 3) {
			// a turn waits for the laptop's own journal and never for the store
			back, err := laptop.stack.world.CutRoute(WorldBlockEvs)
			if err != nil {
				t.Fatal(err)
			}
			storeBack = back
			stock.faults++
		}
		reviews[index].Release()
		next[index].Release()
	}

	ended := map[string]bool{}
	for len(ended) < 2 {
		check := parDeskAwait(t, ctx, "both parse checks beside the held report check", laptop.checks)
		if check.name == "report" {
			t.Fatal("the held report check moved")
		}
		if check.ended {
			ended[check.name] = true
		}
	}
	if !ended["notes/week.md"] || !ended["plan.yaml"] || len(laptop.calls(first, par17Mentor)) != 4 {
		t.Fatalf("the checks %v ended with %d consults made", ended, len(laptop.calls(first, par17Mentor)))
	}
	close(laptop.report)
	parDeskAwait(t, ctx, "the delivery consult", reviews[4].Reached())
	asked := laptop.calls(first, par17Mentor)
	if len(asked) != 5 || !strings.Contains(par17Text(asked[4]), par17Checks) {
		t.Fatalf("the delivery consult was consult %d or lacked the checks' results", len(asked))
	}
	par17DeliveryWait(t, events)
	if slices.ContainsFunc(events.seen, func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentEnd }) {
		t.Fatal("the run ended before its delivery consult")
	}
	reviews[4].Release()
	if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
		t.Fatalf("Sam's run ended as %q: %s", reason, message)
	}
	laptop.report = nil
	par17DrainChecks(laptop)

	if status, detail := par17Outcome(t, events); status != "passed" || detail != par17Checks+", verified 6 criteria against the cited evidence" {
		t.Fatalf("the run's check was %q: %q", status, detail)
	}
	if par17Steers(events, par17Finding) != 1 || laptop.stack.model.Remaining() != 0 {
		t.Fatalf("the finding was steered %d times with %d turns unplayed", par17Steers(events, par17Finding), laptop.stack.model.Remaining())
	}
	if beside, held := par17Waits(t, events, "K-91", sidecar.HarnessWaitHoldsCall), par17Waits(t, events, "K-92", sidecar.HarnessWaitHoldsAgent); beside != 4 || held != 1 {
		t.Fatalf("the run waited on %d reviews beside it and %d at delivery", beside, held)
	}
	if consults, _ := par17Meter(t, events); consults != 5 {
		t.Fatalf("the meter's mentor line counts %d consults", consults)
	}
	for path, want := range map[string]string{"plan.yaml": par17PlanFile(true), "notes/week.md": week} {
		if held, err := os.ReadFile(filepath.Join(workspace, path)); err != nil || string(held) != want {
			t.Fatalf("%s holds %q: %v", path, held, err)
		}
	}

	if storeBack != nil && storeBack() == 0 {
		t.Fatal("nobody asked the store for anything while no route led to it")
	}
	userBot4Flush(ctx, t, laptopRecord)
	closing.parRunShown(t, "laptop", "the agent's run", events.seen, canary, par17Finding, par17Checks, par17Answer)
	closing.Screens().Showed("phone", "the run's history", par17Reread(t, ctx, phoneRecord, laptop, agent.Run().Id(), laptop.stack.model.Calls()[first:]))
	closing.Screens().Says("phone", "the run's history", par17Goal, par17Answer)
	laptop.close(t, agent, workspace)
	t.Log("step 2 worked beside step 1's review, the finding steered once, and the run ended with its delivery consult")
}

// Forgets the checks of a run that has settled.
func par17DrainChecks(laptop *par17Laptop) {
	for {
		select {
		case <-laptop.checks:
		default:
			return
		}
	}
}

// Every word a call sent, for what a model was shown.
func par17Text(call *computetest.ScriptedCall) string {
	var words strings.Builder
	for _, message := range call.Request.Messages {
		words.WriteString(message.Text())
		words.WriteString("\n")
	}
	return words.String()
}

// Matches one tool call's end.
func par17ToolEnd(id string) func(*sidecar.HarnessEvent) bool {
	return func(event *sidecar.HarnessEvent) bool {
		var call string
		return event.Type == sidecar.HarnessEventToolExecutionEnd && event.Decode("toolCallId", &call) && call == id
	}
}

// Sam's phone reads the laptop's signed run, and shows what it returns: each call, the mentor's among them, rebuilt to the
// request its model took.
func par17Reread(t testing.TB, ctx context.Context, phone *sidecar.SidecarRecord, laptop *par17Laptop, runId sidecar.Id, calls []*computetest.ScriptedCall) string {
	t.Helper()
	reader, vaultId := phone.SessionReader(), laptop.stack.vaultId
	view, err := reader.Open(ctx, vaultId, runId)
	if err != nil || len(view.Calls) != len(calls) {
		t.Fatalf("Sam's phone read %d of the run's %d calls: %v", len(view.Calls), len(calls), err)
	}
	sent := map[string]int{}
	for _, call := range calls {
		digest, err := sidecar.SessionRequestSha256Of(call.Request)
		if err != nil {
			t.Fatal(err)
		}
		sent[call.Name+string(digest[:])]++
	}
	for _, call := range view.Calls {
		rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: view, Call: call,
			OtherRun: func(ctx context.Context, parentId sidecar.Id) (*sidecar.SessionRunView, error) {
				return reader.Open(ctx, vaultId, parentId)
			}})
		if err != nil || rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact || call.WriterSidecarId != laptop.core.Identity().SidecarId {
			t.Fatalf("a signed call did not rebuild on Sam's phone: %v", err)
		}
		key := call.Body.GetModel() + string(rebuilt.RequestSha256[:])
		if sent[key] == 0 {
			t.Fatalf("a signed call to %s matches no request it took", call.Body.GetModel())
		}
		sent[key]--
	}
	return sessionRunText(view)
}

// Also: a worker whose model has step reviews off gets a stuck consult beside its next turn when it repeats a failing
// call, the advice as a steer, and the one check at delivery. A finished step asks for nothing.
func runPar17Stuck(t testing.TB, ctx context.Context, laptop *par17Laptop) {
	t.Helper()
	const (
		prompt = "What does Saturday hold?"
		advice = "There is no Saturday note. Say so."
		answer = "The week has no Saturday note."
	)
	agent, workspace := laptop.notesAgent(t, "sam-stuck", par17Plain)
	after := func(id string) *computetest.ScriptedMatch {
		return &computetest.ScriptedMatch{Model: par17Plain, ToolCallId: id}
	}
	saturday := func(try int) *computetest.ScriptedToolCall {
		return parDeskCall(t, fmt.Sprintf("saturday-%d", try), "read", map[string]string{"path": "notes/saturday.md"})
	}
	consult, beside, delivery := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
	held := parDeskCalls(after("read-friday"), par17Read(t, "monday"))
	held.Stall = beside
	first := len(laptop.stack.model.Calls())
	if err := laptop.stack.model.Script(
		parDeskCalls(&computetest.ScriptedMatch{Model: par17Plain, UserText: prompt}, par17Plan(t, 0)),
		parDeskCalls(after("plan-0"), par17Plan(t, 1)),
		parDeskCalls(after("plan-1"), saturday(1)), parDeskCalls(after("saturday-1"), saturday(2)), parDeskCalls(after("saturday-2"), saturday(3)),
		// the next turn, beside the consult
		parDeskCalls(&computetest.ScriptedMatch{Model: par17Plain, UserText: "Repeated calls to read"}, par17Read(t, "friday")),
		held,
		parDeskText(&computetest.ScriptedMatch{Model: par17Plain, UserText: advice}, answer),
		par17Review(advice, consult), par17Review("PASS", delivery),
	); err != nil {
		t.Fatal(err)
	}
	events, closeEvents := laptop.watch(t, ctx, agent)
	defer closeEvents()
	if err := laptop.view.Prompt(agent.Id().String(), prompt); err != nil {
		t.Fatal(err)
	}
	parDeskAwait(t, ctx, "the stuck consult", consult.Reached())
	parDeskAwait(t, ctx, "the turn after the loop", beside.Reached())
	asked := laptop.calls(first, par17Mentor)
	if len(asked) != 1 || !strings.Contains(par17Text(asked[0]), "Repeated calls to read") {
		t.Fatalf("%d consults were made for a finished step and a loop", len(asked))
	}
	events.until(t, "the stuck consult's wait", par17WaitStart("K-91"))
	consult.Release()
	parDeskAwait(t, ctx, "the stuck consult's advice", laptop.findings)
	beside.Release()
	par17DeliveryWait(t, events)
	delivery.Release()
	if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
		t.Fatalf("the stuck run ended as %q: %s", reason, message)
	}
	if par17Steers(events, advice) != 1 || len(laptop.calls(first, par17Mentor)) != 2 || laptop.stack.model.Remaining() != 0 {
		t.Fatalf("the advice was steered %d times after %d consults", par17Steers(events, advice), len(laptop.calls(first, par17Mentor)))
	}
	if beside, held := par17Waits(t, events, "K-91", sidecar.HarnessWaitHoldsCall), par17Waits(t, events, "K-92", sidecar.HarnessWaitHoldsAgent); beside != 1 || held != 1 {
		t.Fatalf("the stuck run waited on %d consults beside it and %d at delivery", beside, held)
	}
	par17DrainChecks(laptop)
	laptop.close(t, agent, workspace)
}

// A worker that writes the plan and reports it.
func par17Short(t testing.TB, model, prompt, answer string) []*computetest.ScriptedTurn {
	t.Helper()
	return []*computetest.ScriptedTurn{
		parDeskCalls(&computetest.ScriptedMatch{Model: model, UserText: prompt},
			parDeskCall(t, "short-plan", "write", map[string]string{"path": "plan.yaml", "content": par17PlanFile(true)})),
		parDeskText(&computetest.ScriptedMatch{Model: model, ToolCallId: "short-plan"}, answer),
	}
}

// Also: the delivery consult's call reaches its limit, so the run ends on its checks alone and its result says the review
// did not come. This worker agrees a first pass, so its consult comes as that pass is checked.
func runPar17Late(t testing.TB, ctx context.Context, laptop *par17Laptop) {
	t.Helper()
	const prompt, answer = "Put the week in plan.yaml.", "Saved plan.yaml."
	agent, workspace := laptop.notesAgent(t, "sam-late", par17Plain)
	limit := computetest.NewScriptedStall(0)
	late := par17Review("PASS", limit)
	late.Text, late.Usage = nil, nil
	late.Fail = &sidecar.InferError{Code: sidecar.InferErrorEngineFailed, Message: "the call reached its limit"}
	plan := func(id string, state sidecar.AgentWorkState) *computetest.ScriptedToolCall {
		return parDeskCall(t, id, sidecar.AgentToolWorkPlan, map[string]any{"goal": prompt, "done": "plan.yaml holds each day.", "first_pass": []string{"days"},
			"deadline": "in an hour", "steps": []map[string]string{{"id": "days", "title": "Write each day", "state": string(state)}}})
	}
	after := func(id string) *computetest.ScriptedMatch {
		return &computetest.ScriptedMatch{Model: par17Plain, ToolCallId: id}
	}
	if err := laptop.stack.model.Script(
		parDeskCalls(&computetest.ScriptedMatch{Model: par17Plain, UserText: prompt}, plan("late-plan", sidecar.AgentWorkDoing)),
		parDeskCalls(after("late-plan"), parDeskCall(t, "late-days", "write", map[string]string{"path": "plan.yaml", "content": par17PlanFile(true)})),
		parDeskCalls(after("late-days"), plan("late-done", sidecar.AgentWorkDone)), late,
		parDeskText(&computetest.ScriptedMatch{Model: par17Plain, UserText: "First pass ready"}, answer),
	); err != nil {
		t.Fatal(err)
	}
	events, closeEvents := laptop.watch(t, ctx, agent)
	defer closeEvents()
	if err := laptop.view.Prompt(agent.Id().String(), prompt); err != nil {
		t.Fatal(err)
	}
	parDeskAwait(t, ctx, "the delivery consult", limit.Reached())
	limit.Release()
	if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
		t.Fatalf("the run without its review ended as %q: %s", reason, message)
	}
	if status, detail := par17Outcome(t, events); status != "passed" || detail != "confirmed plan.yaml, files parse (plan.yaml). "+par17Missing {
		t.Fatalf("the run without its review was checked %q: %q", status, detail)
	}
	par17DrainChecks(laptop)
	laptop.close(t, agent, workspace)
}

// Also: with no mentor paired the run Sam starts in a terminal ends at its checks.
func runPar17Alone(t testing.TB, ctx context.Context, laptop *par17Laptop) {
	t.Helper()
	const prompt, answer = "List the week for me.", "Saved plan.yaml."
	agent, workspace := laptop.notesAgent(t, "sam-alone", par17Worker)
	first := len(laptop.stack.model.Calls())
	if err := laptop.stack.model.Script(par17Short(t, par17Worker, prompt, answer)...); err != nil {
		t.Fatal(err)
	}
	events, closeEvents := laptop.watch(t, ctx, agent)
	defer closeEvents()
	runUserBotFileTerminal(ctx, t, laptop.cli, "sam-alone", prompt, answer)
	if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
		t.Fatalf("the unpaired run ended as %q: %s", reason, message)
	}
	status, detail := par17Outcome(t, events)
	if status != "passed" || detail != "confirmed plan.yaml, files parse (plan.yaml)" || len(laptop.calls(first, par17Mentor)) != 0 {
		t.Fatalf("the unpaired run was checked %q: %q, with %d consults", status, detail, len(laptop.calls(first, par17Mentor)))
	}
	par17DrainChecks(laptop)
	laptop.close(t, agent, workspace)
}

// Also: Sam turns the mentor off on the agent's card while it reviews a step, and later in a terminal while the run waits
// for its delivery consult. From each moment nothing waits for it.
func runPar17Off(t testing.TB, ctx context.Context, laptop *par17Laptop) {
	t.Helper()
	const prompt, again, answer = "Start on the week.", "Finish the week.", "The week is ready."
	agent, workspace := laptop.notesAgent(t, "sam-off", par17Worker)
	review, delivery, next := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
	held := parDeskCalls(par17After("plan-1"), par17Plan(t, 2))
	held.Stall = next
	first := len(laptop.stack.model.Calls())
	if err := laptop.stack.model.Script(
		parDeskCalls(&computetest.ScriptedMatch{Model: par17Worker, UserText: prompt}, par17Plan(t, 0)),
		parDeskCalls(par17After("plan-0"), par17Plan(t, 1)), held, parDeskText(par17After("plan-2"), answer),
		par17Review("Never delivered.", review),
	); err != nil {
		t.Fatal(err)
	}
	events, closeEvents := laptop.watch(t, ctx, agent)
	defer closeEvents()
	if err := laptop.view.Prompt(agent.Id().String(), prompt); err != nil {
		t.Fatal(err)
	}
	parDeskAwait(t, ctx, "the review of step 1", review.Reached())
	parDeskAwait(t, ctx, "step 2's request", next.Reached())
	if err := laptop.view.SetMentor("sam-off", "none", false, true); err != nil {
		t.Fatal(err)
	}
	next.Release()
	if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
		t.Fatalf("the run ended as %q after its mentor was turned off: %s", reason, message)
	}
	_, detail := par17Outcome(t, events)
	asked := laptop.calls(first, par17Mentor)
	if len(asked) != 1 || asked[0].Err == nil || strings.Contains(detail, par17Missing) || par17Waits(t, events, "K-92", sidecar.HarnessWaitHoldsAgent) != 0 {
		t.Fatalf("after the switch the run made %d consults and its check read %q", len(asked), detail)
	}

	laptop.pair(t, ctx, "sam-off", par17Mentor)
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if err := laptop.stack.model.Script(parDeskText(&computetest.ScriptedMatch{Model: par17Worker, UserText: again}, answer), par17Review("Never delivered.", delivery)); err != nil {
		t.Fatal(err)
	}
	events.seen = nil
	if err := laptop.view.Prompt(agent.Id().String(), again); err != nil {
		t.Fatal(err)
	}
	parDeskAwait(t, ctx, "the delivery consult after the switch back", delivery.Reached())
	laptop.pair(t, ctx, "sam-off", "none")
	if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
		t.Fatalf("the run held by its delivery consult ended as %q once the mentor was off: %s", reason, message)
	}
	if _, detail := par17Outcome(t, events); strings.Contains(detail, par17Missing) || laptop.stack.model.Remaining() != 0 {
		t.Fatalf("a mentor turned off reads as a missing review: %q", detail)
	}
	par17DrainChecks(laptop)
	laptop.close(t, agent, workspace)
}
