// A balance whose debits outrun one visit per pass over its shard. The fair
// traversal visits each balance once per pass, at most BatchesPerVisit batches,
// so a grant that journals more than that per pass falls behind without bound
// (2026-11-29, shard 1). A page now first visits the balance of its shard's
// oldest pending debit once that debit is stale.
package model

import (
	"context"
	"encoding/binary"
	"errors"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/urnetwork/server/v2026"
)

// One shard as the page's scripted operations see it: a hot balance, first in
// key order, that journals inflow debits a second, and cold balances that each
// hold one pending debit whenever a pass reaches them. Every cost is synctest
// time.
type transferDebitPassSimulation struct {
	order    []server.Id
	index    map[server.Id]int
	hotRows  []time.Time
	inflow   float64
	inflowAt time.Time
	carry    float64
}

const (
	transferDebitSimColdVisit = 15 * time.Millisecond
	transferDebitSimBatchBase = 30 * time.Millisecond
	transferDebitSimBatchRow  = 600 * time.Microsecond
	// the page's two oldest-age reads
	transferDebitSimSample = 300 * time.Millisecond
	// the task's post, claim and checkout around each page
	transferDebitSimClaim = 700 * time.Millisecond
)

func newTransferDebitPassSimulation(coldCount int, inflow float64, backlog time.Duration) *transferDebitPassSimulation {
	sim := &transferDebitPassSimulation{index: map[server.Id]int{}, inflow: inflow, inflowAt: time.Now()}
	for i := range coldCount + 1 {
		var id server.Id
		binary.BigEndian.PutUint32(id[:4], uint32(i))
		id[15] = 1
		sim.index[id] = len(sim.order)
		sim.order = append(sim.order, id)
	}
	rows := int(inflow * backlog.Seconds())
	for i := range rows {
		sim.hotRows = append(sim.hotRows, sim.inflowAt.Add(-backlog+time.Duration(int64(backlog)*int64(i)/int64(rows))))
	}
	return sim
}

func (self *transferDebitPassSimulation) addInflow() {
	now := time.Now()
	elapsed := now.Sub(self.inflowAt)
	if elapsed <= 0 {
		return
	}
	exact := self.inflow*elapsed.Seconds() + self.carry
	n := int(exact)
	self.carry = exact - float64(n)
	for i := 1; i <= n; i++ {
		self.hotRows = append(self.hotRows, self.inflowAt.Add(time.Duration(int64(elapsed)*int64(i)/int64(n))))
	}
	self.inflowAt = now
}

func (self *transferDebitPassSimulation) oldestAge() time.Duration {
	if len(self.hotRows) == 0 {
		return 0
	}
	return time.Since(self.hotRows[0])
}

func (self *transferDebitPassSimulation) operations() transferDebitPageOperations {
	return transferDebitPageOperations{
		// the index read finds only balances that hold journal rows
		nextBalance: func(_ context.Context, _ int, after *server.Id) *server.Id {
			i := 0
			if after != nil {
				i = self.index[*after] + 1
			}
			for ; i < len(self.order); i++ {
				if i != 0 || 0 < len(self.hotRows) {
					return &self.order[i]
				}
			}
			return nil
		},
		flushBalance: func(_ context.Context, id server.Id) (int, int, bool, error) {
			self.addInflow()
			if id != self.order[0] {
				time.Sleep(transferDebitSimColdVisit)
				return 1, 1, false, nil
			}
			// the batch reads its rows, oldest first, when it starts
			n := min(defaultTransferDebitFlushSettings().BatchSize, len(self.hotRows))
			self.hotRows = self.hotRows[n:]
			time.Sleep(transferDebitSimBatchBase + time.Duration(n)*transferDebitSimBatchRow)
			return n, n, false, nil
		},
	}
}

// The page's sample of the shard's oldest pending debit (FlushTransferDebits).
func withTransferDebitSimOldest(operations *transferDebitPageOperations, balanceId server.Id, age time.Duration) {
	operations.oldestPending = &transferDebitOldestPending{balanceId: balanceId, age: age}
}

// Runs the shard's task chain for duration: each page samples, runs, and
// hands its cursor and continuation to the next as FlushTransferDebitsPost
// does (at once while it reports more, else after the active delay).
func (self *transferDebitPassSimulation) run(t testing.TB, ctx context.Context, sampleOldest bool, duration time.Duration) {
	var cursor *server.Id
	for end := time.Now().Add(duration); time.Now().Before(end); {
		time.Sleep(transferDebitSimSample)
		self.addInflow()
		operations := self.operations()
		if sampleOldest && 0 < len(self.hotRows) {
			withTransferDebitSimOldest(&operations, self.order[0], self.oldestAge())
		}
		bounded, cancel := context.WithTimeoutCause(ctx, 15*time.Second, errTransferDebitPageDeadline)
		result, err := flushTransferDebitPage(ctx, bounded, 1, cursor, 64, operations)
		cancel()
		if err != nil {
			t.Fatalf("simulated page failed: result=%+v err=%v", result, err)
		}
		cursor = result.LastBalanceId
		if !(result.More && result.Failed == 0 && result.Released > 0) {
			time.Sleep(transferDebitSimActiveDelay)
		}
		time.Sleep(transferDebitSimClaim)
	}
	self.addInflow()
}

// The taskworker's active delay between a page that reports no more work and
// its successor (work.DefaultSettlementChainSettings, which model cannot import).
const transferDebitSimActiveDelay = 2 * time.Second

// The root cause of 2026-11-29: shard 1 held ~1,700 balances with pending
// debits, so a pass over it took ~2 minutes of 64-balance pages, and the Pro
// grant first in key order got one visit a pass, at most 16 batches of 512.
// Its ~100 debits a second outran that, and its backlog grew for hours. Here
// a pass over 1,600 cold balances takes about a minute and the hot grant
// journals 200 debits a second against at most 8,192 a pass. Without the
// oldest-debit sample (the traversal before this fix) its 10-minute backlog
// keeps growing; with it, each page's stale visit drains the backlog, which
// then stays within about the stale age.
func TestAsyncDebitStaleVisitDrainsAHotBalanceThatOutrunsItsPass(t *testing.T) {
	for _, sampleOldest := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			sim := newTransferDebitPassSimulation(1600, 200, 10*time.Minute)
			startBacklog, startAge := len(sim.hotRows), sim.oldestAge()
			sim.run(t, t.Context(), sampleOldest, 20*time.Minute)
			endBacklog, endAge := len(sim.hotRows), sim.oldestAge()
			t.Logf("sampleOldest=%t: backlog %d -> %d, oldest %s -> %s", sampleOldest, startBacklog, endBacklog, startAge, endAge)
			if !sampleOldest {
				// the control: the traversal alone cannot keep up
				if endBacklog <= startBacklog || endAge <= startAge {
					t.Fatalf("the simulated pass kept up without stale visits: backlog %d -> %d, oldest %s -> %s; the simulation no longer exercises the per-pass cap",
						startBacklog, endBacklog, startAge, endAge)
				}
				return
			}
			if startBacklog/4 < endBacklog || 2*time.Minute < endAge {
				t.Fatalf("the hot balance's backlog did not drain: backlog %d -> %d, oldest %s -> %s", startBacklog, endBacklog, startAge, endAge)
			}
		})
	}
}

// A stale visit comes before the fair traversal, takes at most StaleBatches
// batches and moves no cursor; the traversal then goes on from its cursor.
func TestAsyncDebitStaleVisitServesTheOldestBalanceFirst(t *testing.T) {
	settings := defaultTransferDebitFlushSettings()
	full := transferDebitPageBatch{released: settings.BatchSize}
	script := newTransferDebitPageScript(t,
		[]transferDebitPageBatch{{released: 3}},
		[]transferDebitPageBatch{{released: 4}},
		[]transferDebitPageBatch{full},
	)
	first, second, hot := script.order[0], script.order[1], script.order[2]
	var visits []server.Id
	operations := script.operations()
	flush := operations.flushBalance
	operations.flushBalance = func(ctx context.Context, id server.Id) (int, int, bool, error) {
		visits = append(visits, id)
		return flush(ctx, id)
	}
	operations.oldestPending = &transferDebitOldestPending{balanceId: hot, age: settings.StaleAge}
	bounded, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	result, err := flushTransferDebitPage(t.Context(), bounded, 0, nil, 2, operations)
	if err != nil || len(visits) != settings.StaleBatches+2 {
		t.Fatalf("visits=%d result=%+v err=%v", len(visits), result, err)
	}
	for _, id := range visits[:settings.StaleBatches] {
		if id != hot {
			t.Fatalf("the stale visit did not come first: %v", visits)
		}
	}
	if visits[settings.StaleBatches] != first || visits[settings.StaleBatches+1] != second {
		t.Fatalf("the fair traversal did not follow its cursor after the stale visit: %v", visits)
	}
	if result.Balances != 3 || result.Released != settings.StaleBatches*settings.BatchSize+7 || result.Applied != result.Released ||
		result.Busy != 0 || result.Failed != 0 || !result.More || result.LastBalanceId == nil || *result.LastBalanceId != second {
		t.Fatalf("the stale visit's accounting or the fair cursor is wrong: result=%+v", result)
	}
}

// Only a debit at least StaleAge old makes a stale visit.
func TestAsyncDebitStaleVisitWaitsForTheStaleAge(t *testing.T) {
	settings := defaultTransferDebitFlushSettings()
	for _, c := range []struct {
		age     time.Duration
		batches int
	}{{settings.StaleAge - time.Second, 0}, {settings.StaleAge, settings.StaleBatches}} {
		script := newTransferDebitPageScript(t,
			[]transferDebitPageBatch{{released: 1}},
			[]transferDebitPageBatch{{released: settings.BatchSize}},
		)
		cold, hot := script.order[0], script.order[1]
		operations := script.operations()
		operations.oldestPending = &transferDebitOldestPending{balanceId: hot, age: c.age}
		bounded, cancel := context.WithTimeout(t.Context(), time.Minute)
		result, err := flushTransferDebitPage(t.Context(), bounded, 0, nil, 1, operations)
		cancel()
		if err != nil || script.flushes[hot] != c.batches || script.flushes[cold] != 1 || result.LastBalanceId == nil || *result.LastBalanceId != cold {
			t.Fatalf("age %s: hot batches %d, want %d: result=%+v err=%v", c.age, script.flushes[hot], c.batches, result, err)
		}
	}
}

// A stale visit's owner wait, batches and statements leave the fair traversal
// StaleReserve of the page, and a page that keeps less makes none. The clock
// is synctest's.
func TestAsyncDebitStaleVisitKeepsTheFairReserve(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := defaultTransferDebitFlushSettings()
		ctx := t.Context()
		hot, cold := server.NewId(), server.NewId()
		run := func(page time.Duration) (staleBatches int, coldLeft time.Duration, result TransferDebitFlushResult, err error) {
			bounded, cancel := context.WithTimeoutCause(ctx, page, errTransferDebitPageDeadline)
			defer cancel()
			pageDeadline, _ := bounded.Deadline()
			coldLeft = -1
			result, err = flushTransferDebitPage(ctx, bounded, 0, nil, 64, transferDebitPageOperations{
				nextBalance: func(_ context.Context, _ int, after *server.Id) *server.Id {
					if after == nil {
						return &cold
					}
					return nil
				},
				flushBalance: func(batchCtx context.Context, id server.Id) (int, int, bool, error) {
					if id == cold {
						coldLeft = time.Until(pageDeadline)
						return 1, 1, false, nil
					}
					if deadline, ok := batchCtx.Deadline(); !ok || pageDeadline.Sub(deadline) != settings.StaleReserve-settings.BatchMargin {
						t.Fatalf("a stale batch ran under the page's deadline, not the stale bound: %v", deadline)
					}
					staleBatches++
					time.Sleep(2 * time.Second)
					return settings.BatchSize, settings.BatchSize, false, nil
				},
				oldestPending: &transferDebitOldestPending{balanceId: hot, age: time.Hour},
			})
			return
		}
		// batches start with 15, 13 and 11 s of the page left; at 9 s the
		// fair traversal keeps the rest
		staleBatches, coldLeft, result, err := run(settings.PageTimeout)
		if err != nil || staleBatches != 3 || coldLeft != 9*time.Second || result.Balances != 2 || result.Failed != 0 || result.LastBalanceId != nil {
			t.Fatalf("stale batches %d, the fair traversal began with %s left: result=%+v err=%v", staleBatches, coldLeft, result, err)
		}
		staleBatches, coldLeft, result, err = run(settings.StaleReserve - time.Second)
		if err != nil || staleBatches != 0 || coldLeft != settings.StaleReserve-time.Second || result.Balances != 1 {
			t.Fatalf("a page inside the fair reserve made a stale visit: batches %d, cold left %s, result=%+v err=%v", staleBatches, coldLeft, result, err)
		}
	})
}

// A stale visit that fails, or finds its owner held, is counted as any visit
// is, and the fair traversal still goes on: a balance that keeps failing must
// not stop its shard's pass.
func TestAsyncDebitStaleVisitFailureKeepsTheFairTraversal(t *testing.T) {
	settings := defaultTransferDebitFlushSettings()
	for _, stale := range []transferDebitPageBatch{{err: errors.New("synthetic stale release failure")}, {busy: true}} {
		script := newTransferDebitPageScript(t,
			[]transferDebitPageBatch{{released: 2}},
			[]transferDebitPageBatch{{released: 5}},
			[]transferDebitPageBatch{stale},
		)
		first, second, hot := script.order[0], script.order[1], script.order[2]
		operations := script.operations()
		operations.oldestPending = &transferDebitOldestPending{balanceId: hot, age: 2 * settings.StaleAge}
		bounded, cancel := context.WithTimeout(t.Context(), time.Minute)
		result, err := flushTransferDebitPage(t.Context(), bounded, 0, nil, 2, operations)
		cancel()
		failed, busy := 0, 0
		if stale.err != nil {
			failed = 1
		} else {
			busy = 1
		}
		if err != nil || script.flushes[hot] != 1 || script.flushes[first] != 1 || script.flushes[second] != 1 ||
			result.Failed != failed || result.Busy != busy || result.Balances != 3 || result.Released != 7 ||
			result.LastBalanceId == nil || *result.LastBalanceId != second {
			t.Fatalf("stale %+v stopped or skewed the fair traversal: flushes=%v result=%+v err=%v", stale, script.flushes, result, err)
		}
	}
}

// The page's sample reads the oldest pending debit's balance on every page, so
// a real stale visit can serve it, and the oldest debit awaiting its Redis
// release only on a page that starts a pass: that read costs the whole pending
// backlog of the shard.
func TestAsyncDebitPageSamplesTheReleaseAgeOncePerPass(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		shard := transferDebitShard(f.balanceId)
		label := strconv.Itoa(shard)
		journal := func(age time.Duration, applied bool) server.Id {
			contract := createRedisAdmissionTest(ctx, f, 100)
			asyncDebitTestSettle(ctx, contract.ContractId, 11)
			server.Tx(ctx, func(tx server.PgTx) {
				tag := server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_debit_journal SET applied=$3,create_time=create_time-$4::interval
					WHERE balance_id=$1 AND contract_id=$2`, f.balanceId, contract.ContractId, applied, strconv.Itoa(int(age.Seconds()))+" seconds"))
				if tag.RowsAffected() != 1 {
					t.Fatal("the settled contract journaled no debit")
				}
			})
			return contract.ContractId
		}
		releaseGauge := transferDebitOldestAge.WithLabelValues(label, "redis_release")
		pendingGauge := transferDebitOldestAge.WithLabelValues(label, "pending")

		// A continuation page whose cursor is past every key: it samples the
		// pending state, serves the stale debit's balance and leaves the
		// release gauge as it was.
		journal(10*time.Minute, true)
		journal(2*time.Minute, false)
		releaseGauge.Set(-7)
		var past server.Id
		for i := range past {
			past[i] = 0xff
		}
		result, err := FlushTransferDebits(ctx, shard, &past, 64)
		if err != nil || result.Balances != 1 || result.Applied != 1 || result.Released != 2 || result.Failed != 0 || result.LastBalanceId != nil {
			t.Fatalf("the stale visit did not serve the sampled balance: result=%+v err=%v", result, err)
		}
		if age := testutil.ToFloat64(pendingGauge); age < 119 || 600 < age {
			t.Fatalf("pending age %v, want about 120 s", age)
		}
		if age := testutil.ToFloat64(releaseGauge); age != -7 {
			t.Fatalf("a continuation page read the release age: %v", age)
		}
		if _, pending, applied := asyncDebitTestState(t, ctx, f.balanceId); pending != 0 || applied != 0 {
			t.Fatalf("the stale visit left journal rows: pending=%d applied=%d", pending, applied)
		}

		// A page that starts a pass reads the release age.
		journal(5*time.Minute, true)
		releaseGauge.Set(-7)
		result, err = FlushTransferDebits(ctx, shard, nil, 64)
		if err != nil || result.Balances != 1 || result.Released != 1 || result.Failed != 0 {
			t.Fatalf("the pass did not release the applied debit: result=%+v err=%v", result, err)
		}
		if age := testutil.ToFloat64(releaseGauge); age < 299 || 600 < age {
			t.Fatalf("a pass's first page did not read the release age: %v", age)
		}
		if age := testutil.ToFloat64(pendingGauge); age != 0 {
			t.Fatalf("pending age %v with no pending debit", age)
		}
	})
}
