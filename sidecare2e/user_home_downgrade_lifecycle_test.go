//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-8 follows the original signed hosted history across a Pro exit and a
// Team lapse. Sam copies that history to the NAS fixture before authorizing
// ordinary EVS repo retirement. Acme keeps the same history through day 60
// of the quota worker's clock and resumes writes with a new Team grant.
// Plan-specific notices, timed migration, lapse mail and site-loss recovery
// require their own implementation and coverage.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

// Two independent private networks exercise the supported storage lifecycle
// at a chosen exit and a lapsed Team grant.
func TestE2eUserHome8(t *testing.T) {
	requireUserHomeDowngradePrivateNetwork(t)
	t.Run("chosen-exit-signed-nas-and-retirement", func(t *testing.T) {
		e2eTestEnv().Run(t, runUserHome8ChosenExit)
	})
	t.Run("team-lapse-signed-history-and-renewal", func(t *testing.T) {
		e2eTestEnv().Run(t, runUserHome8TeamLapse)
	})
}

// Ship the original signed checkpoints and their sealed proof through the
// NAS fixture, then drive the explicitly approved hosted repo's shred job.
func runUserHome8ChosenExit(t testing.TB) {
	defer worldInstallTeamData(1 << 30)()
	settings := userHomeDowngradeWorldSettings()
	settings.Blocks = append(settings.Blocks, WorldBlockSockets)
	settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
	world := NewWorld(t, settings)
	defer world.Close()
	ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
	defer cancel()

	const networkName = "sam-retained"
	network, err := world.AddNetwork(ctx, networkName, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	gate, closeGate, err := world.T3().AddGate("home8-retirement")
	if err != nil {
		t.Fatal(err)
	}
	defer closeGate()
	endPro := startUserHome8Pro(ctx, t, world, network, networkName)
	laptop, phone, nas := network.Clients[0], network.Clients[1], network.Clients[2]
	material := configureUserHomeStore(ctx, t, world, network, laptop, phone, nas)
	defer installUserHome8PublishedNames(gate, network.NetworkId, laptop.Follower().VerifiedState().Pin().GetVersion())()
	writer := userHomeDowngradeRepo(t, laptop, material.repoId)
	reader := userHomeDowngradeRepo(t, phone, material.repoId)
	contents := []string{
		strings.Repeat("Sam's first signed hosted travel log.\n", 1800),
		strings.Repeat("Sam's updated signed hosted travel log.\n", 1800),
	}
	proof, _, objects := exportUserHomeBackupSignedRef(ctx, t, laptop, phone, material, contents)
	revisions := make([]*sidecar.EvsWriteResult, 0, len(proof.Records))
	for index, encoded := range proof.Records {
		record, _, err := sidecar.ParseEvsBatchRecordFormat2(encoded)
		if err != nil {
			t.Fatal(err)
		}
		version := uint64(index + 1)
		revisions = append(revisions, &sidecar.EvsWriteResult{PushId: record.PushId, Version: version, PathVersion: version})
	}
	storage := snapshotUserHome8Hosted(ctx, t, world, material.repoId, proof.RefId, revisions[len(revisions)-1], objects)
	if !bytes.Equal(storage.head.Head.GetChain(), proof.Chain[:]) {
		t.Fatal("the durable hosted head does not match the phone's signed archive chain")
	}
	stored := reconcileUserHomeDowngradeStoredBytes(ctx, t, world, network.NetworkId)
	endPro()
	left := requireUserHomeDowngradeExit(ctx, t, network.NetworkId, model.NetworkTierPro)
	// the hosted store is closed only for a log its person moved home (owner decision 1188)
	defer moveUserHomeDowngradeLogHome(ctx, network.NetworkId)()
	requireUserHomeDowngradeLimits(ctx, t, world, phone, model.NetworkTierFree)
	applyUserHomeDowngradeQuota(ctx, t, world)
	storage.requireQuotaRefusal(ctx, t, network.NetworkId, writer, reader, "new-before-move.txt", stored)
	runUserHome8QuotaPass(ctx, t, left.Add(29*24*time.Hour))
	requireUserHome8Revisions(ctx, t, reader, laptop.Sidecar().Identity(), proof.RefId, userHomeBackupSignedPath, contents, revisions)
	storage.requireRetained(ctx, t)

	// Export the signed proof as its own sealed object. After reopening the
	// holder, the laptop reconstructs it from disk alongside both originals.
	proofBytes, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	archiveKey, err := laptop.Gkm.RepoKey(ctx, material.repoId, material.phoneKey.Generation())
	if err != nil {
		t.Fatal(err)
	}
	if archiveKey == nil || archiveKey.RepoId() != material.repoId || archiveKey.Generation() != material.phoneKey.Generation() {
		t.Fatal("the laptop has no independently delivered key for the signed proof")
	}
	proofObject := sealUserHomeStoreObject(t, material.phoneKey, string(proofBytes))
	archiveObjects := append(objects[:len(objects):len(objects)], proofObject)
	ticketKeys := userHomeStoreTicketKeys(ctx, t, world)
	holderRoot := t.TempDir()
	holder := startUserHomeStoreHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, holderRoot)
	defer holder.close(t)
	uploader := newUserHomeStoreClient(phone.Sidecar(), nas.Sidecar().Identity())
	defer uploader.CloseIdleConnections()
	for _, object := range archiveObjects {
		requireUserHomeStorePut(ctx, t, uploader, object, http.StatusCreated)
	}
	requireUserHomeStoreDisk(ctx, t, holder.store, archiveObjects...)
	holder.close(t)

	state := laptop.Follower().VerifiedState()
	archiveKeysByGeneration := map[uint64]*sidecar.EvsRepoKey{}
	keyOf := func(generation uint64) (*sidecar.EvsRepoKey, error) {
		key, err := laptop.Gkm.RepoKey(ctx, material.repoId, generation)
		if err != nil {
			return nil, err
		}
		if key == nil || key.RepoId() != material.repoId || key.Generation() != generation {
			return nil, errors.New("the laptop did not obtain the requested archive generation")
		}
		archiveKeysByGeneration[generation] = key
		return key, nil
	}
	// Path epochs and content generations may differ. Keep every key the
	// original proof requires so the later read has no hosted dependency.
	if _, err := proof.checkpoints(state, material.repoId, keyOf); err != nil {
		t.Fatalf("the independent laptop cannot authenticate the original history: %v", err)
	}
	archiveReader := newUserHomeStoreClient(laptop.Sidecar(), nas.Sidecar().Identity())
	defer archiveReader.CloseIdleConnections()
	requireArchive := func() {
		t.Helper()
		reopened := startUserHomeStoreHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, holderRoot)
		defer reopened.close(t)
		sealedProof := requireUserHomeStoreGet(ctx, t, archiveReader, proofObject)
		recoveredProof, err := openUserHomeUpgradePayload(archiveKey, proofObject, sealedProof)
		var recovered userHomeBackupSignedRef
		if err != nil || !bytes.Equal(recoveredProof, proofBytes) || json.Unmarshal(recoveredProof, &recovered) != nil {
			t.Fatalf("read the exact original signed proof from the reopened NAS: %v", err)
		}
		verified, err := recovered.checkpoints(state, material.repoId, func(generation uint64) (*sidecar.EvsRepoKey, error) {
			key := archiveKeysByGeneration[generation]
			if key == nil {
				return nil, errors.New("the local archive does not hold that generation")
			}
			return key, nil
		})
		if err != nil || len(verified) != len(objects) {
			t.Fatalf("authenticate both original checkpoints from the reopened NAS: %v", err)
		}
		for index, checkpoint := range verified {
			object := objects[index]
			sealed := requireUserHomeStoreGet(ctx, t, archiveReader, object)
			if sha256.Sum256(sealed) != object.id || checkpoint.digest != object.id {
				t.Fatalf("the archive checkpoint %d differs from the signed original", index+1)
			}
			_, body, err := checkpoint.open(sealed)
			if err != nil || string(body) != contents[index] {
				t.Fatalf("open original revision %d from the reopened NAS: %v", index+1, err)
			}
		}
	}
	requireArchive()
	t.Log("Both signed hosted revisions survived the quota freeze and were independently opened from the reopened NAS.")

	if err := writer.Delete(ctx, false); err != nil {
		t.Fatalf("authorize soft deletion of Sam's copied fixture repository: %v", err)
	}
	source := evsservice.NewAclEvsAuthState(gate, nil)
	retireUserHome8Hosted(ctx, t, world, source, network.NetworkId, laptop.Sidecar().Identity().SidecarId, material.repoId, archiveKey.GroupId(), storage)
	requireArchive()
	t.Log("Owner-approved EVS retirement preserved both hosted ciphertext objects through its wait; after shred, the NAS still held the original signed chain and both revisions.")
}

// Obtain and end the private paying window through the same signed store
// paths as the legacy selector. The fake ends the window through a refund.
func startUserHome8Pro(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, name string) func() {
	t.Helper()
	requireUserHomeDowngradeTier(ctx, t, network.NetworkId, model.NetworkTierFree)
	settings := computetest.DefaultFakeStoresSettings()
	stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Settings: settings, Seed: t.Name(), Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stores.Close)
	const productId = "supporter_monthly_26"
	appStore, appSettings := stores.AppStore, settings.AppStore
	t.Cleanup(handlers.Testing_InstallAppleComputeVerifier(appStore.RootCertificate(), appSettings.BundleId, appSettings.AppAppleId, appSettings.Environment, productId))
	purchase, err := appStore.Subscribe(&computetest.FakeApplePurchase{
		ProductId: productId, SubscriptionGroupId: "fixture-pro", AppAccountToken: network.NetworkId.String(), Payer: "Sam fixture buyer", Price: 9990,
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := appStore.SignedTransaction(purchase.TransactionId)
	if err != nil {
		t.Fatal(err)
	}
	credential := "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, name, false, false).Testing_Sign()
	status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/subscription/verify-apple-transaction", credential, &controller.VerifyAppleTransactionArgs{SignedTransaction: signed})
	report := &controller.VerifyStorePurchaseResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, report) != nil || report.Status != controller.VerifyPurchaseStatusCredited {
		t.Fatalf("verify the private Pro purchase: HTTP %d, status %q, %v", status, report.Status, err)
	}
	requireUserHomeDowngradeTier(ctx, t, network.NetworkId, model.NetworkTierPro)
	return func() {
		t.Helper()
		if err := appStore.Downgrade(purchase.OriginalTransactionId, "community-fixture"); err != nil {
			t.Fatal(err)
		}
		notifications := appStore.Notifications()
		postUserHomeDowngradeAppleEvent(ctx, t, world, notifications.Last("DID_CHANGE_RENEWAL_PREF/DOWNGRADE"))
		requireUserHomeDowngradeTier(ctx, t, network.NetworkId, model.NetworkTierPro)
		if err := appStore.Refund(purchase.TransactionId); err != nil {
			t.Fatal(err)
		}
		postUserHomeDowngradeAppleEvent(ctx, t, world, notifications.Last("REFUND"))
		requireUserHomeDowngradeTier(ctx, t, network.NetworkId, model.NetworkTierFree)
	}
}

// Advance the downgrade job's clock, then independently read the original
// history before and after the ordinary Team grant restores writes.
func runUserHome8TeamLapse(t testing.TB) {
	world := NewWorld(t, userHomeDowngradeWorldSettings())
	defer world.Close()
	ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
	defer cancel()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "acme-retained", 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	gate, closeGate, err := world.T3().AddGate("home8-team-quota")
	if err != nil {
		t.Fatal(err)
	}
	defer closeGate()
	ana := team.Owner.Devices()[0]
	member, phone := enrollUserTeam4Member(ctx, t, world, team, ana, "home8-retained-reader", bridge.MemberRole_MEMBER_ROLE_MEMBER)
	writer, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatal(err)
	}
	repoId := writer.RepoId()
	grant, err := team.Grant(ctx, ana, repoId, member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
	if err != nil || grant == nil {
		t.Fatalf("grant the independent Member access to Acme's repo: %v", err)
	}
	defer installUserHome8PublishedNames(gate, team.NetworkId, grant.GetVersion())()
	if _, err := worldKeysAwaitGeneration(ctx, phone, repoId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("deliver the independent Member's repo key: %v", err)
	}
	reader := userHomeDowngradeRepo(t, phone, repoId)
	const path = "acme/handbook.txt"
	contents := []string{
		strings.Repeat("Acme's first hosted handbook.\n", 2000),
		strings.Repeat("Acme's revised hosted handbook.\n", 2100),
	}
	revisions := make([]*sidecar.EvsWriteResult, 0, len(contents))
	for index, content := range contents {
		result, err := writer.Write(ctx, &sidecar.EvsWriteArgs{
			Path: path, Content: strings.NewReader(content), Size: int64(len(content)),
			Versioning: sidecar.EvsVersioningOn, ForceCheckpoint: true,
		})
		version := uint64(index + 1)
		if err != nil || result == nil || result.Version != version || result.PathVersion != version || result.PushId == (sidecar.Id{}) {
			t.Fatalf("publish Acme's retained revision %d: %v", version, err)
		}
		revisions = append(revisions, result)
	}
	var body bytes.Buffer
	head, err := reader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
	if err != nil || head == nil || head.RefId == (sidecar.Id{}) {
		t.Fatalf("identify Acme's main ref from the independent phone: %v", err)
	}
	signer := ana.Sidecar().Identity()
	requireUserHome8Revisions(ctx, t, reader, signer, head.RefId, path, contents, revisions)
	storage := snapshotUserHome8Hosted(ctx, t, world, repoId, head.RefId, revisions[len(revisions)-1], nil)
	limits := requireUserHomeDowngradeLimits(ctx, t, world, phone, model.NetworkTierTeam)
	stored := reconcileUserHomeDowngradeStoredBytes(ctx, t, world, team.NetworkId)

	left := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
	if err := worldEndQuotaProBalance(ctx, team.NetworkId, left); err != nil {
		t.Fatal(err)
	}
	model.UpdateProNetwork(ctx, team.NetworkId)
	requireUserHomeDowngradeTier(ctx, t, team.NetworkId, model.NetworkTierFree)
	if actual := requireUserHomeDowngradeExit(ctx, t, team.NetworkId, model.NetworkTierTeam); !actual.Equal(left) {
		t.Fatalf("the isolated Team grant ended at %s, want %s", actual, left)
	}
	applyUserHomeDowngradeQuota(ctx, t, world)
	const growthPath = "acme/renewal.txt"
	storage.requireQuotaRefusal(ctx, t, team.NetworkId, writer, reader, growthPath, stored)
	for _, day := range []int{30, 60} {
		runUserHome8QuotaPass(ctx, t, left.Add(time.Duration(day)*24*time.Hour))
		requireUserHome8Revisions(ctx, t, reader, signer, head.RefId, path, contents, revisions)
		storage.requireRetained(ctx, t)
	}
	requireUserHomeDowngradeTeamRoles(ctx, t, team, member, phone, grant)
	if err := worldGrantTeamTier(ctx, team.NetworkId, settings.GrantPeriod); err != nil {
		t.Fatal(err)
	}
	if _, _, active := model.NetworkDowngradeTime(ctx, team.NetworkId); active {
		t.Fatal("the renewed Team still has an active downgrade")
	}
	applyUserHomeDowngradeQuota(ctx, t, world)
	if renewed := requireUserHomeDowngradeLimits(ctx, t, world, phone, model.NetworkTierTeam); !maps.Equal(renewed.Limits, limits.Limits) {
		t.Fatal("the original Team quota map was not restored")
	}
	if refusal, err := worldStorageOverLimit(ctx, team.NetworkId); err != nil || refusal != nil {
		t.Fatalf("the reopened Team storage is still over limit: %v, %v", refusal, err)
	}
	const content = "Acme may continue writing after its private Team renewal."
	grown := requireUserHomeDowngradeWrite(ctx, t, writer, growthPath, content)
	if grown.Version != uint64(len(revisions)+1) {
		t.Fatalf("the renewed writer committed at %d instead of extending the original two revisions", grown.Version)
	}
	requireUserHomeDowngradeRead(ctx, t, reader, growthPath, content, grown, signer.SidecarId)
	requireUserHome8Revisions(ctx, t, reader, signer, head.RefId, path, contents, revisions)
	requireUserHomeDowngradeTeamRoles(ctx, t, team, member, phone, grant)
	t.Log("The quota worker's day-30 and day-60 runs preserved Acme's original signed history; Team renewal restored its quota and a subsequent signed write.")
}

// The in-process World does not run taskworker. Supply the same verified
// ACL and production name translation that its downgrade worker reads.
func installUserHome8PublishedNames(gate *sidecar.AclGateCache, networkId server.Id, minVersion uint64) func() {
	model.SetTlsPublishedNamesSource(func(ctx context.Context, id server.Id, at time.Time) ([]*model.TlsPublishedName, error) {
		if id != networkId {
			return nil, fmt.Errorf("HOME-8 downgrade requested published names for unexpected network %s", id)
		}
		snapshot, status := gate.State(sidecar.Id(id))
		if status != sidecar.AclGateLoaded || snapshot == nil || snapshot.Acl == nil || snapshot.Pin.GetVersion() < minVersion {
			return nil, fmt.Errorf("HOME-8 published names unavailable for %s at verified version %d or later (gate %v)", id, minVersion, status)
		}
		return model.TlsPublishedNamesOf(ctx, id, snapshot.Acl.PublishedNames(at)), nil
	})
	return func() { model.SetTlsPublishedNamesSource(nil) }
}

// A timed pass must pick up an over-limit network even after its lapse aged
// beyond the ordinary candidate lookback.
func runUserHome8QuotaPass(ctx context.Context, t testing.TB, at time.Time) {
	t.Helper()
	result, err := model.ApplyNetworkDowngrades(ctx, at, nil)
	if err != nil || result.LookedCount == 0 || result.ErrorCount != 0 {
		t.Fatalf("run the production downgrade pass at %s: %+v, %v", at, result, err)
	}
}

// Each body is freshly reconstructed for the independent member using the
// exact signed push, original signer and file version acknowledged on write.
func requireUserHome8Revisions(ctx context.Context, t testing.TB, reader *sidecar.EvsRepo, signer *sidecar.SidecarIdentity, refId sidecar.Id, path string, contents []string, revisions []*sidecar.EvsWriteResult) {
	t.Helper()
	for index, revision := range revisions {
		var body bytes.Buffer
		info, err := reader.ReadVersion(ctx, &sidecar.EvsReadArgs{RefId: &refId, Path: path, Version: revision.PathVersion, Fresh: true}, &body)
		if err != nil || info == nil || info.RefId != refId || info.CommitVersion != revision.Version || info.Version != revision.PathVersion ||
			info.PushId != revision.PushId || info.SignerSidecarId != signer.SidecarId || info.ClientId != signer.ClientId || body.String() != contents[index] {
			t.Fatalf("fresh signed read of %s revision %d: %v", path, revision.PathVersion, err)
		}
	}
}

// Concrete hosted objects tracked before and after a lifecycle transition.
type userHome8Hosted struct {
	metadata  sidecar.BlobCluster
	repoId    sidecar.Id
	refId     sidecar.Id
	headStore *evsservice.HeadStore
	head      *evsservice.EvsStoredHead
	objects   []userHome8HostedObject
}

// The cluster and original ETag of one repo-owned object.
type userHome8HostedObject struct {
	cluster sidecar.BlobCluster
	key     string
	etag    string
}

// Record exact identities on the real metadata and segment stores.
func snapshotUserHome8Hosted(ctx context.Context, t testing.TB, world *World, repoId, refId sidecar.Id, tip *sidecar.EvsWriteResult, objects []*userHomeStoreObject) *userHome8Hosted {
	t.Helper()
	blobs := world.T3().Host().Blobs
	first, err := blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	place, err := sidecar.ReadEvsRepoPlace(ctx, first, repoId)
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := blobs.Cluster(place.ClusterId)
	if err != nil {
		t.Fatal(err)
	}
	storage := &userHome8Hosted{
		metadata:  cluster,
		repoId:    repoId,
		refId:     refId,
		headStore: evsservice.NewHeadStore(world.T3().Host().ClockOrReal(), nil, nil, evsservice.DefaultEvsSettings(), nil),
	}
	storage.head = storage.readHead(ctx, t)
	if storage.head.Version() != tip.Version || !bytes.Equal(storage.head.Head.GetPushId(), tip.PushId.Bytes()) {
		t.Fatalf("the durable hosted head is not the acknowledged version %d", tip.Version)
	}
	if len(objects) != 0 {
		segments, err := blobs.SegmentCluster()
		if err != nil {
			t.Fatal(err)
		}
		for _, object := range objects {
			key := evsservice.SegmentKey(repoId, object.id)
			info, err := segments.Head(ctx, key)
			if err != nil || info == nil || info.Etag == "" {
				t.Fatalf("locate the retained hosted segment %s: %v", key, err)
			}
			storage.objects = append(storage.objects, userHome8HostedObject{cluster: segments, key: key, etag: info.Etag})
		}
	}
	return storage
}

// The real cluster's head includes operational metadata as well as the
// committed version, signed chain and retained batch window.
func (self *userHome8Hosted) readHead(ctx context.Context, t testing.TB) *evsservice.EvsStoredHead {
	t.Helper()
	head, err := self.headStore.ReadCluster(ctx, self.metadata, self.repoId, self.refId)
	if err != nil || head == nil || head.Absent() || head.Etag == "" {
		t.Fatalf("read durable hosted head %s: %v", self.refId, err)
	}
	return head
}

// Only the one recorded quota refusal may move the head's fence and
// operational metadata. Its commit, window and every segment must survive.
func (self *userHome8Hosted) requireQuotaRefusal(ctx context.Context, t testing.TB, networkId server.Id, writer, reader *sidecar.EvsRepo, path string, stored int64) {
	t.Helper()
	self.requireRetained(ctx, t)
	before := self.head
	if len(before.Head.GetRefused()) != 0 {
		t.Fatal("the original fixture head already contains a refusal")
	}
	quota, err := worldStorageOverLimit(ctx, networkId)
	if err != nil || quota == nil || quota.LimitKey != "storage" || quota.Limit != 0 || quota.Used < stored ||
		!quota.Upgrade || quota.RetryAfterMs != 0 {
		t.Fatalf("the quota service did not restrict the measured hosted bytes at the Community limit: %v, %v", quota, err)
	}
	const content = "A new file would increase hosted storage."
	started := server.NowUtc().UnixMilli()
	ack, err := writer.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(content), Size: int64(len(content))})
	answered := server.NowUtc().UnixMilli()
	refusal, ok := sidecar.EvsErrorOf(err)
	if ack != nil || !ok || refusal.Status != http.StatusPaymentRequired || refusal.Code != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_PAYMENT ||
		refusal.PushId == nil || *refusal.PushId == (sidecar.Id{}) || refusal.OutcomeUnknown ||
		refusal.Quota == nil || refusal.Quota.GetLimitKey() != quota.LimitKey || refusal.Quota.GetLimit() != quota.Limit ||
		refusal.Quota.GetUsed() < stored || !refusal.Quota.GetUpgrade() || refusal.Quota.GetRetryAfterMs() != 0 {
		t.Fatalf("hosted EVS did not return a definite typed storage refusal for the push: %v", err)
	}
	after := self.readHead(ctx, t)
	records, err := sidecar.DecodeEvsRefusals(after.Head.GetRefused())
	if err != nil || len(records) != 1 || records[0].Code != refusal.Code || !records[0].RecordsPush(*refusal.PushId) ||
		records[0].LapsedAt(after.Head.GetWrittenMs()) {
		t.Fatalf("the hosted head does not hold the one live quota refusal for that push: %v", err)
	}
	refusedAt, writtenAt := after.Head.GetRefusedMs(), after.Head.GetWrittenMs()
	if before.Etag == after.Etag || refusedAt <= before.Head.GetRefusedMs() || refusedAt < started ||
		writtenAt < refusedAt || writtenAt < before.Head.GetWrittenMs() || writtenAt > answered {
		t.Fatalf("the quota refusal did not write its fence during the request: started %d, refused %d, written %d, answered %d",
			started, refusedAt, writtenAt, answered)
	}
	expected := evsservice.CloneEvsHead(before.Head)
	expected.Fence += 1
	expected.Refused = after.Head.GetRefused()
	expected.RefusedMs = refusedAt
	expected.WrittenMs = writtenAt
	if !proto.Equal(expected, after.Head) {
		t.Fatalf("the quota refusal changed more than its refusal fence: version %d to %d, fence %d to %d, same chain %t",
			before.Version(), after.Version(), before.Head.GetFence(), after.Head.GetFence(), bytes.Equal(before.Head.GetChain(), after.Head.GetChain()))
	}
	self.head = after
	assertUserHomeUpgradeAbsent(ctx, t, reader, path)
	self.requireRetained(ctx, t)
	t.Logf("The recorded quota refusal raised the fence from %d to %d at the same signed head version %d.",
		before.Head.GetFence(), after.Head.GetFence(), after.Version())
}

// Later quota passes and the not-yet-due retirement retain the complete
// post-refusal head and every original segment.
func (self *userHome8Hosted) requireRetained(ctx context.Context, t testing.TB) {
	t.Helper()
	head := self.readHead(ctx, t)
	if head.Etag != self.head.Etag || !bytes.Equal(head.Bytes, self.head.Bytes) {
		t.Fatalf("the hosted head %s changed outside the one classified refusal: version %d to %d, fence %d to %d",
			self.refId, self.head.Version(), head.Version(), self.head.Head.GetFence(), head.Head.GetFence())
	}
	for _, object := range self.objects {
		info, err := object.cluster.Head(ctx, object.key)
		if err != nil || info == nil || info.Etag != object.etag {
			t.Fatalf("the hosted segment %s changed before retirement was authorized and due: %v", object.key, err)
		}
	}
}

// Run the shipped EVS/GKM job over the real stores, with time and task
// dispatch local to the test. The synthetic clock affects only this worker.
func retireUserHome8Hosted(ctx context.Context, t testing.TB, world *World, source *evsservice.AclEvsAuthState, networkId server.Id, signer, repoId, groupId sidecar.Id, storage *userHome8Hosted) {
	t.Helper()
	deleted, _, err := sidecar.ReadEvsRepoObject(ctx, storage.metadata, repoId)
	if err != nil || deleted == nil || deleted.GetState() != protocol.EvsRepoState_EVS_REPO_DELETED || deleted.GetStateMs() <= 0 {
		t.Fatalf("read the hosted repo's restorable deletion: %v", err)
	}
	deletionId, err := sidecar.IdFromBytes(deleted.GetDeletionId())
	if err != nil {
		t.Fatal(err)
	}
	at := time.UnixMilli(deleted.GetStateMs()).UTC()
	// The device's FileStatement waits for every registered gate at its
	// signed pin before the subsequent DELETE request returns.
	facts, err := source.RepoDeletion(ctx, sidecar.Id(networkId), repoId)
	if err != nil || facts == nil || facts.DeletionId != deletionId || facts.SignerSidecarId != signer ||
		!facts.Time.Equal(at) || facts.Restored || facts.Now {
		t.Fatalf("verify the retirement worker's independent signed deletion: %v", err)
	}
	worker, err := newEvsConcurrencyWorker(world)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.close()
	host := *worker.host
	due := at.Add(7*24*time.Hour + 10*time.Minute)
	clock := sidecartest.NewFakeClock(due.Add(-time.Millisecond))
	tasks := sidecartest.NewFakeTasks(clock, sidecartest.NewFaultQueue(), nil)
	host.Clock, host.Tasks = clock, tasks
	deps := &evsservice.EvsShredDeps{
		Deletions: source,
		ShredGroup: func(ctx context.Context, cluster sidecar.BlobCluster, repoId sidecar.Id, final bool) error {
			return gkmservice.ShredGroup(ctx, &host, cluster, repoId, final, nil)
		},
	}
	run := func(args []byte, want evsservice.EvsShredOutcome) {
		t.Helper()
		got, err := evsservice.RunShred(ctx, &host, deps, args)
		if err != nil || got != want {
			t.Fatalf("run the ordinary EVS shred job at %s: outcome %d, want %d, %v", clock.Now(), got, want, err)
		}
	}
	next := func(at time.Time, final bool) []byte {
		t.Helper()
		requests := tasks.AllRequests()
		if len(requests) == 0 {
			t.Fatal("the retirement worker did not schedule its next pass")
		}
		request := requests[len(requests)-1]
		if request.Name != evsservice.EvsShredTaskName || !request.RunAt.Equal(at) ||
			!bytes.Equal(request.Args, evsservice.EvsShredArgs(repoId, deletionId, final)) {
			t.Fatalf("the retirement worker scheduled the wrong pass for %s", at)
		}
		return request.Args
	}
	requireState := func(want protocol.EvsRepoState) {
		t.Helper()
		object, _, err := sidecar.ReadEvsRepoObject(ctx, storage.metadata, repoId)
		if err != nil || object == nil || object.GetState() != want || !bytes.Equal(object.GetDeletionId(), deletionId.Bytes()) {
			t.Fatalf("read hosted repo state at %s, want %s for the signed deletion: %v", clock.Now(), want, err)
		}
	}
	groupPrefix := gkmservice.GkmGroupPrefix(groupId)
	requireGroup := func(want bool) {
		t.Helper()
		objects, _, err := storage.metadata.List(ctx, groupPrefix, "", 1)
		if err != nil || (len(objects) != 0) != want {
			t.Fatalf("GKM group object presence at %s, want %t: %v", clock.Now(), want, err)
		}
	}
	run(evsservice.EvsShredArgs(repoId, deletionId, false), evsservice.EvsShredWaiting)
	requireGroup(true)
	requireState(protocol.EvsRepoState_EVS_REPO_DELETED)
	storage.requireRetained(ctx, t)
	clock.AdvanceTo(due)
	run(next(due, false), evsservice.EvsShredWaiting)
	requireState(protocol.EvsRepoState_EVS_REPO_SHREDDING)
	requireGroup(true)
	storage.requireRetained(ctx, t)

	settled := due.Add(20 * time.Second)
	clock.AdvanceTo(settled)
	run(next(settled, false), evsservice.EvsShredFirstPassDone)
	requireGroup(false)
	headKey := evsservice.HeadKey(repoId, storage.refId)
	if _, err := storage.metadata.Head(ctx, headKey); !errors.Is(err, sidecar.ErrBlobNotFound) {
		t.Fatalf("the completed first pass did not remove the hosted head %s: %v", headKey, err)
	}
	for _, object := range storage.objects {
		if _, err := object.cluster.Head(ctx, object.key); !errors.Is(err, sidecar.ErrBlobNotFound) {
			t.Fatalf("the completed first pass did not remove %s: %v", object.key, err)
		}
	}
	final := settled.Add(10 * time.Minute)
	clock.AdvanceTo(final)
	run(next(final, true), evsservice.EvsShredShredded)
	requireState(protocol.EvsRepoState_EVS_REPO_SHREDDED)
}
