//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-8 for a Team whose window ends with nothing that pays for its hosted copies. What a plan's end does to the copies
// of a person's own network, and to a Team's on credits, is in TestE2eUserHome8, TestE2eUserHome8MoveDown and
// TestE2eUserHome8TeamOnCredits.
package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/taskworker/work"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"google.golang.org/protobuf/proto"
)

// Acme's Team window ends. The hosted store refuses what adds to it, in one refusal the ref's head records, and keeps
// the signed history of the Team's repo through day 60 of the downgrade worker's clock. Ana and a Member keep their roles
// and still read it. A new Team window opens the store for writing again.
func TestE2eUserHome8TeamRenewed(t *testing.T) {
	reportUserCase(t, "HOME-8", "hosted-to-store")
	requireUserHomeDowngradePrivateNetwork(t)
	e2eTestEnv().Run(t, runUserHome8TeamLapse)
}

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
	requireUserHomeDowngradeLimits(ctx, t, world, phone, model.NetworkTierFree)
	requireUserHomeDowngradeReadScope(ctx, t, phone, world.T3().Api().ServiceOrigin("evs"), repoId)
	requireUserHomeDowngradeTeamRoles(ctx, t, team, member, phone, grant)
	if err := worldGrantTeamTier(ctx, team.NetworkId, settings.GrantPeriod); err != nil {
		t.Fatal(err)
	}
	requireUserHomeDowngradeTier(ctx, t, team.NetworkId, model.NetworkTierTeam)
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
	if grace, err := worldStorageGrace(ctx, team.NetworkId); err != nil || grace != nil {
		t.Fatalf("the renewed Team is still in its lapse's grace: %+v, %v", grace, err)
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

// The task worker's two passes over a plan's end, at a time: what the lower tier's quota takes back, and the grace of
// the hosted copies, whose pass must look at a lapsed network however long ago its plan ended, and at a renewed one.
func runUserHome8QuotaPass(ctx context.Context, t testing.TB, at time.Time) {
	t.Helper()
	if result, err := model.ApplyNetworkDowngrades(ctx, at, nil); err != nil || result.ErrorCount != 0 {
		t.Fatalf("run the production downgrade pass at %s: %+v, %v", at, result, err)
	}
	if result, err := work.DowngradeGracePassAt(ctx, at, &work.DowngradeGracePassArgs{}); err != nil || result.LookedCount == 0 {
		t.Fatalf("run the production grace pass at %s: %+v, %v", at, result, err)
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
	grace, err := worldStorageGrace(ctx, networkId)
	if err != nil || grace == nil || grace.Kind == model.NetworkDowngradeGraceKindChosen || grace.Refusal == nil {
		t.Fatalf("the quota service holds no lapse's grace for the network: %+v, %v", grace, err)
	}
	quota := grace.Refusal
	if quota.LimitKey != "storage" || quota.Limit != 0 || quota.Used < stored || !quota.Upgrade || quota.RetryAfterMs != 0 {
		t.Fatalf("the grace refuses the network's hosted growth with %+v, want {storage, 0, at least %d, upgrade}", quota, stored)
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
