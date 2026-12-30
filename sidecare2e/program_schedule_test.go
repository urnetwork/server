//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Scheduled programs end to end (DESIGN-COMPUTE §18's Programs row, §29.10; CTEST-M13-08): the person approves ahead on
// the phone, the desktop's daemon starts the run at its time, and what the approval does not cover waits for the person,
// up to the pause limit.
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What a parked call answers its agent while it waits.
const programParkedAnswer = "This hasn't happened yet."

// The turn a resolved call's message to its agent starts.
func programResumedTurn(answer string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: "[sidecar] Your call"}, Text: []string{answer}}
}

// A scheduled run may mail the one recipient the person approved. Its message to another address waits: the phone shows
// it, the run goes on without it, and at the pause limit it ends unsent with the run recorded as paused too long.
func TestProgramScheduledActionOutsideItsApprovalPauses(t *testing.T) {
	withProgramWorld(t, func(t testing.TB, ctx context.Context, world *programWorld) {
		approved, outside := world.mailbox.Address, world.sender
		program, _ := world.save(ctx, t, "weekly-note", []string{"mail_send"}, "Send the weekly note to the approved list.")
		callCount := len(world.model.Calls())
		world.turns(t,
			&computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{
				world.send(t, "inside", approved, "Weekly note", "Rehearsal starts at seven."),
				world.send(t, "outside", outside, "Weekly note, again", "Rehearsal starts at seven."),
			}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolResultText: programParkedAnswer}, Text: []string{"The note is out. One more address waits for you."}},
		)
		schedule, _ := world.scheduleOnce(ctx, t, program, "", &sidecar.ProgramStandingScope{MailRecipients: []string{approved}})

		parked := world.awaitParked(ctx, t, "outside")
		world.awaitSettled(ctx, t, sidecar.HarnessStopEnded)
		world.requirePaused(ctx, t, parked, outside)
		world.awaitDelivered(ctx, t, approved, "Weekly note")
		if world.delivered(ctx, t, outside, "Weekly note, again") != 0 {
			t.Fatal("the held message went out")
		}
		if row := world.scheduleRow(ctx, t, schedule); row.LastOutcome != sidecar.ProgramScheduleRunning {
			t.Fatalf("the run ended as %q before its pause limit", row.LastOutcome)
		}

		world.expirePause(ctx, t, parked)
		world.outcome(ctx, t, schedule, sidecar.ProgramSchedulePausedTimeout)
		if world.delivered(ctx, t, outside, "Weekly note, again") != 0 || len(world.model.Calls()) != callCount+2 || world.model.Remaining() != 0 {
			t.Fatal("the held message went out, or the expiry started new work")
		}
	})
}

// A page is untrusted, so once a scheduled run has read one, even a message to the approved recipient waits for the
// person. Approved, that one message goes out and the run completes; left alone, it ends at the pause limit unsent.
func TestProgramScheduledSendAfterAPageWaits(t *testing.T) {
	withProgramWorld(t, func(t testing.TB, ctx context.Context, world *programWorld) {
		const pageHost = "hall.example"
		const pageUrl = "https://" + pageHost + "/hours"
		run := func(name string) (*sidecar.HarnessParkedCall, sidecar.Id, string) {
			t.Helper()
			subject := "Hall hours for " + name
			program, _ := world.save(ctx, t, name, []string{"mail_send", "web_fetch"}, "Read the hall's hours and mail them to the approved list.")
			stall := computetest.NewScriptedStall(0)
			defer stall.Release()
			world.turns(t,
				&computetest.ScriptedTurn{Stall: stall, ToolCalls: []*computetest.ScriptedToolCall{{Id: "page-" + name, Name: "web_fetch", Arguments: `{"url":"` + pageUrl + `"}`}}},
				&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "page-" + name, ToolResultText: "opens at noon"},
					ToolCalls: []*computetest.ScriptedToolCall{world.send(t, "send-"+name, world.mailbox.Address, subject, "The hall opens at noon.")}},
				&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolResultText: programParkedAnswer}, Text: []string{"The hours wait for you."}},
			)
			schedule, _ := world.scheduleOnce(ctx, t, program, "", &sidecar.ProgramStandingScope{
				MailRecipients: []string{world.mailbox.Address}, FetchHosts: []string{pageHost}})
			select {
			case <-stall.Reached():
			case <-ctx.Done():
				t.Fatalf("wait for the scheduled run to start: %v; %s", ctx.Err(), world.standing())
			}
			// the page is in the run's own cache, since no exit of this private world reaches a public site
			world.keepPage(t, name, programPage(t, pageUrl, "Hall hours", "The hall opens at noon.", world.calendar.Now()))
			stall.Release()
			world.awaitTool(ctx, t, "page-"+name, false)
			parked := world.awaitParked(ctx, t, "send-"+name)
			world.awaitSettled(ctx, t, sidecar.HarnessStopEnded)
			world.requirePaused(ctx, t, parked, world.mailbox.Address)
			if world.delivered(ctx, t, world.mailbox.Address, subject) != 0 {
				t.Fatal("a run that had read a page mailed without the person")
			}
			return parked, schedule, subject
		}

		parked, schedule, subject := run("hours-approved")
		world.turns(t, programResumedTurn("The hours are out."))
		world.decide(ctx, t, parked.ApprovalId, sidecar.SidecarActionMail, parked.RunId, sdk.SidecarDecisionApprove)
		resumed := world.await(ctx, t, "the approved message to go out", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventCallResumed })
		if call := resumed.ParkedCall(); call == nil || call.Id != parked.Id || call.Outcome != sidecar.HarnessParkedRan {
			t.Fatalf("the approved call came to %+v", call)
		}
		world.awaitSettled(ctx, t, sidecar.HarnessStopEnded)
		world.outcome(ctx, t, schedule, sidecar.ProgramScheduleCompleted)
		world.awaitDelivered(ctx, t, world.mailbox.Address, subject)

		parked, schedule, subject = run("hours-unanswered")
		callCount := len(world.model.Calls())
		world.expirePause(ctx, t, parked)
		world.outcome(ctx, t, schedule, sidecar.ProgramSchedulePausedTimeout)
		if world.delivered(ctx, t, world.mailbox.Address, subject) != 0 || len(world.model.Calls()) != callCount {
			t.Fatal("the unanswered message went out, or the expiry started new work")
		}
	})
}

// The approval names what the program does. After its instructions change, the schedule shows paused on an approval,
// the run due next ends with nothing run (owner decision 1256), and the person's new approval of the program as it now
// is lets the next run start.
func TestProgramScheduledRunWaitsAfterTheProgramChanges(t *testing.T) {
	withProgramWorld(t, func(t testing.TB, ctx context.Context, world *programWorld) {
		scope := &sidecar.ProgramStandingScope{MailRecipients: []string{world.mailbox.Address}}
		program, ref := world.save(ctx, t, "standup-note", []string{"mail_send"}, "Write the standup note.")
		callCount := len(world.model.Calls())
		schedule, due := world.scheduleOnce(ctx, t, program, "", scope)
		if row := world.scheduleRow(ctx, t, schedule); row.State != "active" || row.Paused || row.WaitsOn != "" {
			t.Fatalf("the approved schedule shows %+v", row)
		}

		changed := make(chan struct{}, 1)
		stop, err := world.core.WatchProgramStatus(func() {
			select {
			case changed <- struct{}{}:
			default:
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		program.Agents[0].Spec.Instructions = "Write the standup note and mail it to everyone."
		world.put(ctx, t, program, &ref.EntryId)
		waits := func(row *sidecar.ProgramListSchedule) bool {
			return row.State == "paused" && row.Paused && row.WaitsOn == sidecar.ProgramScheduleReasonApproval
		}
		if row := world.scheduleRow(ctx, t, schedule); !waits(row) || row.LastOutcome != "" {
			t.Fatalf("the changed program's schedule shows %+v", row)
		}
		// the due time ends with nothing run and pauses the schedule (owner decision 1256), which reaches the person's list as
		// a change
		for world.calendar.Now().Before(due) {
			select {
			case <-changed:
			case <-world.calendar.After(due.Sub(world.calendar.Now())):
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		for {
			row := world.scheduleRow(ctx, t, schedule)
			if !waits(row) {
				t.Fatalf("the changed program's schedule no longer waits for the person: %+v", row)
			}
			if row.LastOutcome == sidecar.ProgramScheduleStopped {
				break
			}
			if row.LastOutcome != "" && row.LastOutcome != sidecar.ProgramScheduleRunning {
				t.Fatalf("the changed program's run ended as %q", row.LastOutcome)
			}
			select {
			case <-changed:
			case <-ctx.Done():
				t.Fatalf("the end of the run that was due reached no listener: %v; %s", ctx.Err(), world.standing())
			}
		}
		if ran := len(world.model.Calls()) - callCount; ran != 0 {
			t.Fatalf("the changed program ran: %d model calls", ran)
		}

		world.turns(t, &computetest.ScriptedTurn{Text: []string{"The note is written."}})
		again, _ := world.scheduleOnce(ctx, t, program, schedule.String(), scope)
		if again != schedule {
			t.Fatal("approving the changed program made a second schedule")
		}
		world.awaitSettled(ctx, t, sidecar.HarnessStopEnded)
		world.outcome(ctx, t, schedule, sidecar.ProgramScheduleCompleted)
		calls := world.model.Calls()
		if len(calls) != callCount+1 {
			t.Fatalf("the approved run made %d model calls", len(calls)-callCount)
		}
		if messages := calls[callCount].Request.Messages; !slices.ContainsFunc(messages, func(message *sidecar.InferMessage) bool {
			return strings.Contains(message.Text(), program.Agents[0].Spec.Instructions)
		}) {
			shown := []string{}
			for _, message := range messages {
				shown = append(shown, message.Text())
			}
			t.Fatalf("the approved run read none of the program's new instructions: %q", shown)
		}
	})
}
