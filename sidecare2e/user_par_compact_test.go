//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-10: an agent whose context nears its compaction trigger has its summary prepared beside its work. Each case
// reads files of a known size one a turn, so its context grows by a known step whatever the Harness's own prompt takes.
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
	// a 32K window, the trigger three quarters of it, in a strong harness and a weak one
	parWindowModel, parLeanModel = "local-window-off", "local-lean-off"
	parCompactTrigger            = 24576
	// four fifths of the trigger, past which a summary is prepared
	parCompactAhead = 19660
	// a file's bytes, inside what the model's result cap shows whole: about 3,000 tokens each
	parPageByteCount = 11_800
	parPageTokens    = 3_300
)

// The window's two local models, which differ only in the harness they are measured for.
func parWindowModels() []*sidecar.InferManifestModel {
	lean := parModel("lean", 32*1024)
	lean.HarnessStrength, lean.Measured, lean.MeasuredOn = sidecar.HarnessStrengthWeak, true, "2026-12-14"
	return []*sidecar.InferManifestModel{parModel("window", 32*1024), lean}
}

// One long task: an agent that reads its files in order, then says what it found.
type parLongTask struct {
	ask     string
	pages   []string
	summary string

	view   *sdk.SidecarHarness
	events *parEvents
	agent  sidecar.HarnessAgent
	record *sidecar.SidecarRecord

	model     *computetest.ScriptedModel
	summaries *computetest.ScriptedModel
	// the case's schedule, nil where the task passes none of its checkpoints
	schedule *parStockRun
}

// Writes count files of byteCount into the agent's workspace, each opening and ending with text of its own.
func (self *parLongTask) writePages(t testing.TB, stack *parStack, directory, prefix string, count, byteCount int) {
	t.Helper()
	for i := range count {
		page := stack.canary(fmt.Sprintf("PAR-10 %s page %d", prefix, i+1))
		self.pages = append(self.pages, page)
		body := strings.Builder{}
		body.WriteString(page + " opens\n")
		for line := 0; body.Len() < byteCount-len(page)-8; line++ {
			fmt.Fprintf(&body, "%s line %04d of the page\n", prefix, line)
		}
		body.WriteString(page + " ends\n")
		if err := os.WriteFile(filepath.Join(directory, fmt.Sprintf("%s-%d.txt", prefix, i+1)), []byte(body.String()), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// The turn that reads page number i, from one.
func parReads(t testing.TB, prefix string, i int) *computetest.ScriptedTurn {
	return parCalls(parCall(t, fmt.Sprintf("%s-read-%d", prefix, i), "read", map[string]any{"path": fmt.Sprintf("%s-%d.txt", prefix, i)}))
}

// How many of the task's pages a request holds whole.
func (self *parLongTask) held(request *sidecar.InferRequest) []int {
	held := []int{}
	for i, page := range self.pages {
		if parCountIn(request, page+" opens") == 1 && parCountIn(request, page+" ends") == 1 {
			held = append(held, i+1)
		}
	}
	return held
}

// The compaction events the app showed, in order.
func (self *parLongTask) compactions() []*sidecar.HarnessEvent {
	return self.events.of(self.agent.Id(), func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventCompactionStart || event.Type == sidecar.HarnessEventCompactionEnd
	})
}

// The agent's waits on its prepared summary.
func (self *parLongTask) summaryWaits(phase string) []*sidecar.HarnessEvent {
	return self.events.of(self.agent.Id(), parWaitsOnSummary(phase))
}

// Whether an event says that the agent waits on its prepared summary in phase.
func parWaitsOnSummary(phase string) func(event *sidecar.HarnessEvent) bool {
	return func(event *sidecar.HarnessEvent) bool {
		record := &sidecar.HarnessWaitRecord{}
		return event.Type == sidecar.HarnessEventWait && event.Decode("wait", record) && record.Phase == phase && record.On == "the prepared summary"
	}
}

// The agent's signed run, as its own device reads it back.
func (self *parLongTask) signed(ctx context.Context, t testing.TB, stack *parStack) *sidecar.SessionRunView {
	t.Helper()
	view, err := self.openSigned(ctx, stack)
	if err != nil {
		t.Fatalf("open %s's signed run: %v", self.agent.Name(), err)
	}
	return view
}

// The run as its signed record has it.
func (self *parLongTask) openSigned(ctx context.Context, stack *parStack) (*sidecar.SessionRunView, error) {
	if err := flushCaseRecord(ctx, self.record); err != nil {
		return nil, err
	}
	return self.record.SessionReader().Open(ctx, stack.vaultId, self.agent.Run().Id())
}

// A summary's one turn, with the tokens the engine counted for it, which its call records.
func parSummarizes(summary string) *computetest.ScriptedTurn {
	turn := parSays(summary)
	turn.Usage = &sidecar.InferUsage{InputTokens: 19_000, OutputTokens: 120}
	return turn
}

// Waits until the summary call's usage is on the record, which follows its last word.
func (self *parLongTask) awaitSummary(ctx context.Context, t testing.TB, stack *parStack) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the prepared summary's usage", func(ctx context.Context) (bool, error) {
		view, err := self.openSigned(ctx, stack)
		if ctx.Err() != nil {
			// the wait's own end, which it reports
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(view.Nodes, func(node *sidecar.SessionReadNode) bool {
			usage := struct {
				Kind string `json:"kind"`
			}{}
			return node.Body != nil && node.Body.GetType() == uint32(sidecar.SessionNodeUsage) &&
				json.Unmarshal(node.Body.GetItem(), &usage) == nil && usage.Kind == "compaction"
		}), nil
	})
}

// The pages the summary's own call read, which is as many as the agent had read when it was prepared.
func (self *parLongTask) summarized(t testing.TB) int {
	t.Helper()
	calls := self.summaries.Calls()
	if len(calls) != 1 {
		t.Fatalf("the summary was asked for %d times, want once", len(calls))
	}
	held := self.held(calls[0].Request)
	for i, page := range held {
		if page != i+1 {
			t.Fatalf("the summary's call read pages %v, want every page so far", held)
		}
	}
	return len(held)
}

// The context a compaction replaced and left, in tokens, as the one compaction the app showed says.
func (self *parLongTask) compacted(t testing.TB) (before, after int64) {
	t.Helper()
	shown := self.compactions()
	result := struct {
		TokensBefore int64 `json:"tokensBefore"`
		TokensAfter  int64 `json:"estimatedTokensAfter"`
	}{}
	if len(shown) != 2 || shown[0].Type != sidecar.HarnessEventCompactionStart || shown[1].Type != sidecar.HarnessEventCompactionEnd ||
		!shown[1].Decode("result", &result) {
		t.Fatalf("the phone showed %d compaction events, want one start and its end", len(shown))
	}
	return result.TokensBefore, result.TokensAfter
}

// Whether a node of the signed run puts summary into the agent's context. The summary call's own answer, kept beside the
// path under the call's receipt, holds the same words and is not it.
func parInstallsSummary(nodeType uint32, item []byte, summary string) bool {
	message := struct {
		CustomType string `json:"customType"`
	}{}
	return nodeType == uint32(sidecar.SessionNodeCustomMessage) && strings.Contains(string(item), summary) &&
		json.Unmarshal(item, &message) == nil && message.CustomType == "ur-harness-compaction-summary"
}

// In the signed run the summary stands on a branch of its own (§24.4): no page is above it, and every page read since it
// was prepared is below it, whole. The pages it took the place of stay beside it (checkRecord).
func (self *parLongTask) checkBranch(ctx context.Context, t testing.TB, stack *parStack, prepared, read int) {
	t.Helper()
	type place struct {
		parent string
		item   string
	}
	nodes, order, summary := map[string]*place{}, []string{}, ""
	view := self.signed(ctx, t, stack)
	for _, node := range view.Nodes {
		if node.Body == nil {
			t.Fatal("the phone's own signed run has a node it does not hold")
		}
		item := node.Body.GetItem()
		if sameAs := node.Body.GetSameAs(); len(sameAs) != 0 {
			nodeId, err := sidecar.IdFromBytes(sameAs)
			if err != nil {
				t.Fatal(err)
			}
			named, held := view.Node(nodeId)
			if !held || named.Body == nil {
				t.Fatal("a node of the signed run repeats one it does not hold")
			}
			item = named.Body.GetItem()
		}
		nodeId := string(node.Body.GetNodeId())
		nodes[nodeId] = &place{parent: string(node.Body.GetParentNodeId()), item: string(item)}
		order = append(order, nodeId)
		if parInstallsSummary(node.Body.GetType(), item, self.summary) {
			if summary != "" {
				t.Fatal("the signed run keeps the summary on two branches")
			}
			summary = nodeId
		}
	}
	if summary == "" {
		t.Fatal("the signed run keeps no branch with the summary")
	}
	// the pages on the way from a node up to the root, and whether the summary is on it too
	above := func(nodeId string) (pages []int, passed bool) {
		for at := nodes[nodeId]; at != nil; at = nodes[at.parent] {
			for i, page := range self.pages {
				if strings.Contains(at.item, page+" opens") && strings.Contains(at.item, page+" ends") {
					pages = append(pages, i+1)
				}
			}
			passed = passed || at == nodes[summary]
		}
		return pages, passed
	}
	if pages, _ := above(summary); len(pages) != 0 {
		t.Fatalf("the summary hangs below pages %v, which it took the place of", pages)
	}
	for _, nodeId := range slices.Backward(order) {
		pages, passed := above(nodeId)
		if !passed || nodeId == summary {
			continue
		}
		for page := prepared + 1; page <= read; page++ {
			if count := len(slices.DeleteFunc(slices.Clone(pages), func(held int) bool { return held != page })); count != 1 {
				t.Fatalf("the summary's branch ends below pages %v, want page %d, read since page %d, once", pages, page, prepared)
			}
		}
		return
	}
	t.Fatal("nothing follows the summary on its branch")
}

// The swapped request holds the summary once with the person's words and what the record shows was read, none of the
// pages it replaced, and every page read since it was prepared whole.
func (self *parLongTask) checkSwapped(t testing.TB, request *sidecar.InferRequest, prefix string, prepared, read int) {
	t.Helper()
	if count := parCountIn(request, self.summary); count != 1 {
		t.Fatalf("the request past the trigger holds the summary %d times", count)
	}
	for _, message := range request.Messages {
		if message != nil && strings.Contains(message.Text(), self.summary) {
			text := message.Text()
			if !strings.Contains(text, "The person's words\n") || !strings.Contains(text, self.ask) ||
				!strings.Contains(text, "Files touched and commands run") || !strings.Contains(text, "read "+prefix+"-1.txt") {
				t.Fatalf("the summary lacks its fixed sections:\n%.2000s", text)
			}
		}
	}
	held := self.held(request)
	for i := prepared + 1; i <= read; i++ {
		if !slices.Contains(held, i) {
			t.Fatalf("page %d, read since the summary was prepared at %d, is not whole in the request: %v", i, prepared, held)
		}
	}
	for i, page := range held {
		if page != read-len(held)+1+i {
			t.Fatalf("the request holds pages %v whole, not the newest in order", held)
		}
	}
	if slices.Contains(held, 1) || parCountIn(request, self.pages[0]) != 0 {
		t.Fatal("the summary did not take the place of the oldest page")
	}
}

// The record keeps every page and the summary, whatever the context gave up.
func (self *parLongTask) checkRecord(ctx context.Context, t testing.TB, stack *parStack) {
	t.Helper()
	pages, summaries := map[int]bool{}, 0
	for _, node := range self.signed(ctx, t, stack).Nodes {
		if node.Body == nil {
			continue
		}
		item := string(node.Body.GetItem())
		if node.Body.GetType() == uint32(sidecar.SessionNodeMessage) {
			for i, page := range self.pages {
				if strings.Contains(item, page+" opens") && strings.Contains(item, page+" ends") {
					pages[i+1] = true
				}
			}
		}
		if self.summary != "" && parInstallsSummary(node.Body.GetType(), node.Body.GetItem(), self.summary) {
			summaries++
		}
	}
	if read := len(self.model.Calls()) - 1; len(pages) < min(read, len(self.pages)) {
		t.Fatalf("the signed run keeps %d of the pages read", len(pages))
	}
	if self.summary != "" && summaries == 0 {
		t.Fatal("the signed run keeps no summary")
	}
}

// Opens the phone's own Harness and an agent of the 32K model that may read.
func parPhoneTask(t testing.TB, stack *parStack, view *sdk.SidecarHarness, events *parEvents, name string) *parLongTask {
	t.Helper()
	agentId, err := view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q,"tools":["read"]}`, name, parWindowModel))
	if err != nil {
		t.Fatalf("open %s on the phone: %v", name, err)
	}
	return &parLongTask{ask: stack.canary("PAR-10 " + name + " prompt"), view: view, events: events, record: stack.phoneRecord,
		agent: userBotFileAgent(t, stack.phone.app.Core(), agentId)}
}

// Steps 1 and 2: the summary is prepared beside the work and swapped in at the trigger, no request waiting on it.
func parSummaryAhead(ctx context.Context, t testing.TB, stack *parStack, task *parLongTask, directory string) {
	t.Helper()
	const prefix, count = "ahead", 9
	task.summary = stack.canary("PAR-10 prepared summary")
	task.writePages(t, stack, directory, prefix, count, parPageByteCount)
	holds := []*computetest.ScriptedStall{}
	for i := 1; i <= count; i++ {
		turn, hold := parHeld(parReads(t, prefix, i))
		defer hold.Release()
		holds = append(holds, hold)
		task.model = stack.engine.script(t, task.ask, turn)
	}
	stack.engine.script(t, task.ask, parSays("Every page is read."))
	summary, summaryHeld := parHeld(parSummarizes(task.summary))
	defer summaryHeld.Release()
	task.summaries = stack.engine.script(t, parSummaryOf(task.ask), summary)

	if err := task.view.Prompt(task.agent.Id().String(), "Read every page in order. "+task.ask); err != nil {
		t.Fatal(err)
	}
	// each request is held in turn, so what the app shows before it was decided before it
	prepared, swapped, next := 0, 0, 0
	for ; prepared == 0 && next < count; next++ {
		awaitParStall(ctx, t, holds[next], fmt.Sprintf("request %d", next+1))
		if len(task.summaries.Calls()) == 1 {
			prepared = next
			task.events.await(ctx, t, "the compaction's start", task.agent.Id(), 1, func(event *sidecar.HarnessEvent) bool {
				return event.Type == sidecar.HarnessEventCompactionStart
			})
			// the summary's call and the agent's next request are both at the model now
			awaitParStall(ctx, t, summaryHeld, "the summary's call")
			if len(task.compactions()) != 1 {
				t.Fatal("the compaction ended before its summary")
			}
			summaryHeld.Release()
			task.awaitSummary(ctx, t, stack)
		}
		holds[next].Release()
	}
	task.schedule.checkpoint(ctx, t, stack, func() {
		for ; next < count; next++ {
			awaitParStall(ctx, t, holds[next], fmt.Sprintf("request %d", next+1))
			if swapped == 0 && parCountIn(parLastRequest(t, task.model), task.summary) == 1 {
				swapped = next
			}
			holds[next].Release()
		}
		task.events.await(ctx, t, "the phone's last answer", task.agent.Id(), 1, parSaid("Every page is read."))
	})
	if err := task.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if prepared == 0 || swapped <= prepared {
		t.Fatalf("the summary was prepared after page %d and swapped in after page %d", prepared, swapped)
	}
	before, after := task.compacted(t)
	if before <= parCompactTrigger || parCompactTrigger+parPageTokens < before || parCompactTrigger <= after {
		t.Fatalf("the summary was swapped in at %d tokens, leaving %d, want at the first request past %d", before, after, parCompactTrigger)
	}
	// each page between adds a known step, so what the context held as the summary was prepared is known to within one
	since := int64(swapped - prepared)
	if before-since*parPageByteCount/4 <= parCompactAhead || parCompactAhead < before-(since+1)*parPageTokens {
		t.Fatalf("the summary was prepared %d pages before the context's %d tokens, want at the first request past %d", since, before, parCompactAhead)
	}
	if pages := task.summarized(t); pages != prepared {
		t.Fatalf("the summary's call read %d pages, want the %d of the request beside it", pages, prepared)
	}
	task.checkSwapped(t, task.model.Calls()[swapped].Request, prefix, prepared, swapped)
	if len(task.summaryWaits(sidecar.HarnessWaitPhaseStart)) != 0 {
		t.Fatal("a request waited on the summary with no refusal")
	}
	task.checkRecord(ctx, t, stack)
	task.checkBranch(ctx, t, stack, prepared, count)
}

// Step 3: with its summary held, the agent goes on past the trigger until the provider refuses a request as too
// large, and only then waits for it.
func parSummaryHeld(ctx context.Context, t testing.TB, stack *parStack, task *parLongTask, directory string) {
	t.Helper()
	// eight pages are past the trigger and nine still under the window
	const prefix, count = "held", 9
	task.summary = stack.canary("PAR-10 late summary")
	task.writePages(t, stack, directory, prefix, count, parPageByteCount)
	for i := 1; i <= count; i++ {
		task.model = stack.engine.script(t, task.ask, parReads(t, prefix, i))
	}
	stack.engine.script(t, task.ask,
		&computetest.ScriptedTurn{Fail: &sidecar.InferError{Code: sidecar.InferErrorContextLength, Message: "the request is too large for the model"}},
		parSays("Every held page is read."))
	summary, summaryHeld := parHeld(parSummarizes(task.summary))
	defer summaryHeld.Release()
	task.summaries = stack.engine.script(t, parSummaryOf(task.ask), summary)

	if err := task.view.Prompt(task.agent.Id().String(), "Read every page in order. "+task.ask); err != nil {
		t.Fatal(err)
	}
	task.events.await(ctx, t, "the wait on the summary", task.agent.Id(), 1, parWaitsOnSummary(sidecar.HarnessWaitPhaseStart))
	calls := task.model.Calls()
	if len(calls) != count+1 || len(task.summaryWaits(sidecar.HarnessWaitPhaseStart)) != 1 {
		t.Fatalf("the agent waited after %d requests, want after the refusal of request %d", len(calls), count+1)
	}
	// the request before the refused one was past the trigger already, whole and with no summary
	if held := task.held(calls[count-1].Request); len(held) != count-1 || parCountIn(calls[count-1].Request, task.summary) != 0 {
		t.Fatalf("the request past the trigger held %d whole pages, want %d", len(held), count-1)
	}
	task.schedule.checkpoint(ctx, t, stack, func() {
		summaryHeld.Release()
		task.events.await(ctx, t, "the answer after the wait", task.agent.Id(), 1, parSaid("Every held page is read."))
	})
	if err := task.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	// the request before the refused one held a page less, and was past the trigger already
	if before, _ := task.compacted(t); before-parPageTokens <= parCompactTrigger {
		t.Fatalf("the refused request held %d tokens, so the one before it was not past %d", before, parCompactTrigger)
	}
	prepared := task.summarized(t)
	if count-1 <= prepared {
		t.Fatalf("the summary was prepared only after page %d", prepared)
	}
	task.checkSwapped(t, parLastRequest(t, task.model), prefix, prepared, count)
	task.checkRecord(ctx, t, stack)
	task.checkBranch(ctx, t, stack, prepared, count)
}

// Also: where clearing the older results is enough, nothing is summarized, and at the trigger only they are cleared.
func parClearsAlone(ctx context.Context, t testing.TB, stack *parStack, task *parLongTask, directory string) {
	t.Helper()
	const prefix, count, kept = "clear", 24, 5
	task.writePages(t, stack, directory, prefix, count, 4_000)
	for i := 1; i <= count; i++ {
		task.model = stack.engine.script(t, task.ask, parReads(t, prefix, i))
	}
	stack.engine.script(t, task.ask, parSays("Every small page is read."))
	if err := task.view.Prompt(task.agent.Id().String(), "Read every page in order. "+task.ask); err != nil {
		t.Fatal(err)
	}
	task.events.await(ctx, t, "the answer after the clearing", task.agent.Id(), 1, parSaid("Every small page is read."))
	if err := task.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if shown := task.compactions(); len(shown) != 0 {
		t.Fatalf("clearing alone showed %d compaction events", len(shown))
	}
	final := parLastRequest(t, task.model)
	held := task.held(final)
	for i := count - kept + 1; i <= count; i++ {
		if !slices.Contains(held, i) {
			t.Fatalf("page %d of the newest %d was cleared: %v", i, kept, held)
		}
	}
	if slices.Contains(held, 1) || parCountIn(final, "Use result_read with id") == 0 {
		t.Fatal("the oldest results were not cleared to their record's pointers")
	}
	task.checkRecord(ctx, t, stack)
}

// Also: in a weak harness the agent trims its own context, and compaction ahead stands behind it.
func parLeanTrims(ctx context.Context, t testing.TB, stack *parStack) {
	t.Helper()
	const prefix, count, trimmed = "lean", 12, 3
	agentId, err := stack.view.NewAgent(fmt.Sprintf(`{"name":"lean","model":%q,"tools":["read","context_edit"]}`, parLeanModel))
	if err != nil {
		t.Fatalf("open lean in the desktop app: %v", err)
	}
	agent := userBotFileAgent(t, stack.laptop.Sidecar(), agentId)
	task := &parLongTask{ask: stack.canary("PAR-10 lean prompt"), summary: stack.canary("PAR-10 lean summary"), view: stack.view,
		events: stack.events, record: stack.laptopRecord, agent: agent}
	// the laptop's one agent now, in a workspace of its own
	task.writePages(t, stack, userAgentWorkspace(t, stack.laptop.Sidecar(), agent.Id()), prefix, count, parPageByteCount)
	ids := []string{}
	for i := 1; i <= trimmed+1; i++ {
		task.model = stack.engine.script(t, task.ask, parReads(t, prefix, i))
		ids = append(ids, fmt.Sprintf("%s-read-%d", prefix, i))
	}
	stack.engine.script(t, task.ask, parCalls(parCall(t, "trim", "context_edit", map[string]any{"op": "drop", "ids": ids[:trimmed]})))
	for i := trimmed + 2; i <= count; i++ {
		stack.engine.script(t, task.ask, parReads(t, prefix, i))
	}
	stack.engine.script(t, task.ask, parSays("Every lean page is read."))
	task.summaries = stack.engine.script(t, parSummaryOf(task.ask), parSummarizes(task.summary))
	stack.runTerminal(ctx, t, "lean", "Read every page in order. "+task.ask, "Every lean page is read.")
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	// the request after the trim holds the newest page alone, with no summary made for it
	after := task.model.Calls()[trimmed+2].Request
	if held := task.held(after); !slices.Equal(held, []int{trimmed + 1}) || parCountIn(after, task.summary) != 0 {
		t.Fatalf("after context_edit the agent holds pages %v", held)
	}
	final := parLastRequest(t, task.model)
	if parCountIn(final, task.summary) != 1 || !slices.Contains(task.held(final), count) || len(task.summaryWaits(sidecar.HarnessWaitPhaseStart)) != 0 {
		t.Fatal("compaction ahead did not stand behind the agent's own trimming")
	}
	task.checkRecord(ctx, t, stack)
	stack.closeAgent(t, "lean")
}

// Types one prompt to an open agent in ur harness and leaves once it is answered.
func (self *parStack) runTerminal(ctx context.Context, t testing.TB, name, prompt, answer string) string {
	t.Helper()
	terminal := self.openTerminal(ctx, t, "harness", "--agent="+name)
	terminal.await(ctx, t, "Type to prompt")
	terminal.send(t, prompt)
	terminal.await(ctx, t, answer)
	terminal.await(ctx, t, "$0.00 this run")
	terminal.send(t, "/quit")
	return terminal.finish(ctx, t)
}
