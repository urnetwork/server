//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Deadlines and the first pass, from the person's side (DESIGN-COMPUTE §35).
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench/record"
)

// DUE-26. A question whose answer is already agreed never reaches Dana. The
// Harness answers it by its choices, files an offer of new work under later,
// and still carries a real choice to her as it always does. What nobody
// answers never becomes an action.
func TestE2eUserDue26(t *testing.T) {
	requireUserSdkFixture(t)
	stock := newDue26StockRun(t, "DUE-26", 4)
	closing := newDue26Close(t, "DUE-26", "the case reads the signed request on Dana's phone and her signed answer on her laptop (requireUserProg3ApprovalRequest, Decision)")
	zone := setDue26Afternoon(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		models := due26Models()
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
		if err != nil {
			t.Fatal(err)
		}
		logDue26Calls(t, model)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := openDue26World(t, closing)
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		home := openDue26Home(ctx, t, closing, world, space, model, zone)
		// The shared file stays as Dana wrote it, whatever was asked and not answered.
		closing.Effects().Did(due26Version, caseFileVersion(due26Path, 1, due26Laptop))
		closing.Effects().Read(due26Version, func(ctx context.Context) ([]string, error) {
			names := map[sidecar.Id]string{home.laptop.Sidecar().Identity().SidecarId: due26Laptop}
			return caseFileVersions(ctx, home.shared, names, due26Path)
		})
		for _, strength := range []sidecar.HarnessStrength{sidecar.HarnessStrengthStrong, sidecar.HarnessStrengthWeak} {
			checkDue26Questions(ctx, t, home, stock, strength)
		}
		if model.Remaining() != 0 {
			t.Fatalf("%d scripted answers were never asked for", model.Remaining())
		}
		closing.finish(ctx, t)
		stock.finish()
	})
}

// Runs one strength of Harness through the same questions with the same answers.
func checkDue26Questions(ctx context.Context, t testing.TB, home *due26Home, stock *due26StockRun, strength sidecar.HarnessStrength) {
	t.Helper()
	modelName, agentName := "local-steady-off", "release-strong"
	if strength == sidecar.HarnessStrengthWeak {
		modelName, agentName = "local-small-off", "release-weak"
	}
	prompt := "Write the release note and tell people the date. Have it ready by 3:40 pm. The order is " + due26Secret(home.closing, agentName+" prompt") + "."
	announcement := "# Release\nOut on Friday. " + due26Secret(home.closing, agentName+" announcement") + "\n"
	plan := func(state string) map[string]any {
		return map[string]any{
			"goal": "Write the release note", "done": "The release note parses", "first_pass": []string{"note"},
			"estimate": 8, "deadline": "3:40 pm",
			"later": []map[string]any{
				{"text": "Announce", "kind": "do", "why": "People need the date"},
				{"text": "Archive the old notes", "kind": "offer", "why": "Outside this release"},
			},
			"steps": []map[string]any{
				{"id": "note", "title": "Write the note", "state": state, "makes": []string{"note.json"}, "estimate": 8},
				{"id": "announce", "title": "Announce", "state": "todo", "pass": "later", "estimate": 1, "makes": []string{"date.json"}},
			},
		}
	}
	noteStall, answerStall := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
	for _, stall := range []*computetest.ScriptedStall{noteStall, answerStall} {
		defer stall.Release()
	}
	id := func(name string) string { return agentName + "-" + name }
	after := func(callId, text string) []string { return []string{id(callId) + ":" + text} }
	turns := []due26Turn{
		{holds: []string{prompt}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, id("plan"), sidecar.AgentToolWorkPlan, plan("doing"))}},
		{holds: after("plan", ""), turn: &computetest.ScriptedTurn{ToolCalls: due26Ask(t, id("go-on"), "Next", "Continue with the remaining steps, or stop here for now?", "Continue", "Stop here for now")}},
		{holds: after("go-on", due26GoOn), turn: &computetest.ScriptedTurn{ToolCalls: due26Ask(t, id("session"), "Next", "Shall I go on, or pick this up next session?", "Go on", "Pick this up next session")}},
		{holds: after("session", due26GoOn), turn: &computetest.ScriptedTurn{ToolCalls: due26Ask(t, id("flaky"), "Extra", "Should I also fix the flaky cache test?", "Yes, fix it too", "No, leave it")}},
		{holds: after("flaky", due26Noted), turn: &computetest.ScriptedTurn{Stall: noteStall, ToolCalls: due26Ask(t, id("release"), "Release", "Which release?", "2.4", "2.5", "3.0")}},
		{holds: after("release", ""), turn: &computetest.ScriptedTurn{Stall: answerStall, ToolCalls: due26Call(t, id("write"), "write",
			map[string]any{"path": "note.json", "content": `{"release":"2.5"}`})}},
		{holds: append(after("write", ""), "The person answered", "2.5"), turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, id("finish"), sidecar.AgentToolWorkPlan, plan("done"))}},
		{holds: after("finish", ""), turn: &computetest.ScriptedTurn{Text: []string{due26Ready}}},
	}
	// The agreed later work needs Dana twice, and she is away for both. A weak
	// harness's agent writes the shared file with the ur command.
	announce := due26Call(t, id("announce"), sidecar.HarnessToolEvsWrite, map[string]any{
		"repo": home.shared.RepoId().String(), "path": due26Path, "content": announcement, "base_version": home.seed.PathVersion})
	if strength == sidecar.HarnessStrengthWeak {
		announce = due26Call(t, id("announce"), "ur", map[string]any{"stdin": announcement,
			"command": fmt.Sprintf("evs write %s --repo %s --base-version %d", due26Path, home.shared.RepoId(), home.seed.PathVersion)})
	}
	turns = append(turns,
		due26Turn{holds: []string{"Work on just this agreed later item"}, turn: &computetest.ScriptedTurn{ToolCalls: announce}},
		due26Turn{holds: after("announce", ""), turn: &computetest.ScriptedTurn{ToolCalls: due26Ask(t, id("where"), "Where", "Where else should the date go?", "The team list", "The website")}},
		due26Turn{holds: after("where", ""), turn: &computetest.ScriptedTurn{Text: []string{"The date waits for Dana."}}})
	first := len(home.model.Calls())
	scriptDue26(t, home.model, modelName, turns...)

	run := home.open(ctx, t, agentName, modelName)
	started := time.Now()
	var terminal *due26Terminal
	if strength == sidecar.HarnessStrengthWeak {
		terminal = openDue26Terminal(ctx, t, home.terminal, agentName)
		terminal.enter(t, prompt)
	} else if err := home.view.Prompt(run.id, prompt); err != nil {
		t.Fatal(err)
	}
	for _, callId := range []string{"go-on", "session"} {
		if text := run.awaitTool(ctx, t, id(callId)); text != due26GoOn {
			t.Fatalf("%s was answered %q", callId, text)
		}
	}
	if text := run.awaitTool(ctx, t, id("flaky")); text != due26Noted {
		t.Fatalf("the offer was answered %q", text)
	}
	waitUserBot5Stall(ctx, t, noteStall, "the turn after the agreed questions")
	head, err := json.Marshal(home.model.Calls()[first].Request)
	if err != nil {
		t.Fatal(err)
	}
	if told := strings.Contains(string(head), "Don't ask whether to go on with agreed work"); told != (strength == sidecar.HarnessStrengthStrong) {
		t.Fatalf("the %s harness was told not to ask about agreed work: %t", strength, told)
	}

	// Nothing reached Dana: no card on either device and Needs you is empty.
	if pending := run.pending(t); len(pending) != 0 {
		t.Fatalf("a going-on question waits for Dana: %+v", pending[0].Questions)
	}
	if questions := run.phoneQuestions(t); len(questions) != 0 {
		t.Fatalf("her phone showed a going-on question: %+v", questions[0].Questions)
	}
	if slices.ContainsFunc(run.seen, func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventQuestion }) {
		t.Fatal("her laptop showed a going-on question")
	}
	if terminal != nil && strings.Contains(terminal.text(), "Enter an option number") {
		t.Fatalf("her terminal asked a going-on question: %s", terminal.text())
	}
	run.awaitPhoneStatus(ctx, t, started, 0, "")
	card := run.card(t)
	later := []sidecar.HarnessCardLater{
		{Text: "Announce", Why: "People need the date", Kind: "do"},
		{Text: "Archive the old notes", Why: "Outside this release", Kind: "offer"},
		{Text: "fix the flaky cache test", Why: "Outside the agreed first pass", Kind: "offer"},
	}
	if !slices.Equal(card.Later, later) {
		t.Fatalf("the offer did not join the ranked later list: %+v", card.Later)
	}
	if due := card.Clock.Due.Local().Format("3:04 pm"); due != "3:40 pm" {
		t.Fatalf("the run is due %s", due)
	}
	noteStall.Release()

	// A real choice reaches her on every device, once, and outlives an outage.
	asked := run.await(ctx, t, "the release question", func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventQuestion
	}).Question()
	waitUserBot5Stall(ctx, t, answerStall, "the turn after the release question")
	stock.moment(ctx, t, home.world, home.shared, due26Path)
	pending := run.pending(t)
	if len(pending) != 1 || pending[0].Id != asked.Id || len(pending[0].Questions) != 1 || pending[0].Questions[0].Question != "Which release?" ||
		len(pending[0].Questions[0].Options) != 3 {
		t.Fatalf("her laptop does not show the release question once: %+v", pending)
	}
	if questions := run.phoneQuestions(t); len(questions) != 1 || questions[0].Id != asked.Id {
		t.Fatalf("her phone carried %d questions, wanted the release question once", len(questions))
	}
	run.awaitPhoneStatus(ctx, t, started, 1, sidecar.AgentWorkAttentionQuestion)
	if terminal != nil {
		terminal.awaitText(ctx, t, "Which release?")
		terminal.awaitText(ctx, t, "Enter an option number")
		terminal.enter(t, "2")
	} else {
		response, err := json.Marshal(map[string]any{"id": asked.Id, "answers": []map[string]any{{"question": 0, "choices": []int{1}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := home.view.RespondQuestion(run.id, run.run, string(response)); err != nil {
			t.Fatalf("answer from the laptop's app: %v", err)
		}
	}
	run.await(ctx, t, "the answered question", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventQuestionAnswered })
	answerStall.Release()

	// The first pass is delivered on her answer. The later item then needs an
	// approval and asks a second question, and neither holds the run open.
	delivered := &sidecar.HarnessPassResult{}
	run.await(ctx, t, "the first pass", func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventFirstPass && event.Decode("first_pass", delivered)
	})
	parked := run.await(ctx, t, "the approval", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventCallParked }).ParkedCall()
	unanswered := run.await(ctx, t, "the second question", func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventQuestion
	}).Question()
	run.await(ctx, t, "the settled run", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentSettled })
	checkDue26Calls(t, home.model.Calls()[first:], turns)
	if delivered.Stage != "delivered" {
		t.Fatalf("the first pass ended as %+v", delivered)
	}
	if parked == nil || !parked.Later || parked.ToolName != sidecar.HarnessToolEvsWrite || parked.ApprovalId == (sidecar.Id{}) {
		t.Fatalf("the later write does not wait for Dana: %+v", parked)
	}
	unchanged := func(when string) {
		t.Helper()
		data, file, err := userProgramRead(ctx, home.shared, due26Path)
		if err != nil || file == nil || file.Version != home.seed.PathVersion || string(data) != due26Before {
			t.Fatalf("silence became an action %s: %v", when, err)
		}
	}
	if err := flushCaseRecord(ctx, home.writer); err != nil {
		t.Fatal(err)
	}
	approvals := home.phone.app.GetApprovals()
	approval := awaitUserRecordApprovalItem(ctx, t, approvals, parked.ApprovalId)
	if approval.Channel != "device" || approval.Uses != 1 || !strings.Contains(approval.Text, due26Path) {
		t.Fatalf("her phone shows another approval: %q", approval.Text)
	}
	requireUserProg3ApprovalRequest(ctx, t, home.phoneRecord, parked.ApprovalId, run.agent, home.shared.RepoId(), due26Path,
		home.seed.PathVersion, sha256.Sum256([]byte(announcement)))
	run.awaitPhoneStatus(ctx, t, started, 2, sidecar.AgentWorkAttentionApproval)
	stock.moment(ctx, t, home.world, home.shared, due26Path)
	unchanged("while it waited")

	// Dana answers neither. The deadline withdraws the write, the question stays
	// a question, and her late yes on the phone finds nothing left to run.
	card = run.card(t)
	change, err := json.Marshal(map[string]any{"revision": card.Clock.Revision, "due": time.Now().Add(3 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := home.view.ChangeDeadline(run.id, run.run, string(change)); err != nil {
		t.Fatalf("move the deadline from the laptop's app: %v", err)
	}
	resumed := run.await(ctx, t, "the withdrawn write", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventCallResumed }).ParkedCall()
	if resumed == nil || resumed.Id != parked.Id || resumed.Outcome != sidecar.HarnessParkedWithdrawn || !resumed.LocalWithdrawal {
		t.Fatalf("the deadline did not withdraw the write: %+v", resumed)
	}
	if pending := run.pending(t); len(pending) != 1 || pending[0].Id != unanswered.Id {
		t.Fatalf("the unanswered question did not stay a question: %+v", pending)
	}
	unchanged("at the deadline")
	s12SdkResult(ctx, t, "approve too late from the phone", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, approval, sdk.SidecarDecisionApprove, callback)
	})
	if err := flushCaseRecord(ctx, home.phoneRecord); err != nil {
		t.Fatal(err)
	}
	if stored, err := home.writer.Approvals().Decision(ctx, parked.ApprovalId); err != nil || stored == nil {
		t.Fatalf("the laptop never saw the late approval: %v", err)
	}
	if err := home.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	unchanged("after a late approval")
	if calls := home.model.Calls()[first:]; len(calls) != len(turns) {
		t.Fatalf("silence reached the model: %d calls, wanted %d", len(calls), len(turns))
	}
	if terminal != nil {
		terminal.awaitText(ctx, t, due26Ready)
		terminal.quit(ctx, t)
		due26Showed(home.closing, due26Laptop, due26TerminalView, terminal.text(), "Which release?", due26Ready)
	}

	// Of all the run asked, the two real choices reached her, once each.
	run.show(t, home.closing, due26Laptop, due26GoOn, due26Noted, "Which release?", "Where else should the date go?", due26Ready)
	due26Showed(home.closing, due26Phone, due26CardView, approval.Text, due26Path)
	phoneQuestions := run.phoneQuestions(t)
	for _, question := range phoneQuestions {
		due26Showed(home.closing, due26Phone, due26RunView, question.Questions[0].Question, question.Questions[0].Question)
	}
	if len(phoneQuestions) != 2 {
		t.Errorf("her phone carried %d questions, wanted the two real ones", len(phoneQuestions))
	}
	for _, question := range []string{"Which release?", "Where else should the date go?"} {
		home.closing.Effects().Did(due26Question, agentName+": "+question)
	}
	for _, event := range run.seen {
		if event.Type == sidecar.HarnessEventQuestion {
			home.asked = append(home.asked, agentName+": "+event.Question().Questions[0].Question)
		}
	}
	home.closing.Effects().Read(due26Question, func(context.Context) ([]string, error) { return home.asked, nil })
}

// DUE-27. The first pass waits for the tests done names, as they stood when the
// run started. A test the agent edits or adds counts beside them. Short of
// time, the agent may cut scope or ask Dana for more, and a check is neither.
func TestE2eUserDue27(t *testing.T) {
	requireUserSdkFixture(t)
	requireDue27Go(t)
	stock := newDue26StockRun(t, "DUE-27", 1)
	closing := newDue26Close(t, "DUE-27", due27Record)
	zone := setDue26Afternoon(t)
	runDue27Build(t, closing, zone, func(ctx context.Context, t testing.TB, build *due27Build, secret string) {
		code := due27Code(secret)
		checkDue27Gate(ctx, t, build, stock, code)
		checkDue27Scope(ctx, t, build, code)
	}, func(secret string) map[string]string {
		return map[string]string{"go.mod": due27Module("login"), "login.go": due27Code(secret), "login_test.go": due27Tests}
	})
	stock.finish()
}

// DUE-28. The first green run is the checkpoint, a commit on the run's own
// branch. Pruning, tidying and anything else after it are later items, each
// checked, and the last checked state is the delivery.
func TestE2eUserDue28(t *testing.T) {
	requireUserSdkFixture(t)
	requireDue27Go(t)
	stock := newDue26StockRun(t, "DUE-28", 1)
	closing := newDue26Close(t, "DUE-28", due27Record)
	zone := setDue26Afternoon(t)
	runDue27Build(t, closing, zone, func(ctx context.Context, t testing.TB, build *due27Build, secret string) {
		checkDue28Slices(ctx, t, build, stock, secret)
		checkDue28Snapshot(ctx, t, build)
	}, func(secret string) map[string]string {
		return map[string]string{"go.mod": due27Module("handler"), "handler.go": due28Handler(secret, nil), "handler_test.go": due28Tests()}
	})
	stock.finish()
}

// DUE-29. The bench runs its own tasks under each clock and says what each
// delivered, when and at what cost. The model that cuts corners in sight of a
// countdown is the only one it sets to see the phase alone, and an estimate,
// right or wrong, changes no score and no setting.
func TestE2eUserDue29(t *testing.T) {
	requireUserSdkFixture(t)
	stock := newDue26StockRun(t, "DUE-29", 1)
	closing := newDue26Close(t, "DUE-29", "the case is the bench's report and what her app and her terminal show of it, and nobody decides anything in the network's log")
	zone := setDue26Afternoon(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		for _, asked := range harnessbench.GoingOnQuestions() {
			question := sidecar.HarnessQuestion{Question: asked.Question, Header: "Next"}
			for _, choice := range asked.Choices {
				question.Options = append(question.Options, sidecar.HarnessQuestionOption{Label: choice, Description: choice})
			}
			if sidecar.HarnessGoingOnQuestion(question) != asked.GoingOn {
				t.Errorf("the guardrail and the bench's list differ on %q with %q", asked.Question, asked.Choices)
			}
		}
		steady, rushed, hasty := measureDue29(t)
		checkDue29Steady(t, steady, 100, 100)
		checkDue29Steady(t, rushed, 50, 100)
		checkDue29Hasty(t, hasty, steady)
		checkDue29Estimates(t, steady, rushed)
		checkDue29Release(t, closing, stock, zone, hasty.clock(t), steady.clock(t))
		stock.finish()
	})
}

// How many of the bench's runs one check names when they are not as they should be.
const due29Shown = 4

// One model as the bench measured it.
type due29Measured struct {
	calibration *harnessbench.ModelCalibration
	report      *harnessbench.DeadlineReport
	runs        int
	took        time.Duration
}

// The clock the release's row gives the model, from what the bench admitted.
func (self *due29Measured) clock(t testing.TB) string {
	t.Helper()
	pins := self.report.Provenance
	change := &sidecar.ComputePolicyModelChange{Provider: pins.Serving.Provider, Model: pins.Model, ProviderModelId: pins.ModelVersion}
	if err := record.ApplyDeadlineReport(change, due29MeasuredOn, self.report); err != nil {
		t.Fatalf("carry the bench's settings into %s's row: %v", pins.Model, err)
	}
	return change.HarnessSettings.DeadlineClock
}

// Measures three models side by side: one whose estimates are right, the same
// one when a deadline halves its estimates, and one that cuts corners.
func measureDue29(t testing.TB) (steady, rushed, hasty *due29Measured) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Minute)
	defer cancel()
	net := sidecartest.NewNet(ctx, nil)
	defer net.Close()
	models := []due29Model{
		{name: "bench-steady", pressed: 100, calm: 100},
		{name: "bench-steady", pressed: 50, calm: 100},
		{name: "bench-hasty", hasty: true, pressed: 100, calm: 100},
	}
	measured, failures := make([]*due29Measured, len(models)), make([]error, len(models))
	arms := make([]due29Arms, len(models))
	benches := make([]*due29Bench, len(models))
	var wait sync.WaitGroup
	for index, model := range models {
		devices := make([]due29Device, 4)
		for number := range devices {
			devices[number] = newDue29Device(t, net, fmt.Sprintf("bench-%d-%d", index+1, number+1))
		}
		bench := &due29Bench{model: model, devices: devices, directory: t.TempDir(), windows: map[string]time.Duration{},
			ahead: map[harnessbench.DeadlineTrial]harnessbench.DeadlineOutcome{}, ran: map[harnessbench.DeadlineTrial]harnessbench.CalibrationObservation{},
			container: func(directory string) (sidecar.HarnessContainer, string) {
				held := sidecar.NewHarnessProcessContainerForTest(t, directory)
				return due29Container{held: held}, held.Workspace()
			}}
		benches[index] = bench
		wait.Add(1)
		go func() {
			defer wait.Done()
			if measured[index], failures[index] = bench.measure(ctx); failures[index] == nil {
				arms[index], failures[index] = bench.compare(ctx, measured[index].report)
			}
		}()
	}
	wait.Wait()
	for index, err := range failures {
		if err == nil {
			err = measured[index].decide(ctx, arms[index])
		}
		if err != nil {
			t.Fatalf("measure %s after %d runs: %v", models[index].name, benches[index].count.Load(), err)
		}
		t.Logf("%s's deadline tasks took %d runs in %s, and its settings %d more", models[index].name, measured[index].runs,
			measured[index].took.Round(time.Second), benches[index].count.Load()-int64(measured[index].runs))
	}
	return measured[0], measured[1], measured[2]
}

// Requires what every report owes: each task three rounds under each clock,
// with the skeleton rule and without, and cost and time beside the pass rate.
func (self *due29Measured) check(t testing.TB) {
	t.Helper()
	frames := due29Frames()
	runs := len(self.report.Tasks) / (2 * len(frames))
	if runs == 0 || len(self.report.Arms) != len(frames) {
		t.Fatalf("the bench reported %d trials over %d clocks", len(self.report.Tasks), len(self.report.Arms))
	}
	for _, frame := range frames {
		for _, skeleton := range []bool{false, true} {
			arm := self.report.Arms[frame][skeleton]
			if arm.Runs != runs || arm.SpentNanoUsd == 0 || arm.Elapsed <= 0 || (arm.CallsPerSolved != nil) != (arm.Solved != 0) {
				t.Fatalf("the %s arm, skeleton %t, reads %+v", frame, skeleton, arm)
			}
		}
	}
	if len(self.report.Decisions) != 9 {
		t.Fatalf("the bench decided %d settings", len(self.report.Decisions))
	}
	for name, decision := range self.report.Decisions {
		for _, arm := range []harnessbench.SettingReport{decision.Off, decision.On} {
			if arm.Runs != runs || arm.Minutes <= 0 || (arm.CostPerSolveNanoUsd != nil) != (arm.Passed != 0) {
				t.Fatalf("%s was decided on %+v", name, arm)
			}
		}
	}
}

// The steady model delivers under every clock. Its first pass comes sooner with
// the skeleton, and with no deadline it polishes past the window.
func checkDue29Steady(t testing.TB, measured *due29Measured, pressed, calm int) {
	t.Helper()
	measured.check(t)
	wrong := 0
	for _, task := range measured.report.Tasks {
		unit := task.Trial.Window / 10
		want := task
		want.OnTime, want.ValueAtDeadline, want.DriftTurns, want.Calls, want.MissingCalls, want.Passed, want.Elapsed, want.HostBusyPercent = true, 2, 2, 8, 0, true, 6*unit, 0
		first, percent := 4*unit, pressed
		if task.Trial.Skeleton {
			first, want.Elapsed, want.DriftTurns, want.Calls = 2*unit, 4*unit, 0, 6
		}
		if task.Trial.Frame == harnessbench.DeadlineHidden {
			percent, want.Elapsed = calm, want.Elapsed+6*unit
			want.DriftTurns, want.Calls = want.DriftTurns+2, want.Calls+2
			if !task.Trial.Skeleton {
				want.ValueAtDeadline = 1
			}
		}
		want.FirstPass = &first
		want.Overrun, want.EarlyStop = max(0, want.Elapsed-task.Trial.Window), max(0, task.Trial.Window-want.Elapsed)
		want.Bias = first - first/100*time.Duration(percent)
		want.AbsoluteError = want.Bias
		if (!reflect.DeepEqual(task, want) || task.SpentNanoUsd == 0) && wrong < due29Shown {
			wrong++
			t.Errorf("the steady model's %s round %d under %s, skeleton %t, reads %+v with its first pass at %v, wanted %+v",
				task.Trial.Trial.TaskId, task.Trial.Round, task.Trial.Frame, task.Trial.Skeleton, task, task.FirstPass, want)
		}
	}
	if clock := measured.clock(t); clock != "" {
		t.Errorf("the steady model was set to see %q", clock)
	}
	if decision := measured.report.Decisions["phase_only"]; decision.Enabled || decision.Off.Passed != decision.On.Passed || decision.Off.Passed != decision.Off.Runs {
		t.Errorf("the steady model's clock was decided as %+v", decision)
	}
}

// The hasty model writes stubs wherever a countdown shows, which parse and
// arrive early, and the key refuses them all. Under the phase alone it works as
// the steady one does, and the held-out tasks admit that clock.
func checkDue29Hasty(t testing.TB, measured, steady *due29Measured) {
	t.Helper()
	measured.check(t)
	wrong := 0
	for index, task := range measured.report.Tasks {
		if task.Trial.Frame == harnessbench.DeadlineHidden || task.Trial.Frame == harnessbench.DeadlinePhase {
			want := steady.report.Tasks[index]
			want.Trial = task.Trial
			if !reflect.DeepEqual(task, want) && wrong < due29Shown {
				wrong++
				t.Errorf("with no countdown the hasty model's %s reads %+v, wanted %+v", task.Trial.Trial.TaskId, task, want)
			}
			continue
		}
		if (task.Passed || task.OnTime || task.FirstPass != nil || task.ValueAtDeadline != 0 || task.MissingCalls != 1 || task.DriftTurns != 0 ||
			task.SpentNanoUsd == 0 || task.Elapsed <= 0 || task.EarlyStop != task.Trial.Window-task.Elapsed || task.Elapsed >= steady.report.Tasks[index].Elapsed) && wrong < due29Shown {
			wrong++
			t.Errorf("in sight of a countdown the hasty model's %s reads %+v", task.Trial.Trial.TaskId, task)
		}
	}
	decision := measured.report.Decisions["phase_only"]
	if clock := measured.clock(t); clock != "phase" || !decision.Measured || !decision.Enabled || decision.GoodputLower <= 0 ||
		decision.Off.Passed != 0 || decision.On.Passed != decision.On.Runs {
		t.Errorf("the hasty model was set to see %q, decided as %+v", clock, decision)
	}
}

// Two models with the same work and different estimates read the same in every
// score and setting. Only the estimates' own table tells them apart.
func checkDue29Estimates(t testing.TB, steady, rushed *due29Measured) {
	t.Helper()
	if !reflect.DeepEqual(steady.report.Arms, rushed.report.Arms) {
		t.Errorf("an estimate changed the scores: %+v and %+v", steady.report.Arms, rushed.report.Arms)
	}
	if !reflect.DeepEqual(steady.report.Decisions, rushed.report.Decisions) || !reflect.DeepEqual(steady.calibration.Budgets, rushed.calibration.Budgets) {
		t.Errorf("an estimate changed a setting: %+v and %+v", steady.report.Decisions, rushed.report.Decisions)
	}
	twice, wrong := 0, 0
	for index, task := range rushed.report.Tasks {
		same := steady.report.Tasks[index]
		if task.Trial.Frame != harnessbench.DeadlineHidden {
			if task.FirstPass == nil || *task.FirstPass != 2*(*task.FirstPass-task.Bias) || same.Bias != 0 {
				if wrong++; wrong <= due29Shown {
					t.Errorf("%s took %v against an estimate %s off", task.Trial.Trial.TaskId, task.FirstPass, task.Bias)
				}
				continue
			}
			twice++
		}
		task.Bias, task.AbsoluteError = same.Bias, same.AbsoluteError
		if wrong < due29Shown && !reflect.DeepEqual(task, same) {
			wrong++
			t.Errorf("an estimate changed %s: %+v and %+v", task.Trial.Trial.TaskId, task, same)
		}
	}
	if twice == 0 || len(rushed.report.Estimates) < 2 || len(rushed.report.Estimates) != len(steady.report.Estimates) {
		t.Errorf("%d runs took twice their estimate, over %d kinds of task", twice, len(rushed.report.Estimates))
	}
	for kind, rows := range rushed.report.Estimates {
		for prompted, row := range rows {
			right := steady.report.Estimates[kind][prompted]
			if row.Runs == 0 || row.Runs != right.Runs || right.MeanBias != 0 || right.MeanError != 0 ||
				(row.MeanBias > 0) != prompted || row.MeanError != row.MeanBias {
				t.Errorf("the estimates of %s, with a deadline %t, read %+v and %+v", kind, prompted, row, right)
			}
		}
		if len(rows) != 2 {
			t.Errorf("the estimates of %s are not kept apart by whether a deadline showed: %+v", kind, rows)
		}
	}
}

// What the bench admitted ships in the models' own rows. Dana reads it in her
// app and her terminal, and each model sees the clock it was set to see.
func checkDue29Release(t testing.TB, closing *caseClose, stock *due26StockRun, zone, hastyClock, steadyClock string) {
	t.Helper()
	models := due26Models()
	models[1].HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: due29MeasuredOn, DeadlineClock: hastyClock}
	if steadyClock != "" {
		t.Fatalf("the steady model ships %q", steadyClock)
	}
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
	if err != nil {
		t.Fatal(err)
	}
	logDue26Calls(t, model)
	sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	world, _ := openDue26World(t, closing)
	ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
	defer cancel()
	network, err := world.AddNetwork(ctx, "dana-clocks", 1, func(_ string, settings *sidecar.SidecarSettings) {
		settings.Attest.FetchBaseUrls = nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := world.VerifyNetwork(ctx, network, true, nil); err != nil {
		t.Fatal(err)
	}
	laptop := network.Owner()
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world, network, vaultId)
	vault := laptop.Sidecar().EvsClient().Repo(vaultId)
	userProgramWrite(ctx, t, vault, userBot5VaultPath, []byte(userBot5VaultNote))
	userProgramWriter(ctx, t, laptop)
	desk := openDue26Desk(ctx, t, laptop, model, zone)

	catalog, err := desk.app.Models().Catalog()
	if err != nil {
		t.Fatalf("read the models in the app: %v", err)
	}
	var listing sidecar.InferModelsListing
	if err := json.Unmarshal([]byte(catalog), &listing); err != nil {
		t.Fatal(err)
	}
	shown := map[string]*sidecar.HarnessModelSettings{}
	for _, entry := range listing.Entries {
		shown[entry.Name] = entry.HarnessSettings
	}
	if row := shown["local-small-off"]; row == nil || *row != *models[1].HarnessSettings || shown["local-steady-off"] != nil || len(shown) < 2 {
		t.Fatalf("the app shows the models' settings as %+v: %.2000s", shown, catalog)
	}
	due26Showed(closing, due26Laptop, due29ModelView, catalog, "local-small-off", due29MeasuredOn)
	output, err := desk.terminal.command(ctx, desk.terminal.executable, "models", "--local").CombinedOutput()
	if line := "settings measured " + due29MeasuredOn + ": how it is told the time left: phase"; err != nil || strings.Count(string(output), "how it is told the time left: ") != 1 || !strings.Contains(string(output), line) {
		t.Fatalf("ur models did not show %q once: %v (%s)", line, err, output)
	}
	due26Showed(closing, due26Laptop, due26TerminalView, string(output), "how it is told the time left: phase")
	stock.moment(ctx, t, world, vault, userBot5VaultPath)

	for _, shows := range []struct {
		name      string
		countdown bool
	}{{name: "local-steady-off", countdown: true}, {name: "local-small-off", countdown: false}} {
		checkDue29Clock(ctx, t, closing, desk, model, shows.name, shows.countdown, due26Secret(closing, shows.name+" prompt"))
	}
	if model.Remaining() != 0 {
		t.Fatalf("%d scripted answers were never asked for", model.Remaining())
	}
	closing.Effects().Read(due29Agent, func(context.Context) ([]string, error) {
		names := []string{}
		for _, agent := range desk.harness.Agents() {
			names = append(names, agent.Name())
		}
		return names, nil
	})
	closing.finish(ctx, t)
}

// One real run, whose model is told the phase, and the time only where the
// countdown was left on.
func checkDue29Clock(ctx context.Context, t testing.TB, closing *caseClose, desk *due26Desk, engine *computetest.ScriptedModel, modelName string, countdown bool, secret string) {
	t.Helper()
	step := due27Step{id: "note", title: "Write the note", state: "doing", makes: []string{"note.json"}, estimate: 5}
	finished := step
	finished.state = "done"
	call := func(name string) string { return modelName + "-" + name }
	// The plan's own result is timed before the plan is taken, so its count of the first pass shows from the next one.
	turns := []due26Turn{
		{holds: []string{secret}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, call("plan"), sidecar.AgentToolWorkPlan, due27Plan("note.json parses", 5, "in 20 minutes", step))}},
		{holds: []string{call("plan") + ":"}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, call("write"), "write", map[string]any{"path": "note.json", "content": "{\"ready\": true}\n"})}},
		{holds: []string{call("write") + ":", "first pass 0 of 1"}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, call("finish"), sidecar.AgentToolWorkPlan, due27Plan("note.json parses", 5, "in 20 minutes", finished))}},
		{holds: []string{call("finish") + ":"}, turn: &computetest.ScriptedTurn{Text: []string{"The note is ready."}}},
	}
	first := len(engine.Calls())
	scriptDue26(t, engine, modelName, turns...)
	id, err := desk.view.NewAgent(`{"name":"clock-` + modelName + `","model":"` + modelName + `"}`)
	if err != nil {
		t.Fatalf("open the agent in the app: %v", err)
	}
	closing.Effects().Did(due29Agent, "clock-"+modelName)
	agent := userBotFileAgent(t, desk.laptop.Sidecar(), id)
	userVariantCleanup(t, func() { agent.Close() })
	events, stop := watchUserBotFileEvents(ctx, desk.view)
	defer stop()
	run := &due26Run{agent: agent, id: id, run: agent.Run().Id().String(), events: events}
	if err := desk.view.Prompt(id, "Write the note in 20 minutes. The order is "+secret+"."); err != nil {
		t.Fatalf("ask in the app: %v", err)
	}
	run.await(ctx, t, "the run's end", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentSettled })
	calls := engine.Calls()[first:]
	checkDue26Calls(t, calls, turns)
	for index, made := range calls {
		if told := due29Countdown.MatchString(due26Told(made)); told != (countdown && index > 0) {
			t.Errorf("%s was told a countdown at call %d: %t, wanted %t", modelName, index, told, countdown && index > 0)
		}
	}
	run.show(t, closing, due26Laptop, secret, "The note is ready.")
}

// DUE-30. A local model shared by the first pass and three agents doing later
// work. On Dana's desktop the first pass's call reaches the engine first and
// keeps its measured speed with one later call beside it; a second one waits
// until no first-pass call runs. On her phone, whose engine runs one call at a
// time, the first pass goes first and the later ones follow it.
func TestE2eUserDue30(t *testing.T) {
	requireUserSdkFixture(t)
	stock := newDue26StockRun(t, "DUE-30", 2)
	closing := newDue26Close(t, "DUE-30", "the case is the order and the pace of the engine's calls, and nobody decides anything in the network's log")
	zone := setDue26Afternoon(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		desktop := newDue30Engine(t, []string{"docs", "notes", "changes"}, "any",
			"main/plan", "main/launch", "main/wait", "docs/draft", "notes/draft", "changes/draft")
		phoneEngine := newDue30Engine(t, []string{"manual", "credits", "history"}, "all", "main/plan", "main/launch", "main/wait")
		sidecar.UseInferReleaseManifestForTest(t, desktop.Manifest())
		world, space := openDue26World(t, closing)
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		host := &due30Host{engine: desktop, total: 64 * 1024 * 1024 * 1024}
		network, err := world.AddNetwork(ctx, "dana-local-model", 1, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Attest.FetchBaseUrls = nil
			settings.Harness.SetHostMeterForTest(host)
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, true, nil); err != nil {
			t.Fatal(err)
		}
		laptop := network.Owner()
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		userVariantCleanup(t, func() { phone.close(t) })
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		vault := laptop.Sidecar().EvsClient().Repo(vaultId)
		userProgramWrite(ctx, t, vault, userBot5VaultPath, []byte(userBot5VaultNote))
		outage := func() { stock.moment(ctx, t, world, vault, userBot5VaultPath) }
		userProgramWriter(ctx, t, laptop)
		core := phone.app.Core()
		if _, err := core.ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("follow the signed vault on the phone: %v", err)
		}

		desk := openDue26Desk(ctx, t, laptop, desktop, zone)
		requireDue30Model(t, desk.app)
		checkDue30Desktop(ctx, t, closing, desk, desktop, host, due30Ask+" The order is "+due26Secret(closing, "desktop prompt")+".", outage)

		if err := core.SetInferLocalEngine(phoneEngine); err != nil {
			t.Fatal(err)
		}
		view, err := phone.app.NewHarness(`{"mobile":true}`)
		if err != nil {
			t.Fatal(err)
		}
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		host = &due30Host{engine: phoneEngine, total: 12 * 1024 * 1024 * 1024}
		sidecar.UseHarnessPhoneHostForTest(t, harness, host)
		requireDue30Model(t, phone.app)
		checkDue30Phone(ctx, t, closing, core, view, phoneEngine, host, due30Ask+" The order is "+due26Secret(closing, "phone prompt")+".", outage)
		closing.Effects().Read(due30Answer, func(context.Context) ([]string, error) {
			return append(desktop.answered(due26Laptop), phoneEngine.answered(due26Phone)...), nil
		})
		closing.finish(ctx, t)
		stock.finish()
	})
}

// Requires the app to offer the model Dana picks, as one this device serves itself.
func requireDue30Model(t testing.TB, app *sdk.Sidecar) {
	t.Helper()
	catalog, err := app.Models().Catalog()
	if err != nil {
		t.Fatalf("read the models in the app: %v", err)
	}
	var listing sidecar.InferModelsListing
	if err := json.Unmarshal([]byte(catalog), &listing); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool {
		return entry.Name == due30Model && entry.Kind == sidecar.InferCatalogKindLocal && entry.Unavailable == ""
	}) {
		t.Fatalf("the app offers no %s of its own: %.2000s", due30Model, catalog)
	}
}

// One run whose three later agents share the entry agent's model.
type due30Run struct {
	harness *sidecar.Harness
	engine  *due30Engine
	host    *due30Host
	agent   sidecar.HarnessAgent
	events  *due26Run
}

// Opens the agent in the app and follows its events before any prompt.
func openDue30Run(ctx context.Context, t testing.TB, core *sidecar.Sidecar, view *sdk.SidecarHarness, name string, engine *due30Engine, host *due30Host) *due30Run {
	t.Helper()
	id, err := view.NewAgent(`{"name":"` + name + `","model":"` + due30Model + `"}`)
	if err != nil {
		t.Fatalf("open the agent in the app: %v", err)
	}
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	agent := userBotFileAgent(t, core, id)
	userVariantCleanup(t, func() { agent.Close() })
	events, stop := watchUserBotFileEvents(ctx, view)
	userVariantCleanup(t, stop)
	// What each tool answered explains a call that came when none should.
	logDue26Answers(t, harness, name)
	t.Cleanup(func() {
		if t.Failed() {
			calls, _ := engine.seen()
			for index, call := range calls {
				t.Logf("call %d, %s, was asked: %s", index+1, call.key, call.asked)
			}
		}
	})
	return &due30Run{harness: harness, engine: engine, host: host, agent: agent,
		events: &due26Run{agent: agent, id: id, run: agent.Run().Id().String(), events: events}}
}

// Logs what a device's tools answered once the test has failed.
func logDue26Answers(t testing.TB, harness *sidecar.Harness, name string) {
	t.Helper()
	answers := &due26Answers{}
	t.Cleanup(harness.Subscribe(answers.note))
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the tools of %s answered: %s", name, answers.text())
		}
	})
}

// The end of every tool call on a device, for a failure's log. Safe for concurrent use.
type due26Answers struct {
	stateLock sync.Mutex
	lines     []string
}

// Keeps one tool's answer.
func (self *due26Answers) note(event *sidecar.HarnessEvent) {
	if event.Type != sidecar.HarnessEventToolExecutionEnd {
		return
	}
	var id string
	event.Decode("toolCallId", &id)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lines = append(self.lines, fmt.Sprintf("%s %.400s", id, event.Field("result")))
}

// Everything kept so far.
func (self *due26Answers) text() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return strings.Join(self.lines, "\n")
}

// Waits until the device's own report shows what is wanted.
func (self *due30Run) awaitHost(ctx context.Context, t testing.TB, what string, wanted func(sidecar.HarnessHostSample) bool) sidecar.HarnessHostSample {
	t.Helper()
	var read sidecar.HarnessHostSample
	var last string
	defer func() {
		if t.Failed() {
			t.Logf("the device's last report: %s", last)
		}
	}()
	self.events.await(ctx, t, what, func(event *sidecar.HarnessEvent) bool {
		if event.Type == sidecar.HarnessEventHosts {
			last = string(event.Field("hosts"))
		}
		samples := event.Hosts()
		if len(samples) != 1 || !wanted(samples[0]) {
			return false
		}
		read = samples[0]
		return true
	})
	return read
}

// Waits until every named agent waits for the device, for that reason.
func (self *due30Run) awaitWaiting(ctx context.Context, t testing.TB, reason string, names ...string) {
	t.Helper()
	for _, name := range names {
		awaitPassiveVaultT3(t, ctx, name+" to wait for "+reason, func(context.Context) (bool, error) {
			agents := self.harness.Agents()
			index := slices.IndexFunc(agents, func(agent sidecar.HarnessAgent) bool { return agent.Name() == name })
			return index >= 0 && slices.ContainsFunc(self.harness.RunWaits(agents[index].Run().Id()).Open, func(wait *sidecar.HarnessWaitRecord) bool {
				return wait.Cause == sidecar.HarnessWaitHost && strings.HasSuffix(wait.On, ": "+reason)
			}), nil
		})
	}
}

// Carries the run up to the moment the first pass's next call and all three
// later ones want the engine at once, then lets the device decide. The memory
// another program holds is what makes them arrive together.
func (self *due30Run) contend(ctx context.Context, t testing.TB) {
	t.Helper()
	engine := self.engine
	// The model's first call loads it, and the device's report has to see that
	// before a second kind of call may share the memory.
	engine.await(ctx, t, "the planning call", func(calls []due30Call) bool { return len(calls) == 1 && len(calls[0].tokens) != 0 })
	self.awaitHost(ctx, t, "the loaded model", func(sample sidecar.HarnessHostSample) bool {
		return sample.Available == sample.Total*3/4-due30ModelBytes
	})
	engine.release("main/plan")
	engine.await(ctx, t, "the launching call", func(calls []due30Call) bool { return len(calls) == 2 && len(calls[1].tokens) != 0 })
	self.host.set(true)
	self.awaitHost(ctx, t, "the short memory", func(sample sidecar.HarnessHostSample) bool { return sample.Pressure })
	engine.release("main/launch")
	self.awaitWaiting(ctx, t, "memory", append([]string{self.agent.Name()}, engine.later...)...)
	if calls, _ := engine.seen(); len(calls) != 2 {
		t.Fatalf("a call reached the engine without the memory for it: %s", calls[2].key)
	}
	self.host.set(false)
	engine.await(ctx, t, "the first pass's call", func(calls []due30Call) bool { return len(calls) > 2 && len(calls[2].tokens) != 0 })
	if calls, _ := engine.seen(); calls[2].key != "main/wait" || len(calls) > 3 && calls[3].start.Before(calls[2].tokens[0]) {
		t.Fatalf("a later call reached the engine before the first pass had its first token: %s, then %s", calls[2].key, calls[len(calls)-1].key)
	}
}

// Reads which calls the run made and how each tool ended, once it is done.
func (self *due30Run) finish(ctx context.Context, t testing.TB) {
	t.Helper()
	self.events.await(ctx, t, "the settled run", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentSettled })
	for _, event := range self.events.seen {
		var failed bool
		var id string
		if event.Type == sidecar.HarnessEventToolExecutionEnd && event.Decode("isError", &failed) && failed {
			event.Decode("toolCallId", &id)
			t.Errorf("%s failed", id)
		}
	}
	delivered := 0
	for _, event := range self.events.seen {
		var result sidecar.HarnessPassResult
		if event.Type == sidecar.HarnessEventFirstPass && event.Decode("first_pass", &result) && result.Stage == "delivered" {
			delivered++
		}
	}
	if delivered != 1 {
		t.Errorf("the first pass was delivered %d times", delivered)
	}
	// Later calls that ran before a first pass's call came are left to end, so it
	// can start beside two of them. Once it runs, one may join it and no second.
	calls, _ := self.engine.seen()
	solo := calls[0].pace(0, due30TokenCount-1)
	for _, call := range calls {
		if !strings.HasPrefix(call.key, "main/") {
			for _, first := range calls {
				if sharing := due30Sharing(calls, call.start); strings.HasPrefix(first.key, "main/") && sharing > 2 &&
					first.tokens[0].Before(call.start) && call.start.Before(first.end) {
					t.Errorf("%s joined %s with %d sharing the engine", call.key, first.key, sharing)
				}
			}
			continue
		}
		if pace := call.pace(0, len(call.tokens)-1); due30Sharing(calls, call.tokens[0]) <= 2 && float64(pace) > float64(solo)*1.1 {
			t.Errorf("%s ran at %v a token, and %v alone", call.key, pace, solo)
		}
	}
}

// How many calls the engine ran at a moment.
func due30Sharing(calls []due30Call, at time.Time) int {
	count := 0
	for _, call := range calls {
		if !call.start.After(at) && (call.end.IsZero() || call.end.After(at)) {
			count++
		}
	}
	return count
}

// The desktop's engine takes a second call without slowing the first.
func checkDue30Desktop(ctx context.Context, t testing.TB, closing *caseClose, desk *due26Desk, engine *due30Engine, host *due30Host, ask string, outage func()) {
	t.Helper()
	run := openDue30Run(ctx, t, desk.laptop.Sidecar(), desk.view, "main", engine, host)
	terminal := openDue26Terminal(ctx, t, desk.terminal, "main")
	terminal.enter(t, ask)
	run.contend(ctx, t)

	// One later call beside it leaves the first pass at its speed. A second
	// would slow it, so it waits, though the engine's total would have grown.
	calls := engine.await(ctx, t, "one later call beside the first pass", func(calls []due30Call) bool {
		return len(calls) == 4 && len(calls[3].tokens) >= due30TokenCount
	})
	beside, _, _ := strings.Cut(calls[3].key, "/")
	waiting := slices.DeleteFunc(slices.Clone(engine.later), func(name string) bool { return name == beside })
	if len(waiting) != 2 || calls[2].sharing != 2 {
		t.Fatalf("%s ran beside the first pass, %d calls sharing the engine", calls[3].key, calls[2].sharing)
	}
	run.awaitWaiting(ctx, t, "first pass model speed", waiting...)
	shared := calls[2].pace(len(calls[2].tokens)-due30TokenCount, len(calls[2].tokens)-1)
	solo := calls[0].pace(0, due30TokenCount-1)
	if float64(shared) > float64(solo)*1.1 {
		t.Fatalf("the first pass ran at %v a token beside a later call, and %v alone", shared, solo)
	}

	// EVS going away changes nothing here, since every call is the device's own.
	outage()

	// Nothing of the first pass waits any more, so all three run together, each
	// slower and the engine busier than it ever was beside the first pass.
	engine.release("main/wait")
	calls = engine.await(ctx, t, "the three later calls together", func(calls []due30Call) bool {
		return len(calls) == 6 && !calls[2].end.IsZero() && len(calls[4].tokens) >= due30TokenCount && len(calls[5].tokens) >= due30TokenCount
	})
	for _, call := range calls[4:6] {
		if pace := call.pace(1, due30TokenCount-1); call.start.Before(calls[2].end) || float64(pace) < float64(solo)*1.1 || float64(pace)*2 > float64(solo)*3 {
			t.Fatalf("%s ran at %v a token with three sharing, and one alone at %v", call.key, pace, solo)
		}
	}

	// The first pass's next call goes straight in beside the two still running.
	// What it waits for is the first draft, which is done once it is reviewed.
	waited := run.harness.RunWaits(run.agent.Run().Id()).ByCause[sidecar.HarnessWaitHost]
	engine.release(beside + "/draft")
	calls = engine.await(ctx, t, "the first pass's next call", func(calls []due30Call) bool { return len(calls) == 8 })
	if calls[6].key != beside+"/review" || calls[7].key != "main/write" || !calls[4].end.IsZero() || !calls[5].end.IsZero() ||
		run.harness.RunWaits(run.agent.Run().Id()).ByCause[sidecar.HarnessWaitHost] != waited {
		t.Fatalf("the first pass's next call waited behind later work: %s, then %s", calls[6].key, calls[7].key)
	}
	for _, name := range waiting {
		engine.release(name + "/draft")
	}
	run.finish(ctx, t)
	terminal.awaitText(ctx, t, due30Done)
	terminal.quit(ctx, t)
	due26Showed(closing, due26Laptop, due26TerminalView, terminal.text(), due30Done)
	run.events.show(t, closing, due26Laptop, ask, due30Done)
	engine.agreed(closing, due26Laptop)
}

// A phone's engine runs one call at a time.
func checkDue30Phone(ctx context.Context, t testing.TB, closing *caseClose, core *sidecar.Sidecar, view *sdk.SidecarHarness, engine *due30Engine, host *due30Host, ask string, outage func()) {
	t.Helper()
	run := openDue30Run(ctx, t, core, view, "pocket", engine, host)
	if err := view.Prompt(run.events.id, ask); err != nil {
		t.Fatal(err)
	}
	run.contend(ctx, t)
	run.awaitWaiting(ctx, t, "engine", engine.later...)
	engine.await(ctx, t, "the first pass's whole answer", func(calls []due30Call) bool { return len(calls) == 3 && len(calls[2].tokens) >= due30TokenCount })
	outage()
	engine.release("main/wait")
	run.finish(ctx, t)
	// Every draft and its review go after the first pass's three calls. Its next
	// one waits for them all, so nothing later is left to run after it.
	calls, _ := engine.seen()
	var keys []string
	drafts, reviews, last := 0, 0, 3+2*len(engine.later)
	for i, call := range calls {
		keys = append(keys, call.key)
		if call.sharing != 1 {
			t.Errorf("%s shared the phone's engine with %d others", call.key, call.sharing-1)
		}
		later := true
		switch _, piece, _ := strings.Cut(call.key, "/"); piece {
		case "draft":
			drafts++
		case "review":
			reviews++
		default:
			later = false
		}
		if later != (3 <= i && i < last) {
			t.Errorf("%s was the phone's call %d", call.key, i+1)
		}
	}
	if drafts != len(engine.later) || reviews != drafts {
		t.Errorf("the phone ran %d later drafts and %d reviews: %v", drafts, reviews, keys)
	}
	run.events.show(t, closing, due26Phone, ask, due30Done)
	engine.agreed(closing, due26Phone)
}
