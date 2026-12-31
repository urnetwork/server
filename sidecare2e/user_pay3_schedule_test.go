//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-3's schedule: a program of Dana's that her laptop's daemon runs every hour with nobody at it, before the suspension,
// in it and after the top-up.

package sidecare2e

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userPay3HourlyTask   = "Look up when the harbor lanterns are lit, then read the visitor guide."
	userPay3HourlyBefore = "The guide opens at ten."
	userPay3HourlyAnswer = "The guide opens as before. The search is out of credit."
	// longer than the hours the case's clock moves, since a step ends a claim no awake laptop would let lapse
	userPay3SessionClaim = 24 * time.Hour
)

// Gives a computer's agents and schedules a clock the case moves by the hour. The services hold its requests to their
// own time, so everything else on it keeps the real one.
func userPay3ScheduleClock(clock *parClock) func(name string, device *sidecar.SidecarSettings) {
	return func(_ string, device *sidecar.SidecarSettings) {
		parHarnessClock(clock)(device)
		device.Harness.SessionClaimDuration, device.Harness.SessionClaimMaxDuration = userPay3SessionClaim, userPay3SessionClaim
		device.Harness.SessionClaimRenewAfter = userPay3SessionClaim / 2
		device.Program.SetScheduleClockForTest(clock)
	}
}

// The scheduled program, as the laptop's own Harness and its schedule sheet tell of it.
type userPay3Hourly struct {
	*userToolStation
	clock      *parClock
	scheduleId sidecar.Id
}

// Has Dana keep the program and approve its schedule on her phone. It may search, and fetch from fetchHost alone.
func scheduleUserPay3Hourly(ctx context.Context, t testing.TB, world *userToolWorld, clock *parClock, fetchHost string) *userPay3Hourly {
	t.Helper()
	const name = "lantern-hour"
	desk, core := world.desk, world.desk.core
	remove, err := desk.daemon.HostLocalProgramSchedules(core.Identity().NetworkId)
	if err != nil {
		t.Fatalf("host the laptop's schedules: %v", err)
	}
	t.Cleanup(remove)
	self := &userPay3Hourly{clock: clock, userToolStation: &userToolStation{
		t: t, core: core, harness: desk.harness, model: desk.model, events: newUserToolEvents(),
	}}
	// no app or terminal of Dana's opens the runs
	t.Cleanup(desk.harness.Subscribe(func(event *sidecar.HarnessEvent) {
		if line, err := event.Json(); err == nil {
			self.events.OnEvent(string(line))
		}
	}))

	tools := []string{sidecar.WebFetchToolName, sidecar.WebSearchToolName}
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: name, Description: "Looks up the lighting hour",
		Entry: name, Trusted: true, Agents: []sidecar.ProgramAgent{{Role: "Keeper", Spec: sidecar.HarnessAgentSpec{
			Name: name, Profile: sidecar.HarnessProfileLocal, Model: computetest.ScriptedModelDefaultName, Instructions: userPay3HourlyTask,
			Tools: tools, Reviewer: &sidecar.HarnessReviewer{Model: "auto"}, SingleAttempt: true,
		}}}}
	store, err := core.ProgramStore()
	if err != nil {
		t.Fatalf("open the laptop's programs: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "the saved program", func(ctx context.Context) (bool, error) {
		_, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true})
		if errors.Is(err, sidecar.ErrProgramJournalUnavailable) {
			// the agent's run wrote its last entry while this version was signed, and nothing was saved
			return false, nil
		}
		return err == nil, err
	})
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatalf("send the program: %v", err)
	}
	sheet, err := core.ProgramSchedules()
	if err != nil {
		t.Fatalf("open the laptop's schedules: %v", err)
	}
	review, err := sheet.Review(ctx, program.Id, &sidecar.ProgramPageScheduleRequest{
		Trigger: "every 1h", Zone: "UTC", Runner: core.Identity().SidecarId.String(), RunnerName: "Dana's laptop",
		Scope: &sidecar.ProgramStandingScope{FetchHosts: []string{fetchHost}}, Tools: tools,
		RunBudgetNanoUsd: 10 * uint64(userToolSearchPrice), MonthBudgetNanoUsd: 100 * uint64(userToolSearchPrice),
	})
	if err != nil {
		t.Fatalf("review the schedule: %v", err)
	}
	pending, err := sheet.Schedule(ctx, review.ReviewId)
	if err != nil || pending.State != sidecar.ProgramPageStatePending || pending.ApprovalId == nil {
		t.Fatalf("ask Dana to approve the schedule: %+v, %v", pending, err)
	}
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatalf("publish the schedule's request: %v", err)
	}
	approvals := world.phone.app.GetApprovals()
	item := awaitUserRecordApprovalItem(ctx, t, approvals, *pending.ApprovalId)
	s12SdkResult(ctx, t, "approve the schedule on Dana's phone", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, item, sdk.SidecarDecisionApprove, callback)
	})
	if err := flushCaseRecord(ctx, world.phoneRecord); err != nil {
		t.Fatal(err)
	}
	if err := desk.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	filed, err := sheet.Schedule(ctx, review.ReviewId)
	if err != nil || filed.State != sidecar.ProgramPageStateFiled || filed.ScheduleId == nil {
		t.Fatalf("file the approved schedule: %+v, %v", filed, err)
	}
	self.scheduleId = *filed.ScheduleId
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatal(err)
	}
	return self
}

// Lets an hour pass, and reads the run the daemon then starts to its recorded end: its first call, then turns.
func (self *userPay3Hourly) runNext(ctx context.Context, first *computetest.ScriptedToolCall, turns ...*computetest.ScriptedTurn) *userToolTurn {
	t := self.t
	t.Helper()
	started := computetest.NewScriptedStall(0)
	defer started.Release()
	self.script(append([]*computetest.ScriptedTurn{{Stall: started, ToolCalls: []*computetest.ScriptedToolCall{first}}}, turns...)...)
	from, callCount := self.events.count(), len(self.model.Calls())
	self.clock.advance(time.Hour)
	startCtx, cancel := context.WithTimeout(ctx, userToolTurnTimeout)
	defer cancel()
	select {
	case <-started.Reached():
	case <-startCtx.Done():
		t.Fatalf("the hourly run never asked its model: %v, the schedule reads %+v", startCtx.Err(), self.row(t))
	}
	next := from
	event := self.events.await(ctx, t, "the start of the hourly run", &next, func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentStart })
	agent := userBotFileAgent(t, self.core, event.Agent)
	if messages := self.model.Calls()[callCount].Request.Messages; !slices.ContainsFunc(messages, func(message *sidecar.InferMessage) bool {
		return strings.Contains(message.Text(), userPay3HourlyTask)
	}) {
		t.Fatal("the hourly run's model was not told Dana's task")
	}
	started.Release()
	turn := self.awaitTurn(ctx, agent, from)
	if len(turn.parked) != 0 {
		t.Fatalf("the hourly run parked %d calls inside its approval", len(turn.parked))
	}
	awaitPassiveVaultT3(t, ctx, "the hourly run's outcome", func(context.Context) (bool, error) {
		row := self.row(t)
		if row == nil || row.LastOutcome == "" || row.LastOutcome == sidecar.ProgramScheduleRunning {
			return false, nil
		}
		if row.LastOutcome != sidecar.ProgramScheduleCompleted || !self.clock.Now().Before(row.NextRun) {
			t.Fatalf("the hourly run left the schedule %+v", row)
		}
		return true, nil
	})
	return turn
}

// The schedule as the laptop lists it, nil while the vault's sync proves none.
func (self *userPay3Hourly) row(t testing.TB) *sidecar.ProgramListSchedule {
	t.Helper()
	sheet, err := self.core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := sheet.List(t.Context())
	if err != nil && !errors.Is(err, sidecar.ErrProgramStandingHistoryUnproved) {
		t.Fatalf("list the laptop's schedules: %v", err)
	}
	for _, row := range rows {
		if row.ScheduleId != nil && *row.ScheduleId == self.scheduleId {
			return row
		}
	}
	return nil
}
