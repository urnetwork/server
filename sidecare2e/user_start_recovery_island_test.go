//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-5 on Community, where the lost phone held Dana's only store: it comes back from an export of it and her 12 words
// (§10.8, §11.13.1).

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Dana's phone is her island: it holds her only store. She exports it to a disk and loses the phone. Her new phone reads
// the export in and shows nothing of it: a mistyped word asks nothing, her 12 words wait their 72 hours out by the
// island's own log, and then the lost phone's store is the one in use, with her file and her vault as the lost phone
// signed them. The lost phone goes from her list.
func runUserStart5Island(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "START-5", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		clock := newCaseWorldClock(t, closing)
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Configure = append(settings.Configure, closing.join)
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
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("START-5"))
		defer cancel()
		capture := world.World.T3().Net().Capture()

		// what Dana has before she loses it, all of it on the phone
		lost := world.Phone
		lostId := lost.app.Core().Identity().SidecarId
		words := readUserStart5PrivateBindingInput(ctx, t, lost.app)
		defer clear(words)
		closing.plantRecoveryCode([]string{string(words)})
		data := seedUserStart5Island(ctx, t, lost.app)
		file := captureUserStart5SignedFile(ctx, t, lost.app.Core(), data.repoId, userRecoveryPath)
		vault := captureUserStart5SignedVault(ctx, t, lost.app.Core(), data)
		anchor, err := lost.app.Core().Anchor()
		if err != nil || anchor == nil {
			t.Fatalf("the island's genesis: %v", err)
		}
		_, held := lost.app.Core().StorageStoreRefs()
		if held.Mode != sidecar.StorageModeIsland || len(held.GenesisSha256) != sha256.Size {
			t.Fatalf("the phone keeps Dana's things in %+v", held)
		}
		disk := t.TempDir()
		userVariantResult(ctx, t, "export the island", func(callback sdk.SidecarResultCallback) { lost.app.Storage().Export(disk, callback) })
		if err := lost.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("lose the phone: %v", err)
		}

		// a new phone, whose own island is empty, reads the export in
		fresh := world.AddPhone(ctx, t)
		freshId := fresh.app.Core().Identity().SidecarId
		requireRestored := func(when string, waits string) {
			t.Helper()
			_, inUse := fresh.app.Core().StorageStoreRefs()
			if status := fresh.app.Core().StorageStatus(); status.Restored != waits || bytes.Equal(inUse.GenesisSha256, held.GenesisSha256) {
				t.Fatalf("%s the restored store waits for %q, not %q, and the store in use is %+v", when, status.Restored, waits, inUse)
			}
			if shown := readUserStart5Island(ctx, t, fresh.app, data); shown.Ok || len(shown.Data) != 0 {
				t.Fatalf("%s the new phone shows the lost one's file", when)
			}
		}
		if result := userDecAnswer(ctx, t, "import the export", func(callback sdk.SidecarResultCallback) { fresh.app.Storage().Import(disk, callback) }); !result.Ok ||
			result.Value != sidecar.StorageRestoredWords {
			t.Fatalf("the import: %+v", result)
		}
		requireRestored("once imported", sidecar.StorageRestoredWords)

		// a mistyped word stops in the app
		mistyped := makeUserStart5ChecksumInput(t)
		refused := submitUserStart5RecoveryInput(ctx, t, capture, fresh.app, mistyped)
		clear(mistyped)
		if refused.Ok || refused.Phase != "" || refused.Code != sdk.SidecarCodeRecoveryChecksum {
			t.Fatalf("a mistyped word was not refused by its checksum: %+v", refused)
		}
		requireRestored("after a mistyped word", sidecar.StorageRestoredWords)

		pending := submitUserStart5RecoveryInput(ctx, t, capture, fresh.app, words)
		deadline := requireUserStart5Pending(t, pending, world.Network.MemberId(), clock.Now())
		requireRestored("inside the window", sidecar.StorageRestoredWindow)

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
		}
		clock.advanceTo(deadline.Add(-time.Minute))
		if early := submitUserStart5RecoveryInput(ctx, t, capture, fresh.app, words); early.Ok || early.Phase != sdk.SidecarRecoveryPhasePending ||
			!bytes.Equal(early.StatementId, pending.StatementId) {
			t.Fatalf("a minute before the window's end the words answer %+v", early)
		}
		requireRestored("a minute before the window's end", sidecar.StorageRestoredWindow)

		clock.advanceTo(deadline.Add(time.Minute))
		reopen()
		userRecoveryWait(ctx, t, "the lost phone's store in use on the new one", func() (bool, error) {
			fresh.app.Core().RefreshStoreJoin()
			_, inUse := fresh.app.Core().StorageStoreRefs()
			return bytes.Equal(inUse.GenesisSha256, held.GenesisSha256),
				fmt.Errorf("the storage stands at %+v, the join at %+v", fresh.app.Core().StorageStatus(), fresh.app.Core().StoreJoinStatus())
		})
		anchored := anchorUserStart5(ctx, t, capture, fresh.app, words)
		if !bytes.Equal(anchored.StatementId, pending.StatementId) || !anchored.OfferRotate {
			t.Fatalf("the anchor ended another recovery, or offers no new code: %+v", anchored)
		}
		core := fresh.app.Core()
		assertUserStart5SignedGenesis(t, core, [sha256.Size]byte(anchor.GenesisSha256))
		closing.Screens().Showed("recovered phone", "recovery", anchored.Phase)
		closing.Screens().Says("recovered phone", "recovery", sdk.SidecarRecoveryPhaseAnchored)

		// her file and her vault again, as the lost phone signed them
		file.readBack(ctx, t, core)
		assertUserRecoveryData(ctx, t, closing, fresh.app, data)
		if again := captureUserStart5SignedVault(ctx, t, core, data); again != vault {
			t.Error("the vault's note is not the one the lost phone signed")
		}

		// she takes the lost phone away
		removeUserHomeDevice(ctx, t, fresh.app, lostId)
		if row := core.ConfigFollower().Client().VerifiedState().SidecarRow(lostId); row == nil || row.GetRevokedAt() == 0 {
			t.Errorf("the lost phone stands after Dana removed it: %+v", row)
		}
		closing.Screens().Reads("recovered phone", "devices", func(ctx context.Context) (string, error) {
			return casePersonDevices(fresh.app)()
		})
		closing.Screens().Says("recovered phone", "devices", casePersonDeviceLine(freshId.String(), sdk.SidecarDeviceLive, true),
			casePersonDeviceLine(lostId.String(), sdk.SidecarDeviceRevoked, false))

		capture.AddDirectory(sidecartest.PrivacyClassExport, disk)
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log of Dana's network to %d", tip)
		}
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{lostId: "lost phone", freshId: "recovered phone"},
			files: []*caseRepoFile{{repo: core.EvsClient().Repo(data.repoId), path: userRecoveryPath,
				versions: []*caseFileWrite{{deviceName: "lost phone", byteCount: len(userRecoveryFile)}}}},
			statements: []string{"recovery_bind by lost phone", "repo_create by lost phone", "authority_proposal by " + caseRecoverySigner,
				"sidecar_revoke by recovered phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Dana's file and a note in her vault, written in the app of the phone that holds her store.
func seedUserStart5Island(ctx context.Context, t testing.TB, app *sdk.Sidecar) userRecoveryData {
	t.Helper()
	repoId, err := sidecar.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
		app.GetEvs().CreateRepo("general", "Notes", false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	userVariantResult(ctx, t, "write a file", func(callback sdk.SidecarResultCallback) {
		app.GetEvs().Write(userStart5SdkId(t, repoId), userRecoveryPath, []byte(userRecoveryFile), "", callback)
	})
	data := userRecoveryData{repoId: repoId}
	// the app makes her vault in its own time
	userRecoveryWait(ctx, t, "a note in the vault the phone's app makes", func() (bool, error) {
		record, err := app.Core().Record()
		if err != nil {
			return false, err
		}
		if err := record.PrepareDirectWrites(ctx); err != nil {
			return false, err
		}
		refs, err := record.Writer().Append(&sidecar.RecordDraft{Kind: sidecar.RecordKindNote, Source: sidecar.RecordSourceObserved, NoSession: true,
			Body: &protocol.CoordinationBody{Text: userRecoveryNote}})
		if err != nil {
			return false, err
		}
		if len(refs) != 1 || refs[0] == nil {
			return false, errors.New("the note got no place in the vault")
		}
		if err := record.Land(ctx, refs); err != nil {
			t.Fatalf("land the vault's note: %v", err)
		}
		data.vaultId, data.noteId = refs[0].LogId, refs[0].EntryId
		return true, nil
	})
	return data
}

// What the app shows for Dana's file.
func readUserStart5Island(ctx context.Context, t testing.TB, app *sdk.Sidecar, data userRecoveryData) *sdk.SidecarBytes {
	t.Helper()
	file := homeAnswer(ctx, t, "open "+userRecoveryPath, func(callback connect.ApiCallback[*sdk.SidecarBytes]) {
		app.GetEvs().ReadHead(userStart5SdkId(t, data.repoId), userRecoveryPath, callback)
	})
	if file == nil || strings.Contains(file.Message, userRecoveryFile) {
		t.Fatalf("the app answers %+v for %s", file, userRecoveryPath)
	}
	return file
}

// The id as the sdk has it.
func userStart5SdkId(t testing.TB, id sidecar.Id) *sdk.Id {
	t.Helper()
	sdkId, err := sdk.ParseId(id.String())
	if err != nil {
		t.Fatal(err)
	}
	return sdkId
}
