//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-12: a program's deadline is its schedule's window, and an open-ended
// program gives each item its own (DESIGN-COMPUTE.md §35.12, QD-1980, QD-2046).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	due12Digest  = "morning-digest"
	due12Support = "support-mail"
	due12Notes   = "notes.md"
	due12Page    = "digest.md"
	due12Answers = "answers.md"
	due12Thanks  = "thanks.md"
)

// What the approval line of ur names.
var due12Waiting = regexp.MustCompile(`Waiting for approval ([0-9a-f-]+) on your devices\.`)

// Runs ur at the laptop's terminal, says yes to each question it asks, and
// answers an approval it waits for on Dana's phone. Returns what it printed.
func (self *dueDesk) urYes(ctx context.Context, t testing.TB, args ...string) string {
	t.Helper()
	window, cancel := context.WithTimeout(ctx, self.settings.TerminalTimeout)
	defer cancel()
	command := self.terminal.command(window, self.terminal.executable, args...)
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatalf("open a terminal for ur %v: %v", args, err)
	}
	defer terminal.Close()
	const question = "[y/N] "
	var output bytes.Buffer
	buffer := make([]byte, 4096)
	answered, approved := 0, false
	for {
		count, readErr := terminal.Read(buffer)
		output.Write(buffer[:count])
		for ; answered < strings.Count(output.String(), question); answered++ {
			if _, err := terminal.WriteString("y\n"); err != nil {
				t.Fatalf("answer ur %v: %v", args, err)
			}
		}
		if waiting := due12Waiting.FindStringSubmatch(output.String()); waiting != nil && !approved {
			approved = true
			self.approve(ctx, t, waiting[1])
		}
		if readErr != nil {
			// a Linux terminal ends with EIO once its last process has gone
			if err := command.Wait(); err != nil || !errors.Is(readErr, syscall.EIO) {
				t.Fatalf("ur %v: %v, %v\n%s", args, err, readErr, output.String())
			}
			shown := strings.ReplaceAll(output.String(), "\r\n", "\n")
			self.keepsText(due26Laptop, due26TerminalView, shown)
			return shown
		}
	}
}

// Dana reads the approval on her phone and gives it.
func (self *dueDesk) approve(ctx context.Context, t testing.TB, text string) {
	t.Helper()
	self.decide(ctx, t, text, sdk.SidecarDecisionApprove)
}

// Gives Dana's answer to what her phone shows of an approval, and returns what it showed.
func (self *dueDesk) decide(ctx context.Context, t testing.TB, text, decision string) *sdk.SidecarApprovalItem {
	t.Helper()
	id, err := sidecar.ParseId(text)
	if err != nil {
		t.Fatal(err)
	}
	if err := self.laptopRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	approvals := self.phone.GetApprovals()
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, id)
	if shown.Channel != "device" || shown.ApprovalId == nil {
		t.Fatalf("Dana's phone shows %+v", shown)
	}
	self.keepsText(due26Phone, due26CardView, shown.Text)
	s12SdkResult(ctx, t, decision+" on Dana's phone", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, shown, decision, callback)
	})
	if err := self.phoneRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := self.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	return shown
}

// Dana's laptop as her programs' runner, with her phone for its approvals.
func (self *dueDesk) hostPrograms(ctx context.Context, t testing.TB) {
	t.Helper()
	remove, err := self.daemon.HostLocalProgramSchedules(self.laptop.Sidecar().Identity().NetworkId)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
}

// Turns mail on in Dana's network, with one address a customer writes from and one support reads.
func (self *dueStack) openMail(ctx context.Context, t testing.TB) (mail *sidecar.MailClient, customer, support string) {
	t.Helper()
	settings := defaultWorldSmokeMailSettings()
	if err := worldAgeNetwork(ctx, self.network.NetworkId, settings.SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := self.world.VerifyNetwork(ctx, self.network, true, nil); err != nil {
		t.Fatal(err)
	}
	// a written policy lets people open their runs on their own other devices only by its rule (owner decision 1144)
	grants := append(slices.Clone(settings.AclGrants), `{"src": ["autogroup:member"], "dst": ["autogroup:self"], "allow": ["attach"]}`)
	policy := strings.TrimSuffix(worldAclPolicy(grants...), "}") + `, "evidenceDefault":["device"]}`
	if _, err := self.world.SaveAclPolicy(ctx, self.network, self.laptop, policy); err != nil {
		t.Fatal(err)
	}
	device, err := self.world.InstallDeviceGate(ctx, self.laptop, sidecar.SidecarActionAliasCreate)
	if err != nil {
		t.Fatal(err)
	}
	gate, ok := device.next.(*sidecar.ApprovalGate)
	if !ok || gate == nil {
		t.Fatal("the laptop has no approval gate of its own")
	}
	self.gate = gate
	// a mail comes at the time its program's run reads
	received := *settings.Mail
	received.Ingest = func(ingest *sidecar.MailIngestSettings) { ingest.SetPushTimeForTest(self.clock.moved) }
	if mail, err = self.world.StartMail(ctx, self.laptop, false, &received); err != nil {
		t.Fatal(err)
	}
	if _, err := self.world.EnableMail(ctx, self.laptop, mail, settings.Mail); err != nil {
		t.Fatal(err)
	}
	alias := func(name string) string {
		row, err := mail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: name})
		if err != nil || !row.Known || row.Address == "" {
			t.Fatalf("create the address %s: %v", name, err)
		}
		return row.Address
	}
	return mail, alias("customer"), alias("support")
}

// Saves a program of one agent in Dana's vault, trusted by her. Its manifest turns off the independent review every
// program starts with (§49.10), which IREV's tests watch.
func (self *dueDesk) saveProgram(ctx context.Context, t testing.TB, model string, program *sidecar.Program, tools ...string) sidecar.Id {
	t.Helper()
	core := self.laptop.Sidecar()
	program.Id, program.Kind, program.Entry, program.Trusted = sidecar.NewId(), sidecar.ProgramKindPrompt, program.Name, true
	program.Agents = []sidecar.ProgramAgent{{Role: "Writer", Spec: sidecar.HarnessAgentSpec{Name: program.Name, Profile: sidecar.HarnessProfileLocal,
		Model: model, Instructions: program.Description, Tools: tools, Reviewer: &sidecar.HarnessReviewer{Model: "auto"}}}}
	store, err := core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("save %s: %v", program.Name, err)
	}
	if err := self.laptopRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return program.Id
}

// The agent of the laptop's only run that isn't in known yet, which it joins.
func (self *dueDesk) newRun(ctx context.Context, t testing.TB, known map[sidecar.Id]bool) sidecar.HarnessAgent {
	t.Helper()
	for _, agent := range self.harness.Agents() {
		if !known[agent.Run().Id()] {
			known[agent.Run().Id()] = true
			return agent
		}
	}
	t.Fatal("the program's run has no agent on the laptop")
	return nil
}

// Dana opens a program's run on her phone, which shows it from its start. What
// is returned waits until the phone has shown these words too, and closes it.
func (self *dueDesk) opensOnPhone(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) func(last string) {
	t.Helper()
	id := agent.Id().String()
	phone := (&due6Desk{core: self.laptop.Sidecar(), view: self.view}).reachFrom(ctx, t, self.device)
	shown := &dueEvents{changed: make(chan struct{})}
	subscription := phone.view.AddListener(shown)
	t.Cleanup(subscription.Close)
	self.keeps(due26Phone, due26RunView, shown.shown)
	phone.open(ctx, t, &due6Run{name: agent.Name(), agentId: id, agent: agent})
	if err := phone.view.Watch(phone.laptop, userBot4Json(t, map[string]any{"agents": []string{id}, "from": map[string]uint64{id: 0}})); err != nil {
		t.Fatalf("follow %s from its start on the phone: %v", agent.Name(), err)
	}
	return func(last string) {
		t.Helper()
		awaitPassiveVaultT3(t, ctx, "the end of the run on the phone", func(context.Context) (bool, error) {
			return strings.Contains(shown.shown(), last), nil
		})
		phone.view.Unmanage(phone.laptop)
	}
}

// The clock of an agent's run, as its card reads it.
func (self *dueDesk) clockOf(t testing.TB, agent sidecar.HarnessAgent) sidecar.HarnessDeadline {
	t.Helper()
	clock, err := self.harness.Deadline(agent.Id(), agent.Run().Id())
	if err != nil {
		t.Fatalf("read %s's clock: %v", agent.Name(), err)
	}
	return *clock
}

// Fails unless a program's run began at start, and is due this many minutes later.
func due12WantWindow(t testing.TB, what string, clock sidecar.HarnessDeadline, start time.Time, minutes int) {
	t.Helper()
	due12WantDue(t, what, clock, start.Add(time.Duration(minutes)*time.Minute), sidecar.HarnessDeadlineProgram)
}

// The same with who set the time. A run starts within moments of its trigger, and its window runs from then (QD-1980).
func due12WantDue(t testing.TB, what string, clock sidecar.HarnessDeadline, due time.Time, source string) {
	t.Helper()
	if late := clock.Due.Sub(due); late < 0 || late >= time.Minute || clock.Source != source {
		t.Fatalf("%s is due %s from %q, want %s from %q", what, clock.Due.Local().Format(time.TimeOnly), clock.Source, due.Local().Format(time.TimeOnly), source)
	}
}

// The digest's plan. It would take an hour, which its schedule doesn't give it. It offers the weather, which a run with
// time left would start by itself had the plan promised it.
func due12Plan() duePlan {
	return duePlan{Goal: "Write the morning digest", Ask: "Write this morning's digest.", Done: "The digest is written.",
		FirstPass: []string{"notes", "digest"}, Deadline: "8:00 am", Estimate: 20, Later: []dueLater{{Text: "Add the weather", Why: "The news comes first.", Kind: "offer"}},
		Steps: []dueStep{{Id: "notes", Title: "Gather the notes", State: "doing", Pass: 1, Estimate: 10, Makes: []string{due12Notes}},
			{Id: "digest", Title: "Write the digest", State: "todo", Pass: 1, Estimate: 10, After: []string{"notes"}, Makes: []string{due12Page}},
			{Id: "weather", Title: "Add the weather", State: "todo", Pass: "later", Estimate: 1, Makes: []string{"weather.md"}}}}
}

// One digest, whole in its first answers, for the runs that only show their clock.
func (self *dueRole) due12Short(t testing.TB) []*dueTurn {
	t.Helper()
	plan := due12Plan()
	return []*dueTurn{
		self.turn(t, "", dueCall(t, "plan", "work_plan", plan)),
		self.turn(t, "", dueWrite(t, "notes", due12Notes, "# Notes\n"), dueWrite(t, "digest", due12Page, "# Digest\n"),
			dueCall(t, "done", "work_plan", plan.with(map[string]string{"notes": "done", "digest": "done"}))),
		self.turn(t, "The digest is written."),
	}
}

// DUE-12. Sam's 7:00 digest is due at 7:30, and each support mail two hours after it arrives.
func TestE2eUserDue12(t *testing.T) {
	digestServed, digestModel := dueNamedModel("due12-digest", nil)
	supportServed, supportModel := dueNamedModel("due12-support", nil)
	var customer, support string
	var mail *sidecar.MailClient
	withDueDesk(t, closeDueCase(t, "DUE-12", &dueOptions{Hour: 6, Models: []*sidecar.InferManifestModel{digestServed, supportServed},
		Mail: func(t testing.TB, ctx context.Context, stack *dueStack) {
			mail, customer, support = stack.openMail(ctx, t)
		},
	}), func(t testing.TB, ctx context.Context, desk *dueDesk) {
		desk.hostPrograms(ctx, t)
		clockTime := func(day, hour, minute int) time.Time { return desk.at(float64((day*24+hour-6)*60 + minute)) }
		digestId := desk.saveProgram(ctx, t, digestModel, &sidecar.Program{Name: due12Digest, Description: "Write this morning's digest.",
			// its manifest gives it 45 minutes where no window does
			Deadline: 45 * time.Minute}, "read", "write", "work_plan")
		role, known := desk.role(digestModel), map[sidecar.Id]bool{}

		// a run Sam starts by hand takes the program's own time, unless he gives his
		desk.clock.advanceTo(t, clockTime(0, 6, 0))
		for _, manual := range []struct {
			args    []string
			minutes int
			source  string
		}{{args: nil, minutes: 45, source: sidecar.HarnessDeadlineProgram}, {args: []string{"--deadline=" + clockTime(0, 6, 25).Format(time.RFC3339)}, minutes: 25, source: sidecar.HarnessDeadlinePerson}} {
			turns := role.due12Short(t)
			before := desk.clock.Now()
			if manual.args != nil {
				before = clockTime(0, 6, 0)
			}
			shown := desk.urYes(ctx, t, append([]string{"program", "run", digestId.String()}, manual.args...)...)
			if !strings.Contains(shown, "Started program "+digestId.String()) {
				t.Fatalf("ur program run printed\n%s", shown)
			}
			role.request(ctx, t, turns[0])
			agent := desk.newRun(ctx, t, known)
			due12WantDue(t, "a run started by hand", desk.clockOf(t, agent), before.Add(time.Duration(manual.minutes)*time.Minute), manual.source)
			for _, turn := range turns {
				turn.stall.Release()
			}
			desk.idle(ctx, t, agent)
		}

		// 1: "daily 07:00, due 07:30", approved on the phone
		shown := desk.urYes(ctx, t, "program", "schedule", digestId.String(), "daily 07:00 due 07:30", "--zone="+time.Local.String(),
			"--run-nano-usd=1000000", "--month-nano-usd=100000000")
		if !strings.Contains(shown, "Scheduled program "+digestId.String()) || !strings.Contains(shown, "07:30") || !strings.Contains(shown, "Tools: read, work_plan, write") {
			t.Fatalf("ur program schedule printed\n%s", shown)
		}
		plan := due12Plan()
		planned := role.turn(t, "", dueCall(t, "plan", "work_plan", plan))
		gathered := role.turn(t, "", dueWrite(t, "notes", due12Notes, "# Notes\n"), dueCall(t, "gathered", "work_plan", plan.with(map[string]string{"notes": "done", "digest": "doing"})))
		more := role.turn(t, "", dueCall(t, "more", "work_plan", plan.with(map[string]string{"notes": "done", "digest": "doing", "weather": "doing"})))
		wrote := role.turn(t, "", dueWrite(t, "digest", due12Page, "# Today's digest\n"), dueCall(t, "written", "work_plan", plan.with(map[string]string{"notes": "done", "digest": "done"})))
		finished := role.turn(t, "The digest is written.")
		desk.clock.advanceTo(t, clockTime(0, 7, 0))
		role.request(ctx, t, planned)
		agent := desk.newRun(ctx, t, known)
		due12WantWindow(t, "the 7:00 digest", desk.clockOf(t, agent), clockTime(0, 7, 0), 30)
		planned.stall.Release()
		dueWantWindowMeter(t, role.request(ctx, t, gathered), "0 of 30 min")
		desk.clock.advanceTo(t, desk.clockOf(t, agent).Requested.Add(15*time.Minute))
		gathered.stall.Release()
		dueWantWindowMeter(t, role.request(ctx, t, more), "15 of 30 min")
		// the time it asked for in its plan moved nothing
		clock := desk.clockOf(t, agent)
		due12WantWindow(t, "the 7:00 digest", clock, clockTime(0, 7, 0), 30)
		// a tenth of the time from its start, which was within moments of 7:00
		if window := clock.Due.Sub(clock.WrapAt); window > 3*time.Minute || window <= 3*time.Minute-6*time.Second || window != clock.Due.Sub(clock.Requested)/100*10 {
			t.Fatalf("the digest keeps %s to deliver", window)
		}
		desk.clock.advanceTo(t, clock.WrapAt.Add(20*time.Second))
		more.stall.Release()
		if refused := dueAnswer(t, role.request(ctx, t, wrote), "more"); !strings.Contains(refused, "finish the step in hand and deliver what works now") {
			t.Fatalf("a new step was started at 7:27:\n%s", refused)
		}
		desk.clock.advanceTo(t, clock.WrapAt.Add(2*time.Minute))
		wrote.stall.Release()
		role.request(ctx, t, finished)
		// what the laptop shows of the run until it ends and its agent closes
		desk.workspaceHolds(t, due12Page, "# Today's digest\n")
		if card := strings.Join(desk.lines(t, agent), "\n"); !strings.Contains(card, "due 7:30 am") {
			t.Fatalf("the digest's card reads\n%s", card)
		}
		finished.stall.Release()
		desk.idle(ctx, t, agent)
		if clock = desk.recordedDeadline(ctx, t, agent); clock.FirstReady.IsZero() || !clock.FirstReady.Before(clock.Due) || clock.FirstChecked != 2 {
			t.Fatalf("the digest delivered %d of 2 at %s, due %s", clock.FirstChecked, clock.FirstReady, clock.Due)
		}

		// 2: the open-ended support program, whose run has no deadline of its own
		supportId := desk.saveProgram(ctx, t, supportModel, &sidecar.Program{Name: due12Support, Description: "Answer the support mail.", ItemDeadline: 2 * time.Hour,
			DeclaredWork: &sidecar.AgentWorkPlan{Goal: "Answer support mail", OpenEnded: true, Steps: []sidecar.AgentWorkStep{
				{Id: "answer", Title: "Answer each mail", State: sidecar.AgentWorkDoing, Pass: sidecar.AgentWorkFirstPass, Estimate: 15, Makes: []string{due12Answers}},
				{Id: "thanks", Title: "Thank each customer", State: sidecar.AgentWorkTodo, Pass: sidecar.AgentWorkLater, Estimate: 5, Makes: []string{due12Thanks}}}}},
			"mail_list", "mail_read", "write", "work_plan", "work_items")
		helper := desk.role(supportModel)
		desk.clock.advanceTo(t, clockTime(0, 8, 50))
		items := func(id string, states ...string) *computetest.ScriptedToolCall {
			rows := []map[string]string{}
			for i := 0; i < len(states); i += 2 {
				rows = append(rows, map[string]string{"id": states[i], "name": "Mail " + fmt.Sprint(i/2+1), "state": states[i+1]})
			}
			return dueCall(t, id, "work_items", map[string]any{"step": "answer", "items": rows})
		}
		// the support agent's plan, with its later step in this state
		work := func(id, thanks string) *computetest.ScriptedToolCall {
			return dueCall(t, id, "work_plan", map[string]any{"goal": "Answer support mail", "open_ended": true, "done": "Each answer is written.",
				"first_pass": []string{"answer"}, "steps": []dueStep{{Id: "answer", Title: "Answer each mail", State: "doing", Pass: 1, Estimate: 15, Makes: []string{due12Answers}},
					{Id: "thanks", Title: "Thank each customer", State: thanks, Pass: "later", Estimate: 5, Makes: []string{due12Thanks}}}})
		}
		opened := helper.turn(t, "", work("open", "todo"))
		listed := helper.turn(t, "", dueCall(t, "list-1", "mail_list", map[string]any{"unread": true}))
		if shown := desk.urYes(ctx, t, "program", "run", supportId.String()); !strings.Contains(shown, "Started program "+supportId.String()) {
			t.Fatalf("ur program run printed\n%s", shown)
		}
		helper.request(ctx, t, opened)
		worker := desk.newRun(ctx, t, known)
		opened.stall.Release()
		helper.request(ctx, t, listed)
		if clock := desk.clockOf(t, worker); !clock.Due.IsZero() {
			t.Fatalf("an open-ended run is due %s", clock.Due)
		}

		// the 9:00 mail is due at 11:00
		desk.clock.advanceTo(t, clockTime(0, 9, 0))
		gate := "The gate code " + desk.privacy.word("DUE-12 mail")
		desk.arrives(ctx, t, mail, customer, support, gate, "It no longer works.")
		noted := helper.turn(t, "I'll take the gate code.")
		relisted := helper.turn(t, "", dueCall(t, "list-2", "mail_list", map[string]any{"unread": true}))
		listed.stall.Release()
		firstId := helper.listedMail(ctx, t, noted, gate)
		noted.release(items("item-1", firstId, "doing"))
		helper.request(ctx, t, relisted)

		// the 9:40 mail is due at 11:40, and so is one that came with it
		desk.clock.advanceTo(t, clockTime(0, 9, 40))
		desk.arrives(ctx, t, mail, customer, support, "The spare key", "Where is the spare key kept?")
		desk.arrives(ctx, t, mail, customer, support, "The bins", "Which day are the bins emptied?")
		added := helper.turn(t, "I'll take the spare key and the bins too.")
		both := helper.turn(t, "", dueWrite(t, "answer-1", due12Answers, "The new gate code is on its way.\n"))
		relisted.stall.Release()
		secondId := helper.listedMail(ctx, t, added, "The spare key")
		thirdId := helper.listedMail(ctx, t, added, "The bins")
		added.release(items("item-2", firstId, "doing", secondId, "doing", thirdId, "doing"))
		helper.request(ctx, t, both)
		// half a minute past, since what is left is rounded up to whole minutes
		desk.clock.advanceTo(t, clockTime(0, 9, 50).Add(30*time.Second))
		desk.wantItems(t, supportId, map[string]string{firstId: "70 min left · due 11:00 am", secondId: "110 min left · due 11:40 am", thirdId: "110 min left · due 11:40 am"})

		// the first is answered on time, and the second runs over with work that fits its half hour of grace
		answered := helper.turn(t, "", items("item-3", firstId, "done", secondId, "doing", thirdId, "doing"))
		desk.clock.advanceTo(t, clockTime(0, 10, 30))
		both.stall.Release()
		helper.request(ctx, t, answered)
		// past the deadline only the first pass goes on: the answer is written, and the later step is not started
		answer := "The spare key is at the desk of " + desk.privacy.word("DUE-12 answer") + ".\n"
		over := helper.turn(t, "", work("thank", "doing"), dueWrite(t, "answer-2", due12Answers, answer))
		answered.stall.Release()
		helper.request(ctx, t, over)
		desk.clock.advanceTo(t, clockTime(0, 11, 44).Add(30*time.Second))
		desk.wantItems(t, supportId, map[string]string{firstId: "Delivered 10:30 am · due 11:00 am", secondId: "Overdue 5 min · due 11:40 am"})
		desk.clock.advanceTo(t, clockTime(0, 11, 45).Add(30*time.Second))
		late := helper.turn(t, "", items("item-4", firstId, "done", secondId, "done", thirdId, "doing"))
		over.stall.Release()
		request := helper.request(ctx, t, late)
		if meter := dueMeter(t, request); !strings.Contains(meter, "Overdue 5 min · first pass 0 of 1") {
			t.Fatalf("the support agent reads %q past the item's deadline", meter)
		}
		if refused := dueAnswer(t, request, "thank"); !strings.Contains(refused, "finish the first pass first: step answer is open") {
			t.Fatalf("a later step was started while a mail was overdue:\n%s", refused)
		}
		desk.workspaceHolds(t, due12Answers, answer)

		// the bins' half hour of grace ends at 12:10, and with it the work on them
		tried := helper.turn(t, "", dueWrite(t, "answer-3", due12Answers, "The bins are emptied on Monday.\n"))
		late.stall.Release()
		helper.request(ctx, t, tried)
		desk.wantItems(t, supportId, map[string]string{firstId: "Delivered 10:30 am · due 11:00 am", secondId: "Delivered 11:45 am · due 11:40 am"})
		desk.clock.advanceTo(t, clockTime(0, 12, 10).Add(30*time.Second))
		desk.wantItems(t, supportId, map[string]string{secondId: "Delivered 11:45 am · due 11:40 am", thirdId: "Stopped · due 11:40 am"})
		dropped := helper.turn(t, "", items("item-5", firstId, "done", secondId, "done", thirdId, "blocked"))
		tried.stall.Release()
		if refused := dueAnswer(t, helper.request(ctx, t, dropped), "answer-3"); !strings.Contains(refused, "the item deadline has passed") {
			t.Fatalf("a mail was worked on past its grace:\n%s", refused)
		}
		desk.workspaceHolds(t, due12Answers, answer)
		const told = "Two mails are answered, and the bins are for tomorrow."
		closing := helper.turn(t, told)
		dropped.stall.Release()
		helper.request(ctx, t, closing)
		if clock := desk.clockOf(t, worker); !clock.Due.IsZero() {
			t.Fatalf("an open-ended run came to be due %s", clock.Due)
		}
		closePhone := desk.opensOnPhone(ctx, t, worker)
		closing.stall.Release()
		desk.idle(ctx, t, worker)
		closePhone(told)
		desk.interruptStore(t)

		// a changed window holds from the next run, and keeps the rest of what she approved
		if shown := desk.urYes(ctx, t, "program", "schedule", digestId.String(), "daily 07:00 due 07:20", "--zone="+time.Local.String()); !strings.Contains(shown, "Scheduled program "+digestId.String()) ||
			!strings.Contains(shown, "Tools: read, work_plan, write") || !strings.Contains(shown, "Up to 1000000 nano-USD per run and 100000000 per month.") {
			t.Fatalf("ur program schedule printed\n%s", shown)
		}
		next := role.due12Short(t)
		desk.clock.advanceTo(t, clockTime(1, 7, 0))
		role.request(ctx, t, next[0])
		again := desk.newRun(ctx, t, known)
		due12WantWindow(t, "the next day's digest", desk.clockOf(t, again), clockTime(1, 7, 0), 20)
		next[0].stall.Release()
		dueWantWindowMeter(t, role.request(ctx, t, next[1]), "0 of 20 min")
		for _, turn := range next {
			turn.stall.Release()
		}
		desk.idle(ctx, t, again)

		// the signed record keeps each run's own clock
		for _, run := range []struct {
			agent   sidecar.HarnessAgent
			start   time.Time
			minutes int
		}{{agent: agent, start: clockTime(0, 7, 0), minutes: 30}, {agent: again, start: clockTime(1, 7, 0), minutes: 20}} {
			record := desk.recordedDeadline(ctx, t, run.agent)
			due12WantWindow(t, "the record of "+run.agent.Name(), record, run.start, run.minutes)
			if record.FirstReady.IsZero() || !record.FirstReady.Before(record.Due) {
				t.Fatalf("the record keeps a first pass at %s, due %s", record.FirstReady, record.Due)
			}
		}
		desk.says(t, due26Phone, due26RunView, told)
		desk.says(t, due26Laptop, due26TerminalView, "Started program "+supportId.String(), "Scheduled program "+digestId.String())
		// what she approved on her phone, once with each window
		desk.says(t, due26Phone, due26CardView, "due 07:30", "due 07:20", "read", "write", "work_plan")
	})
}

// Fails unless the request's meter counts within this window.
func dueWantWindowMeter(t testing.TB, request *sidecar.InferRequest, want string) {
	t.Helper()
	if meter := dueMeter(t, request); !strings.Contains(meter, want) {
		t.Fatalf("the agent reads %q, want %q", meter, want)
	}
}

// A customer's mail reaches support, once.
func (self *dueDesk) arrives(ctx context.Context, t testing.TB, mail *sidecar.MailClient, from, to, subject, text string) {
	t.Helper()
	if _, err := mail.Send(ctx, &sidecar.MailSendArgs{From: from, To: []string{to}, Subject: subject, Text: text}); err != nil {
		t.Fatalf("send %q: %v", subject, err)
	}
	awaitPassiveVaultT3(t, ctx, "the mail to support", func(ctx context.Context) (bool, error) {
		page, err := mail.ListAddress(ctx, to, nil)
		if err != nil || page == nil {
			return false, err
		}
		found := 0
		for _, entry := range page.Entries {
			if entry.Entry.GetSubject() == subject {
				found++
			}
		}
		if found > 1 {
			return false, fmt.Errorf("%d copies of %q", found, subject)
		}
		return found == 1, nil
	})
}

// The id the agent's mail_list gave this subject, from the held turn's request.
func (self *dueRole) listedMail(ctx context.Context, t testing.TB, turn *dueTurn, subject string) string {
	t.Helper()
	request := self.request(ctx, t, turn)
	for _, message := range request.Messages {
		// the list comes between the marks of untrusted text
		text := message.Text()
		begin, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
		if message.Role != sidecar.InferRoleTool || begin < 0 || end < begin {
			continue
		}
		var listed struct {
			Messages []struct {
				Id      string `json:"id"`
				Subject string `json:"subject"`
			} `json:"messages"`
		}
		if json.Unmarshal([]byte(text[begin:end+1]), &listed) != nil {
			continue
		}
		for _, mail := range listed.Messages {
			if mail.Subject == subject {
				return mail.Id
			}
		}
	}
	t.Fatalf("mail_list never showed %q:\n%s", subject, dueText(request))
	return ""
}

// Lets a held answer go with these calls after its words, which it must have, for calls whose arguments only the
// request it answers could tell.
func (self *dueTurn) release(calls ...*computetest.ScriptedToolCall) {
	self.scripted.ToolCalls = calls
	self.stall.Release()
}

// Fails unless the program's page shows each item's time left, in the terminal and in the app.
func (self *dueDesk) wantItems(t testing.TB, program sidecar.Id, want map[string]string) {
	t.Helper()
	shown := self.ur(t.Context(), t, "program", "show", program.String(), "--items=answer")
	raw, err := self.app.Programs().Items(program.String(), `{"step":"answer"}`)
	if err != nil {
		t.Fatalf("read the program's items in the app: %v", err)
	}
	var page struct {
		Page sidecar.HarnessWorkItemPage `json:"page"`
	}
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatal(err)
	}
	for id, line := range want {
		if clock, ok := page.Page.Deadlines[id]; !ok || clock.CardLine() != line || !strings.Contains(shown, line) {
			t.Fatalf("the item reads %q in the app, want %q, and the terminal shows\n%s", clock.CardLine(), line, shown)
		}
	}
}

// The lines of an agent's card, as ur harness deadline prints them.
func (self *dueDesk) lines(t testing.TB, agent sidecar.HarnessAgent) []string {
	t.Helper()
	return strings.Split(self.ur(t.Context(), t, "harness", "deadline", agent.Name()), "\n")
}
