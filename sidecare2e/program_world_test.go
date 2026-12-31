//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The Programs row's end-to-end world (DESIGN-COMPUTE §18, §29.7 to §29.11; CTEST-M13-08): a member's desktop, whose
// daemon hosts the schedules and whose Harness runs the programs, and their enrolled phone, which alone may approve, on
// one signed vault over the local stack's evs, gkm and mail. The programs run by the product's own export, import, trust,
// run and schedule; only the model is scripted.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How long a scheduled program waits for a person before it stops, the least the schedule sheet takes.
const programWorldPauseLimit = time.Hour

// Longer than any one step of these tests takes: a schedule falls due within 90 seconds of its approval. Under the
// test's own time, so a step that never comes says what the schedules and the model did instead.
const programWorldStepLimit = 4 * time.Minute

// The desktop, the phone and what the desktop's Harness says.
type programWorld struct {
	*userReviewDesk
	core *sidecar.Sidecar
	// Every event of the desktop's Harness the tests read, in order.
	events chan *sidecar.HarnessEvent
	// How the desktop's scheduled runs ended, in words no view shows, for a failure's text.
	endsLock sync.Mutex
	ends     []string
}

// Hears how a scheduled run ended.
func (self *programWorld) ended(notice sidecar.ProgramScheduleNotice) {
	self.endsLock.Lock()
	defer self.endsLock.Unlock()
	self.ends = append(self.ends, fmt.Sprintf("schedule %v reported %q: %v", notice.ScheduleId, notice.Result.Outcome, notice.Err))
}

// Runs body on a programs world of its own.
func withProgramWorld(t *testing.T, body func(testing.TB, context.Context, *programWorld)) {
	t.Helper()
	withProgramWorldOf(t, nil, body)
}

// The same world with what one case adds to it.
func withProgramWorldOf(t *testing.T, setup *userReviewSetup, body func(testing.TB, context.Context, *programWorld)) {
	t.Helper()
	withUserReviewSetup(t, 1, setup, func(t testing.TB, ctx context.Context, mail *userReviewMailbox) {
		mail.host(ctx, t, func(desk *userReviewDesk) {
			world := &programWorld{userReviewDesk: desk, core: mail.mailbox.Reader.Sidecar(), events: make(chan *sidecar.HarnessEvent, 1024)}
			defer desk.harness.Subscribe(func(event *sidecar.HarnessEvent) {
				switch event.Type {
				case sidecar.HarnessEventToolExecutionEnd, sidecar.HarnessEventCallParked, sidecar.HarnessEventCallResumed, sidecar.HarnessEventAgentSettled:
					select {
					case world.events <- event:
					case <-ctx.Done():
					}
				}
			})()
			body(t, ctx, world)
		})
	})
}

// A program of one agent on this device, saved to the member's vault as the person's own.
func (self *programWorld) save(ctx context.Context, t testing.TB, name string, tools []string, instructions string) (*sidecar.Program, *sidecar.RecordEntryRef) {
	t.Helper()
	return self.saveFor(ctx, t, irevWorker, name, tools, instructions)
}

// The same, its agent on model.
func (self *programWorld) saveFor(ctx context.Context, t testing.TB, model, name string, tools []string, instructions string) (*sidecar.Program, *sidecar.RecordEntryRef) {
	t.Helper()
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: name, Description: "A synthetic program", Entry: name, Trusted: true,
		Agents: []sidecar.ProgramAgent{{Role: "Writer", Spec: sidecar.HarnessAgentSpec{Name: name, Profile: sidecar.HarnessProfileLocal, Model: model,
			Instructions: instructions, Tools: tools, Reviewer: &sidecar.HarnessReviewer{Model: "auto"}, SingleAttempt: true}}}}
	return program, self.put(ctx, t, program, nil)
}

// Writes program's next version and pushes it.
func (self *programWorld) put(ctx context.Context, t testing.TB, program *sidecar.Program, replaces *sidecar.Id) *sidecar.RecordEntryRef {
	t.Helper()
	store, err := self.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Replaces: replaces, Source: sidecar.RecordSourceApprover, Confirmed: true})
	if err != nil {
		t.Fatalf("save %s: %v", program.Name, err)
	}
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	return ref
}

// The ids of the member's programs, in the vault's order.
func (self *programWorld) programs(ctx context.Context, t testing.TB) []sidecar.Id {
	t.Helper()
	store, err := self.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	versions, err := store.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := []sidecar.Id{}
	for _, version := range versions {
		ids = append(ids, version.Program.Id)
	}
	return ids
}

// Starts program as the person, on this device.
func (self *programWorld) start(ctx context.Context, t testing.TB, program sidecar.Id) *sidecar.ProgramRunResult {
	t.Helper()
	runs, err := self.core.ProgramRun()
	if err != nil {
		t.Fatal(err)
	}
	result, err := runs.Start(ctx, &sidecar.ProgramRunArgs{Program: program, Confirmed: true})
	if err != nil {
		t.Fatalf("run the program: %v", err)
	}
	return result
}

// The model's next turns, each priced alike, the worker's unless a turn names another model.
func (self *programWorld) turns(t testing.TB, turns ...*computetest.ScriptedTurn) {
	t.Helper()
	for _, turn := range turns {
		if turn.Match == nil {
			turn.Match = &computetest.ScriptedMatch{}
		}
		if turn.Match.Model == "" {
			turn.Match.Model = irevWorker
		}
		turn.Usage = &sidecar.InferUsage{InputTokens: 60, OutputTokens: 12}
	}
	if err := self.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
}

// A mail_send of one of the member's own aliases to another.
func (self *programWorld) send(t testing.TB, id, to, subject, text string) *computetest.ScriptedToolCall {
	t.Helper()
	return self.sendTo(t, id, []string{to}, subject, text)
}

// A mail_send of one of the member's own aliases to each of to.
func (self *programWorld) sendTo(t testing.TB, id string, to []string, subject, text string) *computetest.ScriptedToolCall {
	t.Helper()
	args, err := json.Marshal(map[string]any{"from_alias": self.sender, "to": to, "subject": subject, "text": text})
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedToolCall{Id: id, Name: "mail_send", Arguments: string(args)}
}

// How many messages of this subject reached the alias.
func (self *programWorld) delivered(ctx context.Context, t testing.TB, address, subject string) int {
	t.Helper()
	page, err := self.mailbox.Mail.ListAddress(ctx, address, nil)
	if err != nil || page == nil {
		t.Fatalf("read the alias: %v", err)
	}
	count := 0
	for _, entry := range page.Entries {
		if entry.RepoId == self.mailbox.MailboxId && entry.Entry.GetSubject() == subject {
			count += 1
		}
	}
	return count
}

// Waits until a sent message of this subject shows at the alias, and requires one copy. A send ends with the deposit,
// which the mailbox's ingester lists at its next pass.
func (self *programWorld) awaitDelivered(ctx context.Context, t testing.TB, address, subject string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, programWorldStepLimit)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		switch count := self.delivered(ctx, t, address, subject); {
		case count == 1:
			return
		case count > 1:
			t.Fatalf("%d copies of %q arrived", count, subject)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("%q never arrived: %v; %s", subject, ctx.Err(), self.standing())
		}
	}
}

// The next event match takes; the ones before it are dropped.
func (self *programWorld) await(ctx context.Context, t testing.TB, label string, match func(*sidecar.HarnessEvent) bool) *sidecar.HarnessEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, programWorldStepLimit)
	defer cancel()
	seen := []string{}
	for {
		select {
		case event := <-self.events:
			if match(event) {
				return event
			}
			var stop, message string
			event.Decode("stopReason", &stop)
			event.Decode("errorMessage", &message)
			seen = append(seen, strings.TrimSpace(string(event.Type)+" "+stop+" "+message))
		case <-ctx.Done():
			t.Fatalf("wait for %s after %q: %v; %s", label, seen, ctx.Err(), self.standing())
		}
	}
}

// What the desktop's schedules and its model came to, for a failure's words.
func (self *programWorld) standing() string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	words := []string{}
	sheet, err := self.core.ProgramSchedules()
	if err != nil {
		return err.Error()
	}
	rows, err := sheet.List(ctx)
	if err != nil {
		words = append(words, "the schedules do not read: "+err.Error())
	}
	for _, row := range rows {
		words = append(words, fmt.Sprintf("schedule %v is %s, waits on %q, last %q, next %s", row.ScheduleId, row.State, row.WaitsOn, row.LastOutcome, row.NextRun.UTC().Format(time.RFC3339)))
	}
	for i, call := range self.model.Calls() {
		words = append(words, fmt.Sprintf("model call %d of %s ended with %v", i+1, call.Name, call.Err))
	}
	self.endsLock.Lock()
	defer self.endsLock.Unlock()
	words = append(words, self.ends...)
	return strings.Join(words, "; ")
}

// The next call the desktop's Harness parks, which must be callId's.
func (self *programWorld) awaitParked(ctx context.Context, t testing.TB, callId string) *sidecar.HarnessParkedCall {
	t.Helper()
	event := self.await(ctx, t, "the call to park", func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventCallParked || event.Type == sidecar.HarnessEventAgentSettled
	})
	if event.Type == sidecar.HarnessEventAgentSettled {
		var stop, message string
		event.Decode("stopReason", &stop)
		event.Decode("errorMessage", &message)
		t.Fatalf("the agent settled for %q %q before call %s parked; %s", stop, message, callId, self.standing())
	}
	parked := event.ParkedCall()
	if parked == nil || parked.CallId != callId || parked.ApprovalId == (sidecar.Id{}) {
		t.Fatalf("parked %+v, want call %s", parked, callId)
	}
	return parked
}

// The next tool result, which must be callId's and hold or be an error as failed says. A call that parks ends too, with
// an answer that it waits and no error, but it did not run, so it does not pass for one that did.
func (self *programWorld) awaitTool(ctx context.Context, t testing.TB, callId string, failed bool) {
	t.Helper()
	event := self.await(ctx, t, "a tool to end", func(event *sidecar.HarnessEvent) bool {
		if event.Type == sidecar.HarnessEventCallParked {
			parked := event.ParkedCall()
			return parked != nil && parked.CallId == callId
		}
		return event.Type == sidecar.HarnessEventToolExecutionEnd
	})
	if event.Type == sidecar.HarnessEventCallParked {
		parked := event.ParkedCall()
		t.Fatalf("call %s waits on %s under %s and did not run; %s", callId, parked.WaitingOn, parked.Row, self.standing())
	}
	var id string
	var isError bool
	if !event.Decode("toolCallId", &id) || !event.Decode("isError", &isError) || id != callId || isError != failed {
		var answer json.RawMessage
		event.Decode("result", &answer)
		t.Fatalf("tool %s ended with error %v, want %s with %v: %s", id, isError, callId, failed, answer)
	}
}

// The agent's next settling, for reason.
func (self *programWorld) awaitSettled(ctx context.Context, t testing.TB, reason string) {
	t.Helper()
	event := self.await(ctx, t, "the agent to settle", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentSettled })
	var stop string
	if !event.Decode("stopReason", &stop) || stop != reason {
		t.Fatalf("the agent settled for %q, want %q", stop, reason)
	}
}

// Schedules program once, 30 to 90 seconds from now: scheduleOnceWithin with the lead that a run at its time needs.
func (self *programWorld) scheduleOnce(ctx context.Context, t testing.TB, program *sidecar.Program, scheduleId string, scope *sidecar.ProgramStandingScope) (sidecar.Id, time.Time) {
	t.Helper()
	return self.scheduleOnceWithin(ctx, t, program, scheduleId, scope, 90*time.Second)
}

// Schedules program once, at the last whole minute within lead, through the person's sheet and their approval on the
// phone. An empty scheduleId files a new schedule, else a new approval of that one. It answers the schedule and its due
// time.
func (self *programWorld) scheduleOnceWithin(ctx context.Context, t testing.TB, program *sidecar.Program, scheduleId string, scope *sidecar.ProgramStandingScope, lead time.Duration) (sidecar.Id, time.Time) {
	t.Helper()
	sheet, err := self.core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	pauseMinutes := uint32(programWorldPauseLimit / time.Minute)
	runner := self.core.Identity().SidecarId
	due := self.calendar.Now().UTC().Add(lead).Truncate(time.Minute)
	review, err := sheet.Review(ctx, program.Id, &sidecar.ProgramPageScheduleRequest{
		ScheduleId: scheduleId, Trigger: "once " + due.Format("2006-01-02 15:04"), Zone: "UTC", Runner: runner.String(), RunnerName: "Fixture desktop",
		Scope: scope, Tools: program.Agents[0].Spec.Tools, RunBudgetNanoUsd: 1_000_000, MonthBudgetNanoUsd: 10_000_000, PauseLimitMinutes: &pauseMinutes,
	})
	if err != nil || review == nil || review.ReviewId == "" {
		t.Fatalf("review the schedule: %v", err)
	}
	pending, err := sheet.Schedule(ctx, review.ReviewId)
	if err != nil || pending.State != sidecar.ProgramPageStatePending || pending.ApprovalId == nil {
		t.Fatalf("scheduling did not wait for the person: %+v, %v", pending, err)
	}
	self.decide(ctx, t, *pending.ApprovalId, sidecar.SidecarActionProgramSchedule, sidecar.Id{}, sdk.SidecarDecisionApprove)
	filed, err := sheet.Schedule(ctx, review.ReviewId)
	if err != nil || filed.State != sidecar.ProgramPageStateFiled || filed.ScheduleId == nil {
		t.Fatalf("file the approved schedule: %+v, %v", filed, err)
	}
	if !self.calendar.Now().Before(due) {
		t.Fatal("the schedule was filed after its due time")
	}
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	return *filed.ScheduleId, due
}

// The row of schedule as the desktop's list shows it.
func (self *programWorld) scheduleRow(ctx context.Context, t testing.TB, schedule sidecar.Id) *sidecar.ProgramListSchedule {
	t.Helper()
	sheet, err := self.core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := sheet.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(rows, func(row *sidecar.ProgramListSchedule) bool {
		return row.ScheduleId != nil && *row.ScheduleId == schedule
	})
	if index < 0 {
		t.Fatalf("no row for the schedule in %d", len(rows))
	}
	return rows[index]
}

// The one approval the pause shows on the phone, still undecided, and the hour it waits at most.
func (self *programWorld) requirePaused(ctx context.Context, t testing.TB, parked *sidecar.HarnessParkedCall, words ...string) {
	t.Helper()
	if parked.Row != "K-86" || parked.Expires.Sub(parked.ParkedAt) != programWorldPauseLimit {
		t.Fatalf("parked under %s for %v, want K-86 for %v", parked.Row, parked.Expires.Sub(parked.ParkedAt), programWorldPauseLimit)
	}
	shown := self.decide(ctx, t, parked.ApprovalId, sidecar.SidecarActionMail, parked.RunId, "")
	for _, word := range words {
		if !strings.Contains(shown.Text, word) {
			t.Fatalf("the phone's notice does not name %q: %s", word, shown.Text)
		}
	}
}

// The pause limit passes with nobody's decision, which ends the parked call unrun.
func (self *programWorld) expirePause(ctx context.Context, t testing.TB, parked *sidecar.HarnessParkedCall) {
	t.Helper()
	self.calendar.expire(ctx, t, parked.Expires)
	resumed := self.await(ctx, t, "the pause limit to end the parked call", func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventCallResumed
	})
	if call := resumed.ParkedCall(); call == nil || call.Id != parked.Id || call.Outcome != sidecar.HarnessParkedExpired {
		t.Fatalf("the pause limit ended the parked call as %+v; %s", call, self.standing())
	}
}

// A page as the fetcher answers it, extracted by the product's own reader.
func programPage(t testing.TB, url, title, text string, at time.Time) *sidecar.FetchedPage {
	t.Helper()
	body := fmt.Sprintf("<!doctype html><html lang=\"en\"><head><title>%s</title></head><body><main><h1>%s</h1><p>%s</p></main></body></html>", title, title, text)
	page, err := sidecar.FetchExtract([]byte(body), "text/html; charset=utf-8", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	page.Url, page.Status, page.FetchedAtMs, page.Bytes = url, 200, at.UnixMilli(), int64(len(body))
	return page
}

// Puts page into the run cache of the program's running entry agent, as a fetch of its own would.
func (self *programWorld) keepPage(t testing.TB, agentName string, page *sidecar.FetchedPage) {
	t.Helper()
	cache, err := self.core.FetchRunCache()
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, agent := range self.harness.Agents() {
		names = append(names, agent.Name())
		if agent.Name() == agentName || strings.HasPrefix(agent.Name(), agentName+"-") {
			cache.Put(agent.Run().Id(), page.Url, page)
			return
		}
	}
	t.Fatalf("no running agent %s among %v", agentName, names)
}
