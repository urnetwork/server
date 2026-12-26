//go:build sidecar_pending

package sidecarrestore

// A deleted account's hosted storage, on private Postgres and Redis and T2's fakes with evs's own shred: the account's
// deletion, as the apps make it, queues its storage's deletion with it; from 20 minutes on every repo's keys and content,
// the log, the devices' gkm objects and api's keys for the log go, tombstones alone left, and nothing of another account
// changes. Under a legal hold the keys go the same day, and the ciphertext and the log are kept until it ends. A network
// that is there, or missing with no record of a deletion, keeps everything, and a restore hold stops the job where it
// is. Accounts deleted before the job existed are counted with nothing changed, and only those whose deletion is on
// record are queued. A repo a create, a move or a merge left open goes with the rest, and so does what is left here of
// one that moved home. The world's clock times the job
// and the shreds; the deletion itself is timed by the database host's.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/task"
)

type testDeletedWorld struct {
	*testGraceWorld
	// sidecar.yml's reseed or restore_hold, as the job reads it: called before each look
	pausedNow func() bool
	// called after each run of the job with its stage
	afterStage func(stage string)
	jobErrors  []error
}

func newTestDeletedWorld(t testing.TB, ctx context.Context) *testDeletedWorld {
	t.Helper()
	self := &testDeletedWorld{testGraceWorld: newTestGraceWorld(t, ctx, true)}
	self.clock.AdvanceTo(server.NowUtc().Truncate(time.Millisecond))
	self.host.Tasks.Register(model.DeletedNetworkStorageJobName, func(ctx context.Context, args []byte) error {
		err := RunDeletedNetworkStorageJob(ctx, self.storageDeps(), args)
		if err != nil {
			self.jobErrors = append(self.jobErrors, err)
		}
		if parsed, _ := model.ParseDeletedNetworkStorageArgs(args); parsed != nil && self.afterStage != nil {
			self.afterStage(parsed.Stage)
		}
		return err
	})
	return self
}

// The job's deps, as taskworker's: every metadata write must carry its class from the host's budget.
func (self *testDeletedWorld) storageDeps() *DeletedNetworkStorageDeps {
	sequencerSettings := model.DefaultConfigLogSettings()
	sequencerSettings.Clock = self.clock
	return &DeletedNetworkStorageDeps{
		Blobs:     evsservice.NewBudgetedBlobs(self.host.Blobs),
		Tasks:     self.host.Tasks,
		Budget:    self.host.Budget,
		Clock:     self.clock,
		Sequencer: model.NewConfigLogSequencer(self.first, sequencerSettings, nil),
		Paused:    func() bool { return self.pausedNow != nil && self.pausedNow() },
		Pending: func(ctx context.Context) ([]*sidecar.TaskRequest, error) {
			requests := []*sidecar.TaskRequest{}
			for _, request := range self.host.Tasks.Pending() {
				if request.Name == model.DeletedNetworkStorageJobName {
					requests = append(requests, request)
				}
			}
			return requests, nil
		},
	}
}

// One account with hosted storage: its log, repos with content on both kinds of cluster, two devices' gkm objects, a
// delegation key, api's Redis keys for the log and a stored count.
type testDeletedAccount struct {
	world      *testDeletedWorld
	networkId  server.Id
	ownerId    server.Id
	log        *testLogWorld
	repoIds    []sidecar.Id
	sidecarIds []server.Id
}

func (self *testDeletedWorld) account(label string, states ...protocol.EvsRepoState) *testDeletedAccount {
	self.t.Helper()
	account := &testDeletedAccount{world: self, networkId: server.NewId(), ownerId: server.NewId(), sidecarIds: []server.Id{server.NewId(), server.NewId()}}
	model.Testing_CreateNetwork(self.ctx, account.networkId, label+account.networkId.String()[:8], account.ownerId)
	account.log = newTestLogWorld(self.t, self.ctx, self.first, account.networkId, account.ownerId)
	put := func(cluster sidecar.BlobCluster, key string) {
		self.t.Helper()
		if _, err := cluster.PutIfNoneMatch(self.ctx, key, []byte("sealed "+label), nil); err != nil {
			self.t.Fatal(err)
		}
	}
	segments, err := self.host.Blobs.SegmentCluster()
	if err != nil {
		self.t.Fatal(err)
	}
	for _, state := range states {
		repoId := account.log.placedRepoIn(self.host.Blobs, state, self.clock.Now().Add(-time.Hour))
		account.repoIds = append(account.repoIds, repoId)
		repoKey := sidecar.EvsKeyId(repoId)
		for _, prefix := range []string{"slot/", "idx/", "head/", "log/"} {
			put(self.first, prefix+repoKey+"/0")
		}
		put(segments, "seg/"+repoKey+"/0")
	}
	version := account.log.tip.GetVersion()
	if _, err := model.AdvanceNetworkAclHead(self.ctx, account.networkId, version, account.log.chainAt(version), false); err != nil {
		self.t.Fatal(err)
	}
	if err := model.SetNetworkStoredByteCount(self.ctx, account.networkId, 1000); err != nil {
		self.t.Fatal(err)
	}
	server.Tx(self.ctx, func(tx server.PgTx) {
		for _, sidecarId := range account.sidecarIds {
			server.RaisePgResult(tx.Exec(self.ctx, `
				INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
				VALUES ($1, $2, $3, 'ed25519', 'active', $4)
			`, sidecarId, account.networkId, make([]byte, 32), server.NowUtc()))
		}
	})
	ref := make([]byte, 32)
	ref[0] = 1
	for _, sidecarId := range account.sidecarIds {
		kpKey, err := gkmservice.GkmKeyPackageKey(sidecar.Id(sidecarId), ref)
		if err != nil {
			self.t.Fatal(err)
		}
		dkeyKey, err := gkmservice.GkmDelegationKeyKey(sidecar.Id(account.networkId), append(sidecarId.Bytes(), sidecarId.Bytes()...))
		if err != nil {
			self.t.Fatal(err)
		}
		for _, key := range []string{kpKey, gkmservice.GkmReaderKeyKey(sidecar.Id(sidecarId)), gkmservice.GkmWelcomePointerKey(sidecar.Id(sidecarId), sidecar.NewId(), 1), dkeyKey} {
			put(self.first, key)
		}
	}
	server.Redis(self.ctx, func(r server.RedisClient) {
		for _, key := range model.NetworkLogKeys(account.networkId) {
			server.Raise(r.Set(self.ctx, key, "1", time.Hour).Err())
		}
	})
	return account
}

// Every object of the account on any cluster, by <cluster>/<key>.
func (self *testDeletedAccount) objects() map[string][]byte {
	names := []string{self.networkId.String(), sidecar.EvsKeyId(sidecar.Id(self.networkId))}
	for _, id := range self.repoIds {
		names = append(names, id.String(), sidecar.EvsKeyId(id))
	}
	for _, id := range self.sidecarIds {
		names = append(names, id.String(), sidecar.EvsKeyId(sidecar.Id(id)))
	}
	objects := map[string][]byte{}
	for key, object := range self.world.host.Blobs.Dump() {
		if slices.ContainsFunc(names, func(name string) bool { return strings.Contains(key, name) }) {
			objects[key] = object
		}
	}
	return objects
}

func (self *testDeletedAccount) states() []protocol.EvsRepoState {
	self.world.t.Helper()
	states := []protocol.EvsRepoState{}
	for _, repoId := range self.repoIds {
		object, _ := self.world.repoObject(repoId)
		states = append(states, object.GetState())
	}
	return states
}

func (self *testDeletedAccount) redisKeyCount() int {
	count := int64(0)
	server.Redis(self.world.ctx, func(r server.RedisClient) {
		var err error
		count, err = r.Exists(self.world.ctx, model.NetworkLogKeys(self.networkId)...).Result()
		server.Raise(err)
	})
	return int(count)
}

// The rows of table that name the account's network.
func (self *testDeletedAccount) rowCount(table string) int {
	count := 0
	server.Db(self.world.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.world.ctx, `SELECT count(*) FROM `+table+` WHERE network_id = $1`, self.networkId).Scan(&count))
	})
	return count
}

// All that is left of it: its repos' tombstones, shredded, and their places, and no key, row or count.
func (self *testDeletedAccount) assertGone() {
	self.world.t.Helper()
	self.assertOnlyTombstones()
	for _, state := range self.states() {
		connect.AssertEqual(self.world.t, state, protocol.EvsRepoState_EVS_REPO_SHREDDED)
	}
}

// The same, whatever its repos' tombstones say.
func (self *testDeletedAccount) assertOnlyTombstones() {
	self.world.t.Helper()
	for key := range self.objects() {
		_, rest, _ := strings.Cut(key, "/")
		if !strings.HasPrefix(rest, "repo/") && !strings.HasPrefix(rest, "place/") {
			self.world.t.Fatalf("%s is left of the deleted account", key)
		}
	}
	connect.AssertEqual(self.world.t, self.redisKeyCount(), 0)
	for _, table := range []string{"network", "network_acl_head", "network_quota_state", "sidecar_identity"} {
		connect.AssertEqual(self.world.t, self.rowCount(table), 0)
	}
}

// What of the account nothing may change.
type testDeletedSnapshot struct {
	objects   map[string][]byte
	redisKeys int
	rows      map[string]int
}

func (self *testDeletedAccount) snapshot() *testDeletedSnapshot {
	rows := map[string]int{}
	for _, table := range []string{"network", "network_acl_head", "network_quota_state", "sidecar_identity"} {
		rows[table] = self.rowCount(table)
	}
	return &testDeletedSnapshot{objects: self.objects(), redisKeys: self.redisKeyCount(), rows: rows}
}

func (self *testDeletedAccount) assertUnchanged(before *testDeletedSnapshot) {
	self.world.t.Helper()
	after := self.snapshot()
	connect.AssertEqual(self.world.t, 0 < len(before.objects), true)
	if !maps.EqualFunc(before.objects, after.objects, bytes.Equal) {
		self.world.t.Fatalf("the account's objects changed: %d before, %d after", len(before.objects), len(after.objects))
	}
	connect.AssertEqual(self.world.t, after.redisKeys, before.redisKeys)
	connect.AssertEqual(self.world.t, after.rows, before.rows)
}

// Deletes the account as `bringyourctl network remove` and, with their own checks before it, the apps' routes do, and
// hands what the deletion queued to the world's queue. Answers when the first of it is due.
func (self *testDeletedAccount) delete() time.Time {
	t, ctx := self.world.t, self.world.ctx
	t.Helper()
	clientSession := session.NewLocalClientSession(ctx, "192.0.2.1:1", nil)
	defer clientSession.Cancel()
	outcome := controller.RemoveNetworkAndContacts(clientSession, self.networkId, &self.ownerId, &model.RemoveNetworkStoreSnapshot{}).Outcome
	connect.AssertEqual(t, outcome, model.RemoveNetworkRemoved)

	stages := []string{}
	runAt := time.Time{}
	for _, queued := range task.GetTasks(ctx, task.ListPendingTasks(ctx)...) {
		if !strings.Contains(queued.RunOnceKey, model.DeletedNetworkStorageJobName) {
			continue
		}
		taskArgs := &sidecarhost.SidecarTaskArgs{}
		if err := json.Unmarshal([]byte(queued.ArgsJson), taskArgs); err != nil {
			t.Fatal(err)
		}
		args := &model.DeletedNetworkStorageArgs{}
		if err := json.Unmarshal(taskArgs.Args, args); err != nil {
			t.Fatal(err)
		}
		if args.NetworkId != self.networkId {
			continue
		}
		connect.AssertEqual(t, args.Check(), nil)
		stages = append(stages, args.Stage)
		runAt = queued.RunAt.UTC()
		connect.AssertEqual(t, runAt.UnixMilli(), args.StartMs)
		if err := self.world.host.Tasks.Schedule(ctx, args.Request(runAt, 0)); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(stages)
	connect.AssertEqual(t, stages, []string{model.DeletedNetworkStorageStageRepos, model.DeletedNetworkStorageStageSidecars})
	return runAt
}

// Runs every due request, failing on a run's error.
func (self *testDeletedWorld) run() {
	self.t.Helper()
	self.runDue()
	connect.AssertEqual(self.t, self.jobErrors, []error(nil))
}

// The next request of the job for the network and stage, nil with none.
func (self *testDeletedAccount) pending(stage string) *sidecar.TaskRequest {
	for _, request := range self.world.host.Tasks.Pending() {
		if request.Name != model.DeletedNetworkStorageJobName {
			continue
		}
		args, err := model.ParseDeletedNetworkStorageArgs(request.Args)
		if err != nil {
			self.world.t.Fatal(err)
		}
		if args.Stage == stage && args.NetworkId == self.networkId {
			return request
		}
	}
	return nil
}

// Runs the shreds a first look started to their tombstones, then the look that finds them.
func (self *testDeletedWorld) runShredsAndLookAgain(account *testDeletedAccount) {
	self.t.Helper()
	self.clock.Advance(20 * time.Second)
	self.run()
	self.clock.Advance(10 * time.Minute)
	self.run()
	request := account.pending(model.DeletedNetworkStorageStageRepos)
	if request == nil {
		self.t.Fatal("no look at the repos is pending")
	}
	self.clock.AdvanceTo(request.RunAt)
	self.run()
}

func TestDeletedAccountsHostedStorageGoesAndAnothersStays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDeletedWorld(t, t.Context())
		// one a create and one a move left open among them, which evs itself would not delete
		account := self.account("deleted",
			protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED,
			protocol.EvsRepoState_EVS_REPO_KEYING, protocol.EvsRepoState_EVS_REPO_ARRIVING, protocol.EvsRepoState_EVS_REPO_MOVING)
		other := self.account("other", protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED)
		otherBefore := other.snapshot()

		deleteTime := server.NowUtc()
		runAt := account.delete()
		if early, late := deleteTime.Add(20*time.Minute), server.NowUtc().Add(20*time.Minute); runAt.Before(early.Truncate(time.Millisecond)) || late.Before(runAt) {
			t.Fatalf("due at %s, want 20 minutes after the deletion, %s to %s", runAt, early, late)
		}
		// nothing goes while a token of the account could still be in use
		before := account.objects()
		self.clock.AdvanceTo(runAt.Add(-time.Second))
		self.run()
		connect.AssertEqual(t, maps.EqualFunc(before, account.objects(), bytes.Equal), true)

		// the first look moves every repo under the account's one deletion, naming no signer
		self.clock.AdvanceTo(runAt)
		self.run()
		for _, repoId := range account.repoIds {
			object, _ := self.repoObject(repoId)
			connect.AssertEqual(t, (&EvsRepoRead{Object: object}).MovedUnder(model.DeletedNetworkDeletionId(account.networkId)), true)
			connect.AssertEqual(t, len(object.GetStateSigner()), 0)
		}
		// the log stays until the last repo's shred has ended
		connect.AssertEqual(t, 0 < testKeyCount(t, self.ctx, self.host.Blobs, sidecar.ConfigEntryKeyPrefix(sidecar.Id(account.networkId))), true)

		// the nightly count of a night the repos were still there brings no row of the account back
		connect.AssertEqual(t, model.SetNetworkStoredByteCount(self.ctx, account.networkId, 1000), nil)
		connect.AssertEqual(t, account.rowCount("network_quota_state"), 0)

		self.runShredsAndLookAgain(account)
		account.assertGone()
		for _, repoId := range account.repoIds {
			connect.AssertEqual(t, 0 < self.shredRuns[repoId], true)
		}
		other.assertUnchanged(otherBefore)
		for _, request := range self.host.Tasks.Pending() {
			connect.AssertEqual(t, request.Name == model.DeletedNetworkStorageJobName, false)
		}

		// an operator's request, which has no head, over a log that is gone: it ends, with no error
		args := &model.DeletedNetworkStorageArgs{Stage: model.DeletedNetworkStorageStageRepos, NetworkId: account.networkId, StartMs: runAt.UnixMilli()}
		connect.AssertEqual(t, self.host.Tasks.Schedule(self.ctx, args.Request(self.clock.Now(), 0)), nil)
		self.run()
		account.assertGone()
		other.assertUnchanged(otherBefore)
	})
}

// Repos that moved home before the account's deletion: evs queues a moved repo's frees only once repo/ says moved, and
// here nothing ever did. The deletion queues them, the log stays until nothing of the repo is left, the tombstone stays
// moved, and a repo freed long ago gets no job.
func TestDeletedAccountsMovedRepoIsFreedBeforeItsLogGoes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		active, moved := protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_MOVED
		self := newTestDeletedWorld(t, t.Context())
		account := self.account("moved", active, moved, moved)
		leftId, freedId := account.repoIds[1], account.repoIds[2]
		for key := range self.host.Blobs.Dump() {
			clusterId, objectKey, _ := strings.Cut(key, "/")
			if !strings.Contains(objectKey, sidecar.EvsKeyId(freedId)) || strings.HasPrefix(objectKey, "repo/") || strings.HasPrefix(objectKey, "place/") {
				continue
			}
			cluster, err := self.host.Blobs.Cluster(clusterId)
			if err != nil {
				t.Fatal(err)
			}
			if err := cluster.Delete(self.ctx, objectKey); err != nil {
				t.Fatal(err)
			}
		}
		object, _ := self.repoObject(leftId)
		frees := evsservice.EvsShredArgs(leftId, sidecar.Id(object.GetMigrationId()), false)

		self.clock.AdvanceTo(account.delete())
		self.run()
		connect.AssertEqual(t, slices.ContainsFunc(self.host.Tasks.AllRequests(), func(request *sidecar.TaskRequest) bool {
			return request.Name == evsservice.EvsShredTaskName && bytes.Equal(request.Args, frees)
		}), true)
		connect.AssertEqual(t, 0 < testKeyCount(t, self.ctx, self.host.Blobs, sidecar.ConfigEntryKeyPrefix(sidecar.Id(account.networkId))), true)
		connect.AssertEqual(t, account.pending(model.DeletedNetworkStorageStageLog) == nil, true)
		self.runShredsAndLookAgain(account)
		account.assertOnlyTombstones()
		connect.AssertEqual(t, account.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED, moved, moved})
		connect.AssertEqual(t, self.shredRuns[freedId], 0)
	})
}

// The same under a hold: the moved repo's keys go the same day and are kept nowhere. The rest of it goes too, copied
// first into the hold's own folder, whole and byte for byte (owner decision 1284), and the folder and the log wait for
// the hold's end.
func TestDeletedAccountsMovedRepoLosesItsKeysUnderALegalHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			t.Skip("holds are MG5's")
		}
		moved := protocol.EvsRepoState_EVS_REPO_MOVED
		self := newTestDeletedWorld(t, t.Context())
		held := self.account("held", moved)
		holdEnd := self.clock.Now().Add(30 * 24 * time.Hour).Truncate(time.Millisecond)
		holdKey := held.hold(holdEnd)
		self.clock.AdvanceTo(held.delete())
		self.run()
		self.clock.Advance(10 * time.Minute)
		self.run()
		self.clock.Advance(DefaultDeletedNetworkStorageJobSettings().RecheckInterval)
		self.run()
		repoKey := sidecar.EvsKeyId(held.repoIds[0])
		connect.AssertEqual(t, testKeyCount(t, self.ctx, self.host.Blobs, "slot/"+repoKey+"/"), 0)
		object, _ := self.repoObject(held.repoIds[0])
		folder := "held/" + repoKey + "/" + sidecar.EvsKeyId(sidecar.Id(object.GetMigrationId())) + "/"
		segments, err := self.host.Blobs.SegmentCluster()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range []string{"idx/", "head/", "log/", "seg/"} {
			cluster := self.first
			if family == "seg/" {
				cluster = segments
			}
			_, err := cluster.Head(self.ctx, family+repoKey+"/0")
			if !errors.Is(err, sidecar.ErrBlobNotFound) {
				t.Fatalf("the moved repo's %s: %v, want it gone", family, err)
			}
			copied, err := segments.Get(self.ctx, folder+family+"0")
			if err != nil {
				t.Fatalf("the hold keeps no copy of the moved repo's %s: %v", family, err)
			}
			kept, err := io.ReadAll(copied.Body)
			if err := errors.Join(err, copied.Body.Close()); err != nil || string(kept) != "sealed held" {
				t.Fatalf("the hold's copy of the moved repo's %s: %q %v", family, kept, err)
			}
		}
		for key := range held.objects() {
			if strings.Contains(key, folder) && strings.Contains(key, "slot/") {
				t.Fatalf("the hold keeps a key of the moved repo: %s", key)
			}
		}
		connect.AssertEqual(t, held.pending(model.DeletedNetworkStorageStageLog) != nil, true)

		self.clock.AdvanceTo(holdEnd.Add(2 * time.Hour))
		self.run()
		self.clock.Advance(10 * time.Minute)
		self.run()
		if err := self.first.Delete(self.ctx, holdKey); err != nil {
			t.Fatal(err)
		}
		held.assertOnlyTombstones()
		connect.AssertEqual(t, held.states(), []protocol.EvsRepoState{moved})
	})
}

// Places a hold over the whole network, as api and taskworker do: the row and its object.
func (self *testDeletedAccount) hold(end time.Time) (objectKey string) {
	t, ctx := self.world.t, self.world.ctx
	t.Helper()
	caseId := server.NewId()
	placeTime := self.world.clock.Now().Truncate(time.Millisecond)
	holdBytes, err := sidecar.EncodeHoldRecord(&sidecar.HoldRecord{
		NetworkId:  sidecar.Id(self.networkId),
		CaseId:     sidecar.Id(caseId),
		Kind:       sidecar.HoldKindPreserve2703f,
		Scope:      sidecar.HoldScopeNetwork(),
		PlaceTime:  placeTime,
		ExpireTime: end,
	})
	if err != nil {
		t.Fatal(err)
	}
	objectKey = sidecar.HoldObjectKey(sidecar.Id(self.networkId), sidecar.Id(caseId))
	if _, err := self.world.first.PutIfNoneMatch(ctx, objectKey, holdBytes, nil); err != nil {
		t.Fatal(err)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO abuse_legal_hold (network_id, case_id, part, kind, scope, place_time, expire_time, copy_state)
			VALUES ($1, $2, 0, 'preserve_2703f', '"network"', $3, $4, 'copied')
		`, self.networkId, caseId, placeTime, end))
	})
	return objectKey
}

// A preservation hold blocks and delays nothing of a deletion and shows nowhere (owner decisions 133, 184): beside an
// account with none, one held before its deletion and one held between the deletion and its storage's end get the same
// answer, the same date and lose their keys in the same run. The hold keeps the ciphertext and the log, to its end.
func TestDeletedAccountsKeysGoOnTheSameDayUnderALegalHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			t.Skip("holds are MG5's")
		}
		self := newTestDeletedWorld(t, t.Context())
		free := self.account("free", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		before := self.account("before", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		between := self.account("between", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		accounts := []*testDeletedAccount{free, before, between}
		held := accounts[1:]
		holdEnd := self.clock.Now().Add(30 * 24 * time.Hour).Truncate(time.Millisecond)
		holdKeys := []string{before.hold(holdEnd)}

		// delete holds the answer and what was queued to the same for each; the dates differ by the test's own pace
		runAt := time.Time{}
		for _, account := range accounts {
			started := server.NowUtc()
			due := account.delete()
			if due.Before(started.Add(20*time.Minute).Truncate(time.Millisecond)) || server.NowUtc().Add(20*time.Minute).Before(due) {
				t.Fatalf("due at %s, not 20 minutes after the deletion", due)
			}
			if runAt.Before(due) {
				runAt = due
			}
		}
		holdKeys = append(holdKeys, between.hold(holdEnd))

		segments, err := self.host.Blobs.SegmentCluster()
		if err != nil {
			t.Fatal(err)
		}
		has := func(cluster sidecar.BlobCluster, key string) bool {
			t.Helper()
			_, err := cluster.Head(self.ctx, key)
			if err != nil && !errors.Is(err, sidecar.ErrBlobNotFound) {
				t.Fatal(err)
			}
			return err == nil
		}
		slotOf := func(account *testDeletedAccount) bool {
			return has(self.first, "slot/"+sidecar.EvsKeyId(account.repoIds[0])+"/0")
		}
		self.clock.AdvanceTo(runAt)
		self.run()
		for _, account := range accounts {
			connect.AssertEqual(t, slotOf(account), true)
			connect.AssertEqual(t, account.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
		}
		// the keys of all three go in the run 20 seconds after the move
		self.clock.Advance(20 * time.Second)
		self.run()
		for _, account := range accounts {
			connect.AssertEqual(t, slotOf(account), false)
		}
		self.clock.Advance(10 * time.Minute)
		self.run()
		self.clock.Advance(DefaultDeletedNetworkStorageJobSettings().RecheckInterval)
		self.run()

		free.assertGone()
		kept := []map[string][]byte{}
		for _, account := range held {
			connect.AssertEqual(t, account.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
			connect.AssertEqual(t, has(segments, "seg/"+sidecar.EvsKeyId(account.repoIds[0])+"/0"), true)
			connect.AssertEqual(t, 0 < testKeyCount(t, self.ctx, self.host.Blobs, sidecar.ConfigEntryKeyPrefix(sidecar.Id(account.networkId))), true)
			connect.AssertEqual(t, has(self.first, gkmservice.GkmReaderKeyKey(sidecar.Id(account.sidecarIds[0]))), true)
			connect.AssertEqual(t, account.pending(model.DeletedNetworkStorageStageLog) != nil, true)
			kept = append(kept, account.objects())
		}

		// a day before the hold's end nothing more has gone
		self.clock.AdvanceTo(holdEnd.Add(-24 * time.Hour))
		self.run()
		for index, account := range held {
			connect.AssertEqual(t, maps.EqualFunc(kept[index], account.objects(), bytes.Equal), true)
		}

		// past its end the rest goes; the hold's own object is the hold's, not the account's storage
		self.clock.AdvanceTo(holdEnd.Add(2 * time.Hour))
		self.run()
		self.clock.Advance(10 * time.Minute)
		self.run()
		for index, account := range held {
			if err := self.first.Delete(self.ctx, holdKeys[index]); err != nil {
				t.Fatal(err)
			}
			account.assertGone()
		}
	})
}

// A hold that does not read stops no key's end: the repos move and shred, and only the log's deletion fails and waits.
func TestDeletedAccountsKeysGoWhileHoldsDoNotRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDeletedWorld(t, t.Context())
		account := self.account("unread", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		runAt := account.delete()
		self.clock.AdvanceTo(runAt)
		args := &model.DeletedNetworkStorageArgs{Stage: model.DeletedNetworkStorageStageRepos, NetworkId: account.networkId, StartMs: runAt.UnixMilli()}
		deps := self.storageDeps()
		deps.Blobs = &testHoldsUnreadBlobs{BlobStore: deps.Blobs}
		connect.AssertEqual(t, RunDeletedNetworkStorageJob(self.ctx, deps, args.Request(runAt, 0).Args), nil)
		connect.AssertEqual(t, account.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
		shredQueued := false
		for _, request := range self.host.Tasks.Pending() {
			shredQueued = shredQueued || request.Name != model.DeletedNetworkStorageJobName
		}
		connect.AssertEqual(t, shredQueued, true)

		log := &model.DeletedNetworkStorageArgs{Stage: model.DeletedNetworkStorageStageLog, NetworkId: account.networkId, StartMs: runAt.UnixMilli()}
		err := RunDeletedNetworkStorageJob(self.ctx, deps, log.Request(runAt, 0).Args)
		connect.AssertEqual(t, errors.Is(err, errTestHoldsUnread), true)
		connect.AssertEqual(t, 0 < testKeyCount(t, self.ctx, self.host.Blobs, sidecar.ConfigEntryKeyPrefix(sidecar.Id(account.networkId))), true)
	})
}

// A network whose row is there keeps everything, whatever a request says, as one a restore brought back does; so does
// one that is missing with no record of a deletion. A restore hold stops the job before it judges anything, and between
// two repos, as does a restore that takes the deletion's record back.
func TestDeletedNetworkStorageJobStopsForWhatIsNotDeleted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDeletedWorld(t, t.Context())
		live := self.account("live", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		missing := self.account("missing", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network WHERE network_id = $1`, missing.networkId))
		})
		for _, account := range []*testDeletedAccount{live, missing} {
			before := account.snapshot()
			for _, stage := range []string{model.DeletedNetworkStorageStageRepos, model.DeletedNetworkStorageStageLog, model.DeletedNetworkStorageStageSidecars} {
				args := &model.DeletedNetworkStorageArgs{Stage: stage, NetworkId: account.networkId, StartMs: 1}
				if stage == model.DeletedNetworkStorageStageSidecars {
					args.SidecarIds = account.sidecarIds
				}
				connect.AssertEqual(t, self.host.Tasks.Schedule(self.ctx, args.Request(self.clock.Now(), 0)), nil)
				self.run()
			}
			account.assertUnchanged(before)
		}
		connect.AssertEqual(t, len(self.host.Tasks.Pending()), 0)

		account := self.account("paused", protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		runAt := account.delete()
		self.clock.AdvanceTo(runAt)
		before := account.objects()
		paused := true
		self.pausedNow = func() bool { return paused }
		self.run()
		connect.AssertEqual(t, maps.EqualFunc(before, account.objects(), bytes.Equal), true)
		request := account.pending(model.DeletedNetworkStorageStageRepos)
		connect.AssertEqual(t, request != nil && request.RunAt.Equal(runAt.Add(DefaultDeletedNetworkStorageJobSettings().PausedRecheckInterval)), true)

		// off again when the run starts and when it moves the first repo, on before the second
		looks := 0
		self.pausedNow = func() bool {
			looks += 1
			return 2 < looks
		}
		// the devices' stage looks too, so it runs apart
		sidecars := &model.DeletedNetworkStorageArgs{Stage: model.DeletedNetworkStorageStageRepos, NetworkId: account.networkId, StartMs: runAt.UnixMilli()}
		connect.AssertEqual(t, RunDeletedNetworkStorageJob(self.ctx, self.storageDeps(), sidecars.Request(self.clock.Now(), 0).Args), nil)
		states := account.states()
		slices.Sort(states)
		connect.AssertEqual(t, states, []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_SHREDDING})

		// a restore that takes the deletion's record back after the run read it: nothing more moves
		record := func(from server.Id, to server.Id) {
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(self.ctx, `UPDATE deleted_network SET network_id = $2 WHERE network_id = $1`, from, to))
			})
		}
		elsewhere := server.NewId()
		looks = 0
		self.pausedNow = func() bool {
			looks += 1
			if looks == 2 {
				record(account.networkId, elsewhere)
			}
			return false
		}
		connect.AssertEqual(t, RunDeletedNetworkStorageJob(self.ctx, self.storageDeps(), sidecars.Request(self.clock.Now(), 0).Args), nil)
		connect.AssertEqual(t, looks, 2)
		states = account.states()
		slices.Sort(states)
		connect.AssertEqual(t, states, []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_SHREDDING})
		record(elsewhere, account.networkId)

		// and once it is lifted the rest goes
		self.pausedNow = nil
		self.clock.AdvanceTo(request.RunAt)
		self.run()
		self.runShredsAndLookAgain(account)
		account.assertGone()
	})
}

// An account deleted before the job existed left its log and repos with no row that leads to them. The count changes
// nothing and queues nothing; what is queued on its word is only what has a deletion on record.
func TestDeletedNetworkStorageSurveyCountsAndQueuesOnlyWhatIsOnRecord(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDeletedWorld(t, t.Context())
		live := self.account("live", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		old := self.account("old", protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_SHREDDED)
		lost := self.account("lost", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		// deleted as before: the rows go, the record is written, nothing is queued
		connect.AssertEqual(t, model.RemoveNetworkWithStoreSnapshot(self.ctx, old.networkId, nil, &model.RemoveNetworkStoreSnapshot{}).Outcome, model.RemoveNetworkRemoved)
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network WHERE network_id = $1`, lost.networkId))
		})
		liveBefore, lostBefore := live.snapshot(), lost.snapshot()
		before := self.host.Blobs.Dump()

		// just deleted, its own job may be under way for all the count knows: left out, and said
		survey, err := SurveyDeletedNetworkStorage(self.ctx, self.storageDeps())
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, []int{survey.LogCount, survey.NetworkCount, survey.RecentCount, survey.UnderWayCount, len(survey.LogMissing), len(survey.Deleted), len(survey.Unrecorded)}, []int{3, 1, 1, 0, 0, 0, 1})

		self.clock.Advance(DefaultDeletedNetworkStorageJobSettings().SurveySettleInterval + time.Hour)
		survey, err = SurveyDeletedNetworkStorage(self.ctx, self.storageDeps())
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, []int{survey.LogCount, survey.NetworkCount, survey.RecentCount, survey.UnderWayCount, len(survey.LogMissing), len(survey.Deleted), len(survey.Unrecorded)}, []int{3, 1, 0, 0, 0, 1, 1})
		connect.AssertEqual(t, survey.Deleted[0].Record.NetworkId, old.networkId)
		connect.AssertEqual(t, survey.Deleted[0].Record.Source, model.NetworkDeletionSourceAccount)
		// its log names the repo of its base too, which evs never got
		connect.AssertEqual(t, []int{survey.Deleted[0].RepoCount, survey.Deleted[0].LeftCount}, []int{4, 2})
		connect.AssertEqual(t, len(survey.Nameless), 0)
		connect.AssertEqual(t, survey.Deleted[0].Held, false)
		connect.AssertEqual(t, survey.Deleted[0].Err, nil)
		connect.AssertEqual(t, survey.Unrecorded[0].Record.NetworkId, lost.networkId)
		connect.AssertEqual(t, maps.EqualFunc(before, self.host.Blobs.Dump(), bytes.Equal), true)
		connect.AssertEqual(t, len(self.host.Tasks.AllRequests()), 0)

		queued, err := QueueDeletedNetworkStorage(self.ctx, self.storageDeps(), survey)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, queued, 1)
		self.run()
		self.runShredsAndLookAgain(old)
		connect.AssertEqual(t, old.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_SHREDDED})
		connect.AssertEqual(t, testKeyCount(t, self.ctx, self.host.Blobs, sidecar.ConfigEntryKeyPrefix(sidecar.Id(old.networkId))), 0)
		connect.AssertEqual(t, old.redisKeyCount(), 0)
		live.assertUnchanged(liveBefore)
		lost.assertUnchanged(lostBefore)

		survey, err = SurveyDeletedNetworkStorage(self.ctx, self.storageDeps())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, []int{survey.LogCount, len(survey.Deleted), len(survey.Unrecorded)}, []int{2, 0, 1})
	})
}

// A deletion whose own job is under way is left out of the count and can't be queued a second time, also days on and
// between its repos and its log stage, when every repo is shredded and only the log is left: a second repos stage would
// read a log that is just being deleted.
func TestDeletedNetworkStorageSurveyLeavesOutADeletionUnderWay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDeletedWorld(t, t.Context())
		account := self.account("between", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		counts := func() []int {
			t.Helper()
			survey, err := SurveyDeletedNetworkStorage(self.ctx, self.storageDeps())
			if err != nil {
				t.Fatal(err)
			}
			if queued, err := QueueDeletedNetworkStorage(self.ctx, self.storageDeps(), survey); err != nil || queued != 0 {
				t.Fatalf("queued %d, %v", queued, err)
			}
			return []int{survey.LogCount, survey.UnderWayCount, survey.RecentCount, len(survey.LogMissing), len(survey.Deleted)}
		}
		runAt := account.delete()
		connect.AssertEqual(t, counts(), []int{1, 1, 0, 0, 0})
		self.clock.AdvanceTo(runAt)
		self.run()
		connect.AssertEqual(t, counts(), []int{1, 1, 0, 0, 0})

		// the restore hold goes on as the repos stage ends, so the log stage it queued waits
		paused := false
		self.pausedNow = func() bool { return paused }
		self.afterStage = func(stage string) {
			paused = paused || account.pending(model.DeletedNetworkStorageStageLog) != nil
		}
		self.runShredsAndLookAgain(account)
		connect.AssertEqual(t, account.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED})
		connect.AssertEqual(t, account.pending(model.DeletedNetworkStorageStageRepos) == nil, true)
		connect.AssertEqual(t, account.pending(model.DeletedNetworkStorageStageLog) != nil, true)
		connect.AssertEqual(t, counts(), []int{1, 1, 0, 0, 0})
		self.clock.Advance(30 * 24 * time.Hour)
		connect.AssertEqual(t, counts(), []int{1, 1, 0, 0, 0})

		// even one queued by hand is the request that is there, still at its log stage
		args := &model.DeletedNetworkStorageArgs{Stage: model.DeletedNetworkStorageStageRepos, NetworkId: account.networkId, StartMs: 1}
		connect.AssertEqual(t, self.host.Tasks.Schedule(self.ctx, args.Request(self.clock.Now(), 0)), nil)
		connect.AssertEqual(t, account.pending(model.DeletedNetworkStorageStageRepos) == nil, true)
		self.pausedNow, self.afterStage = nil, nil
		self.run()
		account.assertGone()
		connect.AssertEqual(t, counts(), []int{0, 0, 0, 0, 0})
	})
}

// A log somebody else removed names no repo, so what its repos hold would stay with nobody knowing: the request stays in
// the queue, the count names the account, and the deletion goes on by itself once the log is back.
func TestDeletedNetworkStorageKeepsAMissingLogVisible(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDeletedWorld(t, t.Context())
		account := self.account("missing", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		runAt := account.delete()
		prefix := sidecar.ConfigEntryKeyPrefix(sidecar.Id(account.networkId))
		entries := map[string][]byte{}
		for key := range self.host.Blobs.Dump() {
			if _, rest, _ := strings.Cut(key, "/"); strings.HasPrefix(rest, prefix) {
				// Dump answers an object's key and metadata before its body
				object, err := self.first.Get(self.ctx, rest)
				if err != nil {
					t.Fatal(err)
				}
				entries[rest], err = io.ReadAll(object.Body)
				if err := errors.Join(err, object.Body.Close()); err != nil {
					t.Fatal(err)
				}
				if err := self.first.Delete(self.ctx, rest); err != nil {
					t.Fatal(err)
				}
			}
		}
		connect.AssertEqual(t, 0 < len(entries), true)

		self.clock.AdvanceTo(runAt)
		self.run()
		connect.AssertEqual(t, account.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		self.clock.Advance(10 * 24 * time.Hour)
		self.run()
		request := account.pending(model.DeletedNetworkStorageStageRepos)
		connect.AssertEqual(t, request != nil && request.RunAt.Equal(self.clock.Now().Add(DefaultDeletedNetworkStorageJobSettings().StuckRecheckInterval)), true)
		survey, err := SurveyDeletedNetworkStorage(self.ctx, self.storageDeps())
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, []int{survey.LogCount, survey.UnderWayCount, survey.RecentCount, len(survey.LogMissing), len(survey.Deleted)}, []int{0, 0, 0, 1, 0})
		connect.AssertEqual(t, survey.LogMissing[0].NetworkId, account.networkId)

		for key, body := range entries {
			if _, err := self.first.PutIfNoneMatch(self.ctx, key, body, nil); err != nil {
				t.Fatal(err)
			}
		}
		self.clock.AdvanceTo(request.RunAt)
		self.run()
		self.runShredsAndLookAgain(account)
		account.assertGone()
	})
}

// Repos a merge and a whole move left open are ended like the rest, by the step evs refuses, before and after their
// seal, and their network's log after them; so is one a merge brought, its receipt dropped. One whose repo/ names no
// network can't be told to be the account's, so it stays with the log that names it, looked at again a day on, while
// every other repo goes. A log that ends before the head the deletion found names no repo to trust, so nothing is
// shredded by it.
func TestDeletedNetworkStorageEndsAnOpenMergeAndLeavesWhatItCannotTell(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDeletedWorld(t, t.Context())
		rewrite := func(repoId sidecar.Id, change func(object *protocol.EvsRepoObject)) {
			t.Helper()
			object, etag := self.repoObject(repoId)
			change(object)
			objectBytes, err := sidecar.MarshalEvsRepoObject(object)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := self.first.PutIfMatch(self.ctx, sidecar.EvsRepoObjectKey(repoId), etag, objectBytes, nil); err != nil {
				t.Fatal(err)
			}
		}
		arriving := func(state protocol.EvsRepoState) func(object *protocol.EvsRepoObject) {
			return func(object *protocol.EvsRepoObject) {
				object.State = state
				object.MigrationId = sidecar.NewId().Bytes()
				if sidecar.EvsRepoMergeArrival(state) {
					object.MigrationSourceGenesis = bytes.Repeat([]byte{1}, 32)
				}
				if state == protocol.EvsRepoState_EVS_REPO_WHOLE_SEALED {
					object.MovedGkmFloor = 1
					object.MigrationGroupForms = bytes.Repeat([]byte{4}, sidecar.GkmWholeFormsInventoryByteCount)
				}
			}
		}
		active := protocol.EvsRepoState_EVS_REPO_ACTIVE
		merging := self.account("merging", active, active, active, active, active)
		for index, state := range []protocol.EvsRepoState{
			protocol.EvsRepoState_EVS_REPO_MERGE_ARRIVING, protocol.EvsRepoState_EVS_REPO_MERGE_SEALED,
			protocol.EvsRepoState_EVS_REPO_WHOLE_ARRIVING, protocol.EvsRepoState_EVS_REPO_WHOLE_SEALED,
		} {
			rewrite(merging.repoIds[index], arriving(state))
		}
		rewrite(merging.repoIds[4], func(object *protocol.EvsRepoObject) {
			object.MigrationActivationReceipt = bytes.Repeat([]byte{1}, sidecar.EvsMergeActivationReceiptByteCount)
		})
		unnamed := self.account("unnamed", active, active)
		rewrite(unnamed.repoIds[1], func(object *protocol.EvsRepoObject) {
			arriving(protocol.EvsRepoState_EVS_REPO_MERGE_ARRIVING)(object)
			object.NetworkId = nil
		})

		runAt := merging.delete()
		if due := unnamed.delete(); runAt.Before(due) {
			runAt = due
		}
		self.clock.AdvanceTo(runAt)
		self.run()
		self.runShredsAndLookAgain(unnamed)
		merging.assertGone()

		connect.AssertEqual(t, unnamed.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_MERGE_ARRIVING})
		connect.AssertEqual(t, 0 < testKeyCount(t, self.ctx, self.host.Blobs, sidecar.ConfigEntryKeyPrefix(sidecar.Id(unnamed.networkId))), true)
		request := unnamed.pending(model.DeletedNetworkStorageStageRepos)
		connect.AssertEqual(t, request != nil && request.RunAt.Equal(self.clock.Now().Add(24*time.Hour)), true)
		connect.AssertEqual(t, unnamed.pending(model.DeletedNetworkStorageStageLog) == nil, true)

		// its request stays in the queue for good, so the operator's count names the repo, under way or not
		for _, underWay := range []bool{true, false} {
			deps := self.storageDeps()
			if !underWay {
				deps.Pending = func(ctx context.Context) ([]*sidecar.TaskRequest, error) { return nil, nil }
				self.clock.Advance(DefaultDeletedNetworkStorageJobSettings().SurveySettleInterval + time.Hour)
			}
			survey, err := SurveyDeletedNetworkStorage(self.ctx, deps)
			if err != nil {
				t.Fatal(err)
			}
			connect.AssertEqual(t, survey.Nameless, []*DeletedNetworkNamelessRepo{{NetworkId: unnamed.networkId, RepoId: unnamed.repoIds[1], State: protocol.EvsRepoState_EVS_REPO_MERGE_ARRIVING}})
			connect.AssertEqual(t, []int{survey.UnderWayCount, len(survey.UnderWayUnread)}, map[bool][]int{true: {1, 0}, false: {0, 0}}[underWay])
		}

		short := self.account("short", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		short.delete()
		args := &model.DeletedNetworkStorageArgs{
			Stage: model.DeletedNetworkStorageStageRepos, NetworkId: short.networkId, StartMs: 1,
			HeadVersion: short.log.tip.GetVersion() + 1, HeadChain: make([]byte, 32),
		}
		err := RunDeletedNetworkStorageJob(self.ctx, self.storageDeps(), args.Request(self.clock.Now(), 0).Args)
		connect.AssertEqual(t, errors.Is(err, model.ErrDowngradeGraceLogOffHead), true)
		connect.AssertEqual(t, short.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
	})
}

// With no head row, a network with no log names no repo. Where objects stand in the log's place and none is an entry,
// its repos are unknown, not none: neither a plan's end nor a deletion goes on by them, and the objects stay.
func TestALogWithNoEntryIsNotALogWithNoRepo(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDeletedWorld(t, t.Context())
		networkId := server.NewId()
		read := func() ([]sidecar.Id, error) {
			return model.DowngradeGraceRepoIds(self.ctx, self.storageDeps().Sequencer, &model.DowngradeGraceDue{NetworkId: networkId})
		}
		repoIds, err := read()
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(repoIds), 0)

		if _, err := self.first.PutIfNoneMatch(self.ctx, sidecar.ConfigEntryKeyPrefix(sidecar.Id(networkId))+"00000000000000000001", []byte("no entry"), nil); err != nil {
			t.Fatal(err)
		}
		_, err = read()
		connect.AssertEqual(t, errors.Is(err, model.ErrDowngradeGraceLogUnread), true)

		server.Tx(self.ctx, func(tx server.PgTx) {
			model.RecordNetworkDeletionInTx(tx, self.ctx, networkId, model.NetworkDeletionSourceAccount, server.NowUtc())
		})
		before := self.host.Blobs.Dump()
		args := &model.DeletedNetworkStorageArgs{Stage: model.DeletedNetworkStorageStageRepos, NetworkId: networkId, StartMs: 1}
		err = RunDeletedNetworkStorageJob(self.ctx, self.storageDeps(), args.Request(self.clock.Now(), 0).Args)
		connect.AssertEqual(t, errors.Is(err, model.ErrDowngradeGraceLogUnread), true)
		connect.AssertEqual(t, maps.EqualFunc(before, self.host.Blobs.Dump(), bytes.Equal), true)
		connect.AssertEqual(t, len(self.host.Tasks.AllRequests()), 0)

		// the job fails the same way for good, so the operator's count names the account while its request waits
		deps := self.storageDeps()
		deps.Pending = func(ctx context.Context) ([]*sidecar.TaskRequest, error) {
			return []*sidecar.TaskRequest{args.Request(self.clock.Now(), 0)}, nil
		}
		survey, err := SurveyDeletedNetworkStorage(self.ctx, deps)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, survey.UnderWayCount, 1)
		connect.AssertEqual(t, len(survey.UnderWayUnread), 1)
		connect.AssertEqual(t, survey.UnderWayUnread[0].Record.NetworkId, networkId)
		connect.AssertEqual(t, errors.Is(survey.UnderWayUnread[0].Err, model.ErrDowngradeGraceLogUnread), true)
	})
}

func TestDeletedNetworkStorageJobRefusesArgsAndDepsItCannotUse(t *testing.T) {
	networkId := server.NewId()
	host := sidecartest.NewFakeHost(t.Context(), sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), nil, nil, nil)
	deps := &DeletedNetworkStorageDeps{Blobs: host.Blobs, Tasks: host.Tasks, Budget: host.Budget}
	for _, args := range []*model.DeletedNetworkStorageArgs{
		{},
		{Stage: model.DeletedNetworkStorageStageRepos, StartMs: 1},
		{Stage: model.DeletedNetworkStorageStageRepos, NetworkId: networkId},
		{Stage: "all", NetworkId: networkId, StartMs: 1},
		{Stage: model.DeletedNetworkStorageStageSidecars, NetworkId: networkId, StartMs: 1},
		{Stage: model.DeletedNetworkStorageStageRepos, NetworkId: networkId, StartMs: 1, HeadVersion: 3, HeadChain: []byte("short")},
	} {
		err := RunDeletedNetworkStorageJob(t.Context(), deps, args.Request(time.Time{}, 0).Args)
		connect.AssertEqual(t, errors.Is(err, ErrDeletedNetworkStorageArgs), true)
	}
	connect.AssertEqual(t, errors.Is(RunDeletedNetworkStorageJob(t.Context(), deps, []byte("no args")), ErrDeletedNetworkStorageArgs), true)
	good := (&model.DeletedNetworkStorageArgs{Stage: model.DeletedNetworkStorageStageRepos, NetworkId: networkId, StartMs: 1}).Request(time.Time{}, 0).Args
	connect.AssertEqual(t, errors.Is(RunDeletedNetworkStorageJob(t.Context(), &DeletedNetworkStorageDeps{Blobs: host.Blobs, Tasks: host.Tasks}, good), ErrDeletedNetworkStorageDeps), true)
	settings := DefaultDeletedNetworkStorageJobSettings()
	settings.RecheckInterval = 0
	connect.AssertEqual(t, errors.Is(RunDeletedNetworkStorageJob(t.Context(), &DeletedNetworkStorageDeps{Blobs: host.Blobs, Tasks: host.Tasks, Budget: host.Budget, Settings: settings}, good), ErrDeletedNetworkStorageDeps), true)
	connect.AssertEqual(t, len(host.Tasks.AllRequests()), 0)
	connect.AssertEqual(t, len(host.Blobs.Dump()), 0)
}

// An active repo a merge brought carries the merge's receipt, which no other state may: the move to shredding drops it,
// as evs's own transitions do. Before, such a repo was refused every time, so neither a plan's end nor a restore's
// orphan path could ever shred it.
func TestMoveToShreddingTakesARepoAMergeBrought(t *testing.T) {
	host := sidecartest.NewFakeHost(t.Context(), sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), nil, nil, nil)
	cluster, err := host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	networkId, repoId, deletionId := server.NewId(), sidecar.NewId(), sidecar.NewId()
	objectBytes, err := sidecar.MarshalEvsRepoObject(&protocol.EvsRepoObject{
		RepoId: repoId.Bytes(), Kind: protocol.RepoKind_REPO_KIND_GENERAL, State: protocol.EvsRepoState_EVS_REPO_ACTIVE,
		Format: sidecar.EvsRepoFormat1, NetworkId: sidecar.Id(networkId).Bytes(), MovedGkmFloor: 2,
		MigrationActivationReceipt: bytes.Repeat([]byte{1}, sidecar.EvsMergeActivationReceiptByteCount),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cluster.PutIfNoneMatch(t.Context(), sidecar.EvsRepoObjectKey(repoId), objectBytes, nil); err != nil {
		t.Fatal(err)
	}
	read, err := RereadRepo(t.Context(), cluster, networkId, repoId)
	if err != nil {
		t.Fatal(err)
	}
	moved, err := MoveRepoToShreddingUnsigned(t.Context(), &RepoShredMove{}, read, networkId, repoId, deletionId, sidecartest.DefaultClockStart())
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, moved.MovedUnder(deletionId), true)
	connect.AssertEqual(t, len(moved.Object.GetMigrationActivationReceipt()), 0)
	connect.AssertEqual(t, moved.Object.GetMovedGkmFloor(), uint64(2))
}

var errTestHoldsUnread = errors.New("test: hold/ does not read")

// Blobs whose clusters fail every read under hold/.
type testHoldsUnreadBlobs struct {
	sidecar.BlobStore
}

func (self *testHoldsUnreadBlobs) Cluster(clusterId string) (sidecar.BlobCluster, error) {
	cluster, err := self.BlobStore.Cluster(clusterId)
	if err != nil {
		return nil, err
	}
	return &testHoldsUnreadCluster{BlobCluster: cluster}, nil
}

func (self *testHoldsUnreadBlobs) FirstCluster() (sidecar.BlobCluster, error) {
	cluster, err := self.BlobStore.FirstCluster()
	if err != nil {
		return nil, err
	}
	return &testHoldsUnreadCluster{BlobCluster: cluster}, nil
}

type testHoldsUnreadCluster struct {
	sidecar.BlobCluster
}

func (self *testHoldsUnreadCluster) List(ctx context.Context, prefix string, startAfter string, maxCount int) ([]*sidecar.BlobInfo, bool, error) {
	if strings.HasPrefix(prefix, "hold/") {
		return nil, false, errTestHoldsUnread
	}
	return self.BlobCluster.List(ctx, prefix, startAfter, maxCount)
}
