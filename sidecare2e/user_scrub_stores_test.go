//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-8 (INTEGRATION.md; DESIGN-COMPUTE 37.13): what an attached harness's transcript held is sealed as its marker and
// asked about once, and each file the harness keeps itself is named, asked about each time and changed only where Dana
// says so, one that is still open once its session ends. Claude Code's session is a long chat, of more turns than one
// CUT of the search index lists, so the erasure of what the token stood in goes out in parts (DESIGN-DETAILS 15.2.13).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A token of a published format, made up here.
const scrubPrintedToken = "ghp_" + "q7Rk2ZtW9xLbV4mNc8HdYs1JgPf5AeUo3TiX"

// What Claude Code writes of a shell that printed the token, twice over, and of a session under Remote Control.
const (
	scrubClaudeTurns = `{"parentUuid":null,"isSidechain":%[3]t,"userType":"external","cwd":%[2]q,"sessionId":%[1]q,"version":"2.1.334","type":"user","message":{"role":"user","content":"Deploy the app."},"uuid":"turn-1"}
{"parentUuid":"turn-1", "isSidechain":%[3]t,"cwd":%[2]q,"sessionId":%[1]q,"version":"2.1.334","type":"assistant","message":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"cat deploy.env"}}]},"uuid":"turn-2"}
{"parentUuid":"turn-2","isSidechain":%[3]t,"cwd":%[2]q,"sessionId":%[1]q,"version":"2.1.334","type":"user","message":{"role":"user","content":[{"tool_use_id":"toolu_1","type":"tool_result","content":"the deploy token is %[4]s"}]},"toolUseResult":{"stdout":"the deploy token is %[4]s","stderr":""},"uuid":"turn-3"}
`
	scrubClaudeRemote = `{"type":"system","subtype":"bridge_status","content":"Remote Control is on","sessionId":%q,"version":"2.1.334","uuid":"turn-0"}` + "\n"
	scrubClaudeAsked  = `{"display":"deploy with %s","pastedContents":{},"timestamp":1796428800000,"project":%q,"sessionId":%q}` + "\n"
	scrubCodexTurns   = `{"timestamp":"2026-12-05T00:00:00.000Z","type":"session_meta","payload":{"id":%[1]q,"cwd":%[2]q,"originator":"codex_cli_rs","cli_version":"0.172.0"}}
{"timestamp":"2026-12-05T00:00:01.000Z","type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{\"command\":[\"cat\",\"deploy.env\"]}","call_id":"call_1"}}
{"timestamp":"2026-12-05T00:00:02.000Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call_1","output":"the deploy token is %[3]s"}}
`
	scrubCodexSnapshot = "# Snapshot file\nexport DEPLOY_TOKEN=%s\n"
)

// How many turns Dana's long chat had before the token was printed: more than the 256 documents one CUT lists.
const scrubLongChatTurnCount = 300

// What Claude Code writes of a session of turnCount turns.
func scrubLongChat(id, repo string, turnCount int) string {
	lines := strings.Builder{}
	for turn := range turnCount {
		fmt.Fprintf(&lines, `{"parentUuid":null,"isSidechain":false,"userType":"external","cwd":%q,"sessionId":%q,"version":"2.1.334","type":"user","message":{"role":"user","content":"What does step %d of the deploy do?"},"uuid":"asked-%d"}`+"\n", repo, id, turn, turn)
		fmt.Fprintf(&lines, `{"parentUuid":"asked-%d","isSidechain":false,"cwd":%q,"sessionId":%q,"version":"2.1.334","type":"assistant","message":{"id":"msg_old_%d","type":"message","role":"assistant","content":[{"type":"text","text":"Step %d copies one folder."}]},"uuid":"told-%d"}`+"\n", turn, repo, id, turn, turn, turn)
	}
	return lines.String()
}

// One file a harness keeps itself: what it is, and what the harness wrote there.
type scrubStore struct {
	kind, path string
	written    []byte
}

// One recorded session of a harness attached to the laptop, and the files its harness keeps of it.
type scrubSession struct {
	id string
	// the harness as a person reads it
	name    string
	runId   sidecar.Id
	harness *sidecartest.FakeHarness
	// its transcript first, which its hooks name
	stores []*scrubStore
}

// Starts a session of harness, whose agent then prints the token in a shell, as the harness files it in stores.
func (self *userRestoreMcp) startPrinting(ctx context.Context, t testing.TB, repo, harness, name, id string, stores ...*scrubStore) *scrubSession {
	t.Helper()
	session := &scrubSession{id: id, name: name, stores: stores}
	for _, store := range stores {
		if err := errors.Join(os.MkdirAll(filepath.Dir(store.path), 0o700), os.WriteFile(store.path, store.written, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	session.harness = sidecartest.NewFakeHarness(self.processes, 1, harness, repo, func(hello *sidecar.DaemonHello, payload []byte) error {
		return self.server.HandleHook(ctx, hello, self.networkId, self.network, &mcp.HookEventParams{Payload: payload, ByteCount: int64(len(payload))})
	})
	session.hook(t, "SessionStart", map[string]any{"source": "startup", "model": "fixture-model"})
	session.hook(t, "PostToolUse", map[string]any{"tool_name": "Bash", "tool_use_id": "toolu_" + id,
		"tool_input": map[string]any{"command": "cat deploy.env"}, "tool_response": map[string]any{"stdout": "the deploy token is " + scrubPrintedToken, "stderr": ""}})
	session.runId = self.boundRun(ctx, t, id)
	return session
}

// The run a harness's session is captured in.
func (self *userRestoreMcp) boundRun(ctx context.Context, t testing.TB, sessionId string) sidecar.Id {
	t.Helper()
	files, err := self.runs.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(files, func(run *sidecar.RunFile) bool { return slices.Contains(run.SessionIds, sessionId) })
	if index < 0 {
		t.Fatalf("the session %s is bound to no run", sessionId)
	}
	return files[index].RunId
}

// One hook of the session's, naming its transcript as the harness does.
func (self *scrubSession) hook(t testing.TB, event string, fields map[string]any) {
	t.Helper()
	fields["transcript_path"] = self.stores[0].path
	if err := self.harness.Hook(self.harness.Payload(self.id, event, fields)); err != nil {
		t.Fatalf("capture the session's %s: %v", event, err)
	}
}

// Holds that each of the session's files is as its harness wrote it, or with marker given, the same but for the token.
func (self *scrubSession) checkStores(t testing.TB, when, marker string) {
	t.Helper()
	for _, store := range self.stores {
		want := store.written
		if marker != "" {
			want = bytes.ReplaceAll(want, []byte(scrubPrintedToken), []byte(marker))
		}
		held, err := os.ReadFile(store.path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(held, want) {
			t.Errorf("%s, %s's %s holds the token in %d places and is %d bytes, not %d", when, self.name, store.kind,
				bytes.Count(held, []byte(scrubPrintedToken)), len(held), len(want))
		}
		if info, err := os.Stat(store.path); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s, %s's %s has another mode: %v", when, self.name, store.kind, err)
		}
	}
}

// The rows a screen shows for the session's files in state, each with the sentence for that state and with "Redact there
// too" where it is offered.
func (self *scrubSession) rows(state, reason string) []sdk.SidecarPrivacyStore {
	// the sentence that the screen says of a file in that state
	statusId := map[string]string{
		sidecar.RedactionStoreOffered:  sdk.SidecarPrivacyStoreFound,
		sidecar.RedactionStoreWaiting:  sdk.SidecarPrivacyStoreInUse,
		sidecar.RedactionStoreRedacted: sdk.SidecarPrivacyStoreRedacted,
	}[state]
	rows := []sdk.SidecarPrivacyStore{}
	for _, store := range self.stores {
		rows = append(rows, sdk.SidecarPrivacyStore{Harness: self.name, Kind: store.kind, Path: store.path, StatusId: statusId,
			Count: bytes.Count(store.written, []byte(scrubPrintedToken)), State: state, Reason: reason, CanRedact: state == sidecar.RedactionStoreOffered})
	}
	return rows
}

// Dana's Privacy screen, kept open while she answers what it asks.
type scrubStoresScreen struct {
	view *sdk.SidecarPrivacyViewController
}

// Holds that the screen lists the files want names and no other, every known one searched, and has no more to say with any.
func (self *scrubStoresScreen) check(t testing.TB, when string, want ...[]sdk.SidecarPrivacyStore) *sdk.SidecarPrivacySnapshot {
	t.Helper()
	snapshot := self.view.GetSnapshot()
	for snapshot.StoresRemaining {
		// a search is bounded in time, and the next goes on from there
		if err := self.view.SearchStores(snapshot.Version, -1); err != nil {
			t.Fatalf("%s, search the rest of the harnesses' files: %v", when, err)
		}
		snapshot = self.view.GetSnapshot()
	}
	shown := []sdk.SidecarPrivacyStore{}
	for index := range snapshot.Stores.Len() {
		store := *snapshot.Stores.Get(index)
		// a tap names the file by its place in the list, and none of these has more to say than its sentence
		if store.Index != index || store.NoteIds == nil || store.NoteIds.Len() != 0 {
			t.Errorf("%s, the file %s stands at %d and says that it is %d, with the notes %+v", when, store.Path, index, store.Index, store.NoteIds)
		}
		store.Version, store.Index, store.NoteIds = 0, 0, nil
		shown = append(shown, store)
	}
	byPath := func(a, b sdk.SidecarPrivacyStore) int { return strings.Compare(a.Path, b.Path) }
	expected := slices.Concat(want...)
	slices.SortFunc(shown, byPath)
	slices.SortFunc(expected, byPath)
	if !slices.Equal(shown, expected) || snapshot.StoresIncomplete {
		t.Fatalf("%s, the screen names, complete %t:\n%+v\nand not\n%+v", when, !snapshot.StoresIncomplete, shown, expected)
	}
	return snapshot
}

// Taps "Redact there too" on the file at path, or with all, on every one of its harness's.
func (self *scrubStoresScreen) redact(t testing.TB, path string, all bool) {
	t.Helper()
	snapshot := self.view.GetSnapshot()
	for index := range snapshot.Stores.Len() {
		if snapshot.Stores.Get(index).Path == path {
			if err := self.view.RedactStore(snapshot.Version, index, all); err != nil {
				t.Fatalf("redact in %s too: %v", filepath.Base(path), err)
			}
			return
		}
	}
	t.Fatalf("the screen does not name %s", filepath.Base(path))
}

// Holds that destinations are want, in any order.
func checkScrubDestinations(t testing.TB, when string, destinations, want []scrubDestination) {
	t.Helper()
	sorted := func(of []scrubDestination) []scrubDestination {
		return slices.SortedFunc(slices.Values(of), func(a, b scrubDestination) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
	}
	if !slices.Equal(sorted(destinations), sorted(want)) {
		t.Errorf("%s, the token went to %+v, and Dana is told of %+v", when, want, destinations)
	}
}

// Two recorded sessions printed a token, which their harnesses keep in five files. Dana is asked about it once, redacts
// it, and is offered each file: Claude Code's three are rewritten in place, and Codex's two stay as they are and are
// named. A third session's file, still open, is rewritten once the session ends. What a harness's vendor holds is named
// among the places the token went and never offered.
func TestE2eUserScrub8(t *testing.T) {
	run := newSafeQualification(t, "SCRUB-8", "default", 4)
	runScrubDesk(t, &scrubDesk{}, &safeDeskArgs{Case: "SCRUB-8", Privacy: scrubCloseWatched, Name: "dana-stores"}, func(t testing.TB, ctx context.Context, desk *scrubDesk) {
		gitPath, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		privacy, audit := watchSafePrivacy(t, desk.world, scrubPrintedToken), newScrubAudit(map[string]string{"the token": scrubPrintedToken})
		repo := newUserRestoreWorktree(ctx, t, gitPath, map[string]string{"README.md": "The app.\n"})
		home, attached := t.TempDir(), newUserRestoreMcp(t, desk.laptop, gitPath)
		store := func(kind, path, format string, args ...any) *scrubStore {
			return &scrubStore{kind: kind, path: filepath.Join(home, path), written: fmt.Appendf(nil, format, args...)}
		}

		claude := attached.startPrinting(ctx, t, repo, sidecartest.FakeHarnessClaudeCode, "Claude Code", "claude-prints",
			store(sidecar.RedactionStoreTranscript, ".claude/projects/app/claude-prints.jsonl", "%s%s",
				scrubLongChat("claude-prints", repo, scrubLongChatTurnCount), fmt.Sprintf(scrubClaudeTurns, "claude-prints", repo, false, scrubPrintedToken)),
			store(sidecar.RedactionStoreSubagent, ".claude/projects/app/claude-prints/subagents/agent-1.jsonl", scrubClaudeTurns, "claude-prints", repo, true, scrubPrintedToken),
			store(sidecar.RedactionStoreHistory, ".claude/history.jsonl", scrubClaudeAsked, scrubPrintedToken, repo, "claude-prints"))
		codex := attached.startPrinting(ctx, t, repo, sidecartest.FakeHarnessCodex, "Codex", "codex-prints",
			store(sidecar.RedactionStoreTranscript, ".codex/sessions/2026/12/05/rollout-2026-12-05T00-00-00-codex-prints.jsonl", scrubCodexTurns, "codex-prints", repo, scrubPrintedToken),
			store(sidecar.RedactionStoreShellSnapshot, ".codex/shell_snapshots/codex-prints.sh", scrubCodexSnapshot, scrubPrintedToken))
		claude.hook(t, "Stop", map[string]any{})
		claude.hook(t, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
		claude.harness.Exit()
		codex.hook(t, "Stop", map[string]any{})
		codex.harness.Exit()

		run.pass(t, desk.world, 0)
		// 1. both transcripts are in the record with the token as written, and Dana is asked once. A hook is answered before
		// its session's text is taken, so the question names a session's harness a moment after the hook
		want := []scrubDestination{
			{kind: sidecar.RedactionSentToHarness, provider: "Anthropic", model: "Claude Code", label: "none", runId: claude.runId},
			{kind: sidecar.RedactionSentToHarness, provider: "OpenAI", model: "Codex", label: "none", runId: codex.runId},
		}
		desk.awaitTranscripts(ctx, t, scrubPrintedToken, claude, codex)
		list := awaitScrubReaders(ctx, t, desk.desktop, len(want))
		if len(list.Entries) != 1 || len(list.Asks) != 1 || !list.Asks[0].Open() || list.Asks[0].RunId == nil || *list.Asks[0].RunId != claude.runId {
			t.Fatalf("Dana is asked %d questions about %d values, not one about the token", len(list.Asks), len(list.Entries))
		}
		entry := list.Entries[0]
		marker := "[REDACTED:" + entry.Rule + ":" + entry.Id[:8] + "]"
		caveats := entry.Caveats()
		if destinations := scrubDestinations(t, caveats); !slices.Equal(destinations, want) {
			t.Fatalf("the token was read by %+v, and the question says %+v", want, destinations)
		}
		card := &scrubStoresScreen{view: desk.desktop.OpenRunPrivacyViewController(claude.runId.String())}
		defer card.view.Close()
		shown := startScrubPrivacy(ctx, t, card.view)
		checkScrubRow(t, "the run's card", shown.Entries, sidecar.RedactionStateAsked, caveats)
		if shown.Stores.Len() != 0 {
			t.Errorf("the card names %d of the harnesses' files before Dana decided", shown.Stores.Len())
		}
		desk.shareList(t)
		desk.checkTranscripts(ctx, t, nil, scrubPrintedToken, claude, codex)

		run.pass(t, desk.world, 1)
		// 2. Dana redacts it: the record's copies are rewritten, and the card names the five files with "Redact there too", and none has changed
		if err := card.view.Decide(shown.Version, 0, false, false); err != nil {
			t.Fatalf("redact the token from its card: %v", err)
		}
		shown = card.check(t, "after Dana's redaction", claude.rows(sidecar.RedactionStoreOffered, ""), codex.rows(sidecar.RedactionStoreOffered, ""))
		if shown.Questions != 0 || shown.Entries.Len() != 0 {
			t.Errorf("the run's card still asks %d questions about %d values", shown.Questions, shown.Entries.Len())
		}
		if unsearched := shown.StoresUnsearched.Len(); unsearched != 0 {
			t.Errorf("%d harnesses' files are not searched", unsearched)
		}
		claude.checkStores(t, "after Dana's redaction", "")
		codex.checkStores(t, "after Dana's redaction", "")

		desk.awaitRewritten(ctx, t, entry.Id)
		desk.checkTranscripts(ctx, t, audit, marker, claude, codex)
		desk.checkIndexErased(ctx, t)

		run.pass(t, desk.world, 2)
		// 3. she says yes for Claude Code's three. Codex's two stay, are named, and are asked about again in the terminal,
		// where she says no
		card.redact(t, claude.stores[0].path, true)
		card.check(t, "after Dana's yes for Claude Code's", claude.rows(sidecar.RedactionStoreRedacted, ""), codex.rows(sidecar.RedactionStoreOffered, ""))
		claude.checkStores(t, "after Dana's yes", marker)
		codex.checkStores(t, "after Dana's yes for Claude Code's", "")
		const question = "Redact there too, in "
		answered, err := userHumanTerminal(t, desk.terminal.command(ctx, desk.terminal.executable, "redactions", "stores", entry.Id),
			userHumanPrompt{prompt: question, answer: "n"}, userHumanPrompt{prompt: question, answer: "n"})
		if err != nil || strings.Count(answered, question) != 2 || !strings.Contains(answered, "No harness's file was changed.") {
			t.Fatalf("ur redactions stores: %v\n%s", err, answered)
		}
		for _, words := range []string{
			fmt.Sprintf("Also in Codex's session transcript %q: 1 place.", codex.stores[0].path), fmt.Sprintf("Also in Codex's shell snapshot %q: 1 place.", codex.stores[1].path),
			fmt.Sprintf("Redacted in Claude Code's session transcript %q: 2 places.", claude.stores[0].path),
		} {
			if !strings.Contains(answered, words) {
				t.Errorf("ur redactions stores does not say %s:\n%s", words, answered)
			}
		}
		codex.checkStores(t, "after Dana's no", "")

		run.pass(t, desk.world, 3)
		// 4. a third session, under Remote Control and still open, holds it too. Its file waits for the session's end, and
		// what the harness writes meanwhile is redacted with the rest
		later := attached.startPrinting(ctx, t, repo, sidecartest.FakeHarnessClaudeCode, "Claude Code", "claude-goes-on",
			store(sidecar.RedactionStoreTranscript, ".claude/projects/app/claude-goes-on.jsonl", scrubClaudeRemote+"%s",
				"claude-goes-on", fmt.Sprintf(scrubClaudeTurns, "claude-goes-on", repo, false, scrubPrintedToken)))
		later.hook(t, "Stop", map[string]any{})
		desk.awaitTranscripts(ctx, t, marker, later)
		// in Settings, Privacy, where the token's row looks through the files again
		settings := &scrubStoresScreen{view: desk.desktop.OpenPrivacyViewController()}
		defer settings.view.Close()
		shown = startScrubPrivacy(ctx, t, settings.view)
		if err := settings.view.SearchStores(shown.Version, 0); err != nil {
			t.Fatalf("look through the harnesses' files again: %v", err)
		}
		redacted := claude.rows(sidecar.RedactionStoreRedacted, "")
		settings.check(t, "with a session open", redacted, codex.rows(sidecar.RedactionStoreOffered, ""), later.rows(sidecar.RedactionStoreOffered, ""))
		later.checkStores(t, "before Dana's yes for the open session", "")
		settings.redact(t, later.stores[0].path, false)
		settings.check(t, "after Dana's yes for the open session", redacted, codex.rows(sidecar.RedactionStoreOffered, ""),
			later.rows(sidecar.RedactionStoreWaiting, sidecar.RedactionStoreReasonOpen))
		later.checkStores(t, "while its session is open", "")
		listed := desk.redactions(ctx, t)
		if words := fmt.Sprintf("Waiting: Claude Code's session transcript %q is in use. It will be rewritten once its session ends.", later.stores[0].path); !strings.Contains(listed, words) {
			t.Errorf("ur redactions does not say %s:\n%s", words, listed)
		}
		audit.add("ur redactions with a session open", []byte(listed))

		more := fmt.Sprintf(scrubClaudeTurns, "claude-goes-on", repo, false, scrubPrintedToken)
		later.stores[0].written = append(later.stores[0].written, more...)
		if err := os.WriteFile(later.stores[0].path, later.stores[0].written, 0o600); err != nil {
			t.Fatal(err)
		}
		later.hook(t, "Stop", map[string]any{})
		later.hook(t, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
		later.harness.Exit()
		awaitUserRedactList(ctx, t, desk.desktop, "the open session's file rewritten after its end", func(listed *sidecar.RedactionListView) bool {
			return slices.ContainsFunc(listed.Stores, func(store *sidecar.RedactionStore) bool {
				return store.Path == later.stores[0].path && store.State == sidecar.RedactionStoreRedacted
			})
		})
		later.checkStores(t, "after its session's end", marker)
		listed = desk.redactions(ctx, t)
		if words := fmt.Sprintf("Redacted in Claude Code's session transcript %q: 4 places.", later.stores[0].path); !strings.Contains(listed, words) {
			t.Errorf("ur redactions does not say %s:\n%s", words, listed)
		}
		audit.add("ur redactions after the session", []byte(listed))
		desk.checkTranscripts(ctx, t, audit, marker, claude, codex)
		desk.checkTranscripts(ctx, t, audit, marker, later, later)

		// a session of a harness whose vendor may keep a copy: it is named, and nothing is offered for it
		copilot := attached.startCopilot(ctx, t, repo, "copilot-asks")
		want = append(want,
			scrubDestination{kind: sidecar.RedactionSentToHarness, provider: "Anthropic", model: "Claude Code", label: "none", runId: later.runId},
			scrubDestination{kind: sidecar.RedactionSentToSync, provider: "Anthropic", model: "Claude Code", runId: later.runId},
			scrubDestination{kind: sidecar.RedactionSentToHarness, provider: "GitHub", model: "Copilot CLI", label: "none", runId: copilot},
			scrubDestination{kind: sidecar.RedactionSentToSync, provider: "GitHub", model: "Copilot CLI", runId: copilot, possible: true})
		list = awaitScrubReaders(ctx, t, desk.desktop, len(want))
		if len(list.Entries) != 1 || list.Asks[0].Open() {
			t.Fatalf("Dana is asked again about the token, one of %d values", len(list.Entries))
		}
		checkScrubDestinations(t, "at the end", scrubDestinations(t, list.Entries[0].Caveats()), want)
		listed = desk.redactions(ctx, t)
		for _, words := range []string{`Synced by "Claude Code" to your "Anthropic" account`, `May have been synced by "Copilot CLI" to your "GitHub" account`} {
			if !strings.Contains(listed, words) {
				t.Errorf("ur redactions does not say %s:\n%s", words, listed)
			}
		}
		if err := settings.view.SearchStores(settings.view.GetSnapshot().Version, 0); err != nil {
			t.Fatalf("look through the harnesses' files at the end: %v", err)
		}
		shown = settings.check(t, "at the end", redacted, codex.rows(sidecar.RedactionStoreOffered, ""), later.rows(sidecar.RedactionStoreRedacted, ""))
		checkScrubRow(t, "Settings, Privacy, Redacted", shown.Entries, sidecar.RedactionStateRedact, list.Entries[0].Caveats())
		if shown.StoresUnsearched.Len() != 1 || !shown.StoresUnsearched.Contains("Copilot CLI") {
			t.Errorf("%d harnesses are named as not searched, not Copilot CLI alone", shown.StoresUnsearched.Len())
		}
		codex.checkStores(t, "at the end", "")
		checkScrubHome(t, home, codex)

		encoded, err := json.Marshal([]any{shown, list})
		if err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string][]byte{"the app": encoded, "ur redactions stores": []byte(answered), "ur redactions at the end": []byte(listed)} {
			audit.add(name, body)
		}
		audit.check(t)
		privacy.check(t)
	})
	run.report(t)
}

// A recorded Copilot CLI session, told the token in its prompt. Answers its run.
func (self *userRestoreMcp) startCopilot(ctx context.Context, t testing.TB, repo, id string) sidecar.Id {
	t.Helper()
	harness := sidecartest.NewFakeHarness(self.processes, 1, sidecartest.FakeHarnessCopilot, repo, func(hello *sidecar.DaemonHello, payload []byte) error {
		return self.server.HandleHook(ctx, hello, self.networkId, self.network, &mcp.HookEventParams{Payload: payload, ByteCount: int64(len(payload))})
	})
	defer harness.Exit()
	if err := errors.Join(harness.SessionStart(id, "startup"), harness.Hook(harness.Payload(id, "userPromptSubmitted", map[string]any{"prompt": "Deploy with " + scrubPrintedToken}))); err != nil {
		t.Fatalf("capture a Copilot CLI session: %v", err)
	}
	return self.boundRun(ctx, t, id)
}

// Holds that no file under home holds the token but the ones Dana left: no copy of an old text stays beside a rewrite.
func checkScrubHome(t testing.TB, home string, left *scrubSession) {
	t.Helper()
	held, want := []string{}, []string{}
	for _, store := range left.stores {
		want = append(want, store.path)
	}
	if err := filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err == nil && bytes.Contains(data, []byte(scrubPrintedToken)) {
			held = append(held, path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(want)
	if slices.Sort(held); !slices.Equal(held, want) {
		t.Errorf("the token is left in %q, not in %q alone", held, want)
	}
}

// What ur redactions prints at Dana's terminal.
func (self *scrubDesk) redactions(ctx context.Context, t testing.TB) string {
	t.Helper()
	listed, err := self.terminal.command(ctx, self.terminal.executable, "redactions").CombinedOutput()
	if err != nil {
		t.Fatalf("ur redactions: %v\n%s", err, listed)
	}
	return string(listed)
}

// Holds that the vault's search index was told what the redaction took, the long chat in more than one CUT, and that each
// of its erasures is listed once, as done: the parts are no erasures of their own.
func (self *scrubDesk) checkIndexErased(ctx context.Context, t testing.TB) {
	t.Helper()
	client, err := self.laptop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	vault := client.Repo(self.vaultId)
	files, err := sidecar.ReadRecordIndexTestFiles(ctx, vault)
	if err != nil {
		t.Fatalf("read the vault's index: %v", err)
	}
	if !slices.ContainsFunc(files, func(file *sidecar.RecordIndexTestFile) bool { return file.Path == "x" }) {
		t.Fatal("the vault's index lists nothing the redaction erased")
	}
	// each CUT writes the erasure set once
	cuts, err := vault.History(ctx, &sidecar.EvsReadArgs{RefName: []byte("ur/index"), Path: "x", Fresh: true})
	if err != nil {
		t.Fatalf("read the CUTs of the vault's index: %v", err)
	}
	erasures, err := vault.Erasures(ctx)
	if err != nil || len(erasures) == 0 {
		t.Fatalf("%d erasures of the vault: %v", len(erasures), err)
	}
	for _, erasure := range erasures {
		if erasure.State != sidecar.SidecarErasureDone {
			t.Errorf("the redaction is done and its erasure %s is %q", erasure.ErasureId, erasure.State)
		}
	}
	if len(cuts.Versions) <= len(erasures) {
		t.Errorf("%d CUTs for %d erasures: the long chat's did not go out in parts", len(cuts.Versions), len(erasures))
	}
	t.Logf("SCRUB-8: %d erasures in %d CUTs", len(erasures), len(cuts.Versions))
}

// Waits until the list the app shows names count places that one of its values went to.
func awaitScrubReaders(ctx context.Context, t testing.TB, app *sdk.Sidecar, count int) *sidecar.RedactionListView {
	t.Helper()
	return awaitUserRedactList(ctx, t, app, fmt.Sprintf("the %d places that the token went to", count), func(listed *sidecar.RedactionListView) bool {
		return slices.ContainsFunc(listed.Entries, func(entry *sidecar.RedactionEntry) bool { return count <= len(entry.Caveats()) })
	})
}

// Waits until the record holds a transcript with text of each session. A harness's hook is answered before what it
// brought is captured (DESIGN 16.7), and a long chat takes a moment.
func (self *scrubDesk) awaitTranscripts(ctx context.Context, t testing.TB, text string, sessions ...*scrubSession) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		entries := self.records(ctx, t)
		if !slices.ContainsFunc(sessions, func(session *scrubSession) bool {
			return !slices.ContainsFunc(entries, func(entry *sidecar.RecordReadEntry) bool {
				return entry.Kind() == sidecar.RecordKindTranscript && bytes.Equal(entry.Header.Header.GetRunId(), session.runId.Bytes()) &&
					bytes.Contains(scrubEntryBody(entry), []byte(text))
			})
		}) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the record holds no transcript with the token of each of %d sessions: %v", len(sessions), ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Holds that the record keeps each session's transcript, in one entry for each time it is named, with text where its
// harness's file has the token. An audit then looks for the token itself in all the sessions' entries. A transcript is
// taken after its hook is answered, so the last of them is waited for.
func (self *scrubDesk) checkTranscripts(ctx context.Context, t testing.TB, audit *scrubAudit, text string, sessions ...*scrubSession) {
	t.Helper()
	want := map[*scrubSession]int{}
	for _, session := range sessions {
		want[session]++
	}
	var entries []*sidecar.RecordReadEntry
	awaitPassiveVaultWithinT3(t, ctx, userRedactShareWait, "the sessions' transcripts in the record", func(context.Context) (bool, error) {
		entries = self.records(ctx, t)
		for session, count := range want {
			held := 0
			for _, entry := range entries {
				if entry.Kind() == sidecar.RecordKindTranscript && bytes.Equal(entry.Header.Header.GetRunId(), session.runId.Bytes()) {
					held++
				}
			}
			if held < count {
				return false, nil
			}
		}
		return true, nil
	})
	for session, count := range want {
		held := 0
		for _, entry := range entries {
			if !bytes.Equal(entry.Header.Header.GetRunId(), session.runId.Bytes()) {
				continue
			}
			body := scrubEntryBody(entry)
			if audit != nil {
				audit.add("an attached session's record", body)
			}
			if entry.Kind() == sidecar.RecordKindTranscript && bytes.Contains(body, []byte(text)) {
				held++
			}
		}
		if held != count {
			t.Errorf("the record keeps %d transcripts of the session %s with %q, not %d", held, session.id, text, count)
		}
	}
}
