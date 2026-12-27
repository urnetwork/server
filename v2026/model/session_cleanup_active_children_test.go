// A revocation's cleanup transaction must read its walk's active children, not
// their devices' history: a hosted proxy's device keeps every window it
// minted, and the maintenance stage gives a cleanup transaction one second
// however long that history is.
package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The device history of the test, the size of a hosted proxy's device on Main
// on 2026-12-18, where each cleanup transaction still read about three times
// its range after the walk read each device once per generation.
const sessionCleanupDeviceHistoryCount = 200_000

// The network_client rows one cleanup transaction may read for each active
// client of its tree: its candidates, the three generations of children, their
// locks and their deactivations each read a client a few times.
const sessionCleanupActiveClientReadLimit = 20

func sessionCleanupTestActiveOnDevice(ctx context.Context, deviceId server.Id) (active int64) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_client WHERE device_id=$1 AND active`, deviceId).Scan(&active))
	})
	return
}

// The production shape of 2026-12-18 on a hosted proxy's device: a revoked
// session's root with its session's children and many legacy children, on a
// device that minted 200,000 clients since the root, all retired. One cleanup
// transaction chooses the root and its session's children, finds the legacy
// children past the cascade limit, and takes 16 of them. Its reads must be
// bounded by the tree's active clients. Reading each device once per
// generation, it read the device's whole range three times, about 600,000
// rows, near the one-second maintenance stage on Main.
func TestSessionCleanupTransactionReadsActiveChildrenNotDeviceHistory(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		restore := session.Testing_SetSessionCreationEnabled(true)
		defer restore()
		legacyChildCount := 40
		tree := newSessionCleanupTree(t, ctx, "synthetic-cleanup-active-children", sessionCleanupBatchSize-1, legacyChildCount)
		var deviceId server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT device_id FROM network_client WHERE client_id=$1`, tree.rootId).Scan(&deviceId))
		})
		sessionCleanupTestSeedRetired(ctx, tree, deviceId, sessionCleanupDeviceHistoryCount)
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `ANALYZE network_client`))
		}, server.OptReadWrite())
		activeOnDevice := sessionCleanupTestActiveOnDevice(ctx, deviceId)

		// The test table is small enough that the planner may scan it
		// sequentially, which the production table never is.
		var complete bool
		var rowsRead int64
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_seqscan = off`))
			before := descendantWalkTestRowsRead(ctx, tx)
			complete = cleanupSessionOperationInTx(ctx, tx, tree.operation)
			rowsRead = descendantWalkTestRowsRead(ctx, tx) - before
		}, server.TxReadCommitted)
		t.Logf("one cleanup transaction read %d network_client rows; the device holds %d active of %d", rowsRead, activeOnDevice, sessionCleanupDeviceHistoryCount+activeOnDevice)

		if complete {
			t.Fatal("one transaction completed a cleanup larger than its batch")
		}
		if activeLegacy := sessionCleanupTestActiveOf(ctx, tree.legacyChildren); activeLegacy != legacyChildCount-sessionCleanupBatchSize {
			t.Fatalf("the transaction left %d of %d legacy children active; want its batch of %d gone", activeLegacy, legacyChildCount, sessionCleanupBatchSize)
		}
		if sessionCleanupActiveClientReadLimit*activeOnDevice <= rowsRead {
			t.Fatalf("one cleanup transaction read %d network_client rows for a tree of %d active clients on a device of %d", rowsRead, activeOnDevice, sessionCleanupDeviceHistoryCount+activeOnDevice)
		}
	})
}

func sessionCleanupTestActiveOf(ctx context.Context, clientIds []server.Id) (active int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_client WHERE client_id=ANY($1) AND active`, clientIds).Scan(&active))
	})
	return
}

// Until the active child index is built and valid, as before its migration
// or while it is built, the walk reads the same children from the parents'
// devices, each device once per read: the children of
// TestDescendantWalkKeepsEachParentsOwnBoundOnASharedDevice with the index and
// without it.
func TestDescendantWalkWithoutTheActiveChildIndexReadsTheSameChildren(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId, userSession := authClientTestNetwork(ctx, "test")
		now := server.NowUtc()
		oldParentClientId, deviceId := authClientTestClient(ctx, t, userSession)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET create_time = $2 WHERE client_id = $1`, oldParentClientId, now.Add(-72*time.Hour)))
		})
		youngParentClientId := descendantWalkTestInsertChild(ctx, networkId, deviceId, oldParentClientId, now)
		oldChildClientId := descendantWalkTestInsertChild(ctx, networkId, deviceId, oldParentClientId, now.Add(-48*time.Hour))
		youngWithinSkewClientId := descendantWalkTestInsertChild(ctx, networkId, deviceId, youngParentClientId, now.Add(-descendantMintClockSkew+time.Minute))
		descendantWalkTestInsertChild(ctx, networkId, deviceId, youngParentClientId, now.Add(-descendantMintClockSkew-time.Minute))
		otherParentClientId, otherDeviceId := authClientTestClient(ctx, t, userSession)
		otherChildClientId := descendantWalkTestInsertChild(ctx, networkId, otherDeviceId, otherParentClientId, now)
		// a child on another parent's device, and a retired child
		descendantWalkTestInsertChild(ctx, networkId, otherDeviceId, oldParentClientId, now)
		retiredClientId := descendantWalkTestInsertChild(ctx, networkId, deviceId, oldParentClientId, now)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false, deactivate_time = $2 WHERE client_id = $1`, retiredClientId, now))
		})

		parentClientIds := []server.Id{oldParentClientId, youngParentClientId, otherParentClientId}
		read := func() map[server.Id][]server.Id {
			var childClientIdsByParent map[server.Id][]server.Id
			server.Tx(ctx, func(tx server.PgTx) {
				var err error
				childClientIdsByParent, _, err = readActiveChildrenByParentInTx(
					ctx,
					tx,
					parentClientIds,
					networkId,
					func(parentClientId server.Id, minChildClientId server.Id) (server.Id, bool) {
						return minChildClientId, true
					},
				)
				server.Raise(err)
			}, server.TxReadCommitted)
			return childClientIdsByParent
		}
		sorted := func(clientIds ...server.Id) []server.Id {
			clientIds = slices.Clone(clientIds)
			slices.SortFunc(clientIds, func(a server.Id, b server.Id) int {
				return a.Cmp(b)
			})
			return clientIds
		}
		expected := map[server.Id][]server.Id{
			oldParentClientId:   sorted(youngParentClientId, oldChildClientId),
			youngParentClientId: sorted(youngWithinSkewClientId),
			otherParentClientId: sorted(otherChildClientId),
		}
		check := func(name string, childClientIdsByParent map[server.Id][]server.Id) {
			for parentClientId, expectedClientIds := range expected {
				found := sorted(childClientIdsByParent[parentClientId]...)
				if !slices.Equal(found, expectedClientIds) {
					t.Errorf("%s: parent %s: found children %v, want %v", name, parentClientId, found, expectedClientIds)
				}
			}
		}

		check("with the index", read())
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `DROP INDEX network_client_active_child_source_client_id`))
		}, server.OptReadWrite())
		check("without the index", read())
	})
}
