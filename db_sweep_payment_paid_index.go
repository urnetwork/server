package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// The sweep payment index made partial (docs/DB-GROWTH-1217.md L7; owner
// 2026-12-17 "Prep now, drop after epoch 10").
//
// transfer_escrow_sweep_payment_contract, the full (payment_id, contract_id)
// index of migration 597, holds an entry for every sweep: about 6 GiB a day on
// Main in 2026-12. Payments no longer stamp sweeps since the payout cutover, so
// every entry is a NULL payment id (every row of the 11-30, 12-07 and 12-16
// leaves), and no reader looks for one: each reader of the index names a
// payment by equality, IN, ANY, a range or a join on payment_id, a strict
// condition from which PostgreSQL proves payment_id IS NOT NULL. The partial
// index of the paid sweeps serves them all (model
// TestSweepPaymentReadersPlanOnThePaidIndex). The sweeps' other payment-keyed
// index, (network_id, payment_id, payout_byte_count), stays full: the provider
// payout stats read a network's sweeps of a window through it, unpaid ones
// included.
//
// PostgreSQL clones a partitioned index into every partition attached later
// (db_contract_parent_index_drop.go), so no new day can leave the full index
// off while the parent has it, and the change takes four steps:
//
//  1. Prepare (an operator step: bringyourctl db prepare-sweep-payment-index):
//     the partial index ON ONLY the parent, then a leaf on each partition, built
//     concurrently and attached one partition at a time, newest first. The
//     shell's creation takes the parent's SHARE lock alone for its catalog work
//     and a leaf's attach an ACCESS EXCLUSIVE lock on the new leaf index, each
//     admitted first and bounded like the drop's lock; a build takes SHARE
//     UPDATE EXCLUSIVE on its partition, which reads and writes never wait for.
//     A partition created after the shell builds its own leaf when it is
//     attached. A run resumes where the last one stopped.
//  2. The migration (sweepPaymentPaidIndexMigration) records the index. On a
//     prepared database it reads only the catalog and takes no lock.
//  3. The drop (an operator step with the owner's go: bringyourctl db
//     drop-sweep-payment-index): the full parent index with every leaf, under
//     ACCESS EXCLUSIVE on the parent and every partition, admitted and bounded
//     (dropContractParentIndex). It refuses until the partial index is valid,
//     that is attached on every partition.
//  4. An index diet migration records the drop, after it, so the schema audit
//     never rebuilds the full index (IndexDietSweepPaymentContractIndexDrop,
//     db_index_diet_migrations.go). Main's drop ran on 2026-12-19, before the
//     record merged. A bringyourctl without the audit's acceptance of the drop
//     (acceptSweepPaymentContractIndexDrop) or the record must never run db
//     audit --fix on a database the drop has run on: its additive fix would
//     build the full index on every partition under a lock that stops writes.

// The full (payment_id, contract_id) index of transfer_escrow_sweep.
const TransferEscrowSweepPaymentContractIndex = "transfer_escrow_sweep_payment_contract"

// The partial index of the paid sweeps that replaces it.
const TransferEscrowSweepPaymentPaidIndex = "transfer_escrow_sweep_payment_paid"

// What follows the table in the partial index's CREATE INDEX.
const TransferEscrowSweepPaymentPaidIndexShape = "(payment_id, contract_id) WHERE payment_id IS NOT NULL"

// The partial index as pg_get_indexdef renders it on a plain table (a
// partitioned parent's adds ONLY before the table).
const TransferEscrowSweepPaymentPaidIndexDefinition = "CREATE INDEX transfer_escrow_sweep_payment_paid ON public.transfer_escrow_sweep USING btree (payment_id, contract_id) WHERE (payment_id IS NOT NULL)"

var sweepPaymentPaidIndexMigration = newContractIndexMigration(
	"transfer_escrow_sweep",
	TransferEscrowSweepPaymentPaidIndex,
	TransferEscrowSweepPaymentPaidIndexShape,
)

// The version a database reaches once the partial index's migration has
// applied: its position in the migration list plus one.
func SweepPaymentPaidIndexMigrationVersion() int {
	for index, listed := range migrations {
		if listed == any(sweepPaymentPaidIndexMigration) {
			return index + 1
		}
	}
	panic(fmt.Errorf("the %s migration is not in the migration list", TransferEscrowSweepPaymentPaidIndex))
}

// The prepare's locks: the shell's creation and each leaf's attach.
type SweepPaymentIndexPrepareSettings struct {
	// Admission before each lock request (MaxTransactionAge must be
	// positive): no autovacuum, prepared transaction or older transaction
	// holds or awaits a lock on the table the request would queue traffic on.
	LockSettings ContractPartitionLockSettings
	// Bounds each lock request (its lock_timeout and statement_timeout).
	// Statements on the table queue behind a waiting request, so it stays
	// below the application's PgLockTimeout (2 s).
	LockWait      time.Duration
	Attempts      int
	RetryInterval time.Duration
	// The most partitions one run builds a leaf on; 0 for all of them.
	MaxLeaves int
	// Build only on these partitions, when any are named; the shell is
	// created either way.
	Partitions []string
}

func DefaultSweepPaymentIndexPrepareSettings() *SweepPaymentIndexPrepareSettings {
	return &SweepPaymentIndexPrepareSettings{
		LockSettings:  ContractPartitionLockSettings{MaxTransactionAge: contractSwapMaxTransactionAge},
		LockWait:      500 * time.Millisecond,
		Attempts:      contractSwapAttempts,
		RetryInterval: contractStepRetryInterval,
	}
}

func (self *SweepPaymentIndexPrepareSettings) validate() error {
	if self.LockSettings.MaxTransactionAge <= 0 || self.LockWait < time.Millisecond || self.Attempts < 1 || self.RetryInterval < 0 || self.MaxLeaves < 0 {
		return errors.New("the prepare requires a positive transaction age, a lock wait of at least a millisecond, at least one attempt, a non-negative retry interval and a non-negative leaf count")
	}
	return nil
}

type SweepPaymentIndexPrepareReport struct {
	// the table is partitioned; on a plain table the index is built
	// concurrently in one statement
	Partitioned bool
	// the shell existed when the run started; this run created it
	ShellExisted bool
	ShellCreated bool
	// the partitions this run built and attached a leaf on, in order
	Built []ContractIndexPartition
	// the partitions still without an attached leaf, newest first
	Pending []ContractIndexPartition
	// the index is valid: attached on every partition, or built on the plain
	// table
	Valid bool
}

// Prepares the partial index (TransferEscrowSweepPaymentPaidIndex): step 1 of
// the four above. A dry run reads the catalog and the shell's admission and
// changes nothing.
func PrepareSweepPaymentPaidIndex(ctx context.Context, dryRun bool, settings *SweepPaymentIndexPrepareSettings, logf func(string, ...any)) (*SweepPaymentIndexPrepareReport, error) {
	return prepareContractIndex(ctx, sweepPaymentPaidIndexMigration.contractIndex, sweepPaymentPaidIndexMigration.sql, dryRun, settings, logf)
}

// The full index as migration 597 published it, rebuilt the way the partial
// one is prepared: the drop's rollback.
var sweepPaymentContractIndexRestore = &contractIndexMigration{
	table: "transfer_escrow_sweep",
	index: TransferEscrowSweepPaymentContractIndex,
	shape: "(payment_id, contract_id)",
}

// Rebuilds the full index (TransferEscrowSweepPaymentContractIndex) after its
// drop, as PrepareSweepPaymentPaidIndex builds the partial one: the drop's
// rollback. Each partition's leaf holds an entry for every sweep, about 6 GiB
// for a day's partition on Main in 2026-12, so a rollback takes hours. A
// database past the index diet's record of the drop
// (IndexDietSweepPaymentContractIndexDrop) expects no full index, so there the
// schema audit reports a rebuilt one as extra.
func RestoreTransferEscrowSweepPaymentContractIndex(ctx context.Context, dryRun bool, settings *SweepPaymentIndexPrepareSettings, logf func(string, ...any)) (*SweepPaymentIndexPrepareReport, error) {
	return prepareContractIndex(
		ctx,
		sweepPaymentContractIndexRestore,
		fmt.Sprintf("CREATE INDEX CONCURRENTLY IF NOT EXISTS %s ON %s %s", sweepPaymentContractIndexRestore.index, sweepPaymentContractIndexRestore.table, sweepPaymentContractIndexRestore.shape),
		dryRun,
		settings,
		logf,
	)
}

// Builds migration's index the operator's way: concurrently on a plain table
// (plainSql); on a partitioned one the shell, admitted, then a leaf per
// partition, newest first, each attach admitted.
func prepareContractIndex(ctx context.Context, migration *contractIndexMigration, plainSql string, dryRun bool, settings *SweepPaymentIndexPrepareSettings, logf func(string, ...any)) (report *SweepPaymentIndexPrepareReport, returnErr error) {
	if err := settings.validate(); err != nil {
		return nil, err
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	report = &SweepPaymentIndexPrepareReport{}
	defer func() {
		if r := recover(); r != nil {
			if err, ok := r.(error); ok {
				returnErr = err
			} else {
				returnErr = fmt.Errorf("%v", r)
			}
		}
	}()

	// each lock request is its own transaction on another session, after its
	// admission, so the build's session stays outside a transaction
	lockedExec := func(ctx context.Context, relation string, statement string) error {
		scope := &contractLockScope{
			only:     []string{"public." + relation},
			request:  contractLockAccessExclusive,
			settings: settings.LockSettings,
		}
		return contractPartitionRetryWhen(ctx, scope, func() error {
			return contractPartitionTx(ctx, func(tx PgTx) {
				// the lock wait ends first (55P03, retried); the statement
				// bound only stops catalog work that should take milliseconds
				RaisePgResult(tx.Exec(ctx, contractLockTimeoutSql(settings.LockWait)))
				RaisePgResult(tx.Exec(ctx, contractStatementTimeoutSql(settings.LockWait+5*time.Second)))
				RaisePgResult(tx.Exec(ctx, statement))
			})
		}, settings.Attempts, settings.RetryInterval, logf)
	}

	MaintenanceDb(ctx, func(conn PgConn) {
		WithoutTransactionTimeout(ctx, conn, func() {
			var relkind string
			Raise(conn.QueryRow(ctx, `SELECT coalesce((SELECT relkind::text FROM pg_class WHERE oid = to_regclass($1)), '')`, "public."+migration.table).Scan(&relkind))
			valid := func() bool {
				var valid bool
				Raise(conn.QueryRow(
					ctx,
					`
					SELECT coalesce((
						SELECT index_state.indisvalid AND index_state.indisready
						FROM pg_index index_state
						WHERE index_state.indexrelid = to_regclass($1) AND index_state.indrelid = to_regclass($2)
					), false)
					`,
					"public."+migration.index,
					"public."+migration.table,
				).Scan(&valid))
				return valid
			}
			Raise(conn.QueryRow(
				ctx,
				`SELECT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid = to_regclass($1) AND indrelid = to_regclass($2))`,
				"public."+migration.index,
				"public."+migration.table,
			).Scan(&report.ShellExisted))

			switch relkind {
			case "r":
				if dryRun {
					report.Valid = valid()
					logf("dry run: %s is a plain table; the index valid %t", migration.table, report.Valid)
					return
				}
				Raise(migration.dropInvalidLeftover(ctx, conn, migration.table, migration.index))
				RaisePgResult(conn.Exec(ctx, plainSql))
				report.Valid = valid()
				return
			case "p":
				report.Partitioned = true
			default:
				panic(fmt.Errorf("%s is not a table (relkind %q)", migration.table, relkind))
			}

			pending := func() []ContractIndexPartition {
				partitions, err := migration.pendingPartitions(ctx, conn)
				Raise(err)
				// newest first: the days the reaper keeps longest
				slices.Reverse(partitions)
				return partitions
			}
			if dryRun {
				if !report.ShellExisted {
					blockers, err := contractLockAdmission(ctx, &contractLockScope{
						only:     []string{"public." + migration.table},
						request:  contractLockAccessExclusive,
						settings: settings.LockSettings,
					})
					Raise(err)
					if 0 < len(blockers) {
						logf("dry run: creating the shell now would wait for: %v", blockers)
					} else {
						logf("dry run: creating the shell now would be admitted")
					}
				}
				// without the shell every partition is pending
				report.Pending = pending()
				report.Valid = valid()
				return
			}

			created, err := migration.ensureShell(ctx, conn, lockedExec)
			Raise(err)
			report.ShellCreated = created
			if created {
				logf("created the shell %s on %s", migration.index, migration.table)
			}
			// a build runs as long as its partition takes, past any
			// statement bound of the session
			RaisePgResult(conn.Exec(ctx, `SET statement_timeout = 0`))
			defer conn.Exec(context.WithoutCancel(ctx), `RESET statement_timeout`)
			for _, partition := range pending() {
				if 0 < settings.MaxLeaves && settings.MaxLeaves <= len(report.Built) {
					break
				}
				if 0 < len(settings.Partitions) && !slices.Contains(settings.Partitions, partition.Partition) {
					continue
				}
				start := time.Now()
				Raise(migration.buildLeaf(ctx, conn, partition.Partition, lockedExec))
				report.Built = append(report.Built, partition)
				logf("built and attached the leaf of %s (%d bytes) in %s", partition.Partition, partition.Bytes, time.Since(start).Round(time.Millisecond))
			}
			report.Pending = pending()
			report.Valid = valid()
		})
	}, OptReadWrite(), OptNoRetry())
	return
}

// Drops the full sweep payment index (TransferEscrowSweepPaymentContractIndex):
// step 3 of the four above, with dropContractParentIndex's admission and
// bound. It refuses while the partial index is not valid, since a reader of a
// partition left with neither index would scan the partition. A dry run reads
// the index, its leaves and the admission.
func DropTransferEscrowSweepPaymentContractIndex(ctx context.Context, dryRun bool, settings *ContractParentIndexDropSettings, logf func(string, ...any)) (*ContractParentIndexDropReport, error) {
	var valid bool
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("%v", r)
			}
		}()
		MaintenanceDb(ctx, func(conn PgConn) {
			Raise(conn.QueryRow(
				ctx,
				`
				SELECT coalesce((
					SELECT index_state.indisvalid AND index_state.indisready
					FROM pg_index index_state
					WHERE index_state.indexrelid = to_regclass($1) AND index_state.indrelid = to_regclass($2)
				), false)
				`,
				"public."+TransferEscrowSweepPaymentPaidIndex,
				"public.transfer_escrow_sweep",
			).Scan(&valid))
		})
		return
	}()
	if err != nil {
		return nil, err
	}
	if !valid {
		return nil, fmt.Errorf("%s is not valid on transfer_escrow_sweep: prepare it on every partition first (bringyourctl db prepare-sweep-payment-index)", TransferEscrowSweepPaymentPaidIndex)
	}
	return dropContractParentIndex(ctx, "transfer_escrow_sweep", TransferEscrowSweepPaymentContractIndex, dryRun, settings, logf)
}
