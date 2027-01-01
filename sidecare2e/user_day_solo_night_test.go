//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DAY-1's digest is a program of Dana's own. She approves its schedule on the phone, and at night it runs on the desktop
// with nobody there: it reads the day's runs from the signed record with the Harness's own tools, on a local model, and
// files what it found in her guide repo.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userDayNightName = "day-digest"
	// The hour it is in the schedule's zone while the test runs.
	userDayNightHour = 21
	// The calls of the program's two working turns.
	userDayNightRunsCall     = "night-runs"
	userDayNightModelsCall   = "night-models"
	userDayNightRestoresCall = "night-restores"
	userDayNightWriteCall    = "night-write"
)

// The desktop's local models, one that works and one that would check it, which the release's manifest lists for the test.
func newUserDay1NightModel(t testing.TB) *computetest.ScriptedModel {
	t.Helper()
	worker, judge := computetest.ScriptedManifestModel("writer"), computetest.ScriptedManifestModel("grader")
	worker.Family, judge.Family = "synthetic-writer", "synthetic-grader"
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{worker, judge}})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	return model
}

// The desktop at night.
type userDay1Night struct {
	*dueNight
	desktop *sidecart3.T3Device
	model   *computetest.ScriptedModel
	phone   *userSdkPhone
	view    *sdk.SidecarHarness
	guide   sidecar.Id
}

// Hosts Dana's schedules on the desktop's daemon, with no app or terminal attached. gate is the desktop's own approval
// gate, which its publish and its mail of the day already used.
func openUserDay1Night(ctx context.Context, t testing.TB, desktop *sidecart3.T3Device, daemon *sidecar.Daemon, gate *sidecar.ApprovalGate,
	model *computetest.ScriptedModel, phone *userSdkPhone, vaultId, guideRepoId sidecar.Id) (*userDay1Night, func()) {
	t.Helper()
	core := desktop.Sidecar()
	writer, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	answers, err := phone.app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	harness := userProgramHarness(t, core, model)
	night := &userDay1Night{desktop: desktop, model: model, phone: phone, view: userBot4PhoneView(t, phone.app), guide: guideRepoId,
		dueNight: &dueNight{stack: &dueStack{laptop: desktop, phone: phone.app}, harness: harness, desk: &userReviewDesk{
			userReviewMailbox: &userReviewMailbox{app: phone.app, model: model, vault: vaultId, gate: gate},
			writer:            writer, answers: answers, harness: harness,
		}}}
	night.zone, night.local = dueZoneAtHour(t, time.Now(), userDayNightHour)
	remove, err := daemon.HostLocalProgramSchedules(core.Identity().NetworkId)
	if err != nil {
		t.Fatalf("host Dana's schedules on the desktop: %v", err)
	}
	return night, remove
}

// Files the digest program and its one run tonight, which the phone shows waiting until Dana approves it there. Answers
// the run's time too.
func (self *userDay1Night) scheduleDigest(ctx context.Context, t testing.TB) (*sidecar.Program, sidecar.Id, time.Time) {
	t.Helper()
	core := self.desktop.Sidecar()
	tools := []string{"harness_runs", sidecar.HarnessToolRecordQuery, sidecar.HarnessToolEvsWrite}
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: userDayNightName, Description: "What the day came to",
		Entry: userDayNightName, Trusted: true, Agents: []sidecar.ProgramAgent{{Role: "Writer", Spec: sidecar.HarnessAgentSpec{
			Name: userDayNightName, Profile: sidecar.HarnessProfileLocal, Model: irevWorker, Tools: tools,
			Instructions: "Read the day's runs in the record and write one digest of them into the guide repo.",
			Reviewer:     &sidecar.HarnessReviewer{Model: "auto"}, SingleAttempt: true}}}}
	store, err := core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("save the digest program: %v", err)
	}
	if err := flushCaseRecord(ctx, self.desk.writer); err != nil {
		t.Fatal(err)
	}
	sheet, err := core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	due := time.Now().Add(90 * time.Second).Truncate(time.Minute)
	review, err := sheet.Review(ctx, program.Id, &sidecar.ProgramPageScheduleRequest{
		Trigger: "once " + due.In(self.local).Format("2006-01-02 15:04"), Zone: self.zone, Runner: core.Identity().SidecarId.String(), RunnerName: "Dana's desktop",
		Tools: tools, RunBudgetNanoUsd: 1_000_000, MonthBudgetNanoUsd: 10_000_000,
	})
	if err != nil || review == nil || review.ReviewId == "" {
		t.Fatalf("review the digest's schedule: %v", err)
	}
	pending, err := sheet.Schedule(ctx, review.ReviewId)
	if err != nil || pending.State != sidecar.ProgramPageStatePending || pending.ApprovalId == nil {
		t.Fatalf("the digest's schedule did not wait for Dana: %+v, %v", pending, err)
	}
	self.desk.decide(ctx, t, *pending.ApprovalId, sidecar.SidecarActionProgramSchedule, sidecar.Id{}, sdk.SidecarDecisionApprove)
	filed, err := sheet.Schedule(ctx, review.ReviewId)
	if err != nil || filed.State != sidecar.ProgramPageStateFiled || filed.ScheduleId == nil || !time.Now().Before(due) {
		t.Fatalf("the digest's schedule was not filed before %s: %+v, %v", due, filed, err)
	}
	if err := flushCaseRecord(ctx, self.desk.writer); err != nil {
		t.Fatal(err)
	}
	return program, *filed.ScheduleId, due
}

// Runs the program at its time. Its model asks the record for the day's runs, model calls and restores, and writes digest
// only once their entries are in what it read. The phone shows the run at work on the desktop, then the filed digest.
func (self *userDay1Night) runDigest(ctx context.Context, t testing.TB, reply userDayModelReply, digest userDayDigest) {
	t.Helper()
	content, err := json.Marshal(digest)
	if err != nil {
		t.Fatal(err)
	}
	program, schedule, due := self.scheduleDigest(ctx, t)
	stall := computetest.NewScriptedStall(0)
	defer stall.Release()
	usage := &sidecar.InferUsage{InputTokens: 90, OutputTokens: 12}
	query := func(id, kind string) *computetest.ScriptedToolCall {
		return dueCall(t, id, sidecar.HarnessToolRecordQuery, map[string]any{"kind": kind, "untrusted": "include"})
	}
	if err := self.model.Script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevWorker}, Usage: usage, Stall: stall, ToolCalls: []*computetest.ScriptedToolCall{
			dueCall(t, userDayNightRunsCall, "harness_runs", map[string]any{}), query(userDayNightModelsCall, "model_call"), query(userDayNightRestoresCall, "restore")}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevWorker, AfterToolCallId: userDayNightRestoresCall}, Usage: usage, ToolCalls: []*computetest.ScriptedToolCall{
			dueCall(t, userDayNightWriteCall, sidecar.HarnessToolEvsWrite, map[string]any{
				"repo": self.guide.String(), "path": userDayDigestPath, "content": string(content), "base_version": 0})}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevWorker, AfterToolCallId: userDayNightWriteCall}, Usage: usage, Text: []string{"The day's digest is filed."}},
	); err != nil {
		t.Fatal(err)
	}
	// the desktop runs on the real clock and a schedule names a minute, so its time is up to 90 s away
	awaitPassiveVaultWithinT3(t, ctx, time.Until(due)+time.Second, "the digest's time", func(context.Context) (bool, error) {
		return !time.Now().Before(due), nil
	})
	self.started(ctx, t, schedule, &dueTurn{stall: stall})
	agents := slices.DeleteFunc(self.harness.Agents(), func(agent sidecar.HarnessAgent) bool { return agent.Name() != userDayNightName })
	if len(agents) != 1 {
		t.Fatalf("the schedule opened %d digest agents, want 1", len(agents))
	}
	defer self.reason(t, agents[0])()
	self.awaitRunning(ctx, t, agents[0].Run().Id())
	stall.Release()
	self.ended(ctx, t, schedule, sidecar.ProgramScheduleCompleted)
	self.checkRead(t, reply, digest)
	self.checkFiled(ctx, t, program, content)
}

// The phone's run list names the desktop as the device the run is open on.
func (self *userDay1Night) awaitRunning(ctx context.Context, t testing.TB, runId sidecar.Id) {
	t.Helper()
	want := []string{"device:" + self.desktop.Sidecar().Identity().SidecarId.String()}
	awaitPassiveVaultT3(t, ctx, "the night run on the phone's run list", func(ctx context.Context) (bool, error) {
		if err := flushCaseRecord(ctx, self.desk.writer); err != nil {
			return false, err
		}
		sizes := userBot4Decode[sidecar.SessionSizes](t, func() (string, error) { return self.view.Runs("{}") })
		return slices.ContainsFunc(sizes.Runs, func(run *sidecar.SessionRunSize) bool {
			return run.RunId == runId && run.ClaimKnown && slices.Equal(run.ClaimedBy, want)
		}), nil
	})
}

// What the record's tools gave the model: Codex's run, both its calls and the restore Dana approved.
func (self *userDay1Night) checkRead(t testing.TB, reply userDayModelReply, digest userDayDigest) {
	t.Helper()
	calls := self.model.Calls()
	if len(calls) != 3 || self.model.Remaining() != 0 {
		t.Fatalf("the digest took %d model calls with %d answers left", len(calls), self.model.Remaining())
	}
	read, err := json.Marshal(calls[1].Request)
	if err != nil {
		t.Fatal(err)
	}
	for what, id := range map[string]string{"Codex's model call": digest.ModelCallEntry, "the restore": digest.RestoreEntry} {
		entryId, err := sidecar.ParseId(id)
		if err != nil {
			t.Fatal(err)
		}
		// record_query answers an entry's id with its dashes
		if !strings.Contains(string(read), sidecar.ToolIdText(entryId)) {
			t.Fatalf("the digest was written without reading %s", what)
		}
	}
	if !strings.Contains(string(read), reply.runId.String()) {
		t.Fatal("the digest was written without the list of the day's runs")
	}
}

// Dana opens the one signed version of the digest on her phone, whose program list shows the run nobody watched.
func (self *userDay1Night) checkFiled(ctx context.Context, t testing.TB, program *sidecar.Program, content []byte) {
	t.Helper()
	evs := self.phone.app.Core().EvsClient()
	if evs == nil {
		t.Fatal("the phone has no store client for the digest")
	}
	reader, desktopId := evs.Repo(self.guide), self.desktop.Sidecar().Identity().SidecarId
	history, err := reader.History(ctx, &sidecar.EvsReadArgs{Path: userDayDigestPath, Fresh: true})
	if err != nil || history == nil || !history.Whole || len(history.Versions) != 1 || history.Versions[0].SignerSidecarId != desktopId {
		t.Fatalf("the phone did not verify exactly one digest signed by the desktop: %v", err)
	}
	var data strings.Builder
	if _, err := reader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userDayDigestPath, MaxByteCount: int64(len(content)), Fresh: true}, &data); err != nil || data.String() != string(content) {
		t.Fatalf("the phone did not open the digest as it was filed: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "the night run on the phone's program list", func(context.Context) (bool, error) {
		list := userBot4Decode[sidecar.ProgramListView](t, func() (string, error) { return self.phone.app.Programs().List("{}") })
		return slices.ContainsFunc(list.All, func(row *sidecar.ProgramListRow) bool { return row.Id == program.Id && row.LastRun != nil }), nil
	})
	if waiting := self.phone.app.GetApprovals().GetPending(); waiting != nil && waiting.Len() != 0 {
		t.Fatalf("%d requests still wait on the phone after the day", waiting.Len())
	}
	t.Log("the scheduled program read the day's runs and filed one signed digest, which the phone opened")
}
