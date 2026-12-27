//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PICK-12: a private worker with a company's model behind it, as backup or as mentor, on the person's own plans.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What each scripted answer of these runs reads and writes.
var userPick12Usage = sidecar.InferUsage{InputTokens: 50, OutputTokens: 5}

// Has Chutes' Qwen3.8 27B answer its next calls with turns, in their order.
func (self *userPickWorld) answerQwen(t testing.TB, turns ...*computetest.ScriptedTurn) {
	t.Helper()
	for _, turn := range turns {
		turn.Match, turn.Usage = &computetest.ScriptedMatch{Model: userPickQwen}, &userPick12Usage
	}
	if err := self.chutes.Script(turns...); err != nil {
		t.Fatal(err)
	}
}

// Has a plan's company answer its next calls to model with turns, in their order.
func answerUserPickPlan(t testing.TB, company *computetest.FakePlanApi, model string, turns ...computetest.FakePlanTurn) {
	t.Helper()
	for index := range turns {
		turns[index].Model = model
		if turns[index].Status == 0 {
			turns[index].Usage = computetest.FakeInferenceUsage{InputTokens: 50, OutputTokens: 5}
		}
	}
	if err := company.Script(turns...); err != nil {
		t.Fatal(err)
	}
}

// A turn that calls one tool.
func userPick12Call(id, tool, arguments string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{{Id: id, Name: tool, Arguments: arguments}}}
}

// A turn that only speaks.
func userPick12Says(text string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Text: []string{text}}
}

// Opens an agent on the person's pick for task that may write in its workspace, which it answers too. A tool set of its own
// has to name the plan's tool: a strong model writes nothing before its plan (DESIGN-COMPUTE §35.6), whatever its set.
func (self *userPickSeat) writer(t testing.TB, ctx context.Context, name string, task sidecar.PickerTask) (*userPlanChat, string) {
	t.Helper()
	parent := self.workspace(t)
	view, err := self.app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	events, stop := watchUserBotFileEvents(ctx, view)
	t.Cleanup(stop)
	id, err := view.NewAgent(fmt.Sprintf(`{"name":%q,"model":"","task":%q,"tools":["read","write",%q]}`, name, task, sidecar.AgentToolWorkPlan))
	if err != nil {
		t.Fatalf("open %s on %s: %v", name, self.name, err)
	}
	chat := &userPlanChat{name: name, parent: parent, view: view, id: id, events: events}
	return chat, chat.workspace(t)
}

// The model the app shows for the agent.
func (self *userPlanChat) model(t testing.TB) string {
	t.Helper()
	raw, err := self.view.Agents()
	if err != nil {
		t.Fatal(err)
	}
	agents := []struct{ Agent, Model string }{}
	if err := json.Unmarshal([]byte(raw), &agents); err != nil {
		t.Fatal(err)
	}
	for _, agent := range agents {
		if agent.Agent == self.id {
			return agent.Model
		}
	}
	return ""
}

// Dana's private worker falls back on xAI's model on her own Grok plan, and has OpenAI's review its work on her ChatGPT
// plan. She reads what each company receives before it does, a redacted token reaches neither, and a spent plan stops the
// mentor's consults alone.
func TestE2eUserPick12(t *testing.T) {
	const (
		backed   = userPickQwen + userPickFallback + userPickGrokBig
		reviewed = userPickQwen + userPickMentor + userPickSol
		grokLine = "Grok receives the synthetic task, answer and evidence."
		written  = "servers.json"
		whole    = `{"servers": ["east", "west"]}`
		listed   = "Both servers are listed. I wrote " + written + "."
		note     = "The cellar holds 42 boxes in March and 17 in April."
		advice   = "March, by 25 boxes."
		march    = "March has the most boxes."
		standIn  = "April is 25 short."
		april    = "April is short by 25 boxes."
		fewest   = "April has the fewest."
		exit     = sidecar.ModelEgress("auto:ca")
	)
	qualification := readUserPlanQualification(t, "PICK-12", 2, "hosted")
	closing := newCaseClose(t, "PICK-12", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	addUserPickFigures(t, sidecar.PickerOps, userPickFigure{combination: backed, successPct: 76, ratio: 8.15, minutes: 1.2})
	addUserPickFigures(t, sidecar.PickerFiles, userPickFigure{combination: reviewed, successPct: 88, ratio: 7.55, minutes: 1.3})
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		dana := world.enrollAlone(t, ctx, "dana-pairs", 2, nil)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[0], userPickPhone)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[1], userPickDesktop)
		sam := world.enrollAlone(t, ctx, "sam-no-plan", 1, nil)
		other := world.seat(t, ctx, closing, "sam's desktop", sam.devices[0], userPickDesktop)
		unspent := world.watchBalance(t, ctx, phone.device)
		pairs := map[sidecar.PickerTask]string{sidecar.PickerOps: backed, sidecar.PickerFiles: reviewed}
		tags := map[sidecar.PickerTask]string{sidecar.PickerOps: "8.1×" + userPickProjected, sidecar.PickerFiles: "7.5×" + userPickProjected}
		plans := map[sidecar.PickerTask]string{sidecar.PickerOps: "Grok", sidecar.PickerFiles: "ChatGPT"}
		checkTags := func(when string, seats ...*userPickSeat) {
			t.Helper()
			for _, seat := range seats {
				for task, id := range pairs {
					if row := seat.picker(t, task, true).Entry(id); row == nil || row.Tag.Display != tags[task] {
						t.Errorf("%s %s has %s as %+v, want %s", when, seat.name, id, row, tags[task])
					}
				}
			}
		}

		// Holds: with no plan connected neither pair is listed, and Show all has each with the tag everyone sees.
		for _, seat := range []*userPickSeat{phone, desktop, other} {
			seat.awaitRows(t, ctx, userPickQwen, userPickEngy)
			for task, id := range pairs {
				if row := seat.picker(t, task, false).Entry(id); row != nil {
					t.Errorf("%s lists %s with no plan connected: %+v", seat.name, id, row)
				}
				if row := seat.picker(t, task, true).Entry(id); row == nil || row.Disabled != "Sign in to "+plans[task]+" to use it" {
					t.Errorf("Show all on %s has %s as %+v", seat.name, id, row)
				}
			}
		}
		checkTags("With no plan", phone, desktop, other)
		if err := desktop.connectChatGpt(t, ctx); err != nil {
			t.Fatalf("sign in to ChatGPT on the desktop: %v", err)
		}
		if err := desktop.connectGrok(t, ctx); err != nil {
			t.Fatalf("sign in to Grok on the desktop: %v", err)
		}
		for _, id := range []string{sidecar.PlanIdChatGpt, sidecar.PlanIdGrok} {
			awaitUserPlan(t, ctx, id, sidecar.ConnectionStateActive, phone.device, desktop.device)
		}
		for _, seat := range []*userPickSeat{phone, desktop} {
			seat.awaitRows(t, ctx, userPickSol, userPickGrokBig)
		}
		checkTags("With both plans", phone, desktop)
		cli := desktop.terminal(t, ctx)
		setUserModel9AtTerminal(t, ctx, cli, sidecar.PlanIdGrok, "unset", exit)
		qualification.at(t, ctx, world.userPlanWorld, 0, phone.device)

		// Step 1: one row and one tap for the worker and its backup. xAI's line is there once, and what stands behind the tag
		// says that the plan charges nothing per task.
		row := desktop.picker(t, sidecar.PickerOps, false).Entry(backed)
		if row == nil || row.Name != userPickQwen+" with "+userPickGrokBig+" as backup" || row.Tag.Display != tags[sidecar.PickerOps] ||
			!strings.HasPrefix(row.Price, "per token") || !strings.HasSuffix(row.Price, " + your Grok plan") || !strings.Contains(row.Privacy, "xAI sees it") || !row.Acknowledge {
			t.Fatalf("Operations lists the pair as %+v", row)
		}
		desktop.show(t, "the picker for Operations", desktop.picker(t, sidecar.PickerOps, false))
		closing.Screens().Says(desktop.name, "the picker for Operations", row.Name, "8.1×"+userPickProjected)
		shown, err := cli.planConverse(t, ctx, []userPlanStep{{prompt: "Pick this for Operations? [y/N] ", answer: "y"}},
			"models", "set", "--task="+string(sidecar.PickerOps), "--pick="+backed)
		if err != nil || strings.Count(shown, grokLine) != 1 || !strings.Contains(shown, "On your Grok plan, no charge per task within its limits.") {
			t.Errorf("ur models set, which shows what xAI receives %d times: %v\n%s", strings.Count(shown, grokLine), err, shown)
		}
		closing.Screens().Showed(desktop.name, "ur models set", shown)
		closing.Screens().Says(desktop.name, "ur models set", grokLine)
		if picks := desktop.picks(t); picks[string(sidecar.PickerOps)] != backed || len(picks) != 1 {
			t.Errorf("the desktop's picks are %v", picks)
		}

		// Step 2: the worker says three times over that it wrote what it did not. Its backup does the work, on Dana's login
		// and by the exit she chose, and the run says that it moved.
		chat, workspace := desktop.writer(t, ctx, "desk-ops", sidecar.PickerOps)
		if model := chat.model(t); model != userPickQwen {
			t.Errorf("the run starts on %s", model)
		}
		const attempts = 3
		claims := []*computetest.ScriptedTurn{}
		for index := range 2 * attempts {
			claims = append(claims, userPick12Says(fmt.Sprintf("Try %d is done. I wrote %s.", index+1, written)))
		}
		world.answerQwen(t, claims...)
		// a strong model says what it understood before its first write (§35.6)
		answerUserPickPlan(t, world.companies.grok, "grok-4.7",
			computetest.FakePlanTurn{ToolCalls: []computetest.FakePlanToolCall{
				{Id: "call_plan", Name: sidecar.AgentToolWorkPlan, Arguments: `{"goal":"List both servers beside the app","done":"The file names both.","first_pass":["write the file"],"deadline":"Within the hour"}`},
				{Id: "call_servers", Name: "write", Arguments: fmt.Sprintf(`{"path":%q,"content":%q}`, written, whole)}}},
			computetest.FakePlanTurn{TextDeltas: []string{listed}})
		asked := "List both servers beside the app. " + world.T3().Net().Capture().CanaryText(userPickQuestion)
		events, err := chat.pickTurn(ctx, asked)
		said, _ := userPickSaid(events)
		if err != nil || len(said) == 0 || said[len(said)-1] != listed {
			t.Fatalf("the run said %q: %v\n%s", said, err, userParShown(events))
		}
		const moved = "Switching to the configured fallback " + userPickGrokBig + "."
		if moves := slices.DeleteFunc(slices.Clone(said), func(text string) bool { return !strings.Contains(text, moved) }); len(moves) != 1 {
			t.Errorf("the run says %d times that it moved to %s\n%s", len(moves), userPickGrokBig, userParShown(events))
		}
		if model := chat.model(t); model != userPickGrokBig {
			t.Errorf("the run's card shows %s once it moved", model)
		}
		closing.Screens().Showed(desktop.name, chat.name, strings.Join(slices.Concat([]string{asked}, said, []string{chat.model(t)}), "\n"))
		closing.Screens().Says(desktop.name, chat.name, moved, listed)
		if data, err := os.ReadFile(filepath.Join(workspace, written)); err != nil || string(data) != whole {
			t.Errorf("%s holds %q: %v", written, data, err)
		}
		if calls := world.chutes.Calls(); len(calls) != 2*attempts || world.chutes.Remaining() != 0 {
			t.Errorf("the worker answered %d calls before its backup took over, want %d", len(calls), 2*attempts)
		}
		calls := userPlanCalls(t, world.companies.grok)
		if len(calls) != 2 || !strings.Contains(string(calls[0].Body), "no recorded write to "+written) {
			t.Errorf("Grok took %d calls, the first without what the worker missed", len(calls))
		}
		for _, call := range calls {
			requireUserModel9Source(t, "the backup's call", call.Peer.Addr(), world.providersIn("ca"))
		}

		// Step 3: a mentor on her ChatGPT plan. Dana has redacted the token in her note, so its marker is all the mentor reads.
		token := "ghp_" + strings.Join([]string{"Wm4Rt8Lp1Xc6", "Hd9Bq2Vz5Kn3", "Ty7Fs0Gj4Ue8"}, "")
		if _, err := sdk.NewSidecarRedactionsForTest(t, desktop.device.Sidecar()).Redact([]byte(token)); err != nil {
			t.Fatalf("redact the token: %v", err)
		}
		mentored := desktop.picker(t, sidecar.PickerFiles, false).Entry(reviewed)
		if mentored == nil || mentored.Name != userPickQwen+", mentored by "+userPickSol || !strings.HasSuffix(mentored.Price, " + your ChatGPT plan") ||
			!strings.Contains(mentored.Privacy, "OpenAI sees what it reviews") || !strings.Contains(mentored.Tag.Detail, "On your ChatGPT plan, no charge per task within its limits.") {
			t.Fatalf("Files and data lists the pair as %+v", mentored)
		}
		if err := desktop.pick(sidecar.PickerFiles, mentored); err != nil {
			t.Fatalf("pick the mentored worker: %v", err)
		}
		chat, workspace = desktop.writer(t, ctx, "desk-boxes", sidecar.PickerFiles)
		if err := os.WriteFile(filepath.Join(workspace, "cellar.txt"), []byte(note+"\nThe door's token is "+token+".\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := len(world.chutes.Calls())
		world.answerQwen(t, userPick12Call("read-cellar", "read", `{"path":"cellar.txt"}`),
			userPick12Call("ask-month", "mentor_ask", `{"question":"Which month has the most boxes?"}`), userPick12Says(march))
		answerUserPickPlan(t, world.companies.chat, "gpt-6.2-sol", computetest.FakePlanTurn{TextDeltas: []string{advice}}, computetest.FakePlanTurn{TextDeltas: []string{"PASS"}})
		asked = "Which month has the most boxes in the cellar? " + world.T3().Net().Capture().CanaryText(userPickQuestion)
		if err := chat.view.Prompt(chat.id, asked); err != nil {
			t.Fatal(err)
		}
		// the mentor's verdict follows the answer in the feed
		if err := chat.settled(ctx, march); err != nil {
			t.Fatal(err)
		}
		closing.Screens().Showed(desktop.name, chat.name, asked+"\n"+march)
		closing.Screens().Says(desktop.name, chat.name, march)
		consults := userPlanCalls(t, world.companies.chat)
		if len(consults) != 2 || world.companies.chat.Remaining() != 0 {
			t.Fatalf("the mentor was asked %d times, want for its advice and for its review", len(consults))
		}
		for index, wants := range [][]string{{note, "Which month has the most boxes?", "The door's token is [REDACTED:"}, {march}} {
			for _, want := range wants {
				if !strings.Contains(string(consults[index].Body), want) {
					t.Errorf("consult %d reached OpenAI without %q", index+1, want)
				}
			}
			requireUserModel9Source(t, "the mentor's call", consults[index].Peer.Addr(), []*userPlanExit{desktop.device.leaf.device})
		}
		checkUnread := func(when string) {
			t.Helper()
			for _, call := range slices.Concat(userPlanCalls(t, world.companies.chat), userPlanCalls(t, world.companies.grok)) {
				if strings.Contains(string(call.Body), token) {
					t.Errorf("%s the token reached %s", when, call.Host)
				}
			}
		}
		checkUnread("after the review")
		worked := world.chutes.Calls()[before:]
		if len(worked) != 3 || !slices.ContainsFunc(userPick12Heard(worked[2]), func(text string) bool { return strings.Contains(text, advice) }) {
			t.Errorf("the worker took %d calls and did not read its mentor's advice last", len(worked))
		}

		// Step 4: the plan's limit meets a consult in the middle of the run. The worker reads on and gives its answer while
		// Dana is still being asked. She picks the model on her desktop, which gives the worker's next consult its advice. The
		// run had its mentor's one review of finished work in step 3 (D-HSTR-13).
		reset := time.Now().Add(time.Hour).Truncate(time.Second)
		held := computetest.NewScriptedStall(0)
		defer held.Release()
		again := userPick12Call("ask-again", "mentor_ask", `{"question":"By how many boxes is April short?"}`)
		again.Stall = held
		world.answerQwen(t, userPick12Call("ask-april", "mentor_ask", `{"question":"Is April short?"}`),
			userPick12Call("read-again", "read", `{"path":"cellar.txt"}`), again, userPick12Says(april))
		answerUserPickPlan(t, world.companies.chat, "gpt-6.2-sol", computetest.FakePlanTurn{Status: 429, ResetAt: reset})
		desktop.answerLocal(t, userPickGemma26b, standIn)
		asked = "And how short is April? " + world.T3().Net().Capture().CanaryText(userPickQuestion)
		if err := chat.view.Prompt(chat.id, asked); err != nil {
			t.Fatal(err)
		}
		var question *sidecar.HarnessUiRequest
		until := func(what string, found func(event *sidecar.HarnessEvent) bool) {
			t.Helper()
			for {
				event, err := chat.next(ctx)
				if err != nil {
					t.Fatalf("wait for %s: %v", what, err)
				}
				if found(event) {
					return
				}
				if event.Type == sidecar.HarnessEventAgentSettled {
					t.Fatalf("the run ended before %s", what)
				}
			}
		}
		until("the mentor's limit", func(event *sidecar.HarnessEvent) bool {
			if event.Type != sidecar.HarnessEventPlanLimit {
				return false
			}
			mentor, plan, at := false, "", int64(0)
			if !event.Decode("mentor", &mentor) || !mentor || !event.Decode("plan", &plan) || plan != sidecar.PlanIdChatGpt || !event.Decode("resetAtMs", &at) || at != reset.UnixMilli() {
				t.Errorf("the limit's event says mentor %t, plan %q, reset at %d, want %d", mentor, plan, at, reset.UnixMilli())
			}
			return true
		})
		until("the question about the mentor", func(event *sidecar.HarnessEvent) bool {
			if event.Type == sidecar.HarnessEventUiRequest {
				question = event.UiRequest()
			}
			return question != nil
		})
		options := []string{sidecar.PlanLimitWait, sidecar.PlanLimitLocalMentor, sidecar.PlanLimitPaidMentor}
		resets := "It resets at " + reset.UTC().Format(time.RFC3339) + "."
		if !slices.Equal(question.Options, options) || !strings.Contains(question.Message, resets) {
			t.Errorf("Dana is asked %q with %q", question.Message, question.Options)
		}
		select {
		case <-held.Reached():
		case <-ctx.Done():
			t.Fatalf("the worker did not go on while its mentor was away: %v", ctx.Err())
		}
		checkTags("At the plan's limit", phone, desktop, other)
		chat.choose(t, question, sidecar.PlanLimitLocalMentor)
		until("the stand-in", func(event *sidecar.HarnessEvent) bool {
			stands := ""
			if event.Type != sidecar.HarnessEventPlanLimit || !event.Decode("standIn", &stands) {
				return false
			}
			if stands != userPickGemma26b {
				t.Errorf("%s stands in for the mentor", stands)
			}
			return true
		})
		held.Release()
		if err := chat.settled(ctx, april); err != nil {
			t.Fatal(err)
		}
		closing.Screens().Showed(desktop.name, chat.name+" at the limit", strings.Join(slices.Concat([]string{asked, question.Title, question.Message}, question.Options, []string{april}), "\n"))
		closing.Screens().Says(desktop.name, chat.name+" at the limit", slices.Concat([]string{resets}, options, []string{april})...)
		if local := world.engines[desktop.device].Calls(); len(local) != 1 || !slices.ContainsFunc(userPick12Heard(local[0]), func(text string) bool {
			return strings.Contains(text, "By how many boxes is April short?")
		}) {
			t.Errorf("the stand-in took %d consults, want the worker's second question", len(local))
		}
		if last := world.chutes.Calls(); !slices.ContainsFunc(userPick12Heard(last[len(last)-1]), func(text string) bool { return strings.Contains(text, standIn) }) {
			t.Error("the worker answered without the stand-in's advice")
		}
		if count := len(userPlanCalls(t, world.companies.chat)); count != 3 || world.chutes.Remaining() != 0 {
			t.Errorf("ChatGPT was asked %d times, and %d of the worker's turns are left", count, world.chutes.Remaining())
		}

		// Dana ends the pairing at her terminal. The open run's next question for its mentor reaches neither one.
		cli.confirm(t, ctx, `Remove the mentor for agent "desk-boxes", its open run included?`, "harness", "mentor", "none", "--agent=desk-boxes")
		world.answerQwen(t, userPick12Call("ask-alone", "mentor_ask", `{"question":"Which month has the fewest boxes?"}`), userPick12Says(fewest))
		desktop.exchange(t, ctx, chat, userPickQuestion, "Which month has the fewest boxes?", fewest)
		alone := world.chutes.Calls()
		if !slices.ContainsFunc(userPick12Heard(alone[len(alone)-1]), func(text string) bool { return strings.Contains(text, "no mentor is paired") }) {
			t.Error("the worker was not told that it has no mentor any more")
		}
		if chats, local := len(userPlanCalls(t, world.companies.chat)), len(world.engines[desktop.device].Calls()); chats != 3 || local != 1 {
			t.Errorf("with the pairing ended ChatGPT has %d calls and the stand-in %d, want 3 and 1", chats, local)
		}
		checkUnread("after the limit")
		phone.show(t, "the picker for Files and data", phone.picker(t, sidecar.PickerFiles, true))
		closing.Screens().Says(phone.name, "the picker for Files and data", "7.5×"+userPickProjected)
		other.show(t, "the picker for Files and data", other.picker(t, sidecar.PickerFiles, true))
		closing.Screens().Says(other.name, "the picker for Files and data", "7.5×"+userPickProjected, "Sign in to ChatGPT to use it")
		qualification.at(t, ctx, world.userPlanWorld, 1, desktop.device)

		want := slices.Repeat([]string{userPickQwen + " tee"}, 2*attempts)
		want = append(want, userPickGrokBig+" plan", userPickGrokBig+" plan",
			userPickQwen+" tee", userPickQwen+" tee", userPickSol+" plan", userPickQwen+" tee", userPickSol+" plan",
			userPickQwen+" tee", userPickQwen+" tee", userPickQwen+" tee", userPickGemma26b+" local", userPickQwen+" tee",
			userPickQwen+" tee", userPickQwen+" tee")
		world.checkCalls(t, ctx, closing, phone.device, dana.vault, want...)
		unspent()
		world.checkUnnamed(t)
		world.checkTokens(t)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// Every message of a model's call, as the model read it.
func userPick12Heard(call *computetest.ScriptedCall) []string {
	texts := []string{}
	for _, message := range call.Request.Messages {
		texts = append(texts, message.Text())
	}
	return texts
}
