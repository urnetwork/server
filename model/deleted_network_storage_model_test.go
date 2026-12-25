//go:build sidecar_pending

package model

// What an account's deletion queues for its hosted storage (deleted_network_storage_model.go): the head its log is held
// to and every device it ever had, in pages, 20 minutes on; nothing for a network that never had a hosted log; the
// rows' own word on whether a network was deleted; and a stored count that does not bring a deleted account's row back.

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

func TestDeletedNetworkStorageRequests(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		deleteTime := server.NowUtc().Truncate(time.Millisecond)
		settings := DefaultDeletedNetworkStorageSettings()
		settings.SidecarPageCount = 2
		requestsOf := func(networkId server.Id) (requests []*sidecar.TaskRequest) {
			server.Tx(ctx, func(tx server.PgTx) {
				var err error
				requests, err = DeletedNetworkStorageRequestsInTx(ctx, tx, networkId, deleteTime, settings)
				server.Raise(err)
			})
			return
		}
		admit := func(networkId server.Id, count int) {
			server.Tx(ctx, func(tx server.PgTx) {
				for index := range count {
					status := "active"
					if index == 0 {
						// one removed long ago still has its objects
						status = "revoked"
					}
					server.RaisePgResult(tx.Exec(ctx, `
						INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
						VALUES ($1, $2, $3, 'ed25519', $4, $5)
					`, server.NewId(), networkId, make([]byte, 32), status, server.NowUtc()))
				}
			})
		}

		// devices alone are no hosted storage: a Community or Pro network has them too
		local := server.NewId()
		admit(local, 3)
		connect.AssertEqual(t, len(requestsOf(local)), 0)
		connect.AssertEqual(t, len(requestsOf(server.NewId())), 0)
		connect.AssertEqual(t, len(requestsOf(server.Id{})), 0)

		// a log half written on its way here goes alone, and with the objects of its devices where the network stored
		// here once before
		moving := server.NewId()
		admit(moving, 3)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_log_arrival (network_id, move_id, state, sidecar_id, genesis_sha256, version, chain, state_time)
				VALUES ($1, $2, $3, $4, $5, 2, $5, $6)
			`, moving, server.NewId(), int16(NetworkLogArrivalWriting), server.NewId(), make([]byte, 32), server.NowUtc()))
		})
		stagesOf := func(networkId server.Id) (stages []string) {
			for _, request := range requestsOf(networkId) {
				args, err := ParseDeletedNetworkStorageArgs(request.Args)
				if err != nil {
					t.Fatal(err)
				}
				stages = append(stages, args.Stage)
			}
			return
		}
		connect.AssertEqual(t, stagesOf(moving), []string{DeletedNetworkStorageStageLog})
		if err := SetNetworkStoredByteCount(ctx, moving, 1000); err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, stagesOf(moving), []string{DeletedNetworkStorageStageLog, DeletedNetworkStorageStageSidecars, DeletedNetworkStorageStageSidecars})

		hosted := server.NewId()
		admit(hosted, 5)
		chain := make([]byte, 32)
		chain[0] = 7
		if _, err := AdvanceNetworkAclHead(ctx, hosted, 4, chain, false); err != nil {
			t.Fatal(err)
		}
		requests := requestsOf(hosted)
		connect.AssertEqual(t, len(requests), 4)
		onceKeys := map[string]bool{}
		sidecarIds := map[server.Id]bool{}
		for index, request := range requests {
			connect.AssertEqual(t, request.Name, DeletedNetworkStorageJobName)
			connect.AssertEqual(t, request.RunAt.Equal(deleteTime.Add(20*time.Minute)), true)
			onceKeys[request.OnceKey] = true
			args := &DeletedNetworkStorageArgs{}
			connect.AssertEqual(t, json.Unmarshal(request.Args, args), nil)
			connect.AssertEqual(t, args.Check(), nil)
			connect.AssertEqual(t, args.NetworkId, hosted)
			connect.AssertEqual(t, args.StartMs, request.RunAt.UnixMilli())
			connect.AssertEqual(t, args.OnceKey(), request.OnceKey)
			if index == 0 {
				connect.AssertEqual(t, args.Stage, DeletedNetworkStorageStageRepos)
				connect.AssertEqual(t, args.Head().Version, uint64(4))
				connect.AssertEqual(t, args.Head().Chain, chain)
				continue
			}
			connect.AssertEqual(t, args.Stage, DeletedNetworkStorageStageSidecars)
			for _, sidecarId := range args.SidecarIds {
				sidecarIds[sidecarId] = true
			}
		}
		connect.AssertEqual(t, len(onceKeys), 4)
		connect.AssertEqual(t, len(sidecarIds), 5)

		// the head went at a plan's end and its objects may still be going: the quota state outlives it
		ended := server.NewId()
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, ended, 0), nil)
		requests = requestsOf(ended)
		connect.AssertEqual(t, len(requests), 1)
		args := &DeletedNetworkStorageArgs{}
		connect.AssertEqual(t, json.Unmarshal(requests[0].Args, args), nil)
		connect.AssertEqual(t, args.Head() == nil, true)

		connect.AssertEqual(t, DeletedNetworkDeletionId(hosted) == DeletedNetworkDeletionId(hosted), true)
		connect.AssertEqual(t, DeletedNetworkDeletionId(hosted) == DeletedNetworkDeletionId(ended), false)
	})
}

func TestDeletedNetworkRecordsAndTheRowsLeft(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		liveId, deletedId, missingId := server.NewId(), server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, liveId, "live"+liveId.String()[:8], server.NewId())
		deleteTime := server.NowUtc().Truncate(time.Millisecond)
		server.Tx(ctx, func(tx server.PgTx) {
			RecordNetworkDeletionInTx(tx, ctx, deletedId, NetworkDeletionSourceAccount, deleteTime)
		})
		records, err := GetDeletedNetworkRecords(ctx, []server.Id{missingId, deletedId, liveId})
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, len(records), 3)
		connect.AssertEqual(t, []bool{records[0].Deleted(), records[1].Deleted(), records[2].Deleted()}, []bool{false, true, false})
		connect.AssertEqual(t, []bool{records[0].Exists, records[1].Exists, records[2].Exists}, []bool{false, false, true})
		connect.AssertEqual(t, records[1].NetworkId, deletedId)
		connect.AssertEqual(t, records[1].DeleteTime.Equal(deleteTime), true)
		none, err := GetDeletedNetworkRecords(ctx, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(none), 0)

		// the nightly count writes a live network's and not a deleted one's
		stored := func(networkId server.Id) (count int64) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT COALESCE(sum(stored_byte_count), -1) FROM network_quota_state WHERE network_id = $1`, networkId).Scan(&count))
			})
			return
		}
		for _, networkId := range []server.Id{liveId, deletedId} {
			connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, 7), nil)
		}
		connect.AssertEqual(t, stored(liveId), int64(7))
		connect.AssertEqual(t, stored(deletedId), int64(-1))
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, liveId, 9), nil)
		connect.AssertEqual(t, stored(liveId), int64(9))

		// what is left of a deleted network goes, and nothing of a live one
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_quota_state (network_id, stored_byte_count, storage_over) VALUES ($1, 3, false)`, deletedId))
		})
		for _, networkId := range []server.Id{liveId, deletedId} {
			connect.AssertEqual(t, RemoveDeletedNetworkStorageRows(ctx, networkId, server.NowUtc()), nil)
		}
		connect.AssertEqual(t, stored(liveId), int64(9))
		connect.AssertEqual(t, stored(deletedId), int64(-1))
	})
}
