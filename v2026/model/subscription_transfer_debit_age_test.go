// The oldest-debit ages stay exact when read from a remembered bound
// (subscription_transfer_debit_age.go).
package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The shard's stored bound, whatever its database.
func transferDebitAgeTestStoredBound(shard int) transferDebitAgeBound {
	transferDebitAgeState.stateLock.Lock()
	defer transferDebitAgeState.stateLock.Unlock()
	return transferDebitAgeState.bounds[shard]
}

// A writer that inserted its debit before a read and commits after it: the
// read cannot see the debit, which is older than every debit it sees, so a
// bound from the oldest row it saw alone would hide the debit from every later
// read. The writer holds RowExclusiveLock on the journal from before its
// debit's create_time, so the read's observation of the writers bounds the
// pending state by the writer's transaction start, and the next read finds the
// writer's debit as the oldest pending one, and once the debit is applied as
// the oldest applied one. No slack and no reuse of an observation, so only the
// writers' observation can account for the debit. On the plain journal and on
// its daily partitions, where the writer locks the parent and a leaf.
func TestTransferDebitOldestAgeBoundCoversAWriterThatCommitsLate(t *testing.T) {
	testTransferDebitOldestAgeBoundCoversAWriterThatCommitsLate(t, false)
}

func TestTransferDebitOldestAgeBoundCoversAWriterThatCommitsLatePartitioned(t *testing.T) {
	testTransferDebitOldestAgeBoundCoversAWriterThatCommitsLate(t, true)
}

func testTransferDebitOldestAgeBoundCoversAWriterThatCommitsLate(t *testing.T, partitioned bool) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		if partitioned {
			server.Testing_PartitionTransferDebitJournal(t.Context(), server.TestingTransferDebitJournalCutoverDay(server.NowUtc()))
		}
		ctx := context.WithValue(t.Context(), transferDebitAgeSlackKey{}, time.Duration(0))
		ctx = context.WithValue(ctx, transferDebitAgeWritersTtlKey{}, time.Duration(0))
		balanceId := server.NewId()
		shard := transferDebitShard(balanceId)
		lateContractId := server.NewId()
		read := func() (ages transferDebitOldestAges) {
			server.Db(ctx, func(conn server.PgConn) {
				ages = readTransferDebitOldestAges(ctx, conn, shard, true)
			})
			return
		}

		var lateCreateTime, seenCreateTime time.Time
		server.Db(ctx, func(conn server.PgConn) {
			tx, err := conn.Begin(ctx)
			server.Raise(err)
			defer func() {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				_ = tx.Rollback(cleanup)
			}()
			server.Raise(tx.QueryRow(ctx, `INSERT INTO transfer_debit_journal (contract_id,balance_id,debit_byte_count,shard)
				VALUES ($1,$2,10,$3) RETURNING create_time`, lateContractId, balanceId, shard).Scan(&lateCreateTime))
			// a debit committed after the writer's, so the oldest a read sees
			server.Tx(ctx, func(other server.PgTx) {
				server.Raise(other.QueryRow(ctx, `INSERT INTO transfer_debit_journal (contract_id,balance_id,debit_byte_count,shard)
					VALUES ($1,$2,10,$3) RETURNING create_time`, server.NewId(), balanceId, shard).Scan(&seenCreateTime))
			})
			if !lateCreateTime.Before(seenCreateTime) {
				t.Fatalf("fixture: the open writer's debit (%v) is not older than the committed one (%v)", lateCreateTime, seenCreateTime)
			}

			first := read()
			if !first.pending.found || !first.pending.createTime.Equal(seenCreateTime) || first.applied.found {
				t.Fatalf("the read while the writer is open found %+v, want only the committed debit pending", first)
			}
			if bound := transferDebitAgeTestStoredBound(shard); bound.pending.IsZero() || lateCreateTime.Before(bound.pending) || lateCreateTime.Before(bound.applied) {
				t.Fatalf("the read's bound %+v hides the open writer's debit of %v", bound, lateCreateTime)
			}
			server.Raise(tx.Commit(ctx))
		})

		second := read()
		if !second.pending.found || !second.pending.createTime.Equal(lateCreateTime) {
			t.Fatalf("after the writer committed the read found %+v, want its debit of %v as the oldest pending", second, lateCreateTime)
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_debit_journal SET applied=true WHERE balance_id=$1 AND contract_id=$2`, balanceId, lateContractId))
		})
		third := read()
		if !third.applied.found || !third.applied.createTime.Equal(lateCreateTime) ||
			!third.pending.found || !third.pending.createTime.Equal(seenCreateTime) {
			t.Fatalf("after the writer's debit was applied the read found %+v, want it the oldest applied and the other the oldest pending", third)
		}
	})
}

// The bounds a read establishes, and how they merge with a stored one.
func TestTransferDebitAgeBoundRule(t *testing.T) {
	database := transferDebitAgeDatabase{name: "journal", serverStart: 1, journalOid: 2}
	at := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	row := func(offset time.Duration) transferDebitOldestRow {
		return transferDebitOldestRow{found: true, createTime: at.Add(offset)}
	}
	writers := transferDebitAgeWriters{database: database, since: at, complete: true}
	for _, test := range []struct {
		name             string
		ages             transferDebitOldestAges
		pending, applied time.Duration
		// no applied bound
		noApplied bool
	}{
		// with no row, nothing older than the writers' since can appear
		{name: "empty", ages: transferDebitOldestAges{appliedRead: true}, pending: -5 * time.Second, applied: -5 * time.Second},
		// an older pending row bounds both states: the flush may apply it
		{name: "old pending", ages: transferDebitOldestAges{pending: row(-time.Hour), appliedRead: true}, pending: -time.Hour, applied: -time.Hour},
		// an applied row older than every pending row bounds the applied state only
		{name: "old applied", ages: transferDebitOldestAges{pending: row(-time.Minute), appliedRead: true, applied: row(-time.Hour)}, pending: -time.Minute, applied: -time.Hour},
		// rows newer than the writers' since leave its bound
		{name: "new rows", ages: transferDebitOldestAges{pending: row(time.Second), appliedRead: true, applied: row(2 * time.Second)}, pending: -5 * time.Second, applied: -5 * time.Second},
		// a page that does not start a pass reads the pending state alone: it
		// saw no applied row, so it establishes no applied bound
		{name: "pending alone", ages: transferDebitOldestAges{pending: row(-time.Minute)}, pending: -time.Minute, noApplied: true},
		{name: "empty pending alone", pending: -5 * time.Second, noApplied: true},
	} {
		next := nextTransferDebitAgeBound(writers, test.ages, 5*time.Second)
		wantApplied := at.Add(test.applied)
		if test.noApplied {
			wantApplied = time.Time{}
		}
		if next.database != database || !next.pending.Equal(at.Add(test.pending)) || !next.applied.Equal(wantApplied) {
			t.Errorf("%s: bound %+v, want pending %v and applied %v", test.name, next, at.Add(test.pending), wantApplied)
		}
	}

	stored := transferDebitAgeBound{database: database, pending: at, applied: at.Add(-time.Hour)}
	// each state keeps the later of two valid bounds
	if merged := mergeTransferDebitAgeBound(stored, transferDebitAgeBound{database: database, pending: at.Add(-time.Minute), applied: at}); !merged.pending.Equal(at) || !merged.applied.Equal(at) {
		t.Errorf("merged bound %+v, want the later of each", merged)
	}
	// a read of the pending state alone keeps the stored applied bound
	if merged := mergeTransferDebitAgeBound(stored, transferDebitAgeBound{database: database, pending: at.Add(time.Minute)}); !merged.pending.Equal(at.Add(time.Minute)) || !merged.applied.Equal(at.Add(-time.Hour)) {
		t.Errorf("merged bound %+v, want the new pending bound and the stored applied one", merged)
	}
	// another database's bound is replaced, never merged
	other := transferDebitAgeBound{database: transferDebitAgeDatabase{name: "journal", serverStart: 3, journalOid: 2}, pending: at.Add(-time.Minute), applied: at.Add(-time.Minute)}
	if merged := mergeTransferDebitAgeBound(stored, other); merged != other {
		t.Errorf("a bound of another database merged into %+v", merged)
	}
}
