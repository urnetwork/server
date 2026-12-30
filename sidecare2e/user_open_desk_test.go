//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The desk of OPEN-1 to OPEN-5: the laptop of user_par_laptop_test.go with its files served to the person's app and
// terminal, her phone with an app of its own, and the file screen both apps draw. The screen is driven as its buttons
// drive it, through the SDK's one controller for it. What the person did with a file is read back from the vault on her
// second computer.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// withUserParDesk for a case that opens files: both computers keep the repos' signed names, and the laptop's daemon
// answers the file editor, as an installed ur's does. The case ends with the shared close.
func withUserOpenDesk(t *testing.T, name string, args *userParDeskArgs, run func(ctx context.Context, t testing.TB, desk *userParDesk)) {
	t.Helper()
	args.Close = newUserParDeskClose(t, name, "default", &userParDeskReads{
		Once:   "each save makes one version, which the case reads by its number, bytes and signer, and the record holds each open and save of Dana's once",
		Money:  "the model runs on Dana's own machines, the world has no broker, and no step buys or spends",
		Record: "Dana's other computer opens her signed record and reads each open and save with its writer (filesOfPerson), and each version's signer (userParDesk.read)",
		Screen: "each step reads the card, the editor's text and the line about a save where the app or the terminal shows them",
	})
	withUserParDesk(t, name, args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		for _, core := range []*sidecar.Sidecar{desk.laptop.core, desk.witness.Sidecar()} {
			awaitUserOpenNames(ctx, t, core)
			if err := core.BindSearchWrites(core.EvsClient()); err != nil {
				t.Fatalf("keep the repos' names on a computer: %v", err)
			}
		}
		desk.laptop.serveFiles(t)
		run(ctx, t, desk)
	})
}

// Waits until the device may write the format the signed names are in.
func awaitUserOpenNames(ctx context.Context, t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
}

// Has the machine's daemon answer the file editor.
func (self *userParMachine) serveFiles(t testing.TB) {
	t.Helper()
	for _, method := range sidecar.DaemonFileEditorMethods(self.git.daemon.Sidecars) {
		if err := self.git.daemon.RegisterMethod(method); err != nil {
			t.Fatalf("serve %s: %v", method.Name, err)
		}
	}
}

// Where path of a repo is on this device, which a card and an editor name it by.
func userOpenAddress(t testing.TB, core *sidecar.Sidecar, repoId sidecar.Id, path string) string {
	t.Helper()
	remote := core.EvsRepoRemotes(core.EvsClient(), map[sidecar.Id]protocol.RepoKind{repoId: protocol.RepoKind_REPO_KIND_GENERAL})[repoId]
	if remote.Url == "" {
		t.Fatalf("the device has no address for %s", path)
	}
	return remote.Url + "/" + path
}

// Writes path on the device, over version base or as a new file for 0, and answers the version it made.
func writeUserOpen(ctx context.Context, t testing.TB, core *sidecar.Sidecar, repoId sidecar.Id, path, text string, base uint64) uint64 {
	t.Helper()
	args := &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(text), Size: int64(len(text))}
	if base != 0 {
		args.IfBaseVersion = &base
	}
	wrote, err := core.EvsClient().Repo(repoId).Write(ctx, args)
	if err != nil || wrote == nil || wrote.PathVersion == 0 {
		t.Fatalf("write %s over version %d: %+v, %v", path, base, wrote, err)
	}
	return wrote.PathVersion
}

// The person's phone at the desk: her app, enrolled and approved, with the bot running in it.
type userOpenPhone struct {
	*userParMachine
	phone *userSdkPhone
	id    sidecar.Id
}

// Enrolls the phone, has the laptop approve it, and opens the bot in its app. The caller closes it.
func openUserOpenPhone(ctx context.Context, t testing.TB, desk *userParDesk) *userOpenPhone {
	t.Helper()
	phone := openUserSdkPhone(ctx, t, desk.space, desk.network.NetworkId, desk.network.OwnerUserId, sdk.SidecarComponentEvs)
	opened := false
	defer func() {
		if !opened {
			phone.close(t)
		}
	}()
	userFindAdmitPhone(ctx, t, desk.laptop.device, phone.app)
	core := phone.app.Core()
	self := &userOpenPhone{phone: phone, id: core.Identity().SidecarId,
		userParMachine: &userParMachine{desk: desk, core: core, app: phone.app}}
	vaultKey, err := desk.laptop.device.Gkm.CurrentRepoKey(ctx, desk.vaultId)
	if err != nil {
		t.Fatalf("read the vault's generation on the laptop: %v", err)
	}
	userBot4AwaitVaultGeneration(ctx, t, core, self.id, desk.vaultId, vaultKey)
	if _, err := core.ConfigFollower().Client().WaitFor(ctx, desk.laptop.core.ConfigFollower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("follow the laptop's configuration on the phone: %v", err)
	}
	self.writer = prepareUserBotFileRecord(ctx, t, core)
	awaitUserOpenNames(ctx, t, core)
	self.harness = userBot4Harness(t, core, desk.model)
	self.view = userBot4PhoneView(t, phone.app)
	self.view.SetForeground(true)
	opened = true
	return self
}

// Closes the phone.
func (self *userOpenPhone) close(t testing.TB) {
	t.Helper()
	self.phone.close(t)
}

// Opens a session in the phone's bot tab, with the app's listener on it.
func (self *userOpenPhone) start(ctx context.Context, t testing.TB, name, model string) *userParAgent {
	t.Helper()
	id, err := self.view.NewAgent(userBot4Json(t, map[string]string{"name": name, "model": model}))
	if err != nil {
		t.Fatalf("open %s on the phone: %v", name, err)
	}
	agent := &userParAgent{machine: self.userParMachine, model: model, id: id, HarnessAgent: userBotFileAgent(t, self.core, id)}
	agent.feed = newUserParFeed(ctx, self.desk.settings, id)
	agent.closeFeed = sync.OnceFunc(self.view.AddListener(agent.feed).Close)
	return agent
}

// Closes the session from the phone's app.
func (self *userOpenPhone) end(t testing.TB, agent *userParAgent) {
	t.Helper()
	self.desk.showedRun(t, open6Phone, agent)
	if err := self.view.Close(agent.id); err != nil {
		t.Fatalf("close %s on the phone: %v", agent.Name(), err)
	}
	agent.closeFeed()
}

// The file screen of one app: ur's own cards and editor.
type userOpenScreen struct {
	// The name of the device it is on, for the case's shared close.
	on       string
	view     *sdk.FileEditorViewController
	settings *userParDeskSettings
	changed  *connect.Monitor
	// The app's device where the desk's app runs over the daemon and brings none.
	device *sdk.DeviceLocal
	picker *userOpenPicker
}

// What the file screen shows.
type userOpenShown struct {
	Cards    *sidecar.FileCardResult   `json:"cards"`
	Revision *sidecar.FileEditorResult `json:"revision"`
	Conflict *sidecar.FileEditorResult `json:"conflict"`
	Text     string                    `json:"text"`
	Cursor   int                       `json:"cursor"`
	Matches  int                       `json:"matches"`
	Busy     bool                      `json:"busy"`
	Reading  bool                      `json:"reading"`
	Failed   bool                      `json:"failed"`
	Dirty    bool                      `json:"dirty"`
	Editable bool                      `json:"editable"`
	CanSave  bool                      `json:"can_save"`
}

// What the screen shows, for a failure, without a long file's text.
func (self *userOpenShown) String() string {
	return fmt.Sprintf("cards %+v, revision %.400s, conflict %.400s, text %.200q, busy %t, reading %t, failed %t, dirty %t, editable %t",
		self.Cards, fmt.Sprintf("%+v", self.Revision), fmt.Sprintf("%+v", self.Conflict), self.Text, self.Busy, self.Reading, self.Failed, self.Dirty, self.Editable)
}

// Keeps what the screen on device shows for the case's shared close.
func (self *userOpenShown) keep(device string) {
	if self.Cards != nil {
		for _, card := range self.Cards.Cards {
			open6Showed(device, open6CardShown, card.Path, card.ReadOnly, card.Preview)
		}
	}
	if self.Revision != nil {
		open6ShowedEditor(device, self.Revision, self.Text)
	}
	if self.Conflict != nil {
		open6ShowedEditor(device, self.Conflict, self.Conflict.Text)
	}
}

// The member the apps' own guard verified as they opened.
type userOpenMember struct{}

// See sdk.FileEditorGuard.
func (userOpenMember) VerifyFileMember() bool { return true }

// The platform's pickers. ur's editor hands a file to nothing else, so a case fails where one opens before it gave the
// person a sheet.
type userOpenPicker struct {
	t testing.TB
	// Set between two presses on the screen, whose worker alone reads it.
	sheet *open10Picker
}

// Fails the case for a picker that opened before the person had a sheet.
func (self *userOpenPicker) refuse(what string) (string, error) {
	self.t.Errorf("the app opened %s, which nobody asked for", what)
	return "", errors.New("no picker here")
}

// See sdk.SidecarFileHost.
func (self *userOpenPicker) Share(fileJson string) (string, error) {
	if self.sheet != nil {
		return self.sheet.Share(fileJson)
	}
	return self.refuse("a share sheet")
}

// See sdk.SidecarFileHost.
func (self *userOpenPicker) Export(fileJson string) (string, error) {
	if self.sheet != nil {
		return self.sheet.Export(fileJson)
	}
	return self.refuse("a file picker")
}

// The phone's file screen.
func (self *userOpenPhone) screen(t testing.TB) *userOpenScreen {
	t.Helper()
	return newUserOpenScreen(t, open6Phone, self.desk.settings, self.phone.device, self.phone.app)
}

// The file screen of the laptop's app, over the daemon.
func (self *userParDesk) screen(ctx context.Context, t testing.TB) *userOpenScreen {
	t.Helper()
	if self.team != nil {
		return newUserOpenScreen(t, open6Laptop, self.settings, self.team.phone.device, self.laptop.app)
	}
	root := session.NewByJwt(self.network.NetworkId, self.network.OwnerUserId, "dana", false, false).Testing_Sign()
	device := signInUserSdkDevice(ctx, t, self.space, root)
	screen := newUserOpenScreen(t, open6Laptop, self.settings, device, self.laptop.app)
	screen.device = device
	return screen
}

// The app's editor on one screen, attached to the app's files.
func newUserOpenScreen(t testing.TB, on string, settings *userParDeskSettings, device *sdk.DeviceLocal, app *sdk.Sidecar) *userOpenScreen {
	t.Helper()
	screen := &userOpenScreen{on: on, view: device.OpenFileEditorViewController(), settings: settings, changed: connect.NewMonitor(), picker: &userOpenPicker{t: t}}
	if !app.Files().AttachEditorWithHost(screen.view, userOpenMember{}, screen.picker) {
		t.Fatal("the app could not attach its file screen")
	}
	screen.view.AddListener(screen)
	screen.view.Start()
	return screen
}

// See sdk.FileEditorListener.
func (self *userOpenScreen) OnFileEditorChanged() { self.changed.NotifyAll() }

// Closes the editor, and the device where the screen has one of its own.
func (self *userOpenScreen) close(t testing.TB) {
	t.Helper()
	self.view.Close()
	if self.device != nil {
		(&userSdkPhone{device: self.device}).close(t)
	}
}

// Presses one of the screen's buttons and waits until the screen answers.
func (self *userOpenScreen) tried(ctx context.Context, t testing.TB, what string, press func()) *userOpenShown {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.settings.ShownTimeout)
	defer cancel()
	press()
	for {
		changed := self.changed.NotifyChannel()
		shown := &userOpenShown{}
		if err := json.Unmarshal([]byte(self.view.GetSnapshot().Json), shown); err != nil {
			t.Fatalf("read the file screen: %v", err)
		}
		// the last answer stays on the screen while it looks for the next
		if !shown.Busy && !shown.Reading {
			shown.keep(self.on)
			return shown
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("%s: %v; the screen shows %s", what, ctx.Err(), shown)
		}
	}
}

// tried, for a button that must work.
func (self *userOpenScreen) pressed(ctx context.Context, t testing.TB, what string, press func()) *userOpenShown {
	t.Helper()
	shown := self.tried(ctx, t, what, press)
	if shown.Failed {
		t.Fatalf("%s failed; the screen shows %s", what, shown)
	}
	return shown
}

// Types `/open words` in the agent's session, or with exact taps a mention the app read as that path.
func (self *userOpenScreen) show(ctx context.Context, t testing.TB, words, agentId string, exact bool) *sidecar.FileCardResult {
	t.Helper()
	shown := self.pressed(ctx, t, "show "+words, func() { self.view.Show(words, agentId, exact) })
	if shown.Cards == nil || shown.Revision != nil {
		t.Fatalf("/open %s showed no cards: %s", words, shown)
	}
	return shown.Cards
}

// Types `/open words` for one file and answers its card.
func (self *userOpenScreen) card(ctx context.Context, t testing.TB, words, agentId string) *sidecar.FileCard {
	t.Helper()
	cards := self.show(ctx, t, words, agentId, false).Cards
	if len(cards) != 1 {
		t.Fatalf("/open %s showed %d cards: %s", words, len(cards), userOpenCards(cards))
	}
	return cards[0]
}

// Types `/open words` again until its one card satisfies done: what another device wrote reaches this one in its own time.
func (self *userOpenScreen) awaitCard(ctx context.Context, t testing.TB, words, agentId string, record *sidecar.SidecarRecord, vaultId sidecar.Id,
	done func(card *sidecar.FileCard) bool) *sidecar.FileCard {
	t.Helper()
	// each ask has its own time, so that a failure tells what the last one was answered
	limit, cancel := context.WithTimeout(ctx, self.settings.ShownTimeout)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := record.Reader().Sync(ctx, vaultId); err != nil && ctx.Err() == nil {
			t.Fatalf("read the vault beside %s: %v", words, err)
		}
		shown := self.tried(ctx, t, "show "+words, func() { self.view.Show(words, agentId, false) })
		if !shown.Failed && shown.Cards != nil && len(shown.Cards.Cards) == 1 && done(shown.Cards.Cards[0]) {
			return shown.Cards.Cards[0]
		}
		select {
		case <-tick.C:
		case <-limit.Done():
			cards := ""
			if shown.Cards != nil {
				cards = userOpenCards(shown.Cards.Cards)
			}
			t.Fatalf("/open %s never showed its card: %v; the screen shows %s%s", words, limit.Err(), shown, cards)
		}
	}
}

// Taps a card, which opens ur's editor on its file.
func (self *userOpenScreen) open(ctx context.Context, t testing.TB, card *sidecar.FileCard, draftId string) *userOpenShown {
	t.Helper()
	shown := self.pressed(ctx, t, "open "+card.Path, func() { self.view.Choose(card.Path, draftId) })
	if shown.Revision == nil || shown.Revision.Path != card.Path {
		t.Fatalf("a tap on %s opened no editor: %s", card.Path, shown)
	}
	return shown
}

// Puts text in the editor and presses Save.
func (self *userOpenScreen) save(ctx context.Context, t testing.TB, text string) *userOpenShown {
	t.Helper()
	return self.pressed(ctx, t, "save", func() {
		self.view.Edit(text, 0)
		self.view.Save("")
	})
}

// Leaves the editor, or the cards, for the session.
func (self *userOpenScreen) back(ctx context.Context, t testing.TB) {
	t.Helper()
	if shown := self.pressed(ctx, t, "go back", func() { self.view.Back(false) }); shown.Revision != nil {
		t.Fatalf("back left the editor open: %s", shown)
	}
}

// Cards in one line each, for a failure.
func userOpenCards(cards []*sidecar.FileCard) string {
	lines := strings.Builder{}
	for _, card := range cards {
		fmt.Fprintf(&lines, "\n  %+v", *card)
	}
	return lines.String()
}

// The lines the session shows of what the person did with files, from event from on.
func userOpenLinesOf(events []*sidecar.HarnessEvent, from int) []string {
	lines := []string{}
	for _, event := range events[from:] {
		if file := event.File(); file != nil {
			lines = append(lines, file.Line())
		}
	}
	return lines
}

// Waits until the session shows these lines and no other of its person's files, from event from on.
func (self *userParAgent) awaitFiles(t testing.TB, from int, lines ...string) {
	t.Helper()
	events := self.feed.await(t, strings.Join(lines, ", "), func(events []*sidecar.HarnessEvent) bool {
		return len(lines) <= len(userOpenLinesOf(events, from))
	})
	if shown := userOpenLinesOf(events, from); !slices.Equal(shown, lines) {
		t.Fatalf("%s's session shows %q, want %q", self.Name(), shown, lines)
	}
}

// A file the person opened, as the vault holds it.
type userOpenLink struct {
	writer []byte
	run    []byte
	agent  []byte
	link   *protocol.FileLink
}

// A file the person saved, as the vault holds it, with the content it was left at.
type userOpenChange struct {
	writer []byte
	repo   []byte
	path   *protocol.ChangedPath
	blob   *protocol.BlobBody
}

// Every file the person opened and every one she saved, as her second computer reads them from the vault, the oldest
// first. The devices' own records are out before.
func (self *userParDesk) filesOfPerson(ctx context.Context, t testing.TB, records ...*sidecar.SidecarRecord) ([]*userOpenLink, []*userOpenChange) {
	t.Helper()
	return readUserOpenFiles(ctx, t, self.reader, self.vaultId, records...)
}

// The same as any other device of hers reads them.
func readUserOpenFiles(ctx context.Context, t testing.TB, other *sidecar.SidecarRecord, vaultId sidecar.Id, records ...*sidecar.SidecarRecord) ([]*userOpenLink, []*userOpenChange) {
	t.Helper()
	for _, record := range records {
		userBot4Flush(ctx, t, record)
	}
	reader := other.Reader()
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("read the vault on the other device: %v", err)
	}
	links, changes := []*userOpenLink{}, []*userOpenChange{}
	for _, entry := range reader.Entries(vaultId) {
		header := entry.Header.Header
		if sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceApprover {
			continue
		}
		read := func(entry *sidecar.RecordReadEntry, body proto.Message) {
			t.Helper()
			if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || proto.Unmarshal(entry.Body, body) != nil {
				t.Fatalf("the other device cannot read a %s of the person's", entry.Kind())
			}
		}
		switch entry.Kind() {
		case sidecar.RecordKindToolCall:
			call := &protocol.ToolCallBody{}
			read(entry, call)
			for _, link := range call.GetLinks() {
				if call.GetToolName() != "open" || link.GetWho() != 1 || link.GetKind() != 7 || len(link.GetAgentId()) != 0 {
					t.Fatalf("the vault holds %+v as the person's own act", call)
				}
				links = append(links, &userOpenLink{writer: header.GetWriterSidecarId(), run: header.GetRunId(), agent: header.GetAgentId(), link: link})
			}
		case sidecar.RecordKindChange:
			change := &protocol.ChangeBody{}
			read(entry, change)
			for _, path := range change.GetPaths() {
				blobId, err := sidecar.IdFromBytes(path.GetBlobEntryId())
				if err != nil {
					t.Fatalf("the change of %s names no content: %v", path.GetPath(), err)
				}
				held, ok := reader.Entry(vaultId, blobId)
				if !ok {
					t.Fatalf("the vault holds no content of %s", path.GetPath())
				}
				blob := &protocol.BlobBody{}
				read(held, blob)
				changes = append(changes, &userOpenChange{writer: header.GetWriterSidecarId(), repo: change.GetRepoId(), path: path, blob: blob})
			}
		}
	}
	return links, changes
}

// A vault's change is the person's save that left path as text.
func (self *userOpenChange) check(t testing.TB, writer sidecar.Id, path, text string) {
	t.Helper()
	if !bytes.Equal(self.writer, writer.Bytes()) || self.path.GetPath() != path || self.path.GetAttribution() != 4 ||
		self.blob.GetPath() != path || self.blob.GetRedacted() || string(self.blob.GetContent()) != text {
		t.Fatalf("the vault holds the save of %s as %+v with %d bytes", path, self.path, len(self.blob.GetContent()))
	}
}

// The saves the agent's session holds, as the second computer reads its signed run, each with its one link.
func (self *userParAgent) savesInSession(ctx context.Context, t testing.TB) []*sidecar.SessionReadNode {
	t.Helper()
	userBot4Flush(ctx, t, self.machine.writer)
	desk := self.machine.desk
	view, err := desk.reader.SessionReader().Open(ctx, desk.vaultId, self.Run().Id())
	if err != nil {
		t.Fatalf("open %s's signed run on the second computer: %v", self.Name(), err)
	}
	saves := []*sidecar.SessionReadNode{}
	for _, node := range view.Nodes {
		if node.Body == nil || node.Body.GetType() != uint32(sidecar.SessionNodeFileEdit) {
			continue
		}
		if node.Invalid != nil {
			t.Fatalf("a save in %s's session does not verify: %v", self.Name(), node.Invalid)
		}
		if !strings.Contains(string(node.Body.GetItem()), "The person saved ") || strings.Contains(string(node.Body.GetItem()), "[sidecar]") {
			// what the agent is told of a save is a node of the same type
			continue
		}
		links := node.Body.GetLinks()
		if len(links) != 1 || links[0].GetKind() != 3 || links[0].GetWho() != 1 || len(links[0].GetAgentId()) != 0 {
			t.Fatalf("%s's session holds the person's save with the links %+v", self.Name(), links)
		}
		saves = append(saves, node)
	}
	return saves
}
