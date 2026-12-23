//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// An export read back in (§11.13.1's lost holder, D-EVS-81; §10.8's Recovery with every device gone).
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// How long the restored store may take to come into use once its window has run, and the recovery to end there.
const featRestoreStep = 90 * time.Second

// HOME-6's second step and START-5's lost devices, for a person whose one device was a phone: Sam exports the store his
// phone holds, and the phone is lost. His new phone keeps storage of its own by the time he imports the export: the
// lost store opens beside it, read by nobody until his 12 words ask it, waits the 72 h window out by its own log's
// time, and is then the store in use, his notes in it with their history. What he kept on the new phone meanwhile
// moves in with the wizard, a repo of the same name beside the one from the export, which then goes by the export's
// date, and all of it is there when the app next opens.
func TestE2eUserHome6ExportComesBack(t *testing.T) {
	run := newUserVariantRun(t, "HOME-6", userVariantIsland)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		clock := newCaseWorldClock(t, nil)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.OpenApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings,
				func(core *sidecar.SidecarSettings) { core.Storage.SetLogClockForTest(clock) })
			if err != nil {
				t.Fatalf("open the app: %v", err)
			}
			hearCaseApp(t, app)
			return app
		}
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		capture := world.World.T3().Net().Capture()

		lost := world.Phone
		words := readUserStart5PrivateBindingInput(ctx, t, lost.app)
		defer clear(words)
		capture.Forbid("recovery words", words)
		name := privacy.Capture.CanaryText("the notes' name")
		repo := func(app *sdk.Sidecar) *home3Store {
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
		save := func(app *sdk.Sidecar, store *home3Store, text string) {
			userVariantResult(ctx, t, "save a note", func(callback sdk.SidecarResultCallback) {
				app.GetEvs().Write(store.repoId, "note.txt", []byte(text), "", callback)
			})
			store.awaitOpen(ctx, t, app, "note.txt", text)
		}
		notes := repo(lost.app)
		first, second := privacy.Capture.CanaryText("the lost phone's first note")+"\n", privacy.Capture.CanaryText("the lost phone's second note")+"\n"
		save(lost.app, notes, first)
		save(lost.app, notes, second)
		_, held := lost.app.Core().StorageStoreRefs()
		if held.Mode != sidecar.StorageModeIsland || len(held.GenesisSha256) != sha256.Size {
			t.Fatalf("the phone keeps its notes in %+v", held)
		}
		disk, exportedOn := t.TempDir(), []time.Time{time.Now().UTC()}
		if words, done := exportUserHome6InApp(ctx, t, lost.app, disk); !done {
			t.Fatalf("the phone's export: %s", words)
		}
		exported, exportedOn := userDecFiles(t, disk), append(exportedOn, time.Now().UTC())
		if err := lost.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("lose the phone: %v", err)
		}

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
				return fmt.Errorf("it stands at %q (%s)", ended.Phase, ended.Code)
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
		dated := []string{}
		for _, day := range exportedOn {
			dated = append(dated, fmt.Sprintf("%s (export %d %s)", name, day.Day(), day.Format("Jan")))
		}
		awaitPassiveVaultT3(t, ctx, "the new phone to read both repos' names", func(ctx context.Context) (bool, error) {
			return fresh.app.GetEvs().RepoName(meanwhile.repoId) == name && slices.Contains(dated, fresh.app.GetEvs().RepoName(notes.repoId)), nil
		})
		third := privacy.Capture.CanaryText("the note after the loss") + "\n"
		save(fresh.app, notes, third)
		reopen()
		if !bytes.Equal(inUse(), held.GenesisSha256) {
			t.Errorf("the app opened again on another store: %+v", fresh.app.Core().StorageStatus())
		}
		notes.awaitOpen(ctx, t, fresh.app, "note.txt", third)
		meanwhile.awaitOpen(ctx, t, fresh.app, "note.txt", since)

		// the export stayed as it was, sealed, and api holds nothing of either store
		for name, content := range userDecFiles(t, disk) {
			if !bytes.Equal(exported[name], content) {
				t.Errorf("reading the export in changed %s", name)
			}
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d", tip)
		}
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, disk)
		privacy.Check(ctx, t)
		run.Complete()
	})
}
