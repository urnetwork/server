//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-1's scheduled run. Cleo approves a program and its schedule on her phone, and the laptop's daemon starts it with
// nobody at it.
package sidecare2e

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The shortest pause limit a schedule takes.
const userParPauseLimit = time.Hour

// The nightly run tidies the docs its schedule covers. Its writes of files that instruct everyone's harness wait for
// Cleo, both until an hour after the first of them, and the rest of the work goes on.
func TestE2eUserPar1Scheduled(t *testing.T) {
	const model = "nightly"
	closing := newUserParCaseClose(t, "PAR-1", "the case reads the schedule's recorded outcome, and TestE2eUserPar1 a run's signed record",
		"each step reads what waits on Cleo on her phone and what came of it in the app")
	args := &userParDeskArgs{Close: closing, Who: "cleo", Roomy: true, Team: true, Calendar: true, Models: []*sidecar.InferManifestModel{userParDeskModel(model, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "PAR-1", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		const setupPath, rulesPath, serversPath = "docs/setup.md", "AGENTS.md", ".mcp.json"
		pathTexts := map[string]string{setupPath: desk.canary("Setup: install the tools") + "\n",
			rulesPath: desk.canary("Keep pages short") + "\n", serversPath: `{"mcpServers":{}}` + "\n"}
		repoId := desk.team.repo(ctx, t, desk, pathTexts)
		versions := desk.versions(ctx, t, repoId, setupPath, rulesPath, serversPath)
		remove, err := desk.laptop.git.daemon.HostLocalProgramSchedules(desk.laptop.core.Identity().NetworkId)
		if err != nil {
			t.Fatalf("host the laptop's schedules: %v", err)
		}
		defer remove()
		desk.laptop.harness.SetHost(userBotFileWorkspace(t.TempDir()))
		// nobody is at the run, so the laptop's own Harness keeps its events
		night := &userParAgent{machine: desk.laptop, model: userParDeskModelName(model), feed: newUserParFeed(ctx, desk.settings, "")}
		defer desk.laptop.harness.Subscribe(func(event *sidecar.HarnessEvent) {
			if encoded, err := event.Json(); err == nil {
				night.feed.OnEvent(string(encoded))
			}
		})()

		started := computetest.NewScriptedStall(0)
		defer started.Release()
		tidied := desk.canary("Setup, tidied") + "\n"
		script := desk.script(t,
			night.next(&computetest.ScriptedTurn{Stall: started, ToolCalls: []*computetest.ScriptedToolCall{userParEvsRead("setup", repoId, setupPath),
				userParEvsWrite("rule", repoId, rulesPath, pathTexts[rulesPath]+desk.canary("Date each page")+"\n", versions[rulesPath])}}),
			night.after("rule", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{userParEvsWrite("tidy", repoId, setupPath, tidied, versions[setupPath])}}),
			night.after("tidy", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{
				userParEvsWrite("servers", repoId, serversPath, `{"mcpServers":{"docs":{"command":"docs-server"}}}`+"\n", versions[serversPath])}}),
			night.after("servers", &computetest.ScriptedTurn{Text: []string{"The docs are tidy. Two files wait on Cleo."}}))
		scheduleId := desk.schedule(ctx, t, night.model)
		night.awaitStall(ctx, t, started)
		night.id = night.feed.shown()[0].Agent
		night.HarnessAgent = userBotFileAgent(t, desk.laptop.core, night.id)
		started.Release()

		first := night.checkApproval(t, 0, "rule", sidecar.HarnessToolEvsWrite, "K-86")
		second := night.checkApproval(t, 0, "servers", sidecar.HarnessToolEvsWrite, "K-86")
		if first.Expires.Sub(first.ParkedAt) != userParPauseLimit || !second.ParkedAt.After(first.ParkedAt) || !second.Expires.Equal(first.Expires) {
			t.Fatalf("the parked writes expire at %s and %s, the first parked at %s", first.Expires, second.Expires, first.ParkedAt)
		}
		events := night.settled(t, 0)
		userParResults(t, script.request(t, 1), "setup", "rule")
		if call := userParCallOf(t, events, 0, "tidy"); call.failed {
			t.Fatalf("the write inside the schedule's scope answered %q", call.text)
		}
		checkFiles := func() {
			t.Helper()
			for path, want := range map[string]string{setupPath: tidied, rulesPath: pathTexts[rulesPath], serversPath: pathTexts[serversPath]} {
				if file := desk.read(ctx, t, repoId, path); file.body != want {
					t.Fatalf("%s holds %q", path, file.body)
				}
			}
		}
		checkFiles()
		for _, parked := range []*sidecar.HarnessParkedCall{first, second} {
			desk.team.shows(ctx, t, desk, parked)
		}
		desk.outage(ctx, t, repoId, setupPath)

		from, callCount := len(night.feed.shown()), len(desk.model.Calls())
		desk.calendar.expire(ctx, t, first.Expires)
		for _, parked := range []*sidecar.HarnessParkedCall{first, second} {
			expired, _ := night.awaitParked(t, from, sidecar.HarnessEventCallResumed, parked.CallId)
			if expired.Id != parked.Id || expired.Outcome != sidecar.HarnessParkedExpired {
				t.Fatalf("the undecided %s came out as %+v", parked.CallId, expired)
			}
		}
		awaitPassiveVaultT3(t, ctx, "the schedule to say the run ran out of its pause", func(ctx context.Context) (bool, error) {
			row, err := desk.scheduleRow(ctx, scheduleId)
			return err == nil && row != nil && row.LastOutcome == sidecar.ProgramSchedulePausedTimeout, err
		})
		if len(desk.model.Calls()) != callCount {
			t.Fatal("the expiry started a turn of the model")
		}
		checkFiles()
		desk.showedRun(t, "laptop", night)
	})
}

// Has Cleo keep a program that tidies the site, schedule it on the laptop for the next minute or so, with reads and
// writes of repos and no mail, calendar or service, and approve that on her phone. Answers the schedule.
func (self *userParDesk) schedule(ctx context.Context, t testing.TB, model string) sidecar.Id {
	t.Helper()
	const name = "nightly-tidy"
	core := self.laptop.core
	tools := []string{sidecar.HarnessToolEvsRead, sidecar.HarnessToolEvsWrite}
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: name, Description: "Tidies the site's docs",
		Entry: name, Trusted: true, Agents: []sidecar.ProgramAgent{{Role: "Writer", Spec: sidecar.HarnessAgentSpec{
			Name: name, Profile: sidecar.HarnessProfileLocal, Model: model, Instructions: "Tidy the site's docs.", Tools: tools,
			Reviewer: &sidecar.HarnessReviewer{Model: "auto"}, SingleAttempt: true,
		}}}}
	store, err := core.ProgramStore()
	if err != nil {
		t.Fatalf("open the laptop's programs: %v", err)
	}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("keep the program: %v", err)
	}
	if err := flushCaseRecord(ctx, self.laptop.writer); err != nil {
		t.Fatalf("send the program: %v", err)
	}
	sheet, err := core.ProgramSchedules()
	if err != nil {
		t.Fatalf("open the laptop's schedules: %v", err)
	}
	pause := uint32(userParPauseLimit / time.Minute)
	target := self.calendar.Now().UTC().Add(90 * time.Second).Truncate(time.Minute)
	preview, err := sheet.Review(ctx, program.Id, &sidecar.ProgramPageScheduleRequest{
		Trigger: "once " + target.Format("2006-01-02 15:04"), Zone: "UTC", Runner: core.Identity().SidecarId.String(), RunnerName: "Cleo's laptop",
		Scope: &sidecar.ProgramStandingScope{}, Tools: tools, RunBudgetNanoUsd: 1_000_000, MonthBudgetNanoUsd: 10_000_000, PauseLimitMinutes: &pause,
	})
	if err != nil || preview == nil || preview.ReviewId == "" {
		t.Fatalf("review the schedule: %v", err)
	}
	pending, err := sheet.Schedule(ctx, preview.ReviewId)
	if err != nil || pending.State != sidecar.ProgramPageStatePending || pending.ApprovalId == nil {
		t.Fatalf("ask Cleo to approve the schedule: %+v, %v", pending, err)
	}
	self.team.answer(ctx, t, self, *pending.ApprovalId, sdk.SidecarDecisionApprove)
	filed, err := sheet.Schedule(ctx, preview.ReviewId)
	if err != nil || filed.State != sidecar.ProgramPageStateFiled || filed.ScheduleId == nil || !self.calendar.Now().Before(target) {
		t.Fatalf("file the approved schedule before %s: %+v, %v", target, filed, err)
	}
	return *filed.ScheduleId
}

// The schedule as the laptop lists it, or nil.
func (self *userParDesk) scheduleRow(ctx context.Context, scheduleId sidecar.Id) (*sidecar.ProgramListSchedule, error) {
	sheet, err := self.laptop.core.ProgramSchedules()
	if err != nil {
		return nil, err
	}
	rows, err := sheet.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.ScheduleId != nil && *row.ScheduleId == scheduleId {
			return row, nil
		}
	}
	return nil, nil
}
