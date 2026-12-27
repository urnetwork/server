//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PICK-16: the mentor the picker suggests under the chosen model, by the release's projection and then by the bench's
// count, and what it takes to pair one. The world is user_pick_fixture_test.go's and the pair's evidence
// user_pick_published_test.go's. The consults of the paired run are the ones BOT-11 holds the Harness to.
package sidecare2e

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	// what the picker says where no pair of the chosen model has a tag
	userPickNoMentor = "No eligible mentor has a tag for this task."
	// what the Harness tells a worker that reads one file again and again
	userPickRepeats = "Repeated calls to read"
)

// One turn of an agent as the person's app showed it.
type userPickTurn struct {
	text   string
	events []*sidecar.HarnessEvent
	err    error
}

// Sends the agent text with a canary in it, and answers the turn once it settles, while the case answers what it waits on.
func (self *userPickSeat) turnAside(ctx context.Context, chat *userPlanChat, text string) <-chan *userPickTurn {
	text += " " + self.world.T3().Net().Capture().CanaryText(userPickQuestion)
	done := make(chan *userPickTurn, 1)
	go func() {
		events, err := chat.pickTurn(ctx, text)
		done <- &userPickTurn{text: text, events: events, err: err}
	}()
	return done
}

// Waits for the turn to settle with answer, and holds it to that many consults beside it and before delivery. A verdict
// may follow the answer.
func (self *userPickSeat) endTurn(t testing.TB, ctx context.Context, chat *userPlanChat, done <-chan *userPickTurn, answer string, beside, delivery int) *userPickTurn {
	t.Helper()
	var turn *userPickTurn
	select {
	case turn = <-done:
	case <-ctx.Done():
		t.Fatalf("%s did not end: %v", chat.name, ctx.Err())
	}
	said, _ := userPickSaid(turn.events)
	if turn.err != nil || !slices.Contains(said, answer) {
		t.Fatalf("%s said %q, want %q: %v\n%s", chat.name, said, answer, turn.err, userParShown(turn.events))
	}
	shown := &parDeskEvents{seen: turn.events}
	if cards, held := par17Waits(t, shown, "K-91", sidecar.HarnessWaitHoldsCall), par17Waits(t, shown, "K-92", sidecar.HarnessWaitHoldsAgent); cards != beside || held != delivery {
		t.Errorf("%s shows %d consults beside the run and %d at delivery, want %d and %d\n%s", chat.name, cards, held, beside, delivery, userParShown(turn.events))
	}
	self.closing.Screens().Showed(self.name, chat.name, strings.Join(slices.Concat([]string{turn.text}, said), "\n"))
	self.closing.Screens().Says(self.name, chat.name, answer)
	return turn
}

// The requests model took at Chutes since the first from of them all.
func (self *userPickWorld) asked(model string, from int) []*computetest.ScriptedCall {
	return slices.DeleteFunc(self.chutes.Calls()[from:], func(call *computetest.ScriptedCall) bool { return call.Name != model })
}

// Whether any message of a model's request holds text.
func userPickHolds(call *computetest.ScriptedCall, text string) bool {
	return slices.ContainsFunc(call.Request.Messages, func(message *sidecar.InferMessage) bool { return strings.Contains(message.Text(), text) })
}

// The first turns of a worker that gets stuck: it reads a file nobody has three times.
func userPickStuckTurns(model, prompt string) []*computetest.ScriptedTurn {
	const missing = `{"path":"missing.txt"}`
	return []*computetest.ScriptedTurn{
		userPickCallTurn(&computetest.ScriptedMatch{Model: model, UserText: prompt}, "read-1", "read", missing),
		userPickCallTurn(&computetest.ScriptedMatch{Model: model, AfterToolCallId: "read-1"}, "read-2", "read", missing),
		userPickCallTurn(&computetest.ScriptedMatch{Model: model, AfterToolCallId: "read-2"}, "read-3", "read", missing),
	}
}

// The person's mentors as Settings › Agents reads them: the default and each named agent's.
func (self *userPickSeat) mentors(t testing.TB) *sidecar.HarnessMentors {
	t.Helper()
	view, err := self.app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	return readUserBotAgentsJson[sidecar.HarnessMentors](t, view.Mentors)
}

// Under the model Sam chose, the picker names the mentor that gets the most from it, by what the release projects until
// the bench has counted. It pairs nothing. Sam's tap does, and then the mentor reads the run when it is stuck and before it
// is delivered.
func TestE2eUserPick16(t *testing.T) {
	const (
		bench   = "tags-2026-12"
		day     = "2026-12-20"
		pair    = userPickQwen + userPickMentor + userPickQwenBig
		private = userPickGemmaE4b + userPickMentor + userPickQwen
		tests   = "In our tests: 85% of tasks done instead of 80%, for about 10% more cost."
	)
	replaceUserPickFigures(t, sidecar.PickerFiles, userPickFigure{combination: pair, successPct: 85, ratio: 19.2, minutes: 1.2})
	qualification := readUserPlanQualification(t, "PICK-16", 2, "hosted")
	var published *harnessbench.TagPublication
	runUserPickBench(t, bench, func(t testing.TB, ctx context.Context, bench *userPickBench) {
		for _, arm := range []userPickArm{
			{task: sidecar.PickerFiles, combination: userPickBaseline, date: day, passes: 22, spent: userPickBenchSpent(1), takes: 4 * time.Minute},
			{task: sidecar.PickerFiles, combination: userPickQwen, date: day, passes: 19, spent: userPickBenchSpent(1), takes: 435_900 * time.Millisecond},
		} {
			bench.measure(ctx, arm)
		}
		// the mentor adds a sixth to what a run costs, which its passes make a tenth of what a finished task does
		bench.count(t, ctx, &userPickCount{task: sidecar.PickerFiles, combination: pair, date: day, passes: 20, worker: userPickBenchSpent(1),
			mentor: sidecar.PickerClasses{Fresh: 2_000, Output: 290}, takes: 376_800 * time.Millisecond})
		published = bench.publication(t)
	})
	closing := newCaseClose(t, "PICK-16", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		sam := world.enrollAlone(t, ctx, "sam-mentor", 2, nil)
		phone := world.seat(t, ctx, closing, "sam's phone", sam.devices[0], userPickPhone)
		laptop := world.seat(t, ctx, closing, "sam's laptop", sam.devices[1], userPickLaptop)
		seats := []*userPickSeat{phone, laptop}
		unspent := world.watchBalance(t, ctx, phone.device)
		for _, seat := range seats {
			seat.awaitRows(t, ctx, userPickQwen, userPickQwenBig)
		}
		qualification.at(t, ctx, world.userPlanWorld, 0, phone.device)
		picked := func(want string) {
			t.Helper()
			for _, seat := range seats {
				seat.awaitSettings(t, ctx, "the pick "+want, func(settings *sidecar.InferModelsSettings) bool {
					return settings.Picks[string(sidecar.PickerFiles)] == want
				})
			}
		}
		if err := phone.pick(sidecar.PickerFiles, phone.picker(t, sidecar.PickerFiles, false).Entry(userPickQwen)); err != nil {
			t.Fatalf("choose the model on the phone: %v", err)
		}
		picked(userPickQwen)
		cli := laptop.terminal(t, ctx)

		// What each device offers under the chosen model, the pair's row it would pick, and the same at the terminal.
		offered := func(when, tag, tests string) {
			t.Helper()
			for _, seat := range seats {
				view := seat.picker(t, sidecar.PickerFiles, false)
				chosen, row := view.Entry(userPickQwen), view.Entry(pair)
				if chosen == nil || chosen.SuggestedMentor == nil || *chosen.SuggestedMentor != (sidecar.InferMentorSuggestion{Combination: pair, Reason: userBot11Reason, Tests: tests}) {
					t.Errorf("%s %s offers %+v under the chosen model", when, seat.name, chosen)
				}
				if row == nil || row.Tag.Display != tag || row.Tag.Projected != strings.HasSuffix(tag, userPickProjected) || row.Group != userPickInTee || row.Disabled != "" || row.Acknowledge {
					t.Errorf("%s %s has the pair as %+v, want %q", when, seat.name, row, tag)
				}
				if view.Pick != userPickQwen {
					t.Errorf("%s %s has the pick %q", when, seat.name, view.Pick)
				}
				if mentors := seat.mentors(t); mentors.Default != "" || len(mentors.Agents) != 0 {
					t.Errorf("%s %s has the mentors %+v, which nobody chose", when, seat.name, mentors)
				}
			}
			shown := cli.planRun(t, ctx, "models", "show", userPickQwen, "--task="+string(sidecar.PickerFiles))
			if strings.Contains(shown, "In our tests") != (tests != "") {
				t.Errorf("%s ur models show says of the tests:\n%s", when, shown)
			}
			closing.Screens().Showed(laptop.name, "ur models show "+when, shown)
			closing.Screens().Says(laptop.name, "ur models show "+when, "Suggested mentor · "+pair, userBot11Reason)
			if tests != "" {
				closing.Screens().Says(laptop.name, "ur models show "+when, tests)
			}
		}

		// Step 1: by the release's projection alone, with nothing said of tests.
		offered("at first", "19×"+userPickProjected, "")

		// Also: no pair with the big model as its worker has a tag, on any type, so its row has the reason and no more.
		for _, task := range sidecar.PickerTasks() {
			row := phone.picker(t, task, false).Entry(userPickQwenBig)
			switch {
			case row == nil:
				t.Errorf("%s lacks %s", task, userPickQwenBig)
			case task == sidecar.PickerChat:
				if row.SuggestedMentor != nil {
					t.Errorf("Chat, which takes no mentor, offers %+v", row.SuggestedMentor)
				}
			case row.SuggestedMentor == nil || *row.SuggestedMentor != (sidecar.InferMentorSuggestion{Reason: userPickNoMentor}):
				t.Errorf("%s offers %+v under a model no pair has a tag for", task, row.SuggestedMentor)
			}
		}

		// Holds: the offer pairs nothing. A run on the chosen model gets stuck and is delivered with nobody asked.
		const alonePrompt, aloneAnswer = "How many boxes does the missing note name?", "Nobody wrote it down."
		if err := world.chutes.Script(append(userPickStuckTurns(userPickQwen, alonePrompt),
			userPickSaidTurn(&computetest.ScriptedMatch{Model: userPickQwen, AfterUserText: userPickRepeats}, aloneAnswer))...); err != nil {
			t.Fatal(err)
		}
		alone := laptop.agent(t, ctx, "laptop-alone", sidecar.PickerFiles, "")
		laptop.endTurn(t, ctx, alone, laptop.turnAside(ctx, alone, alonePrompt), aloneAnswer, 0, 0)
		if consults := world.asked(userPickQwenBig, 0); len(consults) != 0 {
			t.Errorf("a mentor nobody paired was asked %d times", len(consults))
		}
		for _, call := range world.asked(userPickQwen, 0) {
			if slices.ContainsFunc(call.Request.Tools, func(tool *sidecar.InferTool) bool { return tool.Name == "mentor_ask" }) {
				t.Error("an agent nobody paired is offered a mentor")
				break
			}
		}

		// Step 2: the bench counts the pair and the model alone.
		world.publishTags(t, ctx, published.Results, phone.device, laptop.device)
		for _, seat := range seats {
			seat.awaitTag(t, ctx, sidecar.PickerFiles, pair, "17×")
		}
		offered("once it was measured", "17×", tests)

		// Step 3: one tap on the phone. On the laptop the run of that type has the mentor.
		if err := phone.pick(sidecar.PickerFiles, phone.picker(t, sidecar.PickerFiles, false).Entry(pair)); err != nil {
			t.Fatalf("pair the mentor on the phone: %v", err)
		}
		picked(pair)
		const (
			prompt, answer = "How many boxes are in the cellar?", "Forty-two boxes."
			advice, more   = "The note is cellar.txt.", "Count the boxes, not the chairs."
			note           = "The cellar holds forty-two boxes."
		)
		run := laptop.agent(t, ctx, "laptop-boxes", sidecar.PickerFiles, "")
		if err := os.WriteFile(filepath.Join(run.workspace(t), "cellar.txt"), []byte(note+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		found := make(chan string, 1)
		harness, err := laptop.device.Sidecar().Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.ObserveMentorFindingsForTest(func(_ sidecar.Id, advice string) { found <- advice })
		consult, beside, delivery := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
		for _, stall := range []*computetest.ScriptedStall{consult, beside, delivery} {
			defer stall.Release()
		}
		advised := func(text string, stall *computetest.ScriptedStall) *computetest.ScriptedTurn {
			turn := userPickSaidTurn(&computetest.ScriptedMatch{Model: userPickQwenBig}, text)
			turn.Stall = stall
			return turn
		}
		look := userPickCallTurn(&computetest.ScriptedMatch{Model: userPickQwen, AfterUserText: userPickRepeats}, "look", "read", `{"path":"cellar.txt"}`)
		look.Stall = beside
		if err := world.chutes.Script(slices.Concat(userPickStuckTurns(userPickQwen, prompt), []*computetest.ScriptedTurn{
			look, advised(advice, consult),
			userPickCallTurn(&computetest.ScriptedMatch{Model: userPickQwen, AfterUserText: "[Mentor " + userPickQwenBig + "]"}, "ask", "mentor_ask", `{"question":"Do the chairs count?"}`),
			advised(more, nil),
			userPickSaidTurn(&computetest.ScriptedMatch{Model: userPickQwen, AfterToolCallId: "ask"}, answer),
			advised("PASS", delivery),
		})...); err != nil {
			t.Fatal(err)
		}
		reached := func(what string, stall *computetest.ScriptedStall) {
			t.Helper()
			select {
			case <-stall.Reached():
			case <-ctx.Done():
				t.Fatalf("%s never came: %v", what, ctx.Err())
			}
		}
		from := len(world.chutes.Calls())
		done := laptop.turnAside(ctx, run, prompt)
		reached("the consult of a stuck run", consult)
		reached("the worker's next step beside it", beside)
		consult.Release()
		select {
		case text := <-found:
			if !strings.Contains(text, advice) {
				t.Errorf("the mentor's advice came back as %q", text)
			}
		case <-ctx.Done():
			t.Fatalf("the mentor's advice never came: %v", ctx.Err())
		}
		beside.Release()
		reached("the consult before delivery", delivery)
		select {
		case turn := <-done:
			t.Fatalf("the run ended before its mentor had read it: %v\n%s", turn.err, userParShown(turn.events))
		default:
		}
		delivery.Release()
		// a card for the stuck consult and one for the question the worker asked itself, then the delivery's
		turn := laptop.endTurn(t, ctx, run, done, answer, 2, 1)
		if count, _ := par17Meter(t, &parDeskEvents{seen: turn.events}); count != 3 {
			t.Errorf("the run's meter counts %d consults, want the stuck one, the question and the delivery's", count)
		}
		consults := world.asked(userPickQwenBig, from)
		if len(consults) != 3 {
			t.Fatalf("the mentor was asked %d times", len(consults))
		}
		for index, wants := range [][]string{{prompt, userPickRepeats}, {prompt, "Do the chairs count?"}, {prompt, answer}} {
			for _, want := range wants {
				if !userPickHolds(consults[index], want) {
					t.Errorf("consult %d does not carry %q", index+1, want)
				}
			}
			if len(consults[index].Request.Tools) != 0 {
				t.Errorf("consult %d offers the mentor %d tools", index+1, len(consults[index].Request.Tools))
			}
		}
		if text := world.toolResult(t, "ask"); !strings.Contains(text, "[Mentor "+userPickQwenBig+"]\n"+more+"\n[/Mentor]") {
			t.Errorf("mentor_ask answers %q", text)
		}

		// Holds: at the terminal Sam pairs one agent by name. Another on the same model has no mentor.
		cli.confirm(t, ctx, "Send the run transcript to", "harness", "mentor", userPickQwenBig, "--agent=laptop-named")
		if mentors := laptop.mentors(t); mentors.Default != "" || len(mentors.Agents) != 1 || mentors.Agents["laptop-named"] != userPickQwenBig {
			t.Errorf("after pairing one agent the mentors are %+v", mentors)
		}
		for _, row := range []struct {
			name     string
			consults int
		}{{name: "laptop-named", consults: 1}, {name: "laptop-other"}} {
			before := len(world.chutes.Calls())
			world.answer(t, userPickQwen, "Seven chairs.")
			if 0 < row.consults {
				world.answer(t, userPickQwenBig, "PASS")
			}
			chat := laptop.agent(t, ctx, row.name, sidecar.PickerFiles, userPickQwen)
			laptop.endTurn(t, ctx, chat, laptop.turnAside(ctx, chat, "How many chairs are in the attic?"), "Seven chairs.", 0, row.consults)
			if consults := world.asked(userPickQwenBig, before); len(consults) != row.consults {
				t.Errorf("%s's mentor was asked %d times, want %d", row.name, len(consults), row.consults)
			}
		}

		// Holds: the laptop's own model is offered a mentor that isn't on the laptop. Pairing it says who then reads the work,
		// and asks once: the run that follows doesn't.
		view := laptop.picker(t, sidecar.PickerFiles, false)
		own, row := view.Entry(userPickGemmaE4b), view.Entry(private)
		if own == nil || own.SuggestedMentor == nil || own.SuggestedMentor.Combination != private || own.SuggestedMentor.Tests != "" {
			t.Fatalf("the laptop's own model is offered %+v", own)
		}
		if row == nil || !row.Acknowledge || !strings.Contains(row.Privacy, "In a TEE at chutes · AP") {
			t.Fatalf("the pair under another label: %+v", row)
		}
		if err := laptop.app.Models().SetPick(string(sidecar.PickerFiles), private, false); err == nil || !strings.Contains(err.Error(), "review the mentor's disclosure") {
			t.Errorf("a mentor under another label was paired unread: %v", err)
		}
		if pick := laptop.picks(t)[string(sidecar.PickerFiles)]; pick != pair {
			t.Errorf("the refused pair is the pick: %s", pick)
		}
		if err := laptop.pick(sidecar.PickerFiles, row); err != nil {
			t.Fatalf("pair the mentor Sam has read about: %v", err)
		}
		picked(private)
		laptop.answerLocal(t, userPickGemmaE4b, "Three lamps.")
		world.answer(t, userPickQwen, "PASS")
		lamps := laptop.agent(t, ctx, "laptop-lamps", sidecar.PickerFiles, "")
		laptop.endTurn(t, ctx, lamps, laptop.turnAside(ctx, lamps, "How many lamps are lit?"), "Three lamps.", 0, 1)
		qualification.at(t, ctx, world.userPlanWorld, 1, phone.device)
		if remaining := world.chutes.Remaining(); remaining != 0 {
			t.Errorf("%d scripted answers were never asked for", remaining)
		}

		worker, mentor := userPickQwen+" tee", userPickQwenBig+" tee"
		world.checkCalls(t, ctx, closing, phone.device, sam.vault, slices.Concat(
			slices.Repeat([]string{worker}, 4),
			[]string{worker, worker, worker, mentor, worker, worker, mentor, worker, mentor},
			[]string{worker, mentor, worker, userPickGemmaE4b + " local", worker})...)
		unspent()
		world.checkNoPlans(t)
		closing.finish(ctx, t)
		qualification.complete()
	})
}
