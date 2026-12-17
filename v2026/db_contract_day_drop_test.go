// The root cause of S1's lock storm on Main (2026-12-13): every try of a day's
// drop took ACCESS EXCLUSIVE on the six contract parents, waited up to 1 s
// for the horizon reaper's batches (2.4 to 2.7 s, younger than the
// admission's 5 s), timed out, and queued every contract statement behind it
// meanwhile; and it tried again every 15 minutes. Since 2026-12-14 a day's
// leaves are detached with DETACH PARTITION ... CONCURRENTLY, which waits for
// the parents' holders without queueing anything behind it, and a failed try
// backs off. These tests use only what the build before had, so each runs
// against it too and fails there for its root cause.
package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// Holds mode on each of tables' parents alone (ONLY), in a transaction of its
// own on the maintenance pool, as a reaper batch or a reader holds them, until
// release; returns the holder's backend pid.
func testContractHoldParents(t testing.TB, ctx context.Context, tables []string, mode string) (pid uint32, release func()) {
	t.Helper()
	pids := make(chan uint32, 1)
	releaseHolder := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- contractPartitionTx(ctx, func(tx PgTx) {
			locked := []string{}
			for _, table := range tables {
				locked = append(locked, "ONLY public."+quoteIdentifier(table))
			}
			RaisePgResult(tx.Exec(ctx, fmt.Sprintf("LOCK TABLE %s IN %s MODE", strings.Join(locked, ", "), mode)))
			pids <- tx.Conn().PgConn().PID()
			select {
			case <-releaseHolder:
			case <-ctx.Done():
			}
		})
	}()
	select {
	case pid = <-pids:
	case err := <-done:
		t.Fatalf("the parent holder failed: %v", err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			close(releaseHolder)
			if err := <-done; err != nil {
				t.Errorf("the parent holder failed: %v", err)
			}
		})
	}
	t.Cleanup(release)
	return
}

// Whether any lock request waits for pid's locks now.
func testContractWaitsFor(t testing.TB, ctx context.Context, pid uint32) bool {
	t.Helper()
	return testContractPartitionScalar[bool](t, ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_locks AS waiting
		WHERE NOT waiting.granted AND $1::int = ANY(pg_blocking_pids(waiting.pid)))`, pid)
}

// One maintenance run in the background; its report on the channel.
func testContractMaintainAsync(ctx context.Context, now time.Time, cursor ContractRetentionCursor, budget time.Duration, settings *ContractDayRetirementSettings) <-chan *ContractPartitionReport {
	reportDone := make(chan *ContractPartitionReport, 1)
	go func() {
		report, _ := maintainContractPartitions(ctx, now, cursor, budget, settings)
		reportDone <- report
	}()
	return reportDone
}

// The day r expires at now with the reaper's horizon at its floor; the days
// before it expired earlier. A run a minute before retires those, and creates
// and analyzes the partitions at now, so the run at now retires r alone.
func testContractDayExpiry(t testing.TB, ctx context.Context, r PartitionRange) (horizonCtx context.Context, now time.Time) {
	t.Helper()
	horizonCtx = WithContractHorizon(ctx, ContractDayRetentionFloor)
	now = r.Upper.Add(ContractDayRetentionFloor + DefaultContractDayRetirementSettings().RetireDelay)
	report, _ := maintainContractPartitions(horizonCtx, now.Add(-time.Minute), ContractRetentionCursor{}, time.Minute, testContractDaySettings())
	connect.AssertEqual(t, testContractDayExists(t, ctx, r), []bool{true, true, true, true, true, true})
	if 0 < len(report.Blocked) {
		t.Fatalf("the days before %s did not retire: %+v", r.Lower.Format(time.DateOnly), report.Blocked)
	}
	return
}

// A day's drop outwaits a transaction that holds the contract parents longer
// than the old drop's 1 s bound (here 1.5 s past the drop's request, as a
// reaper batch of 2.4 to 2.7 s held them on Main), and while it waits an
// application statement on the parents runs at once. The build before took
// ACCESS EXCLUSIVE on the six parents: the application statement queued behind
// its request and ran out of its lock timeout, and the request itself ran out
// of its 1 s, so the day stayed ("drop: its lock was busy", every 15 minutes).
func TestContractDayDropOutwaitsTheParentsHolders(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		day := testContractDays(t, ctx)
		r := day(1)
		// a live contract on a later day, for the application's statement
		live := testContractIdAt(day(3).Lower.Add(time.Hour))
		testInsertContractRows(t, ctx, live, false)
		horizonCtx, now := testContractDayExpiry(t, ctx, r)
		settings := testContractDaySettings()

		holderPid, release := testContractHoldParents(t, ctx, ContractPartitionTables, "ROW EXCLUSIVE")
		reportDone := testContractMaintainAsync(horizonCtx, now, ContractRetentionCursor{}, time.Minute, settings)
		var report *ContractPartitionReport
		waited := false
		for report == nil && !waited {
			select {
			case report = <-reportDone:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(10 * time.Millisecond):
				waited = testContractWaitsFor(t, ctx, holderPid)
			}
		}
		if !waited {
			t.Fatalf("the drop never waited for the parents' holder: %+v", report)
		}

		// application statements on the parents while the drop waits, among
		// them the parent of the day's first leaf to go, bounded as the
		// application bounds its lock waits
		started := time.Now()
		appErr := testContractTxWith(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `SET LOCAL lock_timeout = '200ms'`))
			for _, table := range []string{"contract_extender", "transfer_contract"} {
				var rows int64
				Raise(tx.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM public.%s WHERE contract_id = $1`, quoteIdentifier(table)), live).Scan(&rows))
				connect.AssertEqual(t, rows, int64(1))
			}
		})
		appWait := time.Since(started)

		// the holder outlasts the build before's 1 s bound, then ends
		time.Sleep(settings.LockTimeout + 500*time.Millisecond)
		release()
		report = <-reportDone

		if appErr != nil {
			t.Errorf("an application statement queued behind the drop for %s: %v", appWait, appErr)
		}
		if 0 < len(report.Blocked) {
			t.Fatalf("the day stayed: %+v", report.Blocked)
		}
		for _, leaf := range contractPartitionFamily.LeafNames(r) {
			if !slices.Contains(report.Dropped, leaf) {
				t.Errorf("%s was not dropped: %v", leaf, report.Dropped)
			}
		}
		connect.AssertEqual(t, testContractDayExists(t, ctx, r), []bool{false, false, false, false, false, false})
		// the live contract is untouched
		connect.AssertEqual(t, testContractPartitionScalar[int64](t, ctx, `SELECT count(*) FROM transfer_contract WHERE contract_id = $1`, live), int64(1))
	})
}

// A try that ended partway resumes on the next run: a concurrent detach cut
// off in its wait leaves its leaf pending detach (here transfer_contract's,
// which keeps the day listed), which only FINALIZE completes; a leaf an
// earlier try detached but did not drop is dropped as it is; and a day whose
// transfer_contract leaf was detached last and never dropped, so that the day
// is no longer listed, has that table dropped once it is empty. The build
// before detached every leaf again in one transaction: PostgreSQL refuses to
// detach a pending or a detached leaf, so the day stayed for good.
func TestContractDayDropResumesAnInterruptedTry(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		day := testContractDays(t, ctx)
		r := day(1)
		horizonCtx, now := testContractDayExpiry(t, ctx, r)
		anchor := contractPartitionFamily.LeafName("transfer_contract", r)
		extender := contractPartitionFamily.LeafName("contract_extender", r)

		// an earlier try's detach of the day's last leaf, cut off in its wait
		// for a transaction that holds the parent
		holderPid, release := testContractHoldParents(t, ctx, []string{"transfer_contract"}, "ACCESS SHARE")
		conn, err := AcquireMaintenanceDbConn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = conn.Exec(ctx, `SET lock_timeout = '300ms'`)
		if err == nil {
			_, err = conn.Exec(ctx, fmt.Sprintf(`ALTER TABLE public.transfer_contract DETACH PARTITION public.%s CONCURRENTLY`, quoteIdentifier(anchor)))
		}
		discardPgConnection(ctx, conn)
		if err == nil || !strings.Contains(err.Error(), "lock timeout") {
			t.Fatalf("the detach was not cut off in its wait for pid %d: %v", holderPid, err)
		}
		release()
		connect.AssertEqual(t, testContractPartitionScalar[bool](t, ctx, `SELECT inhdetachpending FROM pg_inherits WHERE inhrelid = to_regclass('public.' || $1)`, anchor), true)
		// and an earlier try's detach of the first leaf, which did not drop it
		MaintenanceDb(ctx, func(conn PgConn) {
			RaisePgResult(conn.Exec(ctx, fmt.Sprintf(`ALTER TABLE public.contract_extender DETACH PARTITION public.%s`, quoteIdentifier(extender))))
		})

		report, _ := maintainContractPartitions(horizonCtx, now, ContractRetentionCursor{}, time.Minute, testContractDaySettings())
		if 0 < len(report.Blocked) {
			t.Fatalf("the interrupted drop did not resume: %+v", report.Blocked)
		}
		connect.AssertEqual(t, testContractDayExists(t, ctx, r), []bool{false, false, false, false, false, false})

		// the next day's transfer_contract leaf detached and left behind once
		// its other leaves were dropped: the day is no longer listed
		next := day(2)
		MaintenanceDb(ctx, func(conn PgConn) {
			for _, table := range ContractPartitionTables[1:] {
				leaf := contractPartitionFamily.LeafName(table, next)
				RaisePgResult(conn.Exec(ctx, fmt.Sprintf(`ALTER TABLE public.%s DETACH PARTITION public.%s`, quoteIdentifier(table), quoteIdentifier(leaf))))
				RaisePgResult(conn.Exec(ctx, fmt.Sprintf(`DROP TABLE public.%s`, quoteIdentifier(leaf))))
			}
			RaisePgResult(conn.Exec(ctx, fmt.Sprintf(`ALTER TABLE public.transfer_contract DETACH PARTITION public.%s`, quoteIdentifier(contractPartitionFamily.LeafName("transfer_contract", next)))))
		})
		report, _ = maintainContractPartitions(horizonCtx, now.Add(testDay), ContractRetentionCursor{}, time.Minute, testContractDaySettings())
		if 0 < len(report.Blocked) {
			t.Fatalf("the left-behind table stayed: %+v", report.Blocked)
		}
		connect.AssertEqual(t, testContractDayExists(t, ctx, next), []bool{false, false, false, false, false, false})
	})
}

// A drop that fails backs off instead of trying again on the next run, 15
// minutes later: its first back-off is 30 minutes. Here a transaction holds
// the six parents throughout the first two runs, and the first run's budget
// ends the drop's wait. The second run requests no lock at all; the third,
// past the back-off and with the holder gone, drops the day, finalizing the
// leaf the first left pending detach. The build before tried again at every
// run, and every try queued the contract statements behind it.
func TestContractDayDropBacksOffAfterAFailedTry(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		day := testContractDays(t, ctx)
		r := day(1)
		horizonCtx, now := testContractDayExpiry(t, ctx, r)
		anchor := contractPartitionFamily.LeafName("transfer_contract", r)

		// the first try: the holder outlasts the run's budget
		_, release := testContractHoldParents(t, ctx, ContractPartitionTables, "ROW EXCLUSIVE")
		report, cursor := maintainContractPartitions(horizonCtx, now, ContractRetentionCursor{}, 6*time.Second, testContractDaySettings())
		release()
		if report.Blocked[anchor] == "" {
			t.Fatalf("the first try did not fail: %+v", report)
		}
		connect.AssertEqual(t, testContractDayExists(t, ctx, r)[0], true)

		// 15 minutes later, with a holder as young as the first try's: no try,
		// no lock request
		holderPid, release := testContractHoldParents(t, ctx, ContractPartitionTables, "ROW EXCLUSIVE")
		reportDone := testContractMaintainAsync(horizonCtx, now.Add(15*time.Minute), cursor, time.Minute, testContractDaySettings())
		var second *ContractPartitionReport
		for second == nil {
			select {
			case second = <-reportDone:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(10 * time.Millisecond):
				if testContractWaitsFor(t, ctx, holderPid) {
					release()
					second = <-reportDone
					t.Fatalf("the drop tried again 15 minutes after its failure (%q), and again: %q", report.Blocked[anchor], second.Blocked[anchor])
				}
			}
		}
		connect.AssertEqual(t, testContractDayExists(t, ctx, r)[0], true)
		if !strings.Contains(second.Blocked[anchor], "the next try waits until") {
			t.Fatalf("the day was not reported backing off: %+v", second.Blocked)
		}

		// past the back-off, with the holder gone, the day drops
		release()
		third, _ := maintainContractPartitions(horizonCtx, now.Add(31*time.Minute), cursor, time.Minute, testContractDaySettings())
		if 0 < len(third.Blocked) {
			t.Fatalf("the day stayed past its back-off: %+v", third.Blocked)
		}
		connect.AssertEqual(t, testContractDayExists(t, ctx, r), []bool{false, false, false, false, false, false})
	})
}
