//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-3's steps.
package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// PAR-3's steps in the local profile, on the file repo of Dana's notes.
func testUserParKeysStore(ctx context.Context, t testing.TB, desk *userParDesk, model string) {
	t.Helper()
	pathTexts := map[string]string{
		"a.txt": desk.canary("the guest list as first written"),
		"b.txt": desk.canary("the menu as first written"),
		"c.txt": desk.canary("the wine as first listed"),
		"d.txt": desk.canary("the cake as first listed"),
	}
	for index := 1; index <= userParDrawnFiles; index++ {
		pathTexts[fmt.Sprintf("draw-%d.txt", index)] = desk.canary(fmt.Sprintf("drawn note %d as first written", index))
	}
	manyIds := []string{}
	for index := 1; index <= 20; index++ {
		manyIds = append(manyIds, fmt.Sprintf("many-%d", index))
		pathTexts[manyIds[index-1]+".txt"] = desk.canary(fmt.Sprintf("note %d of twenty", index))
	}
	repoId := desk.repo(ctx, t, pathTexts)
	versions := desk.versions(ctx, t, repoId, "a.txt", "b.txt", "c.txt", "d.txt")
	agent := desk.laptop.open(ctx, t, "dana-notes", model)
	turn := func(prompt string, calls []*computetest.ScriptedToolCall, answer string) *userParScript {
		desk.private(prompt, answer)
		return desk.planned(t,
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: prompt}, ToolCalls: calls},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, ToolCallId: calls[len(calls)-1].Id}, Text: []string{answer}})
	}

	// Step 1. The write of b.txt lands while the read of a.txt waits on the store, and the write of a.txt waits for it.
	menu, guests := desk.canary("the menu, settled"), desk.canary("the guest list, settled")
	first := turn("Settle my lists.", []*computetest.ScriptedToolCall{
		userParEvsRead("read-a", repoId, "a.txt"), userParEvsWrite("write-b", repoId, "b.txt", menu, versions["b.txt"]), userParEvsWrite("write-a", repoId, "a.txt", guests, versions["a.txt"]),
	}, "Both lists are settled.")
	held := desk.store.hold(ctx, t, repoId, "a.txt")[0]
	defer held.release()
	from := agent.prompt(t, "Settle my lists.")
	held.await(ctx, t)
	events := agent.feed.await(t, "the write of b.txt to end and the write of a.txt to wait", func(events []*sidecar.HarnessEvent) bool {
		return 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, "write-b") && userParWaitOn(events, from, "write-a", "read-a") != nil
	})
	if wait := userParWaitOn(events, from, "write-a", "read-a"); wait.end != nil || 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, "read-a") {
		t.Fatalf("the read of a.txt or the wait on it ended while the store's answer was held\n%s", userParShown(events))
	}
	if b, a := desk.read(ctx, t, repoId, "b.txt"), desk.read(ctx, t, repoId, "a.txt"); b.body != menu || b.info.Version != versions["b.txt"]+1 || a.body != pathTexts["a.txt"] || a.info.Version != versions["a.txt"] {
		t.Fatalf("while the read was held, b.txt stood at version %d and a.txt at %d", b.info.Version, a.info.Version)
	}
	held.release()
	events = agent.settled(t, from)
	checkUserParOrder(t, events, from, "read-a", "write-b", "write-a")
	if call := userParCallOf(t, events, from, "read-a"); call.failed || !strings.Contains(call.text, pathTexts["a.txt"]) || strings.Contains(call.text, guests) {
		t.Fatalf("the held read returned %q", call.text)
	}
	a, b := desk.read(ctx, t, repoId, "a.txt"), desk.read(ctx, t, repoId, "b.txt")
	if a.body != guests || a.info.Version != versions["a.txt"]+1 || a.info.CommitVersion <= b.info.CommitVersion {
		t.Fatalf("a.txt landed at version %d, commit %d, with b.txt at commit %d", a.info.Version, a.info.CommitVersion, b.info.CommitVersion)
	}
	userParResults(t, first.request(t, 1), "read-a", "write-b", "write-a")

	// Step 2, at Dana's terminal. d.txt lands while the store still holds what the write of c.txt reads first, and the
	// second write of c.txt waits for that one.
	wine, cake, moreWine := desk.canary("two cases of red"), desk.canary("one with candles"), desk.canary("three cases of red")
	const listPrompt, listAnswer = "Settle the wine and cake lists.", "The wine and cake lists stand."
	second := turn(listPrompt, []*computetest.ScriptedToolCall{
		userParEvsWrite("write-c", repoId, "c.txt", wine, versions["c.txt"]), userParEvsWrite("write-d", repoId, "d.txt", cake, versions["d.txt"]),
		userParEvsWrite("rewrite-c", repoId, "c.txt", moreWine, versions["c.txt"]+1),
	}, listAnswer)
	writing := desk.store.hold(ctx, t, repoId, "c.txt")[0]
	defer writing.release()
	from = len(agent.feed.shown())
	var output string
	terminal := make(chan error, 1)
	go func() {
		var err error
		output, err = userBotFileTerminalTurn(ctx, desk.laptop.cli, agent.Name(), listPrompt, listAnswer)
		terminal <- err
	}()
	writing.await(ctx, t)
	events = agent.feed.await(t, "the write of d.txt to end and the second write of c.txt to wait", func(events []*sidecar.HarnessEvent) bool {
		return 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, "write-d") && userParWaitOn(events, from, "rewrite-c", "write-c") != nil
	})
	if wait := userParWaitOn(events, from, "rewrite-c", "write-c"); wait.end != nil || 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, "write-c") {
		t.Fatalf("the first write of c.txt or the wait on it ended while the store's answer was held\n%s", userParShown(events))
	}
	if c, d := desk.read(ctx, t, repoId, "c.txt"), desk.read(ctx, t, repoId, "d.txt"); c.body != pathTexts["c.txt"] || d.body != cake {
		t.Fatalf("while the write of c.txt was held, c.txt stood at version %d and d.txt at %d", c.info.Version, d.info.Version)
	}
	writing.release()
	if err := <-terminal; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, sidecar.HarnessToolEvsWrite) {
		t.Fatal("the terminal did not show the writes")
	}
	events = agent.settled(t, from)
	checkUserParOrder(t, events, from, "write-c", "write-d", "rewrite-c")
	c, d := desk.read(ctx, t, repoId, "c.txt"), desk.read(ctx, t, repoId, "d.txt")
	if c.body != moreWine || c.info.Version != versions["c.txt"]+2 || d.body != cake || d.info.Version != versions["d.txt"]+1 {
		t.Fatalf("c.txt landed at version %d and d.txt at %d", c.info.Version, d.info.Version)
	}
	if userParCallOf(t, events, from, "rewrite-c").end < userParCallOf(t, events, from, "write-c").end {
		t.Fatal("the second write of c.txt ended before the first")
	}
	userParResults(t, second.request(t, 1), "write-c", "write-d", "rewrite-c")

	// Also. Twenty reads of twenty files all wait on the store together, so none waited for another.
	manyPaths, manyCalls := []string{}, []*computetest.ScriptedToolCall{}
	for _, id := range manyIds {
		manyPaths = append(manyPaths, id+".txt")
		manyCalls = append(manyCalls, userParEvsRead(id, repoId, id+".txt"))
	}
	many := turn("Read my twenty notes.", manyCalls, "I read all twenty.")
	manyHeld := desk.store.hold(ctx, t, repoId, manyPaths...)
	for _, hold := range manyHeld {
		defer hold.release()
	}
	from = agent.prompt(t, "Read my twenty notes.")
	for _, hold := range manyHeld {
		hold.await(ctx, t)
	}
	// the answers come back in an order of their own
	for _, index := range desk.random.Perm(len(manyHeld)) {
		manyHeld[index].release()
	}
	events = agent.settled(t, from)
	checkUserParOrder(t, events, from, manyIds...)
	for _, id := range manyIds {
		if call := userParCallOf(t, events, from, id); call.failed || !strings.Contains(call.text, pathTexts[id+".txt"]) {
			t.Fatalf("%s returned %q", id, call.text)
		}
	}
	userParResults(t, many.request(t, 1), manyIds...)

	// Also. A read behind a write of its file waits for it, and returns what it wrote.
	music := desk.canary("the band, not the playlist")
	reread := turn("Update the menu and read it back.", []*computetest.ScriptedToolCall{
		userParEvsWrite("write-menu", repoId, "b.txt", music, versions["b.txt"]+1), userParEvsRead("read-menu", repoId, "b.txt"),
	}, "The menu is updated.")
	written := desk.store.hold(ctx, t, repoId, "b.txt")[0]
	defer written.release()
	from = agent.prompt(t, "Update the menu and read it back.")
	written.await(ctx, t)
	agent.feed.await(t, "the read to wait for the write", func(events []*sidecar.HarnessEvent) bool {
		return userParWaitOn(events, from, "read-menu", "write-menu") != nil
	})
	written.release()
	events = agent.settled(t, from)
	checkUserParOrder(t, events, from, "write-menu", "read-menu")
	if call := userParCallOf(t, events, from, "read-menu"); call.failed || !strings.Contains(call.text, music) || strings.Contains(call.text, menu) {
		t.Fatalf("the read behind the write returned %q", call.text)
	}
	userParResults(t, reread.request(t, 1), "write-menu", "read-menu")

	// Also. The support skill's list names no keys, so it is ordered with the reads on both sides of it.
	skilled := turn("Check what support said, between two notes.", []*computetest.ScriptedToolCall{
		userParEvsRead("before", repoId, "c.txt"), {Id: "support", Name: sidecar.HarnessToolSupportList, Arguments: `{}`}, userParEvsRead("after", repoId, "d.txt"),
	}, "Support has said nothing yet.")
	before := desk.store.hold(ctx, t, repoId, "c.txt")[0]
	defer before.release()
	from = agent.prompt(t, "Check what support said, between two notes.")
	before.await(ctx, t)
	events = agent.feed.await(t, "the skill's tool and the read behind it to wait", func(events []*sidecar.HarnessEvent) bool {
		return userParWaitOn(events, from, "support", "before") != nil && (userParWaitOn(events, from, "after", "support") != nil || userParWaitOn(events, from, "after", "before") != nil)
	})
	if wait := userParWaitOn(events, from, "support", "before"); wait.end != nil {
		t.Fatal("the skill's tool ran beside the read before it")
	}
	before.release()
	events = agent.settled(t, from)
	checkUserParOrder(t, events, from, "before", "support", "after")
	if userParCallOf(t, events, from, "support").end < userParCallOf(t, events, from, "before").end ||
		userParCallOf(t, events, from, "after").end < userParCallOf(t, events, from, "support").end {
		t.Fatal("the skill's tool did not run in call order with the reads")
	}
	userParResults(t, skilled.request(t, 1), "before", "support", "after")

	testUserParKeysSeeded(ctx, t, desk, agent, repoId, pathTexts, model)
	desk.outage(ctx, t, repoId, "a.txt")
	runId := agent.Run().Id()
	agent.finish(t)
	desk.laptop.record(ctx, t, runId, model)
}

// The files testUserParKeysSeeded draws from.
const userParDrawnFiles = 4

// Holds. A response of reads and writes the seed drew gives each call what the calls before it in the response left,
// as one at a time would, and no call waits for one that touches another file.
func testUserParKeysSeeded(ctx context.Context, t testing.TB, desk *userParDesk, agent *userParAgent, repoId sidecar.Id, pathTexts map[string]string, model string) {
	t.Helper()
	const callCount = 14
	drawn := func(index int) string { return fmt.Sprintf("draw-%d.txt", index) }
	texts, versions := map[string]string{}, map[string]uint64{}
	for index := 1; index <= userParDrawnFiles; index++ {
		texts[drawn(index)], versions[drawn(index)] = pathTexts[drawn(index)], desk.versions(ctx, t, repoId, drawn(index))[drawn(index)]
	}
	calls, ids, paths, wants := []*computetest.ScriptedToolCall{}, []string{}, map[string]string{}, map[string]string{}
	writes := map[string]bool{}
	for index := 1; index <= callCount; index++ {
		id, path := fmt.Sprintf("draw-%d", index), drawn(1+desk.random.IntN(userParDrawnFiles))
		ids, paths[id] = append(ids, id), path
		if desk.random.IntN(2) == 0 {
			text := desk.canary(fmt.Sprintf("%s as call %d wrote it", path, index))
			calls = append(calls, userParEvsWrite(id, repoId, path, text, versions[path]))
			texts[path], writes[id] = text, true
			versions[path]++
			continue
		}
		calls, wants[id] = append(calls, userParEvsRead(id, repoId, path)), texts[path]
	}
	const prompt = "Work through the drawn notes."
	desk.private(prompt)
	script := desk.planned(t,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: prompt}, ToolCalls: calls},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, ToolCallId: ids[callCount-1]}, Text: []string{"The drawn notes are done."}})
	from := agent.prompt(t, prompt)
	events := agent.settled(t, from)
	checkUserParOrder(t, events, from, ids...)
	for _, id := range ids {
		if call := userParCallOf(t, events, from, id); call.failed || wants[id] != "" && !strings.Contains(call.text, wants[id]) {
			t.Fatalf("seed %d: %s of %s returned %q, want %q", desk.stock.seed, id, paths[id], call.text, wants[id])
		}
	}
	for _, wait := range userParWaitsOf(events, from) {
		if wait.start.Cause != sidecar.HarnessWaitKey {
			continue
		}
		on, _, _ := strings.Cut(strings.TrimPrefix(wait.start.On, "call "), " ")
		if paths[wait.start.CallId] != paths[on] || !writes[wait.start.CallId] && !writes[on] {
			t.Fatalf("seed %d: %s of %s waited for %s of %s", desk.stock.seed, wait.start.CallId, paths[wait.start.CallId], on, paths[on])
		}
	}
	for path, version := range versions {
		if file := desk.read(ctx, t, repoId, path); file.info == nil || file.info.Version != version || file.body != texts[path] {
			t.Fatalf("seed %d: %s did not end at version %d with the last write's text", desk.stock.seed, path, version)
		}
	}
	userParResults(t, script.request(t, 1), ids...)
}

// PAR-3's steps in build1, whose agents run commands beside the file tools.
func testUserParKeysEnclave(ctx context.Context, t testing.TB, desk *userParDesk, model string) {
	t.Helper()
	container := desk.build.container
	pathTexts := map[string]string{
		"go.mod":   "module example.com/build1\n\ngo 1.27\n",
		"main.go":  "package main\n\nfunc main() { println(\"" + desk.canary("build1 says hello") + "\") }\n",
		"notes.md": desk.canary("what build1 is for") + "\n",
	}
	desk.build.clone(ctx, t, desk.build.source(ctx, t, pathTexts), desk.build.container.root)
	agent := desk.build.open(ctx, t, "dana-build1", model)
	read := func(id, path string) *computetest.ScriptedToolCall {
		return &computetest.ScriptedToolCall{Id: id, Name: "read", Arguments: fmt.Sprintf(`{"path":%q}`, path)}
	}

	// Step 3. A command that only reads runs beside the reads, and one that builds holds the next back.
	const checkPrompt, checkAnswer = "Look the repo over, then build and vet it.", "It builds, and vet is quiet."
	desk.private(checkPrompt, checkAnswer)
	check := desk.planned(t,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: checkPrompt},
			ToolCalls: []*computetest.ScriptedToolCall{userParBash("status", "git status", ""), read("read-main", "main.go"), read("read-mod", "go.mod")}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, ToolCallId: "read-mod"},
			ToolCalls: []*computetest.ScriptedToolCall{userParBash("build", "go build ./...", ""), userParBash("vet", "go vet ./...", "")}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, ToolCallId: "vet"}, Text: []string{checkAnswer}})
	status, build, vet := container.hold(t, "git status"), container.hold(t, "go build ./..."), container.hold(t, "go vet ./...")
	from := agent.prompt(t, checkPrompt)
	status.await(ctx, t)
	events := agent.feed.await(t, "both reads to end beside the command", func(events []*sidecar.HarnessEvent) bool {
		return 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, "read-main") && 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, "read-mod")
	})
	if 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, "status") {
		t.Fatalf("git status ended while it was held:\n%s", userParShown(events[from:]))
	}
	status.end(t, 0)
	build.await(ctx, t)
	events = agent.feed.await(t, "go vet to wait for go build", func(events []*sidecar.HarnessEvent) bool { return userParWaitOn(events, from, "vet", "build") != nil })
	if wait := userParWaitOn(events, from, "vet", "build"); wait.end != nil || !slices.Equal(container.running(), []string{"go build ./..."}) {
		t.Fatalf("while go build ran, build1 ran %v", container.running())
	}
	build.end(t, 0)
	vet.await(ctx, t)
	container.run(t, "go build ./...").wait(ctx, t)
	vet.end(t, 0)
	events = agent.settled(t, from)
	checkUserParOrder(t, events, from, "status", "read-main", "read-mod", "build", "vet")
	for id, want := range map[string]string{"status": "nothing to commit", "read-main": "build1 says hello", "read-mod": "module example.com/build1", "build": `"exit_code":0`, "vet": `"exit_code":0`} {
		if call := userParCallOf(t, events, from, id); call.failed || !strings.Contains(call.text, want) {
			t.Fatalf("%s returned %q", id, call.text)
		}
	}
	userParResults(t, check.request(t, 1), "status", "read-main", "read-mod")
	userParResults(t, check.request(t, 2), "build", "vet")

	// Step 4. The command names the one file it writes, so only the read of that file waits for it.
	const copyPrompt, copyAnswer = "Copy the notes and read the copy.", "The copy says the same."
	desk.private(copyPrompt, copyAnswer)
	copied := desk.planned(t,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, UserText: copyPrompt},
			ToolCalls: []*computetest.ScriptedToolCall{read("read-notes", "notes.md"), userParBash("copy", "cat notes.md > copy.md", ""), read("read-copy", "copy.md")}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model, ToolCallId: "read-copy"}, Text: []string{copyAnswer}})
	cat := container.hold(t, "cat notes.md")
	from = agent.prompt(t, copyPrompt)
	cat.await(ctx, t)
	events = agent.feed.await(t, "the read of the notes to end and the read of the copy to wait", func(events []*sidecar.HarnessEvent) bool {
		return 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, "read-notes") && userParWaitOn(events, from, "read-copy", "copy") != nil
	})
	if wait := userParWaitOn(events, from, "read-copy", "copy"); wait.end != nil || userParWaitOn(events, from, "copy", "read-notes") != nil {
		t.Fatal("the read of the copy ran beside the command, or the command waited for the read of the notes")
	}
	cat.end(t, 0)
	events = agent.settled(t, from)
	checkUserParOrder(t, events, from, "read-notes", "copy", "read-copy")
	for _, id := range []string{"read-notes", "read-copy"} {
		if call := userParCallOf(t, events, from, id); call.failed || !strings.Contains(call.text, strings.TrimSpace(pathTexts["notes.md"])) {
			t.Fatalf("%s returned %q", id, call.text)
		}
	}
	userParResults(t, copied.request(t, 1), "read-notes", "copy", "read-copy")
	runId := agent.Run().Id()
	agent.finish(t)
	desk.build.record(ctx, t, runId, model)
}
