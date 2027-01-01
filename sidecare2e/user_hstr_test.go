//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-1 to HSTR-5: how strong a harness each model runs in, where that comes from, what ends a run, how its effort is
// asked, and what the bench decides of each.
// HSTR-6 to HSTR-10: what each strength changes of a run, whose steps are in a file of its own for each case.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	userHstr1AfterDefaults = "after the models' defaults"
	userHstr1AfterBench    = "after the bench's policy"
)

// What the bench made of a model by its own rules, from the rounds passes gives.
func decideUserHstr(t testing.TB, model string, frontier bool, passes func(task, round int, weak bool) bool) (sidecar.HarnessStrength, bool, int) {
	t.Helper()
	stage, err := harnessbench.StageTasks(harnessbench.StageArgs{Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingMetered, EnclaveProfile: true})
	if err != nil {
		t.Fatal(err)
	}
	bench := &userModel10Bench{stage: stage}
	compared, err := bench.compare(t.Context(), model, passes)
	if err != nil {
		t.Fatal(err)
	}
	strength, measured := compared.Selection(frontier)
	return sidecar.HarnessStrength(strength), measured, len(bench.asked)
}

// What the app's catalog and ur models show say of a model's strength and where it came from.
func (self *userHstrDana) checkListed(ctx context.Context, t testing.TB, name string, want *userBot7Listed) {
	t.Helper()
	listed := self.catalog(t)
	index := slices.IndexFunc(listed.Entries, func(entry *sidecar.InferModelsEntry) bool { return slices.Contains(entry.Names, name) })
	if index == -1 {
		t.Fatalf("the app lists no %s", name)
	}
	if entry := listed.Entries[index]; entry.HarnessStrength != want.strength || entry.Measured != (want.measuredOn != "") ||
		entry.MeasuredOn != want.measuredOn || entry.Frontier != want.frontier {
		t.Errorf("the app's catalog says %s of %s, measured %t on %q, frontier %t, want %+v", entry.HarnessStrength, name, entry.Measured, entry.MeasuredOn, entry.Frontier, want)
	}
	printed := self.desk.mustRun(ctx, "models", "show", name)
	lines := []string{}
	for line := range strings.Lines(printed) {
		lines = append(lines, strings.TrimSpace(line))
	}
	if place := slices.Index(lines, want.line()); place == -1 || len(lines) <= place+1 || lines[place+1] != userHstrLine {
		t.Errorf("ur models show %s prints no line %q with its explanation under it:\n%s", name, want.line(), printed)
	}
	self.closing.Screens().Showed("laptop", "ur models show "+name, printed)
}

// Holds the opening request of a run, as its seller received it, and the run's first meter to a harness of strength.
func checkUserHstrOpening(t testing.TB, run *userHstrRun, request *userHstrRequest) {
	t.Helper()
	check, first := checkUserBot8Strong, "[sidecar] turn 1 of 100 | "
	if run.strength == sidecar.HarnessStrengthWeak {
		check, first = checkUserBot8Weak, "[sidecar] turn 1 of 1,000 | "
	}
	if err := check(request.head); err != nil {
		t.Errorf("%s's first request: %v", run.name, err)
	}
	if len(run.meters) == 0 || !strings.HasPrefix(run.meters[0].Text(), first) {
		t.Errorf("%s's first turn ends with %+v, want %q", run.name, run.meters, first)
	}
}

// Dana's models start at their class's default, and the bench's measurements take over at each model's next run.
func TestE2eUserHstr1(t *testing.T) {
	schedule := readUserBotSchedule(t, "HSTR-1", []string{"default"}, []string{userHstr1AfterDefaults, userHstr1AfterBench})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "HSTR-1", nil)
	closing.leaveOut("the case compares the seller's own usage, Dana's balance and ur compute spend to the nano-USD (checkUserBot7Money)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each run's signed session on Dana's phone: its strength, its source and its meters (checkRecord)", sidecartest.CaseCheckRecord)

	// The bench's own rules, on scripted rounds. GPT-6.2 Sol stays undecided after every extra round.
	astraStrength, astraMeasured, _ := decideUserHstr(t, userHstrAstraId, true, func(task, _ int, weak bool) bool { return !weak || task%3 != 0 })
	qwenStrength, qwenMeasured, _ := decideUserHstr(t, userHstrQwenId, false, func(task, round int, weak bool) bool { return weak || task >= 4 || round%3 != 1 })
	solStrength, solMeasured, solAsked := decideUserHstr(t, userHstrSolId, false, func(task, _ int, weak bool) bool {
		return task >= 7 || (weak && task < 3) || (!weak && task >= 3)
	})
	if astraStrength != sidecar.HarnessStrengthStrong || !astraMeasured || qwenStrength != sidecar.HarnessStrengthWeak || !qwenMeasured ||
		solStrength != sidecar.HarnessStrengthStrong || solMeasured || solAsked != 4 {
		t.Fatalf("the bench decided %s (%t), %s (%t) and %s (%t, asked %d times)", astraStrength, astraMeasured, qwenStrength, qwenMeasured, solStrength, solMeasured, solAsked)
	}

	args := &userHstrArgs{name: "dana-strengths", closing: closing, tee: userHstrSeller(userHstrQwenId),
		plan: []computetest.FakePlanModel{
			{Id: userHstrAstraId, Visible: true, ContextWindow: userHstrPlanWindow},
			{Id: userHstrSolId, Visible: true, ContextWindow: userHstrPlanWindow},
			{Id: userHstrLunaId, Visible: true, ContextWindow: userHstrPlanWindow},
		},
		planEfforts: []string{"high"},
		planModels:  []*sidecar.PlanModelStrength{{ModelId: userHstrAstraId, Frontier: true}}}
	runUserHstr(t, args, func(ctx context.Context, t testing.TB, dana *userHstrDana) {
		account := dana.client(dana.network.Owner())
		opening, err := account.Balance(ctx)
		if err != nil {
			t.Fatal(err)
		}
		astra, sol, luna := userHstrPlanName(userHstrAstraId, "high"), userHstrPlanName(userHstrSolId, "high"), userHstrPlanName(userHstrLunaId, "high")
		qwen := userHstrTeeName(userHstrQwenId, "high")
		start := func(name, model string, strength sidecar.HarnessStrength, beside ...*computetest.ScriptedToolCall) *userHstrRun {
			t.Helper()
			run := dana.start(t, map[string]any{"name": name, "model": model, "budget": map[string]any{"run": 1.0}}, model, strength)
			closing.Plant(closing.currentCapture(), "the prompt of "+name, run.prompt(1))
			dana.count(ctx, t, run, beside...)
			checkUserHstrOpening(t, run, run.requests[0])
			if refused := userHstrCallIds(beside); !slices.Equal(run.failed, refused) {
				t.Errorf("%s's calls %v failed, want each that names a strength, %v", name, run.failed, refused)
			}
			dana.checkCard(ctx, t, run)
			return run
		}
		// the launch an agent asks for a strength, which the tool refuses
		launch := func(id, model string) *computetest.ScriptedToolCall {
			return userBot7Call(t, id, sidecar.HarnessToolAgentLaunch, map[string]any{"name": id + "-child", "model": model, "instructions": "Look around.", "harness": sidecar.HarnessStrengthStrong})
		}

		// 1 and 2. The policy's frontier mark starts GPT-6.2 Astra weak. The others start strong, the plan's that the policy
		// says nothing of too.
		dana.checkListed(ctx, t, astra, &userBot7Listed{strength: sidecar.HarnessStrengthWeak, frontier: true})
		for _, model := range []string{sol, luna, qwen} {
			dana.checkListed(ctx, t, model, &userBot7Listed{strength: sidecar.HarnessStrengthStrong})
		}
		refuseUserBot8Strengths(ctx, t, dana.userBot7Dana, sol)
		dana.refuseSettings(ctx, t, astra)
		frontier := start("dana-astra", astra, sidecar.HarnessStrengthWeak, launch("astra-launch", astra), userBot7Ur(t, "astra-set", "ur models set --strength=strong"))
		plain := start("dana-sol", sol, sidecar.HarnessStrengthStrong, launch("sol-launch", sol))
		unnamed := start("dana-luna", luna, sidecar.HarnessStrengthStrong)
		open := start("dana-qwen", qwen, sidecar.HarnessStrengthStrong, launch("qwen-launch", qwen))
		for _, agent := range dana.desk.harness.Agents() {
			if strings.HasSuffix(agent.Name(), "-launch-child") {
				t.Errorf("a model started %s in a harness it chose", agent.Name())
			}
		}
		for run, source := range map[*userHstrRun]string{frontier: "frontier", plain: "default", unnamed: "default", open: "default"} {
			dana.checkRecord(ctx, t, run, source, "")
		}
		schedule.at(ctx, t, dana.World, userHstr1AfterDefaults, dana.reread(frontier))

		// 3 and 4. The bench's measurements are signed into the next policy, which has nothing to say of the undecided
		// model. Each open run keeps its harness.
		dana.revise(ctx, t, func(policy *sidecar.ComputePolicy) {
			setUserHstrPlanModels(t, policy,
				&sidecar.PlanModelStrength{ModelId: userHstrAstraId, Frontier: true, HarnessStrength: astraStrength, Measured: astraMeasured, MeasuredOn: userHstrDay})
			setUserHstrTeeModel(t, policy, userHstrQwenId, func(row *sidecar.ComputePolicyModel) {
				row.HarnessStrength, row.Measured, row.MeasuredOn = qwenStrength, qwenMeasured, userHstrDay
			})
		})
		dana.checkListed(ctx, t, qwen, &userBot7Listed{strength: sidecar.HarnessStrengthWeak, measuredOn: userHstrDay})
		dana.checkListed(ctx, t, astra, &userBot7Listed{strength: sidecar.HarnessStrengthStrong, measuredOn: userHstrDay, frontier: true})
		dana.checkListed(ctx, t, sol, &userBot7Listed{strength: sidecar.HarnessStrengthStrong})
		for _, run := range []*userHstrRun{frontier, open} {
			dana.count(ctx, t, run)
			for _, request := range run.requests {
				checkUserHstrOpening(t, run, request)
			}
			dana.checkCard(ctx, t, run)
		}
		measured := start("dana-astra-measured", astra, sidecar.HarnessStrengthStrong)
		weak := start("dana-qwen-measured", qwen, sidecar.HarnessStrengthWeak)
		undecided := start("dana-sol-undecided", sol, sidecar.HarnessStrengthStrong)
		dana.checkRecord(ctx, t, frontier, "frontier", "")
		dana.checkRecord(ctx, t, open, "default", "")
		dana.checkRecord(ctx, t, measured, "measurement", userHstrDay)
		dana.checkRecord(ctx, t, weak, "measurement", userHstrDay)
		dana.checkRecord(ctx, t, undecided, "default", "")
		schedule.at(ctx, t, dana.World, userHstr1AfterBench, dana.reread(weak))

		// A model of the laptop's own takes its strength from the release's manifest, strong until measured.
		local := start("dana-docs", userParDeskModelName(userBot7Docs), sidecar.HarnessStrengthStrong)
		small := start("dana-small", userParDeskModelName(userBot7Weak), sidecar.HarnessStrengthWeak)
		dana.checkListed(ctx, t, local.model, &userBot7Listed{strength: sidecar.HarnessStrengthStrong})
		dana.checkListed(ctx, t, small.model, &userBot7Listed{strength: sidecar.HarnessStrengthWeak, measuredOn: userHstrDay})
		dana.checkRecord(ctx, t, local, "default", "")
		dana.checkRecord(ctx, t, small, "measurement", userHstrDay)

		checkUserBot7Money(ctx, t, dana.userBot7Dana, opening, account)
		closing.Screens().Showed("laptop", "the app's view of the runs", dana.desk.events.shown())
		closing.Screens().Says("laptop", "the app's view of the runs", userHstrAnswer, userBot7ShownMeter(1, 100), userBot7ShownMeter(1, 1000))
		closing.finish(ctx, t)
		schedule.finish(t)
	})
}

// Neither the app's model settings nor ur models set has a way to name a strength.
func (self *userHstrDana) refuseSettings(ctx context.Context, t testing.TB, model string) {
	t.Helper()
	models := self.desk.app.Models()
	before, err := models.Settings()
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range userBot8StrengthMembers {
		change, err := json.Marshal(map[string]any{member: map[string]any{model: sidecar.HarnessStrengthStrong}})
		if err != nil {
			t.Fatal(err)
		}
		if err := models.SetSettings(string(change)); err == nil {
			t.Errorf("the app took a strength as %s", member)
		}
		flag := "--" + strings.ReplaceAll(member, "_", "-") + "=weak"
		if output, err := runUserCliWithoutTty(self.desk.cli.command(ctx, self.desk.cli.executable, "models", "set", flag, model)); err == nil {
			t.Errorf("ur models set took %s:\n%s", flag, output)
		}
	}
	if after, err := models.Settings(); err != nil || after != before {
		t.Errorf("a refused strength changed the model settings from %s to %s: %v", before, after, err)
	}
}

// The ids of calls, in their order.
func userHstrCallIds(calls []*computetest.ScriptedToolCall) []string {
	var ids []string
	for _, call := range calls {
		ids = append(ids, call.Id)
	}
	return ids
}

const (
	userHstr2AfterModels = 0
	userHstr2AfterRuns   = 1

	// The terminal's foot under a highlighted row, and what stands behind a strength no bench measured yet.
	userHstr2Foot   = " harness · by default"
	userHstr2Ask    = "Which models could you call?"
	userHstr2Answer = "I read the list."
)

// What a surface says of a model's or a run's strength.
type userHstrSaid struct {
	Strength sidecar.HarnessStrength `json:"harness"`
	// nil where the surface leaves the member out
	Measured *bool  `json:"measured"`
	Name     string `json:"name"`
	Session  string `json:"session"`
}

// The combination a picker lists for id, whose worker must say want.
func checkUserHstrRow(t testing.TB, where string, view *sidecar.InferPicker, id string, want sidecar.HarnessStrength) {
	t.Helper()
	row := view.Entry(id)
	if row == nil || row.Worker == nil {
		t.Errorf("%s lists no %s: %v", where, id, userPickIds(view.Rows))
		return
	}
	if worker := row.Worker; worker.HarnessStrength != want || worker.Measured || worker.MeasuredOn != "" || worker.Frontier != (want == sidecar.HarnessStrengthWeak) {
		t.Errorf("%s says of %s: %s harness, measured %t on %q, frontier %t, want %s and not yet measured", where, id, worker.HarnessStrength, worker.Measured, worker.MeasuredOn, worker.Frontier, want)
	}
}

// Holds a list an agent read to the strengths the app's picker gives the same models, each said not to be measured.
func checkUserHstrAgentList(t testing.TB, where, result string, view *sidecar.InferPicker) {
	t.Helper()
	list := struct{ Models []userHstrSaid }{}
	from, to := strings.Index(result, "{"), strings.LastIndex(result, "}")
	if from < 0 || to < from {
		t.Errorf("%s answers %q", where, result)
		return
	}
	if err := json.Unmarshal([]byte(result[from:to+1]), &list); err != nil {
		t.Errorf("%s answers %q: %v", where, result, err)
		return
	}
	found := []string{}
	for _, model := range list.Models {
		// the company wrote a plan model's name, so the agent reads it between marks
		if name, marked := strings.CutPrefix(model.Name, sidecar.ComputeUntrustedBegin+"\n"); marked {
			model.Name, _, _ = strings.Cut(name, "\n")
		}
		row := view.Entry(model.Name)
		if model.Session != "" || row == nil || row.Worker == nil {
			continue
		}
		found = append(found, model.Name)
		if model.Strength != row.Worker.HarnessStrength || model.Measured == nil || *model.Measured != row.Worker.Measured {
			t.Errorf("%s says of %s: %+v, want the picker's %s, measured %t", where, model.Name, model, row.Worker.HarnessStrength, row.Worker.Measured)
		}
	}
	for _, name := range []string{userPickAstra, userPickQwen} {
		if !slices.Contains(found, name) {
			t.Errorf("%s lists %v without %s", where, found, name)
		}
	}
}

// The result the plan's model was sent of its call of that id.
func (self *userPickWorld) planResult(t testing.TB, id string) string {
	t.Helper()
	for _, call := range slices.Backward(userPlanCalls(t, self.companies.chat)) {
		sent := struct {
			Input []struct {
				Type   string          `json:"type"`
				CallId string          `json:"call_id"`
				Output json.RawMessage `json:"output"`
			} `json:"input"`
		}{}
		if err := json.Unmarshal(call.Body, &sent); err != nil {
			t.Fatal(err)
		}
		for _, item := range sent.Input {
			if item.Type != "function_call_output" || item.CallId != id {
				continue
			}
			text := ""
			if err := json.Unmarshal(item.Output, &text); err == nil {
				return text
			}
			parts := []struct{ Text string }{}
			if err := json.Unmarshal(item.Output, &parts); err != nil {
				t.Fatalf("the result of %s is %s: %v", id, item.Output, err)
			}
			for _, part := range parts {
				text += part.Text
			}
			return text
		}
	}
	t.Fatalf("no request to ChatGPT carries the result of %s", id)
	return ""
}

// Goes down the window's open picker to the row of the one model name, and answers the screen with it highlighted.
func highlightUserHstr(ctx context.Context, t testing.TB, window *userPar12Console, name string) *userPar12Screen {
	t.Helper()
	row := ""
	for {
		before := row
		screen := userPick13Frame(ctx, t, window, "a row below "+before, func(screen *userPar12Screen) bool {
			for _, line := range screen.rows {
				if strings.HasPrefix(line, "› ") {
					row = line
				}
			}
			return row != before
		})
		if strings.Contains(row, name) && !strings.Contains(row, userPickMentor) && !strings.Contains(row, userPickFallback) &&
			!strings.Contains(row, ", mentored by ") && !strings.Contains(row, " with ") {
			return screen
		}
		window.press(t, userPar12Down)
	}
}

// Dana's devices, her terminal, her agents and ur.io name a model's strength and a run's alike, and only as a strong or
// a weak harness. Neither ur.io's WebAssembly build nor a native app's own screen is in this test: the page Worker's
// host and the sdk answer here in the JSON those read, and localizations' gen/harness-strength.test.mjs reads the words
// they show.
func TestE2eUserHstr2(t *testing.T) {
	qualification := readUserPlanQualification(t, "HSTR-2", 2, "hosted", "node")
	closing := newCaseClose(t, "HSTR-2", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	strengths := map[string]sidecar.HarnessStrength{userPickAstra: sidecar.HarnessStrengthWeak, userPickQwen: sidecar.HarnessStrengthStrong}
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		world.adjust = func(name string, settings *sidecar.SidecarSettings) {
			// the third device is the page Worker of her tab
			if strings.HasSuffix(name, "-2") {
				settings.Infer.BrowserTab = true
			}
		}
		world.publishPlans(t, ctx, func(line map[string]any) {
			line["model_strengths"] = map[any][]sidecar.PlanModelStrength{
				sidecar.PlanIdChatGpt: {{ModelId: userHstrAstraId, Frontier: true}}, sidecar.PlanIdGrok: {{ModelId: "grok-4.7", Frontier: true}},
			}[line["id"]]
		})
		dana := world.enrollAlone(t, ctx, "dana-strength", 3, nil)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[0], userPickPhone)
		laptop := world.seat(t, ctx, closing, "dana's laptop", dana.devices[1], userPickLaptop)
		tab := world.openTab(t, ctx, closing, "dana's tab at ur.io", dana.devices[2])
		unspent := world.watchBalance(t, ctx, laptop.device)
		if err := laptop.connectChatGpt(t, ctx); err != nil {
			t.Fatalf("sign in to ChatGPT on the laptop: %v", err)
		}
		world.signInEach(t, ctx, sidecar.PlanIdChatGpt, phone.device, laptop.device)
		// OpenAI returns a sign-in only to an app on Dana's own device, so her page has her Grok plan
		world.signInEach(t, ctx, sidecar.PlanIdGrok, tab.device)
		for _, seat := range []*userPickSeat{phone, laptop} {
			seat.awaitRows(t, ctx, userPickAstra, userPickQwen)
		}
		awaitUserHelp(t, ctx, "ur.io's models", func() bool {
			view := tab.shown(t, ctx, sidecar.PickerChat, false)
			return view.Entry(userPickGrokBig) != nil && view.Entry(userPickQwen) != nil
		})
		qualification.at(t, ctx, world.userPlanWorld, userHstr2AfterModels, laptop.device)

		// Step 1: the detail of a combination, on each device and at ur.io. Every member of every row names its strength.
		pickers := map[string]func(task sidecar.PickerTask) *sidecar.InferPicker{
			phone.name:  func(task sidecar.PickerTask) *sidecar.InferPicker { return phone.picker(t, task, true) },
			laptop.name: func(task sidecar.PickerTask) *sidecar.InferPicker { return laptop.picker(t, task, true) },
			tab.name:    func(task sidecar.PickerTask) *sidecar.InferPicker { return tab.shown(t, ctx, task, true) },
		}
		for name, picker := range pickers {
			for _, task := range sidecar.PickerTasks() {
				view, where := picker(task), name+"'s "+task.Label()
				for id, want := range strengths {
					checkUserHstrRow(t, where, view, id, want)
				}
				for _, row := range view.Rows {
					for _, member := range []*sidecar.InferModelsEntry{row.Worker, row.Mentor} {
						if member != nil && member.Kind != sidecar.InferCatalogKindAttached && member.HarnessStrength != sidecar.HarnessStrengthStrong && member.HarnessStrength != sidecar.HarnessStrengthWeak {
							t.Errorf("%s has %s in a %q harness", where, member.Name, member.HarnessStrength)
						}
					}
				}
			}
		}

		// Step 3, at the terminal: the strength, where it came from and the line that explains it, for a person and as data.
		cli := laptop.consoleTerminal(t, ctx)
		serveUserHarnessShow(t, cli.daemon, laptop.device.Sidecar())
		for id, want := range map[string]*userBot7Listed{
			userPickAstra: {strength: sidecar.HarnessStrengthWeak, frontier: true},
			userPickQwen:  {strength: sidecar.HarnessStrengthStrong},
		} {
			shown := cli.planRun(t, ctx, "models", "show", id)
			if !strings.Contains(shown, "    "+want.line()+"\n    "+userHstrLine+"\n") {
				t.Errorf("ur models show %s prints no %q with its line:\n%s", id, want.line(), shown)
			}
			closing.Screens().Showed(laptop.name, "ur models show "+id, shown)
			checkUserHstrWords(t, "ur models show "+id, shown)
			closing.Screens().Says(laptop.name, "ur models show "+id, "harness: "+string(want.strength), userHstrLine)
		}
		output := cli.planRun(t, ctx, "models", "--json")
		listed := struct {
			Picker struct {
				Rows []struct {
					Id     string        `json:"id"`
					Worker *userHstrSaid `json:"worker"`
				} `json:"rows"`
			} `json:"picker"`
		}{}
		if err := json.Unmarshal([]byte(output), &listed); err != nil {
			t.Fatalf("ur models --json: %v\n%s", err, output)
		}
		checkUserHstrWords(t, "ur models --json", output)
		for id, want := range strengths {
			said := false
			for _, row := range listed.Picker.Rows {
				if row.Id == id && row.Worker != nil {
					said = row.Worker.Strength == want && row.Worker.Measured != nil && !*row.Worker.Measured
				}
			}
			if !said {
				t.Errorf("ur models --json does not say \"harness\": %q, \"measured\": false of %s:\n%s", want, id, output)
			}
		}

		// Steps 2 and 3: a run of each strength on the laptop, whose card, record and own list of models name it.
		usage := computetest.FakeInferenceUsage{InputTokens: 50, OutputTokens: 5}
		if err := world.companies.chat.Script(
			computetest.FakePlanTurn{Model: userHstrAstraId, Usage: usage, ToolCalls: []computetest.FakePlanToolCall{
				{Id: "ur-models", Name: "ur", Arguments: `{"command":"models"}`},
				{Id: "ur-models-show", Name: "ur", Arguments: fmt.Sprintf(`{"command":%q}`, "models show "+userPickQwen)},
			}},
			computetest.FakePlanTurn{Model: userHstrAstraId, Usage: usage, TextDeltas: []string{userHstr2Answer}},
		); err != nil {
			t.Fatal(err)
		}
		weak := laptop.toolAgent(t, ctx, "desk-astra", sidecar.PickerChat, userPickAstra)
		laptop.exchange(t, ctx, weak, userPickQuestion, userHstr2Ask, userHstr2Answer)
		all := laptop.picker(t, sidecar.PickerChat, true)
		checkUserHstrAgentList(t, "the agent's ur models", world.planResult(t, "ur-models"), all)
		if shown := world.planResult(t, "ur-models-show"); !strings.Contains(shown, `"harness":"strong"`) || !strings.Contains(shown, `"measured":false`) || strings.Contains(shown, userPickAstra) {
			t.Errorf("the agent's ur models show %s answers %q", userPickQwen, shown)
		}
		strong := laptop.toolAgent(t, ctx, "desk-qwen", sidecar.PickerChat, userPickQwen, "models_list")
		laptop.listedModels(t, ctx, strong, userPickQwen)
		checkUserHstrAgentList(t, "the agent's models_list", world.toolResult(t, "list-models"), all)
		for chat, want := range map[*userPlanChat]string{weak: "Weak harness", strong: "Strong harness"} {
			states := *readUserBotAgentsJson[[]struct {
				Agent, Run string
				Strength   sidecar.HarnessStrength `json:"harness"`
			}](t, chat.view.Agents)
			run := ""
			for _, state := range states {
				if state.Agent == chat.id {
					run = state.Run
					if words := map[sidecar.HarnessStrength]string{sidecar.HarnessStrengthStrong: "Strong harness", sidecar.HarnessStrengthWeak: "Weak harness"}[state.Strength]; words != want {
						t.Errorf("%s's card says a %q harness, want %q", chat.name, state.Strength, want)
					}
				}
			}
			if run == "" {
				t.Fatalf("the app has no card of %s: %+v", chat.name, states)
			}
			// the terminal reads the run from Dana's record
			record, err := laptop.device.Sidecar().Record()
			if err == nil {
				err = flushCaseRecord(ctx, record)
			}
			if err != nil {
				t.Fatalf("send the laptop's record: %v", err)
			}
			shown := cli.planRun(t, ctx, "harness", "show", run)
			if !strings.HasPrefix(shown, want+"\n"+userHstrLine+"\n") {
				t.Errorf("ur harness show opens %s's run with %.200q, want %q and the line under it", chat.name, shown, want)
			}
			closing.Screens().Showed(laptop.name, "ur harness show "+chat.name, shown)
			checkUserHstrWords(t, "ur harness show "+chat.name, shown)
			closing.Screens().Says(laptop.name, "ur harness show "+chat.name, want, userHstrLine)
		}
		qualification.at(t, ctx, world.userPlanWorld, userHstr2AfterRuns, laptop.device)

		// Step 2, at ur.io: the page lists each of its runs with the strength it runs at.
		if err := world.companies.grok.Script(computetest.FakePlanTurn{Model: "grok-4.7", Usage: usage, TextDeltas: []string{userHstr2Answer}}); err != nil {
			t.Fatal(err)
		}
		world.answer(t, userPickQwen, userHstr2Answer)
		opened := map[string]sidecar.HarnessStrength{}
		for _, run := range []struct {
			id   string
			want sidecar.HarnessStrength
		}{{id: userPickGrokBig, want: sidecar.HarnessStrengthWeak}, {id: userPickQwen, want: sidecar.HarnessStrengthStrong}} {
			view := &sidecar.HarnessPageAgentView{}
			tab.page.ask(ctx, t, view, sidecar.HarnessPageOpAgent, map[string]any{"name": "web-" + string(run.want), "model": run.id})
			if view.Model != run.id || view.Strength != run.want {
				t.Errorf("ur.io opens %s as %+v, want a %s harness", run.id, view, run.want)
			}
			tab.says(t, ctx, view, userHstr2Ask, userHstr2Answer)
			opened[view.Agent] = run.want
		}
		views := []*sidecar.HarnessPageAgentView{}
		tab.page.ask(ctx, t, &views, sidecar.HarnessPageOpAgents, nil)
		if len(views) != len(opened) {
			t.Errorf("ur.io lists %d of %d agents", len(views), len(opened))
		}
		for _, view := range views {
			if view.Strength != opened[view.Agent] {
				t.Errorf("ur.io lists %s in a %q harness, want %s", view.Name, view.Strength, opened[view.Agent])
			}
		}

		// Also: the console's model takeover names the highlighted row's strength at its foot.
		window := laptop.window(t, ctx, cli, "desk-console")
		window.open(ctx, t, "Model")
		laptop.awaitFor(t, ctx, window, sidecar.PickerChat)
		order := []string{userPickQwen, userPickAstra}
		if ids := userPickIds(userPickByTier(laptop.picker(t, sidecar.PickerChat, false))); slices.Index(ids, userPickAstra) < slices.Index(ids, userPickQwen) {
			slices.Reverse(order)
		}
		for _, id := range order {
			screen, want := highlightUserHstr(ctx, t, window, id), string(strengths[id])+userHstr2Foot
			if foot := strings.TrimSpace(screen.rows[userPar12Rows]); foot != want {
				t.Errorf("the console's foot under %s reads %q, want %q:\n%s", id, foot, want, screen)
			}
			closing.Screens().Showed(laptop.name, "the model takeover on "+id, screen.String())
			closing.Screens().Says(laptop.name, "the model takeover on "+id, want)
		}
		window.press(t, userPar12Escape)
		window.await(ctx, t, "the prompt after the takeover", func(screen *userPar12Screen) bool { return screen.prompt() == "> " })
		window.leave(ctx, t)

		// Holds: nothing either seller's models were sent names a strength by another word.
		for _, call := range slices.Concat(userPlanCalls(t, world.companies.chat), userPlanCalls(t, world.companies.grok)) {
			checkUserHstrWords(t, "a request to a plan's model", string(call.Body))
		}
		for _, call := range world.chutes.Calls() {
			raw, err := json.Marshal(call.Request)
			if err != nil {
				t.Fatal(err)
			}
			checkUserHstrWords(t, "a request to "+userPickQwen, string(raw))
		}

		world.checkCalls(t, ctx, closing, phone.device, dana.vault, userPickAstra+" plan", userPickAstra+" plan", userPickQwen+" tee", userPickQwen+" tee",
			userPickGrokBig+" plan", userPickQwen+" tee")
		unspent()
		world.checkUnnamed(t)
		world.checkTokens(t)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// A strength's former names, which no shipped text uses for one any more. TestHarnessStrengthHasNoFormerName of
// sidecar/check reads every text the release holds, and localizations' gen/harness-strength.test.mjs every string of the
// apps; the case reads what its own screens and requests say.
var userHstrFormerNames = regexp.MustCompile(`(?i)\b(guided|lean)\b`)

// Fails for each former name of a strength in a text that a person reads.
func checkUserHstrWords(t testing.TB, where, text string) {
	t.Helper()
	for _, place := range userHstrFormerNames.FindAllStringIndex(text, -1) {
		t.Errorf("%s says %q: ...%s...", where, text[place[0]:place[1]], text[max(0, place[0]-80):min(len(text), place[1]+80)])
	}
}

const (
	// HSTR-3's weak model, and the turns without progress the bench measured for it.
	userHstrSmall      = "sealed-small"
	userHstr3Stall     = 34
	userHstr3CostStop  = 3_000_000_000
	userHstr3OutputUsd = 120_000
	userHstr3Funding   = 30_000_000_000
	// An answer that brings its turn to $0.90.
	userHstr3Long = 7_476

	userHstr3AfterProgress = "after a stop for want of progress"
	userHstr3AfterCost     = "after the cost stop"

	userHstr3NoProgressReason = "The run reached its limit of turns without progress."
	userHstr3CostReason       = "The run reached its measured cost stop."
	userHstr3Notes            = "notes.txt"
)

// §42.11's paragraph, which every strong prompt holds, and the weak prompt's own words for the same limits.
var (
	userHstr3StrongLimits = strings.Join([]string{"The line after your tool results shows every limit that can end this run: its turns of the cap, its",
		"budget, its deadline, and its turns without progress once they count. The budget and time shown are", "the run's to use. If the task or environment is broken, use report_problem when available.",
		"Otherwise explain it in your result."}, "\n")
	userHstr3WeakLimits = strings.Join([]string{"the Harness adds one line: the turn of the run's cap, the context in use, tokens and cost so far, the",
		"budget left, the time used of the deadline with its phase, and the turns without progress once they",
		"count. Those are the limits that can end the run, and the budget and time shown are the run's to use."}, "\n")
)

// One question the person answers while a run waits.
type userHstrChoice struct {
	// The stop the question names, empty for one that only follows such a question.
	stop string
	// Its words, and the answer, empty to leave it.
	reason, value string
}

// The question at the limit of turns without progress, and at the cost stop, answered with value.
func userHstr3AtProgress(value string) *userHstrChoice {
	return &userHstrChoice{stop: sidecar.HarnessStopNoProgress, reason: userHstr3NoProgressReason, value: value}
}

func userHstr3AtCost(value string) *userHstrChoice {
	return &userHstrChoice{stop: sidecar.HarnessStopCost, reason: userHstr3CostReason, value: value}
}

// Prompts run's agent and answers each question a limit asks with the next choice, until the run settled with stop.
func (self *userHstrDana) limited(ctx context.Context, t testing.TB, run *userHstrRun, text, stop, reason string, choices ...*userHstrChoice) []*sidecar.HarnessTurnMeter {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, run.name+" to be idle", func(context.Context) (bool, error) { return !run.agent.Running(), nil })
	from, id := self.desk.events.count(), run.agent.Id().String()
	self.sends(text)
	if err := self.desk.view.Prompt(id, text); err != nil {
		t.Fatalf("prompt %s: %v", run.name, err)
	}
	shown := []*sidecar.HarnessEvent{}
	for {
		event := self.desk.events.await(ctx, t, run.name+" to settle", &from, func(event *sidecar.HarnessEvent) bool { return event.Agent == id })
		shown = append(shown, event)
		switch event.Type {
		case sidecar.HarnessEventUiRequest:
			request := event.UiRequest()
			if request == nil {
				t.Fatalf("%s asks a question the app cannot read", run.name)
			}
			if len(choices) == 0 {
				t.Fatalf("%s asks one question too many: %q, %q", run.name, request.Title, request.Message)
			}
			choice := choices[0]
			choices = choices[1:]
			if !strings.Contains(request.Title+"\n"+request.Message, choice.reason) || (choice.value != "" && !slices.Contains(request.Options, choice.value)) {
				t.Fatalf("%s asks %q, %q with %q, want %q and the answer %q among them", run.name, request.Title, request.Message, request.Options, choice.reason, choice.value)
			}
			if choice.stop != "" {
				if !strings.HasSuffix(request.Title, " failed: "+choice.stop) {
					t.Errorf("%s stopped for %s, and the question's title is %q", run.name, choice.stop, request.Title)
				}
				for _, option := range []string{sidecar.HarnessFailureRetry, sidecar.HarnessFailureAnotherModel, sidecar.HarnessFailureLocal} {
					if !slices.Contains(request.Options, option) {
						t.Errorf("%s stopped with %q and offers no %q: %q", run.name, request.Message, option, request.Options)
					}
				}
				self.closing.Screens().Showed("laptop", run.name+" at its limit", request.Title+"\n"+request.Message+"\n"+strings.Join(request.Options, "\n"))
			}
			answer := map[string]any{"cancelled": true}
			if choice.value != "" {
				answer = map[string]any{"value": choice.value}
			}
			encoded, err := json.Marshal(answer)
			if err == nil {
				err = self.desk.view.RespondUi(request.Id, string(encoded))
			}
			if err != nil {
				t.Fatalf("answer %s's question: %v", run.name, err)
			}
		case sidecar.HarnessEventAgentSettled:
			var ended, why string
			event.Decode("stopReason", &ended)
			event.Decode("errorMessage", &why)
			if ended != stop || (reason != "" && why != reason) || len(choices) != 0 {
				t.Fatalf("%s settled with %q, %q and %d questions unasked, want %q, %q", run.name, ended, why, len(choices), stop, reason)
			}
			if err := run.agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
			run.script.requireDone()
			before := len(run.meters)
			run.take(shown)
			return run.meters[before:]
		}
	}
}

// Turns of a model that reads the same short file again and again, the first after the call it names. Each asks for
// another number of lines, so no call is the one before it, which the loop guard would stop, and each reads the same.
func userHstr3Rereads(t testing.TB, name, after string, count int) []*userBot7Step {
	t.Helper()
	steps := []*userBot7Step{}
	for index := range count {
		id := fmt.Sprintf("%s-%d", name, index)
		steps = append(steps, &userBot7Step{after: after, calls: []*computetest.ScriptedToolCall{userBot7Call(t, id, "read", map[string]any{"path": userHstr3Notes, "limit": 100 + index})}})
		after = id
	}
	return steps
}

// The limit without progress that each meter shows, empty where it shows none.
func userHstr3Stalls(meters []*sidecar.HarnessTurnMeter) []string {
	stalls := []string{}
	for _, meter := range meters {
		_, stall, _ := strings.Cut(meter.Text(), " | no progress ")
		stall, _, _ = strings.Cut(stall, " | ")
		stalls = append(stalls, stall)
	}
	return stalls
}

// A stall on each turn from first to last of limit, with quiet turns before it.
func userHstr3Counted(quiet, last, limit int) []string {
	stalls := make([]string, quiet)
	for turn := 1; turn <= last; turn++ {
		stalls = append(stalls, fmt.Sprintf("%d of %d", turn, limit))
	}
	return stalls
}

// Sam's agents see every limit that can end a run before it does, and each stop names its own.
func TestE2eUserHstr3(t *testing.T) {
	schedule := readUserBotSchedule(t, "HSTR-3", []string{"default"}, []string{userHstr3AfterProgress, userHstr3AfterCost})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "HSTR-3", nil)
	closing.leaveOut("the case compares the seller's own usage, Sam's balance and ur compute spend to the nano-USD (checkUserBot7Money)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each run's signed session on Sam's phone: its strength and its meters (checkRecord)", sidecartest.CaseCheckRecord)

	seller := userBot7TeeSettings(nil)
	seller.More = []string{userHstrSmall}
	seller.OutputMicroUsdPerMillion = 100_000_000
	base := seller.CatalogModel
	seller.CatalogModel = func(row *protocol.InferCatalogModel) {
		base(row)
		row.OutputNanoUsdPerMillion = userHstr3OutputUsd * 1_000_000
	}
	seller.Direct.policy = func(policy *sidecar.ComputePolicy) {
		for _, row := range policy.Provider(userTeeProvider).Models {
			row.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: userHstrDay, CostStopNanoUsd: userHstr3CostStop}
			if row.Model == userHstrSmall {
				row.HarnessStrength, row.Measured, row.MeasuredOn = sidecar.HarnessStrengthWeak, true, userHstrDay
				row.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: userHstrDay, NoProgressTurns: userHstr3Stall}
			}
		}
	}
	args := &userHstrArgs{name: "sam-limits", closing: closing, tee: seller, outputNanoUsd: userHstr3OutputUsd, fundingNanoUsd: userHstr3Funding}
	runUserHstr(t, args, func(ctx context.Context, t testing.TB, sam *userHstrDana) {
		account := sam.client(sam.network.Owner())
		opening, err := account.Balance(ctx)
		if err != nil {
			t.Fatal(err)
		}
		strongModel, weakModel, docs := teeWorldModel, userHstrTeeName(userHstrSmall, sidecar.InferEffortOff), userParDeskModelName(userBot7Docs)
		start := func(name, model string, strength sidecar.HarnessStrength, budget float64) *userHstrRun {
			t.Helper()
			spec := map[string]any{"name": name, "model": model}
			if budget != 0 {
				spec["budget"] = map[string]any{"run": budget}
			}
			run := sam.start(t, spec, model, strength)
			if err := os.WriteFile(filepath.Join(run.folder, userHstr3Notes), []byte("The blue jar is full.\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			closing.Plant(closing.currentCapture(), "the prompt of "+name, "Tidy the notes of "+name)
			return run
		}
		tidy := func(run *userHstrRun, more string) string { return "Tidy the notes of " + run.name + more + "." }
		write := func(id, path string) *computetest.ScriptedToolCall {
			return userBot7Call(t, id, "write", map[string]any{"path": path, "content": id + "\n"})
		}
		last := func(steps []*userBot7Step) string { return steps[len(steps)-1].calls[0].Id }
		// what each strength's prompt says of the limits, in the first request
		says := func(strength sidecar.HarnessStrength, limits string) func(request *sidecar.InferRequest) error {
			return func(request *sidecar.InferRequest) error {
				if system := request.Messages[0].Text(); !strings.Contains(system, limits) {
					return fmt.Errorf("the %s prompt does not name the run's limits", strength)
				}
				return nil
			}
		}

		// 1 and 2. A strong run is capped at 100 turns. Four turns with nothing new count towards its 10, and a file written
		// starts the count again.
		strong := start("sam-strong", strongModel, sidecar.HarnessStrengthStrong, 0)
		first := userHstr3Rereads(t, "strong-read", "strong-plan", 5)
		strong.script.then(&userBot7Step{check: says(sidecar.HarnessStrengthStrong, userHstr3StrongLimits), calls: []*computetest.ScriptedToolCall{userParPlan(t, "strong-plan", "Tidy the notes")}})
		strong.script.then(first...)
		strong.script.then(&userBot7Step{after: last(first), calls: []*computetest.ScriptedToolCall{write("strong-write", "tidy.txt")}},
			&userBot7Step{after: "strong-write", text: "The notes are tidy."})
		meters := sam.limited(ctx, t, strong, tidy(strong, ""), sidecar.HarnessStopEnded, "")
		if text := meters[0].Text(); !strings.HasPrefix(text, "[sidecar] turn 1 of 100 | ") {
			t.Errorf("the strong run's first turn ends with %q", text)
		}
		if got, want := userHstr3Stalls(meters), append(userHstr3Counted(2, 4, 10), ""); !slices.Equal(got, want) {
			t.Errorf("the strong run's turns show %q without progress, want %q", got, want)
		}

		// 4. The weak run is capped at 1,000 turns, and twelve idle ones do not stop it.
		weak := start("sam-weak", weakModel, sidecar.HarnessStrengthWeak, 3)
		idle := userHstr3Rereads(t, "weak-read", "", 13)
		idle[0].check = says(sidecar.HarnessStrengthWeak, userHstr3WeakLimits)
		weak.script.then(idle...)
		weak.script.then(&userBot7Step{after: last(idle), calls: []*computetest.ScriptedToolCall{write("weak-write", "tidy.txt")}},
			&userBot7Step{after: "weak-write", text: "The notes are tidy."})
		meters = sam.limited(ctx, t, weak, tidy(weak, ""), sidecar.HarnessStopEnded, "")
		if text := meters[0].Text(); !strings.HasPrefix(text, "[sidecar] turn 1 of 1,000 | ") {
			t.Errorf("the weak run's first turn ends with %q", text)
		}
		if got, want := userHstr3Stalls(meters), append(userHstr3Counted(1, 12, userHstr3Stall), ""); !slices.Equal(got, want) {
			t.Errorf("the weak run's turns show %q without progress, want %q", got, want)
		}

		// Each stops at its own limit, which every turn before showed. The strong one goes on where Sam says so.
		stalled := userHstr3Rereads(t, "strong-stall", "", 11)
		strong.script.then(stalled...)
		strong.script.then(&userBot7Step{after: last(stalled), text: "I see it now."})
		meters = sam.limited(ctx, t, strong, tidy(strong, " again"), sidecar.HarnessStopEnded, "", userHstr3AtProgress(sidecar.HarnessFailureRetry))
		if got, want := userHstr3Stalls(meters), userHstr3Counted(1, 10, 10); !slices.Equal(got, want) {
			t.Errorf("the strong run stopped after %q, want %q", got, want)
		}
		stuck := userHstr3Rereads(t, "weak-stall", "", userHstr3Stall+1)
		weak.script.then(stuck...)
		meters = sam.limited(ctx, t, weak, tidy(weak, " again"), sidecar.HarnessStopNoProgress, userHstr3NoProgressReason, userHstr3AtProgress(""))
		if got, want := userHstr3Stalls(meters), userHstr3Counted(1, userHstr3Stall, userHstr3Stall); !slices.Equal(got, want) {
			t.Errorf("the weak run stopped after %q, want %q", got, want)
		}
		for _, run := range []*userHstrRun{strong, weak} {
			sam.checkCard(ctx, t, run)
		}
		sam.checkRecord(ctx, t, strong, "default", "")
		sam.checkRecord(ctx, t, weak, "measurement", userHstrDay)
		schedule.at(ctx, t, sam.World, userHstr3AfterProgress, sam.reread(weak))

		// 3. A run whose own budget is the smaller limit names that budget. One with no budget of its own names the cost stop,
		// which ends it once it is spent, and goes on where Sam says so.
		// It holds each call's worst case, $1.05 here, so it has to be more than that to send any.
		budgeted := start("sam-budgeted", strongModel, sidecar.HarnessStrengthStrong, 2)
		budgeted.script.then(&userBot7Step{calls: userHstr3Rereads(t, "budgeted-read", "", 1)[0].calls}, &userBot7Step{after: "budgeted-read-0", text: "The notes are tidy."})
		meters = sam.limited(ctx, t, budgeted, tidy(budgeted, ""), sidecar.HarnessStopEnded, "")
		if text := meters[0].Text(); !strings.Contains(text, " | budget left $1.99 (run) | ") || !strings.Contains(text, " | cost stop $3.00") {
			t.Errorf("a run with $2 to spend shows %q", text)
		}
		// No two of its calls are the same, so the loop guard has nothing to stop.
		costly := start("sam-costly", strongModel, sidecar.HarnessStrengthStrong, 0)
		after := ""
		for index := range 4 {
			id := fmt.Sprintf("costly-read-%d", index)
			if err := os.WriteFile(filepath.Join(costly.folder, id), []byte(id+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			costly.script.then(&userBot7Step{after: after, output: userHstr3Long, calls: []*computetest.ScriptedToolCall{userBot7Call(t, id, "read", map[string]any{"path": id})}})
			after = id
		}
		costly.script.then(&userBot7Step{after: after, calls: []*computetest.ScriptedToolCall{userBot7Call(t, "costly-more", "read", map[string]any{"path": userHstr3Notes, "limit": 200})}},
			&userBot7Step{after: "costly-more", text: "The notes are tidy."})
		meters = sam.limited(ctx, t, costly, tidy(costly, ""), sidecar.HarnessStopEnded, "", userHstr3AtCost(sidecar.HarnessFailureRetry))
		sam.checkCostStop(t, costly, meters)
		if text := meters[0].Text(); !strings.Contains(text, " | budget left $2.10 (cost stop) | ") {
			t.Errorf("a run $0.90 in shows %q", text)
		}

		// Its next prompt meets the stop again at its first turn, which ends the run where Sam leaves the question. The one
		// after goes on with a model of the laptop's, which costs nothing.
		costly.script.then(&userBot7Step{calls: []*computetest.ScriptedToolCall{userBot7Call(t, "costly-again", "read", map[string]any{"path": userHstr3Notes, "limit": 201})}})
		meters = sam.limited(ctx, t, costly, tidy(costly, " again"), sidecar.HarnessStopCost, userHstr3CostReason, userHstr3AtCost(""))
		if text := meters[0].Text(); !strings.Contains(text, " | budget left $0.00 (cost stop) | ") {
			t.Errorf("a run past its cost stop shows %q", text)
		}
		// the run before ended at its turn, so its last result is still the newest
		costly.script.then(&userBot7Step{after: "costly-again", calls: []*computetest.ScriptedToolCall{userBot7Call(t, "costly-last", "read", map[string]any{"path": userHstr3Notes, "limit": 202})}})
		local := sam.script(t, docs, "sam-costly on the laptop's own model")
		local.then(&userBot7Step{after: "costly-last", calls: []*computetest.ScriptedToolCall{userBot7Call(t, "local-read", "read", map[string]any{"path": userHstr3Notes, "limit": 203})}},
			&userBot7Step{after: "local-read", text: "The notes are tidy."})
		meters = sam.limited(ctx, t, costly, tidy(costly, " once more"), sidecar.HarnessStopEnded, "",
			userHstr3AtCost(sidecar.HarnessFailureAnotherModel), &userHstrChoice{reason: "Another model", value: docs})
		local.requireDone()
		if text := meters[len(meters)-1].Text(); !strings.Contains(text, " | local, no charge | ") {
			t.Errorf("the laptop's own model shows %q", text)
		}
		sam.checkRecord(ctx, t, costly, "default", "")
		schedule.at(ctx, t, sam.World, userHstr3AfterCost, sam.reread(costly))

		// A spec's own cap takes the place of the strength's, and a run with a deadline shows its clock beside it.
		var agent sidecar.HarnessAgent
		folder := sam.openedFolder(t, func() {
			agent = sam.desk.startAgent(ctx, &sidecar.HarnessAgentSpec{Name: "sam-short", Model: docs, MaxTurnCount: 40})
		})
		short := &userHstrRun{agent: agent, name: "sam-short", model: docs, strength: sidecar.HarnessStrengthStrong, folder: folder, script: sam.script(t, docs, "sam-short")}
		if err := os.WriteFile(filepath.Join(folder, userHstr3Notes), []byte("The green jar is empty.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		timed := userHstr3Rereads(t, "short-read", "", 1)
		short.script.then(timed...)
		short.script.then(&userBot7Step{after: last(timed), text: "The notes are tidy."})
		// the Harness may name the agent its own plan's next step, between the markers (35.8); nothing of it is from outside
		sam.desk.model.own = []string{"the plan"}
		meters = sam.limited(ctx, t, short, tidy(short, " within 30 minutes"), sidecar.HarnessStopEnded, "")
		if text, clock := meters[0].Text(), meters[0].Clock; !strings.HasPrefix(text, "[sidecar] turn 1 of 40 | ") || clock == nil || clock.Window != 30 ||
			!strings.Contains(text, fmt.Sprintf(" | %d of 30 min · first pass", clock.Used)) {
			t.Errorf("a run of 40 turns and 30 minutes shows %q", text)
		}
		short.script.then(&userBot7Step{calls: []*computetest.ScriptedToolCall{userParPlan(t, "short-plan", "Tidy the notes")}})
		after = "short-plan"
		for index := 2; index <= 40; index++ {
			id := fmt.Sprintf("short-write-%d", index)
			short.script.then(&userBot7Step{after: after, calls: []*computetest.ScriptedToolCall{write(id, id)}})
			after = id
		}
		meters = sam.limited(ctx, t, short, tidy(short, " and never stop"), sidecar.HarnessStopMaxTurns, "")
		if len(meters) != 40 {
			t.Fatalf("the run of 40 turns took %d", len(meters))
		}
		for index, meter := range meters {
			if text := meter.Text(); !strings.HasPrefix(text, fmt.Sprintf("[sidecar] turn %d of 40 | ", index+1)) {
				t.Errorf("turn %d of the run of 40 shows %q", index+1, text)
			}
		}
		sam.checkRecord(ctx, t, short, "default", "")

		checkUserBot7Money(ctx, t, sam.userBot7Dana, opening, account)
		closing.Screens().Showed("laptop", "the app's view of the runs", sam.desk.events.shown())
		closing.Screens().Says("laptop", "the app's view of the runs", "The notes are tidy.", userBot7ShownMeter(1, 100), userBot7ShownMeter(1, 1000), userBot7ShownMeter(40, 40),
			sidecar.HarnessStopNoProgress, sidecar.HarnessStopCost, sidecar.HarnessStopMaxTurns)
		closing.finish(ctx, t)
		schedule.finish(t)
	})
}

// Holds the first meters of a run with no other spend to what each turn cost: every one names the cost stop as the
// smallest limit until it is spent, and once Sam goes on the day's budget takes its place.
func (self *userHstrDana) checkCostStop(t testing.TB, run *userHstrRun, meters []*sidecar.HarnessTurnMeter) {
	t.Helper()
	_, usages, _ := run.script.read()
	if len(meters) != 5 || len(usages) != 6 {
		t.Fatalf("%s took %d turns and %d answers, want 5 and 6", run.name, len(meters), len(usages))
	}
	for index, meter := range meters {
		spent := self.cost(usages[:index+1])
		if meter.RunNanoUsd != spent || meter.BudgetLeft == nil {
			t.Fatalf("turn %d of %s shows %+v, and its calls cost %d nano-USD", index+1, run.name, meter, spent)
		}
		text, period := meter.Text(), meter.BudgetLeft.Period
		if index < 4 && (period != "cost stop" || meter.BudgetLeft.NanoUsd != userHstr3CostStop-min(userHstr3CostStop, spent) || !strings.Contains(text, " | cost stop $3.00")) {
			t.Errorf("turn %d of %s shows %q", index+1, run.name, text)
		}
		if index == 4 && (period != "day" || strings.Contains(text, "cost stop")) {
			t.Errorf("a run Sam let go on past its cost stop shows %q", text)
		}
	}
}

const (
	userHstr4AfterRuns = "after the runs at each effort"
)

// Words that ask a model for more thinking or another check, which §42.12 leaves to the provider's effort parameter.
var userHstr4Asks = []string{
	"think harder", "think hard", "think more", "think longer", "think step by step", "think carefully", "think deeply", "ultrathink",
	"be thorough", "thoroughly", "take care to", "take your time", "double-check", "double check", "check again", "check your work", "re-check your",
}

// Each request carries the effort of the name it was asked by: the person's own, else the bench's, else the catalog's.
func TestE2eUserHstr4(t *testing.T) {
	schedule := readUserBotSchedule(t, "HSTR-4", []string{"default"}, []string{userHstr4AfterRuns})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "HSTR-4", nil)
	closing.leaveOut("the case compares the seller's own usage, Dana's balance and ur compute spend to the nano-USD (checkUserBot7Money)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each run's signed calls on Dana's phone, their models and efforts (checkEfforts)", sidecartest.CaseCheckRecord)

	seller := userHstrSeller(userHstrQwenId)
	seller.MoreCatalogModel = func(row *protocol.InferCatalogModel) {
		// the catalog's default, which no measurement of the bench's replaces
		row.Efforts, row.DefaultEffort = []string{"low", "medium", "high"}, "medium"
	}
	args := &userHstrArgs{name: "dana-efforts", closing: closing, tee: seller,
		plan: []computetest.FakePlanModel{
			{Id: userHstrLunaId, Visible: true, ContextWindow: userHstrPlanWindow},
		},
		planEfforts: []string{"low", "medium", "high"},
		// a model that takes no effort: OpenAI's list says nothing of efforts, xAI's says each model's
		grokPlan: []computetest.FakePlanModel{{Id: userHstrPlainId, Visible: true, ContextWindow: userHstrPlanWindow}},
		planModels: []*sidecar.PlanModelStrength{{ModelId: userHstrLunaId, HarnessStrength: sidecar.HarnessStrengthStrong, Measured: true, MeasuredOn: userHstrDay,
			HarnessSettings: &sidecar.HarnessModelSettings{MeasuredOn: userHstrDay, Effort: sidecar.InferEffortHigh}}}}
	runUserHstr(t, args, func(ctx context.Context, t testing.TB, dana *userHstrDana) {
		account := dana.client(dana.network.Owner())
		opening, err := account.Balance(ctx)
		if err != nil {
			t.Fatal(err)
		}
		runs := []*userHstrRun{}
		for _, row := range []struct {
			name, asked, model, effort string
			// Whether the request says the effort at all. A company that lists a model with no effort takes no such parameter.
			silent bool
		}{
			// 1. The person's own words.
			{name: "dana-medium", asked: userHstrPlanName(userHstrLunaId, "medium"), model: userHstrPlanName(userHstrLunaId, "medium"), effort: "medium"},
			// 2. No effort in the name: the bench's.
			{name: "dana-swept", asked: sidecar.PlanIdChatGpt + "-" + userHstrLunaId, model: userHstrPlanName(userHstrLunaId, "high"), effort: "high"},
			// 3. Neither: the catalog's default, said in full.
			{name: "dana-default", asked: userTeeProvider + "-" + userHstrQwenId, model: userHstrTeeName(userHstrQwenId, "medium"), effort: "medium"},
			// A model whose only effort is off sends none.
			{name: "dana-off", asked: strings.TrimSuffix(teeWorldModel, "-off"), model: teeWorldModel, effort: "none"},
			{name: "dana-plain", asked: sidecar.PlanIdGrok + "-" + userHstrPlainId, model: sidecar.PlanIdGrok + "-" + userHstrPlainId + "-" + string(sidecar.InferEffortOff), silent: true},
		} {
			run := dana.start(t, map[string]any{"name": row.name, "model": row.asked}, row.model, sidecar.HarnessStrengthStrong)
			closing.Plant(closing.currentCapture(), "the prompt of "+row.name, run.prompt(1))
			dana.count(ctx, t, run)
			for index, request := range run.requests {
				if request.effort != row.effort || request.hasEffort == row.silent {
					t.Errorf("request %d of %s carries effort %q (%t), want %q", index+1, row.name, request.effort, request.hasEffort, row.effort)
				}
			}
			runs = append(runs, run)
		}

		// The record keeps each call's effort, and ur harness show prints it.
		for _, run := range runs {
			source, measuredOn := "default", ""
			if strings.HasPrefix(run.model, sidecar.PlanIdChatGpt+"-"+userHstrLunaId+"-") {
				source, measuredOn = "measurement", userHstrDay
			}
			dana.checkRecord(ctx, t, run, source, measuredOn)
			dana.checkEfforts(ctx, t, run)
		}
		schedule.at(ctx, t, dana.World, userHstr4AfterRuns, dana.reread(runs[1]))

		// The call that grades an answer against the file its task names carries the run's effort too.
		for index, request := range dana.graded(ctx, t, runs[1]) {
			if !request.hasEffort || request.effort != "high" {
				t.Errorf("request %d of %s's graded answer carries effort %q (%t), want high", index+1, runs[1].name, request.effort, request.hasEffort)
			}
		}

		// No request of any run asks for more thinking in words.
		sent := dana.requests(t)
		if len(sent) != 2*len(runs)+3 {
			t.Errorf("the sellers took %d requests, want %d", len(sent), 2*len(runs)+3)
		}
		for _, request := range sent {
			body := strings.ToLower(request.body)
			for _, ask := range userHstr4Asks {
				if place := strings.Index(body, ask); place != -1 {
					t.Errorf("a request to %s asks its model to %q: ...%s...", request.modelId, ask, body[max(0, place-120):min(len(body), place+120)])
				}
			}
		}

		checkUserBot7Money(ctx, t, dana.userBot7Dana, opening, account)
		closing.Screens().Showed("laptop", "the app's view of the runs", dana.desk.events.shown())
		closing.Screens().Says("laptop", "the app's view of the runs", userHstrAnswer, userBot7ShownMeter(1, 100))
		closing.finish(ctx, t)
		schedule.finish(t)
	})
}

// For a failure: the count of each kind of entry a device holds of a run. It names no content.
func (self *userHstrDana) held(ctx context.Context, record *sidecar.SidecarRecord, run *userHstrRun) map[string]int {
	counts, runId := map[string]int{}, run.agent.Run().Id()
	if err := record.Reader().Sync(ctx, self.vaultId); err != nil {
		counts[err.Error()]++
	}
	for _, entry := range record.Reader().Entries(self.vaultId) {
		of := "of another run"
		if bytes.Equal(entry.Header.Header.GetRunId(), runId[:]) {
			of = "of the run"
		}
		counts[fmt.Sprintf("%s %s", entry.Kind(), of)]++
	}
	return counts
}

// Holds every call the record keeps of a run to its model and effort, on Dana's phone and in ur harness show.
func (self *userHstrDana) checkEfforts(ctx context.Context, t testing.TB, run *userHstrRun) {
	t.Helper()
	name, err := sidecar.InferParseModelName(run.model, sidecar.DefaultInferSettings())
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	read := false
	defer func() {
		if !read {
			t.Logf("the phone read the calls %q of %s; it holds %v, and the laptop %v", kept, run.name, self.held(ctx, self.phoneRecord, run), self.held(ctx, self.desk.record, run))
			// a device's log goes to the privacy capture alone, so why the laptop dropped a call shows only here
			for _, line := range self.T3().Net().Capture().Bodies(sidecartest.PrivacyClassLog, "sidecar "+self.desk.device.Name) {
				if bytes.Contains(line, []byte("did not record")) {
					t.Logf("the laptop logged %.300s", line)
				}
			}
		}
	}()
	awaitPassiveVaultT3(t, ctx, "both calls of "+run.name+" in the person's record", func(ctx context.Context) (bool, error) {
		if err := flushCaseRecord(ctx, self.desk.record); err != nil {
			return false, err
		}
		view, err := self.phoneRecord.SessionReader().Open(ctx, self.vaultId, run.agent.Run().Id())
		if err != nil {
			return false, err
		}
		kept = nil
		for _, call := range view.Calls {
			if call.Body == nil {
				return false, errors.New("the phone does not hold a call's body yet")
			}
			kept = append(kept, call.Body.GetModel())
		}
		return len(run.requests) <= len(kept), nil
	})
	read = true
	if !slices.Equal(kept, []string{run.model, run.model}) {
		t.Errorf("the record says %s's calls ran on %q, want %s twice", run.name, kept, run.model)
	}
	id := run.agent.Run().Id().String()
	shown := self.desk.mustRun(ctx, "harness", "show", id)
	for index := range run.requests {
		if want := fmt.Sprintf("\ncall %d: %s, effort %s\n", index+1, run.model, name.Effort); !strings.Contains(shown, want) {
			t.Errorf("ur harness show %s has no line %q:\n%s", run.name, want, shown)
		}
		call := self.desk.mustRun(ctx, "harness", "show", id, fmt.Sprintf("--call=%d", index+1))
		if want := fmt.Sprintf("\n%s, effort %s\n", run.model, name.Effort); !strings.Contains(call, want) {
			t.Errorf("ur harness show --call=%d of %s has no line %q:\n%s", index+1, run.name, want, call)
		}
	}
}

const (
	// HSTR-5's three scripted models: one whose goodput peaks at medium, one that needs high, and one a teacher pack helps
	// only by adding cost.
	userHstr5Steady = "bench-steady"
	userHstr5Needy  = "bench-needy"
	userHstr5Taught = "bench-taught"

	userHstr5Cost     = 40_000_000
	userHstr5Useful   = 20_000_000
	userHstr5Pack     = `{"effort":"low","workflow":"Read the file before you answer.","examples":["Read the file.","Say what it holds."]}`
	userHstr5Shipped  = "after the bench's settings"
	userHstr5Settings = "settings measured " + userHstrDay + ": "
)

// What a scripted model makes of a task at one effort or with one switch: whether it passes, and what that takes beside
// a run of the usual cost and time.
type userHstr5Work struct {
	passes  func(task int) bool
	percent uint64
}

func userHstr5All(int) bool { return true }

// The bench of HSTR-5, whose rows carry the useful work of each passing run.
type userHstr5Bench struct {
	userModel10Bench
	// the efforts the calibration asked for, in order, and the requests of the full round
	swept    []string
	budgeted int
}

// One run of work on a task.
func (self *userHstr5Bench) work(request harnessbench.CalibrationRequest, work *userHstr5Work) harnessbench.CalibrationObservation {
	cost := userHstr5Cost * work.percent / 100
	passed := work.passes(slices.Index(self.stage.TaskIds(), request.TaskId))
	observation := harnessbench.CalibrationObservation{Request: request, SpentNanoUsd: cost, Run: self.run(request.TaskId, request.Limit, passed, cost)}
	elapsed := time.Minute * time.Duration(work.percent) / 100
	observation.Run.Elapsed = &elapsed
	if passed {
		observation.UsefulNanoUsd, observation.UsefulTime = userHstr5Useful, 30*time.Second
	}
	return observation
}

// Calibrates a model that does each effort's work as efforts says.
func (self *userHstr5Bench) calibrate(t testing.TB, model string, supported []string, efforts map[string]*userHstr5Work) *harnessbench.ModelCalibration {
	t.Helper()
	pins := userModel10Pins(model, "fp8")
	pins.Milestone = harnessbench.MilestoneM13b
	self.swept, self.budgeted = nil, 0
	calibrated, err := harnessbench.CalibrateModel(t.Context(), pins, harnessbench.StrengthStrong, supported, func(_ context.Context, request harnessbench.CalibrationRequest) (harnessbench.CalibrationObservation, error) {
		if request.BudgetCalibration {
			self.budgeted++
		} else {
			self.swept = append(self.swept, request.Effort)
		}
		return self.work(request, efforts[request.Effort]), nil
	})
	if err != nil {
		t.Fatalf("calibrate %s: %v", model, err)
	}
	return calibrated
}

// Tries a switch on the held-out tasks, which does off's work without it and on's with it.
func (self *userHstr5Bench) try(off, on func(round int) *userHstr5Work) harnessbench.SettingRunner {
	return func(_ context.Context, request harnessbench.SettingRequest) (harnessbench.CalibrationObservation, error) {
		if request.Enabled {
			return self.work(request.Trial, on(request.Round)), nil
		}
		return self.work(request.Trial, off(request.Round)), nil
	}
}

// Holds a report to its four figures side by side: goodput, success, the cost of a solved task and minutes.
func checkUserHstr5Report(t testing.TB, what string, report harnessbench.SettingReport, runs, passed int, percent uint64) {
	t.Helper()
	cost := userHstr5Cost * percent / 100
	success := float64(passed) / float64(runs)
	perSolve := float64(cost) * float64(runs) / float64(passed)
	goodput := success * userHstr5Useful / float64(cost) * success * 50 / float64(percent)
	minutes := float64(runs) * float64(percent) / 100
	near := func(got, want float64) bool { return math.Abs(got-want) <= 1e-9*math.Abs(want) }
	if report.Runs != runs || report.Passed != passed || !near(report.Success, success) || !near(report.Goodput, goodput) ||
		report.CostPerSolveNanoUsd == nil || !near(*report.CostPerSolveNanoUsd, perSolve) || !near(report.Minutes, minutes) {
		t.Errorf("%s reports %+v, want %d of %d runs, goodput %g, %g nano-USD a solved task and %g minutes", what, report, passed, runs, goodput, perSolve, minutes)
	}
}

// The bench measures each model's effort and switches, and only what raised goodput ships in the next signed policy.
func TestE2eUserHstr5(t *testing.T) {
	schedule := readUserBotSchedule(t, "HSTR-5", []string{"default"}, []string{userHstr5Shipped})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "HSTR-5", nil)
	closing.leaveOut("the case compares the seller's own usage, Dana's balance and ur compute spend to the nano-USD (checkUserBot7Money)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each run's signed calls on Dana's phone, their models and efforts (checkEfforts)", sidecartest.CaseCheckRecord)

	stage, err := harnessbench.StageTasks(harnessbench.StageArgs{Milestone: harnessbench.MilestoneM13b, Billing: harnessbench.BillingMetered, EnclaveProfile: true})
	if err != nil || stage.PartialPreflight() {
		t.Fatalf("stage the bench's tasks: %v", err)
	}
	bench := &userHstr5Bench{userModel10Bench: userModel10Bench{stage: stage}}
	count := len(stage.Tasks)
	third := (count + 2) / 3
	held := 3 * (count - third)
	// the first tasks of the sweep fail, one of every three tasks being in it
	fails := func(tasks int) func(int) bool { return func(task int) bool { return 3*tasks <= task } }
	levels := []string{"low", "medium", "high"}

	// 1. A third of the tasks at each effort. The first model's goodput peaks at medium, and high solves no more than the
	// margin's worth. The second loses a task of seventeen at medium, 6 points, for all its better goodput there.
	steady := bench.calibrate(t, userHstr5Steady, levels, map[string]*userHstr5Work{
		"low": {passes: fails(3), percent: 95}, "medium": {passes: userHstr5All, percent: 100}, "high": {passes: userHstr5All, percent: 180}})
	want := []string{}
	for _, level := range levels {
		want = append(want, slices.Repeat([]string{level}, third)...)
	}
	if steady.Effort != "medium" || !slices.Equal(bench.swept, want) || bench.budgeted != count || len(steady.Efforts) != 3 {
		t.Fatalf("the first model keeps %s after %v and a round of %d", steady.Effort, bench.swept, bench.budgeted)
	}
	checkUserHstr5Report(t, "the first model at low", steady.Efforts[0], third, third-3, 95)
	checkUserHstr5Report(t, "the first model at medium", steady.Efforts[1], third, third, 100)
	checkUserHstr5Report(t, "the first model at high", steady.Efforts[2], third, third, 180)
	if steady.Efforts[1].Goodput <= steady.Efforts[0].Goodput || steady.Efforts[1].Goodput <= steady.Efforts[2].Goodput {
		t.Errorf("the first model's goodput does not peak at medium: %+v", steady.Efforts)
	}
	needy := bench.calibrate(t, userHstr5Needy, levels, map[string]*userHstr5Work{
		"low": {passes: fails(4), percent: 60}, "medium": {passes: fails(1), percent: 70}, "high": {passes: userHstr5All, percent: 100}})
	if needy.Effort != "high" {
		t.Fatalf("the second model keeps %s: %+v", needy.Effort, needy.Efforts)
	}
	checkUserHstr5Report(t, "the second model at medium", needy.Efforts[1], third, third-1, 70)
	checkUserHstr5Report(t, "the second model at high", needy.Efforts[2], third, third, 100)
	if lost := 100 * (needy.Efforts[2].Success - needy.Efforts[1].Success); math.Round(lost) != 6 || needy.Efforts[1].Goodput <= needy.Efforts[2].Goodput {
		t.Errorf("the second model loses %.1f points at medium: %+v", lost, needy.Efforts)
	}
	// A model whose only effort is off goes straight to the full round.
	plain := bench.calibrate(t, teeWorldModelPart, []string{"off"}, map[string]*userHstr5Work{"off": {passes: userHstr5All, percent: 100}})
	if plain.Effort != "off" || len(plain.Efforts) != 0 || len(bench.swept) != 0 || bench.budgeted != count {
		t.Fatalf("a model with no reasoning was swept at %v and keeps %s", bench.swept, plain.Effort)
	}
	checkUserHstr5Report(t, "the full round of the model with no reasoning", plain.Budgets, count, count, 100)

	// 2. The pack solves one more run of the held-out tasks, a point, and costs a fifth more on each: it is not admitted.
	work := &userHstr5Work{passes: userHstr5All, percent: 100}
	taught := bench.calibrate(t, userHstr5Taught, levels, map[string]*userHstr5Work{"low": work, "medium": {passes: userHstr5All, percent: 140}, "high": {passes: userHstr5All, percent: 180}})
	if taught.Effort != "low" {
		t.Fatalf("the third model keeps %s: %+v", taught.Effort, taught.Efforts)
	}
	missed := func(round int) *userHstr5Work {
		return &userHstr5Work{passes: func(task int) bool { return round != 1 || task != 1 }, percent: 100}
	}
	pack, err := harnessbench.NewTeacherRelease("fixture", userModel10Harness, nil).Measure(t.Context(), taught, "teacher_pack",
		func(context.Context, harnessbench.TeacherRequest) (harnessbench.TeacherCandidate, error) {
			return harnessbench.TeacherCandidate{Content: userHstr5Pack, CostNanoUsd: userHstr5Cost}, nil
		}, func(ctx context.Context, request harnessbench.SettingRequest, content string) (harnessbench.CalibrationObservation, error) {
			if (content == userHstr5Pack) != request.Enabled {
				return harnessbench.CalibrationObservation{}, errors.New("the arms did not differ by the pack alone")
			}
			return bench.try(missed, func(int) *userHstr5Work { return &userHstr5Work{passes: userHstr5All, percent: 120} })(ctx, request)
		})
	if err != nil {
		t.Fatal(err)
	}
	checkUserHstr5Report(t, "the third model without the pack", pack.Decision.Off, held, held-1, 100)
	checkUserHstr5Report(t, "the third model with the pack", pack.Decision.On, held, held, 120)
	if gain := 100 * (pack.Decision.On.Success - pack.Decision.Off.Success); math.Round(gain) != 1 || pack.Decision.On.Goodput >= pack.Decision.Off.Goodput ||
		pack.Content != "" || pack.Decision.Enabled || !pack.Decision.Measured || pack.Decision.Reason != "no goodput gain" {
		t.Fatalf("the pack that gains %.1f points: %q, %+v", gain, pack.Content, pack.Decision)
	}

	// 3. Parse gates solve twice as many of the second model's held-out tasks for the same cost.
	half := func(int) *userHstr5Work {
		return &userHstr5Work{passes: func(task int) bool { return task%2 == 0 }, percent: 100}
	}
	all := func(int) *userHstr5Work { return work }
	gates, err := needy.MeasureSetting(t.Context(), "parse_gates", false, bench.try(half, all))
	if err != nil {
		t.Fatal(err)
	}
	checkUserHstr5Report(t, "the second model with parse gates", gates.On, held, held, 100)
	if !gates.Enabled || !gates.Measured || gates.GoodputLower <= 0 || gates.On.Goodput <= gates.Off.Goodput || gates.Reason != "higher goodput within the success margin" {
		t.Fatalf("the parse gates: %+v", gates)
	}
	// Parallel attempts and the mentor are reported the same way, and stay as they were however much they gain.
	for _, name := range []string{"parallel_attempts", "reviewer"} {
		for _, current := range []bool{false, true} {
			reported, err := needy.MeasureSetting(t.Context(), name, current, bench.try(half, all))
			if err != nil {
				t.Fatal(err)
			}
			checkUserHstr5Report(t, "the second model with "+name, reported.On, held, held, 100)
			if reported.Enabled != current || reported.Measured || reported.Reason != "reported only, separate decision" {
				t.Errorf("%s: %+v", name, reported)
			}
		}
	}

	seller := userHstrSeller(userHstr5Steady, userHstr5Needy, userHstr5Taught)
	seller.MoreCatalogModel = func(row *protocol.InferCatalogModel) { row.Efforts, row.DefaultEffort = levels, "low" }
	runUserHstr(t, &userHstrArgs{name: "dana-settings", closing: closing, tee: seller}, func(ctx context.Context, t testing.TB, dana *userHstrDana) {
		account := dana.client(dana.network.Owner())
		opening, err := account.Balance(ctx)
		if err != nil {
			t.Fatal(err)
		}
		alias := func(model string) string { return userTeeProvider + "-" + model }
		// until the bench's policy, each runs at the catalog's default
		before := dana.start(t, map[string]any{"name": "dana-before", "model": alias(userHstr5Needy)}, userHstrTeeName(userHstr5Needy, "low"), sidecar.HarnessStrengthStrong)
		dana.count(ctx, t, before)

		settings := map[string]*sidecar.HarnessModelSettings{
			userHstr5Steady: {MeasuredOn: userHstrDay, Effort: sidecar.InferEffort(steady.Effort)},
			userHstr5Needy:  {MeasuredOn: userHstrDay, Effort: sidecar.InferEffort(needy.Effort)},
			userHstr5Taught: {MeasuredOn: userHstrDay, Effort: sidecar.InferEffort(taught.Effort)},
		}
		if gates.Enabled {
			settings[userHstr5Needy].ParseGates = sidecar.HarnessSwitchOn
		}
		changes := []*sidecar.ComputePolicyModelChange{}
		for _, row := range dana.tee.policy.Policy.Provider(userTeeProvider).Models {
			if measured := settings[row.Model]; measured != nil {
				changes = append(changes, &sidecar.ComputePolicyModelChange{Provider: userTeeProvider, Model: row.Model, Family: "synthetic-" + row.Model,
					ProviderModelId: row.ProviderModelId, HarnessSettings: measured})
			}
		}
		build := sidecar.DefaultComputePolicyBuildSettings()
		build.TeeTransportSignable, build.SellerPolicySignable = true, true
		built, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Settings: build, Clock: dana.tee.clock}).Build(&sidecar.ComputePolicyBuildArgs{
			Previous: dana.tee.policy.Policy, Changes: &sidecar.ComputePolicyChangeSet{Models: changes}})
		if err != nil {
			t.Fatalf("build the bench's policy: %v", err)
		}
		dana.publish(ctx, t, built.Policy)

		for model, line := range map[string]string{userHstr5Steady: "effort: medium", userHstr5Needy: "effort: high, refuse edits that break a file: on", userHstr5Taught: "effort: low"} {
			name := userHstrTeeName(model, settings[model].Effort)
			printed := dana.desk.mustRun(ctx, "models", "show", name)
			if !strings.Contains(printed, userHstr5Settings+line+"\n") {
				t.Errorf("ur models show %s has no line %q:\n%s", name, userHstr5Settings+line, printed)
			}
			closing.Screens().Showed("laptop", "ur models show "+name, printed)
			listed := dana.catalog(t).Entries
			index := slices.IndexFunc(listed, func(entry *sidecar.InferModelsEntry) bool { return entry.Alias == alias(model) })
			if index == -1 || listed[index].Name != name || !reflect.DeepEqual(listed[index].HarnessSettings, settings[model]) || listed[index].Amplifiers != (sidecar.InferAmplifiers{}) {
				t.Errorf("the app's catalog does not list %s with the bench's settings %+v and no pack", name, settings[model])
			}
		}
		// the next runs take them, and an open one keeps its own
		dana.count(ctx, t, before)
		runs := []*userHstrRun{before}
		for _, model := range []string{userHstr5Steady, userHstr5Needy} {
			run := dana.start(t, map[string]any{"name": "dana-" + model, "model": alias(model)}, userHstrTeeName(model, settings[model].Effort), sidecar.HarnessStrengthStrong)
			closing.Plant(closing.currentCapture(), "the prompt of "+run.name, run.prompt(1))
			dana.count(ctx, t, run)
			dana.checkEfforts(ctx, t, run)
			runs = append(runs, run)
		}
		for _, run := range runs {
			name, err := sidecar.InferParseModelName(run.model, sidecar.DefaultInferSettings())
			if err != nil {
				t.Fatal(err)
			}
			for _, request := range run.requests {
				if request.effort != string(name.Effort) {
					t.Errorf("a request of %s carries effort %q, want %q", run.name, request.effort, name.Effort)
				}
			}
			dana.checkRecord(ctx, t, run, "default", "")
			shown := dana.desk.mustRun(ctx, "harness", "show", run.agent.Run().Id().String())
			if gated := strings.Contains(shown, "refuse edits that break a file: on"); gated != (run.name == "dana-"+userHstr5Needy) {
				t.Errorf("ur harness show says of %s's settings, parse gates %t:\n%s", run.name, gated, shown)
			}
		}
		schedule.at(ctx, t, dana.World, userHstr5Shipped, dana.reread(runs[2]))
		checkUserBot7Money(ctx, t, dana.userBot7Dana, opening, account)
		closing.Screens().Showed("laptop", "the app's view of the runs", dana.desk.events.shown())
		closing.Screens().Says("laptop", "the app's view of the runs", userHstrAnswer, userBot7ShownMeter(1, 100))
		closing.finish(ctx, t)
		schedule.finish(t)
	})
}

// The shared close of HSTR-6's and HSTR-7's cases, whose runs are on models the person pays for.
func newUserHstrPaidClose(t *testing.T, caseId, money string) *userParDeskClose {
	t.Helper()
	return newUserParDeskClose(t, caseId, "default", &userParDeskReads{
		Once:   "the models' script holds each turn to one request, and a turn left over fails the desk (withUserBot11Args)",
		Money:  "the paid models answer at a scripted charge no ledger books; " + money,
		Record: "the person's other device opens the signed runs and counts each one's calls by model (checkUserHstrSigned)",
		Screen: "each step reads its run as the app was told it: every call, refusal, attempt, consult and verdict",
	})
}

// The shared close of HSTR-10's cases at Dana's desk.
func newUserHstr10Close(t *testing.T) *userParDeskClose {
	t.Helper()
	return newUserParDeskClose(t, "HSTR-10", "default", &userParDeskReads{
		Once:   "the model's script holds each turn to one request, and a turn left over fails the desk (withUserParDesk)",
		Money:  "the model runs on Dana's own machines and the world has no broker, so nothing can be charged",
		Record: "Dana's other device opens the signed runs: it rebuilds every request of a night, and finds a reported token in none",
		Screen: "each step reads the problems in Left open, on the program's page, in the run's result and in ur",
	})
}

// Has the person's other device read the file.
func readUserHstrFile(ctx context.Context, t testing.TB, desk *userParDesk, repoId sidecar.Id, path string) {
	t.Helper()
	held := desk.read(ctx, t, repoId, path)
	if held.info == nil {
		t.Fatalf("the person's other device reads no %s", path)
	}
	desk.closing.Screens().Showed("second device", path, held.body)
}

// Has the person's other device read the file, and under chaos read it again across an outage of its store.
func outageUserHstrFile(ctx context.Context, t testing.TB, desk *userParDesk, repoId sidecar.Id, path string) {
	t.Helper()
	readUserHstrFile(ctx, t, desk, repoId, path)
	desk.outage(ctx, t, repoId, path)
}

// Dana has a weak and a strong model mend one repo in her enclave. Each switch starts from its model's strength, the one
// check of finished work holds for both, and the policy turns a gate on for the weak model alone.
func TestE2eUserHstr6(t *testing.T) {
	withUserBot11Args(t, &userBot11Args{Case: "HSTR-6", Who: "dana", Variant: "default", Build: true, Policy: userHstr6Policy, Close: newUserHstrPaidClose(t, "HSTR-6", "the case is about what the Harness does with each answer")},
		func(ctx context.Context, t testing.TB, dana *userBot11Desk) {
			desk := newUserHstr6Desk(ctx, t, dana)
			desk.testLean(ctx, t)
			desk.reset(t)
			dana.desk.outage(ctx, t, desk.repoId, "sum.go")
			desk.testGuided(ctx, t)
			desk.reset(t)
			desk.testGateOn(ctx, t)
			desk.reset(t)
			on, off := sidecar.HarnessSwitchOn, sidecar.HarnessSwitchOff
			desk.testNeverPasses(ctx, t, "dana-lean-stuck", userHstr6Lean, &sidecar.HarnessModelSettings{MeasuredOn: userHstr6Day, TypedTools: on,
				StepChecks: on, FreshRetries: on, ParseGates: on, CommandSyntax: on, FreshSessions: on, RefuseLater: on})
			desk.reset(t)
			desk.testNeverPasses(ctx, t, "dana-guided-stuck", userHstr6Guided, &sidecar.HarnessModelSettings{MeasuredOn: userHstr6Day,
				StepChecks: off, FreshRetries: off, ParseGates: off, CommandSyntax: off, FreshSessions: off, RefuseLater: off}, desk.plan(t))
		})
}

// Also: a long run of the weak model keeps one session, compacted when it fills, until the policy turns rotation on.
func TestE2eUserHstr6LongRun(t *testing.T) {
	withUserBot11Args(t, &userBot11Args{Case: "HSTR-6", Who: "dana", Variant: "default", Policy: userHstr6Policy, Close: newUserHstrPaidClose(t, "HSTR-6", "the case is about what the Harness does with each answer")},
		func(ctx context.Context, t testing.TB, dana *userBot11Desk) {
			repoId := dana.desk.laptop.source(ctx, t, map[string]string{"crates.md": dana.canary("Every crate is counted twice") + "\n"})
			disturbed := dana.desk.losePush(t)
			testUserHstr6Long(ctx, t, dana)
			disturbed()
			readUserHstrFile(ctx, t, dana.desk, repoId, "crates.md")
		})
}

// Sam's paired mentor checks her cheap model's finished work once, helps it when it is stuck, and reviews its steps only
// once the policy says so.
func TestE2eUserHstr7(t *testing.T) {
	withUserBot11Args(t, &userBot11Args{Case: "HSTR-7", Who: "sam", Variant: "default", Policy: userHstr7Policy, Close: newUserHstrPaidClose(t, "HSTR-7", "the case reads what the run's meter says the mentor charged (userHstr7Desk.testStuck)")},
		func(ctx context.Context, t testing.TB, sam *userBot11Desk) {
			desk := newUserHstr7Desk(sam)
			repoId := sam.desk.laptop.source(ctx, t, map[string]string{"orchards.md": sam.canary("Three orchards were picked") + "\n"})
			desk.testAlone(ctx, t)
			desk.testOneCheck(ctx, t)
			outageUserHstrFile(ctx, t, sam.desk, repoId, "orchards.md")
			desk.testStuck(ctx, t)
			desk.testStepReviews(ctx, t)
		})
}

// Also: a later item that changes the first pass's own work gets a second look where the cap has one left.
func TestE2eUserHstr7Later(t *testing.T) {
	withUserBot11Args(t, &userBot11Args{Case: "HSTR-7", Who: "sam", Variant: "default", Policy: userHstr7Policy, Close: newUserHstrPaidClose(t, "HSTR-7", "the case reads what the run's meter says the mentor charged (userHstr7Desk.testStuck)")},
		func(ctx context.Context, t testing.TB, sam *userBot11Desk) {
			repoId := sam.desk.laptop.source(ctx, t, map[string]string{"orchards.md": sam.canary("Two orchards were picked") + "\n"})
			disturbed := sam.desk.losePush(t)
			newUserHstr7Desk(sam).testLater(ctx, t)
			disturbed()
			readUserHstrFile(ctx, t, sam.desk, repoId, "orchards.md")
		})
}

// Dana gives one plan of five steps to a weak and to a strong model on her enclave of four cores. The weak one orders and
// hands out its work itself and the host only holds it back, and the strong one's steps start slow ones first.
func TestE2eUserHstr8(t *testing.T) {
	const gib = int64(1024 * 1024 * 1024)
	qualification := readDueCapacityQualification(t, "HSTR-8")
	// the bench needs nothing of Dana's devices, so it reports even where her runs fail
	report := measureUserHstr8Helpers(t)
	t.Logf("optional-helper tasks: with helpers %+v", report.Optional)
	t.Logf("optional-helper tasks: with one agent %+v", report.Alone)
	closing := newDueCaseClose(t, "HSTR-8")
	shell := userHstr8Shell(t)
	build := defaultDueHostSettings("build1")
	build.Physical, build.Logical = userHstr8Cores, userHstr8Cores
	settings := defaultDueHostWorldSettings("dana-hstr8")
	settings.Closing = closing
	settings.Hosts = append(settings.Hosts, build)
	settings.ContextWindow, settings.Models = 1024*1024, userHstr8Models()
	settings.Configure = func(host string, settings *sidecar.SidecarSettings) {
		if host == build.Name {
			if err := settings.Harness.SetContainerForTest(shell); err != nil {
				t.Fatal(err)
			}
		}
	}
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		laptop, build1 := world.hosts["laptop"], world.hosts["build1"]
		shell.measuredBy(build1.host, func(line string) dueShellUse {
			if strings.Contains(line, "cd config") {
				return dueShellUse{Memory: 2 * gib, Cores: 3}
			}
			return dueShellUse{Memory: gib, Cores: 1}
		})
		desk := laptop.openDesk(ctx, t, "hstr8")
		app := newDueDeskView(t, "laptop", desk)
		app.registerKey(t)
		desk.skipReview(ctx, t)
		world.links.join(t, laptop.device.Sidecar())
		world.links.join(t, build1.device.Sidecar())
		app.manage(t, build1)
		userHstr8Rows(ctx, t, openUserHstr8App(ctx, t, world, laptop, desk), laptop, build1)
		// ur harness deadline knows the agents of its own daemon
		cores := &userHstr8Desk{world: world, build1: build1, app: app, terminal: build1.openDesk(ctx, t, "hstr8-build1"), shell: shell}

		testUserHstr8Weak(ctx, t, cores, qualification)
		if order := strings.Join(cores.order(ctx, t, userHstr8Strong, "hstr8-guided"), " "); order != "2 3 1" {
			t.Errorf("the strong run's steps started in the order %s, want the slow ones first", order)
		}
		if order := strings.Join(cores.order(ctx, t, userHstr8Weak, "hstr8-lean"), " "); order != "1 2 3" {
			t.Errorf("the weak run's steps started in the order %s, want its plan's", order)
		}
		checkUserHstr8Delegation(t, build1.model)
		if build1.model.Remaining() != 0 {
			t.Fatalf("%d of build1's scripted answers were never asked for", build1.model.Remaining())
		}
		app.says(t, closing, userHstr8Released, "The docs are written.", "Every step is done.")
		world.finish(ctx, t)
	})
	qualification.completed = true
}

// A weak model's later step starts beside the first pass until the pass is overdue, and then waits for its delivery.
func TestE2eUserHstr9(t *testing.T) {
	closing := newCaseClose(t, "HSTR-9", nil)
	closing.leaveOut("the case holds each request to its scripted answer, one for one, and the first pass to one delivery", sidecartest.CaseCheckOnce)
	closing.leaveOut("Sam's phone opens the signed run and reads the first pass's delivery in it (dueStack.recorded)", sidecartest.CaseCheckRecord)
	executable := dueTerminal(t)
	withDueOptions(t, &dueOptions{Models: userHstr9Models(), Close: closing}, func(t testing.TB, ctx context.Context, stack *dueStack) {
		desktop, closeDesktop := stack.desktop(ctx, t, executable)
		defer closeDesktop()
		stack.clock.advanceTo(t, stack.start)
		testUserHstr9Default(ctx, t, stack, desktop)
		testUserHstr9Stern(ctx, t, stack, desktop)
		testUserHstr9NoDeadline(ctx, t, stack, desktop)
		closing.transferLedger(stack.network.T3Network).DrawsAtLeast(sidecar.QuotaMeterEvs+" "+stack.network.Name, stack.network.Name, 1)
	})
}

// Dana's nightly program reports that its enclave has no go. She sees one problem over two nights, fixes the image and
// closes it.
func TestE2eUserHstr10(t *testing.T) {
	closing := newUserHstr10Close(t)
	container, clock := newUserParContainer(t), newDueClock()
	if err := os.Remove(filepath.Join(container.bin, "go")); err != nil {
		t.Fatal(err)
	}
	withUserParDesk(t, "HSTR-10", &userParDeskArgs{Who: "dana", Build: container, Close: closing,
		Models: []*sidecar.InferManifestModel{userParDeskModel(userHstr10Model, sidecar.HarnessStrengthStrong)},
		Device: func(settings *sidecar.SidecarSettings) {
			if settings.Program == nil {
				settings.Program = sidecar.DefaultProgramSettings()
			}
			// the schedule alone moves
			settings.Program.SetScheduleClockForTest(clock)
			// a night's run ends within a second, and its end is on the program's page with its next status
			settings.Skill.StatusMinInterval = time.Second
		}}, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		testUserHstr10Nights(ctx, t, desk, container, clock)
	})
}

// Also: a run's sixth report is refused, and a report that names a token shows the redactor's marker in its place.
func TestE2eUserHstr10Limits(t *testing.T) {
	withUserParDesk(t, "HSTR-10", &userParDeskArgs{Who: "dana", Close: newUserHstr10Close(t),
		Models: []*sidecar.InferManifestModel{userParDeskModel(userHstr10Model, sidecar.HarnessStrengthStrong)}},
		func(ctx context.Context, t testing.TB, desk *userParDesk) {
			repoId := desk.laptop.source(ctx, t, map[string]string{"services.md": desk.canary("Five services run in the workshop") + "\n"})
			disturbed := desk.losePush(t)
			testUserHstr10Limits(ctx, t, desk)
			disturbed()
			readUserHstrFile(ctx, t, desk, repoId, "services.md")
		})
}
