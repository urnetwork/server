//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-1's steps.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// PAR-1's agent at acme's site.
type userParSite struct {
	*userParAgent
	ctx       context.Context
	desk      *userParDesk
	repoId    sidecar.Id
	pathTexts map[string]string
	versions  map[string]uint64
	// Every decision of Cleo's with how the call that waited on it came out, in order.
	decided []*sidecar.HarnessParkedCall
}

// What a parked call answers the model.
type userParParked struct {
	Parked    sidecar.Id `json:"parked"`
	WaitingOn string     `json:"waiting_on"`
	Notice    string     `json:"notice"`
}

// The one parked-call event of eventType the app shows for callId from from on.
func (self *userParAgent) awaitParked(t testing.TB, from int, eventType sidecar.HarnessEventType, callId string) (*sidecar.HarnessParkedCall, int) {
	t.Helper()
	find := func(events []*sidecar.HarnessEvent) int {
		return slices.IndexFunc(events[min(from, len(events)):], func(event *sidecar.HarnessEvent) bool {
			call := event.ParkedCall()
			return event.Type == eventType && call != nil && call.CallId == callId
		})
	}
	events := self.feed.await(t, fmt.Sprintf("%s for %s", eventType, callId), func(events []*sidecar.HarnessEvent) bool { return 0 <= find(events) })
	index := from + find(events)
	return events[index].ParkedCall(), index
}

// The path stands with text at the version the case last saw it land at, as the second device reads it.
func (self *userParSite) checkFile(t testing.TB, path string, text string) {
	t.Helper()
	if file := self.desk.read(self.ctx, t, self.repoId, path); file.info == nil || file.info.Version != self.versions[path] || file.body != text {
		t.Fatalf("%s does not stand at version %d: %+v", path, self.versions[path], file.info)
	}
}

// The path took one more write, whose text stands.
func (self *userParSite) checkLanded(t testing.TB, path string, text string) {
	t.Helper()
	self.versions[path]++
	self.checkFile(t, path, text)
}

// Checks what the model got for a write that parked, and that its approval came first.
func (self *userParSite) checkParked(t testing.TB, from int, callId string) *sidecar.HarnessParkedCall {
	t.Helper()
	return self.checkApproval(t, from, callId, sidecar.HarnessToolEvsWrite, "K-29")
}

// Checks what the model got for toolName's call, which parked under row, and that its approval came first.
func (self *userParAgent) checkApproval(t testing.TB, from int, callId, toolName, row string) *sidecar.HarnessParkedCall {
	t.Helper()
	parked, index := self.awaitParked(t, from, sidecar.HarnessEventCallParked, callId)
	events := self.feed.await(t, callId+" to answer", func(events []*sidecar.HarnessEvent) bool {
		return 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, callId)
	})
	call, answer := userParCallOf(t, events, from, callId), &userParParked{}
	pending := userParIndex(events, from, sidecar.HarnessEventApprovalPending, "")
	if call.failed || json.Unmarshal([]byte(call.text), answer) != nil || answer.Parked != parked.Id || answer.WaitingOn != parked.WaitingOn ||
		!strings.HasPrefix(answer.Notice, "This hasn't happened yet.") || parked.ToolName != toolName || parked.Row != row ||
		parked.ApprovalId == (sidecar.Id{}) || pending < from || index < pending {
		t.Fatalf("%s parked as %+v and answered %q", callId, parked, call.text)
	}
	return parked
}

// Steps 1 to 3. The write waits while the reads and edits go on, and Cleo's approval mid-turn has it run once.
func (self *userParSite) testApproved(t testing.TB) {
	t.Helper()
	const prompt = "Tidy the site's docs, and add the review rule to AGENTS.md."
	rule := self.pathTexts["AGENTS.md"] + self.desk.canary("Have Ben review each page") + "\n"
	setup, faq := self.desk.canary("Setup, tidied")+"\n", self.desk.canary("FAQ, tidied")+"\n"
	self.desk.private(prompt)
	first, second := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
	defer first.Release()
	defer second.Release()
	script := self.desk.planned(t,
		self.prompted(prompt, userParEvsRead("read-setup", self.repoId, "docs/setup.md"), userParEvsList("list", self.repoId, ""),
			userParEvsWrite("rule", self.repoId, "AGENTS.md", rule, self.versions["AGENTS.md"])),
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: self.model, ToolCallId: "rule", ToolResultText: "This hasn't happened yet."}, Stall: first,
			ToolCalls: []*computetest.ScriptedToolCall{userParEvsWrite("tidy-setup", self.repoId, "docs/setup.md", setup, self.versions["docs/setup.md"]),
				userParEvsWrite("tidy-faq", self.repoId, "docs/faq.md", faq, self.versions["docs/faq.md"]), userParEvsRead("reread", self.repoId, "AGENTS.md")}},
		self.after("reread", &computetest.ScriptedTurn{Stall: second,
			ToolCalls: []*computetest.ScriptedToolCall{userParEvsRead("check-faq", self.repoId, "docs/faq.md")}}),
	)
	from := self.prompt(t, prompt)
	self.awaitStall(self.ctx, t, first)
	parked := self.checkParked(t, from, "rule")
	// the request went with all three results while the approval waits
	results := userParResults(t, script.request(t, 1), "read-setup", "list", "rule")
	if !strings.Contains(results[0].Text(), strings.TrimSpace(self.pathTexts["docs/setup.md"])) || !strings.Contains(results[1].Text(), `"docs"`) || !strings.Contains(results[1].Text(), `"AGENTS.md"`) {
		t.Fatal("the reads beside the parked write did not end with their results")
	}
	self.checkFile(t, "AGENTS.md", self.pathTexts["AGENTS.md"])
	first.Release()
	self.awaitStall(self.ctx, t, second)
	results = userParResults(t, script.request(t, 2), "tidy-setup", "tidy-faq", "reread")
	if !strings.Contains(results[2].Text(), strings.TrimSpace(self.pathTexts["AGENTS.md"])) {
		t.Fatal("the later read of AGENTS.md did not give the version that stands")
	}
	for _, path := range []string{"docs/setup.md", "docs/faq.md"} {
		self.checkLanded(t, path, map[string]string{"docs/setup.md": setup, "docs/faq.md": faq}[path])
	}
	// nothing was ordered behind the parked call, which itself comes after the listing of the files it changes
	for _, wait := range userParWaitsOf(self.feed.shown(), from) {
		if wait.start.Cause == sidecar.HarnessWaitKey && !(wait.start.CallId == "rule" && strings.HasPrefix(wait.start.On, "call list ")) {
			t.Fatalf("%s waited on %s while the write was parked", wait.start.CallId, wait.start.On)
		}
	}
	self.awaitActivity(self.ctx, t, "the run to read Working with one call waiting on Cleo", func(run *sidecar.HarnessRunActivity) bool {
		return run.Activity != nil && run.Activity.Busy == sidecar.AgentStateWorking && run.Activity.NeedsYou == 1 &&
			len(run.Parked) == 1 && run.Parked[0].Id == parked.Id
	})
	item, request := self.desk.team.shows(self.ctx, t, self.desk, parked)
	digest := sha256.Sum256([]byte(rule))
	action := request.Action.Action
	if !strings.Contains(item.Text, "AGENTS.md") || action.GetPath() != "AGENTS.md" || action.GetBaseVersion() != self.versions["AGENTS.md"] || !bytes.Equal(action.GetContentSha256(), digest[:]) {
		t.Fatalf("the phone shows %q", item.Text)
	}

	const waiting, answer = "I also want .mcp.json to name the docs server.", "Everything else is tidy."
	self.desk.team.decide(self.ctx, t, self.desk, parked, sdk.SidecarDecisionApprove)
	resumed, index := self.awaitParked(t, from, sidecar.HarnessEventCallResumed, "rule")
	if resumed.Id != parked.Id || resumed.Outcome != sidecar.HarnessParkedRan || resumed.ChangedFrom != nil {
		t.Fatalf("the approved write came out as %+v", resumed)
	}
	self.decided = append(self.decided, resumed)
	if at := userParIndex(self.feed.shown(), from, sidecar.HarnessEventApprovalResolved, ""); at < 0 || index < at {
		t.Fatal("the write ran before the app showed its approval resolved")
	}
	self.checkLanded(t, "AGENTS.md", rule)
	self.pathTexts["AGENTS.md"] = rule
	// step 4's write is the answer to the request that carries the result
	told := self.desk.script(t, self.told("it was approved and ran", &computetest.ScriptedTurn{Text: []string{waiting},
		ToolCalls: []*computetest.ScriptedToolCall{userParEvsWrite("servers", self.repoId, ".mcp.json", self.servers(), self.versions[".mcp.json"])}}),
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: self.model, ToolCallId: "servers"}, Text: []string{answer + " I'm waiting on your approval of .mcp.json."}})
	if len(userParHeard(script.request(t, 2), "[sidecar] Your call rule ")) != 0 {
		t.Fatal("the agent heard of the write before it was approved")
	}
	second.Release()
	self.settled(t, from)
	if heard := userParHeard(told.request(t, 0), "[sidecar] Your call rule "); len(heard) != 1 || !strings.Contains(heard[0], `"written"`) {
		t.Fatalf("the next request told the agent of its write as %v", heard)
	}
}

// The docs server's entry the agent wants.
func (self *userParSite) servers() string {
	return `{"mcpServers":{"docs":{"command":"docs-server"}}}` + "\n"
}

// Step 4. With only the parked write left the run waits, and Cleo's denial resumes it.
func (self *userParSite) testDenied(t testing.TB) {
	t.Helper()
	const answer = "I left .mcp.json as it was."
	parked := self.checkParked(t, 0, "servers")
	self.awaitActivity(self.ctx, t, "the ended turn's run to read Waiting", func(run *sidecar.HarnessRunActivity) bool {
		return run.Activity != nil && run.Activity.Busy == sidecar.AgentStateWaiting && run.Activity.NeedsYou == 1
	})
	script := self.desk.script(t, self.told("the person denied it", &computetest.ScriptedTurn{Text: []string{answer}}))
	from := len(self.feed.shown())
	self.desk.team.decide(self.ctx, t, self.desk, parked, sdk.SidecarDecisionDeny)
	resumed, _ := self.awaitParked(t, from, sidecar.HarnessEventCallResumed, "servers")
	if resumed.Id != parked.Id || resumed.Outcome != sidecar.HarnessParkedDenied {
		t.Fatalf("the denied write came out as %+v", resumed)
	}
	self.decided = append(self.decided, resumed)
	events := self.settled(t, from)
	if heard := userParHeard(script.request(t, 0), "[sidecar] Your call servers "); len(heard) != 1 || !strings.Contains(userParShown(events), answer) {
		t.Fatalf("the follow-up told the agent of the denial as %v", heard)
	}
	self.checkFile(t, ".mcp.json", self.pathTexts[".mcp.json"])
}

// Step 5. Ben changes the file first, so Cleo's approval of the old change runs nothing, and she decides again.
func (self *userParSite) testChanged(t testing.TB) {
	t.Helper()
	const prompt, answer = "Add a rule on image text to AGENTS.md too.", "The rule on image text is in."
	self.desk.private(prompt, answer)
	mine := self.pathTexts["AGENTS.md"] + self.desk.canary("Describe every image") + "\n"
	bens := self.pathTexts["AGENTS.md"] + self.desk.canary("Link the style guide") + "\n"
	before := self.versions["AGENTS.md"]
	script := self.desk.script(t, self.prompted(prompt, userParEvsWrite("images", self.repoId, "AGENTS.md", mine, before)),
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: self.model, ToolCallId: "images"}, Text: []string{"It waits on your approval."}},
		self.told("changed what it would do", &computetest.ScriptedTurn{Text: []string{"Ben changed the file, so it waits on you again."}}),
		self.told("it was approved and ran", &computetest.ScriptedTurn{Text: []string{answer}}))
	from := self.prompt(t, prompt)
	parked := self.checkParked(t, from, "images")
	self.settled(t, from)
	self.desk.team.write(self.ctx, t, self.repoId, "AGENTS.md", bens, before)
	from = len(self.feed.shown())
	self.desk.team.decide(self.ctx, t, self.desk, parked, sdk.SidecarDecisionApprove)
	changed, _ := self.awaitParked(t, from, sidecar.HarnessEventCallResumed, "images")
	if changed.Id != parked.Id || changed.Outcome != sidecar.HarnessParkedChanged || changed.ApprovalId == parked.ApprovalId ||
		changed.ChangedFrom == nil || *changed.ChangedFrom != parked.ApprovalId {
		t.Fatalf("the write over Ben's change came out as %+v", changed)
	}
	self.decided = append(self.decided, changed)
	self.settled(t, from)
	self.checkLanded(t, "AGENTS.md", bens)
	item, request := self.desk.team.shows(self.ctx, t, self.desk, changed)
	if request.Action.Action.GetBaseVersion() != before+1 || !strings.Contains(item.Text, fmt.Sprintf("The target changed from version %d to %d", before, before+1)) {
		t.Fatalf("the phone shows the changed write as %q", item.Text)
	}
	from = len(self.feed.shown())
	self.desk.team.decide(self.ctx, t, self.desk, changed, sdk.SidecarDecisionApprove)
	resumed, _ := self.awaitParked(t, from, sidecar.HarnessEventCallResumed, "images")
	if resumed.Id != parked.Id || resumed.Outcome != sidecar.HarnessParkedRan || resumed.ApprovalId != changed.ApprovalId {
		t.Fatalf("the write Cleo approved again came out as %+v", resumed)
	}
	self.decided = append(self.decided, resumed)
	self.settled(t, from)
	self.checkLanded(t, "AGENTS.md", mine)
	if heard := userParHeard(script.request(t, 3), "[sidecar] Your call images "); len(heard) != 2 {
		t.Fatalf("the agent heard of its write %d times", len(heard))
	}
	self.awaitActivity(self.ctx, t, "nothing to wait on Cleo", func(run *sidecar.HarnessRunActivity) bool {
		return run.Activity != nil && run.Activity.NeedsYou == 0 && len(run.Parked) == 0
	})
}

// The witness opens the signed run. Each call that waited is one call there, joined to its one answer, and each of its
// approvals holds the phone's one decision, and one use only where the write ran.
func (self *userParSite) checkRecord(t testing.TB) {
	t.Helper()
	runId := self.Run().Id()
	view := self.machine.record(self.ctx, t, runId, self.model)
	self.desk.recorded(self.ctx, t, runId, view).checkCalls(t, "rule", "servers", "images")

	type approval struct {
		requestCount int
		verdicts     []protocol.ApprovalVerdict
		useCount     int
	}
	approvals := map[sidecar.Id]*approval{}
	of := func(bytes []byte) *approval {
		id, err := sidecar.IdFromBytes(bytes)
		if err != nil {
			t.Fatal(err)
		}
		if approvals[id] == nil {
			approvals[id] = &approval{}
		}
		return approvals[id]
	}
	entries, _ := self.desk.reader.Reader().EntriesOfKinds(self.desk.vaultId, 0, sidecar.RecordKindApproval, sidecar.RecordKindApprovalDecision, sidecar.RecordKindApprovalUse)
	for _, entry := range entries {
		if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid {
			t.Fatalf("the record holds an unreadable %s", entry.Kind())
		}
		switch entry.Kind() {
		case sidecar.RecordKindApproval:
			request, err := sidecar.ParseStoredApprovalRequest(entry.Body)
			if err != nil || !bytes.Equal(request.Request.GetRunId(), runId.Bytes()) {
				t.Fatalf("the record holds a request of another run: %v", err)
			}
			of(request.Request.GetApprovalId()).requestCount++
		case sidecar.RecordKindApprovalDecision:
			decision, err := sidecar.ParseStoredApprovalDecision(entry.Body)
			if err != nil {
				t.Fatal(err)
			}
			held := of(decision.Decision.GetApprovalId())
			held.verdicts = append(held.verdicts, protocol.ApprovalVerdict(decision.Decision.GetDecision()))
		case sidecar.RecordKindApprovalUse:
			use := &protocol.ApprovalUseBody{}
			if err := proto.Unmarshal(entry.Body, use); err != nil {
				t.Fatal(err)
			}
			of(use.GetApprovalId()).useCount++
		}
	}
	if len(approvals) != len(self.decided) {
		t.Fatalf("the record holds %d approvals, want %d", len(approvals), len(self.decided))
	}
	for _, call := range self.decided {
		approvalId, verdict, useCount := call.ApprovalId, protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE, 0
		switch call.Outcome {
		case sidecar.HarnessParkedRan:
			useCount = 1
		case sidecar.HarnessParkedDenied:
			verdict = protocol.ApprovalVerdict_APPROVAL_VERDICT_DENY
		case sidecar.HarnessParkedChanged:
			// the approval whose target moved, and which the new one took the place of
			approvalId = *call.ChangedFrom
		}
		held := approvals[approvalId]
		if held == nil || held.requestCount != 1 || !slices.Equal(held.verdicts, []protocol.ApprovalVerdict{verdict}) || held.useCount != useCount {
			t.Fatalf("the record holds the approval of %s, which came out %s, as %+v", call.CallId, call.Outcome, held)
		}
	}
}

// Also. Nobody answers, so at its expiry the write is withdrawn unrun, and the run goes on with that.
func (self *userParSite) testExpired(t testing.TB) {
	t.Helper()
	const prompt, answer = "Add a rule on page titles to AGENTS.md.", "Nobody answered, so AGENTS.md has no rule on titles."
	self.desk.private(prompt, answer)
	standing := self.desk.read(self.ctx, t, self.repoId, "AGENTS.md").body
	self.desk.script(t, self.prompted(prompt, userParEvsWrite("titles", self.repoId, "AGENTS.md", standing+self.desk.canary("Title every page")+"\n", self.versions["AGENTS.md"])),
		self.after("titles", &computetest.ScriptedTurn{Text: []string{"It waits on your approval."}}))
	from := self.prompt(t, prompt)
	parked := self.checkParked(t, from, "titles")
	self.settled(t, from)
	self.expireParked(self.ctx, t, parked, "so it did not run", "Does AGENTS.md have the rule on titles?", answer)
	self.checkFile(t, "AGENTS.md", standing)
}

// Nobody decides parked before it expires. The run's own limit is long past then, so the expiry arrives as a message
// with no turn of the model (§35.9), and the agent reads it when the person next asks.
func (self *userParAgent) expireParked(ctx context.Context, t testing.TB, parked *sidecar.HarnessParkedCall, why, question, answer string) {
	t.Helper()
	desk := self.machine.desk
	callCount, from := len(desk.model.Calls()), len(self.feed.shown())
	desk.calendar.expire(ctx, t, parked.Expires)
	expired, _ := self.awaitParked(t, from, sidecar.HarnessEventCallResumed, parked.CallId)
	if expired.Id != parked.Id || expired.Outcome != sidecar.HarnessParkedExpired {
		t.Fatalf("the undecided call came out as %+v", expired)
	}
	prefix := "[sidecar] Your call " + parked.CallId + " "
	told := userParTold(self.settled(t, from), from, prefix)
	if len(told) != 1 || !strings.Contains(told[0], why) || len(desk.model.Calls()) != callCount {
		t.Fatalf("the expiry arrived as %q, over %d requests", told, len(desk.model.Calls())-callCount)
	}
	asked := self.prompted(question)
	asked.Text = []string{answer}
	script := desk.script(t, asked)
	events := self.settled(t, self.prompt(t, question))
	if heard := userParHeard(script.request(t, 0), prefix); !slices.Equal(heard, told) || !strings.Contains(userParShown(events), answer) {
		t.Fatalf("the agent heard of the expiry as %q", heard)
	}
}

// The messages with text that came to the agent from from on, in order.
func userParTold(events []*sidecar.HarnessEvent, from int, text string) []string {
	told := []string{}
	for _, event := range events[from:] {
		if event.Type != sidecar.HarnessEventMessageEnd {
			continue
		}
		if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleUser && strings.Contains(message.Text(), text) {
			told = append(told, message.Text())
		}
	}
	return told
}
