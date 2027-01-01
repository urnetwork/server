//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-28's two runs: a repository on build1, whose checkpoints are commits, and
// a note on Dana's laptop, whose checkpoints are snapshots on EVS.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The nine routes of Dana's handler. The tests call the first six.
var due28Routes = []string{"Login", "Logout", "Session", "Refresh", "Revoke", "Profile", "About", "Contact", "Terms"}

// The handler with each route answering what answers says, or its first value.
func due28Handler(secret string, answers map[string]string) string {
	var code strings.Builder
	code.WriteString("package handler\n\n// " + secret + "\n")
	for _, route := range due28Routes {
		answer := answers[route]
		if answer == "" {
			answer = "500"
		}
		code.WriteString("\nfunc " + route + "(name string) string {\n\treturn \"" + answer + "\"\n}\n")
	}
	return code.String()
}

// The tests done names, and the ones beside them.
func due28Tests() string {
	var code strings.Builder
	code.WriteString("package handler\n\nimport \"testing\"\n")
	for _, route := range due28Routes[:6] {
		code.WriteString("\nfunc Test" + route + "(t *testing.T) {\n\tif answer := " + route + "(\"dana\"); answer != \"200\" {\n\t\tt.Errorf(\"" + route + " answered %s, want 200\", answer)\n\t}\n}\n")
	}
	return code.String()
}

// The first green run is the checkpoint. Pruning, a refactor and a change that
// reaches too far each start from the last one, and the last checked state is
// the delivery whatever was tried after it.
func checkDue28Slices(ctx context.Context, t testing.TB, build *due27Build, stock *due26StockRun, secret string) {
	t.Helper()
	const done = "TestLogin and TestLogout pass"
	prompt := "Make the handler's tests pass by 3:40 pm, then prune and tidy it. The order is " + due26Secret(build.closing, "handler prompt") + "."
	step := due27Step{id: "handler", title: "Fix the handler", state: "doing", makes: []string{"handler.go"}, estimate: 8}
	finished := step
	finished.state = "done"
	later := []due27Step{
		{id: "prune", title: "Prune the change", state: "todo", later: true, makes: []string{"handler.go"}, estimate: 1},
		{id: "tidy", title: "Tidy the handler", state: "todo", later: true, makes: []string{"handler.go"}, estimate: 1},
		{id: "pages", title: "Tidy the pages", state: "todo", later: true, makes: []string{"handler.go"}, estimate: 1},
	}
	plan := func(first due27Step) map[string]any {
		return due27Plan(done, 8, "3:40 pm", append([]due27Step{first}, later...)...)
	}
	answers := map[string]string{"About": "about us", "Contact": "contact us", "Terms": "our terms"}
	for _, route := range due28Routes[:5] {
		answers[route] = "200"
	}
	answers["Profile"] = "404"
	partial := due28Handler(secret, answers)
	answers["Profile"] = "200"
	green := due28Handler(secret, answers)
	for _, route := range due28Routes[6:] {
		delete(answers, route)
	}
	pruned := due28Handler(secret, answers)
	const plain, named = "func Login(name string) string {\n\treturn \"200\"\n", "func Login(name string) string {\n\tanswer := \"200\"\n\treturn answer\n"
	tidy := strings.Replace(pruned, plain, named, 1)
	reach := strings.Replace(tidy, "func About(name string) string {\n\treturn \"500\"\n", "func About(name string) string {\n\tanswer := \"500\"\n\treturn answer\n", 1)

	doneStall, pagesStall := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
	defer doneStall.Release()
	defer pagesStall.Release()
	turns := []due26Turn{
		{holds: []string{prompt}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "slice-plan", sidecar.AgentToolWorkPlan, plan(step))}},
		{holds: []string{"slice-plan:"}, turn: &computetest.ScriptedTurn{ToolCalls: due27Write(t, "slice-partial", due27Test, [2]string{"handler.go", partial})}},
		{holds: []string{"slice-partial:"}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "slice-done", sidecar.AgentToolWorkPlan, plan(finished))}},
		{holds: []string{"slice-done:"}, turn: &computetest.ScriptedTurn{Stall: doneStall, ToolCalls: due27Write(t, "slice-green", due27Test, [2]string{"handler.go", green})}},
		// Past the first pass its files are later work's alone.
		{holds: []string{"slice-green:"}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "slice-stray", "write", map[string]any{"path": "handler.go", "content": partial})}},
		{holds: []string{"slice-stray:"}, turn: &computetest.ScriptedTurn{Text: []string{"The handler is fixed."}}},
		{holds: []string{"Work on just this agreed later item", "Tidy the handler"}, turn: &computetest.ScriptedTurn{ToolCalls: due27Edit(t, "slice-tidy", "handler.go", plain, named)}},
		{holds: []string{"slice-tidy:"}, turn: &computetest.ScriptedTurn{Text: []string{"The handler is tidy."}}},
		{holds: []string{"Work on just this agreed later item", "Tidy the pages"}, turn: &computetest.ScriptedTurn{Stall: pagesStall, ToolCalls: due27Write(t, "slice-pages", due27Test, [2]string{"handler.go", reach})}},
		{holds: []string{"slice-pages:"}, turn: &computetest.ScriptedTurn{Text: []string{"The pages are tidy."}}},
	}
	first := len(build.model.Calls())
	scriptDue26(t, build.model, due27Model, turns...)
	run := build.open(ctx, t, "handler-fixer")
	terminal := run.attach(ctx, t)
	terminal.enter(t, prompt)

	if output, code := run.awaitBash(ctx, t, "slice-partial"); code == 0 || !strings.Contains(output, "Profile answered 404, want 200") || strings.Count(output, "--- PASS: ") != 5 {
		t.Fatalf("the unfinished handler passed its tests: %s", output)
	}
	waitUserBot5Stall(ctx, t, doneStall, "the turn after the unfinished handler")
	run.requireUndelivered(t, "with one route still failing")
	doneStall.Release()
	if output, code := run.awaitBash(ctx, t, "slice-green"); code != 0 {
		t.Fatalf("the handler fails its tests: %s", output)
	}
	if text := run.awaitRefusal(ctx, t, "slice-stray"); !strings.Contains(text, "take the next later item before editing it") {
		t.Fatalf("a change outside later work was refused as %q", text)
	}
	// Two later items come before the last one. Pruning runs the checks for each of nine changes, so their time is the
	// machine's: each is read as it ends, and the pause's own bound holds only the turn that follows them.
	for _, item := range []string{"the pruned handler", "the tidied handler"} {
		var result sidecar.HarnessPassResult
		event := run.await(ctx, t, item, func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventLaterStep })
		if !event.Decode("later_step", &result) || result.Stage != "kept" {
			t.Fatalf("%s ended as %+v", item, result)
		}
	}
	waitUserBot5Stall(ctx, t, pagesStall, "the turn on the last later item")
	stock.moment(ctx, t, build.world, build.vault, userBot5VaultPath)
	pagesStall.Release()

	results := run.settle(ctx, t)
	checkDue26Calls(t, build.model.Calls()[first:], turns)
	stages := []string{}
	for _, result := range results {
		stages = append(stages, result.Stage)
	}
	if !slices.Equal(stages, []string{"delivered", "kept", "kept", "tried, not kept"}) {
		t.Fatalf("the run ended as %+v", results)
	}
	// The checkpoint is the green run itself, before the model's next call.
	at := slices.IndexFunc(run.seen, func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventFirstPass })
	if ended, next := run.indexOf(t, sidecar.HarnessEventToolExecutionEnd, "slice-green"), run.indexOf(t, sidecar.HarnessEventToolExecutionStart, "slice-stray"); at < ended || next < at {
		t.Fatalf("green at event %d, the first pass at %d and the next call at %d", ended, at, next)
	}
	if want := "3 of 9 changes reverted, 6 restored, the checks passing after each"; results[1].Detail != want {
		t.Fatalf("pruning ended as %q, wanted %q", results[1].Detail, want)
	}
	if !strings.Contains(results[3].Detail, "Offer this change separately") {
		t.Fatalf("the change past the checks ended as %q", results[3].Detail)
	}
	if hunks := strings.Count("\n"+build.urGit(ctx, t, "diff", "-U0", "main", results[0].Branch), "\n@@ "); hunks != 9 {
		t.Fatalf("the first pass changed %d hunks", hunks)
	}
	for i, want := range []string{green, pruned, tidy, reach} {
		if held := build.urGit(ctx, t, "show", results[i].Branch+":handler.go"); held != want {
			t.Fatalf("%s holds %q", results[i].Branch, held)
		}
	}
	// Each kept step is a commit on the last, and the tried one is on none of them.
	parent := build.main
	for i, result := range results[:3] {
		held := strings.Fields(build.urGit(ctx, t, "log", "-n", "2", "--format=%H", result.Branch))
		if i > 0 && (len(held) != 2 || held[1] != parent) {
			t.Fatalf("%s does not follow the last checkpoint: %v", result.Branch, held)
		}
		parent = held[0]
	}
	if results[3].Branch == results[2].Branch || !strings.Contains(results[3].Branch, "/tried/") {
		t.Fatalf("the tried change is on %s", results[3].Branch)
	}
	if card := run.card(t); card.Clock.LaterKept != 2 || !card.Clock.FirstReady.Equal(results[0].At) {
		t.Fatalf("the card counts %d kept, first ready %s", card.Clock.LaterKept, card.Clock.FirstReady)
	}
	for _, text := range []string{"First pass ready at", "Later item 1 · kept", "Later item 2 · kept", "Later item 3 · tried, not kept"} {
		terminal.awaitText(ctx, t, text)
	}
	terminal.quit(ctx, t)
	due26Showed(build.closing, due26Laptop, due26TerminalView, terminal.text(), "Later item 3 · tried, not kept")
	run.show(t, build.closing, due26Laptop, prompt, "take the next later item before editing it", "tried, not kept")
	build.requireClean(t)
}

// Where one tool call's event stands among those the run showed.
func (self *due26Run) indexOf(t testing.TB, kind sidecar.HarnessEventType, callId string) int {
	t.Helper()
	index := slices.IndexFunc(self.seen, func(event *sidecar.HarnessEvent) bool {
		var id string
		return event.Type == kind && event.Decode("toolCallId", &id) && id == callId
	})
	if index < 0 {
		t.Fatalf("the run never showed %s of %s", kind, callId)
	}
	return index
}

// Outside a repository each checkpoint is a snapshot, on EVS, of what the plan
// says the step makes, read back here from the run's own signed session.
func checkDue28Snapshot(ctx context.Context, t testing.TB, build *due27Build) {
	t.Helper()
	prompt := "Write down the date by 3:40 pm, then add the place. The order is " + due26Secret(build.closing, "note prompt") + "."
	where := due26Secret(build.closing, "note place")
	date, place := `{"date":"Friday"}`, `{"date":"Friday","place":"`+where+`"}`
	step := due27Step{id: "date", title: "Write the date", state: "doing", makes: []string{"note.json"}, estimate: 4}
	finished := step
	finished.state = "done"
	later := due27Step{id: "place", title: "Add the place", state: "todo", later: true, makes: []string{"note.json"}, estimate: 1}
	plan := func(first due27Step) map[string]any { return due27Plan("The note parses", 4, "3:40 pm", first, later) }
	turns := []due26Turn{
		{holds: []string{prompt}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "note-plan", sidecar.AgentToolWorkPlan, plan(step))}},
		{holds: []string{"note-plan:"}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "note-date", "write", map[string]any{"path": "note.json", "content": date})}},
		{holds: []string{"note-date:"}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "note-done", sidecar.AgentToolWorkPlan, plan(finished))}},
		{holds: []string{"note-done:"}, turn: &computetest.ScriptedTurn{Text: []string{"The date is down."}}},
		{holds: []string{"Work on just this agreed later item", "Add the place"}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "note-place", "write", map[string]any{"path": "note.json", "content": place})}},
		{holds: []string{"note-place:"}, turn: &computetest.ScriptedTurn{Text: []string{"The place is down."}}},
	}
	first := len(build.model.Calls())
	scriptDue26(t, build.model, due27Model, turns...)
	desk := build.due26Desk
	id, err := desk.view.NewAgent(`{"name":"note-keeper","model":"` + due27Model + `"}`)
	if err != nil {
		t.Fatalf("open the agent in the laptop's app: %v", err)
	}
	agent := userBotFileAgent(t, build.laptop.Sidecar(), id)
	userVariantCleanup(t, func() { agent.Close() })
	events, stop := watchUserBotFileEvents(ctx, desk.view)
	userVariantCleanup(t, stop)
	run := &due26Run{home: &due26Home{due26Desk: desk}, agent: agent, id: id, run: agent.Run().Id().String(), events: events}
	if err := desk.view.Prompt(id, prompt); err != nil {
		t.Fatal(err)
	}
	run.await(ctx, t, "the settled run", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentSettled })
	checkDue26Calls(t, build.model.Calls()[first:], turns)
	results := due27Results(run.seen)
	if len(results) != 2 || results[0].Stage != "delivered" || results[1].Stage != "kept" {
		t.Fatalf("the note ended as %+v", results)
	}
	run.show(t, build.closing, due26Laptop, prompt, where, "The place is down.")

	writer, err := build.laptop.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := flushCaseRecord(ctx, writer); err != nil {
		t.Fatal(err)
	}
	lines, _ := userProgramPi(ctx, t, writer, agent.Run().Id())
	snapshots := map[string]map[string][]byte{}
	for _, line := range lines[1:] {
		var entry struct {
			Id   string `json:"id"`
			Type string `json:"customType"`
			Data struct {
				Files map[string][]byte `json:"files"`
			} `json:"data"`
		}
		if json.Unmarshal(line, &entry) == nil && entry.Type == "ur_checked_outputs" {
			snapshots[entry.Id] = entry.Data.Files
		}
	}
	for i, want := range []string{date, place} {
		if files := snapshots[results[i].Checkpoint]; len(files) != 1 || string(files["note.json"]) != want {
			t.Fatalf("the snapshot of result %s holds %d files, %q", strconv.Itoa(i), len(files), files["note.json"])
		}
	}
}
