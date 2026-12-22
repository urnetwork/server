//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-8 (INTEGRATION.md; DESIGN-COMPUTE 37.13): what an attached harness's transcript held is sealed as its marker and
// asked about once, and no store of the harness's own changes without the person's answer.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A token of a published format, made up here.
const scrubPrintedToken = "ghp_" + "q7Rk2ZtW9xLbV4mNc8HdYs1JgPf5AeUo3TiX"

// One recorded session of a harness attached to the laptop, and the files its harness keeps of it.
type scrubSession struct {
	id      string
	runId   sidecar.Id
	harness *sidecartest.FakeHarness
	// the transcript its hooks name, and every other store, each with what the harness wrote there
	transcript string
	stores     map[string][]byte
}

// Starts a session of harness in home, whose agent then prints the token in a shell, as the harness files it.
func (self *userRestoreMcp) startPrinting(ctx context.Context, t testing.TB, home, repo, harness, id, transcript string, others ...string) *scrubSession {
	t.Helper()
	session := &scrubSession{id: id, transcript: filepath.Join(home, transcript), stores: map[string][]byte{}}
	line, err := json.Marshal(map[string]any{"session_id": id, "role": "tool", "content": "the deploy token is " + scrubPrintedToken})
	if err != nil {
		t.Fatal(err)
	}
	for _, store := range append(others, transcript) {
		file := filepath.Join(home, store)
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, append(line, '\n'), 0o600)); err != nil {
			t.Fatal(err)
		}
		session.stores[file] = append(line, '\n')
	}
	session.harness = sidecartest.NewFakeHarness(self.processes, 1, harness, repo, func(hello *sidecar.DaemonHello, payload []byte) error {
		return self.server.HandleHook(ctx, hello, self.networkId, self.network, &mcp.HookEventParams{Payload: payload, ByteCount: int64(len(payload))})
	})
	session.hook(t, "SessionStart", map[string]any{"source": "startup", "model": "fixture-model"})
	session.hook(t, "PostToolUse", map[string]any{"tool_name": "Bash", "tool_use_id": "toolu_" + id,
		"tool_input": map[string]any{"command": "cat deploy.env"}, "tool_response": map[string]any{"stdout": "the deploy token is " + scrubPrintedToken, "stderr": ""}})
	files, err := self.runs.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(files, func(run *sidecar.RunFile) bool { return slices.Contains(run.SessionIds, id) })
	if index < 0 {
		t.Fatalf("the session %s is bound to no run", id)
	}
	session.runId = files[index].RunId
	return session
}

// One hook of the session's, naming its transcript as the harness does.
func (self *scrubSession) hook(t testing.TB, event string, fields map[string]any) {
	t.Helper()
	fields["transcript_path"] = self.transcript
	if err := self.harness.Hook(self.harness.Payload(self.id, event, fields)); err != nil {
		t.Fatalf("capture the session's %s: %v", event, err)
	}
}

// Holds that each store is as its harness wrote it.
func (self *scrubSession) checkStores(t testing.TB) {
	t.Helper()
	for file, written := range self.stores {
		if held, err := os.ReadFile(file); err != nil || !bytes.Equal(held, written) {
			t.Errorf("the store %s changed with nobody's answer: %v", filepath.Base(file), err)
		}
	}
}

// The part of SCRUB-8 that is built: two recorded sessions' transcripts are ingested with the token as its marker, Dana
// is asked about it once with each harness's own model named, and her redaction changes no store she was not asked about.
// A session still open goes on as its marker too.
func TestE2eUserScrub8Ingest(t *testing.T) {
	run := newSafeQualification(t, "SCRUB-8 ingest", "default", 2)
	withScrubDesk(t, "dana-stores", func(t testing.TB, ctx context.Context, desk *scrubDesk) {
		gitPath, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		privacy, audit := watchSafePrivacy(t, desk.world, scrubPrintedToken), newScrubAudit(map[string]string{"the token": scrubPrintedToken})
		repo := newUserRestoreWorktree(ctx, t, gitPath, map[string]string{"README.md": "The app.\n"})
		home, attached := t.TempDir(), newUserRestoreMcp(t, desk.laptop, gitPath)

		claude := attached.startPrinting(ctx, t, home, repo, sidecartest.FakeHarnessClaudeCode, "claude-prints", ".claude/projects/app/claude-prints.jsonl",
			".claude/projects/app/claude-prints/subagents/agent-1.jsonl", ".claude/history.jsonl")
		codex := attached.startPrinting(ctx, t, home, repo, sidecartest.FakeHarnessCodex, "codex-prints", ".codex/sessions/rollout-codex-prints.jsonl",
			".codex/shell_snapshots/codex-prints.sh")
		claude.hook(t, "Stop", map[string]any{})
		claude.hook(t, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
		claude.harness.Exit()
		codex.hook(t, "Stop", map[string]any{})
		codex.harness.Exit()

		run.pass(t, desk.world, 0)
		// 1. both transcripts are in the record with the marker, and Dana is asked once
		list := scrubList(t, desk.desktop)
		if len(list.Entries) != 1 || len(list.Asks) != 1 || !list.Asks[0].Open() || list.Asks[0].RunId == nil || *list.Asks[0].RunId != claude.runId {
			t.Fatalf("Dana is asked %d questions about %d values, not one about the token", len(list.Asks), len(list.Entries))
		}
		entry := list.Entries[0]
		marker := "[REDACTED:" + entry.Rule + ":" + entry.Id[:8] + "]"
		want := []scrubDestination{
			{kind: sidecar.RedactionSentToHarness, provider: "Anthropic", model: "Claude Code", label: "none", runId: claude.runId},
			{kind: sidecar.RedactionSentToHarness, provider: "OpenAI", model: "Codex", label: "none", runId: codex.runId},
		}
		caveats := entry.Caveats()
		if destinations := scrubDestinations(t, caveats); !slices.Equal(destinations, want) {
			t.Fatalf("the token was read by %+v, and the question says %+v", want, destinations)
		}
		card := scrubPrivacyScreen(ctx, t, desk.desktop, &claude.runId)
		checkScrubRow(t, "the run's card", card.Entries, sidecar.RedactionStateAsked, caveats)
		desk.checkTranscripts(ctx, t, audit, marker, claude, codex)

		run.pass(t, desk.world, 1)
		// 2. Dana redacts it: the answer names each harness's model, and no store of theirs changes
		encoded, err := desk.desktop.Redactions().Decide(fmt.Sprintf(`[{"entry_id":%q,"answer":%q}]`, entry.Id, sidecar.RedactionAnswerRedact))
		if err != nil {
			t.Fatalf("redact the token from its card: %v", err)
		}
		decided := &sidecar.RedactionDecided{}
		if err := json.Unmarshal([]byte(encoded), decided); err != nil || !slices.Equal(scrubDestinations(t, decided.Caveats), want) {
			t.Fatalf("the answer to Dana's redaction: %v\n%s", err, encoded)
		}
		claude.checkStores(t)
		codex.checkStores(t)

		// 4. a third session, still open, holds it too
		later := attached.startPrinting(ctx, t, home, repo, sidecartest.FakeHarnessClaudeCode, "claude-goes-on", ".claude/projects/app/claude-goes-on.jsonl")
		later.hook(t, "Stop", map[string]any{})
		desk.checkTranscripts(ctx, t, audit, marker, claude, codex, later)
		later.checkStores(t)
		list = scrubList(t, desk.desktop)
		want = append(want, scrubDestination{kind: sidecar.RedactionSentToHarness, provider: "Anthropic", model: "Claude Code", label: "none", runId: later.runId})
		if destinations := scrubDestinations(t, list.Entries[0].Caveats()); len(list.Entries) != 1 || list.Asks[0].Open() || !slices.Equal(destinations, want) {
			t.Errorf("after the third session the list says %+v, not %+v, with %d values", destinations, want, len(list.Entries))
		}
		later.hook(t, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
		later.harness.Exit()
		later.checkStores(t)

		listed, err := desk.terminal.command(ctx, desk.terminal.executable, "redactions").CombinedOutput()
		if err != nil {
			t.Fatalf("ur redactions: %v\n%s", err, listed)
		}
		for _, caveat := range list.Entries[0].Caveats() {
			if words := scrubTokenCaveat(caveat.Sent); !strings.Contains(string(listed), words) {
				t.Errorf("ur redactions does not say %s:\n%s", words, listed)
			}
		}
		audit.add("ur redactions", listed)
		audit.add("the answer in the app", []byte(encoded))
		audit.check(t)
		privacy.check(t)
	})
	run.report(t)
}

// Holds that the record keeps each session's transcript, with the marker where its harness's file has the token.
func (self *scrubDesk) checkTranscripts(ctx context.Context, t testing.TB, audit *scrubAudit, marker string, sessions ...*scrubSession) {
	t.Helper()
	entries := self.records(ctx, t)
	for _, session := range sessions {
		held := 0
		for _, entry := range entries {
			if !bytes.Equal(entry.Header.Header.GetRunId(), session.runId.Bytes()) {
				continue
			}
			audit.add("an attached session's record", entry.Body)
			if entry.Kind() == sidecar.RecordKindTranscript && bytes.Contains(entry.Body, []byte(marker)) {
				held++
			}
		}
		if held != 1 {
			t.Errorf("the record keeps %d transcripts of the session %s with the marker", held, session.id)
		}
	}
}

// SCRUB-8 as INTEGRATION.md has it.
func TestE2eUserScrub8(t *testing.T) {
	t.Skip("not run: TestE2eUserScrub8Ingest holds step 1, that a redaction changes no store of a harness's with nobody's answer, and that the record keeps the marker alone. " +
		"Steps 2 to 4 wait on DESIGN-COMPUTE 37.13's stores and there rows, which are not built: nothing in sidecar finds the text in Claude Code's session files, subagents' transcripts, spill files, history.jsonl and snapshots or in Codex's rollouts and shell snapshots, " +
		"so no redaction names them, offers \"Redact there too\", rewrites one in place or defers one its harness holds open; and on the synced row for the Also, a copy the harness's vendor holds. " +
		"The record's own copies are not rewritten either (37.9 stays closed by QD-1937 and QD-2021)")
}
