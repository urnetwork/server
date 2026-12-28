//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-6's second step where a NAS held the store: everything Sam has is gone but a USB disk and his 12 words.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Reads the export on disk in on a new laptop, whose app signs in with nothing of the network but an island of its own. Nothing
// of it opens until the 12 words are typed and 72 h have passed on the store's own log. Answers the laptop, whose store in use
// is held by then, the one that was exported, and what closes its app and opens it again.
func restoreUserHome6(ctx context.Context, t testing.TB, world *userVariantWorld, run *userVariantRun, clock *caseWorldClock, notes *home3Store, held sidecar.StorageStoreRef, disk string, words []byte) (laptop *userSdkPhone, reopen func()) {
	t.Helper()
	capture := world.World.T3().Net().Capture()
	laptop = world.NewPhone(ctx, t)
	enrollUserSdkPhone(ctx, t, laptop)
	world.startIsland(ctx, t, laptop)
	inUse := func() sidecar.StorageStoreRef {
		_, inUse := laptop.app.Core().StorageStoreRefs()
		return inUse
	}
	expect := func(when string, waits string) {
		t.Helper()
		if status := laptop.app.Core().StorageStatus(); status.Restored != waits || bytes.Equal(inUse().GenesisSha256, held.GenesisSha256) {
			t.Fatalf("%s the restored store waits for %q, not %q, the store in use %+v", when, status.Restored, waits, inUse())
		}
	}
	if result := userDecAnswer(ctx, t, "import the export", func(callback sdk.SidecarResultCallback) { laptop.app.Storage().Import(disk, callback) }); !result.Ok ||
		result.Value != sidecar.StorageRestoredWords {
		t.Fatalf("the import: %+v", result)
	}
	expect("once imported", sidecar.StorageRestoredWords)
	if notes.open(ctx, t, laptop.app, "note.txt").Ok {
		t.Fatal("the new laptop reads the notes before any word was typed")
	}

	// the 12 words, and their 72 h
	filed := clock.Now()
	pending := submitUserStart5RecoveryInput(ctx, t, capture, laptop.app, words)
	deadline := time.UnixMilli(pending.ActivatesAfterMillis)
	if pending.Phase != sdk.SidecarRecoveryPhasePending || pending.Ok || pending.Code != "" || deadline.Before(filed.Add(72*time.Hour-time.Minute)) ||
		deadline.After(clock.Now().Add(72*time.Hour+time.Minute)) {
		t.Fatalf("the words started no 72 h window: %+v, filed %v", pending, filed)
	}
	expect("inside the window", sidecar.StorageRestoredWindow)
	// the restored store's timers run on real time, so what the window leaves due runs as the app next opens
	reopen = func() {
		t.Helper()
		if err := laptop.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app: %v", err)
		}
		laptop.app = world.Settings.OpenApp(t, laptop)
		s12SdkResult(ctx, t, "unlock the new laptop", func(callback sdk.SidecarResultCallback) { laptop.app.Unlock("", callback) })
		awaitUserSdkState(ctx, t, laptop.app, sidecar.SidecarStateOnline, "")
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
		laptop.app.Core().RefreshStoreJoin()
		if !bytes.Equal(inUse().GenesisSha256, held.GenesisSha256) {
			return fmt.Errorf("the store in use is another: %+v, the join %+v", laptop.app.Core().StorageStatus(), laptop.app.Core().StoreJoinStatus())
		}
		return nil
	}); err != nil {
		t.Fatalf("the words did not bring the NAS's store into use: %v", err)
	}
	if err := s5Wait(stepped, func() error {
		ended := submitUserStart5RecoveryInput(stepped, t, capture, laptop.app, words)
		if ended.Phase != sdk.SidecarRecoveryPhaseAnchored || !ended.Ok {
			return fmt.Errorf("it stands at %q (%s)", ended.Phase, ended.Code)
		}
		return nil
	}); err != nil {
		t.Fatalf("the recovery did not end in the restored store: %v", err)
	}
	return laptop, reopen
}

// HOME-6's second step. Sam's NAS holds the network's store and exports it to a disk at its terminal. Then the NAS and
// his phone are gone, disks and all. A new laptop signs in with nothing of the network but an island of its own. The
// app there reads the disk in, and nothing of it opens until the 12 words are typed and 72 h have passed on the store's
// own log. It is then the store in use, held by the laptop: every note is back with both its versions, he goes on in
// it, and the disk's files are as the NAS left them. TestE2eUserHome6ExportComesBack holds the names a kept-both copy
// gets.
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
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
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

		// 3. The new laptop, an app with an island of its own, reads the disk in.
		laptop, reopen := restoreUserHome6(ctx, t, world, run, clock, notes, held, disk, words)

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
		privacy.Check(ctx, t)
		notes.shows(ctx, t, closing, "new laptop", laptop.app, "note.txt", third)
		if err := os.Rename(lost, nas.dir); err != nil {
			t.Fatal(err)
		}
		core := laptop.app.Core()
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), community: true,
			statements:  []string{"indexer_set by nas", "sidecar_admit by nas", "recovery_bind by phone", "repo_create by phone", "authority_proposal by a recovery code"},
			deviceNames: map[sidecar.Id]string{nas.Binding.SidecarId: "nas", phoneId: "phone", core.Identity().SidecarId: "new laptop"},
			files: []*caseRepoFile{{repo: core.EvsClient().Repo(sidecar.Id(notes.repoId.Bytes())), path: "note.txt", versions: []*caseFileWrite{
				{deviceName: "phone", byteCount: len(first)}, {deviceName: "phone", byteCount: len(second)}, {deviceName: "new laptop", byteCount: len(third)},
			}}},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
