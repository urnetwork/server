// The contract horizon reaper's rescan at the production interval, a day
// (owner, 2026-12-14; a week from 2026-11-16): a pass that reached its horizon
// starts over a day after it began, and not before, so a contract it kept
// because it closed past the horizon is deleted within about a day of that
// close passing the horizon rather than a week. A contract day retires only
// once it holds at most a compaction's kept rows, so each such contract held
// its whole day until the rescan. A pass still behind its horizon when its
// interval ends reads on from its cursor and starts over once it reaches the
// horizon. A rescan is a pass like any other: each worker reads its range in
// batches of at most the batch size at its share of the rate. The interval is
// not in the cursor, so a build with another interval that runs the chain
// during a roll hands the cursor on unchanged.
package model

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The cursor as the next run's task args carry it.
func horizonTestHandOn(t testing.TB, cursor ContractHorizonCursor) ContractHorizonCursor {
	t.Helper()
	cursorJson, err := json.Marshal(cursor)
	if err != nil {
		t.Fatal(err)
	}
	var handedOn ContractHorizonCursor
	if err := json.Unmarshal(cursorJson, &handedOn); err != nil {
		t.Fatal(err)
	}
	return handedOn
}

// contract, closed six hours past the horizon of now: late, as the contracts
// of a debit backlog closed hours after their mint. A pass at now keeps it as
// recent_close; from six hours on its close is past the horizon.
func closeHorizonTestContractLate(contract *horizonTestContract, now time.Time, horizon time.Duration) *horizonTestContract {
	contract.closeTime = horizonTestPointer(now.Add(-horizon + 6*time.Hour))
	return contract
}

// A pass that kept a contract because it closed past the horizon
// (recent_close), then reached the horizon, reads nothing behind its cursor
// until it starts over. With the production interval it starts over exactly a
// day after it began: a run a millisecond before keeps the cursor, the first
// run at the day starts a new pass, and that pass deletes the contract, whose
// close passed the horizon six hours after the first read. A run of a build
// with the weekly interval, as during a roll, keeps the pass and hands its
// cursor on unchanged. Before, with the weekly interval, the run at the day
// kept the pass, and the contract, with the contract day it holds, waited six
// days more.
func TestContractHorizonCaughtUpPassStartsOverAfterADay(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		const day = 24 * time.Hour
		now := server.NowUtc().Truncate(time.Millisecond)
		settings := horizonTestSettings()
		// production's interval, which the test settings set aside
		settings.RescanInterval = DefaultContractHorizonSettings().RescanInterval
		horizon := settings.horizon()

		closedLate := closeHorizonTestContractLate(newHorizonTestContract(now.Add(-horizon-10*day), "settled"), now, horizon)
		insertHorizonTestContracts(t, ctx, f, closedLate)
		before, _ := countHorizonTestRows(t, ctx, closedLate.contractId)

		report, next, err := RemoveContractsPastHorizon(ctx, now, ContractHorizonCursor{}, settings)
		if err != nil || !report.CaughtUp || report.Protected[contractHorizonProtectedRecentClose] != 1 || report.Eligible != 0 ||
			next.ContractId != closedLate.contractId || !next.PassStartTime.Equal(now) ||
			next.SkippedReasonCounts[contractHorizonProtectedRecentClose] != 1 {
			t.Fatalf("the pass did not keep the contract that closed past the horizon and reach the horizon: %+v, cursor %+v, %v", report, next, err)
		}

		// its close is past the horizon from six hours on, but the caught-up
		// pass reads nothing behind its cursor
		report, kept, err := RemoveContractsPastHorizon(ctx, now.Add(day-time.Millisecond), horizonTestHandOn(t, next), settings)
		if rows, _ := countHorizonTestRows(t, ctx, closedLate.contractId); err != nil || report.Scanned != 0 || !report.CaughtUp ||
			kept.ContractId != next.ContractId || !kept.PassStartTime.Equal(now) || rows != before {
			t.Fatalf("a pass that began less than a day ago started over: rows %v, %+v, cursor %+v, %v", rows, report, kept, err)
		}

		// a build with the weekly interval, still running during a roll
		weekly := *settings
		weekly.RescanInterval = 7 * day
		report, handedOn, err := RemoveContractsPastHorizon(ctx, now.Add(day), horizonTestHandOn(t, kept), &weekly)
		if rows, _ := countHorizonTestRows(t, ctx, closedLate.contractId); err != nil || report.Scanned != 0 || !report.CaughtUp ||
			handedOn.ContractId != next.ContractId || !handedOn.PassStartTime.Equal(now) || rows != before {
			t.Fatalf("a run with the weekly interval changed the pass: rows %v, %+v, cursor %+v, %v", rows, report, handedOn, err)
		}

		report, restarted, err := RemoveContractsPastHorizon(ctx, now.Add(day), horizonTestHandOn(t, handedOn), settings)
		if rows, _ := countHorizonTestRows(t, ctx, closedLate.contractId); err != nil || !report.CaughtUp ||
			restarted.ContractId != (server.Id{}) || !restarted.PassStartTime.Equal(now.Add(day)) || len(restarted.SkippedReasonCounts) != 0 || rows != before {
			t.Fatalf("a caught-up pass that began a day ago did not start over: rows %v, %+v, cursor %+v, %v", rows, report, restarted, err)
		}

		report, _, err = RemoveContractsPastHorizon(ctx, now.Add(day), horizonTestHandOn(t, restarted), settings)
		if rows, archived := countHorizonTestRows(t, ctx, closedLate.contractId); err != nil || rows != [6]int{} || archived != 1 ||
			report.Eligible != 1 || report.Protected[contractHorizonProtectedRecentClose] != 0 || !report.CaughtUp {
			t.Fatalf("the new pass did not delete the contract whose close passed the horizon: rows %v (contract, close, escrow, sweep, extender, report), archived %d, %+v, %v",
				rows, archived, report, err)
		}
	})
}

// A pass still behind its horizon when its interval ends is not started over:
// its next run reads on from its cursor, past the contracts it read before,
// and starts the new pass only once it reaches the horizon. The new pass then
// reads again what the old one kept.
func TestContractHorizonPassBehindItsHorizonReadsOnPastItsInterval(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		const day = 24 * time.Hour
		now := server.NowUtc().Truncate(time.Millisecond)
		settings := horizonTestSettings()
		settings.RescanInterval = DefaultContractHorizonSettings().RescanInterval
		// two contracts a batch, so the pass takes more than one
		settings.BatchSize = 2
		settings.MinBatchSize = 2
		settings.TargetBatchDuration = time.Hour

		unsettledAt := func(createTime time.Time) *horizonTestContract {
			contract := newHorizonTestContract(createTime, "canceled")
			contract.settled = false
			return contract
		}
		keptFirst := unsettledAt(now.Add(-120 * day))
		eligibleFirst := newHorizonTestContract(now.Add(-119*day), "canceled")
		eligibleLast := newHorizonTestContract(now.Add(-118*day), "canceled")
		keptLast := unsettledAt(now.Add(-117 * day))
		insertHorizonTestContracts(t, ctx, f, keptFirst, eligibleFirst, eligibleLast, keptLast)
		present := func(contract *horizonTestContract) bool {
			rows, _ := countHorizonTestRows(t, ctx, contract.contractId)
			return rows[0] == 1
		}

		// the run stops after its first batch, short of the horizon
		runCtx, cancelRun := context.WithCancel(ctx)
		defer cancelRun()
		observeHorizonTestBatches(t, func(batch int, last server.Id) {
			if batch == 1 {
				cancelRun()
			}
		})
		report, next, err := RemoveContractsPastHorizon(runCtx, now, ContractHorizonCursor{}, settings)
		if err != nil || report.Stop != contractHorizonStopCanceled || report.CaughtUp || report.Scanned != 2 ||
			next.ContractId != eligibleFirst.contractId || !next.PassStartTime.Equal(now) || present(eligibleFirst) || !present(keptFirst) {
			t.Fatalf("the first run did not stop after one batch, behind the horizon: %+v, cursor %+v, %v", report, next, err)
		}
		observeHorizonTestBatches(t, nil)

		// an hour past the interval the pass is still behind its horizon
		later := now.Add(settings.RescanInterval + time.Hour)
		report, restarted, err := RemoveContractsPastHorizon(ctx, later, horizonTestHandOn(t, next), settings)
		if err != nil || !report.CaughtUp || report.Scanned != 2 || report.Eligible != 1 || report.Protected[contractHorizonProtectedUnsettled] != 1 {
			t.Fatalf("the pass did not read on from its cursor to the horizon: %+v, cursor %+v, %v", report, restarted, err)
		}
		if present(eligibleLast) || !present(keptFirst) || !present(keptLast) {
			t.Fatal("the run past the interval deleted the wrong contracts")
		}
		if restarted.ContractId != (server.Id{}) || !restarted.PassStartTime.Equal(later) {
			t.Fatalf("the pass that reached its horizon past the interval did not start over: cursor %+v", restarted)
		}

		report, _, err = RemoveContractsPastHorizon(ctx, later, horizonTestHandOn(t, restarted), settings)
		if err != nil || !report.CaughtUp || report.Scanned != 2 || report.Protected[contractHorizonProtectedUnsettled] != 2 {
			t.Fatalf("the new pass did not read again what the old one kept: %+v, %v", report, err)
		}
	})
}

// A rescan reads as any pass does: from the oldest contract, each worker reads
// its range in batches of at most the batch size and waits out its share of
// the rate after each, so the daily reread of what the passes kept never
// reads faster, or in larger batches, than the pass reads at the horizon. At a
// rate whose wait after one batch outlasts the run, the rescan's run reads one
// batch of each range and stops for its budget; an unpaced run then reads the
// rest, still in batches of at most the batch size.
func TestContractHorizonRescanKeepsTheRateAndBatchSize(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		const day = 24 * time.Hour
		now := server.NowUtc().Truncate(time.Millisecond)
		settings := horizonTestSettings()
		// production's interval, which the test settings set aside
		settings.RescanInterval = DefaultContractHorizonSettings().RescanInterval
		settings.Workers = 2
		// two contracts a batch, which the adaptive size keeps
		settings.BatchSize = 2
		settings.MinBatchSize = 2
		settings.TargetBatchDuration = time.Hour
		horizon := settings.horizon()

		// three contracts in each worker's range, alternately, each closed past
		// the horizon, so the first pass keeps all six
		closedLate := make([]*horizonTestContract, 6)
		for i := range closedLate {
			contract := newHorizonTestRangeContract(now.Add(-horizon-10*day+time.Duration(i)*time.Second), "canceled", byte(0x10+0x80*(i%2)))
			closedLate[i] = closeHorizonTestContractLate(contract, now, horizon)
		}
		insertHorizonTestContracts(t, ctx, f, closedLate...)
		present := func() (count int) {
			for _, contract := range closedLate {
				rows, _ := countHorizonTestRows(t, ctx, contract.contractId)
				count += rows[0]
			}
			return
		}

		report, next, err := RemoveContractsPastHorizon(ctx, now, ContractHorizonCursor{}, settings)
		if err != nil || !report.CaughtUp || report.Protected[contractHorizonProtectedRecentClose] != 6 || report.Eligible != 0 || len(next.Ranges) != 2 {
			t.Fatalf("the pass did not keep the six contracts that closed past the horizon: %+v, cursor %+v, %v", report, next, err)
		}

		// an interval later every close is past the horizon, and each range's
		// pass starts over
		later := now.Add(settings.RescanInterval)
		report, restarted, err := RemoveContractsPastHorizon(ctx, later, horizonTestHandOn(t, next), settings)
		if err != nil || !report.CaughtUp || report.Scanned != 0 || len(restarted.Ranges) != 2 {
			t.Fatalf("the caught-up pass did not reach the horizon: %+v, cursor %+v, %v", report, restarted, err)
		}
		for i, workerRange := range restarted.Ranges {
			if workerRange.ContractId != (server.Id{}) || !workerRange.PassStartTime.Equal(later) {
				t.Fatalf("range %d's pass did not start over: %+v", i, workerRange)
			}
		}

		// the rescan at 0.002 contracts a second, 0.001 for each worker: after
		// a batch of two, each waits over half an hour, past the run's budget
		recorder := recordHorizonTestWorkerBatches(t)
		paced := *settings
		paced.DefaultMaxRowsPerSecond = 0.002
		paced.RunBudget = 3 * time.Second
		report, next, err = RemoveContractsPastHorizon(ctx, later, horizonTestHandOn(t, restarted), &paced)
		batches := recorder.take()
		if err != nil || report.Stop != contractHorizonStopBudget || report.CaughtUp || report.Batches != 2 || report.Eligible != 4 || present() != 2 {
			t.Fatalf("the paced rescan did not read one batch of each range and stop for its budget: %d present, %+v, %v", present(), report, err)
		}
		for worker := range 2 {
			var sizes []int
			for _, batch := range batches {
				if batch.worker == worker {
					sizes = append(sizes, len(batch.contractIds))
				}
			}
			if len(sizes) != 1 || sizes[0] != settings.BatchSize {
				t.Fatalf("worker %d's paced rescan read batches of %v, not one batch of %d", worker, sizes, settings.BatchSize)
			}
		}

		// unpaced, the rest goes, still in batches of at most two
		report, _, err = RemoveContractsPastHorizon(ctx, later, horizonTestHandOn(t, next), settings)
		batches = recorder.take()
		if err != nil || !report.CaughtUp || report.Eligible != 2 || present() != 0 || len(batches) == 0 {
			t.Fatalf("the rescan did not delete the rest: %d present, %+v, %v", present(), report, err)
		}
		for _, batch := range batches {
			if settings.BatchSize < len(batch.contractIds) {
				t.Fatalf("worker %d's rescan read a batch of %d, over %d", batch.worker, len(batch.contractIds), settings.BatchSize)
			}
		}
	})
}
