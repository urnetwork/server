//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// ur.io's files on a stack (DESIGN-COMPUTE 39.11, 39.13 to 39.20; CO-48): the page of a browser the person admitted finds
// her files, keeps the names it has room for and searches more, shows a card for a path and for a link in a run, and opens
// ur's own editor. What she saves there is hers byte for byte, a conflict waits for her choice, and what she shares or
// exports is recorded as what the browser did with it. The screen is the sdk's file editor in the page's Worker, asked
// as ur.io asks it (mmm's areas/bot/files; testdata/page/host.mjs), over the page's client and the key origin's frame. A
// case asks for it as:
//
//	self, ctx := openSitePageFiles(t, closing.join)
//	self.edits(ctx, t)
//	screen := self.page.Files(ctx, t, "chat", "show", "notes 123")
//	screen = self.page.Files(ctx, t, "chat", "choose", screen.cards()[0].Key)
//
// Each of the cases' steps on ur.io is one method, which needs none of the others: finds (FILE-9, step 2), edits (OPEN-1,
// step 4), keepsBoth (Take theirs, 39.16), shares (OPEN-10, step 3, and its Also) and savesLarge (STORE-3's memory of
// the browser's Worker).
//
// The run needs UR_E2E_PAGE as testdata/page/testbuild/build.sh fills it (container/README.md).

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	sitePageFilesNote = "notes/123.md"
	sitePageFilesLog  = "notes/measures.txt"
	sitePageFilesBig  = "notes/ledger.txt"
	// A picture, which opens in ur's editor in its own form (DESIGN-COMPUTE D-OPEN-4; owner decision 1593).
	sitePageFilesChart = "notes/chart.png"
	// A text that isn't UTF-8, which no one changes here: its card has Share and Export (DESIGN-COMPUTE 39.14).
	sitePageFilesLetter = "notes/letter.txt"
	// A record's destination of a file a browser downloaded.
	sitePageToDownload = 3
	// What a Worker's memory may grow by while it saves one file: its whole heap's budget (DESIGN 18.4), which the
	// uploads of owner decision 815 stay within.
	sitePageSaveByteCount = 64 * 1024 * 1024
)

// What ur.io's file screen shows: the view of the Worker's controller (sdk's FileEditorView), with the text the page has of it.
type sitePageFileScreen struct {
	*sdk.FileEditorView
	Text string `json:"text"`
	// A copy waits for what the browser did with it.
	Handoff bool `json:"handoff"`
	// The files the browser shared or downloaded in this act.
	Kept []*sitePageKeptFile `json:"-"`
}

// The cards on the screen.
func (self *sitePageFileScreen) cards() []*sdk.FileEditorCard {
	cards := []*sdk.FileEditorCard{}
	if self.Cards != nil {
		for index := range self.Cards.Len() {
			cards = append(cards, self.Cards.Get(index))
		}
	}
	return cards
}

// The one card on the screen, which is the file at address.
func (self *sitePageFileScreen) card(t testing.TB, address string) *sdk.FileEditorCard {
	t.Helper()
	cards := self.cards()
	if len(cards) != 1 || cards[0].Key != address {
		t.Fatalf("the page shows %s, want the one card of %s", self, address)
	}
	return cards[0]
}

// Whether the screen lists the file at address, as a card or a name.
func (self *sitePageFileScreen) lists(address string) bool {
	return slices.ContainsFunc(self.cards(), func(card *sdk.FileEditorCard) bool { return card.Path == address })
}

// What the screen says of where it did not look.
func (self *sitePageFileScreen) coverage() []string {
	coverage := []string{}
	if self.Coverage != nil {
		for index := range self.Coverage.Len() {
			coverage = append(coverage, self.Coverage.Get(index))
		}
	}
	return coverage
}

// Whether the conflict on screen shows words on a line of kind: removed is hers, added the other's.
func (self *sitePageFileScreen) asks(kind string, words string) bool {
	if self.Conflict == nil || self.Conflict.Changes == nil {
		return false
	}
	for index := range self.Conflict.Changes.Len() {
		if line := self.Conflict.Changes.Get(index); line.Kind == kind && strings.Contains(line.Text, words) {
			return true
		}
	}
	return false
}

// Short enough for a failure.
func (self *sitePageFileScreen) String() string {
	cards, file := []string{}, "none"
	for _, card := range self.cards() {
		cards = append(cards, fmt.Sprintf("%s: %+v", card.Key, *card))
	}
	if self.File != nil {
		file = fmt.Sprintf("%s of %s, read only %q", self.File.State, self.File.Path, self.File.ReadOnly)
	}
	return fmt.Sprintf("failed %q, %d cards %.900q, not looked in %q, %d repos away, file %s with %d characters, dirty %t, conflict %t", self.Failed, len(cards),
		cards, self.coverage(), self.AwayCount, file, len(self.Text), self.Dirty, self.Conflict != nil)
}

// A file the browser shared or downloaded for the page.
type sitePageKeptFile struct {
	// share or download
	How     string
	Name    string
	Type    string
	Content []byte
}

// One act on tab's file screen, whatever came of it.
func (self *sitePage) askFiles(ctx context.Context, t testing.TB, tab string, fields map[string]any) *sitePageFileScreen {
	t.Helper()
	answer := struct {
		View *sitePageFileScreen
		Kept []*sitePageKeptFile
	}{}
	raw := self.mustAsk(ctx, t, fmt.Sprint(fields["method"], " on the file screen"), map[string]any{"tab": tab, "files": fields})
	if err := json.Unmarshal(raw, &answer); err != nil || answer.View == nil || answer.View.FileEditorView == nil {
		t.Fatalf("%s's file screen answered %.400s: %v", tab, raw, err)
	}
	answer.View.Kept = answer.Kept
	return answer.View
}

// The person's act on tab's file screen, which must not fail: a method of host.mjs's FileScreen.
func (self *sitePage) Files(ctx context.Context, t testing.TB, tab string, method string, arguments ...any) *sitePageFileScreen {
	t.Helper()
	// an empty list for an act with nothing to say, which a nil slice is not in JSON
	screen := self.askFiles(ctx, t, tab, map[string]any{"method": method, "args": append([]any{}, arguments...)})
	if screen.Failed != "" {
		t.Fatalf("%s %.200v on %s's file screen: %s\n%s", method, arguments, tab, screen, self.diagnosis())
	}
	return screen
}

// What the person does with the browser's share sheet from now on: share, cancel, late (the first tap no longer
// counts), or empty for a browser with none.
func (self *sitePage) ShareSheet(ctx context.Context, t testing.TB, tab string, does string) {
	t.Helper()
	self.askFiles(ctx, t, tab, map[string]any{"sheet": does})
}

// Opens the file at address in tab's editor, as a tap on its card does.
func (self *sitePage) OpenFile(ctx context.Context, t testing.TB, tab string, address string, agent string) *sitePageFileScreen {
	t.Helper()
	self.Files(ctx, t, tab, "show", address, agent, true).card(t, address)
	opened := self.Files(ctx, t, tab, "choose", address)
	if opened.File == nil || opened.File.Path != address {
		t.Fatalf("%s opened %s for %s", tab, opened, address)
	}
	return opened
}

// The linear memory of tab's Worker, the most it ever took.
func (self *sitePage) WorkerByteCount(ctx context.Context, t testing.TB, tab string) int64 {
	t.Helper()
	answer := struct{ Memory int64 }{}
	raw := self.mustAsk(ctx, t, "read the Worker's memory", map[string]any{"tab": tab, "memory": true})
	if err := json.Unmarshal(raw, &answer); err != nil || answer.Memory == 0 {
		t.Fatalf("%s's Worker answers its memory as %s: %v", tab, raw, err)
	}
	return answer.Memory
}

// The network of a person at ur.io with a laptop and a phone, whose repos the phone made.
type sitePageFiles struct {
	*userSite3
	reader *sidecar.SidecarRecord
	// The entries that a file left sidecar's protection by, which a step read already.
	told map[sidecar.Id]bool
	// Her repos: two of names alone, and her notes.
	app, docs, notes *sitePageRepo
	// The texts of her notes' files by path, as the last step left them.
	texts map[string]string
}

// One of her repos, with the address every device names it by.
type sitePageRepo struct {
	id  sidecar.Id
	url string
}

// Her network, the page of a browser she admitted open on the tab "chat", and her repos, whose names the page has read.
// configure is what a case adds to its world, such as its close.
func openSitePageFiles(t testing.TB, configure ...func(settings *WorldSettings)) (*sitePageFiles, context.Context) {
	t.Helper()
	browser, _ := newUserSite3Models(t)
	settings, pageSettings := DefaultUserVariantSettings(userVariantHosted), DefaultSitePageSettings()
	settings.Configure = append(append(settings.Configure, admitSitePageOrigin), configure...)
	pageSettings.Model = browser
	// room for two of her three repos' names, as 600,000 paths would leave
	pageSettings.NamesByteCount = int64(userFile9RowByteCount(t) * userFile9Count * 5 / 2)
	self := &sitePageFiles{userSite3: &userSite3{browser: browser, keep: pageSettings.keepCredentials(settings)}, told: map[sidecar.Id]bool{}}
	self.userVariantWorld = newUserVariantWorld(t, settings)
	roots, err := os.ReadFile(self.Ingress.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	pageSettings.Roots = roots
	ctx, cancel := self.World.StepContext(t.Context(), 9*time.Minute)
	userVariantCleanup(t, cancel)
	self.awaitVault(ctx, t)
	self.reader = userBot4Record(t, self.Phone.app.Core())
	self.openPage(ctx, t, pageSettings)

	var chart bytes.Buffer
	if err := png.Encode(&chart, image.NewGray(image.Rect(0, 0, 4, 3))); err != nil {
		t.Fatal(err)
	}
	letter := []byte{0xff, 0xfe}
	for _, unit := range utf16.Encode([]rune("Grüße aus Köln\nBis bald\n")) {
		letter = binary.LittleEndian.AppendUint16(letter, unit)
	}
	self.texts = map[string]string{
		sitePageFilesNote:   strings.Join([]string{"# This week", "Buy oats and coffee", "Water the plants", "Call the printer on Friday.", "Fix the gate", "Oil the hinge"}, "\r\n") + "\r\n",
		sitePageFilesBig:    strings.Repeat("Paid the ferry, one crossing.\n", 4*1024*1024/30-40),
		sitePageFilesLog:    strings.Repeat(open10LogLine, 10*1024*1024/len(open10LogLine)+1),
		sitePageFilesChart:  chart.String(),
		sitePageFilesLetter: string(letter),
	}
	self.app = self.repo(ctx, t, userFile9Launch, nil)
	self.docs = self.repo(ctx, t, userFile9Handover, nil)
	self.notes = self.repo(ctx, t, userFile9Invoice, self.texts)
	// the page reads the repos made after it was admitted, and takes a name as another device writes it
	if err := self.page.await(ctx, func() bool {
		for _, repo := range []*sitePageRepo{self.app, self.docs, self.notes} {
			found := self.page.Request(ctx, t, "chat", sidecar.FilePageOpFind, map[string]any{"pattern": "*-000.md", "path": repo.url})
			view := struct{ Files *sidecar.FilePageView }{}
			found.into(t, &view)
			if !found.Ok || view.Files == nil || view.Files.Find == nil || len(view.Files.Find.Files) != 1 {
				return false
			}
		}
		return true
	}); err != nil {
		said := []string{}
		for _, asked := range []map[string]any{{"pattern": "*-000.md"}, {"pattern": "*-000.md", "path": self.app.url}, {"pattern": "*-000.md", "path": self.docs.url},
			{"pattern": "*-000.md", "path": self.notes.url}} {
			answer := self.page.Request(ctx, t, "chat", sidecar.FilePageOpFind, asked)
			said = append(said, fmt.Sprintf("%v: %.600s", asked, answer.raw))
		}
		t.Fatalf("the page does not find a file of each repo: %v\n%s\n%s", err, strings.Join(said, "\n"), self.page.diagnosis())
	}
	return self, ctx
}

// Has the world's own connect service take ur.io's key origin, as connect.yml's browser_origins does in an environment
// that opened its page Worker's socket (DESIGN 18.8's carrier row). It is off by default, and a page that is refused
// there hears no hint: while a tab of it is looked at it asks api every 15 s what moved (6.8's pages in place of hints).
func admitSitePageOrigin(settings *WorldSettings) {
	exchange := sidecart3.DefaultExchangeSettings()
	if settings.T3.Exchange != nil {
		copied := *settings.T3.Exchange
		exchange = &copied
	}
	handler := *exchange.Handler
	handler.SessionAdmissionOrigin.BrowserOrigins = []string{sitePageKeyOrigin}
	exchange.Handler = &handler
	settings.T3.Exchange = exchange
}

// Makes a repo on the phone, shares it with all her devices, and fills it in one save.
func (self *sitePageFiles) repo(ctx context.Context, t testing.TB, stem string, files map[string]string) *sitePageRepo {
	t.Helper()
	core := self.Phone.app.Core()
	repo, err := core.EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_GENERAL, Confirmed: true})
	if err != nil {
		t.Fatalf("make a repo on the phone: %v", err)
	}
	id, err := sdk.ParseId(repo.RepoId().String())
	if err != nil {
		t.Fatal(err)
	}
	self.Grant(ctx, t, id, self.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	writes := []*sidecar.EvsPathWrite{}
	for index := range userFile9Count {
		writes = append(writes, &sidecar.EvsPathWrite{Path: userFile9Path(stem, index), Content: strings.NewReader(fmt.Sprintf("Page %03d of it.\n", index))})
	}
	for path, text := range files {
		writes = append(writes, &sidecar.EvsPathWrite{Path: path, Content: strings.NewReader(text)})
	}
	if _, err := repo.WritePaths(ctx, &sidecar.EvsWritePathsArgs{Writes: writes}); err != nil {
		t.Fatalf("fill the repo of %s: %v", stem, err)
	}
	made := &sitePageRepo{id: repo.RepoId()}
	// a name on another device is one a person reads, never the network's id
	awaitPassiveVaultT3(t, ctx, "the phone's address of the repo", func(context.Context) (bool, error) {
		remote := core.EvsRepoRemotes(core.EvsClient(), map[sidecar.Id]protocol.RepoKind{made.id: protocol.RepoKind_REPO_KIND_GENERAL})[made.id]
		made.url = remote.Url
		return made.url != "" && !strings.Contains(made.url, self.NetworkId().String()), nil
	})
	return made
}

// The file at path as the phone reads it from the store, with who wrote it.
func (self *sitePageFiles) read(ctx context.Context, t testing.TB, repo *sitePageRepo, path string) (string, *sidecar.EvsFileInfo) {
	t.Helper()
	content := &bytes.Buffer{}
	info, err := self.Phone.app.Core().EvsClient().Repo(repo.id).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, Provenance: true, MaxByteCount: 16 * 1024 * 1024}, content)
	if err != nil {
		t.Fatalf("read %s on the phone: %v", path, err)
	}
	return content.String(), info
}

// Waits for the count files the page has shared or exported since the last call, and checks that each entry tells where
// it went and which version it was, and that none holds its text.
func (self *sitePageFiles) awaitTold(ctx context.Context, t testing.TB, repo *sitePageRepo, path, text string, version uint64, destinations ...uint32) {
	t.Helper()
	var fresh []*sidecar.RecordReadEntry
	awaitPassiveVaultT3(t, ctx, "the record of what left the browser", func(ctx context.Context) (bool, error) {
		reader := self.reader.Reader()
		if err := reader.Sync(ctx, self.vaultId); err != nil {
			return false, err
		}
		fresh = slices.DeleteFunc(reader.Entries(self.vaultId), func(entry *sidecar.RecordReadEntry) bool {
			return entry.Header == nil || entry.Kind() != sidecar.RecordKindDisclosure || self.told[entry.EntryId]
		})
		return len(destinations) <= len(fresh), nil
	})
	sum, went := sha256.Sum256([]byte(text)), []uint32{}
	for _, entry := range fresh {
		self.told[entry.EntryId] = true
		header, body := entry.Header.Header, &protocol.DisclosureBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatal(err)
		}
		went = append(went, body.GetDestination())
		link := body.GetFile()
		if sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceApprover || !bytes.Equal(header.GetWriterSidecarId(), self.pageId.Bytes()) ||
			body.GetAct() != sidecar.RecordDisclosureActFile || body.GetTarget() != "" {
			t.Errorf("a file that left the browser is recorded as %+v, %+v", header, body)
		}
		if link.GetKind() != open10Exported || link.GetWho() != 1 || len(link.GetAgentId()) != 0 || !bytes.Equal(link.GetRepoId(), repo.id.Bytes()) ||
			link.GetPath() != path || link.GetVersion() != version || !bytes.Equal(link.GetSha256(), sum[:]) {
			t.Errorf("the record links %+v, want %s at version %d", link, path, version)
		}
		if bytes.Contains(entry.Body, []byte(strings.TrimSpace(text[:min(len(text), 40)]))) {
			t.Errorf("the record of %s holds its text", path)
		}
	}
	if !slices.Equal(slices.Sorted(slices.Values(went)), slices.Sorted(slices.Values(destinations))) {
		t.Errorf("the record says %s went to %v, want %v", path, went, destinations)
	}
}

// Fails unless the browser did how with the whole of the file, once.
func checkSitePageKept(t testing.TB, what string, screen *sitePageFileScreen, how, name, text string) {
	t.Helper()
	if len(screen.Kept) != 1 || screen.Kept[0].How != how || screen.Kept[0].Name != name || string(screen.Kept[0].Content) != text {
		kept := []string{}
		for _, file := range screen.Kept {
			kept = append(kept, fmt.Sprintf("%s %s with %d bytes", file.How, file.Name, len(file.Content)))
		}
		t.Fatalf("%s left the browser as %q, want one %s of %s with %d bytes", what, kept, how, name, len(text))
	}
}

// What she finds on ur.io: the names of the repos she opened last stay there, and Search more brings the rest.
func (self *sitePageFiles) finds(ctx context.Context, t testing.TB) {
	t.Helper()
	page := self.page
	for _, first := range []string{self.docs.url + "/" + userFile9Path(userFile9Handover, 0), self.app.url + "/" + userFile9Path(userFile9Launch, 0)} {
		page.OpenFile(ctx, t, "chat", first, "")
		if left := page.Files(ctx, t, "chat", "back"); left.File != nil {
			t.Fatalf("Back left %s", left)
		}
	}
	page.Do(ctx, t, "chat", sidecar.FilePageOpFind, map[string]any{"pattern": "*-000.md"}, nil)
	const notSearched = "1 repo not searched in this browser: Search more"
	invoice := self.notes.url + "/" + userFile9Path(userFile9Invoice, 0)
	shown := page.Files(ctx, t, "chat", "show", "invoice-heron-000")
	if !slices.Contains(shown.coverage(), notSearched) || shown.AwayCount != 1 || shown.AwayLine != notSearched || !shown.CanSearchMore ||
		shown.lists(invoice) {
		t.Errorf("without the third repo's names the page shows %s", shown)
	}
	more := page.Files(ctx, t, "chat", "searchMore")
	if more.card(t, invoice).Name == "" || more.File != nil || more.Failed != "" || more.AwayCount != 0 || slices.Contains(more.coverage(), notSearched) {
		t.Errorf("Search more shows %s", more)
	}
	if all := page.Files(ctx, t, "chat", "showAll"); !all.NamesOnly || !all.lists(invoice) || all.AwayCount != 0 {
		t.Errorf("all names of the files Search more found are %s", all)
	}
	if card := page.Files(ctx, t, "chat", "choose", invoice); card.File != nil || card.NamesOnly || card.card(t, invoice).Path != invoice {
		t.Errorf("the name Search more found shows %s", card)
	}
	if found := page.Files(ctx, t, "chat", "choose", invoice); found.File == nil || found.File.Path != invoice {
		t.Errorf("the card Search more found opens %s", found)
	}
	page.Files(ctx, t, "chat", "back")
}

// Her note on ur.io: a run's link and `/open` lead to its card, ur's own editor saves what she writes with its line
// endings as they were, and a change from another device merges, or waits for her choice where both touched one line.
func (self *sitePageFiles) edits(ctx context.Context, t testing.TB) {
	t.Helper()
	page, browser := self.page, self.browser
	address, note := self.notes.url+"/"+sitePageFilesNote, self.texts[sitePageFilesNote]
	lines := strings.Split(note, "\r\n")

	// A run names the note, and its link leads to the note's card.
	if err := browser.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: "Which note has the printer?"}, Text: []string{"It is in " + address + " today."}}); err != nil {
		t.Fatal(err)
	}
	bot := page.NewAgent(ctx, t, "chat", "dana-notes")
	page.Prompt(ctx, t, "chat", bot, "Which note has the printer?")
	page.AwaitRest(ctx, t, "chat", bot)
	var mention *sidecar.FileMention
	if err := page.await(ctx, func() bool {
		view := struct{ Files *sidecar.FilePageView }{}
		page.Do(ctx, t, "chat", sidecar.FilePageOpMentions, map[string]any{"run": bot.Run}, &view)
		for _, link := range view.Files.Mentions {
			if link.Written == address {
				mention = link
			}
		}
		return mention != nil
	}); err != nil {
		t.Fatalf("the run's text links no file: %v\n%s", err, page.diagnosis())
	}
	page.Files(ctx, t, "chat", "show", mention.Written, bot.Agent, true).card(t, address)

	// `/open` shows the card, a tap opens ur's editor, and Save writes what she wrote, its line endings as they were.
	_, held := self.read(ctx, t, self.notes, sitePageFilesNote)
	card := page.Files(ctx, t, "chat", "show", address, bot.Agent).card(t, address)
	if card.Name != "123.md" || card.ByteCount != int64(len(note)) || card.Preview != strings.Join(lines[:5], "\n") || card.ReadOnly != "" || card.ChangedAtMillis != 1000*held.Time.Unix() {
		t.Errorf("the page's card is %+v", card)
	}
	opened := page.OpenFile(ctx, t, "chat", address, bot.Agent)
	text := strings.ReplaceAll(note, "\r\n", "\n")
	if !opened.Editable || opened.Text != text || opened.Dirty {
		t.Fatalf("the page's editor opened %s", opened)
	}
	retype := func(old, new string) {
		t.Helper()
		edited := strings.Replace(text, old, new, 1)
		if after := page.Files(ctx, t, "chat", "edit", edited, strings.Index(edited, new)); after.Text != edited || !after.Dirty {
			t.Fatalf("her edit left %s", after)
		}
		text = edited
	}
	retype("on Friday.", "on Thursday.")
	saved := page.Files(ctx, t, "chat", "save")
	wanted := strings.ReplaceAll(text, "\n", "\r\n")
	if saved.File == nil || saved.File.State != sidecar.HarnessFileSaved || saved.File.ChangedById != sdk.FileEditorByYou || saved.Text != text || saved.Dirty || saved.Conflict != nil {
		t.Fatalf("Save answered %s", saved)
	}
	body, info := self.read(ctx, t, self.notes, sitePageFilesNote)
	if body != wanted || info.Version != held.Version+1 || info.SignerSidecarId != self.pageId || info.Provenance == nil || info.Provenance.AgentId != nil || info.Provenance.Tainted {
		t.Fatalf("the store holds %q at %+v, provenance %+v", body, info, info.Provenance)
	}
	// the run says so, with the new version's number and the one line that changed
	page.AwaitEvent(ctx, t, "her save in the run", func(event *sitePageEvent) bool {
		told := &sidecar.HarnessEvent{}
		return event.Tab == "chat" && event.Agent == bot.Agent && event.Type == string(sidecar.HarnessEventFile) && json.Unmarshal(event.Raw, told) == nil && told.File() != nil &&
			told.File().Line() == fmt.Sprintf("Saved %s · version %d · +1 −1", sitePageFilesNote, held.Version+1)
	})
	var links []*userOpenLink
	var changes []*userOpenChange
	awaitPassiveVaultT3(t, ctx, "the page's record of the save", func(ctx context.Context) (bool, error) {
		links, changes = readUserOpenFiles(ctx, t, self.reader, self.vaultId)
		return len(changes) != 0, nil
	})
	if len(changes) != 1 {
		t.Fatalf("the vault holds %d saves of hers", len(changes))
	}
	changes[0].check(t, self.pageId, sitePageFilesNote, wanted)
	if !slices.ContainsFunc(links, func(link *userOpenLink) bool {
		run, err := sidecar.ParseId(bot.Run)
		return err == nil && bytes.Equal(link.run, run.Bytes()) && link.link.GetPath() == sitePageFilesNote && link.link.GetVersion() == held.Version &&
			bytes.Equal(link.writer, self.pageId.Bytes())
	}) {
		t.Errorf("the vault does not hold her open in the page's session among %d", len(links))
	}

	// Another device changed the same line, so Save asks, and Keep mine keeps hers over it.
	retype("Water the plants", "Water the ferns")
	theirs := strings.Replace(wanted, "Water the plants", "Water the roses", 1)
	version := writeUserOpen(ctx, t, self.Phone.app.Core(), self.notes.id, sitePageFilesNote, theirs, info.Version)
	asked := page.Files(ctx, t, "chat", "save")
	if !asked.asks("removed", "Water the ferns") || !asked.asks("added", "Water the roses") || asked.Editable {
		t.Fatalf("over the phone's change Save answered %s", asked)
	}
	if body, _ := self.read(ctx, t, self.notes, sitePageFilesNote); body != theirs {
		t.Fatalf("before she chose the store holds %q", body)
	}
	mine := page.Files(ctx, t, "chat", "save", "mine")
	wanted = strings.ReplaceAll(text, "\n", "\r\n")
	if body, info = self.read(ctx, t, self.notes, sitePageFilesNote); mine.Conflict != nil || body != wanted || info.Version != version+1 {
		t.Fatalf("Keep mine answered %s, and the store holds %q at %d", mine, body, info.Version)
	}

	// Changes apart from each other merge without asking.
	retype("Oil the hinge", "Oil both hinges")
	writeUserOpen(ctx, t, self.Phone.app.Core(), self.notes.id, sitePageFilesNote, strings.Replace(wanted, "# This week", "# Next week", 1), info.Version)
	merged := page.Files(ctx, t, "chat", "save")
	text = strings.Replace(text, "# This week", "# Next week", 1)
	wanted = strings.ReplaceAll(text, "\n", "\r\n")
	if body, info = self.read(ctx, t, self.notes, sitePageFilesNote); merged.File == nil || merged.File.State != "merged" || merged.Text != text || body != wanted {
		t.Fatalf("the merge answered %s, and the store holds %q", merged, body)
	}
	self.texts[sitePageFilesNote] = wanted
	page.Files(ctx, t, "chat", "back")
}

// Take theirs opens the other version and keeps her text as a draft, which nothing she types or saves next in the same
// editor writes over. She finds it on the note's card and drops it.
func (self *sitePageFiles) keepsBoth(ctx context.Context, t testing.TB) {
	t.Helper()
	page, address := self.page, self.notes.url+"/"+sitePageFilesNote
	held, info := self.read(ctx, t, self.notes, sitePageFilesNote)
	mine := strings.Replace(page.OpenFile(ctx, t, "chat", address, "").Text, "Fix the gate", "Fix the north gate", 1)
	page.Files(ctx, t, "chat", "edit", mine, 0)
	theirs := strings.Replace(held, "Fix the gate", "Paint the gate", 1)
	version := writeUserOpen(ctx, t, self.Phone.app.Core(), self.notes.id, sitePageFilesNote, theirs, info.Version)
	if asked := page.Files(ctx, t, "chat", "save"); asked.Conflict == nil {
		t.Fatalf("over the phone's change Save answered %s", asked)
	}
	took := page.Files(ctx, t, "chat", "save", "theirs")
	if took.Conflict != nil || took.Dirty || took.Text != strings.ReplaceAll(theirs, "\r\n", "\n") {
		t.Fatalf("Take theirs answered %s", took)
	}
	next := strings.Replace(took.Text, "Buy oats", "Buy rye", 1)
	page.Files(ctx, t, "chat", "edit", next, 0)
	page.Files(ctx, t, "chat", "save")
	wanted := strings.ReplaceAll(next, "\n", "\r\n")
	if body, info := self.read(ctx, t, self.notes, sitePageFilesNote); body != wanted || info.Version != version+1 {
		t.Fatalf("after Take theirs and one more edit the store holds %q at %d", body, info.Version)
	}
	self.texts[sitePageFilesNote] = wanted
	page.Files(ctx, t, "chat", "back")
	drafts := func() []string {
		t.Helper()
		ids, held := []string{}, page.Files(ctx, t, "chat", "show", address, "", true).card(t, address).DraftIds
		if held != nil {
			for index := range held.Len() {
				ids = append(ids, held.Get(index))
			}
		}
		return ids
	}
	left := drafts()
	if len(left) != 1 {
		t.Fatalf("Take theirs left her %d drafts, want her own text as one", len(left))
	}
	if kept := page.Files(ctx, t, "chat", "choose", address, left[0]); kept.Text != mine || !kept.Dirty {
		t.Fatalf("the draft Take theirs kept is %s", kept)
	}
	page.Files(ctx, t, "chat", "back", true)
	if left = drafts(); len(left) != 0 {
		t.Errorf("the draft she dropped is still on the card: %q", left)
	}
}

// What leaves ur.io by her own act: Share opens the browser's sheet where it has one and downloads otherwise, a sheet
// she closes sends nothing, and a file too large to edit leaves the same way. The record says what the browser did.
func (self *sitePageFiles) shares(ctx context.Context, t testing.TB) {
	t.Helper()
	page := self.page
	address, wanted := self.notes.url+"/"+sitePageFilesNote, self.texts[sitePageFilesNote]
	_, info := self.read(ctx, t, self.notes, sitePageFilesNote)
	if opened := page.OpenFile(ctx, t, "chat", address, ""); opened.Text != strings.ReplaceAll(wanted, "\r\n", "\n") {
		t.Fatalf("the page's editor opened %s", opened)
	}
	page.ShareSheet(ctx, t, "chat", "cancel")
	if closed := page.Files(ctx, t, "chat", "export", true); len(closed.Kept) != 0 || closed.Handoff || !closed.CanExport {
		t.Errorf("a closed sheet left %s with %d files", closed, len(closed.Kept))
	}
	page.ShareSheet(ctx, t, "chat", "late")
	if waits := page.Files(ctx, t, "chat", "export", true); !waits.Handoff || len(waits.Kept) != 0 {
		t.Errorf("a tap that no longer counts left %s with %d files", waits, len(waits.Kept))
	}
	checkSitePageKept(t, "Share", page.Files(ctx, t, "chat", "finishShare"), "share", "123.md", wanted)
	page.ShareSheet(ctx, t, "chat", "")
	checkSitePageKept(t, "Share with no sheet", page.Files(ctx, t, "chat", "export", true), "download", "123.md", wanted)
	checkSitePageKept(t, "Export", page.Files(ctx, t, "chat", "export", false), "download", "123.md", wanted)
	self.awaitTold(ctx, t, self.notes, sitePageFilesNote, wanted, info.Version, open10ToSheet, sitePageToDownload, sitePageToDownload)
	page.Files(ctx, t, "chat", "back")

	log := self.texts[sitePageFilesLog]
	if opened := page.OpenFile(ctx, t, "chat", self.notes.url+"/"+sitePageFilesLog, ""); opened.Editable || opened.File.ReadOnly != userOpenPastLimit || opened.Text != log {
		t.Fatalf("the page opened the log as %s", opened)
	}
	_, held := self.read(ctx, t, self.notes, sitePageFilesLog)
	checkSitePageKept(t, "Export of the log", page.Files(ctx, t, "chat", "export", false), "download", "measures.txt", log)
	self.awaitTold(ctx, t, self.notes, sitePageFilesLog, log, held.Version, sitePageToDownload)
	page.Files(ctx, t, "chat", "back")

	// A text that isn't UTF-8 leaves from its card, and no editor stays open for it.
	letter, words := self.notes.url+"/"+sitePageFilesLetter, self.texts[sitePageFilesLetter]
	_, posted := self.read(ctx, t, self.notes, sitePageFilesLetter)
	if card := page.Files(ctx, t, "chat", "show", letter, "", true).card(t, letter); !card.HandOver || card.ReadOnly != userOpenNotUtf8 {
		t.Fatalf("the letter's card is %+v", card)
	}
	page.ShareSheet(ctx, t, "chat", "share")
	checkSitePageKept(t, "Share from the card", page.Files(ctx, t, "chat", "handOver", letter, true), "share", "letter.txt", words)
	left := page.Files(ctx, t, "chat", "handOver", letter, false)
	checkSitePageKept(t, "Export from the card", left, "download", "letter.txt", words)
	if left.File != nil || left.Handoff || !left.lists(letter) {
		t.Errorf("the letter left an editor behind: %s", left)
	}
	self.awaitTold(ctx, t, self.notes, sitePageFilesLetter, words, posted.Version, open10ToSheet, sitePageToDownload)

	// A picture opens in its own form, and leaves whole from the editor's menu.
	chart, picture := self.notes.url+"/"+sitePageFilesChart, self.texts[sitePageFilesChart]
	_, drawn := self.read(ctx, t, self.notes, sitePageFilesChart)
	if card := page.Files(ctx, t, "chat", "show", chart, "", true).card(t, chart); card.HandOver || card.Kind != "image/png" || card.ReadOnly != "" {
		t.Fatalf("the picture's card is %+v", card)
	}
	opened := page.Files(ctx, t, "chat", "choose", chart)
	if opened.File == nil || opened.File.Path != chart || opened.File.ReadOnly != "" || opened.Document == nil || opened.Document.ReadOnlyId != "" ||
		opened.Document.KindId != sdk.FileDocumentPicture || opened.Document.ShowsId != sdk.FileDocumentShowsPicture {
		t.Fatalf("the page opened the picture as %s, its document %+v", opened, opened.Document)
	}
	if shown := opened.Document.Picture; shown == nil || shown.FormatId != "png" || shown.Width != 4 || shown.Height != 3 {
		t.Errorf("the page draws the picture as %+v", shown)
	}
	checkSitePageKept(t, "Share of the picture", page.Files(ctx, t, "chat", "export", true), "share", "chart.png", picture)
	checkSitePageKept(t, "Export of the picture", page.Files(ctx, t, "chat", "export", false), "download", "chart.png", picture)
	self.awaitTold(ctx, t, self.notes, sitePageFilesChart, picture, drawn.Version, open10ToSheet, sitePageToDownload)
	page.Files(ctx, t, "chat", "back")
}

// ur.io's Worker saves a file as large as its editor takes within its heap's budget (owner decision 815).
func (self *sitePageFiles) savesLarge(ctx context.Context, t testing.TB) {
	t.Helper()
	page, big := self.page, self.texts[sitePageFilesBig]
	ledger := self.notes.url + "/" + sitePageFilesBig
	if opened := page.OpenFile(ctx, t, "chat", ledger, ""); !opened.Editable || opened.Text != big {
		t.Fatalf("the page opened the ledger as %s", opened)
	}
	before := page.WorkerByteCount(ctx, t, "chat")
	edited := strings.Replace(big, "one crossing", "two crossings", 1)
	page.Files(ctx, t, "chat", "edit", edited, 0)
	if saved := page.Files(ctx, t, "chat", "save"); saved.File == nil || saved.File.State != sidecar.HarnessFileSaved || saved.Dirty {
		t.Fatalf("the ledger's Save answered %s", saved)
	}
	grown := page.WorkerByteCount(ctx, t, "chat") - before
	t.Logf("saving %d bytes grew the Worker's memory by %d bytes from %d", len(edited), grown, before)
	if sitePageSaveByteCount < grown {
		t.Errorf("saving %d bytes grew the Worker's memory by %d bytes, past %d", len(edited), grown, sitePageSaveByteCount)
	}
	if body, _ := self.read(ctx, t, self.notes, sitePageFilesBig); body != edited {
		t.Errorf("the store holds %d bytes of the ledger, want %d", len(body), len(edited))
	}
	page.Files(ctx, t, "chat", "back")
	self.texts[sitePageFilesBig] = edited
}

// See the file's comment.
func TestE2eSitePageFiles(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		self, ctx := openSitePageFiles(t)
		page, address := self.page, self.notes.url+"/"+sitePageFilesNote
		self.finds(ctx, t)
		self.edits(ctx, t)
		self.keepsBoth(ctx, t)
		self.shares(ctx, t)
		self.savesLarge(ctx, t)

		// Another tab has none of it, and the page keeps its keys to itself. A browser she takes out reads no more file.
		page.Open(ctx, t, "second")
		if refused := page.Request(ctx, t, "second", sidecar.FilePageOpCard, map[string]any{"path": address}); refused.Ok || refused.Code != "unavailable" {
			t.Errorf("a tab that does not hold the network answered %s", refused.raw)
		}
		self.keep(page)
		page.RequireNoKey(ctx, t)
		revoking := self.Laptop.Terminal(ctx, t, "devices", "revoke", self.pageId.String())
		revoking.AnswerOrdinaryRemoval()
		revoking.Await("Revoke it?")
		revoking.Answer("yes")
		revoking.Finish()
		if err := page.await(ctx, func() bool {
			return !page.Request(ctx, t, "chat", sidecar.FilePageOpCard, map[string]any{"path": address}).Ok
		}); err != nil {
			t.Errorf("a browser she revoked still shows her files: %v\n%s", err, page.diagnosis())
		}
	})
}
