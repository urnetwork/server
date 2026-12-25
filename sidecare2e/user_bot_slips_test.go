//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-9: a cheap model's slips, caught before they cost. Sam's laptop and enclave (user_par_laptop_test.go) run an
// agent on a cheap model in a strong harness, over a repo of 300 files with a build log of 40,000 lines. The scripted
// model is the maker's; the calls it gets wrong, the loop it falls into and the long results are all answered by the
// product.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot9Files    = 300
	userBot9LogLines = 40_000
	// the log's first lines are wide, so what one read returns of it is past the result cap
	userBot9WideLines = 2000
	// the context the bench measured for the model, in tokens
	userBot9WorkingBudget = 48_000
	// how many source files are large, about 2,400 tokens each
	userBot9LargeFiles = 24
	// what a refusal or a tool's error may take of the model's context
	userBot9RefusalByteCount = 1024
)

// The line that stands where a capped result's middle was, and the notice that names the record it is read from.
var (
	userBot9Marker = regexp.MustCompile(`\[\.\.\. lines (\d+) to (\d+), (\d+) bytes, left out \.\.\.\]`)
	userBot9Notice = regexp.MustCompile(`This result has (\d+) lines, and lines (\d+) to (\d+) were left out\. result_read with id "([^"]+)" and from (\d+) reads them`)
	userBot9Stub   = regexp.MustCompile(`\[read result, (\d+) bytes\. Use result_read with id "([^"]+)"\]`)
)

// Serves ur harness show on the machine's daemon, tainting the caller's runs first as ur's own daemon does.
func serveUserBotShow(t testing.TB, machine *userParMachine) {
	t.Helper()
	serveUserHarnessShow(t, machine.git.daemon, machine.core)
}

// Serves ur harness show on daemon, over core's record.
func serveUserHarnessShow(t testing.TB, daemon *sidecar.Daemon, core *sidecar.Sidecar) {
	t.Helper()
	if err := daemon.RegisterMethod(&sidecar.DaemonMethod{
		Name: sidecar.HarnessDaemonMethodShow,
		Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			params := &sidecar.HarnessShowParams{}
			if err := json.Unmarshal(call.Params, params); err != nil {
				return nil, err
			}
			if err := core.TaintAncestorRuns(ctx, int(call.Hello.PeerPid)); err != nil {
				return nil, err
			}
			return core.HarnessShow(ctx, params)
		},
	}); err != nil {
		t.Fatal(err)
	}
}

// The cheap model, measured for a harness of strength and a working budget.
func userBot9Model(name string, strength sidecar.HarnessStrength) *sidecar.InferManifestModel {
	model := userParDeskModel(name, strength)
	model.Amplifiers.WorkingBudget = userBot9WorkingBudget
	return model
}

// Sam's repo: 300 files of a Go parser, its build log and a long history.
type userBot9Repo struct {
	id        sidecar.Id
	pathTexts map[string]string
	log       []string
	history   []string
}

// Writes the repo's files from the case's own canaries and pushes them from the laptop.
func newUserBot9Repo(ctx context.Context, t testing.TB, desk *userParDesk) *userBot9Repo {
	t.Helper()
	repo := &userBot9Repo{pathTexts: map[string]string{
		"go.mod":                         "module example.com/parser\n\ngo 1.27\n",
		"internal/parser/parser.go":      "package parser\n\n// " + desk.canary("Parse splits text into lines") + "\nfunc Parse(text string) []string {\n\treturn nil\n}\n",
		"internal/parser/parser_test.go": "package parser\n\n// " + desk.canary("TestParseEmpty wants one empty line") + "\n",
	}}
	for line := 1; line <= userBot9LogLines; line++ {
		text := fmt.Sprint(line)
		switch {
		case line == 18_200:
			text += " FAIL " + desk.canary("pkg/p217 is the first to fail")
		case line <= userBot9WideLines:
			text = fmt.Sprintf("%04d ok pkg/p%03d", line, line%userBot9Files)
		}
		repo.log = append(repo.log, text)
	}
	repo.pathTexts["build.log"] = strings.Join(repo.log, "\n") + "\n"
	for line := 1; line <= 8000; line++ {
		repo.history = append(repo.history, fmt.Sprintf("%04d The parser changed for the reason of day %04d.", line, line))
	}
	repo.pathTexts["docs/history.md"] = strings.Join(repo.history, "\n") + "\n"
	for index := len(repo.pathTexts); index < userBot9Files; index++ {
		text := fmt.Sprintf("package p%03d\n\n// %s\n", index, desk.canary(fmt.Sprintf("package %03d", index)))
		if index < userBot9LargeFiles {
			for line := 1; len(text) < 9600; line++ {
				text += fmt.Sprintf("// line %04d of package %03d\n", line, index)
			}
		}
		repo.pathTexts[userBot9Package(index)] = text
	}
	repo.id = desk.laptop.source(ctx, t, repo.pathTexts)
	return repo
}

func userBot9Package(index int) string { return fmt.Sprintf("pkg/p%03d/p%03d.go", index, index) }

// The large package files, which the agent reads one a turn.
func (self *userBot9Repo) large() []string {
	paths := []string{}
	for index := range userBot9LargeFiles {
		if _, found := self.pathTexts[userBot9Package(index)]; found {
			paths = append(paths, userBot9Package(index))
		}
	}
	return paths
}

// A tool call of the scripted model, by its arguments.
func userBot9Call(t testing.TB, id, tool string, arguments map[string]any) *computetest.ScriptedToolCall {
	t.Helper()
	encoded, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedToolCall{Id: id, Name: tool, Arguments: string(encoded)}
}

// The text of the newest result a request carries, which must be callId's.
func userBot9Result(t testing.TB, call *computetest.ScriptedCall, callId string) string {
	t.Helper()
	for _, message := range slices.Backward(call.Request.Messages) {
		if message.Role == sidecar.InferRoleTool {
			if message.ToolCallId != callId {
				t.Fatalf("the newest result is %s's, want %s's", message.ToolCallId, callId)
			}
			return message.Text()
		}
	}
	t.Fatalf("the request carries no result of %s", callId)
	return ""
}

// Whether any message of a request holds text.
func userBot9Holds(call *computetest.ScriptedCall, text string) bool {
	return slices.ContainsFunc(call.Request.Messages, func(message *sidecar.InferMessage) bool { return strings.Contains(message.Text(), text) })
}

// What the app showed of the loops a run fell into, from from on: each stage in order.
func userBot9Loops(t testing.TB, events []*sidecar.HarnessEvent, from int, tool string) []string {
	t.Helper()
	stages := []string{}
	for _, event := range events[from:] {
		var stage string
		var tools []string
		if event.Type != sidecar.HarnessEventLoop {
			continue
		}
		if !event.Decode("stage", &stage) || !event.Decode("tools", &tools) || !slices.Equal(tools, []string{tool}) {
			t.Fatalf("the app showed a loop of %v at %q, want one of %s", tools, stage, tool)
		}
		stages = append(stages, stage)
	}
	return stages
}

// Waits for the question the app shows after a run ran out of its own ways, and checks what it offers.
func (self *userParAgent) awaitOffer(t testing.TB, from int, says string) *sidecar.HarnessUiRequest {
	t.Helper()
	events := self.feed.await(t, "the offer after "+says, func(events []*sidecar.HarnessEvent) bool {
		return 0 <= userParIndex(events, from, sidecar.HarnessEventUiRequest, "")
	})
	request := events[userParIndex(events, from, sidecar.HarnessEventUiRequest, "")].UiRequest()
	options := []string{sidecar.HarnessFailureRetry, sidecar.HarnessFailureAnotherModel, sidecar.HarnessFailureLocal}
	if request == nil || request.Method != sidecar.HarnessUiSelect || !slices.Equal(request.Options, options) || !strings.Contains(request.Message, says) {
		t.Fatalf("the app offers %+v, want %q of %v", request, says, options)
	}
	return request
}

// Answers a question from the laptop's app.
func (self *userParAgent) respond(t testing.TB, request *sidecar.HarnessUiRequest, answer map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	if err := self.machine.view.RespondUi(request.Id, string(encoded)); err != nil {
		t.Fatalf("answer %q from the app: %v", request.Title, err)
	}
}

// Waits until the run's turn begun at from settled for reason.
func (self *userParAgent) settledFor(t testing.TB, from int, reason string) []*sidecar.HarnessEvent {
	t.Helper()
	events := self.feed.await(t, self.Name()+"'s turn to settle", func(events []*sidecar.HarnessEvent) bool {
		return 0 <= userParIndex(events, from, sidecar.HarnessEventAgentSettled, "")
	})
	var stopped, message string
	settled := events[userParIndex(events, from, sidecar.HarnessEventAgentSettled, "")]
	settled.Decode("errorMessage", &message)
	if !settled.Decode("stopReason", &stopped) || stopped != reason {
		t.Fatalf("%s settled as %q: %s, want %q\n%s", self.Name(), stopped, message, reason, userParShown(events[from:]))
	}
	return events
}

// Step 1. A call to a tool the agent does not have and a read of a misspelled path each come back with what to call
// instead, and Sam is asked nothing.
func testUserBot9BadCalls(ctx context.Context, t testing.TB, agent *userParAgent, repo *userBot9Repo) {
	t.Helper()
	const prompt, answer = "The test TestParseEmpty fails. Find out why.", "Parse returns nothing for an empty text."
	desk := agent.machine.desk
	const real = "clone/internal/parser/parser.go"
	script := desk.script(t,
		agent.prompted(prompt, userBot9Call(t, "grep-files", "grep_files", map[string]any{"pattern": "TestParseEmpty"})),
		agent.after("grep-files", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{
			userBot9Call(t, "misspelled", "read", map[string]any{"path": "clone/internal/parser/parsr.go"})}}),
		agent.after("misspelled", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{
			userBot9Call(t, "spelled", "read", map[string]any{"path": real})}}),
		agent.after("spelled", &computetest.ScriptedTurn{Text: []string{answer}}))
	from := agent.prompt(t, prompt)
	events := agent.settled(t, from)
	for _, slip := range []struct {
		id    string
		names []string
	}{
		{id: "grep-files", names: []string{"That tool is unavailable", `"grep"`, `"read"`, `"rg"`}},
		{id: "misspelled", names: []string{"not found", fmt.Sprintf("%q", real)}},
	} {
		call := userParCallOf(t, events, from, slip.id)
		if !call.failed || userBot9RefusalByteCount < len(call.text) {
			t.Fatalf("%s came back failed=%t in %d bytes", slip.id, call.failed, len(call.text))
		}
		for _, name := range slip.names {
			if !strings.Contains(call.text, name) {
				t.Fatalf("%s came back without %s: %s", slip.id, name, call.text)
			}
		}
		if text := call.text; strings.Contains(text, agent.workspace) || strings.Contains(text, ".git") {
			t.Fatalf("%s names more than the agent's own files: %s", slip.id, text)
		}
	}
	if call := userParCallOf(t, events, from, "spelled"); call.failed || !strings.Contains(call.text, repo.pathTexts["internal/parser/parser.go"]) {
		t.Fatalf("the read of the path it was given returned %q", call.text)
	}
	if result := userBot9Result(t, script.request(t, 1), "grep-files"); !strings.Contains(result, `"grep"`) {
		t.Fatalf("the model was not told of the tools it has: %s", result)
	}
	if 0 <= userParIndex(events, from, sidecar.HarnessEventApprovalPending, "") || 0 <= userParIndex(events, from, sidecar.HarnessEventUiRequest, "") || agent.Run().Tainted() {
		t.Fatal("a call that could not run asked Sam for something or tainted the run")
	}
}

// Step 2. Three of one failing edit bring a note, three more take the context back to the turn before them, and three
// more end the run, which offers Sam what to do.
func testUserBot9Loop(ctx context.Context, t testing.TB, agent *userParAgent) string {
	t.Helper()
	const prompt = "Fix Parse in parser.go."
	const noted, reset = "Repeated calls to edit with the same arguments", "Context restored before the loop."
	desk := agent.machine.desk
	edit := func(round, try int) (string, *computetest.ScriptedToolCall) {
		id := fmt.Sprintf("edit-%d-%d", round, try)
		return id, userBot9Call(t, id, "edit", map[string]any{"path": "clone/internal/parser/parser.go",
			"edits": []map[string]string{{"oldText": "return []string{}", "newText": "return strings.Split(text, \"\\n\")"}}})
	}
	turns := []*computetest.ScriptedTurn{}
	for round := 1; round <= 3; round++ {
		for try := 1; try <= 3; try++ {
			_, call := edit(round, try)
			turn := &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{call}}
			switch {
			case try > 1:
				previous, _ := edit(round, try-1)
				turn = agent.after(previous, turn)
			case round == 1:
				turn = agent.prompted(prompt, call)
			case round == 2:
				turn = agent.told(noted, turn)
			default:
				turn = agent.told(reset, turn)
			}
			turns = append(turns, turn)
		}
	}
	script := desk.planned(t, turns...)
	from := agent.prompt(t, prompt)
	offer := agent.awaitOffer(t, from, noted)
	agent.respond(t, offer, map[string]any{"cancelled": true})
	events := agent.settledFor(t, from, sidecar.HarnessStopLoop)
	if stages := userBot9Loops(t, events, from, "edit"); !slices.Equal(stages, []string{"note", "reset", "stop"}) {
		t.Fatalf("the app showed the loop's stages %v", stages)
	}
	lastError := ""
	for round := 1; round <= 3; round++ {
		for try := 1; try <= 3; try++ {
			id, _ := edit(round, try)
			call := userParCallOf(t, events, from, id)
			if !call.failed || userBot9RefusalByteCount < len(call.text) {
				t.Fatalf("%s came back failed=%t: %s", id, call.failed, call.text)
			}
			lastError = call.text
		}
	}
	// the note says what repeated and leaves the context as it was
	first, _ := edit(1, 1)
	after := script.request(t, 3)
	if heard := userParHeard(after, noted); len(heard) != 1 || !strings.Contains(heard[0], lastError) || !userBot9HasCall(after, first) {
		t.Fatalf("after three of one call the model heard %q", heard)
	}
	// the reset leaves no try of either round, and says what was tried
	restored := script.request(t, 6)
	for round := 1; round <= 2; round++ {
		for try := 1; try <= 3; try++ {
			if id, _ := edit(round, try); userBot9HasCall(restored, id) {
				t.Fatalf("the context still holds %s after it went back to the turn before the loop", id)
			}
		}
	}
	heard := userParHeard(restored, reset)
	if len(heard) != 1 || !strings.Contains(heard[0], noted) || !strings.Contains(heard[0], lastError) || !userBot9Holds(restored, prompt) {
		t.Fatalf("after the reset the model heard %q", heard)
	}
	if restoredCount, before := len(restored.Request.Messages), len(script.request(t, 0).Request.Messages); restoredCount != before+1 {
		t.Fatalf("the reset context holds %d messages, want the %d before the loop and one note", restoredCount, before)
	}
	return lastError
}

// Whether a request carries the call of id.
func userBot9HasCall(call *computetest.ScriptedCall, id string) bool {
	return slices.ContainsFunc(call.Request.Messages, func(message *sidecar.InferMessage) bool {
		return slices.ContainsFunc(message.ToolCalls, func(toolCall *sidecar.InferToolCall) bool { return toolCall.Id == id })
	})
}

// An agent that reads on, a turn at a time: the test sees each request before it says what the model calls next.
type userBot9Reader struct {
	*userParAgent
	ctx     context.Context
	from    int
	count   int
	lastId  string
	held    *computetest.ScriptedStall
	release []func()
}

// Sends the prompt and holds the model's answer to it, which makes one call.
func (self *userBot9Reader) begin(t testing.TB, prompt string, script func(testing.TB, ...*computetest.ScriptedTurn) *userParScript,
	tool string, arguments map[string]any) {
	t.Helper()
	turn := self.prompted(prompt, self.call(t, tool, arguments))
	turn.Stall = self.hold()
	script(t, turn)
	self.from = self.prompt(t, prompt)
	self.awaitHeld(t, turn.Stall)
}

// The next call, under an id of its own, which the turn after it answers.
func (self *userBot9Reader) call(t testing.TB, tool string, arguments map[string]any) *computetest.ScriptedToolCall {
	t.Helper()
	self.count++
	self.lastId = fmt.Sprintf("%s-%d", tool, self.count)
	return userBot9Call(t, self.lastId, tool, arguments)
}

// Holds the reader's next answer until the case, or its end, lets it go.
func (self *userBot9Reader) hold() *computetest.ScriptedStall {
	stall := computetest.NewScriptedStall(0)
	self.release = append(self.release, stall.Release)
	self.held = stall
	return stall
}

// Waits, within the bound of one shown event, for the request the held turn answers.
func (self *userBot9Reader) awaitHeld(t testing.TB, stall *computetest.ScriptedStall) {
	t.Helper()
	ctx, cancel := context.WithTimeout(self.ctx, self.machine.desk.settings.ShownTimeout)
	defer cancel()
	self.awaitStall(ctx, t, stall)
}

// Lets the held call go, and gives the request that carries its result, whose answer is held in turn and calls tool.
func (self *userBot9Reader) step(t testing.TB, tool string, arguments map[string]any) *computetest.ScriptedCall {
	t.Helper()
	previous, held := self.lastId, self.held
	turn := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: self.model, AfterToolCallId: previous},
		ToolCalls: []*computetest.ScriptedToolCall{self.call(t, tool, arguments)}}
	turn.Stall = self.hold()
	script := self.machine.desk.script(t, turn)
	held.Release()
	self.awaitHeld(t, turn.Stall)
	return script.request(t, 0)
}

// Lets the held call go and ends the run with answer. It gives the request that carries the last result.
func (self *userBot9Reader) end(t testing.TB, answer string) *computetest.ScriptedCall {
	t.Helper()
	script := self.machine.desk.script(t, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: self.model, AfterToolCallId: self.lastId},
		Text: []string{answer}})
	self.held.Release()
	self.settled(t, self.from)
	return script.request(t, 0)
}

// Frees whatever turn is still held, for a case that failed on its way.
func (self *userBot9Reader) close() {
	for _, release := range self.release {
		release()
	}
}

// A long result as the model got it: its ends, and the notice's id and lines.
type userBot9View struct {
	text     string
	id       string
	from, to int
}

// Reads the capped result of callId, which must be whole lines of the two ends and name what was left out.
func readUserBot9View(t testing.TB, call *computetest.ScriptedCall, callId string) *userBot9View {
	t.Helper()
	view := &userBot9View{text: userBot9Result(t, call, callId)}
	marker, notice := userBot9Marker.FindStringSubmatch(view.text), userBot9Notice.FindStringSubmatch(view.text)
	if marker == nil || notice == nil || marker[1] != notice[2] || marker[2] != notice[3] || notice[5] != notice[2] {
		t.Fatalf("the long result does not say what it left out:\n%.400s\n...\n%s", view.text, view.text[max(0, len(view.text)-600):])
	}
	view.id = notice[4]
	fmt.Sscan(notice[2], &view.from)
	fmt.Sscan(notice[3], &view.to)
	// what a turn may hold of one result: an eighth of the working budget, at four bytes a token
	if limit := userBot9WorkingBudget / 8 * 4; limit+1024 < len(view.text) {
		t.Fatalf("the turn holds %d bytes of the long result, want about %d", len(view.text), limit)
	}
	return view
}

// Step 3 on the laptop. The log comes back as its two ends and a notice, and result_read reads what was left out. As
// the context passes its trigger, the old results become stubs first; a summary is made only when that is not enough.
func testUserBot9LongRun(ctx context.Context, t testing.TB, agent *userParAgent, repo *userBot9Repo) {
	t.Helper()
	const log = "clone/build.log"
	desk := agent.machine.desk
	constraint := desk.canary("Keep every exported name as it is, never touch testdata, and tell me the first package that failed")
	summary := desk.canary("The log and the package files are read; pkg/p217 failed first, and nothing is changed yet.")
	reader := &userBot9Reader{userParAgent: agent, ctx: ctx}
	defer reader.close()

	reader.begin(t, "Read the build log. "+constraint, desk.script, "read", map[string]any{"path": log})
	logCall := reader.lastId
	view := readUserBot9View(t, reader.step(t, "read", map[string]any{"path": "clone/go.mod"}), logCall)
	if !strings.HasPrefix(view.text, repo.log[0]+"\n"+repo.log[1]+"\n") || !strings.Contains(view.text, repo.log[userBot9WideLines-1]) ||
		strings.Contains(view.text, repo.log[view.from-1]) || strings.Contains(view.text, repo.log[view.to-1]) {
		t.Fatalf("the log came back without its first and last lines, or with one it says it left out:\n%.300s", view.text)
	}
	const lines = 40
	from := view.from + desk.random.IntN(view.to-view.from-lines)
	reader.step(t, sidecar.HarnessToolResultRead, map[string]any{"id": view.id, "from": from, "lines": lines})
	readCall := reader.lastId
	want := strings.Join(repo.log[from-1:from-1+lines], "\n")
	if text := userBot9Result(t, reader.step(t, "read", map[string]any{"path": log, "offset": 18_000, "limit": 401}), readCall); !strings.Contains(text, want) ||
		strings.Contains(text, repo.log[from+lines-1]) || from > 1 && strings.Contains(text, repo.log[from-2]) {
		t.Fatalf("result_read did not return lines %d to %d:\n%.400s", from, from+lines-1, text)
	}
	narrow := reader.lastId

	// one package file a turn, until the results no longer fit the working budget
	var request *computetest.ScriptedCall
	files := map[string]string{}
	for _, path := range repo.large() {
		request = reader.step(t, "read", map[string]any{"path": "clone/" + path})
		files[reader.lastId] = repo.pathTexts[path]
		if narrow != "" {
			if text := userBot9Result(t, request, narrow); !strings.Contains(text, strings.Join(repo.log[17_999:18_400], "\n")) {
				t.Fatalf("the narrower read lacks lines 18,000 to 18,400:\n%.400s", text)
			}
			narrow = ""
		}
		if userBot9Holds(request, "Use result_read with id") {
			break
		}
	}
	stubs := map[string]string{}
	for _, message := range request.Request.Messages {
		if stub := userBot9Stub.FindStringSubmatch(message.Text()); message.Role == sidecar.InferRoleTool && stub != nil {
			stubs[message.ToolCallId] = stub[2]
		}
	}
	if len(stubs) == 0 || stubs[logCall] == "" {
		t.Fatalf("after %d reads the oldest results are not stubs: %v", reader.count, stubs)
	}
	if 0 <= userParIndex(agent.feed.shown(), reader.from, sidecar.HarnessEventCompactionStart, "") {
		t.Fatal("a summary was begun before the old results were cleared")
	}
	// the newest results stay whole
	whole := 0
	for _, message := range request.Request.Messages {
		if text := files[message.ToolCallId]; message.Role == sidecar.InferRoleTool && text != "" && strings.Contains(message.Text(), text) {
			whole++
		}
	}
	if whole != 5 {
		t.Fatalf("the clearing left %d of the package files whole, want the newest 5", whole)
	}
	cleared, clearedCall := "", ""
	for id, stub := range stubs {
		if files[id] != "" && (cleared == "" || id < clearedCall) {
			cleared, clearedCall = stub, id
		}
	}
	if cleared == "" {
		t.Fatalf("no package file was cleared: %v", stubs)
	}
	reader.step(t, sidecar.HarnessToolResultRead, map[string]any{"id": cleared})
	back := reader.lastId

	// long results again, which leave too little to clear
	desk.script(t, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: agent.model, UserText: "Summarize the conversation above"},
		Text: []string{summary}, Usage: &sidecar.InferUsage{InputTokens: 30_000, OutputTokens: 60}})
	const page = 1000
	swapped := false
	for index := 0; index < len(repo.history)/page && !swapped; index++ {
		request = reader.step(t, "read", map[string]any{"path": "clone/docs/history.md", "offset": 1 + index*page, "limit": page})
		if index == 0 && !strings.Contains(userBot9Result(t, request, back), files[clearedCall]) {
			t.Fatal("result_read by a stub's id did not give the cleared result back whole")
		}
		swapped = userBot9Holds(request, summary)
	}
	if !swapped {
		t.Fatalf("after %d reads no summary took the older turns' place", reader.count)
	}
	for _, message := range request.Request.Messages {
		if text := message.Text(); strings.Contains(text, summary) {
			for _, section := range []string{"The person's words\n", "Read the build log. " + constraint, "Files touched and commands run\n", "read " + log, "read clone/" + repo.large()[0]} {
				if !strings.Contains(text, section) {
					t.Fatalf("the summary lacks %q:\n%.2000s", section, text)
				}
			}
		}
	}
	const answer = "pkg/p217 failed first."
	last := reader.end(t, answer)
	if !userBot9Holds(last, constraint) {
		t.Fatal("Sam's constraint left the context")
	}
	runId := agent.Run().Id()
	agent.finish(t)
	record := readUserBot9Record(ctx, t, desk.laptop.record(ctx, t, runId, agent.model))
	// every result is whole in the record, whatever the context gave up
	if text := record.whole(t, logCall); !strings.Contains(text, strings.Join(repo.log[:userBot9WideLines], "\n")) {
		t.Fatalf("the record keeps %d bytes of the log's read", len(text))
	}
	for id, text := range files {
		if !strings.Contains(record.whole(t, id), text) {
			t.Fatalf("the record does not keep %s whole", id)
		}
	}
	// the clearing went on beside what it cleared: the whole result is off the last request's path, and its place on it
	// holds the stub
	if node := record.entry(cleared); node == nil || node.message == nil || node.message.ToolCallId() != clearedCall || record.last[node.id] {
		t.Fatalf("the cleared result %s is not on a branch of its own", cleared)
	}
	if !record.branches() {
		t.Fatal("the record holds one line of turns, so the clearing or the summary replaced one in place")
	}
}

// One node of a run as the witness reads it: its place in the signed tree, and the entry it holds whole.
type userBot9Node struct {
	id      sidecar.Id
	parent  sidecar.Id
	entry   *sidecar.HarnessPiEntry
	custom  string
	text    string
	message *sidecar.HarnessPiMessage
}

// A run's tree, and the nodes its last request was rendered from.
type userBot9Record struct {
	nodes []*userBot9Node
	last  map[sidecar.Id]bool
}

// Reads view's entries with the parts a long result was signed in put back.
func newUserBot9Record(t testing.TB, view *sidecar.SessionRunView) *userBot9Record {
	t.Helper()
	record := &userBot9Record{last: map[sidecar.Id]bool{}}
	for _, node := range view.Nodes {
		nodeId, ok := node.NodeId()
		if !ok || node.Invalid != nil || node.State != sidecar.RecordEntryLive {
			t.Fatalf("an entry of the signed run is not whole: %v", node.Invalid)
		}
		// a branch names the entry it repeats
		held := node
		if sameAs := node.Body.GetSameAs(); len(sameAs) != 0 {
			sameId, err := sidecar.IdFromBytes(sameAs)
			if held, ok = view.Node(sameId); err != nil || !ok || held.Body == nil {
				t.Fatalf("an entry of the signed run repeats one the run does not hold: %v", err)
			}
		}
		item, err := sidecar.SessionItemRestore(held.Body.GetItem(), held.Body.GetParts(), held.PartBytes)
		entry := &sidecar.HarnessPiEntry{}
		if err == nil {
			err = json.Unmarshal(item, entry)
		}
		if err != nil {
			t.Fatalf("restore an entry of the signed run: %v", err)
		}
		kept := &userBot9Node{id: nodeId, entry: entry, message: entry.Message()}
		if parent := node.Body.GetParentNodeId(); len(parent) != 0 {
			if kept.parent, err = sidecar.IdFromBytes(parent); err != nil {
				t.Fatal(err)
			}
		}
		json.Unmarshal(entry.Field("customType"), &kept.custom)
		json.Unmarshal(entry.Field("content"), &kept.text)
		record.nodes = append(record.nodes, kept)
	}
	return record
}

// The record of a run the second device rebuilt every request of.
func readUserBot9Record(ctx context.Context, t testing.TB, view *sidecar.SessionRunView) *userBot9Record {
	t.Helper()
	record := newUserBot9Record(t, view)
	rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: view, Call: view.Calls[len(view.Calls)-1]})
	if err != nil {
		t.Fatalf("rebuild the last request: %v", err)
	}
	for _, node := range rebuilt.Path {
		record.last[node.NodeId] = true
	}
	return record
}

// The node of the entry a result's notice or stub names.
func (self *userBot9Record) entry(id string) *userBot9Node {
	if index := slices.IndexFunc(self.nodes, func(node *userBot9Node) bool { return node.entry.Id() == id }); 0 <= index {
		return self.nodes[index]
	}
	return nil
}

// The longest text the record keeps of callId's result: the result itself, beside any stub.
func (self *userBot9Record) whole(t testing.TB, callId string) string {
	t.Helper()
	text := ""
	for _, node := range self.nodes {
		if node.message != nil && node.message.Role() == sidecar.HarnessPiRoleToolResult && node.message.ToolCallId() == callId && len(text) < len(node.message.Text()) {
			text = node.message.Text()
		}
	}
	if text == "" {
		t.Fatalf("the record holds no result of %s", callId)
	}
	return text
}

// The turn of the assistant that made callId.
func (self *userBot9Record) asked(t testing.TB, callId string) *userBot9Node {
	t.Helper()
	for _, node := range self.nodes {
		if node.message != nil && node.message.Role() == sidecar.HarnessPiRoleAssistant &&
			slices.ContainsFunc(node.message.ToolCalls(), func(call *sidecar.HarnessPiToolCall) bool { return call.Id == callId }) {
			return node
		}
	}
	t.Fatalf("the record holds no turn that called %s", callId)
	return nil
}

// The change of model Sam took from the offer, as the record names it: by whom, and to what.
func checkUserBot9ModelChoice(ctx context.Context, t testing.TB, desk *userParDesk, runId sidecar.Id, model string) {
	t.Helper()
	userBot4Flush(ctx, t, desk.laptop.writer)
	view, err := desk.reader.SessionReader().Open(ctx, desk.vaultId, runId)
	if err != nil {
		t.Fatalf("open the signed run: %v", err)
	}
	checkUserBot9ModelChanges(t, view, model)
}

// The signed run holds one change of model that a failure's offer brought, to model.
func checkUserBot9ModelChanges(t testing.TB, view *sidecar.SessionRunView, model string) {
	t.Helper()
	changes := []string{}
	for _, node := range newUserBot9Record(t, view).nodes {
		var changedBy, to string
		entry := node.entry
		if entry.Type() == sidecar.HarnessPiEntryModelChange && json.Unmarshal(entry.Field("changedBy"), &changedBy) == nil &&
			json.Unmarshal(entry.Field("modelId"), &to) == nil && changedBy == sidecar.HarnessModelChangedByFailureChoice {
			changes = append(changes, to)
		}
	}
	if !slices.Equal(changes, []string{model}) {
		t.Fatalf("the record names %v as the models taken from the offer, want %s", changes, model)
	}
}

// Whether some node of the run has two turns after it.
func (self *userBot9Record) branches() bool {
	children := map[sidecar.Id]int{}
	for _, node := range self.nodes {
		if node.message != nil {
			children[node.parent]++
		}
	}
	return slices.ContainsFunc(self.nodes, func(node *userBot9Node) bool { return children[node.id] > 1 })
}

// The loop in the signed record: each try and its error once, the note after the first round, and the reset as a branch
// from the turn before the loop. Sam's terminal shows the same tree.
func checkUserBot9LoopRecord(ctx context.Context, t testing.TB, desk *userParDesk, runId sidecar.Id, model, lastError string) {
	t.Helper()
	record := readUserBot9Record(ctx, t, desk.laptop.record(ctx, t, runId, model))
	for round := 1; round <= 3; round++ {
		for try := 1; try <= 3; try++ {
			if text := record.whole(t, fmt.Sprintf("edit-%d-%d", round, try)); text != lastError {
				t.Fatalf("the record keeps %q for try %d of round %d", text, try, round)
			}
		}
	}
	notes := []*userBot9Node{}
	for _, node := range record.nodes {
		if node.custom == "ur-harness-guard" {
			notes = append(notes, node)
		}
	}
	if len(notes) != 2 {
		t.Fatalf("the record holds %d notes of the loop, want the note and the reset", len(notes))
	}
	note, reset := notes[0], notes[1]
	if strings.Contains(note.text, "Context restored") || !strings.HasPrefix(reset.text, "Context restored before the loop.") {
		t.Fatalf("the loop's notes read %q and %q", note.text, reset.text)
	}
	if before := record.asked(t, "edit-1-1").parent; reset.parent != before || note.parent == before || record.asked(t, "edit-3-1").parent != reset.id {
		t.Fatalf("the reset hangs from %s, want the turn before the loop, %s", reset.parent, before)
	}
	if record.last[record.asked(t, "edit-1-1").id] || record.last[record.asked(t, "edit-2-3").id] || !record.last[reset.id] {
		t.Fatal("the last request was still rendered from the turns the reset left")
	}
	shown := desk.laptop.cli.converse(ctx, nil, "harness", "show", runId.String())
	if shown.err != nil {
		t.Fatalf("ur harness show: %v\n%s", shown.err, shown.output)
	}
	for _, text := range []string{"Strong harness", "Repeated calls to edit", "Context restored before the loop.", "edit-1-1", "edit-3-3"} {
		if !strings.Contains(shown.output, text) {
			t.Fatalf("ur harness show %s lacks %q:\n%.3000s", runId, text, shown.output)
		}
	}
}

// Step 3 in Sam's enclave, where a command prints the whole log: the model gets its two ends, and lines 18,000 to
// 18,400 by the notice's id.
func testUserBot9EnclaveLog(ctx context.Context, t testing.TB, desk *userParDesk, repo *userBot9Repo, model string) {
	t.Helper()
	container := desk.build.container
	desk.build.clone(ctx, t, repo.id, container.root)
	agent := desk.build.open(ctx, t, "sam-build", model)
	reader := &userBot9Reader{userParAgent: agent, ctx: ctx}
	defer reader.close()
	reader.begin(t, "Which package fails in the middle of build.log?", desk.planned, "bash", map[string]any{"command": "cat build.log"})
	logCall := reader.lastId
	view := readUserBot9View(t, reader.step(t, "read", map[string]any{"path": "go.mod"}), logCall)
	if view.from > 18_000 || view.to < 18_400 || !strings.Contains(view.text, repo.log[0]) || !strings.Contains(view.text, repo.log[userBot9LogLines-1]) {
		t.Fatalf("the log came back without its ends, or leaves out only %d to %d", view.from, view.to)
	}
	reader.step(t, sidecar.HarnessToolResultRead, map[string]any{"id": view.id, "from": 18_000, "lines": 401})
	readCall := reader.lastId
	last := reader.end(t, "pkg/p217 is the one.")
	// a command's result is one line of JSON, so its lines end at the escapes
	want := strings.Join(repo.log[17_999:18_400], `\n`)
	if text := userBot9Result(t, last, readCall); !strings.Contains(text, want) || strings.Contains(text, `\n`+repo.log[17_998]+`\n`) || strings.Contains(text, `\n`+repo.log[18_400]+`\n`) {
		t.Fatalf("result_read did not return lines 18,000 to 18,400:\n%.600s", text)
	}
	runId := agent.Run().Id()
	agent.finish(t)
	record := readUserBot9Record(ctx, t, desk.build.record(ctx, t, runId, agent.model))
	if text := record.whole(t, logCall); !strings.Contains(text, strings.Join(repo.log, `\n`)) {
		t.Fatalf("the record keeps %d bytes of the log", len(text))
	}
}

// The shared close of one of BOT-9's cases at the desk.
func newUserBot9Close(t *testing.T) *userParDeskClose {
	t.Helper()
	return newUserParDeskClose(t, "BOT-9", "default", &userParDeskReads{
		Once:   "the model's script holds each turn to one request, and a turn left over fails the desk (withUserParDesk)",
		Money:  "the models run on Sam's own machines and the world has no broker, so nothing can be charged",
		Record: "Sam's second device opens each run's signed session and rebuilds its calls (userParMachine.record, readUserBot9Record)",
		Screen: "each step compares the app's events, the terminal's output and the offers Sam answers with what happened",
	})
}

// Sam's agent on a cheap model in a strong harness: its bad calls, its loop and its long results.
func TestE2eUserBot9(t *testing.T) {
	const name = "slips"
	closing := newUserBot9Close(t)
	args := &userParDeskArgs{Who: "sam", Close: closing, Build: newUserParContainer(t), Models: []*sidecar.InferManifestModel{userBot9Model(name, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "BOT-9", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		serveUserBotShow(t, desk.laptop)
		model := userParDeskModelName(name)
		repo := newUserBot9Repo(ctx, t, desk)
		agent := desk.laptop.open(ctx, t, "sam-fix", model)
		if held := sidecar.HarnessAgentStrength(agent.HarnessAgent); held != sidecar.HarnessStrengthStrong {
			t.Fatalf("the agent runs in the %s harness", held)
		}
		clone := filepath.Join(agent.workspace, "clone")
		desk.laptop.clone(ctx, t, repo.id, clone)
		testUserBot9BadCalls(ctx, t, agent, repo)
		lastError := testUserBot9Loop(ctx, t, agent)
		userRestoreCheckFile(t, clone, "internal/parser/parser.go", repo.pathTexts["internal/parser/parser.go"])
		runId := agent.Run().Id()
		agent.finish(t)
		checkUserBot9LoopRecord(ctx, t, desk, runId, model, lastError)
		desk.outage(ctx, t, repo.id, "go.mod")

		agent = desk.laptop.open(ctx, t, "sam-log", model)
		desk.laptop.clone(ctx, t, repo.id, filepath.Join(agent.workspace, "clone"))
		testUserBot9LongRun(ctx, t, agent, repo)
		testUserBot9EnclaveLog(ctx, t, desk, repo, model)
	})
}

// Also: a response cut at its output limit runs none of its calls, and a final answer cut there is continued twice.
func TestE2eUserBot9CutAnswers(t *testing.T) {
	const name = "slips"
	args := &userParDeskArgs{Who: "sam", Close: newUserBot9Close(t), Models: []*sidecar.InferManifestModel{userBot9Model(name, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "BOT-9", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		model := userParDeskModelName(name)
		repoId := desk.laptop.source(ctx, t, map[string]string{"notes.md": desk.canary("Sam's notes of the parser") + "\n"})
		agent := desk.laptop.open(ctx, t, "sam-long", model)
		desk.laptop.clone(ctx, t, repoId, filepath.Join(agent.workspace, "clone"))
		full := &sidecar.InferUsage{InputTokens: 90, OutputTokens: uint64(userParMaxOutput(t, desk, model))}

		const split = "Shorten or split the tool call and try again."
		first, second := desk.canary("the first half of the parser's story")+"\n", desk.canary("the second half of the parser's story")+"\n"
		const prompt, answer = "Write the parser's story in two parts.", "Both parts are written."
		cut := agent.prompted(prompt, userBot9Call(t, "cut-first", "write", map[string]any{"path": "story.md", "content": first}),
			&computetest.ScriptedToolCall{Id: "cut-second", Name: "write", Arguments: `{"path":"more.md","content":"the second half beg`})
		cut.Usage = full
		desk.plannedFiles(t, []string{"story.md", "more.md"}, cut,
			agent.after("cut-second", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{
				userBot9Call(t, "first-half", "write", map[string]any{"path": "story.md", "content": first})}}),
			agent.after("first-half", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{
				userBot9Call(t, "second-half", "write", map[string]any{"path": "more.md", "content": second})}}),
			agent.after("second-half", &computetest.ScriptedTurn{Text: []string{answer}}))
		from := agent.prompt(t, prompt)
		events := agent.settled(t, from)
		for _, id := range []string{"cut-first", "cut-second"} {
			if call := userParCallOf(t, events, from, id); !call.failed || !strings.Contains(call.text, split) {
				t.Fatalf("%s of the cut response came back failed=%t: %s", id, call.failed, call.text)
			}
		}
		for _, id := range []string{"first-half", "second-half"} {
			if call := userParCallOf(t, events, from, id); call.failed {
				t.Fatalf("%s failed: %s", id, call.text)
			}
		}
		userRestoreCheckFile(t, agent.workspace, "story.md", first)
		userRestoreCheckFile(t, agent.workspace, "more.md", second)

		// each part of the answer reaches the output limit, and the third is the last the run asks for
		const ask, more = "Tell me the whole story.", "Continue exactly where you stopped."
		parts := []string{"The parser began ", "as one function ", "and ends here"}
		script := desk.script(t,
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: ask}, Text: parts[:1], Usage: full},
			agent.told(more, &computetest.ScriptedTurn{Text: parts[1:2], Usage: full}),
			agent.told(more, &computetest.ScriptedTurn{Text: parts[2:], Usage: full}))
		from = agent.prompt(t, ask)
		events = agent.settled(t, from)
		said := []string{}
		for _, event := range events[from:] {
			if message := event.Message(); event.Type == sidecar.HarnessEventMessageEnd && message != nil && message.Role() == sidecar.HarnessPiRoleAssistant {
				said = append(said, message.Text())
			}
		}
		if !slices.Equal(said, parts) {
			t.Fatalf("the app showed the answer as %q, want %q", said, parts)
		}
		if heard := userParHeard(script.request(t, 2), more); len(heard) != 2 {
			t.Fatalf("the model was asked to go on %d times, want 2", len(heard))
		}
		runId := agent.Run().Id()
		agent.finish(t)
		desk.laptop.record(ctx, t, runId, model)
		desk.outage(ctx, t, repoId, "notes.md")
	})
}

// Also: the same model in a weak harness, which takes no note and no reset: the fifth of one call ends the run, and Sam
// has it go on with another model.
func TestE2eUserBot9Weak(t *testing.T) {
	const name, other = "slips", "steady"
	args := &userParDeskArgs{Who: "sam", Close: newUserBot9Close(t), Models: []*sidecar.InferManifestModel{
		userBot9Model(name, sidecar.HarnessStrengthWeak), userBot9Model(other, sidecar.HarnessStrengthWeak)}}
	withUserParDesk(t, "BOT-9", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		model := userParDeskModelName(name)
		repoId := desk.laptop.source(ctx, t, map[string]string{"notes.md": desk.canary("Sam's notes of the parser") + "\n"})
		agent := desk.laptop.open(ctx, t, "sam-weak", model)
		if held := sidecar.HarnessAgentStrength(agent.HarnessAgent); held != sidecar.HarnessStrengthWeak {
			t.Fatalf("the agent runs in the %s harness", held)
		}
		desk.laptop.clone(ctx, t, repoId, filepath.Join(agent.workspace, "clone"))
		const prompt, repeats = "What do my notes say?", 5
		turns := []*computetest.ScriptedTurn{}
		for try := 1; try <= repeats; try++ {
			call := userBot9Call(t, fmt.Sprintf("read-%d", try), "read", map[string]any{"path": "clone/minutes/of/the/meeting.txt"})
			if try == 1 {
				turns = append(turns, agent.prompted(prompt, call))
			} else {
				turns = append(turns, agent.after(fmt.Sprintf("read-%d", try-1), &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{call}}))
			}
		}
		script := desk.script(t, turns...)
		const answer = "Your notes are about the parser."
		from := agent.prompt(t, prompt)
		offer := agent.awaitOffer(t, from, "Repeated calls to read with the same arguments")
		if stages := userBot9Loops(t, agent.feed.shown(), from, "read"); !slices.Equal(stages, []string{"stop"}) {
			t.Fatalf("a weak harness showed the loop's stages %v", stages)
		}
		for try := 1; try <= repeats; try++ {
			if heard := userParHeard(script.request(t, try-1), "Repeated calls"); len(heard) != 0 {
				t.Fatalf("a weak harness told the model of its loop: %q", heard)
			}
		}
		next := userParDeskModelName(other)
		picked := &userParAgent{model: next}
		desk.script(t, picked.after(fmt.Sprintf("read-%d", repeats), &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{
			userBot9Call(t, "read-notes", "read", map[string]any{"path": "clone/notes.md"})}}),
			picked.after("read-notes", &computetest.ScriptedTurn{Text: []string{answer}}))
		shown := len(agent.feed.shown())
		agent.respond(t, offer, map[string]any{"value": sidecar.HarnessFailureAnotherModel})
		events := agent.feed.await(t, "the models Sam may take", func(events []*sidecar.HarnessEvent) bool {
			return 0 <= userParIndex(events, shown, sidecar.HarnessEventUiRequest, "")
		})
		models := events[userParIndex(events, shown, sidecar.HarnessEventUiRequest, "")].UiRequest()
		if !slices.Equal(models.Options, []string{next}) && !slices.Equal(models.Options, []string{model, next}) {
			t.Fatalf("Sam is offered the models %v", models.Options)
		}
		agent.respond(t, models, map[string]any{"value": next})
		agent.settled(t, from)
		runId := agent.Run().Id()
		agent.finish(t)
		checkUserBot9ModelChoice(ctx, t, desk, runId, next)
		desk.outage(ctx, t, repoId, "notes.md")
	})
}
