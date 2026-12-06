// Drive the production page traversal at explicit ownership transitions. The
// timeout cause is delivered after a completed balance, without timing a sleep.
package model

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A completed balance may use the page's last instant. No subsequent key can
// be read with that expired checkout budget, even when the balance was busy.
func TestAsyncDebitPageSkipsLookupAfterCompletedBalanceExpiresBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, busy := range []bool{false, true} {
			ctx := t.Context()
			bounded, cancel := context.WithTimeoutCause(ctx, 15*time.Second, errTransferDebitPageDeadline)
			first := server.NewId()
			lookups := 0
			applied, busyCount := 1, 0
			if busy {
				applied, busyCount = 0, 1
			}
			result, err := flushTransferDebitPage(ctx, bounded, 0, nil, 64, transferDebitPageOperations{
				nextBalance: func(pageCtx context.Context, _ int, _ *server.Id) *server.Id {
					lookups++
					if pageCtx.Err() != nil {
						panic(errors.Join(server.DbContextDoneError, pageCtx.Err(), pageCtx.Err()))
					}
					return &first
				},
				flushBalance: func(pageCtx context.Context, _ server.Id) (int, int, bool, error) {
					<-pageCtx.Done()
					return applied, applied, busy, nil
				},
			})
			cancel()
			if err != nil || lookups != 1 || result.LastBalanceId == nil || *result.LastBalanceId != first ||
				result.Balances != 1 || result.Applied != applied || result.Released != applied ||
				result.Busy != busyCount || result.Failed != 0 || !result.More {
				t.Fatalf("busy=%t: expired page made %d lookups, result=%+v err=%v", busy, lookups, result, err)
			}
		}
	})
}

// Both pgx's wrapped deadline and the pool's retained cancellation graph must
// yield the completed prefix when only the worker's page budget expired.
func TestAsyncDebitPageDeadlinePreservesVisitedCursor(t *testing.T) {
	for _, lookupErr := range []error{
		context.DeadlineExceeded,
		fmt.Errorf("synthetic query wrapper: %w", context.DeadlineExceeded),
		server.DbContextDoneError,
		fmt.Errorf("synthetic pool wrapper: %w", server.DbContextDoneError),
		context.Canceled,
		errors.Join(server.DbContextDoneError, context.Canceled, context.Canceled),
		errors.Join(server.DbContextDoneError, context.DeadlineExceeded, context.DeadlineExceeded),
		fmt.Errorf("synthetic joined pool wrapper: %w", errors.Join(server.DbContextDoneError, context.Canceled)),
		errors.Join(context.Canceled, fmt.Errorf("synthetic nested deadline: %w", errors.Join(server.DbContextDoneError, context.DeadlineExceeded))),
	} {
		ctx := t.Context()
		bounded, expire := context.WithCancelCause(ctx)
		first := server.NewId()
		lookups, flushes := 0, 0
		result, err := flushTransferDebitPage(ctx, bounded, 0, nil, 64, transferDebitPageOperations{
			nextBalance: func(_ context.Context, shard int, after *server.Id) *server.Id {
				lookups++
				if shard != 0 {
					t.Fatal("page changed its partition")
				}
				if lookups == 1 {
					if after != nil {
						t.Fatal("first lookup invented a cursor")
					}
					return &first
				}
				if after == nil || *after != first {
					t.Fatal("next lookup did not follow the completed balance")
				}
				expire(errTransferDebitPageDeadline)
				panic(lookupErr)
			},
			flushBalance: func(_ context.Context, id server.Id) (int, int, bool, error) {
				flushes++
				if id != first {
					t.Fatal("page flushed an unselected balance")
				}
				return 3, 3, false, nil
			},
		})
		expire(nil)
		if err != nil || lookups != 2 || flushes != 1 || result.Balances != 1 || result.Applied != 3 ||
			result.Released != 3 || result.Busy != 0 || result.Failed != 0 || !result.More ||
			result.LastBalanceId == nil || *result.LastBalanceId != first {
			t.Errorf("lookup error %v discarded completed page: result=%+v err=%v lookups=%d flushes=%d", lookupErr, result, err, lookups, flushes)
		}
	}
}

// A busy balance is visited but not paid. It still advances the fair cursor;
// Released=0 keeps the task's existing delayed continuation policy intact.
func TestAsyncDebitPageDeadlinePreservesBusyCursor(t *testing.T) {
	ctx := t.Context()
	bounded, expire := context.WithCancelCause(ctx)
	defer expire(nil)
	first := server.NewId()
	result, err := flushTransferDebitPage(ctx, bounded, 0, nil, 64, transferDebitPageOperations{
		nextBalance: func(_ context.Context, _ int, after *server.Id) *server.Id {
			if after == nil {
				return &first
			}
			expire(errTransferDebitPageDeadline)
			panic(server.DbContextDoneError)
		},
		flushBalance: func(context.Context, server.Id) (int, int, bool, error) { return 0, 0, true, nil },
	})
	if err != nil || result.Balances != 1 || result.Busy != 1 || result.Applied != 0 || result.Released != 0 ||
		result.Failed != 0 || !result.More || result.LastBalanceId == nil || *result.LastBalanceId != first {
		t.Fatalf("busy prefix lost its fair cursor or invented accounting: result=%+v err=%v", result, err)
	}
}

// A deadline is authority to checkpoint only this page's recorded progress.
// Parent cancellation, absent progress and unrelated or mixed failures stay loud.
func TestAsyncDebitPageDeadlineKeepsForeignFailures(t *testing.T) {
	unrelated := errors.New("synthetic next-key failure")
	foreignBudget := errors.New("synthetic unrelated context owner")
	for _, c := range []struct {
		name         string
		progress     bool
		pageCause    error
		cancelParent bool
		stopInFlush  bool
		lookupErr    error
	}{
		{name: "no_progress", pageCause: errTransferDebitPageDeadline, lookupErr: server.DbContextDoneError},
		{name: "parent_cancel", progress: true, cancelParent: true, lookupErr: server.DbContextDoneError},
		{name: "parent_and_page_cancel", progress: true, pageCause: errTransferDebitPageDeadline, cancelParent: true, lookupErr: server.DbContextDoneError},
		{name: "foreign_budget", progress: true, pageCause: foreignBudget, lookupErr: context.DeadlineExceeded},
		{name: "foreign_budget_before_lookup", progress: true, pageCause: foreignBudget, stopInFlush: true, lookupErr: context.DeadlineExceeded},
		{name: "parent_and_page_stopped_before_lookup", progress: true, pageCause: errTransferDebitPageDeadline, cancelParent: true, stopInFlush: true, lookupErr: server.DbContextDoneError},
		{name: "unexpected_query", progress: true, lookupErr: unrelated},
		{name: "unexpected_after_deadline", progress: true, pageCause: errTransferDebitPageDeadline, lookupErr: unrelated},
		{name: "mixed_error", progress: true, pageCause: errTransferDebitPageDeadline, lookupErr: errors.Join(context.DeadlineExceeded, unrelated)},
		{name: "unowned_pool_done", progress: true, lookupErr: server.DbContextDoneError},
		{name: "joined_no_progress", pageCause: errTransferDebitPageDeadline, lookupErr: errors.Join(server.DbContextDoneError, context.Canceled)},
		{name: "joined_parent_cancel", progress: true, pageCause: errTransferDebitPageDeadline, cancelParent: true, lookupErr: errors.Join(server.DbContextDoneError, context.Canceled)},
		{name: "joined_foreign_budget", progress: true, pageCause: foreignBudget, lookupErr: errors.Join(server.DbContextDoneError, context.Canceled)},
		{name: "joined_hard_cause", progress: true, pageCause: errTransferDebitPageDeadline, lookupErr: errors.Join(server.DbContextDoneError, unrelated, context.Canceled)},
		{name: "joined_unowned_stop", progress: true, lookupErr: errors.Join(server.DbContextDoneError, context.Canceled)},
	} {
		ctx, cancelParent := context.WithCancel(t.Context())
		bounded, expire := context.WithCancelCause(ctx)
		first, prior := server.NewId(), server.NewId()
		lookups := 0
		stop := func() {
			if c.pageCause != nil {
				expire(c.pageCause)
			}
			if c.cancelParent {
				cancelParent()
			}
		}
		result, err := flushTransferDebitPage(ctx, bounded, 0, &prior, 64, transferDebitPageOperations{
			nextBalance: func(_ context.Context, _ int, after *server.Id) *server.Id {
				lookups++
				if c.progress && lookups == 1 {
					if after == nil || *after != prior {
						t.Fatal("page lost its input cursor")
					}
					return &first
				}
				if !c.stopInFlush {
					stop()
				}
				panic(c.lookupErr)
			},
			flushBalance: func(context.Context, server.Id) (int, int, bool, error) {
				if c.stopInFlush {
					stop()
				}
				return 1, 1, false, nil
			},
		})
		expire(nil)
		cancelParent()
		if err != c.lookupErr {
			t.Errorf("%s changed failure: got %v want %v", c.name, err, c.lookupErr)
		}
		if c.progress {
			if result.LastBalanceId == nil || *result.LastBalanceId != first || result.Balances != 1 || result.Applied != 1 || result.Released != 1 {
				t.Errorf("%s corrupted the observed prefix: %+v", c.name, result)
			}
		} else if result.LastBalanceId != nil || result.Balances != 0 || result.Applied != 0 || result.Released != 0 {
			t.Errorf("%s invented progress: %+v", c.name, result)
		}
	}
}

// Exercise actual admission, settlement, debit, Redis release and journal
// deletion before interrupting the following real pool lookup. Its durable
// cursor must then resume the untouched payer without repeating either debit.
func TestAsyncDebitPageDeadlineResumesCommittedAccounting(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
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
		for _, f := range []netEscrowOrderingTestFixture{first, second} {
			contract := createRedisAdmissionTest(ctx, f, 100)
			asyncDebitTestSettle(ctx, contract.ContractId, 11)
		}
		bounded, expire := context.WithCancelCause(ctx)
		defer expire(nil)
		lookups := 0
		var observedLookupErr error
		result, err := flushTransferDebitPage(ctx, bounded, transferDebitShard(first.balanceId), nil, 64, transferDebitPageOperations{
			nextBalance: func(pageCtx context.Context, shard int, after *server.Id) *server.Id {
				lookups++
				if lookups == 2 {
					credit, pending, applied := asyncDebitTestState(t, ctx, first.balanceId)
					if credit != 989 || pending != 0 || applied != 0 || Testing_NetEscrowByteCount(ctx, first.balanceId) != 0 {
						t.Fatal("deadline seam preceded complete first-balance writeback")
					}
					expire(errTransferDebitPageDeadline)
					server.HandleError(func() { nextTransferDebitBalance(pageCtx, shard, after) }, func(err error) { observedLookupErr = err })
					if !errors.Is(observedLookupErr, server.DbContextDoneError) || !errors.Is(observedLookupErr, pageCtx.Err()) {
						t.Fatalf("real next-key checkout did not report its cancellation: %v", observedLookupErr)
					}
					panic(observedLookupErr)
				}
				return nextTransferDebitBalance(pageCtx, shard, after)
			},
			flushBalance: flushTransferDebitBalance,
		})
		if err != nil || observedLookupErr == nil || lookups != 2 || result.LastBalanceId == nil || *result.LastBalanceId != first.balanceId ||
			result.Balances != 1 || result.Applied != 1 || result.Released != 1 || result.Failed != 0 || !result.More {
			t.Fatalf("completed writeback could not checkpoint: result=%+v err=%v", result, err)
		}
		credit, pending, applied := asyncDebitTestState(t, ctx, second.balanceId)
		if credit != 1000 || pending != 1 || applied != 0 || Testing_NetEscrowByteCount(ctx, second.balanceId) != 100 {
			t.Fatal("interrupted lookup changed unvisited payer accounting")
		}
		next, err := FlushTransferDebits(ctx, transferDebitShard(first.balanceId), result.LastBalanceId, 64)
		if err != nil || next.Balances != 1 || next.Applied != 1 || next.Released != 1 || next.Failed != 0 || next.More || next.LastBalanceId != nil {
			t.Fatalf("continuation did not finish the untouched payer: result=%+v err=%v", next, err)
		}
		for _, f := range []netEscrowOrderingTestFixture{first, second} {
			credit, pending, applied := asyncDebitTestState(t, ctx, f.balanceId)
			if credit != 989 || pending != 0 || applied != 0 || Testing_NetEscrowByteCount(ctx, f.balanceId) != 0 {
				t.Fatal("deadline continuation repeated or lost durable consumption")
			}
		}
		replay, err := FlushTransferDebits(ctx, transferDebitShard(first.balanceId), nil, 64)
		if err != nil || replay.Balances != 0 || replay.Applied != 0 || replay.Released != 0 || replay.LastBalanceId != nil || replay.More {
			t.Fatal("completed page replay invented new consumption", replay, err)
		}
	})
}

// Serves one scripted batch per flush of each balance, then ends the shard.
type transferDebitPageScript struct {
	t       testing.TB
	order   []server.Id
	batches map[server.Id][]transferDebitPageBatch
	flushes map[server.Id]int
}

type transferDebitPageBatch struct {
	released int
	busy     bool
	err      error
}

func (self *transferDebitPageScript) operations() transferDebitPageOperations {
	return transferDebitPageOperations{
		nextBalance: func(_ context.Context, _ int, after *server.Id) *server.Id {
			if after == nil {
				return &self.order[0]
			}
			for i, id := range self.order {
				if id == *after && i+1 < len(self.order) {
					return &self.order[i+1]
				}
			}
			return nil
		},
		flushBalance: func(_ context.Context, id server.Id) (int, int, bool, error) {
			batches := self.batches[id]
			n := self.flushes[id]
			self.flushes[id] = n + 1
			if len(batches) == 0 {
				self.t.Fatal("page flushed an unscripted balance")
			}
			if len(batches) <= n {
				n = len(batches) - 1
			}
			batch := batches[n]
			return batch.released, batch.released, batch.busy, batch.err
		},
	}
}

func newTransferDebitPageScript(t testing.TB, batches ...[]transferDebitPageBatch) *transferDebitPageScript {
	script := &transferDebitPageScript{t: t, batches: map[server.Id][]transferDebitPageBatch{}, flushes: map[server.Id]int{}}
	for _, b := range batches {
		id := server.NewId()
		script.order = append(script.order, id)
		script.batches[id] = b
	}
	return script
}

// A hot balance drains its full batches in one page until a partial batch,
// then the page continues to the next balance with the summed accounting.
func TestAsyncDebitPageRepeatsFullBatchesForOneBalance(t *testing.T) {
	full := transferDebitPageBatch{released: defaultTransferDebitFlushSettings().BatchSize}
	script := newTransferDebitPageScript(t,
		[]transferDebitPageBatch{full, full, full, {released: 100}},
		[]transferDebitPageBatch{{released: 7}},
	)
	bounded, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	result, err := flushTransferDebitPage(t.Context(), bounded, 0, nil, 64, script.operations())
	hot, next := script.order[0], script.order[1]
	if err != nil || script.flushes[hot] != 4 || script.flushes[next] != 1 || result.Balances != 2 ||
		result.Released != 3*defaultTransferDebitFlushSettings().BatchSize+107 || result.Applied != result.Released ||
		result.Failed != 0 || result.More || result.LastBalanceId != nil {
		t.Fatalf("hot balance did not drain its full batches in one page: result=%+v flushes=%v err=%v", result, script.flushes, err)
	}
}

// The per-balance cap keeps the page's later balances; a capped full batch
// still asks the task to continue at once.
func TestAsyncDebitPageCapsRepeatedBatchesPerBalance(t *testing.T) {
	script := newTransferDebitPageScript(t,
		[]transferDebitPageBatch{{released: defaultTransferDebitFlushSettings().BatchSize}},
		[]transferDebitPageBatch{{released: 9}},
	)
	bounded, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	result, err := flushTransferDebitPage(t.Context(), bounded, 0, nil, 64, script.operations())
	hot, next := script.order[0], script.order[1]
	if err != nil || script.flushes[hot] != defaultTransferDebitFlushSettings().BatchesPerVisit || script.flushes[next] != 1 ||
		result.Released != defaultTransferDebitFlushSettings().BatchesPerVisit*defaultTransferDebitFlushSettings().BatchSize+9 || !result.More || result.Balances != 2 {
		t.Fatalf("repeated batches were not capped per balance: result=%+v flushes=%v err=%v", result, script.flushes, err)
	}
}

// Within the margin of the page deadline a full batch is not repeated, and
// the task is still asked to continue.
func TestAsyncDebitPageStopsRepeatingNearDeadline(t *testing.T) {
	script := newTransferDebitPageScript(t, []transferDebitPageBatch{{released: defaultTransferDebitFlushSettings().BatchSize}})
	bounded, cancel := context.WithTimeout(t.Context(), defaultTransferDebitFlushSettings().BatchMargin/2)
	defer cancel()
	result, err := flushTransferDebitPage(t.Context(), bounded, 0, nil, 64, script.operations())
	if err != nil || script.flushes[script.order[0]] != 1 || result.Released != defaultTransferDebitFlushSettings().BatchSize || !result.More {
		t.Fatalf("a full batch repeated inside the deadline margin: result=%+v flushes=%v err=%v", result, script.flushes, err)
	}
}

// A hot grant's visit that leaves the page less than one batch's margin ends
// the page. On 2026-11-28 the page went on into the next balances, and one of
// them met the page's deadline in its owner admission or its Redis release:
// it failed with "context deadline exceeded", which ended the page with a
// failure, delayed its successor and left that balance (and, after a release
// failure, its reservations) for the next traversal. The page now starts no
// balance it cannot finish and hands its cursor back with More, so the
// successor runs at once. The clock is synctest's.
func TestAsyncDebitPageStartsNoBalanceWithinTheBatchMargin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		bounded, cancel := context.WithTimeoutCause(ctx, 15*time.Second, errTransferDebitPageDeadline)
		defer cancel()
		full := defaultTransferDebitFlushSettings().BatchSize
		hot, cold := server.NewId(), server.NewId()
		lookups := 0
		flushes := map[server.Id]int{}
		var coldLeft time.Duration
		result, err := flushTransferDebitPage(ctx, bounded, 0, nil, 64, transferDebitPageOperations{
			nextBalance: func(_ context.Context, _ int, after *server.Id) *server.Id {
				lookups++
				switch {
				case after == nil:
					return &hot
				case *after == hot:
					return &cold
				}
				return nil
			},
			flushBalance: func(pageCtx context.Context, id server.Id) (int, int, bool, error) {
				flushes[id]++
				if id == cold {
					deadline, _ := pageCtx.Deadline()
					coldLeft = time.Until(deadline)
					return 1, 1, false, nil
				}
				// Each full batch of the hot grant takes 3 s of the page: four
				// start with at least the margin left, and leave 3 s.
				time.Sleep(3 * time.Second)
				return full, full, false, nil
			},
		})
		if flushes[cold] != 0 {
			t.Fatalf("the page started a balance with %s of its deadline left: result=%+v err=%v", coldLeft, result, err)
		}
		if err != nil || lookups != 1 || flushes[hot] != 4 || result.Balances != 1 || result.Applied != 4*full ||
			result.Released != 4*full || result.Failed != 0 || !result.More || result.LastBalanceId == nil || *result.LastBalanceId != hot {
			t.Fatalf("the spent page did not hand back its cursor: lookups=%d flushes=%v result=%+v err=%v", lookups, flushes, result, err)
		}
	})
}

// A busy batch is never repeated. A repeated batch that fails keeps the
// earlier batches' accounting and stops the page at that balance's cursor.
func TestAsyncDebitPageRepeatStopsOnBusyOrFailure(t *testing.T) {
	full := transferDebitPageBatch{released: defaultTransferDebitFlushSettings().BatchSize}
	bounded, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	busy := newTransferDebitPageScript(t, []transferDebitPageBatch{{released: defaultTransferDebitFlushSettings().BatchSize, busy: true}})
	result, err := flushTransferDebitPage(t.Context(), bounded, 0, nil, 64, busy.operations())
	if err != nil || busy.flushes[busy.order[0]] != 1 || result.Busy != 1 {
		t.Fatalf("a busy balance was flushed again: result=%+v flushes=%v err=%v", result, busy.flushes, err)
	}

	failing := newTransferDebitPageScript(t,
		[]transferDebitPageBatch{full, {err: errors.New("synthetic release failure")}},
		[]transferDebitPageBatch{{released: 1}},
	)
	result, err = flushTransferDebitPage(t.Context(), bounded, 0, nil, 64, failing.operations())
	hot, next := failing.order[0], failing.order[1]
	if err != nil || failing.flushes[hot] != 2 || failing.flushes[next] != 0 || result.Failed != 1 ||
		result.Released != defaultTransferDebitFlushSettings().BatchSize || result.LastBalanceId == nil || *result.LastBalanceId != hot {
		t.Fatalf("a failed repeat lost accounting or its cursor: result=%+v flushes=%v err=%v", result, failing.flushes, err)
	}
}
