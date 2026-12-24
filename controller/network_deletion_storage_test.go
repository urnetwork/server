//go:build sidecar_pending

package controller

// Every deletion of a network queues the deletion of its hosted storage in its own transaction
// (scheduleDeletedNetworkStorageInTx): an account's, a Team's by its Owner, and a guest's. A refused deletion queues
// none, nor does that of a network which keeps its storage on its own devices. What the job then does is
// sidecarrestore/deleted_network_storage_test.go's.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/task"
)

func TestNetworkDeletionQueuesItsHostedStoragesDeletion(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		host := func(networkId server.Id) {
			if _, err := model.AdvanceNetworkAclHead(ctx, networkId, 3, make([]byte, 32), false); err != nil {
				t.Fatal(err)
			}
		}
		queued := func(networkId server.Id) (args []*model.DeletedNetworkStorageArgs) {
			for _, pending := range task.GetTasks(ctx, task.ListPendingTasks(ctx)...) {
				if !strings.Contains(pending.RunOnceKey, model.DeletedNetworkStorageJobName) {
					continue
				}
				taskArgs := &sidecarhost.SidecarTaskArgs{}
				storageArgs := &model.DeletedNetworkStorageArgs{}
				if err := json.Unmarshal([]byte(pending.ArgsJson), taskArgs); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(taskArgs.Args, storageArgs); err != nil {
					t.Fatal(err)
				}
				connect.AssertEqual(t, pending.ClientByJwtJson, "")
				if storageArgs.NetworkId == networkId {
					args = append(args, storageArgs)
				}
			}
			return
		}
		remove := func(networkId server.Id, adminUserId server.Id) model.RemoveNetworkOutcome {
			clientSession := session.NewLocalClientSession(ctx, "192.0.2.1:1", nil)
			defer clientSession.Cancel()
			return RemoveNetworkAndContacts(clientSession, networkId, &adminUserId, &model.RemoveNetworkStoreSnapshot{}).Outcome
		}

		// refused, a wrong administrator: nothing queued
		accountId, ownerId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, accountId, "hosted"+accountId.String()[:8], ownerId)
		host(accountId)
		connect.AssertEqual(t, remove(accountId, server.NewId()), model.RemoveNetworkNotFound)
		connect.AssertEqual(t, len(queued(accountId)), 0)

		before := server.NowUtc()
		connect.AssertEqual(t, remove(accountId, ownerId), model.RemoveNetworkRemoved)
		args := queued(accountId)
		connect.AssertEqual(t, len(args), 1)
		connect.AssertEqual(t, args[0].Stage, model.DeletedNetworkStorageStageRepos)
		connect.AssertEqual(t, args[0].Head().Version, uint64(3))
		connect.AssertEqual(t, before.Add(20*time.Minute).UnixMilli() <= args[0].StartMs, true)

		// on its own devices: nothing of it is ours to delete
		localId, localOwnerId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, localId, "local"+localId.String()[:8], localOwnerId)
		connect.AssertEqual(t, remove(localId, localOwnerId), model.RemoveNetworkRemoved)
		connect.AssertEqual(t, len(queued(localId)), 0)

		// a Team its Owner deletes, and not the Owner's own account
		owner := newLastOwnerRoutePerson(t, ctx, "storage-owner")
		host(owner.networkId)
		teamId, _ := owner.createTeam(t, "storage-team")
		host(teamId)
		var teamOwnerOfRecord server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT admin_user_id FROM network WHERE network_id = $1`, teamId).Scan(&teamOwnerOfRecord))
		})
		connect.AssertEqual(t, remove(teamId, teamOwnerOfRecord), model.RemoveNetworkRemoved)
		connect.AssertEqual(t, len(queued(teamId)), 1)
		connect.AssertEqual(t, len(queued(owner.networkId)), 0)

		// a guest's expiry goes through the other scheduler
		guestId := server.NewId()
		host(guestId)
		server.Tx(ctx, func(tx server.PgTx) {
			ScheduleDeletedNetworkCleanup(ctx)(tx, &model.DeletedNetwork{NetworkId: guestId}, map[string]bool{})
		})
		connect.AssertEqual(t, len(queued(guestId)), 1)

		// a person with no network of their own leaves nothing hosted
		server.Tx(ctx, func(tx server.PgTx) {
			ScheduleDeletedNetworkCleanup(ctx)(tx, &model.DeletedNetwork{UserOnly: true, UserIds: []server.Id{server.NewId()}}, map[string]bool{})
		})
		connect.AssertEqual(t, len(queued(server.Id{})), 0)
	})
}
