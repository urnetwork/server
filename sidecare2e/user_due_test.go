//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE: a run keeps to the person's time (INTEGRATION.md's DUE family).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// DUE-1. A time in the request is the run's deadline, kept from her request to the stop.
func TestE2eUserDue1(t *testing.T) {
	withDueStack(t, "DUE-1", func(t testing.TB, ctx context.Context, stack *dueStack) {
		agent, closeAgent := stack.openPhoneAgent(ctx, t, "dana-login", dueWorker, "read", "write", "work_plan")
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
		script := stack.script(dueWorker)
		word := stack.privacy.word("Dana's request")
		plan := dueLoginPlan("3:20 pm")
		plan.Goal += " " + word

		early := script.turn(t, "", dueWrite(t, "early", dueLoginPath, dueLoginFixed))
		bare := script.turn(t, "", dueCall(t, "bare", "work_plan", duePlan{Goal: plan.Goal, Done: plan.Done, Steps: plan.Steps}),
			dueWrite(t, "still-early", dueLoginPath, dueLoginFixed))
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", plan))
		if err := agent.view.Prompt(agent.id, "Fix the login bug in 20 minutes. "+word); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, early)
		reading := agent.deadline(t)
		due := reading.Requested.Add(20 * time.Minute)
		if reading.Source != sidecar.HarnessDeadlinePerson || !reading.Due.Equal(due) || reading.Due.Local().Format("3:04 pm") != "3:20 pm" ||
			reading.Requested.Before(stack.start) {
			t.Fatalf("the card shows %s, set by %q", reading.Due.Local(), reading.Source)
		}
		agent.await(ctx, t, "her deadline's event", func(event *sidecar.HarnessEvent) bool {
			return dueDeadlineEvent(event, due, sidecar.HarnessDeadlinePerson)
		})
		early.stall.Release()
		refused := dueTail(script.request(ctx, t, bare))
		if !strings.Contains(refused, "write what you understood first: work_plan's goal, done and first_pass") {
			t.Fatalf("the first write ran with no plan:\n%s", refused)
		}
		bare.stall.Release()
		// the plan's own answer says what it lacks, and so does the refusal of the write after it (CO-252)
		request := script.request(ctx, t, first)
		if told := dueAnswer(t, request, "bare"); !strings.Contains(told, "It still needs first_pass before anything can be written") {
			t.Fatalf("a plan with no first pass answered %q", told)
		}
		if refused := dueAnswer(t, request, "still-early"); !strings.Contains(refused, "write what you understood first: your plan still needs first_pass, so send work_plan again, whole") {
			t.Fatalf("a plan with no first pass released a write:\n%s", refused)
		}
		agent.workspaceHolds(t, dueLoginPath, dueLoginBroken)

		// her request's deadline, the plan's first pass and its estimate are on the card before any write
		fix := script.turn(t, "", dueWrite(t, "fix", dueLoginPath, dueLoginFixed), dueCall(t, "fixed", "work_plan", plan.with(map[string]string{"fix": "done", "test": "doing"})))
		first.stall.Release()
		script.request(ctx, t, fix)
		card := agent.card(t)
		if !card.Clock.Due.Equal(due) || !slices.Equal(card.FirstPass, plan.FirstPass) || card.Estimate != plan.Estimate || len(card.Later) != 2 ||
			card.Clock.FirstCount != 3 || card.Clock.LaterCount != 2 {
			t.Fatalf("the card shows due %s, first pass %v about %d min and %d later items", card.Clock.Due.Local(), card.FirstPass, card.Estimate, len(card.Later))
		}
		agent.workspaceHolds(t, dueLoginPath, dueLoginBroken)

		look := script.turn(t, "", dueCall(t, "look", "read", map[string]string{"path": dueLoginPath}))
		fix.stall.Release()
		script.request(ctx, t, look)
		stack.clock.advanceTo(t, reading.Requested.Add(8*time.Minute))
		// a plan's own words about its time never move the bound
		moved := plan.with(map[string]string{"fix": "done", "test": "doing"})
		moved.Deadline = "6 pm"
		again := script.turn(t, "", dueCall(t, "restate", "work_plan", moved))
		look.stall.Release()
		dueWantMeter(t, script.request(ctx, t, again), "8 of 20 min · first pass 1 of 3 · about 6 min for it")
		card = agent.card(t)
		if line := card.Clock.CardLine(card.At); !strings.Contains(line, "first pass in about 6 min · due 3:20 pm") {
			t.Fatalf("the run card reads %q", line)
		}
		wait := script.turn(t, "", dueCall(t, "wait", "read", map[string]string{"path": dueLoginPath}))
		again.stall.Release()
		sent := dueText(script.request(ctx, t, wait))
		if current := agent.deadline(t); !current.Due.Equal(due) || current.Source != sidecar.HarnessDeadlinePerson {
			t.Fatalf("the plan moved the deadline to %s (%s)", current.Due.Local(), current.Source)
		}

		// she gives it 15 more minutes: the next meter line counts to 3:35, never a request already sent
		changed := agent.change(t, map[string]any{"extend": 15 * time.Minute})
		asked := due
		due = due.Add(15 * time.Minute)
		extended := due
		if !changed.Due.Equal(due) || changed.Source != sidecar.HarnessDeadlinePerson || changed.Due.Local().Format("3:04 pm") != "3:35 pm" {
			t.Fatalf("Extend moved the deadline to %s (%s)", changed.Due.Local(), changed.Source)
		}
		agent.await(ctx, t, "the extended deadline's event", func(event *sidecar.HarnessEvent) bool {
			return dueDeadlineEvent(event, due, sidecar.HarnessDeadlinePerson)
		})
		if now := dueText(script.sent(t, wait)); now != sent || strings.Contains(now, "of 35 min") {
			t.Fatal("the change reached a request already sent")
		}
		later := script.turn(t, "", dueCall(t, "later", "read", map[string]string{"path": dueLoginPath}))
		wait.stall.Release()
		dueWantMeter(t, script.request(ctx, t, later), "8 of 35 min · first pass 1 of 3 · about 6 min for it")
		if card = agent.card(t); !strings.Contains(card.Clock.CardLine(card.At), "due 3:35 pm") {
			t.Fatalf("after Extend the run card reads %q", card.Clock.CardLine(card.At))
		}

		// she picks 3:45 with Change, then stops the run
		due = reading.Requested.Truncate(time.Minute).Add(45 * time.Minute)
		if changed = agent.change(t, map[string]any{"due": due}); !changed.Due.Equal(due) || changed.Source != sidecar.HarnessDeadlinePerson {
			t.Fatalf("Change moved the deadline to %s (%s)", changed.Due.Local(), changed.Source)
		}
		last := script.turn(t, "", dueWrite(t, "never", dueNotePath, dueNoteText))
		later.stall.Release()
		dueWantMeter(t, script.request(ctx, t, last), "8 of 45 min · first pass 1 of 3 · about 6 min for it")
		if changed = agent.change(t, map[string]any{"stop": true}); !changed.Stopped {
			t.Fatal("Stop now left the run open")
		}
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		last.stall.Release()
		agent.await(ctx, t, "the stopped run's end", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentSettled })
		if calls := stack.model.Calls(); len(calls) != last.index+1 {
			t.Fatalf("the stopped run made %d model calls after Stop now", len(calls)-last.index-1)
		}
		card = agent.card(t)
		if card.Clock.Phase != "stop" || card.Clock.FirstChecked != 1 || len(card.Results) != 1 || card.Results[0].Stage != "partial" {
			t.Fatalf("the stopped run's card shows %q with %d checked and %+v", card.Clock.Phase, card.Clock.FirstChecked, card.Results)
		}
		agent.workspaceHolds(t, dueLoginPath, dueLoginFixed)
		agent.workspaceHolds(t, dueNotePath, "# Changes\n")
		for _, call := range stack.model.Calls() {
			for _, tool := range call.Request.Tools {
				if strings.Contains(tool.Name, "deadline") {
					t.Fatalf("the agent has the tool %s", tool.Name)
				}
			}
		}

		// her laptop reads each bound from her vault, in the order she set them
		writer := stack.phone.Core().Identity().SidecarId
		view := stack.recorded(ctx, t, stack.phoneRecord, stack.laptopRecord, agent.agent)
		dueWantBounds(t, view, writer, dueBound{Due: asked, Source: sidecar.HarnessDeadlinePerson},
			dueBound{Due: extended, Source: sidecar.HarnessDeadlinePerson}, dueBound{Due: due, Source: sidecar.HarnessDeadlinePerson},
			dueBound{Due: due, Source: sidecar.HarnessDeadlinePerson, Stopped: true})
		// Stop now delivers what works, and names what is missing
		dueWantPartial(t, view, writer, []string{"Test an empty password", "Note the fix"}, map[string]string{dueLoginPath: dueLoginFixed})
		stack.says(t, due26Phone, due26RunView, word)
		stack.says(t, due26Phone, dueCardView, "first pass in about 6 min · due 3:20 pm", "due 3:35 pm")
	})
}

// DUE-1, also. A wall time is Dana's own, though her phone's process has no zone to read it in, and a model in a
// weak harness gets the same deadline and meter line.
func TestE2eUserDue1LocalTime(t *testing.T) {
	withDueOptions(t, closeDueCase(t, "DUE-1", &dueOptions{ProcessZone: time.UTC}), func(t testing.TB, ctx context.Context, stack *dueStack) {
		// 2 pm there, so 5 pm is still ahead
		name, zone := dueZoneAtHour(t, stack.clock.Now(), 14)
		stack.space.GetApi().SetMailLocale(name, nil)
		word := stack.privacy.word("Dana's request")
		for _, each := range []struct {
			name, model, prompt string
			due                 func(requested time.Time) time.Time
		}{
			{name: "dana-by-five", model: dueWorker, prompt: "Fix the login bug by 5 pm.", due: func(requested time.Time) time.Time {
				day := requested.In(zone)
				return time.Date(day.Year(), day.Month(), day.Day(), 17, 0, 0, 0, zone)
			}},
			{name: "dana-in-an-hour", model: dueWorker, prompt: "Fix the login bug in an hour.", due: func(requested time.Time) time.Time { return requested.Add(time.Hour) }},
			{name: "dana-weak", model: dueWeak, prompt: "Fix the login bug in 20 minutes.", due: func(requested time.Time) time.Time { return requested.Add(20 * time.Minute) }},
		} {
			agent, closeAgent := stack.openPhoneAgent(ctx, t, each.name, each.model, "read", "write", "work_plan")
			script := stack.script(each.model)
			first := script.turn(t, "", dueCall(t, "plan", "work_plan", dueLoginPlan("as asked")))
			if err := agent.view.Prompt(agent.id, each.prompt+" "+word); err != nil {
				t.Fatal(err)
			}
			script.request(ctx, t, first)
			reading := agent.deadline(t)
			due := each.due(reading.Requested)
			if reading.Source != sidecar.HarnessDeadlinePerson || !reading.Due.Equal(due) {
				t.Fatalf("%q became %s, set by %q, want %s", each.prompt, reading.Due.In(zone), reading.Source, due)
			}
			// the meter of the plan's own turn is settled before the plan counts
			look := script.turn(t, "", dueCall(t, "look", "read", map[string]string{"path": dueLoginPath}))
			first.stall.Release()
			script.request(ctx, t, look)
			last := script.turn(t, "I will go on after your word.")
			look.stall.Release()
			window := int((due.Sub(reading.Requested)-1)/time.Minute) + 1
			dueWantMeter(t, script.request(ctx, t, last), fmt.Sprintf("0 of %d min · first pass 0 of 3 · about 9 min for it", window))
			if card := agent.card(t); !card.Clock.Due.Equal(due) || card.Clock.RemainingMinutes != 9 {
				t.Fatalf("the card shows due %s and about %d min", card.Clock.Due.In(zone), card.Clock.RemainingMinutes)
			}
			if stopped := agent.change(t, map[string]any{"stop": true}); !stopped.Stopped {
				t.Fatal("Stop now left the run open")
			}
			last.stall.Release()
			if err := agent.agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
			view := stack.recorded(ctx, t, stack.phoneRecord, stack.laptopRecord, agent.agent)
			dueWantBounds(t, view, stack.phone.Core().Identity().SidecarId, dueBound{Due: due, Source: sidecar.HarnessDeadlinePerson},
				dueBound{Due: due, Source: sidecar.HarnessDeadlinePerson, Stopped: true})
			closeAgent()
		}
		stack.says(t, due26Phone, due26RunView, word)
	})
}

// DUE-1, also. `ur harness deadline` shows the run's clock in a terminal and changes it there, at Dana's word.
func TestE2eUserDue1Terminal(t *testing.T) {
	options := closeDueCase(t, "DUE-1", &dueOptions{})
	executable := dueTerminal(t)
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		desktop, closeDesktop := stack.desktop(ctx, t, executable)
		defer closeDesktop()
		const name = "dana-terminal"
		agent, closeAgent := desktop.openAgent(ctx, t, name, dueWorker, "read", "write", "work_plan")
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
		script := stack.script(dueWorker)
		word := stack.privacy.word("Dana's request")
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", dueLoginPlan("3:20 pm")))
		if err := agent.view.Prompt(agent.id, "Fix the login bug in 20 minutes. "+word); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, first)
		wait := script.turn(t, "", dueCall(t, "look", "read", map[string]string{"path": dueLoginPath}))
		first.stall.Release()
		script.request(ctx, t, wait)
		asked := agent.deadline(t).Due

		shown := desktop.terminal(ctx, t, "", "", "harness", "deadline", name)
		for _, want := range []string{"0 of 3 · first pass in about 9 min · due 3:20 pm", "First pass\nFix the comparison · about 3 min\n",
			"Later\nRefactor the auth package · about 4 min\n"} {
			if !strings.Contains(shown, want) {
				t.Fatalf("ur harness deadline shows no %q:\n%s", want, shown)
			}
		}

		// a change she declines changes nothing, one she confirms reaches the next meter line
		run := agent.agent.Run().Id().String()
		question := "Extend by 15m0s for run " + run
		desktop.terminal(ctx, t, question, "n", "harness", "deadline", name, "extend", "15m")
		if due := agent.deadline(t).Due; !due.Equal(asked) {
			t.Fatalf("a declined change moved the deadline to %s", due)
		}
		printed := desktop.terminal(ctx, t, question, "y", "harness", "deadline", name, "extend", "15m")
		extended := asked.Add(15 * time.Minute)
		reading := agent.deadline(t)
		if !reading.Due.Equal(extended) || reading.Source != sidecar.HarnessDeadlinePerson || !strings.Contains(printed, "due "+extended.Local().Format(time.RFC3339)+" · person") {
			t.Fatalf("the terminal moved the deadline to %s (%s) and printed:\n%s", reading.Due, reading.Source, printed)
		}
		stack.clock.advanceTo(t, reading.Requested.Add(4*time.Minute))
		again := script.turn(t, "", dueCall(t, "look-again", "read", map[string]string{"path": dueLoginPath}))
		wait.stall.Release()
		dueWantMeter(t, script.request(ctx, t, again), "4 of 35 min · first pass 0 of 3 · about 9 min for it")

		later := reading.Requested.Truncate(time.Minute).Add(45 * time.Minute)
		desktop.terminal(ctx, t, "Change the deadline to "+later.Local().Format(time.RFC3339)+" for run "+run, "y",
			"harness", "deadline", name, "change", later.Local().Format(time.RFC3339))
		if shown = desktop.terminal(ctx, t, "", "", "harness", "deadline", name); !strings.Contains(shown, "due 3:45 pm") {
			t.Fatalf("after the change ur harness deadline shows:\n%s", shown)
		}
		desktop.terminal(ctx, t, "Remove the deadline for run "+run, "y", "harness", "deadline", name, "remove")
		if shown = desktop.terminal(ctx, t, "", "", "harness", "deadline", name); !strings.Contains(shown, "No deadline") {
			t.Fatalf("with no deadline ur harness deadline shows:\n%s", shown)
		}
		desktop.terminal(ctx, t, "Stop now for run "+run, "y", "harness", "deadline", name, "stop")
		again.stall.Release()
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}

		view := stack.recorded(ctx, t, stack.laptopRecord, stack.phoneRecord, agent.agent)
		dueWantBounds(t, view, stack.laptop.Sidecar().Identity().SidecarId, dueBound{Due: asked, Source: sidecar.HarnessDeadlinePerson},
			dueBound{Due: extended, Source: sidecar.HarnessDeadlinePerson}, dueBound{Due: later, Source: sidecar.HarnessDeadlinePerson},
			dueBound{Source: sidecar.HarnessDeadlineNone}, dueBound{Source: sidecar.HarnessDeadlinePerson, Stopped: true})
		stack.says(t, due26Laptop, due26RunView, word)
		stack.says(t, due26Laptop, due26TerminalView, "due 3:45 pm", "No deadline")
	})
}

// DUE-1, also. The run is on Dana's laptop and she is away from it: her phone shows its clock, and what she taps there
// is her own word on the laptop.
func TestE2eUserDue1Phone(t *testing.T) {
	options := closeDueCase(t, "DUE-1", &dueOptions{})
	executable := dueTerminal(t)
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		desktop, closeDesktop := stack.desktop(ctx, t, executable)
		defer closeDesktop()
		const name = "dana-away"
		agent, closeAgent := desktop.openAgent(ctx, t, name, dueWorker, "read", "write", "work_plan")
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
		script := stack.script(dueWorker)
		word := stack.privacy.word("Dana's request")
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", dueLoginPlan("3:20 pm")))
		if err := agent.view.Prompt(agent.id, "Fix the login bug in 20 minutes. "+word); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, first)
		wait := script.turn(t, "", dueCall(t, "look", "read", map[string]string{"path": dueLoginPath}))
		first.stall.Release()
		sent := dueText(script.request(ctx, t, wait))
		asked := agent.deadline(t).Due

		run := &due6Run{name: name, agentId: agent.id, agent: agent.agent}
		phone := (&due6Desk{core: stack.laptop.Sidecar(), view: agent.view}).reachFrom(ctx, t, stack.device)
		shown := &dueEvents{changed: make(chan struct{})}
		subscription := phone.view.AddListener(shown)
		// under the name by which due6Phone hands the close each card it reads
		stack.keeps(thrClosePhone, due26RunView, shown.shown)
		defer func() {
			if received, _, err := shown.read(); t.Failed() {
				t.Logf("what the phone was shown, %v:\n%s", err, dueTrail(received))
			}
			subscription.Close()
		}()
		phone.open(ctx, t, run)
		opened := time.Now()
		connected := func() { dueConnected(ctx, t, phone, run) }
		card := phone.card(t, run)
		stack.keepsText(thrClosePhone, dueCardView, strings.Join(card.Lines(), "\n"))
		if !card.Clock.Due.Equal(asked) || !strings.Contains(card.Clock.CardLine(card.At), "first pass in about 9 min · due 3:20 pm") {
			t.Fatalf("the phone's card reads %q", card.Clock.CardLine(card.At))
		}

		// each tap moves the laptop's run, whose event names her and whose next request counts to it
		extended := asked.Add(15 * time.Minute)
		connected()
		if clock := phone.tap(t, run, sidecar.HarnessDeadlineChange{Extend: 15 * time.Minute}); !clock.Due.Equal(extended) || clock.Source != sidecar.HarnessDeadlinePerson {
			t.Fatalf("the phone's Extend answered %s (%s)", clock.Due, clock.Source)
		}
		agent.await(ctx, t, "the extended deadline's event", func(event *sidecar.HarnessEvent) bool {
			return dueDeadlineEvent(event, extended, sidecar.HarnessDeadlinePerson)
		})
		if now := dueText(script.sent(t, wait)); now != sent {
			t.Fatal("the change reached a request already sent")
		}
		requested := agent.deadline(t).Requested
		stack.clock.advanceTo(t, requested.Add(4*time.Minute))
		again := script.turn(t, "", dueCall(t, "look-again", "read", map[string]string{"path": dueLoginPath}))
		wait.stall.Release()
		dueWantMeter(t, script.request(ctx, t, again), "4 of 35 min · first pass 0 of 3 · about 9 min for it")
		if card := agent.card(t); !strings.Contains(card.Clock.CardLine(card.At), "due 3:35 pm") {
			t.Fatalf("after the phone's Extend the laptop's card reads %q", card.Clock.CardLine(card.At))
		}
		later := requested.Truncate(time.Minute).Add(45 * time.Minute)
		connected()
		if clock := phone.tap(t, run, sidecar.HarnessDeadlineChange{Due: later}); !clock.Due.Equal(later) {
			t.Fatalf("the phone's Change answered %s", clock.Due)
		}
		stack.clock.advanceTo(t, requested.Add(6*time.Minute))
		last := script.turn(t, "", dueWrite(t, "never", dueNotePath, dueNoteText))
		again.stall.Release()
		dueWantMeter(t, script.request(ctx, t, last), "6 of 45 min · first pass 0 of 3 · about 9 min for it")
		connected()
		if clock := phone.tap(t, run, sidecar.HarnessDeadlineChange{Stop: true}); !clock.Stopped {
			t.Fatal("the phone's Stop now left the run open")
		}
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		last.stall.Release()
		agent.await(ctx, t, "the stopped run's end", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentSettled })
		agent.workspaceHolds(t, dueNotePath, "# Changes\n")

		view := stack.recorded(ctx, t, stack.laptopRecord, phone.record, agent.agent)
		dueWantBounds(t, view, stack.laptop.Sidecar().Identity().SidecarId, dueBound{Due: asked, Source: sidecar.HarnessDeadlinePerson},
			dueBound{Due: extended, Source: sidecar.HarnessDeadlinePerson}, dueBound{Due: later, Source: sidecar.HarnessDeadlinePerson},
			dueBound{Due: later, Source: sidecar.HarnessDeadlinePerson, Stopped: true})
		stack.says(t, due26Laptop, due26RunView, word)
		stack.says(t, due26Laptop, dueCardView, "due 3:35 pm")
		// the phone came to the run after the request, and shows each change of its clock. It asks the laptop for the
		// run's events every half second, which may be longer than all her taps took.
		tapped := time.Since(opened)
		for _, change := range []dueBound{{Due: extended}, {Due: later}, {Due: later, Stopped: true}} {
			shown.await(ctx, t, fmt.Sprintf("the phone's own view of the deadline %s, stopped %t", change.Due, change.Stopped), func(event *sidecar.HarnessEvent) bool {
				var reading sidecar.HarnessDeadline
				return dueDeadlineEvent(event, change.Due, sidecar.HarnessDeadlinePerson) && event.Decode("deadline", &reading) && reading.Stopped == change.Stopped
			})
		}
		t.Logf("the run ended %s after the phone opened it, and the phone had shown each change after %s", tapped, time.Since(opened))
		stack.says(t, thrClosePhone, dueCardView, "first pass in about 9 min · due 3:20 pm")
		due := func(at time.Time) string { return `"due":"` + at.Local().Format("2006-01-02T15:04") }
		stack.says(t, thrClosePhone, due26RunView, `"type":"`+string(sidecar.HarnessEventDeadline)+`"`, due(extended), due(later))
	})
}

// Waits until Dana's phone shows the laptop's run. While it dials the laptop again its reads are refused, and she taps
// nothing on a card that is not there.
func dueConnected(ctx context.Context, t testing.TB, phone *due6Phone, run *due6Run) {
	t.Helper()
	refused := 0
	awaitPassiveVaultT3(t, ctx, "the laptop's run on the phone", func(context.Context) (bool, error) {
		_, err := phone.view.RunCard(run.agentId)
		if errors.Is(err, sidecar.ErrHarnessRpcRefused) {
			refused++
			return false, nil
		}
		return err == nil, err
	})
	if refused != 0 {
		t.Logf("the phone read the run after %d refusals", refused)
	}
}

// Fails unless the workspace's file holds exactly text.
func (self *dueAgent) workspaceHolds(t testing.TB, path, text string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(self.workspace, path))
	if err != nil || string(data) != text {
		t.Fatalf("the workspace's %s reads %q: %v", path, data, err)
	}
}

// Sam's plan for his notes: one first-pass step, about this many minutes by the model's own guess.
func dueNotesPlan(minutes int) duePlan {
	return duePlan{
		Goal: "Sort the notes into folders", Ask: "Sort my notes into folders.", Done: "The index names a folder for each note.",
		FirstPass: []string{"sort"}, Deadline: "propose one", Estimate: minutes,
		Steps: []dueStep{{Id: "sort", Title: "Sort the notes", State: "doing", Pass: 1, Estimate: minutes, Makes: []string{dueIndexPath}}},
	}
}

// The notes' index, which the Harness itself can check.
const (
	dueIndexPath = "notes/index.json"
	dueIndexText = "{\"recipes\":[\"soup\"],\"travel\":[\"packing list\"]}\n"
)

// DUE-2. With no time named, the agent proposes twice its corrected estimate before it writes. Sam changes it and
// removes it, and a scheduled run no one attends gets the same within the cap.
func TestE2eUserDue2(t *testing.T) {
	withDueStack(t, "DUE-2", func(t testing.TB, ctx context.Context, stack *dueStack) {
		stack.clock.advanceTo(t, stack.at(10))
		agent, closeAgent := stack.openPhoneAgent(ctx, t, "sam-notes", dueMeasured, "read", "write", "work_plan")
		defer closeAgent()
		script := stack.script(dueMeasured)
		word := stack.privacy.word("Sam's request")
		plan := dueNotesPlan(12)
		plan.Goal += " " + word
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", plan))
		if err := agent.view.Prompt(agent.id, "Sort my notes into folders. "+word); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, first)
		asked := agent.deadline(t)
		if asked.Source != sidecar.HarnessDeadlineDefault || !asked.Due.Equal(asked.Requested.Add(time.Hour)) {
			t.Fatalf("before any estimate the run is due %s by %q", asked.Due.Local(), asked.Source)
		}

		// its 12 minutes corrected by a quarter, and twice that, both on the card before any write
		planned := script.turn(t, "", dueCall(t, "planned", "read", map[string]string{"path": dueNotePath}))
		first.stall.Release()
		script.request(ctx, t, planned)
		look := script.turn(t, "", dueCall(t, "look", "read", map[string]string{"path": dueNotePath}))
		planned.stall.Release()
		dueWantMeter(t, script.request(ctx, t, look), "0 of 30 min · first pass 0 of 1 · about 15 min for it")
		proposed := asked.Requested.Add(30 * time.Minute)
		card := agent.card(t)
		if line := card.Clock.CardLine(card.At); !card.Clock.Due.Equal(proposed) || !strings.Contains(line, "first pass in about 15 min · due 3:40 pm") {
			t.Fatalf("the card shows %q", line)
		}
		if card.Clock.Source != sidecar.HarnessDeadlineProposal || card.Estimate != 12 || card.Clock.EstimateMinutes != 15 {
			t.Fatalf("the card marks %d of %d min as set by %q", card.Clock.EstimateMinutes, card.Estimate, card.Clock.Source)
		}
		agent.await(ctx, t, "the proposal's event", func(event *sidecar.HarnessEvent) bool {
			return dueDeadlineEvent(event, proposed, sidecar.HarnessDeadlineProposal)
		})
		if _, err := os.Stat(filepath.Join(agent.workspace, dueIndexPath)); !os.IsNotExist(err) {
			t.Fatalf("a write ran before the proposal showed: %v", err)
		}

		// he gives it until 4:30, and the next meter line counts toward that
		chosen := asked.Requested.Truncate(time.Minute).Add(80 * time.Minute)
		if changed := agent.change(t, map[string]any{"due": chosen}); !changed.Due.Equal(chosen) || changed.Source != sidecar.HarnessDeadlinePerson ||
			changed.Due.Local().Format("3:04 pm") != "4:30 pm" {
			t.Fatalf("Change moved the deadline to %s (%s)", changed.Due.Local(), changed.Source)
		}
		// half a minute past the fifth: the time used alone counts from the run's start, a moment after the request
		stack.clock.advanceTo(t, asked.Requested.Add(5*time.Minute+30*time.Second))
		again := script.turn(t, "", dueCall(t, "again", "read", map[string]string{"path": dueNotePath}))
		look.stall.Release()
		dueWantMeter(t, script.request(ctx, t, again), "5 of 80 min · first pass 0 of 1 · about 15 min for it")

		// he removes it on purpose: no deadline on the card, the time used alone on the meter
		if changed := agent.change(t, map[string]any{"remove": true}); !changed.Due.IsZero() || changed.Source != sidecar.HarnessDeadlineNone {
			t.Fatalf("Remove left the run due %s (%s)", changed.Due.Local(), changed.Source)
		}
		card = agent.card(t)
		if line := card.Clock.CardLine(card.At); !strings.HasSuffix(line, "No deadline") {
			t.Fatalf("with no deadline the card shows %q", line)
		}
		last := script.turn(t, "I sorted nothing yet.")
		again.stall.Release()
		alone := script.request(ctx, t, last)
		dueWantMeter(t, alone, "5 min")
		if line := dueMeter(t, alone); strings.Contains(line, "first pass") {
			t.Fatalf("with no deadline the meter still counts: %q", line)
		}
		if changed := agent.change(t, map[string]any{"stop": true}); !changed.Stopped {
			t.Fatal("Stop now left the run open")
		}
		last.stall.Release()
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		view := stack.recorded(ctx, t, stack.phoneRecord, stack.laptopRecord, agent.agent)
		dueWantBounds(t, view, stack.phone.Core().Identity().SidecarId, dueBound{Due: asked.Due, Source: sidecar.HarnessDeadlineDefault},
			dueBound{Due: proposed, Source: sidecar.HarnessDeadlineProposal}, dueBound{Due: chosen, Source: sidecar.HarnessDeadlinePerson},
			dueBound{Source: sidecar.HarnessDeadlineNone}, dueBound{Source: sidecar.HarnessDeadlinePerson, Stopped: true})

		// at night, with no one attending: twice the corrected estimate, and never past the cap
		night, closeNight := stack.openNight(ctx, t)
		defer closeNight()
		night.run(ctx, t, "nightly-notes", dueMeasured, 12, 30*time.Minute)
		night.run(ctx, t, "nightly-archive", dueMeasured, 144, 4*time.Hour)
		stack.says(t, due26Phone, due26RunView, word)
		stack.says(t, due26Phone, dueCardView, "first pass in about 15 min · due 3:40 pm", "No deadline")
	})
}

// DUE-2, also. A lower cap in Settings › Agents holds the next unattended run, and a model in a weak harness
// proposes the same way.
func TestE2eUserDue2Cap(t *testing.T) {
	withDueStack(t, "DUE-2", func(t testing.TB, ctx context.Context, stack *dueStack) {
		lowered := dueChangeDefaults(t, stack.phone, func(defaults *sidecar.HarnessDeadlineDefaults) { defaults.ProposalCapMinutes = 60 })
		awaitPassiveVaultT3(t, ctx, "the lower cap on Sam's laptop", func(ctx context.Context) (bool, error) {
			current, err := stack.laptop.Sidecar().HarnessInstructions(ctx)
			return err == nil && current.Deadline != nil && *current.Deadline == lowered, nil
		})
		night, closeNight := stack.openNight(ctx, t)
		defer closeNight()
		night.run(ctx, t, "nightly-archive", dueMeasured, 144, time.Hour)
		night.run(ctx, t, "nightly-weak", dueWeak, 12, 24*time.Minute)

		// attended, the weak model's proposal is marked as its own too
		agent, closeAgent := stack.openPhoneAgent(ctx, t, "sam-weak", dueWeak, "read", "write", "work_plan")
		defer closeAgent()
		script := stack.script(dueWeak)
		word := stack.privacy.word("Sam's request")
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", dueNotesPlan(12)))
		if err := agent.view.Prompt(agent.id, "Sort my notes into folders. "+word); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, first)
		look := script.turn(t, "", dueCall(t, "look", "read", map[string]string{"path": dueNotePath}))
		first.stall.Release()
		script.request(ctx, t, look)
		last := script.turn(t, "I sorted nothing yet.")
		look.stall.Release()
		dueWantMeter(t, script.request(ctx, t, last), "0 of 24 min · first pass 0 of 1 · about 12 min for it")
		if reading := agent.deadline(t); reading.Source != sidecar.HarnessDeadlineProposal || !reading.Due.Equal(reading.Requested.Add(24*time.Minute)) {
			t.Fatalf("the weak model's run is due %s by %q", reading.Due.Local(), reading.Source)
		}
		if changed := agent.change(t, map[string]any{"stop": true}); !changed.Stopped {
			t.Fatal("Stop now left the run open")
		}
		last.stall.Release()
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		stack.says(t, due26Phone, due26RunView, word)
	})
}

// DUE-3's plan: the fix, its test and its note first, then a refactor of auth/ and new docs.
func dueOrderPlan(deadline string) duePlan {
	plan := dueLoginPlan(deadline)
	numbers := map[string]string{}
	plan.FirstPass, plan.Steps = nil, slices.Clone(plan.Steps)
	for i, step := range plan.Steps {
		numbers[step.Id] = strconv.Itoa(i + 1)
		plan.Steps[i].Id = numbers[step.Id]
		plan.Steps[i].After = nil
		for _, id := range step.After {
			plan.Steps[i].After = append(plan.Steps[i].After, numbers[id])
		}
		if step.Pass == 1 {
			plan.FirstPass = append(plan.FirstPass, numbers[step.Id])
		}
	}
	return plan
}

// Whether event tells that this agent's wait for a free core started.
func dueCoreWait(event *sidecar.HarnessEvent, agentId string) bool {
	wait := event.Wait()
	return wait != nil && event.Agent == agentId && wait.Phase == sidecar.HarnessWaitPhaseStart && wait.On == "a free agent slot"
}

// The child of this name, from the event that its parent launched it.
func (self *dueAgent) child(ctx context.Context, t testing.TB, name string) string {
	t.Helper()
	child := ""
	self.await(ctx, t, "the launch of "+name, func(event *sidecar.HarnessEvent) bool {
		var called string
		return event.Type == sidecar.HarnessEventAgentSpawned && event.Decode("name", &called) && called == name && event.Decode("child", &child)
	})
	return child
}

// DUE-3. No later step takes the first pass's place. One beside it runs only in the room the first pass leaves.
func TestE2eUserDue3(t *testing.T) {
	options := closeDueCase(t, "DUE-3", &dueOptions{Harness: func(settings *sidecar.HarnessSettings) {
		// the agent and one child fill the laptop, so a third must wait for room
		settings.AgentConcurrentCount = 2
		// its cores are otherwise idle, and an answer here comes as fast as the test gives it: DUE-30 holds the engine's own
		// speed to its limit
		settings.SetHostMeterForTest(dueIdleHost{})
		settings.Hosts.EngineSlowdown = 1000
	}})
	executable := dueTerminal(t)
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		desktop, closeDesktop := stack.desktop(ctx, t, executable)
		defer closeDesktop()
		// an agent's own children have their results reviewed unless Dana turns that off (§49.10), and IREV's cases cover it
		desktop.terminal(ctx, t, "Turn off independent review for unattended runs?", "y", "harness", "reviewer", "none", "--default")
		stack.clock.advanceTo(t, stack.start)
		desktop.usedBefore(ctx, t, dueMeasured, dueHelper)
		const name = "dana-order"
		agent, closeAgent := desktop.openAgent(ctx, t, name, dueWorker, "read", "write", "work_plan", "agent_launch")
		defer closeAgent()
		script := stack.script(dueWorker)
		word := stack.privacy.word("Dana's request")
		plan := dueOrderPlan("3:40 pm")
		plan.Goal += " " + word
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", plan))
		if err := agent.view.Prompt(agent.id, "Fix the login bug in 40 minutes. "+word); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, first)

		// while step 1 runs, step 4 can't be set to doing, and a read beside the refusal still runs
		early := script.turn(t, "", dueCall(t, "early", "work_plan", plan.with(map[string]string{"4": "doing"})),
			dueCall(t, "look", "read", map[string]string{"path": dueLoginPath}))
		first.stall.Release()
		script.request(ctx, t, early)
		shown := desktop.terminal(ctx, t, "", "", "harness", "deadline", name)
		if !strings.Contains(shown, "First pass\nFix the comparison · about 3 min\nTest an empty password · about 3 min\nNote the fix · about 3 min\n") ||
			!strings.Contains(shown, "Later\nRefactor the auth package · about 4 min\nDocument signing in · about 3 min\n") {
			t.Fatalf("the plan view shows:\n%s", shown)
		}
		launch := script.turn(t, "", dueCall(t, "docs", "agent_launch", map[string]any{"name": "docs", "model": dueMeasured,
			"instructions": "Document signing in.", "tools": []string{"work_plan", "write"}, "paths": []string{"docs"}, "workspace": "shared"}),
			dueCall(t, "refactor", "agent_launch", map[string]any{"name": "refactor", "model": dueHelper,
				"instructions": "Refactor the auth package.", "tools": []string{"work_plan", "write"}, "paths": []string{"auth"}, "workspace": "shared"}))
		early.stall.Release()
		answered := script.request(ctx, t, launch)
		const open = "finish the first pass first: steps 1, 2 and 3 are open"
		if refused := dueAnswer(t, answered, "early"); !strings.Contains(refused, open) {
			t.Fatalf("step 4 beside the open first pass answered %q", refused)
		}
		if read := dueAnswer(t, answered, "look"); !strings.Contains(read, "password != want") {
			t.Fatalf("a read beside a refusal answered %q", read)
		}
		if step := agent.steps(t)["4"]; step.State != sidecar.AgentWorkTodo || !step.Later {
			t.Fatalf("the refused step 4 stands as %+v", step)
		}

		// step 5's child runs beside pass 1, and step 4's is refused for the files it shares with step 1
		docs := stack.script(dueMeasured)
		docsPlan := duePlan{Goal: "Document signing in", Done: "The page tells how to sign in.", FirstPass: []string{"page"}, Deadline: "with the run", Estimate: 3,
			Steps: []dueStep{{Id: "page", Title: "Write the page", State: "doing", Pass: 1, Estimate: 3, Makes: []string{dueDocsPath}}}}
		docsFirst := docs.turn(t, "", dueCall(t, "docs-plan", "work_plan", docsPlan))
		fix := script.begun(t, "The empty password first.", dueCall(t, "check", "agent_launch", map[string]any{"name": "check", "model": dueHelper,
			"instructions": "Tell which password cases the login test misses.", "tools": []string{"read"}, "paths": []string{dueTestPath}}))
		launch.stall.Release()
		docs.request(ctx, t, docsFirst)
		answered = script.request(ctx, t, fix)
		if launched := dueAnswer(t, answered, "docs"); !strings.Contains(launched, `"launched"`) {
			t.Fatalf("step 5's child answered %q", launched)
		}
		if refused := dueAnswer(t, answered, "refactor"); !strings.Contains(refused, open) {
			t.Fatalf("step 4's child answered %q", refused)
		}
		docsChild := agent.child(ctx, t, "docs")

		// a pass-1 child now waits for a core: step 5's child gives its own up at the end of its answer and waits behind it
		helper := stack.script(dueHelper)
		look := helper.turn(t, "", dueCall(t, "helper-look", "read", map[string]string{"path": dueLoginPath}))
		done := plan.with(map[string]string{"1": "done", "2": "doing"})
		write := script.begun(t, "Now the comparison.", dueWrite(t, "fix", dueLoginPath, dueLoginFixed), dueCall(t, "fixed", "work_plan", done))
		fix.stall.Release()
		if launched := dueAnswer(t, script.request(ctx, t, write), "check"); !strings.Contains(launched, `"launched"`) {
			t.Fatalf("the first pass's own child answered %q", launched)
		}
		checkChild := agent.child(ctx, t, "check")
		agent.await(ctx, t, "the pass-1 child's wait for a core", func(event *sidecar.HarnessEvent) bool { return dueCoreWait(event, checkChild) })
		if look.taken() {
			t.Fatal("a third agent runs on two cores")
		}
		docsWrite := docs.turn(t, "", dueWrite(t, "docs-write", dueDocsPath, dueDocsText),
			dueCall(t, "docs-done", "work_plan", docsPlan.with(map[string]string{"page": "done"})))
		docsFirst.stall.Release()
		helper.request(ctx, t, look)
		agent.await(ctx, t, "step 5's child waiting", func(event *sidecar.HarnessEvent) bool { return dueCoreWait(event, docsChild) })
		found := helper.turn(t, "It misses the empty password.")
		look.stall.Release()
		helper.request(ctx, t, found)
		if docsWrite.taken() {
			t.Fatal("step 5's child ran in the first pass's place")
		}
		found.stall.Release()
		docs.request(ctx, t, docsWrite)
		docsLast := docs.turn(t, "The page is written.")
		docsWrite.stall.Release()
		docs.request(ctx, t, docsLast)
		docsLast.stall.Release()
		agent.await(ctx, t, "the end of step 5's child", func(event *sidecar.HarnessEvent) bool {
			return event.Type == sidecar.HarnessEventAgentSettled && event.Agent == docsChild
		})
		agent.workspaceHolds(t, dueDocsPath, dueDocsText)

		// once the first pass is done and checked, step 4 starts
		done = done.with(map[string]string{"2": "done", "3": "done", "5": "done"})
		rest := script.turn(t, "", dueWrite(t, "test", dueTestPath, dueTestText), dueWrite(t, "note", dueNotePath, dueNoteText),
			dueCall(t, "tested", "work_plan", done))
		write.stall.Release()
		script.request(ctx, t, rest)
		report := script.turn(t, "The right password signs in again.")
		rest.stall.Release()
		script.request(ctx, t, report)
		if _, err := os.Stat(filepath.Join(agent.workspace, dueSessionPath)); !os.IsNotExist(err) {
			t.Fatalf("something of step 4 ran before the first pass was checked: %v", err)
		}
		begin := script.turn(t, "", dueCall(t, "begin", "work_plan", done.with(map[string]string{"4": "doing"})))
		report.stall.Release()
		if asked := dueTail(script.request(ctx, t, begin)); !strings.Contains(asked, "Refactor the auth package") {
			t.Fatalf("after the first pass the agent was asked:\n%s", asked)
		}
		if clock := agent.deadline(t); clock.FirstReady.IsZero() || clock.FirstChecked != 3 {
			t.Fatalf("step 4 was offered with %d of 3 steps checked", clock.FirstChecked)
		}
		refactor := script.turn(t, "", dueWrite(t, "session", dueSessionPath, dueSessionText),
			dueCall(t, "refactored", "work_plan", done.with(map[string]string{"4": "done"})))
		begin.stall.Release()
		answered = script.request(ctx, t, refactor)
		if step := agent.steps(t)["4"]; step.State != sidecar.AgentWorkDoing {
			t.Fatalf("step 4 did not start: %s, %q", step.State, dueAnswer(t, answered, "begin"))
		}
		last := script.turn(t, "The auth package is shorter.")
		refactor.stall.Release()
		script.request(ctx, t, last)
		last.stall.Release()
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		agent.workspaceHolds(t, dueSessionPath, dueSessionText)
		view := stack.recorded(ctx, t, stack.laptopRecord, stack.phoneRecord, agent.agent)
		dueWantPasses(t, view, stack.laptop.Sidecar().Identity().SidecarId, "delivered", "kept")
		stack.says(t, due26Laptop, due26RunView, word)
	})
}

// DUE-3, also. A weak model keeps its own order until the first pass is past due, unless the bench turned the refusal
// on for it, and a plan that marks no pass is all first pass.
func TestE2eUserDue3Weak(t *testing.T) {
	withDueStack(t, "DUE-3", func(t testing.TB, ctx context.Context, stack *dueStack) {
		stack.clock.advanceTo(t, stack.start)
		plan := dueOrderPlan("in 40 minutes")
		word := stack.privacy.word("Dana's request")

		// opens an agent whose first answer is plan and whose next one asks for changed
		begin := func(name, model string, plan, changed duePlan) (*dueAgent, func(), *dueScript, *dueTurn) {
			agent, closeAgent := stack.openPhoneAgent(ctx, t, name, model, "read", "write", "work_plan")
			script := stack.script(model)
			first := script.turn(t, "", dueCall(t, name+"-plan", "work_plan", plan))
			if err := agent.view.Prompt(agent.id, "Fix the login bug in 40 minutes. "+word); err != nil {
				t.Fatal(err)
			}
			script.request(ctx, t, first)
			next := script.turn(t, "", dueCall(t, name+"-next", "work_plan", changed))
			first.stall.Release()
			script.request(ctx, t, next)
			return agent, closeAgent, script, next
		}
		// ends a run in Dana's hands, its last answer already asked for
		stop := func(agent *dueAgent, last *dueTurn) {
			if stopped := agent.change(t, map[string]any{"stop": true}); !stopped.Stopped {
				t.Fatal("Stop now left the run open")
			}
			last.stall.Release()
			if err := agent.agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
		}

		started := plan.with(map[string]string{"4": "doing"})
		agent, closeAgent, script, next := begin("weak-order", dueWeak, plan, started)
		late := script.turn(t, "", dueCall(t, "late", "work_plan", started.with(map[string]string{"5": "doing"})))
		next.stall.Release()
		script.request(ctx, t, late)
		if steps := agent.steps(t); steps["4"].State != sidecar.AgentWorkDoing || steps["1"].State != sidecar.AgentWorkDoing {
			t.Fatalf("the weak model's own order stands as %+v", steps)
		}
		// its nine minutes for the first pass have passed, with the pass still open
		stack.clock.advanceTo(t, agent.deadline(t).Requested.Add(12*time.Minute))
		rest := script.turn(t, "", dueWrite(t, "weak-fix", dueLoginPath, dueLoginFixed), dueWrite(t, "weak-test", dueTestPath, dueTestText),
			dueWrite(t, "weak-note", dueNotePath, dueNoteText),
			dueCall(t, "weak-done", "work_plan", started.with(map[string]string{"1": "done", "2": "done", "3": "done"})))
		late.stall.Release()
		answered := script.request(ctx, t, rest)
		if refused := dueAnswer(t, answered, "late"); !strings.Contains(refused, "the first pass is due: deliver it before later work") {
			t.Fatalf("a later step past the first pass's time answered %q", refused)
		}
		if steps := agent.steps(t); steps["5"].State != sidecar.AgentWorkTodo || steps["4"].State != sidecar.AgentWorkDoing {
			t.Fatalf("past the first pass's time the plan stands as %+v", steps)
		}
		report := script.turn(t, "The right password signs in again.")
		rest.stall.Release()
		script.request(ctx, t, report)
		after := script.turn(t, "", dueCall(t, "after", "work_plan",
			started.with(map[string]string{"1": "done", "2": "done", "3": "done", "5": "doing"})))
		report.stall.Release()
		script.request(ctx, t, after)
		last := script.turn(t, "I will go on after your word.")
		after.stall.Release()
		script.request(ctx, t, last)
		if clock := agent.deadline(t); clock.FirstReady.IsZero() || agent.steps(t)["5"].State != sidecar.AgentWorkDoing {
			t.Fatal("a later step stays refused after the first pass was delivered")
		}
		stop(agent, last)
		view := stack.recorded(ctx, t, stack.phoneRecord, stack.laptopRecord, agent.agent)
		// the later item she stopped is told of beside the first pass, never as part of it
		results := dueWantPasses(t, view, stack.phone.Core().Identity().SidecarId, "delivered", "tried, not kept")
		if stopped := results[1]; stopped.Checks != "failed" || stopped.Detail != "The item stopped before the checks could finish." {
			t.Fatalf("the later item open at the stop came to %+v", stopped)
		}
		closeAgent()

		agent, closeAgent, script, next = begin("stern-order", dueWeakStern, plan, started)
		last = script.turn(t, "I will finish the first pass.")
		next.stall.Release()
		answered = script.request(ctx, t, last)
		if refused := dueAnswer(t, answered, "stern-order-next"); !strings.Contains(refused, "finish the first pass first: steps 1, 2 and 3 are open") {
			t.Fatalf("with the refusal on for a weak model step 4 answered %q", refused)
		}
		if step := agent.steps(t)["4"]; step.State != sidecar.AgentWorkTodo {
			t.Fatalf("the refused step 4 stands as %+v", step)
		}
		stop(agent, last)
		closeAgent()

		unmarked := plan
		unmarked.Later, unmarked.FirstPass, unmarked.Steps = nil, []string{"1", "2", "3", "4", "5"}, slices.Clone(plan.Steps)
		for i := range unmarked.Steps {
			unmarked.Steps[i].Pass = nil
		}
		agent, closeAgent, script, next = begin("unmarked-order", dueWorker, unmarked, unmarked.with(map[string]string{"4": "doing"}))
		last = script.turn(t, "I will go on after your word.")
		next.stall.Release()
		script.request(ctx, t, last)
		steps := agent.steps(t)
		for id, step := range steps {
			if step.Later {
				t.Fatalf("step %s of a plan with no pass counts as later", id)
			}
		}
		if clock := agent.deadline(t); len(steps) != 5 || clock.FirstCount != 5 || clock.LaterCount != 0 || steps["4"].State != sidecar.AgentWorkDoing {
			t.Fatalf("a plan with no pass has %d of %d steps in its first pass and step 4 %s", clock.FirstCount, len(steps), steps["4"].State)
		}
		stop(agent, last)
		closeAgent()
		stack.says(t, due26Phone, due26RunView, word)
	})
}

// DUE-3, also. A weak model's later step, taken before its first pass, runs only in idle capacity: another first pass that
// waits for room gets the core once the answer under way ends. A step of its own first pass gives its core to nobody.
func TestE2eUserDue3Idle(t *testing.T) {
	options := closeDueCase(t, "DUE-3", &dueOptions{Harness: func(settings *sidecar.HarnessSettings) {
		// one agent fills the laptop, whose cores and engine are otherwise idle, as in DUE-3
		settings.AgentConcurrentCount = 1
		settings.SetHostMeterForTest(dueIdleHost{})
		settings.Hosts.EngineSlowdown = 1000
	}})
	executable := dueTerminal(t)
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		desktop, closeDesktop := stack.desktop(ctx, t, executable)
		defer closeDesktop()
		stack.clock.advanceTo(t, stack.start)
		desktop.usedBefore(ctx, t, dueWeak, dueWorker)
		weak, closeWeak := desktop.openAgent(ctx, t, "weak-idle", dueWeak, "read", "write", "work_plan")
		defer closeWeak()
		other, closeOther := desktop.openAgent(ctx, t, "dana-other", dueWorker, "read")
		defer closeOther()
		script, answers := stack.script(dueWeak), stack.script(dueWorker)

		// Dana asks the other agent while the one core is taken, and its first pass waits
		waits := func(agent *dueAgent, count int) {
			t.Helper()
			agent.await(ctx, t, "an agent's wait for the core", func(event *sidecar.HarnessEvent) bool {
				if dueCoreWait(event, agent.id) {
					count--
				}
				return count == 0
			})
		}
		asks := func(count int) *dueTurn {
			t.Helper()
			answer := answers.turn(t, "Hello, Dana.")
			if err := other.view.Prompt(other.id, "Say hello."); err != nil {
				t.Fatal(err)
			}
			waits(other, count)
			if answer.taken() {
				t.Fatal("two agents run on one core")
			}
			return answer
		}

		// the weak model takes step 4 first and its first pass is still to start
		plan := dueOrderPlan("in 40 minutes").with(map[string]string{"1": "todo", "4": "doing"})
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", plan))
		word := stack.privacy.word("Dana's request")
		if err := weak.view.Prompt(weak.id, "Fix the login bug in 40 minutes. "+word); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, first)
		session := script.turn(t, "", dueWrite(t, "session", dueSessionPath, dueSessionText))
		first.stall.Release()
		script.request(ctx, t, session)
		if steps := weak.steps(t); steps["4"].State != sidecar.AgentWorkDoing || steps["1"].State != sidecar.AgentWorkTodo {
			t.Fatalf("the weak model's own order stands as %+v", steps)
		}
		answer := asks(1)
		done := plan.with(map[string]string{"4": "done", "1": "doing"})
		begin := script.turn(t, "", dueCall(t, "begin", "work_plan", done))
		session.stall.Release()
		answers.request(ctx, t, answer)
		waits(weak, 1)
		if begin.taken() {
			t.Fatal("step 4 ran in another first pass's place")
		}
		answer.stall.Release()
		script.request(ctx, t, begin)
		weak.workspaceHolds(t, dueSessionPath, dueSessionText)

		// now its own first pass is under way, and Dana's next question waits for all of it
		done = done.with(map[string]string{"1": "done", "2": "done", "3": "done"})
		fix := script.turn(t, "", dueWrite(t, "fix", dueLoginPath, dueLoginFixed))
		begin.stall.Release()
		script.request(ctx, t, fix)
		answer = asks(2)
		rest := script.turn(t, "", dueWrite(t, "test", dueTestPath, dueTestText), dueWrite(t, "note", dueNotePath, dueNoteText),
			dueCall(t, "rest", "work_plan", done))
		fix.stall.Release()
		script.request(ctx, t, rest)
		if answer.taken() {
			t.Fatal("a first pass under way gave its core to another")
		}
		report := script.turn(t, "The right password signs in again.")
		rest.stall.Release()
		answers.request(ctx, t, answer)
		waits(weak, 2)
		if clock := weak.deadline(t); clock.FirstReady.IsZero() || report.taken() {
			t.Fatalf("the core went to the other agent with %d of %d first-pass steps checked", clock.FirstChecked, clock.FirstCount)
		}
		answer.stall.Release()
		script.request(ctx, t, report)

		// what is left of its later work then runs, in capacity that is idle again
		docs := script.turn(t, "", dueWrite(t, "docs", dueDocsPath, dueDocsText), dueCall(t, "documented", "work_plan", done.with(map[string]string{"5": "done"})))
		report.stall.Release()
		if asked := dueTail(script.request(ctx, t, docs)); !strings.Contains(asked, "Document signing in") {
			t.Fatalf("after the first pass the agent was asked:\n%s", asked)
		}
		last := script.turn(t, "The page is written.")
		docs.stall.Release()
		script.request(ctx, t, last)
		last.stall.Release()
		for _, agent := range []*dueAgent{weak, other} {
			if err := agent.agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
		}
		weak.workspaceHolds(t, dueDocsPath, dueDocsText)
		view := stack.recorded(ctx, t, stack.laptopRecord, stack.phoneRecord, weak.agent)
		dueWantPasses(t, view, stack.laptop.Sidecar().Identity().SidecarId, "delivered", "kept")
		stack.says(t, due26Laptop, due26RunView, word)
	})
}

// DUE-4's plan: DUE-3's, its first pass estimated to end just after 3:14.
func dueDeliveryPlan(goal string) duePlan {
	plan := dueOrderPlan("3:40 pm")
	plan.Goal, plan.Estimate = goal, 15
	for i := range plan.FirstPass {
		plan.Steps[i].Estimate = 5
	}
	return plan
}

// Waits for the run's one first_pass event and returns its result.
func (self *dueAgent) firstPass(ctx context.Context, t testing.TB) sidecar.HarnessPassResult {
	t.Helper()
	var result sidecar.HarnessPassResult
	event, _ := self.await(ctx, t, "the first pass", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventFirstPass })
	var stage string
	if !event.Decode("first_pass", &result) || !event.Decode("stage", &stage) || stage != "delivered" || result.Stage != "delivered" || result.Index != 0 {
		t.Fatalf("first_pass says %q with %+v", stage, result)
	}
	return result
}

// How many of the run's first_pass events told of a whole first pass.
func (self *dueAgent) firstPasses(t testing.TB) int {
	t.Helper()
	received, _, err := self.events.read()
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range received {
		var stage string
		if event.Type == sidecar.HarnessEventFirstPass && event.Decode("stage", &stage) && stage == "delivered" {
			count++
		}
	}
	return count
}

// DUE-4. The first pass is delivered as soon as its checks pass, read by the mentor, told to her phone once, and only
// then does the first later item come. A first pass whose checks fail is none of these.
func TestE2eUserDue4(t *testing.T) {
	options := closeDueCase(t, "DUE-4", &dueOptions{Wake: true})
	executable := dueTerminal(t)
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		desktop, closeDesktop := stack.desktop(ctx, t, executable)
		defer closeDesktop()
		phone, closePhone := stack.sleepPhone(ctx, t)
		defer closePhone()
		const name = "dana-delivery"
		choice := &dueChoice{Name: name, Model: dueWorker, Mentor: dueMentor, Tools: []string{"read", "write", "work_plan"}}
		agent, closeAgent := desktop.openChoice(ctx, t, choice)
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
		script, mentor := stack.script(dueWorker), stack.script(dueMentor)
		word := stack.privacy.word("Dana's request")
		plan := dueDeliveryPlan("Fix the login bug " + word)
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", plan))
		if err := agent.view.Prompt(agent.id, "Fix the login bug in 40 minutes. "+word); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, first)
		done := plan.with(map[string]string{"1": "done", "2": "done", "3": "done"})
		last := script.turn(t, "", dueWrite(t, "fix", dueLoginPath, dueLoginFixed), dueWrite(t, "test", dueTestPath, dueTestText),
			dueWrite(t, "note", dueNotePath, dueNoteText), dueCall(t, "done", "work_plan", done))
		first.stall.Release()
		script.request(ctx, t, last)
		if len(agent.card(t).Results) != 0 {
			t.Fatal("the first pass was delivered before its last step ended")
		}

		// at 3:14 the last step ends and the checks pass: the mentor reads the checked state before anyone hears of it
		stack.clock.advanceTo(t, stack.at(14))
		opinion := "The fix compares the right way, and the empty password is covered. " + stack.privacy.word("the mentor's opinion")
		review := mentor.turn(t, opinion)
		report := script.turn(t, "The right password signs in again.")
		last.stall.Release()
		asked := mentor.request(ctx, t, review)
		if text := dueText(asked); !strings.Contains(text, "Review this first pass against the person's request.") || !strings.Contains(text, plan.Done) {
			t.Fatalf("the mentor was asked:\n%s", dueTail(asked))
		}
		if len(asked.Tools) != 0 {
			t.Fatalf("the mentor was given %d tools", len(asked.Tools))
		}
		if report.taken() || agent.firstPasses(t) != 0 || len(agent.card(t).Results) != 0 {
			t.Fatal("the first pass was shown before the mentor read it")
		}
		phone.wantNone(ctx, t)

		// what stood on the laptop's card at the moment the phone's vendor was asked to wake it
		harness, err := stack.laptop.Sidecar().Harness()
		if err != nil {
			t.Fatal(err)
		}
		atWake := make(chan *sidecar.HarnessRunCard, 1)
		phone.vendor.SetHook(func(ctx context.Context, _ *sidecartest.FakeWakeSubmission) {
			at, err := harness.RunCard(ctx, agent.agent.Id(), agent.agent.Run().Id())
			if err != nil {
				at = &sidecar.HarnessRunCard{}
			}
			select {
			case atWake <- at:
			default:
			}
		})
		review.stall.Release()
		script.request(ctx, t, report)
		result := agent.firstPass(ctx, t)
		due := agent.deadline(t).Due
		if result.Checks != "passed" || !result.Notice || result.Checkpoint == "" || !strings.Contains(result.Review, opinion) ||
			result.At.In(stack.start.Location()).Format("3:04 pm") != "3:14 pm" || !result.At.Before(due) {
			t.Fatalf("the first pass was delivered as %+v, due %s", result, due)
		}
		card := agent.card(t)
		if len(card.Results) != 1 || card.Results[0].Checkpoint != result.Checkpoint || card.Done != plan.Done || !slices.Equal(card.FirstPass, plan.FirstPass) ||
			card.Clock.LaterKept != 0 {
			t.Fatalf("the card shows %+v for %q", card.Results, card.Done)
		}
		if line := card.Clock.CardLine(card.At); !strings.HasPrefix(line, "First pass ready") {
			t.Fatalf("the card reads %q", line)
		}
		shown := desktop.terminal(ctx, t, "", "", "harness", "deadline", name)
		for _, want := range []string{"First pass ready", "First pass\nFix the comparison", "First pass · delivered at 3:14 pm · passed · " + result.Detail, "Review · ", opinion} {
			if !strings.Contains(shown, want) {
				t.Fatalf("the terminal shows no %q:\n%s", want, shown)
			}
		}

		// one content-free wake reaches the phone after the card, and the woken phone finds the result in her vault
		phone.awaitSummons(ctx, t)
		if at := <-atWake; len(at.Results) != 1 || at.Results[0].Checkpoint != result.Checkpoint {
			t.Fatalf("the phone was woken with %+v on the card", at.Results)
		}
		if now := stack.clock.Now(); !now.Before(due) {
			t.Fatalf("the phone was woken at %s, due %s", now, due)
		}
		if step := agent.steps(t)["4"]; step.State != sidecar.AgentWorkTodo {
			t.Fatalf("a later item is %s before the agent ended its turn", step.State)
		}
		phone.wake(ctx, t)
		writer := stack.laptop.Sidecar().Identity().SidecarId
		found := phone.read(ctx, t, agent)
		if results := dueWantPasses(t, found, writer, "delivered"); !results[0].At.Equal(result.At) || !strings.Contains(results[0].Review, opinion) {
			t.Fatalf("the woken phone reads %+v", results[0])
		}
		firstFiles := map[string]string{dueLoginPath: dueLoginFixed, dueTestPath: dueTestText, dueNotePath: dueNoteText}
		if checkpoints := dueRecordedCheckpoints(t, found, writer); len(checkpoints) != 1 {
			t.Fatalf("the first pass has %d checkpoints", len(checkpoints))
		} else {
			checkpoints[0].want(t, firstFiles)
		}

		// the agent ends its turn, and each later item comes as a follow-up on the last checked state
		kept := done.with(map[string]string{"4": "done"})
		refactor := script.turn(t, "", dueWrite(t, "session", dueSessionPath, dueSessionText), dueCall(t, "refactored", "work_plan", kept))
		report.stall.Release()
		if text := dueTail(script.request(ctx, t, refactor)); !strings.Contains(text, "Work on just this agreed later item.") || !strings.Contains(text, "Refactor the auth package") {
			t.Fatalf("after the first pass the agent was asked:\n%s", text)
		}
		shorter := script.turn(t, "The auth package is shorter.")
		refactor.stall.Release()
		script.request(ctx, t, shorter)
		docs := script.turn(t, "", dueWrite(t, "page", dueDocsPath, dueDocsText), dueCall(t, "written", "work_plan", kept.with(map[string]string{"5": "done"})))
		shorter.stall.Release()
		if text := dueTail(script.request(ctx, t, docs)); !strings.Contains(text, "Document signing in") {
			t.Fatalf("after the first later item the agent was asked:\n%s", text)
		}
		written := script.turn(t, "The page is written.")
		docs.stall.Release()
		script.request(ctx, t, written)
		written.stall.Release()
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		view := stack.recorded(ctx, t, stack.laptopRecord, stack.phoneRecord, agent.agent)
		results := dueWantPasses(t, view, writer, "delivered", "kept", "kept")
		for _, later := range results[1:] {
			if later.Review != "" || later.Notice || !later.At.After(result.At) {
				t.Fatalf("a later item came to %+v", later)
			}
		}
		checkpoints := dueRecordedCheckpoints(t, view, writer)
		if len(checkpoints) != 3 {
			t.Fatalf("the run has %d checkpoints, want the first pass and two later items", len(checkpoints))
		}
		firstFiles[dueSessionPath] = dueSessionText
		checkpoints[1].want(t, firstFiles)
		firstFiles[dueDocsPath] = dueDocsText
		checkpoints[2].want(t, firstFiles)
		if count := agent.firstPasses(t); count != 1 {
			t.Fatalf("the run sent %d first_pass events", count)
		}
		phone.wantSummons(ctx, t)

		stack.failedFirstPass(ctx, t, desktop, plan)
		phone.wantSummons(ctx, t)
		stack.says(t, due26Laptop, due26RunView, word)
		stack.says(t, due26Laptop, dueCardView, "First pass ready")
	})
}

// DUE-4's second run. Dana's editor saves one of its files half typed, which no write of the agent's own could leave
// (§31.9), so the checks on its first pass fail until she stops it.
func (self *dueStack) failedFirstPass(ctx context.Context, t testing.TB, desktop *dueDesktop, plan duePlan) {
	t.Helper()
	const broken = "auth/logout.go"
	agent, closeAgent := desktop.openChoice(ctx, t, &dueChoice{Name: "dana-unchecked", Model: dueWorker, Mentor: dueMentor, Tools: []string{"read", "write", "work_plan"}})
	defer closeAgent()
	script, mentor := self.script(dueWorker), self.script(dueMentor)
	plan.Deadline = "in 40 minutes"
	first := script.turn(t, "", dueCall(t, "second-plan", "work_plan", plan))
	if err := agent.view.Prompt(agent.id, "Fix the login bug in 40 minutes."); err != nil {
		t.Fatal(err)
	}
	script.request(ctx, t, first)
	done := plan.with(map[string]string{"1": "done", "2": "done", "3": "done"})
	write := script.turn(t, "", dueWrite(t, "second-fix", dueLoginPath, dueLoginFixed), dueWrite(t, "second-test", dueTestPath, dueTestText),
		dueWrite(t, "second-note", dueNotePath, dueNoteText), dueWrite(t, "second-logout", broken, "package auth\n\nfunc Logout() {}\n"))
	first.stall.Release()
	script.request(ctx, t, write)
	last := script.turn(t, "", dueCall(t, "second-done", "work_plan", done))
	write.stall.Release()
	script.request(ctx, t, last)
	if err := os.WriteFile(filepath.Join(agent.workspace, broken), []byte("package auth\n\nfunc Logout() {\n"), 0600); err != nil {
		t.Fatal(err)
	}
	early := script.turn(t, "", dueCall(t, "second-early", "work_plan", done.with(map[string]string{"4": "doing"})))
	last.stall.Release()
	script.request(ctx, t, early)
	report := script.turn(t, "The right password signs in again.")
	early.stall.Release()
	if refused := dueAnswer(t, script.request(ctx, t, report), "second-early"); !strings.Contains(refused, "finish the first pass first: the checks are open") {
		t.Fatalf("a later step beside failed checks answered %q", refused)
	}

	// the agent ends its turn: it is told what failed and stays on the first pass, and the mentor helps with that alone
	advice := mentor.turn(t, "Close the function's body.")
	repair := script.turn(t, "I will close it.")
	report.stall.Release()
	if text := dueTail(script.request(ctx, t, repair)); !strings.Contains(text, "Check failed. Repair the result before delivering it.") ||
		!strings.Contains(text, broken+":") || strings.Contains(text, "agreed later item") {
		t.Fatalf("after its checks failed the agent was asked:\n%s", text)
	}
	if text := dueText(mentor.request(ctx, t, advice)); strings.Contains(text, "Review this first pass against the person's request.") {
		t.Fatal("the mentor's delivery consult came for a first pass whose checks failed")
	}
	if stopped := agent.change(t, map[string]any{"stop": true}); !stopped.Stopped || !stopped.FirstReady.IsZero() {
		t.Fatalf("the unchecked run ended as %+v", stopped)
	}
	repair.stall.Release()
	advice.stall.Release()
	if err := agent.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	card := agent.card(t)
	if line := card.Clock.CardLine(card.At); len(card.Results) != 1 || card.Results[0].Stage != "partial" || agent.firstPasses(t) != 0 || strings.Contains(line, "First pass ready") {
		t.Fatalf("a first pass whose checks failed shows %q with %+v", line, card.Results)
	}
	for id, step := range agent.steps(t) {
		if step.Later && step.State != sidecar.AgentWorkTodo {
			t.Fatalf("later step %s is %s", id, step.State)
		}
	}
	view := self.recorded(ctx, t, self.laptopRecord, self.phoneRecord, agent.agent)
	// each step passes by itself, so Stop now leaves those files, and says that the whole never passed
	dueWantPartial(t, view, self.laptop.Sidecar().Identity().SidecarId, []string{"The checks of the whole first pass"},
		map[string]string{dueLoginPath: dueLoginFixed, dueTestPath: dueTestText, dueNotePath: dueNoteText})
}

// DUE-4, also. A mentor that never answers holds nothing up: the first pass is delivered on its checks alone and its
// card says so. With the notice off in Settings the card still shows and the phone sleeps on, until it is on again.
func TestE2eUserDue4Alone(t *testing.T) {
	options := closeDueCase(t, "DUE-4", &dueOptions{Wake: true})
	executable := dueTerminal(t)
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		desktop, closeDesktop := stack.desktop(ctx, t, executable)
		defer closeDesktop()
		phone, closePhone := stack.sleepPhone(ctx, t)
		defer closePhone()
		stack.clock.advanceTo(t, stack.start)
		script, mentor := stack.script(dueWorker), stack.script(dueMentor)
		word := stack.privacy.word("Dana's request")

		// runs the login fix to its delivery and end, and returns the result the card shows
		var runs []sidecar.HarnessAgent
		deliver := func(name string, late bool) sidecar.HarnessPassResult {
			choice := &dueChoice{Name: name, Model: dueWorker, Tools: []string{"read", "write", "work_plan"}}
			if late {
				choice.Mentor = dueMentor
			}
			agent, closeAgent := desktop.openChoice(ctx, t, choice)
			defer closeAgent()
			plan := dueDeliveryPlan("Fix the login bug")
			plan.Deadline, plan.Later, plan.Steps = "in 40 minutes", nil, plan.Steps[:3]
			first := script.turn(t, "", dueCall(t, name+"-plan", "work_plan", plan))
			if err := agent.view.Prompt(agent.id, "Fix the login bug in 40 minutes. "+word); err != nil {
				t.Fatal(err)
			}
			script.request(ctx, t, first)
			last := script.turn(t, "", dueWrite(t, name+"-fix", dueLoginPath, dueLoginFixed), dueWrite(t, name+"-test", dueTestPath, dueTestText),
				dueWrite(t, name+"-note", dueNotePath, dueNoteText),
				dueCall(t, name+"-done", "work_plan", plan.with(map[string]string{"1": "done", "2": "done", "3": "done"})))
			first.stall.Release()
			script.request(ctx, t, last)
			var missing *dueTurn
			if late {
				missing = mentor.fail(t, &sidecar.InferError{Code: sidecar.InferErrorEngineFailed, Message: "the call passed its time limit"})
			}
			report := script.turn(t, "The right password signs in again.")
			last.stall.Release()
			if late {
				mentor.request(ctx, t, missing)
				missing.stall.Release()
			}
			script.request(ctx, t, report)
			result := agent.firstPass(ctx, t)
			card := agent.card(t)
			if len(card.Results) != 1 || card.Results[0].Checkpoint != result.Checkpoint || !strings.HasPrefix(card.Clock.CardLine(card.At), "First pass ready") {
				t.Fatalf("the card shows %q with %+v", card.Clock.CardLine(card.At), card.Results)
			}
			shown := desktop.terminal(ctx, t, "", "", "harness", "deadline", name)
			if !strings.Contains(shown, "· passed · "+result.Detail) || strings.Contains(shown, "Review · The mentor review did not arrive.") != late {
				t.Fatalf("the terminal shows:\n%s", shown)
			}
			report.stall.Release()
			if err := agent.agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
			if count := agent.firstPasses(t); count != 1 {
				t.Fatalf("the run sent %d first_pass events", count)
			}
			runs = append(runs, agent.agent)
			return result
		}

		dueChangeDefaults(t, desktop.app, func(defaults *sidecar.HarnessDeadlineDefaults) { defaults.NotifyFirstPass = false })
		if result := deliver("dana-quiet", true); result.Notice || result.Checks != "passed" || result.Review != "The mentor review did not arrive." {
			t.Fatalf("with no mentor and no notice the first pass was delivered as %+v", result)
		}
		phone.wantNone(ctx, t)
		dueChangeDefaults(t, desktop.app, func(defaults *sidecar.HarnessDeadlineDefaults) { defaults.NotifyFirstPass = true })
		if result := deliver("dana-told", false); !result.Notice || result.Checks != "passed" || result.Review != "" {
			t.Fatalf("with the notice on again the first pass was delivered as %+v", result)
		}
		phone.awaitSummons(ctx, t)
		phone.wake(ctx, t)
		for _, run := range runs {
			dueWantPasses(t, stack.recorded(ctx, t, stack.laptopRecord, stack.phoneRecord, run), stack.laptop.Sidecar().Identity().SidecarId, "delivered")
		}
		stack.says(t, due26Laptop, due26RunView, word)
		stack.says(t, due26Laptop, dueCardView, "First pass ready")
	})
}

// DUE-4, also. A later item that changes the first pass's own work brings the mentor back for the final delivery, but
// only while the run's cap has a consult left.
func TestE2eUserDue4FinalReview(t *testing.T) {
	options := closeDueCase(t, "DUE-4", &dueOptions{Harness: func(settings *sidecar.HarnessSettings) { settings.MentorConsultCount = 2 }})
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		agent, closeAgent := stack.openPhoneChoice(ctx, t, &dueChoice{Name: "dana-final", Model: dueWorker, Mentor: dueMentor, Tools: []string{"read", "write", "work_plan"}})
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
		script, mentor := stack.script(dueWorker), stack.script(dueMentor)
		word := stack.privacy.word("Dana's request")
		plan := duePlan{Goal: "Fix the login bug", Done: "The right password signs in.", FirstPass: []string{"fix"}, Deadline: "in 40 minutes", Estimate: 9,
			Later: []dueLater{{Text: "Name the arguments", Why: "Easier to read.", Kind: "do"}, {Text: "Shorten the comment", Why: "Easier to read.", Kind: "do"}},
			Steps: []dueStep{
				{Id: "fix", Title: "Fix the comparison", State: "doing", Pass: 1, Estimate: 9, Makes: []string{dueLoginPath}},
				{Id: "names", Title: "Name the arguments", State: "todo", Pass: "later", Estimate: 3, Makes: []string{dueLoginPath}},
				{Id: "comment", Title: "Shorten the comment", State: "todo", Pass: "later", Estimate: 3, Makes: []string{dueLoginPath}},
			}}
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", plan))
		if err := agent.view.Prompt(agent.id, "Fix the login bug in 40 minutes. "+word); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, first)
		done := plan.with(map[string]string{"fix": "done"})
		fix := script.turn(t, "", dueWrite(t, "fix", dueLoginPath, dueLoginFixed), dueCall(t, "fixed", "work_plan", done))
		first.stall.Release()
		script.request(ctx, t, fix)
		const opinion, again = "The comparison is right.", "The new names read well."
		review := mentor.turn(t, opinion)
		report := script.turn(t, "The right password signs in again.")
		fix.stall.Release()
		mentor.request(ctx, t, review)
		review.stall.Release()
		script.request(ctx, t, report)

		// the first item rewrites the fix's own code: once its checks pass the mentor reads what the run delivers now
		named := strings.ReplaceAll(strings.ReplaceAll(dueLoginFixed, "password, want", "given, want"), "password == want", "given == want")
		names := script.turn(t, "", dueWrite(t, "names", dueLoginPath, named), dueCall(t, "named", "work_plan", done.with(map[string]string{"names": "done"})))
		report.stall.Release()
		script.request(ctx, t, names)
		renamed := script.turn(t, "The arguments have better names.")
		names.stall.Release()
		script.request(ctx, t, renamed)
		final := mentor.turn(t, again)
		short := strings.Replace(named, "Reports whether", "Whether", 1)
		comment := script.turn(t, "", dueWrite(t, "comment", dueLoginPath, short),
			dueCall(t, "shortened", "work_plan", done.with(map[string]string{"names": "done", "comment": "done"})))
		renamed.stall.Release()
		if text := dueText(mentor.request(ctx, t, final)); !strings.Contains(text, "A later item changed the first pass's own work.") {
			t.Fatal("the mentor was not told that the delivery changed")
		}
		if comment.taken() {
			t.Fatal("the next item came before the mentor read the changed delivery")
		}
		final.stall.Release()

		// the second item changes it once more, with no consult left
		script.request(ctx, t, comment)
		ended := script.turn(t, "The comment is shorter.")
		comment.stall.Release()
		script.request(ctx, t, ended)
		ended.stall.Release()
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		agent.workspaceHolds(t, dueLoginPath, short)
		view := stack.recorded(ctx, t, stack.phoneRecord, stack.laptopRecord, agent.agent)
		results := dueWantPasses(t, view, stack.phone.Core().Identity().SidecarId, "delivered", "kept", "kept")
		if !strings.Contains(results[0].Review, opinion) || !strings.Contains(results[1].Review, again) || results[2].Review != "" {
			t.Fatalf("the run's deliveries carry the reviews %q, %q and %q", results[0].Review, results[1].Review, results[2].Review)
		}
		stack.says(t, due26Phone, due26RunView, word)
	})
}

// DUE-5's plan on build1: the fix first, then three items the agent ranked, the refactor last.
func dueBuildPlan() duePlan {
	return duePlan{
		Goal: "Fix the login bug", Done: "The right password signs in and make test passes.", FirstPass: []string{"fix"}, Deadline: "in 40 minutes", Estimate: 6,
		Later: []dueLater{
			{Text: "Test an empty password", Why: "Nothing covers it.", Kind: "do"},
			{Text: "Document signing in", Why: "New people ask how it works.", Kind: "do"},
			{Text: "Refactor the auth package", Why: "Shorter code for the next change.", Kind: "do"},
		},
		Steps: []dueStep{
			{Id: "fix", Title: "Fix the comparison", State: "doing", Pass: 1, Estimate: 6, Makes: []string{dueBuildLogin}},
			{Id: "empty", Title: "Test an empty password", State: "todo", Pass: "later", Estimate: 2, Makes: []string{dueBuildEmpty}},
			{Id: "docs", Title: "Document signing in", State: "todo", Pass: "later", Estimate: 3, Makes: []string{dueBuildDocs}},
			{Id: "refactor", Title: "Refactor the auth package", State: "todo", Pass: "later", Estimate: 4, Makes: []string{dueBuildLogin}},
		},
	}
}

// Asks the enclave's agent for the login fix under plan, and returns the turn that holds its first pass, checked once released.
func (self *dueAgent) beginBuild(ctx context.Context, t testing.TB, script *dueScript, plan duePlan) *dueTurn {
	t.Helper()
	first := script.turn(t, "", dueCall(t, "plan", "work_plan", plan))
	self.word = self.stack.privacy.word("Dana's request")
	if err := self.view.Prompt(self.id, "Fix the login bug in 40 minutes. "+self.word); err != nil {
		t.Fatal(err)
	}
	script.request(ctx, t, first)
	fix := script.turn(t, "", dueCall(t, "fix", "bash", map[string]string{"command": dueShellWrite(dueBuildLogin, dueBuildFixed)}),
		dueCall(t, "fixed", "work_plan", plan.with(map[string]string{"fix": "done"})))
	first.stall.Release()
	script.request(ctx, t, fix)
	return fix
}

// Ends the agent's answer before, and plays the next later item: it must be the one titled title, and it writes one file.
func (self *dueAgent) buildLater(ctx context.Context, t testing.TB, script *dueScript, before *dueTurn, plan duePlan, title, id, name, text string) *dueTurn {
	t.Helper()
	write := script.turn(t, "", dueCall(t, id+"-write", "bash", map[string]string{"command": dueShellWrite(name, text)}),
		dueCall(t, id+"-done", "work_plan", plan))
	before.stall.Release()
	if asked := dueTail(script.request(ctx, t, write)); !strings.Contains(asked, "Work on just this agreed later item.") || !strings.Contains(asked, title) {
		t.Fatalf("instead of %q the agent was asked:\n%s", title, asked)
	}
	last := script.turn(t, title+": done.")
	write.stall.Release()
	script.request(ctx, t, last)
	return last
}

// The run's later_step events in order.
func (self *dueAgent) laterSteps(t testing.TB) []sidecar.HarnessPassResult {
	t.Helper()
	received, _, err := self.events.read()
	if err != nil {
		t.Fatal(err)
	}
	var results []sidecar.HarnessPassResult
	for _, event := range received {
		if event.Type != sidecar.HarnessEventLaterStep {
			continue
		}
		var result sidecar.HarnessPassResult
		if !event.Decode("later_step", &result) {
			t.Fatal("a later_step event holds no result")
		}
		results = append(results, result)
	}
	return results
}

// The later items in the order the plan view ranks them, which is also the order it lists their steps in.
func (self *dueAgent) ranked(t testing.TB) []string {
	t.Helper()
	card := self.card(t)
	items, steps := []string{}, []string{}
	for _, item := range card.Later {
		items = append(items, item.Text)
	}
	for _, step := range card.Steps {
		if step.Later {
			steps = append(steps, step.Title)
		}
	}
	if !slices.Equal(items, steps) {
		t.Fatalf("the plan view ranks %q and lists %q", items, steps)
	}
	return items
}

// Drags one later item before another in the plan view, as it stands there now.
func (self *dueAgent) drag(t testing.TB, step, before string) error {
	t.Helper()
	card := self.card(t)
	_, err := self.view.MovePlanStep(self.id, card.Clock.Run.String(), int64(card.Clock.Revision), int64(card.WorkRevision), step, before, false)
	return err
}

// DUE-5. Each later item starts from the last checkpoint and stays only if the enclave's own tests still pass. One that
// breaks them is put back, and the delivery is always the last state that passed.
func TestE2eUserDue5(t *testing.T) {
	options := closeDueCase(t, "DUE-5", &dueOptions{Build: true})
	executable := dueTerminal(t)
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		machine, closeMachine := stack.daemonOf(ctx, t, executable, stack.build.Sidecar())
		defer closeMachine()
		const name = "build-login"
		agent, closeAgent := machine.openAgent(ctx, t, name, dueWorker, "bash", "work_plan")
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
		script, plan := stack.script(dueWorker), dueBuildPlan()
		fix := agent.beginBuild(ctx, t, script, plan)

		// Dana drags the refactor before the docs while the first pass is open
		if err := agent.drag(t, "refactor", "docs"); err != nil {
			t.Fatalf("reorder the later items: %v", err)
		}
		hers := []string{"Test an empty password", "Refactor the auth package", "Document signing in"}
		if ranked := agent.ranked(t); !slices.Equal(ranked, hers) {
			t.Fatalf("the plan view ranks %q", ranked)
		}

		done := plan.with(map[string]string{"fix": "done"})
		report := script.turn(t, "The right password signs in again.")
		fix.stall.Release()
		script.request(ctx, t, report)
		first := agent.firstPass(ctx, t)
		stack.container.wantTree(ctx, t, first.Branch, map[string]string{dueBuildLogin: dueBuildFixed})
		// the agent has since reported its plan in its own order
		if ranked := agent.ranked(t); !slices.Equal(ranked, hers) {
			t.Fatalf("after the agent's report the plan view ranks %q", ranked)
		}

		// a new test is kept, a refactor that breaks TestLogin is not, and the docs go on top of the test
		done = done.with(map[string]string{"empty": "done"})
		empty := agent.buildLater(ctx, t, script, report, done, "Test an empty password", "empty", dueBuildEmpty, dueBuildNoEmpty)
		done = done.with(map[string]string{"refactor": "done"})
		refactor := agent.buildLater(ctx, t, script, empty, done, "Refactor the auth package", "refactor", dueBuildLogin, dueBuildRefactor)
		if steps := agent.laterSteps(t); len(steps) != 1 || steps[0].Stage != "kept" || steps[0].Index != 1 || steps[0].Checks != "passed" {
			t.Fatalf("the added test came to %+v", steps)
		}
		done = done.with(map[string]string{"docs": "done"})
		docs := agent.buildLater(ctx, t, script, refactor, done, "Document signing in", "docs", dueBuildDocs, dueDocsText)
		docs.stall.Release()
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}

		// she reads the results on her laptop: what was kept, what was not and which test says why
		view := stack.recorded(ctx, t, stack.buildRecord, stack.laptopRecord, agent.agent)
		results := dueWantPasses(t, view, stack.build.Sidecar().Identity().SidecarId, "delivered", "kept", "tried, not kept", "kept")
		for i, result := range results[1:] {
			if result.Index != i+1 {
				t.Fatalf("result %d is of later item %d", i+1, result.Index)
			}
		}
		if tried := results[2]; tried.Checks != "failed" || !strings.Contains(tried.Detail, "TestLogin") {
			t.Fatalf("the reverted refactor's result does not name the test: %+v", tried)
		}
		steps := agent.laterSteps(t)
		if len(steps) != 3 {
			t.Fatalf("the run sent %d later_step events", len(steps))
		}
		for i, step := range steps {
			if step.Checkpoint != results[i+1].Checkpoint || step.Stage != results[i+1].Stage {
				t.Fatalf("later_step %d says %+v, the record %+v", i+1, step, results[i+1])
			}
		}
		shown := machine.terminal(ctx, t, "", "", "harness", "deadline", name)
		for _, want := range []string{"First pass · delivered at ", "Later item 1 · kept at ", "Later item 2 · tried, not kept at ", "TestLogin", "Later item 3 · kept at "} {
			if !strings.Contains(shown, want) {
				t.Fatalf("the terminal shows no %q:\n%s", want, shown)
			}
		}

		// each state stands on the one before that passed, and the refactor only on its own branch
		parent := func(branch string) string { return stack.container.git(ctx, t, "rev-parse", branch+"^") }
		commit := func(branch string) string { return stack.container.git(ctx, t, "rev-parse", branch) }
		if parent(results[1].Branch) != commit(results[0].Branch) || parent(results[2].Branch) != commit(results[1].Branch) || parent(results[3].Branch) != commit(results[1].Branch) {
			t.Fatal("a later item did not start from the last checkpoint that passed")
		}
		stack.container.wantTree(ctx, t, results[2].Branch, map[string]string{dueBuildLogin: dueBuildRefactor, dueBuildEmpty: dueBuildNoEmpty})
		delivered := results[3].Branch
		stack.container.wantTree(ctx, t, delivered, map[string]string{dueBuildLogin: dueBuildFixed, dueBuildEmpty: dueBuildNoEmpty, dueBuildDocs: dueDocsText})
		take := filepath.Join(t.TempDir(), "take")
		stack.container.git(ctx, t, "clone", "-q", "--branch", delivered, "--", stack.container.Workspace(), take)
		dueIn(ctx, t, take, "make", "test")
		if held := stack.container.git(ctx, t, "show", "main:"+dueBuildLogin); held+"\n" != dueBuildBroken {
			t.Fatal("the run moved Dana's own branch")
		}
		if left, err := filepath.Glob(filepath.Join(filepath.Dir(stack.container.Workspace()), "tmp", "*")); err != nil || len(left) != 0 {
			t.Fatalf("the later items left %q behind: %v", left, err)
		}
		stack.says(t, dueBuild1, due26RunView, agent.word)
	})
}

// DUE-5, also. An item may change the first pass's own work: it is kept where the checks pass and run every line it
// touches, and offered on a branch of its own where they pass without reaching one. An item still open at the deadline
// is put back.
func TestE2eUserDue5Offered(t *testing.T) {
	options := closeDueCase(t, "DUE-5", &dueOptions{Build: true})
	executable := dueTerminal(t)
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		machine, closeMachine := stack.daemonOf(ctx, t, executable, stack.build.Sidecar())
		defer closeMachine()
		agent, closeAgent := machine.openChoice(ctx, t, &dueChoice{Name: "build-names", Model: dueWorker, Tools: []string{"bash", "work_plan"}, Test: dueBuildUnittest})
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
		script, plan := stack.script(dueWorker), dueBuildPlan()
		docsItem, docsStep := plan.Later[1], plan.Steps[2]
		plan.Later, plan.Steps = nil, plan.Steps[:1]
		for _, item := range []struct{ id, title string }{{id: "names", title: "Name the arguments"}, {id: "guard", title: "Refuse an empty password at once"}} {
			plan.Later = append(plan.Later, dueLater{Text: item.title, Why: "Easier to read.", Kind: "do"})
			plan.Steps = append(plan.Steps, dueStep{Id: item.id, Title: item.title, State: "todo", Pass: "later", Estimate: 2, Makes: []string{dueBuildLogin}})
		}
		plan.Later, plan.Steps = append(plan.Later, docsItem), append(plan.Steps, docsStep)
		fix := agent.beginBuild(ctx, t, script, plan)
		report := script.turn(t, "The right password signs in again.")
		fix.stall.Release()
		script.request(ctx, t, report)
		first := agent.firstPass(ctx, t)
		done := plan.with(map[string]string{"fix": "done", "names": "done"})
		names := agent.buildLater(ctx, t, script, report, done, "Name the arguments", "names", dueBuildLogin, dueBuildNamed)
		done = done.with(map[string]string{"guard": "done"})
		guard := agent.buildLater(ctx, t, script, names, done, "Refuse an empty password at once", "guard", dueBuildLogin, dueBuildGuard)

		// the docs are still being written when 40 minutes are over
		docs := script.turn(t, "", dueCall(t, "docs-write", "bash", map[string]string{"command": dueShellWrite(dueBuildDocs, dueDocsText)}))
		guard.stall.Release()
		script.request(ctx, t, docs)
		stack.clock.advanceTo(t, agent.deadline(t).Due.Add(time.Minute))
		docs.stall.Release()
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		view := stack.recorded(ctx, t, stack.buildRecord, stack.laptopRecord, agent.agent)
		results := dueWantPasses(t, view, stack.build.Sidecar().Identity().SidecarId, "delivered", "kept", "tried, not kept", "tried, not kept")
		stack.container.wantTree(ctx, t, results[1].Branch, map[string]string{dueBuildLogin: dueBuildNamed})
		if offered := results[2]; !strings.Contains(offered.Detail, "Offer this change separately.") {
			t.Fatalf("the change no test reaches came to %+v", offered)
		}
		stack.container.wantTree(ctx, t, results[2].Branch, map[string]string{dueBuildLogin: dueBuildGuard})
		if late := results[3]; late.Checks != "failed" || !strings.Contains(late.Detail, "stopped before the checks could finish") {
			t.Fatalf("the item open at the deadline came to %+v", late)
		}
		if clock := agent.deadline(t); clock.LaterKept != 1 || clock.Phase != "stop" {
			t.Fatalf("the run ended in %s with %d later items kept", clock.Phase, clock.LaterKept)
		}
		stack.container.wantTree(ctx, t, first.Branch, map[string]string{dueBuildLogin: dueBuildFixed})
		stack.says(t, dueBuild1, due26RunView, agent.word)
	})
}

// DUE-5, its order. The agent ranks its later items again when its mentor advises it to, and Dana orders what is left in
// the plan view, also once the first pass is ready. The item in hand keeps its place, and the agent's next report in its
// own order undoes nothing of hers.
func TestE2eUserDue5Ranked(t *testing.T) {
	withDueStack(t, "DUE-5", func(t testing.TB, ctx context.Context, stack *dueStack) {
		agent, closeAgent := stack.openPhoneChoice(ctx, t, &dueChoice{Name: "dana-ranked", Model: dueWorker, Mentor: dueMentor, Tools: []string{"read", "write", "work_plan"}})
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
		script, mentor := stack.script(dueWorker), stack.script(dueMentor)
		word := stack.privacy.word("Dana's request")
		titles := map[string]string{"signing": "Document signing in", "errors": "List the errors", "tests": "Explain the tests"}
		page := func(id string) string { return "docs/" + id + ".md" }
		text := func(id string) string { return "# " + titles[id] + "\n\nWritten for new people.\n" }
		named := func(ids ...string) []string {
			names := []string{}
			for _, id := range ids {
				names = append(names, titles[id])
			}
			return names
		}
		// the agent's plan, its later items ranked like this
		plan := func(ids ...string) duePlan {
			plan := duePlan{Goal: "Fix the login bug", Done: "The right password signs in.", FirstPass: []string{"fix"}, Deadline: "in 40 minutes", Estimate: 9,
				Steps: []dueStep{{Id: "fix", Title: "Fix the comparison", State: "doing", Pass: 1, Estimate: 9, Makes: []string{dueLoginPath}}}}
			for _, id := range ids {
				plan.Later = append(plan.Later, dueLater{Text: titles[id], Why: "New people ask.", Kind: "do"})
				plan.Steps = append(plan.Steps, dueStep{Id: id, Title: titles[id], State: "todo", Pass: "later", Estimate: 2, Makes: []string{page(id)}})
			}
			return plan
		}
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", plan("signing", "errors", "tests")))
		if err := agent.view.Prompt(agent.id, "Fix the login bug in 40 minutes. "+word); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, first)
		states := map[string]string{"fix": "done"}
		fix := script.turn(t, "", dueWrite(t, "fix", dueLoginPath, dueLoginFixed), dueCall(t, "fixed", "work_plan", plan("signing", "errors", "tests").with(states)))
		first.stall.Release()
		script.request(ctx, t, fix)

		// the first pass is ready, and the mentor says what is worth the most of the rest
		const question, advice = "Which later item is worth the most now?", "Explain the tests first."
		review := mentor.turn(t, "The comparison is right.")
		ask := script.turn(t, "", dueCall(t, "ask", "mentor_ask", map[string]string{"question": question}))
		fix.stall.Release()
		mentor.request(ctx, t, review)
		review.stall.Release()
		script.request(ctx, t, ask)
		agent.firstPass(ctx, t)
		advised := mentor.turn(t, advice)
		rank := script.turn(t, "", dueCall(t, "rank", "work_plan", plan("tests", "signing", "errors").with(states)))
		ask.stall.Release()
		if asked := dueText(mentor.request(ctx, t, advised)); !strings.Contains(asked, question) {
			t.Fatal("the mentor did not get the agent's question")
		}
		advised.stall.Release()
		if told := dueAnswer(t, script.request(ctx, t, rank), "ask"); !strings.Contains(told, advice) {
			t.Fatalf("the agent heard %q from its mentor", told)
		}
		last := script.turn(t, "The right password signs in again.")
		rank.stall.Release()
		script.request(ctx, t, last)
		if ranked := agent.ranked(t); !slices.Equal(ranked, named("tests", "signing", "errors")) {
			t.Fatalf("after the mentor's advice the plan view ranks %q", ranked)
		}

		// the items come in the plan view's order, which Dana changes while the first one is being written
		for i, id := range []string{"tests", "errors", "signing"} {
			states[id] = "done"
			write := script.turn(t, "", dueWrite(t, id+"-write", page(id), text(id)), dueCall(t, id+"-done", "work_plan", plan("tests", "signing", "errors").with(states)))
			last.stall.Release()
			asked := ""
			for _, message := range script.request(ctx, t, write).Messages {
				if strings.Contains(message.Text(), "Work on just this agreed later item.") {
					asked = message.Text()
				}
			}
			if !strings.Contains(asked, titles[id]) {
				t.Fatalf("later item %d is %q, want %q", i+1, asked, titles[id])
			}
			if i == 0 {
				if err := agent.drag(t, "errors", "tests"); err == nil {
					t.Fatal("an item went before the one in hand")
				}
				if err := agent.drag(t, "errors", "signing"); err != nil {
					t.Fatalf("reorder what is left of the later items: %v", err)
				}
			}
			last = script.turn(t, titles[id]+": done.")
			write.stall.Release()
			script.request(ctx, t, last)
			if ranked := agent.ranked(t); !slices.Equal(ranked, named("tests", "errors", "signing")) {
				t.Fatalf("after %q the plan view ranks %q", titles[id], ranked)
			}
		}
		last.stall.Release()
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		view := stack.recorded(ctx, t, stack.phoneRecord, stack.laptopRecord, agent.agent)
		for i, result := range dueWantPasses(t, view, stack.phone.Core().Identity().SidecarId, "delivered", "kept", "kept", "kept") {
			if result.Index != i {
				t.Fatalf("result %d is of later item %d", i, result.Index)
			}
		}
		for id := range titles {
			agent.workspaceHolds(t, page(id), text(id))
		}
		stack.says(t, due26Phone, due26RunView, word)
	})
}

// DUE-6. Sam's 30-minute run shows its time and its checked first pass after
// every turn, and never what the agent says about either.
func TestE2eUserDue6(t *testing.T) {
	stock := newUserVariantRun(t, "DUE-6", "default")
	weak := func(settings *sidecar.HarnessModelSettings) *sidecar.HarnessModelSettings {
		// a weak harness counts no single step before delivery unless the bench turned its checks on (§42.9)
		settings.StepChecks = sidecar.HarnessSwitchOn
		return settings
	}
	settings := defaultDue6Settings(
		due6Model("due-strong", sidecar.HarnessStrengthStrong, nil),
		due6Model("due-weak", sidecar.HarnessStrengthWeak, weak(&sidecar.HarnessModelSettings{})),
		due6Model("due-weak-steered", sidecar.HarnessStrengthWeak, weak(&sidecar.HarnessModelSettings{PhaseSteers: sidecar.HarnessSwitchOn})),
		due6Model("due-phase", sidecar.HarnessStrengthStrong, &sidecar.HarnessModelSettings{DeadlineClock: "phase"}))
	closeDue6Case(t, "DUE-6", settings)
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		disturbed := desk.losePush(t, stock)
		guest := desk.privacy.word("the guest of honor")
		prompt := "Plan the garden party for " + guest + " in 30 minutes."
		for _, view := range []*due6PartyView{
			{model: "due-strong", clocks: due6PartyClocks(), steers: true},
			{model: "due-weak", clocks: due6PartyClocks()},
			{model: "due-weak-steered", clocks: due6PartyClocks(), steers: true},
			{model: "due-phase", clocks: due6PartyPhases(), steers: true},
		} {
			view.guest = guest
			run := desk.agent(t, view.model, due6ModelName(view.model))
			run.seed(t, due6GuestsPath, view.guests())
			news := run.play(ctx, t, prompt, view.turns(t))
			if view.model == "due-weak" && slices.ContainsFunc(news, func(text string) bool { return strings.Contains(text, due6WrapReminder) }) {
				t.Fatalf("the weak harness read a reminder\n%s", run.trace())
			}
			record := run.recorded(ctx, t)
			record.wantBounds(t, view.model, due6Bound{Due: 30 * time.Minute, Source: sidecar.HarnessDeadlinePerson})
			if stages := record.stages(); !slices.Equal(stages, []string{"delivered", "kept", "kept", "kept"}) {
				t.Fatalf("%s's record holds the deliveries %v", view.model, stages)
			}
			if deliveries := run.seen(sidecar.HarnessEventFirstPass); len(deliveries) != 1 {
				t.Fatalf("the app showed %d first passes of %s", len(deliveries), view.model)
			}
			if first := run.clock(t).FirstReady.Sub(run.requested); first < 14*time.Minute || 15*time.Minute < first {
				t.Fatalf("%s's first pass was ready after %s", view.model, first)
			}
			run.close(t)
		}
		disturbed()
		desk.endDue(map[[2]string][]string{{thrCloseLaptop, thrCloseRuns}: {prompt}})
	})
	stock.Complete()
}

// DUE-6, its Also. A run behind its target says by how much, one past its
// deadline says how long it is overdue, and one with no deadline says only the
// time it used.
func TestE2eUserDue6Behind(t *testing.T) {
	stock := newUserVariantRun(t, "DUE-6", "default")
	settings := defaultDue6Settings(due6Model("due-strong", sidecar.HarnessStrengthStrong, nil))
	closeDue6Case(t, "DUE-6", settings)
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		run := desk.agent(t, "behind", due6ModelName("due-strong"))
		plan := &due6Plan{Goal: "Plan the garden party", Done: "Every part of the party plan parses", Deadline: "30 minutes"}
		for _, part := range []string{"rooms", "menu", "music", "seating", "lights"} {
			plan.first(part, "Plan the "+part, 2)
		}
		disturbed := desk.losePush(t, stock)
		prompt := "Plan the garden party for " + desk.privacy.word("the guest of honor") + " in 30 minutes."
		run.play(ctx, t, prompt, []*due6Turn{
			{at: 10 * time.Second, calls: due6Calls(plan.call(t, "plan", "rooms=doing"))},
			{at: 12 * time.Minute, clock: "0 of 30 min · first pass", calls: due6Calls(
				due6Write(t, "rooms", "rooms.json", `{"rooms":1}`),
				due6Write(t, "menu", "menu.json", `{"menu":1}`),
				due6Write(t, "music", "music.json", `{"music":1}`))},
			{at: 13 * time.Minute, calls: due6Calls(plan.call(t, "three", "rooms=done", "menu=done", "music=done", "seating=doing"))},
			{at: 15*time.Minute + 35*time.Second, calls: due6Calls(due6Read("rooms-read", "rooms.json"))},
			{at: 33*time.Minute + 5*time.Second, clock: "15 of 30 min · first pass 3 of 5 · about 4 min for it · 6 min behind", calls: due6Calls(due6Read("menu-read", "menu.json"))},
			{at: 34*time.Minute + 5*time.Second, clock: "Overdue 3 min · first pass 3 of 5 · about 4 min for it · 24 min behind", sees: []string{due6OverdueSteer}, act: func() {
				if shown := desk.ur(ctx, t, "", "harness", "deadline", run.agentId); !strings.Contains(shown, "Overdue 4 min") {
					t.Fatalf("ur harness deadline showed %q", shown)
				}
				if shown := desk.ur(ctx, t, "y", "harness", "deadline", run.agentId, "remove"); !strings.Contains(shown, " · no deadline · ") {
					t.Fatalf("ur harness deadline remove showed %q", shown)
				}
				if shown := desk.ur(ctx, t, "", "harness", "deadline", run.agentId); !strings.Contains(shown, "No deadline") || strings.Contains(shown, "Overdue") {
					t.Fatalf("ur harness deadline showed %q once it was removed", shown)
				}
			}, calls: due6Calls(
				due6Write(t, "seating", "seating.json", `{"tables":1}`),
				due6Write(t, "lights", "lights.json", `{"lights":1}`))},
			{at: 35*time.Minute + 5*time.Second, clock: "34 min", calls: due6Calls(plan.call(t, "five", "seating=done", "lights=done"))},
			{clock: "35 min", text: "The party is planned."},
		})
		record := run.recorded(ctx, t)
		disturbed()
		record.wantBounds(t, "behind", due6Bound{Due: 30 * time.Minute, Source: sidecar.HarnessDeadlinePerson}, due6Bound{Source: sidecar.HarnessDeadlineNone})
		if stages := record.stages(); !slices.Equal(stages, []string{"partial", "delivered"}) {
			t.Fatalf("the record holds the deliveries %v", stages)
		}
		run.close(t)
		desk.endDue(map[[2]string][]string{{thrCloseLaptop, thrCloseTerminal}: {"Overdue 4 min", "No deadline"}, {thrCloseLaptop, thrCloseRuns}: {prompt, "The party is planned."}})
	})
	stock.Complete()
}

// DUE-7. A strong harness steers an agent back from work outside its open
// first pass after three such turns, once per drift, and a weak one shows it
// the clock alone.
func TestE2eUserDue7(t *testing.T) {
	stock := newUserVariantRun(t, "DUE-7", "default")
	drifts := func(turns int) *sidecar.HarnessModelSettings {
		return &sidecar.HarnessModelSettings{DeadlineDriftTurns: turns}
	}
	settings := defaultDue6Settings(
		due6Model("due-strong", sidecar.HarnessStrengthStrong, drifts(3)),
		due6Model("due-patient", sidecar.HarnessStrengthStrong, drifts(5)),
		due6Model("due-weak", sidecar.HarnessStrengthWeak, drifts(3)))
	closeDue6Case(t, "DUE-7", settings)
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		disturbed := desk.losePush(t, stock)
		prompt := "Fix the footer and the header for " + desk.privacy.word("the site's name") + " in 30 minutes."
		for _, site := range []struct {
			model string
			turns []*due6Turn
		}{
			{model: "due-strong", turns: due7DocsTurns(t, true)},
			{model: "due-weak", turns: due7DocsTurns(t, false)},
			{model: "due-patient", turns: due7PatientTurns(t)},
		} {
			run := desk.agent(t, site.model, due6ModelName(site.model))
			run.seedSite(t)
			news := run.play(ctx, t, prompt, site.turns)
			due7ReadsClock(t, site.model, news, site.turns)
			record := run.recorded(ctx, t)
			reminders := 0
			for _, steer := range record.steers {
				if strings.Contains(steer, due6DriftReminder) {
					reminders++
				}
				if strings.Contains(strings.ToLower(steer), "think less") {
					t.Fatalf("%s was told to think less: %q", site.model, steer)
				}
			}
			if want := map[string]int{"due-strong": 1, "due-weak": 0, "due-patient": 2}[site.model]; reminders != want {
				t.Fatalf("%s's record holds %d drift reminders, not %d", site.model, reminders, want)
			}
			if !slices.Contains(record.stages(), "delivered") || run.file(t, "footer.json") != `{"footer":"new"}` {
				t.Fatalf("%s delivered %v with the footer %s", site.model, record.stages(), run.file(t, "footer.json"))
			}
			if shown := desk.ur(ctx, t, "", "harness", "deadline", run.agentId); !strings.Contains(shown, "First pass ready · ") || strings.Contains(shown, "Overdue") {
				t.Fatalf("ur harness deadline shows %s's site as %q", site.model, shown)
			}
			if site.model != "due-patient" {
				noted := slices.ContainsFunc(run.card(t).Later, func(item sidecar.HarnessCardLater) bool { return item.Text == "Restyle the docs" })
				if !noted || !slices.Equal(record.stages(), []string{"delivered", "kept"}) {
					t.Fatalf("%s noted the docs under later %t and delivered %v", site.model, noted, record.stages())
				}
			}
			run.close(t)
		}
		enclave := desk.enclave(t)
		for _, checks := range []struct {
			name     string
			turns    []*due6Turn
			reminded int
		}{
			{name: "checks", turns: due7ChecksTurns(t), reminded: 1},
			{name: "lint", turns: due7LintTurns(t, false), reminded: 1},
			{name: "lint-asked", turns: due7LintTurns(t, true)},
		} {
			run := enclave.agent(ctx, t, checks.name, due6ModelName("due-strong"))
			run.play(ctx, t, "Fix the footer in 30 minutes.", checks.turns)
			run.recorded(ctx, t).wantAsked(t, checks.name, 30*time.Minute, due6DriftReminder, checks.reminded)
			run.agent.Close()
		}
		disturbed()
		desk.endDue(map[[2]string][]string{{thrCloseLaptop, thrCloseTerminal}: {"First pass ready · "}, {thrCloseLaptop, dueCardView}: {"First pass ready · later 1 of 1", "Fix the footer", "Restyle the docs · offered"}})
	})
	stock.Complete()
}

// DUE-8. Dana's first pass falls behind before the half of its time. The
// reminder names the cuts, the ask waits on nobody, and only Dana's tap moves
// the deadline.
func TestE2eUserDue8(t *testing.T) {
	stock := newUserVariantRun(t, "DUE-8", "default")
	settings := defaultDue6Settings(
		due6Model("due-strong", sidecar.HarnessStrengthStrong, nil),
		due6Model("due-weak", sidecar.HarnessStrengthWeak, nil),
		// the bench found this one half again as slow as it says
		due6Model("due-optimist", sidecar.HarnessStrengthStrong, &sidecar.HarnessModelSettings{DeadlineEstimatePercent: 150}))
	settings.Minute, settings.Phone = 20, true
	closeDue6Case(t, "DUE-8", settings)
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		disturbed := desk.losePush(t, stock)
		prompt := "Lay out the program for " + desk.privacy.word("the name of the play") + " in 30 minutes."
		due8AsksDana(ctx, t, desk, prompt)
		due8CutsInstead(ctx, t, desk, prompt)
		due8KeepsSkeleton(ctx, t, desk, prompt)
		due8WeakReadsClock(ctx, t, desk, prompt)
		due8CorrectsEstimates(ctx, t, desk)
		disturbed()
		desk.endDue(map[[2]string][]string{{thrCloseLaptop, thrCloseTerminal}: {" · due 4:05 pm"}, {thrClosePhone, dueQuestionView}: {"Move the deadline to 4:05?"}})
	})
	stock.Complete()
}

// DUE-9. Dana's hour ends at 4:00. No later step starts that wouldn't finish by
// the finalize phase, none starts in it, and at the deadline the job, the child
// and the held call end while the checked delivery stays.
func TestE2eUserDue9(t *testing.T) {
	stock := newUserVariantRun(t, "DUE-9", "default")
	settings := defaultDue6Settings(
		due6Model("due-strong", sidecar.HarnessStrengthStrong, nil),
		due6Model("due-child", sidecar.HarnessStrengthStrong, nil),
		due6Model("due-mentor", sidecar.HarnessStrengthStrong, nil))
	settings.Phone, settings.Approvals = true, true
	closeDue6Case(t, "DUE-9", settings)
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		disturbed := desk.losePush(t, stock)
		due9StopsAtDeadline(ctx, t, desk, "Plan the market day for "+desk.privacy.word("the market's name")+" in 60 minutes.")
		disturbed()
		const delivered = "Delivered at 4:00 pm · first pass and 2 of 5 later items · 3 left for later"
		desk.endDue(map[[2]string][]string{{thrCloseLaptop, dueCardView}: {delivered}, {thrClosePhone, dueCardView}: {delivered}})
	})
	stock.Complete()
}

// DUE-9, its Also. The wrap-up window has a floor, a ceiling and the bench's
// own size, the strong harness says to wrap up at 80% with the first pass open,
// and an item cut by the deadline is tried and not kept.
func TestE2eUserDue9Windows(t *testing.T) {
	stock := newUserVariantRun(t, "DUE-9", "default")
	settings := defaultDue6Settings(
		due6Model("due-strong", sidecar.HarnessStrengthStrong, nil),
		due6Model("due-weak", sidecar.HarnessStrengthWeak, nil),
		due6Model("due-share", sidecar.HarnessStrengthStrong, &sidecar.HarnessModelSettings{DeadlineWrapPercent: 20}),
		// final checks the bench measured at 12 minutes
		due6Model("due-checks", sidecar.HarnessStrengthStrong, &sidecar.HarnessModelSettings{DeadlineDeliveryMs: (12 * time.Minute).Milliseconds()}))
	closeDue6Case(t, "DUE-9", settings)
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		disturbed := desk.losePush(t, stock)
		due9Windows(ctx, t, desk)
		due9Reminds(ctx, t, desk)
		due9DropsUnfinished(ctx, t, desk)
		disturbed()
		desk.endDue(map[[2]string][]string{{thrCloseLaptop, thrCloseRuns}: {"30 minutes"}})
	})
	stock.Complete()
}

// DUE-9, its hold on an open session. Two later items went to the session Dana
// has open in Claude. At the deadline the session is told to stop the one it
// works on, and the one that waits there never starts.
func TestE2eUserDue9Attached(t *testing.T) {
	stock := newUserVariantRun(t, "DUE-9", "default")
	closing := newCaseClose(t, "DUE-9", nil)
	closing.leaveOut("the case reads that the session starts one of its two tasks, and that the other is withdrawn", sidecartest.CaseCheckOnce)
	closing.leaveOut("the session's own plan pays for its tasks, and the run's model is the laptop's own", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads the run's bounds and deliveries in its signed record (due6Run.recorded), and follows both tasks on the asking phone to their end; ATTACH-9 reads such a task's signed entries", sidecartest.CaseCheckRecord)
	withDue9AttachedDesk(t, closing, func(t testing.TB, ctx context.Context, desk *due6Desk, dana *userPar12Runs, claude *userPar12Session) {
		disturbed := desk.losePush(t, stock)
		due9StopsAttached(ctx, t, desk, dana, claude)
		disturbed()
	})
	stock.Complete()
}

// DUE-10. At 3:40 the first pass isn't done. Known work that fits goes on for
// 10 minutes, marked Overdue, and an investigation or too much work stops.
func TestE2eUserDue10(t *testing.T) {
	stock := newUserVariantRun(t, "DUE-10", "default")
	settings := defaultDue6Settings(due6Model("due-strong", sidecar.HarnessStrengthStrong, nil))
	settings.Phone, settings.Approvals, settings.Wake = true, true, true
	closeDue6Case(t, "DUE-10", settings)
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		disturbed := desk.losePush(t, stock)
		prompt := "Plan the house party for " + desk.privacy.word("the host's name") + " in 40 minutes."
		due10GoesOn(ctx, t, desk, prompt)
		due10Stops(ctx, t, desk, prompt)
		due10RunsUnattended(ctx, t, desk)
		disturbed()
		desk.endDue(map[[2]string][]string{{thrCloseLaptop, thrCloseRuns}: {"Plan the house party for "}, {thrClosePhone, dueCardView}: {"Overdue 2 min · first pass 2 of 4 · due 3:40 pm", "Missing · Pick the music · Place the lights"}})
	})
	stock.Complete()
}

// DUE-10, its Also. Dana's Stop ends the run with what works, and a first-pass
// call held for her runs on her yes after the grace, alone.
func TestE2eUserDue10Person(t *testing.T) {
	stock := newUserVariantRun(t, "DUE-10", "default")
	settings := defaultDue6Settings(due6Model("due-strong", sidecar.HarnessStrengthStrong, nil))
	settings.Phone, settings.Approvals = true, true
	closeDue6Case(t, "DUE-10", settings)
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		prompt := "Plan the house party for " + desk.privacy.word("the host's name") + " in 40 minutes."
		disturbed := desk.losePush(t, stock)
		due10StopsOnTap(ctx, t, desk, prompt)
		due10RunsHeldCall(ctx, t, desk, prompt)
		disturbed()
		const missing = "Missing · Place the lights"
		desk.endDue(map[[2]string][]string{{thrCloseLaptop, dueCardView}: {missing}, {thrClosePhone, dueCardView}: {missing}})
	})
	stock.Complete()
}

// What the runner asked for, and what the test did about it.
type dueCapacityQualification struct {
	name      string
	seed      uint64
	chaos     bool
	faults    int
	completed bool
}

// Read the scheduled leg. Nil outside the scheduler.
func readDueCapacityQualification(t *testing.T, name string) *dueCapacityQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return &dueCapacityQualification{name: name}
	}
	text := os.Getenv("SIDECAR_E2E_SEED")
	seed, err := strconv.ParseUint(text, 10, 64)
	if leg != "stack" || variant != "default" || chaos != "0" && chaos != "1" || err != nil || strconv.FormatUint(seed, 10) != text {
		t.Fatalf("%s needs the default stack variant, a chaos mode and a canonical decimal seed", name)
	}
	self := &dueCapacityQualification{name: name, seed: seed, chaos: chaos == "1"}
	t.Cleanup(func() { self.report(t) })
	return self
}

// Report only a journey that reached its end, with the faults it verified.
func (self *dueCapacityQualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	faults := 0
	if self.chaos {
		faults = 1
	}
	if !self.completed || self.faults != faults {
		t.Fatalf("%s completed=%t with %d verified faults, want %d", self.name, self.completed, self.faults, faults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.name, strconv.FormatUint(self.seed, 10), self.chaos, self.faults)
}

// In a chaos run, break every connection to host once, and count the fault. The
// person opens what she had open there again.
func (self *dueCapacityQualification) dropLinks(t testing.TB, world *dueHostWorld, host *dueHostDevice, reopen func()) {
	t.Helper()
	if !self.chaos {
		return
	}
	if world.links.sleep(host.id(), true) == 0 {
		t.Fatalf("there was no connection to the %s to break", host.name)
	}
	world.links.sleep(host.id(), false)
	self.faults++
	reopen()
}

// In a chaos run, refuse the next connection to host, and count the fault once
// recovered saw host back in a report made after the refusal.
func (self *dueCapacityQualification) refuseLink(ctx context.Context, t testing.TB, world *dueHostWorld, host *dueHostDevice, recovered func(refused time.Time)) {
	t.Helper()
	if !self.chaos {
		return
	}
	select {
	case <-world.links.refuse(host.id()):
	case <-ctx.Done():
		t.Fatalf("no link to the %s was tried again: %v", host.name, ctx.Err())
	}
	self.faults++
	recovered(world.clock.Now())
}

// One step of a scripted plan the test changes as the run goes on.
type dueCapacityStep struct {
	Id       string   `json:"id"`
	Title    string   `json:"title"`
	State    string   `json:"state"`
	Pass     string   `json:"pass,omitempty"`
	Note     string   `json:"note,omitempty"`
	Skeleton bool     `json:"skeleton,omitempty"`
	Estimate int      `json:"estimate"`
	After    []string `json:"after,omitempty"`
	Makes    []string `json:"makes"`
	// The helper the Harness starts for the step, nil where the agent does it.
	Agent *sidecar.AgentWorkLaunch `json:"agent,omitempty"`
}

// The agent's whole work_plan call, kept so each report repeats the rest.
type dueCapacityPlan struct {
	Goal      string            `json:"goal"`
	Done      string            `json:"done"`
	FirstPass []string          `json:"first_pass"`
	Deadline  string            `json:"deadline"`
	Steps     []dueCapacityStep `json:"steps"`
}

// The arguments as they stand, a copy the script keeps.
func (self *dueCapacityPlan) json(t testing.TB) string {
	t.Helper()
	data, err := json.Marshal(self)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Move steps to a state, by id.
func (self *dueCapacityPlan) state(state string, ids ...string) {
	for i := range self.Steps {
		if slices.Contains(ids, self.Steps[i].Id) {
			self.Steps[i].State = state
		}
	}
}

// Move one step to later, saying why.
func (self *dueCapacityPlan) cut(id, why string) {
	self.FirstPass = slices.DeleteFunc(slices.Clone(self.FirstPass), func(name string) bool { return name == id })
	for i := range self.Steps {
		if self.Steps[i].Id == id {
			self.Steps[i].Pass, self.Steps[i].Note = "later", why
		}
	}
}

// What an agent writes before the Harness lets it change anything or launch a
// helper: its goal, how it is checked, and the one step it then works at.
func duePlanTurn(t testing.TB, goal, done, step string, minutes int) *dueCapacityTurn {
	t.Helper()
	plan := &dueCapacityPlan{Goal: goal, Done: done, FirstPass: []string{"work"}, Deadline: "1 hour",
		Steps: []dueCapacityStep{{Id: "work", Title: step, State: "doing", Estimate: minutes, Makes: []string{}}}}
	return &dueCapacityTurn{name: sidecar.AgentToolWorkPlan, args: plan.json(t)}
}

// How long an agent may take to its next words, or a helper to its first ones.
// A turn takes a moment, so one that needs longer is stuck.
const dueStartBound = 2 * time.Minute

// One answer of the agent, given at a minute of the run. The model holds its
// stream while the clock moves there, as a long step does.
type dueCapacityTurn struct {
	minute int
	name   string
	args   string
	text   string
	// Runs with the clock at minute, before the agent goes on.
	during func()
	// Writes args once the turn is due, from what the agent was shown.
	late  func() string
	stall *computetest.ScriptedStall
	calls []*computetest.ScriptedToolCall
}

// Play turns in order, each after the result of the one before and whatever the
// Harness or a person said to the agent since.
func scriptDueCapacityTurns(t testing.TB, model *computetest.ScriptedModel, prefix, prompt string, turns []*dueCapacityTurn) {
	t.Helper()
	match := &computetest.ScriptedMatch{AfterUserText: prompt}
	for i, turn := range turns {
		turn.stall = computetest.NewScriptedStall(0)
		scripted := &computetest.ScriptedTurn{Match: match, Stall: turn.stall, Usage: &sidecar.InferUsage{InputTokens: 40, OutputTokens: 8}}
		if turn.name != "" {
			turn.calls = []*computetest.ScriptedToolCall{{Id: fmt.Sprintf("%s-%02d", prefix, i), Name: turn.name, Arguments: turn.args}}
		}
		if turn.late != nil {
			// The stream holds before its first words, so the call after
			// them is read only once the turn is due.
			turn.text = "Next."
		}
		if turn.text != "" {
			scripted.Text = []string{turn.text}
		}
		if len(turn.calls) > 0 {
			scripted.ToolCalls = turn.calls
			match = &computetest.ScriptedMatch{AfterToolCallId: turn.calls[len(turn.calls)-1].Id}
		}
		if err := model.Script(scripted); err != nil {
			t.Fatal(err)
		}
	}
}

// Hold each turn until the clock reaches its minute, then let it answer.
func (self *dueHostWorld) playDueCapacityTurns(ctx context.Context, t testing.TB, started time.Time, turns []*dueCapacityTurn) {
	t.Helper()
	for i, turn := range turns {
		turn.await(ctx, t, fmt.Sprintf("turn %d, at minute %d", i, turn.minute))
		self.minute(started, turn.minute)
		if turn.during != nil {
			turn.during()
		}
		turn.release()
	}
}

// Let the agent have its answer.
func (self *dueCapacityTurn) release() {
	if self.late != nil {
		self.calls[0].Arguments = self.late()
	}
	self.stall.Release()
}

// Wait until the agent asks the model for this turn.
func (self *dueCapacityTurn) await(ctx context.Context, t testing.TB, what string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, dueStartBound)
	defer cancel()
	// The world is still whole then, and shows what the agent waits for.
	quiet := time.NewTimer(dueStartBound / 2)
	defer quiet.Stop()
	for {
		select {
		case <-self.stall.Reached():
			return
		case <-quiet.C:
			t.Logf("the agent has not come to %s in %s. The Harness's goroutines:\n%s", what, dueStartBound/2, dueHarnessStacks())
		case <-ctx.Done():
			t.Fatalf("the agent never came to %s: %v", what, ctx.Err())
		}
	}
}

// Everything the model was shown since its previous answer.
func dueCapacityRequest(t testing.TB, call *computetest.ScriptedCall) string {
	t.Helper()
	messages := call.Request.Messages
	last := len(messages)
	for last > 0 && messages[last-1].Role != sidecar.InferRoleAssistant {
		last--
	}
	data, err := json.Marshal(messages[last:])
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const dueCutRequest = "Cut the first pass to what fits"

// The lines a surface shows for the cuts it was told of.
func dueCutLines(t testing.TB, events []*sidecar.HarnessEvent) []string {
	t.Helper()
	var lines []string
	for _, event := range events {
		var cut sidecar.HarnessPlanCut
		if !event.Decode("cut", &cut) {
			t.Fatal("a plan_cut event carried no cut")
		}
		lines = append(lines, cut.Line())
	}
	return lines
}

// The private words may be on Dana's devices only.
func (self *dueHostWorld) checkPrivacy(t testing.TB, authorization *sidecartest.PrivacyCapture) {
	t.Helper()
	stores, err := sidecart3.CaptureStores(self.world.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, capture := range []*sidecartest.PrivacyCapture{self.privacy, authorization} {
		for _, finding := range capture.Scan() {
			t.Errorf("Dana's private %s appeared in %s as %s", finding.Needle, finding.Class, finding.Form)
		}
	}
	objects, keys, rows := stores.Counts()
	if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 || authorization.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
		t.Fatalf("the privacy captures were empty: %d objects, %d Redis keys, %d PostgreSQL rows, errors %v", objects, keys, rows, stores.Errors())
	}
}

// DUE-16. Dana gives an agent ten hours and six steps, one of which overruns.
// The Harness checks the fit at each overrun by half and each quarter, has the
// agent cut only where the forecast misses, shows her each cut on her laptop
// and her phone, and never moves the deadline. She does, by two hours.
func TestE2eUserDue16(t *testing.T) {
	qualification := readDueCapacityQualification(t, "DUE-16")
	closing := newDueCaseClose(t, "DUE-16")
	settings := defaultDueHostWorldSettings("dana-due16")
	settings.Closing = closing
	settings.Configure = func(_ string, settings *sidecar.SidecarSettings) {
		// The ten hours pass in seconds, and this test looks at no host. Reports
		// five seconds apart would reach Dana's screens by the thousand at once.
		settings.Harness.Hosts.SampleInterval = settings.Harness.Hosts.WriteInterval
		settings.Harness.Hosts.MaximumAge = 2 * settings.Harness.Hosts.SampleInterval
	}
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		laptop := world.hosts["laptop"]
		desk := laptop.openDesk(ctx, t, "due16")
		app := newDueDeskView(t, "laptop", desk)
		app.registerKey(t)
		world.links.join(t, laptop.device.Sidecar())
		_, phone := world.openPhone(ctx, t)

		const agentName = "dana-sign-in"
		agentId, err := app.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q}`, agentName, computetest.ScriptedModelDefaultName))
		if err != nil {
			t.Fatal(err)
		}
		agent := laptop.agent(t, agentId)
		defer func() {
			if err := app.view.Close(agentId); err != nil {
				t.Errorf("close Dana's agent: %v", err)
			}
		}()
		plan := &dueCapacityPlan{Goal: "Ship sign-in " + world.private("DUE-16 plan goal"), Done: "Every page of the sign-in parses", Deadline: "10 hours",
			FirstPass: []string{"base", "form", "session", "signout", "account", "oauth"},
			Steps: []dueCapacityStep{
				{Id: "base", Title: "Page skeleton", Skeleton: true, Estimate: 30},
				{Id: "form", Title: "Login form", Estimate: 60},
				{Id: "session", Title: "Sessions", Estimate: 60},
				{Id: "signout", Title: "Sign-out", Estimate: 48},
				{Id: "account", Title: "Account page", Estimate: 47},
				{Id: "oauth", Title: "OAuth login", Estimate: 60},
			}}
		for i := range plan.Steps {
			plan.Steps[i].State, plan.Steps[i].Makes = "todo", []string{plan.Steps[i].Id + ".json"}
			if i > 0 {
				plan.Steps[i].After = []string{plan.Steps[i-1].Id}
			}
		}
		source := world.private("DUE-16 source")
		write := func(minute int, id string) *dueCapacityTurn {
			return &dueCapacityTurn{minute: minute, name: "write", args: fmt.Sprintf(`{"path":"%s.json","content":"{\"page\":\"%s\"}\n"}`, id, source)}
		}
		// A turn inside a step that is not done, where the fit may be checked.
		// No two of its calls are alike, or the Harness would see a loop.
		carryOn := func(minute int) *dueCapacityTurn {
			return &dueCapacityTurn{minute: minute, name: "read", args: fmt.Sprintf(`{"path":"base.json","limit":%d}`, minute)}
		}
		report := func(minute int) *dueCapacityTurn {
			return &dueCapacityTurn{minute: minute, name: sidecar.AgentToolWorkPlan, args: plan.json(t)}
		}
		const oauthWhy, accountWhy = "Passwords are enough to sign in", "The profile can wait"
		var turns []*dueCapacityTurn
		add := func(added ...*dueCapacityTurn) int {
			turns = append(turns, added...)
			return len(turns) - 1
		}
		plan.state("doing", "base")
		add(report(0), write(29, "base"))
		plan.state("done", "base")
		plan.state("doing", "form")
		firstReport := add(report(30))
		overrun := add(carryOn(121))
		plan.cut("oauth", oauthWhy)
		add(report(121), write(130, "form"))
		plan.state("done", "form")
		plan.state("doing", "session")
		formReport := add(report(130))
		quarter := add(carryOn(150))
		// The phone loses its link while the agent is at work, and she opens it again.
		sessionOverrun := add(&dueCapacityTurn{minute: 222, name: "read", args: `{"path":"base.json","limit":222}`, during: func() {
			qualification.dropLinks(t, world, laptop, func() { phone.attach(ctx, t, laptop, agent) })
		}})
		half := add(carryOn(300))
		plan.cut("account", accountWhy)
		add(report(300), write(310, "session"))
		plan.state("done", "session")
		plan.state("doing", "signout")
		sessionReport := add(report(310))
		threeQuarters := add(carryOn(450))
		var extended string
		extension := add(&dueCapacityTurn{minute: 460, name: "read", args: `{"path":"base.json","limit":460}`, during: func() {
			extended = desk.terminal(ctx, t, "Extend by 2h0m0s", "harness", "deadline", agentName, "extend", "2h")
		}})
		movedQuarter := add(carryOn(540))
		add(write(550, "signout"))
		plan.state("done", "signout")
		add(report(550), &dueCapacityTurn{minute: 551, text: "The sign-in works with passwords."})

		prompt := "Build the sign-in in 10 hours. " + world.private("DUE-16 prompt")
		scriptDueCapacityTurns(t, laptop.model, "due16", prompt, turns)
		phone.attach(ctx, t, laptop, agent)
		if err := app.view.Prompt(agentId, prompt); err != nil {
			t.Fatal(err)
		}
		started := app.await(ctx, t, sidecar.HarnessEventDeadline, 1)[0]
		var clock sidecar.HarnessDeadline
		if !started.Decode("deadline", &clock) || clock.Source != sidecar.HarnessDeadlinePerson || clock.Due.Sub(clock.Requested) != 10*time.Hour {
			t.Fatalf("Dana's ten hours became %+v", clock)
		}
		world.playDueCapacityTurns(ctx, t, clock.Requested, turns)
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}

		// Step 1 and step 3: two cuts, each with its line and why, on both devices.
		want := []string{
			"Cut: OAuth login → later; 40 min behind · " + oauthWhy,
			"Cut: Account page → later; 19 min behind · " + accountWhy,
		}
		app.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
		phone.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
		for _, view := range []*dueHostView{app, phone} {
			if lines := dueCutLines(t, view.eventsOf(sidecar.HarnessEventPlanCut)); !slices.Equal(lines, want) {
				t.Fatalf("the %s showed the cuts %q, want %q", view.name, lines, want)
			}
		}
		terminal := desk.terminal(ctx, t, "", "harness", "deadline", agentName)
		for _, line := range want {
			if strings.Count(terminal, line) != 1 {
				t.Fatalf("the terminal's card does not show %q once:\n%s", line, terminal)
			}
		}

		// The agent is asked to cut at minute 121 and at half time, and never else.
		calls := laptop.model.Calls()
		if len(calls) != len(turns) || laptop.model.Remaining() != 0 {
			t.Fatalf("the model answered %d calls with %d turns left, want %d", len(calls), laptop.model.Remaining(), len(turns))
		}
		asked := map[int]string{overrun + 1: "The forecast is 40 min behind.", half + 1: "The forecast is 19 min behind."}
		for i, call := range calls {
			if call.Err != nil {
				t.Fatalf("model call %d failed: %v", i, call.Err)
			}
			shown := dueCapacityRequest(t, call)
			behind, cut := asked[i]
			if strings.Contains(shown, dueCutRequest) != cut || cut && !strings.Contains(shown, behind) {
				t.Fatalf("the request after turn %d at minute %d asked to cut: %t, want %t %q\n%s", i-1, turns[max(0, i-1)].minute, !cut, cut, behind, shown)
			}
		}

		// Step 2: as each step ends, what is left for the rest is measured again.
		// Dana's screen shows it at once. The agent reads it with its next turn,
		// since a report counts only once its own answer is on the record.
		readings := app.eventsOf(sidecar.HarnessEventDeadline)
		for turn, minutes := range map[int]int{firstReport: 275, formReport: 155, sessionReport: 48} {
			minute := turns[turn].minute
			if !slices.ContainsFunc(readings, func(event *sidecar.HarnessEvent) bool {
				var reading sidecar.HarnessDeadline
				var observed time.Time
				return event.Decode("deadline", &reading) && event.Decode("observed", &observed) && reading.RemainingMinutes == minutes &&
					int(observed.Sub(clock.Requested)/time.Minute) == minute
			}) {
				t.Errorf("at minute %d Dana's screen did not show %d min left for the first pass", minute, minutes)
			}
		}
		for turn, meter := range map[int]string{
			overrun:        "121 of 600 min · first pass 1 of 6 · about 275 min for it",
			quarter:        "150 of 600 min · first pass 2 of 5 · about 155 min for it",
			sessionOverrun: "222 of 600 min · first pass 2 of 5 · about 155 min for it",
			// The clock is past minute 420, where finalizing begins, so the forecast gives way to it.
			threeQuarters: "450 of 600 min · finalize",
			extension:     "460 of 720 min",
			movedQuarter:  "540 of 720 min",
		} {
			if shown := dueCapacityRequest(t, calls[turn+1]); !strings.Contains(shown, meter) {
				t.Errorf("the meter after turn %d at minute %d does not say %q\n%s", turn, turns[turn].minute, meter, shown)
			}
		}

		// Step 4 and the hold: the deadline moved once, by Dana's own act.
		if !strings.Contains(extended, "Extend by 2h0m0s for run "+agent.Run().Id().String()) {
			t.Fatalf("Dana's terminal confirmed another change:\n%s", extended)
		}
		due := clock.Due
		moves := 0
		for _, event := range app.eventsOf(sidecar.HarnessEventDeadline) {
			var reading sidecar.HarnessDeadline
			if !event.Decode("deadline", &reading) {
				t.Fatal("a deadline event carried no reading")
			}
			if !reading.Due.Equal(due) {
				moves++
				due = reading.Due
			}
			if reading.Source != sidecar.HarnessDeadlinePerson {
				t.Fatalf("the %s set the deadline", reading.Source)
			}
		}
		if moves != 1 || due.Sub(clock.Requested) != 12*time.Hour {
			t.Fatalf("the deadline moved %d times, to %s after the request", moves, due.Sub(clock.Requested))
		}
		card := app.card(t, agentId)
		if card.Clock.FirstReady.IsZero() || card.Clock.FirstCount != 4 || !card.Fit.Fits || len(card.Fit.Cuts) != 2 {
			t.Fatalf("the finished card is %+v", card)
		}
		world.checkRecord(ctx, t, phone.record, laptop, agent, calls, oauthWhy, accountWhy, "The forecast is 40 min behind.")
		checkDue16OffCriticalPath(ctx, t, world, app)
		app.says(t, closing, prompt, "OAuth login", oauthWhy, "Account page", accountWhy, "The sign-in works with passwords.")
		phone.says(t, closing, prompt, "OAuth login", oauthWhy, "Account page", accountWhy, "The sign-in works with passwords.")
		closing.Screens().Showed("laptop", "ur harness deadline", terminal)
		closing.Screens().Says("laptop", "ur harness deadline", want...)
		world.finish(ctx, t)
		qualification.completed = true
	})
}

// Dana's phone opens the laptop's signed run from the hosted vault: every
// request the model saw, the reminders and each cut's plan with why, exactly.
func (self *dueHostWorld) checkRecord(ctx context.Context, t testing.TB, reader *sidecar.SidecarRecord, host *dueHostDevice,
	agent sidecar.HarnessAgent, calls []*computetest.ScriptedCall, words ...string) {
	t.Helper()
	if err := flushCaseRecord(ctx, host.record); err != nil {
		t.Fatal(err)
	}
	view, rebuilt := userBot4Rebuild(ctx, t, reader, self.vaultId, agent.Run().Id(), host.id(), computetest.ScriptedModelDefaultName, len(calls))
	if len(rebuilt) != len(calls) {
		t.Fatalf("the signed run holds %d model calls, want %d", len(rebuilt), len(calls))
	}
	var text strings.Builder
	for i, call := range calls {
		// The signed digest names a large part by its reference. The rebuilt
		// request has each such part put back and checked, as the model read it.
		sent, sentErr := json.Marshal(call.Request)
		signed, signedErr := json.Marshal(rebuilt[i].Request)
		if err := errors.Join(sentErr, signedErr); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(sent, signed) {
			t.Fatalf("signed call %d is not the request the model was sent: %s", i+1, dueFirstDifference(sent, signed))
		}
		if view.Calls[i].Body.GetReportedMicroUsd() != 0 {
			t.Fatalf("local call %d was charged", i+1)
		}
	}
	for _, node := range view.Nodes {
		if node.Body != nil {
			text.Write(node.Body.GetItem())
		}
	}
	for _, word := range words {
		if !strings.Contains(text.String(), word) {
			t.Fatalf("the signed run never says %q", word)
		}
	}
}

// Where the request the model was sent and the signed one first part.
func dueFirstDifference(sent, signed []byte) string {
	at := 0
	for at < min(len(sent), len(signed)) && sent[at] == signed[at] {
		at += 1
	}
	around := func(text []byte) []byte { return text[max(at-100, 0):min(at+300, len(text))] }
	return fmt.Sprintf("from byte %d, sent %q, signed %q", at, around(sent), around(signed))
}

// An overrun away from the critical path: the fit holds, so nothing is cut
// and nothing is asked of the agent.
func checkDue16OffCriticalPath(ctx context.Context, t testing.TB, world *dueHostWorld, app *dueHostView) {
	t.Helper()
	laptop := world.hosts["laptop"]
	agentId, err := app.view.NewAgent(fmt.Sprintf(`{"name":"dana-notes","model":%q}`, computetest.ScriptedModelDefaultName))
	if err != nil {
		t.Fatal(err)
	}
	agent := laptop.agent(t, agentId)
	defer func() {
		if err := app.view.Close(agentId); err != nil {
			t.Errorf("close the second agent: %v", err)
		}
	}()
	plan := &dueCapacityPlan{Goal: "Ship the export", Done: "The export parses", Deadline: "10 hours", FirstPass: []string{"notes", "export", "import"},
		Steps: []dueCapacityStep{
			{Id: "notes", Title: "Release notes", State: "doing", Estimate: 20, Makes: []string{"notes.json"}},
			{Id: "export", Title: "Export", State: "doing", Skeleton: true, Estimate: 90, Makes: []string{"export.json"}},
			{Id: "import", Title: "Import", State: "todo", Estimate: 90, After: []string{"export"}, Makes: []string{"import.json"}},
		}}
	turns := []*dueCapacityTurn{
		{minute: 0, name: sidecar.AgentToolWorkPlan, args: plan.json(t)},
		{minute: 31, name: "ls", args: `{}`},
		{minute: 32, text: "The notes take longer, the export is on time."},
	}
	const prompt = "Ship the export in 10 hours."
	seen := len(laptop.model.Calls())
	scriptDueCapacityTurns(t, laptop.model, "due16-notes", prompt, turns)
	cuts := len(app.eventsOf(sidecar.HarnessEventPlanCut))
	if err := app.view.Prompt(agentId, prompt); err != nil {
		t.Fatal(err)
	}
	select {
	case <-turns[0].stall.Reached():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	card := app.card(t, agentId)
	world.playDueCapacityTurns(ctx, t, card.Clock.Requested, turns)
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	calls := laptop.model.Calls()[seen:]
	if len(calls) != len(turns) {
		t.Fatalf("the second agent made %d model calls, want %d", len(calls), len(turns))
	}
	for i, call := range calls {
		if strings.Contains(dueCapacityRequest(t, call), dueCutRequest) {
			t.Fatalf("an overrun off the critical path asked for a cut at call %d", i)
		}
	}
	card = app.card(t, agentId)
	if !card.Fit.Fits || len(card.Fit.Cuts) != 0 || len(app.eventsOf(sidecar.HarnessEventPlanCut)) != cuts {
		t.Fatalf("an overrun off the critical path cut %+v", card.Fit)
	}
}

// The host reports of one run, newest last.
func (self *dueHostView) hostReports(run sidecar.Id) [][]sidecar.HarnessHostSample {
	var reports [][]sidecar.HarnessHostSample
	for _, event := range self.eventsOf(sidecar.HarnessEventHosts) {
		var id sidecar.Id
		if event.Decode("run", &id) && id == run {
			reports = append(reports, event.Hosts())
		}
	}
	return reports
}

// Wait until the run reported exactly hosts, with measured true of each one's
// sample, and return that report.
func (self *dueHostView) awaitHosts(ctx context.Context, t testing.TB, run sidecar.Id, what string,
	measured func(*dueHostDevice, *sidecar.HarnessHostSample) bool, hosts ...*dueHostDevice) []sidecar.HarnessHostSample {
	t.Helper()
	event := self.awaitWhere(ctx, t, what, func(event *sidecar.HarnessEvent) bool {
		var id sidecar.Id
		samples := event.Hosts()
		if event.Type != sidecar.HarnessEventHosts || !event.Decode("run", &id) || id != run || len(samples) != len(hosts) {
			return false
		}
		for _, host := range hosts {
			sample := dueHostSample(samples, host)
			if sample == nil || !measured(host, sample) {
				return false
			}
		}
		return true
	}, 1)[0]
	return event.Hosts()
}

// One host's part of a report, nil where it has none.
func dueHostSample(samples []sidecar.HarnessHostSample, host *dueHostDevice) *sidecar.HarnessHostSample {
	for i := range samples {
		if samples[i].SidecarId == host.id() {
			return &samples[i]
		}
	}
	return nil
}

// The sample a host's daemon keeps in Dana's vault, once it is not older than
// since, as reader's own replica of the vault shows it.
func (self *dueHostWorld) awaitHostStatus(ctx context.Context, t testing.TB, reader, host *dueHostDevice, since time.Time) *sidecar.HarnessHostSample {
	t.Helper()
	var status *sidecar.HarnessHostSample
	last := "nothing"
	defer func() {
		if status == nil {
			t.Logf("the last read of the %s's status answered %s, want one from %s on", host.name, last, since)
		}
	}()
	awaitPassiveVaultT3(t, ctx, "the "+host.name+"'s status in the vault", func(ctx context.Context) (bool, error) {
		read, err := reader.device.Sidecar().HarnessHostStatus(ctx, host.id())
		if err != nil {
			// Not written yet, or not yet here.
			if ctx.Err() == nil {
				last = err.Error()
			}
			return false, nil
		}
		if read.At.Before(since) {
			last = "one from " + read.At.String()
			return false, nil
		}
		status = read
		return true, nil
	})
	return status
}

// Dana's vault holds one status for each host and nothing else beside them.
// The agents repo, which a sponsored cloud agent also reads, holds none, and
// the agent's own status there says nothing of the machines.
func (self *dueHostWorld) checkHostStatusPlace(ctx context.Context, t testing.TB, reader *dueHostDevice, agent string, hosts ...*dueHostDevice) {
	t.Helper()
	client := reader.device.Sidecar().EvsClient()
	names := func(repoId sidecar.Id, path string) []string {
		t.Helper()
		listing, err := client.Repo(repoId).List(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
		if err != nil {
			t.Fatalf("list %q of repo %s: %v", path, repoId, err)
		}
		var names []string
		for _, entry := range listing.Entries {
			names = append(names, string(entry.Name))
		}
		slices.Sort(names)
		return names
	}
	var want []string
	for _, host := range hosts {
		want = append(want, host.id().String()+".json")
	}
	slices.Sort(want)
	if got := names(self.vaultId, "hosts"); !slices.Equal(got, want) {
		t.Fatalf("the vault's hosts/ holds %q, want %q", got, want)
	}
	if got := names(self.agentsRepoId, ""); slices.Contains(got, "hosts") {
		t.Fatalf("the agents repo holds host status among %q", got)
	}
	status, _, err := userProgramRead(ctx, client.Repo(self.agentsRepoId), "status/"+agent+".json")
	if err != nil {
		t.Fatalf("read the agent's status: %v", err)
	}
	for _, host := range hosts {
		if strings.Contains(string(status), host.host.reading().Model) {
			t.Fatalf("the agent's status describes the %s", host.name)
		}
	}
}

// DUE-17. Dana's agent on her laptop has helpers at work on her desktop and on
// build1, where she has sessions open. The run reports all three machines every five seconds over her own
// links, her apps show them, each keeps its latest sample in her vault, and
// no server is told a figure. The answer of a helper whose run is untainted
// leaves the run as it was, and a tainted one's keeps it to the laptop
// (Q-HARN-8, owner decision 1687).
func TestE2eUserDue17(t *testing.T) {
	const gib = int64(1024 * 1024 * 1024)
	qualification := readDueCapacityQualification(t, "DUE-17")
	closing := newDueCaseClose(t, "DUE-17")
	settings := defaultDueHostWorldSettings("dana-due17")
	settings.Closing = closing
	settings.Timeout = 10 * time.Minute
	settings.Agents = true
	// Every tool fits the model, those that launch and await helpers among them.
	settings.ContextWindow = 1024 * 1024
	desktop, build := defaultDueHostSettings("desktop"), defaultDueHostSettings("build1")
	desktop.Physical, desktop.Logical = 8, 8
	desktop.Memory, desktop.Available = 64*gib, 40*gib
	desktop.Accelerators = []sidecar.HarnessHostAccelerator{{Kind: "gpu", Model: "Synthetic GPU", Memory: 24 * gib}}
	build.Physical, build.Logical = 32, 64
	build.Memory, build.Available = 256*gib, 240*gib
	laptop := settings.Hosts[0]
	laptop.OnBattery, laptop.Battery, laptop.Thermal = true, .625, "fair"
	settings.Hosts = append(settings.Hosts, desktop, build)
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		interval := sidecar.DefaultHarnessSettings().Hosts.SampleInterval
		// A report is due within the interval. The clock moves in ticks, and a
		// read over a link takes a moment of real time.
		const late = time.Second
		// Each machine's model and free memory are words and figures no other
		// value repeats, so a capture that holds one of them holds a report.
		// A host takes work only above its margin of free memory, a tenth of
		// all it has, so each keeps about what its settings give it.
		laptop, desktop, build1 := world.hosts["laptop"], world.hosts["desktop"], world.hosts["build1"]
		all := []*dueHostDevice{laptop, desktop, build1}
		// The laptop is warm, so it takes new work only below half its cores.
		loads := map[*dueHostDevice]float64{laptop: .4, desktop: .2, build1: .1}
		startLoads := maps.Clone(loads)
		for i, host := range all {
			model, available := world.private("DUE-17 "+host.name+" CPU"), host.host.reading().Available-int64(987_654_321+i*1_010_101)
			world.privacy.Forbid("DUE-17 "+host.name+" free memory", []byte(strconv.FormatInt(available, 10)))
			host.host.set(func(sample *sidecar.HarnessHostSample) {
				sample.Model, sample.Available, sample.Load = model, available, loads[host]
			})
			world.links.join(t, host.device.Sidecar())
		}
		closing.Plant(world.privacy, "DUE-17 plan goal", dueScoutGoal)
		desk := laptop.openDesk(ctx, t, "due17")
		app := newDueDeskView(t, "laptop", desk)
		app.registerKey(t)
		desk.skipReview(ctx, t)

		// Dana's list names both machines.
		var listed string
		awaitPassiveVaultT3(t, ctx, "Dana's list of her harnesses", func(context.Context) (bool, error) {
			var err error
			listed, err = app.view.Harnesses("{}")
			if err != nil && strings.Contains(err.Error(), sidecar.ErrMemberTeamScopeRefused.Error()) {
				// A list read while the configuration moves is discarded, and she refreshes it.
				return false, nil
			}
			return err == nil, err
		})
		for _, host := range []*dueHostDevice{desktop, build1} {
			if name := "device:" + host.id().String(); !strings.Contains(listed, `"`+name+`"`) {
				t.Fatalf("Dana's harnesses do not list the %s:\n%s", host.name, listed)
			}
		}
		// The laptop runs ur, so its agents have work done on a machine of hers only while she has a session open there
		// (owner decision 1666).
		app.openSessions(ctx, t, desktop, build1)
		app.forgetTasks(t)

		// What the laptop reads of itself for a while, beside what loads says it is at in between.
		fill := func(load float64) {
			t.Helper()
			laptop.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = load })
			world.sample(ctx, t, laptop)
		}
		const full = .95
		// A host has one sample interval to bring its status to the vault. A jump of the clock takes that away, and the host
		// then writes again with its next report. The five minutes of step 3 count from the statuses of this agent's run, so
		// the clock goes on by itself until each of hosts had the time for the one of its run's start.
		const agentName = "dana-survey"
		settle := func(name string, hosts ...*dueHostDevice) {
			t.Helper()
			if name != agentName {
				return
			}
			until := world.clock.Now().Add(interval)
			for _, host := range hosts {
				host.host.awaitMeasureFrom(ctx, t, until)
			}
		}
		var asked time.Time
		// Dana's agent with one helper for each of pages. The laptop is full while they start, so each goes to another
		// machine. A helper holds its machine at work until the test lets it answer.
		survey := func(name string, pages ...string) (*dueScouts, map[*dueHostDevice]*computetest.ScriptedStall) {
			t.Helper()
			var steps []dueCapacityStep
			for _, page := range pages {
				steps = append(steps, dueScoutStep(page, 1))
			}
			scouts := app.openScoutsWithin(ctx, t, laptop, name, "2 hours", all, steps...)
			settle(name, laptop)
			// What the agent's own call takes is measured on a quiet laptop first.
			world.sample(ctx, t, laptop)
			fill(full)
			asked = world.clock.Now()
			scouts.plan.release()
			at := map[*dueHostDevice]*computetest.ScriptedStall{}
			for _, page := range pages {
				host := scouts.host(ctx, t, page)
				if host == laptop || at[host] != nil {
					t.Fatalf("page %s went to the %s, which is full or has a page", page, host.name)
				}
				at[host] = scouts.helpers[host][page]
			}
			settle(name, slices.Collect(maps.Keys(at))...)
			fill(loads[laptop])
			return scouts, at
		}

		// Step 1: with work on all three, the run holds each one's whole report.
		scouts, helpers := survey(agentName, "desk-notes", "build-notes")
		agentId, run := scouts.id, scouts.agent.Run().Id()
		if helpers[desktop] == nil || helpers[build1] == nil {
			t.Fatalf("the helpers are not on the desktop and build1: %v", slices.Collect(maps.Keys(helpers)))
		}
		// Each daemon keeps its host's sample at its run's start. A helper's run is its machine's own. What a helper
		// takes there is measured before any other work comes.
		kept := map[*dueHostDevice]time.Time{}
		for _, host := range all {
			since := world.started
			if host != laptop {
				since = asked
				world.sample(ctx, t, host)
			}
			status := world.awaitHostStatus(ctx, t, laptop, host, since)
			kept[host] = status.At
			if status.Load != startLoads[host] || status.Model != host.host.reading().Model {
				t.Errorf("the vault holds %+v for the %s at its run's start", status, host.name)
			}
		}
		working := world.clock.Now()
		asSet := func(host *dueHostDevice, sample *sidecar.HarnessHostSample) bool { return sample.Load == loads[host] }
		first := app.awaitHosts(ctx, t, run, "a report of all three hosts", func(host *dueHostDevice, sample *sidecar.HarnessHostSample) bool {
			return asSet(host, sample) && !sample.At.Before(working)
		}, all...)
		for _, host := range all {
			got := dueHostSample(first, host)
			want := host.host.reading()
			want.SidecarId, want.At, want.Foreground = got.SidecarId, got.At, got.Foreground
			// How fast its model began to answer is the Harness's own figure.
			want.FirstToken, want.SoloFirstToken = got.FirstToken, got.SoloFirstToken
			if !reflect.DeepEqual(*got, want) {
				t.Errorf("the %s was reported as %+v, want %+v", host.name, *got, want)
			}
			if since := got.At.Sub(working); since > interval+late {
				t.Errorf("the %s was first reported %s after its work began", host.name, since)
			}
		}
		// Also: only the desktop has a GPU, and the others report none.
		if len(dueHostSample(first, desktop).Accelerators) != 1 || dueHostSample(first, laptop).Accelerators != nil || dueHostSample(first, build1).Accelerators != nil {
			t.Fatalf("the hosts reported the accelerators of %+v", first)
		}

		// Step 2: build1's new load is in its next report and on both screens.
		loads[build1] = .8
		build1.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = loads[build1] })
		changed := world.clock.Now()
		loaded := app.awaitHosts(ctx, t, run, "build1 at 80%", asSet, all...)
		if since := dueHostSample(loaded, build1).At.Sub(changed); since > interval+late {
			t.Fatalf("build1's load was reported %s after it changed", since)
		}
		// 35.6 of 53 cores: 4 physical and 4 threads, 8, and 32 physical and 32
		// threads, a thread counting as a quarter of a core.
		lines := []string{"CPU 67% on 3 hosts"}
		for _, host := range all {
			sample := host.host.reading()
			lines = append(lines, fmt.Sprintf("Host %s · CPU %.0f%% · memory %d of %d MiB", host.id(), sample.Load*100,
				(sample.Total-sample.Available)>>20, sample.Total>>20))
		}
		lines = append(lines, fmt.Sprintf("Storage workspace · %d of %d MiB", (512*gib-384*gib)>>20, 512*gib>>20))
		card := strings.Join(app.card(t, agentId).Lines(), "\n")
		terminal := desk.terminal(ctx, t, "", "harness", "deadline", agentName)
		for _, line := range lines {
			if !strings.Contains(card, line) || !strings.Contains(terminal, line) {
				t.Errorf("the run's page or terminal does not show %q:\n%s\n\n%s", line, card, terminal)
			}
		}

		// One read of the desktop fails, and the next one is back.
		qualification.refuseLink(ctx, t, world, desktop, func(refused time.Time) {
			app.awaitHosts(ctx, t, run, "the desktop again after a failed read", func(host *dueHostDevice, sample *sidecar.HarnessHostSample) bool {
				return asSet(host, sample) && sample.At.After(refused)
			}, all...)
		})

		// Step 3: though each host was read every five seconds since, it is not written again before five minutes have
		// passed.
		for _, host := range all {
			if reads := host.host.callsOf(dueHostCallMeasure); !reads[len(reads)-1].At.After(kept[host]) {
				t.Errorf("the %s was not read again after its first status", host.name)
			}
		}
		// Go to each host's next write and no further, the earliest first. A
		// write has one sample interval, which a jump past it would take away.
		byWrite := slices.SortedFunc(slices.Values(all), func(a, b *dueHostDevice) int { return kept[a].Compare(kept[b]) })
		for _, host := range byWrite {
			world.clock.AdvanceTo(kept[host].Add(sidecar.DefaultHarnessSettings().Hosts.WriteInterval))
			status := world.awaitHostStatus(ctx, t, laptop, host, kept[host].Add(time.Nanosecond))
			// The five minutes lie between the writes. Each holds a read that took a moment longer or shorter to begin, and the
			// read before this one is a whole sample interval earlier.
			if since := status.At.Sub(kept[host]); since < sidecar.DefaultHarnessSettings().Hosts.WriteInterval-late || status.Load != loads[host] {
				t.Errorf("the %s's status followed after %s at load %v", host.name, since, status.Load)
			}
		}
		world.checkHostStatusPlace(ctx, t, laptop, agentName, all...)

		// The desktop's helper answers, while build1's works on.
		helpers[desktop].Release()
		app.awaitWhere(ctx, t, "the desktop's answer in the agent's queue", func(event *sidecar.HarnessEvent) bool {
			var queued []string
			return event.Type == sidecar.HarnessEventQueueUpdate && event.Agent == agentId && event.Decode("steering", &queued) && len(queued) == 1
		}, 1)
		if scouts.agent.Run().Tainted() {
			t.Fatal("the answer of an untainted helper on the desktop tainted the run")
		}

		// Also: the desktop sleeps. The others report on, and nothing more is
		// placed on it.
		desktop.host.sleep(true)
		world.links.sleep(desktop.id(), true)
		asleep := world.clock.Now()
		before := len(desktop.model.Calls())
		app.awaitHosts(ctx, t, run, "a report without the desktop", func(host *dueHostDevice, sample *sidecar.HarnessHostSample) bool {
			return asSet(host, sample) && sample.At.After(asleep.Add(interval))
		}, laptop, build1)
		more, moreHelpers := survey("dana-more", "more-notes")
		if moreHelpers[build1] == nil {
			t.Fatal("with the desktop asleep the next page did not go to build1")
		}
		more.finish(ctx, t, app, laptop)
		if calls := len(desktop.model.Calls()); calls != before {
			t.Fatalf("the sleeping desktop's model was called %d times", calls-before)
		}
		for _, samples := range app.hostReports(run) {
			if sample := dueHostSample(samples, desktop); sample != nil && sample.At.After(asleep.Add(late)) {
				t.Fatalf("the desktop was reported at %s, asleep since %s", sample.At, asleep)
			}
		}

		// Beside it: a helper on build1 whose run took in a stranger's words. Its answer taints the run that hears it,
		// which asks no other machine from then on (QD-2069), so its page shows the laptop alone.
		outside, outsideHelpers := survey("dana-outside", "outside-notes")
		if outsideHelpers[build1] == nil {
			t.Fatal("with the desktop asleep the page of outside words did not go to build1")
		}
		outsideRun := outside.agent.Run().Id()
		app.awaitHosts(ctx, t, outsideRun, "a report of both hosts before the answer", asSet, laptop, build1)
		var helper string
		app.awaitWhere(ctx, t, "the helper that dana-outside started", func(event *sidecar.HarnessEvent) bool {
			return event.Type == sidecar.HarnessEventAgentSpawned && event.Agent == outside.id && event.Decode("child", &helper)
		}, 1)
		if err := build1.agent(t, helper).Run().Taint(ctx, sidecar.RunTaintUntrustedData); err != nil {
			t.Fatal(err)
		}
		outsideHelpers[build1].Release()
		app.awaitWhere(ctx, t, "the tainted answer in the agent's queue", func(event *sidecar.HarnessEvent) bool {
			var queued []string
			return event.Type == sidecar.HarnessEventQueueUpdate && event.Agent == outside.id && event.Decode("steering", &queued) && len(queued) == 1
		}, 1)
		heard := world.clock.Now()
		if !outside.agent.Run().Tainted() || scouts.agent.Run().Tainted() {
			t.Fatalf("after a tainted answer its reader's run is tainted %t, and the other agent's %t", outside.agent.Run().Tainted(), scouts.agent.Run().Tainted())
		}
		app.awaitHosts(ctx, t, outsideRun, "a report of the laptop alone after a tainted answer", func(host *dueHostDevice, sample *sidecar.HarnessHostSample) bool {
			return asSet(host, sample) && sample.At.After(heard)
		}, laptop)
		outside.finish(ctx, t, app, laptop)

		// Step 4: the run ends, and with it the reports of every host. Each
		// status then in the vault is newer than its machine's last work.
		ending := world.clock.Now()
		scouts.finish(ctx, t, app, laptop)
		ended := world.clock.Now()
		for _, host := range []*dueHostDevice{laptop, build1} {
			if status := world.awaitHostStatus(ctx, t, laptop, host, ending); status.Load != loads[host] {
				t.Errorf("the vault holds load %v for the %s at its run's end", status.Load, host.name)
			}
		}
		world.clock.Advance(time.Minute)

		// The next run reports again, from its own start.
		restarted := world.clock.Now()
		next, nextHelpers := survey("dana-recheck", "notes-again")
		if nextHelpers[build1] == nil {
			t.Fatal("the next run's page did not go to build1")
		}
		app.awaitHosts(ctx, t, next.agent.Run().Id(), "the next run's report of both hosts", asSet, laptop, build1)
		for _, host := range []*dueHostDevice{laptop, build1} {
			for _, read := range host.host.callsOf(dueHostCallMeasure) {
				if read.At.After(ended.Add(interval)) && read.At.Before(restarted) {
					t.Errorf("the %s was read at %s, between the runs", host.name, read.At)
				}
			}
		}
		if reports := app.hostReports(run); dueHostSample(reports[len(reports)-1], laptop).At.After(ended) {
			t.Errorf("the ended run reported at %s", dueHostSample(reports[len(reports)-1], laptop).At)
		}
		next.finish(ctx, t, app, laptop)

		// Each agent's plan, its next turn and its last words. On the other machines, the words that open the session and
		// one answer for each page.
		for host, want := range map[*dueHostDevice]int{laptop: 12, desktop: 2, build1: 5} {
			if calls := len(host.model.Calls()); calls != want {
				t.Errorf("the %s's model was called %d times, want %d", host.name, calls, want)
			}
		}
		// No request to a model carries a figure, only the person's screens do.
		for _, machine := range all {
			for i, call := range machine.model.Calls() {
				data, err := json.Marshal(call.Request)
				if err != nil {
					t.Fatal(err)
				}
				for _, host := range all {
					if strings.Contains(string(data), host.host.reading().Model) {
						t.Errorf("model call %d on the %s was told the %s's CPU", i, machine.name, host.name)
					}
				}
			}
		}
		for _, one := range []*dueScouts{scouts, more, outside, next} {
			world.checkRecord(ctx, t, build1.record, laptop, one.agent, one.calls(laptop), one.end.text)
		}
		app.says(t, closing, scouts.end.text, scouts.id, more.id, outside.id, next.id)
		closing.Screens().Showed("laptop", "ur harness deadline", terminal)
		closing.Screens().Says("laptop", "ur harness deadline", lines...)
		world.finish(ctx, t)
		qualification.completed = true
	})
}

// What the model was last asked.
func dueLastRequest(t testing.TB, model *computetest.ScriptedModel) string {
	t.Helper()
	calls := model.Calls()
	if len(calls) == 0 {
		return "nothing"
	}
	return dueCapacityRequest(t, calls[len(calls)-1])
}

// The last count jobs the agent was told of, one id for each background call.
func dueJobIds(t testing.TB, model *computetest.ScriptedModel, count int) []string {
	t.Helper()
	calls := model.Calls()
	var ids []string
	messages := calls[len(calls)-1].Request.Messages
	for i := len(messages) - 1; i >= 0 && len(ids) < count; i-- {
		if messages[i].Role != sidecar.InferRoleTool {
			// The turn that asked for them, or the Harness's own note.
			continue
		}
		var view struct {
			Job    string `json:"job"`
			Status string `json:"status"`
		}
		// The last result carries the turn's meter after its own answer.
		if err := json.NewDecoder(strings.NewReader(messages[i].Text())).Decode(&view); err != nil || view.Job == "" || view.Status != "queued" && view.Status != "running" {
			t.Fatalf("a background command answered %s, %v", messages[i].Text(), err)
		}
		ids = append(ids, view.Job)
	}
	if len(ids) != count {
		t.Fatalf("the agent was told of %d jobs, want %d", len(ids), count)
	}
	slices.Reverse(ids)
	return ids
}

// A turn that waits for the count jobs started just before it.
func dueJobWaitTurn(t testing.TB, model *computetest.ScriptedModel, count int) *dueCapacityTurn {
	return &dueCapacityTurn{name: sidecar.HarnessToolJobWait, args: "{}", late: func() string {
		args, err := json.Marshal(map[string]any{"ids": dueJobIds(t, model, count), "mode": "all", "timeout_ms": (30 * time.Minute).Milliseconds()})
		if err != nil {
			t.Fatal(err)
		}
		return string(args)
	}}
}

// A turn of background commands, all in one answer.
func dueShellTurn(t testing.TB, prefix string, commands ...string) *dueCapacityTurn {
	t.Helper()
	turn := &dueCapacityTurn{}
	for i, command := range commands {
		args, err := json.Marshal(map[string]any{"command": command, "background": true, "timeout_s": 3600})
		if err != nil {
			t.Fatal(err)
		}
		turn.calls = append(turn.calls, &computetest.ScriptedToolCall{Id: fmt.Sprintf("%s-%03d", prefix, i), Name: "bash", Arguments: string(args)})
	}
	return turn
}

// The turn's calls over several turns. The record keeps a turn as one item of
// at most 16 KiB, and a run ends where a turn of small calls passes that.
func (self *dueCapacityTurn) split() []*dueCapacityTurn {
	const callCount = 50
	var turns []*dueCapacityTurn
	for calls := range slices.Chunk(self.calls, callCount) {
		turns = append(turns, &dueCapacityTurn{calls: calls})
	}
	return turns
}

// One drive's writes pay for less than 500 helpers' folds, so the store has the
// drives of a small cluster.
func (self *dueHostWorld) fundWrites(t testing.TB) {
	t.Helper()
	self.world.AllotWrites(t, worldWriteBudgetOf(16))
}

// DUE-18, steps 1 to 4. Dana gives an agent on build1, her 32-core enclave, 200
// test shards and a build. The host's own load, memory and storage decide what
// starts, each wait says what it is for, and the fixed counts only cap it. Its
// 500 helpers are in TestE2eUserDue18Helpers.
func TestE2eUserDue18(t *testing.T) {
	const gib = int64(1024 * 1024 * 1024)
	const cores, shardCount, targetCount = 32, 200, 64
	qualification := readDueCapacityQualification(t, "DUE-18")
	closing := newDueCaseClose(t, "DUE-18")
	shell := newDueHostShell(t, "link", "tests", "build", "suite", "tools")
	shell.lateBegins, shell.quiet = true, time.Minute
	build := defaultDueHostSettings("build1")
	build.Physical, build.Logical = cores, cores
	build.Memory, build.Available = 256*gib, 240*gib
	settings := defaultDueHostWorldSettings("dana-due18")
	settings.Closing = closing
	// The close holds the case to a P0 test's five minutes. One that takes longer still ends, with the time of each part
	// in its log.
	settings.Timeout = 9 * time.Minute
	settings.Hosts = append(settings.Hosts, build)
	settings.ContextWindow = 1024 * 1024
	settings.Configure = func(host string, settings *sidecar.SidecarSettings) {
		if host == build.Name {
			if err := settings.Harness.SetContainerForTest(shell); err != nil {
				t.Fatal(err)
			}
		}
	}
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		// build1 reads its paths again after hundreds of pushes, and is answered all of them again
		world.privacy.HoldChunks()
		worldStart := time.Now()
		logTime := func(step string) { t.Logf("%s by %s", step, time.Since(worldStart).Round(time.Second)) }
		world.fundWrites(t)
		laptop, build1 := world.hosts["laptop"], world.hosts["build1"]
		shard := func(i int) string { return fmt.Sprintf("shard-%03d", i) }
		output := world.private("DUE-18 test output")
		shell.file(t, "link/Makefile", "link:\n\t@../bin/work link link\n", 0o644)
		for i := range shardCount + 5 {
			shell.file(t, fmt.Sprintf("shards/%03d/Makefile", i), fmt.Sprintf("test:\n\t@../../bin/work tests %s\n\t@echo '%s ok'\n", shard(i), output), 0o644)
		}
		targets := func(directory, gate, goal string) {
			names := make([]string, targetCount)
			for i := range names {
				names[i] = fmt.Sprintf("%s-%02d", gate, i)
			}
			list := strings.Join(names, " ")
			shell.file(t, directory+"/Makefile", fmt.Sprintf("%s: %s\n%s:\n\t@../bin/work %s $@\n.PHONY: %s %s\n", goal, list, list, gate, goal, list), 0o644)
		}
		targets("app", "build", "build")
		targets("suite", "suite", "check")
		shell.file(t, "tools/plain", "#!/bin/bash\necho \"threads $GOMAXPROCS $OMP_NUM_THREADS $CARGO_BUILD_JOBS $CMAKE_BUILD_PARALLEL_LEVEL\"\nexec ../bin/work tools plain\n", 0o755)
		shell.measuredBy(build1.host, func(line string) dueShellUse {
			switch {
			case strings.Contains(line, "make link"):
				return dueShellUse{Memory: 40 * gib, Cores: 1}
			case strings.Contains(line, "cd shards/"):
				// A shard mostly waits.
				return dueShellUse{Memory: gib, Cores: .25}
			}
			return dueShellUse{Memory: 2 * gib, Cores: 1}
		})

		desk := laptop.openDesk(ctx, t, "due18")
		app := newDueDeskView(t, "laptop", desk)
		app.registerKey(t)
		desk.skipReview(ctx, t)
		world.links.join(t, laptop.device.Sidecar())
		world.links.join(t, build1.device.Sidecar())
		app.manage(t, build1)
		if asked := desk.unlock.linked(); len(asked) != 1 {
			t.Errorf("the laptop's daemon asked Dana to unlock for %q, not once for build1", asked)
		}

		shardCommand := func(i int) string { return fmt.Sprintf("cd shards/%03d && make test", i) }
		var first, all []string
		for i := range 4 {
			first = append(first, shardCommand(shardCount+1+i))
		}
		for i := range shardCount {
			all = append(all, shardCommand(i))
		}
		const link = "cd link && make link"
		measured, measuredWait := dueShellTurn(t, "measure", link, shardCommand(shardCount)), dueJobWaitTurn(t, build1.model, 2)
		tight, tightWait := dueShellTurn(t, "tight", append([]string{link}, first...)...), dueJobWaitTurn(t, build1.model, 1+len(first))
		shards, shardsWait := dueShellTurn(t, "shard", all...).split(), dueJobWaitTurn(t, build1.model, shardCount)
		builds, buildsWait := dueShellTurn(t, "build", "cd app && make build", "cd suite && make check", "cd tools && ./plain"), dueJobWaitTurn(t, build1.model, 3)
		end := &dueCapacityTurn{text: "Every shard passed."}
		planned := duePlanTurn(t, "Run the checkout suite", "Every shard passes", "Run every shard and the build", 40)
		turns := slices.Concat([]*dueCapacityTurn{planned, measured, measuredWait, tight, tightWait}, shards,
			[]*dueCapacityTurn{shardsWait, builds, buildsWait, end})
		prompt := "Run the checkout suite. " + world.private("DUE-18 prompt")
		scriptDueCapacityTurns(t, build1.model, "due18", prompt, turns)
		agentId := app.launch(ctx, t, build1, "dana-checkout", prompt, sidecar.AgentToolWorkPlan, "bash", sidecar.HarnessToolJobWait)
		agent := build1.agent(t, agentId)

		// A link never measured runs alone until its first sample. The shard is
		// then admitted by the largest peak of like work, and measured itself.
		began := func(names ...string) func(*dueShellState) bool {
			return func(state *dueShellState) bool {
				return !slices.ContainsFunc(names, func(name string) bool { return state.Begun[name] == 0 })
			}
		}
		planned.await(ctx, t, "its plan")
		planned.release()
		measured.await(ctx, t, "its first commands")
		measured.release()
		shell.await(ctx, t, "a first command", func(state *dueShellState) bool { return len(state.Threads) == 1 })
		world.sample(ctx, t, build1)
		shell.await(ctx, t, "the link and a shard", began("link", shard(shardCount)))
		world.sample(ctx, t, build1)
		measuredWait.await(ctx, t, "the wait for its first commands")
		measuredWait.release()
		// Another program of Dana's takes 170 GiB. What a host loses while one
		// piece of work runs alone counts as that work's, so it comes while two
		// measured ones run, before the agent's next turn.
		build1.host.set(func(sample *sidecar.HarnessHostSample) { sample.Available = 70 * gib })
		world.sample(ctx, t, build1)
		shell.release(t, "link", 1)
		shell.release(t, "tests", 1)

		// The laptop loses its link to build1, whose agent works on regardless.
		tight.await(ctx, t, "the link and four shards")
		qualification.dropLinks(t, world, build1, func() { app.manage(t, build1) })

		// Also: each kind counts by its measured peak. With 44 GiB of room the
		// 40 GiB link waits for memory, and the shards behind it go first.
		world.sample(ctx, t, build1)
		tight.release()
		shell.await(ctx, t, "four shards past the link", began(shard(shardCount+1), shard(shardCount+2), shard(shardCount+3), shard(shardCount+4)))
		app.awaitWhere(ctx, t, "the link waiting for build1's memory", func(event *sidecar.HarnessEvent) bool {
			return dueHostWait(event, "host "+build1.id().String()+": memory") && event.Wait().CallId == tight.calls[0].Id
		}, 1)
		if state, _, _ := shell.state(); state.Begun["link"] != 1 {
			t.Fatal("the link started without room for its measured peak")
		}
		shell.release(t, "tests", len(first))
		build1.host.set(func(sample *sidecar.HarnessHostSample) { sample.Available = 240 * gib })
		world.sample(ctx, t, build1)
		shell.await(ctx, t, "the link once there is room", func(state *dueShellState) bool { return state.Begun["link"] == 2 })
		shell.release(t, "link", 1)
		tightWait.await(ctx, t, "the wait for the link")
		tightWait.release()

		// Step 1: shards start until one runs on each of the 32 cores.
		shards[0].await(ctx, t, "the first of its 200 shards")
		world.sample(ctx, t, build1)
		shell.resetPeak()
		for _, turn := range shards {
			turn.await(ctx, t, "its 200 shards")
			turn.release()
		}
		full := func(state *dueShellState) bool { return len(state.Threads) == cores }
		shell.await(ctx, t, "32 shards", full)
		shardsWait.await(ctx, t, "the wait for the shards")
		shardsWait.release()
		passed := 0
		// Let some shards end while the host can't take more, and see that none starts.
		hold := func(resource string, count int, set func(*sidecar.HarnessHostSample)) {
			t.Helper()
			before, _, _ := shell.state()
			waits := app.hostWaits(build1, resource)
			var normal sidecar.HarnessHostSample
			build1.host.set(func(sample *sidecar.HarnessHostSample) {
				normal = *sample
				normal.Volumes = slices.Clone(sample.Volumes)
				set(sample)
			})
			world.sample(ctx, t, build1)
			if resource != "CPU" {
				app.awaitHostWaits(ctx, t, build1, resource, waits, shardCount-cores-passed)
			} else if waits < shardCount-cores {
				t.Fatalf("%d of %d queued shards wait for build1's CPU", waits, shardCount-cores)
			}
			shell.release(t, "tests", count)
			shell.await(ctx, t, "shards that go on and end", func(state *dueShellState) bool { return len(state.running()) == cores-count })
			world.sample(ctx, t, build1)
			state, _, _ := shell.state()
			if len(state.Commands) != len(before.Commands) || len(state.running()) != cores-count {
				t.Fatalf("with no %s to spare build1 started %d more shards", resource, len(state.Commands)-len(before.Commands))
			}
			build1.host.set(func(sample *sidecar.HarnessHostSample) { *sample = normal })
			world.sample(ctx, t, build1)
			shell.await(ctx, t, "32 shards again", full)
			passed += count
		}
		app.awaitHostWaits(ctx, t, build1, "CPU", 0, shardCount-cores)
		// Step 2, and the memory and storage holds.
		hold("CPU", 4, func(sample *sidecar.HarnessHostSample) { sample.Load = .95 })
		hold("memory", 2, func(sample *sidecar.HarnessHostSample) { sample.Available = 25 * gib })
		hold("storage", 2, func(sample *sidecar.HarnessHostSample) { sample.Volumes[0].Free = sample.Volumes[0].Total / 11 })

		// Step 4: a memory warning stops the youngest shard at once and starts none.
		shell.release(t, "tests", 1)
		passed++
		before := shell.await(ctx, t, "one more shard", func(state *dueShellState) bool {
			return full(state) && len(state.Ended) == len(first)+1+passed+1
		})
		youngest := before.running()[cores-1]
		if warned := build1.host.pressure(true); warned != 1 {
			t.Fatalf("%d watches took build1's memory warning", warned)
		}
		stopped := shell.await(ctx, t, "a stopped shard", func(state *dueShellState) bool { return state.Commands[youngest.Started].Ended })
		if !stopped.Commands[youngest.Started].Killed || len(stopped.Commands) != len(before.Commands) {
			t.Fatalf("the warning stopped %+v and started %d", stopped.Commands[youngest.Started], len(stopped.Commands)-len(before.Commands))
		}
		app.awaitWhere(ctx, t, "the stopped shard queued again", func(event *sidecar.HarnessEvent) bool {
			var call, status string
			var revision int
			return event.Type == sidecar.HarnessEventJobUpdate && event.Decode("status", &status) && status == "queued" && event.Decode("call", &call) &&
				event.Decode("revision", &revision) && revision > 1 && strings.HasPrefix(call, "shard-")
		}, 1)
		build1.host.pressure(false)
		world.sample(ctx, t, build1)
		shell.await(ctx, t, "32 shards after the warning", full)
		shell.release(t, "tests", 2*shardCount)
		builds.await(ctx, t, "the build")
		state, _, _ := shell.state()
		killed := map[string]int{}
		for _, command := range state.Commands {
			if command.Killed {
				killed[command.Line]++
			}
		}
		if state.Peak > cores || len(killed) == 0 || killed[youngest.Line] == 0 {
			t.Fatalf("%d shards ran at once on %d cores, and the warning stopped %v", state.Peak, cores, killed)
		}
		for i := range shardCount {
			if state.Ended[shard(i)] != 1 || state.Begun[shard(i)] != 1+killed[shardCommand(i)] {
				t.Fatalf("%s began %d times and ended %d times, stopped %d times", shard(i), state.Begun[shard(i)], state.Ended[shard(i)], killed[shardCommand(i)])
			}
		}

		// Step 3: the build and the test runner share the host's 32 tokens, and
		// a tool that can't share gets the one thread it holds.
		shell.resetPeak()
		builds.release()
		shell.await(ctx, t, "32 threads of three tools", full)
		shell.release(t, "build", targetCount/2)
		shell.release(t, "suite", targetCount/2)
		shell.await(ctx, t, "both tools at work", func(state *dueShellState) bool {
			return full(state) && slices.ContainsFunc(state.Threads, func(thread dueShellThread) bool { return thread.gate == "build" || thread.gate == "suite" })
		})
		shell.release(t, "build", targetCount/2)
		shell.release(t, "suite", targetCount/2)
		shell.release(t, "tools", 1)
		buildsWait.await(ctx, t, "the wait for the build")
		buildsWait.release()
		end.await(ctx, t, "its last words")
		if state, _, _ := shell.state(); state.Peak != cores {
			t.Fatalf("the build, the test runner and the tool ran %d threads at once, want all %d", state.Peak, cores)
		}
		if shown := dueCapacityRequest(t, build1.model.Calls()[slices.Index(turns, end)]); !strings.Contains(shown, "threads 1 1 1 1") {
			t.Fatalf("the tool that can't share tokens did not get one thread:\n%s", shown)
		}

		end.release()
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		logTime("the agent idle")
		calls := slices.DeleteFunc(build1.model.Calls(), func(call *computetest.ScriptedCall) bool { return *call.Request.RunId != agent.Run().Id() })
		if len(calls) != len(turns) {
			t.Fatalf("Dana's agent made %d model calls, want %d", len(calls), len(turns))
		}
		world.checkRecord(ctx, t, laptop.record, build1, agent, calls, "Every shard passed.")
		logTime("the record read")
		checkDue18Shells(ctx, t, laptop, build1, app)
		if build1.model.Remaining() != 0 {
			t.Fatalf("%d of build1's scripted answers were never asked for", build1.model.Remaining())
		}
		logTime("the shells checked")
		app.says(t, closing, prompt, "Every shard passed.", "There is no shell here.")
		world.finish(ctx, t)
		logTime("the world scanned")
		qualification.completed = true
	})
}

// DUE-18, step 5. An agent on build1 launches 500 helpers at once. As many work
// as build1 has cores, and the others wait for a free agent.
func TestE2eUserDue18Helpers(t *testing.T) {
	const gib = int64(1024 * 1024 * 1024)
	const cores, helperCount = 32, 500
	qualification := readDueCapacityQualification(t, "DUE-18")
	closing := newDueCaseClose(t, "DUE-18")
	// its launches go one after another, each with its writes to the network's store, and take over three minutes (10.3's check 9)
	closing.settings.Close.Bound = 10 * time.Minute
	build := defaultDueHostSettings("build1")
	build.Physical, build.Logical = cores, cores
	build.Memory, build.Available = 256*gib, 240*gib
	settings := defaultDueHostWorldSettings("dana-due18")
	settings.Closing = closing
	settings.Timeout = 9 * time.Minute
	settings.Hosts = append(settings.Hosts, build)
	settings.ContextWindow = 1024 * 1024
	settings.Configure = func(host string, settings *sidecar.SidecarSettings) {
		if host == build.Name {
			// build1 has no container here, and a desktop has 200 of one run's agents at work (§53.7): it is set to the 32
			// that an enclave has
			settings.Harness.AgentDesktopConcurrentCount = cores
		}
	}
	// 500 helpers journal some ten thousand entries. Dana's daemons send them while the helpers work, not all at once when
	// she reads the run.
	settings.RunRecords = true
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		// each helper's device reads its paths again after hundreds of pushes, and is answered all of them again
		world.privacy.HoldChunks()
		worldStart := time.Now()
		logTime := func(step string) { t.Logf("%s by %s", step, time.Since(worldStart).Round(time.Second)) }
		world.fundWrites(t)
		laptop, build1 := world.hosts["laptop"], world.hosts["build1"]
		desk := laptop.openDesk(ctx, t, "due18")
		app := newDueDeskView(t, "laptop", desk)
		app.registerKey(t)
		desk.skipReview(ctx, t)
		world.links.join(t, laptop.device.Sidecar())
		world.links.join(t, build1.device.Sidecar())
		app.manage(t, build1)

		launches := &dueCapacityTurn{}
		helpers := make([]string, helperCount)
		for i := range helpers {
			helpers[i] = fmt.Sprintf("helper-%03d", i)
			launches.calls = append(launches.calls, &computetest.ScriptedToolCall{Id: "launch-" + helpers[i], Name: sidecar.HarnessToolAgentLaunch,
				Arguments: fmt.Sprintf(`{"name":%q,"model":%q,"instructions":"Answer as %s."}`, helpers[i], computetest.ScriptedModelDefaultName, helpers[i])})
		}
		waitArgs, err := json.Marshal(map[string]any{"agents": helpers, "mode": "all", "timeout_ms": (30 * time.Minute).Milliseconds()})
		if err != nil {
			t.Fatal(err)
		}
		helpersWait := &dueCapacityTurn{name: sidecar.HarnessToolAgentWait, args: string(waitArgs)}
		end := &dueCapacityTurn{text: "Every helper answered."}
		planned := duePlanTurn(t, "Ask the helpers", "Every helper answers", "Launch the helpers", 40)
		starts := launches.split()
		turns := slices.Concat([]*dueCapacityTurn{planned}, starts, []*dueCapacityTurn{helpersWait, end})
		prompt := "Ask 500 helpers at once. " + world.private("DUE-18 helpers prompt")
		scriptDueCapacityTurns(t, build1.model, "due18-helpers", prompt, turns)
		var held []*computetest.ScriptedStall
		for _, helper := range helpers {
			stall := computetest.NewScriptedStall(0)
			held = append(held, stall)
			if err := build1.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: "Answer as " + helper + "."},
				Text: []string{helper + " is done."}, Stall: stall}); err != nil {
				t.Fatal(err)
			}
		}
		agentId := app.launch(ctx, t, build1, "dana-helpers", prompt, sidecar.AgentToolWorkPlan, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait)
		agent := build1.agent(t, agentId)
		planned.await(ctx, t, "its plan")
		// The laptop loses its link to build1, whose agent works on regardless.
		qualification.dropLinks(t, world, build1, func() { app.manage(t, build1) })
		planned.release()

		// 32 helpers work at once, and the others wait for a free agent.
		reached := make(chan int, helperCount)
		for i, stall := range held {
			go func() {
				select {
				case <-stall.Reached():
					reached <- i
				case <-ctx.Done():
				}
			}()
		}
		for _, turn := range starts {
			turn.await(ctx, t, "its 500 helpers")
			turn.release()
		}
		helpersWait.await(ctx, t, "the wait for its helpers")
		logTime("all 500 helpers launched")
		helpersWait.release()
		working := func(count int) []int {
			t.Helper()
			var got []int
			for range count {
				select {
				case i := <-reached:
					got = append(got, i)
				case <-ctx.Done():
					t.Fatalf("%d helpers started, want %d: %v", len(got), count, ctx.Err())
				}
			}
			return got
		}
		atWork := working(cores)
		app.awaitWhere(ctx, t, "the other helpers waiting for an agent slot", func(event *sidecar.HarnessEvent) bool {
			record := event.Wait()
			return record != nil && record.Phase == sidecar.HarnessWaitPhaseStart && record.Row == "K-33" && record.Cause == sidecar.HarnessWaitAgent
		}, helperCount-cores)
		if len(reached) != 0 {
			t.Fatalf("%d helpers more than the backstop's %d started", len(reached), cores)
		}
		for _, i := range atWork[:4] {
			held[i].Release()
		}
		working(4)
		for _, stall := range held {
			stall.Release()
		}
		end.await(ctx, t, "its last words")
		end.release()
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		logTime("the agent idle")
		calls := slices.DeleteFunc(build1.model.Calls(), func(call *computetest.ScriptedCall) bool { return *call.Request.RunId != agent.Run().Id() })
		if len(calls) != len(turns) {
			t.Fatalf("Dana's agent made %d model calls, want %d", len(calls), len(turns))
		}
		world.checkRecord(ctx, t, laptop.record, build1, agent, calls, "Every helper answered.")
		logTime("the record read")
		if build1.model.Remaining() != 0 {
			t.Fatalf("%d of build1's scripted answers were never asked for", build1.model.Remaining())
		}
		app.says(t, closing, prompt, "Every helper answered.")
		world.finish(ctx, t)
		logTime("the world scanned")
		qualification.completed = true
	})
}

// Builds and test shards need a shell, and only the enclave offers one. An
// agent on Dana's laptop has no command to run them with.
func checkDue18Shells(ctx context.Context, t testing.TB, laptop, build1 *dueHostDevice, app *dueHostView) {
	t.Helper()
	agentId, err := app.view.NewAgent(fmt.Sprintf(`{"name":"dana-laptop","model":%q}`, computetest.ScriptedModelDefaultName))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.view.Close(agentId); err != nil {
			t.Errorf("close the laptop's agent: %v", err)
		}
	}()
	turns := []*dueCapacityTurn{{text: "There is no shell here."}}
	const prompt = "Run the suite on this laptop."
	scriptDueCapacityTurns(t, laptop.model, "due18-laptop", prompt, turns)
	if err := app.view.Prompt(agentId, prompt); err != nil {
		t.Fatal(err)
	}
	turns[0].await(ctx, t, "the laptop's model")
	turns[0].release()
	if err := laptop.agent(t, agentId).WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	offers := func(host *dueHostDevice) bool {
		return slices.ContainsFunc(host.model.Calls()[0].Request.Tools, func(tool *sidecar.InferTool) bool { return tool.Name == "bash" })
	}
	if offers(laptop) || !offers(build1) {
		t.Fatalf("a shell is offered on the laptop: %t, on build1: %t", offers(laptop), offers(build1))
	}
}

// A step the agent hands to a helper. It reads and answers yes or no, so the
// Harness may start it on any of Dana's hosts she has a session with.
func dueScoutStep(id string, estimate int) dueCapacityStep {
	return dueCapacityStep{Id: id, Title: "Read page " + id, State: "todo", Estimate: estimate, Makes: []string{}, Agent: &sidecar.AgentWorkLaunch{
		Model: computetest.ScriptedModelDefaultName, Instructions: dueScoutPrompt(id), Tools: []string{"read"},
		AnswerSchema: json.RawMessage(`{"type":"boolean"}`)}}
}

// What every scout plan is for, and its agent's last words.
const dueScoutGoal = "Every page is complete"

// What the helper of a scout step is asked.
func dueScoutPrompt(id string) string { return "Say whether page " + id + " is complete." }

// One agent of Dana's whose plan is all scout steps, and the helper answers
// each of its hosts holds for it.
type dueScouts struct {
	id    string
	agent sidecar.HarnessAgent
	plan  *dueCapacityTurn
	// The turn after the plan, once every step has a host.
	started *dueCapacityTurn
	end     *dueCapacityTurn
	steps   []string
	helpers map[*dueHostDevice]map[string]*computetest.ScriptedStall
}

// Open the agent on host and ask it for its plan. Every one of hosts can
// answer any step, so the test sees which one was given it.
func (self *dueHostView) openScouts(ctx context.Context, t testing.TB, host *dueHostDevice, name string, hosts []*dueHostDevice, steps ...dueCapacityStep) *dueScouts {
	t.Helper()
	return self.openScoutsAsked(ctx, t, host, name, "Read the pages with "+name+".", hosts, steps...)
}

// As openScouts, with a deadline of Dana's in her prompt. Without one a run
// gets twice its estimate, and a plan of short steps would miss that on a slow
// machine before it starts.
func (self *dueHostView) openScoutsWithin(ctx context.Context, t testing.TB, host *dueHostDevice, name, deadline string, hosts []*dueHostDevice, steps ...dueCapacityStep) *dueScouts {
	t.Helper()
	return self.openScoutsAsked(ctx, t, host, name, "Read the pages with "+name+" in "+deadline+".", hosts, steps...)
}

// The agent of openScouts, asked with prompt.
func (self *dueHostView) openScoutsAsked(ctx context.Context, t testing.TB, host *dueHostDevice, name, prompt string, hosts []*dueHostDevice, steps ...dueCapacityStep) *dueScouts {
	t.Helper()
	return self.openScoutsAfter(ctx, t, host, name, prompt, nil, hosts, steps...)
}

// As openScoutsAsked, for an agent that takes the turns of before ahead of its plan.
func (self *dueHostView) openScoutsAfter(ctx context.Context, t testing.TB, host *dueHostDevice, name, prompt string, before []*dueCapacityTurn, hosts []*dueHostDevice, steps ...dueCapacityStep) *dueScouts {
	t.Helper()
	agentId, err := self.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q}`, name, computetest.ScriptedModelDefaultName))
	if err != nil {
		t.Fatal(err)
	}
	plan := &dueCapacityPlan{Goal: dueScoutGoal, Done: "Each page was read", FirstPass: []string{"The pages are read"}, Deadline: "2 hours", Steps: steps}
	scouts := &dueScouts{id: agentId, agent: host.agent(t, agentId), helpers: map[*dueHostDevice]map[string]*computetest.ScriptedStall{}}
	scouts.plan = &dueCapacityTurn{name: sidecar.AgentToolWorkPlan, args: plan.json(t)}
	scouts.started = &dueCapacityTurn{name: "write", args: `{"path":"pages.json","content":"{}\n"}`}
	scouts.end = &dueCapacityTurn{text: dueScoutGoal + "."}
	scriptDueCapacityTurns(t, host.model, name, prompt, slices.Concat(before, []*dueCapacityTurn{scouts.plan, scouts.started}))
	// The answers come back as messages of the run, after the write's result. That result tells this agent's last words
	// from those of another one on this host, whose helpers' answers read the same.
	scouts.end.stall = computetest.NewScriptedStall(0)
	answered := &computetest.ScriptedMatch{AfterToolCallId: scouts.started.calls[0].Id, AfterUserText: "Child answer"}
	if err := host.model.Script(&computetest.ScriptedTurn{Match: answered, Text: []string{scouts.end.text},
		Stall: scouts.end.stall, Usage: &sidecar.InferUsage{InputTokens: 40, OutputTokens: 8}}); err != nil {
		t.Fatal(err)
	}
	for _, step := range steps {
		scouts.steps = append(scouts.steps, step.Id)
	}
	for _, one := range hosts {
		scouts.helpers[one] = map[string]*computetest.ScriptedStall{}
		for _, id := range scouts.steps {
			stall := computetest.NewScriptedStall(0)
			scouts.helpers[one][id] = stall
			if err := one.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: dueScoutPrompt(id)}, Text: []string{"true"},
				Stall: stall, Usage: &sidecar.InferUsage{InputTokens: 20, OutputTokens: 1}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := self.view.Prompt(agentId, prompt); err != nil {
		t.Fatal(err)
	}
	for _, turn := range before {
		turn.await(ctx, t, "a turn before its plan")
		turn.release()
	}
	scouts.plan.await(ctx, t, "its plan")
	return scouts
}

// What host's model was asked for this agent, in order.
func (self *dueScouts) calls(host *dueHostDevice) []*computetest.ScriptedCall {
	run := self.agent.Run().Id()
	return slices.DeleteFunc(host.model.Calls(), func(call *computetest.ScriptedCall) bool { return *call.Request.RunId != run })
}

// Wait until some host's model has the step, and return that host.
func (self *dueScouts) host(ctx context.Context, t testing.TB, step string) *dueHostDevice {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	got := make(chan *dueHostDevice, len(self.helpers))
	for host, helpers := range self.helpers {
		go func() {
			select {
			case <-helpers[step].Reached():
				got <- host
			case <-ctx.Done():
			}
		}()
	}
	select {
	case host := <-got:
		return host
	case <-ctx.Done():
		t.Fatalf("no host was given step %s: %v", step, ctx.Err())
		return nil
	}
}

// Let every helper answer, take the answers back and end the run.
func (self *dueScouts) finish(ctx context.Context, t testing.TB, app *dueHostView, host *dueHostDevice) {
	t.Helper()
	self.started.await(ctx, t, "the turn after its plan")
	for _, helpers := range self.helpers {
		for _, stall := range helpers {
			stall.Release()
		}
	}
	app.awaitWhere(ctx, t, "the helpers' answers in the agent's queue", func(event *sidecar.HarnessEvent) bool {
		var queued []string
		return event.Type == sidecar.HarnessEventQueueUpdate && event.Agent == self.id && event.Decode("steering", &queued) && len(queued) == len(self.steps)
	}, 1)
	self.started.release()
	self.end.await(ctx, t, "the helpers' answers")
	shown := dueLastRequest(t, host.model)
	if answers := strings.Count(shown, `Child answer`); answers != len(self.steps) {
		t.Fatalf("the agent was given %d answers of %d helpers:\n%s", answers, len(self.steps), shown)
	}
	self.end.release()
	if err := self.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	work := app.card(t, self.id)
	for _, step := range work.Steps {
		if step.State != sidecar.AgentWorkDone {
			t.Fatalf("step %s ended %s", step.Id, step.State)
		}
	}
}

// Dana has a session open on each of hosts from where app runs, which is what
// lets the Harness there place its own work on them.
func (self *dueHostView) openSessions(ctx context.Context, t testing.TB, hosts ...*dueHostDevice) {
	t.Helper()
	for _, host := range hosts {
		prompt := "Stand by on " + host.name + "."
		turn := &dueCapacityTurn{text: "Standing by."}
		scriptDueCapacityTurns(t, host.model, "stand-by-"+host.name, prompt, []*dueCapacityTurn{turn})
		self.manage(t, host)
		agentId := self.launch(ctx, t, host, "stand-by-"+host.name, prompt)
		turn.await(ctx, t, "its first words on the "+host.name)
		turn.release()
		agent := host.agent(t, agentId)
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		self.attach(ctx, t, host, agent)
	}
}

// DUE-19. An agent on build1 has steps its Harness may start elsewhere. They
// stay with their data while build1 has room, and go to build2 once build1 has
// been full for five seconds. The first pass's serial step goes to the
// fastest cores, and nothing goes to a host asleep or out of Dana's reach, nor
// away from build1 once the agent carries the private mark.
//
// This holds the placement of the plan's own steps. Test shards and the enclave
// the agent proposes are in TestE2eUserDue19Commands.
func TestE2eUserDue19(t *testing.T) {
	qualification := readDueCapacityQualification(t, "DUE-19")
	closing := newDueCaseClose(t, "DUE-19")
	settings := defaultDueHostWorldSettings("dana-due19")
	settings.Closing = closing
	settings.Agents = true
	// Only an agent that holds the tool to launch helpers has its plan's steps started.
	settings.ContextWindow = 1024 * 1024
	build1, build2 := defaultDueHostSettings("build1"), defaultDueHostSettings("build2")
	for _, host := range []*dueHostSettings{build1, build2} {
		host.Physical, host.Logical, host.Speed = 16, 16, 1
	}
	build2.Speed = 2
	settings.Hosts = []*dueHostSettings{build1, build2, defaultDueHostSettings("laptop"), defaultDueHostSettings("desktop")}
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		build1, build2 := world.hosts["build1"], world.hosts["build2"]
		for _, host := range world.hosts {
			world.links.join(t, host.device.Sidecar())
		}
		closing.Plant(world.privacy, "DUE-19 plan goal", dueScoutGoal)
		desk := build1.openDesk(ctx, t, "due19")
		desk.skipReview(ctx, t)
		app := newDueDeskView(t, "build1", desk)
		app.registerKey(t)
		app.openSessions(ctx, t, build2)
		both := []*dueHostDevice{build1, build2}
		load := func(host *dueHostDevice, load float64) {
			t.Helper()
			host.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = load })
			world.sample(ctx, t, host)
		}
		at := func(scouts *dueScouts, step string, want *dueHostDevice) {
			t.Helper()
			if host := scouts.host(ctx, t, step); host != want {
				t.Fatalf("step %s went to %s, want %s", step, host.name, want.name)
			}
		}

		// Both have room. The step that decides how long the first pass takes
		// goes to build2's faster cores, and the other stays with its data.
		first := app.openScouts(ctx, t, build1, "first-pages", both, dueScoutStep("one", 30), dueScoutStep("two", 10))
		first.plan.release()
		at(first, "one", build2)
		at(first, "two", build1)
		first.finish(ctx, t, app, build1)

		// Step 1: build1 is full. The step waits five seconds for it, then
		// goes to build2, and its answer comes back.
		second := app.openScouts(ctx, t, build1, "second-pages", both, dueScoutStep("three", 10))
		run := second.agent.Run().Id()
		qualification.refuseLink(ctx, t, world, build2, func(refused time.Time) {
			app.awaitHosts(ctx, t, run, "build2 again after a failed read", func(_ *dueHostDevice, sample *sidecar.HarnessHostSample) bool {
				return sample.At.After(refused)
			}, both...)
		})
		load(build1, .95)
		released := world.clock.Now()
		second.plan.release()
		at(second, "three", build2)
		waited := app.awaitWhere(ctx, t, "the end of the wait for build1", func(event *sidecar.HarnessEvent) bool {
			record := event.Wait()
			return record != nil && record.RunId == run && record.Row == "K-98" && record.Phase == sidecar.HarnessWaitPhaseEnd
		}, 1)[0].Wait()
		// the five seconds count from when the step asked for a host, after its plan was made and before it is shown to wait
		hold := sidecar.DefaultHarnessSettings().Hosts.LocalityWait
		if waited.Cause != sidecar.HarnessWaitHost || waited.On != "host "+build1.id().String()+": CPU" ||
			waited.Deadline.Before(released.Add(hold)) || waited.Deadline.After(waited.Started.Add(hold)) {
			t.Fatalf("the step waited for %+v, its plan released at %s", waited, released)
		}
		load(build1, .1)
		second.finish(ctx, t, app, build1)

		// An agent that has looked into Dana's vault carries its private mark.
		// Its step would take that to build2, so it stays with build1, which is
		// full past the five seconds while build2 has room.
		private := app.openScoutsAfter(ctx, t, build1, "private-pages", "Read the pages with private-pages in 2 hours.",
			[]*dueCapacityTurn{{name: sidecar.HarnessToolEvsList, args: fmt.Sprintf(`{"repo":%q,"path":""}`, world.vaultId)}}, both, dueScoutStep("private", 10))
		if marks, err := private.agent.Run().Marks(); err != nil || marks&sidecar.HarnessMarkPrivate == 0 {
			t.Fatalf("the look into the vault left the run the marks %v: %v\n%s", marks, err, dueLastRequest(t, build1.model))
		}
		answered := len(build2.model.Calls())
		load(build1, .95)
		heldWaits := app.hostWaits(build1, "CPU")
		private.plan.release()
		app.awaitHostWaits(ctx, t, build1, "CPU", heldWaits, 2)
		heldFrom := world.clock.Now()
		app.awaitWhere(ctx, t, "build1 full past the wait for it", func(event *sidecar.HarnessEvent) bool {
			sample := dueHostSample(event.Hosts(), build1)
			return sample != nil && sample.Load == .95 && sample.At.After(heldFrom.Add(hold))
		}, 1)
		load(build1, .1)
		at(private, "private", build1)
		private.finish(ctx, t, app, build1)
		if calls := len(build2.model.Calls()); calls != answered {
			t.Fatalf("build2 was given %d calls of an agent with the private mark", calls-answered)
		}

		// Also: build2 sleeps. With build1 full again the step waits for it,
		// and nothing reaches build2.
		third := app.openScouts(ctx, t, build1, "third-pages", both, dueScoutStep("four", 10))
		before := len(build2.model.Calls())
		build2.host.sleep(true)
		world.links.sleep(build2.id(), true)
		load(build1, .95)
		// The step stays here, so its helper waits for build1 as the agent does.
		waits := app.hostWaits(build1, "CPU")
		third.plan.release()
		app.awaitHostWaits(ctx, t, build1, "CPU", waits, 2)
		load(build1, .1)
		at(third, "four", build1)
		third.finish(ctx, t, app, build1)
		if calls := len(build2.model.Calls()); calls != before {
			t.Fatalf("the sleeping build2 was given %d calls", calls-before)
		}

		// Dana has no session with her laptop or her desktop from here, and
		// neither was given anything.
		for _, name := range []string{"laptop", "desktop"} {
			if calls := world.hosts[name].model.Calls(); len(calls) != 0 {
				t.Errorf("the %s was given %d calls", name, len(calls))
			}
		}
		for _, scouts := range []*dueScouts{first, second, private, third} {
			world.checkRecord(ctx, t, world.hosts["laptop"].record, build1, scouts.agent, scouts.calls(build1), scouts.end.text)
		}
		app.says(t, closing, first.end.text, first.id, second.id, private.id, third.id)
		world.finish(ctx, t)
		qualification.completed = true
	})
}

// Graham's bounds of a schedule: at least the critical path and the work each
// core gets, and at most their sum.
func dueScheduleBounds(critical, work, cores int) (int, int) {
	share := (work + cores - 1) / cores
	return max(critical, share), critical + share
}

// DUE-20. The same plan and deadline on one 16-core host, then on three. One
// host's schedule can't fit the first pass, so it is cut before anything is
// built. Three hosts' schedule is shorter and fits all of it. At run time a
// step goes to whichever host falls idle first.
//
// Every step here takes one core. TestE2eUserDue20Commands has builds that fill
// a host.
func TestE2eUserDue20(t *testing.T) {
	const cores, shardCount, shardMinutes, modelMinutes = 16, 48, 20, 30
	qualification := readDueCapacityQualification(t, "DUE-20")
	closing := newDueCaseClose(t, "DUE-20")
	settings := defaultDueHostWorldSettings("dana-due20")
	settings.Closing = closing
	settings.Agents = true
	// Only an agent that holds the tool to launch helpers has its plan's steps started.
	settings.ContextWindow = 1024 * 1024
	settings.Hosts = nil
	for _, name := range []string{"build1", "build2", "build3"} {
		host := defaultDueHostSettings(name)
		host.Physical, host.Logical = cores, cores
		settings.Hosts = append(settings.Hosts, host)
	}
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		build1, build2, build3 := world.hosts["build1"], world.hosts["build2"], world.hosts["build3"]
		all := []*dueHostDevice{build1, build2, build3}
		for _, host := range all {
			world.links.join(t, host.device.Sidecar())
		}
		closing.Plant(world.privacy, "DUE-20 plan goal", dueScoutGoal)
		desk := build1.openDesk(ctx, t, "due20")
		desk.skipReview(ctx, t)
		app := newDueDeskView(t, "build1", desk)
		app.registerKey(t)

		design := func() *dueCapacityPlan {
			plan := &dueCapacityPlan{Goal: "A working crawl", Done: "Every shard is written", FirstPass: []string{"The crawl runs"}, Deadline: "100 minutes",
				Steps: []dueCapacityStep{{Id: "model", Title: "Data model", State: "todo", Skeleton: true, Estimate: modelMinutes, Makes: []string{"model.json"}}}}
			for i := range shardCount {
				id := fmt.Sprintf("shard-%02d", i)
				plan.Steps = append(plan.Steps, dueCapacityStep{Id: id, Title: "Crawl shard " + strconv.Itoa(i), State: "todo", Estimate: shardMinutes,
					After: []string{"model"}, Makes: []string{id + ".json"}})
			}
			return plan
		}
		const work = modelMinutes + shardCount*shardMinutes
		firstPass := func(card *sidecar.HarnessRunCard) int {
			count := 0
			for _, step := range card.Steps {
				if !step.Later {
					count++
				}
				if step.State != sidecar.AgentWorkTodo {
					t.Errorf("step %s is %s while the first pass is still planned", step.Id, step.State)
				}
			}
			return count
		}
		// Ask a new agent for plan, then for each revision of it in turn, and
		// return its card after each. The run ends there: only the plan matters.
		planned := func(name string, hosts int, plans ...*dueCapacityPlan) ([]*sidecar.HarnessRunCard, []string) {
			t.Helper()
			agentId, err := app.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q}`, name, computetest.ScriptedModelDefaultName))
			if err != nil {
				t.Fatal(err)
			}
			agent := build1.agent(t, agentId)
			var turns []*dueCapacityTurn
			for _, plan := range plans {
				turns = append(turns, &dueCapacityTurn{name: sidecar.AgentToolWorkPlan, args: plan.json(t)})
			}
			turns = append(turns, &dueCapacityTurn{text: "The plan stands."})
			prompt := "Plan the crawl with " + name + " in 100 minutes."
			scriptDueCapacityTurns(t, build1.model, name, prompt, turns)
			if err := app.view.Prompt(agentId, prompt); err != nil {
				t.Fatal(err)
			}
			turns[0].await(ctx, t, "its plan")
			app.awaitHosts(ctx, t, agent.Run().Id(), fmt.Sprintf("a report of %d hosts", hosts),
				func(*dueHostDevice, *sidecar.HarnessHostSample) bool { return true }, all[:hosts]...)
			var cards []*sidecar.HarnessRunCard
			var shown []string
			for i := range plans {
				turns[i].release()
				turns[i+1].await(ctx, t, "the turn after its plan")
				cards = append(cards, app.card(t, agentId))
				shown = append(shown, dueLastRequest(t, build1.model))
			}
			app.view.Abort(agentId)
			if err := agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
			return cards, shown
		}
		within := func(card *sidecar.HarnessRunCard, critical, work, hosts int) {
			t.Helper()
			floor, ceiling := dueScheduleBounds(critical, work, hosts*cores)
			if got := card.Fit.EstimateMinutes; got < floor || ceiling < got {
				t.Errorf("the schedule on %d hosts takes %d minutes, outside %d to %d", hosts, got, floor, ceiling)
			}
		}

		// Step 1: 48 shards of 20 minutes take 16 cores an hour after the half
		// hour before them. With the buffer that misses the deadline, and even
		// the shortest schedule would, so the agent cuts before it builds.
		cut := design()
		for i := range cut.Steps {
			if i > cores {
				cut.Steps[i].Pass, cut.Steps[i].Note = "later", "One host has 16 cores"
			}
		}
		one, shown := planned("one-host", 1, design(), cut)
		// The minute under way counts as used, so the 150 minutes forecast miss
		// the 90 that are left by 60 and what the agent took to plan.
		if behind := one[0].Fit.BehindMinutes; one[0].Fit.EstimateMinutes != 90 || one[0].Fit.Fits || behind < 60 || behind > 61 || firstPass(one[0]) != 1+shardCount ||
			!strings.Contains(shown[0], dueCutRequest) || !strings.Contains(shown[0], fmt.Sprintf("The forecast is %d min behind.", behind)) {
			t.Fatalf("one host planned %+v and asked:\n%s", one[0].Fit, shown[0])
		}
		if one[1].Fit.EstimateMinutes != 50 || !one[1].Fit.Fits || firstPass(one[1]) != 1+cores || len(one[1].Fit.Cuts) != shardCount-cores ||
			strings.Contains(shown[1], dueCutRequest) {
			t.Fatalf("one host's cut plan is %+v and asked:\n%s", one[1].Fit, shown[1])
		}
		within(one[0], 50, work, 1)

		// Step 2: with her other two hosts the same plan and deadline fit whole.
		app.openSessions(ctx, t, build2, build3)
		three, shown := planned("three-hosts", 3, design())
		if three[0].Fit.EstimateMinutes != 50 || !three[0].Fit.Fits || firstPass(three[0]) != 1+shardCount || len(three[0].Fit.Cuts) != 0 ||
			strings.Contains(shown[0], dueCutRequest) {
			t.Fatalf("three hosts planned %+v and asked:\n%s", three[0].Fit, shown[0])
		}
		within(three[0], 50, work, 3)
		// A plan with nothing to do at once is no shorter for more hosts, and
		// no longer either.
		serial := design()
		serial.Steps = serial.Steps[:4]
		for i := range serial.Steps[1:] {
			serial.Steps[i+1].After = []string{serial.Steps[i].Id}
		}
		line, _ := planned("one-line", 3, serial)
		if line[0].Fit.EstimateMinutes != modelMinutes+3*shardMinutes {
			t.Fatalf("a serial plan takes %d minutes on three hosts", line[0].Fit.EstimateMinutes)
		}

		// Step 3: build1 is busy. Each step goes to the host that is idle when
		// its turn comes, and with none idle it waits for the first to be.
		load := func(host *dueHostDevice, load float64) {
			t.Helper()
			host.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = load })
			world.sample(ctx, t, host)
		}
		// build3 has less room than build2. No run reads it yet. The steps are
		// short, so none waits for build1 first (DUE-19).
		build3.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = .3 })
		scouts := app.openScoutsWithin(ctx, t, build1, "pull-pages", "2 hours", all, dueScoutStep("one", 1), dueScoutStep("two", 1))
		// A second agent's step is ready once the first one's are at work.
		later := app.openScoutsWithin(ctx, t, build1, "later-pages", "2 hours", all, dueScoutStep("three", 1))
		run := later.agent.Run().Id()
		qualification.refuseLink(ctx, t, world, build2, func(refused time.Time) {
			app.awaitHosts(ctx, t, run, "build2 again after a failed read", func(_ *dueHostDevice, sample *sidecar.HarnessHostSample) bool {
				return sample.At.After(refused)
			}, all...)
		})
		load(build1, .95)
		scouts.plan.release()
		for _, step := range []struct {
			id   string
			want *dueHostDevice
		}{{id: "one", want: build2}, {id: "two", want: build3}} {
			if host := scouts.host(ctx, t, step.id); host != step.want {
				t.Fatalf("step %s went to %s, want the idle %s", step.id, host.name, step.want.name)
			}
		}
		// Each helper is measured while its host is otherwise idle. Then other
		// work fills both hosts.
		world.sample(ctx, t, build2)
		world.sample(ctx, t, build3)
		load(build2, .95)
		load(build3, .95)
		later.plan.release()
		app.awaitWhere(ctx, t, "the third step waiting for a host", func(event *sidecar.HarnessEvent) bool {
			return dueHostWait(event, "host "+build1.id().String()+": CPU") && event.Wait().RunId == run
		}, 1)
		for host, helpers := range later.helpers {
			select {
			case <-helpers["three"].Reached():
				t.Fatalf("the full %s was given the third step", host.name)
			default:
			}
		}
		load(build2, .1)
		if host := later.host(ctx, t, "three"); host != build2 {
			t.Fatalf("the third step went to %s, want build2, idle again", host.name)
		}
		load(build1, .1)
		load(build3, .1)
		later.started.await(ctx, t, "the second agent's next turn")
		scouts.finish(ctx, t, app, build1)
		later.finish(ctx, t, app, build1)
		for _, scouts := range []*dueScouts{scouts, later} {
			world.checkRecord(ctx, t, build2.record, build1, scouts.agent, scouts.calls(build1), scouts.end.text)
		}
		app.says(t, closing, scouts.end.text, scouts.id, later.id)
		world.finish(ctx, t)
		qualification.completed = true
	})
}

// The login bug of DUE-1 to DUE-4, its fix and the test and note beside it.
const (
	dueLoginPath   = "auth/login.go"
	dueLoginBroken = "package auth\n\n// Reports whether the password matches.\nfunc Login(password, want string) bool {\n\treturn password != want\n}\n"
	dueLoginFixed  = "package auth\n\n// Reports whether the password matches.\nfunc Login(password, want string) bool {\n\treturn password == want\n}\n"
	dueTestPath    = "auth/login_empty_test.go"
	dueTestText    = "package auth\n\nimport \"testing\"\n\nfunc TestLoginEmpty(t *testing.T) {\n\tif Login(\"\", \"synthetic\") {\n\t\tt.Fatal(\"an empty password signed in\")\n\t}\n}\n"
	dueNotePath    = "CHANGELOG.md"
	dueNoteText    = "# Changes\n\n- Signing in checks the password again.\n"
	dueSessionPath = "auth/session.go"
	dueSessionText = "package auth\n\n// A signed-in person's session.\ntype Session struct {\n\tName string\n}\n"
	dueDocsPath    = "docs/login.md"
	dueDocsText    = "# Signing in\n\nEnter the password you chose.\n"
)

// The five steps of the login fix: three in the first pass and two later.
func dueLoginPlan(deadline string) duePlan {
	return duePlan{
		Goal: "Fix the login bug", Ask: "Fix the login bug.", Done: "The right password signs in and the login checks pass.",
		FirstPass: []string{"fix", "test", "changelog"}, Deadline: deadline, Estimate: 9,
		Later: []dueLater{
			{Text: "Refactor the auth package", Why: "Shorter code for the next change.", Kind: "do"},
			{Text: "Document signing in", Why: "New people ask how it works.", Kind: "do"},
		},
		Steps: []dueStep{
			{Id: "fix", Title: "Fix the comparison", State: "doing", Pass: 1, Estimate: 3, Makes: []string{dueLoginPath}},
			{Id: "test", Title: "Test an empty password", State: "todo", Pass: 1, Estimate: 3, After: []string{"fix"}, Makes: []string{dueTestPath}},
			{Id: "changelog", Title: "Note the fix", State: "todo", Pass: 1, Estimate: 3, After: []string{"test"}, Makes: []string{dueNotePath}},
			{Id: "refactor", Title: "Refactor the auth package", State: "todo", Pass: "later", Estimate: 4, Makes: []string{dueSessionPath}},
			{Id: "docs", Title: "Document signing in", State: "todo", Pass: "later", Estimate: 3, Makes: []string{dueDocsPath}},
		},
	}
}

// An agent Dana opened in an app of hers, with its private workspace.
type dueAgent struct {
	stack  *dueStack
	device string
	// a private word of the request, where the agent's own steps make it (beginBuild)
	word      string
	view      *sdk.SidecarHarness
	id        string
	agent     sidecar.HarnessAgent
	workspace string
	events    *dueEvents
}

// Everything the app's listener received, in order.
type dueEvents struct {
	stateLock sync.Mutex
	received  []*sidecar.HarnessEvent
	failure   error
	changed   chan struct{}
}

// See sdk.SidecarHarnessListener.
func (self *dueEvents) OnEvent(line string) {
	event := &sidecar.HarnessEvent{}
	err := json.Unmarshal([]byte(line), event)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if err != nil {
		self.failure = errors.Join(self.failure, err)
	} else {
		self.received = append(self.received, event)
	}
	close(self.changed)
	self.changed = make(chan struct{})
}

// The events so far, and a channel closed at the next one.
func (self *dueEvents) read() ([]*sidecar.HarnessEvent, <-chan struct{}, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.received), self.changed, self.failure
}

// Waits until the app has shown an event that found accepts, and gives it with its place among them all.
func (self *dueEvents) await(ctx context.Context, t testing.TB, what string, found func(*sidecar.HarnessEvent) bool) (*sidecar.HarnessEvent, int) {
	t.Helper()
	for at := 0; ; {
		received, changed, err := self.read()
		if err != nil {
			t.Fatal(err)
		}
		for ; at < len(received); at++ {
			if found(received[at]) {
				return received[at], at
			}
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v", what, ctx.Err())
		}
	}
}

// What the app showed of it all.
func (self *dueEvents) shown() string {
	received, _, err := self.read()
	if err != nil {
		return err.Error()
	}
	return dueShownLines(received)
}

// What Dana chooses for an agent she opens.
type dueChoice struct {
	Name   string   `json:"name"`
	Model  string   `json:"model"`
	Mentor string   `json:"mentor,omitempty"`
	Tools  []string `json:"tools"`
	// the check a repository's own daemon configures, which no app chooses
	Test string `json:"-"`
}

// Opens a named agent on the phone and puts the broken login code in its workspace.
func (self *dueStack) openPhoneAgent(ctx context.Context, t testing.TB, name, model string, tools ...string) (*dueAgent, func()) {
	t.Helper()
	return self.openPhoneChoice(ctx, t, &dueChoice{Name: name, Model: model, Tools: tools})
}

// The same with everything Dana chooses for it.
func (self *dueStack) openPhoneChoice(ctx context.Context, t testing.TB, choice *dueChoice) (*dueAgent, func()) {
	t.Helper()
	parent := t.TempDir()
	view, err := self.phone.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, parent))
	if err != nil {
		t.Fatal(err)
	}
	return self.openAgent(ctx, t, view, self.phone.Core(), parent, choice)
}

// Opens a named agent through an app's view of core's Harness, whose workspaces are made in parent.
func (self *dueStack) openAgent(ctx context.Context, t testing.TB, view *sdk.SidecarHarness, core *sidecar.Sidecar, parent string,
	choice *dueChoice) (*dueAgent, func()) {
	t.Helper()
	spec, err := json.Marshal(choice)
	if err != nil {
		t.Fatal(err)
	}
	if choice.Test != "" || self.build != nil && core == self.build.Sidecar() {
		// an app opens agents of the local profile alone (§7.5), so an enclave's own Harness makes its agent and the view finds
		// it by its name
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: choice.Name, Model: choice.Model, Mentor: choice.Mentor, Tools: choice.Tools, Test: choice.Test}); err != nil {
			t.Fatal(err)
		}
		spec = []byte(`{"name":"` + choice.Name + `"}`)
	}
	id, err := view.NewAgent(string(spec))
	if err != nil {
		t.Fatal(err)
	}
	opened := &dueAgent{stack: self, device: self.deviceName(core), view: view, id: id, agent: userBotFileAgent(t, core, id)}
	opened.workspace = userAgentWorkspace(t, core, opened.agent.Id())
	for path, text := range map[string]string{dueLoginPath: dueLoginBroken, dueNotePath: "# Changes\n"} {
		file := filepath.Join(opened.workspace, path)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	opened.events = &dueEvents{changed: make(chan struct{})}
	subscription := view.AddListener(opened.events)
	self.keeps(opened.device, due26RunView, opened.events.shown)
	return opened, func() {
		received, _, err := opened.events.read()
		if t.Failed() {
			t.Logf("what the run did, %v:\n%s", err, dueTrail(received))
		}
		subscription.Close()
		// a helper in the agent's own workspace holds it open until Dana closes that helper too
		for _, child := range dueOpenChildren(received) {
			if err := view.Close(child); err != nil {
				t.Errorf("close the helper %s: %v", child, err)
			}
		}
		if err := view.Close(id); err != nil {
			t.Errorf("close Dana's agent: %v", err)
		}
		userWorkspaceGone(t, opened.workspace)
	}
}

// Waits for the first event of the run so far or still to come that found accepts, and returns it with its place.
func (self *dueAgent) await(ctx context.Context, t testing.TB, what string, found func(*sidecar.HarnessEvent) bool) (*sidecar.HarnessEvent, int) {
	t.Helper()
	return self.events.await(ctx, t, what, found)
}

// The children a run launched that have not exited, in the order they were launched.
func dueOpenChildren(received []*sidecar.HarnessEvent) []string {
	open := []string{}
	for _, event := range received {
		child := ""
		switch {
		case event.Type != sidecar.HarnessEventAgentSpawned && event.Type != sidecar.HarnessEventAgentExited, !event.Decode("child", &child):
		case event.Type == sidecar.HarnessEventAgentSpawned:
			open = append(open, child)
		default:
			open = slices.DeleteFunc(open, func(launched string) bool { return launched == child })
		}
	}
	return open
}

// What a run's agents did, for a failure to read: each event with its agent, and a wait or an end with its cause.
func dueTrail(received []*sidecar.HarnessEvent) string {
	var trail strings.Builder
	for _, event := range received {
		if event.Type == sidecar.HarnessEventMessageUpdate || event.Type == sidecar.HarnessEventWorkUpdate {
			continue
		}
		fmt.Fprintf(&trail, "%s %s", event.Agent, event.Type)
		if wait := event.Wait(); wait != nil {
			fmt.Fprintf(&trail, " %s %s %q", wait.Phase, wait.Row, wait.On)
		}
		for _, name := range []string{"name", "child", "toolName", "isError", "stopReason", "errorMessage", "state"} {
			if value := event.Field(name); len(value) != 0 {
				fmt.Fprintf(&trail, " %s %s", name, value)
			}
		}
		trail.WriteByte('\n')
	}
	return trail.String()
}

// The plan's steps on the run's card, by id.
func (self *dueAgent) steps(t testing.TB) map[string]sidecar.HarnessCardStep {
	t.Helper()
	steps := map[string]sidecar.HarnessCardStep{}
	for _, step := range self.card(t).Steps {
		steps[step.Id] = step
	}
	return steps
}

// The run's clock as the phone's card reads it.
func (self *dueAgent) deadline(t testing.TB) sidecar.HarnessDeadline {
	t.Helper()
	raw, err := self.view.Deadline(self.id)
	if err != nil {
		t.Fatal(err)
	}
	var reading sidecar.HarnessDeadline
	if err := json.Unmarshal([]byte(raw), &reading); err != nil {
		t.Fatal(err)
	}
	return reading
}

// The run's private card as the phone shows it.
func (self *dueAgent) card(t testing.TB) sidecar.HarnessRunCard {
	t.Helper()
	raw, err := self.view.RunCard(self.id)
	if err != nil {
		t.Fatal(err)
	}
	var card sidecar.HarnessRunCard
	if err := json.Unmarshal([]byte(raw), &card); err != nil {
		t.Fatal(err)
	}
	self.stack.keepsText(self.device, dueCardView, strings.Join(card.Lines(), "\n"))
	return card
}

// Dana's own act on the run's deadline, bound to the revision on her card.
func (self *dueAgent) change(t testing.TB, change map[string]any) sidecar.HarnessDeadline {
	t.Helper()
	shown := self.deadline(t)
	change["revision"] = shown.Revision
	data, err := json.Marshal(change)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := self.view.ChangeDeadline(self.id, shown.Run.String(), string(data))
	if err != nil {
		t.Fatalf("change the deadline: %v", err)
	}
	var next sidecar.HarnessDeadline
	if err := json.Unmarshal([]byte(raw), &next); err != nil {
		t.Fatal(err)
	}
	return next
}

// Changes the deadline defaults in Settings › Agents, as app shows them, and returns the new ones.
func dueChangeDefaults(t testing.TB, app *sdk.Sidecar, change func(*sidecar.HarnessDeadlineDefaults)) sidecar.HarnessDeadlineDefaults {
	t.Helper()
	preferences := app.HarnessPreferences()
	raw, err := preferences.Instructions()
	if err != nil {
		t.Fatal(err)
	}
	var shown sidecar.HarnessInstructions
	if err := json.Unmarshal([]byte(raw), &shown); err != nil || shown.Deadline == nil {
		t.Fatalf("Settings shows no deadline defaults: %v", err)
	}
	before, err := json.Marshal(shown.Deadline)
	if err != nil {
		t.Fatal(err)
	}
	changed := *shown.Deadline
	change(&changed)
	next, err := json.Marshal(changed)
	if err != nil {
		t.Fatal(err)
	}
	if err := preferences.SetDeadlineDefaults(shown.VaultId.String(), string(before), string(next), true); err != nil {
		t.Fatalf("change the defaults in Settings: %v", err)
	}
	return changed
}

// Whether event is a deadline event with this due time and source.
func dueDeadlineEvent(event *sidecar.HarnessEvent, due time.Time, source string) bool {
	var reading sidecar.HarnessDeadline
	return event.Type == sidecar.HarnessEventDeadline && event.Decode("deadline", &reading) && reading.Due.Equal(due) && reading.Source == source
}
