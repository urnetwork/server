//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-3: the history of a run is rewritten only at its planned breaks. Dana's agent runs in her device's own Harness
// on a signed TEE model whose seller records every request's bytes (user_cache_run_fixture_test.go).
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
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The turn the token is pasted at and the one it is confirmed at.
	userCache3PastedTurn    = 4
	userCache3ConfirmedTurn = 30
	userCache3Marker        = "[REDACTED:"
	// The measured working budget the policy signs for the model, in tokens.
	userCache3Budget = 100_000
	// The turns the long run compacts at, clears at and merges its summaries at, the last also its last.
	userCache3First   = 22
	userCache3Cleared = 39
	userCache3Second  = 41
	userCache3Merged  = 45
	userCache3Turns   = userCache3Merged
	// About what a call and its result take beside the text of either, in tokens.
	userCache3Overhead = 250
	// What a cleared result's text ends with.
	userCache3Stub = "Use result_read with id"
)

// The run compacts at turns 22 and 41, clears once between them, and compacts again once its summaries pass a quarter
// of the working budget. Each summary is added after the last, whose bytes the seller's cache still holds.
func TestE2eUserCache3(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "CACHE-3", "default")
	closing := newCaseClose(t, "CACHE-3", nil)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		clock := &directFixtureClock{}
		seller := newUserCacheSeller(t, clock, nil)
		signUserCachePolicy(t, world, func(policy *sidecar.ComputePolicy) {
			// the bench's measured budget for this model, half its window
			policy.Provider(userTeeProvider).Models[0].Amplifiers.WorkingBudget = userCache3Budget
		})
		publishUserCacheListing(t, ctx, world, func(answer *protocol.InferCatalogAnswer) {
			for _, model := range answer.Models {
				if model.Provider == userTeeProvider {
					model.MaxOutput = 32_768
				}
			}
		})
		dana := newUserCacheNetwork(t, ctx, world, "dana-cache-breaks", 1, func(_ int, settings *sidecar.SidecarSettings) {
			userCacheHarnessSettings(settings, clock)
		})
		core := dana.callers[0].device.Sidecar()
		seller.install(t, ctx, world, dana.callers[0], nil)
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		workspaces := t.TempDir()
		harness.SetHost(userBotFileWorkspace(workspaces))
		workspaces = harness.WorkspaceParentForTest()
		app := net6SdkApp(t, ctx, core, userCacheRunHarnessMethods(core))
		view, err := app.NewHarness("{}")
		if err != nil {
			t.Fatal(err)
		}
		agent := newUserCacheAgent(t, view, harness, fmt.Sprintf(`{"name":"dana-long","model":%q}`, userPolicyTee))
		long := &userCache3Run{seller: seller, view: view, agent: agent, events: newUserCacheEvents(t, agent), workspace: userCacheWorkspaceOf(t, workspaces)}
		seller.busy(run, userCache3Turns)
		canary := world.serviceLog.CanaryText("cache breaks")
		part := func(percent float64) int { return int(percent * userCache3Budget / 100) }

		// turns 1 to 21: the agent writes until the context is just under the working budget. Past four fifths of it, the
		// run has its first summary made beside its turns. The last answer takes the context past the budget
		first := "The first notes are collected: " + userCache3Text("summary one", part(4))
		seller.summarize(t, first)
		long.prompt(t, ctx, "Collect the release's notes. "+canary, userCacheText("Send me the first of them."))
		size := (part(95)-long.contextTokens(t))/19 - userCache3Overhead
		turns := []*computetest.ScriptedTurn{}
		for range 19 {
			turns = append(turns, long.write(t, size))
		}
		userCachePlanned(t, turns[0], "Write the notes down")
		long.prompt(t, ctx, "Write them down as you go.", append(turns, long.answer(part(8)))...)
		long.awaitSummary(t, ctx)

		// turn 22 starts after the first summary, and reads a tenth of the budget. Then Dana has some short questions
		long.prompt(t, ctx, "Now read the first source.", long.read(t, part(11)), long.smallReads(t), userCacheText("Read."))
		for question := range 7 {
			long.prompt(t, ctx, fmt.Sprintf("Which shelf is note %d on?", question+1), userCacheText(fmt.Sprintf("Shelf %d.", 7*(question+1))))
		}

		// up to turn 37 a clearing would free only that read, a tenth of the budget, and nothing is cleared. The run stays
		// under four fifths meanwhile, where it would have its next summary made and then start after that one
		filled := (part(62)-long.contextTokens(t))/2 - userCache3Overhead
		long.prompt(t, ctx, "Write the comparison.", userCachePlanned(t, long.write(t, filled), "Write the comparison"), long.write(t, filled), userCacheText("Written."))
		if clearable := long.clearable(t); clearable < part(10) || part(25) <= clearable {
			t.Fatalf("a clearing at turn 34 would free %d tokens, and the case needs about a tenth of %d", clearable, userCache3Budget)
		}

		// from turn 38 a clearing would free a quarter. That turn's answer takes the context past the budget, and turn 39
		// clears
		long.closing = part(102) - long.contextTokens(t) - part(15)
		long.prompt(t, ctx, "Check it against the other two sources.",
			long.read(t, part(7.5)), long.read(t, part(7.5)), long.smallReads(t), long.answer(long.closing))
		if clearable := long.clearable(t); clearable < part(25) {
			t.Fatalf("a clearing at turn 39 would free %d tokens, and the case needs a quarter of %d", clearable, userCache3Budget)
		}

		// turn 40 has the second summary made, and turn 41 starts after it
		second := "The second notes are collected: " + userCache3Text("summary two", part(23))
		seller.summarize(t, second)
		long.prompt(t, ctx, "Write what you found.",
			userCachePlanned(t, long.write(t, part(95)-(long.contextTokens(t)-part(26))), "Write the findings"), long.answer(part(8)))
		long.awaitSummary(t, ctx)
		long.prompt(t, ctx, "Is that all of it?", userCacheText("There is a list to write."))

		// the two summaries pass a quarter of the budget, so the next one takes their place
		merged := "All the notes are collected: " + userCache3Text("summary three", part(5))
		seller.summarize(t, merged)
		filled = (part(95)-long.contextTokens(t))/2 - userCache3Overhead
		long.prompt(t, ctx, "Write the whole list out.", userCachePlanned(t, long.write(t, filled), "Write the whole list"), long.write(t, filled), long.answer(part(8)))
		long.awaitSummary(t, ctx)
		long.prompt(t, ctx, "Then close it.", userCacheText("Closed."))

		userCache3RequireBreaks(t, long, first, second, merged)
		seller.requireAskedAgain(t, run)
		userCacheRequirePrivate(t, world, map[string]string{"a prompt": canary, "the first summary": userCache3Clip(first),
			"the second summary": userCache3Clip(second), "the merged summary": userCache3Clip(merged)})
		agent.Close()
		closing.plantPayWords(userCache3Clip(first), userCache3Clip(second), userCache3Clip(merged))
		closing.finishPayWallet(ctx, t, dana.WorldNetwork, directFixtureFunding, nil, "repo_create(agents)", "repo_create(agent)")
		run.Complete()
	})
}

// Requires the run to break its cache at turns 22, 39, 41 and 45 alone, each as planned.
func userCache3RequireBreaks(t testing.TB, long *userCache3Run, first string, second string, merged string) {
	t.Helper()
	calls, forks := []*userCacheCall{}, []*userCacheCall{}
	requests, summaries := []*userCacheBlocks{}, []*userCacheBlocks{}
	for i, call := range long.seller.called(long.agent.Id()) {
		blocks := userCacheBlocksOf(t, call.Body)
		t.Logf("request %d: summary %t, %d blocks, %d tokens, %d read", i+1, call.Summary, len(blocks.Blocks), long.tokensOf(blocks), call.Usage.ReadTokenCount)
		if call.Summary {
			forks, summaries = append(forks, call), append(summaries, blocks)
			continue
		}
		calls, requests = append(calls, call), append(requests, blocks)
	}
	if len(requests) != userCache3Turns || len(forks) != 3 {
		t.Fatalf("the run took %d turns and %d summary calls, want %d and 3", len(requests), len(forks), userCache3Turns)
	}
	breaks := []int{}
	for i := 1; i < len(requests); i += 1 {
		if requests[i].shared(requests[i-1]) != len(requests[i-1].Blocks) {
			breaks = append(breaks, i+1)
		}
	}
	if !slices.Equal(breaks, []int{userCache3First, userCache3Cleared, userCache3Second, userCache3Merged}) {
		t.Fatalf("the run's requests stop starting with the last one's bytes at turns %v", breaks)
	}
	labels := slices.DeleteFunc(slices.Clone(long.labels), func(label string) bool { return label == "" })
	if want := []string{"planned break (compaction)", "planned break (clearing)", "planned break (compaction)", "planned break (compaction)"}; !slices.Equal(labels, want) {
		t.Fatalf("the run's misses are labeled %q, want %q", labels, want)
	}
	// a summary call is the run's own request at that turn with one new message, so the seller's cache serves at least
	// what the turn before sent
	for i, turn := range []int{0, userCache3Second - 1, userCache3Merged - 1} {
		if i == 0 {
			turn = 1 + slices.IndexFunc(requests, func(request *userCacheBlocks) bool { return len(request.Blocks)+1 == len(summaries[i].Blocks) })
		}
		if turn < 2 || summaries[i].shared(requests[turn-1]) != len(requests[turn-1].Blocks) || len(summaries[i].Blocks) != len(requests[turn-1].Blocks)+1 {
			t.Fatalf("summary call %d is not turn %d's request with one new message", i+1, turn)
		}
		if read, sent := forks[i].Usage.ReadTokenCount, calls[turn-2].Usage.InputTokenCount; read+128 < sent {
			t.Errorf("summary call %d read %d tokens from the cache, the turn before it had sent %d", i+1, read, sent)
		}
	}

	// after the first compaction: the head and the opening, the first summary, the kept tail
	at := userCache3RequireSummary(t, requests[userCache3First-2], requests[userCache3First-1], first)
	for turn := userCache3First; turn < userCache3Merged; turn += 1 {
		if string(requests[turn-1].Blocks[at]) != string(requests[userCache3First-1].Blocks[at]) {
			t.Fatalf("the first summary's bytes moved at turn %d", turn)
		}
	}

	// the clearing waits for a quarter of the budget and runs once
	cleared := 0
	for i, request := range requests {
		stubs := 0
		for _, block := range request.Blocks[request.Head:] {
			stubs += strings.Count(string(block), userCache3Stub)
		}
		switch turn := i + 1; {
		case turn < userCache3Cleared && stubs != 0:
			t.Fatalf("turn %d has %d cleared results before a clearing frees a quarter of the budget", turn, stubs)
		case turn == userCache3Cleared:
			// the last answer joined the conversation after the request before
			freed := long.tokensOf(requests[i-1]) + long.closing - long.tokensOf(request)
			if stubs != 3 || freed < userCache3Budget/4 {
				t.Fatalf("the clearing at turn %d cleared %d results and freed %d tokens, want the 3 large ones and a quarter of %d", turn, stubs, freed, userCache3Budget)
			}
			cleared = stubs
		case userCache3Cleared < turn && cleared < stubs:
			t.Fatalf("turn %d has %d cleared results, the one clearing left %d", turn, stubs, cleared)
		}
	}

	// after the second: the head, the first summary, the second, the kept tail, and the cache serves up to the first's end
	if next := userCache3RequireSummary(t, requests[userCache3Second-2], requests[userCache3Second-1], second); next != at+1 {
		t.Fatalf("the second summary is block %d, the first block %d", next, at)
	}
	warm := 0
	for _, block := range requests[userCache3Second-1].Blocks[:at+1] {
		warm += len(block)
	}
	if read := calls[userCache3Second-1].Usage.ReadTokenCount; read+128 < int64(warm/4) {
		t.Fatalf("the cache served %d tokens after the second compaction, want the head and the first summary, %d", read, warm/4)
	}

	// the third folds both into one
	if next := userCache3RequireSummary(t, requests[userCache3Merged-2], requests[userCache3Merged-1], merged); next != at {
		t.Fatalf("the merged summary is block %d, the first was block %d", next, at)
	}
	last := requests[userCache3Merged-1]
	if last.index(userCache3Clip(first)) >= 0 || last.index(userCache3Clip(second)) >= 0 {
		t.Fatal("the third compaction kept a summary it merged")
	}
	if before := requests[userCache3Merged-2]; before.index(userCache3Clip(first)) != at || before.index(userCache3Clip(second)) != at+1 {
		t.Fatal("the summaries moved before the third compaction")
	}
}

// Requires after to hold what before did up to summary's block, then summary, then the newest of before's blocks, each
// as it was written, and answers the summary's place.
func userCache3RequireSummary(t testing.TB, before *userCacheBlocks, after *userCacheBlocks, summary string) int {
	t.Helper()
	at := after.index(userCache3Clip(summary))
	if at < after.Head || after.shared(before) != at {
		t.Fatalf("the summary is block %d, and the request shares %d blocks with the last one", at, after.shared(before))
	}
	// the prompt of this turn is the one new block at the end
	kept := after.Blocks[at+1 : len(after.Blocks)-1]
	if len(kept) == 0 || len(before.Blocks)-at <= len(kept) {
		t.Fatalf("the compaction kept %d of the last request's %d blocks", len(kept), len(before.Blocks))
	}
	tail := before.Blocks[len(before.Blocks)-len(kept)+1:]
	// the last answer joined the conversation after the last request, so the kept tail ends one block later
	for i, block := range tail {
		if string(block) != string(kept[i]) {
			t.Fatalf("the kept tail's block %d of %d is not as it was sent:\n was %s\n now %s", i, len(kept), userCacheClip(string(block)), userCacheClip(string(kept[i])))
		}
	}
	return at
}

// The start of a summary, which no other text of the run holds.
func userCache3Clip(summary string) string {
	return summary[:min(len(summary), 60)]
}

// Dana's long run and what drives it.
type userCache3Run struct {
	seller    *userCacheSeller
	view      *sdk.SidecarHarness
	agent     sidecar.HarnessAgent
	events    *userCacheEvents
	workspace string
	files     int
	// the size of the answer before the clearing, in tokens
	closing int
	// each turn's cache miss label
	labels []string
}

// Sends one prompt the scripted turns answer.
func (self *userCache3Run) prompt(t testing.TB, ctx context.Context, text string, turns ...*computetest.ScriptedTurn) {
	t.Helper()
	self.seller.script(t, turns...)
	seen := userCachePrompt(t, ctx, self.view, self.agent, self.events, text)
	self.labels = append(self.labels, userCacheMissesOf(seen)...)
	for _, event := range seen {
		if event.Type == sidecar.HarnessEventCompactionStart || event.Type == sidecar.HarnessEventCompactionEnd {
			t.Logf("in %q: %.300s", text, userCacheEventText(event))
		}
	}
	t.Logf("after %q: %d requests, %d tokens in the context, a clearing would free %d", text,
		len(self.seller.called(self.agent.Id())), self.contextTokens(t), self.clearable(t))
}

// The tokens a clearing would free now.
func (self *userCache3Run) clearable(t testing.TB) int {
	t.Helper()
	tokens, err := sidecar.HarnessClearableTokensForTest(self.agent)
	if err != nil {
		t.Fatal(err)
	}
	return int(tokens)
}

// Waits until the summary the run asked for beside its turns is ready for a later turn to start after.
func (self *userCache3Run) awaitSummary(t testing.TB, ctx context.Context) {
	t.Helper()
	asked, err := sidecar.HarnessAwaitSummaryForTest(ctx, self.agent)
	if err != nil {
		t.Fatal(err)
	}
	if !asked {
		tokens := self.contextTokens(t)
		t.Fatalf("the run asked for no summary after %d requests, with %d tokens in its context", len(self.seller.called(self.agent.Id())), tokens)
	}
}

// A closing answer of about tokens tokens.
func (self *userCache3Run) answer(tokens int) *computetest.ScriptedTurn {
	self.files += 1
	return userCacheText(userCache3Text(fmt.Sprintf("answer %d", self.files), tokens))
}

// A turn that writes a new file of about tokens tokens, which stay in the call and are no result to clear.
func (self *userCache3Run) write(t testing.TB, tokens int) *computetest.ScriptedTurn {
	t.Helper()
	self.files += 1
	name := fmt.Sprintf("notes-%d.txt", self.files)
	return userCacheTool(t, fmt.Sprintf("write-%d", self.files), "write", map[string]any{"path": name, "content": userCache3Text(name, tokens)})
}

// A turn that reads a new file of about tokens tokens, which a clearing can drop from the context.
func (self *userCache3Run) read(t testing.TB, tokens int) *computetest.ScriptedTurn {
	t.Helper()
	self.files += 1
	name := fmt.Sprintf("source-%d.txt", self.files)
	if err := os.WriteFile(filepath.Join(self.workspace, name), []byte(userCache3Text(name, tokens)), 0600); err != nil {
		t.Fatal(err)
	}
	return userCacheTool(t, fmt.Sprintf("read-%d", self.files), "read", map[string]any{"path": name})
}

// A turn that reads five new files of one line at once, as many of the newest results as a clearing keeps.
func (self *userCache3Run) smallReads(t testing.TB) *computetest.ScriptedTurn {
	t.Helper()
	turn := self.read(t, 8)
	for range sidecar.DefaultHarnessSettings().ClearingKeepCount - 1 {
		turn.ToolCalls = append(turn.ToolCalls, self.read(t, 8).ToolCalls...)
	}
	return turn
}

// The tokens a request's messages take by the Harness's own estimate, its tools apart.
func (self *userCache3Run) tokensOf(request *userCacheBlocks) int {
	total := len(request.Blocks[0])
	for _, block := range request.Blocks[request.Head:] {
		total += len(block)
	}
	return total / sidecar.DefaultHarnessSettings().TokenEstimateByteCount
}

// The tokens the run's context takes now, as its compaction counts them.
func (self *userCache3Run) contextTokens(t testing.TB) int {
	t.Helper()
	tokens, err := sidecar.HarnessContextTokensForTest(self.agent)
	if err != nil {
		t.Fatal(err)
	}
	return int(tokens)
}

// About tokens tokens of numbered lines under name, no two alike.
func userCache3Text(name string, tokens int) string {
	size, text := tokens*sidecar.DefaultHarnessSettings().TokenEstimateByteCount, strings.Builder{}
	for line := 1; text.Len() < size; line += 1 {
		fmt.Fprintf(&text, "%s line %d: shelf %d holds blue and green boxes, counted twice and stacked by the window, and the next one is empty.\n", name, line, line*7)
	}
	return text.String()[:size]
}

// A token pasted at turn 4 goes as written until Dana confirms it at turn 30. The next request then holds its marker
// in turn 4, whatever the seller's cache held, and that call's miss is labeled a planned break, a redaction.
func TestE2eUserCache3Redaction(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "CACHE-3", "default")
	closing := newCaseClose(t, "CACHE-3", nil)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		clock := &directFixtureClock{}
		seller := newUserCacheSeller(t, clock, nil)
		publishUserCacheListing(t, ctx, world, nil)
		dana := newUserCacheNetwork(t, ctx, world, "dana-cache-redact", 1, func(_ int, settings *sidecar.SidecarSettings) {
			userCacheHarnessSettings(settings, clock)
		})
		core := dana.callers[0].device.Sidecar()
		seller.install(t, ctx, world, dana.callers[0], nil)
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		app := net6SdkApp(t, ctx, core, userCacheRunHarnessMethods(core))
		// Privacy > Redactions, as an app shows it over the core it runs
		redactions := sdk.NewSidecarRedactionsForTest(t, core)
		view, err := app.NewHarness("{}")
		if err != nil {
			t.Fatal(err)
		}
		agent := newUserCacheAgent(t, view, harness, fmt.Sprintf(`{"name":"dana-token","model":%q}`, userPolicyTee))
		events := newUserCacheEvents(t, agent)

		// a made-up token in a vendor's format, put together here so no scanner reads one in the source
		token := "ghp_" + strings.Join([]string{"Qx7Lm2Vt9Rk4", "Zb8Nc3Wd6Hf1", "Ys5Jg0Pa2Te7"}, "")
		seller.busy(run, userCache3ConfirmedTurn+2)
		labels := []string{}
		for turn := 1; turn <= userCache3ConfirmedTurn+2; turn += 1 {
			text := fmt.Sprintf("Note %d for the release: the fixture's shelf %d holds %s.", turn, turn, strings.Repeat("blue and green boxes, ", 24))
			if turn == userCache3PastedTurn {
				text = "This is the deploy token, " + token + ", for the fixture's mirror."
			}
			if turn == userCache3ConfirmedTurn+1 {
				userCache3Confirm(t, redactions.List, redactions.Decide)
			}
			seller.script(t, userCacheText(fmt.Sprintf("Noted, %d.", turn)))
			labels = append(labels, userCacheMissOf(t, userCachePrompt(t, ctx, view, agent, events, text)))
		}

		calls := seller.called(agent.Id())
		if len(calls) != userCache3ConfirmedTurn+2 {
			t.Fatalf("the run sent %d requests, want one for each of %d turns", len(calls), userCache3ConfirmedTurn+2)
		}
		seller.requireAskedAgain(t, run)
		requests := make([]*userCacheBlocks, len(calls))
		for i, call := range calls {
			requests[i] = userCacheBlocksOf(t, call.Body)
		}
		pasted := requests[userCache3PastedTurn-1].index(token)
		if pasted < requests[0].Head {
			t.Fatal("the token did not go with the turn it was pasted in")
		}
		for i, request := range requests {
			turn := i + 1
			if held := request.index(token) >= 0; held != (userCache3PastedTurn <= turn && turn <= userCache3ConfirmedTurn) {
				t.Fatalf("request %d holds the token: %t", turn, held)
			}
			if i == 0 || turn == userCache3ConfirmedTurn+1 {
				continue
			}
			request.requireStarts(t, fmt.Sprintf("request %d", turn), requests[i-1])
			if labels[i] != "" {
				t.Fatalf("call %d is labeled %q", turn, labels[i])
			}
		}
		before, after := requests[userCache3ConfirmedTurn-1], requests[userCache3ConfirmedTurn]
		if shared := after.shared(before); shared != pasted {
			t.Fatalf("the redaction moved block %d, the token was in block %d", shared, pasted)
		}
		rewritten := string(after.Blocks[pasted])
		if !strings.Contains(rewritten, userCache3Marker) || !strings.Contains(rewritten, "for the fixture's mirror.") {
			t.Fatalf("turn %d reads %s after its token was confirmed", userCache3PastedTurn, userCacheClip(rewritten))
		}
		// every other turn kept its bytes
		for i := pasted + 1; i < len(before.Blocks); i += 1 {
			if string(before.Blocks[i]) != string(after.Blocks[i]) {
				t.Fatalf("the redaction moved block %d, which held no token", i)
			}
		}
		last, next := calls[userCache3ConfirmedTurn-1].Usage, calls[userCache3ConfirmedTurn].Usage
		if share, was := userCacheShareOf(next), userCacheShareOf(last); was <= share {
			t.Fatalf("the cached share went from %.3f to %.3f over the redaction", was, share)
		}
		if label := labels[userCache3ConfirmedTurn]; label != "planned break (redaction)" {
			t.Fatalf("the call after the redaction is labeled %q", label)
		}
		if resumed := userCacheShareOf(calls[userCache3ConfirmedTurn+1].Usage); resumed <= userCacheShareOf(next) {
			t.Fatalf("the call after the rewritten one read only %.3f from the cache", resumed)
		}
		userCacheRequirePrivate(t, world, map[string]string{"the pasted token": token})
		agent.Close()
		closing.plantPayWords(token)
		closing.finishPayWallet(ctx, t, dana.WorldNetwork, directFixtureFunding, nil, "repo_create(agents)", "repo_create(agent)")
		run.Complete()
	})
}

// Dana's app shows the token it found, which is waiting for her answer, and she chooses to redact it.
func userCache3Confirm(t testing.TB, list func() (string, error), decide func(string) (string, error)) {
	t.Helper()
	encoded, err := list()
	if err != nil {
		t.Fatal(err)
	}
	shown := &sidecar.RedactionListView{}
	if err := json.Unmarshal([]byte(encoded), shown); err != nil {
		t.Fatal(err)
	}
	if len(shown.Entries) != 1 || shown.Entries[0].Rule != "github-pat" || shown.Entries[0].State == sidecar.RedactionStateRedact || len(shown.Entries[0].SentTo) == 0 {
		t.Fatalf("the app lists %s", encoded)
	}
	answer, err := json.Marshal([]map[string]string{{"entry_id": shown.Entries[0].Id, "answer": sidecar.RedactionAnswerRedact}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decide(string(answer)); err != nil {
		t.Fatal(err)
	}
}
