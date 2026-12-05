//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// The phone's real sealed mirror applies segment retention to the fixture's
// verified holder reads, pinned repo and unsent draft.
func TestE2eUserHome5PrivatePhoneMirrorRetention(t *testing.T) {
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatal("the private phone cache fixture requires a namespace with only loopback up")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		const networkName = "sam-home-phone-cache"
		phoneRoot := t.TempDir()
		settings := DefaultWorldSettings()
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.Sidecar.StoreBackendForDevice = func(name string) (sidecar.SidecarStoreBackend, error) {
			if name != networkName+"-1" {
				return nil, nil
			}
			return sidecar.NewSidecarOsBackend(phoneRoot)
		}
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		settings.KeyResyncInterval = time.Second
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, networkName, 3, nil)
		if err != nil {
			world.FailProgress(t, "admit Sam's laptop, phone and NAS", err, nil)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, false, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("prepare the private Community authoring fixture: %v", err)
		}
		if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
			t.Fatalf("the private phone cache fixture requires Community, got %s", tier)
		}
		laptop, phone, nas := network.Clients[0], network.Clients[1], network.Clients[2]
		if phone.Name != networkName+"-1" {
			t.Fatal("the phone must be the device using the fixture's persistent state directory")
		}
		material := configureUserHomeStore(ctx, t, world, network, laptop, phone, nas)
		ordinary := authorUserHome3History(ctx, t, laptop, material)
		pinnedRepo, err := network.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		pinnedId := pinnedRepo.RepoId()
		for _, member := range []*sidecart3.T3Device{laptop, phone} {
			if _, err := network.Grant(ctx, laptop, pinnedId, member.Sidecar().Identity().SidecarId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
				t.Fatal(err)
			}
		}
		pinnedKey, err := worldKeysAwaitGeneration(ctx, laptop, pinnedId, 1, defaultWorldKeysSettings())
		if err != nil {
			t.Fatal(err)
		}
		pinned := authorUserHome3History(ctx, t, laptop, &userHomeStoreMaterial{repoId: pinnedId, laptopKey: pinnedKey})
		ordinary.awaitKeys(ctx, t, phone)
		pinned.awaitKeys(ctx, t, phone)

		writer := newUserHomeStoreClient(laptop.Sidecar(), nas.Sidecar().Identity())
		reader := newUserHomeStoreClient(phone.Sidecar(), nas.Sidecar().Identity())
		defer writer.CloseIdleConnections()
		defer reader.CloseIdleConnections()
		tickets := userHomeStoreTicketKeys(ctx, t, world)
		nasRoot := t.TempDir()
		openHolder := func() *userHomeStoreHolder {
			return startUserHomeStoreHolder(ctx, t, world, nas, laptop, phone, tickets, material.repoId, nasRoot)
		}
		holder := openHolder()
		defer holder.close(t)
		for _, object := range ordinary.objects {
			requireUserHomeStorePut(ctx, t, writer, object, http.StatusCreated)
		}
		points := ordinary.readCatalog(ctx, t, phone, reader)

		phoneClient, err := phone.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		cache, err := phoneClient.MirrorSegmentCache()
		if err != nil {
			t.Fatal(err)
		}
		rememberCommitted := func(repoId sidecar.Id, digest [sha256.Size]byte, sealed []byte) {
			t.Helper()
			admission, err := cache.PutSegment(repoId, digest, bytes.NewReader(sealed))
			if err != nil {
				t.Fatalf("cache the verified checkpoint in the phone's mirror: %v", err)
			}
			if cleared, err := cache.MarkClean(admission); err != nil || !cleared {
				t.Fatalf("confirm the cached checkpoint's holder custody: %t, %v", cleared, err)
			}
		}
		if err := cache.SetRepoPinned(pinnedId, true); err != nil {
			t.Fatalf("pin the repo on the phone's mirror: %v", err)
		}
		pinnedMirror, err := sidecar.NewEvsMirror(phoneClient, pinnedId, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := controlPlaneAwait(ctx, 30*time.Second, 100*time.Millisecond, func() (bool, error) {
			return phoneClient.Format2Admitted(), nil
		}); err != nil {
			t.Fatalf("wait for the phone's Format 2 scope: %v", err)
		}
		if result, err := pinnedMirror.Sync(ctx); err != nil || result == nil || result.MissingCount != 0 {
			t.Fatalf("sync the pinned repository to the phone's disk: %v", err)
		}
		pinnedRef, ok, err := pinnedMirror.Store().Ref(pinned.refId)
		if err != nil || !ok || pinnedRef.Version != 2 || pinnedRef.Chain != pinned.chain {
			t.Fatalf("the phone disk lacks the pinned repository's verified ref: %v", err)
		}
		pinnedProof := &userHomeBackupSignedRef{RefId: pinnedRef.RefId, Chain: pinnedRef.Chain}
		for _, pushId := range pinned.pushIds {
			pinnedProof.Records = append(pinnedProof.Records, readUserHomeBackupMirror(t, pinnedMirror.Store(), sidecar.EvsMirrorRecordKey(pushId, 0), sidecar.EvsSegmentMaxByteCount))
		}
		pinnedPoints := pinned.verify(ctx, t, phone, pinnedProof)
		for i, point := range pinnedPoints {
			sealed := readUserHomeBackupMirror(t, pinnedMirror.Store(), sidecar.EvsMirrorSegmentKey(point.digest[:]), int64(point.size))
			requireUserHome3Revision(t, point, sealed, pinned.contents[i])
			rememberCommitted(pinnedId, point.digest, sealed)
		}

		phoneKey, err := phone.Gkm.RepoKey(ctx, material.repoId, ordinary.generation)
		if err != nil || phoneKey == nil {
			t.Fatalf("open the phone's generation for its pending draft: %v", err)
		}
		draftText := strings.Repeat("Sam's offline notes still need to reach the holder.\n", 256)
		draftPath := "pending-phone-notes.txt"
		draft := sealUserHomeStoreObject(t, phoneKey, draftText)
		if _, err := cache.PutSegment(material.repoId, draft.id, bytes.NewReader(draft.sealed)); err != nil {
			t.Fatalf("keep the unsent draft in the phone's mirror: %v", err)
		}
		for i, point := range points {
			sealed := readUserHome3Segment(ctx, t, reader, point.digest, int64(point.size))
			requireUserHome3Revision(t, point, sealed, ordinary.contents[i])
			rememberCommitted(material.repoId, point.digest, sealed)
		}
		// Reading the earlier version makes it newer in the cache's own access order.
		requireUserHome3Revision(t, points[0], readUserHome5CacheSegment(t, cache, material.repoId, points[0].digest, points[0].size), ordinary.contents[0])
		before, err := cache.Trim(0)
		if err != nil || before.ByteCount <= 1 {
			t.Fatalf("measure the phone's sealed mirror segments: %+v, %v", before, err)
		}
		capacity := before.ByteCount - 1
		after, err := cache.Trim(capacity)
		if err != nil || after.EvictedSegmentCount != 1 || after.ByteCount > capacity || after.ByteCount+after.EvictedByteCount != before.ByteCount {
			t.Fatalf("apply cache pressure to the phone's sealed mirror: %+v, %v", after, err)
		}
		t.Logf("cache pressure removed one segment and reduced the phone's sealed segment bytes from %d to %d", before.ByteCount, after.ByteCount)

		holder.close(t)
		requireUserHomeStoreOffline(ctx, t, reader, &userHomeStoreObject{id: points[1].digest})
		oldIdentity := phone.Sidecar().Identity()
		oldSidecarId, oldClientId := oldIdentity.SidecarId, oldIdentity.ClientId
		if err := phone.Restart(ctx); err != nil {
			t.Fatalf("restart the enrolled phone on its cache disk: %v", err)
		}
		identity := phone.Sidecar().Identity()
		if identity.SidecarId != oldSidecarId || identity.ClientId != oldClientId {
			t.Fatal("the restarted phone did not reopen its existing enrollment")
		}
		world.socketsLock.Lock()
		delete(world.socketsStarted, phone)
		world.socketsLock.Unlock()
		if err := world.StartSockets(ctx, phone); err != nil {
			t.Fatal(err)
		}
		if err := world.AwaitSockets(ctx, phone, nil); err != nil {
			t.Fatal(err)
		}
		reader = newUserHomeStoreClient(phone.Sidecar(), nas.Sidecar().Identity())
		defer reader.CloseIdleConnections()
		reopenedClient, err := phone.EvsClient()
		if err != nil || reopenedClient == phoneClient {
			t.Fatalf("open a new client over the phone's persisted mirror: %v", err)
		}
		if err := controlPlaneAwait(ctx, 30*time.Second, 100*time.Millisecond, func() (bool, error) {
			return reopenedClient.Format2Admitted(), nil
		}); err != nil {
			t.Fatalf("wait for the reopened phone's Format 2 scope: %v", err)
		}
		retainedKey, err := worldKeysAwaitGeneration(ctx, phone, material.repoId, ordinary.generation, defaultWorldKeysSettings())
		if err != nil || retainedKey == nil {
			t.Fatalf("open the restarted phone's repo generation: %v", err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, phone, pinnedId, pinned.generation, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("open the restarted phone's pinned repo generation: %v", err)
		}
		for index := range points {
			points[index].key = retainedKey
		}
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		reopened, err := reopenedClient.MirrorSegmentCache()
		if err != nil {
			t.Fatal(err)
		}
		used, err := reopened.Trim(0)
		if err != nil || used.ByteCount != after.ByteCount {
			t.Fatalf("the reopened mirror did not keep the same sealed segment bytes: %+v, %v", used, err)
		}
		if err := reopened.ReadSegment(material.repoId, points[1].digest, io.Discard); !errors.Is(err, sidecar.ErrSidecarStoreAbsent) {
			t.Fatalf("the least recently used clean segment did not stay absent after reopening: %v", err)
		}
		requireUserHome3Revision(t, points[0], readUserHome5CacheSegment(t, reopened, material.repoId, points[0].digest, points[0].size), ordinary.contents[0])
		reopenedPinned, err := reopenedClient.Mirror(pinnedId)
		if err != nil {
			t.Fatal(err)
		}
		ref, ok, err := reopenedPinned.Ref(pinnedRef.RefId)
		if err != nil || !ok || ref.Version != pinnedRef.Version || ref.Chain != pinnedRef.Chain {
			t.Fatalf("the reopened mirror lost the original pinned ref: %v", err)
		}
		pinnedProof = &userHomeBackupSignedRef{RefId: ref.RefId, Chain: ref.Chain}
		for _, pushId := range pinned.pushIds {
			pinnedProof.Records = append(pinnedProof.Records, readUserHomeBackupMirror(t, reopenedPinned, sidecar.EvsMirrorRecordKey(pushId, 0), sidecar.EvsSegmentMaxByteCount))
		}
		for i, point := range pinned.verify(ctx, t, phone, pinnedProof) {
			sealed := readUserHome5CacheSegment(t, reopened, pinnedId, point.digest, point.size)
			requireUserHome3Revision(t, point, sealed, pinned.contents[i])
		}
		sealedDraft := readUserHome5CacheSegment(t, reopened, material.repoId, draft.id, uint64(len(draft.sealed)))
		draftBytes, err := openUserHomeUpgradePayload(retainedKey, draft, sealedDraft)
		if err != nil || string(draftBytes) != draftText {
			t.Fatalf("recover the exact unsent draft from the offline phone disk: %v", err)
		}
		t.Log("with the NAS listener and hosted EVS stopped, the reopened phone disk kept the independently verified pinned history, recently read checkpoint and exact pending draft")

		reopenedHolder := openHolder()
		defer reopenedHolder.close(t)
		serving := readUserHome3Segment(ctx, t, reader, points[1].digest, int64(points[1].size))
		requireUserHome3Revision(t, points[1], serving, ordinary.contents[1])
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		laptopClient, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		verifyUserHome5ResumedDraft(ctx, t, reopenedClient.Repo(material.repoId), laptopClient.Repo(material.repoId),
			identity.SidecarId, draftPath, draftBytes)
		t.Log("the NAS still served the locally evicted checkpoint, and the laptop verified the phone's signed draft publish and removal after reconnecting")
	})
}

// Reads the exact signed locator's bytes through the phone's local mirror cache.
func readUserHome5CacheSegment(t testing.TB, cache *sidecar.EvsMirrorSegmentCache, repoId sidecar.Id, digest [sha256.Size]byte, size uint64) []byte {
	t.Helper()
	var sealed bytes.Buffer
	if err := cache.ReadSegment(repoId, digest, &sealed); err != nil || uint64(sealed.Len()) != size {
		t.Fatalf("read the exact saved cache segment: %v", err)
	}
	return sealed.Bytes()
}

// The recovered bytes enter the normal signed publish and removal calls.
// A different device verifies both receipts and the absence of a current file.
func verifyUserHome5ResumedDraft(ctx context.Context, t testing.TB, writer, reader *sidecar.EvsRepo, signer sidecar.Id, path string, draft []byte) {
	t.Helper()
	checkAbsent := func(phase string) {
		t.Helper()
		var body bytes.Buffer
		info, err := reader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
		if !errors.Is(err, sidecar.ErrEvsPathAbsent) || info != nil || body.Len() != 0 {
			t.Fatalf("the laptop could open the draft %s: %v", phase, err)
		}
	}
	checkAbsent("before the phone published it")
	published, err := writer.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(draft), Size: int64(len(draft)), Versioning: sidecar.EvsVersioningOn})
	if err != nil || published == nil {
		t.Fatalf("publish the reopened draft through the phone's signed writer: %v", err)
	}
	var got bytes.Buffer
	opened, err := reader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &got)
	if err != nil || opened == nil || opened.PushId != published.PushId || opened.SignerSidecarId != signer ||
		opened.CommitVersion != published.Version || !bytes.Equal(got.Bytes(), draft) {
		t.Fatalf("the laptop did not verify the exact resumed write: %v", err)
	}
	removed, err := writer.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Remove: true})
	if err != nil || removed == nil || removed.Version != published.Version+1 {
		t.Fatalf("remove the published draft in the next signed commit: %v", err)
	}
	checkAbsent("after the signed removal")
	history, err := reader.History(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
	if err != nil || history == nil || len(history.Versions) != 2 {
		t.Fatalf("verify the draft's publish and removal history: %v", err)
	}
	latest, original := history.Versions[0], history.Versions[1]
	if !latest.Removed || latest.PushId != removed.PushId || latest.SignerSidecarId != signer ||
		original.Removed || original.PushId != published.PushId || original.SignerSidecarId != signer {
		t.Fatal("the verified history did not retain exactly the phone's original publish and its removal")
	}
}
