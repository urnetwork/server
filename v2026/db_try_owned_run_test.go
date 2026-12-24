// A try run admits its whole key set with one probe, never waits, and keeps
// every key across its transactions until it returns.
package server

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
)

// One of two keys held: the run's probe is refused at once, the run does not
// run and no key is left behind. Both free: the run is admitted, each of its
// transactions owns both keys, and between them its idle session still holds
// both, so a probe of either is refused. The run releases them once, when it
// returns.
func TestTryOwnedRunHoldsItsKeySetAcrossTransactions(t *testing.T) {
	ownedTransactionTestEnv(t, func(t testing.TB, ctx context.Context) {
		first := NewPgOwnershipKey("synthetic-try-owned-run", NewId())
		second := NewPgOwnershipKey("synthetic-try-owned-run", NewId())
		keys := []PgOwnershipKey{first, second}
		held, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		resume := func() { releaseOnce.Do(func() { close(release) }) }
		holder := startOwnedTransactionTest(func() {
			OwnedTx(ctx, []PgOwnershipKey{second}, func(PgTx) {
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
		kinds := func() []PgOwnershipEventKind {
			stateLock.Lock()
			defer stateLock.Unlock()
			kinds := []PgOwnershipEventKind{}
			for _, event := range events {
				kinds = append(kinds, event.Kind)
			}
			events = nil
			return kinds
		}
		ran := false
		if TryOwnedRun(observed, keys, func(*PgOwnedRun) { ran = true }, TxReadCommitted, OptNoRetry()) || ran {
			t.Fatal("a run was admitted while one of its keys was held", ran)
		}
		if got := kinds(); !slices.Equal(got, []PgOwnershipEventKind{PgOwnershipRefused}) {
			t.Fatal("a refused run did not refuse once, without waiting", got)
		}
		if !TryOwnedTx(ctx, []PgOwnershipKey{first}, func(PgTx) {}, TxReadCommitted, OptNoRetry()) {
			t.Fatal("a refused run left its free key held")
		}
		resume()
		if recovered := holder.join(t, ctx); recovered != nil {
			t.Fatal("the holder did not finish", recovered)
		}

		var firstOwned, secondOwned, probedBetween bool
		var pid uint32
		admitted := TryOwnedRun(observed, keys, func(run *PgOwnedRun) {
			run.Tx(ctx, func(tx PgTx) {
				firstOwned = TxOwnsKeys(tx, keys)
				Raise(tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
				RaisePgResult(tx.Exec(ctx, `INSERT INTO owned_tx_effect VALUES(1,17)`))
			}, TxReadCommitted)
			// The first transaction committed; the idle session holds both keys.
			requirePgOwnershipHeld(t, ctx, pid, first)
			requirePgOwnershipHeld(t, ctx, pid, second)
			probedBetween = TryOwnedTx(ctx, []PgOwnershipKey{first}, func(PgTx) {}, TxReadCommitted, OptNoRetry()) ||
				TryOwnedTx(ctx, []PgOwnershipKey{second}, func(PgTx) {}, TxReadCommitted, OptNoRetry())
			run.Tx(ctx, func(tx PgTx) {
				secondOwned = TxOwnsKeys(tx, keys)
				RaisePgResult(tx.Exec(ctx, `UPDATE owned_tx_effect SET amount=amount+6 WHERE id=1`))
			}, TxReadCommitted)
		}, TxReadCommitted, OptNoRetry())
		if !admitted || !firstOwned || !secondOwned || probedBetween {
			t.Fatal("the run did not keep both keys across its transactions", admitted, firstOwned, secondOwned, probedBetween)
		}
		if got := kinds(); !slices.Equal(got, []PgOwnershipEventKind{PgOwnershipAdmitted, PgOwnershipReleased}) {
			t.Fatal("the run did not admit and release its keys once", got)
		}
		if !TryOwnedTx(ctx, keys, func(PgTx) {}, TxReadCommitted, OptNoRetry()) {
			t.Fatal("the run did not release its keys when it returned")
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
