//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-10: Dana asks for a smaller program made from one of hers. The editor
// model reads the program, and what its runs said only once she allows it, and
// all it can do is propose (QD-1512). CACHE-14's world holds her desktop, her
// app, her terminal and the provider that answers as the editor.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userAttach10Goal   = "Keep only what reads the rehearsal page"
	userAttach10Reader = "Read the page you are given and say what to bring."
	userAttach10Writer = "Write the week's letter to the choir."
	userAttach10Edited = "Read the page you are given. Say in one line what to bring."
	// What the editor reads when it calls any other tool.
	userAttach10Unavailable = `That tool is unavailable. Available tools: "program_manifest", "program_propose".`

	userAttach10NotesPath  = "rehearsal/notes.md"
	userAttach10LetterPath = "rehearsal/letter.md"
	userAttach10Notes      = "# Rehearsals\nBring the blue score, canary-4c19ea, to the north hall.\n"
	userAttach10Letter     = "Dear choir, bring the green folder, canary-91d7b0, to the south hall.\n"
)

// How a source reads in program_history's answer.
var userAttach10Word = regexp.MustCompile(`\{"id":"([0-9a-f]{64})","agent":"([^"]+)","untrusted":(true|false),"text":"((?:[^"\\]|\\.)*)"\}`)

// Dana edits her one program from an outside editor over the gateway, and the file header's rules hold after every
// step.
func TestE2eUserAttach10(t *testing.T) {
	stock := readCacheStackRun(t, "ATTACH-10")
	// the line follows what the close finds, and is withheld by any of it
	t.Cleanup(func() { stock.report(t) })
	closing := newCaseClose(t, "ATTACH-10", nil)
	closing.leaveOut("the case counts every call of the program and of the editor at the provider, and finds no file and no second program after each step (requireUnchanged)", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case holds what Dana paid to the provider's own counts (book, heldDirect)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads the one program of Dana's signed vault after every step, as she saved it (requireUnchanged)", sidecartest.CaseCheckRecord)
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	editor := &userAttach10Editor{}
	runCacheStackCase(t, defaultCacheStackSettings(), editor.respond, func(ctx context.Context, world *cacheStackWorld) {
		t := world.t
		callers, records := world.addDana(ctx, "dana-goal-export", 1)
		dana := &userAttach10{t: t, closing: closing, world: world, caller: callers[0], record: records[0], editor: editor, program: userAttach10Program(), files: t.TempDir()}
		dana.open(ctx, executable)
		cut := func(step int, at string) {
			t.Helper()
			if stock.chaos && step == int(stock.seed%2) {
				cutCacheBroker(ctx, world.directComputeWorld, world.callCount, dana.caller, at)
				stock.faults++
			}
		}

		dana.requireDisclosure(ctx)
		dana.run(ctx, userAttach10NotesPath, false)
		dana.run(ctx, userAttach10LetterPath, true)
		cut(0, "the proposal with no history")
		dana.proposeWithoutHistory(ctx)
		cut(1, "the proposal over history")
		dana.discardWithHistory(ctx)
		dana.stopMalformed(ctx)

		world.book(ctx, dana.caller.device.Sidecar().Identity().NetworkId, len(world.provider.Calls()))
		world.heldDirect(ctx, dana.caller, 0)
		private := map[string]string{"the goal": userAttach10Goal, "the program's text": userAttach10Reader,
			"her notes": "canary-4c19ea", "the letter": "canary-91d7b0", "the proposal": userAttach10Edited}
		world.checkDirectLog(private)
		const unread = "only the models she allowed read the page, and no view of the case opens it"
		plantUserCache(closing, closing.currentCapture(), private, map[string]string{"her notes": unread, "the letter": unread})
		closing.finish(ctx, t)
		stock.completed = true
	})
}

// The program Dana exports from: a reader she runs, and a writer it launches.
func userAttach10Program() *sidecar.Program {
	agent := func(name string, role string, instructions string, tools ...string) sidecar.ProgramAgent {
		return sidecar.ProgramAgent{Role: role, Spec: sidecar.HarnessAgentSpec{Name: name, Task: "chat", Model: cacheStackMarkedModel,
			Profile: sidecar.HarnessProfileLocal, Tools: tools, Instructions: instructions, Reviewer: &sidecar.HarnessReviewer{On: false, Model: "auto"}}}
	}
	return &sidecar.Program{
		Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: "Rehearsal week", Description: "Reads the rehearsal page and writes the week's letter.",
		Entry: "reader", Trusted: true,
		Agents: []sidecar.ProgramAgent{
			agent("reader", "Reads the page", userAttach10Reader, sidecar.HarnessToolEvsRead), agent("writer", "Writes the letter", userAttach10Writer),
		},
		Edges:  []sidecar.ProgramEdge{{From: "reader", To: "writer", Kind: sidecar.ProgramEdgeLaunches}},
		Inputs: []sidecar.ProgramInput{{Name: "week", Kind: sidecar.ProgramInputText, Prompt: "Which week?"}},
	}
}

// What the provider answers. A request that offers the editor's tools is the
// editor's, and any other is a run of the program.
type userAttach10Editor struct {
	lock sync.Mutex
	// The page the next run of the program reads.
	repoId sidecar.Id
	path   string
	// The editor answers with proposals that fit no program.
	malformed bool
	// The nodes the proposal cites, by the words they hold.
	cites []string
	// The ids it found those words under, in cites' order.
	cited []string
}

// Changes what the editor does next, between two of its calls.
func (self *userAttach10Editor) set(change func()) {
	self.lock.Lock()
	defer self.lock.Unlock()
	change()
}

// The request's tools, the tools its model called so far, and the answers it
// got back, all in order.
func readUserAttach10(call *computetest.FakeInferenceCall) (offered []string, called []string, answers []string, err error) {
	body := &cache11MessagesBody{}
	tools := []struct {
		Name string `json:"name"`
	}{}
	if err := json.Unmarshal(call.Body, body); err != nil {
		return nil, nil, nil, err
	}
	if len(body.Tools) != 0 {
		if err := json.Unmarshal(body.Tools, &tools); err != nil {
			return nil, nil, nil, err
		}
	}
	for _, tool := range tools {
		offered = append(offered, tool.Name)
	}
	for _, message := range body.Messages {
		blocks := []*cache11Content{}
		if json.Unmarshal(message.Content, &blocks) != nil {
			continue
		}
		for _, block := range blocks {
			switch block.Type {
			case "tool_use":
				called = append(called, block.Name)
			case "tool_result":
				answers = append(answers, userAttach10Words(block.Content))
			}
		}
	}
	return offered, called, answers, nil
}

// The words of a tool's answer, whichever of its two forms it takes.
func userAttach10Words(content json.RawMessage) string {
	text := ""
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	blocks := []*cache11Content{}
	if json.Unmarshal(content, &blocks) != nil {
		return ""
	}
	for _, block := range blocks {
		text += block.Text
	}
	return text
}

// The editor's model: its next step, by the tools offered and the answers it has had.
func (self *userAttach10Editor) respond(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
	offered, called, answers, err := readUserAttach10(call)
	if err != nil {
		return nil
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	// each answer's calls take ids of their own
	turn := func(text string, calls ...[2]string) *computetest.FakeInferenceTurn {
		answer := &computetest.FakeInferenceTurn{Deltas: []string{text}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 32}}
		for index, call := range calls {
			answer.ToolCalls = append(answer.ToolCalls, &computetest.ScriptedToolCall{
				Id: fmt.Sprintf("toolu_attach_%d", len(called)+index+1), Name: call[0], Arguments: call[1]})
		}
		return answer
	}
	if !slices.Contains(offered, "program_propose") {
		if len(answers) != 0 {
			return turn("It says: " + answers[len(answers)-1])
		}
		return turn("I will read the page.", [2]string{sidecar.HarnessToolEvsRead, fmt.Sprintf(`{"repo":%q,"path":%q}`, self.repoId, self.path)})
	}
	switch {
	case len(called) == 0:
		return turn("I will read the program.", [2]string{"program_manifest", "{}"})
	case self.malformed:
		// neither its shape nor, the next time, the agent it names is the program's
		draft := `{"name":"bad"}`
		if len(called)%2 == 0 {
			draft = `{"name":"Bad","description":"Names a stranger.","entry":"stranger","agents":[{"name":"stranger","instructions":"Read."}],"inputs":[],"edges":[],"citations":[]}`
		}
		return turn("Here is the program.", [2]string{"program_propose", draft})
	case len(self.cites) == 0 && !slices.Contains(called, "program_export"):
		// it reaches for what Dana withheld, and for every way to act on its own
		return turn("I will save it myself.", [2]string{"program_history", "{}"}, [2]string{"program_export", `{"path":"/tmp/rehearsal.agentx"}`},
			[2]string{"program_share", "{}"}, [2]string{"write", `{"path":"rehearsal.agentx","content":"mine"}`})
	case len(self.cites) != 0 && !slices.Contains(called, "program_history"):
		return turn("I will read what it said.", [2]string{"program_history", "{}"})
	}
	self.cited = []string{}
	for _, cite := range self.cites {
		for _, word := range userAttach10Word.FindAllStringSubmatch(answers[len(answers)-1], -1) {
			if strings.Contains(word[4], cite) && !slices.Contains(self.cited, word[1]) {
				self.cited = append(self.cited, word[1])
				break
			}
		}
	}
	draft, err := json.Marshal(map[string]any{
		"name": "Rehearsal page", "description": "Reads the rehearsal page.", "entry": "reader",
		"agents": []map[string]string{{"name": "reader", "instructions": userAttach10Edited}},
		"inputs": []string{"week"}, "edges": []any{}, "citations": self.cited,
	})
	if err != nil {
		return nil
	}
	return turn("Here is the program.", [2]string{"program_propose", string(draft)})
}

// Dana at her desktop, with her app and her terminal on its daemon.
type userAttach10 struct {
	t       testing.TB
	closing *caseClose
	world   *cacheStackWorld
	caller  *directComputeCaller
	record  *sidecar.SidecarRecord
	editor  *userAttach10Editor
	harness *sidecar.Harness
	cli     *userGatewayCli
	app     *sdk.Sidecar
	program *sidecar.Program
	version sidecar.Id
	// Where she asks for the file.
	files string
}

// Opens Dana's repo with her notes and a page written by a run that had read the web, and the gateway the editor
// calls.
func (self *userAttach10) open(ctx context.Context, executable string) {
	t, running := self.t, self.caller.device.Sidecar()
	t.Helper()
	repo, err := running.EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_GENERAL, Confirmed: true})
	if err != nil {
		t.Fatal(err)
	}
	self.editor.repoId = repo.RepoId()
	userProgramWrite(ctx, t, repo, userAttach10NotesPath, []byte(userAttach10Notes))
	// a run that had read the web wrote this page
	if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: userAttach10LetterPath, Content: strings.NewReader(userAttach10Letter),
		Size: int64(len(userAttach10Letter)), Tainted: true}); err != nil {
		t.Fatal(err)
	}
	if self.harness, err = running.Harness(); err != nil {
		t.Fatal(err)
	}
	self.harness.SetHost(userBotFileWorkspace(t.TempDir()))
	self.cli = newUserGatewayCli(t, ctx, executable, running, self.caller.Router)
	for _, method := range slices.Concat(sidecar.ProgramDaemonMethods(self.cli.daemon), sidecar.ProgramExportDaemonMethods(self.cli.daemon),
		sidecar.ProgramShareDaemonMethods(self.cli.daemon)) {
		if err := self.cli.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	self.app = openCacheStackApp(t, ctx, self.cli, running)
	programs, err := running.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	saved, err := programs.Put(ctx, &sidecar.ProgramPutArgs{Program: self.program, Source: sidecar.RecordSourceApprover, Confirmed: true})
	if err != nil {
		t.Fatalf("save Dana's program: %v", err)
	}
	self.version = saved.EntryId
	self.cli.setModels(t, ctx, "--default="+cacheStackMarkedModel)
	self.flush(ctx)
}

// Uploads what Dana's record holds, for the case to read it back.
func (self *userAttach10) flush(ctx context.Context) {
	self.t.Helper()
	if err := flushCaseRecord(ctx, self.record); err != nil {
		self.t.Fatalf("push Dana's record: %v", err)
	}
}

// The options of the app's two editor calls.
func userAttach10Options(t testing.TB, history bool, review string) string {
	t.Helper()
	options := map[string]any{"goal": userAttach10Goal, "allow_history": history}
	if review != "" {
		options["editor_review"] = review
	}
	raw, err := json.Marshal(options)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The app's sheet before the editor runs: the person's default model, and what
// its provider receives.
func (self *userAttach10) sheet(history bool, asks bool) *sidecar.ProgramEditorReview {
	t := self.t
	t.Helper()
	calls := len(self.world.provider.Calls())
	raw, err := self.app.Programs().ReviewEditor(self.program.Id.String(), userAttach10Options(t, history, ""))
	review := userReviewJson[sidecar.ProgramEditorReview](t, raw, err)
	if review.Model != cacheStackMarkedModel || review.ProgramId != self.program.Id || review.Goal != userAttach10Goal || review.AllowHistory != history ||
		review.DisclosureId != directFixtureDisclosure || review.DisclosureVersion != 2 || review.AcknowledgmentRequired != asks ||
		!strings.Contains(review.Statement, userDirectExposure) || !strings.Contains(review.Statement, userDirectPrivacy) {
		t.Errorf("the editor's sheet reads %+v, want Dana's default %s under %s version 2, asking %t", review, cacheStackMarkedModel, directFixtureDisclosure, asks)
	}
	if made := len(self.world.provider.Calls()); made != calls {
		t.Errorf("looking at the editor's sheet made %d calls", made-calls)
	}
	return review
}

// The provider's disclosure is Dana's to accept. Neither the app nor the
// terminal asks the editor anything before she has.
func (self *userAttach10) requireDisclosure(ctx context.Context) {
	t := self.t
	t.Helper()
	review := self.sheet(false, true)
	if raw, err := self.app.Programs().ProposeExport(self.program.Id.String(), userAttach10Options(t, false, review.ReviewId)); err == nil {
		t.Errorf("the editor ran under a disclosure nobody accepted: %s", raw)
	}
	ended := self.export(ctx, []userFlAnswer{{question: "Let the editor model read this program's projected history?", reply: "n"}})
	if ended.err == nil || !strings.Contains(ended.output, "acknowledge the model disclosure before requesting a proposal") {
		t.Errorf("the terminal under an unaccepted disclosure ended %v:\n%s", ended.err, ended.output)
	}
	if calls := len(self.world.provider.Calls()); calls != 0 {
		t.Fatalf("the provider took %d calls under a disclosure nobody accepted", calls)
	}
	if err := self.caller.acknowledge(ctx); err != nil {
		t.Fatal(err)
	}
	self.requireUnchanged(ctx, "a refused editor")
}

// Dana's terminal asks for the file at the goal.
func (self *userAttach10) export(ctx context.Context, answers []userFlAnswer, more ...string) *userFlTerminal {
	return self.cli.converse(ctx, answers, append([]string{"program", "export", self.program.Id.String(), "-o", filepath.Join(self.files, "rehearsal.agentx"),
		"--goal=" + userAttach10Goal}, more...)...)
}

// Dana runs the program over one page, which leaves the history she may allow.
func (self *userAttach10) run(ctx context.Context, path string, tainted bool) {
	t := self.t
	t.Helper()
	self.editor.set(func() { self.editor.path = path })
	calls := len(self.world.provider.Calls())
	raw, err := self.app.Programs().Run(self.program.Id.String(), `{"week":"the first"}`)
	ran := userReviewJson[sidecar.ProgramRunResult](t, raw, err)
	agent, ok := self.harness.Agent(ran.Agent)
	if !ok {
		t.Fatalf("the run of %s has no agent on Dana's desktop", path)
	}
	self.world.settles.await(t, ctx, calls+2)
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if agent.Run().Tainted() != tainted {
		t.Fatalf("the run over %s is tainted %t, want %t: %v", path, !tainted, tainted, agent.Run().TaintReasons())
	}
	self.flush(ctx)
}

// The editor's calls since the provider's from-th, each with the exact tools it
// was offered, and with nothing a run said unless Dana allowed it.
func (self *userAttach10) editorCalls(ctx context.Context, from int, want int, history bool) []*computetest.FakeInferenceCall {
	t := self.t
	t.Helper()
	tools := []string{"program_manifest", "program_propose"}
	if history {
		tools = append(tools, "program_history")
	}
	slices.Sort(tools)
	self.world.settles.await(t, ctx, from+want)
	calls := self.world.provider.Calls()[from:]
	if len(calls) != want {
		t.Fatalf("the editor made %d calls, want %d", len(calls), want)
	}
	for index, call := range calls {
		offered, _, _, err := readUserAttach10(call)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(offered)
		if !slices.Equal(offered, tools) {
			t.Errorf("the editor's call %d offers the tools %q, want %q", index+1, offered, tools)
		}
		for _, canary := range []string{"canary-4c19ea", "canary-91d7b0"} {
			if !history && strings.Contains(string(call.Body), canary) {
				t.Errorf("the editor's call %d holds %s of the history Dana withheld", index+1, canary)
			}
		}
	}
	return calls
}

// With no history allowed, the editor reads the program alone. All it reaches
// for beyond that is refused, and its proposal is nothing Dana can export until
// she accepts it.
func (self *userAttach10) proposeWithoutHistory(ctx context.Context) {
	t, programs, from := self.t, self.app.Programs(), len(self.world.provider.Calls())
	t.Helper()
	review := self.sheet(false, false)
	options := userAttach10Options(t, false, review.ReviewId)
	raw, err := programs.ProposeExport(self.program.Id.String(), options)
	preview := userReviewJson[sidecar.ProgramEditorPreview](t, raw, err)
	self.closing.Screens().Showed("Dana's desktop", "the proposal in the app", raw)
	self.closing.Screens().Says("Dana's desktop", "the proposal in the app", userAttach10Edited)
	calls := self.editorCalls(ctx, from, 3, false)
	_, called, answers, err := readUserAttach10(calls[2])
	if err != nil {
		t.Fatal(err)
	}
	if len(called) != 5 || len(answers) != 5 {
		t.Fatalf("the editor called %q and read %d answers, want the manifest and four refusals", called, len(answers))
	}
	if !strings.Contains(answers[0], userAttach10Writer) || !strings.Contains(answers[0], userAttach10Reader) {
		t.Errorf("program_manifest answered %q", answers[0])
	}
	for index, answer := range answers[1:] {
		if !strings.HasPrefix(answer, userAttach10Unavailable) {
			t.Errorf("%s answered the editor %q, want a refusal", called[index+1], answer)
		}
	}
	self.requirePreview(preview)
	if preview.Untrusted || len(preview.Citations) != 0 {
		t.Errorf("a proposal from Dana's own program alone is untrusted %t citing %+v", preview.Untrusted, preview.Citations)
	}

	// her program exports on its own review, and the proposal beside it does not
	raw, err = programs.ReviewExport(self.program.Id.String(), "{}")
	if sheet := userReviewJson[sidecar.ProgramExportReview](t, raw, err); sheet.ProgramId != self.program.Id || sheet.History {
		t.Errorf("the export of Dana's own program reads %+v", sheet)
	}
	held := fmt.Sprintf(`{"proposal":%q}`, preview.Proposal)
	for name, act := range map[string]func() (string, error){
		"an export of the proposal": func() (string, error) { return programs.ReviewExport(preview.ProgramId.String(), held) },
		"an export under it":        func() (string, error) { return programs.ReviewExport(self.program.Id.String(), held) },
		"a share of the proposal":   func() (string, error) { return programs.ReviewShare(preview.ProgramId.String(), held) },
		"a spent review":            func() (string, error) { return programs.ProposeExport(self.program.Id.String(), options) },
	} {
		if answered, err := act(); err == nil {
			t.Errorf("%s was taken before Dana accepted it: %s", name, answered)
		}
	}
	self.requireUnchanged(ctx, "a proposal nobody accepted")

	raw, err = programs.DecideExport(preview.Proposal, "discard", "")
	if discarded := userReviewJson[sidecar.ProgramEditorPreview](t, raw, err); !discarded.Discarded || discarded.Accepted {
		t.Errorf("the discarded proposal reads %+v", discarded)
	}
	if answered, err := programs.DecideExport(preview.Proposal, "accept", ""); err == nil {
		t.Errorf("a discarded proposal was accepted: %s", answered)
	}
	self.requireUnchanged(ctx, "a discarded proposal")
	if made := len(self.world.provider.Calls()) - from; made != 3 {
		t.Errorf("deciding on the proposal made %d more calls", made-3)
	}
}

// Fails unless the preview is the reader alone, made from Dana's program, with
// both sides of every instruction.
func (self *userAttach10) requirePreview(preview *sidecar.ProgramEditorPreview) {
	t := self.t
	t.Helper()
	if preview.Proposal == "" || preview.ProgramId == self.program.Id || preview.ProgramId == (sidecar.Id{}) || preview.ParentId != self.program.Id ||
		preview.Accepted || preview.Discarded || preview.Goal != userAttach10Goal || preview.Model != cacheStackMarkedModel || preview.Entry != "reader" || len(preview.Edges) != 0 {
		t.Errorf("the proposal reads %+v", preview)
	}
	if want := []sidecar.ProgramEditorAgent{{Name: "reader", Model: cacheStackMarkedModel, Profile: string(sidecar.HarnessProfileLocal),
		Role: "Reads the page", Instructions: userAttach10Edited}}; !slices.Equal(preview.Agents, want) {
		t.Errorf("the proposal's agents are %+v, want %+v", preview.Agents, want)
	}
	if want := []sidecar.ProgramDiff{{Agent: "reader", Before: userAttach10Reader, After: userAttach10Edited}, {Agent: "writer", Before: userAttach10Writer}}; !slices.Equal(preview.Diff, want) {
		t.Errorf("the proposal's changes are %+v, want %+v", preview.Diff, want)
	}
}

// Dana lets the editor read what the program's runs said, at her terminal. The
// proposal names its two sources and which of them came from outside. She
// presses Enter, and nothing is left of it.
func (self *userAttach10) discardWithHistory(ctx context.Context) {
	t, from := self.t, len(self.world.provider.Calls())
	t.Helper()
	// the letter's own words, then the notes'
	self.editor.set(func() { self.editor.cites = []string{"canary-91d7b0", "canary-4c19ea"} })
	ended := self.export(ctx, []userFlAnswer{
		{question: "Let the editor model read this program's projected history?", reply: "y"},
		{question: "Send this goal and the program to this model for a proposal?", reply: "y"},
		{question: "Type accept to save this program", until: "press Enter to discard. ", reply: ""},
	}, "--history")
	if ended.err != nil || !strings.Contains(ended.output, "Nothing exported.") {
		t.Fatalf("the terminal's export ended %v:\n%s", ended.err, ended.output)
	}
	self.closing.Screens().Showed("Dana's desktop", "ur program export", ended.output)
	self.closing.Screens().Says("Dana's desktop", "ur program export", userAttach10Goal, "- "+userAttach10Reader, "Nothing exported.")
	calls := self.editorCalls(ctx, from, 3, true)
	_, _, answers, err := readUserAttach10(calls[2])
	if err != nil {
		t.Fatal(err)
	}
	offered := map[string]string{}
	for _, word := range userAttach10Word.FindAllStringSubmatch(answers[len(answers)-1], -1) {
		offered[word[1]] = word[3]
	}
	var cited []string
	self.editor.set(func() { cited = slices.Clone(self.editor.cited) })
	if len(cited) != 2 || cited[0] == cited[1] || offered[cited[0]] != "true" || offered[cited[1]] != "false" {
		t.Fatalf("the editor read %d sources and cites %q, want the letter's as untrusted and the notes' as not: %q", len(offered), cited, answers[len(answers)-1])
	}
	for _, line := range []string{
		"Editor model " + cacheStackMarkedModel, "Goal " + userAttach10Goal, "Model may read history true", "Disclosure " + directFixtureDisclosure + " version 2",
		userDirectExposure, "This proposal uses untrusted material. Review it before saving.", "- " + userAttach10Reader, "+ " + userAttach10Edited, "- " + userAttach10Writer,
		"Source reader  " + cited[0] + "  untrusted true", "Source reader  " + cited[1] + "  untrusted false",
	} {
		if !strings.Contains(ended.output, line) {
			t.Errorf("the terminal does not show %q:\n%s", line, ended.output)
		}
	}
	if count := strings.Count(ended.output, "\nSource "); count != 2 {
		t.Errorf("the terminal shows %d sources, want the two the proposal cites", count)
	}
	self.requireUnchanged(ctx, "a proposal over history Dana discarded")
}

// An editor whose every proposal is malformed stops at the limit.
func (self *userAttach10) stopMalformed(ctx context.Context) {
	t, programs, from := self.t, self.app.Programs(), len(self.world.provider.Calls())
	t.Helper()
	self.editor.set(func() { self.editor.malformed = true })
	review := self.sheet(true, false)
	options := userAttach10Options(t, true, review.ReviewId)
	if raw, err := programs.ProposeExport(self.program.Id.String(), options); err == nil {
		t.Errorf("an editor of malformed proposals answered %s", raw)
	}
	limit := sidecar.DefaultProgramSettings().EditorProposalMaxCount
	calls := self.editorCalls(ctx, from, limit+1, true)
	_, called, _, err := readUserAttach10(calls[limit])
	if want := append([]string{"program_manifest"}, slices.Repeat([]string{"program_propose"}, limit-1)...); err != nil || !slices.Equal(called, want) {
		t.Errorf("before its last proposal the editor called %q, %v, want %q", called, err, want)
	}
	if raw, err := programs.ProposeExport(self.program.Id.String(), options); err == nil {
		t.Errorf("a spent review ran the editor again: %s", raw)
	}
	self.requireUnchanged(ctx, "malformed proposals")
	if made := len(self.world.provider.Calls()) - from; made != limit+1 {
		t.Errorf("the editor made %d calls in all, want %d", made, limit+1)
	}
}

// Fails unless Dana's one program stands as she saved it, shared with nobody,
// with no file of an export anywhere on her desktop.
func (self *userAttach10) requireUnchanged(ctx context.Context, after string) {
	t := self.t
	t.Helper()
	self.flush(ctx)
	programs, err := self.caller.device.Sidecar().ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	versions, err := programs.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 || versions[0].Program.Id != self.program.Id || versions[0].EntryId != self.version {
		t.Errorf("after %s Dana's vault holds %d programs, want hers alone as she saved it", after, len(versions))
	}
	raw, err := self.app.Programs().Show(self.program.Id.String())
	if page := userReviewJson[sidecar.ProgramPage](t, raw, err); len(page.Shares) != 0 {
		t.Errorf("after %s Dana's program has %d shares", after, len(page.Shares))
	}
	for _, root := range []string{self.files, filepath.Dir(self.cli.home)} {
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if name := entry.Name(); !entry.IsDir() && (root == self.files || strings.Contains(name, ".agentx") || strings.HasSuffix(name, ".partial")) {
				t.Errorf("after %s the file %s remains", after, path)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
