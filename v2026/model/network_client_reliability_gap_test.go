// Reliability scores across a gap in the drain, through the score pass and the
// admission predicate: the measured return of the fleet after a gap of 100
// blocks, a provider's own reconnect blocks, a real collapse, a fresh
// environment, a rollup stall and a deploy dip. These tests use only functions
// that predate the hold and the return excusal, so they run unchanged against
// the passes before them.
package model

import (
	"context"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// One provider's report in one block.
type testingFleetReport int

const (
	testingFleetAbsent testingFleetReport = iota
	// reported, without meeting the validity rule: a reconnect block with no
	// established sync
	testingFleetInvalid
	testingFleetValid
)

// A fleet of connected providers with their block history, as the drain and
// the location pass leave them.
type testingReliabilityFleet struct {
	ctx       context.Context
	networkId server.Id
	clientIds []server.Id
}

func newTestingReliabilityFleet(ctx context.Context, clientCount int) *testingReliabilityFleet {
	fleet := &testingReliabilityFleet{ctx: ctx, networkId: server.NewId()}
	for range clientCount {
		fleet.clientIds = append(fleet.clientIds, server.NewId())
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
			fleet.clientIds,
			fleet.networkId,
			server.NewId(),
		))
	})
	return fleet
}

// Drains blockCount blocks from firstBlockNumber: each client's rows, the
// block health they give, and the coverage.
func (self *testingReliabilityFleet) drain(firstBlockNumber int64, blockCount int64, report func(blockIndex int64, clientIndex int) testingFleetReport) {
	blockNumbers := []int64{}
	clientIds := []server.Id{}
	valids := []bool{}
	for blockIndex := int64(0); blockIndex < blockCount; blockIndex += 1 {
		for clientIndex, clientId := range self.clientIds {
			switch report(blockIndex, clientIndex) {
			case testingFleetValid:
				blockNumbers, clientIds, valids = append(blockNumbers, firstBlockNumber+blockIndex), append(clientIds, clientId), append(valids, true)
			case testingFleetInvalid:
				blockNumbers, clientIds, valids = append(blockNumbers, firstBlockNumber+blockIndex), append(clientIds, clientId), append(valids, false)
			}
		}
	}
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`
			INSERT INTO client_reliability (
				block_number, client_address_hash, network_id, client_id,
				connection_established_count, provide_enabled_count, receive_message_count, valid
			)
			SELECT
				block_number, decode(md5(client_id::text)||md5(client_id::text), 'hex'), $4, client_id,
				1, 1, CASE WHEN valid THEN 1 ELSE 0 END, valid
			FROM unnest($1::bigint[], $2::uuid[], $3::bool[]) AS t(block_number, client_id, valid)
			`,
			blockNumbers,
			clientIds,
			valids,
			self.networkId,
		))
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`
			INSERT INTO client_reliability_block (block_number, client_count, valid_client_count)
			SELECT block_number, COUNT(client_id), COUNT(client_id) FILTER (WHERE valid)
			FROM generate_series($1::bigint, $2::bigint - 1) AS gs(block_number)
			LEFT JOIN client_reliability USING (block_number)
			GROUP BY block_number
			`,
			firstBlockNumber,
			firstBlockNumber+blockCount,
		))
		// extends the range that ends at the block before, as the drain does
		tag := server.RaisePgResult(tx.Exec(
			self.ctx,
			`UPDATE client_reliability_sync SET max_block_number = $2 WHERE max_block_number = $1 - 1`,
			firstBlockNumber,
			firstBlockNumber+blockCount-1,
		))
		if tag.RowsAffected() == 0 {
			server.RaisePgResult(tx.Exec(
				self.ctx,
				`INSERT INTO client_reliability_sync (min_block_number, max_block_number) VALUES ($1, $2)`,
				firstBlockNumber,
				firstBlockNumber+blockCount-1,
			))
		}
	})
}

// Every client valid in every block.
func testingFleetAllValid(int64, int) testingFleetReport {
	return testingFleetValid
}

// Runs the score pass that finds maxDrainedBlockNumber the newest drained
// block, and returns the providers that pass the reliability floors.
func (self *testingReliabilityFleet) pass(maxDrainedBlockNumber int64) (poolCount int) {
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`
			INSERT INTO client_reliability_rollup (singleton_id, max_drained_block, update_time)
			VALUES (1, $1, $2)
			ON CONFLICT (singleton_id) DO UPDATE
			SET max_drained_block = EXCLUDED.max_drained_block, update_time = EXCLUDED.update_time
			`,
			maxDrainedBlockNumber,
			server.NowUtc(),
		))
	})
	// a drained block is two blocks old or more
	UpdateClientReliabilityScores(self.ctx, reliabilityBlockTime(maxDrainedBlockNumber+2), false)
	return self.poolCount()
}

func (self *testingReliabilityFleet) poolCount() int {
	poolCount := 0
	for _, eligible := range self.eligible() {
		if eligible {
			poolCount += 1
		}
	}
	return poolCount
}

// Whether each provider passes the reliability floors, by client index.
func (self *testingReliabilityFleet) eligible() []bool {
	eligible := make([]bool, len(self.clientIds))
	server.Db(self.ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			self.ctx,
			`
			SELECT t.n - 1
			FROM unnest($1::uuid[]) WITH ORDINALITY AS t(client_id, n)
			INNER JOIN network_client_location_reliability location ON
				location.client_id = t.client_id AND location.connected AND location.valid
			WHERE `+providerReliabilityEligibilitySql("t.client_id"),
			self.clientIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientIndex int
				server.Raise(result.Scan(&clientIndex))
				eligible[clientIndex] = true
			}
		})
	})
	return eligible
}

// A published score row.
type testingFleetScore struct {
	independentScore  float64
	independentWeight float64
	score             float64
	weight            float64
	minBlockNumber    int64
	maxBlockNumber    int64
}

// The lookback's published rows by client index; a client without one is
// absent.
func (self *testingReliabilityFleet) scores(lookbackIndex int) map[int]testingFleetScore {
	scores := map[int]testingFleetScore{}
	server.Db(self.ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			self.ctx,
			`
			SELECT
				t.n - 1,
				independent_reliability_score, independent_reliability_weight, reliability_score, reliability_weight,
				min_block_number, max_block_number
			FROM client_connection_reliability_score score
			INNER JOIN unnest($1::uuid[]) WITH ORDINALITY AS t(client_id, n) ON t.client_id = score.client_id
			WHERE lookback_index = $2
			`,
			self.clientIds,
			lookbackIndex,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientIndex int
				var score testingFleetScore
				server.Raise(result.Scan(
					&clientIndex,
					&score.independentScore,
					&score.independentWeight,
					&score.score,
					&score.weight,
					&score.minBlockNumber,
					&score.maxBlockNumber,
				))
				scores[clientIndex] = score
			}
		})
	})
	return scores
}

// The excused blocks of [minBlockNumber, maxBlockNumber), relative to
// originBlockNumber.
func testingExcusedBlocks(ctx context.Context, originBlockNumber int64, minBlockNumber int64, maxBlockNumber int64) (blockIndexes []int64) {
	server.Db(ctx, func(conn server.PgConn) {
		for _, blockNumber := range reliabilityDegradedBlocks(ctx, conn, minBlockNumber, maxBlockNumber) {
			blockIndexes = append(blockIndexes, blockNumber-originBlockNumber)
		}
	})
	return
}

// The fleet's return after the gap of 2026-12-03, measured, in thousands of
// clients: how many reported and how many of them were valid, block by block
// from 01:17Z to 02:19Z. The gap before it was 100 blocks of a fleet of 100.
var testingGapReturn = func() (blocks [][2]int) {
	for _, run := range []struct {
		blockCount int
		total      int
		valid      int
	}{
		{1, 1, 1}, {1, 86, 84}, {1, 99, 94}, {1, 98, 98}, {3, 99, 98},
		{22, 99, 99}, {16, 100, 99}, {6, 100, 100}, {1, 100, 99}, {1, 100, 100},
		{2, 100, 99}, {8, 99, 99},
	} {
		for range run.blockCount {
			blocks = append(blocks, [2]int{run.total, run.valid})
		}
	}
	return
}()

const testingGapBlockCount = int64(100)
const testingGapFleetCount = 100

// Providers return in order: the first total report, the first valid of them
// valid.
func testingGapReport(blockIndex int64, clientIndex int) testingFleetReport {
	block := testingGapReturn[blockIndex]
	switch {
	case clientIndex < block[1]:
		return testingFleetValid
	case clientIndex < block[0]:
		return testingFleetInvalid
	default:
		return testingFleetAbsent
	}
}

// A fleet with 13 hours of perfect history, scored, and then the gap.
// gapEndBlockNumber is the first block after it.
func newTestingGapFleet(ctx context.Context, t testing.TB) (fleet *testingReliabilityFleet, gapEndBlockNumber int64) {
	t.Helper()
	fleet = newTestingReliabilityFleet(ctx, testingGapFleetCount)
	const historyBlockCount = int64(13 * 60)
	gapEndBlockNumber = reliabilityBlockNumber(server.NowUtc()) - 4*60
	gapStartBlockNumber := gapEndBlockNumber - testingGapBlockCount
	fleet.drain(gapStartBlockNumber-historyBlockCount, historyBlockCount, testingFleetAllValid)
	if poolCount := fleet.pass(gapStartBlockNumber - 1); poolCount != testingGapFleetCount {
		t.Fatalf("before the gap %d of %d providers pass", poolCount, testingGapFleetCount)
	}
	return
}

// The replay of 2026-12-03. The first pass after the gap found two drained
// blocks, 01:17 and 01:18: most providers were valid in one of the two, 0.5 of
// a floor of 0.95, and the pool fell from 84,204 to 2,596 with the fleet
// connected. No pass of the replay may take a provider that was back within
// the return, and stayed, out of the pool.
func TestClientReliabilityGapReplayKeepsThePool(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fleet, gapEndBlockNumber := newTestingGapFleet(ctx, t)
		before := map[int]map[int]testingFleetScore{}
		for lookbackIndex := range ClientLookbacks {
			before[lookbackIndex] = fleet.scores(lookbackIndex)
			if len(before[lookbackIndex]) != testingGapFleetCount {
				t.Fatalf("lookback %d: %d providers scored before the gap", lookbackIndex, len(before[lookbackIndex]))
			}
		}
		drainedBlockCount := int64(0)
		drainTo := func(maxDrainedBlockIndex int64) {
			fleet.drain(gapEndBlockNumber+drainedBlockCount, maxDrainedBlockIndex+1-drainedBlockCount, func(blockIndex int64, clientIndex int) testingFleetReport {
				return testingGapReport(drainedBlockCount+blockIndex, clientIndex)
			})
			drainedBlockCount = maxDrainedBlockIndex + 1
		}

		// 01:21Z: two drained blocks, as on the day
		drainTo(1)
		poolCount := fleet.pass(gapEndBlockNumber + 1)
		t.Logf("01:21Z pass, two blocks drained: %d of %d providers in the pool", poolCount, testingGapFleetCount)
		if poolCount != testingGapFleetCount {
			t.Errorf("the pass over two blocks after the gap left %d of %d providers in the pool", poolCount, testingGapFleetCount)
		}
		// nothing was judged on them: the five minutes and the hour keep their
		// scores, window and all, and the 12 hours publish
		for _, lookbackIndex := range []int{0, 1} {
			if scores := fleet.scores(lookbackIndex); fmt.Sprint(scores) != fmt.Sprint(before[lookbackIndex]) {
				t.Errorf("lookback %d: scores judged on two blocks", lookbackIndex)
			}
		}
		for clientIndex, score := range fleet.scores(2) {
			if score.maxBlockNumber != gapEndBlockNumber+2 || score.independentWeight < 0.99 || 1+1e-9 < score.independentWeight {
				t.Errorf("provider %d: 12 hour score %+v", clientIndex, score)
				break
			}
		}

		// every later pass, one a block, until 02:20Z
		minPoolCount := poolCount
		for maxDrainedBlockIndex := int64(2); maxDrainedBlockIndex < int64(len(testingGapReturn)); maxDrainedBlockIndex += 1 {
			drainTo(maxDrainedBlockIndex)
			poolCount := fleet.pass(gapEndBlockNumber + maxDrainedBlockIndex)
			minPoolCount = min(minPoolCount, poolCount)
			// 98 were back within four blocks of the return
			if poolCount < 98 {
				t.Errorf("the pass after block %d of the return left %d of %d providers in the pool", maxDrainedBlockIndex, poolCount, testingGapFleetCount)
			}
		}
		t.Logf("01:21Z to 02:20Z, a pass a block: at least %d of %d providers in the pool", minPoolCount, testingGapFleetCount)

		// the hour is judged by then, on blocks after the gap alone, and the two
		// that were never back with the fleet are out
		hourScores := fleet.scores(1)
		for clientIndex := range testingGapFleetCount {
			score, ok := hourScores[clientIndex]
			if !ok || score.maxBlockNumber != gapEndBlockNumber+int64(len(testingGapReturn)) {
				t.Fatalf("provider %d: hour score %+v, %t", clientIndex, score, ok)
			}
			if passes := 0.95 <= score.independentWeight; passes != (clientIndex < 98) {
				t.Errorf("provider %d: hour weight %g", clientIndex, score.independentWeight)
			}
		}
	})
}

// The same two blocks through the score export and a provider search: the
// providers that were searchable before the gap still are after it, by the
// stages the taskworker runs.
func TestFindProvidersKeepsItsPoolAfterReliabilityGap(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Gap City", "Gap Region", "Gap Country", "zz")
		providers := []*egressTestProvider{}
		for range 4 {
			provider := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
			egressTestHealth(ctx, provider.clientId, server.NowUtc(), 10, 0)
			providers = append(providers, provider)
		}
		search := func() []server.Id {
			egressTestPasses(ctx, t)
			return egressTestIds(egressTestFind(ctx, t, egressTestLocationSpec(city), RankModeQuality, len(providers), false, server.NewId()))
		}
		// the searched providers are the last of the fleet, back in its second block
		fleet := newTestingReliabilityFleet(ctx, testingGapFleetCount-len(providers))
		for _, provider := range providers {
			fleet.clientIds = append(fleet.clientIds, provider.clientId)
		}
		gapEndBlockNumber := reliabilityBlockNumber(server.NowUtc()) - 60
		gapStartBlockNumber := gapEndBlockNumber - testingGapBlockCount
		now := server.NowUtc()
		UpdateClientLocationReliabilities(ctx, now.Add(-time.Hour), now)
		fleet.drain(gapStartBlockNumber-13*60, 13*60, testingFleetAllValid)
		fleet.pass(gapStartBlockNumber - 1)
		if found := search(); len(found) != len(providers) {
			t.Fatalf("before the gap a search finds %d of %d providers", len(found), len(providers))
		}
		fleet.drain(gapEndBlockNumber, 2, func(blockIndex int64, clientIndex int) testingFleetReport {
			if testingGapFleetCount-len(providers) <= clientIndex {
				if blockIndex == 0 {
					return testingFleetAbsent
				}
				return testingFleetValid
			}
			return testingGapReport(blockIndex, clientIndex)
		})
		fleet.pass(gapEndBlockNumber + 1)
		if found := search(); len(found) != len(providers) {
			t.Errorf("after the gap a search finds %d of %d providers", len(found), len(providers))
		}
	})
}

// Each provider's own reconnect block. They return over seven blocks, 92 of 100
// in the first three; odd ones without an established sync in their reconnect
// block, which is invalid then. A pass a block: whoever has at most two bad
// blocks since the fleet was back is never out, because the return is excused
// and no lookback is judged on fewer blocks than two bad ones pass.
func TestClientReliabilityReconnectBlockAfterGapNeverFails(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fleet, gapEndBlockNumber := newTestingGapFleet(ctx, t)
		// the fleet is back at block 3: 8 of 100 come in blocks 3 to 6
		const recoveredBlockIndex = int64(3)
		returnBlockIndex := func(clientIndex int) int64 {
			if clientIndex < 92 {
				return int64(clientIndex) * recoveredBlockIndex / 92
			}
			return recoveredBlockIndex + int64(clientIndex-92)/2
		}
		report := func(blockIndex int64, clientIndex int) testingFleetReport {
			switch returned := returnBlockIndex(clientIndex); {
			case blockIndex < returned:
				return testingFleetAbsent
			case blockIndex == returned && clientIndex%2 == 1:
				return testingFleetInvalid
			default:
				return testingFleetValid
			}
		}
		// the counted blocks a provider misses: those after the return closed,
		// at the first block with 95 of 100 valid
		closedBlockIndex := int64(0)
		for validCount := 0; validCount < 95; {
			validCount = 0
			for clientIndex := range testingGapFleetCount {
				if report(closedBlockIndex, clientIndex) == testingFleetValid {
					validCount += 1
				}
			}
			if validCount < 95 {
				closedBlockIndex += 1
			}
		}
		badBlockCount := func(clientIndex int) (count int) {
			for blockIndex := closedBlockIndex; blockIndex < 61; blockIndex += 1 {
				if report(blockIndex, clientIndex) != testingFleetValid {
					count += 1
				}
			}
			return
		}
		outOnce := map[int]bool{}
		for blockIndex := int64(0); blockIndex < 61; blockIndex += 1 {
			fleet.drain(gapEndBlockNumber+blockIndex, 1, func(_ int64, clientIndex int) testingFleetReport {
				return report(blockIndex, clientIndex)
			})
			fleet.pass(gapEndBlockNumber + blockIndex)
			for clientIndex, eligible := range fleet.eligible() {
				if !eligible && badBlockCount(clientIndex) <= 2 && !outOnce[clientIndex] {
					outOnce[clientIndex] = true
					t.Errorf("provider %d, back in block %d of the return with %d bad blocks since the fleet was back, left the pool at block %d: hour score %+v",
						clientIndex, returnBlockIndex(clientIndex), badBlockCount(clientIndex), blockIndex, fleet.scores(1)[clientIndex])
				}
			}
			if 10 < len(outOnce) {
				t.Fatal("and others")
			}
		}
		// the oracle distinguishes: some provider missed one, two and more
		missed := map[int]int{}
		for clientIndex := range testingGapFleetCount {
			missed[badBlockCount(clientIndex)] += 1
		}
		for _, count := range []int{0, 1, 2} {
			if missed[count] == 0 {
				t.Fatalf("no provider misses %d blocks: %v", count, missed)
			}
		}
	})
}

// The block health of the replay alone: the return's blocks are excused, from
// the first block after the gap to the last below 95% of the fleet before it,
// though fewer than ten blocks precede them.
func TestClientReliabilityReturnAfterGapIsExcused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const gapEndBlockNumber = int64(30_000_000)
		insert := func(firstBlockNumber int64, validCounts ...int64) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
					INSERT INTO client_reliability_block (block_number, client_count, valid_client_count)
					SELECT $1 + n - 1, valid_count, valid_count
					FROM unnest($2::bigint[]) WITH ORDINALITY AS t(valid_count, n)
					`,
					firstBlockNumber,
					validCounts,
				))
			})
		}
		clear := func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM client_reliability_block`))
			})
		}
		flat := func(blockCount int, validCount int64) []int64 {
			return slices.Repeat([]int64{validCount}, blockCount)
		}
		measured := []int64{1_064, 84_427, 94_065, 97_579, 98_066, 98_269, 98_366, 98_508, 98_594, 98_659, 98_696, 98_651, 98_692}
		slow := []int64{5_000, 15_000, 25_000, 35_000, 45_000, 55_000, 65_000, 70_000, 75_000, 80_000, 85_000, 90_000, 94_000, 97_000, 99_000}
		for _, c := range []struct {
			name          string
			before        []int64
			gapBlockCount int64
			after         []int64
			want          []int64
		}{
			{name: "measured return after 100 blocks", before: flat(120, 100_048), gapBlockCount: 100, after: measured, want: []int64{0, 1, 2}},
			{name: "measured return after 60 blocks", before: flat(120, 100_048), gapBlockCount: 60, after: measured, want: []int64{0, 1, 2}},
			{name: "measured return after 55 blocks", before: flat(120, 100_048), gapBlockCount: 55, after: measured, want: []int64{0, 1, 2}},
			{name: "measured return after one block", before: flat(120, 100_048), gapBlockCount: 1, after: measured, want: []int64{0, 1, 2}},
			{name: "slow return", before: flat(120, 100_000), gapBlockCount: 100, after: slow, want: []int64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
			{name: "the fleet never left", before: flat(120, 100_000), gapBlockCount: 100, after: flat(30, 99_000), want: nil},
			{name: "at the fraction exactly", before: flat(120, 100_000), gapBlockCount: 100, after: append([]int64{94_999, 95_000}, flat(8, 94_000)...), want: []int64{0}},
			{name: "too few counts before the gap", before: flat(9, 100_000), gapBlockCount: 100, after: measured, want: nil},
			{name: "enough counts before the gap", before: flat(10, 100_048), gapBlockCount: 100, after: measured, want: []int64{0, 1, 2}},
			{name: "a handful of providers", before: flat(120, 19), gapBlockCount: 100, after: []int64{1, 16, 18, 19, 19}, want: nil},
			{name: "twenty providers", before: flat(120, 20), gapBlockCount: 100, after: []int64{1, 16, 18, 19, 20}, want: []int64{0, 1, 2}},
			{name: "no history", before: nil, gapBlockCount: 0, after: measured[:9], want: nil},
		} {
			clear()
			if 0 < len(c.before) {
				insert(gapEndBlockNumber-c.gapBlockCount-int64(len(c.before)), c.before...)
			}
			insert(gapEndBlockNumber, c.after...)
			if got := testingExcusedBlocks(ctx, gapEndBlockNumber, gapEndBlockNumber, gapEndBlockNumber+int64(len(c.after))); !slices.Equal(got, c.want) {
				t.Errorf("%s: excused blocks %v, want %v", c.name, got, c.want)
			}
		}

		// a second gap inside a return opens a return of its own, judged by the
		// same fleet from before the first
		clear()
		insert(gapEndBlockNumber-100-120, flat(120, 100_000)...)
		insert(gapEndBlockNumber, 2_000, 60_000)
		insert(gapEndBlockNumber+30, 3_000, 70_000, 94_000, 99_000, 99_000)
		if got := testingExcusedBlocks(ctx, gapEndBlockNumber, gapEndBlockNumber, gapEndBlockNumber+40); !slices.Equal(got, []int64{0, 1, 30, 31, 32}) {
			t.Errorf("two gaps: excused blocks %v", got)
		}
	})
}

// A fleet that comes back at 60% of its size and stays there has collapsed. The
// first 20 blocks are excused as a return; every block after them counts,
// however long it lasts, and the local median, which has adapted, excuses none
// either. Providers that stay connected without being valid fail the hour once
// it can be judged.
func TestClientReliabilityLastingCollapseAfterGapCounts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fleet, gapEndBlockNumber := newTestingGapFleet(ctx, t)
		const collapsedBlockCount = int64(180)
		fleet.drain(gapEndBlockNumber, collapsedBlockCount, func(_ int64, clientIndex int) testingFleetReport {
			if clientIndex < 60 {
				return testingFleetValid
			}
			return testingFleetInvalid
		})
		want := []int64{}
		for blockIndex := int64(0); blockIndex < 20; blockIndex += 1 {
			want = append(want, blockIndex)
		}
		if got := testingExcusedBlocks(ctx, gapEndBlockNumber, gapEndBlockNumber-testingGapBlockCount, gapEndBlockNumber+collapsedBlockCount); !slices.Equal(got, want) {
			t.Errorf("excused blocks of a lasting collapse %v, want the first 20", got)
		}

		// an hour after the gap the hour is judged, whatever the fleet does
		if poolCount := fleet.pass(gapEndBlockNumber + 60); poolCount != 60 {
			t.Errorf("an hour into a lasting collapse %d providers pass, want the 60 that are valid", poolCount)
		}
		if poolCount := fleet.pass(gapEndBlockNumber + collapsedBlockCount - 1); poolCount != 60 {
			t.Errorf("three hours into a lasting collapse %d providers pass, want the 60 that are valid", poolCount)
		}
		for clientIndex, score := range fleet.scores(1) {
			want := 0.0
			if clientIndex < 60 {
				want = 1
			}
			if score.independentWeight != want {
				t.Errorf("provider %d: hour weight %g, want %g", clientIndex, score.independentWeight, want)
				break
			}
		}
	})
}

// A collapse without a gap keeps today's excusal, the local median's, which
// adapts within the hour; nothing new is excused, and the providers that went
// bad fail.
func TestClientReliabilityLastingCollapseWithoutGapFails(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fleet := newTestingReliabilityFleet(ctx, testingGapFleetCount)
		collapseBlockNumber := reliabilityBlockNumber(server.NowUtc()) - 4*60
		fleet.drain(collapseBlockNumber-13*60, 13*60, testingFleetAllValid)
		fleet.drain(collapseBlockNumber, 180, func(_ int64, clientIndex int) testingFleetReport {
			if clientIndex < 60 {
				return testingFleetValid
			}
			return testingFleetInvalid
		})
		excused := testingExcusedBlocks(ctx, collapseBlockNumber, collapseBlockNumber-120, collapseBlockNumber+180)
		for i, blockIndex := range excused {
			if blockIndex != int64(i) || 30 <= blockIndex {
				t.Fatalf("excused blocks of a collapse without a gap %v", excused)
			}
		}
		if len(excused) == 0 {
			t.Fatal("a sharp drop inside a healthy neighborhood is excused at its start")
		}
		if poolCount := fleet.pass(collapseBlockNumber + 119); poolCount != 60 {
			t.Errorf("two hours into a collapse %d providers pass, want the 60 that are valid", poolCount)
		}
	})
}

// An environment whose first block was drained minutes ago has no history for
// the hour to judge. Its providers are neutral until there is, instead of
// failing for the minutes before the environment existed; then a steady one
// passes and an unsteady one fails.
func TestClientReliabilityFreshEnvironmentJudgesNothingItDidNotSee(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const clientCount = 10
		fleet := newTestingReliabilityFleet(ctx, clientCount)
		firstBlockNumber := reliabilityBlockNumber(server.NowUtc()) - 120
		report := func(blockIndex int64, clientIndex int) testingFleetReport {
			// the last provider is unsteady
			if clientIndex == clientCount-1 && blockIndex%4 == 0 {
				return testingFleetInvalid
			}
			return testingFleetValid
		}
		drainedBlockCount := int64(0)
		passAfter := func(blockCount int64) int {
			fleet.drain(firstBlockNumber+drainedBlockCount, blockCount-drainedBlockCount, func(blockIndex int64, clientIndex int) testingFleetReport {
				return report(drainedBlockCount+blockIndex, clientIndex)
			})
			drainedBlockCount = blockCount
			return fleet.pass(firstBlockNumber + blockCount - 1)
		}
		for _, blockCount := range []int64{1, 3, 6, 10, 39} {
			if poolCount := passAfter(blockCount); poolCount != clientCount {
				t.Errorf("%d blocks into a fresh environment %d of %d providers pass", blockCount, poolCount, clientCount)
			}
			if scores := fleet.scores(1); len(scores) != 0 {
				t.Errorf("%d blocks into a fresh environment the hour judged %d providers", blockCount, len(scores))
			}
		}
		// five minutes are judged within the first ten
		if scores := fleet.scores(0); len(scores) != clientCount || scores[0].independentWeight != 1 {
			t.Errorf("five minute scores of a fresh environment: %v", scores)
		}
		for _, blockCount := range []int64{40, 61, 100} {
			if poolCount := passAfter(blockCount); poolCount != clientCount-1 {
				t.Errorf("%d blocks into a fresh environment %d of %d providers pass, want all but the unsteady one", blockCount, poolCount, clientCount)
			}
			for _, lookbackIndex := range []int{1, 2} {
				scores := fleet.scores(lookbackIndex)
				if scores[0].independentWeight != 1 || 0.8 < scores[clientCount-1].independentWeight {
					t.Errorf("%d blocks into a fresh environment lookback %d: steady %+v, unsteady %+v", blockCount, lookbackIndex, scores[0], scores[clientCount-1])
				}
			}
		}
	})
}

// History written before the first drain (pre-rollup rows, a backfill) is
// covered as ever: a window that reaches back over it divides by its full
// width.
func TestClientReliabilityBackfilledHistoryStaysCovered(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fleet := newTestingReliabilityFleet(ctx, 2)
		firstBlockNumber := reliabilityBlockNumber(server.NowUtc()) - 120
		fleet.drain(firstBlockNumber-13*60, 13*60, func(blockIndex int64, clientIndex int) testingFleetReport {
			// the second provider was away for the last 30 backfilled blocks
			if clientIndex == 1 && 13*60-30 <= blockIndex {
				return testingFleetAbsent
			}
			return testingFleetValid
		})
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM client_reliability_sync`))
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM client_reliability_block`))
		})
		fleet.drain(firstBlockNumber, 10, testingFleetAllValid)
		fleet.pass(firstBlockNumber + 9)
		scores := fleet.scores(1)
		if scores[0].independentWeight != 1 || scores[1].independentWeight != 31.0/61 {
			t.Errorf("hour scores over backfilled history: %+v and %+v, want weights 1 and 31/61", scores[0], scores[1])
		}
	})
}

// A rollup that stalls past the counters' life loses blocks while every
// provider stays connected. The blocks after it are no return, and nothing of
// them is excused. The hour is held while the gap leaves it 36 blocks, judged
// on 40 after it, and never on the 36: a provider with two bad blocks of 36
// is under the floor, and with two of 40 is not.
func TestClientReliabilityRollupStallHoldsUntilEnoughBlocks(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const clientCount = 30
		fleet := newTestingReliabilityFleet(ctx, clientCount)
		resumeBlockNumber := reliabilityBlockNumber(server.NowUtc()) - 120
		const stallBlockCount = int64(25)
		fleet.drain(resumeBlockNumber-stallBlockCount-13*60, 13*60, testingFleetAllValid)
		if poolCount := fleet.pass(resumeBlockNumber - stallBlockCount - 1); poolCount != clientCount {
			t.Fatalf("before the stall %d of %d providers pass", poolCount, clientCount)
		}
		// the first provider misses its first two blocks after the stall
		for blockIndex := int64(0); blockIndex < 61; blockIndex += 1 {
			fleet.drain(resumeBlockNumber+blockIndex, 1, func(_ int64, clientIndex int) testingFleetReport {
				if clientIndex == 0 && blockIndex < 2 {
					return testingFleetAbsent
				}
				return testingFleetValid
			})
			if poolCount := fleet.pass(resumeBlockNumber + blockIndex); poolCount != clientCount {
				t.Fatalf("%d blocks after a rollup stall %d of %d providers pass: hour score %+v", blockIndex+1, poolCount, clientCount, fleet.scores(1)[0])
			}
		}
		if got := testingExcusedBlocks(ctx, resumeBlockNumber, resumeBlockNumber-stallBlockCount-120, resumeBlockNumber+61); len(got) != 0 {
			t.Errorf("blocks of a full fleet excused after a rollup stall: %v", got)
		}
		if score := fleet.scores(1)[0]; score.maxBlockNumber != resumeBlockNumber+61 || score.independentWeight != 59.0/61 {
			t.Errorf("an hour after the stall its provider scores %+v", score)
		}
	})
}

// A held lookback writes no row and removes none, so a pass neither raises nor
// lowers anyone on too little evidence; the next judged pass replaces and
// removes them as ever.
func TestClientReliabilityHeldLookbackTouchesNoRow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fleet := newTestingReliabilityFleet(ctx, 40)
		resumeBlockNumber := reliabilityBlockNumber(server.NowUtc()) - 120
		const gapBlockCount = int64(90)
		const bad, gone, newcomer = 0, 1, 2
		fleet.drain(resumeBlockNumber-gapBlockCount-13*60, 13*60, func(blockIndex int64, clientIndex int) testingFleetReport {
			switch {
			case clientIndex == bad && blockIndex%2 == 0:
				return testingFleetInvalid
			case clientIndex == newcomer:
				return testingFleetAbsent
			default:
				return testingFleetValid
			}
		})
		fleet.pass(resumeBlockNumber - gapBlockCount - 1)
		before := fleet.scores(1)
		if 0.6 < before[bad].independentWeight || before[gone].independentWeight != 1 {
			t.Fatalf("before the gap: %+v %+v", before[bad], before[gone])
		}
		if _, ok := before[newcomer]; ok {
			t.Fatal("the newcomer has history before the gap")
		}
		// ten perfect blocks after the gap, without the one that left
		fleet.drain(resumeBlockNumber, 10, func(_ int64, clientIndex int) testingFleetReport {
			if clientIndex == gone {
				return testingFleetAbsent
			}
			return testingFleetValid
		})
		fleet.pass(resumeBlockNumber + 9)
		if scores := fleet.scores(1); fmt.Sprint(scores) != fmt.Sprint(before) {
			t.Errorf("ten blocks of the hour changed its scores:\n%v\n%v", scores, before)
		}
		// so the one that failed the hour still does, and the one that left passes
		// on its last score. The newcomer has no hour score, and fails the 12
		// hours, which judged it on ten blocks of 12 hours as ever.
		eligible := fleet.eligible()
		if eligible[bad] || !eligible[gone] || eligible[newcomer] {
			t.Errorf("held: bad %t, gone %t, newcomer %t", eligible[bad], eligible[gone], eligible[newcomer])
		}
		if score, ok := fleet.scores(2)[newcomer]; !ok || 0.1 < score.independentWeight {
			t.Errorf("held: newcomer's 12 hour score %+v, %t", score, ok)
		}
		// an hour after the gap
		fleet.drain(resumeBlockNumber+10, 51, func(_ int64, clientIndex int) testingFleetReport {
			if clientIndex == gone {
				return testingFleetAbsent
			}
			return testingFleetValid
		})
		fleet.pass(resumeBlockNumber + 60)
		scores := fleet.scores(1)
		if _, ok := scores[gone]; ok || scores[bad].independentWeight != 1 || scores[newcomer].independentWeight != 1 {
			t.Errorf("judged: gone %t, bad %+v, newcomer %+v", ok, scores[bad], scores[newcomer])
		}
	})
}

// A deploy dip is a sharp drop without a gap: excused by the local median as
// ever, and the pass over it publishes every lookback.
func TestClientReliabilityDeployDipPublishesEveryLookback(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const clientCount = 100
		fleet := newTestingReliabilityFleet(ctx, clientCount)
		maxBlockNumber := reliabilityBlockNumber(server.NowUtc()) - 10
		const blockCount = int64(13 * 60)
		firstBlockNumber := maxBlockNumber - blockCount + 1
		// half of them reconnect over two blocks, twenty blocks ago
		dip := func(blockIndex int64) bool {
			return blockCount-20 <= blockIndex && blockIndex < blockCount-18
		}
		fleet.drain(firstBlockNumber, blockCount, func(blockIndex int64, clientIndex int) testingFleetReport {
			if dip(blockIndex) && clientIndex%2 == 0 {
				return testingFleetInvalid
			}
			return testingFleetValid
		})
		if poolCount := fleet.pass(maxBlockNumber); poolCount != clientCount {
			t.Errorf("after a deploy dip %d of %d providers pass", poolCount, clientCount)
		}
		if got := testingExcusedBlocks(ctx, firstBlockNumber, firstBlockNumber, maxBlockNumber+1); !slices.Equal(got, []int64{blockCount - 20, blockCount - 19}) {
			t.Errorf("excused blocks %v", got)
		}
		for lookbackIndex := range ClientLookbacks {
			scores := fleet.scores(lookbackIndex)
			if len(scores) != clientCount {
				t.Fatalf("lookback %d published %d scores", lookbackIndex, len(scores))
			}
			for clientIndex, score := range scores {
				if score.maxBlockNumber != maxBlockNumber+1 || score.independentWeight != 1 {
					t.Errorf("lookback %d provider %d: %+v", lookbackIndex, clientIndex, score)
					break
				}
			}
		}
	})
}

// The degraded blocks and covered counts as they were before the return
// excusal and the hold, for the runs those must not change.
const testingFormerDegradedSql = `
	SELECT candidate.block_number
	FROM client_reliability_block candidate
	CROSS JOIN LATERAL (
		SELECT
			COUNT(*) AS block_count,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY neighborhood.valid_client_count) AS median_valid_client_count
		FROM client_reliability_block neighborhood
		WHERE
			candidate.block_number - (60::bigint - 1) <= neighborhood.block_number AND
			neighborhood.block_number <= candidate.block_number
	) stat
	WHERE
		$1 <= candidate.block_number AND
		candidate.block_number < $2 AND
		10 <= stat.block_count AND
		20 <= stat.median_valid_client_count AND
		candidate.valid_client_count < 0.95::float8 * stat.median_valid_client_count
	ORDER BY candidate.block_number
`

// A run with full coverage publishes the former scores bit for bit: the same
// degraded blocks, the same denominator, and so the same quotients, over a
// varied history with dips, shared addresses, flapping and partial presence.
func TestClientReliabilityFullCoverageScoresAreBitIdentical(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const clientCount = 60
		fleet := newTestingReliabilityFleet(ctx, clientCount)
		const blockCount = int64(14 * 60)
		maxBlockNumber := reliabilityBlockNumber(server.NowUtc()) - 10
		firstBlockNumber := maxBlockNumber - blockCount + 1
		fleet.drain(firstBlockNumber, blockCount, func(blockIndex int64, clientIndex int) testingFleetReport {
			switch {
			// dips of one, two and three blocks
			case (blockIndex%97 == 11 || blockIndex%211 < 2 || blockIndex%307 < 3) && clientIndex%3 != 0:
				return testingFleetInvalid
			case clientIndex < 10 && blockIndex%int64(7+clientIndex) == 0:
				return testingFleetInvalid
			case 10 <= clientIndex && clientIndex < 20 && blockIndex%int64(13+clientIndex) == 1:
				return testingFleetAbsent
			case clientIndex == 20 && blockIndex < blockCount-100:
				return testingFleetAbsent
			default:
				return testingFleetValid
			}
		})
		// three providers of one address dilute each other
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE client_reliability SET client_address_hash = decode(repeat('5a', 32), 'hex') WHERE client_id = ANY($1)`,
				fleet.clientIds[30:33],
			))
		})
		for _, backBlockCount := range []int64{45, 20, 0} {
			passBlockNumber := maxBlockNumber - backBlockCount
			fleet.pass(passBlockNumber)
			for lookbackIndex, lookback := range ClientLookbacks {
				windowMax := passBlockNumber + 1
				windowMin := windowMax - int64(lookback/ReliabilityBlockDuration) - 1
				var degraded []int64
				expected := map[int]testingFleetScore{}
				server.Db(ctx, func(conn server.PgConn) {
					result, err := conn.Query(ctx, testingFormerDegradedSql, windowMin, windowMax)
					server.WithPgResult(result, err, func() {
						degraded = []int64{}
						for result.Next() {
							var blockNumber int64
							server.Raise(result.Scan(&blockNumber))
							degraded = append(degraded, blockNumber)
						}
					})
					if got := reliabilityDegradedBlocks(ctx, conn, windowMin, windowMax); !slices.Equal(got, degraded) {
						t.Errorf("lookback %d: degraded blocks %v, formerly %v", lookbackIndex, got, degraded)
					}
					usableBlockCount := reliabilityCoveredBlockCount(ctx, conn, windowMin, windowMax) - int64(len(degraded))
					result, err = conn.Query(
						ctx,
						`
						SELECT t.n - 1, agg.ind, agg.ind / $5::bigint, agg.rel, agg.rel / $5::bigint
						FROM (`+reliabilityRunningObservedAggSql+`) agg
						INNER JOIN unnest($4::uuid[]) WITH ORDINALITY AS t(client_id, n) ON t.client_id = agg.client_id
						`,
						windowMin,
						windowMax,
						degraded,
						fleet.clientIds,
						usableBlockCount,
					)
					server.WithPgResult(result, err, func() {
						for result.Next() {
							var clientIndex int
							score := testingFleetScore{minBlockNumber: windowMin, maxBlockNumber: windowMax}
							server.Raise(result.Scan(
								&clientIndex,
								&score.independentScore,
								&score.independentWeight,
								&score.score,
								&score.weight,
							))
							expected[clientIndex] = score
						}
					})
				})
				if lookbackIndex == 2 && len(degraded) < 10 {
					t.Fatalf("the history has %d degraded blocks in 12 hours", len(degraded))
				}
				published := fleet.scores(lookbackIndex)
				if len(published) != len(expected) || len(expected) != clientCount {
					t.Fatalf("lookback %d published %d scores, formerly %d", lookbackIndex, len(published), len(expected))
				}
				for clientIndex, want := range expected {
					got := published[clientIndex]
					// counts are integers; the shared address's thirds roll as
					// floats, which a recompute does not repeat bit for bit
					if got.minBlockNumber != want.minBlockNumber || got.maxBlockNumber != want.maxBlockNumber ||
						math.Float64bits(got.independentScore) != math.Float64bits(want.independentScore) ||
						math.Float64bits(got.independentWeight) != math.Float64bits(want.independentWeight) ||
						1e-9 < math.Abs(got.score-want.score) ||
						1e-9 < math.Abs(got.weight-want.weight) ||
						!(30 <= clientIndex && clientIndex < 33) && got != want {
						t.Errorf("lookback %d provider %d: published %+v, formerly %+v", lookbackIndex, clientIndex, got, want)
					}
				}
			}
		}
	})
}

// The scores of a pass cover the window its sums cover. The rollup advances its
// mark in its own transactions, and a read committed pass that looked again
// after moving its sums named, and divided by, a window one block on.
func TestUpdateClientReliabilityScoresReadsTheWindowOfItsSums(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fleet := newTestingReliabilityFleet(ctx, 3)
		maxBlockNumber := reliabilityBlockNumber(server.NowUtc()) - 10
		fleet.drain(maxBlockNumber-13*60, 13*60+2, testingFleetAllValid)
		fleet.pass(maxBlockNumber - 1)
		// as the last client window moves, the rollup drains one more block
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				CREATE FUNCTION testing_reliability_rollup_advance() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					UPDATE client_reliability_rollup SET max_drained_block = max_drained_block + 1;
					RETURN NEW;
				END $$
			`))
			server.RaisePgResult(tx.Exec(ctx, `
				CREATE TRIGGER testing_reliability_rollup_advance AFTER UPDATE ON client_reliability_running_window
				FOR EACH ROW WHEN (NEW.lookback_index = 2) EXECUTE FUNCTION testing_reliability_rollup_advance()
			`))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE client_reliability_rollup SET max_drained_block = $1`, maxBlockNumber))
		})
		UpdateClientReliabilityScores(ctx, reliabilityBlockTime(maxBlockNumber+5), false)
		for lookbackIndex := range ClientLookbacks {
			window := testingReadRunningWindow(ctx, lookbackIndex)
			if window.maxBlockNumber != maxBlockNumber+1 {
				t.Fatalf("lookback %d: sums end at %d, want %d", lookbackIndex, window.maxBlockNumber, maxBlockNumber+1)
			}
			for clientIndex, score := range fleet.scores(lookbackIndex) {
				if score.minBlockNumber != window.minBlockNumber || score.maxBlockNumber != window.maxBlockNumber {
					t.Errorf("lookback %d provider %d: score of [%d, %d) from the sums of [%d, %d)",
						lookbackIndex, clientIndex, score.minBlockNumber, score.maxBlockNumber, window.minBlockNumber, window.maxBlockNumber)
					break
				}
			}
		}
	})
}

// Rolling the windows across a gap and its return, block by block, publishes
// the sums and scores a recompute of the same window publishes: the return's
// blocks are excused alike as they enter and as they leave.
func TestClientReliabilityRollsAcrossGapAsRecomputed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fleet, gapEndBlockNumber := newTestingGapFleet(ctx, t)
		fleet.drain(gapEndBlockNumber, int64(len(testingGapReturn)), testingGapReport)
		// past the hour, so the return enters and leaves the hour's window, and
		// within the client windows' re-anchor interval, so every pass rolls
		const steadyBlockCount = int64(70)
		fleet.drain(gapEndBlockNumber+int64(len(testingGapReturn)), steadyBlockCount, testingFleetAllValid)
		lastBlockNumber := gapEndBlockNumber + int64(len(testingGapReturn)) + steadyBlockCount - 1
		if passBlockCount := testingGapBlockCount + int64(len(testingGapReturn)) + steadyBlockCount; clientReliabilityRunningLookbacks()[0].reanchorBlockCount <= passBlockCount {
			t.Fatalf("the passes of %d blocks reach a re-anchor", passBlockCount)
		}
		for blockNumber := gapEndBlockNumber; blockNumber <= lastBlockNumber; blockNumber += 3 {
			fleet.pass(blockNumber)
		}
		fleet.pass(lastBlockNumber)
		for lookbackIndex := range ClientLookbacks {
			rolled := fleet.scores(lookbackIndex)
			if window := testingReadRunningWindow(ctx, lookbackIndex); 0 < lookbackIndex && window.maxBlockNumber <= window.lastRecomputeBlock {
				t.Fatalf("lookback %d recomputed its last window: %+v", lookbackIndex, window)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				// an untrusted marker re-anchors
				server.RaisePgResult(tx.Exec(ctx, `UPDATE client_reliability_running_window SET min_block_number = min_block_number WHERE lookback_index = $1`, lookbackIndex))
			})
			fleet.pass(lastBlockNumber)
			if recomputed := fleet.scores(lookbackIndex); fmt.Sprint(recomputed) != fmt.Sprint(rolled) || len(recomputed) != testingGapFleetCount {
				t.Errorf("lookback %d: rolled across a gap %v, recomputed %v", lookbackIndex, rolled, recomputed)
			}
		}
	})
}

// Sums a build before the return excusal published counted the return's blocks.
// The first pass of this build re-anchors them, over the same window too,
// instead of dividing them by a window without those blocks.
func TestClientReliabilitySumsOfTheFormerClassificationReanchor(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fleet, gapEndBlockNumber := newTestingGapFleet(ctx, t)
		fleet.drain(gapEndBlockNumber, int64(len(testingGapReturn)), testingGapReport)
		lastBlockNumber := gapEndBlockNumber + int64(len(testingGapReturn)) - 1
		fleet.pass(lastBlockNumber)
		want := fleet.scores(2)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE client_reliability_running
				SET independent_sum = independent_sum + 3, observed_row_count = observed_row_count + 3
				WHERE lookback_index = 2
			`))
			// as that build's writer marks them
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE client_reliability_running_window
				SET
					degraded_classification_version = 1,
					degraded_classification_write_token = gen_random_uuid(),
					observation_write_token = gen_random_uuid()
				WHERE lookback_index = 2
			`))
		})
		if window := testingReadRunningWindow(ctx, 2); window.degradedClassificationVersion != 1 || !reliabilityRunningObservationCurrent(window) {
			t.Fatalf("the former build's marker is %+v", window)
		}
		fleet.pass(lastBlockNumber)
		if got := fleet.scores(2); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("12 hour scores from the former build's sums: %+v, want %+v", got[0], want[0])
		}
	})
}
