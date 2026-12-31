//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Each wait of Appendix K that Dana's stack can meet, caused by what really
// causes it: her approval and her answer, a job, a helper, a refusing provider,
// her network's store away, a call holding another's key and a phone put away.
// PAR-13 reads how each is shown and timed, and PAR-14 holds each to the register.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userParGuidePath    = "guides/style.md"
	userParGuideText    = "Write short sentences.\n"
	userParQuestionText = "Which channel gets the release first?"
	userParLeadName     = "par-lead"
	userParHelperName   = "par-checklist"
)

// The causes the laptop's and the phone's own agents meet here (§34.5). A busy
// session is the attached harness's (TestE2eUserPar13BusySession), and a host's
// room is the enclave's.
var userParReachableCauses = []sidecar.HarnessWaitCause{
	sidecar.HarnessWaitPerson, sidecar.HarnessWaitApproval, sidecar.HarnessWaitJob, sidecar.HarnessWaitAgent,
	sidecar.HarnessWaitProvider, sidecar.HarnessWaitStore, sidecar.HarnessWaitDevice, sidecar.HarnessWaitKey,
}

// Opens an agent of the laptop's Harness.
func (self *userParStack) agent(ctx context.Context, t testing.TB, name string, tools ...string) sidecar.HarnessAgent {
	t.Helper()
	agent, err := self.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: computetest.ScriptedModelDefaultName, Tools: tools})
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	return agent
}

// Starts Dana's program of two agents from her desk on what it is to prepare, and answers its entry, the agent that
// meets each of the laptop's waits.
func (self *userParStack) lead(ctx context.Context, t testing.TB, work string) sidecar.HarnessAgent {
	t.Helper()
	store, err := self.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	agent := func(name, role, instructions string, tools ...string) sidecar.ProgramAgent {
		return sidecar.ProgramAgent{Role: role, Spec: sidecar.HarnessAgentSpec{Name: name, Profile: sidecar.HarnessProfileLocal,
			Model: computetest.ScriptedModelDefaultName, Instructions: instructions, Tools: tools, SingleAttempt: true}}
	}
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: "release", Description: "Prepares a release",
		Entry: userParLeadName, Trusted: true,
		Agents: []sidecar.ProgramAgent{
			agent(userParLeadName, "Writes the notes", "Prepare what Dana asks for.", sidecar.AgentToolWorkPlan, sidecar.HarnessToolAgentLaunch,
				sidecar.HarnessToolAgentWait, sidecar.HarnessToolAskPerson, sidecar.HarnessToolEvsRead, sidecar.HarnessToolEvsWrite, sidecar.HarnessToolJobWait),
			agent(userParHelperName, "Keeps the checklist", "Keep the shared checklist.", sidecar.AgentToolWorkPlan, sidecar.HarnessToolEvsWrite),
		},
		Edges:  []sidecar.ProgramEdge{{From: userParLeadName, To: userParHelperName, Kind: sidecar.ProgramEdgeLaunches}},
		Inputs: []sidecar.ProgramInput{{Name: "work", Kind: sidecar.ProgramInputText, Prompt: "What to prepare"}},
	}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("save Dana's program: %v", err)
	}
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	started := userBot4Decode[sidecar.ProgramRunResult](t, func() (string, error) {
		return self.desk.Programs().Run(program.Id.String(), string(userProgramJson(t, map[string]string{"work": work})))
	})
	lead, ok := self.harness.Agent(started.Agent)
	if !ok || started.Program != program.Id || lead.Run().Id() != started.Run || lead.Name() != userParLeadName || started.Tainted {
		t.Fatalf("Dana's program started as %+v", started)
	}
	return lead
}

// Opens the agent's run on Dana's desk, which may then ask her, until the answer closes it.
func (self *userParStack) watch(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) (view *sdk.SidecarHarness, leave func()) {
	t.Helper()
	view, err := self.desk.NewHarness(`{}`)
	if err != nil {
		t.Fatal(err)
	}
	listener := view.AddListener(userModelHarnessListener(func(string) {}))
	opened, err := view.NewAgent(string(userProgramJson(t, map[string]string{"name": agent.Name()})))
	if err != nil || opened != agent.Id().String() {
		listener.Close()
		t.Fatalf("Dana's desk opened %q for %s: %v", opened, agent.Id(), err)
	}
	broker, runId := self.harness.UiBroker(), agent.Run().Id()
	awaitPassiveVaultT3(t, ctx, "Dana's desk to show the run", func(context.Context) (bool, error) { return broker.Attached(runId), nil })
	return view, sync.OnceFunc(func() {
		listener.Close()
		awaitPassiveVaultT3(t, ctx, "Dana's desk to leave the run", func(context.Context) (bool, error) { return !broker.Attached(runId), nil })
	})
}

// Prompts an agent as Dana does.
func (self *userParStack) prompt(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent, text string) {
	t.Helper()
	if err := agent.Prompt(ctx, text, nil); err != nil {
		t.Fatalf("prompt %s: %v", agent.Name(), err)
	}
}

// Moves the clock to a wait's deadline and answers the end that says it was
// reached there. A wait of the call that ended before it, for something it
// watches having changed, is not that end.
func (self *userParStack) runOut(ctx context.Context, t testing.TB, start *sidecar.HarnessWaitRecord) *sidecar.HarnessWaitRecord {
	t.Helper()
	if start.Deadline.IsZero() || start.Default == "" {
		t.Fatalf("%s has no deadline or no default to reach: %+v", start.Row, start)
	}
	self.clock.Advance(max(0, start.Deadline.Sub(self.clock.Now())) + time.Second)
	return self.waits.await(ctx, t, start.Row+"'s deadline", func(record *sidecar.HarnessWaitRecord) bool {
		return record.Phase == sidecar.HarnessWaitPhaseEnd && record.Row == start.Row && record.RunId == start.RunId &&
			record.CallId == start.CallId && record.Ended == sidecar.HarnessWaitDeadline
	})
}

// A provider that refuses for want of room, then one whose open holds are in
// the way: K-7 and K-8.
func (self *userParStack) meetProviderRefusals(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) {
	t.Helper()
	const prompt = "Summarize the changes since the last release."
	self.model.onText(prompt, &computetest.ScriptedTurn{Fail: &sidecar.InferError{Code: sidecar.InferErrorCapacity, Message: "no room now"}})
	self.model.onText(prompt, &computetest.ScriptedTurn{Fail: &sidecar.InferError{Code: sidecar.InferErrorInsufficientQuota,
		Reason: sidecar.InferQuotaReasonHeld, Message: "held", RetryAtMs: self.clock.Now().Add(time.Minute).UnixMilli()}})
	self.model.onText(prompt, userParText("Two fixes and a faster start."))
	self.prompt(ctx, t, agent, prompt)
	self.runOut(ctx, t, self.waits.start(ctx, t, "K-7", ""))
	self.runOut(ctx, t, self.waits.start(ctx, t, "K-8", ""))
	userProgramIdle(ctx, t, agent)
}

// Two writes to one file in one batch, asked for before the answer that asks
// ended: K-20 for the first, K-19 for the second.
func (self *userParStack) meetKeys(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) {
	t.Helper()
	const prompt = "Save both drafts of the announcement."
	stall := computetest.NewScriptedStall(1)
	defer stall.Release()
	turn := userParCalls("", self.write(t, "draft-one", "drafts/announcement.md", "First draft.\n", 0),
		self.write(t, "draft-two", "drafts/announcement.md", "Second draft.\n", 0))
	turn.Stall = stall
	self.model.onWork(t, "plan-drafts", prompt, turn)
	self.model.onResult("draft-two", func(string) *computetest.ScriptedTurn { return userParText("The first draft stands.") })
	self.prompt(ctx, t, agent, prompt)
	waitUserBot5Stall(ctx, t, stall, "the answer that asks for both drafts")
	response := self.waits.start(ctx, t, "K-20", "draft-one")
	stall.Release()
	self.waits.end(ctx, t, response)
	key := self.waits.start(ctx, t, "K-19", "draft-two")
	self.waits.end(ctx, t, key)
	userProgramIdle(ctx, t, agent)
	data, _, err := userProgramRead(ctx, self.shared, "drafts/announcement.md")
	if err != nil || string(data) != "First draft.\n" {
		t.Fatalf("the second write did not wait for the first: %q, %v", data, err)
	}
}

// Dana's store gone while an agent reads a guide her phone wrote: the read
// alone waits (K-28), becomes a job at its limit (K-21), the agent waits for
// the job as long as it said (K-24), and the guide arrives once the store is back.
func (self *userParStack) meetStoreAndJob(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) {
	t.Helper()
	const prompt = "Follow the style guide."
	self.writeFromPhone(ctx, t, userParGuidePath, userParGuideText)
	self.model.onText(prompt, userParCalls("", &computetest.ScriptedToolCall{Id: "read-guide", Name: sidecar.HarnessToolEvsRead,
		Arguments: string(userProgramJson(t, map[string]any{"repo": self.shared.RepoId().String(), "path": userParGuidePath}))}))
	self.model.onResult("read-guide", func(result string) *computetest.ScriptedTurn {
		var job struct {
			Id string `json:"job"`
		}
		if err := json.Unmarshal([]byte(result), &job); err != nil || job.Id == "" {
			return userParText("The read did not become a job: " + result)
		}
		arguments, _ := json.Marshal(map[string]any{"ids": []string{job.Id}, "mode": "all", "timeout_ms": 60000})
		return userParCalls("", &computetest.ScriptedToolCall{Id: "await-guide", Name: sidecar.HarnessToolJobWait, Arguments: string(arguments)})
	})
	self.model.onResult("await-guide", func(string) *computetest.ScriptedTurn { return userParText("I go on without the guide for now.") })
	read := make(chan struct{}, 1)
	self.model.rule(1, func(call *sidecar.InferCall) bool {
		return slices.ContainsFunc(userParAsked(call), func(message *sidecar.InferMessage) bool {
			return strings.HasPrefix(message.Text(), "Job result\n") && strings.Contains(message.Text(), strings.TrimSpace(userParGuideText))
		})
	}, func(*sidecar.InferCall) *computetest.ScriptedTurn {
		read <- struct{}{}
		return userParText("Now it reads like the guide.")
	})
	// the laptop alone loses the store, and hears nothing of it
	link := newUserPar11Link(t, self.world, self.core.Identity().SidecarId, self.privacy)
	link.set(true, 0)
	self.prompt(ctx, t, agent, prompt)
	store := self.waits.start(ctx, t, "K-28", "read-guide")
	if !store.Deadline.IsZero() || store.Default == "" {
		t.Fatalf("the store's wait names a time no one can know: %+v", store)
	}
	self.runOut(ctx, t, self.waits.start(ctx, t, "K-21", "read-guide"))
	self.runOut(ctx, t, self.waits.start(ctx, t, "K-24", "await-guide"))
	userProgramIdle(ctx, t, agent)
	if refused, _ := link.set(false, 0); refused == 0 {
		t.Fatal("the laptop asked the store for nothing while it was away")
	}
	self.clock.Advance(self.harness.Settings().StoreRetryInterval)
	if end := self.waits.end(ctx, t, store); end.Ended != sidecar.HarnessWaitDone {
		t.Fatalf("the store's return ended its wait as %s", end.Ended)
	}
	select {
	case <-read:
	case <-ctx.Done():
		t.Fatalf("the guide never reached the agent: %v", ctx.Err())
	}
	userProgramIdle(ctx, t, agent)
}

// A helper that takes longer than the agent will wait for it: K-32.
func (self *userParStack) meetChild(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) {
	t.Helper()
	const prompt = "Get a second opinion on the plan."
	const task = "Read the plan and say what is missing."
	stall := computetest.NewScriptedStall(1)
	defer stall.Release()
	opinion := userParText("It has no rollback step.")
	opinion.Stall = stall
	self.model.onWork(t, "plan-second", prompt, userParCalls("", &computetest.ScriptedToolCall{Id: "launch-second", Name: sidecar.HarnessToolAgentLaunch,
		Arguments: string(userProgramJson(t, map[string]any{"name": "par-second-opinion", "model": computetest.ScriptedModelDefaultName,
			"instructions": task, "tools": []string{sidecar.HarnessToolEvsRead}}))}))
	self.model.onText(task, opinion)
	self.model.onResult("launch-second", func(string) *computetest.ScriptedTurn {
		return userParCalls("", &computetest.ScriptedToolCall{Id: "await-second", Name: sidecar.HarnessToolAgentWait,
			Arguments: `{"agent":"par-second-opinion","timeout_ms":60000}`})
	})
	self.model.onResult("await-second", func(string) *computetest.ScriptedTurn { return userParText("I go on without it for now.") })
	self.prompt(ctx, t, agent, prompt)
	waitUserBot5Stall(ctx, t, stall, "the helper's answer")
	self.runOut(ctx, t, self.waits.start(ctx, t, "K-32", ""))
	stall.Release()
	userProgramIdle(ctx, t, agent)
}

// Dana puts her phone away while its own agent answers, its system cuts the
// answer, and she takes it out again: K-13, on the phone's Harness, which asks
// for the answer again once she is back (§6.5).
func (self *userParStack) meetPhoneAway(ctx context.Context, t testing.TB) *userParWaits {
	t.Helper()
	const prompt = "Draft the short announcement."
	stall := computetest.NewScriptedStall(1)
	defer stall.Release()
	held := userParText("Ready.")
	held.Stall = stall
	held.Fail = &sidecar.InferError{Code: sidecar.InferErrorEngineFailed, Message: "the phone's system stopped the engine"}
	self.model.onText(prompt, held)
	self.model.onText(prompt, userParText("The release is out."))
	if err := self.phone.app.Core().SetInferLocalEngine(self.model); err != nil {
		t.Fatal(err)
	}
	view := userBot4PhoneView(t, self.phone.app)
	waits := newUserParWaits()
	settled := make(chan struct{}, 4)
	subscription := view.AddListener(userModelHarnessListener(func(line string) {
		event := &sidecar.HarnessEvent{}
		if json.Unmarshal([]byte(line), event) != nil {
			return
		}
		waits.take(event)
		if event.Type == sidecar.HarnessEventAgentSettled {
			settled <- struct{}{}
		}
	}))
	defer subscription.Close()
	agentId, err := view.NewAgent(string(userProgramJson(t, map[string]any{"name": "par-phone", "model": computetest.ScriptedModelDefaultName,
		"tools": []string{sidecar.HarnessToolEvsRead}})))
	if err != nil {
		t.Fatal(err)
	}
	closeAgent := sync.OnceFunc(func() {
		if err := view.Close(agentId); err != nil {
			t.Errorf("close the phone's agent: %v", err)
		}
	})
	defer closeAgent()
	view.SetForeground(true)
	if err := view.Prompt(agentId, prompt); err != nil {
		t.Fatal(err)
	}
	waitUserBot5Stall(ctx, t, stall, "the phone's answer")
	view.SetForeground(false)
	stall.Release()
	away := waits.start(ctx, t, "K-13", "")
	if away.Cause != sidecar.HarnessWaitDevice || away.Holds != sidecar.HarnessWaitHoldsRun {
		t.Fatalf("the phone's wait names %+v", away)
	}
	view.SetForeground(true)
	if end := waits.end(ctx, t, away); end.Ended != sidecar.HarnessWaitDone {
		t.Fatalf("the phone's return ended its wait as %s", end.Ended)
	}
	for {
		select {
		case <-settled:
		case <-ctx.Done():
			t.Fatalf("the phone's run did not go on: %v", ctx.Err())
		}
		answered := false
		for _, call := range self.model.answered() {
			answered = answered || call.Err == nil && call.Request != nil && len(call.Request.Messages) != 0 &&
				strings.Contains(call.Request.Messages[len(call.Request.Messages)-1].Text(), prompt)
		}
		if answered {
			break
		}
	}
	closeAgent()
	return waits
}

// A run held twice by Dana: its helper by an approval and
// its lead by a question.
type userParPersonWait struct {
	lead, helper sidecar.HarnessAgent
	parked       *sidecar.HarnessParkedCall
	approval     *sidecar.HarnessWaitRecord
	question     *sidecar.HarnessWaitRecord
	// how the approval's and the question's waits ended
	approvalEnd, questionEnd *sidecar.HarnessWaitRecord
}

// Dana starts her program. Its lead launches a helper whose edit of the shared
// checklist waits for her approval, and works on; then it asks her something
// too, since her desk shows the run. oneWaits runs while
// the lead's answer still streams, bothWait once nothing but Dana holds the run;
// then she approves on her phone and answers at her desk.
func (self *userParStack) meetPerson(ctx context.Context, t testing.TB, oneWaits, bothWait func(*userParPersonWait)) *userParPersonWait {
	t.Helper()
	const prompt = "Prepare the release notes with a helper."
	const task = "Add the staging step to the shared checklist."
	const answered = "The person answered: "
	stall := computetest.NewScriptedStall(1)
	defer stall.Release()
	self.model.onWork(t, "plan-notes", prompt, userParCalls("", &computetest.ScriptedToolCall{Id: "launch-helper", Name: sidecar.HarnessToolAgentLaunch,
		Arguments: string(userProgramJson(t, map[string]any{"name": userParHelperName, "model": computetest.ScriptedModelDefaultName,
			"instructions": task, "tools": []string{sidecar.AgentToolWorkPlan, sidecar.HarnessToolEvsWrite}}))}))
	self.model.onWork(t, "plan-checklist", task, userParCalls("", self.write(t, "save-checklist", userParChecklistPath, userParChecklistAfter, self.checklistVersion)))
	self.model.onResult("save-checklist", func(string) *computetest.ScriptedTurn { return userParText("The checklist waits for Dana.") })
	drafting := userParCalls("Drafting the notes. ", &computetest.ScriptedToolCall{Id: "ask-channel", Name: sidecar.HarnessToolAskPerson,
		Arguments: string(userProgramJson(t, map[string]any{"questions": []map[string]any{{
			"question": userParQuestionText, "header": "Channel", "options": []map[string]any{
				{"label": "Beta", "description": "People who asked for early builds."},
				{"label": "Stable", "description": "Everyone."},
			},
		}}}))})
	drafting.Stall = stall
	self.model.onResult("launch-helper", func(string) *computetest.ScriptedTurn { return drafting })
	self.model.onResult("ask-channel", func(string) *computetest.ScriptedTurn { return userParText("The notes are ready but for the channel.") })
	self.model.onText(answered, userParText("Beta first, then."))

	lead := self.lead(ctx, t, prompt)
	wait := &userParPersonWait{lead: lead}
	waitUserBot5Stall(ctx, t, stall, "the lead's draft")
	view, leave := self.watch(ctx, t, lead)
	defer leave()
	wait.approval = self.waits.start(ctx, t, "K-29", "save-checklist")
	for _, agent := range self.harness.Agents() {
		if agent.Name() == userParHelperName {
			wait.helper = agent
		}
	}
	if wait.helper == nil || wait.approval.RunId != wait.helper.Run().Id() {
		t.Fatalf("the approval's wait names another run than its helper's: %+v", wait.approval)
	}
	wait.parked = self.parked(ctx, t, wait.helper.Run().Id(), "save-checklist")
	oneWaits(wait)
	stall.Release()
	wait.question = self.waits.start(ctx, t, "K-95", "ask-channel")
	awaitPassiveVaultT3(t, ctx, "a run held by nothing but Dana", func(context.Context) (bool, error) {
		activity, err := self.harness.RunActivity(lead.Id(), lead.Run().Id())
		return err == nil && activity.Busy == sidecar.AgentStateWaiting && len(activity.Waits) == 2, err
	})
	bothWait(wait)

	self.decide(ctx, t, wait.parked.ApprovalId, sdk.SidecarDecisionApprove)
	if wait.approvalEnd = self.waits.end(ctx, t, wait.approval); wait.approvalEnd.Ended != sidecar.HarnessWaitDone {
		t.Fatalf("Dana's approval ended its wait as %s", wait.approvalEnd.Ended)
	}
	leadId, runId := lead.Id().String(), lead.Run().Id().String()
	pending := userBot4Decode[[]*sidecar.HarnessQuestionRequest](t, func() (string, error) { return view.PendingQuestions(leadId, runId) })
	if len(*pending) != 1 || len((*pending)[0].Questions) != 1 || (*pending)[0].Questions[0].Question != userParQuestionText {
		t.Fatalf("Dana's desk shows another question: %+v", *pending)
	}
	if err := view.RespondQuestion(leadId, runId, string(userProgramJson(t, &sidecar.HarnessQuestionResponse{Id: (*pending)[0].Id,
		Answers: []sidecar.HarnessQuestionAnswer{{Question: 0, Choices: []int{0}}}}))); err != nil {
		t.Fatalf("answer at the desk: %v", err)
	}
	if wait.questionEnd = self.waits.end(ctx, t, wait.question); wait.questionEnd.Ended != sidecar.HarnessWaitDone {
		t.Fatalf("Dana's answer ended its wait as %s", wait.questionEnd.Ended)
	}
	awaitPassiveVaultT3(t, ctx, "the approved edit, made once", func(ctx context.Context) (bool, error) {
		data, signed, err := userProgramRead(ctx, self.shared, userParChecklistPath)
		if err != nil || signed.Version == self.checklistVersion {
			return false, err
		}
		if string(data) != userParChecklistAfter || signed.Version != self.checklistVersion+1 {
			t.Fatalf("the approved edit is version %d of the checklist: %q", signed.Version, data)
		}
		return true, nil
	})
	// Dana's answer and the helper's end, with nothing open any more, each reach the lead after the wait they end, and
	// wake it if it idles
	awaitPassiveVaultT3(t, ctx, "the lead's requests with Dana's answer and its helper's last", func(context.Context) (bool, error) {
		told, ended := false, false
		for _, call := range self.model.answered() {
			for _, message := range call.Request.Messages {
				text := message.Text()
				told = told || strings.Contains(text, answered)
				ended = ended || strings.HasPrefix(text, "Child answer\n") && !strings.Contains(text, `"left_open"`)
			}
		}
		return told && ended, nil
	})
	userProgramIdle(ctx, t, wait.helper)
	userProgramIdle(ctx, t, lead)
	return wait
}

// Closes every agent, so nothing it waited on is left open.
func (self *userParStack) closeAgents() {
	for _, agent := range self.harness.Agents() {
		agent.Close()
	}
}

// The status of the program the run belongs to once its dot is busy as asked,
// with needsYou things waiting on Dana.
func (self *userParStack) awaitDot(ctx context.Context, t testing.TB, runId sidecar.Id, busy sidecar.AgentState, needsYou int) sidecar.Id {
	t.Helper()
	var program sidecar.Id
	awaitPassiveVaultT3(t, ctx, "the program's dot to read "+string(busy), func(ctx context.Context) (bool, error) {
		status, err := userParProgramOf(ctx, self.core, runId)
		if err != nil || status == nil {
			return false, err
		}
		program = status.Program
		return status.Busy == busy && status.NeedsYou == needsYou, nil
	})
	return program
}

// The same dot on Dana's phone, by the laptop's signed statuses.
func (self *userParStack) awaitPhoneDot(ctx context.Context, t testing.TB, program, runId sidecar.Id, busy sidecar.AgentState, needsYou int) {
	t.Helper()
	last := ""
	defer func() {
		if t.Failed() {
			t.Logf("the phone last read the program as %s", last)
		}
	}()
	awaitPassiveVaultT3(t, ctx, "the program's dot on the phone to read "+string(busy), func(context.Context) (bool, error) {
		raw, err := self.phone.app.Programs().Status(program.String())
		if err != nil {
			// the program's definition or its agents' cards have not reached the phone
			last = err.Error()
			return false, nil
		}
		last = raw
		status := &sidecar.ProgramStatus{}
		if err := json.Unmarshal([]byte(raw), status); err != nil {
			return false, err
		}
		return status.Run != nil && *status.Run == runId && status.Busy == busy && status.NeedsYou == needsYou, nil
	})
}

// The program's line in `ur program ls`.
func (self *userParStack) programLine(ctx context.Context, t testing.TB, program sidecar.Id) string {
	t.Helper()
	output := self.ur(ctx, t, "program", "ls")
	for line := range strings.Lines(output) {
		if strings.Contains(line, program.String()) {
			return strings.TrimSpace(line)
		}
	}
	t.Fatalf("ur program ls does not show the running program:\n%s", output)
	return ""
}

// The run's card names each of the waits, what it holds and how long, and no
// other that lasted.
func (self *userParStack) checkCard(t testing.TB, entry sidecar.HarnessAgent, waits map[*sidecar.HarnessWaitRecord]time.Duration) {
	t.Helper()
	state, err := self.harness.RunActivityState(entry.Id(), entry.Run().Id())
	if err != nil || state.Activity == nil {
		t.Fatalf("read the run's card: %v", err)
	}
	for wait, least := range waits {
		shown := false
		for _, open := range state.Activity.Waits {
			if open.Id != wait.Id {
				continue
			}
			shown = true
			took := time.Duration(open.DurationMs) * time.Millisecond
			if open.On != wait.On || open.Cause != wait.Cause || open.Holds != wait.Holds || took < least || least+userParSlack < took {
				t.Errorf("the card shows %+v for a wait of %s", open, least)
			}
		}
		if !shown {
			t.Errorf("the card does not show the wait on %q", wait.On)
		}
	}
	for _, open := range state.Activity.Waits {
		known := false
		for wait := range waits {
			known = known || wait.Id == open.Id
		}
		if !known && open.Cause != sidecar.HarnessWaitProvider {
			t.Errorf("the card shows a wait the run does not have: %+v", open)
		}
	}
}
