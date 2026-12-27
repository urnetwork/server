//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// A signed repo access removal covers one of two readers. The next ordinary file
// write must use the covering REMOVE generation and leave a self-contained chain.
func TestE2eEvsFileModeCheckpointAfterReaderRemoval(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := evsFileModeWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "a", 3, nil)
		if err != nil {
			world.FailProgress(t, "enroll writer and readers for removal", err, nil)
		}
		writer, survivor, removed := network.Clients[0], network.Clients[1], network.Clients[2]
		// Use the access log for this repo's readers. The implicit personal
		// policy grants every member device administration over general repos.
		policy := worldAclPolicy(
			`{"src": ["autogroup:member", "autogroup:untagged"], "dst": ["autogroup:self"], "via": ["autogroup:self"], "allow": ["dial", "route"]}`,
		)
		policyPin, err := world.SaveAclPolicy(ctx, network, writer, policy)
		if err != nil {
			t.Fatalf("file signed policy for repo reader grants: %v", err)
		}
		repo, err := network.CreateRepo(ctx, writer, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		repoId := repo.RepoId()
		for _, reader := range []*sidecart3.T3Device{survivor, removed} {
			checkEvsRemovalReader(t, reader, repoId, policyPin.GetVersion(), false)
			pin, err := network.Grant(ctx, writer, repoId, reader.Sidecar().Identity().SidecarId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
			if err != nil {
				t.Fatalf("grant %s reader: %v", reader.Name, err)
			}
			checkEvsRemovalReader(t, reader, repoId, pin.GetVersion(), true)
		}
		keySettings := defaultWorldKeysSettings()
		oldKey, err := worldKeysAwaitGeneration(ctx, survivor, repoId, 1, keySettings)
		if err != nil || oldKey.Generation() != 1 {
			t.Fatalf("the surviving reader's initial generation: %v", err)
		}
		removedKey, err := worldKeysAwaitGeneration(ctx, removed, repoId, oldKey.Generation(), keySettings)
		if err != nil || removedKey.Generation() != oldKey.Generation() || !bytes.Equal(removedKey.Commitment(), oldKey.Commitment()) {
			t.Fatalf("the two readers did not hold the same initial generation: %v", err)
		}

		// A retained file larger than the inline limit, with two similarly small edits.
		initial := strings.Repeat("Ordinary fixture text in a retained file.\n", 2048)
		edited := initial[:8192] + "!" + initial[8193:]
		afterRemoval := edited[:16384] + "?" + edited[16385:]
		fixture := &evsFileModeRepo{writer: writer, repo: repo}
		first := fixture.write(t, ctx, evsFileModePath, initial)
		delta := fixture.write(t, ctx, evsFileModePath, edited)
		refId := readEvsRemovalFile(t, ctx, survivor, repoId, delta, edited)
		if got := readEvsRemovalFile(t, ctx, removed, repoId, delta, edited); got != refId {
			t.Fatalf("the second reader verified ref %s, want %s", got, refId)
		}
		signer := writer.Sidecar().Identity()
		oldChain := storedEvsRemovalChain(t, ctx, world, repoId, refId, signer, delta, first, oldKey, 0)
		if len(oldChain) != 2 ||
			oldChain[0].header.Kind != protocol.EvsRecordKind_EVS_RECORD_CHECKPOINT ||
			oldChain[0].header.BodyLength != uint64(len(initial)) ||
			oldChain[1].header.Kind != protocol.EvsRecordKind_EVS_RECORD_DIFF ||
			oldChain[1].header.BaseRecordId != oldChain[0].header.RecordId ||
			oldChain[1].header.BodyLength >= uint64(len(edited))/2 ||
			!oldChain[1].introduced {
			t.Fatalf("pre-removal version %d has no stored checkpoint and linked small diff", delta.Version)
		}
		t.Logf("pre-removal commit %d used generation %d with a checkpoint and a stored diff", delta.Version, oldKey.Generation())

		pin, err := network.FileStatement(ctx, writer, bridge.SignedType_SIGNED_REPO_REVOKE, &protocol.RepoRevoke{
			RepoId: repoId.Bytes(), Subject: removed.Sidecar().Identity().SidecarId.Bytes(),
		})
		if err != nil {
			t.Fatalf("file signed repo reader removal: %v", err)
		}
		checkEvsRemovalReader(t, removed, repoId, pin.GetVersion(), false)
		checkEvsRemovalReader(t, survivor, repoId, pin.GetVersion(), true)

		// Write performs its own key selection and rotation after the signed change.
		full := fixture.writeAfterRemoval(t, ctx, world, refId, evsFileModePath, afterRemoval)
		newKey, err := worldKeysAwaitGeneration(ctx, survivor, repoId, oldKey.Generation()+1, keySettings)
		if err != nil {
			t.Fatalf("surviving reader's covering generation: %v", err)
		}
		if newKey.Generation() != oldKey.Generation()+1 || newKey.GroupId() != oldKey.GroupId() ||
			newKey.Cause() != sidecar.GkmCauseRemove || newKey.Auth().GetVersion() < pin.GetVersion() ||
			bytes.Equal(newKey.Commitment(), oldKey.Commitment()) {
			t.Fatalf("generation %d, cause %v, auth pin %d did not cover removal %d",
				newKey.Generation(), newKey.Cause(), newKey.Auth().GetVersion(), pin.GetVersion())
		}
		if got := readEvsRemovalFile(t, ctx, survivor, repoId, full, afterRemoval); got != refId {
			t.Fatalf("surviving reader opened ref %s after removal, want %s", got, refId)
		}
		checkpoint := storedEvsRemovalChain(t, ctx, world, repoId, refId, signer, full, delta, newKey, pin.GetVersion())
		if len(checkpoint) != 1 || checkpoint[0].header.Kind != protocol.EvsRecordKind_EVS_RECORD_CHECKPOINT ||
			checkpoint[0].header.BaseRecordId != (sidecar.Id{}) || checkpoint[0].header.BodyLength != uint64(len(afterRemoval)) ||
			!checkpoint[0].introduced {
			t.Fatalf("first write after removal, commit %d, has no single full checkpoint under generation %d", full.Version, newKey.Generation())
		}
		for _, old := range oldChain {
			if checkpoint[0].segmentId == old.segmentId || checkpoint[0].header.RecordId == old.header.RecordId {
				t.Fatal("the stored checkpoint reused a record or segment from the old chain")
			}
		}
		t.Logf("signed removal at auth pin %d; surviving reader opened commit %d under REMOVE generation %d with one full checkpoint",
			pin.GetVersion(), full.Version, newKey.Generation())
	})
}

func checkEvsRemovalReader(t testing.TB, device *sidecart3.T3Device, repoId sidecar.Id, pin uint64, read bool) {
	t.Helper()
	if device.Sidecar().Status().State != sidecar.SidecarStateOnline {
		t.Fatalf("%s is not online at repo access pin %d", device.Name, pin)
	}
	state := device.Follower().VerifiedState()
	if state == nil || state.Pin().GetVersion() < pin {
		t.Fatalf("%s has no verified repo access state at pin %d", device.Name, pin)
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	access := acl.EvsAccess(sidecar.AclSidecarSubject(device.Sidecar().Identity().SidecarId), repoId, sidecar.AclTokenAudienceEvs, time.Now())
	if access.Rights.Has(sidecar.AclEvsRead) != read || access.Rights.Has(sidecar.AclEvsWrite) {
		t.Fatalf("%s at repo access pin %d has rights %v, want read=%t and no write", device.Name, state.Pin().GetVersion(), access.Rights, read)
	}
}

func readEvsRemovalFile(t testing.TB, ctx context.Context, device *sidecart3.T3Device, repoId sidecar.Id, ack *sidecar.EvsWriteResult, want string) sidecar.Id {
	t.Helper()
	client := evsFileModeEvs(t, device)
	var content bytes.Buffer
	info, err := client.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: evsFileModePath, Fresh: true}, &content)
	if err != nil || info == nil || info.PushId != ack.PushId || info.CommitVersion != ack.Version || info.Version != ack.PathVersion {
		t.Fatalf("%s read of commit %d (%s): %+v, %v", device.Name, ack.Version, ack.PushId, info, err)
	}
	if content.String() != want {
		t.Fatalf("%s read unexpected content from commit %d", device.Name, ack.Version)
	}
	return info.RefId
}

// Writes path for the first time after a removal. The write turns the repo's key, and the device that turned it turns
// the repo's names to the new generation at once, by a push of its own beside the write (DESIGN 11.6, the map row), so
// the ref may hold one version that is no write, right before this write or right after it. Every other version of the
// ref is one of the fixture's acknowledged writes, once, at the version and under the push id its writer was answered.
func (self *evsFileModeRepo) writeAfterRemoval(t testing.TB, ctx context.Context, world *World, refId sidecar.Id, path, body string) *sidecar.EvsWriteResult {
	t.Helper()
	ack, err := self.repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(body), Size: int64(len(body))})
	if err != nil || ack == nil || ack.PathVersion == 0 {
		t.Fatalf("%s write %s after a removal: acknowledgement %+v, error %v", self.writer.Name, path, ack, err)
	}
	self.writes = append(self.writes, evsFileModeWrite{path: path, body: body, ack: ack})
	pushes, err := readEvsRefPushes(ctx, world, self.repo.RepoId(), refId)
	if err != nil {
		t.Fatalf("the ref's versions after commit %d (%s): %v", ack.Version, ack.PushId, err)
	}
	written := slices.DeleteFunc(slices.Clone(pushes), func(push *evsRefPush) bool { return push.turnsNames })
	if 1 < len(pushes)-len(written) || !slices.EqualFunc(written, self.writes, func(push *evsRefPush, write evsFileModeWrite) bool {
		return push.version == write.ack.Version && push.pushId == write.ack.PushId
	}) {
		t.Fatalf("the ref holds %s after commit %d (%s), want its %d acknowledged writes and at most one turn of its names",
			evsRefPushList(pushes), ack.Version, ack.PushId, len(self.writes))
	}
	return ack
}

// The entry of the acknowledged write in the window of the durable head, which has to be the ref's newest write
// (checkEvsNewestWrite). The names turn only for a REMOVE generation, and to it: under any other key the head is the
// acknowledged write itself. The statements of every version chain from the ref's start to the head.
func evsRemovalWindowEntry(t testing.TB, ctx context.Context, world *World, repoId sidecar.Id, refId sidecar.Id, head *protocol.EvsHead, ack *sidecar.EvsWriteResult, key *sidecar.EvsRepoKey) *sidecar.EvsWindowEntry {
	t.Helper()
	headVersion := head.GetVersion()
	headChain, err := sidecar.EvsChainFromBytes(head.GetChain())
	if err != nil {
		t.Fatal(err)
	}
	pushes, err := readEvsRefPushes(ctx, world, repoId, refId)
	if err != nil {
		t.Fatalf("the ref's versions through the durable head %d, for acknowledgement %d (%s): %v", headVersion, ack.Version, ack.PushId, err)
	}
	if err := checkEvsNewestWrite(pushes, ack, headVersion); err != nil {
		t.Fatalf("durable %v", err)
	}
	if pushes[headVersion-1].chain != headChain {
		t.Fatalf("durable head %d (push %x) is not on the chain of the ref's versions %s", headVersion, head.GetPushId(), evsRefPushList(pushes))
	}
	if epoch := evsservice.EvsHeadCurrentEpoch(head); ack.Version < headVersion && (key.Cause() != sidecar.GkmCauseRemove || epoch != key.Generation()) {
		t.Fatalf("durable head %s turned the names to generation %d after acknowledgement %d (%s) under generation %d of cause %v, want a turn to a REMOVE generation alone",
			evsRefPushList(pushes[headVersion-1:headVersion]), epoch, ack.Version, ack.PushId, key.Generation(), key.Cause())
	}
	window, err := evsservice.EvsHeadWindow(head)
	if err != nil {
		t.Fatalf("durable head has no readable window: %v", err)
	}
	start := evsservice.EvsHeadWindowFirstVersion(head)
	if ack.Version < start || uint64(len(window)) <= ack.Version-start {
		t.Fatalf("the window of durable head %d holds %d versions from %d, not acknowledgement %d (%s)", headVersion, len(window), start, ack.Version, ack.PushId)
	}
	return window[ack.Version-start]
}

type evsRemovalRecord struct {
	segmentId  [sha256.Size]byte
	header     *sidecar.EvsRecordHeader
	introduced bool
}

// Observe the stored records associated with the acknowledgement. The batch
// statement authenticates the entry locators, and the surviving reader's
// generation key opens the segments those locators name.
func storedEvsRemovalChain(t testing.TB, ctx context.Context, world *World, repoId sidecar.Id, refId sidecar.Id, signer *sidecar.SidecarIdentity, ack *sidecar.EvsWriteResult, previous *sidecar.EvsWriteResult, key *sidecar.EvsRepoKey, minimumPin uint64) []evsRemovalRecord {
	t.Helper()
	host := world.T3().Host()
	first, err := host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	place, err := sidecar.ReadEvsRepoPlace(ctx, first, repoId)
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := host.Blobs.Cluster(place.ClusterId)
	if err != nil {
		t.Fatal(err)
	}
	settings := evsservice.DefaultEvsSettings()
	settings.InstanceFormat = sidecar.EvsRepoFormat2
	headStore := evsservice.NewHeadStore(host.ClockOrReal(), nil, nil, settings, sidecar.NewNoopLogger())
	stored, err := headStore.ReadCluster(ctx, metadata, repoId, refId)
	if err != nil {
		t.Fatal(err)
	}
	entry := evsRemovalWindowEntry(t, ctx, world, repoId, refId, stored.Head, ack, key)
	record, err := evsservice.ReadRecord(ctx, evsservice.NewRecordCache(settings), metadata, entry.Place)
	if err != nil {
		t.Fatal(err)
	}
	if record.Type != protocol.EvsBatchRecordType_EVS_BATCH_PUSH || record.RepoId != repoId ||
		record.RefId != refId || record.PushId != ack.PushId || record.SignerSidecarId != signer.SidecarId {
		t.Fatalf("stored batch record does not match acknowledgement %d (%s)", ack.Version, ack.PushId)
	}
	statementBytes, payloadBytes, err := sidecar.ParseEvsPushRecordBody(record.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !entry.Names(ack.PushId, sidecar.EvsStatementSha256(statementBytes)) {
		t.Fatalf("the window does not bind commit %d's stored statement", ack.Version)
	}
	statement, err := sidecar.ParseEvsStatementFormat2(statementBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := statement.Verify(signer.IdentityPublicKey); err != nil {
		t.Fatal(err)
	}
	push := statement.Push
	if !bytes.Equal(push.GetPushId(), ack.PushId.Bytes()) || !bytes.Equal(push.GetRepoId(), repoId.Bytes()) ||
		!bytes.Equal(push.GetRefId(), refId.Bytes()) || protocol.EvsRefMode(push.GetRefMode()) != protocol.EvsRefMode_EVS_REF_FILE ||
		push.GetGeneration() != key.Generation() || !bytes.Equal(push.GetGroupId(), key.GroupId().Bytes()) ||
		!bytes.Equal(push.GetGenerationCommitment(), key.Commitment()) || push.GetAuth().GetVersion() < minimumPin {
		t.Fatalf("commit %d does not bind its file ref, generation %d and minimum pin %d", ack.Version, key.Generation(), minimumPin)
	}
	payload, err := sidecar.EvsCheckStoredPayload(statement, payloadBytes)
	if err != nil {
		t.Fatal(err)
	}
	var file *protocol.EvsEntryVersion
	for _, change := range payload.Changes {
		if !change.WritesEntry() {
			continue
		}
		version := &protocol.EvsEntryVersion{}
		if err := proto.Unmarshal(change.EntryVersion, version); err != nil {
			t.Fatal(err)
		}
		if protocol.EvsEntryKind(version.GetKind()) == protocol.EvsEntryKind_EVS_ENTRY_FILE {
			if file != nil {
				t.Fatalf("commit %d wrote more than one file", ack.Version)
			}
			file = version
		}
	}
	if file == nil || file.GetVersion() != ack.PathVersion || !bytes.Equal(file.GetPushId(), ack.PushId.Bytes()) ||
		file.GetPrevCommitVersion() != previous.Version || !bytes.Equal(file.GetPrevPushId(), previous.PushId.Bytes()) ||
		file.GetVersioning() != uint32(protocol.EvsVersioning_EVS_VERSIONING_KEPT) {
		t.Fatalf("commit %d does not hold the acknowledged retained file update", ack.Version)
	}
	manifest, err := sidecar.NewEvsManifestKey(key)
	if err != nil {
		t.Fatal(err)
	}
	fields, err := sidecar.EvsOpenFieldsFormat2(manifest, file.GetSealedFields(), file.GetVersioning())
	if err != nil {
		t.Fatal(err)
	}
	fileId, err := sidecar.IdFromBytes(fields.GetFileId())
	if err != nil {
		t.Fatal(err)
	}
	fek, err := sidecar.NewEvsFekKey(key)
	if err != nil {
		t.Fatal(err)
	}
	segmentCluster, err := host.Blobs.SegmentCluster()
	if err != nil {
		t.Fatal(err)
	}
	chain := make([]evsRemovalRecord, 0, len(file.GetChain()))
	for _, locator := range file.GetChain() {
		if protocol.EvsLocatorKind(locator.GetKind()) != protocol.EvsLocatorKind_EVS_LOCATOR_SEGMENT || len(locator.GetId()) != sha256.Size {
			t.Fatalf("commit %d has an unexpected locator of kind %d", ack.Version, locator.GetKind())
		}
		id := [sha256.Size]byte(locator.GetId())
		object, err := segmentCluster.Get(ctx, evsservice.SegmentKey(repoId, id))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(io.LimitReader(object.Body, sidecar.EvsSegmentMaxByteCount+1))
		object.Body.Close()
		if err != nil || sha256.Sum256(body) != id {
			t.Fatalf("commit %d's stored segment does not match its locator: %v", ack.Version, err)
		}
		segment, err := sidecar.NewEvsSegmentReader(bytes.NewReader(body), uint64(len(body)), fek)
		if err != nil {
			t.Fatal(err)
		}
		header, _, err := segment.OpenRecord(manifest, sidecar.EvsRecordPlace{Offset: locator.GetOffset(), Length: locator.GetLength()}, fileId, nil)
		if err != nil || header.Generation != key.Generation() {
			t.Fatalf("commit %d's record does not open under generation %d: %v", ack.Version, key.Generation(), err)
		}
		introduced := false
		for _, object := range payload.NewObjects {
			if object.Kind == protocol.EvsNewObjectKind_EVS_NEW_OBJECT_SEGMENT && bytes.Equal(object.Id, id[:]) {
				introduced = true
				break
			}
		}
		chain = append(chain, evsRemovalRecord{segmentId: id, header: header, introduced: introduced})
	}
	return chain
}
