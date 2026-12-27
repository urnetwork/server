//go:build sidecar_pending

package sidecarrestore

// storage-grace-delete's job on private Postgres and Redis and T2's fakes (FS-136; §11.13.1's delete row, §19.4,
// D-OPS-23, §11.12's shred phases, §21.9): a kill after a move leaves each repo moved and shredded once; a cluster
// takes one network at a time, the earliest ending first, whatever queues its chain meanwhile; a hold stops a repo's
// shred at step 4, which frees the slot once its keys are gone, copies the head into the hold before it goes and
// defers the hosted log's objects; a payment mid-run keeps every repo not yet moved; a repo a create or a migration
// still holds is never shredded and keeps its network's log; one that moved home is freed here before the grace ends; a
// log off its head row shreds nothing; and after the grace nothing of the network's log, repos or keys is left but tombstones (CC3). Every request under one once key
// carries the same args, as server/task's queue keeps them. The world's clock times the job and evs's shreds; the tier
// and the fall are read at the database's clock, so each network fell an hour before real now.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/urnetwork/server/model"
)

type testGraceWorld struct {
	t      testing.TB
	ctx    context.Context
	clock  *sidecartest.FakeClock
	faults *sidecartest.FaultQueue
	host   *sidecartest.FakeHost
	first  sidecar.BlobCluster
	// wraps the deps' blobs, nil for none
	wrap func(sidecar.BlobStore) sidecar.BlobStore
	// the job's settings, nil for the defaults
	settings *DowngradeGraceDeleteSettings
	// the deletion after a plan's end, nil for a job without it
	planEnd *PlanEndDeleteDeps
	// sidecar.yml's mode, "" for on
	mode   server.SidecarDowngradeGraceMode
	paused bool
	// kept from run to run, as taskworker's process keeps it; nil for none
	unread *DowngradeGraceUnreadLogs
	// the evs.shred runs by repo
	shredRuns map[sidecar.Id]int
	// what gkm answers for a repo whose keys it refuses to remove, as over a broken store
	shredGroupErrs map[sidecar.Id]error
	runErrors      []error
}

// A world whose queue runs the job, and evs's own shred when realShred, else a stub that counts. clusterIds are its
// metadata clusters, the first cluster first; none for the fake's one.
func newTestGraceWorld(t testing.TB, ctx context.Context, realShred bool, clusterIds ...string) *testGraceWorld {
	t.Helper()
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	faults := sidecartest.NewFaultQueue()
	hostSettings := sidecartest.DefaultFakeHostSettings()
	if 0 < len(clusterIds) {
		hostSettings.Blobs.MetadataClusterIds = clusterIds
	}
	host := sidecartest.NewFakeHost(ctx, clock, faults, nil, hostSettings)
	first, err := host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	// a grace is only for a network whose hosted log the person moved home (model/network_log_hosted.go)
	t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true}))
	self := &testGraceWorld{t: t, ctx: ctx, clock: clock, faults: faults, host: host, first: first, shredRuns: map[sidecar.Id]int{}, shredGroupErrs: map[sidecar.Id]error{}}
	host.Tasks.Register(DowngradeGraceDeleteJobName, func(ctx context.Context, args []byte) error {
		err := RunDowngradeGraceDeleteJob(ctx, self.deps(), args)
		if err != nil {
			self.runErrors = append(self.runErrors, err)
		}
		return err
	})
	serviceHost := host.ServiceHost()
	host.Tasks.Register(evsservice.EvsShredTaskName, func(ctx context.Context, args []byte) error {
		repoId, _, _, err := evsservice.ParseEvsShredArgs(args)
		if err != nil {
			return err
		}
		self.shredRuns[repoId] += 1
		if !realShred {
			return nil
		}
		_, err = evsservice.RunShred(ctx, serviceHost, &evsservice.EvsShredDeps{
			ShredGroup: func(ctx context.Context, cluster sidecar.BlobCluster, repoId sidecar.Id, final bool) error {
				return self.shredGroupErrs[repoId]
			},
		}, args)
		if err != nil && self.shredGroupErrs[repoId] == nil {
			self.runErrors = append(self.runErrors, err)
		}
		return err
	})
	return self
}

// The job's deps, as taskworker's, in mode on.
func (self *testGraceWorld) deps() *DowngradeGraceDeleteDeps {
	sequencerSettings := model.DefaultConfigLogSettings()
	sequencerSettings.Clock = self.clock
	var blobs sidecar.BlobStore = evsservice.NewBudgetedBlobs(self.host.Blobs)
	if self.wrap != nil {
		blobs = self.wrap(blobs)
	}
	return &DowngradeGraceDeleteDeps{
		PlanEnd:   self.planEnd,
		Paused:    func() bool { return self.paused },
		Unread:    self.unread,
		Blobs:     blobs,
		Tasks:     self.host.Tasks,
		Budget:    self.host.Budget,
		Clock:     self.clock,
		Sequencer: model.NewConfigLogSequencer(self.first, sequencerSettings, nil),
		Mode: func() server.SidecarDowngradeGraceMode {
			if self.mode != "" {
				return self.mode
			}
			return server.SidecarDowngradeGraceOn
		},
		Settings: self.settings,
	}
}

// Runs every due request, failing on a run's error.
func (self *testGraceWorld) runDue() {
	self.t.Helper()
	if _, err := self.host.Tasks.RunDue(self.ctx); err != nil {
		self.t.Fatal(err)
	}
	connect.AssertEqual(self.t, self.runErrors, []error(nil))
}

// Queues the start, as each taskworker start and the pass's QueueDelete do.
func (self *testGraceWorld) start() {
	self.t.Helper()
	if err := self.host.Tasks.Schedule(self.ctx, DowngradeGraceDeleteStartRequest(self.clock.Now())); err != nil {
		self.t.Fatal(err)
	}
}

// The pending request under onceKey, nil for none.
func (self *testGraceWorld) pending(onceKey string) *sidecar.TaskRequest {
	for _, request := range self.host.Tasks.Pending() {
		if request.Name == DowngradeGraceDeleteJobName && request.OnceKey == onceKey {
			return request
		}
	}
	return nil
}

// The last request the job offered under onceKey, coalesced or not, nil for none: what a run asked for, which a sooner
// request already pending under the key may have absorbed.
func (self *testGraceWorld) lastOffered(onceKey string) *sidecar.TaskRequest {
	var last *sidecar.TaskRequest
	for _, request := range self.host.Tasks.AllRequests() {
		if request.Name == DowngradeGraceDeleteJobName && request.OnceKey == onceKey {
			last = request
		}
	}
	return last
}

// clusterId's pending chain, the first cluster's for "".
func (self *testGraceWorld) chain(clusterId string) *sidecar.TaskRequest {
	self.t.Helper()
	if clusterId == "" {
		clusterId = self.first.ClusterId()
	}
	request := self.pending(downgradeGraceDeleteClusterOnceKeyPrefix + clusterId)
	if request == nil {
		self.t.Fatalf("no chain pending for %s", clusterId)
	}
	return request
}

// Runs the first cluster's chain at its next look.
func (self *testGraceWorld) nextLook() {
	self.t.Helper()
	self.clock.AdvanceTo(self.chain("").RunAt)
	self.runDue()
}

// Every request the job ever made under one once key carries the same args: server/task's queue gives a request made
// during a run a successor with the running args, so args that changed would be lost there.
func (self *testGraceWorld) assertArgsFixedPerOnceKey() {
	self.t.Helper()
	argsByOnceKey := map[string][]byte{}
	for _, request := range self.host.Tasks.AllRequests() {
		if request.Name != DowngradeGraceDeleteJobName {
			continue
		}
		if args, ok := argsByOnceKey[request.OnceKey]; ok && !bytes.Equal(args, request.Args) {
			self.t.Fatalf("once key %s with args %s and %s", request.OnceKey, args, request.Args)
		}
		argsByOnceKey[request.OnceKey] = request.Args
	}
	connect.AssertEqual(self.t, 1 < len(argsByOnceKey), true)
}

// One network at its grace's end: fallen from Pro an hour before real now, its log on the first cluster with repos,
// its head at its tip, and its grace due on the world's clock, ending endBefore ago.
type testGraceNetwork struct {
	world         *testGraceWorld
	networkId     server.Id
	downgradeTime time.Time
	// since when nothing pays, for a network whose deletion comes from its plan's end; nil for a grace's
	unpaidTime *time.Time
	log        *testLogWorld
	repoIds    []sidecar.Id
}

func (self *testGraceWorld) network(label string, endBefore time.Duration, states ...protocol.EvsRepoState) *testGraceNetwork {
	self.t.Helper()
	network := self.hosted(label, states...)
	model.Testing_SetNetworkDowngradeGraceDue(self.ctx, network.networkId, model.NetworkDowngradeGraceKindLapse, self.clock.Now().Add(-endBefore), 1, self.clock.Now().Add(-endBefore-24*time.Hour))
	return network
}

// One network fallen from Pro an hour before real now, its log on the first cluster with repos, its head at its tip.
func (self *testGraceWorld) hosted(label string, states ...protocol.EvsRepoState) *testGraceNetwork {
	self.t.Helper()
	networkId, ownerId := server.NewId(), server.NewId()
	model.Testing_CreateNetwork(self.ctx, networkId, label+networkId.String()[:8], ownerId)
	now := server.NowUtc()
	model.AddTransferBalance(self.ctx, &model.TransferBalance{
		NetworkId:             networkId,
		StartTime:             now.Add(-time.Hour).AddDate(0, -1, 0),
		EndTime:               now.Add(-time.Hour),
		StartBalanceByteCount: 1024 * 1024 * 1024,
		BalanceByteCount:      1024 * 1024 * 1024,
		NetRevenue:            model.UsdToNanoCents(5),
		Pro:                   true,
	})
	network := &testGraceNetwork{world: self, networkId: networkId, log: newTestLogWorld(self.t, self.ctx, self.first, networkId, ownerId)}
	for _, state := range states {
		network.repoIds = append(network.repoIds, network.log.placedRepoIn(self.host.Blobs, state, self.clock.Now().Add(-time.Hour)))
	}
	version := network.log.tip.GetVersion()
	if _, err := model.AdvanceNetworkAclHead(self.ctx, networkId, version, network.log.chainAt(version), false); err != nil {
		self.t.Fatal(err)
	}
	downgradeTime, _, fell := model.NetworkDowngradeTime(self.ctx, networkId)
	if !fell {
		self.t.Fatal("the network did not fall")
	}
	network.downgradeTime = downgradeTime
	return network
}

func (self *testGraceNetwork) deletionId() sidecar.Id {
	if self.unpaidTime != nil {
		return model.PlanEndDeletionId(self.networkId, *self.unpaidTime)
	}
	return model.DowngradeGraceDeletionId(self.networkId, self.downgradeTime)
}

// The once key of the network's objects stage.
func (self *testGraceNetwork) objectsOnceKey() string {
	args := &downgradeGraceDeleteArgs{Stage: downgradeGraceDeleteStageObjects, NetworkId: &self.networkId, DowngradeMs: self.downgradeTime.UnixMilli()}
	return args.onceKey()
}

// The network's pending objects stage, nil for none.
func (self *testGraceNetwork) objectsPending() *sidecar.TaskRequest {
	return self.world.pending(self.objectsOnceKey())
}

// repo/ and its ETag on the cluster place/ names.
func (self *testGraceWorld) repoObject(repoId sidecar.Id) (*protocol.EvsRepoObject, string) {
	self.t.Helper()
	place, err := sidecar.ReadEvsRepoPlace(self.ctx, self.first, repoId)
	if err != nil {
		self.t.Fatal(err)
	}
	cluster, err := self.host.Blobs.Cluster(place.ClusterId)
	if err != nil {
		self.t.Fatal(err)
	}
	object, etag, err := sidecar.ReadEvsRepoObject(self.ctx, cluster, repoId)
	if err != nil {
		self.t.Fatal(err)
	}
	return object, etag
}

// Places a repo of the first cluster on clusterId instead, as a create that chose it would have: repo/ there, and
// place/ naming it.
func (self *testGraceWorld) placeOn(repoId sidecar.Id, clusterId string) {
	self.t.Helper()
	cluster, err := self.host.Blobs.Cluster(clusterId)
	if err != nil {
		self.t.Fatal(err)
	}
	repoKey, placeKey := sidecar.EvsRepoObjectKey(repoId), sidecar.EvsPlaceKey(repoId)
	object, _, err := sidecar.ReadEvsRepoObject(self.ctx, self.first, repoId)
	if err != nil {
		self.t.Fatal(err)
	}
	repoBytes, err := sidecar.MarshalEvsRepoObject(object)
	if err != nil {
		self.t.Fatal(err)
	}
	if _, err := cluster.PutIfNoneMatch(self.ctx, repoKey, repoBytes, nil); err != nil {
		self.t.Fatal(err)
	}
	if err := self.first.Delete(self.ctx, repoKey); err != nil {
		self.t.Fatal(err)
	}
	place, err := self.first.Head(self.ctx, placeKey)
	if err != nil {
		self.t.Fatal(err)
	}
	placeBytes, err := (&sidecar.EvsRepoPlace{ClusterId: clusterId, CreatorSidecarId: sidecar.NewId()}).Marshal()
	if err != nil {
		self.t.Fatal(err)
	}
	if _, err := self.first.PutIfMatch(self.ctx, placeKey, place.Etag, placeBytes, nil); err != nil {
		self.t.Fatal(err)
	}
}

// Each repo's state.
func (self *testGraceNetwork) states() []protocol.EvsRepoState {
	self.world.t.Helper()
	states := []protocol.EvsRepoState{}
	for _, repoId := range self.repoIds {
		object, _ := self.world.repoObject(repoId)
		states = append(states, object.GetState())
	}
	return states
}

func (self *testGraceNetwork) assertMovedUnderItsDeletion(repoId sidecar.Id) {
	self.world.t.Helper()
	object, _ := self.world.repoObject(repoId)
	read := &EvsRepoRead{Object: object}
	connect.AssertEqual(self.world.t, read.MovedUnder(self.deletionId()), true)
	connect.AssertEqual(self.world.t, len(object.GetStateSigner()), 0)
}

func (self *testGraceNetwork) logEntryCount() int {
	return testKeyCount(self.world.t, self.world.ctx, self.world.host.Blobs, sidecar.ConfigEntryKeyPrefix(sidecar.Id(self.networkId)))
}

func (self *testGraceNetwork) grace() *model.NetworkDowngradeGrace {
	self.world.t.Helper()
	grace, err := model.GetNetworkDowngradeGrace(self.world.ctx, self.networkId)
	if err != nil {
		self.world.t.Fatal(err)
	}
	return grace
}

func (self *testGraceNetwork) head() *model.NetworkAclHead {
	self.world.t.Helper()
	head, err := model.GetNetworkAclHead(self.world.ctx, self.networkId)
	if err != nil {
		self.world.t.Fatal(err)
	}
	return head
}

// A Pro balance in its window from now: the network pays again.
func (self *testGraceNetwork) pay() {
	now := server.NowUtc()
	model.AddTransferBalance(self.world.ctx, &model.TransferBalance{
		NetworkId:             self.networkId,
		StartTime:             now.Add(-time.Minute),
		EndTime:               now.AddDate(0, 1, 0),
		StartBalanceByteCount: 1024 * 1024 * 1024,
		BalanceByteCount:      1024 * 1024 * 1024,
		NetRevenue:            model.UsdToNanoCents(5),
		Pro:                   true,
	})
}

// A kill right after one repo's move applied: the rerun moves nothing again, queues the shred the kill lost, and each
// repo's shred runs once.
func TestDowngradeGraceDeleteShredsEachRepoOnceAfterAKill(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, false)
		network := self.network("grace-kill", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED)
		killed := network.repoIds[1]
		self.start()
		if _, err := self.faults.Add(&sidecartest.FaultPlan{Op: sidecartest.FaultOpPut, KeyPrefix: sidecar.EvsRepoObjectKey(killed), Result: sidecartest.CrashAfterApply}); err != nil {
			t.Fatal(err)
		}
		// the crash ends the goroutine its run is on
		done := make(chan struct{})
		go func() {
			defer close(done)
			self.host.Tasks.RunDue(ctx)
		}()
		<-done
		connect.AssertEqual(t, len(self.faults.Unfired()), 0)
		network.assertMovedUnderItsDeletion(killed)
		connect.AssertEqual(t, self.shredRuns[killed], 0)
		etags := map[sidecar.Id]string{}
		for _, repoId := range network.repoIds {
			object, etag := self.repoObject(repoId)
			if object.GetState() == protocol.EvsRepoState_EVS_REPO_SHREDDING {
				etags[repoId] = etag
			}
		}

		// the worker comes back: the chain runs again with the args it had
		connect.AssertEqual(t, self.host.Tasks.ReclaimRunning(), 1)
		self.runDue()
		for _, repoId := range network.repoIds {
			network.assertMovedUnderItsDeletion(repoId)
			_, etag := self.repoObject(repoId)
			if moved, ok := etags[repoId]; ok {
				// moved before the kill: not written again
				connect.AssertEqual(t, etag, moved)
			}
			connect.AssertEqual(t, self.shredRuns[repoId], 1)
		}
		// each shred under evs's own once key, the repo's and the deletion's
		onceKeys := map[string]bool{}
		for _, request := range self.host.Tasks.AllRequests() {
			if request.Name == evsservice.EvsShredTaskName {
				onceKeys[request.OnceKey] = true
			}
		}
		connect.AssertEqual(t, len(onceKeys), 2)
		for _, repoId := range network.repoIds {
			connect.AssertEqual(t, onceKeys[RepoShredRequest(repoId, network.deletionId(), time.Time{}).OnceKey], true)
		}
		// the network holds the slot, and its grace stays, until the shreds end
		connect.AssertEqual(t, self.chain("").RunAt.Equal(self.clock.Now().Add(DefaultDowngradeGraceDeleteSettings().RecheckInterval)), true)
		connect.AssertEqual(t, network.grace() != nil, true)
		connect.AssertEqual(t, network.head() != nil, true)
		self.assertArgsFixedPerOnceKey()
	})
}

// Two due networks with repos on one cluster: the earlier-ending is taken and the other waits, untouched, whatever
// queues the chain meanwhile, until the first one's repos are shredded; then the first's grace ends and the second is
// taken.
func TestDowngradeGraceDeleteOneNetworkPerCluster(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, true)
		later := self.network("grace-later", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		earlier := self.network("grace-earlier", 2*time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		self.start()
		self.runDue()
		connect.AssertEqual(t, earlier.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
		connect.AssertEqual(t, later.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		look := self.chain("").RunAt

		// the shred's passes run to the tombstone; a start queued meanwhile runs the chain early, with nothing but
		// its cluster in its args, and it finds the slot held by what the stores show
		self.clock.Advance(20 * time.Second)
		self.start()
		self.runDue()
		connect.AssertEqual(t, earlier.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
		connect.AssertEqual(t, later.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		connect.AssertEqual(t, earlier.grace() != nil, true)
		self.clock.Advance(10 * time.Minute)
		self.runDue()
		connect.AssertEqual(t, earlier.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED})
		connect.AssertEqual(t, later.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		connect.AssertEqual(t, self.clock.Now().Before(look), true)

		// the chain's next look frees the slot, ends the earlier grace and takes the later network
		self.nextLook()
		connect.AssertEqual(t, earlier.grace() == nil, true)
		connect.AssertEqual(t, earlier.head() == nil, true)
		connect.AssertEqual(t, earlier.logEntryCount(), 0)
		connect.AssertEqual(t, later.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
		later.assertMovedUnderItsDeletion(later.repoIds[0])
		connect.AssertEqual(t, later.grace() != nil, true)
		connect.AssertEqual(t, 0 < later.logEntryCount(), true)
		self.assertArgsFixedPerOnceKey()
	})
}

// A network with a repo on each of two metadata clusters: each cluster's chain shreds its own, and the grace ends only
// once both are shredded.
func TestDowngradeGraceDeleteEndsAfterEveryClustersRepos(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, true, "meta-1", "meta-2")
		network := self.network("grace-two", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		onFirst, onSecond := network.repoIds[0], network.repoIds[1]
		self.placeOn(onSecond, "meta-2")

		// the second cluster's chain alone: its repo moves, the first cluster's stays, and nothing ends
		args, err := json.Marshal(&downgradeGraceDeleteArgs{Stage: downgradeGraceDeleteStageCluster, ClusterId: "meta-2"})
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, RunDowngradeGraceDeleteJob(ctx, self.deps(), args), nil)
		network.assertMovedUnderItsDeletion(onSecond)
		object, _ := self.repoObject(onFirst)
		connect.AssertEqual(t, object.GetState(), protocol.EvsRepoState_EVS_REPO_ACTIVE)
		self.clock.Advance(20 * time.Second)
		self.runDue()
		self.clock.Advance(10 * time.Minute)
		self.runDue()
		object, _ = self.repoObject(onSecond)
		connect.AssertEqual(t, object.GetState(), protocol.EvsRepoState_EVS_REPO_SHREDDED)
		self.clock.AdvanceTo(self.chain("meta-2").RunAt)
		self.runDue()
		connect.AssertEqual(t, network.grace() != nil, true)
		connect.AssertEqual(t, network.head() != nil, true)
		connect.AssertEqual(t, network.objectsPending() == nil, true)

		// the start queues both chains: the first cluster's shreds its repo, and the grace ends once that is shredded
		self.start()
		self.runDue()
		network.assertMovedUnderItsDeletion(onFirst)
		self.clock.Advance(20 * time.Second)
		self.runDue()
		self.clock.Advance(10 * time.Minute)
		self.runDue()
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_SHREDDED})
		connect.AssertEqual(t, network.grace() != nil, true)
		self.nextLook()
		connect.AssertEqual(t, network.grace() == nil, true)
		connect.AssertEqual(t, network.head() == nil, true)
		connect.AssertEqual(t, network.logEntryCount(), 0)
		self.assertArgsFixedPerOnceKey()
	})
}

// A hold covering the network: the repo's shred stops at step 4, which frees the slot once its keys are gone; the head
// is copied into the hold before it goes; and the hosted log's objects wait for the hold's end.
func TestDowngradeGraceDeleteHoldStopsAtPhase4AndCopiesTheHead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			t.Skip("holds are MG5's")
		}
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, true)
		network := self.network("grace-held", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		repoId := network.repoIds[0]
		caseId := server.NewId()
		holdEnd := self.clock.Now().Add(30 * 24 * time.Hour).Truncate(time.Millisecond)
		holdBytes, err := sidecar.EncodeHoldRecord(&sidecar.HoldRecord{
			NetworkId:  sidecar.Id(network.networkId),
			CaseId:     sidecar.Id(caseId),
			Kind:       sidecar.HoldKindPreserve2703f,
			Scope:      sidecar.HoldScopeNetwork(),
			PlaceTime:  self.clock.Now().Add(-24 * time.Hour),
			ExpireTime: holdEnd,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := self.first.PutIfNoneMatch(ctx, sidecar.HoldObjectKey(sidecar.Id(network.networkId), sidecar.Id(caseId)), holdBytes, nil); err != nil {
			t.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO abuse_legal_hold (network_id, case_id, part, kind, scope, place_time, expire_time, copy_state)
				VALUES ($1, $2, 0, 'preserve_2703f', '"network"', $3, $4, 'copied')
			`, network.networkId, caseId, self.clock.Now().Add(-24*time.Hour), holdEnd))
		})
		// one of the repo's wrapped keys, which the shred's step 2 deletes
		slotKey := fmt.Sprintf(repoSlotKeyPrefixFormat, sidecar.EvsKeyId(repoId)) + "0"
		if _, err := self.first.PutIfNoneMatch(ctx, slotKey, []byte("wrapped key"), nil); err != nil {
			t.Fatal(err)
		}
		head := network.head()
		connect.AssertEqual(t, head != nil, true)
		entryCount := network.logEntryCount()

		self.start()
		self.runDue()
		network.assertMovedUnderItsDeletion(repoId)

		// a look before the shred's step 2: a hold covers the repo, but its keys are still there, so it is not yet
		// held at step 4 and nothing ends
		self.start()
		self.runDue()
		connect.AssertEqual(t, network.grace() != nil, true)
		connect.AssertEqual(t, network.head() != nil, true)
		connect.AssertEqual(t, network.objectsPending() == nil, true)

		// the shred's first pass deletes the keys and stops at step 4 under the hold
		self.clock.Advance(20 * time.Second)
		self.runDue()
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
		_, err = self.first.Head(ctx, slotKey)
		connect.AssertEqual(t, errors.Is(err, sidecar.ErrBlobNotFound), true)

		// the chain's next look: held at step 4 frees the slot and ends the grace, the head copied first
		self.nextLook()
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
		connect.AssertEqual(t, network.grace() == nil, true)
		connect.AssertEqual(t, network.head() == nil, true)
		var copied []byte
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT copied_rows FROM abuse_legal_hold WHERE network_id = $1 AND case_id = $2 AND part = 1`, network.networkId, caseId).Scan(&copied))
		})
		header, lines, err := model.ReadHoldCopyPart(copied, model.DefaultAbuseHoldCopySettings())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, header.Table, "network_acl_head")
		connect.AssertEqual(t, header.Kind, model.HoldCopyPartKindDeletion)
		connect.AssertEqual(t, len(lines), 1)
		connect.AssertEqual(t, strings.Contains(string(lines[0]), network.networkId.String()), true)

		// the hosted log's objects wait for the hold's end, looked at again each recheck; the chain has nothing held
		connect.AssertEqual(t, network.logEntryCount(), entryCount)
		objects := network.objectsPending()
		connect.AssertEqual(t, objects != nil, true)
		connect.AssertEqual(t, objects.RunAt.Equal(self.clock.Now().Add(DefaultDowngradeGraceDeleteSettings().HoldRecheckInterval)), true)
		connect.AssertEqual(t, self.chain("").RunAt.Equal(self.clock.Now().Add(DefaultDowngradeGraceDeleteSettings().IdleInterval)), true)

		// past the hold's end the shred goes on to the tombstone and the objects go
		self.clock.AdvanceTo(holdEnd.Add(time.Minute))
		self.runDue()
		self.clock.Advance(10 * time.Minute)
		self.runDue()
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED})
		connect.AssertEqual(t, network.logEntryCount(), 0)
		connect.AssertEqual(t, network.objectsPending() == nil, true)
		self.assertArgsFixedPerOnceKey()
	})
}

// A payment lands after the first repo's move: the rest stay active, and the network is not taken again.
func TestDowngradeGraceDeleteRenewalMidRunKeepsUnmovedRepos(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, false)
		network := self.network("grace-renewed", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		paid := false
		self.wrap = func(blobs sidecar.BlobStore) sidecar.BlobStore {
			return &testHookBlobs{BlobStore: blobs, afterPut: func(key string) {
				if paid || !strings.HasPrefix(key, sidecar.EvsRepoObjectKeyPrefix) {
					return
				}
				paid = true
				network.pay()
			}}
		}
		shredding := func() int {
			count := 0
			for _, state := range network.states() {
				switch state {
				case protocol.EvsRepoState_EVS_REPO_SHREDDING:
					count += 1
				case protocol.EvsRepoState_EVS_REPO_ACTIVE:
				default:
					t.Fatalf("a repo %s", state)
				}
			}
			return count
		}
		self.start()
		self.runDue()
		connect.AssertEqual(t, paid, true)
		connect.AssertEqual(t, shredding(), 1)
		// the run stopped there and looks again
		connect.AssertEqual(t, self.chain("").RunAt.Equal(self.clock.Now().Add(DefaultDowngradeGraceDeleteSettings().RecheckInterval)), true)

		// the next look takes nothing: the network pays, and its log stays
		self.nextLook()
		connect.AssertEqual(t, shredding(), 1)
		connect.AssertEqual(t, network.head() != nil, true)
		connect.AssertEqual(t, 0 < network.logEntryCount(), true)
		connect.AssertEqual(t, network.objectsPending() == nil, true)
		connect.AssertEqual(t, self.chain("").RunAt.Equal(self.clock.Now().Add(DefaultDowngradeGraceDeleteSettings().IdleInterval)), true)
	})
}

// A repo a create still holds, as one a migration does: never shredded. Its network holds the slot until the bound past
// its grace's end, then the chain goes on to the next network, and the repo, its network's log and its grace stay.
func TestDowngradeGraceDeleteNeverShredsARepoInFlight(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, true)
		later := self.network("grace-later", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		earlier := self.network("grace-flight", 2*time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_KEYING)
		_, keyingEtag := self.repoObject(earlier.repoIds[1])
		self.start()
		self.runDue()
		self.clock.Advance(20 * time.Second)
		self.runDue()
		self.clock.Advance(10 * time.Minute)
		self.runDue()
		connect.AssertEqual(t, earlier.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_KEYING})

		// its other repo shredded, the network still holds the slot for the create's outcome
		self.nextLook()
		connect.AssertEqual(t, later.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		connect.AssertEqual(t, earlier.grace() != nil, true)
		connect.AssertEqual(t, self.chain("").RunAt.Equal(self.clock.Now().Add(DefaultDowngradeGraceDeleteSettings().RecheckInterval)), true)

		// past the bound the chain goes on: the next network is taken, and nothing of the first ends
		self.clock.Advance(DefaultDowngradeGraceDeleteSettings().MigrationWaitMax)
		self.runDue()
		connect.AssertEqual(t, later.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
		_, etag := self.repoObject(earlier.repoIds[1])
		connect.AssertEqual(t, etag, keyingEtag)
		connect.AssertEqual(t, earlier.grace() != nil, true)
		connect.AssertEqual(t, earlier.head() != nil, true)
		connect.AssertEqual(t, 0 < earlier.logEntryCount(), true)
		connect.AssertEqual(t, earlier.objectsPending() == nil, true)
	})
}

// A repo that moved home before its network's grace ended, whose frees evs never queued: the chain queues them under its
// migration, and the grace and the log stay until nothing of the repo is left here.
func TestDowngradeGraceDeleteFreesAMovedRepoBeforeTheGraceEnds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, true)
		network := self.network("grace-moved", time.Hour, protocol.EvsRepoState_EVS_REPO_MOVED)
		repoId := network.repoIds[0]
		prefixes := []string{"slot/" + sidecar.EvsKeyId(repoId) + "/", "idx/" + sidecar.EvsKeyId(repoId) + "/"}
		for _, prefix := range prefixes {
			if _, err := self.first.PutIfNoneMatch(ctx, prefix+"0", []byte("sealed"), nil); err != nil {
				t.Fatal(err)
			}
		}
		object, _ := self.repoObject(repoId)
		self.start()
		self.runDue()
		connect.AssertEqual(t, network.grace() != nil, true)
		connect.AssertEqual(t, network.head() != nil, true)
		connect.AssertEqual(t, network.objectsPending() == nil, true)
		frees := evsservice.EvsShredArgs(repoId, sidecar.Id(object.GetMigrationId()), false)
		connect.AssertEqual(t, slices.ContainsFunc(self.host.Tasks.AllRequests(), func(request *sidecar.TaskRequest) bool {
			return request.Name == evsservice.EvsShredTaskName && bytes.Equal(request.Args, frees)
		}), true)

		self.clock.Advance(10 * time.Minute)
		self.runDue()
		self.nextLook()
		for _, prefix := range prefixes {
			connect.AssertEqual(t, testKeyCount(t, ctx, self.host.Blobs, prefix), 0)
		}
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_MOVED})
		connect.AssertEqual(t, network.grace() == nil, true)
		connect.AssertEqual(t, network.head() == nil, true)
	})
}

// A moved repo whose frees fail each time, as over a broken gkm store: only its own network waits for them. The next
// network on the cluster is taken in the same run and ends, and the first keeps its grace, head and log until the frees
// have run.
func TestDowngradeGraceDeleteGoesOnPastAMovedRepoWhoseFreesFail(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, true)
		later := self.network("grace-later", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		earlier := self.network("grace-moved", 2*time.Hour, protocol.EvsRepoState_EVS_REPO_MOVED)
		repoId := earlier.repoIds[0]
		prefix := "idx/" + sidecar.EvsKeyId(repoId) + "/"
		if _, err := self.first.PutIfNoneMatch(ctx, prefix+"0", []byte("sealed"), nil); err != nil {
			t.Fatal(err)
		}
		self.shredGroupErrs[repoId] = errors.New("a group with no owner")
		self.start()
		self.runDue()
		connect.AssertEqual(t, later.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
		self.clock.Advance(20 * time.Second)
		self.runDue()
		self.clock.Advance(10 * time.Minute)
		self.runDue()
		self.nextLook()
		connect.AssertEqual(t, later.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED})
		connect.AssertEqual(t, later.grace() == nil, true)
		connect.AssertEqual(t, later.head() == nil, true)
		connect.AssertEqual(t, 0 < self.shredRuns[repoId], true)
		connect.AssertEqual(t, testKeyCount(t, ctx, self.host.Blobs, prefix), 1)
		connect.AssertEqual(t, earlier.grace() != nil, true)
		connect.AssertEqual(t, earlier.head() != nil, true)
		connect.AssertEqual(t, 0 < earlier.logEntryCount(), true)
		connect.AssertEqual(t, earlier.objectsPending() == nil, true)

		// the store repaired: past the failed run's wait the frees run, and the grace ends
		delete(self.shredGroupErrs, repoId)
		self.clock.Advance(24 * time.Hour)
		self.runDue()
		self.clock.Advance(10 * time.Minute)
		self.runDue()
		self.nextLook()
		connect.AssertEqual(t, testKeyCount(t, ctx, self.host.Blobs, prefix), 0)
		connect.AssertEqual(t, earlier.grace() == nil, true)
		connect.AssertEqual(t, earlier.head() == nil, true)
	})
}

// A shred that fails each time holds its network's slot until the bound past its start. Then the chain goes on to the
// next network, and the repo stays shredding with its network's grace, head and log, until its shred has run.
func TestDowngradeGraceDeleteGoesOnPastAShredThatNeverEnds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, true)
		later := self.network("grace-later", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		earlier := self.network("grace-stuck", 2*time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		self.shredGroupErrs[earlier.repoIds[0]] = errors.New("a group with no owner")
		self.start()
		self.runDue()
		self.clock.Advance(20 * time.Second)
		self.runDue()
		self.nextLook()
		connect.AssertEqual(t, earlier.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
		connect.AssertEqual(t, later.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		connect.AssertEqual(t, self.chain("").RunAt.Equal(self.clock.Now().Add(DefaultDowngradeGraceDeleteSettings().RecheckInterval)), true)

		self.clock.Advance(DefaultDowngradeGraceDeleteSettings().ShredWaitMax)
		self.runDue()
		connect.AssertEqual(t, later.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
		later.assertMovedUnderItsDeletion(later.repoIds[0])
		connect.AssertEqual(t, earlier.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
		connect.AssertEqual(t, earlier.grace() != nil, true)
		connect.AssertEqual(t, earlier.head() != nil, true)
		connect.AssertEqual(t, 0 < earlier.logEntryCount(), true)
		connect.AssertEqual(t, earlier.objectsPending() == nil, true)

		// passed is not done: once the store is repaired the same shred runs on, and only then its network's grace ends
		delete(self.shredGroupErrs, earlier.repoIds[0])
		self.clock.Advance(24 * time.Hour)
		self.runDue()
		connect.AssertEqual(t, earlier.grace() != nil, true)
		self.clock.Advance(10 * time.Minute)
		self.runDue()
		self.nextLook()
		connect.AssertEqual(t, earlier.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED})
		connect.AssertEqual(t, earlier.grace() == nil, true)
		connect.AssertEqual(t, earlier.head() == nil, true)
	})
}

// A head row past what the store's log holds: the log's repo rows are not the hosted log's, so nothing of the network
// is shredded or ended, and the chain goes on to the next network.
func TestDowngradeGraceDeleteShredsNothingByALogOffItsHead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, false)
		later := self.network("grace-later", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		earlier := self.network("grace-off-head", 2*time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		head := earlier.head()
		if _, err := model.AdvanceNetworkAclHead(ctx, earlier.networkId, head.Version+1, bytes.Repeat([]byte{7}, 32), false); err != nil {
			t.Fatal(err)
		}
		due, err := model.CheckDowngradeGraceDeleteDue(ctx, earlier.networkId, time.Time{}, self.clock.Now(), nil)
		connect.AssertEqual(t, err, nil)
		_, err = model.DowngradeGraceRepoIds(ctx, self.deps().Sequencer, due)
		connect.AssertEqual(t, errors.Is(err, model.ErrDowngradeGraceLogOffHead), true)

		self.start()
		self.runDue()
		connect.AssertEqual(t, earlier.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		connect.AssertEqual(t, earlier.grace() != nil, true)
		connect.AssertEqual(t, earlier.head().Version, head.Version+1)
		connect.AssertEqual(t, earlier.objectsPending() == nil, true)
		connect.AssertEqual(t, later.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
	})
}

// A due network whose log holds no entry that reads keeps all it has. The chain goes on to the other networks and looks
// at this one after 1 h, then 2, and no longer than 24 h apart; the operator's count names it meanwhile. Once its log
// is repaired, the next look ends its grace.
func TestDowngradeGraceDeleteWaitsLongerForALogThatDoesNotRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, true)
		self.unread = &DowngradeGraceUnreadLogs{}
		later := self.network("grace-later", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		unread := self.network("grace-unread", 2*time.Hour)
		// its entries lost, one object that is no entry in their place, and no head row
		prefix := sidecar.ConfigEntryKeyPrefix(sidecar.Id(unread.networkId))
		for key := range self.host.Blobs.Dump() {
			if _, entryKey, ok := strings.Cut(key, prefix); ok {
				if err := self.first.Delete(ctx, prefix+entryKey); err != nil {
					t.Fatal(err)
				}
			}
		}
		strayKey := prefix + "00000000000000000001"
		if _, err := self.first.PutIfNoneMatch(ctx, strayKey, []byte("no entry"), nil); err != nil {
			t.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_acl_head WHERE network_id = $1`, unread.networkId))
		})
		survey := func() (int, []*DowngradeGraceUnread) {
			t.Helper()
			dueCount, unreads, err := SurveyDowngradeGraceUnread(ctx, self.deps().Sequencer, self.clock.Now(), nil)
			if err != nil {
				t.Fatal(err)
			}
			return dueCount, unreads
		}
		dueCount, unreads := survey()
		connect.AssertEqual(t, dueCount, 2)
		connect.AssertEqual(t, len(unreads), 1)
		connect.AssertEqual(t, unreads[0].NetworkId, unread.networkId)
		connect.AssertEqual(t, errors.Is(unreads[0].Err, model.ErrDowngradeGraceLogUnread), true)

		key := downgradeGraceUnreadKey{clusterId: self.first.ClusterId(), networkId: unread.networkId, downgradeMs: unread.downgradeTime.UnixMilli()}
		self.start()
		self.runDue()
		waits := []time.Duration{self.unread.looks[key].wait}
		start := self.clock.Now()
		for self.clock.Now().Before(start.Add(3 * 24 * time.Hour)) {
			next := self.unread.looks[key].next
			self.nextLook()
			look := self.unread.looks[key]
			if self.clock.Now().Before(next) {
				// not its turn: neither read nor said
				connect.AssertEqual(t, look.next, next)
			} else {
				waits = append(waits, look.wait)
			}
		}
		connect.AssertEqual(t, waits[:7], []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 16 * time.Hour, 24 * time.Hour, 24 * time.Hour})
		connect.AssertEqual(t, later.grace() == nil, true)
		connect.AssertEqual(t, unread.grace() != nil, true)
		connect.AssertEqual(t, unread.objectsPending() == nil, true)
		connect.AssertEqual(t, unread.logEntryCount(), 1)

		if err := self.first.Delete(ctx, strayKey); err != nil {
			t.Fatal(err)
		}
		for next := self.unread.looks[key].next; self.clock.Now().Before(next); {
			self.nextLook()
		}
		connect.AssertEqual(t, unread.grace() == nil, true)
		connect.AssertEqual(t, len(self.unread.looks), 0)
		dueCount, unreads = survey()
		connect.AssertEqual(t, dueCount, 0)
		connect.AssertEqual(t, len(unreads), 0)
	})
}

func TestTheUnreadLogsMemoryIsBounded(t *testing.T) {
	settings := DefaultDowngradeGraceDeleteSettings()
	settings.UnreadMemoryCount = 2
	now := time.UnixMilli(1_700_000_000_000)
	key := func(clusterId string) downgradeGraceUnreadKey { return downgradeGraceUnreadKey{clusterId: clusterId} }
	unread := &DowngradeGraceUnreadLogs{}
	connect.AssertEqual(t, unread.waits(key("a"), now), false)
	connect.AssertEqual(t, unread.failed(key("a"), now, settings), time.Hour)
	connect.AssertEqual(t, unread.waits(key("a"), now.Add(time.Hour-1)), true)
	connect.AssertEqual(t, unread.waits(key("a"), now.Add(time.Hour)), false)
	connect.AssertEqual(t, unread.failed(key("a"), now.Add(time.Hour), settings), 2*time.Hour)
	connect.AssertEqual(t, unread.failed(key("b"), now, settings), time.Hour)
	// full: the third is not remembered, so it is read at every look, until those that nobody looks at any more go
	connect.AssertEqual(t, unread.failed(key("c"), now, settings), time.Duration(0))
	connect.AssertEqual(t, unread.waits(key("c"), now), false)
	connect.AssertEqual(t, unread.failed(key("c"), now.Add(26*time.Hour), settings), time.Hour)
	connect.AssertEqual(t, len(unread.looks), 2)
	// one that read starts again at the first wait
	unread.read(key("a"))
	connect.AssertEqual(t, unread.failed(key("a"), now, settings), time.Hour)

	var none *DowngradeGraceUnreadLogs
	connect.AssertEqual(t, none.waits(key("a"), now), false)
	connect.AssertEqual(t, none.failed(key("a"), now, settings), time.Duration(0))
	none.read(key("a"))
}

// After the grace, nothing of the network's log, repos or keys is left in the stores but its repos' tombstones and
// their place/ (CC3; section 8's tombstones), and the Redis keys api kept for its log are gone.
func TestDowngradeGraceDeleteLeavesNoNetworkEvsState(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, true)
		network := self.network("grace-gone", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED)
		other := self.network("grace-other", -24*time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		sidecarIds := []server.Id{server.NewId(), server.NewId(), server.NewId()}
		otherSidecarId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			for _, row := range [][2]server.Id{{sidecarIds[0], network.networkId}, {sidecarIds[1], network.networkId}, {sidecarIds[2], network.networkId}, {otherSidecarId, other.networkId}} {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
					VALUES ($1, $2, $3, 'ed25519', 'active', $4)
				`, row[0], row[1], make([]byte, 32), server.NowUtc()))
			}
		})
		ref := make([]byte, 32)
		ref[0] = 1
		gkmKeys := func(networkId server.Id, sidecarId server.Id) []string {
			kpKey, err := gkmservice.GkmKeyPackageKey(sidecar.Id(sidecarId), ref)
			if err != nil {
				t.Fatal(err)
			}
			dkeyKey, err := gkmservice.GkmDelegationKeyKey(sidecar.Id(networkId), append(sidecarId.Bytes(), sidecarId.Bytes()...))
			if err != nil {
				t.Fatal(err)
			}
			return []string{kpKey, gkmservice.GkmReaderKeyKey(sidecar.Id(sidecarId)), gkmservice.GkmWelcomePointerKey(sidecar.Id(sidecarId), sidecar.NewId(), 1), dkeyKey}
		}
		otherKeys := gkmKeys(other.networkId, otherSidecarId)
		for _, keys := range [][]string{gkmKeys(network.networkId, sidecarIds[0]), gkmKeys(network.networkId, sidecarIds[1]), gkmKeys(network.networkId, sidecarIds[2]), otherKeys} {
			for _, key := range keys {
				if _, err := self.first.PutIfNoneMatch(ctx, key, []byte("object"), nil); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, key := range append(model.NetworkLogKeys(network.networkId), model.NetworkLogKeys(other.networkId)...) {
			server.Redis(ctx, func(r server.RedisClient) {
				server.Raise(r.Set(ctx, key, "1", time.Hour).Err())
			})
		}
		otherEntryCount := other.logEntryCount()

		// small pages: the due networks one row at a time, sidecars one at a time, keys two at a time
		self.settings = DefaultDowngradeGraceDeleteSettings()
		self.settings.DuePageCount = 1
		self.settings.SidecarPageCount = 1
		self.settings.ListPageCount = 2

		self.start()
		self.runDue()
		self.clock.Advance(20 * time.Second)
		self.runDue()
		self.clock.Advance(10 * time.Minute)
		self.runDue()
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_SHREDDED})
		self.nextLook()
		connect.AssertEqual(t, network.objectsPending() == nil, true)
		connect.AssertEqual(t, network.grace() == nil, true)
		connect.AssertEqual(t, network.head() == nil, true)

		// CC3 over what the stores then hold: every Redis key naming either network, which for the deleted one is its
		// tier's caches (network_tier_versioned, pro_versioned, {sq_}verified) and none of the keys api kept for its log,
		// every head row, and the clusters
		redisKeys := []string{}
		server.Redis(ctx, func(r server.RedisClient) {
			for _, networkId := range []server.Id{network.networkId, other.networkId} {
				keys, err := r.Keys(ctx, "*"+networkId.String()+"*").Result()
				server.Raise(err)
				redisKeys = append(redisKeys, keys...)
			}
		})
		logKeysLeft := []string{}
		for _, key := range model.NetworkLogKeys(network.networkId) {
			if slices.Contains(redisKeys, key) {
				logKeysLeft = append(logKeysLeft, key)
			}
		}
		connect.AssertEqual(t, logKeysLeft, []string{})
		for _, key := range model.NetworkLogKeys(other.networkId) {
			connect.AssertEqual(t, slices.Contains(redisKeys, key), true)
		}
		rows := []*sidecartest.SchemaGuardStoredRow{}
		for _, networkId := range []server.Id{network.networkId, other.networkId} {
			head, err := model.GetNetworkAclHead(ctx, networkId)
			connect.AssertEqual(t, err, nil)
			if head != nil {
				rows = append(rows, &sidecartest.SchemaGuardStoredRow{Table: "network_acl_head", NetworkId: sidecar.Id(networkId)})
			}
		}
		guard, err := sidecartest.LoadSchemaGuard()
		if err != nil {
			t.Fatal(err)
		}
		communitySidecarIds := []sidecar.Id{}
		for _, sidecarId := range sidecarIds {
			communitySidecarIds = append(communitySidecarIds, sidecar.Id(sidecarId))
		}
		stores := &sidecartest.SchemaGuardStores{Blobs: self.host.Blobs, RedisKeys: redisKeys, Rows: rows}
		deleted := &sidecartest.SchemaGuardCommunityNetwork{
			NetworkId:  sidecar.Id(network.networkId),
			RepoIds:    network.repoIds,
			SidecarIds: communitySidecarIds,
		}
		inGrace := &sidecartest.SchemaGuardCommunityNetwork{
			NetworkId:  sidecar.Id(other.networkId),
			InGrace:    true,
			RepoIds:    other.repoIds,
			SidecarIds: []sidecar.Id{sidecar.Id(otherSidecarId)},
		}
		findings, err := guard.CheckCommunityStores(ctx, stores, []*sidecartest.SchemaGuardCommunityNetwork{deleted, inGrace})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, strings.Join(findings, "\n"), "")
		// the guard is not blind here: the network still in its grace, held to the same rule, shows what it keeps
		inGrace.InGrace = false
		findings, err = guard.CheckCommunityStores(ctx, stores, []*sidecartest.SchemaGuardCommunityNetwork{deleted, inGrace})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, 0 < len(findings), true)
		for _, finding := range findings {
			connect.AssertEqual(t, strings.Contains(finding, other.networkId.String()), true)
		}
		// the hosted count is zero from then on
		var storedByteCount int64
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT stored_byte_count FROM network_quota_state WHERE network_id = $1`, network.networkId).Scan(&storedByteCount))
		})
		connect.AssertEqual(t, storedByteCount, int64(0))

		// a network still inside its grace keeps everything
		connect.AssertEqual(t, other.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		connect.AssertEqual(t, other.logEntryCount(), otherEntryCount)
		connect.AssertEqual(t, other.head() != nil, true)
		for _, key := range otherKeys {
			_, err := self.first.Head(ctx, key)
			connect.AssertEqual(t, err, nil)
		}
		server.Redis(ctx, func(r server.RedisClient) {
			count, err := r.Exists(ctx, model.NetworkLogKeys(other.networkId)...).Result()
			server.Raise(err)
			connect.AssertEqual(t, int(count), len(model.NetworkLogKeys(other.networkId)))
		})

		// a rerun of the start changes nothing more
		self.start()
		self.runDue()
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_SHREDDED})
		connect.AssertEqual(t, other.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		self.assertArgsFixedPerOnceKey()
	})
}

// The objects stage deletes nothing of a network that paid again after its repos were shredded, nor of one whose
// grace's end has not committed, nor while a reseed that turned on mid-run lasts.
func TestDowngradeGraceDeleteObjectsStageKeepsAPayingNetworksLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, false)
		network := self.network("grace-objects", time.Hour, protocol.EvsRepoState_EVS_REPO_SHREDDED)
		entryCount := network.logEntryCount()
		args, err := json.Marshal(&downgradeGraceDeleteArgs{Stage: downgradeGraceDeleteStageObjects, NetworkId: &network.networkId, DowngradeMs: network.downgradeTime.UnixMilli()})
		if err != nil {
			t.Fatal(err)
		}

		// queued ahead of the end's commit: the head row is there, so nothing goes and the stage looks again
		connect.AssertEqual(t, RunDowngradeGraceDeleteJob(ctx, self.deps(), args), nil)
		connect.AssertEqual(t, network.logEntryCount(), entryCount)
		objects := network.objectsPending()
		connect.AssertEqual(t, objects != nil, true)
		connect.AssertEqual(t, objects.RunAt.Equal(self.clock.Now().Add(DefaultDowngradeGraceDeleteSettings().RecheckInterval)), true)

		// another fall's stage finds nothing of its own
		stale, err := json.Marshal(&downgradeGraceDeleteArgs{Stage: downgradeGraceDeleteStageObjects, NetworkId: &network.networkId, DowngradeMs: network.downgradeTime.UnixMilli() - 1})
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, RunDowngradeGraceDeleteJob(ctx, self.deps(), stale), nil)
		connect.AssertEqual(t, network.logEntryCount(), entryCount)

		// the end commits; a reseed that turns on once the stage has begun stops it before its first page of deletes,
		// and the stage looks again a paused recheck on
		finished, err := model.FinishDowngradeGraceDelete(ctx, network.networkId, network.downgradeTime, network.head().Version, self.clock.Now(), nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, finished, true)
		pausedCalls := 0
		deps := self.deps()
		deps.Paused = func() bool {
			pausedCalls += 1
			return 1 < pausedCalls
		}
		connect.AssertEqual(t, RunDowngradeGraceDeleteJob(ctx, deps, args), nil)
		connect.AssertEqual(t, 1 < pausedCalls, true)
		connect.AssertEqual(t, network.logEntryCount(), entryCount)
		connect.AssertEqual(t, self.lastOffered(network.objectsOnceKey()).RunAt.Equal(self.clock.Now().Add(DefaultDowngradeGraceDeleteSettings().PausedRecheckInterval)), true)

		// then the network pays before the stage runs again: its log's objects stay, and the stage ends
		network.pay()
		self.clock.AdvanceTo(objects.RunAt)
		self.runDue()
		connect.AssertEqual(t, network.logEntryCount(), entryCount)
		connect.AssertEqual(t, network.objectsPending() == nil, true)
	})
}

// Nothing runs while the mode is not on, or while a reseed or restore hold is on, whether the switch came before the
// run or during it: each stage looks again later.
func TestDowngradeGraceDeleteWaitsOutsideModeOnAndUnderAHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, false)
		network := self.network("grace-paused", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		args, err := json.Marshal(&downgradeGraceDeleteArgs{Stage: downgradeGraceDeleteStageCluster, ClusterId: self.first.ClusterId()})
		if err != nil {
			t.Fatal(err)
		}
		settings := DefaultDowngradeGraceDeleteSettings()

		deps := self.deps()
		deps.Mode = func() server.SidecarDowngradeGraceMode { return server.SidecarDowngradeGraceWarn }
		connect.AssertEqual(t, RunDowngradeGraceDeleteJob(ctx, deps, args), nil)
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		connect.AssertEqual(t, self.chain("").RunAt.Equal(self.clock.Now().Add(settings.IdleInterval)), true)
		deps.Mode = nil
		connect.AssertEqual(t, RunDowngradeGraceDeleteJob(ctx, deps, args), nil)
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})

		deps = self.deps()
		deps.Paused = func() bool { return true }
		connect.AssertEqual(t, RunDowngradeGraceDeleteJob(ctx, deps, args), nil)
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		connect.AssertEqual(t, self.chain("").RunAt.Equal(self.clock.Now().Add(settings.PausedRecheckInterval)), true)

		// args and deps no run can use touch nothing
		connect.AssertEqual(t, errors.Is(RunDowngradeGraceDeleteJob(ctx, self.deps(), []byte(`{"stage":"cluster"}`)), ErrDowngradeGraceDeleteArgs), true)
		connect.AssertEqual(t, errors.Is(RunDowngradeGraceDeleteJob(ctx, self.deps(), []byte(`{"stage":"objects","network_id":"`+network.networkId.String()+`"}`)), ErrDowngradeGraceDeleteArgs), true)
		connect.AssertEqual(t, errors.Is(RunDowngradeGraceDeleteJob(ctx, self.deps(), []byte(`{"stage":"shred"}`)), ErrDowngradeGraceDeleteArgs), true)
		deps = self.deps()
		deps.Budget = nil
		connect.AssertEqual(t, errors.Is(RunDowngradeGraceDeleteJob(ctx, deps, args), ErrDowngradeGraceDeleteDeps), true)
		deps = self.deps()
		deps.Settings = DefaultDowngradeGraceDeleteSettings()
		deps.Settings.RecheckInterval = 0
		connect.AssertEqual(t, errors.Is(RunDowngradeGraceDeleteJob(ctx, deps, args), ErrDowngradeGraceDeleteDeps), true)
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})

		// a cluster the process does not name: its chain ends
		gone, err := json.Marshal(&downgradeGraceDeleteArgs{Stage: downgradeGraceDeleteStageCluster, ClusterId: "meta-gone"})
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, RunDowngradeGraceDeleteJob(ctx, self.deps(), gone), nil)
		connect.AssertEqual(t, self.pending(downgradeGraceDeleteClusterOnceKeyPrefix+"meta-gone") == nil, true)

		// a switch made once the run has begun stops it before its first move: a reseed turned on, the chain looking
		// again a paused recheck on, and the mode turned off, an idle one on; the repo stays active either way
		chainOnceKey := downgradeGraceDeleteClusterOnceKeyPrefix + self.first.ClusterId()
		for _, paused := range []bool{true, false} {
			calls := 0
			deps = self.deps()
			wait := settings.IdleInterval
			if paused {
				wait = settings.PausedRecheckInterval
				deps.Paused = func() bool {
					calls += 1
					return 1 < calls
				}
			} else {
				deps.Mode = func() server.SidecarDowngradeGraceMode {
					calls += 1
					if 1 < calls {
						return server.SidecarDowngradeGraceObserve
					}
					return server.SidecarDowngradeGraceOn
				}
			}
			connect.AssertEqual(t, RunDowngradeGraceDeleteJob(ctx, deps, args), nil)
			connect.AssertEqual(t, 1 < calls, true)
			connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
			connect.AssertEqual(t, self.lastOffered(chainOnceKey).RunAt.Equal(self.clock.Now().Add(wait)), true)
		}
	})
}

// The deletion id is the first 16 bytes of SHA-256 over the domain, the network and the fall's milliseconds.
func TestDowngradeGraceDeleteDeletionIdIsTheFalls(t *testing.T) {
	networkId := server.NewId()
	fall := time.Date(2026, 3, 4, 5, 6, 7, 8_000_000, time.UTC)
	connect.AssertEqual(t, model.DowngradeGraceDeletionId(networkId, fall), model.DowngradeGraceDeletionId(networkId, fall.Add(999*time.Microsecond)))
	connect.AssertEqual(t, model.DowngradeGraceDeletionId(networkId, fall) != model.DowngradeGraceDeletionId(networkId, fall.Add(time.Millisecond)), true)
	connect.AssertEqual(t, model.DowngradeGraceDeletionId(networkId, fall) != model.DowngradeGraceDeletionId(server.NewId(), fall), true)
}

// What a repo/ comes to: active and deleted move; a create's keying and a migration's moving and arriving are awaited,
// never moved; a tombstone, shredded or moved away, and any repo/ naming another network leave nothing to shred; but one
// moved away with an object left here still has its frees to run, and names the migration they run under.
func TestDowngradeGraceDeleteRepoStates(t *testing.T) {
	networkId, otherNetworkId := server.NewId(), server.NewId()
	repoId := sidecar.NewId()
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	blobs := sidecartest.NewFakeBlobs(clock, sidecartest.NewFaultQueue(), nil, sidecartest.DefaultFakeBlobsSettings())
	first, err := blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	run := &downgradeGraceDeleteRun{ctx: t.Context(), deps: &DowngradeGraceDeleteDeps{Blobs: blobs}, holds: sidecar.NewHoldSet(blobs, clock, nil)}
	state := func(repoState protocol.EvsRepoState, namedId server.Id) downgradeGraceRepoState {
		read := &EvsRepoRead{Cluster: first, Object: &protocol.EvsRepoObject{RepoId: repoId.Bytes(), State: repoState, NetworkId: sidecar.Id(namedId).Bytes()}}
		state, err := run.repoState(networkId, repoId, read)
		connect.AssertEqual(t, err, nil)
		return state
	}
	connect.AssertEqual(t, state(protocol.EvsRepoState_EVS_REPO_ACTIVE, networkId), downgradeGraceRepoMovable)
	connect.AssertEqual(t, state(protocol.EvsRepoState_EVS_REPO_DELETED, networkId), downgradeGraceRepoMovable)
	connect.AssertEqual(t, state(protocol.EvsRepoState_EVS_REPO_KEYING, networkId), downgradeGraceRepoWaiting)
	connect.AssertEqual(t, state(protocol.EvsRepoState_EVS_REPO_MOVING, networkId), downgradeGraceRepoWaiting)
	connect.AssertEqual(t, state(protocol.EvsRepoState_EVS_REPO_ARRIVING, networkId), downgradeGraceRepoWaiting)
	connect.AssertEqual(t, state(protocol.EvsRepoState_EVS_REPO_SHREDDED, networkId), downgradeGraceRepoNone)
	connect.AssertEqual(t, state(protocol.EvsRepoState_EVS_REPO_MOVED, networkId), downgradeGraceRepoNone)
	for _, repoState := range []protocol.EvsRepoState{
		protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED, protocol.EvsRepoState_EVS_REPO_KEYING,
		protocol.EvsRepoState_EVS_REPO_MOVING, protocol.EvsRepoState_EVS_REPO_ARRIVING, protocol.EvsRepoState_EVS_REPO_SHREDDING,
		protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_MOVED,
	} {
		connect.AssertEqual(t, state(repoState, otherNetworkId), downgradeGraceRepoNone)
	}
	none, err := run.repoState(networkId, repoId, &EvsRepoRead{})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, none, downgradeGraceRepoNone)
	none, err = run.repoState(networkId, repoId, nil)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, none, downgradeGraceRepoNone)

	if _, err := first.PutIfNoneMatch(t.Context(), "idx/"+sidecar.EvsKeyId(repoId)+"/0", []byte("sealed"), nil); err != nil {
		t.Fatal(err)
	}
	moved := &EvsRepoRead{Cluster: first, Object: &protocol.EvsRepoObject{
		RepoId: repoId.Bytes(), State: protocol.EvsRepoState_EVS_REPO_MOVED, NetworkId: sidecar.Id(networkId).Bytes(), MigrationId: sidecar.NewId().Bytes(),
	}}
	left, err := run.repoState(networkId, repoId, moved)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, left, downgradeGraceRepoFreeing)
	connect.AssertEqual(t, state(protocol.EvsRepoState_EVS_REPO_MOVED, otherNetworkId), downgradeGraceRepoNone)
	moved.Object.MigrationId = nil
	_, err = run.repoState(networkId, repoId, moved)
	connect.AssertEqual(t, err != nil, true)
}

// The once keys: a chain's is the job's name, a dot and its cluster, and neither the start's nor an objects stage's can
// be a chain's, whatever a cluster is named.
func TestDowngradeGraceDeleteOnceKeys(t *testing.T) {
	networkId := server.NewId()
	connect.AssertEqual(t, (&downgradeGraceDeleteArgs{Stage: downgradeGraceDeleteStageCluster, ClusterId: "meta-1"}).onceKey(), "quota.downgrade_grace_delete.meta-1")
	connect.AssertEqual(t, DowngradeGraceDeleteStartRequest(time.Time{}).OnceKey, "quota.downgrade_grace_delete")
	objects := (&downgradeGraceDeleteArgs{Stage: downgradeGraceDeleteStageObjects, NetworkId: &networkId, DowngradeMs: 1700000000123}).onceKey()
	connect.AssertEqual(t, objects, "quota.downgrade_grace_delete_objects."+networkId.String()+".1700000000123")
	for _, onceKey := range []string{DowngradeGraceDeleteStartRequest(time.Time{}).OnceKey, objects} {
		connect.AssertEqual(t, strings.HasPrefix(onceKey, downgradeGraceDeleteClusterOnceKeyPrefix), false)
	}
}

// Blobs whose clusters call afterPut after each PutIfMatch that applied.
type testHookBlobs struct {
	sidecar.BlobStore
	afterPut func(key string)
}

func (self *testHookBlobs) Cluster(clusterId string) (sidecar.BlobCluster, error) {
	cluster, err := self.BlobStore.Cluster(clusterId)
	if err != nil {
		return nil, err
	}
	return &testHookCluster{BlobCluster: cluster, afterPut: self.afterPut}, nil
}

func (self *testHookBlobs) FirstCluster() (sidecar.BlobCluster, error) {
	cluster, err := self.BlobStore.FirstCluster()
	if err != nil {
		return nil, err
	}
	return &testHookCluster{BlobCluster: cluster, afterPut: self.afterPut}, nil
}

type testHookCluster struct {
	sidecar.BlobCluster
	afterPut func(key string)
}

func (self *testHookCluster) PutIfMatch(ctx context.Context, key string, etag string, body []byte, options *sidecar.BlobPutOptions) (string, error) {
	newEtag, err := self.BlobCluster.PutIfMatch(ctx, key, etag, body, options)
	if err == nil {
		self.afterPut(key)
	}
	return newEtag, err
}
