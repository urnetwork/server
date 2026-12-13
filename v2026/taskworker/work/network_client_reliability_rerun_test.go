// When UpdateReliabilities runs again, and how long client scores refresh before
// its network stage: the schedule on its own, and the bound and the range the
// stage keeps through the task.
package work

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/task"
)

// The next run is RunInterval after completion, or as soon before that as held
// scores can be judged, never sooner than MinRerunDelay.
func TestUpdateReliabilitiesNextRunTime(t *testing.T) {
	settings := DefaultUpdateReliabilitiesSettings()
	if settings.RunInterval != 30*time.Minute || settings.MinRerunDelay != 2*time.Minute || settings.MaxDisruptTime != 3*time.Hour || settings.MaxTime != 2*time.Hour {
		t.Fatalf("settings %+v", settings)
	}
	completeTime := time.Unix(1_796_262_000, 0).UTC()
	for _, c := range []struct {
		name       string
		judgeable  time.Duration
		hasNone    bool
		wantAfter  time.Duration
		wantReason string
	}{
		{name: "nothing held", hasNone: true, wantAfter: 30 * time.Minute},
		{name: "judged in ten minutes", judgeable: 10 * time.Minute, wantAfter: 10 * time.Minute},
		{name: "judged in two minutes", judgeable: 2 * time.Minute, wantAfter: 2 * time.Minute},
		{name: "judged in a minute", judgeable: time.Minute, wantAfter: 2 * time.Minute},
		{name: "could have been judged", judgeable: -time.Hour, wantAfter: 2 * time.Minute},
		{name: "judged in 29 minutes", judgeable: 29 * time.Minute, wantAfter: 29 * time.Minute},
		{name: "judged in 41 minutes", judgeable: 41 * time.Minute, wantAfter: 30 * time.Minute},
	} {
		result := &UpdateReliabilitiesResult{MaxTime: completeTime}
		if !c.hasNone {
			result.JudgeableTime = completeTime.Add(c.judgeable)
		}
		if got := settings.nextRunTime(completeTime, result).Sub(completeTime); got != c.wantAfter {
			t.Errorf("%s: the next run is %s after completion, want %s", c.name, got, c.wantAfter)
		}
	}
}

// A run that defers nothing stores the args and result the task always had, so
// a worker of either build reads the other's.
func TestUpdateReliabilitiesArgsKeepTheirForm(t *testing.T) {
	minTime := time.Unix(1_796_262_000, 0).UTC()
	for _, c := range []struct {
		value any
		want  string
	}{
		{value: &UpdateReliabilitiesArgs{MinTime: minTime}, want: `{"min_time":"2026-12-03T01:40:00Z"}`},
		{value: &UpdateReliabilitiesResult{MaxTime: minTime}, want: `{"max_time":"2026-12-03T01:40:00Z"}`},
	} {
		encoded, err := json.Marshal(c.value)
		if err != nil || string(encoded) != c.want {
			t.Errorf("%s, %v, want %s", encoded, err, c.want)
		}
	}
	var args UpdateReliabilitiesArgs
	if err := json.Unmarshal([]byte(`{"min_time":"2026-12-03T01:40:00Z"}`), &args); err != nil || !args.MinTime.Equal(minTime) || !args.DisruptTime.IsZero() {
		t.Errorf("args of the earlier build read as %+v, %v", args, err)
	}
}

// A hour judged across a gap publishes, and still puts off the network stage:
// its scores come from fewer blocks than they will, so the next run, half an
// hour after this short one, refreshes them before the stage.
func TestUpdateReliabilitiesJudgedAcrossGapDefersTheNetworkStage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		fixture := newTestingReliabilityGap(t, 12, 30)
		defer fixture.clientSession.Cancel()
		fixture.setDrained(fixture.maxDrainedBlockNumber, 0)
		deferralsBefore := testutil.ToFloat64(updateReliabilitiesNetworkDeferralsCounter)
		start := server.NowUtc()
		minTime := start.Add(-time.Hour)
		successor := fixture.run(&UpdateReliabilitiesArgs{MinTime: minTime})
		successor.assertNormalSchedule(t, "judged across a gap")
		for lookbackIndex := range model.ClientLookbacks {
			if maxBlockNumber, count := fixture.scores(lookbackIndex, 1); maxBlockNumber != fixture.maxDrainedBlockNumber+1 || count != testingReliabilityGapClientCount {
				t.Errorf("lookback %d: scores to block %d, %d of %d at full weight", lookbackIndex, maxBlockNumber, count, testingReliabilityGapClientCount)
			}
		}
		if maxBlockNumber := fixture.networkMaxBlockNumber(); maxBlockNumber != 0 {
			t.Errorf("the network stage ran, to block %d", maxBlockNumber)
		}
		var args UpdateReliabilitiesArgs
		server.Raise(json.Unmarshal([]byte(successor.argsJson), &args))
		if !args.MinTime.Equal(minTime) || args.DisruptTime.Before(start) || successor.postEnd.Before(args.DisruptTime) {
			t.Errorf("the successor's args %s", successor.argsJson)
		}
		if deferrals := testutil.ToFloat64(updateReliabilitiesNetworkDeferralsCounter) - deferralsBefore; deferrals != 1 {
			t.Errorf("%g deferrals counted, want 1", deferrals)
		}
	})
}

// Client scores refresh first at most MaxDisruptTime from the first run in a
// row that found them disrupted. Then the runs keep their usual stages and
// schedule, with scores still held, and the chain remembers the first run until
// a settled one, so the bound is of the whole disruption.
func TestUpdateReliabilitiesRefreshFirstIsBounded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		fixture := newTestingReliabilityGap(t, 100, 2)
		defer fixture.clientSession.Cancel()
		fixture.setDrained(fixture.maxDrainedBlockNumber, 0)
		settings := DefaultUpdateReliabilitiesSettings()
		minTime := server.NowUtc().Add(-5 * time.Hour)
		successorArgs := func(successor testingReliabilitySuccessor) (args UpdateReliabilitiesArgs) {
			server.Raise(json.Unmarshal([]byte(successor.argsJson), &args))
			return
		}

		// within it, from the same first run
		disruptTime := server.NowUtc().Add(-settings.MaxDisruptTime + 5*time.Minute)
		successor := fixture.run(&UpdateReliabilitiesArgs{MinTime: minTime, DisruptTime: disruptTime})
		args := successorArgs(successor)
		if !args.MinTime.Equal(minTime) || !args.DisruptTime.Equal(disruptTime) || fixture.networkMaxBlockNumber() != 0 {
			t.Errorf("within the bound: args %s, network stage to block %d", successor.argsJson, fixture.networkMaxBlockNumber())
		}
		if wait := successor.runAt.Sub(successor.postEnd); 10*time.Minute < wait {
			t.Errorf("within the bound the next run is in %s", wait)
		}

		// past it, a run of the same disruption
		disruptTime = server.NowUtc().Add(-settings.MaxDisruptTime)
		start := server.NowUtc()
		successor = fixture.run(&UpdateReliabilitiesArgs{MinTime: minTime, DisruptTime: disruptTime})
		successor.assertNormalSchedule(t, "past the bound")
		args = successorArgs(successor)
		if args.MinTime.Before(start) || !args.DisruptTime.Equal(disruptTime) {
			t.Errorf("past the bound: args %s", successor.argsJson)
		}
		if maxBlockNumber := fixture.networkMaxBlockNumber(); maxBlockNumber != fixture.maxDrainedBlockNumber+1 {
			t.Errorf("past the bound the network stage ended at %d, want %d", maxBlockNumber, fixture.maxDrainedBlockNumber+1)
		}
		if maxBlockNumber, _ := fixture.scores(1, 0); maxBlockNumber != 0 {
			t.Errorf("past the bound the hour was judged, to block %d", maxBlockNumber)
		}

		// a stale rollup is part of the disruption, within the bound and past it
		fixture.setDrained(fixture.maxDrainedBlockNumber, 11*time.Minute)
		for _, c := range []struct {
			disruptTime time.Time
			minWait     time.Duration
			maxWait     time.Duration
		}{
			{disruptTime: server.NowUtc().Add(-settings.MaxDisruptTime + 5*time.Minute), minWait: 8 * time.Minute, maxWait: 11 * time.Minute},
			{disruptTime: server.NowUtc().Add(-settings.MaxDisruptTime), minWait: 29 * time.Minute, maxWait: 31 * time.Minute},
		} {
			successor = fixture.run(&UpdateReliabilitiesArgs{MinTime: minTime, DisruptTime: c.disruptTime})
			args = successorArgs(successor)
			if wait := successor.runAt.Sub(successor.postEnd); wait < c.minWait || c.maxWait < wait {
				t.Errorf("a stale rollup disrupted since %s: the next run is in %s", c.disruptTime, wait)
			}
			if !args.MinTime.Equal(minTime) || !args.DisruptTime.Equal(c.disruptTime) {
				t.Errorf("a stale rollup disrupted since %s: args %s", c.disruptTime, successor.argsJson)
			}
		}
	})
}

// The stage that runs after it was put off covers the range from where it
// left off, the buckets of the deferred runs included.
func TestUpdateReliabilitiesDeferredNetworkStageKeepsItsRange(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		fixture := newTestingReliabilityGap(t, 100, 2)
		defer fixture.clientSession.Cancel()
		fixture.setDrained(fixture.maxDrainedBlockNumber, 0)
		// the last network stage was four hours ago, before the gap
		minTime := server.NowUtc().Add(-4 * time.Hour)
		deferred := fixture.run(&UpdateReliabilitiesArgs{MinTime: minTime})
		var args UpdateReliabilitiesArgs
		server.Raise(json.Unmarshal([]byte(deferred.argsJson), &args))
		if !args.MinTime.Equal(minTime) || args.DisruptTime.IsZero() {
			t.Fatalf("the successor's args %s", deferred.argsJson)
		}
		// the gap leaves the hour: its blocks drain after all
		fixture.drain(fixture.lastBlockNumber+1, 100, testingReliabilityGapClientCount)
		settled := fixture.run(&args)
		settled.assertNormalSchedule(t, "settled")
		var settledArgs UpdateReliabilitiesArgs
		server.Raise(json.Unmarshal([]byte(settled.argsJson), &settledArgs))
		if !settledArgs.DisruptTime.IsZero() || settledArgs.MinTime.Before(deferred.postEnd) {
			t.Errorf("the settled run's successor has args %s", settled.argsJson)
		}
		ctx := t.Context()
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
			t.Errorf("the stage's buckets start at %d, want %d", minBucketNumber, want)
		}
		if want := fixture.maxDrainedBlockNumber / blockCountPerBucket; maxBucketNumber != want {
			t.Errorf("the stage's buckets end at %d, want %d", maxBucketNumber, want)
		}
	})
}

// The successor holds the chain's run-once key, and a worker start, which
// schedules the chain again for half an hour later, neither moves an early
// successor back nor changes what it carries.
func TestUpdateReliabilitiesEarlyRunSurvivesWorkerStart(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newTestingReliabilityGap(t, 100, 2)
		defer fixture.clientSession.Cancel()
		fixture.setDrained(fixture.maxDrainedBlockNumber, 0)
		successor := fixture.run(&UpdateReliabilitiesArgs{MinTime: server.NowUtc().Add(-time.Hour)})
		server.Tx(ctx, func(tx server.PgTx) {
			ScheduleUpdateReliabilities(fixture.clientSession, tx, server.NowUtc().Add(-time.Hour))
		})
		var count int
		var argsJson string
		var runAt time.Time
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT COUNT(*), MIN(args_json), MIN(run_at) FROM pending_task WHERE run_once_key = $1`,
				task.RunOnce("update_reliabilities").String(),
			).Scan(&count, &argsJson, &runAt))
		})
		if count != 1 || argsJson != successor.argsJson || !runAt.Equal(successor.runAt) {
			t.Errorf("after a worker start: %d queued, at %s with %s; the early one was at %s with %s", count, runAt, argsJson, successor.runAt, successor.argsJson)
		}
	})
}

// The chain of 2026-12-03 as it would run now: the measured return of the fleet
// after a gap of 100 blocks, in percent of it, and the runs from 01:18:08Z, each
// with the location pass and the client scores that day's took. The first run
// holds the five minutes and the hour, the second publishes the five minutes
// seven minutes later, the third judges the hour on the 40 blocks from 01:20Z
// on, and the fourth, settled, does the network stage. The pool never falls.
func TestUpdateReliabilitiesChainAfterGap(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const gapBlockCount = int64(100)
		const clientCount = 100
		const locationPassTime = 150 * time.Second
		const clientScoresTime = 90 * time.Second
		// the first block after the gap, 01:17Z
		returnBlockNumber := server.NowUtc().Unix()/60 - 4*60
		validCounts := []int{1, 84, 94}
		for len(validCounts) < 100 {
			validCounts = append(validCounts, 98)
		}
		fixture := newTestingReliabilityFleet(t, clientCount, returnBlockNumber-gapBlockCount-1)
		defer fixture.clientSession.Cancel()
		fixture.setDrained(fixture.lastBlockNumber, 0)
		model.UpdateClientReliabilityScoresCheckpointed(ctx, time.Unix(60*(fixture.lastBlockNumber+2), 0))
		poolCount := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`
					SELECT COUNT(*) FROM unnest($1::uuid[]) AS t(client_id)
					WHERE NOT EXISTS (
						SELECT 1 FROM client_connection_reliability_score score
						WHERE
							score.client_id = t.client_id AND
							score.independent_reliability_weight < CASE lookback_index WHEN 1 THEN 0.95 WHEN 2 THEN 0.7 ELSE 0 END
					)
					`,
					fixture.clientIds,
				).Scan(&count))
			})
			return
		}
		if count := poolCount(); count != clientCount {
			t.Fatalf("before the gap %d of %d providers pass", count, clientCount)
		}

		settings := DefaultUpdateReliabilitiesSettings()
		firstRunTime := time.Unix(60*returnBlockNumber, 0).UTC().Add(68 * time.Second)
		runTime := firstRunTime
		nextBlockIndex := int64(0)
		for runIndex, want := range []struct {
			start     time.Duration
			disrupted bool
			// the lookbacks whose scores end at the newest drained block
			published [3]bool
			poolCount int
		}{
			{start: 0, disrupted: true, published: [3]bool{false, false, true}, poolCount: 100},
			{start: 6*time.Minute + 52*time.Second, disrupted: true, published: [3]bool{true, false, true}, poolCount: 100},
			{start: 40*time.Minute + 52*time.Second, disrupted: true, published: [3]bool{true, true, true}, poolCount: 98},
			{start: 74*time.Minute + 52*time.Second, disrupted: false, published: [3]bool{true, true, true}, poolCount: 98},
		} {
			if start := runTime.Sub(firstRunTime); start != want.start {
				t.Fatalf("run %d starts after %s, want %s", runIndex+1, start, want.start)
			}
			// the rollup drains every minute, what is two blocks old
			scoreTime := runTime.Add(locationPassTime)
			maxDrainedBlockNumber := scoreTime.Unix()/60 - 2
			for ; returnBlockNumber+nextBlockIndex <= maxDrainedBlockNumber; nextBlockIndex += 1 {
				fixture.drain(returnBlockNumber+nextBlockIndex, 1, validCounts[nextBlockIndex])
			}
			fixture.setDrained(maxDrainedBlockNumber, 0)
			pass := model.UpdateClientReliabilityScoresCheckpointed(ctx, runTime)
			if pass.Disrupted() != want.disrupted {
				t.Errorf("run %d: disrupted %t", runIndex+1, pass.Disrupted())
			}
			maxBlockNumber := min(maxDrainedBlockNumber, runTime.Unix()/60) + 1
			for lookbackIndex, published := range want.published {
				if scoreMaxBlockNumber, _ := fixture.scores(lookbackIndex, 0); (scoreMaxBlockNumber == maxBlockNumber) != published {
					t.Errorf("run %d, lookback %d: scores end at %d, the window at %d, want published %t", runIndex+1, lookbackIndex, scoreMaxBlockNumber, maxBlockNumber, published)
				}
			}
			if count := poolCount(); count != want.poolCount {
				t.Errorf("run %d: %d of %d providers pass, want %d", runIndex+1, count, clientCount, want.poolCount)
			}
			runTime = settings.nextRunTime(scoreTime.Add(clientScoresTime), &UpdateReliabilitiesResult{JudgeableTime: pass.JudgeableTime()})
		}
	})
}
