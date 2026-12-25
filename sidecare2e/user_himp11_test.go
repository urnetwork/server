//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HIMP-11: a file in the wrong shape fails its check, goes back to the agent once, and passes once it has the shape
// Dana asked for. Her laptop has a scripted worker and a stronger scripted mentor, which is the judge where it is
// paired (DESIGN-COMPUTE §31.11). Her phone reads the signed run afterward.
package sidecare2e

import (
	"context"
	"encoding/json"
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

const (
	himp11Task     = "Make `vendors.csv` from `vendors.md`: columns name, plan, price, in that order."
	himp11Research = "Read vendors.md and tell me in three bullet points what we pay for."
	himp11Answer   = "Wrote vendors.csv."
	// said beside a call, so it is in the conversation and nowhere else
	himp11Aside = "The renewal months may be handy, so they get a column of their own."
	// what a judge writes of a file with a column too many
	himp11Shape     = "columns name, plan and price, in that order, prices as numbers"
	himp11Wrong     = himp11Shape + ": an extra column, notes; plan and price out of order"
	himp11WrongHead = "name,price,plan,notes"
	himp11RightHead = "name,plan,price"
	himp11Bullets   = "three bullet points: the answer is a table"
	himp11Checked   = "confirmed vendors.csv, verified 6 criteria against the cited evidence"
	// what every judge is told of the order of its criteria
	himp11Order = "Cover every category in this order: delivery, shape, faithfulness, consistency, usability, finish."
)

// The grade of a result, its criteria in the order the judge is given, each quoting the text it was judged on. wrong is
// the shape's criterion where the shape fails, and empty where it holds.
func himp11Grade(t testing.TB, wrong, shape, source string) string {
	t.Helper()
	rows := []map[string]any{}
	for _, row := range []struct{ category, criterion, evidence string }{
		{category: "delivery", criterion: "the result was delivered", evidence: shape},
		{category: "shape", criterion: himp11Shape, evidence: shape},
		{category: "faithfulness", criterion: "each vendor, plan and price is the one in vendors.md", evidence: source},
		{category: "consistency", criterion: "each vendor has one plan and one price", evidence: shape},
		{category: "usability", criterion: "it can be read as it was asked for", evidence: shape},
		{category: "finish", criterion: "nothing is misspelled", evidence: shape},
	} {
		met := true
		if row.category == "shape" && wrong != "" {
			row.criterion, met = wrong, false
		}
		rows = append(rows, map[string]any{"category": row.category, "criterion": row.criterion, "met": met, "evidence": row.evidence})
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// Dana's laptop and what vendors.md says.
type himp11Laptop struct {
	*par17Laptop
	source  string
	vendor  string
	closing *caseClose
}

// One line of vendors.md that no file or answer repeats, so whoever holds it read the source.
func (self *himp11Laptop) sourceLine() string {
	return self.vendor + ": the Basic plan at 12 a month, renews in May"
}

// Opens an agent with read and write whose workspace holds vendors.md, on the plain worker and with the mentor named.
func (self *himp11Laptop) open(t testing.TB, name, mentor string) (sidecar.HarnessAgent, string) {
	t.Helper()
	spec := map[string]any{"name": name, "model": par17Plain, "tools": []string{"read", "write", sidecar.AgentToolWorkPlan}}
	if mentor != "" {
		spec["mentor"] = mentor
	}
	agent, workspace := self.agent(t, spec)
	if err := os.WriteFile(filepath.Join(workspace, "vendors.md"), []byte(self.source), 0o600); err != nil {
		t.Fatal(err)
	}
	return agent, workspace
}

// The CSV as Dana asked for it, and as the worker first writes it.
func (self *himp11Laptop) right() string {
	return himp11RightHead + "\n" + self.vendor + ",Basic,12\nOrchard Mail,Team,30\n"
}

// The worker's first file: a column nobody asked for, and price before plan.
func (self *himp11Laptop) wrong() string {
	return himp11WrongHead + "\n" + self.vendor + ",12,Basic,renews in May\nOrchard Mail,30,Team,renews in June\n"
}

// The worker's plan, which it files before its first write (§35.6), its read, and its first file.
func (self *himp11Laptop) firstFile(t testing.TB, id string) []*computetest.ScriptedTurn {
	t.Helper()
	after := func(call string) *computetest.ScriptedMatch {
		return &computetest.ScriptedMatch{Model: par17Plain, ToolCallId: call + id}
	}
	write := parDeskCalls(after("read"), parDeskCall(t, "wrong"+id, "write", map[string]string{"path": "vendors.csv", "content": self.wrong()}))
	write.Text = []string{himp11Aside}
	return []*computetest.ScriptedTurn{
		parDeskCalls(&computetest.ScriptedMatch{Model: par17Plain, UserText: himp11Task}, userParPlan(t, "plan"+id, himp11Task)),
		parDeskCalls(after("plan"), parDeskCall(t, "read"+id, "read", map[string]string{"path": "vendors.md"})),
		write,
		parDeskText(after("wrong"), himp11Answer),
	}
}

// The calls that graded, among those a run made.
func himp11Graders(calls []*computetest.ScriptedCall) []*computetest.ScriptedCall {
	return slices.DeleteFunc(slices.Clone(calls), func(call *computetest.ScriptedCall) bool {
		return !strings.Contains(par17Text(call), irevRubricPrompt)
	})
}

// Holds one grader's request to what a judge may read: the file as it stands and its source, in a fixed order of
// criteria, with no tool and nothing of the conversation.
func checkHimp11Judge(t testing.TB, what string, call *computetest.ScriptedCall, model string, holds, lacks []string) {
	t.Helper()
	read := par17Text(call)
	if call.Name != model || len(call.Request.Tools) != 0 || call.Request.ToolChoice != "none" {
		t.Errorf("%s ran on %s with %d tools, want %s with none", what, call.Name, len(call.Request.Tools), model)
	}
	for _, text := range append([]string{himp11Order}, holds...) {
		if !strings.Contains(read, text) {
			t.Errorf("%s did not read %q", what, text)
		}
	}
	for _, text := range lacks {
		if strings.Contains(read, text) {
			t.Errorf("%s read %q", what, text)
		}
	}
	for _, message := range call.Request.Messages {
		if message.Role == sidecar.InferRoleAssistant || message.Role == sidecar.InferRoleTool {
			t.Errorf("%s read the transcript: a message from the %s", what, message.Role)
		}
	}
}

// How often the run was sent back to its agent, and the evidence it was sent back with.
func himp11Returns(events *parDeskEvents) (int, string) {
	count, evidence := 0, ""
	for _, event := range events.seen {
		message := event.Message()
		if event.Type == sidecar.HarnessEventMessageEnd && message != nil && strings.HasPrefix(message.Text(), "Check failed. Repair the result") {
			count, evidence = count+1, message.Text()
		}
	}
	return count, evidence
}

// Steps 1 to 3 with the mentor paired as the judge, prompted from the desktop app.
func runHimp11Paired(t testing.TB, ctx context.Context, laptop *himp11Laptop, stock *parDeskStock, laptopRecord, phoneRecord *sidecar.SidecarRecord) {
	t.Helper()
	const advice = "Drop the notes column and put plan before price."
	agent, workspace := laptop.open(t, "dana-vendors", par17Mentor)
	consult, again := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
	defer consult.Release()
	defer again.Release()
	rewrite := parDeskCalls(&computetest.ScriptedMatch{Model: par17Plain, UserText: "Check failed. Repair the result"},
		parDeskCall(t, "right", "write", map[string]string{"path": "vendors.csv", "content": laptop.right()}))
	rewrite.Stall = again
	stuck := parDeskText(&computetest.ScriptedMatch{Model: par17Mentor, UserText: "Check failed. Repair the result"}, advice)
	stuck.Stall = consult
	grade := func(wrong, head string) *computetest.ScriptedTurn {
		return parDeskText(&computetest.ScriptedMatch{Model: par17Mentor, UserText: irevRubricPrompt}, himp11Grade(t, wrong, head, laptop.vendor))
	}
	first := len(laptop.stack.model.Calls())
	if err := laptop.stack.model.Script(append(laptop.firstFile(t, ""), grade(himp11Wrong, himp11WrongHead), stuck, rewrite,
		// the advice may have joined the conversation behind the file
		parDeskText(&computetest.ScriptedMatch{Model: par17Plain, AfterToolCallId: "right"}, himp11Answer), grade("", himp11RightHead))...); err != nil {
		t.Fatal(err)
	}
	events, closeEvents := laptop.watch(t, ctx, agent)
	defer closeEvents()
	if err := laptop.view.Prompt(agent.Id().String(), himp11Task); err != nil {
		t.Fatal(err)
	}

	// step 2: the failed check is back with the agent, and its mentor is asked beside it
	parDeskAwait(t, ctx, "the agent's second try", again.Reached())
	parDeskAwait(t, ctx, "the mentor's advice on the failed check", consult.Reached())
	if held, err := os.ReadFile(filepath.Join(workspace, "vendors.csv")); err != nil || string(held) != laptop.wrong() {
		t.Fatalf("the check read another file than the agent's first: %q, %v", held, err)
	}
	evs := laptop.stack.world.Block(WorldBlockEvs)
	runs := evs.RunCount()
	if stock.cutsAt(0, 1) {
		// a run in progress waits for the laptop's own journal and never for the store
		if err := laptop.stack.world.Stop(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		stock.faults++
	}
	consult.Release()
	if found := parDeskAwait(t, ctx, "the mentor's advice", laptop.findings); !strings.Contains(found, advice) {
		t.Fatalf("the mentor advised %q", found)
	}
	again.Release()
	if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
		t.Fatalf("Dana's run ended as %q: %s", reason, message)
	}
	par17DrainChecks(laptop.par17Laptop)

	// step 1, and the judge's reading each time
	calls := laptop.stack.model.Calls()[first:]
	graders := himp11Graders(calls)
	if len(graders) != 2 || laptop.stack.model.Remaining() != 0 {
		t.Fatalf("the result was judged %d times with %d turns unplayed, want 2 and none", len(graders), laptop.stack.model.Remaining())
	}
	checkHimp11Judge(t, "the first judge", graders[0], par17Mentor, []string{himp11Task, laptop.sourceLine(), laptop.wrong(), himp11Answer}, []string{himp11Aside, laptop.right()})
	checkHimp11Judge(t, "the second judge", graders[1], par17Mentor, []string{himp11Task, laptop.sourceLine(), laptop.right(), himp11Answer},
		[]string{himp11Aside, laptop.wrong(), himp11WrongHead, advice})
	// step 2: once, for the shape alone
	returned, evidence := himp11Returns(events)
	if returned != 1 || !strings.Contains(evidence, "shape: "+himp11Wrong) || strings.Contains(evidence, "delivery:") || strings.Contains(evidence, "faithfulness:") {
		t.Errorf("the result went back %d times, last with %q", returned, evidence)
	}
	// step 3: the file is right and the run says what was checked
	if held, err := os.ReadFile(filepath.Join(workspace, "vendors.csv")); err != nil || string(held) != laptop.right() {
		t.Errorf("vendors.csv holds %q: %v", held, err)
	}
	if status, detail := par17Outcome(t, events); status != "passed" || detail != himp11Checked {
		t.Errorf("the run's check was %q: %q, want passed: %q", status, detail, himp11Checked)
	}
	// both grades and the advice between them are the mentor's, on its own line of the meter
	if consults, _ := par17Meter(t, events); consults != 3 {
		t.Errorf("the meter's mentor line counts %d consults, want 3", consults)
	}

	if _, up := evs.Status(); !up {
		if err := laptop.stack.world.Start(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		if evs.RunCount() != runs+1 {
			t.Fatal("the store did not come back exactly once")
		}
	}
	userBot4Flush(ctx, t, laptopRecord)
	laptop.closing.parRunShown(t, "laptop", "the paired run", events.seen, laptop.vendor, himp11Wrong, himp11Answer, himp11Checked)
	laptop.closing.Screens().Showed("phone", "the run's history", par17Reread(t, ctx, phoneRecord, laptop.par17Laptop, agent.Run().Id(), calls))
	laptop.closing.Screens().Says("phone", "the run's history", himp11Task, himp11Answer)
	laptop.close(t, agent, workspace)
}

// Holds: with no mentor paired the run's own model judges. Dana types this one in a terminal, which says what was checked.
func runHimp11Alone(t testing.TB, ctx context.Context, laptop *himp11Laptop) {
	t.Helper()
	const name = "dana-alone"
	agent, workspace := laptop.open(t, name, "")
	grade := func(wrong, head string) *computetest.ScriptedTurn {
		return parDeskText(&computetest.ScriptedMatch{Model: par17Plain, UserText: irevRubricPrompt}, himp11Grade(t, wrong, head, laptop.vendor))
	}
	first := len(laptop.stack.model.Calls())
	if err := laptop.stack.model.Script(append(laptop.firstFile(t, "-alone"), grade(himp11Wrong, himp11WrongHead),
		parDeskCalls(&computetest.ScriptedMatch{Model: par17Plain, UserText: "Check failed. Repair the result"},
			parDeskCall(t, "right-alone", "write", map[string]string{"path": "vendors.csv", "content": laptop.right()})),
		parDeskText(&computetest.ScriptedMatch{Model: par17Plain, ToolCallId: "right-alone"}, himp11Answer), grade("", himp11RightHead))...); err != nil {
		t.Fatal(err)
	}
	events, closeEvents := laptop.watch(t, ctx, agent)
	defer closeEvents()
	output, err := userBotFileTerminalUntil(ctx, laptop.cli, name, himp11Task, func(output string) bool {
		return strings.Contains(output, "Checked: ") || strings.Contains(output, "Not checked: ")
	})
	if err != nil || !strings.Contains(output, "Checked: "+himp11Checked) {
		t.Errorf("the terminal did not say what was checked: %v\n%s", err, output)
	}
	if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
		t.Fatalf("the unpaired run ended as %q: %s", reason, message)
	}
	par17DrainChecks(laptop.par17Laptop)
	graders := himp11Graders(laptop.stack.model.Calls()[first:])
	if len(graders) != 2 || len(laptop.calls(first, par17Mentor)) != 0 || laptop.stack.model.Remaining() != 0 {
		t.Fatalf("the unpaired run was judged %d times, %d of its calls the mentor's, with %d turns unplayed", len(graders),
			len(laptop.calls(first, par17Mentor)), laptop.stack.model.Remaining())
	}
	checkHimp11Judge(t, "the run's own model", graders[0], par17Plain, []string{laptop.sourceLine(), laptop.wrong()}, []string{himp11Aside})
	checkHimp11Judge(t, "the run's own model, again,", graders[1], par17Plain, []string{laptop.sourceLine(), laptop.right()}, []string{himp11Aside, laptop.wrong()})
	if returned, evidence := himp11Returns(events); returned != 1 || !strings.Contains(evidence, "shape: "+himp11Wrong) {
		t.Errorf("the unpaired result went back %d times, last with %q", returned, evidence)
	}
	if status, detail := par17Outcome(t, events); status != "passed" || detail != himp11Checked {
		t.Errorf("the unpaired run was checked %q: %q", status, detail)
	}
	laptop.closing.Screens().Showed("laptop", "ur harness", output)
	laptop.closing.Screens().Says("laptop", "ur harness", "Checked: "+himp11Checked)
	laptop.close(t, agent, workspace)
}

// Also: a research task that asks for three bullet points and gets a table fails on the shape, though each fact in the
// table is right.
func runHimp11Bullets(t testing.TB, ctx context.Context, laptop *himp11Laptop) {
	t.Helper()
	agent, workspace := laptop.open(t, "dana-research", "")
	table := "| Vendor | Plan | Price |\n|---|---|---|\n| " + laptop.vendor + " | Basic | 12 |\n| Orchard Mail | Team | 30 |"
	bullets := "- " + laptop.vendor + ": Basic, 12 a month\n- Orchard Mail: Team, 30 a month\n- Together: 42 a month"
	grade := func(wrong, quote string) *computetest.ScriptedTurn {
		return parDeskText(&computetest.ScriptedMatch{Model: par17Plain, UserText: irevRubricPrompt}, himp11Grade(t, wrong, quote, laptop.vendor))
	}
	first := len(laptop.stack.model.Calls())
	if err := laptop.stack.model.Script(
		parDeskCalls(&computetest.ScriptedMatch{Model: par17Plain, UserText: himp11Research}, parDeskCall(t, "facts", "read", map[string]string{"path": "vendors.md"})),
		parDeskText(&computetest.ScriptedMatch{Model: par17Plain, ToolCallId: "facts"}, table),
		grade(himp11Bullets, "| Vendor | Plan | Price |"),
		parDeskText(&computetest.ScriptedMatch{Model: par17Plain, UserText: "Check failed. Repair the result"}, bullets),
		grade("", "- Orchard Mail: Team"),
	); err != nil {
		t.Fatal(err)
	}
	events, closeEvents := laptop.watch(t, ctx, agent)
	defer closeEvents()
	if err := laptop.view.Prompt(agent.Id().String(), himp11Research); err != nil {
		t.Fatal(err)
	}
	if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
		t.Fatalf("the research run ended as %q: %s", reason, message)
	}
	par17DrainChecks(laptop.par17Laptop)
	graders := himp11Graders(laptop.stack.model.Calls()[first:])
	if len(graders) != 2 || laptop.stack.model.Remaining() != 0 {
		t.Fatalf("the research was judged %d times with %d turns unplayed", len(graders), laptop.stack.model.Remaining())
	}
	checkHimp11Judge(t, "the judge of the table", graders[0], par17Plain, []string{himp11Research, table, laptop.sourceLine()}, nil)
	checkHimp11Judge(t, "the judge of the bullet points", graders[1], par17Plain, []string{himp11Research, bullets, laptop.sourceLine()}, []string{table})
	if returned, evidence := himp11Returns(events); returned != 1 || !strings.Contains(evidence, "shape: "+himp11Bullets) {
		t.Errorf("the table went back %d times, last with %q", returned, evidence)
	}
	if status, detail := par17Outcome(t, events); status != "passed" || !strings.HasSuffix(detail, "verified 6 criteria against the cited evidence") {
		t.Errorf("the research was checked %q: %q", status, detail)
	}
	laptop.closing.parRunShown(t, "laptop", "the research run", events.seen, himp11Bullets, "Orchard Mail: Team, 30 a month")
	laptop.close(t, agent, workspace)
}

// HIMP-11. A file in the wrong shape goes back once and its run says what was checked in the end.
func TestE2eUserHimp11(t *testing.T) {
	stock := readParDeskStock(t, "HIMP-11")
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	closing := openParClose(t, "HIMP-11", "the worker's and the mentor's models are the laptop's own, which nothing charges for",
		"Dana's phone rebuilds each signed call of the paired run to the request its model took")
	executable := parDeskExecutable(t)
	models := []*sidecar.InferManifestModel{computetest.ScriptedManifestModel("plain"), computetest.ScriptedManifestModel("mentor")}
	withUserBotLocalModels(t, models, func(t testing.TB, ctx context.Context, stack *userBot7Stack) {
		privacy, authorization := stack.world.T3().Net().Capture(), sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, stack.world, privacy, authorization)
		// a vendor's name stands in the source, both files, each grade and the answers
		vendor := privacy.CanaryText("HIMP-11 vendor")
		authorization.Forbid("HIMP-11 vendor", []byte(vendor))
		laptop := &himp11Laptop{par17Laptop: newPar17Laptop(t, ctx, executable, stack), vendor: vendor, closing: closing}
		laptop.source = "# Vendors\n\n- " + laptop.sourceLine() + "\n- Orchard Mail: the Team plan at 30 a month, renews in June\n"
		laptopRecord, phoneRecord := prepareUserBotFileRecord(ctx, t, laptop.core), prepareUserBotFileRecord(ctx, t, stack.app.Core())

		runHimp11Paired(t, ctx, laptop, stock, laptopRecord, phoneRecord)
		runHimp11Alone(t, ctx, laptop)
		runHimp11Bullets(t, ctx, laptop)

		if left := laptop.folders(t); len(left) != 0 {
			t.Errorf("the closed agents left %d workspaces", len(left))
		}
		stores, err := sidecart3.CaptureStores(stack.world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, capture := range []*sidecartest.PrivacyCapture{privacy, authorization} {
			for _, finding := range capture.Scan() {
				t.Errorf("Dana's private text %s appeared in %s as %s", finding.Needle, finding.Class, finding.Form)
			}
		}
		if objects, keys, rows := stores.Counts(); objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
			t.Fatalf("the privacy captures saw %d objects, %d keys and %d rows: %v", objects, keys, rows, stores.Errors())
		}
		closing.finish(ctx, t)
	}, closing.join)
	if stock != nil {
		stock.completed = !t.Failed()
	}
}
