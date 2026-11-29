// A hot grant's debit flush behind deadline turns that take its owner back to
// back. On 2026-11-28 a Pro grant journaled 55 to 70 debits a second while
// its closes held its owner in turns with no gap between them. The flush
// waited out a turn before each batch's apply and another before its cleanup,
// so each visit of the grant drained a few batches, the grant's backlog
// outgrew its visits and its shard's oldest debit aged a second per second. A
// visit now waits out one turn and keeps the owner for all of its batches.
package model

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// One deadline turn: a probe of the grant's owner, as a deadline close turn
// admits it, that holds the owner until release. False when it was refused.
func startTransferDebitTestTurn(ctx context.Context, balanceId server.Id) (release func(), admitted bool, returnErr error) {
	entered, stop := make(chan struct{}), make(chan struct{})
	type turnResult struct {
		admitted bool
		err      error
	}
	done := make(chan turnResult, 1)
	go func() {
		var result turnResult
		server.HandleError(func() {
			result.admitted = server.TryOwnedTx(ctx, transferBalanceOwnershipKeys([]server.Id{balanceId}), func(server.PgTx) {
				close(entered)
				select {
				case <-stop:
				case <-ctx.Done():
				}
			}, server.TxReadCommitted, server.OptNoRetry())
		}, func(err error) { result.err = err })
		done <- result
	}()
	select {
	case <-entered:
	case result := <-done:
		return func() {}, false, result.err
	case <-ctx.Done():
		return func() {}, false, ctx.Err()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
		})
	}, true, nil
}

// Back-to-back turns of one grant. A turn takes the owner the moment the
// flush releases it, and ends when the flush waits for it in the owner's
// queue, for at most budget turns: each turn a flush waits out costs it page
// time, so past its budget a turn outlasts the flush's bounded wait, as a
// stream of turns outlasts a page in production.
type transferDebitTestTurns struct {
	ctx       context.Context
	balanceId server.Id
	budget    int
	waiting   chan uint32
	stateLock sync.Mutex
	release   func()
	waited    int
	taken     int
	errs      []error
}

func (self *transferDebitTestTurns) take() {
	release, admitted, err := startTransferDebitTestTurn(self.ctx, self.balanceId)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if err != nil || !admitted {
		self.errs = append(self.errs, err)
		return
	}
	self.release = release
	self.taken++
}

// Ends the current turn once the flush's session waits behind it, while the
// budget lasts.
func (self *transferDebitTestTurns) run(t testing.TB, done <-chan struct{}) {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		var pid uint32
		select {
		case pid = <-self.waiting:
		case <-done:
			return
		case <-self.ctx.Done():
			return
		}
		for !transferDebitTestOwnerQueued(t, self.ctx, pid) {
			select {
			case <-done:
				return
			case <-self.ctx.Done():
				return
			case <-ticker.C:
			}
		}
		var release func()
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if self.waited < self.budget && self.release != nil {
				release, self.release = self.release, nil
				self.waited++
			}
		}()
		if release != nil {
			release()
		}
	}
}

func (self *transferDebitTestTurns) stop() {
	var release func()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		release, self.release = self.release, nil
	}()
	if release != nil {
		release()
	}
}

// One hot grant with a backlog of four full batches and a partial one, then
// a cold grant on the same shard, flushed by the public page while deadline
// turns hold the hot grant's owner back to back. The page can afford to wait
// out two turns. The flush that admitted the owner again for each batch's
// apply and cleanup spent both on its first batch and left the grant busy
// with three quarters of its backlog; the visit waits out one turn, drains
// the whole backlog on that admission and still flushes the cold grant.
// Every step is ordered by an ownership event or by the flush's waiting lock
// in pg_locks; the bounded wait only ends a wait past the budget.
func TestAsyncDebitHotGrantDrainsItsBacklogBehindBackToBackOwnerTurns(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		const credit = ByteCount(1000000)
		const hotRows, coldRows = 4*512 + 37, 3
		newGrant := func() server.Id {
			networkId, clientId := server.NewId(), server.NewId()
			testingCreatePaymentClient(ctx, networkId, clientId)
			AddBasicTransferBalance(ctx, networkId, credit, server.NowUtc().Add(-time.Hour), server.NowUtc().Add(time.Hour))
			balances := GetActiveTransferBalances(ctx, networkId)
			if len(balances) != 1 {
				t.Fatalf("payer balances = %d, want one", len(balances))
			}
			return balances[0].BalanceId
		}
		// The hot grant sorts first on the shard, as the 2026-11-28 grant did.
		hotId, coldId := server.NewId(), server.NewId()
		coldId[15] = hotId[15]
		if coldId.Less(hotId) {
			hotId, coldId = coldId, hotId
		}
		shard := transferDebitShard(hotId)
		for _, grant := range []struct {
			id   server.Id
			rows int
		}{{id: hotId, rows: hotRows}, {id: coldId, rows: coldRows}} {
			created := newGrant()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET balance_id=$2 WHERE balance_id=$1`, created, grant.id))
				// Settled consumption of one byte a contract, pending its flush.
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_debit_journal (contract_id,balance_id,debit_byte_count,shard)
					SELECT gen_random_uuid(),$1,1,$2 FROM generate_series(1,$3)`, grant.id, shard, grant.rows))
			}, server.TxReadCommitted, server.OptNoRetry())
		}

		key := server.NewPgOwnershipKey("transfer_balance", hotId)
		turns := &transferDebitTestTurns{ctx: ctx, balanceId: hotId, budget: 2, waiting: make(chan uint32, 64)}
		turns.take()
		defer turns.stop()
		var eventLock sync.Mutex
		var waits, admissions, releases int
		observed := server.Testing_WithPgOwnershipObservation(testingWithTransferDebitOwnerWait(ctx, 10*time.Second), func(event server.PgOwnershipEvent) {
			if !slices.Contains(event.Keys, key) {
				return
			}
			switch event.Kind {
			case server.PgOwnershipWaiting:
				eventLock.Lock()
				waits++
				eventLock.Unlock()
				turns.waiting <- event.BackendPid
			case server.PgOwnershipAdmitted:
				eventLock.Lock()
				admissions++
				eventLock.Unlock()
			case server.PgOwnershipReleased:
				eventLock.Lock()
				releases++
				eventLock.Unlock()
				// The next turn takes the owner before the flush goes on.
				turns.take()
			}
		})
		done := make(chan struct{})
		driven := make(chan struct{})
		go func() {
			defer close(driven)
			turns.run(t, done)
		}()
		result, err := FlushTransferDebits(observed, shard, nil, 64)
		close(done)
		<-driven
		turns.stop()

		turns.stateLock.Lock()
		waited, taken, turnErrs := turns.waited, turns.taken, slices.Clone(turns.errs)
		turns.stateLock.Unlock()
		eventLock.Lock()
		flushWaits, flushAdmissions, flushReleases := waits, admissions, releases
		eventLock.Unlock()
		if len(turnErrs) != 0 {
			t.Fatal("a deadline turn did not take the released owner", turnErrs)
		}
		hotCredit, hotPending, hotApplied := asyncDebitTestState(t, ctx, hotId)
		coldCredit, coldPending, coldApplied := asyncDebitTestState(t, ctx, coldId)
		if hotPending != 0 || hotApplied != 0 || hotCredit != credit-hotRows {
			t.Fatalf("the hot grant kept %d pending and %d applied of its %d debits behind %d turns (credit %d): result=%+v err=%v",
				hotPending, hotApplied, hotRows, waited, hotCredit, result, err)
		}
		if err != nil || result.Failed != 0 || result.Busy != 0 || result.Balances != 2 ||
			result.Applied != hotRows+coldRows || result.Released != hotRows+coldRows || result.More || result.LastBalanceId != nil {
			t.Fatalf("the page did not drain both grants: result=%+v err=%v", result, err)
		}
		if coldPending != 0 || coldApplied != 0 || coldCredit != credit-coldRows {
			t.Fatal("the cold grant on the hot grant's shard was not flushed", coldCredit, coldPending, coldApplied)
		}
		// One wait, one admission and one release for the whole visit; the
		// next turn took the owner only after it.
		if waited != 1 || flushWaits != 1 || flushAdmissions != 1 || flushReleases != 1 || taken != 2 {
			t.Fatal("the hot grant's visit did not wait out exactly one turn", waited, flushWaits, flushAdmissions, flushReleases, taken)
		}
	})
}
