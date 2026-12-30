//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HIMP-9: what a memory note keeps. Dana, a Member of acme, has a cheap model in the strong harness do small jobs on her
// laptop, with her phone beside it (user_bot_memory_test.go, whose steps these share). Her laptop runs no shell, and an
// enclave's runs are tainted, so the check that fails here is the one a laptop makes: a Go file whose import path does
// not parse. The scripted model repairs it, or does not, and each run's note is read where Dana reads it.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The files of the case, the import path that fails and passes, and what a note says of it.
const (
	himp9Tally = "tally.go"
	himp9Plums = "plums.go"
	// the import path as the model writes it at first, and as it mends it
	himp9BrokenImport = "import example.com/orchard/tally"
	himp9WholeImport  = `import "example.com/orchard/tally"`
	himp9Checked      = "files parse (" + himp9Tally + ")"
	himp9Lesson       = "The check passed after changing " + himp9Tally + "."
	himp9Several      = "There were several changes. The record can't tell which one mattered."
	himp9Repair       = "repair"
	himp9Success      = "success"
)

// Dana's side of the case, over BOT-12's.
type himp9Dana struct {
	*userBot12Dana
}

// A Go file with that import line.
func himp9File(imported string) string {
	return "package orchard\n\n" + imported + "\n\nvar Total = tally.Of(120, 140)\n"
}

// What the check says of a Go file that doesn't parse, as the parser words it.
func himp9Failure(t testing.TB, path, text string) string {
	t.Helper()
	_, err := parser.ParseFile(token.NewFileSet(), path, text, parser.SkipObjectResolution)
	if err == nil {
		t.Fatalf("the fixture's %s parses", path)
	}
	return path + ": " + err.Error()
}

// A call that writes a whole file.
func himp9Write(t testing.TB, id, path, text string) *computetest.ScriptedToolCall {
	t.Helper()
	return userBot9Call(t, id, "write", map[string]any{"path": path, "content": text})
}

// Mends the import path of the tally.
func himp9Mend(t testing.TB, id string) *computetest.ScriptedToolCall {
	t.Helper()
	return userBot9Call(t, id, "edit", map[string]any{"path": himp9Tally, "edits": []map[string]string{{"oldText": himp9BrokenImport, "newText": himp9WholeImport}}})
}

// The turns up to a first answer that is wrong: the plan, the calls before the file, the broken file, and "done".
func himp9Breaks(t testing.TB, agent *userParAgent, name, prompt string, before []*computetest.ScriptedTurn, path, text string) []*computetest.ScriptedTurn {
	t.Helper()
	planId, writeId := name+"-plan", name+"-broken"
	// a goal has at most 120 characters, and a prompt here can have more
	turns := []*computetest.ScriptedTurn{userBot12Plan(t, &computetest.ScriptedMatch{Model: agent.model, AfterUserText: prompt}, planId, "Total the "+name+".")}
	last := planId
	for _, turn := range before {
		turns = append(turns, agent.after(last, turn))
		last = turn.ToolCalls[len(turn.ToolCalls)-1].Id
	}
	return append(turns, agent.after(last, userBot12Does(himp9Write(t, writeId, path, text))), agent.after(writeId, userBot12Said("The total is in.")))
}

// The notes a request carries beside the check that failed, or empty.
func himp9Notes(t testing.TB, call *computetest.ScriptedCall) string {
	t.Helper()
	heard := userParHeard(call, "Check failed. Repair the result before delivering it.")
	if len(heard) == 0 {
		t.Fatal("the request carries no failed check")
	}
	_, text, found := strings.Cut(heard[len(heard)-1], sidecar.HarnessUntrustedBegin+" (from checked repairs)\n")
	if !found {
		return ""
	}
	text, _, _ = strings.Cut(text, sidecar.HarnessUntrustedEnd)
	return strings.TrimSpace(text)
}

// The kinds of the entries a memory holds, counted.
func himp9Kinds(memory *sidecar.HarnessMemory) map[string]int {
	kinds := map[string]int{}
	for _, entry := range memory.Entries {
		kinds[entry.Kind]++
	}
	return kinds
}

// A note's evidence is the record's: the signed run holds the failure as the model was told of it, and the note names
// that run by Dana's own message there.
func (self *himp9Dana) checkEvidence(ctx context.Context, t testing.TB, note sidecar.HarnessMemoryEntry, runs ...*userBot12Run) {
	t.Helper()
	if note.Kind != himp9Repair || len(note.RepairSources) != len(runs) {
		t.Fatalf("the note names %d runs, want %d: %+v", len(note.RepairSources), len(runs), note)
	}
	for index, run := range runs {
		source := note.RepairSources[index]
		if source.Run != run.id {
			t.Fatalf("the note's run %d is %s, want %s", index+1, source.Run, run.id)
		}
		self.checkSource(ctx, t, sidecar.HarnessMemoryEntry{Run: source.Run, Source: source.Source, Text: run.prompt})
		view, err := self.desk.reader.SessionReader().Open(ctx, self.desk.vaultId, run.id)
		if err != nil {
			t.Fatalf("open the note's run: %v", err)
		}
		if !slices.ContainsFunc(newUserBot9Record(t, view).nodes, func(node *userBot9Node) bool {
			return node.custom == "ur-harness-guard" && strings.Contains(node.text, note.Why)
		}) {
			t.Fatalf("the signed run does not hold the failure %q", note.Why)
		}
	}
}

// Step 1. The first answer's import path does not parse, and saying so again does not help. A fresh attempt mends it, and
// the note holds the task as its cue, the lesson, the check that failed and the one that passed, and "seen once".
func (self *himp9Dana) testRepair(ctx context.Context, t testing.TB) *userBot12Run {
	t.Helper()
	prompt := "Total the apple crates of " + self.orchard + "."
	agent := self.open(ctx, t, "dana-apples", userBot12Cheap, nil)
	failure := himp9Failure(t, himp9Tally, himp9File(himp9BrokenImport))
	script := self.desk.script(t, append(himp9Breaks(t, agent, "apples", prompt, nil, himp9Tally, himp9File(himp9BrokenImport)),
		agent.told("Check failed. Repair", userBot12Said("I looked again. The total is right.")),
		agent.told("Attempt 2.", userBot12Does(himp9Mend(t, "apples-mend"))),
		agent.after("apples-mend", userBot12Said("The import path is mended.")))...)
	run := self.ask(t, agent, prompt, himp9Checked)
	if userBot9HasCall(script.request(t, 4), "apples-broken") {
		t.Error("the attempt that mended the import path was not a fresh one")
	}
	if told := userBot10Told(t, script, 3); !strings.Contains(told, failure) || himp9Notes(t, script.request(t, 3)) != "" {
		t.Errorf("the first failure came to the model as %q, want %q and no note", told, failure)
	}
	// what the run learned may still be on its way to a slow store, and it goes on only while the agent is open
	note := self.checkEntry(ctx, t, run, himp9Repair, failure, himp9Lesson)
	agent.finish(t)
	if note.Why != failure || note.PassedCheck != himp9Checked || note.Ambiguous {
		t.Fatalf("the note keeps the evidence %q and %q, ambiguous %t", note.Why, note.PassedCheck, note.Ambiguous)
	}
	self.checkEvidence(ctx, t, note, run)
	if kinds := himp9Kinds(userBot12Memory(t, self.desk.laptop.view)); kinds[himp9Repair] != 1 || kinds[himp9Success] != 0 {
		t.Fatalf("the first run left %v, want one note and no success", kinds)
	}
	self.desk.outage(ctx, t, self.desk.vaultId, userBot12Path)
	return run
}

// Step 2, the run whose check passed at once, which Dana types in her terminal: a checked success and no note.
func (self *himp9Dana) testAtOnce(ctx context.Context, t testing.TB) {
	t.Helper()
	const prompt, path = "Note how many baskets the shed holds.", "baskets.md"
	agent := self.open(ctx, t, "dana-baskets", userBot12Cheap, nil)
	self.desk.script(t, userBot12Plan(t, &computetest.ScriptedMatch{Model: agent.model, AfterUserText: prompt}, "baskets-plan", prompt),
		agent.after("baskets-plan", userBot12Does(himp9Write(t, "baskets", path, "The shed holds 31 baskets.\n"))),
		agent.after("baskets", userBot12Said("It is noted.")))
	want := userBot10Passed("files parse (" + path + ")")
	userBot10Terminal(ctx, t, self.desk.laptop.cli, agent.Name(), prompt, want)
	checkUserBot10End(t, agent.settled(t, 0), 0, want)
	run := &userBot12Run{id: agent.Run().Id(), prompt: prompt}

	entry := self.checkEntry(ctx, t, run, himp9Success, want.Detail, "Verified 1 workspace files.\n"+path)
	agent.finish(t)
	if entry.PassedCheck != "" || len(entry.RepairSources) != 0 || entry.Ambiguous {
		t.Fatalf("a check that passed at once left the evidence of a repair: %+v", entry)
	}
	self.checkSource(ctx, t, entry)
	if kinds := himp9Kinds(userBot12Memory(t, self.desk.laptop.view)); kinds[himp9Repair] != 1 || kinds[himp9Success] != 1 {
		t.Fatalf("the second run left %v, want the one note and its own success", kinds)
	}
}

// Step 2, the run whose three attempts all fail. It offers Dana another model, she lets it go, and her memory stays as it
// was, to the version.
func (self *himp9Dana) testNever(ctx context.Context, t testing.TB) sidecar.Id {
	t.Helper()
	const prompt, path, attempts = "List the ladders beside the barn.", "ladders.json", 3
	before := userBot12Memory(t, self.desk.laptop.view)
	agent := self.open(ctx, t, "dana-ladders", userBot12Cheap, nil)
	broken := func(attempt int) string { return fmt.Sprintf(`{"ladders": [%d`, attempt) }
	// its plan names the file, so that three writes of it are no drift from the plan
	turns := []*computetest.ScriptedTurn{{Match: &computetest.ScriptedMatch{Model: agent.model, AfterUserText: prompt},
		ToolCalls: []*computetest.ScriptedToolCall{userBot9Call(t, "ladders-plan", sidecar.AgentToolWorkPlan, map[string]any{
			"goal": prompt, "done": "Dana has the list", "first_pass": []string{"work"}, "deadline": "in an hour",
			"steps": []map[string]any{{"id": "work", "title": "Write it", "state": sidecar.AgentWorkDoing, "makes": []string{path}}},
		})}}}
	for attempt := 1; attempt <= attempts; attempt++ {
		id := fmt.Sprintf("ladders-%d", attempt)
		write := userBot12Does(himp9Write(t, id, path, broken(attempt)))
		if attempt == 1 {
			turns = append(turns, agent.after("ladders-plan", write))
		} else {
			turns = append(turns, agent.told(fmt.Sprintf("Attempt %d.", attempt), write))
		}
		turns = append(turns, agent.after(id, userBot12Said("The ladders are listed.")),
			agent.told("Check failed. Repair", userBot12Said("I looked again. They are all there.")))
	}
	self.desk.script(t, turns...)
	from := agent.prompt(t, prompt)
	offer := agent.awaitOffer(t, from, json.Unmarshal([]byte(broken(attempts)), new(any)).Error())
	agent.respond(t, offer, map[string]any{"cancelled": true})
	events := agent.settledFor(t, from, sidecar.HarnessStopCheckFailed)
	if check := userBot10End(t, events, from); check.Result != "failed" {
		t.Fatalf("the run that never passed ended with %q", check.text())
	}
	runId := agent.Run().Id()
	agent.finish(t)
	for name, view := range map[string]*sdk.SidecarHarness{"laptop": self.desk.laptop.view, "phone": self.phone} {
		if after := userBot12Memory(t, view); after.Version != before.Version || len(after.Entries) != len(before.Entries) {
			t.Fatalf("on the %s a run that never passed took memory from version %d with %d entries to %d with %d", name,
				before.Version, len(before.Entries), after.Version, len(after.Entries))
		}
	}
	return runId
}

// Step 3. Another run meets the same failure. The note comes with it, seen once, and the same repair passes again: one
// note, seen twice, names both runs.
func (self *himp9Dana) testAgain(ctx context.Context, t testing.TB, first *userBot12Run) *userBot12Run {
	t.Helper()
	prompt := "Total the pear crates of " + self.orchard + "."
	agent := self.open(ctx, t, "dana-pears", userBot12Cheap, nil)
	failure := himp9Failure(t, himp9Tally, himp9File(himp9BrokenImport))
	script := self.desk.script(t, append(himp9Breaks(t, agent, "pears", prompt, nil, himp9Tally, himp9File(himp9BrokenImport)),
		agent.told("Check failed. Repair", userBot12Does(himp9Mend(t, "pears-mend"))),
		agent.after("pears-mend", userBot12Said("The import path is mended.")))...)
	run := self.ask(t, agent, prompt, himp9Checked)
	want := strings.Join([]string{first.prompt, failure, himp9Lesson, "Passing check: " + himp9Checked + " (seen once)"}, " ")
	if notes := himp9Notes(t, script.request(t, 3)); notes != want {
		t.Errorf("with the same failure the model got the notes %q, want %q", notes, want)
	}

	note := self.checkEntry(ctx, t, run, himp9Repair, failure, himp9Lesson)
	agent.finish(t)
	if note.PassedCheck != himp9Checked || note.Ambiguous {
		t.Fatalf("the note seen again reads %+v", note)
	}
	self.checkEvidence(ctx, t, note, run, first)
	memory := userBot12Memory(t, self.desk.laptop.view)
	if kinds := himp9Kinds(memory); kinds[himp9Repair] != 1 || kinds[himp9Success] != 1 || len(userBot12Of(memory, first)) != 0 {
		t.Fatalf("the same repair seen twice left %v", kinds)
	}
	return run
}

// Also. A repair that changed two files says it can't tell which one mattered. The failing check quotes a token, as the
// prompt does, and the note keeps the marker of neither. The run began with the first note, which now reads "seen twice".
func (self *himp9Dana) testSeveral(ctx context.Context, t testing.TB) {
	t.Helper()
	// a made-up token in a vendor's format, put together here so no scanner reads one in the source
	mark := "ghp_" + strings.Join([]string{"Kd8Wn3Rv6Tb1", "Xe5Mq9Lz2Hy7", "Pc4Uf0Ga6Js3"}, "")
	self.desk.unreadable.Forbid("the mirror's token", []byte(mark))
	self.desk.stores.Forbid("the mirror's token", []byte(mark))
	prompt := "Total the plum crates of " + self.orchard + ". The mirror's token is " + mark + "."
	broken := "package orchard\n\nimport \"example.com/orchard/tally\" \"" + mark + "\"\n\nvar Plums = tally.Of(12, 14)\n"
	failure := himp9Failure(t, himp9Plums, broken)
	if !strings.Contains(failure, mark) {
		t.Fatalf("the fixture's parser does not quote the token: %q", failure)
	}
	agent := self.open(ctx, t, "dana-plums", userBot12Cheap, nil)
	self.desk.script(t, append(himp9Breaks(t, agent, "plums", prompt, nil, himp9Plums, broken),
		agent.told("Check failed. Repair", userBot12Does(himp9Write(t, "plums-mend", himp9Plums, himp9File(himp9WholeImport)),
			himp9Write(t, "plums-crates", "crates.json", `{"plums": [12, 14]}`))),
		agent.after("plums-crates", userBot12Said("The plums are in, with their crates.")))...)
	checked := "files parse (crates.json, " + himp9Plums + ")"
	run := self.ask(t, agent, prompt, checked)
	agent.finish(t)
	if section := userBot12Section(run.calls[0]); !strings.Contains(section, himp9Lesson+" Passing check: "+himp9Checked+" (seen twice)") {
		t.Errorf("the run after the second repair began with %q", section)
	}

	for name, view := range map[string]*sdk.SidecarHarness{"laptop": self.desk.laptop.view, "phone": self.phone} {
		of := func(memory *sidecar.HarnessMemory) []sidecar.HarnessMemoryEntry {
			return slices.DeleteFunc(slices.Clone(memory.Entries), func(entry sidecar.HarnessMemoryEntry) bool { return entry.Run != run.id })
		}
		notes := of(awaitUserBot12Memory(ctx, t, view, "the "+name+" to list the repair of several changes", func(memory *sidecar.HarnessMemory) bool { return 0 < len(of(memory)) }))
		if len(notes) != 1 || notes[0].Kind != himp9Repair || notes[0].How != himp9Several || !notes[0].Ambiguous || notes[0].PassedCheck != checked ||
			len(notes[0].RepairSources) != 1 || notes[0].RepairSources[0].Run != run.id {
			t.Fatalf("the %s lists %+v for the repair of several changes", name, notes)
		}
		for what, text := range map[string]string{"cue": notes[0].Text, "evidence": notes[0].Why} {
			if strings.Contains(text, mark) || !strings.Contains(text, "[REDACTED") {
				t.Errorf("on the %s the note's %s did not pass the redactor: %q", name, what, text)
			}
		}
	}
	switch file := self.desk.read(ctx, t, self.desk.vaultId, userBot12Path); {
	case file.info == nil:
		t.Error("the vault has no signed memory")
	case strings.Contains(file.body, mark):
		t.Error("the signed memory holds the token")
	case !strings.Contains(file.body, himp9Several):
		t.Error("the signed memory does not hold the note")
	}
}

// Holds. A run that read a page meets the same failure and mends it the same way. It gets no note and leaves none, and the
// note does not count it.
func (self *himp9Dana) testTainted(ctx context.Context, t testing.TB, public *userPublicNet) sidecar.Id {
	t.Helper()
	pageUrl := "https://" + userBot12Site + userBot12Page
	prompt := "Total the crates at the prices of " + pageUrl + " for " + self.orchard + "."
	agent := self.open(ctx, t, "dana-prices", userBot12Cheap, nil)
	before := userBot12Memory(t, self.desk.laptop.view)
	script := self.desk.script(t, append(himp9Breaks(t, agent, "prices", prompt, []*computetest.ScriptedTurn{userBot12Does(userBot7Fetch(t, "page", pageUrl))},
		himp9Tally, himp9File(himp9BrokenImport)),
		agent.told("Check failed. Repair", userBot12Does(himp9Mend(t, "prices-mend"))),
		agent.after("prices-mend", userBot12Said("The import path is mended.")))...)
	run := self.ask(t, agent, prompt, himp9Checked)
	if !agent.Run().Tainted() || len(public.web.Requests()) == 0 {
		t.Fatal("the page the run read did not taint it")
	}
	agent.finish(t)
	if notes := himp9Notes(t, script.request(t, 4)); notes != "" {
		t.Errorf("a tainted run got the notes %q", notes)
	}
	if after := userBot12Memory(t, self.desk.laptop.view); after.Version != before.Version || len(after.Entries) != len(before.Entries) {
		t.Fatalf("a tainted run took memory from version %d with %d entries to %d with %d", before.Version, len(before.Entries), after.Version, len(after.Entries))
	}
	return run.id
}

// HIMP-9's three steps with its Holds and Also lines.
func testHimp9(ctx context.Context, t testing.TB, desk *userParDesk, public *userPublicNet) {
	phone, err := desk.team.phone.app.NewHarness(`{}`)
	if err != nil {
		t.Fatalf("open Settings on the phone: %v", err)
	}
	dana := &himp9Dana{userBot12Dana: &userBot12Dana{desk: desk, phone: phone, orchard: desk.canary("the orchard")}}
	first := dana.testRepair(ctx, t)
	dana.testAtOnce(ctx, t)
	never := dana.testNever(ctx, t)
	second := dana.testAgain(ctx, t, first)
	dana.testSeveral(ctx, t)
	tainted := dana.testTainted(ctx, t, public)

	final := userBot12Memory(t, desk.laptop.view)
	if kinds := himp9Kinds(final); kinds[himp9Repair] != 2 || kinds[himp9Success] != 1 || len(final.Entries) != 3 {
		t.Errorf("Dana's memory ends with %v, want two notes and one success", kinds)
	}
	for _, entry := range final.Entries {
		runs := []sidecar.Id{entry.Run}
		for _, source := range entry.RepairSources {
			runs = append(runs, source.Run)
		}
		if slices.Contains(runs, never) || slices.Contains(runs, tainted) {
			t.Errorf("the memory names a run it may not: %+v", entry)
		}
		if entry.Run == second.id && len(entry.RepairSources) != 2 {
			t.Errorf("the note seen twice ends with %d runs", len(entry.RepairSources))
		}
	}
}
