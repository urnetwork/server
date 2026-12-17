// A queued admission waits in its key's lock queue ahead of later probes, for
// a bounded time, holding nothing else, and gives the key up after its bound.
package server

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
)

// Whether the backend waits for an advisory lock. The queued session holds no
// other lock, so its one waiting advisory lock is the key.
func queuedOwnedTxTestWaiting(t testing.TB, ctx context.Context, pid uint32) (waiting bool) {
	t.Helper()
	MaintenanceDb(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pid=$1 AND locktype='advisory' AND NOT granted)`, pid).Scan(&waiting))
	}, OptNoRetry())
	return
}

// The holder's release admits the queued session before a probe that follows
// the release at once, which a probe alone could not win. The queued business
// transaction runs once with the key held, and the session's lock bound ends
// with its admission.
func TestQueuedOwnedTxAdmitsAheadOfLaterProbes(t *testing.T) {
	ownedTransactionTestEnv(t, func(t testing.TB, ctx context.Context) {
		key := NewPgOwnershipKey("synthetic-queued-owned", NewId())
		held, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		resume := func() { releaseOnce.Do(func() { close(release) }) }
		holder := startOwnedTransactionTest(func() {
			OwnedTx(ctx, []PgOwnershipKey{key}, func(PgTx) {
				close(held)
				select {
				case <-release:
				case <-ctx.Done():
					Raise(ctx.Err())
				}
			}, TxReadCommitted, OptNoRetry())
		})
		defer func() {
			resume()
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			holder.join(t, cleanup)
		}()
		ownedTransactionTestAwait(t, ctx, held)

		var stateLock sync.Mutex
		var events []PgOwnershipEvent
		observed := Testing_WithPgOwnershipObservation(ctx, func(event PgOwnershipEvent) {
			stateLock.Lock()
			defer stateLock.Unlock()
			events = append(events, event)
		})
		entered, finish := make(chan struct{}), make(chan struct{})
		var finishOnce sync.Once
		proceed := func() { finishOnce.Do(func() { close(finish) }) }
		defer proceed()
		var admitted bool
		queued := startOwnedTransactionTest(func() {
			admitted = QueuedOwnedTx(observed, key, 20*time.Second, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, `INSERT INTO owned_tx_effect VALUES(1,17)`))
				close(entered)
				select {
				case <-finish:
				case <-ctx.Done():
					Raise(ctx.Err())
				}
			}, TxReadCommitted, OptNoRetry())
		})
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			stateLock.Lock()
			var pid uint32
			if 0 < len(events) && events[0].Kind == PgOwnershipWaiting {
				pid = events[0].BackendPid
			}
			stateLock.Unlock()
			if pid != 0 && queuedOwnedTxTestWaiting(t, ctx, pid) {
				break
			}
			select {
			case <-queued.done:
				t.Fatal("the queued admission returned while the key was held", queued.recovered, admitted)
			case <-ctx.Done():
				t.Fatal("the queued admission did not wait in the key's queue", ctx.Err())
			case <-ticker.C:
			}
		}
		if TryOwnedTx(ctx, []PgOwnershipKey{key}, func(PgTx) {}, TxReadCommitted, OptNoRetry()) {
			t.Fatal("a probe was admitted while the key was held")
		}
		resume()
		if recovered := holder.join(t, ctx); recovered != nil {
			t.Fatal("the holder did not finish", recovered)
		}
		ownedTransactionTestAwait(t, ctx, entered)
		if TryOwnedTx(ctx, []PgOwnershipKey{key}, func(PgTx) {}, TxReadCommitted, OptNoRetry()) {
			t.Fatal("a probe after the holder's release was admitted ahead of the queued session")
		}
		proceed()
		if recovered := queued.join(t, ctx); recovered != nil || !admitted {
			t.Fatal("the queued admission did not run its transaction", recovered, admitted)
		}
		stateLock.Lock()
		kinds := []PgOwnershipEventKind{}
		for _, event := range events {
			kinds = append(kinds, event.Kind)
		}
		stateLock.Unlock()
		if !slices.Equal(kinds, []PgOwnershipEventKind{PgOwnershipWaiting, PgOwnershipAdmitted, PgOwnershipReleased}) {
			t.Fatal("the queued admission did not wait, admit and release once", kinds)
		}
		MaintenanceDb(ctx, func(conn PgConn) {
			var exact bool
			Raise(conn.QueryRow(ctx, `SELECT count(*)=1 AND sum(amount)=17 FROM owned_tx_effect`).Scan(&exact))
			if !exact {
				t.Fatal("the queued transaction did not commit its effect once")
			}
		}, OptNoRetry())
	})
}

// A queued run is admitted ahead of a probe that follows the holder's release,
// as a queued transaction is, and then keeps the key across its transactions:
// between them its session is idle, outside any transaction, and still holds
// the key, so a probe is refused; each transaction owns the key. The run
// releases the key once, when it returns.
func TestQueuedOwnedRunHoldsItsKeyAcrossTransactions(t *testing.T) {
	ownedTransactionTestEnv(t, func(t testing.TB, ctx context.Context) {
		key := NewPgOwnershipKey("synthetic-queued-owned-run", NewId())
		held, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		resume := func() { releaseOnce.Do(func() { close(release) }) }
		holder := startOwnedTransactionTest(func() {
			OwnedTx(ctx, []PgOwnershipKey{key}, func(PgTx) {
				close(held)
				select {
				case <-release:
				case <-ctx.Done():
					Raise(ctx.Err())
				}
			}, TxReadCommitted, OptNoRetry())
		})
		defer func() {
			resume()
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			holder.join(t, cleanup)
		}()
		ownedTransactionTestAwait(t, ctx, held)

		var stateLock sync.Mutex
		var events []PgOwnershipEvent
		observed := Testing_WithPgOwnershipObservation(ctx, func(event PgOwnershipEvent) {
			stateLock.Lock()
			defer stateLock.Unlock()
			events = append(events, event)
		})
		between, finish := make(chan struct{}), make(chan struct{})
		var finishOnce sync.Once
		proceed := func() { finishOnce.Do(func() { close(finish) }) }
		defer proceed()
		var admitted, firstOwned, secondOwned bool
		queued := startOwnedTransactionTest(func() {
			admitted = QueuedOwnedRun(observed, key, 20*time.Second, func(run *PgOwnedRun) {
				run.Tx(ctx, func(tx PgTx) {
					firstOwned = TxOwnsKeys(tx, []PgOwnershipKey{key})
					RaisePgResult(tx.Exec(ctx, `INSERT INTO owned_tx_effect VALUES(1,17)`))
				}, TxReadCommitted)
				close(between)
				select {
				case <-finish:
				case <-ctx.Done():
					Raise(ctx.Err())
				}
				run.Tx(ctx, func(tx PgTx) {
					secondOwned = TxOwnsKeys(tx, []PgOwnershipKey{key})
					RaisePgResult(tx.Exec(ctx, `UPDATE owned_tx_effect SET amount=amount+6 WHERE id=1`))
				}, TxReadCommitted)
			})
		})
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		var pid uint32
		for {
			stateLock.Lock()
			if 0 < len(events) && events[0].Kind == PgOwnershipWaiting {
				pid = events[0].BackendPid
			}
			stateLock.Unlock()
			if pid != 0 && queuedOwnedTxTestWaiting(t, ctx, pid) {
				break
			}
			select {
			case <-queued.done:
				t.Fatal("the queued run returned while the key was held", queued.recovered, admitted)
			case <-ctx.Done():
				t.Fatal("the queued run did not wait in the key's queue", ctx.Err())
			case <-ticker.C:
			}
		}
		resume()
		if recovered := holder.join(t, ctx); recovered != nil {
			t.Fatal("the holder did not finish", recovered)
		}
		ownedTransactionTestAwait(t, ctx, between)
		// The first transaction committed; the session holds the key and is
		// idle outside any transaction.
		requirePgOwnershipHeld(t, ctx, pid, key)
		MaintenanceDb(ctx, func(conn PgConn) {
			var state string
			Raise(conn.QueryRow(ctx, `SELECT state FROM pg_stat_activity WHERE pid=$1`, pid).Scan(&state))
			if state != "idle" {
				t.Fatal("the run kept a transaction open between its transactions", state)
			}
		}, OptNoRetry())
		if TryOwnedTx(ctx, []PgOwnershipKey{key}, func(PgTx) {}, TxReadCommitted, OptNoRetry()) {
			t.Fatal("a probe was admitted between the run's transactions")
		}
		proceed()
		if recovered := queued.join(t, ctx); recovered != nil || !admitted || !firstOwned || !secondOwned {
			t.Fatal("the queued run did not run both transactions with the key", recovered, admitted, firstOwned, secondOwned)
		}
		if !TryOwnedTx(ctx, []PgOwnershipKey{key}, func(PgTx) {}, TxReadCommitted, OptNoRetry()) {
			t.Fatal("the run did not release the key when it returned")
		}
		stateLock.Lock()
		kinds := []PgOwnershipEventKind{}
		for _, event := range events {
			kinds = append(kinds, event.Kind)
		}
		stateLock.Unlock()
		if !slices.Equal(kinds, []PgOwnershipEventKind{PgOwnershipWaiting, PgOwnershipAdmitted, PgOwnershipReleased}) {
			t.Fatal("the queued run did not wait, admit and release once", kinds)
		}
		MaintenanceDb(ctx, func(conn PgConn) {
			var exact bool
			Raise(conn.QueryRow(ctx, `SELECT count(*)=1 AND sum(amount)=23 FROM owned_tx_effect`).Scan(&exact))
			if !exact {
				t.Fatal("the run's transactions did not commit their effects once")
			}
		}, OptNoRetry())
	})
}

// A transaction of a run that fails rolls back and leaves the run usable with
// the key still held; a run's transaction after the run returned refuses. A
// free key is admitted by the run's probe, with no wait.
func TestQueuedOwnedRunKeepsItsKeyThroughAFailedTransaction(t *testing.T) {
	ownedTransactionTestEnv(t, func(t testing.TB, ctx context.Context) {
		key := NewPgOwnershipKey("synthetic-queued-owned-run", NewId())
		var events []PgOwnershipEvent
		observed := Testing_WithPgOwnershipObservation(ctx, func(event PgOwnershipEvent) {
			events = append(events, event)
		})
		var kept *PgOwnedRun
		var failed any
		var probedAfterFailure bool
		admitted := QueuedOwnedRun(observed, key, 0, func(run *PgOwnedRun) {
			kept = run
			failed = captureDbErrorPanic(func() {
				run.Tx(ctx, func(tx PgTx) {
					RaisePgResult(tx.Exec(ctx, `INSERT INTO owned_tx_effect VALUES(1,5)`))
					RaisePgResult(tx.Exec(ctx, `INSERT INTO owned_tx_effect VALUES(1,7)`))
				}, TxReadCommitted)
			})
			probedAfterFailure = TryOwnedTx(ctx, []PgOwnershipKey{key}, func(PgTx) {}, TxReadCommitted, OptNoRetry())
			run.Tx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, `INSERT INTO owned_tx_effect VALUES(2,11)`))
			}, TxReadCommitted)
		})
		if !admitted || failed == nil || probedAfterFailure {
			t.Fatal("a failed transaction ended the run or gave up its key", admitted, failed, probedAfterFailure)
		}
		if recovered := captureDbErrorPanic(func() {
			kept.Tx(ctx, func(PgTx) { t.Error("a transaction ran after its run returned") }, TxReadCommitted)
		}); recovered == nil {
			t.Fatal("a run's transaction after the run returned did not refuse")
		}
		kinds := []PgOwnershipEventKind{}
		for _, event := range events {
			kinds = append(kinds, event.Kind)
		}
		if !slices.Equal(kinds, []PgOwnershipEventKind{PgOwnershipAdmitted, PgOwnershipReleased}) {
			t.Fatal("a free key's run did not admit and release once", kinds)
		}
		MaintenanceDb(ctx, func(conn PgConn) {
			var exact bool
			Raise(conn.QueryRow(ctx, `SELECT count(*)=1 AND sum(amount)=11 FROM owned_tx_effect`).Scan(&exact))
			if !exact {
				t.Fatal("the failed transaction kept an effect or the next one lost its own")
			}
		}, OptNoRetry())
	})
}

// A key held past the bound: the wait ends with a refusal, no business work,
// no key and no lock bound left on the session, and the checkout returned.
func TestQueuedOwnedTxRefusesAfterItsBound(t *testing.T) {
	ownedTransactionTestEnv(t, func(t testing.TB, ctx context.Context) {
		pop := Config.PushSimpleResource(MaintenancePgConfigResourceName, []byte("min_connections: 0\nmax_connections: 2\n"))
		defer pop()
		safeMaintenancePool.reset()
		defer safeMaintenancePool.reset()
		key := NewPgOwnershipKey("synthetic-queued-owned", NewId())
		held, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		resume := func() { releaseOnce.Do(func() { close(release) }) }
		holder := startOwnedTransactionTest(func() {
			OwnedTx(ctx, []PgOwnershipKey{key}, func(PgTx) {
				close(held)
				select {
				case <-release:
				case <-ctx.Done():
					Raise(ctx.Err())
				}
			}, TxReadCommitted, OptNoRetry())
		})
		defer func() {
			resume()
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			holder.join(t, cleanup)
		}()
		ownedTransactionTestAwait(t, ctx, held)
		var events []PgOwnershipEvent
		var refusedAcquired int32
		observed := Testing_WithPgOwnershipObservation(ctx, func(event PgOwnershipEvent) {
			events = append(events, event)
			if event.Kind == PgOwnershipRefused {
				refusedAcquired = safeMaintenancePool.open().Stat().AcquiredConns()
			}
		})
		calls := 0
		if QueuedOwnedTx(observed, key, 10*time.Millisecond, func(PgTx) { calls++ }, TxReadCommitted, OptNoRetry()) ||
			calls != 0 || len(events) != 2 || events[0].Kind != PgOwnershipWaiting || events[1].Kind != PgOwnershipRefused || refusedAcquired != 1 {
			t.Fatal("a wait past its bound entered business or kept its checkout", calls, refusedAcquired, events)
		}
		MaintenanceDb(ctx, func(conn PgConn) {
			// The holder has the pool's other session, so this is the one the
			// refused wait returned.
			var pid uint32
			var remaining int
			var unbounded bool
			Raise(conn.QueryRow(ctx, `SELECT pg_backend_pid(),
				(SELECT count(*) FROM pg_locks WHERE pid=pg_backend_pid() AND locktype='advisory'),
				(SELECT setting=reset_val FROM pg_settings WHERE name='lock_timeout')`).Scan(&pid, &remaining, &unbounded))
			if pid != events[0].BackendPid || remaining != 0 || !unbounded {
				t.Fatal("the refused wait left a key or its lock bound on its session", pid, events[0].BackendPid, remaining, unbounded)
			}
		}, OptNoRetry())
		resume()
		if recovered := holder.join(t, ctx); recovered != nil {
			t.Fatal("the holder did not finish", recovered)
		}
		if !QueuedOwnedTx(ctx, key, 10*time.Millisecond, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `INSERT INTO owned_tx_effect VALUES(2,23)`))
		}, TxReadCommitted, OptNoRetry()) {
			t.Fatal("a free key was not admitted by its probe")
		}
	})
}
