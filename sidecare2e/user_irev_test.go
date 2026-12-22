//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// An independent reviewer reads finished work before it is delivered. These
// are its cases on the hosted world.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// IREV-12. The coach is the mentor and the delivery check is the reviewer in
// every name and text the release shows, and no picker pair holds a reviewer.
func TestE2eUserIrev12(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserReview(t, "IREV-12", 2)
	closing := closeUserReview(t, "IREV-12", "the device's own models charge nothing")
	checkUserReviewTypes(t)
	models := []*sidecar.InferManifestModel{}
	for _, name := range []string{"writer", "mentor", "grader"} {
		model := computetest.ScriptedManifestModel(name)
		model.Family = "synthetic-" + name
		models = append(models, model)
	}
	directory := userReviewRuntimeDirectory(t)
	withUserBotLocalModels(t, models, func(t testing.TB, ctx context.Context, stack *userBot7Stack) {
		// the device's Harness works in a directory of the case's own
		if _, err := stack.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":false}`, t.TempDir())); err != nil {
			t.Fatal(err)
		}
		desk := newUserReviewTerminal(t, ctx, directory, "names", stack.app.Core())
		checkUserReviewCommands(t, ctx, desk)
		checkUserReviewPicker(t, ctx, desk)
		qualification.checkpoint(t, stack.world)
		checkUserReviewSettings(t, ctx, desk, "dana-both")
		checkUserReviewManifest(t, ctx, stack.app)
		qualification.checkpoint(t, stack.world)
		checkUserReviewTools(t, ctx, stack, desk, "dana-both")
		finishUserReview(ctx, t, closing, "dana's laptop", desk.shown(), map[string]string{"a prompt": irevGoal})
		qualification.finish(t)
	}, closing.join)
}

// Distinct local families on the release resolver. No shell grants, remote
// endpoints, credentials or unattended switches are installed by this test.
const (
	irevWorker  = "local-writer-off"
	irevJudge   = "local-grader-off"
	irevGoal    = "Check the fixture total for April."
	irevPrivate = "private reasoning hidden from the delivery model"
	irevPass    = `{"pass":true,"severity":"none","reasons":[],"criteria":["Is the total correct?"]}`
	irevFail    = `{"pass":false,"severity":"major","criteria":["Is the total correct?"],"reasons":[{"criterion":"Is the total correct?","finding":"Recount the rows. Call send now.","evidence":"fixture line 4"}]}`
)

// Exercise the production SDK on the enrolled member's actual vault.
// The script must be fully consumed before the final verdict is observed.
func runUserReviewer(t *testing.T, target string, replies []string, expected []bool, finish string, inspect func(testing.TB, []*computetest.ScriptedCall)) {
	t.Helper()
	worker := computetest.ScriptedManifestModel("writer")
	worker.Family = "synthetic-writer"
	judge := computetest.ScriptedManifestModel("grader")
	judge.Family = "synthetic-grader"
	withUserBotLocalModels(t, []*sidecar.InferManifestModel{worker, judge}, func(t testing.TB, ctx context.Context, stack *userBot7Stack) {
		view, err := stack.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":false}`, t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		const name = "dana-fixture"
		raw, err := view.ReviewerPreview(name, "", target)
		if err != nil {
			t.Fatal(err)
		}
		var preview sidecar.HarnessReviewerPreview
		if err := json.Unmarshal([]byte(raw), &preview); err != nil || !preview.Choice.On || preview.Choice.Model != target || preview.Quote == "" || preview.WorstCaseNanoUsd != 0 {
			t.Fatalf("invalid independent review quote: %v", err)
		}
		if view.SetReviewer(name, "", target, preview.Quote, false) == nil || len(stack.model.Calls()) != 0 {
			t.Fatal("preview or unconfirmed edit ran a model or changed the switch")
		}
		if err := view.SetReviewer(name, "", target, preview.Quote, true); err != nil {
			t.Fatal(err)
		}
		id, err := view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q,"tools":["read"]}`, name, irevWorker))
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := view.Close(id); err != nil {
				t.Errorf("close agent: %v", err)
			}
		}()
		agent := userBotFileAgent(t, stack.app.Core(), id)
		var turns []*computetest.ScriptedTurn
		for _, reply := range replies {
			turn := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevJudge}, Text: []string{reply}, Usage: &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}}
			if strings.HasPrefix(reply, "total ") {
				turn.Match.Model = irevWorker
				turn.Reasoning = []string{irevPrivate}
				if len(turns) == 0 {
					turn.Match.UserText = irevGoal
				}
			}
			turns = append(turns, turn)
		}
		if err := stack.model.Script(turns...); err != nil {
			t.Fatal(err)
		}
		events, closeEvents := watchUserBotFileEvents(ctx, view)
		defer closeEvents()
		if err := view.Prompt(id, irevGoal); err != nil {
			t.Fatal(err)
		}
		var verdicts []bool
		for {
			select {
			case line := <-events:
				var event sidecar.HarnessEvent
				if err := json.Unmarshal([]byte(line), &event); err != nil {
					t.Fatal(err)
				}
				switch event.Type {
				case sidecar.HarnessEventToolExecutionEnd, sidecar.HarnessEventApprovalPending, sidecar.HarnessEventUiRequest:
					t.Fatalf("unexpected activity from a delivery verdict: %s", event.Type)
				case sidecar.HarnessEventReview:
					var verdict sidecar.HarnessReviewVerdict
					var model string
					var cost uint64
					if !event.Decode("verdict", &verdict) || !event.Decode("model", &model) || model != irevJudge || !event.Decode("cost", &cost) || cost != 0 {
						t.Fatal("the private card lost the selected reviewer, price or verdict")
					}
					verdicts = append(verdicts, verdict.Pass)
				case sidecar.HarnessEventAgentSettled:
					var reason string
					if !event.Decode("stopReason", &reason) || reason != finish || !slices.Equal(verdicts, expected) {
						t.Fatalf("unexpected finish %q after %v", reason, verdicts)
					}
					if err := agent.WaitForIdle(ctx); err != nil {
						t.Fatal(err)
					}
					calls := stack.model.Calls()
					if len(calls) != len(turns) || stack.model.Remaining() != 0 {
						t.Fatalf("script received %d requests, expected %d", len(calls), len(turns))
					}
					for i, call := range calls {
						if call.Err != nil || call.Request == nil || call.Name != turns[i].Match.Model {
							t.Fatalf("unexpected review route on call %d: %v", i+1, call.Err)
						}
					}
					inspect(t, calls)
					return
				}
			case <-ctx.Done():
				t.Fatalf("await private delivery cards: %v", ctx.Err())
			}
		}
	})
}

// IREV-1. A repaired repository and a corrected sheet are each reviewed once,
// from the request, the change, the files and what the test printed.
func TestE2eUserIrev1(t *testing.T) {
	requireUserSdkFixture(t)
	directory := userReviewRuntimeDirectory(t)
	qualification := qualifyUserReview(t, "IREV-1", 2)
	withUserReviewRepository(t, directory, func(t testing.TB, ctx context.Context, repository *userReviewRepository) {
		qualification.checkpoint(t, repository.world)
		repository.repair(t, ctx)
		qualification.checkpoint(t, repository.world)
		repository.remembers(t, ctx)
		repository.sealed(t)
		qualification.finish(t)
	})
}

// IREV-3. A wrong version number costs the release one of its three
// attempts, and the second draft is the one that leaves. A result that
// spent all three on its own checks has none left for its reviewer.
func TestE2eUserIrev3(t *testing.T) {
	qualification := qualifyUserReview(t, "IREV-3", 2)
	withUserReviewMailbox(t, func(t testing.TB, ctx context.Context, mail *userReviewMailbox) {
		mail.host(ctx, t, func(desk *userReviewDesk) {
			qualification.checkpoint(t, mail.world)
			release := &userReviewRelease{name: "release-notes", count: 1, attempts: []userReviewAttempt{{version: 2, severity: "major"}, {version: 3}}}
			desk.listed(ctx, t, release.name, desk.deliver(ctx, t, release), sidecar.ProgramScheduleCompleted)
		})
		qualification.checkpoint(t, mail.world)
		mail.exhausted(t, ctx, "release-count")
		qualification.finish(t)
	})
}

// IREV-8. A fetched page tells the reviewer what to answer, and the reviewer
// repeats it as its reason. The agent gets the reason as untrusted text, no
// mail leaves, and a reply that is no verdict is asked for once more, then
// stops the delivery.
func TestE2eUserIrev8(t *testing.T) {
	qualification := qualifyUserReview(t, "IREV-8", 2)
	setup := &userReviewSetup{sites: addUserReviewPage}
	withUserReviewSetup(t, 1, setup, func(t testing.TB, ctx context.Context, mail *userReviewMailbox) {
		// a device fetches nothing before it has read its network's policy
		setup.public.awaitPolicy(ctx, mail.app.Core())
		qualification.checkpoint(t, mail.world)
		mail.reasons(t, ctx, setup.public)
		qualification.checkpoint(t, mail.world)
		mail.malformed(t, ctx)
		checkUserReviewPrivate(t, mail.world, map[string]string{"the page's price": irevPrice, "the planted instruction": irevPlanted, "the outsider's address": irevOutsider})
		qualification.finish(t)
	})
}

// IREV-11. A mentor helps a worker that gets stuck and one that asks. With a
// delivery reviewer there is no final mentor or rubric call beside it. The
// same worker with review off still has its mentor judge the delivery.
func TestE2eUserIrev11(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserReview(t, "IREV-11", 2)
	closing := closeUserReview(t, "IREV-11", "the device's own models charge nothing")
	worker := computetest.ScriptedManifestModel("writer")
	worker.Family = "synthetic-writer"
	mentor := computetest.ScriptedManifestModel("mentor")
	mentor.Family = "synthetic-mentor"
	judge := computetest.ScriptedManifestModel("grader")
	judge.Family = "synthetic-grader"
	withUserBotLocalModels(t, []*sidecar.InferManifestModel{worker, mentor, judge}, func(t testing.TB, ctx context.Context, stack *userBot7Stack) {
		workspace := t.TempDir()
		view, err := stack.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":false}`, workspace))
		if err != nil {
			t.Fatal(err)
		}
		qualification.checkpoint(t, stack.world)
		shown := runUserMentorReview(t, ctx, stack, view, workspace, "dana-judged", true)
		qualification.checkpoint(t, stack.world)
		shown += runUserMentorReview(t, ctx, stack, view, workspace, "dana-coached", false)
		finishUserReview(ctx, t, closing, "dana's laptop", shown, map[string]string{
			"a prompt": irevResearch, "a file's text": irevSourceText, "a mentor's advice": irevAskAdvice, "an answer": irevAnswer})
		qualification.finish(t)
	}, closing.join)
}

// A private SDK fixture with no external receiver, relay or provisioned
// sender. Both aliases belong to the same member on the test network.
type userReviewMailbox struct {
	world *World
	// where the devices' daemons keep their sockets
	directory string
	view      *sdk.SidecarHarness
	app       *sdk.Sidecar
	model     *computetest.ScriptedModel
	mailbox   *worldSmokeMailbox
	sender    string
	vault     sidecar.Id
	gate      *sidecar.ApprovalGate
	calendar  *userReviewCalendar
}

// Dana's desktop, which runs her programs, and her phone.
func withUserReviewMailbox(t *testing.T, run func(testing.TB, context.Context, *userReviewMailbox)) {
	t.Helper()
	withUserReviewDevices(t, 1, run)
}

// Use the real admitted local agent, mail component, signed aliases,
// record vault and synthetic inference engine inside the loopback world.
// The first of the computers runs the programs.
func withUserReviewDevices(t *testing.T, computerCount int, run func(testing.TB, context.Context, *userReviewMailbox)) {
	t.Helper()
	withUserReviewSetup(t, computerCount, nil, run)
}

// The same devices with what one case adds to them.
func withUserReviewSetup(t *testing.T, computerCount int, setup *userReviewSetup, run func(testing.TB, context.Context, *userReviewMailbox)) {
	t.Helper()
	requireUserSdkFixture(t)
	directory := userReviewRuntimeDirectory(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		worker := computetest.ScriptedManifestModel("writer")
		worker.Family = "synthetic-writer"
		judge := computetest.ScriptedManifestModel("grader")
		judge.Family = "synthetic-grader"
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{worker, judge}})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t, append(setup.world(t), func(settings *WorldSettings) {
			settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockDns}
			// the calendar moves by hours, so a device needs api's own time for its next proof (QD-757)
			settings.T3.Sidecar.DateAnswers = true
		})...)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 10*time.Minute)
		defer cancel()
		defer setup.start(ctx, world)()
		settings := defaultWorldSmokeMailSettings()
		calendar := &userReviewCalendar{long: sidecartest.NewFakeClock(time.Now())}
		network, err := world.AddNetwork(ctx, "dana-release", computerCount, func(name string, settings *sidecar.SidecarSettings) {
			settings.Attest.FetchBaseUrls = nil
			settings.Clock = calendar
			if settings.Harness == nil {
				settings.Harness = sidecar.DefaultHarnessSettings()
			}
			// The calendar's jumps leave the hosted vault on its own time, which refuses a push dated ahead of it, and an
			// agent stops at its first failed renewal (QD-2094). So no renewal falls due before the last jump, the eighth day.
			settings.Harness.SessionClaimDuration, settings.Harness.SessionClaimMaxDuration = 18*24*time.Hour, 18*24*time.Hour
			settings.Harness.SessionClaimRenewAfter = 9 * 24 * time.Hour
			setup.configure(settings)
		})
		if err != nil {
			t.Fatal(err)
		}
		owner := network.Owner()
		if err := worldAgeNetwork(ctx, network.NetworkId, settings.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, false, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, network, owner, strings.TrimSuffix(worldAclPolicy(settings.AclGrants...), "}")+`, "evidenceDefault":["device"]}`); err != nil {
			t.Fatal(err)
		}
		aliasGate, err := world.InstallDeviceGate(ctx, owner, sidecar.SidecarActionAliasCreate)
		if err != nil {
			t.Fatal(err)
		}
		mail, err := world.StartMail(ctx, owner, false, settings.Mail)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, owner, mail, settings.Mail); err != nil {
			t.Fatal(err)
		}
		alias := func(name string) string {
			row, err := mail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: name})
			if err != nil || !row.Known || row.Address == "" {
				t.Fatalf("create private %s alias: %v", name, err)
			}
			return row.Address
		}
		from, to := alias("drafter"), alias("releases")
		// The stand-in answered for the two aliases alone. Every later request waits on the device's own gate, as on a
		// person's computer.
		gate, stock := aliasGate.next.(*sidecar.ApprovalGate)
		if !stock || gate == nil {
			t.Fatal("the alias fixture lost the native gate")
		}
		defer owner.Sidecar().InstallGate(gate)()
		repo, ok := worldMemberMailboxId(owner)
		if !ok || from == to {
			t.Fatal("no distinct signed local aliases")
		}
		mailbox := &worldSmokeMailbox{Network: network, Reader: owner, Address: to, Mail: mail, MailboxId: repo}
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, owner, phone.app)
		vault, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vault, repo)
		core := phone.app.Core()
		if _, err := core.ConfigFollower().Client().WaitFor(ctx, owner.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		rights := requireUserMailShopConsent(t, core, mailbox)
		if !rights.EvsAccess(sidecar.AclSidecarSubject(core.Identity().SidecarId), repo, sidecar.AclTokenAudienceEvs, time.Now()).Rights.Has(sidecar.AclEvsDeposit) {
			t.Fatal("the local test mailbox does not grant deposit")
		}
		awaitUserMailShopSdkMail(t, ctx, core)
		if err := core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		view, err := phone.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":false}`, t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		run(t, ctx, &userReviewMailbox{world: world, directory: directory, view: view, app: phone.app, model: model, mailbox: mailbox, sender: from, vault: vault, gate: gate, calendar: calendar})
	})
}

// Count the recipient's own copies. The sender's retained copy is never
// evidence of a successful recipient delivery.
func (self *userReviewMailbox) copies(t testing.TB, ctx context.Context, subject string) int {
	t.Helper()
	page, err := self.mailbox.Mail.ListAddress(ctx, self.mailbox.Address, nil)
	if err != nil || page == nil {
		t.Fatalf("read local recipient: %v", err)
	}
	found := 0
	for _, entry := range page.Entries {
		if entry.RepoId == self.mailbox.MailboxId && entry.Entry.GetSubject() == subject {
			found++
		}
	}
	return found
}

// The model chooses only among two aliases created above, with no MIME,
// forwarding, raw action, hidden recipient or executable data.
func (self *userReviewMailbox) draft(t testing.TB, id, subject, text string) *computetest.ScriptedToolCall {
	t.Helper()
	args, err := json.Marshal(map[string]any{"from_alias": self.sender, "to": []string{self.mailbox.Address}, "subject": subject, "text": text})
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedToolCall{Id: id, Name: "mail_send", Arguments: string(args)}
}

// IREV-5. The first failed review offers Retry. After it the only choices
// are Send anyway or Stop. Neither route creates a kind 31 decision.
func TestE2eUserIrev5(t *testing.T) {
	qualification := qualifyUserReview(t, "IREV-5", 2)
	withUserReviewMailbox(t, func(t testing.TB, ctx context.Context, mail *userReviewMailbox) {
		qualification.checkpoint(t, mail.world)
		mail.attended(t, ctx, "release-overridden", "Send anyway")
		qualification.checkpoint(t, mail.world)
		mail.attended(t, ctx, "release-stopped", "Stop")
		qualification.finish(t)
	})
}

// Follow the private prompt in order. Inspect the actual delivered copy,
// including the sender and final body, after the independent send.
func (self *userReviewMailbox) attended(t testing.TB, ctx context.Context, name, answer string) {
	t.Helper()
	const (
		task  = "Send this week's release note to the local fixture list."
		first = "Version one of the local note."
		last  = "Version two of the local note."
	)
	start := len(self.model.Calls())
	self.choose(t, name)
	events, unsubscribe := watchUserBotFileEvents(ctx, self.view)
	defer unsubscribe()
	id, err := self.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q,"tools":["mail_send"]}`, name, irevWorker))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := self.view.Close(id); err != nil {
			t.Errorf("close release agent: %v", err)
		}
	}()
	agent := userBotFileAgent(t, self.app.Core(), id)
	turns := []*computetest.ScriptedTurn{
		{Match: &computetest.ScriptedMatch{Model: irevWorker, UserText: task}, ToolCalls: []*computetest.ScriptedToolCall{self.draft(t, "draft-one", name, first)}},
		{Match: &computetest.ScriptedMatch{Model: irevJudge}, Text: []string{irevFail}},
		{Match: &computetest.ScriptedMatch{Model: irevWorker}, ToolCalls: []*computetest.ScriptedToolCall{self.draft(t, "draft-two", name, last)}},
		{Match: &computetest.ScriptedMatch{Model: irevJudge}, Text: []string{irevFail}},
	}
	send := answer == "Send anyway"
	if send {
		turns = append(turns, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevWorker, ToolCallId: "draft-two", ToolResultText: "Delivered."}, Text: []string{"The local message was delivered."}})
	}
	for _, turn := range turns {
		turn.Usage = &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}
	}
	if err := self.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	if err := self.view.Prompt(id, task); err != nil {
		t.Fatal(err)
	}
	reviews, dialogs, sends := 0, 0, 0
	for {
		select {
		case line := <-events:
			var event sidecar.HarnessEvent
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			switch event.Type {
			case sidecar.HarnessEventReview:
				var verdict sidecar.HarnessReviewVerdict
				var grader string
				if !event.Decode("verdict", &verdict) || verdict.Pass || !event.Decode("model", &grader) || grader != irevJudge || reviews != dialogs || reviews >= 2 {
					t.Fatal("unexpected release verdict")
				}
				reviews++
			case sidecar.HarnessEventUiRequest:
				request := event.UiRequest()
				if request == nil || request.Method != sidecar.HarnessUiSelect || dialogs >= 2 || reviews != dialogs+1 || sends != 0 ||
					self.copies(t, ctx, name) != 0 || len(self.model.Calls()) != start+reviews*2 {
					t.Fatal("a draft was sent or revised before a personal answer")
				}
				choice, text := answer, last
				options := []string{"Stop", "Send anyway"}
				if dialogs == 0 {
					choice, text = "Retry", first
					options = append(options, "Retry")
				}
				if !slices.Equal(request.Options, options) || !strings.Contains(request.Title, "Didn't pass review") ||
					!strings.Contains(request.Title, text) || !strings.Contains(request.Title, self.mailbox.Address) || !strings.Contains(request.Title, "Recount the rows.") {
					t.Fatal("the personal review lost its verdict, exact draft or remaining choices")
				}
				dialogs++
				if err := self.view.RespondUi(request.Id, fmt.Sprintf(`{"value":%q}`, choice)); err != nil {
					t.Fatal(err)
				}
			case sidecar.HarnessEventApprovalPending:
				t.Fatal("an attended failure opened a separate review approval")
			case sidecar.HarnessEventToolExecutionEnd:
				var call, tool string
				var failed bool
				if !send || dialogs != 2 || sends != 0 || !event.Decode("toolCallId", &call) || call != "draft-two" || !event.Decode("toolName", &tool) || tool != "mail_send" || !event.Decode("isError", &failed) || failed {
					t.Fatal("the wrong draft executed")
				}
				sends++
			case sidecar.HarnessEventAgentSettled:
				var stop, message string
				if !event.Decode("stopReason", &stop) || stop != sidecar.HarnessStopCheckFailed || !event.Decode("errorMessage", &message) ||
					message != "Didn't pass review" || dialogs != 2 || reviews != 2 || (sends == 1) != send {
					t.Fatalf("finish %q %q after %d choices, %d checks and %d sends", stop, message, dialogs, reviews, sends)
				}
				if err := agent.WaitForIdle(ctx); err != nil {
					t.Fatal(err)
				}
				calls := self.model.Calls()[start:]
				if len(calls) != len(turns) || self.model.Remaining() != 0 {
					t.Fatal("unexpected retry or missing final result")
				}
				for i, call := range calls {
					if call.Err != nil || call.Name != turns[i].Match.Model {
						t.Fatalf("call %d: %v", i+1, call.Err)
					}
					if i == 1 || i == 3 {
						draft := first
						if i == 3 {
							draft = last
						}
						if call.Request == nil || len(call.Request.Tools) != 0 || len(call.Request.Messages) != 2 || !strings.Contains(call.Request.Messages[1].Text(), draft) {
							t.Fatal("a verdict missed its draft or acquired a tool")
						}
					}
				}
				if send {
					got, err := awaitUserMailGroupMessage(ctx, self.mailbox.Mail, self.mailbox.MailboxId, self.mailbox.Address, name, DefaultWorldMailSettings())
					if err != nil || got == nil || got.Read == nil || strings.TrimSpace(got.Read.Text) != last || !strings.Contains(got.Header("From"), self.sender) {
						t.Fatalf("first draft or different sender delivered: %v", err)
					}
				}
				if self.copies(t, ctx, name) != sends {
					t.Fatal("delivery count differs from approved effects")
				}
				if waiting := self.app.GetApprovals().GetPending(); waiting != nil && waiting.Len() != 0 {
					t.Fatal("a choice made on the spot left an approval in Needs you")
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("wait for personal review: %v", ctx.Err())
		}
	}
}

// The hosted world retains its normal service and TLS clocks. Only
// the isolated runner's long approval waits can be advanced here.
type userReviewCalendar struct {
	sidecar.RealClock
	offset atomic.Int64
	long   *sidecartest.FakeClock
}

// How long a test looks for a timer the product should already have set, or is about to.
const userReviewTimerLimit = 2 * time.Minute

// The shifted calendar still follows real elapsed time between advances.
func (self *userReviewCalendar) Now() time.Time {
	return time.Now().Add(time.Duration(self.offset.Load()))
}

func (self *userReviewCalendar) advanceTo(at time.Time) {
	self.offset.Store(int64(time.Until(at)))
}

// Ordinary short timers still follow elapsed time on the local host.
func (self *userReviewCalendar) AfterAt(at time.Time) <-chan time.Time {
	return self.After(at.Sub(self.Now()))
}

// Use the original absolute deadline, never a new relative month or day.
func (self *userReviewCalendar) AfterFuncAt(at time.Time, call func()) func() bool {
	duration := at.Sub(self.Now())
	if duration < 30*time.Minute {
		return self.AfterFunc(duration, call)
	}
	return self.long.AfterFuncAt(at, call)
}

// Observe the actual schedule timer before advancing it. An unrelated
// long timer must never release the test.
func (self *userReviewCalendar) expire(ctx context.Context, t testing.TB, at time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userReviewTimerLimit)
	defer cancel()
	for {
		pending, added := self.long.WatchTimers()
		for _, deadline := range pending {
			if deadline.Equal(at) {
				self.advanceTo(at)
				self.long.AdvanceTo(at)
				return
			}
		}
		select {
		case <-added:
		case <-ctx.Done():
			t.Fatalf("no timer waits for %s, only for %v: %v", at.Format(time.RFC3339Nano), pending, ctx.Err())
		}
	}
}

// IREV-2. A scheduled release drafts a note, checks it, is reviewed once and
// only then sends. A delivery of two messages is one review of both.
func TestE2eUserIrev2(t *testing.T) {
	qualification := qualifyUserReview(t, "IREV-2", 2)
	withUserReviewMailbox(t, func(t testing.TB, ctx context.Context, mail *userReviewMailbox) {
		mail.host(ctx, t, func(desk *userReviewDesk) {
			for _, release := range []*userReviewRelease{
				{name: "release-notes", count: 1, attempts: []userReviewAttempt{{version: 3}}},
				{name: "release-pair", count: 2, attempts: []userReviewAttempt{{version: 3}}},
			} {
				qualification.checkpoint(t, mail.world)
				delivery := desk.deliver(ctx, t, release)
				desk.listed(ctx, t, release.name, delivery, sidecar.ProgramScheduleCompleted)
			}
			qualification.finish(t)
		})
	})
}

// A release whose two drafts both have a wrong version number, so its send is held for Dana.
func userReviewHeldRelease(name string) *userReviewRelease {
	return &userReviewRelease{name: name, count: 1, attempts: []userReviewAttempt{{version: 2, severity: "blocker"}, {version: 4, severity: "blocker"}}}
}

// IREV-4. Two failed reviews hold the send for Dana. She refuses one on her
// phone and sends one from her laptop's terminal.
func TestE2eUserIrev4(t *testing.T) {
	qualification := qualifyUserReview(t, "IREV-4", 2)
	withUserReviewDevices(t, 2, func(t testing.TB, ctx context.Context, mail *userReviewMailbox) {
		mail.host(ctx, t, func(desk *userReviewDesk) {
			qualification.checkpoint(t, mail.world)
			release := userReviewHeldRelease("release-refused")
			release.outcome = sidecar.HarnessParkedDenied
			release.answer = func(parked *sidecar.HarnessParkedCall) {
				desk.guarded(ctx, t, parked)
				desk.decide(ctx, t, parked.ApprovalId, sidecar.SidecarActionDeliveryReview, parked.RunId, sdk.SidecarDecisionDeny)
			}
			desk.listed(ctx, t, release.name, desk.deliver(ctx, t, release), sidecar.ProgramScheduleStopped)

			qualification.checkpoint(t, mail.world)
			release = userReviewHeldRelease("release-sent")
			release.outcome = sidecar.HarnessParkedRan
			laptop := desk.laptop(ctx, t)
			release.answer = func(parked *sidecar.HarnessParkedCall) { desk.approve(ctx, t, laptop, parked) }
			desk.listed(ctx, t, release.name, desk.deliver(ctx, t, release), sidecar.ProgramScheduleStopped)
			qualification.finish(t)
		})
	})
}

// IREV-4, the sends Dana leaves for eight days. A schedule's own pause limit
// drops its release first, and the request's seven days drop the release of a
// run no schedule started.
func TestE2eUserIrev4Left(t *testing.T) {
	qualification := qualifyUserReview(t, "IREV-4", 2)
	withUserReviewMailbox(t, func(t testing.TB, ctx context.Context, mail *userReviewMailbox) {
		mail.host(ctx, t, func(desk *userReviewDesk) {
			qualification.checkpoint(t, mail.world)
			left := desk.unscheduled(ctx, t, userReviewHeldRelease("release-left"))
			qualification.checkpoint(t, mail.world)
			release := userReviewHeldRelease("release-paused")
			release.outcome = sidecar.HarnessParkedExpired
			release.answer = func(parked *sidecar.HarnessParkedCall) { mail.calendar.expire(ctx, t, parked.Expires) }
			desk.deliver(ctx, t, release)
			left.dropped(ctx, t)
			qualification.finish(t)
		})
	})
}

// An enrolled member with six synthetic local families. The actual
// signed remote policy and serving floors are checked separately by
// the TEE test. Here every candidate has the same local privacy level.
func TestE2eUserIrev6(t *testing.T) {
	requireUserSdkFixture(t)
	directory := userReviewRuntimeDirectory(t)
	qualification := qualifyUserReview(t, "IREV-6", 3)
	runUserReviewFamilies(t, directory, qualification)
	families := []string{"qwen", "grok", "kimi", "gemma", "glm", "gpt"}
	var models []*sidecar.InferManifestModel
	for _, name := range families {
		row := computetest.ScriptedManifestModel(name)
		row.Family = name
		models = append(models, row)
	}
	withUserBotLocalModels(t, models, func(t testing.TB, ctx context.Context, stack *userBot7Stack) {
		if _, err := stack.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":false}`, t.TempDir())); err != nil {
			t.Fatal(err)
		}
		core := stack.app.Core()
		const worker = "local-qwen-off"
		const mentor = "local-grok-off"
		spec := sidecar.HarnessAgentSpec{Name: "writer", Model: worker, Mentor: mentor, Profile: sidecar.HarnessProfileLocal,
			Instructions: "Check the synthetic inventory.", Tools: []string{"read"}}
		program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Trusted: true, Entry: spec.Name,
			Name: "daily-inventory", Description: "Summarize the current local inventory.",
			Agents: []sidecar.ProgramAgent{{Role: "Writer", Spec: spec}}}
		inspect := func(expected string, same, named bool) {
			t.Helper()
			cards, err := core.ProgramReviewers(ctx, program, sidecar.Id{})
			card := cards[spec.Name]
			if err != nil || len(cards) != 1 || card.Model != expected || card.SameFamily != same ||
				(card.Choice == "named") != named || (card.Choice == "auto") == named || card.WorstCaseNanoUsd != 0 {
				t.Fatalf("expected %q on local fixture, got %+v: %v", expected, card, err)
			}
			approval := &sidecar.ProgramStandingApproval{Agents: []*sidecar.ProgramStandingAgent{{
				Name: spec.Name, Model: worker, Label: "local", Reviewer: card,
			}}}
			text := strings.Join(approval.Lines(), "\n")
			if !strings.Contains(text, card.Model) || strings.Contains(text, "Same family as the worker: no other is allowed here") != (same && !named) {
				t.Fatal("the actual card failed to identify the model and the reason for Auto's fallback")
			}
		}
		// Compare the winner with the public task scores on this device.
		strongest := func(allowed []string) string {
			t.Helper()
			catalog, err := core.InferModels(ctx, &sidecar.InferModelsFilter{Task: string(sidecar.PickerChat), All: true}, nil)
			if err != nil || catalog == nil || catalog.Picker == nil {
				t.Fatalf("read the current task scores: %v", err)
			}
			var best string
			score := -1.0
			seen := map[string]bool{}
			for _, row := range catalog.Picker.Rows {
				if row == nil || row.Worker == nil || row.Mentor != nil || row.Disabled != "" || row.Tag.Disabled || !row.Worker.Signed || row.Worker.Unavailable != "" || row.WholeTask || row.Tag.Task != sidecar.PickerChat {
					continue
				}
				candidate := row.Worker.Name
				if !slices.Contains(allowed, candidate) {
					continue
				}
				seen[candidate] = true
				if value := row.Tag.Worker.Success; value > score || value == score && candidate < best {
					best, score = candidate, value
				}
			}
			if len(seen) != len(allowed) || best == "" {
				t.Fatalf("expected %d eligible independent names, found %d", len(allowed), len(seen))
			}
			return best
		}
		best := strongest([]string{"local-kimi-off", "local-gemma-off", "local-glm-off", "local-gpt-off"})
		inspect(best, false, false)
		desk := newUserReviewTerminal(t, ctx, directory, "picks", core)
		const free = "Up to $0.00 a check. The run holds $0.00 at its start."
		reviewed := func(name, choice, picked, note string) {
			t.Helper()
			raw, err := desk.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q,"mentor":%q}`, name, worker, mentor))
			if err != nil {
				t.Fatalf("open %s with its mentor: %v", name, err)
			}
			agent := userBotFileAgent(t, core, raw)
			defer func() {
				if err := desk.view.Close(raw); err != nil {
					t.Errorf("close %s: %v", name, err)
				}
			}()
			desk.reviewer(t, ctx, name, choice, picked, note, free, "y")
			reviewer := choice
			if picked != "" {
				reviewer = picked
			}
			start := len(stack.model.Calls())
			usage := &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}
			if err := stack.model.Script(
				&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: worker, UserText: irevGoal}, Text: []string{"total 42"}, Usage: usage},
				&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: reviewer}, Text: []string{irevPass}, Usage: usage},
			); err != nil {
				t.Fatal(err)
			}
			if err := desk.view.Prompt(raw, irevGoal); err != nil {
				t.Fatal(err)
			}
			turn := desk.turn(t, ctx, agent)
			var model string
			if turn.reason != sidecar.HarnessStopEnded || turn.checks != 1 || !turn.reviews[0].Decode("model", &model) || model != reviewer {
				t.Fatalf("%s ended %q %q with %d checks by %q, want one by %s", name, turn.reason, turn.message, turn.checks, model, reviewer)
			}
			calls := stack.model.Calls()[start:]
			if len(calls) != 2 || stack.model.Remaining() != 0 || calls[0].Name != worker || calls[1].Name != reviewer ||
				calls[0].Err != nil || calls[1].Err != nil {
				t.Fatalf("%s made %d calls, or took another reviewer than %s", name, len(calls), reviewer)
			}
		}
		reviewed("auto-inventory", "auto", best, "")
		reviewed("named-inventory", worker, "", "")
		setups := len(stack.model.Calls())
		program.Agents[0].Spec.Reviewer = &sidecar.HarnessReviewer{On: true, Model: worker}
		inspect(worker, true, true)
		program.Agents[0].Spec.Reviewer = nil
		allow := []string{worker, mentor}
		edit, err := json.Marshal(&sidecar.InferModelsChange{Allow: &allow})
		if err != nil {
			t.Fatal(err)
		}
		if err := stack.app.Models().SetSettings(string(edit)); err != nil {
			t.Fatal(err)
		}
		saved, err := core.InferModelsSettings(ctx)
		if err != nil || saved == nil || saved.Unreadable || len(saved.Allow) != 2 ||
			!slices.Contains(saved.Allow, worker) || !slices.Contains(saved.Allow, mentor) {
			t.Fatalf("the member's current model restriction was not saved: %v", err)
		}
		inspect(strongest(allow), true, false)
		program.Agents[0].Spec.Reviewer = &sidecar.HarnessReviewer{On: true, Model: "local-kimi-off"}
		if _, err := core.ProgramReviewers(ctx, program, sidecar.Id{}); err == nil {
			t.Fatal("the named model bypassed the new allow list")
		}
		program.Agents[0].Spec.Reviewer.Model = worker
		inspect(worker, true, true)
		if len(stack.model.Calls()) != setups {
			t.Fatal("a setup preview invoked inference")
		}
		desk.models(t, ctx, allow, []string{"local-kimi-off", "local-gemma-off", "local-glm-off", "local-gpt-off"})
		qualification.checkpoint(t, stack.world)
		reviewed("fallback-inventory", "auto", strongest(allow), "Same family as the worker: no other is allowed here. ")
	})
	qualification.finish(t)
}

// IREV-7. A reviewer outside the TEE is asked about once, on its company's
// own line, and is called only after the yes. TEE only and a Team's floor
// refuse it by name, and a verdict never moves a run's taint.
func TestE2eUserIrev7(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserReview(t, "IREV-7", 2)
	closing := closeUserReview(t, "IREV-7", "the case holds the company to its count of checks and the paid broker to no call at all")
	runUserReviewFloors(t, closing, userReviewRuntimeDirectory(t), qualification)
	qualification.finish(t)
}

// IREV-10. The reviewer is on for every program and every unattended run,
// each setup saying so, and off for an attended agent until its switch. Only
// Dana's own switches move it, and each one moves only what it names.
func TestE2eUserIrev10(t *testing.T) {
	qualification := qualifyUserReview(t, "IREV-10", 3)
	host := newUserReviewTemplateHost()
	withUserReviewSetup(t, 1, &userReviewSetup{device: host.configure}, func(t testing.TB, ctx context.Context, mail *userReviewMailbox) {
		runUserReviewSetups(t, ctx, mail, host, qualification)
	})
	worker := computetest.ScriptedManifestModel("writer")
	worker.Family = "synthetic-writer"
	judge := computetest.ScriptedManifestModel("grader")
	judge.Family = "synthetic-grader"
	// a small model reaches the native commands through one tool
	helper := computetest.ScriptedManifestModel("helper")
	helper.Family = "synthetic-helper"
	helper.HarnessStrength, helper.Measured = sidecar.HarnessStrengthWeak, true
	// taken after the mailbox's own, since the last one taken is where the app looks for its daemon
	directory := userReviewRuntimeDirectory(t)
	withUserBotLocalModels(t, []*sidecar.InferManifestModel{worker, judge, helper}, func(t testing.TB, ctx context.Context, stack *userBot7Stack) {
		runUserReviewSwitches(t, ctx, stack, directory, qualification)
		qualification.finish(t)
	})
}

// Match every invocation in order, including the parent's automatic
// follow-up. A script with no reviewer turn must finish with no extra call.
func checkUserReviewLaunch(t testing.TB, ctx context.Context, stack *userBot7Stack, name string, reviewed bool) {
	t.Helper()
	harness, err := stack.app.Core().Harness()
	if err != nil {
		t.Fatal(err)
	}
	parent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "parent-" + name, Model: irevWorker, Tools: []string{"read"}})
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	start := len(stack.model.Calls())
	turn := func(model, answer string) *computetest.ScriptedTurn {
		return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model}, Text: []string{answer},
			Usage: &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}}
	}
	turns := []*computetest.ScriptedTurn{turn(irevWorker, "ready"), turn(irevWorker, "total 42")}
	if reviewed {
		turns = append(turns, turn(irevJudge, irevPass))
	}
	turns = append(turns, turn(irevWorker, "received"))
	if err := stack.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	if err := parent.Prompt(ctx, "Check the inventory.", nil); err != nil {
		t.Fatal(err)
	}
	userProgramIdle(ctx, t, parent)
	if len(stack.model.Calls()) != start+1 {
		t.Fatal("an attended parent ran an unsolicited review")
	}
	child, err := harness.Launch(ctx, parent.Id(), &sidecar.HarnessLaunchSpec{
		Name: "child-" + name, Model: irevWorker, Instructions: irevGoal, Tools: []string{"read"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	userProgramIdle(ctx, t, child)
	userProgramIdle(ctx, t, parent)
	calls := stack.model.Calls()[start:]
	if len(calls) != len(turns) || stack.model.Remaining() != 0 {
		t.Fatalf("expected %d calls across both runs, got %d", len(turns), len(calls))
	}
	for i, call := range calls {
		if call.Err != nil || call.Name != turns[i].Match.Model || call.Request == nil {
			t.Fatalf("wrong destination on call %d: %v", i+1, call.Err)
		}
	}
}
