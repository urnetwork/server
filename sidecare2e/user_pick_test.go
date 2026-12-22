//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PICK-1 to PICK-5: the model picker as a person's app and terminal show it, on devices that differ in what they fit, and
// the runs that take what the person picked there. The world is user_pick_fixture_test.go's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userPickUnspent  = "the case reads the balance before and after its calls: none is authorized, held or charged (watchBalance)"
	userPickRecorded = "the case reads each model call and its route in the person's sealed record, from their other device (checkCalls)"
	userPickQuestion = "the question Dana types"
)

// One picker holds all a person may run for a type of work, by where it runs: their own device, verified hardware, their
// plans, the sellers that see the work, and the sessions they have open in a harness.
func TestE2eUserPick1(t *testing.T) {
	const (
		desktopName = "dana-laptop"
		session     = userFlClaudeName + desktopName
		inHarness   = userFlHarnessGroup
		tee         = "In a TEE at chutes · AP · anonymous holder"
	)
	qualification := readUserPlanQualification(t, "PICK-1", 2, "hosted")
	closing := newCaseClose(t, "PICK-1", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	openUserFlHarnessPaths(t)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		clock := newParClock()
		world.adjust = func(name string, settings *sidecar.SidecarSettings) {
			// the first device is her phone, whose clock runs on past her desktop's last word
			if strings.HasSuffix(name, "-0") {
				settings.Clock = clock
			}
		}
		dana := world.enrollAlone(t, ctx, "dana-picker", 2, nil)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[0], userPickPhone)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[1], userPickDesktop)
		unspent := world.watchBalance(t, ctx, phone.device)
		if err := desktop.connectChatGpt(t, ctx); err != nil {
			t.Fatalf("sign in to ChatGPT on the desktop: %v", err)
		}
		if err := desktop.connectGrok(t, ctx); err != nil {
			t.Fatalf("sign in to Grok on the desktop: %v", err)
		}
		for _, plan := range []string{sidecar.PlanIdChatGpt, sidecar.PlanIdGrok} {
			awaitUserPlan(t, ctx, plan, sidecar.ConnectionStateActive, phone.device, desktop.device)
		}
		claude := world.attach(t, ctx, phone, desktop, "dana-phone", desktopName).open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
		remote := []string{userPickQwen, userPickQwenBig, userPickLuna, userPickSol, userPickAstra, userPickGrok, userPickGrokBig, userPickEngy, directFixtureModel}
		for _, seat := range []*userPickSeat{phone, desktop} {
			seat.awaitRows(t, ctx, remote...)
			seat.awaitSessions(t, ctx, "while Claude Code is open", map[string]string{session: ""})
		}
		qualification.at(t, ctx, world.userPlanWorld, 0, phone.device)

		// Step 1: the For row's seven types, Chat first and chosen. checkUserPickRows reads each type's two header lines.
		labels := []string{}
		for _, task := range sidecar.PickerTasks() {
			labels = append(labels, task.Label())
			for _, seat := range []*userPickSeat{phone, desktop} {
				checkUserPickRows(t, seat.name+"'s "+task.Label(), seat.picker(t, task, false))
			}
		}
		if want := []string{"Chat", "Quick fixes", "Hard bugs", "Big builds", "Files and data", "Operations", "Research"}; !slices.Equal(labels, want) {
			t.Errorf("the For row reads %v, want %v", labels, want)
		}
		chat := desktop.picker(t, "", false)
		if chat.Task != sidecar.PickerChat {
			t.Errorf("the picker opens on %q", chat.Task)
		}

		// Step 2: the groups in order, and in each the rows by their tag for Chat. Also: engy's model that no projection
		// and no measurement covers comes last in its group, with no tag, as Gemma 4 E2B does on the desktop.
		want := []struct {
			name string
			ids  []string
		}{
			{userPickOnDevice, []string{userPickGemma26b, userPickGemmaE4b, userPickGemmaE2b}},
			{userPickInTee, []string{userPickQwen, userPickQwenBig}},
			{userPickPlans, []string{userPickLuna, userPickGrok, userPickSol, userPickGrokBig, userPickAstra}},
			{userPickSeen, []string{userPickEngy, directFixtureModel}},
		}
		order, shown := []string{}, []string{}
		for _, group := range want {
			order = append(order, group.name)
			if ids := userPickGroup(chat, group.name); !slices.Equal(ids, group.ids) {
				t.Errorf("%s lists %v, want %v", group.name, ids, group.ids)
			}
		}
		for _, row := range chat.Rows {
			if len(shown) == 0 || shown[len(shown)-1] != row.Group {
				shown = append(shown, row.Group)
			}
		}
		if order = append(order, inHarness); !slices.Equal(shown, order) {
			t.Errorf("the groups come as %v, want %v", shown, order)
		}
		for _, id := range []string{userPickGemmaE2b, directFixtureModel} {
			if row := chat.Entry(id); row == nil || row.Tag.Display != "" || row.Tag.Status != userPickNoTag {
				t.Errorf("%s, which nothing projects or measures, shows %+v", id, row)
			}
		}

		// Step 3: each row's route, its privacy and its price basis.
		attached := userPickGroup(chat, inHarness)
		if len(attached) != 1 {
			t.Fatalf("In your harnesses lists %v", attached)
		}
		for _, line := range []struct{ id, privacy, price string }{
			{userPickGemma26b, "on this device", userPickLocalPrice},
			{userPickQwen, tee, "per token · $0.03 in / $1.25 out per M"},
			{userPickQwenBig, tee, "per token · $0.6 in / $3.6 out per M"},
			{userPickLuna, "OpenAI sees it", "On your ChatGPT plan"},
			{userPickGrokBig, "xAI sees it", "On your Grok plan"},
			{userPickEngy, "engy sees it", "per token · $2 in / $2 out per M"},
			{attached[0], "The harness provider sees the task", "Your plan"},
		} {
			if row := chat.Entry(line.id); row == nil || row.Privacy != line.privacy || row.Price != line.price || row.Disabled != "" {
				t.Errorf("%s reads %+v, want %q and %q", line.id, row, line.privacy, line.price)
			}
		}

		// Holds: the session has no tag and is never recommended, and its row says the task runs in Claude Code itself.
		if row := chat.Entry(attached[0]); row.Name != session || row.Tag.Display != "" || row.Tag.Projected || row.Rank != 0 || !row.WholeTask || row.Acknowledge ||
			!strings.Contains(strings.Join(strings.Fields(row.Worker.DisclosureLine), " "), "Runs on your own Claude Code session") {
			t.Errorf("the attached session's row: %+v", row)
		}

		// Holds: her terminal lists the same rows, in the same order.
		cli := desktop.terminal(t, ctx)
		typed := &sidecar.InferPicker{}
		if output := cli.planRun(t, ctx, "models", "--task="+string(sidecar.PickerChat), "--json"); json.Unmarshal([]byte(output), typed) != nil ||
			!slices.Equal(userPickIds(typed.Rows), userPickIds(chat.Rows)) || !slices.Equal(typed.Recommendations, chat.Recommendations) {
			t.Errorf("ur models lists %v and recommends %v, and the app %v and %v:\n%s", userPickIds(typed.Rows), typed.Recommendations,
				userPickIds(chat.Rows), chat.Recommendations, output)
		}
		listed := cli.planRun(t, ctx, "models", "--task="+string(sidecar.PickerChat))
		closing.Screens().Showed(desktop.name, "ur models", listed)
		closing.Screens().Says(desktop.name, "ur models", userPickLocalPrice, tee, "OpenAI sees it", "xAI sees it", "engy sees it", session)

		// Step 4: a pair says what its mentor's company sees, and what each member is paid from.
		pair := userPickQwen + userPickMentor + userPickGrokBig
		if row := desktop.picker(t, sidecar.PickerFiles, false).Entry(pair); row == nil || row.Name != userPickQwen+", mentored by "+userPickGrokBig || row.Group != userPickPlans ||
			row.Privacy != tee+" · xAI sees what it reviews" || row.Price != "per token · $0.03 in / $1.25 out per M + your Grok plan" ||
			row.Tag.Display != "9.1×"+userPickProjected {
			t.Errorf("the pair on Files and data: %+v", row)
		}

		// Step 5: her phone can't fit the desktop's model, and leads with its own.
		small := phone.picker(t, "", false)
		if own := userPickGroup(small, userPickOnDevice); !slices.Equal(own, []string{userPickGemmaE2b}) || len(small.Rows) == 0 || small.Rows[0].Id != userPickGemmaE2b {
			t.Errorf("the phone's own models are %v, and its rows %v", own, userPickIds(small.Rows))
		} else if row := small.Rows[0]; !row.Own || row.Price != userPickLocalPrice || row.Tag.Display != "" || row.Tag.Status != userPickNoTag {
			t.Errorf("the phone's own model shows %+v", row)
		}
		phone.show(t, "the picker for Chat", small)
		closing.Screens().Says(phone.name, "the picker for Chat", userPickLocalPrice, userPickNoTag, session)

		// Holds: what Dana's own choices and her network's providers leave out of the list is what the router refuses, by the
		// same rule. What stays in it answers.
		choose := func(change string) {
			t.Helper()
			if err := phone.app.Models().SetSettings(change); err != nil {
				t.Fatalf("change the models settings to %s: %v", change, err)
			}
		}
		left := func(rule sidecar.ComputeModelRule, sessions map[string]string, reason string, kept ...string) {
			t.Helper()
			view, all := phone.picker(t, "", false), phone.picker(t, "", true)
			ids := slices.DeleteFunc(userPickIds(view.Rows), func(id string) bool { return view.Entry(id).WholeTask })
			if !slices.Equal(ids, kept) {
				t.Errorf("under %s the phone lists %v, want %v", rule, ids, kept)
			}
			if rows := userFlHarnessRows(view); !maps.Equal(rows, sessions) {
				t.Errorf("under %s the phone lists the sessions %v, want %v", rule, rows, sessions)
			}
			if rows := userFlHarnessRows(all); len(rows) != 1 || rows[session] != reason {
				t.Errorf("under %s Show all has the sessions %v, want %q", rule, rows, reason)
			}
			for _, id := range remote {
				if slices.Contains(kept, id) {
					continue
				}
				_, err := phone.device.ask(ctx, id, "Is anyone there?")
				var refused *sidecar.InferError
				row := all.Entry(id)
				if !errors.As(err, &refused) || refused.Reason != string(rule) || row == nil || row.Disabled == "" || row.Worker.RefusedBy != rule {
					t.Errorf("under %s the router refuses %s with %+v (%v), and the picker with %+v", rule, id, refused, err, row)
				}
			}
		}
		choose(`{"tee_only":true}`)
		left(sidecar.ComputeModelRuleTeeOnly, map[string]string{}, userFlTeeOnlyText, userPickGemmaE2b, userPickQwen, userPickQwenBig)
		world.answer(t, userPickQwen, "Forty-two boxes.")
		phone.exchange(t, ctx, phone.agent(t, ctx, "phone-chat", sidecar.PickerChat, userPickQwen), userPickQuestion, "How many boxes does the cellar note name?", "Forty-two boxes.")
		phone.flush(t, ctx)
		choose(`{"tee_only":false,"allow":["local-*","` + userPickQwen + `"]}`)
		left(sidecar.ComputeModelRuleAllow, map[string]string{}, "Check your allowed models", userPickGemmaE2b, userPickQwen)
		choose(`{"allow":["*"]}`)
		world.savePolicy(t, ctx, dana, `{"compute":{"assurance_floor":"none","providers":["chutes","harness:claude"]}}`)
		left(sidecar.ComputeModelRuleProvider, map[string]string{session: ""}, "", userPickGemmaE2b, userPickQwen, userPickQwenBig)
		if calls := len(userPlanCalls(t, world.companies.chat)) + len(userPlanCalls(t, world.companies.grok)); calls != 0 {
			t.Errorf("Dana's plans took %d calls of refused models", calls)
		}
		qualification.at(t, ctx, world.userPlanWorld, 1, phone.device)

		// Step 5: her desktop goes quiet, and the phone greys the session it last offered. A session that ends while the
		// desktop is there to say so leaves both lists (QD-1652).
		clock.advance(userBot6Slept)
		phone.awaitSessions(t, ctx, "once the desktop is quiet", map[string]string{session: "Session closed"})
		if row := desktop.picker(t, "", false).Entry(attached[0]); row == nil || row.Disabled != "" {
			t.Errorf("the desktop's own list has its open session as %+v", row)
		}
		claude.close(t)
		for _, seat := range []*userPickSeat{phone, desktop} {
			seat.awaitSessions(t, ctx, "once the session ended", map[string]string{})
		}

		world.checkCalls(t, ctx, closing, desktop.device, dana.vault, userPickQwen+" tee")
		unspent()
		world.checkUnnamed(t)
		world.checkTokens(t)
		closing.finish(ctx, t)
		qualification.complete()
	}, userFlHarnessDisclosures(t)...)
}

// Until the bench measures a setup its tag is the release's projection, and says so. What fits each of Dana's devices
// decides what the same type recommends there.
func TestE2eUserPick2(t *testing.T) {
	qualification := readUserPlanQualification(t, "PICK-2", 2, "hosted")
	closing := newCaseClose(t, "PICK-2", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		dana := world.enrollAlone(t, ctx, "dana-pick", 2, nil)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[0], userPickPhone)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[1], userPickDesktop)
		unspent := world.watchBalance(t, ctx, phone.device)
		if err := phone.connectChatGpt(t, ctx); err != nil {
			t.Fatalf("sign in to ChatGPT on the phone: %v", err)
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, phone.device, desktop.device)
		for _, seat := range []*userPickSeat{phone, desktop} {
			seat.awaitRows(t, ctx, userPickQwen, userPickQwenBig, userPickLuna, userPickSol, userPickAstra, userPickEngy)
		}
		qualification.at(t, ctx, world.userPlanWorld, 0, phone.device)

		// Step 1: the phone's best is on her plan, so nothing else says "On your plans".
		files := phone.picker(t, sidecar.PickerFiles, false)
		checkUserPickCards(t, "the phone's Files and data", files,
			userPickCard{userPickLuna, "33×" + userPickProjected, userPickBestWhy},
			userPickCard{userPickQwen, "20×" + userPickProjected, userPickTeeWhy})
		if luna, qwen := files.Entry(userPickLuna), files.Entry(userPickQwen); luna == nil || qwen == nil || luna.Group != userPickPlans ||
			luna.Price != "On your ChatGPT plan" || luna.Privacy != "OpenAI sees it" || qwen.Group != userPickInTee {
			t.Errorf("the phone's recommended rows: %+v, %+v", luna, qwen)
		}

		// Step 2: the desktop fits Gemma 4 26B, which leads with a mentor and stays on the device alone.
		files = desktop.picker(t, sidecar.PickerFiles, false)
		pair := userPickGemma26b + userPickMentor + userPickLuna
		checkUserPickCards(t, "the desktop's Files and data", files,
			userPickCard{pair, "36×" + userPickProjected, userPickBestWhy},
			userPickCard{userPickGemma26b, "35×" + userPickProjected,
				"Most private · Local · free · stays on this device · 2nd for Files and data · Best 36×" + userPickProjected})
		if row := files.Entry(pair); row == nil || row.Name != userPickGemma26b+", mentored by "+userPickLuna || !strings.Contains(row.Privacy, "OpenAI sees what it reviews") {
			t.Errorf("the desktop's mentored row: %+v", row)
		}

		// Holds: on every type of both devices each tag is the release's figure, cut to two digits, called projected and
		// beside its baseline.
		for _, seat := range []*userPickSeat{phone, desktop} {
			for _, task := range sidecar.PickerTasks() {
				checkUserPickRows(t, seat.name+"'s "+task.Label(), seat.picker(t, task, false))
			}
		}
		for id, want := range map[string]string{userPickQwen + userPickMentor + userPickLuna: "19×", userPickSol: "3.8×", userPickAstra: "0.46×"} {
			if row := files.Entry(id); row == nil || row.Tag.Display != want+userPickProjected {
				t.Errorf("%s on Files and data: %+v, want %s", id, row, want)
			}
		}

		// Step 3: what stands behind a tag, at her terminal.
		cli := desktop.terminal(t, ctx)
		listed := cli.planRun(t, ctx, "models", "--task="+string(sidecar.PickerFiles))
		tagged := 0
		for line := range strings.SplitSeq(listed, "\n") {
			if strings.Contains(line, "×") {
				tagged++
				if !strings.Contains(line, "projected") {
					t.Errorf("ur models shows a projected tag without the word: %q", line)
				}
			}
		}
		if tagged == 0 || !strings.Contains(listed, "Tags compare with "+userPickBaselineName+" working alone") {
			t.Errorf("ur models lists %d tags and no baseline:\n%s", tagged, listed)
		}
		detail := cli.planRun(t, ctx, "models", "show", userPickGemma26b, "--task="+string(sidecar.PickerFiles))
		for _, want := range []string{"Free: no charge, electricity only", "Projected · ", "Source " + userPickSource + " · prices " + userPickPriceDate,
			"Finishes 72% of files and data, against 91% for " + userPickBaselineName + " alone"} {
			if !strings.Contains(detail, want) {
				t.Errorf("ur models show does not say %q:\n%s", want, detail)
			}
		}
		closing.Screens().Showed(desktop.name, "ur models", listed+detail)
		closing.Screens().Says(desktop.name, "ur models", "projected", userPickSource, userPickPriceDate)

		// Step 4: one tap on Most private's row, and the next run of that type starts there.
		qwen := phone.picker(t, sidecar.PickerFiles, false).Entry(userPickQwen)
		if err := phone.pick(sidecar.PickerFiles, qwen); err != nil {
			t.Fatalf("pick %s on the phone: %v", userPickQwen, err)
		}
		if picks := phone.picks(t); picks[string(sidecar.PickerFiles)] != userPickQwen || len(picks) != 1 {
			t.Errorf("the phone's picks: %v", picks)
		}
		if pill := phone.picker(t, sidecar.PickerFiles, false); pill.Pick != userPickQwen || pill.Task.Label() != "Files and data" {
			t.Errorf("the composer's pill reads %s for %s", pill.Pick, pill.Task.Label())
		}
		world.answer(t, userPickQwen, "Forty-two boxes.")
		run := phone.agent(t, ctx, "phone-files", sidecar.PickerFiles, "")
		phone.exchange(t, ctx, run, userPickQuestion, "How many boxes does the cellar note name?", "Forty-two boxes.")
		if calls := world.chutes.Calls(); len(calls) != 1 || calls[0].Name != userPickQwen {
			t.Errorf("Chutes took %d calls, the first for %+v", len(calls), calls)
		}
		if calls := userPlanCalls(t, world.companies.chat); len(calls) != 0 {
			t.Errorf("ChatGPT took %d calls of a run on %s", len(calls), userPickQwen)
		}
		qualification.at(t, ctx, world.userPlanWorld, 1, phone.device)

		world.checkCalls(t, ctx, closing, desktop.device, dana.vault, userPickQwen+" tee")
		unspent()
		world.checkUnnamed(t)
		world.checkTokens(t)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// Each type of work has its own tags and its own recommended rows. A session starts on the type last chosen on its
// device, a program on the type its manifest declares, and --task names one at a terminal. Nothing a person writes
// changes any of them.
func TestE2eUserPick3(t *testing.T) {
	const nightly = "nightly-tests"
	qualification := readUserPlanQualification(t, "PICK-3", 2, "hosted")
	closing := newCaseClose(t, "PICK-3", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		// Holds: no server is told the type of a run.
		for _, task := range []sidecar.PickerTask{sidecar.PickerQuickFix, sidecar.PickerHardBug} {
			world.T3().Net().Capture().Forbid("the type of Dana's run", []byte(task))
		}
		dana := world.enrollAlone(t, ctx, "dana-types", 2, nil)
		// a schedule's approval is hers to give, on a device of hers
		world.savePolicy(t, ctx, dana, `{"evidenceDefault":["device"]}`)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[0], userPickDesktop)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[1], userPickPhone)
		unspent := world.watchBalance(t, ctx, desktop.device)
		if err := desktop.connectChatGpt(t, ctx); err != nil {
			t.Fatalf("sign in to ChatGPT on the desktop: %v", err)
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, desktop.device, phone.device)
		desktop.awaitRows(t, ctx, userPickGemma26b, userPickQwen, userPickQwenBig, userPickLuna, userPickSol, userPickAstra)
		phone.awaitRows(t, ctx, userPickGemmaE2b, userPickLuna)
		qualification.at(t, ctx, world.userPlanWorld, 0, desktop.device)

		// Step 3's schedule comes due while Dana works. Its run waits at its answer until she reads the program's page.
		desktop.workspace(t)
		cli := desktop.consoleTerminal(t, ctx)
		held := world.answerHeld(t, userPickQwen, "One test failed last night.")
		defer held.Release()
		program := desktop.schedule(t, ctx, cli, phone, nightly, sidecar.PickerHardBug, userPickQwen)

		// Step 1: the For row moves from Files and data to Quick fixes, and to Hard bugs.
		if files := desktop.picker(t, sidecar.PickerFiles, false); len(files.Recommendations) == 0 || files.Recommendations[0] != userPickGemma26b+userPickMentor+userPickLuna {
			t.Errorf("Files and data recommends %v", files.Recommendations)
		}
		quick := desktop.picker(t, sidecar.PickerQuickFix, false)
		checkUserPickCards(t, "Quick fixes", quick,
			userPickCard{userPickLuna, "34×" + userPickProjected, userPickBestWhy},
			userPickCard{userPickGemma26b, "9.4×" + userPickProjected,
				"Most private · Local · free · stays on this device · 5th for Quick fixes · Best 34×" + userPickProjected})
		if row := quick.Entry(userPickQwen); row == nil || row.Tag.Display != "8.3×"+userPickProjected {
			t.Errorf("Quick fixes has Qwen3.8 27B as %+v", row)
		}
		hard := desktop.picker(t, sidecar.PickerHardBug, false)
		checkUserPickCards(t, "Hard bugs", hard,
			userPickCard{userPickQwen, "4.0×" + userPickProjected, userPickBestWhy},
			userPickCard{userPickSol, "2.2×" + userPickProjected, "On your plans · On your ChatGPT plan"})
		for _, id := range []string{userPickLuna, userPickGemma26b} {
			if row := hard.Entry(id); row == nil || row.Tag.Display != "" || row.Tag.Status != "Not recommended for hard bugs" || row.Disabled != "" {
				t.Errorf("Hard bugs has %s as %+v", id, row)
			}
		}
		if own := userPickGroup(hard, userPickOnDevice); len(own) == 0 || own[0] != userPickGemma26b {
			t.Errorf("On this device lists %v on Hard bugs", own)
		}
		for _, task := range sidecar.PickerTasks() {
			checkUserPickRows(t, "the desktop's "+task.Label(), desktop.picker(t, task, false))
		}

		// Step 4's first half and Also: the first session of a desktop where none was chosen is Chat, whatever she writes.
		window := desktop.window(t, ctx, cli, "desk-one")
		desktop.answerLocal(t, userPickGemma26b, "Pin its seed.")
		desktop.typed(t, ctx, window, "fix the flaky test", "Pin its seed.")
		desktop.checkRunning(t, "desk-one", sidecar.PickerChat, userPickGemma26b)

		// Step 2: she moves For to Quick fixes there and takes Luna. The run she is in keeps its type and its model.
		window.open(ctx, t, "Model")
		desktop.awaitFor(t, ctx, window, sidecar.PickerChat)
		window.press(t, userPar12Right)
		if chosen := desktop.awaitFor(t, ctx, window, sidecar.PickerQuickFix); !strings.Contains(chosen, userPickLuna) || !strings.Contains(chosen, "34×"+userPickProjected) {
			t.Errorf("the console's Quick fixes starts on %q", chosen)
		}
		window.press(t, userPar12Enter)
		// who reads what the plan's model is given, before the pick is kept
		window.await(ctx, t, "what ChatGPT receives", func(screen *userPar12Screen) bool {
			return screen.holds("ChatGPT receives the synthetic task, answer and evidence.") && screen.holds("Enter to accept")
		})
		window.press(t, userPar12Enter)
		window.await(ctx, t, "the pick is saved for new runs", func(screen *userPar12Screen) bool { return screen.holds("Saved for new Quick fixes runs.") })
		desktop.checkRunning(t, "desk-one", sidecar.PickerChat, userPickGemma26b)
		desktop.answerLocal(t, userPickGemma26b, "Then run it ten times.")
		desktop.typed(t, ctx, window, "and after that?", "Then run it ten times.")
		desktop.checkRunning(t, "desk-one", sidecar.PickerChat, userPickGemma26b)
		if calls := userPlanCalls(t, world.companies.chat); len(calls) != 0 {
			t.Errorf("ChatGPT took %d calls of a run on the desktop's own model", len(calls))
		}
		window.leave(ctx, t)
		if picks := desktop.picks(t); len(picks) != 1 || picks[string(sidecar.PickerQuickFix)] != userPickLuna {
			t.Errorf("the desktop's picks: %v", picks)
		}

		// Her next session there starts on Quick fixes, with the pick of that type.
		window = desktop.window(t, ctx, cli, "desk-two")
		desktop.checkRunning(t, "desk-two", sidecar.PickerQuickFix, userPickLuna)
		world.answerPlan(t, "gpt-6-luna", "The label is right now.")
		desktop.typed(t, ctx, window, "The shelf label is wrong.", "The label is right now.")
		window.open(ctx, t, "Model")
		desktop.awaitFor(t, ctx, window, sidecar.PickerQuickFix)
		window.press(t, userPar12Escape)
		window.await(ctx, t, "the prompt again", func(screen *userPar12Screen) bool { return screen.prompt() == "> " })
		window.leave(ctx, t)
		desktop.flush(t, ctx)

		// Her phone keeps its own, and she has chosen none there.
		if task := phone.device.Sidecar().HarnessConsoleTask(); task != "" {
			t.Errorf("the phone took the desktop's type %q", task)
		}
		if view := phone.picker(t, "", false); view.Task != sidecar.PickerChat {
			t.Errorf("the phone's picker opens on %q", view.Task)
		}
		phone.answerLocal(t, userPickGemmaE2b, "Try it on its own.")
		phone.exchange(t, ctx, phone.agent(t, ctx, "phone-one", "", ""), "a prompt on the phone", "fix the flaky test", "Try it on its own.")
		phone.checkRunning(t, "phone-one", sidecar.PickerChat, userPickGemmaE2b)
		phone.flush(t, ctx)

		// Step 4: --task names the type at a terminal.
		desktop.answerLocal(t, userPickGemma26b, "Three makers agree.")
		named, err := desktop.console(t, ctx, cli, "Three makers agree.", "Which shelf holds the most?", "--agent=desk-research", "--task="+string(sidecar.PickerResearch))
		if err != nil {
			t.Errorf("ur harness --task=research: %v\n%s", err, named)
		}
		closing.Screens().Showed(desktop.name, "ur harness", named)
		desktop.flush(t, ctx)

		// Step 3: the scheduled run has the manifest's type, and the program's page shows it with its entry agent's tag.
		select {
		case <-held.Reached():
		case <-ctx.Done():
			t.Fatalf("the schedule started no run: %v", ctx.Err())
		}
		desktop.checkRunning(t, nightly, sidecar.PickerHardBug, userPickQwen)
		page := program.page(t)
		if page.Pick == nil || page.Pick.Task != string(sidecar.PickerHardBug) || page.Pick.Id != userPickQwen || page.Entry != nightly {
			t.Fatalf("the page of %s shows %+v", nightly, page.Pick)
		}
		if len(page.Runs) != 1 || !page.Runs[0].Running {
			t.Errorf("the page of %s lists %d runs", nightly, len(page.Runs))
		}
		tag := desktop.picker(t, sidecar.PickerTask(page.Pick.Task), false).Entry(page.Pick.Id).Tag.Display
		if tag != "4.0×"+userPickProjected {
			t.Errorf("the entry agent's tag is %q", tag)
		}
		closing.Screens().Showed(desktop.name, "the page of "+nightly, sidecar.PickerTask(page.Pick.Task).Label()+" · "+page.Pick.Id+" · "+tag)
		held.Release()
		userRecoveryWait(ctx, t, "the scheduled run's end", func() (bool, error) {
			schedule := program.page(t).Schedule
			if schedule == nil {
				return false, errors.New("the page shows no schedule")
			}
			return schedule.LastOutcome == sidecar.ProgramScheduleCompleted, errors.New("the run is " + schedule.LastOutcome)
		})
		desktop.flush(t, ctx)

		// Holds: the vault has each run's type, as her other device reads it.
		phone.awaitRecordedTypes(t, ctx, map[string]sidecar.PickerTask{
			"desk-one": sidecar.PickerChat, "desk-two": sidecar.PickerQuickFix, "phone-one": sidecar.PickerChat,
			"desk-research": sidecar.PickerResearch, nightly: sidecar.PickerHardBug,
		})
		qualification.at(t, ctx, world.userPlanWorld, 1, desktop.device)

		world.checkCalls(t, ctx, closing, phone.device, dana.vault, userPickGemma26b+" local", userPickGemma26b+" local", userPickLuna+" plan",
			userPickGemmaE2b+" local", userPickGemma26b+" local", userPickQwen+" tee")
		unspent()
		world.checkUnnamed(t)
		world.checkTokens(t)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// A setup that finishes nothing of a type is hidden there, and one that finishes too little has no number. The device's
// own model stays in view, and a person may still name what the picker holds back.
func TestE2eUserPick4(t *testing.T) {
	const (
		cant    = "Can't do big builds"
		warning = "Not recommended for hard bugs"
	)
	qualification := readUserPlanQualification(t, "PICK-4", 2, "hosted")
	closing := newCaseClose(t, "PICK-4", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		sam := world.enrollAlone(t, ctx, "sam-pick", 2, nil)
		laptop := world.seat(t, ctx, closing, "sam's laptop", sam.devices[0], userPickLaptop)
		phone := world.seat(t, ctx, closing, "sam's phone", sam.devices[1], userPickPhone)
		unspent := world.watchBalance(t, ctx, laptop.device)
		if err := laptop.connectChatGpt(t, ctx); err != nil {
			t.Fatalf("sign in to ChatGPT on the laptop: %v", err)
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, laptop.device, phone.device)
		laptop.awaitRows(t, ctx, userPickGemmaE4b, userPickQwen, userPickQwenBig, userPickLuna, userPickSol, userPickAstra, userPickEngy)
		qualification.at(t, ctx, world.userPlanWorld, 0, laptop.device)

		// Step 1: Big builds. The laptop's own model stays, greyed, and the pair on it shows only under Show all.
		pair := userPickGemmaE4b + userPickMentor + userPickQwenBig
		build, all := laptop.picker(t, sidecar.PickerBuild, false), laptop.picker(t, sidecar.PickerBuild, true)
		if own := userPickGroup(build, userPickOnDevice); !slices.Equal(own, []string{userPickGemmaE4b, userPickGemmaE2b}) {
			t.Errorf("On this device lists %v on Big builds", own)
		}
		if build.Entry(pair) != nil {
			t.Errorf("Big builds lists %s without Show all", pair)
		}
		for _, row := range []*sidecar.InferPickerRow{build.Entry(userPickGemmaE4b), all.Entry(userPickGemmaE4b), all.Entry(pair)} {
			if row == nil || row.Disabled != cant || row.Tag.Display != "" || row.Rank != 0 || row.Why != "" || row.Connect != "" {
				t.Errorf("a setup that finishes no big build shows %+v", row)
				continue
			}
			if row.Mentor == nil && (row.Price != userPickLocalPrice || !row.Own || !row.Free) {
				t.Errorf("the laptop's own model shows %+v", row)
			}
			if err := laptop.pick(sidecar.PickerBuild, row); err == nil {
				t.Errorf("%s was picked for Big builds", row.Id)
			}
		}
		if picks := laptop.picks(t); len(picks) != 0 {
			t.Errorf("the refused picks were saved: %v", picks)
		}

		// Holds: on no type does a setup under half the baseline's success have a tag, a recommendation or a tagged row
		// below it.
		for _, task := range sidecar.PickerTasks() {
			checkUserPickRows(t, "the laptop's "+task.Label(), laptop.picker(t, task, false))
			checkUserPickRows(t, "the laptop's "+task.Label()+" under Show all", laptop.picker(t, task, true))
		}

		// Step 2: Hard bugs. Luna has words in place of a number, and its detail has the numbers.
		luna := laptop.picker(t, sidecar.PickerHardBug, false).Entry(userPickLuna)
		if luna == nil || luna.Tag.Display != "" || luna.Tag.Status != warning || luna.Disabled != "" || luna.Why != "" {
			t.Fatalf("Luna on Hard bugs: %+v", luna)
		}
		cli := laptop.terminal(t, ctx)
		detail := cli.planRun(t, ctx, "models", "show", userPickLuna, "--task="+string(sidecar.PickerHardBug))
		closing.Screens().Showed(laptop.name, "Luna's detail", detail)
		closing.Screens().Says(laptop.name, "Luna's detail", warning, "Finishes 26% of hard bugs, against 70% for "+userPickBaselineName+" alone")

		// Step 3: Sam picks it anyway, in one tap. The run's first card says so, and no later one does.
		if err := laptop.pick(sidecar.PickerHardBug, luna); err != nil {
			t.Fatalf("pick Luna for Hard bugs: %v", err)
		}
		run := laptop.agent(t, ctx, "laptop-bug", sidecar.PickerHardBug, "")
		world.answerPlan(t, "gpt-6-luna", "The lock is taken twice.")
		if warnings := laptop.exchange(t, ctx, run, "the bug Sam describes", "Why does the cellar door jam?", "The lock is taken twice."); !slices.Equal(warnings, []string{warning}) {
			t.Errorf("the run's card warned %q, want %q once", warnings, warning)
		}
		world.answerPlan(t, "gpt-6-luna", "Release it first.")
		if warnings := laptop.exchange(t, ctx, run, "what Sam asks next", "And the fix?", "Release it first."); len(warnings) != 0 {
			t.Errorf("the run's second turn warned again: %q", warnings)
		}
		if calls := userPlanCalls(t, world.companies.chat); len(calls) != 2 {
			t.Errorf("ChatGPT took %d calls of Sam's two turns", len(calls))
		}
		qualification.at(t, ctx, world.userPlanWorld, 1, laptop.device)

		// Step 4: Files and data. The same small model finishes enough there to be the private choice.
		checkUserPickCards(t, "the laptop's Files and data", laptop.picker(t, sidecar.PickerFiles, false),
			userPickCard{userPickLuna, "33×" + userPickProjected, userPickBestWhy},
			userPickCard{userPickGemmaE4b, "13×" + userPickProjected,
				"Most private · Local · free · stays on this device · 11th for Files and data · Best 33×" + userPickProjected})

		// Holds: the person may name what the picker greys or hides. The greyed model answers a turn of Big builds, and the
		// hidden pair opens once Sam has read that it can't do them.
		laptop.answerLocal(t, userPickGemmaE4b, "I drew a plan.")
		laptop.workspace(t)
		named, err := laptop.console(t, ctx, cli, "I drew a plan.", "Build the cellar inventory.",
			"--agent=laptop-build", "--task="+string(sidecar.PickerBuild), "--model="+userPickGemmaE4b)
		if err != nil {
			t.Errorf("ur harness on the greyed model Sam named: %v\n%s", err, named)
		}
		hidden, err := cli.planConverse(t, ctx, []userPlanStep{
			{prompt: "Use this combination for the new run?", answer: "y"},
			{prompt: "Type to prompt", answer: "/quit"},
		}, "harness", "--agent=laptop-pair", "--task="+string(sidecar.PickerBuild), "--model="+pair)
		if err != nil || !strings.Contains(hidden, cant) {
			t.Errorf("ur harness on the hidden pair Sam named: %v\n%s", err, hidden)
		}
		closing.Screens().Showed(laptop.name, "ur harness", named+hidden)

		// Also: a measurement of no passes hides a setup as a projection of none does.
		if row := laptop.picker(t, sidecar.PickerResearch, false).Entry(userPickQwen); row == nil || row.Tag.Display == "" {
			t.Errorf("%s on Research before its measurement: %+v", userPickQwen, row)
		}
		world.measureNoPass(t, ctx, sidecar.PickerResearch, userPickQwen, laptop.device, phone.device)
		userRecoveryWait(ctx, t, "the measured row to hide", func() (bool, error) {
			return laptop.picker(t, sidecar.PickerResearch, false).Entry(userPickQwen) == nil, nil
		})
		if row := laptop.picker(t, sidecar.PickerResearch, true).Entry(userPickQwen); row == nil || row.Disabled != "Can't do research" || row.Tag.Display != "" ||
			row.Tag.Projected || row.Tag.Measured != userPickMeasuredDate {
			t.Errorf("%s on Research after no pass: %+v", userPickQwen, row)
		}

		world.checkCalls(t, ctx, closing, phone.device, sam.vault, userPickLuna+" plan", userPickLuna+" plan", userPickGemmaE4b+" local")
		unspent()
		world.checkUnnamed(t)
		world.checkTokens(t)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// Cleo's team allows Chutes and ChatGPT, and she has no plan yet. What she can't run stays out of her list until Show
// all, which says of each why and, where she can do something about it, what.
func TestE2eUserPick5(t *testing.T) {
	const (
		signIn  = "Sign in to ChatGPT to use it"
		noGrok  = "Your team doesn't allow Grok"
		noEngy  = "Your team doesn't allow engy"
		noSpace = "Needs 48 GiB of memory; this phone has 8"
	)
	qualification := readUserPlanQualification(t, "PICK-5", 2, "hosted")
	closing := newCaseClose(t, "PICK-5", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		acme := world.newTeam(t, ctx, "acme")
		saveUserModelPolicy(t, ctx, acme, acme.Owner.Devices()[0], sidecar.ComputeLabelNone, userTeeProvider, sidecar.PlanIdChatGpt)
		cleo := world.enroll(t, ctx, acme, "cleo-pick", 2, nil)
		phone := world.seat(t, ctx, closing, "cleo's phone", cleo.devices[0], userPickPhone)
		laptop := world.seat(t, ctx, closing, "cleo's laptop", cleo.devices[1], userPickLaptop)
		unspent := world.watchBalance(t, ctx, phone.device)
		phone.awaitRows(t, ctx, userPickQwen, userPickQwenBig)

		// Step 1: only what she can run, with nothing said of plans.
		reachable := func(where string, view *sidecar.InferPicker, providers ...string) {
			t.Helper()
			for _, row := range view.Rows {
				for _, member := range []*sidecar.InferModelsEntry{row.Worker, row.Mentor} {
					if row.Disabled != "" || member != nil && member.Kind != sidecar.InferCatalogKindLocal && !slices.Contains(providers, member.Provider) {
						t.Errorf("%s lists %s, which Cleo can't run: %q", where, row.Id, row.Disabled)
					}
				}
			}
		}
		files := phone.picker(t, sidecar.PickerFiles, false)
		reachable("the phone's Files and data", files, userTeeProvider)
		checkUserPickCards(t, "the phone's Files and data", files, userPickCard{userPickQwen, "20×" + userPickProjected, userPickBestWhy})

		// Step 2: Show all says why each other row is out of reach, and which one a sign-in opens.
		all := phone.picker(t, sidecar.PickerFiles, true)
		for id, want := range map[string]struct{ reason, connect string }{
			userPickLuna: {signIn, sidecar.PlanIdChatGpt}, userPickSol: {signIn, sidecar.PlanIdChatGpt},
			userPickGrok: {noGrok, ""}, userPickGrokBig: {noGrok, ""}, userPickEngy: {noEngy, ""}, userPickGemma26b: {noSpace, ""},
		} {
			if row := all.Entry(id); row == nil || row.Disabled != want.reason || row.Connect != want.connect || slices.Contains(all.Recommendations, id) {
				t.Errorf("Show all has %s as %+v, want %q", id, row, want.reason)
			}
		}
		phone.show(t, "Files and data under Show all", all)
		closing.Screens().Says(phone.name, "Files and data under Show all", signIn, noGrok, noEngy, noSpace)
		if row := laptop.picker(t, sidecar.PickerFiles, true).Entry(userPickGemma26b); row == nil || row.Disabled != "Needs 48 GiB of memory; this laptop has 16" {
			t.Errorf("Show all has the desktop's model on the laptop as %+v", row)
		}

		// Holds: no greyed row can be picked, and what the policy refuses carries the name the router refuses it by.
		for _, row := range all.Rows {
			if row.Disabled == "" {
				continue
			}
			if err := phone.pick(sidecar.PickerFiles, row); err == nil {
				t.Errorf("%s was picked while greyed with %q", row.Id, row.Disabled)
			}
		}
		if picks := phone.picks(t); len(picks) != 0 {
			t.Errorf("a greyed row was saved as a pick: %v", picks)
		}
		for _, id := range []string{userPickGrokBig, userPickEngy} {
			_, err := phone.device.ask(ctx, id, "Is anyone there?")
			var refused *sidecar.InferError
			row := all.Entry(id)
			if !errors.As(err, &refused) || row == nil || row.Worker.RefusedBy == "" || refused.Reason != string(row.Worker.RefusedBy) {
				t.Errorf("the router refuses %s with %+v (%v), and the picker with %+v", id, refused, err, row)
			}
		}
		if asked := len(world.companies.chat.Requests()) + userPlanGrokRequests(world.userPlanWorld) + len(world.provider.Calls()); asked != 0 {
			t.Errorf("%d requests left for models Cleo can't run", asked)
		}

		// Step 3: the greyed row's one action. Her plan's models take their places, and where a private model leads, On
		// your plans joins.
		if err := phone.connectChatGpt(t, ctx); err != nil {
			t.Fatalf("connect ChatGPT from the greyed row: %v", err)
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, phone.device, laptop.device)
		phone.awaitRows(t, ctx, userPickLuna, userPickSol, userPickAstra)
		qualification.at(t, ctx, world.userPlanWorld, 0, phone.device)
		files = phone.picker(t, sidecar.PickerFiles, false)
		checkUserPickCards(t, "the phone's Files and data with the plan", files,
			userPickCard{userPickLuna, "33×" + userPickProjected, userPickBestWhy},
			userPickCard{userPickQwen, "20×" + userPickProjected, userPickTeeWhy})
		checkUserPickCards(t, "the phone's Operations with the plan", phone.picker(t, sidecar.PickerOps, false),
			userPickCard{userPickQwen, "9.4×" + userPickProjected, userPickBestWhy},
			userPickCard{userPickLuna, "6.1×" + userPickProjected, "On your plans · On your ChatGPT plan"})

		// Step 4: Show all was for that one look.
		reachable("the phone's next Files and data", files, userTeeProvider, sidecar.PlanIdChatGpt)

		// Cleo picks Luna and uses it. Then OpenAI ends the login: at the next open its rows are gone but the one she
		// picked, which says why, and a run of that type asks instead of moving elsewhere.
		if err := phone.pick(sidecar.PickerFiles, files.Entry(userPickLuna)); err != nil {
			t.Fatalf("pick Luna for Files and data: %v", err)
		}
		world.answerPlan(t, "gpt-6-luna", "Forty-two boxes.")
		phone.exchange(t, ctx, phone.agent(t, ctx, "phone-files", sidecar.PickerFiles, ""), "the question Cleo types", "How many boxes does the cellar note name?", "Forty-two boxes.")
		grants := world.companies.browser.Oauth().Grants()
		if err := world.companies.browser.Oauth().EndGrant(grants[len(grants)-1].RefreshToken); err != nil {
			t.Fatal(err)
		}
		world.lapsed(func() {
			if _, err := phone.device.ask(ctx, userPickLuna, "Is the login still good?"); err == nil {
				t.Error("the phone used a login that ended")
			}
		})
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateRejected, phone.device, laptop.device)
		files = phone.picker(t, sidecar.PickerFiles, false)
		for _, row := range files.Rows {
			if slices.ContainsFunc([]*sidecar.InferModelsEntry{row.Worker, row.Mentor}, func(member *sidecar.InferModelsEntry) bool {
				return member != nil && member.Provider == sidecar.PlanIdChatGpt
			}) != (row.Id == userPickLuna) {
				t.Errorf("after the login ended the phone lists %s", row.Id)
			}
		}
		if row := files.Entry(userPickLuna); files.Pick != userPickLuna || row == nil || row.Disabled != signIn || row.Connect != sidecar.PlanIdChatGpt {
			t.Errorf("the pick whose login ended shows %+v", row)
		}
		if picks := phone.picks(t); picks[string(sidecar.PickerFiles)] != userPickLuna {
			t.Errorf("the pick moved by itself: %v", picks)
		}
		checkUserPickCards(t, "the phone's Files and data once the login ended", files, userPickCard{userPickQwen, "20×" + userPickProjected, userPickBestWhy})
		if _, err := phone.newAgent(t, ctx, "phone-after", sidecar.PickerFiles, ""); err == nil || !strings.Contains(err.Error(), sidecar.ErrInferPickRequired.Error()) {
			t.Errorf("a run on the greyed pick: %v", err)
		}
		qualification.at(t, ctx, world.userPlanWorld, 1, phone.device)

		world.checkCalls(t, ctx, closing, laptop.device, cleo.vault, userPickLuna+" plan")
		unspent()
		world.checkUnnamed(t)
		world.checkTokens(t)
		closing.finish(ctx, t)
		qualification.complete()
	})
}
