// The flush's oldest-debit ages (urnetwork_transfer_debit_oldest_seconds) read
// each shard's journal from a remembered lower bound of create_time instead of
// from the start of the shard's (shard, create_time) index.
//
// The age of a state is the age of the shard's oldest row in it. No index
// keys applied, so the read walks the shard's rows oldest first and filters
// the state: the pending read steps over every applied row and every dead
// index entry older than the oldest pending row, and the applied read over
// every pending row older than the oldest applied one. Both ran at the start
// of every flush page, about 700 times a minute on Main, where they cost 23k
// to 38k buffer hits a call (2026-11-26). An index that keys applied would
// make the applied update a non-HOT update (transferDebitJournalAgeIndexDropMigration).
// Since 2026-11-29 the pending read, on every page, also gives the balance a
// stale page visits first, and only a page that starts a pass over its shard
// reads the applied state (sampleTransferDebitOldest).
//
// A bound L of a state holds when no row in that state at any later snapshot
// has create_time < L. The read of a state then starts at L and finds the
// same oldest row as a read from the start, so the age is exact, and the row
// it finds is the true oldest one. Each read remembers new bounds, from facts
// that hold for every later snapshot:
//
//   - A row is inserted pending, applied=false becomes true only by a flush
//     batch (the flush's, or a deadline owner turn's after its commit), an
//     applied row is deleted only by a batch's cleanup, a pending row is
//     never deleted, and create_time never changes. A partition move copies a
//     row with its create_time and applied flag and deletes the original in
//     the same transaction, so at every snapshot each row is seen once, as it
//     was.
//   - So a row pending at a later snapshot was either pending, and visible, at
//     the read's snapshot, and so has create_time at or after the oldest
//     pending row the read found, or its transaction had not committed then.
//     A row applied later was pending or applied, and visible, at the read, or
//     its transaction had not committed then.
//   - A transaction holds RowExclusiveLock on the journal relation it inserts
//     into from before it evaluates the row's create_time until it ends:
//     PostgreSQL takes the lock when it plans or revalidates the statement,
//     and the default (clock_timestamp()) is evaluated in its execution. So a
//     transaction that has a row not yet committed when the read starts either
//     held such a lock when the writers' observation read pg_locks, and its
//     row's create_time is at or after its transaction start, or it took the
//     lock after that, and its row's create_time is after the observation's
//     statement start. The observation's since is the earliest of those times
//     (transferDebitAgeWritersSql), read before the walks' snapshots.
//
// Hence the new bound of the pending state is the earlier of the oldest pending
// row found and the observation's since; for the applied state, the earliest of
// the oldest applied row, the oldest pending row and since. A read of the
// pending state alone establishes no applied bound, and the stored one stays
// valid. Since is less a slack (transferDebitAgeSlack) for a database clock
// that steps back. A bound holds for every later snapshot, so a newer bound
// replaces an older one only when it is later, and an older observation of the
// writers stays valid; it is refreshed at most every transferDebitAgeWritersTtl,
// since pg_locks and the backend status it needs cost tens of milliseconds on
// Main.
//
// A bound is never established when the observation cannot see a writer's
// transaction start: a lock held by a prepared transaction, a backend the role
// may not see (pg_read_all_stats), or one with track_activities off, which
// reads as no transaction start. Bounds belong
// to one database: its name, its server's start and the journal's oid key them,
// and any change reads from the start again.
//
// The pending read then starts at its oldest row, or at the writers' since,
// and steps over little. The applied read still walks the pending rows newer
// than its bound, since the flush may apply any of them; while debits wait a
// minute or more for the flush that is most of the applied read's work, and
// behind a backlog it is the whole backlog, so it stays once per pass.
package model

import (
	"context"
	"sync"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A shard's oldest journal row in one applied state at or after a bound of
// create_time, through transfer_debit_journal_shard_create_time: its balance,
// its create_time and its age; no row when none.
const transferDebitOldestAgeSql = `SELECT balance_id,create_time,GREATEST(0,EXTRACT(epoch FROM (clock_timestamp() AT TIME ZONE 'UTC'-create_time)))::double precision FROM transfer_debit_journal WHERE shard=$1 AND applied=$2 AND $3<=create_time ORDER BY create_time LIMIT 1`

// The database a bound belongs to.
const transferDebitAgeDatabaseSql = `SELECT current_database()::text,pg_postmaster_start_time(),COALESCE(to_regclass('public.transfer_debit_journal')::oid::bigint,0)`

// The journal's writers: the earliest of the statement's start and the
// transaction start of each backend that holds RowExclusiveLock on the journal
// or one of its partitions, and whether every such transaction start is known.
// A holder that is not a backend now ended its transaction, or began it, after
// the lock read, and a visible backend with no transaction start began it after
// the status read; a lock read and a status read inside this statement start
// after its statement_timestamp(). A prepared transaction (no pid), a backend
// this role may not see, and a backend that tracks no activity
// (track_activities off), whose transaction start reads as none, are unknown.
// pg_partition_tree lists nothing for a plain table, so the journal itself is
// named too.
const transferDebitAgeWritersSql = `SELECT
	(LEAST(statement_timestamp(),min(pg_stat_get_backend_xact_start(backend.id))) AT TIME ZONE 'UTC'),
	NOT COALESCE(bool_or(holder.pid IS NULL OR pg_stat_get_backend_activity(backend.id) IN ('<insufficient privilege>','<command string not enabled>')),false)
	FROM (SELECT DISTINCT lock.pid FROM pg_locks AS lock
		WHERE lock.locktype='relation' AND lock.mode='RowExclusiveLock' AND lock.granted
		AND lock.database=(SELECT oid FROM pg_database WHERE datname=current_database())
		AND lock.relation IN (SELECT to_regclass('public.transfer_debit_journal')
			UNION ALL SELECT relid FROM pg_partition_tree(to_regclass('public.transfer_debit_journal')))) AS holder
	LEFT JOIN pg_stat_get_backend_idset() AS backend(id) ON pg_stat_get_backend_pid(backend.id)=holder.pid`

// Covers a database clock that steps back between a writer's transaction start
// and its row's create_time.
const transferDebitAgeSlack = 5 * time.Second

// How long one observation of the journal's writers is reused. On Main
// pg_locks held about 18,000 locks and the backend status about 950 backends
// (2026-11-26), about 27 ms to read; an older observation only gives an older
// bound.
const transferDebitAgeWritersTtl = 30 * time.Second

// Test seams: a context may carry its own slack and writers' ttl. Production
// contexts carry neither.
type transferDebitAgeSlackKey struct{}
type transferDebitAgeWritersTtlKey struct{}

func transferDebitAgeSlackOf(ctx context.Context) time.Duration {
	if slack, ok := ctx.Value(transferDebitAgeSlackKey{}).(time.Duration); ok {
		return slack
	}
	return transferDebitAgeSlack
}

func transferDebitAgeWritersTtlOf(ctx context.Context) time.Duration {
	if ttl, ok := ctx.Value(transferDebitAgeWritersTtlKey{}).(time.Duration); ok {
		return ttl
	}
	return transferDebitAgeWritersTtl
}

// The database a bound belongs to.
type transferDebitAgeDatabase struct {
	name string
	// the server's start in microseconds since the epoch
	serverStart int64
	journalOid  int64
}

// One observation of the journal's writers: every row whose transaction had
// not committed when the observation was read has create_time at or after
// since. Complete is false when some writer's transaction start could not be
// read, and then since bounds nothing.
type transferDebitAgeWriters struct {
	database transferDebitAgeDatabase
	since    time.Time
	complete bool
}

// Lower bounds of create_time of a shard's rows in each state, for every
// snapshot after the read that established them. Zero bounds nothing.
type transferDebitAgeBound struct {
	database transferDebitAgeDatabase
	pending  time.Time
	applied  time.Time
}

// The oldest row a read found in one state, its balance and its age.
type transferDebitOldestRow struct {
	found      bool
	balanceId  server.Id
	createTime time.Time
	age        float64
}

// The ages of a shard's oldest pending and oldest applied rows, and the rows.
// AppliedRead is false for a read of the pending state alone, whose applied
// row is none.
type transferDebitOldestAges struct {
	pending     transferDebitOldestRow
	appliedRead bool
	applied     transferDebitOldestRow
}

// The process's bounds by shard and its last observation of the journal's
// writers. A read takes its bound before its walks and merges a new one after,
// so concurrent reads of a shard keep the later bound.
var transferDebitAgeState = struct {
	stateLock          sync.Mutex
	bounds             [TransferDebitShardCount]transferDebitAgeBound
	writers            transferDebitAgeWriters
	writersObservation time.Time
}{}

// The age of a shard's oldest pending journal row and, with applied, of its
// oldest applied one, each read from the shard's bound (see the file comment),
// and the next bound.
func readTransferDebitOldestAges(ctx context.Context, conn server.PgConn, shard int, applied bool) (ages transferDebitOldestAges) {
	var database transferDebitAgeDatabase
	var serverStart time.Time
	server.Raise(conn.QueryRow(ctx, transferDebitAgeDatabaseSql).Scan(&database.name, &serverStart, &database.journalOid))
	database.serverStart = serverStart.UnixMicro()
	writers := observeTransferDebitAgeWriters(ctx, conn, database)
	bound := loadTransferDebitAgeBound(shard, database)
	ages.pending = readTransferDebitOldestRow(ctx, conn, shard, false, bound.pending)
	if applied {
		ages.appliedRead = true
		ages.applied = readTransferDebitOldestRow(ctx, conn, shard, true, bound.applied)
	}
	if writers.complete {
		storeTransferDebitAgeBound(shard, nextTransferDebitAgeBound(writers, ages, transferDebitAgeSlackOf(ctx)))
	}
	return
}

// The oldest row of a shard in one state at or after bound.
func readTransferDebitOldestRow(ctx context.Context, conn server.PgConn, shard int, applied bool, bound time.Time) (row transferDebitOldestRow) {
	rows, err := conn.Query(ctx, transferDebitOldestAgeSql, shard, applied, bound)
	server.WithPgResult(rows, err, func() {
		if rows.Next() {
			server.Raise(rows.Scan(&row.balanceId, &row.createTime, &row.age))
			row.found = true
		}
	})
	return
}

// The last observation of the journal's writers in database, read again once
// it is older than the ttl. A new observation is read before the caller's
// walks, as every reused one was.
func observeTransferDebitAgeWriters(ctx context.Context, conn server.PgConn, database transferDebitAgeDatabase) transferDebitAgeWriters {
	ttl := transferDebitAgeWritersTtlOf(ctx)
	transferDebitAgeState.stateLock.Lock()
	writers, observation := transferDebitAgeState.writers, transferDebitAgeState.writersObservation
	transferDebitAgeState.stateLock.Unlock()
	if writers.database == database && !observation.IsZero() && time.Since(observation) < ttl {
		return writers
	}
	observation = time.Now()
	writers = transferDebitAgeWriters{database: database}
	var since *time.Time
	server.Raise(conn.QueryRow(ctx, transferDebitAgeWritersSql).Scan(&since, &writers.complete))
	if since == nil {
		writers.complete = false
	} else {
		writers.since = *since
	}
	transferDebitAgeState.stateLock.Lock()
	defer transferDebitAgeState.stateLock.Unlock()
	if transferDebitAgeState.writersObservation.Before(observation) {
		transferDebitAgeState.writers, transferDebitAgeState.writersObservation = writers, observation
	}
	return writers
}

// The shard's bound in database, or none.
func loadTransferDebitAgeBound(shard int, database transferDebitAgeDatabase) transferDebitAgeBound {
	transferDebitAgeState.stateLock.Lock()
	defer transferDebitAgeState.stateLock.Unlock()
	if bound := transferDebitAgeState.bounds[shard]; bound.database == database {
		return bound
	}
	return transferDebitAgeBound{database: database}
}

// Keeps the later of the shard's bound and next in each state, both valid for
// every later snapshot; a bound of another database is replaced.
func storeTransferDebitAgeBound(shard int, next transferDebitAgeBound) {
	transferDebitAgeState.stateLock.Lock()
	defer transferDebitAgeState.stateLock.Unlock()
	transferDebitAgeState.bounds[shard] = mergeTransferDebitAgeBound(transferDebitAgeState.bounds[shard], next)
}

func mergeTransferDebitAgeBound(stored transferDebitAgeBound, next transferDebitAgeBound) transferDebitAgeBound {
	if stored.database != next.database {
		return next
	}
	if next.pending.Before(stored.pending) {
		next.pending = stored.pending
	}
	if next.applied.Before(stored.applied) {
		next.applied = stored.applied
	}
	return next
}

// The bounds a read establishes (see the file comment): the pending state's
// is the earlier of its oldest row and the writers' since less the slack; the
// applied state's also takes the oldest pending row, which the flush may apply.
// A read that did not read the applied state bounds it by nothing (zero), so
// the stored applied bound stays (mergeTransferDebitAgeBound).
func nextTransferDebitAgeBound(writers transferDebitAgeWriters, ages transferDebitOldestAges, slack time.Duration) transferDebitAgeBound {
	pending := writers.since.Add(-slack)
	if ages.pending.found && ages.pending.createTime.Before(pending) {
		pending = ages.pending.createTime
	}
	next := transferDebitAgeBound{database: writers.database, pending: pending}
	if ages.appliedRead {
		next.applied = pending
		if ages.applied.found && ages.applied.createTime.Before(next.applied) {
			next.applied = ages.applied.createTime
		}
	}
	return next
}
