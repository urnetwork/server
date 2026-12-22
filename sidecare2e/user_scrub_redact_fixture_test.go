//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What Dana does to redact a value in SCRUB-10 to 14 (DESIGN-COMPUTE §37.6 to §37.12), and what a case looks for
// afterwards: the forms a value is written in, `ur redact` and `ur redactions` at a terminal, a run as `ur harness
// show` prints it, and the entries of the signed record that hold a form, counted on another device by reading them.
package sidecare2e

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// how each marker begins
	userRedactMarker = "[REDACTED:"
	// what `ur redact` says of the places it cannot reach (§37.11's named row)
	userRedactOutside = "Earlier main-screen output, terminal logs, multiplexer history, screenshots, and pasted copies may still contain the text."
	// how `ur redact` asks for the value and for the person's yes
	userRedactValuePrompt = "String to redact (not shown): "
	userRedactSurePrompt  = "wherever it is met from now on? [y/N] "
)

// One value in each form a run may hold it in.
type userRedactForms struct {
	value string
	// JSON's escapes, as a tool's details hold it
	escaped string
	// as a URL's query holds it
	percent string
	// a longer base64 text around it, and the characters of that text the value alone decides
	blob  string
	inner string
	// as a dump's line holds it
	hex string
	// UTF-16, little end first, as a file from another system holds it
	utf16 string
}

func newUserRedactForms(t testing.TB, value string) *userRedactForms {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	const before, after = "studio door, back stairs: ", " until the end of May"
	blob := base64.StdEncoding.EncodeToString([]byte(before + value + after))
	// a character that holds bits of the text beside the value may stay
	first, last := (len(before)*8+5)/6, (len(before)+len(value))*8/6
	wide := []byte{}
	for _, unit := range utf16.Encode([]rune(value)) {
		wide = append(wide, byte(unit), byte(unit>>8))
	}
	return &userRedactForms{value: value, escaped: strings.Trim(string(encoded), `"`), percent: url.QueryEscape(value), blob: blob,
		inner: blob[first:last], hex: hex.EncodeToString([]byte(value)), utf16: string(wide)}
}

// Each form text holds, by name. An escape can be escaped again, once for each JSON text around it.
func (self *userRedactForms) in(text string) []string {
	forms := map[string]string{"as written": self.value, "percent-encoded": self.percent, "in base64": self.inner,
		"in hex": self.hex, "in UTF-16": self.utf16}
	escaped := self.escaped
	for _, name := range []string{"escaped", "escaped twice", "escaped three times"} {
		forms[name] = escaped
		encoded, _ := json.Marshal(escaped)
		escaped = strings.TrimSuffix(strings.TrimPrefix(string(encoded), `"`), `"`)
	}
	names := []string{}
	for name, form := range forms {
		if strings.Contains(text, form) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// Text where a redacted value stood: its marker, and the value in no form.
func (self *userRedactForms) checkMasked(t testing.TB, what, text string) {
	t.Helper()
	if held := self.in(text); len(held) != 0 {
		t.Errorf("%s still holds the redacted value %v", what, held)
	}
	if !strings.Contains(text, userRedactMarker) {
		t.Errorf("%s shows no marker: %.2000q", what, text)
	}
}

// Serves on the machine's daemon what `ur redact`, `ur redactions`, `ur harness show` and the app's privacy screen
// call, as `ur daemon` does: the daemon refuses each of them to a harness's own process. Answers the machine's desktop app
// on the person's network, which a list is read for: the desk's own app is on none.
func serveUserRedact(t testing.TB, machine *userParMachine) *sdk.Sidecar {
	t.Helper()
	serveUserBotShow(t, machine)
	for _, method := range sidecar.RedactionsDaemonMethods(func(ctx context.Context, call *sidecar.DaemonCall) bool {
		return machine.core.HarnessAncestor(ctx, int(call.Hello.PeerPid))
	}) {
		if err := machine.git.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	networkId, err := sdk.ParseId(machine.core.Identity().NetworkId.String())
	if err != nil {
		t.Fatal(err)
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance, settings.DaemonSocketDir = machine.cli.instance, machine.cli.home
	return sdk.NewSidecarRemoteOnNetworkForTest(t, settings, networkId)
}

// Runs the record's own loop as the daemon's record component does: its passes look through held history after a
// release, and prepare a Team's notices (§37.9). Ends with stop, or with the case.
func userRedactTend(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		record.Run(ctx)
	}()
	stop = sync.OnceFunc(func() {
		cancel()
		<-ended
	})
	t.Cleanup(stop)
	return stop
}

// The person types the value at `ur redact`'s prompt and says yes. Answers what the terminal showed.
func userRedactValue(ctx context.Context, t testing.TB, cli *userGatewayCli, value string) string {
	t.Helper()
	output, err := userHumanTerminal(t, cli.command(ctx, cli.executable, "redact"),
		userHumanPrompt{prompt: userRedactValuePrompt, answer: value}, userHumanPrompt{prompt: userRedactSurePrompt, answer: "y"})
	if err != nil || !strings.Contains(output, "Added to the redaction list on this device.") {
		t.Fatalf("ur redact: %v\n%s", err, output)
	}
	if strings.Contains(output, value) {
		t.Errorf("the terminal echoed the value it was given:\n%s", output)
	}
	if !strings.Contains(output, userRedactOutside) {
		t.Errorf("ur redact did not name the places it cannot reach:\n%s", output)
	}
	return output
}

// What `ur` prints for args, at a terminal of the person's own.
func userRedactTerminal(ctx context.Context, t testing.TB, cli *userGatewayCli, args ...string) string {
	t.Helper()
	shown := cli.converse(ctx, nil, args...)
	if shown.err != nil {
		t.Fatalf("ur %v: %v\n%s", args, shown.err, shown.output)
	}
	return shown.output
}

// The person's list as the machine's app reads it, and the JSON it got.
func userRedactList(t testing.TB, app *sdk.Sidecar) (*sidecar.RedactionListView, string) {
	t.Helper()
	encoded, err := app.Redactions().List()
	if err != nil {
		t.Fatalf("read the redaction list in the app: %v", err)
	}
	listed := &sidecar.RedactionListView{}
	if err := json.Unmarshal([]byte(encoded), listed); err != nil {
		t.Fatal(err)
	}
	return listed, encoded
}

// The list of a person who redacted one value: its HMAC and length, by which it is met again, and nothing of it. An app is
// given neither the length nor the fingerprint.
func (self *userRedactForms) checkListed(t testing.TB, core *sidecar.Sidecar, listed *sidecar.RedactionListView, encoded string) {
	t.Helper()
	if len(listed.Entries) != 1 || len(userRedactOpen(listed)) != 0 || !listed.DeviceOnly {
		t.Fatalf("the list after one redaction: %s", encoded)
	}
	if entry := listed.Entries[0]; entry.State != sidecar.RedactionStateRedact || entry.DecidedHow != sidecar.RedactionDecidedRedact ||
		len(entry.Id) != 64 || entry.Length != 0 || entry.Fingerprint != "" {
		t.Errorf("the redacted value's entry in the app: %s", encoded)
	}
	list, err := core.Redactions()
	if err != nil {
		t.Fatal(err)
	}
	kept, err := list.List()
	if err != nil {
		t.Fatal(err)
	}
	whole, err := json.Marshal(kept)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept.Entries) != 1 || kept.Entries[0].Id != listed.Entries[0].Id || kept.Entries[0].Length != len(self.value) {
		t.Errorf("the device's own list: %s", whole)
	}
	if held := self.in(encoded + string(whole)); len(held) != 0 {
		t.Errorf("the list holds the value %v", held)
	}
}

// The questions of a list that wait for their person.
func userRedactOpen(listed *sidecar.RedactionListView) []*sidecar.RedactionAsk {
	return slices.DeleteFunc(slices.Clone(listed.Asks), func(ask *sidecar.RedactionAsk) bool { return !ask.Open() })
}

// The run of an agent the person opened from the app.
func (self *userParAgent) redactRunId() sidecar.Id { return self.Run().Id() }

// Puts a file into the agent's own workspace, as the person drops it there.
func (self *userParAgent) redactFile(t testing.TB, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(self.workspace, name), []byte(text), 0o600); err != nil {
		t.Fatalf("put %s in the workspace: %v", name, err)
	}
}

// A call that reads a file of the agent's workspace.
func userRedactRead(t testing.TB, id, name string) *computetest.ScriptedToolCall {
	t.Helper()
	return parDeskCall(t, id, "read", map[string]string{"path": name})
}

// Opens an agent, has it read name, which holds text, and lets it answer. Answers the settled agent.
func userRedactReads(ctx context.Context, t testing.TB, machine *userParMachine, agentName, model, name, text string) *userParAgent {
	t.Helper()
	agent := machine.open(ctx, t, agentName, model)
	agent.redactFile(t, name, text)
	prompt := "Read " + name + " and say when you have."
	machine.desk.script(t, agent.prompted(prompt, userRedactRead(t, agentName+"-read", name)),
		agent.after(agentName+"-read", &computetest.ScriptedTurn{Text: []string{"I read it."}}))
	events := agent.settled(t, agent.prompt(t, prompt))
	if call := userParCallOf(t, events, 0, agentName+"-read"); call.failed {
		t.Fatalf("%s could not read %s: %s", agentName, name, call.text)
	}
	return agent
}

// The entries of the vault that hold any form of the value, by run, as another device of the person's reads them from
// the signed record. "" counts the programs and open threads that hold it, which outlive a run and name none.
func (self *userRedactForms) recorded(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId sidecar.Id) map[string]int {
	t.Helper()
	reader := record.Reader()
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("read the vault on another device: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, vaultId, nil); err != nil {
		t.Fatalf("read the vault's bodies on another device: %v", err)
	}
	runCounts, kinds := map[string]int{}, []string{}
	for _, entry := range reader.Entries(vaultId) {
		if held := self.in(string(entry.Body)); len(held) != 0 {
			run := ""
			if named := entry.Header.Header.GetRunId(); len(named) != 0 {
				runId, err := sidecar.IdFromBytes(named)
				if err != nil {
					t.Fatalf("an entry with the value names its run as %x: %v", named, err)
				}
				run = runId.String()
			} else if kind := entry.Kind(); kind != sidecar.RecordKindThread && kind != sidecar.RecordKindProgram {
				t.Errorf("a %s with the value names no run", entry.Kind())
			}
			runCounts[run]++
			kinds = append(kinds, entry.Kind().String()+" "+strings.Join(held, " and "))
		}
	}
	t.Logf("the record holds the value in %d entries: %s", len(kinds), strings.Join(kinds, "; "))
	return runCounts
}

// What the device holds of the vault and cannot read, by kind and state: a rescan waits for each of them.
func userRedactUnread(record *sidecar.SidecarRecord, vaultId sidecar.Id) (entryCount int, unread map[string]int) {
	entries := record.Reader().Entries(vaultId)
	unread = map[string]int{}
	for _, entry := range entries {
		if !entry.State.KeyGone() && (entry.State != sidecar.RecordEntryLive || entry.Body == nil || entry.BodyInvalid || entry.BodyGeneric) {
			unread[fmt.Sprintf("%s %s invalid=%t generic=%t", entry.Kind(), entry.State, entry.BodyInvalid, entry.BodyGeneric)]++
		}
	}
	return len(entries), unread
}

// Waits for the app to be told to draw the agent again after a redaction, and has it do so: each text it was shown is
// sent to the list and drawn as answered. drawn is what the app then has on its screen, a line for each event.
func (self *userParAgent) redactRedrawn(t testing.TB, app *sdk.Sidecar, forms *userRedactForms) (drawn string) {
	t.Helper()
	events := self.feed.await(t, self.Name()+"'s redraw", func(events []*sidecar.HarnessEvent) bool {
		return slices.ContainsFunc(events, func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventRedaction })
	})
	at := slices.IndexFunc(events, func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventRedaction })
	before, lines := 0, []string{}
	for index, event := range events {
		encoded, err := event.Json()
		if err != nil {
			t.Fatal(err)
		}
		if held := forms.in(string(encoded)); len(held) != 0 {
			before++
			if at < index {
				t.Errorf("the app was shown the value %v after the redaction, in %s", held, event.Type)
			}
		}
		lines = append(lines, userRedactDisplayed(t, app, string(encoded)))
	}
	if before == 0 {
		t.Fatalf("the app never showed the value it now draws again:\n%s", userParShown(events))
	}
	return strings.Join(lines, "\n")
}

// text as the app may draw it now.
func userRedactDisplayed(t testing.TB, app *sdk.Sidecar, text string) string {
	t.Helper()
	displayed, err := app.Redactions().Display(text)
	if err != nil {
		t.Fatalf("draw a text again after the redaction: %v", err)
	}
	return displayed
}

// Waits until what the window was sent holds text, before a console clears its screen as after.
func (self *userPar12Console) redactAwaitSent(ctx context.Context, t testing.TB, text string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userPar12ScreenWait)
	defer cancel()
	for {
		self.stateLock.Lock()
		sent, changed := self.output.String(), self.changed
		self.stateLock.Unlock()
		if strings.Contains(sent, text) {
			return
		}
		select {
		case <-changed:
		case <-self.drained:
			t.Fatalf("%s's window closed before it was sent %q:\n%.4000s", self.agent, text, sent)
		case <-ctx.Done():
			t.Fatalf("%s's window was never sent %q: %v\n%.4000s", self.agent, text, ctx.Err(), sent)
		}
	}
}

// Presses a page key until the screen holds text.
func (self *userPar12Console) redactPage(ctx context.Context, t testing.TB, key, text string) {
	t.Helper()
	const pageCount = 12
	frames := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.frameCount
	}
	for range pageCount {
		if parseUserPar12Screen(self.painted()).holds(text) {
			return
		}
		before := frames()
		self.press(t, key)
		self.awaitFrame(ctx, t, "the next page", func(screen *userPar12Screen) bool { return before < frames() && screen.painted() })
	}
	t.Fatalf("%s's window has no %q on %d pages:\n%s", self.agent, text, pageCount, parseUserPar12Screen(self.painted()))
}
