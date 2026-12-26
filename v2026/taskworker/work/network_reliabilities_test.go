// UpdateNetworkReliabilities beside UpdateReliabilities: a long re-anchor of the
// seven-day window belongs to the first chain alone.
package work

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/task"
)

// Runs f and delivers its panic, or nil.
func testingRunAside(f func()) <-chan any {
	done := make(chan any, 1)
	go func() {
		defer func() {
			done <- recover()
		}()
		f()
	}()
	return done
}

// Holds the row of the applied seven-day window until release, so that a
// re-anchor of it has read every block and cannot publish.
func (self *testingReliabilityGap) holdNetworkWindow() (release func()) {
	self.t.Helper()
	ctx := self.t.Context()
	held := make(chan struct{})
	released := make(chan struct{})
	done := testingRunAside(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			var maxBlockNumber int64
			server.Raise(tx.QueryRow(
				ctx,
				`SELECT max_block_number FROM client_reliability_running_window WHERE lookback_index = 1000 FOR UPDATE`,
			).Scan(&maxBlockNumber))
			close(held)
			select {
			case <-released:
			case <-ctx.Done():
			}
		}, server.TxReadCommitted, server.OptNoRetry())
	})
	select {
	case <-held:
	case err := <-done:
		self.t.Fatalf("the network window was not held: %v", err)
	}
	isReleased := false
	return func() {
		if !isReleased {
			isReleased = true
			close(released)
			if err := <-done; err != nil {
				self.t.Errorf("holding the network window: %v", err)
			}
		}
	}
}

// Waits until done, or until waiterCount backends of the test's database wait
// for a lock. Reports whether it was done.
func (self *testingReliabilityGap) waitDoneOrLocked(done <-chan any, waiterCount int) (isDone bool, err any) {
	self.t.Helper()
	ctx, cancel := context.WithTimeout(self.t.Context(), 2*time.Minute)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var count int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
				SELECT COUNT(*) FROM pg_stat_activity
				WHERE datname = current_database() AND 0 < cardinality(pg_blocking_pids(pid))
				`,
			).Scan(&count))
		})
		if waiterCount <= count {
			return false, nil
		}
		select {
		case err := <-done:
			return true, err
		case <-ctx.Done():
			self.t.Fatalf("neither done nor waiting for a lock: %v", ctx.Err())
		case <-ticker.C:
		}
	}
}

// Everything the network chain publishes, in a fixed order.
func (self *testingReliabilityGap) networkRows() (rows map[string]string) {
	self.t.Helper()
	ctx := self.t.Context()
	rows = map[string]string{}
	server.Db(ctx, func(conn server.PgConn) {
		for name, sql := range map[string]string{
			"window bounds":  `SELECT min_block_number, max_block_number FROM client_reliability_running_window WHERE lookback_index = 1000`,
			"window sums":    `SELECT * FROM client_reliability_running WHERE lookback_index = 1000 ORDER BY client_id`,
			"network scores": `SELECT * FROM network_connection_reliability_window_score ORDER BY network_id, country_location_id`,
			"buckets":        `SELECT * FROM network_connection_reliability_window ORDER BY network_id, bucket_number`,
		} {
			var value string
			server.Raise(conn.QueryRow(ctx, `SELECT COALESCE(jsonb_agg(to_jsonb(t))::text, '') FROM (`+sql+`) AS t`).Scan(&value))
			rows[name] = value
		}
	})
	return
}

// A re-anchor of the seven-day network window took 75 minutes inside
// UpdateReliabilities on 2026-12-23, and the provider list got no refresh for
// 111 minutes. While a re-anchor is held here, runs of the client chain
// complete, publish every client window to the newest drained block and queue
// their successor on the usual schedule. Released, the network rows are those
// of one pass over the same blocks.
func TestProviderRefreshDoesNotWaitForTheNetworkReanchor(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const refreshCount = int64(2)
		const refreshBlockCount = int64(10)
		fixture := newTestingReliabilityFleet(t, testingReliabilityGapClientCount, server.NowUtc().Unix()/60-2-refreshCount*refreshBlockCount)
		defer fixture.clientSession.Cancel()
		fixture.setDrained(fixture.lastBlockNumber, 0)
		client := fixture.run(&UpdateReliabilitiesArgs{MinTime: server.NowUtc().Add(-time.Hour)})
		network := fixture.runNetwork(&UpdateNetworkReliabilitiesArgs{MinTime: server.NowUtc().Add(-time.Hour)})
		network.assertNormalSchedule(t, "the network chain")
		if maxBlockNumber := fixture.networkMaxBlockNumber(); maxBlockNumber != fixture.lastBlockNumber+1 {
			t.Fatalf("the network scores end at %d, want %d", maxBlockNumber, fixture.lastBlockNumber+1)
		}
		// a marker that no current writer wrote re-anchors, whatever the shared
		// cluster's maintenance
		mandateReanchor := func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE client_reliability_running_window SET min_block_number = min_block_number WHERE lookback_index = 1000`))
			})
		}
		mandateReanchor()

		release := fixture.holdNetworkWindow()
		defer release()
		reanchored := testingRunAside(func() {
			fixture.runNetwork(&UpdateNetworkReliabilitiesArgs{MinTime: network.minTime(t)})
		})
		if isDone, err := fixture.waitDoneOrLocked(reanchored, 1); isDone {
			t.Fatalf("the re-anchor was not held: %v", err)
		}

		for refreshIndex := range refreshCount {
			firstBlockNumber := fixture.lastBlockNumber + 1 + refreshIndex*refreshBlockCount
			maxDrainedBlockNumber := firstBlockNumber + refreshBlockCount - 1
			fixture.drain(firstBlockNumber, refreshBlockCount, testingReliabilityGapClientCount)
			fixture.setDrained(maxDrainedBlockNumber, 0)
			var next testingReliabilitySuccessor
			refreshed := testingRunAside(func() {
				next = fixture.run(&UpdateReliabilitiesArgs{MinTime: client.minTime(t)})
			})
			if isDone, err := fixture.waitDoneOrLocked(refreshed, 2); !isDone {
				t.Fatalf("refresh %d of the provider scores waits for the network re-anchor", refreshIndex+1)
			} else if err != nil {
				t.Fatalf("refresh %d: %v", refreshIndex+1, err)
			}
			client = next
			client.assertNormalSchedule(t, fmt.Sprintf("refresh %d", refreshIndex+1))
			for lookbackIndex := range model.ClientLookbacks {
				if maxBlockNumber, count := fixture.scores(lookbackIndex, 1); maxBlockNumber != maxDrainedBlockNumber+1 || count != testingReliabilityGapClientCount {
					t.Errorf("refresh %d, lookback %d: scores to block %d, %d of %d at full weight, want to %d and all of them",
						refreshIndex+1, lookbackIndex, maxBlockNumber, count, testingReliabilityGapClientCount, maxDrainedBlockNumber+1)
				}
			}
			if maxBlockNumber := fixture.networkMaxBlockNumber(); maxBlockNumber != fixture.lastBlockNumber+1 {
				t.Errorf("refresh %d: the held re-anchor published to block %d", refreshIndex+1, maxBlockNumber)
			}
		}

		release()
		if err := <-reanchored; err != nil {
			t.Fatalf("the released re-anchor: %v", err)
		}
		released := fixture.networkRows()
		mandateReanchor()
		fixture.runNetwork(&UpdateNetworkReliabilitiesArgs{MinTime: network.minTime(t)})
		for name, want := range fixture.networkRows() {
			if got := released[name]; got != want || got == "" {
				t.Errorf("%s after the held re-anchor\n%s\nwant those of one pass\n%s", name, got, want)
			}
		}
	})
}

// The buckets cover the time from where the last run left off, through a stale
// rollup, and a worker start changes neither a queued run nor what it carries.
// A new chain's first run comes once a roll from a build with the network stage
// in UpdateReliabilities is over, and reaches back over that build's last one.
func TestUpdateNetworkReliabilitiesKeepsItsRange(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newTestingReliabilityGap(t, 0, 0)
		defer fixture.clientSession.Cancel()
		startWorker := func() (args UpdateNetworkReliabilitiesArgs, runAt time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				ScheduleUpdateNetworkReliabilities(fixture.clientSession, tx)
			})
			var argsJson string
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT args_json, run_at FROM pending_task WHERE run_once_key = $1`,
					task.RunOnce("update_network_reliabilities").String(),
				).Scan(&argsJson, &runAt))
			})
			server.Raise(json.Unmarshal([]byte(argsJson), &args))
			return
		}

		seedTime := server.NowUtc()
		seeded, seededRunAt := startWorker()
		if back, wait := seedTime.Sub(seeded.MinTime), seededRunAt.Sub(seedTime); back < 3*time.Hour-time.Minute || 3*time.Hour < back || wait < 3*time.Hour || 3*time.Hour+time.Minute < wait {
			t.Errorf("a new chain starts in %s and %s back, want 3 hours each", wait, back)
		}

		// four hours ago, and the drain is down
		minTime := server.NowUtc().Add(-4 * time.Hour)
		fixture.setDrained(fixture.lastBlockNumber, 11*time.Minute)
		stale := fixture.runNetwork(&UpdateNetworkReliabilitiesArgs{MinTime: minTime})
		stale.assertNormalSchedule(t, "a stale rollup")
		if maxBlockNumber := fixture.networkMaxBlockNumber(); maxBlockNumber != 0 || !stale.minTime(t).Equal(minTime) {
			t.Errorf("a stale rollup: scores to block %d, the next range starts at %s, want none and %s", maxBlockNumber, stale.minTime(t), minTime)
		}
		if args, runAt := startWorker(); !args.MinTime.Equal(minTime) || !runAt.Equal(stale.runAt) {
			t.Errorf("a worker start moved the queued run to %s from %s, its range to %s from %s", runAt, stale.runAt, args.MinTime, minTime)
		}

		// back again
		fixture.setDrained(fixture.lastBlockNumber, 0)
		start := server.NowUtc()
		live := fixture.runNetwork(&UpdateNetworkReliabilitiesArgs{MinTime: stale.minTime(t)})
		live.assertNormalSchedule(t, "a live rollup")
		if live.minTime(t).Before(start) {
			t.Errorf("the next range starts at %s, before this run", live.minTime(t))
		}
		var minBucketNumber, maxBucketNumber int64
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT COALESCE(MIN(bucket_number), 0), COALESCE(MAX(bucket_number), 0) FROM network_connection_reliability_window WHERE network_id = $1`,
				fixture.networkId,
			).Scan(&minBucketNumber, &maxBucketNumber))
		})
		blockCountPerBucket := int64(model.ReliabilityBlockCountPerBucket())
		if want := (minTime.Unix()/60 - 5) / blockCountPerBucket; want < minBucketNumber || minBucketNumber == 0 {
			t.Errorf("the buckets start at %d, want %d", minBucketNumber, want)
		}
		if want := fixture.lastBlockNumber / blockCountPerBucket; maxBucketNumber != want {
			t.Errorf("the buckets end at %d, want %d", maxBucketNumber, want)
		}
	})
}
