//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-6 exports the authenticated history of an ordinary EVS file. The
// inventory and removable media remain the private test fixture.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"google.golang.org/protobuf/proto"
)

const userHomeBackupSignedPath = "cabin-notes.txt"

// The selected export directory contains only the catalog, the inventory's
// segments and LocalBlobStore's empty capacity coordination marker.
func checkUserHomeBackupMediaRoot(media string) error {
	entries, err := os.ReadDir(media)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case userHomeBackupCatalogFile:
			if !entry.Type().IsRegular() {
				return errUserHomeBackupInventory
			}
		case strings.TrimSuffix(userHomeStoreObjectPrefix, "/"):
			if !entry.IsDir() {
				return errUserHomeBackupInventory
			}
		case ".capacity-owner.partial":
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
				return errUserHomeBackupInventory
			}
		default:
			return errUserHomeBackupInventory
		}
	}
	return nil
}

// A phone's independently pinned main ref and its original signed batch records.
type userHomeBackupSignedRef struct {
	RefId   sidecar.Id
	Chain   [sha256.Size]byte
	Records [][]byte
}

// A retained file checkpoint authenticated by its original writer's batch record.
type userHomeBackupSignedCheckpoint struct {
	key       *sidecar.EvsRepoKey
	pathEpoch uint64
	digest    [sha256.Size]byte
	fileId    sidecar.Id
	place     sidecar.EvsRecordPlace
	size      uint64
	fields    *protocol.EvsSealedFields
}

// Writes both versions through normal EVS and extracts the signed records and
// sealed segments from the phone's separately authorized mirror.
func exportUserHomeBackupSignedRef(ctx context.Context, t testing.TB, laptop, phone *sidecart3.T3Device,
	material *userHomeStoreMaterial, contents []string,
) (*userHomeBackupSignedRef, *sidecar.EvsRepoKey, []*userHomeStoreObject) {
	t.Helper()
	writer, err := laptop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	reader, err := phone.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	ready, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for !writer.Format2Admitted() || !reader.Format2Admitted() {
		select {
		case <-tick.C:
		case <-ready.Done():
			t.Fatalf("wait for the private repo clients' Format 2 admission: %v", ready.Err())
		}
	}
	repoId := material.repoId
	writeKey := material.laptopKey
	aclRepo := laptop.Follower().VerifiedState().Repo(repoId)
	if shrinkAt := aclRepo.GetHoldersShrunkAt(); writeKey.Auth().GetVersion() < shrinkAt {
		writeKey, err = worldKeysAwaitGeneration(ctx, laptop, repoId, writeKey.Generation()+1, defaultWorldKeysSettings())
		if err != nil || writeKey == nil || writeKey.Auth().GetVersion() < shrinkAt {
			t.Fatalf("wait for the repo generation covering the signed NAS access policy: %v", err)
		}
	}
	if _, err := worldKeysAwaitGeneration(ctx, phone, repoId, writeKey.Generation(), defaultWorldKeysSettings()); err != nil {
		t.Fatalf("wait for the phone's own delivered write generation: %v", err)
	}
	repo := writer.Repo(repoId)
	acks := make([]*sidecar.EvsWriteResult, 0, len(contents))
	for index, content := range contents {
		ack, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
			Path: userHomeBackupSignedPath, Content: strings.NewReader(content), Size: int64(len(content)),
			Versioning: sidecar.EvsVersioningOn, ForceCheckpoint: true,
		})
		version := uint64(index + 1)
		if err != nil || ack == nil || ack.Version != version || ack.PathVersion != version || ack.PushId == (sidecar.Id{}) {
			t.Fatalf("commit Sam's retained revision %d: %v", version, err)
		}
		acks = append(acks, ack)
	}
	identity := laptop.Sidecar().Identity()
	readerRepo := reader.Repo(repoId)
	var refId sidecar.Id
	for index, ack := range acks {
		var body bytes.Buffer
		info, err := readerRepo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: userHomeBackupSignedPath, Version: ack.PathVersion, Fresh: true}, &body)
		if err != nil || info == nil || info.CommitVersion != ack.Version || info.Version != ack.PathVersion || info.PushId != ack.PushId ||
			info.SignerSidecarId != identity.SidecarId || info.ClientId != identity.ClientId || body.String() != contents[index] || index > 0 && info.RefId != refId {
			t.Fatalf("the phone did not independently read the signed revision %d: %v", ack.Version, err)
		}
		refId = info.RefId
	}
	mirror, err := sidecar.NewEvsMirror(reader, repoId, nil)
	if err != nil {
		t.Fatal(err)
	}
	synced, err := mirror.Sync(ctx)
	if err != nil || synced == nil || synced.MissingCount != 0 || synced.VersionCount != len(acks) {
		t.Fatalf("mirror the complete signed file history: %v", err)
	}
	store := mirror.Store()
	refs, err := store.Refs()
	lastWrite := acks[len(acks)-1]
	if err != nil || len(refs) != 1 || refs[0].RefId != refId || refs[0].Version != lastWrite.Version {
		t.Fatalf("the phone's mirror does not hold the acknowledged head: %v", err)
	}
	proof := &userHomeBackupSignedRef{RefId: refId, Chain: refs[0].Chain}
	for _, ack := range acks {
		proof.Records = append(proof.Records, readUserHomeBackupMirror(t, store, sidecar.EvsMirrorRecordKey(ack.PushId, 0), sidecar.EvsSegmentMaxByteCount))
	}
	keyOf := func(generation uint64) (*sidecar.EvsRepoKey, error) {
		return phone.Gkm.RepoKey(ctx, repoId, generation)
	}
	checkpoints, err := proof.checkpoints(phone.Follower().VerifiedState(), repoId, keyOf)
	if err != nil {
		t.Fatalf("authenticate the phone's mirrored checkpoints: %v", err)
	}
	repoKey := checkpoints[0].key
	objects := make([]*userHomeStoreObject, 0, len(checkpoints))
	for index, checkpoint := range checkpoints {
		sealed := readUserHomeBackupMirror(t, store, sidecar.EvsMirrorSegmentKey(checkpoint.digest[:]), int64(checkpoint.size))
		header, body, err := checkpoint.open(sealed)
		if err != nil || string(body) != contents[index] {
			t.Fatalf("the mirror lacked the acknowledged checkpoint for revision %d: %v", index+1, err)
		}
		objects = append(objects, &userHomeStoreObject{
			id: checkpoint.digest, fileId: checkpoint.fileId, recordId: header.RecordId, place: checkpoint.place, sealed: sealed,
		})
		if repoKey.Generation() < checkpoint.key.Generation() {
			repoKey = checkpoint.key
		}
		t.Logf("the phone verified revision %d's content generation %d and path epoch %d", index+1, checkpoint.key.Generation(), checkpoint.pathEpoch)
	}
	t.Log("Sam's phone verified two actual signed file revisions and mirrored both sealed checkpoints before the remote export")
	return proof, repoKey, objects
}

// Reads one verified mirror record or segment within the fixture's size bound.
func readUserHomeBackupMirror(t testing.TB, store *sidecar.EvsMirrorStore, key sidecar.EvsMirrorKey, maximum int64) []byte {
	t.Helper()
	reader, err := store.Open(key)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, maximum+1))
	if err != nil || int64(len(data)) > maximum {
		t.Fatalf("read the bounded mirror object: %v", err)
	}
	return data
}

// The authenticated fixture inventory must name exactly the locations and
// lengths carried by the independently verified file history.
func (self *userHomeBackupCatalog) verifySignedHistory(state *sidecar.ConfigState, keyOf func(uint64) (*sidecar.EvsRepoKey, error)) error {
	checkpoints, err := self.SignedRef.checkpoints(state, self.RepoId, keyOf)
	if err != nil {
		return err
	}
	if len(checkpoints) != len(self.Objects) {
		return errUserHomeBackupInventory
	}
	for index, checkpoint := range checkpoints {
		object := self.Objects[index]
		if object.Digest != checkpoint.digest || object.FileId != checkpoint.fileId || object.Place != checkpoint.place || object.Size != int64(checkpoint.size) {
			return errUserHomeBackupInventory
		}
	}
	self.signedCheckpoints = checkpoints
	return nil
}

// Recomputes the main ref chain from its signed pushes and checks each file
// revision's authorization, path token, predecessor and sealed checkpoint.
func (self *userHomeBackupSignedRef) checkpoints(state *sidecar.ConfigState, repoId sidecar.Id,
	keyOf func(uint64) (*sidecar.EvsRepoKey, error),
) ([]userHomeBackupSignedCheckpoint, error) {
	if state == nil || len(self.Records) != 2 {
		return nil, errors.New("the export lacks the verified config or two retained file revisions")
	}
	firstGeneration, err := keyOf(1)
	if err != nil {
		return nil, err
	}
	if firstGeneration == nil || firstGeneration.RepoId() != repoId || firstGeneration.Generation() != 1 {
		return nil, errors.New("the ref key does not belong to the exported repo")
	}
	refKey, err := sidecar.NewEvsRefKey(firstGeneration)
	if err != nil {
		return nil, err
	}
	refId, err := sidecar.EvsRefId(refKey, sidecar.EvsMainRefName)
	if err != nil || self.RefId != refId {
		return nil, errors.New("the signed history does not name the recovered main ref")
	}
	chain := sidecar.EvsChainStart(repoId, refId)
	var previousPushId []byte
	var previousFileId, signerId sidecar.Id
	checkpoints := make([]userHomeBackupSignedCheckpoint, 0, len(self.Records))
	for index, encoded := range self.Records {
		record, tail, err := sidecar.ParseEvsBatchRecordFormat2(encoded)
		if err != nil {
			return nil, err
		}
		if record.Type != protocol.EvsBatchRecordType_EVS_BATCH_PUSH || record.RepoId != repoId || record.RefId != refId ||
			!tail.Empty() || index > 0 && record.SignerSidecarId != signerId {
			return nil, errors.New("the stored history record has an unexpected type, repo, ref, tail or signer")
		}
		signerId = record.SignerSidecarId
		signedBytes, payload, err := sidecar.ParseEvsPushRecordBody(record.Body)
		if err != nil {
			return nil, err
		}
		statement, err := sidecar.ParseEvsStatementFormat2(signedBytes)
		if err != nil {
			return nil, err
		}
		push := statement.Push
		if !bytes.Equal(push.GetRepoId(), repoId.Bytes()) || !bytes.Equal(push.GetRefId(), refId.Bytes()) ||
			!bytes.Equal(push.GetPushId(), record.PushId.Bytes()) || !bytes.Equal(push.GetSignerSidecarId(), signerId.Bytes()) ||
			push.GetTimeMs() != record.TimeMs || protocol.EvsRefMode(push.GetRefMode()) != protocol.EvsRefMode_EVS_REF_FILE {
			return nil, fmt.Errorf("revision %d's batch does not name the signed file ref, push and signer", index+1)
		}
		if push.GetBaseVersion() != uint64(index) || !bytes.Equal(push.GetBaseChain(), chain[:]) {
			return nil, fmt.Errorf("revision %d names base %d and a different predecessor", index+1, push.GetBaseVersion())
		}
		if !state.OnChain(push.GetAuth()) {
			return nil, fmt.Errorf("revision %d's authorization pin at %d is outside the verified config", index+1, push.GetAuth().GetVersion())
		}
		auth, err := state.StateAt(push.GetAuth())
		if err != nil {
			return nil, err
		}
		if err := statement.Verify(auth.IdentityKey(signerId)); err != nil {
			return nil, err
		}
		acl, err := auth.Acl()
		if err != nil {
			return nil, err
		}
		access := acl.EvsAccess(sidecar.AclSidecarSubject(signerId), repoId, sidecar.AclTokenAudienceEvs, time.UnixMilli(push.GetTimeMs()))
		if !access.Rights.Has(sidecar.AclEvsWrite) {
			return nil, errors.New("the original signer did not hold write access at that revision's signed pin")
		}
		contentKey, err := keyOf(push.GetGeneration())
		if err != nil {
			return nil, fmt.Errorf("revision %d's signed content generation %d: %w", index+1, push.GetGeneration(), err)
		}
		if contentKey == nil || contentKey.RepoId() != repoId || contentKey.Generation() != push.GetGeneration() ||
			!bytes.Equal(push.GetGroupId(), contentKey.GroupId().Bytes()) || !bytes.Equal(push.GetGenerationCommitment(), contentKey.Commitment()) {
			return nil, fmt.Errorf("revision %d's signed content generation %d does not match the recovered repo key", index+1, push.GetGeneration())
		}
		pathGeneration, err := keyOf(push.GetPathEpoch())
		if err != nil {
			return nil, fmt.Errorf("revision %d's signed path epoch %d: %w", index+1, push.GetPathEpoch(), err)
		}
		if pathGeneration == nil || pathGeneration.RepoId() != repoId || pathGeneration.GroupId() != contentKey.GroupId() ||
			pathGeneration.Generation() != push.GetPathEpoch() {
			return nil, fmt.Errorf("revision %d's signed path epoch %d does not match the recovered path key", index+1, push.GetPathEpoch())
		}
		pathKey, err := sidecar.NewEvsPathKey(pathGeneration)
		if err != nil {
			return nil, err
		}
		pathTokens, err := sidecar.EvsPathTokens(pathKey, [][]byte{[]byte(userHomeBackupSignedPath)})
		if err != nil {
			return nil, err
		}
		manifest, err := sidecar.NewEvsManifestKey(contentKey)
		if err != nil {
			return nil, err
		}
		checkpoint, err := userHomeBackupCheckpoint(statement, payload, pathTokens, manifest, uint64(index), previousPushId)
		if err != nil {
			return nil, err
		}
		if index > 0 && (previousFileId != checkpoint.fileId || checkpoints[index-1].digest == checkpoint.digest) {
			return nil, errors.New("the next retained revision does not name the same file with a new checkpoint")
		}
		checkpoint.key, checkpoint.pathEpoch = contentKey, pathKey.Epoch()
		checkpoints = append(checkpoints, checkpoint)
		previousFileId, previousPushId = checkpoint.fileId, push.GetPushId()
		chain = sidecar.EvsChainNext(chain, record.PushId, statement.Sha256)
	}
	if chain != self.Chain {
		return nil, errors.New("the signed revisions do not reconstruct the phone's exported head")
	}
	return checkpoints, nil
}

// Checks the signed payload and extracts the sole immutable checkpoint named
// by this version of the exact file.
func userHomeBackupCheckpoint(statement *sidecar.EvsStatement, payload []byte, path sidecar.EvsTokenPath, manifest *sidecar.EvsManifestKey,
	baseVersion uint64, previousPushId []byte,
) (userHomeBackupSignedCheckpoint, error) {
	var checkpoint userHomeBackupSignedCheckpoint
	checked, err := sidecar.EvsCheckStoredPayload(statement, payload)
	if err != nil {
		return checkpoint, err
	}
	for _, change := range checked.Changes {
		if !change.TokenPath.Equal(path) || !change.WritesEntry() {
			continue
		}
		entry := &protocol.EvsEntryVersion{}
		if err := proto.Unmarshal(change.EntryVersion, entry); err != nil {
			return checkpoint, err
		}
		if err := sidecar.EvsCheckVersionShapeFormat2(entry); err != nil {
			return checkpoint, err
		}
		if protocol.EvsEntryKind(entry.GetKind()) != protocol.EvsEntryKind_EVS_ENTRY_FILE ||
			entry.GetVersioning() != uint32(protocol.EvsVersioning_EVS_VERSIONING_KEPT) || len(entry.GetChain()) != 1 ||
			entry.GetVersion() != baseVersion+1 || entry.GetPrevCommitVersion() != baseVersion || change.Change.GetBaseEntryVersion() != baseVersion ||
			!bytes.Equal(entry.GetPrevPushId(), previousPushId) || !bytes.Equal(entry.GetPushId(), statement.Push.GetPushId()) {
			return checkpoint, errors.New("the signed entry does not carry the original retained file's predecessor")
		}
		locator := entry.GetChain()[0]
		if locator.GetKind() != uint32(protocol.EvsLocatorKind_EVS_LOCATOR_SEGMENT) || len(locator.GetId()) != sha256.Size ||
			len(checked.NewObjects) != 1 || checked.NewObjects[0].Kind != protocol.EvsNewObjectKind_EVS_NEW_OBJECT_SEGMENT ||
			!bytes.Equal(checked.NewObjects[0].Id, locator.GetId()) {
			return checkpoint, errors.New("the signed file revision does not name one new immutable segment")
		}
		fields, err := sidecar.EvsOpenFieldsFormat2(manifest, entry.GetSealedFields(), entry.GetVersioning())
		if err != nil {
			return checkpoint, err
		}
		fileId, err := sidecar.IdFromBytes(fields.GetFileId())
		if err != nil {
			return checkpoint, err
		}
		return userHomeBackupSignedCheckpoint{
			digest: [sha256.Size]byte(locator.GetId()), fileId: fileId,
			place: sidecar.EvsRecordPlace{Offset: locator.GetOffset(), Length: locator.GetLength()}, size: checked.NewObjects[0].PaddedSize,
			fields: fields,
		}, nil
	}
	return checkpoint, errors.New("the signed payload does not contain the named file")
}

// Opens the exact signed range and verifies the plaintext's Git object ID and
// length against the sealed fields carried by the signed file revision.
func (self userHomeBackupSignedCheckpoint) open(sealed []byte) (*sidecar.EvsRecordHeader, []byte, error) {
	if uint64(len(sealed)) != self.size || sha256.Sum256(sealed) != self.digest {
		return nil, nil, errUserHomeBackupInventory
	}
	manifest, err := sidecar.NewEvsManifestKey(self.key)
	if err != nil {
		return nil, nil, err
	}
	fek, err := sidecar.NewEvsFekKey(self.key)
	if err != nil {
		return nil, nil, err
	}
	segment, err := sidecar.NewEvsSegmentReader(bytes.NewReader(sealed), uint64(len(sealed)), fek)
	if err != nil {
		return nil, nil, err
	}
	header, body, err := segment.OpenRecord(manifest, self.place, self.fileId, nil)
	if err != nil {
		return nil, nil, err
	}
	size := self.fields.GetSize()
	if header.Kind != protocol.EvsRecordKind_EVS_RECORD_CHECKPOINT || header.Generation != self.key.Generation() ||
		header.BodyLength != size || size > sidecar.EvsSegmentMaxByteCount || header.OidKind != self.fields.GetOidKind() {
		return nil, nil, errors.New("the encrypted record does not match the signed checkpoint fields")
	}
	data, err := io.ReadAll(io.LimitReader(body, int64(size)+1))
	if err != nil || uint64(len(data)) != size {
		return nil, nil, fmt.Errorf("read the complete signed checkpoint: %w", errors.Join(err, errUserHomeBackupInventory))
	}
	oid, err := sidecar.EvsGitBlobOid(bytes.NewReader(data), int64(size))
	if err != nil || !bytes.Equal(oid[:], self.fields.GetGitOid()) || !bytes.Equal(oid[:], header.Oid[:len(oid)]) {
		return nil, nil, fmt.Errorf("check the restored Git blob ID: %w", errors.Join(err, errUserHomeBackupInventory))
	}
	return header, data, nil
}
