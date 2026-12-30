//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PICK-13: the picker at a person's terminal, as the console's takeover and as ur models prints it, beside what their app
// shows of the same rows. The world is user_pick_fixture_test.go's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// Ctrl-C, which the console reads as a key
	userPick13Clear = "\x03"

	// The local model with Qwen3.8 27B behind it, the one setup of the fixture's that does more than the desktop's own
	// model and runs on no plan.
	userPick13Best = userPickGemma26b + userPickFallback + userPickQwen
)

var userPick13Shell = regexp.MustCompile(`harness ([0-9]+)`)

// Adds figures to the release this case ships, beside the ones the PICK cases share. One of a combination they share takes
// its place, since a release has one projection of each.
func addUserPickFigures(t *testing.T, task sidecar.PickerTask, figures ...userPickFigure) {
	t.Helper()
	shared := userPickFigures[task]
	kept := slices.DeleteFunc(slices.Clone(shared), func(held userPickFigure) bool {
		return slices.ContainsFunc(figures, func(figure userPickFigure) bool { return figure.combination == held.combination })
	})
	userPickFigures[task] = append(kept, figures...)
	t.Cleanup(func() { userPickFigures[task] = shared })
}

// A picker's rows as a terminal lists them: by their privacy tier, in each as the app's view has them (DESIGN-COMPUTE 59.3).
func userPickByTier(view *sidecar.InferPicker) []*sidecar.InferPickerRow {
	rows := []*sidecar.InferPickerRow{}
	for _, tier := range sidecar.ModelTiersAll() {
		for _, row := range view.Rows {
			if row.Tier == tier {
				rows = append(rows, row)
			}
		}
	}
	return rows
}

// The words of a row at a terminal, in their order: its name, privacy tier, price basis, where it runs and combination, then
// its tag or why it can't be picked.
func userPick13Line(row *sidecar.InferPickerRow) string {
	parts := []string{row.Name, row.Tier.Words(), row.Price, row.Privacy}
	if row.Id != row.Name {
		parts = append(parts, row.Id)
	}
	switch {
	case row.Disabled != "":
		parts = append(parts, row.Disabled)
	case row.Tag.Display != "":
		parts = append(parts, row.Tag.Display)
	default:
		parts = append(parts, row.Tag.Status)
	}
	if row.Connect != "" {
		parts = append(parts, "ur plan connect "+row.Connect)
	}
	return strings.Join(parts, " · ")
}

// Waits for a frame of the picker's own, which leaves the window's last row empty on Show all and where the person is asked
// about a pair. The cursor is placed after every line is painted.
func userPick13Frame(ctx context.Context, t testing.TB, window *userPar12Console, what string, holds func(*userPar12Screen) bool) *userPar12Screen {
	t.Helper()
	return window.awaitFrame(ctx, t, what, func(screen *userPar12Screen) bool { return screen.cursor != 0 && holds(screen) })
}

// The console's Model pill and ur models show a person the picker their app does, and take a pick the same way: from the
// person, at a terminal, one key to one thing.
func TestE2eUserPick13(t *testing.T) {
	const (
		agent = "desk-pick"
		files = string(sidecar.PickerFiles)
		pair  = userPickQwen + userPickMentor + userPickGrokBig
		night = userPickQwen + userPickFallback + userPickGrokBig
		// a narrow window clips a pair's row past its two names
		bestName = userPickGemma26b + " with " + userPickQwen + " as backup"
		pairName = userPickQwen + ", mentored by " + userPickGrokBig
		asked    = "Pick this for Hard bugs? [y/N] "
	)
	qualification := readUserPlanQualification(t, "PICK-13", 2, "hosted")
	closing := newCaseClose(t, "PICK-13", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	addUserPickFigures(t, sidecar.PickerFiles, userPickFigure{combination: userPick13Best, successPct: 85, ratio: 38.5, minutes: 3})
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		dana := world.enrollAlone(t, ctx, "dana-terminal", 2, nil)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[0], userPickDesktop)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[1], userPickPhone)
		unspent := world.watchBalance(t, ctx, desktop.device)
		if err := desktop.connectGrok(t, ctx); err != nil {
			t.Fatalf("sign in to Grok on the desktop: %v", err)
		}
		world.signInEach(t, ctx, sidecar.PlanIdGrok, desktop.device, phone.device)
		for _, seat := range []*userPickSeat{desktop, phone} {
			seat.awaitRows(t, ctx, userPickQwen, userPickQwenBig, userPickGrok, userPickGrokBig, userPickEngy)
		}
		qualification.at(t, ctx, world.userPlanWorld, 0, desktop.device)
		checkPicks := func(when string, want map[string]string) {
			t.Helper()
			if picks := desktop.picks(t); len(picks) != len(want) || slices.ContainsFunc(sidecar.PickerTasks(), func(task sidecar.PickerTask) bool {
				return picks[string(task)] != want[string(task)]
			}) {
				t.Errorf("%s the desktop's picks are %v, want %v", when, picks, want)
			}
		}

		// Step 1: the pill opens the picker over the session on Chat, Right moves the For row, Down the highlight, and what
		// stands behind the highlighted row shows under the list. Enter picks it.
		desktop.workspace(t)
		cli := desktop.consoleTerminal(t, ctx)
		window := desktop.window(t, ctx, cli, agent)
		to := func(from, task sidecar.PickerTask) string {
			t.Helper()
			tasks := sidecar.PickerTasks()
			chosen := ""
			for at := slices.Index(tasks, from); tasks[at] != task; {
				at = (at + 1) % len(tasks)
				window.press(t, userPar12Right)
				chosen = desktop.awaitFor(t, ctx, window, tasks[at])
			}
			return chosen
		}
		// Presses Down until the highlight is on the row that names wanted. The last row keeps it.
		down := func(wanted string) {
			t.Helper()
			row := ""
			for {
				before := row
				userPick13Frame(ctx, t, window, "a row below "+before, func(screen *userPar12Screen) bool {
					for _, line := range screen.rows {
						if strings.HasPrefix(line, "› ") {
							row = line
						}
					}
					return row != before
				})
				if strings.Contains(row, wanted) {
					return
				}
				window.press(t, userPar12Down)
			}
		}
		prompt := func(what string) {
			t.Helper()
			window.await(ctx, t, what, func(screen *userPar12Screen) bool { return screen.prompt() == "> " })
		}
		window.open(ctx, t, "Model")
		if chosen := desktop.awaitFor(t, ctx, window, sidecar.PickerChat); !strings.Contains(chosen, userPickGemma26b) {
			t.Errorf("the console's Chat starts on %q", chosen)
		}
		if chosen := to(sidecar.PickerChat, sidecar.PickerFiles); !strings.Contains(chosen, bestName) || !strings.Contains(chosen, "38×"+userPickProjected) {
			t.Errorf("the console's Files and data starts on %q", chosen)
		}
		window.press(t, userPar12Down)
		window.await(ctx, t, "the desktop's own model with its detail at the foot", func(screen *userPar12Screen) bool {
			return screen.holds("› Recommended · "+userPickGemma26b+" · "+sidecar.ModelTierEnterprise.Words()+" · "+userPickLocalPrice) && screen.holds("Free: no charge, electricity only")
		})
		window.press(t, userPar12Enter)
		window.await(ctx, t, "the pick is saved for new runs", func(screen *userPar12Screen) bool { return screen.holds("Saved for new Files and data runs.") })
		picked := map[string]string{files: userPickGemma26b}
		checkPicks("after Enter", picked)

		// Holds: no other key does anything in the picker. The keys after the letters still move it one type and one row.
		prompt("the prompt after the pick")
		window.open(ctx, t, "Model")
		if chosen := desktop.awaitFor(t, ctx, window, sidecar.PickerFiles); !strings.Contains(chosen, userPickGemma26b) {
			t.Errorf("the picker opens on %q, past the pick it holds", chosen)
		}
		window.press(t, "pr x\t")
		to(sidecar.PickerFiles, sidecar.PickerOps)
		window.press(t, userPar12Down)
		checkPicks("after letters, a space and a tab", picked)

		// Step 2: Escape leaves the picker from a type and a row of no pick, and from a pair whose companies it asks about.
		window.press(t, userPar12Escape)
		prompt("the prompt after Escape")
		window.open(ctx, t, "Model")
		desktop.awaitFor(t, ctx, window, sidecar.PickerFiles)
		to(sidecar.PickerFiles, sidecar.PickerResearch)
		down(pairName)
		window.press(t, userPar12Enter)
		asks := userPick13Frame(ctx, t, window, "the question about the pair", func(screen *userPar12Screen) bool {
			return strings.HasSuffix(screen.prompt(), "Enter to accept · Esc to cancel")
		})
		if !asks.holds("Grok receives the synthetic task, answer and evidence.") {
			t.Errorf("the console asks Dana to accept the pair without what xAI receives:\n%s", asks)
		}
		window.press(t, userPar12Escape)
		prompt("the prompt after the pair is left")
		checkPicks("after Escape", picked)

		// Ctrl-C empties the prompt, from the prompt and from the picker over it.
		for _, over := range []bool{false, true} {
			window.press(t, "half a thought")
			window.await(ctx, t, "the half-typed prompt", func(screen *userPar12Screen) bool { return screen.prompt() == "> half a thought" })
			if over {
				window.open(ctx, t, "Model")
				desktop.awaitFor(t, ctx, window, sidecar.PickerFiles)
			}
			window.press(t, userPick13Clear)
			if over {
				window.press(t, userPar12Escape)
			}
			prompt("an empty prompt after Ctrl-C")
		}
		checkPicks("after Ctrl-C", picked)

		// Holds: Show all is the last row, which Enter chooses as it does any other, and it picks nothing.
		window.open(ctx, t, "Model")
		desktop.awaitFor(t, ctx, window, sidecar.PickerFiles)
		to(sidecar.PickerFiles, sidecar.PickerResearch)
		down("Show all")
		window.press(t, userPar12Enter)
		userPick13Frame(ctx, t, window, "the rows Dana can't run yet", func(screen *userPar12Screen) bool { return screen.holds("Sign in to ChatGPT to use it") })
		window.press(t, userPar12Escape)
		prompt("the prompt after Show all")
		checkPicks("after Show all", picked)
		window.leave(ctx, t)

		// Step 3: the same rows, printed.
		view := desktop.picker(t, sidecar.PickerFiles, false)
		if len(view.Recommendations) != 3 {
			t.Errorf("the desktop's Files and data recommends %v, want three rows", view.Recommendations)
		}
		printed := func(view *sidecar.InferPicker) string {
			lines := []string{view.Title, view.Baseline}
			for _, id := range view.Recommendations {
				lines = append(lines, userPick13Line(view.Entry(id)), "  "+view.Entry(id).Why)
			}
			if view.Reviewer != nil {
				words := slices.DeleteFunc([]string{view.Reviewer.Text, view.Reviewer.Figure, view.Reviewer.Cost}, func(word string) bool { return word == "" })
				lines = append(lines, strings.Join(words, " · "))
			}
			// by privacy tier, the most private first, each in the app's order
			listed := 0
			for _, tier := range sidecar.ModelTiersAll() {
				rows := slices.DeleteFunc(slices.Clone(view.Rows), func(row *sidecar.InferPickerRow) bool { return row.Tier != tier })
				if len(rows) != 0 {
					lines = append(lines, tier.Words())
				}
				for _, row := range rows {
					mark := "  "
					if row.Id == view.Pick {
						mark = "✓ "
					}
					lines = append(lines, mark+userPick13Line(row))
					if notes := sidecar.AttestGpuNotesText(row.GpuNotes()); notes != "" {
						lines = append(lines, "    "+notes)
					}
				}
				listed += len(rows)
			}
			if listed != len(view.Rows) {
				t.Errorf("%d of the app's %d rows have a privacy tier", listed, len(view.Rows))
			}
			return strings.Join(lines, "\n") + "\n"
		}
		listed := cli.planRun(t, ctx, "models", "--task="+files)
		if want := printed(view); listed != want {
			t.Errorf("ur models prints\n%s\nwhere the app shows\n%s", listed, want)
		}
		for _, want := range []string{"Recommended for Files and data\n", "\n" + sidecar.ModelTierEnterprise.Words() + "\n✓ " + userPickGemma26b + " · " + sidecar.ModelTierEnterprise.Words() + " · " + userPickLocalPrice + " · on this device · 35×" + userPickProjected + "\n",
			"\n" + sidecar.ModelTierLight.Words() + "\n", "  " + userPickQwen + " · " + sidecar.ModelTierLight.Words() + " · per token · $0.03 in / $1.25 out per M · In a TEE at chutes · AP · anonymous holder · 20×" + userPickProjected + "\n",
			"On your plans · Uses your Grok plan"} {
			if !strings.Contains(listed, want) {
				t.Errorf("ur models does not print %q:\n%s", want, listed)
			}
		}
		whole := desktop.picker(t, sidecar.PickerFiles, true)
		all := cli.planRun(t, ctx, "models", "--task="+files, "--all")
		if want := printed(whole); all != want {
			t.Errorf("ur models --all prints\n%s\nwhere the app shows\n%s", all, want)
		}
		if strings.Contains(listed, userPickLuna) || !strings.Contains(all, userPickLuna+" · "+sidecar.ModelTierNotPrivate.Words()+" · On your ChatGPT plan · OpenAI sees it · Sign in to ChatGPT to use it") {
			t.Errorf("--all adds no reason for %s:\n%s", userPickLuna, all)
		}
		read := &sidecar.InferPicker{}
		if output := cli.planRun(t, ctx, "models", "--task="+files, "--json"); json.Unmarshal([]byte(output), read) != nil || printed(read) != listed {
			t.Errorf("ur models --json holds other rows than the lines:\n%s", output)
		}
		closing.Screens().Showed(desktop.name, "ur models", listed+all)
		closing.Screens().Says(desktop.name, "ur models", userPickLocalPrice, "20×"+userPickProjected, "On your Grok plan", "Sign in to ChatGPT to use it")

		// Step 4: what stands behind a pair's tag.
		detail := cli.planRun(t, ctx, "models", "show", pair, "--task="+files)
		for _, want := range []string{"9.1×" + userPickProjected, "On your Grok plan, no charge per task within its limits", "Projected · ",
			"Finishes 88% of files and data, against 91% for " + userPickBaselineName + " alone", "minutes per finished task", "Cost per finished task $", userPickSource} {
			if !strings.Contains(detail, want) {
				t.Errorf("ur models show does not say %q:\n%s", want, detail)
			}
		}
		closing.Screens().Showed(desktop.name, "ur models show", detail)

		// Holds: what a harness runs can neither pick nor change another setting of the models key, with a terminal to say yes
		// at. Its shell is known by the run the harness opened, as every command of an agent's is.
		runs, err := desktop.device.Sidecar().Runs()
		if err != nil {
			t.Fatal(err)
		}
		settings := func() string {
			t.Helper()
			held, err := desktop.app.Models().Settings()
			if err != nil {
				t.Fatal(err)
			}
			return held
		}
		held := settings()
		shell := *cli
		shell.executable = "/bin/sh"
		for _, write := range []struct {
			asked  string
			change []string
		}{{asked, []string{"--task=" + string(sidecar.PickerHardBug), "--pick=" + night}}, {"set the models key? [y/N] ", []string{"--mcp-mail=off"}}} {
			refused, err := shell.planConverse(t, ctx, []userPlanStep{{prompt: write.asked, answer: "y", act: func(shown string) {
				pid, err := strconv.Atoi(userPlanShown(t, userPick13Shell, shown))
				if err != nil {
					t.Fatal(err)
				}
				process, err := sidecar.SystemProcessTable().Process(pid)
				if err != nil {
					t.Fatal(err)
				}
				if err := runs.Create(ctx, &sidecar.RunFile{RunId: sidecar.NewId(), Harness: "codex", ProcessId: process.Identity.Pid,
					ProcessStartMillis: process.Identity.StartMillis}); err != nil {
					t.Fatal(err)
				}
			}}}, slices.Concat([]string{"-c", `echo "harness $$"; "$0" "$@"; exit $?`, cli.executable, "models", "set"}, write.change)...)
			if err == nil || userPersonOnlyRefusals(refused) == 0 {
				t.Errorf("a harness's ur models set %v: %v\n%s", write.change, err, refused)
			}
			if now := settings(); now != held {
				t.Errorf("a harness's ur models set %v left the settings\n%s\nwhere they were\n%s", write.change, now, held)
			}
		}
		checkPicks("after a harness's pick", picked)

		// Also: with no terminal nothing changes, and ur says so.
		output, err := runUserCliWithoutTty(cli.command(ctx, cli.executable, "models", "set", "--task="+string(sidecar.PickerHardBug), "--pick="+night))
		if err == nil || !strings.Contains(string(output), "nothing changed: this needs a terminal") {
			t.Errorf("ur models set without a terminal: %v\n%s", err, output)
		}
		checkPicks("without a terminal", picked)

		// Step 5: Dana says no, then yes, and her phone has the pick.
		for _, answer := range []string{"n", "y"} {
			shown, err := cli.planConverse(t, ctx, []userPlanStep{{prompt: asked, answer: answer}},
				"models", "set", "--task="+string(sidecar.PickerHardBug), "--pick="+night)
			if err != nil || !strings.Contains(shown, "Hard bugs:  -> "+night) || !strings.Contains(shown, "3.8×"+userPickProjected) {
				t.Errorf("ur models set answered %q: %v\n%s", answer, err, shown)
			}
			if answer == "y" {
				picked[string(sidecar.PickerHardBug)] = night
			}
			checkPicks("after "+answer, picked)
			closing.Screens().Showed(desktop.name, "ur models set", shown)
		}
		userRecoveryWait(ctx, t, "the pick on the phone", func() (bool, error) {
			return phone.picker(t, sidecar.PickerHardBug, false).Pick == night, nil
		})
		phone.show(t, "the picker for Hard bugs", phone.picker(t, sidecar.PickerHardBug, false))
		closing.Screens().Says(phone.name, "the picker for Hard bugs", "Recommended for Hard bugs", "3.8×"+userPickProjected)
		qualification.at(t, ctx, world.userPlanWorld, 1, phone.device)

		// A pick starts no run, in the console or out of it.
		if calls := len(world.chutes.Calls()) + len(world.engines[desktop.device].Calls()) + len(userPlanCalls(t, world.companies.grok)); calls != 0 {
			t.Errorf("%d model calls were made of picks alone", calls)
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
