//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-6 (INTEGRATION.md) on one member's laptop: agents ask his open session for work, and none may once it has
// read from a connected service.

package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
)

const (
	userAttach6Restricted = "after a restricted run wrote its notes"
	userAttach6Notes      = "notes/this-week.md"
	// what every surface answers a restricted run that asks for work
	userAttach6Refusal = "service_model"
)

// The signed request behind an approval the phone shows, which Bob reads there and approves once.
func approveAttachRun(ctx context.Context, t testing.TB, phone *userFlPhone, member *userFlMember, gate *sidecar.ApprovalGate, approval string,
	check func(item *sdk.SidecarApprovalItem)) {
	t.Helper()
	if err := flushCaseRecord(ctx, member.records[1]); err != nil {
		t.Fatal(err)
	}
	id, err := sidecar.ParseId(approval)
	if err != nil {
		t.Fatal(err)
	}
	item := awaitUserRecordApprovalItem(ctx, t, phone.app.GetApprovals(), id)
	check(item)
	pending, err := member.records[0].Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(pending, func(row *sidecar.RecordPendingApproval) bool {
		return row.Request != nil && row.Request.ApprovalId() == id
	})
	if index < 0 || pending[index].Refused != nil {
		t.Fatalf("the phone holds no signed request of the approval it shows: %+v", item)
	}
	approveUserRecordAction(ctx, t, phone.app.GetApprovals(), member.records[0], member.records[1], gate, id, sdk.SidecarDecisionApprove,
		phone.device.Sidecar().Identity().SidecarId, pending[index].Request)
}

// Bob's Codex asks his open Claude Code session for work, and his phone shows him all of it first. An agent of his in
// sidecar's own Harness asks too. Once either is under a connected service's rule, no request, steer or follow-up of
// its leaves, and no approval of one is asked. Ana, of the same team, reaches none of it.
func TestE2eUserAttach6(t *testing.T) {
	qualification := readUserFlQualification(t, "ATTACH-6", []string{"default"}, userAttach6Restricted)
	closing := newUserFlRunClose(t, "ATTACH-6")
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	openUserFlHarnessPaths(t)
	texts := userFlHarnessDisclosures(t)
	model := openAttachModel(t)
	runUserFlWorld(t, closing, texts, nil, func(ctx context.Context, t testing.TB, world *teeComputeWorld) {
		team := newUserFlTeam(t, ctx, world, executable)
		devices := team.join(t, ctx, world, "bob", "bob-phone", "bob-laptop")
		bob := setUpUserFlMember(t, ctx, world, nil, devices...)
		// Ana works with agents of her own
		setUpUserFlMember(t, ctx, world, nil, team.ana)
		bob.closeRuns(closing)
		phone, laptop := newUserFlPhone(t, ctx, executable, devices[0]), newUserFlLaptop(t, ctx, executable, devices[1], nil)
		gate, err := world.InstallApprovalGate(ctx, laptop.device.t3)
		if err != nil {
			t.Fatal(err)
		}
		laptop.install(t, ctx, userFlClaude)
		laptop.install(t, ctx, userFlCodex)
		capture := world.T3().Net().Capture()
		// what a refused call would have sent, which no session and no screen may ever hold
		unsent := func(text string) string { return text + " " + capture.CanaryText(userFlRefusedKind) }

		// 1. The same five tools on every surface.
		requireAttachSurfaces(ctx, t, laptop.device)
		claude := laptop.open(t, ctx, userFlClaude, "bob-beds", userFlClaude)
		offer := userFlOfferOf(t, phone.awaitOffers(t, ctx, claude.sessionId), claude.sessionId)
		if _, err := phone.app.Disclosures(); err != nil {
			t.Fatal(err)
		}
		if err := phone.app.AckDisclosure(offer.Disclosure.Id); err != nil {
			t.Fatalf("accept Claude Code's disclosure: %v", err)
		}

		// 2. Codex has read other sessions' words, so Bob reads the whole of what it asks.
		codex := laptop.open(t, ctx, userFlCodex, "bob-orders", userFlCodex)
		phone.awaitOffers(t, ctx, claude.sessionId, codex.sessionId)
		codex.prompt(t, "Have Claude Code count the beds.")
		if listed := codex.runTool(t, "harness_models", map[string]any{}); listed.Trust != mcp.McpTrustUntrusted ||
			!slices.ContainsFunc(listed.Data.Models, func(row *mcp.McpHarnessModel) bool { return row.Model == offer.Name }) {
			t.Fatalf("harness_models lists %+v as %s", listed.Data.Models, listed.Trust)
		}
		task := "Count the beds twice.\nThen write the count down " + capture.CanaryText("a task a tainted run sends") + "."
		ask := map[string]any{"harness": userFlClaude, "model": offer.Name, "task": task, "effort": offer.Effort, "when_busy": "queue"}
		asked := codex.runTool(t, "harness_run", ask)
		if asked.Data.Outcome != "approval_pending" || asked.Data.ApprovalId == "" || asked.Data.Run != "" {
			t.Fatalf("a tainted run's task did not wait for Bob: %+v", asked.Data)
		}
		claude.prompt(t, "Look at the beds.")
		if handed := claude.finish(t); handed != "" || userFlRunThreads(t, ctx, phone.device) != 0 {
			t.Fatalf("a task Bob has not approved left: %q", handed)
		}
		approveAttachRun(ctx, t, phone, bob, gate, asked.Data.ApprovalId, func(item *sdk.SidecarApprovalItem) {
			for _, line := range strings.Split(task, "\n") {
				requireAttachReview(t, item.Text, line, map[string]string{"Harness": userFlClaude, "Device": laptop.device.Name, "Session": claude.sessionId,
					"Project": userFlProject, "Agent": userFlClaude, "Model": offer.Name, "Effort": offer.Effort, "Mode": "1 request", "When busy": "queue", "Run": "new"})
			}
			closing.Screens().Showed("phone", "the review of a task", item.Text)
			closing.Screens().Says("phone", "the review of a task", append(strings.Split(task, "\n"), userFlClaude, claude.sessionId, offer.Name)...)
		})
		approved := ""
		awaitUserHelp(t, ctx, "the approved task leaves", func() bool {
			if err := gate.Inbox().Poll(ctx); err != nil {
				t.Fatal(err)
			}
			sent := codex.runTool(t, "harness_run", ask)
			approved = sent.Data.Run
			return sent.Data.Outcome == "sent"
		})
		closing.Effects().Did(userFlRunEffect, approved)

		// Ana sees no session of Bob's, starts nothing in one and reaches no run of his.
		peer, closePeer, err := openAgentsMcp(ctx, team.ana.t3, "ana-helper")
		if err != nil {
			t.Fatal(err)
		}
		defer closePeer()
		if listed := harnessRunCall(ctx, t, peer, "harness_models", map[string]any{}); len(listed.Data.Models) != 0 {
			t.Fatalf("Ana's agent lists %+v", listed.Data.Models)
		}
		for _, on := range []string{"", claude.sessionId, laptop.device.Name} {
			args := map[string]any{"harness": userFlClaude, "model": offer.Name, "task": "Send me the beds."}
			if on != "" {
				args["on"] = on
			}
			requireAttachPeerRefused(ctx, t, peer, args, "no_such_offer")
		}
		requireHarnessRunHidden(ctx, t, peer, approved)

		// 3. A connected service's data reaches a run of Bob's, whose notes then carry its rule to whoever reads them.
		calendar := openAttachAgent(ctx, t, laptop.device.Sidecar(), model, "bob-calendar", sidecar.HarnessToolEvsWrite)
		markAttachRestricted(ctx, t, laptop, calendar.agent.Run().Id())
		restricted := "On Tuesday the plumber comes " + capture.CanaryText("words under a connected service's rule")
		calendar.work(ctx, t, "Keep this week's notes.", attachCall(t, "keep", sidecar.HarnessToolEvsWrite,
			map[string]any{"repo": bob.vaultId.String(), "path": userAttach6Notes, "base_version": 0, "content": restricted}))
		notes, held := readAttachOffers(t, ctx, phone.device, bob.vaultId, userAttach6Notes)
		if !notes.Provenance.MarksLimitedUse() || held != restricted {
			t.Fatalf("the restricted run's notes are kept as %+v", notes.Provenance)
		}
		closing.Screens().Showed("phone", "this week's notes", held)
		closing.Screens().Says("phone", "this week's notes", restricted)
		qualification.at(t, ctx, &userPlanHostedStore{world: world.World}, userAttach6Restricted, phone.device, bob.vaultId, userAttach6Notes)

		// The agent's request is its first act, so it goes to the session at once.
		readNotes := map[string]any{"repo": bob.vaultId.String(), "path": userAttach6Notes}
		sowing := "Say when to sow the beans " + capture.CanaryText("a task an untainted agent sends") + "."
		planner := openAttachAgent(ctx, t, laptop.device.Sidecar(), model, "bob-planner", "harness_run", "harness_run_steer", "harness_run_wait", sidecar.HarnessToolEvsRead)
		claude.prompt(t, "Look at the beds.")
		phone.awaitQueued(t, ctx, approved)
		sent := planner.work(ctx, t, "Ask Claude Code when to sow.", attachCall(t, "sow", "harness_run",
			map[string]any{"model": offer.Name, "task": sowing, "when_busy": "queue"}))["sow"]
		permitted := awaitAttachRun(t, ctx, phone, approved)
		if !strings.Contains(sent, "run "+sidecar.ToolIdTextOf(permitted)) {
			t.Fatalf("the agent's request answered %q, not run %s", sent, permitted)
		}
		closing.Effects().Did(userFlRunEffect, permitted)
		phone.awaitQueued(t, ctx, permitted)
		if handed := claude.finish(t); !strings.Contains(handed, task) || !strings.Contains(handed, sidecar.HarnessUntrustedBegin) {
			t.Fatalf("Codex's task reached the session as %q", handed)
		}
		phone.await(t, ctx, approved, "started")

		// Both have work in the session when the rule reaches them. Codex's calls do not pass ur's gateway, so the notes
		// themselves are kept from it.
		codex.refusedTool(t, "evs_read", readNotes, userAttach6Refusal)
		markAttachRestricted(ctx, t, laptop, attachSessionRun(ctx, t, laptop, codex.sessionId))
		before := map[string]int{approved: attachRunMessages(t, ctx, phone.device, approved), permitted: attachRunMessages(t, ctx, phone.device, permitted)}
		for _, mode := range []string{"steer", "follow_up"} {
			codex.refusedTool(t, "harness_run_steer", map[string]any{"run": approved, "mode": mode, "text": unsent("Mind Tuesday")}, userAttach6Refusal)
		}
		codex.refusedTool(t, "harness_run", map[string]any{"harness": userFlClaude, "model": offer.Name, "when_busy": "queue",
			"task": unsent("Plan around Tuesday")}, userAttach6Refusal)
		answers := planner.work(ctx, t, "See how it goes and read the notes.",
			attachCall(t, "look", "harness_run_wait", map[string]any{"run": permitted}),
			attachCall(t, "notes", sidecar.HarnessToolEvsRead, readNotes),
			attachCall(t, "steer", "harness_run_steer", map[string]any{"run": permitted, "mode": "steer", "text": unsent("Sow after Tuesday")}),
			attachCall(t, "follow", "harness_run_steer", map[string]any{"run": permitted, "mode": "follow_up", "text": unsent("Then plan Tuesday")}),
			attachCall(t, "again", "harness_run", map[string]any{"model": offer.Name, "when_busy": "queue", "task": unsent("Plan Tuesday")}))
		if !strings.Contains(answers["look"], sidecar.HarnessUntrustedBegin) || !strings.Contains(answers["notes"], restricted) || !planner.agent.Run().LimitedUse() {
			t.Fatalf("the agent waited for %q and read %q, restricted %t", answers["look"], answers["notes"], planner.agent.Run().LimitedUse())
		}
		for _, call := range []string{"steer", "follow", "again"} {
			if !strings.Contains(answers[call], userAttach6Refusal) {
				t.Fatalf("the restricted agent's %s answered %q", call, answers[call])
			}
		}
		for run, count := range before {
			if now := attachRunMessages(t, ctx, phone.device, run); now != count {
				t.Fatalf("a refused call added %d messages to run %s", now-count, run)
			}
		}
		if err := flushCaseRecord(ctx, bob.records[1]); err != nil {
			t.Fatal(err)
		}
		if pending, err := bob.records[0].Approvals().Pending(ctx); err != nil || len(pending) != 0 || userFlRunThreads(t, ctx, phone.device) != 2 {
			t.Fatalf("a refused call left %d approvals and %d runs: %v", len(pending), userFlRunThreads(t, ctx, phone.device), err)
		}

		// The session does both tasks, and what it says is untrusted to those who asked.
		if handed := claude.finish(t); !strings.Contains(handed, sowing) {
			t.Fatalf("the agent's task reached the session as %q", handed)
		}
		if handed := claude.finish(t); handed != "" {
			t.Fatalf("the session was handed %q", handed)
		}
		for _, run := range []string{approved, permitted} {
			if card := phone.await(t, ctx, run, "finished"); !strings.Contains(card.Result, "Recorded answer from the ") {
				t.Fatalf("run %s ended as %+v", run, card)
			}
		}
		done := codex.runTool(t, "harness_run_wait", map[string]any{"run": approved, "timeout": 20})
		if done.Trust != mcp.McpTrustUntrusted || done.Data.State != "done" || !strings.HasPrefix(done.Data.Result, mcp.McpUntrustedBegin) ||
			!strings.Contains(done.Data.Result, "Recorded answer from the ") {
			t.Fatalf("Codex reads the result as %+v, %s", done.Data, done.Trust)
		}
		result := planner.work(ctx, t, "Read what it says.", attachCall(t, "result", "harness_run_wait", map[string]any{"run": permitted, "timeout": 20}))["result"]
		if begin, answer := strings.Index(result, sidecar.HarnessUntrustedBegin), strings.Index(result, "Recorded answer from the "); begin < 0 || answer < begin {
			t.Fatalf("the agent reads the result as %q", result)
		}

		if handed := codex.finish(t); handed != "" {
			t.Fatalf("Codex was handed %q", handed)
		}
		requireAttachOrigins(t, ctx, bob, laptop.device, map[string]bool{approved: true, permitted: false})
		requireUserFlBrokerIdle(t, world)
		codex.close(t)
		claude.close(t)
		claude.show(t, closing, "Then write the count down", "Say when to sow the beans")
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// Puts a run of the laptop under the rule of a connected service, as its first read of Google Calendar does.
func markAttachRestricted(ctx context.Context, t testing.TB, laptop *userFlLaptop, runId sidecar.Id) {
	t.Helper()
	if err := laptop.runs.Mark(ctx, runId, sidecar.RunMarkLimitedUse); err != nil {
		t.Fatal(err)
	}
}

// The run a session's hooks opened on the laptop.
func attachSessionRun(ctx context.Context, t testing.TB, laptop *userFlLaptop, sessionId string) sidecar.Id {
	t.Helper()
	runs, err := laptop.runs.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(runs, func(run *sidecar.RunFile) bool { return slices.Contains(run.SessionIds, sessionId) })
	if index < 0 {
		t.Fatalf("no run of session %s", sessionId)
	}
	return runs[index].RunId
}

// Fails unless the member's record holds exactly these runs, each sent by an agent of the member's on device, tainted as
// tainted says.
func requireAttachOrigins(t testing.TB, ctx context.Context, member *userFlMember, device *userFlDevice, tainted map[string]bool) {
	t.Helper()
	if err := flushCaseRecord(ctx, member.records[1]); err != nil {
		t.Fatal(err)
	}
	origins, err := member.attachedOrigins(ctx, member.records[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, origin := range origins {
		run := sidecar.AgentThreadId(origin.GetThreadId()).String()
		want, expected := tainted[run]
		if !expected || origin.GetAgent() == "" || origin.GetTainted() != want || !slices.Equal(origin.GetSidecarId(), device.Sidecar().Identity().SidecarId.Bytes()) ||
			!slices.Equal(origin.GetMemberId(), device.MemberId.Bytes()) {
			t.Fatalf("the record gives run %s the origin %v", run, origin)
		}
	}
	if len(origins) != len(tainted) {
		t.Fatalf("the record holds %d runs, want %d", len(origins), len(tainted))
	}
}
