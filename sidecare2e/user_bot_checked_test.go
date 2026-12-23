//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-10: "done" is checked. Dana's laptop and enclave (user_par_laptop_test.go) run agents on a cheap model that says
// it is done when it isn't: a file that doesn't parse, tests that fail, a night's run nobody watched. The product runs
// each check, sends the failure back, starts over, and says in every view what it checked. The scripted model is the
// maker's, and the enclave's container answers go test from the files the agent left.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot10Cheap   = "cheap"
	userBot10Careful = "careful"
	// the test command the enclave finds for a Go repo
	userBot10Test = "go test ./..."
	// two answers an attempt, one before its repair and one after, and three attempts
	userBot10Answers = 6
	// the most between scheduling the night's program and its start, whose time is a whole minute
	userBot10StartLimit = 90 * time.Second
)

// The enclave's go: the runner has no toolchain, so it says what go test would of the repo's three functions.
const userBot10Go = `#!/bin/bash
status=0
expect() {
  if [[ -f $1 ]] && ! grep -q "$2" "$1"; then
    printf -- '--- FAIL: %s (0.00s)\n    %s\n' "$3" "$4"
    status=1
  fi
}
expect sum.go 'return a + b' TestSum 'sum_test.go:7: Sum(2, 3) = -1, want 5'
expect area.go 'return a \* b' TestArea 'area_test.go:7: Area(2, 3) = 10, want 6'
expect round.go 'return 5' TestRound 'round_test.go:7: Round(5) = 0, want 5'
if [[ $status -eq 0 ]]; then echo 'ok  	example.com/orchard	0.004s'; else echo 'FAIL'; fi
exit $status
`

// The cheap model with the bench's setting for one whose broken files are caught at the end of its run and not at the
// write, and the careful one Dana falls back on.
func userBot10Models() []*sidecar.InferManifestModel {
	cheap := userParDeskModel(userBot10Cheap, sidecar.HarnessStrengthStrong)
	cheap.HarnessSettings = &sidecar.HarnessModelSettings{ParseGates: sidecar.HarnessSwitchOff, MeasuredOn: "2026-12-14"}
	return []*sidecar.InferManifestModel{cheap, userParDeskModel(userBot10Careful, sidecar.HarnessStrengthStrong)}
}

// A run's check as one view has it.
type userBot10Check struct {
	Result string
	Detail string
}

// The words every view shows a check in.
func (self userBot10Check) text() string { return sidecar.HarnessCheckText(self.Result, self.Detail) }

// What the run's end says of its check, for the turn begun at from.
func userBot10End(t testing.TB, events []*sidecar.HarnessEvent, from int) userBot10Check {
	t.Helper()
	check := userBot10Check{}
	index := userParIndex(events, from, sidecar.HarnessEventAgentEnd, "")
	if index < 0 || !events[index].Decode("check", &check.Result) {
		t.Fatalf("the run's end carries no check\n%s", userParShown(events[from:]))
	}
	events[index].Decode("checkDetail", &check.Detail)
	return check
}

// The turn begun at from ended with want.
func checkUserBot10End(t testing.TB, events []*sidecar.HarnessEvent, from int, want userBot10Check) {
	t.Helper()
	if check := userBot10End(t, events, from); check != want {
		t.Fatalf("the run ended with %q, want %q\n%s", check.text(), want.text(), userParShown(events[from:]))
	}
}

func userBot10Passed(detail string) userBot10Check {
	return userBot10Check{Result: "passed", Detail: detail}
}

// What Dana's terminal printed of a turn she types and watches to its end, where it says what was checked.
func userBot10Terminal(ctx context.Context, t testing.TB, cli *userGatewayCli, name, prompt string, want userBot10Check) string {
	t.Helper()
	output, err := userBotFileTerminalUntil(ctx, cli, name, prompt, func(output string) bool { return strings.Contains(output, want.text()) })
	if err != nil {
		t.Fatalf("ur harness does not print %q: %v", want.text(), err)
	}
	return output
}

// What the product told the model of a failed check, from the request the index-th turn answered.
func userBot10Told(t testing.TB, script *userParScript, index int) string {
	t.Helper()
	heard := userParHeard(script.request(t, index), "Check failed. Repair the result before delivering it.")
	if len(heard) == 0 {
		t.Fatalf("the request of turn %d carries no failed check", index+1)
	}
	return heard[len(heard)-1]
}

// Step 1. A YAML file that parses is said to parse. Broken JSON goes back to the model once with the parser's error, and
// what it then writes is checked again. Dana does the second from her terminal.
func testUserBot10Files(ctx context.Context, t testing.TB, desk *userParDesk) {
	t.Helper()
	const appPath, serversPath = "config/app.yaml", "config/servers.json"
	// neither prompt names a file, which would have the strong harness ask for a grade as well
	const name, yamlPrompt, jsonPrompt = "dana-files", "Move the app to port 8080.", "List both servers beside the app."
	agent := desk.laptop.open(ctx, t, name, userParDeskModelName(userBot10Cheap))
	if err := os.Mkdir(filepath.Join(agent.workspace, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agent.workspace, appPath), []byte("# "+desk.canary("the orchard's app")+"\nport: 8000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	desk.planned(t,
		agent.prompted(yamlPrompt, userBot9Call(t, "port", "edit", map[string]any{"path": appPath,
			"edits": []map[string]string{{"oldText": "port: 8000", "newText": "port: 8080"}}})),
		agent.after("port", &computetest.ScriptedTurn{Text: []string{"The app listens on port 8080 now."}}))
	from := agent.prompt(t, yamlPrompt)
	checkUserBot10End(t, agent.settled(t, from), from, userBot10Passed("files parse ("+appPath+")"))

	const repaired = "Both servers are listed, and the file is whole."
	broken, whole := `{"servers": ["east", "west"`, `{"servers": ["east", "west"]}`
	write := func(id, text string) *computetest.ScriptedToolCall {
		return userBot9Call(t, id, "write", map[string]any{"path": serversPath, "content": text})
	}
	script := desk.planned(t,
		agent.prompted(jsonPrompt, write("broken", broken)),
		agent.after("broken", &computetest.ScriptedTurn{Text: []string{"Both servers are listed. Done."}}),
		agent.told("Check failed. Repair", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{write("whole", whole)}}),
		agent.after("whole", &computetest.ScriptedTurn{Text: []string{repaired}}))
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	from = len(agent.feed.shown())
	want := userBot10Passed("files parse (" + serversPath + ")")
	output := userBot10Terminal(ctx, t, desk.laptop.cli, name, jsonPrompt, want)
	if !strings.Contains(output, repaired) || strings.Contains(output, "Check failed:") {
		t.Fatalf("ur harness prints more than the repaired answer and %q: %.6000q", want.text(), output)
	}
	checkUserBot10End(t, agent.settled(t, from), from, want)
	parser := json.Unmarshal([]byte(broken), new(any)).Error()
	if told := userBot10Told(t, script, 2); !strings.Contains(told, parser) {
		t.Fatalf("the model was told %q, want the parser's %q", told, parser)
	}
	if heard := userParHeard(script.request(t, 3), parser); len(heard) != 1 {
		t.Fatalf("the parser's error went to the model %d times", len(heard))
	}
	if data, err := os.ReadFile(filepath.Join(agent.workspace, serversPath)); err != nil || string(data) != whole {
		t.Fatalf("the servers' file holds %q, %v", data, err)
	}
	agent.finish(t)
}

// Dana's enclave and phone, for the two steps that run there.
type userBot10Night struct {
	desk      *userParDesk
	container *userParContainer
	phone     *userParPhone
	repoId    sidecar.Id
	pathTexts map[string]string
}

// The test runs of the container's agents so far.
func (self *userBot10Night) tests() int {
	count := 0
	for _, run := range self.container.started() {
		if run.command == userBot10Test {
			count++
		}
	}
	return count
}

func (self *userBot10Night) edit(t testing.TB, id, path, from, to string) *computetest.ScriptedToolCall {
	t.Helper()
	return userBot9Call(t, id, "edit", map[string]any{"path": path, "edits": []map[string]string{{"oldText": from, "newText": to}}})
}

// The turns of three attempts that all fail: each changes path to something else that is wrong, says it is done, and
// says so again when its check comes back. first is what the first attempt answers.
func (self *userBot10Night) failing(t testing.TB, agent *userParAgent, first func(call *computetest.ScriptedToolCall) *computetest.ScriptedTurn, name, path, body string) []*computetest.ScriptedTurn {
	t.Helper()
	turns := []*computetest.ScriptedTurn{}
	last := body
	for attempt := 1; attempt <= userBot10Answers/2; attempt++ {
		id, next := fmt.Sprintf("%s-%d", name, attempt), fmt.Sprintf("return -%d", attempt)
		call := self.edit(t, id, path, last, next)
		last = next
		if attempt == 1 {
			turns = append(turns, first(call))
		} else {
			turns = append(turns, agent.told(fmt.Sprintf("Attempt %d.", attempt), &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{call}}))
		}
		turns = append(turns, agent.after(id, &computetest.ScriptedTurn{Text: []string{fmt.Sprintf("Try %d is in. All tests pass.", attempt)}}),
			agent.told("Check failed. Repair", &computetest.ScriptedTurn{Text: []string{fmt.Sprintf("I looked again at try %d. The tests pass.", attempt)}}))
	}
	return turns
}

// Three attempts went to the model as they should: a failure goes back once within its attempt, and the attempt after it
// starts at the prompt again with the failure's evidence and none of the talk before it.
func (self *userBot10Night) checkAttempts(t testing.TB, script *userParScript, name, path string, failures ...string) {
	t.Helper()
	for attempt := 1; attempt <= userBot10Answers/2; attempt++ {
		first, repair := script.request(t, 3*(attempt-1)), script.request(t, 3*(attempt-1)+2)
		told := userParHeard(repair, "Check failed. Repair")
		wantCount := 1
		if 1 < attempt {
			// the evidence the attempt began with stays in its context
			wantCount = 2
		}
		if len(told) != wantCount {
			t.Fatalf("attempt %d was told of a failed check %d times, want %d", attempt, len(told), wantCount)
		}
		for _, failure := range append([]string{"the report claims the failing tests passed"}, failures...) {
			if !strings.Contains(told[len(told)-1], failure) {
				t.Fatalf("attempt %d was told %q, without %q", attempt, told[len(told)-1], failure)
			}
		}
		if attempt == 1 {
			continue
		}
		evidence := userParHeard(first, "Check failed. Repair")
		if len(evidence) != 1 || !strings.HasPrefix(evidence[0], fmt.Sprintf("Attempt %d.", attempt)) || !strings.Contains(evidence[0], path) {
			t.Fatalf("attempt %d began with %q", attempt, evidence)
		}
		for before := 1; before < attempt; before++ {
			if id := fmt.Sprintf("%s-%d", name, before); userBot9HasCall(first, id) || userBot9Holds(first, fmt.Sprintf("Try %d is in", before)) ||
				userBot9Holds(first, fmt.Sprintf("I looked again at try %d", before)) {
				t.Fatalf("attempt %d still carries attempt %d's conversation", attempt, before)
			}
		}
	}
}

// Step 2. The agent says the tests pass when two fail. Three attempts later the run asks, and Dana, on her phone, gives
// the work to another model, which passes.
func (self *userBot10Night) testClaims(ctx context.Context, t testing.TB) {
	t.Helper()
	const name, prompt, answer = "dana-build", "Make the tests pass.", "Sum adds and Area multiplies. All tests pass."
	cheap, careful := userParDeskModelName(userBot10Cheap), userParDeskModelName(userBot10Careful)
	desk := self.desk
	agent := desk.build.open(ctx, t, name, cheap)
	self.phone.follow(t)
	phoneFeed := newUserParFeed(ctx, desk.settings, agent.id)
	defer self.phone.view.AddListener(phoneFeed).Close()

	script := desk.plannedFiles(t, []string{"sum.go", "area.go"}, self.failing(t, agent, func(call *computetest.ScriptedToolCall) *computetest.ScriptedTurn {
		return agent.prompted(prompt, call)
	}, "sum", "sum.go", "return a - b")...)
	from := agent.prompt(t, prompt)
	offer := agent.awaitOffer(t, from, "TestSum")
	if self.tests() != userBot10Answers {
		t.Fatalf("the enclave ran the tests %d times for %d answers", self.tests(), userBot10Answers)
	}
	self.checkAttempts(t, script, "sum", "sum.go", "TestSum", "Sum(2, 3) = -1, want 5", "TestArea", "Area(2, 3) = 10, want 6")
	if !strings.Contains(offer.Title, sidecar.HarnessStopCheckFailed) || !strings.Contains(offer.Title, cheap) {
		t.Fatalf("the enclave's app asks %q", offer.Title)
	}

	// what the careful model does with it, which it is told as the cheap one was
	last := fmt.Sprintf("return -%d", userBot10Answers/2)
	picked := *agent
	picked.model = careful
	fixed := desk.script(t,
		picked.told("Attempt 1.", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{
			self.edit(t, "fix-sum", "sum.go", last, "return a + b"), self.edit(t, "fix-area", "area.go", "return 2 * (a + b)", "return a * b")}}),
		picked.after("fix-area", &computetest.ScriptedTurn{Text: []string{answer}}))
	self.pick(t, phoneFeed, careful)
	events := agent.settled(t, from)
	want := userBot10Passed("tests pass, files parse (area.go, sum.go)")
	checkUserBot10End(t, events, from, want)
	if self.tests() != userBot10Answers+1 {
		t.Fatalf("the enclave ran the tests %d times", self.tests())
	}
	if evidence := userBot10Told(t, fixed, 0); !strings.Contains(evidence, "TestArea") || userBot9HasCall(fixed.request(t, 0), "sum-3") {
		t.Fatalf("the picked model began with %q", evidence)
	}
	if 0 <= userParIndex(events, from, sidecar.HarnessEventApprovalPending, "") {
		t.Fatal("a check asked Dana for something")
	}

	// the phone followed the run, and its lists say the same later
	shown := phoneFeed.await(t, "the run's end on the phone", func(events []*sidecar.HarnessEvent) bool {
		return 0 <= userParIndex(events, 0, sidecar.HarnessEventAgentEnd, "")
	})
	checkUserBot10End(t, shown, 0, want)
	self.phone.awaitCheck(ctx, t, name, want)
	self.checkRecord(ctx, t, agent, careful)
	agent.finish(t)
}

// Dana answers the offer on her phone with another model, and picks model from the list that follows.
func (self *userBot10Night) pick(t testing.TB, feed *userParFeed, model string) {
	t.Helper()
	asked := func(what string, index int) *sidecar.HarnessUiRequest {
		requests := []*sidecar.HarnessUiRequest{}
		feed.await(t, what, func(events []*sidecar.HarnessEvent) bool {
			requests = requests[:0]
			for _, event := range events {
				if event.Type == sidecar.HarnessEventUiRequest {
					requests = append(requests, event.UiRequest())
				}
			}
			return index < len(requests)
		})
		return requests[index]
	}
	answer := func(request *sidecar.HarnessUiRequest, value string) {
		if err := self.phone.view.RespondUi(request.Id, fmt.Sprintf(`{"value":%q}`, value)); err != nil {
			t.Fatalf("answer %q with %q on the phone: %v", request.Title, value, err)
		}
	}
	offer := asked("the offer on the phone", 0)
	if options := []string{sidecar.HarnessFailureRetry, sidecar.HarnessFailureAnotherModel, sidecar.HarnessFailureLocal}; offer.Method != sidecar.HarnessUiSelect || !slices.Equal(offer.Options, options) {
		t.Fatalf("the phone offers %+v, want %v", offer, options)
	}
	answer(offer, sidecar.HarnessFailureAnotherModel)
	models := asked("the models on the phone", 1)
	if models.Method != sidecar.HarnessUiSelect || !slices.Contains(models.Options, model) || slices.Contains(models.Options, userParDeskModelName(userBot10Cheap)) {
		t.Fatalf("the phone lists %+v, without %s or with the model that failed", models, model)
	}
	answer(models, model)
}

// Waits until the agent's card on the phone says how its last run ended.
func (self *userParPhone) awaitCheck(ctx context.Context, t testing.TB, name string, want userBot10Check) {
	t.Helper()
	seen := ""
	defer func() {
		if t.Failed() {
			t.Logf("%s's card on the phone last said %s", name, seen)
		}
	}()
	awaitPassiveVaultT3(t, ctx, name+"'s check on its card on the phone", func(context.Context) (bool, error) {
		listed := readUserBotAgentsJson[sidecar.AgentList](t, self.app.Agents().List)
		for _, entry := range listed.Agents {
			if entry != nil && entry.Name == name && entry.Check != nil {
				seen = entry.Check.Text()
				return seen == want.text(), nil
			}
		}
		return false, nil
	})
}

// The signed run names the model Dana picked, and that the failure's offer took it.
func (self *userBot10Night) checkRecord(ctx context.Context, t testing.TB, agent *userParAgent, model string) {
	t.Helper()
	userBot4Flush(ctx, t, self.desk.build.writer)
	view, err := self.desk.reader.SessionReader().Open(ctx, self.desk.vaultId, agent.Run().Id())
	if err != nil {
		t.Fatalf("open the signed run: %v", err)
	}
	checkUserBot9ModelChanges(t, view, model)
}

// Step 3. The night's program meets the same failure with nobody at it. After three attempts it moves to the model Dana
// set as its fallback, says so, and its page says the tests passed.
func (self *userBot10Night) testNight(ctx context.Context, t testing.TB) {
	t.Helper()
	const name = "nightly-tests"
	cheap, careful := userParDeskModelName(userBot10Cheap), userParDeskModelName(userBot10Careful)
	desk := self.desk
	// what the day's last push left for the night
	if err := os.WriteFile(filepath.Join(self.container.root, "round.go"), []byte("package orchard\n\n// "+desk.canary("Round goes to the nearest five")+
		"\nfunc Round(n int) int {\n\treturn 0\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ran := self.tests()
	late := *desk.settings
	late.ShownTimeout += userBot10StartLimit
	night := &userParAgent{machine: desk.build, model: cheap, feed: newUserParFeed(ctx, &late, "")}
	defer desk.build.harness.Subscribe(func(event *sidecar.HarnessEvent) {
		if encoded, err := event.Json(); err == nil {
			night.feed.OnEvent(string(encoded))
		}
	})()
	const switched = "Switching to the configured fallback "
	fallen := *night
	fallen.model = careful
	turns := self.failing(t, night, func(call *computetest.ScriptedToolCall) *computetest.ScriptedTurn {
		return night.next(&computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{call}})
	}, "round", "round.go", "return 0")
	script := desk.script(t, append(turns,
		fallen.told(switched, &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{
			self.edit(t, "fix-round", "round.go", fmt.Sprintf("return -%d", userBot10Answers/2), "return 5 * ((n + 2) / 5)")}}),
		fallen.after("fix-round", &computetest.ScriptedTurn{Text: []string{"Round goes to the nearest five. All tests pass."}}))...)
	programId := self.schedule(ctx, t, "Mends what the day broke", sidecar.HarnessAgentSpec{Name: name, Model: cheap, Fallback: careful,
		Instructions: "Make the tests pass.", Tools: []string{"bash", "edit", "read", "write"}})

	started := night.feed.await(t, "the night's run to start", func(events []*sidecar.HarnessEvent) bool { return 0 < len(events) })
	night.id = started[0].Agent
	night.HarnessAgent = userBotFileAgent(t, desk.build.core, night.id)
	events := night.settled(t, 0)
	want := userBot10Passed("tests pass, files parse (round.go)")
	checkUserBot10End(t, events, 0, want)
	self.checkAttempts(t, script, "round", "round.go", "TestRound", "Round(5) = 0, want 5")
	moved := script.request(t, userBot10Answers/2*3)
	if heard := userParHeard(moved, switched+careful+"."); len(heard) != 1 || !strings.Contains(heard[0], "TestRound") || moved.Request.Model != careful {
		t.Fatalf("the night's run moved with %q to %s", heard, moved.Request.Model)
	}
	if !strings.Contains(userParShown(events), switched+careful) {
		t.Fatalf("the run does not say it moved to %s\n%s", careful, userParShown(events))
	}
	if self.tests() != ran+userBot10Answers+1 {
		t.Fatalf("the night's run ran the tests %d times", self.tests()-ran)
	}

	// Dana reads it in the morning: her phone's page of the program, and the same from her laptop's terminal
	awaitPassiveVaultT3(t, ctx, "the night's check on the program's page on the phone", func(context.Context) (bool, error) {
		page := readUserBotAgentsJson[sidecar.ProgramPage](t, func() (string, error) { return self.phone.app.Programs().Show(programId.String()) })
		return len(page.Runs) == 1 && page.Runs[0].Check != nil && page.Runs[0].Check.Text() == want.text(), nil
	})
	listed := readUserBotAgentsJson[sidecar.ProgramListView](t, func() (string, error) { return self.phone.app.Programs().List(`{}`) })
	if !slices.ContainsFunc(slices.Concat(listed.All, listed.Recent, listed.Scheduled, listed.Favorites), func(row *sidecar.ProgramListRow) bool { return row.Id == programId && row.Name == name }) {
		t.Fatalf("the phone's programs do not list %s", name)
	}
	shown := ""
	awaitPassiveVaultT3(t, ctx, "the night's check in ur program show", func(ctx context.Context) (bool, error) {
		output, err := desk.laptop.cli.command(ctx, desk.laptop.cli.executable, "program", "show", programId.String()).CombinedOutput()
		if err != nil {
			return false, fmt.Errorf("ur program show: %w: %s", err, output)
		}
		shown = string(output)
		return strings.Contains(shown, want.text()), nil
	})
}

// Has Dana keep a program whose one agent runs at night as spec says, schedule it on her enclave, and approve that on her
// phone, whose card names the model and the one it falls back on.
func (self *userBot10Night) schedule(ctx context.Context, t testing.TB, description string, spec sidecar.HarnessAgentSpec) sidecar.Id {
	t.Helper()
	return self.scheduleWhen(ctx, t, description, spec, func() (string, time.Time) {
		target := time.Now().UTC().Add(userBot10StartLimit).Truncate(time.Minute)
		return "once " + target.Format("2006-01-02 15:04"), target
	}, time.Now)
}

// The same on the trigger when answers as the schedule is reviewed. It must be filed before the time when gives, by the
// schedules' clock.
func (self *userBot10Night) scheduleWhen(ctx context.Context, t testing.TB, description string, spec sidecar.HarnessAgentSpec,
	when func() (string, time.Time), now func() time.Time) sidecar.Id {
	t.Helper()
	desk := self.desk
	core := desk.build.core
	gate, err := desk.world.InstallApprovalGate(ctx, desk.build.device)
	if err != nil {
		t.Fatalf("open the enclave's approvals: %v", err)
	}
	userProgramWrite(ctx, t, core.EvsClient().Repo(desk.vaultId), userBot5VaultPath, []byte(userBot5VaultNote))
	answers := userBot5ApprovalReplica(ctx, t, self.phone.app, desk.build.device, desk.vaultId)
	remove, err := desk.build.git.daemon.HostLocalProgramSchedules(core.Identity().NetworkId)
	if err != nil {
		t.Fatalf("host the enclave's schedules: %v", err)
	}
	t.Cleanup(remove)

	spec.Profile, spec.Reviewer, spec.SingleAttempt = sidecar.HarnessProfileEnclave, &sidecar.HarnessReviewer{Model: "auto"}, true
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: spec.Name, Description: description,
		Entry: spec.Name, Trusted: true, Favorite: true, Agents: []sidecar.ProgramAgent{{Role: "Tender", Spec: spec}}}
	store, err := core.ProgramStore()
	if err != nil {
		t.Fatalf("open the enclave's programs: %v", err)
	}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("keep the program: %v", err)
	}
	if err := desk.build.writer.Flush(ctx); err != nil {
		t.Fatalf("send the program: %v", err)
	}
	sheet, err := core.ProgramSchedules()
	if err != nil {
		t.Fatalf("open the enclave's schedules: %v", err)
	}
	pause := uint32(userParPauseLimit / time.Minute)
	trigger, target := when()
	review, err := sheet.Review(ctx, program.Id, &sidecar.ProgramPageScheduleRequest{
		Trigger: trigger, Zone: "UTC", Runner: core.Identity().SidecarId.String(), RunnerName: "Dana's enclave",
		Scope: &sidecar.ProgramStandingScope{}, Tools: spec.Tools, RunBudgetNanoUsd: 1_000_000, MonthBudgetNanoUsd: 10_000_000, PauseLimitMinutes: &pause,
	})
	if err != nil {
		t.Fatalf("review the schedule: %v", err)
	}
	pending, err := sheet.Schedule(ctx, review.ReviewId)
	if err != nil || pending.State != sidecar.ProgramPageStatePending || pending.ApprovalId == nil {
		t.Fatalf("ask Dana to approve the schedule: %+v, %v", pending, err)
	}
	if err := desk.build.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	approvals := self.phone.app.GetApprovals()
	item := awaitUserRecordApprovalItem(ctx, t, approvals, *pending.ApprovalId)
	if !strings.Contains(item.Text, spec.Model) || spec.Fallback != "" && !strings.Contains(item.Text, "moves to model "+spec.Fallback) {
		t.Fatalf("the phone's card does not name the model and its fallback: %s", item.Text)
	}
	s12SdkResult(ctx, t, "approve the schedule on Dana's phone", func(callback sdk.SidecarResultCallback) {
		approvals.Decide(item.ApprovalId, sdk.SidecarDecisionApprove, callback)
	})
	if err := answers.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	filed, err := sheet.Schedule(ctx, review.ReviewId)
	if err != nil || filed.State != sidecar.ProgramPageStateFiled || filed.ScheduleId == nil || !now().Before(target) {
		t.Fatalf("file the approved schedule before %s: %+v, %v", target, filed, err)
	}
	if err := desk.build.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return program.Id
}

// The shared close of one of BOT-10's cases at the desk.
func newUserBot10Close(t *testing.T) *userParDeskClose {
	t.Helper()
	return newUserParDeskClose(t, "BOT-10", "default", &userParDeskReads{
		Once:   "the model's script holds each turn to one request, and a turn left over fails the desk (withUserParDesk)",
		Money:  "the models run on Dana's own machines and the world has no broker, so nothing can be charged",
		Record: "Dana's second device opens the signed sessions (userBot10Night.checkRecord, userParMachine.record)",
		Screen: "each step compares the app, the terminal, the phone's card and the program's page with what was checked",
	})
}

// Dana's agents say they are done, and each result says what was checked: on her laptop, in her enclave, and at night.
func TestE2eUserBot10(t *testing.T) {
	closing := newUserBot10Close(t)
	container := newUserParContainer(t)
	args := &userParDeskArgs{Who: "dana", Close: closing, Models: userBot10Models(), Build: container, Device: func(settings *sidecar.SidecarSettings) {
		settings.Skill.StatusMinInterval = time.Second
	}}
	withUserParDesk(t, "BOT-10", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		testUserBot10Files(ctx, t, desk)

		night := &userBot10Night{desk: desk, container: container, pathTexts: map[string]string{
			"go.mod":       "module example.com/orchard\n\ngo 1.27\n",
			"sum.go":       "package orchard\n\n// " + desk.canary("Sum adds two crates") + "\nfunc Sum(a, b int) int {\n\treturn a - b\n}\n",
			"area.go":      "package orchard\n\n// " + desk.canary("Area of a row of trees") + "\nfunc Area(a, b int) int {\n\treturn 2 * (a + b)\n}\n",
			"sum_test.go":  "package orchard\n\n// " + desk.canary("TestSum wants 5 of 2 and 3") + "\n",
			"area_test.go": "package orchard\n\n// " + desk.canary("TestArea wants 6 of 2 and 3") + "\n",
		}}
		if err := os.WriteFile(filepath.Join(container.bin, "go"), []byte(userBot10Go), 0o755); err != nil {
			t.Fatal(err)
		}
		night.repoId = desk.laptop.source(ctx, t, night.pathTexts)
		desk.build.clone(ctx, t, night.repoId, container.root)
		night.phone = desk.openPhoneTo(ctx, t, desk.build)
		defer night.phone.close(t)
		for _, method := range sidecar.ProgramDaemonMethods(desk.laptop.git.daemon) {
			if err := desk.laptop.git.daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}
		night.testClaims(ctx, t)
		desk.outage(ctx, t, night.repoId, "sum.go")
		night.testNight(ctx, t)
	})
}

// Also: Dana's calendar takes the agent's event, and someone moves it from the calendar app before the product reads it
// back. The check fails with the write that differs, and the agent doesn't write again.
func TestE2eUserBot10Calendar(t *testing.T) {
	const ask, title = "Add the orchard visit to my calendar.", "Orchard visit"
	qualification := readUserToolQualification(t, "BOT-10")
	settings := userTool3Settings("dana-visit")
	settings.Timeout, settings.Close = 5*time.Minute, "BOT-10"
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		dana := openUserTool3(ctx, t, world)
		desk, days := world.desk, dana.days
		dana.saveOnPhone(userTool3Label, userCalendarPassword, "Personal")
		dana.awaitLink(ctx, desk.core, userTool3Label)
		agent := desk.newAgent(ctx, "secretary", userTool3Writes...)
		desk.script(append(userToolPlanned(t,
			// the agent looks at the calendar first, so what it writes there waits for Dana
			userTool3Turn(&computetest.ScriptedMatch{UserText: ask}, dana.list("visits", userTool3Label)),
			userTool3Turn(&computetest.ScriptedMatch{ToolCallId: "visits", ToolResultText: `"kind":"calendar_list"`}, dana.add("visit", userTool3Label, 2, title)),
			userTool4Answered("visit", "This hasn't happened yet", "I asked.")),
			userTool3Told("visit", "The visit is on your calendar at ten."))...)
		parked := dana.parked(desk.prompt(ctx, agent, ask), "visit")

		// the provider holds its answer until the event moved to the afternoon
		stop := dana.services.calendar.StopAfterApplying(&computetest.FakeCalendarStopMatch{Method: http.MethodPut})
		moved := make(chan error, 1)
		go func() {
			defer stop.Release()
			select {
			case <-stop.Reached():
				moved <- dana.writeInApp(userTool3Label, "", &userTool3Event{Uid: stop.Write().Uid, Title: title, Start: days.at(2, 15, 0), End: days.at(2, 16, 0)})
			case <-ctx.Done():
				moved <- ctx.Err()
			}
		}()
		item, request := desk.openOnPhone(ctx, world.phone.app, world.phoneRecord, parked.ApprovalId, parked.RunId)
		from := desk.events.count()
		world.approveEvents(ctx, item, request, []int64{0})
		if err := <-moved; err != nil {
			t.Fatalf("move the visit in the calendar app: %v", err)
		}
		end := desk.events.await(ctx, t, "the end of the run that heard its write", &from, func(event *sidecar.HarnessEvent) bool {
			return event.Type == sidecar.HarnessEventAgentEnd
		})
		check, want := userBot10Check{}, userBot10Check{Result: "failed", Detail: "1 write differs on readback: the event's start and end. Do not repeat an outward action."}
		end.Decode("check", &check.Result)
		end.Decode("checkDetail", &check.Detail)
		if check != want {
			t.Fatalf("the run ended with %q, want %q", check.text(), want.text())
		}
		settled := desk.events.await(ctx, t, "the run to settle", &from, func(event *sidecar.HarnessEvent) bool {
			return event.Type == sidecar.HarnessEventAgentSettled
		})
		var reason string
		if !settled.Decode("stopReason", &reason) || reason != sidecar.HarnessStopCheckFailed {
			t.Fatalf("the run settled as %q", reason)
		}
		writes := dana.services.calendar.Writes()
		if held := dana.events(); len(writes) != 1 || !writes[0].Applied || len(held) != 1 || held[title] == nil || !held[title].Start.Equal(days.at(2, 15, 0)) {
			t.Fatalf("after the check the calendar took %s and holds %+v", userTool3WritesNamed(writes), held)
		}
		if remaining := desk.model.Remaining(); remaining != 0 {
			t.Fatalf("the model was not asked for %d of its turns", remaining)
		}
		if err := desk.record.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		reader := world.phoneRecord.SessionReader()
		qualification.interruptRead(ctx, t, world.World, reader, world.vaultId, agent.Run().Id())
		signed := dana.session(ctx, reader, agent.Run().Id(), "The visit is on your calendar at ten.")
		if !strings.Contains(signed, title) {
			t.Fatal("the signed run misses the event the agent wrote")
		}
		dana.requireNoCredential(desk.events.shown(), dana.logged())
		world.requirePrivate(t, map[string]string{"the app password": userCalendarPassword, "an event's title": title})
		closing := world.closing
		closing.plant(map[string]string{"what Dana asked": ask, "an event's title": title})
		closing.once("calendar event", dana.titles, title)
		closing.costsNothing(0, "the agent's own model")
		closing.sealed(userToolPhone)
		closing.registered(userToolLaptop)
		closing.Screens().Says(userToolLaptop, userToolAppShown, want.Detail)
		closing.shows(userToolPhone, "the run's session", signed, title)
		closing.asksThePerson(t)
		qualification.hold()
	})
}

// Also: on Dana's laptop, where no shell runs, a check reads files alone. An answer with nothing to check says so, a
// file the agent only says it wrote is listed, and a strong model's broken file stops at the write. No agent sets the
// model a run falls back on.
func TestE2eUserBot10Laptop(t *testing.T) {
	const strict = "strict"
	args := &userParDeskArgs{Who: "dana", Close: newUserBot10Close(t), Models: append(userBot10Models(), userParDeskModel(strict, sidecar.HarnessStrengthStrong))}
	withUserParDesk(t, "BOT-10", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		const name = "dana-notes"
		agent := desk.laptop.open(ctx, t, name, userParDeskModelName(userBot10Cheap))
		file := func(path, text string) {
			t.Helper()
			path = filepath.Join(agent.workspace, path)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// nothing to check
		const question, answer = "What does an orchard need in spring?", "Pruning before the buds open."
		desk.script(t, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: agent.model, UserText: question}, Text: []string{answer}})
		nothing := userBot10Check{Result: "none", Detail: "no independently checkable result"}
		if output := userBot10Terminal(ctx, t, desk.laptop.cli, name, question, nothing); !strings.Contains(output, answer) {
			t.Fatalf("ur harness prints %q without the answer: %.6000q", nothing.text(), output)
		}
		checkUserBot10End(t, agent.settled(t, 0), 0, nothing)

		// a Go file, and tests the laptop has no shell for: the check says it read the file, and no more
		const sumPrompt = "Fix Sum."
		file("go.mod", "module example.com/orchard\n\ngo 1.27\n")
		file("sum.go", "package orchard\n\n// "+desk.canary("Sum adds two crates")+"\nfunc Sum(a, b int) int {\n\treturn a - b\n}\n")
		desk.planned(t,
			agent.prompted(sumPrompt, userBot9Call(t, "sum", "edit", map[string]any{"path": "sum.go",
				"edits": []map[string]string{{"oldText": "return a - b", "newText": "return a + b"}}})),
			agent.after("sum", &computetest.ScriptedTurn{Text: []string{"Sum adds. All tests pass."}}))
		from := agent.prompt(t, sumPrompt)
		checkUserBot10End(t, agent.settled(t, from), from, userBot10Passed("files parse (sum.go)"))

		// a file only claimed
		const notePrompt, claim, notePath = "Note the visit.", "I wrote notes/visit.md.", "notes/visit.md"
		script := desk.planned(t,
			agent.prompted(notePrompt, userBot9Call(t, "look", "read", map[string]any{"path": "sum.go"})),
			agent.after("look", &computetest.ScriptedTurn{Text: []string{claim}}),
			agent.told("Check failed. Repair", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{
				userBot9Call(t, "note", "write", map[string]any{"path": notePath, "content": "# Visit\n\n" + desk.canary("Friday at ten") + "\n"})}}),
			agent.after("note", &computetest.ScriptedTurn{Text: []string{claim}}))
		from = agent.prompt(t, notePrompt)
		checkUserBot10End(t, agent.settled(t, from), from, userBot10Passed("confirmed "+notePath+", files parse ("+notePath+")"))
		if told := userBot10Told(t, script, 2); !strings.Contains(told, "no recorded write to "+notePath) {
			t.Fatalf("the model was told %q of a file it never wrote", told)
		}

		// a fallback is the person's to set
		const helperPrompt = "Have a helper read the notes."
		launched := desk.planned(t,
			agent.prompted(helperPrompt, userBot9Call(t, "launch", sidecar.HarnessToolAgentLaunch, map[string]any{"name": "helper", "model": agent.model,
				"instructions": "Read the notes.", "fallback": userParDeskModelName(userBot10Careful)})),
			agent.after("launch", &computetest.ScriptedTurn{Text: []string{"I can't name a fallback."}}))
		from = agent.prompt(t, helperPrompt)
		if call := userParCallOf(t, agent.settled(t, from), from, "launch"); !call.failed {
			t.Fatalf("an agent that named a fallback was answered %q", call.text)
		}
		for _, tool := range launched.request(t, 0).Request.Tools {
			if strings.Contains(string(tool.Schema), "fallback") {
				t.Fatalf("%s offers the model a fallback to set", tool.Name)
			}
		}
		if agents := desk.laptop.harness.Agents(); len(agents) != 1 {
			t.Fatalf("%d agents run after the refused launch", len(agents))
		}
		runId := agent.Run().Id()
		agent.finish(t)
		desk.laptop.record(ctx, t, runId, agent.model)

		// the strong default: a broken file is refused at the write, with the parser's error
		const jsonPrompt, path = "List both servers.", "servers.json"
		keeper := desk.laptop.open(ctx, t, "dana-servers", userParDeskModelName(strict))
		write := func(id, text string) *computetest.ScriptedToolCall {
			return userBot9Call(t, id, "write", map[string]any{"path": path, "content": text})
		}
		broken := `{"servers": ["east", "west"`
		desk.planned(t,
			keeper.prompted(jsonPrompt, write("broken", broken)),
			keeper.after("broken", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{write("whole", broken+"]}")}}),
			keeper.after("whole", &computetest.ScriptedTurn{Text: []string{"Both servers are listed."}}))
		from = keeper.prompt(t, jsonPrompt)
		events := keeper.settled(t, from)
		if call := userParCallOf(t, events, from, "broken"); !call.failed || !strings.Contains(call.text, json.Unmarshal([]byte(broken), new(any)).Error()) {
			t.Fatalf("the broken write was answered %q", call.text)
		}
		checkUserBot10End(t, events, from, userBot10Passed("files parse ("+path+")"))
		runId = keeper.Run().Id()
		keeper.finish(t)
		desk.laptop.record(ctx, t, runId, keeper.model)
		if desk.stock.chaos {
			desk.outage(ctx, t, desk.laptop.source(ctx, t, map[string]string{"notes.md": desk.canary("the day's notes") + "\n"}), "notes.md")
		}
	})
}
