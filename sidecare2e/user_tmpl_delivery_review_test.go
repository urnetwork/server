//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The independent review of a template's own runs, in the world of user_tmpl_delivery_world_test.go. When the reviewer
// is asked, what it is shown, the one retry, Dana's "Send anyway" and her switch are the product's. The verdicts are
// this file's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The kind 29 that waits as shown, as it was signed for Dana.
func (self *tmplDeliveryWorld) approval(ctx context.Context, t testing.TB, shown *sdk.SidecarApprovalItem) *sidecar.ProgramStandingApproval {
	t.Helper()
	items, err := self.answers.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Refused != nil || item.Request == nil || item.Request.ApprovalId().String() != shown.ApprovalId.String() {
			continue
		}
		approval, err := sidecar.ParseProgramScheduleAction(item.Request.Action.Bytes, nil)
		if err != nil {
			t.Fatalf("read the kind 29: %v", err)
		}
		return approval
	}
	t.Fatal("the phone's request is not in Dana's record")
	return nil
}

// Dana's answer to work that failed its review, on the very card her phone shows, once build1 has it.
func (self *tmplDeliveryWorld) decideReview(ctx context.Context, t testing.TB, shown *sdk.SidecarApprovalItem, decision string) {
	t.Helper()
	s12SdkResult(ctx, t, "answer the failed review", func(callback sdk.SidecarResultCallback) {
		self.phone.app.GetApprovals().DecideDelivery(shown, decision, callback)
	})
	if err := flushCaseRecord(ctx, self.answers); err != nil {
		t.Fatal(err)
	}
	if err := self.roomGate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
}

// Dana turns the program's reviewer off on its card. The change is a new version, which needs its own yes.
func (self *tmplDeliveryWorld) reviewerOff(ctx context.Context, t testing.TB, installed *sidecar.ProgramTemplateResult, approved *sidecar.ProgramStandingApproval, repository, name string) {
	t.Helper()
	off := self.laptop.choose(t, "", installed.Program.String(), "none")
	self.shows(tmplLaptop, "the reviewer's sheet", off.Summary, "Turn off independent review for ")
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	draft, err := json.Marshal(&sidecar.ProgramPageScheduleRequest{ScheduleId: installed.Schedule.String(), Trigger: approved.Schedule.Trigger, Zone: approved.Schedule.Zone,
		Runner: approved.Schedule.RunnerSidecarId.String(), RunnerName: approved.Schedule.RunnerName, Tools: approved.Tools,
		RunBudgetNanoUsd: approved.RunBudget.Amount, MonthBudgetNanoUsd: approved.MonthBudget.Amount})
	if err != nil {
		t.Fatal(err)
	}
	programs := self.laptop.app.Programs()
	raw, err := programs.ReviewSchedule(installed.Program.String(), string(draft))
	sheet := userReviewJson[sidecar.ProgramPageScheduleReview](t, raw, err)
	raw, err = programs.Schedule(sheet.ReviewId)
	filed := userReviewJson[sidecar.ProgramPageScheduleFiled](t, raw, err)
	if filed.State != sidecar.ProgramPageStatePending || filed.ApprovalId == nil {
		t.Fatalf("the program without a reviewer did not ask Dana: %+v", filed)
	}
	shown := self.card(ctx, t, *filed.ApprovalId, repository, name)
	if !strings.Contains(shown.Text, "Independent review: off") {
		t.Fatalf("the phone does not say that the reviewer is off:\n%s", shown.Text)
	}
	self.allow(ctx, t, shown)
	raw, err = programs.Schedule(sheet.ReviewId)
	if filed = userReviewJson[sidecar.ProgramPageScheduleFiled](t, raw, err); filed.State != sidecar.ProgramPageStateFiled {
		t.Fatalf("the approved change: %+v", filed)
	}
}

// IREV-10's pull-request template. Its approval names the reviewer, which judges each week's finished work once before
// anything is asked. Work that fails twice waits for Dana's "Send anyway" and then her tap, and off means off.
func TestE2eUserIrev10Template(t *testing.T) {
	qualification := qualifyUserReview(t, "IREV-10 template", 3)
	closing := closeTmpl(t, "IREV-10", nil)
	const (
		repository = tmplInstallApi
		reason     = "Two of the calls now return before they clean up"
		answer     = "Checked every error these functions drop."
	)
	withTmplDeliveryClose(t, closing, "dana-reviewed", map[string]map[string]string{"api": tmplDeliveryStore()}, func(ctx context.Context, t testing.TB, world *tmplDeliveryWorld) {
		preview := world.preview(t, "guardrails", repository)
		request, shown := world.ask(ctx, t, &sidecar.ProgramTemplateRequest{Template: "guardrails", Repository: repository}, preview)
		approved := world.approval(ctx, t, shown)
		if len(approved.Agents) != 1 || approved.Agents[0].Reviewer.Choice != "auto" || approved.Agents[0].Reviewer.Model == "" ||
			!strings.Contains(shown.Text, "Independent review before delivery uses "+approved.Agents[0].Reviewer.Model+" (auto, ") {
			t.Fatalf("the approval's reviewer is %+v, and the phone shows\n%s", approved.Agents, shown.Text)
		}
		world.allow(ctx, t, shown)
		installed := world.finish(ctx, t, request, preview)
		world.agent(repository, "guardrails", func(_ int, _ sidecar.ProgramTemplateFixRequest, tree map[string]string) string {
			tmplInstallRepair(tree, 20)
			return answer
		})
		// what the reviewer was shown so far, and what the agent was asked
		judged := func() ([]*sidecar.ProgramTemplateReviewWork, []sidecar.ProgramTemplateFixRequest) {
			world.host.stateLock.Lock()
			defer world.host.stateLock.Unlock()
			return slices.Clone(world.host.judged), slices.Clone(world.host.requests)
		}
		if works, _ := judged(); len(works) != 0 {
			t.Fatal("the install's own work, which no model did, was judged")
		}
		// Of the three answers Dana gives below, a chaos run loses evs' answer to one: her phone sends it again, and it
		// counts once.
		phone := world.phone.core.Identity().ClientId

		// work that passes goes to her tap as before
		branch := "ur/guardrails/" + world.monday(ctx, t, 1)
		tap := world.waiting(ctx, t, tmplDeliveryOpens)
		works, asked := judged()
		if len(works) != 1 || works[0].Attempt != 1 || works[0].Answer != answer || !strings.HasPrefix(works[0].Preview, "Open one draft pull request in "+repository+": ") ||
			!strings.Contains(works[0].Preview, branch) || !slices.ContainsFunc(works[0].Checks, func(check sidecar.ProgramTemplateRunCheck) bool {
			return check.Name == "errcheck" && check.Fixed == 20 && check.Left == 40
		}) {
			for _, work := range works {
				t.Logf("attempt %d for %q after %q, with %+v", work.Attempt, work.Preview, work.Answer, work.Checks)
			}
			t.Fatalf("the reviewer was asked %d times before the tap", len(works))
		}
		changed := 0
		for name, text := range works[0].Tree {
			if works[0].Base[name] != text {
				changed++
				if !strings.HasSuffix(name, ".go") || strings.Count(works[0].Base[name], "\tos.Remove(") <= strings.Count(text, "\tos.Remove(") {
					t.Errorf("the reviewer sees a change to %s that nobody made", name)
				}
			}
		}
		if changed == 0 {
			t.Fatal("the reviewer sees no change")
		}
		world.requireUnsent(ctx, t, repository, branch)
		tapped := qualification.disturb(t, world.World, userLostPushOf(phone, sidecar.Id{}, nil))
		world.answer(ctx, t, tap, sdk.SidecarDecisionApprove)
		tapped()
		world.delivers(repository, "Guardrails: 20 fixes")
		first := requireTmplDelivery(t, "the reviewed Monday", world.result(ctx, t, installed, 1), sidecar.ProgramTemplateDeliveryReady, "")
		if first.Review == nil || !first.Review.Verdict.Pass || first.SentAnyway {
			t.Fatalf("the first Monday was sent with the review %+v", first.Review)
		}
		world.merge(ctx, t, repository, tmplDeliveryNumber(t, first), tmplChecksDana)

		// failing work gets one more attempt, which is given why, and then waits for her
		func() {
			world.host.stateLock.Lock()
			defer world.host.stateLock.Unlock()
			world.host.judge = func(*sidecar.ProgramTemplateReviewWork) sidecar.HarnessReviewVerdict {
				return tmplChecksVerdict(reason)
			}
		}()
		branch = "ur/guardrails/" + world.monday(ctx, t, 2)
		card := world.waiting(ctx, t, tmplDeliveryOpens)
		if card.Action != "delivery_review" || card.ReviewRunId == nil || !strings.Contains(card.Text, reason) || !strings.Contains(card.Text, tmplChecksReviewer) {
			t.Fatalf("the phone asks %s:\n%s", card.Action, card.Text)
		}
		works, attempts := judged()
		works, attempts = works[1:], attempts[len(asked):]
		if len(works) != 2 || works[0].Attempt != 1 || works[1].Attempt != 2 || works[0].Last || !works[1].Last || len(attempts) != 2 ||
			attempts[1].Reviewer != tmplChecksReviewer || !strings.Contains(attempts[1].Failure, reason) {
			t.Fatalf("the failing work was judged %d times over %d attempts", len(works), len(attempts))
		}
		world.requireUnsent(ctx, t, repository, branch)
		released := qualification.disturb(t, world.World, userLostPushOf(phone, sidecar.Id{}, nil))
		world.decideReview(ctx, t, card, sdk.SidecarDecisionApprove)
		released()
		// her word releases the review, and the pull request is still hers to open
		tap = world.waiting(ctx, t, tmplDeliveryOpens)
		if tap.Action == "delivery_review" {
			t.Fatal("the phone asks about the same review twice")
		}
		world.requireUnsent(ctx, t, repository, branch)
		world.answer(ctx, t, tap, sdk.SidecarDecisionApprove)
		world.delivers(repository, "Guardrails: 20 fixes")
		second := requireTmplDelivery(t, "the Monday sent anyway", world.result(ctx, t, installed, 2), sidecar.ProgramTemplateDeliveryReady, "")
		if !second.SentAnyway || second.Review == nil || second.Review.Verdict.Pass {
			t.Fatalf("the second Monday was sent as %+v", second)
		}
		world.merge(ctx, t, repository, tmplDeliveryNumber(t, second), tmplChecksDana)

		// off in its settings, the same work goes to her tap unjudged. A template's page names no reviewer (QD-2203), so
		// the version she approved is read
		switched := qualification.disturb(t, world.World, userLostPushOf(phone, sidecar.Id{}, nil))
		world.reviewerOff(ctx, t, installed, approved, repository, preview.Name)
		switched()
		store, err := world.laptop.core.ProgramStore()
		if err != nil {
			t.Fatal(err)
		}
		if version, err := store.Get(ctx, installed.Program); err != nil || version.Program.Agents[0].Spec.Reviewer == nil || version.Program.Agents[0].Spec.Reviewer.On {
			t.Fatalf("the approved program still has its reviewer: %v", err)
		}
		world.monday(ctx, t, 3)
		tap = world.waiting(ctx, t, tmplDeliveryOpens)
		if works, _ = judged(); tap.Action == "delivery_review" || len(works) != 3 {
			t.Fatalf("with the reviewer off, %d works were judged and the phone asks %s", len(works), tap.Action)
		}
		world.answer(ctx, t, tap, sdk.SidecarDecisionApprove)
		world.delivers(repository, "Guardrails: 20 fixes")
		third := requireTmplDelivery(t, "the Monday with no reviewer", world.result(ctx, t, installed, 3), sidecar.ProgramTemplateDeliveryReady, "")
		if third.Review != nil || third.SentAnyway {
			t.Fatalf("the third Monday was sent with a review: %+v", third)
		}
		world.unshown("the agent's words")
		// the install, the first Monday's tap, the review she sent anyway and its tap, the reviewer's switch, the last tap
		yes := progApproval(tmplChecksRunner)
		world.closes(ctx, t, 0, slices.Concat(tmplApproved, yes, yes, yes, tmplApproved, yes),
			map[string]string{"source": tmplInstallCanary, "repository": repository, "the reviewer's reason": reason, "the agent's words": answer})
		qualification.finish(t)
	})
}
