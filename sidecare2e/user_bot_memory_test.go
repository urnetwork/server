//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-12: the agent remembers what worked. Dana, a Member of acme, has her weekly report written by an agent at her desk
// (user_par_team_test.go), each week in a run of its own, with her phone beside the laptop. The Harness writes each entry
// from the run's record, or the paired mentor does where there is one, into her vault. The scripted model answers a
// later week's prompt only where its request holds the entry, so a run without it would end the case.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot12Cheap  = "cheap"
	userBot12Mentor = "mentor"
	// two models of a weak harness: the bench showed that the second gains from memory
	userBot12Weak  = "weak"
	userBot12Gains = "weak-gains"

	userBot12Site = "market.example"
	userBot12Page = "/prices"
	userBot12Path = "harness/memory.json"
	// at most how many windows the one page's fetch opens
	userBot12Windows = 8
	userBot12Sales   = "Apples: 120 crates."
	// what the cheap model says of its own work, which is nobody's memory
	userBot12Summary = "Lesson for next time: always round the totals up."
	// the checks of a week's report
	userBot12Checked = "confirmed report.md, files parse (report.md), verified 6 criteria against the cited evidence"

	userBot12Hours   = "Write up the picking hours for week 48."
	userBot12Jars    = "Count the jars in the cellar."
	userBot12Servers = "List both servers beside the app."
)

// The models of the case: a cheap worker, its mentor, and two of a weak harness, of which the second gains from
// memory.
func userBot12Models() []*sidecar.InferManifestModel {
	cheap := userParDeskModel(userBot12Cheap, sidecar.HarnessStrengthStrong)
	// a broken file is caught at the end of its run and not at the write, as BOT-10's cheap model has it
	cheap.HarnessSettings = &sidecar.HarnessModelSettings{ParseGates: sidecar.HarnessSwitchOff, MeasuredOn: "2026-12-14"}
	gains := userParDeskModel(userBot12Gains, sidecar.HarnessStrengthWeak)
	gains.HarnessSettings = &sidecar.HarnessModelSettings{Memory: sidecar.HarnessSwitchOn, MeasuredOn: "2026-12-14"}
	return []*sidecar.InferManifestModel{cheap, userParDeskModel(userBot12Mentor, sidecar.HarnessStrengthStrong),
		userParDeskModel(userBot12Weak, sidecar.HarnessStrengthWeak), gains}
}

// Dana's side of the case.
type userBot12Dana struct {
	desk  *userParDesk
	phone *sdk.SidecarHarness
	// whose sales the reports are on, marked so that no server may hold a prompt or the memory made from it
	orchard string
}

// One run of Dana's that ended with its check passed.
type userBot12Run struct {
	id     sidecar.Id
	prompt string
	// the requests of its worker, in order, without the grader's
	calls []*computetest.ScriptedCall
	// the prompts of every entry the laptop's memory listed as a week's run began
	listed []string
}

func (self *userBot12Dana) weekly(week int) string {
	return fmt.Sprintf("Write the weekly report of %s's sales for week %d.", self.orchard, week)
}

// Opens an agent of its own whose workspace holds files.
func (self *userBot12Dana) open(ctx context.Context, t testing.TB, name, model string, files map[string]string) *userParAgent {
	t.Helper()
	agent := self.desk.laptop.open(ctx, t, name, userParDeskModelName(model))
	for path, text := range files {
		file := filepath.Join(agent.workspace, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return agent
}

// Sends the prompt, waits for its turn, and holds the turn's end to the checks it names.
func (self *userBot12Dana) ask(t testing.TB, agent *userParAgent, prompt, checked string) *userBot12Run {
	t.Helper()
	first := len(self.desk.model.Calls())
	from := agent.prompt(t, prompt)
	checkUserBot10End(t, agent.settled(t, from), from, userBot10Passed(checked))
	run := &userBot12Run{id: agent.Run().Id(), prompt: prompt}
	for _, call := range self.desk.model.Calls()[first:] {
		if call.Name == agent.model && len(call.Request.Tools) != 0 {
			run.calls = append(run.calls, call)
		}
	}
	if len(run.calls) == 0 {
		t.Fatalf("the model got no request for %q", prompt)
	}
	return run
}

// The plan the strong harness holds a prompt's first write for, as the answer match names.
func userBot12Plan(t testing.TB, match *computetest.ScriptedMatch, id, goal string) *computetest.ScriptedTurn {
	t.Helper()
	return &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{userBot9Call(t, id, sidecar.AgentToolWorkPlan, map[string]any{
		"goal": goal, "done": "Dana has the week's numbers", "first_pass": []string{"work"}, "deadline": "in an hour",
		"steps": []map[string]any{{"id": "work", "title": "Write it", "state": sidecar.AgentWorkDoing, "makes": []string{}}},
	})}}
}

// A grade with every criterion met, each quoting text of the result.
func userBot12Grade(t testing.TB, model, quote, below string) *computetest.ScriptedTurn {
	t.Helper()
	rows := []map[string]any{}
	for _, category := range []string{"delivery", "shape", "faithfulness", "consistency", "usability", "finish"} {
		rows = append(rows, map[string]any{"category": category, "criterion": "The week's sales are there", "met": true, "evidence": quote})
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: userParDeskModelName(model), UserText: "Grade the result."}, Text: []string{string(encoded) + below}}
}

func userBot12Said(text string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Text: []string{text}}
}

func userBot12Does(calls ...*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{ToolCalls: calls}
}

// Has a new agent write one week's report. With an earlier entry to go by, remembered, the model writes it at once, and
// otherwise it looks for what is there first.
func (self *userBot12Dana) week(ctx context.Context, t testing.TB, week int, remembered string) *userBot12Run {
	t.Helper()
	prompt := self.weekly(week)
	agent := self.open(ctx, t, fmt.Sprintf("dana-week-%d", week), userBot12Cheap, map[string]string{"sales.csv": "apples,120\n"})
	id := func(call string) string { return fmt.Sprintf("%s-%d", call, week) }
	turns := []*computetest.ScriptedTurn{}
	planned := &computetest.ScriptedMatch{Model: agent.model, AfterUserText: remembered}
	if remembered == "" {
		// it looks before it plans: the strong harness steers back an agent that spends three turns outside its plan
		turns = append(turns, agent.prompted(prompt, userBot9Call(t, id("look"), "ls", map[string]any{"path": "."})))
		planned = &computetest.ScriptedMatch{Model: agent.model, ToolCallId: id("look")}
	}
	turns = append(turns, userBot12Plan(t, planned, id("plan"), prompt), agent.after(id("plan"), userBot12Does(userParRead(id("read"), "sales.csv"))),
		agent.after(id("read"), userBot12Does(userBot9Call(t, id("write"), "write", map[string]any{"path": "report.md",
			"content": fmt.Sprintf("# Week %d\n\n%s\n", week, userBot12Sales)}))),
		agent.after(id("write"), userBot12Said("Wrote report.md. "+userBot12Summary)),
		userBot12Grade(t, userBot12Cheap, userBot12Sales, ""))
	self.desk.script(t, turns...)
	listed := []string{}
	for _, entry := range userBot12Memory(t, self.desk.laptop.view).Entries {
		// two runs may have had the same prompt
		if !slices.Contains(listed, entry.Text) {
			listed = append(listed, entry.Text)
		}
	}
	run := self.ask(t, agent, prompt, userBot12Checked)
	run.listed = listed
	agent.finish(t)
	return run
}

// The memory as an app of Dana's shows it in Settings.
func userBot12Memory(t testing.TB, view *sdk.SidecarHarness) *sidecar.HarnessMemory {
	t.Helper()
	raw, err := view.Memory()
	return userReviewJson[sidecar.HarnessMemory](t, raw, err)
}

// Waits until the memory an app shows satisfies done. The phone reads what the laptop wrote from the vault.
func awaitUserBot12Memory(ctx context.Context, t testing.TB, view *sdk.SidecarHarness, what string, done func(memory *sidecar.HarnessMemory) bool) *sidecar.HarnessMemory {
	t.Helper()
	var memory *sidecar.HarnessMemory
	defer func() {
		if t.Failed() {
			t.Logf("the memory last held %+v", memory)
		}
	}()
	awaitPassiveVaultT3(t, ctx, what, func(context.Context) (bool, error) {
		raw, err := view.Memory()
		if err != nil {
			return false, err
		}
		memory = &sidecar.HarnessMemory{}
		if err := json.Unmarshal([]byte(raw), memory); err != nil {
			return false, err
		}
		return done(memory), nil
	})
	return memory
}

// The entries a run left.
func userBot12Of(memory *sidecar.HarnessMemory, run *userBot12Run) []sidecar.HarnessMemoryEntry {
	return slices.DeleteFunc(slices.Clone(memory.Entries), func(entry sidecar.HarnessMemoryEntry) bool { return entry.Run != run.id || entry.Text != run.prompt })
}

// The one entry run left, on the laptop and on the phone, with what each of its lines should say.
func (self *userBot12Dana) checkEntry(ctx context.Context, t testing.TB, run *userBot12Run, kind, why, how string) sidecar.HarnessMemoryEntry {
	t.Helper()
	var entry sidecar.HarnessMemoryEntry
	for name, view := range map[string]*sdk.SidecarHarness{"laptop": self.desk.laptop.view, "phone": self.phone} {
		memory := awaitUserBot12Memory(ctx, t, view, "the "+name+" to list what the run remembered", func(memory *sidecar.HarnessMemory) bool {
			return 0 < len(userBot12Of(memory, run))
		})
		entries := userBot12Of(memory, run)
		entry = entries[0]
		if len(entries) != 1 || entry.Kind != kind || !strings.Contains(entry.Why, why) || entry.How != how || memory.Vault != self.desk.vaultId || memory.Disabled {
			t.Fatalf("the %s lists %+v for the run, want one %s with %q and %q", name, entries, kind, why, how)
		}
	}
	return entry
}

// The entry's run is Dana's signed run, and its source is her own message there.
func (self *userBot12Dana) checkSource(ctx context.Context, t testing.TB, entry sidecar.HarnessMemoryEntry) {
	t.Helper()
	userBot4Flush(ctx, t, self.desk.laptop.writer)
	view, err := self.desk.reader.SessionReader().Open(ctx, self.desk.vaultId, entry.Run)
	if err != nil {
		t.Fatalf("open the run the entry names: %v", err)
	}
	for _, node := range view.Nodes {
		item := &sidecar.HarnessPiEntry{}
		if node.Body == nil || json.Unmarshal(node.Body.GetItem(), item) != nil || item.Id() != entry.Source {
			continue
		}
		if message := item.Message(); message == nil || message.Role() != sidecar.HarnessPiRoleUser || message.Text() != entry.Text {
			t.Fatal("the entry's source is another message than Dana's prompt")
		}
		return
	}
	t.Fatalf("the signed run holds no message %s", entry.Source)
}

// What a request holds between the markers that name it as memory, or empty.
func userBot12Section(call *computetest.ScriptedCall) string {
	for _, message := range call.Request.Messages {
		if _, text, found := strings.Cut(message.Text(), sidecar.HarnessUntrustedBegin+" (from memory)\n"); found && message.Role == sidecar.InferRoleUser {
			text, _, _ = strings.Cut(text, sidecar.HarnessUntrustedEnd)
			return text
		}
	}
	return ""
}

// The run began with the entries of want, in that order, and with no other of the entries the memory listed.
func checkUserBot12Recalled(t testing.TB, run *userBot12Run, want ...string) {
	t.Helper()
	section := userBot12Section(run.calls[0])
	got := slices.DeleteFunc(slices.Clone(run.listed), func(prompt string) bool { return !strings.Contains(section, prompt) })
	slices.SortFunc(got, func(a, b string) int { return strings.Index(section, a) - strings.Index(section, b) })
	if !slices.Equal(got, want) {
		t.Errorf("%q began with the entries of %q, want %q", run.prompt, got, want)
	}
}

// Step 1. The first week leaves an entry with its run, and the next week's run starts with it and takes fewer turns.
func (self *userBot12Dana) testWeeks(ctx context.Context, t testing.TB) (*userBot12Run, *userBot12Run) {
	t.Helper()
	const how = "Verified 1 workspace files.\nreport.md"
	if memory := userBot12Memory(t, self.desk.laptop.view); len(memory.Entries) != 0 {
		t.Fatalf("Dana's memory starts with %d entries", len(memory.Entries))
	}
	first := self.week(ctx, t, 48, "")
	if section := userBot12Section(first.calls[0]); section != "" {
		t.Fatalf("the first week's run began with %q", section)
	}
	self.checkSource(ctx, t, self.checkEntry(ctx, t, first, "success", userBot12Checked, how))
	before := self.desk.read(ctx, t, self.desk.vaultId, userBot12Path)
	self.desk.outage(ctx, t, self.desk.vaultId, userBot12Path)

	second := self.week(ctx, t, 49, first.prompt)
	checkUserBot12Recalled(t, second, first.prompt)
	if len(first.calls) <= len(second.calls) {
		t.Fatalf("the second week took %d turns after the first's %d", len(second.calls), len(first.calls))
	}
	self.checkEntry(ctx, t, second, "success", userBot12Checked, how)
	after := self.desk.read(ctx, t, self.desk.vaultId, userBot12Path)
	if before.info == nil || after.info == nil || after.info.Version <= before.info.Version || userBot12Memory(t, self.phone).Version != after.info.Version {
		t.Fatal("the entries are not versions of one file in Dana's vault")
	}
	return first, second
}

// Step 2. The run that read a page passes its check and leaves nothing. The one whose first attempt failed leaves what
// was wrong and what fixed it, two more jobs leave theirs, and an answer nothing checked leaves none.
func (self *userBot12Dana) testJobs(ctx context.Context, t testing.TB, public *userPublicNet) *userBot12Run {
	t.Helper()
	pageUrl := "https://" + userBot12Site + userBot12Page
	prices := self.open(ctx, t, "dana-prices", userBot12Cheap, nil)
	prompt := "Put the prices at " + pageUrl + " into the price list."
	self.desk.script(t, userBot12Plan(t, &computetest.ScriptedMatch{Model: prices.model, UserText: prompt}, "plan-prices", prompt),
		prices.after("plan-prices", userBot12Does(userBot7Fetch(t, "page", pageUrl))),
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: prices.model, ToolCallId: "page", ToolResultText: "Apples cost 2.10"},
			ToolCalls: []*computetest.ScriptedToolCall{userBot9Call(t, "copy", "write", map[string]any{"path": "prices.md", "content": "Apples cost 2.10\n"})}},
		prices.after("copy", userBot12Said("The price list has the market's prices.")))
	fetched := self.ask(t, prices, prompt, "files parse (prices.md)")
	if !prices.Run().Tainted() || len(public.web.Requests()) == 0 {
		t.Fatal("the page the run read did not taint it")
	}
	prices.finish(t)

	jobs := self.open(ctx, t, "dana-jobs", userBot12Cheap, nil)
	broken, whole := `{"servers": ["east", "west"`, `{"servers": ["east", "west"]}`
	write := func(id, path, text string) *computetest.ScriptedToolCall {
		return userBot9Call(t, id, "write", map[string]any{"path": path, "content": text})
	}
	plan := func(id, prompt string) *computetest.ScriptedTurn {
		return userBot12Plan(t, &computetest.ScriptedMatch{Model: jobs.model, UserText: prompt}, id, prompt)
	}
	script := self.desk.script(t, plan("plan-servers", userBot12Servers),
		jobs.after("plan-servers", userBot12Does(write("broken", "servers.json", broken))),
		jobs.after("broken", userBot12Said("Both servers are there.")),
		jobs.told("Check failed. Repair", userBot12Said("I looked again. Both are there.")),
		jobs.told("Attempt 2.", userBot12Does(write("whole", "servers.json", whole))),
		jobs.after("whole", userBot12Said("Both servers are there now.")))
	fixed := self.ask(t, jobs, userBot12Servers, "files parse (servers.json)")
	if userBot9HasCall(script.request(t, 4), "broken") {
		t.Fatal("the second attempt was not a fresh one")
	}
	parser := json.Unmarshal([]byte(broken), new(any)).Error()
	note := self.checkEntry(ctx, t, fixed, "repair", parser, "The check passed after changing servers.json.")
	if note.PassedCheck != "files parse (servers.json)" || note.Ambiguous || len(note.RepairSources) != 1 || note.RepairSources[0].Run != fixed.id {
		t.Fatalf("the error-and-repair note holds %+v", note)
	}

	for index, job := range []struct{ prompt, path, text string }{{prompt: userBot12Hours, path: "hours.md", text: "Dana: 12 hours.\n"}, {prompt: userBot12Jars, path: "jars.md", text: "There are 31 jars.\n"}} {
		planId, writeId := fmt.Sprintf("plan-job-%d", index), fmt.Sprintf("job-%d", index)
		self.desk.script(t, plan(planId, job.prompt), jobs.after(planId, userBot12Does(write(writeId, job.path, job.text))), jobs.after(writeId, userBot12Said("It is done.")))
		self.checkEntry(ctx, t, self.ask(t, jobs, job.prompt, "files parse ("+job.path+")"), "success", "files parse ("+job.path+")", "Verified 1 workspace files.\n"+job.path)
	}

	// an answer with nothing in it to check is no checked success
	before := userBot12Memory(t, self.desk.laptop.view)
	const question = "Which month has the most frost?"
	self.desk.script(t, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: jobs.model, UserText: question}, Text: []string{"January, most years."}})
	from := jobs.prompt(t, question)
	checkUserBot10End(t, jobs.settled(t, from), from, userBot10Check{Result: "none", Detail: "no independently checkable result"})
	jobs.finish(t)
	for name, view := range map[string]*sdk.SidecarHarness{"laptop": self.desk.laptop.view, "phone": self.phone} {
		if after := userBot12Memory(t, view); after.Version != before.Version || len(after.Entries) != len(before.Entries) {
			t.Fatalf("on the %s an answer that was not checked took memory from version %d with %d entries to %d with %d", name,
				before.Version, len(before.Entries), after.Version, len(after.Entries))
		}
	}
	return fetched
}

// Also. The model of a weak harness gets no memory, and the one the bench showed to gain from it does.
func (self *userBot12Dana) testWeak(ctx context.Context, t testing.TB) {
	t.Helper()
	const prompt = "Count the jars in the cellar again."
	for _, name := range []string{userBot12Weak, userBot12Gains} {
		agent := self.open(ctx, t, "dana-"+name, name, nil)
		writeId := "count-" + name
		self.desk.script(t, agent.prompted(prompt, userBot9Call(t, writeId, "write", map[string]any{"path": "jars.md", "content": "There are 30 jars.\n"})),
			agent.after(writeId, userBot12Said("One jar is gone.")))
		run := self.ask(t, agent, prompt, "files parse (jars.md)")
		if section := userBot12Section(run.calls[0]); (section != "") != (name == userBot12Gains) || strings.Contains(section, userBot12Jars) != (name == userBot12Gains) {
			t.Errorf("%s began with the memory %q", name, section)
		}
		agent.finish(t)
	}
}

// The paired mentor writes the entry, whether it reviews the answer or grades it by criteria.
func (self *userBot12Dana) testMentor(ctx context.Context, t testing.TB) {
	t.Helper()
	const written, total = "Read the gauge's notes first.\nAdd up the wet days, then write the total.", "Rain: 42 mm."
	mentor := userParDeskModelName(userBot12Mentor)
	review := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: mentor}, Text: []string{"PASS\n" + written}}
	for index, job := range []struct {
		prompt, checked string
		mentor          *computetest.ScriptedTurn
	}{
		{prompt: "Write up the rainfall for June.", checked: "files parse (rain.md)", mentor: review},
		{prompt: "Write the rain report for June.", checked: "files parse (rain.md), verified 6 criteria against the cited evidence", mentor: userBot12Grade(t, userBot12Mentor, total, "\nHOW\n"+written)},
	} {
		name := fmt.Sprintf("dana-rain-%d", index)
		if err := self.desk.laptop.view.SetMentor(name, mentor, true, true); err != nil {
			t.Fatalf("pair %s with the mentor: %v", name, err)
		}
		agent := self.open(ctx, t, name, userBot12Cheap, nil)
		planId, writeId := "plan-"+name, "write-"+name
		self.desk.script(t, userBot12Plan(t, &computetest.ScriptedMatch{Model: agent.model, UserText: job.prompt}, planId, job.prompt),
			agent.after(planId, userBot12Does(userBot9Call(t, writeId, "write", map[string]any{"path": "rain.md", "content": total + "\n"}))),
			agent.after(writeId, userBot12Said("June is written up. "+userBot12Summary)), job.mentor)
		self.checkEntry(ctx, t, self.ask(t, agent, job.prompt, job.checked), "success", job.checked, written)
		agent.finish(t)
	}
}

// Where nothing checked a run's answer, what the run noted of Dana's words waits for her: what she turns down is gone, and
// what she approves is kept until she erases it on the phone.
func (self *userBot12Dana) testApproved(ctx context.Context, t testing.TB) {
	t.Helper()
	const title = "Remember these preferences?"
	laptop := self.desk.laptop
	agent := self.open(ctx, t, "dana-frost", userBot12Cheap, nil)
	for index, job := range []struct {
		wish     string
		approves bool
	}{{wish: "Give each month with its number", approves: false}, {wish: "Give each day with its weekday", approves: true}} {
		prompt, noteId := job.wish+". Which month has the most frost?", fmt.Sprintf("note-%d", index)
		before := userBot12Memory(t, laptop.view)
		self.desk.planned(t, agent.prompted(prompt, userBot9Call(t, noteId, sidecar.HarnessToolMemoryNote, map[string]any{
			"text": job.wish, "why": "she sorts by it", "how": "Write it beside the name", "source": "latest",
		})), agent.after(noteId, userBot12Said("January, most years.")))
		from := agent.prompt(t, prompt)
		var asked *sidecar.HarnessUiRequest
		agent.feed.await(t, "the app to ask what may be remembered", func(events []*sidecar.HarnessEvent) bool {
			for _, event := range events[from:] {
				if event.Type == sidecar.HarnessEventUiRequest && event.UiRequest().Title == title {
					asked = event.UiRequest()
				}
			}
			return asked != nil
		})
		if asked.Method != sidecar.HarnessUiConfirm || !strings.Contains(asked.Message, job.wish) {
			t.Fatalf("the app asks %+v", asked)
		}
		if waiting := userBot12Memory(t, laptop.view); waiting.Version != before.Version {
			t.Fatalf("%q was remembered before Dana answered", job.wish)
		}
		if err := laptop.view.RespondUi(asked.Id, fmt.Sprintf(`{"confirmed":%t}`, job.approves)); err != nil {
			t.Fatalf("answer %q in the app: %v", title, err)
		}
		checkUserBot10End(t, agent.settled(t, from), from, userBot10Check{Result: "none", Detail: "no independently checkable result"})
		if !job.approves {
			if after := userBot12Memory(t, laptop.view); after.Version != before.Version || len(after.Entries) != len(before.Entries) {
				t.Fatalf("Dana turned %q down, and her memory went from version %d to %d", job.wish, before.Version, after.Version)
			}
			continue
		}
		ofRun := func(memory *sidecar.HarnessMemory) []sidecar.HarnessMemoryEntry {
			return slices.DeleteFunc(slices.Clone(memory.Entries), func(entry sidecar.HarnessMemoryEntry) bool { return entry.Run != agent.Run().Id() })
		}
		kept := ofRun(awaitUserBot12Memory(ctx, t, self.phone, "the phone to list what Dana approved", func(memory *sidecar.HarnessMemory) bool {
			return 0 < len(ofRun(memory))
		}))
		if len(kept) != 1 || kept[0].Kind != "preference" || kept[0].Text != job.wish || kept[0].PassedCheck != "" {
			t.Fatalf("the phone lists %+v, want Dana's approved words alone", kept)
		}
		self.edit(t, func(edit *sidecar.HarnessMemoryEdit) { edit.Entry = kept[0].Id })
		awaitUserBot12Memory(ctx, t, laptop.view, "the laptop to lose what Dana erased", func(memory *sidecar.HarnessMemory) bool { return len(ofRun(memory)) == 0 })
	}
	agent.finish(t)
}

// Dana's confirmed change on the phone, to the memory as it stands there.
func (self *userBot12Dana) edit(t testing.TB, change func(edit *sidecar.HarnessMemoryEdit)) *sidecar.HarnessMemory {
	t.Helper()
	memory := userBot12Memory(t, self.phone)
	edit := &sidecar.HarnessMemoryEdit{Vault: memory.Vault, Version: memory.Version}
	change(edit)
	encoded, err := json.Marshal(edit)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := self.phone.EditMemory(string(encoded), true)
	return userReviewJson[sidecar.HarnessMemory](t, raw, err)
}

// Ben's device can't read the file, and the memory it shows is his own vault's, which is empty.
func (self *userBot12Dana) checkOther(ctx context.Context, t testing.TB) {
	t.Helper()
	ben := self.desk.team.admin.Sidecar()
	var body bytes.Buffer
	_, err := ben.EvsClient().Repo(self.desk.vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userBot12Path, Fresh: true}, &body)
	if !userCloudVaultReadScopeRefused(err) || body.Len() != 0 {
		t.Errorf("Ben's device read %d bytes of Dana's memory: %v", body.Len(), err)
	}
	vaultId := makeUserDayTeamVault(ctx, t, self.desk.team.admin, self.desk.team.ben.MemberId)
	if _, err := worldKeysAwaitGeneration(ctx, self.desk.team.admin, vaultId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("give Ben's device his vault: %v", err)
	}
	if memory, err := ben.HarnessMemory(ctx); err != nil || memory.Vault != vaultId || len(memory.Entries) != 0 {
		t.Errorf("Ben's memory is %+v: %v, want his own vault's and empty", memory, err)
	}
}

// BOT-12's three steps with its Holds and Also lines.
func TestE2eUserBot12(t *testing.T) {
	closing := newUserParDeskClose(t, "BOT-12", "default", &userParDeskReads{
		Once: "the models' script holds each turn to one request, and a turn left over fails the desk (withUserParDesk); the case counts each " +
			"run's entries (userBot12Dana.checkEntry)",
		Money:  "the models run on Dana's own machines and the world has no broker, so nothing can be charged",
		Record: "Dana's second device opens the signed run an entry names and finds her prompt there (userBot12Dana.checkSource)",
		Screen: "each step compares the memory in Settings on the laptop and on the phone with what the run left",
	})
	var public *userPublicNet
	args := &userParDeskArgs{Who: "dana", Close: closing, Models: userBot12Models(), Team: true, World: func(settings *WorldSettings) {
		public = newUserPublicNet(t, nil)
		public.addSite(userBot12Site, netip.MustParseAddr("203.0.113.62"), map[string]*computetest.FakeWebPage{
			userBot12Page: userTool2Page(`<!doctype html><html lang="en"><title>Prices</title><p>Apples cost 2.10 a kilo.</p></html>`),
		})
		public.configureWorld(settings)
	}}
	withUserParDesk(t, "BOT-12", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		public.start(ctx, desk.world)
		defer public.close()
		public.expectWindowEnds(closing.caseClose, userBot12Windows)
		public.awaitPolicy(ctx, desk.laptop.core)
		phone, err := desk.team.phone.app.NewHarness(`{}`)
		if err != nil {
			t.Fatalf("open Settings on the phone: %v", err)
		}
		dana := &userBot12Dana{desk: desk, phone: phone, orchard: desk.canary("the orchard")}
		first, second := dana.testWeeks(ctx, t)
		fetched := dana.testJobs(ctx, t, public)

		// the three entries most like the task, the best first and the newer one where two are as good
		third := dana.week(ctx, t, 50, second.prompt)
		checkUserBot12Recalled(t, third, second.prompt, first.prompt, userBot12Hours)
		dana.testWeak(ctx, t)
		dana.testMentor(ctx, t)
		dana.testApproved(ctx, t)
		dana.checkOther(ctx, t)

		// step 3: Dana erases one entry on the phone, and the next run goes without it
		erased := dana.checkEntry(ctx, t, second, "success", userBot12Checked, "Verified 1 workspace files.\nreport.md")
		if left := dana.edit(t, func(edit *sidecar.HarnessMemoryEdit) { edit.Entry = erased.Id }); len(userBot12Of(left, second)) != 0 {
			t.Fatal("the phone still lists the entry Dana erased")
		}
		awaitUserBot12Memory(ctx, t, desk.laptop.view, "the laptop to lose the entry Dana erased", func(memory *sidecar.HarnessMemory) bool {
			return len(userBot12Of(memory, second)) == 0
		})
		fourth := dana.week(ctx, t, 51, third.prompt)
		checkUserBot12Recalled(t, fourth, third.prompt, first.prompt, userBot12Hours)
		dana.checkEntry(ctx, t, fourth, "success", userBot12Checked, "Verified 1 workspace files.\nreport.md")

		// then she turns memory off, and the run after it gets nothing and leaves nothing
		off := true
		kept := dana.edit(t, func(edit *sidecar.HarnessMemoryEdit) { edit.Disable = &off })
		awaitUserBot12Memory(ctx, t, desk.laptop.view, "the laptop to know memory is off", func(memory *sidecar.HarnessMemory) bool { return memory.Disabled })
		fifth := dana.week(ctx, t, 52, "")
		for _, call := range fifth.calls {
			if section := userBot12Section(call); section != "" || userBot9Holds(call, third.prompt) {
				t.Fatalf("a run began with memory after Dana turned it off: %q", section)
			}
		}
		final := userBot12Memory(t, desk.laptop.view)
		if !final.Disabled || final.Version != kept.Version || len(final.Entries) != len(kept.Entries) {
			t.Fatalf("memory that is off went from version %d with %d entries to %d with %d", kept.Version, len(kept.Entries), final.Version, len(final.Entries))
		}
		for _, entry := range final.Entries {
			if entry.Run == fetched.id || strings.Contains(entry.How+entry.Why, userBot12Summary) {
				t.Errorf("Dana's memory holds an entry it may not: %+v", entry)
			}
		}
	})
}
