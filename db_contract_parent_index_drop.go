package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Dropping an index from a partitioned contract table
// (CONTRACT-PARTITION.md "Optional: an index diet").
//
// PostgreSQL keeps a partitioned index on every partition: a leaf of it can
// be neither dropped on its own (the parent index requires it) nor detached,
// every partition created or attached later builds its own leaf, and DROP
// INDEX CONCURRENTLY refuses a partitioned index. The only drop is a plain
// DROP INDEX of the parent index, which takes ACCESS EXCLUSIVE on the parent
// table and every partition, and drops every leaf in one transaction. No
// partition template can leave the index off the new days while the parent
// keeps it.
//
// So the drop is an operator step, never a migration the nightly runs: it
// takes the locks the way the cutover's swap does (db_contract_partition_admission.go),
// as a bounded blip of the table's traffic:
//   - each try first waits until no autovacuum, prepared transaction or
//     transaction older than MaxTransactionAge holds or awaits a lock on the
//     table or a partition (contractLockAdmission), so the request never
//     queues traffic behind one;
//   - LOCK TABLE takes the parent's and every partition's lock in the order
//     the application's statements take them, parent first, and waits at most
//     LockWait in all (its statement_timeout, and lock_timeout for each lock);
//   - the drop itself is catalog work, and its commit removes the leaves'
//     files and scans shared buffers once for their pages. On Main (256 GB of
//     shared buffers, a full-size leaf per retained day) that commit is the
//     part of the blip no timeout bounds; each try logs its measured hold.
//   - a busy try is retried up to Attempts times, RetryInterval to twice it
//     apart, so each blip is alone.
//
// Before the drop, every reader of the index must plan on another one: a
// reader left without it scans every day's partition.

// The full (balance_id, contract_id) index of transfer_escrow (migrations 593
// and 594). Every reader of transfer_escrow by balance reads only unsettled
// escrows, through transfer_escrow_unsettled_balance_contract, or reads by
// contract through the primary key; Main's day leaves of it were scanned 215
// times on 2026-12-16 against 1.3 billion primary key and 2.3 billion partial
// index scans, while every escrow insert and every settle (never a HOT
// update, since settled is in the partial indexes' predicates) writes it: 11
// to 16 GB a day.
const TransferEscrowBalanceContractIndex = "transfer_escrow_balance_contract"

type ContractParentIndexDropSettings struct {
	// Admission before each try (MaxTransactionAge must be positive).
	LockSettings ContractPartitionLockSettings
	// Bounds the LOCK TABLE statement as a whole: every lock of the parent
	// and its partitions. With the commit's hold it should stay below the
	// application's PgLockTimeout (2 s), so a statement queued behind the
	// drop waits instead of failing.
	LockWait time.Duration
	// Bounds the drop's catalog work once it holds the locks.
	DropTimeout   time.Duration
	Attempts      int
	RetryInterval time.Duration
}

func DefaultContractParentIndexDropSettings() *ContractParentIndexDropSettings {
	return &ContractParentIndexDropSettings{
		LockSettings:  ContractPartitionLockSettings{MaxTransactionAge: contractSwapMaxTransactionAge},
		LockWait:      500 * time.Millisecond,
		DropTimeout:   10 * time.Second,
		Attempts:      contractSwapAttempts,
		RetryInterval: contractSwapRetryInterval,
	}
}

func (self *ContractParentIndexDropSettings) validate() error {
	if self.LockSettings.MaxTransactionAge <= 0 || self.LockWait < time.Millisecond || self.DropTimeout < time.Millisecond ||
		self.Attempts < 1 || self.RetryInterval < 0 {
		return errors.New("the drop requires a positive transaction age, a lock wait and drop timeout of at least a millisecond, at least one attempt and a non-negative retry interval")
	}
	return nil
}

// One leaf of a partitioned index.
type ContractParentIndexLeaf struct {
	Index     string
	Partition string
	Bytes     int64
}

type ContractParentIndexDropReport struct {
	Table string
	Index string
	// the index existed on the table when the run started
	Existed bool
	// the table is partitioned (a plain table's index is dropped concurrently)
	Partitioned bool
	Leaves      []ContractParentIndexLeaf
	Bytes       int64
	Dropped     bool
	Attempts    int
	// the successful try, from its LOCK TABLE to its commit's return: the
	// time the table's traffic queued behind it
	Hold time.Duration
}

// Drops transfer_escrow_balance_contract (TransferEscrowBalanceContractIndex).
// A dry run reads the index, its leaves and the admission, and changes nothing.
func DropTransferEscrowBalanceContractIndex(ctx context.Context, dryRun bool, settings *ContractParentIndexDropSettings, logf func(string, ...any)) (*ContractParentIndexDropReport, error) {
	return dropContractParentIndex(ctx, "transfer_escrow", TransferEscrowBalanceContractIndex, dryRun, settings, logf)
}

func dropContractParentIndex(ctx context.Context, table string, index string, dryRun bool, settings *ContractParentIndexDropSettings, logf func(string, ...any)) (report *ContractParentIndexDropReport, returnErr error) {
	if !slices.Contains(ContractPartitionTables, table) {
		return nil, fmt.Errorf("%s is not a contract table", table)
	}
	if err := settings.validate(); err != nil {
		return nil, err
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	report = &ContractParentIndexDropReport{Table: table, Index: index}
	defer func() {
		if r := recover(); r != nil {
			if err, ok := r.(error); ok {
				returnErr = err
			} else {
				returnErr = fmt.Errorf("%v", r)
			}
		}
	}()

	var indexTable string
	var relkind string
	var constraint string
	MaintenanceDb(ctx, func(conn PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				index_state.indrelid::regclass::text,
				table_class.relkind::text,
				coalesce((SELECT conname FROM pg_constraint WHERE conindid = index_state.indexrelid LIMIT 1), '')
			FROM pg_index index_state
			INNER JOIN pg_class table_class ON table_class.oid = index_state.indrelid
			WHERE index_state.indexrelid = to_regclass($1)
			`,
			"public."+index,
		)
		WithPgResult(result, err, func() {
			if result.Next() {
				Raise(result.Scan(&indexTable, &relkind, &constraint))
				report.Existed = true
			}
		})
		if !report.Existed {
			return
		}
		result, err = conn.Query(
			ctx,
			`
			WITH RECURSIVE tree (relid) AS (
				SELECT to_regclass($1)::oid
				UNION
				SELECT inheritance.inhrelid FROM pg_inherits inheritance JOIN tree ON inheritance.inhparent = tree.relid
			)
			SELECT index_class.relname::text, index_state.indrelid::regclass::text, pg_relation_size(index_class.oid)
			FROM tree
			INNER JOIN pg_class index_class ON index_class.oid = tree.relid
			INNER JOIN pg_index index_state ON index_state.indexrelid = tree.relid
			WHERE index_class.relkind = 'i'
			ORDER BY index_class.relname
			`,
			"public."+index,
		)
		WithPgResult(result, err, func() {
			for result.Next() {
				var leaf ContractParentIndexLeaf
				Raise(result.Scan(&leaf.Index, &leaf.Partition, &leaf.Bytes))
				report.Leaves = append(report.Leaves, leaf)
				report.Bytes += leaf.Bytes
			}
		})
	})
	if !report.Existed {
		logf("%s does not exist: nothing to drop", index)
		return report, nil
	}
	if indexTable != table && indexTable != "public."+table {
		return report, fmt.Errorf("%s is an index of %s, not of %s", index, indexTable, table)
	}
	if constraint != "" {
		return report, fmt.Errorf("%s backs the constraint %s; drop the constraint instead", index, constraint)
	}
	report.Partitioned = relkind == "p"
	logf("%s on %s: %d leaves, %d bytes", index, table, len(report.Leaves), report.Bytes)

	if !report.Partitioned {
		// a plain table's index drops without blocking its traffic
		if dryRun {
			logf("dry run: %s would be dropped concurrently", index)
			return report, nil
		}
		MaintenanceDb(ctx, func(conn PgConn) {
			WithoutTransactionTimeout(ctx, conn, func() {
				RaisePgResult(conn.Exec(ctx, fmt.Sprintf("DROP INDEX CONCURRENTLY IF EXISTS public.%s", quoteIdentifier(index))))
			})
		}, OptReadWrite(), OptNoRetry())
		report.Dropped = true
		report.Attempts = 1
		logf("dropped %s concurrently", index)
		return report, nil
	}

	scope := &contractLockScope{
		relations: []string{"public." + table},
		request:   contractLockAccessExclusive,
		settings:  settings.LockSettings,
	}
	if dryRun {
		blockers, err := contractLockAdmission(ctx, scope)
		if err != nil {
			return report, err
		}
		if 0 < len(blockers) {
			logf("dry run: a try now would wait for: %s", strings.Join(blockers, "; "))
		} else {
			logf("dry run: a try now would be admitted")
		}
		return report, nil
	}

	lockStatement := fmt.Sprintf("LOCK TABLE public.%s IN ACCESS EXCLUSIVE MODE", quoteIdentifier(table))
	dropStatement := fmt.Sprintf("DROP INDEX IF EXISTS public.%s", quoteIdentifier(index))
	err := contractPartitionRetryWhen(ctx, scope, func() error {
		report.Attempts += 1
		var lockStart time.Time
		err := contractPartitionTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, contractLockTimeoutSql(settings.LockWait)))
			RaisePgResult(tx.Exec(ctx, contractStatementTimeoutSql(settings.LockWait)))
			lockStart = time.Now()
			contractExecLockStatement(ctx, tx, lockStatement)
			RaisePgResult(tx.Exec(ctx, contractStatementTimeoutSql(settings.DropTimeout)))
			RaisePgResult(tx.Exec(ctx, dropStatement))
		})
		if err == nil {
			report.Hold = time.Since(lockStart)
		}
		return err
	}, settings.Attempts, settings.RetryInterval, logf)
	if err != nil {
		return report, err
	}
	report.Dropped = true
	logf("dropped %s with its %d leaves (%d bytes) on try %d; the table's traffic queued for at most %s", index, len(report.Leaves), report.Bytes, report.Attempts, report.Hold)
	return report, nil
}
