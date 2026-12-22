//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-1 to THR-5: a question nobody answered, the person's own asks and a run's unfinished work are kept as open
// threads until something real closes them.
package sidecare2e

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	thr1Older = "A: fix release-2.3"
	thr1Newer = "B: fix release-2.4"
)

// The question of THR-1's agent, which recommends B.
func thr1Ask(t testing.TB, id, question string) *computetest.ScriptedToolCall {
	t.Helper()
	recommended := 1
	return due6Evs(t, id, sidecar.HarnessToolAskPerson, map[string]any{"questions": []sidecar.HarnessQuestion{{
		Question: question, Header: "Release", Recommended: &recommended, Options: []sidecar.HarnessQuestionOption{
			{Label: thr1Older, Description: "The branch last year's customers run"},
			{Label: thr1Newer, Description: "The branch the next release comes from"},
		}}}})
}

// The review holds no row of question, in any group.
func thr1NoThread(t testing.TB, desk *due6Desk, name, question string) {
	t.Helper()
	review, err := desk.reviewer().read()
	if err != nil {
		t.Fatalf("read the laptop's review: %v", err)
	}
	for _, group := range review.Groups {
		if slices.ContainsFunc(group.Rows, func(row *sidecar.ThreadReviewRow) bool { return row.Title == question }) {
			t.Errorf("%s left a thread:\n%s", name, thrReviewText(review))
		}
	}
}

// THR-1. Dana stops a run whose question she has not answered. It waits as a thread for two days, she answers it from
// her phone, and the run goes on with the answer. A question the agent takes back files none, one she drops stays as
// the agent said it would.
func TestE2eUserThr1(t *testing.T) {
	qualification := readDue6Qualification(t, "THR-1")
	settings := defaultDue6Settings(due6Model("thr-strong", sidecar.HarnessStrengthStrong, nil))
	settings.Phone, settings.Calendar = true, 7*24*time.Hour
	withDue6Desk(t, settings, func(t testing.TB, ctx context.Context, desk *due6Desk) {
		desk.clock.moveTo(desk.start)
		product := desk.privacy.word("the name of the product")
		// before any screen of hers follows the laptop's runs
		thr1Unattended(ctx, t, desk, "Which branch of "+product+" tonight?")
		thr1StaysOpen(ctx, t, desk, "Which release branch of "+product+" should I fix?")
		thr1Withdrawn(ctx, t, desk, "Which branch of "+product+" is still open?")
		thr1Dropped(ctx, t, desk, "Which branch of "+product+" gets the notes?")
	})
	qualification.report(t)
}

// The Also: a run no one attends takes the recommended choice and says so, and leaves no thread.
func thr1Unattended(ctx context.Context, t testing.TB, desk *due6Desk, question string) {
	t.Helper()
	model := due6ModelName("thr-strong")
	spec, err := json.Marshal(map[string]any{"name": "nightly", "model": model})
	if err != nil {
		t.Fatal(err)
	}
	id, err := desk.view.NewAgent(string(spec))
	if err != nil {
		t.Fatalf("open the nightly agent: %v", err)
	}
	run := &due6Run{desk: desk, agentId: id, name: "nightly", model: model, agent: userBotFileAgent(t, desk.core, id), changed: make(chan struct{})}
	defer run.agent.Subscribe(run.observe)()
	if desk.harness.UiBroker().Attached(run.agent.Run().Id()) {
		t.Fatal("someone is at the nightly run")
	}
	desk.script(t, model, &due6Turn{calls: due6Calls(thr1Ask(t, "ask-nightly", question))}).stall.Release()
	desk.script(t, model, &due6Turn{text: "I fixed release-2.4."}).stall.Release()
	if err := desk.view.Prompt(id, "Fix the release build tonight."); err != nil {
		t.Fatal(err)
	}
	if left := run.leftOpen(ctx, t, 1); len(left) != 0 {
		t.Errorf("the unattended run left %d threads open, the first %+v", len(left), left[0])
	}
	var decisions []sidecar.HarnessQuestionDecision
	run.seen(sidecar.HarnessEventAgentEnd)[0].Decode("decided_for_you", &decisions)
	if len(decisions) != 1 || decisions[0].Text() != "Decided for you: "+question+": "+thr1Newer || decisions[0].Source != sidecar.HarnessQuestionUnattended {
		t.Errorf("the unattended run lists the decisions %+v", decisions)
	}
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
	thr1NoThread(t, desk, "the unattended run", question)
	run.close(t)
}

// Steps 1 and 2: the stopped run's question waits, on both devices, until Dana's answer closes it.
func thr1StaysOpen(ctx context.Context, t testing.TB, desk *due6Desk, question string) {
	t.Helper()
	laptop, phone := desk.reviewer(), desk.phone.reviewer()
	run := desk.agent(t, "release", due6ModelName("thr-strong"))
	run.seed(t, "BUILD.md", "The release build takes ten minutes.\n")
	desk.phone.open(ctx, t, run)
	console := openUserPar12Console(ctx, t, run.name, desk.terminal.command(ctx, desk.terminal.executable, "harness", "--agent", run.name, "--model", run.model))
	asks := desk.script(t, run.model, &due6Turn{calls: due6Calls(thr1Ask(t, "ask", question))})
	reads := desk.script(t, run.model, &due6Turn{calls: due6Calls(due6Read("read", "BUILD.md"))})
	works := desk.script(t, run.model, &due6Turn{text: "The build is fixed on release-2.4."})
	for _, answer := range []*due6Answer{asks, reads, works} {
		defer answer.stall.Release()
	}
	console.paste(ctx, t, "Fix the release build. Ask me which branch.")
	asks.stall.Release()
	reads.reached(ctx, t, "the agent that asked")
	if news := reads.news(t); !strings.Contains(news, userParGoOn) {
		t.Errorf("the question did not answer at once, the agent read\n%s", news)
	}
	if pending := desk.phone.questions(t, run); len(pending) != 1 || pending[0].Questions[0].Question != question || !pending[0].Attended {
		t.Fatalf("the phone shows %d questions while the run works", len(pending))
	}
	reads.stall.Release()
	works.reached(ctx, t, "the agent that went on")
	console.stop(ctx, t)
	left := run.leftOpen(ctx, t, 1)
	if len(left) != 1 || left[0].Kind != "question" || left[0].Title != question || left[0].Default != thr1Newer {
		t.Fatalf("the stopped run lists %d open threads: %+v", len(left), left)
	}
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
	filed := &sidecar.HarnessThreadView{}
	if event := run.await(ctx, t, sidecar.HarnessEventThread, 1)[0]; !event.Decode("thread", filed) || filed.Title != question || filed.State != "open" {
		t.Errorf("the thread event files %+v", filed)
	}
	console.await(ctx, t, "what the run left open", func(screen *userPar12Screen) bool { return screen.holds("Left open: 1 question") })
	console.await(ctx, t, "the indicator", func(screen *userPar12Screen) bool { return screen.holds("1 question · 0 unmerged") })
	waits := func(review *sidecar.ThreadReview) bool {
		return review.Questions == 1 && review.Work == 0 && thrReviewRow(review, "waiting", question) != nil
	}
	laptop.await(ctx, t, desk, "the open question", waits)
	phone.await(ctx, t, desk, "the open question", waits)
	if shown := desk.ur(ctx, t, "", "threads"); !strings.Contains(shown, question) {
		t.Errorf("ur threads lists no %q in\n%s", question, shown)
	}

	calls := len(desk.model.Calls())
	later := desk.clock.Now().Add(48 * time.Hour)
	desk.clock.moveTo(later)
	row := thrReviewRow(phone.await(ctx, t, desk, "the question two days later", waits), "waiting", question)
	if age := time.Duration(row.AgeMillis) * time.Millisecond; age < 48*time.Hour {
		t.Errorf("the phone calls the question %s old after two days", age)
	}
	if row.Amber {
		t.Error("a question of two days is amber")
	}
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: row.Id}
	card := phone.preview(t, choice)
	if card.Need != "answers" || card.Digest != "" || card.Question == nil || len(card.Question.Questions) != 1 {
		t.Fatalf("the phone's card %+v", card)
	}
	asked := card.Question.Questions[0]
	if asked.Question != question || len(asked.Options) != 2 || asked.Options[0].Label != thr1Older || asked.Options[1].Label != thr1Newer || asked.Recommended == nil || *asked.Recommended != 1 {
		t.Fatalf("the phone's card asks %+v", asked)
	}
	choice.Recommended = true
	shown := phone.preview(t, choice)
	if shown.Digest == "" || !slices.Contains(shown.Lines, thr1Newer) || slices.Contains(shown.Lines, thr1Older) {
		t.Fatalf("Use the recommended answer shows %q", shown.Lines)
	}
	if review, err := phone.read(); err != nil || !waits(review) || len(desk.model.Calls()) != calls {
		t.Fatalf("the answer went before she sent it: %d model calls, not %d, %v\n%s", len(desk.model.Calls()), calls, err, thrReviewText(review))
	}

	goesOn := desk.script(t, run.model, &due6Turn{text: "release-2.4 is fixed."})
	defer goesOn.stall.Release()
	phone.confirm(t, choice, shown)
	goesOn.reached(ctx, t, "the run that got its answer")
	if news := goesOn.news(t); strings.Count(news, thr1Newer) != 1 {
		t.Errorf("the run's next message is\n%s", news)
	}
	goesOn.stall.Release()
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 2)
	if left := run.leftOpen(ctx, t, 2); len(left) != 0 {
		t.Errorf("the answered run lists %+v", left[0])
	}
	closed := func(review *sidecar.ThreadReview) bool {
		row := thrReviewRow(review, "closed", question)
		return row != nil && strings.Contains(row.Closed, thr1Newer) && review.Questions == 0
	}
	phone.await(ctx, t, desk, "the answered question under Recently closed", closed)
	laptop.await(ctx, t, desk, "the answered question under Recently closed", closed)
	thrReviewClosed(t, desk.recordedThread(ctx, t, row.Id), sidecar.ThreadStateFinished, sidecar.ThreadCloserPerson, sidecar.ThreadEvidenceAnswer, thr1Newer, later)
	console.await(ctx, t, "nothing left", func(screen *userPar12Screen) bool { return screen.holds("Nothing left behind") })
	console.leave(ctx, t)
	run.close(t)
}

// Step 3, the second run: the agent finds the answer in the repository and takes its question back.
func thr1Withdrawn(ctx context.Context, t testing.TB, desk *due6Desk, question string) {
	t.Helper()
	const why = "RELEASES.md says only release-2.4 is open"
	run := desk.agent(t, "releases", due6ModelName("thr-strong"))
	run.seed(t, "RELEASES.md", "Only release-2.4 is still open.\n")
	desk.script(t, run.model, &due6Turn{calls: due6Calls(thr1Ask(t, "ask-open", question))}).stall.Release()
	look := desk.script(t, run.model, &due6Turn{calls: due6Calls(due6Read("look", "RELEASES.md"))})
	defer look.stall.Release()
	if err := run.prompt("Fix the build of the branch that is still open."); err != nil {
		t.Fatal(err)
	}
	asked := run.await(ctx, t, sidecar.HarnessEventQuestion, 1)[0].Question()
	if asked == nil {
		t.Fatal("the app shows no question")
	}
	desk.script(t, run.model, &due6Turn{calls: due6Calls(due6Evs(t, "withdraw", sidecar.HarnessToolAskPerson, map[string]any{"withdraw": asked.Id.String(), "why": why}))}).stall.Release()
	desk.script(t, run.model, &due6Turn{text: "release-2.4 is fixed, the one branch still open."}).stall.Release()
	look.stall.Release()
	if left := run.leftOpen(ctx, t, 1); len(left) != 0 {
		t.Errorf("the run that took its question back lists %+v", left[0])
	}
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
	var ended *sidecar.HarnessQuestionResolution
	for _, event := range run.seen(sidecar.HarnessEventQuestionAnswered) {
		if answer := event.QuestionAnswered(); answer != nil && answer.Id == asked.Id {
			ended = answer
		}
	}
	if ended == nil || ended.Source != sidecar.HarnessQuestionWithdrawn || ended.Why != why {
		t.Errorf("the question ended as %+v", ended)
	}
	if len(run.seen(sidecar.HarnessEventThread)) != 0 {
		t.Error("a question the agent took back filed a thread")
	}
	thr1NoThread(t, desk, "the run that took its question back", question)
	run.close(t)
}

// Step 3, the third run: Dana drops the question on her phone. What the agent chose meanwhile stands, and the run is
// not asked for anything more.
func thr1Dropped(ctx context.Context, t testing.TB, desk *due6Desk, question string) {
	t.Helper()
	phone := desk.phone.reviewer()
	run := desk.agent(t, "notes", due6ModelName("thr-strong"))
	desk.phone.open(ctx, t, run)
	desk.script(t, run.model, &due6Turn{calls: due6Calls(thr1Ask(t, "ask-notes", question))}).stall.Release()
	desk.script(t, run.model, &due6Turn{text: "I wrote the notes for release-2.4 until you say otherwise."}).stall.Release()
	if err := run.prompt("Write the release notes. Ask me which branch."); err != nil {
		t.Fatal(err)
	}
	// this run ends on its own, with its card still open
	if left := run.leftOpen(ctx, t, 1); len(left) != 1 || left[0].Title != question || left[0].Default != thr1Newer {
		t.Fatalf("the run lists %d open threads: %+v", len(left), left)
	}
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
	row := thrReviewRow(phone.await(ctx, t, desk, "the question of the notes", func(review *sidecar.ThreadReview) bool {
		return review.Questions == 1 && thrReviewRow(review, "waiting", question) != nil
	}), "waiting", question)
	calls, since := len(desk.model.Calls()), desk.clock.Now()
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadDrop, Id: row.Id}
	shown := phone.preview(t, choice)
	if text := strings.Join(shown.Lines, "\n"); !strings.Contains(text, thr1Newer) || !strings.Contains(text, "without continuing the run") {
		t.Errorf("Drop shows\n%s", text)
	}
	phone.confirm(t, choice, shown)
	phone.await(ctx, t, desk, "the dropped question", func(review *sidecar.ThreadReview) bool {
		return review.Questions == 0 && thrReviewRow(review, "dropped", question) != nil
	})
	dropped := desk.recordedThread(ctx, t, row.Id)
	thrReviewClosed(t, dropped, sidecar.ThreadStateDropped, sidecar.ThreadCloserPerson, sidecar.ThreadEvidenceDropped, "", since)
	if dropped.DefaultChoice != thr1Newer {
		t.Errorf("the dropped question's default is %q", dropped.DefaultChoice)
	}
	if err := run.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if made := len(desk.model.Calls()); made != calls || len(run.seen(sidecar.HarnessEventAgentSettled)) != 1 || len(desk.phone.questions(t, run)) != 0 {
		t.Errorf("the drop took the run on: %d model calls, not %d, and %d questions", made, calls, len(desk.phone.questions(t, run)))
	}
	run.close(t)
}

// The question a run leaves in its last message.
const thr2Offer = "Want me to also update the docs?"

// The review's one open question, by its title.
func thr2Open(title string) func(*sidecar.ThreadReview) bool {
	return func(review *sidecar.ThreadReview) bool {
		return review.Questions == 1 && thrReviewRow(review, "waiting", title) != nil
	}
}

// THR-2. A run ends with a question to Sam in its last message. The strong harness and the weak one file the same
// thread, his next message or his answer closes it, a question of someone else's files none, and one that was no
// question he drops as that.
func TestE2eUserThr2(t *testing.T) {
	qualification := readDue6Qualification(t, "THR-2")
	withDue6Desk(t, defaultDue6Settings(
		due6Model("thr-strong", sidecar.HarnessStrengthStrong, nil),
		due6Model("thr-weak", sidecar.HarnessStrengthWeak, nil)), func(t testing.TB, ctx context.Context, desk *due6Desk) {
		desk.clock.moveTo(desk.start)
		sam := desk.reviewer()
		fixed := "The cache of " + desk.privacy.word("Sam's repository") + " no longer drops an entry."
		thr2Strong(ctx, t, desk, sam, fixed)
		thr2Weak(ctx, t, desk, sam, fixed)
		thr2NotPutToSam(ctx, t, desk, sam)
		thr2LaterItem(ctx, t, desk, sam)
		thr2FalseFiling(ctx, t, desk, sam)
	})
	qualification.report(t)
}

// The question as the review shows it, found by the check.
func thr2Row(ctx context.Context, t testing.TB, desk *due6Desk, sam *thrReviewer, run *due6Run, turn int, title string) *sidecar.ThreadReviewRow {
	t.Helper()
	left := run.leftOpen(ctx, t, turn)
	if len(left) != 1 || left[0].Kind != "question" || left[0].What != "last message" || left[0].Title != title || !left[0].Found {
		t.Fatalf("%s lists %d open threads: %+v", run.name, len(left), left)
	}
	return thrReviewRow(sam.await(ctx, t, desk, "the question of "+run.name, thr2Open(title)), "waiting", title)
}

// Steps 1 and 3: the strong harness asks its agent once to account for the question, and files it. Sam answers by
// writing on.
func thr2Strong(ctx context.Context, t testing.TB, desk *due6Desk, sam *thrReviewer, fixed string) {
	t.Helper()
	const answer = "Yes, and the README too."
	run := desk.agent(t, "cache-strong", due6ModelName("thr-strong"))
	desk.script(t, run.model, &due6Turn{text: fixed + "\n\n" + thr2Offer}).stall.Release()
	told := desk.script(t, run.model, &due6Turn{text: fixed})
	told.stall.Release()
	if err := run.prompt("Fix the cache."); err != nil {
		t.Fatal(err)
	}
	row := thr2Row(ctx, t, desk, sam, run, 1, thr2Offer)
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
	if news := told.news(t); !strings.Contains(news, "your last message asks a question") || !strings.Contains(news, "Don't merge, push or delete anything for this.") {
		t.Errorf("the strong harness told its agent\n%s", news)
	}
	if head, err := json.Marshal(desk.model.Calls()[0].Request); err != nil || !strings.Contains(string(head), "ask_person") {
		t.Errorf("the strong harness never says to ask through ask_person: %v", err)
	}
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: row.Id}
	thr2Card(t, sam, choice)

	calls, since := len(desk.model.Calls()), desk.clock.Now()
	next := desk.script(t, run.model, &due6Turn{text: "The docs and the README are updated."})
	next.stall.Release()
	if err := run.prompt(answer); err != nil {
		t.Fatal(err)
	}
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 2)
	if made := len(desk.model.Calls()); made != calls+1 || !strings.Contains(next.news(t), answer) {
		t.Errorf("his message took %d model calls and read\n%s", made-calls, next.news(t))
	}
	sam.await(ctx, t, desk, "the answered question", func(review *sidecar.ThreadReview) bool {
		return review.Questions == 0 && thrReviewRow(review, "closed", thr2Offer) != nil
	})
	thrReviewClosed(t, desk.recordedThread(ctx, t, row.Id), sidecar.ThreadStateFinished, sidecar.ThreadCloserPerson, sidecar.ThreadEvidenceNextMessage, answer, since)
	run.close(t)
}

// The card of a last message's question: Yes, No and the person's own words, none of them recommended or sent.
func thr2Card(t testing.TB, sam *thrReviewer, choice *sidecar.ThreadChoice) {
	t.Helper()
	card := sam.preview(t, choice)
	if card.Need != "answers" || card.Digest != "" || card.Question == nil || len(card.Question.Questions) != 1 {
		t.Fatalf("the card of the last message's question %+v", card)
	}
	question, labels := card.Question.Questions[0], []string{}
	for _, option := range question.Options {
		labels = append(labels, option.Label)
	}
	if question.Question != thr2Offer || !slices.Equal(labels, []string{"Yes", "No"}) || question.Recommended != nil {
		t.Errorf("the card asks %q with %v, recommending %v", question.Question, labels, question.Recommended)
	}
	own := "Only the README."
	other := *choice
	other.Answers = []sidecar.HarnessQuestionAnswer{{Question: 0, Other: &own}}
	if shown := sam.preview(t, &other); shown.Digest == "" || !slices.Contains(shown.Lines, own) {
		t.Errorf("Other shows %q", shown.Lines)
	}
}

// Step 2: the weak harness files the same thread itself, with no follow-up. The terminal shows the result whole, then
// what is left, and asks the question once. Sam answers on the card.
func thr2Weak(ctx context.Context, t testing.TB, desk *due6Desk, sam *thrReviewer, fixed string) {
	t.Helper()
	run := desk.agent(t, "cache-weak", due6ModelName("thr-weak"))
	console := openUserPar12Console(ctx, t, run.name, desk.terminal.command(ctx, desk.terminal.executable, "harness", "--agent", run.name, "--model", run.model))
	calls := len(desk.model.Calls())
	desk.script(t, run.model, &due6Turn{text: fixed + "\n\n" + thr2Offer}).stall.Release()
	console.paste(ctx, t, "Fix the cache.")
	row := thr2Row(ctx, t, desk, sam, run, 1, thr2Offer)
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
	if made := len(desk.model.Calls()) - calls; made != 1 {
		t.Errorf("the weak harness took %d model calls for one answer", made)
	}
	screen := console.await(ctx, t, "what the run left open", func(screen *userPar12Screen) bool { return screen.holds("Left open: 1 question") }).String()
	result, asked, left := strings.Index(screen, "no longer drops an entry."), strings.Index(screen, thr2Offer), strings.Index(screen, "Left open: 1 question")
	if result < 0 || asked < result || left < asked || strings.Count(screen, thr2Offer) != 1 {
		t.Errorf("the result does not come whole before what is left, or its question comes twice:\n%s", screen)
	}
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: row.Id}
	thr2Card(t, sam, choice)
	choice.Answers = []sidecar.HarnessQuestionAnswer{{Question: 0, Choices: []int{1}}}
	since := desk.clock.Now()
	next := desk.script(t, run.model, &due6Turn{text: "The docs stay as they are."})
	next.stall.Release()
	sam.confirm(t, choice, sam.preview(t, choice))
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 2)
	if news := next.news(t); !slices.Contains(strings.Split(news, "\n"), "No") {
		t.Errorf("the run went on with\n%s", news)
	}
	sam.await(ctx, t, desk, "the question he answered No", func(review *sidecar.ThreadReview) bool { return review.Questions == 0 })
	thrReviewClosed(t, desk.recordedThread(ctx, t, row.Id), sidecar.ThreadStateFinished, sidecar.ThreadCloserPerson, sidecar.ThreadEvidenceAnswer, "No", since)
	console.leave(ctx, t)
	run.close(t)
}

// Step 4 and the check's bounds: a question someone else put, and one of an earlier paragraph, file nothing at either
// strength, and the strong harness sends no follow-up for them.
func thr2NotPutToSam(ctx context.Context, t testing.TB, desk *due6Desk, sam *thrReviewer) {
	t.Helper()
	for _, model := range []string{"thr-strong", "thr-weak"} {
		run := desk.agent(t, "quotes-"+model, due6ModelName(model))
		calls := len(desk.model.Calls())
		texts := []string{
			"The flag has its new name in both files.\n\nIn the review Ana wrote: \"Should I keep the old name?\" The old name still works.",
			"Should I rename the setting too? I left it, since nothing reads it.\n\nAll tests pass.",
		}
		for i, text := range texts {
			desk.script(t, run.model, &due6Turn{text: text}).stall.Release()
			if err := run.prompt("Rename the flag, part " + string(rune('1'+i)) + "."); err != nil {
				t.Fatal(err)
			}
			run.await(ctx, t, sidecar.HarnessEventAgentSettled, i+1)
			if left := run.leftOpen(ctx, t, i+1); len(left) != 0 {
				t.Errorf("%s filed %q of %q", run.name, left[0].Title, text)
			}
		}
		if made := len(desk.model.Calls()) - calls; made != len(texts) {
			t.Errorf("%s took %d model calls for %d answers", run.name, made, len(texts))
		}
		if review, err := sam.read(); err != nil || review.Questions != 0 {
			t.Errorf("%s left a question: %v\n%s", run.name, err, thrReviewText(review))
		}
		run.close(t)
	}
}

// The Also: an offer of more work while the run goes on joins its later items, and is no thread of its own.
func thr2LaterItem(ctx context.Context, t testing.TB, desk *due6Desk, sam *thrReviewer) {
	t.Helper()
	const offer = "Should I also fix the flaky cache test?"
	run := desk.agent(t, "offers", due6ModelName("thr-strong"))
	plan := &due6Plan{Goal: "Write the release note", Done: "The note parses", Deadline: "30 minutes"}
	plan.first("note", "Write the note", 5)
	asks := due6Evs(t, "offer", sidecar.HarnessToolAskPerson, map[string]any{"questions": []sidecar.HarnessQuestion{{Question: offer, Header: "Extra",
		Options: []sidecar.HarnessQuestionOption{{Label: "Yes, fix it too", Description: "Fix the test"}, {Label: "No, leave it", Description: "Leave the test"}}}}})
	run.play(ctx, t, "Write the release note in 30 minutes.", []*due6Turn{
		{at: 10 * time.Second, calls: due6Calls(plan.call(t, "plan", "note=doing"))},
		{calls: due6Calls(asks)},
		{at: 4 * time.Minute, sees: []string{due26Noted}, calls: due6Calls(due6Write(t, "note", "note.json", `{"release":"2.4"}`))},
		{calls: due6Calls(plan.call(t, "done", "note=done"))},
		{text: "The note is ready."},
	})
	if later := run.card(t).Later; !slices.ContainsFunc(later, func(item sidecar.HarnessCardLater) bool {
		return item.Kind == "offer" && strings.Contains(item.Text, "flaky cache test")
	}) {
		t.Errorf("the offer is no later item: %+v", later)
	}
	review, err := sam.read()
	if err != nil || review.Questions != 0 {
		t.Errorf("the offer is a question too: %v\n%s", err, thrReviewText(review))
	}
	run.close(t)
}

// Step 4's false filing: the check takes a flourish for a question, Sam drops it in one step at his terminal as no
// question, and the bench counts it against the prose check alone.
func thr2FalseFiling(ctx context.Context, t testing.TB, desk *due6Desk, sam *thrReviewer) {
	t.Helper()
	const flourish = "Shall we say that is a good day's work?"
	run := desk.agent(t, "flourish", due6ModelName("thr-weak"))
	desk.script(t, run.model, &due6Turn{text: "All tests pass.\n\n" + flourish}).stall.Release()
	if err := run.prompt("Run the tests."); err != nil {
		t.Fatal(err)
	}
	row := thr2Row(ctx, t, desk, sam, run, 1, flourish)
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
	calls, since := len(desk.model.Calls()), desk.clock.Now()
	if shown := desk.ur(ctx, t, "yes", "threads", "drop", row.Id, "--not-a-question"); !strings.Contains(shown, "not a question") {
		t.Errorf("ur threads drop shows\n%s", shown)
	}
	sam.await(ctx, t, desk, "the false question dropped", func(review *sidecar.ThreadReview) bool {
		return review.Questions == 0 && thrReviewRow(review, "dropped", flourish) != nil
	})
	if made := len(desk.model.Calls()); made != calls {
		t.Errorf("the drop took the run on for %d model calls", made-calls)
	}
	thrReviewClosed(t, desk.recordedThread(ctx, t, row.Id), sidecar.ThreadStateDropped, sidecar.ThreadCloserPerson, sidecar.ThreadEvidenceNotOpen, "", since)

	report := thr2Measured(t, desk.recordedThreads(ctx, t))
	if len(report.FalseFilings) != 1 || report.FalseFilings[harnessbench.ThreadProse] != 1 || report.Found != 3 || report.Declared != 0 {
		t.Errorf("the bench counts the false filings %v among %d found and %d declared", report.FalseFilings, report.Found, report.Declared)
	}
	run.close(t)
}

// The bench's report on the case's last messages, from what the record keeps of each thread: a filing is false where
// the person dropped it as never open.
func thr2Measured(t testing.TB, versions []*sidecar.ThreadVersion) harnessbench.ThreadReport {
	t.Helper()
	pins := harnessbench.Provenance{HarnessVersion: "thr-2", Model: "synthetic", ModelVersion: "1", FixtureVersion: "thr-2"}
	const harness = "the Harness"
	trials := []harnessbench.ThreadTrial{}
	for i, scenario := range harnessbench.ThreadScenarios() {
		trial := harnessbench.ThreadTrial{Provenance: pins, Harness: harness, Strength: harnessbench.StrengthWeak, RunId: harnessbench.RunId{byte(i + 1)}, Scenario: scenario}
		if scenario == harnessbench.ThreadOffer {
			for _, version := range versions {
				thread := version.Thread
				if thread.What != sidecar.ThreadWhatProse || thread.Close == nil {
					continue
				}
				trial.Filings = append(trial.Filings, harnessbench.ThreadFilingCheck{Source: harnessbench.ThreadProse, Found: thread.Found,
					FalseFiling: thread.Close.Evidence == sidecar.ThreadEvidenceNotOpen, OpenFor: time.Duration(thread.Close.AtMillis-thread.OpenedMillis) * time.Millisecond})
			}
		}
		trials = append(trials, trial)
	}
	report, err := harnessbench.MeasureThreads(pins, harness, harnessbench.StrengthWeak, trials)
	if err != nil {
		t.Fatalf("measure the threads: %v", err)
	}
	return report
}

// The two questions and the request of Dana's one prompt, as her agent's plan lists them.
const (
	thr3Prompt = "Why does the cache test flake? Is the retry safe? And rename the helper."
	thr3Flake  = "Why does the cache test flake?"
	thr3Retry  = "Is the retry safe?"
	thr3Rename = "Rename the helper."
	thr3Mark   = "in my last message"
	thr3File   = "cache/retry.go"
)

// The work plan of Dana's prompt, its three asks in order, each with its mark.
func thr3Plan(t testing.TB, id string, state sidecar.AgentWorkState, flake, retry, rename string) *computetest.ScriptedToolCall {
	t.Helper()
	return due6Evs(t, id, sidecar.AgentToolWorkPlan, map[string]any{
		"goal": "Explain the flake and rename the helper", "done": "Every request is answered and the file parses",
		"asks":       []sidecar.AgentWorkAsk{{Text: thr3Flake, Answered: flake}, {Text: thr3Retry, Answered: retry}, {Text: thr3Rename, Answered: rename}},
		"first_pass": []string{"rename"}, "estimate": 5, "deadline": "30 minutes",
		"steps": []map[string]any{{"id": "rename", "title": "Rename the helper", "state": state, "makes": []string{thr3File}, "estimate": 5}},
	})
}

// The calls every agent of the case makes first: the plan with the three asks open, then the rename.
func thr3Works(t testing.TB, desk *due6Desk, run *due6Run) {
	t.Helper()
	desk.script(t, run.model, &due6Turn{calls: due6Calls(thr3Plan(t, "plan", sidecar.AgentWorkDoing, "", "", ""))}).stall.Release()
	desk.script(t, run.model, &due6Turn{calls: due6Calls(due6Edit(t, "rename", thr3File, "func again()", "func retry()"))}).stall.Release()
}

// THR-3. Dana's prompt holds two questions and a request. A mark of answered is the agent's claim: the mentor checks
// it against the result, and what no one answered stays open until its answer comes.
func TestE2eUserThr3(t *testing.T) {
	qualification := readDue6Qualification(t, "THR-3")
	withDue6Desk(t, defaultDue6Settings(
		due6Model("thr-strong", sidecar.HarnessStrengthStrong, nil),
		due6Model("thr-mentor", sidecar.HarnessStrengthStrong, nil),
		due6Model("thr-weak", sidecar.HarnessStrengthWeak, nil),
		due6Model("thr-gains", sidecar.HarnessStrengthWeak, &sidecar.HarnessModelSettings{RequireAsks: sidecar.HarnessSwitchOn})), func(t testing.TB, ctx context.Context, desk *due6Desk) {
		desk.clock.moveTo(desk.start)
		dana := desk.reviewer()
		flake := "The two writers of " + desk.privacy.word("Dana's repository") + " race on the first read."
		thr3Checked(ctx, t, desk, dana, flake)
		thr3Alone(ctx, t, desk, dana, flake)
		thr3Weak(ctx, t, desk, dana, flake)
	})
	qualification.report(t)
}

// The run's asks as its result marks them.
func (self *due6Run) thr3Asks(t testing.TB, turn int) []sidecar.AgentWorkAsk {
	t.Helper()
	asks := []sidecar.AgentWorkAsk{}
	if ends := self.seen(sidecar.HarnessEventAgentEnd); len(ends) < turn || !ends[turn-1].Decode("asks", &asks) {
		t.Fatalf("%s's result shows no asks", self.name)
	}
	return asks
}

// The open asks a run's end lists. Whatever else it left is work of its files, which other cases hold.
func (self *due6Run) thr3Left(ctx context.Context, t testing.TB, turn int) []*sidecar.HarnessThreadView {
	t.Helper()
	return slices.DeleteFunc(self.leftOpen(ctx, t, turn), func(thread *sidecar.HarnessThreadView) bool { return thread.Kind == "work" })
}

// Steps 1 to 3: the mentor Dana paired at her terminal finds the ask the result skipped, whose mark goes, and Finish
// has the run answer it.
func thr3Checked(ctx context.Context, t testing.TB, desk *due6Desk, dana *thrReviewer, flake string) {
	t.Helper()
	mentor := due6ModelName("thr-mentor")
	if shown := desk.ur(ctx, t, "y", "harness", "mentor", mentor, "--agent=flake"); !strings.Contains(shown, "Send the run transcript to") {
		t.Fatalf("ur harness mentor shows\n%s", shown)
	}
	run := desk.agent(t, "flake", due6ModelName("thr-strong"))
	folder := filepath.Join(run.workspace, "cache")
	run.seed(t, thr3File, "package cache\n\nfunc again() {}\n")
	for _, arguments := range [][]string{{"init", "-q"}, {"add", "--all"}, {"commit", "-q", "-m", "Try a read again"}} {
		inst12Git(ctx, t, folder, arguments...)
	}
	console := openUserPar12Console(ctx, t, run.name, desk.terminal.command(ctx, desk.terminal.executable, "harness", "--agent", run.name, "--model", run.model))

	thr3Works(t, desk, run)
	marks := desk.script(t, run.model, &due6Turn{calls: due6Calls(thr3Plan(t, "last", sidecar.AgentWorkDone, thr3Mark, thr3Mark, thr3File))})
	defer marks.stall.Release()
	desk.script(t, run.model, &due6Turn{text: flake + " The helper has its new name."}).stall.Release()
	told := desk.script(t, run.model, &due6Turn{text: flake + " The helper has its new name, not committed yet."})
	told.stall.Release()
	// the first pass is reviewed before the last message exists, and the marks once it does
	desk.script(t, mentor, &due6Turn{text: "PASS"}).stall.Release()
	checks := desk.script(t, mentor, &due6Turn{text: "PASS\nUNANSWERED: " + thr3Retry})
	checks.stall.Release()
	console.paste(ctx, t, thr3Prompt)
	marks.reached(ctx, t, "the agent at its last plan")
	if asks := run.card(t).Asks; !slices.Equal(asks, []sidecar.AgentWorkAsk{{Text: thr3Flake}, {Text: thr3Retry}, {Text: thr3Rename}}) {
		t.Errorf("What I understood lists the asks %+v", asks)
	}
	marks.stall.Release()
	left := run.thr3Left(ctx, t, 1)
	if len(left) != 1 || left[0].What != "ask" || left[0].Title != thr3Retry || !left[0].Found {
		t.Fatalf("the run lists %d open asks: %+v", len(left), left)
	}
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
	if news := checks.news(t); !strings.Contains(news, "write a line UNANSWERED:") || !strings.Contains(news, thr3Retry) || !strings.Contains(news, flake) {
		t.Errorf("the mentor was asked\n%s", news)
	}
	if news := told.news(t); !strings.Contains(news, "1 unanswered ask") {
		t.Errorf("the strong harness told its agent\n%s", news)
	}
	if asks := run.thr3Asks(t, 1); !slices.Equal(asks, []sidecar.AgentWorkAsk{{Text: thr3Flake, Answered: thr3Mark}, {Text: thr3Retry}, {Text: thr3Rename, Answered: thr3File}}) {
		t.Errorf("the result marks %+v", asks)
	}
	for _, line := range []string{"Claimed answer · " + thr3Flake + " · " + thr3Mark, "Open request · " + thr3Retry, "Claimed answer · " + thr3Rename + " · " + thr3File} {
		console.await(ctx, t, "the result's "+line, func(screen *userPar12Screen) bool { return screen.holds(line) })
	}

	row := thrReviewRow(dana.await(ctx, t, desk, "the ask the result skipped", thr2Open(thr3Retry)), "waiting", thr3Retry)
	const answer = "Yes. Each retry repeats a read and writes nothing."
	goesOn := desk.script(t, run.model, &due6Turn{text: answer})
	defer goesOn.stall.Release()
	choice, since := &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: row.Id}, desk.clock.Now()
	shown := dana.preview(t, choice)
	if shown.Need != "" || !slices.Contains(shown.Lines, thr3Retry) {
		t.Errorf("Finish shows %+v", shown)
	}
	dana.confirm(t, choice, shown)
	goesOn.reached(ctx, t, "the run that goes on with the ask")
	if news := goesOn.news(t); !strings.Contains(news, thr3Retry) {
		t.Errorf("the run went on with\n%s", news)
	}
	if thread := desk.recordedThread(ctx, t, row.Id); thread.Close != nil {
		t.Errorf("the ask closed with its prompt, before its answer: %+v", thread.Close)
	}
	goesOn.stall.Release()
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 2)
	dana.await(ctx, t, desk, "the answered ask", func(review *sidecar.ThreadReview) bool {
		return review.Questions == 0 && thrReviewRow(review, "closed", thr3Retry) != nil
	})
	thrReviewClosed(t, desk.recordedThread(ctx, t, row.Id), sidecar.ThreadStateFinished, sidecar.ThreadCloserPerson, sidecar.ThreadEvidenceAnswer, answer, since)
	console.leave(ctx, t)
	run.close(t)
}

// The run an agent with no mentor makes of the prompt, whose last plan leaves the second ask without a mark.
func thr3Unmarked(ctx context.Context, t testing.TB, desk *due6Desk, name, model, flake string) *due6Run {
	t.Helper()
	run := desk.agent(t, name, due6ModelName(model))
	run.seed(t, thr3File, "package cache\n\nfunc again() {}\n")
	thr3Works(t, desk, run)
	desk.script(t, run.model, &due6Turn{calls: due6Calls(thr3Plan(t, "last", sidecar.AgentWorkDone, thr3Mark, "", thr3File))}).stall.Release()
	desk.script(t, run.model, &due6Turn{text: flake + " The helper has its new name."}).stall.Release()
	return run
}

// The agent's own filing of the ask it did not answer, as the follow-up asks for it.
func thr3Files(t testing.TB, desk *due6Desk, run *due6Run) *due6Answer {
	t.Helper()
	told := desk.script(t, run.model, &due6Turn{calls: due6Calls(due6Evs(t, "file", sidecar.HarnessToolThreadFile, map[string]any{"threads": []map[string]any{
		{"kind": "question", "title": thr3Retry, "why": thr3Why, "next": "Say which callers retry a write"}}}))})
	told.stall.Release()
	desk.script(t, run.model, &due6Turn{text: "I filed what I could not answer."}).stall.Release()
	return told
}

// Why the agent could not answer the second ask.
const thr3Why = "I can't see who calls the retry"

// Takes the open ask off the review once a case has read it, so the next one's stands alone.
func thr3Drop(ctx context.Context, t testing.TB, desk *due6Desk, dana *thrReviewer, run *due6Run) {
	t.Helper()
	row := thrReviewRow(dana.await(ctx, t, desk, "the ask of "+run.name, thr2Open(thr3Retry)), "waiting", thr3Retry)
	choice := &sidecar.ThreadChoice{Verb: sidecar.ThreadDrop, Id: row.Id}
	dana.confirm(t, choice, dana.preview(t, choice))
	dana.await(ctx, t, desk, "nothing of "+run.name, func(review *sidecar.ThreadReview) bool { return review.Questions == 0 })
	run.close(t)
}

// Step 4: with no mentor the strong harness asks once about the ask left unmarked, and the agent files it with why. The
// other marks stand as the agent's own.
func thr3Alone(ctx context.Context, t testing.TB, desk *due6Desk, dana *thrReviewer, flake string) {
	t.Helper()
	run := thr3Unmarked(ctx, t, desk, "alone", "thr-strong", flake)
	told := thr3Files(t, desk, run)
	if err := run.prompt(thr3Prompt); err != nil {
		t.Fatal(err)
	}
	left := run.thr3Left(ctx, t, 1)
	if len(left) != 1 || left[0].What != "ask" || left[0].Title != thr3Retry || left[0].Why != thr3Why || left[0].Found {
		t.Fatalf("the run lists %d open asks: %+v", len(left), left)
	}
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
	if news := told.news(t); !strings.Contains(news, "1 unanswered ask") || !strings.Contains(news, "File each with thread_file and say why it's left.") {
		t.Errorf("the strong harness told its agent\n%s", news)
	}
	if asks := run.thr3Asks(t, 1); !slices.Equal(asks, []sidecar.AgentWorkAsk{{Text: thr3Flake, Answered: thr3Mark}, {Text: thr3Retry}, {Text: thr3Rename, Answered: thr3File}}) {
		t.Errorf("the result marks %+v", asks)
	}
	thr3Drop(ctx, t, desk, dana, run)
}

// The Also: a weak harness offers asks in its plan and asks nothing of an agent that leaves one unmarked, except of a
// model the bench found to gain from it. The Harness files the ask itself either way it was not answered.
func thr3Weak(ctx context.Context, t testing.TB, desk *due6Desk, dana *thrReviewer, flake string) {
	t.Helper()
	offered := len(desk.model.Calls())
	run := thr3Unmarked(ctx, t, desk, "weak", "thr-weak", flake)
	if err := run.prompt(thr3Prompt); err != nil {
		t.Fatal(err)
	}
	left := run.thr3Left(ctx, t, 1)
	if len(left) != 1 || left[0].Title != thr3Retry || !left[0].Found {
		t.Fatalf("the weak run lists %d open asks: %+v", len(left), left)
	}
	run.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
	if tools, err := json.Marshal(desk.model.Calls()[offered].Request.Tools); err != nil || !strings.Contains(string(tools), "Each request in the person's words.") {
		t.Errorf("the weak harness offers no asks: %v", err)
	}
	thr3Drop(ctx, t, desk, dana, run)

	gains := thr3Unmarked(ctx, t, desk, "gains", "thr-gains", flake)
	told := thr3Files(t, desk, gains)
	if err := gains.prompt(thr3Prompt); err != nil {
		t.Fatal(err)
	}
	if left := gains.thr3Left(ctx, t, 1); len(left) != 1 || left[0].Why != thr3Why || left[0].Found {
		t.Fatalf("the measured weak run lists %d open asks: %+v", len(left), left)
	}
	gains.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
	if news := told.news(t); !strings.Contains(news, "1 unanswered ask") {
		t.Errorf("the measured weak harness told its agent\n%s", news)
	}
	thr3Drop(ctx, t, desk, dana, gains)
}
