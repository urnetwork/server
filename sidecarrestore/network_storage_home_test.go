//go:build sidecar_pending

package sidecarrestore

// A network that brought its storage home, and its repos here (network_storage_home.go; owner decision 1585): it is home
// once every repo has left, and no sooner; and the end of its grace takes nothing of a network one of whose repos is still
// here, on whichever cluster, however long that lasts.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The states in which a repo may be the only whole copy.
var testUnprovenRepoStates = []protocol.EvsRepoState{
	protocol.EvsRepoState_EVS_REPO_KEYING, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED,
	protocol.EvsRepoState_EVS_REPO_ARRIVING, protocol.EvsRepoState_EVS_REPO_MOVING, protocol.EvsRepoState_EVS_REPO_MERGE_ARRIVING,
	protocol.EvsRepoState_EVS_REPO_MERGE_SEALED, protocol.EvsRepoState_EVS_REPO_WHOLE_ARRIVING,
}

func TestDowngradeGraceDeleteTakesNothingOfAnUnprovenRepo(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, true, "meta-1", "meta-2")
		for _, state := range testUnprovenRepoStates {
			network := self.network("grace-unproven", 2*time.Hour, protocol.EvsRepoState_EVS_REPO_MOVED, protocol.EvsRepoState_EVS_REPO_ACTIVE)
			next := self.network("grace-next", time.Hour, protocol.EvsRepoState_EVS_REPO_MOVED)
			movedId, repoId := network.repoIds[0], network.repoIds[1]
			self.placeOn(repoId, "meta-2")
			self.setRepoState(repoId, state)
			_, etag := self.repoObject(repoId)
			prefix := "idx/" + sidecar.EvsKeyId(movedId) + "/"
			if _, err := self.first.PutIfNoneMatch(ctx, prefix+"0", []byte("sealed"), nil); err != nil {
				t.Fatal(err)
			}
			entryCount := network.logEntryCount()

			for _, days := range []int{0, 1, 30, 90, 400} {
				self.clock.Advance(time.Duration(days) * 24 * time.Hour)
				self.start()
				self.runDue()
				object, now := self.repoObject(repoId)
				if now != etag || object.GetState() != state || self.shredRuns[repoId]+self.shredRuns[movedId] != 0 ||
					testKeyCount(t, ctx, self.host.Blobs, prefix) != 1 {
					t.Fatalf("a repo that is %s was touched after another %d days: %s", state, days, object.GetState())
				}
				if network.grace() == nil || network.head() == nil || network.logEntryCount() != entryCount || network.objectsPending() != nil {
					t.Fatalf("with a repo that is %s its log ended after another %d days", state, days)
				}
				if next.grace() != nil || next.head() != nil {
					t.Fatalf("a repo that is %s kept another network waiting", state)
				}
			}

			// proven at last
			self.setRepoState(repoId, protocol.EvsRepoState_EVS_REPO_MOVED)
			self.start()
			self.runDue()
			self.clock.Advance(10 * time.Minute)
			self.runDue()
			self.nextLook()
			connect.AssertEqual(t, testKeyCount(t, ctx, self.host.Blobs, prefix), 0)
			if network.grace() != nil || network.head() != nil || network.logEntryCount() != 0 {
				t.Fatalf("a repo that was %s left something behind once it was home", state)
			}
		}
	})
}

func TestNetworkStorageHomeIsEveryReposLeaving(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, false)
		network := self.hosted("home", protocol.EvsRepoState_EVS_REPO_MOVED, protocol.EvsRepoState_EVS_REPO_MOVED, protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_SHREDDING)
		read := func() (time.Time, bool, error) {
			return NetworkStorageHome(ctx, self.deps().Blobs, self.deps().Sequencer, network.networkId)
		}
		requireHome := func(want time.Time) {
			t.Helper()
			homeTime, home, err := read()
			if err != nil || !home || !homeTime.Equal(want.Truncate(time.Millisecond)) {
				t.Fatalf("home %t since %s, want %s: %v", home, homeTime, want, err)
			}
		}
		requireHere := func(what string) {
			t.Helper()
			if homeTime, home, err := read(); err != nil || home || !homeTime.IsZero() {
				t.Fatalf("%s: home %t since %s, %v", what, home, homeTime, err)
			}
		}
		requireHome(self.clock.Now().Add(-time.Hour))

		// the last one to leave says since when, and its settings are one of them
		self.clock.Advance(3 * time.Hour)
		self.setRepoState(network.repoIds[1], protocol.EvsRepoState_EVS_REPO_MOVED)
		requireHome(self.clock.Now())
		config := network.placeConfig()
		requireHere("its config repo is active")
		self.clock.Advance(time.Hour)
		self.setRepoState(config, protocol.EvsRepoState_EVS_REPO_MOVED)
		requireHome(self.clock.Now())
		lastTime := self.clock.Now()

		for _, state := range testUnprovenRepoStates {
			self.setRepoState(network.repoIds[0], state)
			requireHere("a repo is " + state.String())
		}
		// what the log says of a repo that is another network's doesn't count, and is no reason to wait
		connect.AssertEqual(t, repoIsHome(server.NewId(), self, network.repoIds[0]), true)
		connect.AssertEqual(t, repoIsHome(network.networkId, self, network.repoIds[0]), false)
		self.setRepoState(network.repoIds[0], protocol.EvsRepoState_EVS_REPO_MOVED)
		requireHome(lastTime)

		// nothing is known where something doesn't read
		requireError := func(what string) {
			t.Helper()
			if _, home, err := read(); err == nil || home {
				t.Fatalf("%s: home %t without an error", what, home)
			}
		}
		if _, err := self.faults.Add(&sidecartest.FaultPlan{Op: sidecartest.FaultOpGet, KeyPrefix: sidecar.EvsRepoObjectKey(network.repoIds[3]), Result: sidecartest.FailBeforeApply, Repeat: -1}); err != nil {
			t.Fatal(err)
		}
		requireError("a repo that does not read")
		self.faults.Clear()
		requireHome(lastTime)
		self.exec(`UPDATE network_acl_head SET version = version + 1 WHERE network_id = $1`, network.networkId)
		requireError("a log off its head")
		self.exec(`DELETE FROM network_acl_head WHERE network_id = $1`, network.networkId)
		requireError("no head")
		_, _, err := NetworkStorageHome(ctx, nil, self.deps().Sequencer, network.networkId)
		connect.AssertEqual(t, errors.Is(err, ErrDowngradeGraceDeleteDeps), true)
	})
}

func repoIsHome(networkId server.Id, world *testGraceWorld, repoId sidecar.Id) bool {
	world.t.Helper()
	object, _ := world.repoObject(repoId)
	_, left := repoLeftHome(networkId, &EvsRepoRead{Cluster: world.first, Object: object})
	return left
}

// A move home from the log's to the last repo's, by the hourly pass and the chain with nothing stubbed between them: no
// day counts while one repo is here, then 90 days with their mails, then everything is gone.
func TestStorageHomeRunsFromTheProofToTheEnd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestGraceWorld(t, ctx, true)
		// the fall is read at the database's clock
		self.clock.AdvanceTo(server.NowUtc())
		network := self.hosted("whole-move", protocol.EvsRepoState_EVS_REPO_MOVED, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		networkId := network.networkId
		self.exec(`UPDATE network_log_hosted SET moved_time = $2 WHERE network_id = $1`, networkId, self.clock.Now().Add(-time.Hour))
		t.Cleanup(model.Testing_SetNetworkStorageHome(func(ctx context.Context, networkId server.Id) (time.Time, bool, error) {
			return NetworkStorageHome(ctx, self.deps().Blobs, self.deps().Sequencer, networkId)
		}))
		queued := 0
		pass := func() {
			t.Helper()
			_, err := model.RunDowngradeGracePass(ctx, self.clock.Now(), nil, nil, &model.DowngradeGraceDeps{
				ReadEndReason: func(context.Context, server.Id) (string, error) { return model.DowngradeGraceEndReasonUnknown, nil },
				Mode:          func() server.SidecarDowngradeGraceMode { return server.SidecarDowngradeGraceOn },
				QueueDelete: func(context.Context, server.PgTx, server.Id, *model.NetworkDowngradeGrace) error {
					queued += 1
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		for range 120 {
			pass()
			if network.grace() != nil {
				t.Fatal("days count while a repo is here")
			}
			self.clock.Advance(24 * time.Hour)
		}
		self.start()
		self.runDue()
		connect.AssertEqual(t, network.states()[1], protocol.EvsRepoState_EVS_REPO_ACTIVE)
		connect.AssertEqual(t, network.head() != nil, true)

		self.setRepoState(network.repoIds[1], protocol.EvsRepoState_EVS_REPO_MOVED)
		homeTime := self.clock.Now()
		for self.clock.Now().Before(homeTime.Add(89 * 24 * time.Hour)) {
			pass()
			connect.AssertEqual(t, network.head() != nil && queued == 0, true)
			self.clock.Advance(12 * time.Hour)
		}
		for range 3 * 24 {
			pass()
			self.clock.Advance(time.Hour)
		}
		connect.AssertEqual(t, 0 < queued, true)
		self.start()
		self.runDue()
		connect.AssertEqual(t, network.grace() == nil && network.head() == nil, true)
		connect.AssertEqual(t, network.logEntryCount(), 0)
	})
}
