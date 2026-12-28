// A revocation's cleanup transaction must read each device of its walk once
// per generation, not once per parent: the transaction has to fit the
// maintenance stage's budget however long the device's history is.
package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Adds count retired clients of the revoked session to the tree's device,
// children of its root minted after every client of the tree: the device's
// history, which the walk reads from each parent's mint on.
func sessionCleanupTestSeedRetired(ctx context.Context, tree *sessionCleanupTree, deviceId server.Id, count int) {
	clientIds := make([]server.Id, count)
	for i := range clientIds {
		clientIds[i] = server.NewId()
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_client (
					client_id,
					network_id,
					device_id,
					description,
					create_time,
					auth_time,
					source_client_id,
					session_id,
					active,
					deactivate_time
				)
				SELECT seeded.client_id, $2, $3, 'retired', $4, $4, $5, $6, false, $4
				FROM unnest($1::uuid[]) AS seeded(client_id)
			`,
			clientIds,
			tree.networkId,
			deviceId,
			server.NowUtc(),
			tree.rootId,
			tree.operation.TargetSessionIds[0],
		))
	})
}

// The device reads a cleanup transaction may make, in device sizes: three
// generations (the candidates' children, the batch's children, the batch's
// descendants under their locks), with the transaction's own lookups far
// under a fourth.
const sessionCleanupDeviceReadLimit = 4

// The production shape of 2026-12-18: a revoked session's root with its
// session's children and many legacy children, on a device whose history is
// long. One cleanup transaction chooses the root and its session's children,
// finds the legacy children past the cascade limit, and takes 16 of them.
// Each of its three generations must read the device once. Before the fix,
// each read the device once per parent, 48 times in all, and on Main, with
// about 24,000 clients on the device, no cleanup transaction fit the
// one-second maintenance stage, so the revocation's cleanup stopped.
//
// The walk reads children through the active child index once it is built
// (TestSessionCleanupTransactionReadsActiveChildrenNotDeviceHistory); this
// reads them as a binary does before the index's migration, or while it is
// built, from the devices.
func TestSessionCleanupTransactionReadsItsDeviceOncePerGeneration(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		restore := session.Testing_SetSessionCreationEnabled(true)
		defer restore()
		legacyChildCount := 40
		tree := newSessionCleanupTree(t, ctx, "synthetic-cleanup-device-history", sessionCleanupBatchSize-1, legacyChildCount)
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `DROP INDEX network_client_active_child_source_client_id`))
		}, server.OptReadWrite())
		var deviceId server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT device_id FROM network_client WHERE client_id=$1`, tree.rootId).Scan(&deviceId))
		})
		sessionCleanupTestSeedRetired(ctx, tree, deviceId, 2000)
		var deviceRows int64
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_client WHERE device_id=$1`, deviceId).Scan(&deviceRows))
		})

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
		t.Logf("one cleanup transaction read %d network_client rows; the device holds %d", rowsRead, deviceRows)

		if complete {
			t.Fatal("one transaction completed a cleanup larger than its batch")
		}
		activeLegacy := 0
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_client WHERE client_id=ANY($1) AND active`, tree.legacyChildren).Scan(&activeLegacy))
		})
		if activeLegacy != legacyChildCount-sessionCleanupBatchSize {
			t.Fatalf("the transaction left %d of %d legacy children active; want its batch of %d gone", activeLegacy, legacyChildCount, sessionCleanupBatchSize)
		}
		if sessionCleanupDeviceReadLimit*deviceRows <= rowsRead {
			t.Fatalf("one cleanup transaction read %d network_client rows, %.1f times its device of %d", rowsRead, float64(rowsRead)/float64(deviceRows), deviceRows)
		}
	})
}

// Parents on one device share one read of it, from the least of their bounds.
// Each child is still found only for its own parent, on its parent's device,
// from its parent's bound on: a young parent's child minted beyond the
// tolerated clock skew stays unfound though an old parent's read covers it,
// and an old parent's child on another parent's device stays unfound though
// that device is read.
func TestDescendantWalkKeepsEachParentsOwnBoundOnASharedDevice(t *testing.T) {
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
		youngBeyondSkewClientId := descendantWalkTestInsertChild(ctx, networkId, deviceId, youngParentClientId, now.Add(-descendantMintClockSkew-time.Minute))
		otherParentClientId, otherDeviceId := authClientTestClient(ctx, t, userSession)
		otherChildClientId := descendantWalkTestInsertChild(ctx, networkId, otherDeviceId, otherParentClientId, now)
		strayClientId := descendantWalkTestInsertChild(ctx, networkId, otherDeviceId, oldParentClientId, now)

		var childClientIdsByParent map[server.Id][]server.Id
		server.Tx(ctx, func(tx server.PgTx) {
			var err error
			childClientIdsByParent, _, err = readActiveChildrenByParentInTx(
				ctx,
				tx,
				[]server.Id{oldParentClientId, youngParentClientId, otherParentClientId},
				networkId,
				func(parentClientId server.Id, minChildClientId server.Id) (server.Id, bool) {
					return minChildClientId, true
				},
			)
			server.Raise(err)
		}, server.TxReadCommitted)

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
		for parentClientId, expectedClientIds := range expected {
			found := sorted(childClientIdsByParent[parentClientId]...)
			if !slices.Equal(found, expectedClientIds) {
				t.Errorf("parent %s: found children %v, want %v", parentClientId, found, expectedClientIds)
			}
		}
		for _, clientIds := range childClientIdsByParent {
			if slices.Contains(clientIds, youngBeyondSkewClientId) {
				t.Error("a child minted beyond its parent's tolerated clock skew was found through another parent's read")
			}
			if slices.Contains(clientIds, strayClientId) {
				t.Error("a child on another parent's device was found for its own parent")
			}
		}
	})
}
