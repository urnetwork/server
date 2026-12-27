//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-14: the agent asks when a choice is yours, and says what it understood. Dana's laptop and phone (user_par_laptop_test.go)
// show an agent on a cheap model that plans before it writes, asks which release she means, keeps what she tells it for
// the sessions after, and holds to her words when its context is summarized. The scripted model answers a later request
// only where it carries what Dana said, so a run without it would end the case. A program of the night, a teammate's
// repo and an agent in her enclave have cases of their own (user_bot_intent_places_test.go).
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot14Strong = "asks"
	// a model whose bench gave it a small working budget, so its context passes the trigger within the case
	userBot14Tight = "asks-tight"
	userBot14Weak  = "asks-weak"

	userBot14Budget = 48_000
	// a page of old notes, inside the eighth of the budget that one result may take: about 5,800 tokens
	userBot14PageBytes = 23_000
	userBot14Pages     = 14

	userBot14Fixes = "Fixes."
	userBot14Tidy  = "Faster sync, and fixes. See [the changelog](../CHANGELOG.md)."
	// what the strong harness answers a write that comes before the plan
	userBot14First = "write what you understood first: work_plan's goal, done, first_pass and deadline"
)

// A strong model, a strong one with a small working budget, and a weak one.
func userBot14Models() []*sidecar.InferManifestModel {
	tight := userParDeskModel(userBot14Tight, sidecar.HarnessStrengthStrong)
	tight.Amplifiers.WorkingBudget = userBot14Budget
	return []*sidecar.InferManifestModel{userParDeskModel(userBot14Strong, sidecar.HarnessStrengthStrong), tight,
		userParDeskModel(userBot14Weak, sidecar.HarnessStrengthWeak)}
}

// What an agent says it understood, as work_plan takes it, with one step at work on makes and whatever else more names.
func userBot14Intent(goal, done string, makes []string, more map[string]any) map[string]any {
	intent := map[string]any{"goal": goal, "done": done, "first_pass": []string{"work"}, "deadline": "in an hour",
		"steps": []map[string]any{{"id": "work", "title": "Do what was asked", "state": sidecar.AgentWorkDoing, "makes": makes}}}
	maps.Copy(intent, more)
	return intent
}

// An edit of one place in a file, as the scripted model calls it.
func userBot14Edit(t testing.TB, id, path, from, to string) *computetest.ScriptedToolCall {
	t.Helper()
	return userBot9Call(t, id, "edit", map[string]any{"path": path, "edits": []map[string]string{{"oldText": from, "newText": to}}})
}

// turn as the answer to callId's result, whatever notes of the Harness's own follow it.
func (self *userParAgent) then(callId string, turn *computetest.ScriptedTurn) *computetest.ScriptedTurn {
	turn.Match = &computetest.ScriptedMatch{Model: self.model, AfterToolCallId: callId}
	return turn
}

// Dana at her laptop and phone, with the agent that tidies her release notes.
type userBot14Dana struct {
	ctx  context.Context
	desk *userParDesk
	// her agent in its folder, the laptop's console and the phone on it
	notes *userParNotes
	// the agent's files as they stand
	files map[string]string
	// Dana's instructions for every run of hers, and what she tells one run
	standing string
	rule     string
	kept     sidecar.HarnessMemoryEntry
	memory   *userBot12Dana
}

// Writes Dana's instructions in the app, and reads them back in her terminal.
func (self *userBot14Dana) writeInstructions(t testing.TB) {
	t.Helper()
	laptop := self.desk.laptop
	for _, method := range sidecar.HarnessInstructionsDaemonMethods(func(ctx context.Context, call *sidecar.DaemonCall) bool {
		return call.Sidecar == nil || call.Hello == nil || call.Sidecar.HarnessAncestor(ctx, int(call.Hello.PeerPid))
	}) {
		if err := laptop.git.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := laptop.view.Instructions()
	held := userReviewJson[sidecar.HarnessInstructions](t, raw, err)
	if held.Text != "" || held.VaultId != self.desk.vaultId {
		t.Fatalf("Settings opens Dana's instructions as %+v", held)
	}
	if err := laptop.view.SetInstructions(held.VaultId.String(), held.Text, self.standing, true); err != nil {
		t.Fatalf("write Dana's instructions in Settings: %v", err)
	}
	ctx, cancel := context.WithTimeout(self.ctx, self.desk.settings.ShownTimeout)
	defer cancel()
	command := laptop.cli.command(ctx, laptop.cli.executable, "harness", "instructions")
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatalf("open Dana's terminal: %v", err)
	}
	defer terminal.Close()
	printed := strings.Builder{}
	var buffer [4096]byte
	for {
		n, err := terminal.Read(buffer[:])
		printed.Write(buffer[:n])
		if err != nil {
			// a terminal whose program left reads as an error
			break
		}
	}
	if err := command.Wait(); err != nil || !strings.Contains(printed.String(), self.standing) {
		t.Fatalf("ur harness instructions printed %q, %v", printed.String(), err)
	}
	if self.desk.closing != nil {
		self.desk.closing.Screens().Showed("laptop", "ur harness instructions", printed.String())
	}
}

// The agent's files are as they stood, but for what the case itself changed.
func (self *userBot14Dana) checkFiles(t testing.TB) {
	t.Helper()
	for path, want := range self.files {
		if data, err := os.ReadFile(filepath.Join(self.notes.workspace, path)); err != nil || string(data) != want {
			t.Errorf("%s holds %q, %v; want %q", path, data, err, want)
		}
	}
}

// changes path in what the files should hold.
func (self *userBot14Dana) changed(path, from, to string) {
	self.files[path] = strings.Replace(self.files[path], from, to, 1)
}

// The card "What I understood" as the phone shows it, once it holds goal.
func (self *userBot14Dana) card(t testing.TB, agent *userParAgent, goal string) *sidecar.HarnessRunCard {
	t.Helper()
	card := &sidecar.HarnessRunCard{}
	awaitPassiveVaultT3(t, self.ctx, "what the agent understood, on the phone", func(context.Context) (bool, error) {
		raw, err := self.notes.phone.view.RunCard(agent.id)
		if err != nil {
			return false, err
		}
		*card = sidecar.HarnessRunCard{}
		return json.Unmarshal([]byte(raw), card) == nil && card.Goal == goal, nil
	})
	return card
}

// Waits until the phone shows the agent's last word, and that its turn ended.
func awaitUserBot14Said(t testing.TB, feed *userParFeed, text string) {
	t.Helper()
	feed.await(t, "the agent's last word on the phone", func(events []*sidecar.HarnessEvent) bool {
		said := slices.IndexFunc(events, func(event *sidecar.HarnessEvent) bool {
			return event.Type == sidecar.HarnessEventMessageEnd && event.Message() != nil && event.Message().Role() == sidecar.HarnessPiRoleAssistant && event.Message().Text() == text
		})
		return 0 <= said && 0 <= userParIndex(events, said, sidecar.HarnessEventAgentSettled, "")
	})
}

// The system text of a request, with Dana's instructions in it.
func (self *userBot14Dana) checkSystem(t testing.TB, call *computetest.ScriptedCall, strong bool) {
	t.Helper()
	text := call.Request.Messages[0].Text()
	if call.Request.Messages[0].Role != sidecar.InferRoleSystem || !strings.Contains(text, self.standing) {
		t.Errorf("%s began without Dana's instructions", call.Name)
	}
	// what the strong harness asks of a plan and of a last message, which it leaves to a weak harness's model
	for _, asked := range []string{"ask only what blocks you", "what was done and checked, what was decided for the person, and what you offer next"} {
		if strings.Contains(text, asked) != strong {
			t.Errorf("%s was asked %q: %t, want %t", call.Name, asked, !strong, strong)
		}
	}
}

// Steps 1 and 2. A write before the plan is refused. The plan's goal, what Dana would expect with it and what is unclear
// show on her phone before anything is written; the agent asks which release, and goes on with the one she picks.
func (self *userBot14Dana) testRelease(t testing.TB) {
	t.Helper()
	const prompt, path = "Tidy up the release notes.", "notes/2.3.md"
	desk, notes := self.desk, self.notes
	release := &userParQuestion{header: "Release", text: "Which release?", choices: []string{"2.4", "2.3", "2.2"}}
	approves := &userParQuestion{header: "Release", text: "May I tidy all of them?", choices: []string{"Approve", "Only the newest"}}
	goal, done := desk.canary("Release notes that read well"), desk.canary("The release Dana means is tidy and leads to the changelog")
	later := []sidecar.HarnessCardLater{{Text: "Link the changelog", Why: "the notes should lead to it", Kind: "do"}, {Text: "Tidy the other releases", Why: "only one is asked for", Kind: "offer"}}
	last := "Done: the 2.3 notes are tidy, and they link the changelog.\nDecided: 2.3, as you picked.\nI can also tidy the other releases."
	asking := computetest.NewScriptedStall(0)
	defer asking.Release()
	script := desk.script(t,
		notes.prompted(prompt, userBot14Edit(t, "early", path, userBot14Fixes, userBot14Tidy)),
		notes.then("early", userBot12Does(userBot9Call(t, "understood", sidecar.AgentToolWorkPlan, userBot14Intent(goal, done, slices.Sorted(maps.Keys(self.files)),
			map[string]any{"ask": prompt, "later": later, "unclear": []map[string]string{{"text": "Which release Dana means", "question": release.text}}})))),
		notes.then("understood", userBot12Does(approves.call(t, "ask-approve"))),
		notes.then("ask-approve", userBot12Does(release.call(t, "ask-release"))),
		notes.then("ask-release", &computetest.ScriptedTurn{Stall: asking, Text: []string{"I go on once you pick a release."}}),
		notes.told(release.answered(1), userBot12Does(userBot14Edit(t, "tidy", path, userBot14Fixes, userBot14Tidy))),
		notes.then("tidy", userBot12Said(last)))
	from := notes.prompt(t, prompt)
	notes.awaitStall(self.ctx, t, asking)

	card := self.card(t, notes.userParAgent, goal)
	if card.Ask != prompt || card.Done != done || card.WorkRevision == 0 || !slices.Equal(card.FirstPass, []string{"work"}) || !slices.Equal(card.Later, later) ||
		len(card.Unclear) != 1 || card.Unclear[0].Text != "Which release Dana means" || card.Unclear[0].Question != release.text {
		t.Errorf("the phone shows what the agent understood as %+v", card)
	}
	request := notes.shown(t, "ask-release", release)
	events := notes.feed.shown()
	if early := userParCallOf(t, events, from, "early"); !early.failed || !strings.Contains(early.text, userBot14First) {
		t.Errorf("a write before the plan answered %q", early.text)
	}
	// a question that would read as an approval never reaches Dana
	if refused := userParCallOf(t, events, from, "ask-approve"); !refused.failed {
		t.Errorf("a question that offers Approve answered %q", refused.text)
	}
	checkUserParAsked(t, notes.userParAgent, from, "ask-release", request)
	notes.awaitActivity(self.ctx, t, "one question under Needs you", func(run *sidecar.HarnessRunActivity) bool {
		return run.Activity != nil && run.Activity.NeedsYou == 1
	})
	self.checkFiles(t)
	self.checkSystem(t, script.request(t, 0), true)
	asking.Release()
	notes.settled(t, from)

	from = len(notes.feed.shown())
	if err := notes.phone.answer(notes.userParAgent, request, 1); err != nil {
		t.Fatalf("pick the release on the phone: %v", err)
	}
	if answer := awaitUserParAnswer(t, notes.phoneFeed, request); answer.Source != sidecar.HarnessQuestionPerson {
		t.Errorf("the question ended as %+v", answer)
	}
	checkUserBot10End(t, notes.settled(t, from), from, userBot10Passed("files parse ("+path+")"))
	if heard := userParHeard(script.request(t, 5), userParAnswered); !slices.Equal(heard, []string{release.answered(1)}) {
		t.Errorf("the agent heard %q", heard)
	}
	self.changed(path, userBot14Fixes, userBot14Tidy)
	self.checkFiles(t)
	awaitUserBot14Said(t, notes.phoneFeed, last)
	notes.awaitShown(t, 0)
	if notes.Run().Tainted() {
		t.Error("Dana's answer tainted the run")
	}
}

// Also. A prompt after /plan writes nothing until Dana taps Go on the card of its plan. She does it in the laptop's app,
// since of a run's dialogs the link brings her phone a failed model's and a disclosure's alone.
func (self *userBot14Dana) testPlanFirst(t testing.TB) {
	t.Helper()
	const body, path, heading, opening = "Give the 2.4 notes a better opening.", "notes/2.4.md", "Release 2.4 of the orchard", "What 2.4 brings to the orchard"
	desk, notes := self.desk, self.notes
	goal, done := desk.canary("An opening people read on from"), desk.canary("The first line says what 2.4 brings")
	const last = "Done: the 2.4 notes open with what the release brings."
	script := desk.script(t,
		notes.told(body, userBot12Does(userBot14Edit(t, "eager", path, heading, opening))),
		notes.then("eager", userBot12Does(userBot9Call(t, "plan-opening", sidecar.AgentToolWorkPlan, userBot14Intent(goal, done, []string{path}, nil)))),
		notes.told("The person selected Go.", userBot12Does(userBot14Edit(t, "opened", path, heading, opening))),
		notes.then("opened", userBot12Said(last)))
	from := notes.prompt(t, "/plan "+body)
	var review *sidecar.HarnessUiRequest
	notes.feed.await(t, "the plan's card in the app", func(events []*sidecar.HarnessEvent) bool {
		for _, event := range events {
			if event.Type == sidecar.HarnessEventUiRequest && strings.HasPrefix(event.UiRequest().Title, "Review the plan\n") {
				review = event.UiRequest()
			}
		}
		return review != nil
	})
	if review.Method != sidecar.HarnessUiSelect || !slices.Equal(review.Options, []string{"Go", "Steer", "Stop"}) || !strings.Contains(review.Title, goal) || !strings.Contains(review.Title, done) {
		t.Errorf("the app's card of the plan is %+v", review)
	}
	if eager := userParCallOf(t, notes.feed.shown(), from, "eager"); !eager.failed || !strings.Contains(eager.text, "planning is read-only") {
		t.Errorf("a write before Go answered %q", eager.text)
	}
	self.checkFiles(t)
	if err := desk.laptop.view.RespondUi(review.Id, `{"value":"Go"}`); err != nil {
		t.Fatalf("tap Go in the app: %v", err)
	}
	checkUserBot10End(t, notes.settled(t, from), from, userBot10Passed("files parse ("+path+")"))
	if heard := userParHeard(script.request(t, 2), "The person selected Go."); len(heard) != 1 {
		t.Errorf("the agent heard of Go %d times", len(heard))
	}
	self.changed(path, heading, opening)
	self.checkFiles(t)
	awaitUserBot14Said(t, notes.phoneFeed, last)
}

// Step 3. What Dana tells one run to do from now on is remembered in her own words, shown with Undo, and listed with its
// source. Words she never said are not.
func (self *userBot14Dana) testRemember(t testing.TB) {
	t.Helper()
	const path, why, how = "notes/2.4.md", "the 1.x releases are closed", "Leave every 1.x file as it is"
	desk, notes := self.desk, self.notes
	prompt := self.rule + ". Tidy the 2.4 notes too."
	note := func(id, text string) *computetest.ScriptedToolCall {
		return userBot9Call(t, id, sidecar.HarnessToolMemoryNote, map[string]any{"text": text, "why": why, "how": how, "source": "latest"})
	}
	desk.script(t,
		notes.prompted(prompt, userBot9Call(t, "plan-tidy", sidecar.AgentToolWorkPlan, userBot14Intent("The 2.4 notes are as tidy as those of 2.3", "2.4 reads as 2.3 does", []string{path}, nil))),
		notes.then("plan-tidy", userBot12Does(note("made-up", "Always push straight to main"), note("said", self.rule))),
		notes.then("said", userBot12Does(userBot14Edit(t, "tidy-2.4", path, userBot14Fixes, userBot14Tidy))),
		notes.then("tidy-2.4", userBot12Said("Done: the 2.4 notes are tidy, and I leave the 1.x notes alone.")))
	phoneFrom, from := len(notes.phoneFeed.shown()), notes.prompt(t, prompt)
	events := notes.settled(t, from)
	checkUserBot10End(t, events, from, userBot10Passed("files parse ("+path+")"))
	if madeUp := userParCallOf(t, events, from, "made-up"); !madeUp.failed {
		t.Errorf("a preference Dana never said answered %q", madeUp.text)
	}
	if said := userParCallOf(t, events, from, "said"); said.failed || !strings.Contains(said.text, "pending") {
		t.Errorf("Dana's preference answered %q", said.text)
	}
	self.changed(path, userBot14Fixes, userBot14Tidy)
	self.checkFiles(t)

	shown := notes.phoneFeed.await(t, "the turn's end on the phone", func(events []*sidecar.HarnessEvent) bool {
		return 0 <= userParIndex(events, phoneFrom, sidecar.HarnessEventAgentEnd, "")
	})
	remembered := []sidecar.HarnessMemoryEntry{}
	if !shown[userParIndex(shown, phoneFrom, sidecar.HarnessEventAgentEnd, "")].Decode("remembered", &remembered) || len(remembered) != 1 || remembered[0].Text != self.rule {
		t.Fatalf("the phone's run remembered %+v", remembered)
	}
	notes.console.await(t, "what was remembered, with its Undo", func(screen string) bool {
		return strings.Contains(screen, "Remembered: "+self.rule+" · Undo in Settings › Memory")
	})
	preferences := func(memory *sidecar.HarnessMemory) []sidecar.HarnessMemoryEntry {
		return slices.DeleteFunc(slices.Clone(memory.Entries), func(entry sidecar.HarnessMemoryEntry) bool { return entry.Kind != "preference" })
	}
	memory := awaitUserBot12Memory(self.ctx, t, notes.phone.view, "the preference in Settings on the phone", func(memory *sidecar.HarnessMemory) bool {
		return 0 < len(preferences(memory))
	})
	kept := preferences(memory)
	if len(kept) != 1 || kept[0].Id != remembered[0].Id || kept[0].Text != self.rule || kept[0].Why != why || kept[0].How != how || kept[0].Run != notes.Run().Id() {
		t.Fatalf("Settings lists %+v", kept)
	}
	self.kept = kept[0]
}

// The preference's source is Dana's own message in her signed run.
func (self *userBot14Dana) checkSource(t testing.TB, view *sidecar.SessionRunView) {
	t.Helper()
	for _, node := range view.Nodes {
		item := &sidecar.HarnessPiEntry{}
		if node.Body == nil || json.Unmarshal(node.Body.GetItem(), item) != nil || item.Id() != self.kept.Source {
			continue
		}
		if message := item.Message(); message == nil || message.Role() != sidecar.HarnessPiRoleUser || !strings.HasPrefix(message.Text(), self.rule) {
			t.Error("the preference's source is another message than Dana's")
		}
		return
	}
	t.Errorf("the signed run holds no message %s, the preference's source", self.kept.Source)
}

// Steps 3 and 4. A new session begins with the preference. Its context passes its trigger, and the summary holds both of
// Dana's messages as she wrote them, and the goal. The check grades the result against them. It answers the check of the
// signed run, for the end of the case.
func (self *userBot14Dana) testLongRun(t testing.TB) func() {
	t.Helper()
	const path, closed = "history.md", "notes/1.9.md"
	desk := self.desk
	first := desk.canary("Read what the old pages say of syncing") + ". Keep every date as it is written."
	second := desk.canary("Now write the history of syncing as a file") + ", the newest first."
	goal, done := desk.canary("One history of syncing"), desk.canary("Each release that changed syncing is there with its date")
	summary := desk.canary("The first old pages are read. Syncing changed in 2.1 and in 2.3.")
	entry := desk.canary("2.3, 4 March 2025: syncing resumes where it stopped.")
	offer := []sidecar.HarnessCardLater{{Text: "Chart the sync times", Why: "the pages hold them", Kind: "offer"}}
	last := "Done: the history of syncing is written and checked, the newest first.\nDecided for you: nothing.\nI can also chart the sync times."
	page := func(index int) string { return fmt.Sprintf("old/page-%02d.md", index) }
	files, makes := map[string]string{closed: self.files[closed]}, []string{path}
	for index := range userBot14Pages {
		text := strings.Builder{}
		text.WriteString(desk.canary(fmt.Sprintf("Old page %02d", index)) + "\n")
		for line := 1; text.Len() < userBot14PageBytes; line++ {
			fmt.Fprintf(&text, "Sync %04d of page %02d took %d seconds.\n", line, index, 1+desk.random.IntN(90))
		}
		files[page(index)] = text.String()
		makes = append(makes, page(index))
	}
	agent := self.memory.open(self.ctx, t, "dana-history", userBot14Tight, files)
	self.notes.phone.follow(t)
	phoneFeed := newUserParFeed(self.ctx, desk.settings, agent.id)
	defer self.notes.phone.view.AddListener(phoneFeed).Close()

	// only a request that carries the preference is answered
	script := desk.script(t, agent.told(self.rule, userBot12Does(userParRead("page-first", page(0)))),
		agent.then("page-first", userBot12Said("Syncing changed in 2.1.")))
	agent.settled(t, agent.prompt(t, first))
	self.checkSystem(t, script.request(t, 0), true)

	desk.script(t, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: agent.model, UserText: "Summarize the conversation above"},
		Text: []string{summary}, Usage: &sidecar.InferUsage{InputTokens: 30_000, OutputTokens: 40}})
	reader := &userBot9Reader{userParAgent: agent, ctx: self.ctx}
	defer reader.close()
	reader.begin(t, second, desk.script, sidecar.AgentToolWorkPlan, userBot14Intent(goal, done, makes, map[string]any{"ask": second, "later": offer}))
	var request *computetest.ScriptedCall
	for index := 1; index < userBot14Pages; index++ {
		if request = reader.step(t, "read", map[string]any{"path": page(index)}); userBot9Holds(request, summary) {
			break
		}
	}
	held := ""
	for _, message := range request.Request.Messages {
		if text := message.Text(); strings.Contains(text, summary) {
			held = text
		}
	}
	if held == "" {
		t.Fatalf("after %d reads no summary took the older turns' place", reader.count)
	}
	for what, text := range map[string]string{"the section": "The person's words\n", "Dana's first message": first, "Dana's second message": second,
		"the plan": "The agent's plan\n", "the goal": goal, "what done means": done} {
		if !strings.Contains(held, text) {
			t.Errorf("the summary lacks %s:\n%.3000s", what, held)
		}
	}
	if ended := userParIndex(agent.feed.shown(), reader.from, sidecar.HarnessEventCompactionEnd, ""); ended < 0 {
		t.Error("the app does not show that the context was summarized")
	}
	if userBot9HasCall(request, "page-first") {
		t.Error("the summary did not take the first page's place")
	}

	reader.step(t, "write", map[string]any{"path": path, "content": "# Syncing\n\n" + entry + "\n"})
	graded := desk.script(t, userBot12Grade(t, userBot14Tight, entry, ""))
	reader.lastWord(t, last)
	checkUserBot10End(t, agent.feed.shown(), reader.from, userBot10Passed("files parse ("+path+"), verified 6 criteria against the cited evidence"))
	grading := graded.request(t, 0).Request.Messages
	asked := grading[len(grading)-1].Text()
	for what, text := range map[string]string{"Dana's words": second, "her first message": first, "the goal": goal, "what done means": done, "the result": last, "the file": entry} {
		if !strings.Contains(asked, text) {
			t.Errorf("the check was not given %s", what)
		}
	}
	awaitUserBot14Said(t, phoneFeed, last)
	if card := self.card(t, agent, goal); !slices.Equal(card.Later, offer) {
		t.Errorf("the phone's card offers %+v", card.Later)
	}
	if data, err := os.ReadFile(filepath.Join(agent.workspace, closed)); err != nil || string(data) != files[closed] {
		t.Errorf("the 1.x notes hold %q, %v", data, err)
	}
	runId := agent.Run().Id()
	agent.finish(t)
	return func() {
		t.Helper()
		record := desk.recorded(self.ctx, t, runId, desk.laptop.record(self.ctx, t, runId, agent.model))
		record.checkCalls(t, "page-first", reader.lastId)
		if whole := record.results["page-first"]; !strings.Contains(whole, files[page(0)]) {
			t.Errorf("the record keeps %d bytes of the page the summary replaced", len(whole))
		}
	}
}

// Lets the held call go and ends the run with text, whose check asks for more answers of the script than a reader's own.
func (self *userBot9Reader) lastWord(t testing.TB, text string) {
	t.Helper()
	self.machine.desk.script(t, self.then(self.lastId, userBot12Said(text)))
	self.held.Release()
	self.settled(t, self.from)
}

// Also. A weak harness offers its model the plan's fields and takes a write without them. Its run begins with Dana's
// preferences too, while she keeps them.
func (self *userBot14Dana) testWeak(t testing.TB, name string, remembers bool) {
	t.Helper()
	const prompt, path = "Count the jars in the cellar.", "jars.md"
	agent := self.memory.open(self.ctx, t, name, userBot14Weak, nil)
	writeId := "write-" + name
	script := self.desk.script(t,
		agent.prompted(prompt, userBot9Call(t, writeId, "write", map[string]any{"path": path, "content": "There are 31 jars.\n"})),
		agent.then(writeId, userBot12Said("There are 31 jars.")))
	from := agent.prompt(t, prompt)
	events := agent.settled(t, from)
	if write := userParCallOf(t, events, from, writeId); write.failed {
		t.Errorf("a weak harness refused a write without a plan: %s", write.text)
	}
	checkUserBot10End(t, events, from, userBot10Passed("files parse ("+path+")"))
	request := script.request(t, 0)
	self.checkSystem(t, request, false)
	if userBot9Holds(request, self.rule) != remembers {
		t.Errorf("%s began with Dana's preference: %t, want %t", name, !remembers, remembers)
	}
	offered := slices.IndexFunc(request.Request.Tools, func(tool *sidecar.InferTool) bool { return tool.Name == sidecar.AgentToolWorkPlan })
	if offered < 0 {
		t.Fatal("a weak harness offers no work_plan")
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(request.Request.Tools[offered].Schema, &schema); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"ask", "done", "first_pass", "later", "unclear", "deadline"} {
		if schema.Properties[field] == nil || slices.Contains(schema.Required, field) {
			t.Errorf("a weak harness's work_plan offers %s: %t, requires it: %t", field, schema.Properties[field] != nil, slices.Contains(schema.Required, field))
		}
	}
	agent.finish(t)
}

// Holds. Dana undoes the preference on her phone, and the next run goes without it.
func (self *userBot14Dana) undo(t testing.TB) {
	t.Helper()
	holds := func(memory *sidecar.HarnessMemory) bool {
		return slices.ContainsFunc(memory.Entries, func(entry sidecar.HarnessMemoryEntry) bool { return entry.Id == self.kept.Id })
	}
	if left := self.memory.edit(t, func(edit *sidecar.HarnessMemoryEdit) { edit.Entry = self.kept.Id }); holds(left) {
		t.Fatal("the phone still lists the preference Dana undid")
	}
	awaitUserBot12Memory(self.ctx, t, self.desk.laptop.view, "the laptop to lose the preference Dana undid", func(memory *sidecar.HarnessMemory) bool {
		return !holds(memory)
	})
}

// The shared close of one of BOT-14's cases at the desk.
func newUserBot14Close(t *testing.T) *userParDeskClose {
	t.Helper()
	return newUserParDeskClose(t, "BOT-14", "default", &userParDeskReads{
		Once:   "the models' script holds each turn to one request, and a turn left over fails the desk (withUserParDesk)",
		Money:  "the models run on Dana's own machines and the world has no broker, so nothing can be charged",
		Record: "Dana's second device opens the signed runs and checks their calls and what was decided in them (userParDesk.recorded)",
		Screen: "each step compares the phone's card, the app, the console or the program's page with what the agent asked, decided and kept",
	})
}

// Dana's words lead each run of hers: what an agent understood of them, what it asks her, and what it keeps.
func TestE2eUserBot14(t *testing.T) {
	args := &userParDeskArgs{Who: "dana", Close: newUserBot14Close(t), Models: userBot14Models(), Device: func(settings *sidecar.SidecarSettings) {
		settings.Skill.StatusMinInterval = time.Second
	}}
	withUserParDesk(t, "BOT-14", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		phone := desk.openPhone(ctx, t)
		defer phone.close(t)
		dana := &userBot14Dana{ctx: ctx, desk: desk, memory: &userBot12Dana{desk: desk, phone: phone.view},
			standing: desk.canary("Write dates as 22 December 2026"), rule: desk.canary("Never touch the 1.x notes"), files: map[string]string{
				"CHANGELOG.md": desk.canary("2.4, 2.3 and 2.2 are out") + "\n",
				"notes/1.9.md": desk.canary("Release 1.9 of the orchard") + "\n\n" + userBot14Fixes + "\n",
				"notes/2.2.md": desk.canary("Release 2.2 of the orchard") + "\n\n" + userBot14Fixes + "\n",
				"notes/2.3.md": desk.canary("Release 2.3 of the orchard") + "\n\n" + userBot14Fixes + "\n",
				"notes/2.4.md": desk.canary("Release 2.4 of the orchard") + "\n\n" + userBot14Fixes + "\n",
			}}
		dana.writeInstructions(t)
		dana.notes = &userParNotes{userParAgent: dana.memory.open(ctx, t, "dana-notes", userBot14Strong, dana.files), ctx: ctx, desk: desk, phone: phone,
			idCalls: map[string]*sidecar.HarnessQuestionRequest{}}
		dana.notes.phoneFeed = newUserParFeed(ctx, desk.settings, dana.notes.id)
		defer phone.view.AddListener(dana.notes.phoneFeed).Close()
		phone.follow(t)
		dana.notes.console = desk.laptop.console(ctx, t, dana.notes.userParAgent)

		dana.testRelease(t)
		dana.testPlanFirst(t)
		dana.testRemember(t)
		desk.outage(ctx, t, desk.vaultId, userBot12Path)
		// the console's Needs you pill takes an answer by the arrows and Enter
		dana.notes.testBothDevices(t)
		dana.notes.console.close(t)
		runId, model := dana.notes.Run().Id(), dana.notes.model
		dana.notes.finish(t)

		checkLong := dana.testLongRun(t)
		dana.testWeak(t, "dana-jars", true)
		dana.undo(t)
		dana.testWeak(t, "dana-jars-later", false)

		view := desk.laptop.record(ctx, t, runId, model)
		desk.recorded(ctx, t, runId, view).checkCalls(t, "understood", "ask-release", "tidy", "opened", "said", "ask-order")
		dana.checkSource(t, view)
		checkLong()
	})
}
