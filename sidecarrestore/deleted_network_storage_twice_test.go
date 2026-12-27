//go:build sidecar_pending

package sidecarrestore

// network.deleted_storage run again: the same requests a second time, as a queue that lost the first run's end gives
// them, move nothing twice, and a network's row that comes back while a run is under way stops the run before its next
// move, which nothing undoes.

import (
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func TestDeletedAccountsStorageGoesOnceThoughItsRequestsRunTwice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDeletedWorld(t, t.Context())
		account := self.account("twice", protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED)
		other := self.account("other", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		otherBefore := other.snapshot()

		runAt := account.delete()
		requests := []*sidecar.TaskRequest{
			account.pending(model.DeletedNetworkStorageStageRepos), account.pending(model.DeletedNetworkStorageStageSidecars),
		}
		moved := []string{}
		for range 2 {
			for _, request := range requests {
				if err := self.host.Tasks.Schedule(self.ctx, request); err != nil {
					t.Fatal(err)
				}
			}
			self.clock.AdvanceTo(runAt)
			self.run()
			etags := ""
			for _, repoId := range account.repoIds {
				object, etag := self.repoObject(repoId)
				connect.AssertEqual(t, object.GetState(), protocol.EvsRepoState_EVS_REPO_SHREDDING)
				etags += etag + " "
			}
			moved = append(moved, etags)
			// the log names the repos until the last of them is gone
			connect.AssertEqual(t, 0 < testKeyCount(t, self.ctx, self.host.Blobs, sidecar.ConfigEntryKeyPrefix(sidecar.Id(account.networkId))), true)
		}
		connect.AssertEqual(t, moved[1], moved[0])

		self.runShredsAndLookAgain(account)
		account.assertGone()
		other.assertUnchanged(otherBefore)
	})
}

func TestDeletedAccountsStorageStopsOnceItsRowComesBackMidRun(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDeletedWorld(t, t.Context())
		account := self.account("midrun", protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED)
		runAt := account.delete()
		self.clock.AdvanceTo(runAt)
		request := account.pending(model.DeletedNetworkStorageStageRepos)

		// the third look is the one before the second repo's move
		looks := 0
		self.pausedNow = func() bool {
			looks += 1
			if looks == 3 {
				server.Tx(self.ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(self.ctx, `
						INSERT INTO network (network_id, network_name, admin_user_id, contains_profanity)
						VALUES ($1, $2, $3, false)
					`, account.networkId, "midrun"+account.networkId.String(), account.ownerId))
				})
			}
			return false
		}
		offeredCount := len(self.host.Tasks.AllRequests())
		connect.AssertEqual(t, RunDeletedNetworkStorageJob(self.ctx, self.storageDeps(), request.Args), nil)
		connect.AssertEqual(t, looks, 3)

		movedCount := 0
		for _, state := range account.states() {
			if state == protocol.EvsRepoState_EVS_REPO_SHREDDING {
				movedCount += 1
			}
		}
		connect.AssertEqual(t, movedCount, 1)
		shredCount := 0
		for _, offered := range self.host.Tasks.AllRequests()[offeredCount:] {
			switch offered.Name {
			case evsservice.EvsShredTaskName:
				shredCount += 1
			case model.DeletedNetworkStorageJobName:
				// it looks again, and the next look, which reads the row first, ends the job
			default:
				t.Fatalf("the run queued %s", offered.Name)
			}
		}
		connect.AssertEqual(t, shredCount, 1)

		states := account.states()
		self.clock.AdvanceTo(self.clock.Now().Add(DefaultDeletedNetworkStorageJobSettings().PausedRecheckInterval))
		connect.AssertEqual(t, RunDeletedNetworkStorageJob(self.ctx, self.storageDeps(), request.Args), nil)
		connect.AssertEqual(t, account.states(), states)
	})
}
