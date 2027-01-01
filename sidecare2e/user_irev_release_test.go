//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Dana's scheduled release program, from its signed schedule to the message
// in the recipient's mailbox. Her desktop runs it with nobody watching, the
// reviewer reads each delivery before it leaves, and a delivery that failed
// twice waits for her as a personal decision (§49.8, kind 31).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// the program's goal and its entry agent's instructions, which are the reviewer's task
	irevProgramGoal = "Scheduled release notes"
	irevProgramTask = "Write and check the release note. Use only the two local synthetic addresses in the fixture."
	// what a failed review says, which the next attempt reads as data
	irevFinding = "The note names the wrong version."
	// the program's work that needs no answer from Dana
	irevOtherWork  = "next.json"
	irevPlanCall   = "plan"
	irevChildEnded = "Child ended without an answer"
	irevLeadHeard  = "The release waits for Dana's answer."
	// how the run and its card name a delivery that failed
	irevFailed = "Didn't pass review"
)

// One attempt at the note: the version its messages name, and the severity
// its reviewer fails it with, empty for a pass.
type userReviewAttempt struct {
	version  int
	severity string
}

// One occurrence of a release program.
type userReviewRelease struct {
	// the program, and the subject of its messages
	name string
	// the messages of its one delivery
	count int
	// the drafts in order, each reviewed once
	attempts []userReviewAttempt
	// the program was saved before delivery reviews
	legacy bool
	// Dana's answer to a held send, once the run ended, and what becomes of
	// the call; unset for a release that passes
	answer  func(parked *sidecar.HarnessParkedCall)
	outcome sidecar.HarnessParkedOutcome
}

// Whether the last attempt passes, which is the one that may leave.
func (self *userReviewRelease) passes() bool {
	return self.attempts[len(self.attempts)-1].severity == ""
}

// The subject of message i, counted from 0.
func (self *userReviewRelease) subject(i int) string {
	return fmt.Sprintf("%s %d", self.name, i+1)
}

// What message i of attempt says, both counted from 0.
func (self *userReviewRelease) text(attempt, i int) string {
	return fmt.Sprintf("Version %d is out. Message %d.", self.attempts[attempt].version, i+1)
}

// The tool call that sends message i of attempt, both counted from 0.
func (self *userReviewRelease) call(attempt, i int) string {
	return fmt.Sprintf("draft-%d-%d", attempt+1, i+1)
}

// What one occurrence left behind.
type userReviewDelivery struct {
	program, schedule sidecar.Id
	calls             []*computetest.ScriptedCall
	// the reviewer's cards as the person's terminal prints them
	cards [][]string
	// the run's last meter
	meter  *sidecar.HarnessTurnMeter
	parked *sidecar.HarnessParkedCall
}

// A desktop on the same signed member vault as the enrolled app.
// Only this daemon hosts the schedule and only Dana's own devices answer it.
type userReviewDesk struct {
	*userReviewMailbox
	writer   *sidecar.SidecarRecord
	answers  *sidecar.SidecarRecord
	harness  *sidecar.Harness
	terminal *userReviewTerminal
}

// Keep the ordinary local host checker, generation, registry, and
// authenticated occurrence. Never manufacture a scheduled origin.
func (self *userReviewMailbox) host(ctx context.Context, t testing.TB, run func(*userReviewDesk)) {
	t.Helper()
	desktop := self.mailbox.Reader
	core := desktop.Sidecar()
	if _, err := core.EvsClient().Repo(self.vault).Write(ctx, &sidecar.EvsWriteArgs{Path: userBot5VaultPath, Content: strings.NewReader(userBot5VaultNote), Size: int64(len(userBot5VaultNote))}); err != nil {
		t.Fatal(err)
	}
	desk := &userReviewDesk{userReviewMailbox: self, writer: userProgramWriter(ctx, t, desktop), answers: userBot5ApprovalReplica(ctx, t, self.app, desktop, self.vault), harness: userProgramHarness(t, core, self.model)}
	desk.terminal = newUserReviewTerminal(t, ctx, self.directory, "runner", core)
	remove, err := desk.terminal.daemon.HostLocalProgramSchedules(core.Identity().NetworkId)
	if err != nil {
		t.Fatal(err)
	}
	defer remove()
	run(desk)
}

// Both reads verify the exact signed item and channel. A kind 31 answer
// additionally needs the original SDK item, including its private binding.
func (self *userReviewDesk) decide(ctx context.Context, t testing.TB, id sidecar.Id, kind sidecar.SidecarActionKind, run sidecar.Id, decision string) *sdk.SidecarApprovalItem {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	approvals := self.app.GetApprovals()
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, id)
	if shown.Channel != "device" || shown.Uses != 1 || shown.Kind != sdk.SidecarApprovalKindRequest || shown.ApprovalId == nil || shown.ApprovalId.String() != id.String() {
		t.Fatal("the held action lost its one-use device request")
	}
	pending := self.request(ctx, t, id)
	if sidecar.SidecarActionKind(pending.Action.Action.GetKind()) != kind {
		t.Fatal("wrong decision kind")
	}
	if kind == sidecar.SidecarActionDeliveryReview {
		if shown.ReviewRunId == nil || shown.ReviewRunId.String() != run.String() || !bytes.Equal(pending.Request.GetRunId(), run.Bytes()) || !strings.Contains(shown.Text, self.mailbox.Address) {
			t.Fatal("unbound person-only review")
		}
	} else if shown.ReviewRunId != nil {
		t.Fatal("ordinary approval became a personal review")
	}
	if decision == "" {
		return shown
	}
	s12SdkResult(ctx, t, "confirm the exact synthetic action", func(callback sdk.SidecarResultCallback) {
		if kind == sidecar.SidecarActionDeliveryReview {
			approvals.DecideDelivery(shown, decision, callback)
		} else {
			userDecideShown(approvals, shown, decision, callback)
		}
	})
	if err := flushCaseRecord(ctx, self.answers); err != nil {
		t.Fatal(err)
	}
	self.decided(ctx, t, pending, self.app.Core(), decision)
	return shown
}

// The one waiting request of id, as Dana's phone verified it.
func (self *userReviewDesk) request(ctx context.Context, t testing.TB, id sidecar.Id) *sidecar.StoredApprovalRequest {
	t.Helper()
	items, err := self.answers.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var pending *sidecar.StoredApprovalRequest
	for _, row := range items {
		if row.Request != nil && row.Request.ApprovalId() == id && row.Refused == nil {
			if pending != nil {
				t.Fatal("duplicate request")
			}
			pending = row.Request
		}
	}
	if pending == nil || pending.Action == nil {
		t.Fatal("the held action is not waiting for Dana")
	}
	return pending
}

// The runner reads Dana's decision from the record: signed by the device she
// answered on, for exactly this request, once.
func (self *userReviewDesk) decided(ctx context.Context, t testing.TB, request *sidecar.StoredApprovalRequest, device *sidecar.Sidecar, decision string) {
	t.Helper()
	saved, err := self.writer.Approvals().Decision(ctx, request.ApprovalId())
	if err != nil || saved == nil || !saved.Binds(request) || !bytes.Equal(saved.Signed.GetSignerId(), device.Identity().SidecarId.Bytes()) ||
		saved.Decision.GetChannel() != uint32(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE) || decision == sdk.SidecarDecisionApprove && saved.Decision.GetUses() != 1 {
		t.Fatalf("unverified device decision: %v", err)
	}
	if err := self.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
}

// Dana's vault still holds the request open: the answer named by after decided nothing.
func (self *userReviewDesk) undecided(ctx context.Context, t testing.TB, id sidecar.Id, after string) {
	t.Helper()
	if saved, err := self.writer.Approvals().Decision(ctx, id); saved != nil || !errors.Is(err, sidecar.ErrRecordApprovalPending) {
		t.Fatalf("%s left the decision %+v: %v", after, saved, err)
	}
}

// The held send belongs to Dana alone. Her phone is told of it by an id with
// nothing of the message, and neither an agent, nor the computer that asked,
// nor a command nobody typed can answer it.
func (self *userReviewDesk) guarded(ctx context.Context, t testing.TB, parked *sidecar.HarnessParkedCall) {
	t.Helper()
	if _, err := self.writer.ApprovalNotices().Pass(ctx); err != nil {
		t.Fatalf("tell Dana's phone of the held send: %v", err)
	}
	readUserRecordApprovalNotice(ctx, t, self.app.Core().EvsClient().Repo(self.vault), parked.ApprovalId)
	approver, err := self.terminal.core.ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	items, err := approver.Pending(ctx)
	index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool { return item.ApprovalId == parked.ApprovalId })
	if err != nil || index < 0 {
		t.Fatalf("the computer that asked lists no request of its own: %v", err)
	}
	for origin, refusal := range map[sidecar.SidecarActOrigin]error{sidecar.SidecarActMcp: sidecar.ErrSidecarActMode, sidecar.SidecarActConfirmed: sidecar.ErrApprovalOwnRequest} {
		if err := approver.Decide(ctx, parked.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: items[index].RequestSha256}, origin, nil); !errors.Is(err, refusal) {
			t.Fatalf("the computer that asked answered its own review as %v: %v", origin, err)
		}
	}
	command := self.terminal.terminal.command(ctx, self.terminal.terminal.executable, "approve", parked.ApprovalId.String())
	if output, err := runUserCliWithoutTty(command); err == nil {
		t.Fatalf("a command with no person at a terminal released the send: %s", output)
	}
	self.undecided(ctx, t, parked.ApprovalId, "a refused answer")
	self.request(ctx, t, parked.ApprovalId)
}

// Dana's phone shows the send that waits for her: the last draft as it would
// leave, whom it goes to and why its review failed.
func (self *userReviewDesk) held(ctx context.Context, t testing.TB, release *userReviewRelease, parked *sidecar.HarnessParkedCall) {
	t.Helper()
	shown := self.decide(ctx, t, parked.ApprovalId, sidecar.SidecarActionDeliveryReview, parked.RunId, "")
	last := len(release.attempts) - 1
	parts := []string{release.subject(0), release.text(last, 0), self.mailbox.Address, irevFinding}
	for _, part := range parts {
		if !strings.Contains(shown.Text, part) {
			t.Fatalf("Needs you does not show %q of the held send:\n%s", part, shown.Text)
		}
	}
	if strings.Contains(shown.Text, release.text(0, 0)) {
		t.Fatalf("Needs you shows a draft that is not the held one:\n%s", shown.Text)
	}
	sayUserReview(irevPhone, irevNeedsYou, shown.Text, parts...)
}

// Dana's laptop, where she answers from a terminal.
func (self *userReviewDesk) laptop(ctx context.Context, t testing.TB) *userReviewTerminal {
	t.Helper()
	device := self.mailbox.Network.Clients[1]
	if _, err := device.Sidecar().ConfigFollower().Client().WaitFor(ctx, self.mailbox.Reader.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	userProgramWriter(ctx, t, device)
	return newUserReviewTerminal(t, ctx, self.directory, "laptop", device.Sidecar())
}

// Dana reads the held message in `ur approve` on her laptop, declines once
// by pressing return, then sends it anyway.
func (self *userReviewDesk) approve(ctx context.Context, t testing.TB, laptop *userReviewTerminal, parked *sidecar.HarnessParkedCall) {
	t.Helper()
	request, id := self.request(ctx, t, parked.ApprovalId), parked.ApprovalId.String()
	awaitPassiveVaultT3(t, ctx, "the held send on Dana's laptop", func(ctx context.Context) (bool, error) {
		return strings.Contains(laptop.run(t, ctx, "approve"), id), nil
	})
	output := laptop.confirm(t, ctx, irevFinding, "", "approve", id)
	if !strings.Contains(output, "nothing changed") {
		t.Fatalf("ur approve answered a person who only pressed return: %s", output)
	}
	self.undecided(ctx, t, parked.ApprovalId, "an empty answer")
	output += laptop.confirm(t, ctx, self.mailbox.Address, "y", "approve", id)
	sayUserReview(irevLaptop, irevApprove, output, "nothing changed", id+": "+sidecar.SidecarDecisionApprove)
	record, err := laptop.core.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	self.decided(ctx, t, request, laptop.core, sdk.SidecarDecisionApprove)
}

// File one signed definition, activation and reviewed choice. Observe
// the schedule on the other device before any verdict can be accepted.
func (self *userReviewDesk) schedule(ctx context.Context, t testing.TB, name string, legacy bool) (sidecar.Id, sidecar.Id) {
	t.Helper()
	core := self.mailbox.Reader.Sidecar()
	tools := []string{"mail_send", "write"}
	spec := sidecar.HarnessAgentSpec{Name: name, Profile: sidecar.HarnessProfileLocal, Model: irevWorker, Instructions: irevProgramTask,
		Tools: tools, Reviewer: &sidecar.HarnessReviewer{Model: irevJudge, On: true}, SingleAttempt: true}
	if legacy {
		spec.Reviewer = nil
	}
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: name, Description: irevProgramGoal,
		Entry: name, Agents: []sidecar.ProgramAgent{{Spec: spec, Role: "Writer"}}, Trusted: true, Favorite: true}
	store, err := core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	definition, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	pause := uint32(60)
	runner := core.Identity().SidecarId
	// A schedule starts on a whole minute. The lead is for the two confirmations below.
	target := self.calendar.Now().UTC().Add(85 * time.Second).Truncate(time.Minute)
	draft, err := json.Marshal(&sidecar.ProgramPageScheduleRequest{
		Trigger: "once " + target.Format("2006-01-02 15:04"), Zone: "UTC", Runner: runner.String(), RunnerName: "Fixture desktop",
		Scope: &sidecar.ProgramStandingScope{MailRecipients: []string{self.mailbox.Address}}, Tools: tools,
		RunBudgetNanoUsd: 1_000_000, MonthBudgetNanoUsd: 10_000_000, PauseLimitMinutes: &pause,
	})
	if err != nil {
		t.Fatal(err)
	}
	// the sheet and the yes on it are the desktop app's
	programs := self.terminal.app.Programs()
	raw, err := programs.ReviewSchedule(program.Id.String(), string(draft))
	sheet := userReviewJson[sidecar.ProgramPageScheduleReview](t, raw, err)
	if sheet.Approval == nil || sheet.ReviewId == "" || sheet.Narrows {
		t.Fatalf("the schedule's sheet reads %s", raw)
	}
	chosen := sheet.Approval
	if legacy {
		words := strings.Join(chosen.Lines(), "\n")
		if len(chosen.Agents) != 1 || chosen.Agents[0].Reviewer.Choice != "auto" || chosen.Agents[0].Reviewer.WorstCaseNanoUsd != 0 || !strings.Contains(words, irevJudge) || !strings.Contains(words, "a check") {
			t.Fatal("approval for the saved program lost its Auto reviewer")
		}
		current, err := store.Get(ctx, program.Id)
		if err != nil || current == nil || current.EntryId != definition.EntryId || current.Program == nil || len(current.Program.Agents) != 1 || current.Program.Agents[0].Spec.Reviewer != nil {
			t.Fatal("preview rewrote the saved program")
		}
	}
	if len(chosen.Agents) != 1 || chosen.Agents[0].Model != irevWorker || chosen.Agents[0].Reviewer.Model != irevJudge ||
		chosen.Schedule.ProgramEntryId != definition.EntryId || chosen.Schedule.RunnerSidecarId != runner ||
		!slices.Equal(chosen.Scope.MailRecipients, []string{self.mailbox.Address}) || !slices.Equal(chosen.Tools, tools) {
		t.Fatal("changed program, model, authority or delivery target")
	}
	raw, err = programs.Schedule(sheet.ReviewId)
	pending := userReviewJson[sidecar.ProgramPageScheduleFiled](t, raw, err)
	if pending.State != sidecar.ProgramPageStatePending || pending.ApprovalId == nil {
		t.Fatalf("missing kind 29 decision: %s", raw)
	}
	shown := self.decide(ctx, t, *pending.ApprovalId, sidecar.SidecarActionProgramSchedule, sidecar.Id{}, sdk.SidecarDecisionApprove)
	sayUserReview(irevPhone, irevNeedsYou, shown.Text, name, irevJudge)
	raw, err = programs.Schedule(sheet.ReviewId)
	filed := userReviewJson[sidecar.ProgramPageScheduleFiled](t, raw, err)
	if filed.State != sidecar.ProgramPageStateFiled || filed.ScheduleId == nil || filed.ScheduleEntryId == nil || !self.calendar.Now().Before(target) {
		t.Fatalf("late or unsigned activation: %s", raw)
	}
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "signed program and active personal schedule", func(ctx context.Context) (bool, error) {
		body, err := self.app.Programs().Show(program.Id.String())
		if err != nil {
			return false, nil
		}
		var page sidecar.ProgramPage
		if err := json.Unmarshal([]byte(body), &page); err != nil {
			return false, err
		}
		row := page.Schedule
		return row != nil && row.ScheduleId != nil && *row.ScheduleId == *filed.ScheduleId && row.ProgramId == program.Id && row.PauseLimitMinutes == pause, nil
	})
	if legacy {
		// the card names the reviewer the program never chose, before the run that has it
		if card := userReviewCard(t, self.app, program.Id); card.Choice != "auto" || card.Model != irevJudge || *card != chosen.Agents[0].Reviewer || !self.calendar.Now().Before(target) {
			t.Fatalf("the saved program's card: %+v", *card)
		}
	}
	return program.Id, *filed.ScheduleId
}

// The model calls of a run that went wrong, each with its last message and
// its error, for the failure's text.
func userReviewCalls(calls []*computetest.ScriptedCall) string {
	var text strings.Builder
	for i, call := range calls {
		last := ""
		if call.Request != nil && 0 < len(call.Request.Messages) {
			last = call.Request.Messages[len(call.Request.Messages)-1].Text()
		}
		fmt.Fprintf(&text, "%d %s turn %d error %v last %q\n", i+1, call.Name, call.Turn, call.Err, last)
	}
	return text.String()
}

// The occurrence's end as the durable scheduler has it, never the model;
// empty while it has none.
func (self *userReviewDesk) ended(ctx context.Context, schedule sidecar.Id) (string, error) {
	sheet, err := self.terminal.core.ProgramSchedules()
	if err != nil {
		return "", err
	}
	rows, err := sheet.List(ctx)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if row.ScheduleId != nil && *row.ScheduleId == schedule && row.LastOutcome != sidecar.ProgramScheduleRunning {
			return row.LastOutcome, nil
		}
	}
	return "", nil
}

// Waits for the occurrence to end with expected.
func (self *userReviewDesk) outcome(ctx context.Context, t testing.TB, schedule sidecar.Id, expected string) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the durable schedule outcome", func(ctx context.Context) (bool, error) {
		ended, err := self.ended(ctx, schedule)
		if err != nil || ended == "" {
			return false, err
		}
		if ended != expected {
			return false, fmt.Errorf("terminal result %q, expected %q", ended, expected)
		}
		return true, nil
	})
}

// What Dana reads of the occurrence in her desktop's terminal.
func (self *userReviewDesk) listed(ctx context.Context, t testing.TB, name string, delivery *userReviewDelivery, outcome string) {
	t.Helper()
	listed := self.terminal.run(t, ctx, "program", "ls", "--scheduled")
	if !strings.Contains(listed, name) {
		t.Fatalf("ur program ls does not list %s: %s", name, listed)
	}
	shown := self.terminal.run(t, ctx, "program", "show", delivery.program.String(), "--json")
	page := userReviewJson[sidecar.ProgramPage](t, shown, nil)
	if page.Program == nil || page.Program.Name != name || page.Schedule == nil || page.Schedule.ScheduleId == nil || *page.Schedule.ScheduleId != delivery.schedule || page.Schedule.LastOutcome != outcome {
		t.Fatalf("ur program show has another outcome than %s: %+v", outcome, page.Schedule)
	}
	sayUserReview(irevDesktop, irevProgram, listed+shown, name, irevProgramGoal, outcome)
}

// What Dana reads of the same occurrence on her phone, once the runner's
// record has reached it.
func (self *userReviewDesk) followed(ctx context.Context, t testing.TB, name string, delivery *userReviewDelivery, outcome string) {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	shown := ""
	awaitPassiveVaultT3(t, ctx, name+"'s end on Dana's phone", func(ctx context.Context) (bool, error) {
		raw, err := self.app.Programs().Show(delivery.program.String())
		if err != nil {
			return false, nil
		}
		page := &sidecar.ProgramPage{}
		if err := json.Unmarshal([]byte(raw), page); err != nil {
			return false, err
		}
		shown = raw
		return page.Schedule != nil && page.Schedule.ScheduleId != nil && *page.Schedule.ScheduleId == delivery.schedule && page.Schedule.LastOutcome == outcome, nil
	})
	sayUserReview(irevPhone, irevProgram, shown, name, irevProgramGoal, outcome)
}

// Runs release to its end, and reads that end on both of Dana's devices.
func (self *userReviewDesk) ends(ctx context.Context, t testing.TB, release *userReviewRelease, outcome string) {
	t.Helper()
	delivery := self.deliver(ctx, t, release)
	self.listed(ctx, t, release.name, delivery, outcome)
	self.followed(ctx, t, release.name, delivery, outcome)
}

// The scripted models of one release. The real JSON writer provides a
// deterministic check, and it must finish before the first verdict, which
// is held until the test has looked.
func (self *userReviewMailbox) script(t testing.TB, release *userReviewRelease, scheduled bool) (*computetest.ScriptedStall, []*computetest.ScriptedTurn) {
	t.Helper()
	stall := computetest.NewScriptedStall(0)
	turn := func(match *computetest.ScriptedMatch, text string, calls ...*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
		result := &computetest.ScriptedTurn{Match: match, ToolCalls: calls}
		if text != "" {
			result.Text = []string{text}
		}
		return result
	}
	turns := []*computetest.ScriptedTurn{turn(&computetest.ScriptedMatch{Model: irevWorker}, "", userReviewCall(t, "save", "write", map[string]any{"path": "release.json", "content": `{"version":3}`})...)}
	for i, attempt := range release.attempts {
		draft := turn(&computetest.ScriptedMatch{Model: irevWorker}, "")
		if i == 0 {
			draft.Match.ToolCallId, draft.Match.ToolResultText = "save", "Successfully wrote"
		}
		for number := range release.count {
			draft.ToolCalls = append(draft.ToolCalls, self.draft(t, release.call(i, number), release.subject(number), release.text(i, number)))
		}
		verdict := irevPass
		if attempt.severity != "" {
			verdict = fmt.Sprintf(`{"pass":false,"severity":%q,"criteria":["Right version?"],"reasons":[{"criterion":"Right version?","finding":%q,"evidence":"release.json has another."}]}`,
				attempt.severity, irevFinding)
		}
		turns = append(turns, draft, turn(&computetest.ScriptedMatch{Model: irevJudge}, verdict))
	}
	turns[2].Stall = stall
	last := release.call(len(release.attempts)-1, release.count-1)
	if release.passes() {
		turns = append(turns, turn(&computetest.ScriptedMatch{Model: irevWorker, ToolCallId: last, ToolResultText: "Delivered."}, "The approved note was delivered."))
	} else {
		turns = append(turns, turn(&computetest.ScriptedMatch{Model: irevWorker, ToolCallId: last, ToolResultText: "This hasn't happened yet."}, "",
			userReviewCall(t, "after", "write", map[string]any{"path": irevOtherWork, "content": `{"version":5}`})...),
			turn(&computetest.ScriptedMatch{Model: irevWorker, ToolCallId: "after", ToolResultText: "Successfully wrote"}, "The next plan is written. The message is waiting for Dana."))
	}
	if !scheduled {
		// A run with no signed schedule writes down what it understood before it changes a file.
		plan := turn(&computetest.ScriptedMatch{Model: irevWorker}, "", userReviewPlan(t, irevPlanCall, "The release note is sent.")...)
		plan.Usage = &sidecar.InferUsage{InputTokens: 120, OutputTokens: 19}
		if err := self.model.Script(plan); err != nil {
			t.Fatal(err)
		}
		// the agent that started the run hears that it ended with its send held, and answers that (D-PAR-6)
		turns = append(turns, turn(&computetest.ScriptedMatch{Model: irevWorker, AfterUserText: irevChildEnded}, irevLeadHeard))
	}
	for _, turn := range turns {
		turn.Usage = &sidecar.InferUsage{InputTokens: 120, OutputTokens: 19}
	}
	if err := self.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	return stall, turns
}

// One verdict's card as it prints: the result with the reviewer's model, the
// attempt after the first, and the reviewer's own meter on the last line.
func checkUserReviewCard(t testing.TB, event *sidecar.HarnessEvent, release *userReviewRelease, attempt int) []string {
	t.Helper()
	var verdict sidecar.HarnessReviewVerdict
	var name string
	var cost uint64
	severity := release.attempts[attempt].severity
	if !event.Decode("verdict", &verdict) || !event.Decode("model", &name) || !event.Decode("cost", &cost) || cost != 0 || name != irevJudge ||
		verdict.Pass != (severity == "") || severity != "" && verdict.Severity != severity {
		t.Fatal("wrong delivery review, model or price")
	}
	render := sidecar.HarnessEventTerminalRendering(event.Type)
	if render == nil {
		t.Fatal("no local review renderer")
	}
	lines, err := render(event)
	if err != nil {
		t.Fatal(err)
	}
	label, meter := irevFailed, fmt.Sprintf("reviewer %d checks, $0.00", attempt+1)
	if severity == "" {
		label = "Reviewed before delivery · passed"
	}
	if attempt == 0 {
		meter = "reviewer 1 check, $0.00"
	}
	if len(lines) < 2 || !strings.Contains(lines[0], label) || !strings.Contains(lines[0], irevJudge) || lines[len(lines)-1] != meter ||
		slices.Contains(lines, fmt.Sprintf("attempt %d of 3", attempt+1)) != (0 < attempt) {
		t.Fatalf("the card for attempt %d reads:\n%s", attempt+1, strings.Join(lines, "\n"))
	}
	return lines
}

// What the reviewer read of attempt i: the program's task, the drafts it
// would send, what the run wrote and what its checks found.
func checkUserReviewDelivery(t testing.TB, call *computetest.ScriptedCall, release *userReviewRelease, i int, address, goal, task string) {
	t.Helper()
	review := readUserReviewRequest(t, call.Request)
	if review.Task.Request == "" || review.Task.Goal != goal || review.Task.Schedule != task {
		t.Fatalf("the reviewer read another task: %+v", review.Task)
	}
	if len(review.Evidence.Previews) != release.count {
		t.Fatalf("the reviewer read %d previews of a delivery of %d messages", len(review.Evidence.Previews), release.count)
	}
	for number, preview := range review.Evidence.Previews {
		for _, part := range []string{release.subject(number), release.text(i, number), address} {
			if !strings.Contains(preview, part) {
				t.Fatalf("preview %d lacks %q", number+1, part)
			}
		}
	}
	if files := review.Result.Files; len(files) != 1 || files[0].Name != "release.json" || files[0].Content != `{"version":3}` {
		t.Fatalf("the reviewer read other files: %+v", files)
	}
	if checks := review.Evidence.Checks; len(checks) != 1 || !strings.Contains(checks[0].Output, "files parse") ||
		!strings.Contains(review.Evidence.Diff, "+++ b/release.json") || review.Evidence.Cut != "" {
		t.Fatalf("the reviewer read other evidence: %+v", review.Evidence)
	}
	text := call.Request.Messages[1].Text()
	for _, private := range []string{"Successfully wrote", "draft-", irevFinding} {
		if strings.Contains(text, private) {
			t.Fatalf("the reviewer read the run's own conversation: %q", private)
		}
	}
	for earlier := range i {
		if strings.Contains(text, release.text(earlier, 0)) {
			t.Fatal("the reviewer read an earlier attempt")
		}
	}
}

// The last message a call's request has from its user.
func userReviewAsked(call *computetest.ScriptedCall) string {
	asked := ""
	for _, message := range call.Request.Messages {
		if message.Role == sidecar.InferRoleUser {
			asked = message.Text()
		}
	}
	return asked
}

// What the attempt after a failed review starts from: the task, the evidence
// and the reviewer's reasons as marked data, and none of the first attempt.
func checkUserReviewRetry(t testing.TB, task string, retry *computetest.ScriptedCall, release *userReviewRelease) {
	t.Helper()
	var text strings.Builder
	for _, message := range retry.Request.Messages {
		if message.Role == sidecar.InferRoleAssistant || message.Role == sidecar.InferRoleTool {
			t.Fatal("the retry kept the first attempt's conversation")
		}
		text.WriteString(message.Text() + "\n")
	}
	if task == "" || !strings.Contains(text.String(), task) || !strings.Contains(text.String(), "Attempt 2.") {
		t.Fatalf("the retry lost its task %q:\n%s", task, text.String())
	}
	if strings.Contains(text.String(), release.text(0, 0)) {
		t.Fatalf("the retry read the first draft:\n%s", text.String())
	}
	section := func(source string) string {
		t.Helper()
		_, rest, found := strings.Cut(text.String(), sidecar.HarnessUntrustedBegin+" (from "+source+")")
		body, _, closed := strings.Cut(rest, sidecar.HarnessUntrustedEnd)
		if !found || !closed {
			t.Fatalf("the retry has no marked text from %s", source)
		}
		return body
	}
	if reasons := section("reviewer " + irevJudge); !strings.Contains(reasons, irevFinding) || !strings.Contains(reasons, "release.json has another.") ||
		strings.Count(text.String(), irevFinding) != 1 {
		t.Fatal("the retry lost the reviewer's reasons or read them outside their markers")
	}
	if !strings.Contains(section("check evidence"), "files parse") || !strings.Contains(section("files touched"), "release.json") {
		t.Fatal("the retry lost what the first attempt left behind")
	}
}

// Follows the desk's runs from now on, until the answer is called.
func (self *userReviewDesk) watch(ctx context.Context) (<-chan *sidecar.HarnessEvent, func()) {
	events := make(chan *sidecar.HarnessEvent, 256)
	unsubscribe := self.harness.Subscribe(func(event *sidecar.HarnessEvent) {
		switch event.Type {
		case sidecar.HarnessEventReview, sidecar.HarnessEventCallParked, sidecar.HarnessEventCallResumed, sidecar.HarnessEventAgentSettled,
			sidecar.HarnessEventUiRequest, sidecar.HarnessEventToolExecutionEnd, sidecar.HarnessEventUsage:
			select {
			case events <- event:
			case <-ctx.Done():
			}
		}
	})
	return events, unsubscribe
}

// Runs one signed occurrence to its end. The first verdict is held while the
// test reads what the reviewer was sent and that nothing has left.
func (self *userReviewDesk) deliver(ctx context.Context, t testing.TB, release *userReviewRelease) *userReviewDelivery {
	t.Helper()
	start := len(self.model.Calls())
	stall, turns := self.script(t, release, true)
	defer stall.Release()
	events, unsubscribe := self.watch(ctx)
	defer unsubscribe()
	delivery := &userReviewDelivery{}
	delivery.program, delivery.schedule = self.schedule(ctx, t, release.name, release.legacy)
	self.judge(ctx, t, release, delivery, events, stall, start)
	if len(self.model.Calls()) != start+len(turns) {
		t.Fatal("independent work was blocked by one parked action")
	}
	if delivery.parked != nil {
		self.held(ctx, t, release, delivery.parked)
		// The run has ended. Dana's answer must still find the actual
		// registered action, and never revive the model instead.
		release.answer(delivery.parked)
		resumed := self.resumed(ctx, t, events, delivery.parked)
		if resumed.Outcome != release.outcome {
			t.Fatalf("the held send ended %s, want %s", resumed.Outcome, release.outcome)
		}
	}
	expected := sidecar.ProgramScheduleCompleted
	if !release.passes() {
		expected = sidecar.ProgramScheduleStopped
		if release.outcome == sidecar.HarnessParkedExpired {
			expected = sidecar.ProgramSchedulePausedTimeout
		}
	}
	self.outcome(ctx, t, delivery.schedule, expected)
	delivery.calls = self.model.Calls()[start:]
	if len(delivery.calls) != len(turns) || self.model.Remaining() != 0 {
		t.Fatal("a decision or receipt started new work")
	}
	sent := release.passes() || release.outcome == sidecar.HarnessParkedRan
	self.delivered(ctx, t, release, sent)
	for i := range release.count {
		self.settle(release.subject(i), sent)
	}
	sayUserReview(irevDesktop, irevCards, strings.Join(slices.Concat(delivery.cards...), "\n"), irevJudge)
	return delivery
}

// Follows one run from its first verdict to its end, for a scheduled program
// or a run nobody scheduled, and checks what the reviewer read each time.
func (self *userReviewDesk) judge(ctx context.Context, t testing.TB, release *userReviewRelease, delivery *userReviewDelivery, events <-chan *sidecar.HarnessEvent, stall *computetest.ScriptedStall, start int) {
	t.Helper()
	goal, task := irevProgramGoal, irevProgramTask
	if delivery.schedule == (sidecar.Id{}) {
		goal, task = "", ""
	}
	executions, otherWork := 0, false
	reached := stall.Reached()
	// A run that is refused, stops early or never starts has no delivery to
	// wait for. The schedule's minute is at most 85 seconds away.
	early := time.NewTicker(500 * time.Millisecond)
	defer early.Stop()
	overdue := time.Now().Add(150 * time.Second)
	for {
		select {
		case <-reached:
			reached = nil
			calls := self.model.Calls()[start:]
			if len(calls) != 3 || calls[0].Name != irevWorker || calls[1].Name != irevWorker || calls[2].Name != irevJudge {
				t.Fatalf("an earlier step was reviewed:\n%s", userReviewCalls(calls))
			}
			self.delivered(ctx, t, release, false)
			stall.Release()
		case <-early.C:
			if reached == nil || delivery.schedule == (sidecar.Id{}) {
				continue
			}
			ended, err := self.ended(ctx, delivery.schedule)
			if err != nil {
				t.Fatal(err)
			}
			if ended != "" || len(self.model.Calls()) == start && time.Now().After(overdue) {
				t.Fatalf("the schedule ended %q with no delivery to review, after the calls:\n%s", ended, userReviewCalls(self.model.Calls()[start:]))
			}
		case event := <-events:
			switch event.Type {
			case sidecar.HarnessEventReview:
				i := len(delivery.cards)
				if len(release.attempts) <= i {
					t.Fatal("a delivery was reviewed again")
				}
				delivery.cards = append(delivery.cards, checkUserReviewCard(t, event, release, i))
				checkUserReviewDelivery(t, self.model.Calls()[start+2+2*i], release, i, self.mailbox.Address, goal, task)
			case sidecar.HarnessEventUsage:
				if meter := event.TurnMeter(); meter != nil {
					delivery.meter = meter
				}
			case sidecar.HarnessEventUiRequest:
				t.Fatal("an unattended run obtained an attended dialog")
			case sidecar.HarnessEventToolExecutionEnd:
				var tool, id string
				var failed bool
				if !event.Decode("toolName", &tool) || !event.Decode("toolCallId", &id) || !event.Decode("isError", &failed) || failed {
					var result json.RawMessage
					event.Decode("result", &result)
					t.Fatalf("the call %s to %s failed: %s", id, tool, result)
				}
				switch {
				case tool == sidecar.AgentToolWorkPlan && id == irevPlanCall && len(delivery.cards) == 0 && delivery.schedule == (sidecar.Id{}):
				case tool == "write" && id == "save" && len(delivery.cards) == 0:
				case tool == "write" && id == "after" && delivery.parked != nil:
					otherWork = true
				case tool == "mail_send" && len(delivery.cards) == len(release.attempts) && id == release.call(len(release.attempts)-1, executions):
					executions++
				default:
					t.Fatalf("%s ran as %s after %d reviews", tool, id, len(delivery.cards))
				}
			case sidecar.HarnessEventCallParked:
				item := event.ParkedCall()
				if release.passes() || len(delivery.cards) != len(release.attempts) || delivery.parked != nil || item == nil || item.Row != "K-139" ||
					item.CallId != release.call(len(release.attempts)-1, 0) || item.ToolName != "mail_send" || item.ApprovalId == (sidecar.Id{}) {
					t.Fatal("missing personal wait or wrong draft")
				}
				// A schedule's own pause limit comes before the seven days a held review may wait (QD-2188).
				held := item.Expires.Sub(item.ParkedAt)
				if delivery.schedule != (sidecar.Id{}) && held != time.Hour ||
					delivery.schedule == (sidecar.Id{}) && (7*24*time.Hour < held || held < 7*24*time.Hour-time.Minute) {
					t.Fatalf("the send is held for %s", held)
				}
				delivery.parked = item
			case sidecar.HarnessEventAgentSettled:
				var reason, message string
				event.Decode("stopReason", &reason)
				event.Decode("errorMessage", &message)
				want, says := sidecar.HarnessStopEnded, ""
				if !release.passes() {
					want, says = sidecar.HarnessStopCheckFailed, irevFailed
				}
				if reason != want || message != says || len(delivery.cards) != len(release.attempts) || executions != release.count ||
					(delivery.parked != nil) == release.passes() || otherWork == release.passes() {
					t.Fatalf("%s ended %q %q with %d checks and %d calls", release.name, reason, message, len(delivery.cards), executions)
				}
				calls := self.model.Calls()[start:]
				for i, call := range calls {
					// one review to a draft, and none of any other step
					if want := i < 2+2*len(release.attempts) && 2 <= i && i%2 == 0; call.Err != nil || call.Name == irevJudge != want {
						t.Fatalf("call %d went to %s: %v", i+1, call.Name, call.Err)
					}
				}
				if 1 < len(release.attempts) {
					// A schedule's first request ends with what it was asked. One that keeps a clock of its own ends with
					// the clock's line, so its task is the one it was launched with.
					asked := irevProgramTask
					if delivery.schedule != (sidecar.Id{}) {
						asked = userReviewAsked(calls[0])
					}
					checkUserReviewRetry(t, asked, calls[3], release)
				}
				checkUserReviewRunMeter(t, delivery.meter, len(release.attempts))
				if !release.passes() {
					self.delivered(ctx, t, release, false)
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("%s after %d checks: %v", release.name, len(delivery.cards), ctx.Err())
		}
	}
}

// The run's own meter: the reviewer has a line of its own under it, which
// the model's line does not mention, and a retry is named as an attempt.
func checkUserReviewRunMeter(t testing.TB, meter *sidecar.HarnessTurnMeter, attempts int) {
	t.Helper()
	if meter == nil {
		t.Fatal("the run showed no meter")
	}
	line, attempt := "reviewer 1 check, $0.00", 0
	if 1 < attempts {
		line, attempt = fmt.Sprintf("reviewer %d checks, $0.00", attempts), attempts
	}
	if !strings.HasSuffix(meter.PersonText(), "\n"+line) || strings.Contains(meter.Text(), "reviewer") || meter.Attempt != attempt {
		t.Fatalf("the run's meter reads %q with attempt %d", meter.PersonText(), meter.Attempt)
	}
}

// Waits for the end of the held call.
func (self *userReviewDesk) resumed(ctx context.Context, t testing.TB, events <-chan *sidecar.HarnessEvent, parked *sidecar.HarnessParkedCall) *sidecar.HarnessParkedCall {
	t.Helper()
	for {
		select {
		case event := <-events:
			switch event.Type {
			case sidecar.HarnessEventCallResumed:
				item := event.ParkedCall()
				if item == nil || item.Id != parked.Id || item.RunId != parked.RunId {
					t.Fatal("another action answered for the held one")
				}
				return item
			case sidecar.HarnessEventReview, sidecar.HarnessEventUiRequest:
				t.Fatalf("a held send's answer opened a new %s", event.Type)
			}
		case <-ctx.Done():
			t.Fatalf("wait for the held send's end: %v", ctx.Err())
		}
	}
}

// The recipient has each reviewed message once, or none of them.
func (self *userReviewMailbox) delivered(ctx context.Context, t testing.TB, release *userReviewRelease, sent bool) {
	t.Helper()
	last := len(release.attempts) - 1
	for i := range release.count {
		if !sent {
			if self.copies(t, ctx, release.subject(i)) != 0 {
				t.Fatal("unreleased message reached the recipient")
			}
			continue
		}
		got, err := awaitUserMailGroupMessage(ctx, self.mailbox.Mail, self.mailbox.MailboxId, self.mailbox.Address, release.subject(i), DefaultWorldMailSettings())
		if err != nil || got == nil || got.Read == nil || strings.TrimSpace(got.Read.Text) != release.text(last, i) ||
			!strings.Contains(got.Header("From"), self.sender) || self.copies(t, ctx, release.subject(i)) != 1 {
			t.Fatalf("wrong reviewed message or repeated delivery: %v", err)
		}
		sayUserReview(irevDesktop, irevInbox, "Subject: "+got.Header("Subject")+"\n"+got.Read.Text, release.subject(i), release.text(last, i))
	}
}

// A failed send that waits on a run no schedule bounds.
type userReviewLeft struct {
	desk    *userReviewDesk
	release *userReviewRelease
	child   sidecar.HarnessAgent
	parked  *sidecar.HarnessParkedCall
	// the calls the scripted models had before the run's work, which its plan comes before
	start int
}

// An agent that one of Dana's agents started, with no schedule and nobody
// watching. Its held send keeps the whole seven days.
func (self *userReviewDesk) unscheduled(ctx context.Context, t testing.TB, release *userReviewRelease) *userReviewLeft {
	t.Helper()
	tools := []string{"mail_send", "write", sidecar.AgentToolWorkPlan}
	lead, err := self.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: release.name + "-lead", Model: irevWorker, Tools: tools})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lead.Close() })
	if err := self.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevWorker}, Text: []string{"ready"}, Usage: &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}}); err != nil {
		t.Fatal(err)
	}
	if err := lead.Prompt(ctx, "Get ready to release.", nil); err != nil {
		t.Fatal(err)
	}
	userProgramIdle(ctx, t, lead)
	// its first call is the plan
	left := &userReviewLeft{desk: self, release: release, start: len(self.model.Calls()) + 1}
	stall, _ := self.script(t, release, false)
	defer stall.Release()
	events, unsubscribe := self.watch(ctx)
	defer unsubscribe()
	if left.child, err = self.harness.Launch(ctx, lead.Id(), &sidecar.HarnessLaunchSpec{Name: release.name, Model: irevWorker, Instructions: irevProgramTask, Tools: tools}); err != nil {
		t.Fatal(err)
	}
	delivery := &userReviewDelivery{}
	self.judge(ctx, t, release, delivery, events, stall, left.start)
	left.parked = delivery.parked
	userProgramIdle(ctx, t, left.child)
	// told as the run ended, before the run was idle
	userProgramIdle(ctx, t, lead)
	calls := self.model.Calls()
	if told := calls[len(calls)-1].Request.Messages; !strings.Contains(told[len(told)-1].Text(), fmt.Sprintf("%q", release.name)) {
		t.Fatalf("the agent that started %s was told %q", release.name, told[len(told)-1].Text())
	}
	if self.model.Remaining() != 0 {
		t.Fatalf("the failed run left %d turns unread", self.model.Remaining())
	}
	self.held(ctx, t, release, left.parked)
	return left
}

// Dana never answers. The call ends at the seven days and the run says so, on
// its feed and in its own thread. The run's deadline passed long ago, so no
// model is asked to say more (§35.9). On the eighth day there is still nothing
// to send.
func (self *userReviewLeft) dropped(ctx context.Context, t testing.TB) {
	t.Helper()
	desk := self.desk
	if held := desk.harness.ParkedCalls(self.parked.RunId); len(held) != 1 || held[0].Id != self.parked.Id || held[0].Outcome != "" {
		t.Fatalf("the send wasn't held for its seven days: %+v, after the calls:\n%s", held, userReviewCalls(desk.model.Calls()[self.start:]))
	}
	events := make(chan *sidecar.HarnessEvent, 256)
	defer self.child.Subscribe(func(event *sidecar.HarnessEvent) {
		switch event.Type {
		case sidecar.HarnessEventCallResumed, sidecar.HarnessEventMessageEnd, sidecar.HarnessEventAgentSettled:
			select {
			case events <- event:
			case <-ctx.Done():
			}
		}
	})()
	start := len(desk.model.Calls())
	desk.calendar.expire(ctx, t, self.parked.Expires)
	card, told, settled := "", "", false
	for !settled {
		select {
		case event := <-events:
			switch event.Type {
			case sidecar.HarnessEventCallResumed:
				if item := event.ParkedCall(); item == nil || item.Id != self.parked.Id || item.RunId != self.parked.RunId || item.Outcome != sidecar.HarnessParkedExpired {
					t.Fatalf("the held send ended as %+v", item)
				}
				lines, err := sidecar.HarnessEventTerminalRendering(event.Type)(event)
				if err != nil {
					t.Fatal(err)
				}
				card = strings.Join(lines, "\n")
			case sidecar.HarnessEventMessageEnd:
				if message := event.Message(); message != nil {
					told += message.Text() + "\n"
				}
			case sidecar.HarnessEventAgentSettled:
				settled = true
			}
		case <-ctx.Done():
			t.Fatalf("wait for the run to say its send was dropped, with the card %q and the messages %q: %v", card, told, ctx.Err())
		}
	}
	if !strings.Contains(card, "mail_send") || !strings.Contains(card, string(sidecar.HarnessParkedExpired)) {
		t.Fatalf("the run's feed says of its dropped send: %q", card)
	}
	if !strings.Contains(told, "mail_send") || !strings.Contains(told, "no decision came by "+self.parked.Expires.UTC().Format(time.RFC3339)) || !strings.Contains(told, "did not run") {
		t.Fatalf("the run's thread says of its dropped send: %q", told)
	}
	userProgramIdle(ctx, t, self.child)
	through := self.parked.ParkedAt.Add(8 * 24 * time.Hour)
	desk.calendar.advanceTo(through)
	desk.calendar.long.AdvanceTo(through)
	desk.delivered(ctx, t, self.release, false)
	desk.settle(self.release.subject(0), false)
	sayUserReview(irevDesktop, irevRuns, card+"\n"+told, "mail_send", "did not run")
	if len(desk.model.Calls()) != start {
		t.Fatalf("the dropped send started a model:\n%s", userReviewCalls(desk.model.Calls()[start:]))
	}
}

// What Dana asks of the agent whose answers fail its own checks.
const irevCountTask = "Count the April rows."

// An answer that claims a file it never wrote fails the run's own checks
// until its three attempts are used. The reviewer still judges the third,
// and its fail starts no fourth.
func (self *userReviewMailbox) exhausted(t testing.TB, ctx context.Context, name string) {
	t.Helper()
	shown := &strings.Builder{}
	self.choose(t, name)
	id, err := self.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q,"tools":["read"]}`, name, irevWorker))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := self.view.Close(id); err != nil {
			t.Errorf("close %s: %v", name, err)
		}
	}()
	agent := userBotFileAgent(t, self.app.Core(), id)
	turns := []*computetest.ScriptedTurn{}
	for i := range 4 {
		turns = append(turns, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevWorker}, Text: []string{fmt.Sprintf("Draft %d. I wrote totals.json", i+1)}})
	}
	turns = append(turns, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevWorker}, Text: []string{"total 41"}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevJudge}, Text: []string{irevFail}})
	for _, turn := range turns {
		turn.Usage = &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}
	}
	start := len(self.model.Calls())
	if err := self.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	events, unsubscribe := watchUserBotFileEvents(ctx, self.view)
	defer unsubscribe()
	if err := self.view.Prompt(id, irevCountTask); err != nil {
		t.Fatal(err)
	}
	reviews := 0
	for {
		select {
		case line := <-events:
			shown.WriteString(line + "\n")
			event := &sidecar.HarnessEvent{}
			if err := json.Unmarshal([]byte(line), event); err != nil {
				t.Fatal(err)
			}
			switch event.Type {
			case sidecar.HarnessEventReview:
				reviews++
				lines, err := sidecar.HarnessEventTerminalRendering(event.Type)(event)
				if err != nil || !slices.Contains(lines, "attempt 3 of 3") || lines[len(lines)-1] != "reviewer 1 check, $0.00" {
					t.Fatalf("the last attempt's card reads %q: %v", lines, err)
				}
			case sidecar.HarnessEventAgentSettled:
				var reason, message string
				event.Decode("stopReason", &reason)
				event.Decode("errorMessage", &message)
				if err := agent.WaitForIdle(ctx); err != nil {
					t.Fatal(err)
				}
				calls := self.model.Calls()[start:]
				if reason != sidecar.HarnessStopCheckFailed || message != irevFailed || reviews != 1 || len(calls) != len(turns) || self.model.Remaining() != 0 {
					t.Fatalf("a result with no attempt left ended %q %q after %d reviews and %d calls", reason, message, reviews, len(calls))
				}
				for i, call := range calls {
					if call.Err != nil || call.Name != turns[i].Match.Model {
						t.Fatalf("call %d went to %s: %v", i+1, call.Name, call.Err)
					}
				}
				sayUserReview(irevPhone, irevRuns, shown.String(), irevCountTask, irevRecount, irevFailed)
				return
			}
		case <-ctx.Done():
			t.Fatalf("wait for the third attempt's review: %v", ctx.Err())
		}
	}
}

// Dana turns the reviewer on for one agent, on the sheet the app shows.
func (self *userReviewMailbox) choose(t testing.TB, name string) {
	t.Helper()
	raw, err := self.view.ReviewerPreview(name, "", irevJudge)
	preview := userReviewJson[sidecar.HarnessReviewerPreview](t, raw, err)
	if preview.Choice.Model != irevJudge || !preview.Choice.On || preview.Quote == "" || preview.WorstCaseNanoUsd != 0 {
		t.Fatalf("the sheet offers another reviewer: %+v", preview.Choice)
	}
	if err := self.view.SetReviewer(name, "", irevJudge, preview.Quote, true); err != nil {
		t.Fatal(err)
	}
}
