//go:build sidecar_pending

package model

// QUOTA-M2-12's nightly reconcile: an injected storage_over corrected from the count and the limit, a
// connected set's expired member dropped and its live one kept, a spent mark no balance backs lifted, all
// refusing nothing, and the pass paged by network.

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

func TestReconcileSidecarCountersCorrectsAndRefusesNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{"storage": 1024 * 1024 * 1024, "sidecar_clients": 20})()
		// a Community network's hosted storage is never limited (D-QUOTA-13): these exercise the limit's mechanics
		defer Testing_SetCommunityStorageLimited(true)()
		now := server.NowUtc()
		under := server.NewId()
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, under, 10), nil)
		// injected: over its limit by the flag, under it by the count
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_quota_state SET storage_over = true WHERE network_id = $1`, under))
		})
		// a spent mark with an in-window balance holding room
		spent := server.NewId()
		testingAddTierBalance(t, ctx, spent, false, now.Add(-time.Hour), now.Add(time.Hour))
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, spent, 0), nil)
		connect.AssertEqual(t, MarkNetworkSpent(ctx, spent, now), nil)
		// a connected set with one expired member and one live one
		key := networkSidecarConnectedKey(under)
		server.Redis(ctx, func(client server.RedisClient) {
			server.Raise(client.ZAdd(ctx, key,
				redis.Z{Score: float64(now.Add(-time.Second).UnixMilli()), Member: "expired"},
				redis.Z{Score: float64(now.Add(time.Minute).UnixMilli()), Member: "live"},
			).Err())
		})

		result, err := ReconcileSidecarCounters(ctx, now, nil, 1)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.LookedCount, 1)
		connect.AssertEqual(t, result.LastNetworkId != nil, true)
		connect.AssertEqual(t, result.SpentCleared, 1)
		for result.LastNetworkId != nil {
			next, err := ReconcileSidecarCounters(ctx, now, result.LastNetworkId, 1)
			connect.AssertEqual(t, err, nil)
			// only the first page runs the spent pass
			connect.AssertEqual(t, next.SpentCleared, 0)
			result.StorageOverCorrected += next.StorageOverCorrected
			result.ConnectedExpiredRemoved += next.ConnectedExpiredRemoved
			result.LastNetworkId = next.LastNetworkId
		}
		connect.AssertEqual(t, result.StorageOverCorrected, 1)
		connect.AssertEqual(t, result.ConnectedExpiredRemoved, int64(1))

		var storageOver bool
		var spentTime *time.Time
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT storage_over FROM network_quota_state WHERE network_id = $1`, under).Scan(&storageOver))
			server.Raise(conn.QueryRow(ctx, `SELECT spent_time FROM network_quota_state WHERE network_id = $1`, spent).Scan(&spentTime))
		})
		connect.AssertEqual(t, storageOver, false)
		connect.AssertEqual(t, spentTime == nil, true)
		server.Redis(ctx, func(client server.RedisClient) {
			members, err := client.ZRangeByScore(ctx, key, &redis.ZRangeBy{Min: "-inf", Max: "+inf"}).Result()
			server.Raise(err)
			connect.AssertEqual(t, members, []string{"live"})
		})
	})
}

// A usage batch that lands while the reconcile holds the page it read has judged its own count, and that answer stands: a
// person who deleted down to under the limit is not made read-only by the pass's older reading, nor is a network that
// went over in the meantime left open.
func TestReconcileSidecarCountersKeepsAnAnswerThatLandedMeanwhile(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		defer Testing_SetCommunityStorageLimited(true)()
		cases := []struct {
			name string
			// the count and the limit it was last judged against
			storedByteCount int64
			judgedLimit     int64
			// the limit when the pass runs, and what the batch moves the count by
			limit       int64
			byteDelta   int64
			storageOver bool
		}{
			{name: "deleted under a lowered limit", storedByteCount: 100, judgedLimit: 1000, limit: 50, byteDelta: -80, storageOver: false},
			{name: "written over a raised limit", storedByteCount: 100, judgedLimit: 50, limit: 1000, byteDelta: 2000, storageOver: true},
		}
		for _, c := range cases {
			networkId := server.NewId()
			func() {
				defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{"storage": c.judgedLimit, "sidecar_clients": 20})()
				if err := SetNetworkStoredByteCount(ctx, networkId, c.storedByteCount); err != nil {
					t.Fatalf("%s: %s", c.name, err)
				}
			}()
			func() {
				defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{"storage": c.limit, "sidecar_clients": 20})()

				// the batch has written its count and not committed
				batchPids := make(chan int32, 1)
				releaseBatch := make(chan struct{})
				batchDone := runPaymentModelTest(func() error {
					var returnErr error
					server.Tx(ctx, func(tx server.PgTx) {
						server.Raise(ApplyStoredByteDeltaInTx(ctx, tx, networkId, c.byteDelta))
						batchPids <- lastOwnerTestBackendPid(ctx, tx)
						select {
						case <-releaseBatch:
						case <-ctx.Done():
							returnErr = ctx.Err()
							server.Raise(returnErr)
						}
					}, server.OptNoRetry())
					return returnErr
				})
				var batchPid int32
				select {
				case batchPid = <-batchPids:
				case <-ctx.Done():
					t.Fatalf("%s: the batch did not write", c.name)
				}

				// the pass reads the page from before the batch, then waits for its row
				var result ReconcileSidecarCountersResult
				reconcileDone := runPaymentModelTest(func() (returnErr error) {
					result, returnErr = ReconcileSidecarCounters(ctx, server.NowUtc(), nil, 100)
					return
				})
				_, waitErr := waitForLastOwnerLockWaiter(ctx, batchPid)
				if waitErr != nil {
					cancel()
				}
				close(releaseBatch)
				batchErr := awaitPaymentModelTest(batchDone)
				reconcileErr := awaitPaymentModelTest(reconcileDone)
				if waitErr != nil || batchErr != nil || reconcileErr != nil {
					t.Fatalf("%s: wait %v, batch %v, reconcile %v", c.name, waitErr, batchErr, reconcileErr)
				}

				var storedByteCount int64
				var storageOver bool
				server.Db(ctx, func(conn server.PgConn) {
					server.Raise(conn.QueryRow(
						ctx,
						`SELECT stored_byte_count, storage_over FROM network_quota_state WHERE network_id = $1`,
						networkId,
					).Scan(&storedByteCount, &storageOver))
				})
				if storedByteCount != c.storedByteCount+c.byteDelta || storageOver != c.storageOver {
					t.Errorf("%s: %d bytes with over %t, want %d with over %t", c.name, storedByteCount, storageOver, c.storedByteCount+c.byteDelta, c.storageOver)
				}
				if result.StorageOverCorrected != 0 {
					t.Errorf("%s: %d networks corrected, want none", c.name, result.StorageOverCorrected)
				}
			}()
		}
	})
}
