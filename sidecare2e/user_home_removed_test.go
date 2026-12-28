//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-13: the device that holds a Community network's storage is out of the network. Its person still gets at all that it has,
// and once they said yes to losing it there, the device comes in again as a new one.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Waits until the device's own `ur` says that it was signed out and still has the storage, and how to save it.
func awaitHome13SignedOut(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	said := ""
	defer func() {
		if t.Failed() {
			t.Logf("ur storage status on the %s says %q\n%s", native.Name, said, native.recentLogs())
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, 2*time.Minute, "the "+native.Name+" to say that it was signed out", func(ctx context.Context) (bool, error) {
		said, _ = native.run(ctx, "storage", "status")
		return strings.Contains(said, "signed out of your network") && strings.Contains(said, "ur storage export <dir>"), nil
	})
}

// Exports the storage on the device to disk, where all of it is by now if again is set.
func exportHome13(ctx context.Context, t testing.TB, native *userVariantNative, disk string, again bool) {
	t.Helper()
	words, err := native.run(ctx, "storage", "export", disk)
	if err != nil || strings.Contains(words, "already there") != again {
		t.Fatalf("the %s's export, made before: %t: %v\n%s", native.Name, again, err, words)
	}
}

// Signs the device out at its terminal. The question says what goes and how to save it first, and a no leaves all of it: the
// export is made again from what is there.
func signsHome13Out(ctx context.Context, t testing.TB, closing *caseClose, native *userVariantNative, disk string) {
	t.Helper()
	const question = "delete the storage on this device for good? [y/N] "
	leaving := native.Terminal(ctx, t, "logout")
	asked := leaving.Await(question)
	closing.Screens().Showed(native.Name, "ur logout", asked)
	closing.Screens().Says(native.Name, "ur logout", "was removed from your network and still has the storage it kept", "Signing out deletes it for good",
		"To save it first: ur storage export <dir>")
	leaving.Answer("no")
	if words := leaving.Finish(); !strings.Contains(words, "nothing changed") {
		t.Fatalf("a no to the sign-out of the %s says %q", native.Name, words)
	}
	awaitHome13SignedOut(ctx, t, native)
	exportHome13(ctx, t, native, disk, true)

	leaving = native.Terminal(ctx, t, "logout")
	leaving.Await(question)
	leaving.Answer("yes")
	for last := false; !last; {
		last = strings.Contains(leaving.Await("[y/N] "), "delete its keys for the network?")
		leaving.Answer("yes")
	}
	leaving.Finish()
}

// Signs the device in once more, which is a new device with a storage of its own by then, and joins it to the storage that holder
// has. Answers its app.
func returnsHome13(ctx context.Context, t testing.TB, world *userVariantWorld, native *userVariantNative, holder *userSdkPhone) *sdk.Sidecar {
	t.Helper()
	before := native.Binding.SidecarId
	native.Binding = enrollUserStartSelectionNetwork(ctx, t, native.s5NativeUr, world.World, &WorldNetwork{T3Network: world.Network}, "Bearer "+world.Credential)
	if native.Binding.SidecarId == before {
		t.Fatalf("the %s came in again as the device that was removed", native.Name)
	}
	native.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
	joining := native.Terminal(ctx, t, "storage", "join")
	screen := joining.Await("[y/N] ")
	core := holder.app.Core()
	if named := userVariantApproveLine.FindStringSubmatch(screen); named == nil || named[1] != native.Binding.SidecarId.String() ||
		!strings.Contains(screen, core.Identity().SidecarId.String()) {
		t.Fatalf("the %s's join does not name the storage's device and the command to run there: %q", native.Name, screen)
	}
	preview, err := core.PreviewDeviceAdmission(ctx, native.Binding.SidecarId)
	if err != nil {
		t.Fatalf("the storage's device shows no number for the %s: %v", native.Name, err)
	}
	if shown := userVariantNumber(t, screen); shown != preview.SafetyNumber {
		t.Fatalf("the %s shows %s and the storage's device %s", native.Name, shown, preview.SafetyNumber)
	}
	person, ok := holder.presence.(*userHumanAuthenticator)
	if !ok {
		t.Fatal("the storage's device has no passkey")
	}
	if err := core.ConfirmDeviceAdmission(ctx, native.Binding.SidecarId, *preview, person.presenceCheck()); err != nil {
		t.Fatalf("let the %s in: %v", native.Name, err)
	}
	joining.Answer("yes")
	joining.Finish()
	native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
	return openHomeDesktop(ctx, t, native)
}

// HOME-13. Sam removes her NAS on her phone's list of devices, and it is the one device with the network's storage. Then the phone
// is lost as well. The NAS says that it was signed out. Storage in its desktop app has the export and nothing else of the network,
// and a new laptop with her 12 words has every note back from it. Only her yes, after a no that changes nothing, deletes the
// storage on the NAS, which then comes in as a new device and opens the notes on the laptop.
func TestE2eUserHome13(t *testing.T) {
	run := newUserVariantRun(t, "HOME-13", userVariantStore)
	closing := newCaseClose(t, "HOME-13", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		clock := newCaseWorldClock(t, nil)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Laptop = false
		settings.OpenApp = openFeatLogClockApp(clock)
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()

		// 1. The notes are on the NAS, and she removes it.
		nas, phone := world.Nas, world.Phone
		words := readUserStart5PrivateBindingInput(ctx, t, phone.app)
		defer clear(words)
		world.World.T3().Net().Capture().Forbid("recovery words", words)
		notes := newFeatNotes(ctx, t, world, run, phone.app, privacy.Capture.CanaryText("the notes' name"))
		first := privacy.Capture.CanaryText("the first note") + "\n"
		second := privacy.Capture.CanaryText("the second note") + "\n"
		saveFeatNote(ctx, t, phone.app, notes, first)
		saveFeatNote(ctx, t, phone.app, notes, second)
		_, held := phone.app.Core().StorageStoreRefs()
		oldId, phoneIdentity := nas.Binding.SidecarId, phone.app.Core().Identity()
		if held.HolderId == nil || *held.HolderId != oldId {
			t.Fatalf("the phone keeps its notes in %+v, not at the NAS", held)
		}
		desktop := openHomeDesktop(ctx, t, nas)
		expectHome4Away(t, closing, "NAS", nas.Binding.ClientId)
		expectHome4Away(t, closing, "phone", phoneIdentity.ClientId)
		removeUserHomeDevice(ctx, t, phone.app, oldId)
		awaitHome13SignedOut(ctx, t, nas)
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("lose the phone: %v", err)
		}

		// 2. Storage in the NAS's app, for her sign-in: the export, and nothing else of the network.
		account, signOut := openUserSdkAccountApi(ctx, t, world.Space, world.Credential)
		defer signOut()
		disk := t.TempDir()
		var page *sdk.SidecarStorageViewController
		var shown *sdk.SidecarStorageSnapshot
		defer func() {
			if page != nil {
				page.Close()
			}
			if t.Failed() && shown != nil {
				t.Logf("the NAS's Storage shows %+v, read as %+v, its export %+v", shown, shown.Read, shown.Export)
			}
		}()
		awaitPassiveVaultEveryT3(t, ctx, time.Minute, time.Second, "Storage on the removed NAS", func(context.Context) (bool, error) {
			if page == nil {
				// the page is the removed device's from its opening on
				page = desktop.OpenStorageViewController(account)
				page.Start()
				return false, nil
			}
			if shown = page.GetSnapshot(); shown.Read.State == sdk.SidecarReadContent && shown.ApartId == sdk.SidecarStorageApartSignedOut {
				return true, nil
			}
			if shown.Read.State != sdk.SidecarReadLoading {
				page.Close()
				page = nil
			}
			return false, nil
		})
		if !shown.CanExport || shown.CanKeepCopies || shown.CanMoveToDevice || shown.CanMoveToHosted || shown.CanBringBack || shown.CanPair || shown.CanChooseIndexer || shown.Part != nil {
			t.Fatalf("a removed device's Storage offers %+v", shown)
		}
		page.StartExport(disk)
		awaitPassiveVaultWithinT3(t, ctx, 2*time.Minute, "the export on the removed NAS", func(context.Context) (bool, error) {
			shown = page.GetSnapshot()
			if shown.Export != nil && shown.Export.StateId == sdk.SidecarStorageExportFailed {
				t.Fatalf("the export failed: %+v", shown.Export)
			}
			return shown.Export != nil && shown.Export.StateId == sdk.SidecarStorageExportDone, nil
		})
		if shown.Export.LeftOutCount != 0 || shown.Export.ObjectCount == 0 {
			t.Fatalf("the export lacks some of the storage: %+v", shown.Export)
		}

		// 3. A new laptop has all of it back from the disk, and she goes on there.
		laptop, _ := restoreUserHome6(ctx, t, world, run, clock, notes, held, disk, words)
		notes.awaitOpen(ctx, t, laptop.app, "note.txt", second)
		third := privacy.Capture.CanaryText("the note after the restore") + "\n"
		saveFeatNote(ctx, t, laptop.app, notes, third)

		// 4. The NAS goes on having its storage until her yes, and comes in as a new device.
		signsHome13Out(ctx, t, closing, nas, disk)
		again := returnsHome13(ctx, t, world, nas, laptop)
		notes.awaitOpen(ctx, t, again, "note.txt", third)

		requireUserHome5Local(ctx, t, world)
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, disk)
		privacy.Check(ctx, t)
		notes.shows(ctx, t, closing, "new laptop", laptop.app, "note.txt", third)
		core := laptop.app.Core()
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), community: true,
			statements: []string{"indexer_set by nas", "sidecar_admit by nas", "recovery_bind by phone", "repo_create by phone", "sidecar_revoke by phone",
				"authority_proposal by a recovery code", "sidecar_admit by new laptop"},
			deviceNames: map[sidecar.Id]string{oldId: "nas", phoneIdentity.SidecarId: "phone", core.Identity().SidecarId: "new laptop", nas.Binding.SidecarId: "nas again"},
			files: []*caseRepoFile{{repo: core.EvsClient().Repo(sidecar.Id(notes.repoId.Bytes())), path: "note.txt", versions: []*caseFileWrite{
				{deviceName: "phone", byteCount: len(first)}, {deviceName: "phone", byteCount: len(second)}, {deviceName: "new laptop", byteCount: len(third)},
			}}},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// An app on a device of hostClass, "" for a phone, where a silent holder is lost after seconds and not after five minutes, and
// a copy is looked at as often.
func openHome13App(hostClass string) func(t testing.TB, device *userSdkPhone) *sdk.Sidecar {
	return func(t testing.TB, device *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		if hostClass != "" {
			device.settings.HostClass = hostClass
		}
		copies := sidecar.DefaultStorageCopiesSettings()
		copies.SilentTime, copies.LookInterval, copies.TakeInterval = 10*time.Second, 2*time.Second, time.Second
		copies.AskInterval, copies.AskOtherInterval, copies.RetryInterval = 2*time.Second, 2*time.Second, 5*time.Second
		app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, device.space, device.keyStore, device.presence, device.settings,
			func(core *sidecar.SidecarSettings) { core.Storage.SetStorageCopiesForTest(copies) })
		if err != nil {
			t.Fatalf("open the app: %v", err)
		}
		hearCaseApp(t, app)
		return app
	}
}

// Signs the device in with a key of its person's, which our servers refuse, since they ended this very device: `ur` says so, and
// what to do.
func refusedHome13(ctx context.Context, t testing.TB, world *userVariantWorld, native *userVariantNative) {
	t.Helper()
	status, body, err := world.World.T3().Api().Call(ctx, http.MethodPost, "/network/auth-keys", "Bearer "+world.Credential, &model.CreateAuthKeyArgs{
		DurationSeconds: 300, MaxUses: 1,
	})
	var key model.CreateAuthKeyResult
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &key) != nil || key.AuthKey == "" {
		t.Fatalf("mint a one-use key: HTTP %d (%v)", status, err)
	}
	keyFile := filepath.Join(native.dir, "again-"+server.NewId().String())
	defer os.Remove(keyFile)
	if err := os.WriteFile(keyFile, []byte(key.AuthKey), 0o600); err != nil {
		t.Fatal(err)
	}
	if words, err := native.run(ctx, "connect", "--token-file="+keyFile); err == nil || !strings.Contains(words, "was removed from the network") ||
		!strings.Contains(words, "ur logout") || !strings.Contains(words, "ur storage export <dir>") {
		t.Fatalf("the %s signs in again: %v\n%s", native.Name, err, words)
	}
}

// HOME-13's other way out of a network. Sam's NAS dies with the network's storage, of which her computer keeps a full copy. On her
// phone she lets the copy take its place, and goes on there. Then the NAS runs again. Its own log knows nothing of its removal, and
// our servers refuse its sign-in. That word alone deletes nothing: the NAS still has its storage, and exports it. It asks her now
// before it signs out, though its log names the devices that used it, and comes in as a new device that opens what she
// wrote meanwhile.
func TestE2eUserHome13LostHolder(t *testing.T) {
	run := newUserVariantRun(t, "HOME-13", userVariantStore)
	closing := newCaseClose(t, "HOME-13", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Laptop = false
		settings.OpenApp = openHome13App("")
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()

		// 1. The notes are on the NAS, and her computer keeps a full copy.
		nas, phone := world.Nas, world.Phone
		world.Settings.OpenApp = openHome13App(sdk.SidecarHostClassDesktop)
		computer := world.AddPhone(ctx, t)
		notes := newFeatNotes(ctx, t, world, run, phone.app, privacy.Capture.CanaryText("the notes' name"))
		first := privacy.Capture.CanaryText("the first note") + "\n"
		saveFeatNote(ctx, t, phone.app, notes, first)
		_, held := phone.app.Core().StorageStoreRefs()
		oldId, computerId := nas.Binding.SidecarId, computer.app.Core().Identity().SidecarId
		if held.HolderId == nil || *held.HolderId != oldId {
			t.Fatalf("the phone keeps its notes in %+v, not at the NAS", held)
		}
		account, signOut := openUserSdkAccountApi(ctx, t, world.Space, world.Credential)
		defer signOut()
		page := phone.app.OpenStorageCopiesViewController(account)
		defer page.Close()
		page.Start()
		var shown *sdk.SidecarStorageCopiesSnapshot
		var row *sdk.SidecarStorageCopyRow
		defer func() {
			if t.Failed() && shown != nil {
				t.Logf("Full copies shows %+v, read as %+v, the computer's row %+v, the question %+v", shown, shown.Read, row, shown.TakeOverQuestion)
			}
		}()
		// she looks at the page every two seconds until step is through; an act of hers ends first
		await := func(what string, step func() bool) {
			t.Helper()
			awaitPassiveVaultEveryT3(t, ctx, 3*time.Minute, 2*time.Second, what, func(context.Context) (bool, error) {
				shown, row = page.GetSnapshot(), nil
				for i := range shown.Rows.Len() {
					if each := shown.Rows.Get(i); each.Key == computerId.String() {
						row = each
					}
				}
				if shown.ActId == sdk.SidecarStorageCopyActionNone && step() {
					return true, nil
				}
				page.Refresh()
				return false, nil
			})
		}
		await("the computer to be offered as a copy", func() bool { return row != nil && row.ActionId == sdk.SidecarStorageCopyActionAdd })
		page.Add(computerId.String())
		await("the full copy on the computer", func() bool { return row != nil && row.StateId == sidecar.StorageCopyCurrent })

		// 2. The NAS dies, and the copy takes its place.
		expectHome4Away(t, closing, "NAS", nas.Binding.ClientId)
		nas.Stop()
		await("the copy to be offered in the NAS's place", func() bool { return row != nil && row.ActionId == sdk.SidecarStorageCopyActionTakeOver })
		page.AskTakeOver(computerId.String())
		await("the question about the copy", func() bool { return shown.TakeOverQuestion != nil && shown.TakeOverQuestion.MissingKnown })
		if question := shown.TakeOverQuestion; question.MissingCount != 0 || question.LeftOutCount != 0 {
			t.Fatalf("the copy lacks some of the storage: %+v", question)
		}
		page.ConfirmTakeOver(shown.TakeOverQuestion.QuestionVersion)
		await("the copy in the NAS's place", func() bool {
			if shown.TakeOverId == sdk.SidecarStorageTakeOverWaits {
				page.RemoveLost()
				return false
			}
			_, inUse := phone.app.Core().StorageStoreRefs()
			if inUse.HolderId == nil || *inUse.HolderId != computerId || !bytes.Equal(inUse.GenesisSha256, held.GenesisSha256) {
				return false
			}
			state := phone.app.Core().ConfigFollower().VerifiedState()
			return state != nil && state.SidecarRow(oldId).GetRevokedAt() != 0
		})
		second := privacy.Capture.CanaryText("the note after the loss") + "\n"
		saveFeatNote(ctx, t, phone.app, notes, second)
		notes.awaitOpen(ctx, t, computer.app, "note.txt", second)

		// 3. The NAS runs again: refused, and everything still there.
		nas.Start(ctx, t)
		awaitHome13SignedOut(ctx, t, nas)
		disk := t.TempDir()
		exportHome13(ctx, t, nas, disk, false)
		refusedHome13(ctx, t, world, nas)
		if run.Chaos {
			// what our servers said is asked for again after a restart
			nas.Stop()
			nas.Start(ctx, t)
			awaitHome13SignedOut(ctx, t, nas)
			refusedHome13(ctx, t, world, nas)
			run.AddFaults(1)
		}
		awaitHome13SignedOut(ctx, t, nas)
		exportHome13(ctx, t, nas, disk, true)

		// 4. Her yes, and a new device.
		signsHome13Out(ctx, t, closing, nas, disk)
		again := returnsHome13(ctx, t, world, nas, computer)
		notes.awaitOpen(ctx, t, again, "note.txt", second)

		requireUserHome5Local(ctx, t, world)
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, disk)
		privacy.Check(ctx, t)
		notes.shows(ctx, t, closing, "phone", phone.app, "note.txt", second)
		core := phone.app.Core()
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), community: true,
			// the copy is named, and in the NAS's place the computer once more, with the end of what the NAS was
			statements: []string{"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "repo_create by phone", "indexer_set by phone",
				"indexer_set by phone", "indexer_set by phone", "sidecar_revoke by phone", "sidecar_admit by computer"},
			deviceNames: map[sidecar.Id]string{oldId: "nas", core.Identity().SidecarId: "phone", computerId: "computer", nas.Binding.SidecarId: "nas again"},
			files: []*caseRepoFile{{repo: core.EvsClient().Repo(sidecar.Id(notes.repoId.Bytes())), path: "note.txt", versions: []*caseFileWrite{
				{deviceName: "phone", byteCount: len(first)}, {deviceName: "phone", byteCount: len(second)},
			}}},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
