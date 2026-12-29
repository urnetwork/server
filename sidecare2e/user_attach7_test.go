//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-7 (INTEGRATION.md): tasks for a session that is busy, each with its choice of when to run, and every step of
// a run as one operation of its thread.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

const (
	// How often the laptop says that a run still works. A step of the case's
	// clock is one of them, so that a whole thread of them stays close to the
	// services' time.
	userAttach7Interval = 20 * time.Second

	userAttach7Prompt = "5f1c2a3b4c5d6e7f8091a2b3c4d5e6f7"
	userAttach7Refs   = `[{"repo":"0193a1b2c3d4e5f60718293a4b5c6d72","path":"README.md"}]`
)

// The members an operation of a run thread has beside op (sections 7.12 and
// 34.11, QD-1611): the ones it can't be without, and the ones it may add.
type userAttach7Members struct {
	op       string
	required []string
	optional map[string]string
}

var userAttach7Operations = []*userAttach7Members{
	{op: "request", required: []string{"model", "effort", "task", "offer"},
		optional: map[string]string{"when_busy": `"auto"`, "dir": `"notes"`, "read_only": `true`, "refs": userAttach7Refs}},
	{op: "queued", required: []string{"device", "label", "place"}, optional: map[string]string{"reason": `"queued: it would write in the same folder"`}},
	{op: "started", required: []string{"path"}},
	{op: "progress", required: []string{"state"}, optional: map[string]string{"tool": `"Bash"`, "text": `"still working"`, "notice": `"cannot stop"`}},
	{op: "prompt", required: []string{"tool", "text", "at"}},
	{op: "answer", required: []string{"prompt", "decision"}},
	{op: "steer", required: []string{"mode", "text"}},
	{op: "stop"},
	{op: "result", required: []string{"text", "stop_reason"}, optional: map[string]string{"limit": `"rate_limit"`}},
	{op: "refused", required: []string{"code", "reason"}},
}

// Dana sends four tasks to the Claude Code session that is busy on her laptop.
// Each busy choice says why its task waits and where. She takes one back,
// steers one, stops one, and her plan's limit ends one. Every step of it is one
// operation of the run's thread, which takes no other member.
func TestE2eUserAttach7(t *testing.T) {
	withUserAttachDesk(t, &userAttachDeskSettings{CaseId: "ATTACH-7", Installed: []string{userFlClaude}, Configure: func(core *sidecar.SidecarSettings) {
		core.Skill.Attached.WorkingInterval = userAttach7Interval
	}}, func(ctx context.Context, t testing.TB, desk *userAttachDesk) {
		claude := desk.openClaude(ctx, t)
		steered, fresh, withdrawn := userAttach7Busy(ctx, t, desk, claude)
		userAttach7Limit(ctx, t, desk, claude, fresh)
		stopped := userAttach7Stop(ctx, t, desk, claude)
		userAttach7Closed(ctx, t, desk, steered, fresh, withdrawn, stopped)
		userAttach7Grammar(ctx, t, desk)
		claude.close(t)
		desk.phone.awaitOffers(t, ctx)
	})
}

// 1. The three busy choices, a withdrawal and a steer. The first task also asks
// for a permission, whose prompt is named by the message that brought it.
func userAttach7Busy(ctx context.Context, t testing.TB, desk *userAttachDesk, claude *userFlSession) (steered, fresh, withdrawn string) {
	t.Helper()
	capture := desk.world.T3().Net().Capture()
	tidy, steer := "Tidy the notes' index. "+capture.CanaryText("a started task"), "Keep the old titles too. "+capture.CanaryText("a steer")
	const sort, count = "Sort the notes by date.", "Count the notes."
	claude.prompt(t, userBot6Text)
	desk.phone.awaitBusy(t, ctx, userFlClaudeSession)

	runs := []string{}
	for index, choice := range []struct {
		task     string
		busy     sidecar.HarnessWhenBusy
		reason   string
		switchTo string
	}{
		// the choice to queue has one tap that starts a session instead
		{task: tidy, busy: sidecar.HarnessWhenBusyQueue, reason: userPar12Waits, switchTo: string(sidecar.HarnessWhenBusyNew)},
		{task: sort, busy: sidecar.HarnessWhenBusyAuto, reason: userBot6SameFolder, switchTo: string(sidecar.HarnessWhenBusyNew)},
		// no attached harness starts a second session yet, so this choice waits too and says so
		{task: count, busy: sidecar.HarnessWhenBusyNew, reason: userPar12NoStart},
	} {
		run := desk.choose(t, userFlClaudeSession, choice.task, choice.busy)
		card := desk.card(ctx, t, run, "waits in the session's queue", func(card *sidecar.DaemonRunCard) bool { return card.Acknowledged && card.State == "queued" })
		if card.Reason != choice.reason || card.Position != index+1 || card.SwitchTo != choice.switchTo || !card.Stoppable || card.Steer != "" ||
			card.Session != userFlClaudeSession || card.Project != userFlProject || card.Device != desk.laptop.device.Name {
			t.Errorf("the task sent as %s reads %+v, want place %d and %q", choice.busy, card, index+1, choice.reason)
		}
		runs = append(runs, run)
	}
	steered, withdrawn, fresh = runs[0], runs[1], runs[2]

	desk.command(t, ctx, []userFlAnswer{{question: "Stop or withdraw run " + withdrawn, reply: "y"}}, nil, "stop", withdrawn)
	if card := desk.awaitState(t, ctx, withdrawn, "stopped"); card.Stopped != "withdrawn" || card.Result != "" {
		t.Errorf("the withdrawn task's card reads %+v", card)
	}
	desk.closing.Effects().Refused(userFlRunEffect, withdrawn)

	desk.hand(t, ctx, claude, steered, tidy)
	card := desk.card(ctx, t, steered, "names its delivery path", func(card *sidecar.DaemonRunCard) bool { return card.State == "started" })
	if card.Reason != "hook" || card.Steer != "after_turn" || !card.Stoppable || card.SwitchTo != "" {
		t.Errorf("the started task's card reads %+v", card)
	}

	const list = "ls -a"
	asked := desk.ask(ctx, t, claude, steered, list, "")
	runner := desk.phone.app.HarnessRuns()
	for what, err := range map[string]error{
		"an answer with a steer's text": runner.Answer(`{"run":"` + steered + `","prompt":"` + asked.Prompt.Id + `","allow":true,"text":"go on"}`),
		"an answer to no prompt":        runner.Answer(`{"run":"` + steered + `","prompt":"` + userAttach7Prompt + `","allow":true}`),
		"a steer with a prompt":         runner.Steer(`{"run":"` + steered + `","text":"go on","prompt":"` + asked.Prompt.Id + `"}`),
	} {
		if err == nil {
			t.Errorf("the phone sent %s", what)
		}
	}
	for _, more := range []string{`"refs":` + userAttach7Refs, `"op":"forget"`, `"prompt":"` + asked.Prompt.Id + `"`} {
		if answer, err := runner.Start(`{"offer":"` + userFlOfferOf(t, desk.phone.offers(t), userFlClaudeSession).Id + `","task":"` + count + `",` + more + `}`); err == nil {
			t.Errorf("a task with %s opened %s", more, answer)
		}
	}
	if err := desk.answer(t, steered, asked.Prompt.Id, true); err != nil {
		t.Fatalf("allow %q: %v", list, err)
	}
	if done := claude.call(t, &userFlHarnessCall{Op: "guarded"}); done.Decision != "allow" || done.ExitCode != 0 {
		t.Errorf("the allowed command ended %+v", done)
	}
	claude.asks++
	thread := desk.thread(ctx, t, steered)
	prompts, answers := []string{}, []string{}
	for _, read := range thread.Messages {
		message := read.Message
		if message.Thread != thread.Thread {
			t.Errorf("the run %s holds a message of thread %s", steered, message.Thread)
		}
		if message.Run != nil && message.Run.Op == "prompt" {
			prompts = append(prompts, message.Id.String())
		}
		if message.Run != nil && message.Run.Op == "answer" {
			answers = append(answers, message.Run.Prompt)
		}
	}
	if want := []string{asked.Prompt.Id}; !slices.Equal(prompts, want) || !slices.Equal(answers, want) {
		t.Errorf("the thread holds the prompts %v answered as %v, and the phone's card named %v", prompts, answers, want)
	}

	desk.command(t, ctx, []userFlAnswer{{question: "Send follow_up to run " + steered, reply: "y"}}, nil, "steer", "--follow-up", steered, steer)
	if handed := claude.finish(t); handed != steer {
		t.Errorf("the session's next turn is not Dana's steer: %q", handed)
	}
	// the steered task ends, and the same turn's end hands over the one behind it
	if handed := claude.finish(t); !strings.Contains(handed, count) {
		t.Errorf("the session's next turn is not the task that asked for a session of its own: %q", handed)
	}
	desk.took(fresh)
	if card := desk.awaitState(t, ctx, steered, "finished"); !strings.Contains(card.Result, "Recorded answer from the ") || card.Stoppable || card.Steer != "" {
		t.Errorf("the finished task's card reads %+v", card)
	}
	transcript := claude.transcript(t)
	if strings.Count(transcript, tidy) != 1 || strings.Count(transcript, steer) != 1 || strings.Contains(transcript, sort) {
		t.Error("the session did not take the task and the steer once each, and the withdrawn task never")
	}
	claude.show(t, desk.closing, tidy, steer)
	return steered, fresh, withdrawn
}

// 3. The run says that it works, and nothing a tool printed. Its thread fills
// with that up to its bound, and the message that ends it still fits.
func userAttach7Limit(ctx context.Context, t testing.TB, desk *userAttachDesk, claude *userFlSession, run string) {
	t.Helper()
	printed := desk.world.T3().Net().Capture().CanaryText("a tool's output")
	if shell := claude.shell(t, "printf '%s' '"+printed+"'"); !strings.Contains(shell.Output, printed) {
		t.Fatalf("the session's command printed %q", shell.Output)
	}
	bound := desk.laptop.device.settings.Skill.Attached.ProgressMaxCount
	held := len(desk.thread(ctx, t, run).Messages)
	for held < bound-1 {
		desk.clock.advance(userAttach7Interval)
		awaitUserHelp(t, ctx, "the run says that it still works", func() bool {
			grown := len(desk.thread(ctx, t, run).Messages)
			defer func() { held = grown }()
			return held < grown
		})
	}
	// that it still works says nothing of what it does: the card stays started, with no tool and no words (DESIGN-UI.md's
	// T19)
	if card := desk.card(ctx, t, run, "is there", func(*sidecar.DaemonRunCard) bool { return true }); card.LastWords != "" ||
		card.Tool != "" || card.State != "started" || card.Result != "" {
		t.Errorf("the working task's card reads %+v", card)
	}
	desk.show(ctx, t, "a working task", run, run, "started")
	// one place is left, which no later word of its work may take
	for range 2 {
		desk.clock.advance(userAttach7Interval)
		claude.shell(t, "true")
	}
	if full := desk.thread(ctx, t, run); len(full.Messages) != bound-1 {
		t.Errorf("the working task's thread holds %d messages, and its result needs the last of %d", len(full.Messages), bound)
	}

	claude.call(t, &userFlHarnessCall{Op: "limit"})
	card := desk.card(ctx, t, run, "ends", userPar12Over)
	if card.State != "finished" || card.Stopped != "limit" || card.Reason != "rate_limit" || !strings.Contains(card.Result, userBot6LimitText) {
		t.Errorf("the task the plan's limit ended reads %+v", card)
	}
	thread := desk.thread(ctx, t, run)
	if last := thread.Messages[len(thread.Messages)-1].Message.Run; len(thread.Messages) != bound || last.Op != "result" || last.Limit != "rate_limit" {
		t.Errorf("the thread of %d messages ends in %+v, want its result as the last of %d", len(thread.Messages), last, bound)
	}
	for _, read := range thread.Messages {
		data, err := sidecar.EncodeAgentMessage(read.Message, desk.phone.device.settings.Skill)
		if err != nil {
			t.Fatal(err)
		}
		if step := read.Message.Run; strings.Contains(string(data), printed) || step.Op == "progress" && (step.Tool != "" || step.Text == nil || *step.Text != "still working") {
			t.Errorf("the thread says more than that the task works: %s", data)
		}
	}
	desk.show(ctx, t, "a task the plan's limit ended", run, "rate_limit", userBot6LimitText)
	claude.show(t, desk.closing, printed)
}

// Dana stops a task that has started. Claude Code goes no further once its turn
// ends, and her card says that it stopped.
func userAttach7Stop(ctx context.Context, t testing.TB, desk *userAttachDesk, claude *userFlSession) string {
	t.Helper()
	const rename = "Rename the notes."
	claude.prompt(t, userBot6Text)
	desk.phone.awaitBusy(t, ctx, userFlClaudeSession)
	run := desk.choose(t, userFlClaudeSession, rename, sidecar.HarnessWhenBusyQueue)
	desk.hand(t, ctx, claude, run, rename)
	desk.command(t, ctx, []userFlAnswer{{question: "Stop or withdraw run " + run, reply: "y"}}, nil, "stop", run)
	desk.card(ctx, t, run, "takes no second stop", func(card *sidecar.DaemonRunCard) bool { return !card.Stoppable && card.Steer == "" })
	if ended := claude.call(t, &userFlHarnessCall{Op: "finish"}); !ended.Halted || ended.Task != "" {
		t.Errorf("the stopped turn ended %+v", ended)
	}
	card := desk.card(ctx, t, run, "ends", userPar12Over)
	if card.State != "stopped" || card.Stopped != "stopped" || !strings.Contains(card.Result, "Recorded answer from the ") {
		t.Errorf("the stopped task's card reads %+v", card)
	}
	desk.show(ctx, t, "a stopped task", run, "stopped")
	if handed := claude.finish(t); handed != "" {
		t.Errorf("the stopped session was handed %q", handed)
	}
	return run
}

// The message that ends a run closes its thread to every operation.
func userAttach7Closed(ctx context.Context, t testing.TB, desk *userAttachDesk, runs ...string) {
	t.Helper()
	runner := desk.phone.app.HarnessRuns()
	for _, run := range runs {
		before := desk.thread(ctx, t, run)
		last := before.Messages[len(before.Messages)-1].Message.Run
		if ended := slices.IndexFunc(before.Messages, func(read *sidecar.AgentMessageRead) bool { return read.Message.Run.Op == "result" }); ended != len(before.Messages)-1 {
			t.Errorf("run %s goes on after its result: %+v", run, last)
		}
		for what, err := range map[string]error{
			"stop":   runner.Stop(run),
			"steer":  runner.Steer(`{"run":"` + run + `","text":"go on"}`),
			"answer": runner.Answer(`{"run":"` + run + `","prompt":"` + userAttach7Prompt + `","allow":true}`),
		} {
			if err == nil {
				t.Errorf("the ended run %s took a %s", run, what)
			}
		}
		if after := desk.thread(ctx, t, run); len(after.Messages) != len(before.Messages) {
			t.Errorf("the ended run %s grew from %d messages to %d", run, len(before.Messages), len(after.Messages))
		}
	}
}

// 2. Each operation of the case's own threads, with every member it can't be
// without taken away, every member it may have added, and every member of
// another operation added.
func userAttach7Grammar(ctx context.Context, t testing.TB, desk *userAttachDesk) {
	t.Helper()
	settings := desk.phone.device.settings.Skill
	sent := map[string]string{}
	envelope, ran := "", ""
	for _, thread := range userFlThreads(t, ctx, desk.phone.device) {
		for _, read := range thread.Messages {
			if read.Message.Run == nil {
				continue
			}
			data, err := sidecar.EncodeAgentMessage(read.Message, settings)
			if err != nil {
				t.Fatal(err)
			}
			var message struct {
				Run json.RawMessage `json:"run"`
			}
			if err := json.Unmarshal(data, &message); err != nil {
				t.Fatal(err)
			}
			envelope, ran = string(data), string(message.Run)
			sent[read.Message.Run.Op] = ran
			if parsed, err := sidecar.ParseAgentMessage(data, settings); err != nil || parsed.Run.Op != read.Message.Run.Op || parsed.Thread != thread.Thread {
				t.Errorf("the thread's own %s does not read back: %v", ran, err)
			}
		}
	}
	// every task here reached its session, so none was refused
	sent["refused"] = `{"op":"refused","code":"model_refused","reason":"The current model or session policy does not permit this task."}`
	parse := func(run string) error {
		_, err := sidecar.ParseAgentMessage([]byte(strings.Replace(envelope, ran, run, 1)), settings)
		return err
	}
	foreign := map[string]string{}
	for _, operation := range userAttach7Operations {
		members := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(sent[operation.op]), &members); err != nil {
			t.Fatalf("no thread of the case holds a %s: %v", operation.op, err)
		}
		for _, name := range operation.required {
			foreign[name] = string(members[name])
		}
		for name, value := range operation.optional {
			foreign[name] = value
		}
	}
	for _, operation := range userAttach7Operations {
		members := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(sent[operation.op]), &members); err != nil {
			t.Fatal(err)
		}
		with := func(change func(map[string]json.RawMessage)) string {
			changed := map[string]json.RawMessage{}
			for name, value := range members {
				if _, optional := operation.optional[name]; !optional {
					changed[name] = value
				}
			}
			change(changed)
			return string(userProgramJson(t, changed))
		}
		if bare := with(func(map[string]json.RawMessage) {}); parse(bare) != nil {
			t.Errorf("a %s with its required members alone is refused: %s", operation.op, bare)
		}
		for _, name := range append([]string{"op"}, operation.required...) {
			if short := with(func(changed map[string]json.RawMessage) { delete(changed, name) }); !errors.Is(parse(short), sidecar.ErrAgentMessageInvalid) {
				t.Errorf("a %s without its %s was read: %s", operation.op, name, short)
			}
		}
		for name, value := range foreign {
			if slices.Contains(operation.required, name) {
				continue
			}
			_, optional := operation.optional[name]
			longer := with(func(changed map[string]json.RawMessage) { changed[name] = json.RawMessage(value) })
			if err := parse(longer); optional != (err == nil) {
				t.Errorf("a %s with %s was read %t, want %t: %s", operation.op, name, err == nil, optional, longer)
			}
		}
	}
	for _, run := range []string{`{"op":"forget"}`, `{"op":"stop","prompt":"` + userAttach7Prompt + `"}`, `{"op":"steer","mode":"steer","text":"go","refs":` + userAttach7Refs + `}`,
		`{"op":"stop","text":null}`, `{"op":"stop","op":"stop"}`, `null`} {
		if err := parse(run); !errors.Is(err, sidecar.ErrAgentMessageInvalid) {
			t.Errorf("a run thread read %s", run)
		}
	}
}
