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
	"github.com/urnetwork/sidecar/sidecartest"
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

// What Dana chooses for an agent she opens.
type dueChoice struct {
	Name   string   `json:"name"`
	Model  string   `json:"model"`
	Mentor string   `json:"mentor,omitempty"`
	Tools  []string `json:"tools"`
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

// How many first_pass events the run has sent.
func (self *dueAgent) firstPasses(t testing.TB) int {
	t.Helper()
	received, _, err := self.events.read()
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range received {
		if event.Type == sidecar.HarnessEventFirstPass {
			count++
		}
	}
	return count
}

// DUE-4. The first pass is delivered as soon as its checks pass, read by the mentor, told to her phone once, and only
// then does the first later item come. A first pass whose checks fail is none of these.
func TestE2eUserDue4(t *testing.T) {
	executable := dueTerminal(t)
	withDueOptions(t, &dueOptions{Wake: true}, func(t testing.TB, ctx context.Context, stack *dueStack) {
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
	})
}

// DUE-4's second run. It leaves a file that doesn't parse beside the fix, so the checks on its first pass fail until
// Dana stops it.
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
	last := script.turn(t, "", dueWrite(t, "second-fix", dueLoginPath, dueLoginFixed), dueWrite(t, "second-test", dueTestPath, dueTestText),
		dueWrite(t, "second-note", dueNotePath, dueNoteText), dueWrite(t, "second-broken", broken, "package auth\n\nfunc Logout() {\n"),
		dueCall(t, "second-done", "work_plan", done))
	first.stall.Release()
	script.request(ctx, t, last)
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
	if line := card.Clock.CardLine(card.At); len(card.Results) != 0 || agent.firstPasses(t) != 0 || strings.Contains(line, "First pass ready") {
		t.Fatalf("a first pass whose checks failed shows %q with %+v", line, card.Results)
	}
	for id, step := range agent.steps(t) {
		if step.Later && step.State != sidecar.AgentWorkTodo {
			t.Fatalf("later step %s is %s", id, step.State)
		}
	}
	view := self.recorded(ctx, t, self.laptopRecord, self.phoneRecord, agent.agent)
	writer := self.laptop.Sidecar().Identity().SidecarId
	dueWantPasses(t, view, writer)
	if checkpoints := dueRecordedCheckpoints(t, view, writer); len(checkpoints) != 0 {
		t.Fatalf("a first pass whose checks failed has %d checkpoints", len(checkpoints))
	}
}

// DUE-4, also. A mentor that never answers holds nothing up: the first pass is delivered on its checks alone and its
// card says so. With the notice off in Settings the card still shows and the phone sleeps on, until it is on again.
func TestE2eUserDue4Alone(t *testing.T) {
	executable := dueTerminal(t)
	withDueOptions(t, &dueOptions{Wake: true}, func(t testing.TB, ctx context.Context, stack *dueStack) {
		desktop, closeDesktop := stack.desktop(ctx, t, executable)
		defer closeDesktop()
		phone, closePhone := stack.sleepPhone(ctx, t)
		defer closePhone()
		stack.clock.advanceTo(t, stack.start)
		script, mentor := stack.script(dueWorker), stack.script(dueMentor)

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
			if err := agent.view.Prompt(agent.id, "Fix the login bug in 40 minutes."); err != nil {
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
	})
}

// DUE-4, also. A later item that changes the first pass's own work brings the mentor back for the final delivery, but
// only while the run's cap has a consult left.
func TestE2eUserDue4FinalReview(t *testing.T) {
	options := &dueOptions{Harness: func(settings *sidecar.HarnessSettings) { settings.MentorConsultCount = 2 }}
	withDueOptions(t, options, func(t testing.TB, ctx context.Context, stack *dueStack) {
		agent, closeAgent := stack.openPhoneChoice(ctx, t, &dueChoice{Name: "dana-final", Model: dueWorker, Mentor: dueMentor, Tools: []string{"read", "write", "work_plan"}})
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
		script, mentor := stack.script(dueWorker), stack.script(dueMentor)
		plan := duePlan{Goal: "Fix the login bug", Done: "The right password signs in.", FirstPass: []string{"fix"}, Deadline: "in 40 minutes", Estimate: 9,
			Later: []dueLater{{Text: "Name the arguments", Why: "Easier to read.", Kind: "do"}, {Text: "Shorten the comment", Why: "Easier to read.", Kind: "do"}},
			Steps: []dueStep{
				{Id: "fix", Title: "Fix the comparison", State: "doing", Pass: 1, Estimate: 9, Makes: []string{dueLoginPath}},
				{Id: "names", Title: "Name the arguments", State: "todo", Pass: "later", Estimate: 3, Makes: []string{dueLoginPath}},
				{Id: "comment", Title: "Shorten the comment", State: "todo", Pass: "later", Estimate: 3, Makes: []string{dueLoginPath}},
			}}
		first := script.turn(t, "", dueCall(t, "plan", "work_plan", plan))
		if err := agent.view.Prompt(agent.id, "Fix the login bug in 40 minutes."); err != nil {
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
	if err := self.view.Prompt(self.id, "Fix the login bug in 40 minutes."); err != nil {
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

// DUE-5. Each later item starts from the last checkpoint and stays only if the enclave's own tests still pass. One that
// breaks them is put back, and the delivery is always the last state that passed.
func TestE2eUserDue5(t *testing.T) {
	executable := dueTerminal(t)
	withDueOptions(t, &dueOptions{Build: true}, func(t testing.TB, ctx context.Context, stack *dueStack) {
		machine, closeMachine := stack.daemonOf(ctx, t, executable, stack.build.Sidecar())
		defer closeMachine()
		const name = "build-login"
		agent, closeAgent := machine.openAgent(ctx, t, name, dueWorker, "bash", "work_plan")
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
		script, plan := stack.script(dueWorker), dueBuildPlan()
		fix := agent.beginBuild(ctx, t, script, plan)

		// Dana drags the refactor before the docs while the first pass is open
		card := agent.card(t)
		if _, err := agent.view.MovePlanStep(agent.id, card.Clock.Run.String(), int64(card.Clock.Revision), int64(card.WorkRevision), "refactor", "docs", false); err != nil {
			t.Fatalf("reorder the later items: %v", err)
		}
		ranked := []string{}
		for _, item := range agent.card(t).Later {
			ranked = append(ranked, item.Text)
		}
		if !slices.Equal(ranked, []string{"Test an empty password", "Refactor the auth package", "Document signing in"}) {
			t.Fatalf("the plan view ranks %q", ranked)
		}
		plan.Steps[2], plan.Steps[3] = plan.Steps[3], plan.Steps[2]

		done := plan.with(map[string]string{"fix": "done"})
		report := script.turn(t, "The right password signs in again.")
		fix.stall.Release()
		script.request(ctx, t, report)
		first := agent.firstPass(ctx, t)
		stack.container.wantTree(ctx, t, first.Branch, map[string]string{dueBuildLogin: dueBuildFixed})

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
		view := stack.recorded(ctx, t, prepareUserBotFileRecord(ctx, t, stack.build.Sidecar()), stack.laptopRecord, agent.agent)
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
		stack.container.git(ctx, t, "clone", "-q", "--branch", delivered, "--", stack.container.repository(), take)
		dueIn(ctx, t, take, "make", "test")
		if held := stack.container.git(ctx, t, "show", "main:"+dueBuildLogin); held+"\n" != dueBuildBroken {
			t.Fatal("the run moved Dana's own branch")
		}
		if left, err := filepath.Glob(filepath.Join(stack.container.root, "tmp", "ur-later-*")); err != nil || len(left) != 0 {
			t.Fatalf("the later items left %q behind: %v", left, err)
		}
	})
}

// DUE-5, also. An item that changes the first pass's own work is offered on a branch of its own, though its checks pass,
// and one still open at the deadline is put back.
func TestE2eUserDue5Offered(t *testing.T) {
	executable := dueTerminal(t)
	withDueOptions(t, &dueOptions{Build: true}, func(t testing.TB, ctx context.Context, stack *dueStack) {
		machine, closeMachine := stack.daemonOf(ctx, t, executable, stack.build.Sidecar())
		defer closeMachine()
		agent, closeAgent := machine.openAgent(ctx, t, "build-names", dueWorker, "bash", "work_plan")
		defer closeAgent()
		stack.clock.advanceTo(t, stack.start)
		script, plan := stack.script(dueWorker), dueBuildPlan()
		plan.Later = []dueLater{{Text: "Name the arguments", Why: "Easier to read.", Kind: "do"}, plan.Later[1]}
		names := plan.Steps[3]
		names.Id, names.Title = "names", "Name the arguments"
		plan.Steps = []dueStep{plan.Steps[0], names, plan.Steps[2]}
		fix := agent.beginBuild(ctx, t, script, plan)
		report := script.turn(t, "The right password signs in again.")
		fix.stall.Release()
		script.request(ctx, t, report)
		first := agent.firstPass(ctx, t)
		done := plan.with(map[string]string{"fix": "done", "names": "done"})
		named := agent.buildLater(ctx, t, script, report, done, "Name the arguments", "names", dueBuildLogin, dueBuildNamed)

		// the docs are still being written when 40 minutes are over
		docs := script.turn(t, "", dueCall(t, "docs-write", "bash", map[string]string{"command": dueShellWrite(dueBuildDocs, dueDocsText)}))
		named.stall.Release()
		script.request(ctx, t, docs)
		stack.clock.advanceTo(t, agent.deadline(t).Due.Add(time.Minute))
		docs.stall.Release()
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		view := stack.recorded(ctx, t, prepareUserBotFileRecord(ctx, t, stack.build.Sidecar()), stack.laptopRecord, agent.agent)
		results := dueWantPasses(t, view, stack.build.Sidecar().Identity().SidecarId, "delivered", "tried, not kept", "tried, not kept")
		if offered := results[1]; !strings.Contains(offered.Detail, "Offer this change separately.") {
			t.Fatalf("the change to the first pass's own work came to %+v", offered)
		}
		stack.container.wantTree(ctx, t, results[1].Branch, map[string]string{dueBuildLogin: dueBuildNamed})
		if late := results[2]; late.Checks != "failed" || !strings.Contains(late.Detail, "stopped before the checks could finish") {
			t.Fatalf("the item open at the deadline came to %+v", late)
		}
		if clock := agent.deadline(t); clock.LaterKept != 0 || clock.Phase != "stop" {
			t.Fatalf("the run ended in %s with %d later items kept", clock.Phase, clock.LaterKept)
		}
		stack.container.wantTree(ctx, t, first.Branch, map[string]string{dueBuildLogin: dueBuildFixed})
	})
}
