//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PROG-2's Sam with a model he pays for, whose provider sees what it is sent. His laptop reaches it over the direct path,
// under a signed policy the test publishes, and his phone alone approves what a schedule may spend and disclose. Only the
// schedules read the test's clock.
package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	prog2PaidName  = "notes-digest"
	prog2PaidTask  = "Read the supplier notes and tell me who asks what."
	prog2PaidNotes = "# Suppliers\n\n" + par15NotesFact + "\n"
	// What a run may cost at first, which covers the worst case of one call and not of a second after it, and what the whole
	// digest needs.
	prog2PaidNarrowNanoUsd = 20_000_000
	prog2PaidWideNanoUsd   = 200_000_000
	prog2PaidMonthNanoUsd  = 1_000_000_000
)

// Sam's laptop and phone, the provider's side, and his one program.
type prog2Paid struct {
	*par15Laptop
	settings *prog2Settings
	world    *directComputeWorld
	outside  *par15Outside
	clock    *dueClock
	// where Sam lives, and the time past which he has a short night until his first morning
	home    *time.Location
	evening time.Time
	program *sidecar.Program
	vault   sidecar.Id
	// the last thing each run said as it ended
	stops chan string
}

// Runs a test on them, with the program saved and the laptop awake.
func withProg2Paid(t *testing.T, run func(testing.TB, context.Context, *prog2Paid)) {
	t.Helper()
	executable, evening := parDeskExecutable(t), time.Now().Add(prog2Evening)
	home := prog2Home(t, evening)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newComputeLedgerWorld(t)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		clock := newDueClock()
		world := newExtendedDirectComputeWorld(t, ctx, ledger, &directFixtureClock{}, &directComputeExtension{device: func(settings *sidecar.SidecarSettings) {
			if settings.Program == nil {
				settings.Program = sidecar.DefaultProgramSettings()
			}
			settings.Program.SetScheduleClockForTest(clock)
		}})
		outside := newPar15Outside(t, world.clock)
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{})
		if err != nil {
			t.Fatal(err)
		}
		sam := &prog2Paid{par15Laptop: newPar15Laptop(t, ctx, world, outside, executable, &parTeeModels{clock: world.clock, model: model}),
			settings: defaultProg2Settings(), world: world, outside: outside, clock: clock, home: home, evening: evening, stops: make(chan string, 16)}
		for _, method := range slices.Concat(sidecar.ProgramDaemonMethods(sam.daemon), sidecar.ProgramScheduleDaemonMethods(sam.daemon)) {
			if err := sam.daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}
		sam.note(t, ctx, prog2PaidNotes)
		sam.save(ctx, t)
		defer sam.harness.Subscribe(func(event *sidecar.HarnessEvent) {
			if event.Type != sidecar.HarnessEventAgentSettled {
				return
			}
			var reason, message string
			event.Decode("stopReason", &reason)
			event.Decode("errorMessage", &message)
			select {
			case sam.stops <- reason + ": " + message:
			case <-ctx.Done():
			}
		})()
		sleep, err := sam.daemon.HostLocalProgramSchedules(sam.core.Identity().NetworkId)
		if err != nil {
			t.Fatal(err)
		}
		defer sleep()
		run(t, ctx, sam)
	})
}

// Saves the program, trusted by Sam, whose one agent reads his notes.
func (self *prog2Paid) save(ctx context.Context, t testing.TB) {
	t.Helper()
	self.program = &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: prog2PaidName, Description: "Sum up the supplier notes",
		Entry: prog2PaidName, Trusted: true,
		Agents: []sidecar.ProgramAgent{{Role: "Writer", Spec: sidecar.HarnessAgentSpec{Name: prog2PaidName, Profile: sidecar.HarnessProfileLocal,
			Model: directFixtureModel, Instructions: prog2PaidTask, Tools: []string{"evs_read"}, Reviewer: &sidecar.HarnessReviewer{Model: "auto"}, SingleAttempt: true}}}}
	store, err := self.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: self.program, Source: sidecar.RecordSourceApprover, Confirmed: true})
	if err != nil {
		t.Fatalf("save the program: %v", err)
	}
	self.vault = saved.LogId
	if err := self.approvals.records[0].Flush(ctx); err != nil {
		t.Fatal(err)
	}
}

// Schedules the program for every morning from Sam's app, with a budget for each run, and approves it on his phone, whose
// card must hold every one of says.
func (self *prog2Paid) schedule(ctx context.Context, t testing.TB, runNanoUsd uint64, says ...string) {
	t.Helper()
	programs := self.app.Programs()
	// new terms are for the schedule the program's page shows, when it has one
	raw, err := programs.Show(self.program.Id.String())
	scheduleId := ""
	if current := userReviewJson[sidecar.ProgramPage](t, raw, err).Schedule; current != nil && current.ScheduleId != nil {
		scheduleId = current.ScheduleId.String()
	}
	raw, err = programs.ReviewSchedule(self.program.Id.String(), string(userProgramJson(t, &sidecar.ProgramPageScheduleRequest{
		ScheduleId: scheduleId, Trigger: prog2Trigger, Zone: self.home.String(), Runner: self.core.Identity().SidecarId.String(), RunnerName: "Sam's laptop",
		Tools: self.program.Agents[0].Spec.Tools, Scope: &sidecar.ProgramStandingScope{}, RunBudgetNanoUsd: runNanoUsd, MonthBudgetNanoUsd: prog2PaidMonthNanoUsd,
	})))
	review := userReviewJson[sidecar.ProgramPageScheduleReview](t, raw, err)
	raw, err = programs.Schedule(review.ReviewId)
	pending := userReviewJson[sidecar.ProgramPageScheduleFiled](t, raw, err)
	if pending.State != sidecar.ProgramPageStatePending || pending.ApprovalId == nil {
		t.Fatalf("scheduling did not wait for Sam: %+v", pending)
	}
	laptop, phone := self.approvals.records[0], self.approvals.records[1]
	if err := laptop.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var card *sidecar.SidecarRequestItem
	awaitPassiveVaultT3(t, ctx, "the schedule's request on Sam's phone", func(ctx context.Context) (bool, error) {
		items, err := self.approvals.approvals.Pending(ctx)
		if index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool { return item.ApprovalId == *pending.ApprovalId }); 0 <= index {
			card = items[index]
		}
		return card != nil && card.Render != nil, err
	})
	says = append(says, "Agent "+prog2PaidName+": model "+directFixtureModel)
	for _, words := range says {
		if !strings.Contains(card.Render.Text(), words) {
			t.Errorf("the phone's card does not say %q:\n%s", words, card.Render.Text())
		}
	}
	sayUserReview(prog2Phone, "the card of "+prog2PaidName, card.Render.Text(), says...)
	if err := self.approvals.approvals.Decide(ctx, *pending.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: card.RequestSha256}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("approve the schedule on the phone: %v", err)
	}
	if err := phone.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := self.approvals.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	raw, err = programs.Schedule(review.ReviewId)
	if filed := userReviewJson[sidecar.ProgramPageScheduleFiled](t, raw, err); filed.State != sidecar.ProgramPageStateFiled {
		t.Fatalf("file the approved schedule: %+v", filed)
	}
	if err := laptop.Flush(ctx); err != nil {
		t.Fatal(err)
	}
}

// Moves to the morning this many days after the first, when the digest is due, and waits until its run came to outcome. A
// pausedOn other than "" is what the schedule then waits for Sam to change, with no next run (§29.10, owner decision 1256).
// The provider must have been asked calls more times.
func (self *prog2Paid) morning(ctx context.Context, t testing.TB, days int, outcome, pausedOn string, calls int) {
	t.Helper()
	sheet, err := self.core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	before, next, state := len(self.world.provider.Calls()), prog2Morning(self.home, self.evening, days+1), "active"
	if pausedOn != "" {
		next, state = time.Time{}, "paused"
	}
	self.clock.advanceTo(t, prog2Morning(self.home, self.evening, days))
	ctx, cancel := context.WithTimeout(ctx, self.settings.StepTimeout)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		rows, err := sheet.List(ctx)
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return fmt.Errorf("the digest has %d schedules", len(rows))
		}
		if row := rows[0]; row.LastOutcome != outcome || !row.NextRun.Equal(next) || row.State != state || row.LastReason != pausedOn || row.WaitsOn != pausedOn {
			return fmt.Errorf("the digest's schedule is %+v, want one that is %s on %q, came to %s and is due next at %s", *row, state, pausedOn, outcome, next)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if made := len(self.world.provider.Calls()) - before; made != calls {
		t.Fatalf("the run that came to %s made %d calls, want %d", outcome, made, calls)
	}
	raw, err := self.app.Programs().Show(self.program.Id.String())
	if err != nil {
		t.Fatal(err)
	}
	sayUserReview(prog2Laptop, "the digest's page", raw, fmt.Sprintf(`"last_outcome":%q`, outcome))
	if closing := caseCloseRunning.Load(); closing != nil {
		for i := range calls {
			closing.Effects().Did(prog2CallEffect, fmt.Sprintf("call %d", before+i+1))
		}
	}
}

// What the runs said as they ended, since the last time it was asked.
func (self *prog2Paid) stopped() []string {
	said := []string{}
	for {
		select {
		case stop := <-self.stops:
			said = append(said, stop)
		default:
			return said
		}
	}
}

// The digest's two turns: the notes it asks for, and what it says of them.
func (self *prog2Paid) script(t testing.TB, call string, turns int) {
	t.Helper()
	self.world.provider.Script([]*computetest.FakeInferenceTurn{
		{ToolCalls: []*computetest.ScriptedToolCall{parDeskCall(t, call, "evs_read", map[string]string{"repo": self.repoId.String(), "path": par15NotesPath})},
			Usage: &computetest.FakeInferenceUsage{InputTokens: 8000, OutputTokens: 400}},
		directFixtureTurn(),
	}[:turns]...)
}

// What the close reads of the disclosure: every call the provider took, the notes as Sam's phone opens them, and the
// three times he approved the schedule.
func (self *prog2Paid) closes(t testing.TB, closing *caseClose) {
	t.Helper()
	closing.Effects().Read(prog2CallEffect, func(context.Context) ([]string, error) {
		calls := []string{}
		for i := range self.world.provider.Calls() {
			calls = append(calls, fmt.Sprintf("call %d", i+1))
		}
		return calls, nil
	})
	phone := self.phone.Sidecar()
	closing.Screens().Reads(prog2Phone, "the notes", func(ctx context.Context) (string, error) {
		var content strings.Builder
		_, err := phone.EvsClient().Repo(self.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: par15NotesPath, Fresh: true}, &content)
		return content.String(), err
	})
	closing.Screens().Says(prog2Phone, "the notes", par15NotesFact)
	whole := progApproval(tmplLaptop)
	tmplRecord(closing, "Sam's vault", self.vault, map[sidecar.Id]string{
		self.core.Identity().SidecarId: tmplLaptop, phone.Identity().SidecarId: tmplPhone,
	}, slices.Concat(whole, whole, whole), self.approvals.records...)
}
