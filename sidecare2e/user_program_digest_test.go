//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PROG-2's Sam: a desktop that runs his two morning digests, his phone, and mail from the internet. The daemon hosts the
// schedules, and the Harness runs the programs with its own mail and record tools. Only the schedules and the runs read
// the test's clock. The devices and the services keep the real time, as they hold each other's proofs and writes to it.
//
// The relays at the end hand an agent's calls to the daemon's MCP server, for the families whose agents have no mail
// tools of their own.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// the model of each program, by the name userParDeskModel takes
	prog2Digest = "digest"
	prog2Mailer = "mailer"

	prog2DigestName  = "morning-digest"
	prog2MailedName  = "mailed-digest"
	prog2DigestTask  = "Read the unread mail and save this morning's digest."
	prog2MailedTask  = "Read the studio's message and mail its summary to the company."
	prog2EditedTask  = "Read the unread mail, save this morning's digest and name every visitor in it."
	prog2Goal        = "Write the morning digest"
	prog2Trigger     = "daily 07:00"
	prog2Sender      = "studio@sender.example"
	prog2Subject     = "Friday at the studio"
	prog2Body        = "The studio rehearses on Friday at six. Bring the blue score."
	prog2Parked      = "The summary waits for you."
	prog2SavingsZone = "America/New_York"
)

// What each run and each month of a digest may cost, as Sam approves it.
const (
	prog2RunNanoUsd   = 1_000_000_000
	prog2MonthNanoUsd = 10_000_000_000
)

const (
	// How long the mailed digest waits for Sam, under what is left of an approval's own day on the moved clock.
	prog2PauseLimit = 12 * time.Hour
	// How far off the first morning is at least, past everything Sam does the evening before.
	prog2Evening = 90 * time.Minute
	// How long a desktop's claim on a run lasts, past the last morning on the moved clock.
	prog2RunLife = 2 * 365 * 24 * time.Hour
	// How long a request of Sam's desktop waits, past the days between the real time and the mornings a call waits on.
	prog2RequestLife = 10 * 24 * time.Hour
)

// How PROG-2's tests wait.
type prog2Settings struct {
	// How long a test waits for what the desktop already has under way.
	StepTimeout time.Duration
}

// Long enough for a loaded machine.
func defaultProg2Settings() *prog2Settings {
	return &prog2Settings{StepTimeout: 2 * time.Minute}
}

// Sam's devices.
type prog2Sam struct {
	*programPerson
	settings *prog2Settings
	clock    *dueClock
	// where Sam lives, and the time past which he has a short night until his first morning
	home    *time.Location
	evening time.Time
	// the studio's message, as mail_read names it
	message string
	// ends the desktop's part as the runner. Nil while it sleeps
	sleep func()
	// says that a device signed something new into the vault, as the phone hears it
	changed chan struct{}
	// each finish the desktop tells Sam of
	finished chan *sidecar.ProgramFinishNotice
}

// Runs a test on Sam's devices.
func withProg2Sam(t *testing.T, run func(testing.TB, context.Context, *prog2Sam)) {
	t.Helper()
	requireUserSdkFixture(t)
	directory := userReviewRuntimeDirectory(t)
	evening := time.Now().Add(prog2Evening)
	home := prog2Home(t, evening)
	e2eTestEnv().Run(t, func(t testing.TB) {
		engine, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{
			userParDeskModel(prog2Digest, ""), userParDeskModel(prog2Mailer, ""),
		}})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, engine.Manifest())
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.CaseClose = caseCloseRunning.Load()
			settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 10*time.Minute)
		defer cancel()
		sam := &prog2Sam{settings: defaultProg2Settings(), clock: newDueClock(), home: home, evening: evening, changed: make(chan struct{}, 1), finished: make(chan *sidecar.ProgramFinishNotice, 16)}
		inbound := defaultWorldSmokeMailSettings()
		inbound.Alias, inbound.Sender, inbound.Subject, inbound.Body = "sam", prog2Sender, prog2Subject, prog2Body
		person, closePerson := openProgramPerson(ctx, t, &programPersonArgs{
			World: world, Space: space, Engine: engine, Name: "sam-digest", Instance: "sam", Directory: directory, Inbound: inbound,
			Device: func(settings *sidecar.SidecarSettings) {
				if settings.Harness == nil {
					settings.Harness = sidecar.DefaultHarnessSettings()
				}
				settings.Harness.SetClockForTest(sam.clock)
				settings.Program.SetScheduleClockForTest(sam.clock)
				settings.Harness.SessionClaimDuration, settings.Harness.SessionClaimMaxDuration = prog2RunLife, prog2RunLife
				settings.Harness.SessionClaimRenewAfter = prog2RunLife / 2
				settings.Mcp.ApprovalRequestTimeout = prog2RequestLife
			},
		})
		defer closePerson()
		sam.programPerson = person
		sam.terminal.serve(t, sidecar.ProgramFinishDaemonMethods(sam.terminal.daemon))
		sam.message = sam.received(ctx, t)
		// his app carries what the desktop records to the vault, as its record component does
		recordCtx, stopRecord := context.WithCancel(ctx)
		var recording sync.WaitGroup
		recording.Go(func() { sam.writer.Run(recordCtx) })
		defer func() {
			stopRecord()
			recording.Wait()
		}()
		defer sam.listen(ctx, t)()
		sam.wake(t)
		defer func() {
			if sam.sleep != nil {
				sam.sleep()
			}
		}()
		run(t, ctx, sam)
	})
}

// The zone with the first 07:00 past the evening, whichever hour the test runs at.
func prog2Home(t testing.TB, evening time.Time) *time.Location {
	t.Helper()
	var home *time.Location
	var soonest time.Time
	for _, name := range []string{
		"Pacific/Pago_Pago", "Pacific/Honolulu", "America/Anchorage", "America/Los_Angeles", "America/Denver", "America/Chicago", "America/New_York",
		"America/Puerto_Rico", "America/Sao_Paulo", "Atlantic/South_Georgia", "Atlantic/Azores", "Europe/London", "Europe/Paris", "Africa/Cairo",
		"Africa/Nairobi", "Asia/Dubai", "Asia/Karachi", "Asia/Dhaka", "Asia/Bangkok", "Asia/Singapore", "Asia/Tokyo", "Australia/Brisbane",
		"Pacific/Noumea", "Pacific/Auckland",
	} {
		zone, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		if morning := prog2Morning(zone, evening, 0); home == nil || morning.Before(soonest) {
			home, soonest = zone, morning
		}
	}
	return home
}

// 07:00 in zone, this many days after the first one past at.
func prog2Morning(zone *time.Location, at time.Time, days int) time.Time {
	at = at.In(zone)
	morning := time.Date(at.Year(), at.Month(), at.Day(), 7, 0, 0, 0, zone)
	if !morning.After(at) {
		days++
	}
	return time.Date(at.Year(), at.Month(), at.Day()+days, 7, 0, 0, 0, zone)
}

// The first 07:00 past at that isn't a day after the one before, since the clocks moved in between.
func prog2SavingsMorning(t testing.TB, zone *time.Location, at time.Time) time.Time {
	t.Helper()
	for days := range 366 {
		if morning := prog2Morning(zone, at, days+1); morning.Sub(prog2Morning(zone, at, days)) != 24*time.Hour {
			return morning
		}
	}
	t.Fatalf("no clock moves in %s for a year", zone)
	return time.Time{}
}

// The studio's message in Sam's mailbox, by the id mail_list and mail_read give it.
func (self *prog2Sam) received(ctx context.Context, t testing.TB) string {
	t.Helper()
	message, err := self.world.AwaitMailMessage(ctx, self.mailbox.Reader, self.mailbox.Mail, prog2Subject, nil, defaultWorldSmokeMailSettings().Mail)
	if err != nil {
		t.Fatal(err)
	}
	id, err := sidecar.IdFromBytes(message.Entry.Entry.GetId())
	if err != nil {
		t.Fatal(err)
	}
	sayUserReview(prog2Desktop, "the studio's message", message.Read.Text, prog2Body)
	return fmt.Sprintf("%s/%s", sidecar.MailYearMonthOf(message.Entry.Entry.GetTime()), id)
}

// Follows the vault on Sam's phone and the finishes on his desktop, until the answer is called.
func (self *prog2Sam) listen(ctx context.Context, t testing.TB) func() {
	t.Helper()
	evs := self.app.Core().EvsClient()
	hear := func() {
		select {
		case self.changed <- struct{}{}:
		default:
		}
	}
	forget := evs.AddRepoChangeListener(&self.vault, func(change *sidecar.EvsRepoChange) { hear() })
	// an entry signed at a policy the phone has yet to take waits for that policy, as the app's own approvals follow it
	unfollow := self.app.Core().ConfigFollower().Client().AddEntryCallback(func(*sidecar.SidecarAuthorityEntry) { hear() })
	remove := func() {
		unfollow()
		forget()
	}
	lease, err := evs.Repo(self.vault).Subscribe(ctx, &sidecar.EvsSubscribeArgs{})
	if err != nil {
		remove()
		t.Fatalf("follow the vault on Sam's phone: %v", err)
	}
	notifier, err := self.core.ProgramFinishNotifier()
	if err != nil {
		t.Fatal(err)
	}
	ignore, err := notifier.AddListener(func(notice *sidecar.ProgramFinishNotice) {
		select {
		case self.finished <- notice:
		case <-ctx.Done():
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		ignore()
		lease.Close()
		remove()
	}
}

// Wakes the desktop, which takes up its schedules as the daemon does at its start.
func (self *prog2Sam) wake(t testing.TB) {
	t.Helper()
	remove, err := self.terminal.daemon.HostReportedProgramSchedulesForTest(self.core.Identity().NetworkId, self.ended)
	if err != nil {
		t.Fatal(err)
	}
	self.sleep = remove
}

// Saves one of Sam's two programs, trusted by him.
func (self *prog2Sam) saveDigest(ctx context.Context, t testing.TB, name, model, instructions string, tools ...string) (*sidecar.Program, sidecar.Id) {
	t.Helper()
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: name, Description: instructions, Entry: name, Trusted: true,
		Agents: []sidecar.ProgramAgent{{Role: "Writer", Spec: sidecar.HarnessAgentSpec{Name: name, Profile: sidecar.HarnessProfileLocal, Model: prog1Model(model),
			Instructions: instructions, Tools: tools, Reviewer: &sidecar.HarnessReviewer{Model: "auto"}, SingleAttempt: true}}}}
	return program, self.put(ctx, t, program, nil).EntryId
}

// Runs ur at Sam's terminal in zone. It asks nothing.
func (self *prog2Sam) ur(ctx context.Context, t testing.TB, zone string, args ...string) string {
	t.Helper()
	command := self.terminal.terminal.command(ctx, self.terminal.terminal.executable, args...)
	command.Env = append(slices.Clone(command.Env), "TZ="+zone)
	output, err := runUserCliWithoutTty(command)
	if err != nil {
		t.Fatalf("ur %v: %v\n%s", args, err, output)
	}
	return string(output)
}

// Schedules program for every morning at Sam's terminal in zone, and approves it on his phone, whose card says all it may
// do. Nothing is scheduled before that.
func (self *prog2Sam) scheduleAtTerminal(ctx context.Context, t testing.TB, program *sidecar.Program, zone string) {
	t.Helper()
	command := self.terminal.terminal.command(ctx, self.terminal.terminal.executable, "program", "schedule", program.Id.String(), prog2Trigger,
		fmt.Sprintf("--run-nano-usd=%d", prog2RunNanoUsd), fmt.Sprintf("--month-nano-usd=%d", prog2MonthNanoUsd))
	command.Env = append(slices.Clone(command.Env), "TZ="+zone)
	terminal := openTmplTerminal(ctx, t, command)
	terminal.awaits(t, "the schedule's terms", "in time zone "+zone, "Budget $1.00 a run and $10.00 a month", "Submit this schedule for approval on your devices?")
	terminal.keys(t, "y\n")
	waiting := due12Waiting.FindStringSubmatch(terminal.awaitShown(t, "the approval it waits for", due12Waiting.MatchString))
	approval, err := sidecar.ParseId(waiting[1])
	if err != nil {
		t.Fatal(err)
	}
	card := self.decide(ctx, t, approval, sidecar.SidecarActionProgramSchedule, sidecar.Id{}, sdk.SidecarDecisionApprove)
	self.requireCard(t, card, program, zone)
	code, shown := terminal.end(t)
	if code != 0 || !strings.Contains(shown, "Scheduled program "+program.Id.String()) {
		t.Fatalf("ur program schedule ended with %d:\n%s", code, shown)
	}
	sayUserReview(prog2Desktop, "ur program schedule", shown, "in time zone "+zone, "Scheduled program "+program.Id.String())
	if err := self.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
}

// The same from the app, where Sam also names who the program may mail and how long it waits for him.
func (self *prog2Sam) scheduleInApp(ctx context.Context, t testing.TB, program *sidecar.Program) {
	t.Helper()
	programs, pause := self.terminal.app.Programs(), uint32(prog2PauseLimit/time.Minute)
	raw, err := programs.ReviewSchedule(program.Id.String(), string(userProgramJson(t, &sidecar.ProgramPageScheduleRequest{
		Trigger: prog2Trigger, Zone: self.home.String(), Runner: self.core.Identity().SidecarId.String(), RunnerName: "Sam's desktop",
		Tools: program.Agents[0].Spec.Tools, Scope: &sidecar.ProgramStandingScope{MailRecipients: []string{self.mailbox.Address}},
		RunBudgetNanoUsd: prog2RunNanoUsd, MonthBudgetNanoUsd: prog2MonthNanoUsd, PauseLimitMinutes: &pause,
	})))
	review := userReviewJson[sidecar.ProgramPageScheduleReview](t, raw, err)
	raw, err = programs.Schedule(review.ReviewId)
	pending := userReviewJson[sidecar.ProgramPageScheduleFiled](t, raw, err)
	if pending.State != sidecar.ProgramPageStatePending || pending.ApprovalId == nil {
		t.Fatalf("scheduling did not wait for Sam: %+v", pending)
	}
	card := self.decide(ctx, t, *pending.ApprovalId, sidecar.SidecarActionProgramSchedule, sidecar.Id{}, sdk.SidecarDecisionApprove)
	self.requireCard(t, card, program, self.home.String(), "Mail to: "+self.mailbox.Address, fmt.Sprintf("pause limit %d minutes", pause))
	raw, err = programs.Schedule(review.ReviewId)
	if filed := userReviewJson[sidecar.ProgramPageScheduleFiled](t, raw, err); filed.State != sidecar.ProgramPageStateFiled {
		t.Fatalf("file the approved schedule: %+v", filed)
	}
	if err := self.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
}

// Requires the phone's card of a schedule to say what the runs may do, and more.
func (self *prog2Sam) requireCard(t testing.TB, card *sdk.SidecarApprovalItem, program *sidecar.Program, zone string, more ...string) {
	t.Helper()
	tools := slices.Sorted(slices.Values(program.Agents[0].Spec.Tools))
	words := append(more, "Program "+program.Name, "Runs "+prog2Trigger+" in time zone "+zone, self.core.Identity().SidecarId.String(),
		"Agent "+program.Name+": model "+program.Agents[0].Spec.Model, "Tools: "+strings.Join(tools, ", "), "Budget $1.00 a run and $10.00 a month")
	for _, word := range words {
		if !strings.Contains(card.Text, word) {
			t.Errorf("the phone's card of %s does not say %q:\n%s", program.Name, word, card.Text)
		}
	}
	sayUserReview(prog2Phone, "the card of "+program.Name, card.Text, words...)
}

// The schedule of program as Sam's app shows it.
func (self *prog2Sam) schedule(t testing.TB, program *sidecar.Program) *sidecar.ProgramListSchedule {
	t.Helper()
	schedule := self.page(t, program.Id).Schedule
	if schedule == nil {
		t.Fatalf("%s has no schedule", program.Name)
	}
	return schedule
}

// Waits until the last occurrence of program came to outcome, with its next one at next.
func (self *prog2Sam) comesTo(ctx context.Context, t testing.TB, program *sidecar.Program, outcome string, next time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.settings.StepTimeout)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		if row := self.schedule(t, program); row.LastOutcome != outcome || !row.NextRun.Equal(next) || row.State != "active" {
			return fmt.Errorf("%s is %s, came to %q and is due next at %s, want %q and %s", program.Name, row.State, row.LastOutcome,
				row.NextRun.UTC().Format(time.RFC3339), outcome, next.UTC().Format(time.RFC3339))
		}
		return nil
	}); err != nil {
		t.Fatalf("%v; %s\n%s", err, self.standing(), dueModelTrail(self.engine))
	}
}

// Waits until the run of program that waited at its start for Sam's approval ended at its pause limit. Its schedule goes on
// waiting for him.
func (self *prog2Sam) givesUp(ctx context.Context, t testing.TB, program *sidecar.Program) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.settings.StepTimeout)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		if row := self.schedule(t, program); row.LastOutcome != sidecar.ProgramSchedulePausedTimeout || row.State != "paused" || row.WaitsOn != "approval" {
			return fmt.Errorf("%s is %s, waits on %q and came to %q", program.Name, row.State, row.WaitsOn, row.LastOutcome)
		}
		return nil
	}); err != nil {
		t.Fatalf("%v; %s", err, self.standing())
	}
}

// One morning's digest: the plan, the list of the mail, the message, the summary in the vault and the plan done.
func (self *prog2Sam) scriptDigest(t testing.TB, day, summary string) {
	t.Helper()
	plan := func(call, state string) *computetest.ScriptedToolCall {
		return dueCall(t, day+"-"+call, sidecar.AgentToolWorkPlan, map[string]any{"goal": prog2Goal, "done": "The summary is in the vault.",
			"first_pass": []string{"read", "save"}, "deadline": "in 30 minutes", "steps": []map[string]any{
				{"id": "read", "title": "Read the unread mail", "state": state}, {"id": "save", "title": "Save the digest", "state": state}}})
	}
	prog1Script(t, self.engine, prog2Digest,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prog1Start}, ToolCalls: []*computetest.ScriptedToolCall{
			plan("plan", "doing"), dueCall(t, day+"-list", sidecar.HarnessToolMailList, map[string]any{"alias": self.inbound, "unread": true})}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: day + "-list"}, ToolCalls: []*computetest.ScriptedToolCall{
			dueCall(t, day+"-mail", sidecar.HarnessToolMailRead, map[string]any{"id": self.message})}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: day + "-mail"}, ToolCalls: []*computetest.ScriptedToolCall{
			dueCall(t, day+"-save", sidecar.HarnessToolRecordAppend, map[string]any{"kind": "note", "text": summary})}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: day + "-save"}, ToolCalls: []*computetest.ScriptedToolCall{plan("done", "done")}},
		// a program's run goes on in a fresh session once steps finish, and is told its plan there
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prog2Goal}, Text: []string{"The digest is saved."}},
	)
}

// One morning's mailed digest, up to the send that waits for Sam.
func (self *prog2Sam) scriptMailed(t testing.TB, day, subject, summary string) {
	t.Helper()
	prog1Script(t, self.engine, prog2Mailer,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prog1Start}, ToolCalls: []*computetest.ScriptedToolCall{
			dueCall(t, day+"-read", sidecar.HarnessToolMailRead, map[string]any{"id": self.message})}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: day + "-read"}, ToolCalls: []*computetest.ScriptedToolCall{
			self.send(t, day+"-send", self.mailbox.Address, subject, summary)}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: day + "-send"}, Text: []string{prog2Parked}},
	)
}

// Requires the model to have read the studio's own words in the answer to call.
func (self *prog2Sam) requireRead(t testing.TB, call string) {
	t.Helper()
	for _, made := range self.engine.Calls() {
		if made.Request != nil && slices.ContainsFunc(made.Request.Messages, func(message *sidecar.InferMessage) bool {
			return message.Role == sidecar.InferRoleTool && message.ToolCallId == call && strings.Contains(message.Text(), prog2Body)
		}) {
			return
		}
	}
	t.Errorf("no model read the studio's message in %s:\n%s", call, dueModelTrail(self.engine))
}

// What `ur program show` prints of program once its page names the goal its agent planned. The agent's status carries the
// plan and is written at most once a minute, so a first status that went out before the plan is followed within one.
func (self *prog2Sam) showsGoal(ctx context.Context, t testing.TB, program *sidecar.Program) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.settings.StepTimeout)
	defer cancel()
	var shown string
	if err := s5WaitEvery(ctx, time.Second, func() error {
		if shown = self.terminal.run(t, ctx, "program", "show", program.Id.String()); !strings.Contains(shown, prog2Goal) {
			return errors.New("the page does not name the goal")
		}
		return nil
	}); err != nil {
		t.Fatalf("ur program show of %s: %v:\n%s", program.Name, err, shown)
	}
	return shown
}

// Waits until the send of call waits for Sam, and requires his phone to ask for exactly it, by a notice that says nothing
// of the message. The company's address is approved, but the run has read mail from outside.
func (self *prog2Sam) asks(ctx context.Context, t testing.TB, call string) *sidecar.HarnessParkedCall {
	t.Helper()
	parked := self.await(ctx, t, "the send to wait for Sam", func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventCallParked && event.ParkedCall() != nil && event.ParkedCall().CallId == call
	}).ParkedCall()
	if parked.Row != "K-86" || parked.Expires.Sub(parked.ParkedAt) != prog2PauseLimit || parked.ApprovalId == (sidecar.Id{}) {
		t.Fatalf("the send waits as %+v", parked)
	}
	shown := self.decide(ctx, t, parked.ApprovalId, sidecar.SidecarActionMail, parked.RunId, "")
	if !strings.Contains(shown.Text, self.mailbox.Address) {
		t.Errorf("the phone does not name who the summary goes to: %s", shown.Text)
	}
	sayUserReview(prog2Phone, irevNeedsYou, shown.Text, self.mailbox.Address)
	if _, err := self.writer.ApprovalNotices().Pass(ctx); err != nil {
		t.Fatalf("tell Sam's phone of the send: %v", err)
	}
	readUserRecordApprovalNotice(ctx, t, self.app.Core().EvsClient().Repo(self.vault), parked.ApprovalId)
	return parked
}

// The digest of this text as record's own copy of Sam's vault holds it: at most one, signed by the desktop, and marked as
// written after mail from outside.
func (self *prog2Sam) digest(ctx context.Context, record *sidecar.SidecarRecord, text string) (*sidecar.RecordReadEntry, error) {
	if err := record.Reader().Sync(ctx, self.vault); err != nil {
		return nil, err
	}
	var found *sidecar.RecordReadEntry
	entries, _ := record.Reader().EntriesOfKinds(self.vault, 0, sidecar.RecordKindNote)
	for _, entry := range entries {
		var note protocol.CoordinationBody
		if proto.Unmarshal(entry.Body, &note) != nil || note.GetText() != text {
			continue
		}
		if found != nil || entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 || !entry.Flagged ||
			!bytes.Equal(entry.Header.Header.GetWriterSidecarId(), self.core.Identity().SidecarId.Bytes()) {
			return nil, errors.New("the vault holds the digest twice, unsigned, or as if no outside mail were in it")
		}
		found = entry
	}
	return found, nil
}

// What record holds of the vault's notes, for a failure: each one's state and policy, never its words.
func (self *prog2Sam) notes(record *sidecar.SidecarRecord) string {
	entries, count := record.Reader().EntriesOfKinds(self.vault, 0, sidecar.RecordKindNote)
	held := []string{fmt.Sprintf("%d entries and %d notes", count, len(entries))}
	for _, entry := range entries {
		held = append(held, fmt.Sprintf("%s %s invalid=%t flagged=%t body=%d policy=%d", entry.EntryId, entry.State, entry.BodyInvalid, entry.Flagged,
			len(entry.Body), entry.Header.Header.GetPolicyVersion()))
	}
	return strings.Join(held, "\n  ")
}

// Waits until Sam's phone, told that his vault changed, opens the digest his desktop saved, which is the desktop's own copy.
func (self *prog2Sam) opens(ctx context.Context, t testing.TB, text string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.settings.StepTimeout)
	defer cancel()
	for {
		opened, err := self.digest(ctx, self.answers, text)
		if err != nil {
			t.Fatal(err)
		}
		if opened != nil {
			saved, err := self.digest(ctx, self.writer, text)
			if err != nil || saved == nil || opened.EntryId != saved.EntryId || opened.Leaf != saved.Leaf {
				t.Fatalf("the phone opened another digest than the desktop saved, %+v, %v", saved, err)
			}
			var note protocol.CoordinationBody
			if err := proto.Unmarshal(opened.Body, &note); err != nil {
				t.Fatal(err)
			}
			sayUserReview(prog2Phone, "the digest in the vault", note.GetText(), text)
			if closing := caseCloseRunning.Load(); closing != nil {
				closing.Effects().Did(prog2DigestEffect, text)
			}
			return
		}
		select {
		case <-self.changed:
		case <-ctx.Done():
			t.Fatalf("no change of the vault brought Sam's phone the digest: %v\nthe phone holds %s\nthe desktop holds %s\n%s", ctx.Err(),
				self.notes(self.answers), self.notes(self.writer), dueModelTrail(self.engine))
		}
	}
}

// Waits until the desktop tells Sam that program reached its goal, and shows him that once.
func (self *prog2Sam) tells(ctx context.Context, t testing.TB, program *sidecar.Program) {
	t.Helper()
	self.told(ctx, t, program, sidecar.ProgramFinishReasonGoalDone)
}

// Waits until the desktop tells Sam that a scheduled run of program failed, the first since one that did not, and shows
// him that once.
func (self *prog2Sam) tellsFailed(ctx context.Context, t testing.TB, program *sidecar.Program) {
	t.Helper()
	self.told(ctx, t, program, sidecar.ProgramFinishReasonScheduleFailed)
}

// Waits until the desktop tells Sam of program for reason and of nothing before it, and shows him that once.
func (self *prog2Sam) told(ctx context.Context, t testing.TB, program *sidecar.Program, reason sidecar.ProgramFinishReason) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.settings.StepTimeout)
	defer cancel()
	select {
	case notice := <-self.finished:
		if notice.ProgramId != program.Id || notice.Reason != reason {
			t.Fatalf("the desktop told Sam of %+v, not of %s for %s", notice, program.Name, reason)
		}
		notifier, err := self.core.ProgramFinishNotifier()
		if err != nil {
			t.Fatal(err)
		}
		if err := notifier.Acknowledge(notice); err != nil {
			t.Fatal(err)
		}
		if left, err := notifier.Pending(); err != nil || len(left) != 0 {
			t.Fatalf("%d finishes are left to tell: %v", len(left), err)
		}
	case <-ctx.Done():
		page := self.page(t, program.Id)
		t.Fatalf("the desktop never told Sam of %s for %s: %v\nits plan stands at %+v and it at %+v\n%s", program.Name, reason, ctx.Err(), page.Work,
			page.Status, dueModelTrail(self.engine))
	}
}

// The test-only relay uses the Harness's own run file. The production MCP
// binder then applies input taint and writes the signed actions to that run.
type userProg2Runs struct {
	*sidecar.RunStore
	process sidecar.ProcessIdentity
}

// Hosts the product's existing process association without spawning a CLI process.
func (self *userProg2Runs) Create(ctx context.Context, run *sidecar.RunFile) error {
	stamped := *run
	stamped.ProcessId, stamped.ProcessStartMillis = self.process.Pid, self.process.StartMillis
	return self.RunStore.Create(ctx, &stamped)
}

// The relay is wired before the first prompt and remains fixed for its run.
type userProg2ToolBridge struct {
	t       testing.TB
	session *mcpclient.ClientSession
	runs    *sidecar.RunStore
	runId   sidecar.Id
}

// The native bot's missing mail integration uses a narrowly registered test
// relay. The same path supplies the other tools so their ledger sees one run.
type userProg2Tool struct {
	name   string
	bridge *userProg2ToolBridge
}

func (self *userProg2Tool) Name() string { return self.name }
func (self *userProg2Tool) Description() string {
	return "Call the hosted tool through the enrolled sidecar."
}
func (self *userProg2Tool) Schema() []byte { return []byte(`{"type":"object"}`) }
func (self *userProg2Tool) Mode() string   { return sidecar.HarnessToolSequential }

// Mail sending is outside this relay. The note alone is an internal write.
func (self *userProg2Tool) Tier() string {
	if self.name == "record_append" {
		return sidecar.HarnessToolTierWrite
	}
	return sidecar.HarnessToolTierRead
}

// Sends ordinary tool arguments to MCP and propagates the real trust result.
func (self *userProg2Tool) Execute(ctx context.Context, _ string, args []byte, _ func(*sidecar.HarnessToolUpdate)) (*sidecar.HarnessToolResult, error) {
	result, err := self.call(ctx, args)
	if err != nil {
		self.bridge.t.Logf("MCP %s failed: %v", self.name, err)
	}
	return result, err
}

// Checks MCP's write-ahead taint before handing the result to the Harness.
func (self *userProg2Tool) call(ctx context.Context, args []byte) (*sidecar.HarnessToolResult, error) {
	var arguments map[string]any
	if err := json.Unmarshal(args, &arguments); err != nil {
		return nil, fmt.Errorf("the scripted arguments do not fit an object: %T", err)
	}
	if self.name == "mail_list" {
		before, err := self.bridge.runs.Get(self.bridge.runId)
		if err != nil {
			return nil, fmt.Errorf("open the stored run before mail: %w", err)
		}
		if before.Tainted || len(before.TaintReasons) != 0 {
			return nil, fmt.Errorf("the notebook read left run taint before the first mail result: %v", before.TaintReasons)
		}
	}
	reply, err := self.bridge.session.CallTool(ctx, &mcpclient.CallToolParams{Name: self.name, Arguments: arguments})
	if err != nil {
		var wire *jsonrpc.Error
		if errors.As(err, &wire) {
			return nil, fmt.Errorf("MCP refusal %d: %s", wire.Code, wire.Message)
		}
		return nil, fmt.Errorf("MCP transport error %T", err)
	}
	if reply == nil || reply.IsError {
		return nil, errors.New("MCP returned no successful tool result")
	}
	encoded, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Trust     mcp.McpTrust    `json:"trust"`
		Data      json.RawMessage `json:"data"`
		Truncated bool            `json:"truncated"`
	}
	if err := json.Unmarshal(encoded, &envelope); err != nil {
		return nil, fmt.Errorf("MCP returned an invalid result envelope: %T", err)
	}
	if len(envelope.Data) == 0 || bytes.Equal(envelope.Data, []byte("null")) || envelope.Truncated {
		return nil, fmt.Errorf("MCP returned no complete tool data, truncated=%t", envelope.Truncated)
	}
	switch self.name {
	case "mail_list", "mail_read":
		if envelope.Trust != mcp.McpTrustUntrusted {
			return nil, fmt.Errorf("MCP marked outside mail as %q", envelope.Trust)
		}
		stored, err := self.bridge.runs.Get(self.bridge.runId)
		if err != nil {
			return nil, fmt.Errorf("open the stored run after mail: %w", err)
		}
		if !stored.Tainted || !slices.Contains(stored.TaintReasons, sidecar.RunTaintUntrustedData) {
			return nil, errors.New("MCP returned outside mail before writing its taint to the run")
		}
		self.bridge.t.Logf("MCP %s returned untrusted mail after durable run taint", self.name)
		return &sidecar.HarnessToolResult{Text: string(encoded), Trust: sidecar.HarnessToolUntrusted}, nil
	default:
		if envelope.Trust != mcp.McpTrustOwn {
			return nil, fmt.Errorf("MCP marked the runner's own notebook or note receipt as %q", envelope.Trust)
		}
	}
	self.bridge.t.Logf("MCP %s returned the runner's own data", self.name)
	return &sidecar.HarnessToolResult{Text: string(encoded), Trust: sidecar.HarnessToolTrusted}, nil
}

// userProg2McpOver a device of the world.
func userProg2Mcp(ctx context.Context, t testing.TB, device *sidecart3.T3Device, process sidecar.ProcessIdentity, agent string, runId sidecar.Id) (*mcpclient.ClientSession, func()) {
	t.Helper()
	return userProg2McpOver(ctx, t, device.Sidecar(), device.Settings, device.Follower().AclEngine(), process, agent, runId)
}

// Opens the same public MCP catalog as TOOL-3 over a running core, with a synthetic process table
// pointing at the actual Harness run registered just before this connection.
func userProg2McpOver(ctx context.Context, t testing.TB, running *sidecar.Sidecar, coreSettings *sidecar.SidecarSettings, engine *sidecar.AclEngine,
	process sidecar.ProcessIdentity, agent string, runId sidecar.Id) (*mcpclient.ClientSession, func()) {
	t.Helper()
	relay := sidecar.ProcessIdentity{Pid: process.Pid + 1, StartMillis: process.StartMillis + 1}
	settings := mcp.NewMcpServerSettings(coreSettings, sidecar.Version)
	settings.Clock = sidecartest.NewFakeClock(coreSettings.ClockOrReal().Now())
	settings.Processes = userCalendarProcessTable{
		process.Pid: {Identity: process, Name: "digest-test"},
		relay.Pid:   {Identity: relay, Name: "ur", ParentPid: process.Pid},
	}
	evs := running.EvsClient()
	if evs == nil {
		t.Fatal("the enrolled runner has no EVS client for the MCP notebook")
	}
	daemon := &agentsMcpDaemon{networkId: running.Identity().NetworkId, network: mcp.McpEvsNetworkOf(running, engine, evs)}
	server := mcp.NewMcpServer(daemon, settings)
	server.Binder().SetConfigCheck(func(context.Context, string, string) (bool, error) { return false, nil })
	bound, err := server.Binder().RunForPid(ctx, daemon.network, relay.Pid)
	if err != nil {
		t.Fatalf("resolve the native Harness run from its MCP relay: %v", err)
	}
	if bound == nil || *bound != runId {
		t.Fatal("the MCP relay's process does not resolve to the native Harness run")
	}
	mcp.NewDaemonMcpCatalog(server, nil).Install(server)
	serverConn, clientConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer serverConn.Close()
		_ = server.Serve(ctx, &sidecar.DaemonHello{
			Mode: sidecar.DaemonModeMcp, Version: sidecar.Version, Harness: sidecar.HarnessRunHarnessName, Agent: agent, PeerPid: int64(relay.Pid),
		}, serverConn)
	}()
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "program-digest", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpclient.IOTransport{Reader: clientConn, Writer: clientConn}, nil)
	closeMcp := func() {
		clientConn.Close()
		if session != nil {
			session.Close()
		}
		<-done
	}
	if err != nil {
		closeMcp()
		t.Fatal(err)
	}
	return session, closeMcp
}
