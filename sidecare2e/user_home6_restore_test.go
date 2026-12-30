//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-6's second step where a NAS held the store: everything Sam has is gone but a USB disk and his 12 words.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Restores the export on disk on a new laptop, whose app signs in with nothing of the network and no storage. Nothing of it
// opens until the 12 words are typed and 72 h have passed on the store's own log. Answers the laptop, whose storage in use is
// held by then, the one that was exported, with every device that was in it taken out, and what closes its app and opens it
// again.
func restoreUserHome6(ctx context.Context, t testing.TB, world *userVariantWorld, run *userVariantRun, clock *caseWorldClock, account *sdk.Api, notes *home3Store, held sidecar.StorageStoreRef, disk string, words []byte) (laptop *userSdkPhone, reopen func()) {
	t.Helper()
	laptop = world.NewPhone(ctx, t)
	enrollUserSdkPhone(ctx, t, laptop)
	restore := openExportRestorePage(world, clock, account, laptop)
	defer restore.close(t)
	shut := func(when string) {
		t.Helper()
		restore.requireShut(ctx, t, when, held)
		if notes.open(ctx, t, laptop.app, "note.txt").Ok {
			t.Fatalf("%s the new laptop reads the notes", when)
		}
	}
	restore.pick(ctx, t, disk)
	shut("before any word was typed")

	// the 12 words, and their 72 h
	admitsAt := restore.begin(ctx, t, words)
	shut("inside the window")
	if run.Chaos {
		restore.reopen(ctx, t)
		run.AddFaults(1)
		restore.await(ctx, t, "the restore to go on waiting", func() bool { return restore.shown.StateId == sdk.SidecarStorageRestoreWaiting })
		if again := time.UnixMilli(restore.shown.AdmitsAtMillis); !again.Equal(admitsAt) {
			t.Fatalf("opened again inside the window, it ends at %v, not %v", again, admitsAt)
		}
		shut("opened again inside the window")
	}
	restore.letIn(ctx, t, admitsAt)
	restore.end(ctx, t, words, held)
	return laptop, func() {
		t.Helper()
		if err := laptop.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app: %v", err)
		}
		reopensHome13(ctx, t, world, laptop)
	}
}

// HOME-6's second step. Sam's NAS holds the network's store and exports it to a disk at its terminal. Then the NAS and
// his phone are gone, disks and all. A new laptop signs in with nothing of the network, and has no storage. The app
// there restores the disk's export, and nothing of it opens until the 12 words are typed and 72 h have passed on the
// store's own log. It is then the store in use, held by the laptop: every note is back with both its versions, he goes
// on in it, and the disk's files are as the NAS left them. The restore's end takes the NAS and the phone out, which
// gives every name in his notes a token that neither can tell, and an export he makes in the middle of that is a whole
// one. TestE2eUserHome6ExportComesBack holds the names a kept-both copy gets.
func TestE2eUserHome6Restore(t *testing.T) {
	run := newUserVariantRun(t, "HOME-6", userVariantStore)
	closing := newCaseClose(t, "HOME-6", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		clock := newCaseWorldClock(t, nil)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Laptop = false
		settings.OpenApp = openFeatLogClockApp(clock)
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 14*time.Minute)
		defer cancel()
		capture := world.World.T3().Net().Capture()

		// 1. The network's store on the NAS, its notes made on the phone, and the export.
		nas, phone := world.Nas, world.Phone
		words := readUserStart5PrivateBindingInput(ctx, t, phone.app)
		defer clear(words)
		capture.Forbid("recovery words", words)
		name := privacy.Capture.CanaryText("the notes' name")
		notes := newFeatNotes(ctx, t, world, run, phone.app, name)
		first := privacy.Capture.CanaryText("the first note") + "\n"
		second := privacy.Capture.CanaryText("the second note") + "\n"
		saveFeatNote(ctx, t, phone.app, notes, first)
		saveFeatNote(ctx, t, phone.app, notes, second)
		_, held := phone.app.Core().StorageStoreRefs()
		if held.Mode != sidecar.StorageModeNetwork || held.HolderId == nil || *held.HolderId != nas.Binding.SidecarId || len(held.GenesisSha256) != sha256.Size {
			t.Fatalf("the phone keeps its notes in %+v, not at the NAS", held)
		}
		disk := t.TempDir()
		if printed, err := nas.run(ctx, "storage", "export", disk); err != nil {
			t.Fatalf("the NAS's export: %v\n%s", err, printed)
		}
		exported := userDecFiles(t, disk)

		// 2. Both devices are gone, and what they kept.
		phoneId := phone.app.Core().Identity().SidecarId
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("lose the phone: %v", err)
		}
		nas.Stop()
		// its disk is out of every device's reach until the close looks at what it held
		lost := nas.dir + ".lost"
		userVariantCleanup(t, func() { os.RemoveAll(lost) })
		if err := os.Rename(nas.dir, lost); err != nil {
			t.Fatalf("lose the NAS's disk: %v", err)
		}

		// 3. The new laptop, which has no storage, restores what is on the disk.
		account, signOut := openUserSdkAccountApi(ctx, t, world.Space, world.Credential)
		defer signOut()
		notesId := sidecar.Id(notes.repoId.Bytes())
		reached, release := holdFeatNamesMove(t, notesId)
		laptop, reopen := restoreUserHome6(ctx, t, world, run, clock, account, notes, held, disk, words)
		for _, lostId := range []sidecar.Id{nas.Binding.SidecarId, phoneId} {
			if row := laptop.app.Core().ConfigFollower().Client().VerifiedState().SidecarRow(lostId); row == nil || row.GetRevokedAt() == 0 {
				t.Errorf("after the restore %s still stands: %+v", lostId, row)
			}
		}

		// 4. Everything exported is back, on the laptop's own disk, and he goes on there.
		back := func(want ...string) {
			t.Helper()
			notes.awaitOpen(ctx, t, laptop.app, "note.txt", want[len(want)-1])
			history, err := laptop.app.Core().EvsClient().Repo(sidecar.Id(notes.repoId.Bytes())).History(ctx, &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true})
			if err != nil || len(history.Versions) != len(want) {
				t.Fatalf("the note's history is %+v, %v, not %d versions", history, err, len(want))
			}
			for index, text := range want {
				version := history.Versions[len(want)-1-index].Version
				if file := userFindRead(ctx, t, laptop.app.GetEvs(), notes.repoId, "note.txt", int64(version)); string(file.Data) != text {
					t.Fatalf("version %d of the note is not what the phone saved", index+1)
				}
			}
		}
		back(first, second)
		if got := laptop.app.GetEvs().RepoName(notes.repoId); got != name {
			t.Errorf("the restored repo is named %q", got)
		}
		if status := userHome5Status(ctx, t, laptop.app); !status.HolderThis || status.Full {
			t.Fatalf("after the restore the laptop shows %+v, not a store of its own", status)
		}
		third := privacy.Capture.CanaryText("the note after the loss") + "\n"
		saveFeatNote(ctx, t, laptop.app, notes, third)
		midway := movesFeatNames(ctx, t, world, laptop, notesId, reached, release)
		reopen()
		back(first, second, third)

		// the disk is as the NAS left it and sealed, and api holds nothing of the store
		after := userDecFiles(t, disk)
		if len(after) != len(exported) {
			t.Errorf("reading the export in left %d files of %d", len(after), len(exported))
		}
		for path, content := range after {
			if !bytes.Equal(exported[path], content) {
				t.Errorf("reading the export in changed %s", path)
			}
		}
		requireUserHome5Local(ctx, t, world)
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, disk)
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, midway)
		privacy.Check(ctx, t)
		notes.shows(ctx, t, closing, "new laptop", laptop.app, "note.txt", third)
		if err := os.Rename(lost, nas.dir); err != nil {
			t.Fatal(err)
		}
		core := laptop.app.Core()
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), community: true,
			statements: slices.Concat([]string{"indexer_set by nas", "sidecar_admit by nas", "recovery_bind by phone", "repo_create by phone", "authority_proposal by a recovery code"},
				// both are out once the restore is over
				exportRestoreRemovals(t, laptop, "new laptop", nas.Binding.SidecarId, phoneId)),
			deviceNames: map[sidecar.Id]string{nas.Binding.SidecarId: "nas", phoneId: "phone", core.Identity().SidecarId: "new laptop"},
			files: []*caseRepoFile{{repo: core.EvsClient().Repo(sidecar.Id(notes.repoId.Bytes())), path: "note.txt", versions: []*caseFileWrite{
				{deviceName: "phone", byteCount: len(first)}, {deviceName: "phone", byteCount: len(second)}, {deviceName: "new laptop", byteCount: len(third)},
			}}},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
