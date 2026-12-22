//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-9 (INTEGRATION.md; DESIGN-COMPUTE 37.12): Dana redacts strings no rule finds at her terminal and in the console,
// where nothing shows or keeps what she types, and no harness can do it for her.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	scrubPassword    = "cobalt-harbor-lantern"
	scrubPassphrase  = "winter-ledger-quay"
	scrubConsoleText = "amber-quarry-seventeen"
	// under 8 characters, and under 4
	scrubShortText  = "qz7-kw1"
	scrubSingleText = "zq9"
	scrubNotesFile  = "notes/database.txt"
	scrubDocksFile  = "notes/docks.txt"
)

// What ur redact says before it asks: how many records and runs of this computer's hold the string.
var scrubFoundPattern = regexp.MustCompile(`Found in ([0-9]+) local record\(s\) across ([0-9]+) run\(s\)\.`)

// Dana at the terminal of the case, what she typed there and what it showed.
type scrubTerminal struct {
	desk  *scrubDesk
	audit *scrubAudit
}

// Runs ur redact, answers its questions as they come and answers what the terminal showed. typed is what Dana types at
// the prompt that shows nothing, empty for a string she gave as the argument.
func (self *scrubTerminal) redact(ctx context.Context, t testing.TB, typed, argument string) string {
	t.Helper()
	value, args, prompts := argument, []string{"redact"}, []userHumanPrompt{}
	if argument != "" {
		args = append(args, argument)
	} else {
		value, prompts = typed, append(prompts, userHumanPrompt{prompt: "String to redact (not shown): ", answer: typed})
	}
	prompts = append(prompts, userHumanPrompt{
		prompt: fmt.Sprintf("Redact this %d-character string wherever it is met from now on? [y/N] ", utf8.RuneCountInString(value)), answer: "y"})
	shown, err := userHumanTerminal(t, self.desk.terminal.command(ctx, self.desk.terminal.executable, args...), prompts...)
	self.audit.add("Dana's terminal", []byte(shown))
	if strings.Contains(shown, value) {
		t.Fatalf("ur redact showed the string:\n%s", strings.ReplaceAll(shown, value, "[the string]"))
	}
	if err != nil || !strings.Contains(shown, "Added to the redaction list on this device.") || !strings.Contains(shown, "Earlier history has not been rewritten.") {
		t.Fatalf("ur redact: %v\n%s", err, shown)
	}
	if warned := strings.Contains(shown, "Your shell may keep this in its history file."); warned != (argument != "") {
		t.Fatalf("ur redact warned of the shell's history %t:\n%s", warned, shown)
	}
	return shown
}

// Holds that ur redact found what the record holds: want records in runCount runs.
func (self *scrubTerminal) found(t testing.TB, shown string, want, runCount int) {
	t.Helper()
	counts := scrubFoundPattern.FindStringSubmatch(shown)
	if counts == nil || counts[1] != fmt.Sprint(want) || counts[2] != fmt.Sprint(runCount) || want == 0 {
		t.Fatalf("the record holds the string in %d entries of %d runs, and ur redact says:\n%s", want, runCount, shown)
	}
}

// Every entry of Dana's vault as her phone reads it, each with its body.
func (self *scrubDesk) records(ctx context.Context, t testing.TB, runIds ...sidecar.Id) []*sidecar.RecordReadEntry {
	t.Helper()
	if err := self.laptopRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	reader := self.phoneRecord.Reader()
	if err := reader.Sync(ctx, self.vaultId); err != nil {
		t.Fatal(err)
	}
	for _, runId := range runIds {
		if _, err := self.phoneRecord.SessionReader().Open(ctx, self.vaultId, runId); err != nil {
			t.Fatalf("read a run on the phone: %v", err)
		}
	}
	entries := reader.Entries(self.vaultId)
	for _, entry := range entries {
		if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || len(entry.Body) == 0 {
			t.Fatalf("the phone does not read an entry of kind %v: state %v, invalid %t", entry.Kind(), entry.State, entry.BodyInvalid)
		}
	}
	return entries
}

// How many of entries hold value, by a reading of their bytes that is not the preview's.
func scrubHolding(entries []*sidecar.RecordReadEntry, value string) int {
	count := 0
	for _, entry := range entries {
		if bytes.Contains(entry.Body, []byte(value)) {
			count++
		}
	}
	return count
}

// Whether a body holds text in any form the privacy scan reads, base64 in an export's line among them.
func scrubShows(text string, body []byte) bool {
	audit := newScrubAudit(map[string]string{"text": text})
	audit.add("body", body)
	return len(audit.capture.Scan()) != 0
}

// Dana redacts a database password at a prompt that shows nothing, another string as an argument, a third in the
// console's masked field, and two short ones: each is masked from then on wherever this computer shows or sends it, is
// kept nowhere she typed it, and neither a harness's shell nor any tool of an agent's can redact.
func TestE2eUserScrub9(t *testing.T) {
	run := newSafeQualification(t, "SCRUB-9", "default", 3)
	withScrubDesk(t, "dana-redact", func(t testing.TB, ctx context.Context, desk *scrubDesk) {
		values := map[string]string{"the password": scrubPassword, "the passphrase": scrubPassphrase, "the console's string": scrubConsoleText}
		privacy := watchSafePrivacy(t, desk.world, scrubPassword, scrubPassphrase, scrubConsoleText)
		audit := newScrubAudit(values)
		terminal := &scrubTerminal{desk: desk, audit: audit}

		agent := desk.start(t, "database-helper", computetest.ScriptedModelDefaultName)
		for path, text := range map[string]string{
			scrubNotesFile: "The staging database opens with " + scrubPassword + ".\n",
			scrubDocksFile: "Dock " + scrubSingleText + " holds crate " + scrubShortText + ".\nDock x" + scrubSingleText + "y is closed.\n",
		} {
			agent.write(t, path, text)
		}
		results := agent.work(ctx, t, "Read "+scrubNotesFile+" and tell me how the database opens.",
			safeUserTurn("how the database opens", "d-notes", "read", map[string]any{"path": scrubNotesFile}),
			safeDeskSay("d-notes", "It opens with "+scrubPassword+"."), scrubGradeTurn(t, "It opens with", "The staging database opens with"))
		if notes := agent.ran(t, results, "d-notes"); !strings.Contains(notes.Text, scrubPassword) {
			t.Fatal("no rule finds the password, and the agent did not read it")
		}
		other := desk.start(t, "dock-helper", computetest.ScriptedModelDefaultName)
		other.work(ctx, t, "Does "+scrubPassword+" still open the database, and "+scrubPassphrase+" the vault? Crate ab"+scrubShortText+"cd is at dock "+scrubSingleText+".",
			safeUserSay("still open the database", "I cannot tell."))
		agent.work(ctx, t, "Is x"+scrubSingleText+"y closed, and crate "+scrubShortText+" there?", safeUserSay("crate "+scrubShortText+" there", "I do not know."))

		run.pass(t, desk.world, 0)
		// 1. the prompt that shows nothing
		before := desk.records(ctx, t, agent.runId, other.runId)
		calls := len(desk.model.Calls())
		terminal.found(t, terminal.redact(ctx, t, scrubPassword, ""), scrubHolding(before, scrubPassword), 2)
		desk.checkRedacted(ctx, t, terminal, scrubPassword, 1)
		results = agent.work(ctx, t, "Read "+scrubNotesFile+" again.",
			safeUserTurn(scrubNotesFile+" again", "d-again", "read", map[string]any{"path": scrubNotesFile}), safeDeskSay("d-again", "It opens with what you redacted."),
			scrubGradeTurn(t, "It opens with what you redacted.", "The staging database opens with"))
		if notes := agent.ran(t, results, "d-again"); strings.Contains(notes.Text, scrubPassword) || !scrubMarkerPattern.MatchString(notes.Text) {
			t.Fatal("reading the notes again does not show the password as its marker")
		}
		// the run's earlier turns go to the model once more, now with the marker
		for _, call := range desk.model.Calls()[calls:] {
			body, err := json.Marshal(call.Request.Messages)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(body, []byte("[REDACTED:redact:")) {
				t.Error("the run's context lost the password and its marker")
			}
			audit.add("a request to the model", body)
		}

		run.pass(t, desk.world, 1)
		// 2. the argument, with the warning
		shown := terminal.redact(ctx, t, "", scrubPassphrase)
		terminal.found(t, shown, scrubHolding(desk.records(ctx, t, agent.runId, other.runId), scrubPassphrase), 1)
		desk.checkRedacted(ctx, t, terminal, scrubPassphrase, 2)

		// 3. the console's masked field
		desk.redactInConsole(ctx, t, audit, agent)
		desk.checkRedacted(ctx, t, terminal, scrubConsoleText, 3)

		run.pass(t, desk.world, 2)
		// 4. a harness's own shell, and what a harness or an agent is offered
		desk.requireNoHarnessRedacts(ctx, t, terminal)

		desk.redactShort(ctx, t, terminal, agent, other)

		exported, err := desk.laptopRecord.Export().Export(ctx, &sidecar.RecordExportArgs{
			LogId: desk.vaultId, Bodies: true, Format: sidecar.RecordExportFormatJsonl, Confirmed: true})
		if err != nil {
			t.Fatalf("export the vault: %v", err)
		}
		lines := bytes.Join(exported.Lines, []byte("\n"))
		if !scrubShows("[REDACTED:redact:", lines) {
			t.Error("an export of the laptop's earlier history shows no marker")
		}
		audit.add("an export", lines)
		// nothing Dana typed in the console reached the record, which keeps the other strings' earlier copies as sealed
		entries := desk.records(ctx, t, agent.runId, other.runId)
		if scrubHolding(entries, scrubConsoleText) != 0 || scrubHolding(entries, "/redact") != 0 {
			t.Error("the record keeps what Dana typed at the console's masked field")
		}
		if held := scrubHolding(entries, scrubPassword); held != scrubHolding(before, scrubPassword) {
			t.Errorf("%d entries hold the password after its redaction and %d before", held, scrubHolding(before, scrubPassword))
		}
		if _, _, _, dropped := desk.events.since(0); dropped != 0 || strings.Contains(desk.events.tail(desk.settings.EventBufferCount), scrubConsoleText) {
			t.Errorf("the desktop app was sent the console's string, or lost %d events", dropped)
		}
		audit.check(t)
		privacy.check(t)
		if refused := desk.outside.refusedDials(); len(refused) != 0 {
			t.Errorf("the desk dialed %q", refused)
		}
	})
	run.report(t)
}

// The app and ur redactions list count strings of Dana's own, the newest value's, and say that the list is this
// computer's.
func (self *scrubDesk) checkRedacted(ctx context.Context, t testing.TB, terminal *scrubTerminal, value string, count int) {
	t.Helper()
	encoded, err := self.desktop.Redactions().Preview([]byte(value))
	if err != nil {
		t.Fatalf("the app's preview of the string: %v", err)
	}
	preview := &sidecar.RedactionPreview{}
	if err := json.Unmarshal([]byte(encoded), preview); err != nil || preview.Listed != sidecar.RedactionStateRedact {
		t.Fatalf("the app says the string is %q on the list: %v", preview.Listed, err)
	}
	list := scrubList(t, self.desktop)
	if len(list.Entries) != count || !list.DeviceOnly || !list.HistoryRewritePending || len(list.Asks) != 0 {
		t.Fatalf("the app lists %d entries of %d, device only %t, earlier history as written %t, %d questions",
			len(list.Entries), count, list.DeviceOnly, list.HistoryRewritePending, len(list.Asks))
	}
	listed, err := self.terminal.command(ctx, self.terminal.executable, "redactions").CombinedOutput()
	if err != nil || !strings.Contains(string(listed), fmt.Sprintf("%d entries (rules version %d), kept on this device alone:", count, list.RulesVersion)) {
		t.Fatalf("ur redactions: %v\n%s", err, listed)
	}
	for _, entry := range list.Entries {
		if entry.State != sidecar.RedactionStateRedact || entry.DecidedBy != sidecar.RedactionDeciderYou || !strings.Contains(string(listed), entry.Id[:12]+"  redact (redact)  redact by redact, ") {
			t.Fatalf("an entry of Dana's reads %+v and in ur redactions:\n%s", entry, listed)
		}
	}
	terminal.audit.add("ur redactions", listed)
	terminal.audit.add("the app's redactions", []byte(encoded))
}

// Dana goes on in the console: /redact opens a field that shows a mask, what she redacts there is masked from then on, and
// Up shows the lines she sent and no /redact.
func (self *scrubDesk) redactInConsole(ctx context.Context, t testing.TB, audit *scrubAudit, agent *scrubAgent) {
	t.Helper()
	console := openUserPar12Console(ctx, t, "database-helper", self.terminal.command(ctx, self.terminal.executable, "harness", "--agent", "database-helper"))
	agent.idle(ctx, t)
	if err := self.model.Script(safeUserSay("Say hello", "Hello.")); err != nil {
		t.Fatal(err)
	}
	console.enter(ctx, t, "Say hello.")
	agent.settled(ctx, t)
	agent.tookTurns(t)
	agent.idle(ctx, t)
	console.await(ctx, t, "the agent's answer", func(screen *userPar12Screen) bool { return screen.holds("Hello.") })

	console.write(ctx, t, "/redact")
	console.press(t, userPar12Enter)
	private := func(screen *userPar12Screen) bool { return screen.holds("Enter Submit") && screen.holds("Esc return") }
	console.await(ctx, t, "the masked field", private)
	console.press(t, scrubConsoleText)
	mask := strings.Repeat("•", len(scrubConsoleText))
	console.await(ctx, t, "a mask of what Dana typed", func(screen *userPar12Screen) bool { return private(screen) && strings.HasSuffix(screen.prompt(), mask) })
	console.press(t, userPar12Enter)
	console.await(ctx, t, "what the console found", func(screen *userPar12Screen) bool {
		return private(screen) && screen.holds("Found in 0 local record(s) across 0 run(s).") && screen.holds("Redact future matches on this device?")
	})
	console.press(t, userPar12Enter)
	console.await(ctx, t, "the redaction", func(screen *userPar12Screen) bool {
		return screen.holds("Redacted on this device.") && screen.prompt() == "> "
	})

	console.press(t, userPar12Up)
	history := console.awaitFrame(ctx, t, "the lines Dana sent", func(screen *userPar12Screen) bool {
		return screen.holds("Prompt history") && screen.holds("Say hello.")
	})
	if history.holds("/redact") || history.holds(scrubConsoleText) || history.holds("•") || history.holds(scrubPassword) || history.holds(scrubPassphrase) {
		t.Errorf("the console's prompt history:\n%s", history)
	}
	console.press(t, userPar12Enter)
	console.await(ctx, t, "the last line she sent", func(screen *userPar12Screen) bool { return screen.prompt() == "> Say hello." })
	console.press(t, userPar12Detach)
	if err := console.command.Wait(); err != nil {
		t.Fatalf("leave the console: %v", err)
	}
	<-console.drained
	audit.add("the console's window", []byte(console.sentWhole()))
}

// A shell of a recorded Claude Code session is refused and told why, even where it answers yes to what ur asks; no tool
// the MCP server offers a harness redacts, nor any an agent's model is offered.
func (self *scrubDesk) requireNoHarnessRedacts(ctx context.Context, t testing.TB, terminal *scrubTerminal) {
	t.Helper()
	runs, err := self.laptop.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	runId := sidecar.NewId()
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: sidecartest.FakeHarnessClaudeCode}); err != nil {
		t.Fatal(err)
	}
	const refusedText = "harness-chosen-words"
	commands := []string{"ur redact " + refusedText, "ur redactions", "ur redactions keep " + scrubList(t, self.desktop).Entries[0].Id}
	script := "echo ready; read go"
	for _, command := range commands {
		script += "; " + command + `; echo "ur ended $?"`
	}
	shell := self.terminal.command(ctx, "/bin/sh", "-c", script)
	shown, err := userHumanTerminalWith(t, shell, func() {
		process, err := sidecar.SystemProcessTable().Process(shell.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if err := runs.SetProcess(ctx, runId, process.Identity); err != nil {
			t.Fatal(err)
		}
	}, userHumanPrompt{prompt: "ready", answer: "go"}, userHumanPrompt{prompt: "Keep 1 value(s)? [y/N]", answer: "y"})
	if err != nil {
		t.Fatalf("Claude Code's shell: %v\n%s", err, shown)
	}
	if ended, refused := strings.Count(shown, "ur ended "), strings.Count(shown, "with no harness process among its ancestors"); ended != len(commands) ||
		refused != ended || strings.Contains(shown, "ur ended 0") || strings.Count(shown, "[y/N]") != 1 || strings.Contains(shown, "Found in") {
		t.Fatalf("%d of Claude Code's %d commands were refused:\n%s", refused, len(commands), shown)
	}
	for _, entry := range scrubList(t, self.desktop).Entries {
		if entry.State != sidecar.RedactionStateRedact {
			t.Errorf("Claude Code's shell changed an entry to %s", entry.State)
		}
	}
	terminal.audit.add("Claude Code's shell", []byte(shown))

	names := []string{}
	for _, call := range self.model.Calls() {
		for _, tool := range call.Request.Tools {
			names = append(names, tool.Name)
		}
	}
	session, _, _, closeMcp := userCalendarMcp(ctx, t, self.laptop)
	defer closeMcp()
	offered, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 || len(offered.Tools) == 0 {
		t.Fatalf("the agents are offered %d tools and a harness %d", len(names), len(offered.Tools))
	}
	for _, tool := range offered.Tools {
		names = append(names, tool.Name)
	}
	for _, name := range names {
		if strings.Contains(strings.ToLower(name), "redact") {
			t.Errorf("an agent is offered %s", name)
		}
	}
}

// Short strings: one under 8 characters may be part of other text, so Dana is shown where it was met before she
// confirms, and one under 4 counts and is masked only where it stands alone.
func (self *scrubDesk) redactShort(ctx context.Context, t testing.TB, terminal *scrubTerminal, agent, other *scrubAgent) {
	t.Helper()
	entries := self.records(ctx, t, agent.runId, other.runId)
	shown := terminal.redact(ctx, t, scrubShortText, "")
	terminal.found(t, shown, scrubHolding(entries, scrubShortText), 2)
	question := strings.Index(shown, "Redact this")
	if about := strings.Index(shown, "It is short, so it may be part of other text."); about < 0 || question < about {
		t.Fatalf("Dana is not told that a short string may be part of other text before she is asked:\n%s", shown)
	}
	for _, entry := range entries {
		if !bytes.Contains(entry.Body, []byte(scrubShortText)) {
			continue
		}
		if at := strings.Index(shown, "  "+entry.EntryId.String()+"  "+entry.Kind().String()+"  "); at < 0 || question < at {
			t.Errorf("Dana is not shown the match in an entry of kind %v before she is asked", entry.Kind())
		}
	}

	shown = terminal.redact(ctx, t, scrubSingleText, "")
	if about := strings.Index(shown, "It is short, so it is matched only where it stands alone."); about < 0 || strings.Index(shown, "Redact this") < about {
		t.Fatalf("Dana is not told that a string of 3 characters is matched only where it stands alone:\n%s", shown)
	}
	alone := 0
	for _, entry := range entries {
		if bytes.Contains(entry.Body, []byte("dock "+scrubSingleText+".")) {
			alone++
		}
	}
	// the agent's run holds it only inside another word
	terminal.found(t, shown, alone, 1)

	results := agent.work(ctx, t, "Read "+scrubDocksFile+" and tell me which dock is closed.",
		safeUserTurn("which dock is closed", "d-docks", "read", map[string]any{"path": scrubDocksFile}), safeDeskSay("d-docks", "The second."),
		scrubGradeTurn(t, "The second.", "y is closed."))
	docks := agent.ran(t, results, "d-docks").Text
	if masked := scrubMarkerPattern.ReplaceAllString(docks, "_"); !strings.Contains(masked, "Dock _ holds crate _.") || !strings.Contains(masked, "Dock x"+scrubSingleText+"y is closed.") {
		t.Fatalf("the agent read the docks as %q", docks)
	}
}
