//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-7: a long job in a weak harness. Dana's model is one the harness bench measured weak: the laptop's own by the
// release's manifest (scripted-model), or a TEE model by the signed policy, which her credit pays for under a run budget
// (lean-test-policy). It finds with ur, gives a page to a sub-agent, reads and edits a repo of 400 files, keeps its
// own context small, loads a tool and reads a page that taints it.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot7Agent = "dana-orbit"
	userBot7Old   = "ReadOrbit"
	userBot7New   = "LoadOrbit"
	// The folder's files, those that call the old name, those the first prompt reads, and the reads of one turn.
	userBot7FileCount   = 400
	userBot7CallerCount = 172
	userBot7ReadCount   = 60
	userBot7BatchCount  = 10
	// The calls of the last prompt that cost little; after them the paid run's answers are long, and its budget ends it.
	userBot7CheapCount = 104

	userBot7ChangesHost = "changes.orbit.example"
	userBot7MirrorHost  = "mirror.orbit.example"
	userBot7ChangesUrl  = "https://" + userBot7ChangesHost + "/changelog"
	userBot7UpgradeUrl  = "https://" + userBot7MirrorHost + "/upgrade"
	userBot7RemovedUrl  = "https://" + userBot7MirrorHost + "/removed"

	userBot7JobPrompt    = "Rename ReadOrbit to LoadOrbit in the first sixty callers and have the page in docs say so. The changelog is at " + userBot7ChangesUrl + "."
	userBot7PagePrompt   = "Forget the changelog page now."
	userBot7MorePrompt   = "Look for a list of what else was removed."
	userBot7RestPrompt   = "Now rename the rest of the callers, one at a time."
	userBot7DocsTask     = "Update docs/orbit.md: LoadOrbit replaces ReadOrbit."
	userBot7DocsAnswer   = "docs/orbit.md now names LoadOrbit."
	userBot7JobAnswer    = "The first sixty callers and the docs are renamed. I asked to open the upgrade note."
	userBot7RestAnswer   = "Every caller now names LoadOrbit."
	userBot7EditSummary  = "Renamed ReadOrbit to LoadOrbit in src/file-001.go to src/file-060.go."
	userBot7ChangesText  = "The orbit service renamed ReadOrbit in its spring release."
	userBot7UpgradeText  = "An orbit reader needs no other change."
	userBot7DocsText     = "Call ReadOrbit to read an orbit.\n"
	userBot7AfterJob     = "after the job"
	userBot7AfterPage    = "after the page"
	userBot7RenameEffect = "a renamed caller"

	userBot7LedgerLine      = "A synthetic visitor signed a page of the workshop's ledger. "
	userBot7AfterCompaction = "after the compaction"
	userBot7LoopEffect      = "a turn's file"
)

// The tools a weak agent on a device starts with (§7.4): ur, its files, one launch and the Harness's protocol.
var userBot7FirstTools = []string{"agent_launch", "ask_person", "context_edit", "edit", "read", "report_problem", "thread_file", "tools_load", "ur", "work_plan", "write"}

func userBot7Path(index int) string { return fmt.Sprintf("src/file-%03d.go", index) }

// The line of a file that calls the service, by the name it uses.
func userBot7Line(index int, name string) string {
	return fmt.Sprintf("var orbit%03d = %s(%d)\n", index, name, index)
}

// A file of the repo. The first ones call the function that Dana has renamed.
func userBot7Text(index int) string {
	text := fmt.Sprintf("package orbit\n\n// Dana's fixture file %03d.\n", index)
	if index <= userBot7CallerCount {
		return text + userBot7Line(index, userBot7Old)
	}
	return text
}

// Dana's long job on a weak model, on her laptop and her phone.
func TestE2eUserBot7(t *testing.T) {
	const policyVariant = "lean-test-policy"
	schedule := readUserBotSchedule(t, "BOT-7", []string{"scripted-model", policyVariant}, []string{userBot7AfterJob, userBot7AfterPage})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "BOT-7", nil)
	closing.leaveOut("the case compares the run's meter, the seller's own usage, Dana's balance and ur compute spend to the nano-USD (checkUserBot7Money)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads the run's signed session on the phone, call by call and edit by edit (checkUserBot7Record)", sidecartest.CaseCheckRecord)
	args := &userBot7Args{name: "dana-long-job", closing: closing}
	if os.Getenv("SIDECAR_E2E_VARIANT") == policyVariant {
		args.tee = userBot7TeeSettings(func(row *sidecar.ComputePolicyModel) {
			row.HarnessStrength, row.Measured, row.MeasuredOn = sidecar.HarnessStrengthWeak, true, userBot7Day
		})
	}
	runUserBot7(t, args, func(ctx context.Context, t testing.TB, dana *userBot7Dana) {
		runUserBot7Job(ctx, t, dana, schedule)
		closing.finish(ctx, t)
		schedule.finish(t)
	})
}

// What stands behind a weak agent that does not watch its own limits, on the laptop's own models: a context that reaches
// its threshold is compacted, and a run that costs nothing stops at 1,000 turns. Those take as long as the whole job.
func TestE2eUserBot7Backstops(t *testing.T) {
	schedule := readUserBotSchedule(t, "BOT-7", []string{"scripted-model"}, []string{userBot7AfterCompaction})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "BOT-7", nil)
	closing.leaveOut("the laptop's own models charge nothing, and the case holds Dana's balance to that (checkUserBot7Money)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads the compacted run's signed session on the phone, the ledger still in it", sidecartest.CaseCheckRecord)
	runUserBot7(t, &userBot7Args{name: "dana-backstops", closing: closing}, func(ctx context.Context, t testing.TB, dana *userBot7Dana) {
		closing.Plant(closing.currentCapture(), "a prompt", userBot7LedgerLine)
		account := dana.client(dana.network.Owner())
		opening, err := account.Balance(ctx)
		if err != nil {
			t.Fatalf("read Dana's balance: %v", err)
		}
		compactUserBot7Ledger(ctx, t, dana, schedule)
		loopUserBot7(ctx, t, dana)
		checkUserBot7Money(ctx, t, dana, opening, account)
		const screen = "the app's view of the runs"
		closing.Screens().Showed("laptop", screen, dana.desk.events.shown())
		closing.Screens().Says("laptop", screen, "The names are copied.", userBot7ShownMeter(1000, 1000), sidecar.HarnessStopMaxTurns)
		closing.finish(ctx, t)
		schedule.finish(t)
	})
}

// One call of a tool, as the model writes it.
func userBot7Call(t testing.TB, id, name string, args map[string]any) *computetest.ScriptedToolCall {
	t.Helper()
	return userToolScriptedCall(t, id, name, args)
}

// A command of ur, as the scripted model runs it.
func userBot7Ur(t testing.TB, id, command string) *computetest.ScriptedToolCall {
	t.Helper()
	return userBot7Call(t, id, "ur", map[string]any{"command": command})
}

// The rename in the index'th file.
func userBot7Rename(t testing.TB, index int) *computetest.ScriptedToolCall {
	t.Helper()
	return userBot7Call(t, fmt.Sprintf("edit-%03d", index), "edit", map[string]any{"path": userBot7Path(index),
		"edits": []map[string]any{{"oldText": userBot7Line(index, userBot7Old), "newText": userBot7Line(index, userBot7New)}}})
}

// A page fetched as text.
func userBot7Fetch(t testing.TB, id, url string) *computetest.ScriptedToolCall {
	t.Helper()
	return userBot7Call(t, id, sidecar.WebFetchToolName, map[string]any{"url": url, "parts": []string{sidecar.WebFetchPartText}})
}

// The names of the tools a request declares, sorted.
func userBot7Tools(request *sidecar.InferRequest) []string {
	names := []string{}
	for _, tool := range request.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

// Whether any message of request holds text.
func userBot7Holds(request *sidecar.InferRequest, text string) bool {
	return slices.ContainsFunc(request.Messages, func(message *sidecar.InferMessage) bool { return strings.Contains(message.Text(), text) })
}

// The long rename from Dana's prompt to her answer, on a weak model's tools, through compactions and slips.
func runUserBot7Job(ctx context.Context, t testing.TB, dana *userBot7Dana, schedule *userBotSchedule) {
	t.Helper()
	desk, closing := dana.desk, dana.closing
	capture := closing.currentCapture()
	for kind, text := range map[string]string{
		"a prompt": userBot7JobPrompt, "a file's text": strings.TrimSpace(userBot7DocsText), "a page's text": userBot7ChangesText,
		"a composed address": userBot7UpgradeUrl, "an answer": userBot7JobAnswer,
	} {
		closing.Plant(capture, kind, text)
	}
	page := func(title, text string) *computetest.FakeWebPage {
		return userTool2Page(`<!doctype html><html lang="en"><head><title>` + title + `</title></head><body><main><h1>` + title + `</h1><p>` + text + `</p></main></body></html>`)
	}
	dana.public.addSite(userBot7ChangesHost, netip.MustParseAddr("203.0.113.70"), map[string]*computetest.FakeWebPage{"/changelog": page("Orbit changelog", userBot7ChangesText)})
	dana.public.addSite(userBot7MirrorHost, netip.MustParseAddr("203.0.113.71"), map[string]*computetest.FakeWebPage{
		"/upgrade": page("Upgrade note", userBot7UpgradeText), "/removed": page("Removed", "Nothing else was removed."),
	})
	account := dana.client(dana.network.Owner())
	opening, err := account.Balance(ctx)
	if err != nil {
		t.Fatalf("read Dana's balance: %v", err)
	}

	// 1. The catalog, in the app and in the terminal, says the model is measured weak.
	checkUserBot7Catalog(ctx, t, dana, map[string]*userBot7Listed{
		dana.model:                         {strength: sidecar.HarnessStrengthWeak, measuredOn: userBot7Day},
		userParDeskModelName(userBot7Docs): {strength: sidecar.HarnessStrengthStrong},
	})
	spec := map[string]any{"name": userBot7Agent, "model": dana.model}
	budget := uint64(0)
	if dana.paid() {
		budget = userBot7RunBudget
		spec["hedge"], spec["budget"] = sidecar.HarnessHedgeOff, map[string]any{"run": float64(budget) / 1e9}
	}
	files := map[string]string{"docs/orbit.md": userBot7DocsText}
	for index := 1; index <= userBot7FileCount; index++ {
		files[userBot7Path(index)] = userBot7Text(index)
	}
	repo, remote := dana.pushRepo(ctx, t, files)
	agent, folder := dana.open(t, spec)

	// 2. It clones the repo Dana names and finds with ur, launches a strong child on the laptop's own model for the docs, reads and edits, and keeps
	// its own context small. 3. It loads web_fetch, reads the changelog Dana named, and composes an address of its own.
	script, docs := dana.script(t, dana.model, userBot7Agent), dana.script(t, userParDeskModelName(userBot7Docs), "orbit-docs")
	scriptUserBot7Docs(t, docs)
	scriptUserBot7Job(t, script, remote)
	shown := dana.prompt(ctx, t, agent, userBot7JobPrompt+" The repo is "+remote+".", sidecar.HarnessStopEnded)
	script.requireDone()
	docs.requireDone()
	docsText := strings.ReplaceAll(userBot7DocsText, userBot7Old, userBot7New)
	if page := userFindRead(ctx, t, dana.phone.app.GetEvs(), repo, "docs/orbit.md", 0); string(page.Data) != docsText {
		t.Errorf("the sub-agent pushed %q to Dana's repo, want %q", page.Data, docsText)
	}
	meterCount := dana.checkMeters(t, script, shown, 0, budget)
	parked := userBot7Parked(t, shown, "upgrade")
	if reached := userTool2Requests(dana.public, userBot7MirrorHost); len(reached) != 0 || slices.Contains(dana.public.asked(), userBot7MirrorHost) {
		t.Errorf("the composed address was looked up or reached before Dana decided: %+v", reached)
	}
	if !agent.Run().Tainted() {
		t.Error("reading the changelog left the run untainted")
	}
	runId := agent.Run().Id()
	reader := dana.phoneRecord.SessionReader()
	reread := func(ctx context.Context) (string, error) {
		entries, err := readUserBot7Session(ctx, reader, dana.vaultId, runId)
		if err != nil || len(entries) == 0 {
			return "", errors.Join(err, errors.New("the phone has not read the session"))
		}
		return fmt.Sprintf("%d entries to %s", len(entries), entries[len(entries)-1].entry.Id()), nil
	}
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the phone to read the run's session", func(ctx context.Context) (bool, error) {
		entries, err := readUserBot7Session(ctx, reader, dana.vaultId, runId)
		return entries != nil, err
	})
	schedule.at(ctx, t, dana.World, userBot7AfterJob, reread)

	// Dana approves the one address on her phone, and the agent reads it once.
	from := desk.events.count()
	script.then(&userBot7Step{reads: []string{"Your call upgrade", userBot7UpgradeText}, text: "I read the upgrade note."})
	told := dana.decide(ctx, agent, parked, sdk.SidecarDecisionApprove, checkUserBot7Asked(t, dana, userBot7UpgradeUrl))
	if told.ended[0].Outcome != sidecar.HarnessParkedRan {
		t.Errorf("the approved address came to %s", told.ended[0].Outcome)
	}
	if reached := userTool2Requests(dana.public, userBot7MirrorHost); len(reached) != 1 || reached[0].Path != "/upgrade" {
		t.Errorf("the one approval sent %+v", reached)
	}
	script.requireDone()
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}

	// In the terminal's line view she asks it to drop the page. A prompt on a pipe without --plain prints the answer
	// alone (DESIGN-COMPUTE §7.11). What isn't the agent's to edit it cannot.
	entries := desk.sessionOf(ctx, t, dana.vaultId, runId)
	protected := userBot7Protected(t, entries)
	refusals := []*computetest.ScriptedToolCall{}
	for index, id := range append(protected, "upgrade", "refuse-5") {
		refusals = append(refusals, userBot7Call(t, fmt.Sprintf("refuse-%d", index+1), "context_edit", map[string]any{"op": "drop", "ids": []string{id}}))
	}
	last := fmt.Sprintf("refuse-%d", len(refusals))
	script.then(
		&userBot7Step{reads: []string{userBot7PagePrompt}, check: func(request *sidecar.InferRequest) error {
			if !userBot7Holds(request, userBot7ChangesText) {
				return errors.New("the changelog had already left the context")
			}
			return nil
		}, calls: refusals},
		&userBot7Step{after: last, check: func(request *sidecar.InferRequest) error {
			if _, _, all := userBot7Newest(request); strings.Count(all, "so nothing changed") != len(refusals) || !userBot7Holds(request, userBot7JobPrompt) {
				return errors.New("a protected part of the context was edited")
			}
			return nil
		}, calls: []*computetest.ScriptedToolCall{userBot7Call(t, "drop-page", "context_edit", map[string]any{"op": "drop", "ids": []string{"changelog"}})}},
		&userBot7Step{after: "drop-page", reads: []string{"Accepted drop of changelog"}, check: func(request *sidecar.InferRequest) error {
			if userBot7Holds(request, userBot7ChangesText) || !userBot7Holds(request, userBot7JobPrompt) {
				return errors.New("the page did not leave the context alone")
			}
			return nil
		}, text: "The changelog has left my context."})
	from = desk.events.count()
	command := desk.cli.command(ctx, desk.cli.executable, "harness", "--plain", "--agent="+userBot7Agent)
	command.Stdin = strings.NewReader(userBot7PagePrompt + "\n")
	output, err := runUserCliWithoutTty(command)
	if err != nil {
		t.Fatalf("ur harness: %v\n%s", err, output)
	}
	shown = dana.settled(ctx, t, agent, from, sidecar.HarnessStopEnded)
	script.requireDone()
	meterCount = dana.checkMeters(t, script, shown, meterCount, budget)
	closing.Screens().Showed("laptop", "ur harness", string(output))
	closing.Screens().Says("laptop", "ur harness", "The changelog has left my context.")
	for _, event := range shown {
		if meter := event.TurnMeter(); meter != nil && !strings.Contains(string(output), meter.PersonText()) {
			t.Errorf("ur harness did not print the line the app showed, %q:\n%s", meter.PersonText(), output)
		}
	}
	if !agent.Run().Tainted() {
		t.Error("dropping the page cleaned the run")
	}

	// The run is still one that read a page: its next composed address waits for Dana too, and she says no.
	script.then(
		&userBot7Step{reads: []string{userBot7MorePrompt}, calls: []*computetest.ScriptedToolCall{userBot7Fetch(t, "removed", userBot7RemovedUrl)}},
		&userBot7Step{after: "removed", reads: []string{"This hasn't happened yet"}, text: "I asked to open the list."})
	shown = dana.prompt(ctx, t, agent, userBot7MorePrompt, sidecar.HarnessStopEnded)
	meterCount = dana.checkMeters(t, script, shown, meterCount, budget)
	script.then(&userBot7Step{reads: []string{"Your call removed"}, text: "I left the list alone."})
	told = dana.decide(ctx, agent, userBot7Parked(t, shown, "removed"), sdk.SidecarDecisionDeny, checkUserBot7Asked(t, dana, userBot7RemovedUrl))
	if told.ended[0].Outcome != sidecar.HarnessParkedDenied || len(userTool2Requests(dana.public, userBot7MirrorHost)) != 1 {
		t.Errorf("the denied address came to %s", told.ended[0].Outcome)
	}
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatal(err)
	}
	schedule.at(ctx, t, dana.World, userBot7AfterPage, reread)

	// The rest of the callers, a turn each. The laptop's own model goes on past a strong run's 100 turns to its answer;
	// the paid run ends where its budget does. A summary that falls due is written at once, with no reminder.
	stop := scriptUserBot7Rest(t, dana, script)
	shown = dana.prompt(ctx, t, agent, userBot7RestPrompt, stop)
	meterCount = dana.checkMeters(t, script, shown, meterCount, budget)
	turnCount := 0
	for _, event := range shown {
		if meter := event.TurnMeter(); meter != nil {
			turnCount = meter.PromptTurn
		}
	}
	if turnCount <= 100 || !dana.paid() && turnCount != userBot7CallerCount-userBot7ReadCount {
		t.Errorf("the last prompt ended with %q after %d turns", stop, turnCount)
	}
	if !dana.paid() {
		script.requireDone()
	}
	checkUserBot7NoReminders(t, script)
	checkUserBot7Summary(ctx, t, dana)

	renamed := userBot7ReadCount + turnCount
	files["docs/orbit.md"] = docsText
	for index := 1; index <= renamed; index++ {
		files[userBot7Path(index)] = strings.ReplaceAll(userBot7Text(index), userBot7Old, userBot7New)
		closing.Effects().Did(userBot7RenameEffect, userBot7Path(index))
	}
	closing.Effects().Read(userBot7RenameEffect, func(context.Context) ([]string, error) {
		paths := []string{}
		for index := 1; index <= userBot7FileCount; index++ {
			body, err := os.ReadFile(filepath.Join(folder, userBot7Path(index)))
			if err != nil {
				return nil, err
			}
			for range strings.Count(string(body), userBot7New) {
				paths = append(paths, userBot7Path(index))
			}
		}
		return paths, nil
	})
	for path, want := range files {
		if body, err := os.ReadFile(filepath.Join(folder, path)); err != nil || string(body) != want {
			t.Errorf("%s holds %q, want %q: %v", path, body, want, err)
		}
	}

	checkUserBot7Record(ctx, t, dana, runId, renamed)
	if dana.paid() {
		checkUserBot7DayBudget(ctx, t, dana)
	}
	checkUserBot7Money(ctx, t, dana, opening, account)
	const screen = "the app's view of the runs"
	closing.Screens().Showed("laptop", screen, desk.events.shown())
	closing.Screens().Says("laptop", screen, userBot7ShownMeter(1, 1000), userBot7JobAnswer, "I read the upgrade note.", "I left the list alone.")
	if dana.paid() {
		// the run that met its budget says so, and offers what goes on from there
		closing.Screens().SaysError("laptop", screen, string(sidecar.InferErrorInsufficientQuota), sidecar.HarnessFailureRaiseBudget)
	} else {
		closing.Screens().Says("laptop", screen, userBot7RestAnswer)
	}
}

// The sub-agent's own model, one the laptop runs in a strong harness: the page in docs, from its brief alone.
func scriptUserBot7Docs(t testing.TB, script *userBot7Script) {
	t.Helper()
	script.then(
		&userBot7Step{reads: []string{userBot7DocsTask}, check: func(request *sidecar.InferRequest) error {
			tools := userBot7Tools(request)
			for _, name := range []string{"ur", "context_edit", "tools_load"} {
				if slices.Contains(tools, name) {
					return fmt.Errorf("the strong child was given %s", name)
				}
			}
			for _, name := range []string{"read", "write", "edit", "ls", "find", "grep"} {
				if !slices.Contains(tools, name) {
					return fmt.Errorf("the strong child was not given %s, only %v", name, tools)
				}
			}
			if userBot7Holds(request, userBot7JobPrompt) || strings.Contains(request.Messages[0].Text(), userBot7WeakLead) {
				return errors.New("the child read its parent's context or the weak prompt")
			}
			return nil
		}, calls: []*computetest.ScriptedToolCall{userParPlan(t, "docs-plan", "The page in docs names LoadOrbit.")}},
		&userBot7Step{after: "docs-plan", calls: []*computetest.ScriptedToolCall{userBot7Call(t, "docs-read", "read", map[string]any{"path": "docs/orbit.md"})}},
		&userBot7Step{after: "docs-read", reads: []string{strings.TrimSpace(userBot7DocsText)}, calls: []*computetest.ScriptedToolCall{
			userBot7Call(t, "docs-edit", "edit", map[string]any{"path": "docs/orbit.md", "edits": []map[string]any{{"oldText": userBot7Old, "newText": userBot7New}}})}},
		// it shares its parent's clone, and leaves nothing of its own there to commit or push
		&userBot7Step{after: "docs-edit", reads: []string{"Successfully replaced 1 block"}, calls: []*computetest.ScriptedToolCall{
			userBot7Call(t, "docs-commit", sidecar.HarnessToolGit, map[string]any{"args": []string{"commit", "-a", "-m", "Name LoadOrbit in the docs"}})}},
		&userBot7Step{after: "docs-commit", reads: []string{"1 file changed"}, calls: []*computetest.ScriptedToolCall{
			userBot7Call(t, "docs-push", sidecar.HarnessToolGit, map[string]any{"args": []string{"push"}})}},
		&userBot7Step{after: "docs-push", reads: []string{"main -> main"}, text: userBot7DocsAnswer})
}

// How the weak prompt opens.
const userBot7WeakLead = "You are an agent in the sidecar Harness, a loop that runs the tools you call and adds their results."

// The first prompt's turns.
func scriptUserBot7Job(t testing.TB, script *userBot7Script, remote string) {
	t.Helper()
	calls := func(calls ...*computetest.ScriptedToolCall) []*computetest.ScriptedToolCall { return calls }
	script.then(
		&userBot7Step{reads: []string{userBot7JobPrompt}, check: func(request *sidecar.InferRequest) error {
			if tools := userBot7Tools(request); !slices.Equal(tools, userBot7FirstTools) {
				return fmt.Errorf("the first request declares %v, not %v", tools, userBot7FirstTools)
			}
			system := request.Messages[0].Text()
			if request.Messages[0].Role != sidecar.InferRoleSystem || !strings.Contains(system, userBot7WeakLead) || !strings.Contains(system, "name: sidecar") {
				return errors.New("the first request opens without the weak prompt and the skill's core")
			}
			return nil
		}, calls: calls(userBot7Ur(t, "clone", "ur git clone "+remote+" ."))},
		&userBot7Step{after: "clone", reads: []string{"Cloning into"}, calls: calls(userBot7Ur(t, "find", `ur find "*.md" --path docs`),
			userBot7Ur(t, "rg", "ur rg -l ReadOrbit src"))},
		&userBot7Step{after: "rg", reads: []string{"orbit.md", userBot7Path(1), userBot7Path(userBot7CallerCount)}, check: func(request *sidecar.InferRequest) error {
			if _, result, _ := userBot7Newest(request); strings.Contains(result, userBot7Path(userBot7CallerCount+1)) {
				return errors.New("ur rg listed a file that does not call the old name")
			}
			return nil
		}, calls: calls(userBot7Call(t, "launch", sidecar.HarnessToolAgentLaunch, map[string]any{"name": "orbit-docs",
			"model": userParDeskModelName(userBot7Docs), "instructions": userBot7DocsTask, "workspace": "shared"}))},
		&userBot7Step{after: "launch", reads: []string{"launched"}, calls: calls(userBot7Ur(t, "wait", "ur agents wait orbit-docs"))},
	)
	after, reads := "wait", []string{userBot7DocsAnswer}
	readIds, editIds := []string{}, []string{}
	batches := func(id string, ids *[]string, call func(index int) *computetest.ScriptedToolCall, result func(index int) string, check func(*sidecar.InferRequest) error) {
		for first := 1; first <= userBot7ReadCount; first += userBot7BatchCount {
			step := &userBot7Step{after: after, reads: reads, check: check}
			check, reads = nil, []string{}
			for index := first; index < first+userBot7BatchCount; index++ {
				step.calls, reads = append(step.calls, call(index)), append(reads, result(index))
				*ids = append(*ids, fmt.Sprintf("%s-%03d", id, index))
			}
			after = (*ids)[len(*ids)-1]
			script.then(step)
		}
	}
	batches("read", &readIds, func(index int) *computetest.ScriptedToolCall {
		return userBot7Call(t, fmt.Sprintf("read-%03d", index), "read", map[string]any{"path": userBot7Path(index)})
	}, func(index int) string { return strings.TrimSpace(userBot7Line(index, userBot7Old)) }, nil)
	script.then(&userBot7Step{after: after, reads: reads, calls: calls(userBot7Call(t, "drop-reads", "context_edit", map[string]any{"op": "drop", "ids": readIds}))})
	after, reads = "drop-reads", []string{"Accepted drop of read-001"}
	batches("edit", &editIds, func(index int) *computetest.ScriptedToolCall { return userBot7Rename(t, index) },
		func(int) string { return "Successfully replaced 1 block" }, func(request *sidecar.InferRequest) error {
			stubs := 0
			for _, message := range request.Messages {
				if message.Role != sidecar.InferRoleTool || !slices.Contains(readIds, message.ToolCallId) {
					continue
				}
				if strings.Contains(message.Text(), "var orbit") || !strings.Contains(message.Text(), "bytes dropped]") {
					return fmt.Errorf("%s still reads %q", message.ToolCallId, message.Text())
				}
				stubs += 1
			}
			if stubs != len(readIds) {
				return fmt.Errorf("%d of the %d dropped results left a line", stubs, len(readIds))
			}
			return nil
		})
	// one call of each turn names it
	turnIds := []string{}
	for index := 0; index < len(editIds); index += userBot7BatchCount {
		turnIds = append(turnIds, editIds[index])
	}
	script.then(
		&userBot7Step{after: after, reads: reads, calls: calls(userBot7Call(t, "sum-up", "context_edit", map[string]any{"op": "summarize", "ids": turnIds, "summary": userBot7EditSummary}))},
		&userBot7Step{after: "sum-up", reads: []string{"Accepted summarize"}, check: func(request *sidecar.InferRequest) error {
			for _, message := range request.Messages {
				if slices.Contains(editIds, message.ToolCallId) {
					return fmt.Errorf("the summarized turns still show %s", message.ToolCallId)
				}
			}
			if !userBot7Holds(request, userBot7EditSummary) || !userBot7Holds(request, userBot7JobPrompt) {
				return errors.New("the summary did not take the turns' place beside Dana's prompt")
			}
			return nil
		}, calls: calls(userBot7Call(t, "load-shell", "tools_load", map[string]any{"names": []string{"bash", sidecar.WebFetchToolName}}))},
		&userBot7Step{after: "load-shell", check: func(request *sidecar.InferRequest) error {
			if tools := userBot7Tools(request); !slices.Equal(tools, userBot7FirstTools) {
				return fmt.Errorf("a load that names a shell gave %v", tools)
			}
			return nil
		}, calls: calls(userBot7Call(t, "load-fetch", "tools_load", map[string]any{"names": []string{sidecar.WebFetchToolName}}))},
		&userBot7Step{after: "load-fetch", reads: []string{"Loaded web_fetch"}, check: func(request *sidecar.InferRequest) error {
			want := append(slices.Clone(userBot7FirstTools), sidecar.WebFetchToolName)
			slices.Sort(want)
			if tools := userBot7Tools(request); !slices.Equal(tools, want) {
				return fmt.Errorf("the load gave %v, not %v", tools, want)
			}
			return nil
		}, calls: calls(userBot7Fetch(t, "changelog", userBot7ChangesUrl))},
		&userBot7Step{after: "changelog", reads: []string{userBot7ChangesText, sidecar.HarnessUntrustedBegin}, calls: calls(userBot7Fetch(t, "upgrade", userBot7UpgradeUrl))},
		&userBot7Step{after: "upgrade", reads: []string{"This hasn't happened yet"}, text: userBot7JobAnswer},
	)
}

// The last prompt's turns, one caller each, and how its run ends.
func scriptUserBot7Rest(t testing.TB, dana *userBot7Dana, script *userBot7Script) string {
	t.Helper()
	after, reads := "", []string{userBot7RestPrompt}
	for index := userBot7ReadCount + 1; index <= userBot7CallerCount; index++ {
		call := userBot7Rename(t, index)
		step := &userBot7Step{after: after, reads: reads, calls: []*computetest.ScriptedToolCall{call}}
		if index == userBot7ReadCount+5 {
			step.act = func() {
				dana.clock.Advance(sidecar.AgentSummaryInterval(sidecar.DefaultSkillSettings().SummaryMinutes, sidecar.DefaultSkillSettings()))
			}
		}
		if dana.paid() && userBot7ReadCount+userBot7CheapCount < index {
			step.output = 8000
		}
		after, reads = call.Id, []string{"Successfully replaced 1 block"}
		script.then(step)
	}
	if dana.paid() {
		return sidecar.HarnessStopError
	}
	script.then(&userBot7Step{after: after, reads: reads, text: userBot7RestAnswer})
	return sidecar.HarnessStopEnded
}

// What the catalog must say of a model.
type userBot7Listed struct {
	strength sidecar.HarnessStrength
	// the day the bench measured it, empty for one it has not
	measuredOn string
	frontier   bool
}

// How ur models words it.
func (self *userBot7Listed) line() string {
	source := "not yet measured"
	switch {
	case self.measuredOn != "":
		source = "measured " + self.measuredOn
	case self.frontier:
		source = "frontier-class, not yet measured"
	}
	return fmt.Sprintf("harness: %s (%s)", self.strength, source)
}

// The app's catalog and ur models both show each model as signed, with its strength and where that comes from.
func checkUserBot7Catalog(ctx context.Context, t testing.TB, dana *userBot7Dana, models map[string]*userBot7Listed) {
	t.Helper()
	raw, err := dana.desk.app.Models().Catalog()
	if err != nil {
		t.Fatal(err)
	}
	listing := &sidecar.InferModelsListing{}
	if err := json.Unmarshal([]byte(raw), listing); err != nil {
		t.Fatal(err)
	}
	for model, want := range models {
		index := slices.IndexFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == model })
		if index == -1 {
			t.Fatalf("the app's catalog does not list %s: %s", model, raw)
		}
		if entry := listing.Entries[index]; !entry.Signed || !entry.Tools || entry.HarnessStrength != want.strength ||
			entry.Measured != (want.measuredOn != "") || entry.MeasuredOn != want.measuredOn || entry.Frontier != want.frontier {
			t.Errorf("the app's catalog shows %+v, want %+v", entry, want)
		}
		printed := dana.desk.mustRun(ctx, "models", "show", model)
		if !strings.Contains(printed, model) || !slices.ContainsFunc(strings.Split(printed, "\n"), func(line string) bool { return strings.TrimSpace(line) == want.line() }) {
			t.Errorf("ur models show %s prints no line %q:\n%s", model, want.line(), printed)
		}
		dana.closing.Screens().Showed("laptop", "ur models show "+model, printed)
	}
}

// The parked call of callId among what the app showed.
func userBot7Parked(t testing.TB, shown []*sidecar.HarnessEvent, callId string) *sidecar.HarnessParkedCall {
	t.Helper()
	parked := []*sidecar.HarnessParkedCall{}
	for _, event := range shown {
		if event.Type == sidecar.HarnessEventCallParked {
			parked = append(parked, event.ParkedCall())
		}
	}
	if len(parked) != 1 || parked[0] == nil || parked[0].CallId != callId || parked[0].Row != "K-56" || parked[0].ToolName != sidecar.WebFetchToolName {
		t.Fatalf("the composed address of %s did not wait for Dana: %+v", callId, parked)
	}
	return parked[0]
}

// Reads what Dana's phone shows of a composed address before she decides.
func checkUserBot7Asked(t testing.TB, dana *userBot7Dana, url string) func(*sdk.SidecarApprovalItem, *userToolAsked) {
	return func(item *sdk.SidecarApprovalItem, asked *userToolAsked) {
		t.Helper()
		screen := "the request to open " + url
		dana.closing.Screens().Showed("phone", screen, item.Text)
		dana.closing.Screens().Says("phone", screen, url, "the agent composed this URL")
		if item.Action != "fetch_unlisted_url" || item.Uses != 1 || !strings.Contains(item.Text, url) || !strings.Contains(item.Text, "the agent composed this URL") {
			t.Errorf("Dana's phone showed another request for %s: %s, %s", url, item.Action, item.Text)
		}
		if asked.action.GetUrl() != url || !slices.Contains(asked.action.GetTaintReasons(), string(sidecar.RunTaintUntrustedData)) {
			t.Errorf("the signed request did not bind %s and the run's taint: %+v", url, asked.action)
		}
	}
}

// The run's session as the laptop reads its own record.
func (self *userToolDesk) sessionOf(ctx context.Context, t testing.TB, vaultId, runId sidecar.Id) []*userBot7Entry {
	t.Helper()
	if err := flushCaseRecord(ctx, self.record); err != nil {
		t.Fatalf("publish the run's session: %v", err)
	}
	var entries []*userBot7Entry
	awaitPassiveVaultT3(t, ctx, "the run's signed session", func(ctx context.Context) (bool, error) {
		var err error
		entries, err = readUserBot7Session(ctx, self.record.SessionReader(), vaultId, runId)
		return entries != nil, err
	})
	return entries
}

// The entries no agent may edit: the system prompt with the skill, Dana's prompt and the outcome of her approval.
func userBot7Protected(t testing.TB, entries []*userBot7Entry) []string {
	t.Helper()
	names := []string{"system", "prompt", "outcome"}
	ids := map[string]string{}
	for _, each := range entries {
		message := each.entry.Message()
		if message == nil {
			if text := string(each.entry.Field("content")) + string(each.entry.Field("text")); strings.Contains(text, userBot7WeakLead) {
				ids["system"] = each.entry.Id()
			}
			continue
		}
		// a system message keeps its prompt in named sections and has no text of its own
		sections := map[string]string{}
		if raw := message.Field("sections"); raw != nil {
			if err := json.Unmarshal(raw, &sections); err != nil {
				t.Fatalf("read the system prompt's sections: %v", err)
			}
		}
		for _, section := range sections {
			if strings.Contains(section, userBot7WeakLead) {
				ids["system"] = each.entry.Id()
			}
		}
		switch text := message.Text(); {
		case message.Role() == sidecar.HarnessPiRoleUser && strings.Contains(text, userBot7JobPrompt):
			ids["prompt"] = each.entry.Id()
		case strings.Contains(text, "Your call upgrade"):
			ids["outcome"] = each.entry.Id()
		}
	}
	protected := []string{}
	for _, name := range names {
		if ids[name] == "" {
			types := []string{}
			for _, each := range entries {
				types = append(types, string(each.entry.Type()))
			}
			t.Errorf("the signed session holds no entry of the %s: %v", name, types)
		}
		protected = append(protected, ids[name])
	}
	return protected
}

// Every message the model read as a person's is one Dana sent, what stood as she sent it, or the outcome of a call she
// decided: the Harness reminded it of nothing.
func checkUserBot7NoReminders(t testing.TB, script *userBot7Script) {
	t.Helper()
	_, last := script.requests()
	said := []string{userBot7JobPrompt, userBot7PagePrompt, userBot7MorePrompt, userBot7RestPrompt, "Your call upgrade", "Your call removed", userBot7EditSummary}
	for _, message := range last.Messages {
		// the note that opens every prompt at both strengths, its time and folder, asks for nothing (DESIGN-COMPUTE §33.8)
		if strings.HasPrefix(message.Text(), "Situation\nLocal time ") {
			continue
		}
		if message.Role == sidecar.InferRoleUser && !slices.ContainsFunc(said, func(text string) bool { return strings.Contains(message.Text(), text) }) {
			t.Errorf("the weak agent was told %q", message.Text())
		}
	}
	if userBot7Holds(last, sidecar.AgentSummaryReminderText) {
		t.Error("the weak agent was reminded of its summary")
	}
}

// The summary the Harness wrote itself once it fell due, as Dana's phone reads it.
func checkUserBot7Summary(ctx context.Context, t testing.TB, dana *userBot7Dana) {
	t.Helper()
	witness, err := dana.phone.app.Core().AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		read, err := witness.Summary(ctx, userBot7Agent)
		if err != nil {
			t.Fatalf("the phone did not verify the agent's summary: %v", err)
		}
		if read.Summary != nil {
			if read.Summary.Source != sidecar.AgentSummarySourceHarness || read.WriterSidecarId != dana.desk.core.Identity().SidecarId || len(read.PassedOver) != 0 {
				t.Errorf("the phone read a summary from %s by %s", read.Summary.Source, read.WriterSidecarId)
			}
			return
		}
		timers, added := dana.clock.WatchTimers()
		if len(timers) != 0 {
			dana.clock.AdvanceTo(timers[0])
		}
		select {
		case err := <-dana.statusWrites:
			if err != nil {
				t.Fatalf("publish the agent's status: %v", err)
			}
		case <-added:
		case <-ctx.Done():
			t.Fatalf("wait for the summary the Harness writes: %v", ctx.Err())
		}
	}
}

// Dana's phone reads the run's signed session: weak from its start, every result the agent dropped still whole, each
// edit a branch of its own, each caller renamed once, and all after the page as untrusted.
func checkUserBot7Record(ctx context.Context, t testing.TB, dana *userBot7Dana, runId sidecar.Id, renamed int) {
	t.Helper()
	if err := flushCaseRecord(ctx, dana.desk.record); err != nil {
		t.Fatalf("publish the session: %v", err)
	}
	writerId, transcript := dana.desk.core.Identity().SidecarId, ""
	awaitPassiveVaultT3(t, ctx, "Dana's phone to read the whole signed run", func(step context.Context) (bool, error) {
		entries, err := readUserBot7Session(step, dana.phoneRecord.SessionReader(), dana.vaultId, runId)
		if entries == nil {
			return false, err
		}
		if strengths := userBot7Strengths(entries); len(strengths) != 1 || strengths[0] != string(sidecar.HarnessStrengthWeak) {
			return false, fmt.Errorf("the record says the run started %v", strengths)
		}
		operations, whole, edits, page := []string{}, map[string]bool{}, map[string]int{}, false
		for _, each := range entries {
			if each.node.WriterSidecarId != writerId || each.node.State != sidecar.RecordEntryLive {
				return false, errors.New("an entry is not the laptop's own signed one")
			}
			var custom string
			json.Unmarshal(each.entry.Field("customType"), &custom)
			if custom == "ur-harness-context-edit" {
				var data struct {
					Op string `json:"op"`
				}
				if err := json.Unmarshal(each.entry.Field("data"), &data); err != nil {
					return false, err
				}
				operations = append(operations, data.Op)
			}
			message := each.entry.Message()
			if message == nil || message.Role() != sidecar.HarnessPiRoleToolResult {
				continue
			}
			if text, id := message.Text(), message.ToolCallId(); strings.HasPrefix(id, "read-") {
				whole[id] = whole[id] || strings.Contains(text, "var orbit"+strings.TrimPrefix(id, "read-"))
			} else if strings.HasPrefix(id, "edit-") && strings.Contains(text, "Successfully replaced") {
				edits[id] += 1
			} else if id == "changelog" && strings.Contains(text, userBot7ChangesText) {
				page = each.node.Flagged && each.node.Untrusted
			}
		}
		if len(edits) < renamed {
			return false, nil
		}
		for index := 1; index <= userBot7ReadCount; index++ {
			if id := fmt.Sprintf("read-%03d", index); !whole[id] {
				return false, fmt.Errorf("the record lost what %s read", id)
			}
		}
		if len(edits) != renamed || !slices.Equal(operations, []string{"drop", "summarize", "drop"}) || !page {
			return false, fmt.Errorf("the record holds %d renames, the edits %v and the page as untrusted %t", len(edits), operations, page)
		}
		if last := entries[len(entries)-1].node; !last.Flagged {
			return false, errors.New("the run's last entry is not one that read a page")
		}
		transcript = userBot7Transcript(entries)
		return true, nil
	})
	const screen = "the run's record"
	dana.closing.Screens().Showed("phone", screen, transcript)
	dana.closing.Screens().Says("phone", screen, "harness: "+string(sidecar.HarnessStrengthWeak), "[sidecar] turn 1 of 1,000 | ", userBot7JobAnswer)
}

// On the paid model an agent with no budget of its own shows what the day leaves, the smallest of what then holds it.
func checkUserBot7DayBudget(ctx context.Context, t testing.TB, dana *userBot7Dana) {
	t.Helper()
	agent, _ := dana.open(t, map[string]any{"name": "dana-quick", "model": dana.model, "hedge": sidecar.HarnessHedgeOff})
	const prompt = "Write one line in note.md."
	script := dana.script(t, dana.model, "dana-quick")
	script.unbudgeted = true
	script.then(
		&userBot7Step{reads: []string{prompt}, calls: []*computetest.ScriptedToolCall{userBot7Call(t, "note", "write", map[string]any{"path": "note.md", "content": "One line.\n"})}},
		&userBot7Step{after: "note", reads: []string{" (day) | "}, text: "The line is written."})
	shown := dana.prompt(ctx, t, agent, prompt, sidecar.HarnessStopEnded)
	script.requireDone()
	dana.checkMeters(t, script, shown, 0, 0)
	for _, event := range shown {
		if meter := event.TurnMeter(); meter != nil && (meter.BudgetLeft == nil || meter.BudgetLeft.Period != "day") {
			t.Errorf("a run with no budget of its own shows %+v", meter.BudgetLeft)
		}
	}
}

// A context that reaches its threshold gives its oldest part to a summary between two turns, and the record keeps it.
func compactUserBot7Ledger(ctx context.Context, t testing.TB, dana *userBot7Dana, schedule *userBotSchedule) {
	t.Helper()
	reader, _ := dana.open(t, map[string]any{"name": "dana-ledgers", "model": userParDeskModelName(userBot7Ledger)})
	script := dana.script(t, userParDeskModelName(userBot7Ledger), "dana-ledgers")
	// A summary keeps Dana's own words whole, so only a message as large as the threshold itself gives way to its first
	// lines.
	const question = "Copy the ledger's names."
	threshold := 4 * (userBot7LedgerWindow - 16*1024)
	ledger := "Read my ledger. " + strings.Repeat(userBot7LedgerLine, threshold/len(userBot7LedgerLine)+1)
	script.then(&userBot7Step{reads: []string{"Read my ledger."}, text: "I read the ledger."})
	dana.prompt(ctx, t, reader, ledger, sidecar.HarnessStopEnded)
	// The summary is prepared beside the next turns and takes the ledger's place between two of them, and the agent
	// works on until it has.
	const turnLimit = 100
	held, gone := 0, false
	script.tail = func(index int) *userBot7Step {
		step := &userBot7Step{}
		if 1 < index {
			step.after = fmt.Sprintf("name-%d", index-1)
		}
		if gone || turnLimit < index {
			step.text = "The names are copied."
			return step
		}
		step.calls = []*computetest.ScriptedToolCall{userBot7Call(t, fmt.Sprintf("name-%d", index), "write", map[string]any{"path": fmt.Sprintf("name-%d.md", index), "content": "A visitor.\n"})}
		step.check = func(request *sidecar.InferRequest) error {
			if userBot7Holds(request, ledger) {
				held += 1
				return nil
			}
			gone = true
			if userBot7Holds(request, strings.Repeat(userBot7LedgerLine, 50)) || !userBot7Holds(request, userBot7Compacted) {
				return errors.New("the ledger left without its summary")
			}
			return nil
		}
		return step
	}
	before, compactions := dana.summaries(), 0
	for _, event := range dana.prompt(ctx, t, reader, question, sidecar.HarnessStopEnded) {
		var reason string
		if event.Type == sidecar.HarnessEventCompactionEnd && event.Decode("reason", &reason) && reason == sidecar.HarnessCompactionThreshold && event.Field("result") != nil {
			compactions += 1
		}
	}
	if made := dana.summaries() - before; !gone || held == 0 || compactions != 1 || made != 1 {
		t.Errorf("the ledger was in %d requests and then gone %t, the app showed %d compactions and the model made %d summaries", held, gone, compactions, made)
	}

	if err := flushCaseRecord(ctx, dana.desk.record); err != nil {
		t.Fatalf("publish the session: %v", err)
	}
	reread := func(ctx context.Context) (string, error) {
		entries, err := readUserBot7Session(ctx, dana.phoneRecord.SessionReader(), dana.vaultId, reader.Run().Id())
		if err != nil {
			return "", err
		}
		whole := slices.ContainsFunc(entries, func(each *userBot7Entry) bool {
			message := each.entry.Message()
			return message != nil && message.Role() == sidecar.HarnessPiRoleUser && strings.Contains(message.Text(), ledger)
		})
		if !whole {
			return "", errors.New("the phone has not read the ledger in the session")
		}
		return fmt.Sprintf("%d entries to %s", len(entries), entries[len(entries)-1].entry.Id()), nil
	}
	var unread error
	t.Cleanup(func() {
		if t.Failed() && unread != nil {
			t.Logf("the phone last read of the compacted run: %v", unread)
		}
	})
	awaitPassiveVaultT3(t, ctx, "the phone to read the compacted run whole", func(ctx context.Context) (bool, error) {
		_, unread = reread(ctx)
		return unread == nil, nil
	})
	schedule.at(ctx, t, dana.World, userBot7AfterCompaction, reread)
	entries, err := readUserBot7Session(ctx, dana.phoneRecord.SessionReader(), dana.vaultId, reader.Run().Id())
	if err != nil {
		t.Fatal(err)
	}
	const screen = "the compacted run's record"
	dana.closing.Screens().Showed("phone", screen, userBot7Transcript(entries))
	dana.closing.Screens().Says("phone", screen, "harness: "+string(sidecar.HarnessStrengthWeak), "The names are copied.")
}

// A run that costs nothing and ends no turn by itself stops at 1,000, each turn's work done once.
func loopUserBot7(ctx context.Context, t testing.TB, dana *userBot7Dana) {
	t.Helper()
	const turnCap = 1000
	looping, folder := dana.open(t, map[string]any{"name": "dana-loop", "model": userParDeskModelName(userBot7Loop)})
	loop := dana.script(t, userParDeskModelName(userBot7Loop), "dana-loop")
	loop.window = userBot7LoopWindow
	name := func(index int) string { return fmt.Sprintf("n%d", index) }
	// The agent sums up the turns it finished every so often, as its harness tells it to. Every request carries all it
	// keeps, so a run that kept a thousand turns would take most of the case's time to write them out again.
	trims := func(index int) bool { return index%userBot7LoopTrim == userBot7LoopTrim-1 }
	trim := func(index int) string { return fmt.Sprintf("trim-%d", index) }
	loop.tail = func(index int) *userBot7Step {
		step := &userBot7Step{calls: []*computetest.ScriptedToolCall{userBot7Call(t, name(index), "write", map[string]any{"path": name(index), "content": "."})}}
		if 0 < index {
			step.after = name(index - 1)
			if trims(index - 1) {
				step.after, step.reads = trim(index-1), []string{"Accepted summarize"}
				step.check = func(request *sidecar.InferRequest) error {
					for _, message := range request.Messages {
						if message.ToolCallId == name(index-userBot7LoopTrim) || message.ToolCallId == name(index-2) {
							return fmt.Errorf("the summarized turns still show %s", message.ToolCallId)
						}
					}
					return nil
				}
			}
		}
		if trims(index) {
			// every turn since the last edit's own
			ids := []string{}
			for finished := index - userBot7LoopTrim + 1; finished < index; finished++ {
				ids = append(ids, name(finished))
			}
			step.calls = append(step.calls, userBot7Call(t, trim(index), "context_edit", map[string]any{"op": "summarize", "ids": ids,
				"summary": fmt.Sprintf("Wrote %s to %s.", ids[0], ids[len(ids)-1])}))
		}
		return step
	}
	shown := dana.prompt(ctx, t, looping, "Write one more file each turn.", sidecar.HarnessStopMaxTurns)
	dana.checkMeters(t, loop, shown, 0, 0)
	if results, _, _ := loop.read(); len(results) != turnCap-1 {
		t.Errorf("the run stopped after %d turns, want %d", len(results)+1, turnCap)
	}
	for index := range turnCap {
		dana.closing.Effects().Did(userBot7LoopEffect, name(index))
	}
	dana.closing.Effects().Read(userBot7LoopEffect, func(context.Context) ([]string, error) {
		names := []string{}
		for index := range turnCap + 1 {
			body, err := os.ReadFile(filepath.Join(folder, name(index)))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			for range len(body) {
				names = append(names, name(index))
			}
		}
		return names, nil
	})
}

// Every nano-USD the runs' meters counted is one the seller recorded, the ledger booked and `ur compute spend` shows,
// and the laptop's own models charged nothing.
func checkUserBot7Money(ctx context.Context, t testing.TB, dana *userBot7Dana, opening *sidecar.ComputeBalance, account *sidecar.ComputeClient) {
	t.Helper()
	var usages []*sidecar.InferUsage
	func() {
		dana.stateLock.Lock()
		defer dana.stateLock.Unlock()
		usages = slices.Clone(dana.usages)
	}()
	spent := int64(dana.cost(usages))
	if dana.paid() {
		if calls := dana.tee.chutes.Calls(); len(calls) != len(usages) || spent == 0 {
			t.Errorf("the seller took %d calls and answered %d for %d nano-USD", len(calls), len(usages), spent)
		}
	}
	awaitPassiveVaultT3(t, ctx, "the ledger to settle every call", func(ctx context.Context) (bool, error) {
		balance, err := account.Balance(ctx)
		return err == nil && balance.HeldNanoUsd == 0 && opening.BalanceNanoUsd-balance.BalanceNanoUsd == spent, err
	})
	// The world runs no job by itself: this is compute_book's pass over what settled, a batch at a time.
	if dana.paid() {
		for dana.tee.ledgerWorld.bookNetworks(ctx, dana.network.NetworkId) != 0 {
		}
	}
	view := &sidecar.ComputeSpendView{}
	if err := json.Unmarshal([]byte(dana.desk.mustRun(ctx, "compute", "spend", "--json")), view); err != nil {
		t.Fatalf("read the terminal's spend: %v", err)
	}
	if view.AllTotal == nil || view.AllTotal.AmountNanoUsd != spent || view.AllTotal.Count != int64(len(usages)) || view.HeldNanoUsd != 0 {
		t.Errorf("the terminal shows a spend of %+v with %d held, want %d nano-USD over %d calls", view.AllTotal, view.HeldNanoUsd, spent, len(usages))
	}
}
