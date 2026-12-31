//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-2's steps.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How long a question of the timeout case's program waits.
const userParQuestionTimeout = 45 * time.Minute

const (
	userParAnswered = "[sidecar] The person answered: "
	userParDecided  = "[sidecar] Nobody answered in time, so what you recommended yourself holds, which is not your person's word. Decided for you: "
	// what the answer to a call says of the agent's own choice, where no one attends the run (CO-252)
	userParOwnChoice = "nobody answered: this is the option that you recommended, and not your person's word."
	userParGoOn      = "Go on with what the answer won't change; the answer comes as a message."
)

// One question of a PAR case, its first choice the recommended one.
type userParQuestion struct {
	header  string
	text    string
	choices []string
}

// The question as an agent asks it.
func (self *userParQuestion) call(t testing.TB, id string) *computetest.ScriptedToolCall {
	t.Helper()
	recommended := 0
	question := sidecar.HarnessQuestion{Question: self.text, Header: self.header, Recommended: &recommended}
	for _, choice := range self.choices {
		question.Options = append(question.Options, sidecar.HarnessQuestionOption{Label: choice, Description: "Go with " + choice})
	}
	arguments, err := json.Marshal(map[string][]sidecar.HarnessQuestion{"questions": {question}})
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedToolCall{Id: id, Name: sidecar.HarnessToolAskPerson, Arguments: string(arguments)}
}

// The message that brings the person's choice to the agent.
func (self *userParQuestion) answered(choice int) string {
	return userParAnswered + self.text + ": " + self.choices[choice]
}

// Replaces oldText with newText in a file of the agent's workspace.
func userParEdit(id, path, oldText, newText string) *computetest.ScriptedToolCall {
	return &computetest.ScriptedToolCall{Id: id, Name: "edit",
		Arguments: fmt.Sprintf(`{"path":%q,"edits":[{"oldText":%q,"newText":%q}]}`, path, oldText, newText)}
}

// Reads a file of the agent's workspace.
func userParRead(id, path string) *computetest.ScriptedToolCall {
	return &computetest.ScriptedToolCall{Id: id, Name: "read", Arguments: fmt.Sprintf(`{"path":%q}`, path)}
}

// PAR-2's agent in a clone of the notes, with the person at its console and at her phone.
type userParNotes struct {
	*userParAgent
	ctx       context.Context
	desk      *userParDesk
	phone     *userParPhone
	phoneFeed *userParFeed
	console   *userParConsole
	repoId    sidecar.Id
	pathTexts map[string]string
	// Each question asked, by its call, for the record.
	idCalls map[string]*sidecar.HarnessQuestionRequest
}

// Waits until the phone shows count questions of the agent's run and the console counts them, and answers them.
func (self *userParNotes) awaitShown(t testing.TB, count int) []*sidecar.HarnessQuestionRequest {
	t.Helper()
	var questions []*sidecar.HarnessQuestionRequest
	awaitPassiveVaultT3(t, self.ctx, fmt.Sprintf("%d questions on the phone", count), func(context.Context) (bool, error) {
		questions = self.phone.questions(t, self.userParAgent)
		return len(questions) == count, nil
	})
	self.console.awaitNeedsYou(t, count)
	return questions
}

// The question of callId as the phone shows it, which is what the agent asked.
func (self *userParNotes) shown(t testing.TB, callId string, question *userParQuestion) *sidecar.HarnessQuestionRequest {
	t.Helper()
	request := self.awaitShown(t, 1)[0]
	checkUserParQuestion(t, self.userParAgent, request, question)
	screen := self.console.await(t, "the question in the console", func(screen string) bool { return strings.Contains(screen, question.text) })
	for _, choice := range question.choices {
		if !strings.Contains(screen, choice) {
			t.Fatalf("the console asks %q without the choice %q\n%s", question.text, choice, screen)
		}
	}
	self.idCalls[callId] = request
	return request
}

// request is question, the first choice recommended, asked of a person who attends the run.
func checkUserParQuestion(t testing.TB, agent *userParAgent, request *sidecar.HarnessQuestionRequest, question *userParQuestion) {
	t.Helper()
	if request.AgentId.String() != agent.id || request.RunId != agent.Run().Id() || !request.Attended || request.Tainted || len(request.Questions) != 1 {
		t.Fatalf("the phone shows %+v", request)
	}
	agent.machine.desk.private(question.text)
	shown, choices := request.Questions[0], []string{}
	for _, option := range shown.Options {
		choices = append(choices, option.Label)
	}
	if shown.Question != question.text || shown.Header != question.header || !slices.Equal(choices, question.choices) || shown.Recommended == nil || *shown.Recommended != 0 {
		t.Fatalf("the phone asks %+v", shown)
	}
}

// The call answered at once with the question's id, and the run waited on nothing before its next request.
func checkUserParAsked(t testing.TB, agent *userParAgent, from int, callId string, request *sidecar.HarnessQuestionRequest) {
	t.Helper()
	events := agent.feed.shown()
	call := userParCallOf(t, events, from, callId)
	var receipt struct {
		Asked  sidecar.Id `json:"asked"`
		Notice string     `json:"notice"`
	}
	if call.failed || json.Unmarshal([]byte(call.text), &receipt) != nil || receipt.Asked != request.Id || receipt.Notice != userParGoOn {
		t.Fatalf("%s answered %q", callId, call.text)
	}
	waited := false
	for _, wait := range userParWaitsOf(events, from) {
		// the call itself waits for the response that carries it to end (K-20), before anyone is asked
		if wait.start.CallId != callId || wait.start.Row == "K-20" {
			continue
		}
		if wait.start.Row != "K-95" || wait.start.Holds != sidecar.HarnessWaitHoldsCall {
			t.Fatalf("the question held %s: %+v", wait.start.Holds, wait.start)
		}
		waited = true
	}
	if !waited {
		t.Fatalf("the run shows no wait on the person for %s\n%s", callId, userParShown(events))
	}
}

// Waits until the app shows how the question ended, and answers that.
func awaitUserParAnswer(t testing.TB, feed *userParFeed, request *sidecar.HarnessQuestionRequest) *sidecar.HarnessQuestionResolution {
	t.Helper()
	find := func(events []*sidecar.HarnessEvent) []*sidecar.HarnessQuestionResolution {
		ended := []*sidecar.HarnessQuestionResolution{}
		for _, event := range events {
			if answer := event.QuestionAnswered(); answer != nil && answer.Id == request.Id {
				ended = append(ended, answer)
			}
		}
		return ended
	}
	ended := find(feed.await(t, "the question to end", func(events []*sidecar.HarnessEvent) bool { return len(find(events)) != 0 }))
	if len(ended) != 1 {
		t.Fatalf("the question ended %d times", len(ended))
	}
	return ended[0]
}

// Steps 1 to 3: the agent goes on around its question, hears the answer before its next request, and takes one back.
func (self *userParNotes) testWorkingOn(t testing.TB) {
	t.Helper()
	const prompt = "Tidy up the release notes."
	release := &userParQuestion{header: "Release", text: "Which release?", choices: []string{"2.4", "2.3", "2.2"}}
	changelog := &userParQuestion{header: "Changelog", text: "Link the CHANGELOG?", choices: []string{"Link it", "Leave it out"}}
	headings := &userParQuestion{header: "Headings", text: "Keep the old headings?", choices: []string{"Keep them", "Use the new ones"}}
	const why = "the CHANGELOG is already linked"
	self.desk.private(prompt, why)
	stalls := []*computetest.ScriptedStall{}
	for range 4 {
		stall := computetest.NewScriptedStall(0)
		defer stall.Release()
		stalls = append(stalls, stall)
	}
	links, paths := []*computetest.ScriptedToolCall{}, []string{}
	for _, name := range []string{"2.2", "2.3", "2.4"} {
		paths = append(paths, "notes/"+name+".md")
		links = append(links, userParEdit("link-"+name, "notes/"+name+".md", "(old/install.md)", "(docs/install.md)"))
	}
	script := self.desk.plannedFiles(t, paths,
		self.prompted(prompt, release.call(t, "ask-release")),
		self.after("ask-release", &computetest.ScriptedTurn{Stall: stalls[0], ToolCalls: links}),
		self.after("link-2.4", &computetest.ScriptedTurn{Stall: stalls[1], ToolCalls: []*computetest.ScriptedToolCall{userParRead("read-2.4", "notes/2.4.md")}}),
		self.told(release.answered(0), &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{
			userParEdit("rewrite", "notes/2.4.md", "Fixes.", "Faster sync, and fixes.")}}),
		self.after("rewrite", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{changelog.call(t, "ask-changelog")}}),
		self.after("ask-changelog", &computetest.ScriptedTurn{Stall: stalls[2], ToolCalls: []*computetest.ScriptedToolCall{userParRead("read-changelog", "CHANGELOG.md")}}),
	)
	from := len(self.feed.shown())
	self.console.keys(t, prompt+userParKeyEnter)
	self.awaitStall(self.ctx, t, stalls[0])
	asked := self.shown(t, "ask-release", release)
	checkUserParAsked(t, self.userParAgent, from, "ask-release", asked)
	userParResults(t, script.request(t, 1), "ask-release")
	self.awaitActivity(self.ctx, t, "the run to read Working with one question open", func(run *sidecar.HarnessRunActivity) bool {
		return run.Activity != nil && run.Activity.Busy == sidecar.AgentStateWorking && run.Activity.NeedsYou == 1
	})
	stalls[0].Release()

	self.awaitStall(self.ctx, t, stalls[1])
	for _, name := range []string{"2.2", "2.3", "2.4"} {
		if call := userParCallOf(t, self.feed.shown(), from, "link-"+name); call.failed {
			t.Fatalf("the links of %s were not fixed while the question waits: %s", name, call.text)
		}
	}
	if err := self.phone.answer(self.userParAgent, asked, 0); err != nil {
		t.Fatalf("answer on the phone: %v", err)
	}
	if answer := awaitUserParAnswer(t, self.feed, asked); answer.Source != sidecar.HarnessQuestionPerson {
		t.Fatalf("the question ended as %+v", answer)
	}
	self.awaitShown(t, 0)
	stalls[1].Release()

	self.awaitStall(self.ctx, t, stalls[2])
	if heard := userParHeard(script.request(t, 2), userParAnswered); len(heard) != 0 {
		t.Fatalf("the request before the answer already held %q", heard)
	}
	if heard := userParHeard(script.request(t, 3), userParAnswered); !slices.Equal(heard, []string{release.answered(0)}) {
		t.Fatalf("the request after the answer heard %q", heard)
	}
	taken := self.shown(t, "ask-changelog", changelog)
	script = self.desk.script(t,
		self.after("read-changelog", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{{Id: "withdraw", Name: sidecar.HarnessToolAskPerson,
			Arguments: fmt.Sprintf(`{"withdraw":%q,"why":%q}`, taken.Id.String(), why)}}}),
		self.after("withdraw", &computetest.ScriptedTurn{Stall: stalls[3], ToolCalls: []*computetest.ScriptedToolCall{headings.call(t, "ask-headings")}}),
		// the withdrawn question counted, so a fourth is past the prompt's cap
		self.after("ask-headings", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{changelog.call(t, "ask-fourth")}}),
		self.after("ask-fourth", &computetest.ScriptedTurn{Text: []string{"The links work and 2.4 is rewritten. I wait on your answer about the headings."}}),
	)
	self.desk.leaves(t, self.userParAgent, ".", "notes")
	stalls[2].Release()
	self.awaitStall(self.ctx, t, stalls[3])
	if withdrawn := awaitUserParAnswer(t, self.phoneFeed, taken); withdrawn.Source != sidecar.HarnessQuestionWithdrawn || withdrawn.Why != why {
		t.Fatalf("the phone's card closed as %+v", withdrawn)
	}
	self.awaitShown(t, 0)
	self.console.await(t, "the withdrawn card", func(screen string) bool { return strings.Contains(screen, "Withdrawn: "+why) })
	stalls[3].Release()
	events := self.settled(t, from)
	if fourth := userParCallOf(t, events, from, "ask-fourth"); !fourth.failed || !strings.Contains(fourth.text, "ask in your final message instead") {
		t.Fatalf("a fourth question answered %q", fourth.text)
	}
	self.testFortyMinutes(t, headings)
}

// Step 4: with nothing else left the run waits, and an answer 40 minutes later resumes it to its end.
func (self *userParNotes) testFortyMinutes(t testing.TB, headings *userParQuestion) {
	t.Helper()
	waiting := self.shown(t, "ask-headings", headings)
	self.awaitActivity(self.ctx, t, "the run to read Waiting", func(run *sidecar.HarnessRunActivity) bool {
		return run.Activity != nil && run.Activity.Busy == sidecar.AgentStateWaiting && run.Activity.NeedsYou == 1
	})
	const later = 40 * time.Minute
	self.desk.calendar.advanceTo(waiting.AskedAt.Add(later))
	script := self.desk.script(t, self.told(headings.answered(0), &computetest.ScriptedTurn{Text: []string{"The old headings stay. The notes are tidy."}}))
	from := len(self.feed.shown())
	if err := self.phone.answer(self.userParAgent, waiting, 0); err != nil {
		t.Fatalf("answer on the phone 40 minutes later: %v", err)
	}
	if answer := awaitUserParAnswer(t, self.feed, waiting); answer.Source != sidecar.HarnessQuestionPerson || answer.At.Sub(waiting.AskedAt) < later {
		t.Fatalf("the question ended as %+v", answer)
	}
	events := self.settled(t, from)
	end := userParIndex(events, from, sidecar.HarnessEventAgentEnd, "")
	var check string
	if end < 0 || !events[end].Decode("check", &check) || check == "" {
		t.Fatalf("the run did not end with its check\n%s", userParShown(events[from:]))
	}
	// the whole run heard each answer once, and the withdrawn question none
	heard := userParHeard(script.request(t, 0), "Which release?")
	heard = append(heard, userParHeard(script.request(t, 0), headings.text)...)
	if len(heard) != 2 || !strings.HasSuffix(heard[0], ": 2.4") || heard[1] != headings.answered(0) ||
		len(userParHeard(script.request(t, 0), "Link the CHANGELOG?")) != 0 {
		t.Fatalf("the run heard %q", heard)
	}
	self.awaitShown(t, 0)
	if self.Run().Tainted() {
		t.Fatal("the person's answers tainted the run")
	}
}

// The person answers in the console while her phone shows the same question: one answer counts.
func (self *userParNotes) testBothDevices(t testing.TB) {
	t.Helper()
	const prompt = "Put the notes in one order."
	self.desk.private(prompt)
	order := &userParQuestion{header: "Order", text: "Newest first?", choices: []string{"Newest first", "Oldest first"}}
	self.desk.script(t, self.prompted(prompt, order.call(t, "ask-order")),
		self.after("ask-order", &computetest.ScriptedTurn{Text: []string{"I order them once you say."}}))
	from := self.prompt(t, prompt)
	self.settled(t, from)
	request := self.shown(t, "ask-order", order)
	script := self.desk.script(t, self.told(order.answered(1), &computetest.ScriptedTurn{Text: []string{"The oldest comes first."}}))
	from = len(self.feed.shown())
	self.console.keys(t, userParKeyDown+userParKeyEnter)
	if answer := awaitUserParAnswer(t, self.phoneFeed, request); answer.Source != sidecar.HarnessQuestionPerson || len(answer.Answers) != 1 ||
		!slices.Equal(answer.Answers[0].Choices, []int{1}) {
		t.Fatalf("the phone shows the question answered as %+v", answer)
	}
	if err := self.phone.answer(self.userParAgent, request, 0); err == nil {
		t.Fatal("the phone's later answer counted too")
	}
	self.settled(t, from)
	self.awaitShown(t, 0)
	if heard := userParHeard(script.request(t, 0), order.text); !slices.Equal(heard, []string{order.answered(1)}) {
		t.Fatalf("the agent heard %q", heard)
	}
}

// What the person keeps: she commits the agent's work from its workspace, and the second device reads it. The signed
// record holds each question once with how it ended.
func (self *userParNotes) checkKept(t testing.TB) {
	t.Helper()
	self.desk.laptop.keep(t, self.workspace, "Dana", "Tidy the release notes")
	for path, text := range self.pathTexts {
		want := strings.ReplaceAll(text, "(old/install.md)", "(docs/install.md)")
		if path == "notes/2.4.md" {
			want = strings.ReplaceAll(want, "Fixes.", "Faster sync, and fixes.")
		}
		if file := self.desk.read(self.ctx, t, self.repoId, path); file.body != want {
			t.Fatalf("%s reads %q after the run", path, file.body)
		}
	}
	runId := self.Run().Id()
	self.finish(t)
	view := self.desk.laptop.record(self.ctx, t, runId, self.model)
	record, answers := self.desk.recorded(self.ctx, t, runId, view), []string{}
	for callId, request := range self.idCalls {
		record.checkCalls(t, callId)
		if !strings.Contains(record.results[callId], request.Id.String()) {
			t.Fatalf("the record answers %s with %q", callId, record.results[callId])
		}
	}
	record.checkCalls(t, "withdraw")
	for _, text := range record.told {
		if strings.HasPrefix(text, userParAnswered) {
			answers = append(answers, strings.TrimPrefix(text, userParAnswered))
		}
	}
	want := []string{"Which release?: 2.4", "Keep the old headings?: Keep them", "Newest first?: Oldest first"}
	if record.results["withdraw"] != "Withdrawn: the CHANGELOG is already linked" || !slices.Equal(answers, want) {
		t.Fatalf("the record holds the withdrawal %q and the answers %q", record.results["withdraw"], answers)
	}
}

// Step 5: a model the bench set to ask and wait gets the answer as its call's own result, and no request goes meanwhile.
func testUserParAskAndWait(ctx context.Context, t testing.TB, desk *userParDesk, phone *userParPhone, model string) {
	t.Helper()
	const prompt = "Tidy up the release notes, and ask first."
	desk.private(prompt)
	agent := desk.laptop.open(ctx, t, "dana-patient", model)
	phone.follow(t)
	release := &userParQuestion{header: "Release", text: "Which release comes first?", choices: []string{"2.4", "2.3", "2.2"}}
	script := desk.script(t, agent.prompted(prompt, release.call(t, "ask")),
		agent.after("ask", &computetest.ScriptedTurn{Text: []string{"I start with 2.3."}}))
	callCount := len(desk.model.Calls())
	from := agent.prompt(t, prompt)
	request := awaitUserParQuestion(ctx, t, phone, agent)
	checkUserParQuestion(t, agent, request, release)
	agent.awaitActivity(ctx, t, "the run to wait on the person", func(run *sidecar.HarnessRunActivity) bool {
		return run.Activity != nil && run.Activity.Busy == sidecar.AgentStateWaiting && run.Activity.NeedsYou == 1
	})
	if made := len(desk.model.Calls()) - callCount; request.Working || made != 1 ||
		0 <= userParIndex(agent.feed.shown(), from, sidecar.HarnessEventToolExecutionEnd, "ask") {
		t.Fatalf("the model got %d requests with its question open", made)
	}
	if err := phone.answer(agent, request, 1); err != nil {
		t.Fatalf("answer on the phone: %v", err)
	}
	events := agent.settled(t, from)
	answered := slices.IndexFunc(events, func(event *sidecar.HarnessEvent) bool { return event.QuestionAnswered() != nil })
	call := userParCallOf(t, events, from, "ask")
	var result struct {
		Source  sidecar.HarnessQuestionSource   `json:"source"`
		Answers []sidecar.HarnessQuestionAnswer `json:"answers"`
	}
	if answered < 0 || call.end < answered || call.failed || json.Unmarshal([]byte(call.text), &result) != nil || result.Source != sidecar.HarnessQuestionPerson ||
		len(result.Answers) != 1 || !slices.Equal(result.Answers[0].Choices, []int{1}) {
		t.Fatalf("ask_person returned %q", call.text)
	}
	// the Harness's own line on the run's use follows a request's last result
	given, _, _ := strings.Cut(userParResults(t, script.request(t, 1), "ask")[0].Text(), "\n[sidecar] turn ")
	if heard := userParHeard(script.request(t, 1), userParAnswered); given != call.text || len(heard) != 0 {
		t.Fatalf("the model got the answer as %q in its call's result, wanted %q, and as the messages %q", given, call.text, heard)
	}
	agent.finish(t)
}

// Waits until the phone shows the agent's one question.
func awaitUserParQuestion(ctx context.Context, t testing.TB, phone *userParPhone, agent *userParAgent) *sidecar.HarnessQuestionRequest {
	t.Helper()
	var questions []*sidecar.HarnessQuestionRequest
	awaitPassiveVaultT3(t, ctx, "the question on the phone", func(context.Context) (bool, error) {
		questions = phone.questions(t, agent)
		return len(questions) == 1, nil
	})
	return questions[0]
}

// A model in a weak harness asks and goes on the same way.
func testUserParWeakAsks(ctx context.Context, t testing.TB, desk *userParDesk, phone *userParPhone, model string) {
	t.Helper()
	const prompt = "Tidy up the notes of one release."
	desk.private(prompt)
	agent := desk.laptop.open(ctx, t, "dana-small", model)
	phone.follow(t)
	release := &userParQuestion{header: "Release", text: "Which release is it?", choices: []string{"2.4", "2.3"}}
	stall := computetest.NewScriptedStall(0)
	defer stall.Release()
	script := desk.script(t, agent.prompted(prompt, release.call(t, "ask-small")),
		agent.after("ask-small", &computetest.ScriptedTurn{Stall: stall, ToolCalls: []*computetest.ScriptedToolCall{{Id: "look", Name: "ls", Arguments: `{}`}}}),
		agent.told(release.answered(1), &computetest.ScriptedTurn{Text: []string{"2.3 it is."}}))
	from := agent.prompt(t, prompt)
	agent.awaitStall(ctx, t, stall)
	request := awaitUserParQuestion(ctx, t, phone, agent)
	checkUserParQuestion(t, agent, request, release)
	checkUserParAsked(t, agent, from, "ask-small", request)
	if err := phone.answer(agent, request, 1); err != nil {
		t.Fatalf("answer on the phone: %v", err)
	}
	awaitUserParAnswer(t, agent.feed, request)
	stall.Release()
	agent.settled(t, from)
	if heard := userParHeard(script.request(t, 2), userParAnswered); !slices.Equal(heard, []string{release.answered(1)}) {
		t.Fatalf("the agent heard %q", heard)
	}
	agent.finish(t)
}

// A run no one attends takes the recommended choice at once and lists it under "Decided for you".
func testUserParUnattended(ctx context.Context, t testing.TB, desk *userParDesk, model string) {
	t.Helper()
	const prompt = "Tidy up the notes overnight."
	desk.private(prompt)
	agent := desk.laptop.open(ctx, t, "dana-night", model)
	// the app's listener is the person at the run, so it closes, and the laptop's own Harness keeps the events
	agent.closeFeed()
	feed := newUserParFeed(ctx, desk.settings, agent.id)
	defer agent.Subscribe(func(event *sidecar.HarnessEvent) {
		if encoded, err := event.Json(); err == nil {
			feed.OnEvent(string(encoded))
		}
	})()
	agent.feed = feed
	awaitPassiveVaultT3(t, ctx, "the run to have no one at it", func(context.Context) (bool, error) {
		return !agent.machine.harness.UiBroker().Attached(agent.Run().Id()), nil
	})
	release := &userParQuestion{header: "Release", text: "Which release tonight?", choices: []string{"2.4", "2.3"}}
	desk.script(t, agent.prompted(prompt, release.call(t, "ask-night")),
		agent.after("ask-night", &computetest.ScriptedTurn{Text: []string{"I went with 2.4."}}))
	events := agent.settled(t, agent.prompt(t, prompt))
	call := userParCallOf(t, events, 0, "ask-night")
	if call.failed || !strings.Contains(call.text, `"source":"unattended"`) || !strings.Contains(call.text, userParOwnChoice) ||
		slices.ContainsFunc(userParWaitsOf(events, 0), func(wait *userParWait) bool { return wait.start.Cause == sidecar.HarnessWaitPerson }) {
		t.Fatalf("ask_person answered %q in a run no one attends", call.text)
	}
	checkUserParDecided(t, events, 0, "Decided for you: Which release tonight?: 2.4", sidecar.HarnessQuestionUnattended)
	agent.finish(t)
}

// The turn that ended after from lists one decision, taken by source.
func checkUserParDecided(t testing.TB, events []*sidecar.HarnessEvent, from int, text string, source sidecar.HarnessQuestionSource) {
	t.Helper()
	end := userParIndex(events, from, sidecar.HarnessEventAgentEnd, "")
	var decisions []sidecar.HarnessQuestionDecision
	if end < 0 || !events[end].Decode("decided_for_you", &decisions) || len(decisions) != 1 || decisions[0].Text() != text || decisions[0].Source != source {
		t.Fatalf("the run lists %+v as decided for the person\n%s", decisions, userParShown(events))
	}
}

// Saves a program of the person's whose one agent has name, model and tools and whose questions wait for timeout, starts
// it from the app, and opens its run there. started holds its first answer back until the person has the run before her.
func (self *userParMachine) runProgram(ctx context.Context, t testing.TB, started *computetest.ScriptedStall, spec sidecar.HarnessAgentSpec, timeout time.Duration) *userParAgent {
	t.Helper()
	spec.Profile, spec.SingleAttempt, spec.Reviewer = sidecar.HarnessProfileLocal, true, &sidecar.HarnessReviewer{Model: "auto"}
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: spec.Name, Description: spec.Instructions,
		Entry: spec.Name, Trusted: true, QuestionTimeout: timeout, Agents: []sidecar.ProgramAgent{{Role: "Writer", Spec: spec}}}
	store, err := self.core.ProgramStore()
	if err != nil {
		t.Fatalf("open the programs: %v", err)
	}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("save the program: %v", err)
	}
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatalf("send the program: %v", err)
	}
	page := userBot4Decode[sidecar.ProgramPage](t, func() (string, error) { return self.app.Programs().Show(program.Id.String()) })
	if wait := time.Duration(page.QuestionTimeoutSeconds) * time.Second; wait != timeout {
		t.Fatalf("the program's page says its questions wait %s", wait)
	}

	agent := &userParAgent{machine: self, model: spec.Model, parent: t.TempDir()}
	self.harness.SetHost(userBotFileWorkspace(agent.parent))
	agent.parent = self.harness.WorkspaceParentForTest()
	run := userBot4Decode[sidecar.ProgramRunResult](t, func() (string, error) { return self.app.Programs().Run(program.Id.String(), "{}") })
	select {
	case <-started.Reached():
	case <-ctx.Done():
		t.Fatalf("the program's run never asked its model: %v", ctx.Err())
	}
	id, err := self.view.NewAgent(string(userProgramJson(t, map[string]string{"name": spec.Name})))
	if err != nil || id != run.Agent.String() {
		t.Fatalf("open the program's run in the app: %s, %v", id, err)
	}
	agent.id, agent.HarnessAgent = id, userBotFileAgent(t, self.core, id)
	agent.workspace = userAgentWorkspace(t, self.core, agent.Id())
	agent.feed = newUserParFeed(ctx, self.desk.settings, id)
	agent.closeFeed = sync.OnceFunc(self.view.AddListener(agent.feed).Close)
	if self.desk.closing != nil {
		self.desk.agents = append(self.desk.agents, agent)
	}
	awaitPassiveVaultT3(t, ctx, "the person to be at the program's run", func(context.Context) (bool, error) {
		return self.harness.UiBroker().Attached(agent.Run().Id()), nil
	})
	started.Release()
	return agent
}

// A question past its program's timeout takes the recommended choice, in a message, and the run lists it.
func testUserParQuestionTimeout(ctx context.Context, t testing.TB, desk *userParDesk, model string) {
	t.Helper()
	const task = "Tidy up the release notes by tonight."
	desk.private(task)
	release := &userParQuestion{header: "Release", text: desk.canary("Which release?"), choices: []string{"2.4", "2.3"}}
	started := computetest.NewScriptedStall(0)
	defer started.Release()
	asks := &userParAgent{model: model}
	desk.script(t, asks.next(&computetest.ScriptedTurn{Stall: started, ToolCalls: []*computetest.ScriptedToolCall{release.call(t, "ask")}}),
		asks.after("ask", &computetest.ScriptedTurn{Text: []string{"I wait for your answer."}}))
	agent := desk.laptop.runProgram(ctx, t, started, sidecar.HarnessAgentSpec{Name: "dana-notes", Model: model, Instructions: task,
		Tools: []string{sidecar.HarnessToolAskPerson}}, userParQuestionTimeout)
	from := 0
	events := agent.settled(t, from)
	asked := events[userParIndex(events, from, sidecar.HarnessEventQuestion, "")].Question()
	if asked == nil || !asked.Attended || asked.Deadline.Sub(asked.AskedAt) != userParQuestionTimeout {
		t.Fatalf("the question's deadline: %+v", asked)
	}
	text := userParDecided + release.text + ": 2.4"
	script := desk.script(t, agent.told(text, &computetest.ScriptedTurn{Text: []string{"No answer came, so I went with 2.4."}}))
	from = len(agent.feed.shown())
	desk.calendar.expire(ctx, t, asked.Deadline)
	if answer := awaitUserParAnswer(t, agent.feed, asked); answer.Source != sidecar.HarnessQuestionTimeout {
		t.Fatalf("the question ended as %+v", answer)
	}
	events = agent.settled(t, from)
	if heard := userParHeard(script.request(t, 0), text); !slices.Equal(heard, []string{text}) {
		t.Fatalf("the agent heard %q", heard)
	}
	checkUserParDecided(t, events, from, "Decided for you: "+release.text+": 2.4", sidecar.HarnessQuestionTimeout)
	if err := answerUserParQuestion(desk.laptop.view, agent, asked, 1); err == nil {
		t.Fatal("an answer after the timeout counted")
	}
	runId := agent.Run().Id()
	agent.finish(t)
	desk.laptop.record(ctx, t, runId, model)
}
