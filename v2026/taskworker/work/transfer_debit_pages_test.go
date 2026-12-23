// A debit chain's run flushes pages one after another within its MaxTime
// (flushTransferDebitPages): scripted pages and a scripted clock for the
// budget and the stop rules, and the real journal, worker and queue rows for a
// run's drain and its re-queue.
package work

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// A clock that reads start plus step times the reads before it, so a run's
// budget runs out after a known number of pages without real time passing.
type transferDebitTestClock struct {
	stateLock sync.Mutex
	start     time.Time
	step      time.Duration
	reads     int
}

func (self *transferDebitTestClock) now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	now := self.start.Add(time.Duration(self.reads) * self.step)
	self.reads++
	return now
}

// A full page of 64 released balances that ends at cursor.
func transferDebitTestFullPage(cursor server.Id) model.TransferDebitFlushResult {
	return model.TransferDebitFlushResult{LastBalanceId: &cursor, Balances: 64, Applied: 64, Released: 64, More: true}
}

// Each page takes 4 s of the run's 30 s MaxTime and leaves more. A page starts
// only while the run keeps a whole 15 s page budget, so pages start at 0, 4, 8
// and 12 s and the run ends after the fourth, by 27 s at the latest, each page
// from the cursor of the one before it. The run reports more, so its successor
// is due at once with the fourth page's cursor.
func TestTransferDebitRunPagesWhileMaxTimeKeepsAPage(t *testing.T) {
	settings := DefaultSettlementChainSettings()
	const pageTimeout = 15 * time.Second
	if settings.MaxTime != 30*time.Second {
		t.Fatal("the run's MaxTime changed", settings.MaxTime)
	}
	start := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	elapsed := time.Duration(0)
	cursors := []server.Id{}
	afters := []*server.Id{}
	pageStarts := []time.Duration{}
	first := server.NewId()
	result, err := flushTransferDebitPages(context.Background(), &FlushTransferDebitsArgs{Shard: 3, AfterBalanceId: &first}, settings, pageTimeout,
		func() time.Time { return start.Add(elapsed) },
		func(after *server.Id) (model.TransferDebitFlushResult, error) {
			pageStarts = append(pageStarts, elapsed)
			afters = append(afters, after)
			elapsed += 4 * time.Second
			cursor := server.NewId()
			cursors = append(cursors, cursor)
			return transferDebitTestFullPage(cursor), nil
		})
	if err != nil || len(cursors) != 4 {
		t.Fatal("the run did not flush four pages", len(cursors), err)
	}
	for i, pageStart := range pageStarts {
		if settings.MaxTime < pageStart+pageTimeout {
			t.Fatal("a page started without a whole page budget left", i, pageStart)
		}
		want := &first
		if 0 < i {
			want = &cursors[i-1]
		}
		if afters[i] == nil || *afters[i] != *want {
			t.Fatal("a page did not start from the cursor before it", i)
		}
	}
	if result.LastBalanceId == nil || *result.LastBalanceId != cursors[3] || result.Balances != 256 || result.Released != 256 || result.Applied != 256 || !result.More {
		t.Fatal("the run's result is not its pages' sum and last cursor", result)
	}
	if !transferDebitFlushContinues(&result.TransferDebitFlushResult) || !settings.nextRunAt(start, transferDebitFlushContinues(&result.TransferDebitFlushResult), false).Equal(start) {
		t.Fatal("the run that stopped at its budget does not continue at once")
	}
}

// The run ends at the first page its successor would not continue at once: a
// page at the partition's end, one whose balances were busy, one with a failed
// balance. The run's More then reads false, so the post waits the active delay
// as it did after that page alone, while its counts include the pages before.
// A run whose task context ended starts no other page.
func TestTransferDebitRunEndsAtAPageItWouldNotContinue(t *testing.T) {
	settings := DefaultSettlementChainSettings()
	start := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	cursor := server.NewId()
	full := transferDebitTestFullPage(server.NewId())
	for _, c := range []struct {
		name         string
		ctx          context.Context
		pages        []model.TransferDebitFlushResult
		wantMore     bool
		wantBalances int
	}{
		{name: "end", ctx: context.Background(), pages: []model.TransferDebitFlushResult{full, {Balances: 5, Applied: 5, Released: 5}}, wantBalances: 69},
		{name: "busy", ctx: context.Background(), pages: []model.TransferDebitFlushResult{full, {LastBalanceId: &cursor, Balances: 64, Busy: 64, More: true}}, wantBalances: 128},
		{name: "failed", ctx: context.Background(), pages: []model.TransferDebitFlushResult{full, {LastBalanceId: &cursor, Balances: 3, Applied: 2, Released: 2, Failed: 1}}, wantBalances: 67},
		{name: "context_ended", ctx: canceled, pages: []model.TransferDebitFlushResult{full}, wantMore: true, wantBalances: 64},
	} {
		calls := 0
		result, err := flushTransferDebitPages(c.ctx, &FlushTransferDebitsArgs{Shard: 3}, settings, 15*time.Second, func() time.Time { return start },
			func(after *server.Id) (model.TransferDebitFlushResult, error) {
				calls++
				if len(c.pages) < calls {
					return full, nil
				}
				return c.pages[calls-1], nil
			})
		if err != nil || calls != len(c.pages) || result.More != c.wantMore || result.Balances != c.wantBalances ||
			transferDebitFlushContinues(&result.TransferDebitFlushResult) != c.wantMore {
			t.Errorf("%s: %d page(s), result %+v, err %v; want %d page(s), more %t, %d balances", c.name, calls, result, err, len(c.pages), c.wantMore, c.wantBalances)
		}
	}
}

// A first page's failure fails the run as before. A later page's failure
// fails the run with the cursor of the pages before it as the retry's, so the
// retry resumes after them.
func TestTransferDebitRunFailureKeepsFinishedPagesCursor(t *testing.T) {
	settings := DefaultSettlementChainSettings()
	start := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	cause := errors.New("synthetic page failure")
	args := &FlushTransferDebitsArgs{Shard: 3}
	if _, err := flushTransferDebitPages(context.Background(), args, settings, 15*time.Second, func() time.Time { return start },
		func(after *server.Id) (model.TransferDebitFlushResult, error) {
			return model.TransferDebitFlushResult{}, cause
		}); err != cause {
		t.Fatal("a failed first page did not fail the run with its error", err)
	}

	cursor := server.NewId()
	pages := 0
	result, err := flushTransferDebitPages(context.Background(), args, settings, 15*time.Second, func() time.Time { return start },
		func(after *server.Id) (model.TransferDebitFlushResult, error) {
			pages++
			if pages == 1 {
				return transferDebitTestFullPage(cursor), nil
			}
			return model.TransferDebitFlushResult{}, cause
		})
	if pages != 2 || !errors.Is(err, cause) || result == nil || result.Balances != 64 {
		t.Fatal("a failed later page did not fail the run after the earlier page", pages, result, err)
	}
	retry := task.Testing_RetryArgsJson(err)
	want := `{"shard":3,"after_balance_id":"` + cursor.String() + `"}`
	if retry == nil || *retry != want {
		t.Fatal("the retry does not resume after the finished page", retry, want)
	}
}

// Real grants in one debit partition, each with one pending one-byte debit,
// in key order.
func newTransferDebitPartitionGrants(ctx context.Context, shard int, count int) []server.Id {
	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, "synthetic-debit-pages", server.NewId())
	server.Tx(ctx, func(tx server.PgTx) {
		for range count {
			server.Raise(model.AddBasicTransferBalanceInTx(tx, ctx, networkId, 1024, server.NowUtc().Add(-time.Hour), server.NowUtc().Add(time.Hour)))
		}
	})
	created := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT balance_id FROM transfer_balance WHERE network_id=$1`, networkId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var balanceId server.Id
				server.Raise(rows.Scan(&balanceId))
				created = append(created, balanceId)
			}
		})
	})
	balanceIds := make([]server.Id, 0, len(created))
	server.Tx(ctx, func(tx server.PgTx) {
		for _, balanceId := range created {
			// the partition is the key's last byte
			replacement := balanceId
			replacement[15] = byte(shard)
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET balance_id=$2 WHERE balance_id=$1`, balanceId, replacement))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_debit_journal(contract_id,balance_id,debit_byte_count,shard) VALUES($1,$2,1,$3)`,
				server.NewId(), replacement, shard))
			balanceIds = append(balanceIds, replacement)
		}
	}, server.TxReadCommitted, server.OptNoRetry())
	slices.SortFunc(balanceIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
	return balanceIds
}

// The root cause of the 2026-12-19 debit lag's fixed gap: with more than two
// pages of balances pending, one run drained one page of 64 and re-queued, and
// every page waited for the queue to start its successor. One run now drains
// all of them while its budget lasts; the clock here never advances, so the
// budget does not end the run.
func TestTransferDebitRunDrainsSeveralPagesOfBalances(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		start := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
		ctx := context.WithValue(t.Context(), transferDebitRunClockKey{}, func() time.Time { return start })
		owner := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer owner.Cancel()
		const shard = 5
		const count = 2*64 + 10
		balanceIds := newTransferDebitPartitionGrants(ctx, shard, count)
		if len(balanceIds) != count || transferDebitJournalCount(ctx, shard) != count {
			t.Fatal("fixture debits", len(balanceIds), transferDebitJournalCount(ctx, shard))
		}
		result, err := FlushTransferDebits(&FlushTransferDebitsArgs{Shard: shard}, owner)
		if err != nil || result.Balances != count || result.Applied != count || result.Released != count || result.Failed != 0 {
			t.Fatal("one run did not drain every page of the partition", result, err)
		}
		if result.LastBalanceId != nil || result.More || transferDebitJournalCount(ctx, shard) != 0 {
			t.Fatal("the run did not reach the partition's end", result, transferDebitJournalCount(ctx, shard))
		}
		var debited int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM transfer_balance WHERE balance_id=ANY($1) AND balance_byte_count=1023`, balanceIds).Scan(&debited))
		})
		if debited != count {
			t.Fatal("balances debited", debited, count)
		}
	})
}

// A run whose budget ends with work left stops and re-queues itself, through
// the real worker and its post: two pages run, each read of the clock 8 s
// after the one before it, and the chain's successor is due at once after the
// second page's last balance. That successor goes on from there to the end.
func TestTransferDebitRunRequeuesItselfAtItsBudget(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		clock := &transferDebitTestClock{start: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC), step: 8 * time.Second}
		ctx := context.WithValue(t.Context(), transferDebitRunClockKey{}, clock.now)
		const shard = 6
		const count = 3*64 + 5
		balanceIds := newTransferDebitPartitionGrants(ctx, shard, count)
		scheduleTransferDebitChainDue(ctx, shard)
		worker := startupClosureWorker(ctx, NewTransferDebitTaskTarget())
		defer worker.Close()

		before := server.NowUtc()
		runTransferDebitChain(t, ctx, worker, shard)
		row := requireTransferDebitChain(t, ctx, shard)
		if row.args.AfterBalanceId == nil || *row.args.AfterBalanceId != balanceIds[2*64-1] || row.args.EmptyPasses != 0 {
			t.Fatal("the stopped run did not hand its successor the second page's cursor", row.args)
		}
		if row.runAt.After(server.NowUtc()) || row.runAt.Before(before) {
			t.Fatal("the stopped run's successor is not due at once", row.runAt.Sub(before))
		}
		if pending := transferDebitJournalCount(ctx, shard); pending != count-2*64 {
			t.Fatal("the stopped run did not flush exactly two pages", pending)
		}

		before = server.NowUtc()
		runTransferDebitChain(t, ctx, worker, shard)
		row = requireTransferDebitChain(t, ctx, shard)
		if transferDebitJournalCount(ctx, shard) != 0 || row.args.AfterBalanceId != nil {
			t.Fatal("the successor did not go on to the partition's end", row.args, transferDebitJournalCount(ctx, shard))
		}
		if active := DefaultSettlementChainSettings().ActiveDelay; row.runAt.Before(before.Add(active)) {
			t.Fatal("the chain at the partition's end did not wait the active delay", row.runAt.Sub(before))
		}
	})
}
