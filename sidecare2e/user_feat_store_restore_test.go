//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// An export read back in (§11.13.1's lost holder, D-EVS-81; §10.8's Recovery with every device gone).
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// An app whose own stores' logs run on clock, so a recovery's 72 h window there passes in a case's minutes.
func openFeatLogClockApp(clock *caseWorldClock) func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
	return func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings,
			func(core *sidecar.SidecarSettings) { core.Storage.SetLogClockForTest(clock) })
		if err != nil {
			t.Fatalf("open the app: %v", err)
		}
		hearCaseApp(t, app)
		return app
	}
}

// A repo of name an app makes, as its device's own.
func newFeatNotes(ctx context.Context, t testing.TB, world *userVariantWorld, run *userVariantRun, app *sdk.Sidecar, name string) *home3Store {
	t.Helper()
	repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
		app.GetEvs().CreateRepo("general", name, false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	userVariantResult(ctx, t, "name the repo", func(callback sdk.SidecarResultCallback) {
		app.GetEvs().SetRepoName(repoId, name, callback)
	})
	return &home3Store{world: world, run: run, repoId: repoId}
}

// Saves text as the repo's one note, and waits until the app shows it.
func saveFeatNote(ctx context.Context, t testing.TB, app *sdk.Sidecar, store *home3Store, text string) {
	t.Helper()
	userVariantResult(ctx, t, "save a note", func(callback sdk.SidecarResultCallback) {
		app.GetEvs().Write(store.repoId, "note.txt", []byte(text), "", callback)
	})
	store.awaitOpen(ctx, t, app, "note.txt", text)
}

// A phone lost with the one store its person had, and that store's export on a disk.
type featLostPhone struct {
	name string
	// the repo it held, the note last saved there, and the store
	notes  *home3Store
	first  string
	second string
	held   sidecar.StorageStoreRef
	// the export's disk, its files as the export left them, and the days it may be dated by
	disk       string
	exported   map[string][]byte
	exportedOn []time.Time
}

// Two versions of a note on the world's phone, which holds its own island, the export of it, and the phone gone.
func loseFeatPhone(ctx context.Context, t testing.TB, world *userVariantWorld, run *userVariantRun, privacy *userVariantPrivacy) *featLostPhone {
	t.Helper()
	app := world.Phone.app
	loss := &featLostPhone{
		name: privacy.Capture.CanaryText("the notes' name"), first: privacy.Capture.CanaryText("the lost phone's first note") + "\n", second: privacy.Capture.CanaryText("the lost phone's second note") + "\n",
		disk: t.TempDir(), exportedOn: []time.Time{time.Now().UTC()},
	}
	loss.notes = newFeatNotes(ctx, t, world, run, app, loss.name)
	saveFeatNote(ctx, t, app, loss.notes, loss.first)
	saveFeatNote(ctx, t, app, loss.notes, loss.second)
	_, loss.held = app.Core().StorageStoreRefs()
	if loss.held.Mode != sidecar.StorageModeIsland || len(loss.held.GenesisSha256) != sha256.Size {
		t.Fatalf("the phone keeps its notes in %+v", loss.held)
	}
	if words, done := exportUserHome6InApp(ctx, t, app, loss.disk); !done {
		t.Fatalf("the phone's export: %s", words)
	}
	loss.exported, loss.exportedOn = userDecFiles(t, loss.disk), append(loss.exportedOn, time.Now().UTC())
	if err := app.CloseAndWait(ctx); err != nil {
		t.Fatalf("lose the phone: %v", err)
	}
	return loss
}

// The notes as the shared close reads them from core, with what the new phone wrote on in them.
func (self *featLostPhone) caseFile(core *sidecar.Sidecar, since ...string) *caseRepoFile {
	return &caseRepoFile{
		repo: core.EvsClient().Repo(sidecar.Id(self.notes.repoId.Bytes())), path: "note.txt",
		versions: append(featVersions("phone", self.first, self.second), featVersions("new phone", since...)...),
	}
}

// Waits until the store in use holds as many versions of the note.
func (self *featLostPhone) awaitLanded(ctx context.Context, t testing.TB, core *sidecar.Sidecar, versionCount int) {
	t.Helper()
	repo := core.EvsClient().Repo(sidecar.Id(self.notes.repoId.Bytes()))
	awaitPassiveVaultT3(t, ctx, "the store to hold the note's last version", func(ctx context.Context) (bool, error) {
		history, err := repo.History(ctx, &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true})
		return err == nil && history.Whole && len(history.Versions) == versionCount, err
	})
}

// The names the export's copy may go by once both repos of the name stand.
func (self *featLostPhone) dated() []string {
	names := []string{}
	for _, day := range self.exportedOn {
		names = append(names, fmt.Sprintf("%s (export %d %s)", self.name, day.Day(), day.Format("Jan")))
	}
	return names
}

// Waits until app reads the export's copy by its date and other, the repo of the same name, by the name alone.
func (self *featLostPhone) awaitNames(ctx context.Context, t testing.TB, app *sdk.Sidecar, other *home3Store) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the new phone to read both repos' names", func(ctx context.Context) (bool, error) {
		return app.GetEvs().RepoName(other.repoId) == self.name && slices.Contains(self.dated(), app.GetEvs().RepoName(self.notes.repoId)), nil
	})
}

// The export's files as the export left them.
func (self *featLostPhone) expectExportKept(t testing.TB) {
	t.Helper()
	files := userDecFiles(t, self.disk)
	if len(files) != len(self.exported) {
		t.Errorf("reading the export in left %d files of %d", len(files), len(self.exported))
	}
	for name, content := range files {
		if !bytes.Equal(self.exported[name], content) {
			t.Errorf("reading the export in changed %s", name)
		}
	}
}

// Stops the job that gives a repo's names their new tokens before its first name, in the store an app of this process
// holds, until the answered call lets it go on. reached closes once the job stands there: the repo's head then lists
// both places its names stand in.
func holdFeatNamesMove(t testing.TB, repoId sidecar.Id) (reached <-chan struct{}, release func()) {
	t.Helper()
	stands, let := make(chan struct{}), make(chan struct{})
	stand, letOnce := sync.OnceFunc(func() { close(stands) }), sync.OnceFunc(func() { close(let) })
	sidecar.SetTestHooks(&sidecar.TestHooks{Barrier: func(name string, key string) {
		if name != evsservice.BarrierEntryReadBefore || !strings.HasPrefix(key, sidecar.EvsKeyId(repoId)+":") {
			return
		}
		// a save and a read take the same entries, on goroutines of their own
		stack := make([]byte, 16*1024)
		if !strings.Contains(string(stack[:runtime.Stack(stack, false)]), "evsservice.(*copyRun)") {
			return
		}
		stand()
		<-let
	}})
	t.Cleanup(func() {
		letOnce()
		sidecar.SetTestHooks(nil)
	})
	return stands, letOnce
}

// How long the restored store may take to come into use once its window has run, and the recovery to end there.
const featRestoreStep = 90 * time.Second

// Brings the export's files back into the storage that device has in use, as a person does who chooses everything. The store in use
// stays in use throughout. Nothing of the export is read before the 12 words, which open it beside that store 72 h after they
// were first typed there, by its own log's time. The page then lists its notes under the date they will go by, since meanwhile,
// a repo with a note since, has their name. Answers the page, still open, and what checks the store in use and what the opened
// store waits for.
func (self *featLostPhone) comesBack(ctx context.Context, t testing.TB, world *userVariantWorld, run *userVariantRun, clock *caseWorldClock, device *userSdkPhone, account *sdk.Api, meanwhile *home3Store, since string, words []byte) (back *exportBringPage, expect func(when string, waits string)) {
	t.Helper()
	_, inUse := device.app.Core().StorageStoreRefs()
	if len(inUse.GenesisSha256) != sha256.Size || bytes.Equal(inUse.GenesisSha256, self.held.GenesisSha256) {
		t.Fatalf("the new phone uses %+v", inUse)
	}
	expect = func(when string, waits string) {
		t.Helper()
		_, now := device.app.Core().StorageStoreRefs()
		if status := device.app.Core().StorageStatus(); status.Restored != waits || now.Mode != inUse.Mode || !bytes.Equal(now.GenesisSha256, inUse.GenesisSha256) {
			t.Fatalf("%s the export's store waits for %q, not %q, the store in use %+v", when, status.Restored, waits, now)
		}
	}
	back = openExportBringPage(world, account, device)
	if stateId := back.check(ctx, t, self.disk); stateId != sdk.SidecarStorageBringBackWords {
		back.close(t)
		t.Fatalf("the page read the export and stands at %q (%s)", stateId, back.shown.ErrorId)
	}
	shut := func(when string, waits string) {
		t.Helper()
		expect(when, waits)
		if self.notes.open(ctx, t, device.app, "note.txt").Ok {
			t.Fatalf("%s the new phone reads the lost one's notes", when)
		}
		meanwhile.awaitOpen(ctx, t, device.app, "note.txt", since)
	}
	shut("before any word was typed", sidecar.StorageRestoredWords)

	// the 12 words, and their 72 h
	admitsAt := back.begin(ctx, t, clock, words)
	shut("inside the window", sidecar.StorageRestoredWindow)
	if run.Chaos {
		back.reopen(ctx, t)
		run.AddFaults(1)
		back.await(ctx, t, "the page to go on waiting", func() bool { return back.shown.StateId == sdk.SidecarStorageBringBackLetIn })
		shut("opened again inside the window", sidecar.StorageRestoredWindow)
	}
	// the opened store's timers run on real time, so what the window leaves due runs as the app next opens
	clock.advanceTo(admitsAt.Add(time.Minute))
	back.reopen(ctx, t)
	back.opens(ctx, t, words)
	shut("before anything was chosen", sidecar.StorageRestoredWords)
	listed := false
	for _, row := range back.rows() {
		if row.Name == self.name {
			listed = row.StateId == sdk.SidecarStorageBringBackMissing && row.CanChoose && slices.Contains(self.dated(), row.AsName)
		}
	}
	if !listed {
		t.Fatalf("the page doesn't list the export's notes under their date: %+v", back.rows())
	}

	back.bringAll(ctx, t)
	back.seen(ctx, t)
	awaitPassiveVaultT3(t, ctx, "the export's store to go once its files are back", func(context.Context) (bool, error) {
		return device.app.Core().StorageStatus().Restored == "", nil
	})
	expect("once the files are back", "")
	return back, expect
}

// HOME-6's second step and START-5's lost devices, for a person whose one device was a phone: Sam exports the store his
// phone holds, and the phone is lost. His new phone has storage of its own by the time he brings the export's files back,
// and that storage stays the one in use: the lost store opens beside it, read by nobody until his 12 words ask it, and
// waits the 72 h window out by its own log's time. He then chooses all of it, and his notes come in with their history,
// beside a repo of the same name, dated by the export. All of it is there when the app next opens.
// TestE2eUserHome6Restore has the names' new tokens once a lost device is out.
func TestE2eUserHome6ExportComesBack(t *testing.T) {
	run := newUserVariantRun(t, "HOME-6", userVariantIsland)
	closing := newCaseClose(t, "HOME-6", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		clock := newCaseWorldClock(t, closing)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.OpenApp = openFeatLogClockApp(clock)
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 12*time.Minute)
		defer cancel()

		lost := world.Phone
		words := readUserStart5PrivateBindingInput(ctx, t, lost.app)
		defer clear(words)
		world.World.T3().Net().Capture().Forbid("recovery words", words)
		loss := loseFeatPhone(ctx, t, world, run, privacy)

		// the new phone, with storage and a repo of its own
		fresh := world.AddPhone(ctx, t)
		meanwhile := newFeatNotes(ctx, t, world, run, fresh.app, loss.name)
		since := privacy.Capture.CanaryText("the new phone's note") + "\n"
		saveFeatNote(ctx, t, fresh.app, meanwhile, since)
		account, signOut := openUserSdkAccountApi(ctx, t, world.Space, world.Credential)
		defer signOut()
		back, expect := loss.comesBack(ctx, t, world, run, clock, fresh, account, meanwhile, since, words)
		defer back.close(t)
		loss.notes.awaitOpen(ctx, t, fresh.app, "note.txt", loss.second)
		loss.awaitNames(ctx, t, fresh.app, meanwhile)
		third := privacy.Capture.CanaryText("the note after the loss") + "\n"
		saveFeatNote(ctx, t, fresh.app, loss.notes, third)
		loss.awaitLanded(ctx, t, fresh.app.Core(), 3)
		back.reopen(ctx, t)
		expect("opened again", "")
		loss.notes.shows(ctx, t, closing, "new phone", fresh.app, "note.txt", third)
		meanwhile.awaitOpen(ctx, t, fresh.app, "note.txt", since)

		// the export stayed as it was, sealed, and api holds nothing of either store
		loss.expectExportKept(t)
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d", tip)
		}
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, loss.disk)
		privacy.Check(ctx, t)
		core := fresh.app.Core()
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), community: true,
			// the lost phone's own log stayed in the export: here it only signed its notes
			deviceNames: map[sidecar.Id]string{core.Identity().SidecarId: "new phone"},
			signerNames: map[sidecar.Id]string{*loss.held.HolderId: "phone"},
			files: []*caseRepoFile{loss.caseFile(core, third),
				{repo: core.EvsClient().Repo(sidecar.Id(meanwhile.repoId.Bytes())), path: "note.txt", versions: featVersions("new phone", since)}},
			statements: []string{"repo_create by new phone", "repo_create by new phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Exports the store that device holds while its notes' names move, which is then a whole export and has both places they stand in,
// and once more after release, until they stand in one. reached and release are holdFeatNamesMove's, and a save after a device was
// taken out has begun the move. Answers the first export's folder.
func movesFeatNames(ctx context.Context, t testing.TB, world *userVariantWorld, device *userSdkPhone, notesId sidecar.Id, reached <-chan struct{}, release func()) (midway string) {
	t.Helper()
	select {
	case <-reached:
	case <-time.After(featRestoreStep):
		now, err := device.app.Core().EvsClient().Repo(notesId).PathEpochStatus(ctx, nil)
		t.Fatalf("the notes' names were given no new tokens after the removal: %+v, %v", now, err)
	}
	midway = t.TempDir()
	if words, done := exportUserHome6InApp(ctx, t, device.app, midway); !done {
		t.Fatalf("the export while the names move: %s", words)
	}
	mainId, err := device.app.Core().EvsClient().Repo(notesId).RefIdOf(ctx, sidecar.EvsMainRefName)
	if err != nil {
		t.Fatal(err)
	}
	exportedHead := func(dir string) *protocol.EvsHead {
		t.Helper()
		head, err := evsservice.ParseEvsHead(userDecFiles(t, dir)[userHome6Directory(t, dir)+"/head/"+sidecar.EvsKeyId(notesId)+"/"+sidecar.EvsKeyId(mainId)])
		if err != nil {
			t.Fatalf("the notes' head in the export: %v", err)
		}
		return head
	}
	if places := exportedHead(midway).GetPathEpoch(); len(places.GetSources()) == 0 {
		t.Errorf("the export was not made while the names move: %v", places)
	}
	// before the export is read: the page opens a copy of it in this process, whose own job the hold would stop too, and the copy
	// can't close until that ends
	release()
	if words, whole := checkUserHome6InApp(ctx, t, world, device, midway); !whole {
		t.Errorf("the export while the names move does not check whole: %s", words)
	}
	// the store's own answer, by an export made since: a device's status may show for minutes what evs's head cache held of
	// this version before the last names went over
	settling, settled := context.WithTimeout(ctx, featRestoreStep)
	defer settled()
	if err := s5Wait(settling, func() error {
		later := t.TempDir()
		if words, done := exportUserHome6InApp(ctx, t, device.app, later); !done {
			return fmt.Errorf("the export after it: %s", words)
		}
		if places := exportedHead(later).GetPathEpoch(); len(places.GetSources()) != 0 || places.GetCurrent() < 2 {
			return fmt.Errorf("they stand at %v", places)
		}
		return nil
	}); err != nil {
		t.Fatalf("the notes' names don't stand in one place again: %v\n%s", err, userVariantStacks("evsservice.(*copyRun)", "evsservice.RunPathEpochCopy"))
	}
	return midway
}

// HOME-6's second step for a person who has a store again by the time they find the export: Sam's phone is lost, his
// NAS holds the network's store now, and his new phone uses it. He brings the old phone's export back on the new phone.
// The NAS's store stays in use throughout; the 12 words open the export beside it, 72 h after they were first typed
// there, and its notes come in as he chooses them, beside the repo of the same name he keeps in the NAS's store, dated
// by the export. The NAS holds them from then on.
func TestE2eUserHome6ExportIntoTheStore(t *testing.T) {
	run := newUserVariantRun(t, "HOME-6", userVariantStore)
	closing := newCaseClose(t, "HOME-6", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		clock := newCaseWorldClock(t, closing)
		settings := home3Settings()
		settings.OpenApp = openFeatLogClockApp(clock)
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 12*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)

		lost := world.NewPhone(ctx, t)
		enrollUserSdkPhone(ctx, t, lost)
		world.startIsland(ctx, t, lost)
		words := readUserStart5PrivateBindingInput(ctx, t, lost.app)
		defer clear(words)
		world.World.T3().Net().Capture().Forbid("recovery words", words)
		loss := loseFeatPhone(ctx, t, world, run, privacy)

		world.OpenNas(ctx, t)
		fresh := world.AddPhone(ctx, t)
		meanwhile := newFeatNotes(ctx, t, world, run, fresh.app, loss.name)
		since := privacy.Capture.CanaryText("the note in the NAS's store") + "\n"
		saveFeatNote(ctx, t, fresh.app, meanwhile, since)
		if _, inUse := fresh.app.Core().StorageStoreRefs(); inUse.Mode != sidecar.StorageModeNetwork {
			t.Fatalf("the new phone uses %+v", inUse)
		}
		account, signOut := openUserSdkAccountApi(ctx, t, world.Space, world.Credential)
		defer signOut()
		back, expect := loss.comesBack(ctx, t, world, run, clock, fresh, account, meanwhile, since, words)
		defer back.close(t)
		loss.awaitNames(ctx, t, fresh.app, meanwhile)
		loss.notes.awaitOpen(ctx, t, fresh.app, "note.txt", loss.second)
		third := privacy.Capture.CanaryText("the note after the loss") + "\n"
		saveFeatNote(ctx, t, fresh.app, loss.notes, third)
		// in the NAS's store, not only on the phone, which keeps an edit until it was sent
		loss.awaitLanded(ctx, t, fresh.app.Core(), 3)
		awaitPassiveVaultT3(t, ctx, "the NAS to read both names", func(ctx context.Context) (bool, error) {
			listed, err := world.Nas.run(ctx, "evs", "name")
			if err != nil {
				return false, err
			}
			return strings.Contains(listed, meanwhile.repoId.String()+"  "+loss.name+"\n") && slices.ContainsFunc(loss.dated(), func(name string) bool {
				return strings.Contains(listed, loss.notes.repoId.String()+"  "+name+"\n")
			}), nil
		})
		back.reopen(ctx, t)
		expect("opened again", "")
		loss.notes.shows(ctx, t, closing, "new phone", fresh.app, "note.txt", third)
		meanwhile.awaitOpen(ctx, t, fresh.app, "note.txt", since)

		loss.expectExportKept(t)
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d", tip)
		}
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, loss.disk)
		privacy.Check(ctx, t)
		core := fresh.app.Core()
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{world.Nas.Binding.SidecarId: "nas", core.Identity().SidecarId: "new phone"},
			signerNames: map[sidecar.Id]string{*loss.held.HolderId: "phone"},
			files: []*caseRepoFile{loss.caseFile(core, third),
				{repo: core.EvsClient().Repo(sidecar.Id(meanwhile.repoId.Bytes())), path: "note.txt", versions: featVersions("new phone", since)}},
			statements: []string{"indexer_set by nas", "sidecar_admit by nas", "repo_create by new phone", "repo_create by new phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
