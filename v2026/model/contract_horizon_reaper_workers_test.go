// The contract horizon reaper's workers, pure: their ranges split the ids
// exactly, a worker takes only its range's ids from a window, a cursor splits
// and joins without passing over a contract, and one worker's cursor is the
// single pass's.
package model

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// A contract id minted at the millisecond of at whose last byte, which names
// its worker's range, is lastByte.
func horizonTestRangeContractId(at time.Time, lastByte byte) server.Id {
	contractId := horizonTestContractId(at)
	contractId[contractHorizonRangeByte] = lastByte
	return contractId
}

// Pure: the ranges of any count of workers split the values of the ids' last
// byte exactly, each value in one range, and their widths differ by at most
// one.
func TestContractHorizonRangesSplitTheIds(t *testing.T) {
	for _, workers := range []int{1, 2, 3, 4, 5, 7, 8, 255, 256} {
		ranges := newContractHorizonRanges(workers)
		if len(ranges) != workers || !contractHorizonRangesSplitIds(ranges) {
			t.Fatalf("%d workers: ranges %v do not split the ids", workers, ranges)
		}
		narrowest, widest := contractHorizonRangeValues, 0
		for _, contractHorizonRange := range ranges {
			narrowest = min(narrowest, contractHorizonRange.High-contractHorizonRange.Low)
			widest = max(widest, contractHorizonRange.High-contractHorizonRange.Low)
		}
		if 1 < widest-narrowest {
			t.Errorf("%d workers: widths from %d to %d", workers, narrowest, widest)
		}
		var contractId server.Id
		for value := range contractHorizonRangeValues {
			contractId[contractHorizonRangeByte] = byte(value)
			owners := 0
			for _, contractHorizonRange := range ranges {
				if contractHorizonRange.contains(contractId) {
					owners += 1
				}
			}
			if owners != 1 {
				t.Fatalf("%d workers: last byte %d is in %d ranges", workers, value, owners)
			}
		}
	}
	if ranges := newContractHorizonRanges(2); ranges[0].Low != 0 || ranges[0].High != 128 || ranges[1].Low != 128 || ranges[1].High != 256 {
		t.Fatal("two workers do not split the ids at 128", ranges)
	}
	if !newContractHorizonRanges(1)[0].all() || newContractHorizonRanges(2)[1].all() {
		t.Fatal("only one worker's range is every id")
	}
	for _, ranges := range [][]ContractHorizonRange{
		nil,
		{{Low: 0, High: 128}},
		{{Low: 0, High: 128}, {Low: 129, High: 256}},
		{{Low: 0, High: 130}, {Low: 128, High: 256}},
		{{Low: 0, High: 0}, {Low: 0, High: 256}},
		{{Low: 128, High: 256}, {Low: 0, High: 128}},
	} {
		if contractHorizonRangesSplitIds(ranges) {
			t.Errorf("ranges %v with a gap, an overlap, an empty range or out of order split the ids", ranges)
		}
	}
}

// Pure: a worker takes only its range's ids from a window, in id order and at
// most a batch, and moves past the last one it took when the window held more
// of its range, or past the whole window when it held no more. One worker
// takes the whole window, as the single pass does.
func TestContractHorizonRangeTakesOnlyItsIds(t *testing.T) {
	at := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC)
	lastBytes := []byte{0x01, 0x81, 0x02, 0x82, 0x03, 0x83, 0x04, 0x84, 0x05, 0x85}
	window := make([]server.Id, len(lastBytes))
	for i, lastByte := range lastBytes {
		window[i] = horizonTestRangeContractId(at.Add(time.Duration(i)*time.Second), lastByte)
	}
	low := ContractHorizonRange{Low: 0, High: 128}
	high := ContractHorizonRange{Low: 128, High: 256}
	for _, sample := range []struct {
		name      string
		take      ContractHorizonRange
		batchSize int
		want      []int
		last      int
	}{
		{name: "a full batch with more of the range after it", take: low, batchSize: 3, want: []int{0, 2, 4}, last: 4},
		{name: "a full batch at the range's last id", take: low, batchSize: 4, want: []int{0, 2, 4, 6}, last: 6},
		{name: "every id of the range", take: low, batchSize: 5, want: []int{0, 2, 4, 6, 8}, last: 9},
		{name: "less than a batch", take: high, batchSize: 10, want: []int{1, 3, 5, 7, 9}, last: 9},
		{name: "one worker", take: ContractHorizonRange{Low: 0, High: 256}, batchSize: 10, want: []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, last: 9},
	} {
		contractIds, lastId := sample.take.take(window, sample.batchSize)
		want := make([]server.Id, len(sample.want))
		for i, index := range sample.want {
			want[i] = window[index]
		}
		if !slices.Equal(contractIds, want) || lastId != window[sample.last] {
			t.Errorf("%s: took %v moving past %s, want %v moving past %s", sample.name, contractIds, lastId, want, window[sample.last])
		}
		for _, contractId := range contractIds {
			if !sample.take.contains(contractId) {
				t.Errorf("%s: took %s of another range", sample.name, contractId)
			}
		}
	}
	others := []server.Id{window[1], window[3]}
	if contractIds, lastId := low.take(others, 5); len(contractIds) != 0 || lastId != window[3] {
		t.Fatalf("a window of other ranges' ids took %v, or does not move past it: %s", contractIds, lastId)
	}
}

// Pure: a worker's window is its batch over its share of the ids, so that it
// holds about a batch of its range; one worker's window is its batch.
func TestContractHorizonRangeWindowHoldsABatch(t *testing.T) {
	for _, sample := range []struct {
		contractHorizonRange ContractHorizonRange
		want                 int
	}{
		{contractHorizonRange: ContractHorizonRange{Low: 0, High: 256}, want: 2000},
		{contractHorizonRange: ContractHorizonRange{Low: 0, High: 128}, want: 4000},
		{contractHorizonRange: ContractHorizonRange{Low: 128, High: 256}, want: 4000},
		// 2000 x 256 / 85, rounded up
		{contractHorizonRange: ContractHorizonRange{Low: 0, High: 85}, want: 6024},
		{contractHorizonRange: ContractHorizonRange{Low: 170, High: 256}, want: 5954},
		{contractHorizonRange: ContractHorizonRange{Low: 64, High: 128}, want: 8000},
	} {
		if got := sample.contractHorizonRange.windowSize(2000); got != sample.want {
			t.Errorf("range %v: window %d, want %d", sample.contractHorizonRange, got, sample.want)
		}
	}
}

// Pure: with one worker the pass is the single pass: a cursor a build from
// before 2026-11-28 stored is its one range of every id, and the cursor it
// hands on is byte for byte the cursor of before, with no ranges.
func TestContractHorizonOneWorkerCursorIsTheSinglePass(t *testing.T) {
	now := time.Date(2026, time.November, 28, 3, 0, 0, 0, time.UTC)
	stored := ContractHorizonCursor{
		ContractId:          horizonTestContractId(time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)),
		PassStartTime:       time.Date(2026, time.November, 22, 23, 11, 0, 0, time.UTC),
		BatchSize:           1500,
		SkippedReasonCounts: map[string]int64{contractHorizonProtectedRecentClose: 3, contractHorizonProtectedPaymentReview: 2},
		ZeroByteContractId:  horizonTestContractId(time.Date(2026, time.November, 19, 0, 0, 0, 0, time.UTC)),
		ZeroByteBatchSize:   1000,
	}
	before, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	ranges := stored.rangesFor(1, now)
	if len(ranges) != 1 || !ranges[0].all() || ranges[0].ContractId != stored.ContractId || !ranges[0].PassStartTime.Equal(stored.PassStartTime) ||
		ranges[0].BatchSize != stored.BatchSize || !maps.Equal(ranges[0].SkippedReasonCounts, stored.SkippedReasonCounts) {
		t.Fatalf("one worker's range is not the single pass: %+v", ranges)
	}
	handedOn, err := json.Marshal(stored.withRanges(ranges))
	if err != nil {
		t.Fatal(err)
	}
	if string(handedOn) != string(before) {
		t.Fatalf("one worker hands on %s, the single pass %s", handedOn, before)
	}
	var fields map[string]any
	if err := json.Unmarshal(handedOn, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["ranges"]; ok {
		t.Fatal("one worker's cursor carries ranges", fields)
	}
	if ranges[0].SkippedReasonCounts[contractHorizonProtectedRecentClose] = 9; stored.SkippedReasonCounts[contractHorizonProtectedRecentClose] != 3 {
		t.Fatal("the range shares the cursor's counts")
	}

	// a cursor before its first run starts its pass now
	fresh := ContractHorizonCursor{}.rangesFor(1, now)
	if len(fresh) != 1 || fresh[0].ContractId != (server.Id{}) || !fresh[0].PassStartTime.Equal(now) {
		t.Fatalf("a new cursor's range does not start at the oldest contract now: %+v", fresh)
	}
}

// Pure: a new count of workers splits the pass so that no contract is passed
// over: each new range starts at the earliest position, the earliest pass
// start and the smallest batch size of the ranges it overlaps, and the kept
// counts split in proportion to the overlap and keep their sums. The cursor
// that hands several ranges on reads, for a build from before, as the earliest
// of them, and ranges that do not split the ids read as that.
func TestContractHorizonCursorSplitPassesOverNothing(t *testing.T) {
	now := time.Date(2026, time.November, 28, 3, 0, 0, 0, time.UTC)
	// one id for each day, minted once
	dayIds := map[int]server.Id{}
	at := func(day int) server.Id {
		if _, ok := dayIds[day]; !ok {
			dayIds[day] = horizonTestContractId(time.Date(2026, time.October, day, 0, 0, 0, 0, time.UTC))
		}
		return dayIds[day]
	}
	sum := func(ranges []ContractHorizonRange) map[string]int64 {
		total := map[string]int64{}
		for _, contractHorizonRange := range ranges {
			for reason, count := range contractHorizonRange.SkippedReasonCounts {
				total[reason] += count
			}
		}
		return total
	}
	counts := map[string]int64{contractHorizonProtectedRecentClose: 7, contractHorizonProtectedPaymentReview: 3}

	// one worker to two: both start where the single pass is
	single := ContractHorizonCursor{ContractId: at(10), PassStartTime: now.Add(-48 * time.Hour), BatchSize: 1500, SkippedReasonCounts: counts}
	two := single.rangesFor(2, now)
	if len(two) != 2 || !contractHorizonRangesSplitIds(two) || !maps.Equal(sum(two), counts) {
		t.Fatalf("two ranges from one: %+v", two)
	}
	for _, contractHorizonRange := range two {
		if contractHorizonRange.ContractId != at(10) || !contractHorizonRange.PassStartTime.Equal(single.PassStartTime) || contractHorizonRange.BatchSize != 1500 {
			t.Fatalf("a range does not start where the single pass is: %+v", contractHorizonRange)
		}
	}

	// two apart, as their workers moved
	two[0].ContractId, two[0].PassStartTime, two[0].BatchSize = at(12), now.Add(-time.Hour), 2000
	two[1].ContractId, two[1].PassStartTime, two[1].BatchSize = at(11), now.Add(-30*time.Hour), 1000
	handedOn := single.withRanges(two)
	if len(handedOn.Ranges) != 2 || handedOn.ContractId != at(11) || !handedOn.PassStartTime.Equal(now.Add(-30*time.Hour)) ||
		handedOn.BatchSize != 2000 || !maps.Equal(handedOn.SkippedReasonCounts, counts) {
		t.Fatalf("two ranges do not hand on the earliest of them for a build from before: %+v", handedOn)
	}

	// back to one: the earliest of both
	one := handedOn.rangesFor(1, now)
	if len(one) != 1 || !one[0].all() || one[0].ContractId != at(11) || !one[0].PassStartTime.Equal(now.Add(-30*time.Hour)) ||
		one[0].BatchSize != 1000 || !maps.Equal(one[0].SkippedReasonCounts, counts) {
		t.Fatalf("one range from two: %+v", one)
	}
	if joined := handedOn.withRanges(one); joined.Ranges != nil || joined.ContractId != at(11) {
		t.Fatalf("one range does not hand on the single pass's cursor: %+v", joined)
	}

	// two to three: the middle range overlaps both
	three := handedOn.rangesFor(3, now)
	if len(three) != 3 || !contractHorizonRangesSplitIds(three) || !maps.Equal(sum(three), counts) {
		t.Fatalf("three ranges from two: %+v", three)
	}
	if three[0].ContractId != at(12) || three[1].ContractId != at(11) || three[2].ContractId != at(11) {
		t.Fatalf("a new range starts past where an old range it overlaps is: %+v", three)
	}
	if !three[0].PassStartTime.Equal(now.Add(-time.Hour)) || !three[1].PassStartTime.Equal(now.Add(-30*time.Hour)) ||
		three[0].BatchSize != 2000 || three[1].BatchSize != 1000 {
		t.Fatalf("a new range's pass start or batch size is not the earliest or smallest of its old ranges: %+v", three)
	}
	// the old first range's counts went 85:43 to the first two
	if three[0].SkippedReasonCounts[contractHorizonProtectedRecentClose]+three[1].SkippedReasonCounts[contractHorizonProtectedRecentClose]+
		three[2].SkippedReasonCounts[contractHorizonProtectedRecentClose] != 7 {
		t.Fatalf("the counts do not keep their sum: %+v", three)
	}
	for _, contractHorizonRange := range three {
		for reason, count := range contractHorizonRange.SkippedReasonCounts {
			if count < 0 {
				t.Fatalf("range %v counts %d %s", contractHorizonRange, count, reason)
			}
		}
	}

	// three to two
	back := single.withRanges(three).rangesFor(2, now)
	if len(back) != 2 || back[0].ContractId != at(11) || back[1].ContractId != at(11) || !maps.Equal(sum(back), counts) {
		t.Fatalf("two ranges from three: %+v", back)
	}

	// stored ranges that do not split the ids count as the cursor's fields
	broken := handedOn
	broken.Ranges = []ContractHorizonRange{{Low: 0, High: 100, ContractId: at(20)}, {Low: 128, High: 256, ContractId: at(21)}}
	if ranges := broken.rangesFor(2, now); ranges[0].ContractId != at(11) || ranges[1].ContractId != at(11) {
		t.Fatalf("ranges with a gap were not read as the cursor's earliest fields: %+v", ranges)
	}
	// the run's split never changes the cursor it was given
	if handedOn.Ranges[0].ContractId != at(12) || !maps.Equal(handedOn.SkippedReasonCounts, counts) || !maps.Equal(counts, map[string]int64{
		contractHorizonProtectedRecentClose: 7, contractHorizonProtectedPaymentReview: 3}) {
		t.Fatal("splitting changed the cursor or its counts", handedOn, counts)
	}
}

// Pure: several ranges round trip through the task args, and a build from
// before 2026-11-28, which knows no ranges, reads the cursor at the earliest
// range's position and pass start, so it passes over nothing.
func TestContractHorizonCursorRangesRoundTrip(t *testing.T) {
	now := time.Date(2026, time.November, 28, 3, 0, 0, 0, time.UTC)
	ranges := newContractHorizonRanges(2)
	ranges[0].ContractId, ranges[0].PassStartTime, ranges[0].BatchSize = horizonTestContractId(now.Add(-20*24*time.Hour)), now.Add(-time.Hour), 2000
	ranges[0].SkippedReasonCounts = map[string]int64{contractHorizonProtectedUnsettled: 4}
	ranges[1].ContractId, ranges[1].PassStartTime, ranges[1].BatchSize = horizonTestContractId(now.Add(-21*24*time.Hour)), now.Add(-2*time.Hour), 1500
	cursor := ContractHorizonCursor{ZeroByteContractId: horizonTestContractId(now.Add(-9 * 24 * time.Hour))}.withRanges(ranges)
	args, err := json.Marshal(cursor)
	if err != nil {
		t.Fatal(err)
	}
	var read ContractHorizonCursor
	if err := json.Unmarshal(args, &read); err != nil {
		t.Fatal(err)
	}
	if len(read.Ranges) != 2 || read.ZeroByteContractId != cursor.ZeroByteContractId {
		t.Fatalf("the ranges did not round trip: %s", args)
	}
	for i := range ranges {
		if read.Ranges[i].Low != ranges[i].Low || read.Ranges[i].High != ranges[i].High || read.Ranges[i].ContractId != ranges[i].ContractId ||
			!read.Ranges[i].PassStartTime.Equal(ranges[i].PassStartTime) || read.Ranges[i].BatchSize != ranges[i].BatchSize ||
			!maps.Equal(read.Ranges[i].SkippedReasonCounts, ranges[i].SkippedReasonCounts) {
			t.Fatalf("range %d read as %+v, was %+v", i, read.Ranges[i], ranges[i])
		}
	}
	// the cursor of before, field for field
	var earlier struct {
		ContractId          server.Id        `json:"contract_id"`
		PassStartTime       time.Time        `json:"pass_start_time,omitzero"`
		BatchSize           int              `json:"batch_size,omitempty"`
		SkippedReasonCounts map[string]int64 `json:"skipped_reason_counts,omitempty"`
		ZeroByteContractId  server.Id        `json:"zero_byte_contract_id,omitzero"`
	}
	if err := json.Unmarshal(args, &earlier); err != nil {
		t.Fatal(err)
	}
	if earlier.ContractId != ranges[1].ContractId || !earlier.PassStartTime.Equal(now.Add(-2*time.Hour)) || earlier.BatchSize != 2000 ||
		!maps.Equal(earlier.SkippedReasonCounts, ranges[0].SkippedReasonCounts) || earlier.ZeroByteContractId != cursor.ZeroByteContractId {
		t.Fatalf("a build from before reads the cursor past a range's position: %+v", earlier)
	}
}

// Pure: the control sets the count of workers from one to the code's most;
// absent, the code's default, four; a value that does not parse is one, the
// narrowest.
func TestNarrowContractHorizonControlWorkers(t *testing.T) {
	settings := DefaultContractHorizonSettings()
	if settings.Workers != 4 || settings.MaxWorkers != 4 {
		t.Fatal("the code's workers are not four, at most four", settings.Workers, settings.MaxWorkers)
	}
	for _, sample := range []struct {
		name    string
		fields  map[string]string
		mutate  func(*ContractHorizonSettings)
		workers int
	}{
		{name: "absent", fields: map[string]string{}, workers: 4},
		{name: "control without workers", fields: map[string]string{"mode": "on"}, workers: 4},
		{name: "one, the single pass", fields: map[string]string{"workers": "1"}, workers: 1},
		{name: "three", fields: map[string]string{"workers": " 3 "}, workers: 3},
		{name: "the most", fields: map[string]string{"workers": "4"}, workers: 4},
		{name: "past the most", fields: map[string]string{"workers": "64"}, workers: 4},
		{name: "zero", fields: map[string]string{"workers": "0"}, workers: 1},
		{name: "negative", fields: map[string]string{"workers": "-2"}, workers: 1},
		{name: "unparsable is one", fields: map[string]string{"workers": "two"}, workers: 1},
		{name: "a code default of none is one", fields: map[string]string{}, mutate: func(s *ContractHorizonSettings) { s.Workers = 0 }, workers: 1},
		{name: "a code most past the byte's values", fields: map[string]string{"workers": "1000"}, mutate: func(s *ContractHorizonSettings) { s.MaxWorkers = 1000 }, workers: 256},
		{name: "a code most of none is one", fields: map[string]string{"workers": "3"}, mutate: func(s *ContractHorizonSettings) { s.MaxWorkers = 0 }, workers: 1},
	} {
		sampleSettings := *settings
		if sample.mutate != nil {
			sample.mutate(&sampleSettings)
		}
		if control := NarrowContractHorizonControl(sample.fields, &sampleSettings); control.Workers != sample.workers {
			t.Errorf("%s: %d workers, want %d", sample.name, control.Workers, sample.workers)
		}
	}
}

// Pure: the run publishes each worker's range and the pass of them all: the
// earliest position, so the largest lag; the latest pass start, so any
// range's new pass shows; and the sums of the kept counts. A range that has
// read nothing yet leaves the pass's position as it was, and a run with fewer
// workers drops the gauges of the others.
func TestContractHorizonRunPublishesEveryRange(t *testing.T) {
	now := time.Date(2026, time.November, 28, 3, 0, 0, 0, time.UTC)
	reaper := &contractHorizonReaper{settings: DefaultContractHorizonSettings(), now: now}
	reaper.setHorizon(18 * 24 * time.Hour)
	worker := func(index int, metric string) float64 {
		label := []string{"0", "1", "2"}[index]
		switch metric {
		case "cursor":
			return testutil.ToFloat64(contractHorizonWorkerCursorGauge.WithLabelValues(label))
		case "lag":
			return testutil.ToFloat64(contractHorizonWorkerLagGauge.WithLabelValues(label))
		case "pass_start":
			return testutil.ToFloat64(contractHorizonWorkerPassStartGauge.WithLabelValues(label))
		default:
			return testutil.ToFloat64(contractHorizonWorkerPassSkippedGauge.WithLabelValues(label))
		}
	}

	three := newContractHorizonRun(newContractHorizonRanges(3))
	three.observeRanges()
	if testutil.CollectAndCount(contractHorizonWorkerPassStartGauge) != 3 {
		t.Fatal("three workers do not publish three passes")
	}

	ranges := newContractHorizonRanges(2)
	ranges[0].ContractId, ranges[0].PassStartTime = horizonTestContractId(now.Add(-19*24*time.Hour)), now.Add(-time.Hour)
	ranges[0].SkippedReasonCounts = map[string]int64{contractHorizonProtectedUnsettled: 4}
	ranges[1].ContractId, ranges[1].PassStartTime = horizonTestContractId(now.Add(-20*24*time.Hour)), now.Add(-2*time.Hour)
	ranges[1].SkippedReasonCounts = map[string]int64{contractHorizonProtectedUnsettled: 1, contractHorizonProtectedRecentClose: 2}
	run := newContractHorizonRun(ranges)
	run.observeRanges()
	if testutil.ToFloat64(contractHorizonWorkersGauge) != 2 || testutil.CollectAndCount(contractHorizonWorkerPassStartGauge) != 2 {
		t.Fatal("two workers do not drop the third's gauges", testutil.CollectAndCount(contractHorizonWorkerPassStartGauge))
	}
	if testutil.ToFloat64(contractHorizonPassStartGauge) != float64(now.Add(-time.Hour).Unix()) ||
		testutil.ToFloat64(contractHorizonPassSkippedGauge.WithLabelValues(contractHorizonProtectedUnsettled)) != 5 ||
		testutil.ToFloat64(contractHorizonPassSkippedGauge.WithLabelValues(contractHorizonProtectedRecentClose)) != 2 {
		t.Fatal("the pass is not the latest start and the summed counts")
	}
	if worker(0, "pass_start") != float64(now.Add(-time.Hour).Unix()) || worker(1, "pass_start") != float64(now.Add(-2*time.Hour).Unix()) ||
		worker(0, "skipped") != 4 || worker(1, "skipped") != 3 {
		t.Fatal("a worker's pass is not its own")
	}

	run.observeHorizon(0, reaper)
	cursorTime := server.ContractIdTime(ranges[1].ContractId)
	if testutil.ToFloat64(contractHorizonCursorGauge) != float64(cursorTime.Unix()) ||
		testutil.ToFloat64(contractHorizonLagGauge) != reaper.horizonTime.Sub(cursorTime).Seconds() ||
		testutil.ToFloat64(contractHorizonHorizonSecondsGauge) != (18*24*time.Hour).Seconds() {
		t.Fatal("the pass's position is not the earliest range's", testutil.ToFloat64(contractHorizonLagGauge))
	}
	if worker(0, "lag") != reaper.horizonTime.Sub(server.ContractIdTime(ranges[0].ContractId)).Seconds() {
		t.Fatal("the first worker's lag is not its own")
	}

	// the second range moves ahead of the first
	ranges[1].ContractId = horizonTestContractId(now.Add(-18*24*time.Hour - 3*time.Hour))
	run.observeCursor(1, ranges[1], reaper.horizonTime)
	cursorTime = server.ContractIdTime(ranges[0].ContractId)
	if testutil.ToFloat64(contractHorizonCursorGauge) != float64(cursorTime.Unix()) || worker(1, "lag") != (3*time.Hour).Seconds() {
		t.Fatal("the pass's position did not follow the earliest range", worker(1, "lag"))
	}

	// the first range starts a new pass: the pass's start shows it, and its
	// position stays until the range reads again
	restarted := ranges[0].startPass(now)
	run.observePass(0, restarted)
	run.observeCursor(0, restarted, reaper.horizonTime)
	if testutil.ToFloat64(contractHorizonPassStartGauge) != float64(now.Unix()) ||
		testutil.ToFloat64(contractHorizonPassSkippedGauge.WithLabelValues(contractHorizonProtectedUnsettled)) != 1 ||
		testutil.ToFloat64(contractHorizonCursorGauge) != float64(cursorTime.Unix()) {
		t.Fatal("a range's new pass does not show, or moved the pass's position")
	}
}
