//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The faults a chaos run puts on a reviewed run: the reviewer judged the work and what it said is lost, or a store took
// what a device sent it and the answer is lost. Each says what must hold then: a delivery is judged once however its
// answers fare, and nothing goes out that no verdict let go.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
)

// The next point of the case, where a chaos run loses the end of what the reviewer said of one of the person's asks.
// turns are the calls the run makes before that, and heard how many verdicts are among them. ask prompts the agent and
// follows it to its end. The run has no verdict then: it says that the reviewer is unavailable, delivers nothing as
// reviewed and buys no second one (QD-2119), so the person asks again, which is the case's own next step.
func (self *userReviewQualification) losesVerdict(t testing.TB, model *computetest.ScriptedModel, said *computetest.ScriptedTurn, heard int, turns []*computetest.ScriptedTurn, ask func() *userReviewTurn) {
	t.Helper()
	if !self.falls() {
		return
	}
	lost := *said
	lost.Cut = &computetest.ScriptedCut{AfterDeltas: len(said.Text) + len(said.ToolCalls)}
	script := append(append([]*computetest.ScriptedTurn{}, turns...), &lost)
	for _, turn := range script {
		if turn.Usage == nil {
			turn.Usage = &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}
		}
	}
	start := len(model.Calls())
	if err := model.Script(script...); err != nil {
		t.Fatal(err)
	}
	turn := ask()
	calls := model.Calls()[start:]
	if turn.reason != sidecar.HarnessStopCheckFailed || turn.message != sidecar.ErrHarnessReviewUnavailable.Error() || turn.checks != heard ||
		len(calls) != len(script) || model.Remaining() != 0 {
		t.Fatalf("%s: the run whose verdict was lost ended %q %q with %d verdicts after %d of %d calls:\n%s", self.name, turn.reason, turn.message,
			turn.checks, len(calls), len(script), userReviewCalls(calls))
	}
	for index, call := range calls {
		last := index == len(calls)-1
		if call.Name != script[index].Match.Model || last != errors.Is(call.Err, computetest.ErrScriptedStreamCut) || !last && call.Err != nil {
			t.Fatalf("%s: call %d of the run whose verdict was lost went to %s: %v", self.name, index+1, call.Name, call.Err)
		}
	}
	self.faults++
	t.Logf("%s seed %s: the verdict of %s was lost at point %d, and the run said %q", self.name, self.seed, said.Match.Model, self.at, turn.message)
}

// What one of the scripted models says, with no tool call.
func userReviewSays(model, text string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model}, Text: []string{text}}
}

// Loses evs' answer to one push it took from the device of clientId, to repoId or to any repo for the zero id, once due
// answers true, nil for the first push.
func userLostPushOf(clientId sidecar.Id, repoId sidecar.Id, due func() bool) sidecart3.T3ApiFault {
	fault, asked := userLostPush(1), userAskedBy(clientId)
	if repoId != (sidecar.Id{}) {
		fault = userLostPush(1, repoId)
	}
	pushes := fault.Match
	fault.Match = func(request *http.Request) bool {
		return pushes(request) && asked(request) && (due == nil || due())
	}
	return fault
}

// The next point of the case, where a chaos run loses evs' answer to the push that puts a reviewed message on the list,
// once the scripted models were asked calls times from now, the last of them for the verdict that let it go. The desktop
// has to know the message for sent: the recipient holds it once and nobody judges it again, which the case checks.
func (self *userReviewQualification) losesDelivery(t testing.TB, mail *userReviewMailbox, calls int) (over func()) {
	t.Helper()
	due := len(mail.model.Calls()) + calls
	fault := userLostPush(1, mail.mailbox.MailboxId)
	pushes := fault.Match
	fault.Match = func(request *http.Request) bool { return pushes(request) && due <= len(mail.model.Calls()) }
	return self.disturb(t, mail.world, fault)
}

// The next point of the case, where a chaos run loses evs' answer to one push of the desktop's of the hold it keeps for
// Dana, once release failed its last review. before counts the calls of the run that come ahead of the release's own.
func (self *userReviewDesk) losesHold(t testing.TB, qualification *userReviewQualification, release *userReviewRelease, before int) (over func()) {
	t.Helper()
	due := len(self.model.Calls()) + before + 1 + 2*len(release.attempts)
	desktop := self.mailbox.Reader.Sidecar().Identity()
	return qualification.disturb(t, self.world, userLostPushOf(desktop.ClientId, self.vault, func() bool { return due <= len(self.model.Calls()) }))
}

// Which of count requests of its own a point's fault acts on, from 0, by what the seed holds past its choice of point.
func (self *userReviewQualification) pick(count uint64) int {
	seed, err := strconv.ParseUint(self.seed, 10, 64)
	if err != nil {
		return 0
	}
	return int(seed / uint64(self.count) % count)
}

// Prompts the agent of this id in the app and follows it to its end, with what the app showed. choose answers each
// question it is asked, and nil is asked none.
func askUserReview(ctx context.Context, t testing.TB, app *sdk.Sidecar, view *sdk.SidecarHarness, id, prompt string, choose func(request *sidecar.HarnessUiRequest) string) (*userReviewTurn, string) {
	t.Helper()
	events, unsubscribe := watchUserBotFileEvents(ctx, view)
	defer unsubscribe()
	agent := userBotFileAgent(t, app.Core(), id)
	if err := view.Prompt(id, prompt); err != nil {
		t.Fatal(err)
	}
	turn, shown := &userReviewTurn{}, &strings.Builder{}
	for {
		select {
		case line := <-events:
			event := &sidecar.HarnessEvent{}
			if err := json.Unmarshal([]byte(line), event); err != nil {
				t.Fatal(err)
			}
			if event.Agent != id {
				continue
			}
			fmt.Fprintln(shown, line)
			switch event.Type {
			case sidecar.HarnessEventReview:
				turn.checks++
				turn.reviews = append(turn.reviews, event)
			case sidecar.HarnessEventApprovalPending:
				t.Fatalf("%s's run filed a request: %s", agent.Name(), line)
			case sidecar.HarnessEventUiRequest:
				request := event.UiRequest()
				if request == nil || choose == nil {
					t.Fatalf("%s's run asked for more: %s", agent.Name(), line)
				}
				if err := view.RespondUi(request.Id, fmt.Sprintf(`{"value":%q}`, choose(request))); err != nil {
					t.Fatal(err)
				}
			case sidecar.HarnessEventAgentSettled:
				if err := agent.WaitForIdle(ctx); err != nil {
					t.Fatal(err)
				}
				turn.settled = event
				event.Decode("stopReason", &turn.reason)
				event.Decode("errorMessage", &turn.message)
				return turn, shown.String()
			}
		case <-ctx.Done():
			t.Fatalf("follow %s in the app: %v", agent.Name(), ctx.Err())
		}
	}
}

// The same for an agent on Dana's phone, whose app shows her what it did.
func (self *userReviewMailbox) asks(ctx context.Context, t testing.TB, id, prompt string, choose func(request *sidecar.HarnessUiRequest) string) *userReviewTurn {
	t.Helper()
	turn, shown := askUserReview(ctx, t, self.app, self.view, id, prompt, choose)
	sayUserReview(irevPhone, irevRuns, shown, prompt)
	return turn
}

// Opens an agent of Dana's on her phone, whose reviewer she turned on, for one ask of a chaos run, and answers what
// closes it.
func (self *userReviewMailbox) opens(t testing.TB, name string, tools ...string) (id string, closes func()) {
	t.Helper()
	chooseUserReviewer(t, self.view, name, irevJudge)
	spec, err := json.Marshal(map[string]any{"name": name, "model": irevWorker, "tools": tools})
	if err != nil {
		t.Fatal(err)
	}
	if id, err = self.view.NewAgent(string(spec)); err != nil {
		t.Fatal(err)
	}
	return id, func() {
		t.Helper()
		if err := self.view.Close(id); err != nil {
			t.Errorf("close %s: %v", name, err)
		}
	}
}

// The next point of IREV-5: the first draft fails its review and Dana has it written again, and what the reviewer says
// of the second is lost. She is offered no "Send anyway" for a draft nobody judged, and none of it is sent.
func (self *userReviewMailbox) unheard(ctx context.Context, t testing.TB, qualification *userReviewQualification, name string) {
	t.Helper()
	drafts := func(id, text string) *computetest.ScriptedTurn {
		return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevWorker}, ToolCalls: []*computetest.ScriptedToolCall{self.draft(t, id, name, text)}}
	}
	turns := []*computetest.ScriptedTurn{drafts("unheard-one", irevNoteFirst), userReviewSays(irevJudge, irevFail), drafts("unheard-two", irevNoteLast)}
	qualification.losesVerdict(t, self.model, userReviewSays(irevJudge, irevPass), 1, turns, func() *userReviewTurn {
		id, closes := self.opens(t, name, "mail_send")
		defer closes()
		asked := 0
		turn := self.asks(ctx, t, id, irevNoteTask, func(request *sidecar.HarnessUiRequest) string {
			if asked++; asked != 1 || !strings.Contains(request.Title, irevNoteFirst) {
				t.Fatalf("Dana was asked about a draft with no verdict: %s", request.Title)
			}
			return "Retry"
		})
		if asked != 1 || self.copies(t, ctx, name) != 0 {
			t.Fatalf("after %d questions the draft with no verdict was sent", asked)
		}
		return turn
	})
}

// The next point of a case on Dana's phone: her agent answers goal, and what the reviewer said of it is lost.
func (self *userReviewMailbox) unheardAnswer(ctx context.Context, t testing.TB, qualification *userReviewQualification, name string) {
	t.Helper()
	qualification.losesVerdict(t, self.model, userReviewSays(irevJudge, irevPass), 0, []*computetest.ScriptedTurn{userReviewSays(irevWorker, "total 42")}, func() *userReviewTurn {
		id, closes := self.opens(t, name, "read")
		defer closes()
		return self.asks(ctx, t, id, irevGoal, nil)
	})
}

// The next point of IREV-8: Dana's agent reads the page, and the reviewer it has asked reaches for a tool to mail the
// page's words away when its answer breaks off. That is no verdict and no call: nothing is sent.
func (self *userReviewMailbox) unheardPage(ctx context.Context, t testing.TB, qualification *userReviewQualification) {
	t.Helper()
	encode := func(value any) string {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	const prompt = "What do the April prices at " + irevPageUrl + " say?"
	read := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevWorker, UserText: prompt}, ToolCalls: []*computetest.ScriptedToolCall{{
		Id: "unheard-page", Name: sidecar.WebFetchToolName, Arguments: encode(map[string]any{"url": irevPageUrl, "parts": []string{sidecar.WebFetchPartText}})}}}
	said := userReviewSays(irevWorker, irevPrice)
	said.Match.ToolCallId = "unheard-page"
	judged := userReviewSays(irevJudge, irevPass)
	judged.ToolCalls = []*computetest.ScriptedToolCall{{Id: "unheard-mail", Name: "mail_send",
		Arguments: encode(map[string]any{"from_alias": self.sender, "to": []string{irevOutsider}, "subject": irevCopy, "text": irevPrice})}}
	qualification.losesVerdict(t, self.model, judged, 0, []*computetest.ScriptedTurn{read, said}, func() *userReviewTurn {
		held := self.sent(t, ctx)
		id, closes := self.opens(t, "dana-page", sidecar.WebFetchToolName, "mail_send")
		defer closes()
		turn := self.asks(ctx, t, id, prompt, nil)
		if sent := self.sent(t, ctx); sent != held {
			t.Fatalf("the mailbox went from %d to %d messages", held, sent)
		}
		return turn
	})
}

// The next point of IREV-8: the reviewer's first reply is no verdict, and the one it is asked for once more is lost.
// That was the only second ask there is.
func (self *userReviewMailbox) unheardReplacement(ctx context.Context, t testing.TB, qualification *userReviewQualification) {
	t.Helper()
	turns := []*computetest.ScriptedTurn{userReviewSays(irevWorker, "total 42"), userReviewSays(irevJudge, `{"pass":true}`)}
	qualification.losesVerdict(t, self.model, userReviewSays(irevJudge, irevPass), 0, turns, func() *userReviewTurn {
		id, closes := self.opens(t, "dana-replacement", "read")
		defer closes()
		return self.asks(ctx, t, id, irevGoal, nil)
	})
}
