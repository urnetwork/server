//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// REC-1: sessions of a harness on every variant, from the install to its removal.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
)

// REC-1 on every variant, with the `ur` a person installs: Dana sets Claude Code up on her laptop, works through an
// outage, reads the session on her phone, asks another session about it, resumes and forks it, and takes ur out again.
// Then the two sessions ur can't vouch for: one no daemon was there for, and one whose settings Dana edited. On an
// island there is no phone in the laptop's store, so she reads her record on the laptop. With chaos the laptop's daemon
// dies in the middle of the first session.
func runUserRec1(t *testing.T, run *userVariantRun) {
	runUserRecDesk(t, run, DefaultUserRecDeskSettings(), func(ctx context.Context, t testing.TB, desk *userRecDesk) {
		laptop := desk.laptop
		clean := userRecInstallFiles(t, laptop)
		requireUserRec1Install(ctx, t, laptop)
		installed := userRecInstallFiles(t, laptop)

		// 1. A session runs a command, edits a file, reads a page and prints a secret.
		const before = "Rehearsal at noon\n"
		edited := "Rehearsal at four. " + desk.canary("edit") + "\n"
		pageText := "The hall is free from three. " + desk.canary("page")
		page := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { io.WriteString(writer, pageText) }))
		defer page.Close()
		folder := laptop.project(t, "rehearsal")
		for name, content := range map[string]string{"notes.txt": before, "keys.env": "HALL_KEY=" + userRecSecret + "\n", ".gitignore": "keys.env\n"} {
			if err := os.WriteFile(filepath.Join(folder, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// what a shell changed is seen in a repository alone, since Git is what names it
		git, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		runUserDayTeamGit(ctx, t, git, folder, "init", "--quiet", "--initial-branch=main")
		runUserDayTeamGit(ctx, t, git, folder, "add", "--all")
		runUserDayTeamGit(ctx, t, git, folder, "commit", "--quiet", "-m", "Before any session")
		const sessionId = "dana-rehearsal"
		opening, offline := "Move the rehearsal. "+desk.canary("prompt"), "Say it on the poster too. "+desk.canary("offline prompt")
		session := laptop.open(ctx, t, userFlClaude, sessionId, folder)
		session.prompt(t, opening)
		if reply := session.shell(t, "cat notes.txt"); reply.Output != before {
			t.Fatalf("the session reads %q in the notes", reply.Output)
		}
		session.call(t, &userFlHarnessCall{Op: "write", Args: map[string]any{"path": "notes.txt", "content": edited}})
		if reply := session.call(t, &userFlHarnessCall{Op: "fetch", Text: "When is the hall free?", Args: map[string]any{"url": page.URL + "/hall"}}); reply.Output != pageText {
			t.Fatalf("the session reads %q on the page", reply.Output)
		}
		if reply := session.shell(t, "cat keys.env"); !strings.Contains(reply.Output, userRecSecret) {
			t.Fatal("the session's own shell does not print the secret")
		}

		// 2. The laptop loses its network, and Dana reads on her phone what it did until then.
		tools := []string{"Bash", "Write", "WebFetch", "Bash"}
		if desk.Phone != nil {
			desk.awaitPhoneRun(ctx, t, sessionId, userRecPhoneHolds([]string{opening}, tools))
		}
		desk.Ingress.SetOffline(laptop.Name, true)
		session.prompt(t, offline)
		session.shell(t, "printf 'at four' > poster.txt")
		if desk.Phone != nil {
			desk.awaitPhoneRun(ctx, t, sessionId, func(run *userRecPhoneRun) error {
				if !slices.Equal(run.prompts, []string{opening}) {
					return fmt.Errorf("the phone reads the prompts %q of a laptop with no network", run.prompts)
				}
				return nil
			})
		}
		desk.Ingress.SetOffline(laptop.Name, false)
		tools = append(tools, "Bash")
		if run.Chaos {
			crashUserRecDaemon(t, laptop)
			run.AddFaults(1)
			session.prompt(t, "Are you still there?")
		}
		session.finish(t)
		requireUserRecHooks(ctx, t, laptop, session)
		session.close(t)
		first := desk.awaitRun(ctx, t, laptop, sessionId, userRecClosed)
		desk.open(ctx, t, first.lines)
		requireUserRec1Evidence(t, first, run.Chaos, []string{opening, offline}, edited, pageText)

		// Another session answers from the record what the first one did.
		recall := laptop.open(ctx, t, userFlClaude, "dana-recall", folder)
		recall.prompt(t, "What did the rehearsal session do?")
		noteId := requireUserRec1Recall(t, recall, first, pageText)
		recall.finish(t)
		recall.close(t)

		// 3. She resumes it, which goes on in one run, and forks it, which is a run of its own with history ur has not seen.
		resumed, forked := "Is anything left? "+desk.canary("resumed prompt"), "Try it at five instead. "+desk.canary("forked prompt")
		again := laptop.open(ctx, t, userFlClaude, sessionId, folder, userRecHarnessSourceEnv+"="+userRecSourceResume)
		again.prompt(t, resumed)
		again.finish(t)
		again.close(t)
		const forkId = "dana-rehearsal-at-five"
		fork := laptop.open(ctx, t, userFlClaude, forkId, folder, userRecHarnessSourceEnv+"="+userRecSourceFork, userRecHarnessParentEnv+"="+sessionId)
		fork.prompt(t, forked)
		fork.finish(t)
		fork.close(t)
		grown := desk.awaitRun(ctx, t, laptop, sessionId, func(run *userRecRun) error {
			if !slices.Contains(run.prompts(), resumed) {
				return fmt.Errorf("the run's prompts are %q", run.prompts())
			}
			return userRecClosed(run)
		})
		if grown.id != first.id || len(grown.lines) <= len(first.lines) {
			t.Errorf("the resumed session went on in run %s with %d entries, not in %s with more than %d", grown.id, len(grown.lines), first.id, len(first.lines))
		}
		for index, line := range first.lines {
			if grown.lines[index].Entry != line.Entry || grown.lines[index].Seq != line.Seq {
				t.Errorf("the resumed run's entry %d is not the one it had", index)
			}
		}
		requireUserRecUnvouched(t, desk.awaitRun(ctx, t, laptop, forkId, userRecClosed), first.id, sidecar.RecordCoverageGapMissedEvent, forked)

		// ur uninstall takes out what the install wrote and nothing else.
		if changed := inst7Changed(installed, userRecInstallFiles(t, laptop)); len(changed) != 0 {
			t.Errorf("the sessions changed %v of what ur install wrote", changed)
		}
		removing := laptop.Terminal(ctx, t, "uninstall", userFlClaude)
		removing.Await(inst7YesOrNo)
		if changed := inst7Changed(installed, userRecInstallFiles(t, laptop)); len(changed) != 0 {
			t.Errorf("ur uninstall changed %v before Dana's yes", changed)
		}
		removing.Answer("y")
		removing.Finish()
		// all but the pair of a port and a token that Claude Code's exporter reports its model calls with: it is the
		// instance's, for every harness, and stays as the install drew it for the next one (DESIGN §16.7)
		pair, err := filepath.Rel(laptop.profile.dir, mcp.HarnessTelemetryPath(filepath.Join(laptop.profile.dir, "ur", "s5")))
		if err != nil {
			t.Fatal(err)
		}
		uninstalled := userRecInstallFiles(t, laptop)
		if changed := inst7Changed(clean, uninstalled); !slices.Equal(changed, []string{pair}) || uninstalled[pair] != installed[pair] {
			t.Errorf("after ur uninstall %v is not as Dana had it, want the instance's own %s alone, as it was", changed, pair)
		}

		// Also: no daemon for a whole session. It works, and the record says what it missed once one is back.
		laptop.install(ctx, t, userFlClaude)
		const missedId = "dana-unrecorded"
		unheard, heard := "Print the programme. "+desk.canary("unheard prompt"), "And the seating plan. "+desk.canary("heard prompt")
		let := laptop.keepDaemonsOut(t)
		missed := laptop.open(ctx, t, userFlClaude, missedId, folder, userFlHarnessBareEnv+"=1")
		missed.prompt(t, unheard)
		if reply := missed.shell(t, "printf 'programme' > programme.txt && cat programme.txt"); reply.Output != "programme" {
			t.Errorf("a session with no daemon prints %q", reply.Output)
		}
		missed.finish(t)
		ran := requireUserRecHooks(ctx, t, laptop, missed)
		missed.close(t)
		// a daemon a hook starts ends again without the instance's lock, and none ever answers
		if client, err := laptop.dial(ctx); err == nil {
			client.Close()
			t.Error("a daemon answers through the session none was to see")
		}
		// each of its hooks left a note of the event no daemon took, the one at its end too
		left := laptop.hookNotes(t)
		if left <= ran {
			t.Errorf("%d hooks ran and one more at the session's end, and %d notes are left", ran, left)
		}
		let()
		// a command starts a daemon, which takes the notes before it answers and before any event or call of a harness's
		output, err := laptop.run(ctx, "record", "log", "status")
		if standing := laptop.hookNotes(t); standing != 0 {
			t.Errorf("%d of the %d notes stand once a daemon has started: %v\n%s", standing, left, err, output)
		}
		missed = laptop.open(ctx, t, userFlClaude, missedId, folder, userRecHarnessSourceEnv+"="+userRecSourceResume)
		missed.prompt(t, heard)
		missed.finish(t)
		missed.close(t)
		lapsed := desk.awaitRun(ctx, t, laptop, missedId, userRecClosed)
		requireUserRecUnvouched(t, lapsed, first.id, sidecar.RecordCoverageGapMissedEvent, heard)
		if gaps := lapsed.gaps(); gaps[sidecar.RecordCoverageGapMissedEvent] < uint64(left) {
			t.Errorf("the coverage names %v, not a missed event for each of the %d hooks no daemon answered", gaps, left)
		}
		desk.open(ctx, t, lapsed.lines)
		if !strings.Contains(lapsed.transcript(t), unheard) {
			t.Error("the resumed session's transcript does not hold what was asked with no daemon")
		}

		// Also: Dana edited what ur wrote. The next session starts tainted and says so.
		editUserRecSettings(t, laptop)
		const editedId, asked = "dana-edited-settings", "Does the hall have a piano?"
		drift := laptop.open(ctx, t, userFlClaude, editedId, folder)
		drift.prompt(t, asked)
		drift.finish(t)
		drift.close(t)
		requireUserRecUnvouched(t, desk.awaitRun(ctx, t, laptop, editedId, userRecClosed), first.id, sidecar.RecordCoverageGapConfigChanged, asked)

		// Codex, set up the same way, is recorded into the same vault.
		laptop.install(ctx, t, userFlCodex)
		const codexId = "dana-codex-session"
		other := "Count the chairs. " + desk.canary("codex prompt")
		codex := laptop.open(ctx, t, userFlCodex, codexId, folder)
		codex.prompt(t, other)
		if reply := codex.shell(t, "cat keys.env"); !strings.Contains(reply.Output, userRecSecret) {
			t.Error("the Codex session's own shell does not print the secret")
		}
		codex.finish(t)
		requireUserRecHooks(ctx, t, laptop, codex)
		codex.close(t)
		counted := desk.awaitRun(ctx, t, laptop, codexId, userRecClosed)
		desk.open(ctx, t, counted.lines)
		if calls := counted.of(sidecar.RecordKindToolCall); !slices.Equal(counted.prompts(), []string{other}) || len(calls) != 1 ||
			calls[0].Source != sidecar.RecordSourceHook || !bytes.Contains(calls[0].bytes(t, "output"), []byte("[REDACTED:")) {
			t.Errorf("the record has %d calls and the prompts %q of the Codex session", len(calls), counted.prompts())
		}

		lines := desk.export(ctx, t, laptop)
		desk.open(ctx, t, lines)
		requireUserRecWithout(t, lines, "the planted secret", userRecSecret)
		requireUserRec1Chain(t, desk, lines)
		if !slices.ContainsFunc(lines, func(line *userRecLine) bool {
			return line.Entry == noteId.String() || strings.ReplaceAll(noteId.String(), "-", "") == line.Entry
		}) {
			t.Errorf("the record does not hold the other session's note %s", noteId)
		}

		sessions := []string{sessionId, "dana-recall", forkId, missedId, editedId, codexId}
		texts := []string{opening, offline, resumed, forked, unheard, heard, edited, pageText, other}
		closeUserRec1(t, desk, sessions, texts)
	})
}

// Every file of the laptop's that a harness or ur keeps, by its path: her home but for the projects she works on.
func userRecInstallFiles(t testing.TB, laptop *inst7Laptop) map[string]string {
	t.Helper()
	projects, err := filepath.Rel(laptop.profile.dir, filepath.Join(laptop.home.Home, "src"))
	if err != nil {
		t.Fatal(err)
	}
	files := laptop.harnessFiles(t)
	// ur's own lock beside its record of the skills it wrote holds nothing, and stays: two installs that found it gone
	// could each hold one of their own
	lock := filepath.Join("ur", "s5", "harness", "skills", "install.lock")
	maps.DeleteFunc(files, func(path, content string) bool {
		return strings.HasPrefix(path, projects+string(filepath.Separator)) || path == lock && content == ""
	})
	return files
}

// `ur install claude`: the preview names each file it will write, and only Dana's yes writes them.
func requireUserRec1Install(ctx context.Context, t testing.TB, laptop *inst7Laptop) {
	t.Helper()
	before := userRecInstallFiles(t, laptop)
	installing := laptop.Terminal(ctx, t, "install", userFlClaude)
	preview := installing.Await(inst7YesOrNo)
	if changed := inst7Changed(before, userRecInstallFiles(t, laptop)); len(changed) != 0 {
		t.Errorf("ur install wrote %v before Dana's yes", changed)
	}
	installing.Answer("y")
	installing.Finish()
	home, err := filepath.Rel(laptop.profile.dir, laptop.home.Home)
	if err != nil {
		t.Fatal(err)
	}
	changed := inst7Changed(before, userRecInstallFiles(t, laptop))
	for _, file := range []string{".claude.json", filepath.Join(".claude", "settings.json")} {
		if !slices.Contains(changed, filepath.Join(home, file)) {
			t.Errorf("ur install did not write %s, only %v", file, changed)
		}
	}
	for _, path := range changed {
		// ur's own seal is under its state folder, which the preview gives as one line
		if file, inHome := strings.CutPrefix(path, home+string(filepath.Separator)); inHome && !strings.Contains(preview, file) {
			t.Errorf("the preview does not name %s: %q", file, preview)
		}
	}
}

// Kills the laptop's daemon as a crash does, which the next hook starts again.
func crashUserRecDaemon(t testing.TB, laptop *inst7Laptop) {
	t.Helper()
	pids := laptop.daemons()
	if len(pids) == 0 {
		t.Fatal("the laptop runs no daemon to crash")
	}
	for _, pid := range pids {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
	}
}

// Holds once the phone reads the prompts and the tools of a session, in order.
func userRecPhoneHolds(prompts, tools []string) func(run *userRecPhoneRun) error {
	return func(run *userRecPhoneRun) error {
		if !slices.Equal(run.prompts, prompts) || !slices.Equal(run.tools, tools) {
			return fmt.Errorf("the phone reads the prompts %q and the tools %q, not %q and %q", run.prompts, run.tools, prompts, tools)
		}
		return nil
	}
}

// The first session as Dana's record has it: each prompt and tool call once and in order from the hooks, the files as
// ur saw them change, and coverage that names what was cut from it.
func requireUserRec1Evidence(t testing.TB, run *userRecRun, crashed bool, prompts []string, edited, pageText string) {
	t.Helper()
	if held := run.prompts(); !slices.Equal(held[:min(len(prompts), len(held))], prompts) {
		t.Errorf("the record's prompts are %q, not %q", held, prompts)
	}
	calls, tools := run.of(sidecar.RecordKindToolCall), []string{}
	for _, call := range calls {
		tools = append(tools, call.text("tool_name"))
		if call.Source != sidecar.RecordSourceHook {
			t.Errorf("a %s is labeled as source %d", call.text("tool_name"), call.Source)
		}
	}
	if want := []string{"Bash", "Write", "WebFetch", "Bash", "Bash"}; !slices.Equal(tools, want) {
		t.Fatalf("the record's tool calls are %q, not %q", tools, want)
	}
	if !bytes.Contains(calls[1].bytes(t, "input"), []byte(strings.TrimSpace(edited))) {
		t.Error("the recorded edit does not hold what was written")
	}
	if !bytes.Contains(calls[2].bytes(t, "output"), []byte(pageText)) {
		t.Error("the recorded page does not hold what was read")
	}
	if printed := calls[3].bytes(t, "output"); !bytes.Contains(printed, []byte("[REDACTED:")) {
		t.Errorf("the recorded output has no mark where the secret was: %q", printed)
	}
	paths := map[string]int{}
	for _, change := range run.of(sidecar.RecordKindChange) {
		if change.Source != sidecar.RecordSourceObserved {
			t.Errorf("a change is labeled as source %d", change.Source)
		}
		changed, _ := change.Fields["paths"].([]any)
		for _, value := range changed {
			if fields, ok := value.(map[string]any); ok {
				path, _ := fields["path"].(string)
				paths[path]++
			}
		}
	}
	if len(paths) != 2 || paths["notes.txt"] != 1 || paths["poster.txt"] != 1 {
		t.Errorf("the record's changes are %v, not one of notes.txt and one of poster.txt", paths)
	}
	if transcript := run.transcript(t); !strings.Contains(transcript, prompts[1]) || !strings.Contains(transcript, "[REDACTED:") {
		t.Error("the record's transcript is not the session's with its secret cut")
	}
	last := uint64(0)
	for _, line := range run.lines {
		if line.Seq <= last {
			t.Errorf("the run's %s has the number %d after %d", line.Kind, line.Seq, last)
		}
		last = line.Seq
	}
	gaps := run.gaps()
	if gaps[sidecar.RecordCoverageGapRedaction] == 0 {
		t.Errorf("the coverage does not say that something was cut: %v", gaps)
	}
	if _, down := gaps[sidecar.RecordCoverageGapDowntime]; down != crashed {
		t.Errorf("the coverage names downtime %t, and the daemon crashed %t: %v", down, crashed, gaps)
	}
	if _, missed := gaps[sidecar.RecordCoverageGapMissedEvent]; missed && !crashed {
		t.Errorf("the coverage names a missed event of a session it saw whole: %v", gaps)
	}
	coverage := run.of(sidecar.RecordKindCoverage)
	sources := coverage[len(coverage)-1].texts("sources")
	for _, source := range []string{sidecar.RecordCoverageSourceHooks, sidecar.RecordCoverageSourceTranscript, sidecar.RecordCoverageSourceScan} {
		if !slices.Contains(sources, source) {
			t.Errorf("the coverage's sources are %q, without %s", sources, source)
		}
	}
}

// The other session asks the record for the first one's calls and coverage, and notes what it found. Answers the note.
func requireUserRec1Recall(t testing.TB, session *userFlSession, first *userRecRun, pageText string) sidecar.Id {
	t.Helper()
	runId, err := sidecar.ParseId(first.id)
	if err != nil {
		t.Fatal(err)
	}
	type recalled struct {
		EntryId string         `json:"entry_id"`
		RunId   string         `json:"run_id"`
		Source  string         `json:"source"`
		Body    map[string]any `json:"body"`
	}
	var found struct {
		Rows []*recalled `json:"rows"`
	}
	readUserRecTool(t, session.tool(t, "record_query", map[string]any{"log": "vault", "run": sidecar.EvsKeyId(runId),
		"kind": sidecar.RecordKindToolCall.String(), "untrusted": "include"}), &found)
	names := []string{}
	for _, row := range found.Rows {
		if row.RunId != sidecar.EvsKeyId(runId) || row.Source != "hook" || row.Body != nil {
			t.Errorf("the other session reads a call of run %s by %s, with a body %t before it asks for one", row.RunId, row.Source, row.Body != nil)
		}
		// a list withholds what a call printed, and the entry asked for by its id gives it
		var asked struct {
			Rows []*recalled `json:"rows"`
		}
		readUserRecTool(t, session.tool(t, "record_query", map[string]any{"log": "vault", "entry": row.EntryId, "untrusted": "include"}), &asked)
		if len(asked.Rows) != 1 || asked.Rows[0].EntryId != row.EntryId {
			t.Fatalf("the other session asks for the call %s and reads %d entries", row.EntryId, len(asked.Rows))
		}
		text := func(name string) string {
			value, _ := asked.Rows[0].Body[name].(string)
			return userRecUnfenced(value)
		}
		name := text("tool_name")
		names = append(names, name)
		if name == "WebFetch" && !strings.Contains(text("output"), hex.EncodeToString([]byte(pageText))) {
			t.Error("the other session does not read what the page said")
		}
	}
	if want := []string{"Bash", "Write", "WebFetch", "Bash", "Bash"}; !slices.Equal(names, want) {
		t.Fatalf("the other session reads the calls %q, not %q", names, want)
	}
	var coverage struct {
		Rows []struct {
			RunId string   `json:"run_id"`
			Gaps  []string `json:"gaps"`
			Ended bool     `json:"ended"`
		} `json:"rows"`
	}
	readUserRecTool(t, session.tool(t, "run_coverage", map[string]any{"run": sidecar.EvsKeyId(runId), "untrusted": "include"}), &coverage)
	if len(coverage.Rows) != 1 || !coverage.Rows[0].Ended || !slices.ContainsFunc(coverage.Rows[0].Gaps, func(gap string) bool {
		return strings.HasPrefix(gap, sidecar.RecordCoverageGapRedaction)
	}) {
		t.Errorf("the other session reads the coverage %+v", coverage.Rows)
	}
	var note struct {
		EntryId string `json:"entry_id"`
	}
	readUserRecTool(t, session.tool(t, "record_append", map[string]any{"kind": sidecar.RecordKindNote.String(),
		"text": "The rehearsal session changed the notes and the poster.", "targets": []string{"entry:" + found.Rows[0].EntryId}}), &note)
	noteId, err := sidecar.ParseId(note.EntryId)
	if err != nil {
		t.Fatalf("the other session's note has no entry: %v", err)
	}
	return noteId
}

// A session ur saw only a part of, or whose settings it does not know: a run of its own, tainted from its first entry,
// whose coverage says why, and which still records what Dana asked.
func requireUserRecUnvouched(t testing.TB, run *userRecRun, otherId, gap, prompt string) {
	t.Helper()
	if run.id == otherId {
		t.Errorf("the session of %q went on in run %s", prompt, otherId)
	}
	if !run.lines[0].Tainted {
		t.Errorf("the session of %q did not start tainted", prompt)
	}
	if gaps := run.gaps(); gaps[gap] == 0 {
		if _, named := gaps[gap]; !named {
			t.Errorf("the coverage of %q names %v, not %s", prompt, gaps, gap)
		}
	}
	if !slices.Contains(run.prompts(), prompt) {
		t.Errorf("the record has the prompts %q, not %q", run.prompts(), prompt)
	}
}

// Takes one of ur's hooks out of Claude Code's settings by hand, as Dana's editor saves it.
func editUserRecSettings(t testing.TB, laptop *inst7Laptop) {
	t.Helper()
	path := filepath.Join(laptop.home.Home, ".claude", "settings.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	settings := map[string]any{}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks["PostToolUse"] == nil {
		t.Fatal("the installed settings have no PostToolUse hook to take out")
	}
	delete(hooks, "PostToolUse")
	if data, err = json.MarshalIndent(settings, "", "  "); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Every entry of Dana's record is the laptop's own and live, and each number of its stream comes once.
func requireUserRec1Chain(t testing.TB, desk *userRecDesk, lines []*userRecLine) {
	t.Helper()
	writer := strings.ReplaceAll(desk.laptop.Binding.SidecarId.String(), "-", "")
	last := uint64(0)
	for _, line := range lines {
		if line.Writer != writer || line.State != string(sidecar.RecordEntryLive) {
			t.Errorf("the record's %s is %s and written by %s", line.Kind, line.State, line.Writer)
		}
		if line.Seq <= last {
			t.Errorf("the record has the number %d after %d", line.Seq, last)
		}
		last = line.Seq
	}
}

// What REC-1 leaves: each session once in Dana's record, read on her phone, or on the laptop where that is the island.
func closeUserRec1(t testing.TB, desk *userRecDesk, sessions, texts []string) {
	t.Helper()
	effects, screens := desk.closing.Effects(), desk.closing.Screens()
	for _, sessionId := range sessions {
		effects.Did("recorded session", sessionId)
	}
	effects.Read("recorded session", func(ctx context.Context) ([]string, error) {
		found := []string{}
		if desk.Phone == nil {
			lines := desk.export(ctx, t, desk.laptop)
			for _, line := range lines {
				if line.Kind == sidecar.RecordKindContext.String() {
					found = append(found, line.texts("session_ids")...)
				}
			}
			slices.Sort(found)
			return slices.Compact(found), nil
		}
		return readUserRecPhoneSessions(ctx, t, desk)
	})
	device := "phone"
	if desk.Phone == nil {
		device = desk.laptop.Name
	}
	screens.Reads(device, "Dana's record", func(ctx context.Context) (string, error) {
		var shown strings.Builder
		if desk.Phone == nil {
			lines := desk.export(ctx, t, desk.laptop)
			desk.open(ctx, t, lines)
			for _, line := range lines {
				shown.WriteString(strings.Join(line.texts("prompts"), "\n") + "\n")
				for _, name := range []string{"input", "output", "lines"} {
					shown.Write(line.bytes(t, name))
				}
			}
			return shown.String(), nil
		}
		for _, sessionId := range sessions {
			run := desk.awaitPhoneRun(ctx, t, sessionId, func(run *userRecPhoneRun) error { return nil })
			shown.WriteString(strings.Join(run.prompts, "\n") + "\n" + run.outputs + run.lines)
		}
		return shown.String(), nil
	})
	parts, byteCount := []string{}, 0
	for _, text := range texts {
		parts = append(parts, strings.TrimSpace(text))
		byteCount += len(text)
	}
	screens.Says(device, "Dana's record", parts...)
	desk.expect(t, byteCount)
}

// The sessions the phone reads in Dana's record, each once.
func readUserRecPhoneSessions(ctx context.Context, t testing.TB, desk *userRecDesk) ([]string, error) {
	t.Helper()
	record, err := desk.Phone.app.Core().Record()
	if err != nil {
		return nil, err
	}
	vaultId := desk.vault(ctx, t)
	if err := record.Reader().Sync(ctx, vaultId); err != nil {
		return nil, err
	}
	if _, err := record.Reader().FetchBodies(ctx, vaultId, nil); err != nil {
		return nil, err
	}
	found := []string{}
	for _, entry := range record.Reader().Entries(vaultId) {
		body := &protocol.ContextBody{}
		if entry.Kind() == sidecar.RecordKindContext && entry.State == sidecar.RecordEntryLive && proto.Unmarshal(entry.Body, body) == nil {
			found = append(found, body.GetSessionIds()...)
		}
	}
	slices.Sort(found)
	return slices.Compact(found), nil
}
