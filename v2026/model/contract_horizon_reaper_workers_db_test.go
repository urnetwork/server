// The contract horizon reaper's workers against the migrated schema: two or
// three workers never read the same contract and keep every rule of the
// single pass; each range's position survives a failed batch and the task
// args; each range starts its own pass over; one worker reads exactly as the
// single pass; and a new count of workers applies at the next run without
// passing over a contract.
package model

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// A fixture contract minted at createTime whose last byte, which names its
// worker's range, is lastByte.
func newHorizonTestRangeContract(createTime time.Time, outcome string, lastByte byte) *horizonTestContract {
	contract := newHorizonTestContract(createTime, outcome)
	contract.contractId[contractHorizonRangeByte] = lastByte
	return contract
}

// One committed batch of a worker's range, as the worker reported it.
type horizonTestWorkerBatch struct {
	worker      int
	contractIds []server.Id
	last        server.Id
}

// The committed batches of every worker, which the workers report from their
// own goroutines. Safe for concurrent use.
type horizonTestWorkerRecorder struct {
	stateLock sync.Mutex
	batches   []horizonTestWorkerBatch
	// called after each batch is recorded, outside the lock
	after func(batch horizonTestWorkerBatch)
}

func recordHorizonTestWorkerBatches(t testing.TB) *horizonTestWorkerRecorder {
	t.Helper()
	recorder := &horizonTestWorkerRecorder{}
	contractHorizonWorkerBatchCommitted = func(worker int, batch int, contractIds []server.Id, last server.Id) {
		committed := horizonTestWorkerBatch{worker: worker, contractIds: slices.Clone(contractIds), last: last}
		after := func() func(batch horizonTestWorkerBatch) {
			recorder.stateLock.Lock()
			defer recorder.stateLock.Unlock()
			recorder.batches = append(recorder.batches, committed)
			return recorder.after
		}()
		if after != nil {
			after(committed)
		}
	}
	t.Cleanup(func() {
		contractHorizonWorkerBatchCommitted = nil
	})
	return recorder
}

// The batches recorded since the last take.
func (self *horizonTestWorkerRecorder) take() []horizonTestWorkerBatch {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	batches := self.batches
	self.batches = nil
	return batches
}

// The id a worker's last committed batch moved past, or the zero id.
func horizonTestWorkerLast(batches []horizonTestWorkerBatch, worker int) (last server.Id) {
	for _, batch := range batches {
		if batch.worker == worker {
			last = batch.last
		}
	}
	return
}

// Every contract id below the window the run of now reads up to.
func horizonTestContractIdsPastWindow(t testing.TB, ctx context.Context, now time.Time, settings *ContractHorizonSettings) map[server.Id]bool {
	t.Helper()
	windowId := server.ContractIdFloor(now.Add(-settings.horizon() - settings.CloseSettleTime))
	contractIds := map[server.Id]bool{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT contract_id FROM transfer_contract WHERE contract_id < $1`, windowId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var contractId server.Id
				server.Raise(result.Scan(&contractId))
				contractIds[contractId] = true
			}
		})
	})
	return contractIds
}

// With two and with three workers, every contract past the window is read by
// exactly one worker, once, the worker whose range holds its last byte, and
// every rule of the single pass holds: each eligible contract goes with its
// rows and its archive copy, and each kept one keeps every row, whichever
// worker read it. Each range hands on where it moved past, and the cursor's
// fields the earliest of them.
func TestContractHorizonWorkersNeverReadTheSameContract(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		now := server.NowUtc().Truncate(time.Microsecond)
		completedOldPaymentId := insertHorizonTestPayment(t, ctx, f.destinationNetworkId, horizonTestPayment{
			completed: true, completeTime: horizonTestPointer(now.Add(-30 * 24 * time.Hour))})
		completedRecentPaymentId := insertHorizonTestPayment(t, ctx, f.destinationNetworkId, horizonTestPayment{
			completed: true, completeTime: horizonTestPointer(now.Add(-2 * 24 * time.Hour))})
		pendingPaymentId := insertHorizonTestPayment(t, ctx, f.destinationNetworkId, horizonTestPayment{})
		reviewPaymentId := insertHorizonTestPayment(t, ctx, f.destinationNetworkId, horizonTestPayment{
			completed: true, completeTime: horizonTestPointer(now.Add(-30 * 24 * time.Hour)), attributionReview: true})
		missingPaymentId := server.NewId()

		// last bytes on and around every bound of two and three ranges
		lastBytes := []byte{0, 1, 42, 84, 85, 86, 127, 128, 129, 169, 170, 171, 200, 254, 255}
		protectedReasons := []string{
			contractHorizonProtectedOpen,
			contractHorizonProtectedUnresolved,
			contractHorizonProtectedUnsettled,
			contractHorizonProtectedPaymentHold,
			contractHorizonProtectedPaymentIncomplete,
			contractHorizonProtectedPaymentRecent,
			contractHorizonProtectedRecentClose,
			contractHorizonProtectedPaymentReview,
		}
		keptByReason := map[string]int64{}
		var kept []*horizonTestContract
		for iteration, workers := range []int{2, 3} {
			old := now.Add(-time.Duration(120+10*iteration) * 24 * time.Hour)
			var eligible []*horizonTestContract
			var protected []*horizonTestContract
			for i, lastByte := range lastBytes {
				at := old.Add(time.Duration(4*i) * time.Second)
				switch i % 3 {
				case 0:
					eligible = append(eligible, newHorizonTestRangeContract(at, "canceled", lastByte))
				case 1:
					paid := newHorizonTestRangeContract(at, "settled", lastByte)
					paid.paymentId = &completedOldPaymentId
					eligible = append(eligible, paid)
				default:
					eligible = append(eligible, newHorizonTestRangeContract(at, "dispute_resolved_to_destination", lastByte))
				}
				reason := protectedReasons[(i+iteration)%len(protectedReasons)]
				contract := newHorizonTestRangeContract(at.Add(time.Second), "settled", lastByte)
				switch reason {
				case contractHorizonProtectedOpen:
					contract.outcome = ""
					contract.closeTime = nil
					contract.settled = false
				case contractHorizonProtectedUnresolved:
					contract.outcome = ""
					contract.dispute = true
				case contractHorizonProtectedUnsettled:
					contract.settled = false
					contract.paymentId = &completedOldPaymentId
				case contractHorizonProtectedPaymentHold:
					contract.paymentId = &pendingPaymentId
				case contractHorizonProtectedPaymentIncomplete:
					contract.paymentId = &missingPaymentId
				case contractHorizonProtectedPaymentRecent:
					contract.paymentId = &completedRecentPaymentId
				case contractHorizonProtectedRecentClose:
					contract.closeTime = horizonTestPointer(now.Add(-10 * 24 * time.Hour))
					contract.paymentId = &completedOldPaymentId
				case contractHorizonProtectedPaymentReview:
					contract.paymentId = &reviewPaymentId
				}
				keptByReason[reason] += 1
				protected = append(protected, contract)
			}
			// minted inside the horizon, which no worker reads
			young := newHorizonTestRangeContract(now.Add(-30*24*time.Hour), "canceled", 0x80)
			insertHorizonTestContracts(t, ctx, f, append(append(slices.Clone(eligible), protected...), young)...)
			kept = append(kept, protected...)
			before := map[server.Id][6]int{}
			for _, contract := range kept {
				before[contract.contractId], _ = countHorizonTestRows(t, ctx, contract.contractId)
			}

			settings := horizonTestSettings()
			settings.Workers = workers
			// a few contracts a batch, so each worker takes several
			settings.BatchSize = 2
			settings.MinBatchSize = 2
			settings.TargetBatchDuration = time.Hour
			past := horizonTestContractIdsPastWindow(t, ctx, now, settings)
			recorder := recordHorizonTestWorkerBatches(t)
			report, next, err := RemoveContractsPastHorizon(ctx, now, ContractHorizonCursor{}, settings)
			if err != nil || report.Stop != contractHorizonStopHorizon || !report.CaughtUp || len(report.Workers) != workers {
				t.Fatalf("%d workers: the run did not reach the horizon: %+v, %v", workers, report, err)
			}

			ranges := newContractHorizonRanges(workers)
			readBy := map[server.Id][]int{}
			for _, batch := range recorder.take() {
				for _, contractId := range batch.contractIds {
					readBy[contractId] = append(readBy[contractId], batch.worker)
				}
			}
			for contractId, readers := range readBy {
				if len(readers) != 1 {
					t.Fatalf("%d workers: contract %s was read %d times, by workers %v", workers, contractId, len(readers), readers)
				}
				if !ranges[readers[0]].contains(contractId) {
					t.Fatalf("%d workers: worker %d read %s, outside its range %v", workers, readers[0], contractId, ranges[readers[0]])
				}
				if !past[contractId] {
					t.Fatalf("%d workers: %s was read but is not past the window", workers, contractId)
				}
			}
			if len(readBy) != len(past) {
				t.Fatalf("%d workers: %d contracts read of the %d past the window", workers, len(readBy), len(past))
			}

			for _, contract := range eligible {
				rows, archived := countHorizonTestRows(t, ctx, contract.contractId)
				wantArchived := 1
				if contract.outcome == "canceled" {
					wantArchived = 0
				}
				if rows != [6]int{} || archived != wantArchived {
					t.Fatalf("%d workers: eligible %s contract kept rows %v or archived %d", workers, contract.outcome, rows, archived)
				}
			}
			for _, contract := range kept {
				if rows, archived := countHorizonTestRows(t, ctx, contract.contractId); rows != before[contract.contractId] || archived != 0 {
					t.Fatalf("%d workers: a kept contract changed: %v, was %v, archived %d", workers, rows, before[contract.contractId], archived)
				}
			}
			if rows, _ := countHorizonTestRows(t, ctx, young.contractId); rows[0] != 1 {
				t.Fatalf("%d workers: a contract minted inside the horizon was deleted", workers)
			}
			if report.Eligible != int64(len(eligible)) || report.Scanned != int64(len(past)) || report.Archived != int64(2*len(eligible)/3) {
				t.Fatalf("%d workers: wrong report: %+v", workers, report)
			}
			for reason, count := range keptByReason {
				if report.Protected[reason] != count {
					t.Errorf("%d workers: protected %s = %d, want %d", workers, reason, report.Protected[reason], count)
				}
			}
			var scanned, eligibleCount int64
			for i, worker := range report.Workers {
				scanned += worker.Scanned
				eligibleCount += worker.Eligible
				if worker.Low != ranges[i].Low || worker.High != ranges[i].High || !worker.CaughtUp || worker.Stop != contractHorizonStopHorizon {
					t.Fatalf("%d workers: worker %d report %+v", workers, i, worker)
				}
			}
			if scanned != report.Scanned || eligibleCount != report.Eligible {
				t.Fatalf("%d workers: the workers' counts do not sum to the run's: %+v", workers, report)
			}

			if len(next.Ranges) != workers {
				t.Fatalf("%d workers: the cursor holds %d ranges", workers, len(next.Ranges))
			}
			earliest := next.Ranges[0].ContractId
			for i, contractHorizonRange := range next.Ranges {
				if contractHorizonRange.Low != ranges[i].Low || contractHorizonRange.High != ranges[i].High || !contractHorizonRange.PassStartTime.Equal(now) {
					t.Fatalf("%d workers: range %d handed on as %+v", workers, i, contractHorizonRange)
				}
				for contractId := range past {
					if ranges[i].contains(contractId) && contractHorizonRange.ContractId.Less(contractId) {
						t.Fatalf("%d workers: range %d handed on a position before its contract %s", workers, i, contractId)
					}
				}
				if contractHorizonRange.ContractId.Less(earliest) {
					earliest = contractHorizonRange.ContractId
				}
			}
			if next.ContractId != earliest || !next.PassStartTime.Equal(now) {
				t.Fatalf("%d workers: the cursor's fields are not the earliest range's: %+v", workers, next)
			}
		}
	})
}

// A worker's batch that waits past the lock bound, on a dependent row a
// writer holds, stops every worker after its batch in flight, and the run
// hands each range's last committed position to the retry, through the task
// args. The retry reads each range on from its own position: it reads no
// committed contract again and passes over none.
func TestContractHorizonWorkersHandOnEveryRangeThroughAFailedBatch(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		now := server.NowUtc()
		old := now.Add(-120 * 24 * time.Hour)
		var low, high, all []*horizonTestContract
		for i := range 8 {
			low = append(low, newHorizonTestRangeContract(old.Add(time.Duration(2*i)*time.Second), "canceled", byte(0x10+i)))
			high = append(high, newHorizonTestRangeContract(old.Add(time.Duration(2*i+1)*time.Second), "canceled", byte(0x90+i)))
		}
		all = append(append(all, low...), high...)
		insertHorizonTestContracts(t, ctx, f, all...)
		present := func(contract *horizonTestContract) bool {
			rows, _ := countHorizonTestRows(t, ctx, contract.contractId)
			return rows[0] == 1
		}

		// a writer holds the second worker's third contract's extender party,
		// so that worker's second batch waits past the lock bound
		holder := acquireContractLifecycleTestConnection(t, ctx)
		defer holder.Release()
		held, err := holder.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		server.Raise(err)
		defer held.Rollback(context.WithoutCancel(ctx))
		server.RaisePgResult(held.Exec(ctx, `SELECT 1 FROM contract_extender WHERE contract_id=$1 FOR UPDATE`, high[2].contractId))

		settings := horizonTestSettings()
		settings.Workers = 2
		settings.BatchSize = 2
		settings.MinBatchSize = 2
		settings.TargetBatchDuration = time.Hour
		settings.LockTimeout = 200 * time.Millisecond
		recorder := recordHorizonTestWorkerBatches(t)
		report, next, err := RemoveContractsPastHorizon(ctx, now, ContractHorizonCursor{}, settings)
		if err == nil || report.Stop != contractHorizonStopError || report.CaughtUp || len(next.Ranges) != 2 {
			t.Fatalf("the blocked batch did not stop the run as an error: %+v, cursor %+v, %v", report, next, err)
		}
		first := recorder.take()
		if horizonTestWorkerLast(first, 1) != high[1].contractId || next.Ranges[1].ContractId != high[1].contractId {
			t.Fatalf("the second range does not hand on its one committed batch: cursor %+v, batches %+v", next.Ranges[1], first)
		}
		if next.Ranges[0].ContractId != horizonTestWorkerLast(first, 0) {
			t.Fatalf("the first range does not hand on its last committed batch: cursor %+v, batches %+v", next.Ranges[0], first)
		}
		if report.Workers[1].Stop != contractHorizonStopError || report.Workers[0].Stop == contractHorizonStopError {
			t.Fatalf("the workers' stops: %+v", report.Workers)
		}
		committed := map[server.Id]bool{}
		for _, batch := range first {
			for _, contractId := range batch.contractIds {
				committed[contractId] = true
			}
		}
		for _, contract := range all {
			if present(contract) == committed[contract.contractId] {
				t.Fatalf("contract %s present %t, committed %t", contract.contractId, present(contract), committed[contract.contractId])
			}
		}

		handedOn := horizonTestHandOn(t, next)
		server.Raise(held.Rollback(ctx))
		report, _, err = RemoveContractsPastHorizon(ctx, now, handedOn, settings)
		if err != nil || !report.CaughtUp || report.Stop != contractHorizonStopHorizon {
			t.Fatalf("the retry did not finish the pass: %+v, %v", report, err)
		}
		for _, batch := range recorder.take() {
			for _, contractId := range batch.contractIds {
				if committed[contractId] {
					t.Fatalf("the retry read %s again", contractId)
				}
				if !handedOn.Ranges[batch.worker].ContractId.Less(contractId) {
					t.Fatalf("worker %d's retry read %s, not past its range's position %s", batch.worker, contractId, handedOn.Ranges[batch.worker].ContractId)
				}
				committed[contractId] = true
			}
		}
		for _, contract := range all {
			if present(contract) || !committed[contract.contractId] {
				t.Fatalf("contract %s was passed over: present %t", contract.contractId, present(contract))
			}
		}
	})
}

// Each range starts its own pass over once that pass reached the horizon a
// rescan interval after it began, on its own schedule: the first range's pass
// of eight days ago starts over and its new pass deletes the contract it kept
// for a payment since discharged, while the second range's pass of a day ago
// reads nothing behind its position until its own week is over.
func TestContractHorizonWorkersRescanTheirOwnRanges(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		const day = 24 * time.Hour
		now := server.NowUtc().Truncate(time.Millisecond)
		settings := horizonTestSettings()
		settings.Workers = 2
		// production's interval, which the test settings set aside
		settings.RescanInterval = DefaultContractHorizonSettings().RescanInterval

		// completed two days ago: it keeps its contracts as payment_recent for
		// five more days
		paymentId := insertHorizonTestPayment(t, ctx, f.destinationNetworkId, horizonTestPayment{
			completed: true, completeTime: horizonTestPointer(now.Add(-2 * day))})
		lowKept := newHorizonTestRangeContract(now.Add(-120*day), "settled", 0x10)
		lowKept.paymentId = &paymentId
		highKept := newHorizonTestRangeContract(now.Add(-120*day+time.Second), "settled", 0x90)
		highKept.paymentId = &paymentId
		insertHorizonTestContracts(t, ctx, f, lowKept, highKept)
		present := func(contract *horizonTestContract) bool {
			rows, _ := countHorizonTestRows(t, ctx, contract.contractId)
			return rows[0] == 1
		}

		ranges := newContractHorizonRanges(2)
		ranges[0].PassStartTime = now.Add(-8 * day)
		ranges[1].PassStartTime = now.Add(-day)
		report, next, err := RemoveContractsPastHorizon(ctx, now, horizonTestHandOn(t, ContractHorizonCursor{}.withRanges(ranges)), settings)
		if err != nil || !report.CaughtUp || report.Protected[contractHorizonProtectedPaymentRecent] != 2 || report.Eligible != 0 {
			t.Fatalf("both ranges did not keep their contracts and reach the horizon: %+v, %v", report, err)
		}
		if next.Ranges[0].ContractId != (server.Id{}) || !next.Ranges[0].PassStartTime.Equal(now) || len(next.Ranges[0].SkippedReasonCounts) != 0 {
			t.Fatalf("the first range's pass of eight days ago did not start over: %+v", next.Ranges[0])
		}
		if next.Ranges[1].ContractId != highKept.contractId || !next.Ranges[1].PassStartTime.Equal(now.Add(-day)) ||
			next.Ranges[1].SkippedReasonCounts[contractHorizonProtectedPaymentRecent] != 1 {
			t.Fatalf("the second range's pass of a day ago started over: %+v", next.Ranges[1])
		}

		// the payment completed over a week ago by now
		later := now.Add(5*day + time.Hour)
		report, next, err = RemoveContractsPastHorizon(ctx, later, horizonTestHandOn(t, next), settings)
		if err != nil || !report.CaughtUp || report.Eligible != 1 || present(lowKept) || !present(highKept) || report.Workers[1].Scanned != 0 {
			t.Fatalf("the first range's new pass did not delete its contract, or the second read behind its position: %+v, %v", report, err)
		}
		if !next.Ranges[0].PassStartTime.Equal(now) || !next.Ranges[1].PassStartTime.Equal(now.Add(-day)) || next.Ranges[1].ContractId != highKept.contractId {
			t.Fatalf("a range started over before its week: %+v", next.Ranges)
		}

		// a week after the second range's pass began it starts over, and the
		// first range's pass of six days ago does not
		weekLater := now.Add(6*day + time.Hour)
		report, next, err = RemoveContractsPastHorizon(ctx, weekLater, horizonTestHandOn(t, next), settings)
		if err != nil || !report.CaughtUp || report.Eligible != 0 || !present(highKept) {
			t.Fatalf("the run past the second range's week deleted early: %+v, %v", report, err)
		}
		if next.Ranges[1].ContractId != (server.Id{}) || !next.Ranges[1].PassStartTime.Equal(weekLater) || !next.Ranges[0].PassStartTime.Equal(now) {
			t.Fatalf("only the second range should have started over: %+v", next.Ranges)
		}
		report, _, err = RemoveContractsPastHorizon(ctx, weekLater, horizonTestHandOn(t, next), settings)
		if err != nil || report.Eligible != 1 || present(highKept) {
			t.Fatalf("the second range's new pass did not delete its contract: %+v, %v", report, err)
		}
	})
}

// With the control at one worker, over the code's two, the run is the single
// pass of before: one worker of every id reads the contracts in id order, a
// batch at a time, and hands on the single pass's cursor, with no ranges. Two
// workers then split from it, and one again hands on the single pass's cursor
// at the earliest range's position.
func TestContractHorizonOneWorkerReadsAsTheSinglePass(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer removeHorizonTestControl(t, ctx)
		f := newNetEscrowOrderingTestFixture(t, ctx)
		now := server.NowUtc()
		old := now.Add(-120 * 24 * time.Hour)
		var contracts []*horizonTestContract
		for i := range 7 {
			contracts = append(contracts, newHorizonTestContract(old.Add(time.Duration(i)*time.Second), "canceled"))
		}
		insertHorizonTestContracts(t, ctx, f, contracts...)
		contractIds := make([]server.Id, len(contracts))
		for i, contract := range contracts {
			contractIds[i] = contract.contractId
		}
		slices.SortFunc(contractIds, func(a, b server.Id) int { return a.Cmp(b) })

		settings := horizonTestSettings()
		settings.Workers = DefaultContractHorizonSettings().Workers
		settings.BatchSize = 2
		settings.MinBatchSize = 2
		settings.TargetBatchDuration = time.Hour
		setHorizonTestControl(t, ctx, map[string]string{ContractHorizonControlFieldWorkers: "1"})
		recorder := recordHorizonTestWorkerBatches(t)
		report, next, err := RemoveContractsPastHorizon(ctx, now, ContractHorizonCursor{}, settings)
		if err != nil || !report.CaughtUp || report.Eligible != 7 || len(report.Workers) != 1 || !(ContractHorizonRange{Low: report.Workers[0].Low, High: report.Workers[0].High}).all() {
			t.Fatalf("one worker did not read the pass: %+v, %v", report, err)
		}
		batches := recorder.take()
		if len(batches) != 4 {
			t.Fatalf("one worker read %d batches, want 4: %+v", len(batches), batches)
		}
		for i, batch := range batches {
			want := contractIds[2*i : min(2*i+2, len(contractIds))]
			if batch.worker != 0 || !slices.Equal(batch.contractIds, want) || batch.last != want[len(want)-1] {
				t.Fatalf("batch %d read %+v, want %v", i, batch, want)
			}
		}
		single, err := json.Marshal(ContractHorizonCursor{ContractId: contractIds[6], PassStartTime: now.UTC(), BatchSize: 2})
		server.Raise(err)
		handedOn, err := json.Marshal(next)
		server.Raise(err)
		if string(handedOn) != string(single) {
			t.Fatalf("one worker handed on %s, the single pass hands on %s", handedOn, single)
		}

		// two workers split it, and one joins it again
		setHorizonTestControl(t, ctx, map[string]string{ContractHorizonControlFieldWorkers: "2"})
		_, split, err := RemoveContractsPastHorizon(ctx, now, horizonTestHandOn(t, next), settings)
		if err != nil || len(split.Ranges) != 2 || split.Ranges[0].ContractId != contractIds[6] || split.Ranges[1].ContractId != contractIds[6] {
			t.Fatalf("two workers did not split the single pass at its position: %+v, %v", split, err)
		}
		setHorizonTestControl(t, ctx, map[string]string{ContractHorizonControlFieldWorkers: "1"})
		_, joined, err := RemoveContractsPastHorizon(ctx, now, horizonTestHandOn(t, split), settings)
		if err != nil || joined.Ranges != nil || joined.ContractId != contractIds[6] || !joined.PassStartTime.Equal(now.UTC()) {
			t.Fatalf("one worker did not join the ranges into the single pass: %+v, %v", joined, err)
		}
	})
}

// A new count of workers in the control ends the run at each worker's next
// control read, and the next run splits the pass for it, each new range from
// the earliest position of the ranges it overlaps: every contract is read
// once, and none is passed over.
func TestContractHorizonNewWorkerCountAppliesAtTheNextRun(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer removeHorizonTestControl(t, ctx)
		f := newNetEscrowOrderingTestFixture(t, ctx)
		now := server.NowUtc()
		old := now.Add(-120 * 24 * time.Hour)
		var contracts []*horizonTestContract
		for i := range 18 {
			contracts = append(contracts, newHorizonTestRangeContract(old.Add(time.Duration(i)*time.Second), "canceled", byte(i*256/18)))
		}
		insertHorizonTestContracts(t, ctx, f, contracts...)

		settings := horizonTestSettings()
		settings.Workers = 2
		settings.BatchSize = 2
		settings.MinBatchSize = 2
		settings.TargetBatchDuration = time.Hour
		recorder := recordHorizonTestWorkerBatches(t)
		var changeOnce sync.Once
		recorder.after = func(batch horizonTestWorkerBatch) {
			changeOnce.Do(func() {
				setHorizonTestControl(t, ctx, map[string]string{ContractHorizonControlFieldWorkers: "3"})
			})
		}
		report, next, err := RemoveContractsPastHorizon(ctx, now, ContractHorizonCursor{}, settings)
		if err != nil || report.Stop != contractHorizonStopWorkers || report.CaughtUp || len(next.Ranges) != 2 {
			t.Fatalf("the new count did not end the run: %+v, cursor %+v, %v", report, next, err)
		}
		recorder.after = nil
		read := map[server.Id]int{}
		for _, batch := range recorder.take() {
			for _, contractId := range batch.contractIds {
				read[contractId] += 1
			}
		}

		split := horizonTestHandOn(t, next)
		report, last, err := RemoveContractsPastHorizon(ctx, now, split, settings)
		if err != nil || report.Stop != contractHorizonStopHorizon || !report.CaughtUp || len(last.Ranges) != 3 || len(report.Workers) != 3 {
			t.Fatalf("the next run did not read the pass with three workers: %+v, cursor %+v, %v", report, last, err)
		}
		three := split.rangesFor(3, now)
		for _, batch := range recorder.take() {
			for _, contractId := range batch.contractIds {
				if !three[batch.worker].ContractId.Less(contractId) {
					t.Fatalf("worker %d of three read %s, not past where its range starts, %s", batch.worker, contractId, three[batch.worker].ContractId)
				}
				read[contractId] += 1
			}
		}
		for _, contract := range contracts {
			if rows, _ := countHorizonTestRows(t, ctx, contract.contractId); rows != [6]int{} || read[contract.contractId] != 1 {
				t.Fatalf("contract %s read %d times, rows %v", contract.contractId, read[contract.contractId], rows)
			}
		}
	})
}

// Contracts past the horizon shaped as the reaper meets most of them on Main:
// settled with usage, so the archive trigger copies each, with two closes,
// an escrow, an unpaid sweep and two close reports, inserted in bulk.
func insertHorizonThroughputTestContracts(t testing.TB, ctx context.Context, f netEscrowOrderingTestFixture, contractIds []server.Id, createTimes []time.Time) {
	t.Helper()
	usage, err := json.Marshal(&contractUsageSnapshot{Version: 1, ByteCount: 1024, Providers: []contractProviderUsage{
		{ClientId: f.destinationId, NetworkId: f.destinationNetworkId, ByteCount: 1024},
	}})
	server.Raise(err)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_contract
			(contract_id,source_network_id,source_id,destination_network_id,destination_id,payer_network_id,
			 transfer_byte_count,create_time,close_time,outcome,dispute,provider_usage,usage_origin_is_source)
			SELECT contract_id,$3,$4,$5,$6,$3,1024,create_time,create_time + interval '1 hour','settled',false,$7::jsonb,true
			FROM unnest($1::uuid[],$2::timestamp[]) AS minted(contract_id,create_time)`,
			contractIds, createTimes, f.sourceNetworkId, f.sourceId, f.destinationNetworkId, f.destinationId, string(usage)))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO contract_close(contract_id,party,used_transfer_byte_count)
			SELECT contract_id,party,0 FROM unnest($1::uuid[]) AS minted(contract_id)
			CROSS JOIN (VALUES ('source'),('destination')) AS parties(party)`, contractIds))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_escrow(contract_id,balance_id,balance_byte_count,settled)
			SELECT contract_id,$2,0,true FROM unnest($1::uuid[]) AS minted(contract_id)`, contractIds, f.balanceId))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_escrow_sweep
			(contract_id,balance_id,network_id,payout_byte_count,payout_net_revenue_nano_cents,payment_id,sweep_time)
			SELECT contract_id,$2,$3,0,0,NULL,create_time + interval '1 hour'
			FROM unnest($1::uuid[],$4::timestamp[]) AS minted(contract_id,create_time)`,
			contractIds, f.balanceId, f.destinationNetworkId, createTimes))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO contract_close_report(contract_id,party,report_id,used_transfer_byte_count,checkpoint)
			SELECT contract_id,party,gen_random_uuid(),0,party = 'source' FROM unnest($1::uuid[]) AS minted(contract_id)
			CROSS JOIN (VALUES ('source'),('destination')) AS parties(party)`, contractIds))
	}, server.TxReadCommitted, server.OptNoRetry())
}

// Sanity of the workers' throughput on the test database: one worker and then
// two delete the same count of contracts past the horizon, every one of them
// with its rows and its archive copy, and the rates are logged. The test
// database is shared and small, so the speedup is asserted only against
// URNETWORK_TEST_REAPER_MIN_SPEEDUP when it is set; on Main the delete's
// trigger time dominates, which two workers split.
func TestContractHorizonWorkersThroughput(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		now := server.NowUtc()
		const count = 12000
		rates := map[int]float64{}
		for iteration, workers := range []int{1, 2} {
			old := now.Add(-time.Duration(120+10*iteration) * 24 * time.Hour)
			contractIds := make([]server.Id, count)
			createTimes := make([]time.Time, count)
			for i := range contractIds {
				createTimes[i] = old.Add(time.Duration(i) * time.Millisecond).UTC()
				contractIds[i] = horizonTestContractId(createTimes[i])
			}
			insertHorizonThroughputTestContracts(t, ctx, f, contractIds, createTimes)
			server.Db(ctx, func(conn server.PgConn) {
				server.RaisePgResult(conn.Exec(ctx, `ANALYZE transfer_contract, contract_close, transfer_escrow, transfer_escrow_sweep, contract_close_report`))
			})

			settings := horizonTestSettings()
			settings.Workers = workers
			start := time.Now()
			report, _, err := RemoveContractsPastHorizon(ctx, now, ContractHorizonCursor{}, settings)
			elapsed := time.Since(start)
			if err != nil || !report.CaughtUp || report.Eligible != count || report.Archived != count || report.Deleted["transfer_escrow_sweep"] != count {
				t.Fatalf("%d workers did not delete every contract: %+v, %v", workers, report, err)
			}
			var left int
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM transfer_contract WHERE contract_id = ANY($1)`, contractIds).Scan(&left))
			})
			if left != 0 {
				t.Fatalf("%d workers left %d contracts", workers, left)
			}
			rates[workers] = float64(count) / elapsed.Seconds()
			t.Logf("%d workers: %d contracts in %d batches, %s, %.0f a second, per worker %v",
				workers, count, report.Batches, elapsed.Round(time.Millisecond), rates[workers], report.Workers)
		}
		speedup := rates[2] / rates[1]
		t.Logf("two workers delete %.2f times as fast as one", speedup)
		if value := os.Getenv("URNETWORK_TEST_REAPER_MIN_SPEEDUP"); value != "" {
			want, err := strconv.ParseFloat(value, 64)
			if err != nil {
				t.Fatal(fmt.Errorf("URNETWORK_TEST_REAPER_MIN_SPEEDUP: %w", err))
			}
			if speedup < want {
				t.Fatalf("two workers delete %.2f times as fast as one, want at least %.2f", speedup, want)
			}
		}
	})
}
