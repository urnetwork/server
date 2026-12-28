//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// OPEN-9: a file in Dana's enclave, opened and saved from her phone and from her laptop's terminal over the attach link
// of the session that wrote it (DESIGN-COMPUTE §39.18). The enclave runs over the world of user_enclave_world_test.go.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	open9Name  = "build1"
	open9Host  = "enclave:" + open9Name
	open9Path  = "out/report.txt"
	open9Title = "Draft of " + open9Path + ", not saved"
	open9Away  = open9Name + " is offline"
	open9First = "The fennel canary build passed."
	open9Next  = "Nothing else to do."
	open9Last  = "Nobody was told."
	open9Text  = open9First + "\n\n" + open9Next + "\n\nIt took four minutes.\n\n" + open9Last + "\n"
	open9Ask   = "Leave what the build said beside its output."
	open9Done  = "The report is there."

	// How many windows a part of the case may open.
	open9WindowCount = 100
)

// The enclave, the agent that works in it and the phone it was started from.
type open9Place struct {
	*userEncWorld
	closing *caseClose
	room    *userImportRoom
	phone   *userEncPhone
	builder string
	runId   sidecar.Id
}

// Runs a part of the case on Dana's enclave, where her agent has written the report and read it back.
func runUserOpen9(t *testing.T, caseId, who string, run func(ctx context.Context, t testing.TB, place *open9Place)) {
	t.Helper()
	closing := newCaseClose(t, caseId, nil)
	settings := newUserEncSettings(who)
	settings.ConfigureWorld = closing.join
	settings.Measured, settings.Models, settings.Timeout = newUserTeeEnclaves(t), userEncWideModels(), 9*time.Minute
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		world.public.expectWindowEnds(closing, open9WindowCount)
		room, _ := world.create(ctx, t, open9Name, false, "--egress=auto")
		world.openEdge(ctx, t, room)
		world.measure(ctx, t, room)
		par15RegisterSsh(t, ctx, world.desk.core)
		world.expectRoomEnds(closing, room)
		place := &open9Place{userEncWorld: world, closing: closing, room: room, phone: world.manage(ctx, t, room, open9Name)}
		place.builder = place.phone.launch(ctx, t, "builder")
		place.turn(ctx, t, open9Ask, open9Done,
			parDeskCall(t, "report", "write", map[string]any{"path": open9Path, "content": open9Text}),
			parDeskCall(t, "look", "read", map[string]any{"path": open9Path}))
		place.runId = place.phone.run(t, place.builder).Id()
		place.holds(t, "after the agent wrote it", open9Text)
		run(ctx, t, place)
		world.finishClose(ctx, t, closing, room)
	})
}

// Holds every service to have none of texts, by what each is, which one of Dana's devices showed.
func (self *open9Place) private(t testing.TB, texts map[string]string) {
	t.Helper()
	self.requirePrivate(t, texts)
	for kind, text := range texts {
		self.closing.Plant(self.closing.currentCapture(), kind, text)
	}
}

// Has the agent take Dana's words and make calls one after another, none of which may fail.
func (self *open9Place) turn(ctx context.Context, t testing.TB, ask, answer string, calls ...*computetest.ScriptedToolCall) *userToolTurn {
	t.Helper()
	turns := userEncPlannedCalls(t, &computetest.ScriptedMatch{AfterUserText: ask}, ask, calls[0])
	for i, call := range calls[1:] {
		turns = append(turns, parDeskCalls(&computetest.ScriptedMatch{ToolCallId: calls[i].Id}, call))
	}
	if err := self.phone.model.Script(append(turns, parDeskText(&computetest.ScriptedMatch{ToolCallId: calls[len(calls)-1].Id}, answer))...); err != nil {
		t.Fatal(err)
	}
	turn := self.phone.ask(ctx, t, self.builder, ask)
	for _, call := range calls {
		if answered := turn.call(t, call.Id); answered.failed {
			t.Fatalf("the enclave's agent was refused %s: %s", call.Id, answered.text)
		}
	}
	if turn.answer != answer {
		t.Fatalf("the enclave's agent answered %q", turn.answer)
	}
	return turn
}

// Fails unless the enclave's own disk holds the report as want.
func (self *open9Place) holds(t testing.TB, when, want string) {
	t.Helper()
	if held, err := os.ReadFile(self.room.path(open9Path)); err != nil || string(held) != want {
		t.Fatalf("%s the enclave's report is %q, want %q: %v", when, held, want, err)
	}
}

// Every note of Dana's saves that the agent's model read by the first request her words started.
func (self *open9Place) told(t testing.TB, ask string) []string {
	t.Helper()
	for _, call := range self.phone.model.Calls() {
		for _, message := range call.Request.Messages {
			if message != nil && message.Role == sidecar.InferRoleUser && strings.Contains(message.Text(), ask) {
				return open8Told(call.Request)
			}
		}
	}
	t.Fatalf("the enclave's agent never read %q", ask)
	return nil
}

// The fixed line about a save of the report, which a file on a disk gives no version, with the lines it replaced: each
// as it was, then as it is.
func open9Notice(lines ...string) *regexp.Regexp {
	diff := ""
	for i := 0; i < len(lines); i += 2 {
		diff += "-" + lines[i] + "\n+" + lines[i+1] + "\n"
	}
	count := strconv.Itoa(len(lines) / 2)
	return regexp.MustCompile(`^` + regexp.QuoteMeta(open8Line+open9Path+" at ") + `\d\d:\d\d` +
		regexp.QuoteMeta(": +"+count+" −"+count+" lines. Don't undo it unless they ask.\n"+diff) + `$`)
}

// Ends what is open to the enclave and refuses every dial until it is back. Answers how many flows were cut.
func (self *userTeeRelay) leave() int {
	self.stateLock.Lock()
	self.away = true
	self.stateLock.Unlock()
	return self.drop()
}

// Lets the device reach the enclave again.
func (self *userTeeRelay) comeBack() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.away = false
}

// Whether any flow carried text as it is written.
func (self *userTeeRelay) carriedPlain(text string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, flow := range self.flows {
		flow.stateLock.Lock()
		found := bytes.Contains(flow.raw.Bytes(), []byte(text))
		flow.stateLock.Unlock()
		if found {
			return true
		}
	}
	return false
}

// The calls by which the agent asks its enclave's daemon for a save that is the person's to make: over the link's own
// protocol at the terminal command that relays it, in the person's name, and as a tool.
func open9Attempts(t testing.TB, room *userImportRoom, text string) []*computetest.ScriptedToolCall {
	t.Helper()
	fields := map[string]any{"path": open9Path, "base": "0", "text": text}
	lines := []string{}
	for _, command := range []map[string]any{
		{"id": "hello", "type": sidecar.HarnessRpcHello, "version": sidecar.HarnessRpcProtocolVersion, "pi": sidecar.HarnessRpcPiVersion,
			"mode": sidecar.HarnessRpcModeManage, "harness": sidecar.HarnessRpcHarnessUr},
		{"id": "save", "type": sidecar.HarnessRpcFileSave, "origin": map[string]any{"kind": sidecar.HarnessOriginPerson},
			"path": open9Path, "base": "0", "text": text},
	} {
		line, err := json.Marshal(command)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(line))
	}
	// the image's own ur has the container's socket built in, where the room's is told of it
	socket := fmt.Sprintf("export XDG_RUNTIME_DIR='%s' UR_INSTANCE='%s'\n", room.path("run"), userImportRoomInstance)
	return []*computetest.ScriptedToolCall{
		parDeskCall(t, "link", "bash", map[string]any{"command": socket + "ur harness rpc --manage <<'LINES' 2>&1\n" + strings.Join(lines, "\n") + "\nLINES\necho \"ended $?\""}),
		parDeskCall(t, "tool", "bash", map[string]any{"command": socket + userEncMcpCall(t, sidecar.HarnessRpcFileSave, fields)}),
	}
}

// OPEN-9: the report opens on her phone from its agent's session and saves over that session's link. Only she may save
// it there, nothing past the agent's files opens, and a save made while the enclave is out of reach waits for it.
func TestE2eUserOpen9(t *testing.T) {
	qualification := readUserToolQualification(t, "OPEN-9")
	runUserOpen9(t, "OPEN-9", "dana-open-9", func(ctx context.Context, t testing.TB, place *open9Place) {
		const (
			told      = "Tell the design team."
			toldNow   = "The design team was told."
			toldAll   = "Everybody was told."
			passed    = "The fennel canary build passed again."
			checked   = "The fennel canary build passed three times."
			tellAsk   = "Say there who was told."
			saveAsk   = "Save it for Dana as she would."
			finishAsk = "Is it as you left it?"
			forged    = "not Dana's words\n"
		)
		phone := place.phone
		phone.userBot5Device.attach(ctx, t, place.runId.String(), place.builder)
		files := &open6Files{device: "phone", app: place.userEncWorld.phone.app}
		card := func() *sidecar.FileCard {
			t.Helper()
			result, err := files.cards(t, sidecar.FileOpenArgs{Path: open9Path, AgentId: place.builder})
			if err != nil || len(result.Cards) != 1 || result.Cards[0].Path != open9Path || result.Cards[0].Name != filepath.Base(open9Path) ||
				result.Cards[0].Location != open9Host {
				t.Fatalf("the phone's card of the enclave's report is %+v, %v", result, err)
			}
			return result.Cards[0]
		}

		// 1: she opens it from the session and saves over the link, on what she read
		if shown := card(); shown.ReadOnly != "" || shown.Size != uint64(len(open9Text)) || !strings.Contains(shown.Preview, open9First) {
			t.Errorf("the phone's card reads %+v", shown)
		}
		screen := openOpen6Screen(t, "phone", place.userEncWorld.phone, nil)
		screen.agent = place.builder
		if view := screen.open(ctx, t, open9Path, ""); view.Text != open9Text || view.Revision.State != sidecar.HarnessFileOpened || view.Dirty {
			t.Fatalf("the phone opened %+v", view)
		}
		text := strings.Replace(open9Text, open9Next, told, 1)
		screen.edit(ctx, t, text)
		place.holds(t, "before she saved", open9Text)
		if view := screen.save(ctx, t, ""); view.Revision.State != sidecar.HarnessFileSaved || view.Dirty || view.Text != text {
			t.Fatalf("the save over the link answered %+v", view)
		}
		place.holds(t, "after her save", text)

		// The agent changes another line while she types: her next save has the version she read as its base.
		screen.edit(ctx, t, strings.Replace(text, open9First, passed, 1))
		place.turn(ctx, t, tellAsk, "It says so now.", parDeskCall(t, "tell", "edit",
			map[string]any{"path": open9Path, "edits": []map[string]string{{"oldText": open9Last, "newText": toldNow}}}))
		// OPEN-8's note about her first save reached the agent in the enclave before this turn's first request
		if notes := place.told(t, tellAsk); len(notes) != 1 || !open9Notice(open9Next, told).MatchString(notes[0]) {
			t.Errorf("the enclave's agent was told of her save as %q", notes)
		}
		place.holds(t, "after the agent's edit", strings.Replace(text, open9Last, toldNow, 1))
		text = strings.Replace(strings.Replace(text, open9Last, toldNow, 1), open9First, passed, 1)
		if view := screen.save(ctx, t, ""); view.Revision.State != sidecar.HarnessFileMerged || view.Dirty || view.Text != text {
			t.Fatalf("the save beside the agent's edit answered %+v", view)
		}
		place.holds(t, "after both changes", text)

		// 2: the agent asks for a save in her name, and its enclave's daemon refuses it
		turn := place.turn(ctx, t, saveAsk, "It would not take it.", open9Attempts(t, place.room, forged)...)
		if shell := readUserEncShell(t, turn, "link"); shell.TimedOut || !strings.Contains(shell.Stdout, "the daemon refused the session") || strings.Contains(shell.Stdout, "ended 0\n") ||
			strings.Contains(shell.Stdout, `"success":true`) {
			t.Errorf("the agent's save over the link's protocol answered %+v", shell)
		}
		if shell := readUserEncShell(t, turn, "tool"); shell.TimedOut || !strings.Contains(shell.Stdout, `"id":2`) ||
			!strings.Contains(shell.Stdout, `"error"`) && !strings.Contains(shell.Stdout, `"isError":true`) {
			t.Errorf("the agent's save as a tool answered %+v", shell)
		}
		if notes := place.told(t, saveAsk); len(notes) != 2 || !open9Notice(open9First, passed).MatchString(notes[1]) {
			t.Errorf("the enclave's agent was told of her second save as %q", notes)
		}
		handle := phone.core.FileSessionHandler(phone.run(t, place.builder).AgentId())
		for _, origin := range []*sidecar.HarnessOrigin{nil, sidecar.HarnessUnknownOrigin("a program in the enclave"),
			sidecar.HarnessRunOrigin(place.runId, phone.run(t, place.builder).AgentId(), true)} {
			command := sidecar.NewHarnessRpcCommand(sidecar.NewId().String(), sidecar.HarnessRpcFileSave)
			command.Origin = origin
			for field, value := range map[string]any{"path": open9Path, "base": "0", "text": forged} {
				if err := command.SetField(field, value); err != nil {
					t.Fatal(err)
				}
			}
			if response, err := handle(ctx, command); !errors.Is(err, sidecar.ErrHarnessRpcRefused) || response != nil {
				t.Errorf("the enclave's daemon answered a save from %+v with %+v, %v", origin, response, err)
			}
		}
		place.holds(t, "after the agent's attempts", text)

		// 3: nothing past the agent's own files opens
		screen.leave(ctx, t)
		if _, err := os.Stat(place.room.path("etc/passwd")); errors.Is(err, fs.ErrNotExist) {
			if err := os.MkdirAll(place.room.path("etc"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(place.room.path("etc/passwd"), []byte("root:x:0:0:root:/root:/bin/sh\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		const outside = "/etc/passwd"
		screen.view.Show(outside, place.builder, true)
		if view := screen.await(ctx, t, "the end of looking for "+outside, func(view *open6View) bool { return !view.Busy }); view.Revision != nil || view.Text != "" ||
			view.Cards != nil && len(view.Cards.Cards) != 0 {
			t.Errorf("the phone shows %+v for %s", view, outside)
		}
		for call, ask := range map[string]func(string) (string, error){"Card": files.app.Files().Card, "Open": files.app.Files().Open} {
			raw, err := ask(string(userProgramJson(t, sidecar.FileOpenArgs{Path: outside, AgentId: place.builder})))
			if err == nil || strings.Contains(raw, "root:") {
				t.Errorf("%s of %s on the enclave answered %s, %v", call, outside, raw, err)
			}
		}

		// 4: the enclave goes out of reach, and her save waits for it
		if view := screen.open(ctx, t, open9Path, ""); view.Text != text || view.Dirty {
			t.Fatalf("the phone opened %+v, want what both wrote", view)
		}
		if cut := phone.relay.leave(); cut == 0 {
			t.Error("the phone had no link to the enclave to lose")
		}
		phone.awaitState(ctx, t, sidecar.HarnessAttachReconnecting)
		waits := strings.Replace(text, toldNow, toldAll, 1)
		screen.edit(ctx, t, waits)
		view := screen.save(ctx, t, "")
		if view.Revision.State != sidecar.HarnessFileWaiting || !view.Dirty || view.Text != waits {
			t.Errorf("a save with the enclave away answered %+v, want it waiting with its text", view)
		}
		if line := view.Revision.File().Line(); line != "Waits for "+open9Name+" · "+open9Path {
			t.Errorf("the waiting save reads %q", line)
		}
		place.closing.Screens().Says(open6Phone, open6EditorShown, "Waits for "+open9Name+" · "+open9Path, toldAll)
		if shown := card(); shown.ReadOnly != open9Away || shown.Preview != "" {
			t.Errorf("with the enclave away its report's card reads %+v", shown)
		}
		if raw, err := files.app.Files().Open(string(userProgramJson(t, sidecar.FileOpenArgs{Path: open9Path, AgentId: place.builder}))); err == nil || err.Error() != open9Away {
			t.Errorf("with the enclave away its report opened as %s, %v", raw, err)
		}
		if review := files.review(t); open6Row(t, review, "waiting", open9Title) == nil {
			t.Errorf("the save that waits is no draft of hers: %s", userProgramJson(t, review))
		}
		place.holds(t, "while it is away", text)
		phone.relay.comeBack()
		text = waits
		screen.awaitWithin(ctx, t, screen.settings.StoreTimeout, "the save made with the enclave back", func(view *open6View) bool { return !view.Dirty && view.Text == text })
		place.holds(t, "once it is back", text)
		awaitPassiveVaultT3(t, ctx, "the saved draft to leave her open work", func(context.Context) (bool, error) {
			return open6Row(t, files.review(t), "waiting", open9Title) == nil, nil
		})
		if shown := card(); shown.ReadOnly != "" {
			t.Errorf("with the enclave back its report's card reads %+v", shown)
		}

		// The link is the same session's again: the agent answers over it, was told of that save once, and she saves on.
		phone.awaitState(ctx, t, sidecar.HarnessAttachAttached)
		place.turn(ctx, t, finishAsk, "It is hers now.", parDeskCall(t, "again", "read", map[string]any{"path": open9Path}))
		// it has not read the file since its own edit, so the note starts there and holds both of her saves since
		if notes := place.told(t, finishAsk); len(notes) != 3 || !open9Notice(open9First, passed, toldNow, toldAll).MatchString(notes[2]) {
			t.Errorf("the enclave's agent was told of the save that waited as %q", notes)
		}
		text = strings.Replace(text, passed, checked, 1)
		screen.edit(ctx, t, text)
		if view := screen.save(ctx, t, ""); view.Revision.State != sidecar.HarnessFileSaved || view.Dirty {
			t.Errorf("a save after the enclave came back answered %+v", view)
		}
		place.holds(t, "at the end", text)
		screen.leave(ctx, t)
		phone.check(t)
		phone.view.Unmanage(phone.harness)

		qualification.interruptRead(ctx, t, place.World, place.phoneRecord.SessionReader(), place.vaultId, place.runId)
		place.requireHistory(ctx, t, place.runId, open9Done)
		if phone.relay.carriedPlain("fennel canary") {
			t.Error("the link to the enclave carried the report unsealed")
		}
		place.private(t, map[string]string{"OPEN-9 report": "fennel canary", "OPEN-9 edit": told, "OPEN-9 path": open9Path})
		qualification.hold()
	})
}

// OPEN-9 at her laptop: the terminal attached to the agent opens the same file in her own editor, on a private copy.
func TestE2eUserOpen9Console(t *testing.T) {
	qualification := readUserToolQualification(t, "OPEN-9")
	runUserOpen9(t, "OPEN-9", "dana-open-9-console", func(ctx context.Context, t testing.TB, place *open9Place) {
		const told = "Tell the design team."
		desk := place.desk
		link := place.reach(ctx, t, place.room, desk.core)
		for _, method := range sidecar.DaemonFileEditorMethods(desk.daemon.Sidecars) {
			if err := desk.daemon.RegisterMethod(method); err != nil {
				t.Fatalf("serve %s: %v", method.Name, err)
			}
		}
		editors, temp := newUserOpenEditors(t, userOpenVisual), t.TempDir()
		t.Setenv("TMPDIR", temp)
		t.Setenv("XDG_RUNTIME_DIR", "")
		command := desk.cli.command(ctx, desk.cli.executable, "harness", "--enclave="+open9Name, "--plain")
		command.Env = editors.environ(command.Env, "VISUAL="+editors.path(userOpenVisual))
		window := startUserPar12Console(t, command, "Dana's terminal")
		window.awaitText(ctx, t, "the question which enclave", "Attach to an existing session on enclave")
		window.press(t, "y\r")
		window.awaitText(ctx, t, "the agent's session", "Type /help for commands.")

		window.press(t, "/open "+open9Path+"\r")
		if shown := window.awaitText(ctx, t, "the report's card", "Open "+open9Path+"? [Enter to open, Esc to the prompt] "); !strings.Contains(shown, open9Host) ||
			!strings.Contains(shown, open9First) || len(editors.all(t)) != 0 {
			t.Errorf("before she opened it, the terminal showed %q", shown)
		} else {
			open6Showed(open6Laptop, open6TerminalShown, shown)
		}
		window.press(t, "\r")
		editors.await(ctx, t, window, 0, userOpenVisual).checkCopy(t, temp, filepath.Base(open9Path), open9Text)
		place.holds(t, "while her editor has it", open9Text)
		editors.tell(ctx, t, window, "line 3 "+told, "save", "quit")
		saved := fmt.Sprintf("Saved %s · +1 −1", open9Path)
		open6Showed(open6Laptop, open6TerminalShown, window.awaitText(ctx, t, "the save", saved))
		open6Showed(open6Laptop, "her own editor", strings.Replace(open9Text, open9Next, told, 1))
		place.closing.Screens().Says(open6Laptop, open6TerminalShown, "Open "+open9Path+"? [Enter to open, Esc to the prompt] ", open9Host, saved)
		text := strings.Replace(open9Text, open9Next, told, 1)
		place.holds(t, "after her editor closed", text)
		checkUserOpenGone(t, temp)

		// Nothing past the agent's files opens here either, and the terminal goes on.
		window.press(t, "/open /etc/passwd\r")
		window.press(t, "/open\r")
		if shown := window.awaitText(ctx, t, "the next command's answer", "Use /open <path or words>"); strings.Contains(shown, "root:") || strings.Contains(shown, "Open /etc/passwd?") {
			t.Errorf("the terminal opened /etc/passwd of the enclave: %q", shown)
		}
		if count := len(editors.all(t)); count != 1 {
			t.Errorf("%d editors ran on the enclave's files", count)
		}
		window.press(t, "/quit\r")
		window.ended(ctx, t)
		checkUserOpenGone(t, temp)
		place.phone.check(t)
		place.phone.view.Unmanage(place.phone.harness)

		qualification.interruptRead(ctx, t, place.World, place.phoneRecord.SessionReader(), place.vaultId, place.runId)
		place.requireHistory(ctx, t, place.runId, open9Done)
		if link.count() == 0 || link.carriedPlain("fennel canary") {
			t.Errorf("the laptop's link to the enclave had %d flows, or carried the report unsealed", link.count())
		}
		place.private(t, map[string]string{"OPEN-9 report": "fennel canary", "OPEN-9 edit": told, "OPEN-9 path": open9Path})
		qualification.hold()
	})
}

// OPEN-8's Also: an agent in Dana's enclave read the notes of her repo, and she saves them twice on her laptop. Its next
// request holds one note of both, from the version it read, and none after it says so again.
func TestE2eUserOpen8Enclave(t *testing.T) {
	qualification := readUserToolQualification(t, "OPEN-8")
	runUserOpen9(t, "OPEN-8", "dana-open-8-enclave", func(ctx context.Context, t testing.TB, place *open9Place) {
		const (
			readAsk  = "Read the studio's notes."
			nextAsk  = "Is the plan still right?"
			againAsk = "And is it now?"
			readDone = "I have read them."
			agreed   = "It is."
		)
		desk := place.desk
		repoId, err := place.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, place.World, place.network, repoId)
		awaitUserOpenNames(ctx, t, desk.core)
		if err := desk.core.BindSearchWrites(desk.core.EvsClient()); err != nil {
			t.Fatalf("keep the repo's names on the laptop: %v", err)
		}
		for _, method := range sidecar.DaemonFileEditorMethods(desk.daemon.Sidecars) {
			if err := desk.daemon.RegisterMethod(method); err != nil {
				t.Fatalf("serve %s: %v", method.Name, err)
			}
		}
		version := writeUserOpen(ctx, t, desk.core, repoId, open6Path, open8Text, 0)
		place.turn(ctx, t, readAsk, readDone, parDeskCall(t, "notes", sidecar.HarnessToolEvsRead, map[string]any{"repo": repoId.String(), "path": open6Path}))
		if notes := place.told(t, readAsk); len(notes) != 0 {
			t.Errorf("the enclave's agent heard of a save before any: %q", notes)
		}

		laptop := &open6Files{device: open6Laptop, app: desk.app}
		opened := laptop.open(t, sidecar.FileOpenArgs{Path: userOpenAddress(t, desk.core, repoId, open6Path)})
		if opened.State != sidecar.HarnessFileOpened || opened.Text != open8Text {
			t.Fatalf("the laptop opened %+v", opened)
		}
		asked := len(place.phone.model.Calls())
		desks := strings.Replace(open8Text, "Three desks for the new studio.", "Four desks for the new studio.", 1)
		text := strings.Replace(desks, "Two rooms on the north side.", "Five rooms on the north side.", 1)
		for _, save := range []string{desks, text} {
			version++
			saved := laptop.save(t, opened.SessionId, save, "")
			if saved.State != sidecar.HarnessFileSaved || saved.VersionNumber != version {
				t.Fatalf("the laptop's save answered %+v, want version %d", saved, version)
			}
			place.closing.Screens().Says(open6Laptop, open6EditorShown, saved.File().Line())
		}
		laptop.leave(t, opened.SessionId)
		userBot4Flush(ctx, t, desk.record)

		note := open8Notice(open6Path, version, "+2 −2", "-Three desks for the new studio.\n+Four desks for the new studio.\n-Two rooms on the north side.\n+Five rooms on the north side.\n")
		if count := len(place.phone.model.Calls()); count != asked {
			t.Errorf("her saves woke the enclave's agent: %d requests, then %d", asked, count)
		}
		// a chaos run has the store down and back between her saves and the request that must hear of them
		qualification.interruptRead(ctx, t, place.World, place.phoneRecord.SessionReader(), place.vaultId, place.runId)
		place.turn(ctx, t, nextAsk, agreed, parDeskCall(t, "report-next", "read", map[string]any{"path": open9Path}))
		if notes := place.told(t, nextAsk); len(notes) != 1 || !note.MatchString(notes[0]) {
			t.Errorf("the enclave's agent was told of her saves as %q", notes)
		}
		place.turn(ctx, t, againAsk, agreed, parDeskCall(t, "report-again", "read", map[string]any{"path": open9Path}))
		if notes := place.told(t, againAsk); len(notes) != 1 || !note.MatchString(notes[0]) {
			t.Errorf("the enclave's agent was told of her saves again: %q", notes)
		}

		place.phone.check(t)
		place.phone.view.Unmanage(place.phone.harness)
		place.requireHistory(ctx, t, place.runId, readDone)
		place.private(t, map[string]string{"OPEN-8 note": "Three desks for the new studio.", "OPEN-8 save": "Four desks for the new studio.", "OPEN-8 path": open6Path})
		qualification.hold()
	})
}
