//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PICK-17: the picker away from the app it was built for. ur.io's tab is one more of Dana's devices, whose page Worker's
// host answers here in the JSON the key origin's frame passes, as MODEL-3's browser case runs it. Neither the WebAssembly
// build nor a screen of ur.io's is in this test. The world is user_pick_fixture_test.go's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// what ur.io says of a local model
	userPickNotInTab = "Runs on your computers, not in a browser tab"
	// what the picker says of a combination that finished none of a type's tasks
	userPickCantResearch = "Can't do research"
)

// Dana's tab at ur.io: a device of hers that runs no model of its own, and the page Worker's host on it.
type userPickTab struct {
	*userPickSeat
	page *userModelPage
}

// The picker on a page of the device's. The test's end closes its host.
func (self *userPickWorld) openTab(t testing.TB, ctx context.Context, closing *caseClose, name string, device *userPlanDevice) *userPickTab {
	t.Helper()
	tab := &userPickTab{userPickSeat: &userPickSeat{name: name, world: self, closing: closing, device: device}, page: openUserModelPage(ctx, t, device.Sidecar())}
	t.Cleanup(tab.page.host.Close)
	return tab
}

// The picker ur.io shows for task.
func (self *userPickTab) shown(t testing.TB, ctx context.Context, task sidecar.PickerTask, all bool) *sidecar.InferPicker {
	t.Helper()
	view := &sidecar.InferPicker{}
	self.page.ask(ctx, t, view, sidecar.HarnessPageOpModels, map[string]any{"task": task, "all": all})
	return view
}

// One tap on a row of ur.io's, and what the page Worker answers.
func (self *userPickTab) tap(t testing.TB, ctx context.Context, task sidecar.PickerTask, combination string) *userModelPageReply {
	t.Helper()
	return self.page.request(ctx, t, sidecar.HarnessPageOpPick, map[string]any{"task": task, "combination": combination})
}

// Sends the tab's agent text with a canary in it, which must end in answer.
func (self *userPickTab) says(t testing.TB, ctx context.Context, agent *sidecar.HarnessPageAgentView, text, answer string) {
	t.Helper()
	text += " " + self.world.T3().Net().Capture().CanaryText(userPickQuestion)
	self.page.chat.agent = agent.Agent
	self.page.ask(ctx, t, nil, sidecar.HarnessPageOpPrompt, map[string]any{"agent": agent.Agent, "text": text})
	for !strings.Contains(self.page.chat.await(ctx, t, sidecar.HarnessEventMessageEnd).line, answer) {
	}
	if settled := self.page.chat.await(ctx, t, sidecar.HarnessEventAgentSettled); settled.StopReason != sidecar.HarnessStopEnded {
		t.Fatalf("the tab's turn: %s", settled.line)
	}
	self.closing.Screens().Showed(self.name, agent.Name, text+"\n"+answer)
	self.closing.Screens().Says(self.name, agent.Name, answer)
}

// Everything a picker lists that runs away from the device, in its order, in the words a person reads. An open session's
// id is the offer to the device that reads it (attachedChoicesWithDefault), so its name stands for it.
func userPickElsewhere(view *sidecar.InferPicker) []string {
	lines := []string{view.Title, view.Baseline}
	for _, row := range view.Rows {
		if row.Local {
			continue
		}
		id := row.Id
		if row.Group == userFlHarnessGroup {
			id = "a session"
		}
		lines = append(lines, strings.Join([]string{row.Group, id, row.Name, row.Price, row.Privacy, row.Tag.Display, row.Tag.Status, row.Tag.Detail, row.Disabled}, " · "))
	}
	return lines
}

// Holds ur.io's picker of every type to desktop's: the same groups, rows and tags of whatever runs elsewhere, and the
// desktop's local models under Show all alone, with their tags, as ones her computers run.
func (self *userPickTab) checkAgainst(t testing.TB, ctx context.Context, desktop *userPickSeat, when string) {
	t.Helper()
	for _, task := range sidecar.PickerTasks() {
		for _, all := range []bool{false, true} {
			where := "ur.io's " + task.Label() + " " + when
			view, want := self.shown(t, ctx, task, all), desktop.picker(t, task, all)
			if got, want := userPickElsewhere(view), userPickElsewhere(want); !slices.Equal(got, want) {
				t.Errorf("%s, all %t, lists\n%s\nand the desktop\n%s", where, all, strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			for _, row := range want.Rows {
				other := view.Entry(row.Id)
				if !row.Local {
					continue
				}
				if !all {
					// a pick stays listed on every device
					if (other != nil) != (row.Id == view.Pick) {
						t.Errorf("%s has %s before Show all as %+v", where, row.Id, other)
					}
					continue
				}
				// what can't do the type says so on both
				disabled := userPickNotInTab
				if row.Tag.Disabled {
					disabled = row.Tag.Status
				}
				if other == nil || other.Own || other.Group != row.Group || other.Price != row.Price || other.Disabled != disabled ||
					other.Tag.Display != row.Tag.Display || other.Tag.Status != row.Tag.Status {
					t.Errorf("%s has %s as %+v, want it disabled %q with the desktop's tag %+v", where, row.Id, other, disabled, row.Tag)
				}
			}
		}
	}
}

// ur.io, a program's settings and an agent's own list all show the picker Dana's desktop shows, with its tags, and her
// picks are one set. Only she pairs a mentor.
func TestE2eUserPick17(t *testing.T) {
	const (
		desktopName = "dana-studio"
		session     = userFlClaudeName + desktopName
		nightly     = "nightly-tests"
		paired      = userPickQwen + userPickMentor + userPickQwenBig
		ask         = "Have a helper count the crates."
		brief       = "Count the crates in the cellar note."
		helped      = "The helper counted nine crates."
	)
	// a figure of the spec's own for the program's model
	replaceUserPickFigures(t, sidecar.PickerHardBug, userPickFigure{combination: userPickQwenBig, successPct: 52, ratio: 1.65, minutes: 1})
	qualification := readUserPlanQualification(t, "PICK-17", 2, "hosted", "node")
	closing := newCaseClose(t, "PICK-17", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	openUserFlHarnessPaths(t)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		// her build's own models say whose they are, as its projections do: a model of no known family is no independent
		// reviewer (§49.9)
		manifest, err := sidecar.InferReleaseManifest(sidecar.DefaultInferSettings())
		if err != nil {
			t.Fatal(err)
		}
		for _, model := range manifest.Models {
			model.Family = "gemma"
		}
		sidecar.UseInferReleaseManifestForTest(t, manifest)
		world.adjust = func(name string, settings *sidecar.SidecarSettings) {
			// the third device is the page Worker of her tab
			if strings.HasSuffix(name, "-2") {
				settings.Infer.BrowserTab = true
			}
		}
		dana := world.enrollAlone(t, ctx, "dana-surfaces", 3, nil)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[0], userPickPhone)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[1], userPickDesktop)
		tab := world.openTab(t, ctx, closing, "dana's tab at ur.io", dana.devices[2])
		unspent := world.watchBalance(t, ctx, desktop.device)
		claude := world.attach(t, ctx, phone, desktop, "dana-phone", desktopName).open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
		remote := []string{userPickQwen, userPickQwenBig, userPickEngy, directFixtureModel}
		for _, seat := range []*userPickSeat{phone, desktop} {
			seat.awaitRows(t, ctx, remote...)
			seat.awaitSessions(t, ctx, "while Claude Code is open", map[string]string{session: ""})
		}
		awaitUserHelp(t, ctx, "ur.io's models and Dana's open session", func() bool {
			view := tab.shown(t, ctx, sidecar.PickerChat, false)
			return !slices.ContainsFunc(remote, func(id string) bool { return view.Entry(id) == nil }) &&
				maps.Equal(userFlHarnessRows(view), map[string]string{session: ""})
		})
		qualification.at(t, ctx, world.userPlanWorld, 0, desktop.device)

		// Step 1, and the last line: the tab's groups and tags are the desktop's, its session untagged in each, and what the
		// desktop runs itself is under Show all. No tab runs a model of its own in this version (CO-145).
		tab.checkAgainst(t, ctx, desktop, "at first")
		for _, task := range sidecar.PickerTasks() {
			view := tab.shown(t, ctx, task, true)
			checkUserPickRows(t, "ur.io's "+task.Label(), view)
			ids := userPickGroup(view, userFlHarnessGroup)
			if len(ids) != 1 || view.Entry(ids[0]).Tag.Display != "" {
				t.Errorf("ur.io's %s lists the open sessions %v", task.Label(), ids)
			}
		}
		files := tab.shown(t, ctx, sidecar.PickerFiles, true)
		if row := files.Entry(userPickGemma26b); row == nil || row.Group != userPickOnDevice || row.Disabled != userPickNotInTab || row.Tag.Display != "35×"+userPickProjected {
			t.Errorf("ur.io's Files and data has the desktop's own model as %+v", row)
		}
		tab.show(t, "Files and data", files)
		closing.Screens().Says(tab.name, "Files and data", "Recommended for Files and data", userPickNotInTab, "35×"+userPickProjected, "20×"+userPickProjected, userPickInTee, userPickSeen)

		// Holds: a pick in the tab is every device's, and theirs the tab's. What the tab can't run it doesn't swap for
		// another model, and what a provider's row discloses is read in an app.
		settle := func(what string, want map[string]string) {
			t.Helper()
			for _, seat := range []*userPickSeat{phone, desktop} {
				seat.awaitSettings(t, ctx, what, func(settings *sidecar.InferModelsSettings) bool { return maps.Equal(settings.Picks, want) })
			}
			awaitUserHelp(t, ctx, what+" at ur.io", func() bool {
				return !slices.ContainsFunc(sidecar.PickerTasks(), func(task sidecar.PickerTask) bool {
					return tab.shown(t, ctx, task, false).Pick != want[string(task)]
				})
			})
		}
		picks := map[string]string{string(sidecar.PickerFiles): userPickQwen}
		if reply := tab.tap(t, ctx, sidecar.PickerFiles, userPickQwen); !reply.Ok {
			t.Fatalf("ur.io refused Dana's pick: %+v", reply)
		}
		settle("the tab's pick", picks)
		if row := tab.shown(t, ctx, sidecar.PickerChat, false).Entry(userPickEngy); row == nil || !row.Acknowledge {
			t.Errorf("ur.io's Chat has engy's model as %+v", row)
		}
		for combination, code := range map[string]string{userPickEngy: "invalid", userPickGemma26b: "unavailable", "chutes-nothing-high": "unavailable"} {
			if reply := tab.tap(t, ctx, sidecar.PickerChat, combination); reply.Ok || reply.Code != code {
				t.Errorf("ur.io answered the pick of %s with %+v, want %s", combination, reply, code)
			}
		}
		world.answer(t, userPickQwen, "The note lists nine crates.")
		counter := &sidecar.HarnessPageAgentView{}
		tab.page.ask(ctx, t, counter, sidecar.HarnessPageOpAgent, map[string]any{"name": "web-files", "task": sidecar.PickerFiles})
		if counter.Model != userPickQwen || !counter.Created {
			t.Errorf("the tab's agent for Files and data runs %+v", counter)
		}
		tab.says(t, ctx, counter, "How many crates does the note list?", "The note lists nine crates.")
		tab.flush(t, ctx)
		if err := desktop.pick(sidecar.PickerOps, desktop.picker(t, sidecar.PickerOps, false).Entry(userPickGemma26b)); err != nil {
			t.Fatalf("pick the desktop's own model for Operations: %v", err)
		}
		picks[string(sidecar.PickerOps)] = userPickGemma26b
		settle("the desktop's pick", picks)
		if row := tab.shown(t, ctx, sidecar.PickerOps, false).Entry(userPickGemma26b); row == nil || row.Disabled != userPickNotInTab {
			t.Errorf("ur.io shows the pick it can't run as %+v", row)
		}
		if reply := tab.page.request(ctx, t, sidecar.HarnessPageOpAgent, map[string]any{"name": "web-ops", "task": sidecar.PickerOps}); reply.Ok || reply.Code != "unavailable" {
			t.Errorf("the tab opened an agent on a model it can't run: %+v", reply)
		}

		// Holds: the tab's tags follow the policy its own Worker verified.
		if row := tab.shown(t, ctx, sidecar.PickerResearch, false).Entry(userPickQwen); row == nil || row.Tag.Display != "8.7×"+userPickProjected {
			t.Errorf("ur.io's Research has %s as %+v", userPickQwen, row)
		}
		world.measureNoPass(t, ctx, sidecar.PickerResearch, userPickQwen, tab.device, desktop.device)
		awaitUserHelp(t, ctx, "the measured row to leave ur.io's Research", func() bool {
			return tab.shown(t, ctx, sidecar.PickerResearch, false).Entry(userPickQwen) == nil && desktop.picker(t, sidecar.PickerResearch, false).Entry(userPickQwen) == nil
		})
		if row := tab.shown(t, ctx, sidecar.PickerResearch, true).Entry(userPickQwen); row == nil || row.Disabled != userPickCantResearch || row.Tag.Measured != userPickMeasuredDate {
			t.Errorf("ur.io's Research has the measured row as %+v", row)
		}
		tab.checkAgainst(t, ctx, desktop, "once Research was measured")

		// Step 2: nightly-tests' settings, and its page's line of what it runs, which the app puts together from the
		// program's own pick and the row of that type.
		cli := desktop.consoleTerminal(t, ctx)
		program := desktop.keepProgram(t, ctx, cli, nightly, sidecar.PickerChat, userPickQwen)
		before := program.page(t).Pick
		if before == nil || before.Id != userPickQwen || before.Task != string(sidecar.PickerChat) {
			t.Fatalf("the settings of %s show %+v", nightly, before)
		}
		if err := program.app.Programs().SetPick(program.id.String(), before.Version.String(), string(sidecar.PickerHardBug), userPickQwenBig, false); err != nil {
			t.Fatalf("set what %s runs: %v", nightly, err)
		}
		after := program.page(t).Pick
		if after == nil || after.Id != userPickQwenBig || after.Task != string(sidecar.PickerHardBug) {
			t.Fatalf("the settings of %s show %+v", nightly, after)
		}
		row := desktop.picker(t, sidecar.PickerTask(after.Task), true).Entry(after.Id)
		line := strings.Join([]string{sidecar.PickerTask(after.Task).Label(), row.Name, row.Tag.Display}, " · ")
		closing.Screens().Showed(desktop.name, nightly, line)
		closing.Screens().Says(desktop.name, nightly, "Hard bugs · "+userPickQwenBig+" · 1.6×"+userPickProjected)
		settle("the picks beside the program's own", picks)
		// the terminal's list is the same one, the open session in it untagged too
		listed := &sidecar.InferPicker{}
		output := cli.planRun(t, ctx, "models", "--task="+string(sidecar.PickerHardBug), "--json")
		if err := json.Unmarshal([]byte(output), listed); err != nil {
			t.Fatalf("ur models --json: %v\n%s", err, output)
		}
		if got, want := userPickElsewhere(listed), userPickElsewhere(desktop.picker(t, sidecar.PickerHardBug, false)); !slices.Equal(got, want) {
			t.Errorf("ur models lists\n%s\nand the desktop\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if sessions := userFlHarnessRows(listed); !maps.Equal(sessions, map[string]string{session: ""}) {
			t.Errorf("ur models lists the open sessions %v", sessions)
		}

		// Step 4: what Dana's agent reads is the desktop's list as data, its own model first, and the session's name marked.
		lead := desktop.toolAgent(t, ctx, "desk-lead", sidecar.PickerFiles, userPickQwen, "models_list", sidecar.AgentToolWorkPlan, "agent_launch", "agent_wait")
		models, sessions := desktop.listedModels(t, ctx, lead, userPickQwen), 0
		if first := models[0]; first.Name != userPickGemma26b || !first.Local || !first.Free {
			t.Errorf("models_list starts with %+v", first)
		}
		// the fence around the whole answer breaks the markers inside it
		marker := strings.ReplaceAll(sidecar.HarnessUntrustedBegin, " ", "_")
		for index, model := range models {
			if model.Session != "" {
				sessions++
				if !strings.HasPrefix(model.Name, marker) || !strings.HasPrefix(model.Session, marker) ||
					!strings.Contains(model.Session, desktopName) || model.Local || model.Free || len(model.Tags) != 0 {
					t.Errorf("models_list has the open session as %+v", model)
				}
				continue
			}
			if model.Local != model.Free || model.Local && 0 < index && !models[index-1].Local {
				t.Errorf("models_list has %s at %d, local %t, free %t", model.Name, index, model.Local, model.Free)
			}
			for _, task := range sidecar.PickerTasks() {
				row, tag := desktop.picker(t, task, true).Entry(model.Name), model.Tags[task]
				if row == nil || tag.Display != row.Tag.Display || tag.Status != row.Tag.Status || tag.Projected != row.Tag.Projected || tag.Measured != row.Tag.Measured {
					t.Errorf("models_list has %s on %s as %+v, want the picker's %+v", model.Name, task, tag, row)
				}
			}
		}
		if sessions != 1 {
			t.Errorf("models_list has %d open sessions", sessions)
		}

		// Its launch that names a mentor is refused, and the one of the model alone runs.
		launch := func(model string) string {
			arguments, err := json.Marshal(map[string]any{"name": "counter", "model": model, "instructions": brief})
			if err != nil {
				t.Fatal(err)
			}
			return string(arguments)
		}
		// a strong model files what it understood before it starts anything (§35.6)
		plan := userParPlan(t, "plan-helper", ask)
		if err := world.chutes.Script(
			userPickCallTurn(&computetest.ScriptedMatch{Model: userPickQwen, UserText: ask}, plan.Id, plan.Name, plan.Arguments),
			userPickCallTurn(&computetest.ScriptedMatch{Model: userPickQwen, AfterToolCallId: plan.Id}, "launch-pair", "agent_launch", launch(paired)),
			userPickCallTurn(&computetest.ScriptedMatch{Model: userPickQwen, AfterToolCallId: "launch-pair"}, "launch-alone", "agent_launch", launch(userPickQwen)),
			userPickCallTurn(&computetest.ScriptedMatch{Model: userPickQwen, AfterToolCallId: "launch-alone"}, "wait-counter", "agent_wait", `{"agent":"counter"}`),
			userPickSaidTurn(&computetest.ScriptedMatch{Model: userPickQwen, AfterUserText: brief}, "Nine crates."),
			userPickSaidTurn(&computetest.ScriptedMatch{Model: userPickQwen, AfterToolCallId: "wait-counter"}, helped),
		); err != nil {
			t.Fatal(err)
		}
		// a child's answer is read by the independent reviewer, of another family where Dana has one (§49.9)
		reviewer := world.engines[desktop.device]
		if err := reviewer.Script(safeReviewerTurn()); err != nil {
			t.Fatal(err)
		}
		from, reviewed := len(world.chutes.Calls()), len(reviewer.Calls())
		desktop.exchange(t, ctx, lead, userPickQuestion, ask, helped)
		if refused := world.toolResult(t, "launch-pair"); !strings.Contains(refused, string(sidecar.InferErrorModelRefused)) || strings.Contains(refused, "launched") {
			t.Errorf("a launch that names a mentor answers %q", refused)
		}
		if launched := world.toolResult(t, "launch-alone"); !strings.Contains(launched, `"status":"launched"`) || !strings.Contains(launched, `"model":"`+userPickQwen+`"`) {
			t.Errorf("the launch of the model alone answers %q", launched)
		}
		if answered := world.toolResult(t, "wait-counter"); !strings.Contains(answered, "Nine crates.") {
			t.Errorf("the helper answers %q", answered)
		}
		if calls := world.asked(userPickQwenBig, from); len(calls) != 0 {
			t.Errorf("the mentor nobody paired took %d calls", len(calls))
		}
		if calls := reviewer.Calls()[reviewed:]; len(calls) != 1 || calls[0].Name != userPickGemma26b || !userPickHolds(calls[0], "Nine crates.") {
			t.Errorf("Dana's own models took %d calls to review the helper's answer, want one of %s", len(calls), userPickGemma26b)
		}
		if mentors := desktop.mentors(t); mentors.Default != "" || len(mentors.Agents) != 0 {
			t.Errorf("Dana's mentors are %+v", mentors)
		}
		qualification.at(t, ctx, world.userPlanWorld, 1, desktop.device)

		claude.close(t)
		// the record keeps a review with the run it judged, as no call of the agent's (§49.14)
		world.checkCalls(t, ctx, closing, phone.device, dana.vault, slices.Repeat([]string{userPickQwen + " tee"}, 9)...)
		unspent()
		world.checkNoPlans(t)
		closing.finish(ctx, t)
		qualification.complete()
	}, userFlHarnessDisclosures(t)...)
}

// Step 3: from her phone Dana manages build1, her agents' enclave, and the picker lists what build1 may run under her
// settings: the enclave's own local model first, each row with its tag and her picks. Its first row runs there.
//
// The broker answers no enclave's request for remote models yet (user_import_room_test.go), so the rows are the
// enclave's local ones.
func TestE2eUserPick17Enclave(t *testing.T) {
	const (
		name    = "build1"
		prompt  = "Saffron canary: count the crates."
		answer  = "Nine crates, says build1."
		allowed = "local-gemma-4-26b-*"
	)
	qualification := readUserToolQualification(t, "PICK-17", "hosted")
	// before the enclaves' provider, whose connections are the case's to end
	closing := newCaseClose(t, "PICK-17", nil)
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Measured = "dana-pick17", newUserTeeEnclaves(t)
	settings.Egress = string(sidecar.EnclaveEgressNone)
	// build1 holds the signed policy, so it lists the policy's own models beside its local ones, each with its tag
	settings.RemoteModel = true
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		// the enclave's build ships the PICK world's models and projections, beside the one local model of Dana's desk
		manifest := newUserPickEngine(t, userPickDesktop).Manifest()
		manifest.Models = append(manifest.Models, computetest.ScriptedManifestModel(computetest.ScriptedModelDefault))
		sidecar.UseInferReleaseManifestForTest(t, manifest)
		sidecar.UseInferReleaseProjectionsForTest(t, userPickRelease())
		world.public.expectImportWindows(closing)
		world.readsNotice(t, userImportRoomProviderText)
		room := world.launchAgents(ctx, t, name)
		settings.Measured.measure(ctx, t, world, room)
		core, engine := room.room.guest.Sidecar(), newUserPickEngine(t, userPickDesktop)
		// the one mode ur's enclave daemon applies (cli/cmd_enclave_daemon.go), without which its Harness starts no agent
		(&par15RoomEdge{}).installMode(ctx, t, core, sidecar.EnclaveEgressNone)
		if err := core.SetInferLocalEngine(engine); err != nil {
			t.Fatal(err)
		}
		app := world.phone.app
		relay := &userTeeRelay{ctx: ctx, binding: room.binding, phoneId: app.Core().Identity().SidecarId, enclave: core.Identity().SidecarId}
		app.Core().UseEnclaveSshDialForTest(t, relay.dial)
		phone := newUserBot5Device(ctx, t, app, sidecar.Id{})
		phone.harness = "enclave:" + name
		ask := func(task sidecar.PickerTask, all bool) (string, error) {
			return phone.view.RemoteModels(phone.harness, userBot4Json(t, map[string]any{"task": task, "all": all}))
		}
		if text, err := ask(sidecar.PickerChat, false); err == nil {
			t.Errorf("the phone read %s's models before it managed it: %s", name, text)
		}
		if err := phone.view.Manage(phone.harness); err != nil {
			t.Fatalf("manage %s from the phone: %v, link states %v, relayed %s", phone.harness, err, phone.shown(), relay.told())
		}
		picker := func(task sidecar.PickerTask, all bool) *sidecar.InferPicker {
			t.Helper()
			return readUserBotAgentsJson[sidecar.InferPicker](t, func() (string, error) { return ask(task, all) })
		}

		// each type opens with build1's own model, which runs there and costs nothing, and each row has its tag, a remote
		// one's too
		listed := []string{userPickGemma26b, userPickGemmaE4b, userPickGemmaE2b, computetest.ScriptedModelDefaultName, userPickEngy}
		for _, task := range sidecar.PickerTasks() {
			view, where := picker(task, true), name+"'s "+task.Label()
			checkUserPickRows(t, where, view)
			if row := view.Rows[0]; row.Id != userPickGemma26b || !row.Own || !row.Free || row.Group != userPickOnDevice || row.Price != userPickLocalPrice || row.Disabled != "" {
				t.Errorf("%s opens with %+v", where, row)
			}
			for _, id := range listed {
				if view.Entry(id) == nil {
					t.Errorf("%s lacks %s and lists %v", where, id, userPickIds(view.Rows))
				}
			}
		}
		files := picker(sidecar.PickerFiles, false)
		if row := files.Entry(userPickGemma26b); row == nil || row.Tag.Display != "35×"+userPickProjected || !slices.Contains(files.Recommendations, userPickGemma26b) {
			t.Errorf("%s's Files and data has its own model as %+v, recommends %v", name, row, files.Recommendations)
		}

		// Dana's settings at her desk are build1's rules: her pick is picked there, and what she doesn't allow is grey
		desk := world.desk.core
		if err := desk.SetInferTaskPick(ctx, string(sidecar.PickerQuickFix), computetest.ScriptedModelDefaultName); err != nil {
			t.Fatalf("pick the desk's model for Quick fixes: %v", err)
		}
		awaitPassiveVaultT3(t, ctx, name+" to read Dana's pick", func(context.Context) (bool, error) {
			return picker(sidecar.PickerQuickFix, false).Pick == computetest.ScriptedModelDefaultName, nil
		})
		globs := []string{allowed}
		if _, err := desk.InferSetModels(ctx, &sidecar.InferModelsChange{Allow: &globs}); err != nil {
			t.Fatalf("allow %s alone: %v", allowed, err)
		}
		awaitPassiveVaultT3(t, ctx, name+" to read what Dana allows", func(context.Context) (bool, error) {
			view := picker(sidecar.PickerFiles, false)
			return view.Entry(userPickGemmaE4b) == nil && view.Entry(userPickGemma26b) != nil, nil
		})
		if row := picker(sidecar.PickerFiles, true).Entry(userPickGemmaE4b); row == nil || row.Disabled != userPickNotAllowed || row.Tag.Display != "13×"+userPickProjected {
			t.Errorf("%s has a model Dana doesn't allow as %+v", name, row)
		}

		// the first row runs on build1, as the first agent Dana starts anywhere
		if err := engine.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: userPickGemma26b, AfterUserText: prompt}, Text: []string{answer},
			Usage: &sidecar.InferUsage{InputTokens: 50, OutputTokens: 5}}); err != nil {
			t.Fatal(err)
		}
		agentId, err := phone.view.Launch(phone.harness, userBot4Json(t, map[string]any{
			"name": "counter", "model": picker(sidecar.PickerFiles, false).Rows[0].Id, "instructions": "Count what you are asked to.",
		}))
		if err != nil {
			// the phone hears only that it was refused, and the enclave's own log says why
			t.Fatalf("start an agent in %s from the phone: %v, link states %v, relayed %s\nthe enclave logged:\n%s", name, err, phone.shown(), relay.told(), userTeeHarnessLog(world, room))
		}
		phone.watch(ctx, t, agentId)
		if err := phone.view.Prompt(agentId, prompt); err != nil {
			t.Fatal(err)
		}
		phone.await(ctx, t, name+"'s answer", func(events []*sidecar.HarnessEvent, _ []string) bool {
			return slices.ContainsFunc(events, func(event *sidecar.HarnessEvent) bool {
				message := event.Message()
				return event.Type == sidecar.HarnessEventMessageEnd && message != nil && strings.Contains(message.Text(), answer)
			})
		})
		phone.await(ctx, t, "the end of "+name+"'s run", func(events []*sidecar.HarnessEvent, _ []string) bool {
			return slices.ContainsFunc(events, func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentSettled })
		})
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		runId := userBot4Agent(t, harness, agentId).Run().Id()
		qualification.interruptRead(ctx, t, world.World, world.phoneRecord.SessionReader(), world.vaultId, runId)
		world.requireHistory(ctx, t, runId, answer)

		capture := closing.currentCapture()
		closing.Plant(capture, "a prompt", prompt)
		closing.Plant(capture, "an answer", answer)
		shown, err := json.Marshal(files)
		if err != nil {
			t.Fatal(err)
		}
		closing.Screens().Showed("phone", name+"'s Files and data", string(shown))
		closing.Screens().Says("phone", name+"'s Files and data", userPickGemma26b, "35×"+userPickProjected)
		closing.Screens().Showed("phone", "the agent's run", phone.messagesText(t))
		closing.Screens().Says("phone", "the agent's run", prompt, answer)
		world.expectRoomEnds(closing, room)
		world.finishClose(ctx, t, closing, room)
		qualification.hold()
	})
}
