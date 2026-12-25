//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What OPEN-6 to OPEN-11 share: Dana's notes repo with its names index, the file editor as an app's screen drives it
// and as its calls answer, and the review of what she left open.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// The file every OPEN case from 6 on edits, and the copy a conflict makes of it.
const (
	open6Path     = "notes/123.md"
	open6CopyPath = "notes/123 (my copy).md"
)

// How a case waits for what an editor's screen owes.
type open6Settings struct {
	// The bound on what it owes at once.
	ShowTimeout time.Duration
	// The bound on what it owes at its next look for a store that was away, which it takes every minute.
	StoreTimeout time.Duration
}

// The values the cases run with.
func defaultOpen6Settings() *open6Settings {
	return &open6Settings{ShowTimeout: 30 * time.Second, StoreTimeout: 100 * time.Second}
}

// The general repo Dana's notes are in, and the address the network gives it.
type open6Notes struct {
	place *open6Case
	repo  *sidecar.EvsRepo
	url   string
}

// Makes the repo once the laptop's writes carry their names, so the index holds each file from its first version on,
// and waits until the phone can write it too.
func newOpen6Notes(ctx context.Context, t testing.TB, stack *userParStack, place *open6Case) *open6Notes {
	t.Helper()
	evs, err := stack.laptop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "both devices' format-2 admission", func(context.Context) (bool, error) {
		phone := stack.phone.app.Core().EvsClient()
		return evs.Format2Admitted() && phone != nil && phone.Format2Admitted(), nil
	})
	if err := stack.core.BindSearchWrites(evs); err != nil {
		t.Fatal(err)
	}
	repo, err := stack.team.CreateRepo(ctx, stack.laptop, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatal(err)
	}
	repoId := repo.RepoId()
	if _, err := stack.team.Grant(ctx, stack.laptop, repoId, stack.team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatal(err)
	}
	place.signed("repo_create by "+open6Laptop, "repo_grant by "+open6Laptop)
	awaitWorldRepoKeys(t, ctx, stack.world, stack.team.WorldNetwork, repoId)
	notes := &open6Notes{place: place, repo: repo, url: stack.core.EvsRepoRemotes(evs, map[sidecar.Id]protocol.RepoKind{repoId: protocol.RepoKind_REPO_KIND_GENERAL})[repoId].Url}
	if !strings.HasPrefix(notes.url, "ur://") {
		t.Fatalf("the notes repo has no address: %q", notes.url)
	}
	return notes
}

// The name every device opens a file of the repo by.
func (self *open6Notes) address(path string) string { return self.url + "/" + path }

// Commits text at path from the laptop, outside any editor, and answers the file's version.
func (self *open6Notes) write(ctx context.Context, t testing.TB, path, text string) uint64 {
	t.Helper()
	version := userProgramWrite(ctx, t, self.repo, path, []byte(text)).PathVersion
	self.place.wrote(self.repo, path, open6Laptop, text)
	return version
}

// Dana saved the file on device: its next version is hers there.
func (self *open6Notes) saved(path, device, text string) {
	self.place.savedTo(self.repo, path, device, text)
}

// Waits until a device that came to the repo after its key was made can read it, and holds the grant to write it, which
// comes to it by itself: until then the device's own check refuses what the store would serve.
func (self *open6Notes) awaitReader(ctx context.Context, t testing.TB, stack *userParStack, device string, core *sidecar.Sidecar) {
	t.Helper()
	notes := sidecar.AclResource{Kind: sidecar.AclResourceRepo, RepoId: self.repo.RepoId()}
	awaitPassiveVaultT3(t, ctx, "the grant of the notes on the "+device, func(context.Context) (bool, error) {
		engine := core.ConfigFollower().AclEngine()
		return engine != nil && engine.State() != nil &&
			engine.Check(sidecar.AclSidecarSubject(core.Identity().SidecarId), protocol.AclAction_ACL_ACTION_WRITE, notes, stack.clock.Now()).Allowed, nil
	})
	awaitPassiveVaultT3(t, ctx, "the notes' key on the "+device, func(ctx context.Context) (bool, error) {
		_, _, err := userProgramRead(ctx, core.EvsClient().Repo(self.repo.RepoId()), open6Path)
		if errors.Is(err, sidecar.ErrGkmUnavailable) || errors.Is(err, sidecar.ErrGkmKeyMissing) {
			return false, nil
		}
		return err == nil, err
	})
}

// What the store holds at path now, checked against its signature, and its version.
func (self *open6Notes) head(ctx context.Context, t testing.TB, path string) (string, *sidecar.EvsFileInfo) {
	t.Helper()
	data, signed, err := userProgramRead(ctx, self.repo, path)
	if err != nil || signed == nil {
		t.Fatalf("read %s from its repo: %v", path, err)
	}
	return string(data), signed
}

// Adds the plans numbered from one bound to the other beside the notes, a batch in each commit.
func (self *open6Notes) fill(ctx context.Context, t testing.TB, from, to int) {
	t.Helper()
	writes := []*sidecar.EvsPathWrite{}
	for number := from; number < to; number++ {
		text := fmt.Sprintf("Plan %03d of the studio.\n", number)
		writes = append(writes, &sidecar.EvsPathWrite{Path: fmt.Sprintf("notes/plan-%03d.md", number), Content: strings.NewReader(text)})
	}
	for batch := range slices.Chunk(writes, 100) {
		if result, err := self.repo.WritePaths(ctx, &sidecar.EvsWritePathsArgs{Writes: batch}); err != nil || len(result.PathVersions) != len(batch) {
			t.Fatalf("add %d plans to the notes: %v", len(batch), err)
		}
	}
}

// Fails unless the file is a new one with text: its one version has the number of the commit that made it, since a
// path's versions start past its ref's and never again from 1.
func (self *open6Notes) wantNew(ctx context.Context, t testing.TB, when, path, text string) uint64 {
	t.Helper()
	held, signed := self.head(ctx, t, path)
	if signed.Version != signed.CommitVersion || held != text {
		t.Errorf("%s, %s is at version %d of commit %d with %q, want a new file with %q", when, path, signed.Version, signed.CommitVersion, held, text)
	}
	return signed.Version
}

// Fails unless the file is at version with text.
func (self *open6Notes) want(ctx context.Context, t testing.TB, when, path string, version uint64, text string) {
	t.Helper()
	if held, signed := self.head(ctx, t, path); signed.Version != version || held != text {
		t.Errorf("%s, %s is at version %d with %q, want version %d with %q", when, path, signed.Version, held, version, text)
	}
}

// The file editor of one of Dana's devices, by the calls its screen makes.
type open6Files struct {
	device string
	app    *sdk.Sidecar
}

// Reads one of the sdk's JSON answers.
func open6Decode[T any](t testing.TB, what, raw string) *T {
	t.Helper()
	value := new(T)
	if err := json.Unmarshal([]byte(raw), value); err != nil {
		t.Fatalf("%s answered %q: %v", what, raw, err)
	}
	return value
}

// The cards of a path or of words.
func (self *open6Files) cards(t testing.TB, args sidecar.FileOpenArgs) (*sidecar.FileCardResult, error) {
	t.Helper()
	raw, err := self.app.Files().Card(string(userProgramJson(t, args)))
	if err != nil {
		return nil, err
	}
	cards := open6Decode[sidecar.FileCardResult](t, "the card on the "+self.device, raw)
	for _, card := range cards.Cards {
		open6Showed(self.device, open6CardShown, card.Path, card.ReadOnly, card.Preview)
	}
	return cards, nil
}

// Opens the one card of a path and then its file, as a tap on the card does.
func (self *open6Files) open(t testing.TB, args sidecar.FileOpenArgs) *sidecar.FileEditorResult {
	t.Helper()
	carded := args
	carded.DraftId, carded.Restore = "", false
	cards, err := self.cards(t, carded)
	if err != nil || len(cards.Cards) != 1 || cards.Cards[0].Path != args.Path {
		t.Fatalf("the %s has no one card for %s: %+v, %v", self.device, args.Path, cards, err)
	}
	raw, err := self.app.Files().Open(string(userProgramJson(t, args)))
	if err != nil {
		t.Fatalf("open %s on the %s: %v", args.Path, self.device, err)
	}
	opened := open6Decode[sidecar.FileEditorResult](t, "the editor on the "+self.device, raw)
	open6ShowedEditor(self.device, opened, opened.Text)
	return opened
}

// Saves text from an open editor, with the person's choice where the file changed meanwhile.
func (self *open6Files) save(t testing.TB, sessionId, text, choice string) *sidecar.FileEditorResult {
	t.Helper()
	raw, err := self.app.Files().Save(sessionId, text, choice)
	if err != nil {
		t.Fatalf("save on the %s with the choice %q: %v", self.device, choice, err)
	}
	saved := open6Decode[sidecar.FileEditorResult](t, "a save on the "+self.device, raw)
	open6ShowedEditor(self.device, saved, saved.Text)
	return saved
}

// Keeps text as the editor's draft.
func (self *open6Files) draft(t testing.TB, sessionId, text string) {
	t.Helper()
	if err := self.app.Files().Draft(sessionId, text); err != nil {
		t.Fatalf("keep a draft on the %s: %v", self.device, err)
	}
}

// What the open editor's session says of its file and of who waits on it, as the screen asks every few seconds.
func (self *open6Files) status(t testing.TB, sessionId string) *sidecar.FileEditorResult {
	t.Helper()
	raw, err := self.app.Files().Status(sessionId)
	if err != nil {
		t.Fatalf("ask after the editor on the %s: %v", self.device, err)
	}
	return open6Decode[sidecar.FileEditorResult](t, "the editor's status on the "+self.device, raw)
}

// Leaves the editor, whose draft stays.
func (self *open6Files) leave(t testing.TB, sessionId string) {
	t.Helper()
	if err := self.app.Files().Leave(sessionId); err != nil {
		t.Fatalf("leave the editor on the %s: %v", self.device, err)
	}
}

// The review of open work, as the device's screen shows it.
func (self *open6Files) review(t testing.TB) *sidecar.ThreadReview {
	t.Helper()
	raw, err := self.app.Threads().List()
	if err != nil {
		t.Fatalf("list the open work on the %s: %v", self.device, err)
	}
	return open6Decode[sidecar.ThreadReview](t, "the review on the "+self.device, raw)
}

// The one row titled title in a group of kind, or nil.
func open6Row(t testing.TB, review *sidecar.ThreadReview, kind, title string) *sidecar.ThreadReviewRow {
	t.Helper()
	var found *sidecar.ThreadReviewRow
	for _, group := range review.Groups {
		for _, row := range group.Rows {
			if group.Kind == kind && row.Title == title {
				if found != nil {
					t.Errorf("the review holds %q twice under %s", title, kind)
				}
				found = row
			}
		}
	}
	return found
}

// Waits until the device's indicator counts work, what other devices filed included.
func (self *open6Files) awaitWork(ctx context.Context, t testing.TB, stack *userParStack, work int) *sidecar.ThreadReview {
	t.Helper()
	var review *sidecar.ThreadReview
	counted := false
	defer func() {
		if !counted {
			t.Logf("the %s counts, want %d: %s", self.device, work, userProgramJson(t, review))
		}
	}()
	awaitPassiveVaultT3(t, ctx, "the count of open work on the "+self.device, func(ctx context.Context) (bool, error) {
		if err := errors.Join(stack.writer.Flush(ctx), stack.phoneRecord.Flush(ctx)); err != nil {
			return false, err
		}
		review = self.review(t)
		return review.Work == work, nil
	})
	counted = true
	for _, group := range review.Groups {
		for _, row := range group.Rows {
			open6Showed(self.device, open6WorkShown, group.Kind, row.Title, row.State)
		}
	}
	return review
}

// Previews a choice about one row and confirms what was shown.
func (self *open6Files) decide(t testing.TB, verb, id string) *sidecar.ThreadPreview {
	t.Helper()
	choice := string(userProgramJson(t, &sidecar.ThreadChoice{Verb: verb, Id: id}))
	threads := self.app.Threads()
	raw, err := threads.Preview(choice)
	if err != nil {
		t.Fatalf("preview %s on the %s: %v", verb, self.device, err)
	}
	preview := open6Decode[sidecar.ThreadPreview](t, "the preview of "+verb, raw)
	open6Showed(self.device, open6WorkShown, append([]string{preview.Title}, preview.Lines...)...)
	apply := map[string]func(string, string) error{sidecar.ThreadFinish: threads.Finish, sidecar.ThreadDrop: threads.Drop, sidecar.ThreadRestore: threads.Restore}[verb]
	if err := apply(choice, preview.Digest); err != nil {
		t.Fatalf("%s on the %s: %v", verb, self.device, err)
	}
	return preview
}

// A draft as the vault keeps it, sealed (DESIGN-COMPUTE.md §39.16).
type open6Held struct {
	Base    string `json:"base"`
	Edited  string `json:"edited"`
	Waiting bool   `json:"waiting"`
	Dropped int64  `json:"dropped_ms"`
}

// The draft's text in the person's vault, or false where the vault holds none.
func (self *userParStack) heldDraft(ctx context.Context, t testing.TB, draftId string) (string, *open6Held) {
	t.Helper()
	var data bytes.Buffer
	_, err := self.core.EvsClient().Repo(self.vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "drafts/" + draftId, Fresh: true}, &data)
	if err != nil {
		if refusal, ok := sidecar.EvsErrorOf(err); ok {
			t.Logf("the vault has no draft %s: %d %v", draftId, refusal.Status, err)
			return "", nil
		}
		t.Fatalf("read the draft %s from the vault: %v", draftId, err)
	}
	held := open6Decode[open6Held](t, "the draft in the vault", data.String())
	edited, err := base64.StdEncoding.DecodeString(held.Edited)
	if err != nil {
		t.Fatal(err)
	}
	return string(edited), held
}

// What the apps draw of the editor (sdk FileEditorSnapshot).
type open6View struct {
	Cards     *sidecar.FileCardResult   `json:"cards"`
	Revision  *sidecar.FileEditorResult `json:"revision"`
	Conflict  *sidecar.FileEditorResult `json:"conflict"`
	Text      string                    `json:"text"`
	Matches   int                       `json:"matches"`
	Waiter    string                    `json:"waiter"`
	Busy      bool                      `json:"busy"`
	Failed    bool                      `json:"failed"`
	Dirty     bool                      `json:"dirty"`
	Editable  bool                      `json:"editable"`
	CanSave   bool                      `json:"can_save"`
	CanExport bool                      `json:"can_export"`
}

// The file editor on an app's screen: the controller both apps draw, driven by what a person taps and
// types on it. The app asks it for a checkpoint every few seconds.
type open6Screen struct {
	settings *open6Settings
	device   string
	// the session the file is opened from, "" for none
	agent   string
	app     *sdk.Sidecar
	view    *sdk.FileEditorViewController
	changed chan struct{}
}

// The app's own check that the person is still signed in to this network.
type open6Member struct{}

// See sdk.FileEditorGuard.
func (self open6Member) VerifyFileMember() bool { return true }

// Tells the screen to draw again.
func (self *open6Screen) OnFileEditorChanged() {
	select {
	case self.changed <- struct{}{}:
	default:
	}
}

// Opens the editor's screen on the phone's app as it runs now. host is the platform's share sheet and folder picker.
func openOpen6Screen(t testing.TB, device string, phone *userSdkPhone, host sdk.SidecarFileHost) *open6Screen {
	t.Helper()
	screen := &open6Screen{settings: defaultOpen6Settings(), device: device, app: phone.app, view: phone.device.OpenFileEditorViewController(), changed: make(chan struct{}, 1)}
	if !phone.app.Files().AttachEditorWithHost(screen.view, open6Member{}, host) {
		t.Fatalf("the %s's app refused its file editor", device)
	}
	screen.view.AddListener(screen)
	screen.view.Start()
	return screen
}

// Waits within limit until the screen shows what holds asks for.
func (self *open6Screen) awaitWithin(ctx context.Context, t testing.TB, limit time.Duration, what string, holds func(*open6View) bool) *open6View {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		view := open6Decode[open6View](t, "the "+self.device+"'s editor", self.view.GetSnapshot().Json)
		if holds(view) {
			open6ShowedEditor(self.device, view.Revision, view.Text)
			return view
		}
		select {
		case <-self.changed:
		case <-ctx.Done():
			t.Fatalf("the %s's editor never showed %s: %v\n%s", self.device, what, ctx.Err(), self.view.GetSnapshot().Json)
		}
	}
}

// The same for what the editor owes at once.
func (self *open6Screen) await(ctx context.Context, t testing.TB, what string, holds func(*open6View) bool) *open6View {
	t.Helper()
	return self.awaitWithin(ctx, t, self.settings.ShowTimeout, what, holds)
}

// Waits for the last tap's work, and fails where the screen says it did not succeed.
func (self *open6Screen) settle(ctx context.Context, t testing.TB, what string) *open6View {
	t.Helper()
	view := self.await(ctx, t, "the end of "+what, func(view *open6View) bool { return !view.Busy })
	if view.Failed {
		t.Fatalf("%s failed on the %s: %+v", what, self.device, view)
	}
	return view
}

// Follows a link to the file: its card, then a tap on it. draftId picks one draft where there are several.
func (self *open6Screen) open(ctx context.Context, t testing.TB, address, draftId string) *open6View {
	t.Helper()
	self.view.Show(address, self.agent, true)
	view := self.await(ctx, t, "the end of the card of "+address, func(view *open6View) bool { return !view.Busy })
	if view.Failed {
		// the screen says only that it failed
		cards, err := (&open6Files{device: self.device, app: self.app}).cards(t, sidecar.FileOpenArgs{Path: address, AgentId: self.agent})
		t.Fatalf("the card of %s failed on the %s, whose app then answers %+v, %v", address, self.device, cards, err)
	}
	if view.Cards == nil || len(view.Cards.Cards) != 1 || view.Cards.Cards[0].Path != address {
		t.Fatalf("the %s shows no one card for %s: %+v", self.device, address, view.Cards)
	}
	self.view.Choose(address, draftId)
	view = self.settle(ctx, t, "opening "+address)
	if view.Revision == nil || view.Revision.Path != address {
		t.Fatalf("the %s's editor did not open %s: %+v", self.device, address, view.Revision)
	}
	return view
}

// Replaces the text shown, as typing leaves it.
func (self *open6Screen) edit(ctx context.Context, t testing.TB, text string) {
	t.Helper()
	self.await(ctx, t, "an editor that takes keys", func(view *open6View) bool { return view.Editable && !view.Busy })
	self.view.Edit(text, len(text))
	if view := self.settle(ctx, t, "typing"); view.Text != text || !view.Dirty || !view.CanSave {
		t.Fatalf("the %s's editor shows %q after typing %q", self.device, view.Text, text)
	}
}

// Taps Save, or one of a conflict's choices.
func (self *open6Screen) save(ctx context.Context, t testing.TB, choice string) *open6View {
	t.Helper()
	self.view.Save(choice)
	return self.settle(ctx, t, "a save with the choice "+choice)
}

// Leaves the editor by Back, which keeps the draft.
func (self *open6Screen) leave(ctx context.Context, t testing.TB) {
	t.Helper()
	self.view.Back(false)
	if view := self.settle(ctx, t, "leaving"); view.Revision != nil {
		t.Fatalf("the %s's editor is still open: %+v", self.device, view.Revision)
	}
}

// Ends the phone's app and opens it again on what the phone kept. between runs while it is closed.
func (self *userParStack) reopenPhone(ctx context.Context, t testing.TB, between func()) {
	t.Helper()
	if err := self.phone.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("end the phone's app: %v", err)
	}
	between()
	openOpen6App(ctx, t, self.phone)
	self.phoneRecord = userBot5ApprovalReplica(ctx, t, self.phone.app, self.laptop, self.vaultId)
}

// Opens an enrolled phone's app on what the phone kept, and waits until it reads and writes the network's files.
func openOpen6App(ctx context.Context, t testing.TB, phone *userSdkPhone) {
	t.Helper()
	phone.app = openUserSdkApp(t, phone)
	s12SdkResult(ctx, t, "unlock the phone's app again", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
	awaitPassiveVaultT3(t, ctx, "EVS and the network's policy on the phone's reopened app", func(context.Context) (bool, error) {
		core := phone.app.Core()
		evs, follower := core.EvsClient(), core.ConfigFollower()
		if evs == nil || !evs.Format2Admitted() || follower == nil {
			return false, nil
		}
		engine, _ := follower.StandingPolicy()
		return engine != nil && engine.State() != nil, nil
	})
}
