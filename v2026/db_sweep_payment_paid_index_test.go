package server

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// Main's sweeps before the prepare: the full payment index on the
// partitioned parent and every partition, without the partial one. A test
// database migrated to the head has only the partial one (the index diet's
// record of the operator's drop, IndexDietSweepPaymentContractIndexDrop), so
// the full one is built as Main had it and the partial one goes.
func testSweepPaymentIndexesAsOnMain(t testing.TB, ctx context.Context) {
	t.Helper()
	if !IsContractPartitioned(ctx) {
		Testing_PartitionContracts(ctx)
	}
	MaintenanceDb(ctx, func(conn PgConn) {
		RaisePgResult(conn.Exec(ctx, `DROP INDEX IF EXISTS `+TransferEscrowSweepPaymentPaidIndex))
		RaisePgResult(conn.Exec(ctx, `CREATE INDEX IF NOT EXISTS `+TransferEscrowSweepPaymentContractIndex+` ON transfer_escrow_sweep (payment_id, contract_id)`))
	}, OptReadWrite(), OptNoRetry())
	connect.AssertEqual(t, testContractIndexExists(t, ctx, TransferEscrowSweepPaymentContractIndex), true)
	connect.AssertEqual(t, testContractIndexExists(t, ctx, TransferEscrowSweepPaymentPaidIndex), false)
}

func testSweepPaymentIndexPrepareSettings(maxLeaves int) *SweepPaymentIndexPrepareSettings {
	settings := DefaultSweepPaymentIndexPrepareSettings()
	settings.Attempts = 2
	settings.RetryInterval = 0
	settings.LockWait = 2 * time.Second
	settings.MaxLeaves = maxLeaves
	return settings
}

// The definitions of partition's indexes keyed (payment_id, contract_id).
func testSweepPaymentLeafIndexes(t testing.TB, ctx context.Context, partition string) (definitions []string) {
	t.Helper()
	MaintenanceDb(ctx, func(conn PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT pg_get_indexdef(index_state.indexrelid)
			FROM pg_index index_state
			WHERE index_state.indrelid = to_regclass($1)
				AND pg_get_indexdef(index_state.indexrelid) LIKE '%(payment_id, contract_id)%'
			ORDER BY 1
			`,
			"public."+partition,
		)
		WithPgResult(result, err, func() {
			for result.Next() {
				var definition string
				Raise(result.Scan(&definition))
				definitions = append(definitions, definition)
			}
		})
	})
	return
}

func testSweepPaymentLeafIsPartial(definition string) bool {
	return strings.HasSuffix(definition, " WHERE (payment_id IS NOT NULL)")
}

// A partitioned index is cloned into every partition attached later, so while
// the full payment index is on the parent, a new day gets it too; once the
// partial index is prepared on every partition and the full one dropped, a new
// day gets only the partial one. The prepare builds newest first, at most
// MaxLeaves a run, and a later run resumes; the drop refuses until the partial
// index is valid.
func TestSweepPaymentPaidIndexPrepareThenDropLeavesNewDaysOnlyThePartialIndex(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testSweepPaymentIndexesAsOnMain(t, ctx)
		partitions, err := listContractPartitions(ctx, "transfer_escrow_sweep")
		Raise(err)
		connect.AssertEqual(t, 2 <= len(partitions), true)
		newest := partitions[len(partitions)-1]

		// a dry run changes nothing
		report, err := PrepareSweepPaymentPaidIndex(ctx, true, testSweepPaymentIndexPrepareSettings(0), t.Logf)
		Raise(err)
		connect.AssertEqual(t, report.Partitioned, true)
		connect.AssertEqual(t, report.ShellExisted, false)
		connect.AssertEqual(t, len(report.Pending), len(partitions))
		connect.AssertEqual(t, testContractIndexExists(t, ctx, TransferEscrowSweepPaymentPaidIndex), false)

		// one leaf, the newest partition's
		report, err = PrepareSweepPaymentPaidIndex(ctx, false, testSweepPaymentIndexPrepareSettings(1), t.Logf)
		Raise(err)
		connect.AssertEqual(t, report.ShellCreated, true)
		connect.AssertEqual(t, len(report.Built), 1)
		connect.AssertEqual(t, report.Built[0].Partition, newest.name)
		connect.AssertEqual(t, len(report.Pending), len(partitions)-1)
		connect.AssertEqual(t, report.Valid, false)

		// the drop refuses while a partition has no partial leaf
		_, err = DropTransferEscrowSweepPaymentContractIndex(ctx, false, testContractParentIndexDropSettings(), t.Logf)
		connect.AssertEqual(t, err != nil, true)
		connect.AssertEqual(t, testContractIndexExists(t, ctx, TransferEscrowSweepPaymentContractIndex), true)

		// a named partition only, the oldest
		named := testSweepPaymentIndexPrepareSettings(0)
		named.Partitions = []string{partitions[0].name}
		report, err = PrepareSweepPaymentPaidIndex(ctx, false, named, t.Logf)
		Raise(err)
		connect.AssertEqual(t, len(report.Built), 1)
		connect.AssertEqual(t, report.Built[0].Partition, partitions[0].name)
		connect.AssertEqual(t, len(report.Pending), len(partitions)-2)

		// the rest; a rerun finds nothing to build
		report, err = PrepareSweepPaymentPaidIndex(ctx, false, testSweepPaymentIndexPrepareSettings(0), t.Logf)
		Raise(err)
		connect.AssertEqual(t, report.ShellExisted, true)
		connect.AssertEqual(t, report.ShellCreated, false)
		connect.AssertEqual(t, len(report.Built), len(partitions)-2)
		connect.AssertEqual(t, len(report.Pending), 0)
		connect.AssertEqual(t, report.Valid, true)
		report, err = PrepareSweepPaymentPaidIndex(ctx, false, testSweepPaymentIndexPrepareSettings(0), t.Logf)
		Raise(err)
		connect.AssertEqual(t, len(report.Built), 0)
		connect.AssertEqual(t, report.Valid, true)
		// as published to the monitor's contract
		relkind, _, definition := testContractIndexState(t, ctx, TransferEscrowSweepPaymentPaidIndex)
		connect.AssertEqual(t, relkind, "I")
		connect.AssertEqual(t, normalizeIndexDef(definition), TransferEscrowSweepPaymentPaidIndexDefinition)
		for _, partition := range partitions {
			definitions := testSweepPaymentLeafIndexes(t, ctx, partition.name)
			connect.AssertEqual(t, len(definitions), 2)
		}

		// a day attached now gets both
		nextDay := newest.dayStart.AddDate(0, 0, 1)
		_, _, err = ensureContractDayPartitions(ctx, nextDay)
		connect.AssertEqual(t, err, nil)
		next := ContractPartitionName("transfer_escrow_sweep", nextDay)
		definitions := testSweepPaymentLeafIndexes(t, ctx, next)
		connect.AssertEqual(t, len(definitions), 2)
		connect.AssertEqual(t, slices.IndexFunc(definitions, testSweepPaymentLeafIsPartial) != -1, true)

		dropReport, err := DropTransferEscrowSweepPaymentContractIndex(ctx, false, testContractParentIndexDropSettings(), t.Logf)
		Raise(err)
		connect.AssertEqual(t, dropReport.Dropped, true)
		connect.AssertEqual(t, testContractIndexExists(t, ctx, TransferEscrowSweepPaymentContractIndex), false)
		_, valid, _ := testContractIndexState(t, ctx, TransferEscrowSweepPaymentPaidIndex)
		connect.AssertEqual(t, valid, true)
		for _, partition := range append(partitions, contractPartition{name: next}) {
			definitions := testSweepPaymentLeafIndexes(t, ctx, partition.name)
			connect.AssertEqual(t, len(definitions), 1)
			connect.AssertEqual(t, testSweepPaymentLeafIsPartial(definitions[0]), true)
		}

		// a day attached after the drop gets only the partial index: the first
		// day past the runway the last creation made
		laterDay := nextDay.AddDate(0, 0, ContractPartitionAheadDays+1)
		later := ContractPartitionName("transfer_escrow_sweep", laterDay)
		connect.AssertEqual(t, testContractIndexExists(t, ctx, later), false)
		_, _, err = ensureContractDayPartitions(ctx, laterDay)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testContractIndexExists(t, ctx, later), true)
		definitions = testSweepPaymentLeafIndexes(t, ctx, later)
		connect.AssertEqual(t, len(definitions), 1)
		connect.AssertEqual(t, testSweepPaymentLeafIsPartial(definitions[0]), true)

		// a second drop finds nothing
		dropReport, err = DropTransferEscrowSweepPaymentContractIndex(ctx, false, testContractParentIndexDropSettings(), t.Logf)
		Raise(err)
		connect.AssertEqual(t, dropReport.Existed, false)

		// the rollback builds the full index again on every partition
		report, err = RestoreTransferEscrowSweepPaymentContractIndex(ctx, false, testSweepPaymentIndexPrepareSettings(0), t.Logf)
		Raise(err)
		connect.AssertEqual(t, report.ShellCreated, true)
		connect.AssertEqual(t, report.Valid, true)
		connect.AssertEqual(t, len(report.Pending), 0)
		relkind, valid, definition = testContractIndexState(t, ctx, TransferEscrowSweepPaymentContractIndex)
		connect.AssertEqual(t, relkind, "I")
		connect.AssertEqual(t, valid, true)
		connect.AssertEqual(t, normalizeIndexDef(definition), "CREATE INDEX transfer_escrow_sweep_payment_contract ON public.transfer_escrow_sweep USING btree (payment_id, contract_id)")
	})
}

// The partial index's migration on a database the operator prepared, as Main
// is before the nightly migrates it, reads the catalog and takes no lock: a
// writer holding the sweeps open does not hold it up. Before, the migration
// always ran CREATE INDEX IF NOT EXISTS ... ON ONLY the parent, which takes
// the parent's SHARE lock before it finds the index there: it waited for every
// writer, and every later writer queued behind it.
func TestSweepPaymentPaidIndexMigrationTakesNoLockOncePrepared(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testSweepPaymentIndexesAsOnMain(t, ctx)
		report, err := PrepareSweepPaymentPaidIndex(ctx, false, testSweepPaymentIndexPrepareSettings(0), t.Logf)
		Raise(err)
		connect.AssertEqual(t, report.Valid, true)

		writer, err := AcquireMaintenanceDbConn(ctx)
		Raise(err)
		defer writer.Release()
		RaisePgResult(writer.Exec(ctx, `SET default_transaction_read_only = off`))
		RaisePgResult(writer.Exec(ctx, `BEGIN`))
		RaisePgResult(writer.Exec(ctx, `LOCK TABLE transfer_escrow_sweep IN ROW EXCLUSIVE MODE`))
		defer writer.Exec(context.Background(), `ROLLBACK`)

		migrateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		start := time.Now()
		failure := HandleError(func() {
			MaintenanceDb(migrateCtx, func(conn PgConn) {
				WithoutTransactionTimeout(migrateCtx, conn, func() {
					Raise(executeOnlineSqlMigrationOnConn(migrateCtx, conn, sweepPaymentPaidIndexMigration))
				})
			}, OptReadWrite(), OptNoRetry())
		})
		elapsed := time.Since(start)
		if failure != nil || 2*time.Second < elapsed {
			t.Fatalf("the migration on a prepared database waited behind a writer (%s): %v", elapsed, failure)
		}
	})
}

// Neither the prepare in progress, nor its end, nor the drop of the full index
// is drift: the audit never reports the sweep payment indexes, and neither its
// fix nor a forced fix touches them. Before, an audit after the drop reported
// the full index missing and its fix rebuilt it on every partition under a
// lock that stops the sweeps' writes. The database stands where Main stood
// through the prepare and the drop, below the partial index's migration; the
// migrations past it, the partial index's and the index diet's record of the
// drop, then leave nothing for the audit to report either.
func TestSweepPaymentIndexesStayOutOfTheAuditThroughPrepareAndDrop(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		ApplyDbMigrationsUpTo(ctx, SweepPaymentPaidIndexMigrationVersion()-1)
		testSweepPaymentIndexesAsOnMain(t, ctx)
		names := []string{TransferEscrowSweepPaymentContractIndex, TransferEscrowSweepPaymentPaidIndex}
		check := func(stage string) {
			audit := AuditSchema(ctx)
			for _, name := range names {
				if slices.Contains(audit.Diff.missingIdx, name) || slices.Contains(audit.Diff.extraIdx, name) ||
					slices.ContainsFunc(audit.Diff.changedIdx, func(change indexChange) bool { return change.name == name }) {
					t.Fatalf("%s: the audit reports %s:\n%s", stage, name, audit.Diff.Report())
				}
				for _, statement := range append(audit.Diff.FixStatements(), audit.Diff.IndexDropStatements()...) {
					if strings.Contains(statement, name) {
						t.Fatalf("%s: the audit's fix would run %s", stage, statement)
					}
				}
			}
		}

		_, err := PrepareSweepPaymentPaidIndex(ctx, false, testSweepPaymentIndexPrepareSettings(1), t.Logf)
		Raise(err)
		check("prepare in progress")
		report, err := PrepareSweepPaymentPaidIndex(ctx, false, testSweepPaymentIndexPrepareSettings(0), t.Logf)
		Raise(err)
		connect.AssertEqual(t, report.Valid, true)
		check("prepared")
		dropReport, err := DropTransferEscrowSweepPaymentContractIndex(ctx, false, testContractParentIndexDropSettings(), t.Logf)
		Raise(err)
		connect.AssertEqual(t, dropReport.Dropped, true)
		check("full index dropped")

		ApplyDbMigrations(ctx)
		connect.AssertEqual(t, DbVersion(ctx), MigrationCount())
		connect.AssertEqual(t, testContractIndexExists(t, ctx, TransferEscrowSweepPaymentContractIndex), false)
		_, valid, _ := testContractIndexState(t, ctx, TransferEscrowSweepPaymentPaidIndex)
		connect.AssertEqual(t, valid, true)
		check("migrated past the record of the drop")
	})
}

// The audit of a database below the partial index's migration, as Main is
// between the operator's prepare and the nightly's migrate: the prepared index
// is reported apart, never as extra, so a forced fix never drops it. An extra
// index of another name, or of the same name on another table, stays extra.
func TestAuditAcceptsAnIndexBuiltAheadOfItsPendingMigration(t *testing.T) {
	expected := &SchemaSnapshot{indexes: map[string]auditIndex{}}
	actual := &SchemaSnapshot{indexes: map[string]auditIndex{
		TransferEscrowSweepPaymentPaidIndex: {table: "transfer_escrow_sweep", def: TransferEscrowSweepPaymentPaidIndexDefinition},
		"transfer_escrow_sweep_synthetic":   {table: "transfer_escrow_sweep", def: "CREATE INDEX transfer_escrow_sweep_synthetic ON public.transfer_escrow_sweep USING btree (sweep_time)"},
	}}
	diff := diffSchemas(expected, actual)
	connect.AssertEqual(t, len(diff.extraIdx), 2)
	diff.acceptPendingIndexBuilds(pendingMigrationIndexBuilds(SweepPaymentPaidIndexMigrationVersion() - 1))
	connect.AssertEqual(t, diff.extraIdx, []string{"transfer_escrow_sweep_synthetic"})
	connect.AssertEqual(t, diff.pendingBuiltIdx, []string{TransferEscrowSweepPaymentPaidIndex})
	connect.AssertEqual(t, strings.Contains(diff.Report(), "built ahead of the pending migration"), true)
	for _, statement := range diff.IndexDropStatements() {
		connect.AssertEqual(t, strings.Contains(statement, TransferEscrowSweepPaymentPaidIndex), false)
	}

	// at the migration's version nothing is pending
	diff = diffSchemas(expected, actual)
	diff.acceptPendingIndexBuilds(pendingMigrationIndexBuilds(SweepPaymentPaidIndexMigrationVersion()))
	connect.AssertEqual(t, len(diff.extraIdx), 2)

	// the same name on another table
	other := &SchemaSnapshot{indexes: map[string]auditIndex{
		TransferEscrowSweepPaymentPaidIndex: {table: "transfer_escrow", def: "CREATE INDEX transfer_escrow_sweep_payment_paid ON public.transfer_escrow USING btree (contract_id)"},
	}}
	diff = diffSchemas(expected, other)
	diff.acceptPendingIndexBuilds(pendingMigrationIndexBuilds(SweepPaymentPaidIndexMigrationVersion() - 1))
	connect.AssertEqual(t, diff.extraIdx, []string{TransferEscrowSweepPaymentPaidIndex})
}

// The index diet's record of the operator's drop of the full sweep payment
// index (IndexDietSweepPaymentContractIndexDrop): a database migrated to the
// head has no full index and the audit there expects none, so a full index
// rebuilt at the head, by hand or by the drop's rollback, is extra. Before the
// record every migrated database kept the full index and the audit expected
// it at the head: only its acceptance of the drop beside the partial index
// kept a fix from rebuilding it on every partition.
func TestSweepPaymentContractIndexDropIsRecordedAtTheHead(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		if testContractIndexExists(t, ctx, TransferEscrowSweepPaymentContractIndex) {
			t.Fatalf("%s exists after every migration", TransferEscrowSweepPaymentContractIndex)
		}
		_, valid, _ := testContractIndexState(t, ctx, TransferEscrowSweepPaymentPaidIndex)
		connect.AssertEqual(t, valid, true)

		audit := AuditSchema(ctx)
		if _, expected := audit.Diff.expected.indexes[TransferEscrowSweepPaymentContractIndex]; expected {
			t.Fatalf("the audit expects %s at the head %d", TransferEscrowSweepPaymentContractIndex, audit.DbVersion)
		}
		if slices.Contains(audit.Diff.pendingDroppedIdx, TransferEscrowSweepPaymentContractIndex) {
			t.Fatalf("the audit accepts %s as dropped ahead of its record at the head:\n%s", TransferEscrowSweepPaymentContractIndex, audit.Diff.Report())
		}

		MaintenanceDb(ctx, func(conn PgConn) {
			RaisePgResult(conn.Exec(ctx, `CREATE INDEX `+TransferEscrowSweepPaymentContractIndex+` ON transfer_escrow_sweep (payment_id, contract_id)`))
		}, OptReadWrite(), OptNoRetry())
		audit = AuditSchema(ctx)
		if !slices.Contains(audit.Diff.extraIdx, TransferEscrowSweepPaymentContractIndex) {
			t.Fatalf("the audit does not report a rebuilt %s as extra at the head:\n%s", TransferEscrowSweepPaymentContractIndex, audit.Diff.Report())
		}
		for _, statement := range audit.Diff.FixStatements() {
			if strings.Contains(statement, "CREATE INDEX") && strings.Contains(statement, TransferEscrowSweepPaymentContractIndex) {
				t.Fatalf("the audit's fix would build %s: %s", TransferEscrowSweepPaymentContractIndex, statement)
			}
		}
	})
}
