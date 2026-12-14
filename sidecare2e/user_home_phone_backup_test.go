//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HOME-11 copies disposable app data through a local inclusion switch. The
// recovery inventory is a fixture. EVS ciphertext, signed config, GKM wraps
// and the replacement's SDK enrollment and recovery are the real paths.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

// The approved app-data directory follows the test-local backup switch. The
// phone's keychain is outside that directory under either setting.
type userHome11BackupSettings struct {
	osBackup bool
}

// Sam copies phone storage, keeps the original live through a repo-key
// change, and opens the copied files from an independently enrolled app.
func TestE2eUserHome11PrivatePhoneBackupRecovery(t *testing.T) {
	runUserHome11PhoneBackup(t, false)
}

// The original switch, local checkpoint, and recovery journey. The exact
// selector also copies and verifies the original phone's signed file history.
func runUserHome11PhoneBackup(t *testing.T, withSignedHistory bool) {
	t.Helper()
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space, clock := newUserRecoveryWorld(t, func(settings *WorldSettings) {
			settings.KeyResyncInterval = time.Second
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "sam-phone-backup", 1, nil)
		if err != nil {
			world.FailProgress(t, "sign in Sam's original phone profile", err, nil)
		}
		if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
			t.Fatalf("the phone backup scenario needs Sam's free network, got %s", tier)
		}
		if withSignedHistory {
			if err := worldVerifyNetwork(ctx, network.NetworkId, false, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
				t.Fatalf("prepare the private EVS authoring fixture: %v", err)
			}
			if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
				t.Fatalf("Sam's device changed tier when the fixture granted its authoring allowance: %s", tier)
			}
		}
		original := network.Owner()
		identity := original.Sidecar().Identity()
		networkId := sidecar.Id(network.NetworkId)
		memberId := network.MemberId()
		config := original.Follower().Client()
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatalf("create the repo for Sam's locally sealed content: %v", err)
		}
		configId, err := sidecar.IdFromBytes(config.State().Genesis().GetConfigRepoId())
		if err != nil {
			t.Fatal(err)
		}
		configKey, err := worldKeysAwaitGeneration(ctx, original, configId, 1, defaultWorldKeysSettings())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, original, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		rotation := rotateUserRecoveryCode(ctx, t, original.Sidecar(), memberId, false)
		defer clear(rotation.Words)
		olderKey, err := original.Gkm.CurrentRepoKey(ctx, repoId)
		if err != nil || olderKey == nil {
			t.Fatalf("the original device does not hold a backup generation: %v", err)
		}
		apiArgs, err := original.Sidecar().GkmApiArgs()
		if err != nil {
			t.Fatal(err)
		}
		gkm, err := sidecar.NewGkmApi(apiArgs)
		if err != nil {
			t.Fatal(err)
		}
		gkm.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: configId, Role: sidecar.GkmScopeRoleRead}, {RepoId: repoId, Role: sidecar.GkmScopeRoleRead}})

		localPrivacy := sidecartest.NewPrivacyCapture()
		oldText := strings.Repeat("Sam's original notes app checkpoint "+localPrivacy.CanaryText("old checkpoint text")+"\n", 40)
		currentText := strings.Repeat("Sam added field notes after the key change "+localPrivacy.CanaryText("new checkpoint text")+"\n", 40)
		var history *userHome11SignedHistory
		if withSignedHistory {
			shrinkAt := original.Follower().VerifiedState().Repo(repoId).GetHoldersShrunkAt()
			if olderKey.Auth().GetVersion() < shrinkAt {
				olderKey, err = worldKeysAwaitGeneration(ctx, original, repoId, olderKey.Generation()+1, defaultWorldKeysSettings())
				if err != nil || olderKey == nil || olderKey.Auth().GetVersion() < shrinkAt {
					t.Fatalf("wait for the writer's key generation covering the signed access policy: %v", err)
				}
			}
			history = newUserHome11SignedHistory(ctx, t, original, localPrivacy, repoId)
			history.write(ctx, t, 1)
			olderKey, err = original.Gkm.CurrentRepoKey(ctx, repoId)
			if err != nil || olderKey == nil {
				t.Fatalf("read the original device's post-write generation before making its old backup: %v", err)
			}
		}
		localPrivacy.Forbid("recovery code words", []byte(strings.Join(rotation.Words, " ")))
		keychainCanary := localPrivacy.CanaryText("excluded keychain fixture")
		originalFiles := t.TempDir()
		// The copier exercises the backup boundary with synthetic keychain data.
		// The actual keys remain in the private device's keychain throughout.
		if err := os.WriteFile(filepath.Join(originalFiles, "keychain.ur"), []byte(keychainCanary), 0o600); err != nil {
			t.Fatal(err)
		}
		island := filepath.Join(originalFiles, "store", networkId.String())
		older := saveUserHome11Island(ctx, t, network, original, gkm, rotation, configKey, olderKey, island, oldText)
		beforeSwitch := snapshotUserHomeBackupMedia(t, island)
		settings := userHome11BackupSettings{osBackup: true}
		olderMedia := t.TempDir()
		copyUserHome11Island(ctx, t, settings, island, olderMedia)
		requireUserHome11EmptyBackup(ctx, t, island, networkId, rotation.Words)
		requireUserHome11SameFiles(t, beforeSwitch, snapshotUserHomeBackupMedia(t, island), "the backup switch changed the source disk")

		currentKey, err := original.Gkm.RotateRepo(ctx, repoId)
		if err != nil || currentKey == nil || currentKey.Generation() <= olderKey.Generation() ||
			currentKey.GroupId() != olderKey.GroupId() || bytes.Equal(currentKey.Commitment(), olderKey.Commitment()) {
			t.Fatalf("the repo did not commit a new signed encryption generation: %v", err)
		}
		// The fixture writes the current checkpoint to its own snapshot
		// directory. The copied older snapshot remains byte-identical.
		currentIsland := filepath.Join(t.TempDir(), "store", networkId.String())
		current := saveUserHome11Island(ctx, t, network, original, gkm, rotation, configKey, currentKey, currentIsland, currentText)
		currentMedia := t.TempDir()
		copyUserHome11Island(ctx, t, settings, currentIsland, currentMedia)
		media := []userHome11BackupMedia{{olderMedia, 1}, {currentMedia, 1}}
		restoreMedia := currentMedia
		if history != nil {
			history.write(ctx, t, 2)
			ref, objects := history.mirror(ctx, t, original, olderKey, currentKey)
			signedIsland := filepath.Join(originalFiles, "signed-store", networkId.String())
			saveUserHome11Snapshot(ctx, t, network, original, gkm, rotation, configKey, currentKey, signedIsland, objects, ref)
			before := snapshotUserHomeBackupMedia(t, signedIsland)
			requireUserHome11EmptyBackup(ctx, t, signedIsland, networkId, rotation.Words)
			restoreMedia = t.TempDir()
			copyUserHome11Island(ctx, t, settings, signedIsland, restoreMedia)
			requireUserHome11SameFiles(t, before, snapshotUserHomeBackupMedia(t, signedIsland), "taking either backup changed the signed source files")
			media = append(media, userHome11BackupMedia{restoreMedia, len(objects)})
		}
		checkUserHome11Privacy(t, localPrivacy, world.T3().Net().HeldSecrets(), media...)
		t.Log("the switch-on copies contain the sealed checkpoint and wrapped signed recovery inventory. The next copy with backup off is empty")

		phone, restored := openUserHome11Replacement(ctx, t, space, network, restoreMedia)
		defer phone.close(t)
		if history != nil {
			disconnected := filepath.Join(t.TempDir(), "disconnected-backup")
			if err := os.Rename(restoreMedia, disconnected); err != nil {
				t.Fatalf("disconnect the copied media after installing it on the replacement: %v", err)
			}
		}
		fresh := phone.app.Core()
		freshIdentity := fresh.Identity()
		if freshIdentity == nil || freshIdentity.SidecarId == identity.SidecarId || freshIdentity.ClientId == identity.ClientId {
			t.Fatal("the restored app inherited an original signing identity or client binding")
		}
		awaitUserRecoveryJoining(ctx, t, fresh)
		assertUserRecoveryHeld(t, fresh)
		if fresh.GkmHeldKey(repoId, currentKey.Generation()) != nil {
			t.Fatal("the copied app data carried a usable repo key into the unadmitted phone")
		}
		if catalog, key, err := openUserHomeBackup(restored, networkId, nil); !errors.Is(err, sidecar.ErrRecoveryCodeWords) || catalog != nil || key != nil {
			t.Fatal("the copied store did not remain unreadable in the absence of its keys")
		}
		recoverWords := func() (*sidecar.SidecarRecovery, error) {
			code, err := sidecar.ParseRecoveryCode(strings.Join(rotation.Words, " "))
			if err != nil {
				return nil, err
			}
			defer code.Erase()
			return fresh.RecoverWithCode(ctx, code, sidecar.SidecarActConfirmed)
		}
		window, err := recoverWords()
		const recoveryDelay = 72 * time.Hour
		if err != nil || window == nil || window.MemberId != memberId || window.Phase != sidecar.SidecarRecoveryPending ||
			!window.Proposal || len(window.StatementId) != sha256.Size ||
			window.ActivatesAfter.Before(clock.Now().Add(recoveryDelay-time.Minute)) ||
			window.ActivatesAfter.After(clock.Now().Add(recoveryDelay+time.Minute)) {
			t.Fatalf("the real recovery call did not open the expected signed consent window: %v", err)
		}
		assertUserRecoveryHeld(t, fresh)
		clock.advanceTo(window.ActivatesAfter)
		if activation := activateUserRecovery(ctx, t, network.NetworkId, window.StatementId); activation.N == nil {
			t.Fatal("the elapsed recovery window did not activate the replacement's enrollment")
		}
		userRecoveryWait(ctx, t, "the replacement's signed recovery anchor", func() (bool, error) {
			result, err := recoverWords()
			return err == nil && result != nil && result.Phase == sidecar.SidecarRecoveryAnchored &&
				bytes.Equal(result.StatementId, window.StatementId) && fresh.Admitted() && !fresh.RecoveryAwaitingAnchor(), err
		})
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")

		oldCatalog, restoredOldKey, oldBytes := readUserHome11Copy(ctx, t, olderMedia, networkId, rotation.Words, older, oldText)
		localCheckpoint := restored
		if history != nil {
			localCheckpoint = currentMedia
		}
		newCatalog, restoredKey, newBytes := readUserHome11Copy(ctx, t, localCheckpoint, networkId, rotation.Words, current, currentText)
		if oldCatalog.RepoId != repoId || newCatalog.RepoId != repoId || !bytes.Equal(oldCatalog.Genesis, newCatalog.Genesis) ||
			restoredOldKey.Generation() != olderKey.Generation() || restoredKey.Generation() != currentKey.Generation() ||
			uint64(len(oldCatalog.RepoKey.Generations)) >= restoredKey.Generation() {
			t.Fatal("the older copy was not missing the new signed generation of the same repo")
		}
		oldFek, err := sidecar.NewEvsFekKey(restoredOldKey)
		if err != nil {
			t.Fatal(err)
		}
		if reader, err := sidecar.NewEvsSegmentReader(bytes.NewReader(newBytes), uint64(len(newBytes)), oldFek); !errors.Is(err, sidecar.ErrEvsKeyMissing) || reader != nil {
			t.Fatal("the older restored generation could open the new checkpoint")
		}
		anchor, err := fresh.Anchor()
		genesis := bridge.GenesisChain(newCatalog.Genesis)
		if err != nil || anchor == nil || !bytes.Equal(anchor.GenesisSha256, genesis[:]) {
			t.Fatalf("the enrolled app did not anchor to the copied island's signed Genesis: %v", err)
		}
		userRecoveryWait(ctx, t, "the recovered app's matching repo generation", func() (bool, error) {
			key := fresh.GkmHeldKey(repoId, restoredKey.Generation())
			return key != nil && bytes.Equal(key.Commitment(), restoredKey.Commitment()), nil
		})

		if !original.Sidecar().Admitted() || original.Sidecar().Status().State != sidecar.SidecarStateOnline {
			t.Fatal("the original profile stopped standing before the two-device control")
		}
		checkUserHome11Devices(ctx, t, network.NetworkId, phone.app, identity.SidecarId, freshIdentity.SidecarId)
		checkUserHome11HostedPayloads(t, world.T3().Net(), oldBytes, newBytes)
		if history != nil {
			history.readReplacement(ctx, t, world, fresh, restored, networkId, rotation.Words, identity.SidecarId, restoredOldKey)
		}
		t.Log("the restored phone's recovery matched the saved signed state. Its current checkpoint opened, and its older backup opened only the earlier checkpoint")
	})
}

// A real LocalBlobStore leaves coordination state on disk. The OS copy also
// omits orphaned staging files and keychain data outside the island.
func TestUserHome11BackupCopyKeepsOnlyCommittedFiles(t *testing.T) {
	ctx := t.Context()
	phone := t.TempDir()
	island := filepath.Join(phone, "store")
	if err := os.MkdirAll(island, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := []byte("fixture committed object bytes")
	object := userHomeBackupObject{Digest: sha256.Sum256(payload), Size: int64(len(payload))}
	store := server.NewLocalBlobStore(island, userHomeStoreObjectPrefix)
	if err := installUserHomeBackupObject(ctx, store, t.TempDir(), object, payload); err != nil {
		t.Fatal(err)
	}
	const coordination = ".capacity-owner.partial"
	if info, err := os.Lstat(filepath.Join(island, coordination)); err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		t.Fatal("a committed write did not reproduce the empty local capacity marker")
	}
	incomplete := filepath.Join(island, userHomeStoreObjectPrefix, ".unfinished.partial")
	if err := os.WriteFile(incomplete, []byte("fixture incomplete object bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(phone, "keychain.ur"), []byte("fixture keychain contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	inventory := []byte("fixture recovery inventory bytes")
	if err := os.WriteFile(filepath.Join(island, userHomeBackupCatalogFile), inventory, 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshotUserHomeBackupMedia(t, island)
	want := map[string][]byte{object.key(): payload, userHomeBackupCatalogFile: inventory}
	media := t.TempDir()
	copyUserHome11Island(ctx, t, userHome11BackupSettings{osBackup: true}, island, media)
	requireUserHome11SameFiles(t, want, snapshotUserHomeBackupMedia(t, media), "the on backup differs from the two committed fixture files")
	offMedia := t.TempDir()
	copyUserHome11Island(ctx, t, userHome11BackupSettings{}, island, offMedia)
	if count := len(snapshotUserHomeBackupMedia(t, offMedia)); count != 0 {
		t.Fatalf("the off backup exposed %d files", count)
	}
	requireUserHome11SameFiles(t, before, snapshotUserHomeBackupMedia(t, island), "the copier changed the source disk")
}

// Checks real hosted requests and stores for the distinctive encrypted bytes
// of the two filesystem-only checkpoints. Signed config and wraps are hosted.
func checkUserHome11HostedPayloads(t testing.TB, network *sidecartest.Net, sealedObjects ...[]byte) {
	t.Helper()
	stores, err := sidecart3.CaptureStores(network, nil)
	if err != nil {
		t.Fatal(err)
	}
	const label = "HOME-11 checkpoint ciphertext"
	capture := network.Capture()
	for _, sealed := range sealedObjects {
		const sampleSize = 64
		if len(sealed) < 2*sampleSize {
			t.Fatal("the sealed checkpoint is too short for a ciphertext sample")
		}
		start := len(sealed) / 2
		capture.Forbid(label, sealed[start:start+sampleSize])
	}
	for _, finding := range capture.Scan() {
		if finding.Needle == label {
			t.Fatal("the private backup's payload appeared in hosted captures")
		}
	}
	objects, keys, rows := stores.Counts()
	if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Fatal("the hosted capture did not read all its object, Redis and PostgreSQL sources")
	}
}

// Saves the local checkpoint and opaque recovery proofs for one disk snapshot.
func saveUserHome11Island(ctx context.Context, t testing.TB, network *WorldNetwork, device *sidecart3.T3Device,
	gkm *sidecar.GkmApi, rotation *sidecar.RecoveryRotation, configKey, repoKey *sidecar.EvsRepoKey, island, contents string,
) userHomeBackupObject {
	t.Helper()
	sealed := sealUserHomeStoreObject(t, repoKey, contents)
	return saveUserHome11Snapshot(ctx, t, network, device, gkm, rotation, configKey, repoKey, island, []*userHomeStoreObject{sealed}, nil)[0]
}

// Writes immutable ciphertext before committing its authenticated recovery
// inventory. A signed history carries the fixture's archived stock EVS proof.
func saveUserHome11Snapshot(ctx context.Context, t testing.TB, network *WorldNetwork, device *sidecart3.T3Device,
	gkm *sidecar.GkmApi, rotation *sidecar.RecoveryRotation, configKey, repoKey *sidecar.EvsRepoKey, island string,
	sealedObjects []*userHomeStoreObject, signedRef *userHomeBackupSignedRef,
) []userHomeBackupObject {
	t.Helper()
	if err := os.MkdirAll(island, 0o700); err != nil {
		t.Fatal(err)
	}
	store := server.NewLocalBlobStore(island, userHomeStoreObjectPrefix)
	staging := t.TempDir()
	objects := make([]userHomeBackupObject, 0, len(sealedObjects))
	for _, sealed := range sealedObjects {
		object := userHomeBackupObject{Digest: sealed.id, FileId: sealed.fileId, RecordId: sealed.recordId, Place: sealed.place, Size: int64(len(sealed.sealed))}
		if err := installUserHomeBackupObject(ctx, store, staging, object, sealed.sealed); err != nil {
			t.Fatalf("save the phone's sealed checkpoint on its private disk: %v", err)
		}
		objects = append(objects, object)
	}
	var wraps *protocol.GkmRecoveryWrapsReply
	userRecoveryWait(ctx, t, "the config and repo's genuine recovery wraps", func() (bool, error) {
		var err error
		wraps, err = gkm.RecoveryWraps(ctx, network.MemberId(), false)
		if err != nil {
			return false, err
		}
		for _, key := range []*sidecar.EvsRepoKey{configKey, repoKey} {
			if !hasUserHome11Wrap(wraps, key, rotation.KeySha256) {
				return false, nil
			}
		}
		return true, nil
	})
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := sequencer.Read(ctx, network.NetworkId, 0)
	if err != nil || snapshot.More || snapshot.Tip == nil || len(snapshot.SignedGenesis) == 0 {
		t.Fatalf("save the original phone's signed config: %v", err)
	}
	state, err := device.Follower().Client().WaitFor(ctx, snapshot.Tip.GetVersion())
	if err != nil || state == nil || !state.OnChain(snapshot.Tip) || !state.OnChain(rotation.Entry) || !state.OnChain(repoKey.Auth()) {
		t.Fatalf("the saved config does not verify the binding and repo generation: %v", err)
	}
	catalog := &userHomeBackupCatalog{
		NetworkId: sidecar.Id(network.NetworkId), MemberId: network.MemberId(), RepoId: repoKey.RepoId(),
		Genesis: snapshot.SignedGenesis, Entries: snapshot.Entries, Rows: snapshot.Rows, Tip: snapshot.Tip,
		ConfigKey: exportUserHomeBackupWrap(ctx, t, gkm, wraps, configKey, rotation.KeySha256),
		RepoKey:   exportUserHomeBackupWrap(ctx, t, gkm, wraps, repoKey, rotation.KeySha256),
		Objects:   objects, SignedRef: signedRef,
	}
	if err := sealUserHomeBackupCatalog(island, catalog, repoKey); err != nil {
		t.Fatalf("save the fixture recovery inventory alongside the ciphertext: %v", err)
	}
	return objects
}

// Checks that this code's wrap reached the required generation before copying.
func hasUserHome11Wrap(reply *protocol.GkmRecoveryWrapsReply, key *sidecar.EvsRepoKey, binding []byte) bool {
	for _, wrap := range reply.GetWraps() {
		if bytes.Equal(wrap.GetGroupId(), key.GroupId().Bytes()) && wrap.GetGeneration() >= key.Generation() &&
			bytes.Equal(wrap.GetBindingPrefix(), binding[:8]) {
			return true
		}
	}
	return false
}

// Copies the committed island objects and fixture inventory when backup is
// enabled. The storage backend's capacity lock and staging files stay local.
func copyUserHome11Island(ctx context.Context, t testing.TB, settings userHome11BackupSettings, island, media string) {
	t.Helper()
	if !settings.osBackup {
		return
	}
	store := server.NewLocalBlobStore(island, userHomeStoreObjectPrefix)
	objects, err := store.List(ctx, userHomeStoreObjectPrefix)
	if err != nil {
		t.Fatal("could not list the island's committed objects for backup")
	}
	files := []string{userHomeBackupCatalogFile}
	for _, object := range objects {
		files = append(files, object.Key)
	}
	source, err := os.OpenRoot(island)
	if err != nil {
		t.Fatal("could not open the backup-eligible app data directory")
	}
	defer source.Close()
	for index, name := range files {
		if !fs.ValidPath(name) || name == "." {
			t.Fatalf("backup item %d did not name a file inside the island", index+1)
		}
		name = filepath.FromSlash(name)
		data, err := source.ReadFile(name)
		if err != nil {
			t.Fatalf("could not read backup item %d of %d", index+1, len(files))
		}
		path := filepath.Join(media, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("could not create the directory for backup item %d of %d", index+1, len(files))
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("could not copy backup item %d of %d", index+1, len(files))
		}
	}
}

// The OS fixture receives no app data when backup is off, even if the user
// later has the right recovery words.
func requireUserHome11EmptyBackup(ctx context.Context, t testing.TB, island string, networkId sidecar.Id, words []string) {
	t.Helper()
	offMedia := t.TempDir()
	copyUserHome11Island(ctx, t, userHome11BackupSettings{}, island, offMedia)
	if entries, err := os.ReadDir(offMedia); err != nil || len(entries) != 0 {
		t.Fatalf("the off backup is not an empty readable directory, found %d entries, read failed=%t", len(entries), err != nil)
	}
	if record, key, err := openUserHomeBackup(offMedia, networkId, words); !errors.Is(err, os.ErrNotExist) || record != nil || key != nil {
		t.Fatal("even with its words the disabled backup exposed an island")
	}
}

// Reports differences without echoing identifiers or contents from the disk.
func requireUserHome11SameFiles(t testing.TB, before, after map[string][]byte, message string) {
	t.Helper()
	if maps.EqualFunc(before, after, bytes.Equal) {
		return
	}
	var missing, changed int
	for name, prior := range before {
		next, ok := after[name]
		if !ok {
			missing++
		} else if !bytes.Equal(prior, next) {
			changed++
		}
	}
	added := len(after) - len(before) + missing
	t.Fatalf("%s, %d added, %d missing, %d changed", message, added, missing, changed)
}

// The app data copied by the test-local platform, with its expected count.
type userHome11BackupMedia struct {
	directory string
	objects   int
}

// Scans only backup bytes and names for real hooked device and repo secrets.
func checkUserHome11Privacy(t testing.TB, capture *sidecartest.PrivacyCapture, held *sidecartest.HeldSecrets, media ...userHome11BackupMedia) {
	t.Helper()
	for _, kind := range []string{"identity_key", "ClientKey", "U", "RK_g", "recovery_code"} {
		count := 0
		for _, actor := range held.Actors() {
			for _, key := range held.Secrets(actor, kind) {
				capture.AddSecret(kind, key)
				clear(key)
				count++
			}
		}
		if count == 0 {
			t.Fatalf("the backup privacy check did not observe the %s key class", kind)
		}
	}
	for _, disk := range media {
		files := snapshotUserHomeBackupMedia(t, disk.directory)
		if len(files) != disk.objects+1 || len(files[userHomeBackupCatalogFile]) == 0 {
			t.Fatalf("the backup should hold %d sealed checkpoints and their recovery inventory, found %d files, inventory present=%t", disk.objects, len(files), len(files[userHomeBackupCatalogFile]) != 0)
		}
		for name, body := range files {
			capture.Add(sidecartest.PrivacyClassObject, "backup file name", []byte(name))
			capture.Add(sidecartest.PrivacyClassObject, "backup file body", body)
		}
	}
	if count := len(capture.Scan()); count != 0 {
		t.Fatalf("the OS backup privacy scan reported %d findings", count)
	}
}

// Starts an ordinary SDK app on a copied data directory with a new keychain.
// Its account sign-in obtains a new parent and uses the normal child enrollment.
func openUserHome11Replacement(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, network *WorldNetwork, media string) (*userSdkPhone, string) {
	t.Helper()
	settings := sdk.DefaultSidecarSettings()
	settings.HostClass = sdk.SidecarHostClassIos
	settings.StateDir = t.TempDir()
	settings.Components.Add(sdk.SidecarComponentEvs)
	island := filepath.Join(settings.StateDir, "store", network.NetworkId.String())
	if err := os.MkdirAll(island, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(island, os.DirFS(media)); err != nil {
		t.Fatalf("restore only the copied app data onto the replacement: %v", err)
	}
	api := space.GetApi()
	previous := api.GetByJwt()
	api.SetByJwt(session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign())
	parent, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{
		DeviceDescription: "Sam's replacement phone", DeviceSpec: "synthetic phone",
	})
	api.SetByJwt(previous)
	if err != nil || parent == nil || parent.Error != nil || parent.ByClientJwt == "" {
		t.Fatalf("sign in the replacement phone's parent: %v", err)
	}
	deviceSettings := sdk.DefaultDeviceLocalSettings()
	deviceSettings.AllowProvider = false
	deviceSettings.ProvideExtenderEnabled = false
	deviceSettings.EnableRpc = false
	device, err := sdk.NewDeviceLocal(space, parent.ByClientJwt, "Sam's replacement phone", "synthetic phone", "user-e2e", sdk.NewId(), deviceSettings)
	if err != nil {
		t.Fatal(err)
	}
	phone := &userSdkPhone{device: device, space: space, settings: settings, keyStore: &s12SdkKeyStore{values: map[string]string{}}}
	opened := false
	defer func() {
		if !opened {
			phone.close(t)
		}
	}()
	phone.app = openUserSdkApp(t, phone)
	s12SdkResult(ctx, t, "unlock the replacement's new keychain", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateUnenrolled, "")
	approvals := phone.app.GetApprovals()
	if phone.app.GetSidecarId() != nil || approvals == nil || approvals.GetDevices() != nil {
		t.Fatal("the copied data registered an identity before the new phone enrolled")
	}
	s12SdkResult(ctx, t, "enroll the replacement with its own account client", func(callback sdk.SidecarResultCallback) {
		phone.app.EnrollWithDevice(device, callback)
	})
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
	opened = true
	return phone, island
}

// Opens one exact sealed object using the recovery binding stored in the copy.
func readUserHome11Copy(ctx context.Context, t testing.TB, media string, networkId sidecar.Id, words []string,
	want userHomeBackupObject, contents string,
) (*userHomeBackupCatalog, *sidecar.EvsRepoKey, []byte) {
	t.Helper()
	catalog, key, err := openUserHomeBackup(media, networkId, words)
	if err != nil || catalog == nil || key == nil || len(catalog.Objects) != 1 || catalog.Objects[0].Digest != want.Digest {
		t.Fatalf("open the recovery proof for the exact copied checkpoint: %v", err)
	}
	object := catalog.Objects[0]
	store := server.NewLocalBlobStore(media, userHomeStoreObjectPrefix)
	data, err := readUserHomeBackupObject(ctx, store, object)
	if err != nil {
		t.Fatal(err)
	}
	reference := &userHomeStoreObject{id: object.Digest, fileId: object.FileId, recordId: object.RecordId, place: object.Place}
	requireUserHomeStoreContent(t, key, reference, data, contents)
	return catalog, key, data
}

// Exposes both real device cards and an uncommitted preview naming the old one.
func checkUserHome11Devices(ctx context.Context, t testing.TB, networkId server.Id, app *sdk.Sidecar, oldId, newId sidecar.Id) {
	t.Helper()
	approvals := app.GetApprovals()
	if approvals == nil {
		t.Fatal("the recovered app has no device management")
	}
	devices := approvals.GetDevices()
	if devices == nil || devices.Len() != 2 {
		t.Fatal("the app did not show two standing profiles after the recovery")
	}
	owned, other := devices.Get(0), devices.Get(1)
	if owned == nil || owned.SidecarId == nil || owned.SidecarId.String() != newId.String() || !owned.This || owned.State != sdk.SidecarDeviceLive ||
		other == nil || other.SidecarId == nil || other.SidecarId.String() != oldId.String() || other.This || other.State != sdk.SidecarDeviceLive {
		t.Fatal("the app did not distinguish this phone from the original standing device")
	}
	before, err := model.ConfigTip(ctx, networkId)
	if err != nil {
		t.Fatal(err)
	}
	callback, results := connect.NewBlockingApiCallback[*sdk.SidecarRevokePlan](ctx)
	approvals.PreviewRevokeDevice(other.SidecarId, sdk.SidecarRevokeLost, 0, 0, callback)
	select {
	case reply := <-results:
		plan := reply.Result
		if reply.Error != nil || plan == nil || plan.Code != "" || plan.PlanId == nil ||
			plan.SidecarId == nil || plan.SidecarId.String() != oldId.String() {
			t.Fatalf("the device preview did not name the original phone for removal: %v", reply.Error)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if after, err := model.ConfigTip(ctx, networkId); err != nil || !proto.Equal(before, after) {
		t.Fatalf("previewing the old device removal changed the signed log: %v", err)
	}
}
