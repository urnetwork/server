//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-15's other ways: the plan's card in the terminal, and the time held back
// once the laptop has a history of its own (DESIGN-COMPUTE.md §33.11, §35.11).
package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sidecar"
)

// ur open at the laptop's terminal, where Dana types a line at a time.
type duePlanTerminal struct {
	command *exec.Cmd
	screen  *os.File
	timeout time.Duration
	ended   chan struct{}

	stateLock sync.Mutex
	output    bytes.Buffer
	changed   chan struct{}
}

// Opens ur and leaves it running. Closed at the test's end.
func (self *dueDesk) open(ctx context.Context, t testing.TB, args ...string) *duePlanTerminal {
	t.Helper()
	command := self.terminal.command(ctx, self.terminal.executable, args...)
	screen, err := pty.Start(command)
	if err != nil {
		t.Fatalf("open a terminal for ur %v: %v", args, err)
	}
	terminal := &duePlanTerminal{command: command, screen: screen, timeout: self.settings.TerminalTimeout, ended: make(chan struct{}), changed: make(chan struct{})}
	go func() {
		defer close(terminal.ended)
		buffer := make([]byte, 4096)
		for {
			count, err := screen.Read(buffer)
			func() {
				terminal.stateLock.Lock()
				defer terminal.stateLock.Unlock()
				terminal.output.Write(buffer[:count])
				close(terminal.changed)
				terminal.changed = make(chan struct{})
			}()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
		_ = screen.Close()
		<-terminal.ended
	})
	return terminal
}

// What the terminal shows so far, and what closes at its next output.
func (self *duePlanTerminal) read() (string, <-chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return strings.ReplaceAll(self.output.String(), "\r\n", "\n"), self.changed
}

// Waits until the terminal shows text, and returns all it has shown.
func (self *duePlanTerminal) await(ctx context.Context, t testing.TB, text string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.timeout)
	defer cancel()
	for {
		shown, changed := self.read()
		if strings.Contains(shown, text) {
			return shown
		}
		select {
		case <-changed:
		case <-self.ended:
			t.Fatalf("ur ended without showing %q:\n%s", text, shown)
		case <-ctx.Done():
			t.Fatalf("ur never showed %q:\n%s", text, shown)
		}
	}
}

// Types a line.
func (self *duePlanTerminal) say(t testing.TB, line string) {
	t.Helper()
	if _, err := self.screen.WriteString(line + "\n"); err != nil {
		t.Fatalf("type %q: %v", line, err)
	}
}

// Waits for ur to end by itself, without an error.
func (self *duePlanTerminal) end(ctx context.Context, t testing.TB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.timeout)
	defer cancel()
	select {
	case <-self.ended:
	case <-ctx.Done():
		shown, _ := self.read()
		t.Fatalf("ur did not end:\n%s", shown)
	}
	if err := self.command.Wait(); err != nil {
		shown, _ := self.read()
		t.Fatalf("ur ended with %v:\n%s", err, shown)
	}
}

// DUE-15. With ur harness --plan the run stops at the plan's card, its cut on
// it, and reads on until Dana chooses Go.
func TestE2eUserDue15Plan(t *testing.T) {
	const name = "service-lead"
	served, model := dueNamedModel("due15-plan", &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-14"})
	withDueDesk(t, closeDueCase(t, "DUE-15", &dueOptions{Hour: 9, Models: []*sidecar.InferManifestModel{served}}), func(t testing.TB, ctx context.Context, desk *dueDesk) {
		design := "# The service\n\n" + desk.privacy.word("DUE-15 design") + "\n\n1. Search\n2. Themes\n"
		const why = "One look is enough today."
		role := desk.role(model)
		draft := duePlan{Goal: "Build the service", Ask: "Build docs/design.md in 1 day.", Done: "A request runs end to end and each part parses.",
			FirstPass: []string{"route", "search", "themes", "whole"}, Deadline: "9:00 am tomorrow", Estimate: 1020,
			Steps: []dueStep{
				{Id: "route", Title: "Answer one request", State: "todo", Pass: 1, Estimate: 60, Makes: []string{due15Path("route")}},
				{Id: "search", Title: "Search", State: "todo", Pass: 1, Estimate: 400, After: []string{"route"}, Makes: []string{due15Path("search")}},
				{Id: "themes", Title: "Themes", State: "todo", Pass: 1, Estimate: 500, After: []string{"search"}, Makes: []string{due15Path("themes")}},
				{Id: "whole", Title: "Check the whole service", State: "todo", Pass: 1, Estimate: 60, After: []string{"search", "themes"}, Makes: []string{due15Path("whole")}},
			}}
		fitted := draft.with(nil)
		fitted.FirstPass = []string{"route", "search", "whole"}
		// an offer: one it promised would start once the first pass is delivered with time left
		fitted.Later = []dueLater{{Text: "Themes", Why: why, Kind: "offer"}}
		fitted.Steps[2].Pass, fitted.Steps[3].After = "later", []string{"search"}
		notes := map[string]string{"themes": why}

		// Dana opens the agent in her terminal and hands it the design
		desk.clock.advanceTo(t, desk.start)
		terminal := desk.open(ctx, t, "harness", "--plain", "--plan", "--agent="+name, "--model="+model)
		terminal.await(ctx, t, "Type to prompt")
		desk.put(t, "docs/design.md", design)
		drafted := role.turn(t, "", dueCall(t, "draft", "work_plan", draft))
		cut := role.turn(t, "", dueCall(t, "cut", "work_plan", fitted.noted(notes)))
		desk.keeps(due26Laptop, due26TerminalView, func() string {
			shown, _ := terminal.read()
			return shown
		})
		terminal.say(t, "Build docs/design.md. I need it done in 1 day. Its first user is "+desk.privacy.word("DUE-15 user"))
		role.request(ctx, t, drafted)
		drafted.stall.Release()
		if told := dueText(role.request(ctx, t, cut)); !strings.Contains(told, "Cut the first pass to what fits") {
			t.Fatalf("the agent is not asked to cut:\n%s", told)
		}
		// a draft that doesn't fit is no plan to show
		if shown, _ := terminal.read(); strings.Contains(shown, "Review the plan") {
			t.Fatalf("Dana is shown a plan that doesn't fit:\n%s", shown)
		}
		reading := role.turn(t, "", dueCall(t, "design", "read", map[string]string{"path": "docs/design.md"}), due15Write(t, "route"))
		waiting := role.turn(t, "I've read the design.")
		cut.stall.Release()

		// the card shows the plan and its cut, and the reads go on without her
		shown := terminal.await(ctx, t, "1. Go")
		for _, want := range []string{"Review the plan", "Answer one request", "Check the whole service", "Cut: Themes → later", why, "2. Steer", "3. Stop"} {
			if !strings.Contains(shown, want) {
				t.Fatalf("the plan's card misses %q:\n%s", want, shown)
			}
		}
		if told := dueText(role.request(ctx, t, reading)); !strings.Contains(told, "Write nothing before Go") {
			t.Fatalf("the agent is not told that its plan waits:\n%s", told)
		}
		reading.stall.Release()
		if read := dueText(role.request(ctx, t, waiting)); !strings.Contains(read, "2. Themes") || !strings.Contains(read, "planning is read-only") {
			t.Fatalf("before Go the agent hears\n%s", read)
		}
		if written := desk.files(t, due15Path("route")); len(written) != 0 {
			t.Fatalf("a step was written before Go: %q", written)
		}
		lead := desk.named(name)[name]
		if lead == nil {
			t.Fatalf("%s is not among the laptop's agents", name)
		}
		if clock := desk.clockOf(t, lead); clock.Due.Sub(clock.Requested) != 24*time.Hour || clock.Source != sidecar.HarnessDeadlinePerson {
			t.Fatalf("the day is due %s from %q", clock.Due, clock.Source)
		}
		waiting.stall.Release()

		// Go: the first pass is built and delivered
		building := role.turn(t, "", due15Write(t, "route"), due15Write(t, "search"), due15Write(t, "whole"))
		built := role.turn(t, "", dueCall(t, "built", "work_plan", fitted.with(map[string]string{"route": "done", "search": "done", "whole": "done"}).noted(notes)))
		const delivered = "The service runs end to end."
		dueGrade(t, desk.model, model, delivered, "1. Search")
		ended := role.turn(t, delivered)
		desk.interruptStore(t)
		terminal.say(t, "1")
		role.request(ctx, t, building)
		for _, turn := range []*dueTurn{building, built, ended} {
			turn.stall.Release()
		}
		terminal.await(ctx, t, delivered)
		desk.idle(ctx, t, lead)
		for _, id := range []string{"route", "search", "whole"} {
			desk.workspaceHolds(t, due15Path(id), due15Result(id))
		}
		if clock := desk.clockOf(t, lead); clock.FirstReady.IsZero() || clock.FirstChecked != 3 {
			t.Fatalf("after Go the first pass is %+v", clock)
		}
		terminal.say(t, "/quit")
		terminal.end(ctx, t)
		desk.says(t, due26Laptop, due26TerminalView, "Build docs/design.md. I need it done in 1 day.", why)
	})
}

// DUE-15. The time held back is 40% until the laptop has seen 20 runs with
// deadlines, then what their 80th percentile calls for, and never below 25%.
func TestE2eUserDue15History(t *testing.T) {
	served, model := dueNamedModel("due15-history", &sidecar.HarnessModelSettings{MeasuredOn: "2026-12-14"})
	withDueDesk(t, closeDueCase(t, "DUE-15", &dueOptions{Hour: 9, Models: []*sidecar.InferManifestModel{served}}), func(t testing.TB, ctx context.Context, desk *dueDesk) {
		id, agent := desk.agent(t, "reports", model)
		role := desk.role(model)
		word := desk.privacy.word("DUE-15 report")
		// one report, estimated at 10 minutes, that takes this long. Its plan's forecast.
		number := 0
		report := func(taken time.Duration) int {
			t.Helper()
			number++
			step, file := fmt.Sprintf("report-%d", number), fmt.Sprintf("report-%d.md", number)
			plan := duePlan{Goal: "Write report " + fmt.Sprint(number), Ask: "Write a report.", Done: "The report is written.", FirstPass: []string{step}, Deadline: "in 50 minutes", Estimate: 10,
				// reported only once it is done, so that the run is measured and its one step is not
				Steps: []dueStep{{Id: step, Title: "Write report " + fmt.Sprint(number), State: "todo", Pass: 1, Estimate: 10, Makes: []string{file}}}}
			const delivered = "The report is written."
			dueGrade(t, desk.model, model, delivered, word)
			planned := role.turn(t, "", dueCall(t, "plan-"+step, "work_plan", plan))
			written := role.turn(t, "", dueWrite(t, "write-"+step, file, fmt.Sprintf("# Report %d\n\n%s\n", number, word)),
				dueCall(t, "done-"+step, "work_plan", plan.with(map[string]string{step: "done"})))
			ended := role.turn(t, delivered)
			if err := desk.view.Prompt(id, fmt.Sprintf("Write report %d in 50 minutes. It is about %s", number, word)); err != nil {
				t.Fatal(err)
			}
			role.request(ctx, t, planned)
			clock := desk.card(t, id).Clock
			planned.stall.Release()
			role.request(ctx, t, written)
			fit := desk.card(t, id).Fit
			desk.clock.advanceTo(t, clock.Requested.Add(taken))
			written.stall.Release()
			role.request(ctx, t, ended)
			ended.stall.Release()
			desk.idle(ctx, t, agent)
			if ready := desk.card(t, id).Clock; ready.FirstReady.IsZero() || !ready.FirstReady.Before(ready.Due) {
				t.Fatalf("report %d was delivered at %s, due %s:\n%s", number, ready.FirstReady, ready.Due, desk.tails())
			}
			return fit.ForecastMinutes
		}
		want := func(what string, forecast, minutes int) {
			t.Helper()
			if forecast != minutes {
				t.Fatalf("%s a 10-minute report is forecast at %d minutes, want %d", what, forecast, minutes)
			}
		}
		desk.clock.advanceTo(t, desk.start)
		// 15 of the 20 take a fifth longer than their estimate and 5 almost twice as long
		for i := range 20 {
			taken := 12 * time.Minute
			if i%4 == 3 {
				taken = 19*time.Minute + 30*time.Second
			}
			want("before 20 runs", report(taken), 17)
			if i == 10 {
				desk.interruptStore(t)
			}
		}
		// their 80th percentile is almost twice the estimate, so almost half the time is held back
		want("after 20 slow runs", report(10*time.Minute), 20)
		// 20 more on time call for none, and a quarter is held back still
		for range 19 {
			report(10 * time.Minute)
		}
		want("after 20 runs on time", report(10*time.Minute), 14)
		desk.says(t, due26Laptop, due26RunView, word)
	})
}
