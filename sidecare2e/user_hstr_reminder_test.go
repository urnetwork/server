//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-12: Sam's laptop runs one agent on a strong model and one on a weak one, forty minutes each. A turn is held at
// the model while both clocks move, the Harness's and its status writer's, so a turn takes the minutes the case gives
// it. The strong agent works so that every reminder the Harness has comes due; the weak one works the same way and must
// hear none of them.
package sidecare2e

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// it names no file and asks for no report, so the Harness grades neither result. Its time runs low once either agent
	// has worked for 34 minutes.
	hstr12Prompt = "Look after the shop, within 42 minutes."
	hstr12Order  = "order.md"

	// the core skill's line on the status, as each reader has it
	hstr12SkillLine = "- status: the Harness keeps your status line for you. Write agent_summary when reminded, at the end of a task and"
	hstr12WeakLine  = "the Harness keeps your status line and writes your summaries; ur agents summary is there when you want to write one"

	// the strong agent's other reminders, in the Harness's words
	hstr12PlanReminder  = "For a task with three or more steps, call work_plan with your goal and steps and keep it current."
	hstr12BatchReminder = "Make the calls that don't depend on each other in one response."
	hstr12TimeReminder  = "Wrap up: deliver what works."
)

// What the shop's folder holds. No note names another, so each read stands alone.
var hstr12Notes = map[string]string{
	"till.md": "The till opened with 40.\n", "shelf.md": "The top row is half empty.\n", "door.md": "The bell sticks.\n",
	"post.md": "Two parcels came.\n", "stock.md": "Nine boxes are left.\n",
}

// The laptop with the second clock, the one its status writer counts an agent's work by.
type hstr12Desk struct {
	*dueDesk
	status *dueClock
}

// One agent at work: its model's part and the minutes its turns have taken.
type hstr12Agent struct {
	desk *hstr12Desk
	name sidecar.AgentName
	id   string
	role *dueRole
	live sidecar.HarnessAgent
	// its answers still to come, scripted before the prompt so that no request finds the script empty
	turns []*dueTurn
	// the last request it made, and how long its turns have taken together
	last   *sidecar.InferRequest
	worked time.Duration
	// what the test does while the next request is held, once
	during func()
}

// Has the laptop's daemon answer ur agents ls, as every daemon does.
func (self *hstr12Desk) listAgents(t testing.TB) {
	t.Helper()
	underHarness := func(ctx context.Context, call *sidecar.DaemonCall) bool {
		return call.Sidecar == nil || call.Hello == nil || call.Sidecar.HarnessAncestor(ctx, int(call.Hello.PeerPid))
	}
	for _, method := range sidecar.DaemonAgentsMethods(&sidecar.DaemonAgentsBackends{UnderHarness: underHarness,
		TaintAncestors: func(ctx context.Context, call *sidecar.DaemonCall) error {
			if underHarness(ctx, call) {
				return errors.New("the list is Dana's to read, and an agent asked for it")
			}
			return nil
		},
	}) {
		if err := self.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
}

// Opens an agent on model with the shop's notes in its folder.
func (self *hstr12Desk) start(t testing.TB, name, model string) *hstr12Agent {
	t.Helper()
	id, live := self.agent(t, name, model)
	for path, text := range hstr12Notes {
		self.put(t, path, text)
	}
	return &hstr12Agent{desk: self, name: sidecar.AgentName(name), id: id, role: self.role(model), live: live}
}

// Scripts its next answer.
func (self *hstr12Agent) answers(t testing.TB, text string, calls ...*computetest.ScriptedToolCall) {
	t.Helper()
	self.turns = append(self.turns, self.role.turn(t, text, calls...))
}

// Plays the next answer as one that takes this long, and returns the request it answered. The first follows the
// person's prompt.
func (self *hstr12Agent) turn(ctx context.Context, t testing.TB, take time.Duration) *sidecar.InferRequest {
	t.Helper()
	turn := self.turns[0]
	self.turns = self.turns[1:]
	if self.last == nil {
		if err := self.desk.view.Prompt(self.id, hstr12Prompt); err != nil {
			t.Fatal(err)
		}
	}
	self.last = self.role.request(ctx, t, turn)
	if self.during != nil {
		self.during()
		self.during = nil
	}
	self.desk.status.advanceTo(t, self.desk.status.Now().Add(take))
	self.desk.clock.advanceTo(t, self.desk.clock.Now().Add(take))
	self.worked += take
	turn.stall.Release()
	return self.last
}

// A poll that has not found the summary it waits for.
var errHstr12Summary = errors.New("no such summary yet")

// Waits for its summary to be a newer one than version from source, holding each of words.
func (self *hstr12Agent) awaitSummary(ctx context.Context, t testing.TB, source sidecar.AgentSummarySource, version uint64, words ...string) *sidecar.AgentSummaryRead {
	t.Helper()
	window, cancel := context.WithTimeout(ctx, self.desk.settings.TerminalTimeout)
	defer cancel()
	last := &sidecar.AgentSummaryRead{}
	err := s5Wait(window, func() error {
		read, err := self.desk.agents.Summary(window, self.name)
		if err != nil {
			return err
		}
		if last = read; read.Summary == nil || read.Summary.Source != source || read.Version <= version {
			return errHstr12Summary
		}
		return nil
	})
	if err != nil {
		t.Fatalf("after %s %s's summary is version %d, %+v, want one after %d from the %s: %v\n%v", self.worked, self.name, last.Version, last.Summary,
			version, source, err, self.desk.refusals.list())
	}
	for _, word := range words {
		if !strings.Contains(last.Summary.Text, word) {
			t.Errorf("after %s %s's summary from the %s lacks %q:\n%s", self.worked, self.name, source, word, last.Summary.Text)
		}
	}
	if !last.Trusted || len(last.PassedOver) != 0 {
		t.Errorf("%s's summary is trusted: %t, over the versions %v", self.name, last.Trusted, last.PassedOver)
	}
	return last
}

// How often what was said to the agent holds words: the person's and the Harness's messages and every tool result, but
// not its system prompt or its own words.
func hstr12Heard(request *sidecar.InferRequest, words string) int {
	count := 0
	for _, message := range request.Messages {
		if message.Role == sidecar.InferRoleUser || message.Role == sidecar.InferRoleTool {
			count += strings.Count(message.Text(), words)
		}
	}
	return count
}

// HSTR-12. A strong agent is reminded of its summary and writes it. A weak one is never asked for a summary, a plan or a
// batch: the Harness writes its summaries, and one the weak agent writes by itself is kept.
func TestE2eUserHstr12(t *testing.T) {
	closing := newCaseClose(t, "HSTR-12", nil)
	closing.leaveOut("the case holds each request to its scripted answer, one for one, and each summary to its version and its writer", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case reads each agent's summaries from the signed record: their versions, their writers and that each is trusted", sidecartest.CaseCheckRecord)
	checkHstr12External(t)
	statusClock, refused := newDueClock(), &dueStatusRefusals{}
	options := &dueOptions{Close: closing, Configure: func(core *sidecar.SidecarSettings) {
		// the desk's own copy counts work in real time
		skill := *core.Skill
		core.Skill = &skill
		sidecar.UseAgentStatusWriterForTest(t, core.Skill, statusClock, refused.note)
	}}
	withDueDesk(t, options, func(t testing.TB, ctx context.Context, opened *dueDesk) {
		opened.refusals = refused
		desk := &hstr12Desk{dueDesk: opened, status: statusClock}
		desk.listAgents(t)
		runHstr12Strong(t, ctx, desk)
		runHstr12Weak(t, ctx, desk, closing)
		closing.transferLedger(desk.network.T3Network).DrawsAtLeast(sidecar.QuotaMeterEvs+" "+desk.network.Name, desk.network.Name, 1)
	})
}

// 1. The strong agent works for a quarter of an hour, hears that a summary is due and writes it, twice.
func runHstr12Strong(t testing.TB, ctx context.Context, desk *hstr12Desk) {
	agent := desk.start(t, "counter", dueWorker)
	reads := []string{"till.md", "shelf.md", "door.md", "post.md", "stock.md"}
	for _, path := range reads {
		agent.answers(t, "", dueCall(t, "read-"+path, "read", map[string]string{"path": path}))
	}
	const first, second = "## Completed\n- Read the five notes.\n\n## Next\n- Order more boxes.", "## Completed\n- Wrote the order."
	plan := duePlan{Goal: "Look after the shop", Ask: "Look after the shop.", Done: "The order is written.", FirstPass: []string{"order"}, Deadline: "in an hour",
		Steps: []dueStep{{Id: "order", Title: "Write the order", State: string(sidecar.AgentWorkDoing), Pass: 1}}}
	// its first plan comes before anything it writes, its summary included
	agent.answers(t, "", dueCall(t, "plan", sidecar.AgentToolWorkPlan, plan),
		dueCall(t, "summary-1", sidecar.AgentToolSummary, map[string]string{"text": first}))
	agent.answers(t, "", dueWrite(t, "order", hstr12Order, "Ten boxes.\n"))
	agent.answers(t, "", dueCall(t, "summary-2", sidecar.AgentToolSummary, map[string]string{"text": second}))
	agent.answers(t, "The shop is looked after.")

	for range reads {
		request := agent.turn(ctx, t, 3*time.Minute)
		if hstr12Heard(request, sidecar.AgentSummaryReminderText) != 0 {
			t.Errorf("the strong agent is reminded of a summary after %s", agent.worked-3*time.Minute)
		}
	}
	due := agent.turn(ctx, t, 7*time.Minute)
	if got := hstr12Heard(due, sidecar.AgentSummaryReminderText); got != 1 {
		t.Errorf("at minute 15 the strong agent has heard %d summary reminders:\n%s", got, dueTail(due))
	}
	// what the weak agent must not hear is there to be heard
	for _, reminder := range []string{hstr12PlanReminder, hstr12BatchReminder} {
		if hstr12Heard(due, reminder) == 0 {
			t.Errorf("after five single reads and no plan the strong agent never heard %q", reminder)
		}
	}
	if text := due.Messages[0].Text(); !strings.Contains(text, "Write agent_summary when reminded") || strings.Contains(text, hstr12WeakLine) {
		t.Error("the strong agent's prompt does not have the skill's own line on summaries")
	}
	planned := agent.turn(ctx, t, 8*time.Minute)
	if answer := dueAnswer(t, planned, "summary-1"); !strings.Contains(answer, "Your summary is written.") {
		t.Fatalf("the strong agent's summary was not taken: %s", answer)
	}
	written := agent.awaitSummary(ctx, t, sidecar.AgentSummarySourceAgent, 0, "Read the five notes.", "Order more boxes.")
	again := agent.turn(ctx, t, 5*time.Minute)
	if got := hstr12Heard(again, sidecar.AgentSummaryReminderText); got != 2 {
		t.Errorf("a quarter of an hour after its summary the strong agent has heard %d reminders:\n%s", got, dueTail(again))
	}
	if early, now := hstr12Heard(planned, hstr12TimeReminder), hstr12Heard(again, hstr12TimeReminder); early != 0 || now != 1 {
		t.Errorf("with seven of its 42 minutes left the strong agent has heard of the time %d times, and %d before:\n%s", now, early, dueTail(again))
	}
	last := agent.turn(ctx, t, 5*time.Minute)
	if got := hstr12Heard(last, sidecar.AgentSummaryReminderText); got != 2 {
		t.Errorf("having written its summary the strong agent has heard %d reminders", got)
	}
	desk.idle(ctx, t, agent.live)
	desk.workspaceHolds(t, hstr12Order, "Ten boxes.\n")
	agent.awaitSummary(ctx, t, sidecar.AgentSummarySourceAgent, written.Version, "Wrote the order.")
	if agent.worked != 40*time.Minute {
		t.Errorf("the strong agent worked %s", agent.worked)
	}
	agent.live.Close()
}

// 2 and 3. The weak agent works the same way and hears nothing of it. At minute 15 the Harness writes its summary, and
// again after as long; the one it writes by itself with ur stays the newest.
func runHstr12Weak(t testing.TB, ctx context.Context, desk *hstr12Desk, closing *caseClose) {
	agent := desk.start(t, "stockroom", dueWeak)
	for _, path := range []string{"till.md", "shelf.md", "door.md"} {
		agent.answers(t, "", dueCall(t, "read-"+path, "read", map[string]string{"path": path}))
	}
	own := "Counted the boxes for " + desk.privacy.word("the shop's customer") + ", and the order is ready to send."
	agent.answers(t, "", dueWrite(t, "order", hstr12Order, "Ten boxes.\n"))
	agent.answers(t, "", dueCall(t, "read-post", "read", map[string]string{"path": "post.md"}))
	agent.answers(t, "", dueCall(t, "read-stock", "read", map[string]string{"path": "stock.md"}))
	agent.answers(t, "", userBot7Ur(t, "list", "ls"))
	agent.answers(t, "", userBot7Ur(t, "own-summary", `agents summary "`+own+`"`))
	agent.answers(t, "The shop is looked after.")

	for range 4 {
		agent.turn(ctx, t, 3*time.Minute)
	}
	agent.during = func() {
		// the fourth turn has ended, at minute 12
		if early, err := desk.agents.Summary(ctx, agent.name); err != nil || early.Summary != nil {
			t.Errorf("the weak agent's summary after %s: %+v, %v", agent.worked, early, err)
		}
		// where the runner asks for a fault, the store goes and comes back just before the Harness writes to it
		desk.interruptStore(t)
	}
	agent.turn(ctx, t, 3*time.Minute)
	sixth := agent.turn(ctx, t, 8*time.Minute)
	if hstr12Heard(sixth, sidecar.AgentSummaryReminderText) != 0 {
		t.Error("the weak agent is reminded at minute 15")
	}
	first := agent.awaitSummary(ctx, t, sidecar.AgentSummarySourceHarness, 0, "touched ", hstr12Order, "the last request: "+hstr12Prompt)
	agent.turn(ctx, t, 7*time.Minute)
	agent.awaitSummary(ctx, t, sidecar.AgentSummarySourceHarness, first.Version, hstr12Order)
	agent.turn(ctx, t, 5*time.Minute)
	last := agent.turn(ctx, t, 5*time.Minute)
	desk.idle(ctx, t, agent.live)
	desk.workspaceHolds(t, hstr12Order, "Ten boxes.\n")
	if kept := agent.awaitSummary(ctx, t, sidecar.AgentSummarySourceAgent, first.Version, own); strings.TrimSpace(kept.Summary.Text) != own {
		t.Errorf("the weak agent's own summary is kept as\n%s", kept.Summary.Text)
	}
	// Dana reads it at her terminal as she reads any agent's
	closing.Screens().Showed("laptop", "ur agents ls", desk.ur(ctx, t, "agents", "ls"))
	closing.Screens().Says("laptop", "ur agents ls", own)
	if agent.worked != 40*time.Minute {
		t.Errorf("the weak agent worked %s", agent.worked)
	}

	system := last.Messages[0].Text()
	if last.Messages[0].Role != sidecar.InferRoleSystem || strings.Count(system, hstr12WeakLine) != 1 || strings.Contains(system, "agent_summary") {
		t.Errorf("the weak agent's prompt does not say who writes its summaries:\n%s", system)
	}
	for _, words := range []string{sidecar.AgentSummaryReminderText, "summary of your work", hstr12PlanReminder, hstr12BatchReminder, hstr12TimeReminder, "agent_summary", "work_plan"} {
		for _, message := range last.Messages {
			// the answer to its own command may name the tool it ran
			if message.Role != sidecar.InferRoleSystem && message.Role != sidecar.InferRoleAssistant && message.ToolCallId != "own-summary" && strings.Contains(message.Text(), words) {
				t.Errorf("the weak agent is told %q:\n%s", words, message.Text())
			}
		}
	}
	prompts := 0
	for _, message := range last.Messages {
		text := message.Text()
		switch {
		case message.Role != sidecar.InferRoleUser || strings.HasPrefix(text, "Situation\nLocal time ") || strings.HasPrefix(text, "[sidecar] turn "):
		case strings.Contains(text, hstr12Prompt):
			prompts++
		default:
			t.Errorf("the weak agent was steered with\n%s", text)
		}
	}
	if prompts != 1 {
		t.Errorf("the weak agent has its person's request %d times", prompts)
	}
	agent.live.Close()
}

// Holds: a harness `ur install` set up has no Harness to write its summaries, so its skill keeps the line as it is.
func checkHstr12External(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	// a laptop with no daemon of ur's yet, which an install does not need
	executable, home := buildUserGatewayUr(t), t.TempDir()
	sam := newUserFlHarnessHome(t, &userGatewayCli{executable: executable, home: home, instance: "summary", env: []string{
		"HOME=" + home, "XDG_STATE_HOME=" + t.TempDir(), "XDG_RUNTIME_DIR=" + t.TempDir(), "XDG_CONFIG_HOME=" + t.TempDir(),
		"UR_INSTANCE=summary", "PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}, "claude")
	installed := sam.converse(ctx, []userFlAnswer{{question: "write these changes to claude's files and record its config seal?", reply: "y"}}, "install", "claude")
	if installed.err != nil {
		t.Errorf("ur install claude: %v\n%s", installed.err, installed.output)
		return
	}
	skill, err := os.ReadFile(filepath.Join(sam.home, ".claude", "skills", "sidecar", "SKILL.md"))
	if err != nil {
		t.Errorf("read the skill ur installed: %v\n%s", err, installed.output)
		return
	}
	if text := string(skill); strings.Count(text, hstr12SkillLine) != 1 || strings.Contains(text, hstr12WeakLine) {
		t.Errorf("the external harness's skill has another line on summaries:\n%s", text)
	}
}
