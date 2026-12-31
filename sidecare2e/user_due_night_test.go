//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Scheduled runs of the DUE cases: a signed program on the laptop's daemon at
// night, which its person approved on the phone and does not attend.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The laptop at night, where it is now 2 am.
type dueNight struct {
	stack   *dueStack
	desk    *userReviewDesk
	harness *sidecar.Harness
	folder  string
	zone    string
	local   *time.Location
}

// Hosts the network's schedules on the laptop's daemon, with no app or terminal attached.
func (self *dueStack) openNight(ctx context.Context, t testing.TB) (*dueNight, func()) {
	t.Helper()
	core := self.laptop.Sidecar()
	gate, err := self.world.InstallApprovalGate(ctx, self.laptop)
	if err != nil {
		t.Fatal(err)
	}
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	night := &dueNight{stack: self, harness: harness, folder: t.TempDir(), desk: &userReviewDesk{
		userReviewMailbox: &userReviewMailbox{app: self.phone, model: self.model, vault: self.vaultId, gate: gate},
		writer:            self.laptopRecord, answers: self.phoneRecord, harness: harness,
	}}
	night.zone, night.local = dueZoneAtHour(t, self.clock.Now(), 2)
	harness.SetHost(userBotFileWorkspace(night.folder))
	night.folder = harness.WorkspaceParentForTest()
	home := t.TempDir()
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{Instance: "due-night", Home: home, StateDirectory: home, Version: sidecar.Version,
		SocketPath: filepath.Join(home, "ur", "night.sock"), Local: sidecar.DefaultSidecarSettings().LocalSettings})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	closeDaemon := func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("end the laptop's daemon: %v", err)
		}
	}
	network := core.Identity().NetworkId
	if err := daemon.AddSidecar(network, core); err != nil {
		closeDaemon()
		t.Fatal(err)
	}
	remove, err := daemon.HostLocalProgramSchedules(network)
	if err != nil {
		closeDaemon()
		t.Fatal(err)
	}
	return night, func() {
		remove()
		closeDaemon()
	}
}

// Files a program with no deadline of its own, to run once a little later tonight, and approves its schedule on the phone.
// Answers the model that checks its result too, the reviewer every program has unless its person turns it off (§49.10).
func (self *dueNight) schedule(ctx context.Context, t testing.TB, name, model string) (*sidecar.Program, sidecar.Id, time.Time, string) {
	t.Helper()
	core := self.stack.laptop.Sidecar()
	tools := []string{"work_plan", "write"}
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: name, Description: "Notes in their folders",
		Entry: name, Trusted: true, Favorite: true, Agents: []sidecar.ProgramAgent{{Role: "Sorter", Spec: sidecar.HarnessAgentSpec{
			Name: name, Profile: sidecar.HarnessProfileLocal, Model: model, Instructions: "Sort the notes into folders.", Tools: tools}}}}
	store, err := core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	if err := flushCaseRecord(ctx, self.desk.writer); err != nil {
		t.Fatal(err)
	}
	sheet, err := core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	at := self.stack.clock.Now().Add(150 * time.Second).Truncate(time.Minute)
	preview, err := sheet.Review(ctx, program.Id, &sidecar.ProgramPageScheduleRequest{
		Trigger: "once " + at.In(self.local).Format("2006-01-02 15:04"), Zone: self.zone, Runner: core.Identity().SidecarId.String(), RunnerName: "Sam's laptop",
		Tools: tools, RunBudgetNanoUsd: 1_000_000, MonthBudgetNanoUsd: 10_000_000,
	})
	if err != nil || preview == nil || preview.Approval == nil {
		t.Fatalf("review the schedule of %s: %v", name, err)
	}
	if agents := preview.Approval.Agents; len(agents) != 1 || agents[0].Reviewer.Model == "" || agents[0].Reviewer.Model == model {
		t.Fatalf("the schedule of %s names no reviewer of another model: %v", name, preview.Approval.Lines())
	}
	pending, err := sheet.Schedule(ctx, preview.ReviewId)
	if err != nil || pending.State != sidecar.ProgramPageStatePending || pending.ApprovalId == nil {
		t.Fatalf("the schedule of %s asked for no approval: %v", name, err)
	}
	self.desk.decide(ctx, t, *pending.ApprovalId, sidecar.SidecarActionProgramSchedule, sidecar.Id{}, sdk.SidecarDecisionApprove)
	filed, err := sheet.Schedule(ctx, preview.ReviewId)
	if err != nil || filed.State != sidecar.ProgramPageStateFiled || filed.ScheduleId == nil || !self.stack.clock.Now().Before(at) {
		t.Fatalf("the schedule of %s was not filed before %s: %v", name, at, err)
	}
	if err := flushCaseRecord(ctx, self.desk.writer); err != nil {
		t.Fatal(err)
	}
	return program, *filed.ScheduleId, at, preview.Approval.Agents[0].Reviewer.Model
}

// Waits until the occurrence's first request reaches the model, or fails with the scheduler's word on why it never ran.
func (self *dueNight) started(ctx context.Context, t testing.TB, schedule sidecar.Id, first *dueTurn) {
	t.Helper()
	sheet, err := self.stack.laptop.Sidecar().ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	state := ""
	defer func() {
		if t.Failed() {
			t.Logf("the schedule last read %s", state)
		}
	}()
	awaitPassiveVaultT3(t, ctx, "the start of the scheduled run", func(ctx context.Context) (bool, error) {
		select {
		case <-first.stall.Reached():
			return true, nil
		default:
		}
		rows, err := sheet.List(ctx)
		if errors.Is(err, sidecar.ErrProgramStandingHistoryUnproved) {
			// a list read while the vault syncs proves nothing yet, and the person's next look reads it again
			return false, nil
		}
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			if row.ScheduleId == nil || *row.ScheduleId != schedule {
				continue
			}
			state = fmt.Sprintf("%q, waiting on %q, next at %s, last run %q", row.State, row.WaitsOn, row.NextRun, row.LastOutcome)
			if row.LastOutcome != "" && row.LastOutcome != sidecar.ProgramScheduleRunning {
				return false, fmt.Errorf("the scheduled run ended %q with no model call", row.LastOutcome)
			}
		}
		return false, nil
	})
}

// Follows how the agent's prompts end, and says it where the test fails: the schedule itself only says "stopped".
func (self *dueNight) reason(t testing.TB, agent sidecar.HarnessAgent) func() {
	var stateLock sync.Mutex
	ends := []string{}
	remove := agent.Subscribe(func(event *sidecar.HarnessEvent) {
		if event.Type != sidecar.HarnessEventAgentSettled {
			return
		}
		reason, message := "", ""
		event.Decode("stopReason", &reason)
		event.Decode("errorMessage", &message)
		stateLock.Lock()
		defer stateLock.Unlock()
		ends = append(ends, fmt.Sprintf("%q %s", reason, message))
	})
	return func() {
		remove()
		stateLock.Lock()
		defer stateLock.Unlock()
		if t.Failed() {
			t.Logf("the scheduled agent's prompts ended %q", ends)
		}
	}
}

// Waits for the scheduler's own word on how the occurrence ended.
func (self *dueNight) ended(ctx context.Context, t testing.TB, schedule sidecar.Id, want string) {
	t.Helper()
	sheet, err := self.stack.laptop.Sidecar().ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the end of the scheduled run", func(ctx context.Context) (bool, error) {
		rows, err := sheet.List(ctx)
		if errors.Is(err, sidecar.ErrProgramStandingHistoryUnproved) {
			// a list read while the vault syncs proves nothing yet, and the person's next look reads it again
			return false, nil
		}
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			if row.ScheduleId == nil || *row.ScheduleId != schedule || row.LastOutcome == "" || row.LastOutcome == sidecar.ProgramScheduleRunning {
				continue
			}
			if row.LastOutcome != want {
				return false, fmt.Errorf("the scheduled run ended %q, want %q", row.LastOutcome, want)
			}
			return true, nil
		}
		return false, nil
	})
}

// Runs a new program on its schedule. Its run gets window from the agent's own estimate of these minutes.
func (self *dueNight) run(ctx context.Context, t testing.TB, name, model string, estimate int, window time.Duration) {
	t.Helper()
	program, schedule, at, reviewer := self.schedule(ctx, t, name, model)
	script := self.stack.script(model)
	plan := dueNotesPlan(estimate)
	first := script.turn(t, "", dueCall(t, name+"-plan", "work_plan", plan))
	write := script.turn(t, "", dueWrite(t, name+"-write", dueIndexPath, dueIndexText),
		dueCall(t, name+"-done", "work_plan", plan.with(map[string]string{"sort": "done"})))
	last := script.turn(t, "The notes are sorted.")
	review := self.stack.script(reviewer)
	verdict := review.turn(t, irevPass)
	self.stack.clock.advanceTo(t, at)
	self.started(ctx, t, schedule, first)
	var agent sidecar.HarnessAgent
	for _, open := range self.harness.Agents() {
		if open.Name() == name {
			agent = open
		}
	}
	if agent == nil {
		t.Fatalf("the schedule opened no agent for %s", name)
	}
	defer self.reason(t, agent)()
	first.stall.Release()
	script.request(ctx, t, write)
	reading, err := self.harness.Deadline(agent.Id(), agent.Run().Id())
	if err != nil {
		t.Fatal(err)
	}
	if reading.Source != sidecar.HarnessDeadlineProposal || !reading.Due.Equal(reading.Requested.Add(window)) || reading.Requested.Before(at) {
		t.Fatalf("%s started %s and is due %s by %q, want %s after its start", name, reading.Requested, reading.Due, reading.Source, window)
	}
	write.stall.Release()
	script.request(ctx, t, last)
	last.stall.Release()
	review.request(ctx, t, verdict)
	verdict.stall.Release()
	self.ended(ctx, t, schedule, sidecar.ProgramScheduleCompleted)

	// the phone's program list shows the run that no one watched
	awaitPassiveVaultT3(t, ctx, "the scheduled run on the phone's program list", func(ctx context.Context) (bool, error) {
		raw, err := self.stack.phone.Programs().List("{}")
		if err != nil {
			return false, nil
		}
		var list struct {
			All []sidecar.ProgramListRow `json:"all"`
		}
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return false, err
		}
		for _, row := range list.All {
			if row.Id == program.Id {
				// the program is new tonight, so any run it shows is this one
				return row.LastRun != nil, nil
			}
		}
		return false, nil
	})
	view := self.stack.recorded(ctx, t, self.stack.laptopRecord, self.stack.phoneRecord, agent)
	dueWantBounds(t, view, self.stack.laptop.Sidecar().Identity().SidecarId,
		dueBound{Due: reading.Requested.Add(time.Hour), Source: sidecar.HarnessDeadlineDefault}, dueBound{Due: reading.Due, Source: reading.Source})
	if left, err := userWorkspacesIn(self.folder); err != nil || len(left) != 0 {
		t.Fatalf("the ended run left %d workspaces: %v", len(left), err)
	}
}
