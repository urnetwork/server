// UpdateReliabilities across a gap in the drain: what a run publishes, whether
// it starts the long network stage, and when the next run comes, through the
// task, its post and the queue. Like the fixture, these tests use only what
// predates the deferral, so they run unchanged against the task before it.
package work

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

const testingReliabilityGapClientCount = 30

// A fleet of providers with 13 hours of perfect history and a recent gap.
type testingReliabilityGap struct {
	t             testing.TB
	networkId     server.Id
	clientIds     []server.Id
	clientSession *session.ClientSession
	// the newest drained block, two blocks old, as the rollup leaves it
	maxDrainedBlockNumber int64
	// the last block before the gap
	lastBlockNumber int64
}

func newTestingReliabilityGap(t testing.TB, gapBlockCount int64, drainedBlockCount int64) *testingReliabilityGap {
	t.Helper()
	maxDrainedBlockNumber := server.NowUtc().Unix()/60 - 2
	lastBlockNumber := maxDrainedBlockNumber - drainedBlockCount - gapBlockCount
	self := newTestingReliabilityFleet(t, testingReliabilityGapClientCount, lastBlockNumber)
	self.maxDrainedBlockNumber = maxDrainedBlockNumber
	if 0 < drainedBlockCount {
		self.drain(maxDrainedBlockNumber-drainedBlockCount+1, drainedBlockCount, testingReliabilityGapClientCount)
	}
	return self
}

// A fleet of clientCount providers whose history ends at lastBlockNumber.
func newTestingReliabilityFleet(t testing.TB, clientCount int, lastBlockNumber int64) *testingReliabilityGap {
	t.Helper()
	ctx := t.Context()
	self := &testingReliabilityGap{
		t:                     t,
		networkId:             server.NewId(),
		clientSession:         session.Testing_CreateClientSession(ctx, nil),
		maxDrainedBlockNumber: lastBlockNumber,
		lastBlockNumber:       lastBlockNumber,
	}
	for range clientCount {
		self.clientIds = append(self.clientIds, server.NewId())
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO network_client_location_reliability (
				client_id, network_id, update_block_number,
				city_location_id, region_location_id, country_location_id,
				client_address_hash_count, location_count, connected
			)
			SELECT client_id, $2, 1, $3, $3, $3, 1, 1, true
			FROM unnest($1::uuid[]) AS t(client_id)
			`,
			self.clientIds,
			self.networkId,
			server.NewId(),
		))
	})
	self.drain(lastBlockNumber-13*60+1, 13*60, clientCount)
	return self
}

// Drains blockCount blocks in which the first validCount providers are valid
// and the others report without being valid.
func (self *testingReliabilityGap) drain(firstBlockNumber int64, blockCount int64, validCount int) {
	self.t.Helper()
	ctx := self.t.Context()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO client_reliability (
				block_number, client_address_hash, network_id, client_id,
				connection_established_count, provide_enabled_count, receive_message_count, valid
			)
			SELECT
				block_number, decode(md5(client_id::text)||md5(client_id::text), 'hex'), $4, client_id,
				1, 1, CASE WHEN n <= $5 THEN 1 ELSE 0 END, n <= $5
			FROM generate_series($1::bigint, $1::bigint + $2::bigint - 1) AS gs(block_number)
			CROSS JOIN unnest($3::uuid[]) WITH ORDINALITY AS t(client_id, n)
			`,
			firstBlockNumber,
			blockCount,
			self.clientIds,
			self.networkId,
			validCount,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO client_reliability_block (block_number, client_count, valid_client_count)
			SELECT block_number, $3::bigint, $4::bigint
			FROM generate_series($1::bigint, $1::bigint + $2::bigint - 1) AS gs(block_number)
			`,
			firstBlockNumber,
			blockCount,
			len(self.clientIds),
			validCount,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO client_reliability_sync (min_block_number, max_block_number) VALUES ($1, $2)`,
			firstBlockNumber,
			firstBlockNumber+blockCount-1,
		))
	})
}

// The rollup's mark, as of an age ago.
func (self *testingReliabilityGap) setDrained(maxDrainedBlockNumber int64, age time.Duration) {
	ctx := self.t.Context()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO client_reliability_rollup (singleton_id, max_drained_block, update_time)
			VALUES (1, $1, $2)
			ON CONFLICT (singleton_id) DO UPDATE
			SET max_drained_block = EXCLUDED.max_drained_block, update_time = EXCLUDED.update_time
			`,
			maxDrainedBlockNumber,
			server.NowUtc().Add(-age),
		))
	})
}

// The queued successor of a run.
type testingReliabilitySuccessor struct {
	argsJson string
	runAt    time.Time
	// the bounds of the post's clock
	postStart time.Time
	postEnd   time.Time
}

func (self testingReliabilitySuccessor) minTime(t testing.TB) time.Time {
	t.Helper()
	var args struct {
		MinTime time.Time `json:"min_time"`
	}
	if err := json.Unmarshal([]byte(self.argsJson), &args); err != nil {
		t.Fatal(err)
	}
	return args.MinTime
}

// The successor runs half an hour after the run completed.
func (self testingReliabilitySuccessor) assertNormalSchedule(t testing.TB, label string) {
	t.Helper()
	if self.runAt.Before(self.postStart.Add(30*time.Minute)) || self.postEnd.Add(30*time.Minute).Before(self.runAt) {
		t.Errorf("%s: the next run is at %s, %s after this one completed, want 30 minutes", label, self.runAt, self.runAt.Sub(self.postEnd))
	}
}

// Runs the task and its post, as the worker does.
func (self *testingReliabilityGap) run(args *UpdateReliabilitiesArgs) (successor testingReliabilitySuccessor) {
	self.t.Helper()
	ctx := self.t.Context()
	result, err := UpdateReliabilities(args, self.clientSession)
	if err != nil {
		self.t.Fatal(err)
	}
	// the worker stores the result and can run the post from the stored one
	resultJson, err := json.Marshal(result)
	if err != nil {
		self.t.Fatal(err)
	}
	storedResult := &UpdateReliabilitiesResult{}
	if err := json.Unmarshal(resultJson, storedResult); err != nil {
		self.t.Fatal(err)
	}
	runOnceKey := task.RunOnce("update_reliabilities").String()
	successor.postStart = server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE run_once_key = $1`, runOnceKey))
		if err := UpdateReliabilitiesPost(args, storedResult, self.clientSession, tx); err != nil {
			self.t.Fatal(err)
		}
	})
	successor.postEnd = server.NowUtc()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT args_json, run_at FROM pending_task WHERE run_once_key = $1`, runOnceKey).Scan(&successor.argsJson, &successor.runAt))
	})
	return
}

// The window end of a lookback's published scores, 0 without any, and how many
// of the providers have one at a weight of at least minWeight.
func (self *testingReliabilityGap) scores(lookbackIndex int, minWeight float64) (maxBlockNumber int64, count int) {
	ctx := self.t.Context()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT COALESCE(MAX(max_block_number), 0), COUNT(*) FILTER (WHERE $2 <= independent_reliability_weight)
			FROM client_connection_reliability_score
			WHERE lookback_index = $1 AND client_id = ANY($3)
			`,
			lookbackIndex,
			minWeight,
			self.clientIds,
		).Scan(&maxBlockNumber, &count))
	})
	return
}

// The window end of the network stage's published scores, 0 without any.
func (self *testingReliabilityGap) networkMaxBlockNumber() (maxBlockNumber int64) {
	ctx := self.t.Context()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COALESCE(MAX(max_block_number), 0) FROM network_connection_reliability_window_score WHERE network_id = $1`,
			self.networkId,
		).Scan(&maxBlockNumber))
	})
	return
}

// The first run after a gap finds two drained blocks: it holds the five
// minutes and the hour, publishes the 12 hours, leaves the network stage for
// later, and comes back when the five minutes can be judged, not half an hour
// after a network stage. A provider that was valid before the gap keeps its
// score.
func TestUpdateReliabilitiesAfterGapRefreshesClientScoresFirst(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		fixture := newTestingReliabilityGap(t, 100, 2)
		defer fixture.clientSession.Cancel()
		fixture.setDrained(fixture.lastBlockNumber, 0)
		before := fixture.run(&UpdateReliabilitiesArgs{MinTime: server.NowUtc().Add(-time.Hour)})
		before.assertNormalSchedule(t, "before the gap")
		if maxBlockNumber := fixture.networkMaxBlockNumber(); maxBlockNumber != fixture.lastBlockNumber+1 {
			t.Fatalf("the network stage before the gap ended at %d, want %d", maxBlockNumber, fixture.lastBlockNumber+1)
		}

		fixture.setDrained(fixture.maxDrainedBlockNumber, 0)
		after := fixture.run(&UpdateReliabilitiesArgs{MinTime: before.minTime(t)})
		for lookbackIndex, want := range []int64{fixture.lastBlockNumber + 1, fixture.lastBlockNumber + 1, fixture.maxDrainedBlockNumber + 1} {
			if maxBlockNumber, count := fixture.scores(lookbackIndex, 0.95); maxBlockNumber != want || count != testingReliabilityGapClientCount {
				t.Errorf("lookback %d: scores to block %d, %d of %d providers pass; want to %d and all of them", lookbackIndex, maxBlockNumber, count, testingReliabilityGapClientCount, want)
			}
		}
		if maxBlockNumber := fixture.networkMaxBlockNumber(); maxBlockNumber != fixture.lastBlockNumber+1 {
			t.Errorf("the run after the gap did the network stage (to block %d) before it could judge a client", maxBlockNumber)
		}
		if minTime := after.minTime(t); !minTime.Equal(before.minTime(t)) {
			t.Errorf("the deferred network stage would start at %s, not where it was, %s", minTime, before.minTime(t))
		}
		// two blocks after the gap are drained, and both are usable: the five
		// minutes needs two more, the last of which has drained three blocks
		// after its start
		judgeableTime := time.Unix(60*(fixture.maxDrainedBlockNumber+2+3), 0).UTC()
		earliest := server.MaxTime(judgeableTime, after.postStart.Add(2*time.Minute))
		latest := server.MaxTime(judgeableTime, after.postEnd.Add(2*time.Minute))
		if after.runAt.Before(earliest) || latest.Before(after.runAt) {
			t.Errorf("the next run is at %s, %s after this one completed, want %s", after.runAt, after.runAt.Sub(after.postEnd), earliest)
		}
	})
}

// A rollup stall leaves every score held, so the run looks again when the
// drain could be back rather than half an hour later. The scores stand and the
// network stage does not run.
func TestUpdateReliabilitiesStaleRollupLooksAgainSooner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		fixture := newTestingReliabilityGap(t, 0, 0)
		defer fixture.clientSession.Cancel()
		fixture.setDrained(fixture.lastBlockNumber, 0)
		before := fixture.run(&UpdateReliabilitiesArgs{MinTime: server.NowUtc().Add(-time.Hour)})
		fixture.setDrained(fixture.lastBlockNumber, 11*time.Minute)
		stale := fixture.run(&UpdateReliabilitiesArgs{MinTime: before.minTime(t)})
		if minTime := stale.minTime(t); !minTime.Equal(before.minTime(t)) {
			t.Errorf("a stale run moved the network range to %s from %s", minTime, before.minTime(t))
		}
		if wait := stale.runAt.Sub(stale.postEnd); wait < 8*time.Minute || 11*time.Minute < wait {
			t.Errorf("after a stale rollup the next run is in %s, want about 10 minutes", wait)
		}
	})
}

// A run with full coverage keeps the contract: every stage, in order, and the
// next run half an hour after it completes, with the same args as ever. A
// deploy dip, drained and excused, is full coverage.
func TestUpdateReliabilitiesFullCoverageKeepsItsSchedule(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, dipBlockCount := range []int64{0, 2} {
			fixture := newTestingReliabilityGap(t, 0, 0)
			defer fixture.clientSession.Cancel()
			maxDrainedBlockNumber := fixture.lastBlockNumber
			if 0 < dipBlockCount {
				// half the fleet, fifteen blocks ago
				ctx := t.Context()
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(
						ctx,
						`UPDATE client_reliability SET valid = false WHERE client_id = ANY($1) AND $2 <= block_number AND block_number < $3`,
						fixture.clientIds[testingReliabilityGapClientCount/2:],
						maxDrainedBlockNumber-15,
						maxDrainedBlockNumber-15+dipBlockCount,
					))
					server.RaisePgResult(tx.Exec(
						ctx,
						`UPDATE client_reliability_block SET valid_client_count = $1 WHERE $2 <= block_number AND block_number < $3`,
						testingReliabilityGapClientCount/2,
						maxDrainedBlockNumber-15,
						maxDrainedBlockNumber-15+dipBlockCount,
					))
				})
			}
			fixture.setDrained(maxDrainedBlockNumber, 0)
			start := server.NowUtc()
			successor := fixture.run(&UpdateReliabilitiesArgs{MinTime: start.Add(-time.Hour)})
			successor.assertNormalSchedule(t, "full coverage")
			for lookbackIndex := range model.ClientLookbacks {
				if maxBlockNumber, count := fixture.scores(lookbackIndex, 1); maxBlockNumber != maxDrainedBlockNumber+1 || count != testingReliabilityGapClientCount {
					t.Errorf("dip of %d, lookback %d: scores to block %d, %d of %d at full weight", dipBlockCount, lookbackIndex, maxBlockNumber, count, testingReliabilityGapClientCount)
				}
			}
			if maxBlockNumber := fixture.networkMaxBlockNumber(); maxBlockNumber != maxDrainedBlockNumber+1 {
				t.Errorf("dip of %d: the network stage ended at %d, want %d", dipBlockCount, maxBlockNumber, maxDrainedBlockNumber+1)
			}
			var args map[string]json.RawMessage
			if err := json.Unmarshal([]byte(successor.argsJson), &args); err != nil || len(args) != 1 {
				t.Errorf("dip of %d: the successor's args %s, want min_time alone", dipBlockCount, successor.argsJson)
			}
			if minTime := successor.minTime(t); minTime.Before(start) {
				t.Errorf("dip of %d: the network stage ran, and the next one starts at %s, before the run", dipBlockCount, minTime)
			}
			// the next fixture of the loop has its own blocks
			ctx := t.Context()
			server.Tx(ctx, func(tx server.PgTx) {
				for _, table := range []string{"client_reliability", "client_reliability_block", "client_reliability_sync", "client_reliability_running", "client_reliability_running_window"} {
					server.RaisePgResult(tx.Exec(ctx, `DELETE FROM `+table))
				}
			})
		}
	})
}
