// The contract horizon reaper's workers (owner, 2026-11-28: "Parallel reaper
// + 12-07 fallback"). One worker deleted about 1,270 contracts a second while
// Main minted about 1,640, so the pass fell further behind its horizon every
// day and edge-2's disk did not settle. Most of a batch's time is the
// contracts delete, its per-row usage archive capture and its per-statement
// escrow revision trigger, about a core of edge-2 and no row that a batch of
// other contracts touches, so the pass splits into workers that delete side by
// side.
//
// A worker owns the contracts whose id's last byte falls in its range:
// [256k/n, 256(k+1)/n) for worker k of n. Every id draws that byte at random
// (connect.NewId), so each range holds its share of every millisecond's
// contracts, and every worker has work for as long as the pass has: also at
// the horizon, where the contracts that come due each minute split the same
// way. A split by mint time would leave one worker reading once the pass
// reached the horizon, and the inflow there is more than one worker deletes.
//
// Each worker reads the primary key from its own position, as the single pass
// does: a window of its share's size, of which it takes the ids of its range,
// and moves past the rest. It then reads, locks, checks and deletes those in
// its own batch transaction with every rule of the single pass
// (contract_horizon_reaper.go): the contract and sweep locks with SKIP LOCKED,
// the open, unresolved, recent close, unsettled, payment hold, payment
// incomplete, payment recent, block points and payment review checks, the
// horizon's floor that keeps the SN25 epochs' contracts, the archive capture,
// the batch size and its adaptation, the statement and lock bounds, and the
// short read committed transaction. Each reads at its share of the rate, and
// starts its own range's pass over, its rescan, when that pass reached the
// horizon a RescanInterval after it began.
//
// The workers of a run are goroutines of the one task run that holds the chain
// (remove_contracts_past_horizon), so the ranges of a run never overlap, never
// change while it runs, and no two runs read a range at once. A worker's
// failed batch, such as a lock timeout, an unreadable control, the mode off
// and a new count of workers stop every worker once its batch in flight
// commits, and the run hands each range's last committed position on, also to
// a failed run's retry; a canceled run's batches in flight roll back. A run
// that dies with its process hands nothing on, and the next claim reads again
// from the positions that run began with, where it finds nothing more to
// delete in what it already deleted. A new count of workers splits the pass
// anew at the next run's start: each new range starts at the earliest
// position, the earliest pass start and the smallest batch size of the ranges
// it overlaps, so it passes over no contract one of them left unread, and
// takes its share of their kept counts.
//
// The zero-byte pass stays one pass over every id, which the first worker
// reads between its own batches, as before.
package model

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The byte of a contract id whose value names its worker's range, the last,
// which every id draws at random (connect.NewId), and its count of values.
const (
	contractHorizonRangeByte   = 15
	contractHorizonRangeValues = 256
)

// One worker's part of the horizon's pass: the contract ids whose last byte is
// in [Low, High), and where the range's pass is.
type ContractHorizonRange struct {
	Low  int `json:"low"`
	High int `json:"high"`
	// The last contract id the range's pass moved past. The zero id starts it
	// at the oldest contract.
	ContractId server.Id `json:"contract_id"`
	// When the range's pass started.
	PassStartTime time.Time `json:"pass_start_time,omitzero"`
	// The range's adaptive batch size. Zero starts at the control's.
	BatchSize int `json:"batch_size,omitempty"`
	// Contracts of the range the pass moved past and kept, by reason: each
	// waits for the range's next pass.
	SkippedReasonCounts map[string]int64 `json:"skipped_reason_counts,omitempty"`
}

// The range of every id, the single pass's.
func (self ContractHorizonRange) all() bool {
	return self.Low <= 0 && contractHorizonRangeValues <= self.High
}

func (self ContractHorizonRange) contains(contractId server.Id) bool {
	value := int(contractId[contractHorizonRangeByte])
	return self.Low <= value && value < self.High
}

// Ids a window reads for a batch of batchSize of the range: batchSize over the
// range's share of the ids, so that the window holds about batchSize of it.
// batchSize for the range of every id.
func (self ContractHorizonRange) windowSize(batchSize int) int {
	width := max(1, self.High-self.Low)
	return (batchSize*contractHorizonRangeValues + width - 1) / width
}

// The range's ids of a window's, in id order and at most batchSize, and the id
// the range's pass moves past: the last taken, or the window's last when the
// window held no more of the range. Pure.
func (self ContractHorizonRange) take(windowIds []server.Id, batchSize int) (contractIds []server.Id, lastId server.Id) {
	lastId = windowIds[len(windowIds)-1]
	if self.all() && len(windowIds) <= batchSize {
		// one worker takes the whole window, as the single pass does
		return windowIds, lastId
	}
	contractIds = make([]server.Id, 0, min(batchSize, len(windowIds)))
	for _, contractId := range windowIds {
		if !self.contains(contractId) {
			continue
		}
		if len(contractIds) == batchSize {
			// the rest of the window is the next batch's
			return contractIds, contractIds[len(contractIds)-1]
		}
		contractIds = append(contractIds, contractId)
	}
	return contractIds, lastId
}

// A new pass of the range at the oldest contract, keeping its batch size.
func (self ContractHorizonRange) startPass(now time.Time) ContractHorizonRange {
	return ContractHorizonRange{
		Low:           self.Low,
		High:          self.High,
		PassStartTime: now.UTC(),
		BatchSize:     self.BatchSize,
	}
}

// Adds the contracts one committed batch kept, by reason.
func (self *ContractHorizonRange) addSkipped(protected map[string]int64) {
	self.SkippedReasonCounts = addContractHorizonSkippedCounts(self.SkippedReasonCounts, protected)
}

func (self ContractHorizonRange) clone() ContractHorizonRange {
	self.SkippedReasonCounts = maps.Clone(self.SkippedReasonCounts)
	return self
}

// counts with the positive counts of added, by reason: a new map when counts
// is nil and added has one. Pure but for counts, which it adds into.
func addContractHorizonSkippedCounts(counts map[string]int64, added map[string]int64) map[string]int64 {
	for reason, count := range added {
		if count <= 0 {
			continue
		}
		if counts == nil {
			counts = map[string]int64{}
		}
		counts[reason] += count
	}
	return counts
}

func cloneContractHorizonRanges(ranges []ContractHorizonRange) []ContractHorizonRange {
	if ranges == nil {
		return nil
	}
	cloned := make([]ContractHorizonRange, len(ranges))
	for i, contractHorizonRange := range ranges {
		cloned[i] = contractHorizonRange.clone()
	}
	return cloned
}

// The ranges of n workers, by their bounds only: worker k reads the ids whose
// last byte is in [256k/n, 256(k+1)/n). Pure.
func newContractHorizonRanges(workers int) []ContractHorizonRange {
	ranges := make([]ContractHorizonRange, workers)
	for k := range ranges {
		ranges[k] = ContractHorizonRange{
			Low:  k * contractHorizonRangeValues / workers,
			High: (k + 1) * contractHorizonRangeValues / workers,
		}
	}
	return ranges
}

// The ranges split the ids exactly: in order, each nonempty, from the first
// value to past the last, with no gap and no overlap. Pure.
func contractHorizonRangesSplitIds(ranges []ContractHorizonRange) bool {
	if len(ranges) == 0 || ranges[0].Low != 0 || ranges[len(ranges)-1].High != contractHorizonRangeValues {
		return false
	}
	for i, contractHorizonRange := range ranges {
		if contractHorizonRange.High <= contractHorizonRange.Low {
			return false
		}
		if 0 < i && ranges[i-1].High != contractHorizonRange.Low {
			return false
		}
	}
	return true
}

// The cursor's ranges as stored, or the one range of every id from its fields
// when it has none, as a cursor of one worker or of a build from before
// 2026-11-28. A range without a pass start starts its pass now, as the single
// pass does. Ranges that do not split the ids exactly, which no build writes,
// count as the one range of the fields, which are the earliest of the ranges'.
// Pure.
func (self ContractHorizonCursor) storedRanges(now time.Time) []ContractHorizonRange {
	var ranges []ContractHorizonRange
	if contractHorizonRangesSplitIds(self.Ranges) {
		ranges = cloneContractHorizonRanges(self.Ranges)
	} else {
		ranges = []ContractHorizonRange{{
			Low:                 0,
			High:                contractHorizonRangeValues,
			ContractId:          self.ContractId,
			PassStartTime:       self.PassStartTime,
			BatchSize:           self.BatchSize,
			SkippedReasonCounts: maps.Clone(self.SkippedReasonCounts),
		}}
	}
	for i := range ranges {
		if ranges[i].PassStartTime.IsZero() {
			ranges[i].PassStartTime = now.UTC()
		}
	}
	return ranges
}

// The pass's ranges for workers: the stored ones (storedRanges) when they
// already split the ids that way. Otherwise each new range starts at the
// earliest position, the earliest pass start and the smallest batch size of
// the stored ranges it overlaps, so it passes over no contract one of them left
// unread, and takes each one's kept counts in proportion to their overlap,
// which keeps their sums. A kept contract that a new range reads again, past
// an old range's position, counts again until the range's next pass. Pure.
func (self ContractHorizonCursor) rangesFor(workers int, now time.Time) []ContractHorizonRange {
	stored := self.storedRanges(now)
	ranges := newContractHorizonRanges(workers)
	if len(stored) == len(ranges) {
		same := true
		for i := range ranges {
			same = same && stored[i].Low == ranges[i].Low && stored[i].High == ranges[i].High
		}
		if same {
			return stored
		}
	}
	overlap := func(a ContractHorizonRange, b ContractHorizonRange) int {
		return max(0, min(a.High, b.High)-max(a.Low, b.Low))
	}
	for i := range ranges {
		first := true
		for _, old := range stored {
			if overlap(ranges[i], old) == 0 {
				continue
			}
			if first || old.ContractId.Less(ranges[i].ContractId) {
				ranges[i].ContractId = old.ContractId
			}
			if first || old.PassStartTime.Before(ranges[i].PassStartTime) {
				ranges[i].PassStartTime = old.PassStartTime
			}
			if 0 < old.BatchSize && (ranges[i].BatchSize <= 0 || old.BatchSize < ranges[i].BatchSize) {
				ranges[i].BatchSize = old.BatchSize
			}
			first = false
		}
	}
	for _, old := range stored {
		var overlapping []int
		for i := range ranges {
			if 0 < overlap(ranges[i], old) {
				overlapping = append(overlapping, i)
			}
		}
		width := int64(old.High - old.Low)
		for reason, count := range old.SkippedReasonCounts {
			left := count
			for j, i := range overlapping {
				share := count * int64(overlap(ranges[i], old)) / width
				if j == len(overlapping)-1 {
					// the last takes the rest, so the sum holds
					share = left
				}
				left -= share
				ranges[i].addSkipped(map[string]int64{reason: share})
			}
		}
	}
	return ranges
}

// The cursor that hands ranges on. For the one range of every id: its fields,
// with no ranges, as before 2026-11-28. For more: the ranges, and in the fields
// what a build from before reads: the earliest position and pass start of any
// range, so it passes over nothing; the first range's batch size; and the sum
// of their counts. The zero-byte pass's position is the cursor's own. Pure.
func (self ContractHorizonCursor) withRanges(ranges []ContractHorizonRange) ContractHorizonCursor {
	next := self
	if len(ranges) == 1 && ranges[0].all() {
		next.ContractId = ranges[0].ContractId
		next.PassStartTime = ranges[0].PassStartTime
		next.BatchSize = ranges[0].BatchSize
		next.SkippedReasonCounts = maps.Clone(ranges[0].SkippedReasonCounts)
		next.Ranges = nil
		return next
	}
	next.Ranges = cloneContractHorizonRanges(ranges)
	next.ContractId = ranges[0].ContractId
	next.PassStartTime = ranges[0].PassStartTime
	next.BatchSize = ranges[0].BatchSize
	next.SkippedReasonCounts = nil
	for _, contractHorizonRange := range ranges {
		if contractHorizonRange.ContractId.Less(next.ContractId) {
			next.ContractId = contractHorizonRange.ContractId
		}
		if contractHorizonRange.PassStartTime.Before(next.PassStartTime) {
			next.PassStartTime = contractHorizonRange.PassStartTime
		}
		next.SkippedReasonCounts = addContractHorizonSkippedCounts(next.SkippedReasonCounts, contractHorizonRange.SkippedReasonCounts)
	}
	return next
}

var (
	contractHorizonWorkersGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "urnetwork_contract_horizon_workers",
		Help: "Workers of the contract horizon reaper's pass in its last run, each on its own range of the contract ids",
	})
	contractHorizonWorkerScannedCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_contract_horizon_worker_scanned_contracts_total",
		Help: "Contracts each worker of the contract horizon reaper's pass read, in any mode, by worker",
	}, []string{"worker"})
	contractHorizonWorkerDeletedCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "urnetwork_contract_horizon_worker_deleted_contracts_total",
		Help: "Contracts each worker of the contract horizon reaper's pass deleted, by worker",
	}, []string{"worker"})
	contractHorizonWorkerBatchDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "urnetwork_contract_horizon_worker_batch_duration_seconds",
		Help:    "Duration of one batch transaction of each worker of the contract horizon reaper's pass, by worker and outcome",
		Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 18, 30, 60},
	}, []string{"worker", "outcome"})
	contractHorizonWorkerCursorGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "urnetwork_contract_horizon_worker_cursor_timestamp_seconds",
		Help: "Mint time of the last contract id each worker's range of the contract horizon reaper's pass moved past, by worker",
	}, []string{"worker"})
	contractHorizonWorkerLagGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "urnetwork_contract_horizon_worker_lag_seconds",
		Help: "How far each worker's range of the contract horizon reaper's pass is behind its horizon, by worker; it restarts with the range's pass",
	}, []string{"worker"})
	contractHorizonWorkerPassStartGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "urnetwork_contract_horizon_worker_pass_start_timestamp_seconds",
		Help: "When each worker's range of the contract horizon reaper's pass started, by worker",
	}, []string{"worker"})
	contractHorizonWorkerPassSkippedGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "urnetwork_contract_horizon_worker_pass_skipped_contracts",
		Help: "Contracts each worker's range of the contract horizon reaper's current pass moved past and kept, every reason, by worker",
	}, []string{"worker"})
)

// The gauges of one worker, which a run with fewer workers drops.
var contractHorizonWorkerGauges = []*prometheus.GaugeVec{
	contractHorizonWorkerCursorGauge,
	contractHorizonWorkerLagGauge,
	contractHorizonWorkerPassStartGauge,
	contractHorizonWorkerPassSkippedGauge,
}

func init() {
	for worker := range DefaultContractHorizonSettings().MaxWorkers {
		label := strconv.Itoa(worker)
		contractHorizonWorkerScannedCounter.WithLabelValues(label)
		contractHorizonWorkerDeletedCounter.WithLabelValues(label)
	}
	prometheus.MustRegister(
		contractHorizonWorkersGauge,
		contractHorizonWorkerScannedCounter,
		contractHorizonWorkerDeletedCounter,
		contractHorizonWorkerBatchDuration,
		contractHorizonWorkerCursorGauge,
		contractHorizonWorkerLagGauge,
		contractHorizonWorkerPassStartGauge,
		contractHorizonWorkerPassSkippedGauge,
	)
}

// What the workers of one run share: each range as its worker last published
// it, for the reaper's gauges, and the halt that stops every worker. The
// reaper's gauges of the whole pass are the ranges' together: the earliest
// position, so the largest lag; the latest pass start, so a new pass of any
// range shows as one; and the sums of the kept counts. With one worker they
// are its own. Each publish sets them under the lock, so the last publish
// holds. Safe for concurrent use.
type contractHorizonRun struct {
	stateLock sync.Mutex
	ranges    []ContractHorizonRange
	halt      chan struct{}
	haltOnce  sync.Once
}

func newContractHorizonRun(ranges []ContractHorizonRange) *contractHorizonRun {
	return &contractHorizonRun{
		ranges: cloneContractHorizonRanges(ranges),
		halt:   make(chan struct{}),
	}
}

// Stops every worker after its batch in flight.
func (self *contractHorizonRun) stop() {
	self.haltOnce.Do(func() {
		close(self.halt)
	})
}

func (self *contractHorizonRun) halted() bool {
	select {
	case <-self.halt:
		return true
	default:
		return false
	}
}

// Publishes the count of workers and each range's pass, and drops the gauges
// of workers past the count.
func (self *contractHorizonRun) observeRanges() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	contractHorizonWorkersGauge.Set(float64(len(self.ranges)))
	for worker := len(self.ranges); worker < contractHorizonRangeValues; worker += 1 {
		for _, gauge := range contractHorizonWorkerGauges {
			gauge.DeleteLabelValues(strconv.Itoa(worker))
		}
	}
	for worker := range self.ranges {
		self.observeWorkerPassWithLock(worker)
	}
	self.observePassWithLock()
}

// Publishes a worker's range's pass: its start and the contracts it kept.
func (self *contractHorizonRun) observePass(worker int, state ContractHorizonRange) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.ranges[worker] = state.clone()
	self.observeWorkerPassWithLock(worker)
	self.observePassWithLock()
}

// Publishes the horizon a worker's control read set, and the lag behind it.
func (self *contractHorizonRun) observeHorizon(worker int, reaper *contractHorizonReaper) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	contractHorizonHorizonGauge.Set(float64(reaper.horizonTime.Unix()))
	contractHorizonHorizonSecondsGauge.Set(reaper.horizon.Seconds())
	self.observeCursorWithLock(worker, reaper.horizonTime)
}

// Publishes where a worker's range's pass moved past, and its lag.
func (self *contractHorizonRun) observeCursor(worker int, state ContractHorizonRange, horizonTime time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.ranges[worker].ContractId = state.ContractId
	self.observeCursorWithLock(worker, horizonTime)
}

func (self *contractHorizonRun) observeWorkerPassWithLock(worker int) {
	label := strconv.Itoa(worker)
	state := self.ranges[worker]
	contractHorizonWorkerPassStartGauge.WithLabelValues(label).Set(float64(state.PassStartTime.Unix()))
	var skipped int64
	for _, count := range state.SkippedReasonCounts {
		skipped += count
	}
	contractHorizonWorkerPassSkippedGauge.WithLabelValues(label).Set(float64(skipped))
}

func (self *contractHorizonRun) observePassWithLock() {
	passStartTime := self.ranges[0].PassStartTime
	skippedReasonCounts := map[string]int64{}
	for _, state := range self.ranges {
		if passStartTime.Before(state.PassStartTime) {
			passStartTime = state.PassStartTime
		}
		for reason, count := range state.SkippedReasonCounts {
			skippedReasonCounts[reason] += count
		}
	}
	contractHorizonPassStartGauge.Set(float64(passStartTime.Unix()))
	for _, reason := range contractHorizonProtectedReasons {
		contractHorizonPassSkippedGauge.WithLabelValues(reason).Set(float64(skippedReasonCounts[reason]))
	}
}

// A position at the zero id, a pass that has read nothing yet, leaves its lag
// as it was, as the single pass's does when it starts over.
func (self *contractHorizonRun) observeCursorWithLock(worker int, horizonTime time.Time) {
	lag := func(contractId server.Id) (cursorTime time.Time, lagSeconds float64) {
		cursorTime = server.ContractIdTime(contractId)
		return cursorTime, max(0, horizonTime.Sub(cursorTime).Seconds())
	}
	if contractId := self.ranges[worker].ContractId; contractId != (server.Id{}) {
		label := strconv.Itoa(worker)
		cursorTime, lagSeconds := lag(contractId)
		contractHorizonWorkerCursorGauge.WithLabelValues(label).Set(float64(cursorTime.Unix()))
		contractHorizonWorkerLagGauge.WithLabelValues(label).Set(lagSeconds)
	}
	earliest := self.ranges[0].ContractId
	for _, state := range self.ranges {
		if state.ContractId.Less(earliest) {
			earliest = state.ContractId
		}
	}
	if earliest != (server.Id{}) {
		cursorTime, lagSeconds := lag(earliest)
		contractHorizonCursorGauge.Set(float64(cursorTime.Unix()))
		contractHorizonLagGauge.Set(lagSeconds)
	}
}

// One worker of a run: its range of the horizon's pass, its own copy of the
// run's clock and horizon, which follows its own control reads, and its own
// report; the first also reads the zero-byte pass. Used by one goroutine.
type contractHorizonWorker struct {
	index   int
	workers int
	reaper  contractHorizonReaper
	state   ContractHorizonRange
	run     *contractHorizonRun
	report  *ContractHorizonReport
	// the run's cursor, whose zero-byte position the first worker reads and
	// moves; nil for the others
	zeroByteCursor *ContractHorizonCursor
	// the zero-byte pass is on and has contracts left to read
	zeroBytePending bool
	// why it stopped, and the error of its failed batch
	stop string
	err  error
}

// Stops the worker for stop, and the run's other workers after their batches
// in flight.
func (self *contractHorizonWorker) halt(stop string) {
	self.stop = stop
	self.run.stop()
}

// reap on a goroutine of its own, where a panic would end the process: it
// stops the run as a failed batch.
func (self *contractHorizonWorker) reapRecovered(ctx context.Context, first *ContractHorizonControl) {
	if r := server.HandleError(func() {
		self.reap(ctx, first)
	}); r != nil {
		if err, ok := r.(error); ok {
			self.err = err
		} else {
			self.err = fmt.Errorf("%v", r)
		}
		self.halt(contractHorizonStopError)
	}
}

func (self *contractHorizonWorker) observeBatch(batch *contractHorizonBatch, mode ContractHorizonMode) {
	label := strconv.Itoa(self.index)
	contractHorizonWorkerScannedCounter.WithLabelValues(label).Add(float64(batch.scanned))
	if mode == ContractHorizonModeOn {
		contractHorizonWorkerDeletedCounter.WithLabelValues(label).Add(float64(batch.deleted["transfer_contract"]))
	}
}

// Batches of the worker's range, and for the first worker of the zero-byte
// pass, each paced to its own rate, until both reach their horizons or the
// run stops. Each batch reads the control first; the first batch takes the
// run's first read. The horizon's batch goes first when both are due. Sets
// the worker's stop, and its error when a batch failed.
func (self *contractHorizonWorker) reap(ctx context.Context, first *ContractHorizonControl) {
	settings := self.reaper.settings
	now := self.reaper.now
	report := self.report
	state := &self.state
	// A dry run reads ahead of the stored cursor without advancing it; an on
	// batch always starts at the stored cursor, so switching modes mid-run
	// skips nothing. The same holds for the zero-byte pass.
	dryRunPosition := state.ContractId
	var zeroByteDryRunPosition server.Id
	if self.zeroByteCursor != nil {
		zeroByteDryRunPosition = self.zeroByteCursor.ZeroByteContractId
	}
	// When each pass may read its next batch, at its own rate, and whether it
	// reached its horizon in this run: a pass that has stops reading until the
	// next run.
	var horizonDue, zeroByteDue time.Time
	horizonDone, zeroByteDone := false, false
	for {
		control := first
		first = nil
		if control == nil {
			select {
			case <-ctx.Done():
				self.stop = contractHorizonStopCanceled
				return
			default:
			}
			if self.run.halted() {
				self.stop = contractHorizonStopHalted
				return
			}
			if !time.Now().Before(self.reaper.runEnd) {
				self.stop = contractHorizonStopBudget
				return
			}
			var err error
			control, err = GetContractHorizonControl(ctx, settings)
			if err != nil {
				glog.V(1).Infof("[contract_horizon]control unavailable, stopping: %s\n", err)
				self.halt(contractHorizonStopControl)
				return
			}
		}
		report.Mode = control.Mode
		contractHorizonModeGauge.Set(float64(control.Mode))
		horizon := control.Horizon
		if control.Mode != ContractHorizonModeOff {
			// before every batch, as the control: the SN epochs' floor holds
			// the horizon (ContractHorizonSnHold)
			snFloor, err := readContractHorizonSnFloor(ctx, settings.ControlTimeout)
			if err != nil {
				if ctx.Err() != nil {
					self.stop = contractHorizonStopCanceled
					return
				}
				glog.V(1).Infof("[contract_horizon]SN epochs' floor unread, stopping: %s\n", err)
				self.halt(contractHorizonStopControl)
				return
			}
			self.reaper.snFloor = snFloor
			self.reaper.usageFinalTime = contractUsageFinalTime(control, snFloor)
			horizon = contractHorizonHeldForSnEpochs(now, horizon, snFloor)
		}
		self.reaper.setHorizon(horizon)
		report.HorizonTime = self.reaper.horizonTime
		self.run.observeHorizon(self.index, &self.reaper)
		if self.zeroByteCursor != nil {
			self.reaper.setZeroByteHorizon(control.ZeroByteHorizon)
			report.ZeroByteMode = control.ZeroByteMode
			report.ZeroByteHorizonTime = self.reaper.zeroByteHorizonTime
			self.reaper.observeZeroByteHorizon(control.ZeroByteMode, self.zeroByteCursor.ZeroByteContractId)
		}
		if control.Mode == ContractHorizonModeOff {
			self.halt(contractHorizonStopOff)
			return
		}
		if control.Workers != self.workers {
			// the next run splits the pass for the new count
			self.halt(contractHorizonStopWorkers)
			return
		}
		// A run whose clock is before that time, as a fixture's can be, never
		// starts over: the new pass would begin before it too, and start over
		// again at every batch.
		if control.Mode == ContractHorizonModeOn && state.ContractId != (server.Id{}) &&
			state.PassStartTime.Before(contractHorizonSettledPassTime) && !now.Before(contractHorizonSettledPassTime) {
			// it read up to the horizon itself: revisit what it moved past
			glog.Infof(
				"[contract_horizon]the pass of %s read up to the horizon, through %s; a new pass starts at the oldest contract\n",
				state.PassStartTime.Format(time.RFC3339),
				server.ContractIdTime(state.ContractId).Format(time.RFC3339),
			)
			*state = state.startPass(now)
			dryRunPosition = state.ContractId
			self.run.observePass(self.index, *state)
		}

		zeroByte := self.zeroByteCursor != nil && !zeroByteDone && control.ZeroByteMode != ContractHorizonModeOff && self.reaper.zeroByteWindowOpen()
		self.zeroBytePending = zeroByte && control.ZeroByteMode == ContractHorizonModeOn
		if horizonDone && !zeroByte {
			self.stop = contractHorizonStopHorizon
			return
		}
		// the pass due first; the horizon's on a tie
		serveZeroByte := zeroByte && (horizonDone || zeroByteDue.Before(horizonDue))
		due := horizonDue
		if serveZeroByte {
			due = zeroByteDue
		}
		if wait := time.Until(due); 0 < wait {
			if !self.reaper.pace(ctx, wait, self.run.halt) {
				self.stop = contractHorizonStopCanceled
				return
			}
			// read the control again before the batch
			continue
		}

		if serveZeroByte {
			cursor := self.zeroByteCursor
			batchSize := cursor.ZeroByteBatchSize
			if batchSize <= 0 || control.BatchSize < batchSize {
				batchSize = control.BatchSize
			}
			start := cursor.ZeroByteContractId
			if control.ZeroByteMode == ContractHorizonModeDryRun {
				start = zeroByteDryRunPosition
			}
			batchStart := time.Now()
			batch, err := self.reaper.removeZeroByteBatch(ctx, start, batchSize, control.ZeroByteMode)
			batchDuration := time.Since(batchStart)
			if err != nil {
				contractHorizonBatchDuration.WithLabelValues(control.ZeroByteMode.String(), "error").Observe(batchDuration.Seconds())
				if ctx.Err() != nil {
					self.stop = contractHorizonStopCanceled
					return
				}
				self.err = err
				self.halt(contractHorizonStopError)
				return
			}
			contractHorizonBatchDuration.WithLabelValues(control.ZeroByteMode.String(), "ok").Observe(batchDuration.Seconds())
			report.addZeroByte(batch)
			self.reaper.observeZeroByte(batch, control.ZeroByteMode)

			if batch.scanned == 0 {
				zeroByteDone = true
				self.zeroBytePending = false
				report.ZeroByteCaughtUp = true
				if horizonDone {
					self.stop = contractHorizonStopHorizon
					return
				}
				continue
			}
			if control.ZeroByteMode == ContractHorizonModeOn {
				cursor.ZeroByteContractId = batch.lastId
				zeroByteDryRunPosition = batch.lastId
				self.reaper.observeZeroByteCursor(cursor.ZeroByteContractId)
				if contractHorizonZeroByteBatchCommitted != nil {
					contractHorizonZeroByteBatchCommitted(report.ZeroByteBatches, batch.lastId)
				}
			} else {
				zeroByteDryRunPosition = batch.lastId
			}
			cursor.ZeroByteBatchSize = nextContractHorizonBatchSize(batchSize, batchDuration, control.BatchSize, settings)
			zeroByteDue = time.Now().Add(contractHorizonPaceDelay(batch.scanned, control.ZeroByteMaxRowsPerSecond, batchDuration))
			continue
		}

		batchSize := state.BatchSize
		if batchSize <= 0 || control.BatchSize < batchSize {
			batchSize = control.BatchSize
		}
		start := state.ContractId
		if control.Mode == ContractHorizonModeDryRun {
			start = dryRunPosition
		}
		label := strconv.Itoa(self.index)
		batchStart := time.Now()
		batch, err := self.reaper.removeBatch(ctx, *state, start, batchSize, control.Mode)
		batchDuration := time.Since(batchStart)
		if err != nil {
			contractHorizonBatchDuration.WithLabelValues(control.Mode.String(), "error").Observe(batchDuration.Seconds())
			contractHorizonWorkerBatchDuration.WithLabelValues(label, "error").Observe(batchDuration.Seconds())
			if ctx.Err() != nil {
				self.stop = contractHorizonStopCanceled
				return
			}
			self.err = err
			self.halt(contractHorizonStopError)
			return
		}
		contractHorizonBatchDuration.WithLabelValues(control.Mode.String(), "ok").Observe(batchDuration.Seconds())
		contractHorizonWorkerBatchDuration.WithLabelValues(label, "ok").Observe(batchDuration.Seconds())
		report.add(batch)
		self.reaper.observe(batch, control.Mode)
		self.observeBatch(batch, control.Mode)

		if batch.windowed == 0 {
			report.CaughtUp = true
			horizonDone = true
			if control.Mode == ContractHorizonModeOn && settings.RescanInterval <= now.Sub(state.PassStartTime) {
				// revisit what this range's pass kept, from the next run
				*state = state.startPass(now)
				self.run.observePass(self.index, *state)
			}
			if !zeroByte {
				self.stop = contractHorizonStopHorizon
				return
			}
			continue
		}
		if control.Mode == ContractHorizonModeOn {
			state.ContractId = batch.lastId
			state.addSkipped(batch.protected)
			dryRunPosition = batch.lastId
			self.run.observeCursor(self.index, *state, self.reaper.horizonTime)
			self.run.observePass(self.index, *state)
			if contractHorizonBatchCommitted != nil {
				contractHorizonBatchCommitted(report.Batches, batch.lastId)
			}
			if contractHorizonWorkerBatchCommitted != nil {
				contractHorizonWorkerBatchCommitted(self.index, report.Batches, batch.contractIds, batch.lastId)
			}
		} else {
			dryRunPosition = batch.lastId
		}
		state.BatchSize = nextContractHorizonBatchSize(batchSize, batchDuration, control.BatchSize, settings)
		contractHorizonBatchSizeGauge.Set(float64(state.BatchSize))
		// each worker reads its share of the rate
		horizonDue = time.Now().Add(contractHorizonPaceDelay(batch.scanned, control.MaxRowsPerSecond/float64(self.workers), batchDuration))
	}
}
