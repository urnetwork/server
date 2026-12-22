//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HOME-11 gives the replacement the old phone's ordinary signed file history
// through the test-local OS copier. The private EVS service authors the source
// history and is stopped for the read from the restored app data.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Both retained versions carry the original phone's signature. Recovery gives
// a distinct second phone the keys to open those same versions from its disk.
func TestE2eUserHome11PrivatePhoneSignedHistory(t *testing.T) {
	runUserHome11PhoneBackup(t, true)
}

// The old phone's authoring client and expected file revisions. Only its push
// acknowledgements, known contents, and key commitments inform the readback.
type userHome11SignedHistory struct {
	client                *sidecar.EvsClient
	repoId                sidecar.Id
	contents              [2]string
	acks                  [2]*sidecar.EvsWriteResult
	generationCommitments map[uint64][]byte
}

// Uses the old phone's admitted Format 2 client for ordinary retained writes.
func newUserHome11SignedHistory(ctx context.Context, t testing.TB, original *sidecart3.T3Device,
	privacy *sidecartest.PrivacyCapture, repoId sidecar.Id,
) *userHome11SignedHistory {
	t.Helper()
	client, err := original.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	userRecoveryWait(ctx, t, "the original phone's Format 2 authoring scope", func() (bool, error) {
		return client.Format2Admitted(), nil
	})
	privacy.Forbid("signed file path", []byte(userHomeBackupSignedPath))
	return &userHome11SignedHistory{
		client: client, repoId: repoId,
		contents: [2]string{
			strings.Repeat("Sam's signed notebook before rotation "+privacy.CanaryText("signed first revision")+"\n", 900),
			strings.Repeat("Sam's signed notebook after rotation "+privacy.CanaryText("signed second revision")+"\n", 920),
		},
		generationCommitments: map[uint64][]byte{},
	}
}

// Commits one ordinary full checkpoint and pins the acknowledged version.
func (self *userHome11SignedHistory) write(ctx context.Context, t testing.TB, version uint64) {
	t.Helper()
	content := self.contents[version-1]
	ack, err := self.client.Repo(self.repoId).Write(ctx, &sidecar.EvsWriteArgs{
		Path: userHomeBackupSignedPath, Content: strings.NewReader(content), Size: int64(len(content)),
		Versioning: sidecar.EvsVersioningOn, ForceCheckpoint: true,
	})
	if err != nil || ack == nil || ack.Version != version || ack.PathVersion != version || ack.PushId == (sidecar.Id{}) {
		t.Fatalf("the old phone did not commit its retained notebook revision %d: %v", version, err)
	}
	self.acks[version-1] = ack
}

// Archives exactly the accepted main-ref records and sealed checkpoints from
// the original phone's production mirror, on both sides of the key change.
func (self *userHome11SignedHistory) mirror(ctx context.Context, t testing.TB, original *sidecart3.T3Device,
	olderKey, currentKey *sidecar.EvsRepoKey,
) (*userHomeBackupSignedRef, []*userHomeStoreObject) {
	t.Helper()
	mirror, err := sidecar.NewEvsMirror(self.client, self.repoId, nil)
	if err != nil {
		t.Fatal(err)
	}
	synced, err := mirror.Sync(ctx)
	if err != nil || synced == nil || synced.MissingCount != 0 || synced.VersionCount != len(self.acks) {
		t.Fatalf("mirror both accepted notebook revisions on the old phone: %v", err)
	}
	store := mirror.Store()
	refs, err := store.Refs()
	if err != nil || len(refs) != 1 || refs[0].Version != self.acks[1].Version {
		t.Fatalf("the old phone's mirror did not reach its acknowledged head: %v", err)
	}
	ref := &userHomeBackupSignedRef{RefId: refs[0].RefId, Chain: refs[0].Chain}
	for _, ack := range self.acks {
		key := sidecar.EvsMirrorRecordKey(ack.PushId, 0)
		ref.Records = append(ref.Records, readUserHomeBackupMirror(t, store, key, sidecar.EvsSegmentMaxByteCount))
	}
	self.requireOriginalPushes(t, ref, original.Sidecar().Identity().SidecarId)
	keyOf := func(generation uint64) (*sidecar.EvsRepoKey, error) {
		key, err := original.Gkm.RepoKey(ctx, self.repoId, generation)
		if err == nil && key != nil {
			self.generationCommitments[generation] = key.Commitment()
		}
		return key, err
	}
	checkpoints, err := ref.checkpoints(original.Follower().VerifiedState(), self.repoId, keyOf)
	if err != nil {
		t.Fatalf("verify the old phone's signed notebook path and ref chain: %v", err)
	}
	if checkpoints[0].key.Generation() > olderKey.Generation() || checkpoints[1].key.Generation() != currentKey.Generation() {
		t.Fatal("the accepted notebook writes did not straddle the expected repo key change")
	}
	objects := make([]*userHomeStoreObject, 0, len(checkpoints))
	for index, checkpoint := range checkpoints {
		sealed := readUserHomeBackupMirror(t, store, sidecar.EvsMirrorSegmentKey(checkpoint.digest[:]), int64(checkpoint.size))
		header, body, err := checkpoint.open(sealed)
		if err != nil || string(body) != self.contents[index] {
			t.Fatalf("the old phone's mirror lacked the signed notebook checkpoint %d: %v", index+1, err)
		}
		objects = append(objects, &userHomeStoreObject{
			id: checkpoint.digest, fileId: checkpoint.fileId, recordId: header.RecordId, place: checkpoint.place, sealed: sealed,
		})
	}
	t.Log("the original phone copied both acknowledged revisions and the signed main ref, across the real repo key change")
	return ref, objects
}

// Ties the archived record bytes back to the original actor and actual push
// acknowledgements. The chain verifier checks each statement and signed path.
func (self *userHome11SignedHistory) requireOriginalPushes(t testing.TB, ref *userHomeBackupSignedRef, signerId sidecar.Id) {
	t.Helper()
	if ref == nil || len(ref.Records) != len(self.acks) {
		t.Fatal("the backup lacked both acknowledged signed pushes")
	}
	for index, encoded := range ref.Records {
		record, _, err := sidecar.ParseEvsBatchRecordFormat2(encoded)
		if err != nil || record == nil || record.PushId != self.acks[index].PushId || record.SignerSidecarId != signerId {
			t.Fatalf("saved revision %d did not match the original phone and its push receipt: %v", index+1, err)
		}
	}
}

// The replacement obtains all needed keys through normal anchored recovery.
// After EVS stops, its own keychain and restored disk verify both versions.
func (self *userHome11SignedHistory) readReplacement(ctx context.Context, t testing.TB, world *World, fresh *sidecar.Sidecar,
	restored string, networkId sidecar.Id, words []string, signerId sidecar.Id, olderKey *sidecar.EvsRepoKey,
) {
	t.Helper()
	keyOf := func(generation uint64) (*sidecar.EvsRepoKey, error) {
		key := fresh.GkmHeldKey(self.repoId, generation)
		if key == nil {
			return nil, sidecar.ErrGkmKeyMissing
		}
		return key, nil
	}
	userRecoveryWait(ctx, t, "the replacement keychain's independently recovered file, path and ref generations", func() (bool, error) {
		for generation, commitment := range self.generationCommitments {
			key, err := keyOf(generation)
			if err != nil || !bytes.Equal(key.Commitment(), commitment) {
				return false, err
			}
		}
		return true, nil
	})
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("disconnect the private EVS authoring service before reading the restored files: %v", err)
	}
	catalog, key, err := openUserHomeBackup(restored, networkId, words)
	if err != nil || catalog == nil || key == nil || catalog.RepoId != self.repoId {
		t.Fatalf("authenticate the signed catalog on the replacement's copied disk: %v", err)
	}
	self.requireOriginalPushes(t, catalog.SignedRef, signerId)
	follower := fresh.ConfigFollower()
	if follower == nil {
		t.Fatal("the recovered phone has no config follower to verify the archived history")
	}
	state := follower.VerifiedState()
	if state == nil || !state.OnChain(catalog.Tip) {
		t.Fatal("the archived catalog pin does not stand in the replacement's independently verified config")
	}
	checkpoints, err := catalog.SignedRef.checkpoints(state, self.repoId, keyOf)
	if err != nil {
		t.Fatalf("the replacement's own keys did not verify the old phone's signed ref and notebook path: %v", err)
	}
	store := server.NewLocalBlobStore(restored, userHomeStoreObjectPrefix)
	for index, checkpoint := range checkpoints {
		object := catalog.Objects[index]
		sealed, err := readUserHomeBackupObject(ctx, store, object)
		if err != nil {
			t.Fatalf("read sealed notebook revision %d solely from the replacement's disk: %v", index+1, err)
		}
		header, body, err := checkpoint.open(sealed)
		if err != nil || header.RecordId != object.RecordId || string(body) != self.contents[index] {
			t.Fatalf("open the original signed notebook revision %d on the replacement: %v", index+1, err)
		}
		if index == 1 {
			stale := checkpoint
			stale.key = olderKey
			if _, _, err := stale.open(sealed); !errors.Is(err, sidecar.ErrEvsKeyMissing) {
				t.Fatal("the old backup key did not reject the actual later signed revision")
			}
		}
	}
	t.Log("with the copied medium disconnected and EVS stopped, the replacement verified and opened both original signed notebook revisions. The old key could not open the later revision")
}
