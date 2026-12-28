//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCOPE-10: a prompt of Dana's becomes one program, the agents it launches belong to its run, and what she does to it
// herself is another version. Cleo, on a network of her own, imports its file with the history left in it, reads it,
// trusts it and schedules it. The desk is program_world_test.go's, the shared page's world program_share_test.go's.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	scope10Lead   = "stage-lead"
	scope10Doors  = "doors-helper"
	scope10Sound  = "sound-helper"
	scope10Name   = "Plan the stage times for the Friday tasting"
	scope10Prompt = scope10Name + "\nHave one helper check the doors and one the sound."
	// what the helpers are asked, and what only the run's history holds
	scope10DoorsTask   = "Say when the hall opens its doors."
	scope10SoundTask   = "Say when the sound check starts."
	scope10DoorsAnswer = "The doors open at a quarter to seven."
	scope10SoundAnswer = "The sound check starts at half past five."
	scope10LeadAnswer  = "Doors at a quarter to seven, sound check at half past five."
	// what Dana writes into the program afterwards
	scope10Description      = "Keeps the stage times and mails them to the crew."
	scope10LeadInstructions = "Mail the crew the stage times, each on a line of its own."
	scope10SoundInstruction = "Check the sound times against the hall's plan."
	// Cleo's scheduled run
	scope10InsideSubject  = "Stage times"
	scope10OutsideSubject = "Stage times, for the caterer"
	scope10InsideText     = "Doors open at a quarter to seven on Friday."
	scope10OutsideText    = "The caterer can load in from four."

	scope10DanaDesk  = "Dana's desk"
	scope10DanaPhone = "Dana's phone"
	scope10CleoDesk  = "Cleo's desk"
	scope10CleoPhone = "Cleo's phone"
)

// One person's own device: its app, the vault it writes and the models that answer it. A computer has a terminal beside
// the app; on a phone every act is the app's.
type scope10Desk struct {
	name     string
	terminal *userReviewTerminal
	writer   *sidecar.SidecarRecord
	vault    sidecar.Id
	engine   *computetest.ScriptedModel
}

// SCOPE-10 on the hosted stack. Dana's prompt is one program from its start, its launches stay in its run, and her star
// and her edit are versions of their own. Cleo's import brings the agents and the instructions without the history, runs
// nothing by itself, and once she trusted and scheduled it, sends what she approved and holds what she didn't.
func TestE2eUserScope10(t *testing.T) {
	qualification := qualifyUserReview(t, "SCOPE-10", 3)
	closing := closeUserReviewSends(t, "SCOPE-10")
	withProgramWorld(t, func(t testing.TB, ctx context.Context, world *programWorld) {
		dana := newScope10Owner(ctx, t, world)
		id := dana.begin(ctx, t)
		// evs took a version of her program and its answer is lost: the store holds each version once
		saved := qualification.disturb(t, world.world, userLostPush(1, dana.vault))
		dana.edit(ctx, t, id)
		saved()
		path := filepath.Join(t.TempDir(), "stage.agentx")
		dana.export(ctx, t, id, path)

		cleo := &scope10Desk{name: scope10CleoDesk, terminal: world.terminal, writer: world.writer, vault: world.vault, engine: world.model}
		cleo.terminal.serve(t, sidecar.ProgramImportDaemonMethods(cleo.terminal.daemon))
		// one import is one program, though the answer to the push of it is lost
		took := qualification.disturb(t, world.world, userLostPush(1, cleo.vault))
		imported := cleo.importFile(ctx, t, path, scope10RunAgents())
		took()
		cleo.trust(ctx, t, imported, scope10RunAgents())

		scope10Scheduled(ctx, t, world, cleo.version(ctx, t, imported).Program, qualification)

		closing.Effects().Read(irevMessage, func(ctx context.Context) ([]string, error) {
			subjects, err := world.subjects(ctx)
			if err != nil {
				return nil, err
			}
			page, err := world.mailbox.Mail.ListAddress(ctx, world.sender, nil)
			if err != nil {
				return nil, err
			}
			for _, entry := range page.Entries {
				// the sender's own copy of what went to the crew is no second message
				if subject := entry.Entry.GetSubject(); entry.RepoId == world.mailbox.MailboxId && subject == scope10OutsideSubject {
					subjects = append(subjects, subject)
				}
			}
			return subjects, nil
		})
		for kind, texts := range map[string][]string{
			"a prompt": {scope10Name}, "an answer in the history": {scope10LeadAnswer}, "a program's instructions": {scope10LeadInstructions, scope10SoundInstruction},
			"a program's description": {scope10Description}, "a subject": {scope10OutsideSubject}, "a message": {scope10OutsideText},
		} {
			for _, text := range texts {
				closing.Plant(closing.currentCapture(), kind, text)
			}
		}
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// Dana's desk, on a network of her own beside Cleo's.
func newScope10Owner(ctx context.Context, t testing.TB, world *programWorld) *scope10Desk {
	t.Helper()
	network, err := world.world.AddNetwork(ctx, "dana-stage", 1, func(_ string, settings *sidecar.SidecarSettings) { settings.Attest.FetchBaseUrls = nil })
	if err != nil {
		t.Fatal(err)
	}
	vault, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world.world, network, vault)
	return openScope10Desk(ctx, t, scope10DanaDesk, network.Owner(), world.directory, "dana", vault, userProgramWriter(ctx, t, network.Owner()), world.model)
}

// Opens name's app and terminal on device, whose daemon exports programs.
func openScope10Desk(ctx context.Context, t testing.TB, name string, device *sidecart3.T3Device, directory, instance string, vault sidecar.Id,
	writer *sidecar.SidecarRecord, engine *computetest.ScriptedModel) *scope10Desk {
	t.Helper()
	userProgramHarness(t, device.Sidecar(), engine)
	desk := &scope10Desk{name: name, terminal: newUserReviewTerminal(t, ctx, directory, instance, device.Sidecar()), writer: writer, vault: vault, engine: engine}
	desk.terminal.serve(t, sidecar.ProgramExportDaemonMethods(desk.terminal.daemon), sidecar.ProgramImportDaemonMethods(desk.terminal.daemon))
	return desk
}

// 1. Dana prompts a new agent in her app. The prompt is one program before the model has answered; the two helpers the
// agent launches run in it and write no version; her star is a version of its own. It answers the program.
func (self *scope10Desk) begin(ctx context.Context, t testing.TB) sidecar.Id {
	t.Helper()
	if versions := self.versions(ctx, t); len(versions) != 0 {
		t.Fatalf("%s starts with %d programs", self.name, len(versions))
	}
	opened, err := json.Marshal(map[string]any{"name": scope10Lead, "model": irevWorker,
		"tools": []string{"read", sidecar.AgentToolWorkPlan, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait}})
	if err != nil {
		t.Fatal(err)
	}
	agentId, err := self.terminal.view.NewAgent(string(opened))
	if err != nil {
		t.Fatal(err)
	}
	if versions := self.versions(ctx, t); len(versions) != 0 {
		t.Fatalf("an agent with no prompt is already a program: %d", len(versions))
	}
	agent := self.agent(t, scope10Lead)

	helper := func(name, task string) map[string]any {
		return map[string]any{"name": name, "model": irevWorker, "instructions": task, "tools": []string{"read"}}
	}
	call := func(match *computetest.ScriptedMatch, id, tool string, args any) *computetest.ScriptedTurn {
		match.Model = irevWorker
		return &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{dueCall(t, id, tool, args)}}
	}
	say := func(match *computetest.ScriptedMatch, text string) *computetest.ScriptedTurn {
		return &computetest.ScriptedTurn{Match: match, Text: []string{text}}
	}
	stall := computetest.NewScriptedStall(0)
	defer stall.Release()
	// the Harness holds a prompt's first launch until the plan says what was understood
	first := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevWorker, AfterUserText: scope10Name}, ToolCalls: userReviewPlan(t, "plan-stage", scope10Name), Stall: stall}
	// a helper answers unattended, so this device's default review reads its answer once
	reviewed := func() *computetest.ScriptedTurn { return say(&computetest.ScriptedMatch{Model: irevJudge}, irevPass) }
	turns := []*computetest.ScriptedTurn{
		first,
		call(&computetest.ScriptedMatch{AfterToolCallId: "plan-stage"}, "launch-doors", sidecar.HarnessToolAgentLaunch, helper(scope10Doors, scope10DoorsTask)),
		call(&computetest.ScriptedMatch{AfterToolCallId: "launch-doors"}, "launch-sound", sidecar.HarnessToolAgentLaunch, helper(scope10Sound, scope10SoundTask)),
		call(&computetest.ScriptedMatch{AfterToolCallId: "launch-sound"}, "wait-doors", sidecar.HarnessToolAgentWait, map[string]any{"agent": scope10Doors}),
		call(&computetest.ScriptedMatch{AfterToolCallId: "wait-doors"}, "wait-sound", sidecar.HarnessToolAgentWait, map[string]any{"agent": scope10Sound}),
		say(&computetest.ScriptedMatch{Model: irevWorker, AfterToolCallId: "wait-sound"}, scope10LeadAnswer),
		say(&computetest.ScriptedMatch{Model: irevWorker, AfterUserText: scope10DoorsTask}, scope10DoorsAnswer), reviewed(),
		say(&computetest.ScriptedMatch{Model: irevWorker, AfterUserText: scope10SoundTask}, scope10SoundAnswer), reviewed(),
	}
	for _, turn := range turns {
		turn.Usage = &sidecar.InferUsage{InputTokens: 60, OutputTokens: 12}
	}
	callCount := len(self.engine.Calls())
	if err := self.engine.Script(turns...); err != nil {
		t.Fatal(err)
	}
	if err := self.terminal.view.Prompt(agentId, scope10Prompt); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stall.Reached():
	case <-ctx.Done():
		t.Fatalf("the prompt never reached the model: %v", ctx.Err())
	}
	versions := self.versions(ctx, t)
	if len(versions) != 1 {
		t.Fatalf("the prompt started %d programs", len(versions))
	}
	started := versions[0]
	program := started.Program
	if program.Kind != sidecar.ProgramKindPrompt || program.Name != scope10Name || program.Entry != scope10Lead || !program.Trusted || program.Favorite ||
		started.Replaces != nil || started.Source != sidecar.RecordSourceObserved || len(program.Agents) != 1 || program.Agents[0].Spec.Name != scope10Lead || len(program.Edges) != 0 {
		t.Fatalf("the program the prompt started: %+v, version %+v", program, started)
	}
	stall.Release()
	if turn := self.terminal.turn(t, ctx, agent); turn.reason != sidecar.HarnessStopEnded {
		t.Fatalf("the agent ended with %q: %s", turn.reason, turn.message)
	}
	if count := len(self.engine.Calls()) - callCount; count != len(turns) || self.engine.Remaining() != 0 {
		t.Fatalf("the prompt took %d model calls of %d, and left %d turns", count, len(turns), self.engine.Remaining())
	}

	// the launches stand in the run: three runs of one program, and still its first version
	if versions := self.versions(ctx, t); len(versions) != 1 || versions[0].EntryId != started.EntryId || self.programEntryCount(ctx, t) != 1 {
		t.Fatalf("the launches wrote %d program entries for %d programs", self.programEntryCount(ctx, t), len(versions))
	}
	store := self.store(t)
	runs := []sidecar.Id{agent.Run().Id()}
	_, entries := userProgramPi(ctx, t, self.writer, runs[0])
	for _, entry := range entries {
		if link := entry.Link(); link != nil && link.To == "child" {
			runs = append(runs, link.RunId)
		}
	}
	if len(runs) != 3 {
		t.Fatalf("the agent's session links %d launches, not 2", len(runs)-1)
	}
	for _, run := range runs {
		if of, err := store.ProgramOfRun(ctx, run); err != nil || of == nil || *of != program.Id {
			t.Fatalf("run %s belongs to program %v, %v", run, of, err)
		}
	}
	var page *sidecar.ProgramPage
	defer func() {
		if t.Failed() && page != nil {
			shown, _ := json.Marshal(page)
			t.Logf("Dana's page of the program: %s", shown)
		}
	}()
	awaitPassiveVaultT3(t, ctx, "the run and its launches on the program's page", func(context.Context) (bool, error) {
		page = self.page(t, program.Id)
		return len(page.Nodes) == 3 && len(page.Edges) == 2 && len(page.Runs) == 1 && !page.Runs[0].Running, nil
	})
	names := slices.Sorted(slices.Values(page.Runs[0].Agents))
	if page.Runs[0].RunId != runs[0] || page.Runs[0].Entry != scope10Lead || !slices.Equal(names, []string{scope10Doors, scope10Sound, scope10Lead}) {
		t.Fatalf("the page's run: %+v", page.Runs[0])
	}
	for _, edge := range page.Edges {
		if edge.From != scope10Lead || edge.Kind != sidecar.ProgramEdgeLaunches || edge.To != scope10Doors && edge.To != scope10Sound {
			t.Fatalf("the page draws %+v", edge)
		}
	}
	output := self.terminal.run(t, ctx, "program", "show", program.Id.String())
	sayUserReview(self.name, "ur program show", output, scope10Name, scope10Lead+" launches "+scope10Doors, scope10Lead+" launches "+scope10Sound, "3 agents")
	sayUserReview(self.name, irevRuns, self.terminal.shown(), scope10LeadAnswer)

	// her own act is another version, which names the one it replaces
	self.terminal.run(t, ctx, "program", "favorite", program.Id.String())
	starred := self.version(ctx, t, program.Id)
	if starred.EntryId == started.EntryId || starred.Replaces == nil || *starred.Replaces != started.EntryId || starred.Source == sidecar.RecordSourceObserved ||
		!starred.Program.Favorite || starred.Program.Name != scope10Name || self.programEntryCount(ctx, t) != 2 {
		t.Fatalf("Dana's star left %+v, version %+v", starred.Program, starred)
	}
	return program.Id
}

// An agent of Dana's program as her file names it.
type scope10FileAgent struct {
	name         string
	tools        []string
	instructions string
}

// The agents of the version Dana's edit leaves. That program has no first prompt of its own, so hers stands under the
// entry agent's instructions.
func scope10EditedAgents() []scope10FileAgent {
	return []scope10FileAgent{
		{name: scope10Lead, tools: []string{"mail_send"}, instructions: scope10LeadInstructions + "\n\n" + scope10Prompt},
		{name: scope10Sound, tools: []string{"read"}, instructions: scope10SoundInstruction},
	}
}

// Those agents and the helper that only her run launched, which a file or a link of the program takes along.
func scope10RunAgents() []scope10FileAgent {
	return append(scope10EditedAgents(), scope10FileAgent{name: scope10Doors, tools: []string{"read"}, instructions: scope10DoorsTask})
}

// The names of agents.
func scope10Names(agents []scope10FileAgent) []string {
	names := []string{}
	for _, agent := range agents {
		names = append(names, agent.name)
	}
	return names
}

// The names a review sheet of an export or a share shows.
func scope10SheetNames(agents []sidecar.ProgramExportSheetAgent) []string {
	names := []string{}
	for _, agent := range agents {
		names = append(names, agent.Name)
	}
	return names
}

// Dana writes the program's instructions in her app, over the version she read there. Then it takes its mail tool and a
// second agent, which no surface but a model's reviewed draft adds, so its store saves them as that review does
// (sidecar/program_editor_review.go). Each is another version of hers.
func (self *scope10Desk) edit(ctx context.Context, t testing.TB, id sidecar.Id) {
	t.Helper()
	starred, programs := self.version(ctx, t, id), self.terminal.app.Programs()
	raw, err := programs.ReviewTrust(id.String())
	read := userReviewJson[sidecar.ProgramTrustReview](t, raw, err)
	raw, err = programs.SetInstructions(id.String(), read.Version.String(), "", scope10LeadInstructions, true)
	saved := userReviewJson[sidecar.ProgramInstructionsResult](t, raw, err)
	before := self.version(ctx, t, id)
	if !saved.Changed || saved.Reapprove || read.Version != starred.EntryId || before.EntryId != saved.Version || before.Replaces == nil || *before.Replaces != starred.EntryId ||
		before.Source == sidecar.RecordSourceObserved || before.Program.Agents[0].Spec.Instructions != scope10LeadInstructions || self.programEntryCount(ctx, t) != 3 {
		t.Fatalf("Dana's instructions, saved as %+v over %s, left version %+v", saved, read.Version, before)
	}
	edited := before.Program
	edited.Description = scope10Description
	edited.Agents[0].Role, edited.Agents[0].Spec.Tools = "Stage lead", []string{"mail_send"}
	edited.Agents = append(edited.Agents, sidecar.ProgramAgent{Role: "Sound checker", Spec: sidecar.HarnessAgentSpec{Name: scope10Sound,
		Profile: sidecar.HarnessProfileLocal, Model: irevWorker, Instructions: scope10SoundInstruction, Tools: []string{"read"}, SingleAttempt: true}})
	edited.Edges = []sidecar.ProgramEdge{{From: scope10Lead, To: scope10Sound, Kind: sidecar.ProgramEdgeLaunches}}
	if _, err := self.store(t).Put(ctx, &sidecar.ProgramPutArgs{Program: edited, Replaces: &before.EntryId, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("save Dana's edit: %v", err)
	}
	after := self.version(ctx, t, id)
	if after.Replaces == nil || *after.Replaces != before.EntryId || after.EntryId == before.EntryId || self.programEntryCount(ctx, t) != 4 {
		t.Fatalf("Dana's edit replaced %v, not %s", after.Replaces, before.EntryId)
	}
}

// Dana exports the program from her terminal and takes its history along: the file holds what her agents said.
func (self *scope10Desk) export(ctx context.Context, t testing.TB, id sidecar.Id, path string) {
	t.Helper()
	self.terminal.confirm(t, ctx, "History: included", "y", "program", "export", id.String(), "-o", path, "--history")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	checkScope10History(t, data, scope10LeadAnswer, scope10DoorsAnswer, scope10SoundAnswer)
}

// The file carries the run's history, with each agent's own words.
func checkScope10History(t testing.TB, data []byte, answers ...string) {
	t.Helper()
	members, err := computetest.ReadProgramArchive(data)
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Builder{}
	for _, member := range members {
		if !strings.HasPrefix(member.Header.Name, "sessions/") {
			continue
		}
		session, err := computetest.ReadPiSession(member.Data)
		if err != nil {
			t.Fatalf("%s: %v", member.Header.Name, err)
		}
		for _, entry := range session.Entries {
			words.WriteString(entry.Text + "\n")
		}
	}
	for _, answer := range answers {
		if !strings.Contains(words.String(), answer) {
			t.Fatalf("the file's history lacks %q:\n%s", answer, words.String())
		}
	}
}

// 2. Cleo reviews the file in her app and imports it at her terminal. She sees each of agents, its tools and that the history
// stays in the file. Her vault gains the definition alone, untrusted, and nothing of it runs or is scheduled. It answers
// the program she has now.
func (self *scope10Desk) importFile(ctx context.Context, t testing.TB, path string, agents []scope10FileAgent) sidecar.Id {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	source := hex.EncodeToString(digest[:])
	programs := self.terminal.app.Programs()
	raw, err := programs.ReviewImport(path)
	sheet := userReviewJson[sidecar.ProgramImportReview](t, raw, err)
	if sheet.Name != scope10Name || sheet.Description != scope10Description || sheet.FileKind != sidecar.ProgramKindPrompt || sheet.Entry != scope10Lead ||
		sheet.Sha256 != source || sheet.Trusted || sheet.Schedule != nil || !sheet.History.InFile || sheet.History.ByteCount == 0 || sheet.History.Imported || !sheet.History.Untrusted {
		t.Fatalf("the import sheet: %+v", sheet)
	}
	if !slices.EqualFunc(sheet.Agents, agents, func(shown sidecar.ProgramImportSheetAgent, want scope10FileAgent) bool {
		return shown.Name == want.name && slices.Equal(shown.Tools, want.tools) && !shown.ModelRefused
	}) {
		t.Fatalf("the import sheet's agents: %+v", sheet.Agents)
	}

	before, callCount := self.kinds(ctx, t), len(self.engine.Calls())
	harness, err := self.terminal.core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	agentCount := len(harness.Agents())
	var id sidecar.Id
	if self.onPhone() {
		raw, err := programs.Import(sheet.ReviewId, "")
		result := userReviewJson[sidecar.ProgramImportResult](t, raw, err)
		if result.Trusted || result.Source != source || result.Name != scope10Name {
			t.Fatalf("the app's import answered %+v", result)
		}
		id = result.ProgramId
	} else {
		id = tmpl18Imported(t, self.terminal.confirm(t, ctx, "untrusted, stay in the file and are not imported", "y", "program", "import", path))
	}
	after := self.kinds(ctx, t)
	for kind := range after {
		want := before[kind]
		if kind == sidecar.RecordKindProgram {
			want++
		}
		if slices.Contains(scope10RunKinds, kind) && after[kind] != want {
			t.Errorf("the import left %d entries of kind %d where %d stood", after[kind], kind, before[kind])
		}
	}
	if after[sidecar.RecordKindProgram] != before[sidecar.RecordKindProgram]+1 {
		t.Errorf("the import wrote %d program entries", after[sidecar.RecordKindProgram]-before[sidecar.RecordKindProgram])
	}
	for _, entry := range self.writer.Reader().Entries(self.vault) {
		for _, answer := range []string{scope10LeadAnswer, scope10DoorsAnswer, scope10SoundAnswer} {
			if strings.Contains(string(entry.Body), answer) {
				t.Errorf("%s's vault holds the file's history in an entry of kind %d", self.name, entry.Kind())
			}
		}
	}
	page := self.page(t, id)
	if row := page.Program; row.Trusted || row.Kind != sidecar.ProgramKindImported || row.Source != source || row.Name != scope10Name || row.Favorite ||
		len(page.Nodes) != len(agents) || len(page.Runs) != 0 || page.Schedule != nil || slices.Contains(page.Actions, "schedule") || !slices.Contains(page.Actions, "trust") {
		t.Fatalf("the imported program's page: %+v, %+v", row, page)
	}
	if count := len(self.engine.Calls()) - callCount; count != 0 || len(harness.Agents()) != agentCount || len(tmplSchedules(ctx, t, self.terminal.core)) != 0 {
		t.Fatalf("the import made %d model calls, %d agents and %d schedules", count, len(harness.Agents())-agentCount, len(tmplSchedules(ctx, t, self.terminal.core)))
	}
	draft, err := json.Marshal(&sidecar.ProgramPageScheduleRequest{Trigger: "daily 07:00", Zone: "UTC", Runner: self.terminal.core.Identity().SidecarId.String()})
	if err != nil {
		t.Fatal(err)
	}
	if answer, err := programs.ReviewSchedule(id.String(), string(draft)); err == nil || !strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("the program Cleo has not read took a schedule: %s, %v", answer, err)
	}
	return id
}

// What a run or a history would leave in a vault.
var scope10RunKinds = []sidecar.RecordKind{sidecar.RecordKindProgram, sidecar.RecordKindProgramSchedule, sidecar.RecordKindSessionEntry, sidecar.RecordKindSessionBlob,
	sidecar.RecordKindTranscript, sidecar.RecordKindToolCall, sidecar.RecordKindModelCall, sidecar.RecordKindBlob, sidecar.RecordKindRun}

// Cleo reads each agent's instructions as Dana wrote them, and trusts the program at her terminal, or in the app of a
// phone.
func (self *scope10Desk) trust(ctx context.Context, t testing.TB, id sidecar.Id, agents []scope10FileAgent) {
	t.Helper()
	raw, err := self.terminal.app.Programs().ReviewTrust(id.String())
	reading := userReviewJson[sidecar.ProgramTrustReview](t, raw, err)
	if reading.Trusted || !slices.EqualFunc(reading.Agents, agents, func(shown sidecar.ProgramTrustAgent, want scope10FileAgent) bool {
		return shown.Name == want.name && shown.Instructions == want.instructions
	}) {
		t.Fatalf("the instructions Cleo reads: %+v", reading.Agents)
	}
	for i, agent := range reading.Agents {
		sayUserReview(self.name, "the instructions of "+agent.Name, agent.Instructions, agents[i].instructions)
	}
	if self.onPhone() {
		if err := self.terminal.app.Programs().TrustVersion(id.String(), reading.Version.String()); err != nil {
			t.Fatalf("trust the program in the app: %v", err)
		}
	} else if output := self.terminal.confirm(t, ctx, scope10LeadInstructions, "y", "program", "trust", id.String()); !strings.Contains(output, "is trusted") {
		t.Fatalf("ur program trust answered: %s", output)
	}
	trusted := self.version(ctx, t, id)
	if !trusted.Program.Trusted {
		t.Fatal("the program Cleo trusted is untrusted")
	}
	if self.onPhone() {
		if page := self.page(t, id); !page.Program.Trusted || page.Description != scope10Description || len(page.Runs) != 0 {
			t.Fatalf("the page of the trusted program: %+v", page)
		}
		return
	}
	output := self.terminal.run(t, ctx, "program", "show", id.String())
	sayUserReview(self.name, "ur program show", output, scope10Description, "Runs\n  none")
}

// Cleo schedules program for the crew's address alone. Its run sends that message, holds the one to another address for
// her, and ends at the pause limit with that one unsent.
func scope10Scheduled(ctx context.Context, t testing.TB, world *programWorld, program *sidecar.Program, qualification *userReviewQualification) {
	t.Helper()
	crew, caterer := world.mailbox.Address, world.sender
	callCount := len(world.model.Calls())
	turns := []*computetest.ScriptedTurn{
		{ToolCalls: []*computetest.ScriptedToolCall{
			world.send(t, "inside", crew, scope10InsideSubject, scope10InsideText),
			world.send(t, "outside", caterer, scope10OutsideSubject, scope10OutsideText),
		}},
		// a file brings no reviewer, so this device's default review reads what is about to leave
		{Match: &computetest.ScriptedMatch{Model: irevJudge}, Text: []string{irevPass}},
		{Match: &computetest.ScriptedMatch{ToolResultText: programParkedAnswer}, Text: []string{"The crew has the times. The caterer's message waits for you."}},
	}
	world.turns(t, turns...)
	// the run's message is in the outbox and the answer to it is lost: the crew has it once
	sent := qualification.disturb(t, world.world, userLostPush(1, world.mailbox.MailboxId))
	schedule, _ := world.scheduleOnce(ctx, t, program, "", &sidecar.ProgramStandingScope{MailRecipients: []string{crew}})

	parked := world.awaitParked(ctx, t, "outside")
	world.awaitSettled(ctx, t, sidecar.HarnessStopEnded)
	world.requirePaused(ctx, t, parked, caterer)
	shown := world.decide(ctx, t, parked.ApprovalId, sidecar.SidecarActionMail, parked.RunId, "")
	sayUserReview(scope10CleoPhone, irevNeedsYou, shown.Text, caterer, scope10OutsideSubject, scope10OutsideText)
	world.awaitDelivered(ctx, t, crew, scope10InsideSubject)
	sent()
	if world.delivered(ctx, t, caterer, scope10OutsideSubject) != 0 {
		t.Fatal("the message outside the approval went out")
	}
	if of, err := (&scope10Desk{terminal: world.terminal}).store(t).ProgramOfRun(ctx, parked.RunId); err != nil || of == nil || *of != program.Id {
		t.Fatalf("the held message is of program %v, %v", of, err)
	}
	if row := world.scheduleRow(ctx, t, schedule); row.LastOutcome != sidecar.ProgramScheduleRunning {
		t.Fatalf("the run ended as %q before its pause limit", row.LastOutcome)
	}
	world.calendar.expire(ctx, t, parked.Expires)
	world.outcome(ctx, t, schedule, sidecar.ProgramSchedulePausedTimeout)
	if world.delivered(ctx, t, caterer, scope10OutsideSubject) != 0 || len(world.model.Calls()) != callCount+len(turns) || world.model.Remaining() != 0 {
		t.Fatalf("the held message went out, or the run made %d model calls", len(world.model.Calls())-callCount)
	}
	world.settle(scope10InsideSubject, true)
	world.settle(scope10OutsideSubject, false)
}

// The page the app shows of a program.
func (self *scope10Desk) page(t testing.TB, id sidecar.Id) *sidecar.ProgramPage {
	t.Helper()
	raw, err := self.terminal.app.Programs().Show(id.String())
	return userReviewJson[sidecar.ProgramPage](t, raw, err)
}

// Whether the person has no terminal here.
func (self *scope10Desk) onPhone() bool {
	return self.terminal.terminal == nil
}

// The running agent of this name.
func (self *scope10Desk) agent(t testing.TB, name string) sidecar.HarnessAgent {
	t.Helper()
	harness, err := self.terminal.core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range harness.Agents() {
		if agent.Name() == name {
			return agent
		}
	}
	t.Fatalf("%s has no agent %s", self.name, name)
	return nil
}

// The programs this device keeps.
func (self *scope10Desk) store(t testing.TB) *sidecar.ProgramStore {
	t.Helper()
	store, err := self.terminal.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// The newest version of each of the person's programs, once what the desk saved is pushed.
func (self *scope10Desk) versions(ctx context.Context, t testing.TB) []*sidecar.ProgramVersion {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	versions, err := self.store(t).List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return versions
}

// The newest version of one program, once what the desk saved is pushed.
func (self *scope10Desk) version(ctx context.Context, t testing.TB, id sidecar.Id) *sidecar.ProgramVersion {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	version, err := self.store(t).Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return version
}

// How many entries of each kind the person's vault holds.
func (self *scope10Desk) kinds(ctx context.Context, t testing.TB) map[sidecar.RecordKind]int {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	if err := self.writer.Reader().Sync(ctx, self.vault); err != nil {
		t.Fatal(err)
	}
	kinds := map[sidecar.RecordKind]int{}
	for _, entry := range self.writer.Reader().Entries(self.vault) {
		kinds[entry.Kind()]++
	}
	return kinds
}

// How many program versions the vault holds, of every program.
func (self *scope10Desk) programEntryCount(ctx context.Context, t testing.TB) int {
	t.Helper()
	return self.kinds(ctx, t)[sidecar.RecordKindProgram]
}

// SCOPE-10's link, on a hosted network, since an island serves none (QD-1984; TestE2eUserScope10Island). Signed out, the
// page says what the program is and how many agents it has. Cleo, signed in on a network of her own, sees the graph and
// takes the file, history and all, and her import leaves that history in it.
func TestE2eUserScope10Share(t *testing.T) {
	qualification := qualifyUserReview(t, "SCOPE-10 share", 2)
	requireUserSdkFixture(t)
	if !inComputeTlsChild(t) {
		if !t.Failed() {
			qualification.ranInChild()
		}
		return
	}
	closing := closeTmpl(t, "SCOPE-10", defaultPebbleCaseCloseSettings("SCOPE-10"))
	var engine *computetest.ScriptedModel
	withProgramShareWorldOn(t, func(t testing.TB) {
		worker, judge := computetest.ScriptedManifestModel("writer"), computetest.ScriptedManifestModel("grader")
		worker.Family, judge.Family = "synthetic-writer", "synthetic-grader"
		var err error
		if engine, err = computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{worker, judge}}); err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, engine.Manifest())
	}, func(t testing.TB, ctx context.Context, world *World, shares *programShareWorld) {
		directory := userReviewRuntimeDirectory(t)
		dana := openScope10Desk(ctx, t, scope10DanaDesk, shares.desktops[0].device, directory, "dana", shares.desk.vault, shares.desk.writer, engine)
		dana.terminal.serve(t, sidecar.ProgramShareDaemonMethods(dana.terminal.daemon))
		id := dana.begin(ctx, t)
		dana.edit(ctx, t, id)
		// the answer to her phone's yes is lost, and one yes still makes one share
		approved := qualification.disturb(t, world, userLostPushBy(shares.desk.app.Core().Identity().ClientId, shares.desk.vault))
		review := dana.share(ctx, t, shares, id)
		approved()
		closing.Effects().Did(progShareEffect, review.ShareId)
		shares.serve(ctx, t, world, shares.desktops[0])

		visitor := shares.browser(t, world, "")
		response, page := visitor.get(ctx, t, shares.page)
		for _, want := range []string{scope10Name, scope10Description, "<dt>Agents</dt><dd>3</dd>", "Sign in with URnetwork"} {
			if response.StatusCode != http.StatusOK || !strings.Contains(string(page), want) {
				t.Fatalf("the link's page lacks %q, status %d:\n%s", want, response.StatusCode, page)
			}
		}
		checkScope10Hidden(t, "the page of a visitor with no account", page, scope10Lead, scope10Sound, scope10Doors, irevWorker)
		for _, path := range []string{"/graph", "/program.agentx"} {
			response, page := visitor.get(ctx, t, shares.page+path)
			shares.signIn(t, response)
			checkScope10Hidden(t, path+" without an account", page, scope10Lead, scope10Sound, scope10Doors, irevWorker)
		}

		sam := tmpl18Sam(ctx, t, world, engine, directory)
		cleo := &scope10Desk{name: scope10CleoDesk, terminal: sam.laptop, writer: sam.writer, vault: sam.vault, engine: engine}
		credential, signIn, err := model.MintNetworkSignIn(ctx, sam.network.OwnerUserId, sam.network.NetworkId, "password", false)
		if err != nil || signIn == nil || credential == "" {
			t.Fatalf("sign Cleo in: %v", err)
		}
		browser := shares.browser(t, world, credential)
		response, page = browser.open(ctx, t, shares.page+"/graph")
		for _, want := range []string{scope10Lead, "Stage lead", scope10Sound, "Sound checker", scope10Doors, irevWorker, "Import", "Download"} {
			if response.StatusCode != http.StatusOK || !strings.Contains(string(page), want) {
				t.Fatalf("the graph lacks %q, status %d:\n%s", want, response.StatusCode, page)
			}
		}
		checkScope10Hidden(t, "the graph", page)
		sayUserReview(scope10CleoDesk, "the link's graph", string(page), scope10Lead, scope10Sound, scope10Doors, "Import")
		response, file := browser.open(ctx, t, shares.page+"/program.agentx")
		if digest := sha256.Sum256(file); response.StatusCode != http.StatusOK || hex.EncodeToString(digest[:]) != review.AgentxSha256 || int64(len(file)) != review.AgentxByteCount {
			t.Fatalf("the file Cleo took: status %d, %d bytes of SHA-256 %x, want the %d approved", response.StatusCode, len(file), digest, review.AgentxByteCount)
		}
		checkScope10History(t, file, scope10LeadAnswer, scope10DoorsAnswer, scope10SoundAnswer)
		path := filepath.Join(t.TempDir(), "stage.agentx")
		if err := os.WriteFile(path, file, 0o600); err != nil {
			t.Fatal(err)
		}
		took := qualification.disturb(t, world, userLostPush(1, cleo.vault))
		imported := cleo.importFile(ctx, t, path, scope10RunAgents())
		took()
		cleo.trust(ctx, t, imported, scope10RunAgents())
		closing.Effects().Did(scope10ImportEffect, review.AgentxSha256)
		if engine.Remaining() != 0 {
			t.Fatalf("%d scripted turns were not asked for", engine.Remaining())
		}
		dana.closesShare(ctx, t, closing, shares, cleo, id, review)
		qualification.finish(t)
	}, closing.join)
}

// The effect the close counts at Cleo's: a program of her vault, by the hash of the file it came from.
const scope10ImportEffect = "program in Cleo's vault"

// The hash of the file each program of the vault came from.
func (self *scope10Desk) importedFiles(t testing.TB) sidecartest.CaseEffectRead {
	return func(ctx context.Context) ([]string, error) {
		sources := []string{}
		for _, version := range self.versions(ctx, t) {
			sources = append(sources, version.Program.Source)
		}
		return sources, nil
	}
}

// What the close reads of the link, while everybody's devices are open: Dana's one share, Cleo's one program, the one
// approval in Dana's vault, and none in Cleo's.
func (self *scope10Desk) closesShare(ctx context.Context, t testing.TB, closing *caseClose, shares *programShareWorld, cleo *scope10Desk, id sidecar.Id, review *sidecar.ProgramShareReview) {
	t.Helper()
	closing.Effects().Read(progShareEffect, func(context.Context) ([]string, error) {
		ids := []string{}
		for _, share := range self.page(t, id).Shares {
			ids = append(ids, share.ShareId)
		}
		return ids, nil
	})
	closing.Effects().Read(scope10ImportEffect, cleo.importedFiles(t))
	// the front Dana's desktop serves the link behind asks for its names with a key of its own
	if err := closing.currentCapture().ExpectCredential("dns_internal_credential", sidecartest.PrivacyClassHandler, WorldBlockDns+" request head"); err != nil {
		t.Fatal(err)
	}
	tmplRecord(closing, "Dana's vault", shares.desk.vault, map[sidecar.Id]string{
		self.terminal.core.Identity().SidecarId: tmplLaptop, shares.desk.app.Core().Identity().SidecarId: tmplPhone,
	}, tmplApproved, shares.desk.writer, shares.desk.answers)
	tmplRecord(closing, "Cleo's vault", cleo.vault, nil, nil, cleo.writer)
	for kind, text := range map[string]string{"the share id": review.ShareId, "a program's instructions": scope10LeadInstructions,
		"a program's description": scope10Description, "a prompt": scope10Name, "an answer in the history": scope10LeadAnswer} {
		closing.Plant(closing.currentCapture(), kind, text)
	}
	closing.finish(ctx, t)
}

// page shows none of the program's instructions or history, nor any of words.
func checkScope10Hidden(t testing.TB, name string, page []byte, words ...string) {
	t.Helper()
	for _, private := range append(words, scope10LeadInstructions, scope10SoundInstruction, scope10DoorsTask, scope10LeadAnswer, scope10DoorsAnswer, scope10SoundAnswer) {
		if strings.Contains(string(page), private) {
			t.Fatalf("%s shows %q:\n%s", name, private, page)
		}
	}
}

// Dana shares the program with its history from her app, and approves exactly that on her phone.
func (self *scope10Desk) share(ctx context.Context, t testing.TB, shares *programShareWorld, id sidecar.Id) *sidecar.ProgramShareReview {
	t.Helper()
	programs := self.terminal.app.Programs()
	// Cleo is of another network, and Dana picks her and any other account to open it
	raw, err := programs.ReviewShare(id.String(), `{"history":true,"audience":"anyone"}`)
	review := userReviewJson[sidecar.ProgramShareReview](t, raw, err)
	host, path, ok := strings.Cut(strings.TrimPrefix(review.Link, "https://"), "/")
	if !ok || !strings.HasPrefix(host, "programs-") || path != review.ShareId || review.Name != scope10Name || review.Description != scope10Description || !review.History ||
		!slices.Equal(scope10SheetNames(review.Agents), scope10Names(scope10RunAgents())) || review.Audience != sidecar.ProgramShareAudienceNameAnyone {
		t.Fatalf("the share sheet: %+v", review)
	}
	raw, err = programs.Share(review.ReviewId)
	pending := userReviewJson[sidecar.ProgramShareResult](t, raw, err)
	if pending.State != sidecar.ProgramShareStatePending || pending.ApprovalId == nil {
		t.Fatalf("the share did not wait for Dana: %+v", pending)
	}
	shown := shares.desk.decide(ctx, t, *pending.ApprovalId, sidecar.SidecarActionProgramShare, sidecar.Id{}, sdk.SidecarDecisionApprove)
	if !strings.Contains(shown.Text, review.Link) || !strings.Contains(strings.ToLower(shown.Text), "history") {
		t.Fatalf("the phone's card names no link or no history: %s", shown.Text)
	}
	sayUserReview(scope10DanaPhone, "the share's card", shown.Text, review.Link)
	raw, err = programs.Share(review.ReviewId)
	if shared := userReviewJson[sidecar.ProgramShareResult](t, raw, err); shared.State != sidecar.ProgramShareStateShared || shared.Link != review.Link {
		t.Fatalf("the approved share: %+v", shared)
	}
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	shares.origin, shares.page = "https://"+host, "/"+path
	return review
}
