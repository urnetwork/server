// The evidence rules on their own: how many blocks judge a lookback, when a
// held one can be judged, which blocks are covered and excused, and the
// numbers a pass publishes.
package model

import (
	mathrand "math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// The blocks a lookback is judged on: 4 of five minutes, 40 of an hour and 40
// of 12 hours. At least that many usable blocks, two bad ones never fail a
// floor, as the hour's and the 12 hours' are judged; one block fewer and they
// fail the hour's. A fleet that never recovers from a gap still leaves the
// hour enough blocks past the excused return.
func TestClientReliabilityJudgeableBlockCounts(t *testing.T) {
	settings := DefaultClientReliabilitySettings()
	for lookbackIndex, want := range []int64{4, 40, 40} {
		lookback := ClientLookbacks[lookbackIndex]
		required := settings.judgeableBlockCount(lookback)
		if required != want {
			t.Errorf("lookback %s is judged on %d blocks, want %d", lookback, required, want)
		}
		floor, hasFloor := providerReliabilityMinimums()[lookbackIndex]
		if !hasFloor {
			floor = 0
		}
		for usable := required; usable <= int64(lookback/ReliabilityBlockDuration)+1; usable += 1 {
			if weight := float64(usable-2) / float64(usable); weight < floor {
				t.Errorf("lookback %s: two bad blocks of %d fail the floor %g", lookback, usable, floor)
			}
		}
	}
	hourRequired := settings.judgeableBlockCount(ClientLookbacks[1])
	if weight := float64(hourRequired-3) / float64(hourRequired-1); providerReliabilityMinimums()[1] <= weight {
		t.Errorf("an hour judged on %d blocks would pass two bad ones too, so it needs fewer than %d", hourRequired-1, hourRequired)
	}
	if hourWindow := int64(ClientLookbacks[1]/ReliabilityBlockDuration) + 1; hourWindow < settings.ReturnMaxBlockCount+hourRequired {
		t.Errorf("an hour window of %d blocks holds %d excused ones and not %d to judge", hourWindow, settings.ReturnMaxBlockCount, hourRequired)
	}

	// any usable block judges without a share, and never none
	settings.JudgeableBlockNumerator = 0
	if required := settings.judgeableBlockCount(time.Hour); required != 1 {
		t.Errorf("without a share the hour is judged on %d blocks, want 1", required)
	}
}

// The needed blocks of a window against moving it block by block.
func TestReliabilityNeededBlockCountMovesTheWindow(t *testing.T) {
	// a fixed seed: the cases are arbitrary, and the same every run
	random := mathrand.New(mathrand.NewPCG(12, 3))
	moved := func(usable []int64, minBlockNumber int64, required int64) int64 {
		for needed := int64(0); ; needed += 1 {
			count := needed
			for _, blockNumber := range usable {
				if minBlockNumber+needed <= blockNumber {
					count += 1
				}
			}
			if required <= count {
				return needed
			}
		}
	}
	for range 2000 {
		minBlockNumber := int64(1000)
		width := int64(6 + random.IntN(60))
		usable := []int64{}
		density := random.Float64()
		for blockNumber := minBlockNumber; blockNumber < minBlockNumber+width; blockNumber += 1 {
			if random.Float64() < density {
				usable = append(usable, blockNumber)
			}
		}
		required := 1 + random.Int64N(width)
		want := moved(usable, minBlockNumber, required)
		if got := reliabilityNeededBlockCount(usable, minBlockNumber, required); got != want {
			t.Fatalf("usable %v of [%d, %d), required %d: needed %d, want %d", usable, minBlockNumber, minBlockNumber+width, required, got, want)
		}
		if want < 0 || required < want || (want == 0) != (required <= int64(len(usable))) {
			t.Fatalf("needed %d of required %d with %d usable", want, required, len(usable))
		}
	}
	// a gap inside the window keeps the count until the blocks before it left:
	// 36 usable, 40 required, 11 before a gap of 25 and 25 after it
	usable := []int64{}
	for blockNumber := int64(0); blockNumber < 61; blockNumber += 1 {
		if blockNumber < 11 || 36 <= blockNumber {
			usable = append(usable, blockNumber)
		}
	}
	if got := reliabilityNeededBlockCount(usable, 0, 40); got != 15 {
		t.Errorf("across a gap of 25 the hour needs %d more blocks, want 15", got)
	}
}

func testingWindow(lookbackIndex int, coveredBlockCount int64, usableBlockCount int64, neededBlockCount int64) *clientReliabilityWindow {
	lookback := ClientLookbacks[lookbackIndex]
	const maxBlockNumber = int64(29_937_679)
	return &clientReliabilityWindow{
		lookbackIndex:      lookbackIndex,
		lookback:           lookback,
		minBlockNumber:     maxBlockNumber - int64(lookback/ReliabilityBlockDuration) - 1,
		maxBlockNumber:     maxBlockNumber,
		coveredBlockCount:  coveredBlockCount,
		excused:            &reliabilityExcusedBlocks{returningBlockNumbers: []int64{maxBlockNumber - 1}},
		usableBlockCount:   usableBlockCount,
		requiredBlockCount: DefaultClientReliabilitySettings().judgeableBlockCount(lookback),
		neededBlockCount:   neededBlockCount,
	}
}

// A pass asks to be run again when the first lookback it held can be judged:
// the blocks it needs, the last of them drained. A pass that held none asks
// nothing, and is disrupted by a gap in the hour alone.
func TestClientReliabilityPassSaysWhenItsHeldScoresCanBeJudged(t *testing.T) {
	const firstBlockNumber = int64(29_937_679)
	judgedAt := func(blockNumber int64) time.Time {
		// the block's end is two blocks past its start, its drain within one more
		return reliabilityBlockTime(blockNumber).Add(3 * ReliabilityBlockDuration)
	}
	for _, c := range []struct {
		name          string
		windows       []*clientReliabilityWindow
		disrupted     bool
		judgeableTime time.Time
	}{
		{name: "nothing scored", windows: nil},
		{
			name:    "full coverage",
			windows: []*clientReliabilityWindow{testingWindow(0, 6, 5, 0), testingWindow(1, 61, 60, 0), testingWindow(2, 721, 720, 0)},
		},
		{
			name:    "a gap in the 12 hours alone",
			windows: []*clientReliabilityWindow{testingWindow(0, 6, 6, 0), testingWindow(1, 61, 61, 0), testingWindow(2, 621, 618, 0)},
		},
		{
			name:      "a gap in the hour, judged",
			windows:   []*clientReliabilityWindow{testingWindow(0, 6, 6, 0), testingWindow(1, 60, 60, 0), testingWindow(2, 720, 720, 0)},
			disrupted: true,
		},
		{
			name:          "the first pass after a gap",
			windows:       []*clientReliabilityWindow{testingWindow(0, 2, 0, 4), testingWindow(1, 2, 0, 40), testingWindow(2, 621, 617, 0)},
			disrupted:     true,
			judgeableTime: judgedAt(firstBlockNumber + 3),
		},
		{
			name:          "five minutes judged, the hour held",
			windows:       []*clientReliabilityWindow{testingWindow(0, 6, 6, 0), testingWindow(1, 9, 6, 34), testingWindow(2, 621, 617, 0)},
			disrupted:     true,
			judgeableTime: judgedAt(firstBlockNumber + 33),
		},
		{
			name:          "five minutes held by a sharp drop, with full coverage",
			windows:       []*clientReliabilityWindow{testingWindow(0, 6, 3, 1), testingWindow(1, 61, 58, 0), testingWindow(2, 721, 718, 0)},
			disrupted:     true,
			judgeableTime: judgedAt(firstBlockNumber),
		},
		{
			name:          "the 12 hours held",
			windows:       []*clientReliabilityWindow{testingWindow(0, 6, 6, 0), testingWindow(1, 61, 61, 0), testingWindow(2, 39, 39, 1)},
			disrupted:     true,
			judgeableTime: judgedAt(firstBlockNumber),
		},
	} {
		pass := &ClientReliabilityPass{windows: c.windows}
		if pass.Disrupted() != c.disrupted || !pass.JudgeableTime().Equal(c.judgeableTime) {
			t.Errorf("%s: disrupted %t, judgeable %s, want %t, %s", c.name, pass.Disrupted(), pass.JudgeableTime(), c.disrupted, c.judgeableTime)
		}
	}
}

func TestClientReliabilityLookbackLabels(t *testing.T) {
	labels := []string{}
	for _, lookback := range ClientLookbacks {
		labels = append(labels, clientReliabilityLookbackLabel(lookback))
	}
	if !slices.Equal(labels, []string{"5m", "1h", "12h"}) {
		t.Errorf("lookback labels %v", labels)
	}
}

// Excused blocks bind into SQL as an array that excludes rows: none excused is
// an empty array, never nil.
func TestReliabilityExcusedBlockNumbersAreOneSortedList(t *testing.T) {
	for _, c := range []struct {
		excused *reliabilityExcusedBlocks
		want    []int64
	}{
		{excused: &reliabilityExcusedBlocks{}, want: []int64{}},
		{excused: &reliabilityExcusedBlocks{degradedBlockNumbers: []int64{3, 9}}, want: []int64{3, 9}},
		{excused: &reliabilityExcusedBlocks{returningBlockNumbers: []int64{4}}, want: []int64{4}},
		{excused: &reliabilityExcusedBlocks{degradedBlockNumbers: []int64{5, 6, 20}, returningBlockNumbers: []int64{4, 5, 6}}, want: []int64{4, 5, 6, 20}},
	} {
		if got := c.excused.blockNumbers(); got == nil || !slices.Equal(got, c.want) {
			t.Errorf("%+v: %v, want %v", c.excused, got, c.want)
		}
	}
}

// Covered blocks are those reliabilityCoveredBlockCount counts, in any window
// over several ranges, gaps and backfilled history, except where an
// environment's history starts inside the window.
func TestReliabilityCoveredBlocksMatchTheirCount(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const firstBlockNumber = int64(1_000_000)
		read := func(minBlockNumber int64, maxBlockNumber int64) (covered []int64, coveredCount int64) {
			server.Db(ctx, func(conn server.PgConn) {
				covered = readReliabilityCoveredBlocks(ctx, conn, minBlockNumber, maxBlockNumber)
				coveredCount = reliabilityCoveredBlockCount(ctx, conn, minBlockNumber, maxBlockNumber)
			})
			return
		}
		// nothing drained: every block, as the plain width
		if covered, count := read(firstBlockNumber-5, firstBlockNumber+5); int64(len(covered)) != count || count != 10 || covered[0] != firstBlockNumber-5 {
			t.Fatalf("with no coverage: %v, count %d", covered, count)
		}
		for _, blockRange := range [][2]int64{{0, 9}, {12, 12}, {30, 44}, {46, 60}} {
			for blockIndex := blockRange[0]; blockIndex <= blockRange[1]; blockIndex += 1 {
				coverClientReliabilityBlock(ctx, firstBlockNumber+blockIndex)
			}
		}
		for minIndex := int64(0); minIndex <= 64; minIndex += 3 {
			for maxIndex := minIndex; maxIndex <= 70; maxIndex += 7 {
				covered, count := read(firstBlockNumber+minIndex, firstBlockNumber+maxIndex)
				if int64(len(covered)) != count || !slices.IsSorted(covered) || len(slices.Compact(slices.Clone(covered))) != len(covered) {
					t.Fatalf("[%d, %d): covered %v, count %d", minIndex, maxIndex, covered, count)
				}
			}
		}
		// the history starts at the first range: the blocks before it are no
		// evidence, and reliabilityCoveredBlockCount's width
		if covered, count := read(firstBlockNumber-20, firstBlockNumber+3); len(covered) != 3 || count != 23 {
			t.Errorf("before any history: covered %v, count %d", covered, count)
		}
		if covered, _ := read(firstBlockNumber-20, firstBlockNumber-3); len(covered) != 0 {
			t.Errorf("wholly before any history: covered %v", covered)
		}
		// one backfilled row in the window vouches for the history before the
		// first range, as one outside it does not
		stats := &ClientReliabilityStats{ConnectionEstablishedCount: 1, ProvideEnabledCount: 1, ReceiveMessageCount: 1}
		AddClientReliabilityStats(ctx, server.NewId(), server.NewId(), [32]byte{1}, reliabilityBlockTime(firstBlockNumber-8), stats)
		if covered, count := read(firstBlockNumber-20, firstBlockNumber+3); int64(len(covered)) != count || count != 23 {
			t.Errorf("with backfilled history: covered %v, count %d", covered, count)
		}
		if covered, _ := read(firstBlockNumber-7, firstBlockNumber+3); len(covered) != 3 {
			t.Errorf("past the backfilled history: covered %v", covered)
		}
	})
}

// A block's classification is final once the block is drained: asked when it
// is the newest block, or through any later window, the answer is the same.
// The running sums depend on it, since they excuse a block as it enters and as
// it leaves. Over an arbitrary series of gaps, returns, dips and collapses.
func TestReliabilityExcusedBlocksAreFinalOnceDrained(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		// a fixed seed: the series is arbitrary, and the same every run
		random := mathrand.New(mathrand.NewPCG(2026, 1203))
		const firstBlockNumber = int64(30_000_000)
		const blockCount = int64(420)
		settings := DefaultClientReliabilitySettings()
		read := func(minBlockNumber int64, maxBlockNumber int64) (excused *reliabilityExcusedBlocks) {
			server.Db(ctx, func(conn server.PgConn) {
				excused = readReliabilityExcusedBlocks(ctx, conn, minBlockNumber, maxBlockNumber, settings)
			})
			return
		}
		degraded := []int64{}
		returning := []int64{}
		gapBlockCount, level, returnStep := int64(0), 1000.0, 0.0
		gapCount := 0
		for blockIndex := int64(0); blockIndex < blockCount; blockIndex += 1 {
			if 0 < gapBlockCount {
				gapBlockCount -= 1
				continue
			}
			blockNumber := firstBlockNumber + blockIndex
			switch random.IntN(40) {
			case 0:
				// a gap, and a return over one to 30 blocks after it
				gapBlockCount = 1 + random.Int64N(90)
				gapCount += 1
				level = 20 + 900*random.Float64()
				returnStep = (1000 - level) / float64(1+random.IntN(30))
			case 1:
				// a collapse that lasts
				level = 200 + 700*random.Float64()
				returnStep = 0
			case 2:
				level, returnStep = 1000, 0
			}
			validCount := level * (0.97 + 0.05*random.Float64())
			if random.IntN(25) == 0 {
				// a dip of one block
				validCount /= 2
			}
			level = min(1000, level+returnStep)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO client_reliability_block (block_number, client_count, valid_client_count) VALUES ($1, 1200, $2)`,
					blockNumber,
					int64(validCount),
				))
			})
			excused := read(blockNumber, blockNumber+1)
			degraded = append(degraded, excused.degradedBlockNumbers...)
			returning = append(returning, excused.returningBlockNumbers...)
		}
		if gapCount < 4 || len(degraded) < 10 || len(returning) < 10 {
			t.Fatalf("the series has %d gaps, %d degraded and %d returning blocks", gapCount, len(degraded), len(returning))
		}
		for _, width := range []int64{1, 6, 61, 127, blockCount} {
			laterDegraded := []int64{}
			laterReturning := []int64{}
			for minBlockNumber := firstBlockNumber; minBlockNumber < firstBlockNumber+blockCount; minBlockNumber += width {
				excused := read(minBlockNumber, minBlockNumber+width)
				laterDegraded = append(laterDegraded, excused.degradedBlockNumbers...)
				laterReturning = append(laterReturning, excused.returningBlockNumbers...)
			}
			if !slices.Equal(laterDegraded, degraded) || !slices.Equal(laterReturning, returning) {
				t.Errorf("in windows of %d blocks: degraded %v, when drained %v; returning %v, when drained %v",
					width, laterDegraded, degraded, laterReturning, returning)
			}
		}
	})
}

// A returning block is never excused past the bound from its gap, and no
// return is open once the fleet recovered: the rule against its own reading of
// the series, gap by gap.
func TestReliabilityReturningBlocksFollowTheirGap(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultClientReliabilitySettings()
		const gapEndBlockNumber = int64(30_000_000)
		for _, boundBlockCount := range []int64{0, 1, 3, 20} {
			settings.ReturnMaxBlockCount = boundBlockCount
			for _, recoveredIndex := range []int64{0, 1, 2, 5, 19, 20, 25, 200} {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `DELETE FROM client_reliability_block`))
					server.RaisePgResult(tx.Exec(
						ctx,
						`
						INSERT INTO client_reliability_block (block_number, client_count, valid_client_count)
						SELECT block_number, 1000, 1000 FROM generate_series($1::bigint - 220, $1::bigint - 101) AS gs(block_number)
						UNION ALL
						SELECT
							block_number,
							1000,
							-- back for one block, and away again
							CASE WHEN block_number = $1::bigint + $2::bigint THEN 960 ELSE 600 END
						FROM generate_series($1::bigint, $1::bigint + 59) AS gs(block_number)
						`,
						gapEndBlockNumber,
						recoveredIndex,
					))
				})
				want := []int64{}
				for blockIndex := int64(0); blockIndex < min(boundBlockCount, recoveredIndex); blockIndex += 1 {
					want = append(want, gapEndBlockNumber+blockIndex)
				}
				var got []int64
				server.Db(ctx, func(conn server.PgConn) {
					got = readReliabilityReturningBlocks(ctx, conn, gapEndBlockNumber-300, gapEndBlockNumber+60, settings)
				})
				if !slices.Equal(got, want) {
					t.Errorf("bound %d, back at block %d: returning %v, want %v", boundBlockCount, recoveredIndex, got, want)
				}
			}
		}
	})
}

// A pass publishes its blocks by kind, what it held, and when it ran; the
// counters name every lookback and outcome from the start. No label is a name
// the stats push adds or an id.
func TestClientReliabilityPassMetrics(t *testing.T) {
	passTime := time.Unix(1_796_262_000, 0)
	value := func(gauge prometheus.Gauge) float64 {
		return testutil.ToFloat64(gauge)
	}
	heldBefore := testutil.ToFloat64(clientReliabilityWindowPassesCounter.WithLabelValues("1h", "held"))
	publishedBefore := testutil.ToFloat64(clientReliabilityWindowPassesCounter.WithLabelValues("12h", "published"))
	hour := testingWindow(1, 2, 1, 40)
	hour.excused.degradedBlockNumbers = []int64{5, 6, 7}
	recordClientReliabilityPass(&ClientReliabilityPass{windows: []*clientReliabilityWindow{
		testingWindow(0, 6, 6, 0), hour, testingWindow(2, 621, 618, 0),
	}}, passTime)
	for _, c := range []struct {
		lookback string
		kind     string
		want     float64
	}{
		{"5m", "window", 6}, {"5m", "covered", 6}, {"5m", "usable", 6}, {"5m", "required", 4}, {"5m", "returning", 1}, {"5m", "degraded", 0},
		{"1h", "window", 61}, {"1h", "covered", 2}, {"1h", "usable", 1}, {"1h", "required", 40}, {"1h", "returning", 1}, {"1h", "degraded", 3},
		{"12h", "window", 721}, {"12h", "covered", 621}, {"12h", "usable", 618}, {"12h", "required", 40},
	} {
		if got := value(clientReliabilityWindowBlocksGauge.WithLabelValues(c.lookback, c.kind)); got != c.want {
			t.Errorf("%s %s blocks %g, want %g", c.lookback, c.kind, got, c.want)
		}
	}
	for lookback, want := range map[string]float64{"5m": 0, "1h": 1, "12h": 0} {
		if got := value(clientReliabilityWindowHeldGauge.WithLabelValues(lookback)); got != want {
			t.Errorf("%s held %g, want %g", lookback, got, want)
		}
	}
	if got := testutil.ToFloat64(clientReliabilityWindowPassesCounter.WithLabelValues("1h", "held")) - heldBefore; got != 1 {
		t.Errorf("held hour passes %g, want 1", got)
	}
	if got := testutil.ToFloat64(clientReliabilityWindowPassesCounter.WithLabelValues("12h", "published")) - publishedBefore; got != 1 {
		t.Errorf("published 12 hour passes %g, want 1", got)
	}
	if got := value(clientReliabilityPassTimestampGauge); got != float64(passTime.Unix()) {
		t.Errorf("pass timestamp %g", got)
	}
	if count := testutil.CollectAndCount(clientReliabilityWindowPassesCounter); count != 2*len(ClientLookbacks) {
		t.Errorf("%d pass counters, want each lookback and outcome", count)
	}

	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(clientReliabilityWindowBlocksGauge, clientReliabilityWindowHeldGauge, clientReliabilityWindowPassesCounter, clientReliabilityPassTimestampGauge)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		for _, metric := range family.Metric {
			for _, label := range metric.Label {
				if slices.Contains(server.StatsPushReservedLabelNames(), label.GetName()) || !slices.Contains([]string{"lookback", "kind", "outcome"}, label.GetName()) {
					t.Errorf("%s has the label %s", family.GetName(), label.GetName())
				}
			}
		}
	}
}
