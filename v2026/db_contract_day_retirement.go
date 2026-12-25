// Retirement of the contract days at the contract horizon (S1,
// CONTRACT-PARTITION.md "S1: days retire at the reaper's horizon"; daily since
// the owner's decision of 2026-11-17, weekly before).
//
// The contract horizon reaper (model/contract_horizon_reaper.go) is the only
// code that decides which contract may go. It deletes a contract with its
// closes, escrows, sweeps, extender parties and close reports in one
// transaction, under its keep rules, and the usage archive trigger copies a
// credit-bearing contract's proof in the same statement. Retirement deletes no
// row and judges none: it returns the storage of the rows the reaper has
// deleted, and keeps every row the reaper keeps, by construction.
//
//   - A day expires RetireDelay after its upper bound passes the reaper's
//     horizon (ContractDayRetention: 14 days at the shortest) while the
//     reaper's mode is on; otherwise at ContractRetention (91 days). With the
//     mode off the reaper deletes nothing, so an expired day stays.
//   - An expired day whose six leaves hold no tuple at all, live or dead, in a
//     heap or its TOAST, is dropped leaf by leaf (dropContractDayLeaves): each
//     leaf is detached with DETACH PARTITION ... CONCURRENTLY, which never
//     locks a parent in a mode a contract statement waits for, and the
//     detached table is then dropped under its own lock once it is read empty
//     again. Nothing a snapshot could see goes with it. A drop that fails
//     backs off, from 30 minutes doubling to 6 hours (DropRetryBase), instead
//     of trying again every run.
//   - An expired day that still holds rows has each leaf rewritten by CLUSTER
//     once the reaper has emptied it down to the rows it keeps. CLUSTER copies
//     every live and recently dead row version with its transaction ids (it is
//     MVCC-safe, unlike a copy or TRUNCATE), so every snapshot sees the same
//     rows after it, and the old files go back to the filesystem. A leaf goes
//     in its own transaction, which locks that leaf alone; its parents and
//     every other leaf stay untouched.
//   - A compacted day stays while the reaper keeps any of its rows. Once the
//     reaper's rescans have deleted them, the next run empties its leaves with
//     CLUSTER and drops them.
//
// The compaction is kept at day size. The reaper keeps about one contract in
// 900,000 at its horizon (early October on Main), about 140 of a day's 124M at
// 1,439 a second, so nearly every day holds kept rows when it expires, and
// some keep reasons last weeks. Main runs with vacuum_truncate off, so a day's
// leaves keep their files after vacuum, however empty. Without the rewrite, a
// single kept row, or none, would hold a whole day's 140-180 GiB until its
// drop; CLUSTER of a day moves about a seventh of a week's kept rows, and its
// empty result is the proof the drop needs that no snapshot can see a row.
//
// Locks follow the cutover's admission (db_contract_partition_admission.go):
// no step queues behind an autovacuum, a prepared transaction or a transaction
// older than LockSettings.MaxTransactionAge holding or awaiting a lock it
// conflicts with; each ACCESS EXCLUSIVE wait is at most LockTimeout (1 s), and
// the work done under the lock is cut off by its own statement timeout. The
// work under a lock is bounded by the rows the reaper keeps (MaxCompactRows),
// or is catalog work only.
//
// Until 2026-12-14 the drop took ACCESS EXCLUSIVE on all six parents in one
// LOCK TABLE, waiting up to 1 s. The horizon reaper's batches (2.4 to 2.7 s on
// Main, 2026-12-13) hold the parents almost all the time: younger than the
// admission's 5 s, longer than the 1 s wait. Every try from 12-13 06:08Z timed
// out, every 15 minutes, and queued every contract statement behind it for up
// to a second (about 600 backends at 23:14:41Z). A concurrent detach waits for
// those holders without holding or queueing for any lock a statement needs
// (owner decision 2026-12-14: "Detach concurrently + back-off").
package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/urnetwork/glog/v2026"
)

// The shortest contract horizon the reaper applies (model.ContractHorizonFloor:
// 14 days, owner 2026-11-23 for the C1 transition; 35 days from 2026-11-01): a
// day never expires sooner than this past its upper bound, whatever ctx
// carries. It equals the reaper's floor (model's
// TestContractDayRetentionFloorIsTheReaperFloor). Above it, a day the reaper
// empties at a shorter horizon would keep its storage until this floor, and
// the shorter horizon would return nothing after the cutover. Below it, it
// would never bind: the horizon ctx carries is the reaper's, never below the
// reaper's floor.
const ContractDayRetentionFloor = 14 * 24 * time.Hour

// Tunables of the retirement of expired contract days.
type ContractDayRetirementSettings struct {
	// How long past the horizon a day waits before it is examined: the reaper
	// reads a contract only its close settle time (2 hours) past the horizon,
	// and lags it further for the hours of its weekly rescan. A day examined
	// before the reaper has emptied it waits, reported, without a lock (the
	// statistics gate, ProbeGateRows).
	RetireDelay time.Duration
	// Admission before each lock request (MaxTransactionAge must be positive).
	LockSettings ContractPartitionLockSettings
	// Bounds each ACCESS EXCLUSIVE wait, and the lock statement as a whole.
	// Application statements on the leaf (or, for the drop, on the parents)
	// queue behind the request and give up after PgLockTimeout (2 s), so this
	// and the work under the lock stay below it.
	LockTimeout time.Duration
	// A leaf larger than CompactAboveBytes is counted only while the
	// statistics count at most this many live rows in it (n_live_tup, which
	// follows the reaper's deletes as they commit): a leaf the reaper has not
	// emptied, or one that holds more kept rows than a compaction moves (the
	// legacy partition), is left without a read.
	ProbeGateRows int64
	// The most live rows a leaf may hold to be compacted. CLUSTER's work, and
	// so its hold on the leaf's lock, grows with them. A day the reaper keeps
	// more rows of stays, reported.
	MaxCompactRows int64
	// Bounds the count of a leaf's live rows.
	ProbeTimeout time.Duration
	// Bounds CLUSTER's work once it holds its lock. A leaf that takes longer is
	// left as it was for a later run.
	CompactTimeout time.Duration
	// A leaf that still holds live rows is compacted only while its heap and
	// TOAST are larger than this, so a compacted leaf is not rewritten again.
	CompactAboveBytes int64
	// Bounds the drop's catalog work once it holds its locks.
	DropTimeout time.Duration
	// Bounds each lock wait of a leaf's DETACH PARTITION ... CONCURRENTLY or
	// FINALIZE, and above all its wait for the transactions that hold a lock on
	// the parent. None of those waits holds or queues for a lock that a contract
	// statement takes (the parent's lock is SHARE UPDATE EXCLUSIVE, and a leaf
	// pending detach is read by no new statement), so they may outlast Main's
	// longest readers of the parents (26 to 45 s, 2026-11-23).
	DetachLockTimeout time.Duration
	// Bounds a leaf's detach statement as a whole: both of its transactions and
	// the wait between them. Never past the run's budget.
	DetachTimeout time.Duration
	// A day's drop that failed waits before its next try: DropRetryBase times
	// two to the count of its consecutive failures, at most DropRetryMax.
	DropRetryBase time.Duration
	DropRetryMax  time.Duration
}

func DefaultContractDayRetirementSettings() *ContractDayRetirementSettings {
	return &ContractDayRetirementSettings{
		// the reaper's close settle time (2 h), the hours its weekly rescan
		// holds back its frontier (about 3 h at 1,900 contracts a second,
		// 2026-11-16), and an hour more. Held a day past the horizon, as the
		// weeks were, each day would hold 18 hours more of Main's inflow,
		// 105-135 GiB at 140-180 GiB a day.
		RetireDelay:   6 * time.Hour,
		LockSettings:  *DefaultContractPartitionLockSettings(),
		LockTimeout:   time.Second,
		ProbeGateRows: 1000000,
		// CLUSTER of 20,000 to 40,000 rows took 55-174 ms on PostgreSQL 18.7
		// (14 indexes on transfer_contract's leaf, a tmpfs volume); half that
		// leaves Main's busier disk margin under CompactTimeout
		MaxCompactRows:    10000,
		ProbeTimeout:      5 * time.Second,
		CompactTimeout:    500 * time.Millisecond,
		CompactAboveBytes: 256 * 1024 * 1024,
		DropTimeout:       500 * time.Millisecond,
		// past the longest readers of the parents with room to spare; a wait
		// that runs out leaves the leaf pending detach, which the next try
		// finalizes
		DetachLockTimeout: 2 * time.Minute,
		DetachTimeout:     5 * time.Minute,
		// 30 min, 1 h, 2 h, 4 h, then every 6 h: a cause that passes (a long
		// transaction, a vacuum, a deploy) is retried within the hour, and one
		// that stays costs at most 4 tries a day instead of 96, while a day of
		// 140 to 180 GiB waits at most 6 hours past its cause
		DropRetryBase: 15 * time.Minute,
		DropRetryMax:  6 * time.Hour,
	}
}

// How long a day's drop waits after its failures-th consecutive failure.
func contractDayDropBackoff(failures int, settings *ContractDayRetirementSettings) time.Duration {
	wait := settings.DropRetryBase
	for i := 0; i < failures && wait < settings.DropRetryMax; i += 1 {
		wait *= 2
	}
	return min(wait, settings.DropRetryMax)
}

// How long past its upper bound a contract day is kept: the contract horizon
// ctx carries while the reaper's mode is on (WithContractHorizon), between
// ContractDayRetentionFloor and ContractRetention; without one,
// ContractRetention.
func ContractDayRetention(ctx context.Context) time.Duration {
	horizon, ok := contractHorizonIn(ctx)
	if !ok {
		return ContractRetention
	}
	return min(max(horizon, ContractDayRetentionFloor), ContractRetention)
}

// How long past its upper bound a day expires: its retention and the
// settings' delay, never later than ContractRetention, the family's declared
// retention.
func contractDayExpiry(ctx context.Context, settings *ContractDayRetirementSettings) time.Duration {
	return min(ContractDayRetention(ctx)+settings.RetireDelay, ContractRetention)
}

// The family's RangeExpired: whether the day r (or the legacy partition, up to
// the cutover day) has expired at now.
func contractDayRangeExpired(ctx context.Context, now time.Time, r PartitionRange) bool {
	return contractDayExpired(ctx, now, r, DefaultContractDayRetirementSettings())
}

func contractDayExpired(ctx context.Context, now time.Time, r PartitionRange, settings *ContractDayRetirementSettings) bool {
	if r.Default || r.Upper.IsZero() {
		return false
	}
	return !now.Before(r.Upper.Add(contractDayExpiry(ctx, settings)))
}

// The expired ranges of the contract tables, oldest first: the canonical
// leaves of transfer_contract whose day has expired at now.
func contractExpiredDays(ctx context.Context, now time.Time, settings *ContractDayRetirementSettings) (expired []PartitionRange, err error) {
	var leaves []PartitionLeaf
	MaintenanceDb(ctx, func(conn PgConn) {
		leaves, err = contractPartitionFamily.ListLeaves(ctx, conn, ContractPartitionTables[0])
	})
	if err != nil {
		return nil, err
	}
	for _, leaf := range leaves {
		if leaf.Canonical && contractDayExpired(ctx, now, leaf.Range, settings) {
			expired = append(expired, leaf.Range)
		}
	}
	slices.SortStableFunc(expired, func(a PartitionRange, b PartitionRange) int {
		return a.Upper.Compare(b.Upper)
	})
	return
}

// One day's leaf of one contract table, as the catalog describes it.
type contractDayLeaf struct {
	table  string
	name   string
	exists bool
	// the leaf's TOAST table, schema-qualified; empty without one
	toast      string
	heapBytes  int64
	toastBytes int64
	// the live rows the statistics count; -1 without statistics
	liveRows   int64
	primaryKey string
	// attached to parent; false once detached (by an earlier run that did not
	// drop it)
	partition bool
	parent    string
	// a concurrent detach of it was interrupted: no new statement reads it,
	// and only FINALIZE completes its detach
	detachPending bool
}

// Bytes of tuples, live or dead, in the heap and its TOAST. Zero means the leaf
// holds no tuple at all: nothing any snapshot could read.
func (self contractDayLeaf) bytes() int64 {
	return self.heapBytes + self.toastBytes
}

// The six leaves of a day ($1, leaf names in table order), each with its
// storage, live row count, primary key and parent (the parent's name without
// its schema).
const contractDayLeavesSql = `
	SELECT
		leaf.name,
		relation.oid IS NOT NULL,
		coalesce(toast.oid::regclass::text, ''),
		coalesce(pg_relation_size(relation.oid), 0),
		coalesce(pg_relation_size(toast.oid), 0),
		coalesce(activity.n_live_tup, -1),
		coalesce((
			SELECT index_class.relname::text
			FROM pg_index AS index
			JOIN pg_class AS index_class ON index_class.oid = index.indexrelid
			WHERE index.indrelid = relation.oid AND index.indisprimary
		), ''),
		coalesce(relation.relispartition, false),
		coalesce(parent.relname::text, ''),
		coalesce(inheritance.inhdetachpending, false)
	FROM unnest($1::text[]) WITH ORDINALITY AS leaf (name, position)
	LEFT JOIN pg_class AS relation ON relation.oid = to_regclass('public.' || quote_ident(leaf.name))
	LEFT JOIN pg_class AS toast ON toast.oid = relation.reltoastrelid AND relation.reltoastrelid <> 0
	LEFT JOIN pg_stat_user_tables AS activity ON activity.relid = relation.oid
	LEFT JOIN pg_inherits AS inheritance ON inheritance.inhrelid = relation.oid
	LEFT JOIN pg_class AS parent ON parent.oid = inheritance.inhparent
	ORDER BY leaf.position
`

func readContractDayLeavesInConn(ctx context.Context, conn PgQuerier, r PartitionRange) (leaves []contractDayLeaf) {
	return readContractLeavesInConn(ctx, conn, ContractPartitionTables, contractPartitionFamily.LeafNames(r))
}

// The leaves names, of tables in the same order, as the catalog has them now.
func readContractLeavesInConn(ctx context.Context, conn PgQuerier, tables []string, names []string) (leaves []contractDayLeaf) {
	result, err := conn.Query(ctx, contractDayLeavesSql, names)
	WithPgResult(result, err, func() {
		for i := 0; result.Next(); i += 1 {
			leaf := contractDayLeaf{table: tables[i]}
			Raise(result.Scan(
				&leaf.name,
				&leaf.exists,
				&leaf.toast,
				&leaf.heapBytes,
				&leaf.toastBytes,
				&leaf.liveRows,
				&leaf.primaryKey,
				&leaf.partition,
				&leaf.parent,
				&leaf.detachPending,
			))
			leaves = append(leaves, leaf)
		}
	})
	return
}

func readContractDayLeaves(ctx context.Context, r PartitionRange) (leaves []contractDayLeaf, err error) {
	err = partitionRegistryRun(func() {
		MaintenanceDb(ctx, func(conn PgConn) {
			leaves = readContractDayLeavesInConn(ctx, conn, r)
		})
	})
	return
}

// The family's DropPrecondition: the day stays while any of its leaves holds
// a tuple, live or dead. Only the reaper deletes contract rows; a drop takes
// none with it.
func contractDayNotEmpty(ctx context.Context, conn PgQuerier, r PartitionRange) string {
	for _, leaf := range readContractDayLeavesInConn(ctx, conn, r) {
		if !leaf.exists {
			continue
		}
		if 0 < leaf.bytes() {
			return fmt.Sprintf("%s holds %d bytes of rows", leaf.name, leaf.bytes())
		}
	}
	return ""
}

func contractStatementTimeoutSql(timeout time.Duration) string {
	return fmt.Sprintf("SET LOCAL statement_timeout = '%dms'", max(int64(1), timeout.Milliseconds()))
}

// Counts a leaf's live rows, up to limit, along its key: the walk CLUSTER
// makes, which also brings the kept rows' pages into the cache for it. Like any
// index scan it marks the key entries of rows every snapshot sees deleted as
// dead, so where vacuum has not removed the reaper's last deletes yet (Main's
// leaves vacuum only every 5M to 25M dead rows), each run's walk gets further
// until it finishes within ProbeTimeout, and CLUSTER then skips those entries.
// A read only transaction; its lock (ACCESS SHARE) waits only behind an
// exclusive one.
func contractDayLeafLiveRows(ctx context.Context, leaf contractDayLeaf, limit int64, settings *ContractDayRetirementSettings) (rows int64, err error) {
	err = partitionRegistryRun(func() {
		MaintenanceTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, contractLockTimeoutSql(settings.LockTimeout)))
			RaisePgResult(tx.Exec(ctx, contractStatementTimeoutSql(settings.ProbeTimeout)))
			// the key's order, never a scan of the whole heap
			RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_seqscan = off`))
			RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_bitmapscan = off`))
			RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_indexonlyscan = off`))
			Raise(tx.QueryRow(
				ctx,
				fmt.Sprintf(`SELECT count(*) FROM (SELECT xmin FROM ONLY public.%s ORDER BY contract_id LIMIT $1) AS live`, quoteIdentifier(leaf.name)),
				limit,
			).Scan(&rows))
		}, TxReadCommitted, OptNoRetry(), pgx.ReadOnly)
	})
	return
}

// The planner settings of a compaction: with every page and CPU cost zero,
// CLUSTER's choice between an index scan and a sequential scan with a sort
// (plan_cluster_use_sort) compares two zero costs and takes the index scan.
// The scan then visits only the entries vacuum left in the key, the kept rows,
// however large the leaf's files and however its rows correlate with them.
// PostgreSQL 18 counts disabled plans apart from their costs, so enable_*
// settings do not reach that choice.
var contractCompactPlannerSql = []string{
	`SET LOCAL seq_page_cost = 0`,
	`SET LOCAL random_page_cost = 0`,
	`SET LOCAL cpu_tuple_cost = 0`,
	`SET LOCAL cpu_index_tuple_cost = 0`,
	`SET LOCAL cpu_operator_cost = 0`,
	`SET LOCAL enable_indexscan = on`,
}

// The statements of a leaf's compaction, after its admission: the leaf's lock,
// waited for at most LockTimeout; then CLUSTER along the primary key, which
// rewrites the heap, its TOAST and every index with only the live and recently
// dead row versions, under CompactTimeout; then the index's clustered mark
// cleared, so the leaf's catalog matches the others'.
func contractCompactLeafSql(leaf contractDayLeaf, settings *ContractDayRetirementSettings) (statements []string) {
	statements = append(
		statements,
		contractLockTimeoutSql(settings.LockTimeout),
		contractStatementTimeoutSql(settings.LockTimeout),
		fmt.Sprintf("LOCK TABLE public.%s IN ACCESS EXCLUSIVE MODE", quoteIdentifier(leaf.name)),
		contractStatementTimeoutSql(settings.CompactTimeout),
	)
	statements = append(statements, contractCompactPlannerSql...)
	statements = append(
		statements,
		fmt.Sprintf("CLUSTER public.%s USING %s", quoteIdentifier(leaf.name), quoteIdentifier(leaf.primaryKey)),
		fmt.Sprintf("ALTER TABLE public.%s SET WITHOUT CLUSTER", quoteIdentifier(leaf.name)),
	)
	return
}

// The admission of a leaf's compaction: the leaf and its TOAST, which CLUSTER
// locks too and autovacuum vacuums apart from the leaf.
func contractCompactScope(leaf contractDayLeaf, settings *ContractDayRetirementSettings) *contractLockScope {
	return &contractLockScope{
		relations: []string{"public." + leaf.name},
		toast:     true,
		request:   contractLockAccessExclusive,
		settings:  settings.LockSettings,
	}
}

// Rewrites a leaf with only the row versions it still holds. Returns
// ContractPartitionBusyError without locking anything when its admission finds
// a vacuum or a long transaction there.
func compactContractDayLeaf(ctx context.Context, leaf contractDayLeaf, settings *ContractDayRetirementSettings) error {
	if leaf.primaryKey == "" {
		return fmt.Errorf("%s has no primary key", leaf.name)
	}
	blockers, err := contractLockAdmission(ctx, contractCompactScope(leaf, settings))
	if err != nil {
		return err
	}
	if 0 < len(blockers) {
		return &ContractPartitionBusyError{Blockers: blockers}
	}
	return contractPartitionExec(ctx, contractCompactLeafSql(leaf, settings))
}

// The admission of a day's drop, and of each leaf's detach: the parents alone
// and the leaves with their TOAST, judged as a SHARE UPDATE EXCLUSIVE request.
// The detach takes that lock on the parent and the leaf, and ACCESS EXCLUSIVE
// on the leaf only once its own wait has outlasted every transaction that
// holds a lock on the parent, when no new statement reads the leaf. So an
// autovacuum, a prepared transaction or a long transaction holding a lock that
// conflicts with SHARE UPDATE EXCLUSIVE defers it, and the application's
// reads and writes never do: the detach waits for them instead, without
// holding a lock they need.
func contractDropDayScope(parents []string, leaves []contractDayLeaf, settings *ContractDayRetirementSettings) *contractLockScope {
	scope := &contractLockScope{toast: true, request: contractLockShareUpdateExclusive, settings: settings.LockSettings}
	for _, table := range parents {
		scope.only = append(scope.only, "public."+table)
	}
	for _, leaf := range leaves {
		if leaf.exists {
			scope.relations = append(scope.relations, "public."+leaf.name)
		}
	}
	return scope
}

// The drop refused because a leaf holds a tuple once its locks were held.
var errContractDayNotEmpty = errors.New("the day holds rows")

// The run's budget ran out before the drop's next step: the next run resumes.
var errContractDayDropDeadline = errors.New("the run's budget ran out")

// A day's bound in its tables, as the cutover and the days' creation attach it
// (contractDayPartitionSql): from the floor id of its start, or MINVALUE for
// the legacy partition, to the floor id of its end.
func contractDayBoundSql(r PartitionRange) string {
	lower := "MINVALUE"
	if !r.Lower.IsZero() {
		lower = contractIdLiteral(ContractIdFloor(r.Lower))
	}
	return fmt.Sprintf("FOR VALUES FROM (%s) TO (%s)", lower, contractIdLiteral(ContractIdFloor(r.Upper)))
}

// The statement that detaches leaf from table without an ACCESS EXCLUSIVE lock
// on table: DETACH PARTITION ... CONCURRENTLY, or FINALIZE for a detach an
// earlier try left pending (PostgreSQL refuses a new one while any partition
// of the table is pending detach).
func contractDetachLeafSql(table string, leaf string, pending bool) string {
	mode := "CONCURRENTLY"
	if pending {
		mode = "FINALIZE"
	}
	return fmt.Sprintf("ALTER TABLE public.%s DETACH PARTITION public.%s %s", quoteIdentifier(table), quoteIdentifier(leaf), mode)
}

// Runs one detach statement on a direct session of its own, outside any
// transaction block (PostgreSQL runs DETACH ... CONCURRENTLY as two
// transactions of its own), with its lock waits bounded by lockTimeout and the
// statement as a whole by timeout. The session is discarded after, so neither
// setting returns to the pool. A statement cut off in its wait leaves the leaf
// pending detach: no new statement reads it, and FINALIZE completes it.
func contractDetachExec(ctx context.Context, statement string, lockTimeout time.Duration, timeout time.Duration) (err error) {
	conn, err := AcquireMaintenanceDbConn(ctx)
	if err != nil {
		return err
	}
	defer discardPgConnection(ctx, conn)
	for _, setting := range []string{
		fmt.Sprintf("SET lock_timeout = '%dms'", max(int64(1), lockTimeout.Milliseconds())),
		fmt.Sprintf("SET statement_timeout = '%dms'", max(int64(1), timeout.Milliseconds())),
	} {
		if _, err = conn.Exec(ctx, setting); err != nil {
			return err
		}
	}
	_, err = conn.Exec(ctx, statement)
	return err
}

// Sees each detach statement before it runs. Nil in production; a test adds a
// row to the leaf there, as a write between the run's read and its detach
// would.
var contractDayDetachObserved func(table string, leaf string, statement string)

// Completes the pending detach of another leaf of table, if one is pending:
// PostgreSQL allows one per table, and refuses a new one until it is
// finalized. That leaf's day was dropping (retirement detaches only expired,
// empty days); its next try drops the detached table.
func finalizeOtherPendingContractDetach(ctx context.Context, table string, leaf string, settings *ContractDayRetirementSettings, bound time.Duration) error {
	var pending []string
	err := partitionRegistryRun(func() {
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(
				ctx,
				`SELECT child.relname::text
				FROM pg_inherits AS inheritance
				JOIN pg_class AS child ON child.oid = inheritance.inhrelid
				WHERE inheritance.inhparent = to_regclass('public.' || quote_ident($1)) AND inheritance.inhdetachpending
				ORDER BY 1`,
				table,
			)
			WithPgResult(result, err, func() {
				for result.Next() {
					var name string
					Raise(result.Scan(&name))
					pending = append(pending, name)
				}
			})
		})
	})
	if err != nil {
		return err
	}
	for _, name := range pending {
		if name == leaf {
			continue
		}
		statement := contractDetachLeafSql(table, name, true)
		contractPartitionGlogf("%s: finalizing the pending detach of %s first", table, name)
		if err := contractDetachExec(ctx, statement, min(settings.DetachLockTimeout, bound), min(settings.DetachTimeout, bound)); err != nil {
			return fmt.Errorf("finalize the pending detach of %s: %w", name, err)
		}
	}
	return nil
}

// Drops a detached leaf of table in its own transaction: its lock, waited for
// at most LockTimeout, then the leaf read again under it, which must be no
// partition (so no parent is locked) and hold no tuple. A leaf that holds one
// is attached to table again with the day's bound, so its rows read through
// the parent as before, and errContractDayNotEmpty is returned.
func dropDetachedContractDayLeaf(ctx context.Context, table string, name string, r PartitionRange, settings *ContractDayRetirementSettings) error {
	err := contractPartitionTx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, contractLockTimeoutSql(settings.LockTimeout)))
		RaisePgResult(tx.Exec(ctx, contractStatementTimeoutSql(settings.LockTimeout)))
		RaisePgResult(tx.Exec(ctx, fmt.Sprintf("LOCK TABLE public.%s IN ACCESS EXCLUSIVE MODE", quoteIdentifier(name))))
		RaisePgResult(tx.Exec(ctx, contractStatementTimeoutSql(settings.DropTimeout)))
		leaf := readContractLeavesInConn(ctx, tx, []string{table}, []string{name})[0]
		if !leaf.exists || leaf.partition {
			panic(fmt.Errorf("%s is not a detached table", name))
		}
		if 0 < leaf.bytes() {
			panic(fmt.Errorf("%w: %s holds %d bytes", errContractDayNotEmpty, name, leaf.bytes()))
		}
		RaisePgResult(tx.Exec(ctx, fmt.Sprintf("DROP TABLE public.%s", quoteIdentifier(name))))
	})
	if errors.Is(err, errContractDayNotEmpty) && !r.Upper.IsZero() {
		// ATTACH takes SHARE UPDATE EXCLUSIVE on the parent, and skips its scan:
		// the detach left a check of the same bound on the leaf
		attachErr := contractPartitionExec(ctx, []string{
			contractLockTimeoutSql(settings.DetachLockTimeout),
			contractStatementTimeoutSql(settings.DetachTimeout),
			fmt.Sprintf("ALTER TABLE public.%s ATTACH PARTITION public.%s %s", quoteIdentifier(table), quoteIdentifier(name), contractDayBoundSql(r)),
		})
		if attachErr != nil {
			glog.Errorf("[cp]%s holds rows once detached and could not be attached to %s again (the next run tries again): %s\n", name, table, attachErr)
			return fmt.Errorf("%w; attaching it again failed: %s", err, attachErr)
		}
		contractPartitionGlogf("%s held rows once detached; attached to %s again", name, table)
	}
	return err
}

// Drops a day's leaves one at a time, children first and transfer_contract's
// last, so the day stays listed until its last leaf goes. No step locks a
// parent in a mode a contract statement waits for:
//   - DETACH PARTITION ... CONCURRENTLY, after its own admission, on a direct
//     session (contractDetachExec). Its first transaction takes SHARE UPDATE
//     EXCLUSIVE on the parent and the leaf and marks the leaf pending detach,
//     so no new statement reads it; it then waits for every transaction that
//     holds a lock on the parent, holding none itself; its second transaction
//     takes SHARE UPDATE EXCLUSIVE on the parent and ACCESS EXCLUSIVE on the
//     leaf. A detach an earlier try left pending is finalized instead (FINALIZE
//     waits for the snapshots older than its own).
//   - The detached table's drop (dropDetachedContractDayLeaf), which reads it
//     again under its own lock: no row can be lost to a write that landed
//     after the run's first read.
//
// The day is read again first, and each leaf once more just before its detach:
// a day or leaf that holds a tuple is refused (errContractDayNotEmpty) with
// nothing detached. A leaf an earlier try detached but did not drop goes by
// the second step alone, and one it dropped is passed over. dropped names the
// leaves this call dropped, also when it stops at a failure; the next try
// resumes from what remains. No parent has a DEFAULT partition, with which
// PostgreSQL refuses a concurrent detach.
func dropContractDayLeaves(ctx context.Context, r PartitionRange, leaves []contractDayLeaf, settings *ContractDayRetirementSettings, deadline time.Time) (dropped []string, err error) {
	if leaves, err = readContractDayLeaves(ctx, r); err != nil {
		return nil, err
	}
	for _, leaf := range leaves {
		// a leaf already pending detach, or detached, holds what it holds:
		// its drop reads it, and attaches it again if it holds a tuple
		if leaf.partition && !leaf.detachPending && 0 < leaf.bytes() {
			return nil, fmt.Errorf("%w: %s holds %d bytes", errContractDayNotEmpty, leaf.name, leaf.bytes())
		}
	}
	blockers, err := contractLockAdmission(ctx, contractDropDayScope(ContractPartitionTables, leaves, settings))
	if err != nil {
		return nil, err
	}
	if 0 < len(blockers) {
		return nil, &ContractPartitionBusyError{Blockers: blockers}
	}
	byTable := map[string]contractDayLeaf{}
	for _, leaf := range leaves {
		byTable[leaf.table] = leaf
	}
	tables := slices.Clone(ContractPartitionTables)
	slices.Reverse(tables)
	for _, table := range tables {
		leaf, ok := byTable[table]
		if !ok || !leaf.exists {
			// dropped by an earlier try
			continue
		}
		bound := time.Until(deadline)
		if bound < settings.LockTimeout {
			return dropped, errContractDayDropDeadline
		}
		if leaf.partition {
			if leaf.parent != table {
				return dropped, fmt.Errorf("%s is a partition of %s, not of %s", leaf.name, leaf.parent, table)
			}
			// the leaf as it is now: the earlier leaves' detaches may have
			// waited minutes
			if err := partitionRegistryRun(func() {
				MaintenanceDb(ctx, func(conn PgConn) {
					leaf = readContractLeavesInConn(ctx, conn, []string{table}, []string{leaf.name})[0]
				})
			}); err != nil {
				return dropped, err
			}
			if !leaf.exists || !leaf.partition || leaf.parent != table {
				return dropped, fmt.Errorf("%s changed while the day dropped", leaf.name)
			}
			if !leaf.detachPending && 0 < leaf.bytes() {
				return dropped, fmt.Errorf("%w: %s holds %d bytes", errContractDayNotEmpty, leaf.name, leaf.bytes())
			}
			blockers, err := contractLockAdmission(ctx, contractDropDayScope([]string{table}, []contractDayLeaf{leaf}, settings))
			if err != nil {
				return dropped, err
			}
			if 0 < len(blockers) {
				return dropped, &ContractPartitionBusyError{Blockers: blockers}
			}
			if !leaf.detachPending {
				if err := finalizeOtherPendingContractDetach(ctx, table, leaf.name, settings, bound); err != nil {
					return dropped, err
				}
				if bound = time.Until(deadline); bound < settings.LockTimeout {
					return dropped, errContractDayDropDeadline
				}
			}
			statement := contractDetachLeafSql(table, leaf.name, leaf.detachPending)
			if contractDayDetachObserved != nil {
				contractDayDetachObserved(table, leaf.name, statement)
			}
			if err := contractDetachExec(ctx, statement, min(settings.DetachLockTimeout, bound), min(settings.DetachTimeout, bound)); err != nil {
				return dropped, fmt.Errorf("detach %s: %w", leaf.name, err)
			}
		}
		if err := dropDetachedContractDayLeaf(ctx, table, leaf.name, r, settings); err != nil {
			return dropped, err
		}
		dropped = append(dropped, leaf.name)
	}
	return
}

// Drops the detached tables of days that are no longer listed: once
// transfer_contract's leaf is detached its day leaves the catalog's list, and
// it is the last leaf of its day to go, so only it can be left behind (a try
// that ended between its detach and its drop). Only an expired day's table, or
// the legacy partition's, and only while it holds no tuple: one that holds
// rows is reported and left alone.
func dropDetachedContractAnchors(ctx context.Context, now time.Time, listed []PartitionRange, settings *ContractDayRetirementSettings, deadline time.Time, report *ContractPartitionReport) {
	table := ContractPartitionTables[0]
	var names []string
	err := partitionRegistryRun(func() {
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(
				ctx,
				`SELECT relation.relname::text
				FROM pg_class AS relation
				WHERE relation.relnamespace = 'public'::regnamespace
					AND relation.relkind = 'r'
					AND NOT relation.relispartition
					AND starts_with(relation.relname::text, $1)
				ORDER BY 1`,
				table+"_",
			)
			WithPgResult(result, err, func() {
				for result.Next() {
					var name string
					Raise(result.Scan(&name))
					names = append(names, name)
				}
			})
		})
	})
	if err != nil {
		glog.Errorf("[cp]could not list detached contract leaves: %s\n", err)
		return
	}
	for _, name := range names {
		r, ok := contractPartitionFamily.ParseLeafName(table, name)
		if !ok || r.Default {
			continue
		}
		if !r.Legacy && !contractDayExpired(ctx, now, r, settings) {
			continue
		}
		if slices.ContainsFunc(listed, func(other PartitionRange) bool {
			return contractPartitionFamily.LeafName(table, other) == name
		}) {
			continue
		}
		if !time.Now().Before(deadline) {
			report.More = true
			return
		}
		if r.Legacy {
			// its bound is no longer in the catalog: never attached again
			r = PartitionRange{Legacy: true}
		}
		if err := dropDetachedContractDayLeaf(ctx, table, name, r, settings); err != nil {
			report.Blocked[name] = contractRetirementFailure("drop the detached table", err)
			continue
		}
		report.Dropped = append(report.Dropped, name)
	}
}

// Why a step did not run: a busy admission, a lock or statement timeout, or
// another failure, in one line.
func contractRetirementFailure(step string, err error) string {
	var busy *ContractPartitionBusyError
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &busy):
		return fmt.Sprintf("%s waits, without queueing, for: %s", step, strings.Join(busy.Blockers, "; "))
	case errors.As(err, &pgErr) && (pgErr.Code == "55P03" || pgErr.Code == "40P01"):
		return fmt.Sprintf("%s: its lock was busy; retried next run", step)
	case errors.As(err, &pgErr) && pgErr.Code == "57014":
		return fmt.Sprintf("%s: cut off by its statement timeout; nothing changed", step)
	default:
		return fmt.Sprintf("%s: %s", step, err)
	}
}

// A day whose drop failed, as the task's cursor carries it from run to run.
type ContractDayDropRetry struct {
	// consecutive failed tries
	Failures int `json:"failures"`
	// the next try comes no sooner
	NotBefore time.Time `json:"not_before"`
	// the last failure
	Reason string `json:"reason,omitempty"`
}

// Retires each expired day, oldest first, until deadline (see the file
// comment). retries holds the days whose drop failed, by their
// transfer_contract leaf; the returned map is the next run's, with only the
// days still expired.
func retireExpiredContractDays(ctx context.Context, now time.Time, settings *ContractDayRetirementSettings, deadline time.Time, report *ContractPartitionReport, retries map[string]ContractDayDropRetry) (nextRetries map[string]ContractDayDropRetry) {
	expired, err := contractExpiredDays(ctx, now, settings)
	if err != nil {
		glog.Errorf("[cp]%s\n", err)
		return retries
	}
	nextRetries = map[string]ContractDayDropRetry{}
	for _, r := range expired {
		day := contractPartitionFamily.LeafName(ContractPartitionTables[0], r)
		if retry, ok := retries[day]; ok {
			nextRetries[day] = retry
		}
	}
	for _, r := range expired {
		if !time.Now().Before(deadline) {
			report.More = true
			return
		}
		retireContractDay(ctx, now, r, settings, deadline, report, nextRetries)
	}
	dropDetachedContractAnchors(ctx, now, expired, settings, deadline, report)
	return
}

// One expired day: compacts each leaf the reaper has emptied down to the rows
// it keeps, and drops the day once its leaves hold no tuple, unless an earlier
// try failed within its back-off. A leaf that no longer exists was dropped by
// an earlier try: the day's other leaves hold no row (a drop starts only once
// all six are empty), and go next.
func retireContractDay(ctx context.Context, now time.Time, r PartitionRange, settings *ContractDayRetirementSettings, deadline time.Time, report *ContractPartitionReport, retries map[string]ContractDayDropRetry) {
	day := contractPartitionFamily.LeafName(ContractPartitionTables[0], r)
	leaves, err := readContractDayLeaves(ctx, r)
	if err != nil {
		report.Blocked[day] = fmt.Sprintf("read its leaves: %s", err)
		return
	}
	empty := func(leaves []contractDayLeaf) bool {
		return !slices.ContainsFunc(leaves, func(leaf contractDayLeaf) bool {
			return 0 < leaf.bytes()
		})
	}

	if !empty(leaves) {
		kept := int64(0)
		blocked := false
		for _, leaf := range leaves {
			if leaf.bytes() == 0 {
				continue
			}
			if !time.Now().Before(deadline) {
				report.More = true
				return
			}
			small := leaf.bytes() <= settings.CompactAboveBytes
			if !small && settings.ProbeGateRows < leaf.liveRows {
				report.Blocked[leaf.name] = fmt.Sprintf(
					"about %d live rows by the statistics in %d bytes: the reaper has not emptied it, or keeps more than a compaction moves",
					leaf.liveRows,
					leaf.bytes(),
				)
				blocked = true
				continue
			}
			live, err := contractDayLeafLiveRows(ctx, leaf, settings.MaxCompactRows+1, settings)
			if err != nil {
				report.Blocked[leaf.name] = contractRetirementFailure("count its live rows", err)
				blocked = true
				continue
			}
			if settings.MaxCompactRows < live {
				report.Blocked[leaf.name] = fmt.Sprintf(
					"more than %d live rows: the reaper keeps them, or has not reaped the day",
					settings.MaxCompactRows,
				)
				blocked = true
				continue
			}
			kept += live
			if 0 < live && small {
				// compact already
				continue
			}
			if err := compactContractDayLeaf(ctx, leaf, settings); err != nil {
				report.Blocked[leaf.name] = contractRetirementFailure("compact", err)
				blocked = true
				continue
			}
			report.Compacted = append(report.Compacted, leaf.name)
			contractPartitionGlogf("compacted %s: %d bytes held %d live rows", leaf.name, leaf.bytes(), live)
		}
		if blocked {
			return
		}
		if leaves, err = readContractDayLeaves(ctx, r); err != nil {
			report.Blocked[day] = fmt.Sprintf("read its leaves: %s", err)
			return
		}
		if !empty(leaves) {
			if kept == 0 {
				// CLUSTER copied rows the reaper deleted after the oldest
				// snapshot of the server began: its horizon is the oldest
				// transaction running in any database, its own snapshot
				// included. They go once that transaction ends.
				report.Blocked[day] = "its leaves hold no live row, only rows deleted after the oldest open transaction (of any database) began, or written since the count; it drops once they are dead to every snapshot"
				return
			}
			// the rows the reaper keeps, until its rescans delete them
			report.Kept[day] = kept
			return
		}
	}

	if !time.Now().Before(deadline) {
		report.More = true
		return
	}
	if retry, ok := retries[day]; ok && now.Before(retry.NotBefore) {
		report.Blocked[day] = fmt.Sprintf(
			"its drop failed %d time(s), last: %s; the next try waits until %s",
			retry.Failures,
			retry.Reason,
			retry.NotBefore.UTC().Format(time.RFC3339),
		)
		return
	}
	dropped, err := dropContractDayLeaves(ctx, r, leaves, settings, deadline)
	report.Dropped = append(report.Dropped, dropped...)
	var busy *ContractPartitionBusyError
	switch {
	case err == nil:
		delete(retries, day)
		if 0 < len(dropped) {
			contractPartitionGlogf("dropped %s", strings.Join(dropped, ", "))
		}
	case errors.Is(err, errContractDayDropDeadline):
		// not a try: the next run goes on
		report.More = true
	case errors.As(err, &busy):
		// nothing was locked; the next run reads again
		report.Blocked[day] = contractRetirementFailure("drop", err)
	case errors.Is(err, errContractDayNotEmpty):
		// the day is read again next run, and compacted or dropped by its rows
		report.Blocked[day] = fmt.Sprintf("a row landed in the day before its drop; the leaf stays attached: %s", err)
	default:
		retry := retries[day]
		retry.Failures += 1
		wait := contractDayDropBackoff(retry.Failures, settings)
		retry.NotBefore = now.Add(wait)
		retry.Reason = err.Error()
		retries[day] = retry
		report.Blocked[day] = fmt.Sprintf("drop failed (try %d): %s; the next try waits %s", retry.Failures, err, wait)
		glog.Errorf("[cp]the drop of %s failed (try %d, the next in %s): %s\n", day, retry.Failures, wait, err)
	}
}

// Waits until every row deleted before the call is dead to every snapshot, so
// that a compaction (CLUSTER) copies none of them, and returns nil; or returns
// what still holds them once timeout has passed. Two things decide it:
//   - every transaction id assigned before the call has ended, in every
//     database of the server, prepared transactions included: CLUSTER takes
//     its horizon from its own snapshot too, and a snapshot's xmin is the
//     oldest transaction id running anywhere on the server;
//   - no other backend of this database holds a snapshot or a transaction id
//     from before the call.
//
// A wait for the second alone, which the S1 tests used, let a compaction copy
// the rows it had deleted whenever another database of the shared local test
// server held a transaction open across them, and the day stayed
// (TestContractDayRetirementKeepsWhatTheReaperKeeps, 2026-11-17).
func Testing_WaitForSnapshotHorizon(ctx context.Context, timeout time.Duration) error {
	// the first transaction id not yet assigned when the call starts
	var since string
	MaintenanceDb(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, `SELECT pg_snapshot_xmax(pg_current_snapshot())::text`).Scan(&since))
	})
	deadline := time.Now().Add(timeout)
	for {
		var passed bool
		var holders string
		MaintenanceDb(ctx, func(conn PgConn) {
			Raise(conn.QueryRow(ctx, testingSnapshotHorizonSql, since).Scan(&passed, &holders))
		})
		if passed {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("transactions from before transaction id %s still run, or hold a snapshot of this database: %s", since, holders)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Whether every transaction id below $1 has ended on the server and no other
// backend of this database holds a snapshot or a transaction id below it; and
// what does, one line each: a backend of any database with such a transaction
// id, a backend of this database with such a snapshot, a prepared
// transaction. A snapshot taken now has the oldest running transaction id of
// the server as its xmin (lazy vacuums aside), the horizon CLUSTER computes
// from its own.
const testingSnapshotHorizonSql = `
	WITH since AS (
		SELECT $1::text::xid8 AS full_id, (($1::text::numeric % 4294967296)::bigint)::text::xid AS id
	), holders AS (
		SELECT format('pid %s (%s, database %s) transaction id %s, its transaction from %s', activity.pid, activity.backend_type, activity.datname, activity.backend_xid, activity.xact_start) AS line
		FROM pg_stat_activity AS activity, since
		WHERE activity.pid <> pg_backend_pid() AND activity.backend_xid IS NOT NULL AND age(since.id) < age(activity.backend_xid)
		UNION ALL
		SELECT format('pid %s (%s) of this database holds a snapshot from transaction id %s, its transaction from %s', activity.pid, activity.backend_type, activity.backend_xmin, activity.xact_start)
		FROM pg_stat_activity AS activity, since
		WHERE activity.pid <> pg_backend_pid() AND activity.datname = current_database() AND activity.backend_xmin IS NOT NULL AND age(since.id) < age(activity.backend_xmin)
		UNION ALL
		SELECT format('prepared transaction %s (database %s) transaction id %s, prepared %s', prepared.gid, prepared.database, prepared.transaction, prepared.prepared)
		FROM pg_prepared_xacts AS prepared, since
		WHERE age(since.id) < age(prepared.transaction)
	)
	SELECT
		since.full_id <= pg_snapshot_xmin(pg_current_snapshot()) AND NOT EXISTS (SELECT 1 FROM holders),
		coalesce((SELECT string_agg(line, '; ') FROM holders), '')
	FROM since
`
