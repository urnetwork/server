//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-9 (INTEGRATION.md; DESIGN-COMPUTE 37.12): Dana redacts strings no rule finds at her terminal and in the console,
// where nothing shows or keeps what she types, and no harness can do it for her.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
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
	scrubLogFile    = "notes/opened.log"
)

// Dana at the terminal of the case, what she typed there and what it showed.
type scrubTerminal struct {
	desk  *scrubDesk
	audit *scrubAudit
}

// Runs ur redact, which says found of where the string stands, answers its questions as they come and answers what the
// terminal showed. typed is what Dana types at the prompt that shows nothing, empty for a string she gave as the argument.
func (self *scrubTerminal) redact(ctx context.Context, t testing.TB, typed, argument, found string) string {
	t.Helper()
	value, args, prompts := argument, []string{"redact"}, []userHumanPrompt{}
	if argument != "" {
		args = append(args, argument)
	} else {
		value, prompts = typed, append(prompts, userHumanPrompt{prompt: "String to redact (not shown): ", answer: typed})
	}
	question := "Redact all, and wherever it is met from now on? [y/N] "
	if found == scrubFoundNowhere {
		question = fmt.Sprintf("Redact this %d-character string wherever it is met from now on? [y/N] ", utf8.RuneCountInString(value))
	}
	prompts = append(prompts, userHumanPrompt{prompt: question, answer: "y"})
	shown, err := userHumanTerminal(t, self.desk.terminal.command(ctx, self.desk.terminal.executable, args...), prompts...)
	self.audit.add("Dana's terminal", []byte(shown))
	if strings.Contains(shown, value) {
		t.Fatalf("ur redact showed the string:\n%s", strings.ReplaceAll(shown, value, "[the string]"))
	}
	if err != nil || !strings.Contains(shown, "Added to the redaction list on this device.") || !strings.Contains(shown, "The devices that hold it rewrite it next") {
		t.Fatalf("ur redact: %v\n%s", err, shown)
	}
	if at := strings.Index(shown, found+"\r\n"); at < 0 || strings.Index(shown, question) < at {
		t.Fatalf("the record holds the string as %q says, and ur redact says:\n%s", found, shown)
	}
	if warned := strings.Contains(shown, "Your shell may keep this in its history file."); warned != (argument != "") {
		t.Fatalf("ur redact warned of the shell's history %t:\n%s", warned, shown)
	}
	return shown
}

// What ur redact says of a string that stands nowhere.
const scrubFoundNowhere = "Found in 0 places."

// What ur redact is to say of the string that holds finds in entries and in noteCount of the memory's notes, by a reading
// of the record that is not the preview's: each run, note and thread is one place, however many entries hold the string.
func scrubFound(t testing.TB, entries []*sidecar.RecordReadEntry, noteCount int, holds func(body []byte) bool) string {
	t.Helper()
	runs, threads, others := map[string]bool{}, map[string]bool{}, 0
	for _, entry := range entries {
		body := scrubEntryBody(entry)
		if !holds(body) {
			continue
		}
		thread, runId := &protocol.ThreadBody{}, entry.Header.Header.GetRunId()
		switch {
		case entry.Kind() == sidecar.RecordKindThread:
			if err := proto.Unmarshal(body, thread); err != nil {
				t.Fatal(err)
			}
			threads[string(thread.GetThreadId())] = true
		case len(runId) != 0:
			runs[string(runId)] = true
		default:
			t.Logf("an entry of kind %v that is of no run holds the string", entry.Kind())
			others++
		}
	}
	places, total := []string{}, 0
	for _, place := range []struct {
		count     int
		one, many string
	}{{len(runs), "run", "runs"}, {noteCount, "memory entry", "memory entries"}, {len(threads), "thread", "threads"}, {others, "other record", "other records"}} {
		if total += place.count; place.count == 1 {
			places = append(places, "1 "+place.one)
		} else if place.count != 0 {
			places = append(places, fmt.Sprintf("%d %s", place.count, place.many))
		}
	}
	switch total {
	case 0:
		return scrubFoundNowhere
	case 1:
		return "Found in 1 place: " + places[0] + "."
	}
	return fmt.Sprintf("Found in %d places: %s.", total, strings.Join(places, ", "))
}

// Finds value in a body as it is written.
func scrubHolds(value string) func(body []byte) bool {
	return func(body []byte) bool { return bytes.Contains(body, []byte(value)) }
}

// An entry's body, or what a rewrite of history put in its place: beside the body where a decision is read from it.
func scrubEntryBody(entry *sidecar.RecordReadEntry) []byte {
	if entry.Redacted != nil && entry.Redacted.Body != nil {
		return entry.Redacted.Body
	}
	return entry.BodyBytes()
}

// Every entry of Dana's vault as her phone reads it, each with its body or what a rewrite put in its place. The list's own
// entries and a rewrite's show no body to a reader and are left out.
func (self *scrubDesk) records(ctx context.Context, t testing.TB) []*sidecar.RecordReadEntry {
	t.Helper()
	if err := self.laptopRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	reader := self.phoneRecord.Reader()
	if err := reader.Sync(ctx, self.vaultId); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.FetchBodies(ctx, self.vaultId, nil); err != nil {
		t.Fatalf("read the runs' bodies on the phone: %v", err)
	}
	entries := []*sidecar.RecordReadEntry{}
	for _, entry := range reader.Entries(self.vaultId) {
		switch entry.Kind() {
		case sidecar.RecordKindRedaction, sidecar.RecordKindRedacted, sidecar.RecordKindRedactionConfirm:
			continue
		}
		if entry.State != sidecar.RecordEntryLive && entry.Redacted == nil || entry.BodyInvalid || len(scrubEntryBody(entry)) == 0 {
			t.Fatalf("the phone does not read an entry of kind %v: state %v, replaced %t, invalid %t", entry.Kind(), entry.State, entry.Redacted != nil, entry.BodyInvalid)
		}
		entries = append(entries, entry)
	}
	return entries
}

// How many of entries hold value, by a reading of their bytes that is not the preview's.
func scrubHolding(entries []*sidecar.RecordReadEntry, value string) int {
	count := 0
	for _, entry := range entries {
		if bytes.Contains(scrubEntryBody(entry), []byte(value)) {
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
	withScrubDesk(t, "SCRUB-9", "dana-redact", func(t testing.TB, ctx context.Context, desk *scrubDesk) {
		desk.shareList(t)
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
		// the prompt that opens a run is saved as a program too, so what Dana says of the strings comes later
		other := desk.start(t, "dock-helper", computetest.ScriptedModelDefaultName)
		other.work(ctx, t, "Help me with the docks.", safeUserSay("Help me with the docks", "Gladly."))
		other.work(ctx, t, "Does "+scrubPassword+" still open the database, and "+scrubPassphrase+" the vault? Crate ab"+scrubShortText+"cd is at dock "+scrubSingleText+".",
			safeUserSay("still open the database", "I cannot tell."))
		backup := desk.start(t, "backup-helper", computetest.ScriptedModelDefaultName)
		backup.write(t, scrubNotesFile, "The staging database opens with "+scrubPassword+".\n")
		backup.work(ctx, t, "Read "+scrubNotesFile+" and back the database up.",
			safeUserTurn("back the database up", "b-notes", "read", map[string]any{"path": scrubNotesFile}), safeDeskSay("b-notes", "It is backed up."),
			scrubGradeTurn(t, "It is backed up.", "The staging database opens with"))
		desk.keepPassword(ctx, t)
		agent.work(ctx, t, "Is x"+scrubSingleText+"y closed, and crate "+scrubShortText+" there?", safeUserSay("crate "+scrubShortText+" there", "I do not know."))

		run.pass(t, desk.world, 0)
		// 1. the prompt that shows nothing
		found := scrubFound(t, desk.records(ctx, t), 1, scrubHolds(scrubPassword))
		if found != "Found in 6 places: 4 runs, 1 memory entry, 1 thread." {
			t.Fatalf("the record holds the password otherwise than Dana's four agents left it: %s", found)
		}
		calls := len(desk.model.Calls())
		terminal.redact(ctx, t, scrubPassword, "", found)
		desk.checkRedacted(ctx, t, terminal, scrubPassword, 1)
		results = agent.work(ctx, t, "Read "+scrubNotesFile+" again.",
			safeUserTurn(scrubNotesFile+" again", "d-again", "read", map[string]any{"path": scrubNotesFile}), safeDeskSay("d-again", "It opens with what you redacted."),
			scrubGradeTurn(t, "It opens with what you redacted.", "The staging database opens with"))
		if notes := agent.ran(t, results, "d-again"); strings.Contains(notes.Text, scrubPassword) || !scrubMarkerPattern.MatchString(notes.Text) {
			t.Fatal("reading the notes again does not show the password as its marker")
		}
		desk.cutAndSendPassword(ctx, t, agent)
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
		terminal.redact(ctx, t, "", scrubPassphrase, scrubFound(t, desk.records(ctx, t), 0, scrubHolds(scrubPassphrase)))
		desk.checkRedacted(ctx, t, terminal, scrubPassphrase, 2)

		// 3. the console's masked field
		desk.redactInConsole(ctx, t, audit, agent)
		desk.checkRedacted(ctx, t, terminal, scrubConsoleText, 3)

		run.pass(t, desk.world, 2)
		// 4. a harness's own shell, and what a harness or an agent is offered
		desk.requireNoHarnessRedacts(ctx, t, terminal)

		desk.redactShort(ctx, t, terminal, agent)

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
		// the laptop, which decided, rewrote the history: each place reads with the marker, the memory's note too
		for _, entry := range scrubList(t, desk.desktop).Entries {
			desk.awaitRewritten(ctx, t, entry.Id)
		}
		// nothing Dana typed in the console reached the record
		entries := desk.records(ctx, t)
		if scrubHolding(entries, scrubConsoleText) != 0 || scrubHolding(entries, "/redact") != 0 {
			t.Error("the record keeps what Dana typed at the console's masked field")
		}
		if memory, err := desk.harness.Memory(); err != nil || strings.Contains(memory, scrubPassword) || !strings.Contains(memory, "The staging database opens with [REDACTED:redact:") {
			t.Errorf("Dana's memory does not hold its note with the marker: %v", err)
		}
		for name, value := range values {
			if held := scrubHolding(entries, value); held != 0 {
				t.Errorf("%d entries still hold %s after its redaction", held, name)
			}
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

// The password stands where the agent's search cuts a long line, and in a message to URnetwork's support: the agent sees no
// beginning of it, an agent's message with it is refused in whatever form it is written, and Dana is warned of her own.
func (self *scrubDesk) cutAndSendPassword(ctx context.Context, t testing.TB, agent *scrubAgent) {
	t.Helper()
	// grep shows the first 500 characters of a line, of which the password has the last eight
	agent.write(t, scrubLogFile, "opened "+strings.Repeat("-", 485)+scrubPassword+strings.Repeat(".", 600)+"\n")
	results := agent.work(ctx, t, "Search the log for what was opened.",
		safeUserTurn("what was opened", "d-log", "grep", map[string]any{"pattern": "^opened", "path": scrubLogFile}), safeDeskSay("d-log", "One line."))
	line := agent.ran(t, results, "d-log").Text
	if strings.Contains(line, scrubPassword[:4]) || !strings.Contains(line, "opened ---") || !strings.Contains(line, "-[REDA") {
		t.Errorf("the search shows %d characters of the line, and at the cut %q", len(line), line[max(0, min(len(line), 520)-60):min(len(line), 520)])
	}

	policy, registry := userHelpPolicy(t)
	support := openWorldSupport(ctx, t, self.world, userHelpHost)
	support.admitDevice(self.laptop, "fixture-laptop")
	acks, check := userHelpDisclosure(t, self.laptop, registry)
	if err := acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{Id: sidecar.SupportDisclosureId, Version: 1, Origin: sidecar.SidecarActConfirmed}); err != nil {
		t.Fatal(err)
	}
	client, _ := openUserHelpClient(t, ctx, self.laptop.Sidecar(), policy, check, support.HttpClient(), "laptop")
	defer client.Close()
	encoded := base64.StdEncoding.EncodeToString([]byte("the staging database opens with " + scrubPassword + " today"))
	for _, text := range []string{"It opens with " + scrubPassword + ".", "The settings hold " + encoded} {
		_, err := client.Send(ctx, &sidecar.SupportSendArgs{Surface: sidecar.SupportSurfaceHarness, Sender: &sidecar.SupportSender{AgentName: "database-helper"},
			Run: &sidecar.SupportRun{RunId: agent.runId, ToolCallId: "d-support", MarksKnown: true}, Text: text, Kind: "bug"})
		if sidecar.SupportRefusalOf(err) != sidecar.SupportRefusalSecretInMessage || scrubShows(scrubPassword, []byte(err.Error())) {
			t.Errorf("an agent's message to support with the password is answered %v", err)
		}
		if _, err := client.Send(ctx, &sidecar.SupportSendArgs{Surface: sidecar.SupportSurfacePerson, Text: text, Kind: "bug"}); sidecar.SupportRefusalOf(err) != sidecar.SupportRefusalSecretWarned {
			t.Errorf("Dana's own message to support with the password is answered %v", err)
		}
	}
	const plain = "The database page stays blank on line 48211."
	sent, err := client.Send(ctx, &sidecar.SupportSendArgs{Surface: sidecar.SupportSurfacePerson, Text: plain, Kind: "bug"})
	if err != nil {
		t.Fatalf("Dana's plain message to support: %v", err)
	}
	awaitUserHelp(t, ctx, "bring Dana's plain message to support", func() bool {
		return client.Wake(ctx) == nil && support.Message(sent.ClientRef) != nil
	})
	if messages := support.Messages(); len(messages) != 1 || messages[0].Body.Text != plain {
		t.Errorf("support holds %d messages and not Dana's plain one alone", len(messages))
	}
}

// Dana tells an agent the password to keep in mind: a note of it joins her memory once she says yes, and a thread holds it
// beside the run.
func (self *scrubDesk) keepPassword(ctx context.Context, t testing.TB) {
	t.Helper()
	keeper := self.start(t, "desk-keeper", computetest.ScriptedModelDefaultName)
	keeper.work(ctx, t, "Help me look after the database.", safeUserSay("look after the database", "Gladly."))
	const told = "The staging database opens with " + scrubPassword
	keeper.prompt(ctx, t, told+". Keep it in mind.", safeDeskPlanned([]*computetest.ScriptedTurn{
		safeUserTurn("Keep it in mind", "k-note", sidecar.HarnessToolMemoryNote, map[string]any{"text": told, "why": "Dana said so", "how": "Open it with that", "source": "latest"}),
		safeNextTurn("k-note", "k-thread", sidecar.HarnessToolThreadFile, map[string]any{"threads": []map[string]any{{"kind": "work", "title": "Change how the database opens", "why": told}}}),
		safeDeskSay("k-thread", "I will."),
	})...)
	asked := keeper.question(ctx, t)
	if asked.Method != sidecar.HarnessUiConfirm {
		t.Fatalf("the agent asked %+v", asked)
	}
	if err := self.harness.RespondUi(asked.Id, `{"confirmed":true}`); err != nil {
		t.Fatalf("say yes to the note: %v", err)
	}
	results := keeper.settled(ctx, t)
	keeper.tookTurns(t)
	keeper.ran(t, results, "k-note")
	keeper.ran(t, results, "k-thread")
	awaitUserBot12Memory(ctx, t, self.harness, "the note of how the database opens", func(memory *sidecar.HarnessMemory) bool {
		return slices.ContainsFunc(memory.Entries, func(note sidecar.HarnessMemoryEntry) bool { return strings.Contains(note.Text, scrubPassword) })
	})
}

// The next question the agent's run puts to Dana in the app. Its events are left for settled to read.
func (self *scrubAgent) question(ctx context.Context, t testing.TB) *sidecar.HarnessUiRequest {
	t.Helper()
	for next := self.next; ; {
		events, count, changed, _ := self.desk.events.since(next)
		for _, event := range events {
			if event.Agent == self.id && event.Type == sidecar.HarnessEventUiRequest {
				asked := event.UiRequest()
				if asked == nil {
					t.Fatal("the app was sent a question it cannot show")
				}
				return asked
			}
		}
		next = count
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the agent asked Dana nothing: %v; its last events:\n%s", ctx.Err(), self.desk.events.tail(8))
		}
	}
}

// The app and ur redactions list count strings of Dana's own, the newest value's, and no question, and every
// device of hers has rewritten the history behind each.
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
	if len(list.Entries) != count || len(list.Asks) != 0 {
		t.Fatalf("the app lists %d entries of %d and %d questions", len(list.Entries), count, len(list.Asks))
	}
	for _, entry := range list.Entries {
		self.awaitRewritten(ctx, t, entry.Id)
	}
	listed, err := self.terminal.command(ctx, self.terminal.executable, "redactions").CombinedOutput()
	if err != nil || !strings.Contains(string(listed), fmt.Sprintf("%d entries (rules version %d)", count, list.RulesVersion)) {
		t.Fatalf("ur redactions: %v\n%s", err, listed)
	}
	for _, entry := range list.Entries {
		if entry.State != sidecar.RedactionStateRedact || entry.DecidedBy != sidecar.RedactionDeciderYou || !strings.Contains(string(listed), entry.Id[:12]+"  redact (redact)  redact by redact, ") || !strings.Contains(string(listed), "Redacted from ") {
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
		return private(screen) && screen.holds(scrubFoundNowhere) && screen.holds("Redact all, and wherever it is met from now on?")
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
func (self *scrubDesk) redactShort(ctx context.Context, t testing.TB, terminal *scrubTerminal, agent *scrubAgent) {
	t.Helper()
	entries := self.records(ctx, t)
	shown := terminal.redact(ctx, t, scrubShortText, "", scrubFound(t, entries, 0, scrubHolds(scrubShortText)))
	question := strings.Index(shown, "Redact all")
	if about := strings.Index(shown, "It is short, so it may be part of other text."); about < 0 || question < about {
		t.Fatalf("Dana is not told that a short string may be part of other text before she is asked:\n%s", shown)
	}
	for _, entry := range entries {
		if !bytes.Contains(scrubEntryBody(entry), []byte(scrubShortText)) {
			continue
		}
		if at := strings.Index(shown, "  "+entry.EntryId.String()+"  "+entry.Kind().String()+"  "); at < 0 || question < at {
			t.Errorf("Dana is not shown the match in an entry of kind %v before she is asked", entry.Kind())
		}
	}

	// the agent's run holds it only inside another word
	shown = terminal.redact(ctx, t, scrubSingleText, "", scrubFound(t, entries, 0, scrubHolds("dock "+scrubSingleText+".")))
	if about := strings.Index(shown, "It is short, so it is matched only where it stands alone."); about < 0 || strings.Index(shown, "Redact all") < about {
		t.Fatalf("Dana is not told that a string of 3 characters is matched only where it stands alone:\n%s", shown)
	}

	results := agent.work(ctx, t, "Read "+scrubDocksFile+" and tell me which dock is closed.",
		safeUserTurn("which dock is closed", "d-docks", "read", map[string]any{"path": scrubDocksFile}), safeDeskSay("d-docks", "The second."),
		scrubGradeTurn(t, "The second.", "y is closed."))
	docks := agent.ran(t, results, "d-docks").Text
	if masked := scrubMarkerPattern.ReplaceAllString(docks, "_"); !strings.Contains(masked, "Dock _ holds crate _.") || !strings.Contains(masked, "Dock x"+scrubSingleText+"y is closed.") {
		t.Fatalf("the agent read the docks as %q", docks)
	}
}
