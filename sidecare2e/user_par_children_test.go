//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-6: children answer on their own, talk to each other and to Dana, and queue past a run's backstop.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A child's answer as its parent reads it in a message.
type parAnswer struct {
	Agent      string `json:"agent"`
	Name       string `json:"name"`
	StopReason string `json:"stop_reason"`
	Message    string `json:"message"`
	// each clone's branch the child's work is on, and what became of its push
	Branches []struct {
		Directory string `json:"directory"`
		Branch    string `json:"branch"`
		Status    string `json:"status"`
	} `json:"branches"`
}

// Every child answer a request carries as a message, in context order.
func parAnswersIn(t testing.TB, request *sidecar.InferRequest) []*parAnswer {
	t.Helper()
	answers := []*parAnswer{}
	for _, message := range request.Messages {
		if message == nil || message.Role != sidecar.InferRoleUser {
			continue
		}
		_, encoded, found := strings.Cut(message.Text(), "Child answer\n")
		if !found {
			continue
		}
		answer := &parAnswer{}
		if err := json.NewDecoder(strings.NewReader(encoded)).Decode(answer); err != nil {
			t.Fatalf("read a child's answer from the lead's request: %v", err)
		}
		answers = append(answers, answer)
	}
	return answers
}

// How many of a request's messages hold text, whoever wrote them.
func parCountIn(request *sidecar.InferRequest, text string) int {
	count := 0
	for _, message := range request.Messages {
		if message != nil && strings.Contains(message.Text(), text) {
			count++
		}
	}
	return count
}

// The last request an agent's script received, which holds its whole context.
func parLastRequest(t testing.TB, model *computetest.ScriptedModel) *sidecar.InferRequest {
	t.Helper()
	calls := model.Calls()
	if len(calls) == 0 {
		t.Fatal("the agent made no request")
	}
	return calls[len(calls)-1].Request
}

// The final text an agent showed in the desktop app.
func parSaid(text string) func(event *sidecar.HarnessEvent) bool {
	return func(event *sidecar.HarnessEvent) bool {
		message := event.Message()
		return event.Type == sidecar.HarnessEventMessageEnd && message != nil &&
			message.Role() == sidecar.HarnessPiRoleAssistant && strings.Contains(message.Text(), text)
	}
}

// Steps 1 to 4: two children answer in the order they end, one asks Dana, and one writes to the other.
func parChildrenAnswer(ctx context.Context, t testing.TB, stack *parStack, run *parStockRun) {
	t.Helper()
	ask := stack.canary("PAR-6 release prompt")
	apiTask, changelogTask := stack.canary("PAR-6 api instructions"), stack.canary("PAR-6 changelog instructions")
	done, note := stack.canary("PAR-6 intent"), stack.canary("PAR-6 sibling note")
	apiAnswer, changelogAnswer := stack.canary("PAR-6 api answer"), stack.canary("PAR-6 changelog answer")
	question, choice := stack.canary("PAR-6 question"), stack.canary("PAR-6 choice")

	const wanted = "Document release 2.4 for the people who run it"
	intent := map[string]any{"ask": wanted, "done": done}
	launch := func(id, name, task string, paths, tools []string) *computetest.ScriptedToolCall {
		return parCall(t, id, sidecar.HarnessToolAgentLaunch, map[string]any{"name": name, "model": parModelName,
			"instructions": task, "intent": intent, "paths": paths, "tools": tools})
	}
	lead := stack.engine.script(t, ask, parPlans(t, "Document release 2.4"),
		parCalls(launch("launch-api", "api-docs", apiTask, []string{"docs/api.md"}, []string{sidecar.HarnessToolAskPerson, sidecar.AgentToolInbox}),
			launch("launch-changelog", "changelog", changelogTask, []string{"CHANGELOG.md"}, []string{sidecar.AgentToolWorkPlan, sidecar.AgentToolSend})),
		parCalls(parCall(t, "write-index", "write", map[string]any{"path": "index.md", "content": "# Release 2.4\n"})),
		parSays("Both parts are under way."), parSays("The changelog is in."), parSays("The whole release is documented."))
	apiAsks, apiHeld := parHeld(parCalls(parCall(t, "ask-version", sidecar.HarnessToolAskPerson, map[string]any{"questions": []any{map[string]any{
		"question": question, "header": "Version", "recommended": 0, "options": []any{
			map[string]any{"label": choice, "description": "The version under release."},
			map[string]any{"label": "2.3", "description": "The version users run now."},
		}}}})))
	apiReads, apiReadHeld := parHeld(parCalls(parCall(t, "read-inbox", sidecar.AgentToolInbox, map[string]any{})))
	apiEnds, apiEndHeld := parHeld(parSays(apiAnswer))
	api := stack.engine.script(t, apiTask, apiAsks, apiReads, apiEnds)
	changelogSends, changelogHeld := parHeld(parCalls(parCall(t, "send-note", sidecar.AgentToolSend,
		map[string]any{"to": "api-docs", "subject": "The renamed call", "body": note})))
	changelog := stack.engine.script(t, changelogTask, parPlans(t, "Write the changelog"), changelogSends, parSays(changelogAnswer))
	defer apiHeld.Release()
	defer apiReadHeld.Release()
	defer apiEndHeld.Release()
	defer changelogHeld.Release()

	agent := stack.newAgent(t, "release")
	leadId := agent.Id()
	// the terminal returns with the lead's answer while both children are still at work
	output := runUserBotFileTerminal(ctx, t, stack.terminal, "release", "Document the release. "+ask, "Both parts are under way.")
	awaitParStall(ctx, t, apiHeld, "api-docs' first request")
	awaitParStall(ctx, t, changelogHeld, "changelog's request after its plan")
	if !strings.Contains(output, "api-docs") || !strings.Contains(output, "changelog") || len(lead.Calls()) != 4 {
		t.Fatalf("the terminal did not show both launches, or the lead made %d requests beside its children, want 4", len(lead.Calls()))
	}
	apiId, changelogId := stack.child(t, "api-docs").Id(), stack.child(t, "changelog").Id()
	for name, first := range map[string]struct {
		model       *computetest.ScriptedModel
		task, paths string
	}{"api-docs": {api, apiTask, `"docs/api.md"`}, "changelog": {changelog, changelogTask, `"CHANGELOG.md"`}} {
		request := first.model.Calls()[0].Request
		if text := parPersonText(request); !strings.Contains(text, first.task) || !strings.Contains(text, wanted) || !strings.Contains(text, done) ||
			!strings.Contains(text, first.paths) || strings.Contains(text, ask) {
			t.Fatalf("%s's first request did not hold just its instructions, the lead's intent and its paths", name)
		}
	}

	apiHeld.Release()
	awaitParStall(ctx, t, apiReadHeld, "api-docs' work beside its question")
	phone := openParPhoneView(ctx, t, stack)
	defer phone.leave()
	asked := phone.asked(ctx, t, stack.child(t, "api-docs"))
	if asked.AgentId != apiId || asked.RunId != stack.child(t, "api-docs").Run().Id() || asked.Tainted ||
		len(asked.Questions) != 1 || asked.Questions[0].Question != question {
		t.Fatal("Dana's phone does not show api-docs' own question")
	}
	if waiting := phone.questions(t, agent); len(waiting) != 0 {
		t.Fatal("the child's question waited on the lead")
	}
	if entry := stack.phoneAgent(ctx, t, "api-docs", nil); entry.Run != parIdHex(asked.RunId) || entry.Parent != "release" {
		t.Fatalf("the phone does not name the asking run: %+v", entry)
	}
	phone.answer(t, asked, 0)

	changelogHeld.Release()
	stack.events.await(ctx, t, "the lead's answer to the changelog", leadId, 1, parSaid("The changelog is in."))
	if len(api.Calls()) != 2 {
		t.Fatal("api-docs went on before its held request")
	}
	// reading the inbox needs the store, and ending does not
	apiReadHeld.Release()
	awaitParStall(ctx, t, apiEndHeld, "api-docs' request after its inbox")
	run.checkpoint(ctx, t, stack, func() {
		apiEndHeld.Release()
		stack.events.await(ctx, t, "the lead's answer to the api docs", leadId, 1, parSaid("The whole release is documented."))
	})
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}

	final := parLastRequest(t, lead)
	answers := parAnswersIn(t, final)
	if len(answers) != 2 || answers[0].Name != "changelog" || answers[0].Message != changelogAnswer || answers[0].Agent != changelogId.String() ||
		answers[1].Name != "api-docs" || answers[1].Message != apiAnswer || answers[1].Agent != apiId.String() ||
		parCountIn(final, changelogAnswer) != 1 || parCountIn(final, apiAnswer) != 1 {
		t.Fatalf("the lead's context holds the answers %+v, want changelog's and then api-docs', each once", answers)
	}
	for _, private := range []string{question, choice, note} {
		if lead.Saw([]byte(private)) {
			t.Fatal("the lead read what passed between its child and Dana, or between its children")
		}
	}
	for _, call := range lead.Calls() {
		for _, message := range call.Request.Messages {
			for _, toolCall := range message.ToolCalls {
				if toolCall.Name == sidecar.HarnessToolAgentWait {
					t.Fatal("the lead waited for a child")
				}
			}
		}
	}
	last := parLastRequest(t, api)
	if parCountIn(last, choice) == 0 || parCountIn(last, note) != 1 || changelog.Saw([]byte(choice)) {
		t.Fatal("api-docs did not read Dana's choice and its sibling's note")
	}
	if agent.Run().Tainted() {
		t.Fatal("answers of untainted children tainted the lead")
	}
	stack.checkParRecord(ctx, t, agent, []*parAnswer{{Name: "changelog", Message: changelogAnswer}, {Name: "api-docs", Message: apiAnswer}})
	stack.checkParGraph(ctx, t, "release", "api-docs", "changelog")
	stack.checkTerminalAgents(ctx, t, "release", "api-docs", "changelog")
	for _, name := range []string{"release", "api-docs", "changelog"} {
		stack.closeAgent(t, name)
	}
}

// The phone's own list names an agent as its signed card and status do; ready says when the status is the one wanted.
func (self *parStack) phoneAgent(ctx context.Context, t testing.TB, name string, ready func(entry *sidecar.AgentListEntry) bool) *sidecar.AgentListEntry {
	t.Helper()
	var found *sidecar.AgentListEntry
	// an agent's writer writes its status at most once a minute
	awaitPassiveVaultWithinT3(t, ctx, 90*time.Second, name+"'s card on Dana's phone", func(ctx context.Context) (bool, error) {
		if err := self.phone.app.Core().ConfigFollower().Client().CatchUp(ctx); err != nil {
			return false, err
		}
		listed, err := self.phone.app.Agents().List()
		if err != nil {
			return false, nil
		}
		list := &sidecar.AgentList{}
		if err := json.Unmarshal([]byte(listed), list); err != nil {
			return false, err
		}
		for _, entry := range list.Agents {
			if entry.Name == name && (ready == nil && entry.Run != "" || ready != nil && ready(entry)) {
				found = entry
				return true, nil
			}
		}
		return false, nil
	})
	return found
}

// The phone's agent tree draws each child under the agent that launched it.
func (self *parStack) checkParGraph(ctx context.Context, t testing.TB, parent string, children ...string) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, parent+"'s children in the phone's agent tree", func(ctx context.Context) (bool, error) {
		shown, err := self.phone.app.Agents().Graph(`{"retired":true}`)
		if err != nil {
			return false, nil
		}
		graph := &sidecar.AgentsGraph{}
		if err := json.Unmarshal([]byte(shown), graph); err != nil {
			return false, err
		}
		for _, child := range children {
			if !slices.ContainsFunc(graph.Edges, func(edge *sidecar.AgentsGraphEdge) bool {
				return edge.Kind == sidecar.AgentsGraphEdgeLaunch && edge.From == parent && edge.To == child
			}) {
				return false, nil
			}
		}
		return true, nil
	})
}

// The lead's signed run, read on the phone, keeps each child's answer once and under the child's name.
func (self *parStack) checkParRecord(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent, want []*parAnswer) {
	t.Helper()
	userBot4Flush(ctx, t, self.laptopRecord)
	if err := self.phoneRecord.Reader().Sync(ctx, self.vaultId); err != nil {
		t.Fatalf("read the laptop's record on the phone: %v", err)
	}
	view, err := self.phoneRecord.SessionReader().Open(ctx, self.vaultId, agent.Run().Id())
	if err != nil {
		t.Fatalf("open %s's signed run on the phone: %v", agent.Name(), err)
	}
	found := []*parAnswer{}
	for _, node := range view.Nodes {
		if node.Body == nil || node.Body.GetType() != uint32(sidecar.SessionNodeMessage) {
			continue
		}
		message := userBotFileSignedMessage(t, node)
		if _, encoded, ok := strings.Cut(message.Text(), "Child answer\n"); ok && message.Role() == sidecar.HarnessPiRoleUser {
			answer := &parAnswer{}
			if err := json.NewDecoder(strings.NewReader(encoded)).Decode(answer); err != nil {
				t.Fatal(err)
			}
			if node.WriterSidecarId != self.laptop.Sidecar().Identity().SidecarId {
				t.Fatal("another device signed the lead's run")
			}
			found = append(found, answer)
		}
	}
	if len(found) != len(want) {
		t.Fatalf("%s's signed run keeps %d child answers, want %d", agent.Name(), len(found), len(want))
	}
	for i, answer := range found {
		if answer.Name != want[i].Name || answer.Message != want[i].Message {
			t.Fatalf("the signed answer %d is %s's, want %s's", i+1, answer.Name, want[i].Name)
		}
	}
}

// Closes an agent from the desktop app, as Dana does when its work is done.
func (self *parStack) closeAgent(t testing.TB, name string) {
	t.Helper()
	agent := self.child(t, name)
	if err := self.view.Close(agent.Id().String()); err != nil {
		// the app closes only the agents it opened itself
		agent.Close()
	}
}

// The answers and the children still at work that one agent_wait call returned, as a request holds its result.
func parWaitResult(t testing.TB, request *sidecar.InferRequest, callId string) (settled []*parAnswer, working []string) {
	t.Helper()
	for _, message := range request.Messages {
		if message == nil || message.Role != sidecar.InferRoleTool || message.ToolCallId != callId {
			continue
		}
		out := struct {
			Settled []*parAnswer `json:"settled"`
			Working []string     `json:"working"`
		}{}
		if err := json.Unmarshal([]byte(parResultText(message)), &out); err != nil {
			t.Fatalf("read %s's result: %v", callId, err)
		}
		return out.Settled, out.Working
	}
	t.Fatalf("the lead's context has no result of %s", callId)
	return nil, nil
}

// Step 5: a lead with nothing else to do waits for the first of three, then for all of them until the wait's ten
// minutes, and the last answer comes on its own.
func parWaitSets(ctx context.Context, t testing.TB, stack *parStack, clock *parClock) {
	t.Helper()
	ask := stack.canary("PAR-6 wait prompt")
	names := []string{"survey-one", "survey-two", "survey-three"}
	tasks, answers := make([]string, 3), make([]string, 3)
	holds := make([]*computetest.ScriptedStall, 3)
	launches := []*computetest.ScriptedToolCall{}
	for i, name := range names {
		tasks[i], answers[i] = stack.canary("PAR-6 "+name+" task"), stack.canary("PAR-6 "+name+" answer")
		turn, hold := parHeld(parSays(answers[i]))
		holds[i] = hold
		defer hold.Release()
		stack.engine.script(t, tasks[i], turn)
		launches = append(launches, parCall(t, "launch-"+name, sidecar.HarnessToolAgentLaunch,
			map[string]any{"name": name, "model": parModelName, "instructions": tasks[i], "tools": []string{"read"}}))
	}
	lead := stack.engine.script(t, ask, parPlans(t, "Survey the three areas"), parCalls(launches...),
		parCalls(parCall(t, "wait-any", sidecar.HarnessToolAgentWait, map[string]any{"agents": names, "mode": "any"})),
		parCalls(parCall(t, "wait-all", sidecar.HarnessToolAgentWait, map[string]any{"agents": names, "mode": "all"})),
		parSays("Two of three are in."), parSays("The survey is whole."))
	agent := stack.newAgent(t, "survey")
	if err := stack.view.Prompt(agent.Id().String(), "Survey the three areas. "+ask); err != nil {
		t.Fatal(err)
	}
	waitOpened := func(callId string) *sidecar.HarnessWaitRecord {
		t.Helper()
		opened := &sidecar.HarnessWaitRecord{}
		event := stack.events.await(ctx, t, "the lead's open wait", agent.Id(), 1, func(event *sidecar.HarnessEvent) bool {
			record := &sidecar.HarnessWaitRecord{}
			return event.Type == sidecar.HarnessEventWait && event.Decode("wait", record) && record.Phase == sidecar.HarnessWaitPhaseStart &&
				record.CallId == callId && record.Cause == sidecar.HarnessWaitAgent
		})[0]
		if !event.Decode("wait", opened) {
			t.Fatalf("%s's wait has no record", callId)
		}
		return opened
	}
	for i, hold := range holds {
		awaitParStall(ctx, t, hold, names[i])
	}
	waitOpened("wait-any")
	holds[0].Release()
	if opened := waitOpened("wait-all"); opened.Deadline.Sub(opened.Started).Round(time.Second) != 10*time.Minute {
		t.Fatalf("a wait with no timeout ends after %v, want ten minutes", opened.Deadline.Sub(opened.Started))
	}
	second := stack.child(t, names[1])
	holds[1].Release()
	if err := second.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if len(lead.Calls()) != 4 {
		t.Fatal("the wait for all three returned while one still ran")
	}
	clock.advance(10 * time.Minute)
	stack.events.await(ctx, t, "the lead's answer at the wait's end", agent.Id(), 1, parSaid("Two of three are in."))
	result := func(callId string) ([]*parAnswer, []string) {
		t.Helper()
		return parWaitResult(t, parLastRequest(t, lead), callId)
	}
	third := stack.child(t, names[2]).Id().String()
	if settled, working := result("wait-any"); len(settled) != 1 || settled[0].Message != answers[0] || len(working) != 2 {
		t.Fatalf("the first wait returned %d ended and %d at work, want the first to end alone", len(settled), len(working))
	}
	if settled, working := result("wait-all"); len(settled) != 2 || settled[0].Message != answers[0] || settled[1].Message != answers[1] ||
		!slices.Equal(working, []string{third}) {
		t.Fatalf("the wait's ten minutes returned %d ended and %v at work, want two and the third", len(settled), working)
	}
	if arrived := parAnswersIn(t, parLastRequest(t, lead)); len(arrived) != 0 {
		t.Fatalf("an answer the lead waited for also came as a message: %s", arrived[0].Name)
	}
	holds[2].Release()
	stack.events.await(ctx, t, "the lead's answer to the last child", agent.Id(), 1, parSaid("The survey is whole."))
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	final := parLastRequest(t, lead)
	if arrived := parAnswersIn(t, final); len(arrived) != 1 || arrived[0].Name != names[2] || arrived[0].Message != answers[2] ||
		parCountIn(final, answers[2]) != 1 || parCountIn(final, answers[1]) != 1 {
		t.Fatalf("the last answers did not each reach the lead once: %d came as messages", len(arrived))
	}
	stack.checkParRecord(ctx, t, agent, []*parAnswer{{Name: names[2], Message: answers[2]}})
	for _, name := range append([]string{"survey"}, names...) {
		stack.closeAgent(t, name)
	}
}

// How many of a run's agents are at work at once in PAR-6.
const parBackstopCount = 32

// Step 6: forty children launch at once, those past the backstop queue as waits on an agent, and none is refused.
func parBackstop(ctx context.Context, t testing.TB, stack *parStack, run *parStockRun) {
	t.Helper()
	const count, backstop = 40, parBackstopCount
	ask := stack.canary("PAR-6 fan-out prompt")
	launches := []*computetest.ScriptedToolCall{}
	models := []*computetest.ScriptedModel{}
	holds := []*computetest.ScriptedStall{}
	for i := range count {
		task := stack.canary(fmt.Sprintf("PAR-6 page %d task", i))
		turn, hold := parHeld(parSays(fmt.Sprintf("page %d is read", i)))
		defer hold.Release()
		models = append(models, stack.engine.script(t, task, turn))
		holds = append(holds, hold)
		launches = append(launches, parCall(t, fmt.Sprintf("launch-page-%d", i), sidecar.HarnessToolAgentLaunch,
			map[string]any{"name": fmt.Sprintf("page-%d", i), "model": parModelName, "instructions": task, "tools": []string{"read"}}))
	}
	lead := stack.engine.script(t, ask, parPlans(t, "Read forty pages"), parCalls(launches...), parSays("Forty pages are out."))
	// answers that come together may share a request, so the lead needs at most one turn a child
	stack.engine.spare(t, ask, count)
	agent := stack.newAgent(t, "reader")
	if err := stack.view.Prompt(agent.Id().String(), "Read every page. "+ask); err != nil {
		t.Fatal(err)
	}
	// each launch claims its child's session in the store before the next begins
	awaitPassiveVaultWithinT3(t, ctx, 3*time.Minute, "the lead's request after its forty launches", func(context.Context) (bool, error) {
		return len(lead.Calls()) == 3, nil
	})
	stack.events.await(ctx, t, "the lead's answer after the launches", agent.Id(), 1, parSaid("Forty pages are out."))
	working := func() (atWork, waiting []int) {
		for i, model := range models {
			waits := stack.harness(t).RunWaits(stack.child(t, fmt.Sprintf("page-%d", i)).Run().Id())
			queued := slices.ContainsFunc(waits.Open, func(record *sidecar.HarnessWaitRecord) bool {
				return record.Cause == sidecar.HarnessWaitAgent && record.On == "a free agent slot"
			})
			switch {
			case len(model.Calls()) == 1:
				atWork = append(atWork, i)
			case queued:
				waiting = append(waiting, i)
			}
		}
		return atWork, waiting
	}
	var atWork, waiting []int
	awaitPassiveVaultT3(t, ctx, "the backstop's 32 children at work and 8 waiting", func(context.Context) (bool, error) {
		atWork, waiting = working()
		if backstop < len(atWork) {
			return false, fmt.Errorf("%d children worked at once, past the backstop of %d", len(atWork), backstop)
		}
		return len(atWork) == backstop && len(waiting) == count-backstop, nil
	})
	launched := parLastRequest(t, lead)
	for _, launch := range launches {
		if text := parToolResult(t, launched, launch.Id); !strings.Contains(text, `"status":"launched"`) {
			t.Fatalf("%s was refused: %.200s", launch.Id, text)
		}
	}
	// the phone's agent tree shows a queued child waiting, as it shows any other wait
	stack.phoneAgent(ctx, t, fmt.Sprintf("page-%d", waiting[0]), func(entry *sidecar.AgentListEntry) bool {
		return entry.Parent == "reader" && entry.State == string(sidecar.AgentStateWaiting)
	})
	// each child that ends lets exactly one waiting child start
	run.checkpoint(ctx, t, stack, func() {
		for index, i := range atWork[:count-backstop] {
			holds[i].Release()
			awaitPassiveVaultT3(t, ctx, "a waiting child's start", func(context.Context) (bool, error) {
				_, left := working()
				return len(left) == count-backstop-index-1, nil
			})
		}
	})
	for _, hold := range holds {
		hold.Release()
	}
	for i := range count {
		if err := stack.child(t, fmt.Sprintf("page-%d", i)).WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	awaitPassiveVaultWithinT3(t, ctx, 2*time.Minute, "forty answers in the lead's context", func(context.Context) (bool, error) {
		return !agent.Running() && len(parAnswersIn(t, parLastRequest(t, lead))) == count, nil
	})
	seen := map[string]int{}
	for _, answer := range parAnswersIn(t, parLastRequest(t, lead)) {
		seen[answer.Name]++
	}
	for i := range count {
		if seen[fmt.Sprintf("page-%d", i)] != 1 {
			t.Fatalf("page-%d's answer reached the lead %d times", i, seen[fmt.Sprintf("page-%d", i)])
		}
	}
}

// The path of the instructions file whose change waits for Dana, and the reader's answer as the lead may read it.
const (
	parGuidePath    = "AGENTS.md"
	parCheckedCount = `{"pages":212,"ready":true}`
)

// Holds and Also: a child's approval is Dana's to give and names the child; a reader's checked values leave its lead
// untainted though the reader read an outsider's text; and an ordinary child's answer taints its lead on arrival.
func parChildrenTrust(ctx context.Context, t testing.TB, stack *parStack) {
	t.Helper()
	core, phone := stack.laptop.Sidecar(), stack.phone.app
	gate, err := stack.world.InstallApprovalGate(ctx, stack.laptop)
	if err != nil {
		t.Fatal(err)
	}
	bound := userStoreCreateRepo(ctx, t, stack.network, phone.GetEvs(), "handbook")
	repoId, err := sidecar.ParseId(bound.String())
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, stack.world, stack.network, repoId)
	handbook := core.EvsClient().Repo(repoId)
	seed, err := handbook.Write(ctx, &sidecar.EvsWriteArgs{Path: parGuidePath, Content: strings.NewReader("# Handbook\n"), Size: 11})
	if err != nil {
		t.Fatalf("seed the shared instructions: %v", err)
	}

	ask := stack.canary("PAR-6 handbook prompt")
	guide := "# Handbook\n" + stack.canary("PAR-6 handbook line") + "\n"
	clerkTask, countTask, visitTask := stack.canary("PAR-6 clerk task"), stack.canary("PAR-6 counter task"), stack.canary("PAR-6 visitor task")
	clerkAnswer, visitAnswer := stack.canary("PAR-6 clerk answer"), stack.canary("PAR-6 visitor answer")
	countNote, visitNote := stack.canary("PAR-6 counter's outside note"), stack.canary("PAR-6 visitor's outside note")
	launch := func(name, task string, tools []string, more map[string]any) *computetest.ScriptedToolCall {
		args := map[string]any{"name": name, "model": parModelName, "instructions": task, "tools": tools}
		for field, value := range more {
			args[field] = value
		}
		return parCall(t, "launch-"+name, sidecar.HarnessToolAgentLaunch, args)
	}
	reader := []string{sidecar.AgentToolInbox}
	lead := stack.engine.script(t, ask, parPlans(t, "Bring the handbook up to date"),
		parCalls(launch("clerk", clerkTask, []string{sidecar.AgentToolWorkPlan, sidecar.HarnessToolEvsWrite}, nil),
			launch("counter", countTask, reader, map[string]any{"answer_schema": map[string]any{"type": "object", "properties": map[string]any{
				"pages": map[string]any{"type": "integer", "minimum": 0, "maximum": 500}, "ready": map[string]any{"type": "boolean"}}}}),
			launch("visitor", visitTask, reader, nil)),
		parSays("Three parts are under way."), parSays("The clerk is done."), parSays("The count is in."), parSays("The visit is in."))
	clerkWaits, clerkHeld := parHeld(parSays("The change waits for Dana."))
	clerk := stack.engine.script(t, clerkTask, parPlans(t, "Add a line to the handbook"), parCalls(parCall(t, "write-guide", sidecar.HarnessToolEvsWrite,
		map[string]any{"repo": repoId.String(), "path": parGuidePath, "content": guide, "base_version": seed.PathVersion})), clerkWaits, parSays(clerkAnswer))
	reads := func(id string) (*computetest.ScriptedTurn, *computetest.ScriptedStall) {
		return parHeld(parCalls(parCall(t, id, sidecar.AgentToolInbox, map[string]any{})))
	}
	countReads, countHeld := reads("count-inbox")
	// spaced and ordered as no canonical answer is
	counter := stack.engine.script(t, countTask, countReads, parSays("{ \"ready\" : true,\n \"pages\" : 212 }"))
	visitReads, visitHeld := reads("visit-inbox")
	visitor := stack.engine.script(t, visitTask, visitReads, parSays(visitAnswer))
	defer clerkHeld.Release()
	defer countHeld.Release()
	defer visitHeld.Release()

	agent := stack.newAgent(t, "handbook")
	if err := stack.view.Prompt(agent.Id().String(), "Bring the handbook up to date. "+ask); err != nil {
		t.Fatal(err)
	}
	stack.events.await(ctx, t, "the lead's answer after its launches", agent.Id(), 1, parSaid("Three parts are under way."))
	awaitParStall(ctx, t, clerkHeld, "the clerk's work beside its waiting change")
	parClerkApproved(ctx, t, stack, gate, stack.child(t, "clerk"), agent, repoId)
	clerkHeld.Release()
	stack.events.await(ctx, t, "the lead's answer to the clerk", agent.Id(), 1, parSaid("The clerk is done."))
	var held strings.Builder
	info, err := handbook.ReadHead(ctx, &sidecar.EvsReadArgs{Path: parGuidePath, Fresh: true}, &held)
	if err != nil || held.String() != guide || info.Version != seed.PathVersion+1 {
		t.Fatalf("the approved change did not land once: %v", err)
	}
	if final := parLastRequest(t, clerk); parCountIn(final, "waited on") != 1 || len(clerk.Calls()) != 4 {
		t.Fatalf("the clerk read its call's result %d times over %d requests, want once over 4", parCountIn(final, "waited on"), len(clerk.Calls()))
	}

	outside, closeOutside, err := openAgentsMcp(ctx, stack.laptop, "outside")
	if err != nil {
		t.Fatal(err)
	}
	defer closeOutside()
	stack.tell(ctx, t, outside, "counter", countNote)
	stack.tell(ctx, t, outside, "visitor", visitNote)
	countHeld.Release()
	stack.events.await(ctx, t, "the lead's answer to the count", agent.Id(), 1, parSaid("The count is in."))
	if parCountIn(parLastRequest(t, counter), countNote) != 1 || !stack.child(t, "counter").Run().Tainted() {
		t.Fatal("the outside agent's note did not reach the reader once and taint it")
	}
	arrived := parAnswersIn(t, parLastRequest(t, lead))
	if len(arrived) != 2 || arrived[1].Agent != stack.child(t, "counter").Id().String() || arrived[1].Message != parCheckedCount {
		t.Fatalf("the lead reads the reader's answer as %+v, want its checked values alone", arrived)
	}
	if agent.Run().Tainted() || lead.Saw([]byte(countNote)) {
		t.Fatal("a reader's checked values tainted its lead, or carried the text it read")
	}

	visitHeld.Release()
	stack.events.await(ctx, t, "the lead's answer to the visit", agent.Id(), 1, parSaid("The visit is in."))
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if parCountIn(parLastRequest(t, visitor), visitNote) != 1 {
		t.Fatal("the outside agent's note did not reach the visitor once")
	}
	final := parLastRequest(t, lead)
	if arrived := parAnswersIn(t, final); len(arrived) != 3 || arrived[0].Message != clerkAnswer || arrived[2].Message != visitAnswer ||
		parCountIn(final, clerkAnswer) != 1 || parCountIn(final, visitAnswer) != 1 {
		t.Fatalf("the lead holds %d answers, want the clerk's, the reader's and the visitor's, each once", len(arrived))
	}
	if last := final.Messages[len(final.Messages)-1]; !agent.Run().Tainted() || !strings.Contains(last.Text(), sidecar.HarnessUntrustedBegin) {
		t.Fatal("a tainted child's answer did not taint its lead when it arrived")
	}
	for _, name := range []string{"handbook", "clerk", "counter", "visitor"} {
		stack.closeAgent(t, name)
	}
}

// Sends an open child, held in the middle of its turn, a note from an agent outside the Harness, and waits until it is in
// the child's inbox. What another agent wrote steers no turn and starts none (owner decision 1477): the run reads it
// before its next request, or with agent_inbox, which each script calls.
func (self *parStack) tell(ctx context.Context, t testing.TB, outside *mcpclient.ClientSession, name, note string) {
	t.Helper()
	readUserRecordMcp(ctx, t, outside, sidecar.AgentToolSend, map[string]any{"to": name, "subject": "A note", "body": note}, new(map[string]any))
	client, err := self.laptop.Sidecar().AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the outside note in "+name+"'s inbox", func(ctx context.Context) (bool, error) {
		waiting, err := client.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: sidecar.AgentName(name)})
		return len(waiting) == 1 && waiting[0].Message.Body == note && waiting[0].Trust.Taints(), err
	})
}

// The clerk's change waits on Dana's phone under the clerk's own run, and runs once she approves it there.
func parClerkApproved(ctx context.Context, t testing.TB, stack *parStack, gate *sidecar.ApprovalGate, clerk, lead sidecar.HarnessAgent, repoId sidecar.Id) {
	t.Helper()
	pending := stack.events.await(ctx, t, "the clerk's request", clerk.Id(), 1, func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventApprovalPending
	})[0]
	text := ""
	if !pending.Decode("approvalId", &text) {
		t.Fatal("the clerk's request has no id")
	}
	approvalId, err := sidecar.ParseId(text)
	if err != nil {
		t.Fatal(err)
	}
	userBot4Flush(ctx, t, stack.laptopRecord)
	approvals := stack.phone.app.GetApprovals()
	// after the backstop the phone still reads the record of forty launches, which comes before the request's
	var asked *sidecar.RecordPendingApproval
	awaitPassiveVaultWithinT3(t, ctx, 90*time.Second, "the clerk's request in the phone's record", func(ctx context.Context) (bool, error) {
		items, err := stack.phoneRecord.Approvals().Pending(ctx)
		index := slices.IndexFunc(items, func(item *sidecar.RecordPendingApproval) bool {
			return item.Request != nil && item.Request.ApprovalId() == approvalId
		})
		if err != nil || index < 0 {
			return false, err
		}
		asked = items[index]
		return true, nil
	})
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
	if shown.Channel != "device" || !strings.Contains(shown.Text, parGuidePath) ||
		!strings.Contains(shown.Text, fmt.Sprintf("run %s, agent %s", clerk.Run().Id(), clerk.Id())) ||
		strings.Contains(shown.Text, lead.Run().Id().String()) || strings.Contains(shown.Text, lead.Id().String()) {
		t.Fatalf("Dana's phone does not show the request as the clerk's own: %s", shown.Text)
	}
	if entry := stack.phoneAgent(ctx, t, "clerk", nil); entry.Run != parIdHex(clerk.Run().Id()) || entry.Parent != lead.Name() {
		t.Fatalf("the phone does not name the requesting run: %+v", entry)
	}
	if others := stack.events.of(lead.Id(), func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventApprovalPending }); len(others) != 0 {
		t.Fatal("the clerk's request was also shown as its lead's")
	}
	action := asked.Request.Action.Action
	if asked.Request.Request.GetTainted() || action.GetKind() != uint32(sidecar.SidecarActionAgentConfigWrite) ||
		!slices.Equal(action.GetRepoId(), repoId.Bytes()) || !slices.Equal(asked.Request.Request.GetAgentId(), clerk.Id().Bytes()) {
		t.Fatal("the signed request is not the clerk's own change")
	}
	approveUserRecordAction(ctx, t, approvals, stack.phoneRecord, stack.laptopRecord, gate, approvalId, sdk.SidecarDecisionApprove,
		stack.phone.app.Core().Identity().SidecarId, asked.Request)
	// the change's result is queued for the clerk before its held turn goes on, so one run holds both
	stack.events.await(ctx, t, "the clerk's result", clerk.Id(), 1, func(event *sidecar.HarnessEvent) bool {
		steering := []string{}
		return event.Type == sidecar.HarnessEventQueueUpdate && event.Decode("steering", &steering) &&
			slices.ContainsFunc(steering, func(text string) bool { return strings.Contains(text, "write-guide") })
	})
}

// Holds: a child's child's child is the last to launch nothing, since a launch at the fifth level is refused.
func parChildrenDepth(ctx context.Context, t testing.TB, stack *parStack) {
	t.Helper()
	const depth = 4
	tasks, scripts := make([]string, depth), make([]*computetest.ScriptedModel, depth)
	for level := range depth {
		tasks[level] = stack.canary(fmt.Sprintf("PAR-6 level %d task", level+1))
	}
	launch := func(level int, task string) *computetest.ScriptedToolCall {
		return parCall(t, "launch-next", sidecar.HarnessToolAgentLaunch, map[string]any{"name": fmt.Sprintf("level-%d", level), "model": parModelName,
			"instructions": task, "tools": []string{sidecar.AgentToolWorkPlan, sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait}})
	}
	for level := 1; level < depth; level++ {
		scripts[level-1] = stack.engine.script(t, tasks[level-1], parPlans(t, "Go one level deeper"), parCalls(launch(level+1, tasks[level])),
			parCalls(parCall(t, "wait-next", sidecar.HarnessToolAgentWait, map[string]any{"agent": fmt.Sprintf("level-%d", level+1)})),
			parSays(fmt.Sprintf("Level %d is done.", level)))
	}
	scripts[depth-1] = stack.engine.script(t, tasks[depth-1], parPlans(t, "Go one level deeper"), parCalls(launch(depth+1, "Go one level deeper.")), parSays("Level 4 is done."))
	agent := stack.newAgent(t, "level-1")
	if err := stack.view.Prompt(agent.Id().String(), tasks[0]); err != nil {
		t.Fatal(err)
	}
	stack.events.await(ctx, t, "the first level's answer", agent.Id(), 1, parSaid("Level 1 is done."))
	if result := parToolResult(t, parLastRequest(t, scripts[depth-1]), "launch-next"); !strings.Contains(result, sidecar.HarnessLaunchDepthLimit) {
		t.Fatalf("a launch at the fifth level answered %.200s", result)
	}
	for _, agent := range stack.harness(t).Agents() {
		if agent.Name() == "level-5" {
			t.Fatal("an agent stands at the fifth level")
		}
	}
	for level := depth; 0 < level; level-- {
		stack.closeAgent(t, fmt.Sprintf("level-%d", level))
	}
}

// Dana's list of agents in the terminal shows each child under the agent that launched it.
func (self *parStack) checkTerminalAgents(ctx context.Context, t testing.TB, parent string, children ...string) {
	t.Helper()
	output, err := runUserCliWithoutTty(self.terminal.command(ctx, self.terminal.executable, "agents"))
	if err != nil {
		t.Fatalf("ur agents: %q, %v", output, err)
	}
	lines := strings.Split(string(output), "\n")
	for _, child := range children {
		if !slices.ContainsFunc(lines, func(line string) bool {
			return strings.HasPrefix(line, child+"  ") && strings.Contains(line, "launched by "+parent)
		}) {
			t.Fatalf("ur agents does not show %s as launched by %s: %.600s", child, parent, output)
		}
	}
}
