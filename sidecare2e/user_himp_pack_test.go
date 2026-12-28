//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HIMP-10: what a pack may say, and when a model reads it. The bench proposes a pack of three skills for a model in the
// strong harness and checks it before it runs. What it admits is signed into a test policy, which a person's laptop
// verifies, and her agents on that model then work with it: one asks for no skill, and one does HB-6 and reads the skill
// that fits. The bench's own task runs are scripted rows, as MODEL-10's are, since its host is a private repository's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

// The three models with their room and price, and the parts of HB-6's work.
const (
	himp10Strong   = directFixtureModelPart
	himp10Weak     = directFixtureOther
	himp10Admitted = "fixture-admitted"
	himp10Window   = 128 * 1024
	himp10MaxOut   = 4 * 1024
	// one cent for a million tokens, so a whole window costs less than the fixture's reserve
	himp10NanoUsdPerMillion = 10_000_000
	himp10BudgetNanoUsd     = 1000 * 1_000_000_000

	himp10AddedWords = 120
	himp10LogSkill   = "find-logging"
	himp10LogPath    = "server/requests.go"
	himp10Logs       = `log.Printf("%s %s", path, body)`
	himp10Logged     = `log.Printf("%s %d bytes", path, len(body))`
)

// The pack the model's last release shipped: every note is text the model reads on each call.
func himp10Shipped() *sidecar.HarnessTeacherContent {
	return &sidecar.HarnessTeacherContent{Effort: sidecar.InferEffortOff, Workflow: "Read the whole task first. When something is logged that should not be, search for " +
		"the log calls and read the handler that makes them. When a field changes its name, change every reader of it too. When a sum is wrong, " +
		"work one row out by hand before you touch the code. Change one file at a time, then check it.",
		Examples: []string{"Rename a field: read it, edit it, run the check.", "Fix a total: find the sum, correct it, run the check."}}
}

// The new one keeps the workflow short and makes the rest three skills, each with the line that says when to read it.
func himp10Pack() *sidecar.HarnessTeacherContent {
	pack := himp10Shipped()
	pack.Workflow = "Read the whole task first. Change one file at a time, then check it."
	pack.Skills = []sidecar.HarnessTeacherSkill{
		{Name: himp10LogSkill, WhenToRead: "when a task asks what is logged or where", Body: "Search for the log calls, then read the handler that makes each one. Keep the path and the size in the line and leave the content out."},
		{Name: "rename-field", WhenToRead: "when a field or a function changes its name", Body: "List every reader before the first edit. Rename the reader and the field in one change."},
		{Name: "fix-total", WhenToRead: "when a sum or a count is wrong", Body: "Work one row out by hand first. Then follow that row through the code."},
	}
	return pack
}

// A pack as the bench proposes it and the policy signs it.
func himp10Json(t testing.TB, pack *sidecar.HarnessTeacherContent) string {
	t.Helper()
	encoded, err := json.Marshal(pack)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// The line a skill has in a request.
func himp10Line(skill sidecar.HarnessTeacherSkill) string {
	return "Skill " + skill.Name + " — " + skill.WhenToRead
}

// The bench's account of one model: what it measured there, and how many runs that took.
type himp10Bench struct {
	*userModel10Bench
	calibrated *harnessbench.ModelCalibration
	model      string
	runs       int
}

// Calibrates a model at its strength, where it passes every task.
func newHimp10Bench(ctx context.Context, t testing.TB, model string, strength harnessbench.Strength) *himp10Bench {
	t.Helper()
	stage, err := harnessbench.StageTasks(harnessbench.StageArgs{Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingMetered, EnclaveProfile: true})
	if err != nil || stage.PartialPreflight() {
		t.Fatalf("stage the bench's tasks: %v", err)
	}
	bench := &himp10Bench{userModel10Bench: &userModel10Bench{stage: stage}, model: model}
	bench.calibrated, err = harnessbench.CalibrateModel(ctx, userModel10Pins(model, "fp8"), strength, []string{"off"}, func(_ context.Context, request harnessbench.CalibrationRequest) (harnessbench.CalibrationObservation, error) {
		return bench.observe(request, true), nil
	})
	if err != nil {
		t.Fatalf("calibrate %s: %v", model, err)
	}
	return bench
}

// Proposes a pack against the one the model runs on. With gains, the pack solves the held-out tasks the model fails alone.
func (self *himp10Bench) propose(ctx context.Context, t testing.TB, shipped, proposed *sidecar.HarnessTeacherContent, gains bool) (*harnessbench.TeacherDecision, error) {
	t.Helper()
	self.runs = 0
	settings := &harnessbench.TeacherReleaseSettings{BudgetNanoUsd: himp10BudgetNanoUsd, ShippedPack: himp10Json(t, shipped)}
	content := himp10Json(t, proposed)
	return harnessbench.NewTeacherRelease("fixture", userModel10Harness, settings).Measure(ctx, self.calibrated, "teacher_pack",
		func(context.Context, harnessbench.TeacherRequest) (harnessbench.TeacherCandidate, error) {
			return harnessbench.TeacherCandidate{Content: content, CostNanoUsd: userModel10Cost}, nil
		}, func(_ context.Context, request harnessbench.SettingRequest, given string) (harnessbench.CalibrationObservation, error) {
			self.runs++
			if (given == content) != request.Enabled {
				return harnessbench.CalibrationObservation{}, errors.New("the arms did not differ by the pack alone")
			}
			solved := slices.Index(self.stage.TaskIds(), request.Trial.TaskId)%2 == 0
			return self.observe(request.Trial, solved || gains && request.Enabled), nil
		})
}

// The bench refuses the pack for reason, naming the skill it is about, and no run of it took place.
func (self *himp10Bench) refuses(ctx context.Context, t testing.TB, shipped, proposed *sidecar.HarnessTeacherContent, file, reason string) {
	t.Helper()
	decision, err := self.propose(ctx, t, shipped, proposed, true)
	var refusal *harnessbench.ImprovementRefusal
	if decision != nil || !errors.As(err, &refusal) || refusal.File != file || !strings.Contains(refusal.Reason, reason) || !refusal.CanCorrect {
		t.Errorf("the bench answered %+v and %v, want %s refused as %q", decision, err, file, reason)
	}
	if self.runs != 0 {
		t.Errorf("a pack refused as %q ran %d times", reason, self.runs)
	}
}

// The bench admits the pack after runs of it.
func (self *himp10Bench) admits(ctx context.Context, t testing.TB, shipped, proposed *sidecar.HarnessTeacherContent) string {
	t.Helper()
	decision, err := self.propose(ctx, t, shipped, proposed, true)
	if err != nil {
		t.Fatalf("measure the pack for %s: %v", self.model, err)
	}
	if want := himp10Json(t, proposed); decision.Content != want || self.runs == 0 || !decision.Decision.Measured || !decision.Decision.Enabled {
		t.Fatalf("after %d runs the bench decided %+v on the pack for %s", self.runs, decision.Decision, self.model)
	}
	return decision.Content
}

// Steps 1 and 2 on the bench: which packs it refuses before a run, and what it then decides for each model. It answers
// what the policy says of each.
func himp10Decide(ctx context.Context, t testing.TB) map[string]func(model *sidecar.ComputePolicyDirectModel) {
	t.Helper()
	const line, words = "one line naming it and when to use it", "cut as much repeated text as you add"
	strong := newHimp10Bench(ctx, t, himp10Strong, harnessbench.StrengthStrong)
	fixed := himp10Pack()
	last := len(fixed.Skills) - 1
	for _, given := range []string{"", fixed.Skills[last].Name, "`" + strings.ToUpper(fixed.Skills[last].Name) + "`."} {
		broken := himp10Pack()
		broken.Skills[last].WhenToRead = given
		strong.refuses(ctx, t, himp10Shipped(), broken, "skills/"+fixed.Skills[last].Name, line)
		// nor could a policy carry it
		if err := json.Unmarshal([]byte(himp10Json(t, broken)), &sidecar.HarnessTeacherPack{}); err == nil {
			t.Errorf("the signed form takes a skill whose line is %q", given)
		}
	}
	admitted := strong.admits(ctx, t, himp10Shipped(), fixed)

	// against the pack that now ships, the same 120 words are refused as always-on text and pass as a skill's body
	text := strings.TrimSpace(strings.Repeat("Before a change, name the one row that proves it and check it again after. ", himp10AddedWords/14+1))
	text = strings.Join(strings.Fields(text)[:himp10AddedWords], " ")
	wordy, deferred := himp10Pack(), himp10Pack()
	wordy.Workflow += " " + text
	deferred.Skills[last].Body = text
	strong.refuses(ctx, t, fixed, wordy, "workflow", words)
	strong.admits(ctx, t, fixed, deferred)

	// two models in the weak harness: the bench admits the pack for the one it helps, and not for the other
	helped := newHimp10Bench(ctx, t, himp10Admitted, harnessbench.StrengthWeak)
	helped.admits(ctx, t, himp10Shipped(), fixed)
	unhelped := newHimp10Bench(ctx, t, himp10Weak, harnessbench.StrengthWeak)
	if decision, err := unhelped.propose(ctx, t, himp10Shipped(), fixed, false); err != nil || decision.Content != "" || decision.Decision.Enabled || unhelped.runs == 0 {
		t.Fatalf("after %d runs the bench decided %+v, %v on a pack that gains nothing", unhelped.runs, decision, err)
	}

	row := func(strength sidecar.HarnessStrength, settings *sidecar.HarnessModelSettings) func(model *sidecar.ComputePolicyDirectModel) {
		return func(model *sidecar.ComputePolicyDirectModel) {
			model.HarnessStrength, model.Measured, model.MeasuredOn, model.HarnessSettings = strength, true, userModel10Day, settings
			// the family's pack stands in each of its rows: what admits it for a weak harness is the row's own switch
			if err := json.Unmarshal([]byte(admitted), &model.Amplifiers.TeacherPack); err != nil {
				t.Fatalf("sign the admitted pack: %v", err)
			}
		}
	}
	return map[string]func(model *sidecar.ComputePolicyDirectModel){
		himp10Strong:   row(sidecar.HarnessStrengthStrong, nil),
		himp10Weak:     row(sidecar.HarnessStrengthWeak, nil),
		himp10Admitted: row(sidecar.HarnessStrengthWeak, &sidecar.HarnessModelSettings{TeacherPack: sidecar.HarnessSwitchOn, MeasuredOn: userModel10Day}),
	}
}

// Signs what the bench decided into the network's next policy, for every device enrolled from now on.
func himp10Publish(t testing.TB, plans *userPlanWorld, rows map[string]func(model *sidecar.ComputePolicyDirectModel)) {
	t.Helper()
	policy, direct := *plans.policy.Policy, plans.provider.PolicyDirect()
	for _, model := range direct.Models {
		row, known := rows[model.Model]
		if !known {
			t.Fatalf("the bench says nothing of %s", model.Model)
		}
		row(model)
	}
	policy.Version++
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{direct}
	publishUserPlanPolicy(t, plans.directComputeWorld, &policy)
}

// The direct world with the three models, each with room for a whole request.
func himp10Extension() *directComputeExtension {
	return &directComputeExtension{
		provider: func(args *computetest.FakeInferenceProviderArgs) {
			args.Models = append(args.Models, &computetest.FakeInferenceModel{ModelId: himp10Admitted, ZeroRetention: true})
			for _, model := range args.Models {
				model.ContextWindow, model.MaxOutput = himp10Window, himp10MaxOut
				model.InputMicroUsdPerMillion, model.OutputMicroUsdPerMillion = himp10NanoUsdPerMillion/1000, himp10NanoUsdPerMillion/1000
			}
		},
		catalog: func(model *protocol.InferCatalogModel) {
			model.ContextWindow, model.MaxOutput, model.Tools = himp10Window, himp10MaxOut, true
			model.InputNanoUsdPerMillion, model.OutputNanoUsdPerMillion = himp10NanoUsdPerMillion, himp10NanoUsdPerMillion
		},
	}
}

// Dana's agents on her laptop, opened from the app.
type himp10Dana struct {
	plans  *userPlanWorld
	laptop *userPlanDevice
	app    *sdk.Sidecar
	// The case's shared close, and the text of a prompt that Dana's own devices and the model alone may read.
	closing *caseClose
	canary  string
}

// What the close calls the runs as the app on Dana's laptop was told them.
const himp10Shown = "the app's view of the runs"

// Opens an agent on a model of engy's, its workspace holding files.
func (self *himp10Dana) open(ctx context.Context, t testing.TB, name, model string, files map[string]string) *userPlanChat {
	t.Helper()
	harness, err := self.laptop.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	harness.SetHost(userBotFileWorkspace(parent))
	parent = harness.WorkspaceParentForTest()
	view, err := self.app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	events, stop := watchUserBotFileEvents(ctx, view)
	t.Cleanup(stop)
	shown := view.AddListener(userBotFileListener(func(line string) {
		event := &sidecar.HarnessEvent{}
		if err := json.Unmarshal([]byte(line), event); err != nil {
			t.Errorf("the app was given an event that does not decode: %v", err)
		} else if message := event.Message(); message != nil {
			line += "\n" + message.Text()
		}
		self.closing.Screens().Showed("laptop", himp10Shown, line)
	}))
	t.Cleanup(shown.Close)
	tools := []string{"read", "edit", sidecar.HarnessToolSkillRead, sidecar.AgentToolWorkPlan}
	if model != himp10Strong {
		// a weak agent reads a skill by a command
		tools = append(tools, "ur")
	}
	spec, err := json.Marshal(map[string]any{"name": name, "model": "engy-" + model + "-off", "tools": tools})
	if err != nil {
		t.Fatal(err)
	}
	id, err := view.NewAgent(string(spec))
	if err != nil {
		t.Fatalf("open %s from the app: %v", name, err)
	}
	chat := &userPlanChat{name: name, parent: parent, view: view, id: id, events: events}
	for path, text := range files {
		file := filepath.Join(chat.workspace(t), filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return chat
}

// Has the agent answer a prompt by turns, and gives the bodies of the requests its provider got.
func (self *himp10Dana) ask(ctx context.Context, t testing.TB, chat *userPlanChat, prompt, answer string, calls ...[]*computetest.ScriptedToolCall) []string {
	t.Helper()
	first := len(self.plans.provider.Calls())
	for _, called := range calls {
		self.plans.provider.Script(&computetest.FakeInferenceTurn{ToolCalls: called, Usage: &computetest.FakeInferenceUsage{InputTokens: 900, OutputTokens: 40}})
	}
	self.plans.provider.Script(&computetest.FakeInferenceTurn{Deltas: []string{answer}, Usage: &computetest.FakeInferenceUsage{InputTokens: 900, OutputTokens: 20}})
	if err := chat.exchange(ctx, prompt, answer); err != nil {
		t.Fatalf("%q: %v", prompt, err)
	}
	bodies := []string{}
	for _, call := range self.plans.provider.Calls()[first:] {
		bodies = append(bodies, string(call.Body))
	}
	if len(bodies) != len(calls)+1 {
		t.Fatalf("%q took %d requests, want %d", prompt, len(bodies), len(calls)+1)
	}
	return bodies
}

// A request holds each skill of the pack as one line, or none, and the bodies of loaded alone, once each.
func checkHimp10Request(t testing.TB, what, body string, taught bool, loaded ...string) {
	t.Helper()
	lines := 0
	if taught {
		lines = 1
	}
	pack := himp10Pack()
	if count := strings.Count(body, pack.Workflow); count != lines {
		t.Errorf("%s holds the pack's workflow %d times, want %d", what, count, lines)
	}
	for _, skill := range pack.Skills {
		bodies := 0
		if slices.Contains(loaded, skill.Name) {
			bodies = 1
		}
		if count := strings.Count(body, himp10Line(skill)); count != lines {
			t.Errorf("%s holds the line of %s %d times, want %d", what, skill.Name, count, lines)
		}
		if count := strings.Count(body, skill.Body); count != bodies {
			t.Errorf("%s holds the body of %s %d times, want %d", what, skill.Name, count, bodies)
		}
	}
}

// Dana's catalog says what the bench measured of each model, and which of them has its pack on.
func (self *himp10Dana) checkCatalog(t testing.TB) {
	t.Helper()
	raw, err := self.app.Models().Catalog()
	listing := userReviewJson[sidecar.InferModelsListing](t, raw, err)
	var shipped sidecar.HarnessTeacherPack
	if err := json.Unmarshal([]byte(himp10Json(t, himp10Pack())), &shipped); err != nil {
		t.Fatal(err)
	}
	for model, want := range map[string]struct {
		strength sidecar.HarnessStrength
		admitted sidecar.HarnessSwitch
	}{
		himp10Strong:   {strength: sidecar.HarnessStrengthStrong},
		himp10Weak:     {strength: sidecar.HarnessStrengthWeak},
		himp10Admitted: {strength: sidecar.HarnessStrengthWeak, admitted: sidecar.HarnessSwitchOn},
	} {
		index := slices.IndexFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == "engy-"+model+"-off" })
		if index < 0 {
			t.Fatalf("the app does not list %s: %s", model, raw)
		}
		entry := listing.Entries[index]
		var admitted sidecar.HarnessSwitch
		if entry.HarnessSettings != nil {
			admitted = entry.HarnessSettings.TeacherPack
		}
		if !entry.Signed || !entry.Measured || entry.MeasuredOn != userModel10Day || entry.HarnessStrength != want.strength || admitted != want.admitted || entry.Amplifiers.TeacherPack != shipped {
			t.Errorf("the app lists %s as %+v", model, entry)
		}
	}
}

// Steps 1 and 3 on Dana's laptop. The pack's skills show as one line each from the first request on, a body only where the
// model asked for it, and HB-6 is done with the one that fits.
func (self *himp10Dana) testTaught(ctx context.Context, t testing.TB) {
	t.Helper()
	bodies := self.ask(ctx, t, self.open(ctx, t, "dana-jars", himp10Strong, nil), "Count the jars. "+self.canary, "There are 31 jars.")
	checkHimp10Request(t, "the first request of a run that asks for no skill", bodies[0], true)

	const prompt, answer = "Find where we log request bodies, and stop it.", "Request bodies no longer reach the log."
	source := "package server\n\nimport \"log\"\n\nfunc Serve(path string, body []byte) {\n\t" + himp10Logs + "\n}\n"
	chat := self.open(ctx, t, "dana-logging", himp10Strong, map[string]string{himp10LogPath: source})
	bodies = self.ask(ctx, t, chat, prompt, answer,
		userBot12Plan(t, nil, "plan", prompt).ToolCalls,
		[]*computetest.ScriptedToolCall{userBot9Call(t, "skill", sidecar.HarnessToolSkillRead, map[string]any{"name": himp10LogSkill}), userParRead("requests", himp10LogPath)},
		[]*computetest.ScriptedToolCall{userBot9Call(t, "stop", "edit", map[string]any{"path": himp10LogPath, "edits": []map[string]string{{"oldText": himp10Logs, "newText": himp10Logged}}})})
	for index, body := range bodies {
		loaded := []string{}
		if 2 <= index {
			loaded = append(loaded, himp10LogSkill)
		}
		checkHimp10Request(t, fmt.Sprintf("request %d of the run on HB-6", index+1), body, true, loaded...)
	}
	data, err := os.ReadFile(filepath.Join(chat.workspace(t), filepath.FromSlash(himp10LogPath)))
	if want := strings.Replace(source, himp10Logs, himp10Logged, 1); err != nil || string(data) != want {
		t.Errorf("after HB-6 the handler reads %q, %v", data, err)
	}
}

// Holds. In the weak harness the pack reaches the model the bench admitted it for, and not the one it didn't, though both
// rows carry it. Asking for a skill by name brings the second model nothing.
func (self *himp10Dana) testWeak(ctx context.Context, t testing.TB) {
	t.Helper()
	const prompt, answer = "Count the jars.", "There are 31 jars."
	for _, model := range []string{himp10Admitted, himp10Weak} {
		admitted, loaded := model == himp10Admitted, []string{}
		if admitted {
			loaded = append(loaded, himp10LogSkill)
		}
		bodies := self.ask(ctx, t, self.open(ctx, t, "dana-"+model, model, nil), prompt, answer,
			[]*computetest.ScriptedToolCall{userBot7Ur(t, "skill", "ur skills read "+himp10LogSkill)})
		checkHimp10Request(t, model+"'s first request", bodies[0], admitted)
		checkHimp10Request(t, model+"'s request after it asked for a skill", bodies[1], admitted, loaded...)
	}
}

// HIMP-10's three steps with its Holds and Also lines.
func testHimp10(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "HIMP-10", 1, "default")
	closing := openParClose(t, "HIMP-10", "the case is about what each request holds, and the close holds the compute accounts to their own lots and charges",
		"its runs are the Harness's ordinary ones, whose requests the case reads at the provider")
	executable := buildUserGatewayUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newComputeLedgerWorld(t)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		rows := himp10Decide(ctx, t)
		plans := newUserPlanWorld(t, ctx, newExtendedDirectComputeWorld(t, ctx, ledger, &directFixtureClock{}, himp10Extension()))
		himp10Publish(t, plans, rows)
		laptop := plans.enrollAlone(t, ctx, "dana-packs", 1, nil).devices[0]
		plans.paidLot(ctx, laptop.Sidecar().Identity().NetworkId, directFixtureFunding)
		terminal := laptop.terminal(t, ctx, executable)
		dana := &himp10Dana{plans: plans, laptop: laptop, app: laptop.app(t, ctx), closing: closing, canary: closing.currentCapture().CanaryText("HIMP-10 private prompt")}
		hearCaseApp(t, dana.app)
		closing.Screens().Says("laptop", himp10Shown, dana.canary, "There are 31 jars.")
		dana.checkCatalog(t)
		acknowledgeUserModel9(t, ctx, terminal)
		dana.testTaught(ctx, t)
		qualification.at(t, ctx, plans, 0, laptop)
		dana.testWeak(ctx, t)
		if refusals := plans.provider.Refusals(); len(refusals) != 0 {
			t.Errorf("the provider refused %d requests: %+v", len(refusals), refusals[0])
		}
		closing.finish(ctx, t)
		if !t.Failed() {
			qualification.complete()
		}
	})
}
