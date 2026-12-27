//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-4's steps.
package sidecare2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// PAR-4's steps for one agent whose workspace holds Sam's clone of the notes.
func testUserParEarlyReads(ctx context.Context, t testing.TB, desk *userParDesk, repoId sidecar.Id, pathTexts map[string]string,
	strength sidecar.HarnessStrength, model string) {
	t.Helper()
	agent := desk.laptop.open(ctx, t, "sam-notes-"+string(strength), model)
	if held := sidecar.HarnessAgentStrength(agent.HarnessAgent); held != strength {
		t.Fatalf("the agent runs in the %s harness, want %s", held, strength)
	}
	desk.laptop.git.run("clone", "--quiet", "ur://"+desk.laptop.git.label+"/id:"+repoId.String(), filepath.Join(agent.workspace, "notes"))
	read := func(id, path string) *computetest.ScriptedToolCall {
		return &computetest.ScriptedToolCall{Id: id, Name: "read", Arguments: fmt.Sprintf(`{"path":%q}`, path)}
	}
	write := func(id, path, text string) *computetest.ScriptedToolCall {
		return &computetest.ScriptedToolCall{Id: id, Name: "write", Arguments: fmt.Sprintf(`{"path":%q,"content":%q}`, path, text)}
	}
	const wrote = "Successfully wrote"
	// only the strong harness asks for a plan before a first write
	script := desk.script
	if strength == sidecar.HarnessStrengthStrong {
		script = desk.planned
	}

	// Step 1. The read runs while the response is still coming, the write only once it ended.
	const planPrompt, planAnswer = "Copy my plan into a new note.", "The new note holds your plan."
	desk.private(planPrompt, planAnswer)
	copied := "The plan, copied: " + pathTexts["a.md"]
	early := read("read-a", "notes/a.md")
	for _, delta := range desk.pieces(strings.Repeat("I'm reading the plan before I write the note. ", 46)) {
		early.Text = append(early.Text, delta)
	}
	stall := computetest.NewScriptedStall(1 + len(early.Text))
	defer stall.Release()
	plan := script(t,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: planPrompt}, Stall: stall,
			ToolCalls: []*computetest.ScriptedToolCall{early, write("write-b", "notes/b.md", copied)}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, ToolCallId: "write-b", ToolResultText: wrote}, Text: []string{planAnswer}})
	if strength == sidecar.HarnessStrengthStrong {
		desk.leaves(t, agent, "notes", "b.md")
	}
	from := agent.prompt(t, planPrompt)
	events := agent.feed.await(t, "the held response's read to start and end", func(events []*sidecar.HarnessEvent) bool {
		return 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, "read-a")
	})
	if held := userParCallOf(t, events, from, "read-a"); held.failed || !strings.Contains(held.text, strings.TrimSpace(pathTexts["a.md"])) {
		t.Fatalf("the early read returned %q", held.text)
	}
	if 0 <= userParResponseEnd(events, from, "read-a") || 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionStart, "write-b") {
		t.Fatal("the response or its write went on while the stream was held")
	}
	if _, err := os.Stat(filepath.Join(agent.workspace, "notes", "b.md")); !os.IsNotExist(err) {
		t.Fatalf("the write took effect before the response ended: %v", err)
	}
	stall.Release()
	events = agent.settled(t, from)
	ended := userParResponseEnd(events, from, "write-b")
	if call := userParCallOf(t, events, from, "read-a"); ended <= call.end {
		t.Fatal("the read did not end before the response did")
	}
	if call := userParCallOf(t, events, from, "write-b"); call.failed || call.start <= ended {
		t.Fatalf("the write began at %d, before the response ended at %d", call.start, ended)
	}
	userRestoreCheckFile(t, filepath.Join(agent.workspace, "notes"), "b.md", copied)
	results := userParResults(t, plan.request(t, 1), "read-a", "write-b")
	if !strings.Contains(results[0].Text(), strings.TrimSpace(pathTexts["a.md"])) || !strings.Contains(results[1].Text(), wrote) {
		t.Fatal("the next request did not carry the early read's result and the write's")
	}

	// Step 2, at Sam's terminal. No read behind a write starts early, and the one of the same note returns what was written.
	const seedPrompt, seedAnswer = "Update the seeds and read them back.", "The seeds are updated."
	desk.private(seedPrompt, seedAnswer)
	seeds := desk.canary("the seeds as "+string(strength)+" listed them again") + "\n"
	behind := script(t,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: seedPrompt},
			ToolCalls: []*computetest.ScriptedToolCall{write("write-c", "notes/c.md", seeds), read("read-c", "notes/c.md"), read("read-d", "notes/d.md")}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, ToolCallId: "read-d"}, Text: []string{seedAnswer}})
	from = len(agent.feed.shown())
	output := runUserBotFileTerminal(ctx, t, desk.laptop.cli, agent.Name(), seedPrompt, seedAnswer)
	if !strings.Contains(output, "read") || !strings.Contains(output, "write") {
		t.Fatal("the terminal did not show the calls")
	}
	events = agent.settled(t, from)
	ended = userParResponseEnd(events, from, "write-c")
	written, reread, other := userParCallOf(t, events, from, "write-c"), userParCallOf(t, events, from, "read-c"), userParCallOf(t, events, from, "read-d")
	if !(ended < written.start && written.start < reread.start && reread.start < other.start) {
		t.Fatalf("the calls started at %d, %d and %d, with the response ended at %d", written.start, reread.start, other.start, ended)
	}
	if written.failed || reread.failed || other.failed || reread.end < written.end || !strings.Contains(reread.text, strings.TrimSpace(seeds)) ||
		strings.Contains(reread.text, strings.TrimSpace(pathTexts["c.md"])) || !strings.Contains(other.text, strings.TrimSpace(pathTexts["d.md"])) {
		t.Fatalf("the read behind the write returned %q", reread.text)
	}
	userParResults(t, behind.request(t, 1), "write-c", "read-c", "read-d")

	// Step 3. A response cut at the output limit runs nothing, and the model learns nothing from the read that had run.
	const cutPrompt, cutAnswer = "Write the long summary of my plan.", "I'll write the summary in two parts."
	desk.private(cutPrompt, cutAnswer)
	const cutNote = "output token limit"
	cut := desk.script(t,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: cutPrompt},
			ToolCalls: []*computetest.ScriptedToolCall{read("cut-read", "notes/a.md"),
				{Id: "cut-write", Name: "write", Arguments: `{"path":"notes/summary.md","content":"The summary starts wi`}},
			Usage: &sidecar.InferUsage{InputTokens: 90, OutputTokens: uint64(userParMaxOutput(t, desk, model))}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, ToolCallId: "cut-write", ToolResultText: cutNote}, Text: []string{cutAnswer}})
	from = agent.prompt(t, cutPrompt)
	events = agent.settled(t, from)
	if call := userParCallOf(t, events, from, "cut-read"); userParResponseEnd(events, from, "cut-read") <= call.start {
		t.Fatal("the cut response's read did not start early")
	}
	if call := userParCallOf(t, events, from, "cut-write"); !call.failed || !strings.Contains(call.text, cutNote) {
		t.Fatalf("the cut write reported %q", call.text)
	}
	if _, err := os.Stat(filepath.Join(agent.workspace, "notes", "summary.md")); !os.IsNotExist(err) {
		t.Fatalf("a call of a cut response took effect: %v", err)
	}
	for _, result := range userParResults(t, cut.request(t, 1), "cut-read", "cut-write") {
		if !strings.Contains(result.Text(), cutNote) || strings.Contains(result.Text(), strings.TrimSpace(pathTexts["a.md"])) {
			t.Fatalf("the next request carried %q for %s", result.Text(), result.ToolCallId)
		}
	}

	// Also. Each of five reads starts as its own arguments complete.
	const listPrompt, listAnswer = "Read all five lists.", "I read the five lists."
	desk.private(listPrompt, listAnswer)
	lists := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: listPrompt}}
	listIds := []string{}
	for index := 1; index <= 5; index++ {
		listIds = append(listIds, fmt.Sprintf("list-%d", index))
		lists.ToolCalls = append(lists.ToolCalls, read(listIds[index-1], fmt.Sprintf("notes/list-%d.md", index)))
	}
	// the stream holds inside the arguments of one call: those before it have started, and it hasn't
	partial := 1 + desk.random.IntN(4)
	arguments := lists.ToolCalls[partial].Arguments
	lists.ToolCalls[partial].ArgumentDeltas = []string{arguments[:8], arguments[8:]}
	lists.Stall = computetest.NewScriptedStall(partial + 1)
	defer lists.Stall.Release()
	listed := desk.script(t, lists,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, ToolCallId: listIds[4]}, Text: []string{listAnswer}})
	from = agent.prompt(t, listPrompt)
	agent.feed.await(t, "the reads whose arguments are complete to end", func(events []*sidecar.HarnessEvent) bool {
		return !slices.ContainsFunc(listIds[:partial], func(id string) bool {
			return userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, id) < 0
		})
	})
	lists.Stall.Release()
	events = agent.settled(t, from)
	ended, previous := userParResponseEnd(events, from, listIds[0]), from
	for index, id := range listIds {
		call := userParCallOf(t, events, from, id)
		if call.failed || call.start < previous || ended <= call.start || !strings.Contains(call.text, strings.TrimSpace(pathTexts[id+".md"])) {
			t.Fatalf("read %d of five started at %d, with the response ended at %d", index+1, call.start, ended)
		}
		previous = call.start
	}
	userParResults(t, listed.request(t, 1), listIds...)

	// Holds. A call to a tool the agent lacks never runs, and no call after it starts early.
	const lackPrompt, lackAnswer = "Print my plan.", "I have no way to print it."
	desk.private(lackPrompt, lackAnswer)
	lacked := desk.script(t,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: lackPrompt},
			ToolCalls: []*computetest.ScriptedToolCall{{Id: "lacked", Name: "notes_print", Arguments: `{"path":"notes/a.md"}`}, read("read-after", "notes/d.md")}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, ToolCallId: "read-after"}, Text: []string{lackAnswer}})
	from = agent.prompt(t, lackPrompt)
	events = agent.settled(t, from)
	ended = userParResponseEnd(events, from, "lacked")
	refused, after := userParCallOf(t, events, from, "lacked"), userParCallOf(t, events, from, "read-after")
	if !refused.failed || refused.start <= ended || after.failed || after.start <= ended {
		t.Fatalf("the refused call started at %d and the read after it at %d, with the response ended at %d", refused.start, after.start, ended)
	}
	userParResults(t, lacked.request(t, 1), "lacked", "read-after")

	desk.laptop.keep(t, filepath.Join(agent.workspace, "notes"), "Sam", "Keep the garden's notes")
	runId := agent.Run().Id()
	agent.finish(t)
	checkUserParEarlyRecord(ctx, t, desk.laptop, runId, model, append([]string{"read-a", "cut-read"}, listIds...), "cut-read", strings.TrimSpace(pathTexts["a.md"]))
}

// The most tokens one answer of model holds, as the catalog gives it.
func userParMaxOutput(t testing.TB, desk *userParDesk, model string) int64 {
	t.Helper()
	for _, entry := range desk.model.Manifest().Models {
		if userParDeskModelName(entry.Model) == model {
			return entry.MaxOutput
		}
	}
	t.Fatalf("the catalog has no %s", model)
	return 0
}

// The witness opens the signed run. Each early read was journaled on its own before its response, and the one of the
// cut response kept its result aside, where no request reads it.
func checkUserParEarlyRecord(ctx context.Context, t testing.TB, machine *userParMachine, runId sidecar.Id, model string, earlyIds []string, cutId, cutText string) {
	t.Helper()
	view := machine.record(ctx, t, runId, model)
	type kept struct {
		seq  uint64
		node sidecar.Id
	}
	pendingIds, responseSeqs, resultCounts := map[string]kept{}, map[string]uint64{}, map[string]int{}
	aside := 0
	for _, node := range view.Nodes {
		if node.Body == nil || node.Body.GetType() != uint32(sidecar.SessionNodeMessage) {
			continue
		}
		message := userBotFileSignedMessage(t, node)
		nodeId, err := sidecar.IdFromBytes(node.Body.GetNodeId())
		if err != nil {
			t.Fatal(err)
		}
		switch message.Role() {
		case sidecar.HarnessPiRoleAssistant:
			for _, call := range message.ToolCalls() {
				if message.StopReason() == sidecar.HarnessPiStopPending {
					if _, found := pendingIds[call.Id]; found || len(message.ToolCalls()) != 1 {
						t.Fatalf("the record journaled %s twice ahead of its response", call.Id)
					}
					pendingIds[call.Id] = kept{seq: node.Seq, node: nodeId}
				} else {
					responseSeqs[call.Id] = node.Seq
				}
			}
		case sidecar.HarnessPiRoleToolResult:
			resultCounts[message.ToolCallId()]++
			if message.ToolCallId() == cutId && !message.IsError() {
				parentId, err := sidecar.IdFromBytes(node.Body.GetParentNodeId())
				if err != nil || parentId != pendingIds[cutId].node || !strings.Contains(message.Text(), cutText) {
					t.Fatalf("the cut read's result was not kept beside its own call: %v", err)
				}
				aside++
			}
		}
	}
	for _, id := range earlyIds {
		pending, found := pendingIds[id]
		if !found || responseSeqs[id] <= pending.seq {
			t.Fatalf("%s started without a journaled call of its own", id)
		}
	}
	if len(pendingIds) != len(earlyIds) || aside != 1 || resultCounts[cutId] != 2 {
		t.Fatalf("the record holds %d early calls, want %d, and the cut read's result %d times aside", len(pendingIds), len(earlyIds), aside)
	}
	for id, count := range resultCounts {
		if id != cutId && count != 1 {
			t.Fatalf("the record holds %d results of %s", count, id)
		}
	}
}
