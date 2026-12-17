// Real debit workers refuse acknowledged owner contention before financial or
// cleanup SQL. Durable journal custody survives both boundaries and later replay.
package model

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/server"
)

// A held owner is waited for in its queue only up to the flush's bound (here
// a millisecond, while the owner stays held), then the fair pass skips it and
// flushes the next grant.
func TestAsyncDebitBusyAdmissionAdvancesFairCursor(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		first := newNetEscrowOrderingTestFixture(t, ctx)
		second := newNetEscrowOrderingTestFixture(t, ctx)
		replacement := second.balanceId
		replacement[15] = first.balanceId[15]
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET balance_id=$2 WHERE balance_id=$1`, second.balanceId, replacement))
		})
		second.balanceId = replacement
		if second.balanceId.Less(first.balanceId) {
			first, second = second, first
		}
		for _, fixture := range []netEscrowOrderingTestFixture{first, second} {
			contract := createRedisAdmissionTest(ctx, fixture, 100)
			_ = createRedisAdmissionTest(ctx, fixture, 200)
			_ = asyncDebitTestSettle(ctx, contract.ContractId, 11)
		}
		var reruns atomic.Int32
		ctx = server.Testing_WithTxRerunHook(ctx, func() { reruns.Add(1) })
		release := holdTransferBalanceTestOwner(t, ctx, []server.Id{first.balanceId})
		defer release()
		key := server.NewPgOwnershipKey("transfer_balance", first.balanceId)
		waiting, refused, admitted := 0, 0, 0
		observed := server.Testing_WithPgOwnershipObservation(testingWithTransferDebitOwnerWait(ctx, time.Millisecond), func(event server.PgOwnershipEvent) {
			if !slices.Contains(event.Keys, key) {
				return
			}
			switch event.Kind {
			case server.PgOwnershipWaiting:
				waiting++
			case server.PgOwnershipRefused:
				refused++
			case server.PgOwnershipAdmitted:
				admitted++
			}
		})
		result, err := FlushTransferDebits(observed, transferDebitShard(first.balanceId), nil, 64)
		if err != nil || waiting != 1 || refused != 1 || admitted != 0 || result.Balances != 2 ||
			result.Applied != 1 || result.Released != 1 || result.Busy != 1 || result.Failed != 0 || result.LastBalanceId != nil {
			t.Fatal("held admission waited past its bound, entered financial SQL or prevented independent progress", result, err, waiting, refused, admitted)
		}
		credit, pending, applied := asyncDebitTestState(t, ctx, first.balanceId)
		if credit != 1000 || pending != 1 || applied != 0 || Testing_NetEscrowByteCount(ctx, first.balanceId) != 300 {
			t.Fatal("refused owner changed pending debit or neighboring reservation", credit, pending, applied)
		}
		credit, pending, applied = asyncDebitTestState(t, ctx, second.balanceId)
		if credit != 989 || pending+applied != 0 || Testing_NetEscrowByteCount(ctx, second.balanceId) != 200 {
			t.Fatal("independent payer did not finish with its neighbor intact", credit, pending, applied)
		}
		release()
		result, err = FlushTransferDebits(ctx, transferDebitShard(first.balanceId), result.LastBalanceId, 64)
		if err != nil || result.Applied != 1 || result.Released != 1 || result.Busy != 0 || result.Failed != 0 {
			t.Fatal("released owner did not resume its retained debit exactly once", result, err)
		}
		result, err = FlushTransferDebits(ctx, transferDebitShard(first.balanceId), result.LastBalanceId, 64)
		credit, pending, applied = asyncDebitTestState(t, ctx, first.balanceId)
		if err != nil || result.Balances != 0 || credit != 989 || pending+applied != 0 ||
			Testing_NetEscrowByteCount(ctx, first.balanceId) != 200 || reruns.Load() != 0 {
			t.Fatal("fair retry lost journal custody, repeated a debit or reran a transaction", result, err, credit, pending, applied)
		}
	})
}

// Holds the first Redis release pipeline of one grant until resume closes:
// the batch's apply has committed and its cleanup has not begun. The flush
// releases with release-debited, which keeps the sidecar's debited floor
// (DESIGN-DETAILS 13.2.2), and release elsewhere.
type asyncDebitPausedReleaseHook struct {
	key     string
	reached chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (self *asyncDebitPausedReleaseHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (self *asyncDebitPausedReleaseHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return next
}
func (self *asyncDebitPausedReleaseHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, commands []redis.Cmder) error {
		for _, command := range commands {
			a := command.Args()
			if !redisScriptCommand(command) || len(a) <= 3 {
				continue
			}
			if keyCount, ok := a[2].(int); ok && 0 < keyCount && 3+keyCount < len(a) && a[3] == self.key &&
				(a[3+keyCount] == "release" || a[3+keyCount] == "release-debited") {
				paused := false
				self.once.Do(func() { paused = true; close(self.reached) })
				if paused {
					select {
					case <-self.resume:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				break
			}
		}
		return next(ctx, commands)
	}
}

// The batch's apply has committed and its Redis release runs while the batch
// still holds the grant's owner: a deadline turn that probes then is refused,
// and the cleanup deletes the applied journal on the same admission, with no
// second wait. Before 2026-11-28 the cleanup admitted the owner again, so a
// turn in that gap made it wait behind the turn, or keep the applied rows past
// its bound, once per batch.
func TestAsyncDebitBatchHoldsItsOwnerThroughCleanup(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		fixture := newNetEscrowOrderingTestFixture(t, ctx)
		contract := createRedisAdmissionTest(ctx, fixture, 100)
		_ = createRedisAdmissionTest(ctx, fixture, 200)
		_ = asyncDebitTestSettle(ctx, contract.ContractId, 11)
		var reruns atomic.Int32
		ctx = server.Testing_WithTxRerunHook(ctx, func() { reruns.Add(1) })
		hook := &asyncDebitPausedReleaseHook{key: redisContractReservationKeys(fixture.balanceId)[0], reached: make(chan struct{}), resume: make(chan struct{})}
		var resumeOnce sync.Once
		resume := func() { resumeOnce.Do(func() { close(hook.resume) }) }
		defer resume()
		addRedisDeadlinePoolsHook(ctx, hook)
		key := server.NewPgOwnershipKey("transfer_balance", fixture.balanceId)
		var waiting, refused, admitted, released atomic.Int32
		// The paused release may outlast its production bound.
		flushCtx := testingWithTransferDebitFlushSettings(ctx, func(settings *transferDebitFlushSettings) { settings.RedisReleaseTimeout = 20 * time.Second })
		observed := server.Testing_WithPgOwnershipObservation(flushCtx, func(event server.PgOwnershipEvent) {
			if !slices.Contains(event.Keys, key) {
				return
			}
			switch event.Kind {
			case server.PgOwnershipWaiting:
				waiting.Add(1)
			case server.PgOwnershipRefused:
				refused.Add(1)
			case server.PgOwnershipAdmitted:
				admitted.Add(1)
			case server.PgOwnershipReleased:
				released.Add(1)
			}
		})
		type flushResult struct {
			applied  int
			released int
			busy     bool
			err      error
		}
		done := make(chan flushResult, 1)
		go func() {
			applied, releasedCount, busy, err := flushTransferDebitBalance(observed, fixture.balanceId)
			done <- flushResult{applied: applied, released: releasedCount, busy: busy, err: err}
		}()
		joined := false
		defer func() {
			resume()
			if !joined {
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Error("debit cleanup participant did not join")
				}
			}
		}()
		select {
		case <-hook.reached:
		case result := <-done:
			joined = true
			t.Fatal("the batch returned before its Redis release", result)
		case <-ctx.Done():
			t.Fatal("the batch did not reach its Redis release", ctx.Err())
		}
		credit, pending, applied := asyncDebitTestState(t, ctx, fixture.balanceId)
		if credit != 989 || pending != 0 || applied != 1 {
			t.Fatal("the paused release did not follow the committed apply", credit, pending, applied)
		}
		if transferDebitTestTurnProbe(ctx, fixture.balanceId) {
			t.Fatal("a turn took the grant's owner between the batch's apply and its cleanup")
		}
		resume()
		var result flushResult
		select {
		case result = <-done:
			joined = true
		case <-ctx.Done():
			t.Fatal("the batch did not finish", ctx.Err())
		}
		if result.err != nil || result.applied != 1 || result.released != 1 || result.busy ||
			waiting.Load() != 0 || refused.Load() != 0 || admitted.Load() != 1 || released.Load() != 1 {
			t.Fatal("the batch did not delete its applied journal on its one admission", result, waiting.Load(), refused.Load(), admitted.Load(), released.Load())
		}
		credit, pending, applied = asyncDebitTestState(t, ctx, fixture.balanceId)
		if credit != 989 || pending+applied != 0 || Testing_NetEscrowByteCount(ctx, fixture.balanceId) != 200 || reruns.Load() != 0 {
			t.Fatal("the held cleanup changed accounting or the neighboring reservation", credit, pending, applied)
		}
	})
}
