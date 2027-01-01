// The evidence a client reliability window holds, and whether it is enough to
// judge providers.
//
// A client's weight in a lookback is its valid blocks over the window's usable
// blocks: the blocks the redis->pg drain covered, less the blocks excused as
// platform events. The weight judges a provider only while enough blocks are
// usable. After a gap in the drain (the counters expired undrained, or nothing
// could report) the newest blocks are the fleet's return, and in a window of
// two blocks one missed block reads as 0.5, under every floor. On 2026-12-03
// the hour held two blocks after a gap of 100, and 78,805 of 82,729 connected
// providers left the market for 40 minutes.
//
// Two rules keep a platform event from reading as provider failure:
//   - the fleet's return after a gap is excused
//     (readReliabilityReturningBlocks), as a sharp drop is
//     (readReliabilityLocallyDegradedBlocks)
//   - a window with fewer usable blocks than its lookback needs
//     (judgeableBlockCount) is held: its published scores stand, and a client
//     without one stays without, which every reader takes as neutral
//     (provider_eligibility.go). Nothing is written from too little evidence,
//     neither a lower score nor a higher one.
//
// A held or thinned window also tells the task when to look again
// (ClientReliabilityPass), so the network stage after the client scores never
// delays the pass that can judge.
//
// Excusing is a property of the block: every reader of a block range (running
// sums, score denominators, network windows, operator block points, country
// multipliers) excuses the same blocks, and the answer for a drained block
// never changes, because each rule reads only blocks at or before it.
//
// Functions are safe for concurrent use. The scores have one writer
// (UpdateClientReliabilityScores), so a pass has one owner.
package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
)

// How reliability blocks are excused and client windows judged. A block's
// classification feeds running sums that outlive a deploy, so a change to the
// first five settings raises reliabilityDegradedClassificationVersion.
type ClientReliabilitySettings struct {
	// A block whose valid client count falls below this fraction of its
	// reference median is degraded: a platform event took a set of clients out
	// at once. The affected clients lose the block they could not announce in
	// and the block they reconnected in (a reconnect with no established sync
	// invalidates its block), so without an excuse a single connect deploy
	// would take every provider on a rotated handler toward the hour floor.
	// Normal churn moves this count by well under a percent per block, so the
	// fraction only has to be under 1 to catch a synchronized drop while never
	// firing on churn. Non-positive excuses nothing.
	DegradedFraction float64
	// The counts a median needs to be meaningful. With fewer no block is
	// degraded, and a gap has no baseline.
	DegradedMinBlockCount int64
	// The clients a median needs: a network with only a handful of providers
	// has too much relative noise to judge, so no block of it is degraded.
	DegradedMinMedian int64
	// The blocks of a candidate's trailing neighborhood, the candidate
	// included. Block health is a property of the block, not of the window
	// being scored: each candidate is classified against the fixed
	// neighborhood ending at it, rather than one median selected by the
	// caller's moving score window. Looking only backward makes the result
	// immutable once the sequential rollup has recorded a block: asking about
	// the same block through a later or longer lookback cannot change its
	// answer.
	//
	// Known limitation (do not "fix" by lengthening this window -- it was tried
	// at 24h on 2026-07-15 and made things worse): a local median tracks
	// gradual and diurnal traffic change correctly but adapts down during a
	// sustained collapse (a multi-hour platform event ends up classifying as
	// the new normal, so its garbage blocks poison the longer lookbacks until
	// they age out). A long reference median resists the sustained collapse but
	// then classifies every genuinely-lower-traffic period (post-incident ramp,
	// nightly trough) as degraded: observed live -- 24h median 33.6k vs
	// recovering traffic 23.3k meant all current blocks were "degraded", the
	// usable count hit 0, and the score writer froze every client score
	// ("keeping previous scores"). A correct sustained-event excusal needs a
	// two-signal design (sharp synchronized-drop detection to open an event +
	// recovery-to-baseline to close it), built and tested offline. The fleet's
	// return after a gap has that design (ReturnMaxBlockCount); its
	// neighborhood is empty. Until a drop without a gap has it too: sharp
	// events (deploys, drains) are excused by this local median; sustained
	// collapses age out of the lookbacks naturally.
	DegradedMedianBlockCount int64
	// The most blocks excused as the fleet's return after a gap, a third of the
	// hour. The return ends at the first block back at DegradedFraction of the
	// baseline, the median of the DegradedMedianBlockCount newest counts before
	// the gap: it took three blocks on 2026-11-30 and 2026-12-03. The baseline
	// is fixed before the event, so it neither adapts down to the blocks it
	// excuses nor spans a day. A fleet that stays below it has collapsed: past
	// this bound its blocks count, and an hour after the gap the window holds
	// enough of them to be judged. Non-positive excuses no return.
	ReturnMaxBlockCount int64
	// A lookback is judged on at least this share (numerator over denominator)
	// of its blocks, counted over at most JudgeableMaxLookback
	// (judgeableBlockCount). Two thirds of the hour is 40 blocks, the fewest of
	// which two bad ones still pass the hour floor of 0.95. Two thirds of five
	// minutes is 4 blocks, of which two bad ones leave half the draw weight;
	// one bad block of one would leave none. A zero numerator judges on any
	// usable block. The denominator is positive.
	JudgeableBlockNumerator   int64
	JudgeableBlockDenominator int64
	// A longer lookback needs no more blocks than one of this length: two
	// thirds of 12 hours would hold its scores 8 hours after a gap.
	JudgeableMaxLookback time.Duration
	// How far a running window of the client scores advances by rolling before
	// a checkpointed pass re-anchors its sums with a full read of the window,
	// at most twelve hours of blocks. Optional work: a pass beside a long
	// VACUUM, a concurrent index build or a logical backup keeps rolling, and
	// a later one re-anchors. Missing state, another classification and a
	// backward window re-anchor at once, whatever this is, because rolling
	// cannot repair them. Non-positive never re-anchors for age.
	ClientReanchorInterval time.Duration
	// The same for the seven-day network window, whose read is fourteen times
	// longer: 336 reads, 75 minutes on Main on 2026-12-23. The rolling
	// add-on-entry and subtract-on-exit cancel exactly, because a drained
	// block's rows and classification never change, so what is left to repair
	// is the rounding of the stored float sums, and a day of it is far below
	// what a score shows. Non-positive never re-anchors for age.
	NetworkReanchorInterval time.Duration
}

func DefaultClientReliabilitySettings() *ClientReliabilitySettings {
	return &ClientReliabilitySettings{
		DegradedFraction:          0.95,
		DegradedMinBlockCount:     10,
		DegradedMinMedian:         20,
		DegradedMedianBlockCount:  60,
		ReturnMaxBlockCount:       20,
		JudgeableBlockNumerator:   2,
		JudgeableBlockDenominator: 3,
		JudgeableMaxLookback:      time.Hour,
		ClientReanchorInterval:    4 * time.Hour,
		NetworkReanchorInterval:   24 * time.Hour,
	}
}

// The fewest usable blocks a lookback's window is judged on, at least one:
// 4 for five minutes, 40 for an hour and 40 for 12 hours.
func (self *ClientReliabilitySettings) judgeableBlockCount(lookback time.Duration) int64 {
	blockCount := int64(min(lookback, self.JudgeableMaxLookback) / ReliabilityBlockDuration)
	// rounded up
	return max(1, (blockCount*self.JudgeableBlockNumerator+self.JudgeableBlockDenominator-1)/self.JudgeableBlockDenominator)
}

// The excused blocks of a range by the rule that excuses them, each ascending.
// A block can be in both.
type reliabilityExcusedBlocks struct {
	degradedBlockNumbers  []int64
	returningBlockNumbers []int64
}

// Every excused block once, ascending.
func (self *reliabilityExcusedBlocks) blockNumbers() []int64 {
	// never nil: a nil slice binds as SQL NULL, and `block_number = ANY(NULL)`
	// is NULL, so the score queries' `NOT (... = ANY($n))` would filter out
	// every row and wipe every provider score -- the outage this excusal
	// exists to prevent
	blockNumbers := make([]int64, 0, len(self.degradedBlockNumbers)+len(self.returningBlockNumbers))
	blockNumbers = append(blockNumbers, self.degradedBlockNumbers...)
	blockNumbers = append(blockNumbers, self.returningBlockNumbers...)
	slices.Sort(blockNumbers)
	return slices.Compact(blockNumbers)
}

func readReliabilityExcusedBlocks(
	ctx context.Context,
	query server.PgCanQuery,
	minBlockNumber int64,
	maxBlockNumber int64,
	settings *ClientReliabilitySettings,
) *reliabilityExcusedBlocks {
	return &reliabilityExcusedBlocks{
		degradedBlockNumbers:  readReliabilityLocallyDegradedBlocks(ctx, query, minBlockNumber, maxBlockNumber, settings),
		returningBlockNumbers: readReliabilityReturningBlocks(ctx, query, minBlockNumber, maxBlockNumber, settings),
	}
}

// The blocks of [minBlockNumber, maxBlockNumber) below DegradedFraction of
// their own trailing neighborhood's median, where the neighborhood holds
// enough counts of a large enough fleet.
func readReliabilityLocallyDegradedBlocks(
	ctx context.Context,
	query server.PgCanQuery,
	minBlockNumber int64,
	maxBlockNumber int64,
	settings *ClientReliabilitySettings,
) (blockNumbers []int64) {
	result, err := query.Query(
		ctx,
		`
		SELECT candidate.block_number
		FROM client_reliability_block candidate
		CROSS JOIN LATERAL (
			SELECT
				COUNT(*) AS block_count,
				percentile_cont(0.5) WITHIN GROUP (ORDER BY neighborhood.valid_client_count) AS median_valid_client_count
			FROM client_reliability_block neighborhood
			WHERE
				candidate.block_number - ($6::bigint - 1) <= neighborhood.block_number AND
				neighborhood.block_number <= candidate.block_number
		) stat
		WHERE
			$1 <= candidate.block_number AND
			candidate.block_number < $2 AND
			$4 <= stat.block_count AND
			$5 <= stat.median_valid_client_count AND
			candidate.valid_client_count < $3 * stat.median_valid_client_count
		ORDER BY candidate.block_number
		`,
		minBlockNumber,
		maxBlockNumber,
		settings.DegradedFraction,
		settings.DegradedMinBlockCount,
		settings.DegradedMinMedian,
		settings.DegradedMedianBlockCount,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var blockNumber int64
			server.Raise(result.Scan(&blockNumber))
			blockNumbers = append(blockNumbers, blockNumber)
		}
	})
	return
}

// The blocks of [minBlockNumber, maxBlockNumber) that are the fleet's return
// after a gap. The first counted block after a missing one opens the return,
// and the first block back at DegradedFraction of the baseline closes it; the
// blocks before that are excused, at most ReturnMaxBlockCount of them. A gap
// without a baseline, enough counts of a large enough fleet before it, opens
// none. The neighborhood of the first blocks after a long gap is too small for
// a median, so no other rule sees them.
func readReliabilityReturningBlocks(
	ctx context.Context,
	query server.PgCanQuery,
	minBlockNumber int64,
	maxBlockNumber int64,
	settings *ClientReliabilitySettings,
) (blockNumbers []int64) {
	// a return that opened before the range can still hold blocks of it, and a
	// later gap inside a return opens one of its own, hence distinct
	result, err := query.Query(
		ctx,
		`
		SELECT DISTINCT returning_block.block_number
		FROM client_reliability_block first_block
		CROSS JOIN LATERAL (
			SELECT
				COUNT(*) AS block_count,
				percentile_cont(0.5) WITHIN GROUP (ORDER BY before_gap.valid_client_count) AS median_valid_client_count
			FROM (
				SELECT valid_client_count
				FROM client_reliability_block
				WHERE block_number < first_block.block_number
				ORDER BY block_number DESC
				LIMIT $6
			) before_gap
		) baseline
		CROSS JOIN LATERAL (
			SELECT MIN(block_number) AS block_number
			FROM client_reliability_block
			WHERE
				first_block.block_number <= block_number AND
				block_number < first_block.block_number + $7::bigint AND
				$3 * baseline.median_valid_client_count <= valid_client_count
		) recovered
		INNER JOIN client_reliability_block returning_block ON
			first_block.block_number <= returning_block.block_number AND
			returning_block.block_number < first_block.block_number + $7::bigint AND
			(recovered.block_number IS NULL OR returning_block.block_number < recovered.block_number)
		WHERE
			$1::bigint - $7::bigint < first_block.block_number AND
			first_block.block_number < $2 AND
			NOT EXISTS (
				SELECT 1 FROM client_reliability_block
				WHERE block_number = first_block.block_number - 1
			) AND
			$4 <= baseline.block_count AND
			$5 <= baseline.median_valid_client_count AND
			$1 <= returning_block.block_number AND
			returning_block.block_number < $2
		ORDER BY returning_block.block_number
		`,
		minBlockNumber,
		maxBlockNumber,
		settings.DegradedFraction,
		settings.DegradedMinBlockCount,
		settings.DegradedMinMedian,
		settings.DegradedMedianBlockCount,
		settings.ReturnMaxBlockCount,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var blockNumber int64
			server.Raise(result.Scan(&blockNumber))
			blockNumbers = append(blockNumbers, blockNumber)
		}
	})
	return
}

// The covered blocks of [minBlockNumber, maxBlockNumber), ascending: the
// blocks reliabilityCoveredBlockCount counts, except that a block before the
// first coverage range is covered only when the window holds history there
// (pre-rollup history, backfills). An environment whose first drain is inside
// the window holds none, and its earlier blocks are evidence of nothing.
func readReliabilityCoveredBlocks(
	ctx context.Context,
	query server.PgCanQuery,
	minBlockNumber int64,
	maxBlockNumber int64,
) []int64 {
	coveredBlockNumbers := []int64{}
	nextBlockNumber := minBlockNumber
	cover := func(rangeMinBlockNumber int64, rangeMaxBlockNumber int64) {
		for nextBlockNumber = max(nextBlockNumber, rangeMinBlockNumber); nextBlockNumber < min(maxBlockNumber, rangeMaxBlockNumber); nextBlockNumber += 1 {
			coveredBlockNumbers = append(coveredBlockNumbers, nextBlockNumber)
		}
	}

	var firstBlockNumber *int64
	result, err := query.Query(ctx, `SELECT MIN(min_block_number) FROM client_reliability_sync`)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&firstBlockNumber))
		}
	})
	if firstBlockNumber == nil {
		// nothing was ever drained: fixtures and backfills write pg directly
		cover(minBlockNumber, maxBlockNumber)
		return coveredBlockNumbers
	}

	if historyMaxBlockNumber := min(maxBlockNumber, *firstBlockNumber); minBlockNumber < historyMaxBlockNumber {
		hasHistory := false
		result, err := query.Query(
			ctx,
			`
			SELECT 1 FROM client_reliability
			WHERE $1 <= block_number AND block_number < $2
			LIMIT 1
			`,
			minBlockNumber,
			historyMaxBlockNumber,
		)
		server.WithPgResult(result, err, func() {
			hasHistory = result.Next()
		})
		if hasHistory {
			cover(minBlockNumber, historyMaxBlockNumber)
		}
	}

	result, err = query.Query(
		ctx,
		`
		SELECT min_block_number, max_block_number
		FROM client_reliability_sync
		WHERE min_block_number < $2 AND $1 <= max_block_number
		ORDER BY min_block_number
		`,
		minBlockNumber,
		maxBlockNumber,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var rangeMinBlockNumber int64
			var rangeMaxBlockNumber int64
			server.Raise(result.Scan(&rangeMinBlockNumber, &rangeMaxBlockNumber))
			cover(rangeMinBlockNumber, rangeMaxBlockNumber+1)
		}
	})
	return coveredBlockNumbers
}

// One lookback's window, [minBlockNumber, maxBlockNumber), as a score pass
// found it.
type clientReliabilityWindow struct {
	lookbackIndex     int
	lookback          time.Duration
	minBlockNumber    int64
	maxBlockNumber    int64
	coveredBlockCount int64
	excused           *reliabilityExcusedBlocks
	// covered and not excused: the denominator of every weight
	usableBlockCount int64
	// the usable blocks the lookback is judged on at least
	requiredBlockCount int64
	// the blocks still to drain, were they all usable, before the window that
	// ends with them is judged; 0 when this one is
	neededBlockCount int64
}

func readClientReliabilityWindow(
	ctx context.Context,
	query server.PgCanQuery,
	lookbackIndex int,
	lookback time.Duration,
	minBlockNumber int64,
	maxBlockNumber int64,
	settings *ClientReliabilitySettings,
) *clientReliabilityWindow {
	coveredBlockNumbers := readReliabilityCoveredBlocks(ctx, query, minBlockNumber, maxBlockNumber)
	excused := readReliabilityExcusedBlocks(ctx, query, minBlockNumber, maxBlockNumber, settings)
	excusedBlockNumbers := excused.blockNumbers()
	usableBlockNumbers := reliabilityUsableBlocks(coveredBlockNumbers, excusedBlockNumbers)
	requiredBlockCount := settings.judgeableBlockCount(lookback)
	return &clientReliabilityWindow{
		lookbackIndex:      lookbackIndex,
		lookback:           lookback,
		minBlockNumber:     minBlockNumber,
		maxBlockNumber:     maxBlockNumber,
		coveredBlockCount:  int64(len(coveredBlockNumbers)),
		excused:            excused,
		usableBlockCount:   int64(len(usableBlockNumbers)),
		requiredBlockCount: requiredBlockCount,
		neededBlockCount:   reliabilityNeededBlockCount(usableBlockNumbers, minBlockNumber, requiredBlockCount),
	}
}

// The covered blocks that are not excused. Both lists and the result ascend.
func reliabilityUsableBlocks(coveredBlockNumbers []int64, excusedBlockNumbers []int64) []int64 {
	return slices.DeleteFunc(slices.Clone(coveredBlockNumbers), func(blockNumber int64) bool {
		_, found := slices.BinarySearch(excusedBlockNumbers, blockNumber)
		return found
	})
}

// How many blocks a window that starts at minBlockNumber must still take in,
// all usable, before it holds requiredBlockCount usable ones. As many leave it
// at its start, so the blocks before a gap inside the window leave first.
func reliabilityNeededBlockCount(usableBlockNumbers []int64, minBlockNumber int64, requiredBlockCount int64) (neededBlockCount int64) {
	for {
		leftBlockCount, _ := slices.BinarySearch(usableBlockNumbers, minBlockNumber+neededBlockCount)
		if requiredBlockCount <= int64(len(usableBlockNumbers)-leftBlockCount)+neededBlockCount {
			return
		}
		neededBlockCount += 1
	}
}

// The window's published scores stand.
func (self *clientReliabilityWindow) held() bool {
	return self.usableBlockCount < self.requiredBlockCount
}

// The drain never covered a block of the window.
func (self *clientReliabilityWindow) hasGap() bool {
	return self.coveredBlockCount < self.maxBlockNumber-self.minBlockNumber
}

func (self *clientReliabilityWindow) String() string {
	return fmt.Sprintf(
		"lookback %d window [%d, %d): %d usable blocks of %d needed (%d covered, %d degraded, %d returning)",
		self.lookbackIndex,
		self.minBlockNumber,
		self.maxBlockNumber,
		self.usableBlockCount,
		self.requiredBlockCount,
		self.coveredBlockCount,
		len(self.excused.degradedBlockNumbers),
		len(self.excused.returningBlockNumbers),
	)
}

// What one client score pass found, for the task that runs it and the metrics.
type ClientReliabilityPass struct {
	windows []*clientReliabilityWindow
}

// The pass held a lookback, or judged the hour across a gap. Either way its
// scores are worth refreshing before long unrelated work.
func (self *ClientReliabilityPass) Disrupted() bool {
	return slices.ContainsFunc(self.windows, func(window *clientReliabilityWindow) bool {
		return window.held() || window.lookbackIndex == providerReliabilityWitnessLookbackIndex && window.hasGap()
	})
}

// A block can no longer change two blocks after its start, and the rollup,
// which runs every minute, drains it within one more
// (RollupClientReliabilityStats).
const reliabilityDrainBlockCount = 3

// When the first held lookback can be judged: the blocks it needs have
// drained. Zero when none is held. The blocks are taken as usable; a pass that
// finds otherwise holds again and asks again.
func (self *ClientReliabilityPass) JudgeableTime() (judgeableTime time.Time) {
	for _, window := range self.windows {
		if !window.held() {
			continue
		}
		windowTime := reliabilityBlockTime(window.maxBlockNumber - 1 + window.neededBlockCount + reliabilityDrainBlockCount)
		if judgeableTime.IsZero() || windowTime.Before(judgeableTime) {
			judgeableTime = windowTime
		}
	}
	return
}

// What the last score pass of this process found and did. A pass runs on
// whichever taskworker claims it, so the newest pass timestamp names the
// process whose numbers are current.
var (
	clientReliabilityWindowBlocksGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "urnetwork_client_reliability_window_blocks",
		Help: "Blocks of each client reliability lookback's window at this process's last score pass, by kind: window (its width), covered (drained), degraded (excused, a sharp drop of the fleet), returning (excused, the fleet's return after a gap), usable (covered and not excused, the denominator of every weight) and required (the usable blocks it is judged on at least)",
	}, []string{"lookback", "kind"})
	clientReliabilityWindowHeldGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "urnetwork_client_reliability_window_held",
		Help: "1 when this process's last score pass held the lookback's published scores because its window had too few usable blocks to judge, else 0",
	}, []string{"lookback"})
	clientReliabilityWindowPassesCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_client_reliability_window_passes_total",
		Help: "Client reliability score passes by lookback and outcome: published, or held (the published scores stand)",
	}, []string{"lookback", "outcome"})
	clientReliabilityPassTimestampGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "urnetwork_client_reliability_pass_timestamp_seconds",
		Help: "Unix time of this process's last client reliability score pass",
	})
)

const (
	clientReliabilityOutcomePublished = "published"
	clientReliabilityOutcomeHeld      = "held"
)

// The lookback as a label: 5m, 1h, 12h.
func clientReliabilityLookbackLabel(lookback time.Duration) string {
	if lookback%time.Hour == 0 {
		return fmt.Sprintf("%dh", lookback/time.Hour)
	}
	return strings.TrimSuffix(lookback.String(), "0s")
}

func init() {
	for _, lookback := range ClientLookbacks {
		for _, outcome := range []string{clientReliabilityOutcomePublished, clientReliabilityOutcomeHeld} {
			clientReliabilityWindowPassesCounter.WithLabelValues(clientReliabilityLookbackLabel(lookback), outcome)
		}
	}
	prometheus.MustRegister(
		clientReliabilityWindowBlocksGauge,
		clientReliabilityWindowHeldGauge,
		clientReliabilityWindowPassesCounter,
		clientReliabilityPassTimestampGauge,
	)
}

// Publishes the numbers of a committed pass.
func recordClientReliabilityPass(pass *ClientReliabilityPass, passTime time.Time) {
	for _, window := range pass.windows {
		label := clientReliabilityLookbackLabel(window.lookback)
		for kind, blockCount := range map[string]int64{
			"window":    window.maxBlockNumber - window.minBlockNumber,
			"covered":   window.coveredBlockCount,
			"degraded":  int64(len(window.excused.degradedBlockNumbers)),
			"returning": int64(len(window.excused.returningBlockNumbers)),
			"usable":    window.usableBlockCount,
			"required":  window.requiredBlockCount,
		} {
			clientReliabilityWindowBlocksGauge.WithLabelValues(label, kind).Set(float64(blockCount))
		}
		held, outcome := 0.0, clientReliabilityOutcomePublished
		if window.held() {
			held, outcome = 1.0, clientReliabilityOutcomeHeld
		}
		clientReliabilityWindowHeldGauge.WithLabelValues(label).Set(held)
		clientReliabilityWindowPassesCounter.WithLabelValues(label, outcome).Inc()
	}
	clientReliabilityPassTimestampGauge.Set(float64(passTime.Unix()))
}
