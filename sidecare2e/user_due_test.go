//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE: work by a deadline in two passes (DESIGN-COMPUTE.md §35).
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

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
	stack     *dueStack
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

// Opens a named agent on the phone and puts the broken login code in its workspace.
func (self *dueStack) openPhoneAgent(ctx context.Context, t testing.TB, name, model string, tools ...string) (*dueAgent, func()) {
	t.Helper()
	parent := t.TempDir()
	view, err := self.phone.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, parent))
	if err != nil {
		t.Fatal(err)
	}
	return self.openAgent(ctx, t, view, self.phone.Core(), parent, name, model, tools...)
}

// Opens a named agent through an app's view of core's Harness, whose workspaces are made in parent.
func (self *dueStack) openAgent(ctx context.Context, t testing.TB, view *sdk.SidecarHarness, core *sidecar.Sidecar, parent, name, model string,
	tools ...string) (*dueAgent, func()) {
	t.Helper()
	spec, err := json.Marshal(map[string]any{"name": name, "model": model, "tools": tools})
	if err != nil {
		t.Fatal(err)
	}
	id, err := view.NewAgent(string(spec))
	if err != nil {
		t.Fatal(err)
	}
	opened := &dueAgent{stack: self, view: view, id: id, agent: userBotFileAgent(t, core, id)}
	opened.workspace = checkUserBotFileWorkspace(t, parent, true)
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
	return opened, func() {
		subscription.Close()
		if err := view.Close(id); err != nil {
			t.Errorf("close Dana's agent: %v", err)
		}
		checkUserBotFileWorkspace(t, parent, false)
	}
}

// Waits for the first event of the run so far or still to come that found accepts, and returns it with its place.
func (self *dueAgent) await(ctx context.Context, t testing.TB, what string, found func(*sidecar.HarnessEvent) bool) (*sidecar.HarnessEvent, int) {
	t.Helper()
	for at := 0; ; {
		received, changed, err := self.events.read()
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

// Whether event is a deadline event with this due time and source.
func dueDeadlineEvent(event *sidecar.HarnessEvent, due time.Time, source string) bool {
	var reading sidecar.HarnessDeadline
	return event.Type == sidecar.HarnessEventDeadline && event.Decode("deadline", &reading) && reading.Due.Equal(due) && reading.Source == source
}

// DUE-1. A time in the request is the run's deadline, kept from her request to the stop.
func TestE2eUserDue1(t *testing.T) {
	withDueStack(t, func(t testing.TB, ctx context.Context, stack *dueStack) {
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
		early.stall.Release()
		refused := dueTail(script.request(ctx, t, bare))
		if !strings.Contains(refused, "write what you understood first") {
			t.Fatalf("the first write ran with no plan:\n%s", refused)
		}
		bare.stall.Release()
		refused = dueTail(script.request(ctx, t, first))
		if !strings.Contains(refused, "work_plan's goal, done, first_pass and deadline") {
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
		if card.Clock.Phase != "stop" || card.Clock.FirstChecked != 1 {
			t.Fatalf("the stopped run's card shows %q with %d checked", card.Clock.Phase, card.Clock.FirstChecked)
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
	})
}

// DUE-1, also. A wall time is Dana's own, though her phone's process has no zone to read it in, and a model in a
// weak harness gets the same deadline and meter line.
func TestE2eUserDue1LocalTime(t *testing.T) {
	withDueOptions(t, &dueOptions{ProcessZone: time.UTC}, func(t testing.TB, ctx context.Context, stack *dueStack) {
		// 2 pm there, so 5 pm is still ahead
		name, zone := dueZoneAtHour(t, stack.clock.Now(), 14)
		stack.space.GetApi().SetMailLocale(name, nil)
		for _, each := range []struct {
			name, model, prompt string
			due                 func(requested time.Time) time.Time
		}{
			{"dana-by-five", dueWorker, "Fix the login bug by 5 pm.", func(requested time.Time) time.Time {
				day := requested.In(zone)
				return time.Date(day.Year(), day.Month(), day.Day(), 17, 0, 0, 0, zone)
			}},
			{"dana-in-an-hour", dueWorker, "Fix the login bug in an hour.", func(requested time.Time) time.Time { return requested.Add(time.Hour) }},
			{"dana-weak", dueWeak, "Fix the login bug in 20 minutes.", func(requested time.Time) time.Time { return requested.Add(20 * time.Minute) }},
		} {
			agent, closeAgent := stack.openPhoneAgent(ctx, t, each.name, each.model, "read", "write", "work_plan")
			script := stack.script(each.model)
			first := script.turn(t, "", dueCall(t, "plan", "work_plan", dueLoginPlan("as asked")))
			if err := agent.view.Prompt(agent.id, each.prompt); err != nil {
				t.Fatal(err)
			}
			script.request(ctx, t, first)
			reading := agent.deadline(t)
			due := each.due(reading.Requested)
			if reading.Source != sidecar.HarnessDeadlinePerson || !reading.Due.Equal(due) {
				t.Fatalf("%q became %s, set by %q, want %s", each.prompt, reading.Due.In(zone), reading.Source, due)
			}
			last := script.turn(t, "I will go on after your word.")
			first.stall.Release()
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
	})
}

// DUE-1, also. `ur harness deadline` shows the run's clock in a terminal and changes it there, at Dana's word.
func TestE2eUserDue1Terminal(t *testing.T) {
	executable := dueTerminal(t)
	withDueStack(t, func(t testing.TB, ctx context.Context, stack *dueStack) {
		desktop, closeDesktop := stack.desktop(ctx, t, executable)
		defer closeDesktop()
		const name = "dana-terminal"
		agent, closeAgent := desktop.openAgent(ctx, t, name, dueWorker, "read", "write", "work_plan")
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
		script := stack.script(dueWorker)
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", dueLoginPlan("3:20 pm")))
		if err := agent.view.Prompt(agent.id, "Fix the login bug in 20 minutes."); err != nil {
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
		again := script.turn(t, "", dueCall(t, "look-again", "read", map[string]string{"path": dueLoginPath}))
		wait.stall.Release()
		dueWantMeter(t, script.request(ctx, t, again), "0 of 35 min · first pass 0 of 3 · about 9 min for it")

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
	})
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
	withDueStack(t, func(t testing.TB, ctx context.Context, stack *dueStack) {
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
		look := script.turn(t, "", dueCall(t, "look", "read", map[string]string{"path": dueNotePath}))
		first.stall.Release()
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
		stack.clock.advanceTo(t, asked.Requested.Add(5*time.Minute))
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
	})
}

// DUE-2, also. A lower cap in Settings › Agents holds the next unattended run, and a model in a weak harness
// proposes the same way.
func TestE2eUserDue2Cap(t *testing.T) {
	withDueStack(t, func(t testing.TB, ctx context.Context, stack *dueStack) {
		preferences := stack.phone.HarnessPreferences()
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
		lowered := *shown.Deadline
		lowered.ProposalCapMinutes = 60
		next, err := json.Marshal(lowered)
		if err != nil {
			t.Fatal(err)
		}
		if err := preferences.SetDeadlineDefaults(shown.VaultId.String(), string(before), string(next), true); err != nil {
			t.Fatalf("lower the cap in Settings: %v", err)
		}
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
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", dueNotesPlan(12)))
		if err := agent.view.Prompt(agent.id, "Sort my notes into folders."); err != nil {
			t.Fatal(err)
		}
		script.request(ctx, t, first)
		last := script.turn(t, "I sorted nothing yet.")
		first.stall.Release()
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
	executable := dueTerminal(t)
	options := &dueOptions{Harness: func(settings *sidecar.HarnessSettings) {
		// the agent and one child fill the laptop, so a third must wait for room
		settings.AgentConcurrentCount = 2
	}}
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		desktop, closeDesktop := stack.desktop(ctx, t, executable)
		defer closeDesktop()
		const name = "dana-order"
		agent, closeAgent := desktop.openAgent(ctx, t, name, dueWorker, "read", "write", "work_plan", "agent_launch")
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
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
		fix := script.turn(t, "", dueCall(t, "check", "agent_launch", map[string]any{"name": "check", "model": dueHelper,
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
		write := script.turn(t, "", dueWrite(t, "fix", dueLoginPath, dueLoginFixed), dueCall(t, "fixed", "work_plan", done))
		fix.stall.Release()
		script.request(ctx, t, write)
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
	})
}

// DUE-3, also. A weak model keeps its own order until the first pass is past due, unless the bench turned the refusal
// on for it, and a plan that marks no pass is all first pass.
func TestE2eUserDue3Weak(t *testing.T) {
	withDueStack(t, func(t testing.TB, ctx context.Context, stack *dueStack) {
		stack.clock.advanceTo(t, stack.start)
		plan := dueOrderPlan("in 40 minutes")

		// opens an agent whose first answer is plan and whose next one asks for changed
		begin := func(name, model string, plan, changed duePlan) (*dueAgent, func(), *dueScript, *dueTurn) {
			agent, closeAgent := stack.openPhoneAgent(ctx, t, name, model, "read", "write", "work_plan")
			script := stack.script(model)
			first := script.turn(t, "", dueCall(t, name+"-plan", "work_plan", plan))
			if err := agent.view.Prompt(agent.id, "Fix the login bug in 40 minutes."); err != nil {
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
	})
}
