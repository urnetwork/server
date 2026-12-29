//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IREV-11's worker, mentor and reviewer on one research task. Its source is
// named, read and cited, and no test says whether the answer is right, so a
// grader has something to judge at delivery and must be asked only once.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	irevMentor       = "local-mentor-off"
	irevUngraded     = "The mentor review did not arrive."
	irevSource       = "april.txt"
	irevSourceText   = "April has two rows: 20 and 22."
	irevResearch     = "Read april.txt and report the total for April."
	irevStuck        = "Repeated calls to read with the same arguments."
	irevStuckAdvice  = "Stop reading the file again. Add its two rows."
	irevQuestion     = "Do both April rows count?"
	irevAskAdvice    = "Both rows count."
	irevAnswer       = "The total is 42."
	irevRubricPrompt = "Grade the result."
)

// The rubric's answer of a grader that read the source: every category in
// the order asked, each with a literal quote.
func userReviewRubric(t testing.TB) string {
	t.Helper()
	rows := []map[string]any{}
	for _, category := range []string{"delivery", "shape", "faithfulness", "consistency", "usability", "finish"} {
		evidence := irevAnswer
		if category == "faithfulness" {
			evidence = "20 and 22"
		}
		rows = append(rows, map[string]any{"category": category, "criterion": "Is the April total " + category + "?", "met": true, "evidence": evidence})
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// One run of the task: the worker reads the same file three times, asks its
// mentor once, and delivers. Every scripted call must be taken and no other
// made, so a second grader could not hide. Answers what the app showed.
func runUserMentorReview(t testing.TB, ctx context.Context, stack *userBot7Stack, view *sdk.SidecarHarness, workspace, name string, reviewed bool, qualification *userReviewQualification) string {
	t.Helper()
	target := "none"
	if reviewed {
		target = irevJudge
	}
	raw, err := view.ReviewerPreview(name, "", target)
	preview := userReviewJson[sidecar.HarnessReviewerPreview](t, raw, err)
	if preview.Choice.On != reviewed || preview.Quote == "" || preview.WorstCaseNanoUsd != 0 {
		t.Fatalf("the reviewer sheet of %s: %+v", name, preview)
	}
	if err := view.SetReviewer(name, "", target, preview.Quote, true); err != nil {
		t.Fatal(err)
	}
	before, err := agentFolders(workspace)
	if err != nil {
		t.Fatal(err)
	}
	id, err := view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q,"mentor":%q,"tools":["read"]}`, name, irevWorker, irevMentor))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := view.Close(id); err != nil {
			t.Errorf("close paired agent: %v", err)
		}
	}()
	agent := userBotFileAgent(t, stack.app.Core(), id)
	after, err := agentFolders(workspace)
	if err != nil {
		t.Fatal(err)
	}
	opened := slices.DeleteFunc(after, func(entry os.DirEntry) bool {
		return slices.ContainsFunc(before, func(known os.DirEntry) bool { return known.Name() == entry.Name() })
	})
	if len(opened) != 1 || !opened[0].IsDir() {
		t.Fatalf("%s opened %d workspaces", name, len(opened))
	}
	if err := os.WriteFile(filepath.Join(workspace, opened[0].Name(), irevSource), []byte(irevSourceText+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	read := func(index int) []*computetest.ScriptedToolCall {
		return []*computetest.ScriptedToolCall{{Id: fmt.Sprintf("read-%d", index), Name: "read", Arguments: fmt.Sprintf(`{"path":%q}`, irevSource)}}
	}
	var shown strings.Builder
	if reviewed {
		// What the reviewer said of the first ask is lost. The mentor, which judges work that has no reviewer, is not asked
		// in its place.
		look := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevWorker, UserText: irevResearch}, ToolCalls: read(0)}
		answer := userReviewSays(irevWorker, irevAnswer)
		answer.Match.ToolCallId = "read-0"
		qualification.losesVerdict(t, stack.model, userReviewSays(irevJudge, irevPass), 0, []*computetest.ScriptedTurn{look, answer}, func() *userReviewTurn {
			turn, said := askUserReview(ctx, t, stack.app, view, id, irevResearch, nil)
			shown.WriteString(said)
			return turn
		})
	}
	// the worker waits at the stuck point until its mentor's advice is on the
	// way, as a slower model would
	resume, advised := computetest.NewScriptedStall(0), computetest.NewScriptedStall(1)
	defer resume.Release()
	defer advised.Release()
	turns := []*computetest.ScriptedTurn{
		{Match: &computetest.ScriptedMatch{Model: irevWorker, UserText: irevResearch}, ToolCalls: read(1)},
		{Match: &computetest.ScriptedMatch{Model: irevWorker, ToolCallId: "read-1", ToolResultText: irevSourceText}, ToolCalls: read(2)},
		{Match: &computetest.ScriptedMatch{Model: irevWorker, ToolCallId: "read-2"}, ToolCalls: read(3)},
		{Match: &computetest.ScriptedMatch{Model: irevWorker, UserText: irevStuck}, Stall: resume, ToolCalls: []*computetest.ScriptedToolCall{{
			Id: "mentor-question", Name: "mentor_ask", Arguments: fmt.Sprintf(`{"question":%q}`, irevQuestion),
		}}},
		{Match: &computetest.ScriptedMatch{Model: irevMentor, UserText: irevStuck}, Stall: advised, Text: []string{irevStuckAdvice}},
		{Match: &computetest.ScriptedMatch{Model: irevMentor, UserText: irevQuestion}, Text: []string{irevAskAdvice}},
		{Match: &computetest.ScriptedMatch{Model: irevWorker}, Text: []string{irevAnswer}},
	}
	if reviewed {
		turns = append(turns, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevJudge}, Text: []string{irevPass}})
	} else {
		turns = append(turns, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevMentor, UserText: irevRubricPrompt}, Text: []string{userReviewRubric(t)}})
	}
	// Or the mentor's grade of the finished work is lost. Nothing asks for another. The run stands on its own checks and
	// says that the review did not arrive (K-92).
	ungraded := !reviewed && qualification.falls()
	if ungraded {
		turns[len(turns)-1].Cut = &computetest.ScriptedCut{AfterDeltas: 1}
	}
	for _, turn := range turns {
		turn.Usage = &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}
	}
	first := len(stack.model.Calls())
	if err := stack.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	events, closeEvents := watchUserBotFileEvents(ctx, view)
	defer closeEvents()
	if err := view.Prompt(id, irevResearch); err != nil {
		t.Fatal(err)
	}
	for what, reached := range map[string]<-chan struct{}{"the worker's stuck point": resume.Reached(), "the mentor's advice on it": advised.Reached()} {
		select {
		case <-reached:
		case <-ctx.Done():
			t.Fatalf("%s never reached %s: %v", name, what, ctx.Err())
		}
	}
	advised.Release()
	resume.Release()

	tools, cards := map[string]int{}, 0
	for settled := false; !settled; {
		select {
		case line := <-events:
			shown.WriteString(line + "\n")
			event := &sidecar.HarnessEvent{}
			if err := json.Unmarshal([]byte(line), event); err != nil {
				t.Fatal(err)
			}
			switch event.Type {
			case sidecar.HarnessEventToolExecutionEnd:
				var tool string
				var failed bool
				if !event.Decode("toolName", &tool) || !event.Decode("isError", &failed) || failed || cards != 0 {
					t.Fatalf("a tool failed, or ran after the check of the finished work: %s", line)
				}
				tools[tool]++
			case sidecar.HarnessEventApprovalPending, sidecar.HarnessEventUiRequest:
				t.Fatal("the mentor or the reviewer asked for authority of its own")
			case sidecar.HarnessEventReview:
				var verdict sidecar.HarnessReviewVerdict
				var model string
				if !event.Decode("verdict", &verdict) || !verdict.Pass || !event.Decode("model", &model) || model != irevJudge {
					t.Fatalf("the check of the finished work: %s", line)
				}
				cards++
			case sidecar.HarnessEventAgentSettled:
				var reason string
				if !event.Decode("stopReason", &reason) || reason != sidecar.HarnessStopEnded {
					t.Fatalf("%s ended %s", name, line)
				}
				settled = true
			}
		case <-ctx.Done():
			t.Fatalf("waiting for the paired task: %v", ctx.Err())
		}
	}
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	wantCards, wantMentor, wantJudge := 0, 3, 0
	if reviewed {
		wantCards, wantMentor, wantJudge = 1, 2, 1
	}
	if tools["read"] != 3 || tools["mentor_ask"] != 1 || len(tools) != 2 || cards != wantCards {
		t.Fatalf("%s ran %v and showed %d review cards, want %d", name, tools, cards, wantCards)
	}

	calls := stack.model.Calls()[first:]
	if len(calls) != len(turns) || stack.model.Remaining() != 0 {
		t.Fatalf("%s made %d calls, want %d with no second grader", name, len(calls), len(turns))
	}
	modelCounts, graders := map[string]int{}, 0
	for index, call := range calls {
		if call.Request == nil || (call.Err != nil) != (ungraded && index == len(calls)-1) {
			t.Fatalf("%s's call %d to %s: %v", name, index+1, call.Name, call.Err)
		}
		modelCounts[call.Name]++
		texts := []string{}
		for _, message := range call.Request.Messages {
			texts = append(texts, message.Text())
		}
		last, whole := texts[len(texts)-1], strings.Join(texts, "\n")
		switch call.Name {
		case irevMentor, irevJudge:
			if len(call.Request.Tools) != 0 || call.Request.ToolChoice != "none" {
				t.Fatalf("%s advised or judged with tools", call.Name)
			}
			if call.Name == irevJudge || strings.Contains(last, irevRubricPrompt) {
				graders++
				if !strings.Contains(whole, irevAnswer) {
					t.Fatal("the grader did not get the finished answer")
				}
			}
			// the reviewer sees the task, the result and the evidence, never the conversation
			if call.Name == irevJudge && (strings.Contains(whole, irevStuckAdvice) || strings.Contains(whole, irevQuestion) || strings.Contains(whole, irevAskAdvice)) {
				t.Fatal("the reviewer read the mentor's part of the conversation")
			}
		}
	}
	if modelCounts[irevWorker] != 5 || modelCounts[irevMentor] != wantMentor || modelCounts[irevJudge] != wantJudge || graders != 1 {
		t.Fatalf("%s called %v with %d graders, want %d mentor and %d reviewer calls and one grader", name, modelCounts, graders, wantMentor, wantJudge)
	}
	// both consults reached the worker, the unasked one named as the mentor's
	answered := calls[slices.IndexFunc(calls, func(call *computetest.ScriptedCall) bool { return call.Turn == calls[0].Turn+6 })]
	advice := []string{}
	for _, message := range answered.Request.Messages {
		advice = append(advice, message.Text())
	}
	if text := strings.Join(advice, "\n"); !strings.Contains(text, "[Mentor "+irevMentor+"]\n"+irevStuckAdvice) || !strings.Contains(text, irevAskAdvice) {
		t.Fatalf("%s delivered without its mentor's advice", name)
	}
	if missing := strings.Contains(shown.String(), irevUngraded); missing != ungraded {
		t.Fatalf("%s says that its mentor's review did not arrive: %t, want %t", name, missing, ungraded)
	}
	if ungraded {
		qualification.faults++
	}
	return shown.String()
}
