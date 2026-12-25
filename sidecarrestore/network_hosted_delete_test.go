//go:build sidecar_pending

package sidecarrestore

// network.hosted_delete on private Postgres and Redis and T2's fakes: a deleted network's repos are shredded once and
// its log, keys and devices' group objects go, while another network's stay; a hold keeps them to its end; a network a
// restore brought back, a log that ends before its head and a repo still being made keep everything they need. The
// requests under test are the ones a real deletion's transaction makes.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

type testHostedDelete struct {
	*testGraceWorld
	paused bool
}

// A world whose queue also runs the job under test, with pages of two keys.
func newTestHostedDelete(t testing.TB, ctx context.Context, realShred bool) *testHostedDelete {
	t.Helper()
	self := &testHostedDelete{testGraceWorld: newTestGraceWorld(t, ctx, realShred)}
	self.host.Tasks.Register(model.NetworkHostedDeleteJobName, func(ctx context.Context, args []byte) error {
		err := RunNetworkHostedDeleteJob(ctx, self.hostedDeps(), args)
		if err != nil {
			self.runErrors = append(self.runErrors, err)
		}
		return err
	})
	return self
}

func (self *testHostedDelete) hostedDeps() *NetworkHostedDeleteDeps {
	sequencerSettings := model.DefaultConfigLogSettings()
	sequencerSettings.Clock = self.clock
	settings := DefaultNetworkHostedDeleteSettings()
	settings.ListPageCount = 2
	return &NetworkHostedDeleteDeps{
		Blobs:     evsservice.NewBudgetedBlobs(self.host.Blobs),
		Tasks:     self.host.Tasks,
		Budget:    self.host.Budget,
		Clock:     self.clock,
		Sequencer: model.NewConfigLogSequencer(self.first, sequencerSettings, nil),
		Paused:    func() bool { return self.paused },
		Settings:  settings,
	}
}

// Enrolls count sidecars, each with a reader key and a delegation key on the first cluster, and answers the objects'
// keys.
func (self *testHostedDelete) enroll(networkId server.Id, count int) []string {
	self.t.Helper()
	keys := []string{}
	for range count {
		sidecarId := server.NewId()
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `
				INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
				VALUES ($1, $2, $3, 'ed25519', 'active', $4)
			`, sidecarId, networkId, make([]byte, 32), server.NowUtc()))
		})
		delegationKey, err := gkmservice.GkmDelegationKeyKey(sidecar.Id(networkId), append(sidecarId.Bytes(), sidecarId.Bytes()...))
		if err != nil {
			self.t.Fatal(err)
		}
		for _, key := range []string{gkmservice.GkmReaderKeyKey(sidecar.Id(sidecarId)), delegationKey} {
			if _, err := self.first.PutIfNoneMatch(self.ctx, key, []byte("object"), nil); err != nil {
				self.t.Fatal(err)
			}
			keys = append(keys, key)
		}
	}
	return keys
}

func (self *testHostedDelete) countPresent(keys []string) int {
	self.t.Helper()
	count := 0
	for _, key := range keys {
		_, err := self.first.Head(self.ctx, key)
		switch {
		case err == nil:
			count += 1
		case !errors.Is(err, sidecar.ErrBlobNotFound):
			self.t.Fatal(err)
		}
	}
	return count
}

// Deletes the network as an operator does and answers what its transaction queues, timed by the world's clock.
func (self *testHostedDelete) remove(networkId server.Id) []*sidecar.TaskRequest {
	self.t.Helper()
	settings := model.DefaultNetworkHostedDeleteQueueSettings()
	settings.SidecarPageCount = 2
	var requests []*sidecar.TaskRequest
	outcome := model.RemoveNetworkWithRemovals(self.ctx, networkId, nil, &model.RemoveNetworkStoreSnapshot{},
		func(tx server.PgTx, deletedNetwork *model.DeletedNetwork, userAuths map[string]bool) {
			requests = model.NetworkHostedDeleteRequestsInTx(self.ctx, tx, deletedNetwork.NetworkId, self.clock.Now(), settings)
		},
	).Outcome
	if outcome != model.RemoveNetworkRemoved {
		self.t.Fatalf("the deletion = %s", outcome)
	}
	return requests
}

func (self *testHostedDelete) queue(requests []*sidecar.TaskRequest) {
	self.t.Helper()
	for _, request := range requests {
		if err := self.host.Tasks.Schedule(self.ctx, request); err != nil {
			self.t.Fatal(err)
		}
	}
}

func (self *testHostedDelete) pendingStage(networkId server.Id, stage string) *sidecar.TaskRequest {
	onceKey := (&model.NetworkHostedDeleteArgs{Stage: stage, NetworkId: networkId}).OnceKey()
	for _, request := range self.host.Tasks.Pending() {
		if request.Name == model.NetworkHostedDeleteJobName && request.OnceKey == onceKey {
			return request
		}
	}
	return nil
}

func TestNetworkHostedDeleteTakesOnlyItsNetworksStore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestHostedDelete(t, ctx, true)
		network := self.network("hosted-gone", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED)
		other := self.network("hosted-other", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		keys, otherKeys := self.enroll(network.networkId, 3), self.enroll(other.networkId, 1)
		otherEntryCount := other.logEntryCount()

		requests := self.remove(network.networkId)
		// the store's, and two pages of its three devices
		connect.AssertEqual(t, len(requests), 3)
		self.queue(requests)
		self.runDue()
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING, protocol.EvsRepoState_EVS_REPO_SHREDDING})
		// the log names the repos until the last of them is gone
		connect.AssertEqual(t, 0 < network.logEntryCount(), true)
		// the same requests again, as a queue that lost the first run's end gives them, move nothing twice
		self.queue(requests)
		self.runDue()
		self.clock.Advance(20 * time.Second)
		self.runDue()
		self.clock.Advance(10 * time.Minute)
		self.runDue()
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_SHREDDED})
		self.clock.Advance(15 * time.Minute)
		self.runDue()
		connect.AssertEqual(t, network.logEntryCount(), 0)
		connect.AssertEqual(t, self.countPresent(keys), 0)
		connect.AssertEqual(t, self.pendingStage(network.networkId, model.NetworkHostedDeleteStageStore) == nil, true)
		connect.AssertEqual(t, self.pendingStage(network.networkId, model.NetworkHostedDeleteStageLog) == nil, true)

		connect.AssertEqual(t, other.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		connect.AssertEqual(t, other.logEntryCount(), otherEntryCount)
		connect.AssertEqual(t, self.countPresent(otherKeys), len(otherKeys))
	})
}

func TestNetworkHostedDeleteKeepsAHeldLogToTheHoldsEnd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestHostedDelete(t, ctx, true)
		network := self.network("hosted-held", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		keys := self.enroll(network.networkId, 1)
		caseId := sidecar.NewId()
		holdEnd := self.clock.Now().Add(6 * time.Hour).Truncate(time.Millisecond)
		holdBytes, err := sidecar.EncodeHoldRecord(&sidecar.HoldRecord{
			NetworkId:  sidecar.Id(network.networkId),
			CaseId:     caseId,
			Kind:       sidecar.HoldKindPreserve2703f,
			Scope:      sidecar.HoldScopeNetwork(),
			PlaceTime:  self.clock.Now().Add(-time.Hour),
			ExpireTime: holdEnd,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := self.first.PutIfNoneMatch(ctx, sidecar.HoldObjectKey(sidecar.Id(network.networkId), caseId), holdBytes, nil); err != nil {
			t.Fatal(err)
		}
		entryCount := network.logEntryCount()

		self.queue(self.remove(network.networkId))
		for range 12 {
			self.runDue()
			self.clock.Advance(15 * time.Minute)
		}
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDING})
		connect.AssertEqual(t, network.logEntryCount(), entryCount)
		connect.AssertEqual(t, self.countPresent(keys), len(keys))

		self.clock.AdvanceTo(holdEnd.Add(time.Second))
		for range 12 {
			self.runDue()
			self.clock.Advance(15 * time.Minute)
		}
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED})
		connect.AssertEqual(t, network.logEntryCount(), 0)
		connect.AssertEqual(t, self.countPresent(keys), 0)
	})
}

// A restore that brought the network's row back, a pause for one, and args or deps no run can use take nothing.
func TestNetworkHostedDeleteKeepsARestoredNetworksStore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestHostedDelete(t, ctx, false)
		network := self.network("hosted-restored", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		entryCount := network.logEntryCount()
		for _, stage := range []string{model.NetworkHostedDeleteStageStore, model.NetworkHostedDeleteStageLog} {
			args := &model.NetworkHostedDeleteArgs{Stage: stage, NetworkId: network.networkId}
			self.queue([]*sidecar.TaskRequest{args.Request(self.clock.Now(), 0)})
			self.runDue()
			connect.AssertEqual(t, self.pendingStage(network.networkId, stage) == nil, true)
		}
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		connect.AssertEqual(t, network.logEntryCount(), entryCount)

		self.queue(self.remove(network.networkId))
		self.paused = true
		self.runDue()
		connect.AssertEqual(t, network.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})
		waiting := self.pendingStage(network.networkId, model.NetworkHostedDeleteStageStore)
		connect.AssertEqual(t, waiting != nil && waiting.RunAt.Equal(self.clock.Now().Add(DefaultNetworkHostedDeleteSettings().PausedRecheckInterval)), true)

		for _, args := range []string{`{`, `{"stage":"store"}`, `{"stage":"other","network_id":"` + network.networkId.String() + `"}`, `{"stage":"sidecars","network_id":"` + network.networkId.String() + `"}`} {
			connect.AssertEqual(t, errors.Is(RunNetworkHostedDeleteJob(ctx, self.hostedDeps(), []byte(args)), model.ErrNetworkHostedDeleteArgs), true)
		}
		deps := self.hostedDeps()
		deps.Budget = nil
		connect.AssertEqual(t, errors.Is(RunNetworkHostedDeleteJob(ctx, deps, waiting.Args), ErrNetworkHostedDeleteDeps), true)
		deps = self.hostedDeps()
		deps.Settings.RecheckInterval = 0
		connect.AssertEqual(t, errors.Is(RunNetworkHostedDeleteJob(ctx, deps, waiting.Args), ErrNetworkHostedDeleteDeps), true)
	})
}

// A restore that begins after the store stage's start, or a row that came back since, stops the stage before its next
// move, which nothing undoes: the repo moved before it shreds on, and no other goes shredding. After a restore begun the
// stage looks again an interval on, and with the row back it ends.
func TestNetworkHostedDeleteMovesNothingOnceARestoreBeginsMidRun(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, c := range []struct {
			// what the third read of sidecar.yml, the one before the second repo's move, finds
			paused      bool
			rowReturned bool
		}{
			{paused: true},
			{rowReturned: true},
		} {
			self := newTestHostedDelete(t, ctx, false)
			network := self.network("hosted-midrun", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED)
			store := self.remove(network.networkId)[0]
			readCount := 0
			deps := self.hostedDeps()
			deps.Paused = func() bool {
				readCount += 1
				if readCount < 3 {
					return false
				}
				if c.rowReturned {
					server.Tx(ctx, func(tx server.PgTx) {
						server.RaisePgResult(tx.Exec(ctx, `
							INSERT INTO network (network_id, network_name, admin_user_id, contains_profanity)
							VALUES ($1, $2, $3, false)
						`, network.networkId, "midrun"+network.networkId.String(), server.NewId()))
					})
				}
				return c.paused
			}
			offeredCount := len(self.host.Tasks.AllRequests())
			connect.AssertEqual(t, RunNetworkHostedDeleteJob(ctx, deps, store.Args), nil)
			connect.AssertEqual(t, readCount, 3)
			movedCount := 0
			for _, state := range network.states() {
				if state == protocol.EvsRepoState_EVS_REPO_SHREDDING {
					movedCount += 1
				}
			}
			connect.AssertEqual(t, movedCount, 1)

			shredCount := 0
			again := []*sidecar.TaskRequest{}
			for _, request := range self.host.Tasks.AllRequests()[offeredCount:] {
				switch request.Name {
				case evsservice.EvsShredTaskName:
					shredCount += 1
				case model.NetworkHostedDeleteJobName:
					again = append(again, request)
				default:
					t.Fatalf("the run queued %s", request.Name)
				}
			}
			connect.AssertEqual(t, shredCount, 1)
			if c.paused {
				connect.AssertEqual(t, len(again), 1)
				connect.AssertEqual(t, again[0].OnceKey, store.OnceKey)
				connect.AssertEqual(t, again[0].RunAt.Equal(self.clock.Now().Add(DefaultNetworkHostedDeleteSettings().PausedRecheckInterval)), true)
			} else {
				connect.AssertEqual(t, len(again), 0)
			}
		}
	})
}

// A log that ends before the deleted head may have lost the entries that name repos, and a repo still being made has
// no state to shred from: neither lets the log, which names what is left, go.
func TestNetworkHostedDeleteKeepsTheLogWhileARepoMayBeLeft(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestHostedDelete(t, ctx, false)
		short := self.network("hosted-short", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		args := &model.NetworkHostedDeleteArgs{Stage: model.NetworkHostedDeleteStageStore, NetworkId: short.networkId, HeadVersion: short.head().Version + 1}
		self.remove(short.networkId)
		err := RunNetworkHostedDeleteJob(ctx, self.hostedDeps(), args.Request(self.clock.Now(), 0).Args)
		connect.AssertEqual(t, errors.Is(err, model.ErrNetworkHostedDeleteLogShort), true)
		connect.AssertEqual(t, short.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_ACTIVE})

		keying := self.network("hosted-keying", time.Hour, protocol.EvsRepoState_EVS_REPO_KEYING, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		entryCount := keying.logEntryCount()
		self.queue(self.remove(keying.networkId))
		self.runDue()
		connect.AssertEqual(t, keying.states(), []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_KEYING, protocol.EvsRepoState_EVS_REPO_SHREDDING})
		connect.AssertEqual(t, keying.logEntryCount(), entryCount)
		connect.AssertEqual(t, self.pendingStage(keying.networkId, model.NetworkHostedDeleteStageStore) != nil, true)
	})
}
