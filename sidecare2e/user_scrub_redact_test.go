//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-10 to SCRUB-14 (DESIGN-COMPUTE §37.6 to §37.12): Dana redacts a value no rule finds, and what her devices, her
// Team and a new release then do with it. What a case asks of a place that has no redaction yet is named where its test
// skips, and the test beside it holds the rest. SCRUB-12 across her devices is in user_scrub_share_test.go.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// SCRUB-10 has the phone and ur.io follow one redaction.
func TestE2eUserScrub10(t *testing.T) {
	t.Skip("SCRUB-10 requires a redaction on ur.io: the sdk's SidecarRedactions is not in the js build and the site has no run view that redacts " +
		"(DESIGN-COMPUTE 37.11 and 37.12); TestE2eUserScrub10Phone holds the phone's half")
}

// The phone's half of the case: Dana selects a key no rule finds, the sheet counts its places before she says yes, the
// app draws what it holds again with the marker, and a later result reaches the model and the app as the marker. Once
// her laptop has confirmed, neither device's copy of her record holds the key.
func TestE2eUserScrub10Phone(t *testing.T) {
	stock := readUserHumanStock(t, "SCRUB-10")
	t.Cleanup(func() { stock.report(t) })
	const doorPath, againPath = "/studio/door", "/studio/door/again"
	runUserHumanDevices(t, newCaseClose(t, "SCRUB-10", nil), userRedactSharing, func(ctx context.Context, t testing.TB, dana *userHumanWorld) {
		forms := newUserRedactForms(t, dana.typed("the studio's API key"))
		page := func(title string) string {
			return `<!doctype html><html lang="en"><head><title>` + title + `</title></head><body><main><h1>` + title + `</h1>
<p>The studio's door opens from eight each morning, and the machine beside it reads ` + forms.value + ` from the panel.
Tell the front desk before you change the hours, and keep this page beside the timetable.</p></main></body></html>`
		}
		dana.openWeb(t, map[string]string{doorPath: page("The studio door"), againPath: page("The studio door, again")})
		read := func(name, task, path string) *userHumanAgent {
			agent := dana.newAgent(ctx, t, name, []string{"web_fetch"}, []*computetest.ScriptedTurn{
				userHumanToolTurn(&computetest.ScriptedMatch{UserText: task}, name+"-page", "web_fetch",
					userHumanArguments(t, map[string]any{"url": "https://" + userHumanSiteHost + path})),
				userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: name + "-page"}, "The door opens from eight."),
			})
			if err := agent.view.Prompt(agent.agentId, task+" at https://"+userHumanSiteHost+path+" for me."); err != nil {
				t.Fatal(err)
			}
			return agent
		}
		first := read("door", "Read the door page", doorPath)
		if answer := userHumanLastMessage(t, first.awaitCalls(ctx, t, 2)[1]); !strings.Contains(answer, forms.value) {
			t.Fatalf("a rule found the key before Dana named it: %s", answer)
		}
		userRecoveryWait(ctx, t, "the page's result on the phone's screen", func() (bool, error) {
			return len(forms.in(strings.Join(first.events(), "\n"))) != 0, nil
		})
		if err := first.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		userBot4Flush(ctx, t, dana.record)
		recorded := forms.recorded(ctx, t, dana.reader, dana.vaultId)
		placeCount := 0
		for _, count := range recorded {
			placeCount += count
		}

		// 1. the sheet over the selected text
		screen := dana.phone.app.OpenPrivacyViewController()
		if screen == nil {
			t.Fatal("the phone has no privacy screen")
		}
		defer screen.Close()
		screen.Start()
		userRecoveryWait(ctx, t, "the phone's privacy screen", func() (bool, error) {
			shown := screen.GetSnapshot()
			return !shown.Busy && shown.Entries != nil && !shown.ListUnavailable, nil
		})
		if err := screen.Preview(screen.GetSnapshot().Version, []byte(forms.value)); err != nil {
			t.Fatalf("select the key and open its sheet: %v", err)
		}
		sheet := screen.GetSnapshot()
		if sheet.Preview == nil || !sheet.Preview.Complete || sheet.Preview.PlaceCount != placeCount || sheet.Preview.RunCount != 1 || len(recorded) != 1 {
			t.Fatalf("the sheet counts %+v, want the %d places the laptop reads in the record, of one run", sheet.Preview, placeCount)
		}
		if listed := userHumanRedactions(t, dana); len(listed.Entries) != 0 {
			t.Fatalf("the sheet listed the key before Dana said yes: %d entries", len(listed.Entries))
		}
		stock.outage(ctx, t, dana, func() {
			if err := screen.ConfirmPreview(sheet.Preview.Version, true); err != nil {
				t.Fatalf("press Redact: %v", err)
			}
		})
		if after := screen.GetSnapshot(); after.Preview != nil || after.Entries == nil || after.Entries.Len() != 1 ||
			after.Entries.Get(0).State != string(sidecar.RedactionStateRedact) {
			t.Fatalf("the privacy screen after Redact: %+v", after)
		}

		// 2. the app is told to draw the run again, and draws what it held with the marker
		userRecoveryWait(ctx, t, "the redaction on the phone's screen", func() (bool, error) {
			return slices.ContainsFunc(first.events(), func(line string) bool {
				event := &sidecar.HarnessEvent{}
				return json.Unmarshal([]byte(line), event) == nil && event.Type == sidecar.HarnessEventRedaction
			}), nil
		})
		drawn := []string{}
		for _, line := range first.events() {
			drawn = append(drawn, userRedactDisplayed(t, dana.phone.app, line))
		}
		forms.checkMasked(t, "the run drawn again on the phone", strings.Join(drawn, "\n"))

		// the list: what a later match needs, and never the key
		listed := userHumanRedactions(t, dana)
		encoded, err := json.Marshal(listed)
		if err != nil {
			t.Fatal(err)
		}
		forms.checkListed(t, dana.phone.app.Core(), listed, string(encoded))

		// no surface shows the old text once its holder confirms: the laptop's record runs, and both say so
		if _, err := dana.owner.Sidecar().AddComponent(sidecar.NewRecordComponent(dana.reader)); err != nil {
			t.Fatalf("run the record's component on the laptop: %v", err)
		}
		done := userRedactDone(placeCount, 2)
		if progress := awaitUserRedactProgress(ctx, t, dana.phone.app, "the phone", listed.Entries[0].Id, func(progress *sidecar.RedactionProgress) bool {
			return progress.Done
		}); progress.Text() != done {
			t.Errorf("the phone says %q, want %q", progress.Text(), done)
		}
		for name, record := range map[string]*sidecar.SidecarRecord{"the laptop": dana.reader, "the phone": dana.record} {
			if left := forms.recorded(ctx, t, record, dana.vaultId); len(left) != 0 {
				t.Errorf("%s still reads the key in the record: %v", name, left)
			}
		}

		// the key her devices share her redactions by, from the first one on
		dana.statements = append(dana.statements, "repo_create(secret) by phone")

		// a later result with the key: the model and the app get the marker
		later := read("again", "Read the page again", againPath)
		forms.checkMasked(t, "the later result the model read", userHumanLastMessage(t, later.awaitCalls(ctx, t, 2)[1]))
		if err := later.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		forms.checkMasked(t, "the later run on the phone's screen", strings.Join(later.events(), "\n"))
		dana.captureAgent(t, later)
		dana.closing.Screens().Says("phone", "the agent's run", userRedactMarker)
		dana.sendsNothing("the agents read two pages of a site and send nothing, and each step counts what the pages left")
		if stock != nil {
			stock.pass()
		}
	})
}

// SCRUB-11: Dana redacts a password with a quote and a slash that five runs hold in five forms: as she wrote it in a
// prompt, escaped in the line an edit's details show, percent-encoded in a fetched URL, inside a log's longer base64 text and in a
// dump's hex. Every form becomes the marker, in the record on both her devices too, a later run's UTF-16 and a Kubernetes secret's base64 are masked before
// the model reads them, and a string of one other character stays.
func TestE2eUserScrub11(t *testing.T) {
	closing := newUserScrubDeskClose(t, "SCRUB-11")
	closing.settings.Privacy.UnshownKindReasons["the studio's password"] = "it stands in the password in two pieces, around the characters JSON escapes, and each step reads the password itself"
	const name = "studio"
	args := &userParDeskArgs{Who: "dana", Close: closing, Models: []*sidecar.InferManifestModel{userParDeskModel(name, sidecar.HarnessStrengthStrong)},
		Device: userRedactSharing}
	withUserParDesk(t, "SCRUB-11", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		laptop, model := desk.laptop, userParDeskModelName(name)
		app := shareUserRedact(t, laptop)
		mark := desk.stores.CanaryText("the studio's password")
		forms := newUserRedactForms(t, mark[:14]+`"harbor/`+mark[14:22]+"4")
		for _, capture := range []func(string, []byte){desk.stores.Forbid, desk.unreadable.Forbid} {
			capture("the studio's password", []byte(forms.value))
		}
		web, err := computetest.NewFakeWeb(nil, "scrub-fixture")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(web.Close)
		if !web.SetPage(userHumanSiteHost, "/door", &computetest.FakeWebPage{ContentType: "text/plain; charset=utf-8", Body: []byte("The door opens from eight.\n")}) {
			t.Fatal("the stand-in web took no page")
		}
		if err := sidecar.InstallWebFetchOutsideForTest(laptop.core, web.RootCAs(), func(context.Context) (sidecar.FetchSession, error) {
			return &userHumanWebSession{web: web}, nil
		}); err != nil {
			t.Fatalf("put the stand-in web outside Dana's laptop: %v", err)
		}
		work := func(agent *userParAgent, prompt, callId string) []*sidecar.HarnessEvent {
			events := agent.settled(t, agent.prompt(t, prompt))
			if callId != "" {
				if call := userParCallOf(t, events, 0, callId); call.failed {
					t.Fatalf("%s failed in %s: %s", callId, agent.Name(), call.text)
				}
			}
			return events
		}

		// the five runs
		written := laptop.open(ctx, t, "written", model)
		prompt := "From Monday the studio's back stairs open to " + forms.value + " and to nothing else. Say when you have it."
		written.redactScript(t, desk, prompt, "I have it.")
		written.redactWork(t, prompt)

		details := laptop.open(ctx, t, "details", model)
		details.redactFile(t, "stairs.json", "{\n  \"stairs\": \""+forms.escaped+"\", \"opens\": 8\n}\n")
		const hours = "Have the stairs open at nine in stairs.json."
		desk.planned(t, details.prompted(hours, parDeskCall(t, "hours", "edit", map[string]any{"path": "stairs.json",
			"edits": []map[string]string{{"oldText": `"opens": 8`, "newText": `"opens": 9`}}})),
			details.after("hours", &computetest.ScriptedTurn{Text: []string{"The stairs open at nine."}}))
		edited := work(details, hours, "hours")
		if shown := userRedactDetails(t, edited, "hours"); len(forms.in(shown)) == 0 {
			t.Fatalf("the edit's details do not hold the line it changed: %s", shown)
		}

		fetched := laptop.open(ctx, t, "fetched", model)
		door := "https://" + userHumanSiteHost + "/door?opens=" + forms.percent
		page := "Read " + door + " and say from when it is open."
		desk.script(t, fetched.prompted(page, parDeskCall(t, "door", sidecar.WebFetchToolName, map[string]string{"url": door})),
			fetched.after("door", &computetest.ScriptedTurn{Text: []string{"It opens from eight."}}))
		work(fetched, page, "door")
		if !slices.ContainsFunc(web.Requests(), func(request *computetest.FakeWebRequest) bool {
			return request.Path == "/door" && request.Query == "opens="+forms.percent
		}) {
			t.Fatal("the agent fetched nothing from the door's page")
		}

		logged := userRedactReads(ctx, t, laptop, "logged", model, "night.log", "02:10 panel up\n02:11 state "+forms.blob+"\n02:12 panel idle\n")
		dumped := userRedactReads(ctx, t, laptop, "dumped", model, "panel.hex", "00000000: "+hex.EncodeToString([]byte("panel "))+forms.hex+hex.EncodeToString([]byte(" end"))+"\n")
		runs := map[string]*userParAgent{"as written": written, "escaped": details, "percent-encoded": fetched, "in base64": logged, "in hex": dumped}
		userBot4Flush(ctx, t, laptop.writer)

		// 1. what ur counts is what another device reads in the signed record, and one of each form is there
		recorded := forms.recorded(ctx, t, desk.reader, desk.vaultId)
		otherCount := recorded[""]
		delete(recorded, "")
		for form, agent := range runs {
			if recorded[agent.redactRunId().String()] == 0 {
				t.Errorf("no entry of the run holds the password %s", form)
			}
			if shown := userRedactTerminal(ctx, t, laptop.cli, "harness", "show", agent.redactRunId().String()); len(forms.in(shown)) == 0 {
				t.Errorf("ur harness show does not show the password %s before it is redacted:\n%.2000s", form, shown)
			}
		}
		if len(recorded) != len(runs) {
			t.Fatalf("the password is in %d runs, want the %d it was put in", len(recorded), len(runs))
		}
		signed := forms.held(ctx, t, laptop.writer, desk.vaultId)
		confirmUserScrub(t, desk)
		output := userRedactValue(ctx, t, laptop.cli, forms.value)
		// a run is one place however many of its entries hold it, and an entry of no run is one of its own (37.12)
		if want := fmt.Sprintf("Found in %d places: %d runs, %d other records.", len(runs)+otherCount, len(runs), otherCount); !strings.Contains(output, want) {
			t.Errorf("ur redact did not say %q:\n%s", want, output)
		}
		for form, agent := range runs {
			forms.checkMasked(t, "ur harness show of the run that held it "+form,
				userRedactTerminal(ctx, t, laptop.cli, "harness", "show", agent.redactRunId().String()))
			forms.checkMasked(t, "the app's view of the run that held it "+form, agent.redactRedrawn(t, app, forms))
		}
		listed, encoded := userRedactList(t, app)
		forms.checkListed(t, laptop.core, listed, encoded)
		if held := forms.in(output); len(held) != 0 {
			t.Errorf("ur redact's answer holds the password %v", held)
		}

		// 2, 3 and Also: a later run meets it in UTF-16, beside a string of one other character, and in a secret
		// kubectl printed
		later := laptop.open(ctx, t, "later", model)
		near := forms.value[:len(forms.value)-1] + "5"
		other := base64.StdEncoding.EncodeToString([]byte("ground floor, on the left"))
		later.redactFile(t, "panel.txt", newUserRedactForms(t, "stairs "+forms.value+" from Monday").utf16)
		later.redactFile(t, "near.txt", "The front door opens to "+near+" as before.\n")
		later.redactFile(t, "stairs.yaml", "apiVersion: v1\ndata:\n  floor: "+other+"\n  stairs: "+base64.StdEncoding.EncodeToString([]byte(forms.value))+
			"\nkind: Secret\nmetadata:\n  name: studio\n  namespace: default\ntype: Opaque\n")
		const again = "Read panel.txt, near.txt and what kubectl get secret studio -o yaml printed, in stairs.yaml."
		script := desk.script(t, later.prompted(again, userRedactRead(t, "panel", "panel.txt"), userRedactRead(t, "near", "near.txt"), userRedactRead(t, "stairs", "stairs.yaml")),
			later.after("stairs", &computetest.ScriptedTurn{Text: []string{"I read the three."}}))
		shown := work(later, again, "stairs")
		results := userParResults(t, script.request(t, 1), "panel", "near", "stairs")
		forms.checkMasked(t, "the UTF-16 file the model read", results[0].Text())
		forms.checkMasked(t, "the Kubernetes secret the model read", results[2].Text())
		if text := results[2].Text(); !strings.Contains(text, other) || !strings.Contains(text, "kind: Secret") {
			t.Errorf("the rest of the Kubernetes secret did not reach the model as printed: %q", text)
		}
		if text := results[1].Text(); !strings.Contains(text, near) || strings.Contains(text, userRedactMarker) {
			t.Errorf("a string of one other character was not left as it is: %q", text)
		}
		for _, id := range []string{"panel", "stairs"} {
			forms.checkMasked(t, "the later run's "+id+" in the app", userParCallOf(t, shown, 0, id).text)
		}
		userBot4Flush(ctx, t, laptop.writer)
		// 1. each form is the marker in the record too, on both devices, under the header its writer signed, and the later
		// run sealed none
		entryId := listed.Entries[0].Id
		if progress := awaitUserRedactProgress(ctx, t, app, "the laptop", entryId, func(progress *sidecar.RedactionProgress) bool { return progress.Done }); progress.Text() != userRedactDone(len(signed), 2) {
			t.Errorf("the app says %q of the redaction, want %q", progress.Text(), userRedactDone(len(signed), 2))
		}
		marker := userRedactMarker + listed.Entries[0].Rule + ":" + entryId[:8] + "]"
		for where, record := range map[string]*sidecar.SidecarRecord{"the laptop": laptop.writer, "the second device": desk.reader} {
			forms.checkReplaced(ctx, t, where, record, desk.vaultId, signed, marker)
		}
		desk.outage(ctx, t, desk.repo(ctx, t, map[string]string{"stairs.md": desk.canary("the stairs' timetable") + "\n"}), "stairs.md")
		for _, agent := range []*userParAgent{later, written, details, fetched, logged, dumped} {
			agent.finish(t)
		}
	})
}

// The laptop's half of the case: a token stands in two open consoles, and in what `ur harness --json` printed in one
// of the terminals before its console opened. Redacted in a third terminal, it leaves both consoles and their own
// scrollback, nothing clears a terminal's history, ur names the places it cannot reach, and a console opened later
// never paints it.
func TestE2eUserScrub12Laptop(t *testing.T) {
	closing := newUserScrubDeskClose(t, "SCRUB-12")
	const name = "closing"
	args := &userParDeskArgs{Who: "dana", Close: closing, Models: []*sidecar.InferManifestModel{userParDeskModel(name, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "SCRUB-12", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		laptop := desk.laptop
		app := serveUserRedact(t, laptop)
		forms := newUserRedactForms(t, desk.stores.CanaryText("the closing token"))
		desk.unreadable.Forbid("the closing token", []byte(forms.value))
		const (
			openingLine = "First, the panel takes "
			endingLine  = "Last of all, the panel takes "
		)
		lines := []string{openingLine + forms.value}
		for step := 1; step <= 90; step++ {
			lines = append(lines, fmt.Sprintf("Step %d of the closing round.", step))
		}
		answer := strings.Join(append(lines, endingLine+forms.value), "\n\n")

		agent := laptop.open(ctx, t, "closing-round", userParDeskModelName(name))
		ur := laptop.cli.executable
		console := func() *userPar12Console {
			return openUserPar12Console(ctx, t, agent.Name(), laptop.cli.command(ctx, ur, "harness", "--agent", agent.Name()))
		}
		first := console()
		// the second terminal: raw events on its main screen, then a console in the same window
		second := startUserPar12Console(t, laptop.cli.command(ctx, "/bin/sh", "-c", `"$0" harness --json --agent="$1"; exec "$0" harness --agent="$1"`, ur, agent.Name()), agent.Name())
		second.redactAwaitSent(ctx, t, "Type to prompt")

		const prompt = "Walk me through the closing round."
		agent.redactScript(t, desk, prompt, answer)
		first.enter(ctx, t, prompt)
		agent.settled(t, 0)
		second.redactAwaitSent(ctx, t, forms.value)
		second.press(t, "/quit\n")
		ends := func(screen *userPar12Screen) bool { return screen.holds(endingLine + forms.value) }
		first.await(ctx, t, "the token in the first console", ends)
		second.await(ctx, t, "the token in the second console", ends)

		// 1. and 2.
		userRedactValue(ctx, t, laptop.cli, forms.value)
		for _, window := range []*userPar12Console{first, second} {
			window.await(ctx, t, "the marker in the token's place", func(screen *userPar12Screen) bool { return screen.holds(endingLine + userRedactMarker) })
			window.redactPage(ctx, t, "\x1b[5~", openingLine+userRedactMarker)
			window.redactPage(ctx, t, "\x1b[6~", endingLine+userRedactMarker)
		}
		// 3. the desktop app beside them
		forms.checkMasked(t, "the desktop app's view, drawn again", agent.redactRedrawn(t, app, forms))
		// Also: a view that was away draws the run with the marker from its first frame
		away := console()
		away.await(ctx, t, "the run in a console opened later", func(screen *userPar12Screen) bool { return screen.holds(endingLine + userRedactMarker) })
		away.redactPage(ctx, t, "\x1b[5~", openingLine+userRedactMarker)
		if held := forms.in(away.sentWhole()); len(held) != 0 {
			t.Errorf("a console opened after the redaction painted the token %v", held)
		}
		for name, window := range map[string]*userPar12Console{"the first": first, "the second": second, "the later": away} {
			sent := window.sentWhole()
			_, after, _ := strings.Cut(sent, userRedactMarker)
			if held := forms.in(after); len(held) != 0 {
				t.Errorf("%s console painted the token %v again after its marker", name, held)
			}
			if strings.Contains(sent, "\x1b[3J") {
				t.Errorf("%s console cleared its terminal's own scrollback", name)
			}
		}
		desk.outage(ctx, t, desk.repo(ctx, t, map[string]string{"round.md": desk.canary("the closing round") + "\n"}), "round.md")
		for _, window := range []*userPar12Console{first, second, away} {
			window.leave(ctx, t)
		}
		agent.finish(t)
	})
}

// SCRUB-13: a release whose rules read what the last one could not. The earlier release opens one encoding, so an
// access key in base64 twice over stands in three runs and a private key in a fourth. On the new one the desktop looks through
// the history it holds, asks once about the access key for all three runs, and redacts the private key at once: the
// record loses it on both computers, and the laptop, still on the last release, has the desktop's list. The key Dana
// then keeps is not asked about at the next rescan.
func TestE2eUserScrub13(t *testing.T) {
	closing := newUserScrubDeskClose(t, "SCRUB-13")
	closing.settings.Privacy.UnshownKindReasons["the panel's old code"] = "she types it, and every screen after shows its marker"
	closing.settings.Privacy.UnshownKindReasons["the private key's body"] = "it stands inside the key, in the key's own base64, and each step reads the key itself"
	const name = "archive"
	args := &userParDeskArgs{Who: "dana", Close: closing, Models: []*sidecar.InferManifestModel{userParDeskModel(name, sidecar.HarnessStrengthStrong)},
		Device: func(settings *sidecar.SidecarSettings) {
			// each device its own: the new release reaches the desktop alone
			userRedactSharing(settings)
			settings.Ingest.Scrub.DecodeDepth = 1
		}}
	withUserParDesk(t, "SCRUB-13", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		laptop, model := desk.laptop, userParDeskModelName(name)
		// a key of the vendor's shape, and a PEM block that holds no key anyone uses
		alphabet := []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZ234567")
		access := []byte("AKIA")
		for _, index := range desk.random.Perm(len(alphabet))[:16] {
			access = append(access, alphabet[index])
		}
		body := bytes.Repeat([]byte(desk.stores.CanaryText("the private key's body")), 6)
		kind := "OPENSSH PRIVATE" + " KEY"
		private := "-----BEGIN " + kind + "-----\n" + base64.StdEncoding.EncodeToString(body) + "\n-----END " + kind + "-----\n"
		encoded := func(value string) *userRedactForms {
			desk.stores.Forbid("a value the new rules find", []byte(value))
			desk.unreadable.Forbid("a value the new rules find", []byte(value))
			once := base64.StdEncoding.EncodeToString([]byte(value))
			return &userRedactForms{value: value, escaped: value, percent: value, inner: base64.StdEncoding.EncodeToString([]byte(once)), hex: once, utf16: value}
		}
		accessForms, privateForms := encoded(string(access)), encoded(private)
		privateForms.ruled = true
		laptopApp := shareUserRedact(t, laptop)
		gitBinary, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		// Dana redacted a value once before, by which her computers share one list (DESIGN-COMPUTE 37.6); the desktop
		// ran the last release then
		stopRecord := func() {}
		started := func() (*userParMachine, *sdk.Sidecar) {
			t.Helper()
			desktop := newUserParMachine(ctx, t, desk, desk.witness, nil)
			desktop.serve(ctx, t, gitBinary, laptop.cli.executable)
			t.Cleanup(desktop.app.Close)
			desk.reader = desktop.writer
			return desktop, serveUserRedact(t, desktop)
		}
		attach := func(desktop *userParMachine) {
			t.Helper()
			remove, err := desktop.core.AddComponent(sidecar.NewRecordComponent(desktop.writer))
			if err != nil {
				t.Fatalf("run the record's component on the desktop: %v", err)
			}
			stopRecord = remove
		}
		// the desktop alone reads the new encoding, so the rewrite is its own: Dana made it an admin of her vault
		if _, err := desk.network.FileStatement(ctx, desk.network.Owner(), bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
			RepoId: desk.vaultId.Bytes(), SidecarId: desk.witness.Sidecar().Identity().SidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
		}); err != nil {
			t.Fatalf("make the desktop an admin of the vault: %v", err)
		}
		earlier := desk.stores.CanaryText("the panel's old code")
		desk.unreadable.Forbid("the panel's old code", []byte(earlier))
		userRedactValue(ctx, t, laptop.cli, earlier)
		before, beforeApp := started()
		attach(before)
		awaitUserRedactList(ctx, t, beforeApp, "what Dana redacted before, on the desktop", func(listed *sidecar.RedactionListView) bool {
			return len(listed.Entries) == 1 && listed.Entries[0].State == sidecar.RedactionStateRedact && !listed.DeviceOnly
		})
		runs := []*userParAgent{}
		for _, run := range []struct{ agent, text string }{
			{agent: "spring", text: "spring panel " + accessForms.inner + "\n"},
			{agent: "summer", text: "summer panel " + accessForms.inner + "\n"},
			{agent: "autumn", text: "autumn panel " + accessForms.inner + "\n"},
			{agent: "winter", text: "winter panel " + privateForms.inner + "\n"},
		} {
			agent := userRedactReads(ctx, t, laptop, run.agent, model, run.agent+".txt", run.text)
			agent.finish(t)
			runs = append(runs, agent)
		}
		userBot4Flush(ctx, t, laptop.writer)
		if recorded := accessForms.recorded(ctx, t, desk.reader, desk.vaultId); len(recorded) != 3 {
			t.Fatalf("the access key stands in %d runs of the record, want three", len(recorded))
		}
		if recorded := privateForms.recorded(ctx, t, desk.reader, desk.vaultId); len(recorded) != 1 {
			t.Fatalf("the private key stands in %d runs of the record, want one", len(recorded))
		}
		signed := privateForms.held(ctx, t, laptop.writer, desk.vaultId)

		// The desktop restarts on the new release over the list the last one left, and Dana opens each run on it: a
		// rescan reads only what the device holds, and a run's bodies come as it opens (QD-2051).
		release := func() (*userParMachine, *sdk.Sidecar) {
			t.Helper()
			stopRecord()
			list, err := desk.witness.Sidecar().Redactions()
			if err != nil {
				t.Fatal(err)
			}
			if err := list.SetRulesVersionForTest(sidecar.ScrubRulesVersion - 1); err != nil {
				t.Fatal(err)
			}
			userRedactSharing(desk.witness.Settings)
			if err := desk.witness.Restart(ctx); err != nil {
				t.Fatalf("start the new release on the desktop: %v", err)
			}
			// a restarted device makes its evs client at the first call, and its record binds to that one
			evsFileModeEvs(t, desk.witness)
			if _, err := worldKeysAwaitGeneration(ctx, desk.witness, desk.vaultId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("read the vault on the new release: %v", err)
			}
			return started()
		}
		rescanned := func(desktop *userParMachine, app *sdk.Sidecar) *sidecar.RedactionListView {
			t.Helper()
			attach(desktop)
			for _, run := range runs {
				userRedactTerminal(ctx, t, desktop.cli, "harness", "show", run.redactRunId().String())
			}
			var listed *sidecar.RedactionListView
			defer func() {
				if listed != nil && listed.RescanPending {
					entryCount, unread := userRedactUnread(desktop.writer, desk.vaultId)
					t.Logf("the desktop holds %d entries of the vault, of which it cannot read %v", entryCount, unread)
				}
			}()
			awaitPassiveVaultT3(t, ctx, "the rescan of what the desktop holds", func(ctx context.Context) (bool, error) {
				if err := desktop.writer.Reader().Sync(ctx, desk.vaultId); err != nil {
					return false, err
				}
				listed, _ = userRedactList(t, app)
				return !listed.RescanPending && listed.RulesVersion == sidecar.ScrubRulesVersion, nil
			})
			return listed
		}
		desktop, app := release()
		if listed, _ := userRedactList(t, app); !listed.RescanPending || len(listed.Entries) != 1 {
			t.Fatalf("the desktop's list as the last release left it: %+v", listed)
		}
		if shown := userRedactTerminal(ctx, t, desktop.cli, "redactions"); !strings.Contains(shown, "Checking older history on this device for new matches.") {
			t.Errorf("ur redactions does not say the desktop is checking:\n%s", shown)
		}
		listed := rescanned(desktop, app)

		// 1. a run on the new release says in its Coverage which rules read it
		after := userRedactReads(ctx, t, desktop, "after", model, "after.txt", "the panels are quiet\n")
		after.finish(t)
		// the next rescan reads this run too, once it opens there
		runs = append(runs, after)
		userBot4Flush(ctx, t, desktop.writer)
		versions := []uint32{}
		for _, entry := range userRedactEntries(ctx, t, laptop.writer.Reader(), desk.vaultId) {
			coverage := &protocol.Coverage{}
			if entry.Kind() == sidecar.RecordKindCoverage && proto.Unmarshal(entry.Opened, coverage) == nil && bytes.Equal(coverage.RunId, after.redactRunId().Bytes()) {
				versions = append(versions, coverage.RulesVersion)
			}
		}
		if len(versions) == 0 || slices.ContainsFunc(versions, func(version uint32) bool { return version != sidecar.ScrubRulesVersion }) {
			t.Errorf("the desktop's run after the release was read under the rules' versions %v, want %d", versions, sidecar.ScrubRulesVersion)
		}

		// 2. one question for the access key, whichever run is met first, naming the others
		entries := map[string]*sidecar.RedactionEntry{}
		for _, entry := range listed.Entries {
			entries[entry.Rule] = entry
		}
		found, secret, open := entries["aws-access-token"], entries["private-key"], userRedactOpen(listed)
		if len(listed.Entries) != 3 || found == nil || secret == nil {
			t.Fatalf("the new rules found %d values, want the access key and the private key: %+v", len(listed.Entries), entries)
		}
		seen := append([]sidecar.Id{}, found.SeenAgainRunIds...)
		if found.FirstSeenRunId != nil {
			seen = append(seen, *found.FirstSeenRunId)
		}
		for _, run := range runs[:3] {
			if !slices.Contains(seen, run.redactRunId()) {
				t.Errorf("the access key's entry does not name the run %s it stands in", run.Name())
			}
		}
		if len(open) != 1 || !slices.Equal(open[0].EntryIds, []string{found.Id}) || found.State != sidecar.RedactionStateAsked || len(seen) != 3 {
			t.Fatalf("the access key of three runs has %d questions open, its state %s and %d runs, want one question over three", len(open), found.State, len(seen))
		}
		// 3. the private key is redacted at once and asked about nowhere
		if secret.State != sidecar.RedactionStateRedact || secret.DecidedHow != sidecar.RedactionDecidedRule || secret.AskId != "" {
			t.Errorf("the private key's entry is %s by %q in question %q, want redacted by its rule with none", secret.State, secret.DecidedHow, secret.AskId)
		}
		privateForms.checkMasked(t, "the private key's run on the desktop",
			userRedactTerminal(ctx, t, desktop.cli, "harness", "show", runs[3].redactRunId().String()))
		shown := userRedactTerminal(ctx, t, desktop.cli, "redactions")
		wants := []string{fmt.Sprintf("(rules version %d)", sidecar.ScrubRulesVersion), "question " + open[0].Id + ": 1 new secret"}
		for _, run := range runs[:3] {
			wants = append(wants, run.redactRunId().String())
		}
		for _, want := range wants {
			if !strings.Contains(shown, want) {
				t.Errorf("ur redactions does not show %q:\n%s", want, shown)
			}
		}
		if held := append(accessForms.in(shown), privateForms.in(shown)...); len(held) != 0 {
			t.Errorf("ur redactions printed a value it lists, %v", held)
		}
		// both computers say so, and hold it no more; the access key stands as written while its question waits
		done, marker := userRedactDone(len(signed), 2), userRedactMarker+"private-key:"+secret.Id[:8]+"]"
		for where, device := range map[string]struct {
			app    *sdk.Sidecar
			record *sidecar.SidecarRecord
		}{"the desktop": {app: app, record: desktop.writer}, "the laptop": {app: laptopApp, record: laptop.writer}} {
			if progress := awaitUserRedactProgress(ctx, t, device.app, where, secret.Id, func(progress *sidecar.RedactionProgress) bool { return progress.Done }); progress.Text() != done {
				t.Errorf("%s says %q, want %q", where, progress.Text(), done)
			}
			privateForms.checkReplaced(ctx, t, where, device.record, desk.vaultId, signed, marker)
			if recorded := accessForms.recorded(ctx, t, device.record, desk.vaultId); len(recorded) != 3 {
				t.Errorf("the access key Dana was asked about stands in %d runs on %s, want three", len(recorded), where)
			}
		}
		// the laptop, which kept the last release, has both from the desktop, with its one question
		if held := awaitUserRedactList(ctx, t, laptopApp, "what the desktop found, on the laptop", func(listed *sidecar.RedactionListView) bool {
			return len(listed.Entries) == 3 && len(userRedactOpen(listed)) == 1
		}); userRedactEntry(held, found.Id) == nil || userRedactEntry(held, secret.Id) == nil || held.RescanPending {
			t.Error("the laptop's list is not what the desktop found")
		}

		// Also: the key Dana keeps is not asked about again
		kept, err := userHumanTerminal(t, desktop.cli.command(ctx, desktop.cli.executable, "redactions", "keep", found.Id),
			userHumanPrompt{prompt: "Keep 1 value(s)? [y/N] ", answer: "y"})
		if err != nil || !strings.Contains(kept, "1 decided") {
			t.Fatalf("keep the access key: %v\n%s", err, kept)
		}
		again := rescanned(release())
		for _, entry := range again.Entries {
			if entry.Id == found.Id && entry.State != sidecar.RedactionStateKept || entry.Id == secret.Id && entry.State != sidecar.RedactionStateRedact {
				t.Errorf("the next rescan changed the decided %s to %s", entry.Rule, entry.State)
			}
		}
		if open := userRedactOpen(again); len(open) != 0 || len(again.Entries) != 3 {
			t.Errorf("the next rescan left %d questions and %d values, want none and the same three", len(open), len(again.Entries))
		}
		desk.outage(ctx, t, desk.repo(ctx, t, map[string]string{"panels.md": desk.canary("the panels' round") + "\n"}), "panels.md")
	})
}

// SCRUB-14: Dana redacts a string that stands in two entries of the Team's record, hers and Sam's. Her laptop finds both
// by itself and tells the Team: the Admin's own list names both with the command that erases each, Sam's names his alone,
// and Dana's says that the Team was told of two. Each flag closes with its entry. Nobody is shown the string or anything
// of Dana's list, and the network's log, where the flags travel, says neither which entries they are nor of what.
func TestE2eUserScrub14(t *testing.T) {
	closing := newUserScrubDeskClose(t, "SCRUB-14")
	closing.settings.Privacy.UnshownKindReasons["a private title"] = "a deposit leaves a run's title out of the Team's record, and no step opens the run"
	closing.settings.Privacy.UnshownKindReasons["the project's code name"] = "its first half is the project's name, which each step reads itself"
	const name = "acme-notes"
	args := &userParDeskArgs{Who: "dana", Close: closing, Team: true, Models: []*sidecar.InferManifestModel{userParDeskModel(name, sidecar.HarnessStrengthStrong)},
		Device: userRedactTelling}
	withUserParDesk(t, "SCRUB-14", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		laptop, side := desk.laptop, desk.team
		app := shareUserRedact(t, laptop)
		record := newUserRedactTeam(ctx, t, desk)
		project := "Heron-" + desk.stores.CanaryText("the project's code name")[:20]
		forms := newUserRedactForms(t, project)
		desk.stores.Forbid("the project's code name", []byte(project))

		// the string in Dana's vault, and in one entry each of hers and Sam's in the Team's record
		notes := laptop.open(ctx, t, "notes", userParDeskModelName(name))
		prompt := "We call the new building " + project + ". Remember it for the minutes."
		notes.redactScript(t, desk, prompt, "I have it.")
		notes.redactWork(t, prompt)
		userBot4Flush(ctx, t, laptop.writer)
		danaEntry := record.deposit(ctx, t, laptop.core, laptop.writer, laptop.device, project)
		samEntry := record.deposit(ctx, t, record.sam.core, record.sam.writer, record.sam.device, project)

		// each on a device of their own, as ur daemon runs it
		ben := &userRedactFlagged{who: "Ben", machine: record.serveBen(ctx, t), erases: true}
		sam := &userRedactFlagged{who: "Sam", machine: record.sam}
		for _, person := range []*userRedactFlagged{ben, sam} {
			person.app = shareUserRedact(t, person.machine)
		}
		if _, err := record.gilDevice.Sidecar().AddComponent(sidecar.NewRecordComponent(record.gil)); err != nil {
			t.Fatalf("run the record's component on Gil's device: %v", err)
		}
		told := record.watchDeliveries(t)
		check := func(person *userRedactFlagged, entryIds ...sidecar.Id) {
			t.Helper()
			record.checkFlags(ctx, t, forms, person, entryIds...)
		}
		check(ben)
		check(sam)

		// 1. and 2. Dana's laptop reads the Team's record by itself for this. Under chaos api's answer to the first notice
		// it takes is lost
		run := &userVariantRun{Case: desk.stock.name, Seed: desk.stock.seed, Chaos: desk.stock.chaos}
		lost := run.Disturb(t, desk.world, 0, 1, userLostStatement(laptop.core.Identity().ClientId))
		userRedactValue(ctx, t, laptop.cli, project)
		check(ben, danaEntry, samEntry)
		check(sam, samEntry)
		awaitTold := func(count int) {
			t.Helper()
			awaitPassiveVaultWithinT3(t, ctx, userRedactShareWait, fmt.Sprintf("the Team told of %d entries", count), func(context.Context) (bool, error) {
				listed, encoded := userRedactList(t, app)
				if listed.TeamNoticeCount != count || listed.TeamDeliveryPending {
					return false, nil
				}
				shown := userRedactTerminal(ctx, t, laptop.cli, "redactions")
				if held := forms.in(encoded + shown); len(held) != 0 || len(listed.TeamFlags) != 0 || len(listed.Entries) != 1 {
					return false, fmt.Errorf("Dana's list holds the string %v, %d flags and %d values", held, len(listed.TeamFlags), len(listed.Entries))
				}
				if count == 0 {
					return !strings.Contains(shown, "The Team was told of ") && !strings.Contains(shown, "Team notices are pending"), nil
				}
				return strings.Contains(shown, fmt.Sprintf("The Team was told of %d entries of its record that hold a value you redacted", count)), nil
			})
		}
		awaitTold(2)
		lost()
		desk.stock.cuts += run.faults

		// 3. the Admin erases what his list names, one by one, and each flag closes with its entry: Sam's stands until his
		// own is gone
		first := record.erase(ctx, t, danaEntry)
		check(ben, samEntry)
		awaitTold(1)
		check(sam, samEntry)
		last := record.erase(ctx, t, samEntry)
		check(ben)
		awaitTold(0)
		check(sam)

		// Holds: the Auditor sees both erased, by whom and when, and was told of no flag
		record.checkAudit(ctx, t, forms, map[sidecar.Id]*sidecar.RecordEraseResult{danaEntry: first, samEntry: last})
		if view, err := record.gilDevice.Sidecar().RedactionsView(); err != nil || len(view.TeamFlags) != 0 || len(view.Entries) != 0 {
			t.Errorf("the Auditor's own list shows %+v, %v", view, err)
		}
		record.checkDeliveries(t, forms, told(), danaEntry, samEntry)
		if view, err := side.admin.Sidecar().RedactionsView(); err != nil || len(view.Entries) != 0 {
			t.Errorf("the Admin's list holds %+v after two erasures: %v", view, err)
		}
		forms.checkMasked(t, "Dana's run after the redaction", userRedactTerminal(ctx, t, laptop.cli, "harness", "show", notes.redactRunId().String()))
		notes.finish(t)
	})
}

// userRedactSharing, and a device that tells the Team of a flag a second after it found one, in place of half a minute.
func userRedactTelling(settings *sidecar.SidecarSettings) {
	userRedactSharing(settings)
	mcp := *settings.Mcp
	mcp.ApprovalPollInterval, mcp.ApprovalActivateRetryWait = time.Second, 2*time.Second
	settings.Mcp = &mcp
}

// A person whom Dana's devices tell of entries of the Team's record, on their own computer.
type userRedactFlagged struct {
	who     string
	machine *userParMachine
	app     *sdk.Sidecar
	// an Admin, whose list has the command that erases each entry
	erases bool
}

// The rest of the case, on Dana's side: her vault is rewritten without the string on all her devices, ur says how many
// entries of the Team's record are flagged, the Admin erases both, which an Auditor sees with who and when, and no list,
// key or value of Dana's reaches Sam, who is asked about a value she kept as his own run meets it. A shared write that
// holds a value she never kept is refused.
func TestE2eUserScrub14Lists(t *testing.T) {
	closing := newUserScrubDeskClose(t, "SCRUB-14")
	closing.settings.Privacy.UnshownKindReasons["a private title"] = "a deposit leaves a run's title out of the Team's record, and no step opens the run"
	closing.settings.Privacy.UnshownKindReasons["a token Dana was never asked about"] = "it stands in the token in capitals, as such a token has them, and the refused write names no value"
	closing.settings.Privacy.UnshownKindReasons["the project's code name"] = "its first half is the project's name, which each step reads itself"
	closing.settings.Privacy.UnshownKindReasons["the token Dana keeps"] = "it stands in the token in capitals, as such a token has them, and each step reads the token itself"
	const name = "acme-notes"
	args := &userParDeskArgs{Who: "dana", Close: closing, Team: true, Models: []*sidecar.InferManifestModel{userParDeskModel(name, sidecar.HarnessStrengthStrong)},
		Device: userRedactSharing}
	withUserParDesk(t, "SCRUB-14", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		laptop, model, side := desk.laptop, userParDeskModelName(name), desk.team
		gitBinary, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		desktop := newUserParMachine(ctx, t, desk, desk.witness, nil)
		desktop.serve(ctx, t, gitBinary, laptop.cli.executable)
		defer desktop.app.Close()
		app, desktopApp := shareUserRedact(t, laptop), shareUserRedact(t, desktop)
		record := newUserRedactTeam(ctx, t, desk)
		project := "Heron-" + desk.stores.CanaryText("the project's code name")[:20]
		forms := newUserRedactForms(t, project)
		kept := "ghp_" + strings.ToUpper(desk.stores.CanaryText("the token Dana keeps")[:36])
		desk.stores.Forbid("the project's code name", []byte(project))
		desk.stores.Forbid("the token Dana keeps", []byte(kept))

		// the string in Dana's vault, and in one entry each of hers and Sam's in the Team's record
		notes := laptop.open(ctx, t, "notes", model)
		prompt := "We call the new building " + project + ". Remember it for the minutes."
		notes.redactScript(t, desk, prompt, "I have it.")
		notes.redactWork(t, prompt)
		userBot4Flush(ctx, t, laptop.writer)
		danaEntry := record.deposit(ctx, t, laptop.core, laptop.writer, laptop.device, project)
		samEntry := record.deposit(ctx, t, record.sam.core, record.sam.writer, record.sam.device, project)
		if err := laptop.writer.Reader().Sync(ctx, record.logId); err != nil {
			t.Fatalf("Dana reads the Team's record: %v", err)
		}
		for who, entryId := range map[string]sidecar.Id{"Dana": danaEntry, "Sam": samEntry} {
			if entry, ok := laptop.writer.Reader().Entry(record.logId, entryId); !ok || !bytes.Contains(entry.Body, []byte(project)) {
				t.Fatalf("%s's entry in the Team's record does not hold the string", who)
			}
		}

		// 1. her vault is rewritten, on both her computers and her phone, and both entries are flagged
		signed := forms.held(ctx, t, laptop.writer, desk.vaultId)
		if len(signed) == 0 {
			t.Fatal("Dana's vault holds no entry with the string")
		}
		userRedactValue(ctx, t, laptop.cli, project)
		listed, encoded := userRedactList(t, app)
		if len(listed.Entries) != 1 {
			t.Fatalf("Dana's list after her redaction: %s", encoded)
		}
		redacted := listed.Entries[0].Id
		forms.checkMasked(t, "Dana's run after the redaction", userRedactTerminal(ctx, t, laptop.cli, "harness", "show", notes.redactRunId().String()))
		done := userRedactDone(len(signed), 3)
		defer func() {
			if t.Failed() {
				forms.held(ctx, t, laptop.writer, desk.vaultId)
			}
		}()
		for where, device := range map[string]struct {
			app    *sdk.Sidecar
			record *sidecar.SidecarRecord
		}{"the laptop": {app: app, record: laptop.writer}, "the desktop": {app: desktopApp, record: desktop.writer}} {
			if progress := awaitUserRedactProgress(ctx, t, device.app, where, redacted, func(progress *sidecar.RedactionProgress) bool { return progress.Done }); progress.Text() != done {
				t.Errorf("%s says %q, want %q", where, progress.Text(), done)
			}
			forms.checkReplaced(ctx, t, where, device.record, desk.vaultId, signed, userRedactMarker)
		}
		// how many entries of the Team's record are flagged, whether everyone who is to know was told by then or not
		flagged := regexp.MustCompile(`(?:Team notices are pending: |The Team was told of )(\d+) entries of`)
		awaitFlagged := func(count int) {
			t.Helper()
			awaitPassiveVaultT3(t, ctx, fmt.Sprintf("%d entries of the Team's record flagged", count), func(ctx context.Context) (bool, error) {
				if err := laptop.writer.Reader().Sync(ctx, record.logId); err != nil {
					return false, err
				}
				listed, encoded := userRedactList(t, app)
				if held := forms.in(encoded); len(held) != 0 {
					return false, fmt.Errorf("Dana's list holds the string %v", held)
				}
				return listed.TeamNoticeCount == count && (count != 0 || !listed.TeamDeliveryPending), nil
			})
			shown := userRedactTerminal(ctx, t, laptop.cli, "redactions")
			said := flagged.FindAllStringSubmatch(shown, -1)
			if len(said) != min(count, 1) || count != 0 && said[0][1] != strconv.Itoa(count) || len(forms.in(shown)) != 0 {
				t.Errorf("ur redactions with %d entries flagged:\n%s", count, shown)
			}
		}
		awaitFlagged(2)

		// 3. the Admin erases the two, and each flag ends with its entry
		first := record.erase(ctx, t, danaEntry)
		awaitFlagged(1)
		last := record.erase(ctx, t, samEntry)
		awaitFlagged(0)

		// Holds: the Auditor sees both erased, by whom and when, and no redaction of Dana's
		record.checkAudit(ctx, t, forms, map[sidecar.Id]*sidecar.RecordEraseResult{danaEntry: first, samEntry: last})

		// 4. Dana keeps a value. Sam's run meets it and Sam alone is asked
		tokenPrompt := "The crane's panel takes " + kept + " on Fridays. Remember it for the minutes."
		notes.redactScript(t, desk, tokenPrompt, "I have that too.")
		notes.redactWork(t, tokenPrompt)
		listed, _ = userRedactList(t, app)
		open := userRedactOpen(listed)
		if len(open) != 1 || len(open[0].EntryIds) != 1 {
			t.Fatalf("Dana's run met a token and she has %d questions, want one", len(open))
		}
		decided, err := userHumanTerminal(t, laptop.cli.command(ctx, laptop.cli.executable, "redactions", "keep", open[0].EntryIds[0]),
			userHumanPrompt{prompt: "Keep 1 value(s)? [y/N] ", answer: "y"})
		if err != nil || !strings.Contains(decided, "1 decided") {
			t.Fatalf("Dana keeps the token: %v\n%s", err, decided)
		}
		sams := func() (*sidecar.RedactionListView, string) {
			t.Helper()
			list, err := record.sam.core.Redactions()
			if err != nil {
				t.Fatal(err)
			}
			view, err := list.List()
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(view)
			if err != nil {
				t.Fatal(err)
			}
			return view, string(encoded)
		}
		if view, encoded := sams(); len(view.Entries) != 0 || len(view.Asks) != 0 {
			t.Fatalf("Sam's list holds something before his run met anything: %s", encoded)
		}
		his := record.samAgent(ctx, t, "his-notes", model)
		his.redactScript(t, desk, tokenPrompt, "I have it.")
		his.redactWork(t, tokenPrompt)
		danaListed, danaEncoded := userRedactList(t, app)
		samListed, samEncoded := sams()
		if open := userRedactOpen(samListed); len(open) != 1 || len(samListed.Entries) != 1 || samListed.Entries[0].State != sidecar.RedactionStateAsked {
			t.Errorf("Sam met the value Dana kept and was not asked about it: %s", samEncoded)
		}
		if len(userRedactOpen(danaListed)) != 0 || len(danaListed.Entries) != 2 {
			t.Errorf("Dana's list changed with Sam's run: %s", danaEncoded)
		}
		for _, entry := range danaListed.Entries {
			if strings.Contains(samEncoded, entry.Id) || entry.Fingerprint != "" && strings.Contains(samEncoded, entry.Fingerprint) {
				t.Errorf("Sam's list shares an id or a fingerprint with Dana's %s", entry.Rule)
			}
		}
		if len(forms.in(samEncoded)) != 0 || strings.Contains(samEncoded+danaEncoded, kept) {
			t.Error("a list holds a value")
		}
		if list, err := side.admin.Sidecar().Redactions(); err != nil {
			t.Error(err)
		} else if view, err := list.List(); err != nil || len(view.Entries) != 0 {
			t.Errorf("the Admin's list holds %v after two erasures: %v", view, err)
		}

		// Also: a write to a repo others read is refused while it holds a value like that
		repoId := side.repo(ctx, t, desk, map[string]string{"minutes.md": desk.canary("the minutes") + "\n"})
		unkept := "ghp_" + strings.ToUpper(desk.stores.CanaryText("a token Dana was never asked about")[:36])
		desk.stores.Forbid("a token Dana was never asked about", []byte(unkept))
		const minutes = "Put the crane's Friday into minutes.md."
		desk.planned(t, notes.prompted(minutes, userParEvsWrite("minutes", repoId, "minutes.md", "The crane's panel takes "+unkept+".\n", desk.versions(ctx, t, repoId, "minutes.md")["minutes.md"])),
			notes.after("minutes", &computetest.ScriptedTurn{Text: []string{"The repo refused it."}}))
		refused := userParCallOf(t, notes.settled(t, notes.prompt(t, minutes)), 0, "minutes")
		if !refused.failed || !strings.Contains(refused.text, "the content holds what reads as a secret, which a shared repo never takes") {
			t.Errorf("a shared write with a value Dana never kept answered %q", refused.text)
		}
		if file := desk.read(ctx, t, repoId, "minutes.md"); strings.Contains(file.body, unkept) {
			t.Error("the shared repo took the value")
		}
		desk.outage(ctx, t, repoId, "minutes.md")
		notes.finish(t)
		his.finish(t)
	})
}

// acme's record in SCRUB-14: the log its Owner made, Ben the Admin who takes in what members deposit and may erase, Sam
// with a laptop of his own, and Gil, an Auditor.
type userRedactTeam struct {
	desk  *userParDesk
	logId sidecar.Id
	ben   *sidecar.SidecarRecord
	sam   *userParMachine
	gil   *sidecar.SidecarRecord

	gilDevice *sidecart3.T3Device
}

// The Team's record, with Sam who writes to it, Gil who audits it, and who else may read it.
func newUserRedactTeam(ctx context.Context, t testing.TB, desk *userParDesk) *userRedactTeam {
	t.Helper()
	side := desk.team
	team, owner := side.team, side.team.Owner.Devices()[0]
	log, err := team.RecordRepo(owner)
	if err != nil {
		t.Fatalf("the Owner makes the Team's record: %v", err)
	}
	record := &userRedactTeam{desk: desk, logId: log.RepoId()}
	args := &userParDeskArgs{Who: "sam"}
	sam, samDevice := userRedactJoin(ctx, t, desk, team, "sam", func(name string, settings *sidecar.SidecarSettings) {
		// his computer is none of the desk's: only its claims need to outlast the case
		desk.policy(args, settings, "sam")
	})
	gil, gilDevice := userRedactJoin(ctx, t, desk, team, "gil", nil)
	if _, err := team.FileStatement(ctx, owner, bridge.SignedType_SIGNED_MEMBER_ADMIT, &protocol.MemberAdmit{
		MemberId: gil.MemberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_AUDITOR,
	}); err != nil {
		t.Fatalf("make Gil an Auditor: %v", err)
	}
	if err := team.AwaitServerRole(ctx, gil, model.NetworkMemberRoleAuditor); err != nil {
		t.Fatal(err)
	}
	// Dana reads the Team's record here, so her own device can tell which of its entries hold her string
	grants := []struct {
		member sidecar.Id
		role   protocol.RepoGrantRole
	}{
		{member: side.ben.MemberId, role: protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER},
		{member: side.person.MemberId, role: protocol.RepoGrantRole_REPO_GRANT_ROLE_READER},
	}
	for _, grant := range grants {
		if _, err := team.Grant(ctx, owner, record.logId, grant.member, grant.role); err != nil {
			t.Fatalf("grant the Team's record: %v", err)
		}
	}
	benId := side.admin.Sidecar().Identity().SidecarId
	pin, err := team.FileStatement(ctx, owner, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
		RepoId: record.logId.Bytes(), SidecarId: benId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
	})
	if err != nil {
		t.Fatalf("let Ben's device erase in the Team's record: %v", err)
	}
	for _, device := range []*sidecart3.T3Device{owner, side.admin, desk.laptop.device, samDevice, gilDevice} {
		if _, err := device.Follower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatalf("%s follows the Team's record: %v", device.Name, err)
		}
		if device == samDevice {
			continue // a member deposits there and reads nothing (DESIGN §8.5)
		}
		if _, err := worldKeysAwaitGeneration(ctx, device, record.logId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("give %s the Team's record: %v", device.Name, err)
		}
	}
	if _, err := samDevice.Gkm.CurrentRepoKey(ctx, record.logId); err == nil {
		t.Fatal("Sam, who may only deposit in the Team's record, was given its key")
	}
	record.ben = prepareUserBotFileRecord(ctx, t, side.admin.Sidecar())
	if err := record.ben.Log().On(ctx, &sidecar.RecordLogOnArgs{LogId: record.logId, Confirmed: true}); err != nil {
		t.Fatalf("Ben turns the Team's record on: %v", err)
	}
	vaultId := makeUserDayTeamVault(ctx, t, samDevice, sam.MemberId)
	if _, err := worldKeysAwaitGeneration(ctx, samDevice, vaultId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("give Sam's laptop his vault: %v", err)
	}
	record.sam = newUserParMachine(ctx, t, desk, samDevice, nil)
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	record.sam.serve(ctx, t, gitBinary, desk.laptop.cli.executable)
	t.Cleanup(record.sam.app.Close)
	record.gil, record.gilDevice = userBot4Record(t, gilDevice.Sidecar()), gilDevice
	if err := record.gil.BindMemberReplica(gilDevice.Follower().Client(), evsFileModeEvs(t, gilDevice)); err != nil {
		t.Fatalf("Gil's device reads the Team's record: %v", err)
	}
	return record
}

// Ben's own computer, whose daemon his ur and his app ask, over the record that takes in what members deposit.
func (self *userRedactTeam) serveBen(ctx context.Context, t testing.TB) *userParMachine {
	t.Helper()
	device := self.desk.team.admin
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	state, err := os.MkdirTemp("", "ur-ben-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(state) })
	executable := self.desk.laptop.cli.executable
	ben := &userParMachine{desk: self.desk, device: device, core: device.Sidecar(), writer: self.ben}
	ben.serveOver(t, openUserStoreGitDeviceNamed(ctx, t, device, gitBinary, filepath.Dir(executable), state, ""), executable)
	t.Cleanup(ben.app.Close)
	return ben
}

// Waits until a person's list flags as many entries as entryIds names, and holds the app's list and `ur redactions` to
// exactly those: the entry, the field that holds the string, that Dana redacted it, and who can erase it. The list has
// no value, question or count of anyone's beside them.
func (self *userRedactTeam) checkFlags(ctx context.Context, t testing.TB, forms *userRedactForms, person *userRedactFlagged, entryIds ...sidecar.Id) {
	t.Helper()
	awaitUserRedactList(ctx, t, person.app, fmt.Sprintf("%d flags in %s's list", len(entryIds), person.who), func(listed *sidecar.RedactionListView) bool {
		return len(listed.TeamFlags) == len(entryIds)
	})
	listed, encoded := userRedactList(t, person.app)
	shown := userRedactTerminal(ctx, t, person.machine.cli, "redactions")
	if held := forms.in(encoded + shown); len(held) != 0 {
		t.Errorf("%s's list holds the string %v", person.who, held)
	}
	if len(listed.Entries) != 0 || len(listed.Asks) != 0 || listed.TeamNoticeCount != 0 || listed.TeamDeliveryPending || listed.TeamFlagMoreCount != 0 {
		t.Errorf("%s's list holds more than the flags: %s", person.who, encoded)
	}
	if count := strings.Count(shown, "Team record entry "); len(listed.TeamFlags) != len(entryIds) || count != len(entryIds) {
		t.Errorf("%s's list flags %d entries in the app and %d at the terminal, want %d:\n%s", person.who, len(listed.TeamFlags), count, len(entryIds), shown)
	}
	danaId := self.desk.team.person.MemberId
	for _, entryId := range entryIds {
		at := slices.IndexFunc(listed.TeamFlags, func(flag *sidecar.RedactionTeamFlag) bool { return flag.EntryId == entryId })
		if at < 0 {
			t.Errorf("%s's list does not flag the entry %s: %s", person.who, entryId, encoded)
			continue
		}
		if flag := listed.TeamFlags[at]; flag.LogId != self.logId || !slices.Equal(flag.Fields, []string{"ContextBody.project"}) ||
			!slices.Equal(flag.MemberIds, []sidecar.Id{danaId}) || flag.Erases != person.erases {
			t.Errorf("%s's flag on the entry %s: %+v", person.who, entryId, flag)
		}
		act := "An Owner or Admin of the Team can erase it."
		if person.erases {
			act = fmt.Sprintf("Erase it with ur record erase --log=%s --entry=%s.", self.logId, entryId)
		}
		if want := fmt.Sprintf("Team record entry %s holds a value that %s redacted, in ContextBody.project. %s", entryId, danaId, act); !strings.Contains(shown, want) {
			t.Errorf("%s's ur redactions does not say %q:\n%s", person.who, want, shown)
		}
	}
}

// Collects each statement that a device seals to another from now on, as the Owner's device reads the network's log.
func (self *userRedactTeam) watchDeliveries(t testing.TB) (delivered func() []*bridge.Signed) {
	t.Helper()
	var stateLock sync.Mutex
	statements := []*bridge.Signed{}
	remove := self.desk.team.team.Owner.Devices()[0].Follower().Client().AddEntryCallback(func(entry *sidecar.SidecarAuthorityEntry) {
		if entry.Applied && entry.Signed.GetType() == uint32(bridge.SignedType_SIGNED_APPROVAL_DELIVERY) {
			stateLock.Lock()
			defer stateLock.Unlock()
			statements = append(statements, entry.Signed)
		}
	})
	t.Cleanup(remove)
	return func() []*bridge.Signed {
		stateLock.Lock()
		defer stateLock.Unlock()
		return slices.Clone(statements)
	}
}

// What the network's log says of the flags: that a device of Dana's had something for one of the Owner's, Ben's or Sam's,
// in whole blocks, and neither an entry nor a field, let alone the string. Gil's device was sent nothing.
func (self *userRedactTeam) checkDeliveries(t testing.TB, forms *userRedactForms, statements []*bridge.Signed, entryIds ...sidecar.Id) {
	t.Helper()
	// what HPKE adds to a delivery, and the blocks one is filled up to (acl.proto's ApprovalDelivery)
	const sealByteCount, blockByteCount = 1120 + 16, 1024
	benId, samId := self.desk.team.admin.Sidecar().Identity().SidecarId, self.sam.core.Identity().SidecarId
	counts := map[sidecar.Id]int{benId: 0, samId: 0}
	for _, device := range self.desk.team.team.Owner.Devices() {
		counts[device.Sidecar().Identity().SidecarId] = 0
	}
	for _, signed := range statements {
		delivery := &protocol.ApprovalDelivery{}
		if err := proto.Unmarshal(signed.GetBody(), delivery); err != nil {
			t.Fatal(err)
		}
		requesterId, err := sidecar.IdFromBytes(delivery.GetRequesterSidecarId())
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := counts[requesterId]; !ok {
			t.Errorf("a flag was sent to the device %s, which is none of the Owner's, Ben's or Sam's", requesterId)
		}
		counts[requesterId]++
		if length := len(delivery.GetSealed()) - sealByteCount; length < blockByteCount || length%blockByteCount != 0 {
			t.Errorf("the log says that a flag has %d bytes, want whole blocks of %d", length, blockByteCount)
		}
		if held := forms.in(string(signed.GetBody())); len(held) != 0 || bytes.Contains(signed.GetBody(), []byte("ContextBody")) {
			t.Errorf("the log names the field or holds the string %v", held)
		}
		for _, entryId := range entryIds {
			if bytes.Contains(signed.GetBody(), entryId.Bytes()) || bytes.Contains(signed.GetBody(), []byte(entryId.String())) {
				t.Errorf("the log names the flagged entry %s", entryId)
			}
		}
	}
	for _, id := range []sidecar.Id{benId, samId} {
		// both told of an entry, and that it is gone
		if counts[id] < 2 {
			t.Errorf("the log carries %d flags to the device %s, want at least two", counts[id], id)
		}
	}
}

// Signs a person up, takes them into the Team by an invite as a member, and admits their one device.
func userRedactJoin(ctx context.Context, t testing.TB, desk *userParDesk, team *WorldTeam, name string,
	settings func(string, *sidecar.SidecarSettings)) (*WorldTeamMember, *sidecart3.T3Device) {
	t.Helper()
	person, err := desk.world.NewPerson(ctx, name)
	if err != nil {
		t.Fatalf("sign %s up: %v", name, err)
	}
	owner := team.Owner.Devices()[0]
	invite, err := team.Invite(ctx, team.Owner, owner, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatalf("invite %s: %v", name, err)
	}
	defer invite.invite.Erase()
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatalf("%s accepts: %v", name, err)
	}
	if _, err := team.AdmitMember(ctx, owner, member); err != nil {
		t.Fatalf("admit %s: %v", name, err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Root: member.Root, MemberId: member.MemberId, Count: 1, Name: name, Settings: settings})
	if err != nil {
		t.Fatalf("enroll %s's device: %v", name, err)
	}
	if err := team.AdmitMemberDevices(ctx, member, invite, devices); err != nil {
		t.Fatalf("admit %s's device: %v", name, err)
	}
	return member, devices[0]
}

// A member's device records a run of its own whose project is named, and Ben takes the deposit into the Team's record.
// Answers the entry's id there, whose projection keeps the project's name and none of the run's private words.
func (self *userRedactTeam) deposit(ctx context.Context, t testing.TB, core *sidecar.Sidecar, writer *sidecar.SidecarRecord, device *sidecart3.T3Device, project string) sidecar.Id {
	t.Helper()
	runs, err := core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	runId := sidecar.NewId()
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "claude-code"}); err != nil {
		t.Fatal(err)
	}
	refs, err := writer.Writer().Append(&sidecar.RecordDraft{Kind: sidecar.RecordKindContext, Source: sidecar.RecordSourceHook, RunId: &runId,
		Body: &protocol.ContextBody{Stage: 1, Harness: "claude-code", Title: self.desk.canary("a private title"), Project: project}})
	if err != nil {
		t.Fatalf("%s records a run: %v", device.Name, err)
	}
	at := slices.IndexFunc(refs, func(ref *sidecar.RecordEntryRef) bool { return ref.LogId == self.logId })
	if at < 0 {
		t.Fatalf("%s's run sent nothing to the Team's record: %d entries", device.Name, len(refs))
	}
	if err := writer.Land(ctx, refs); err != nil {
		t.Fatalf("land %s's run: %v", device.Name, err)
	}
	admin := self.desk.team.admin
	if _, err := admin.Follower().Client().WaitFor(ctx, device.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	if err := self.ben.Ingester().Ingest(ctx, self.logId); err != nil {
		t.Fatalf("Ben's device reads %s's deposit: %v", device.Name, err)
	}
	if err := errors.Join(self.ben.Flush(ctx), self.ben.Reader().Sync(ctx, self.logId), self.ben.Ingester().Ingest(ctx, self.logId)); err != nil {
		t.Fatalf("Ben's device lands %s's deposit: %v", device.Name, err)
	}
	entry, ok := self.ben.Reader().EntryOfLeaf(self.logId, refs[at].Leaf)
	if !ok || entry.PushTimeMillis <= 0 {
		t.Fatalf("the Team's record did not take %s's entry", device.Name)
	}
	return entry.EntryId
}

// Ben previews the erasure of one entry, is refused without a person's yes, and confirms it.
func (self *userRedactTeam) erase(ctx context.Context, t testing.TB, entryId sidecar.Id) *sidecar.RecordEraseResult {
	t.Helper()
	args := &sidecar.RecordEraseArgs{LogId: self.logId, EntryIds: []sidecar.Id{entryId}, Reason: sidecar.RecordErasureReasonPerson}
	plan, err := self.ben.Eraser().Plan(ctx, args)
	if err != nil || len(plan.Items) != 1 || plan.Items[0].EntryId != entryId || plan.Items[0].Erased {
		t.Fatalf("preview the erasure of one entry: %+v, %v", plan, err)
	}
	if _, err := self.ben.Eraser().Erase(ctx, args); !errors.Is(err, sidecar.ErrRecordEraseUnconfirmed) {
		t.Fatalf("an erasure nobody confirmed answered %v", err)
	}
	args.Confirmed = true
	result, err := self.ben.Eraser().Erase(ctx, args)
	if err != nil || !slices.Equal(result.Erased, args.EntryIds) || len(result.Missing) != 0 || result.Entry == nil {
		t.Fatalf("erase one entry of the Team's record: %+v, %v", result, err)
	}
	userBot4Flush(ctx, t, self.ben)
	return result
}

// What Gil's device reads of the erased entries: their headers alone, one erasure of each by Ben's device with its
// time, the string nowhere, and no entry of the kinds a redaction list is to have.
func (self *userRedactTeam) checkAudit(ctx context.Context, t testing.TB, forms *userRedactForms, erased map[sidecar.Id]*sidecar.RecordEraseResult) {
	t.Helper()
	reader := self.gil.Reader()
	if err := reader.Sync(ctx, self.logId); err != nil {
		t.Fatalf("Gil reads the Team's record: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, self.logId, nil); err != nil {
		t.Fatalf("Gil opens the Team's record: %v", err)
	}
	benId := self.desk.team.admin.Sidecar().Identity().SidecarId
	for entryId, result := range erased {
		entry, ok := reader.Entry(self.logId, entryId)
		if !ok || entry.Header == nil || entry.State != sidecar.RecordEntryErased || len(entry.Body) != 0 {
			t.Errorf("Gil does not see the entry %s erased, its header kept", entryId)
		}
		erasure, ok := reader.Entry(self.logId, result.Entry.EntryId)
		body := &protocol.ErasureBody{}
		if !ok || erasure.Kind() != sidecar.RecordKindErasure || proto.Unmarshal(erasure.Body, body) != nil ||
			len(body.GetEntryIds()) != 1 || !bytes.Equal(body.GetEntryIds()[0], entryId.Bytes()) ||
			!bytes.Equal(erasure.Header.Header.GetWriterSidecarId(), benId.Bytes()) || erasure.Header.Header.GetTimeMillis() <= 0 {
			t.Errorf("Gil does not see that Ben erased the entry %s, and when", entryId)
		}
	}
	for _, entry := range reader.Entries(self.logId) {
		if number := int(entry.Kind()); number == 62 || number == 63 {
			t.Errorf("the Team's record lists an entry of kind %d", number)
		}
		if held := forms.in(string(entry.Body)); len(held) != 0 {
			t.Errorf("Gil still reads the string %v in a %s", held, entry.Kind())
		}
	}
}

// Sam opens an agent on his own laptop.
func (self *userRedactTeam) samAgent(ctx context.Context, t testing.TB, name, model string) *userParAgent {
	t.Helper()
	return self.sam.open(ctx, t, name, model)
}

// Scripts the model's plain answer to a prompt.
func (self *userParAgent) redactScript(t testing.TB, desk *userParDesk, prompt, answer string) {
	t.Helper()
	turn := self.prompted(prompt)
	turn.Text = []string{answer}
	desk.script(t, turn)
}

// Sends a prompt whose answer is scripted and waits for the run's rest.
func (self *userParAgent) redactWork(t testing.TB, prompt string) []*sidecar.HarnessEvent {
	t.Helper()
	return self.settled(t, self.prompt(t, prompt))
}

// The details of a call's result, as the app got them.
func userRedactDetails(t testing.TB, events []*sidecar.HarnessEvent, callId string) string {
	t.Helper()
	at := userParIndex(events, 0, sidecar.HarnessEventToolExecutionEnd, callId)
	var result struct {
		Details json.RawMessage `json:"details"`
	}
	if at < 0 || !events[at].Decode("result", &result) {
		t.Fatalf("the app showed no result of %s", callId)
	}
	return string(result.Details)
}
