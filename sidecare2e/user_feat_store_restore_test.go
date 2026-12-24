//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// An export read back in (§11.13.1's lost holder, D-EVS-81; §10.8's Recovery with every device gone).
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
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
func holdFeatNamesMove(t testing.TB, repoId sidecar.Id) (reached <-chan struct{}, release func(), trace func() string) {
	t.Helper()
	stands, let := make(chan struct{}), make(chan struct{})
	stand, letOnce := sync.OnceFunc(func() { close(stands) }), sync.OnceFunc(func() { close(let) })
	begun, steps := time.Now(), []string{}
	var stepsLock sync.Mutex
	sidecar.SetTestHooks(&sidecar.TestHooks{Barrier: func(name string, key string) {
		if !strings.HasPrefix(key, sidecar.EvsKeyId(repoId)+":") {
			return
		}
		// a save and a read take the same entries, on goroutines of their own
		stack := make([]byte, 16<<10)
		if !strings.Contains(string(stack[:runtime.Stack(stack, false)]), "evsservice.(*copyRun)") {
			return
		}
		func() {
			stepsLock.Lock()
			defer stepsLock.Unlock()
			steps = append(steps, fmt.Sprintf("%dms %s", time.Since(begun).Milliseconds(), name))
		}()
		if name != evsservice.BarrierEntryReadBefore {
			return
		}
		stand()
		<-let
	}})
	t.Cleanup(func() {
		letOnce()
		sidecar.SetTestHooks(nil)
	})
	return stands, letOnce, func() string {
		stepsLock.Lock()
		defer stepsLock.Unlock()
		return fmt.Sprintf("%dms now\n%s", time.Since(begun).Milliseconds(), strings.Join(steps, "\n"))
	}
}

// Reads a file of repo whole. A read that gives nothing for featReadStep ends, and its error holds where it stood.
func featReadOrStacks(parent context.Context, repo *sidecar.EvsRepo, args *sidecar.EvsReadArgs) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	defer time.AfterFunc(featReadStep, func() {
		cancel(fmt.Errorf("a read of %s gave nothing for %s:\n%s", args.Path, featReadStep, userVariantStacks("sidecar.(*EvsRepo).")))
	}).Stop()
	if _, err := repo.ReadHead(ctx, args, io.Discard); err != nil {
		return cmp.Or(context.Cause(ctx), err)
	}
	return nil
}

// How long one read of a small file on the device's own store may take before a case calls it stuck.
const featReadStep = 20 * time.Second

// How long the restored store may take to come into use once its window has run, and the recovery to end there.
const featRestoreStep = 90 * time.Second

// HOME-6's second step and START-5's lost devices, for a person whose one device was a phone: Sam exports the store his
// phone holds, and the phone is lost. His new phone keeps storage of its own by the time he imports the export: the
// lost store opens beside it, read by nobody until his 12 words ask it, waits the 72 h window out by its own log's
// time, and is then the store in use, his notes in it with their history. What he kept on the new phone meanwhile
// moves in with the wizard, a repo of the same name beside the one from the export, which then goes by the export's
// date, and all of it is there when the app next opens. He takes the lost phone away, which gives every name in his
// notes a token the lost phone cannot tell, and an export he makes in the middle of that is a whole one.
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
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		capture := world.World.T3().Net().Capture()

		lost := world.Phone
		words := readUserStart5PrivateBindingInput(ctx, t, lost.app)
		defer clear(words)
		capture.Forbid("recovery words", words)
		loss := loseFeatPhone(ctx, t, world, run, privacy)
		notes, held, disk, second := loss.notes, loss.held, loss.disk, loss.second
		repo := func(app *sdk.Sidecar) *home3Store { return newFeatNotes(ctx, t, world, run, app, loss.name) }
		save := func(app *sdk.Sidecar, store *home3Store, text string) { saveFeatNote(ctx, t, app, store, text) }

		// the new phone, with storage and a repo of its own
		fresh := world.AddPhone(ctx, t)
		meanwhile := repo(fresh.app)
		since := privacy.Capture.CanaryText("the new phone's note") + "\n"
		save(fresh.app, meanwhile, since)
		inUse := func() []byte {
			_, inUse := fresh.app.Core().StorageStoreRefs()
			return inUse.GenesisSha256
		}
		expect := func(when string, waits string) {
			t.Helper()
			if status := fresh.app.Core().StorageStatus(); status.Restored != waits || bytes.Equal(inUse(), held.GenesisSha256) {
				t.Fatalf("%s the restored store waits for %q, not %q, in use %t", when, status.Restored, waits, bytes.Equal(inUse(), held.GenesisSha256))
			}
		}
		if result := userDecAnswer(ctx, t, "import the export", func(callback sdk.SidecarResultCallback) { fresh.app.Storage().Import(disk, callback) }); !result.Ok ||
			result.Value != sidecar.StorageRestoredWords {
			t.Fatalf("the import: %+v", result)
		}
		expect("once imported", sidecar.StorageRestoredWords)
		meanwhile.awaitOpen(ctx, t, fresh.app, "note.txt", since)
		if notes.open(ctx, t, fresh.app, "note.txt").Ok {
			t.Fatal("the new phone reads the lost one's notes before any word was typed")
		}

		// the 12 words
		filed := clock.Now()
		pending := submitUserStart5RecoveryInput(ctx, t, capture, fresh.app, words)
		deadline := time.UnixMilli(pending.ActivatesAfterMillis)
		if pending.Phase != sdk.SidecarRecoveryPhasePending || pending.Ok || pending.Code != "" || !pending.Proposal || len(pending.StatementId) != sha256.Size ||
			deadline.Before(filed.Add(72*time.Hour-time.Minute)) || deadline.After(clock.Now().Add(72*time.Hour+time.Minute)) {
			t.Fatalf("the words started no 72 h window: %+v, filed %v", pending, filed)
		}
		expect("inside the window", sidecar.StorageRestoredWindow)

		// the restored store's timers run on real time, so what the window leaves due runs as the app next opens
		reopen := func() {
			t.Helper()
			if err := fresh.app.CloseAndWait(ctx); err != nil {
				t.Fatalf("close the app: %v", err)
			}
			fresh.app = settings.OpenApp(t, fresh)
			s12SdkResult(ctx, t, "unlock the new phone", func(callback sdk.SidecarResultCallback) { fresh.app.Unlock("", callback) })
			awaitUserSdkState(ctx, t, fresh.app, sidecar.SidecarStateOnline, "")
		}
		if run.Chaos {
			reopen()
			run.AddFaults(1)
			expect("opened again inside the window", sidecar.StorageRestoredWindow)
		}
		clock.advanceTo(deadline.Add(time.Minute))
		reopen()
		stepped, end := context.WithTimeout(ctx, featRestoreStep)
		defer end()
		if err := s5Wait(stepped, func() error {
			fresh.app.Core().RefreshStoreJoin()
			if !bytes.Equal(inUse(), held.GenesisSha256) {
				return fmt.Errorf("the store in use is another: %+v, the join %+v", fresh.app.Core().StorageStatus(), fresh.app.Core().StoreJoinStatus())
			}
			return nil
		}); err != nil {
			t.Fatalf("the words did not bring the lost store into use: %v", err)
		}
		if err := s5Wait(stepped, func() error {
			ended := submitUserStart5RecoveryInput(stepped, t, capture, fresh.app, words)
			if ended.Phase != sdk.SidecarRecoveryPhaseAnchored || !ended.Ok {
				waits, err := fresh.app.Core().Recovery()
				return fmt.Errorf("it stands at %q (%s), the device's log is %+v, the recovery %+v, %v",
					ended.Phase, ended.Code, featLogStatus(fresh.app.Core()), waits, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("the recovery did not end in the restored store: %v", err)
		}
		if status := fresh.app.Core().StorageStatus(); status.Restored != "" {
			t.Errorf("the store in use still waits for %q", status.Restored)
		}
		notes.awaitOpen(ctx, t, fresh.app, "note.txt", second)

		// what the new phone kept on its own moves in, beside the export's repo of the same name
		if migration := moveFeatAppNamed(ctx, t, fresh.app, "new phone", sidecar.SidecarMigrationKeepBoth); !featMoved(migration, meanwhile.repoId) {
			t.Errorf("the new phone's own repo ended as %+v", migration)
		}
		loss.awaitNames(ctx, t, fresh.app, meanwhile)
		third := privacy.Capture.CanaryText("the note after the loss") + "\n"
		notesId := sidecar.Id(notes.repoId.Bytes())
		reached, release, trace := holdFeatNamesMove(t, notesId)
		removeUserHomeDevice(ctx, t, fresh.app, *held.HolderId)
		save(fresh.app, notes, third)
		status := func(ctx context.Context) (*sidecar.EvsPathEpochStatus, error) {
			return fresh.app.Core().EvsClient().Repo(notesId).PathEpochStatus(ctx, nil)
		}
		select {
		case <-reached:
		case <-time.After(featRestoreStep):
			now, err := status(ctx)
			t.Fatalf("the notes' names were given no new tokens after the removal: %+v, %v", now, err)
		}
		midway := t.TempDir()
		if words, done := exportUserHome6InApp(ctx, t, fresh.app, midway); !done {
			t.Fatalf("the export while the names move: %s", words)
		}
		mainId, err := fresh.app.Core().EvsClient().Repo(notesId).RefIdOf(ctx, sidecar.EvsMainRefName)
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
		if words, whole := checkUserHome6InApp(ctx, t, fresh.app, midway); !whole {
			t.Errorf("the export while the names move does not check whole: %s", words)
		}
		release()
		settling, settled := context.WithTimeout(ctx, featRestoreStep)
		defer settled()
		if err := s5Wait(settling, func() error {
			// a status is of the head read last, and nothing else reads one here
			if err := featReadOrStacks(settling, fresh.app.Core().EvsClient().Repo(notesId), &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true}); err != nil {
				return err
			}
			now, err := status(settling)
			if err != nil {
				return err
			}
			if len(now.Sources) != 0 || now.Current < 2 {
				return fmt.Errorf("they stand at %+v", now)
			}
			return nil
		}); err != nil {
			atEnd := trace()
			later := t.TempDir()
			words, _ := exportUserHome6InApp(ctx, t, fresh.app, later)
			held := exportedHead(later).GetPathEpoch()
			readErr := featReadOrStacks(ctx, fresh.app.Core().EvsClient().Repo(notesId), &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true})
			now, statusErr := status(ctx)
			t.Fatalf("the notes' names don't stand in one place again: %v\nthe job's steps %s\nan export says %s and holds %v\nafter it %+v, %v, %v\nthe job's steps %s", err,
				atEnd, words, held, now, readErr, statusErr, trace())
		}
		reopen()
		if !bytes.Equal(inUse(), held.GenesisSha256) {
			t.Errorf("the app opened again on another store: %+v", fresh.app.Core().StorageStatus())
		}
		notes.shows(ctx, t, closing, "new phone", fresh.app, "note.txt", third)
		meanwhile.awaitOpen(ctx, t, fresh.app, "note.txt", since)

		// the export stayed as it was, sealed, and api holds nothing of either store
		loss.expectExportKept(t)
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d", tip)
		}
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, disk)
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, midway)
		privacy.Check(ctx, t)
		core := fresh.app.Core()
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{*loss.held.HolderId: "phone", core.Identity().SidecarId: "new phone"},
			files: []*caseRepoFile{loss.caseFile(core, third),
				{repo: core.EvsClient().Repo(sidecar.Id(meanwhile.repoId.Bytes())), path: "note.txt", versions: featVersions("new phone", since)}},
			statements: []string{"recovery_bind by phone", "repo_create by phone", "authority_proposal by " + caseRecoverySigner, "repo_create by new phone", "sidecar_revoke by new phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// HOME-6's second step for a person who has a store again by the time they find the export: Sam's phone is lost, his
// NAS holds the network's store now, and his new phone uses it. He imports the old phone's export on the new phone. The
// NAS's store stays in use throughout; the 12 words open the export beside it, 72 h after they were first typed there,
// and its notes move in with the wizard, beside the repo of the same name he keeps in the NAS's store, dated by the
// export. The NAS holds them from then on.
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
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		capture := world.World.T3().Net().Capture()
		world.SignUp(ctx, t)

		lost := world.NewPhone(ctx, t)
		enrollUserSdkPhone(ctx, t, lost)
		if _, err := lost.app.Core().ConfigFollower().WaitStanding(ctx); err != nil {
			t.Fatalf("the phone's own island did not stand: %v", err)
		}
		words := readUserStart5PrivateBindingInput(ctx, t, lost.app)
		defer clear(words)
		capture.Forbid("recovery words", words)
		loss := loseFeatPhone(ctx, t, world, run, privacy)

		world.OpenNas(ctx, t)
		fresh := world.AddPhone(ctx, t)
		meanwhile := newFeatNotes(ctx, t, world, run, fresh.app, loss.name)
		since := privacy.Capture.CanaryText("the note in the NAS's store") + "\n"
		saveFeatNote(ctx, t, fresh.app, meanwhile, since)
		_, inUse := fresh.app.Core().StorageStoreRefs()
		if inUse.Mode != sidecar.StorageModeNetwork || bytes.Equal(inUse.GenesisSha256, loss.held.GenesisSha256) {
			t.Fatalf("the new phone uses %+v", inUse)
		}
		expect := func(when string, waits string) {
			t.Helper()
			_, now := fresh.app.Core().StorageStoreRefs()
			if status := fresh.app.Core().StorageStatus(); status.Restored != waits || now.Mode != inUse.Mode || !bytes.Equal(now.GenesisSha256, inUse.GenesisSha256) {
				t.Fatalf("%s the imported store waits for %q, not %q, the store in use %+v", when, status.Restored, waits, now)
			}
		}
		if result := userDecAnswer(ctx, t, "import the export", func(callback sdk.SidecarResultCallback) { fresh.app.Storage().Import(loss.disk, callback) }); !result.Ok ||
			result.Value != sidecar.StorageRestoredWords {
			t.Fatalf("the import: %+v", result)
		}
		expect("once imported", sidecar.StorageRestoredWords)
		if loss.notes.open(ctx, t, fresh.app, "note.txt").Ok {
			t.Fatal("the new phone reads the export's notes before any word was typed")
		}

		filed := clock.Now()
		pending := submitUserStart5RecoveryInput(ctx, t, capture, fresh.app, words)
		deadline := time.UnixMilli(pending.ActivatesAfterMillis)
		if pending.Phase != sdk.SidecarRecoveryPhasePending || pending.Ok || pending.Code != "" || !pending.Proposal ||
			deadline.Before(filed.Add(72*time.Hour-time.Minute)) || deadline.After(clock.Now().Add(72*time.Hour+time.Minute)) {
			t.Fatalf("the words started no 72 h window: %+v, filed %v", pending, filed)
		}
		expect("inside the window", sidecar.StorageRestoredWindow)
		meanwhile.awaitOpen(ctx, t, fresh.app, "note.txt", since)

		// the imported store's timers run on real time, so what the window leaves due runs as the app next opens
		reopen := func() {
			t.Helper()
			if err := fresh.app.CloseAndWait(ctx); err != nil {
				t.Fatalf("close the app: %v", err)
			}
			fresh.app = settings.OpenApp(t, fresh)
			s12SdkResult(ctx, t, "unlock the new phone", func(callback sdk.SidecarResultCallback) { fresh.app.Unlock("", callback) })
			awaitUserSdkState(ctx, t, fresh.app, sidecar.SidecarStateOnline, "")
		}
		if run.Chaos {
			reopen()
			run.AddFaults(1)
			expect("opened again inside the window", sidecar.StorageRestoredWindow)
		}
		clock.advanceTo(deadline.Add(time.Minute))
		reopen()
		stepped, end := context.WithTimeout(ctx, featRestoreStep)
		defer end()
		if err := s5Wait(stepped, func() error {
			fresh.app.Core().RefreshStoreJoin()
			if status := fresh.app.Core().StorageStatus(); status.Restored != sidecar.StorageRestoredWords {
				return fmt.Errorf("it waits for %q", status.Restored)
			}
			return nil
		}); err != nil {
			t.Fatalf("the window over, the export does not ask for the words again: %v", err)
		}
		if err := s5Wait(stepped, func() error {
			ended := submitUserStart5RecoveryInput(stepped, t, capture, fresh.app, words)
			if ended.Phase != sdk.SidecarRecoveryPhaseAnchored || !ended.Ok {
				waits, err := fresh.app.Core().Recovery()
				return fmt.Errorf("it stands at %q (%s), the device's log is %+v, the recovery %+v, %v",
					ended.Phase, ended.Code, featLogStatus(fresh.app.Core()), waits, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("the words did not open the export: %v", err)
		}
		expect("once open", "")

		if migration := moveFeatAppNamed(ctx, t, fresh.app, "new phone", sidecar.SidecarMigrationKeepBoth); !featMoved(migration, loss.notes.repoId) {
			t.Errorf("the export's repo ended as %+v", migration)
		}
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
		reopen()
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

// How core follows its network's log, for a wait's own words: a device between two generations follows none for a moment.
func featLogStatus(core *sidecar.Sidecar) sidecar.SidecarConfigFollowerStatus {
	if follower := core.ConfigFollower(); follower != nil {
		return follower.Status()
	}
	return sidecar.SidecarConfigFollowerStatus{State: sidecar.SidecarConfigFollowerClosed}
}
