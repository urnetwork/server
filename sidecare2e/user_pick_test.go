//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PICK-1 to PICK-10: the model picker as a person's app and terminal show it, on devices that differ in what they fit, and
// the runs that take what the person picked there. The world is user_pick_fixture_test.go's, and the bench whose counts
// replace a projection user_pick_bench_test.go's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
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
			// the first device is her phone, where time runs on past her desktop's last word. The time moves for its agents
			// alone: an offer's age goes by the sequencer's time, which a clock set ahead on one device does not move
			if strings.HasSuffix(name, "-0") {
				if settings.Skill == nil {
					settings.Skill = sidecar.DefaultSkillSettings()
				}
				settings.Skill.SetClockForTest(clock)
			}
		}
		world.forbid("what a model tells Dana", "Forty-two boxes.")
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
			world.signInEach(t, ctx, plan, phone.device, desktop.device)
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
		checkUserPickCards(t, "the desktop's Chat", chat,
			userPickCard{userPickGemma26b, "64×" + userPickProjected, userPickBestWhy + " · Local · free"},
			userPickCard{userPickLuna, "51×" + userPickProjected, "On your plans · Uses your ChatGPT plan"})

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
		checkUserPickCards(t, "the phone's Chat", small,
			userPickCard{userPickLuna, "51×" + userPickProjected, userPickBestWhy},
			userPickCard{userPickQwen, "21×" + userPickProjected, userPickTeeWhy})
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
		world.forbid("what a model tells Dana", "Forty-two boxes.")
		dana := world.enrollAlone(t, ctx, "dana-pick", 2, nil)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[0], userPickPhone)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[1], userPickDesktop)
		unspent := world.watchBalance(t, ctx, phone.device)
		if err := phone.connectChatGpt(t, ctx); err != nil {
			t.Fatalf("sign in to ChatGPT on the phone: %v", err)
		}
		world.signInEach(t, ctx, sidecar.PlanIdChatGpt, phone.device, desktop.device)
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

		// Step 3: what How tags are made tells beside its own words: the app has the baseline, the day of the prices and the
		// link to the published projections with every tag, for each type, and so does her terminal.
		for _, task := range sidecar.PickerTasks() {
			tagged := 0
			for _, row := range desktop.picker(t, task, false).Rows {
				if row.Tag.Display == "" {
					continue
				}
				tagged++
				if row.Tag.Baseline != userPickBaselineName || row.Tag.Source != userPickSource || row.Tag.PriceDate != userPickPriceDate {
					t.Errorf("%s's tag for %s compares with %q, from %q at the prices of %q", row.Id, task.Label(), row.Tag.Baseline, row.Tag.Source, row.Tag.PriceDate)
				}
			}
			if tagged == 0 {
				t.Errorf("no setup has a tag for %s", task.Label())
			}
		}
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
		for _, want := range []string{"Free: no charge, electricity only", "Projected · ", userPickPrices + " · Source " + userPickSource,
			"Finishes 72% of files and data, against 91% for " + userPickBaselineName + " alone"} {
			if !strings.Contains(detail, want) {
				t.Errorf("ur models show does not say %q:\n%s", want, detail)
			}
		}
		closing.Screens().Showed(desktop.name, "ur models", listed+detail)
		closing.Screens().Says(desktop.name, "ur models", "projected", userPickSource, userPickPrices)

		// Also: with GPT-6.2 Astra the one tagged model Dana allows, no row outranks it, and still none is recommended.
		allow := func(models ...string) {
			t.Helper()
			change, err := json.Marshal(map[string][]string{"allow": models})
			if err == nil {
				err = phone.app.Models().SetSettings(string(change))
			}
			if err != nil {
				t.Fatalf("allow %v: %v", models, err)
			}
		}
		allow("local-*", userPickAstra)
		alone := phone.picker(t, sidecar.PickerFiles, false)
		if ids := userPickIds(alone.Rows); !slices.Equal(ids, []string{userPickGemmaE2b, userPickAstra}) {
			t.Errorf("with GPT-6.2 Astra alone allowed the phone lists %v", ids)
		} else if row := alone.Entry(userPickAstra); row.Tag.Display != "0.46×"+userPickProjected || row.Rank != 1 || row.Why != "" || row.Disabled != "" {
			t.Errorf("GPT-6.2 Astra alone reads %+v", row)
		}
		checkUserPickCards(t, "the phone's Files and data with GPT-6.2 Astra alone", alone)
		phone.show(t, "Files and data with GPT-6.2 Astra alone", alone)
		closing.Screens().Says(phone.name, "Files and data with GPT-6.2 Astra alone", "0.46×"+userPickProjected)
		allow("*")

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

// PICK-2's page How tags are made (T47) in every language the apps have. Its words are the apps' own and no part of the
// server's module: UR_SITE1_FRONTEND_ROOT names the site's checkout and the localizations checkout is beside it, as for
// TEE-14. What the page takes from the sdk, the day of the prices and the link, is TestE2eUserPick2's.
func TestE2eUserPick2Strings(t *testing.T) {
	if os.Getenv("SIDECAR_E2E_CHAOS") == "1" {
		t.Skip("PICK-2's strings are the release's texts, and no service is called that a chaos run could cut: not run")
	}
	qualification := readUserPlanQualification(t, "PICK-2", 1, "hosted")
	frontend := os.Getenv("UR_SITE1_FRONTEND_ROOT")
	if frontend == "" {
		t.Skip("the apps' strings need UR_SITE1_FRONTEND_ROOT, a site checkout with the localizations checkout beside it: not run")
	}
	locales, _ := teePhrases(t)
	// one string of the apps, by language
	words := func(id string) map[string]string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(filepath.Dir(frontend), "localizations", "keys", id+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		key := struct{ Localizations map[string]string }{}
		if err := yaml.Unmarshal(data, &key); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		for locale := range locales {
			if strings.TrimSpace(key.Localizations[locale]) == "" {
				t.Errorf("%s says nothing in %s", id, locale)
			}
		}
		return key.Localizations
	}
	if title := words("picker_method")["en"]; title != "How tags are made" {
		t.Errorf("the page is headed %q", title)
	}
	if chip := words("picker_projected")["en"]; chip != "projected" {
		t.Errorf("the chip beside a projected tag reads %q", chip)
	}

	// what N× means and against what, where a projected tag comes from, and how one is measured
	explanation, settings := words("picker_explanation"), sidecar.DefaultPickerSettings()
	tasks, rounds := strconv.Itoa(settings.TaskCount), strconv.Itoa(settings.RoundCount)
	for _, want := range []string{"N× compares finished work for the money and time spent with " + userPickBaselineName + " working alone.",
		"Projections use published results and release prices.", "Measurements use " + tasks + " tasks run " + rounds + " times each."} {
		if !strings.Contains(explanation["en"], want) {
			t.Errorf("the page does not say %q: %q", want, explanation["en"])
		}
	}
	// Arabic and Persian write counts this small out, each with what it counts. A count without its word here is asked for
	// in digits, so other settings need other texts.
	counted := map[string]map[string]string{
		"ar": {"8": "ثماني مهام", "3": "ثلاث مرات"},
		"fa": {"8": "هشت کار", "3": "سه بار"},
	}
	for locale := range locales {
		for _, want := range []string{"N×", userPickBaselineName, tasks, rounds} {
			if word := counted[locale][want]; word != "" {
				want = word
			}
			if !strings.Contains(explanation[locale], want) {
				t.Errorf("the page in %s leaves out %q: %q", locale, want, explanation[locale])
			}
		}
	}

	// the seven types, each by the name the picker gives it and with what it covers, which no two share
	named := map[string]sidecar.PickerTask{}
	for _, task := range sidecar.PickerTasks() {
		names, covers := words("picker_"+string(task)), words("picker_"+string(task)+"_example")
		if names["en"] != task.Label() {
			t.Errorf("the page calls %s %q, and the picker %q", task, names["en"], task.Label())
		}
		for locale := range locales {
			for _, text := range []string{names[locale], covers[locale]} {
				if other, found := named[locale+" "+text]; found {
					t.Errorf("%s says %q of both %s and %s", locale, text, other, task)
				}
				named[locale+" "+text] = task
			}
		}
	}
	qualification.complete()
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
		world.forbid("the type of Dana's run", string(sidecar.PickerQuickFix), string(sidecar.PickerHardBug))
		world.forbid("Dana's program", nightly, userPickNightly)
		world.forbid("what a model tells Dana", "One test failed last night.", "Pin its seed.", "Then run it ten times.", "The label is right now.", "Try it on its own.", "Three makers agree.")
		dana := world.enrollAlone(t, ctx, "dana-types", 2, nil)
		// a schedule's approval is hers to give, on a device of hers
		world.savePolicy(t, ctx, dana, `{"evidenceDefault":["device"]}`)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[0], userPickDesktop)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[1], userPickPhone)
		unspent := world.watchBalance(t, ctx, desktop.device)
		if err := desktop.connectChatGpt(t, ctx); err != nil {
			t.Fatalf("sign in to ChatGPT on the desktop: %v", err)
		}
		world.signInEach(t, ctx, sidecar.PlanIdChatGpt, desktop.device, phone.device)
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
			userPickCard{userPickSol, "2.2×" + userPickProjected, "On your plans · Uses your ChatGPT plan"})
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
	runUserPickOn(t, sidecart3.T3WorldStoreLocal, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		world.forbid("what a model tells Sam", "The lock is taken twice.", "Release it first.", "I drew a plan.", "The shelves are listed.")
		sam := world.enrollCommunity(t, ctx, "sam-pick", 2)
		laptop := world.seat(t, ctx, closing, "sam's laptop", sam.devices[0], userPickLaptop)
		phone := world.seat(t, ctx, closing, "sam's phone", sam.devices[1], userPickPhone)
		unspent := world.watchBalance(t, ctx, laptop.device)
		if err := laptop.connectChatGpt(t, ctx); err != nil {
			t.Fatalf("sign in to ChatGPT on the laptop: %v", err)
		}
		world.signInEach(t, ctx, sidecar.PlanIdChatGpt, laptop.device, phone.device)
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

		// Holds: the person may name what the picker greys or hides. The greyed model answers a turn of Big builds, and so
		// does the hidden pair, whose mentor reads the answer, once Sam has read that it can't do them.
		laptop.answerLocal(t, userPickGemmaE4b, "I drew a plan.")
		laptop.workspace(t)
		named, err := laptop.console(t, ctx, cli, "I drew a plan.", "Build the cellar inventory.",
			"--agent=laptop-build", "--task="+string(sidecar.PickerBuild), "--model="+userPickGemmaE4b)
		if err != nil {
			t.Errorf("ur harness on the greyed model Sam named: %v\n%s", err, named)
		}
		laptop.answerLocal(t, userPickGemmaE4b, "The shelves are listed.")
		world.answer(t, userPickQwenBig, "PASS")
		hidden, err := cli.planConverse(t, ctx, []userPlanStep{
			{prompt: "Use this combination for the new run?", answer: "y"},
			{prompt: "Type to prompt", answer: "List the cellar's shelves. " + world.T3().Net().Capture().CanaryText("a prompt to the hidden pair"),
				act: func(string) { laptop.checkRunning(t, "laptop-pair", sidecar.PickerBuild, userPickGemmaE4b) }},
			{prompt: "The shelves are listed."}, {prompt: "mentor 1 consults", answer: "/quit"},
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

		world.checkCalls(t, ctx, closing, phone.device, sam.vault, userPickLuna+" plan", userPickLuna+" plan", userPickGemmaE4b+" local",
			userPickGemmaE4b+" local", userPickQwenBig+" tee")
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
		// the same of her laptop
		noLaptop = "Needs 48 GiB of memory; this laptop has 16"
	)
	qualification := readUserPlanQualification(t, "PICK-5", 2, "hosted")
	closing := newCaseClose(t, "PICK-5", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		world.forbid("what a model tells Cleo", "Forty-two boxes.")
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
		if row := laptop.picker(t, sidecar.PickerFiles, true).Entry(userPickGemma26b); row == nil || row.Disabled != noLaptop {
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
		world.signInEach(t, ctx, sidecar.PlanIdChatGpt, phone.device, laptop.device)
		phone.awaitRows(t, ctx, userPickLuna, userPickSol, userPickAstra)
		qualification.at(t, ctx, world.userPlanWorld, 0, phone.device)
		files = phone.picker(t, sidecar.PickerFiles, false)
		checkUserPickCards(t, "the phone's Files and data with the plan", files,
			userPickCard{userPickLuna, "33×" + userPickProjected, userPickBestWhy},
			userPickCard{userPickQwen, "20×" + userPickProjected, userPickTeeWhy})
		checkUserPickCards(t, "the phone's Operations with the plan", phone.picker(t, sidecar.PickerOps, false),
			userPickCard{userPickQwen, "9.4×" + userPickProjected, userPickBestWhy},
			userPickCard{userPickLuna, "6.1×" + userPickProjected, "On your plans · Uses your ChatGPT plan"})

		// Step 4: Show all was for that one look. The terminal keeps it as a switch, which the next open finds off.
		reachable("the phone's next Files and data", files, userTeeProvider, sidecar.PlanIdChatGpt)
		laptop.workspace(t)
		window := laptop.window(t, ctx, laptop.terminal(t, ctx), "laptop-look")
		window.open(ctx, t, "Model")
		for _, on := range []bool{false, true} {
			screen := laptop.awaitShowAll(t, ctx, window, sidecar.PickerChat, on)
			for _, reason := range []string{noGrok, noLaptop} {
				if screen.holds(reason) != on {
					t.Errorf("the terminal's list with Show all %t: %q shown is %t\n%s", on, reason, !on, screen)
				}
			}
			laptop.turnShowAll(t, ctx, window)
		}
		closing.Screens().Says(laptop.name, window.agent+"'s Show all", noGrok, noLaptop)
		laptop.awaitShowAll(t, ctx, window, sidecar.PickerChat, false)
		window.press(t, userPar12Escape)
		window.await(ctx, t, "the prompt again", func(screen *userPar12Screen) bool { return screen.prompt() == "> " })
		window.open(ctx, t, "Model")
		if screen := laptop.awaitShowAll(t, ctx, window, sidecar.PickerChat, false); screen.holds(noGrok) {
			t.Errorf("the terminal's next open lists what Cleo can't run:\n%s", screen)
		}
		window.press(t, userPar12Escape)
		window.await(ctx, t, "the prompt again", func(screen *userPar12Screen) bool { return screen.prompt() == "> " })
		window.leave(ctx, t)

		// Cleo picks Luna and uses it. Then OpenAI ends the login: at the next open its rows are gone but the one she
		// picked, which says why, and a run of that type asks instead of moving elsewhere.
		if err := phone.pick(sidecar.PickerFiles, files.Entry(userPickLuna)); err != nil {
			t.Fatalf("pick Luna for Files and data: %v", err)
		}
		world.answerPlan(t, "gpt-6-luna", "Forty-two boxes.")
		phone.exchange(t, ctx, phone.agent(t, ctx, "phone-files", sidecar.PickerFiles, ""), "the question Cleo types", "How many boxes does the cellar note name?", "Forty-two boxes.")
		// the phone's, which was the first: the laptop has one of its own
		if err := world.companies.browser.Oauth().EndGrant(world.companies.browser.Oauth().Grants()[0].RefreshToken); err != nil {
			t.Fatal(err)
		}
		world.lapsed(func() {
			if _, err := phone.device.ask(ctx, userPickLuna, "Is the login still good?"); err == nil {
				t.Error("the phone used a login that ended")
			}
		})
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateRejected, phone.device)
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

const (
	userPickTeamFloor  = "Your team allows models in a TEE or on your device"
	userPickTeeOnly    = "Not private is off"
	userPickSignInGrok = "Sign in to Grok to use it"
	// what the terminal asks before it saves a choice of models, and before a pick, which it names the task type of
	userPickSetPrompt = "set the models key?"
	userPickAsks      = "Pick this for "
)

// Holds a picker to a privacy floor on every type: only the device's models and verified hardware are listed and
// recommended, what the floor takes out is greyed with reason under Show all, and no pair shows better privacy than its
// weaker member. Returns the views it read, without Show all.
func (self *userPickSeat) checkFloor(t testing.TB, rule sidecar.ComputeModelRule, reason string) []*sidecar.InferPicker {
	t.Helper()
	views := []*sidecar.InferPicker{}
	groups := []string{userPickOnDevice, userPickInTee, userPickPlans, userPickSeen}
	for _, task := range sidecar.PickerTasks() {
		where := self.name + "'s " + task.Label()
		view, all := self.picker(t, task, false), self.picker(t, task, true)
		views = append(views, view)
		for _, row := range view.Rows {
			if row.Group != userPickOnDevice && row.Group != userPickInTee {
				t.Errorf("%s lists %s under %s", where, row.Id, row.Group)
			}
		}
		for _, id := range view.Recommendations {
			row := view.Entry(id)
			for _, member := range []*sidecar.InferModelsEntry{row.Worker, row.Mentor} {
				if member != nil && (member.RefusedBy != "" || member.Unavailable != "" || member.Kind != sidecar.InferCatalogKindLocal && member.Kind != sidecar.InferCatalogKindTee) {
					t.Errorf("%s recommends %s, whose %s is refused: %q", where, id, member.Name, member.Unavailable)
				}
			}
		}
		greyed := 0
		for _, row := range all.Rows {
			if row.Mentor != nil {
				worker, mentor := all.Entry(row.Worker.Name), all.Entry(row.Mentor.Name)
				if worker == nil || mentor == nil {
					t.Errorf("%s lists %s and not its members", where, row.Id)
				} else if weaker := max(slices.Index(groups, worker.Group), slices.Index(groups, mentor.Group)); slices.Index(groups, row.Group) != weaker {
					t.Errorf("%s has %s under %s, and its members under %s and %s", where, row.Id, row.Group, worker.Group, mentor.Group)
				} else if sees := strings.Contains(row.Privacy, " sees "); sees != (slices.Index(groups, userPickPlans) <= weaker) {
					t.Errorf("%s says of %s, whose members are under %s and %s, %q", where, row.Id, worker.Group, mentor.Group, row.Privacy)
				}
			}
			if row.Group != userPickPlans && row.Group != userPickSeen {
				continue
			}
			greyed++
			refused := row.Worker
			if refused.RefusedBy == "" && row.Mentor != nil {
				refused = row.Mentor
			}
			// a device that can't hold the pair's own model says that first
			if fits := row.Worker.RefusedBy != "" || row.Worker.Unavailable == ""; view.Entry(row.Id) != nil || refused.RefusedBy != rule || fits && row.Disabled != reason {
				t.Errorf("%s has %s under Show all as %q, refused by %q, want %q by %q", where, row.Id, row.Disabled, refused.RefusedBy, reason, rule)
			}
		}
		if greyed == 0 {
			t.Errorf("%s greys nothing under Show all", where)
		}
	}
	return views
}

// Asks the device's router for each of ids, which it must refuse by rule.
func (self *userPickSeat) checkRefused(t testing.TB, ctx context.Context, rule sidecar.ComputeModelRule, ids ...string) {
	t.Helper()
	for _, id := range ids {
		_, err := self.device.ask(ctx, id, "Is anyone there?")
		var refused *sidecar.InferError
		if !errors.As(err, &refused) || refused.Reason != string(rule) {
			t.Errorf("%s's router answers %s with %v, want it refused by %s", self.name, id, err, rule)
		}
	}
}

// Has every model the device's views recommend answer a call: none is one the router would refuse.
func (self *userPickSeat) askRecommended(t testing.TB, ctx context.Context, views []*sidecar.InferPicker) {
	t.Helper()
	asked := map[string]bool{}
	for _, view := range views {
		for _, id := range view.Recommendations {
			for _, member := range []*sidecar.InferModelsEntry{view.Entry(id).Worker, view.Entry(id).Mentor} {
				if member == nil || asked[member.Name] {
					continue
				}
				asked[member.Name] = true
				if member.Kind == sidecar.InferCatalogKindLocal {
					self.answerLocal(t, member.Name, "Here.")
				} else {
					self.world.answer(t, member.Name, "Here.")
				}
				if text, err := self.device.ask(ctx, member.Name, "Is anyone there?"); err != nil || text != "Here." {
					t.Errorf("%s recommends %s, which answers %q: %v", self.name, member.Name, text, err)
				}
			}
		}
	}
	if len(asked) == 0 {
		t.Errorf("%s recommends nothing", self.name)
	}
}

// Waits until the device's app has done to its settings what another device of the person's saved.
func (self *userPickSeat) awaitSettings(t testing.TB, ctx context.Context, what string, holds func(settings *sidecar.InferModelsSettings) bool) {
	t.Helper()
	awaitUserHelp(t, ctx, self.name+"'s settings with "+what, func() bool {
		return holds(readUserBotAgentsJson[sidecar.InferModelsSettings](t, func() (string, error) { return self.app.Models().Settings() }))
	})
}

// The answered calls in the person's record, as this device reads them: each model and its route.
func (self *userPickSeat) answeredCalls(t testing.TB, ctx context.Context, vault sidecar.Id) []string {
	t.Helper()
	calls := []string{}
	for _, call := range self.device.modelCalls(t, ctx, vault) {
		if 0 < call.GetOutputTokens() {
			calls = append(calls, call.GetModel()+" "+call.GetRoute())
		}
	}
	return calls
}

// Dana lets no model see her work but in verified hardware, and Ana's team lets none of its members choose one that
// does. Both narrow what the picker lists and what it recommends alike.
func TestE2eUserPick6(t *testing.T) {
	const (
		asks      = userPickAsks + "Files and data?"
		mentored  = userPickQwen + userPickMentor + userPickSol
		inTee     = userPickQwen + userPickMentor + userPickQwenBig
		disclosed = "ChatGPT receives the synthetic task, answer and evidence."
		// why acme's members have no remote model once no TEE provider is past its gate: the floor refuses all that is left
		noRemote = "below the network's assurance floor AP"
	)
	allowed := []string{userTeeProvider, sidecar.PlanIdChatGpt, "engy"}
	qualification := readUserPlanQualification(t, "PICK-6", 2, "hosted")
	closing := newCaseClose(t, "PICK-6", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		acme := world.newTeam(t, ctx, "acme")
		saveUserModelPolicy(t, ctx, acme, acme.Owner.Devices()[0], sidecar.ComputeLabelNone, allowed...)
		bo := world.enroll(t, ctx, acme, "bo-floor", 2, nil)
		dana := world.enrollAlone(t, ctx, "dana-floor", 2, nil)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[0], userPickDesktop)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[1], userPickPhone)
		unspent := world.watchBalance(t, ctx, desktop.device)
		if err := desktop.connectChatGpt(t, ctx); err != nil {
			t.Fatalf("sign in to ChatGPT on the desktop: %v", err)
		}
		world.signInEach(t, ctx, sidecar.PlanIdChatGpt, desktop.device, phone.device)
		hidden := []string{userPickLuna, userPickSol, userPickAstra, userPickEngy}
		for _, seat := range []*userPickSeat{desktop, phone} {
			seat.awaitRows(t, ctx, append([]string{userPickQwen, userPickQwenBig}, hidden...)...)
			if view := seat.picker(t, sidecar.PickerFiles, false); view.Entry(mentored) == nil || view.Entry(inTee) == nil || view.Entry(mentored).Group != userPickPlans ||
				view.Entry(inTee).Group != userPickInTee {
				t.Errorf("%s lists %v on Files and data", seat.name, userPickIds(view.Rows))
			}
		}
		qualification.at(t, ctx, world.userPlanWorld, 0, desktop.device)

		// Step 1: TEE only, turned on at the desktop's terminal, holds on both devices.
		cli := desktop.terminal(t, ctx)
		cli.confirm(t, ctx, userPickSetPrompt, "models", "set", "--tee-only=on")
		for _, seat := range []*userPickSeat{desktop, phone} {
			seat.awaitSettings(t, ctx, "TEE only on", func(settings *sidecar.InferModelsSettings) bool { return settings.TeeOnly })
			views := seat.checkFloor(t, sidecar.ComputeModelRuleTeeOnly, userPickTeeOnly)
			if view := seat.picker(t, sidecar.PickerFiles, false); view.Entry(mentored) != nil || view.Entry(inTee) == nil || view.Entry(inTee).Group != userPickInTee {
				t.Errorf("under TEE only %s lists %v on Files and data", seat.name, userPickIds(view.Rows))
			}
			seat.checkRefused(t, ctx, sidecar.ComputeModelRuleTeeOnly, hidden...)
			seat.askRecommended(t, ctx, views)
		}

		// Step 2: what each device then leads with. Neither says "Most private" of the row that already is Best.
		files := phone.picker(t, sidecar.PickerFiles, false)
		checkUserPickCards(t, "the phone's Files and data", files, userPickCard{id: userPickQwen, tag: "20×" + userPickProjected, why: userPickBestWhy})
		if row := files.Rows[0]; row.Id != userPickGemmaE2b || row.Group != userPickOnDevice || row.Price != userPickLocalPrice || row.Tag.Display != "" || row.Tag.Status != userPickNoTag {
			t.Errorf("the phone's own model shows %+v", row)
		}
		phone.show(t, "Files and data under TEE only", files)
		closing.Screens().Says(phone.name, "Files and data under TEE only", userPickLocalPrice, userPickNoTag, "20×"+userPickProjected)
		files = desktop.picker(t, sidecar.PickerFiles, false)
		checkUserPickCards(t, "the desktop's Files and data", files,
			userPickCard{id: userPickGemma26b, tag: "35×" + userPickProjected, why: userPickBestWhy + " · Local · free"})
		if row := files.Entry(userPickGemma26b); row == nil || row.Price != userPickLocalPrice || !row.Own {
			t.Errorf("the desktop's own model shows %+v", row)
		}
		if err := phone.pick(sidecar.PickerFiles, phone.picker(t, sidecar.PickerFiles, false).Entry(userPickQwen)); err != nil {
			t.Fatalf("pick %s on the phone: %v", userPickQwen, err)
		}
		world.answer(t, userPickQwen, "Forty-two boxes.")
		phone.exchange(t, ctx, phone.agent(t, ctx, "phone-files", sidecar.PickerFiles, ""), userPickQuestion, "How many boxes does the cellar note name?", "Forty-two boxes.")
		phone.flush(t, ctx)

		// Step 3: TEE only off, and the pair whose mentor is OpenAI's. Its row names what OpenAI sees, and nothing is saved
		// before Dana has read OpenAI's line and said yes, once.
		if err := desktop.app.Models().SetSettings(`{"tee_only":false}`); err != nil {
			t.Fatalf("turn TEE only off: %v", err)
		}
		row := desktop.picker(t, sidecar.PickerFiles, false).Entry(mentored)
		if row == nil || !row.Acknowledge || !strings.Contains(row.Privacy, "OpenAI sees what it reviews") || row.Mentor.DisclosureId != sidecar.PlanDisclosureId(sidecar.PlanIdChatGpt) ||
			!strings.Contains(row.Mentor.DisclosureLine, disclosed) {
			t.Fatalf("the pair to pick: %+v", row)
		}
		unchanged := func(when string) {
			t.Helper()
			if picks := desktop.picks(t); len(picks) != 1 || picks[string(sidecar.PickerFiles)] != userPickQwen {
				t.Errorf("%s the picks are %v", when, picks)
			}
		}
		if err := desktop.app.Models().SetPick(string(sidecar.PickerFiles), mentored, false); err == nil || !strings.Contains(err.Error(), "review the mentor's disclosure") {
			t.Errorf("the app set a mentor nobody was shown: %v", err)
		}
		unchanged("with the disclosure unread")
		pick := []string{"models", "set", "--task=" + string(sidecar.PickerFiles), "--pick=" + mentored}
		asked, _ := cli.planConverse(t, ctx, []userPlanStep{{prompt: asks, answer: "n"}}, pick...)
		if strings.Count(asked, asks) != 1 || !strings.Contains(asked, "OpenAI sees what it reviews") || !strings.Contains(strings.Join(strings.Fields(asked), " "), disclosed) {
			t.Errorf("the terminal asks:\n%s", asked)
		}
		closing.Screens().Showed(desktop.name, "ur models set", asked)
		closing.Screens().Says(desktop.name, "ur models set", "OpenAI sees what it reviews")
		unchanged("after Dana's no")
		cli.confirm(t, ctx, asks, pick...)
		for _, seat := range []*userPickSeat{desktop, phone} {
			seat.awaitSettings(t, ctx, "the pair", func(settings *sidecar.InferModelsSettings) bool {
				return !settings.TeeOnly && settings.Picks[string(sidecar.PickerFiles)] == mentored
			})
		}
		qualification.at(t, ctx, world.userPlanWorld, 1, desktop.device)

		// Step 4: in acme Bo has his own plan and a seller that sees the work to pick from, until Ana raises the floor to
		// AP. Then none of his devices lists either.
		members := []*userPickSeat{
			world.seat(t, ctx, closing, "bo's phone", bo.devices[0], userPickPhone),
			world.seat(t, ctx, closing, "bo's laptop", bo.devices[1], userPickLaptop),
		}
		if err := members[0].connectChatGpt(t, ctx); err != nil {
			t.Fatalf("sign in to ChatGPT on Bo's phone: %v", err)
		}
		world.signInEach(t, ctx, sidecar.PlanIdChatGpt, bo.devices...)
		for _, seat := range members {
			seat.awaitRows(t, ctx, append([]string{userPickQwen, userPickQwenBig}, hidden...)...)
		}
		saveUserModelPolicy(t, ctx, acme, acme.Owner.Devices()[0], sidecar.ComputeLabelAp, allowed...)
		for _, seat := range members {
			awaitUserHelp(t, ctx, seat.name+"'s picker under Ana's floor", func() bool {
				return seat.picker(t, sidecar.PickerChat, false).Entry(userPickLuna) == nil
			})
			views := seat.checkFloor(t, sidecar.ComputeModelRuleFloor, userPickTeamFloor)
			seat.checkRefused(t, ctx, sidecar.ComputeModelRuleFloor, hidden...)
			seat.askRecommended(t, ctx, views)
		}
		all := members[0].picker(t, sidecar.PickerFiles, true)
		members[0].show(t, "Files and data under Show all", all)
		closing.Screens().Says(members[0].name, "Files and data under Show all", userPickTeamFloor)

		// Also: no TEE provider is past its gate, so the members keep their own models and read why there is no other.
		policy := *world.policy.Policy
		policy.Version++
		providers := []*sidecar.ComputePolicyProvider{}
		for _, provider := range policy.Providers {
			gated := *provider
			gated.Models = []*sidecar.ComputePolicyModel{}
			providers = append(providers, &gated)
		}
		policy.Providers = providers
		publishUserPlanPolicy(t, world.directComputeWorld, &policy)
		for index, seat := range members {
			if err := seat.device.policy.Fetcher.Fetch(ctx); err != nil {
				t.Fatalf("%s verifies the policy: %v", seat.name, err)
			}
			awaitUserHelp(t, ctx, seat.name+"'s picker without a TEE model", func() bool {
				return seat.picker(t, sidecar.PickerFiles, false).Entry(userPickQwen) == nil
			})
			view := seat.picker(t, sidecar.PickerFiles, false)
			if own := userPickGroup(view, userPickOnDevice); len(own) == 0 || len(own) != len(view.Rows) || view.RemoteUnavailable != noRemote {
				t.Errorf("%s lists %v and says %q", seat.name, userPickIds(view.Rows), view.RemoteUnavailable)
			}
			if index == 0 {
				listed := seat.terminal(t, ctx).planRun(t, ctx, "models", "--task="+string(sidecar.PickerFiles))
				closing.Screens().Showed(seat.name, "ur models", listed)
				closing.Screens().Says(seat.name, "ur models", "no remote model: "+noRemote, userPickLocalPrice)
			}
		}

		world.checkCalls(t, ctx, closing, desktop.device, dana.vault, userPickQwen+" tee")
		unspent()
		world.checkUnnamed(t)
		world.checkTokens(t)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// Keeps a program of the person's on this desktop, without a schedule, and opens the desktop's app over its daemon.
func (self *userPickSeat) keepProgram(t testing.TB, ctx context.Context, cli *userGatewayCli, name string, task sidecar.PickerTask, model string) *userPickProgram {
	t.Helper()
	store, err := self.device.Sidecar().ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	program := &userPickProgram{id: sidecar.NewId(), name: name, app: openUserCache9App(t, cli)}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Source: sidecar.RecordSourceApprover, Confirmed: true, Program: &sidecar.Program{
		Id: program.id, Kind: sidecar.ProgramKindPrompt, Name: name, Description: "Runs the night's tests", Entry: name, Trusted: true,
		Agents: []sidecar.ProgramAgent{{Role: "Tester", Spec: sidecar.HarnessAgentSpec{
			Name: name, Profile: sidecar.HarnessProfileLocal, Model: model, Task: string(task), Instructions: "Say which of last night's tests failed.",
			// turns off the independent review every program starts with (§49.10), which IREV's cases read
			Tools: []string{"read"}, Reviewer: &sidecar.HarnessReviewer{Model: "auto"}, Hedge: sidecar.HarnessHedgeOff,
		}}},
	}}); err != nil {
		t.Fatalf("keep %s: %v", name, err)
	}
	self.flush(t, ctx)
	return program
}

// Opens ur harness on a terminal where no run can start before a model is picked, checks that it says so and lists
// each of texts, and leaves it with Escape, which starts nothing.
func (self *userPickSeat) declinePick(t testing.TB, ctx context.Context, cli *userGatewayCli, texts []string, args ...string) {
	t.Helper()
	terminal := openTmplTerminal(ctx, t, cli.command(ctx, cli.executable, append([]string{"harness"}, args...)...))
	shown := terminal.awaits(t, "the picker before the run", append([]string{sidecar.ErrInferPickRequired.Error()}, texts...)...)
	self.closing.Screens().Showed(self.name, "ur harness before a pick", shown)
	self.closing.Screens().Says(self.name, "ur harness before a pick", sidecar.ErrInferPickRequired.Error())
	terminal.keys(t, userParKeyEscape)
	terminal.end(t)
}

// Whether err is the app's word that a run needs a pick first. The app's Harness is the daemon's, so it comes as the text
// the person reads and as no error of this process.
func userPickAsksFirst(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), sidecar.ErrInferPickRequired.Error())
}

// The device's open agents.
func (self *userPickSeat) agents(t testing.TB) []string {
	t.Helper()
	harness, err := self.device.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, agent := range harness.Agents() {
		names = append(names, agent.Name())
	}
	return names
}

// What a person picks for a type holds on every device of theirs, a program keeps its own, and a run with neither takes
// the free model the device fits or asks. Nothing but the person writes a pick.
func TestE2eUserPick7(t *testing.T) {
	const (
		nightly = "nightly-tests"
		backed  = userPickQwen + userPickFallback + userPickGrokBig
		hard    = string(sidecar.PickerHardBug)
	)
	tiny := userPickPhone
	tiny.MemoryByteCount = 4 * userPickGib
	qualification := readUserPlanQualification(t, "PICK-7", 2, "hosted")
	closing := newCaseClose(t, "PICK-7", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		dana := world.enrollAlone(t, ctx, "dana-sticky", 2, nil)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[0], userPickDesktop)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[1], userPickPhone)
		unspent := world.watchBalance(t, ctx, desktop.device)
		if err := desktop.connectGrok(t, ctx); err != nil {
			t.Fatalf("sign in to Grok on the desktop: %v", err)
		}
		world.signInEach(t, ctx, sidecar.PlanIdGrok, desktop.device, phone.device)
		for _, seat := range []*userPickSeat{desktop, phone} {
			seat.awaitRows(t, ctx, userPickQwen, userPickQwenBig, userPickGrok, userPickGrokBig)
		}
		qualification.at(t, ctx, world.userPlanWorld, 0, desktop.device)

		// Holds: what a type recommends is no run's model before Dana picks it.
		if view := phone.picker(t, sidecar.PickerHardBug, false); view.Pick != "" || len(view.Recommendations) == 0 || view.Entry(view.Recommendations[0]).Local {
			t.Errorf("before a pick the phone's Hard bugs has %q picked and recommends %v", view.Pick, view.Recommendations)
		}
		phone.answerLocal(t, userPickGemmaE2b, "The lock is taken twice.")
		phone.exchange(t, ctx, phone.agent(t, ctx, "phone-unpicked", sidecar.PickerHardBug, ""), "the bug Dana describes", "Why does the cellar door jam?", "The lock is taken twice.")
		phone.checkRunning(t, "phone-unpicked", sidecar.PickerHardBug, userPickGemmaE2b)

		// Step 1: a pick on the desktop is the phone's too.
		row := desktop.picker(t, sidecar.PickerHardBug, false).Entry(backed)
		if row == nil || row.Name != userPickQwen+" with "+userPickGrokBig+" as backup" {
			t.Fatalf("the pair to pick for Hard bugs: %+v", row)
		}
		if err := desktop.pick(sidecar.PickerHardBug, row); err != nil {
			t.Fatalf("pick %s: %v", backed, err)
		}
		picked := func(settings *sidecar.InferModelsSettings) bool {
			return maps.Equal(settings.Picks, map[string]string{hard: backed})
		}
		phone.awaitSettings(t, ctx, "the desktop's pick", picked)
		for _, task := range sidecar.PickerTasks() {
			want := map[sidecar.PickerTask]string{sidecar.PickerHardBug: backed}[task]
			if view := phone.picker(t, task, false); view.Pick != want || want != "" && view.Entry(want) == nil {
				t.Errorf("the phone's %s has %q picked, want %q", task.Label(), view.Pick, want)
			}
		}
		world.answer(t, userPickQwen, "Release it first.")
		phone.exchange(t, ctx, phone.agent(t, ctx, "phone-bug", sidecar.PickerHardBug, ""), "the bug Dana describes again", "And the fix?", "Release it first.")
		phone.checkRunning(t, "phone-bug", sidecar.PickerHardBug, userPickQwen)
		phone.flush(t, ctx)

		// Step 2: the program's own model, set in its settings, is what its runs take.
		desktop.workspace(t)
		cli := desktop.consoleTerminal(t, ctx)
		program := desktop.keepProgram(t, ctx, cli, nightly, sidecar.PickerHardBug, userPickQwen)
		before := program.page(t).Pick
		if before == nil || before.Id != userPickQwen {
			t.Fatalf("the settings of %s show %+v", nightly, before)
		}
		if err := program.app.Programs().SetPick(program.id.String(), before.Version.String(), hard, userPickQwenBig, true); err != nil {
			t.Fatalf("set the model of %s: %v", nightly, err)
		}
		if after := program.page(t).Pick; after == nil || after.Id != userPickQwenBig || after.Task != hard {
			t.Errorf("the settings of %s show %+v", nightly, after)
		}
		held := world.answerHeld(t, userPickQwenBig, "No test failed.")
		defer held.Release()
		if _, err := program.app.Programs().Run(program.id.String(), "{}"); err != nil {
			t.Fatalf("run %s: %v", nightly, err)
		}
		select {
		case <-held.Reached():
		case <-ctx.Done():
			t.Fatalf("%s made no call: %v", nightly, ctx.Err())
		}
		desktop.checkRunning(t, nightly, sidecar.PickerHardBug, userPickQwenBig)
		held.Release()
		userRecoveryWait(ctx, t, "the end of "+nightly, func() (bool, error) {
			runs := program.page(t).Runs
			return len(runs) == 1 && !runs[0].Running, errors.New("the run goes on")
		})
		if picks := desktop.picks(t); !maps.Equal(picks, map[string]string{hard: backed}) {
			t.Errorf("the program's model changed Dana's picks to %v", picks)
		}
		desktop.flush(t, ctx)
		plans := len(world.companies.chat.Requests()) + userPlanGrokRequests(world.userPlanWorld)

		// Step 3: Sam has picked nothing. His phone's own model answers, and a phone that fits none asks first.
		sam := world.enrollAlone(t, ctx, "sam-first", 2, nil)
		first := world.seat(t, ctx, closing, "sam's phone", sam.devices[0], userPickPhone)
		small := world.seat(t, ctx, closing, "sam's small phone", sam.devices[1], tiny)
		first.awaitRows(t, ctx, userPickGemmaE2b, userPickQwen)
		first.answerLocal(t, userPickGemmaE2b, "Hello, Sam.")
		remote := len(world.chutes.Calls())
		chat := first.agent(t, ctx, "first-chat", "", "")
		if warnings := first.exchange(t, ctx, chat, "Sam's first words", "Hello.", "Hello, Sam."); len(warnings) != 0 {
			t.Errorf("Sam's first chat warned %q", warnings)
		}
		first.checkRunning(t, "first-chat", sidecar.PickerChat, userPickGemmaE2b)
		first.flush(t, ctx)
		small.awaitRows(t, ctx, userPickQwen, userPickQwenBig)
		if _, err := small.newAgent(t, ctx, "small-chat", "", ""); !userPickAsksFirst(err) {
			t.Errorf("a phone that fits no model opened a chat: %v", err)
		}
		small.declinePick(t, ctx, small.consoleTerminal(t, ctx), []string{userPickQwen})
		if open := small.agents(t); len(open) != 0 {
			t.Errorf("before a pick the small phone runs %v", open)
		}
		if calls := len(world.chutes.Calls()); calls != remote {
			t.Errorf("Sam's phones called Chutes %d times before a pick", calls-remote)
		}
		if err := small.pick(sidecar.PickerChat, small.picker(t, "", false).Entry(userPickQwen)); err != nil {
			t.Fatalf("pick %s on the small phone: %v", userPickQwen, err)
		}
		world.answer(t, userPickQwen, "Hello again.")
		small.exchange(t, ctx, small.agent(t, ctx, "small-chat", "", ""), "Sam's words on the small phone", "Hello.", "Hello again.")
		small.checkRunning(t, "small-chat", sidecar.PickerChat, userPickQwen)
		small.flush(t, ctx)
		if calls, want := first.answeredCalls(t, ctx, sam.vault), []string{userPickGemmaE2b + " local", userPickQwen + " tee"}; !slices.Equal(calls, want) {
			t.Errorf("Sam's record holds %v, want %v", calls, want)
		}

		// Holds: no process of a harness, no command without the person's terminal and no tool writes a pick.
		chosen := []string{"models", "set", "--task=" + string(sidecar.PickerChat), "--pick=" + userPickQwenBig}
		if output, err := runUserCliWithoutTty(cli.command(ctx, cli.executable, chosen...)); err == nil || !strings.Contains(string(output), "needs a terminal") {
			t.Errorf("without a terminal ur %v answered %v:\n%s", chosen, err, output)
		}
		desktop.checkHarnessCannotPick(t, ctx, cli, chosen)
		if picks := desktop.picks(t); !maps.Equal(picks, map[string]string{hard: backed}) {
			t.Errorf("Dana's picks became %v", picks)
		}

		// Step 4: Dana signs out of Grok, whose model backs her pick up, on each device, since a login is its device's own.
		// The next run there asks before it calls anything.
		calls := len(world.chutes.Calls())
		for _, seat := range []*userPickSeat{desktop, phone} {
			if row := seat.picker(t, sidecar.PickerHardBug, false).Entry(backed); row == nil || row.Disabled != "" {
				t.Errorf("%s has Dana's pick as %+v before she signs out there", seat.name, row)
			}
			told := userPlanGrokRequests(world.userPlanWorld)
			if err := seat.app.Plans().Disconnect(sidecar.PlanIdGrok); err != nil {
				t.Fatalf("sign out of Grok on %s: %v", seat.name, err)
			}
			// what the company hears of a sign-out is no request of a run
			plans += userPlanGrokRequests(world.userPlanWorld) - told
			awaitUserHelp(t, ctx, seat.name+"'s picker without Grok", func() bool {
				row := seat.picker(t, sidecar.PickerHardBug, false).Entry(backed)
				return row != nil && row.Disabled == userPickSignInGrok && row.Connect == sidecar.PlanIdGrok
			})
			if _, err := seat.newAgent(t, ctx, "after-grok", sidecar.PickerHardBug, ""); !userPickAsksFirst(err) {
				t.Errorf("%s ran Hard bugs without what Dana picked: %v", seat.name, err)
			}
		}
		desktop.show(t, "Hard bugs without Grok", desktop.picker(t, sidecar.PickerHardBug, false))
		closing.Screens().Says(desktop.name, "Hard bugs without Grok", userPickSignInGrok, userPickLocalPrice, "per token · $0.03 in / $1.25 out per M")
		desktop.declinePick(t, ctx, cli, []string{userPickSignInGrok, userPickLocalPrice, "per token · $0.03 in / $1.25 out per M"}, "--task="+hard)
		if after := len(world.chutes.Calls()); after != calls {
			t.Errorf("Hard bugs made %d calls while Dana's pick was out of reach", after-calls)
		}
		if asked := len(world.companies.chat.Requests()) + userPlanGrokRequests(world.userPlanWorld); asked != plans {
			t.Errorf("the plans took %d requests of runs on other models", asked-plans)
		}
		qualification.at(t, ctx, world.userPlanWorld, 1, desktop.device)

		// Also: Settings › Models lists the picks, and one yes puts each type's Best in their place.
		reviewed := map[string]string{}
		for _, task := range sidecar.PickerTasks() {
			reviewed[string(task)] = ""
			if view := desktop.picker(t, task, false); len(view.Recommendations) != 0 {
				reviewed[string(task)] = view.Recommendations[0]
			}
		}
		encoded, err := json.Marshal(reviewed)
		if err != nil {
			t.Fatal(err)
		}
		if err := desktop.app.Models().ResetPicks(string(encoded), false); !errors.Is(err, sidecar.ErrHarnessPersonOnly) {
			t.Errorf("the picks were reset without a yes: %v", err)
		}
		if picks := desktop.picks(t); !maps.Equal(picks, map[string]string{hard: backed}) {
			t.Errorf("before Dana's yes the picks are %v", picks)
		}
		if err := desktop.app.Models().ResetPicks(string(encoded), true); err != nil {
			t.Fatalf("reset the picks: %v", err)
		}
		maps.DeleteFunc(reviewed, func(_ string, id string) bool { return id == "" })
		if reviewed[hard] != userPickQwen || len(reviewed) != len(sidecar.PickerTasks()) {
			t.Errorf("Best for each type is %v", reviewed)
		}
		for _, seat := range []*userPickSeat{desktop, phone} {
			seat.awaitSettings(t, ctx, "each type's Best", func(settings *sidecar.InferModelsSettings) bool { return maps.Equal(settings.Picks, reviewed) })
		}

		world.checkCalls(t, ctx, closing, phone.device, dana.vault, userPickGemmaE2b+" local", userPickQwen+" tee", userPickQwenBig+" tee")
		unspent()
		world.checkUnnamed(t)
		world.checkTokens(t)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// Runs the command in a shell that is a run's harness, whose terminal answers yes to what it asks, and is refused all the
// same. No tool ur offers a harness changes a pick either.
func (self *userPickSeat) checkHarnessCannotPick(t testing.TB, ctx context.Context, cli *userGatewayCli, args []string) {
	t.Helper()
	runs, err := self.device.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	shell := cli.command(ctx, "/bin/sh", "-c", `echo ready; read go; "$0" "$@"; echo "ur ended $?"`)
	shell.Args = append(append(shell.Args, cli.executable), args...)
	runId := newUserSafeRun(ctx, t, runs)
	shown, err := userHumanTerminalWith(t, shell, func() {
		process, err := sidecar.SystemProcessTable().Process(shell.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if err := runs.SetProcess(ctx, runId, process.Identity); err != nil {
			t.Fatal(err)
		}
	}, userHumanPrompt{prompt: "ready", answer: "go"}, userHumanPrompt{prompt: userPickAsks + "Chat? [y/N] ", answer: "y"})
	if err != nil || !strings.Contains(shown, "ur ended ") || strings.Contains(shown, "ur ended 0") || !strings.Contains(shown, sidecar.ErrDaemonMethodPersonOnly.Error()) {
		t.Errorf("under a harness ur %v: %v\n%s", args, err, shown)
	}
	session, _, _, closeMcp := userCalendarMcp(ctx, t, self.device.T3Device)
	defer closeMcp()
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) == 0 {
		t.Error("the server offers no tool at all")
	}
	for _, tool := range tools.Tools {
		if strings.Contains(tool.Name, "pick") || strings.Contains(tool.Name, "models_set") {
			t.Errorf("a harness is offered %s: %s", tool.Name, tool.Description)
		}
	}
}

// Waits until the device shows want as the tag of a combination on task, and answers its row.
func (self *userPickSeat) awaitTag(t testing.TB, ctx context.Context, task sidecar.PickerTask, id, want string) *sidecar.InferPickerRow {
	t.Helper()
	userRecoveryWait(ctx, t, self.name+"'s "+want+" on "+id, func() (bool, error) {
		row := self.picker(t, task, false).Entry(id)
		if row == nil {
			return false, errors.New("the picker lacks the row")
		}
		return row.Tag.Display == want, errors.New("the row shows " + row.Tag.Display)
	})
	return self.picker(t, task, false).Entry(id)
}

// Holds every row of a type but the measured ones to the release's own projections.
func (self *userPickSeat) checkProjected(t testing.TB, task sidecar.PickerTask, measured ...string) {
	t.Helper()
	view := self.picker(t, task, false)
	view.Rows = slices.DeleteFunc(view.Rows, func(row *sidecar.InferPickerRow) bool { return slices.Contains(measured, row.Id) })
	view.Recommendations = slices.DeleteFunc(view.Recommendations, func(id string) bool { return slices.Contains(measured, id) })
	checkUserPickRows(t, self.name+"'s "+task.Label(), view)
}

// The bench measures a setup on private tasks, and what it counted replaces the release's projection on every device, on
// the types it measured alone.
func TestE2eUserPick8(t *testing.T) {
	const (
		day, nextDay = "2026-12-20", "2026-12-21"
		measured     = "Measured Dec 20 · 8 tasks, 3 rounds each"
		again        = "Measured Dec 21 · 8 tasks, 3 rounds each"
	)
	qualification := readUserPlanQualification(t, "PICK-8", 2, "default")
	// Chutes' model after the change, as the next release names it.
	changed := userPickRelease()
	for index := range changed.Models {
		if changed.Models[index].Id == userPickQwen {
			changed.Models[index].Quantization = "int4"
		}
	}
	var published, remeasured *harnessbench.TagPublication
	var tagged *sidecar.PickerComparison
	// Steps 1 and 2: 24 runs of each cell, each checked against its record as it is kept (checkCell).
	runUserPickBench(t, "tags-2026-12", func(t testing.TB, ctx context.Context, bench *userPickBench) {
		files := userPickArm{task: sidecar.PickerFiles, combination: userPickQwen, quantization: "fp8", date: day, passes: 20,
			spent: userPickBenchSpent(1), takes: 435_900 * time.Millisecond}
		bench.measure(ctx, userPickArm{task: sidecar.PickerFiles, combination: userPickBaseline, date: day, passes: 22, spent: userPickBenchSpent(1), takes: 4 * time.Minute})
		bench.measure(ctx, files)
		// Holds: a type whose baseline has no measurement yet
		bench.measure(ctx, userPickArm{task: sidecar.PickerOps, combination: userPickQwen, quantization: "fp8", date: day, passes: 16,
			spent: userPickBenchSpent(1), takes: 4 * time.Minute})
		published = bench.publication(t)
		tagged = bench.compared(t, published, sidecar.PickerFiles, userPickQwen)
		bench.release = changed
		bench.resume(t)
		files.quantization, files.date, files.passes, files.takes = "int4", nextDay, 21, 454_600*time.Millisecond
		bench.measure(ctx, files)
		remeasured = bench.publication(t)
	})
	closing := newCaseClose(t, "PICK-8", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		dana := world.enrollAlone(t, ctx, "dana-measured", 2, nil)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[0], userPickDesktop)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[1], userPickPhone)
		seats := []*userPickSeat{desktop, phone}
		unspent := world.watchBalance(t, ctx, desktop.device)
		for _, seat := range seats {
			seat.awaitRows(t, ctx, userPickQwen, userPickQwenBig)
			for _, task := range sidecar.PickerTasks() {
				seat.checkProjected(t, task)
			}
		}
		qualification.at(t, ctx, world.userPlanWorld, 0, desktop.device)

		// Step 3: the next policy brings the counts, and each device works out the same tag from them.
		world.publishTags(t, ctx, published.Results, desktop.device, phone.device)
		for _, seat := range seats {
			row := seat.awaitTag(t, ctx, sidecar.PickerFiles, userPickQwen, "17×")
			if row.Tag != tagged.Current || row.Tag.Projected || row.Tag.Stale || row.Tag.Evidence != measured || row.Tag.Measured != day {
				t.Errorf("%s shows %+v, and the bench published %+v", seat.name, row.Tag, tagged.Current)
			}
			listing := readUserBotAgentsJson[sidecar.InferModelsListing](t, func() (string, error) { return seat.app.Models().Catalog() })
			if !slices.ContainsFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == userPickQwen && entry.Signed }) {
				t.Errorf("%s's catalog lacks the measured model", seat.name)
			}
		}
		if tagged.Projection.Display != "20×"+userPickProjected {
			t.Errorf("the bench published the projection %+v beside its measurement", tagged.Projection)
		}
		cli := desktop.terminal(t, ctx)
		listed := cli.planRun(t, ctx, "models", "--task="+string(sidecar.PickerFiles))
		shown := false
		for line := range strings.SplitSeq(listed, "\n") {
			// the row of the model alone, not one it mentors
			if strings.HasPrefix(strings.TrimSpace(line), userPickQwen+" ·") && strings.Contains(line, "17×") {
				shown = true
				if strings.Contains(line, "projected") {
					t.Errorf("ur models calls a measured tag projected: %q", line)
				}
			}
		}
		detail := cli.planRun(t, ctx, "models", "show", userPickQwen, "--task="+string(sidecar.PickerFiles))
		if !shown || !strings.Contains(detail, measured) || strings.Contains(detail, "Projected · ") {
			t.Errorf("ur models shows the measured tag as:\n%s\n%s", listed, detail)
		}
		closing.Screens().Showed(desktop.name, "ur models", listed+detail)
		closing.Screens().Says(desktop.name, "ur models", "17×", measured)

		// Step 4 and Holds: every other row keeps its projection, on Operations too, whose baseline nobody has measured.
		for _, seat := range seats {
			for _, task := range sidecar.PickerTasks() {
				if task == sidecar.PickerFiles {
					seat.checkProjected(t, task, userPickQwen)
				} else {
					seat.checkProjected(t, task)
				}
			}
		}

		// The measured row is one Dana can pick and run as any other.
		if err := phone.pick(sidecar.PickerFiles, phone.picker(t, sidecar.PickerFiles, false).Entry(userPickQwen)); err != nil {
			t.Fatalf("pick the measured model: %v", err)
		}
		world.answer(t, userPickQwen, "Forty-two boxes.")
		phone.exchange(t, ctx, phone.agent(t, ctx, "phone-files", sidecar.PickerFiles, ""), userPickQuestion, "How many boxes does the cellar note name?", "Forty-two boxes.")
		qualification.at(t, ctx, world.userPlanWorld, 1, desktop.device)

		// Also: Chutes serves the model another way. What was measured stays, and says since when it doubts it, until the
		// bench has measured the model as it is now.
		sidecar.UseInferReleaseProjectionsForTest(t, changed)
		for _, seat := range seats {
			userRecoveryWait(ctx, t, seat.name+"'s mark on what was measured", func() (bool, error) {
				return seat.picker(t, sidecar.PickerFiles, false).Entry(userPickQwen).Tag.Stale, errors.New("no mark yet")
			})
			if tag := seat.picker(t, sidecar.PickerFiles, false).Entry(userPickQwen).Tag; tag.Display != "17×" || tag.Projected ||
				tag.Evidence != measured+" · measured before Chutes changed this model's serving; measuring again" {
				t.Errorf("%s shows the changed model as %+v", seat.name, tag)
			}
		}
		world.publishTags(t, ctx, remeasured.Results, desktop.device, phone.device)
		for _, seat := range seats {
			if tag := seat.awaitTag(t, ctx, sidecar.PickerFiles, userPickQwen, "18×").Tag; tag.Stale || tag.Evidence != again {
				t.Errorf("%s shows the model measured again as %+v", seat.name, tag)
			}
		}

		world.checkCalls(t, ctx, closing, desktop.device, dana.vault, userPickQwen+" tee")
		unspent()
		// Dana signs in to no plan, so no company has heard of her, and the scan for secrets is for the world's own
		if asked := len(world.companies.browser.Requests()) + len(world.companies.chat.Requests()) + userPlanGrokRequests(world.userPlanWorld); asked != 0 {
			t.Errorf("companies whose plans nobody signed in to took %d requests", asked)
		}
		world.checkSecrets(t, nil)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// A measurement below its projection is shown as it came out, below 1× and below the gate too, and no later release
// brings the projection back.
func TestE2eUserPick9(t *testing.T) {
	const (
		day  = "2026-12-20"
		weak = "Not recommended for quick fixes"
	)
	qualification := readUserPlanQualification(t, "PICK-9", 2, "default")
	next := userPickRelease()
	for index := range next.Projections {
		projection := &next.Projections[index]
		if projection.Task == sidecar.PickerFiles && projection.Combination == userPickGemma26b {
			// less electricity for the same work: 38× in place of 35×
			for _, band := range []*sidecar.PickerEstimate{&projection.Low, &projection.Central, &projection.High} {
				band.Counts.Worker.ActiveMs = band.Counts.Worker.ActiveMs * 355 / 385
				band.Counts.Useful.ActiveMs = min(band.Counts.Useful.ActiveMs, band.Counts.Worker.ActiveMs)
			}
		}
	}
	type cell struct {
		task       sidecar.PickerTask
		id         string
		projection string
		current    string
	}
	cells := []cell{
		{task: sidecar.PickerFiles, id: userPickGemma26b, projection: "35×" + userPickProjected, current: "12×"},
		{task: sidecar.PickerFiles, id: userPickQwenBig, projection: "8.5×" + userPickProjected, current: "13×"},
		{task: sidecar.PickerHardBug, id: userPickQwen, projection: "4.0×" + userPickProjected, current: "0.80×"},
		{task: sidecar.PickerQuickFix, id: userPickLuna, projection: "34×" + userPickProjected, current: ""},
	}
	var published, later *harnessbench.TagPublication
	compared := map[cell]*sidecar.PickerComparison{}
	runUserPickBench(t, "tags-2026-12", func(t testing.TB, ctx context.Context, bench *userPickBench) {
		for _, arm := range []userPickArm{
			{task: sidecar.PickerFiles, combination: userPickBaseline, passes: 22, spent: userPickBenchSpent(1), takes: 4 * time.Minute},
			{task: sidecar.PickerFiles, combination: userPickGemma26b, passes: 17, spent: userPickBenchSpent(1), takes: 869_900 * time.Millisecond},
			{task: sidecar.PickerFiles, combination: userPickQwenBig, passes: 22, spent: userPickBenchSpent(1), takes: 135_800 * time.Millisecond},
			{task: sidecar.PickerHardBug, combination: userPickBaseline, passes: 17, spent: userPickBenchSpent(1), takes: 4 * time.Minute},
			{task: sidecar.PickerHardBug, combination: userPickQwen, passes: 11, spent: userPickBenchSpent(5), takes: 16 * time.Minute},
			{task: sidecar.PickerQuickFix, combination: userPickBaseline, passes: 23, spent: userPickBenchSpent(1), takes: 4 * time.Minute},
			{task: sidecar.PickerQuickFix, combination: userPickLuna, passes: 10, spent: userPickBenchSpent(3), takes: 552_700 * time.Millisecond},
		} {
			arm.date = day
			bench.measure(ctx, arm)
		}
		published = bench.publication(t)
		for _, each := range cells {
			compared[each] = bench.compared(t, published, each.task, each.id)
		}
		bench.release = next
		later = bench.publication(t)
		if row := bench.compared(t, later, sidecar.PickerFiles, userPickGemma26b); row.Projection.Display != "38×"+userPickProjected || row.Current.Display != "12×" {
			t.Errorf("the next release projects %q and has %q measured", row.Projection.Display, row.Current.Display)
		}
	})
	closing := newCaseClose(t, "PICK-9", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		dana := world.enrollAlone(t, ctx, "dana-worse", 2, nil)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[0], userPickDesktop)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[1], userPickPhone)
		unspent := world.watchBalance(t, ctx, desktop.device)
		if err := desktop.connectChatGpt(t, ctx); err != nil {
			t.Fatalf("sign in to ChatGPT on the desktop: %v", err)
		}
		world.signInEach(t, ctx, sidecar.PlanIdChatGpt, desktop.device, phone.device)
		for _, seat := range []*userPickSeat{desktop, phone} {
			seat.awaitRows(t, ctx, userPickQwen, userPickQwenBig, userPickLuna, userPickSol)
		}
		qualification.at(t, ctx, world.userPlanWorld, 0, desktop.device)
		pair := userPickGemma26b + userPickMentor + userPickLuna
		card := func(tag, rank string) userPickCard {
			return userPickCard{id: userPickGemma26b, tag: tag, why: "Most private · Local · free · stays on this device · " + rank + " for Files and data · Best 36×" + userPickProjected}
		}
		best := userPickCard{id: pair, tag: "36×" + userPickProjected, why: userPickBestWhy}
		checkUserPickCards(t, "Files and data before the bench", desktop.picker(t, sidecar.PickerFiles, false), best, card("35×"+userPickProjected, "2nd"))

		// Holds: every measurement the bench published is on each device, as it came out and never rounded up, and the
		// published report has the projection it replaced beside it.
		world.publishTags(t, ctx, published.Results, desktop.device, phone.device)
		desktop.awaitTag(t, ctx, sidecar.PickerFiles, userPickGemma26b, "12×")
		phone.awaitTag(t, ctx, sidecar.PickerFiles, userPickQwenBig, "13×")
		for _, each := range cells {
			report := compared[each]
			if report.Projection.Display != each.projection || report.Current.Display != each.current || report.Current.Measured != day {
				t.Errorf("the report has %s on %s as %+v", each.id, each.task, report)
			}
			for _, seat := range []*userPickSeat{desktop, phone} {
				if seat == phone && each.id == userPickGemma26b {
					// her phone can't fit it
					continue
				}
				row := seat.picker(t, each.task, false).Entry(each.id)
				if row == nil || row.Tag != report.Current || row.Tag.Projected {
					t.Errorf("%s has %s on %s as %+v, and the bench published %+v", seat.name, each.id, each.task, row, report.Current)
				} else if each.current != "" && userPickShown(row.Tag.Ratio) != each.current {
					t.Errorf("%s shows %s of %f", seat.name, row.Tag.Display, row.Tag.Ratio)
				}
			}
		}

		// Step 1: Gemma 4 26B falls behind the fifteen rows above 12×, and is still what keeps the work at home. Also:
		// Qwen3.5 397B, measured above its projection, is one of them.
		files := desktop.picker(t, sidecar.PickerFiles, false)
		checkUserPickCards(t, "Files and data after the bench", files, best, card("12×", "16th"))
		if row := files.Entry(userPickGemma26b); row == nil || row.Price != userPickLocalPrice || row.Tag.Projected {
			t.Errorf("the desktop's own model shows %+v", row)
		}
		desktop.show(t, "Files and data", files)
		closing.Screens().Says(desktop.name, "Files and data", userPickLocalPrice, "12×", "13×", "36×"+userPickProjected)

		// Step 2: Qwen3.8 27B does less on Hard bugs than the baseline alone. It says so, and nothing recommends it.
		for _, seat := range []*userPickSeat{desktop, phone} {
			view := seat.picker(t, sidecar.PickerHardBug, false)
			checkUserPickCards(t, seat.name+"'s Hard bugs", view,
				userPickCard{id: userPickQwenBig, tag: "2.6×" + userPickProjected, why: userPickBestWhy},
				userPickCard{id: userPickSol, tag: "2.2×" + userPickProjected, why: "On your plans · Uses your ChatGPT plan"})
			if row := view.Entry(userPickQwen); row == nil || row.Tag.Display != "0.80×" || row.Why != "" || row.Disabled != "" {
				t.Errorf("%s's Hard bugs has Qwen3.8 27B as %+v", seat.name, row)
			}
		}

		// Step 3: GPT-6 Luna finishes too few quick fixes for a number, and its detail keeps what was measured.
		for _, seat := range []*userPickSeat{desktop, phone} {
			view := seat.picker(t, sidecar.PickerQuickFix, false)
			if row := view.Entry(userPickLuna); row == nil || row.Tag.Display != "" || row.Tag.Status != weak || row.Rank != 0 || row.Why != "" || slices.Contains(view.Recommendations, userPickLuna) {
				t.Errorf("%s's Quick fixes has GPT-6 Luna as %+v", seat.name, row)
			}
		}
		cli := desktop.terminal(t, ctx)
		detail := cli.planRun(t, ctx, "models", "show", userPickLuna, "--task="+string(sidecar.PickerQuickFix))
		closing.Screens().Showed(desktop.name, "Luna's detail", detail)
		closing.Screens().Says(desktop.name, "Luna's detail", weak, "Measured 2.1× · finishes 42% against 96% · Dec 20 · 8 tasks, 3 rounds each")
		listed := cli.planRun(t, ctx, "models", "--task="+string(sidecar.PickerHardBug))
		closing.Screens().Showed(desktop.name, "ur models", listed)
		closing.Screens().Says(desktop.name, "ur models", "0.80×")
		qualification.at(t, ctx, world.userPlanWorld, 1, desktop.device)

		// Step 4: the next release projects more of Gemma 4 26B, and the row keeps what was measured.
		sidecar.UseInferReleaseProjectionsForTest(t, next)
		world.publishTags(t, ctx, later.Results, desktop.device, phone.device)
		files = desktop.picker(t, sidecar.PickerFiles, false)
		checkUserPickCards(t, "Files and data under the next release", files, best, card("12×", "16th"))
		if tag := files.Entry(userPickGemma26b).Tag; tag.Projected || tag.Stale || tag.Measured != day {
			t.Errorf("under the next release the row shows %+v", tag)
		}

		// The measured row runs as before.
		if err := desktop.pick(sidecar.PickerFiles, files.Entry(userPickGemma26b)); err != nil {
			t.Fatalf("pick the measured model: %v", err)
		}
		desktop.answerLocal(t, userPickGemma26b, "Forty-two boxes.")
		desktop.exchange(t, ctx, desktop.agent(t, ctx, "desk-files", sidecar.PickerFiles, ""), userPickQuestion, "How many boxes does the cellar note name?", "Forty-two boxes.")
		desktop.flush(t, ctx)
		world.checkCalls(t, ctx, closing, phone.device, dana.vault, userPickGemma26b+" local")
		unspent()
		world.checkUnnamed(t)
		world.checkTokens(t)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// Waits until the window's picker has row highlighted and says of it at the foot, below every row it lists, what the app
// does, and nothing more: its line, what was measured, and what the check of its machines can't show (owner decision
// 1684). Where a row has no line, the one before it has left its own there.
func (self *userPickSeat) awaitFoot(t testing.TB, ctx context.Context, window *userPar12Console, row *sidecar.InferPickerRow) {
	t.Helper()
	// a line may break anywhere
	joined := func(lines ...string) string { return strings.Join(strings.Fields(strings.Join(lines, " ")), "") }
	screen := window.await(ctx, t, "the detail of "+row.Id+" at the foot", func(screen *userPar12Screen) bool {
		highlighted, foot := false, []string{}
		for _, at := range slices.Sorted(maps.Keys(screen.rows)) {
			line := screen.rows[at]
			switch {
			case strings.HasPrefix(line, "› "):
				highlighted, foot = strings.Contains(line, row.Name), nil
			case strings.HasPrefix(line, "  "):
				foot = nil
			// the last line says how the row's models are checked
			case !strings.Contains(line, " harness · "):
				foot = append(foot, line)
			}
		}
		return highlighted && joined(foot...) == joined(row.Tag.Detail, row.Tag.Evidence, sidecar.AttestGpuNotesText(row.GpuNotes()))
	})
	self.closing.Screens().Showed(self.name, "the console's picker", screen.String())
}

// A tap on a tag says in one line what the multiple is made of, in the row's own numbers and the same words wherever it
// is read.
func TestE2eUserPick10(t *testing.T) {
	const (
		plan = " On your ChatGPT plan, no charge per task within its limits."
		pair = userPickGemma26b + userPickMentor + userPickLuna
	)
	lines := []struct {
		task     sidecar.PickerTask
		id       string
		tag      string
		detail   string
		evidence string
	}{
		{task: sidecar.PickerFiles, id: userPickQwen, tag: "20×" + userPickProjected,
			detail: "Mostly price: about 1/17 the cost per finished task; finishes fewer, 83% against 91%, and takes about twice as long."},
		{task: sidecar.PickerQuickFix, id: userPickLuna, tag: "34×" + userPickProjected, detail: "Mostly price: about 1/25 the cost per finished task, similar success." + plan},
		{task: sidecar.PickerFiles, id: userPickGemma26b, tag: "35×" + userPickProjected,
			detail: "Free: no charge, electricity only; finishes fewer, 72% against 91%, and takes about 4 times as long."},
		{task: sidecar.PickerFiles, id: pair, tag: "36×" + userPickProjected, detail: "Mostly price: the worker local and free, about 1/158 the cost per finished task; " +
			"finishes fewer, 72% against 91%, and takes about 4 times as long." + plan},
		// Also: GPT-6.2 Sol, as measured, pays a third of the baseline's price for a token, and gets over four times as much
		// out of its tokens and its time
		{task: sidecar.PickerResearch, id: userPickSol, tag: "14×", detail: "More done for what it spends: about 1/12 the cost per finished task; finishes more, 83% against 71%." + plan,
			evidence: "Measured Dec 20 · 8 tasks, 3 rounds each"},
	}
	qualification := readUserPlanQualification(t, "PICK-10", 2, "hosted")
	var published *harnessbench.TagPublication
	runUserPickBench(t, "tags-2026-12", func(t testing.TB, ctx context.Context, bench *userPickBench) {
		bench.measure(ctx, userPickArm{task: sidecar.PickerResearch, combination: userPickBaseline, date: "2026-12-20", passes: 17,
			spent: userPickBenchSpent(2), takes: 4 * time.Minute})
		bench.measure(ctx, userPickArm{task: sidecar.PickerResearch, combination: userPickSol, date: "2026-12-20", passes: 20,
			spent: sidecar.PickerClasses{Fresh: 36_000, Read: 24_000, Output: 6_000}, takes: 4 * time.Minute})
		published = bench.publication(t)
	})
	closing := newCaseClose(t, "PICK-10", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		dana := world.enrollAlone(t, ctx, "dana-detail", 1, nil)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[0], userPickDesktop)
		unspent := world.watchBalance(t, ctx, desktop.device)
		if err := desktop.connectChatGpt(t, ctx); err != nil {
			t.Fatalf("sign in to ChatGPT on the desktop: %v", err)
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, desktop.device)
		desktop.awaitRows(t, ctx, userPickGemma26b, userPickQwen, userPickLuna, userPickSol)
		world.publishTags(t, ctx, published.Results, desktop.device)
		desktop.awaitTag(t, ctx, sidecar.PickerResearch, userPickSol, lines[len(lines)-1].tag)
		qualification.at(t, ctx, world.userPlanWorld, 0, desktop.device)

		// Steps 1 to 3 and Also: the app's detail line, and the same words at her terminal in either language.
		cli := desktop.consoleTerminal(t, ctx)
		for _, line := range lines {
			row := desktop.picker(t, line.task, false).Entry(line.id)
			if row == nil || row.Tag.Display != line.tag || row.Tag.Detail != line.detail || row.Tag.Evidence != line.evidence {
				t.Errorf("%s on %s shows %+v,\nwant %q\nand %q", line.id, line.task, row, line.detail, line.evidence)
			}
			for _, locale := range []string{"C.UTF-8", "de_DE.UTF-8"} {
				command := cli.command(ctx, cli.executable, "models", "show", line.id, "--task="+string(line.task))
				command.Env = append(slices.Clone(command.Env), "LANG="+locale, "LC_ALL="+locale)
				shown, err := runUserCliWithoutTty(command)
				if printed := strings.Split(string(shown), "\n"); err != nil || !slices.Contains(printed, line.detail) ||
					line.evidence != "" && !slices.Contains(printed, line.evidence) {
					t.Errorf("ur models show %s in %s: %v\n%s", line.id, locale, err, shown)
				}
				closing.Screens().Showed(desktop.name, "ur models show", string(shown))
			}
			closing.Screens().Says(desktop.name, "ur models show", line.detail)
		}

		// Holds: no row of any type says one of these words, or names a product but the plan it runs on.
		words := []string{"better", "faster", "up to", "verified", "guaranteed"}
		products := []string{"ChatGPT", "GPT", "Grok", "Opus", "Claude", "Gemma", "Qwen", "Luna", "Astra", "engy", "Chutes"}
		own := map[string]string{sidecar.PlanIdChatGpt: plan, sidecar.PlanIdGrok: strings.Replace(plan, "ChatGPT", "Grok", 1)}
		for _, task := range sidecar.PickerTasks() {
			for _, row := range desktop.picker(t, task, true).Rows {
				if (row.Tag.Display != "") != (row.Tag.Detail != "" && !strings.HasPrefix(row.Tag.Status, "Not recommended")) {
					t.Errorf("%s on %s shows %q with the detail %q", row.Id, task, row.Tag.Display, row.Tag.Detail)
				}
				said := row.Tag.Detail
				for _, member := range []*sidecar.InferModelsEntry{row.Worker, row.Mentor} {
					if member != nil && own[member.Provider] != "" {
						said = strings.TrimSuffix(said, own[member.Provider])
					}
				}
				for _, word := range words {
					if strings.Contains(strings.ToLower(said+row.Tag.Evidence), word) {
						t.Errorf("%s on %s says %q: %s", row.Id, task, word, said)
					}
				}
				for _, product := range products {
					if strings.Contains(said, product) {
						t.Errorf("%s on %s names %s: %s", row.Id, task, product, said)
					}
				}
			}
		}

		// Step 4: the console says the highlighted row's line under the list as the highlight moves.
		view := desktop.picker(t, sidecar.PickerFiles, false)
		order := []*sidecar.InferPickerRow{}
		for _, id := range view.Recommendations {
			order = append(order, view.Entry(id))
		}
		order = append(order, view.Rows...)
		last := slices.IndexFunc(order, func(row *sidecar.InferPickerRow) bool { return row.Id == userPickQwen })
		if last < 0 {
			t.Fatalf("Files and data lists %v", userPickIds(view.Rows))
		}
		window := openUserPar12Console(ctx, t, "desk-detail", cli.command(ctx, cli.executable, "harness", "--agent", "desk-detail", "--task="+string(sidecar.PickerFiles)))
		window.open(ctx, t, "Model")
		for index, row := range order[:last+1] {
			if index != 0 {
				window.press(t, userPar12Down)
			}
			desktop.awaitFoot(t, ctx, window, row)
		}
		window.press(t, userPar12Escape)
		window.await(ctx, t, "the prompt again", func(screen *userPar12Screen) bool { return screen.prompt() == "> " })
		desktop.answerLocal(t, userPickGemma26b, "Forty-two boxes.")
		desktop.typed(t, ctx, window, "How many boxes does the cellar note name?", "Forty-two boxes.")
		window.leave(ctx, t)
		desktop.flush(t, ctx)
		qualification.at(t, ctx, world.userPlanWorld, 1, desktop.device)

		world.checkCalls(t, ctx, closing, desktop.device, dana.vault, userPickGemma26b+" local")
		unspent()
		world.checkUnnamed(t)
		world.checkTokens(t)
		closing.finish(ctx, t)
		qualification.complete()
	})
}
